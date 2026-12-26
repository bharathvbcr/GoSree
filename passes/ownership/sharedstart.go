package ownership

import (
	"fmt"
	"go/token"
	"go/types"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// One call may start more than one goroutine: par(f, g) starts both, and each(n, f) starts f n times. The move of
// each function is right by itself, and nothing is used after the call, so SAFE002 to SAFE004 as they are asked of
// one transfer say nothing of memory that two of the goroutines share.
//
// Two things are reported here. A call that is seen to run two function literals at the same time, one of which is
// seen to write what the other uses, is SAFE004 wherever it stands. In a literal that is checked as part of the
// function around it (inlineSite) more is asked: what the literal captured counts as owned there only if the call
// hands it to one goroutine, and where that is not known it is SAFE002, as it is in a literal that is not inlined.

// checkSharedStart reports what t's function, started by a function of the program, shares with what else the same
// call runs.
func (st *state) checkSharedStart(g *graph, t transfer) {
	call, ok := t.instr.(*ssa.Call)
	if !ok || !t.byHelper || call.Call.IsInvoke() && g.inlineCallee[call.Parent()] == nil {
		return
	}
	what := describe(t.v)
	started, all := st.literalsOf(g, call, t.v)
	var together []ParamPair
	if callee := call.Call.StaticCallee(); callee != nil {
		together = st.runsTogether(callee)
	}
	for i, a := range call.Call.Args {
		if i == t.index || !slices.Contains(together, ParamPair{min(i, t.index), max(i, t.index)}) {
			continue
		}
		others, _ := st.literalsOf(g, call, a) // what else a may be is not seen to race
		for _, other := range others {
			if !slices.ContainsFunc(started, func(mc *ssa.MakeClosure) bool { return st.seenToRace(mc, other) }) {
				continue
			}
			if i < t.index && slices.ContainsFunc(g.transfers, func(u transfer) bool { return u.instr == t.instr && u.index == i && u.byHelper }) {
				return // reported for that one
			}
			st.report(t.pos, Escapes, fmt.Sprintf("%s is %s but also escapes: argument %d, which the same call runs at the same time, uses memory that one of them writes",
				what, t.what, i))
			return
		}
	}
	if g.inlineCallee[call.Parent()] == nil {
		return
	}
	for _, mc := range started {
		if v := st.sharedByCall(g, call, t.index, mc); v != nil {
			st.report(t.pos, NotOwned, fmt.Sprintf("%s is %s but is not owned here: it may alias %s%s, which the call may give to more than one goroutine",
				what, t.what, describe(v), st.at(v.Pos())))
			return
		}
	}
	if callee := call.Call.StaticCallee(); !all && (callee == nil || slices.Contains(together, ParamPair{t.index, t.index})) {
		if v := g.capturedAround(call, t.v); v != nil {
			st.report(t.pos, NotOwned, fmt.Sprintf("%s is %s but is not owned here: it may alias %s%s, which the call may give to more than one goroutine",
				what, t.what, describe(v), st.at(v.Pos())))
		}
	}
}

// literalsOf returns the function literals of the functions of g that v, an argument of call, may be. all is false if
// it may also be something else that captured memory or is not known.
func (st *state) literalsOf(g *graph, call *ssa.Call, v ssa.Value) (literals []*ssa.MakeClosure, all bool) {
	if _, isFunc := v.Type().Underlying().(*types.Signature); !isFunc {
		return nil, false
	}
	if mc := unwrapClosureArg(v); mc != nil {
		return []*ssa.MakeClosure{mc}, true
	}
	add := func(mc *ssa.MakeClosure) {
		switch {
		case mc == nil:
		case slices.Contains(g.funcs(), mc.Parent()):
			literals = append(literals, mc)
		default:
			all = false
		}
	}
	targets, known := st.calledFunctions(g.fnAt(call), v)
	if all = known; all {
		for _, t := range targets {
			add(t.mc)
		}
		return literals, all
	}
	inSight, rest := callTargets(v)
	all = len(rest) == 0
	for _, t := range inSight {
		add(t.mc)
	}
	return literals, all
}

// capturedAround returns a variable that an inlined literal around ins captured and that v may lead to, or nil.
func (g *graph) capturedAround(ins ssa.Instruction, v ssa.Value) *ssa.FreeVar {
	n := g.val(v)
	if n == nil || ins == nil {
		return nil
	}
	reg := g.region(n)
	for fn := ins.Parent(); g.inlineCallee[fn] != nil; fn = fn.Parent() {
		for _, fv := range fn.FreeVars {
			if captured := g.val(fv); captured != nil && reg[captured.Find()] {
				return fv
			}
		}
	}
	return nil
}

// sharedByCall returns a variable that the inlined literal around call captured, if the function literal mc, which
// call starts as its argument i, may write memory of it while something else that call runs uses it, or the other way
// round. nil says that no two goroutines share such memory.
func (st *state) sharedByCall(g *graph, call *ssa.Call, i int, mc *ssa.MakeClosure) *ssa.FreeVar {
	fn, ok := mc.Fn.(*ssa.Function)
	if !ok {
		return nil
	}
	sum := st.summary(fn)
	meet := func(a, b ssa.Value) bool {
		an, bn := g.val(a), g.val(b)
		if an == nil || bn == nil {
			return false
		}
		in := g.pointsTo(bn)
		return slices.ContainsFunc(g.pointsTo(an), func(n *node) bool { return slices.Contains(in, n) })
	}
	callee := call.Call.StaticCallee()
	once := callee != nil && !slices.Contains(st.runsTogether(callee), ParamPair{i, i})
	for j, b := range mc.Bindings {
		if g.closureBindingSkipped(mc, j) {
			continue
		}
		writes, reads := sum.writesFree(j), sum.readsFree(j)
		if !writes && !reads {
			continue
		}
		v := g.capturedAround(call, b)
		if v == nil {
			// The literal around the call may have captured the function, and not what that captured.
			v = g.capturedAround(call, call.Call.Args[i])
		}
		if v == nil {
			continue
		}
		if writes && !once && !writesOwnElement(fn, j) {
			return v
		}
		proj := extractFreeVarPlaces(st.cls, fn.FreeVars[j])
		for k, a := range call.Call.Args {
			if k == i {
				continue
			}
			others, known := st.literalsOf(g, call, a)
			if !known && meet(a, b) {
				s := pessimistic
				if callee != nil {
					s = st.summary(callee)
				}
				if s.writes(k) || writes && s.reads(k) {
					return v
				}
			}
			for _, other := range others {
				of := other.Fn.(*ssa.Function)
				os := st.summary(of)
				for l, ob := range other.Bindings {
					if !(writes && (os.writesFree(l) || os.readsFree(l)) || reads && os.writesFree(l)) || !meet(b, ob) {
						continue
					}
					if b == ob && disjointPlaces(proj, extractFreeVarPlaces(st.cls, of.FreeVars[l])) {
						continue
					}
					return v
				}
			}
		}
	}
	return nil
}

// disjointPlaces reports whether no place of a is one of b that either writes.
func disjointPlaces(a, b freeVarProjection) bool {
	if a.escaped || b.escaped {
		return false
	}
	for _, p := range a.places {
		if slices.ContainsFunc(b.places, func(q placeAccess) bool { return placesConflict(p, q) }) {
			return false
		}
	}
	return true
}

// writesOwnElement reports whether all that fn does with its captured variable j is to use the elements of the slice
// in it whose index is a parameter of fn: each(n, func(i int) { out[i] = f(i) }).
func writesOwnElement(fn *ssa.Function, j int) bool {
	for _, ref := range *fn.FreeVars[j].Referrers() {
		if _, dbg := ref.(*ssa.DebugRef); dbg {
			continue
		}
		load, ok := ref.(*ssa.UnOp)
		if !ok || load.Op != token.MUL {
			return false
		}
		if _, isSlice := load.Type().Underlying().(*types.Slice); !isSlice {
			return false
		}
		for _, use := range *load.Referrers() {
			switch use := use.(type) {
			case *ssa.DebugRef:
			case *ssa.IndexAddr:
				if p, ok := use.Index.(*ssa.Parameter); !ok || p.Parent() != fn {
					return false
				}
			case *ssa.Call:
				if b, ok := use.Call.Value.(*ssa.Builtin); !ok || b.Name() != "len" {
					return false
				}
			default:
				return false
			}
		}
	}
	return true
}

// seenToRace reports whether a and b, run at the same time, race: an instruction of one writes a place that an
// instruction of the other uses, by the same path from the same captured variable, and neither uses a lock, a channel
// or anything else that may order the two.
func (st *state) seenToRace(a, b *ssa.MakeClosure) bool {
	as, bs := st.placesUsed(a), st.placesUsed(b)
	races := slices.ContainsFunc(as, func(p placeUsed) bool {
		return slices.ContainsFunc(bs, func(q placeUsed) bool { return p.meets(q) })
	})
	seen := map[*ssa.Function]bool{}
	return races && !mayOrder(a.Fn.(*ssa.Function), seen) && !mayOrder(b.Fn.(*ssa.Function), seen)
}

// placeUsed is memory that a function literal uses: the steps from a variable it captured.
type placeUsed struct {
	root  ssa.Value // as the function that makes the literal has it
	steps string    // "*" is a load, ".n" a field, "[n]" an element, "#" the entries of a map
	write bool
}

func (p placeUsed) meets(q placeUsed) bool {
	if p.root != q.root || !p.write && !q.write {
		return false
	}
	if len(q.steps) < len(p.steps) {
		p, q = q, p
	}
	rest, ok := strings.CutPrefix(q.steps, p.steps)
	// ".1" is not the start of ".12". A part is used with the whole of it, and what it points to is not.
	return ok && (rest == "" || strings.ContainsAny(rest[:1], ".[")) && !strings.ContainsAny(rest, "*#")
}

func (st *state) placesUsed(mc *ssa.MakeClosure) []placeUsed {
	fn := mc.Fn.(*ssa.Function)
	var out []placeUsed
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		for _, acc := range accessesOf(ins) {
			if _, guarded := st.slotOf(acc.addr); guarded || acc.grows || acc.copied {
				continue
			}
			var steps []string
			v := acc.addr
			switch v.Type().Underlying().(type) {
			case *types.Map:
				steps = append(steps, "#")
			case *types.Pointer:
			default:
				continue
			}
			for v != nil {
				switch x := v.(type) {
				case *ssa.FieldAddr:
					steps = append(steps, "."+strconv.Itoa(x.Field))
					v = x.X
				case *ssa.IndexAddr:
					c, ok := x.Index.(*ssa.Const)
					if !ok {
						return
					}
					steps = append(steps, "["+c.Value.ExactString()+"]")
					v = x.X
				case *ssa.UnOp:
					if x.Op != token.MUL {
						return
					}
					steps = append(steps, "*")
					v = x.X
				case *ssa.FreeVar:
					slices.Reverse(steps)
					if j := slices.Index(fn.FreeVars, x); j >= 0 && j < len(mc.Bindings) {
						out = append(out, placeUsed{mc.Bindings[j], strings.Join(steps, ""), acc.kind == accessWrite})
					}
					return
				default:
					return
				}
			}
		}
	})
	return out
}

