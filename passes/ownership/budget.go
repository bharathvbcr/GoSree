package ownership

import (
	"go/types"
	"sync"
)

// Budgets for the use-after-transfer walks and the summary fixpoint. They are variables so tests can
// lower them. Reaching one is always a finding: what was not checked is never passed as clean.
// The largest counts seen on the standard library with its tests are 2,803 steps (net/http) and 6
// rounds (go/parser, go/types).
var (
	// useAfterStepBudget caps the CFG block visits of all useAfterForGraph walks in one function.
	// A transfer whose walk it ends is reported (UseAfterCut). A step is cheap (millions a
	// second with small blocks), and a clean function with 150 loops that each send a new value
	// takes 113,000 of them, so the limit is about a second's work and not a few milliseconds'.
	useAfterStepBudget = 1 << 22

	// summaryIterBudget caps how often one function is summarised in computeSummaries' fixpoint.
	// A function that needs more gets the pessimistic summary and is reported (TransferCut).
	summaryIterBudget = 128
)

// BudgetMetrics records per-package walk-budget exhaustion counts and high-water marks.
// It is exposed through ObserveBudgets so stress tests and benchmarks can distinguish
// true linear scaling from budget-capped widening without changing Stats.
type BudgetMetrics struct {
	UseAfterStepCuts int
	SummaryIterCuts  int

	MaxUseAfterSteps int
	MaxSummaryIters  int
}

// TotalCuts returns the total number of budget cuts recorded for a package.
func (m BudgetMetrics) TotalCuts() int {
	return m.UseAfterStepCuts + m.SummaryIterCuts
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

func (st *state) recordSummaryIters(iters int) {
	if iters > st.budgets.MaxSummaryIters {
		st.budgets.MaxSummaryIters = iters
	}
}
