package errcheck

import (
	"cmp"
	"go/ast"
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/gusseterr"
)

// A closure and the function that creates it are lowered separately, so a write in one and the
// Close in the other never meet on one written flag. For a closure the enclosing function runs at
// exactly one call that runs on every path to a return, and whose value goes nowhere else (the
// conditions of closureCallFor, shared with the closure pair plan), running the closure there is
// the same as running its body in place. The enclosing function then replays, at that call, what
// the body does to the variables it captures:
//
//   - a write through a captured variable marks the variable written;
//   - a discarded Close of a captured variable, deferred or not, closes it. A Close the body defers
//     runs when the body returns, which from the creator is the call, not the creator's exit.
//
// A closure that is not tracked is replayed in no way, so it behaves exactly as without this file:
// replay adds a report only on a shape it tracks and never removes one. Two kinds of captured
// variable are left alone for the same reason. One the closure stores to or leaks (reassigned,
// address taken or stored) may hold another resource after the body than before it. One the closure
// itself writes keeps its Close in the closure's own flow, which already judges it with the write
// in view; replaying the Close too would report that site twice (once as a Close, once as a
// deferred Close) and would answer for a Close that may come before the write.

// closureFx is what one tracked closure does to the variables it captures, by free-variable index.
type closureFx struct {
	writes     []int         // variables the body (or a tracked closure inside it) writes through
	closes     []fxClose     // discarded Closes of variables the body does not write
	unstable   []int         // variables the body stores to or leaks; never replayed, but passed outward
	pathWrites []fxPathWrite // field/deref paths rooted at a FreeVar that the body writes through
	pathCloses []fxPathClose // field/deref paths rooted at a FreeVar that the body closes
	pathKills  []fxPathKill  // field/deref paths rooted at a FreeVar that the body kills (stores to)
}

type fxClose struct {
	idx  int
	site closeCallAST
}

type fxPathWrite struct {
	fvIdx     int
	steps     []pathStep
	finalType types.Type
}

type fxPathClose struct {
	fvIdx     int
	steps     []pathStep
	finalType types.Type
	site      closeCallAST
}

type fxPathKill struct {
	fvIdx int
	steps []pathStep
}

// closureEffectsAt returns the effects to replay at call, when call is the one dominating call of a
// tracked closure, and nil otherwise.
func (b *packageBuilder) closureEffectsAt(call *ssa.Call) *closureFx {
	mc, ok := call.Call.Value.(*ssa.MakeClosure)
	if !ok || call.Call.IsInvoke() {
		return nil
	}
	fn, ok := mc.Fn.(*ssa.Function)
	if !ok {
		return nil
	}
	if cc := b.closureCallFor(fn); cc == nil || !cc.dominates || cc.call != call {
		return nil
	}
	if closureDepth(fn) > maxReplayDepth {
		return nil
	}
	return b.closureFxFor(fn)
}

// maxReplayDepth is the deepest closure nesting the replay follows: a closure written directly in
// a declared function is at depth 1, one in that closure at depth 2. A closure deeper than this is
// not replayed, so it behaves as before ft-fe6e and its creator never sees its effects.
//
// The bound exists because the cost is not linear in the depth. A closure at depth i names every
// captured variable the closures inside it use, so with one variable per layer the layers carry
// d, d-1, ... 1 names, and a summary lists the variables written below it: the work is the size of
// those lists, d(d+1)/2 entries for d layers (1,617 plan-work units at depth 25 and 65,492 at depth
// 200 when every variable is closed, against 494 and 3,994 without the replay). Under the cap that
// stays quadratic in the depth, which is at most maxReplayDepth layers each naming at most the
// variables of the function, so the work is bounded by the cap times the captured-variable lists
// and is linear in the size of the input. 16 is three times the deepest nesting of function
// literals in this repository, its fixtures and the Go standard library (5, measured with a parser
// walk over all three), and a power of two.
const maxReplayDepth = 16

// closureDepth is the number of functions enclosing fn, counted up to maxReplayDepth+1: it stops
// there, since only whether fn is past the cap is asked.
func closureDepth(fn *ssa.Function) int {
	n := 0
	for p := fn.Parent(); p != nil && n <= maxReplayDepth; p = p.Parent() {
		n++
	}
	return n
}

