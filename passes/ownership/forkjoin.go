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
//   - onceEdges: edges that kill it too, but only until the path comes to the instruction again that
//     made the move, as in the next turn of a loop: they tell how that ended when it was last run
//   - skipInstrs: instructions that access an immutable reply-channel field or wait/return a
//     locally allocated future handle without racing with the responder
//   - afterBarrier: when non-nil, the goroutine blocks on a parent-signalled start barrier before
//     its first access to moved memory; parent uses where afterBarrier(ins) is false run strictly
//     before the barrier is released and cannot race with the goroutine.
type joinSet struct {
	instrs       map[ssa.Instruction]bool
	edges        map[cfgEdge]bool
	onceEdges    map[cfgEdge]bool
	skipInstrs   map[ssa.Instruction]bool
	afterBarrier func(ssa.Instruction) bool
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

// closed reports whether e ends the move. again tells whether the path has come to the move a second time.
func (js *joinSet) closed(e cfgEdge, again bool) bool {
	return js.edges[e] || !again && js.onceEdges[e]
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
		for _, w := range waitCalls(g.fnAt(c), c.Call.Args[0], "(*os/exec.Cmd).Wait") {
			j.addInstr(w)
		}
		for _, e := range failedEdges(c) {
			j.addEdge(e)
		}
		st.joinCache[key] = j
		return j
	}
	if sp, ok := spawnOfWithState(st, t.instr, t.v); ok {
		j = st.computeJoins(g, sp)
	} else {
		switch t.instr.(type) {
		case *ssa.Send, *ssa.Select:
			j = st.computeFutureJoins(g, t)
		case *ssa.Call:
			if !st.solving {
				j = st.forwardedJoins(g, t)
			}
		}
	}
	st.joinCache[key] = j
	return j
}

// failedEdges returns the edges taken only where the error that c returned is not nil. A Start that fails has
// started no goroutine: it starts them last.
func failedEdges(c *ssa.Call) []cfgEdge {
	var out []cfgEdge
	// branch adds the edges that cond, which tells whether there is an error, decides on.
	branch := func(cond ssa.Value, failed int) {
		for _, r := range *cond.Referrers() {
			if br, ok := r.(*ssa.If); ok && br.Block().Succs[0] != br.Block().Succs[1] {
				out = append(out, cfgEdge{br.Block(), br.Block().Succs[failed]})
			}
		}
	}
	for _, err := range append(readBack(c), c) {
		for _, r := range *err.Referrers() {
			switch r := r.(type) {
			case *ssa.BinOp:
				if r.Op == token.NEQ && isNilComparison(r, err) {
					branch(r, 0)
				} else if r.Op == token.EQL && isNilComparison(r, err) {
					branch(r, 1)
				}
			case *ssa.Call:
				if f := r.Call.StaticCallee(); f != nil && r.Call.Args[0] == err {
					if obj, ok := f.Object().(*types.Func); ok && (obj.FullName() == "errors.As" || obj.FullName() == "errors.Is" && isError(r.Call.Args[1])) {
						branch(r, 0)
					}
				}
			}
		}
	}
	return out
}

// isError reports whether v is an error for certain, and not nil: errors.Is finds nil in nil. A package's
// error variable is taken to be set.
func isError(v ssa.Value) bool {
	switch v := v.(type) {
	case *ssa.MakeInterface:
		return true
	case *ssa.UnOp:
		_, global := v.X.(*ssa.Global)
		return global && v.Op == token.MUL
	}
	return false
}

// readBack returns the reads of v from a variable it was stored in, as far as the end of the block and the
// next store or call, which may set the variable too.
func readBack(v *ssa.Call) []ssa.Value {
	var out []ssa.Value
	for _, r := range *v.Referrers() {
		st, ok := r.(*ssa.Store)
		if !ok || st.Val != v {
			continue
		}
		instrs := st.Block().Instrs
		for _, ins := range instrs[slices.Index(instrs, ssa.Instruction(st))+1:] {
			if _, ok := ins.(ssa.CallInstruction); ok {
				break
			}
			if next, ok := ins.(*ssa.Store); ok && next.Addr == st.Addr {
				break
			}
			if u, ok := ins.(*ssa.UnOp); ok && u.Op == token.MUL && u.X == st.Addr {
				out = append(out, u)
			}
		}
	}
	return out
}

func (st *state) computeJoins(g *graph, sp spawnSite) joinSet {
	out := st.computeAllJoins(g, sp)
	// A function that waits is plain, but can use simple fields of what it is given before it waits. What a literal called in place does before it waits was looked at already (skipInstrs).
	for ins := range out.instrs {
		if c, ok := ins.(*ssa.Call); ok && !out.skipInstrs[c] && !isGroupMethod(c.Call.StaticCallee()) && leadsTo(g, c.Call.Args, sp) {
			delete(out.instrs, ins)
		}
	}
	return out
}

