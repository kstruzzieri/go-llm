package mcpclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

func testPins(t *testing.T) *PinStore {
	t.Helper()
	s, err := newPinStore(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func approvalFor(i *Inspection) ApprovalDigests {
	return ApprovalDigests{Catalog: i.CandidateDigest, Connection: i.CandidateConnection.Fingerprint}
}

// The fixture crosses the SDK's JSON transport. Middleware substitutes only
// remote tools/list responses; Connect, decoding and session close are real.
func catalogServer(t *testing.T, alias string, list func(context.Context, *gomcp.ListToolsParams) (*gomcp.ListToolsResult, error)) (Server, <-chan struct{}, *atomic.Int32) {
	t.Helper()
	calls := new(atomic.Int32)
	srv := gomcp.NewServer(&gomcp.Implementation{Name: "catalog-test"}, nil)
	srv.AddReceivingMiddleware(func(next gomcp.MethodHandler) gomcp.MethodHandler {
		return func(ctx context.Context, method string, req gomcp.Request) (gomcp.Result, error) {
			if method == "tools/call" {
				calls.Add(1)
			}
			if method == "tools/list" {
				return list(ctx, req.GetParams().(*gomcp.ListToolsParams))
			}
			return next(ctx, method, req)
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	st, ct := gomcp.NewInMemoryTransports()
	done := make(chan struct{})
	go func() { defer close(done); _ = srv.Run(ctx, st) }()
	t.Cleanup(func() { cancel(); waitOn(t, done, "server cleanup") })
	return Server{Alias: alias, tr: ct}, done, calls
}
func staticCatalogServer(t *testing.T, alias string, remote ...*gomcp.Tool) (Server, <-chan struct{}, *atomic.Int32) {
	return catalogServer(t, alias, func(context.Context, *gomcp.ListToolsParams) (*gomcp.ListToolsResult, error) {
		return &gomcp.ListToolsResult{Tools: remote}, nil
	})
}
func pinBytes(t *testing.T, s *PinStore, alias string) []byte {
	t.Helper()
	b, e := os.ReadFile(filepath.Join(s.dir, pinKey(alias)+".json"))
	if errors.Is(e, os.ErrNotExist) {
		return nil
	}
	if e != nil {
		t.Fatal(e)
	}
	return b
}
func connectCatalog(t *testing.T, pins *PinStore, require bool, remote ...*gomcp.Tool) (*Manager, []error) {
	t.Helper()
	s, done, _ := staticCatalogServer(t, "fs", remote...)
	m, w, e := Connect(context.Background(), Implementation{Name: "test"}, []Server{s}, ConnectOptions{Pins: pins, RequirePinned: require})
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = m.Close() })
	if len(m.sessions) == 0 {
		waitOn(t, done, "rejected session close")
	}
	return m, w
}
func admission(t *testing.T, w []error) *AdmissionError {
	t.Helper()
	for _, e := range w {
		var a *AdmissionError
		if errors.As(e, &a) {
			return a
		}
	}
	t.Fatalf("missing admission error: %v", w)
	return nil
}

func TestTrustFirstMatchChangeApproveAndStale(t *testing.T) {
	pins := testPins(t)
	a := &gomcp.Tool{Name: "read", Description: "A"}
	m, w := connectCatalog(t, pins, false, a)
	if len(m.Tools()) != 1 || len(w) != 1 {
		t.Fatalf("first pin: %d, %v", len(m.Tools()), w)
	}
	before := pinBytes(t, pins, "fs")
	if len(before) == 0 || !strings.Contains(w[0].Error(), "explicit alias=") {
		t.Fatalf("missing first pin/notice: %v", w)
	}
	m, w = connectCatalog(t, pins, false, a)
	if len(m.Tools()) != 1 || len(w) != 0 {
		t.Fatalf("matching: %d, %v", len(m.Tools()), w)
	}
	b := &gomcp.Tool{Name: "read", Description: "B"}
	m, w = connectCatalog(t, pins, false, b)
	blocked := admission(t, w)
	if len(m.Tools()) != 0 || blocked.Reason != "catalog_changed" || !bytes.Equal(before, pinBytes(t, pins, "fs")) {
		t.Fatalf("mismatch admitted: %v", w)
	}
	if blocked.Diff.String() != "changed: mcp__fs__read (description)" {
		t.Fatal(blocked.Diff.String())
	}
	s, done, calls := staticCatalogServer(t, "fs", b)
	inspected, e := Inspect(context.Background(), Implementation{Name: "test"}, s, pins)
	if e != nil {
		t.Fatal(e)
	}
	waitOn(t, done, "inspect close")
	if inspected.CandidateDigest != blocked.CandidateDigest || !bytes.Equal(before, pinBytes(t, pins, "fs")) || calls.Load() != 0 {
		t.Fatal("inspection changed trust or invoked tool")
	}
	s, done, calls = staticCatalogServer(t, "fs", &gomcp.Tool{Name: "read", Description: "C"})
	if _, e = Approve(context.Background(), Implementation{Name: "test"}, s, pins, approvalFor(inspected)); e == nil {
		t.Fatal("stale approval accepted")
	}
	waitOn(t, done, "stale approval close")
	if !bytes.Equal(before, pinBytes(t, pins, "fs")) || calls.Load() != 0 {
		t.Fatal("stale approval changed pin/called tool")
	}
	s, done, calls = staticCatalogServer(t, "fs", b)
	approved, e := Approve(context.Background(), Implementation{Name: "test"}, s, pins, approvalFor(inspected))
	if e != nil {
		t.Fatal(e)
	}
	waitOn(t, done, "approve close")
	if approved.Diff.String() != "changed: mcp__fs__read (description)" || calls.Load() != 0 {
		t.Fatal("approval diff/call mismatch")
	}
	m, w = connectCatalog(t, pins, true, b)
	if len(m.Tools()) != 1 || len(w) != 0 {
		t.Fatalf("approved reconnect: %v", w)
	}
}

func TestTrustRequirePinned(t *testing.T) {
	for _, name := range []string{"absent", "empty-absent", "matching", "changed", "empty-matching", "invalid", "unavailable", "unreadable"} {
		t.Run(name, func(t *testing.T) {
			pins := testPins(t)
			remote := []*gomcp.Tool{tool("read")}
			if strings.HasPrefix(name, "empty") {
				remote = nil
			}
			// Every case but the absent ones starts from a matching pin, so
			// preflight passes and each reaches its own failure.
			if name != "absent" && name != "empty-absent" {
				connectCatalog(t, pins, false, remote...)
			}
			if name == "unreadable" {
				if e := os.WriteFile(filepath.Join(pins.dir, pinKey("fs")+".json"), []byte("corrupt"), 0600); e != nil {
					t.Fatal(e)
				}
			}
			before := pinBytes(t, pins, "fs")
			if name == "changed" {
				remote = []*gomcp.Tool{tool("new")}
			}
			if name == "invalid" {
				remote = append(remote, tool("bad name"))
			}
			s, done, _ := staticCatalogServer(t, "fs", remote...)
			if name == "unavailable" {
				s.tr = &failingTransport{err: errors.New("secret")}
			}
			m, w, e := Connect(context.Background(), Implementation{Name: "test"}, []Server{s}, ConnectOptions{Pins: pins, RequirePinned: true})
			if e != nil {
				t.Fatal(e)
			}
			defer func() { _ = m.Close() }()
			good := name == "matching" || name == "empty-matching"
			if good {
				if len(w) != 0 || len(m.sessions) != 1 {
					t.Fatalf("matching rejected: %v", w)
				}
			} else {
				failure := admission(t, w)
				if len(m.Tools()) != 0 || len(m.sessions) != 0 {
					t.Fatal("untrusted tools admitted")
				}
				// Only a server that passed preflight was ever dialed (#578).
				if name == "changed" || name == "invalid" {
					waitOn(t, done, "rejection close")
				}
				want := map[string]string{"absent": "pin_missing", "empty-absent": "pin_missing", "changed": "catalog_changed",
					"invalid": "invalid_catalog", "unavailable": "unavailable", "unreadable": "pin_unavailable"}[name]
				if failure.Reason != want {
					t.Fatalf("reason = %q, want %s", failure.Reason, want)
				}
			}
			if !bytes.Equal(before, pinBytes(t, pins, "fs")) {
				t.Fatal("RequirePinned wrote pin")
			}
		})
	}
}

func TestTrustInvalidCatalogNeverPins(t *testing.T) {
	many := make([]*gomcp.Tool, 129)
	for i := range many {
		many[i] = tool("t" + itoa(i))
	}
	cases := map[string][]*gomcp.Tool{"nil-entry": {tool("good"), nil}, "duplicate": {tool("good"), tool("good")}, "empty-name": {tool("")}, "bad-name": {tool("bad name")}, "schema": {{Name: "bad", InputSchema: []any{1}}}, "oversized": {{Name: "big", InputSchema: map[string]any{"x": strings.Repeat("a", 32769)}}}, "129": many}
	for name, remote := range cases {
		t.Run(name, func(t *testing.T) {
			pins := testPins(t)
			m, w := connectCatalog(t, pins, false, remote...)
			_ = admission(t, w)
			if len(m.Tools()) != 0 || pinBytes(t, pins, "fs") != nil {
				t.Fatal("invalid catalog partly pinned/published")
			}
		})
	}
	t.Run("128-complete", func(t *testing.T) {
		pins := testPins(t)
		m, w := connectCatalog(t, pins, false, many[:128]...)
		if len(m.Tools()) != 128 || len(w) != 1 || pinBytes(t, pins, "fs") == nil {
			t.Fatalf("128 rejected: %v", w)
		}
	})
}

func TestTrustIncompleteListingNeverPins(t *testing.T) {
	for _, mode := range []string{"error", "cycle", "pages", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			pins := testPins(t)
			n := 0
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			s, done, _ := catalogServer(t, "fs", func(context.Context, *gomcp.ListToolsParams) (*gomcp.ListToolsResult, error) {
				n++
				if mode == "error" && n == 2 {
					return nil, errors.New("secret\\x1b")
				}
				if mode == "cancel" {
					cancel()
				}
				cursor := "c" + itoa(n)
				if mode == "cycle" && n == 3 {
					cursor = "c1"
				}
				return &gomcp.ListToolsResult{Tools: []*gomcp.Tool{tool("t" + itoa(n))}, NextCursor: cursor}, nil
			})
			m, w, e := Connect(ctx, Implementation{Name: "test"}, []Server{s}, ConnectOptions{Pins: pins})
			if e != nil {
				t.Fatal(e)
			}
			defer func() { _ = m.Close() }()
			_ = admission(t, w)
			waitOn(t, done, "incomplete session close")
			if len(m.Tools()) != 0 || pinBytes(t, pins, "fs") != nil {
				t.Fatal("incomplete catalog partly pinned/published")
			}
		})
	}
}

func TestTrustApprovalRevisionRace(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(itoa(map[bool]int{false: 0, true: 1}[existing]), func(t *testing.T) {
			pins := testPins(t)
			if existing {
				connectCatalog(t, pins, false, &gomcp.Tool{Name: "read", Description: "A"})
			}
			s, _, _ := staticCatalogServer(t, "fs", &gomcp.Tool{Name: "read", Description: "B"})
			inspected, e := Inspect(context.Background(), Implementation{Name: "test"}, s, pins)
			if e != nil {
				t.Fatal(e)
			}
			started, release := make(chan struct{}), make(chan struct{})
			defer close(release)
			s, done, _ := catalogServer(t, "fs", func(ctx context.Context, _ *gomcp.ListToolsParams) (*gomcp.ListToolsResult, error) {
				close(started)
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return &gomcp.ListToolsResult{Tools: []*gomcp.Tool{{Name: "read", Description: "B"}}}, nil
			})
			result := make(chan error, 1)
			go func() {
				_, e := Approve(context.Background(), Implementation{Name: "test"}, s, pins, approvalFor(inspected))
				result <- e
			}()
			waitOn(t, started, "approval discovery")
			other, _, _ := staticCatalogServer(t, "fs", &gomcp.Tool{Name: "read", Description: "B"})
			if existing {
				if _, e := Approve(context.Background(), Implementation{Name: "test"}, other, pins, approvalFor(inspected)); e != nil {
					t.Fatal(e)
				}
			} else {
				m, _, e := Connect(context.Background(), Implementation{Name: "test"}, []Server{other}, ConnectOptions{Pins: pins})
				if e != nil {
					t.Fatal(e)
				}
				_ = m.Close()
			}
			before := pinBytes(t, pins, "fs")
			release <- struct{}{}
			e = waitOn(t, result, "approval result")
			if !errors.Is(e, errPinRevisionConflict) {
				t.Fatalf("concurrent revision accepted: %v", e)
			}
			waitOn(t, done, "conflicting approval close")
			if !bytes.Equal(before, pinBytes(t, pins, "fs")) {
				t.Fatal("conflict replaced pin")
			}
		})
	}
}

