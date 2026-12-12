package main

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
	"github.com/kstruzzieri/go-llm/internal/sqlitetest"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/rag"
)

// These cover the retrieval, grounding and -progressive problems (#857 PR 3,
// rows C7-C12) and the retired notice batch.

// loadedFacts are repair facts for a loaded config at a fixed path.
var loadedFacts = repairFacts{configPath: "~/models.json", loaded: true}

// retrieveEntry is rr's retrieval problem, flattened.
func retrieveEntry(t *testing.T, rr retrieveResult) entryText {
	t.Helper()
	if rr.issue == nil {
		t.Fatal("no retrieval issue")
	}
	return entryTextOf(rr.issue.problem(loadedFacts))
}

// seededExplicit is a one-source index at a -rag-db path, built for vsid.
func seededExplicit(t *testing.T, vsid string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "explicit.db")
	seedIndex(t, p, "workspace:ignored", vsid)
	removeSQLiteSidecars(t, p)
	return p
}

// execIndex runs stmts on the index at p, then checkpoints it so the
// read-only immutable opener sees them.
func execIndex(t *testing.T, p string, mutate func(*rag.SQLiteStore), stmts ...string) {
	t.Helper()
	store, err := rag.NewSQLiteStore(p)
	if err != nil {
		t.Fatal(err)
	}
	if mutate != nil {
		mutate(store)
	}
	for _, s := range append(stmts, `PRAGMA wal_checkpoint(TRUNCATE)`) {
		if _, err := store.DB().Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	removeSQLiteSidecars(t, p)
}

const retrievalOff = "Golem uses file and search tools instead."

// sqliteWith is a SQLite file named name holding only what ddl creates.
func sqliteWith(t *testing.T, name, ddl string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	db, err := sql.Open("sqlite", sqlitetest.FileURI(t, p, ""))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ddl); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return p
}

