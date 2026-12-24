package ownership

import (
	"go/token"
	"go/types"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// Tier 2: Flow-sensitive Polonius origin-subset checking with Oxide place projections.
//
// Tier 2 is strictly gated: it never runs on functions with zero Tier 1 flags. When Tier 1 flags a
// transfer (SAFE002/SAFE003/SAFE004) or handler write (SAFE008), Tier 2 runs a bounded worklist
// fixpoint over the function's SSA CFG (capped by tier2WorklistBudget) to:
//   1. Track flow-sensitive origin subsets so dead pre-transfer borrows or overwritten local cells
//      do not taint a transferred place (Requirement 4).
//   2. Refine struct-field and constant-index projections while conservatively collapsing dynamic
//      slice/array indices to s[*] (Requirement 3).
//   3. Enforce selfConcurrent=true on any goroutine spawned in a loop or reachable along a
//      back-edge, preventing C1 regressions (Requirement 5).
//   4. Reject scoped read-only or fork-join clearance whenever any origin in the refined place set
//      carries evTransfer or evEscape, preventing C2 regressions (Requirement 6).
//   5. Fall back safely to the conservative Tier 1 result whenever the worklist budget overflows
//      (Requirement 7).

// tier2WorklistBudget bounds the number of worklist steps Tier 2 may perform per function.
// Exposed as a package variable so unit tests can lower it to verify conservative Tier 1 fallback.
var tier2WorklistBudget = 8192

// tier2MaxAccessDepth bounds intra-package callee recursion when collecting place footprints.
const tier2MaxAccessDepth = 6

type placeAccessKind uint8

const (
	placeAccessRead placeAccessKind = iota
	placeAccessWrite
	placeAccessAtomic
)

type heldLock struct {
	root      ssa.Value
	exclusive bool
}

type oxideAccess struct {
	place place
	kind  placeAccessKind
	instr ssa.Instruction
	fn    *ssa.Function
	// locks are the local mutex Alloc/FreeVar roots held at instr.
	locks []heldLock
}

// originFact records the provenance of a value flowing into a cell or SSA value in Tier 2.
type originFact struct {
	root    ssa.Value
	foreign bool
	escape  bool
}

// cellKey identifies a local storage location (an Alloc, or a specific struct field of an Alloc)
// tracked flow-sensitively by the Polonius origin-subset worklist.
type cellKey struct {
	alloc *ssa.Alloc
	field int // -1 for the whole cell, >= 0 for struct field index
}

type blockOrigins map[cellKey]map[originFact]bool

type poloniusResult struct {
	fn         *ssa.Function
	g          *graph
	overflowed bool
	steps      int
	// strongCells are local Allocs whose address never escapes to unknown pointers or closures,
	// making strong updates on overwrite sound.
	strongCells map[*ssa.Alloc]bool
	// entry[b.Index] holds the flow-sensitive origin facts at entry to basic block b.
	entry []blockOrigins
}

// poloniusFor returns the cached Tier 2 Polonius analysis for g.fn, running it on demand.
func (st *state) poloniusFor(g *graph) *poloniusResult {
	if st.polonius == nil {
		st.polonius = map[*ssa.Function]*poloniusResult{}
	}
	if res, ok := st.polonius[g.fn]; ok {
		return res
	}
	res := st.solvePolonius(g)
	st.polonius[g.fn] = res
	return res
}

// solvePolonius runs the bounded flow-sensitive Polonius origin-subset fixpoint over g.fn's CFG.
func (st *state) solvePolonius(g *graph) *poloniusResult {
	fn := g.fn
	res := &poloniusResult{
		fn:          fn,
		g:           g,
		strongCells: findStrongUpdateCells(fn),
		entry:       make([]blockOrigins, len(fn.Blocks)),
	}
	if len(fn.Blocks) == 0 {
		return res
	}
	if tier2WorklistBudget <= 0 {
		res.overflowed = true
		return res
	}

	visited := make([]bool, len(fn.Blocks))
	inQueue := make([]bool, len(fn.Blocks))
	queue := []*ssa.BasicBlock{fn.Blocks[0]}
	inQueue[0] = true
	res.entry[0] = blockOrigins{}

	for len(queue) > 0 {
		b := queue[0]
		queue = queue[1:]
		inQueue[b.Index] = false

		res.steps++
		if res.steps > tier2WorklistBudget {
			res.overflowed = true
			return res
		}

		cur := cloneBlockOrigins(res.entry[b.Index])
		for _, ins := range b.Instrs {
			res.steps++
			if res.steps > tier2WorklistBudget {
				res.overflowed = true
				return res
			}
			res.stepInstr(cur, ins)
		}

		for _, succ := range b.Succs {
			if succ.Index < 0 || succ.Index >= len(fn.Blocks) {
				continue
			}
			changed := false
			if !visited[succ.Index] {
				visited[succ.Index] = true
				res.entry[succ.Index] = cloneBlockOrigins(cur)
				changed = true
			} else {
				changed = mergeBlockOrigins(res.entry[succ.Index], cur)
			}
			if changed && !inQueue[succ.Index] {
				inQueue[succ.Index] = true
				queue = append(queue, succ)
			}
		}
	}
	return res
}

// findStrongUpdateCells identifies local *ssa.Alloc cells whose address is only used by direct
// loads, direct stores, or direct field loads/stores (never passed to a call, captured by a
// closure, stored into another cell, or converted), so overwriting them kills prior origins.
func findStrongUpdateCells(fn *ssa.Function) map[*ssa.Alloc]bool {
	out := map[*ssa.Alloc]bool{}
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			a, ok := ins.(*ssa.Alloc)
			if !ok || a.Referrers() == nil {
				continue
			}
			strong := true
			for _, ref := range *a.Referrers() {
				switch r := ref.(type) {
				case *ssa.DebugRef:
				case *ssa.UnOp:
					if r.Op != token.MUL {
						strong = false
					}
				case *ssa.Store:
					if r.Addr != a {
						strong = false
					}
				case *ssa.FieldAddr:
					if r.X != a || r.Referrers() == nil {
						strong = false
						break
					}
					for _, fref := range *r.Referrers() {
						switch fr := fref.(type) {
						case *ssa.DebugRef:
						case *ssa.UnOp:
							if fr.Op != token.MUL {
								strong = false
							}
						case *ssa.Store:
							if fr.Addr != r {
								strong = false
							}
						default:
							strong = false
						}
						if !strong {
							break
						}
					}
				default:
					strong = false
				}
				if !strong {
					break
				}
			}
			if strong {
				out[a] = true
			}
		}
	}
	return out
}

func cloneBlockOrigins(src blockOrigins) blockOrigins {
	dst := make(blockOrigins, len(src))
	for k, set := range src {
		cp := make(map[originFact]bool, len(set))
		for f := range set {
			cp[f] = true
		}
		dst[k] = cp
	}
	return dst
}

func mergeBlockOrigins(dst, src blockOrigins) bool {
	changed := false
	for k, set := range src {
		dset := dst[k]
		if dset == nil {
			dset = make(map[originFact]bool, len(set))
			dst[k] = dset
			changed = true
		}
		for f := range set {
			if !dset[f] {
				dset[f] = true
				changed = true
			}
		}
	}
	return changed
}

func (res *poloniusResult) stepInstr(cur blockOrigins, ins ssa.Instruction) {
	st, ok := ins.(*ssa.Store)
	if !ok {
		return
	}
	key, isLocal := cellKeyOf(st.Addr)
	if !isLocal {
		return
	}
	facts := res.evalOrigins(cur, st.Val, 0)
	if res.strongCells[key.alloc] {
		// Strong update: overwriting this local cell/field kills prior dead origins.
		if key.field == -1 {
			// Whole-cell store clears any per-field origins too.
			for k := range cur {
				if k.alloc == key.alloc {
					delete(cur, k)
				}
			}
		}
		cur[key] = facts
	} else {
		// Weak update for address-taken cells.
		if cur[key] == nil {
			cur[key] = map[originFact]bool{}
		}
		for f := range facts {
			cur[key][f] = true
		}
	}
}

func cellKeyOf(addr ssa.Value) (cellKey, bool) {
	switch x := addr.(type) {
	case *ssa.Alloc:
		return cellKey{alloc: x, field: -1}, true
	case *ssa.FieldAddr:
		if a, ok := x.X.(*ssa.Alloc); ok {
			return cellKey{alloc: a, field: x.Field}, true
		}
	}
	return cellKey{}, false
}

