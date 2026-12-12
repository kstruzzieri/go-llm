package main

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
	"github.com/kstruzzieri/go-llm/internal/sqlitetest"
)

func auditStoreFixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "audit.db")
	auditStoreAt(t, path, "fixture")
	return path
}

// auditStoreAt makes a store at path, an absolute file name, whose evidence
// row holds value, so a read tells one store from another. It pins the query
// limit off for the test: the audit renders a DSN.
func auditStoreAt(t *testing.T, path, value string) {
	t.Helper()
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	db, err := sql.Open("sqlite", sqlitetest.FileURI(t, path, ""))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err = db.Exec("PRAGMA page_size=4096; CREATE TABLE evidence (value TEXT)"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO evidence VALUES (?)", value); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
}

// auditStoreRead reads the evidence value on two replacement connections and
// fails unless both reads agree.
func auditStoreRead(t *testing.T, db *sql.DB) string {
	t.Helper()
	db.SetMaxIdleConns(0)
	var first string
	for i := range 2 {
		var got string
		if err := db.QueryRow("SELECT value FROM evidence").Scan(&got); err != nil {
			t.Fatalf("read evidence: %v", err)
		}
		if i == 0 {
			first = got
		} else if got != first {
			t.Fatalf("second read = %q, first read = %q", got, first)
		}
	}
	return first
}

// auditStoreChanged is the result for a store that changed under the audit.
func auditStoreChanged(path string) auditResult {
	return auditResult{outcome: "incomplete", diagnostics: []auditDiagnostic{{code: "store-changed", target: path, message: "Store changed during verification; close the writer cleanly and retry."}}}
}

// Missing preflight guards would let these paths reach the scanner.
func TestAuditStoreUnavailable(t *testing.T) {
	for _, tc := range []struct{ name, suffix, kind, outcome, code, message string }{
		{"missing", "", "missing", "not-present", "store-not-present", "Store is not present."},
		{"directory", "", "directory", "incomplete", "store-unavailable", "Store is unavailable or unsafe."},
		{"symlink", "", "symlink", "incomplete", "store-unavailable", "Store is unavailable or unsafe."},
		{"wal-symlink", "-wal", "symlink", "incomplete", "store-unavailable", "Store is unavailable or unsafe."},
		{"shm-directory", "-shm", "directory", "incomplete", "store-unavailable", "Store is unavailable or unsafe."},
		{"journal-symlink", "-journal", "symlink", "incomplete", "store-unavailable", "Store is unavailable or unsafe."},
		{"wal", "-wal", "nonempty", "incomplete", "store-active-journal", "Close the writer cleanly and retry; a nonempty journal is present."},
		{"journal", "-journal", "nonempty", "incomplete", "store-active-journal", "Close the writer cleanly and retry; a nonempty journal is present."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := auditStoreFixture(t)
			target := path + tc.suffix
			if tc.suffix == "" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			var err error
			switch tc.kind {
			case "directory":
				err = os.Mkdir(target, 0700)
			case "symlink":
				err = os.Symlink("absent-target", target)
			case "nonempty":
				err = os.WriteFile(target, []byte("journal contents"), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			before := auditStoreSnapshot(t, filepath.Dir(path))
			got := withAuditStore(context.Background(), path, func(*sql.DB, string) auditResult {
				t.Error("unavailable source reached scanner")
				return auditResult{outcome: "valid"}
			})
			want := auditResult{outcome: tc.outcome, diagnostics: []auditDiagnostic{{code: tc.code, target: path, message: tc.message}}}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("result = %+v; want %+v", got, want)
			}
			if after := auditStoreSnapshot(t, filepath.Dir(path)); !reflect.DeepEqual(before, after) {
				t.Fatal("unavailable source was changed")
			}
		})
	}
	t.Run("permission", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Unix permission semantics")
		}
		path := auditStoreFixture(t)
		before := auditStoreSnapshot(t, filepath.Dir(path))
		if err := os.Chmod(path, 0000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0600) })
		if f, err := os.Open(path); err == nil {
			_ = f.Close()
			t.Skip("process can bypass file permissions")
		}
		got := withAuditStore(context.Background(), path, func(*sql.DB, string) auditResult {
			t.Error("unreadable source reached scanner")
			return auditResult{outcome: "valid"}
		})
		if got.outcome != "incomplete" || len(got.diagnostics) != 1 || got.diagnostics[0].code != "store-unavailable" {
			t.Fatalf("result = %+v", got)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0 || !info.ModTime().Equal(before["audit.db"].mtime) {
			t.Fatal("unreadable source repaired")
		}
		if err := os.Chmod(path, before["audit.db"].mode); err != nil {
			t.Fatal(err)
		}
		if after := auditStoreSnapshot(t, filepath.Dir(path)); !reflect.DeepEqual(before, after) {
			t.Fatal("unreadable source changed")
		}
	})
}

