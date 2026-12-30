package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/signing"
)

type checkpointFixture struct {
	root, data, db, file string
	env                  func(string) string
}

func newCheckpointFixture(t *testing.T) (*checkpointFixture, *decisionLedgerStore) {
	t.Helper()
	f := &checkpointFixture{root: t.TempDir(), data: t.TempDir()}
	t.Setenv("XDG_DATA_HOME", f.data)
	t.Setenv("HOME", t.TempDir())
	f.env = testGetenv(f.data)
	s := f.open(t)
	f.db = s.dbPath
	f.file = filepath.Join(f.data, "golem", checkpointDirectory, strings.TrimSuffix(filepath.Base(f.db), ".db")+".json")
	return f, s
}

func (f *checkpointFixture) open(t *testing.T) *decisionLedgerStore {
	t.Helper()
	s, err := openDecisionLedgerStore(t.Context(), f.env, f.root, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func appendTestDecision(ctx context.Context, s *decisionLedgerStore, goal string) error {
	_, err := s.append(ctx, DecisionLedgerBody{EventType: DecisionEventGoalSubmitted, Digest: agenttools.ContentHash([]byte(goal))})
	return err
}

func (f *checkpointFixture) audit(t *testing.T, want, code string) {
	t.Helper()
	r := auditDecisionsWithEnv(t.Context(), f.root, f.env)
	if r.outcome != want || code != "" && (len(r.diagnostics) == 0 || r.diagnostics[0].code != code) {
		t.Fatalf("audit = %+v, want %s %s", r, want, code)
	}
	for _, scope := range []string{"decisions", "all"} {
		var out bytes.Buffer
		err := runAudit(t.Context(), []string{"-root", f.root, "-scope", scope}, &out, &out)
		if (err == nil) != (want == "valid") || !strings.Contains(out.String(), "decisions: outcome="+want) || !strings.Contains(out.String(), "overall: outcome="+want) {
			t.Fatalf("%s: %v, %s", scope, err, out.String())
		}
	}
}

func (f *checkpointFixture) refuseReopen(t *testing.T) {
	t.Helper()
	s, err := openDecisionLedgerStore(t.Context(), f.env, f.root, nil)
	if err == nil {
		_ = s.Close()
		t.Fatal("accepted inconsistent evidence")
	}
}

func checkpointBytes(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestDecisionCheckpointRollback(t *testing.T) {
	for _, tc := range []string{"last", "all_rows", "snapshot", "deleted_store", "same_length_fork", "longer_fork"} {
		t.Run(tc, func(t *testing.T) {
			f, s := newCheckpointFixture(t)
			ctx := t.Context()
			if err := appendTestDecision(ctx, s, "first"); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			db1, tip1 := checkpointBytes(t, f.db), checkpointBytes(t, f.file)
			s = f.open(t)
			if err := appendTestDecision(ctx, s, "second"); err != nil {
				t.Fatal(err)
			}
			tip2 := checkpointBytes(t, f.file)
			switch tc {
			case "last", "all_rows":
				n := 2
				if tc == "all_rows" {
					n = 1
				}
				if _, err := s.db.ExecContext(ctx, "DELETE FROM decision_entries WHERE sequence >= ?", n); err != nil {
					t.Fatal(err)
				}
				if _, err := s.sessionEntries(ctx, ""); !errors.Is(err, errDecisionTipMismatch) {
					t.Fatalf("session view: %v", err)
				}
				if err := appendTestDecision(ctx, s, "third"); !errors.Is(err, errDecisionTipMismatch) {
					t.Fatalf("append: %v", err)
				}
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			switch tc {
			case "snapshot", "same_length_fork", "longer_fork":
				if err := os.WriteFile(f.db, db1, 0600); err != nil {
					t.Fatal(err)
				}
				if strings.HasSuffix(tc, "_fork") {
					if err := os.WriteFile(f.file, tip1, 0600); err != nil {
						t.Fatal(err)
					}
					other := f.open(t)
					if err := appendTestDecision(ctx, other, "different"); err != nil {
						t.Fatal(err)
					}
					if tc == "longer_fork" {
						if err := appendTestDecision(ctx, other, "another"); err != nil {
							t.Fatal(err)
						}
					}
					if err := other.Close(); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(f.file, tip2, 0600); err != nil {
						t.Fatal(err)
					}
				}
			case "deleted_store":
				if err := os.Remove(f.db); err != nil {
					t.Fatal(err)
				}
			}
			f.audit(t, "violation", "decision-rollback")
			f.refuseReopen(t)
			if !bytes.Equal(tip2, checkpointBytes(t, f.file)) {
				t.Fatal("replaced trusted checkpoint")
			}
			if tc == "deleted_store" {
				if _, err := os.Stat(f.db); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("recreated missing ledger")
				}
			}
		})
	}
}

func TestDecisionCheckpointEvidence(t *testing.T) {
	for _, tc := range []string{"missing", "bad_signature", "oversize", "legacy", "publish_failure", "symlink"} {
		t.Run(tc, func(t *testing.T) {
			f, s := newCheckpointFixture(t)
			if err := appendTestDecision(t.Context(), s, "synthetic"); err != nil {
				t.Fatal(err)
			}
			before := checkpointBytes(t, f.file)
			outcome, code := "incomplete", "decision-checkpoint-unavailable"
			switch tc {
			case "publish_failure":
				s.checkpoint.ops.rename = func(*os.Root, string, string) error { return os.ErrPermission }
				if err := appendTestDecision(t.Context(), s, "next"); !errors.Is(err, os.ErrPermission) {
					t.Fatalf("publication: %v", err)
				}
				if !bytes.Equal(before, checkpointBytes(t, f.file)) {
					t.Fatal("lost prior checkpoint")
				}
				if err := appendTestDecision(t.Context(), s, "retry"); !errors.Is(err, errDecisionTipMismatch) {
					t.Fatalf("retry: %v", err)
				}
				code = "decision-checkpoint-stale"
			case "legacy":
				if _, err := s.db.ExecContext(t.Context(), "PRAGMA user_version = 1"); err != nil {
					t.Fatal(err)
				}
				fallthrough
			case "missing":
				if err := os.Remove(f.file); err != nil {
					t.Fatal(err)
				}
			case "bad_signature":
				i := bytes.Index(before, []byte(`"sig":"`))
				if i < 0 {
					t.Fatal("missing signature")
				}
				i += len(`"sig":"`)
				if before[i] == 'A' {
					before[i] = 'B'
				} else {
					before[i] = 'A'
				}
				if err := os.WriteFile(f.file, before, 0600); err != nil {
					t.Fatal(err)
				}
				outcome, code = "violation", "decision-checkpoint-invalid"
			case "oversize":
				if err := os.WriteFile(f.file, make([]byte, 4097), 0600); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Rename(f.file, f.file+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(f.file+".old", f.file); err != nil {
					t.Skipf("symlink unavailable: %v", err)
				}
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			f.audit(t, outcome, code)
			if tc == "legacy" {
				upgraded := f.open(t)
				if err := upgraded.Close(); err != nil {
					t.Fatal(err)
				}
				f.audit(t, "valid", "")
				if err := os.Remove(f.file); err != nil {
					t.Fatal(err)
				}
			}
			f.refuseReopen(t)
		})
	}
}

func TestDecisionCheckpointEmpty(t *testing.T) {
	f, s := newCheckpointFixture(t)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	f.audit(t, "valid", "")
	if err := os.Remove(f.db); err != nil {
		t.Fatal(err)
	}
	f.audit(t, "incomplete", "decision-checkpoint-unavailable")
	f.refuseReopen(t)
}

func TestDecisionCheckpointPublicationNotice(t *testing.T) {
	f, s := newCheckpointFixture(t)
	s.checkpoint.ops.rename = func(*os.Root, string, string) error { return os.ErrPermission }
	sess := &replSession{decisionLedger: true, decisions: s}
	var out bytes.Buffer
	sess.recordDecisionGoalSubmitted(&out, "private fixture")
	if line := out.String(); !strings.Contains(line, "decision ledger error:") || !strings.Contains(line, "checkpoint") || strings.Contains(line, "private fixture") || strings.Contains(line, "destination trust") {
		t.Fatalf("unexpected diagnostic %q", line)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	f.audit(t, "incomplete", "decision-checkpoint-stale")
}

func TestDecisionCheckpointWriters(t *testing.T) {
	f, a := newCheckpointFixture(t)
	b := f.open(t)
	var wg sync.WaitGroup
	for _, s := range []*decisionLedgerStore{a, b} {
		wg.Go(func() {
			for range 4 {
				if err := appendTestDecision(t.Context(), s, "fixture"); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	entries, err := a.listVerified(t.Context())
	if err != nil || len(entries) != 8 {
		t.Fatalf("entries=%d, err=%v", len(entries), err)
	}
	raw := checkpointBytes(t, f.file)
	tip, err := verifyDecisionTip(t.Context(), raw, a.workspaceHash, a.verifier)
	if err != nil || tip.Sequence != 8 || tip.Agent != a.signer.KeyID() || tip.Workspace != a.workspaceHash || bytes.Contains(raw, []byte("goal_submitted")) {
		t.Fatalf("checkpoint: %+v %v", tip, err)
	}
	if _, err := verifyDecisionTip(t.Context(), raw, agenttools.ContentHash([]byte("other")), a.verifier); err == nil {
		t.Fatal("accepted different workspace")
	}
	if err := errors.Join(a.Close(), b.Close()); err != nil {
		t.Fatal(err)
	}
	f.audit(t, "valid", "")
}

func TestDecisionCheckpointKeyMismatchAndV1UpgradePermissions(t *testing.T) {
	t.Run("mismatched_key_reports_incomplete_decisions_key", func(t *testing.T) {
		f, s := newCheckpointFixture(t)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		keyPath := filepath.Join(f.data, "golem", "signing", "agent-ed25519.pem")
		if err := os.Remove(keyPath); err != nil {
			t.Fatal(err)
		}
		if _, _, err := signing.LoadOrCreateEd25519(keyPath); err != nil {
			t.Fatal(err)
		}
		f.audit(t, "incomplete", "decisions-key")
		f.refuseReopen(t)
	})

	t.Run("v1_upgrade_hardens_sidecars", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX file mode check")
		}
		f, s := newCheckpointFixture(t)
		if err := appendTestDecision(t.Context(), s, "legacy"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.ExecContext(t.Context(), "PRAGMA user_version = 1"); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(f.file); err != nil {
			t.Fatal(err)
		}
		upgraded := f.open(t)
		for _, suffix := range []string{"", "-wal", "-shm"} {
			info, err := os.Lstat(f.db + suffix)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got&0o077 != 0 {
				t.Fatalf("%s mode = %04o, want owner-only", f.db+suffix, got)
			}
		}
		if err := upgraded.Close(); err != nil {
			t.Fatal(err)
		}
		f.audit(t, "valid", "")
	})
}
