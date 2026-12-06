package main

import (
	"fmt"
	"io/fs"
	"os"
	"sync"

	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
)

// mutationJournal is the RAM-only undo stack used by AgentFlow task mode's
// compositeJournal (agentflow_driver.go). The interactive REPL's /undo is
// backed by the durable checkpointJournal (#355); this type deliberately
// keeps the pre-#355 semantics for task mode until a task-mode requirement
// is filed. It implements agenttools.Journal, receiving a record after each
// applied write. Task mode has no /undo, so its undo (peek -> verify ->
// restore -> pop, over the same containment-checked Workspace primitives the
// tools use) lives with the tests that drive it, in
// journal_test_helpers_test.go.
type mutationJournal struct {
	ws   *agenttools.Workspace
	mu   sync.Mutex
	recs []agenttools.MutationRecord
}

func newMutationJournal(ws *agenttools.Workspace) *mutationJournal {
	return &mutationJournal{ws: ws}
}

// readForUndo is ReadFileWithModeForUndo for both undo journals, whose
// not-exist result is evidence about the target only while the root is
// reachable: a root renamed away also reads as not-exist, yet the file lives
// on wherever the root went. %v drops the root error's not-exist chain, so no
// caller mistakes it for absence.
// ponytail: the root is checked after the read, so a root moved away and back
// within one read still reads as absent; closing that needs the read itself to
// report which component was missing.
func readForUndo(ws *agenttools.Workspace, path string) ([]byte, fs.FileMode, error) {
	cur, mode, err := ws.ReadFileWithModeForUndo(path)
	if os.IsNotExist(err) {
		if rootErr := ws.VerifyRoot(); rootErr != nil {
			return nil, 0, fmt.Errorf("golem: workspace root unreachable: %v", rootErr)
		}
	}
	return cur, mode, err
}

// Record pushes a successful mutation. Safe for concurrent use.
func (j *mutationJournal) Record(rec agenttools.MutationRecord) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.recs = append(j.recs, rec)
}
