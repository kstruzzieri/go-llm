package main

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/agent/interceptor"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/agentflow"
	"github.com/kstruzzieri/go-llm/analysis"
	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/conversation"
	golemruntime "github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/memory"
	"github.com/kstruzzieri/go-llm/ollama"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/provider/openaicompat"
	"github.com/kstruzzieri/go-llm/rag"
)

// The fixed sentences of the admission family and the lifecycle facts.
const (
	consentNotShownText = "the question could not be shown, so no answer was accepted"
	// destinationNotAdmittedText is a denial writer's fallback.
	destinationNotAdmittedText = "a model server destination was not admitted"
	typeaheadDiscardText       = "typed-ahead input could not be discarded and may reach the shell"
	lineSourceCloseText        = "the terminal may not have been restored"
	historyCloseText           = "the goal history could not be saved"
	modelRestoreText           = "the recipe's model could not be restored"
	parallelLockReleaseText    = "cleanup of the parallel workspace lock failed"
	promotionRollbackText      = "golem could not roll back the promoted source, so the workspace may be partly changed"
	checkpointCloseText        = "the checkpoint store did not close cleanly"
)

// failureView is what a human line may say about a failure (#917): golem's
// words, typed facts golem matched and at most a safe cause, never text a
// server, model, subprocess or database chose. Each writer adds its own
// sentence and calls line.
type failureView struct {
	protected string   // runFailureMessage's fixed text for a protected run; nothing else prints
	main      string   // the first matched fact, "" when none matched
	lifecycle []string // the discard, terminal and model-restore sentences, each once
	vouched   bool     // main came from the admission family or golem's own types
}

// describeFailure reads err in this order: a protected run (the fixed text
// alone, whatever rides beside it), the admission family, golem's own facts,
// cancellation, chain exhaustion, a refused redirect, sentinels and config
// diagnostics, remote outcomes, then errno words. Only the first match is the
// main fact, and it is never found inside a lifecycle failure: a restore,
// close or discard failure's cause is not the failure being reported.
// Lifecycle facts follow the main fact wherever they sit in the tree. err
// itself is never changed.
func describeFailure(err error) failureView {
	if err == nil {
		return failureView{}
	}
	if canaryAborted(err) || interceptor.SensitiveBlocked(err) {
		return failureView{protected: runFailureMessage("", err)}
	}
	v := failureView{lifecycle: lifecycleFacts(err)}
	rest, _ := withoutLifecycle(err)
	if rest == nil {
		return v // lifecycle failures alone: no main fact
	}
	facts := admissionFacts(rest)
	if len(facts) == 0 {
		facts = firstHumanFacts(rest)
	}
	if len(facts) > 0 {
		v.main, v.vouched = strings.Join(facts, "; "), true
		return v
	}
	v.main = causeFact(rest)
	return v
}

// line is the view's facts joined with "; ": the main fact, or fallback when
// none matched, then the lifecycle facts. A protected view is its fixed text
// alone. fallback names what failed at the writer's site.
func (v failureView) line(fallback string) string {
	if v.protected != "" {
		return v.protected
	}
	main := v.main
	if main == "" {
		main = fallback
	}
	return strings.Join(append([]string{main}, v.lifecycle...), "; ")
}

// phaseFailureText is a failure's phase sentence, then whatever the failure
// view names: when the phase is what the user must know (what /undo left on
// disk, whether /resume loaded the session), a recognized cause is added
// after it, never in its place. A protected run's fixed text prints alone,
// as line() prints it.
func phaseFailureText(err error, phase string) string {
	v := describeFailure(err)
	if v.protected != "" || v.main == "" {
		return v.line(phase)
	}
	return phase + ": " + v.line("")
}

// recognized reports a view whose main text golem vouches for: a protected
// run, an admission fact or golem's own facts. A cause or a lifecycle fact
// alone is not enough: it can ride beside an untyped error whose repair lives
// only in its text.
func (v failureView) recognized() bool { return v.protected != "" || v.vouched }

// humanFacter is a golem error type that carries its own human words: facts
// built from literals, typed fields and counts, never from a child's Error().
// Only error types declared in cmd/golem implement it.
type humanFacter interface{ humanFacts() []string }