// mayOrder reports whether fn, or a function of this package that it calls, does something that may order it with
// another goroutine. A WaitGroup's Add and Done order it with the one that waits, which is neither of two that are
// started together.
func mayOrder(fn *ssa.Function, seen map[*ssa.Function]bool) bool {
	if fn == nil || seen[fn] {
		return false
	}
	seen[fn] = true
	found := false
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		if _, send := ins.(*ssa.Send); send || isSync(ins) {
			found = true
		}
		call, ok := ins.(ssa.CallInstruction)
		if !ok {
			return
		}
		cc := call.Common()
		if b, ok := cc.Value.(*ssa.Builtin); ok {
			found = found || b.Name() == "close"
			return
		}
		callee := cc.StaticCallee()
		obj := cc.Method
		if callee != nil {
			obj, _ = callee.Object().(*types.Func)
		}
		if callee == nil && !cc.IsInvoke() {
			found = true // a function value: it may be anything
			return
		}
		if obj != nil && obj.Pkg() != nil && (obj.Pkg().Path() == "sync" || obj.Pkg().Path() == "sync/atomic") {
			if name := obj.FullName(); name != "(*sync.WaitGroup).Done" && name != "(*sync.WaitGroup).Add" {
				found = true
			}
			return
		}
		found = found || mayOrder(callee, seen)
	})
	return found
}