// Each mutation isolates an observation; removing that comparison must fail.
func TestAuditStoreChangedDuringScan(t *testing.T) {
	for _, change := range []string{"identity", "size", "mtime", "mode", "wal-created", "journal-created", "shm-created", "shm-removed", "shm-replaced", "main-removed", "main-symlink"} {
		for _, outcome := range []string{"valid", "violation"} {
			t.Run(change+"/"+outcome, func(t *testing.T) {
				path := auditStoreFixture(t)
				if err := os.WriteFile(path+"-shm", []byte("shm"), 0600); err != nil {
					t.Fatal(err)
				}
				if change == "shm-created" {
					if err := os.Remove(path + "-shm"); err != nil {
						t.Fatal(err)
					}
				}
				var afterChange map[string]auditFileSnapshot
				got := withAuditStore(context.Background(), path, func(db *sql.DB, _ string) auditResult {
					var err error
					info, err := os.Stat(path)
					if err != nil {
						t.Fatal(err)
					}
					switch change {
					case "identity", "shm-replaced":
						target := path
						if change == "shm-replaced" {
							target += "-shm"
						}
						old, e := os.Stat(target)
						if e != nil {
							t.Fatal(e)
						}
						body, e := os.ReadFile(target)
						if e != nil {
							t.Fatal(e)
						}
						if e = os.WriteFile(target+".replacement", body, old.Mode()); e != nil {
							t.Fatal(e)
						}
						if e = os.Chtimes(target+".replacement", old.ModTime(), old.ModTime()); e != nil {
							t.Fatal(e)
						}
						err = os.Rename(target+".replacement", target)
					case "size":
						f, e := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
						if e != nil {
							t.Fatal(e)
						}
						if _, e = f.Write([]byte{0}); e != nil {
							t.Fatal(e)
						}
						if e = f.Close(); e != nil {
							t.Fatal(e)
						}
						err = os.Chtimes(path, info.ModTime(), info.ModTime())
					case "mtime":
						err = os.Chtimes(path, info.ModTime(), info.ModTime().Add(time.Hour))
					case "mode":
						if runtime.GOOS == "windows" {
							t.Skip("Unix permission semantics")
						}
						err = os.Chmod(path, info.Mode()^0040)
					case "wal-created":
						err = os.WriteFile(path+"-wal", nil, 0600)
					case "journal-created":
						err = os.WriteFile(path+"-journal", nil, 0600)
					case "shm-created":
						err = os.WriteFile(path+"-shm", nil, 0600)
					case "shm-removed":
						err = os.Remove(path + "-shm")
					case "main-removed":
						err = os.Remove(path)
					case "main-symlink":
						if err = os.Rename(path, path+".original"); err != nil {
							t.Fatal(err)
						}
						err = os.Symlink(path+".original", path)
					}
					if err != nil {
						t.Fatal(err)
					}
					afterChange = auditStoreSnapshot(t, filepath.Dir(path))
					return auditResult{outcome: outcome, checked: 7, diagnostics: []auditDiagnostic{{code: "transient", message: "Transient finding."}}}
				})
				want := auditResult{outcome: "incomplete", diagnostics: []auditDiagnostic{{code: "store-changed", target: path, message: "Store changed during verification; close the writer cleanly and retry."}}}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("result = %+v; want %+v", got, want)
				}
				if after := auditStoreSnapshot(t, filepath.Dir(path)); !reflect.DeepEqual(afterChange, after) {
					t.Fatal("audit changed the mutated source")
				}
			})
		}
	}
}

