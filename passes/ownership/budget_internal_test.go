package ownership

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

func collectBudgets(t *testing.T) func() BudgetMetrics {
	t.Helper()
	var (
		mu    sync.Mutex
		total BudgetMetrics
	)
	stop := ObserveBudgets(func(_ string, m BudgetMetrics) {
		mu.Lock()
		total.UseAfterStepCuts += m.UseAfterStepCuts
		total.RegionNodeCuts += m.RegionNodeCuts
		total.SummaryIterCuts += m.SummaryIterCuts
		if m.MaxUseAfterSteps > total.MaxUseAfterSteps {
			total.MaxUseAfterSteps = m.MaxUseAfterSteps
		}
		if m.MaxRegionNodes > total.MaxRegionNodes {
			total.MaxRegionNodes = m.MaxRegionNodes
		}
		if m.MaxSummaryIters > total.MaxSummaryIters {
			total.MaxSummaryIters = m.MaxSummaryIters
		}
		mu.Unlock()
	})
	t.Cleanup(stop)
	return func() BudgetMetrics {
		mu.Lock()
		defer mu.Unlock()
		return total
	}
}

func TestUseAfterStepBudgetCutsSoundly(t *testing.T) {
	// A clean transfer followed by several basic blocks (a branch diamond chain) and a later
	// unrelated block. Under the default budget the BFS finishes and sees no use of j after send.
	// With useAfterStepBudget lowered to 2, the BFS stops early and soundly reports
	// SAFE003-incomplete at the transfer.
	makeSrc := func(want string) string {
		return `package caps

type box struct{ n int }

func clean(ch chan *box, cond []bool) {
	j := &box{}
	ch <- j` + want + `
	x := 0
	if cond[0] {
		x++
	} else {
		x--
	}
	if cond[1] {
		x += 2
	} else {
		x -= 2
	}
	if cond[2] {
		x += 3
	} else {
		x -= 3
	}
	_ = x
	if false {
		// Keeps a reachable referrer for j in an unreachable-or-late block so hasReachableReferrer
		// triggers the BFS walk across the diamond blocks above.
		_ = j.n
	}
}

func hatched(ch chan *box, cond []bool) {
	j := &box{}
	//gosree:unsafe(SAFE003) intentional hatch on budgeted transfer
	ch <- j
	x := 0
	if cond[0] {
		x++
	} else {
		x--
	}
	if cond[1] {
		x += 2
	} else {
		x -= 2
	}
	_ = x
	if cond[2] {
		_ = j.n
	}
}
`
	}

	t.Run("default budget clean", func(t *testing.T) {
		get := collectBudgets(t)
		// Under default budget, clean has a reachable use inside `if false` (SSA still has a block
		// or constant-folds it); let's use a live condition only in the lowered-budget test below.
		analyse(t, `package caps

type box struct{ n int }

func clean(ch chan *box, cond []bool) {
	j := &box{}
	ch <- j
	x := 0
	if cond[0] {
		x++
	} else {
		x--
	}
	if cond[1] {
		x += 2
	} else {
		x -= 2
	}
	_ = x
}
`)
		m := get()
		if m.TotalCuts() != 0 {
			t.Fatalf("expected 0 budget cuts under default budget, got %+v", m)
		}
	})

	t.Run("lowered budget reports SAFE003-incomplete", func(t *testing.T) {
		lower(t, &useAfterStepBudget, 2)
		get := collectBudgets(t)
		// Use a real runtime branch so SSA keeps the late use of j behind multiple blocks;
		// the BFS hits the 2-step cap before reaching the use and reports SAFE003-incomplete.
		src := strings.Replace(makeSrc(` // want "SAFE003: .*use-after-transfer walk for this function reached its 2-step budget"`), "if false {", "if cond[3] {", 1)
		analyse(t, src)
		m := get()
		if m.UseAfterStepCuts == 0 {
			t.Fatalf("expected UseAfterStepCuts > 0, got %+v", m)
		}
	})

	t.Run("zero budget cuts immediately without panic", func(t *testing.T) {
		lower(t, &useAfterStepBudget, 0)
		get := collectBudgets(t)
		analyse(t, `package caps

type box struct{ n int }

func f(ch chan *box) {
	j := &box{}
	ch <- j // want "SAFE003: .*reached its 0-step budget"
}
`)
		m := get()
		if m.UseAfterStepCuts != 1 {
			t.Fatalf("expected 1 UseAfterStepCuts, got %+v", m)
		}
	})
}