// closureFxFor summarises closure fn once. Each closure is scanned once and a closure nested in it
// contributes its own memoized summary, so the work is the size of the bodies plus the captured
// variables they name, not the nesting depth times either.
func (b *packageBuilder) closureFxFor(fn *ssa.Function) *closureFx {
	if fx, ok := b.closureFxs[fn]; ok {
		return fx
	}
	fx := b.buildClosureFx(fn)
	b.closureFxs[fn] = fx
	return fx
}

// closedNameSet is the names of the variables the package calls Close on. A captured variable that
// no code closes by name cannot take part in a report, so the summary skips it (a superset: two
// variables sharing a name only cost work).
func rootIdentName(e ast.Expr) string {
	for {
		switch x := e.(type) {
		case *ast.Ident:
			return x.Name
		case *ast.SelectorExpr:
			e = x.X
		case *ast.StarExpr:
			e = x.X
		case *ast.ParenExpr:
			e = x.X
		default:
			return ""
		}
	}
}

func (b *packageBuilder) closedNameSet() map[string]bool {
	if b.closedNames != nil {
		return b.closedNames
	}
	b.closedNames = make(map[string]bool)
	for _, f := range b.pass.Files {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) != 0 {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Close" {
				return true
			}
			if name := rootIdentName(sel.X); name != "" {
				b.closedNames[name] = true
			}
			return true
		})
	}
	return b.closedNames
}

// astInfoOf returns the AST facts of fn, scanning it once even when a creator asks before fn is
// lowered; lowering takes the entry out so the facts of a lowered function are not kept.
func (b *packageBuilder) astInfoOf(fn *ssa.Function) *funcASTInfo {
	if ai, ok := b.astInfos[fn]; ok {
		return ai
	}
	ai := scanFuncAST(b.pass, fn.Syntax())
	b.astInfos[fn] = ai
	return ai
}

func (b *packageBuilder) takeASTInfo(fn *ssa.Function) *funcASTInfo {
	if ai, ok := b.astInfos[fn]; ok {
		delete(b.astInfos, fn)
		return ai
	}
	return scanFuncAST(b.pass, fn.Syntax())
}

// loadedFreeVar returns the captured variable v is a load of, as resourceSlot sees a receiver.
func loadedFreeVar(v ssa.Value) *ssa.FreeVar {
	if load, ok := v.(*ssa.UnOp); ok && load.Op == token.MUL {
		if fv, ok := load.X.(*ssa.FreeVar); ok {
			return fv
		}
	}
	return nil
}

