package ownership

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"sort"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/annot"
)

// checkTransfers checks every place a value crosses to another goroutine (or to an owned parameter):
// the value must be owned (SAFE002), must not also escape elsewhere (SAFE004), and must not be used
// again by the sender (SAFE003).
func (st *state) checkTransfers(g *graph) {
	for _, ins := range g.cutCalls {
		st.report(posOf(ins, ins), TransferCut, fmt.Sprintf(
			"what this call may run could not be followed to the end (%s), so whether something not reached publishes or keeps an argument passed here is not known",
			originCutNote()))
	}
	reportedBorrows := map[borrowCallKey]bool{}
	for _, t := range g.transfers {
		if t.guardedStore && st.isGuardedStoreExempt(g.fnAt(t.instr), t) {
			continue
		}
		st.stats.Transfers++
		raised := st.findings
		st.transferMuted, st.transferAt = false, t.pos
		if st.checkTransfer(g, t) && t.instr != nil && t.index >= 0 {
			reportedBorrows[borrowCallKey{ins: t.instr, argIdx: t.index}] = true
		}
		if st.findings > raised {
			st.stats.FlaggedTransfers++
		}
		if st.transferMuted {
			st.stats.SuppressedTransfers++
		}
		st.transferMuted, st.transferAt = false, token.NoPos
	}
	st.checkBorrowCalls(g, reportedBorrows)
	// A handler registered by a struct-field store (#104) is checked like one started by a call: its
	// findings point back at the store, and only a hatch at a finding's own position mutes it (#109).
	for _, sp := range g.fieldSpawns {
		st.transferMuted, st.transferAt = false, sp.ins.Pos()
		st.checkHandlerWrites(sp, sp.ins.Pos())
		st.transferMuted, st.transferAt = false, token.NoPos
	}
	st.recordUseAfterSteps(g.bfsSteps)
}

func (st *state) isGuardedStoreExempt(fn *ssa.Function, t transfer) bool {
	gs := st.ensureGuardSummaries(st.globalFns)
	return st.guardExempt(gs, fn, t.instr, t.guardedSlot)
}

func (st *state) checkTransfer(g *graph, t transfer) bool {
	if t.guardedStore {
		n := g.val(t.v)
		if n == nil {
			return false
		}
		reach := reachForTransfer(g, t)
		ptReg := map[*node]bool{}
		for _, c := range g.pointsTo(n) {
			ptReg[c] = true
		}
		st.checkUseAfter(g, t, n, ptReg, reach, false)
		return false
	}
	borrowEscaped := t.lent == nil && st.checkBorrowEscape(g, t)
	// quiet: t registers handler, and SAFE008 says nothing of it.
	quiet, isHandler := false, false
	var handler spawnSite
	if sp, ok := st.spawnOf(g.fnAt(t.instr), t.instr); ok && sp.Repeated && t.v == sp.fn && !borrowEscaped {
		before := st.findings
		st.checkHandlerWrites(sp, t.pos)
		quiet, isHandler, handler = st.findings == before, true, sp
	}
	if borrowEscaped && t.what != "captured by a goroutine" {
		return true
	}
	n := g.val(t.v)
	if n == nil {
		st.checkStartedAgain(g, t)
		return borrowEscaped
	}
	if st.frozenShared[n.Find()] {
		return borrowEscaped
	}
	if !borrowEscaped && st.spawnZeroAccess(g, t) {
		return borrowEscaped
	}
	reg := g.region(n)
	reach := reachForTransfer(g, t)
	if t.lent != nil {
		st.checkUseAfter(g, t, n, reg, reach, false)
		return borrowEscaped
	}

	var foreign, escape []event
	for c := range reg {
		for _, e := range c.Data {
			if t.freezesToImm && e.global != nil && st.isInitOnlyImmutableGlobal(e.global) {
				continue
			}
			switch e.kind {
			case evForeign:
				// What the transferring call itself hands back (LoadOrStore returns the value
				// now in the map) is joined to what it was handed, and is not known to be fresh.
				// It did not exist before the call, so it does not say who held the value when
				// it was handed over, unless the call can run again: the value may then be what
				// an earlier round handed back.
				if e.instr != nil && e.instr == t.instr && !reach.after(e.instr) {
					continue
				}
				foreign = append(foreign, e)
			case evEscape:
				// An escape after the move is itself a use after the move; SAFE003 reports it.
				if e.instr != nil && reach.afterInCall(t, e.instr) {
					continue
				}
				if t.heldMC != nil && e.instr == ssa.Instruction(t.heldMC) {
					continue
				}
				// Of another argument of the same call, such as the pool in lib.Put(pool, j), that a literal captured
				// together with this one.
				if e.instr != nil && e.instr == t.instr && st.unseenMove(g, t) {
					continue
				}
				escape = append(escape, e)
			}
		}
	}
	what := describe(t.v)
	isForwardedCallback := false
	if param, ok := t.v.(*ssa.Parameter); ok {
		if _, isSig := param.Type().Underlying().(*types.Signature); isSig && param.Parent() != nil {
			for i, p := range param.Parent().Params {
				if p == param && st.summary(param.Parent()).spawns(i) {
					// Who calls the function reports it, but for a literal that is checked in place: a call of it is no
					// transfer. SAFE008 has looked at a handler.
					switch {
					case g.inlineCallee[param.Parent()] == nil:
						isForwardedCallback = true
					case isHandler:
						isForwardedCallback = !quiet || st.writeOutOfSight(handler) == ""
					case isTestingCall(t.instr, "Run"):
						isForwardedCallback = true // it is waited for
					}
					break
				}
			}
		}
	}
	// A variable published by a closure that captured it (t.held): whether it was the closure's
	// to publish is said in the closure, where the publish is, and not a second time here.
	if !borrowEscaped && !isForwardedCallback && !t.held && len(foreign) > 0 {
		e := st.earliest(foreign)
		why := "it may alias " + e.desc + st.at(e.pos)
		if e.desc == what {
			why = "the caller still holds it (mark the parameter //gosree:iso to take ownership)"
		}
		st.report(t.pos, NotOwned, fmt.Sprintf("%s is %s but is not owned here: %s", what, t.what, why))
	}
	if !borrowEscaped && len(escape) > 0 {
		e := st.earliest(escape)
		st.report(t.pos, Escapes, fmt.Sprintf("%s is %s but also escapes: %s%s",
			what, t.what, e.desc, st.at(e.pos)))
	}
	if !borrowEscaped && len(foreign) == 0 && len(escape) == 0 {
		st.checkSharedStart(g, t)
		if v := g.capturedAround(t.instr, t.v); quiet && v != nil {
			// As in a literal that is not inlined. The function around it owns the variable, and a handler shares
			// it with every request.
			if may := st.unprovenWrite(handler); may != "" {
				st.report(t.pos, NotOwned, fmt.Sprintf("%s is %s but is not owned here: it may alias %s%s%s",
					what, t.what, describe(v), st.at(v.Pos()), may))
			}
		}
	}
	if t.kept && len(foreign) == 0 && len(escape) == 0 && !g.goesRound(reg) {
		st.checkKept(g, t, reg)
		return borrowEscaped
	}
	st.checkUseAfter(g, t, n, reg, reach, len(escape) > 0)
	return borrowEscaped
}

