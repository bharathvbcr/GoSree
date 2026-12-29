package ownership_test

import (
	"slices"
	"strconv"
	"strings"
	"testing"
)

// raceLines checks src, one function a line: the lines that end in "// race" have a finding of SAFE002, SAFE003
// or SAFE004, and no others.
func raceLines(t *testing.T, src string) {
	t.Helper()
	var want, got []string
	for i, l := range strings.Split(src, "\n") {
		if strings.HasSuffix(l, "// race") {
			want = append(want, strconv.Itoa(i+1))
		}
	}
	for _, d := range advDiagLines(t, src, "SAFE00") {
		line, msg, _ := strings.Cut(d, ": ")
		if rule, _, _ := strings.Cut(msg, ":"); rule == "SAFE002" || rule == "SAFE003" || rule == "SAFE004" {
			got = append(got, line)
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if got = slices.Compact(got); !slices.Equal(got, want) {
		t.Errorf("reported lines %v, want %v", got, want)
	}
}

const flowPrelude = `package p

import "sync"

type T struct{ N int }

var ch = make(chan *T, 100)

func use(t *T)    { t.N++ }
func cond() bool  { return len(ch) > 3 }
func seq(yield func(int) bool) { for i := 0; i < 3; i++ { if !yield(i) { return } } }

var _ sync.Mutex

`

// TestInlinedFlowKeepsRaces: what a literal called in place or a loop body moves stays moved however control
// leaves it.
func TestInlinedFlowKeepsRaces(t *testing.T) {
	t.Parallel()
	raceLines(t, flowPrelude+`
func recovers() { t := &T{}; func() { defer func() { recover() }(); ch <- t; panic("x") }(); t.N = 1 } // race
func recoversLoop() { t := &T{}; func() { defer func() { recover() }(); for range seq { ch <- t; panic("a") } }(); t.N = 1 } // race
func recoverUse() { t := &T{}; func() { defer func() { recover(); t.N = 2 }(); ch <- t; panic("x") }() } // race
func recoversSendLoop() { var v int; c := make(chan int); go func() { v = 1; close(c) }(); func() { defer func() { recover() }(); for { c <- 0 } }(); v = 2; _ = v } // race
func recoversDerefLoop(p *int) { var v int; go func() { v = 1 }(); func() { defer func() { recover() }(); for { _ = *p } }(); v = 2; _ = v } // race
func recoversIndexLoop(s []int) { var v int; go func() { v = 1 }(); func() { defer func() { recover() }(); for { _ = s[0] } }(); v = 2; _ = v } // race
func recoversCallLoop(f func()) { var v int; go func() { v = 1 }(); func() { defer func() { recover() }(); for { f() } }(); v = 2; _ = v } // race
func recoversNestedDeref(p *int) { var v int; go func() { v = 1 }(); func() { defer func() { recover() }(); func() { for { _ = *p } }() }(); v = 2; _ = v } // race
func recoversNestedThroughUnlock(p *int) { var mu sync.Mutex; var v int; go func() { v = 1 }(); func() { defer func() { recover() }(); func() { mu.Lock(); defer mu.Unlock(); for { _ = *p } }() }(); v = 2; _ = v } // race
func deferSend() { t := &T{}; func() { defer func() { ch <- t }() }(); t.N = 1 } // race
func deferUse() { t := &T{}; func() { defer use(t); ch <- t }() } // race
func deferUseOuter() { t := &T{}; defer use(t); func() { ch <- t }() } // race
func deferInBody() { t := &T{}; for range seq { defer use(t); ch <- t; break } } // race
func again() { t := &T{}; for range 3 { func() { go use(t) }() } } // race
func againBody() { t := &T{}; for range seq { go use(t) } } // race
func deepBody() { t := &T{}; for range seq { for range seq { func() { ch <- t }(); break } } } // race
func returnsIt() *T { t := &T{}; for i := range seq { for k := range seq { if k > i { ch <- t; return t } } }; return nil } // race
func continues() { t := &T{}; for i := range seq { if i == 1 { ch <- t; continue }; t.N = 1 } } // race
func labelled() { t := &T{}; outer: for range seq { for k := range seq { if k == 1 { go use(t); continue outer }; if k == 2 { break outer } } } } // race
func gotoes() { t := &T{}; for i := range seq { if i == 1 { ch <- t; goto done } }; return; done: t.N = 1 } // race
func recursive(n int) { t := &T{}; var f func(int); f = func(n int) { if n == 0 { ch <- t; return }; f(n - 1) }; f(n); t.N = 1 } // race
func twice() { t := &T{}; f := func() { ch <- t }; f(); f() } // race
func named() { t := &T{}; f := func() { ch <- t }; f(); t.N = 1 } // race
func namedLoop() { t := &T{}; f := func() { ch <- t }; for range 2 { f() } } // race
func namedBoth() { t := &T{}; f := func() { ch <- t }; f(); g := func() { t.N = 1 }; g() } // race
func barrier() { t := &T{}; start := make(chan struct{}); go func() { <-start; t.N++ }(); close(start); func() { t.N = 2 }() } // race
func barrierIn() { t := &T{}; func() { start := make(chan struct{}); go func() { <-start; t.N++ }(); close(start) }(); t.N = 2 } // race
func inGoroutine() { t := &T{}; go func() { func() { ch <- t }(); t.N = 1 }() } // race
func generic[P any](v P) { t := &T{}; func() { ch <- t }(); t.N = 1 } // race
func selects() { t := &T{}; func() { select { case ch <- t: default: } }(); t.N = 1 } // race
func makesUser() { t := &T{}; f := func() func() { ch <- t; return func() { t.N = 1 } }(); f() } // race
func param() { t := &T{}; func(u *T) { ch <- u }(t); t.N = 1 } // race
`)
}

// TestInlinedFlowKeepsQuiet: ordinary uses of a literal called in place, and of loops over functions, have no
// finding.
func TestInlinedFlowKeepsQuiet(t *testing.T) {
	t.Parallel()
	raceLines(t, flowPrelude+`
func last() { t := &T{}; func() { ch <- t }() }
func lastNamed() { t := &T{}; f := func() { ch <- t }; f() }
func deferBefore() { t := &T{}; func() { defer use(t); t.N++ }(); ch <- t }
func deferLitBefore() { t := &T{}; func() { defer func() { t.N++ }(); t.N++ }(); ch <- t }
func deferEachRound() { for range seq { t := &T{}; if func() bool { defer func() { t.N++ }(); return cond() }() { return }; ch <- t } }
func newEachRound() { for { t := &T{}; if func() bool { t.N++; return cond() }() { ch <- t; continue }; return } }
func newSentEachRound() { for i := range 3 { t := &T{N: i}; func() { ch <- t }() } }
func argEachRound() { for i := range 3 { t := &T{N: i}; func(u *T) { u.N++; _ = i }(t); ch <- t } }
func resultEachRound() { x := 1; for range 3 { t := func() *T { return &T{N: x} }(); ch <- t } }
func leaves() { t := &T{}; for i := range seq { if i == 1 { ch <- t; return } }; t.N = 1 }
func leavesLabelled() { t := &T{}; outer: for i := range seq { for k := range seq { if k > i { ch <- t; break outer }; t.N++ } } }
func branches() { t := &T{}; if cond() { func() { ch <- t }() } else { t.N = 1 } }
func selectBranches() { t := &T{}; func() { select { case ch <- t: return; default: }; t.N = 1 }() }
func joinsInside() { t := &T{}; func() { var wg sync.WaitGroup; wg.Go(func() { t.N++ }); wg.Wait() }(); t.N++ }
func joinsInBody() { t := &T{}; for range seq { var wg sync.WaitGroup; wg.Go(func() { t.N++ }); wg.Wait() } }
func joinInside() { t := &T{}; done := make(chan struct{}); go func() { t.N++; close(done) }(); func() { <-done; t.N++ }() }
func beforeBarrier() { t := &T{}; start := make(chan struct{}); go func() { <-start; t.N++ }(); func() { t.N = 2 }(); close(start) }
func unlockNoRecoverSend() { var mu sync.Mutex; c := make(chan int); t := &T{}; func() { mu.Lock(); defer mu.Unlock(); ch <- t; for { c <- 0 } }(); t.N = 1 }
func unlockNoRecoverDeref(p *int) { var mu sync.Mutex; t := &T{}; func() { mu.Lock(); defer mu.Unlock(); ch <- t; for { _ = *p } }(); t.N = 1 }
func unlockNoRecoverPanic() { var mu sync.Mutex; t := &T{}; func() { mu.Lock(); defer mu.Unlock(); ch <- t; panic("x") }(); t.N = 1 }
`)
}

// TestInlinedGuardedStore: a value stored in guarded memory is used under the same mutex, though the literal
// and the function around it reach the mutex by paths of their own.
func TestInlinedGuardedStore(t *testing.T) {
	t.Parallel()
	raceLines(t, `package p

import "sync"

type T struct{ N int }
type G struct {
	mu sync.Mutex
	//gosree:guarded_by mu
	m map[string]*T
}

func seq(yield func(int) bool) { for i := 0; i < 3; i++ { if !yield(i) { return } } }

func (g *G) inside() { func() { g.mu.Lock(); defer g.mu.Unlock(); t := &T{}; g.m["a"] = t; t.N++ }() }
func (g *G) held() { g.mu.Lock(); defer g.mu.Unlock(); for i := range seq { t := &T{N: i}; g.m["a"] = t; t.N++ } }
func (g *G) again() { t := &T{}; func() { g.mu.Lock(); defer g.mu.Unlock(); g.m["a"] = t }(); g.mu.Lock(); t.N++; g.mu.Unlock() }
func (g *G) unlocked() { func() { t := &T{}; g.mu.Lock(); g.m["a"] = t; g.mu.Unlock(); t.N++ }() } // race
`)
}

// TestInlinedAccessAfterDone: a goroutine that calls a literal after it has signalled is still using what the literal
// captured, so the wait for the signal does not end the move.
func TestInlinedAccessAfterDone(t *testing.T) {
	t.Parallel()
	const src = `package p

import "sync"

type T struct{ N int }

func use(t *T) { t.N++ }
func seq(yield func(int) bool) { for i := range 3 { if !yield(i) { return } } }
func named() int { x := 0; var wg sync.WaitGroup; wg.Add(1); go func() { set := func() { x = 1 }; wg.Done(); set() }(); wg.Wait(); return x } // race
func inPlace() int { x := 0; d := make(chan int); go func() { close(d); func() { x = 1 }() }(); <-d; return x } // race
func body() int { x := 0; d := make(chan int); go func() { close(d); for range seq { x = 1 } }(); <-d; return x } // race
func bodyDefers() int { x := &T{}; d := make(chan int); go func() { for range seq { defer use(x) }; close(d) }(); <-d; return x.N } // race
func before() int { x := 0; d := make(chan int); go func() { set := func() { x = 1 }; set(); close(d) }(); <-d; return x }
func bodyBefore() int { x := 0; d := make(chan int); go func() { defer close(d); for range seq { x = 1 } }(); <-d; return x }
func defersBefore() int { x := &T{}; d := make(chan int); go func() { func() { defer use(x) }(); close(d) }(); <-d; return x.N }
`
	raceLines(t, src)
}

// TestStartBarrierLateUses: a call deferred, or a goroutine started, before the barrier that a goroutine waits at is
// released may run after it. A deferred one does not if every return after the release waits for the goroutine.
func TestStartBarrierLateUses(t *testing.T) {
	t.Parallel()
	const src = `package p

import "sync"

type T struct{ N int }

func use(t *T) { t.N++ }
func seq(yield func(int) bool) { for i := range 3 { if !yield(i) { return } } }
func defers() { t := &T{}; e := make(chan int); go func() { <-e; t.N = 1 }(); defer use(t); close(e) } // race
func defersLiteral() { t := &T{}; e := make(chan int); go func() { <-e; t.N = 1 }(); defer func() { t.N++ }(); close(e) } // race
func writesInLiteral() { t := &T{}; e := make(chan int); go func() { <-e; func() { t.N = 1 }() }(); defer use(t); close(e) } // race
func defersInBody() { t := &T{}; e := make(chan int); go func() { <-e; t.N = 1 }(); for range seq { defer use(t) }; close(e) } // race
func spawns() { t := &T{}; e := make(chan int); go func() { <-e; t.N = 1 }(); go use(t); close(e) } // race
func mayNotWait(c bool) { t := &T{}; e, d := make(chan int), make(chan int); go func() { <-e; t.N = 1; close(d) }(); defer use(t); close(e); if c { return }; <-d } // race
func waits() { var wg sync.WaitGroup; t := &T{}; e := make(chan int); wg.Go(func() { <-e; t.N = 1 }); defer use(t); t.N++; close(e); wg.Wait() }
func literalDefers() { t := &T{}; e := make(chan int); go func() { <-e; t.N = 1 }(); func() { defer use(t) }(); close(e) }
func copies() { t := &T{}; e := make(chan int); go func() { <-e; t.N = 1 }(); defer print(t.N); close(e) }
`
	raceLines(t, src)
}
