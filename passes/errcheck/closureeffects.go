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
// Close in the other never meet on one written flag. For a closure whose execution point in the
// creator is known (a single dominating call, a single-use deferred closure, a range-over-func
// yield body, or a single-use returned closure), the enclosing function replays what the body does
// to the variables and access paths it captures:
//
//   - a write through a captured variable or path marks it written;
//   - a discarded Close of a captured variable or path, deferred or not, closes it.
//     A normal closure's deferred Close runs when the closure returns (at the call); a deferred
//     closure's Close and a range-over-func body's deferred Close run when the enclosing function
//     returns (IsDefer: true).
//
// Two kinds of captured target are left alone: one the closure stores to or leaks (unstable), and
// one the closure itself writes (its Close stays in the closure's own flow so it is reported once).

// fxTarget identifies a captured variable (len(steps)==0) or an access path rooted at a captured
// variable (len(steps)>0), by free-variable index in the closure.
type fxTarget struct {
	idx       int
	steps     []pathStep
	stepsStr  string
	finalType types.Type
}

type fxTargetKey struct {
	idx      int
	stepsStr string
}

func (t fxTarget) key() fxTargetKey {
	return fxTargetKey{idx: t.idx, stepsStr: t.stepsStr}
}

// closureFx is what one tracked closure does to the variables and paths it captures.
type closureFx struct {
	writes         []fxTarget // targets the body (or a tracked closure inside it) writes through
	closes         []fxClose  // sync discarded Closes of targets the body does not write
	deferCloses    []fxClose  // deferred discarded Closes of targets the body does not write
	unstable       []fxTarget // targets the body stores to or leaks; never replayed, passed outward
	killsAllShared bool       // true when the body has a non-exempt call/go/channel op
}

