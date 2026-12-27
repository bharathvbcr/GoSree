package ownership_test

import "testing"

// TestRangeBodyRunsPerElement: a goroutine started in a range-over-func body is started again for the
// next element, so what it writes races with its own earlier copy, unless the body leaves the loop,
// makes the value itself, or waits. The enclosing function has no access after the loop to report. A literal
// called in place that starts a goroutine is alike: what runs beside the goroutine is in the literal.
func TestRangeBodyRunsPerElement(t *testing.T) {
	t.Parallel()
	const src = `package p

import (
	"slices"
	"sync"
)

type T struct{ N int }

func use(t *T) { t.N++ }
func again() { t := &T{}; for range slices.Values([]int{1, 2}) { go func() { t.N++ }() } } // race
func againWG() { t := &T{}; var wg sync.WaitGroup; for range slices.Values([]int{1, 2}) { wg.Go(func() { t.N++ }) }; wg.Wait() } // race
func nested() { t := &T{}; for range slices.Values([]int{1, 2}) { for range slices.Values([]int{1, 2}) { go use(t) } } } // race
func readOnly() { t := &T{}; for range slices.Values([]int{1, 2}) { go func() { _ = t.N }() } }
func breaks() { t := &T{}; for range slices.Values([]int{1, 2}) { go func() { t.N++ }(); break } }
func returns() int { t := &T{}; for range slices.Values([]int{1, 2}) { go use(t); return 1 }; return t.N }
func inner() { for range slices.Values([]int{1, 2}) { t := &T{}; go func() { t.N++ }() } }
func joins() { t := &T{}; for range slices.Values([]int{1, 2}) { var wg sync.WaitGroup; wg.Go(func() { t.N++ }); wg.Wait() } }
func inLiteral() { t := &T{}; func() { for range slices.Values([]int{1, 2}) { go func() { t.N++ }() } }() } // race
func inLiteralPlain() { t := &T{}; func() { for range 2 { go func() { t.N++ }() } }() } // race
func inBodyLiteral() { t := &T{}; for range slices.Values([]int{1, 2}) { func() { go func() { t.N++ }() }() } } // race
func afterInLiteral() { t := &T{}; func() { go func() { t.N++ }(); t.N = 1 }() } // race
func readInLiteral() { t := &T{}; func() { go func() { _ = t.N }(); t.N = 1 }() } // race
func fieldInLiteral() { s := T{}; func() { go func() { _ = s.N }(); s.N = 1 }() } // race
func fieldAfterLiteral() { s := T{}; func() { go func() { _ = s.N }() }(); s.N = 1 } // race
func fieldBodyWrites() { s := T{}; for range slices.Values([]int{1, 2}) { go func() { _ = s.N }(); s.N = 1 } } // race
func fieldLiteralBetween() { s := T{}; go func() { _ = s.N }(); func() { s.N = 1 }() } // race
func fieldTwoLiterals() { s := T{}; func() { go func() { _ = s.N }() }(); func() { s.N = 1 }() } // race
func fieldBefore() { s := T{}; func() { s.N = 1; go func() { _ = s.N }() }() }
func onceInLiteral() { t := &T{}; func() { go func() { t.N++ }() }() }
func immediate() { t := &T{}; func() { var wg sync.WaitGroup; wg.Go(func() { t.N++ }); wg.Wait() }(); t.N++ }
`
	raceLines(t, src)
}

// TestInlinedInLoopKeepsOrder: a literal called in a loop makes what it moves anew in each round. A defer or an
// escape that comes before the move is not after it because the next call comes round to it.
func TestInlinedInLoopKeepsOrder(t *testing.T) {
	t.Parallel()
	const src = `package p

import "sync"

type T struct{ N int }
type C interface{ Put(*T) }

var ch = make(chan *T, 9)
var m sync.Map

func use(t *T) { t.N++ }
func seq(yield func(int) bool) { for i := range 3 { if !yield(i) { return } } }
func named() { f := func() { c := &T{}; defer use(c); go use(c) }; for range 3 { f() } } // race
func inPlace() { for range 3 { func() { c := &T{}; defer use(c); go func() { use(c) }() }() } } // race
func body() { for range seq { c := &T{}; defer use(c); go func() { use(c) }() } } // race
func bodyInLoop() { for range 3 { for range seq { c := &T{}; defer use(c); go func() { use(c) }() } } } // race
func inner() { for range 3 { func() { c := &T{}; defer use(c); func() { go use(c) }() }() } } // race
func escapes(i C) { for range 3 { func() { c := &T{}; i.Put(c); ch <- c }() } } // race
func onlyDefers() { for range 3 { func() { c := &T{}; defer use(c); c.N = 1 }() } }
func sentLater() { t := &T{}; for range 3 { func() { defer use(t) }() }; ch <- t }
func stores() { for range 3 { func() { c := &T{}; v, _ := m.LoadOrStore(1, c); _ = v }() } }
`
	raceLines(t, src)
}