// checkStartedAgain reports a function that captured nothing, the parameter of a literal that is checked in place, if it
// is started on a goroutine and used again, and may write a package variable with no report at the write:
//
//	run := func(f func()) { for range 2 { wg.Go(f) } }
//	run(func() { inc := counter.Inc; inc() })
func (st *state) checkStartedAgain(g *graph, t transfer) {
	p, ok := t.v.(*ssa.Parameter)
	if !ok || g.inlineCallee[p.Parent()] == nil {
		return
	}
	if sp, isSpawn := st.spawnOf(g.fnAt(t.instr), t.instr); !isSpawn || sp.Repeated || sp.fn != t.v || isTestingCall(t.instr, "Run") {
		return
	}
	targets, _ := st.passedFunctions(p, map[*ssa.Parameter]bool{})
	written := ""
	for _, target := range targets {
		if written = st.globalWrittenBy(target.fn); written != "" {
			break
		}
	}
	if written == "" {
		return
	}
	u, ok, _ := useAfterForGraph(g, t.instr, t.caseBlock, p, st.joins(g, t), nil, &st.useScratch, nil, nil)
	if !ok {
		return
	}
	cat, note := UseAfter, ""
	if u.synced {
		cat = UseAfterSynced
		note = " (after a synchronisation point, but not one that joins the goroutine it was moved to)"
	}
	st.report(g.usePos(u, t), cat, fmt.Sprintf("%s is used after it was %s%s%s, and it may write package variable %s",
		describe(p), t.what, st.at(t.pos), note, written))
}

func (st *state) checkUseAfter(g *graph, t transfer, root *node, reg map[*node]bool, reach transferReach, hasEscape bool) {
	root = root.Find()
	var vals []ssa.Value
	if t.guardedStore {
		classVals := g.ensureClassVals()
		for c := range reg {
			vals = append(vals, classVals[c]...)
		}
		sort.Slice(vals, func(i, j int) bool { return compareSSAValOrder(g, vals[i], vals[j]) < 0 })
	} else {
		var cached bool
		vals, cached = g.regionVals[root]
		if !cached {
			classVals := g.ensureClassVals()
			for c := range reg {
				vals = append(vals, classVals[c]...)
			}
			sort.Slice(vals, func(i, j int) bool { return compareSSAValOrder(g, vals[i], vals[j]) < 0 })
			if g.regionVals != nil {
				g.regionVals[root] = vals
			}
		}
	}
	if t.lent != nil {
		vals = []ssa.Value{t.v}
	}
	var locksBefore func(ssa.Instruction) (lockset, bool)
	var gs *guardState
	if t.guardedStore && t.guardedSlot.known {
		gs = st.ensureGuardSummaries(st.globalFns)
		locksBefore = func(ins ssa.Instruction) (lockset, bool) {
			before := st.locksOf
			if t.appended {
				before = st.keeping
			}
			ls, ok := before(gs, g.fnAt(ins))[ins]
			return ls, ok
		}
	}
	var joins joinSet
	var skipUse func(ssa.Instruction, ssa.Value) bool
	var quiet func(ssa.Instruction) bool // of forwardedUses
	var roBorrow bool
	var ptReg map[*node]bool
	joinsReady := false
	for _, w := range vals {
		if t.freezesToImm && st.directInitOnlyGlobal(w) {
			continue
		}
		// Tier 1: fast location-insensitive check using precomputed CFG bitsets and w.Referrers().
		if !tier1MayHaveUseAfter(g, t.instr, t.caseBlock, w, reach) {
			continue
		}
		// Tier 2: location-sensitive BFS with reusable walkgen scratchpad.
		if !joinsReady {
			if st.unseenMove(g, t) {
				break
			}
			joins = st.joins(g, t)
			if !hasEscape && !st.regionHoldsOpaqueOrUnseen(vals) && st.isScopedReadOnlyBorrow(g, t, reg, joins) {
				roBorrow = true
				ptReg = g.pointsToSet(root)
			}
			if mc, ok := t.v.(*ssa.MakeClosure); ok && g.closureProj != nil && len(g.closureProj[mc]) > 0 {
				if disjoint := g.disjointProjectedInstrs(mc); len(disjoint) > 0 {
					skipUse = func(ins ssa.Instruction, _ ssa.Value) bool {
						return disjoint[ins]
					}
				}
			}
			if quiet = st.forwardedUses(g, t, joins); quiet != nil {
				skipUse = func(ins ssa.Instruction, _ ssa.Value) bool { return quiet(ins) }
			}
			joinsReady = true
			if roBorrow {
				valSet := make(map[ssa.Value]bool, len(vals))
				for _, v := range vals {
					if t.freezesToImm && st.directInitOnlyGlobal(v) {
						continue
					}
					valSet[v] = true
				}
				u, badVal, ok, cut := roBorrowUseAfter(g, t.instr, t.caseBlock, valSet, joins, &st.useScratch, skipUse, func(ins ssa.Instruction, curW ssa.Value) bool {
					if ins == t.instr {
						return false
					}
					return st.isReadOnlyParentUse(g, reg, ptReg, ins, curW)
				})
				if cut {
					st.budgets.UseAfterStepCuts++
					st.report(t.pos, UseAfterCut, fmt.Sprintf(
						"%s is %s, but the use-after-transfer walk for this function reached its %d-step budget before checking all reachable uses",
						describe(t.v), t.what, useAfterStepBudget))
				}
				if ok {
					cat := UseAfter
					note := ""
					if u.synced {
						cat = UseAfterSynced
						note = " (after a synchronisation point, but not one that joins the goroutine it was moved to)"
					}
					if t.byHelper {
						if st.movedAt == nil {
							st.movedAt = map[movedArg]bool{}
						}
						st.movedAt[movedArg{t.instr, t.index}] = true
					}
					st.report(g.usePos(u, t), cat, fmt.Sprintf("%s is used after it was %s%s%s",
						describe(badVal), t.what, st.at(t.pos), note))
				}
				break
			}
		}
		// The walk below finds no use of w if all are quiet. Many calls in one function make it slow.
		if refs := w.Referrers(); quiet != nil && refs != nil && !g.hasInlined() && !slices.ContainsFunc(*refs, func(r ssa.Instruction) bool {
			return !quiet(r) && (r != t.instr || reach.after(r))
		}) {
			continue
		}
		var ignoreUse func(ssa.Instruction) bool
		if t.lent != nil {
			ignoreUse = func(ins ssa.Instruction) bool { return !t.lent.calledBy(ins) }
		}
		if t.guardedStore && locksBefore != nil {
			storePath := t.guardedSlot.muPath
			curW := w
			ignoreUse = func(ins ssa.Instruction) bool {
				ls, ok := locksBefore(ins)
				if !ok {
					return false
				}
				muPath := storePath
				if ins.Parent() != t.instr.Parent() {
					// The literal and the function around it reach the mutex by paths of their own.
					found := false
					for p := range ls {
						if g.samePath(p, storePath) {
							muPath, found = p, true
						}
					}
					if !found {
						return false
					}
				}
				held := ls[muPath]
				if held == 0 || st.runsLate(gs, g.fnAt(ins), ins, muPath) {
					return false
				}
				switch x := ins.(type) {
				case *ssa.Return, *ssa.Send, *ssa.Go, *ssa.Select:
					return false
				case *ssa.Store:
					if x.Val == curW {
						if a, ok := x.Addr.(*ssa.Alloc); ok && !a.Heap {
							return true
						}
						dst := x.Addr
						if c := appendFed(dst); c != nil && st.goesInto(c, muPath) {
							dst = c.Call.Args[0]
						}
						if dst2, ok := st.slotOf(dst); ok && dst2.known && dst2.muPath == muPath {
							return held >= lockWrite
						}
						return false
					}
					return held >= lockWrite
				case *ssa.MapUpdate:
					if x.Key == curW || x.Value == curW {
						if dst2, ok := st.slotOf(x.Map); ok && dst2.known && dst2.muPath == muPath {
							return held >= lockWrite
						}
						return false
					}
					return held >= lockWrite
				case ssa.CallInstruction:
					return held >= lockWrite
				}
				if _, isWrite := writeOf(ins); isWrite {
					return held >= lockWrite
				}
				return held >= lockRead
			}
		}
		u, ok, cut := useAfterForGraph(g, t.instr, t.caseBlock, w, joins, nil, &st.useScratch, skipUse, ignoreUse)
		if cut {
			st.budgets.UseAfterStepCuts++
			st.report(t.pos, UseAfterCut, fmt.Sprintf(
				"%s is %s, but the use-after-transfer walk for this function reached its %d-step budget before checking all reachable uses",
				describe(t.v), t.what, useAfterStepBudget))
		}
		if !ok {
			if cut {
				break
			}
			continue
		}
		cat := UseAfter
		note := ""
		if u.synced {
			cat = UseAfterSynced
			note = " (after a synchronisation point, but not one that joins the goroutine it was moved to)"
		}
		if t.byHelper {
			if st.movedAt == nil {
				st.movedAt = map[movedArg]bool{}
			}
			st.movedAt[movedArg{t.instr, t.index}] = true
		}
		st.report(g.usePos(u, t), cat, fmt.Sprintf("%s is used after it was %s%s%s",
			describe(w), t.what, st.at(t.pos), note))
		if cut {
			break
		}
	}
	// These two checks do not walk the CFG, so they run also when the walk above was cut.
	if callIns, ok := t.instr.(*ssa.Call); ok {
		if sp, ok := spawnOf(callIns); ok && sp.via == "time.AfterFunc" && t.v == sp.fn {
			for _, rc := range timerResetCalls(callIns) {
				if reach.after(rc) {
					st.report(rc.Pos(), UseAfter, fmt.Sprintf("%s is restarted by (*time.Timer).Reset after it was %s%s",
						describe(t.v), t.what, st.at(t.pos)))
				}
			}
		}
	}
	if t.lent == nil {
		st.checkDeferredUse(g, t, root, reg, vals, reach, hasEscape, joinsReady, roBorrow, ptReg)
	}
}

