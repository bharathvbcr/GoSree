package ownership

import (
	"go/token"
	"go/types"
	"maps"
	"slices"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// fillsResult reports whether a function literal that fn calls where it is written puts memory of parameter i into
// something that fn returns, as in
//
//	func (c *Config) View() *View { v := &View{}; func() { v.Labels = c.Labels }(); return v }
//
// or fn hands the parameter to a function that does. The literal is looked at in place, so the parameter counts as
// linked to the result, and not as kept. For guarded memory that is not enough: what is returned leads to it.
// The body of a range over a function is such a literal too. A store by fn itself is none, but where fn is a literal.
//
// Functions that call each other are decided together: each starts as one that fills nothing, and whenever a
// parameter is found to fill a result, the calls of its function are looked at, once.
func (st *state) fillsResult(fn *ssa.Function, i int) bool {
	return slices.Contains(st.filledBy(fn, i), toResult)
}

// fillsArgument is fillsResult for a parameter that is put into memory of another one, as c is by
//
//	func fill(v *View, c *Config) { func() { v.Labels = c.Labels }() }
//
// It is not said into which: the summary has the parameters that are linked.
func (st *state) fillsArgument(fn *ssa.Function, i int) bool {
	return slices.ContainsFunc(st.filledBy(fn, i), func(to int) bool { return to != toResult })
}

// fillsReturned reports whether call puts memory of argument i into another argument, and the function that call is in,
// or the one around it if it is in a literal that is called in place, returns memory of that one.
func (st *state) fillsReturned(call *ssa.Call, i int) bool {
	callee := call.Call.StaticCallee()
	for _, to := range st.filledBy(callee, i) {
		if to == toResult || to >= len(call.Call.Args) {
			continue
		}
		if _, guarded := st.slotOf(call.Call.Args[to]); guarded {
			continue
		}
		fn := call.Parent()
		for fn.Parent() != nil && st.graphOf(fn.Parent()).inlineCallee[fn] != nil {
			fn = fn.Parent()
		}
		g := st.graphOf(fn)
		returned := st.returnedFrom(g)
		for n := range st.reachedFrom(g, call.Call.Args[to]) {
			if returned[n] {
				return true
			}
		}
	}
	return false
}

// returnedFrom returns the classes of the memory that the results of g.fn lead to.
func (st *state) returnedFrom(g *graph) map[*node]bool {
	out := map[*node]bool{}
	ssautil.ForEachInstr(g.fn, func(ins ssa.Instruction) {
		if ret, ok := ins.(*ssa.Return); ok {
			for _, r := range ret.Results {
				if !st.cls.Shareable(r.Type()) {
					maps.Copy(out, st.reachedFrom(g, r))
				}
			}
		}
	})
	return out
}

// toResult stands for the results where others are parameters.
const toResult = -1

// filledBy returns what fn, or a literal in it, puts memory of parameter i into: toResult, and other parameters.
func (st *state) filledBy(fn *ssa.Function, i int) []int {
	fn = fillBody(fn)
	if len(fn.Blocks) == 0 {
		return st.filledFar(fn, i)
	}
	if st.fills == nil {
		st.fills = &fillState{st: st, params: map[*ssa.Function][][]int{}, sites: map[*ssa.Function][]fillSite{}}
	}
	st.fills.look(fn)
	if filled := st.fills.params[fn]; i < len(filled) {
		return filled[i]
	}
	return nil
}

// filledFar is filledBy for a function of another package.
func (st *state) filledFar(fn *ssa.Function, i int) []int {
	obj := ssaFuncObj(fn)
	if obj == nil || obj.Pkg() == nil || obj.Pkg() == st.pass.Pkg {
		return nil
	}
	var f FuncFact
	if !st.pass.ImportObjectFact(obj, &f) || i >= len(f.Proven) {
		return nil
	}
	var out []int
	if f.Proven[i]&argFills != 0 {
		out = append(out, toResult)
	}
	params := obj.Signature().Params().Len()
	if obj.Signature().Recv() != nil {
		params++
	}
	if params+i < len(f.Proven) && f.Proven[params+i]&argFills != 0 {
		for _, l := range f.Links {
			switch {
			case l.A == l.B:
			case l.A == i && l.B < params:
				out = append(out, l.B)
			case l.B == i:
				out = append(out, l.A)
			}
		}
	}
	return out
}

// fillBody returns the function that has the body of fn, with the same parameters.
func fillBody(fn *ssa.Function) *ssa.Function {
	if m := methodBehind(fn); m != nil && !isBoundMethodWrapper(fn) {
		fn = m
	}
	return canonicalBodyFn(fn)
}

// fillState is what is known for filledBy: for each function that was looked at, what each parameter fills, and for each
// function, which calls of it were met.
type fillState struct {
	st     *state
	params map[*ssa.Function][][]int
	sites  map[*ssa.Function][]fillSite
	unseen []*ssa.Function // met, and still to be looked at
	found  []filled        // parameters whose calls are still to be looked at
}

type filled struct {
	fn    *ssa.Function
	i, to int
}

type fillSite struct {
	in   *fillFunc
	call *ssa.Call
}

// fillFunc is what does not change in one function while others are looked at.
type fillFunc struct {
	fn    *ssa.Function
	g     *graph
	sinks []*fillSink
	from  map[*node][]int // the parameters that lead to a class
}

// fillSink is something that may be filled.
type fillSink struct {
	to      int            // toResult, or a parameter
	reached map[*node]bool // what a returned value, or the parameter, leads to
	marked  map[*node]bool // the classes whose parameters are known to fill it
}

// look decides fn and all functions that it calls, directly or not.
func (s *fillState) look(fn *ssa.Function) {
	if _, ok := s.params[fn]; ok {
		return
	}
	s.unseen = append(s.unseen, fn)
	for len(s.unseen) > 0 {
		fn := s.unseen[len(s.unseen)-1]
		s.unseen = s.unseen[:len(s.unseen)-1]
		if _, ok := s.params[fn]; !ok {
			s.params[fn] = make([][]int, len(fn.Params))
			s.scan(fn)
		}
	}
	for len(s.found) > 0 {
		f := s.found[len(s.found)-1]
		s.found = s.found[:len(s.found)-1]
		for _, site := range s.sites[f.fn] {
			s.handsOn(site, f.i, f.to)
		}
	}
}

// mayFill reports whether a function with these parameters or arguments, and results, can put memory of one into another
// or into a result.
func mayFill[V ssa.Value](s *fillState, params []V, results *types.Tuple) bool {
	n := 0
	for _, p := range params {
		if !s.st.cls.Shareable(p.Type()) {
			n++
		}
	}
	return n > 1 || n == 1 && results.Len() > 0 && !s.st.cls.Shareable(results)
}

// scan finds what the literals in fn put into its results and parameters, and the calls through which another function
// may.
func (s *fillState) scan(fn *ssa.Function) {
	st := s.st
	if !mayFill(s, fn.Params, fn.Signature.Results()) {
		return
	}
	g := st.graphOf(fn)
	f := &fillFunc{fn: fn, g: g, from: map[*node][]int{}}
	returned := st.returnedFrom(g)
	if len(returned) > 0 {
		f.sinks = append(f.sinks, &fillSink{toResult, returned, map[*node]bool{}})
	}
	for i, p := range fn.Params {
		if !st.cls.Shareable(p.Type()) {
			reached := s.st.reachedFrom(g, p)
			for n := range reached {
				f.from[n] = append(f.from[n], i)
			}
			f.sinks = append(f.sinks, &fillSink{i, reached, map[*node]bool{}})
		}
	}
	// What an iterator hands to the body of a range over it is memory of the iterator. The graph does not join them.
	for _, body := range g.inlinedFuncs {
		site := g.inlineCallee[body]
		if !site.isRange {
			continue
		}
		var leads []int
		for n := range st.reachedFrom(g, site.call.Call.Value) {
			leads = append(leads, f.from[n]...)
		}
		slices.Sort(leads)
		leads = slices.Compact(leads)
		for _, p := range body.Params {
			if st.cls.Shareable(p.Type()) {
				continue
			}
			for n := range st.reachedFrom(g, p) {
				f.from[n] = append(f.from[n], leads...)
			}
		}
	}
	for _, body := range g.funcs() {
		inLiteral := body != fn || fn.Parent() != nil
		// by reports whether a store of v here is one by a literal: it is in one, or one returned v.
		by := func(v ssa.Value) bool { return inLiteral || s.fromLiteral(f, v, map[ssa.Value]bool{}) }
		ssautil.ForEachInstr(body, func(ins ssa.Instruction) {
			switch x := ins.(type) {
			case *ssa.Store:
				into := s.sinksOf(f, x.Addr)
				if st.growsItself(x) {
					into = slices.DeleteFunc(into, func(k *fillSink) bool { return k.to != toResult })
				}
				if len(into) > 0 && by(x.Val) {
					s.put(f, x.Val, into)
				}
			case *ssa.MapUpdate:
				into := s.sinksOf(f, x.Map)
				for _, v := range []ssa.Value{x.Key, x.Value} {
					if len(into) > 0 && by(v) {
						s.put(f, v, into)
					}
				}
			case *ssa.Call:
				if g.inlineSites[ins] != nil {
					return
				}
				if b, ok := x.Call.Value.(*ssa.Builtin); ok {
					if b.Name() == "copy" && !st.cls.Shareable(elemType(x.Call.Args[0].Type())) && by(x.Call.Args[1]) {
						s.put(f, x.Call.Args[1], s.sinksOf(f, x.Call.Args[0]))
					}
					return
				}
				if x.Call.IsInvoke() {
					targets, _, complete, _ := st.interfaceCallTargets(body, &x.Call)
					for _, m := range targets {
						if complete {
							s.linked(f, append([]ssa.Value{x.Call.Value}, x.Call.Args...), st.withoutCopies(m, st.summary(m)), by)
						}
					}
					return
				}
				callee := x.Call.StaticCallee()
				if callee == nil {
					if by(x.Call.Value) {
						s.applied(f, x)
					}
					return
				}
				s.linked(f, x.Call.Args, st.summary(callee), by)
				s.mayLink(f, x.Call.Args, callee, by)
				s.iterated(f, x, by)
				s.calls(f, x, fillBody(callee))
			}
		})
	}
}

// growsItself reports whether x is v.Tags = append(v.Tags, c.Tags...), where what is appended leads to no memory: it is
// copied, and the result is none of c. The graph takes it for memory of both.
func (st *state) growsItself(x *ssa.Store) bool {
	call, ok := x.Val.(*ssa.Call)
	if !ok || !st.plainElems(x.Val.Type()) {
		return false
	}
	if b, ok := call.Call.Value.(*ssa.Builtin); !ok || b.Name() != "append" {
		return false
	}
	old, ok := call.Call.Args[0].(*ssa.UnOp)
	if !ok || old.Op != token.MUL {
		return false
	}
	from, ok1 := old.X.(*ssa.FieldAddr)
	to, ok2 := x.Addr.(*ssa.FieldAddr)
	if !ok1 || !ok2 || from.Field != to.Field {
		return false
	}
	a, ok1 := from.X.(*ssa.UnOp)
	b, ok2 := to.X.(*ssa.UnOp)
	return from.X == to.X || ok1 && ok2 && a.Op == token.MUL && b.Op == token.MUL && a.X == b.X
}

// sinksOf returns what a store through addr, a map, or a pointer or slice, goes to: the sinks that lead to that memory,
// and the results if it is a variable whose value they lead to.
func (s *fillState) sinksOf(f *fillFunc, addr ssa.Value) []*fillSink {
	n := f.g.val(addr)
	if n == nil {
		return nil
	}
	var val *node
	switch addr.(type) {
	case *ssa.Alloc, *ssa.FreeVar:
		val = n.PointeeRoot()
	}
	var out []*fillSink
	for _, k := range f.sinks {
		if k.reached[n.Find()] || k.to == toResult && val != nil && k.reached[val.Find()] {
			out = append(out, k)
		}
	}
	return out
}

// sinksWith returns the sinks that lead to memory that v leads to as well.
func (s *fillState) sinksWith(f *fillFunc, v ssa.Value) []*fillSink {
	reached := s.st.reachedFrom(f.g, v)
	var out []*fillSink
	for _, k := range f.sinks {
		for n := range reached {
			if k.reached[n] {
				out = append(out, k)
				break
			}
		}
	}
	return out
}

// put takes note that v is put into the sinks into: the parameters that lead to what v leads to fill them.
func (s *fillState) put(f *fillFunc, v ssa.Value, into []*fillSink) {
	if len(into) == 0 || s.st.cls.Shareable(v.Type()) || s.st.leadsToNew(f.g, v) {
		return
	}
	s.mark(f, s.st.reachedFrom(f.g, v), into)
}

// mark takes note that the parameters that lead to a class of reached that a sink of into leads to as well fill that
// sink.
func (s *fillState) mark(f *fillFunc, reached map[*node]bool, into []*fillSink) {
	for _, k := range into {
		for n := range reached {
			if !k.reached[n] || k.marked[n] {
				continue
			}
			k.marked[n] = true
			for _, i := range f.from[n] {
				s.fills(f, i, k)
			}
		}
	}
}

// fills takes note that parameter i fills k.
func (s *fillState) fills(f *fillFunc, i int, k *fillSink) {
	if out := s.params[f.fn]; i != k.to && !slices.Contains(out[i], k.to) {
		out[i] = append(out[i], k.to)
		s.found = append(s.found, filled{f.fn, i, k.to})
	}
}

// applied takes note of what a function value that a literal calls puts into its arguments, where a call made it, as in
// with(c.Labels)(v): the arguments of that call that its result leads to.
func (s *fillState) applied(f *fillFunc, call *ssa.Call) {
	var into []*fillSink
	for _, a := range call.Call.Args {
		if !s.st.cls.Shareable(a.Type()) {
			into = append(into, s.sinksWith(f, a)...)
		}
	}
	if len(into) == 0 {
		return
	}
	for _, made := range s.madeBy(f.g, call.Call.Value, map[ssa.Value]bool{}) {
		s.made(f, made, into)
	}
}

// made takes note that what call returned, a function that captured some of its arguments, puts them into the sinks into.
func (s *fillState) made(f *fillFunc, call *ssa.Call, into []*fillSink) {
	callee := call.Call.StaticCallee()
	if callee == nil || s.st.returnsOwning(fillBody(callee)) {
		return
	}
	for i, a := range call.Call.Args {
		if !s.st.cls.Shareable(a.Type()) && !s.st.leadsToNew(f.g, a) && s.st.paramEffect(callee, i, useShared)&effectReturn != 0 {
			s.markAll(f, s.st.reachedFrom(f.g, a), into)
		}
	}
}

// returnsOwning reports whether fn returns a literal, and all that this captured is new memory, or is only copied by it:
//
//	func withTags(t []string) func(*View) { t = slices.Clone(t); return func(v *View) { v.Tags = t } }
func (st *state) returnsOwning(fn *ssa.Function) bool {
	if len(fn.Blocks) != 1 {
		return false
	}
	ret, ok := lastInstr(fn.Blocks[0]).(*ssa.Return)
	if !ok || len(ret.Results) != 1 {
		return false
	}
	v := ret.Results[0]
	if to, ok := v.(*ssa.ChangeType); ok {
		v = to.X
	}
	mc, ok := v.(*ssa.MakeClosure)
	if !ok {
		return false
	}
	g := st.graphOf(fn)
	for j, b := range mc.Bindings {
		cell, ok := b.(*ssa.Alloc)
		if !ok {
			return false
		}
		if st.cls.Shareable(pointedTo(cell.Type())) || st.onlyCloned(mc.Fn.(*ssa.Function).FreeVars[j]) {
			continue
		}
		// What is in the variable when the literal is made. All of fn is in one block.
		var last ssa.Value
		for _, ref := range *cell.Referrers() {
			switch x := ref.(type) {
			case *ssa.DebugRef, *ssa.UnOp:
			case *ssa.MakeClosure:
				if x != mc {
					return false
				}
			case *ssa.Store:
				if x.Addr != cell {
					return false
				}
			default:
				return false
			}
		}
		for _, ins := range fn.Blocks[0].Instrs {
			if x, ok := ins.(*ssa.Store); ok && x.Addr == cell {
				last = x.Val
			}
		}
		if last == nil || !st.leadsToNew(g, last) {
			return false
		}
	}
	return true
}

// onlyCloned reports whether all that is done with the variable v, a slice or map whose elements lead to no memory, is to
// copy what is in it or to ask for its length.
func (st *state) onlyCloned(v ssa.Value) bool {
	if !st.plainElems(pointedTo(v.Type())) {
		return false
	}
	return !slices.ContainsFunc(*v.Referrers(), func(ref ssa.Instruction) bool {
		load, ok := ref.(*ssa.UnOp)
		return !ok || slices.ContainsFunc(*load.Referrers(), func(ref ssa.Instruction) bool {
			call, ok := ref.(*ssa.Call)
			if !ok {
				return true
			}
			if b, ok := call.Call.Value.(*ssa.Builtin); ok {
				return b.Name() != "len" && (b.Name() != "append" || call.Call.Args[0] == load)
			}
			obj := ssaFuncObj(call.Call.StaticCallee())
			return obj == nil || !clones[obj.FullName()]
		})
	})
}

// clones are functions whose result is a new slice or map with the elements of the arguments.
var clones = map[string]bool{"slices.Clone": true, "slices.Concat": true, "maps.Clone": true, "bytes.Clone": true}

// options returns the calls whose results v is, a function or the functions passed for ...func(*View), if it is seen that
// there are no others.
func options(v ssa.Value) ([]*ssa.Call, bool) {
	if isFunc(v.Type()) {
		call, ok := v.(*ssa.Call)
		return []*ssa.Call{call}, ok && call.Call.StaticCallee() != nil
	}
	list, ok := v.(*ssa.Slice)
	if !ok || !isFunc(elemType(v.Type())) {
		return nil, false
	}
	array, ok := list.X.(*ssa.Alloc)
	if !ok {
		return nil, false
	}
	var out []*ssa.Call
	for _, ref := range *array.Referrers() {
		elem, ok := ref.(*ssa.IndexAddr)
		if !ok {
			if ref != list {
				return nil, false
			}
			continue
		}
		for _, ref := range *elem.Referrers() {
			store, ok := ref.(*ssa.Store)
			if !ok || store.Addr != elem {
				return nil, false
			}
			call, ok := store.Val.(*ssa.Call)
			if !ok || call.Call.StaticCallee() == nil {
				return nil, false
			}
			out = append(out, call)
		}
	}
	return out, true
}

// madeBy returns the calls that v may be the result of, as far as local variables show.
func (s *fillState) madeBy(g *graph, v ssa.Value, seen map[ssa.Value]bool) []*ssa.Call {
	if v == nil || seen[v] {
		return nil
	}
	seen[v] = true
	var from []ssa.Value
	switch x := v.(type) {
	case *ssa.Call:
		return []*ssa.Call{x}
	case *ssa.ChangeType:
		from = []ssa.Value{x.X}
	case *ssa.Phi:
		from = x.Edges
	case *ssa.Parameter:
		from = []ssa.Value{g.inlinedArgs[x]}
	case *ssa.Slice:
		from = []ssa.Value{x.X}
	case *ssa.Alloc:
		for _, stored := range s.st.usesOfLocal(x).stores {
			from = append(from, stored.val)
		}
	case *ssa.UnOp:
		if elem, ok := x.X.(*ssa.IndexAddr); ok {
			from = []ssa.Value{elem.X}
			break
		}
		from, _ = s.st.loadedLocal(g, x)
	}
	var out []*ssa.Call
	for _, v := range from {
		out = append(out, s.madeBy(g, v, seen)...)
	}
	return out
}

// linked takes note of what a function with summary sum, called with args by a literal or with something a literal
// returned, puts from one argument into another, as v.Set(c.Labels) and maps.Copy do.
func (s *fillState) linked(f *fillFunc, args []ssa.Value, sum *summary, by func(ssa.Value) bool) {
	// copied reports whether what is depth pointers below argument i is new memory, and is not put there by callee.
	copied := func(i, depth int) bool {
		return (depth == 0 || !sum.writes(i)) && s.st.leadsToNew(f.g, args[i])
	}
	for _, l := range sum.links {
		if l.A == l.B || l.A >= len(args) || l.B >= len(args) {
			continue
		}
		a, b := args[l.A], args[l.B]
		if s.st.holdsNothing(a.Type(), l.DepthA) || s.st.holdsNothing(b.Type(), l.DepthB) || !by(a) && !by(b) ||
			copied(l.A, l.DepthA) || copied(l.B, l.DepthB) {
			continue
		}
		n := f.g.val(a)
		for d := l.DepthA; n != nil && d > 0; d-- {
			n = n.PointeeRoot()
		}
		reached := map[*node]bool{}
		addReached(n, reached)
		s.mark(f, reached, f.sinks)
	}
}

// mayLink is linked for what the summary of callee does not know of, and its strict summary does: what goes through a
// function value, an iterator or a method of an interface, as in
//
//	func apply(v *View, o func(*View)) { o(v) }
//
// The graph does not join it. Where the strict summary does not say what holds an argument, any other may.
func (s *fillState) mayLink(f *fillFunc, args []ssa.Value, callee *ssa.Function, by func(ssa.Value) bool) {
	st := s.st
	known, sum := st.summary(callee), st.strictSummary(callee)
	if known.pessimistic || sum == known {
		return
	}
	put := func(i, depth, to int) {
		a := args[i]
		if st.cls.Shareable(a.Type()) || st.cls.Shareable(args[to].Type()) || !by(a) && !by(args[to]) || st.leadsToNew(f.g, a) ||
			depth > 0 && st.holdsNothing(a.Type(), depth) {
			return
		}
		if isFunc(a.Type()) && !st.handsOut(a.Type(), 0) {
			return // it has nothing to give
		}
		if made, ok := options(a); ok {
			for _, call := range made {
				s.made(f, call, s.sinksWith(f, args[to]))
			}
			return
		}
		s.markAll(f, st.reachedFrom(f.g, a), s.sinksWith(f, args[to]))
	}
	for _, l := range sum.links {
		if l.A == l.B || l.B >= len(args) || slices.Contains(known.links, l) {
			continue
		}
		// What is held is fewer pointers away than in what holds it.
		if l.DepthA <= l.DepthB {
			put(l.A, l.DepthA, l.B)
		}
		if l.DepthB <= l.DepthA {
			put(l.B, l.DepthB, l.A)
		}
	}
	for i := range args {
		if sum.leaks(i) && !known.leaks(i) {
			for to := range args {
				if to != i {
					put(i, 0, to)
				}
			}
		}
	}
}

// iterated takes note of what an iterator hands to a function that is given it by a literal: maps.Insert puts that into
// another argument, and slices.Collect into its result. The graph does not join these.
func (s *fillState) iterated(f *fillFunc, call *ssa.Call, by func(ssa.Value) bool) {
	for i, a := range call.Call.Args {
		if !s.yields(a.Type()) || !by(a) {
			continue
		}
		into := func(v ssa.Value) {
			if !s.st.cls.Shareable(v.Type()) && !s.st.holdsNothing(v.Type(), 1) {
				if k := s.sinksWith(f, v); len(k) > 0 {
					s.markAll(f, s.st.reachedFrom(f.g, a), k)
				}
			}
		}
		for j, b := range call.Call.Args {
			if j != i {
				into(b)
			}
		}
		if _, several := call.Type().(*types.Tuple); !several {
			into(call)
		}
	}
}

// yields reports whether t is the type of an iterator whose values can lead to memory.
func (s *fillState) yields(t types.Type) bool {
	seq, ok := t.Underlying().(*types.Signature)
	if !ok || seq.Params().Len() != 1 || seq.Results().Len() != 0 {
		return false
	}
	yield, ok := seq.Params().At(0).Type().Underlying().(*types.Signature)
	return ok && !s.st.cls.Shareable(yield.Params())
}

// holdsNothing reports whether no memory is depth pointers below a value of type t, a slice, map or pointer with
// elements that are safe to share. The links of a generic function are those for elements of any type.
func (st *state) holdsNothing(t types.Type, depth int) bool {
	if depth == 0 {
		return st.cls.Shareable(t)
	}
	switch u := t.Underlying().(type) {
	case *types.Slice, *types.Map:
		return st.plainElems(u)
	case *types.Pointer:
		return st.cls.Shareable(u.Elem())
	}
	return st.cls.Shareable(t)
}

// calls takes note of the call of callee, which may fill its result or an argument.
func (s *fillState) calls(f *fillFunc, call *ssa.Call, callee *ssa.Function) {
	if !mayFill(s, call.Call.Args, call.Call.Signature().Results()) {
		return
	}
	site := fillSite{f, call}
	if len(callee.Blocks) == 0 {
		for i, a := range call.Call.Args {
			if !s.st.cls.Shareable(a.Type()) {
				for _, to := range s.st.filledFar(callee, i) {
					s.handsOn(site, i, to)
				}
			}
		}
		return
	}
	s.sites[callee] = append(s.sites[callee], site)
	known, ok := s.params[callee]
	if !ok {
		s.unseen = append(s.unseen, callee)
	}
	for i, fills := range known {
		for _, to := range slices.Clone(fills) {
			s.handsOn(site, i, to)
		}
	}
}

// handsOn takes note that the function called at site puts memory of argument i into its results, or into argument to.
func (s *fillState) handsOn(site fillSite, i, to int) {
	f, args := site.in, site.call.Call.Args
	if i >= len(args) || to >= len(args) || s.st.leadsToNew(f.g, args[i]) {
		return
	}
	var filled []ssa.Value
	if to == toResult {
		for k := range site.call.Call.Signature().Results().Len() {
			filled = append(filled, resultsOf(site.call, k)...)
		}
	} else {
		filled = []ssa.Value{args[to]}
	}
	for _, r := range filled {
		if into := s.sinksWith(f, r); len(into) > 0 {
			s.markAll(f, s.st.reachedFrom(f.g, args[i]), into)
		}
	}
}

// markAll is mark for what an argument leads to, which no sink need lead to itself.
func (s *fillState) markAll(f *fillFunc, reached map[*node]bool, into []*fillSink) {
	for n := range reached {
		for _, i := range f.from[n] {
			for _, k := range into {
				s.fills(f, i, k)
			}
		}
	}
}

// fromLiteral reports whether v is, or is read from, what a literal returned that is called where it is written.
func (s *fillState) fromLiteral(f *fillFunc, v ssa.Value, seen map[ssa.Value]bool) bool {
	if len(f.g.inlineSites) == 0 || v == nil || seen[v] {
		return false
	}
	seen[v] = true
	from := func(v ssa.Value) bool { return s.fromLiteral(f, v, seen) }
	switch x := v.(type) {
	case *ssa.Call:
		if site := f.g.inlineSites[x]; site != nil {
			return !site.isRange
		}
		b, ok := x.Call.Value.(*ssa.Builtin)
		return ok && b.Name() == "append" && slices.ContainsFunc(x.Call.Args, from)
	case *ssa.Extract:
		return from(x.Tuple)
	case *ssa.Phi:
		return slices.ContainsFunc(x.Edges, from)
	case *ssa.Alloc:
		return slices.ContainsFunc(*x.Referrers(), func(ref ssa.Instruction) bool {
			switch r := ref.(type) {
			case *ssa.Store:
				return r.Addr == x && from(r.Val)
			case *ssa.FieldAddr:
				return storesInto(r, from)
			case *ssa.IndexAddr:
				return storesInto(r, from)
			}
			return false
		})
	case *ssa.UnOp:
		return from(x.X)
	case *ssa.FieldAddr:
		return from(x.X)
	case *ssa.IndexAddr:
		return from(x.X)
	case *ssa.Field:
		return from(x.X)
	case *ssa.Index:
		return from(x.X)
	case *ssa.Lookup:
		return from(x.X)
	case *ssa.Slice:
		return from(x.X)
	case *ssa.ChangeType:
		return from(x.X)
	case *ssa.ChangeInterface:
		return from(x.X)
	case *ssa.MakeInterface:
		return from(x.X)
	case *ssa.TypeAssert:
		return from(x.X)
	}
	return false
}

// storesInto reports whether a value that is holds for is stored at addr.
func storesInto(addr ssa.Value, is func(ssa.Value) bool) bool {
	return slices.ContainsFunc(*addr.Referrers(), func(ref ssa.Instruction) bool {
		s, ok := ref.(*ssa.Store)
		return ok && s.Addr == addr && is(s.Val)
	})
}

// reachedFrom returns the classes of the memory that v leads to.
func (st *state) reachedFrom(g *graph, v ssa.Value) map[*node]bool {
	out := map[*node]bool{}
	n := g.val(v)
	if n != nil && st.holdsNothing(v.Type(), 1) {
		out[n.Find()] = true
		return out
	}
	addReached(n, out)
	return out
}

// addReached adds n, and all that is reached from it by pointers, to out.
func addReached(n *node, out map[*node]bool) {
	for n != nil && !out[n.Find()] {
		n = n.Find()
		out[n] = true
		n = n.PointeeRoot()
	}
}

// plainElems reports whether the elements, and keys, of t, a slice or map, lead to no memory.
func (st *state) plainElems(t types.Type) bool {
	switch u := t.Underlying().(type) {
	case *types.Slice:
		return st.cls.Shareable(u.Elem())
	case *types.Map:
		return st.cls.Shareable(u.Key()) && st.cls.Shareable(u.Elem())
	}
	return false
}

// leadsToNew reports whether v leads only to memory that is made in g: a new slice or map whose elements lead to
// none, such as slices.Clone(x) and append([]string{}, x...), or a new struct in which only such values are seen to be
// stored. The graph takes what is copied for the memory it is copied from.
func (st *state) leadsToNew(g *graph, v ssa.Value) bool { return st.isNew(g, v, map[ssa.Value]bool{}) }

func (st *state) isNew(g *graph, v ssa.Value, seen map[ssa.Value]bool) bool {
	if seen[v] || st.cls.Shareable(v.Type()) {
		return true
	}
	seen[v] = true
	isNew := func(v ssa.Value) bool { return st.isNew(g, v, seen) }
	switch x := v.(type) {
	case *ssa.Const:
		return true
	case *ssa.Phi:
		return !slices.ContainsFunc(x.Edges, func(e ssa.Value) bool { return !isNew(e) })
	case *ssa.ChangeType:
		return isNew(x.X)
	case *ssa.ChangeInterface:
		return isNew(x.X)
	case *ssa.MakeInterface:
		return isNew(x.X)
	case *ssa.Convert:
		return isNew(x.X)
	case *ssa.Slice:
		return isNew(x.X)
	case *ssa.MakeSlice:
		return st.plainElems(x.Type())
	case *ssa.MakeMap:
		return st.plainElems(x.Type()) || !slices.ContainsFunc(*x.Referrers(), func(ref ssa.Instruction) bool {
			switch r := ref.(type) {
			case *ssa.DebugRef, *ssa.Lookup, *ssa.Range:
				return false
			case *ssa.Store:
				return r.Val != x // a store through where it is now is looked at by itself
			case *ssa.MapUpdate:
				return r.Map != x || !isNew(r.Key) || !isNew(r.Value)
			}
			return true
		})
	case *ssa.Alloc:
		uses := st.usesOfLocal(x)
		return uses.known && !slices.ContainsFunc(uses.stores, func(s localStore) bool { return !isNew(s.val) })
	case *ssa.UnOp:
		vals, ok := st.loadedLocal(g, x)
		return ok && !slices.ContainsFunc(vals, func(v ssa.Value) bool { return !isNew(v) })
	case *ssa.Parameter:
		arg := g.inlinedArgs[x]
		return arg != nil && isNew(arg)
	case *ssa.Extract:
		if call, ok := x.Tuple.(*ssa.Call); ok {
			return st.returnsNew(g, call, x.Index, isNew)
		}
	case *ssa.Call:
		if b, ok := x.Call.Value.(*ssa.Builtin); ok {
			return b.Name() == "append" && st.plainElems(x.Type()) && (hasNoCapacity(x.Call.Args[0]) || isNew(x.Call.Args[0]))
		}
		if obj := ssaFuncObj(x.Call.StaticCallee()); obj != nil && st.plainElems(x.Type()) && clones[obj.FullName()] {
			return true
		}
		return st.returnsNew(g, x, 0, isNew)
	}
	return false
}

// returnsNew reports whether call is one of a literal that g has in place, and isNew holds for all it returns as
// result k.
func (st *state) returnsNew(g *graph, call *ssa.Call, k int, isNew func(ssa.Value) bool) bool {
	site := g.inlineSites[call]
	if site == nil || site.isRange {
		return false
	}
	all := true
	ssautil.ForEachInstr(site.callee, func(ins ssa.Instruction) {
		if ret, ok := ins.(*ssa.Return); ok && !isNew(ret.Results[k]) {
			all = false
		}
	})
	return all
}
