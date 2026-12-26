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
