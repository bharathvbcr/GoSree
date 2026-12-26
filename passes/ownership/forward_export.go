package ownership

import (
	"go/token"
	"go/types"
	"maps"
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
//
// If one of the rules for an argument is left out, so are the others: the ones that are there stand for all
// that is done with it.
func (st *state) exportedForwards(fn *ssa.Function, s *summary) []callForwardRule {
	var out []callForwardRule
	rules := st.callForwardsOf(fn)
	for _, r := range rules {
		if !s.leaksBesidesContract(r.argParam) && !slices.ContainsFunc(rules, func(o callForwardRule) bool {
			return o.argParam == r.argParam && (o.methodName != "" || waitsAfterForward(fn, o))
		}) {
			out = append(out, r)
		}
	}
	return out
}

// abroadJoins adds to j, the joins of t, where a use is not to be reported because of what is not known of the
// goroutine that t moves its memory to: after an instruction that may wait for it, and where the call at t
// returned an error, so that it may not have been started.
func (st *state) abroadJoins(j joinSet, t transfer) joinSet {
	fn := t.instr.Parent()
	known := map[ssa.Instruction]bool{}
	j.quietAfter = func(ins ssa.Instruction) bool {
		waits, ok := known[ins]
		if !ok {
			waits = mayWait(ins, fn, -1, map[*ssa.Function]bool{fn: true})
			known[ins] = waits
		}
		return waits
	}
	call, ok := t.instr.(*ssa.Call)
	if !ok {
		return j
	}
	j.edges = maps.Clone(j.edges) // the joins of t are cached
	results := []ssa.Value{call}
	for _, r := range *call.Referrers() {
		if x, ok := r.(*ssa.Extract); ok {
			results = append(results, x)
		}
	}
	for _, res := range results {
		if !types.Identical(res.Type(), types.Universe.Lookup("error").Type()) {
			continue
		}
		for _, r := range *res.Referrers() {
			cmp, ok := r.(*ssa.BinOp)
			if !ok || (cmp.Op != token.NEQ && cmp.Op != token.EQL) || !isNilComparison(cmp, res) {
				continue
			}
			for _, r := range *cmp.Referrers() {
				if iff, ok := r.(*ssa.If); ok {
					failed := 0
					if cmp.Op == token.EQL {
						failed = 1
					}
					j.addEdge(cfgEdge{from: iff.Block(), to: iff.Block().Succs[failed]})
				}
			}
		}
	}
	return j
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

// mayWait reports whether ins, an instruction of fn, may wait for a goroutine: a channel operation, a lock, or a
// call of something that may. Not known for a call through a value, other than fn's parameter target, or of
// another module's function, so those may, and so may a function of the standard library that is given
// something to call or a channel (io.Copy from a pipe). seen holds the functions already looked into.
func mayWait(ins ssa.Instruction, fn *ssa.Function, target int, seen map[*ssa.Function]bool) bool {
	if isSync(ins) {
		return true
	}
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
			return !ok || !isStdlibFunc(callee) || obj.Name() == "Wait" || slices.ContainsFunc(cc.Args, func(a ssa.Value) bool {
				switch t := a.Type().Underlying().(type) {
				case *types.Chan, *types.Signature:
					return true
				case *types.Interface:
					return t.NumMethods() > 0
				}
				return false
			})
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
