package sqlitedsn

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Store openers must switch to WAL through EnableWAL and build file: URLs
// through ResolveTarget. EnableWAL
// retries the switch's SQLITE_BUSY, which busy_timeout cannot; ResolveTarget
// renders Windows paths SQLite accepts and rejects UNC paths. A raw switch, a
// hand-built file: URL, or a "file:" URI literal elsewhere reintroduces the
// bugs of #619, so this test fails on any of them in a non-test Go file
// outside this package. It reads string literals and tokens, not comments,
// and cannot see a switch or URI assembled at run time or spelled another
// way. No production file may reference sqlitedsn.FileURL either: only
// internal/sqlitetest builds a DSN that way (#891). AssertWAL in the per-opener cross-process tests still catches an
// opener that never switches; one that switches without retrying is caught
// there only statistically.
func TestStoreOpenersUseSharedHelpers(t *testing.T) {
	root := moduleRoot(t)
	var hits []string
	scanned := map[string]bool{} // files calling sqlitedsn.EnableWAL, by root-relative path
	fileURLFset := token.NewFileSet()
	testHelperDir := filepath.ToSlash(filepath.Join("internal", "sqlitetest")) + "/"
	for _, rel := range moduleGoFiles(t, root) {
		src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(src, []byte("sqlitedsn.EnableWAL(")) {
			scanned[rel] = true
		}
		for _, h := range sqliteSetupHits(src) {
			hits = append(hits, rel+":"+h)
		}
		if strings.HasPrefix(rel, testHelperDir) {
			continue
		}
		f, err := parser.ParseFile(fileURLFset, filepath.Join(root, filepath.FromSlash(rel)), src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			checkSQLiteDSNImport(t, rel, imp)
		}
		for _, pos := range refsIn(f)["sqlitedsn.FileURL"] {
			t.Errorf("%s references sqlitedsn.FileURL at %s; production openers build DSNs with sqlitedsn.ResolveTarget (#891)", rel, fileURLFset.Position(pos))
		}
	}
	if len(hits) > 0 {
		t.Errorf("raw SQLite setup outside internal/sqlitedsn (#619): switch to WAL with sqlitedsn.EnableWAL (a raw switch fails at once with SQLITE_BUSY when openers race), and build DSNs with sqlitedsn.ResolveTarget (hand-built file: URLs break on Windows):\n%s", strings.Join(hits, "\n"))
	}
	// The walk scans nothing if a skip rule swallows the root or an opener's
	// directory, and then the guard passes with a raw switch planted anywhere.
	// Pinning the known openers makes losing one as loud as adding one. A new
	// opener that calls EnableWAL needs no entry.
	for _, f := range []string{
		"cmd/golem/checkpoint_store.go",
		"cmd/golem/feedback.go",
		"cmd/golem/session.go",
		"mcp/server.go",
		"memory/open.go",
		"provider/routing_feedback_sqlite.go",
		"rag/sqlite_store.go",
		"transcript/store.go",
	} {
		if !scanned[f] {
			t.Errorf("store opener %s was not scanned or no longer calls sqlitedsn.EnableWAL; if it moved, update this census deliberately", f)
		}
	}
}

var (
	// A WAL switch anywhere in a literal (statement, schema-qualified, or a DSN
	// _pragma value), ended by ';', '&' or the end of the literal. That ending
	// lets error prefixes such as "PRAGMA journal_mode=WAL: %w" pass.
	walStatement = regexp.MustCompile(`(?i)\bjournal_mode\s*=\s*'?wal'?\s*(;|&|$)`)
	// The DSN form, _pragma=journal_mode(WAL).
	walDSNPragma = regexp.MustCompile(`(?i)journal_mode\s*\(\s*'?wal'?\s*\)`)
)

