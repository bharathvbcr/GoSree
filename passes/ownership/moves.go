package ownership

import (
	"golang.org/x/tools/go/ssa"
)

// movesParams sets out[i] when fn hands parameter i itself to a goroutine and may return before the
// goroutine is done with it (FuncFact.Moves). The caller's argument is then the goroutine's from the
// call on, as after a go statement of its own.
//
// Three things that Crosses counts are left out, because a caller that uses the argument after the
// call is usually right in them:
//   - the goroutine got other memory, which only shares a region with the parameter: a helper that
//     builds a server from its arguments and starts the server;
//   - the parameter is the receiver: a type whose method runs a goroutine on it (Start, then Stop)
//     synchronises its own state, and the method itself is where the goroutine is reported (SAFE002);
//   - every path from the start of the goroutine to a return passes a join (forkjoin.go).
func (st *state) movesParams(fn *ssa.Function, g *graph, out []bool) {
	first := 0
	if fn.Signature.Recv() != nil {
		first = 1
	}
	for _, t := range g.transfers {
		if t.held || t.guardedStore || isCapContractTransferWhat(t.what) {
			continue
		}
		var moved []int
		for _, i := range g.paramsHanded(t.v) {
			if i >= first && i < len(out) && !out[i] {
				moved = append(moved, i)
			}
		}
		if len(moved) == 0 || !returnsUnjoined(t.instr, st.solvingJoins(fn, g, t)) {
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
	graphs, joins := st.graphs, st.joinCache
	defer func() { st.graphs, st.joinCache = graphs, joins }()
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