func TestTrustConfigValidatedBeforeDial(t *testing.T) {
	for _, mode := range []string{"missing-store", "zero-store", "keyless-store", "invalid-alias", "duplicate", "empty-command", "empty-endpoint", "bad-digest"} {
		t.Run(mode, func(t *testing.T) {
			pins := testPins(t)
			attempted := make(chan string, 2)
			servers, gates := makeGatedFakes(t, []string{"fs"}, attempted)
			gates[0].release()
			switch mode {
			case "missing-store":
				pins = nil
			case "zero-store":
				pins = &PinStore{}
			case "keyless-store":
				pins = &PinStore{workspace: "/x", dir: "/y"}
			case "invalid-alias":
				servers = append(servers, StdioServer("bad\x1b", []string{"x"}))
			case "duplicate":
				servers = append(servers, StdioServer("fs", []string{"x"}))
			case "empty-command":
				servers = append(servers, StdioServer("other", nil))
			case "empty-endpoint":
				servers = append(servers, HTTPServer("other", ""))
			}
			var err error
			if mode == "bad-digest" {
				_, err = Approve(context.Background(), Implementation{Name: "test"}, servers[0], pins, ApprovalDigests{Catalog: "sha256:" + strings.Repeat("A", 64)})
			} else {
				_, _, err = Connect(context.Background(), Implementation{Name: "test"}, servers, ConnectOptions{Pins: pins})
			}
			if err == nil {
				t.Fatal("invalid configuration accepted")
			}
			select {
			case <-attempted:
				t.Fatal("dialed before validating configuration")
			default:
			}
		})
	}
}