func (b *packageBuilder) buildClosureFx(fn *ssa.Function) *closureFx {
	if len(b.closedNameSet()) == 0 {
		return nil
	}
	// rel holds the captured variables some code closes by name. unstable holds those among them the
	// closure stores to or leaks.
	rel := make(map[*ssa.FreeVar]int)
	for i, fv := range fn.FreeVars {
		b.planWork++
		if b.closedNames[fv.Name()] {
			rel[fv] = i
		}
	}
	if len(rel) == 0 {
		return nil
	}
	unstable := make(map[int]bool)
	for fv, i := range rel {
		for _, ref := range liveReferrers(fv) {
			b.planWork++
			switch r := ref.(type) {
			case *ssa.UnOp:
				if r.Op != token.MUL {
					unstable[i] = true
				}
			case *ssa.FieldAddr:
				// Field access on a captured struct by-ref does not reassign the FreeVar itself;
				// stores to its fields are tracked via pathKills below.
			case *ssa.MakeClosure:
			case *ssa.Store:
				if r.Addr == ssa.Value(fv) || r.Val == ssa.Value(fv) {
					unstable[i] = true
				}
			default:
				unstable[i] = true
			}
		}
	}

	// Lightweight path flattener for closure body (no localCells needed for FreeVar roots).
	dummyFL := &funcLowerer{}
	flattenFreeVarPath := func(v ssa.Value) (int, []pathStep, bool) {
		root, steps, ok := dummyFL.flattenVal(v, 0)
		if !ok || len(steps) == 0 {
			return 0, nil, false
		}
		fv, ok := root.(*ssa.FreeVar)
		if !ok {
			return 0, nil, false
		}
		i, ok := rel[fv]
		return i, steps, ok
	}
	flattenFreeVarAddrPath := func(addr ssa.Value) (int, []pathStep, bool) {
		root, steps, ok := dummyFL.flattenAddr(addr, 0)
		if !ok || len(steps) == 0 {
			return 0, nil, false
		}
		fv, ok := root.(*ssa.FreeVar)
		if !ok {
			return 0, nil, false
		}
		i, ok := rel[fv]
		return i, steps, ok
	}

	info := b.astInfoOf(fn)
	var deferRuns []bool
	writes := make(map[int]bool)
	type closeKey struct {
		idx int
		pos token.Pos
	}
	var closes []fxClose
	seenClose := make(map[closeKey]bool)
	addClose := func(idx int, site closeCallAST) {
		if k := (closeKey{idx, site.pos}); !seenClose[k] {
			seenClose[k] = true
			closes = append(closes, fxClose{idx: idx, site: site})
		}
	}
	var pathWrites []fxPathWrite
	var pathCloses []fxPathClose
	var pathKills []fxPathKill
	seenPathWrite := make(map[string]bool)
	seenPathKill := make(map[string]bool)
	pathKilledSig := func(fvIdx int, steps []pathStep) bool {
		for _, pk := range pathKills {
			if pk.fvIdx == fvIdx && isPrefixSteps(pk.steps, steps) {
				return true
			}
		}
		return false
	}
	for bi, blk := range fn.Blocks {
		if blk == fn.Recover {
			continue
		}
		for _, ins := range blk.Instrs {
			b.planWork++
			switch x := ins.(type) {
			case *ssa.Store:
				if fvIdx, steps, ok := flattenFreeVarAddrPath(x.Addr); ok {
					sig := pathStepsSignature(steps)
					k := string(rune(fvIdx)) + "|" + sig
					if !seenPathKill[k] {
						seenPathKill[k] = true
						pathKills = append(pathKills, fxPathKill{fvIdx: fvIdx, steps: steps})
					}
				}
			case *ssa.Call:
				cc := &x.Call
				recv := methodReceiverVal(cc)
				if fv := loadedFreeVar(recv); fv != nil {
					if i, ok := rel[fv]; ok {
						if isWriteMutatingMethod(cc) {
							writes[i] = true
						} else if cl, ok := info.closes[cc.Pos()]; ok && !cl.isDefer && isCloseMethodCall(cc) {
							addClose(i, cl)
						}
					}
				} else if recv != nil {
					if fvIdx, steps, ok := flattenFreeVarPath(recv); ok {
						if isWriteMutatingMethod(cc) {
							k := string(rune(fvIdx)) + "|" + pathStepsSignature(steps)
							if !seenPathWrite[k] {
								seenPathWrite[k] = true
								pathWrites = append(pathWrites, fxPathWrite{fvIdx: fvIdx, steps: steps, finalType: recv.Type()})
							}
						} else if cl, ok := info.closes[cc.Pos()]; ok && !cl.isDefer && isCloseMethodCall(cc) {
							pathCloses = append(pathCloses, fxPathClose{fvIdx: fvIdx, steps: steps, finalType: recv.Type(), site: cl})
						}
					}
				}
				if inner := b.closureEffectsAt(x); inner != nil {
					mc := x.Call.Value.(*ssa.MakeClosure)
					lift := func(k int) (int, bool) {
						b.planWork++
						fv, ok := mc.Bindings[k].(*ssa.FreeVar)
						if !ok {
							return 0, false
						}
						i, ok := rel[fv]
						return i, ok
					}
					for _, k := range inner.unstable {
						if i, ok := lift(k); ok {
							unstable[i] = true
						}
					}
					for _, k := range inner.writes {
						if i, ok := lift(k); ok {
							writes[i] = true
						}
					}
					for _, c := range inner.closes {
						if i, ok := lift(c.idx); ok {
							addClose(i, c.site)
						}
					}
				}
			case *ssa.Defer:
				cc := &x.Call
				recv := methodReceiverVal(cc)
				if fv := loadedFreeVar(recv); fv != nil {
					if i, ok := rel[fv]; ok && isCloseMethodCall(cc) {
						if cl, ok := info.closes[cc.Pos()]; ok && cl.isDefer {
							if deferRuns == nil {
								deferRuns = blocksWhereDefersRun(fn)
							}
							if deferRuns[bi] {
								addClose(i, cl)
							}
						}
					}
				} else if recv != nil {
					if fvIdx, steps, ok := flattenFreeVarPath(recv); ok && isCloseMethodCall(cc) {
						if cl, ok := info.closes[cc.Pos()]; ok && cl.isDefer {
							if deferRuns == nil {
								deferRuns = blocksWhereDefersRun(fn)
							}
							if deferRuns[bi] {
								pathCloses = append(pathCloses, fxPathClose{fvIdx: fvIdx, steps: steps, finalType: recv.Type(), site: cl})
							}
						}
					}
				}
			}
		}
	}
	fx := &closureFx{}
	for i := range writes {
		if !unstable[i] {
			fx.writes = append(fx.writes, i)
		}
	}
	for i := range unstable {
		fx.unstable = append(fx.unstable, i)
	}
	slices.Sort(fx.writes)
	slices.Sort(fx.unstable)
	for _, c := range closes {
		if !unstable[c.idx] && !writes[c.idx] {
			fx.closes = append(fx.closes, c)
		}
	}
	slices.SortFunc(fx.closes, func(a, c fxClose) int {
		if r := cmp.Compare(a.site.pos, c.site.pos); r != 0 {
			return r
		}
		return cmp.Compare(a.idx, c.idx)
	})
	for _, pw := range pathWrites {
		if !unstable[pw.fvIdx] && !pathKilledSig(pw.fvIdx, pw.steps) {
			fx.pathWrites = append(fx.pathWrites, pw)
		}
	}
	for _, pc := range pathCloses {
		k := string(rune(pc.fvIdx)) + "|" + pathStepsSignature(pc.steps)
		if !unstable[pc.fvIdx] && !pathKilledSig(pc.fvIdx, pc.steps) && !seenPathWrite[k] {
			fx.pathCloses = append(fx.pathCloses, pc)
		}
	}
	fx.pathKills = pathKills
	if len(fx.writes) == 0 && len(fx.closes) == 0 && len(fx.unstable) == 0 &&
		len(fx.pathWrites) == 0 && len(fx.pathCloses) == 0 && len(fx.pathKills) == 0 {
		return nil
	}
	return fx
}