// sqliteSetupHits reports "line: what" for each WAL switch literal, each
// Scheme: "file" composite field, and each literal starting with file: in src.
func sqliteSetupHits(src []byte) []string {
	fset := token.NewFileSet()
	file := fset.AddFile("", fset.Base(), len(src))
	var s scanner.Scanner
	s.Init(file, src, nil, 0) // mode 0: comments are skipped
	var hits []string
	var prev, prev2 token.Token
	var prevLit string
	for {
		pos, tok, lit := s.Scan()
		if tok == token.EOF {
			return hits
		}
		if tok == token.STRING {
			if v, err := strconv.Unquote(lit); err == nil {
				if walStatement.MatchString(strings.TrimSpace(v)) || walDSNPragma.MatchString(v) {
					hits = append(hits, fmt.Sprintf("%d: WAL switch %s", file.Line(pos), lit))
				}
				if v == "file" && prev == token.COLON && prev2 == token.IDENT && prevLit == "Scheme" {
					hits = append(hits, fmt.Sprintf("%d: hand-built file URL", file.Line(pos)))
				}
				if strings.HasPrefix(v, "file:") {
					hits = append(hits, fmt.Sprintf("%d: file: URI literal %s", file.Line(pos), lit))
				}
			}
		}
		if tok == token.IDENT {
			prevLit = lit
		} else if tok != token.COLON {
			prevLit = ""
		}
		prev2, prev = prev, tok
	}
}

func TestSQLiteSetupHits(t *testing.T) {
	src := []byte(`package p

// PRAGMA journal_mode=WAL in a comment is fine.
var a = db.Exec("PRAGMA journal_mode=WAL")
var b = fmt.Errorf("transcript: PRAGMA journal_mode=WAL: %w", err)
var c = fmt.Errorf("PRAGMA journal_mode=WAL: %w", err)
var d = "pragma journal_mode = 'wal'; PRAGMA foreign_keys=ON"
var e = "file:x.db?_pragma=journal_mode(WAL)"
var f = url.URL{Scheme: "file", Path: p}
var g = url.URL{Scheme: "https"}
var h = map[string]string{"Scheme": "file"}
var i = "PRAGMA journal_mode"
var j = "PRAGMA foreign_keys=ON; PRAGMA journal_mode=WAL"
var k = strings.HasPrefix(p, "file:")
var l = "a file: b"
var m = q.Add("_pragma", "journal_mode=WAL")
var n = "PRAGMA main.journal_mode=WAL"
var o = "x.db?_pragma=busy_timeout(5000)&_pragma=journal_mode=WAL&mode=rwc"
`)
	got := strings.Join(sqliteSetupHits(src), "\n")
	want := strings.Join([]string{
		`4: WAL switch "PRAGMA journal_mode=WAL"`,
		`7: WAL switch "pragma journal_mode = 'wal'; PRAGMA foreign_keys=ON"`,
		`8: WAL switch "file:x.db?_pragma=journal_mode(WAL)"`,
		`8: file: URI literal "file:x.db?_pragma=journal_mode(WAL)"`,
		`9: hand-built file URL`,
		`13: WAL switch "PRAGMA foreign_keys=ON; PRAGMA journal_mode=WAL"`,
		`14: file: URI literal "file:"`,
		`16: WAL switch "journal_mode=WAL"`,
		`17: WAL switch "PRAGMA main.journal_mode=WAL"`,
		`18: WAL switch "x.db?_pragma=busy_timeout(5000)&_pragma=journal_mode=WAL&mode=rwc"`,
	}, "\n")
	if got != want {
		t.Errorf("hits:\n%s\nwant:\n%s", got, want)
	}
}

