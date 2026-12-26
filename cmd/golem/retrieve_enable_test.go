package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
	"github.com/kstruzzieri/go-llm/provider"
)

// seedIndex builds a per-workspace DB (vsid) + a valid sidecar at the auto paths.
func seedIndex(t *testing.T, dbPath, workspaceID, vsid string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
	store, idx := buildTestIndexer(t, dbPath, vsid)
	var out strings.Builder
	executeIndex(context.Background(), indexJob{
		indexer: idx, store: store, root: root, dbPath: dbPath,
		sidecarPath: sidecarPath(dbPath), workspaceID: workspaceID,
		requestedModel: vsid, out: &out,
	})
	_ = store.Close()
}

func TestEnableRetrieve_NoRagSuppressesNotice(t *testing.T) {
	got := enableRetrieve(context.Background(), embedCfg(), &provider.Router{}, retrieveOpts{noRag: true})
	if got.reader != nil {
		t.Error("no-rag should register no retrieval generation")
	}
	if !got.suppressNotice {
		t.Error("no-rag should suppress the generic no-index notice")
	}
}

// resolvedDisk is the file SQLite opens for p under o, the path a problem
// names.
func resolvedDisk(t *testing.T, p string, o sqlitedsn.Options) string {
	t.Helper()
	target, err := sqlitedsn.ResolveTarget(p, o)
	if err != nil {
		t.Fatal(err)
	}
	return target.Disk
}

