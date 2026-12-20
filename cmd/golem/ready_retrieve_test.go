package main

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/rag"
)

const (
	testWarmingRetrieveMessage = "retrieve: the workspace index is warming in the background; " +
		"use read_file, search, glob, and list for now and retry retrieve later in this session."
	testUnavailableRetrieveMessage = "retrieve: the workspace index is unavailable; " +
		"use read_file, search, glob, and list instead; reopen retrieval after indexing completes."
)

// countingRetriever backs an *agenttools.Retrieve for controller tests.
type countingRetriever struct {
	calls   atomic.Int64
	content string
}

func (c *countingRetriever) Retrieve(context.Context, string, int) ([]rag.SearchResult, error) {
	c.calls.Add(1)
	return []rag.SearchResult{{Chunk: rag.Chunk{Source: "a.go", Content: c.content}}}, nil
}

func (c *countingRetriever) BuildContext([]rag.SearchResult, int) string {
	return c.content
}

func newCountingRetrieveTool(content string) (*agenttools.Retrieve, *countingRetriever) {
	c := &countingRetriever{content: content}
	return &agenttools.Retrieve{R: c}, c
}

// blockingRetriever blocks inside Retrieve until release is closed.
type blockingRetriever struct {
	content string
	entered chan struct{}
	release chan struct{}
}

func (b *blockingRetriever) Retrieve(context.Context, string, int) ([]rag.SearchResult, error) {
	close(b.entered)
	<-b.release
	return []rag.SearchResult{{Chunk: rag.Chunk{Source: "a.go", Content: b.content}}}, nil
}

func (b *blockingRetriever) BuildContext([]rag.SearchResult, int) string {
	return b.content
}

func newBlockingRetrieveTool(content string) (*agenttools.Retrieve, *blockingRetriever) {
	b := &blockingRetriever{content: content, entered: make(chan struct{}), release: make(chan struct{})}
	return &agenttools.Retrieve{R: b}, b
}

func assertNamesFileTools(t *testing.T, content string) {
	t.Helper()
	for _, name := range []string{"read_file", "search", "glob", "list"} {
		if !strings.Contains(content, name) {
			t.Fatalf("response %q does not name file tool %q", content, name)
		}
	}
}

func TestReadyRetrieve_SpecEffectMirrorRetrieve(t *testing.T) {
	r := newReadyRetrieve()
	tool := r.liveTool()
	if !reflect.DeepEqual(tool.Spec(), agenttools.Retrieve{}.Spec()) {
		t.Fatal("Spec() must mirror agenttools.Retrieve so the model-facing schema is stable across the swap")
	}
	// agent.Effect holds a slice field (Scope.Paths); compare with DeepEqual.
	if !reflect.DeepEqual(tool.Effect(), agenttools.Retrieve{}.Effect()) {
		t.Fatal("Effect() must mirror agenttools.Retrieve")
	}
}

func TestReadyRetrieve_WarmingResponse(t *testing.T) {
	r := newReadyRetrieve()
	res, err := r.liveTool().Invoke(context.Background(), json.RawMessage(`{"query":"q"}`))
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatal("warming response must be non-error")
	}
	if res.Content != testWarmingRetrieveMessage || !strings.Contains(res.Content, "warming") {
		t.Fatalf("warming response %q should match library warming message", res.Content)
	}
	assertNamesFileTools(t, res.Content)
}

func TestReadyRetrieve_FailedResponse(t *testing.T) {
	r := newReadyRetrieve()
	r.markFailed()
	res, err := r.liveTool().Invoke(context.Background(), json.RawMessage(`{"query":"q"}`))
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatal("failed response must be non-error")
	}
	if res.Content != testUnavailableRetrieveMessage {
		t.Fatalf("failed response = %q, want %q", res.Content, testUnavailableRetrieveMessage)
	}
	assertNamesFileTools(t, res.Content)
}

func TestReadyRetrieve_ReadyDelegatesExactlyOnce(t *testing.T) {
	r := newReadyRetrieve()
	innerTool, inner := newCountingRetrieveTool("chunks")
	r.install(newRetrievalReader(innerTool, nil))
	res, err := r.liveTool().Invoke(context.Background(), json.RawMessage(`{"query":"q"}`))
	if err != nil {
		t.Fatal(err)
	}
	if res.Content != "chunks" {
		t.Fatalf("ready must delegate, got %q", res.Content)
	}
	if got := inner.calls.Load(); got != 1 {
		t.Fatalf("delegate invoked %d times, want 1", got)
	}
}