// moduleRoot walks up from the package directory to the directory holding
// go.mod.
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	for !isFile(filepath.Join(dir, "go.mod")) {
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above the package directory")
		}
		dir = parent
	}
	return dir
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// moduleGoFiles returns every non-test .go file of the module outside this
// package, root-relative and slash-separated, build-tagged files included.
// It skips hidden and "_" directories, testdata, vendor, nested modules and
// the module root's docs; a docs directory anywhere else is walked.
func moduleGoFiles(t *testing.T, root string) []string {
	t.Helper()
	self, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path == root {
				return nil
			}
			name := d.Name()
			if path == self || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" || (name == "docs" && filepath.Dir(path) == root) || name == "vendor" || isFile(filepath.Join(path, "go.mod")) {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// TestHardenedOpenersResolveDiskPath: the openers that promise private
// database files must take the file they prepare and chmod from
// ResolveTarget, and confirm before switching to WAL that SQLite opened it
// (#648, #891). provider's feedback store prepares no file but makes the same
// check in the same order (#891). Golem feedback splits the opener: its
// workspace guard resolves once, through the ResolveTarget that
// openConfiguredFeedback passes to openConfiguredFeedbackWith, and hands the
// writer that Target, so the writer checks and switches but never resolves
// (D14). Golem -rag-db calls no sqlitedsn function: it resolves once, in
// the checked read-only opener, which hands its check the file it opens
// (D16). No opener hands its resolved file to a helper that resolves it
// again (PrepareDBFile, SecureDBFiles and Golem's wrappers of them). A DSN
// paired with the raw path is the bug: the two name different files for
// file: URIs, ".." after a symlink, and a symlinked final component. This is
// a static check of references, calls and their source order in each
// opener, plus the one resolver argument openConfiguredFeedback passes, not
// a proof of control flow or argument identity. RunHardenedPaths exercises
// the openers.
//
// Resolution is counted by reference, closures included: every mention of
// a resolver, called or taken as a value (again := sqlitedsn.ResolveTarget),
// counts. A function that owns a resolution (in want, or the resolver
// openConfiguredFeedback hands on) references it exactly once, and a
// function that consumes a Target references none, so a second resolution
// beside the first fails here however it is spelled. Forbidden calls are
// counted by reference too. rag's, memory's and llm-bench's resolvers and
// the consumers they hand a Target to are in the inventory, as are Part B's
// readers (Golem audit, llm-bench -capture-db,
// feedback.NewSQLiteWeightReader); a method is
// named "Recv.method", its receiver's type name, pointer or value. A sweep
// of every non-test .go file outside this package holds the inventory to
// the code: a function or method that references ResolveTarget must be an
// inventoried owner, no package-level declaration may reference it, every
// file imports sqlitedsn under that name, and a function with a
// sqlitedsn.Target parameter references no resolution. Named mutations:
// call ResolveTarget twice in transcript.Open; reference it once more, by
// call or through a local alias, in judgeCacheRun.open or
// refuseReportCacheAlias; call it in a new function.
func TestHardenedOpenersResolveDiskPath(t *testing.T) {
	root := moduleRoot(t)
	resolveOpen := []string{"sqlitedsn.ResolveTarget", "sqlitedsn.CheckMainFile", "sqlitedsn.EnableWAL"}
	reresolve := []string{"memory.PrepareDBFile", "memory.SecureDBFiles", "PrepareDBFile", "SecureDBFiles", "prepareDBFile", "chmodDBFiles"}
	resolvers := append([]string{"sqlitedsn.ResolveTarget"}, reresolve...)
	// resolution is every resolver of an input: ResolveTarget, and the
	// resolvers an opener is handed or calls in its place.
	resolution := []string{"sqlitedsn.ResolveTarget", "resolve", "resolveJudgeCacheTarget", "diskPath"}
	type opener struct {
		file, function string
		want           []string // calls it makes outside closures, in source order
		forbid         []string // names it must not reference, closures included; "pkg." is every one of pkg's
	}
	// handsOn is the resolver a function references once without calling
	// it: the one it passes on (the resolver-argument subtest checks where).
	handsOn := map[string]string{"cmd/golem/feedback.go/openConfiguredFeedback": "sqlitedsn.ResolveTarget"}
	owns := func(o opener, name string) bool {
		return slices.Contains(o.want, name) || handsOn[o.file+"/"+o.function] == name
	}
	inventory := []opener{
		// Its resolver argument is checked below.
		{"cmd/golem/feedback.go", "openConfiguredFeedback", []string{"openConfiguredFeedbackWith"}, reresolve},
		{"cmd/golem/feedback.go", "openConfiguredFeedbackWith", []string{"resolve"}, resolvers},
		{"cmd/golem/feedback.go", "openFeedbackService", []string{"sqlitedsn.CheckMainFile", "sqlitedsn.EnableWAL"}, resolvers},
		{"cmd/golem/session.go", "openSession", resolveOpen, reresolve},
		{"mcp/server.go", "openRetrievalFeedbackWeighter", resolveOpen, reresolve},
		{"memory/open.go", "openHardenedDB", resolveOpen, reresolve},
		// memory's own resolver, behind PrepareDBFile, SecureDBFiles and
		// DefaultRecordKeyDir.
		{"memory/open.go", "diskPath", []string{"sqlitedsn.ResolveTarget"}, reresolve},
		// memory takes the record key folder from its open's Disk (#891 B2).
		{"memory/open.go", "OpenRecordStore", []string{"openRecordStore"}, append(slices.Clone(reresolve), "DefaultRecordKeyDir")},
		{"memory/open.go", "openRecordStore", []string{"open", "RecordKeyDirFor"}, append(slices.Clone(reresolve), "DefaultRecordKeyDir")},
		{"memory/open.go", "DefaultRecordKeyDir", []string{"diskPath", "RecordKeyDirFor"}, reresolve},
		{"provider/routing_feedback_sqlite.go", "OpenSQLiteFeedbackStore", resolveOpen, reresolve},
		{"transcript/store.go", "Open", resolveOpen, reresolve},
		// Golem -rag-db resolves once, inside the checked read-only opener,
		// which hands its check the file it then opens (D16).
		{"cmd/golem/retrieve_enable.go", "enableRetrieve", []string{"buildGatedRetrieverAt"}, []string{"sqlitedsn."}},
		{"cmd/golem/tools.go", "buildGatedRetrieverAt", []string{"rag.OpenSQLiteStoreReadOnlyChecked"}, []string{"sqlitedsn.", "rag.OpenSQLiteStoreReadOnly"}},
		// rag resolves once in each opener and opens that Target.
		{"rag/sqlite_store.go", "newSQLiteStore", []string{"sqlitedsn.ResolveTarget", "openReadWriteTarget"}, reresolve},
		{"rag/sqlite_store.go", "newSQLiteStoreCreatingDir", []string{"sqlitedsn.ResolveTarget", "os.MkdirAll", "openReadWriteTarget"}, reresolve},
		{"rag/sqlite_store.go", "openSQLiteStoreReadOnlyChecked", []string{"sqlitedsn.ResolveTarget", "check", "openReadOnlyTarget"}, reresolve},
		{"rag/sqlite_store.go", "openReadWriteTarget", []string{"open", "sqlitedsn.CheckMainFile", "sqlitedsn.EnableWAL"}, resolvers},
		{"rag/sqlite_store.go", "openReadOnlyTarget", []string{"open", "sqlitedsn.CheckMainFile"}, resolvers},
		// llm-bench resolves -judge-cache once: the -report guard checks
		// that Target and the run's open opens it.
		{"cmd/llm-bench/judge_cache.go", "resolveJudgeCacheTarget", []string{"sqlitedsn.ResolveTarget"}, reresolve},
		{"cmd/llm-bench/judge_cache.go", "resolveRunJudgeCache", []string{"resolveJudgeCacheTarget"}, resolvers},
		{"cmd/llm-bench/judge_cache.go", "openJudgeCache", []string{"resolveJudgeCacheTarget"}, resolvers},
		{"cmd/llm-bench/judge_cache.go", "judgeCacheRun.open", []string{"openJudgeCacheTarget"}, resolvers},
		{"cmd/llm-bench/judge_cache.go", "openJudgeCacheTarget", []string{"sqlitedsn.CheckMainFile"}, resolvers},
		{"cmd/llm-bench/main.go", "refuseReportCacheAlias", []string{"pathsAlias"}, resolvers},
		// feedback.NewSQLiteWeightReader resolves once (#891 Part B).
		{"feedback/weights.go", "NewSQLiteWeightReader", []string{"sqlitedsn.ResolveTarget", "os.Stat", "openWeightReaderTarget"}, append(slices.Clone(reresolve), "sqlitedsn.FileURL")},
		{"feedback/weights.go", "openWeightReaderTarget", []string{"sql.Open", "sqlitedsn.CheckMainFile"}, resolvers},
		// llm-bench -capture-db resolves once (#891 Part B).
		{"cmd/llm-bench/capture.go", "openCaptureDB", []string{"sqlitedsn.ResolveTarget", "os.Stat", "openCaptureTarget"}, append(slices.Clone(reresolve), "sqlitedsn.FileURL")},
		{"cmd/llm-bench/capture.go", "openCaptureTarget", []string{"sql.Open", "sqlitedsn.CheckMainFile"}, resolvers},
		{"cmd/llm-bench/capture.go", "runCapture", []string{"openCaptureDB"}, append(slices.Clone(resolvers), "os.Stat", "sqlitedsn.")},
		// Golem audit resolves its literal path once (#891 Part B).
		{"cmd/golem/audit_store.go", "withAuditStore", []string{"observeAuditStore", "sqlitedsn.ResolveTarget", "withAuditTarget"}, append(slices.Clone(reresolve), "sqlitedsn.FileURL")},
		{"cmd/golem/audit_store.go", "withAuditTarget", []string{"os.Lstat", "os.Stat", "sql.Open", "sqlitedsn.CheckMainFile"}, resolvers},
		// Golem checkpoint writer resolves once upfront and secures its resolved Disk (#931).
		{"cmd/golem/checkpoint_store.go", "openCheckpointStoreAt", resolveOpen, reresolve},
		{"cmd/golem/checkpoint_store.go", "checkpointStore.secure", []string{"memory.SecureResolvedDBFiles"}, reresolve},
		// Golem opt-in decision ledger resolves once upfront and secures its resolved Disk (ADR 0005).
		{"cmd/golem/decision_ledger_store.go", "openDecisionLedgerLocked", resolveOpen, reresolve},
		// Golem checkpoint snapshot peek/browse resolves its literal path once (#944).
		{"cmd/golem/checkpoint_store.go", "withCheckpointSnapshot", []string{"observeAuditStore", "sqlitedsn.ResolveTarget", "withCheckpointSnapshotTarget"}, append(slices.Clone(reresolve), "sqlitedsn.FileURL")},
		{"cmd/golem/checkpoint_store.go", "withCheckpointSnapshotTarget", []string{"os.Lstat", "os.Stat", "sql.Open", "sqlitedsn.CheckMainFile"}, resolvers},
		// Golem session runtime, fingerprint shared store, and index writer secure their opened Disk (#931).
		{"golem/session.go", "Runtime.threadStore", []string{"memory.OpenHardenedDBDisk", "memory.SecureResolvedDBFiles"}, reresolve},
		{"golem/session.go", "Runtime.secureThreadStore", []string{"memory.SecureResolvedDBFiles"}, reresolve},
		{"fingerprint/shared.go", "openSharedFile", []string{"memory.OpenHardenedDBDisk", "memory.SecureResolvedDBFiles"}, reresolve},
		{"fingerprint/shared.go", "securingStore.secure", []string{"memory.SecureResolvedDBFiles"}, reresolve},
		{"cmd/golem/index.go", "chmodIndexStoreDBFiles", []string{"sqlitedsn.MainFile", "memory.SecureResolvedDBFiles"}, reresolve},
		// Workbench Runs receipt ledger resolves its literal path once (#937).
		{"internal/runview/receipts.go", "Reader.scanReceiptLedger", []string{"sqlitedsn.ResolveTarget", "os.Lstat", "os.Stat", "sql.Open", "sqlitedsn.CheckMainFile"}, append(slices.Clone(reresolve), "sqlitedsn.FileURL")},
		// Its scan closure only hands disk to auditMemoryRecords; refsIn reads
		// closures.
		{"cmd/golem/audit_memory.go", "auditMemory", []string{"memoryDBPathForWorkspace", "withAuditStore"}, []string{"memory.DefaultRecordKeyDir", "memory.AuditRecords", "sqlitedsn."}},
		{"cmd/golem/audit_memory.go", "auditMemoryRecords", []string{"memory.AuditRecords"}, []string{"memory.DefaultRecordKeyDir", "memory.RecordKeyDirFor", "sqlitedsn."}},
		// Golem's memory runtime keys and secures its open's Disk (#891 B2, B5).
		{"cmd/golem/memory.go", "openMemoryDB", []string{"memory.OpenHardenedDBDisk"}, reresolve},
		{"cmd/golem/memory.go", "secureMemoryDBFiles", []string{"memory.SecureResolvedDBFiles"}, reresolve},
		{"cmd/golem/memory_records.go", "openMemoryRuntime", []string{"openMemoryDB", "openRecords", "chmodMemoryDBFiles"}, append(slices.Clone(reresolve), "memory.DefaultRecordKeyDir")},
		{"cmd/golem/memory_records.go", "openRecords", []string{"memory.RecordKeyDirFor", "newMemoryRecordStore"}, append(slices.Clone(reresolve), "memory.DefaultRecordKeyDir")},
		{"cmd/golem/memory_records.go", "appendAgentMemoryTools", nil, reresolve},
	}
	for _, opener := range inventory {
		t.Run(opener.file+"/"+opener.function, func(t *testing.T) {
			fset, body := openerBody(t, root, opener.file, opener.function)
			// Calls outside closures, for the order; references, closures
			// included, for what is counted and forbidden.
			calls, refs := callsIn(body), refsIn(body)
			for _, name := range resolution {
				switch n := len(refs[name]); {
				case owns(opener, name) && n != 1:
					t.Errorf("%s references %s %d times; it owns its input's one resolution", opener.function, name, n)
				case !owns(opener, name) && n != 0:
					t.Errorf("%s references %s at %s; it acts on a Target it was given, so it resolves nothing", opener.function, name, fset.Position(refs[name][0]))
				}
			}
			var previous token.Pos
			for _, name := range opener.want {
				var pos token.Pos
				if len(calls[name]) > 0 {
					pos = calls[name][0]
				}
				if pos == token.NoPos {
					t.Errorf("hardened opener %s does not call %s", opener.function, name)
				} else if pos < previous {
					t.Errorf("hardened opener %s calls %s out of order at %s; want %s", opener.function, name, fset.Position(pos), strings.Join(opener.want, ", "))
				}
				previous = pos
			}
			for _, name := range opener.forbid {
				for ref, pos := range refs {
					if ref == name || strings.HasSuffix(name, ".") && strings.HasPrefix(ref, name) {
						t.Errorf("hardened opener %s references %s at %s; it must act on the one Target it was given or resolved", opener.function, ref, fset.Position(pos[0]))
					}
				}
			}
		})
	}
	// Golem feedback's one resolution is the resolver openConfiguredFeedback
	// hands openConfiguredFeedbackWith, its last argument: exactly
	// sqlitedsn.ResolveTarget, not a wrapper around it or another resolver.
	t.Run("cmd/golem/feedback.go/openConfiguredFeedback resolver argument", func(t *testing.T) {
		_, body := openerBody(t, root, "cmd/golem/feedback.go", "openConfiguredFeedback")
		found := false
		ast.Inspect(body, func(node ast.Node) bool {
			if call, ok := node.(*ast.CallExpr); ok && calleeName(call.Fun) == "openConfiguredFeedbackWith" && len(call.Args) > 0 {
				found = found || calleeName(call.Args[len(call.Args)-1]) == "sqlitedsn.ResolveTarget"
			}
			return true
		})
		if !found {
			t.Error("openConfiguredFeedback does not pass sqlitedsn.ResolveTarget as openConfiguredFeedbackWith's resolver")
		}
	})
	// The sweep: no resolution outside the inventory, and none in a
	// function handed a Target.
	t.Run("every ResolveTarget reference is inventoried and no Target consumer resolves", func(t *testing.T) {
		owners := map[string]bool{}
		for _, o := range inventory {
			owners[o.file+"/"+o.function] = owns(o, "sqlitedsn.ResolveTarget")
		}
		consumerForbid := append(slices.Clone(resolution), reresolve...)
		seen := map[string]bool{} // functions the sweep saw reference ResolveTarget
		fset := token.NewFileSet()
		for _, rel := range moduleGoFiles(t, root) {
			f, err := parser.ParseFile(fset, filepath.Join(root, filepath.FromSlash(rel)), nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, imp := range f.Imports {
				checkSQLiteDSNImport(t, rel, imp)
			}
			for _, decl := range f.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok {
					if pos := refsIn(decl)["sqlitedsn.ResolveTarget"]; len(pos) > 0 {
						t.Errorf("%s references sqlitedsn.ResolveTarget at package level, where no inventoried function holds it; resolve inside an inventoried owner", fset.Position(pos[0]))
					}
					continue
				}
				if fn.Body == nil {
					continue
				}
				key := rel + "/" + funcName(fn)
				refs := refsIn(fn.Body)
				if pos := refs["sqlitedsn.ResolveTarget"]; len(pos) > 0 {
					seen[key] = true
					if !owners[key] {
						t.Errorf("%s references sqlitedsn.ResolveTarget at %s but is no inventoried owner; add it to the inventory, which holds each owner to one reference", key, fset.Position(pos[0]))
					}
				}
				if takesTarget(fn) {
					for _, name := range consumerForbid {
						if pos := refs[name]; len(pos) > 0 {
							t.Errorf("%s takes a sqlitedsn.Target but references %s at %s; it acts on the Target it was given, so it resolves nothing", key, name, fset.Position(pos[0]))
						}
					}
				}
			}
		}
		for _, o := range inventory {
			if key := o.file + "/" + o.function; owners[key] && !seen[key] {
				t.Errorf("the sweep saw no sqlitedsn.ResolveTarget reference in inventoried owner %s; a skip rule may have swallowed its file", key)
			}
		}
	})
}

// openerBody parses file, relative to the module root, and returns the body
// of its top-level function or method named function (funcName).
func openerBody(t *testing.T, root, file, function string) (*token.FileSet, *ast.BlockStmt) {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filepath.Join(root, filepath.FromSlash(file)), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, decl := range f.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && funcName(fn) == function {
			return fset, fn.Body
		}
	}
	t.Fatalf("hardened opener %s was not found; update the inventory if it moved", function)
	return nil, nil
}

