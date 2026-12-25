package ownership

import (
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// exportedForwards returns the callForwards rules of fn that its fact carries: those for an argument with
// which fn does nothing but hand it to functions it is given, and after which nothing in fn may wait. A
// caller in another package then knows all that is done with the argument. Left out are
//   - an argument fn also keeps, shares or hands to a method of an interface: a caller has only the
//     summary, which says that the argument may be kept;
//   - an argument of a function that waits after the call (f(p); wg.Wait()): what f started may be done
//     when fn returns.
func (st *state) exportedForwards(fn *ssa.Function, s *summary) []callForwardRule {
	var out []callForwardRule
	rules := st.callForwardsOf(fn)
	for _, r := range rules {
		if r.methodName == "" && !s.leaksBesidesContract(r.argParam) &&
			!slices.ContainsFunc(rules, func(o callForwardRule) bool { return o.argParam == r.argParam && o.methodName != "" }) &&
			!waitsAfterForward(fn, r) {
			out = append(out, r)
		}
	}
	return out
}

// waitsAfterForward reports whether something fn does after a call that r stands for may wait for a
// goroutine. A deferred call runs after all of them.
func waitsAfterForward(fn *ssa.Function, r callForwardRule) bool {
	seen := map[*ssa.Function]bool{fn: true}
	after := map[*ssa.BasicBlock]bool{}
	var work []*ssa.BasicBlock
	for _, b := range fn.Blocks {
		forwarded := false
		for _, ins := range b.Instrs {
			if _, ok := ins.(*ssa.Defer); (ok || forwarded) && mayWait(ins, fn, r.targetParam, seen) {
				return true
			}
			c, ok := ins.(*ssa.Call)
			forwarded = forwarded || ok && slices.ContainsFunc(c.Call.Args, func(a ssa.Value) bool {
				return paramFlowIndex(a, fn) == r.argParam
			})
		}
		if forwarded {
			work = append(work, b.Succs...)
		}
	}
	for len(work) > 0 {
		b := work[len(work)-1]
		work = work[:len(work)-1]
		if after[b] {
			continue
		}
		after[b] = true
		for _, ins := range b.Instrs {
			if mayWait(ins, fn, r.targetParam, seen) {
				return true
			}
		}
		work = append(work, b.Succs...)
	}
	return false
}

// mayWait reports whether ins, an instruction of fn, may wait for a goroutine: a channel operation, or a call
// of something that may. Not known for a call through a value, other than fn's parameter target, or of
// another module's function, so those may. seen holds the functions already looked into.
func mayWait(ins ssa.Instruction, fn *ssa.Function, target int, seen map[*ssa.Function]bool) bool {
	switch ins := ins.(type) {
	case *ssa.UnOp:
		return ins.Op == token.ARROW
	case *ssa.Send, *ssa.Select:
		return true
	case *ssa.Call, *ssa.Defer:
		cc := ins.(ssa.CallInstruction).Common()
		if _, ok := cc.Value.(*ssa.Builtin); ok {
			return false
		}
		callee := cc.StaticCallee()
		if callee == nil {
			return cc.IsInvoke() || target < 0 || paramFlowIndex(cc.Value, fn) != target
		}
		callee = canonicalBodyFn(callee)
		if len(callee.Blocks) == 0 {
			obj, ok := callee.Object().(*types.Func)
			return !ok || !isStdlibFunc(callee) || obj.Name() == "Wait"
		}
		if seen[callee] {
			return false
		}
		seen[callee] = true
		for _, b := range callee.Blocks {
			for _, ins := range b.Instrs {
				if mayWait(ins, callee, -1, seen) {
					return true
				}
			}
		}
	}
	return false
}