func compareSSAValOrder(g *graph, a, b ssa.Value) int {
	if a == b {
		return 0
	}
	if c := cmp.Compare(a.Pos(), b.Pos()); c != 0 {
		return c
	}
	kindRank := func(v ssa.Value) (int, int, int) {
		switch x := v.(type) {
		case *ssa.Parameter:
			if g != nil && g.fn != nil {
				return 0, slices.Index(g.fn.Params, x), 0
			}
			return 0, 0, 0
		case *ssa.FreeVar:
			if g != nil && g.fn != nil {
				return 1, slices.Index(g.fn.FreeVars, x), 0
			}
			return 1, 0, 0
		case ssa.Instruction:
			blkIdx := -1
			if x.Block() != nil {
				blkIdx = x.Block().Index
			}
			return 2, blkIdx, g.idxOf(x)
		default:
			return 3, 0, 0
		}
	}
	ka, b1, i1 := kindRank(a)
	kb, b2, i2 := kindRank(b)
	return cmp.Or(cmp.Compare(ka, kb), cmp.Compare(b1, b2), cmp.Compare(i1, i2), cmp.Compare(a.Name(), b.Name()))
}

// checkDeferredUse reports deferred calls registered before a move that touch the moved memory: they
// run when the function returns, which is after the move. (A defer registered after the move is an
// ordinary use and checkUseAfter reports it.)
func (st *state) checkDeferredUse(g *graph, t transfer, root *node, reg map[*node]bool, vals []ssa.Value, reach transferReach, hasEscape, joinsReady, roBorrow bool, ptReg map[*node]bool) {
	if len(g.defers) == 0 {
		return
	}
	var opBuf [8]*ssa.Value
	for _, d := range g.defers {
		if reach.afterInCall(t, d) {
			continue
		}
		// d runs when the function that registered it returns. For an inlined literal that is before the function
		// around it goes on, so only what the literal itself moves, or a literal it calls, moves before d runs.
		if g.hasInlined() && g.siteIn(g.deferredTo(d), t.instr) == nil {
			continue
		}
		for _, op := range d.Operands(opBuf[:0]) {
			if op == nil || *op == nil {
				continue
			}
			if n := g.alias.Lookup(*op); n != nil && reg[n] {
				if st.unseenMove(g, t) {
					return // the deferred call may wait first
				}
				if !joinsReady && !hasEscape {
					joins := st.joins(g, t)
					if !st.regionHoldsOpaqueOrUnseen(vals) && st.isScopedReadOnlyBorrow(g, t, reg, joins) {
						roBorrow = true
						ptReg = g.pointsToSet(root)
					}
					joinsReady = true
				}
				if roBorrow && st.isReadOnlyParentUse(g, reg, ptReg, d, *op) {
					break
				}
				st.report(d.Pos(), UseAfter, fmt.Sprintf("this deferred call uses %s, which runs when the function returns, after it was %s%s",
					describe(*op), t.what, st.at(t.pos)))
				break
			}
		}
	}
}

// earliest returns the event a message names where several explain a finding: the first in source
// order (comparePos), and of two at one position the one whose description sorts first. An event
// with a position comes before one without.
func (st *state) earliest(es []event) event {
	sort.SliceStable(es, func(i, j int) bool {
		return cmp.Or(st.comparePos(es[i].pos, es[j].pos), strings.Compare(es[i].desc, es[j].desc)) < 0
	})
	return es[0]
}

// comparePos orders two positions by file name and then by place in the file, with a position that
// is not valid last. The values of token.Pos order files by when they were added to the file set,
// which follows the order the files were loaded in and differs from run to run, so "the first" of
// several positions in different files must not be chosen by them.
func (st *state) comparePos(a, b token.Pos) int {
	if a == b {
		return 0
	}
	if !a.IsValid() || !b.IsValid() {
		if a.IsValid() {
			return -1
		}
		return 1
	}
	name := func(p token.Pos) string {
		if f := st.pass.Fset.File(p); f != nil {
			return f.Name()
		}
		return ""
	}
	return cmp.Or(strings.Compare(name(a), name(b)), cmp.Compare(a, b))
}

func (st *state) at(pos token.Pos) string {
	if !pos.IsValid() {
		return ""
	}
	return fmt.Sprintf(" (line %d)", st.pass.Fset.Position(pos).Line)
}

// describe names an SSA value the way its source would.
func describe(v ssa.Value) string {
	switch v := v.(type) {
	case *ssa.Alloc:
		switch v.Comment {
		case "complit":
			return "composite literal"
		case "makeslice":
			return "slice made here"
		case "slicelit":
			return "slice literal"
		case "varargs":
			return "variadic argument slice"
		case "new":
			return "value from new"
		case "rangeindex", "":
			return "this value"
		}
		return "variable " + v.Comment
	case *ssa.Parameter:
		return "parameter " + v.Name()
	case *ssa.FreeVar:
		return "captured variable " + v.Name()
	case *ssa.MakeClosure:
		return "the closure"
	case *ssa.Global:
		return "package variable " + v.Name()
	case *ssa.UnOp:
		if v.Op == token.ARROW {
			return "the received value"
		}
		return describe(v.X)
	case *ssa.FieldAddr:
		return describe(v.X)
	case *ssa.IndexAddr:
		return describe(v.X)
	case *ssa.Field:
		return describe(v.X)
	case *ssa.Slice:
		return describe(v.X)
	case *ssa.ChangeType:
		return describe(v.X)
	case *ssa.MakeInterface:
		return describe(v.X)
	case *ssa.MakeSlice:
		return "slice made here"
	case *ssa.MakeMap:
		return "map made here"
	case *ssa.Call:
		if fn := v.Call.StaticCallee(); fn != nil {
			return "the result of " + fn.Name()
		}
		return "the call result"
	}
	return "this value"
}