// funcName is fn's name as the inventory spells it: "Func" for a function,
// "Recv.method" for a method, Recv being its receiver's type name, pointer
// or value.
func funcName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	typ := fn.Recv.List[0].Type
	if star, ok := typ.(*ast.StarExpr); ok {
		typ = star.X
	}
	switch g := typ.(type) { // a generic receiver, T[P] or T[P, Q]
	case *ast.IndexExpr:
		typ = g.X
	case *ast.IndexListExpr:
		typ = g.X
	}
	return calleeName(typ) + "." + fn.Name.Name
}

// callsIn is every call in node outside closures with a name (calleeName),
// by that name, in source order.
func callsIn(node ast.Node) map[string][]token.Pos {
	calls := map[string][]token.Pos{}
	ast.Inspect(node, func(n ast.Node) bool {
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		if call, ok := n.(*ast.CallExpr); ok {
			if name := calleeName(call.Fun); name != "" {
				calls[name] = append(calls[name], call.Pos())
			}
		}
		return true
	})
	return calls
}

// refsIn is every reference in node, closures included, by name, in source
// order, called or not: a selector on an identifier as "pkg.Name"
// (calleeName), any other identifier as "Name". Such a selector's parts are
// not counted again, and of any other selector only the operand is read, so
// a field or method named like a resolver is no reference to it.
func refsIn(node ast.Node) map[string][]token.Pos {
	refs := map[string][]token.Pos{}
	var visit func(ast.Node) bool
	visit = func(n ast.Node) bool {
		switch e := n.(type) {
		case *ast.SelectorExpr:
			if name := calleeName(e); name != "" {
				refs[name] = append(refs[name], e.Pos())
			} else {
				ast.Inspect(e.X, visit)
			}
			return false
		case *ast.Ident:
			refs[e.Name] = append(refs[e.Name], e.Pos())
		}
		return true
	}
	ast.Inspect(node, visit)
	return refs
}