func (res *poloniusResult) evalOrigins(cur blockOrigins, v ssa.Value, depth int) map[originFact]bool {
	out := map[originFact]bool{}
	if v == nil {
		return out
	}
	if depth > 16 {
		// Fail closed: mark as both foreign and escaped so Tier 2 never clears Tier 1 diagnostics.
		out[originFact{root: v, foreign: true, escape: true}] = true
		return out
	}
	switch x := v.(type) {
	case *ssa.Const, *ssa.Function, *ssa.Builtin:
		return out
	case *ssa.Alloc, *ssa.MakeSlice, *ssa.MakeMap, *ssa.MakeChan:
		out[originFact{root: x}] = true
		return out
	case *ssa.Parameter:
		foreign := !res.g.st.isIsoParam(x)
		out[originFact{root: x, foreign: foreign}] = true
		return out
	case *ssa.FreeVar:
		foreign := !res.g.ownedFree
		out[originFact{root: x, foreign: foreign}] = true
		return out
	case *ssa.Global:
		out[originFact{root: x, foreign: true, escape: true}] = true
		return out
	case *ssa.UnOp:
		if x.Op == token.ARROW {
			out[originFact{root: x}] = true
			return out
		}
		if x.Op == token.MUL {
			if key, ok := cellKeyOf(x.X); ok {
				if set, has := cur[key]; has {
					for f := range set {
						out[f] = true
					}
					return out
				}
				if key.field >= 0 {
					if whole, has := cur[cellKey{alloc: key.alloc, field: -1}]; has {
						for f := range whole {
							out[f] = true
						}
						return out
					}
				}
				// Uninitialized local cell is fresh (zero value).
				if res.strongCells[key.alloc] {
					out[originFact{root: key.alloc}] = true
					return out
				}
			}
			return res.evalOrigins(cur, x.X, depth+1)
		}
		out[originFact{root: x}] = true
		return out
	case *ssa.Phi:
		for _, e := range x.Edges {
			for f := range res.evalOrigins(cur, e, depth+1) {
				out[f] = true
			}
		}
		return out
	case *ssa.ChangeType:
		return res.evalOrigins(cur, x.X, depth+1)
	case *ssa.MakeInterface:
		return res.evalOrigins(cur, x.X, depth+1)
	case *ssa.ChangeInterface:
		return res.evalOrigins(cur, x.X, depth+1)
	case *ssa.TypeAssert:
		return res.evalOrigins(cur, x.X, depth+1)
	case *ssa.SliceToArrayPointer:
		return res.evalOrigins(cur, x.X, depth+1)
	case *ssa.Convert:
		if _, isPtr := x.Type().Underlying().(*types.Pointer); isPtr {
			return res.evalOrigins(cur, x.X, depth+1)
		}
		out[originFact{root: x}] = true
		return out
	case *ssa.FieldAddr:
		return res.evalOrigins(cur, x.X, depth+1)
	case *ssa.Field:
		return res.evalOrigins(cur, x.X, depth+1)
	case *ssa.IndexAddr:
		return res.evalOrigins(cur, x.X, depth+1)
	case *ssa.Index:
		return res.evalOrigins(cur, x.X, depth+1)
	case *ssa.Slice:
		return res.evalOrigins(cur, x.X, depth+1)
	case *ssa.Call:
		if callee := x.Call.StaticCallee(); callee != nil {
			sum := res.g.st.summary(callee)
			if sum.isFreshResult(0) {
				out[originFact{root: x}] = true
				return out
			}
		}
		out[originFact{root: x, foreign: true}] = true
		return out
	case *ssa.Extract:
		if call, ok := x.Tuple.(*ssa.Call); ok {
			if callee := call.Call.StaticCallee(); callee != nil {
				sum := res.g.st.summary(callee)
				if sum.isFreshResult(x.Index) {
					out[originFact{root: x}] = true
					return out
				}
			}
		}
		out[originFact{root: x, foreign: true}] = true
		return out
	default:
		out[originFact{root: v, foreign: true}] = true
		return out
	}
}

// originsBefore replays instructions in target.Block() up to target and returns the flow-sensitive
// origin facts for v immediately before target executes.
func (res *poloniusResult) originsBefore(target ssa.Instruction, v ssa.Value) (map[originFact]bool, bool) {
	if res == nil || res.overflowed || target == nil || target.Block() == nil {
		return nil, false
	}
	b := target.Block()
	if b.Index < 0 || b.Index >= len(res.entry) || res.entry[b.Index] == nil {
		return nil, false
	}
	cur := cloneBlockOrigins(res.entry[b.Index])
	for _, ins := range b.Instrs {
		if ins == target {
			break
		}
		res.stepInstr(cur, ins)
	}
	return res.evalOrigins(cur, v, 0), true
}

// refineForeignAndEscape uses flow-sensitive Tier 2 origins to filter out false-positive evForeign
// and evEscape events caused by overwritten local cells or dead pre-transfer borrows (Requirement 4).
func (st *state) refineForeignAndEscape(g *graph, t transfer, foreign, escape []event) ([]event, []event) {
	if len(foreign) == 0 && len(escape) == 0 {
		return foreign, escape
	}
	res := st.poloniusFor(g)
	if res.overflowed {
		return foreign, escape
	}
	origins, ok := res.originsBefore(t.instr, t.v)
	if !ok || len(origins) == 0 {
		return foreign, escape
	}
	// Check whether every live origin reaching t.v at t.instr is a fresh, non-foreign, non-escaped
	// root whose own Tier 1 region has no foreign/escape events.
	allFreshNonForeign := true
	allNonEscaped := true
	for f := range origins {
		if f.foreign {
			allFreshNonForeign = false
		}
		if f.escape {
			allNonEscaped = false
		}
		if f.root == nil {
			allFreshNonForeign = false
			allNonEscaped = false
			continue
		}
		// Verify the root itself was not tainted by foreign/escape in the graph.
		rn := g.val(f.root)
		if rn == nil {
			continue
		}
		// Only clear if the value was loaded from a strong-update local cell that was overwritten
		// with a fresh root (so the Tier 1 graph merged the old foreign/escaped value with the new
		// fresh root through the cell).
		if _, isAlloc := f.root.(*ssa.Alloc); isAlloc && res.strongCells[f.root.(*ssa.Alloc)] {
			// A strong local cell itself is fresh if all its stored origins are fresh.
			continue
		}
		for _, e := range rn.events {
			if e.kind == evForeign {
				allFreshNonForeign = false
			}
			if e.kind == evEscape {
				allNonEscaped = false
			}
		}
	}
	// Only refine when t.v actually reads from a strong-update local cell whose earlier value died
	// before t.instr; otherwise Tier 1 field-sensitive graph already has the exact provenance.
	if readsStrongCell(t.v, res.strongCells) {
		if allFreshNonForeign {
			foreign = nil
		}
		if allNonEscaped {
			escape = nil
		}
	}
	return foreign, escape
}

func readsStrongCell(v ssa.Value, strong map[*ssa.Alloc]bool) bool {
	for depth := 0; v != nil && depth < 12; depth++ {
		switch x := v.(type) {
		case *ssa.UnOp:
			if x.Op == token.MUL {
				if key, ok := cellKeyOf(x.X); ok && strong[key.alloc] {
					// Whole-struct loads (key.field < 0) read all struct fields, whose foreign/escape
					// provenance may live in per-field cells cellKey{alloc, f}; keep Tier 1.
					if key.field < 0 {
						if _, isStruct := x.Type().Underlying().(*types.Struct); isStruct {
							return false
						}
					}
					return true
				}
			}
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		case *ssa.MakeInterface:
			v = x.X
		case *ssa.ChangeInterface:
			v = x.X
		case *ssa.TypeAssert:
			v = x.X
		default:
			return false
		}
	}
	return false
}

// isLoopSpawn enforces Requirement 5: returns true for any goroutine spawned inside a loop or
// reachable along a CFG back-edge, or whose closure value is started more than once.
func isLoopSpawn(g *graph, ins ssa.Instruction, mc *ssa.MakeClosure) bool {
	if ins == nil || ins.Block() == nil {
		return true
	}
	// Check CFG self-reachability (loop / back-edge).
	if ssautil.ReachableAfter(ins)(ins) {
		return true
	}
	if mc != nil && soleSpawn(mc, true) == nil {
		return true
	}
	return false
}

type foundUse struct {
	w ssa.Value
	u use
}

