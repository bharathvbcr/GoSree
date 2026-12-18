package ownership

import (
	"go/types"
	"sync"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/wholeprog"
)

var (
	wholeProgMu  sync.RWMutex
	wholeProgMap = map[*types.Package]*wholeprog.Program{}
)

// RegisterWholeProgram attaches a closed-world whole-program VTA context to the given packages
// before running ownership.Analyzer (e.g. via go/analysis/checker.Analyze). The returned cleanup
// function removes the registration and should be deferred by the caller.
func RegisterWholeProgram(pkgs []*types.Package, wp *wholeprog.Program) func() {
	if wp == nil || len(pkgs) == 0 {
		return func() {}
	}
	wholeProgMu.Lock()
	for _, p := range pkgs {
		if p != nil {
			wholeProgMap[p] = wp
		}
	}
	wholeProgMu.Unlock()
	return func() {
		wholeProgMu.Lock()
		for _, p := range pkgs {
			if p != nil && wholeProgMap[p] == wp {
				delete(wholeProgMap, p)
			}
		}
		wholeProgMu.Unlock()
	}
}

func lookupWholeProgram(pkg *types.Package) *wholeprog.Program {
	if pkg == nil {
		return nil
	}
	wholeProgMu.RLock()
	wp := wholeProgMap[pkg]
	wholeProgMu.RUnlock()
	return wp
}

// isWholeProgVerifiedLockedWrite reports whether a write to addr at ins in fn is protected by a
// whole-program verified mutex lock.
func (st *state) isWholeProgVerifiedLockedWrite(fn *ssa.Function, ins ssa.Instruction, addr ssa.Value) bool {
	if st.wp == nil {
		return false
	}
	return st.wp.IsVerifiedLockedWrite(fn, ins, addr)
}

// wholeProgTargetWrites reports whether concrete VTA target callee performs an unguarded write
// reachable from parameter paramIdx.
func (st *state) wholeProgTargetWrites(callee *ssa.Function, paramIdx int) bool {
	if st.wp == nil {
		return true
	}
	wf := st.wp.CheckTargetWrites(callee, paramIdx)
	return wf.Written || wf.Cut
}
