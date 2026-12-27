package ownership

import (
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
// The body of a range over a function is such a literal too. A store by fn itself is none.
//
// Functions that call each other are decided together: each starts as one that fills nothing, and whenever a
// parameter is found to fill a result, the calls of its function are looked at, once.
func (st *state) fillsResult(fn *ssa.Function, i int) bool {
	fn = fillBody(fn)
	if len(fn.Blocks) == 0 {
		obj := ssaFuncObj(fn)
		if obj == nil || obj.Pkg() == nil || obj.Pkg() == st.pass.Pkg {
			return false
		}
		var f FuncFact
		return st.pass.ImportObjectFact(obj, &f) && i < len(f.Proven) && f.Proven[i]&argFills != 0
	}
	if st.fills == nil {
		st.fills = &fillState{st: st, params: map[*ssa.Function][]bool{}, sites: map[*ssa.Function][]fillSite{}}
	}
	st.fills.look(fn)
	return at(st.fills.params[fn], i)
}

// fillBody returns the function that has the body of fn, with the same parameters.
func fillBody(fn *ssa.Function) *ssa.Function {
	if m := methodBehind(fn); m != nil && !isBoundMethodWrapper(fn) {
		fn = m
	}
	return canonicalBodyFn(fn)
}

// fillState is what is known for fillsResult: for each function that was looked at, which parameters fill a result,
// and for each function, which calls of it were met.
type fillState struct {
	st     *state
	params map[*ssa.Function][]bool
	sites  map[*ssa.Function][]fillSite
	unseen []*ssa.Function // met, and still to be looked at
	found  []filled        // parameters whose calls are still to be looked at
}

type filled struct {
	fn *ssa.Function
	i  int
}

type fillSite struct {
	in   *fillFunc
	call *ssa.Call
}

// fillFunc is what does not change in one function while others are looked at.
type fillFunc struct {
	fn       *ssa.Function
	g        *graph
	returned map[*node]bool  // what a returned value leads to
	from     map[*node][]int // the parameters that lead to a class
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
			s.params[fn] = make([]bool, len(fn.Params))
			s.scan(fn)
		}
	}
	for len(s.found) > 0 {
		f := s.found[len(s.found)-1]
		s.found = s.found[:len(s.found)-1]
		for _, site := range s.sites[f.fn] {
			s.handsOn(site, f.i)
		}
	}
}

// scan finds what the literals in fn put into its results, and the calls through which another function may.
func (s *fillState) scan(fn *ssa.Function) {
	st := s.st
	if results := fn.Signature.Results(); results.Len() == 0 || st.cls.Shareable(results) {
		return
	}
	if !slices.ContainsFunc(fn.Params, func(p *ssa.Parameter) bool { return !st.cls.Shareable(p.Type()) }) {
		return
	}
	g := st.graphOf(fn)
	f := &fillFunc{fn: fn, g: g, returned: map[*node]bool{}, from: map[*node][]int{}}
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		if ret, ok := ins.(*ssa.Return); ok {
			for _, r := range ret.Results {
				if !st.cls.Shareable(r.Type()) {
					maps.Copy(f.returned, s.reachedFrom(g, r))
				}
			}
		}
	})
	for i, p := range fn.Params {
		if !st.cls.Shareable(p.Type()) {
			for n := range s.reachedFrom(g, p) {
				f.from[n] = append(f.from[n], i)
			}
		}
	}
	for _, body := range g.funcs() {
		inLiteral := body != fn
		// by reports whether a store of v here is one by a literal: it is in one, or one returned v.
		by := func(v ssa.Value) bool { return inLiteral || s.fromLiteral(f, v, map[ssa.Value]bool{}) }
		ssautil.ForEachInstr(body, func(ins ssa.Instruction) {
			switch x := ins.(type) {
			case *ssa.Store:
				if s.intoResult(f, x.Addr) && by(x.Val) {
					s.put(f, x.Val)
				}
			case *ssa.MapUpdate:
				for _, v := range []ssa.Value{x.Key, x.Value} {
					if s.intoResult(f, x.Map) && by(v) {
						s.put(f, v)
					}
				}
			case *ssa.Call:
				if g.inlineSites[ins] != nil {
					return
				}
				if b, ok := x.Call.Value.(*ssa.Builtin); ok {
					if b.Name() == "copy" && !st.cls.Shareable(elemType(x.Call.Args[0].Type())) && s.intoResult(f, x.Call.Args[0]) && by(x.Call.Args[1]) {
						s.put(f, x.Call.Args[1])
					}
					return
				}
				callee := x.Call.StaticCallee()
				if callee == nil {
					return
				}
				s.linked(f, x, callee, by)
				s.iterated(f, x, by)
				s.calls(f, x, fillBody(callee))
			}
		})
	}
}