func TestReadyRetrieve_FirstTerminalTransitionWins(t *testing.T) {
	r := newReadyRetrieve()
	r.markFailed()
	chunksTool, _ := newCountingRetrieveTool("chunks")
	r.install(newRetrievalReader(chunksTool, nil))
	res, _ := r.liveTool().Invoke(context.Background(), json.RawMessage(`{"query":"q"}`))
	if res.Content == "chunks" {
		t.Fatal("install after markFailed must be ignored (first terminal transition wins)")
	}

	r2 := newReadyRetrieve()
	chunksTool2, _ := newCountingRetrieveTool("chunks")
	r2.install(newRetrievalReader(chunksTool2, nil))
	r2.markFailed()
	res2, _ := r2.liveTool().Invoke(context.Background(), json.RawMessage(`{"query":"q"}`))
	if res2.Content != "chunks" {
		t.Fatal("markFailed after install must be ignored (first terminal transition wins)")
	}
}

func TestReadyRetrieve_CloseNilSafe(t *testing.T) {
	r := newReadyRetrieve()
	if err := r.close(); err != nil { // no feedback handle retained; must not panic
		t.Fatal(err)
	}
	// Invoking after close while warming must report unavailable, not warming.
	res, err := r.liveTool().Invoke(context.Background(), json.RawMessage(`{"query":"q"}`))
	if err != nil || res.IsError || res.Content != testUnavailableRetrieveMessage {
		t.Fatalf("post-close invoke = %+v, %v; want unavailable", res, err)
	}
}

// Invoke may run from parallel read-only dispatch goroutines (#235) while the
// background job flips state; the controller + LiveRetrieve must be race-clean.
func TestReadyRetrieve_ConcurrentMarkReadyAndInvoke(t *testing.T) {
	r := newReadyRetrieve()
	innerTool, _ := newCountingRetrieveTool("chunks")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				if _, err := r.liveTool().Invoke(context.Background(), json.RawMessage(`{"query":"q"}`)); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	r.install(newRetrievalReader(innerTool, nil))
	wg.Wait()
	res, err := r.liveTool().Invoke(context.Background(), json.RawMessage(`{"query":"q"}`))
	if err != nil {
		t.Fatal(err)
	}
	if res.Content != "chunks" {
		t.Fatalf("post-swap invoke = %q", res.Content)
	}
}

func TestReadyRetrieve_InstallSwapsLiveDelegate(t *testing.T) {
	r := newReadyRetrieve()
	oldClosed := make(chan struct{})
	oldTool, _ := newCountingRetrieveTool("old")
	r.install(newRetrievalReader(oldTool, func() error { close(oldClosed); return nil }))

	before, err := r.liveTool().Invoke(context.Background(), json.RawMessage(`{"query":"q"}`))
	if err != nil || before.Content != "old" {
		t.Fatalf("before swap = %+v, %v", before, err)
	}
	newTool, _ := newCountingRetrieveTool("new")
	r.install(newRetrievalReader(newTool, nil))
	after, err := r.liveTool().Invoke(context.Background(), json.RawMessage(`{"query":"q"}`))
	if err != nil || after.Content != "new" {
		t.Fatalf("after swap = %+v, %v", after, err)
	}
	select {
	case <-oldClosed:
	case <-time.After(time.Second):
		t.Fatal("replaced delegate did not close")
	}
}

func TestReadyRetrieve_InFlightOldDelegateDrainsWhileNewCallsUseReplacement(t *testing.T) {
	r := newReadyRetrieve()
	oldTool, old := newBlockingRetrieveTool("old")
	oldClosed := make(chan struct{})
	r.install(newRetrievalReader(oldTool, func() error { close(oldClosed); return nil }))

	oldResult := make(chan agent.ToolResult, 1)
	go func() {
		res, _ := r.liveTool().Invoke(context.Background(), json.RawMessage(`{"query":"old"}`))
		oldResult <- res
	}()
	<-old.entered
	newTool, _ := newCountingRetrieveTool("new")
	r.install(newRetrievalReader(newTool, nil))

	newResult, err := r.liveTool().Invoke(context.Background(), json.RawMessage(`{"query":"new"}`))
	if err != nil || newResult.Content != "new" {
		t.Fatalf("new call = %+v, %v", newResult, err)
	}
	select {
	case <-oldClosed:
		t.Fatal("old delegate closed before its in-flight call completed")
	default:
	}
	close(old.release)
	if got := <-oldResult; got.Content != "old" {
		t.Fatalf("in-flight result = %q, want old", got.Content)
	}
	select {
	case <-oldClosed:
	case <-time.After(time.Second):
		t.Fatal("old delegate did not close after drain")
	}
}

