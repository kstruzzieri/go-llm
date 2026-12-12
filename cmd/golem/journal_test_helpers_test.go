package main

import (
	"errors"
	"fmt"
	"io"
	"os"

	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
)

// undo reverts the most recent mutation, writing status to out. Only tests
// call it: task mode, the RAM journal's one user, has no /undo (#917).
func (j *mutationJournal) undo(out io.Writer) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.recs) == 0 {
		_, _ = fmt.Fprintln(out, "nothing to undo")
		return
	}
	rec := j.recs[len(j.recs)-1] // peek

	// Bytes and mode come from ONE open handle so they cannot race apart;
	// the mode participates only for tracked records (#443 promotion).
	cur, curMode, err := readForUndo(j.ws, rec.Path)
	curExists := err == nil
	curHash := ""
	if err != nil && !os.IsNotExist(err) {
		_, _ = fmt.Fprintf(out, "cannot undo %s: file changed since golem wrote it\n", rec.Path)
		return // leave the record on the stack
	}
	if curExists {
		curHash = agenttools.ContentHash(cur)
	}
	if rec.TrackedMode && curExists && curMode != rec.AfterMode {
		// A tracked created file whose complete mode drifted — rwx, special
		// bits, or type — must not be deleted even with identical bytes.
		_, _ = fmt.Fprintf(out, "cannot undo %s: file changed since golem wrote it\n", rec.Path)
		return // leave the record on the stack
	}
	if !curExists {
		if !rec.Existed {
			// The created file is already gone — desired state reached. Pop and report.
			j.recs = j.recs[:len(j.recs)-1]
			_, _ = fmt.Fprintf(out, "undid %s (already absent)\n", rec.Path)
			return
		}
		_, _ = fmt.Fprintf(out, "cannot undo %s: file changed since golem wrote it\n", rec.Path)
		return // leave the record on the stack
	}
	if curHash != rec.AfterHash {
		_, _ = fmt.Fprintf(out, "cannot undo %s: file changed since golem wrote it\n", rec.Path)
		return // leave the record on the stack
	}

	expected := agenttools.FilePrecondition{Exists: true, Hash: rec.AfterHash}
	if rec.TrackedMode {
		expected.CheckMode, expected.Mode = true, rec.AfterMode
	}
	if rec.Existed {
		err = j.ws.WriteFileAtomicIfMatch(rec.Path, rec.PriorContent, expected)
	} else {
		err = j.ws.RemoveFileIfMatch(rec.Path, expected)
	}
	if err != nil {
		// Same two lines as checkpoint restoreFile: the shared exact refusal,
		// then the cause (which may carry joined cleanup failures).
		if errors.Is(err, agenttools.ErrPreconditionMismatch) {
			_, _ = fmt.Fprintf(out, checkpointUndoRefusal, rec.Path)
		}
		_, _ = fmt.Fprintf(out, "undo failed for %s: %v\n", rec.Path, err)
		return
	}
	j.recs = j.recs[:len(j.recs)-1] // pop only on success
	_, _ = fmt.Fprintf(out, "undid %s\n", rec.Path)
}