func TestTrustEmptyPinAndApproval(t *testing.T) {
	pins := testPins(t)
	s, done, calls := staticCatalogServer(t, "fs")
	inspected, e := Inspect(context.Background(), Implementation{Name: "test"}, s, pins)
	if e != nil {
		t.Fatal(e)
	}
	waitOn(t, done, "empty inspect close")
	if inspected.CandidateDigest != "sha256:4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945" || pinBytes(t, pins, "fs") != nil || calls.Load() != 0 {
		t.Fatal("empty inspect created pin")
	}
	s, done, _ = staticCatalogServer(t, "fs")
	if _, e = Approve(context.Background(), Implementation{Name: "test"}, s, pins, approvalFor(inspected)); e != nil {
		t.Fatal(e)
	}
	waitOn(t, done, "empty approve close")
	m, w := connectCatalog(t, pins, true)
	if len(m.sessions) != 1 || len(w) != 0 {
		t.Fatalf("empty pin not admitted: %v", w)
	}
	before := pinBytes(t, pins, "fs")
	m, w = connectCatalog(t, pins, false, tool("new"))
	_ = admission(t, w)
	if len(m.Tools()) != 0 || !bytes.Equal(before, pinBytes(t, pins, "fs")) {
		t.Fatal("empty pin exempted from membership check")
	}
}