func (st *state) computeAllJoins(g *graph, sp spawnSite) joinSet {
	if sp.Repeated {
		// A handler runs again on the next request: it never hands anything back.
		return joinSet{}
	}
	mc, ok := sp.fn.(*ssa.MakeClosure)
	if !ok || soleSpawnWithState(st, mc, false) != sp.ins {
		return joinSet{}
	}
	f := mc.Fn.(*ssa.Function)
	// The function that starts f, a literal inlined into g's function or that function itself. Of what the functions
	// around such a literal wait for, only a Wait of the group that f is started on is looked at.
	fn := g.fnAt(sp.ins)
	// The moved memory as F sees it: every captured variable and argument that carries memory in the
	// parent. This is wider than any one transfer's region, which only makes the check stricter.
	var roots []ssa.Value
	for j, b := range mc.Bindings {
		if g.val(b) == nil || g.closureBindingSkipped(mc, j) {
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
			roots = append(roots, f.Params[i])
		}
	}
	if len(roots) == 0 {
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
		for _, e := range c.Data {
			if e.kind == evEscape {
				if isStoreIntoLocalAtomicCell(st, f, mc, e.instr) {
					continue
				}
				return joinSet{}
			}
			if e.kind == evTransfer {
				// Moved on or kept elsewhere: someone still holds it after F's release.
				return joinSet{}
			}
		}
	}
	accesses, defers, ok := fg.accessesTo(region)
	if !ok {
		return joinSet{}
	}

	var out joinSet
	if recv := sp.receiver(); recv != nil {
		if sp.via == "(*sync.WaitGroup).Go" {
			// Validate counter balance and absence of stray Done/Add(-1)/escapes on the WaitGroup.
			if so := syncObject(st, fn, recv); so != nil {
				for _, w := range so.acquires {
					out.addInstr(w)
				}
			}
		} else {
			// Every access of F happens before F returns, so no release check is needed.
			for _, w := range waitCalls(fn, recv, sp.Wait) {
				out.addInstr(w)
			}
		}
		if !st.makesOther(fg) {
			for _, w := range st.waitsAround(g, fn, recv, sp) {
				out.addInstr(w)
			}
		}
	}
	// The function that starts mc is plain, so what else it is given is at most used for simple fields. Those
	// can be among what mc captured, if that is the receiver.
	if _, e, ok := st.wrapperSite(sp.ins, mc); ok && sp.via != "" && !leadsTo(g, givenBeside(sp.ins.(*ssa.Call), mc), sp) {
		for _, w := range st.wrapperJoins(fn, sp, e) {
			out.addInstr(w)
		}
	}
	start := soleSpawnWithState(st, mc, false)
	if start == nil {
		return out
	}
	inLoop := ssautil.ReachableAfter(start)(start)
	if !inLoop {
		if callIns, ok := sp.ins.(*ssa.Call); ok && (sp.via == "time.AfterFunc" || sp.via == "context.AfterFunc") {
			for _, iff := range stopIfJoins(fn, callIns, sp.via) {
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
				if deadUnbufferedSendChan(st, fn, state.Chan) {
					if e, ok := selectCaseEdge(sa.sel, idx); ok {
						out.addEdge(e)
					}
				}
			}
		}
	}
	for _, b := range mc.Bindings {
		so := syncObject(st, fn, b)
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
			acqInstrs, acqSels, ok := so.sequentialAcquiresFor(st, fn, f, inLoop)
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
		for _, e := range so.atomicAcquireEdges {
			out.addEdge(e)
		}
		for _, ins := range so.atomicSkipInstrs {
			out.addSkip(ins)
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
	if !inLoop {
		for _, b := range mc.Bindings {
			if alloc, ok := b.(*ssa.Alloc); ok && st.isPureAtomicLocal(alloc) {
				for _, sibMC := range st.atomicBarrierSiblingSkips(g, fn, alloc, mc) {
					out.addSkip(sibMC)
				}
			}
		}
	}
	if !inLoop && len(accesses) > 0 {
		if ab, ops := st.computeStartBarrier(fn, mc, f, accesses); ab != nil {
			out.afterBarrier = func(ins ssa.Instruction) bool {
				// ab knows the instructions of fn only: what an inlined literal does, its call does, and what is
				// around fn may run after the barrier.
				at := g.siteIn(fn, ins)
				return at == nil || ab(at) || g.runsPast(fn, ins, at, ops, out)
			}
		}
	}
	return out
}

// makesOther reports whether the function of g makes a function value that uses what it captured and is neither run as a
// part of it nor deferred. A goroutine may run that later: the region does not show it if it only writes a plain field.
func (st *state) makesOther(g *graph) bool {
	found := false
	for _, fn := range g.funcs() {
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			mc, ok := ins.(*ssa.MakeClosure)
			if !ok || g.inlinedMCs[mc] || found {
				return
			}
			found = slices.ContainsFunc(*mc.Referrers(), func(ref ssa.Instruction) bool {
				d, deferred := ref.(*ssa.Defer)
				return !deferred || d.Call.Value != mc || slices.Contains(d.Call.Args, ssa.Value(mc))
			}) || st.makesOther(st.graphOf(mc.Fn.(*ssa.Function)))
		})
	}
	return found
}

// waitsAround returns the calls that wait for the callback that sp starts on the group recv in fn, a literal inlined
// into g's function, in the functions around fn:
//
//	for i, x := range slices.All(xs) { wg.Go(func() { out[i] = f(x) }) }
//	wg.Wait()
func (st *state) waitsAround(g *graph, fn *ssa.Function, recv ssa.Value, sp spawnSite) []ssa.Instruction {
	// The group is a variable, or a pointer in one that is set once.
	load, inVariable := recv.(*ssa.UnOp)
	if inVariable {
		recv = load.X
	}
	var out []ssa.Instruction
	for site := g.inlineCallee[fn]; site != nil; site = g.inlineCallee[fn] {
		fn = site.call.Parent()
		switch x := recv.(type) {
		case *ssa.FreeVar:
			recv = g.inlinedBindings[x]
		case *ssa.Parameter:
			recv = g.inlinedArgs[x]
		default:
			return out
		}
		if recv == nil {
			return out
		}
		switch cell, isLocal := recv.(*ssa.Alloc); {
		case inVariable:
			if !isLocal {
				continue
			}
			if uses := usesOfCell(cell); uses.open || len(uses.stores) != 1 {
				return out
			}
			for _, r := range *cell.Referrers() {
				if v, ok := r.(*ssa.UnOp); ok && sp.via != "(*sync.WaitGroup).Go" {
					out = append(out, waitCalls(fn, v, sp.Wait)...)
				}
			}
		case sp.via == "(*sync.WaitGroup).Go":
			if so := syncObjectOf(st, g, fn, recv); so != nil {
				out = append(out, so.acquires...)
			}
		default:
			out = append(out, waitCalls(fn, recv, sp.Wait)...)
		}
	}
	return out
}