func (st *state) checkBorrowEscape(g *graph, t transfer) bool {
	// 1. Channel sends (both normal and select)
	if t.what == "sent on a channel" || t.what == "sent on a channel in select" {
		if vr, name, kindStr := st.identifyBorrow(g, t); vr != nil {
			msg := fmt.Sprintf("stack-scoped borrow '%s' (%s) cannot cross goroutine boundary: cannot be sent on a channel", name, kindStr)
			st.report(t.pos, BorrowEscape, msg)
			return true
		}
		if len(closureCandidates(t.v)) > 0 {
			if borrows := st.borrowsInClosureValue(g, t.v); len(borrows) > 0 {
				for _, b := range borrows {
					msg := fmt.Sprintf("stack-scoped borrow '%s' (%s) cannot cross goroutine boundary: cannot be sent on a channel", b.name, b.kindStr)
					st.report(t.pos, BorrowEscape, msg)
				}
				return true
			}
		}
	}

	// 2. Goroutine closure capture (go statement or spawner callback)
	if sp, ok := st.spawnOf(g.fnAt(t.instr), t.instr); ok {
		isCallback := t.index == sp.arg || t.v == sp.fn
		if isCallback && (t.what == "captured by a goroutine" || t.what == "started as a goroutine" || sp.via != "") {
			borrows := st.identifyCapturedBorrowsSpawn(g, sp)
			if len(borrows) > 0 {
				for _, b := range borrows {
					msg := fmt.Sprintf("stack-scoped borrow '%s' (%s) cannot cross goroutine boundary: cannot be captured by a goroutine", b.name, b.kindStr)
					st.report(t.pos, BorrowEscape, msg)
				}
				return true
			}
		}
	} else if callIns, ok := t.instr.(*ssa.Call); ok {
		if len(closureCandidates(t.v)) > 0 {
			borrows := st.identifyCapturedBorrowsSpawn(g, spawnSite{ins: callIns, fn: t.v, arg: t.index, via: t.what})
			if len(borrows) > 0 {
				for _, b := range borrows {
					msg := fmt.Sprintf("stack-scoped borrow '%s' (%s) cannot cross goroutine boundary: cannot be captured by a goroutine", b.name, b.kindStr)
					st.report(t.pos, BorrowEscape, msg)
				}
				return true
			}
		}
	}

	// 3. Goroutine argument, spawner payload argument, or method receiver
	if t.what == "passed to a goroutine" || t.what == "receiver of a method started as a goroutine" || t.what == "started as a goroutine" || strings.HasPrefix(t.what, "passed to a goroutine started by ") {
		if vr, name, kindStr := st.identifyBorrow(g, t); vr != nil {
			msg := fmt.Sprintf("stack-scoped borrow '%s' (%s) cannot cross goroutine boundary: cannot be passed as argument to go statement", name, kindStr)
			st.report(t.pos, BorrowEscape, msg)
			return true
		}
	}

	// 3b. Passing a borrow to an unannotated spawning helper (transferSpawn).
	if strings.HasPrefix(t.what, "transferred to a goroutine by ") {
		if vr, name, kindStr := st.identifyBorrow(g, t); vr != nil {
			msg := fmt.Sprintf("stack-scoped borrow '%s' (%s) cannot cross goroutine boundary: %s", name, kindStr, t.what)
			st.report(t.pos, BorrowEscape, msg)
			return true
		}
	}

	// 4. Moving a local borrow via cap.Move, passing to an owned (iso) parameter, or publishing via a capability contract
	if _, isParam := t.v.(*ssa.Parameter); !isParam || isCapContractTransferWhat(t.what) {
		if t.what == "moved by cap.Move" || strings.HasPrefix(t.what, "passed to owned parameter ") || isCapContractTransferWhat(t.what) {
			if vr, name, kindStr := st.identifyBorrow(g, t); vr != nil {
				msg := fmt.Sprintf("stack-scoped borrow '%s' (%s) cannot cross goroutine boundary: cannot be %s", name, kindStr, t.what)
				st.report(t.pos, BorrowEscape, msg)
				return true
			}
		}
	}
	if strings.Contains(t.what, ", which passes it to a goroutine") {
		if vr, name, kindStr := st.borrowFromVal(t.v); vr != nil {
			msg := fmt.Sprintf("stack-scoped borrow '%s' (%s) cannot cross goroutine boundary: %s", name, kindStr, t.what)
			st.report(t.pos, BorrowEscape, msg)
			return true
		}
	}

	return false
}

// varAtPos returns the variable of set declared at pos, the one with the smallest name if several
// are, so a map walk cannot choose between them.
func varAtPos(set map[*types.Var]bool, pos token.Pos) *types.Var {
	var best *types.Var
	for v := range set {
		if v.Pos().IsValid() && v.Pos() == pos && (best == nil || v.Name() < best.Name()) {
			best = v
		}
	}
	return best
}

func (st *state) borrowKind(v *types.Var) (string, bool) {
	if v == nil {
		return "", false
	}
	if st.ix.IsMub(v) {
		return `\mub`, true
	}
	if st.ix.IsRob(v) {
		return `\rob`, true
	}
	return "", false
}

func (st *state) borrowVarFromIdent(id *ast.Ident) *types.Var {
	if id == nil {
		return nil
	}
	var vr *types.Var
	if v, ok := st.pass.TypesInfo.Uses[id].(*types.Var); ok {
		vr = v
	} else if v, ok := st.pass.TypesInfo.Defs[id].(*types.Var); ok {
		vr = v
	}
	if vr != nil {
		if _, isB := st.borrowKind(vr); isB {
			return vr
		}
	}
	return nil
}

// borrowFromExprInSyntax finds the borrow expr carries: a borrow variable at its root, one a
// variable at its root was assigned from (looked up in syntax), or one passed to a call that hands
// a parameter back. resolved holds the variables whose assignments have been looked at; nil starts
// a search. Each variable is looked at once, which is what ends the search; it used to end five
// steps from where it started, and a borrow further back than that was not found.
func (st *state) borrowFromExprInSyntax(expr ast.Expr, syntax ast.Node, resolved map[*types.Var]bool) (*types.Var, string, string) {
	if expr == nil {
		return nil, "", ""
	}
	if resolved == nil {
		resolved = map[*types.Var]bool{}
	}
	if id := selectedIdent(expr); id != nil {
		if vr := st.borrowVarFromIdent(id); vr != nil {
			if kStr, isB := st.borrowKind(vr); isB {
				return vr, vr.Name(), kStr
			}
		}
		if syntax != nil {
			var vr *types.Var
			if v, ok := st.pass.TypesInfo.Uses[id].(*types.Var); ok {
				vr = v
			} else if v, ok := st.pass.TypesInfo.Defs[id].(*types.Var); ok {
				vr = v
			}
			if vr != nil {
				if bVr, bName, kStr := st.resolveBorrowVarInSyntax(vr, syntax, resolved); bVr != nil {
					return bVr, bName, kStr
				}
			}
		}
	}
	unwrapped := ast.Unparen(expr)
	if call, ok := unwrapped.(*ast.CallExpr); ok && len(call.Args) > 0 {
		if k := st.ix.BorrowAt(call.Pos()); k != annot.BorrowNone {
			kStr := `\rob`
			if k == annot.BorrowMut {
				kStr = `\mub`
			}
			arg := ast.Unparen(call.Args[0])
			if ue, ok := arg.(*ast.UnaryExpr); ok && ue.Op == token.AND {
				arg = ast.Unparen(ue.X)
			}
			if id := selectedIdent(arg); id != nil {
				if v, ok := st.pass.TypesInfo.Uses[id].(*types.Var); ok && v != nil {
					return v, id.Name, kStr
				}
				if v, ok := st.pass.TypesInfo.Defs[id].(*types.Var); ok && v != nil {
					return v, id.Name, kStr
				}
			}
		}
		if funId, ok := ast.Unparen(call.Fun).(*ast.Ident); ok {
			if fnObj, ok := st.pass.TypesInfo.Uses[funId].(*types.Func); ok && st.ssa != nil && st.ssa.Pkg != nil && st.ssa.Pkg.Prog != nil {
				if callee := st.ssa.Pkg.Prog.FuncValue(fnObj); callee != nil && len(callee.Blocks) > 0 {
					for _, b := range callee.Blocks {
						for _, ins := range b.Instrs {
							if ret, ok := ins.(*ssa.Return); ok && len(ret.Results) == 1 {
								if pi := paramRootIndex(ret.Results[0], callee); pi >= 0 && pi < len(call.Args) {
									if bVr, bName, kStr := st.borrowFromExprInSyntax(call.Args[pi], syntax, resolved); bVr != nil {
										return bVr, bName, kStr
									}
								}
							}
						}
					}
				}
			}
		}
	}
	return nil, "", ""
}