// Raw URI concatenation can redirect reads or override read-only flags.
func TestAuditStoreSpellings(t *testing.T) {
	for _, path := range []string{"//remote/share/audit.db", `\\remote\share\audit.db`} {
		got := withAuditStore(context.Background(), path, func(*sql.DB, string) auditResult {
			t.Error("nonlocal path reached scanner")
			return auditResult{outcome: "valid"}
		})
		want := auditResult{outcome: "incomplete", diagnostics: []auditDiagnostic{{code: "store-unavailable", target: path, message: "Store is unavailable or unsafe."}}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("nonlocal result = %+v; want %+v", got, want)
		}
	}
	if runtime.GOOS == "windows" {
		return
	} // '?' and '#' path cases are Unix-only.
	path := auditStoreFixture(t)
	intended := filepath.Join(filepath.Dir(path), "a space%?#&mode=rw.db")
	if err := os.Rename(path, intended); err != nil {
		t.Fatal(err)
	}
	before := auditStoreSnapshot(t, filepath.Dir(path))
	got := withAuditStore(context.Background(), intended, func(db *sql.DB, _ string) auditResult {
		if value := auditStoreRead(t, db); value != "fixture" {
			t.Fatalf("wrong file value = %q", value)
		}
		if _, err := db.Exec("DELETE FROM evidence"); err == nil {
			t.Fatal("URI permitted write")
		}
		return auditResult{outcome: "valid"}
	})
	if got.outcome != "valid" {
		t.Fatalf("result = %+v", got)
	}
	if after := auditStoreSnapshot(t, filepath.Dir(path)); !reflect.DeepEqual(before, after) {
		t.Fatal("URI opened or changed another path")
	}
}

