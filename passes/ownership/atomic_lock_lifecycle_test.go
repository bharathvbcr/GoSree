package ownership_test

import (
	"strings"
	"testing"
)

func TestMixedAtomicGlobalsAndFields(t *testing.T) {
	src := `package p

import "sync/atomic"

var pureGlobal int64

func pureGlobalInc() { atomic.AddInt64(&pureGlobal, 1) }
func pureGlobalGet() int64 { return atomic.LoadInt64(&pureGlobal) }

var mixedGlobal int64

func init() {
	mixedGlobal = 1 // init write is allowed
}

func mixedGlobalInc() { atomic.AddInt64(&mixedGlobal, 1) }
func mixedGlobalRead() int64 { return mixedGlobal }
func mixedGlobalWrite() { mixedGlobal = 2 }

type PureCounter struct{ n int64 }

func newPureCounter() *PureCounter { return &PureCounter{n: 1} }
func (c *PureCounter) Inc()        { atomic.AddInt64(&c.n, 1) }
func (c *PureCounter) Load() int64 { return atomic.LoadInt64(&c.n) }

type MixedCounter struct{ hits int64 }

func (c *MixedCounter) Inc()        { atomic.AddInt64(&c.hits, 1) }
func (c *MixedCounter) Read() int64 { return c.hits }
func (c *MixedCounter) Reset()      { c.hits = 0 }

var suppressedGlobal int64

func suppressedInc() { atomic.AddInt64(&suppressedGlobal, 1) }

//gosree:unsafe intentional plain read
func suppressedRead() int64 { return suppressedGlobal }
`
	got := advDiagLines(t, src, "SAFE006")
	joined := strings.Join(got, "\n")

	for _, want := range []string{
		"package variable mixedGlobal is accessed atomically",
		"field hits is accessed atomically",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected diagnostic containing %q, got:\n%s", want, joined)
		}
	}
	for _, unwanted := range []string{
		"pureGlobal",
		"field n is accessed atomically",
		"suppressedGlobal",
	} {
		if strings.Contains(joined, unwanted) {
			t.Errorf("unexpected diagnostic containing %q, got:\n%s", unwanted, joined)
		}
	}
}

func TestLockLifecycleWithoutGuardedAnnotations(t *testing.T) {
	src := `package p

import "sync"

type Acct struct {
	mu      sync.Mutex
	rw      sync.RWMutex
	balance int
}

func (a *Acct) DoubleLock() {
	a.mu.Lock()
	a.mu.Lock()
	a.mu.Unlock()
}

func (a *Acct) DoubleRLock() {
	a.rw.RLock()
	a.rw.RLock()
	a.rw.RUnlock()
}

func (a *Acct) InvalidUnlock() {
	a.mu.Unlock()
}

func (a *Acct) InvalidRUnlock() {
	a.rw.RUnlock()
}

func (a *Acct) LeakEarlyReturn(n int) bool {
	a.mu.Lock()
	if a.balance < n {
		return false
	}
	a.balance -= n
	a.mu.Unlock()
	return true
}

func (a *Acct) CleanDefer(n int) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.balance < n {
		return false
	}
	a.balance -= n
	return true
}

func (a *Acct) CleanConditional(cond bool) {
	if cond {
		a.mu.Lock()
	}
	if cond {
		a.mu.Unlock()
	}
}

//gosree:unsafe intentional leak
func (a *Acct) SuppressedLeak(n int) bool {
	a.mu.Lock()
	if a.balance < n {
		return false
	}
	a.mu.Unlock()
	return true
}
`
	got := advDiagLines(t, src, "SAFE009")
	joined := strings.Join(got, "\n")

	for _, want := range []string{
		"double lock of a.mu",
		"double lock of a.rw",
		"unlock of a.mu that is not held",
		"unlock of a.rw that is not held",
		"return while holding a.mu (lock leak)",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected diagnostic containing %q, got:\n%s", want, joined)
		}
	}
	// Exactly 5 findings (DoubleLock, DoubleRLock, InvalidUnlock, InvalidRUnlock, LeakEarlyReturn).
	if len(got) != 5 {
		t.Errorf("expected 5 SAFE009 diagnostics, got %d:\n%s", len(got), joined)
	}
}
