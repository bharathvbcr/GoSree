package ownership

import (
	"fmt"
	"strings"
	"sync"
	"testing"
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
		total.SummaryIterCuts += m.SummaryIterCuts
		if m.MaxUseAfterSteps > total.MaxUseAfterSteps {
			total.MaxUseAfterSteps = m.MaxUseAfterSteps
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
	// A transfer followed by a chain of branches with a use of j behind them. With the budget
	// lowered to 2 the walk ends before the use and says so at the transfer.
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
	if cond[3] {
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
		analyse(t, makeSrc(` // want "SAFE003: .*use-after-transfer walk for this function reached its 2-step budget"`))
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

func f(ch chan *box, c bool) {
	j := &box{}
	ch <- j // want "SAFE003: .*reached its 0-step budget"
	if c {
		j.n = 1
	}
}

// Nothing can use k after the send, which needs no walk: no budget is involved.
func noUse(ch chan *box) {
	k := &box{}
	ch <- k
}
`)
		m := get()
		if m.UseAfterStepCuts != 1 {
			t.Fatalf("expected 1 UseAfterStepCuts, got %+v", m)
		}
	})

	t.Run("a cut keeps what does not need the rest of the walk", func(t *testing.T) {
		lower(t, &useAfterStepBudget, 2)
		get := collectBudgets(t)
		analyse(t, `package caps

type box struct{ n int }

func touch(b *box) { b.n++ }

// The use behind the receive is in the second block walked; the walk ends in the third.
func synced(ch chan *box, done chan int, c bool) int {
	j := &box{}
	ch <- j // want "SAFE003: .*reached its 2-step budget"
	<-done
	if c {
		j.n = 1 // want "SAFE003: .*used after it was"
		return 1
	}
	return j.n
}

// The deferred call is found without walking.
func deferred(ch chan *box, c, d bool) {
	j := &box{}
	defer touch(j) // want "SAFE003: this deferred call uses"
	ch <- j        // want "SAFE003: .*reached its 2-step budget"
	if c {
		println()
	}
	if d {
		_ = j.n
	}
}
`)
		if m := get(); m.UseAfterStepCuts != 2 {
			t.Fatalf("expected 2 UseAfterStepCuts, got %+v", m)
		}
	})
}

// A value with very many aliases is checked like any other: the send of a clean one is not reported,
// and a use after the send is reported where it is.
func TestLargeRegionIsChecked(t *testing.T) {
	var b strings.Builder
	b.WriteString("package caps\n\ntype node struct{ next *node; v int }\n")
	for _, f := range []struct{ name, after string }{
		{"clean", ""},
		{"used", "\ta7.v = 1 // want \"SAFE003: .*used after it was\"\n"},
	} {
		fmt.Fprintf(&b, "\nfunc %s(ch chan *node) {\n\ta0 := &node{}\n", f.name)
		for i := 1; i <= 600; i++ {
			fmt.Fprintf(&b, "\ta%d := &node{next: a%d}\n", i, i-1)
		}
		fmt.Fprintf(&b, "\tch <- a600\n%s}\n", f.after)
	}
	get := collectBudgets(t)
	analyse(t, b.String())
	if m := get(); m.TotalCuts() != 0 {
		t.Fatalf("expected no budget cuts, got %+v", m)
	}
}

// A long function of ordinary loops, as a generator writes one, stays within the step budget.
func TestManyLoopsStayWithinStepBudget(t *testing.T) {
	var b strings.Builder
	b.WriteString("package caps\n\ntype box struct{ n int }\n\nfunc f(ch chan *box, c []bool) {\n")
	for i := range 150 {
		fmt.Fprintf(&b, "\tfor k := range c {\n\t\tj%[1]d := &box{n: k}\n\t\tif c[k] {\n\t\t\tj%[1]d.n++\n\t\t}\n\t\tch <- j%[1]d\n\t}\n", i)
	}
	b.WriteString("}\n")
	get := collectBudgets(t)
	analyse(t, b.String())
	if m := get(); m.TotalCuts() != 0 || m.MaxUseAfterSteps < 100_000 {
		t.Fatalf("expected no budget cuts and at least 100000 steps, got %+v", m)
	}
}

func TestSummaryIterBudgetWidensToPessimistic(t *testing.T) {
	// f1 and f2 call each other, so the first is summarised again once the second is known. Neither
	// keeps its parameters, so the caller's send is clean. With one round allowed, each
	// function that needs a second gets the pessimistic summary, which is reported at the
	// function, and the caller's send is reported too.
	makeSrc := func(want, wantFn string) string {
		return `package caps

type box struct{ n int }

func f1(a, b *box, k int) *box {` + fmt.Sprintf(wantFn, "f1") + `
	if k <= 0 {
		return a
	}
	return f2(b, a, k-1)
}

func f2(a, b *box, k int) *box {` + fmt.Sprintf(wantFn, "f2") + `
	if k <= 0 {
		return a
	}
	return f1(b, a, k-1)
}

func caller(ch chan *box) {` + fmt.Sprintf(wantFn, "caller") + `
	x := &box{}
	y := &box{}
	_ = f1(x, y, 2)
	ch <- x` + want + `
}
`
	}

	t.Run("default budget clean", func(t *testing.T) {
		get := collectBudgets(t)
		analyse(t, makeSrc("", "%.0s"))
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
		analyse(t, makeSrc(` // want "SAFE004: .*escapes: passed to caps\\.f1.*summary unavailable"`,
			` // want "SAFE002: what caps\\.%s does with its arguments did not settle in 1 rounds"`))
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

func id(x *box) *box { return x } // want "SAFE002: what caps\\.id does with its arguments did not settle in 0 rounds"

func caller(ch chan *box) { // want "SAFE002: what caps\\.caller does"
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
