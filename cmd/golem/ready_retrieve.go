package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"

	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
)

// retrieveReadyState tracks startup and replacement. Only pre-ready failure
// is terminal; a detached ready controller can accept a verified replacement.
type retrieveReadyState int

const (
	retrieveWarming retrieveReadyState = iota
	retrieveReady
	retrieveFailed
)

// readyRetrieve is the CLI lifecycle controller backing a single mounted
// *agenttools.LiveRetrieve instance. Locking, active-pointer validation,
// inflight accounting, retirement, and close drain live here; LiveRetrieve
// owns the model-facing Spec/Effect/Origin contract and fixed warming /
// unavailable observations, and may only ever delegate to *agenttools.Retrieve.
//
// acquire may run from parallel read-only dispatch goroutines (#235) while the
// background job transitions state, so all mutable state is RWMutex-guarded
// and pointer validation never holds the lock.
type readyRetrieve struct {
	tool     *agenttools.LiveRetrieve // immutable after newReadyRetrieve
	mu       sync.RWMutex
	state    retrieveReadyState
	reader   *retrievalReader
	closed   bool // close() ran; a later install must retire the incoming reader
	retiring sync.WaitGroup
	closeErr error
}

// retrievalReader owns one immutable generation's *agenttools.Retrieve tool
// and all resources that must outlive its admitted calls. readyRetrieve
// serializes WaitGroup admission against replacement; closeAfterDrain is
// therefore never concurrent with a new Add for the retired reader.
type retrievalReader struct {
	tool      *agenttools.Retrieve
	valid     func(context.Context) bool // immutable managed generation admission check; nil for explicit DBs
	inflight  sync.WaitGroup
	closeOnce sync.Once
	closeFn   func() error
	closeErr  error
}

func newRetrievalReader(tool *agenttools.Retrieve, closeFn func() error) *retrievalReader {
	return &retrievalReader{tool: tool, closeFn: closeFn}
}

func newOwnedRetrievalReader(tool *agenttools.Retrieve, store interface{ Close() error }) *retrievalReader {
	reader := &retrievalReader{tool: tool}
	reader.closeFn = func() error {
		var closeErr error
		if store != nil {
			if err := store.Close(); err != nil {
				closeErr = errors.Join(closeErr, fmt.Errorf("golem: close retrieval generation store: %w", err))
			}
		}
		return closeErr
	}
	return reader
}

func (r *retrievalReader) closeAfterDrain() error {
	if r == nil {
		return nil
	}
	r.inflight.Wait()
	r.closeOnce.Do(func() {
		if r.closeFn != nil {
			r.closeErr = r.closeFn()
		}
	})
	return r.closeErr
}

// newReadyRetrieve returns a controller in the warming state backing one
// shared *agenttools.LiveRetrieve instance.
func newReadyRetrieve() *readyRetrieve {
	r := &readyRetrieve{}
	r.tool = agenttools.NewLiveRetrieve(r.acquire)
	return r
}

// liveTool returns the concrete *agenttools.LiveRetrieve instance mounted on
// both the parent runtime and dispatch children.
func (r *readyRetrieve) liveTool() *agenttools.LiveRetrieve {
	if r == nil {
		return nil
	}
	return r.tool
}

// acquire admits one invocation against the active generation, returning the
// active *agenttools.Retrieve and its inflight release callback, or nil with
// warming=true while startup indexing is still in progress.
func (r *readyRetrieve) acquire(ctx context.Context) (*agenttools.Retrieve, func(), bool) {
	r.mu.RLock()
	state, reader, closed := r.state, r.reader, r.closed
	r.mu.RUnlock()
	if closed {
		return nil, nil, false
	}
	if state == retrieveWarming {
		return nil, nil, true
	}
	if state != retrieveReady || reader == nil {
		return nil, nil, false
	}
	// Pointer I/O never holds the controller mutex. A canceled caller must not
	// invalidate a healthy generation; retrieval itself keeps the caller's ctx.
	if reader.valid != nil && !reader.valid(context.WithoutCancel(ctx)) {
		r.detach(reader)
		return nil, nil, false
	}
	r.mu.RLock()
	if r.closed || r.reader != reader {
		r.mu.RUnlock()
		return nil, nil, false
	}
	reader.inflight.Add(1)
	r.mu.RUnlock()
	return reader.tool, reader.inflight.Done, false
}

