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

// checkSharedStart reports what t's value, which a function of the program starts or hands to a goroutine, shares
// with what else the same call runs, or with itself.
func (st *state) checkSharedStart(g *graph, t transfer) {
	call, ok := t.instr.(ssa.CallInstruction)
	if !ok || t.index < 0 || t.index >= len(call.Common().Args) {
		return
	}
	run := st.runBy(g, call)
	if _, isGo := call.(*ssa.Go); isGo {
		if !run.handsOn(t.index) {
			return // all of the call is one goroutine
		}
	} else if !t.byHelper {
		return
	}
	inlined := g.inlineCallee[call.Parent()] != nil
	args := call.Common().Args
	what := describe(t.v)
	shared := func(v ssa.Value) {
		st.report(t.pos, NotOwned, fmt.Sprintf("%s is %s but is not owned here: it may alias %s%s, which the call may give to more than one goroutine",
			what, t.what, describe(v), st.at(v.Pos())))
	}
	if _, isFunc := t.v.Type().Underlying().(*types.Signature); !isFunc {
		if v := g.capturedAround(call, t.v); inlined && v != nil && run.sharesValue(g, t.index) {
			shared(v)
		}
		return
	}
	started, all := st.literalsOf(g, call, t.v)
	var together []ParamPair
	if callee := call.Common().StaticCallee(); callee != nil {
		together = st.runsTogether(callee)
	}
	for i, a := range args {
		if i == t.index || !slices.Contains(together, ParamPair{min(i, t.index), max(i, t.index)}) {
			continue
		}
		others, _ := st.literalsOf(g, call, a) // what else a may be is not seen to race
		for _, other := range others {
			if !slices.ContainsFunc(started, func(mc *ssa.MakeClosure) bool { return st.seenToRace(mc, other) }) {
				continue
			}
			if i < t.index && slices.ContainsFunc(g.transfers, func(u transfer) bool { return u.instr == t.instr && u.index == i }) && run.handsOn(i) {
				return // reported for that one
			}
			st.report(t.pos, Escapes, fmt.Sprintf("%s is %s but also escapes: argument %d, which the same call runs at the same time, uses memory that one of them writes",
				what, t.what, i))
			return
		}
	}
	if callee := call.Common().StaticCallee(); callee != nil {
		atOnce := slices.Contains(st.runsAtOnce(callee), ParamPair{t.index, t.index})
		how := st.certainRunsIn(callee, t.index, args, false)
		certain := how&^recoverBit == startsSeveral
		for _, mc := range started {
			var callee *ssa.Function
			if atOnce {
				callee = st.writesFilled(mc, false, false)
			}
			if callee == nil && certain {
				callee = st.writesFilled(mc, true, how&recoverBit != 0)
			}
			if callee != nil {
				st.report(t.pos, Escapes, fmt.Sprintf("%s is %s but also escapes: it writes what %s returns, which leads to memory that it captured, and the call may run it on more than one goroutine",
					what, t.what, calleeName(callee)))
				return
			}
		}
	}
	if !inlined {
		return
	}
	for _, mc := range started {
		if v := st.sharedByCall(g, call, run, t.index, mc); v != nil {
			shared(v)
			return
		}
	}
	if !all && !run.once(t.index) {
		if v := g.capturedAround(call, t.v); v != nil {
			if p, ok := v.(*ssa.Parameter); ok && p == t.v && st.writesNothing(p) {
				return
			}
			shared(v)
		}
	}
}

// callRun is what the functions that a call may run do with its arguments.
type callRun struct {
	st    *state
	call  ssa.CallInstruction
	fns   []*ssa.Function
	shift int  // an argument i is parameter i+shift
	all   bool // there is nothing else the call may run
}

func (st *state) runBy(g *graph, call ssa.CallInstruction) callRun {
	r := callRun{st: st, call: call}
	cc := call.Common()
	if cc.IsInvoke() {
		r.shift = 1
		r.fns, _, r.all, _ = st.interfaceCallTargets(g.fnAt(call), cc)
		return r
	}
	if callee := cc.StaticCallee(); callee != nil {
		r.fns, r.all = []*ssa.Function{callee}, true
		return r
	}
	targets, all := st.calledFunctions(g.fnAt(call), cc.Value)
	for _, t := range targets {
		r.fns = append(r.fns, t.fn)
	}
	r.all = all
	return r
}

// may reports whether does holds for what the call may do with argument i.
func (r callRun) may(i int, does func(fn *ssa.Function, s *summary, i int) bool) bool {
	return !r.all || slices.ContainsFunc(r.fns, func(fn *ssa.Function) bool { return does(fn, r.st.summary(fn), i+r.shift) })
}

// writes reports whether the call may write what argument i leads to. What a goroutine writes that it starts is not
// always in the summary (go func() { p.N++ }()), so what is given to one counts as written.
func (r callRun) writes(i int) bool {
	return r.may(i, func(_ *ssa.Function, s *summary, i int) bool { return s.writes(i) || s.crosses(i) })
}

func (r callRun) reads(i int) bool {
	return r.may(i, func(_ *ssa.Function, s *summary, i int) bool { return s.reads(i) })
}

// handsOn reports whether the call may give argument i to a goroutine other than the one the call runs on.
func (r callRun) handsOn(i int) bool {
	return r.may(i, func(fn *ssa.Function, s *summary, i int) bool {
		if isStdlibFunc(fn) {
			return s.spawns(i) // go srv.Serve(l): what the library shares of srv it guards itself
		}
		return s.crosses(i) || s.pessimistic
	})
}

// once reports whether the call is seen to give argument i to no more than one goroutine.
func (r callRun) once(i int) bool {
	return !r.may(i, func(fn *ssa.Function, _ *summary, i int) bool {
		return slices.Contains(r.st.runsTogether(fn), ParamPair{i, i})
	})
}

// onceForEach reports whether the goroutines that the call gives argument i to, a function, each call it once, and
// with a number as its argument k that no other of them has.
func (r callRun) onceForEach(i, k int) bool {
	return !r.may(i, func(fn *ssa.Function, _ *summary, i int) bool {
		return !slices.Contains(r.st.runsApart(fn), ParamPair{i, k})
	})
}

// sharesValue reports whether argument i, which is no function and which the call gives to a goroutine, may go to
// another one too, or be used by the call by way of another argument.
func (r callRun) sharesValue(g *graph, i int) bool {
	if !r.once(i) {
		return true
	}
	args := r.call.Common().Args
	for k, a := range args {
		if k != i && g.meet(args[i], a) && (r.writes(k) || r.reads(k)) {
			return true
		}
	}
	return false
}

// meet reports whether a and b may lead to the same memory.
func (g *graph) meet(a, b ssa.Value) bool {
	an, bn := g.val(a), g.val(b)
	if an == nil || bn == nil {
		return false
	}
	in := g.pointsTo(bn)
	return slices.ContainsFunc(g.pointsTo(an), func(n *node) bool { return slices.Contains(in, n) })
}

