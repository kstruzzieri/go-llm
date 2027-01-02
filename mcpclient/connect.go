package mcpclient

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/sync/errgroup"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/internal/promptfence"
)

const truncatedDescriptionSuffix = "...[truncated]"

func normalizeDescription(description string) (string, bool) {
	description = strings.ToValidUTF8(description, "\ufffd")
	description = promptfence.FlattenLine(description)
	description = strings.ReplaceAll(description, "<<<", " ")
	description = strings.ReplaceAll(description, ">>>", " ")
	if len(description) <= maxDescBytes {
		return description, false
	}
	cut := maxDescBytes - len(truncatedDescriptionSuffix)
	for !utf8.RuneStart(description[cut]) {
		cut--
	}
	return description[:cut] + truncatedDescriptionSuffix, true
}

const (
	maxToolsPerServer = 128
	maxListPages      = 100
	// maxSchemaBytes bounds a remote tool's input schema. The schema comes from
	// an untrusted server and is sent to the model in the tool list on EVERY turn
	// (unlike tool results, which the runtime output-caps post-hoc), so an
	// oversized schema is a persistent prompt-bloat / cost vector. A tool whose
	// normalized schema exceeds this rejects its catalog (a clipped schema is
	// invalid), so the cap is generous: any real tool schema is far smaller.
	maxSchemaBytes = 32 * 1024
	// maxDescBytes bounds a remote tool's description (also untrusted, also sent
	// every turn). Free text, so it is truncated rather than skipped.
	maxDescBytes = 8 * 1024
	// connectTimeout bounds the handshake + tools/list for one server so a stdio
	// command that spawns but never speaks MCP (or a hung HTTP endpoint) cannot
	// block startup forever. It scopes only setup: the SDK keeps the session's
	// background loop on its own context, so cancelling here does not close the
	// live session, which is later driven by per-call dispatch contexts.
	connectTimeout = 30 * time.Second
	// maxConcurrentConnects bounds concurrent dials in Connect. Dials fork/exec
	// a subprocess per stdio server (unlike tool calls, which ride established
	// connections at parallelToolCallLimit=8), so the bound also caps the
	// startup process-spawn burst.
	maxConcurrentConnects = 4
)

// lister is the minimal slice of *gomcp.ClientSession for paginated tools/list.
type lister interface {
	ListTools(ctx context.Context, params *gomcp.ListToolsParams) (*gomcp.ListToolsResult, error)
}

// listAllTools accepts only a complete, bounded listing.
func listAllTools(ctx context.Context, l lister, alias string) ([]*gomcp.Tool, []error) {
	var out []*gomcp.Tool
	cursor := ""
	seen := make(map[string]bool)
	reject := func(err error) ([]*gomcp.Tool, []error) {
		return nil, []error{admissionFailure(alias, "incomplete_catalog", err)}
	}
	for page := 0; page < maxListPages; page++ {
		if err := ctx.Err(); err != nil {
			return reject(err)
		}
		res, err := l.ListTools(ctx, &gomcp.ListToolsParams{Cursor: cursor})
		if err != nil {
			return reject(err)
		}
		if res == nil {
			return reject(errors.New("nil tools/list result"))
		}
		if len(out)+len(res.Tools) > maxToolsPerServer {
			return reject(errors.New("tool count exceeds limit"))
		}
		out = append(out, res.Tools...)
		if res.NextCursor == "" {
			return out, nil
		}
		if seen[res.NextCursor] {
			return reject(errors.New("repeated tools/list cursor"))
		}
		seen[res.NextCursor] = true
		cursor = res.NextCursor
	}
	return reject(errors.New("tools/list exceeded page limit"))
}

// managedSession pairs a live SDK client session with any owned native stdio
// process controller so shutdown terminates and reaps the subprocess even when
// in-flight JSON-RPC calls or blocked pipe writes would keep ClientSession.Close
// waiting on idle state.
type managedSession struct {
	*gomcp.ClientSession
	conn   gomcp.Connection
	native *nativeStdioConn
}

