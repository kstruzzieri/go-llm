package plancleanup

import (
	"sync"
	"sync/atomic"
	"testing"
)

func TestNestedDispatchCleanup(t *testing.T) {
	parent, finishParent := With(t.Context())
	child, finishChild := With(parent)
	var outer, inner int
	Register(parent, func() { outer++ })
	Register(child, func() { inner++ })
	Register(child, func() { inner++ })
	finishChild()
	if outer != 0 || inner != 2 {
		t.Fatalf("after child dispatch: outer=%d inner=%d", outer, inner)
	}
	finishParent()
	if outer != 1 || inner != 2 {
		t.Fatalf("after parent dispatch: outer=%d inner=%d", outer, inner)
	}
}

func TestRegisterDuringAndAfterCleanup(t *testing.T) {
	ctx, finish := With(t.Context())
	var calls atomic.Int32
	discard := func() { calls.Add(1) }
	var wg sync.WaitGroup
	wg.Go(func() { Register(ctx, discard) })
	finish()
	wg.Wait()
	Register(ctx, discard)
	if got := calls.Load(); got != 2 {
		t.Fatalf("discard calls = %d, want one per registration", got)
	}
}