// walkErrors visits err and everything below it in tree order: a node, then
// each child of its Unwrap() error or Unwrap() []error, in order, as
// checkpointQuotaOnly walks. visit sees each node itself, never a match found
// somewhere below it; it returns true to stop the walk.
func walkErrors(err error, visit func(error) bool) bool {
	if err == nil {
		return false
	}
	if visit(err) {
		return true
	}
	switch u := err.(type) {
	case interface{ Unwrap() []error }:
		for _, child := range u.Unwrap() {
			if walkErrors(child, visit) {
				return true
			}
		}
	case interface{ Unwrap() error }:
		return walkErrors(u.Unwrap(), visit)
	}
	return false
}

// collectDenials is every destination denial in err's tree, in tree order,
// once per target and purpose. errors.As alone would find only the first.
// The key is the whole target and purpose, never the capped sentence: two
// targets that differ only past the cap are two denials.
func collectDenials(err error) []*provider.DestinationDeniedError {
	type denialKey struct{ target, purpose string }
	var denials []*provider.DestinationDeniedError
	seen := map[denialKey]bool{}
	walkErrors(err, func(e error) bool {
		if d, ok := e.(*provider.DestinationDeniedError); ok && d != nil {
			key := denialKey{"destination " + d.Destination.String(), d.Purpose}
			if d.Destination.IsZero() {
				key.target = "provider " + d.Provider
			}
			if !seen[key] {
				seen[key] = true
				denials = append(denials, d)
			}
		}
		return false
	})
	return denials
}

// firstHumanFacts is the first nonempty humanFacts() in err's tree. A golem
// type with no facts (a bare usage wrapper) does not stop the search: its
// children and its join siblings are searched too. A type with facts speaks
// for everything below it.
func firstHumanFacts(err error) []string {
	var facts []string
	walkErrors(err, func(e error) bool {
		if f, ok := e.(humanFacter); ok {
			facts = f.humanFacts()
		}
		return len(facts) > 0
	})
	return facts
}

// golemText is an error whose text is golem's own sentence: Error() is text
// and the human fact is the same words without a leading "golem: ", which the
// line writer supplies. It wraps nothing.
func golemText(text string) error {
	return newIndexRefusal([]string{strings.TrimPrefix(text, "golem: ")}, "%s", text)
}

// withLead wraps err with only a command prefix (lead, such as "golem models: "):
// Error() is lead + err.Error() and it unwraps to err. Its facts are a copy of
// the first facts found in err's tree with lead prepended to the first one,
// every later fact (a repair) kept; none when err has none, so the view falls
// through to whatever else describes err.
func withLead(lead string, err error) error {
	var facts []string
	if inner := firstHumanFacts(err); len(inner) > 0 {
		facts = slices.Clone(inner)
		facts[0] = strings.TrimPrefix(lead, "golem: ") + facts[0]
	}
	return newIndexRefusal(facts, "%s%w", lead, err)
}

// denialFact names a denial's target and purpose, each cleaned once:
// "provider <name>" when the denial has no destination to name, "unknown
// purpose" when it has no purpose, as the denial's own text does.
func denialFact(d *provider.DestinationDeniedError) string {
	target := cappedField(d.Destination.String())
	if d.Destination.IsZero() {
		target = "provider " + cappedField(d.Provider)
	}
	purpose := "unknown purpose"
	if d.Purpose != "" {
		purpose = cappedField(d.Purpose)
	}
	return "destination " + target + " not admitted for " + purpose
}

// admissionFacts is the admission family, composed: every denial in err's
// tree, each -allow-destination repair golem's admissionDeniedError carries,
// and the consent sentence when a consent surface could not be shown. It is
// nil when err holds neither a denial nor errConsentNotShown.
func admissionFacts(err error) []string {
	consent := errors.Is(err, errConsentNotShown)
	denials := collectDenials(err)
	if !consent && len(denials) == 0 {
		return nil
	}
	facts := make([]string, 0, len(denials)+2)
	for _, d := range denials {
		facts = append(facts, denialFact(d))
	}
	walkErrors(err, func(e error) bool {
		if a, ok := e.(*admissionDeniedError); ok && a != nil {
			if repair := a.repair(); !slices.Contains(facts, repair) {
				facts = append(facts, repair)
			}
		}
		return false
	})
	if consent {
		facts = append(facts, consentNotShownText)
	}
	return facts
}