// C7: each stage that keeps retrieval off at startup is one problem naming
// the index the user can act on; the stage's machine text never reaches it.
func TestRetrieveStartupStages(t *testing.T) {
	autoFix := "rebuild it with golem index -full"
	checkFix := func(p string) string { return "check " + p + ", or drop -rag-db" }
	opened := func(p string) string { return "retrieval is off: -rag-db " + p + " could not be opened" }
	// The entry names the path as field shows it (quoted when it holds a
	// backslash or a space, as a Windows path does).
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) (*config.Config, retrieveOpts)
		kind  retrieveIssueKind // the stage reached
		want  func(path string) entryText
	}{
		{name: "no embedding config", setup: func(t *testing.T) (*config.Config, retrieveOpts) {
			return &config.Config{Models: embedCfg().Models}, retrieveOpts{ragDB: seededExplicit(t, "ollama/nomic")}
		}, kind: retrieveNoEmbedding, want: func(string) entryText {
			return entryText{headline: "retrieval is off: no embedding model is configured", consequence: retrievalOff, fix: "set defaults.embedding in ~/models.json"}
		}},
		{name: "pointer lookup", setup: func(t *testing.T) (*config.Config, retrieveOpts) {
			db := filepath.Join(t.TempDir(), "indexes", "k.db")
			if err := os.MkdirAll(activePointerPath(db), 0o700); err != nil {
				t.Fatal(err)
			}
			return embedCfg(), retrieveOpts{autoDBPath: db, workspaceID: "workspace:k"}
		}, kind: retrieveUnreadable, want: func(string) entryText {
			return entryText{headline: "retrieval is off: the automatic workspace index could not be opened", consequence: retrievalOff, fix: autoFix}
		}},
		{name: "not found", setup: func(t *testing.T) (*config.Config, retrieveOpts) {
			return embedCfg(), retrieveOpts{ragDB: filepath.Join(t.TempDir(), "missing.db")}
		}, kind: retrieveNotFound, want: func(p string) entryText {
			return entryText{headline: opened(p), reason: "It does not exist.", consequence: retrievalOff, fix: checkFix(p)}
		}},
		{name: "directory", setup: func(t *testing.T) (*config.Config, retrieveOpts) {
			return embedCfg(), retrieveOpts{ragDB: t.TempDir()}
		}, kind: retrieveDirectory, want: func(p string) entryText {
			return entryText{headline: opened(p), reason: "It is a directory, not an index file.", consequence: retrievalOff, fix: checkFix(p)}
		}},
		{name: "unreadable", setup: func(t *testing.T) (*config.Config, retrieveOpts) {
			p := filepath.Join(t.TempDir(), "garbage.db")
			if err := os.WriteFile(p, []byte("MARKBODY is not a database at all, not even close"), 0o600); err != nil {
				t.Fatal(err)
			}
			return embedCfg(), retrieveOpts{ragDB: p}
		}, kind: retrieveUnreadable, want: func(p string) entryText {
			return entryText{headline: opened(p), consequence: retrievalOff, fix: checkFix(p)}
		}},
		{name: "stats", setup: func(t *testing.T) (*config.Config, retrieveOpts) {
			return embedCfg(), retrieveOpts{ragDB: sqliteWith(t, "stats.db", `CREATE TABLE other (x TEXT)`)}
		}, kind: retrieveStats, want: func(p string) entryText {
			return entryText{headline: opened(p), reason: "Its stats could not be read.", consequence: retrievalOff, fix: checkFix(p)}
		}},
		{name: "wrong format", setup: func(t *testing.T) (*config.Config, retrieveOpts) {
			p := seededExplicit(t, "ollama/nomic")
			rewriteEmbeddingsAsLegacyJSON(t, p)
			return embedCfg(), retrieveOpts{ragDB: p}
		}, kind: retrieveFormat, want: func(p string) entryText {
			return entryText{headline: opened(p), reason: "Its embeddings use a format golem will not migrate.", consequence: retrievalOff,
				fix: "rebuild " + p + " in packed float32 format"}
		}},
		{name: "vector-space probe", setup: func(t *testing.T) (*config.Config, retrieveOpts) {
			return embedCfg(), retrieveOpts{ragDB: sqliteWith(t, "probe.db", `CREATE TABLE chunks (id TEXT, source TEXT, embedding BLOB)`)}
		}, kind: retrieveVectorSpaces, want: func(p string) entryText {
			return entryText{headline: opened(p), reason: "Its vector spaces could not be read.", consequence: retrievalOff, fix: checkFix(p)}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, opts := tc.setup(t)
			rr := enableRetrieve(context.Background(), cfg, &provider.Router{}, opts)
			if rr.reader != nil {
				t.Fatal("retrieval registered")
			}
			shown := ""
			if opts.ragDB != "" {
				shown = resolvedDisk(t, opts.ragDB, sqlitedsn.Options{Form: sqlitedsn.Preserving, Policy: sqlitedsn.Snapshot}) // the file SQLite opens
			}
			if rr.issue == nil || rr.issue.kind != tc.kind || rr.issue.explicit != (opts.ragDB != "") || rr.issue.path != shown {
				t.Fatalf("issue = %+v, want kind %d at %q", rr.issue, tc.kind, shown)
			}
			got := retrieveEntry(t, rr)
			want := tc.want(partsText([]textPart{field(shown)}))
			if tc.kind == retrieveNotFound { // the OS's words for a stat of the index file
				_, serr := os.Stat(shown)
				pe := (*fs.PathError)(nil)
				if !errors.As(serr, &pe) {
					t.Fatalf("os.Stat(%q) = %v, want a path error", shown, serr)
				}
				want.detail = pe.Op + " " + pe.Path + ": " + pe.Err.Error()
			}
			if got != want {
				t.Errorf("entry =\n%+v\nwant\n%+v", got, want)
			}
			if all := got.headline + got.reason + got.fix + got.detail; strings.Contains(all, "MARK") || strings.Contains(all, "rag:") || strings.Contains(all, "golem:") {
				t.Errorf("machine text in the entry: %+v", got)
			}
		})
	}
	t.Run("explicit through run", func(t *testing.T) {
		configPath, root := writeGroundingRunConfig(t, true)
		raw := filepath.Join(t.TempDir(), "missing.db")
		missing := partsText([]textPart{field(resolvedDisk(t, raw, sqlitedsn.Options{Form: sqlitedsn.Preserving, Policy: sqlitedsn.Snapshot}))})
		_, stderr, err := runView(t, "", noHooks, "-config", configPath, "-root", root, "-no-probe", "-no-cap-probe", "-no-memory",
			"-no-git-context", "-no-auto-index", "-no-session", "-no-project-context", "-no-editor", "-rag-db", raw)
		if err != nil {
			t.Fatalf("run: %v\n%s", err, stderr)
		}
		if a := flat(attentionOf(stderr)); !strings.Contains(a, "1 retrieval is off: -rag-db "+missing+" could not be opened It does not exist. "+retrievalOff+" Fix: check "+missing+", or drop -rag-db") {
			t.Errorf("attention:\n%s", stderr)
		}
		if strings.Contains(stderr, "retrieve disabled") || strings.Contains(stderr, "warning: ") {
			t.Errorf("a legacy line:\n%s", stderr)
		}
	})
}