func (s *managedSession) Close() error {
	if s == nil {
		return nil
	}
	if s.native == nil {
		if s.ClientSession == nil {
			return nil
		}
		return s.ClientSession.Close()
	}
	// Close the underlying native stdio process and transport first so blocked
	// pipe writes/reads unblock immediately and jsonrpc2 retires any active
	// outgoing calls before ClientSession.Close waits for idle completion.
	procErr := s.native.close()
	var connErr error
	if s.conn != nil {
		connErr = s.conn.Close()
		if connErr == procErr {
			connErr = nil
		}
	}
	var sessErr error
	if s.ClientSession != nil {
		sessErr = s.ClientSession.Close()
		if sessErr == procErr || sessErr == connErr {
			sessErr = nil
		}
	}
	return errors.Join(procErr, connErr, sessErr)
}

// Manager holds live client sessions and the tools adapted from them.
type Manager struct {
	sessions []*gomcp.ClientSession
	closers  []func() error
	tools    []agent.Tool
}

// Tools returns the namespaced adapter tools in server-then-list order (the
// order each server returned its tools). The slice is a copy; callers may
// append freely.
func (m *Manager) Tools() []agent.Tool {
	out := make([]agent.Tool, len(m.tools))
	copy(out, m.tools)
	return out
}

// Close closes every client session (which terminates stdio subprocesses).
// A failure's text is fixed and never includes endpoints; the causes stay
// reachable through errors.Is and errors.As.
func (m *Manager) Close() error {
	var errs []error
	if len(m.closers) == len(m.sessions) {
		for _, closeFn := range m.closers {
			if err := closeFn(); err != nil {
				errs = append(errs, err)
			}
		}
	} else {
		for _, s := range m.sessions {
			if err := s.Close(); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return &closeError{cause: err}
	}
	return nil
}

// closeError hides session close causes from display: an HTTP DELETE failure
// is a *url.Error whose text holds the full endpoint, query included.
type closeError struct{ cause error }

func (e *closeError) Error() string { return "mcpclient: closing MCP sessions failed" }

func (e *closeError) Unwrap() error { return e.cause }

// ConnectOptions selects the workspace trust store and first-contact policy.
// Pins is required; RequirePinned forbids automatic first pin creation.
type ConnectOptions struct {
	Pins          *PinStore
	RequirePinned bool
}

// Connect admits complete catalogs before publishing tools. Per-alias failures
// are *AdmissionError values in warnings; configuration errors are fatal.
// Sessions, tools and notices retain config order despite bounded parallel dials.
func Connect(ctx context.Context, impl Implementation, servers []Server, opts ConnectOptions) (*Manager, []error, error) {
	return connectWithHooks(ctx, impl, servers, opts, nil)
}

// connectHooks carries test-only seams; nil in production. launched fires on
// the caller's goroutine immediately before a server's worker is dispatched
// (preparation, preflight and any dial run later, inside that worker);
// published fires after that server's result is recorded; launch overrides
// the process facts prepare reads; preflighted fires after a server's
// pre-launch connection check passes.
type connectHooks struct {
	launched    func(i int)
	published   func(i int)
	launch      *launchEnv
	preflighted func(alias string)
}

func connectWithHooks(ctx context.Context, impl Implementation, servers []Server, opts ConnectOptions, h *connectHooks) (*Manager, []error, error) {
	le := hostLaunchEnv()
	if h != nil && h.launch != nil {
		le = *h.launch
	}
	if err := validateTrustConfig(servers, opts.Pins, le.policy); err != nil {
		return nil, nil, err
	}

	// Dial concurrently (bounded), but keep aggregate state deterministic:
	// each worker writes only its own results slot, and g.Wait() supplies the
	// happens-before edge, so the serial aggregation below reproduces the
	// serial implementation's sessions/tools/warnings byte-for-byte for the
	// same per-server outcomes regardless of completion order.
	results := make([]connectResult, len(servers))
	var g errgroup.Group
	g.SetLimit(maxConcurrentConnects)
	for i, s := range servers {
		if h != nil && h.launched != nil {
			h.launched(i)
		}
		g.Go(func() error {
			session, tools, warns := connectOne(ctx, impl, s, opts, le, h)
			results[i] = connectResult{session: session, tools: tools, warns: warns}
			if h != nil && h.published != nil {
				h.published(i)
			}
			return nil // failures are per-server warnings, never group errors
		})
	}
	_ = g.Wait()

	m := &Manager{}
	var warnings []error
	for i, r := range results {
		// A live session means connectOne succeeded, so warns holds only
		// notices; keep them on cancellation: a first-pin notice reports a
		// pin already on disk.
		warnings = append(warnings, r.warns...)
		if r.session == nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			// Classify the cancellation alone; a close error (a refused
			// redirect on the session DELETE, say) stays in the chain but
			// must not rename the reason.
			failure := admissionFailure(servers[i].Alias, "canceled", err)
			failure.cause = errors.Join(err, r.session.Close())
			warnings = append(warnings, failure)
			continue
		}
		m.sessions = append(m.sessions, r.session.ClientSession)
		m.closers = append(m.closers, r.session.Close)
		m.tools = append(m.tools, r.tools...)
	}
	return m, warnings, nil
}