// lifecycleFacts are the sentences of the failures joined beside a main one,
// wherever they sit: a typed-ahead discard (run's last step), a terminal left
// in raw mode (a failed restore, or a line-source close golem has no other
// words for), the goal history's close (editorSource.Close), a recipe model
// restore (runOnceWithRecipeHint), a parallel workspace lock release
// (runCohort), a promotion rollback (parallelRollbackError) and a checkpoint
// store's close (run's deferred closes). A bare errModelRestoreFailed counts
// as a restore failure too. isLifecycle lists the same types.
func lifecycleFacts(err error) []string {
	var facts []string
	if discard := (*typeaheadDiscardError)(nil); errors.As(err, &discard) {
		facts = append(facts, typeaheadDiscardText)
	}
	restore, closeErr := (*terminalRestoreError)(nil), (*lineSourceCloseError)(nil)
	if errors.As(err, &restore) || (errors.As(err, &closeErr) && !historyOnly(closeErr.cause)) {
		facts = append(facts, lineSourceCloseText)
	}
	if history := (*historyCloseError)(nil); errors.As(err, &history) {
		facts = append(facts, historyCloseText)
	}
	if errors.Is(err, errModelRestoreFailed) {
		facts = append(facts, modelRestoreText)
	}
	if release := (*parallelLockReleaseError)(nil); errors.As(err, &release) {
		facts = append(facts, parallelLockReleaseText)
	}
	if rollback := (*promotionRollbackError)(nil); errors.As(err, &rollback) {
		facts = append(facts, promotionRollbackText)
	}
	if closeErr := (*checkpointCloseError)(nil); errors.As(err, &closeErr) {
		facts = append(facts, checkpointCloseText)
	}
	return facts
}

// causeFact is the one safe cause golem can name for err, or "" when it has
// none: cancellation, chain exhaustion, a refused redirect, sentinels and
// config diagnostics, remote outcomes, provider protocol sentinels, then errno
// words, the first that matches. Cancellation comes first: net/http wraps a
// cancelled request in *url.Error, which classifyLookup would call "no
// response". Sentinels and config diagnostics come before remote
// classification, so a refusal carried inside *url.Error keeps its sentence.
// Provider protocol sentinels come after remote classification so a timeout or
// transport reset while reading a 2xx response body still reports "timed out"
// or "no response" rather than a decode failure.
func causeFact(err error) string {
	if errors.Is(err, context.Canceled) {
		return "interrupted"
	}
	// A chain exhaustion unwraps only to ErrNoViableCandidate: its one cause
	// speaks for it, several causes read the generic sentence.
	if ce := (*provider.ChainExhaustedError)(nil); errors.As(err, &ce) {
		if causes := ce.Causes(); len(causes) == 1 {
			if fact := causeFact(causes[0]); fact != "" {
				return fact
			}
		}
		text, _ := sentinelText(provider.ErrNoViableCandidate)
		return text
	}
	if errors.Is(err, provider.ErrRedirectRefused) {
		return redirectRefusedText
	}
	if text, ok := sentinelText(err); ok {
		return text
	}
	if d, ok := config.DiagnosticOf(err); ok {
		return "models.json: " + strings.Join(configDiagnosticFacts(d, err), "; ")
	}
	if kind, status := classifyLookup(err); kind != lookupOther {
		// No operation or endpoint is known here, so only the words after ": " remain.
		return strings.TrimPrefix(lookupDetailText(lookupDetail{kind: kind, status: status}), ": ")
	}
	if text, ok := protocolSentinelText(err); ok {
		return text
	}
	return errnoCause(err)
}