// An automatic-index path that failed validation is no path: discovery must
// not read an index pointer relative to the working directory (an unrelated
// .active.json there), and the data-directory problem stands alone. An
// explicit -rag-db is still opened.
func TestEnableRetrieve_RefusedAutoPathSkipsDiscovery(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile(".active.json", []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := enableRetrieve(context.Background(), embedCfg(), &provider.Router{}, retrieveOpts{})
	if got.reader != nil || got.issue != nil || !got.suppressNotice {
		t.Errorf("refused auto path = reader %v, issue %+v, suppressNotice %v; want nothing but a suppressed notice",
			got.reader != nil, got.issue, got.suppressNotice)
	}
	missing := filepath.Join(t.TempDir(), "missing.db")
	got = enableRetrieve(context.Background(), embedCfg(), &provider.Router{}, retrieveOpts{ragDB: missing})
	if got.issue == nil || got.issue.kind != retrieveNotFound {
		t.Errorf("explicit -rag-db issue = %+v, want not found", got.issue)
	}
}

func TestEnableRetrieve_ExplicitPathAndURI(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0") // not a limit test
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	const file = "source #1%.db"
	target := filepath.Join(dir, file)
	seedIndex(t, target, "workspace:k", "ollama/nomic")
	removeSQLiteSidecars(t, target)
	regular := filepath.Join(dir, "regular") // an ordinary file, walked as a directory below
	if err := os.WriteFile(regular, []byte("regular"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := dirNames(t, dir)
	u, err := sqlitedsn.FileURL(target)
	if err != nil {
		t.Fatal(err)
	}
	// The read-only opener overrides mode and cache.
	u.RawQuery = "mode=memory&cache=shared&opaque=SYNTH_OPTION"
	for _, input := range []string{file, u.String(), golemFileURI(file) + "?mode=ro"} {
		result := enableRetrieve(t.Context(), embedCfg(), &provider.Router{}, retrieveOpts{ragDB: input})
		if result.reader == nil {
			t.Fatalf("open %q: issue %+v", input, result.issue)
		}
		if err := result.reader.closeAfterDrain(); err != nil {
			t.Fatal(err)
		}
		if result.issue != nil || result.line != "retrieve: rag-db "+displayField(target) {
			t.Errorf("open %q: issue %+v, disclosure %q; want only the resolved path", input, result.issue, result.line)
		}
	}
	// refused asserts input is refused with kind at path (the file the check
	// saw, "" when the resolver refused the value), and that its entry, at
	// both verbose settings, never shows the value's query. It returns the
	// issue's detail.
	refused := func(cfg *config.Config, input string, kind retrieveIssueKind, path string) string {
		t.Helper()
		result := enableRetrieve(t.Context(), cfg, &provider.Router{}, retrieveOpts{ragDB: input})
		if result.reader != nil {
			_ = result.reader.closeAfterDrain()
		}
		if result.reader != nil || result.issue == nil || result.issue.kind != kind || result.issue.path != path {
			t.Errorf("open %q: reader %v, issue %+v; want kind %v at %q", input, result.reader != nil, result.issue, kind, path)
			return ""
		}
		for _, verbose := range []bool{false, true} {
			text := renderNeedsAttention(consoleStyle{false, 200}, []attentionEntry{result.issue.problem(loadedFacts)}, verbose, "")
			if strings.Contains(text, "SYNTH_OPTION") {
				t.Errorf("open %q, verbose %v: the entry shows the value's query:\n%s", input, verbose, text)
			}
		}
		return result.issue.detail
	}
	// Values the resolver refuses name no file (spec section 9.2): a repeated
	// mode, a caller pragma.
	for _, query := range []string{"mode=memory&mode=rwc&opaque=SYNTH_OPTION", "_pragma=busy_timeout(100)&opaque=SYNTH_OPTION"} {
		u.RawQuery = query
		refused(embedCfg(), u.String(), retrieveUnreadable, "")
	}
	// Two failures: the resolver's refusal is reported before the missing
	// embedding configuration.
	u.RawQuery = "mode=memory&mode=rwc&opaque=SYNTH_OPTION"
	refused(&config.Config{Models: embedCfg().Models}, u.String(), retrieveUnreadable, "")
	// After a successful resolution, a missing file and a directory are named.
	for _, tc := range []struct {
		name string
		kind retrieveIssueKind
	}{{"missing.db", retrieveNotFound}, {".", retrieveDirectory}} {
		path := filepath.Join(dir, tc.name)
		u, err := sqlitedsn.FileURL(path)
		if err != nil {
			t.Fatal(err)
		}
		u.RawQuery = "mode=ro&opaque=SYNTH_OPTION"
		detail := refused(embedCfg(), u.String(), tc.kind, path)
		// The stat's words name the resolved file, never the value.
		if tc.kind == retrieveNotFound {
			if want := statDetail(t, path); detail != want {
				t.Errorf("open %q: detail %q, want %q", u.String(), detail, want)
			}
		}
	}
	if runtime.GOOS != "windows" { // a drive root ends in a separator; Windows walks nothing
		// The root-directory refusal is ReadWrite-only: / resolves and is
		// a directory.
		refused(embedCfg(), "/", retrieveDirectory, "/")
		// A failed walk (lstat of regular/child: not a directory) names no
		// file; its detail may show the walked pathname, never the query.
		walk := golemFileURI(filepath.Join(regular, "child")) + "?opaque=SYNTH_OPTION"
		refused(embedCfg(), walk, retrieveUnreadable, "")
		// The refusal is the walk's, not an earlier refusal of the query.
		if _, _, _, disk, err := buildGatedRetrieverAt(t.Context(), embedCfg(), &provider.Router{}, walk, nil, retrieveOpts{}); disk != "" || !errors.Is(err, syscall.ENOTDIR) {
			t.Errorf("open %q: disk %q, error %v; want the walk's ENOTDIR and no file", walk, disk, err)
		}
	}
	if after := dirNames(t, dir); !reflect.DeepEqual(after, before) {
		t.Errorf("%s holds %v after the opens, want %v", dir, after, before)
	}
	assertNoSQLiteSidecars(t, target)
}

// statDetail is safeCause's words for a stat of p: the OS's op, path and
// errno.
func statDetail(t *testing.T, p string) string {
	t.Helper()
	_, err := os.Stat(p)
	var pe *fs.PathError
	if !errors.As(err, &pe) {
		t.Fatalf("os.Stat(%q) = %v, want a path error", p, err)
	}
	return pe.Op + " " + pe.Path + ": " + pe.Err.Error()
}

// The automatic index's generation opener stats the file it resolved but
// names a missing generation as golem found it, as before #891; an explicit
// -rag-db names the resolved file, the one the check saw (D16).
func TestBuildGatedRetriever_GenerationKeepsItsSpelling(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows resolves paths lexically: the spellings agree")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	physical := filepath.Join(root, "physical")
	if err := os.Mkdir(physical, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(physical, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	gen := filepath.Join(root, "link", "missing.db") // a missing leaf under a symlinked parent
	resolved := filepath.Join(physical, "missing.db")
	_, _, _, err = buildGatedRetriever(t.Context(), embedCfg(), &provider.Router{}, gen, nil, nil, false, nil, nil)
	if want := fmt.Sprintf("golem: rag-db %q: %s", gen, statDetail(t, gen)); err == nil || !errors.Is(err, fs.ErrNotExist) || err.Error() != want {
		t.Errorf("generation error = %v, want %q wrapping fs.ErrNotExist", err, want)
	}
	if issue := stageIssue(err, false, ""); issue.kind != retrieveNotFound || issue.detail != statDetail(t, gen) {
		t.Errorf("generation issue = %+v, want not found, detail %q", issue, statDetail(t, gen))
	}
	result := enableRetrieve(t.Context(), embedCfg(), &provider.Router{}, retrieveOpts{ragDB: gen})
	if result.issue == nil || result.issue.kind != retrieveNotFound || result.issue.path != resolved || result.issue.detail != statDetail(t, resolved) {
		t.Errorf("explicit issue = %+v, want not found at %q, detail %q", result.issue, resolved, statDetail(t, resolved))
	}
}

// dirNames is the sorted names in dir.
func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestEnableRetrieve_ExplicitSymlinkBeforeParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows resolves parent components lexically")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	nested := filepath.Join(root, "physical", "nested")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(nested, "link"); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "physical", "source.db")
	seedIndex(t, target, "workspace:k", "ollama/nomic")
	// Lexical cleaning would instead open root/source.db.
	for _, input := range []string{"link/../source.db", "file:link/../source.db?mode=ro"} {
		result := enableRetrieve(t.Context(), embedCfg(), &provider.Router{}, retrieveOpts{ragDB: input})
		if result.reader == nil {
			t.Fatalf("open %q: issue %+v", input, result.issue)
		}
		if err := result.reader.closeAfterDrain(); err != nil {
			t.Fatal(err)
		}
		if result.line != "retrieve: rag-db "+displayField(target) {
			t.Errorf("open %q: disclosure %q, want target %q", input, result.line, target)
		}
	}
}

func TestEnableRetrieve_AutoRegistersOnMatch(t *testing.T) {
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "indexes", "k.db")
	seedIndex(t, dbPath, "workspace:k", "ollama/nomic")
	removeSQLiteSidecars(t, dbPath)

	got := enableRetrieve(context.Background(), embedCfg(), &provider.Router{}, retrieveOpts{
		autoDBPath: dbPath, workspaceID: "workspace:k",
	})
	if got.reader == nil {
		t.Fatalf("auto index with matching vsid should register; issue=%+v", got.issue)
	}
	if !strings.Contains(got.line, "auto index") {
		t.Errorf("startup line = %q, want auto-index disclosure", got.line)
	}
	assertNoSQLiteSidecars(t, dbPath)
}

func TestEnableRetrieve_AutoDisablesOnMismatch(t *testing.T) {
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "indexes", "k.db")
	seedIndex(t, dbPath, "workspace:k", "ollama/OLD")

	got := enableRetrieve(context.Background(), embedCfg(), &provider.Router{}, retrieveOpts{
		autoDBPath: dbPath, workspaceID: "workspace:k",
	})
	if got.reader != nil {
		t.Error("mismatched auto index must not register retrieve")
	}
	want := retrieveIssue{kind: retrieveMismatch, stored: "ollama/OLD", expected: []string{"ollama/nomic"}}
	if got.issue == nil || !reflect.DeepEqual(*got.issue, want) {
		t.Fatalf("issue = %+v, want %+v", got.issue, want)
	}
	if fix := partsText(got.issue.problem(repairFacts{}).fix); !strings.Contains(fix, "golem index -full") {
		t.Errorf("auto mismatch repair should suggest -full: %q", fix)
	}
	if !got.suppressNotice {
		t.Error("a disabled-but-present auto index must suppress the contradictory generic no-index notice")
	}
}

func TestEnableRetrieve_AutoRejectsIncompleteLegacyIndex(t *testing.T) {
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "indexes", "k.db")
	// Build the DB but DELETE the sidecar (copied/foreign DB).
	seedIndex(t, dbPath, "workspace:k", "ollama/nomic")
	if err := os.Remove(sidecarPath(dbPath)); err != nil {
		t.Fatal(err)
	}
	got := enableRetrieve(context.Background(), embedCfg(), &provider.Router{}, retrieveOpts{
		autoDBPath: dbPath, workspaceID: "workspace:k",
	})
	if got.reader != nil {
		t.Error("auto-discovery without a valid sidecar must not register")
	}
	// The stage is the generation lookup, refused as an incomplete legacy
	// index; the issue keeps no machine text.
	if _, err := resolveActiveGeneration(context.Background(), dbPath, "workspace:k"); err == nil || !strings.Contains(err.Error(), "incomplete legacy index") {
		t.Fatalf("lookup err = %v, want incomplete legacy index", err)
	}
	if got.issue == nil || !reflect.DeepEqual(*got.issue, retrieveIssue{kind: retrieveUnreadable}) {
		t.Errorf("issue = %+v, want the automatic index unreadable", got.issue)
	}
	if !got.suppressNotice {
		t.Error("specific invalid-index warning must suppress the contradictory generic notice")
	}
}

func TestEnableRetrieve_ExplicitMismatchHintHasNoFull(t *testing.T) {
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "explicit.db")
	seedIndex(t, dbPath, "workspace:ignored", "ollama/OLD")

	got := enableRetrieve(context.Background(), embedCfg(), &provider.Router{}, retrieveOpts{
		ragDB: dbPath,
	})
	if got.reader != nil {
		t.Error("explicit -rag-db with mismatched vsid must not register")
	}
	want := retrieveIssue{kind: retrieveMismatch, explicit: true, path: resolvedDisk(t, dbPath, sqlitedsn.Options{Form: sqlitedsn.Preserving, Policy: sqlitedsn.Snapshot}), stored: "ollama/OLD", expected: []string{"ollama/nomic"}}
	if got.issue == nil || !reflect.DeepEqual(*got.issue, want) {
		t.Fatalf("issue = %+v, want %+v", got.issue, want)
	}
	if e := entryTextOf(got.issue.problem(repairFacts{})); strings.Contains(e.headline+e.reason+e.fix, "golem index -full") {
		t.Errorf("explicit -rag-db mismatch must NOT suggest golem index -full: %+v", e)
	}
}

