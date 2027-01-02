package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/internal/secretscan"
	"github.com/kstruzzieri/go-llm/signing"
)

// errInterruptedUndoPending blocks new model turns while an interrupted undo
// exists (D5): the workspace is mid-rollback and new writes on top of a
// half-restored tree would make the remaining restore unsafe.
var errInterruptedUndoPending = errors.New("golem: an interrupted undo exists; run /undo to resume it before new work")

// checkpointJournal is the interactive REPL's durable undo journal (#355). It
// implements agenttools.PreparingJournal: every mutation persists a
// write-ahead intent BEFORE the workspace rename and marks it applied after,
// so every attempted change has signed write-ahead evidence. Intents group
// into one checkpoint per runOnce turn. Any signing, observation, or storage failure
// latches the journal and cancels the captured run context (D7); an expected
// quota refusal cancels only the current turn.
type checkpointJournal struct {
	ws       *agenttools.Workspace
	root     string              // canonical workspace root for lazy acquisition (ADR 0003)
	getenv   func(string) string // env lookup for lazy acquisition; nil => os.Getenv
	emit     func(string)        // receipt emitter for lazy acquisition inside Prepare
	store    *checkpointStore
	signer   signing.Signer
	verifier signing.Verifier

	// acquireMu serializes lazy store acquisition (ensureAcquired) against
	// Close and concurrent callers. Lock ordering: prepSem -> acquireMu -> mu.
	acquireMu     sync.Mutex
	ownsLazyStore bool

	// prepSem serializes each mutation from Prepare through its Commit/Abort
	// so DB intent order always equals filesystem write order.
	prepSem chan struct{}

	mu              sync.Mutex
	turnOpen        bool
	goal            string
	turnAt          time.Time
	cancel          context.CancelFunc
	cpID            int64             // 0 = no intent recorded this turn yet
	fatal           error             // first storage/hardening failure; latches until process exit
	quota           error             // quota refusal for this turn; cleared by sealTurn
	turnErr         error             // non-latching turn refusal (e.g. lease contention / interrupted undo); cleared by sealTurn
	callApprovals   map[string]string // per-call dispatch scope -> closed-enum approval mode (ADR 0005)
	requireApproval bool              // armed on host-approved turns so missing provenance fails closed
	onCommitted     func(mutationID, path, approvalMode, undoOf string, at time.Time)
	onUndoApplied   func(out io.Writer, checkpointID int64, paths, receiptIDs []string)
	gen             *agenttools.WorkspaceGeneration

	// crashAfterRestore, when non-nil, runs after a file's content is
	// restored but before its progress flag persists. Test seam for the
	// kill-and-rerun crash test; never set in production.
	crashAfterRestore func(path string)
}

func newCheckpointJournal(ws *agenttools.Workspace, store *checkpointStore, signer signing.Signer, verifier signing.Verifier) *checkpointJournal {
	return &checkpointJournal{ws: ws, store: store, signer: signer, verifier: verifier, prepSem: make(chan struct{}, 1)}
}

// newLazyCheckpointJournal constructs a durable checkpoint journal whose
// exclusive checkpoint store and lease are acquired lazily on first approved
// mutation (inside Prepare), /undo, /rewind confirmation, or live transition
// into /mode edit|auto or /allow-write (ADR 0003). Once acquired, the lease
// stays held until Close (process exit).
func newLazyCheckpointJournal(ws *agenttools.Workspace, root string, getenv func(string) string, emit func(string)) *checkpointJournal {
	return &checkpointJournal{ws: ws, root: root, getenv: getenv, emit: emit, prepSem: make(chan struct{}, 1)}
}

func (j *checkpointJournal) env() func(string) string {
	if j != nil && j.getenv != nil {
		return j.getenv
	}
	return os.Getenv
}

// acquired reports whether this journal currently owns an open checkpointStore
// and exclusive workspace lease.
func (j *checkpointJournal) acquired() bool {
	return j.currentStore() != nil
}

func (j *checkpointJournal) currentStore() *checkpointStore {
	if j == nil {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.store
}

func (j *checkpointJournal) snapshotHandles() (*checkpointStore, signing.Signer, signing.Verifier) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.store, j.signer, j.verifier
}