// sentinelSentences maps the sentinels golem matches by identity, never by
// text, to its fixed sentences, in match order. A content refusal reads the
// protected text runFailureMessage gives it, wherever it is matched.
var sentinelSentences = []struct {
	err  error
	text string
}{
	{agent.ErrContextExhausted, "the conversation no longer fits the model's context; use /compact or /new"},
	{golemruntime.ErrInvalidRequest, "golem refused the request as malformed or too large"},
	{golemruntime.ErrRunConflict, "another run is already active for this session"},
	{golemruntime.ErrClosed, "golem's runtime has already shut down"},
	{golemruntime.ErrSessionPersistence, "the session could not be saved"},
	{agent.ErrAdvisoryBlocked, "an interceptor blocked the staged advisory"},
	// The router returns these two when no candidate is left, the rest
	// paused or refused for budget as well (provider/router.go,
	// router_chain.go): each sentence names one candidate's state and says
	// no other could take the request, true in every mix of the two.
	{provider.ErrBudgetExceeded, "a candidate model's context window is missing or too small for the request, and no other model could take it; check context_window in models.json"},
	{provider.ErrBudgetAdaptationRequired, "the request is larger than any available model can take"},
	{provider.ErrAllBreakersOpen, "a candidate model is paused after repeated failures, and no other model could take the request; try again shortly"},
	{provider.ErrNoViableCandidate, "no configured model could take the request"},
	{provider.ErrRouterClosed, "the model router has already shut down"},
	{provider.ErrProviderMismatch, "a model's provider does not match its qualified name"},
	{provider.ErrContentDenied, secretsBlockedMessage},
	{provider.ErrDestinationInvalid, "a provider's name or base_url is not a valid destination"},
	{provider.ErrSelfReviewRefused, "self-review refused: the selected reviewer authored changes in this session"},
	{agenttools.ErrSandboxPolicy, "the sandbox policy is unavailable"},
	{errInterruptedUndoPending, "an interrupted undo exists; run /undo to resume it before new work"},
	{errCheckpointLeaseHeld, "another golem process holds this workspace's checkpoint store"},
	{memory.ErrNotFound, "no memory matches that id"},
	{memory.ErrAmbiguous, "the id prefix matches more than one memory"},
	{memory.ErrBadScope, "the memory scope is not valid"},
	{memory.ErrRecordIntegrity, "record integrity verification failed"},
	{memory.ErrRecordNotFound, "no record matches that id"},
	{memory.ErrBadPromotion, "the promotion target must be semantic or episodic"},
	{conversation.ErrNotFound, "no saved session matches"},
	{rag.ErrDocumentChanged, "the managed source changed; retry"},
	{analysis.ErrSupportVerifyMalformed, "the verifier's reply was malformed"},
	{analysis.ErrReviewMalformed, "the reviewer's reply was malformed"},
	// The line editor's framing defects end a goal read and an answer read
	// alike, so every ReadAnswer caller reads them too (#917 I3-A4).
	{errSegmentFlagMissing, lineFramingText},
	{errTerminatorSwallowed, lineFramingText},
}

// lineFramingText is the line editor's framing defects' sentence.
const lineFramingText = "the line editor lost track of where a line ended, so golem stopped reading"

// protocolSentinelSentences maps go-llm's own provider protocol and
// response-decode sentinels to fixed, safe human causes, matched strictly by
// identity via errors.Is, never by text (#925).
var protocolSentinelSentences = []struct {
	err  error
	text string
}{
	{openaicompat.ErrNoChoices, "the server's reply carried no choices"},
	{openaicompat.ErrStreamMissingUsage, "the server's reply stream ended before its usage report"},
	{openaicompat.ErrStreamIncomplete, "the server's reply stream ended early"},
	{openaicompat.ErrStreamLimitExceeded, "the server's reply stream exceeded the stream limit"},
	{provider.ErrCollectLimitExceeded, "the server's reply exceeded the response size limit"},
	{openaicompat.ErrInvalidEmbedResponse, "the server returned an invalid embedding response"},
	{ollama.ErrNoEmbeddings, "the server's reply carried no embeddings"},
	{ollama.ErrStreamChunkDecode, "the server sent a malformed stream chunk"},
	{openaicompat.ErrDecodeResponse, "the server sent a malformed response"},
	{ollama.ErrDecodeResponse, "the server sent a malformed response"},
}

// protocolSentinelText returns golem's fixed sentence for a provider protocol
// sentinel in err, matched with errors.Is.
func protocolSentinelText(err error) (string, bool) {
	for _, s := range protocolSentinelSentences {
		if errors.Is(err, s.err) {
			return s.text, true
		}
	}
	return "", false
}