func TestEnableRetrieve_ExplicitLegacyEmbeddingFormatRefusesWithoutMutation(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "explicit.db")
	seedIndex(t, dbPath, "workspace:ignored", "ollama/nomic")
	rewriteEmbeddingsAsLegacyJSON(t, dbPath)
	want, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	got := enableRetrieve(context.Background(), embedCfg(), &provider.Router{}, retrieveOpts{ragDB: dbPath})
	if got.reader != nil || got.issue == nil || !reflect.DeepEqual(*got.issue, retrieveIssue{kind: retrieveFormat, explicit: true, path: resolvedDisk(t, dbPath, sqlitedsn.Options{Form: sqlitedsn.Preserving, Policy: sqlitedsn.Snapshot})}) {
		t.Fatalf("explicit legacy result = %+v, issue %+v", got, got.issue)
	}
	if reason := partsText(got.issue.problem(repairFacts{}).reason); !strings.Contains(reason, "will not migrate") {
		t.Fatalf("reason = %q, want no-migration guidance", reason)
	}
	// The stage's machine text still names the format.
	if _, _, _, err := buildGatedRetriever(context.Background(), embedCfg(), &provider.Router{}, dbPath, expectedVectorSpaces(embedCfg()), nil, false, nil, nil); err == nil || !strings.Contains(err.Error(), "legacy-json-f64") || !strings.Contains(err.Error(), "will not") {
		t.Fatalf("stage err = %v, want format and no-migration guidance", err)
	}
	after, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, want) {
		t.Fatal("explicit legacy -rag-db was mutated")
	}
	assertNoSQLiteSidecars(t, dbPath)
}

