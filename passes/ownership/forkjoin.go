package ownership

import (
	"go/token"
	"go/types"
	"slices"
	"sort"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// Fork-join: a goroutine can hand the memory it was given back to its parent.
//
// A move into a goroutine started by `go F(...)`, with F a function literal, ends at a join: a
// parent instruction after which F provably no longer touches what it was given. useAfter treats a
// join like a redefinition, so a use reached only through joins is not a use after the move.
//
// F hands the memory back through a synchronisation object O that it captured, when
//   - no instruction of F that touches the moved memory can run after a release of O in F (a send
//     or close on a channel, or WaitGroup.Done), counting deferred calls as running at exit;
//   - F neither moves that memory on nor lets it escape; and
//   - O is a channel made in the parent whose only sender is F, or a WaitGroup local to the parent
//     whose Add/Done calls are balanced by construction (see waitGroupOK).
//
// The join is then a plain receive from O, or O.Wait(), in the parent. By the Go memory model a send
// or close is synchronised before the receive that observes it, and Done before the Wait it
// unblocks; F's last touch of the memory comes before its release.

// A callback started by a spawner with a wait method (WaitGroup.Go, errgroup.Group.Go) has one more
// join: Wait on the same receiver returns only after every callback started on it has returned, so
// F's last touch of the memory comes before it. This holds in a loop too, since one Wait covers every
// callback started before it.

// joinKey identifies a transfer in joinCache. Including v and caseBlock distinguishes multiple
// send cases on the same *ssa.Select.
type joinKey struct {
	instr     ssa.Instruction
	v         ssa.Value
	caseBlock *ssa.BasicBlock
}

// cfgEdge identifies a directed CFG edge from -> to.
type cfgEdge struct {
	from, to *ssa.BasicBlock
}

// joinSet records the parent points that end a move:
//   - instrs: instructions that kill use-after-move paths (unconditional receives, Wait calls,
//     FutureWait calls, or *ssa.If for stopIfJoins)
//   - edges: CFG edges whose traversal kills the path (the matching case edge of a *ssa.Select)
//   - skipInstrs: instructions that access an immutable reply-channel field or wait/return a
//     locally allocated future handle without racing with the responder
//   - afterBarrier: when non-nil, the goroutine blocks on a parent-signalled start barrier before
//     its first access to moved memory; parent uses where afterBarrier(ins) is false run strictly
//     before the barrier is released and cannot race with the goroutine.
type joinSet struct {
	instrs       map[ssa.Instruction]bool
	edges        map[cfgEdge]bool
	skipInstrs   map[ssa.Instruction]bool
	afterBarrier func(ssa.Instruction) bool
}

func (js joinSet) empty() bool {
	return len(js.instrs) == 0 && len(js.edges) == 0 && len(js.skipInstrs) == 0 && js.afterBarrier == nil
}

func (js *joinSet) addInstr(ins ssa.Instruction) {
	if js.instrs == nil {
		js.instrs = map[ssa.Instruction]bool{}
	}
	js.instrs[ins] = true
}

func (js *joinSet) addEdge(e cfgEdge) {
	if e.from == nil || e.to == nil {
		return
	}
	if js.edges == nil {
		js.edges = map[cfgEdge]bool{}
	}
	js.edges[e] = true
}

func (js *joinSet) addSkip(ins ssa.Instruction) {
	if js.skipInstrs == nil {
		js.skipInstrs = map[ssa.Instruction]bool{}
	}
	js.skipInstrs[ins] = true
}

// joins returns the parent points that end the moves made at t, or an empty joinSet when t is not
// a spawn or future send that can hand memory back.
func (st *state) joins(g *graph, t transfer) joinSet {
	key := joinKey{instr: t.instr, v: t.v, caseBlock: t.caseBlock}
	if j, ok := st.joinCache[key]; ok {
		return j
	}
	var j joinSet
	if c, ok := t.instr.(*ssa.Call); ok && isExecCmdStart(c) && len(c.Call.Args) > 0 {
		for _, w := range waitCalls(g.fn, c.Call.Args[0], "(*os/exec.Cmd).Wait") {
			j.addInstr(w)
		}
		st.joinCache[key] = j
		return j
	}
	if sp, ok := spawnOfWithState(st, t.instr, t.v); ok {
		j = st.computeJoins(g, sp)
	} else if sp, ok := st.spawnSiteAt(t.instr, t.index); ok {
		j = st.computeJoins(g, sp)
	} else {
		switch t.instr.(type) {
		case *ssa.Send, *ssa.Select:
			j = st.computeFutureJoins(g, t)
		}
	}
	st.joinCache[key] = j
	return j
}

func (st *state) computeJoins(g *graph, sp spawnSite) joinSet {
	if sp.Repeated {
		// A handler runs again on the next request: it never hands anything back.
		return joinSet{}
	}
	f, mc := sp.closureWithState(st)
	if f == nil {
		return joinSet{}
	}
	// The moved memory as F sees it: every captured variable and argument that carries memory in the
	// parent. This is wider than any one transfer's region, which only makes the check stricter.
	var roots []ssa.Value
	var shareableCellRoots []*ssa.FreeVar
	hadMovedInput := false
	for j, b := range mc.Bindings {
		if g.val(b) == nil || g.closureBindingSkipped(mc, j) {
			continue
		}
		hadMovedInput = true
		if st.isShareableCellBinding(b, f.FreeVars[j]) {
			shareableCellRoots = append(shareableCellRoots, f.FreeVars[j])
			continue
		}
		if isDirectHelperClosureBinding(mc, f.FreeVars[j], b) {
			continue
		}
		if proj, ok := g.closureBindingProj(mc, j); ok {
			addedLeaf := false
			for _, pl := range proj.places {
				if pl.leafVal != nil && !pl.shareable {
					roots = append(roots, pl.leafVal)
					addedLeaf = true
				}
			}
			if addedLeaf {
				continue
			}
		}
		roots = append(roots, f.FreeVars[j])
	}
	for i, a := range sp.args {
		if i < len(f.Params) && g.val(a) != nil {
			hadMovedInput = true
			roots = append(roots, f.Params[i])
		}
	}
	if !hadMovedInput && len(roots) == 0 {
		return joinSet{}
	}
	fg := st.graphOf(f)
	region := map[*node]bool{}
	for _, r := range roots {
		if n := fg.val(r); n != nil {
			for c := range fg.region(n) {
				region[c] = true
			}
		}
	}
	for c := range region {
		for _, e := range c.events {
			if e.kind == evEscape || e.kind == evTransfer {
				// Moved on or kept elsewhere: someone still holds it after F's release.
				return joinSet{}
			}
		}
	}
	shareableCellSet := map[ssa.Value]bool{}
	for _, fv := range shareableCellRoots {
		shareableCellSet[fv] = true
	}
	var accesses []ssa.Instruction
	var defers []*ssa.Defer
	ssautil.ForEachInstr(f, func(ins ssa.Instruction) {
		if _, dbg := ins.(*ssa.DebugRef); dbg {
			return
		}
		for _, op := range ins.Operands(nil) {
			if op == nil || *op == nil {
				continue
			}
			if shareableCellSet[*op] {
				accesses = append(accesses, ins)
				if d, ok := ins.(*ssa.Defer); ok {
					defers = append(defers, d)
				}
				return
			}
			if n := fg.nodes[*op]; n != nil && region[n.find()] {
				accesses = append(accesses, ins)
				if d, ok := ins.(*ssa.Defer); ok {
					defers = append(defers, d)
				}
				return
			}
		}
	})

	var out joinSet
	if recv := sp.receiver(); recv != nil {
		if sp.via == "(*sync.WaitGroup).Go" {
			// Validate counter balance and absence of stray Done/Add(-1)/escapes on the WaitGroup.
			if so := syncObject(st, g.fn, recv); so != nil {
				for _, w := range so.acquires {
					out.addInstr(w)
				}
			}
		} else {
			// Every access of F happens before F returns, so no release check is needed.
			for _, w := range waitCalls(g.fn, recv, sp.Wait) {
				out.addInstr(w)
			}
		}
	}
	start := soleSpawnWithState(st, mc, false)
	if start == nil {
		return out
	}
	inLoop := ssautil.ReachableAfter(start)(start)
	if !inLoop {
		if callIns, ok := sp.ins.(*ssa.Call); ok && (sp.via == "time.AfterFunc" || sp.via == "context.AfterFunc") {
			for _, iff := range stopIfJoins(g.fn, callIns, sp.via) {
				out.addInstr(iff)
			}
		}
	}
	creditSelect := func(sa selectAcquire) {
		out.addEdge(sa.edge)
		// For a blocking select with a matching receive join, any sibling SendOnly case on a
		// local unbuffered channel with zero receives anywhere can never be selected.
		if sa.sel.Blocking {
			for idx, state := range sa.sel.States {
				if state.Dir != types.SendOnly {
					continue
				}
				if deadUnbufferedSendChan(st, g.fn, state.Chan) {
					if e, ok := selectCaseEdge(sa.sel, idx); ok {
						out.addEdge(e)
					}
				}
			}
		}
	}
	for _, b := range mc.Bindings {
		so := syncObject(st, g.fn, b)
		if so == nil {
			continue
		}
		if !so.isChan && inLoop {
			continue
		}
		if so.isChan && inLoop && !so.loopLocalOK(start) {
			continue
		}
		rels := so.releases[f]
		if len(rels) == 0 || !releasedClean(rels, accesses, defers) {
			continue
		}
		if so.isChan && len(so.releases) != 1 {
			acqInstrs, acqSels, ok := so.sequentialAcquiresFor(st, g.fn, f, inLoop)
			if !ok {
				continue
			}
			for _, a := range acqInstrs {
				out.addInstr(a)
			}
			for _, sa := range acqSels {
				creditSelect(sa)
			}
			continue
		}
		for _, a := range so.acquires {
			out.addInstr(a)
		}
		for _, sa := range so.selectAcquires {
			creditSelect(sa)
		}
		for _, ic := range so.inlineAcquires {
			if inlineClosureAccessAfterRecv(ic, g, mc) {
				out.addSkip(ic.mc)
				out.addSkip(ic.call)
				out.addInstr(ic.call)
			}
		}
	}
	if !inLoop && len(accesses) > 0 {
		if ab := st.computeStartBarrier(g.fn, mc, f, accesses); ab != nil {
			out.afterBarrier = ab
		}
	}
	for j, b := range mc.Bindings {
		for _, a := range st.helperClosureJoins(g, sp, f, mc, j, b, accesses, defers) {
			out.addInstr(a)
		}
	}
	return out
}

func (st *state) isShareableCellBinding(b ssa.Value, fv *ssa.FreeVar) bool {
	if b == nil || fv == nil || fv.Referrers() == nil {
		return false
	}
	switch b.(type) {
	case *ssa.Alloc, *ssa.Phi:
	default:
		return false
	}
	ptr, ok := b.Type().Underlying().(*types.Pointer)
	if !ok || (!st.cls.Shareable(ptr.Elem()) && !st.isAutoSyncType(ptr.Elem())) {
		return false
	}
	for _, r := range *fv.Referrers() {
		switch x := r.(type) {
		case *ssa.DebugRef:
		case *ssa.UnOp:
			if x.Op != token.MUL || x.X != fv {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func (st *state) spawnerWaitJoins(g *graph, t transfer) joinSet {
	sp, ok := st.spawnSiteAt(t.instr, t.index)
	if !ok || sp.Repeated {
		return joinSet{}
	}
	recv := sp.receiver()
	if recv == nil {
		return joinSet{}
	}
	var waits []ssa.Instruction
	if sp.via == "(*sync.WaitGroup).Go" {
		if so := syncObject(st, g.fn, recv); so != nil {
			waits = so.acquires
		}
	} else {
		waits = waitCalls(g.fn, recv, sp.Wait)
	}
	var out joinSet
	for _, w := range waits {
		out.addInstr(w)
	}
	return out
}

func (st *state) joinsForValue(g *graph, t transfer, w ssa.Value) joinSet {
	if j := st.joins(g, t); !j.empty() {
		return j
	}
	sp, ok := st.spawnSiteAt(t.instr, t.index)
	if !ok || sp.Repeated || sp.receiver() == nil || len(sp.args) > 0 {
		return joinSet{}
	}
	f, mc := sp.closureWithState(st)
	if f == nil || mc == nil {
		return joinSet{}
	}
	wn := g.val(w)
	if wn == nil {
		return joinSet{}
	}
	cs := st.summary(f)
	if cs.pessimistic {
		return joinSet{}
	}
	wReg := g.region(wn)
	fg := st.graphOf(f)
	for idx, b := range mc.Bindings {
		if idx >= len(f.FreeVars) {
			return joinSet{}
		}
		if st.cls.Shareable(b.Type()) || g.isAutoSyncCapture(t.instr, b) || st.isShareableCellBinding(b, f.FreeVars[idx]) {
			continue
		}
		if bn := g.val(b); bn != nil && wReg[bn.find()] {
			if st.childLeaksOrTransfersFreeVar(fg, f.FreeVars[idx]) || cs.freeLeaks(idx) {
				return joinSet{}
			}
		}
	}
	return st.spawnerWaitJoins(g, t)
}

// sequentialChanAcquire handles sequential single-goroutine channel handoffs (`go G1(); <-ch; go G2(); <-ch`)
// where G1 and G2 cannot overlap in time because each spawn dominates its matching receive, which in turn
// strictly dominates the next spawn with no loop back-edge.
func sequentialChanAcquire(st *state, g *graph, spawnIns ssa.Instruction, so *syncObj) ssa.Instruction {
	if !so.isChan || len(so.releases[g.fn]) > 0 || len(so.acquires) != len(so.releases) {
		return nil
	}
	var starts []ssa.Instruction
	for cf, rels := range so.releases {
		if cf == g.fn || len(rels) == 0 {
			return nil
		}
		cmc := so.closures[cf]
		if cmc == nil {
			return nil
		}
		start := soleSpawnWithState(st, cmc, true)
		if start == nil {
			return nil
		}
		for _, r := range rels {
			if _, isSend := r.(*ssa.Send); !isSend {
				return nil
			}
		}
		for _, r1 := range rels {
			after := ssautil.ReachableAfter(r1)
			for _, r2 := range rels {
				if after(r2) {
					return nil
				}
			}
		}
		starts = append(starts, start)
	}
	acqs := append([]ssa.Instruction(nil), so.acquires...)
	for _, a := range acqs {
		u, ok := a.(*ssa.UnOp)
		if !ok || u.Op != token.ARROW || a.Parent() != g.fn || ssautil.ReachableAfter(a)(a) {
			return nil
		}
	}
	slices.SortFunc(starts, func(a, b ssa.Instruction) int {
		if a == b {
			return 0
		}
		if ssautil.Dominates(a, b) {
			return -1
		}
		if ssautil.Dominates(b, a) {
			return 1
		}
		return 0
	})
	slices.SortFunc(acqs, func(a, b ssa.Instruction) int {
		if a == b {
			return 0
		}
		if ssautil.Dominates(a, b) {
			return -1
		}
		if ssautil.Dominates(b, a) {
			return 1
		}
		return 0
	})
	matchIdx := -1
	for k := range starts {
		s, a := starts[k], acqs[k]
		if !ssautil.Dominates(s, a) || ssautil.ReachableAfter(a)(s) {
			return nil
		}
		if k+1 < len(starts) {
			nextS := starts[k+1]
			if !ssautil.Dominates(a, nextS) || ssautil.ReachableAfter(nextS)(a) {
				return nil
			}
		}
		if s == spawnIns {
			matchIdx = k
		}
	}
	if matchIdx < 0 {
		return nil
	}
	return acqs[matchIdx]
}

// helperClosureJoins recognises a local helper closure `sub := func() { ...; c <- 0 }` captured
// solely by F and called once by F with no accesses in F after that call (e.g. `go func() { <-t.C; f() }()`).
// unwrapHelperClosureBinding unwraps a binding b (either a *ssa.MakeClosure directly or a
// single-store *ssa.Alloc holding a *ssa.MakeClosure) and finds the sole direct call of fv in f.
func unwrapHelperClosureBinding(mc *ssa.MakeClosure, fv *ssa.FreeVar, b ssa.Value) (*ssa.MakeClosure, *ssa.Call, bool) {
	if fv == nil || fv.Referrers() == nil || b == nil {
		return nil, nil, false
	}
	var subMC *ssa.MakeClosure
	switch x := b.(type) {
	case *ssa.MakeClosure:
		if x.Referrers() == nil {
			return nil, nil, false
		}
		for _, r := range *x.Referrers() {
			if _, dbg := r.(*ssa.DebugRef); dbg {
				continue
			}
			if r != mc {
				return nil, nil, false
			}
		}
		subMC = x
	case *ssa.Alloc:
		if x.Referrers() == nil {
			return nil, nil, false
		}
		var store *ssa.Store
		for _, r := range *x.Referrers() {
			switch u := r.(type) {
			case *ssa.DebugRef:
			case *ssa.Store:
				if u.Addr != x || store != nil {
					return nil, nil, false
				}
				store = u
			case *ssa.MakeClosure:
				if u != mc {
					return nil, nil, false
				}
			default:
				return nil, nil, false
			}
		}
		if store == nil {
			return nil, nil, false
		}
		m, ok := store.Val.(*ssa.MakeClosure)
		if !ok || m.Referrers() == nil {
			return nil, nil, false
		}
		for _, r := range *m.Referrers() {
			if _, dbg := r.(*ssa.DebugRef); dbg {
				continue
			}
			if r != store {
				return nil, nil, false
			}
		}
		subMC = m
	default:
		return nil, nil, false
	}
	var subCall *ssa.Call
	checkCall := func(v ssa.Value) bool {
		if v.Referrers() == nil {
			return false
		}
		for _, r := range *v.Referrers() {
			if _, dbg := r.(*ssa.DebugRef); dbg {
				continue
			}
			c, isCall := r.(*ssa.Call)
			if !isCall || subCall != nil || c.Call.Value != v || usedAsArg(c, v, -1) {
				return false
			}
			subCall = c
		}
		return subCall != nil
	}
	for _, r := range *fv.Referrers() {
		switch u := r.(type) {
		case *ssa.DebugRef:
		case *ssa.UnOp:
			if u.Op != token.MUL || u.X != fv || !checkCall(u) {
				return nil, nil, false
			}
		case *ssa.Call:
			if subCall != nil || u.Call.Value != fv || usedAsArg(u, fv, -1) {
				return nil, nil, false
			}
			subCall = u
		default:
			return nil, nil, false
		}
	}
	if subCall == nil || ssautil.ReachableAfter(subCall)(subCall) {
		return nil, nil, false
	}
	return subMC, subCall, true
}

func isDirectHelperClosureBinding(mc *ssa.MakeClosure, fv *ssa.FreeVar, b ssa.Value) bool {
	_, _, ok := unwrapHelperClosureBinding(mc, fv, b)
	return ok
}

func (st *state) helperClosureJoins(g *graph, sp spawnSite, f *ssa.Function, mc *ssa.MakeClosure, bindIdx int, b ssa.Value, fAccesses []ssa.Instruction, fDefers []*ssa.Defer) []ssa.Instruction {
	if len(fDefers) > 0 || bindIdx >= len(f.FreeVars) {
		return nil
	}
	subMC, subCall, ok := unwrapHelperClosureBinding(mc, f.FreeVars[bindIdx], b)
	if !ok {
		return nil
	}
	bindCount := 0
	for _, mb := range mc.Bindings {
		if mb == b {
			bindCount++
		}
	}
	if bindCount != 1 {
		return nil
	}
	afterCall := ssautil.ReachableAfter(subCall)
	for _, acc := range fAccesses {
		if acc != subCall && afterCall(acc) {
			return nil
		}
	}
	subFn, ok := subMC.Fn.(*ssa.Function)
	if !ok || len(subFn.Blocks) == 0 {
		return nil
	}
	subG := st.graphOf(subFn)
	subRegion := map[*node]bool{}
	for k, sb := range subMC.Bindings {
		if g.val(sb) != nil && k < len(subFn.FreeVars) {
			if n := subG.val(subFn.FreeVars[k]); n != nil {
				for c := range subG.region(n) {
					subRegion[c] = true
				}
			}
		}
	}
	for c := range subRegion {
		for _, e := range c.events {
			if e.kind == evEscape || e.kind == evTransfer {
				return nil
			}
		}
	}
	var subAccesses []ssa.Instruction
	var subDefers []*ssa.Defer
	ssautil.ForEachInstr(subFn, func(ins ssa.Instruction) {
		if _, dbg := ins.(*ssa.DebugRef); dbg {
			return
		}
		for _, op := range ins.Operands(nil) {
			if op == nil || *op == nil {
				continue
			}
			if n := subG.nodes[*op]; n != nil && subRegion[n.find()] {
				subAccesses = append(subAccesses, ins)
				if d, ok := ins.(*ssa.Defer); ok {
					subDefers = append(subDefers, d)
				}
				return
			}
		}
	})
	var out []ssa.Instruction
	for _, sb := range subMC.Bindings {
		so := syncObject(st, g.fn, sb)
		if so == nil {
			continue
		}
		rels := so.releases[subFn]
		if len(rels) == 0 || !releasedClean(rels, subAccesses, subDefers) {
			continue
		}
		if so.isChan && len(so.releases) != 1 {
			continue
		}
		out = append(out, so.acquires...)
	}
	return out
}

// waitCalls returns the non-deferred calls to the wait method on recv in fn. The receiver must be
// the very value the spawner was called on, so both calls reach the same object.
func waitCalls(fn *ssa.Function, recv ssa.Value, wait string) []ssa.Instruction {
	if recv == nil || recv.Referrers() == nil {
		return nil
	}
	var out []ssa.Instruction
	for _, r := range *recv.Referrers() {
		c, ok := r.(*ssa.Call)
		if !ok || c.Call.IsInvoke() || len(c.Call.Args) == 0 || c.Call.Args[0] != recv || c.Parent() != fn {
			continue
		}
		callee := c.Call.StaticCallee()
		if callee == nil {
			continue
		}
		if obj, ok := callee.Object().(*types.Func); ok && obj.FullName() == wait {
			out = append(out, c)
		}
	}
	return out
}

// stopIfJoins returns the *ssa.If instructions in fn whose branch condition checks the boolean
// result of (*time.Timer).Stop (for time.AfterFunc) or stop() (for context.AfterFunc) on spawnCall.
// When Stop() returns true, the callback was stopped before starting and never runs.
func stopIfJoins(fn *ssa.Function, spawnCall *ssa.Call, via string) []*ssa.If {
	var out []*ssa.If
	isSpawnHandle := func(v ssa.Value) bool {
		if v == spawnCall {
			return true
		}
		if u, ok := v.(*ssa.UnOp); ok && u.Op == token.MUL {
			if sv := uncapturedSingleStore(u); sv == spawnCall {
				return true
			}
		}
		return false
	}
	isStopCall := func(v ssa.Value) bool {
		c, ok := v.(*ssa.Call)
		if !ok || c.Call.IsInvoke() || c.Parent() != fn {
			return false
		}
		switch via {
		case "time.AfterFunc":
			if len(c.Call.Args) != 1 || !isSpawnHandle(c.Call.Args[0]) {
				return false
			}
			callee := c.Call.StaticCallee()
			if callee == nil {
				return false
			}
			obj, ok := callee.Object().(*types.Func)
			return ok && obj.FullName() == "(*time.Timer).Stop"
		case "context.AfterFunc":
			return len(c.Call.Args) == 0 && isSpawnHandle(c.Call.Value)
		}
		return false
	}
	for _, b := range fn.Blocks {
		if len(b.Instrs) == 0 {
			continue
		}
		iff, ok := b.Instrs[len(b.Instrs)-1].(*ssa.If)
		if !ok {
			continue
		}
		cond, _ := unwrapBoolCond(iff.Cond)
		if isStopCall(cond) {
			out = append(out, iff)
		}
	}
	return out
}

// releasedClean reports whether no access to the moved memory can run after any release. A plain
// release precedes every deferred call; a deferred release precedes the deferred calls registered
// after it (they run first) and follows those registered before it.
func releasedClean(rels, accesses []ssa.Instruction, defers []*ssa.Defer) bool {
	for _, r := range rels {
		if d, ok := r.(*ssa.Defer); ok {
			for _, d2 := range defers {
				if d2 == d || ssautil.ReachableAfter(d2)(d) {
					return false
				}
			}
			continue
		}
		if len(defers) > 0 {
			return false
		}
		after := ssautil.ReachableAfter(r)
		for _, a := range accesses {
			if after(a) {
				return false
			}
		}
	}
	return true
}

// selectAcquire records a parent *ssa.Select receive case and its target CFG edge.
type selectAcquire struct {
	sel  *ssa.Select
	edge cfgEdge
}

// inlineAcquire records a synchronously-called closure in the parent that receives from the
// channel before returning (e.g., func() { defer ...; <-c }()).
type inlineAcquire struct {
	mc   *ssa.MakeClosure
	call *ssa.Call
	fn   *ssa.Function
	recv *ssa.UnOp
}

// syncObj records every operation on one channel or WaitGroup made in the parent.
type syncObj struct {
	st             *state
	isChan         bool
	makeChan       *ssa.MakeChan                       // parent's MakeChan allocation (when isChan)
	cellAlloc      *ssa.Alloc                          // captured channel variable's Alloc (when via walkCell)
	acquires       []ssa.Instruction                   // parent unconditional receives / Wait calls
	selectAcquires []selectAcquire                     // parent select receive cases
	inlineAcquires []inlineAcquire                     // parent sync inline closures that receive
	recvCount      int                                 // total receives on this channel across parent & closures
	releases       map[*ssa.Function][]ssa.Instruction // sends, closes, Done calls, or clean helper calls
	hasClose       map[*ssa.Function]bool              // true if fn releases via close or a helper that may close
	closures       map[*ssa.Function]*ssa.MakeClosure  // closures that capture the object
	adds           []*ssa.Call                         // WaitGroup.Add calls in the parent
	cellStore      *ssa.Store                          // the one store into a captured channel variable
}

// syncObject returns o's operations when o is a channel or WaitGroup the parent creates and every
// use of it is one the join rule understands; otherwise nil.
func syncObject(st *state, parent *ssa.Function, o ssa.Value) *syncObj {
	so := &syncObj{
		st:       st,
		releases: map[*ssa.Function][]ssa.Instruction{},
		hasClose: map[*ssa.Function]bool{},
		closures: map[*ssa.Function]*ssa.MakeClosure{},
	}
	ok := false
	switch o := o.(type) {
	case *ssa.MakeChan:
		so.isChan = true
		so.makeChan = o
		ok = so.walk(parent, o, true)
	case *ssa.Alloc:
		switch {
		case isWaitGroupPtr(o.Type()):
			ok = so.walk(parent, o, true)
		case isChanCell(o.Type()):
			so.isChan = true
			so.cellAlloc = o
			ok = so.walkCell(parent, o, true)
		}
	}
	if !ok {
		return nil
	}
	if !so.isChan && !so.waitGroupOK() {
		return nil
	}
	return so
}

func isChanCell(t types.Type) bool {
	p, ok := t.(*types.Pointer)
	if !ok {
		return false
	}
	_, ok = p.Elem().Underlying().(*types.Chan)
	return ok
}

func isWaitGroupPtr(t types.Type) bool {
	p, ok := types.Unalias(t).(*types.Pointer)
	if !ok {
		return false
	}
	n, ok := types.Unalias(p.Elem()).(*types.Named)
	if !ok {
		return false
	}
	obj := n.Obj()
	return obj.Pkg() != nil && obj.Pkg().Path() == "sync" && obj.Name() == "WaitGroup"
}

// walkCell visits the uses of a captured channel variable's cell: SSA captures every variable by
// reference, so `c := make(chan T)` reaches its closures as a cell holding the channel. The cell is
// accepted when it is written exactly once, in the parent, with a channel the parent makes, and is
// otherwise only loaded or captured. Each load is then one of the channel's values.
func (so *syncObj) walkCell(fn *ssa.Function, cell ssa.Value, inParent bool) bool {
	for _, r := range *cell.Referrers() {
		switch r := r.(type) {
		case *ssa.DebugRef:
		case *ssa.MakeClosure:
			if !inParent {
				return false
			}
			cf := r.Fn.(*ssa.Function)
			so.closures[cf] = r
			beforeRecvs := so.recvCount
			for j, b := range r.Bindings {
				if b == cell && !so.walkCell(cf, cf.FreeVars[j], false) {
					return false
				}
			}
			if so.isChan && so.recvCount > beforeRecvs {
				if call := soleSyncCall(r); call != nil {
					if recv := unconditionalEntryRecv(cf, cell, r); recv != nil {
						so.inlineAcquires = append(so.inlineAcquires, inlineAcquire{mc: r, call: call, fn: cf, recv: recv})
					}
				}
			}
		case *ssa.Store:
			mk, ok := r.Val.(*ssa.MakeChan)
			if !inParent || r.Addr != cell || !ok || so.cellStore != nil {
				return false
			}
			so.cellStore = r
			so.makeChan = mk
			if !so.walk(fn, mk, inParent) {
				return false
			}
		case *ssa.UnOp:
			if r.Op != token.MUL || !so.walk(fn, r, inParent) {
				return false
			}
		default:
			return false
		}
	}
	return so.cellStore != nil
}

// walk visits the uses of v in fn. It is a whitelist: any use it does not recognise (passing the
// object to a call, converting it, storing it, capturing it twice over) rejects the object.
func (so *syncObj) walk(fn *ssa.Function, v ssa.Value, inParent bool) bool {
	for _, r := range *v.Referrers() {
		switch r := r.(type) {
		case *ssa.DebugRef:
		case *ssa.Store:
			// Only the single store that fills a captured channel variable's cell.
			if r != so.cellStore || r.Val != v {
				return false
			}
		case *ssa.MakeClosure:
			if !inParent {
				return false
			}
			cf := r.Fn.(*ssa.Function)
			so.closures[cf] = r
			beforeRecvs := so.recvCount
			for j, b := range r.Bindings {
				if b == v && !so.walk(cf, cf.FreeVars[j], false) {
					return false
				}
			}
			if so.isChan && so.recvCount > beforeRecvs {
				if call := soleSyncCall(r); call != nil {
					if recv := unconditionalEntryRecv(cf, v, r); recv != nil {
						so.inlineAcquires = append(so.inlineAcquires, inlineAcquire{mc: r, call: call, fn: cf, recv: recv})
					}
				}
			}
		case *ssa.ChangeType:
			if !so.isChan {
				return false
			}
			if _, ok := r.Type().Underlying().(*types.Chan); !ok || !so.walk(fn, r, inParent) {
				return false
			}
		case *ssa.UnOp:
			if !so.isChan || r.Op != token.ARROW {
				return false
			}
			so.recvCount++
			if inParent {
				so.acquires = append(so.acquires, r)
			}
		case *ssa.Send:
			if !so.isChan || r.X == v {
				return false
			}
			so.releases[fn] = append(so.releases[fn], r)
		case *ssa.Select:
			if !so.isChan {
				return false
			}
			for idx, s := range r.States {
				if s.Send == v {
					return false
				}
				if s.Chan == v {
					switch s.Dir {
					case types.SendOnly:
						so.releases[fn] = append(so.releases[fn], r)
					case types.RecvOnly:
						so.recvCount++
						if inParent {
							if e, ok := selectCaseEdge(r, idx); ok {
								so.selectAcquires = append(so.selectAcquires, selectAcquire{sel: r, edge: e})
							} else if r.Blocking && len(r.States) == 1 {
								so.acquires = append(so.acquires, r)
							}
						}
					}
				}
			}
		case *ssa.Call:
			if !so.call(fn, r, r.Common(), v, inParent, false) {
				return false
			}
		case *ssa.Defer:
			if !so.call(fn, r, r.Common(), v, inParent, true) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func (so *syncObj) call(fn *ssa.Function, ins ssa.Instruction, cc *ssa.CallCommon, v ssa.Value, inParent, deferred bool) bool {
	if cc.IsInvoke() || cc.Value == v {
		return false
	}
	if b, ok := cc.Value.(*ssa.Builtin); ok {
		if !so.isChan {
			return false
		}
		switch b.Name() {
		case "len", "cap":
			return true
		case "close":
			so.releases[fn] = append(so.releases[fn], ins)
			so.hasClose[fn] = true
			return true
		}
		return false
	}
	callee := cc.StaticCallee()
	if callee == nil {
		return false
	}
	if so.isChan {
		if so.st == nil {
			return false
		}
		argIdx := -1
		for i, a := range cc.Args {
			if a == v {
				if argIdx >= 0 {
					return false
				}
				argIdx = i
			}
		}
		if argIdx < 0 {
			return false
		}
		sum := so.st.summary(callee)
		if !sum.chanReleases(argIdx) {
			return false
		}
		so.releases[fn] = append(so.releases[fn], ins)
		if sum.chanMayClose(argIdx) {
			so.hasClose[fn] = true
		}
		return true
	}
	if len(cc.Args) == 0 || cc.Args[0] != v || slices.Contains(cc.Args[1:], v) {
		return false
	}
	obj, ok := callee.Object().(*types.Func)
	if !ok {
		return false
	}
	switch obj.FullName() {
	case "(*sync.WaitGroup).Add":
		c, isCall := ins.(*ssa.Call)
		if !inParent || !isCall {
			return false
		}
		so.adds = append(so.adds, c)
	case "(*sync.WaitGroup).Done":
		if inParent {
			return false
		}
		so.releases[fn] = append(so.releases[fn], ins)
	case "(*sync.WaitGroup).Wait":
		if inParent && !deferred {
			so.acquires = append(so.acquires, ins)
		}
	case "(*sync.WaitGroup).Go":
		if !inParent || deferred {
			return false
		}
	default:
		return false
	}
	return true
}

// waitGroupOK checks that Wait returning implies every Done-calling goroutine has called Done:
// every Done runs in a goroutine started once per run of the parent and at most once per path
// through it; every Add is in the parent, adds a positive constant, runs at most once and before
// any of those goroutines starts; and the Adds sum to the number of those goroutines.
func (so *syncObj) waitGroupOK() bool {
	var starts []ssa.Instruction
	for cf, rels := range so.releases {
		mc := so.closures[cf]
		if mc == nil {
			return false
		}
		start := soleSpawnWithState(so.st, mc, true)
		if start == nil {
			return false
		}
		for _, a := range rels {
			after := ssautil.ReachableAfter(a)
			for _, b := range rels {
				if after(b) {
					return false
				}
			}
		}
		starts = append(starts, start)
	}
	var sum int64
	for _, a := range so.adds {
		c, ok := a.Call.Args[1].(*ssa.Const)
		if !ok || c.Value == nil {
			return false
		}
		k := c.Int64()
		if k <= 0 || ssautil.ReachableAfter(a)(a) {
			return false
		}
		for _, s := range starts {
			if !ssautil.Dominates(a, s) {
				return false
			}
		}
		sum += k
	}
	return sum == int64(len(starts))
}

// loopLocalOK reports whether a channel syncObj is freshly allocated inside the same loop body
// before start on every iteration (so each iteration's goroutine has its own distinct channel).
func (so *syncObj) loopLocalOK(start ssa.Instruction) bool {
	if !so.isChan || so.makeChan == nil || !ssautil.Dominates(so.makeChan, start) {
		return false
	}
	if reachableWithoutKill(start, start, so.makeChan) {
		return false
	}
	if so.cellAlloc != nil {
		if !ssautil.Dominates(so.cellAlloc, start) || reachableWithoutKill(start, start, so.cellAlloc) {
			return false
		}
	}
	return true
}

// sequentialAcquiresFor checks whether multiple releasing closures on a single channel execute in
// strict sequential turns separated by unconditional receives in the parent:
//
//	spawn_0 -> recv_0 -> spawn_1 -> recv_1 -> ... -> spawn_{k-1}
//
// where every closure releases at most once and no prior closure closes the channel. When this
// holds, it returns the acquires that belong to target's turn.
func (so *syncObj) sequentialAcquiresFor(st *state, parent, target *ssa.Function, inLoop bool) ([]ssa.Instruction, []selectAcquire, bool) {
	if !so.isChan || len(so.releases[parent]) > 0 {
		return nil, nil, false
	}
	type turn struct {
		fn    *ssa.Function
		spawn ssa.Instruction
	}
	turns := make([]turn, 0, len(so.releases))
	for cf, rels := range so.releases {
		mc := so.closures[cf]
		if mc == nil {
			return nil, nil, false
		}
		sp := soleSpawnWithState(st, mc, false)
		if sp == nil {
			return nil, nil, false
		}
		if inLoop {
			if !so.loopLocalOK(sp) {
				return nil, nil, false
			}
		} else if ssautil.ReachableAfter(sp)(sp) {
			return nil, nil, false
		}
		// Each releasing closure must release at most once per execution.
		for _, a := range rels {
			after := ssautil.ReachableAfter(a)
			for _, b := range rels {
				if after(b) {
					return nil, nil, false
				}
			}
		}
		turns = append(turns, turn{fn: cf, spawn: sp})
	}
	sort.Slice(turns, func(i, j int) bool {
		return ssautil.Dominates(turns[i].spawn, turns[j].spawn)
	})
	targetIdx := -1
	for i := range turns {
		if turns[i].fn == target {
			targetIdx = i
		}
		if i+1 < len(turns) {
			if !ssautil.Dominates(turns[i].spawn, turns[i+1].spawn) {
				return nil, nil, false
			}
			// A prior closure that closes the channel would leave it permanently closed for later turns.
			if so.hasClose[turns[i].fn] {
				return nil, nil, false
			}
			// Must have an unconditional receive between turns[i].spawn and turns[i+1].spawn.
			foundBarrier := false
			for _, a := range so.acquires {
				if u, ok := a.(*ssa.UnOp); ok && u.Op == token.ARROW {
					if ssautil.Dominates(turns[i].spawn, a) && ssautil.Dominates(a, turns[i+1].spawn) {
						foundBarrier = true
						break
					}
				}
			}
			if !foundBarrier {
				return nil, nil, false
			}
		}
	}
	if targetIdx < 0 {
		return nil, nil, false
	}
	mySpawn := turns[targetIdx].spawn
	var nextSpawn ssa.Instruction
	if targetIdx+1 < len(turns) {
		nextSpawn = turns[targetIdx+1].spawn
	}
	var acqInstrs []ssa.Instruction
	for _, a := range so.acquires {
		if ssautil.Dominates(mySpawn, a) && (nextSpawn == nil || ssautil.Dominates(a, nextSpawn)) {
			acqInstrs = append(acqInstrs, a)
		}
	}
	var acqSels []selectAcquire
	for _, sa := range so.selectAcquires {
		if ssautil.Dominates(mySpawn, sa.sel) && (nextSpawn == nil || ssautil.Dominates(sa.sel, nextSpawn)) {
			acqSels = append(acqSels, sa)
		}
	}
	return acqInstrs, acqSels, true
}

// deadUnbufferedSendChan reports whether ch is a local unbuffered channel (size 0) created in
// parent that never escapes and has zero receives anywhere, so a send on it can never complete.
func deadUnbufferedSendChan(st *state, parent *ssa.Function, ch ssa.Value) bool {
	var root ssa.Value
	switch x := ch.(type) {
	case *ssa.MakeChan:
		root = x
	case *ssa.UnOp:
		if x.Op == token.MUL {
			root = x.X
		}
	}
	if root == nil {
		return false
	}
	so := syncObject(st, parent, root)
	if so == nil || !so.isChan || so.makeChan == nil || so.recvCount != 0 {
		return false
	}
	c, ok := so.makeChan.Size.(*ssa.Const)
	return ok && c.Value != nil && c.Int64() == 0
}

func joinFieldPath(prefix, suffix string) string {
	if prefix == "" {
		return suffix
	}
	if suffix == "" {
		return prefix
	}
	return prefix + "." + suffix
}

// computeFutureJoins handles single-use request-reply future structs sent on a channel:
// a freshly allocated local struct whose reply channel field is initialized before the send
// (directly via MakeChan or via a FutureInit method) and never overwritten.
func (st *state) computeFutureJoins(g *graph, t transfer) joinSet {
	v := t.v
	for {
		switch x := v.(type) {
		case *ssa.ChangeType:
			v = x.X
		case *ssa.MakeInterface:
			v = x.X
		default:
			goto unwrapped
		}
	}
unwrapped:
	alloc, ok := v.(*ssa.Alloc)
	if !ok || alloc.Parent() != g.fn {
		return joinSet{}
	}
	ptr, ok := alloc.Type().Underlying().(*types.Pointer)
	if !ok {
		return joinSet{}
	}
	if _, ok := ptr.Elem().Underlying().(*types.Struct); !ok {
		return joinSet{}
	}
	// If the send is inside a loop, require a fresh struct allocation per iteration.
	if ssautil.ReachableAfter(t.instr)(t.instr) {
		if !ssautil.Dominates(alloc, t.instr) || reachableWithoutKill(t.instr, t.instr, alloc) {
			return joinSet{}
		}
	}

	// Collect all FieldAddr chains rooted at alloc and find the unique initialized reply channel field.
	var initPaths []string
	var fieldAddrs []*ssa.FieldAddr
	storeCount := map[string]int{}
	var collectFieldAddrs func(cur ssa.Value)
	collectFieldAddrs = func(cur ssa.Value) {
		refs := cur.Referrers()
		if refs == nil {
			return
		}
		for _, r := range *refs {
			switch r := r.(type) {
			case *ssa.FieldAddr:
				fieldAddrs = append(fieldAddrs, r)
				collectFieldAddrs(r)
			case *ssa.Store:
				if r.Addr == cur {
					if path, ok := fieldPathFrom(cur, alloc); ok && path != "" {
						storeCount[path]++
						if _, isMk := r.Val.(*ssa.MakeChan); isMk && ssautil.Dominates(r, t.instr) {
							initPaths = append(initPaths, path)
						}
					}
				}
			case *ssa.Call:
				cc := r.Common()
				if cc.IsInvoke() || len(cc.Args) == 0 || cc.Args[0] != cur {
					continue
				}
				callee := cc.StaticCallee()
				if callee == nil {
					continue
				}
				if fi := st.summary(callee).futureInit; fi != "" && ssautil.Dominates(r, t.instr) {
					if prefix, ok := fieldPathFrom(cur, alloc); ok {
						path := joinFieldPath(prefix, fi)
						initPaths = append(initPaths, path)
						storeCount[path]++
					}
				}
			}
		}
	}
	collectFieldAddrs(alloc)
	slices.Sort(initPaths)
	initPaths = slices.Compact(initPaths)
	if len(initPaths) != 1 {
		return joinSet{}
	}
	chanPath := initPaths[0]
	if storeCount[chanPath] != 1 {
		return joinSet{}
	}

	var out joinSet
	// Helper to mark a chain of FieldAddr instructions from alloc down to addr as safe skips.
	markFieldChainSkip := func(addr ssa.Value) {
		cur := addr
		for cur != alloc {
			fa, ok := cur.(*ssa.FieldAddr)
			if !ok {
				break
			}
			out.addSkip(fa)
			cur = fa.X
		}
	}

	// 1. Direct reply-channel waits: loads of chanPath used only for receive / select RecvOnly.
	for _, fa := range fieldAddrs {
		path, ok := fieldPathFrom(fa, alloc)
		if !ok || path != chanPath {
			continue
		}
		faRefs := fa.Referrers()
		if faRefs == nil {
			continue
		}
		allSafe := true
		var safeLoads []*ssa.UnOp
		for _, r := range *faRefs {
			switch r := r.(type) {
			case *ssa.DebugRef:
			case *ssa.Store:
				if !ssautil.Dominates(r, t.instr) {
					allSafe = false
				}
			case *ssa.UnOp:
				if r.Op == token.MUL {
					safeLoads = append(safeLoads, r)
				} else {
					allSafe = false
				}
			default:
				allSafe = false
			}
		}
		if !allSafe || len(safeLoads) == 0 {
			continue
		}
		for _, ld := range safeLoads {
			ldRefs := ld.Referrers()
			if ldRefs == nil {
				continue
			}
			ldSafe := true
			var recvInstrs []ssa.Instruction
			var selEdges []cfgEdge
			var selInstrs []*ssa.Select
			for _, r := range *ldRefs {
				switch r := r.(type) {
				case *ssa.DebugRef:
				case *ssa.UnOp:
					if r.Op == token.ARROW {
						recvInstrs = append(recvInstrs, r)
					} else {
						ldSafe = false
					}
				case *ssa.Select:
					matched := false
					for idx, s := range r.States {
						if s.Send == ld {
							ldSafe = false
							break
						}
						if s.Chan == ld {
							if s.Dir != types.RecvOnly {
								ldSafe = false
								break
							}
							matched = true
							if e, ok := selectCaseEdge(r, idx); ok {
								selEdges = append(selEdges, e)
							} else if r.Blocking && len(r.States) == 1 {
								recvInstrs = append(recvInstrs, r)
							}
						}
					}
					if matched && ldSafe {
						selInstrs = append(selInstrs, r)
					}
				default:
					ldSafe = false
				}
			}
			if !ldSafe {
				continue
			}
			markFieldChainSkip(fa)
			out.addSkip(ld)
			for _, ri := range recvInstrs {
				out.addSkip(ri)
				out.addInstr(ri)
			}
			for _, si := range selInstrs {
				out.addSkip(si)
			}
			for _, se := range selEdges {
				out.addEdge(se)
			}
		}
	}

	// 2. Method-based FutureWait calls on alloc (or embedded struct FieldAddr prefix).
	checkWaitCalls := func(cur ssa.Value) {
		refs := cur.Referrers()
		if refs == nil {
			return
		}
		prefix, ok := fieldPathFrom(cur, alloc)
		if !ok {
			return
		}
		for _, r := range *refs {
			c, ok := r.(*ssa.Call)
			if !ok {
				continue
			}
			cc := c.Common()
			if cc.IsInvoke() || len(cc.Args) == 0 || cc.Args[0] != cur {
				continue
			}
			callee := cc.StaticCallee()
			if callee == nil {
				continue
			}
			fw := st.summary(callee).futureWait
			if futureWaitMatches(prefix, fw, chanPath) {
				markFieldChainSkip(cur)
				out.addSkip(c)
				out.addInstr(c)
			}
		}
	}
	checkWaitCalls(alloc)
	for _, fa := range fieldAddrs {
		checkWaitCalls(fa)
	}

	// 3. Returning the future handle itself (e.g., return logFuture as Future interface) when the
	// struct's method set provides a FutureWait method for chanPath.
	if st.hasFutureWaitMethod(alloc.Type(), chanPath) {
		if refs := alloc.Referrers(); refs != nil {
			for _, r := range *refs {
				switch r := r.(type) {
				case *ssa.Return:
					out.addSkip(r)
				case *ssa.MakeInterface:
					if r.X != alloc || r.Referrers() == nil {
						continue
					}
					onlyReturn := true
					var rets []*ssa.Return
					for _, mr := range *r.Referrers() {
						switch mr := mr.(type) {
						case *ssa.DebugRef:
						case *ssa.Return:
							rets = append(rets, mr)
						default:
							onlyReturn = false
						}
					}
					if onlyReturn && len(rets) > 0 {
						out.addSkip(r)
						for _, ret := range rets {
							out.addSkip(ret)
						}
					}
				}
			}
		}
	}

	return out
}

// selectCaseEdge returns the exact CFG edge (dispatchBlock -> caseBlock) taken when sel selects
// case stateIdx. Using the edge rather than just the target block ensures that empty select cases
// jumping directly to select.done do not kill sibling branches that also jump to select.done.
func selectCaseEdge(sel *ssa.Select, stateIdx int) (cfgEdge, bool) {
	cb := selectCaseBlock(sel, stateIdx)
	if cb == nil {
		return cfgEdge{}, false
	}
	var extract *ssa.Extract
	for _, r := range *sel.Referrers() {
		if ext, ok := r.(*ssa.Extract); ok && ext.Index == 0 {
			extract = ext
			break
		}
	}
	if extract == nil {
		return cfgEdge{}, false
	}
	for _, r := range *extract.Referrers() {
		bin, ok := r.(*ssa.BinOp)
		if !ok || bin.Op != token.EQL {
			continue
		}
		c, ok := bin.Y.(*ssa.Const)
		if !ok || c.IsNil() || c.Int64() != int64(stateIdx) {
			c, ok = bin.X.(*ssa.Const)
			if !ok || c.IsNil() || c.Int64() != int64(stateIdx) {
				continue
			}
		}
		for _, ir := range *bin.Referrers() {
			if ifIns, ok := ir.(*ssa.If); ok {
				b := ifIns.Block()
				if len(b.Succs) > 0 && b.Succs[0] == cb {
					return cfgEdge{from: b, to: cb}, true
				}
			}
		}
	}
	return cfgEdge{}, false
}

// soleSyncCall returns the single direct synchronous *ssa.Call of mc when that is mc's only use.
func soleSyncCall(mc *ssa.MakeClosure) *ssa.Call {
	var call *ssa.Call
	for _, r := range *mc.Referrers() {
		if _, dbg := r.(*ssa.DebugRef); dbg {
			continue
		}
		c, ok := r.(*ssa.Call)
		if !ok || call != nil || c.Call.Value != mc || slices.Contains(c.Call.Args, ssa.Value(mc)) {
			return nil
		}
		call = c
	}
	return call
}

// unconditionalEntryRecv returns an unconditional receive *ssa.UnOp(ARROW) on the channel freevar
// in cf.Blocks[0] when no instruction before it can access captured variables or panic.
func unconditionalEntryRecv(cf *ssa.Function, parentChan ssa.Value, mc *ssa.MakeClosure) *ssa.UnOp {
	if len(cf.Blocks) == 0 {
		return nil
	}
	chanFVs := map[ssa.Value]bool{}
	for j, b := range mc.Bindings {
		if b == parentChan {
			chanFVs[cf.FreeVars[j]] = true
		}
	}
	for _, ins := range cf.Blocks[0].Instrs {
		switch x := ins.(type) {
		case *ssa.DebugRef, *ssa.MakeClosure, *ssa.Defer:
		case *ssa.UnOp:
			if x.Op == token.ARROW {
				if chanFVs[x.X] {
					return x
				}
				if ld, ok := x.X.(*ssa.UnOp); ok && ld.Op == token.MUL && chanFVs[ld.X] {
					return x
				}
			}
			if x.Op == token.MUL && chanFVs[x.X] {
				continue
			}
			return nil
		default:
			return nil
		}
	}
	return nil
}

// inlineClosureAccessAfterRecv reports whether every instruction in ic.fn (outside defers, which
// run after ic.recv since ic.recv is in the entry block with no panicking ops before it) that
// touches any variable captured by spawnMC runs after ic.recv.
func inlineClosureAccessAfterRecv(ic inlineAcquire, g *graph, spawnMC *ssa.MakeClosure) bool {
	captured := map[ssa.Value]bool{}
	for _, b := range spawnMC.Bindings {
		if g.val(b) != nil {
			captured[b] = true
		}
	}
	movedFVs := map[ssa.Value]bool{}
	for j, b := range ic.mc.Bindings {
		if captured[b] {
			movedFVs[ic.fn.FreeVars[j]] = true
		}
	}
	if len(movedFVs) == 0 {
		return true
	}
	for _, b := range ic.fn.Blocks {
		for _, ins := range b.Instrs {
			switch ins.(type) {
			case *ssa.DebugRef, *ssa.MakeClosure, *ssa.Defer:
				continue
			}
			var opBuf [8]*ssa.Value
			for _, op := range ins.Operands(opBuf[:0]) {
				if op != nil && *op != nil && movedFVs[*op] {
					if !ssautil.Dominates(ic.recv, ins) {
						return false
					}
				}
			}
		}
	}
	return true
}

// computeStartBarrier checks whether goroutine f blocks on a parent-controlled channel barrier
// before its first access to moved memory:
//   - Case A: f receives from a parent-local channel (or blocking select of parent-local channels)
//     whose only senders/closes are in parent.
//   - Case B: f sends on a parent-local unbuffered channel (Size == 0) whose only receivers are in
//     parent.
//
// When this holds, returns a predicate reporting whether an instruction in parent can execute after
// any of the parent's barrier-releasing operations. Uses where the predicate is false run strictly
// before f is unblocked and cannot race with f.
func (st *state) computeStartBarrier(parent *ssa.Function, mc *ssa.MakeClosure, f *ssa.Function, accesses []ssa.Instruction) func(ssa.Instruction) bool {
	// Map each channel FreeVar (and its loads) in f to its syncObj in parent.
	fvSync := map[ssa.Value]*syncObj{}
	for j, b := range mc.Bindings {
		so := syncObject(st, parent, b)
		if so == nil || !so.isChan {
			continue
		}
		fv := f.FreeVars[j]
		fvSync[fv] = so
		if refs := fv.Referrers(); refs != nil {
			for _, r := range *refs {
				if ld, ok := r.(*ssa.UnOp); ok && ld.Op == token.MUL {
					fvSync[ld] = so
				}
			}
		}
	}
	if len(fvSync) == 0 {
		return nil
	}

	dominatesAll := func(barrier ssa.Instruction) bool {
		for _, a := range accesses {
			if a == barrier || !ssautil.Dominates(barrier, a) {
				return false
			}
		}
		return true
	}

	onlyParentReleases := func(so *syncObj) bool {
		for fn := range so.releases {
			if fn != parent {
				return false
			}
		}
		return true
	}

	var parentOps []ssa.Instruction
	found := false
	for _, b := range f.Blocks {
		for _, ins := range b.Instrs {
			switch x := ins.(type) {
			case *ssa.UnOp:
				if x.Op != token.ARROW {
					continue
				}
				so := fvSync[x.X]
				if so == nil || !onlyParentReleases(so) || len(so.releases[parent]) == 0 {
					continue
				}
				if dominatesAll(x) {
					parentOps = so.releases[parent]
					found = true
				}
			case *ssa.Select:
				if !x.Blocking || len(x.States) == 0 {
					continue
				}
				allRecvParent := true
				var ops []ssa.Instruction
				for _, s := range x.States {
					if s.Dir != types.RecvOnly {
						allRecvParent = false
						break
					}
					so := fvSync[s.Chan]
					if so == nil || !onlyParentReleases(so) {
						allRecvParent = false
						break
					}
					ops = append(ops, so.releases[parent]...)
				}
				if allRecvParent && len(ops) > 0 && dominatesAll(x) {
					parentOps = ops
					found = true
				}
			case *ssa.Send:
				so := fvSync[x.Chan]
				if so == nil || so.makeChan == nil {
					continue
				}
				c, ok := so.makeChan.Size.(*ssa.Const)
				if !ok || c.Value == nil || c.Int64() != 0 {
					continue
				}
				// Unbuffered channel whose only receivers are plain receives in parent.
				if so.recvCount == 0 || so.recvCount != len(so.acquires) || len(so.selectAcquires) != 0 {
					continue
				}
				if dominatesAll(x) {
					parentOps = so.acquires
					found = true
				}
			}
			if found {
				break
			}
		}
		if found {
			break
		}
	}
	if !found || len(parentOps) == 0 {
		return nil
	}
	preds := make([]func(ssa.Instruction) bool, len(parentOps))
	for i, op := range parentOps {
		preds[i] = ssautil.ReachableAfter(op)
	}
	return func(ins ssa.Instruction) bool {
		for _, p := range preds {
			if p(ins) {
				return true
			}
		}
		return false
	}
}

// hasFutureWaitMethod reports whether t's method set has a method whose summary waits on chanPath
// (or a promoted embedded method matching the suffix of chanPath).
func (st *state) hasFutureWaitMethod(t types.Type, chanPath string) bool {
	if st.ssa == nil || st.ssa.Pkg == nil || st.ssa.Pkg.Prog == nil {
		return false
	}
	mset := st.ssa.Pkg.Prog.MethodSets.MethodSet(t)
	for i := range mset.Len() {
		sel := mset.At(i)
		obj, ok := sel.Obj().(*types.Func)
		if !ok {
			continue
		}
		fn := st.ssa.Pkg.Prog.FuncValue(obj.Origin())
		if fn == nil {
			continue
		}
		fw := st.summary(fn).futureWait
		if fw == "" {
			continue
		}
		for _, wp := range strings.Split(fw, ",") {
			if wp == "" {
				continue
			}
			if wp == chanPath || (len(chanPath) > len(wp) && chanPath[len(chanPath)-len(wp)-1] == '.' && chanPath[len(chanPath)-len(wp):] == wp) {
				return true
			}
		}
	}
	return false
}

func futureWaitMatches(prefix, fw, chanPath string) bool {
	if fw == "" {
		return false
	}
	for _, wp := range strings.Split(fw, ",") {
		if wp != "" && joinFieldPath(prefix, wp) == chanPath {
			return true
		}
	}
	return false
}