// literalsOf returns the function literals of the functions of g that v, an argument of call, may be. all is false if
// it may also be something else that captured memory or is not known.
func (st *state) literalsOf(g *graph, call ssa.CallInstruction, v ssa.Value) (literals []*ssa.MakeClosure, all bool) {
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

// capturedAround returns a variable that an inlined literal around ins captured, or a parameter it was called with,
// that v may lead to. It returns nil if there is none.
func (g *graph) capturedAround(ins ssa.Instruction, v ssa.Value) ssa.Value {
	n := g.val(v)
	if n == nil || ins == nil {
		return nil
	}
	reg := g.region(n)
	leadsTo := func(v ssa.Value) bool {
		n := g.val(v)
		return n != nil && reg[n.Find()]
	}
	for fn := ins.Parent(); g.inlineCallee[fn] != nil; fn = fn.Parent() {
		for _, fv := range fn.FreeVars {
			if leadsTo(fv) {
				return fv
			}
		}
		for _, p := range fn.Params {
			if leadsTo(p) {
				return p
			}
		}
	}
	return nil
}

// sharedByCall returns a variable that the inlined literal around call captured or was passed, if the function
// literal mc, which call starts as its argument i, may write memory of it while something else that call runs uses it,
// or the other way round. nil says that no two goroutines share such memory.
func (st *state) sharedByCall(g *graph, call ssa.CallInstruction, run callRun, i int, mc *ssa.MakeClosure) ssa.Value {
	fn, ok := mc.Fn.(*ssa.Function)
	if !ok {
		return nil
	}
	sum := st.summary(fn)
	once := run.once(i)
	for j, b := range mc.Bindings {
		if g.closureBindingSkipped(mc, j) {
			continue
		}
		writes, reads := sum.writesFree(j) || st.writesSeenFree(fn, j), sum.readsFree(j)
		if !writes && !reads {
			continue
		}
		v := g.capturedAround(call, b)
		if v == nil {
			// The literal around the call may have captured the function, and not what that captured.
			v = g.capturedAround(call, call.Common().Args[i])
		}
		if v == nil {
			continue
		}
		if writes && !once {
			k, ok := st.ownElement(fn, j)
			if !ok || !run.onceForEach(i, k) {
				return v
			}
			for l := range mc.Bindings {
				// The other may be another name for the slice, or for a part of it that begins elsewhere. All that one
				// literal captured is one class of the graph, so that says nothing here.
				if l != j && (sum.writesFree(l) || sum.readsFree(l) || st.writesSeenFree(fn, l)) && !g.soleName(b, call) {
					return v
				}
			}
		}
		proj := extractFreeVarPlaces(st.cls, fn.FreeVars[j])
		for k, a := range call.Common().Args {
			if k == i {
				continue
			}
			others, known := st.literalsOf(g, call, a)
			if !known && g.meet(a, b) && (run.writes(k) || writes && run.reads(k)) {
				return v
			}
			for _, other := range others {
				of := other.Fn.(*ssa.Function)
				for l, ob := range other.Bindings {
					if !g.meet(b, ob) {
						continue
					}
					otherWrites := st.summary(of).writesFree(l) || st.writesSeenFree(of, l)
					if !(writes && (otherWrites || st.summary(of).readsFree(l)) || reads && otherWrites) {
						continue
					}
					if b == ob && st.disjointPlaces(b, proj, extractFreeVarPlaces(st.cls, of.FreeVars[l])) {
						continue
					}
					return v
				}
			}
		}
	}
	return nil
}

// soleName reports whether the slice in the variable at cell was made for it, and nothing else leads to an element of
// the slice when call runs.
func (g *graph) soleName(cell ssa.Value, call ssa.Instruction) bool {
	if fv, ok := cell.(*ssa.FreeVar); ok {
		if alloc := cellOfFreeVar(fv); alloc != nil {
			cell = alloc
		}
	}
	alloc, ok := cell.(*ssa.Alloc)
	if !ok {
		return false
	}
	uses := usesOfCell(alloc)
	if uses.open || len(uses.stores) == 0 {
		return false
	}
	for _, st := range uses.stores {
		if !isNewSlice(st.Val, st) {
			return false
		}
	}
	for _, load := range uses.loads {
		if !onlyElements(load) && !g.isAfter(load, call, alloc.Parent()) {
			return false
		}
	}
	return true
}

// isNewSlice reports whether v is a slice that is made where it is stored by st, and used for nothing else.
func isNewSlice(v ssa.Value, st *ssa.Store) bool {
	soleUse := func(v ssa.Value, ins ssa.Instruction) bool {
		return !slices.ContainsFunc(*v.Referrers(), func(ref ssa.Instruction) bool {
			_, dbg := ref.(*ssa.DebugRef)
			return ref != ins && !dbg
		})
	}
	switch v := v.(type) {
	case *ssa.MakeSlice:
		return soleUse(v, st)
	case *ssa.Slice: // make([]T, 8) is an array that is sliced
		array, ok := v.X.(*ssa.Alloc)
		return ok && array.Comment == "makeslice" && soleUse(array, v) && soleUse(v, st)
	}
	return false
}

// onlyElements reports whether s, a slice or the address of a part of one, is only used to read and write elements,
// so that it leads to no second name for one.
func onlyElements(s ssa.Value) bool {
	return !slices.ContainsFunc(*s.Referrers(), func(ref ssa.Instruction) bool {
		switch ref := ref.(type) {
		case *ssa.DebugRef:
			return false
		case *ssa.UnOp:
			return ref.Op != token.MUL
		case *ssa.Store:
			return ref.Val == s
		case *ssa.FieldAddr:
			return !onlyElements(ref)
		case *ssa.IndexAddr:
			return ref.X != s || !onlyElements(ref)
		case *ssa.Call:
			b, ok := ref.Call.Value.(*ssa.Builtin)
			return !ok || b.Name() != "len" && b.Name() != "cap"
		}
		return true
	})
}

// isAfter reports whether ins never runs before call in a call of fn. Both are in fn, or in a literal inlined into it.
func (g *graph) isAfter(ins, call ssa.Instruction, fn *ssa.Function) bool {
	if ins.Parent() != call.Parent() {
		ins, call = g.siteIn(fn, ins), g.siteIn(fn, call)
	} else if fn != ins.Parent() {
		if site := g.siteIn(fn, call); site == nil || ssautil.ReachableAfter(site)(site) {
			return false
		}
	}
	return ins != nil && call != nil && ins != call && !ssautil.ReachableAfter(ins)(call)
}

// disjointPlaces reports whether no place of a may be memory that one of b is, where either writes it. Both are read
// from the variable at cell.
func (st *state) disjointPlaces(cell ssa.Value, a, b freeVarProjection) bool {
	if a.escaped || b.escaped {
		return false
	}
	for _, p := range a.places {
		for _, q := range b.places {
			ps, ok := st.memoryOf(cell, p)
			qs, ok2 := st.memoryOf(cell, q)
			if !ok || !ok2 {
				return false
			}
			for _, m := range ps {
				if slices.ContainsFunc(qs, func(n memory) bool { return (m.written || n.written) && !m.apartFrom(n) }) {
					return false
				}
			}
		}
	}
	return true
}

// memory is what is known of where a place is, without knowing where the pointers on the way to it lead.
type memory struct {
	t       types.Type
	in      *types.Struct // the struct it is field number field of; nil if that is not known
	field   int
	element bool // of a slice
	written bool
	// path is how it is reached from the variable, if no pointer was followed but the one in the variable itself.
	path []placeStep
	near bool
}

// memoryOf returns the memory that an access to p uses: the place, and each pointer that is read on the way.
func (st *state) memoryOf(cell ssa.Value, p placeAccess) (out []memory, ok bool) {
	ptr, ok := cell.Type().Underlying().(*types.Pointer)
	if !ok {
		return nil, false
	}
	at := memory{t: ptr.Elem(), near: true}
	for i, step := range p.steps {
		switch step.kind {
		case stepPlaceDeref:
			ptr, ok := at.t.Underlying().(*types.Pointer)
			if !ok {
				return nil, false
			}
			out = append(out, at)
			at = memory{t: ptr.Elem(), near: i == 0}
		case stepPlaceField:
			s, ok := at.t.Underlying().(*types.Struct)
			if !ok || step.field >= s.NumFields() {
				return nil, false
			}
			at = memory{t: s.Field(step.field).Type(), in: s, field: step.field, near: at.near}
		case stepConstIndex, stepConstRange, stepLoopIndex:
			switch u := at.t.Underlying().(type) {
			case *types.Slice:
				if p.headerOnly && step.kind == stepConstRange && i == len(p.steps)-1 {
					break
				}
				if at.near || at.in != nil {
					out = append(out, at)
				}
				if step.kind == stepConstRange && i < len(p.steps)-1 {
					at = memory{t: u, element: true}
				} else {
					at = memory{t: u.Elem(), element: true}
				}
			case *types.Array:
				if step.kind == stepConstRange {
					if i < len(p.steps)-1 {
						at = memory{t: types.NewSlice(u.Elem())}
					} else {
						at = memory{t: u.Elem(), element: true, near: at.near}
					}
				} else {
					at = memory{t: u.Elem(), near: at.near}
				}
			default:
				return nil, false
			}
		default:
			return nil, false
		}
		at.path = p.steps[:i+1]
	}
	if load, isLoad := p.leafVal.(*ssa.UnOp); isLoad {
		if s, isSlice := load.Type().Underlying().(*types.Slice); isSlice && !p.shareable {
			out = append(out, at)
			at = memory{t: s.Elem(), element: true}
			// The place ends at the elements, and x.ps[0].N is behind one.
			if elems := st.elementsRead(load); len(elems) > 0 {
				if out, ok = behind(s.Elem(), st.writesSeenThrough(load.Parent(), elems), out, map[types.Type]bool{}); !ok {
					return nil, false
				}
			}
		}
	}
	at.written = p.written
	return append(out, at), true
}

// elementsRead returns the elements read from the slice s that lead to other memory.
func (st *state) elementsRead(s ssa.Value) (elems []ssa.Value) {
	for _, ref := range *s.Referrers() {
		ia, ok := ref.(*ssa.IndexAddr)
		if !ok {
			continue
		}
		for _, use := range *ia.Referrers() {
			if load, ok := use.(*ssa.UnOp); ok && load.Op == token.MUL && !st.cls.Shareable(load.Type()) {
				elems = append(elems, load)
			}
		}
	}
	return elems
}

// behind adds to out all memory that a value of type t may lead to, by its types. ok is false if they do not say.
func behind(t types.Type, written bool, out []memory, seen map[types.Type]bool) (_ []memory, ok bool) {
	for _, part := range valueParts(t) {
		if seen[part.t] {
			continue
		}
		seen[part.t] = true
		m := memory{written: written}
		switch u := part.t.Underlying().(type) {
		case *types.Basic:
			continue
		case *types.Pointer:
			m.t = u.Elem()
		case *types.Slice:
			m.t, m.element = u.Elem(), true
		default: // a map, a channel, an interface, a function
			return nil, false
		}
		// One field at a time, which tells it from the elements of a slice of the type of a field.
		if u, isStruct := m.t.Underlying().(*types.Struct); isStruct {
			for i := range u.NumFields() {
				out = append(out, memory{t: u.Field(i).Type(), in: u, field: i, written: written})
			}
		} else {
			out = append(out, m)
		}
		if out, ok = behind(m.t, written, out, seen); !ok {
			return nil, false
		}
	}
	return out, true
}

// apartFrom reports whether m and n are never the same memory, nor one a part of the other.
func (m memory) apartFrom(n memory) bool {
	if m.near && n.near {
		short, long := m.path, n.path
		if len(short) > len(long) {
			short, long = long, short
		}
		// A part is used with the whole of it, and what a pointer leads to is not used with the pointer.
		return !placePathsOverlap(short, long[:len(short)]) || slices.Contains(long[len(short):], placeDerefStep())
	}
	if m.in != nil && n.in != nil && types.IdenticalIgnoreTags(m.in, n.in) {
		return m.field != n.field
	}
	return !m.mayHold(n) && !n.mayHold(m)
}

// mayHold reports whether n may be m or a part of it, going by their types.
func (m memory) mayHold(n memory) bool {
	switch {
	case n.in != nil:
		return typeHolds(m.t, func(t types.Type) bool { return types.IdenticalIgnoreTags(t, n.in) })
	case n.element && m.in != nil:
		return typeHolds(m.t, func(t types.Type) bool { _, isArray := t.(*types.Array); return isArray })
	}
	return typeHolds(m.t, func(t types.Type) bool { return types.IdenticalIgnoreTags(t, n.t.Underlying()) })
}

// typeHolds reports whether is holds for the underlying type of t, or of a field or an element that is part of it. A
// type parameter may be anything.
func typeHolds(t types.Type, is func(types.Type) bool) bool {
	if _, ok := types.Unalias(t).(*types.TypeParam); ok || is(t.Underlying()) {
		return true
	}
	switch t := t.Underlying().(type) {
	case *types.Struct:
		for f := range t.Fields() {
			if typeHolds(f.Type(), is) {
				return true
			}
		}
	case *types.Array:
		return typeHolds(t.Elem(), is)
	}
	return false
}

// ownElement returns the parameter k of fn, if all that fn does with its captured variable j is to use the elements
// that have k as their index of the slice in it: each(n, func(i int) { out[i] = f(i) }). An element that leads to
// other memory is only stored to: ps[i] and ps[j] may be the same pointer.
func (st *state) ownElement(fn *ssa.Function, j int) (k int, ok bool) {
	var own func(addr ssa.Value) bool
	own = func(addr ssa.Value) bool {
		for _, ref := range *addr.Referrers() {
			switch ref := ref.(type) {
			case *ssa.DebugRef:
			case *ssa.Store:
				if ref.Val == addr {
					return false
				}
			case *ssa.UnOp:
				if ref.Op != token.MUL || !st.cls.Shareable(ref.Type()) {
					return false
				}
			case *ssa.FieldAddr:
				if !own(ref) {
					return false
				}
			case *ssa.IndexAddr:
				if ref.X != addr || !own(ref) {
					return false
				}
			default:
				return false
			}
		}
		return true
	}
	var index *ssa.Parameter
	for _, ref := range *fn.FreeVars[j].Referrers() {
		if _, dbg := ref.(*ssa.DebugRef); dbg {
			continue
		}
		load, ok := ref.(*ssa.UnOp)
		if !ok || load.Op != token.MUL {
			return 0, false
		}
		if _, isSlice := load.Type().Underlying().(*types.Slice); !isSlice {
			return 0, false
		}
		for _, use := range *load.Referrers() {
			switch use := use.(type) {
			case *ssa.DebugRef:
			case *ssa.IndexAddr:
				p, ok := use.Index.(*ssa.Parameter)
				if !ok || p.Parent() != fn || index != nil && index != p || !own(use) {
					return 0, false
				}
				index = p
			case *ssa.Call:
				if b, ok := use.Call.Value.(*ssa.Builtin); !ok || b.Name() != "len" {
					return 0, false
				}
			default:
				return 0, false
			}
		}
	}
	if index == nil {
		return 0, false
	}
	return slices.Index(fn.Params, index), true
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

// writesFilled returns a function that the literal mc calls with memory it captured, and whose result a literal in that
// function fills with it (fillsResult), if mc writes the memory that is in the result: two goroutines that run mc race.
// The result itself is new for each of them, so a write to a field of it, or to what mc put in one, does not count
// (heldPlaces, writesHeld). Neither does it if mc does anything that may order it with another goroutine, nor if it uses
// a parameter: that may pick another part for each goroutine, or one goroutine that writes. With certain it may use one,
// and it is asked that each goroutine comes to the write, of the same memory, whatever the parameters are (picked), and
// with recovers also that none may panic before.
//
//	f := func() { c.View().Labels["a"] = "b" }
func (st *state) writesFilled(mc *ssa.MakeClosure, certain, recovers bool) *ssa.Function {
	fn := mc.Fn.(*ssa.Function)
	if !certain && slices.ContainsFunc(fn.Params, func(p *ssa.Parameter) bool { return len(*p.Referrers()) > 0 }) {
		return nil
	}
	g := st.graphOf(fn)
	captured := func(fv *ssa.FreeVar) bool {
		return !g.closureBindingSkipped(mc, slices.Index(g.fn.FreeVars, fv))
	}
	w := &heldWalk{st: st, active: map[ssa.Value]bool{}, captured: captured}
	type filled struct {
		call *ssa.Call
		held []HeldPlace
	}
	var calls []filled
	orders := false
	seen := map[*ssa.Function]bool{}
	for _, fn := range g.funcs() {
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			call, ok := ins.(*ssa.Call)
			if ok && g.inlineSites[ins] != nil || orders {
				return
			}
			if ok && call.Call.StaticCallee() != nil {
				callee, args := call.Call.StaticCallee(), call.Call.Args
				fills := false
				for i, a := range args {
					fills = fills || !st.cls.Shareable(a.Type()) && st.fillsResult(callee, i)
				}
				var held []HeldPlace
				for k := range call.Call.Signature().Results().Len() {
					if fills {
						for _, h := range w.fromCallee(g, callee, k, args) {
							h.Result = k
							held = append(held, h)
						}
					}
				}
				if len(held) > 0 {
					calls = append(calls, filled{call, held})
					return
				}
			}
			orders = insMayOrder(ins, seen)
		})
	}
	if orders || len(calls) == 0 {
		return nil
	}
	asks := &heldAsks{}
	var picks *picked
	if certain {
		asks = st.sureAsks()
		made := map[ssa.Value]bool{}
		for _, c := range calls {
			made[c.call] = true
			for k := range c.call.Call.Signature().Results().Len() {
				for _, r := range resultsOf(c.call, k) {
					made[r] = true
				}
			}
		}
		params := make([]rune, len(fn.Params))
		for i := range params {
			params[i] = rune(i)
		}
		picks = st.newPicked(g, params, made, false, recovers)
	}
	for _, c := range calls {
		if certain && slices.ContainsFunc(c.call.Call.Args, func(a ssa.Value) bool {
			held, _ := w.of(g, a)
			_, captured := whole(held)
			return picks.other(a) || !captured && picks.leadsToOther(a)
		}) {
			continue // it may return another part to each
		}
		for k := range c.call.Call.Signature().Results().Len() {
			var places []string
			for _, h := range c.held {
				if h.Result == k {
					places = append(places, h.Path)
				}
			}
			for _, r := range resultsOf(c.call, k) {
				if st.writesHeld(g, c.call, r, places, captured, asks, picks) {
					return c.call.Call.StaticCallee()
				}
			}
		}
	}
	return nil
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

// mayOrder reports whether fn does something that may order it with another goroutine, or calls what may. A function
// whose body is not in sight may, unless it is of a package that is known to order nothing (ordersNothing).
func mayOrder(fn *ssa.Function, seen map[*ssa.Function]bool) bool {
	if seen[fn] {
		return false
	}
	seen[fn] = true
	if len(fn.Blocks) == 0 {
		return true
	}
	found := false
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) { found = found || insMayOrder(ins, seen) })
	return found
}