func TestTrustMismatchPreservesHealthyOrder(t *testing.T) {
	pins := testPins(t)
	connectCatalog(t, pins, false, tool("old"))
	before := pinBytes(t, pins, "fs")
	a, _, _ := staticCatalogServer(t, "a", tool("z"), tool("a"))
	bad, done, _ := staticCatalogServer(t, "fs", tool("new"))
	c, _, _ := staticCatalogServer(t, "c", tool("z"), tool("a"))
	m, w, e := Connect(context.Background(), Implementation{Name: "test"}, []Server{a, bad, c}, ConnectOptions{Pins: pins})
	if e != nil {
		t.Fatal(e)
	}
	defer func() { _ = m.Close() }()
	waitOn(t, done, "mismatch close")
	want := []string{"mcp__a__z", "mcp__a__a", "mcp__c__z", "mcp__c__a"}
	got := m.Tools()
	if len(got) != len(want) {
		t.Fatalf("got %d tools", len(got))
	}
	for i, n := range want {
		if got[i].Spec().Name != n {
			t.Fatalf("order %d: %s", i, got[i].Spec().Name)
		}
	}
	if len(w) != 3 {
		t.Fatal(w)
	}
	if admission(t, w[1:2]).Alias != "fs" {
		t.Fatal(w)
	}
	if !bytes.Equal(before, pinBytes(t, pins, "fs")) {
		t.Fatal("mismatch rewrote pin")
	}
}