func (st *state) varAssignsInSyntax(syntax ast.Node) map[*types.Var][]ast.Expr {
	if m, ok := st.varAssigns[syntax]; ok {
		return m
	}
	m := map[*types.Var][]ast.Expr{}
	ast.Inspect(syntax, func(n ast.Node) bool {
		switch stmt := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range stmt.Lhs {
				if i >= len(stmt.Rhs) {
					break
				}
				if lid, ok := ast.Unparen(lhs).(*ast.Ident); ok {
					var lv *types.Var
					if v, ok := st.pass.TypesInfo.Defs[lid].(*types.Var); ok {
						lv = v
					} else if v, ok := st.pass.TypesInfo.Uses[lid].(*types.Var); ok {
						lv = v
					}
					if lv != nil {
						m[lv] = append(m[lv], stmt.Rhs[i])
					}
				}
			}
		case *ast.ValueSpec:
			for i, nameId := range stmt.Names {
				if i >= len(stmt.Values) {
					break
				}
				if lv, ok := st.pass.TypesInfo.Defs[nameId].(*types.Var); ok && lv != nil {
					m[lv] = append(m[lv], stmt.Values[i])
				}
			}
		}
		return true
	})
	if st.varAssigns == nil {
		st.varAssigns = map[ast.Node]map[*types.Var][]ast.Expr{}
	}
	st.varAssigns[syntax] = m
	return m
}

func (st *state) resolveBorrowVarInSyntax(vr *types.Var, syntax ast.Node, resolved map[*types.Var]bool) (*types.Var, string, string) {
	if vr == nil {
		return nil, "", ""
	}
	if kStr, isB := st.borrowKind(vr); isB {
		return vr, vr.Name(), kStr
	}
	if syntax == nil || resolved[vr] {
		return nil, "", ""
	}
	resolved[vr] = true
	for _, rhs := range st.varAssignsInSyntax(syntax)[vr] {
		if bVr, bName, kStr := st.borrowFromExprInSyntax(rhs, syntax, resolved); bVr != nil {
			return bVr, bName, kStr
		}
	}
	return nil, "", ""
}

func (st *state) extractBorrowFromSendInSyntax(snd *ast.SendStmt, syntax ast.Node) (*types.Var, string, string) {
	if snd == nil {
		return nil, "", ""
	}
	return st.borrowFromExprInSyntax(snd.Value, syntax, nil)
}

func (st *state) borrowFromVal(v ssa.Value) (*types.Var, string, string) {
	return st.borrowFromValSeen(v, map[ssa.Value]bool{})
}

func (st *state) borrowFromValSeen(v ssa.Value, seen map[ssa.Value]bool) (*types.Var, string, string) {
	// Each step goes to a value of this function not seen before (a call is answered from the
	// parameter its callee hands back, not walked into), so the walk ends without a budget.
	for v != nil && !seen[v] {
		seen[v] = true
		switch x := v.(type) {
		case *ssa.Parameter:
			if vr, ok := x.Object().(*types.Var); ok {
				if kStr, isB := st.borrowKind(vr); isB {
					return vr, vr.Name(), kStr
				}
			}
			return nil, "", ""
		case *ssa.Phi:
			for _, e := range x.Edges {
				if vr, name, kStr := st.borrowFromValSeen(e, seen); vr != nil {
					return vr, name, kStr
				}
			}
			return nil, "", ""
		case *ssa.Alloc:
			if mv := varAtPos(st.ix.MubVars, x.Pos()); mv != nil {
				return mv, mv.Name(), `\mub`
			}
			if rv := varAtPos(st.ix.RobVars, x.Pos()); rv != nil {
				return rv, rv.Name(), `\rob`
			}
			if refs := x.Referrers(); refs != nil {
				for _, ref := range *refs {
					if store, ok := ref.(*ssa.Store); ok && store.Addr == x {
						if vr, name, kStr := st.borrowFromValSeen(store.Val, seen); vr != nil {
							return vr, name, kStr
						}
					}
				}
			}
			return nil, "", ""
		case *ssa.Call:
			if callee := x.Call.StaticCallee(); callee != nil {
				if bk, ok := capBorrowHelperKind(callee); ok && len(x.Call.Args) > 0 {
					kStr := `\rob`
					if bk == annot.BorrowMut {
						kStr = `\mub`
					}
					if alloc, ok := x.Call.Args[0].(*ssa.Alloc); ok {
						if mv := varAtPos(st.ix.MubVars, x.Pos()); mv != nil {
							return mv, mv.Name(), kStr
						}
						if rv := varAtPos(st.ix.RobVars, x.Pos()); rv != nil {
							return rv, rv.Name(), kStr
						}
						if alloc.Comment != "" {
							dummyVar := types.NewVar(x.Pos(), st.pass.Pkg, alloc.Comment, x.Type())
							return dummyVar, alloc.Comment, kStr
						}
					}
				} else if len(callee.Blocks) > 0 {
					for _, b := range callee.Blocks {
						for _, ins := range b.Instrs {
							if ret, ok := ins.(*ssa.Return); ok && len(ret.Results) == 1 {
								if pi := paramRootIndex(ret.Results[0], callee); pi >= 0 && pi < len(x.Call.Args) {
									if vr, name, kStr := st.borrowFromValSeen(x.Call.Args[pi], seen); vr != nil {
										return vr, name, kStr
									}
								}
							}
						}
					}
				}
			}
			return nil, "", ""
		case *ssa.ChangeType:
			v = x.X
		case *ssa.Convert:
			v = x.X
		case *ssa.MakeInterface:
			v = x.X
		case *ssa.FieldAddr:
			v = x.X
		case *ssa.IndexAddr:
			v = x.X
		case *ssa.Slice:
			v = x.X
		case *ssa.UnOp:
			if x.Op == token.MUL {
				v = x.X
			} else {
				v = nil
			}
		default:
			v = nil
		}
	}
	return nil, "", ""
}

type indexedSend struct {
	seq int
	snd *ast.SendStmt
}

type indexedCall struct {
	seq  int
	call *ast.CallExpr
}