// ordersNothing are packages whose functions wait for nothing, except in a function or a method they are handed.
// Sleeping orders nothing either.
var ordersNothing = map[string]bool{
	"bytes": true, "errors": true, "fmt": true, "math": true, "math/bits": true, "strconv": true, "strings": true,
	"time": true, "unicode": true, "unicode/utf8": true,
}

// insMayOrder is mayOrder of one instruction. A WaitGroup's Add, Done and Go order it with the one that waits, which
// is neither of two that are started together.
func insMayOrder(ins ssa.Instruction, seen map[*ssa.Function]bool) bool {
	if _, send := ins.(*ssa.Send); send || isSync(ins) {
		return true
	}
	call, ok := ins.(ssa.CallInstruction)
	if !ok {
		return false
	}
	cc := call.Common()
	if b, ok := cc.Value.(*ssa.Builtin); ok {
		return b.Name() == "close"
	}
	callee := cc.StaticCallee()
	if callee == nil {
		return true // a function value or a method of an interface: it may be anything
	}
	if obj, ok := callee.Object().(*types.Func); ok && obj.Pkg() != nil {
		switch obj.FullName() {
		case "(*sync.WaitGroup).Add", "(*sync.WaitGroup).Done", "(*sync.WaitGroup).Go":
			return false
		}
		if ordersNothing[obj.Pkg().Path()] {
			return slices.ContainsFunc(cc.Args, func(a ssa.Value) bool {
				_, isFunc := a.Type().Underlying().(*types.Signature)
				return isFunc
			})
		}
	}
	return mayOrder(callee, seen)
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
	// call is the call of the parameter, in fn or in the literal that ins starts, if it is not ins that calls it.
	call ssa.CallInstruction
	// given: call does not call the parameter, but a function that is given it.
	given bool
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
					given := ref.Common().Value != v
					if given || slices.Contains(ref.Common().Args, v) {
						all = false
					} else if _, ok := ref.(*ssa.Go); ok {
						all = false
					}
					waits := false
					ssautil.ForEachInstr(ref.Parent(), func(ins ssa.Instruction) {
						// What the literal closes or unlocks, another waits for.
						if b, ok := ins.(ssa.CallInstruction); ok {
							if b, ok := b.Common().Value.(*ssa.Builtin); ok && b.Name() == "close" {
								return
							}
						}
						waits = waits || ins != ref && insMayOrder(ins, map[*ssa.Function]bool{})
					})
					add(paramRun{ins: at, spawn: true, waits: waits, call: ref, given: given})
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
			if sum.handsToSeveral(i) {
				out = append(out, ParamPair{i, i})
			}
			continue
		}
		var all bool
		runs[i], all = st.runsOfParam(fn, i)
		again := func(r paramRun) bool {
			return ssautil.ReachableAfter(r.ins)(r.ins) || r.callee != nil && slices.Contains(st.runsTogether(r.callee), ParamPair{r.arg, r.arg})
		}
		if sum.spawns(i) && (!all || slices.ContainsFunc(runs[i], func(r paramRun) bool { return r.ins != runs[i][0].ins || again(r) })) {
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

// runsAtOnce returns FuncFact.AtOnce of fn. A function that is given the parameter may lock, wait or use a sync.Once
// around the call, so only a run by fn itself counts, or a callee that runs it at once in one call.
func (st *state) runsAtOnce(fn *ssa.Function) []ParamPair {
	fn = canonicalBodyFn(fn)
	if len(fn.Blocks) == 0 {
		var f FuncFact
		if obj, ok := fn.Object().(*types.Func); ok && obj.Pkg() != st.pass.Pkg && st.pass.ImportObjectFact(obj.Origin(), &f) && !f.Unknown {
			return f.AtOnce
		}
		return nil
	}
	if out, ok := st.atOnce[fn]; ok {
		return out
	}
	if st.atOnce == nil {
		st.atOnce = map[*ssa.Function][]ParamPair{}
	}
	st.atOnce[fn] = nil // what a recursive call finds
	var out []ParamPair
	for _, p := range st.runsTogether(fn) {
		if p.A != p.B {
			continue
		}
		runs, _ := st.runsOfParam(fn, p.A)
		direct := slices.DeleteFunc(slices.Clone(runs), func(r paramRun) bool { return r.callee != nil || r.given })
		if seenTogether(direct, direct) || slices.ContainsFunc(runs, func(r paramRun) bool {
			return r.callee != nil && slices.Contains(st.runsAtOnce(r.callee), ParamPair{r.arg, r.arg})
		}) {
			out = append(out, p)
		}
	}
	st.atOnce[fn] = out
	return out
}

// What a function does for certain with a parameter that is a function (FuncFact.Runs): on every way through it, with
// nothing before that which may order two goroutines or change what a later call does.
const (
	runsIt        = 1 + iota // it calls it, or starts it and may wait for that
	startsIt                 // it starts it on another goroutine, and waits for nothing after that
	startsSeveral            // on several goroutines, with no wait between the starts

	recoverBit = 4 // added to one of these: where it is called, a recover may keep the program going if it panics
)

// certainRuns returns what fn does for certain with its parameter i, or 0.
func (st *state) certainRuns(fn *ssa.Function, i int) byte {
	if runs := st.certainRunsAll(fn); i < len(runs) {
		return runs[i]
	}
	return 0
}

// certainRunsIn is certainRuns for a call of fn with args. It is 0 if one of these is a count that is not known to be two or
// more, or a small list (several.go): each(1, f) starts one goroutine, and each(0, f) none. In a helper a count that is a
// parameter is asked about where the helper is called.
func (st *state) certainRunsIn(fn *ssa.Function, i int, args []ssa.Value, inHelper bool) byte {
	how := st.certainRuns(fn, i)
	if how&^recoverBit == startsSeveral && slices.ContainsFunc(args, st.newSeveral(inHelper).argMayBeOne) {
		return 0
	}
	return how
}

// certainRunsAll returns FuncFact.Runs of fn.
func (st *state) certainRunsAll(fn *ssa.Function) []byte {
	if fn = fillBody(fn); fn == nil {
		return nil
	}
	if len(fn.Blocks) == 0 {
		var f FuncFact
		if obj := ssaFuncObj(fn); obj != nil && obj.Pkg() != st.pass.Pkg && st.pass.ImportObjectFact(obj, &f) && !f.Unknown {
			return f.Runs
		}
		return nil
	}
	var out []byte
	for i, p := range fn.Params {
		if !isFunc(p.Type()) {
			continue
		}
		if how := st.certainRunsOf(fn, p); how != 0 {
			out = append(out, make([]byte, i+1-len(out))...)
			out[i] = how
		}
	}
	return out
}

// certainRunsOf is certainRuns for v, a parameter of fn or a variable that it captured.
func (st *state) certainRunsOf(fn *ssa.Function, v ssa.Value) byte {
	return remember(&st.certain, v, func() byte {
		type run struct {
			ins ssa.CallInstruction
			how byte
		}
		var runs []run
		recovers := byte(0)
		if recoversIn(fn) {
			recovers = recoverBit
		}
		from := map[*ssa.BasicBlock]int{} // where in a block something is done that is not known to be harmless
		var after []*ssa.BasicBlock
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			if call, ok := ins.(ssa.CallInstruction); ok {
				if how := st.certainRunBy(call, v); how != 0 {
					recovers |= how & recoverBit
					runs = append(runs, run{call, how &^ recoverBit})
					return
				}
			}
			if _, found := from[ins.Block()]; !found && !harmless(ins) {
				from[ins.Block()] = ssautil.IndexIn(ins)
				after = append(after, ins.Block().Succs...)
			}
		})
		if len(runs) == 0 {
			return 0
		}
		for len(after) > 0 {
			b := after[len(after)-1]
			if after = after[:len(after)-1]; from[b] != -1 {
				from[b] = -1
				after = append(after, b.Succs...)
			}
		}
		always := map[*ssa.BasicBlock]bool{}
		for _, b := range passedAlways(fn.Blocks[0]) {
			always[b] = true
		}
		var first ssa.Instruction                      // the first start
		loops := map[*ssa.BasicBlock]*ssa.BasicBlock{} // caches everyRound
		bodies := map[*ssa.BasicBlock]map[*ssa.BasicBlock]bool{}
		found := byte(0)
		runs = slices.DeleteFunc(runs, func(r run) bool {
			if at, bad := from[r.ins.Block()]; bad && at < ssautil.IndexIn(r.ins) {
				return true
			}
			b := r.ins.Block()
			looped := !always[b]
			if looped && !always[remember(&loops, b, func() *ssa.BasicBlock { return st.everyRound(b, bodies) })] {
				return true
			}
			if looped && r.how != startsIt {
				return true // how often it is done may be another number at each call, or none
			}
			if looped {
				r.how = startsSeveral
			}
			found = max(found, r.how)
			if r.how == startsIt && (first == nil || ssautil.Dominates(r.ins, first)) {
				first = r.ins
			}
			return false
		})
		if found == 0 {
			return 0
		}
		if found != startsIt {
			return found | recovers
		}
		if slices.ContainsFunc(runs, func(r run) bool { return r.ins != first && ssautil.Dominates(first, r.ins) }) {
			return startsSeveral | recovers
		}
		later := ssautil.ReachableAfter(first)
		seen := map[*ssa.Function]bool{}
		waits := false
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			_, isGo := ins.(*ssa.Go)
			_, deferred := ins.(*ssa.Defer)
			waits = waits || !isGo && !harmless(ins) && (deferred || later(ins)) && insMayOrder(ins, seen)
		})
		if waits {
			return runsIt | recovers
		}
		return startsIt | recovers
	})
}