// refineUseAfter invokes Tier 2 Polonius + Oxide place-projection refinement on uses flagged by
// Tier 1 in checkUseAfter. Returns a set of cleared indices into `uses` (and whether deferred uses
// are also clear). Always falls back conservatively to Tier 1 if the worklist budget overflows.
func (st *state) refineUseAfter(g *graph, t transfer, uses []foundUse, joins map[ssa.Instruction]bool, reach transferReach) (cleared map[int]bool, clearDefers bool) {
	if len(uses) == 0 && len(g.defers) == 0 {
		return nil, false
	}
	res := st.poloniusFor(g)
	if res.overflowed {
		return nil, false
	}

	cleared = map[int]bool{}

	// 1. Rendezvous struct channel send: sending a struct pointer over a channel and only reading a
	//    pre-initialized channel field (e.g., <-req.respCh) afterwards.
	if t.what == "sent on a channel" || t.what == "sent on a channel in select" {
		if st.isRendezvousChannelWait(g, t, uses) {
			for i := range uses {
				cleared[i] = true
			}
			return cleared, false
		}
	}

	// 2. Field-disjoint or constant-index-disjoint non-spawn transfers (e.g. ch <- s.a; use(s.b)).
	if tp, ok := placeOf(t.v); ok && len(tp.steps) > 0 {
		for i, fu := range uses {
			if st.useDisjointFromPlace(fu, tp) {
				cleared[i] = true
			}
		}
	}

	// 3. Spawned goroutine footprint refinement with Oxide place projections (Requirements 3, 5, 6).
	sp, isSpawn := spawnOf(t.instr)
	if !isSpawn || sp.Repeated {
		return cleared, false
	}
	f, mc := sp.closure()
	if f == nil {
		return cleared, false
	}

	// Requirement 5 (C1 guard): enforce selfConcurrent=true on any goroutine spawned inside a loop
	// or reachable along a back-edge. Never clear loop-spawned goroutine transfers.
	if isLoopSpawn(g, t.instr, mc) {
		return cleared, false
	}

	// Requirement 6 (C2 guard): reject scoped read-only or fork-join clearance whenever any origin
	// in the refined place set carries evTransfer or evEscape (in child or parent).
	if st.hasChildTransferOrEscape(g, sp, f, mc) {
		return cleared, false
	}
	// Check synchronous immediately-invoked closure joins (e.g., func() { defer ...; <-c }())
	// before hasParentNonSpawnTransferOrEscape, because the nested defer closure inside the
	// synchronous IIFE may record evEscape on mc2 even though it runs strictly after <-c.
	syncJoined := 0
	for i, fu := range uses {
		if !cleared[i] && st.syncClosureJoinsSpawn(g, t, fu.u.at) {
			cleared[i] = true
			syncJoined++
		}
	}
	if syncJoined == len(uses) && len(g.defers) == 0 {
		return cleared, false
	}

	if st.hasParentNonSpawnTransferOrEscape(g, t, joins) {
		return cleared, false
	}

	// Collect child goroutine's Oxide place access footprint mapped to parent places.
	childAccesses, childOK := st.collectSpawnFootprint(g, sp, f, mc)
	if !childOK {
		return cleared, false
	}

	// Check whether this spawn has a valid join (for scoped read-only clearance).
	hasJoin := len(joins) > 0

	// If an explicit goroutine argument is completely unused in the child body and unjoined,
	// keep Tier 1 SAFE003 rather than clearing the transfer on an empty footprint.
	if t.what == "passed to a goroutine" && !hasJoin {
		tn := g.val(t.v)
		touched := false
		if tn != nil {
			tReg := g.region(tn)
			for _, ca := range childAccesses {
				if cn := g.val(ca.place.root); cn != nil && tReg[cn] {
					touched = true
					break
				}
			}
		}
		if !touched {
			return cleared, false
		}
	}

	// Check each flagged parent use against childAccesses.
	for i, fu := range uses {
		if cleared[i] {
			continue
		}
		if st.parentUseSafeAgainstChild(g, t, fu, childAccesses, hasJoin, joins) {
			cleared[i] = true
		}
	}

	// Check deferred uses registered before t.instr.
	if len(g.defers) > 0 {
		allDefersSafe := true
		for _, d := range g.defers {
			if reach.after(d) {
				continue
			}
			parentAccs, ok := st.collectInstrAccesses(g, d, nil, 0)
			if !ok || accessesConflict(g, childAccesses, parentAccs, hasJoin) {
				allDefersSafe = false
				break
			}
		}
		clearDefers = allDefersSafe
	}

	return cleared, clearDefers
}

// isRendezvousChannelWait checks whether a channel send `ch <- req` is followed exclusively by
// receiving on a channel-typed field of `req` (e.g., `<-req.respCh`) that was initialized before
// the send and is never mutated after the send.
func (st *state) isRendezvousChannelWait(g *graph, t transfer, uses []foundUse) bool {
	if len(uses) == 0 {
		return false
	}
	reqPlace, ok := placeOf(t.v)
	if !ok || !reqPlace.valid() {
		return false
	}
	// Verify every flagged use is a FieldAddr of a chan-typed field on req, or a load/receive of it.
	for _, fu := range uses {
		if !isRendezvousUseOf(fu.u.at, reqPlace.root) {
			return false
		}
	}
	return true
}

func isRendezvousUseOf(ins ssa.Instruction, reqRoot ssa.Value) bool {
	fa, ok := ins.(*ssa.FieldAddr)
	if !ok {
		return false
	}
	p, ok := placeOf(fa.X)
	if !ok || p.root != reqRoot {
		return false
	}
	ptr, ok := fa.Type().Underlying().(*types.Pointer)
	if !ok {
		return false
	}
	if _, isChan := ptr.Elem().Underlying().(*types.Chan); !isChan {
		return false
	}
	// Every referrer of fa must be a read (UnOp MUL) whose result is only received from or closed/select.
	if fa.Referrers() == nil {
		return false
	}
	for _, ref := range *fa.Referrers() {
		switch r := ref.(type) {
		case *ssa.DebugRef:
		case *ssa.UnOp:
			if r.Op != token.MUL {
				return false
			}
			// Ensure loaded channel is only used for receive/select (never stored/mutated).
			if r.Referrers() != nil {
				for _, cref := range *r.Referrers() {
					switch cr := cref.(type) {
					case *ssa.DebugRef:
					case *ssa.UnOp:
						if cr.Op != token.ARROW {
							return false
						}
					case *ssa.Select:
						// Only allow receive cases on this channel.
						for _, st := range cr.States {
							if st.Chan == r && st.Dir != types.RecvOnly {
								return false
							}
						}
					default:
						return false
					}
				}
			}
		default:
			return false
		}
	}
	return true
}

func (st *state) useDisjointFromPlace(fu foundUse, tp place) bool {
	// Only clear when the use instruction explicitly projects a disjoint struct field or disjoint
	// constant slice/array index/range on the same root (e.g., ch <- s.a; use(s.b)).
	// Never clear when one path is a prefix of the other (e.g., ch <- *j; use(j)).
	if v, ok := fu.u.at.(ssa.Value); ok {
		if up, ok := placeOf(v); ok && up.root == tp.root && stepsExplicitlyDisjoint(tp.steps, up.steps) {
			return true
		}
	}
	return false
}

func stepsExplicitlyDisjoint(a, b []oxideStep) bool {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		sa, sb := a[i], b[i]
		if sa == sb {
			continue
		}
		if sa.kind == stepField && sb.kind == stepField {
			return true
		}
		if sa.kind == stepConstIndex && sb.kind == stepConstIndex {
			return true
		}
		if sa.kind == stepConstIndex && sb.kind == stepConstRange {
			return sa.index < sb.index || sa.index >= sb.high
		}
		if sb.kind == stepConstIndex && sa.kind == stepConstRange {
			return sb.index < sa.index || sb.index >= sa.high
		}
		if sa.kind == stepConstRange && sb.kind == stepConstRange {
			return sa.high <= sb.index || sb.high <= sa.index
		}
		return false
	}
	return false
}

// hasChildTransferOrEscape enforces Requirement 6 on the child closure: returns true if any origin
// in the child's region for the moved roots carries evTransfer or evEscape.
func (st *state) hasChildTransferOrEscape(g *graph, sp spawnSite, f *ssa.Function, mc *ssa.MakeClosure) bool {
	fg := st.graphOf(f)
	for j, b := range mc.Bindings {
		if g.val(b) == nil || j >= len(f.FreeVars) {
			continue
		}
		if n := fg.val(f.FreeVars[j]); n != nil {
			for c := range fg.region(n) {
				for _, e := range c.events {
					if e.kind == evEscape && isScalarAtomicEvent(e) {
						continue
					}
					if e.kind == evEscape || e.kind == evTransfer {
						return true
					}
				}
			}
		}
	}
	for i, a := range sp.args {
		if g.val(a) == nil || i >= len(f.Params) {
			continue
		}
		if n := fg.val(f.Params[i]); n != nil {
			for c := range fg.region(n) {
				for _, e := range c.events {
					if e.kind == evEscape && isScalarAtomicEvent(e) {
						continue
					}
					if e.kind == evEscape || e.kind == evTransfer {
						return true
					}
				}
			}
		}
	}
	return false
}