// Both SQLite corruption errors and integrity-check rows must block scanning.
func TestAuditStoreCorrupt(t *testing.T) {
	for _, kind := range []string{"not-database", "damaged-page", "integrity-check"} {
		t.Run(kind, func(t *testing.T) {
			path := auditStoreFixture(t)
			switch kind {
			case "not-database":
				if err := os.WriteFile(path, []byte("not a sqlite database; sensitive contents"), 0600); err != nil {
					t.Fatal(err)
				}
			case "damaged-page":
				f, err := os.OpenFile(path, os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = f.WriteAt([]byte{0xff}, 4096); err != nil {
					t.Fatal(err)
				}
				if err = f.Close(); err != nil {
					t.Fatal(err)
				}
			case "integrity-check":
				db, err := sql.Open("sqlite", sqlitetest.FileURI(t, path, ""))
				if err != nil {
					t.Fatal(err)
				}
				if _, err = db.Exec("CREATE INDEX evidence_value ON evidence(value)"); err != nil {
					t.Fatal(err)
				}
				if err = db.Close(); err != nil {
					t.Fatal(err)
				}
				// Page 3 is the index root. Clear its two-byte cell count, leaving
				// the table row present and the index entry missing.
				f, err := os.OpenFile(path, os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = f.WriteAt([]byte{0, 0}, 8195); err != nil {
					t.Fatal(err)
				}
				if err = f.Close(); err != nil {
					t.Fatal(err)
				}
			}
			before := auditStoreSnapshot(t, filepath.Dir(path))
			got := withAuditStore(context.Background(), path, func(*sql.DB, string) auditResult {
				t.Error("corrupt source reached scanner")
				return auditResult{outcome: "valid"}
			})
			want := auditResult{outcome: "violation", diagnostics: []auditDiagnostic{{code: "store-corrupt", target: path, message: "SQLite integrity verification failed."}}}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("result = %+v; want %+v", got, want)
			}
			if after := auditStoreSnapshot(t, filepath.Dir(path)); !reflect.DeepEqual(before, after) {
				t.Fatal("corrupt source changed")
			}
		})
	}
}

func TestAuditStoreCancellation(t *testing.T) {
	for _, stage := range []string{"before", "during"} {
		t.Run(stage, func(t *testing.T) {
			path := auditStoreFixture(t)
			before := auditStoreSnapshot(t, filepath.Dir(path))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if stage == "before" {
				cancel()
			}
			got := withAuditStore(ctx, path, func(*sql.DB, string) auditResult {
				if stage == "before" {
					t.Error("canceled source reached scanner")
				}
				cancel()
				return auditResult{outcome: "valid"}
			})
			if got.outcome != "incomplete" {
				t.Fatalf("canceled result = %+v", got)
			}
			if after := auditStoreSnapshot(t, filepath.Dir(path)); !reflect.DeepEqual(before, after) {
				t.Fatal("canceled scan changed source")
			}
		})
	}
}

type auditFileSnapshot struct {
	bytes string
	mode  os.FileMode
	mtime time.Time
}

func auditStoreSnapshot(t *testing.T, dir string) map[string]auditFileSnapshot {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	result := make(map[string]auditFileSnapshot)
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		var body []byte
		if info.Mode().IsRegular() {
			body, err = os.ReadFile(filepath.Join(dir, entry.Name()))
			if err != nil {
				t.Fatal(err)
			}
		}
		result[entry.Name()] = auditFileSnapshot{string(body), info.Mode(), info.ModTime()}
	}
	return result
}

// Opening a writable connection or touching sidecars must fail this check.
func TestAuditStoreReadOnly(t *testing.T) {
	for _, sidecars := range []bool{false, true} {
		t.Run(map[bool]string{false: "absent-sidecars", true: "existing-sidecars"}[sidecars], func(t *testing.T) {
			path := auditStoreFixture(t)
			if sidecars {
				for _, suffix := range []string{"-wal", "-journal", "-shm"} {
					body := []byte(nil)
					if suffix == "-shm" {
						body = []byte("existing shared memory")
					}
					if err := os.WriteFile(path+suffix, body, 0640); err != nil {
						t.Fatal(err)
					}
				}
			}
			before := auditStoreSnapshot(t, filepath.Dir(path))
			var handle *sql.DB
			got := withAuditStore(context.Background(), path, func(db *sql.DB, _ string) auditResult {
				handle = db
				var value string
				if err := db.QueryRow("SELECT value FROM evidence").Scan(&value); err != nil {
					t.Fatal(err)
				}
				if value != "fixture" {
					t.Fatalf("value = %q", value)
				}
				if _, err := db.Exec("INSERT INTO evidence VALUES ('forbidden')"); err == nil {
					t.Fatal("write succeeded")
				}
				if db.Stats().MaxOpenConnections != 1 {
					t.Fatal("connection pool is not restricted")
				}
				return auditResult{outcome: "valid", checked: 1}
			})
			if got.outcome != "valid" || got.checked != 1 {
				t.Fatalf("result = %+v", got)
			}
			if handle == nil {
				t.Fatal("scan was not called")
			}
			if err := handle.Ping(); err == nil {
				t.Fatal("connection remained open")
			}
			if after := auditStoreSnapshot(t, filepath.Dir(path)); !reflect.DeepEqual(before, after) {
				t.Fatal("audit altered source names, bytes, modes, or modification times")
			}
		})
	}
}