// paramRun is an instruction of a function that starts what is in one of its parameters on another goroutine, or
// calls it.
type paramRun struct {
	ins   ssa.Instruction
	spawn bool
	// waits: what ins starts is a literal that may wait for another goroutine around the call.
	waits bool
	// callee starts it, as its parameter arg; nil if ins starts it itself.
	callee *ssa.Function
	arg    int
}

// runsOfParam returns where fn runs parameter i. all is false if it may be run in some other way too.
func (st *state) runsOfParam(fn *ssa.Function, i int) (runs []paramRun, all bool) {
	fn = canonicalBodyFn(fn)
	if fn == nil || len(fn.Blocks) == 0 || i < 0 || i >= len(fn.Params) {
		return nil, false
	}
	all = true
	add := func(r paramRun) {
		if !slices.Contains(runs, r) {
			runs = append(runs, r)
		}
	}
	seen := map[ssa.Value]bool{}
	// at is where fn runs the literal that v is seen in, or nil in fn itself.
	var uses func(v ssa.Value, at ssa.Instruction)
	uses = func(v ssa.Value, at ssa.Instruction) {
		if seen[v] {
			return
		}
		seen[v] = true
		for _, ref := range *v.Referrers() {
			switch ref := ref.(type) {
			case *ssa.DebugRef:
			case *ssa.ChangeType:
				uses(ref, at)
			case *ssa.BinOp:
				all = all && isNilCheck(ref, v)
			case *ssa.Store:
				if cell, ok := ref.Addr.(*ssa.Alloc); ok && ref.Val == v && len(usesOfCell(cell).stores) == 1 {
					uses(cell, at)
				} else if ref.Val == v {
					all = false
				}
			case *ssa.UnOp:
				uses(ref, at)
			case *ssa.MakeClosure:
				start := soleSpawn(ref, false)
				if start == nil || at != nil {
					all = false
					continue
				}
				for j, b := range ref.Bindings {
					if b == v {
						uses(ref.Fn.(*ssa.Function).FreeVars[j], start)
					}
				}
			case ssa.CallInstruction:
				if at != nil { // in a literal that fn starts
					if ref.Common().Value != v || slices.Contains(ref.Common().Args, v) {
						all = false
					} else if _, ok := ref.(*ssa.Go); ok {
						all = false
					}
					waits := false
					ssautil.ForEachInstr(ref.Parent(), func(ins ssa.Instruction) {
						_, send := ins.(*ssa.Send)
						waits = waits || send || isSync(ins)
					})
					add(paramRun{ins: at, spawn: true, waits: waits})
					continue
				}
				cc := ref.Common()
				if sp, ok := spawnOf(ref); ok && sp.isCallbackValue(v) && !usedAsArg(ref, v, sp.arg) {
					all = all && !sp.Repeated
					add(paramRun{ins: ref, spawn: true})
					continue
				}
				callee := cc.StaticCallee()
				if _, isCall := ref.(*ssa.Call); isCall && cc.Value == v && !slices.Contains(cc.Args, v) {
					add(paramRun{ins: ref})
				} else if k := slices.Index(cc.Args, v); isCall && k >= 0 && callee != nil && st.summary(callee).spawns(k) && !usedAsArg(ref, v, k) {
					add(paramRun{ins: ref, spawn: true, callee: callee, arg: k})
				} else {
					all = false
				}
			default:
				all = false
			}
		}
	}
	uses(fn.Params[i], nil)
	return runs, all
}