// hasParentNonSpawnTransferOrEscape enforces Requirement 6 on the parent function: returns true if
// any origin in the refined place set of t.v carries evEscape or a non-spawn evTransfer (such as a
// channel send `ch <- j` in C2 / wit.d12 / fp5.H4) reachable before a join.
func (st *state) hasParentNonSpawnTransferOrEscape(g *graph, t transfer, joins map[ssa.Instruction]bool) bool {
	n := g.val(t.v)
	if n == nil {
		return true
	}
	var tMC *ssa.MakeClosure
	if sp, ok := spawnOf(t.instr); ok {
		_, tMC = sp.closure()
	}
	tp, hasTP := placeOf(t.v)
	for c := range g.region(n) {
		for _, e := range c.events {
			if e.kind != evTransfer && e.kind != evEscape {
				continue
			}
			if e.kind == evEscape && isScalarAtomicEvent(e) {
				continue
			}
			if e.instr == t.instr || (tMC != nil && e.instr == tMC) {
				continue
			}
			// If it's another visible non-loop spawn, its footprint is checked directly when
			// inspecting parent uses; any other transfer (channel send, iso call, container publish,
			// loop spawn, or unknown spawn) or any escape rejects clearance (prevents C2!).
			if e.kind == evTransfer && e.instr != nil {
				if sp2, ok := spawnOf(e.instr); ok && !sp2.Repeated {
					if f2, mc2 := sp2.closure(); f2 != nil && !isLoopSpawn(g, e.instr, mc2) {
						continue
					}
				}
			}
			// If we have a refined place for both, check overlap; otherwise conservatively reject.
			if hasTP && e.instr != nil {
				if e.kind == evEscape {
					return true
				}
				// Check if the other transfer transfers a disjoint place.
				disjoint := false
				for _, other := range g.transfers {
					if other.instr == e.instr {
						if op, ok := placeOf(other.v); ok && op.root == tp.root && !placesOverlap(tp, op) {
							disjoint = true
						}
					}
				}
				if disjoint {
					continue
				}
			}
			return true
		}
	}
	return false
}

func (st *state) packageHasLocks() bool {
	if !st.pkgHasLocksSet {
		st.pkgHasLocks = st.hasLockOps(st.allFns)
		st.pkgHasLocksSet = true
	}
	return st.pkgHasLocks
}

// collectSpawnFootprint extracts all Oxide place accesses performed by closure f (mapped back to
// parent places). Returns ok=false if f performs an unanalyzable operation (fail closed).
func (st *state) collectSpawnFootprint(g *graph, sp spawnSite, f *ssa.Function, mc *ssa.MakeClosure) ([]oxideAccess, bool) {
	rootMap := map[ssa.Value]place{}
	for j, b := range mc.Bindings {
		if j < len(f.FreeVars) {
			if bp, ok := placeOf(b); ok {
				rootMap[f.FreeVars[j]] = bp
			}
		}
	}
	for i, a := range sp.args {
		if i < len(f.Params) {
			if ap, ok := placeOf(a); ok {
				rootMap[f.Params[i]] = ap
			}
		}
	}
	// Compute locksets in f if the package uses any locks (including helper lock/unlock functions).
	var lockBefore map[ssa.Instruction]lockset
	if st.packageHasLocks() {
		gs := st.ensureGuardSummaries(st.allFns)
		lockBefore = st.locksOf(gs, f)
	}
	var out []oxideAccess
	seenFns := map[*ssa.Function]bool{f: true}
	if !st.collectFuncFootprint(g, f, rootMap, lockBefore, seenFns, 0, &out) {
		return nil, false
	}
	return out, true
}

func (st *state) collectFuncFootprint(parentG *graph, fn *ssa.Function, rootMap map[ssa.Value]place, lockBefore map[ssa.Instruction]lockset, seenFns map[*ssa.Function]bool, depth int, out *[]oxideAccess) bool {
	if depth > tier2MaxAccessDepth || len(fn.Blocks) == 0 {
		return false
	}
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			if _, dbg := ins.(*ssa.DebugRef); dbg {
				continue
			}
			if !st.collectOneInstrFootprint(parentG, fn, ins, rootMap, lockBefore, seenFns, depth, out) {
				return false
			}
		}
	}
	return true
}

func mapPlaceToParent(p place, rootMap map[ssa.Value]place) (place, bool) {
	if !p.valid() {
		return place{}, false
	}
	if rootMap == nil {
		return p, true
	}
	mapped, ok := rootMap[p.root]
	if !ok {
		return place{}, false
	}
	return p.withRoot(mapped.root, mapped.steps), true
}

func (st *state) locksHeldAt(ins ssa.Instruction, lockBefore map[ssa.Instruction]lockset, rootMap map[ssa.Value]place) []heldLock {
	if lockBefore == nil {
		return nil
	}
	ls := lockBefore[ins]
	if len(ls) == 0 {
		return nil
	}
	out := make([]heldLock, 0, len(ls))
	for path, mode := range ls {
		if path.steps != "" {
			continue
		}
		root := path.root
		if rootMap != nil {
			if mp, ok := rootMap[root]; ok && len(mp.steps) == 0 {
				root = mp.root
			}
		}
		out = append(out, heldLock{root: root, exclusive: mode == lockWrite})
	}
	return out
}

func isAtomicCall(cc *ssa.CallCommon) bool {
	if cc.IsInvoke() {
		return false
	}
	callee := cc.StaticCallee()
	if callee == nil {
		return false
	}
	if obj, ok := callee.Object().(*types.Func); ok && obj.Pkg() != nil && obj.Pkg().Path() == atomicPkg {
		return true
	}
	return false
}

// isScalarAtomicEvent reports whether e is an evEscape recorded for a scalar integer/bool
// sync/atomic call (e.g., atomic.AddInt32(&s, 1), atomic.LoadInt32(&s)). Such calls never store
// or leak the address &s; they only perform an atomic operation on the scalar cell.
func isScalarAtomicEvent(e event) bool {
	if e.instr == nil {
		return false
	}
	var cc *ssa.CallCommon
	switch x := e.instr.(type) {
	case *ssa.Call:
		cc = x.Common()
	case *ssa.Defer:
		cc = x.Common()
	default:
		return false
	}
	if !isAtomicCall(cc) || len(cc.Args) == 0 {
		return false
	}
	ptr, ok := cc.Args[0].Type().Underlying().(*types.Pointer)
	if !ok {
		return false
	}
	basic, ok := ptr.Elem().Underlying().(*types.Basic)
	if !ok || (basic.Info()&(types.IsInteger|types.IsBoolean)) == 0 {
		return false
	}
	return true
}