// replayClosureEffects emits, right after the call that runs a tracked closure, the closure's
// effects on the creator's own variables: its writes mark them written and its discarded Closes
// close them, each at the Close's site in the closure.
func (fl *funcLowerer) replayClosureEffects(call *ssa.Call, ops *[]gusseterr.OpIR) {
	fx := fl.pkg.closureEffectsAt(call)
	if fx == nil {
		return
	}
	mc := call.Call.Value.(*ssa.MakeClosure)
	for _, i := range fx.writes {
		if slot, ok := fl.capturedSlot(mc.Bindings[i]); ok {
			*ops = append(*ops, gusseterr.OpIR{
				Kind:   gusseterr.OpMarkWritable,
				SiteID: 0,
				SlotA:  slot,
				PathID: gusseterr.NoneU32,
			})
		}
	}
	for _, c := range fx.closes {
		if slot, ok := fl.capturedSlot(mc.Bindings[c.idx]); ok {
			sid := fl.pkg.addSite(c.site.pos, c.site.recvDesc, "")
			*ops = append(*ops, gusseterr.OpIR{
				Kind:              gusseterr.OpUnhandledClose,
				SiteID:            sid,
				SlotA:             slot,
				IsDefer:           false,
				PathID:            gusseterr.NoneU32,
				DeferScopeFuncIdx: gusseterr.NoneU32,
				DeferScopeSlot:    gusseterr.NoneU32,
			})
		}
	}
	for _, pw := range fx.pathWrites {
		if pw.fvIdx < len(mc.Bindings) {
			if root, baseSteps, ok := fl.flattenVal(mc.Bindings[pw.fvIdx], 0); ok {
				steps := make([]pathStep, 0, len(baseSteps)+len(pw.steps))
				steps = append(steps, baseSteps...)
				steps = append(steps, pw.steps...)
				if tp, exists := fl.pathByKey[accessPathKey{root: root, sig: pathStepsSignature(steps)}]; exists {
					*ops = append(*ops, gusseterr.OpIR{
						Kind:   gusseterr.OpMarkWritable,
						SiteID: 0,
						SlotA:  tp.rootSlot,
						PathID: tp.id,
					})
				}
			}
		}
	}
	for _, pc := range fx.pathCloses {
		if pc.fvIdx < len(mc.Bindings) {
			if root, baseSteps, ok := fl.flattenVal(mc.Bindings[pc.fvIdx], 0); ok {
				steps := make([]pathStep, 0, len(baseSteps)+len(pc.steps))
				steps = append(steps, baseSteps...)
				steps = append(steps, pc.steps...)
				if tp, exists := fl.pathByKey[accessPathKey{root: root, sig: pathStepsSignature(steps)}]; exists {
					sid := fl.pkg.addSite(pc.site.pos, pc.site.recvDesc, "")
					*ops = append(*ops, gusseterr.OpIR{
						Kind:              gusseterr.OpUnhandledClose,
						SiteID:            sid,
						SlotA:             tp.rootSlot,
						IsDefer:           false,
						PathID:            tp.id,
						DeferScopeFuncIdx: gusseterr.NoneU32,
						DeferScopeSlot:    gusseterr.NoneU32,
					})
				}
			}
		}
	}
}

