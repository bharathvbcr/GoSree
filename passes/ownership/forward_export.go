package ownership

import (
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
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
	if st.contracts == nil {
		return nil
	}
	rules := st.contracts.callForwards[fn]
	for _, r := range rules {
		if !s.leaksBesidesContract(r.argParam) && !slices.ContainsFunc(rules, func(o callForwardRule) bool {
			return o.argParam == r.argParam && (o.methodName != "" || st.waitsAfterForward(fn, o))
		}) {
			out = append(out, r)
		}
	}
	return out
}

// Functions of another package that hand an argument to a function they are given: Apply(start, p).
//
// Such a call counts as one that may keep p, whatever start is: that is all its summary says, and what moves,
// ownership and results are judged by. Here one thing is added. Where start is known to move p to a goroutine,
// and the call did not fail and nothing may have waited since, a use of p is a use after a move (SAFE003).
// Nothing else is concluded, so where any of that is not known, the answer is the one without the rules. That
// goes for a function that publishes p too: it is often read after that, by all.

// abroadForwards returns the rules of fn, a canonicalBodyFn, that come from another package: those in its fact,
// or of a function of this package that does nothing after the call which may wait.
func (st *state) abroadForwards(fn *ssa.Function) []callForwardRule {
	if fn == nil || st.pass == nil {
		return nil
	}
	if rules, ok := st.forwardsAbroad[fn]; ok {
		return rules
	}
	if st.forwardsAbroad == nil {
		st.forwardsAbroad = map[*ssa.Function][]callForwardRule{}
	}
	st.forwardsAbroad[fn] = nil // while it is computed
	var rules []callForwardRule
	if len(fn.Blocks) == 0 {
		obj, ok := fn.Object().(*types.Func)
		if ok && !isBoundMethodWrapper(fn) && !isMethodThunk(fn) && obj.Pkg() != nil && obj.Pkg() != st.pass.Pkg && st.pass.ImportObjectFact != nil {
			var f FuncFact
			if st.pass.ImportObjectFact(obj.Origin(), &f) && !f.Unknown {
				rules = f.CallForwards
			}
		}
	} else {
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			call, ok := ins.(*ssa.Call)
			if !ok || call.Call.StaticCallee() == nil {
				return
			}
			args := call.Call.Args
			for _, r := range st.abroadForwards(canonicalBodyFn(call.Call.StaticCallee())) {
				if r.targetParam >= len(args) || r.argParam >= len(args) {
					continue
				}
				own := callForwardRule{targetParam: paramFlowIndex(args[r.targetParam], fn), slot: r.slot, argParam: paramFlowIndex(args[r.argParam], fn)}
				if own.targetParam >= 0 && own.argParam >= 0 && !slices.Contains(rules, own) && !st.waitsAfterForward(fn, own) {
					rules = append(rules, own)
				}
			}
		})
	}
	st.forwardsAbroad[fn] = rules
	return rules
}

// abroadMoves returns the moves of g's function that are made by a function it gives to one of another package.
func (st *state) abroadMoves(g *graph) []transfer {
	if st.contracts == nil {
		return nil
	}
	var out []transfer
	ssautil.ForEachInstr(g.fn, func(ins ssa.Instruction) {
		call, ok := ins.(*ssa.Call)
		if !ok || call.Call.StaticCallee() == nil {
			return
		}
		args := call.Call.Args
		for _, r := range st.abroadForwards(canonicalBodyFn(call.Call.StaticCallee())) {
			if r.targetParam >= len(args) || r.argParam >= len(args) {
				continue
			}
			t := transfer{instr: call, v: args[r.argParam], pos: posOf(call, call), index: r.argParam, abroad: true}
			if t.what, _ = st.ask().forwardEffect(g.fn, args[r.targetParam], r.slot); t.what == "" || st.cls.Shareable(t.v.Type()) {
				continue
			}
			if _, isConst := t.v.(*ssa.Const); !isConst {
				out = append(out, t)
			}
		}
	})
	return out
}

// abroadJoins adds to j, the joins of t, which uses are not sure to be after a move: those after an instruction
// that may wait for the goroutine, and, if the results of the call are looked at, those that are not where its
// error was nil. It may have started nothing if it says that it failed.
func (st *state) abroadJoins(j joinSet, t transfer) joinSet {
	fn := t.instr.Parent()
	j.quietAfter = func(ins ssa.Instruction) bool { return st.mayWait(ins, fn, -1) }
	call := t.instr.(*ssa.Call)
	results := []ssa.Value{call}
	if call.Call.Signature().Results().Len() > 1 {
		results = nil
		for _, r := range *call.Referrers() {
			if x, ok := r.(*ssa.Extract); ok {
				results = append(results, x)
			}
		}
	}
	looked := false
	var succeeded []*ssa.BasicBlock
	for _, res := range results {
		for _, r := range *res.Referrers() {
			switch r := r.(type) {
			case *ssa.DebugRef, *ssa.Return:
				continue
			case *ssa.BinOp:
				if types.Identical(res.Type(), types.Universe.Lookup("error").Type()) && isNilComparison(r, res) {
					succeeded = append(succeeded, whereEqual(r)...)
				}
			}
			looked = true
		}
	}
	if looked {
		j.onlyUse = func(ins ssa.Instruction) bool {
			return slices.ContainsFunc(succeeded, func(b *ssa.BasicBlock) bool { return b.Dominates(ins.Block()) })
		}
	}
	return j
}