// waitCalls returns the non-deferred calls to the wait method on recv in fn. The receiver must be
// the very value the spawner was called on, so both calls reach the same object.
func waitCalls(fn *ssa.Function, recv ssa.Value, wait string) []ssa.Instruction {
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

// accessesTo returns the instructions of g's function that touch memory of region, and which of them are deferred
// calls. What an inlined literal does, the function does at the literal's call. ok is false if the body of a
// range over a function defers a call that touches it: that runs when the function returns.
func (g *graph) accessesTo(region map[*node]bool) (accesses []ssa.Instruction, defers []*ssa.Defer, ok bool) {
	touches := func(ins ssa.Instruction) bool {
		if _, dbg := ins.(*ssa.DebugRef); dbg {
			return false
		}
		var opBuf [8]*ssa.Value
		for _, op := range ins.Operands(opBuf[:0]) {
			if op == nil || *op == nil {
				continue
			}
			if n := g.alias.Lookup(*op); n != nil && region[n] {
				return true
			}
		}
		return false
	}
	ok = true
	for _, fn := range g.funcs() {
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			if !touches(ins) {
				return
			}
			if d, isDefer := ins.(*ssa.Defer); isDefer {
				if fn == g.fn {
					defers = append(defers, d)
				} else if g.deferredTo(d) == g.fn {
					ok = false
				}
			}
			accesses = append(accesses, g.siteIn(g.fn, ins))
		})
	}
	return accesses, defers, ok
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

// syncObj records every operation on one channel, WaitGroup, or pure-atomic cell made in the parent.
type syncObj struct {
	st                 *state
	g                  *graph // see syncObjectOf
	isChan             bool
	isAtomic           bool
	makeChan           *ssa.MakeChan                       // parent's MakeChan allocation (when isChan)
	cellAlloc          *ssa.Alloc                          // captured channel or atomic variable's Alloc
	acquires           []ssa.Instruction                   // parent unconditional receives / Wait calls
	atomicAcquireEdges []cfgEdge                           // parent atomic spin-wait exit edges
	atomicSkipInstrs   []ssa.Instruction                   // parent spin-wait comparisons (e.g. LoadPointer != p)
	selectAcquires     []selectAcquire                     // parent select receive cases
	inlineAcquires     []inlineAcquire                     // parent sync inline closures that receive
	recvCount          int                                 // total receives on this channel across parent & closures
	releases           map[*ssa.Function][]ssa.Instruction // sends, closes, Done calls, or atomic releases
	hasClose           map[*ssa.Function]bool              // true if fn releases via close or a helper that may close
	closures           map[*ssa.Function]*ssa.MakeClosure  // closures that capture the object
	adds               []*ssa.Call                         // WaitGroup.Add calls in the parent
	cellStore          *ssa.Store                          // the one store into a captured channel variable
}

// syncObject returns o's operations when o is a channel, WaitGroup, or pure-atomic cell the parent
// creates and every use of it is one the join rule understands; otherwise nil.
func syncObject(st *state, parent *ssa.Function, o ssa.Value) *syncObj {
	return syncObjectOf(st, nil, parent, o)
}