// capturedSlot is the slot a load of the variable bound to a closure's free variable reads in fl:
// the variable's cell, the creator's own captured variable, or a parameter.
func (fl *funcLowerer) capturedSlot(binding ssa.Value) (uint32, bool) {
	switch v := binding.(type) {
	case *ssa.Alloc:
		if fl.localCells[v] {
			return fl.slot(v), true
		}
	case *ssa.FreeVar:
		return fl.slot(v), true
	case *ssa.Parameter:
		return fl.slot(v), true
	}
	return 0, false
}

// existingCapturedSlot looks up an already-allocated slot for a captured binding without mutating
// fl.slotFlags after build() has finalized FuncIR.SlotFlags.
func (fl *funcLowerer) existingCapturedSlot(binding ssa.Value) (uint32, bool) {
	switch v := binding.(type) {
	case *ssa.Alloc:
		if fl.localCells[v] {
			s, ok := fl.valSlots[v]
			return s, ok
		}
	case *ssa.FreeVar:
		s, ok := fl.valSlots[v]
		return s, ok
	case *ssa.Parameter:
		s, ok := fl.valSlots[v]
		return s, ok
	}
	return 0, false
}

func isRangeYieldFunc(fn *ssa.Function) bool {
	if fn == nil {
		return false
	}
	_, ok := fn.Syntax().(*ast.RangeStmt)
	return ok
}

func freeVarReassigned(fn *ssa.Function, fv *ssa.FreeVar) bool {
	for _, ref := range liveReferrers(fv) {
		switch r := ref.(type) {
		case *ssa.Store:
			if r.Addr == ssa.Value(fv) {
				return true
			}
		}
	}
	return false
}