// ParamPair is two parameters of a function, A <= B.
type ParamPair struct{ A, B int }

// runsTogether returns FuncFact.Together of fn.
func (st *state) runsTogether(fn *ssa.Function) []ParamPair {
	fn = canonicalBodyFn(fn)
	if fn == nil {
		return nil
	}
	if out, ok := st.together[fn]; ok {
		return out
	}
	if st.together == nil {
		st.together = map[*ssa.Function][]ParamPair{}
	}
	sum := st.summary(fn)
	var out []ParamPair
	if len(fn.Blocks) == 0 {
		var f FuncFact
		if obj, ok := fn.Object().(*types.Func); ok && obj.Pkg() != st.pass.Pkg && st.pass.ImportObjectFact(obj.Origin(), &f) && !f.Unknown {
			out = f.Together
		} else {
			for i := range fn.Params {
				out = append(out, ParamPair{i, i})
			}
		}
		st.together[fn] = out
		return out
	}
	runs := make([][]paramRun, len(fn.Params))
	for i := range fn.Params {
		st.together[fn] = append(st.together[fn], ParamPair{i, i}) // what a recursive call finds
	}
	for i, p := range fn.Params {
		if _, isFunc := p.Type().Underlying().(*types.Signature); !isFunc {
			continue
		}
		var all bool
		runs[i], all = st.runsOfParam(fn, i)
		again := func(r paramRun) bool {
			return ssautil.ReachableAfter(r.ins)(r.ins) || r.callee != nil && slices.Contains(st.runsTogether(r.callee), ParamPair{r.arg, r.arg})
		}
		if sum.spawns(i) && (!all || len(runs[i]) > 1 || slices.ContainsFunc(runs[i], again)) {
			out = append(out, ParamPair{i, i})
		}
		for j := range i {
			if seenTogether(runs[i], runs[j]) || seenTogether(runs[j], runs[i]) || st.calleeRunsBoth(runs[i], runs[j]) {
				out = append(out, ParamPair{j, i})
			}
		}
	}
	st.together[fn] = out
	return out
}