// funcASTIndex indexes a function's transfer-relevant AST nodes once in AST pre-order so
// identifyBorrow and identifyCapturedBorrowsSpawn avoid rescanning the entire function syntax.
type funcASTIndex struct {
	selectsByLine  map[int]*ast.SelectStmt
	sendsByLine    map[int]indexedSend
	sendsByPos     map[token.Pos]indexedSend
	gosByLine      map[int]*ast.GoStmt
	allGosByLine   map[int][]*ast.GoStmt
	callsByLine    map[int]indexedCall
	callsByPos     map[token.Pos]indexedCall
	allCallsByLine map[int][]*ast.CallExpr
}

func (st *state) ensureASTIndex(g *graph, syntax ast.Node) *funcASTIndex {
	if g.astIdx != nil {
		return g.astIdx
	}
	idx := &funcASTIndex{
		selectsByLine:  map[int]*ast.SelectStmt{},
		sendsByLine:    map[int]indexedSend{},
		sendsByPos:     map[token.Pos]indexedSend{},
		gosByLine:      map[int]*ast.GoStmt{},
		allGosByLine:   map[int][]*ast.GoStmt{},
		callsByLine:    map[int]indexedCall{},
		callsByPos:     map[token.Pos]indexedCall{},
		allCallsByLine: map[int][]*ast.CallExpr{},
	}
	seq := 0
	ast.Inspect(syntax, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		seq++
		switch x := n.(type) {
		case *ast.SelectStmt:
			line := st.pass.Fset.Position(x.Pos()).Line
			if _, exists := idx.selectsByLine[line]; !exists {
				idx.selectsByLine[line] = x
			}
		case *ast.SendStmt:
			entry := indexedSend{seq: seq, snd: x}
			posLine := st.pass.Fset.Position(x.Pos()).Line
			if _, exists := idx.sendsByLine[posLine]; !exists {
				idx.sendsByLine[posLine] = entry
			}
			arrowLine := st.pass.Fset.Position(x.Arrow).Line
			if _, exists := idx.sendsByLine[arrowLine]; !exists {
				idx.sendsByLine[arrowLine] = entry
			}
			if x.Arrow.IsValid() {
				if _, exists := idx.sendsByPos[x.Arrow]; !exists {
					idx.sendsByPos[x.Arrow] = entry
				}
			}
			if x.Pos().IsValid() {
				if _, exists := idx.sendsByPos[x.Pos()]; !exists {
					idx.sendsByPos[x.Pos()] = entry
				}
			}
		case *ast.GoStmt:
			line := st.pass.Fset.Position(x.Pos()).Line
			if _, exists := idx.gosByLine[line]; !exists {
				idx.gosByLine[line] = x
			}
			idx.allGosByLine[line] = append(idx.allGosByLine[line], x)
		case *ast.CallExpr:
			line := st.pass.Fset.Position(x.Pos()).Line
			idx.allCallsByLine[line] = append(idx.allCallsByLine[line], x)
			if st.ix.BorrowAt(x.Pos()) == annot.BorrowNone {
				entry := indexedCall{seq: seq, call: x}
				if _, exists := idx.callsByLine[line]; !exists {
					idx.callsByLine[line] = entry
				}
				if x.Lparen.IsValid() {
					if _, exists := idx.callsByPos[x.Lparen]; !exists {
						idx.callsByPos[x.Lparen] = entry
					}
				}
				if x.Pos().IsValid() {
					if _, exists := idx.callsByPos[x.Pos()]; !exists {
						idx.callsByPos[x.Pos()] = entry
					}
				}
			}
		}
		return true
	})
	g.astIdx = idx
	return idx
}

func (st *state) identifyBorrow(g *graph, t transfer) (*types.Var, string, string) {
	syntax := g.fn.Syntax()
	if syntax == nil {
		return st.borrowFromVal(t.v)
	}
	targetLine := st.pass.Fset.Position(t.pos).Line
	astIdx := st.ensureASTIndex(g, syntax)

	// 1. Select statement send: select { case ch <- x: ... }
	if _, ok := t.instr.(*ssa.Select); ok {
		var matchedSend *ast.SendStmt
		if sel := astIdx.selectsByLine[targetLine]; sel != nil && sel.Body != nil {
			stateIdx := 0
			for _, stmt := range sel.Body.List {
				cc, ok := stmt.(*ast.CommClause)
				if !ok || cc.Comm == nil {
					// default: clause
					continue
				}
				snd, ok := cc.Comm.(*ast.SendStmt)
				if !ok {
					// receive clause
					stateIdx++
					continue
				}
				matched := false
				if t.opPos.IsValid() && snd.Arrow == t.opPos {
					matched = true
				} else if t.index >= 0 && stateIdx == t.index {
					matched = true
				}
				if matched {
					matchedSend = snd
					break
				}
				stateIdx++
			}
		}

		if matchedSend != nil {
			if vr, name, kStr := st.extractBorrowFromSendInSyntax(matchedSend, syntax); vr != nil {
				return vr, name, kStr
			}
		}
		return st.borrowFromVal(t.v)
	}

	// 2. Direct channel send statement: ch <- x
	if _, ok := t.instr.(*ssa.Send); ok {
		var best indexedSend
		if e, ok := astIdx.sendsByLine[targetLine]; ok {
			best = e
		}
		if t.opPos.IsValid() {
			if e, ok := astIdx.sendsByPos[t.opPos]; ok && (best.snd == nil || e.seq < best.seq) {
				best = e
			}
		}
		if best.snd != nil {
			if vr, name, kStr := st.extractBorrowFromSendInSyntax(best.snd, syntax); vr != nil {
				return vr, name, kStr
			}
		}
		return st.borrowFromVal(t.v)
	}

	// 3. Goroutine spawn: go fn(args...)
	if goIns, ok := t.instr.(*ssa.Go); ok {
		targetGo := astIdx.gosByLine[targetLine]

		if targetGo != nil && targetGo.Call != nil {
			if t.what == "passed to a goroutine" {
				var targetArg ast.Expr
				cc := goIns.Common()
				if cc.IsInvoke() {
					if t.index >= 0 && t.index < len(targetGo.Call.Args) {
						targetArg = targetGo.Call.Args[t.index]
					}
				} else {
					if sel, ok := ast.Unparen(targetGo.Call.Fun).(*ast.SelectorExpr); ok && (cc.Method != nil || len(cc.Args) == len(targetGo.Call.Args)+1) {
						if t.index == 0 {
							targetArg = sel.X
						} else if t.index > 0 && t.index-1 < len(targetGo.Call.Args) {
							targetArg = targetGo.Call.Args[t.index-1]
						}
					} else {
						if t.index >= 0 && t.index < len(targetGo.Call.Args) {
							targetArg = targetGo.Call.Args[t.index]
						}
					}
				}
				if targetArg != nil {
					if vr, name, kStr := st.borrowFromExprInSyntax(targetArg, syntax, nil); vr != nil {
						return vr, name, kStr
					}
				}
				return st.borrowFromVal(t.v)
			} else if t.what == "receiver of a method started as a goroutine" {
				if sel, ok := ast.Unparen(targetGo.Call.Fun).(*ast.SelectorExpr); ok {
					if vr, name, kStr := st.borrowFromExprInSyntax(sel.X, syntax, nil); vr != nil {
						return vr, name, kStr
					}
				}
				return st.borrowFromVal(t.v)
			} else if t.what == "started as a goroutine" {
				if vr, name, kStr := st.borrowFromExprInSyntax(targetGo.Call.Fun, syntax, nil); vr != nil {
					return vr, name, kStr
				}
				return st.borrowFromVal(t.v)
			}
		}
	}

	// 4. Function/method call (cap.Move or owned //gosree:iso / cap.Iso parameter)
	if callIns, ok := t.instr.(*ssa.Call); ok {
		var best indexedCall
		if e, ok := astIdx.callsByLine[targetLine]; ok {
			best = e
		}
		if t.pos.IsValid() {
			if e, ok := astIdx.callsByPos[t.pos]; ok && (best.call == nil || e.seq < best.seq) {
				best = e
			}
		}
		targetCall := best.call
		if targetCall != nil {
			var targetArg ast.Expr
			cc := callIns.Common()
			if !cc.IsInvoke() {
				if sel, ok := ast.Unparen(targetCall.Fun).(*ast.SelectorExpr); ok && (cc.Method != nil || len(cc.Args) == len(targetCall.Args)+1) {
					if t.index == 0 {
						targetArg = sel.X
					} else if t.index > 0 && t.index-1 < len(targetCall.Args) {
						targetArg = targetCall.Args[t.index-1]
					}
				} else if t.index >= 0 && t.index < len(targetCall.Args) {
					targetArg = targetCall.Args[t.index]
				}
			} else if t.index >= 0 && t.index < len(targetCall.Args) {
				targetArg = targetCall.Args[t.index]
			}
			if targetArg != nil {
				if vr, name, kStr := st.borrowFromExprInSyntax(targetArg, syntax, nil); vr != nil {
					return vr, name, kStr
				}
			}
		}
	}

	return st.borrowFromVal(t.v)
}