func TestReadyRetrieve_CloseRejectsAndClosesLateInstall(t *testing.T) {
	r := newReadyRetrieve()
	if err := r.close(); err != nil {
		t.Fatal(err)
	}
	closed := make(chan struct{})
	lateTool, _ := newCountingRetrieveTool("late")
	if r.install(newRetrievalReader(lateTool, func() error { close(closed); return nil })) {
		t.Fatal("install after close must be rejected")
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("rejected delegate was not closed")
	}
}

func TestRetrievalReader_CloseIsIdempotent(t *testing.T) {
	var closes atomic.Int64
	tool, _ := newCountingRetrieveTool("x")
	reader := newRetrievalReader(tool, func() error { closes.Add(1); return nil })
	if err := reader.closeAfterDrain(); err != nil {
		t.Fatal(err)
	}
	if err := reader.closeAfterDrain(); err != nil {
		t.Fatal(err)
	}
	if got := closes.Load(); got != 1 {
		t.Fatalf("close calls = %d, want 1", got)
	}
}

func TestReadyRetrieve_RepeatedConcurrentInvokeAndSwap(t *testing.T) {
	r := newReadyRetrieve()
	seedTool, _ := newCountingRetrieveTool("seed")
	r.install(newRetrievalReader(seedTool, nil))
	stop := make(chan struct{})
	var invokes sync.WaitGroup
	for range 8 {
		invokes.Add(1)
		go func() {
			defer invokes.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := r.liveTool().Invoke(context.Background(), json.RawMessage(`{"query":"q"}`)); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	for i := 0; i < 100; i++ {
		nextTool, _ := newCountingRetrieveTool("next")
		r.install(newRetrievalReader(nextTool, nil))
	}
	close(stop)
	invokes.Wait()
	if err := r.close(); err != nil {
		t.Fatal(err)
	}
}

func TestReadyRetrieve_CloseWaitsForCurrentInFlightDelegate(t *testing.T) {
	r := newReadyRetrieve()
	curTool, cur := newBlockingRetrieveTool("cur")
	curClosed := make(chan struct{})
	r.install(newRetrievalReader(curTool, func() error { close(curClosed); return nil }))
	go func() { _, _ = r.liveTool().Invoke(context.Background(), json.RawMessage(`{"query":"q"}`)) }()
	<-cur.entered
	closed := make(chan struct{})
	go func() {
		if err := r.close(); err != nil {
			t.Error(err)
		}
		close(closed)
	}()
	select {
	case <-closed:
		t.Fatal("close returned while the current delegate call was still in flight")
	case <-time.After(50 * time.Millisecond):
	}
	close(cur.release)
	select {
	case <-curClosed:
	case <-time.After(time.Second):
		t.Fatal("current delegate did not close")
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("controller close did not wait for the current delegate")
	}
}

// TestReadyRetrieve_ConcurrentInvokeInstallClose races Invoke, install, and
// close together and pins exactly-once reader closure: retired readers are
// joined by close via retiring, rejected post-close installs close their
// reader synchronously, and the current reader is drained by close itself.
func TestReadyRetrieve_ConcurrentInvokeInstallClose(t *testing.T) {
	for range 50 {
		r := newReadyRetrieve()
		var opened, released atomic.Int64
		mk := func() *retrievalReader {
			opened.Add(1)
			tool, _ := newCountingRetrieveTool("x")
			return newRetrievalReader(tool, func() error { released.Add(1); return nil })
		}
		r.install(mk())
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = r.liveTool().Invoke(context.Background(), json.RawMessage(`{"query":"q"}`))
			}()
			wg.Add(1)
			go func() {
				defer wg.Done()
				r.install(mk())
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := r.close(); err != nil {
				t.Error(err)
			}
		}()
		wg.Wait()
		if opened.Load() != released.Load() {
			t.Fatalf("opened %d readers, closed %d", opened.Load(), released.Load())
		}
	}
}

func TestReadyRetrieve_CloseWaitsForRetiredInFlightDelegate(t *testing.T) {
	r := newReadyRetrieve()
	oldTool, old := newBlockingRetrieveTool("old")
	oldClosed := make(chan struct{})
	r.install(newRetrievalReader(oldTool, func() error { close(oldClosed); return nil }))
	go func() { _, _ = r.liveTool().Invoke(context.Background(), json.RawMessage(`{"query":"old"}`)) }()
	<-old.entered
	newTool, _ := newCountingRetrieveTool("new")
	r.install(newRetrievalReader(newTool, nil))
	closed := make(chan struct{})
	go func() {
		if err := r.close(); err != nil {
			t.Error(err)
		}
		close(closed)
	}()
	select {
	case <-closed:
		t.Fatal("close returned while a retired delegate call was still in flight")
	case <-time.After(50 * time.Millisecond):
	}
	close(old.release)
	select {
	case <-oldClosed:
	case <-time.After(time.Second):
		t.Fatal("retired delegate did not close")
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("controller close did not wait for retired delegate")
	}
}

func TestReadyRetrieve_StaleValidationCannotAffectReplacement(t *testing.T) {
	for _, valid := range []bool{false, true} {
		t.Run(fmt.Sprint(valid), func(t *testing.T) {
			r := newReadyRetrieve()
			t.Cleanup(func() { _ = r.close() })
			entered, release := make(chan struct{}), make(chan struct{})
			oldTool, old := newCountingRetrieveTool("old")
			var closed atomic.Int32
			reader := newRetrievalReader(oldTool, func() error { closed.Add(1); return nil })
			reader.valid = func(context.Context) bool { close(entered); <-release; return valid }
			r.install(reader)
			done := make(chan agent.ToolResult, 1)
			go func() {
				res, _ := r.liveTool().Invoke(context.Background(), json.RawMessage(`{"query":"q"}`))
				done <- res
			}()
			select {
			case <-entered:
			case <-done:
				t.Fatal("reader admission skipped validation")
			}
			newTool, _ := newCountingRetrieveTool("new")
			r.install(newRetrievalReader(newTool, nil))
			close(release)
			<-done
			res, err := r.liveTool().Invoke(context.Background(), json.RawMessage(`{"query":"q"}`))
			if err != nil || res.Content != "new" || old.calls.Load() != 0 {
				t.Error("delayed validation affected replacement or admitted retired reader")
			}
			if err := r.close(); err != nil {
				t.Fatal(err)
			}
			if closed.Load() != 1 {
				t.Error("old reader did not close exactly once")
			}
		})
	}
}

func TestReadyRetrieve_PointerChangeDrainsAndAllowsInstall(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "k.db")
	publishTestGeneration(t, dbPath, "workspace:k", strings.Repeat("a", 32))
	got := enableRetrieve(context.Background(), embedCfg(), &provider.Router{}, retrieveOpts{autoDBPath: dbPath, workspaceID: "workspace:k"})
	if got.reader == nil {
		t.Fatal("reader not discovered")
	}
	oldTool, old := newBlockingRetrieveTool("old")
	got.reader.tool = oldTool
	var closes atomic.Int32
	closeStore := got.reader.closeFn
	got.reader.closeFn = func() error { closes.Add(1); return closeStore() }
	r := newReadyRetrieve()
	r.install(got.reader)
	t.Cleanup(func() { _ = r.close() })
	done := make(chan agent.ToolResult, 1)
	go func() {
		res, _ := r.liveTool().Invoke(context.Background(), json.RawMessage(`{"query":"q"}`))
		done <- res
	}()
	<-old.entered
	newID := strings.Repeat("b", 32)
	if err := publishActiveGeneration(context.Background(), dbPath, activeGenerationPointer{SchemaVersion: 1, WorkspaceID: "workspace:k", Generation: newID}, nil); err != nil {
		t.Fatal(err)
	}
	// Publication precedes installation. This call must detach, never block on drain.
	result, err := r.liveTool().Invoke(context.Background(), json.RawMessage(`{"query":"q"}`))
	if err != nil || result.Content == "old" || r.hasReader() {
		close(old.release)
		t.Fatal("publication gap admitted stale reader")
	}
	if closes.Load() != 0 {
		t.Error("admitted reader closed before drain")
	}
	newTool, _ := newCountingRetrieveTool("new")
	replacement := newRetrievalReader(newTool, nil)
	if !r.install(replacement) {
		t.Error("pointer mismatch permanently failed controller")
	}
	result, _ = r.liveTool().Invoke(context.Background(), json.RawMessage(`{"query":"q"}`))
	if result.Content != "new" {
		t.Error("replacement unavailable while old reader drains")
	}
	close(old.release)
	if result := <-done; result.Content != "old" {
		t.Error("admitted call did not complete")
	}
	if err := r.close(); err != nil {
		t.Fatal(err)
	}
	if closes.Load() != 1 {
		t.Error("detached reader did not close exactly once")
	}
}
