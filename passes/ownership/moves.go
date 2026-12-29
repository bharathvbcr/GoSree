package ownership

import (
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// movesParams sets out[i] when fn hands parameter i itself to a goroutine and may return before the
// goroutine is done with it (FuncFact.Moves). The caller's argument is then the goroutine's from the
// call on, as after a go statement of its own.
//
// Some things that Crosses counts are left out, because a caller that uses the argument after the
// call is usually right in them:
//   - the goroutine got other memory, which only shares a region with the parameter: a helper that
//     builds a server from its arguments and starts the server;
//   - the parameter is the receiver: a type whose method runs a goroutine on it (Start, then Stop)
//     synchronises its own state, and the method itself is where the goroutine is reported (SAFE002);
//   - every path from the start of the goroutine to a return passes a join (forkjoin.go);
//   - the goroutine holds a channel or WaitGroup that the caller can wait on (callerMayJoin), or the
//     parameter's own struct holds a channel or a sync type (carriesSync): the join or the lock is
//     then outside fn, where fn's summary cannot say whether it is there.
func (st *state) movesParams(fn *ssa.Function, g *graph, out []bool) {
	first := 0
	if fn.Signature.Recv() != nil {
		first = 1
	}
	for _, t := range g.transfers {
		if t.instr != nil && t.instr.Parent() != fn {
			continue // in an inlined literal: whether fn joins the goroutine is not followed
		}
		if t.held || t.guardedStore || t.lent != nil || isCapContractTransferWhat(t.what) {
			continue
		}
		var moved []int
		for _, i := range g.paramsHanded(t.v) {
			if i >= first && i < len(out) && !out[i] && !st.carriesSyncValue(fn, fn.Params[i]) {
				moved = append(moved, i)
			}
		}
		if len(moved) == 0 || st.callerMayJoin(fn, t.instr) || !returnsUnjoined(t.instr, st.solvingJoins(fn, g, t)) {
			continue
		}
		for _, i := range moved {
			out[i] = true
		}
	}
}

// paramsHanded returns the parameters that v is, or that v captures when it is a closure. A capture
// the closure reaches only shareable memory of (a channel, a mutex) is not handed over.
func (g *graph) paramsHanded(v ssa.Value) []int {
	body := canonicalBodyFn(g.fn)
	if i := paramFlowIndex(v, body); i >= 0 {
		return []int{i}
	}
	mc, ok := unwrapPublishedArg(v).(*ssa.MakeClosure)
	if !ok {
		return nil
	}
	var out []int
	for j, b := range mc.Bindings {
		if g.val(b) == nil || g.closureBindingSkipped(mc, j) {
			continue
		}
		if proj, ok := g.closureBindingProj(mc, j); ok && allShareable(proj.places) {
			continue
		}
		i := paramFlowIndex(b, body)
		if a, ok := b.(*ssa.Alloc); ok && i < 0 {
			i = cellParam(a, body)
		}
		if i >= 0 {
			out = append(out, i)
		}
	}
	return out
}

func allShareable(places []placeAccess) bool {
	for _, pl := range places {
		if !pl.shareable {
			return false
		}
	}
	return true
}

// cellParam is the index of the parameter that every store into the variable a stores, or -1.
func cellParam(a *ssa.Alloc, body *ssa.Function) int {
	idx := -1
	for _, r := range *a.Referrers() {
		s, ok := r.(*ssa.Store)
		if !ok || s.Addr != a {
			continue
		}
		i := paramFlowIndex(s.Val, body)
		if i < 0 || (idx >= 0 && i != idx) {
			return -1
		}
		idx = i
	}
	return idx
}

// solvingJoins is joins for use while summaries are still being computed. Graphs and joins built then
// can rest on a summary that changes later, so they are kept out of the caches the checks read.
func (st *state) solvingJoins(fn *ssa.Function, g *graph, t transfer) joinSet {
	graphs, joins, solving := st.graphs, st.joinCache, st.solving
	defer func() { st.graphs, st.joinCache, st.solving = graphs, joins, solving }()
	st.solving = true
	st.graphs, st.joinCache = map[*ssa.Function]*graph{fn: g}, map[joinKey]joinSet{}
	return st.joins(g, t)
}

// returnsUnjoined reports whether some path from start reaches a return without passing a join.
func returnsUnjoined(start ssa.Instruction, joins joinSet) bool {
	if len(joins.instrs) == 0 && len(joins.edges) == 0 {
		return true
	}
	// scan follows b from instruction from, and reports a return; next is false when a join ends it.
	scan := func(b *ssa.BasicBlock, from int) (returns, next bool) {
		for _, ins := range b.Instrs[from:] {
			if joins.instrs[ins] {
				return false, false
			}
			if _, ok := ins.(*ssa.Return); ok {
				return true, false
			}
		}
		return false, true
	}
	b := start.Block()
	from := 0
	for k, ins := range b.Instrs {
		if ins == start {
			from = k + 1
		}
	}
	seen := map[*ssa.BasicBlock]bool{}
	var work []*ssa.BasicBlock
	visit := func(b *ssa.BasicBlock, from int) bool {
		returns, next := scan(b, from)
		if next {
			for _, s := range b.Succs {
				if !joins.edges[cfgEdge{from: b, to: s}] && !seen[s] {
					seen[s] = true
					work = append(work, s)
				}
			}
		}
		return returns
	}
	if visit(b, from) {
		return true
	}
	for len(work) > 0 {
		b := work[len(work)-1]
		work = work[:len(work)-1]
		if visit(b, 0) {
			return true
		}
	}
	return false
}

// handsBack reports whether the goroutine that ins starts may be done with what it was given when the function
// around ins returns, or a caller may wait for it: see movesParams, which leaves out the same.
func (st *state) handsBack(g *graph, ins ssa.Instruction) bool {
	c, ok := ins.(ssa.CallInstruction)
	if !ok {
		return false
	}
	fn := g.fnAt(ins)
	if st.callerMayJoin(fn, ins) {
		return true
	}
	given := slices.Clone(c.Common().Args)
	for _, v := range append(given, c.Common().Value) {
		if mc, ok := v.(*ssa.MakeClosure); ok {
			given = append(given, mc.Bindings...)
		}
	}
	if slices.ContainsFunc(given, func(v ssa.Value) bool {
		t := v.Type()
		if p, ok := t.Underlying().(*types.Pointer); ok && carriesSync(p.Elem(), nil) {
			return true // a captured variable that points to it
		}
		return st.carriesSyncValue(fn, v)
	}) {
		return true
	}
	for _, t := range g.transfers {
		if t.instr == ins && returnsUnjoined(ins, st.solvingJoins(g.fn, g, t)) {
			return false
		}
	}
	return true
}

// callerMayJoin reports whether the goroutine or callback that ins starts is given a channel or a
// WaitGroup that outlives fn's own use of it: one fn received, or one it lets go of, such as a done
// channel it returns.
func (st *state) callerMayJoin(fn *ssa.Function, ins ssa.Instruction) bool {
	c, ok := ins.(ssa.CallInstruction)
	if !ok {
		return false
	}
	cc := c.Common()
	given := append([]ssa.Value{cc.Value}, cc.Args...)
	for _, v := range given {
		if mc, ok := v.(*ssa.MakeClosure); ok {
			given = append(given, mc.Bindings...)
		}
	}
	for _, v := range given {
		if v == nil || !isJoinObject(v.Type()) {
			continue
		}
		o := v
		if u, ok := v.(*ssa.UnOp); ok && u.Op == token.MUL {
			o = u.X
		}
		switch o.(type) {
		case *ssa.MakeChan, *ssa.Alloc:
			if syncObject(st, fn, o) != nil {
				continue // fn alone uses it
			}
		}
		return true
	}
	return false
}

// isJoinObject reports whether t is a channel or a WaitGroup, or points to one. A captured parameter
// is the variable that holds it, so there can be two pointers to look through.
func isJoinObject(t types.Type) bool {
	for {
		if isWaitGroupPtr(t) {
			return true
		}
		p, ok := t.Underlying().(*types.Pointer)
		if !ok {
			_, ok = t.Underlying().(*types.Chan)
			return ok
		}
		t = p.Elem()
	}
}

// carriesSyncValue reports whether v's type carries synchronisation: either directly via
// carriesSync, or (when v has an interface type) when resolveInterfaceTypes completely resolves
// v to a non-empty set of concrete types that all satisfy carriesSync.
func (st *state) carriesSyncValue(fn *ssa.Function, v ssa.Value) bool {
	if v == nil {
		return false
	}
	t := v.Type()
	if carriesSync(t, nil) {
		return true
	}
	if fn == nil || !types.IsInterface(t) {
		return false
	}
	q := st.ask()
	concretes, incomplete := q.resolveInterfaceTypes(fn, v)
	if q.cut || incomplete || len(concretes) == 0 {
		return false
	}
	for _, ct := range concretes {
		if !carriesSync(ct, nil) {
			return false
		}
	}
	return true
}

// carriesSync reports whether t is, or points to, a struct with a channel or a type of package sync
// or sync/atomic among its fields, nested structs included.
func carriesSync(t types.Type, seen map[*types.Struct]bool) bool {
	if p, ok := t.Underlying().(*types.Pointer); ok {
		t = p.Elem()
	}
	s, ok := t.Underlying().(*types.Struct)
	if !ok || seen[s] {
		return false
	}
	if seen == nil {
		seen = map[*types.Struct]bool{}
	}
	seen[s] = true
	for i := range s.NumFields() {
		ft := s.Field(i).Type()
		if isJoinObject(ft) {
			return true
		}
		elem := ft
		if p, ok := ft.Underlying().(*types.Pointer); ok {
			elem = p.Elem()
		}
		if n, ok := types.Unalias(elem).(*types.Named); ok && n.Obj().Pkg() != nil {
			if path := n.Obj().Pkg().Path(); path == "sync" || path == atomicPkg {
				return true
			}
		}
		if _, ptr := ft.Underlying().(*types.Pointer); !ptr && carriesSync(ft, seen) {
			return true
		}
	}
	return false
}