// connectResult is one server's dial outcome, slotted by config index.
type connectResult struct {
	session *managedSession
	tools   []agent.Tool
	warns   []error
}

func connectOne(ctx context.Context, impl Implementation, s Server, opts ConnectOptions, le launchEnv, h *connectHooks) (*managedSession, []agent.Tool, []error) {
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	prepared, err := prepare(s, opts.Pins.workspace, le)
	if err != nil {
		return nil, nil, []error{err}
	}
	conn, err := opts.Pins.digestConnection(ctx, prepared.identity)
	if err != nil {
		// An identity that cannot be fingerprinted (non-UTF-8 argv or path)
		// is an unusable launch, not a pin store fault.
		return nil, nil, []error{launchInvalid(s.Alias, invalidIdentity, repairIdentity, err)}
	}
	// Preflight (spec §5.8 step 3): nothing is launched or contacted unless
	// this is permitted first contact or the pinned connection matches.
	current, revision, err := opts.Pins.capturePin(ctx, s.Alias)
	if err == nil {
		err = preflightConnection(current, revision, conn, opts.RequirePinned)
	}
	if err != nil {
		return nil, nil, []error{admissionFailure(s.Alias, "pin_unavailable", err)}
	}
	if h != nil && h.preflighted != nil {
		h.preflighted(s.Alias)
	}
	ms, remote, catalog, notices, err := discover(ctx, impl, prepared)
	if err != nil {
		return nil, nil, []error{err}
	}
	prior, created, err := opts.Pins.admitAt(ctx, s.Alias, revision, pinEntry{toolCatalog: catalog, conn: conn})
	if err == nil {
		err = ctx.Err()
	}
	// created can accompany an error (the store joins ctx.Err() and lease
	// cleanup after the rename): the pin is on disk either way, so report it.
	if created {
		notices = append(notices, &FirstPinNotice{Alias: s.Alias, Digest: catalog.digest(), Tools: catalogNames(catalog)})
	}
	if err != nil {
		closeErr := ms.Close()
		// Classify the refusal alone; a close error (even context.Canceled)
		// stays in the chain but must not rename the reason.
		failure := admissionFailure(s.Alias, "pin_unavailable", err)
		failure.cause = errors.Join(err, closeErr)
		// Only a catalog mismatch compared a loaded record; any other refusal
		// (a revision conflict, say) has a zero prior and would report a false
		// "added: <every tool>" diff.
		if errors.Is(err, errPinMismatch) {
			failure.PinnedDigest, failure.CandidateDigest = prior.digest(), catalog.digest()
			failure.Diff = diffCatalogs(prior.toolCatalog, catalog)
		}
		return nil, nil, append(notices, failure)
	}
	// Selection applies only after the complete catalog was validated, hashed
	// and admitted above, so unselected tools stay under change detection.
	if s.toolsSet {
		var missing []string
		remote, missing = selectRemote(remote, s.tools)
		if len(missing) > 0 {
			// A cleanup error stays the cause; it never replaces the reason
			// (admissionFailure would reclassify a canceled close).
			failure := &AdmissionError{Alias: s.Alias, Reason: "selection_missing", Names: missing, cause: ms.Close()}
			return nil, nil, append(notices, failure)
		}
	}
	return ms, adaptersWithSandbox(ms.ClientSession, s.Alias, remote, catalog, prepared.sandbox), notices
}