func (st *state) collectOneInstrFootprint(parentG *graph, fn *ssa.Function, ins ssa.Instruction, rootMap map[ssa.Value]place, lockBefore map[ssa.Instruction]lockset, seenFns map[*ssa.Function]bool, depth int, out *[]oxideAccess) bool {
	addAcc := func(v ssa.Value, kind placeAccessKind) {
		p, ok := placeOf(v)
		if !ok {
			return
		}
		mp, ok := mapPlaceToParent(p, rootMap)
		if !ok {
			return
		}
		if parentG != nil && parentG.val(mp.root) == nil {
			return
		}
		locks := st.locksHeldAt(ins, lockBefore, rootMap)
		*out = append(*out, oxideAccess{place: mp, kind: kind, instr: ins, fn: fn, locks: locks})
	}
	addHeaderRead := func(v ssa.Value) {
		p, ok := placeOf(v)
		if !ok {
			return
		}
		mp, ok := mapPlaceToParent(p, rootMap)
		if !ok {
			return
		}
		if parentG != nil && parentG.val(mp.root) == nil {
			return
		}
		locks := st.locksHeldAt(ins, lockBefore, rootMap)
		*out = append(*out, oxideAccess{place: mp.appendStep(oxideStep{kind: stepHeader}), kind: placeAccessRead, instr: ins, fn: fn, locks: locks})
	}

	switch x := ins.(type) {
	case *ssa.Store:
		// If storing into a slice/map/pointer variable cell, that writes the header/cell.
		addAcc(x.Addr, placeAccessWrite)
		return true
	case *ssa.MapUpdate:
		addAcc(x.Map, placeAccessWrite)
		return true
	case *ssa.UnOp:
		if x.Op == token.MUL {
			// Loading a slice variable cell reads its header; loading any other cell reads the place.
			if ptr, ok := x.X.Type().Underlying().(*types.Pointer); ok {
				if _, isSlice := ptr.Elem().Underlying().(*types.Slice); isSlice {
					addHeaderRead(x.X)
					return true
				}
			}
			addAcc(x.X, placeAccessRead)
		}
		return true
	case *ssa.Lookup:
		addAcc(x.X, placeAccessRead)
		return true
	case *ssa.Next:
		addAcc(x.Iter, placeAccessRead)
		return true
	case *ssa.Range:
		addAcc(x.X, placeAccessRead)
		return true
	case *ssa.Field:
		addAcc(x.X, placeAccessRead)
		return true
	case *ssa.Index:
		addAcc(x, placeAccessRead)
		return true
	case *ssa.Convert:
		if _, isSlice := x.X.Type().Underlying().(*types.Slice); isSlice {
			addAcc(x.X, placeAccessRead)
		}
		return true
	case *ssa.Call:
		cc := x.Common()
		if b, ok := cc.Value.(*ssa.Builtin); ok {
			switch b.Name() {
			case "len", "cap":
				if len(cc.Args) > 0 {
					if _, isSlice := cc.Args[0].Type().Underlying().(*types.Slice); isSlice {
						addHeaderRead(cc.Args[0])
					} else {
						addAcc(cc.Args[0], placeAccessRead)
					}
				}
				return true
			case "delete", "clear":
				if len(cc.Args) > 0 {
					addAcc(cc.Args[0], placeAccessWrite)
				}
				return true
			case "copy":
				if len(cc.Args) >= 2 {
					addAcc(cc.Args[0], placeAccessWrite)
					addAcc(cc.Args[1], placeAccessRead)
				}
				return true
			case "append":
				if len(cc.Args) > 0 {
					// append reads the slice header (len/cap/ptr) and may write its backing array,
					// but never mutates the slice header variable passed by value.
					addHeaderRead(cc.Args[0])
					if p, ok := placeOf(cc.Args[0]); ok {
						if mp, ok := mapPlaceToParent(p, rootMap); ok {
							if parentG == nil || parentG.val(mp.root) != nil {
								locks := st.locksHeldAt(ins, lockBefore, rootMap)
								*out = append(*out, oxideAccess{
									place: mp.appendStep(oxideStep{kind: stepWildcard}),
									kind:  placeAccessWrite,
									instr: ins,
									fn:    fn,
									locks: locks,
								})
							}
						}
					}
				}
				if len(cc.Args) >= 2 {
					addAcc(cc.Args[1], placeAccessRead)
				}
				return true
			}
			return true
		}
		if isAtomicCall(cc) {
			if len(cc.Args) > 0 {
				addAcc(cc.Args[0], placeAccessAtomic)
			}
			return true
		}
		if cc.IsInvoke() {
			for _, a := range append([]ssa.Value{cc.Value}, cc.Args...) {
				if p, ok := placeOf(a); ok {
					if _, mapped := mapPlaceToParent(p, rootMap); mapped {
						if !st.cls.Shareable(a.Type()) {
							addAcc(a, placeAccessWrite)
						}
					}
				}
			}
			return true
		}
		if mc, isMC := cc.Value.(*ssa.MakeClosure); isMC {
			if cfn, ok := mc.Fn.(*ssa.Function); ok && len(cfn.Blocks) > 0 && !seenFns[cfn] && depth < tier2MaxAccessDepth {
				subMap := map[ssa.Value]place{}
				for j, b := range mc.Bindings {
					if j < len(cfn.FreeVars) {
						if p, ok := placeOf(b); ok {
							if mp, ok := mapPlaceToParent(p, rootMap); ok {
								subMap[cfn.FreeVars[j]] = mp
							}
						}
					}
				}
				for i, a := range cc.Args {
					if i < len(cfn.Params) {
						if p, ok := placeOf(a); ok {
							if mp, ok := mapPlaceToParent(p, rootMap); ok {
								subMap[cfn.Params[i]] = mp
							}
						}
					}
				}
				seenFns[cfn] = true
				ok := st.collectFuncFootprint(parentG, cfn, subMap, nil, seenFns, depth+1, out)
				delete(seenFns, cfn)
				return ok
			}
			return false
		}
		callee := cc.StaticCallee()
		if callee == nil {
			// Dynamic call: conservatively mark the callee value itself (which may be a closure
			// capturing mutable state) and any non-shareable mapped args as Write.
			for _, a := range append([]ssa.Value{cc.Value}, cc.Args...) {
				if p, ok := placeOf(a); ok {
					if _, mapped := mapPlaceToParent(p, rootMap); mapped && !st.cls.Shareable(a.Type()) {
						addAcc(a, placeAccessWrite)
					}
				}
			}
			return true
		}
		// Skip lock/unlock calls themselves (they are synchronization, not data accesses).
		if obj, ok := callee.Object().(*types.Func); ok {
			if _, isLock := lockOps[obj.FullName()]; isLock {
				return true
			}
		}
		// Follow same-package helper or synthetic promoted/bound method wrapper if not already visiting.
		if st.followable(callee) && len(callee.Blocks) > 0 && !seenFns[callee] {
			if depth >= tier2MaxAccessDepth {
				return false
			}
			subMap := map[ssa.Value]place{}
			anyMapped := false
			for i, a := range cc.Args {
				if i < len(callee.Params) {
					if p, ok := placeOf(a); ok {
						if mp, ok := mapPlaceToParent(p, rootMap); ok {
							subMap[callee.Params[i]] = mp
							anyMapped = true
						}
					}
				}
			}
			if !anyMapped {
				return true
			}
			seenFns[callee] = true
			ok := st.collectFuncFootprint(parentG, callee, subMap, nil, seenFns, depth+1, out)
			delete(seenFns, callee)
			return ok
		}
		// External callee: use summary.
		sum := st.summary(callee)
		for i, a := range cc.Args {
			if p, ok := placeOf(a); ok {
				if _, mapped := mapPlaceToParent(p, rootMap); mapped {
					if st.cls.Shareable(a.Type()) {
						continue
					}
					if sum.writes(i) {
						addAcc(a, placeAccessWrite)
					} else {
						addAcc(a, placeAccessRead)
					}
				}
			}
		}
		return true
	case *ssa.Defer:
		// Defer evaluates its arguments at the defer statement and runs the callee before exit.
		for _, a := range x.Call.Args {
			addAcc(a, placeAccessRead)
		}
		callCopy := &ssa.Call{Call: x.Call}
		return st.collectOneInstrFootprint(parentG, fn, callCopy, rootMap, lockBefore, seenFns, depth, out)
	case *ssa.Send:
		// Sending on a channel is synchronization unless the sent value itself is tracked memory
		// (which hasChildTransferOrEscape already rejected).
		return true
	case *ssa.Go:
		// Nested goroutine spawn inside child: reject conservatively.
		return false
	}
	return true
}

// collectInstrAccesses extracts the parent's place accesses for a single instruction ins (including
// following a sibling non-loop spawn closure if ins is a spawn!).
func (st *state) collectInstrAccesses(g *graph, ins ssa.Instruction, lockBefore map[ssa.Instruction]lockset, depth int) ([]oxideAccess, bool) {
	if sp, ok := spawnOf(ins); ok {
		if sp.Repeated {
			return nil, false
		}
		f, mc := sp.closure()
		if f == nil || isLoopSpawn(g, ins, mc) {
			return nil, false
		}
		if st.hasChildTransferOrEscape(g, sp, f, mc) {
			return nil, false
		}
		return st.collectSpawnFootprint(g, sp, f, mc)
	}
	// If ins is a pure address/derivation instruction (FieldAddr, IndexAddr, Slice, MakeClosure,
	// etc.), trace forward to the actual memory operations that use it!
	var out []oxideAccess
	seen := map[ssa.Instruction]bool{}
	if !st.collectParentUseAccesses(g, ins, lockBefore, seen, depth, &out) {
		return nil, false
	}
	return out, true
}

func (st *state) collectParentUseAccesses(g *graph, ins ssa.Instruction, lockBefore map[ssa.Instruction]lockset, seen map[ssa.Instruction]bool, depth int, out *[]oxideAccess) bool {
	if ins == nil || seen[ins] || depth > 8 {
		return depth <= 8
	}
	seen[ins] = true
	switch x := ins.(type) {
	case *ssa.FieldAddr, *ssa.IndexAddr, *ssa.Slice, *ssa.ChangeType, *ssa.MakeInterface, *ssa.ChangeInterface, *ssa.TypeAssert, *ssa.SliceToArrayPointer, *ssa.Convert:
		v := ins.(ssa.Value)
		if v.Referrers() == nil {
			return true
		}
		for _, ref := range *v.Referrers() {
			if _, dbg := ref.(*ssa.DebugRef); dbg {
				continue
			}
			if !st.collectParentUseAccesses(g, ref, lockBefore, seen, depth+1, out) {
				return false
			}
		}
		return true
	case *ssa.MakeClosure:
		// Closure value itself: follow where it is spawned or called.
		if x.Referrers() == nil {
			return true
		}
		for _, ref := range *x.Referrers() {
			if _, dbg := ref.(*ssa.DebugRef); dbg {
				continue
			}
			if sp, ok := spawnOf(ref); ok {
				if sp.Repeated {
					return false
				}
				f, mc := sp.closure()
				if f == nil || isLoopSpawn(g, ref, mc) || st.hasChildTransferOrEscape(g, sp, f, mc) {
					return false
				}
				accs, ok := st.collectSpawnFootprint(g, sp, f, mc)
				if !ok {
					return false
				}
				*out = append(*out, accs...)
				continue
			}
			if !st.collectParentUseAccesses(g, ref, lockBefore, seen, depth+1, out) {
				return false
			}
		}
		return true
	case *ssa.Field, *ssa.Lookup, *ssa.Extract:
		seenFns := map[*ssa.Function]bool{g.fn: true}
		if !st.collectOneInstrFootprint(g, g.fn, ins, nil, lockBefore, seenFns, 0, out) {
			return false
		}
		v := ins.(ssa.Value)
		if v.Referrers() != nil {
			for _, ref := range *v.Referrers() {
				if _, dbg := ref.(*ssa.DebugRef); dbg {
					continue
				}
				if !st.collectParentUseAccesses(g, ref, lockBefore, seen, depth+1, out) {
					return false
				}
			}
		}
		return true
	case *ssa.UnOp:
		if x.Op == token.MUL {
			// Record the read of x.X, and if it loads a pointer/slice/map, also follow referrers.
			seenFns := map[*ssa.Function]bool{g.fn: true}
			if !st.collectOneInstrFootprint(g, g.fn, ins, nil, lockBefore, seenFns, 0, out) {
				return false
			}
			if !st.cls.Shareable(x.Type()) && x.Referrers() != nil {
				for _, ref := range *x.Referrers() {
					if _, dbg := ref.(*ssa.DebugRef); dbg {
						continue
					}
					if !st.collectParentUseAccesses(g, ref, lockBefore, seen, depth+1, out) {
						return false
					}
				}
			}
			return true
		}
		return true
	default:
		seenFns := map[*ssa.Function]bool{g.fn: true}
		return st.collectOneInstrFootprint(g, g.fn, ins, nil, lockBefore, seenFns, 0, out)
	}
}