// certainRunBy returns what call does with v, a parameter of its function or a variable that it captured, or 0.
func (st *state) certainRunBy(call ssa.CallInstruction, v ssa.Value) byte {
	// is reports whether x is v. A variable that a literal captured is a pointer to it, as is what holds a parameter
	// that a literal captures. Variables may be set from each other in a circle: known has those that were looked at.
	var is, holds func(x ssa.Value) bool
	var known map[*ssa.Alloc]bool
	is = func(x ssa.Value) bool {
		switch y := x.(type) {
		case *ssa.ChangeType:
			return is(y.X)
		case *ssa.UnOp:
			return y.Op == token.MUL && holds(y.X)
		}
		return x == v && isFunc(v.Type())
	}
	holds = func(x ssa.Value) bool {
		if cell, ok := x.(*ssa.Alloc); ok && isFunc(pointedTo(cell.Type())) {
			return remember(&known, cell, func() bool {
				stores := usesOfCell(cell).stores
				return len(stores) == 1 && is(stores[0].Val)
			})
		}
		return x == v && !isFunc(v.Type())
	}
	if _, deferred := call.(*ssa.Defer); deferred {
		return 0
	}
	cc := call.Common()
	target, args := cc.Value, cc.Args
	_, starts := call.(*ssa.Go)
	callee := cc.StaticCallee()
	if obj := ssaFuncObj(callee); obj != nil && obj.FullName() == "(*sync.WaitGroup).Go" && !starts {
		if len(args) != 2 {
			return 0 // a method value
		}
		target, args, starts = args[1], nil, true
		callee, _ = target.(*ssa.Function)
	}
	how, recovers := byte(0), byte(0)
	also := func(more byte) {
		how, recovers = max(how, more&^recoverBit), recovers|more&recoverBit
	}
	if is(target) {
		how = runsIt
	}
	for k, a := range args {
		if callee != nil && is(a) {
			also(st.certainRunsIn(callee, k, args, true))
		}
	}
	if mc := unwrapClosureArg(target); mc != nil {
		fn := mc.Fn.(*ssa.Function)
		for j, b := range mc.Bindings {
			if len(fn.Blocks) > 0 && (is(b) || holds(b)) {
				also(st.certainRunsOf(fn, fn.FreeVars[j]))
			}
		}
	}
	if starts && how != 0 {
		how = max(how, startsIt)
	}
	return how | recovers
}