// C8, C9: a vector-space gate that keeps retrieval off says why; an index
// with no recorded model is used, and says it is unchecked. An empty index
// is neither.
func TestVectorSpaceRows(t *testing.T) {
	rebuildExplicit := func(p string) string {
		return "rebuild " + p + " with the current embedding config"
	}
	for _, tc := range []struct {
		name     string
		setup    func(t *testing.T) retrieveOpts
		register bool
		want     func(path string) *entryText
	}{
		{name: "auto mismatch", setup: func(t *testing.T) retrieveOpts {
			db := filepath.Join(t.TempDir(), "indexes", "k.db")
			seedIndex(t, db, "workspace:k", "ollama/OLD")
			return retrieveOpts{autoDBPath: db, workspaceID: "workspace:k"}
		}, want: func(string) *entryText {
			return &entryText{headline: "retrieval is off: the automatic workspace index was built with another embedding model",
				reason: "Index: ollama/OLD; current: ollama/nomic.", consequence: retrievalOff, fix: "rebuild it with golem index -full"}
		}},
		{name: "explicit mismatch", setup: func(t *testing.T) retrieveOpts {
			return retrieveOpts{ragDB: seededExplicit(t, "ollama/OLD")}
		}, want: func(p string) *entryText {
			return &entryText{headline: "retrieval is off: -rag-db " + p + " was built with another embedding model",
				reason: "Index: ollama/OLD; current: ollama/nomic.", consequence: retrievalOff, fix: rebuildExplicit(p)}
		}},
		{name: "explicit inconsistent", setup: func(t *testing.T) retrieveOpts {
			p := seededExplicit(t, "ollama/nomic")
			execIndex(t, p, func(s *rag.SQLiteStore) {
				if err := s.Store(context.Background(), []rag.Chunk{{ID: "mixed", Content: "x", Source: "mixed.go", StartLine: 1, EndLine: 1, Language: "go"}}, [][]float64{realisticTestVector()}); err != nil {
					t.Fatal(err)
				}
			}, `UPDATE chunks SET vector_space_id = '' WHERE id = 'mixed'`)
			return retrieveOpts{ragDB: p}
		}, want: func(p string) *entryText {
			return &entryText{headline: "retrieval is off: -rag-db " + p + " has vector spaces golem can't verify", consequence: retrievalOff, fix: rebuildExplicit(p)}
		}},
		{name: "explicit legacy", register: true, setup: func(t *testing.T) retrieveOpts {
			p := seededExplicit(t, "ollama/nomic")
			execIndex(t, p, nil, `UPDATE chunks SET vector_space_id = ''`)
			return retrieveOpts{ragDB: p}
		}, want: func(p string) *entryText {
			return &entryText{headline: "the index has no recorded embedding model", consequence: "Retrieval uses it without checking that it matches.", fix: "rebuild " + p}
		}},
		{name: "explicit empty", register: true, setup: func(t *testing.T) retrieveOpts {
			p := seededExplicit(t, "ollama/nomic")
			execIndex(t, p, nil, `DELETE FROM chunks`)
			return retrieveOpts{ragDB: p}
		}, want: func(string) *entryText { return nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := tc.setup(t)
			rr := enableRetrieve(context.Background(), embedCfg(), &provider.Router{}, opts)
			if rr.reader != nil {
				t.Cleanup(func() { _ = rr.reader.closeAfterDrain() })
			}
			if (rr.reader != nil) != tc.register {
				t.Fatalf("registered = %v, want %v; issue=%+v", rr.reader != nil, tc.register, rr.issue)
			}
			shown := ""
			if opts.ragDB != "" {
				shown = resolvedDisk(t, opts.ragDB, sqlitedsn.Options{Form: sqlitedsn.Preserving, Policy: sqlitedsn.Snapshot}) // the file SQLite opens
			}
			if shown != "" {
				shown = partsText([]textPart{field(shown)}) // as the entry shows it
			}
			want := tc.want(shown)
			if want == nil {
				if rr.issue != nil {
					t.Fatalf("issue = %+v, want none", *rr.issue)
				}
				return
			}
			if got := retrieveEntry(t, rr); got != *want {
				t.Errorf("entry =\n%+v\nwant\n%+v", got, *want)
			}
		})
	}
	t.Run("auto mismatch through run", func(t *testing.T) {
		configPath, root := writeGroundingRunConfig(t, true)
		canonical, err := filepath.EvalSymlinks(root)
		if err != nil {
			t.Fatal(err)
		}
		db, workspaceID, err := indexDBPathForWorkspace(os.Getenv, canonical)
		if err != nil {
			t.Fatal(err)
		}
		seedIndex(t, db, workspaceID, "test/OLD")
		stderr := groundingRun(t, configPath, root, "-profile", "trusted")
		want := "retrieval is off: the automatic workspace index was built with another embedding model Index: test/OLD; current: test/qwen3-embedding:8b. " +
			retrievalOff + " Fix: rebuild it with golem index -full"
		if a := flat(attentionOf(stderr)); strings.Count(a, want) != 1 {
			t.Errorf("attention lacks %q once:\n%s", want, stderr)
		}
	})
	t.Run("never an empty Index:", func(t *testing.T) {
		e := entryTextOf((&retrieveIssue{kind: retrieveMismatch}).problem(loadedFacts))
		if strings.Contains(e.reason, "Index:") {
			t.Errorf("reason = %q", e.reason)
		}
	})
}