func TestEnableRetrieve_ManagedPointerAdmission(t *testing.T) {
	for _, mode := range []string{"repoint", "retire", "missing", "malformed", "directory", "workspace", "schema", "legacy", "legacy symlink", "explicit", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "k.db")
			gen := publishTestGeneration(t, dbPath, "workspace:k", strings.Repeat("a", 32))
			opts := retrieveOpts{autoDBPath: dbPath, workspaceID: "workspace:k"}
			if strings.HasPrefix(mode, "legacy") {
				if err := os.Remove(activePointerPath(dbPath)); err != nil {
					t.Fatal(err)
				}
				seedIndex(t, dbPath, "workspace:k", "ollama/nomic")
				removeSQLiteSidecars(t, dbPath)
			}
			if mode == "explicit" {
				opts.ragDB = gen.dbPath
			}
			got := enableRetrieve(context.Background(), embedCfg(), &provider.Router{}, opts)
			if got.reader == nil {
				t.Fatal("reader not discovered")
			}
			delegateTool, delegate := newCountingRetrieveTool("chunks")
			got.reader.tool = delegateTool
			ready := newReadyRetrieve()
			ready.install(got.reader)
			t.Cleanup(func() { _ = ready.close() })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if result, err := ready.liveTool().Invoke(ctx, json.RawMessage(`{"query":"q"}`)); err != nil || result.Content != "chunks" {
				t.Fatal("valid reader not admitted")
			}
			switch mode {
			case "repoint":
				// No SQLite generation exists for this pointer: admission reads only JSON.
				err := publishActiveGeneration(ctx, dbPath, activeGenerationPointer{SchemaVersion: 1, WorkspaceID: "workspace:k", Generation: strings.Repeat("b", 32)}, nil)
				if err != nil {
					t.Fatal(err)
				}
			case "retire", "explicit":
				if err := retireActiveGeneration(ctx, dbPath, "workspace:k"); err != nil {
					t.Fatal(err)
				}
			case "missing":
				if err := os.Remove(activePointerPath(dbPath)); err != nil {
					t.Fatal(err)
				}
			case "directory":
				if err := os.Remove(activePointerPath(dbPath)); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(activePointerPath(dbPath), 0o700); err != nil {
					t.Fatal(err)
				}
			case "legacy symlink":
				if err := os.Symlink(filepath.Join(t.TempDir(), "missing"), activePointerPath(dbPath)); err != nil {
					t.Fatal(err)
				}
			case "workspace", "schema":
				p := activeGenerationPointer{SchemaVersion: 1, WorkspaceID: "workspace:k", Generation: gen.id}
				if mode == "workspace" {
					p.WorkspaceID = "other"
				} else {
					p.SchemaVersion = 2
				}
				data, err := json.Marshal(p)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(activePointerPath(dbPath), data, 0o600); err != nil {
					t.Fatal(err)
				}
			case "cancel":
				cancel()
			default:
				if err := os.WriteFile(activePointerPath(dbPath), []byte("bad JSON"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			result, err := ready.liveTool().Invoke(ctx, json.RawMessage(`{"query":"q"}`))
			if err != nil {
				t.Fatal("admission returned an error instead of an observation")
			}
			if mode == "explicit" || mode == "cancel" {
				if result.Content != "chunks" || !ready.hasReader() {
					t.Error("unaffected reader was detached")
				}
			} else {
				if delegate.calls.Load() != 1 || ready.hasReader() {
					t.Error("stale managed reader admitted a call")
				}
				assertNamesFileTools(t, result.Content)
			}
		})
	}
}