// recordCallApproval binds an opaque per-call dispatch scope to the closed-enum
// write-approval mode determined by the host approver (ADR 0005, ADR 0006).
func (j *checkpointJournal) recordCallApproval(scope, mode string) {
	if j == nil || scope == "" || !agenttools.ValidMutationApprovalModeV2(mode) {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.callApprovals == nil {
		j.callApprovals = make(map[string]string)
	}
	j.callApprovals[scope] = mode
}

// setRequireApproval enforces that every Prepare inside the current turn must
// match a host-recorded approval provenance entry.
func (j *checkpointJournal) setRequireApproval(require bool) {
	if j == nil {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.requireApproval = require
}

// setOnCommitted registers a host callback invoked when a forward or inverse
// mutation commits to the checkpoint store.
func (j *checkpointJournal) setOnCommitted(fn func(mutationID, path, approvalMode, undoOf string, at time.Time)) {
	if j == nil {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.onCommitted = fn
}

func (j *checkpointJournal) notifyCommitted(mutationID, path, approvalMode, undoOf string, at time.Time) {
	if j == nil {
		return
	}
	j.mu.Lock()
	fn := j.onCommitted
	j.mu.Unlock()
	if fn != nil {
		fn(mutationID, path, approvalMode, undoOf, at)
	}
}

func (j *checkpointJournal) setGeneration(gen *agenttools.WorkspaceGeneration) {
	if j == nil {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.gen = gen
}

func (j *checkpointJournal) currentGeneration() *agenttools.WorkspaceGeneration {
	if j == nil {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.gen
}

func (j *checkpointJournal) setOnUndoApplied(fn func(out io.Writer, checkpointID int64, paths, receiptIDs []string)) {
	if j == nil {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.onUndoApplied = fn
}

func (j *checkpointJournal) notifyUndoApplied(out io.Writer, checkpointID int64, paths, receiptIDs []string) {
	if j == nil {
		return
	}
	j.mu.Lock()
	fn := j.onUndoApplied
	j.mu.Unlock()
	if fn != nil {
		fn(out, checkpointID, paths, receiptIDs)
	}
}

// Close releases the checkpoint store if it was acquired lazily by this
// journal. Safe to call on an unacquired or eagerly-backed journal (no-op) and
// safe to call more than once.
func (j *checkpointJournal) Close() error {
	if j == nil {
		return nil
	}
	j.acquireMu.Lock()
	defer j.acquireMu.Unlock()
	j.mu.Lock()
	if !j.ownsLazyStore || j.store == nil {
		j.mu.Unlock()
		return nil
	}
	store := j.store
	j.store = nil
	j.signer = nil
	j.verifier = nil
	j.ownsLazyStore = false
	j.mu.Unlock()
	return store.Close()
}

// ensureAcquired lazily acquires the workspace's exclusive checkpoint lease,
// loads its mutation signing key, and runs startup recovery (ADR 0003). On any
// failure (including errCheckpointLeaseHeld contention) it closes partial
// handles so no lease leaks and does NOT latch j.fatal, allowing a clean retry
// once contention clears.
func (j *checkpointJournal) ensureAcquired(ctx context.Context, emit func(string)) error {
	j.acquireMu.Lock()
	defer j.acquireMu.Unlock()

	j.mu.Lock()
	if j.fatal != nil {
		err := fmt.Errorf("golem: checkpoint journal disabled by an earlier failure: %w", j.fatal)
		j.mu.Unlock()
		return err
	}
	if j.store != nil {
		j.mu.Unlock()
		return nil
	}
	j.mu.Unlock()

	if emit == nil {
		emit = j.emit
	}
	store, err := openCheckpointStoreFn(ctx, j.env(), j.root)
	if err != nil {
		return err
	}
	signer, verifier, err := loadMutationSigning(ctx, j.env(), j.root, store, emit)
	if err != nil {
		return errors.Join(err, store.Close())
	}
	tmp := &checkpointJournal{ws: j.ws, store: store, signer: signer, verifier: verifier}
	if err := tmp.recoverStartup(ctx, emit); err != nil {
		return errors.Join(err, store.Close())
	}

	j.mu.Lock()
	j.store = store
	j.signer = signer
	j.verifier = verifier
	j.ownsLazyStore = true
	j.mu.Unlock()
	return nil
}

// fileState is a live or simulated file state: a content hash, or absent.
// mode/modeKnown carry the complete file mode where available (live reads,
// and simulated states derived from them); equal() deliberately compares
// content identity only — mode participates solely through matchesAfter's
// tracked-record guard (#443).
type fileState struct {
	absent    bool
	hash      string
	mode      fs.FileMode
	modeKnown bool
}

func (a fileState) equal(b fileState) bool {
	return a.absent == b.absent && a.hash == b.hash
}

// undoTargetFrom is the state a file reaches after undoing f, derived from
// the state cur it currently holds. A create undoes to absent. An update
// undoes via WriteFileAtomicIfMatch, which preserves the verified permission bits —
// so the simulated state carries cur's mode forward, keeping a tracked
// older record verifiable across intervening legacy updates (#443).
func undoTargetFrom(cur fileState, f checkpointFile) fileState {
	if !f.existed {
		return fileState{absent: true}
	}
	return fileState{hash: f.priorHash, mode: cur.mode, modeKnown: cur.modeKnown}
}

// liveState reads a workspace file through the same containment-checked
// primitive the RAM journal uses, taking bytes and the complete mode from
// one open handle. Absence is a state, not an error; any other read failure
// (symlink, directory, permission) is surfaced so callers refuse rather
// than guess.
func (j *checkpointJournal) liveState(path string) (fileState, error) {
	cur, mode, err := readForUndo(j.ws, path)
	if err != nil {
		if os.IsNotExist(err) {
			return fileState{absent: true}, nil
		}
		return fileState{}, err
	}
	return fileState{hash: agenttools.ContentHash(cur), mode: mode, modeKnown: true}, nil
}

// latch records the first fatal failure and cancels the captured run context.
func (j *checkpointJournal) latch(err error) {
	j.mu.Lock()
	if j.fatal == nil {
		j.fatal = err
	}
	cancel := j.cancel
	j.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// fatalErr reports the latched failure, or nil while the journal is healthy.
func (j *checkpointJournal) fatalErr() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.fatal
}

// beginTurn arms the journal for one runOnce turn, capturing that run's
// cancel function. It refuses the turn while the journal is latched or an
// interrupted undo exists; slash commands remain usable either way.
// For an unacquired lazy journal, beginTurn never acquires the exclusive
// checkpoint lease: it checks only a side-effect-free snapshot peek for known
// interrupted undos, deferring exclusive lease acquisition (and live undoing
// verification) until Prepare runs on an approved mutation (ADR 0003).
func (j *checkpointJournal) beginTurn(ctx context.Context, goal string, cancel context.CancelFunc) error {
	j.mu.Lock()
	if j.fatal != nil {
		err := fmt.Errorf("golem: checkpoint journal disabled by an earlier failure: %w", j.fatal)
		j.mu.Unlock()
		return err
	}
	store := j.store
	j.mu.Unlock()

	if store != nil {
		n, err := store.countState(ctx, checkpointUndoing)
		if err != nil {
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				j.mu.Lock()
				if j.fatal == nil {
					j.fatal = err
				}
				j.mu.Unlock()
			}
			return err
		}
		if n > 0 {
			return errInterruptedUndoPending
		}
	} else {
		sum := peekCheckpointSummary(ctx, j.env(), j.root)
		if sum.undoing > 0 {
			return errInterruptedUndoPending
		}
	}

	j.mu.Lock()
	defer j.mu.Unlock()
	if j.fatal != nil {
		return fmt.Errorf("golem: checkpoint journal disabled by an earlier failure: %w", j.fatal)
	}
	j.turnOpen, j.goal, j.turnAt, j.cancel = true, goal, time.Now(), cancel
	j.cpID, j.quota, j.turnErr = 0, nil, nil
	j.callApprovals = nil
	j.requireApproval = false
	return nil
}

// Prepare persists one write-ahead intent for the current turn, lazily
// acquiring the exclusive checkpoint lease if needed and lazily creating the
// turn's open checkpoint. It blocks until any earlier prepared mutation
// resolves, keeping DB order equal to filesystem order.
func (j *checkpointJournal) Prepare(rec agenttools.MutationRecord) (agenttools.PreparedMutation, error) {
	j.prepSem <- struct{}{}
	release := func() { <-j.prepSem }

	j.mu.Lock()
	if j.fatal != nil {
		err := fmt.Errorf("golem: checkpoint journal disabled by an earlier failure: %w", j.fatal)
		j.mu.Unlock()
		release()
		return nil, err
	}
	if !j.turnOpen {
		j.mu.Unlock()
		release()
		return nil, errors.New("golem: mutation outside an active turn")
	}
	goal, at, cancel := j.goal, j.turnAt, j.cancel
	needsAcquire := j.store == nil
	approvalMode := ""
	if rec.CallScope != "" && j.callApprovals != nil {
		approvalMode = j.callApprovals[rec.CallScope]
		delete(j.callApprovals, rec.CallScope)
	}
	requireApproval := j.requireApproval
	j.mu.Unlock()

	if requireApproval && approvalMode == "" {
		err := errors.New("golem: missing write approval provenance")
		j.latch(err)
		release()
		return nil, err
	}

	if needsAcquire {
		if err := j.ensureAcquired(context.Background(), j.emit); err != nil {
			// Non-latching refusal (ADR 0003): contention or store open
			// failure before any mutation leaves the workspace untouched and
			// remains retryable on later turns or slash commands.
			j.mu.Lock()
			j.turnErr = err
			j.mu.Unlock()
			if cancel != nil {
				cancel()
			}
			release()
			return nil, err
		}
	}
	store, signer, verifier := j.snapshotHandles()
	if store == nil {
		err := errors.New("golem: checkpoint store closed")
		j.mu.Lock()
		j.turnErr = err
		j.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		release()
		return nil, err
	}
	if needsAcquire {
		// Recheck D5 under the live leased store before mutating any file:
		// a peek could not inspect a busy or WAL-dirty store at turn start.
		n, err := store.countState(context.Background(), checkpointUndoing)
		if err != nil {
			j.latch(err)
			release()
			return nil, err
		}
		if n > 0 {
			j.mu.Lock()
			j.turnErr = errInterruptedUndoPending
			j.mu.Unlock()
			if cancel != nil {
				cancel()
			}
			release()
			return nil, errInterruptedUndoPending
		}
	}
	path, err := j.ws.CanonicalPathForUndo(rec.Path)
	if err != nil {
		release()
		return nil, fmt.Errorf("golem: canonicalize checkpoint path: %w", err)
	}
	rec.Path = filepath.ToSlash(path)
	intent, err := signIntentWith(store, signer, verifier, rec)
	if err != nil {
		j.latch(err)
		release()
		return nil, err
	}
	raw, err := signing.MarshalCanonical(intent)
	if err != nil {
		j.latch(err)
		release()
		return nil, err
	}
	var approvalRaw []byte
	if approvalMode != "" {
		approval, aerr := signApprovalWith(signer, verifier, intent, approvalMode)
		if aerr != nil {
			j.latch(aerr)
			release()
			return nil, aerr
		}
		approvalRaw, aerr = signing.MarshalCanonical(approval)
		if aerr != nil {
			j.latch(aerr)
			release()
			return nil, aerr
		}
	}
	cpID, fileID, err := store.prepareSignedIntentWithApproval(context.Background(), goal, at, rec, raw, approvalRaw)
	if err != nil {
		if checkpointQuotaOnly(err) {
			// Expected policy refusal (D7/D8): cancel this turn, keep the
			// journal healthy for the next one.
			j.mu.Lock()
			j.quota = err
			j.mu.Unlock()
			if cancel != nil {
				cancel()
			}
		} else {
			j.latch(err)
		}
		release()
		return nil, err
	}
	j.mu.Lock()
	j.cpID = cpID
	j.mu.Unlock()
	return &checkpointPrepared{j: j, store: store, signer: signer, verifier: verifier, fileID: fileID, intent: intent, approvalMode: approvalMode, release: release}, nil
}

func checkpointQuotaOnly(err error) bool {
	if err == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		errs := joined.Unwrap()
		if len(errs) == 0 {
			return false
		}
		for _, child := range errs {
			if !checkpointQuotaOnly(child) {
				return false
			}
		}
		return true
	}
	if child := errors.Unwrap(err); child != nil {
		return checkpointQuotaOnly(child)
	}
	return err == errCheckpointQuota
}

// Record cannot witness a write: only the prepared protocol observes landing.
// Keep this method solely to satisfy Journal and fail closed for direct callers.
func (j *checkpointJournal) Record(agenttools.MutationRecord) {
	j.latch(errors.New("golem: Record cannot attest a mutation; use Prepare before writing"))
}

func signIntentWith(store *checkpointStore, signer signing.Signer, verifier signing.Verifier, rec agenttools.MutationRecord) (agenttools.MutationReceipt, error) {
	if signer == nil || verifier == nil {
		return agenttools.MutationReceipt{}, signing.ErrUninitializedKey
	}
	before := "absent"
	if rec.Existed {
		before = agenttools.ContentHash(rec.PriorContent)
	}
	body := agenttools.MutationReceiptBody{
		Kind: "intent", MutationID: rand.Text(),
		WorkspaceHash: store.workspaceHash, Path: rec.Path,
		BeforeHash: before, AfterHash: rec.AfterHash,
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano), AgentID: signer.KeyID(),
	}
	if rec.TrackedMode {
		if rec.AfterMode > 0o777 {
			return agenttools.MutationReceipt{}, errors.New("golem: invalid tracked mutation mode")
		}
		mode := uint32(rec.AfterMode)
		body.AfterMode = &mode
	}
	intent, err := agenttools.SignMutationReceipt(context.Background(), signer, body)
	if err != nil {
		return agenttools.MutationReceipt{}, err
	}
	if err := agenttools.VerifyMutationReceipt(context.Background(), verifier, intent); err != nil {
		return agenttools.MutationReceipt{}, err
	}
	return intent, nil
}

func signApprovalWith(signer signing.Signer, verifier signing.Verifier, receipt agenttools.MutationReceipt, approvalMode string) (agenttools.MutationApprovalRecord, error) {
	if signer == nil || verifier == nil {
		return agenttools.MutationApprovalRecord{}, signing.ErrUninitializedKey
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if approvalMode == agenttools.ApprovalModeGrantFile {
		body := agenttools.MutationApprovalBodyV2{
			Version:       agenttools.MutationApprovalVersionV2,
			MutationID:    receipt.Body.MutationID,
			WorkspaceHash: receipt.Body.WorkspaceHash,
			Path:          receipt.Body.Path,
			AfterHash:     receipt.Body.AfterHash,
			Timestamp:     now,
			AgentID:       signer.KeyID(),
			ApprovalMode:  approvalMode,
		}
		approval, err := agenttools.SignMutationApprovalV2(context.Background(), signer, body)
		if err != nil {
			return agenttools.MutationApprovalRecord{}, err
		}
		if err := agenttools.VerifyMutationApprovalV2(context.Background(), verifier, approval); err != nil {
			return agenttools.MutationApprovalRecord{}, err
		}
		if err := agenttools.BindMutationApprovalV2(receipt, approval); err != nil {
			return agenttools.MutationApprovalRecord{}, err
		}
		return agenttools.MutationApprovalRecord{
			Version: agenttools.MutationApprovalVersionV2,
			Body: agenttools.MutationApprovalBody{
				MutationID:    approval.Body.MutationID,
				WorkspaceHash: approval.Body.WorkspaceHash,
				Path:          approval.Body.Path,
				AfterHash:     approval.Body.AfterHash,
				Timestamp:     approval.Body.Timestamp,
				AgentID:       approval.Body.AgentID,
				ApprovalMode:  approval.Body.ApprovalMode,
			},
			Signature: approval.Signature,
		}, nil
	}
	body := agenttools.MutationApprovalBody{
		MutationID:    receipt.Body.MutationID,
		WorkspaceHash: receipt.Body.WorkspaceHash,
		Path:          receipt.Body.Path,
		AfterHash:     receipt.Body.AfterHash,
		Timestamp:     now,
		AgentID:       signer.KeyID(),
		ApprovalMode:  approvalMode,
	}
	approval, err := agenttools.SignMutationApproval(context.Background(), signer, body)
	if err != nil {
		return agenttools.MutationApprovalRecord{}, err
	}
	if err := agenttools.VerifyMutationApproval(context.Background(), verifier, approval); err != nil {
		return agenttools.MutationApprovalRecord{}, err
	}
	if err := agenttools.BindMutationApproval(receipt, approval); err != nil {
		return agenttools.MutationApprovalRecord{}, err
	}
	return agenttools.MutationApprovalRecord{
		Version:   agenttools.MutationApprovalVersionV1,
		Body:      approval.Body,
		Signature: approval.Signature,
	}, nil
}

// checkpointPrepared is the open intent handle for one mutation. Exactly one
// of Commit or Abort runs; either releases the serialization slot.
type checkpointPrepared struct {
	j            *checkpointJournal
	store        *checkpointStore
	signer       signing.Signer
	verifier     signing.Verifier
	fileID       int64
	intent       agenttools.MutationReceipt
	approvalMode string
	release      func()
	once         sync.Once
}

func (p *checkpointPrepared) Commit() error { return p.resolve(true) }
func (p *checkpointPrepared) Abort() error  { return p.resolve(false) }

func (p *checkpointPrepared) resolve(commit bool) error {
	err := errors.New("golem: prepared mutation already resolved")
	p.once.Do(func() {
		defer p.release()
		if commit {
			err = p.commit()
		} else {
			err = p.store.abortIntent(context.Background(), p.fileID)
		}
		if err != nil {
			p.j.latch(err)
		}
	})
	return err
}

// commit signs only the observed expected after-state. Unlike undo's
// matchesAfter, a vanished create is a mismatch here, never an applied write.
func (p *checkpointPrepared) commit() error {
	body := p.intent.Body
	live, err := p.j.liveState(body.Path)
	if err != nil {
		return fmt.Errorf("golem: mutation after-state: %w", checkpointDisplayError{cause: err})
	}
	if live.absent || live.hash != body.AfterHash || body.AfterMode != nil && (!live.modeKnown || live.mode != fs.FileMode(*body.AfterMode)) {
		return fmt.Errorf("golem: mutation after-state mismatch for %s", checkpointDisplayText(body.Path))
	}
	body.Kind, body.Timestamp = "applied", time.Now().UTC().Format(time.RFC3339Nano)
	applied, err := agenttools.SignMutationReceipt(context.Background(), p.signer, body)
	if err != nil {
		return err
	}
	if err := agenttools.VerifyMutationReceipt(context.Background(), p.verifier, applied); err != nil {
		return err
	}
	raw, err := signing.MarshalCanonical(applied)
	if err != nil {
		return err
	}
	commitErr := p.store.commitSignedIntent(context.Background(), p.fileID, raw)
	if checkpointCommitted(commitErr) {
		p.j.notifyCommitted(body.MutationID, body.Path, p.approvalMode, "", time.Now().UTC())
	}
	return commitErr
}

// sealedCheckpoint reports the sealed turn checkpoint ID and distinct file count.
type sealedCheckpoint struct {
	id    int64
	files int
}

// sealTurn completes the turn's checkpoint on every runOnce exit path
// (success, cancellation, provider error): writes applied before an interrupt
// must stay undoable. It returns the sealed checkpoint ID and distinct applied
// file count (zero when no mutations landed). The returned error joins this
// turn's quota refusal, any latched failure, and a seal failure; a seal failure
// latches and keeps the checkpoint ID so nothing pretends the seal happened.
func (j *checkpointJournal) sealTurn(ctx context.Context) (sealedCheckpoint, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.turnOpen = false
	j.cancel = nil
	j.callApprovals = nil
	j.requireApproval = false
	var errs []error
	if j.quota != nil {
		errs = append(errs, j.quota)
		j.quota = nil
	}
	if j.turnErr != nil {
		errs = append(errs, j.turnErr)
		j.turnErr = nil
	}
	if j.fatal != nil {
		errs = append(errs, j.fatal)
	}
	var saved sealedCheckpoint
	if j.cpID != 0 {
		cpID := j.cpID
		files, err := j.store.seal(ctx, cpID)
		if err != nil {
			if j.fatal == nil {
				j.fatal = err
			}
			errs = append(errs, err)
			if checkpointCommitted(err) && files > 0 {
				saved = sealedCheckpoint{id: cpID, files: files}
			}
			return saved, errors.Join(errs...)
		}
		if files > 0 {
			saved = sealedCheckpoint{id: cpID, files: files}
		}
		j.cpID = 0
	}
	return saved, errors.Join(errs...)
}

// recoverStartup classifies interrupted forward writes conservatively for
// undo bookkeeping. It authenticates evidence but never signs historical success:
// even live == prior could hide a same-byte write, so unresolved intents survive.
// Each group's result goes to emit (nil is allowed) right after that group is
// sealed: the seal is durable and one-shot, so its receipt prints when the
// seal lands. The checkpoints_one_open index allows one open group.
func (j *checkpointJournal) recoverStartup(ctx context.Context, emit func(string)) error {
	groups, err := j.store.loadGroups(ctx, checkpointOpen, 0, false)
	if err != nil {
		return err
	}
	for _, g := range groups {
		// Authenticate the whole group before changing any recovery progress.
		unconfirmed := 0
		for _, f := range g.files {
			if !f.forwardMutationID.Valid || f.forwardMutationID.String == "" {
				return newIndexRefusal([]string{"an unfinished checkpoint has no verifiable intent, so recovery stopped"}, "golem: checkpoint has no verifiable forward intent")
			}
			entry, err := j.store.loadReceipt(ctx, f.forwardMutationID.String)
			if err != nil {
				return mutationHistoryError{cause: err}
			}
			intent, err := authenticateCheckpointReceipt(ctx, j.verifier, entry)
			if err != nil {
				return mutationHistoryError{cause: err}
			}
			if err := j.store.bindForwardReceipt(f, intent); err != nil {
				return err
			}
			if entry.appliedJSON == nil {
				unconfirmed++
			}
		}
		kept := 0
		for _, f := range g.files {
			if f.applied {
				kept++
				continue
			}
			live, err := j.liveState(f.path)
			if err != nil {
				// The path came from a model's tool call: screened and capped.
				return newIndexRefusal([]string{withErrno("checkpoint recovery could not classify "+cappedUndoPath(f.path), err)},
					"golem: checkpoint recovery cannot classify %s: %w", checkpointDisplayText(f.path), checkpointDisplayError{cause: err})
			}
			if live.equal(undoTargetFrom(live, f)) {
				if err := j.store.recoverDropIntent(ctx, f.id); err != nil {
					return err
				}
				continue
			}
			if err := j.store.recoverCommitIntent(ctx, f.id); err != nil {
				return err
			}
			kept++
		}
		_, err := j.store.seal(ctx, g.id)
		if emit != nil && checkpointCommitted(err) {
			if kept > 0 {
				emit(fmt.Sprintf("recovered an interrupted turn as a checkpoint (%d file(s)); /undo can revert it", kept))
			}
			if unconfirmed > 0 {
				emit(fmt.Sprintf("recovered %d unconfirmed mutation attempt(s); no applied receipt", unconfirmed))
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// checkpointUndoRefusal is the exact refusal text shared with the RAM
// journal: printed for every divergence classification, including non-absence
// read errors (symlink/directory replacement), so refusal output never leaks
// why a path could not be classified.
const checkpointUndoRefusal = "cannot undo %s: file changed since golem wrote it\n"

// checkpointDisplayText preserves ordinary text while escaping controls and
// other non-graphic runes so a path or nested path error cannot forge output.
func checkpointDisplayText(text string) string {
	quoted := strconv.QuoteToGraphic(text)
	return quoted[1 : len(quoted)-1]
}

// withheldPathText stands in for a recorded name that looks like a
// credential.
const withheldPathText = "a file whose name looks like a credential"

// undoPathText is a path golem recorded in the user's workspace, for an /undo
// line (#917): cleaned, or withheld when the recorded name or its cleaned
// spelling looks like a credential (escaping can hide a token's boundary from
// one scan or the other). The repairs need the name; the screen keeps one that
// holds a secret off the terminal.
func undoPathText(path string) string {
	text := displayField(path)
	if len(secretscan.Scan(path)) > 0 || len(secretscan.Scan(text)) > 0 {
		return withheldPathText
	}
	return text
}

// cappedUndoPath is undoPathText, capped as a field on a failure line.
func cappedUndoPath(path string) string {
	if undoPathText(path) == withheldPathText {
		return withheldPathText
	}
	return cappedField(path)
}

// checkpointDisplayError keeps errors.Is/As working while preventing a nested
// filesystem error from reintroducing a control-bearing path into its text.
type checkpointDisplayError struct{ cause error }

func (e checkpointDisplayError) Error() string { return checkpointDisplayText(e.cause.Error()) }
func (e checkpointDisplayError) Unwrap() error { return e.cause }

// matchesAfter reports whether cur is a valid starting state for undoing f:
// exactly the recorded after state, or — parity with the RAM journal — an
// already-absent file when the record was a create. A tracked record (#443
// promotion) additionally requires the complete mode to match: identical
// bytes with drifted permission, special, or type bits refuse, and an
// unknown mode fails closed rather than guessing.
func matchesAfter(cur fileState, f checkpointFile) bool {
	if cur.absent {
		return !f.existed
	}
	if cur.hash != f.afterHash {
		return false
	}
	if f.trackedMode {
		return cur.modeKnown && cur.mode == f.afterMode
	}
	return true
}

// undo reverts the n newest completed checkpoints (#355): resume-first when an
// undo was interrupted, all-file chain preflight before any change, reverse
// mutation order, persisted per-file progress, and deletion only when a guard
// proves every applied row restored.
func (j *checkpointJournal) undo(ctx context.Context, out io.Writer, n int) {
	interrupted, err := j.store.undoingGroups(ctx)
	if err != nil {
		_, _ = fmt.Fprintln(out, "undo failed: "+describeFailure(err).line("the checkpoints could not be read"))
		return
	}
	if len(interrupted) > 0 {
		if j.restoreGroups(ctx, out, interrupted) {
			_, _ = fmt.Fprintln(out, "resumed interrupted undo; run /undo again to undo more")
		}
		return
	}

	groups, err := j.store.newestCompleted(ctx, n)
	if err != nil {
		_, _ = fmt.Fprintln(out, "undo failed: "+describeFailure(err).line("the checkpoints could not be read"))
		return
	}
	if len(groups) == 0 {
		_, _ = fmt.Fprintln(out, "nothing to undo")
		return
	}
	if len(groups) < n {
		_, _ = fmt.Fprintf(out, "cannot undo %d: only %d checkpoint(s) available\n", n, len(groups))
		return
	}

	j.restoreGroups(ctx, out, groups)
}

// checkpointEvidence separates authenticated facts from mutable progress.
type checkpointEvidence struct {
	forward          agenttools.MutationReceipt
	completedInverse string
	unconfirmed      bool
	unsigned         bool
	invalid          bool
}

// checkpointEvidenceFor authenticates the retained ledger before returning any
// labels or restore authority. Only evidence relevant to these rows is retained.
func (j *checkpointJournal) checkpointEvidenceFor(ctx context.Context, groups []checkpointGroup) (map[int64]*checkpointEvidence, error) {
	result := make(map[int64]*checkpointEvidence)
	selected := make(map[string]*checkpointEvidence)
	for _, g := range groups {
		for _, f := range g.files {
			e := &checkpointEvidence{unsigned: !f.forwardMutationID.Valid}
			result[f.id] = e
			if e.unsigned {
				e.invalid = f.inverseMutationID.Valid
				continue
			}
			entry, err := j.store.loadReceipt(ctx, f.forwardMutationID.String)
			if err != nil {
				e.invalid = true
				continue
			}
			e.forward, err = authenticateCheckpointReceipt(ctx, j.verifier, entry)
			if err != nil {
				return nil, err
			}
			e.invalid = j.store.bindForwardReceipt(f, e.forward) != nil
			e.unconfirmed = entry.appliedJSON == nil
			selected[f.forwardMutationID.String] = e
			if f.inverseMutationID.Valid {
				inverse, err := j.store.loadReceipt(ctx, f.inverseMutationID.String)
				if err != nil {
					e.invalid = true
					continue
				}
				intent, err := authenticateCheckpointReceipt(ctx, j.verifier, inverse)
				if err != nil {
					return nil, err
				}
				if bindInverseReceipt(e.forward, intent) != nil {
					e.invalid = true
				}
			}
		}
	}
	// ponytail: full-history authentication remains O(retained history); a trusted
	// index needs a separate integrity design if bounded-page batching falls short.
	for cursor := int64(0); ; {
		entries, err := j.store.scanReceipts(ctx, cursor, 100)
		if err != nil {
			return nil, err
		}
		if len(entries) == 0 {
			break
		}
		intents, err := j.authenticateReceiptPage(ctx, entries)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			intent := intents[entry.mutationID]
			cursor = entry.sequence
			if intent.Body.UndoOf == "" {
				continue
			}
			e := selected[intent.Body.UndoOf]
			original, ok := intents[intent.Body.UndoOf]
			if !ok {
				if e != nil {
					e.invalid = true
					continue
				}
				return nil, sql.ErrNoRows
			}
			if err := bindInverseReceipt(original, intent); err != nil {
				if e != nil {
					e.invalid = true
					continue
				}
				return nil, err
			}
			if e == nil {
				continue
			}
			if entry.appliedJSON == nil {
				e.unconfirmed = true
			} else {
				e.completedInverse = entry.mutationID
			}
		}
	}
	for _, g := range groups {
		for _, f := range g.files {
			if f.restored && result[f.id].completedInverse == "" {
				result[f.id].unconfirmed = true
			}
		}
	}
	return result, nil
}

// authenticateReceiptPage verifies every row before using UndoOf to batch-load
// originals. Its map lives for one bounded page only: later commands re-read
// and authenticate all history, including originals whose snapshots were pruned.
func (j *checkpointJournal) authenticateReceiptPage(ctx context.Context, entries []checkpointReceipt) (map[string]agenttools.MutationReceipt, error) {
	intents := make(map[string]agenttools.MutationReceipt, len(entries))
	for _, entry := range entries {
		intent, err := authenticateCheckpointReceipt(ctx, j.verifier, entry)
		if err != nil {
			return nil, err
		}
		intents[entry.mutationID] = intent
	}
	var ids []string
	needed := make(map[string]bool)
	for _, entry := range entries {
		id := intents[entry.mutationID].Body.UndoOf
		if _, present := intents[id]; id != "" && !present && !needed[id] {
			ids = append(ids, id)
			needed[id] = true
		}
	}
	originals, err := j.store.loadReceipts(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, entry := range originals {
		intent, err := authenticateCheckpointReceipt(ctx, j.verifier, entry)
		if err != nil {
			return nil, err
		}
		intents[entry.mutationID] = intent
	}
	return intents, nil
}

// restoreGroups shares all-file authentication and chain simulation between
// ordinary undo and resume. Completed inverses and restored rows only reconcile
// bookkeeping: they never change the simulated or live state.
func (j *checkpointJournal) restoreGroups(ctx context.Context, out io.Writer, groups []checkpointGroup) bool {
	evidence, err := j.checkpointEvidenceFor(ctx, groups)
	if err != nil {
		_, _ = fmt.Fprintln(out, "undo failed: receipt history unverifiable: "+describeFailure(err).line("a receipt could not be read or authenticated"))
		return false
	}
	for _, g := range groups {
		for _, f := range g.files {
			e := evidence[f.id]
			if e.invalid || e.unsigned {
				_, _ = fmt.Fprintln(out, "undo failed: checkpoint has no valid authenticated receipts")
				return false
			}
			if !f.restored && e.completedInverse == "" && f.existed && agenttools.ContentHash(f.priorContent) != e.forward.Body.BeforeHash {
				_, _ = fmt.Fprintln(out, "undo failed: checkpoint prior content does not match signed hash")
				return false
			}
		}
	}
	expected := make(map[string]fileState)
	for _, g := range groups {
		for _, f := range g.files {
			if f.restored || evidence[f.id].completedInverse != "" {
				continue
			}
			cur, seen := expected[f.path]
			if !seen {
				cur, err = j.liveState(f.path)
				if err != nil {
					_, _ = fmt.Fprintf(out, checkpointUndoRefusal, undoPathText(f.path))
					return false
				}
			}
			alreadyTarget := g.state == checkpointUndoing && cur.equal(undoTargetFrom(cur, f))
			if !alreadyTarget && !matchesAfter(cur, f) {
				_, _ = fmt.Fprintf(out, checkpointUndoRefusal, undoPathText(f.path))
				return false
			}
			expected[f.path] = undoTargetFrom(cur, f)
		}
	}
	ids := []int64{}
	for _, g := range groups {
		if g.state == checkpointCompleted {
			ids = append(ids, g.id)
		}
	}
	if len(ids) > 0 {
		if err := j.store.markUndoing(ctx, ids); err != nil {
			_, _ = fmt.Fprintln(out, "undo failed: "+describeFailure(err).line("the checkpoints could not be marked for undo"))
			return false
		}
	}
	for _, g := range groups {
		unconfirmed := false
		var restoredPaths []string
		var inverseIDs []string
		for _, f := range g.files {
			e := evidence[f.id]
			if !f.restored {
				ok, invID := j.restoreFile(out, f, e)
				if !ok {
					_, _ = fmt.Fprintln(out, "undo interrupted; run /undo to resume")
					return false
				}
				restoredPaths = append(restoredPaths, f.path)
				if invID != "" {
					inverseIDs = append(inverseIDs, invID)
				}
			} else {
				restoredPaths = append(restoredPaths, f.path)
				if e.completedInverse != "" {
					inverseIDs = append(inverseIDs, e.completedInverse)
				}
			}
			unconfirmed = unconfirmed || e.unconfirmed
		}
		err := j.store.deleteRestored(context.Background(), g.id)
		fallback := "the restored checkpoint could not be removed"
		if checkpointCommitted(err) {
			label := "[receipts verified]"
			if unconfirmed {
				label = "[unconfirmed]"
			}
			_, _ = fmt.Fprintf(out, "undid checkpoint: %s %s\n", g.goal, label)
			j.notifyUndoApplied(out, g.id, restoredPaths, inverseIDs)
			fallback = undoUnsecuredText
		}
		if err != nil {
			j.latch(err)
			_, _ = fmt.Fprintln(out, "undo failed: "+phaseFailureText(err, fallback))
			return false
		}
	}
	return true
}

// The phase sentences of an /undo failure line, by how far the undo got: each
// is true only in its phase (#917). A write that returns an error installed
// nothing. Undoing a file the turn created removes it, so its sentences say
// removed.
const (
	undoNotRestoredText = "the file was not restored"
	undoUnconfirmedText = "the file was written, but its restored contents could not be confirmed"
	undoUnrecordedText  = "the file was restored, but its undo record could not be saved"
	undoNotRemovedText  = "the file was not removed"
	undoUnremovedText   = "the file was removed, but its removal could not be confirmed"
	undoRemovedText     = "the file was removed, but its undo record could not be saved"
	undoUnsecuredText   = "the undo was recorded, but the checkpoint database files could not be re-secured"
)

// restoreFile is called only after whole-batch authentication. It preserves the
// immediate live guard, signs one new attempt before touching the filesystem,
// and atomically commits observed applied evidence with restored progress.
func (j *checkpointJournal) restoreFile(out io.Writer, f checkpointFile, e *checkpointEvidence) (bool, string) {
	ctx := context.Background()
	// phase says how far the undo got; a cause the view names follows it.
	fail := func(err error, phase string) (bool, string) {
		j.latch(err)
		if errors.Is(err, agenttools.ErrPreconditionMismatch) {
			_, _ = fmt.Fprintf(out, checkpointUndoRefusal, undoPathText(f.path))
		}
		_, _ = fmt.Fprintln(out, "undo failed for "+undoPathText(f.path)+": "+phaseFailureText(err, phase))
		return false, ""
	}
	notRestored, unconfirmed, unrecorded := undoNotRestoredText, undoUnconfirmedText, undoUnrecordedText
	if !f.existed {
		notRestored, unconfirmed, unrecorded = undoNotRemovedText, undoUnremovedText, undoRemovedText
	}
	// finish records a file whose target state is reached: a failure before
	// the store commits leaves the record unsaved, one after it (the receipt
	// already printed) leaves the database files unsecured.
	finish := func(err error, receipt, invID string) (bool, string) {
		if checkpointCommitted(err) {
			_, _ = fmt.Fprintln(out, receipt)
		}
		if err != nil {
			phase := unrecorded
			if checkpointCommitted(err) {
				phase = undoUnsecuredText
			}
			return fail(err, phase)
		}
		return true, invID
	}
	undid := "undid " + undoPathText(f.path)
	if e.completedInverse != "" {
		return finish(j.store.reconcileInverseIntent(ctx, f.id, e.completedInverse), undid+" (reconciled applied receipt)", e.completedInverse)
	}
	cur, err := j.liveState(f.path)
	if err != nil {
		_, _ = fmt.Fprintf(out, checkpointUndoRefusal, undoPathText(f.path))
		return false, ""
	}
	target := undoTargetFrom(cur, f)
	if cur.equal(target) {
		notice := "undo target reached; no applied receipt"
		if f.inverseMutationID.Valid {
			notice = "undo target reached; interrupted attempt has no applied receipt"
		}
		err := j.store.recoverRestored(ctx, f.id)
		if checkpointCommitted(err) {
			e.unconfirmed = true
		}
		return finish(err, notice+"\n"+undid, "")
	}
	if !matchesAfter(cur, f) {
		_, _ = fmt.Fprintf(out, checkpointUndoRefusal, undoPathText(f.path))
		return false, ""
	}
	if j.signer == nil || j.verifier == nil {
		return fail(signing.ErrUninitializedKey, notRestored)
	}
	body := e.forward.Body
	body.MutationID, body.UndoOf = rand.Text(), body.MutationID
	body.BeforeHash, body.AfterHash = body.AfterHash, body.BeforeHash
	body.AfterMode = nil
	body.Timestamp, body.AgentID = time.Now().UTC().Format(time.RFC3339Nano), j.signer.KeyID()
	intent, err := agenttools.SignMutationReceipt(ctx, j.signer, body)
	if err != nil {
		return fail(err, notRestored)
	}
	if err := agenttools.VerifyMutationReceipt(ctx, j.verifier, intent); err != nil {
		return fail(err, notRestored)
	}
	raw, err := signing.MarshalCanonical(intent)
	if err != nil {
		return fail(err, notRestored)
	}
	undoApproval, err := signApprovalWith(j.signer, j.verifier, intent, agenttools.ApprovalModeUndo)
	if err != nil {
		return fail(err, notRestored)
	}
	approvalRaw, err := signing.MarshalCanonical(undoApproval)
	if err != nil {
		return fail(err, notRestored)
	}
	if err := j.store.prepareInverseIntentWithApproval(ctx, f.id, raw, approvalRaw); err != nil {
		return fail(err, notRestored)
	}
	// Signing/persistence may take time; recheck immediately before the operation.
	liveBefore, err := j.liveState(f.path)
	if err != nil {
		return fail(err, notRestored)
	}
	if !liveBefore.equal(cur) || !matchesAfter(liveBefore, f) {
		return fail(errors.New("golem: file changed during inverse preparation"), notRestored)
	}
	expected := agenttools.FilePrecondition{Exists: true, Hash: f.afterHash}
	if f.trackedMode {
		expected.CheckMode, expected.Mode = true, f.afterMode
	}
	// Preparation and validation succeeded: advance the session's workspace
	// mutation generation BEFORE the first mutating restore/removal syscall
	// (ADR 0006 §1b). Any subsequent write/remove or commit failure leaves it
	// advanced.
	j.currentGeneration().Advance()
	if f.existed {
		err = j.ws.WriteFileAtomicIfMatch(f.path, f.priorContent, expected)
	} else {
		err = j.ws.RemoveFileIfMatch(f.path, expected)
	}
	if err != nil {
		return fail(err, notRestored)
	}
	if j.crashAfterRestore != nil {
		j.crashAfterRestore(f.path)
	}
	live, err := j.liveState(f.path)
	if err != nil {
		return fail(err, unconfirmed)
	}
	if !live.equal(target) {
		return fail(errors.New("golem: inverse after-state mismatch"), unconfirmed)
	}
	body.Kind, body.Timestamp = "applied", time.Now().UTC().Format(time.RFC3339Nano)
	applied, err := agenttools.SignMutationReceipt(ctx, j.signer, body)
	if err != nil {
		return fail(err, unrecorded)
	}
	if err := agenttools.VerifyMutationReceipt(ctx, j.verifier, applied); err != nil {
		return fail(err, unrecorded)
	}
	raw, err = signing.MarshalCanonical(applied)
	if err != nil {
		return fail(err, unrecorded)
	}
	commitErr := j.store.commitInverseIntent(ctx, f.id, raw)
	if checkpointCommitted(commitErr) {
		j.notifyCommitted(body.MutationID, body.Path, agenttools.ApprovalModeUndo, body.UndoOf, time.Now().UTC())
	}
	return finish(commitErr, undid, body.MutationID)
}

// formatCheckpointBytes renders a prior-content byte count for /checkpoints.
func formatCheckpointBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// listCheckpoints prints this workspace's checkpoints newest first: index 1
// is what /undo 1 reverts when no interrupted undo is pending. Goal labels
// were stored control-safe, so one row can never render as several.
func (j *checkpointJournal) listCheckpoints(ctx context.Context, out io.Writer) {
	infos, err := j.store.list(ctx)
	if err != nil {
		_, _ = fmt.Fprintln(out, "checkpoints failed: "+describeFailure(err).line("the checkpoints could not be listed"))
		return
	}
	groups := make([]checkpointGroup, len(infos))
	ranks := make([]int, len(infos))
	for i, info := range infos {
		files, err := j.store.loadFileMetadata(ctx, info.id, false)
		if errors.Is(err, errCheckpointMetadata) {
			ranks[i] = 3
		} else if err != nil {
			_, _ = fmt.Fprintln(out, "checkpoints failed: "+describeFailure(err).line("the checkpoints could not be listed"))
			return
		}
		groups[i] = checkpointGroup{id: info.id, files: files}
	}
	evidence, err := j.checkpointEvidenceFor(ctx, groups)
	if err != nil {
		_, _ = fmt.Fprintln(out, "receipt history unverifiable; evidence labels unavailable")
		return
	}
	if len(infos) == 0 {
		_, _ = fmt.Fprintln(out, "no checkpoints")
		return
	}
	labels := [...]string{"[receipts verified]", "[unconfirmed]", "[unsigned]", "[invalid receipts]"}
	for i, in := range infos {
		for _, f := range groups[i].files {
			e := evidence[f.id]
			rank := 0
			switch {
			case e.invalid:
				rank = 3
			case e.unsigned:
				rank = 2
			case e.unconfirmed:
				rank = 1
			}
			ranks[i] = max(ranks[i], rank)
		}
		marker := ""
		switch in.state {
		case checkpointUndoing:
			marker = "[interrupted undo] "
		case checkpointOpen:
			marker = "[in progress] "
		case checkpointCompleted:
		}
		fileWord := "files"
		if in.files == 1 {
			fileWord = "file"
		}
		_, _ = fmt.Fprintf(out, "%3d  %s  %d %s  %s  %s%s %s\n",
			i+1, in.createdAt.Local().Format("2006-01-02 15:04:05"),
			in.files, fileWord, formatCheckpointBytes(in.bytes), marker, in.goal, labels[ranks[i]])
	}
}

// verifyCheckpointSnapshotSchema validates the required checkpoint tables and
// columns before read-only listing or /rewind browsing.
func verifyCheckpointSnapshotSchema(ctx context.Context, store *checkpointStore) error {
	queries := []string{
		`SELECT id,created_at,goal,state FROM checkpoints LIMIT 0`,
		`SELECT id,checkpoint_id,path,prior_content,prior_hash,existed,after_hash,summary,at,applied,restored,after_mode,forward_mutation_id,inverse_mutation_id FROM checkpoint_files LIMIT 0`,
		`SELECT sequence,mutation_id,intent_json,applied_json FROM mutation_receipts LIMIT 0`,
	}
	version, err := store.schemaVersion(ctx)
	if err != nil {
		return err
	}
	if version >= 4 {
		queries = append(queries, `SELECT mutation_id,approval_json FROM mutation_approvals LIMIT 0`)
	}
	for _, query := range queries {
		rows, err := store.db.QueryContext(ctx, query)
		if err != nil {
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}
	return nil
}

// loadReadOnlyCheckpointVerifier derives a public signing.Verifier from the
// existing workspace signing key (reusing loadAuditWorkspaceVerifier) when the
// store carries any receipt evidence or signed references. It never creates a
// key file.
func loadReadOnlyCheckpointVerifier(ctx context.Context, getenv func(string) string, root string, store *checkpointStore, groups []checkpointGroup) (signing.Verifier, error) {
	needsVerifier := false
	for _, g := range groups {
		for _, f := range g.files {
			if f.forwardMutationID.Valid || f.inverseMutationID.Valid {
				needsVerifier = true
				break
			}
		}
		if needsVerifier {
			break
		}
	}
	if !needsVerifier {
		entries, err := store.scanReceipts(ctx, 0, 1)
		if err != nil {
			return nil, err
		}
		needsVerifier = len(entries) > 0
	}
	if !needsVerifier {
		return nil, nil
	}
	canonical, err := agenttools.CanonicalWorkspaceRoot(root)
	if err != nil {
		return nil, err
	}
	base, err := dataDirBase(getenv)
	if err != nil {
		return nil, err
	}
	keyPath := filepath.Join(base, "golem", "signing", "agent-ed25519.pem")
	if err := validatePathOutsideWorkspace(keyPath, canonical); err != nil {
		return nil, err
	}
	return loadAuditWorkspaceVerifier(keyPath)
}

// listCheckpointsReadOnly lists this workspace's checkpoints without acquiring
// an exclusive writer lease or creating any files, authenticating receipt
// evidence with loadAuditWorkspaceVerifier when needed.
func listCheckpointsReadOnly(ctx context.Context, out io.Writer, getenv func(string) string, root string) {
	var buf strings.Builder
	status, err := withCheckpointSnapshot(ctx, getenv, root, func(snap *checkpointStore) error {
		if err := verifyCheckpointSnapshotSchema(ctx, snap); err != nil {
			return err
		}
		infos, err := snap.list(ctx)
		if err != nil {
			return err
		}
		groups := make([]checkpointGroup, len(infos))
		for i, info := range infos {
			files, ferr := snap.loadFileMetadata(ctx, info.id, false)
			if ferr != nil && !errors.Is(ferr, errCheckpointMetadata) {
				return ferr
			}
			groups[i] = checkpointGroup{id: info.id, files: files}
		}
		verifier, verr := loadReadOnlyCheckpointVerifier(ctx, getenv, root, snap, groups)
		if verr != nil {
			_, _ = fmt.Fprintln(&buf, "receipt history unverifiable; evidence labels unavailable")
			return nil
		}
		ro := &checkpointJournal{store: snap, verifier: verifier}
		ro.listCheckpoints(ctx, &buf)
		return nil
	})
	switch status {
	case checkpointSnapshotMissing:
		_, _ = fmt.Fprintln(out, "no checkpoints")
	case checkpointSnapshotOK:
		if err != nil {
			_, _ = fmt.Fprintln(out, "checkpoints unavailable")
			return
		}
		_, _ = io.WriteString(out, buf.String())
	default:
		_, _ = fmt.Fprintln(out, "checkpoints unavailable")
	}
}

// rewindCandidate is one completed checkpoint presented by /rewind.
type rewindCandidate struct {
	id        int64
	createdAt time.Time
	goal      string
	files     []string
	fileRows  int
	bytes     int64
	label     string
}

type rewindBrowseResult struct {
	completed    []rewindCandidate
	undoingIDs   []int64
	openCount    int
	unverifiable bool
}

func browseRewindFromStore(ctx context.Context, store *checkpointStore, verifier signing.Verifier) (rewindBrowseResult, error) {
	infos, err := store.list(ctx)
	if err != nil {
		return rewindBrowseResult{}, err
	}
	groups := make([]checkpointGroup, len(infos))
	ranks := make([]int, len(infos))
	for i, info := range infos {
		files, ferr := store.loadFileMetadata(ctx, info.id, false)
		if errors.Is(ferr, errCheckpointMetadata) {
			ranks[i] = 3
		} else if ferr != nil {
			return rewindBrowseResult{}, ferr
		}
		groups[i] = checkpointGroup{id: info.id, files: files}
	}
	var out rewindBrowseResult
	for _, info := range infos {
		switch info.state {
		case checkpointUndoing:
			out.undoingIDs = append(out.undoingIDs, info.id)
		case checkpointOpen:
			out.openCount++
		}
	}
	if out.openCount > 0 || len(out.undoingIDs) > 0 || len(infos) == 0 {
		return out, nil
	}
	ro := &checkpointJournal{store: store, verifier: verifier}
	evidence, err := ro.checkpointEvidenceFor(ctx, groups)
	if err != nil {
		out.unverifiable = true
		return out, nil
	}
	labels := [...]string{"[receipts verified]", "[unconfirmed]", "[unsigned]", "[invalid receipts]"}
	for i, in := range infos {
		if in.state != checkpointCompleted {
			continue
		}
		seen := make(map[string]struct{}, len(groups[i].files))
		var paths []string
		for _, f := range groups[i].files {
			if e := evidence[f.id]; e != nil {
				rank := 0
				switch {
				case e.invalid:
					rank = 3
				case e.unsigned:
					rank = 2
				case e.unconfirmed:
					rank = 1
				}
				ranks[i] = max(ranks[i], rank)
			}
			if _, ok := seen[f.path]; !ok {
				seen[f.path] = struct{}{}
				paths = append(paths, f.path)
			}
		}
		out.completed = append(out.completed, rewindCandidate{
			id:        in.id,
			createdAt: in.createdAt,
			goal:      in.goal,
			files:     paths,
			fileRows:  in.files,
			bytes:     in.bytes,
			label:     labels[ranks[i]],
		})
	}
	return out, nil
}

func browseRewindReadOnly(ctx context.Context, getenv func(string) string, root string) (rewindBrowseResult, checkpointSnapshotStatus, error) {
	var res rewindBrowseResult
	status, err := withCheckpointSnapshot(ctx, getenv, root, func(snap *checkpointStore) error {
		if err := verifyCheckpointSnapshotSchema(ctx, snap); err != nil {
			return err
		}
		infos, err := snap.list(ctx)
		if err != nil {
			return err
		}
		groups := make([]checkpointGroup, len(infos))
		for i, info := range infos {
			files, ferr := snap.loadFileMetadata(ctx, info.id, false)
			if ferr != nil && !errors.Is(ferr, errCheckpointMetadata) {
				return ferr
			}
			groups[i] = checkpointGroup{id: info.id, files: files}
		}
		verifier, verr := loadReadOnlyCheckpointVerifier(ctx, getenv, root, snap, groups)
		if verr != nil {
			for _, info := range infos {
				switch info.state {
				case checkpointUndoing:
					res.undoingIDs = append(res.undoingIDs, info.id)
				case checkpointOpen:
					res.openCount++
				}
			}
			res.unverifiable = true
			return nil
		}
		res, err = browseRewindFromStore(ctx, snap, verifier)
		return err
	})
	if status != checkpointSnapshotOK || err != nil {
		return rewindBrowseResult{}, status, err
	}
	return res, status, nil
}

// formatRewindPaths renders a control-safe, credential-screened summary of
// touched files for one /rewind listing row.
func formatRewindPaths(paths []string) string {
	const maxShown = 5
	shown := paths
	extra := 0
	if len(paths) > maxShown {
		shown = paths[:maxShown]
		extra = len(paths) - maxShown
	}
	parts := make([]string, len(shown))
	for i, p := range shown {
		parts[i] = undoPathText(p)
	}
	s := strings.Join(parts, ", ")
	if extra > 0 {
		s += fmt.Sprintf(" (+%d more)", extra)
	}
	return s
}

// rewindGroups checks the exact newest-first selection under the writer lease.
// Only a separate resume confirmation authorizes restoring interrupted groups.
func (j *checkpointJournal) rewindGroups(ctx context.Context, out io.Writer, wantIDs []int64, resume bool) bool {
	if len(wantIDs) == 0 {
		return false
	}
	groups, err := j.store.undoingGroups(ctx)
	if err == nil && !resume {
		if len(groups) > 0 {
			_, _ = fmt.Fprintln(out, "rewind aborted: interrupted undo detected; run /rewind again to confirm resume")
			return false
		}
		groups, err = j.store.newestCompleted(ctx, len(wantIDs))
	}
	if err != nil {
		_, _ = fmt.Fprintln(out, "rewind failed: "+describeFailure(err).line("the checkpoints could not be read"))
		return false
	}
	if len(groups) != len(wantIDs) {
		_, _ = fmt.Fprintln(out, "rewind aborted: checkpoints changed since listing; run /rewind again")
		return false
	}
	for i, id := range wantIDs {
		if groups[i].id != id {
			_, _ = fmt.Fprintln(out, "rewind aborted: checkpoints changed since listing; run /rewind again")
			return false
		}
	}
	ok := j.restoreGroups(ctx, out, groups)
	if ok && resume {
		_, _ = fmt.Fprintln(out, "resumed interrupted undo; run /rewind again to select a checkpoint")
	}
	return ok
}