type fxClose struct {
	target fxTarget
	site   closeCallAST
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

// deferredClosureEffectsAt returns the effects to replay at def, when def is the single use of a
// deferred closure `defer func() { ... }()`, and nil otherwise.
func (b *packageBuilder) deferredClosureEffectsAt(def *ssa.Defer) *closureFx {
	mc, ok := def.Call.Value.(*ssa.MakeClosure)
	if !ok || def.Call.IsInvoke() {
		return nil
	}
	fn, ok := mc.Fn.(*ssa.Function)
	if !ok || fn.Parent() == nil || len(fn.FreeVars) == 0 || len(fn.Blocks) == 0 {
		return nil
	}
	if closureDepth(fn) > maxReplayDepth {
		return nil
	}
	parent := fn.Parent()
	pix := b.parentIndexFor(parent)
	if pix.closures[fn] != mc {
		return nil
	}
	refs := liveReferrers(mc)
	if len(refs) != 1 || refs[0] != def {
		return nil
	}
	if def.Block() == parent.Recover {
		return nil
	}
	for _, arg := range def.Call.Args {
		if arg == mc {
			return nil
		}
	}
	return b.closureFxFor(fn)
}

// rangeClosureEffects returns the effects of a range-over-func synthetic yield closure
// (`fn.Syntax()` is `*ast.RangeStmt`), or nil if mc is not a range-over-func yield closure.
func (b *packageBuilder) rangeClosureEffects(mc *ssa.MakeClosure) *closureFx {
	if mc == nil {
		return nil
	}
	fn, ok := mc.Fn.(*ssa.Function)
	if !ok || len(fn.FreeVars) == 0 || len(fn.Blocks) == 0 {
		return nil
	}
	if _, isRange := fn.Syntax().(*ast.RangeStmt); !isRange {
		return nil
	}
	if closureDepth(fn) > maxReplayDepth {
		return nil
	}
	return b.closureFxFor(fn)
}

// returnedClosureEffects returns the effects of a single-use closure returned directly by ret
// (`return func() { ... }`), or nil otherwise.
func (b *packageBuilder) returnedClosureEffects(mc *ssa.MakeClosure, ret *ssa.Return) *closureFx {
	if mc == nil || ret == nil {
		return nil
	}
	fn, ok := mc.Fn.(*ssa.Function)
	if !ok || fn.Parent() == nil || len(fn.FreeVars) == 0 || len(fn.Blocks) == 0 {
		return nil
	}
	if closureDepth(fn) > maxReplayDepth {
		return nil
	}
	parent := fn.Parent()
	pix := b.parentIndexFor(parent)
	if pix.closures[fn] != mc {
		return nil
	}
	if ret.Block() == parent.Recover {
		return nil
	}
	refs := liveReferrers(mc)
	if len(refs) != 1 || refs[0] != ret {
		return nil
	}
	return b.closureFxFor(fn)
}

// siblingClosureForCall resolves a call inside fn whose callee is a FreeVar of fn bound in
// fn.Parent() to a sibling MakeClosure (e.g. `write := func() { ... }; for range seq(2) { write() }`).
func (b *packageBuilder) siblingClosureForCall(fn *ssa.Function, call *ssa.Call) (*ssa.MakeClosure, *ssa.MakeClosure, *closureFx) {
	if fn == nil || fn.Parent() == nil || call.Call.IsInvoke() {
		return nil, nil, nil
	}
	var fv *ssa.FreeVar
	switch v := call.Call.Value.(type) {
	case *ssa.FreeVar:
		fv = v
	case *ssa.UnOp:
		if v.Op == token.MUL {
			fv, _ = v.X.(*ssa.FreeVar)
		}
	}
	if fv == nil {
		return nil, nil, nil
	}
	parent := fn.Parent()
	pix := b.parentIndexFor(parent)
	parentMC := pix.closures[fn]
	if parentMC == nil {
		return nil, nil, nil
	}
	fvIdx := freeVarIndex(fn, fv)
	if fvIdx < 0 || fvIdx >= len(parentMC.Bindings) {
		return nil, nil, nil
	}
	binding := parentMC.Bindings[fvIdx]
	var sibMC *ssa.MakeClosure
	switch x := binding.(type) {
	case *ssa.MakeClosure:
		sibMC = x
	case *ssa.Alloc:
		if isLocalCellAlloc(x) {
			var found *ssa.MakeClosure
			stores := 0
			for _, ref := range liveReferrers(x) {
				if st, ok := ref.(*ssa.Store); ok && st.Addr == x {
					stores++
					if mc, ok := st.Val.(*ssa.MakeClosure); ok {
						found = mc
					}
				}
			}
			if stores == 1 && found != nil {
				sibMC = found
			}
		}
	}
	if sibMC == nil {
		return nil, nil, nil
	}
	sibFn, ok := sibMC.Fn.(*ssa.Function)
	if !ok || sibFn == fn || len(sibFn.FreeVars) == 0 || len(sibFn.Blocks) == 0 {
		return nil, nil, nil
	}
	if closureDepth(sibFn) > maxReplayDepth {
		return nil, nil, nil
	}
	fx := b.closureFxFor(sibFn)
	if fx == nil {
		return nil, nil, nil
	}
	return parentMC, sibMC, fx
}

// maxReplayDepth is the deepest closure nesting the replay follows: a closure written directly in
// a declared function is at depth 1, one in that closure at depth 2. A closure deeper than this is
// not replayed, so it behaves as before ft-fe6e and its creator never sees its effects.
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
	// Guard against recursive cycles (e.g. self-referencing closures).
	b.closureFxs[fn] = nil
	fx := b.buildClosureFx(fn)
	b.closureFxs[fn] = fx
	return fx
}

func rootIdentOfExpr(e ast.Expr) *ast.Ident {
	for e != nil {
		switch x := e.(type) {
		case *ast.Ident:
			return x
		case *ast.ParenExpr:
			e = x.X
		case *ast.StarExpr:
			e = x.X
		case *ast.SelectorExpr:
			e = x.X
		default:
			return nil
		}
	}
	return nil
}