// bindGeneration captures immutable identity at each managed construction site.
// Admission validates only the active pointer, never the generation's SQLite DB.
func (r *retrievalReader) bindGeneration(dbPath, workspaceID string, gen indexGeneration) {
	r.valid = func(ctx context.Context) bool {
		pointer, err := readActivePointer(ctx, dbPath)
		if gen.legacy {
			return errors.Is(err, os.ErrNotExist)
		}
		return err == nil && validatePointer(pointer, workspaceID) == nil && !pointer.Retired && pointer.Generation == gen.id
	}
}

// detach retires only the checked reader. An older validation cannot remove a
// newer installation, and pointer invalidation leaves the controller replaceable.
func (r *readyRetrieve) detach(reader *retrievalReader) {
	r.mu.Lock()
	if r.closed || r.state == retrieveFailed || r.reader != reader {
		r.mu.Unlock()
		return
	}
	r.reader = nil
	r.state = retrieveReady
	if reader != nil {
		r.retiring.Add(1)
	}
	r.mu.Unlock()
	r.drainRetired(reader)
}

func (r *readyRetrieve) drainRetired(reader *retrievalReader) {
	if reader == nil {
		return
	}
	go func() {
		defer r.retiring.Done()
		r.recordCloseError(reader.closeAfterDrain())
	}()
}

// install publishes reader for new calls and retires the previous generation
// after its already-admitted calls finish. It returns false when shutdown or a
// terminal pre-ready failure rejects the reader; rejected readers are closed.
func (r *readyRetrieve) install(reader *retrievalReader) bool {
	if reader == nil || reader.tool == nil {
		if reader != nil {
			r.recordCloseError(reader.closeAfterDrain())
		}
		return false
	}
	r.mu.Lock()
	if r.closed || r.state == retrieveFailed {
		r.mu.Unlock()
		r.recordCloseError(reader.closeAfterDrain())
		return false
	}
	old := r.reader
	r.reader = reader
	r.state = retrieveReady
	if old != nil {
		r.retiring.Add(1)
	}
	r.mu.Unlock()
	r.drainRetired(old)
	return true
}

// retarget moves the controller to another provider bundle (/use): reader is
// that bundle's reader over the index, nil when it has none to serve. The
// previous reader embeds through the superseded bundle, so it is always
// retired after its admitted calls finish. Unlike install, retarget also leaves
// the terminal failed state, which was a verdict about the previous bundle.
// Without a reader the controller is warming while an index job is about to
// run, else unavailable.
func (r *readyRetrieve) retarget(reader *retrievalReader, indexing bool) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		r.recordCloseError(reader.closeAfterDrain())
		return
	}
	old := r.reader
	r.reader = reader
	switch {
	case reader != nil:
		r.state = retrieveReady
	case indexing:
		r.state = retrieveWarming
	default:
		r.state = retrieveFailed
	}
	if old != nil {
		r.retiring.Add(1)
	}
	r.mu.Unlock()
	r.drainRetired(old)
}

// markFailed records terminal pre-ready failure so subsequent installs are
// rejected and LiveRetrieve returns its unavailable observation. First
// terminal transition wins, mirroring install.
func (r *readyRetrieve) markFailed() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state != retrieveWarming {
		return
	}
	r.state = retrieveFailed
}

// snapshot is the state and whether a reader is installed, read together
// under the lock. A detached reader keeps its state with no reader.
func (r *readyRetrieve) snapshot() (state retrieveReadyState, hasReader bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.state, r.reader != nil
}

func (r *readyRetrieve) hasReader() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.reader != nil
}

// recordCloseError retains asynchronous retirement failures for close.
func (r *readyRetrieve) recordCloseError(err error) {
	if err == nil {
		return
	}
	r.mu.Lock()
	r.closeErr = errors.Join(r.closeErr, err)
	r.mu.Unlock()
}

func (r *readyRetrieve) close() error {
	r.mu.Lock()
	reader := r.reader
	r.reader = nil
	r.closed = true
	r.mu.Unlock()
	r.recordCloseError(reader.closeAfterDrain())
	r.retiring.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closeErr
}