func TestRun_ManagedReaderAdmissionWithNoAutoIndex(t *testing.T) {
	for _, mode := range []string{"startup", "no-auto-index", "explicit"} {
		t.Run(mode, func(t *testing.T) {
			configPath, root := writeGroundingRunConfig(t, false)
			root, err := filepath.EvalSymlinks(root)
			if err != nil {
				t.Fatal(err)
			}
			dbPath, workspaceID, err := indexDBPathForWorkspace(os.Getenv, root)
			if err != nil {
				t.Fatal(err)
			}
			seedIndex(t, dbPath, workspaceID, "test/qwen3-embedding:8b")
			removeSQLiteSidecars(t, dbPath)
			// Automatic retrieval mounts only under Trusted (#387).
			args := []string{"-config", configPath, "-root", root, "-profile", "trusted", "-no-probe", "-no-cap-probe", "-no-session", "-no-memory", "-no-project-context"}
			if mode == "no-auto-index" {
				args = append(args, "-no-auto-index")
			}
			if mode == "explicit" {
				args = append(args, "-rag-db", dbPath)
			}
			stdin, stdout, stderr := runTestFiles(t)
			stop := errors.New("startup admission checked")
			err = run(args, stdin, stdout, stderr, runHooks{
				startAutoIndex: func() func() { return func() {} },
				afterSessionReady: func(sess *replSession) error {
					ready := sess.retrieval
					if ready == nil {
						t.Error("startup did not register reader controller")
						return stop
					}
					delegateTool, delegate := newCountingRetrieveTool("chunks")
					ready.mu.Lock()
					if ready.reader == nil {
						ready.mu.Unlock()
						t.Error("startup reader missing")
						return stop
					}
					ready.reader.tool = delegateTool
					ready.mu.Unlock()
					if err := retireActiveGeneration(context.Background(), dbPath, workspaceID); err != nil {
						t.Error("retirement setup failed")
						return stop
					}
					result, invokeErr := ready.liveTool().Invoke(context.Background(), json.RawMessage(`{"query":"q"}`))
					if invokeErr != nil {
						t.Error("admission did not return an observation")
					}
					if mode == "explicit" {
						if result.Content != "chunks" {
							t.Error("explicit database was bound to managed pointer")
						}
					} else if delegate.calls.Load() != 0 || result.Content != testUnavailableRetrieveMessage {
						t.Error("managed startup reader ignored pointer retirement")
					}
					return stop
				},
			})
			if !errors.Is(err, stop) {
				t.Error("run did not reach startup admission check")
			}
		})
	}
}

