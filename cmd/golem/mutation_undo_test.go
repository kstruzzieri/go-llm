//go:build linux || darwin

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
)

// errFileChanged is agent/tools' unexported identity sentinel, reached through
// the exported ErrRootReplaced that wraps it.
var errFileChanged = errors.Unwrap(agenttools.ErrRootReplaced)

// TestMutationUndoAdmissionGap: an undo whose target changes between the
// precondition read and the mutation must refuse, keep its record or intent,
// and never touch content it did not check (#552). "outside" and "denied" swap
// the admitted directory inside the precondition read's own guard decision;
// #613's post-guard reachability check refuses that read (spec §4.11), so the
// refusal is early. "edited" rewrites the file in place inside the write
// decision, after the read verified it, so only the late IfMatch check can
// refuse it.
func TestMutationUndoAdmissionGap(t *testing.T) {
	for _, persistent := range []bool{false, true} {
		for _, existed := range []bool{false, true} {
			for _, victim := range []string{"outside", "denied", "edited"} {
				name := "ram/"
				if persistent {
					name = "checkpoint/"
				}
				if existed {
					name += "restore/"
				} else {
					name += "delete/"
				}
				t.Run(name+victim, func(t *testing.T) {
					must := func(err error) {
						t.Helper()
						if err != nil {
							t.Fatal(err)
						}
					}
					base := t.TempDir()
					root := filepath.Join(base, "root")
					allowed := filepath.Join(root, "allowed")
					denied := filepath.Join(root, "denied")
					outside := filepath.Join(base, "outside")
					for _, dir := range []string{allowed, denied, outside} {
						must(os.MkdirAll(dir, 0700))
					}
					write := func(dir, body string) { must(os.WriteFile(filepath.Join(dir, "file"), []byte(body), 0600)) }
					write(outside, "OUTSIDE\n")
					write(denied, "DENIED\n")
					ws, err := agenttools.NewWorkspace(root)
					must(err)
					var undo func(*strings.Builder)
					var checkState func()
					if persistent {
						store := openTestStore(t, root)
						journal := newTestCheckpointJournal(t, ws, store)
						if existed {
							write(allowed, "BEFORE\n")
						}
						_, _ = beginTestTurn(t, journal, "#552 precondition gap")
						result := applyTool(t, agenttools.NewMutatingTools(ws, journal), "write_file", map[string]any{"path": "allowed/file", "content": "AFTER\n"})
						if result.IsError {
							t.Fatal(result.Content)
						}
						mustSealTurn(t, journal)
						undo = func(out *strings.Builder) { journal.undo(context.Background(), out, 1) }
						checkState = func() {
							want := errFileChanged
							if victim == "edited" {
								want = agenttools.ErrPreconditionMismatch
							}
							if !errors.Is(journal.fatal, want) {
								t.Errorf("refusal not latched as %v: %v", want, journal.fatal)
							}
							groups, err := store.list(context.Background())
							must(err)
							if len(groups) != 1 {
								t.Fatalf("lost undo group: %v", groups)
							}
							files, err := store.loadFiles(context.Background(), groups[0].id, false)
							must(err)
							if len(files) != 1 || files[0].restored || !files[0].inverseMutationID.Valid {
								t.Fatalf("lost inverse intent/progress: %+v", files)
							}
						}
					} else {
						write(allowed, "AFTER\n")
						journal := newMutationJournal(ws)
						journal.Record(agenttools.MutationRecord{Path: "allowed/file", PriorContent: []byte("BEFORE\n"), Existed: existed, AfterHash: hashFor("AFTER\n")})
						undo = func(out *strings.Builder) { journal.undo(out) }
						checkState = func() {
							if len(journal.recs) != 1 {
								t.Error("refusal popped RAM history")
							}
						}
					}
					swapped := false
					reads := 0
					wanted := 1
					if persistent {
						wanted = 3
					}
					ws.SetScopeGuard(func(rel string, writing bool) error {
						if rel == "denied" || strings.HasPrefix(rel, "denied/") {
							return errors.New("denied canary")
						}
						if !writing {
							reads++
						}
						if victim == "edited" && writing && !swapped {
							// Same inode in the same admitted directory: the
							// precondition read already passed.
							write(allowed, "EDITED\n")
							swapped = true
						}
						if victim != "edited" && !writing && reads == wanted && !swapped {
							must(os.Rename(allowed, allowed+"-old"))
							if victim == "outside" {
								must(os.Rename(outside, allowed))
								outside = allowed
							} else {
								must(os.Rename(denied, allowed))
								denied = allowed
							}
							swapped = true
						}
						return nil
					})
					var output strings.Builder
					undo(&output)
					if !swapped {
						t.Fatal("precondition/action gap was not reached")
					}
					read := func(dir string) string {
						b, err := os.ReadFile(filepath.Join(dir, "file"))
						if os.IsNotExist(err) {
							return "<absent>"
						}
						must(err)
						return string(b)
					}
					checkState()
					// Exact output names the refusing check. A swap is refused by
					// the precondition read itself: no IfMatch cause line. Only
					// "edited" reaches the late IfMatch check and its cause line,
					// which /undo words as golem's own (#917).
					// Undoing a file the turn created removes it (#917 B5).
					notDone := "the file was not removed"
					if existed {
						notDone = "the file was not restored"
					}
					want := "cannot undo allowed/file: file changed since golem wrote it\n"
					if persistent {
						want = "undo failed for allowed/file: " + notDone + "\n"
					}
					if victim == "edited" {
						want = "cannot undo allowed/file: file changed since golem wrote it\nundo failed for allowed/file: file precondition mismatch\n"
						if persistent {
							want = "cannot undo allowed/file: file changed since golem wrote it\nundo failed for allowed/file: " + notDone + "\n"
						}
					}
					if persistent {
						want += "undo interrupted; run /undo to resume\n"
					}
					if output.String() != want {
						t.Errorf("undo result %q, want %q", output.String(), want)
					}
					original, body := allowed+"-old", "AFTER\n"
					if victim == "edited" {
						original, body = allowed, "EDITED\n"
					}
					if read(original) != body {
						t.Error("refused undo modified original")
					}
					outBody, deniedBody := read(outside), read(denied)
					t.Logf("undo=%q outside=%q denied=%q original=%q", output.String(), outBody, deniedBody, read(original))
					if outBody != "OUTSIDE\n" || deniedBody != "DENIED\n" {
						t.Error("SECURITY: undo mutated a directory whose content was not checked")
					}
				})
			}
		}
	}
}