// intoResult reports whether addr, a map, or a pointer or slice that is stored through, is memory that a returned
// value leads to, or a variable whose value is.
func (s *fillState) intoResult(f *fillFunc, addr ssa.Value) bool {
	n := f.g.val(addr)
	if n == nil {
		return false
	}
	if f.returned[n.Find()] {
		return true
	}
	switch addr.(type) {
	case *ssa.Alloc, *ssa.FreeVar:
		p := n.PointeeRoot()
		return p != nil && f.returned[p.Find()]
	}
	return false
}

// put takes note that v is put into a result: the parameters that lead to what v leads to fill it.
func (s *fillState) put(f *fillFunc, v ssa.Value) {
	if s.st.cls.Shareable(v.Type()) || s.st.leadsToNew(f.g, v) {
		return
	}
	s.mark(f, s.reachedFrom(f.g, v))
}

// mark takes note that the parameters that lead to a class of reached that a returned value leads to as well fill a
// result.
func (s *fillState) mark(f *fillFunc, reached map[*node]bool) {
	for n := range reached {
		if !f.returned[n] {
			continue
		}
		for _, i := range f.from[n] {
			if out := s.params[f.fn]; !out[i] {
				out[i] = true
				s.found = append(s.found, filled{f.fn, i})
			}
		}
		delete(f.from, n) // all of them are marked
	}
}

// linked takes note of what callee, called by a literal or with something a literal returned, puts from one argument
// into another, as v.Set(c.Labels) and maps.Copy do.
func (s *fillState) linked(f *fillFunc, call *ssa.Call, callee *ssa.Function, by func(ssa.Value) bool) {
	args := call.Call.Args
	sum := s.st.summary(callee)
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
		s.mark(f, reached)
	}
}

// iterated takes note of what an iterator hands to a function that is given it by a literal: maps.Insert puts that into
// another argument, and slices.Collect into its result. The graph does not join these.
func (s *fillState) iterated(f *fillFunc, call *ssa.Call, by func(ssa.Value) bool) {
	for i, a := range call.Call.Args {
		if !s.yields(a.Type()) || !by(a) {
			continue
		}
		into := func(v ssa.Value) bool {
			if s.st.cls.Shareable(v.Type()) || s.st.holdsNothing(v.Type(), 1) {
				return false
			}
			for n := range s.reachedFrom(f.g, v) {
				if f.returned[n] {
					return true
				}
			}
			return false
		}
		for j, b := range call.Call.Args {
			if j != i && into(b) {
				s.markAll(f, s.reachedFrom(f.g, a))
			}
		}
		if _, several := call.Type().(*types.Tuple); !several && into(call) {
			s.markAll(f, s.reachedFrom(f.g, a))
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

// calls takes note of the call of callee, which may fill its result.
func (s *fillState) calls(f *fillFunc, call *ssa.Call, callee *ssa.Function) {
	if s.st.cls.Shareable(call.Call.Signature().Results()) {
		return
	}
	site := fillSite{f, call}
	if len(callee.Blocks) == 0 {
		for i, a := range call.Call.Args {
			if !s.st.cls.Shareable(a.Type()) && s.st.fillsResult(callee, i) {
				s.handsOn(site, i)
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
		if fills {
			s.handsOn(site, i)
		}
	}
}

// handsOn takes note that the function called at site fills its result with memory of argument i.
func (s *fillState) handsOn(site fillSite, i int) {
	f, args := site.in, site.call.Call.Args
	if i >= len(args) || s.st.leadsToNew(f.g, args[i]) {
		return
	}
	results := []ssa.Value{site.call}
	if _, several := site.call.Type().(*types.Tuple); several {
		results = nil
		for _, ref := range *site.call.Referrers() {
			if x, ok := ref.(*ssa.Extract); ok {
				results = append(results, x)
			}
		}
	}
	for _, r := range results {
		for n := range s.reachedFrom(f.g, r) {
			if f.returned[n] {
				s.markAll(f, s.reachedFrom(f.g, args[i]))
				return
			}
		}
	}
}

// markAll is mark for what an argument leads to, which need not itself be returned.
func (s *fillState) markAll(f *fillFunc, reached map[*node]bool) {
	for i, p := range f.fn.Params {
		if s.params[f.fn][i] || s.st.cls.Shareable(p.Type()) {
			continue
		}
		for n := range s.reachedFrom(f.g, p) {
			if reached[n] {
				s.params[f.fn][i] = true
				s.found = append(s.found, filled{f.fn, i})
				break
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
func (s *fillState) reachedFrom(g *graph, v ssa.Value) map[*node]bool {
	out := map[*node]bool{}
	n := g.val(v)
	if n != nil && s.st.holdsNothing(v.Type(), 1) {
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
		if obj := ssaFuncObj(x.Call.StaticCallee()); obj != nil && st.plainElems(x.Type()) {
			switch obj.FullName() {
			case "slices.Clone", "slices.Concat", "maps.Clone", "bytes.Clone":
				return true
			}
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