type capturedBorrow struct {
	vr      *types.Var
	name    string
	kindStr string
}

// litKey identifies one findBorrowsInLitInSyntax search from the top.
type litKey struct {
	fl    *ast.FuncLit
	outer ast.Node
}

// closureBindings maps each variable of the function syntax to the function literals assigned to
// it (`f := func(){...}`, `f = func(){...}`, `var f = func(){...}`), in source order. Variables
// are identified by their *types.Var, so a shadowing variable of the same name and a struct field
// selector are different keys. The syntax is walked once and the result memoised.
func (st *state) closureBindings(syntax ast.Node) map[*types.Var][]*ast.FuncLit {
	if m, ok := st.litBindings[syntax]; ok {
		return m
	}
	m := map[*types.Var][]*ast.FuncLit{}
	bind := func(id *ast.Ident, rhs ast.Expr) {
		fl, ok := ast.Unparen(rhs).(*ast.FuncLit)
		if !ok {
			return
		}
		if v, ok := st.pass.TypesInfo.ObjectOf(id).(*types.Var); ok && v != nil && !v.IsField() {
			m[v] = append(m[v], fl)
		}
	}
	ast.Inspect(syntax, func(n ast.Node) bool {
		switch stmt := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range stmt.Lhs {
				if id, ok := ast.Unparen(lhs).(*ast.Ident); ok && i < len(stmt.Rhs) {
					bind(id, stmt.Rhs[i])
				}
			}
		case *ast.ValueSpec:
			for i, name := range stmt.Names {
				if i < len(stmt.Values) {
					bind(name, stmt.Values[i])
				}
			}
		}
		return true
	})
	if st.litBindings == nil {
		st.litBindings = map[ast.Node]map[*types.Var][]*ast.FuncLit{}
	}
	st.litBindings[syntax] = m
	return m
}

// findBorrowsInLitInSyntax lists the borrows fl captures, and those captured by the function
// literals bound to the variables it uses (looked up in outerSyntax), to any depth. visited holds
// the literals already listed; nil starts a search. Each literal is listed once, which is what ends
// the search; it used to end five literals deep, and what a deeper one captures was left out.
// A search from the top is memoised. A call inside a search is not: what it lists depends on
// what the search has listed already.
func (st *state) findBorrowsInLitInSyntax(fl *ast.FuncLit, outerSyntax ast.Node, visited map[*ast.FuncLit]bool) []capturedBorrow {
	if fl == nil || fl.Body == nil || visited[fl] {
		return nil
	}
	top := visited == nil
	key := litKey{fl: fl, outer: outerSyntax}
	if top {
		if res, ok := st.litBorrows[key]; ok {
			return res
		}
		visited = map[*ast.FuncLit]bool{}
	}
	visited[fl] = true
	var res []capturedBorrow
	seen := map[*types.Var]bool{}
	ast.Inspect(fl.Body, func(inner ast.Node) bool {
		id, ok := inner.(*ast.Ident)
		if !ok {
			return true
		}
		vr, ok := st.pass.TypesInfo.Uses[id].(*types.Var)
		if !ok || vr == nil {
			return true
		}
		// Variable must be defined outside the closure
		if vr.Pos() < fl.Pos() || vr.Pos() > fl.End() {
			if kStr, isB := st.borrowKind(vr); isB {
				if !seen[vr] {
					seen[vr] = true
					res = append(res, capturedBorrow{vr: vr, name: vr.Name(), kindStr: kStr})
				}
			} else if outerSyntax != nil {
				// vr is bound to a FuncLit in outerSyntax (nested closure capture)
				for _, innerFl := range st.closureBindings(outerSyntax)[vr] {
					if innerFl == fl {
						continue
					}
					for _, b := range st.findBorrowsInLitInSyntax(innerFl, outerSyntax, visited) {
						if !seen[b.vr] {
							seen[b.vr] = true
							res = append(res, b)
						}
					}
				}
			}
		}
		return true
	})
	sort.Slice(res, func(i, j int) bool {
		return res[i].vr.Pos() < res[j].vr.Pos()
	})
	if top {
		if st.litBorrows == nil {
			st.litBorrows = map[litKey][]capturedBorrow{}
		}
		st.litBorrows[key] = res
	}
	return res
}

func (st *state) identifyCapturedBorrowsSpawn(g *graph, sp spawnSite) []capturedBorrow {
	syntax := g.fn.Syntax()
	if syntax == nil || sp.ins == nil {
		return nil
	}
	targetLine := st.pass.Fset.Position(sp.ins.Pos()).Line

	var foundBorrows []capturedBorrow
	seen := map[*types.Var]bool{}
	addBorrows := func(borrows []capturedBorrow) {
		for _, b := range borrows {
			if !seen[b.vr] {
				seen[b.vr] = true
				foundBorrows = append(foundBorrows, b)
			}
		}
	}

	// 1. Try SSA borrow propagation over closure bindings and the alias graph. This handles
	// direct captures, nested closures, struct tuples holding borrows, and bound method values.
	addBorrows(st.borrowsInClosureValue(g, sp.fn))
	if len(foundBorrows) > 0 {
		sort.Slice(foundBorrows, func(i, j int) bool {
			return foundBorrows[i].vr.Pos() < foundBorrows[j].vr.Pos()
		})
		return foundBorrows
	}

	// 2. Try AST-backed FuncLit resolution for any closure candidate not caught by SSA bindings.
	for _, mc := range closureCandidates(sp.fn) {
		if fn, ok := mc.Fn.(*ssa.Function); ok && fn != nil {
			if fl, ok := fn.Syntax().(*ast.FuncLit); ok {
				addBorrows(st.findBorrowsInLitInSyntax(fl, syntax, nil))
			}
		}
	}
	if len(foundBorrows) > 0 {
		sort.Slice(foundBorrows, func(i, j int) bool {
			return foundBorrows[i].vr.Pos() < foundBorrows[j].vr.Pos()
		})
		return foundBorrows
	}

	// 2. Try indexed AST lookup at targetLine
	astIdx := st.ensureASTIndex(g, syntax)
	for _, node := range astIdx.allGosByLine[targetLine] {
		// Case 2a: Direct FuncLit (go func() { ... }())
		if fl, ok := ast.Unparen(node.Call.Fun).(*ast.FuncLit); ok {
			if borrows := st.findBorrowsInLitInSyntax(fl, syntax, nil); len(borrows) > 0 {
				addBorrows(borrows)
				continue
			}
		}
		// Case 2b: Variable-bound closure (go fn())
		if id, ok := ast.Unparen(node.Call.Fun).(*ast.Ident); ok {
			if v, ok := st.pass.TypesInfo.ObjectOf(id).(*types.Var); ok {
				// Every closure the variable may hold: the goroutine runs whichever it holds then.
				for _, fl := range st.closureBindings(syntax)[v] {
					if borrows := st.findBorrowsInLitInSyntax(fl, syntax, nil); len(borrows) > 0 {
						addBorrows(borrows)
					}
				}
			}
		}
	}
	for _, node := range astIdx.allCallsByLine[targetLine] {
		for _, arg := range node.Args {
			if fl, ok := ast.Unparen(arg).(*ast.FuncLit); ok {
				if borrows := st.findBorrowsInLitInSyntax(fl, syntax, nil); len(borrows) > 0 {
					addBorrows(borrows)
				}
			}
		}
	}

	if len(foundBorrows) > 0 {
		sort.Slice(foundBorrows, func(i, j int) bool {
			return foundBorrows[i].vr.Pos() < foundBorrows[j].vr.Pos()
		})
	}
	return foundBorrows
}