// harmless reports whether ins is known to order no goroutine and to change nothing that a later call may ask: it is
// what a helper does around a function that it starts, on a WaitGroup, for a panic or to log.
func harmless(ins ssa.Instruction) bool {
	switch x := ins.(type) {
	case *ssa.MapUpdate, *ssa.Send, *ssa.Select:
		return false
	case *ssa.UnOp:
		return x.Op != token.ARROW
	case *ssa.Store:
		addr := x.Addr
		for {
			switch y := addr.(type) {
			case *ssa.FieldAddr:
				addr = y.X
			case *ssa.IndexAddr:
				addr = y.X
			default:
				_, local := addr.(*ssa.Alloc)
				return local
			}
		}
	case *ssa.Go:
		return true
	case ssa.CallInstruction:
		cc := x.Common()
		if b, ok := cc.Value.(*ssa.Builtin); ok {
			return slices.Contains([]string{"cap", "len", "max", "min", "print", "println", "recover", "ssa:wrapnilchk"}, b.Name())
		}
		callee := cc.StaticCallee()
		if callee == nil {
			return false
		}
		if _, deferred := x.(*ssa.Defer); deferred && callee.Parent() != nil {
			ok := true
			ssautil.ForEachInstr(callee, func(ins ssa.Instruction) {
				_, deferred := ins.(*ssa.Defer)
				ok = ok && !deferred && harmless(ins)
			})
			return ok
		}
		obj := ssaFuncObj(callee)
		if obj == nil || obj.Pkg() == nil {
			return false
		}
		switch obj.FullName() {
		case "(*sync.WaitGroup).Add", "(*sync.WaitGroup).Done", "(*sync.WaitGroup).Go":
			return true
		}
		switch obj.Pkg().Path() {
		case "fmt", "log":
			return strings.HasPrefix(obj.Name(), "Print")
		case "log/slog":
			return slices.Contains([]string{"Debug", "Info", "Warn", "Error"}, obj.Name())
		}
		return false
	}
	return true
}

