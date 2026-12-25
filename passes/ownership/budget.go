package ownership

import (
	"go/types"
	"sync"
)

// Walk and fixpoint budgets for ownership transfer checking and summary computation.
// Every budget is a package variable so tests can lower it deterministically; hitting any
// budget widens soundly to a conservative fallback (pessimistic summary or incomplete-cut
// diagnostic) and never silently passes unchecked code.
var (
	// useAfterStepBudget caps cumulative CFG block visits across useAfterForGraph walks
	// within a single function. Exceeding it stops the walk and reports UseAfterCut
	// (SAFE003-incomplete) at the transfer.
	useAfterStepBudget = 8192

	// regionNodeBudget caps the number of Steensgaard equivalence-class nodes in a single
	// transfer's alias region in checkTransfer. Exceeding it skips exhaustive per-value CFG
	// walks and reports TransferCut (SAFE002-incomplete) at the transfer.
	regionNodeBudget = 256

	// summaryIterBudget caps how many times a single function may be re-summarised in
	// computeSummaries' fixpoint worklist. Exceeding it widens st.sums[fn] directly to
	// pessimistic so the worklist terminates soundly.
	summaryIterBudget = 16
)

// BudgetMetrics records per-package walk-budget exhaustion counts and high-water marks.
// It is exposed through ObserveBudgets so stress tests and benchmarks can distinguish
// true linear scaling from budget-capped widening without changing Stats.
type BudgetMetrics struct {
	UseAfterStepCuts int
	RegionNodeCuts   int
	SummaryIterCuts  int

	MaxUseAfterSteps int
	MaxRegionNodes   int
	MaxSummaryIters  int
}

// TotalCuts returns the total number of budget cuts recorded for a package.
func (m BudgetMetrics) TotalCuts() int {
	return m.UseAfterStepCuts + m.RegionNodeCuts + m.SummaryIterCuts
}

var (
	observeBudgetsMu sync.RWMutex
	observeBudgets   func(pkgPath string, m BudgetMetrics)
)

// ObserveBudgets registers a callback that receives each package's BudgetMetrics when
// the ownership analyzer finishes that package. It returns a function that restores the
// previous observer. Tests that use it should not run in parallel with other tests that
// also call ObserveBudgets.
func ObserveBudgets(f func(pkgPath string, m BudgetMetrics)) (stop func()) {
	observeBudgetsMu.Lock()
	prev := observeBudgets
	observeBudgets = f
	observeBudgetsMu.Unlock()
	return func() {
		observeBudgetsMu.Lock()
		observeBudgets = prev
		observeBudgetsMu.Unlock()
	}
}

func emitBudgetMetrics(pkg *types.Package, m BudgetMetrics) {
	observeBudgetsMu.RLock()
	fn := observeBudgets
	observeBudgetsMu.RUnlock()
	if fn != nil && pkg != nil {
		fn(pkg.Path(), m)
	}
}

func (st *state) recordUseAfterSteps(steps int) {
	if steps > st.budgets.MaxUseAfterSteps {
		st.budgets.MaxUseAfterSteps = steps
	}
}

func (st *state) recordRegionNodes(nodes int) {
	if nodes > st.budgets.MaxRegionNodes {
		st.budgets.MaxRegionNodes = nodes
	}
}

func (st *state) recordSummaryIters(iters int) {
	if iters > st.budgets.MaxSummaryIters {
		st.budgets.MaxSummaryIters = iters
	}
}
