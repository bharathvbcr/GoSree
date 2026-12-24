package ownership_test

import (
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestRangeBodyRunsPerElement: a goroutine started in a range-over-func body is started again for the
// next element, so what it writes races with its own earlier copy, unless the body leaves the loop,
// makes the value itself, or waits. The enclosing function has no access after the loop to report.
func TestRangeBodyRunsPerElement(t *testing.T) {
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
func immediate() { t := &T{}; func() { var wg sync.WaitGroup; wg.Go(func() { t.N++ }); wg.Wait() }(); t.N++ }
`
	var want []string
	for i, l := range strings.Split(src, "\n") {
		if strings.HasSuffix(l, "// race") {
			want = append(want, strconv.Itoa(i+1))
		}
	}
	var got []string
	for _, cat := range []string{"SAFE002", "SAFE003", "SAFE004"} {
		for _, d := range advDiagLines(t, src, cat) {
			line, _, _ := strings.Cut(d, ":")
			got = append(got, line)
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if got = slices.Compact(got); !slices.Equal(got, want) {
		t.Errorf("reported lines %v, want %v", got, want)
	}
}