// #857: a partial auto index is typed where autoGenerationLine reads it, with
// the same source and error counts; a complete one is not partial.
func TestEnableRetrievePartialIsTyped(t *testing.T) {
	for _, errs := range []int{0, 3} {
		dbPath := filepath.Join(t.TempDir(), "indexes", "k.db")
		seedIndex(t, dbPath, "workspace:k", "ollama/nomic")
		if errs > 0 {
			sc, err := readSidecar(sidecarPath(dbPath))
			if err != nil {
				t.Fatal(err)
			}
			sc.Status, sc.ErrorCount = "partial", errs
			if err := writeSidecar(sidecarPath(dbPath), sc); err != nil {
				t.Fatal(err)
			}
		}
		got := enableRetrieve(context.Background(), embedCfg(), &provider.Router{}, retrieveOpts{autoDBPath: dbPath, workspaceID: "workspace:k"})
		if got.reader == nil {
			t.Fatalf("index not admitted: %+v", got.issue)
		}
		t.Cleanup(func() { _ = got.reader.closeAfterDrain() })
		switch {
		case errs == 0 && got.partial != nil:
			t.Errorf("complete index reported partial: %+v", *got.partial)
		case errs > 0 && (got.partial == nil || *got.partial != indexPartial{sources: 1, errors: errs}):
			t.Errorf("partial = %v, want {1 %d}; line %q", got.partial, errs, got.line)
		}
	}
	// The entry: counts, the consequence and a repair with no path or flag.
	e := entryTextOf(indexPartial{sources: 1, errors: 2}.problem())
	if want := (entryText{headline: "the auto index is partial: 1 source, 2 errors in the last run", consequence: "Retrieval uses the partial index.",
		fix: "rerun golem index for this workspace (see docs/golem.md, Workspace RAG index)"}); e != want {
		t.Errorf("entry = %+v, want %+v", e, want)
	}
}