// auditDirLink makes base/D1 and base/D2 and links base/dirlink to D1. When
// hardLink is set, D2/audit.db is a hard link of D1/audit.db (value "d1"),
// with no sidecars in either folder; otherwise D2 holds another store ("d2").
// It returns the audit path through the link.
func auditDirLink(t *testing.T, hardLink bool) (base, path string) {
	t.Helper()
	base = t.TempDir()
	for _, d := range []string{"D1", "D2"} {
		if err := os.Mkdir(filepath.Join(base, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	auditStoreAt(t, filepath.Join(base, "D1", "audit.db"), "d1")
	if hardLink {
		if err := os.Link(filepath.Join(base, "D1", "audit.db"), filepath.Join(base, "D2", "audit.db")); err != nil {
			t.Fatal(err)
		}
	} else {
		auditStoreAt(t, filepath.Join(base, "D2", "audit.db"), "d2")
	}
	sqlitetest.Symlink(t, filepath.Join(base, "D1"), filepath.Join(base, "dirlink"))
	return base, filepath.Join(base, "dirlink", "audit.db")
}

// auditRetarget points base/dirlink at D2.
func auditRetarget(t *testing.T, base string) {
	t.Helper()
	link := filepath.Join(base, "dirlink")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	sqlitetest.Symlink(t, filepath.Join(base, "D2"), link)
}

// The DSN names the file resolved before the open, so a replacement
// connection keeps reading it after a folder in path is retargeted; the
// after-observation, on path, still reports the change.
func TestAuditStoreDSNPinsTheResolvedFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink and hard-link fixtures are Unix-only")
	}
	for _, tc := range []struct {
		name     string
		hardLink bool
	}{{"another store", false}, {"hard link", true}} {
		t.Run(tc.name, func(t *testing.T) {
			base, path := auditDirLink(t, tc.hardLink)
			ran := false
			got := withAuditStore(context.Background(), path, func(db *sql.DB, _ string) auditResult {
				ran = true
				auditRetarget(t, base)
				if v := auditStoreRead(t, db); v != "d1" {
					t.Errorf("read after the retarget = %q, want d1: the DSN must name the resolved file", v)
				}
				return auditResult{outcome: "valid"}
			})
			if !ran {
				t.Fatal("scan did not run; the change must be caught after it")
			}
			if want := auditStoreChanged(path); !reflect.DeepEqual(got, want) {
				t.Fatalf("result = %+v; want %+v", got, want)
			}
		})
	}
}

// withAuditTarget opens only the file and folder observed before the
// resolution. Each row is withAuditStore's order composed by hand, so the
// Target can be resolved after the observation saw another file or folder.
func TestAuditTargetPinsTheObservedFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink and hard-link fixtures are Unix-only")
	}
	for _, tc := range []struct {
		name     string
		sameMain bool // the main-file half alone passes: only the folder half refuses
		setup    func(t *testing.T) (path string, retarget func())
	}{
		{"another store", false, func(t *testing.T) (string, func()) {
			base, path := auditDirLink(t, false)
			return path, func() { auditRetarget(t, base) }
		}},
		{"hard link", true, func(t *testing.T) (string, func()) {
			base, path := auditDirLink(t, true)
			return path, func() { auditRetarget(t, base) }
		}},
		// No retarget: the kernel walks link/.. to sub, the lexical Disk
		// is base/audit.db, a hard link of sub/audit.db.
		{"dotdot after a link", true, func(t *testing.T) (string, func()) {
			base := t.TempDir()
			if err := os.MkdirAll(filepath.Join(base, "sub", "deeper"), 0o700); err != nil {
				t.Fatal(err)
			}
			auditStoreAt(t, filepath.Join(base, "sub", "audit.db"), "sub")
			if err := os.Link(filepath.Join(base, "sub", "audit.db"), filepath.Join(base, "audit.db")); err != nil {
				t.Fatal(err)
			}
			sqlitetest.Symlink(t, filepath.Join("sub", "deeper"), filepath.Join(base, "link"))
			return base + "/link/../audit.db", func() {}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, retarget := tc.setup(t)
			before, err := observeAuditStore(path)
			if err != nil || before.files[0] == nil || before.dir == nil {
				t.Fatalf("observeAuditStore = %+v, %v; want the main file and its folder", before, err)
			}
			retarget()
			target, err := sqlitedsn.ResolveTarget(path, sqlitedsn.Options{Form: sqlitedsn.Literal, Policy: sqlitedsn.Snapshot})
			if err != nil {
				t.Fatal(err)
			}
			main, err := os.Lstat(target.Disk)
			if err != nil {
				t.Fatal(err)
			}
			if same := os.SameFile(main, before.files[0]); same != tc.sameMain {
				t.Fatalf("fixture: Disk %s is the observed main file = %v, want %v", target.Disk, same, tc.sameMain)
			}
			got := withAuditTarget(context.Background(), path, before, target, func(*sql.DB, string) auditResult {
				t.Error("a Target other than the observed store reached the scanner")
				return auditResult{outcome: "valid"}
			})
			if want := auditStoreChanged(path); !reflect.DeepEqual(got, want) {
				t.Fatalf("result = %+v; want %+v", got, want)
			}
		})
	}
}