// groundingRun runs a REPL on scripted EOF with configPath's providers and
// returns stderr.
func groundingRun(t *testing.T, configPath, root string, extra ...string) string {
	t.Helper()
	args := append([]string{"-config", configPath, "-root", root, "-no-probe", "-no-cap-probe", "-no-memory",
		"-no-git-context", "-no-session", "-no-project-context", "-no-editor"}, extra...)
	_, stderr, err := runView(t, "", noHooks, args...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	return stderr
}

// C10, C11: -grounding that has no effect is one problem, its repair the
// thing that kept it off; a warming auto index counts as retrieval.
func TestGroundingRows(t *testing.T) {
	const noEffect = "Answers are not checked against retrieved evidence."
	extractOnly := func(t *testing.T) (string, string) {
		configPath, root := writeGroundingRunConfig(t, false)
		raw, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatal(err)
		}
		body := strings.Replace(string(raw), `"embedding": "embedding"}`, `"embedding": "embedding", "extract": "agent"}`, 1)
		if body == string(raw) {
			t.Fatal("the config has no defaults to extend")
		}
		if err := os.WriteFile(configPath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return configPath, root
	}
	for _, tc := range []struct {
		name   string
		config func(t *testing.T) (string, string)
		args   func(t *testing.T) []string
		want   string // the flattened grounding entry, "" for none
	}{
		{name: "retrieval problem", config: func(t *testing.T) (string, string) { return writeGroundingRunConfig(t, true) },
			args: func(t *testing.T) []string {
				return []string{"-no-auto-index", "-grounding", "-rag-db", filepath.Join(t.TempDir(), "missing.db")}
			},
			want: "2 -grounding had no effect: retrieval is off " + noEffect + " Fix: fix the retrieval problem above, or drop -grounding"},
		{name: "-no-rag", config: func(t *testing.T) (string, string) { return writeGroundingRunConfig(t, true) },
			args: func(*testing.T) []string { return []string{"-no-auto-index", "-grounding", "-no-rag"} },
			want: "-grounding had no effect: retrieval is off " + noEffect + " Fix: drop -no-rag, or drop -grounding"},
		{name: "no index", config: func(t *testing.T) (string, string) { return writeGroundingRunConfig(t, true) },
			args: func(*testing.T) []string { return []string{"-no-auto-index", "-grounding"} },
			want: "-grounding had no effect: retrieval is off " + noEffect + " Fix: build the workspace index with golem index, or drop -grounding"},
		{name: "no embedding model", config: func(t *testing.T) (string, string) {
			configPath, root := writeGroundingRunConfig(t, true)
			raw, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatal(err)
			}
			body := strings.Replace(string(raw), `, "embedding": "embedding"`, ``, 1)
			if body == string(raw) {
				t.Fatal("the config has no embedding default to drop")
			}
			if err := os.WriteFile(configPath, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			return configPath, root
		}, args: func(*testing.T) []string { return []string{"-grounding"} },
			want: "-grounding had no effect: retrieval is off " + noEffect + " Fix: set defaults.embedding in <CFG>, or drop -grounding"},
		{name: "auto index store problem", config: func(t *testing.T) (string, string) {
			configPath, root := writeGroundingRunConfig(t, true)
			t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data")) // inside the workspace: no auto index
			return configPath, root
		}, args: func(*testing.T) []string { return []string{"-grounding"} },
			want: "-grounding had no effect: retrieval is off " + noEffect + " Fix: fix the retrieval problem above, or drop -grounding"},
		{name: "warming auto index", config: func(t *testing.T) (string, string) { return writeGroundingRunConfig(t, true) },
			args: func(*testing.T) []string { return []string{"-grounding"} }},
		{name: "no extract route", config: func(t *testing.T) (string, string) { return writeGroundingRunConfig(t, false) },
			args: func(*testing.T) []string { return []string{"-grounding"} },
			want: "-grounding had no effect: no extract model is configured " + noEffect + " Fix: set defaults.extract in <CFG>, then restart golem, or drop -grounding"},
		{name: "no verify route", config: extractOnly,
			args: func(*testing.T) []string { return []string{"-grounding"} },
			want: "-grounding had no effect: no verify model is configured " + noEffect + " Fix: set defaults.verify in <CFG>, then restart golem, or drop -grounding"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configPath, root := tc.config(t)
			stderr := groundingRun(t, configPath, root, tc.args(t)...)
			a := flat(attentionOf(stderr))
			want := strings.ReplaceAll(tc.want, "<CFG>", shortHome(configPath))
			switch {
			case want == "" && strings.Contains(a, "-grounding"):
				t.Errorf("a grounding problem:\n%s", stderr)
			case want != "" && (!strings.Contains(a, want) || strings.Count(a, "-grounding had no effect") != 1):
				t.Errorf("attention does not hold %q once:\n%s", want, stderr)
			}
			if strings.Contains(stderr, "warning: ") || strings.Contains(stderr, "retrieve tool is not available") {
				t.Errorf("a legacy line:\n%s", stderr)
			}
		})
	}
}