// preflightConnection decides before launch whether a server may be contacted:
// a missing record only under trust-on-first-use, a version 1 record never,
// and a version 2 record only when its connection identity matches.
func preflightConnection(current pinEntry, rev pinRevision, candidate *connectionPin, requirePinned bool) error {
	if !rev.exists {
		if requirePinned {
			return errPinMissing
		}
		return nil
	}
	return checkConnection(current, candidate)
}

// ownedTransport records the connection its transport opened, so discover can
// close it when Client.Connect returns no session: go-sdk v1.6.1 returns the
// unsupported-protocol-version error without closing the session it built
// (#406). The SDK receives the original Connection, keeping the optional
// interfaces it type-asserts. Both SDK connection types close once: closing
// one the SDK already closed returns that close's error and waits no longer.
type ownedTransport struct {
	gomcp.Transport
	conn   gomcp.Connection
	native *nativeStdioConn
}

func (t *ownedTransport) Connect(ctx context.Context) (gomcp.Connection, error) {
	if nt, ok := t.Transport.(*nativeStdioTransport); ok {
		res, err := nt.connectOwned(ctx)
		t.conn = res.conn
		t.native = res.ctrl
		return res.conn, err
	}
	conn, err := t.Transport.Connect(ctx)
	t.conn = conn
	return conn, err
}

func (t *ownedTransport) closeTransport() error {
	var procErr error
	if t.native != nil {
		procErr = t.native.close()
	}
	var connErr error
	if t.conn != nil {
		connErr = t.conn.Close()
		if connErr == procErr {
			connErr = nil
		}
	}
	return errors.Join(procErr, connErr)
}

// discover owns the candidate session until a complete catalog is returned.
// The caller closes successful candidates or transfers ownership to Manager.
func discover(ctx context.Context, impl Implementation, p preparedServer) (*managedSession, []*gomcp.Tool, toolCatalog, []error, error) {
	fail := func(reason string, cause error) *AdmissionError {
		failure := admissionFailure(p.alias, reason, cause)
		if refused := p.refusal(); refused != "" {
			failure.Reason = refused
		}
		return failure
	}
	// Empty capabilities disables roots, sampling and elicitation.
	client := gomcp.NewClient(&gomcp.Implementation{Name: impl.Name, Version: impl.Version}, &gomcp.ClientOptions{Capabilities: &gomcp.ClientCapabilities{}})
	owned := &ownedTransport{Transport: p.transport}
	session, err := client.Connect(ctx, owned, nil)
	if err != nil {
		cause := err
		if owned.native != nil && owned.native.wasSetupCanceled() && ctx.Err() != nil {
			cause = errors.Join(ctx.Err(), err)
		}
		failure := fail("unavailable", cause)
		if owned.conn != nil || owned.native != nil {
			// The close error stays in the chain; it must not rename the reason.
			failure.cause = errors.Join(cause, owned.closeTransport())
		}
		return nil, nil, toolCatalog{}, nil, failure
	}
	ms := &managedSession{ClientSession: session, conn: owned.conn, native: owned.native}
	remote, failures := listAllTools(ctx, session, p.alias)
	var catalog toolCatalog
	var notices []error
	if len(failures) > 0 {
		err = failures[0]
		if ms.native != nil && ms.native.wasSetupCanceled() && ctx.Err() != nil {
			err = errors.Join(ctx.Err(), err)
		}
	} else {
		catalog, notices, err = validateCatalog(p.alias, remote)
	}
	if err == nil && ms.native != nil {
		ms.native.admitSetup()
		if ms.native.isClosed() {
			if ctxErr := ctx.Err(); ctxErr != nil {
				err = ctxErr
			} else {
				err = errors.New("mcpclient: sandboxed transport closed during setup")
			}
		}
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		failure := fail("invalid_catalog", err)
		failure.cause = errors.Join(err, ms.Close()) // as in connectOne
		return nil, nil, toolCatalog{}, nil, failure
	}
	return ms, remote, catalog, notices, nil
}