// borrowsInClosureValue propagates stack-scoped borrows through SSA closure bindings and the
// function's alias graph, covering direct captures, nested closures, struct tuples, and bound
// method values.
func (st *state) borrowsInClosureValue(g *graph, v ssa.Value) []capturedBorrow {
	if g == nil || v == nil || !st.mayBorrow() {
		return nil
	}
	var out []capturedBorrow
	seenVar := map[*types.Var]bool{}
	seenMC := map[*ssa.MakeClosure]bool{}
	add := func(vr *types.Var, name, kindStr string) {
		if vr == nil || seenVar[vr] {
			return
		}
		seenVar[vr] = true
		out = append(out, capturedBorrow{vr: vr, name: name, kindStr: kindStr})
	}
	var walk func(val ssa.Value)
	walk = func(val ssa.Value) {
		for _, mc := range closureCandidates(val) {
			if seenMC[mc] {
				continue
			}
			seenMC[mc] = true
			for _, b := range mc.Bindings {
				if vr, name, kindStr := st.borrowFromVal(b); vr != nil {
					add(vr, name, kindStr)
				}
				if bn := g.val(b); bn != nil {
					reg := g.region(bn)
					for rv, rn := range g.alias.Nodes() {
						if rn == nil || !reg[rn.Find()] {
							continue
						}
						switch x := rv.(type) {
						case *ssa.Parameter:
							if vr, ok := x.Object().(*types.Var); ok {
								if kStr, isB := st.borrowKind(vr); isB {
									add(vr, vr.Name(), kStr)
								}
							}
						case *ssa.Alloc:
							if mv := varAtPos(st.ix.MubVars, x.Pos()); mv != nil {
								add(mv, mv.Name(), `\mub`)
							} else if rv := varAtPos(st.ix.RobVars, x.Pos()); rv != nil {
								add(rv, rv.Name(), `\rob`)
							}
						case *ssa.MakeClosure:
							walk(x)
						}
					}
				}
				walk(b)
			}
		}
	}
	walk(v)
	sort.Slice(out, func(i, j int) bool {
		return out[i].vr.Pos() < out[j].vr.Pos()
	})
	return out
}

// mayBorrow reports whether the package marks a borrow anywhere, or can call a function of package cap that makes one.
func (st *state) mayBorrow() bool {
	return len(st.ix.MubVars)+len(st.ix.RobVars) > 0 ||
		slices.ContainsFunc(st.pass.Pkg.Imports(), func(p *types.Package) bool { return p.Path() == annot.CapPkgPath })
}

type borrowCallKey struct {
	ins    ssa.Instruction
	argIdx int
}

// checkBorrowCalls reports CAP003 when a stack-scoped borrow is passed to a callee parameter
// whose summary indicates the callee transfers that parameter across a goroutine boundary
// (transferMove or transferCrosses), such as unannotated spawning helpers and generic spawning helpers.
func (st *state) checkBorrowCalls(g *graph, alreadyReported map[borrowCallKey]bool) {
	if g == nil || g.fn == nil {
		return
	}
	type callTransferKey struct {
		ins ssa.Instruction
		v   ssa.Value
	}
	transferred := make(map[callTransferKey]bool, len(g.transfers))
	for _, t := range g.transfers {
		transferred[callTransferKey{t.instr, t.v}] = true
	}
	checkArg := func(callIns *ssa.Call, sum *summary, paramIdx, argIdx int, arg ssa.Value, calleeDesc string) {
		if alreadyReported[borrowCallKey{ins: callIns, argIdx: argIdx}] {
			return
		}
		if sum == nil || sum.pessimistic || !sum.crosses(paramIdx) || sum.isIso(paramIdx) || sum.spawns(paramIdx) {
			return
		}
		if vr, name, kindStr := st.borrowFromVal(arg); vr != nil {
			msg := fmt.Sprintf("stack-scoped borrow '%s' (%s) cannot cross goroutine boundary: passed to %s, which starts a goroutine with it", name, kindStr, calleeDesc)
			st.report(posOf(callIns, callIns), BorrowEscape, msg)
			return
		}
		if !transferred[callTransferKey{callIns, arg}] && len(closureCandidates(arg)) > 0 {
			for _, b := range st.borrowsInClosureValue(g, arg) {
				msg := fmt.Sprintf("stack-scoped borrow '%s' (%s) cannot cross goroutine boundary: passed to %s, which starts a goroutine with it", b.name, b.kindStr, calleeDesc)
				st.report(posOf(callIns, callIns), BorrowEscape, msg)
			}
		}
	}
	for _, fn := range g.funcs() {
		for _, blk := range fn.Blocks {
			for _, ins := range blk.Instrs {
				callIns, ok := ins.(*ssa.Call)
				if !ok {
					continue
				}
				cc := callIns.Common()
				if cc.IsInvoke() {
					targets, _, _, _ := st.interfaceCallTargets(fn, cc)
					for _, mFn := range targets {
						sum := st.summary(mFn)
						for i, a := range cc.Args {
							checkArg(callIns, sum, i+1, i, a, calleeName(mFn))
						}
					}
					continue
				}
				if _, isBuiltin := cc.Value.(*ssa.Builtin); isBuiltin {
					continue
				}
				if callee := cc.StaticCallee(); callee != nil {
					sum := st.summary(callee)
					for i, a := range cc.Args {
						checkArg(callIns, sum, i, i, a, calleeName(callee))
					}
					continue
				}
				if targets, all := st.calledFunctions(fn, cc.Value); all {
					for _, t := range targets {
						sum := st.summary(t.fn)
						for i, a := range cc.Args {
							checkArg(callIns, sum, i, i, a, calleeName(t.fn))
						}
					}
				} else if gf, gv := st.globalFuncFact(cc.Value); gf != nil {
					sum := &summary{
						transferParam: transferKindsFromFact(gf.Summary),
						pessimistic:   gf.Summary.Unknown,
					}
					for i, a := range cc.Args {
						checkArg(callIns, sum, i, i, a, gv.Name())
					}
				}
			}
		}
	}
}

func selectedIdent(e ast.Expr) *ast.Ident {
	for e != nil {
		switch x := ast.Unparen(e).(type) {
		case *ast.Ident:
			return x
		case *ast.StarExpr:
			e = x.X
		case *ast.UnaryExpr:
			e = x.X
		case *ast.SelectorExpr:
			return x.Sel
		default:
			return nil
		}
	}
	return nil
}