// C12: -progressive with no summarize route is partial, said once as a
// problem; with a route it is not.
func TestProgressivePartial(t *testing.T) {
	for _, chat := range []bool{false, true} {
		configPath, root := writeGroundingRunConfig(t, chat)
		stderr := groundingRun(t, configPath, root, "-progressive")
		a := flat(attentionOf(stderr))
		want := "-progressive is partial: no summarize model is configured Golem uses mixed context without generated summaries. Fix: set defaults.summarize in " +
			shortHome(configPath) + ", then restart golem, or drop -progressive"
		if got := strings.Count(a, want); got != map[bool]int{false: 1, true: 0}[chat] {
			t.Errorf("chat=%v: the problem appears %d times:\n%s", chat, got, stderr)
		}
		if strings.Contains(stderr, "warning: ") || strings.Contains(stderr, "could not generate source summaries") {
			t.Errorf("chat=%v: a legacy line:\n%s", chat, stderr)
		}
	}
}

// The notice batch is gone (#857 PR 3): in every mode a bootstrap listing
// failure and the flags that used to warn land in the needs-attention block,
// and no "warning: " line precedes it.
func TestNoLegacyBatchMatrix(t *testing.T) {
	bad, _ := markedServer(t, func(w http.ResponseWriter, _ *http.Request, _ int64) {
		markerReply(w, "HTTP/1.1 500 MARKREASON\r\nContent-Type: text/plain\r\nContent-Length: 8\r\nConnection: close\r\n\r\nMARKBODY")
	})
	for _, tc := range []struct {
		name   string
		args   []string
		wants  []string
		agentf bool
	}{
		{name: "REPL", args: []string{"-grounding"}, wants: []string{"-grounding had no effect: retrieval is off"}},
		{name: "-p", args: []string{"-p", "say done", "-grounding"}, wants: []string{"-grounding had no effect: retrieval is off"}},
		{name: "-plan", agentf: true, args: []string{"-plan", "PLAN", "-approve-plan-edits", "-approve-plan-gates"}},
		{name: "-goal", agentf: true, args: []string{"-goal", "fix it", "-approve-plan-lock"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spacingEnv(t)
			m := newMock857(t, "agent-model")
			agent := fallbacks857(model857("agent", "agent-model", "local", full857), "fb1")
			cfg := cfg857(t, prov857("local", m.URL)+","+prov857("bad", bad.URL), agent+","+model857("fb1", "fb-model", "bad", full857), `"agent":"agent"`)
			root := t.TempDir()
			args := make([]string, len(tc.args))
			for i, a := range tc.args {
				args[i] = strings.ReplaceAll(a, "PLAN", filepath.Join(root, "missing-plan"))
			}
			_, stderr, err := runView(t, "", noHooks, viewArgs(cfg, root, args...)...)
			if err != nil && !tc.agentf {
				t.Fatalf("run: %v\n%s", err, stderr)
			}
			a := attentionOf(stderr)
			if a == "" {
				t.Fatalf("no needs-attention block:\n%s", stderr)
			}
			for _, w := range append([]string{"fb-model"}, tc.wants...) {
				if !strings.Contains(flat(a), w) {
					t.Errorf("attention lacks %q:\n%s", w, stderr)
				}
			}
			before := stderr[:strings.Index(stderr, a)]
			for _, l := range strings.Split(before, "\n") {
				if strings.HasPrefix(l, "warning: ") || strings.HasPrefix(l, "golem: warning: ") {
					t.Errorf("a batch line before the attention block: %q\n%s", l, stderr)
				}
			}
			if strings.Contains(stderr, "MARK") || strings.Contains(stderr, "providerbootstrap") {
				t.Errorf("server text or a legacy prefix:\n%s", stderr)
			}
		})
	}
}