// A refused entry is store-unavailable even when the main file is missing.
func TestAuditStoreMissingMainSymlinkedWAL(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink fixture is Unix-only")
	}
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.db")
	sqlitetest.Symlink(t, "absent-target", path+"-wal")
	before := auditStoreSnapshot(t, dir)
	got := withAuditStore(context.Background(), path, func(*sql.DB, string) auditResult {
		t.Error("unavailable source reached scanner")
		return auditResult{outcome: "valid"}
	})
	want := auditResult{outcome: "incomplete", diagnostics: []auditDiagnostic{{code: "store-unavailable", target: path, message: "Store is unavailable or unsafe."}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("result = %+v; want %+v", got, want)
	}
	if after := auditStoreSnapshot(t, dir); !reflect.DeepEqual(before, after) {
		t.Fatal("unavailable source was changed")
	}
}

// The store's own verdicts come before the resolution: at a query limit the
// forced snapshot query fails, a missing store is still store-not-present.
func TestAuditStoreVerdictBeforeResolution(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "audit.db")
	present := auditStoreFixture(t)
	opts := sqlitedsn.Options{Form: sqlitedsn.Literal, Policy: sqlitedsn.Snapshot}
	// 3 is the tightest limit that refuses: at 4 the forced three-field
	// query passes.
	t.Setenv("GODEBUG", "urlmaxqueryparams=4")
	if _, err := sqlitedsn.ResolveTarget(present, opts); err != nil {
		t.Fatalf("ResolveTarget at limit 4: %v", err)
	}
	t.Setenv("GODEBUG", "urlmaxqueryparams=3")
	if _, err := sqlitedsn.ResolveTarget(present, opts); err == nil {
		t.Fatal("ResolveTarget at limit 3 accepted the forced snapshot query")
	}
	for _, tc := range []struct{ path, outcome, code, message string }{
		{missing, "not-present", "store-not-present", "Store is not present."},
		{present, "incomplete", "store-unavailable", "Store is unavailable or unsafe."},
	} {
		got := withAuditStore(context.Background(), tc.path, func(*sql.DB, string) auditResult {
			t.Error("a store the resolver refuses reached the scanner")
			return auditResult{outcome: "valid"}
		})
		want := auditResult{outcome: tc.outcome, diagnostics: []auditDiagnostic{{code: tc.code, target: tc.path, message: tc.message}}}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("result = %+v; want %+v", got, want)
		}
	}
}