func TestRegionNodeBudgetCutsSoundly(t *testing.T) {
	makeChain := func(want string) string {
		var b strings.Builder
		b.WriteString("package caps\n\ntype node struct{ next *node; v int }\n\nfunc sendChain(ch chan *node) {\n\ta0 := &node{}\n")
		for i := 1; i <= 6; i++ {
			fmt.Fprintf(&b, "\ta%d := &node{next: a%d}\n", i, i-1)
		}
		fmt.Fprintf(&b, "\tch <- a6%s\n}\n", want)
		b.WriteString("\nfunc hatchedChain(ch chan *node) {\n\ta0 := &node{}\n")
		for i := 1; i <= 6; i++ {
			fmt.Fprintf(&b, "\ta%d := &node{next: a%d}\n", i, i-1)
		}
		b.WriteString("\t//gosree:unsafe(SAFE002) intentional hatch on large region\n\tch <- a6\n}\n")
		return b.String()
	}

	t.Run("default budget clean", func(t *testing.T) {
		get := collectBudgets(t)
		analyse(t, makeChain(""))
		m := get()
		if m.RegionNodeCuts != 0 {
			t.Fatalf("expected 0 RegionNodeCuts under default budget, got %+v", m)
		}
		if m.MaxRegionNodes < 7 {
			t.Fatalf("expected MaxRegionNodes >= 7, got %d", m.MaxRegionNodes)
		}
	})

	t.Run("lowered budget reports SAFE002-incomplete and flags transfer", func(t *testing.T) {
		lower(t, &regionNodeBudget, 3)
		get := collectBudgets(t)
		dir, cleanup, err := analysistest.WriteFiles(map[string]string{
			"caps/caps.go": makeChain(` // want "SAFE002: .*alias region has .* nodes \\(exceeding budget 3\\)"`),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		res := analysistest.Run(t, dir, Analyzer, "caps")
		stats := res[0].Result.(*Stats)
		if stats.FlaggedTransfers != 2 {
			t.Fatalf("expected both transfers flagged, got FlaggedTransfers=%d", stats.FlaggedTransfers)
		}
		if stats.SuppressedTransfers != 1 {
			t.Fatalf("expected 1 suppressed transfer, got SuppressedTransfers=%d", stats.SuppressedTransfers)
		}
		m := get()
		if m.RegionNodeCuts != 2 {
			t.Fatalf("expected 2 RegionNodeCuts, got %+v", m)
		}
	})

	t.Run("zero budget cuts immediately without panic", func(t *testing.T) {
		lower(t, &regionNodeBudget, 0)
		get := collectBudgets(t)
		analyse(t, `package caps

type box struct{ n int }

func f(ch chan *box) {
	j := &box{}
	ch <- j // want "SAFE002: .*exceeding budget 0"
}
`)
		m := get()
		if m.RegionNodeCuts != 1 {
			t.Fatalf("expected 1 RegionNodeCuts, got %+v", m)
		}
	})
}

func TestSummaryIterBudgetWidensToPessimistic(t *testing.T) {
	// Mutually recursive functions a -> b -> a where a links its two parameters on a second
	// pass (a swaps arguments into b, b returns its first parameter). With enough iterations,
	// neither function leaks its parameters, so caller's send of x is clean.
	// When summaryIterBudget is lowered to 1, the re-queued function widens to pessimistic,
	// so caller soundly sees the parameter as potentially retained (SAFE004 / SAFE002).
	makeSrc := func(want string) string {
		return `package caps

type box struct{ n int }

func f1(a, b *box, k int) *box {
	if k <= 0 {
		return a
	}
	return f2(b, a, k-1)
}

func f2(a, b *box, k int) *box {
	if k <= 0 {
		return a
	}
	return f1(b, a, k-1)
}

func caller(ch chan *box) {
	x := &box{}
	y := &box{}
	_ = f1(x, y, 2)
	ch <- x` + want + `
}
`
	}

	t.Run("default budget clean", func(t *testing.T) {
		get := collectBudgets(t)
		analyse(t, makeSrc(""))
		m := get()
		if m.SummaryIterCuts != 0 {
			t.Fatalf("expected 0 SummaryIterCuts under default budget, got %+v", m)
		}
		if m.MaxSummaryIters < 2 {
			t.Fatalf("expected mutually recursive functions to take >= 2 summary iterations, got %d", m.MaxSummaryIters)
		}
	})

	t.Run("lowered budget widens to pessimistic", func(t *testing.T) {
		lower(t, &summaryIterBudget, 1)
		get := collectBudgets(t)
		analyse(t, makeSrc(` // want "SAFE004: .*escapes: passed to caps\\.f1.*summary unavailable"`))
		m := get()
		if m.SummaryIterCuts == 0 {
			t.Fatalf("expected SummaryIterCuts > 0, got %+v", m)
		}
	})

	t.Run("zero budget widens immediately without panic", func(t *testing.T) {
		lower(t, &summaryIterBudget, 0)
		get := collectBudgets(t)
		analyse(t, `package caps

type box struct{ n int }

func id(x *box) *box { return x }

func caller(ch chan *box) {
	x := &box{}
	_ = id(x)
	ch <- x // want "SAFE004: .*escapes: passed to caps\\.id.*summary unavailable"
}
`)
		m := get()
		if m.SummaryIterCuts == 0 {
			t.Fatalf("expected SummaryIterCuts > 0, got %+v", m)
		}
	})
}