// TestUndoNamesScreened: /undo prints the names golem recorded cleaned, and
// withholds one that looks like a credential (#917 K9). A restore's failure
// clause is golem's words, never the error's text, and a precondition refusal
// keeps its two lines.
func TestUndoNamesScreened(t *testing.T) {
	const withheld = "a file whose name looks like a credential"
	secret := secretTestValue() + ".txt"
	setup := func(t *testing.T, paths ...string) (*checkpointJournal, string) {
		t.Helper()
		j, tools, root := newJournalFixture(t)
		_, _ = beginTestTurn(t, j, "turn")
		for _, p := range paths {
			if res := applyTool(t, tools, "write_file", map[string]any{"path": p, "content": "AFTER\n"}); res.IsError {
				t.Fatalf("write %q: %s", p, res.Content)
			}
		}
		mustSealTurn(t, j)
		return j, root
	}
	for _, tc := range []struct {
		name  string
		paths []string
		act   func(t *testing.T, j *checkpointJournal, root string)
		want  string
	}{
		{"names", []string{"plain\x1b[31m.txt", secret}, nil,
			"undid " + withheld + "\nundid plain\\x1b[31m.txt\nundid checkpoint: turn [receipts verified]\n"},
		// Escaping the tab joins the credential to the "t" before it, which
		// hides it from a scan of the cleaned spelling alone.
		{"credential after a tab", []string{"a\t" + secret}, nil,
			"undid " + withheld + "\nundid checkpoint: turn [receipts verified]\n"},
		{"credential after an escape", []string{"a\x1b" + secret}, nil,
			"undid " + withheld + "\nundid checkpoint: turn [receipts verified]\n"},
		{"refusal", []string{secret}, func(t *testing.T, j *checkpointJournal, root string) {
			if err := os.WriteFile(filepath.Join(root, secret), []byte("EDITED\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "cannot undo " + withheld + ": file changed since golem wrote it\n"},
		{"failure clause", []string{secret}, func(t *testing.T, j *checkpointJournal, root string) {
			j.ws.SetScopeGuard(func(_ string, writing bool) error {
				if writing {
					return errors.New(hostileText)
				}
				return nil
			})
		}, "undo failed for " + withheld + ": the file was not removed\nundo interrupted; run /undo to resume\n"},
		{"precondition", []string{"plain.txt"}, func(t *testing.T, j *checkpointJournal, root string) {
			edited := false
			j.ws.SetScopeGuard(func(_ string, writing bool) error {
				if writing && !edited {
					edited = true
					if err := os.WriteFile(filepath.Join(root, "plain.txt"), []byte("EDITED\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				return nil
			})
		}, "cannot undo plain.txt: file changed since golem wrote it\nundo failed for plain.txt: the file was not removed\nundo interrupted; run /undo to resume\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j, root := setup(t, tc.paths...)
			if tc.act != nil {
				tc.act(t, j, root)
			}
			out := runUndo(t, j, 1)
			assertNoHostile(t, out)
			if strings.Contains(out, secretTestValue()) {
				t.Errorf("undo printed a credential-shaped name: %q", out)
			}
			if out != tc.want {
				t.Errorf("undo =\n%q\nwant\n%q", out, tc.want)
			}
		})
	}
}

// TestUndoFailurePhases: an /undo failure line says only what is true at the
// step that failed (#917 B5): before the write, the file was not restored;
// after the write but before its contents are confirmed, it was written;
// after they are confirmed, it was restored but its record was not saved;
// after the record committed (its receipt printed), the database files were
// not re-secured. Undoing a file the turn created removes it, and its
// sentences say so. A cause the view recognizes follows the sentence. Each
// asserts the whole output and the file on disk.
func TestUndoFailurePhases(t *testing.T) {
	const interrupted = "undo interrupted; run /undo to resume\n"
	failSignWith := func(kind string, err error) func(t *testing.T, j *checkpointJournal, root string) {
		return func(t *testing.T, j *checkpointJournal, root string) {
			j.signer = journalTestSigner{Signer: j.signer, sign: func(_ context.Context, body agenttools.MutationReceiptBody) error {
				if body.Kind == kind {
					return err
				}
				return nil
			}}
		}
	}
	failSign := func(kind string) func(t *testing.T, j *checkpointJournal, root string) {
		return failSignWith(kind, errors.New(hostileText))
	}
	reappear := func(t *testing.T, j *checkpointJournal, root string) {
		j.crashAfterRestore = func(string) {
			if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("user\n"), 0o600); err != nil {
				t.Error(err)
			}
		}
	}
	// An errno the view recognizes follows the phase sentence; it never
	// replaces it.
	errnoErr := &os.PathError{Op: "open", Path: hostileText, Err: syscall.EACCES}
	const absent = "<absent>"
	for _, tc := range []struct {
		name    string
		created bool // the turn created a.txt, so undo removes it
		act     func(t *testing.T, j *checkpointJournal, root string)
		want    string
		file    string
	}{
		{"before the write", false, failSign("intent"),
			"undo failed for a.txt: the file was not restored\n" + interrupted, "AFTER\n"},
		{"after the write, unconfirmed", false, reappear,
			"undo failed for a.txt: the file was written, but its restored contents could not be confirmed\n" + interrupted, "user\n"},
		{"after the contents are confirmed", false, failSign("applied"),
			"undo failed for a.txt: the file was restored, but its undo record could not be saved\n" + interrupted, "BEFORE\n"},
		{"after the contents are confirmed, an errno", false, failSignWith("applied", errnoErr),
			"undo failed for a.txt: the file was restored, but its undo record could not be saved: " + syscall.EACCES.Error() + "\n" + interrupted, "BEFORE\n"},
		{"created, before the removal", true, failSign("intent"),
			"undo failed for a.txt: the file was not removed\n" + interrupted, "AFTER\n"},
		{"created, after the removal, unconfirmed", true, reappear,
			"undo failed for a.txt: the file was removed, but its removal could not be confirmed\n" + interrupted, "user\n"},
		{"created, after the removal is confirmed", true, failSign("applied"),
			"undo failed for a.txt: the file was removed, but its undo record could not be saved\n" + interrupted, absent},
		{"created, after the removal is confirmed, an errno", true, failSignWith("applied", errnoErr),
			"undo failed for a.txt: the file was removed, but its undo record could not be saved: " + syscall.EACCES.Error() + "\n" + interrupted, absent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j, tools, root := newJournalFixture(t)
			if !tc.created {
				if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("BEFORE\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			_, _ = beginTestTurn(t, j, "turn")
			if res := applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "AFTER\n"}); res.IsError {
				t.Fatalf("write: %s", res.Content)
			}
			mustSealTurn(t, j)
			tc.act(t, j, root)
			out := runUndo(t, j, 1)
			assertNoHostile(t, out)
			if out != tc.want {
				t.Errorf("undo =\n%q\nwant\n%q", out, tc.want)
			}
			got, ok := readWorkspace(t, root, "a.txt")
			if !ok {
				got = []byte(absent)
			}
			if string(got) != tc.file {
				t.Errorf("a.txt = %q, want %q", got, tc.file)
			}
		})
	}
}