// seenTogether reports whether a function is seen to start what is in one parameter and to go on to run what is in
// another without waiting for anything in between.
func seenTogether(from, to []paramRun) bool {
	return slices.ContainsFunc(from, func(a paramRun) bool {
		return a.spawn && !a.waits && slices.ContainsFunc(to, func(b paramRun) bool { return !b.waits && reachesUnsynced(a.ins, b.ins) })
	})
}

// calleeRunsBoth reports whether one call hands on both parameters to a function that runs them at the same time.
func (st *state) calleeRunsBoth(as, bs []paramRun) bool {
	return slices.ContainsFunc(as, func(a paramRun) bool {
		return a.callee != nil && slices.ContainsFunc(bs, func(b paramRun) bool {
			return a.ins == b.ins && a.callee == b.callee && slices.Contains(st.runsTogether(a.callee), ParamPair{min(a.arg, b.arg), max(a.arg, b.arg)})
		})
	})
}

// reachesUnsynced reports whether to can run after from with nothing on the way that waits for another goroutine.
func reachesUnsynced(from, to ssa.Instruction) bool {
	seen := map[*ssa.BasicBlock]bool{}
	var walk func(b *ssa.BasicBlock, at int) bool
	walk = func(b *ssa.BasicBlock, at int) bool {
		for _, ins := range b.Instrs[at:] {
			if ins == to {
				return true
			}
			if isSync(ins) {
				return false
			}
			if call, ok := ins.(*ssa.Call); ok && mayOrder(call.Call.StaticCallee(), map[*ssa.Function]bool{}) {
				return false
			}
		}
		for _, succ := range b.Succs {
			if !seen[succ] {
				seen[succ] = true
				if walk(succ, 0) {
					return true
				}
			}
		}
		return false
	}
	return walk(from.Block(), ssautil.IndexIn(from)+1)
}