func (st *state) parentUseSafeAgainstChild(g *graph, t transfer, fu foundUse, childAccesses []oxideAccess, hasJoin bool, joins map[ssa.Instruction]bool) bool {
	// Check synchronous immediately-invoked closure that joins the spawned goroutine via <-c
	// before accessing any moved memory (e.g., func() { defer func() { v = 2 }(); <-c }()).
	if st.syncClosureJoinsSpawn(g, t, fu.u.at) {
		return true
	}
	var lockBefore map[ssa.Instruction]lockset
	if st.packageHasLocks() {
		gs := st.ensureGuardSummaries(st.allFns)
		lockBefore = st.locksOf(gs, g.fn)
	}
	parentAccs, ok := st.collectInstrAccesses(g, fu.u.at, lockBefore, 0)
	if !ok {
		return false
	}
	// Augment parent and child accesses with 1-slot buffered channel mutexes if present.
	if chLocks := localChanMutexes(g.fn); len(chLocks) > 0 {
		childAccesses = attachChanMutexLocks(g, childAccesses, chLocks)
		parentAccs = attachChanMutexLocks(g, parentAccs, chLocks)
	}
	if !accessesConflict(g, childAccesses, parentAccs, hasJoin) {
		return true
	}
	// Check goroutine-to-goroutine single-sender channel handoff (G1 writes x then sends ch <- v;
	// G2 receives <-ch before touching x).
	if st.siblingGoroutineChanHandoff(g, t, fu.u.at, childAccesses, parentAccs) {
		return true
	}
	return false
}

// rootsMayAlias reports whether two distinct place roots may alias in the Tier 1 graph (e.g., an
// interface or pointer variable cell holding &x). Two distinct MakeSlice or MakeMap allocations
// never share the same backing array/table directly.
func rootsMayAlias(g *graph, a, b ssa.Value) bool {
	if a == b {
		return true
	}
	if g == nil || a == nil || b == nil {
		return true
	}
	_, aSlice := a.(*ssa.MakeSlice)
	_, bSlice := b.(*ssa.MakeSlice)
	if aSlice && bSlice {
		return false
	}
	_, aMap := a.(*ssa.MakeMap)
	_, bMap := b.(*ssa.MakeMap)
	if aMap && bMap {
		return false
	}
	na, nb := g.val(a), g.val(b)
	if na == nil || nb == nil {
		return false
	}
	if na.find() == nb.find() {
		return true
	}
	regA := g.region(na)
	return regA[nb.find()]
}

func commonLockProtects(ca, pa oxideAccess) bool {
	if len(ca.locks) == 0 || len(pa.locks) == 0 {
		return false
	}
	needExclA := ca.kind == placeAccessWrite
	needExclB := pa.kind == placeAccessWrite
	for _, la := range ca.locks {
		if needExclA && !la.exclusive {
			continue
		}
		for _, lb := range pa.locks {
			if la.root == lb.root && (!needExclB || lb.exclusive) {
				return true
			}
		}
	}
	return false
}

func isFreshLocalAlloc(v ssa.Value) bool {
	switch v.(type) {
	case *ssa.Alloc, *ssa.MakeSlice, *ssa.MakeMap:
		return true
	}
	return false
}

func hasDerefStep(p place) bool {
	for _, s := range p.steps {
		if s.kind == stepDeref {
			return true
		}
	}
	return false
}

// singleStoreMakeSlice returns the *ssa.MakeSlice backing v if v is directly a *ssa.MakeSlice or
// a local *ssa.Alloc cell written exactly once with a fresh *ssa.MakeSlice (the standard SSA
// representation of a captured local slice variable).
func singleStoreMakeSlice(v ssa.Value) *ssa.MakeSlice {
	if mk, ok := v.(*ssa.MakeSlice); ok {
		return mk
	}
	alloc, ok := v.(*ssa.Alloc)
	if !ok || alloc.Referrers() == nil {
		return nil
	}
	var mk *ssa.MakeSlice
	for _, ref := range *alloc.Referrers() {
		switch r := ref.(type) {
		case *ssa.DebugRef, *ssa.MakeClosure:
		case *ssa.Store:
			s, ok := r.Val.(*ssa.MakeSlice)
			if r.Addr != alloc || !ok || mk != nil {
				return nil
			}
			mk = s
		case *ssa.UnOp:
			if r.Op != token.MUL {
				return nil
			}
		default:
			return nil
		}
	}
	return mk
}

// hasPostElemDeref reports whether p dereferences an element stored inside a slice (i.e., a
// stepDeref that is NOT merely the leading stepDeref from loading a captured *[]T cell).
func hasPostElemDeref(p place) bool {
	start := 0
	if _, isAlloc := p.root.(*ssa.Alloc); isAlloc && len(p.steps) > 0 && p.steps[0].kind == stepDeref {
		start = 1
	}
	for i := start; i < len(p.steps); i++ {
		if p.steps[i].kind == stepDeref {
			return true
		}
	}
	return false
}

// accessesConflict checks whether any access in child conflicts with any access in parent.
func accessesConflict(g *graph, child, parent []oxideAccess, hasJoin bool) bool {
	for _, ca := range child {
		for _, pa := range parent {
			overlap := false
			if ca.place.root == pa.place.root {
				overlap = placesOverlap(ca.place, pa.place)
			} else if isFreshLocalAlloc(ca.place.root) && isFreshLocalAlloc(pa.place.root) &&
				!hasDerefStep(ca.place) && !hasDerefStep(pa.place) {
				// Two distinct local allocations accessed directly (without dereferencing a stored
				// pointer/slice/map) occupy disjoint memory even when captured by the same closure.
				overlap = false
			} else if mkA, mkB := singleStoreMakeSlice(ca.place.root), singleStoreMakeSlice(pa.place.root); mkA != nil && mkB != nil && mkA != mkB &&
				!hasPostElemDeref(ca.place) && !hasPostElemDeref(pa.place) {
				// Two distinct fresh MakeSlice backing arrays accessed at the slice-slot level
				// (without dereferencing pointer elements stored inside them) are disjoint.
				overlap = false
			} else {
				overlap = rootsMayAlias(g, ca.place.root, pa.place.root)
			}
			if !overlap {
				continue
			}
			// Atomic vs Atomic on the same place does not race.
			if ca.kind == placeAccessAtomic && pa.kind == placeAccessAtomic {
				continue
			}
			// Read vs Read on overlapping places is cleared ONLY when a valid scoped join exists
			// (Requirement 6; preserves Attack1DoubleMove and user.go:98 which have no join).
			if ca.kind == placeAccessRead && pa.kind == placeAccessRead && hasJoin {
				continue
			}
			// Mutex-protected: both accesses hold the same local mutex (exclusive for write).
			if commonLockProtects(ca, pa) {
				continue
			}
			return true
		}
	}
	return false
}