// wireClosureEffects runs after all package functions are lowered to attach GSE2
// cross-closure edges (ClosureEffectWriteOut, ClosureEffectDeferClose, ClosureEffectCaptureIn)
// and range-over-func DeferScopeFuncIdx/DeferScopeSlot links.
func (b *packageBuilder) wireClosureEffects(lowerers []*funcLowerer, irFuncs []gusseterr.FuncIR) {
	type mcInfo struct {
		mc       *ssa.MakeClosure
		parent   *funcLowerer
		bbIdx    int
		isDefer  bool
		isInline bool
	}
	closureOrigin := make(map[*ssa.Function]*mcInfo)

	// Pass 1: index every MakeClosure in the package.
	for _, fl := range lowerers {
		if fl == nil {
			continue
		}
		for bbIdx, blk := range fl.fn.Blocks {
			if blk == fl.fn.Recover {
				continue
			}
			for _, ins := range blk.Instrs {
				mc, ok := ins.(*ssa.MakeClosure)
				if !ok {
					continue
				}
				cfn, ok := mc.Fn.(*ssa.Function)
				if !ok {
					continue
				}
				if _, inPkg := b.funcIdxMap[cfn]; !inPkg {
					continue
				}
				// Only record unique MakeClosure per closure function.
				if _, exists := closureOrigin[cfn]; !exists {
					isInline := b.closureCallFor(cfn) != nil
					isDefer := false
					for _, ref := range liveReferrers(mc) {
						if _, ok := ref.(*ssa.Defer); ok {
							isDefer = true
							break
						}
					}
					closureOrigin[cfn] = &mcInfo{
						mc:       mc,
						parent:   fl,
						bbIdx:    bbIdx,
						isDefer:  isDefer,
						isInline: isInline,
					}
				}
			}
		}
	}

	// Helper: resolve a binding in flCur upward through closureOrigin to find the root binding in targetFL.
	resolveBindingIn := func(flCur *funcLowerer, v ssa.Value, targetFL *funcLowerer) (ssa.Value, bool) {
		curFL := flCur
		curVal := v
		for depth := 0; depth <= maxReplayDepth; depth++ {
			if curFL == targetFL {
				return curVal, true
			}
			fv, ok := curVal.(*ssa.FreeVar)
			if !ok {
				return nil, false
			}
			orig := closureOrigin[curFL.fn]
			if orig == nil {
				return nil, false
			}
			idx := -1
			for i, f := range curFL.fn.FreeVars {
				if f == fv {
					idx = i
					break
				}
			}
			if idx < 0 || idx >= len(orig.mc.Bindings) {
				return nil, false
			}
			curVal = orig.mc.Bindings[idx]
			curFL = orig.parent
		}
		return nil, false
	}

	// Helper: resolve a call target value to a static MakeClosure and its owning funcLowerer.
	var resolveCallClosure func(flCur *funcLowerer, v ssa.Value, depth int) (*ssa.MakeClosure, *funcLowerer)
	resolveCallClosure = func(flCur *funcLowerer, v ssa.Value, depth int) (*ssa.MakeClosure, *funcLowerer) {
		if flCur == nil || v == nil || depth > maxReplayDepth {
			return nil, nil
		}
		if mc := resolveSingleMakeClosure(v, flCur.localCells); mc != nil {
			return mc, flCur
		}
		if load, ok := v.(*ssa.UnOp); ok && load.Op == token.MUL {
			if fv, ok := load.X.(*ssa.FreeVar); ok {
				orig := closureOrigin[flCur.fn]
				if orig == nil {
					return nil, nil
				}
				idx := -1
				for i, f := range flCur.fn.FreeVars {
					if f == fv {
						idx = i
						break
					}
				}
				if idx < 0 || idx >= len(orig.mc.Bindings) {
					return nil, nil
				}
				binding := orig.mc.Bindings[idx]
				if alloc, ok := binding.(*ssa.Alloc); ok && orig.parent.localCells[alloc] {
					var found *ssa.MakeClosure
					for _, ref := range liveReferrers(alloc) {
						st, ok := ref.(*ssa.Store)
						if !ok || st.Addr != alloc {
							continue
						}
						mc, ok := st.Val.(*ssa.MakeClosure)
						if !ok || found != nil {
							return nil, nil
						}
						found = mc
					}
					if found != nil {
						return found, orig.parent
					}
				}
				return resolveCallClosure(orig.parent, binding, depth+1)
			}
		}
		return nil, nil
	}

	addEdge := func(funcIdx uint32, edge gusseterr.ClosureEffectEdge) {
		if len(irFuncs[funcIdx].ClosureEffects) >= gusseterr.MaxClosureEffectsPerFunc {
			return
		}
		// Avoid exact duplicates.
		for _, ex := range irFuncs[funcIdx].ClosureEffects {
			if ex == edge {
				return
			}
		}
		irFuncs[funcIdx].ClosureEffects = append(irFuncs[funcIdx].ClosureEffects, edge)
	}

	// Pass 2: wire cross-closure edges and defer scopes.
	for _, fl := range lowerers {
		if fl == nil {
			continue
		}
		pIdx := fl.funcIdx

		// 2a. Range-over-func yield body: link deferred Closes to the enclosing non-yield function's scope.
		if isRangeYieldFunc(fl.fn) && len(fl.deferCloseOps) > 0 {
			// Walk up to the nearest enclosing non-yield function.
			encFL := fl
			for depth := 0; depth <= maxReplayDepth && isRangeYieldFunc(encFL.fn); depth++ {
				orig := closureOrigin[encFL.fn]
				if orig == nil {
					encFL = nil
					break
				}
				encFL = orig.parent
			}
			if encFL != nil && encFL != fl {
				for _, dc := range fl.deferCloseOps {
					fv := loadedFreeVar(dc.recv)
					if fv == nil {
						continue
					}
					encBinding, ok := resolveBindingIn(fl, fv, encFL)
					if !ok {
						continue
					}
					encSlot, ok := encFL.existingCapturedSlot(encBinding)
					if !ok {
						continue
					}
					opIdx := dc.opIdx
					if dc.bbIdx == 0 {
						opIdx += fl.block0PrefixLen
					}
					if dc.bbIdx < len(irFuncs[pIdx].Blocks) && opIdx < len(irFuncs[pIdx].Blocks[dc.bbIdx].Ops) {
						op := &irFuncs[pIdx].Blocks[dc.bbIdx].Ops[opIdx]
						if op.Kind == gusseterr.OpUnhandledClose && op.IsDefer {
							op.DeferScopeFuncIdx = encFL.funcIdx
							op.DeferScopeSlot = encSlot
						}
					}
				}
			}
		}

		// 2b. Scan instructions in fl for defer-closure, range-over-func iterator calls,
		//     captured-closure calls, and escaping/nested MakeClosures.
		deferRuns := blocksWhereDefersRun(fl.fn)
		for bbIdx, blk := range fl.fn.Blocks {
			if blk == fl.fn.Recover {
				continue
			}
			for _, ins := range blk.Instrs {
				switch x := ins.(type) {
				case *ssa.Defer:
					if !deferRuns[bbIdx] || x.Call.IsInvoke() {
						continue
					}
					mc, ok := x.Call.Value.(*ssa.MakeClosure)
					if !ok {
						continue
					}
					cfn, ok := mc.Fn.(*ssa.Function)
					if !ok {
						continue
					}
					cIdx, inPkg := b.funcIdxMap[cfn]
					if !inPkg || lowerers[cIdx] == nil {
						continue
					}
					flC := lowerers[cIdx]
					// Find unhandled closes of FreeVars inside the deferred closure.
					for fvIdx, fv := range cfn.FreeVars {
						if fvIdx >= len(mc.Bindings) || freeVarReassigned(cfn, fv) {
							continue
						}
						parentSlot, ok := fl.existingCapturedSlot(mc.Bindings[fvIdx])
						if !ok {
							continue
						}
						fvSlot, ok := flC.valSlots[fv]
						if !ok {
							continue
						}
						for _, cblk := range irFuncs[cIdx].Blocks {
							for _, cop := range cblk.Ops {
								if cop.Kind == gusseterr.OpUnhandledClose && cop.SlotA == fvSlot && cop.SiteID != 0 {
									addEdge(pIdx, gusseterr.ClosureEffectEdge{
										Kind:       gusseterr.ClosureEffectDeferClose,
										TargetFunc: cIdx,
										LocalSlot:  parentSlot,
										RemoteSlot: fvSlot,
										BlockIdx:   uint32(bbIdx),
										SiteID:     cop.SiteID,
									})
								}
							}
						}
					}

				case *ssa.Call:
					if x.Call.IsInvoke() {
						continue
					}
					callOpIdx, hasOpIdx := fl.callOpIdx[x]
					var siteOp uint32
					if hasOpIdx {
						adj := callOpIdx
						if bbIdx == 0 {
							adj += fl.block0PrefixLen
						}
						siteOp = uint32(adj + 1)
					}

					// (i) Range-over-func iterator call passing a yield closure argument:
					// propagate writes from yield body back into the caller right after the call.
					for _, arg := range x.Call.Args {
						mc, ok := arg.(*ssa.MakeClosure)
						if !ok {
							continue
						}
						yfn, ok := mc.Fn.(*ssa.Function)
						if !ok || !isRangeYieldFunc(yfn) {
							continue
						}
						yIdx, inPkg := b.funcIdxMap[yfn]
						if !inPkg || lowerers[yIdx] == nil {
							continue
						}
						flY := lowerers[yIdx]
						for fvIdx, fv := range yfn.FreeVars {
							if fvIdx >= len(mc.Bindings) || freeVarReassigned(yfn, fv) {
								continue
							}
							localSlot, ok := fl.existingCapturedSlot(mc.Bindings[fvIdx])
							if !ok {
								continue
							}
							remoteSlot, ok := flY.valSlots[fv]
							if !ok {
								continue
							}
							addEdge(pIdx, gusseterr.ClosureEffectEdge{
								Kind:       gusseterr.ClosureEffectWriteOut,
								TargetFunc: yIdx,
								LocalSlot:  localSlot,
								RemoteSlot: remoteSlot,
								BlockIdx:   uint32(bbIdx),
								SiteID:     siteOp,
							})
						}
					}

					// (ii) Direct/indirect call to a closure variable (e.g. `write()` in writeInClosureDeferInBody
					// or closureWriteInOtherClosure) that was not already replayed by closureEffectsAt.
					if b.closureEffectsAt(x) == nil {
						if mc, ownerFL := resolveCallClosure(fl, x.Call.Value, 0); mc != nil && ownerFL != nil {
							if tfn, ok := mc.Fn.(*ssa.Function); ok && closureDepth(tfn) <= maxReplayDepth {
								if tIdx, inPkg := b.funcIdxMap[tfn]; inPkg && lowerers[tIdx] != nil && tIdx != pIdx {
									flT := lowerers[tIdx]
									for fvIdx, fv := range tfn.FreeVars {
										if fvIdx >= len(mc.Bindings) || freeVarReassigned(tfn, fv) {
											continue
										}
										remoteSlot, ok := flT.valSlots[fv]
										if !ok {
											continue
										}
										var localSlot uint32
										matched := false
										if fl == ownerFL {
											localSlot, matched = fl.existingCapturedSlot(mc.Bindings[fvIdx])
										} else {
											for _, myFV := range fl.fn.FreeVars {
												if rootB, ok := resolveBindingIn(fl, myFV, ownerFL); ok && rootB == mc.Bindings[fvIdx] {
													if s, ok := fl.valSlots[myFV]; ok {
														localSlot = s
														matched = true
														break
													}
												}
											}
										}
										if matched {
											addEdge(pIdx, gusseterr.ClosureEffectEdge{
												Kind:       gusseterr.ClosureEffectWriteOut,
												TargetFunc: tIdx,
												LocalSlot:  localSlot,
												RemoteSlot: remoteSlot,
												BlockIdx:   uint32(bbIdx),
												SiteID:     siteOp,
											})
										}
									}
								}
							}
						}
					}

				case *ssa.MakeClosure:
					cfn, ok := x.Fn.(*ssa.Function)
					if !ok || isRangeYieldFunc(cfn) {
						continue
					}
					cIdx, inPkg := b.funcIdxMap[cfn]
					if !inPkg || lowerers[cIdx] == nil {
						continue
					}
					orig := closureOrigin[cfn]
					if orig == nil || orig.isInline || orig.isDefer {
						continue
					}
					// Propagate writable state from the parent at MakeClosure's block into the escaping/nested closure.
					flC := lowerers[cIdx]
					for fvIdx, fv := range cfn.FreeVars {
						if fvIdx >= len(x.Bindings) {
							continue
						}
						parentSlot, ok := fl.existingCapturedSlot(x.Bindings[fvIdx])
						if !ok {
							continue
						}
						childSlot, ok := flC.valSlots[fv]
						if !ok {
							continue
						}
						addEdge(cIdx, gusseterr.ClosureEffectEdge{
							Kind:       gusseterr.ClosureEffectCaptureIn,
							TargetFunc: pIdx,
							LocalSlot:  childSlot,
							RemoteSlot: parentSlot,
							BlockIdx:   uint32(bbIdx),
							SiteID:     0,
						})
					}
				}
			}
		}
	}
}