func validateCatalog(alias string, remote []*gomcp.Tool) (toolCatalog, []error, error) {
	reject := func() (toolCatalog, []error, error) {
		return toolCatalog{}, nil, admissionFailure(alias, "invalid_catalog", nil)
	}
	if !validAlias(alias) || len(remote) > maxToolsPerServer {
		return reject()
	}
	entries := make([]catalogEntry, 0, len(remote))
	seen := make(map[string]bool, len(remote))
	var notices []error
	for _, rt := range remote {
		if rt == nil {
			return reject()
		}
		name, ok := composeName(alias, rt.Name)
		if !ok || seen[name] {
			return reject()
		}
		schema, err := normalizeSchema(rt.InputSchema)
		if err != nil || len(schema) > maxSchemaBytes {
			return reject()
		}
		desc, truncated := normalizeDescription(rt.Description)
		if truncated {
			notices = append(notices, &TruncationNotice{Alias: alias, Tool: rt.Name, Bytes: len(desc)})
		}
		entries = append(entries, catalogEntry{Name: name, Description: desc, InputSchema: schema})
		seen[name] = true
	}
	catalog, err := newToolCatalog(entries)
	if err != nil {
		return reject()
	}
	return catalog, notices, nil
}

func adapters(caller toolCaller, alias string, remote []*gomcp.Tool, catalog toolCatalog) []agent.Tool {
	return adaptersWithSandbox(caller, alias, remote, catalog, nil)
}

func adaptersWithSandbox(caller toolCaller, alias string, remote []*gomcp.Tool, catalog toolCatalog, sb *adapterSandboxBinding) []agent.Tool {
	entries := make(map[string]catalogEntry, len(catalog.entries))
	for _, entry := range catalog.entries {
		entries[entry.Name] = entry
	}
	out := make([]agent.Tool, 0, len(remote))
	for _, rt := range remote {
		name, _ := composeName(alias, rt.Name)
		entry := entries[name]
		out = append(out, &toolAdapter{caller: caller, remoteName: rt.Name, prefixedName: name, description: entry.Description, schema: entry.InputSchema, timeout: defaultToolTimeout, outputCap: defaultToolOutputCap, sandbox: sb})
	}
	return out
}

// FirstPinNotice reports that a server's tool catalog was pinned for the first
// time. Match it with errors.As on a *FirstPinNotice.
type FirstPinNotice struct {
	Alias, Digest string
	Tools         []string
}

// Error returns the notice text.
func (n *FirstPinNotice) Error() string {
	return fmt.Sprintf("server %q: first pin %s; connection pinned; tools: %s; use explicit alias= values for stable pins", n.Alias, n.Digest, strings.Join(n.Tools, ", "))
}

// TruncationNotice reports that a tool description was cut to Bytes bytes.
// Match it with errors.As on a *TruncationNotice.
type TruncationNotice struct {
	Alias, Tool string
	Bytes       int
}

// Error returns the notice text.
func (n *TruncationNotice) Error() string {
	return fmt.Sprintf("server %q: tool %q description truncated to %d bytes", n.Alias, n.Tool, n.Bytes)
}