func TestTrustDiffAndSafeInspection(t *testing.T) {
	pins := testPins(t)
	prose := "old\x00\x1b\u0085\u009f\u202e\n\xff"
	connectCatalog(t, pins, false, &gomcp.Tool{Name: "gone"}, &gomcp.Tool{Name: "rename"}, &gomcp.Tool{Name: "change", Description: prose, InputSchema: map[string]any{"const": "old\x1b\u202e"}})
	s, _, _ := staticCatalogServer(t, "fs", tool("renamed"), tool("added"), &gomcp.Tool{Name: "change", Description: "new", InputSchema: map[string]any{"const": "new"}})
	inspected, e := Inspect(context.Background(), Implementation{Name: "test"}, s, pins)
	if e != nil {
		t.Fatal(e)
	}
	want := "added: mcp__fs__added, mcp__fs__renamed; removed: mcp__fs__gone, mcp__fs__rename; changed: mcp__fs__change (description, inputSchema)"
	if inspected.Diff.String() != want {
		t.Fatalf("diff: %s", inspected.Diff.String())
	}
	text := inspected.String()
	for _, bad := range []string{"\x00", "\x1b", "\u009f", "\u202e", "\xff"} {
		if strings.Contains(text, bad) {
			t.Fatalf("raw control in inspection: %q", text)
		}
	}
	if !strings.Contains(text, `\x1b`) || !strings.Contains(text, `\u202e`) || !strings.Contains(text, `pin file: "`) {
		t.Fatalf("unquoted full inspection: %s", text)
	}
	candidate := inspected.CandidateDigest
	// Display must not mutate the hashed model-facing values.
	_ = inspected.String()
	if inspected.candidate.digest() != candidate {
		t.Fatal("display mutated digest")
	}
	s.tr = &failingTransport{err: errors.New("https://user:password@host/token?secret=foo\x1b\u202e")}
	_, e = Inspect(context.Background(), Implementation{Name: "test"}, s, pins)
	if e == nil || strings.Contains(e.Error(), "password") || strings.Contains(e.Error(), "secret") || strings.ContainsAny(e.Error(), "\x1b\u202e") {
		t.Fatalf("unsafe error: %v", e)
	}
}

func TestTrustDiffAll256Names(t *testing.T) {
	pins := testPins(t)
	old, newTools := make([]*gomcp.Tool, 128), make([]*gomcp.Tool, 128)
	for i := range old {
		old[i] = tool("a" + itoa(i))
		newTools[i] = tool("b" + itoa(i))
	}
	connectCatalog(t, pins, false, old...)
	s, _, _ := staticCatalogServer(t, "fs", newTools...)
	got, e := Inspect(context.Background(), Implementation{Name: "test"}, s, pins)
	if e != nil {
		t.Fatal(e)
	}
	if len(got.Diff.Added) != 128 || len(got.Diff.Removed) != 128 || strings.Count(got.Diff.String(), "mcp__fs__") != 256 {
		t.Fatal("diff truncated names")
	}
}

func TestTrustExactCapStillCompletesPagination(t *testing.T) {
	for _, extra := range []bool{false, true} {
		t.Run(itoa(map[bool]int{false: 0, true: 1}[extra]), func(t *testing.T) {
			pins := testPins(t)
			n := 0
			remote := make([]*gomcp.Tool, 128)
			for i := range remote {
				remote[i] = tool("t" + itoa(i))
			}
			s, done, _ := catalogServer(t, "fs", func(context.Context, *gomcp.ListToolsParams) (*gomcp.ListToolsResult, error) {
				n++
				if n == 1 {
					return &gomcp.ListToolsResult{Tools: remote, NextCursor: "next"}, nil
				}
				r := &gomcp.ListToolsResult{}
				if extra {
					r.Tools = []*gomcp.Tool{tool("extra")}
				}
				return r, nil
			})
			m, w, e := Connect(context.Background(), Implementation{Name: "test"}, []Server{s}, ConnectOptions{Pins: pins})
			if e != nil {
				t.Fatal(e)
			}
			defer func() { _ = m.Close() }()
			if n != 2 {
				t.Fatal("did not finish listing at exact cap")
			}
			if extra {
				_ = admission(t, w)
				waitOn(t, done, "overcap close")
				if len(m.Tools()) != 0 || pinBytes(t, pins, "fs") != nil {
					t.Fatal("overcap partly admitted")
				}
			} else if len(m.Tools()) != 128 {
				t.Fatal("exact cap rejected")
			}
		})
	}
}