// whereEqual returns the blocks that are reached only if comparison cmp, a == or a !=, found its operands equal.
func whereEqual(cmp *ssa.BinOp) []*ssa.BasicBlock {
	var out []*ssa.BasicBlock
	for _, r := range *cmp.Referrers() {
		if iff, ok := r.(*ssa.If); ok {
			b := iff.Block().Succs[0]
			if cmp.Op == token.NEQ {
				b = iff.Block().Succs[1]
			}
			if len(b.Preds) == 1 {
				out = append(out, b)
			}
		}
	}
	return out
}

// waitsAfterForward reports whether something fn does after a call that r stands for may wait for a
// goroutine. A deferred call runs after all of them.
func (st *state) waitsAfterForward(fn *ssa.Function, r callForwardRule) bool {
	after := map[*ssa.BasicBlock]bool{}
	var work []*ssa.BasicBlock
	for _, b := range fn.Blocks {
		forwarded := false
		for _, ins := range b.Instrs {
			if _, ok := ins.(*ssa.Defer); (ok || forwarded) && st.mayWait(ins, fn, r.targetParam) {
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
			if st.mayWait(ins, fn, r.targetParam) {
				return true
			}
		}
		work = append(work, b.Succs...)
	}
	return false
}

// mayWait reports whether ins, an instruction of fn, may wait for a goroutine: a channel operation, a lock, or a
// call of something that may. Not known for a call through a value, other than fn's parameter target, or of
// another module's function, so those may, and so may a function of the standard library unless it is one of
// waitFree and is given nothing to call and no channel.
func (st *state) mayWait(ins ssa.Instruction, fn *ssa.Function, target int) bool {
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
		if len(callee.Blocks) > 0 {
			return st.bodyMayWait(callee, map[*ssa.Function]bool{})
		}
		obj, ok := callee.Object().(*types.Func)
		if ok && obj.Pkg() != nil && obj.Pkg().Path() == "sync" && slices.Contains([]string{"Unlock", "RUnlock", "Add", "Done"}, obj.Name()) {
			return false
		}
		return !ok || obj.Pkg() == nil || !waitFree[obj.Pkg().Path()] || slices.ContainsFunc(cc.Args, func(a ssa.Value) bool {
			switch t := a.Type().Underlying().(type) {
			case *types.Chan, *types.Signature:
				return true
			case *types.Interface:
				return t.NumMethods() > 0
			}
			return false
		})
	}
	return false
}

// waitFree are the packages of the standard library whose functions do not wait for anything but what they are
// given.
var waitFree = map[string]bool{
	"bytes": true, "cmp": true, "errors": true, "fmt": true, "maps": true, "math": true, "math/bits": true, "math/rand": true,
	"math/rand/v2": true, "path": true, "path/filepath": true, "slices": true, "sort": true, "strconv": true, "strings": true,
	"sync/atomic": true, "time": true, "unicode": true, "unicode/utf8": true, "log": true,
}

// bodyMayWait reports whether something in the body of fn may wait. open holds the functions that are being
// looked into, which call each other in a circle.
func (st *state) bodyMayWait(fn *ssa.Function, open map[*ssa.Function]bool) bool {
	if waits, known := st.waiting[fn]; known {
		return waits
	}
	if open[fn] {
		return false // what else is in it is seen where it was opened
	}
	outermost := len(open) == 0
	open[fn] = true
	waits := false
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			if c, ok := ins.(ssa.CallInstruction); ok {
				if _, started := ins.(*ssa.Go); started {
					continue
				}
				if callee := canonicalBodyFn(c.Common().StaticCallee()); callee != nil && len(callee.Blocks) > 0 {
					waits = waits || st.bodyMayWait(callee, open)
					continue
				}
			}
			waits = waits || st.mayWait(ins, fn, -1)
		}
	}
	if st.waiting == nil {
		st.waiting = map[*ssa.Function]bool{}
	}
	if waits {
		st.waiting[fn] = true
	} else if outermost {
		// None that was opened waits, or this one would.
		for f := range open {
			st.waiting[f] = false
		}
	}
	return waits
}
