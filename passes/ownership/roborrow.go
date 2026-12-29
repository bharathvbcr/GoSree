package ownership

import (
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// hasProvenJoin reports whether js contains at least one verified join barrier
// (instruction, select edge, or loop-once edge).
func hasProvenJoin(js joinSet) bool {
	return len(js.instrs) > 0 || len(js.edges) > 0 || len(js.onceEdges) > 0
}

// spawnZeroAccess reports whether t transfers a value to a non-repeated empty-body
// anonymous goroutine literal (e.g. `go func(s *stack) {}(&s)` in TestNoRaceStackPushPop)
// whose body performs zero reads, zero writes, and zero other instructions.
// Named sink functions (e.g. `go sink(p)`) and non-empty closures are not exempted so
// transfer-move diagnostics remain active.
func (st *state) spawnZeroAccess(g *graph, t transfer) bool {
	if t.guardedStore || t.lent != nil || t.held || t.kept {
		return false
	}
	sp, ok := spawnOfWithState(st, t.instr, t.v)
	if !ok || sp.Repeated {
		return false
	}
	var fn *ssa.Function
	switch x := sp.fn.(type) {
	case *ssa.MakeClosure:
		fn, _ = x.Fn.(*ssa.Function)
	case *ssa.Function:
		fn = x
	default:
		return false
	}
	if fn == nil || fn.Parent() == nil || len(fn.Blocks) != 1 || st.summary(fn).pessimistic {
		return false
	}
	for _, ins := range fn.Blocks[0].Instrs {
		switch ins.(type) {
		case *ssa.Return, *ssa.DebugRef:
		default:
			return false
		}
	}
	return true
}

// roBorrowForbiddenEffects are the effects a spawned goroutine must NOT have on the
// borrowed region to qualify for a scoped read-only borrow: no writes, no retains/escapes,
// no nested goroutine spawns, and no non-opaque returns.
const roBorrowForbiddenEffects = effectWrite | effectKeep | effectStart | effectReturn

// isScopedReadOnlyBorrow reports whether transfer t targets a non-repeated goroutine spawn
// with a proven join barrier whose body (and transitive callees) only reads the transferred
// region reg without writing, escaping, spawning nested goroutines, or calling unknown/interface
// functions with it.
func (st *state) isScopedReadOnlyBorrow(g *graph, t transfer, reg map[*node]bool, joins joinSet) bool {
	if t.guardedStore || t.lent != nil || t.held || t.kept {
		return false
	}
	if !hasProvenJoin(joins) {
		return false
	}
	sp, ok := spawnOfWithState(st, t.instr, t.v)
	if !ok || sp.Repeated {
		return false
	}
	mc, ok := sp.fn.(*ssa.MakeClosure)
	if !ok {
		return false
	}
	fn, ok := mc.Fn.(*ssa.Function)
	if !ok || len(fn.Blocks) == 0 || st.summary(fn).pessimistic {
		return false
	}
	if goIns, isGo := t.instr.(*ssa.Go); isGo {
		if st.callEffect(g, g.fnAt(goIns), goIns.Common(), reg)&roBorrowForbiddenEffects != 0 {
			return false
		}
	} else {
		if st.closureEffect(g, mc, reg)&roBorrowForbiddenEffects != 0 {
			return false
		}
		for i, a := range sp.args {
			if n := g.val(a); n == nil || !reg[n.Find()] {
				continue
			}
			use := st.leadsBy(a.Type(), useShared)
			if use == 0 {
				use = useShared
			}
			if st.paramEffect(fn, i, use)&roBorrowForbiddenEffects != 0 {
				return false
			}
		}
	}
	return true
}

// regionHoldsOpaqueOrUnseen reports whether any value in vals has a type that can hold
// Shareable interfaces (e.g. error) or concurrent containers (e.g. sync.Map, atomic.Pointer,
// atomic.Value) whose loaded values are not tracked by the Steensgaard region reg.
func (st *state) regionHoldsOpaqueOrUnseen(vals []ssa.Value) bool {
	seenIface := map[types.Type]bool{}
	seenUnseen := map[types.Type]bool{}
	for _, v := range vals {
		t := v.Type()
		if st.holdsUnseen(t, seenUnseen) || st.holdsInterface(t, true, seenIface) {
			return true
		}
	}
	return false
}

// pointsToSet returns the set of Steensgaard nodes forward-reachable from n.
func (g *graph) pointsToSet(n *node) map[*node]bool {
	pts := g.pointsTo(n)
	out := make(map[*node]bool, len(pts))
	for _, c := range pts {
		out[c] = true
	}
	return out
}

// nodeHasForeignOrEscape reports whether node n (if non-nil) carries evForeign or evEscape.
func nodeHasForeignOrEscape(n *node) bool {
	if n == nil {
		return false
	}
	for _, e := range n.Find().Data {
		if e.kind == evForeign || e.kind == evEscape {
			return true
		}
	}
	return false
}

// isReadOnlyParentUse reports whether parent instruction ins referencing value w of the
// borrowed region reg (with forward-reachable subset ptReg) is provably read-only and
// non-escaping before the join barrier.
func (st *state) isReadOnlyParentUse(g *graph, reg, ptReg map[*node]bool, ins ssa.Instruction, w ssa.Value) bool {
	inPt := func(v ssa.Value) bool {
		if v == nil {
			return false
		}
		n := g.val(v)
		return n != nil && ptReg[n.Find()]
	}
	inReg := func(v ssa.Value) bool {
		if v == nil {
			return false
		}
		n := g.val(v)
		return n != nil && reg[n.Find()]
	}

	switch x := ins.(type) {
	case *ssa.Phi, *ssa.DebugRef,
		*ssa.FieldAddr, *ssa.IndexAddr, *ssa.Slice, *ssa.SliceToArrayPointer,
		*ssa.Field, *ssa.Index, *ssa.Lookup, *ssa.Range, *ssa.Next, *ssa.Extract,
		*ssa.ChangeType, *ssa.ChangeInterface, *ssa.MakeInterface, *ssa.TypeAssert,
		*ssa.BinOp, *ssa.If, *ssa.UnOp:
		return true

	case *ssa.Convert:
		return !isUnsafeOrUintptr(x.Type()) && !isUnsafeOrUintptr(x.X.Type())

	case *ssa.Store:
		// Reject any write to memory forward-reachable from the borrowed region.
		if inPt(x.Addr) {
			return false
		}
		// Storing a reference to the borrowed region is only safe into a local variable cell
		// (whose own uses/escapes are checked because it is in reg).
		_, isLocalAlloc := x.Addr.(*ssa.Alloc)
		return isLocalAlloc

	case *ssa.MapUpdate:
		return false

	case *ssa.Send, *ssa.Return, *ssa.Panic:
		return false

	case *ssa.Select:
		for _, s := range x.States {
			if s.Send == w || (s.Send != nil && inPt(s.Send)) {
				return false
			}
		}
		return true

	case *ssa.MakeClosure:
		return st.closureEffect(g, x, reg)&roBorrowForbiddenEffects == 0

	case *ssa.Go:
		return st.callEffect(g, g.fnAt(x), x.Common(), reg)&roBorrowForbiddenEffects == 0

	case *ssa.Call:
		if b, isBuiltin := x.Call.Value.(*ssa.Builtin); isBuiltin {
			if wr, isWrite := writeOf(x); isWrite && inPt(wr.addr) {
				return false
			}
			switch b.Name() {
			case "len", "cap", "min", "max", "print", "println", "ssa:wrapnilchk":
				return true
			case "copy":
				if len(x.Call.Args) < 2 || inPt(x.Call.Args[0]) {
					return false
				}
				if !st.cls.Shareable(elemType(x.Call.Args[0].Type())) && nodeHasForeignOrEscape(g.val(x.Call.Args[0])) {
					return false
				}
				return true
			case "append":
				if len(x.Call.Args) == 0 || inPt(x.Call.Args[0]) {
					return false
				}
				return !nodeHasForeignOrEscape(g.val(x.Call.Args[0]))
			default:
				return false
			}
		}
		// Allow sibling read-only goroutine spawner calls (e.g. errgroup.Group.Go, sync.WaitGroup.Go).
		if sp2, ok := spawnOfWithState(st, x, nil); ok && !sp2.Repeated {
			if mc2, ok := sp2.fn.(*ssa.MakeClosure); ok {
				if fn2, ok := mc2.Fn.(*ssa.Function); ok && len(fn2.Blocks) > 0 && !st.summary(fn2).pessimistic {
					if st.closureEffect(g, mc2, reg)&roBorrowForbiddenEffects == 0 {
						allArgsSafe := true
						for _, a := range x.Call.Args {
							if !inReg(a) {
								continue
							}
							if sp2.isCallbackValue(a) {
								continue
							}
							if pi := slices.Index(sp2.args, a); pi >= 0 {
								use := st.leadsBy(a.Type(), useShared)
								if use == 0 {
									use = useShared
								}
								if st.paramEffect(fn2, pi, use)&roBorrowForbiddenEffects == 0 {
									continue
								}
							}
							allArgsSafe = false
							break
						}
						if allArgsSafe {
							return true
						}
					}
				}
			}
		}
		return st.callEffect(g, g.fnAt(x), x.Common(), reg)&(effectWrite|effectKeep|effectStart) == 0

	case *ssa.Defer:
		return st.callEffect(g, g.fnAt(x), x.Common(), reg)&(effectWrite|effectKeep|effectStart) == 0
	}
	return false
}

// roBorrowUseAfter performs a single flow-sensitive BFS from transfer site s (stopping at
// verified join barriers in joins) and returns the first reachable instruction referencing
// any value in valSet that is NOT provably read-only (isRO returns false), along with the
// referenced value w. Unlike useAfterForGraph (which checks one pre-transfer SSA value at a
// time), this catches writes through SSA values derived after s (such as FieldAddr, IndexAddr,
// or cell loads created after the spawn).
func roBorrowUseAfter(g *graph, s ssa.Instruction, cb *ssa.BasicBlock, valSet map[ssa.Value]bool, joins joinSet, sc *useAfterScratch, skipUse func(ssa.Instruction, ssa.Value) bool, isRO func(ssa.Instruction, ssa.Value) bool) (use, ssa.Value, bool, bool) {
	if sc == nil {
		sc = &useAfterScratch{}
	}
	if g != nil && g.hasInlined() {
		return roBorrowUseAfterVirtual(g, s, cb, valSet, joins, sc, skipUse, isRO)
	}
	fn := s.Parent()
	nBlocks := 0
	if fn != nil {
		nBlocks = len(fn.Blocks)
	}
	sc.reset(nBlocks)

	var found *use
	var foundVal ssa.Value
	var visitedFallback map[*ssa.BasicBlock]uint8

	if cb != nil {
		sc.queue = append(sc.queue, useAfterItem{b: cb, from: 0, synced: false})
	} else {
		sc.queue = append(sc.queue, useAfterItem{b: s.Block(), from: g.idxOf(s) + 1, synced: false})
	}
	for head := 0; head < len(sc.queue); head++ {
		if g != nil {
			if g.bfsSteps >= useAfterStepBudget {
				if found != nil {
					return *found, foundVal, true, true
				}
				return use{}, nil, false, true
			}
			g.bfsSteps++
		}
		it := sc.queue[head]
		killed := false
		for i := it.from; i < len(it.b.Instrs); i++ {
			ins := it.b.Instrs[i]
			it.again = it.again || ins == s && len(joins.onceEdges) > 0
			if joins.instrs[ins] {
				if _, isIf := ins.(*ssa.If); !isIf {
					killed = true
					break
				}
			}
			if _, isPhi := ins.(*ssa.Phi); !isPhi {
				if _, dbg := ins.(*ssa.DebugRef); !dbg && !joins.skipInstrs[ins] && (joins.afterBarrier == nil || joins.afterBarrier(ins)) {
					if badVal := firstUnsafeRegionOperand(ins, valSet, sc.opBuf, skipUse, isRO); badVal != nil {
						u := use{at: ins, pos: posOfWithGraph(g, ins, s), synced: it.synced}
						if !it.synced {
							return u, badVal, true, false
						}
						if found == nil {
							found = &u
							foundVal = badVal
						}
						killed = true
						break
					}
				}
			}
			if isSync(ins) {
				it.synced = true
			}
		}
		if killed {
			continue
		}
		for si, succ := range it.b.Succs {
			if iff, ok := lastInstr(it.b).(*ssa.If); ok && joins.instrs[iff] {
				_, negated := unwrapBoolCond(iff.Cond)
				if (si == 0) != negated {
					continue
				}
			}
			if joins.closed(cfgEdge{from: it.b, to: succ}, it.again) {
				continue
			}
			if sc.markVisited(succ, it.slot(), &visitedFallback) {
				sc.queue = append(sc.queue, useAfterItem{b: succ, from: 0, synced: it.synced, again: it.again})
			}
		}
	}
	if found != nil {
		return *found, foundVal, true, false
	}
	return use{}, nil, false, false
}

func roBorrowUseAfterVirtual(g *graph, s ssa.Instruction, cb *ssa.BasicBlock, valSet map[ssa.Value]bool, joins joinSet, sc *useAfterScratch, skipUse func(ssa.Instruction, ssa.Value) bool, isRO func(ssa.Instruction, ssa.Value) bool) (use, ssa.Value, bool, bool) {
	cfg := g.ensureReach()
	if cfg == nil || !cfg.isVirtual() {
		return use{}, nil, false, false
	}
	sc.reset(cfg.nBlocks)

	var startSeg, startFrom int
	if cb != nil {
		ids := cfg.blockSegs[cb]
		if len(ids) == 0 {
			return use{}, nil, false, false
		}
		startSeg = ids[0]
		startFrom = 0
	} else {
		startSeg = cfg.segOfInstr(g, s)
		if startSeg < 0 {
			return use{}, nil, false, false
		}
		startFrom = g.idxOf(s) + 1
	}

	var found *use
	var foundVal ssa.Value
	sc.queue = append(sc.queue, useAfterItem{seg: startSeg, from: startFrom, synced: false})
	for head := 0; head < len(sc.queue); head++ {
		if g != nil {
			if g.bfsSteps >= useAfterStepBudget {
				if found != nil {
					return *found, foundVal, true, true
				}
				return use{}, nil, false, true
			}
			g.bfsSteps++
		}
		it := sc.queue[head]
		seg := cfg.segs[it.seg]
		killed := false
		for i := it.from; i < seg.to; i++ {
			ins := seg.b.Instrs[i]
			it.again = it.again || ins == s && len(joins.onceEdges) > 0
			if joins.instrs[ins] {
				if _, isIf := ins.(*ssa.If); !isIf {
					killed = true
					break
				}
			}
			if _, isPhi := ins.(*ssa.Phi); !isPhi {
				if _, dbg := ins.(*ssa.DebugRef); !dbg && !g.inlinedMCs[ins] && !joins.skipInstrs[ins] && (joins.afterBarrier == nil || joins.afterBarrier(ins)) {
					var badVal ssa.Value
					for _, op := range ins.Operands(sc.opBuf[:0]) {
						if op == nil || *op == nil || !valSet[*op] {
							continue
						}
						if site := g.inlineSites[ins]; site != nil && !site.iterates(*op) {
							continue
						}
						if skipUse != nil && skipUse(ins, *op) {
							continue
						}
						if !isRO(ins, *op) {
							badVal = *op
							break
						}
					}
					if badVal != nil {
						u := use{at: ins, pos: posOfWithGraph(g, ins, s), synced: it.synced}
						if !it.synced {
							return u, badVal, true, false
						}
						if found == nil {
							found = &u
							foundVal = badVal
						}
						killed = true
						break
					}
				}
			}
			if isSync(ins) {
				it.synced = true
			}
		}
		if killed {
			continue
		}
		if seg.site == nil && seg.retSite == nil {
			if _, panics := lastInstr(seg.b).(*ssa.Panic); panics {
				for _, succSeg := range cfg.segSuccs[it.seg] {
					if sc.markVisitedIdx(succSeg, it.slot()) {
						sc.queue = append(sc.queue, useAfterItem{seg: succSeg, from: cfg.segs[succSeg].from, synced: it.synced, again: it.again})
					}
				}
				continue
			}
			for si, succ := range seg.b.Succs {
				if iff, ok := lastInstr(seg.b).(*ssa.If); ok && joins.instrs[iff] {
					_, negated := unwrapBoolCond(iff.Cond)
					if (si == 0) != negated {
						continue
					}
				}
				if joins.closed(cfgEdge{from: seg.b, to: succ}, it.again) {
					continue
				}
				if succIDs := cfg.blockSegs[succ]; len(succIDs) > 0 {
					succSeg := succIDs[0]
					if sc.markVisitedIdx(succSeg, it.slot()) {
						sc.queue = append(sc.queue, useAfterItem{seg: succSeg, from: cfg.segs[succSeg].from, synced: it.synced, again: it.again})
					}
				}
			}
			continue
		}
		for _, succSeg := range cfg.segSuccs[it.seg] {
			if sc.markVisitedIdx(succSeg, it.slot()) {
				sc.queue = append(sc.queue, useAfterItem{seg: succSeg, from: cfg.segs[succSeg].from, synced: it.synced, again: it.again})
			}
		}
	}
	if found != nil {
		return *found, foundVal, true, false
	}
	return use{}, nil, false, false
}

// firstUnsafeRegionOperand returns the first operand of ins in valSet that is not skipped
// and fails the read-only check isRO, or nil if all operands in valSet are safe.
func firstUnsafeRegionOperand(ins ssa.Instruction, valSet map[ssa.Value]bool, opBuf []*ssa.Value, skipUse func(ssa.Instruction, ssa.Value) bool, isRO func(ssa.Instruction, ssa.Value) bool) ssa.Value {
	for _, op := range ins.Operands(opBuf[:0]) {
		if op == nil || *op == nil || !valSet[*op] {
			continue
		}
		if skipUse != nil && skipUse(ins, *op) {
			continue
		}
		if !isRO(ins, *op) {
			return *op
		}
	}
	return nil
}