// refineHandlerWrite uses Tier 2 Oxide place projections to check whether a flagged SAFE008 write
// to wAddr actually originates from any shared root in roots. Returns true if Tier 2 proves the
// write is to a disjoint local field (FP:UNIFY), false otherwise (or on budget overflow).
func (st *state) refineHandlerWrite(fn *ssa.Function, ins ssa.Instruction, wAddr ssa.Value, roots map[ssa.Value]string) bool {
	g := st.graphOf(fn)
	res := st.poloniusFor(g)
	if res.overflowed {
		return false
	}
	// If wAddr is a field of a local Alloc struct (e.g., s.localField) whose sibling field holds a
	// shared root, verify via flow-sensitive Tier 2 origins that wAddr's place has NO shared root.
	key, isLocal := cellKeyOf(wAddr)
	if !isLocal || key.field < 0 {
		// Also check load of a local struct field (*s.localField): wAddr = UnOp(MUL, FieldAddr(alloc, f)).
		if u, ok := wAddr.(*ssa.UnOp); ok && u.Op == token.MUL {
			if fk, ok := cellKeyOf(u.X); ok && fk.field >= 0 && res.strongCells[fk.alloc] {
				origins, ok := res.originsBefore(ins, wAddr)
				if !ok || len(origins) == 0 {
					return false
				}
				for f := range origins {
					if f.foreign || f.escape {
						return false
					}
					if _, isShared := roots[f.root]; isShared {
						return false
					}
				}
				return true
			}
		}
		return false
	}
	// Writing directly to a field of a local struct Alloc cannot race unless the struct Alloc
	// itself is in roots (which a fresh local Alloc is not).
	if _, isShared := roots[key.alloc]; isShared {
		return false
	}
	return res.strongCells[key.alloc]
}

// syncClosureJoinsSpawn reports whether parent instruction `useIns` is a synchronous
// immediately-invoked closure `func() { ... <-c ... }()` that unconditionally receives from a
// single-sender channel `c` cleanly released by the goroutine spawned at `t.instr` before any
// moved-memory access or defer can run.
func (st *state) syncClosureJoinsSpawn(g *graph, t transfer, useIns ssa.Instruction) bool {
	var mc2 *ssa.MakeClosure
	switch x := useIns.(type) {
	case *ssa.MakeClosure:
		mc2 = x
	case *ssa.Call:
		mc2, _ = x.Call.Value.(*ssa.MakeClosure)
	}
	if mc2 == nil || mc2.Referrers() == nil {
		return false
	}
	cfn, ok := mc2.Fn.(*ssa.Function)
	if !ok || len(cfn.Blocks) == 0 {
		return false
	}
	// mc2 must only be used at a direct synchronous Call (never spawned or stored).
	var callSite *ssa.Call
	for _, ref := range *mc2.Referrers() {
		if _, dbg := ref.(*ssa.DebugRef); dbg {
			continue
		}
		c, isCall := ref.(*ssa.Call)
		if !isCall || c.Call.Value != mc2 || callSite != nil {
			return false
		}
		callSite = c
	}
	if callSite == nil {
		return false
	}
	sp, ok := spawnOf(t.instr)
	if !ok || sp.Repeated {
		return false
	}
	f, mc := sp.closure()
	if f == nil || soleSpawn(mc, true) == nil {
		return false
	}
	// Collect accesses and defers of child goroutine f to verify clean release.
	fg := st.graphOf(f)
	region := map[*node]bool{}
	for j, b := range mc.Bindings {
		if g.val(b) != nil && j < len(f.FreeVars) {
			if n := fg.val(f.FreeVars[j]); n != nil {
				for c := range fg.region(n) {
					region[c] = true
				}
			}
		}
	}
	for i, a := range sp.args {
		if g.val(a) != nil && i < len(f.Params) {
			if n := fg.val(f.Params[i]); n != nil {
				for c := range fg.region(n) {
					region[c] = true
				}
			}
		}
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
			if n := fg.nodes[*op]; n != nil && region[n.find()] {
				accesses = append(accesses, ins)
				if d, isDef := ins.(*ssa.Defer); isDef {
					defers = append(defers, d)
				}
				return
			}
		}
	})
	// Check if cfn's entry block executes <-c before any non-setup instruction (so even deferred
	// functions run strictly after <-c completes, and <-c itself cannot panic).
	for j, b := range mc2.Bindings {
		if j >= len(cfn.FreeVars) {
			continue
		}
		so := syncObject(st, g.fn, b)
		if so == nil || !so.isChan || len(so.releases) != 1 {
			continue
		}
		rels := so.releases[f]
		if len(rels) == 0 || !releasedClean(rels, accesses, defers) {
			continue
		}
		fv := cfn.FreeVars[j]
		entry := cfn.Blocks[0]
		for _, ins := range entry.Instrs {
			switch x := ins.(type) {
			case *ssa.DebugRef, *ssa.MakeClosure, *ssa.Defer, *ssa.Alloc:
				continue
			case *ssa.UnOp:
				if x.Op == token.MUL && x.X == fv {
					continue
				}
				if x.Op == token.ARROW && isChanValFrom(x.X, fv) {
					return true
				}
				return false
			default:
				return false
			}
		}
	}
	return false
}

// isChanValFrom reports whether chVal is directly fv or a load (*fv) of a captured channel cell fv.
func isChanValFrom(chVal, fv ssa.Value) bool {
	if chVal == fv {
		return true
	}
	if u, ok := chVal.(*ssa.UnOp); ok && u.Op == token.MUL && u.X == fv {
		return true
	}
	return false
}

// chanMutexInfo describes a local 1-slot buffered channel mutex in parentFn (either directly a
// *ssa.MakeChan or a single-store *ssa.Alloc cell holding one).
type chanMutexInfo struct {
	root ssa.Value // *ssa.MakeChan or *ssa.Alloc (used as lock identity)
	mk   *ssa.MakeChan
	cell *ssa.Alloc // non-nil when captured through a local cell
}

// localChanMutexes returns all local 1-slot buffered channels (`make(chan T, 1)`) in fn that are
// used strictly as mutual-exclusion locks (`ch <- v` to acquire, `<-ch` to release) and never
// escape, close, or participate in select.
func localChanMutexes(fn *ssa.Function) []chanMutexInfo {
	var out []chanMutexInfo
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			mc, ok := ins.(*ssa.MakeChan)
			if !ok {
				continue
			}
			sz, ok := constNonNegInt(mc.Size)
			if !ok || sz != 1 {
				continue
			}
			if info, valid := validChanMutex(mc); valid {
				out = append(out, info)
			}
		}
	}
	return out
}

func validChanMutex(mc *ssa.MakeChan) (chanMutexInfo, bool) {
	if mc.Referrers() == nil {
		return chanMutexInfo{}, false
	}
	// Check whether mc is stored into a single-store local *ssa.Alloc cell (captured variable).
	var cell *ssa.Alloc
	for _, ref := range *mc.Referrers() {
		if st, ok := ref.(*ssa.Store); ok && st.Val == mc {
			a, ok := st.Addr.(*ssa.Alloc)
			if !ok || cell != nil {
				return chanMutexInfo{}, false
			}
			cell = a
		}
	}
	// Check all uses of a channel value v (or loads from a channel cell) within one function.
	var checkChanVal func(v ssa.Value, allowCellStore bool, sends, recvs *int) bool
	checkChanVal = func(v ssa.Value, allowCellStore bool, sends, recvs *int) bool {
		if v.Referrers() == nil {
			return true
		}
		for _, ref := range *v.Referrers() {
			switch r := ref.(type) {
			case *ssa.DebugRef:
			case *ssa.Store:
				if !allowCellStore || cell == nil || r.Addr != cell || r.Val != v {
					return false
				}
			case *ssa.MakeClosure:
				if v != mc && v != cell {
					return false
				}
			case *ssa.Send:
				if r.Chan != v {
					return false
				}
				*sends++
			case *ssa.UnOp:
				if r.Op == token.ARROW && r.X == v {
					*recvs++
				} else {
					return false
				}
			default:
				return false
			}
		}
		return true
	}
	checkCellInFn := func(c ssa.Value, inParent bool) bool {
		if c.Referrers() == nil {
			return true
		}
		sends, recvs := 0, 0
		for _, ref := range *c.Referrers() {
			switch r := ref.(type) {
			case *ssa.DebugRef:
			case *ssa.Store:
				if !inParent || r.Addr != c || r.Val != mc {
					return false
				}
			case *ssa.MakeClosure:
				if !inParent {
					return false
				}
			case *ssa.UnOp:
				if r.Op != token.MUL || r.X != c {
					return false
				}
				if !checkChanVal(r, false, &sends, &recvs) {
					return false
				}
			default:
				return false
			}
		}
		return sends == recvs
	}
	var root ssa.Value = mc
	if cell != nil {
		root = cell
		sends, recvs := 0, 0
		if !checkChanVal(mc, true, &sends, &recvs) || sends != recvs {
			return chanMutexInfo{}, false
		}
		if !checkCellInFn(cell, true) {
			return chanMutexInfo{}, false
		}
		for _, ref := range *cell.Referrers() {
			cl, ok := ref.(*ssa.MakeClosure)
			if !ok {
				continue
			}
			cfn, ok := cl.Fn.(*ssa.Function)
			if !ok {
				return chanMutexInfo{}, false
			}
			for j, b := range cl.Bindings {
				if b == cell && j < len(cfn.FreeVars) {
					if !checkCellInFn(cfn.FreeVars[j], false) {
						return chanMutexInfo{}, false
					}
				}
			}
		}
	} else {
		sends, recvs := 0, 0
		if !checkChanVal(mc, false, &sends, &recvs) || sends != recvs {
			return chanMutexInfo{}, false
		}
		for _, ref := range *mc.Referrers() {
			cl, ok := ref.(*ssa.MakeClosure)
			if !ok {
				continue
			}
			cfn, ok := cl.Fn.(*ssa.Function)
			if !ok {
				return chanMutexInfo{}, false
			}
			for j, b := range cl.Bindings {
				if b == mc && j < len(cfn.FreeVars) {
					cs, cr := 0, 0
					if !checkChanVal(cfn.FreeVars[j], false, &cs, &cr) || cs != cr {
						return chanMutexInfo{}, false
					}
				}
			}
		}
	}
	return chanMutexInfo{root: root, mk: mc, cell: cell}, true
}