// takesTarget reports whether a parameter of fn is a sqlitedsn.Target or a
// pointer to one.
func takesTarget(fn *ast.FuncDecl) bool {
	for _, field := range fn.Type.Params.List {
		typ := field.Type
		if star, ok := typ.(*ast.StarExpr); ok {
			typ = star.X
		}
		if calleeName(typ) == "sqlitedsn.Target" {
			return true
		}
	}
	return false
}

// calleeName is "pkg.Func" for a selector on an identifier, "Func" for an
// identifier, and "" for anything else.
func calleeName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		if pkg, ok := e.X.(*ast.Ident); ok {
			return pkg.Name + "." + e.Sel.Name
		}
	}
	return ""
}

// checkSQLiteDSNImport fails when a production file imports internal/sqlitedsn
// under any name but sqlitedsn. The path is compared unquoted, so a raw-string
// (backtick) path cannot hide an alias or dot import from the selector scans,
// which read the name sqlitedsn. A path that does not unquote is an error, not
// a skip.
func checkSQLiteDSNImport(t *testing.T, rel string, imp *ast.ImportSpec) {
	t.Helper()
	path, err := strconv.Unquote(imp.Path.Value)
	if err != nil {
		t.Errorf("%s has an import path %s that does not unquote: %v", rel, imp.Path.Value, err)
		return
	}
	if path == "github.com/kstruzzieri/go-llm/internal/sqlitedsn" && imp.Name != nil && imp.Name.Name != "sqlitedsn" {
		t.Errorf("%s imports sqlitedsn as %s; import it as sqlitedsn, the name this guard reads", rel, imp.Name.Name)
	}
}
