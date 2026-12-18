package concurrentcontracts

import (
	"go/constant"
	"go/token"
	"go/types"

	"golang.org/x/tools/go/ssa"
)

// heldMutexes computes, for each instruction in fn, whether any sync.Mutex or
// sync.RWMutex write lock is definitely held at that instruction. This is a
// lightweight intraprocedural forward must-analysis used to suppress false
// positives on mutex-guarded fields of loaded/published structs without
// requiring source annotations.
func heldMutexes(fn *ssa.Function) map[ssa.Instruction]bool {
	if fn == nil || len(fn.Blocks) == 0 {
		return nil
	}
	// Fast path: check if fn contains any Lock or TryLock call at all.
	hasLock := false
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			if isLockAcquire(ins) || isTryLockAcquire(ins) {
				hasLock = true
				break
			}
		}
		if hasLock {
			break
		}
	}
	if !hasLock {
		return nil
	}

	// Track lock depth per basic block entry/exit as a conservative must-set:
	// a mutex is considered held at block entry only if held on every predecessor.
	// Using a simple boolean "any lock held" with per-block fixpoint is fast and
	// sufficient for suppressing guarded field mutations inside Lock/Unlock pairs.
	n := len(fn.Blocks)
	in := make([]bool, n)
	out := make([]bool, n)
	visited := make([]bool, n)

	// Entry block starts with no lock held.
	visited[0] = true

	changed := true
	for changed {
		changed = false
		for _, b := range fn.Blocks {
			idx := b.Index
			if idx > 0 {
				if len(b.Preds) == 0 {
					continue
				}
				allPreds := true
				anyVisited := false
				for _, pred := range b.Preds {
					if !visited[pred.Index] {
						continue
					}
					anyVisited = true
					predOut := out[pred.Index]
					if !predOut && tryLockEdgeHolds(pred, b) {
						predOut = true
					}
					if !predOut {
						allPreds = false
						break
					}
				}
				if !anyVisited {
					continue
				}
				if !visited[idx] || in[idx] != allPreds {
					in[idx] = allPreds
					visited[idx] = true
					changed = true
				}
			}
			cur := in[idx]
			for _, ins := range b.Instrs {
				if isLockAcquire(ins) {
					cur = true
				} else if isLockRelease(ins) {
					cur = false
				}
			}
			if out[idx] != cur {
				out[idx] = cur
				changed = true
			}
		}
	}

	held := make(map[ssa.Instruction]bool)
	for _, b := range fn.Blocks {
		if !visited[b.Index] {
			continue
		}
		cur := in[b.Index]
		for _, ins := range b.Instrs {
			if cur {
				held[ins] = true
			}
			if isLockAcquire(ins) {
				cur = true
			} else if isLockRelease(ins) {
				cur = false
			}
		}
	}
	return held
}

func staticCalleeFullName(cc *ssa.CallCommon) string {
	if cc == nil || cc.IsInvoke() {
		return ""
	}
	callee := cc.StaticCallee()
	if callee == nil {
		return ""
	}
	if o := callee.Origin(); o != nil {
		callee = o
	}
	obj, ok := callee.Object().(*types.Func)
	if !ok {
		return ""
	}
	return obj.Origin().FullName()
}

func isLockAcquire(ins ssa.Instruction) bool {
	c, ok := ins.(*ssa.Call)
	if !ok {
		return false
	}
	switch staticCalleeFullName(c.Common()) {
	case "(*sync.Mutex).Lock", "(*sync.RWMutex).Lock":
		return true
	}
	return false
}

func isTryLockAcquire(ins ssa.Instruction) bool {
	c, ok := ins.(*ssa.Call)
	if !ok {
		return false
	}
	switch staticCalleeFullName(c.Common()) {
	case "(*sync.Mutex).TryLock", "(*sync.RWMutex).TryLock":
		return true
	}
	return false
}

func isLockRelease(ins ssa.Instruction) bool {
	c, ok := ins.(*ssa.Call)
	if !ok {
		return false
	}
	switch staticCalleeFullName(c.Common()) {
	case "(*sync.Mutex).Unlock", "(*sync.RWMutex).Unlock":
		return true
	}
	return false
}

func tryLockEdgeHolds(pred, succ *ssa.BasicBlock) bool {
	if len(pred.Instrs) == 0 || len(pred.Succs) != 2 {
		return false
	}
	iff, ok := pred.Instrs[len(pred.Instrs)-1].(*ssa.If)
	if !ok {
		return false
	}
	cond, negated := unwrapBoolCond(iff.Cond)
	call, ok := cond.(*ssa.Call)
	if !ok || !isTryLockAcquire(call) {
		return false
	}
	trueSucc := pred.Succs[0]
	if negated {
		trueSucc = pred.Succs[1]
	}
	return succ == trueSucc
}

// unwrapBoolCond strips boolean negations, single-store local loads, and == / !=
// bool constant comparisons from a branch condition, returning the underlying
// SSA value and whether it is negated.
func unwrapBoolCond(cond ssa.Value) (ssa.Value, bool) {
	negated := false
	for {
		switch x := cond.(type) {
		case *ssa.UnOp:
			if x.Op == token.NOT {
				negated = !negated
				cond = x.X
				continue
			}
			if x.Op == token.MUL {
				if sv := uncapturedSingleStore(x); sv != nil {
					cond = sv
					continue
				}
			}
		case *ssa.BinOp:
			if x.Op == token.EQL || x.Op == token.NEQ {
				if c, ok := x.Y.(*ssa.Const); ok && c.Value != nil && c.Type().Underlying() == types.Typ[types.Bool] {
					val := constant.BoolVal(c.Value)
					if (x.Op == token.EQL && !val) || (x.Op == token.NEQ && val) {
						negated = !negated
					}
					cond = x.X
					continue
				}
				if c, ok := x.X.(*ssa.Const); ok && c.Value != nil && c.Type().Underlying() == types.Typ[types.Bool] {
					val := constant.BoolVal(c.Value)
					if (x.Op == token.EQL && !val) || (x.Op == token.NEQ && val) {
						negated = !negated
					}
					cond = x.Y
					continue
				}
			}
		}
		break
	}
	return cond, negated
}

func uncapturedSingleStore(load *ssa.UnOp) ssa.Value {
	cell, ok := load.X.(*ssa.Alloc)
	if !ok || cell.Referrers() == nil {
		return nil
	}
	var store *ssa.Store
	for _, r := range *cell.Referrers() {
		switch r := r.(type) {
		case *ssa.MakeClosure:
			return nil
		case *ssa.Store:
			if r.Addr == cell {
				if store != nil {
					return nil
				}
				store = r
			}
		}
	}
	if store != nil && store.Block() != nil && dominates(store, load) {
		return store.Val
	}
	return nil
}

func indexInBlock(ins ssa.Instruction) int {
	for i, x := range ins.Block().Instrs {
		if x == ins {
			return i
		}
	}
	return -1
}

func dominates(a, b ssa.Instruction) bool {
	if a.Block() == b.Block() {
		return indexInBlock(a) < indexInBlock(b)
	}
	return a.Block().Dominates(b.Block())
}