// everyRound returns the block before the innermost loop around b, or its start, if b runs in each round of it and only
// what the loop counts, or ranges over, says how many there are. Else it returns nil. bodies has the loops that were looked
// at, by their start.
func (st *state) everyRound(b *ssa.BasicBlock, bodies map[*ssa.BasicBlock]map[*ssa.BasicBlock]bool) *ssa.BasicBlock {
	for head := b; head != nil; head = head.Idom() {
		var last []*ssa.BasicBlock
		for _, pred := range head.Preds {
			if head.Dominates(pred) {
				last = append(last, pred)
			}
		}
		if len(last) == 0 {
			continue
		}
		in := bodies[head]
		if in == nil {
			in = map[*ssa.BasicBlock]bool{head: true}
			for todo := slices.Clone(last); len(todo) > 0; {
				x := todo[len(todo)-1]
				if todo = todo[:len(todo)-1]; !in[x] {
					in[x] = true
					todo = append(todo, x.Preds...)
				}
			}
			bodies[head] = in
		}
		if !in[b] {
			continue
		}
		if slices.ContainsFunc(last, func(x *ssa.BasicBlock) bool { return !b.Dominates(x) }) {
			return nil
		}
		var end *ssa.BasicBlock
		for x := range in {
			if len(x.Succs) == 0 || slices.ContainsFunc(x.Succs, func(s *ssa.BasicBlock) bool { return !in[s] }) {
				if end != nil {
					return nil
				}
				end = x
			}
		}
		if end == nil || end != head && !slices.Contains(last, end) {
			return nil
		}
		limit, counts := st.countsRounds(head, end, in)
		if !counts {
			return nil
		}
		// for range n asks before the loop whether there is a first round.
		if before := head.Idom(); slices.Contains(last, end) && before != nil && limit != nil {
			if test, ok := lastInstr(before).(*ssa.If); ok {
				if cmp, ok := test.Cond.(*ssa.BinOp); ok && cmp.Y == limit && before.Succs[0] == head {
					if _, ok := cmp.X.(*ssa.Const); ok {
						return before
					}
				}
			}
		}
		return head
	}
	return nil
}