// The audit path is a file name: neither ":memory:" nor "file:" is special.
func TestAuditStoreLiteralNames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a colon is not allowed in a Windows file name")
	}
	dir := t.TempDir()
	t.Chdir(dir)
	auditStoreAt(t, filepath.Join(dir, ":memory:"), "memory")
	auditStoreAt(t, filepath.Join(dir, "file:x.db"), "literal")
	auditStoreAt(t, filepath.Join(dir, "x.db"), "decoy")
	for _, tc := range []struct{ path, want string }{{":memory:", "memory"}, {"file:x.db", "literal"}} {
		t.Run(tc.path, func(t *testing.T) {
			before := auditStoreSnapshot(t, dir)
			var read string
			got := withAuditStore(context.Background(), tc.path, func(db *sql.DB, _ string) auditResult {
				read = auditStoreRead(t, db)
				return auditResult{outcome: "valid"}
			})
			if got.outcome != "valid" || read != tc.want {
				t.Fatalf("result = %+v, read %q; want valid and %q", got, read, tc.want)
			}
			if after := auditStoreSnapshot(t, dir); !reflect.DeepEqual(before, after) {
				t.Fatal("audit changed the folder")
			}
		})
	}
}

// withAuditTarget confirms SQLite opened Disk before reading anything, and a
// refused open releases its handle. Not parallel: it counts open files.
func TestAuditTargetChecksMainFile(t *testing.T) {
	a := filepath.Join(t.TempDir(), "audit.db")
	b := filepath.Join(t.TempDir(), "audit.db")
	auditStoreAt(t, a, "a")
	auditStoreAt(t, b, "b")
	opts := sqlitedsn.Options{Form: sqlitedsn.Literal, Policy: sqlitedsn.Snapshot}
	targetA, err := sqlitedsn.ResolveTarget(a, opts)
	if err != nil {
		t.Fatal(err)
	}
	targetB, err := sqlitedsn.ResolveTarget(b, opts)
	if err != nil {
		t.Fatal(err)
	}
	before, err := observeAuditStore(b)
	if err != nil {
		t.Fatal(err)
	}
	open, counted := sqlitetest.OpenFiles(t)
	got := withAuditTarget(context.Background(), b, before, sqlitedsn.Target{DSN: targetA.DSN, Disk: targetB.Disk}, func(db *sql.DB, _ string) auditResult {
		t.Errorf("a DSN for another file reached the scanner (it reads %q)", auditStoreRead(t, db))
		return auditResult{outcome: "valid"}
	})
	if n, _ := sqlitetest.OpenFiles(t); counted && n != open {
		t.Errorf("open files = %d after the refused open, %d before: the handle was not closed", n, open)
	}
	want := auditResult{outcome: "incomplete", diagnostics: []auditDiagnostic{{code: "store-unavailable", target: b, message: "Store is unavailable or unsafe."}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("result = %+v; want %+v", got, want)
	}
}

// A folder replaced between the observation and the resolution, by one
// holding a hard link to the same main file, never reaches the scanner. It
// runs natively on Windows (windows-sqlite), where a FileInfo's identity
// loads lazily unless the observation forces it.
func TestAuditStoreFolderReplacedBeforeResolution(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "A")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "audit.db")
	auditStoreAt(t, path, "a") // closed: no handle open inside A, no sidecars
	before, err := observeAuditStore(path)
	if err != nil || before.files[0] == nil || before.dir == nil {
		t.Fatalf("observeAuditStore = %+v, %v; want the main file and its folder", before, err)
	}
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(dir+".old", "audit.db"), path); err != nil {
		t.Fatal(err)
	}
	target, err := sqlitedsn.ResolveTarget(path, sqlitedsn.Options{Form: sqlitedsn.Literal, Policy: sqlitedsn.Snapshot})
	if err != nil {
		t.Fatal(err)
	}
	main, err := os.Lstat(target.Disk)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(main, before.files[0]) {
		t.Fatalf("fixture: Disk %s is not the observed main file; only the folder may differ", target.Disk)
	}
	ran := false
	got := withAuditTarget(context.Background(), path, before, target, func(*sql.DB, string) auditResult {
		ran = true
		return auditResult{outcome: "valid"}
	})
	if ran {
		t.Error("a replaced folder reached the scanner")
	}
	if want := auditStoreChanged(path); !reflect.DeepEqual(got, want) {
		t.Fatalf("result = %+v; want %+v", got, want)
	}
}