// attachChanMutexLocks computes which 1-slot buffered channel mutexes are definitely held at each
// access's instruction in its containing function and appends them as exclusive heldLocks.
func attachChanMutexLocks(g *graph, accs []oxideAccess, chLocks []chanMutexInfo) []oxideAccess {
	if len(accs) == 0 || len(chLocks) == 0 {
		return accs
	}
	type fnKey struct {
		fn   *ssa.Function
		root ssa.Value
	}
	heldCache := map[fnKey]map[ssa.Instruction]bool{}
	heldAt := func(fn *ssa.Function, info chanMutexInfo, ins ssa.Instruction) bool {
		if fn == nil || ins == nil {
			return false
		}
		k := fnKey{fn: fn, root: info.root}
		m, ok := heldCache[k]
		if !ok {
			m = computeChanMutexHeld(g.fn, fn, info)
			heldCache[k] = m
		}
		return m[ins]
	}
	out := make([]oxideAccess, len(accs))
	for i, a := range accs {
		out[i] = a
		for _, info := range chLocks {
			if heldAt(a.fn, info, a.instr) {
				out[i].locks = append(append([]heldLock(nil), out[i].locks...), heldLock{root: info.root, exclusive: true})
			}
		}
	}
	return out
}

func computeChanMutexHeld(parentFn, fn *ssa.Function, info chanMutexInfo) map[ssa.Instruction]bool {
	// Resolve the SSA value representing the channel (or channel cell) inside fn.
	var target ssa.Value
	if fn == parentFn {
		target = info.root
	} else if info.root.Referrers() != nil {
		for _, ref := range *info.root.Referrers() {
			if cl, ok := ref.(*ssa.MakeClosure); ok && cl.Fn == fn {
				for j, b := range cl.Bindings {
					if b == info.root && j < len(fn.FreeVars) {
						target = fn.FreeVars[j]
						break
					}
				}
			}
		}
	}
	if target == nil || len(fn.Blocks) == 0 {
		return nil
	}
	matchesTarget := func(v ssa.Value) bool {
		return v == target || (info.cell != nil && fn == parentFn && v == info.mk) || isChanValFrom(v, target)
	}
	// Standard must-be-held forward dataflow (in[entry]=false; in[b]=AND(out[p]); Send->true, Recv->false).
	n := len(fn.Blocks)
	in := make([]bool, n)
	out := make([]bool, n)
	visited := make([]bool, n)
	changed := true
	for iter := 0; changed && iter < 4*n+8; iter++ {
		changed = false
		for bi, b := range fn.Blocks {
			var cur bool
			if bi == 0 {
				cur = false
			} else if len(b.Preds) > 0 {
				cur = true
				anyVis := false
				for _, p := range b.Preds {
					if visited[p.Index] {
						anyVis = true
						if !out[p.Index] {
							cur = false
							break
						}
					}
				}
				if !anyVis {
					continue
				}
			}
			in[bi] = cur
			for _, ins := range b.Instrs {
				switch x := ins.(type) {
				case *ssa.Send:
					if matchesTarget(x.Chan) {
						cur = true
					}
				case *ssa.UnOp:
					if x.Op == token.ARROW && matchesTarget(x.X) {
						cur = false
					}
				}
			}
			if !visited[bi] || out[bi] != cur {
				visited[bi] = true
				out[bi] = cur
				changed = true
			}
		}
	}
	res := map[ssa.Instruction]bool{}
	for bi, b := range fn.Blocks {
		if !visited[bi] {
			continue
		}
		cur := in[bi]
		for _, ins := range b.Instrs {
			if cur {
				res[ins] = true
			}
			switch x := ins.(type) {
			case *ssa.Send:
				if matchesTarget(x.Chan) {
					cur = true
				}
			case *ssa.UnOp:
				if x.Op == token.ARROW && matchesTarget(x.X) {
					cur = false
				}
			}
		}
	}
	return res
}

// siblingGoroutineChanHandoff reports whether parent instruction `useIns` is a sibling non-loop
// goroutine `f2` that synchronizes-after `f` (spawned at `t.instr`) via a local single-sender
// channel `ch` (f releases ch after all its accesses, and f2 receives <-ch dominating all of f2's
// accesses).
func (st *state) siblingGoroutineChanHandoff(g *graph, t transfer, useIns ssa.Instruction, childAccs, siblingAccs []oxideAccess) bool {
	sp1, ok := spawnOf(t.instr)
	if !ok || sp1.Repeated {
		return false
	}
	f1, mc1 := sp1.closure()
	if f1 == nil || soleSpawn(mc1, true) == nil {
		return false
	}
	// Resolve sibling spawn from useIns (either *ssa.Go or *ssa.MakeClosure used at *ssa.Go).
	var goIns2 ssa.Instruction
	if _, ok := spawnOf(useIns); ok {
		goIns2 = useIns
	} else if mc2, ok := useIns.(*ssa.MakeClosure); ok && mc2.Referrers() != nil {
		for _, ref := range *mc2.Referrers() {
			if _, dbg := ref.(*ssa.DebugRef); dbg {
				continue
			}
			if _, ok := spawnOf(ref); ok && goIns2 == nil {
				goIns2 = ref
			} else {
				return false
			}
		}
	}
	if goIns2 == nil {
		return false
	}
	sp2, ok := spawnOf(goIns2)
	if !ok || sp2.Repeated {
		return false
	}
	f2, mc2 := sp2.closure()
	if f2 == nil || soleSpawn(mc2, true) == nil {
		return false
	}
	// Collect instructions in f1 and f2 that perform the accesses.
	var f1AccInstrs []ssa.Instruction
	for _, a := range childAccs {
		if a.fn != f1 || a.instr == nil {
			return false
		}
		f1AccInstrs = append(f1AccInstrs, a.instr)
	}
	var f2AccInstrs []ssa.Instruction
	for _, a := range siblingAccs {
		if a.fn != f2 || a.instr == nil {
			return false
		}
		f2AccInstrs = append(f2AccInstrs, a.instr)
	}
	if len(f1AccInstrs) == 0 || len(f2AccInstrs) == 0 {
		return false
	}
	var f1Defers []*ssa.Defer
	ssautil.ForEachInstr(f1, func(ins ssa.Instruction) {
		if d, ok := ins.(*ssa.Defer); ok {
			f1Defers = append(f1Defers, d)
		}
	})
	f2Graph := st.graphOf(f2)
	// Look for a local channel (or channel cell) captured by both f1 and f2 where f1 is the sole sender/closer.
	for _, b1 := range mc1.Bindings {
		so := syncObject(st, g.fn, b1)
		if so == nil || !so.isChan || len(so.releases) != 1 {
			continue
		}
		rels := so.releases[f1]
		if len(rels) == 0 || !releasedClean(rels, f1AccInstrs, f1Defers) {
			continue
		}
		// Find b1 in mc2.Bindings -> f2.FreeVars[j2].
		var fv2 *ssa.FreeVar
		for j2, b2 := range mc2.Bindings {
			if b2 == b1 && j2 < len(f2.FreeVars) {
				fv2 = f2.FreeVars[j2]
				break
			}
		}
		if fv2 == nil {
			continue
		}
		// Find a receive <-fv2 (or <-(*fv2)) in f2 that dominates every access in f2AccInstrs.
		var recvs []*ssa.UnOp
		ssautil.ForEachInstr(f2, func(ins ssa.Instruction) {
			if u, ok := ins.(*ssa.UnOp); ok && u.Op == token.ARROW && isChanValFrom(u.X, fv2) {
				recvs = append(recvs, u)
			}
		})
		for _, u := range recvs {
			allDom := true
			for _, accIns := range f2AccInstrs {
				if !f2Graph.dominates(u, accIns) {
					allDom = false
					break
				}
			}
			if allDom {
				return true
			}
		}
	}
	return false
}