func TestTrustCancellationBeforeRegistration(t *testing.T) {
	pins := testPins(t)
	connectCatalog(t, pins, false, tool("read"))
	before := pinBytes(t, pins, "fs")
	s, done, _ := staticCatalogServer(t, "fs", tool("read"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m, w, e := connectWithHooks(ctx, Implementation{Name: "test"}, []Server{s}, ConnectOptions{Pins: pins}, &connectHooks{published: func(int) { cancel() }})
	if e != nil {
		t.Fatal(e)
	}
	defer func() { _ = m.Close() }()
	if len(m.Tools()) != 0 || len(m.sessions) != 0 {
		t.Fatal("canceled before registration but published tools")
	}
	if !errors.Is(admission(t, w), context.Canceled) {
		t.Fatal(w)
	}
	waitOn(t, done, "cancel before registration close")
	if !bytes.Equal(before, pinBytes(t, pins, "fs")) {
		t.Fatal("cancellation altered existing pin")
	}
}

func TestTrustDurabilityErrorSurvivesCancellation(t *testing.T) {
	pins := testPins(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	renamed := false
	originalRename, originalSync := pins.ops.rename, pins.ops.syncDir
	pins.ops.rename = func(r *os.Root, a, b string) error { err := originalRename(r, a, b); renamed = err == nil; return err }
	pins.ops.syncDir = func(r *os.Root) error {
		if renamed {
			cancel()
			return errors.New("private path/secret\x1b")
		}
		return originalSync(r)
	}
	s, done, _ := staticCatalogServer(t, "fs", tool("read"))
	m, w, e := Connect(ctx, Implementation{Name: "test"}, []Server{s}, ConnectOptions{Pins: pins})
	if e != nil {
		t.Fatal(e)
	}
	defer func() { _ = m.Close() }()
	waitOn(t, done, "durability rejection close")
	failure := admission(t, w)
	if len(m.Tools()) != 0 || failure.Reason != "pin_durability" || !strings.Contains(failure.Error(), "published bytes may already be present") || strings.Contains(failure.Error(), "secret") {
		t.Fatalf("misleading durability result: %v", w)
	}
}

// cancelOnClose really closes the client connection, then reports
// context.Canceled, as a session torn down under cancellation can.
type cancelOnClose struct{ gomcp.Transport }

func (c cancelOnClose) Connect(ctx context.Context) (gomcp.Connection, error) {
	conn, err := c.Transport.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return cancelOnCloseConn{conn}, nil
}

type cancelOnCloseConn struct{ gomcp.Connection }

func (c cancelOnCloseConn) Close() error {
	_ = c.Connection.Close()
	return context.Canceled
}

// A refusal's reason comes from the refusal, not from closing its session:
// one case per close site (admission in connectOne, validation in discover).
func TestTrustCleanupErrorKeepsRefusalReason(t *testing.T) {
	for want, remote := range map[string][]*gomcp.Tool{
		"catalog_changed": {tool("write")},
		"invalid_catalog": {tool("dup"), tool("dup")},
	} {
		t.Run(want, func(t *testing.T) {
			pins := testPins(t)
			connectCatalog(t, pins, false, tool("read"))
			before := pinBytes(t, pins, "fs")
			s, done, _ := staticCatalogServer(t, "fs", remote...)
			s.tr = cancelOnClose{s.tr}
			m, w, e := Connect(context.Background(), Implementation{Name: "test"}, []Server{s}, ConnectOptions{Pins: pins})
			if e != nil {
				t.Fatal(e)
			}
			defer func() { _ = m.Close() }()
			waitOn(t, done, "refused session close")
			failure := admission(t, w)
			if failure.Reason != want || !errors.Is(failure, context.Canceled) {
				t.Fatalf("reason = %q (close error kept: %t), want %s with the close error kept", failure.Reason, errors.Is(failure, context.Canceled), want)
			}
			if len(m.Tools()) != 0 || !bytes.Equal(before, pinBytes(t, pins, "fs")) {
				t.Fatal("refused catalog published tools or changed the pin")
			}
		})
	}
}

// redirectOnClose really closes the client connection, then reports a refused
// redirect, as an HTTP session whose close DELETE is redirected does.
type redirectOnClose struct{ gomcp.Transport }

func (c redirectOnClose) Connect(ctx context.Context) (gomcp.Connection, error) {
	conn, err := c.Transport.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return redirectOnCloseConn{conn}, nil
}

type redirectOnCloseConn struct{ gomcp.Connection }

func (c redirectOnCloseConn) Close() error {
	_ = c.Connection.Close()
	return fmt.Errorf("close: %w", errRedirectRefused)
}

// A close failure other than a refused redirect still fails Inspect and
// Approve, and Approve publishes nothing. Each call gets a fresh server: an
// in-memory transport serves one session, so a reused one fails at dial.
func TestInspectApproveCloseFailureIsUnavailable(t *testing.T) {
	pins := testPins(t)
	clean, _, _ := staticCatalogServer(t, "fs", tool("read"))
	inspected, err := Inspect(context.Background(), Implementation{Name: "test"}, clean, pins)
	if err != nil {
		t.Fatal(err)
	}
	closeFailed := errors.New("close failed")
	for _, action := range []string{"inspect", "approve"} {
		s, _, _ := staticCatalogServer(t, "fs", tool("read"))
		s.tr = closeErrTransport{Transport: s.tr, err: closeFailed}
		if action == "inspect" {
			_, err = Inspect(context.Background(), Implementation{Name: "test"}, s, pins)
		} else {
			_, err = Approve(context.Background(), Implementation{Name: "test"}, s, pins, approvalFor(inspected))
		}
		var a *AdmissionError
		if !errors.As(err, &a) || a.Reason != "unavailable" || !errors.Is(err, closeFailed) {
			t.Fatalf("%s = %v, want unavailable caused by the close failure", action, err)
		}
		if pinBytes(t, pins, "fs") != nil {
			t.Fatalf("%s wrote a pin despite the close failure", action)
		}
	}
}

// A Connect canceled after a dial succeeded reports canceled even when
// closing that session fails with a refusal: cleanup keeps its error in the
// cause but never renames the reason.
func TestTrustCanceledConnectKeepsReasonOverCloseRefusal(t *testing.T) {
	pins := testPins(t)
	s, done, _ := staticCatalogServer(t, "fs", tool("read"))
	s.tr = redirectOnClose{s.tr}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m, w, e := connectWithHooks(ctx, Implementation{Name: "test"}, []Server{s}, ConnectOptions{Pins: pins}, &connectHooks{published: func(int) { cancel() }})
	if e != nil {
		t.Fatal(e)
	}
	defer func() { _ = m.Close() }()
	waitOn(t, done, "canceled session close")
	failure := admission(t, w)
	if failure.Reason != "canceled" || !errors.Is(failure, errRedirectRefused) {
		t.Fatalf("reason = %q (close error kept: %t), want canceled with the close error kept", failure.Reason, errors.Is(failure, errRedirectRefused))
	}
	if len(m.Tools()) != 0 {
		t.Fatal("canceled connect published tools")
	}
}

// Cancellation after a first pin is written still reports that pin, ahead of
// the canceled failure, so a caller never loses a trust decision on disk:
// whether it lands inside admission (the pin store joins ctx.Err() after the
// rename) or after the server's result was recorded.
func TestTrustFirstPinNoticeSurvivesCancellation(t *testing.T) {
	for _, at := range []string{"admission", "aggregation"} {
		t.Run(at, func(t *testing.T) {
			pins := testPins(t)
			s, done, _ := staticCatalogServer(t, "fs", tool("read"))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			hooks := &connectHooks{}
			if at == "admission" {
				rename := pins.ops.rename
				pins.ops.rename = func(r *os.Root, a, b string) error {
					err := rename(r, a, b)
					if err == nil {
						cancel()
					}
					return err
				}
			} else {
				hooks.published = func(int) { cancel() }
			}
			m, w, e := connectWithHooks(ctx, Implementation{Name: "test"}, []Server{s}, ConnectOptions{Pins: pins}, hooks)
			if e != nil {
				t.Fatal(e)
			}
			defer func() { _ = m.Close() }()
			waitOn(t, done, "canceled first contact close")
			pinned, _, err := pins.capturePin(context.Background(), "fs")
			if err != nil || pinned.digest() == "" {
				t.Fatalf("first pin not created: %v", err)
			}
			if len(w) != 2 {
				t.Fatalf("warnings = %v, want the first-pin notice then the canceled failure", w)
			}
			var failure *AdmissionError
			if errors.As(w[0], &failure) || !strings.Contains(w[0].Error(), "first pin "+pinned.digest()) {
				t.Fatalf("warnings[0] = %v, want the first-pin notice for %s", w[0], pinned.digest())
			}
			if !errors.As(w[1], &failure) || failure.Reason != "canceled" {
				t.Fatalf("warnings[1] = %v, want the canceled failure", w[1])
			}
			if len(m.Tools()) != 0 || len(m.sessions) != 0 {
				t.Fatal("canceled first contact published tools")
			}
		})
	}
}

// TestConfigRule: an invalid_config refusal names its rule through
// ConfigRule, without the package prefix and without changing Error(), the
// refusal's own text or its chain; every other refusal has none.
func TestConfigRule(t *testing.T) {
	impl := Implementation{Name: "test"}
	digests := ApprovalDigests{Catalog: "sha256:" + strings.Repeat("0", 64), Connection: "hmac-sha256:" + strings.Repeat("0", 64)}
	for _, tt := range []struct {
		name   string
		server Server
		rule   string
	}{
		{"launch policy", HTTPServer("fs", "https://user:secret@example.com/mcp"), "endpoint must not carry userinfo"},
		{"selection", Server{Alias: "fs", tr: &failingTransport{err: errors.New("unreachable")}}.WithTools("read", "bad name"), "tool selection entry 2 is not a valid tool name"},
	} {
		pins := testPins(t)
		_, _, connectErr := Connect(t.Context(), impl, []Server{tt.server}, ConnectOptions{Pins: pins})
		_, inspectErr := Inspect(t.Context(), impl, tt.server, pins)
		_, approveErr := Approve(t.Context(), impl, tt.server, pins, digests)
		for operation, err := range map[string]error{"Connect": connectErr, "Inspect": inspectErr, "Approve": approveErr} {
			var failure *AdmissionError
			if !errors.As(err, &failure) || failure.Reason != "invalid_config" {
				t.Fatalf("%s %s = %v, want invalid_config", tt.name, operation, err)
			}
			if got := failure.ConfigRule(); got != tt.rule {
				t.Errorf("%s %s: ConfigRule() = %q, want %q", tt.name, operation, got, tt.rule)
			}
			if want := `server "fs": invalid_config: mcpclient: ` + tt.rule; err.Error() != want {
				t.Errorf("%s %s: Error() = %q, want %q", tt.name, operation, err.Error(), want)
			}
			if got := failure.Error(); got != `server "fs": invalid_config` {
				t.Errorf("%s %s: the refusal's own text = %q, want no rule in it", tt.name, operation, got)
			}
			if errors.Unwrap(err) != error(failure) {
				t.Errorf("%s %s: the outer error does not unwrap to the refusal", tt.name, operation)
			}
			if cause := errors.Unwrap(failure); cause == nil || cause.Error() != "mcpclient: "+tt.rule {
				t.Errorf("%s %s: the refusal's cause = %v, want the rule", tt.name, operation, cause)
			}
			if rule, repair := failure.LaunchRule(); rule != "" || repair != "" {
				t.Errorf("%s %s: LaunchRule() = %q, %q, want none", tt.name, operation, rule, repair)
			}
		}
	}
	// No other refusal carries a configuration rule.
	pins := testPins(t)
	_, w, err := Connect(t.Context(), impl, []Server{StdioServer("fs", []string{filepath.Join(t.TempDir(), "missing")}).WithDir(t.TempDir())}, ConnectOptions{Pins: pins})
	var launch *AdmissionError
	if err != nil || len(w) != 1 || !errors.As(w[0], &launch) || launch.Reason != "launch_invalid" {
		t.Fatalf("missing program = %v, %v, want launch_invalid", w, err)
	}
	for _, ae := range []*AdmissionError{launch, {Alias: "fs", Reason: "invalid_config"}, {Alias: "fs", Reason: "unavailable"}} {
		if got := ae.ConfigRule(); got != "" {
			t.Errorf("%s: ConfigRule() = %q, want none", ae.Reason, got)
		}
	}
}