// syncObjectOf is syncObject where a literal inlined into the function of g may start goroutines on the WaitGroup o.
func syncObjectOf(st *state, g *graph, parent *ssa.Function, o ssa.Value) *syncObj {
	so := &syncObj{
		st:       st,
		g:        g,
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
		case st != nil && st.isPureAtomicLocal(o):
			so.isAtomic = true
			so.cellAlloc = o
			ok = so.walkAtomic(parent, o)
		}
	}
	if !ok {
		return nil
	}
	if !so.isChan && !so.isAtomic && !so.waitGroupOK() {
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
			if !inParent && !so.inlined(fn) {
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
	obj, ok := callee.Object().(*types.Func)
	if !ok || !isGroupMethod(callee) {
		return so.wrapperCall(ins, cc, v, inParent, deferred)
	}
	if len(cc.Args) == 0 || cc.Args[0] != v || slices.Contains(cc.Args[1:], v) {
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
		if !inParent && !so.inlined(fn) || deferred {
			return false
		}
	default:
		return false
	}
	return true
}

// inlined reports whether fn is a literal that is part of the function that makes the WaitGroup (syncObjectOf).
func (so *syncObj) inlined(fn *ssa.Function) bool {
	return so.g != nil && so.g.inlineCallee[fn] != nil
}

// wrapperCall accounts for a call that hands the WaitGroup to a function known to keep its counter right.
func (so *syncObj) wrapperCall(ins ssa.Instruction, cc *ssa.CallCommon, v ssa.Value, inParent, deferred bool) bool {
	i := slices.Index(cc.Args, v)
	if i < 0 || slices.Contains(cc.Args[i+1:], v) || !inParent || deferred {
		return false
	}
	w := so.st.wrapperOf(cc.StaticCallee())
	if !w.counts(i) {
		return false
	}
	if w.waitsFor(i, "") {
		so.acquires = append(so.acquires, ins)
	}
	return true
}

// leadsTo reports whether one of args leads to memory that the start at sp moves: what the function literal started
// captured, and what is passed to it.
func leadsTo(g *graph, args []ssa.Value, sp spawnSite) bool {
	moved := map[*node]bool{}
	move := func(v ssa.Value) {
		if n := g.val(v); n != nil && !isWaitGroupPtr(v.Type()) {
			for r := range g.region(n) {
				moved[r.Find()] = true
			}
		}
	}
	if mc, ok := sp.fn.(*ssa.MakeClosure); ok {
		for j, b := range mc.Bindings {
			if !g.closureBindingSkipped(mc, j) {
				move(b)
			}
		}
	}
	for _, a := range sp.args {
		move(a)
	}
	return slices.ContainsFunc(args, func(a ssa.Value) bool {
		n := g.val(a)
		if n == nil || isWaitGroupPtr(a.Type()) {
			return false
		}
		for r := range g.region(n) {
			if moved[r.Find()] {
				return true
			}
		}
		return false
	})
}

// givenBeside returns what call c is given besides its argument f.
func givenBeside(c *ssa.Call, f ssa.Value) []ssa.Value {
	var out []ssa.Value
	for _, a := range c.Call.Args {
		if a != f {
			out = append(out, a)
		}
	}
	return out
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
		start := soleSpawn(mc, true)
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
	if !ok || alloc.Parent() != g.fnAt(t.instr) {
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

// runsPast reports whether what ins starts before the barrier is released by one of ops may run after it: ins
// defers a call, or starts a goroutine. A deferred call does so if fn may return after the release without waiting
// for the goroutine at a join. ins runs in fn at the instruction at.
func (g *graph) runsPast(fn *ssa.Function, ins, at ssa.Instruction, ops []ssa.Instruction, joins joinSet) bool {
	var spawned, deferred bool
	seen := map[ssa.Instruction]bool{}
	// handTo looks for what s hands the memory that it has to, as long as it is that memory and not a copy.
	var handTo func(s ssa.Instruction)
	handTo = func(s ssa.Instruction) {
		if seen[s] {
			return
		}
		seen[s] = true
		switch s := s.(type) {
		case *ssa.Go:
			spawned = true
		case *ssa.Defer:
			deferred = deferred || g.deferredTo(s) == fn
		case *ssa.MakeClosure, *ssa.UnOp, *ssa.FieldAddr, *ssa.Field, *ssa.IndexAddr, *ssa.Slice, *ssa.MakeInterface,
			*ssa.ChangeType, *ssa.ChangeInterface:
			v := s.(ssa.Value)
			if _, isClosure := v.(*ssa.MakeClosure); !isClosure && g.val(v) == nil {
				return
			}
			for _, r := range *v.Referrers() {
				handTo(r)
			}
		}
	}
	handTo(ins)
	if !spawned && !deferred {
		return false
	}
	later := ssautil.ReachableAfter(at)
	for _, op := range ops {
		if later(op) && (spawned || returnsUnjoined(op, joins)) {
			return true
		}
	}
	return false
}

// computeStartBarrier checks whether goroutine f blocks on a parent-controlled channel barrier
// before its first access to moved memory:
//   - Case A: f receives from a parent-local channel (or blocking select of parent-local channels)
//     whose only senders/closes are in parent.
//   - Case B: f sends on a parent-local unbuffered channel (Size == 0) whose only receivers are in
//     parent.
//
// When this holds, returns a predicate reporting whether an instruction in parent can execute after
// any of the parent's barrier-releasing operations, and those operations. Uses where the predicate is false run strictly
// before f is unblocked and cannot race with f, but for what they leave to run later (runsPast).
func (st *state) computeStartBarrier(parent *ssa.Function, mc *ssa.MakeClosure, f *ssa.Function, accesses []ssa.Instruction) (after func(ssa.Instruction) bool, releases []ssa.Instruction) {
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
		return nil, nil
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
		return nil, nil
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
	}, parentOps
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

// atomicSyncVal represents a known constant or immutable parent SSA value used in a pure-atomic
// release-acquire spin-wait join.
type atomicSyncVal struct {
	isConst bool
	isInt   bool
	isUint  bool
	isNil   bool
	i64     int64
	u64     uint64
	ssaVal  ssa.Value
}

func (a atomicSyncVal) equal(b atomicSyncVal) bool {
	if a.isConst != b.isConst {
		return false
	}
	if a.isConst {
		if a.isNil && b.isNil {
			return true
		}
		if a.isInt && b.isInt {
			return a.i64 == b.i64
		}
		if a.isUint && b.isUint {
			return a.u64 == b.u64
		}
		return false
	}
	return a.ssaVal != nil && a.ssaVal == b.ssaVal
}

func (a atomicSyncVal) isZeroInt() bool {
	return a.isConst && ((a.isInt && a.i64 == 0) || (a.isUint && a.u64 == 0))
}

func (a atomicSyncVal) isOneInt() bool {
	return a.isConst && ((a.isInt && a.i64 == 1) || (a.isUint && a.u64 == 1))
}

func (a atomicSyncVal) eqInt64(n int64) bool {
	if !a.isConst {
		return false
	}
	if a.isInt {
		return a.i64 == n
	}
	if a.isUint && n >= 0 {
		return a.u64 == uint64(n)
	}
	return false
}

func cellWrittenByClosure(cell *ssa.Alloc) bool {
	if cell.Referrers() == nil {
		return false
	}
	for _, r := range *cell.Referrers() {
		mc, ok := r.(*ssa.MakeClosure)
		if !ok {
			continue
		}
		cf, ok := mc.Fn.(*ssa.Function)
		if !ok {
			return true
		}
		for j, b := range mc.Bindings {
			if b == cell && j < len(cf.FreeVars) && freeVarWritten(cf.FreeVars[j]) {
				return true
			}
		}
	}
	return false
}

func isStoreIntoLocalAtomicCell(st *state, f *ssa.Function, mc *ssa.MakeClosure, ins ssa.Instruction) bool {
	ci, ok := ins.(ssa.CallInstruction)
	if !ok {
		return false
	}
	cc := ci.Common()
	op, _ := st.atomicCallOp(f, cc)
	if op != atomicOpWrite || len(cc.Args) == 0 {
		return false
	}
	fv, ok := cc.Args[0].(*ssa.FreeVar)
	if !ok {
		return false
	}
	idx := slices.Index(f.FreeVars, fv)
	if idx < 0 || idx >= len(mc.Bindings) {
		return false
	}
	alloc, ok := mc.Bindings[idx].(*ssa.Alloc)
	if !ok || !st.isPureAtomicLocal(alloc) || alloc.Referrers() == nil {
		return false
	}
	// Ensure no other closure captures alloc, so the stored pointer cannot reach another goroutine.
	for _, r := range *alloc.Referrers() {
		if otherMC, ok := r.(*ssa.MakeClosure); ok && otherMC != mc {
			return false
		}
	}
	return true
}

func isNonNilPointer(v ssa.Value) bool {
	for v != nil {
		switch x := v.(type) {
		case *ssa.Alloc, *ssa.Global, *ssa.FieldAddr, *ssa.IndexAddr:
			return true
		case *ssa.Convert:
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		default:
			return false
		}
	}
	return false
}

func extractAtomicSyncVal(v ssa.Value, fn *ssa.Function, mc *ssa.MakeClosure) (atomicSyncVal, bool) {
	// Resolve closure FreeVars back to their parent binding (and single-stored local cells).
	for {
		switch x := v.(type) {
		case *ssa.FreeVar:
			if mc == nil {
				return atomicSyncVal{}, false
			}
			idx := slices.Index(fn.FreeVars, x)
			if idx < 0 || idx >= len(mc.Bindings) {
				return atomicSyncVal{}, false
			}
			v = mc.Bindings[idx]
			mc = nil
			continue
		case *ssa.UnOp:
			if x.Op == token.MUL {
				if fv, ok := x.X.(*ssa.FreeVar); ok && mc != nil {
					idx := slices.Index(fn.FreeVars, fv)
					if idx >= 0 && idx < len(mc.Bindings) {
						if cell, ok := mc.Bindings[idx].(*ssa.Alloc); ok {
							if u := usesOfCell(cell); !u.open && len(u.stores) == 1 && !cellWrittenByClosure(cell) {
								v = u.stores[0].Val
								mc = nil
								continue
							}
						}
					}
				}
				if cell, ok := x.X.(*ssa.Alloc); ok {
					if u := usesOfCell(cell); !u.open && len(u.stores) == 1 && !cellWrittenByClosure(cell) {
						v = u.stores[0].Val
						continue
					}
				}
				if sv := uncapturedSingleStore(x); sv != nil {
					v = sv
					continue
				}
			}
		}
		break
	}
	if c, ok := v.(*ssa.Const); ok {
		if c.IsNil() {
			return atomicSyncVal{isConst: true, isNil: true}, true
		}
		if c.Value == nil {
			return atomicSyncVal{}, false
		}
		b, ok := c.Type().Underlying().(*types.Basic)
		if !ok {
			return atomicSyncVal{}, false
		}
		switch b.Kind() {
		case types.Int, types.Int8, types.Int16, types.Int32, types.Int64:
			return atomicSyncVal{isConst: true, isInt: true, i64: c.Int64()}, true
		case types.Uint, types.Uint8, types.Uint16, types.Uint32, types.Uint64, types.Uintptr:
			return atomicSyncVal{isConst: true, isUint: true, u64: c.Uint64()}, true
		}
		return atomicSyncVal{}, false
	}
	if isNonNilPointer(v) {
		return atomicSyncVal{ssaVal: v}, true
	}
	return atomicSyncVal{}, false
}

func atomicZeroVal(alloc *ssa.Alloc) (atomicSyncVal, bool) {
	p, ok := alloc.Type().Underlying().(*types.Pointer)
	if !ok {
		return atomicSyncVal{}, false
	}
	b, ok := p.Elem().Underlying().(*types.Basic)
	if !ok {
		return atomicSyncVal{}, false
	}
	switch b.Kind() {
	case types.Int32, types.Int64:
		return atomicSyncVal{isConst: true, isInt: true, i64: 0}, true
	case types.Uint32, types.Uint64, types.Uintptr:
		return atomicSyncVal{isConst: true, isUint: true, u64: 0}, true
	case types.UnsafePointer:
		return atomicSyncVal{isConst: true, isNil: true}, true
	}
	return atomicSyncVal{}, false
}

// atomicInitVal returns the known constant initial value of a pure-atomic local cell alloc.
func atomicInitVal(alloc *ssa.Alloc) (atomicSyncVal, bool) {
	refs := alloc.Referrers()
	if refs == nil {
		return atomicSyncVal{}, false
	}
	var initStore *ssa.Store
	for _, r := range *refs {
		if st, ok := r.(*ssa.Store); ok {
			if st.Addr != alloc || sharedBefore(alloc, st) || initStore != nil {
				return atomicSyncVal{}, false
			}
			initStore = st
		}
	}
	if initStore == nil {
		return atomicZeroVal(alloc)
	}
	v, ok := extractAtomicSyncVal(initStore.Val, alloc.Parent(), nil)
	if !ok || !v.isConst {
		return atomicSyncVal{}, false
	}
	return v, true
}

func atomicFuncKind(fn *ssa.Function) string {
	if fn == nil {
		return ""
	}
	obj, ok := fn.Object().(*types.Func)
	if !ok {
		return ""
	}
	obj = obj.Origin()
	if obj.Pkg() == nil || obj.Pkg().Path() != atomicPkg || obj.Signature().Recv() != nil {
		return ""
	}
	name := obj.Name()
	switch {
	case strings.HasPrefix(name, "Store"):
		return "Store"
	case strings.HasPrefix(name, "Add"):
		return "Add"
	case strings.HasPrefix(name, "CompareAndSwap"):
		return "CompareAndSwap"
	case strings.HasPrefix(name, "Load"):
		return "Load"
	default:
		return name
	}
}

// walkAtomic models a pure-atomic local cell initialized to a known constant as a single-goroutine
// release-acquire spin-wait join object.
func (so *syncObj) walkAtomic(parent *ssa.Function, alloc *ssa.Alloc) bool {
	initVal, ok := atomicInitVal(alloc)
	if !ok {
		return false
	}
	refs := alloc.Referrers()
	if refs == nil {
		return false
	}

	var relVal atomicSyncVal
	hasRelVal := false
	var parentLoads []*ssa.Call
	var parentCAS []*ssa.Call

	for _, r := range *refs {
		switch r := r.(type) {
		case *ssa.DebugRef, *ssa.Store, *ssa.UnOp:
		case *ssa.MakeClosure:
			cf, ok := r.Fn.(*ssa.Function)
			if !ok {
				return false
			}
			so.closures[cf] = r
			for j, b := range r.Bindings {
				if b != alloc {
					continue
				}
				fv := cf.FreeVars[j]
				if fv.Referrers() == nil {
					continue
				}
				for _, fr := range *fv.Referrers() {
					ci, ok := fr.(ssa.CallInstruction)
					if !ok {
						if _, isDbg := fr.(*ssa.DebugRef); isDbg {
							continue
						}
						return false
					}
					cc := ci.Common()
					kind := atomicFuncKind(cc.StaticCallee())
					switch kind {
					case "Load":
						// Read-only in worker.
					case "Store":
						if len(cc.Args) < 2 {
							return false
						}
						v, ok := extractAtomicSyncVal(cc.Args[1], cf, r)
						if !ok || v.equal(initVal) {
							return false
						}
						if !v.isConst && !initVal.isNil {
							return false
						}
						if hasRelVal {
							return false
						}
						relVal, hasRelVal = v, true
						so.releases[cf] = append(so.releases[cf], fr)
					case "Add":
						if len(cc.Args) < 2 {
							return false
						}
						delta, ok := extractAtomicSyncVal(cc.Args[1], cf, r)
						if !ok || !delta.isConst || delta.isZeroInt() {
							return false
						}
						var v atomicSyncVal
						switch {
						case initVal.isInt && delta.isInt:
							v = atomicSyncVal{isConst: true, isInt: true, i64: initVal.i64 + delta.i64}
						case initVal.isUint && delta.isUint:
							v = atomicSyncVal{isConst: true, isUint: true, u64: initVal.u64 + delta.u64}
						default:
							return false
						}
						if v.equal(initVal) || hasRelVal {
							return false
						}
						relVal, hasRelVal = v, true
						so.releases[cf] = append(so.releases[cf], fr)
					case "CompareAndSwap":
						if len(cc.Args) < 3 {
							return false
						}
						v, ok := extractAtomicSyncVal(cc.Args[2], cf, r)
						if !ok || v.equal(initVal) {
							return false
						}
						if !v.isConst && !initVal.isNil {
							return false
						}
						if hasRelVal {
							return false
						}
						relVal, hasRelVal = v, true
						so.releases[cf] = append(so.releases[cf], fr)
					default:
						return false
					}
				}
			}
		case *ssa.Call:
			kind := atomicFuncKind(r.Common().StaticCallee())
			switch kind {
			case "Load":
				parentLoads = append(parentLoads, r)
			case "CompareAndSwap":
				parentCAS = append(parentCAS, r)
			default:
				// Any other atomic write in parent could spoof the worker's release.
				return false
			}
		case *ssa.Defer:
			if atomicFuncKind(r.Common().StaticCallee()) != "Load" {
				return false
			}
		default:
			return false
		}
	}

	if !hasRelVal || len(so.releases) != 1 {
		return false
	}
	for _, rels := range so.releases {
		if len(rels) != 1 || ssautil.ReachableAfter(rels[0])(rels[0]) {
			return false
		}
	}

	// Verify no parent CAS can write relVal, and collect CAS spin-exit edges (old == relVal).
	for _, casCall := range parentCAS {
		cc := casCall.Common()
		if len(cc.Args) < 3 {
			return false
		}
		newVal, okNew := extractAtomicSyncVal(cc.Args[2], parent, nil)
		if !okNew || newVal.equal(relVal) {
			return false
		}
		oldVal, okOld := extractAtomicSyncVal(cc.Args[1], parent, nil)
		if !okOld || !oldVal.equal(relVal) {
			continue
		}
		for _, r := range *casCall.Referrers() {
			for _, iff := range boolCondIfs(casCall, r) {
				_, neg := unwrapBoolCond(iff.Cond)
				trueIdx := 0
				if neg {
					trueIdx = 1
				}
				if len(iff.Block().Succs) == 2 {
					so.atomicAcquireEdges = append(so.atomicAcquireEdges, cfgEdge{
						from: iff.Block(),
						to:   iff.Block().Succs[trueIdx],
					})
				}
			}
		}
	}

	// Collect Load spin-exit edges (Load(&s) == relVal).
	for _, loadCall := range parentLoads {
		for _, r := range *loadCall.Referrers() {
			cmp, ok := r.(*ssa.BinOp)
			if !ok || (cmp.Op != token.NEQ && cmp.Op != token.EQL) {
				continue
			}
			other := cmp.Y
			if cmp.Y == loadCall {
				other = cmp.X
			}
			otherVal, ok := extractAtomicSyncVal(other, parent, nil)
			if !ok || !otherVal.equal(relVal) {
				continue
			}
			for _, cr := range *cmp.Referrers() {
				for _, iff := range boolCondIfs(cmp, cr) {
					_, neg := unwrapBoolCond(iff.Cond)
					eqIdx := 0
					if cmp.Op == token.NEQ {
						eqIdx = 1
					}
					if neg {
						eqIdx = 1 - eqIdx
					}
					if len(iff.Block().Succs) == 2 {
						so.atomicAcquireEdges = append(so.atomicAcquireEdges, cfgEdge{
							from: iff.Block(),
							to:   iff.Block().Succs[eqIdx],
						})
						if !relVal.isConst && relVal.ssaVal != nil {
							so.atomicSkipInstrs = append(so.atomicSkipInstrs, cmp)
							if u, ok := other.(*ssa.UnOp); ok && u.Op == token.MUL && u.Referrers() != nil && len(*u.Referrers()) == 1 {
								so.atomicSkipInstrs = append(so.atomicSkipInstrs, u)
							}
						}
					}
				}
			}
		}
	}

	return len(so.atomicAcquireEdges) > 0
}

// boolCondIfs returns any *ssa.If instructions whose condition (directly or via unary NOT) uses v,
// starting from referrer r of v.
func boolCondIfs(v ssa.Value, r ssa.Instruction) []*ssa.If {
	switch x := r.(type) {
	case *ssa.If:
		if cond, _ := unwrapBoolCond(x.Cond); cond == v {
			return []*ssa.If{x}
		}
	case *ssa.UnOp:
		if x.Op == token.NOT && x.X == v && x.Referrers() != nil {
			var out []*ssa.If
			for _, rr := range *x.Referrers() {
				if iff, ok := rr.(*ssa.If); ok && iff.Cond == x {
					out = append(out, iff)
				}
			}
			return out
		}
	}
	return nil
}

// atomicBarrierSiblingSkips checks whether alloc is a zero-initialized pure-atomic local cell
// shared by N >= 2 single-shot sibling closures forming an exact-count last-arriver barrier
// (Add(&s, 1) == N, or for N == 2 !CompareAndSwap(&s, 0, 1)) with no parent writes. When every
// non-shareable variable shared between curMC and its siblings is strictly protected by the
// barrier, it returns the other sibling *ssa.MakeClosure instructions to skip from SAFE003.
func (st *state) atomicBarrierSiblingSkips(g *graph, parent *ssa.Function, alloc *ssa.Alloc, curMC *ssa.MakeClosure) []*ssa.MakeClosure {
	initVal, ok := atomicInitVal(alloc)
	if !ok || !initVal.isZeroInt() {
		return nil
	}
	refs := alloc.Referrers()
	if refs == nil {
		return nil
	}

	var siblings []*ssa.MakeClosure
	for _, r := range *refs {
		switch r := r.(type) {
		case *ssa.DebugRef, *ssa.Store, *ssa.UnOp:
		case *ssa.MakeClosure:
			if !slices.Contains(siblings, r) {
				siblings = append(siblings, r)
			}
		case ssa.CallInstruction:
			// No parent atomic writes allowed for sibling barriers.
			if atomicFuncKind(r.Common().StaticCallee()) != "Load" {
				return nil
			}
		default:
			return nil
		}
	}

	nSiblings := len(siblings)
	if nSiblings < 2 || !slices.Contains(siblings, curMC) {
		return nil
	}

	type barrierSib struct {
		mc          *ssa.MakeClosure
		fn          *ssa.Function
		barrierCall *ssa.Call
		lastBlock   *ssa.BasicBlock
		mode        string // "Add" or "CAS"
	}
	parsed := make([]barrierSib, 0, nSiblings)
	var commonMode string

	for _, sibMC := range siblings {
		sp := soleSpawnWithState(st, sibMC, false)
		if sp == nil || ssautil.ReachableAfter(sp)(sp) {
			return nil
		}
		cf, ok := sibMC.Fn.(*ssa.Function)
		if !ok {
			return nil
		}
		var barrierCall *ssa.Call
		for j, b := range sibMC.Bindings {
			if b != alloc {
				continue
			}
			fv := cf.FreeVars[j]
			if fv.Referrers() == nil {
				return nil
			}
			for _, fr := range *fv.Referrers() {
				if _, isDbg := fr.(*ssa.DebugRef); isDbg {
					continue
				}
				c, ok := fr.(*ssa.Call)
				if !ok || barrierCall != nil {
					return nil
				}
				barrierCall = c
			}
		}
		if barrierCall == nil || ssautil.ReachableAfter(barrierCall)(barrierCall) {
			return nil
		}
		cc := barrierCall.Common()
		kind := atomicFuncKind(cc.StaticCallee())
		var mode string
		var lastBlock *ssa.BasicBlock

		switch kind {
		case "Add":
			if len(cc.Args) < 2 {
				return nil
			}
			delta, ok := extractAtomicSyncVal(cc.Args[1], cf, sibMC)
			if !ok || !delta.isOneInt() {
				return nil
			}
			mode = "Add"
			lastBlock = barrierAddLastBlock(barrierCall, cf, sibMC, int64(nSiblings))
		case "CompareAndSwap":
			if nSiblings != 2 || len(cc.Args) < 3 {
				return nil
			}
			oldV, okOld := extractAtomicSyncVal(cc.Args[1], cf, sibMC)
			newV, okNew := extractAtomicSyncVal(cc.Args[2], cf, sibMC)
			if !okOld || !okNew || !oldV.isZeroInt() || !newV.isOneInt() {
				return nil
			}
			mode = "CAS"
			lastBlock = barrierCASLastBlock(barrierCall)
		default:
			return nil
		}
		if lastBlock == nil {
			return nil
		}
		if commonMode == "" {
			commonMode = mode
		} else if commonMode != mode {
			return nil
		}
		parsed = append(parsed, barrierSib{
			mc:          sibMC,
			fn:          cf,
			barrierCall: barrierCall,
			lastBlock:   lastBlock,
			mode:        mode,
		})
	}

	// Verify every non-skipped variable captured by curMC and at least one other sibling.
	for j, b := range curMC.Bindings {
		if g.val(b) == nil || g.closureBindingSkipped(curMC, j) {
			continue
		}
		sharedWithOther := false
		for _, sib := range parsed {
			if sib.mc != curMC && slices.Contains(sib.mc.Bindings, b) {
				sharedWithOther = true
				break
			}
		}
		if !sharedWithOther {
			continue
		}

		preBarrierOwners := 0
		for _, sib := range parsed {
			bj := slices.Index(sib.mc.Bindings, b)
			if bj < 0 || bj >= len(sib.fn.FreeVars) {
				continue
			}
			fg := st.graphOf(sib.fn)
			fvNode := fg.val(sib.fn.FreeVars[bj])
			if fvNode == nil {
				continue
			}
			reg := fg.region(fvNode)
			for c := range reg {
				for _, e := range c.Data {
					if e.kind == evEscape || e.kind == evTransfer {
						return nil
					}
				}
			}
			accs, defers, ok := fg.accessesTo(reg)
			if !ok || len(defers) > 0 {
				return nil
			}
			afterBarrier := ssautil.ReachableAfter(sib.barrierCall)
			hasPre := false
			for _, acc := range accs {
				if !afterBarrier(acc) {
					hasPre = true
					continue
				}
				if acc.Block() == nil || !sib.lastBlock.Dominates(acc.Block()) {
					return nil
				}
			}
			if hasPre {
				preBarrierOwners++
				if preBarrierOwners > 1 {
					return nil
				}
			}
		}
	}

	out := make([]*ssa.MakeClosure, 0, len(siblings)-1)
	for _, sibMC := range siblings {
		if sibMC != curMC {
			out = append(out, sibMC)
		}
	}
	return out
}

// barrierAddLastBlock returns the unique entry block of the `Add(&s, 1) == n` branch when it has
// the barrier's *ssa.If block as its sole predecessor (so the non-last branch cannot reach it).
func barrierAddLastBlock(addCall *ssa.Call, fn *ssa.Function, mc *ssa.MakeClosure, n int64) *ssa.BasicBlock {
	if addCall.Referrers() == nil {
		return nil
	}
	var lastBlock *ssa.BasicBlock
	for _, r := range *addCall.Referrers() {
		cmp, ok := r.(*ssa.BinOp)
		if !ok || (cmp.Op != token.EQL && cmp.Op != token.NEQ) {
			return nil
		}
		other := cmp.Y
		if cmp.Y == addCall {
			other = cmp.X
		}
		otherVal, ok := extractAtomicSyncVal(other, fn, mc)
		if !ok || !otherVal.eqInt64(n) {
			return nil
		}
		if cmp.Referrers() == nil {
			return nil
		}
		for _, cr := range *cmp.Referrers() {
			for _, iff := range boolCondIfs(cmp, cr) {
				if len(iff.Block().Succs) != 2 {
					return nil
				}
				_, neg := unwrapBoolCond(iff.Cond)
				eqIdx := 0
				if cmp.Op == token.NEQ {
					eqIdx = 1
				}
				if neg {
					eqIdx = 1 - eqIdx
				}
				lb := iff.Block().Succs[eqIdx]
				ob := iff.Block().Succs[1-eqIdx]
				if lb == ob || len(lb.Preds) != 1 || lb.Preds[0] != iff.Block() {
					return nil
				}
				if lastBlock != nil && lastBlock != lb {
					return nil
				}
				lastBlock = lb
			}
		}
	}
	return lastBlock
}

// barrierCASLastBlock returns the unique entry block of the `!CompareAndSwap(&s, 0, 1)` failure
// branch when it has the barrier's *ssa.If block as its sole predecessor.
func barrierCASLastBlock(casCall *ssa.Call) *ssa.BasicBlock {
	if casCall.Referrers() == nil {
		return nil
	}
	var lastBlock *ssa.BasicBlock
	for _, r := range *casCall.Referrers() {
		for _, iff := range boolCondIfs(casCall, r) {
			if len(iff.Block().Succs) != 2 {
				return nil
			}
			_, neg := unwrapBoolCond(iff.Cond)
			failIdx := 1
			if neg {
				failIdx = 0
			}
			lb := iff.Block().Succs[failIdx]
			ob := iff.Block().Succs[1-failIdx]
			if lb == ob || len(lb.Preds) != 1 || lb.Preds[0] != iff.Block() {
				return nil
			}
			if lastBlock != nil && lastBlock != lb {
				return nil
			}
			lastBlock = lb
		}
	}
	return lastBlock
}