// sentinelText is golem's fixed sentence for a sentinel or typed refusal in
// err, matched with errors.Is and errors.As, never by text. An interceptor
// block names the interceptor and rule of its deciding finding, never its
// Detail; an unset approved variable names its validated name.
func sentinelText(err error) (string, bool) {
	for _, s := range sentinelSentences {
		if errors.Is(err, s.err) {
			return s.text, true
		}
	}
	if blocked := (*agent.BlockedError)(nil); errors.As(err, &blocked) && blocked != nil {
		return blockedText(blocked), true
	}
	if unset := (*agentflow.EnvNotSetError)(nil); errors.As(err, &unset) && unset != nil {
		return "approved environment variable " + cappedQuotedField(unset.Name) + " is not set", true
	}
	return "", false
}

// blockedText names a block's hook and the interceptor and rule of its first
// finding at the highest verdict, the one its Error() names, each cleaned. A
// finding with no rule names its interceptor alone.
func blockedText(b *agent.BlockedError) string {
	var top *agent.Finding
	for i := range b.Findings {
		if top == nil || b.Findings[i].Verdict > top.Verdict {
			top = &b.Findings[i]
		}
	}
	if top == nil || top.Interceptor == "" {
		return b.Hook.String() + " blocked by an interceptor"
	}
	text := b.Hook.String() + " blocked by interceptor " + displayField(top.Interceptor)
	if top.Rule != "" {
		text += " (" + displayField(top.Rule) + ")"
	}
	return text
}

// admissionDeniedError is a noninteractive destination refusal: the denial
// and the -allow-destination value that would cover it. Its Error() is the
// "%w; pass -allow-destination %q to permit it" text it replaced, and it
// unwraps to the denial alone.
type admissionDeniedError struct {
	denied *provider.DestinationDeniedError
	allow  string
}

func (e *admissionDeniedError) Error() string {
	return fmt.Sprintf("%s; pass -allow-destination %q to permit it", e.denied.Error(), e.allow)
}

func (e *admissionDeniedError) Unwrap() error { return e.denied }

// repair is the flag that would admit the denied destination. A value past
// the field cap is not printed cut, which would read as a runnable flag: the
// instruction names the value's form instead.
func (e *admissionDeniedError) repair() string {
	if !quotedFieldFits(e.allow) {
		return "pass -allow-destination with this provider's name and canonical base URL (\"<provider>/<base URL>\") to permit it"
	}
	return "pass -allow-destination " + quotedField(e.allow) + " to permit it"
}

// humanFacts is the denial and its repair.
func (e *admissionDeniedError) humanFacts() []string {
	return []string{denialFact(e.denied), e.repair()}
}

// typeaheadDiscardError is run's failed discard of input typed ahead for a
// question that was not shown. Its Error() is the text it replaced; its
// sentence is a lifecycle fact.
type typeaheadDiscardError struct{ cause error }

func (e *typeaheadDiscardError) Error() string {
	return typeaheadDiscardText + ": " + e.cause.Error()
}

func (e *typeaheadDiscardError) Unwrap() error { return e.cause }

// lineSourceCloseError is a line source that failed to close, joined beside
// the interactive mode's own error. Its Error() is the close error's text, as
// before; its sentence is a lifecycle fact.
type lineSourceCloseError struct{ cause error }

func (e *lineSourceCloseError) Error() string { return e.cause.Error() }

func (e *lineSourceCloseError) Unwrap() error { return e.cause }

// historyCloseError is the goal history file that failed to close, joined
// into the line editor's close error. Its Error() is the close error's text,
// as before; its sentence is a lifecycle fact of its own, never the
// terminal's (#917 I3-A1).
type historyCloseError struct{ cause error }

func (e *historyCloseError) Error() string { return e.cause.Error() }

func (e *historyCloseError) Unwrap() error { return e.cause }

// terminalRestoreError is a raw-mode terminal golem could not restore, joined
// onto the read it ended or into the line editor's close error. Its Error()
// is the restore error's text, as before; its sentence is lineSourceCloseText
// (#917 I3-A6).
type terminalRestoreError struct{ cause error }

func (e *terminalRestoreError) Error() string { return e.cause.Error() }

func (e *terminalRestoreError) Unwrap() error { return e.cause }

// historyOnly reports a close error whose every part, through errors.Join's
// Unwrap() []error, is the goal history's: only then is the terminal not
// blamed for it.
func historyOnly(err error) bool {
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		for _, part := range j.Unwrap() {
			if !historyOnly(part) {
				return false
			}
		}
		return true
	}
	_, ok := err.(*historyCloseError)
	return ok
}