// countsRounds reports whether the test at the end of the block end of the loop in, which starts at head, is one of its
// count against limit, or of whether a range has more.
func (st *state) countsRounds(head, end *ssa.BasicBlock, in map[*ssa.BasicBlock]bool) (limit ssa.Value, ok bool) {
	test, ok := lastInstr(end).(*ssa.If)
	if !ok {
		return nil, false
	}
	if more, ok := test.Cond.(*ssa.Extract); ok {
		next, ranges := more.Tuple.(*ssa.Next)
		if !ranges || more.Index != 0 {
			return nil, false
		}
		over, ok := next.Iter.(*ssa.Range)
		return nil, ok && st.newSeveral(true).of(over.X)
	}
	cmp, ok := test.Cond.(*ssa.BinOp)
	if !ok || cmp.Op == token.EQL {
		return nil, false
	}
	step := func(e, of ssa.Value) bool {
		b, ok := e.(*ssa.BinOp)
		return ok && b.X == of && (b.Op == token.ADD || b.Op == token.SUB)
	}
	count := cmp.X
	stepped := false
	if b, ok := count.(*ssa.BinOp); ok && step(b, b.X) {
		count, stepped = b.X, true
	}
	if load, ok := count.(*ssa.UnOp); ok && load.Op == token.MUL {
		count = load.X // a variable that each round has for itself
	}
	phi, ok := count.(*ssa.Phi)
	if !ok || phi.Block() != head {
		return nil, false
	}
	var first ssa.Value
	byOne := true
	for i, e := range phi.Edges {
		if in[head.Preds[i]] {
			if !step(e, phi) && !nextRound(phi, e) {
				return nil, false
			}
			byOne = byOne && (isStep(e, phi) || nextRound(phi, e))
			continue
		}
		if cell, ok := e.(*ssa.Alloc); ok {
			if stores := usesOfCell(cell).stores; len(stores) > 0 {
				e = stores[0].Val
			}
		}
		first = e
	}
	// A count may also be of a type that has no whole numbers, or that is a type parameter.
	from, known := constInt(first)
	if !known || !byOne {
		return nil, false
	}
	if to, isConst := cmp.Y.(*ssa.Const); isConst {
		last, known := constInt(to)
		if !known {
			return nil, false
		}
		rounds := last - from
		if rounds < 0 {
			rounds = -rounds
		}
		if stepped && end == head {
			rounds-- // for i := range [4]int{} counts from -1
		}
		return to, rounds != 0 && rounds != 1
	}
	// for i := 1; i < n; i++ and for i := 0; i < n; i += k may have one round where n is two or more.
	if from > 0 || !st.newSeveral(true).of(cmp.Y) {
		return nil, false
	}
	to, made := cmp.Y.(ssa.Instruction)
	return cmp.Y, !made || !in[to.Block()] // the same in each round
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
			switch ins.(type) {
			case *ssa.Go, *ssa.Defer: // runs on another goroutine, or later
				continue
			}
			if insMayOrder(ins, map[*ssa.Function]bool{}) {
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

// handsToSeveral reports whether what n leads to is seen to go to more than one goroutine, or is not seen to go to one
// only: it is handed over in two places, in a loop, or to what may hand it on.
func (g *graph) handsToSeveral(n *node) bool {
	reg := g.region(n)
	var first ssa.Instruction
	for c := range reg {
		for _, e := range c.Data {
			if e.kind != evTransfer {
				continue
			}
			if e.instr == nil || first != nil && first != e.instr {
				return true
			}
			first = e.instr
		}
	}
	for ins := first; ins != nil; {
		if ssautil.ReachableAfter(ins)(ins) {
			return true
		}
		site := g.inlineCallee[ins.Parent()]
		if site == nil {
			break
		}
		if site.isRange {
			return true
		}
		ins = site.call
	}
	call, ok := first.(ssa.CallInstruction)
	return ok && g.givenOn(call, reg)
}

// givenOn reports whether what call starts, or the function it calls, may give memory of reg to one more goroutine.
func (g *graph) givenOn(call ssa.CallInstruction, reg map[*node]bool) bool {
	in := func(v ssa.Value) bool {
		n := g.val(v)
		return n != nil && reg[n.Find()]
	}
	// started is for a function that call starts. One that is a parameter is asked where it is passed.
	started := func(v ssa.Value) bool {
		mc := unwrapClosureArg(v)
		if mc == nil && paramFlowIndex(v, canonicalBodyFn(g.fn)) >= 0 {
			return false
		}
		if mc == nil {
			_, named := v.(*ssa.Function)
			return !named
		}
		fn := mc.Fn.(*ssa.Function)
		if isBoundMethodWrapper(fn) {
			m := methodBehind(fn)
			return m == nil || g.summary(m).crosses(0)
		}
		sum := g.summary(fn)
		for j, b := range mc.Bindings {
			if in(b) && sum.transfersFree(j) {
				return true
			}
		}
		return false
	}
	cc := call.Common()
	_, isGo := call.(*ssa.Go)
	if in(cc.Value) && (cc.IsInvoke() || isGo && started(cc.Value)) {
		return true
	}
	sp, spawns := spawnOf(call)
	callee := cc.StaticCallee()
	for i, a := range cc.Args {
		switch {
		case !in(a):
		case spawns && !isGo && sp.isCallbackValue(a):
			if started(a) {
				return true
			}
		case callee == nil:
			return true
		case isGo:
			if g.summary(callee).crosses(i) {
				return true
			}
		case g.summary(callee).spawns(i):
			if g.summary(callee).handsToSeveral(i) || started(a) {
				return true
			}
		case g.summary(callee).handsToSeveral(i):
			return true
		}
	}
	return false
}

// runsApart returns FuncFact.Apart of fn.
func (st *state) runsApart(fn *ssa.Function) []ParamPair {
	fn = canonicalBodyFn(fn)
	if fn == nil {
		return nil
	}
	if out, ok := st.apart[fn]; ok {
		return out
	}
	if st.apart == nil {
		st.apart = map[*ssa.Function][]ParamPair{}
	}
	st.apart[fn] = nil // what a recursive call finds
	if len(fn.Blocks) == 0 {
		var f FuncFact
		if obj, ok := fn.Object().(*types.Func); ok && obj.Pkg() != st.pass.Pkg && st.pass.ImportObjectFact(obj.Origin(), &f) && !f.Unknown {
			st.apart[fn] = f.Apart
		}
		return st.apart[fn]
	}
	var out []ParamPair
	for _, p := range st.runsTogether(fn) {
		if p.A != p.B {
			continue
		}
		runs, all := st.runsOfParam(fn, p.A)
		if !all || len(runs) != 1 || !runs[0].spawn {
			continue
		}
		r := runs[0]
		if r.callee != nil {
			if !ssautil.ReachableAfter(r.ins)(r.ins) {
				for _, q := range st.runsApart(r.callee) {
					if q.A == r.arg {
						out = append(out, ParamPair{p.A, q.B})
					}
				}
			}
			continue
		}
		call := r.call
		if start, ok := r.ins.(*ssa.Go); ok && call == nil {
			call = start
		}
		if call == nil {
			continue
		}
		for k, a := range call.Common().Args {
			if newEachTime(r.ins, a) {
				out = append(out, ParamPair{p.A, k})
			}
		}
	}
	st.apart[fn] = out
	return out
}

// newEachTime reports whether v, a value at start or in the literal that start starts, is a loop's count that is never
// the same at two runs of start in one call of the function.
func newEachTime(start ssa.Instruction, v ssa.Value) bool {
	if p, ok := v.(*ssa.Parameter); ok && p.Parent() != start.Parent() {
		site, ok := start.(*ssa.Go) // go func(i int) { f(i) }(i)
		if !ok || site.Call.StaticCallee() != p.Parent() {
			return false
		}
		v = site.Call.Args[slices.Index(p.Parent().Params, p)]
	}
	if load, ok := v.(*ssa.UnOp); ok && load.Op == token.MUL {
		fv, ok := load.X.(*ssa.FreeVar)
		if !ok || !onlyLoaded(fv) {
			return false
		}
		mc := closureStartedBy(start, fv.Parent())
		if mc == nil {
			return false
		}
		switch cell := mc.Bindings[slices.Index(fv.Parent().FreeVars, fv)].(type) {
		case *ssa.Alloc: // a variable of the round
			uses := usesOfCell(cell)
			if uses.open || len(uses.stores) != 1 || uses.stores[0].Parent() != start.Parent() || !passesEachTime(start, cell) {
				return false
			}
			v = uses.stores[0].Val
		case *ssa.Phi: // for i := 0; i < n; i++, which copies i for each round
			return countsUp(start, cell, func(e ssa.Value) bool { return nextRound(cell, e) })
		default:
			return false
		}
	}
	if b, ok := v.(*ssa.BinOp); ok {
		phi, _ := b.X.(*ssa.Phi)
		if phi == nil || !isStep(b, phi) {
			return false
		}
		v = phi
	}
	phi, ok := v.(*ssa.Phi)
	return ok && countsUp(start, phi, func(e ssa.Value) bool { return isStep(e, phi) })
}

// countsUp reports whether phi is a new one at each run of start: next holds for what it is after each round, and the
// loop is not entered a second time.
func countsUp(start ssa.Instruction, phi *ssa.Phi, next func(ssa.Value) bool) bool {
	if phi.Parent() != start.Parent() || !passesEachTime(start, phi) {
		return false
	}
	again := ssautil.ReachableAfter(start)
	steps := token.ILLEGAL
	for i, e := range phi.Edges {
		pred := phi.Block().Preds[i]
		if !again(pred.Instrs[len(pred.Instrs)-1]) {
			continue // enters the loop
		}
		op := stepOf(e)
		if !next(e) || steps != token.ILLEGAL && op != steps {
			return false
		}
		steps = op
	}
	return true
}

// stepOf returns whether e, or what was last stored in the variable e, is one more (ADD) or one less (SUB).
func stepOf(e ssa.Value) token.Token {
	if cell, ok := e.(*ssa.Alloc); ok {
		if stores := usesOfCell(cell).stores; len(stores) > 0 {
			e = stores[len(stores)-1].Val
		}
	}
	if b, ok := e.(*ssa.BinOp); ok {
		return b.Op
	}
	return token.ILLEGAL
}

// isStep reports whether e is of+1 or of-1, in a type that does not wrap around in practice.
func isStep(e, of ssa.Value) bool {
	b, ok := e.(*ssa.BinOp)
	if !ok || b.X != of || b.Op != token.ADD && b.Op != token.SUB {
		return false
	}
	t, ok := b.Type().Underlying().(*types.Basic)
	if !ok {
		return false // a type parameter
	}
	switch t.Kind() {
	case types.Int, types.Int32, types.Int64, types.Uint, types.Uint32, types.Uint64, types.Uintptr:
	default:
		return false
	}
	c, ok := b.Y.(*ssa.Const)
	return ok && c.Value != nil && c.Value.ExactString() == "1"
}

// nextRound reports whether e is the variable of the next round of a loop whose variable is phi: a copy, and then one
// more or one less.
func nextRound(phi *ssa.Phi, e ssa.Value) bool {
	cell, ok := e.(*ssa.Alloc)
	if !ok {
		return false
	}
	loadOf := func(v, addr ssa.Value) bool {
		load, ok := v.(*ssa.UnOp)
		return ok && load.Op == token.MUL && load.X == addr
	}
	var stores []*ssa.Store
	for _, ref := range *cell.Referrers() {
		switch ref := ref.(type) {
		case *ssa.DebugRef, *ssa.UnOp:
		case *ssa.Store:
			if ref.Addr != cell || ref.Block() != cell.Block() {
				return false
			}
			stores = append(stores, ref)
		case *ssa.Phi:
			if ref != phi {
				return false
			}
		default:
			return false
		}
	}
	for _, ref := range *phi.Referrers() { // the round changes it in no other way
		switch ref := ref.(type) {
		case *ssa.DebugRef, *ssa.UnOp:
		case *ssa.MakeClosure:
			if !onlyLoaded(ref.Fn.(*ssa.Function).FreeVars[slices.Index(ref.Bindings, ssa.Value(phi))]) {
				return false
			}
		default:
			return false
		}
	}
	if len(stores) != 2 || ssautil.IndexIn(stores[0]) > ssautil.IndexIn(stores[1]) || !loadOf(stores[0].Val, phi) {
		return false
	}
	b, ok := stores[1].Val.(*ssa.BinOp)
	return ok && loadOf(b.X, cell) && isStep(b, b.X)
}

func onlyLoaded(fv *ssa.FreeVar) bool {
	for _, ref := range *fv.Referrers() {
		if load, ok := ref.(*ssa.UnOp); ok && load.Op == token.MUL {
			continue
		}
		if _, dbg := ref.(*ssa.DebugRef); !dbg {
			return false
		}
	}
	return true
}

// closureStartedBy returns the literal fn as start starts it.
func closureStartedBy(start ssa.Instruction, fn *ssa.Function) *ssa.MakeClosure {
	for _, op := range start.Operands(nil) {
		if mc, ok := (*op).(*ssa.MakeClosure); ok && mc.Fn == fn {
			return mc
		}
	}
	return nil
}

// passesEachTime reports whether via runs between any two runs of start.
func passesEachTime(start, via ssa.Instruction) bool {
	if via.Block() == start.Block() {
		return ssautil.IndexIn(via) < ssautil.IndexIn(start)
	}
	seen := map[*ssa.BasicBlock]bool{via.Block(): true}
	stack := slices.Clone(start.Block().Succs)
	for len(stack) > 0 {
		b := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[b] {
			continue
		}
		if b == start.Block() {
			return false
		}
		seen[b] = true
		stack = append(stack, b.Succs...)
	}
	return true
}