// closedNameSet is the names of the variables the package calls Close on (directly or through a
// field/deref chain such as h.w.Close() or (*pw).Close()). A captured variable that no code closes
// by root name cannot take part in a report, so the summary skips it.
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
			if id := rootIdentOfExpr(sel.X); id != nil {
				b.closedNames[id.Name] = true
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

// freeVarTargetOf flattens v into (FreeVar index, steps) when v is rooted at a FreeVar in rel.
func freeVarTargetOf(v ssa.Value, rel map[*ssa.FreeVar]int, localCells map[*ssa.Alloc]bool) (fxTarget, bool) {
	if v == nil {
		return fxTarget{}, false
	}
	root, steps, ok := flattenValuePath(v, localCells)
	if !ok {
		return fxTarget{}, false
	}
	fv, ok := root.(*ssa.FreeVar)
	if !ok {
		return fxTarget{}, false
	}
	idx, ok := rel[fv]
	if !ok {
		return fxTarget{}, false
	}
	// If v is the FreeVar address itself (not loaded), only accept if it was loaded via UnOp MUL
	// or FieldAddr (flattenValuePath returns steps==nil for both `*fv` and bare `fv`).
	if len(steps) == 0 {
		if load, isLoad := v.(*ssa.UnOp); !isLoad || load.Op != token.MUL || load.X != fv {
			return fxTarget{}, false
		}
	}
	return fxTarget{
		idx:       idx,
		steps:     steps,
		stepsStr:  stepsKey(steps),
		finalType: v.Type(),
	}, true
}

func (b *packageBuilder) buildClosureFx(fn *ssa.Function) *closureFx {
	if len(b.closedNameSet()) == 0 {
		return nil
	}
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

	localCells := make(map[*ssa.Alloc]bool)
	for _, blk := range fn.Blocks {
		for _, ins := range blk.Instrs {
			if alloc, ok := ins.(*ssa.Alloc); ok && isLocalCellAlloc(alloc) {
				localCells[alloc] = true
			}
		}
	}

	// unstable tracks FreeVars (stepsStr=="") or specific paths that the closure stores to or leaks.
	unstable := make(map[fxTargetKey]fxTarget)
	markUnstable := func(t fxTarget) {
		k := t.key()
		if _, exists := unstable[k]; !exists {
			if t.stepsStr != "" && len(unstable) >= maxTrackedPaths*2 {
				return
			}
			unstable[k] = t
		}
	}
	isUnstable := func(t fxTarget) bool {
		if _, ok := unstable[fxTargetKey{idx: t.idx, stepsStr: ""}]; ok {
			return true
		}
		if len(t.steps) == 0 {
			return false
		}
		for _, u := range unstable {
			if u.idx != t.idx {
				continue
			}
			if len(u.steps) == 0 || stepsEqual(u.steps, t.steps) || isProperPrefix(u.steps, t.steps) {
				return true
			}
		}
		return false
	}

	for fv, i := range rel {
		for _, ref := range liveReferrers(fv) {
			b.planWork++
			switch r := ref.(type) {
			case *ssa.UnOp:
				if r.Op != token.MUL {
					markUnstable(fxTarget{idx: i})
				}
			case *ssa.FieldAddr:
				// Field access on a captured-by-ref struct (e.g. `h.w`); stores to fields are
				// handled per-path in the instruction scan below.
			case *ssa.MakeClosure:
			case *ssa.Store:
				if r.Addr == ssa.Value(fv) || r.Val == ssa.Value(fv) {
					markUnstable(fxTarget{idx: i})
				}
			default:
				markUnstable(fxTarget{idx: i})
			}
		}
	}

	info := b.astInfoOf(fn)
	var deferRuns []bool
	writes := make(map[fxTargetKey]fxTarget)
	addWrite := func(t fxTarget) {
		k := t.key()
		if _, exists := writes[k]; !exists {
			if t.stepsStr != "" && len(writes) >= maxTrackedPaths {
				return
			}
			writes[k] = t
		}
	}

	type closeKey struct {
		target fxTargetKey
		pos    token.Pos
		isDef  bool
	}
	var closes []fxClose
	var deferCloses []fxClose
	seenClose := make(map[closeKey]bool)
	addClose := func(t fxTarget, site closeCallAST, isDef bool) {
		k := closeKey{target: t.key(), pos: site.pos, isDef: isDef}
		if !seenClose[k] {
			seenClose[k] = true
			if isDef {
				deferCloses = append(deferCloses, fxClose{target: t, site: site})
			} else {
				closes = append(closes, fxClose{target: t, site: site})
			}
		}
	}

	liftTarget := func(mc *ssa.MakeClosure, t fxTarget) (fxTarget, bool) {
		b.planWork++
		if t.idx >= len(mc.Bindings) {
			return fxTarget{}, false
		}
		fv, ok := mc.Bindings[t.idx].(*ssa.FreeVar)
		if !ok {
			return fxTarget{}, false
		}
		i, ok := rel[fv]
		if !ok {
			return fxTarget{}, false
		}
		return fxTarget{idx: i, steps: t.steps, stepsStr: t.stepsStr, finalType: t.finalType}, true
	}

	killsAllShared := false

	for bi, blk := range fn.Blocks {
		if blk == fn.Recover {
			continue
		}
		for _, ins := range blk.Instrs {
			b.planWork++
			switch x := ins.(type) {
			case *ssa.Store:
				if addrRoot, addrSteps, ok := flattenAddrPath(x.Addr, localCells); ok {
					if fv, isFV := addrRoot.(*ssa.FreeVar); isFV {
						if i, inRel := rel[fv]; inRel {
							if len(addrSteps) == 0 {
								if x.Addr == ssa.Value(fv) {
									markUnstable(fxTarget{idx: i})
								} else {
									// `*pw = val` where pw is loaded from fv.
									st := []pathStep{{kind: stepDeref}}
									markUnstable(fxTarget{idx: i, steps: st, stepsStr: stepsKey(st)})
								}
							} else {
								markUnstable(fxTarget{idx: i, steps: addrSteps, stepsStr: stepsKey(addrSteps)})
							}
						}
					}
				}
			case *ssa.Call:
				cc := &x.Call
				isResOp := false
				if t, ok := freeVarTargetOf(methodReceiverVal(cc), rel, localCells); ok {
					if isWriteMutatingMethod(cc) {
						addWrite(t)
						isResOp = true
					} else if cl, ok := info.closes[cc.Pos()]; ok && !cl.isDefer && isCloseMethodCall(cc) {
						addClose(t, cl, false)
						isResOp = true
					}
				}
				if mc, ok := cc.Value.(*ssa.MakeClosure); ok && !cc.IsInvoke() {
					if recv, isBW := boundWriteReceiver(mc); isBW {
						if t, ok := freeVarTargetOf(recv, rel, localCells); ok {
							addWrite(t)
						}
						isResOp = true
					}
				}
				if inner := b.closureEffectsAt(x); inner != nil {
					isResOp = true
					if inner.killsAllShared {
						killsAllShared = true
					}
					mc := x.Call.Value.(*ssa.MakeClosure)
					for _, u := range inner.unstable {
						if t, ok := liftTarget(mc, u); ok {
							markUnstable(t)
						}
					}
					for _, w := range inner.writes {
						if t, ok := liftTarget(mc, w); ok {
							addWrite(t)
						}
					}
					for _, c := range inner.closes {
						if t, ok := liftTarget(mc, c.target); ok {
							addClose(t, c.site, false)
						}
					}
					for _, c := range inner.deferCloses {
						if t, ok := liftTarget(mc, c.target); ok {
							// Inner dominating closure's defers run when it returns (at x).
							addClose(t, c.site, false)
						}
					}
				} else if !isResOp {
					// Check if this call runs a range-over-func yield closure.
					handledRange := false
					for _, arg := range cc.Args {
						if mc, ok := arg.(*ssa.MakeClosure); ok {
							if inner := b.rangeClosureEffects(mc); inner != nil {
								handledRange = true
								if inner.killsAllShared {
									killsAllShared = true
								}
								for _, u := range inner.unstable {
									if t, ok := liftTarget(mc, u); ok {
										markUnstable(t)
									}
								}
								for _, w := range inner.writes {
									if t, ok := liftTarget(mc, w); ok {
										addWrite(t)
									}
								}
								for _, c := range inner.closes {
									if t, ok := liftTarget(mc, c.target); ok {
										addClose(t, c.site, false)
									}
								}
								for _, c := range inner.deferCloses {
									if t, ok := liftTarget(mc, c.target); ok {
										addClose(t, c.site, true)
									}
								}
							}
						}
					}
					if !handledRange {
						if parentMC, sibMC, sibFx := b.siblingClosureForCall(fn, x); sibFx != nil {
							isResOp = true
							if sibFx.killsAllShared {
								killsAllShared = true
							}
							// Map sibMC.Bindings[k] -> matching FreeVar in fn via parentMC.Bindings[j].
							for _, w := range sibFx.writes {
								if w.idx >= len(sibMC.Bindings) {
									continue
								}
								for j, pb := range parentMC.Bindings {
									if pb == sibMC.Bindings[w.idx] && j < len(fn.FreeVars) {
										if i, ok := rel[fn.FreeVars[j]]; ok {
											addWrite(fxTarget{idx: i, steps: w.steps, stepsStr: w.stepsStr, finalType: w.finalType})
										}
									}
								}
							}
						} else if _, isBuiltin := cc.Value.(*ssa.Builtin); !isBuiltin && !isWriteMutatingMethod(cc) && !isCloseMethodCall(cc) {
							killsAllShared = true
						}
					}
				}
			case *ssa.Defer:
				cc := &x.Call
				if t, ok := freeVarTargetOf(methodReceiverVal(cc), rel, localCells); ok && isCloseMethodCall(cc) {
					if cl, ok := info.closes[cc.Pos()]; ok && cl.isDefer {
						if deferRuns == nil {
							deferRuns = blocksWhereDefersRun(fn)
						}
						if deferRuns[bi] {
							addClose(t, cl, true)
						}
					}
				}
				if inner := b.deferredClosureEffectsAt(x); inner != nil {
					if deferRuns == nil {
						deferRuns = blocksWhereDefersRun(fn)
					}
					if deferRuns[bi] {
						mc := x.Call.Value.(*ssa.MakeClosure)
						for _, c := range inner.closes {
							if t, ok := liftTarget(mc, c.target); ok {
								addClose(t, c.site, true)
							}
						}
						for _, c := range inner.deferCloses {
							if t, ok := liftTarget(mc, c.target); ok {
								addClose(t, c.site, true)
							}
						}
					}
				}
			case *ssa.Return:
				for _, res := range x.Results {
					if mc, ok := res.(*ssa.MakeClosure); ok {
						if inner := b.returnedClosureEffects(mc, x); inner != nil {
							for _, c := range inner.closes {
								if t, ok := liftTarget(mc, c.target); ok {
									addClose(t, c.site, false)
								}
							}
							for _, c := range inner.deferCloses {
								if t, ok := liftTarget(mc, c.target); ok {
									addClose(t, c.site, false)
								}
							}
						}
					}
				}
			case *ssa.Go, *ssa.Send, *ssa.Select:
				killsAllShared = true
			case *ssa.UnOp:
				if x.Op == token.ARROW {
					killsAllShared = true
				}
			}
		}
	}

	fx := &closureFx{killsAllShared: killsAllShared}
	for _, t := range writes {
		if !isUnstable(t) {
			fx.writes = append(fx.writes, t)
		}
	}
	for _, t := range unstable {
		fx.unstable = append(fx.unstable, t)
	}
	cmpTarget := func(a, c fxTarget) int {
		if r := cmp.Compare(a.idx, c.idx); r != 0 {
			return r
		}
		return cmp.Compare(a.stepsStr, c.stepsStr)
	}
	slices.SortFunc(fx.writes, cmpTarget)
	slices.SortFunc(fx.unstable, cmpTarget)

	for _, c := range closes {
		if !isUnstable(c.target) && writes[c.target.key()].idx == 0 {
			if _, wrote := writes[c.target.key()]; !wrote {
				fx.closes = append(fx.closes, c)
			}
		}
	}
	for _, c := range deferCloses {
		if !isUnstable(c.target) {
			if _, wrote := writes[c.target.key()]; !wrote {
				fx.deferCloses = append(fx.deferCloses, c)
			}
		}
	}
	cmpClose := func(a, c fxClose) int {
		if r := cmp.Compare(a.site.pos, c.site.pos); r != 0 {
			return r
		}
		return cmpTarget(a.target, c.target)
	}
	slices.SortFunc(fx.closes, cmpClose)
	slices.SortFunc(fx.deferCloses, cmpClose)
	if len(fx.writes) == 0 && len(fx.closes) == 0 && len(fx.deferCloses) == 0 && len(fx.unstable) == 0 && !fx.killsAllShared {
		return nil
	}
	return fx
}

// replayTargetSlot resolves a closure fxTarget against mc.Bindings in fl at (blk, instrIdx).
func (fl *funcLowerer) replayTargetSlot(mc *ssa.MakeClosure, t fxTarget, blk *ssa.BasicBlock, instrIdx int) (uint32, bool) {
	if t.idx >= len(mc.Bindings) {
		return 0, false
	}
	binding := mc.Bindings[t.idx]
	if len(t.steps) == 0 {
		return fl.capturedSlot(binding)
	}
	root := binding
	if u, ok := binding.(*ssa.UnOp); ok && u.Op == token.MUL {
		if alloc, ok := u.X.(*ssa.Alloc); ok && fl.localCells[alloc] {
			root = alloc
		} else if fv, ok := u.X.(*ssa.FreeVar); ok {
			root = fv
		}
	}
	return fl.paths.slotForPathAt(root, t.steps, blk, instrIdx)
}

// replayClosureEffects emits, right after the call that runs a tracked closure (or range-over-func
// yield closure, or sibling captured closure), the closure's effects on the creator's own variables
// and tracked paths.
func (fl *funcLowerer) replayClosureEffects(call *ssa.Call, blk *ssa.BasicBlock, instrIdx int, deferRuns bool, ops *[]gusseterr.OpIR) {
	// 1. Direct single dominating closure call.
	if fx := fl.pkg.closureEffectsAt(call); fx != nil {
		mc := call.Call.Value.(*ssa.MakeClosure)
		for _, w := range fx.writes {
			if slot, ok := fl.replayTargetSlot(mc, w, blk, instrIdx); ok {
				*ops = append(*ops, gusseterr.OpIR{Kind: gusseterr.OpMarkWritable, SiteID: 0, SlotA: slot})
			}
		}
		for _, c := range fx.closes {
			if slot, ok := fl.replayTargetSlot(mc, c.target, blk, instrIdx); ok {
				sid := fl.pkg.addSite(c.site.pos, c.site.recvDesc, "")
				*ops = append(*ops, gusseterr.OpIR{Kind: gusseterr.OpUnhandledClose, SiteID: sid, SlotA: slot, IsDefer: false})
			}
		}
		for _, c := range fx.deferCloses {
			if slot, ok := fl.replayTargetSlot(mc, c.target, blk, instrIdx); ok {
				sid := fl.pkg.addSite(c.site.pos, c.site.recvDesc, "")
				*ops = append(*ops, gusseterr.OpIR{Kind: gusseterr.OpUnhandledClose, SiteID: sid, SlotA: slot, IsDefer: false})
			}
		}
		return
	}

	// 2. Range-over-func yield closure passed as argument to iterator call.
	for _, arg := range call.Call.Args {
		mc, ok := arg.(*ssa.MakeClosure)
		if !ok {
			continue
		}
		fx := fl.pkg.rangeClosureEffects(mc)
		if fx == nil {
			continue
		}
		for _, w := range fx.writes {
			if slot, ok := fl.replayTargetSlot(mc, w, blk, instrIdx); ok {
				*ops = append(*ops, gusseterr.OpIR{Kind: gusseterr.OpMarkWritable, SiteID: 0, SlotA: slot})
			}
		}
		for _, c := range fx.closes {
			if slot, ok := fl.replayTargetSlot(mc, c.target, blk, instrIdx); ok {
				sid := fl.pkg.addSite(c.site.pos, c.site.recvDesc, "")
				*ops = append(*ops, gusseterr.OpIR{Kind: gusseterr.OpUnhandledClose, SiteID: sid, SlotA: slot, IsDefer: false})
			}
		}
		if deferRuns {
			for _, c := range fx.deferCloses {
				if slot, ok := fl.replayTargetSlot(mc, c.target, blk, instrIdx); ok {
					sid := fl.pkg.addSite(c.site.pos, c.site.recvDesc, "")
					*ops = append(*ops, gusseterr.OpIR{Kind: gusseterr.OpUnhandledClose, SiteID: sid, SlotA: slot, IsDefer: true})
				}
			}
		}
	}

	// 3. Sibling closure called through a FreeVar (e.g. `write()` inside a range-over-func body).
	if parentMC, sibMC, sibFx := fl.pkg.siblingClosureForCall(fl.fn, call); sibFx != nil {
		for _, w := range sibFx.writes {
			if w.idx >= len(sibMC.Bindings) {
				continue
			}
			for j, pb := range parentMC.Bindings {
				if pb == sibMC.Bindings[w.idx] && j < len(fl.fn.FreeVars) {
					fv := fl.fn.FreeVars[j]
					if len(w.steps) == 0 {
						*ops = append(*ops, gusseterr.OpIR{Kind: gusseterr.OpMarkWritable, SiteID: 0, SlotA: fl.slot(fv)})
					} else if slot, ok := fl.paths.slotForPathAt(fv, w.steps, blk, instrIdx); ok {
						*ops = append(*ops, gusseterr.OpIR{Kind: gusseterr.OpMarkWritable, SiteID: 0, SlotA: slot})
					}
				}
			}
		}
	}
}

// replayDeferredClosureEffects replays a single-use `defer func() { ... }()` closure's discarded
// Closes as deferred Closes in the enclosing function's defer scope.
func (fl *funcLowerer) replayDeferredClosureEffects(def *ssa.Defer, blk *ssa.BasicBlock, instrIdx int, deferRuns bool, ops *[]gusseterr.OpIR) {
	if !deferRuns {
		return
	}
	fx := fl.pkg.deferredClosureEffectsAt(def)
	if fx == nil {
		return
	}
	mc := def.Call.Value.(*ssa.MakeClosure)
	for _, c := range fx.closes {
		if slot, ok := fl.replayTargetSlot(mc, c.target, blk, instrIdx); ok {
			sid := fl.pkg.addSite(c.site.pos, c.site.recvDesc, "")
			*ops = append(*ops, gusseterr.OpIR{Kind: gusseterr.OpUnhandledClose, SiteID: sid, SlotA: slot, IsDefer: true})
		}
	}
	for _, c := range fx.deferCloses {
		if slot, ok := fl.replayTargetSlot(mc, c.target, blk, instrIdx); ok {
			sid := fl.pkg.addSite(c.site.pos, c.site.recvDesc, "")
			*ops = append(*ops, gusseterr.OpIR{Kind: gusseterr.OpUnhandledClose, SiteID: sid, SlotA: slot, IsDefer: true})
		}
	}
}

// replayReturnedClosureEffects replays a single-use returned closure's discarded Closes right
// before the return statement, using the exact abstract state on the path reaching the return.
func (fl *funcLowerer) replayReturnedClosureEffects(ret *ssa.Return, blk *ssa.BasicBlock, instrIdx int, ops *[]gusseterr.OpIR) {
	for _, res := range ret.Results {
		mc, ok := res.(*ssa.MakeClosure)
		if !ok {
			continue
		}
		fx := fl.pkg.returnedClosureEffects(mc, ret)
		if fx == nil {
			continue
		}
		for _, c := range fx.closes {
			if slot, ok := fl.replayTargetSlot(mc, c.target, blk, instrIdx); ok {
				sid := fl.pkg.addSite(c.site.pos, c.site.recvDesc, "")
				*ops = append(*ops, gusseterr.OpIR{Kind: gusseterr.OpUnhandledClose, SiteID: sid, SlotA: slot, IsDefer: false})
			}
		}
		for _, c := range fx.deferCloses {
			if slot, ok := fl.replayTargetSlot(mc, c.target, blk, instrIdx); ok {
				sid := fl.pkg.addSite(c.site.pos, c.site.recvDesc, "")
				*ops = append(*ops, gusseterr.OpIR{Kind: gusseterr.OpUnhandledClose, SiteID: sid, SlotA: slot, IsDefer: false})
			}
		}
	}
}

// capturedSlot is the slot a load of the variable bound to a closure's free variable reads in fl:
// the variable's cell, or the creator's own captured variable.
func (fl *funcLowerer) capturedSlot(binding ssa.Value) (uint32, bool) {
	switch v := binding.(type) {
	case *ssa.Alloc:
		if fl.localCells[v] {
			return fl.slot(v), true
		}
	case *ssa.FreeVar:
		return fl.slot(v), true
	}
	return 0, false
}