// modelRestoreError is a recipe's model that could not be restored after its
// goal, joined beside the turn's own error. Its Error() is the two lines
// errors.Join gave errModelRestoreFailed and the cause before it was typed,
// and it unwraps to both; its sentence is a lifecycle fact.
type modelRestoreError struct{ cause error }

func (e *modelRestoreError) Error() string {
	return errModelRestoreFailed.Error() + "\n" + e.cause.Error()
}

func (e *modelRestoreError) Unwrap() []error { return []error{errModelRestoreFailed, e.cause} }

// commandConsentError is a slash command's question that could not be shown,
// which ends the REPL: main's line names the command. Its Error() and chain
// are the consent error's own.
type commandConsentError struct {
	command string // golem's literal, e.g. "/compact"
	err     error
}

func (e *commandConsentError) Error() string { return e.err.Error() }

func (e *commandConsentError) Unwrap() error { return e.err }

// checkpointCloseError is a checkpoint store that failed to close, joined
// beside run's own error by its deferred close. Its Error() is the close
// error's text, as before; its sentence is a lifecycle fact.
type checkpointCloseError struct{ cause error }

func (e *checkpointCloseError) Error() string { return e.cause.Error() }

func (e *checkpointCloseError) Unwrap() error { return e.cause }

// checkpointClosed types a checkpoint store's close error, and is untyped nil
// for a clean close, so errors.Join drops it as it did.
func checkpointClosed(err error) error {
	if err == nil {
		return nil
	}
	return &checkpointCloseError{cause: err}
}

// isLifecycle reports a failure golem joins beside the one it reports.
// lifecycleFacts lists the same types.
func isLifecycle(err error) bool {
	switch err.(type) {
	case *typeaheadDiscardError, *lineSourceCloseError, *historyCloseError, *terminalRestoreError,
		*modelRestoreError, *parallelLockReleaseError, *promotionRollbackError, *checkpointCloseError:
		return true
	}
	return false
}

// withoutLifecycle is err with every lifecycle failure's subtree cut out, for
// the main-fact search, and whether anything was cut. It is nil when nothing
// else is left. A node above a cut keeps its own identity for errors.Is and
// errors.As; only its children change.
func withoutLifecycle(err error) (error, bool) {
	if isLifecycle(err) {
		return nil, true
	}
	var kids []error
	switch u := err.(type) {
	case interface{ Unwrap() []error }:
		kids = u.Unwrap()
	case interface{ Unwrap() error }:
		kids = []error{u.Unwrap()}
	}
	cut := false
	kept := make([]error, 0, len(kids))
	for _, kid := range kids {
		rest, c := withoutLifecycle(kid)
		cut = cut || c
		if rest != nil {
			kept = append(kept, rest)
		}
	}
	if !cut {
		return err, false
	}
	if _, joined := err.(interface{ Unwrap() []error }); joined && len(kept) == 0 {
		return nil, true // a join of lifecycle failures alone
	}
	return &prunedError{node: err, kids: kept}, true
}

// prunedError stands in for node with its lifecycle subtrees cut: errors.Is
// and errors.As match node itself, as they would have, then only the kept
// children. Its human facts are node's.
type prunedError struct {
	node error
	kids []error
}

func (p *prunedError) Error() string { return p.node.Error() }

func (p *prunedError) Unwrap() []error { return p.kids }

func (p *prunedError) Is(target error) bool {
	if target != nil && reflect.TypeOf(target).Comparable() && p.node == target {
		return true
	}
	is, ok := p.node.(interface{ Is(error) bool })
	return ok && is.Is(target)
}

func (p *prunedError) As(target any) bool {
	if as, ok := p.node.(interface{ As(any) bool }); ok && as.As(target) {
		return true
	}
	dst := reflect.ValueOf(target).Elem()
	if !reflect.TypeOf(p.node).AssignableTo(dst.Type()) {
		return false
	}
	dst.Set(reflect.ValueOf(p.node))
	return true
}

func (p *prunedError) humanFacts() []string {
	if f, ok := p.node.(humanFacter); ok {
		return f.humanFacts()
	}
	return nil
}
