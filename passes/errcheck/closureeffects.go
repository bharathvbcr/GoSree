package errcheck

import (
	"cmp"
	"go/ast"
	"go/token"
	"slices"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/gusseterr"
)

// A closure and the function that creates it are lowered separately, so a write in one and the
// Close in the other never meet on one written flag. For a closure the enclosing function runs at
// a known site (a single dominating call, a range-over-func iterator call, a deferred closure call,
// a returned closure, or a captured helper closure called inside a sibling closure), the enclosing
// function replays the closure's effects on the variables and access paths it captures:
//
//   - a write through a captured variable or path marks it written;
//   - a discarded Close of a captured variable or path closes it (as a sync Close for synchronous
//     or returned closures, and as a deferred Close for deferred closures and range-over-func
//     yield bodies whose defers run at the enclosing function's exit).
//
// Any captured variable or path that the closure body mutates or leaks is marked unstable and
// never replayed, and any path the closure itself writes keeps its Close in the closure's own flow
// so no Close site is reported twice.

type fxPath struct {
	idx   int
	steps []pathStep
}

func fxPathKey(p fxPath) string {
	if len(p.steps) == 0 {
		return ""
	}
	return stepsKeyOf(p.steps)
}

type fxPathMapKey struct {
	idx      int
	stepsKey string
}

func (p fxPath) mapKey() fxPathMapKey {
	return fxPathMapKey{idx: p.idx, stepsKey: fxPathKey(p)}
}

// closureFx is what one tracked closure does to the variables and paths it captures, by
// free-variable index plus optional field/deref steps.
type closureFx struct {
	writes      []fxPath  // paths the body (or a tracked closure inside it) writes through
	closes      []fxClose // discarded Closes of paths the body does not write (run at call / return)
	deferCloses []fxClose // discarded deferred Closes inside a range-over-func body (run at creator exit)
	unstable    []fxPath  // paths (or roots when len(steps)==0) the body stores to or leaks
	killsShared bool      // body executes a non-exempt call/go/chan-op that may mutate shared roots
}

type fxClose struct {
	path fxPath
	site closeCallAST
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

// rangeYieldAt returns the MakeClosure and summary when call invokes a range-over-func iterator
// passing a synthetic yield closure (*ast.RangeStmt) that goes nowhere else.
func (b *packageBuilder) rangeYieldAt(call *ssa.Call) (*ssa.MakeClosure, *closureFx) {
	for _, arg := range call.Call.Args {
		mc, ok := arg.(*ssa.MakeClosure)
		if !ok {
			continue
		}
		fn, ok := mc.Fn.(*ssa.Function)
		if !ok || len(fn.FreeVars) == 0 || len(fn.Blocks) == 0 {
			continue
		}
		if _, isYield := fn.Syntax().(*ast.RangeStmt); !isYield {
			continue
		}
		if closureDepth(fn) > maxReplayDepth {
			continue
		}
		refs := liveReferrers(mc)
		if len(refs) != 1 || refs[0] != call {
			continue
		}
		return mc, b.closureFxFor(fn)
	}
	return nil, nil
}

// deferredClosureAt returns the MakeClosure and summary when ins defers a non-escaping closure
// within maxReplayDepth.
func (b *packageBuilder) deferredClosureAt(ins *ssa.Defer) (*ssa.MakeClosure, *closureFx) {
	mc, ok := ins.Call.Value.(*ssa.MakeClosure)
	if !ok || ins.Call.IsInvoke() {
		return nil, nil
	}
	fn, ok := mc.Fn.(*ssa.Function)
	if !ok || len(fn.FreeVars) == 0 || len(fn.Blocks) == 0 {
		return nil, nil
	}
	if closureDepth(fn) > maxReplayDepth {
		return nil, nil
	}
	refs := liveReferrers(mc)
	if len(refs) != 1 || refs[0] != ins {
		return nil, nil
	}
	return mc, b.closureFxFor(fn)
}

// returnedClosuresAt returns any non-escaping MakeClosures directly returned by ret.
func (b *packageBuilder) returnedClosuresAt(ret *ssa.Return) []struct {
	mc *ssa.MakeClosure
	fx *closureFx
} {
	var out []struct {
		mc *ssa.MakeClosure
		fx *closureFx
	}
	for _, r := range ret.Results {
		mc, ok := r.(*ssa.MakeClosure)
		if !ok {
			continue
		}
		fn, ok := mc.Fn.(*ssa.Function)
		if !ok || len(fn.FreeVars) == 0 || len(fn.Blocks) == 0 {
			continue
		}
		if closureDepth(fn) > maxReplayDepth {
			continue
		}
		refs := liveReferrers(mc)
		if len(refs) != 1 || refs[0] != ret {
			continue
		}
		if fx := b.closureFxFor(fn); fx != nil && len(fx.closes) > 0 {
			out = append(out, struct {
				mc *ssa.MakeClosure
				fx *closureFx
			}{mc: mc, fx: fx})
		}
	}
	return out
}

// capturedHelperCallAt resolves a call inside callerFn whose callee is a captured closure variable
// (e.g. `write := func() { ... }; for range seq(2) { write() }`). It returns the helper's
// MakeClosure, its summary, and a mapping from helper free-var index -> callerFn free-var index.
func (b *packageBuilder) capturedHelperCallAt(call *ssa.Call, callerFn *ssa.Function) (*ssa.MakeClosure, *closureFx, map[int]int) {
	if call.Call.IsInvoke() || callerFn == nil || callerFn.Parent() == nil {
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
	parent := callerFn.Parent()
	pix := b.parentIndexFor(parent)
	callerMC := pix.closures[callerFn]
	if callerMC == nil {
		return nil, nil, nil
	}
	fvIdx := freeVarIndex(callerFn, fv)
	if fvIdx < 0 || fvIdx >= len(callerMC.Bindings) {
		return nil, nil, nil
	}
	binding := callerMC.Bindings[fvIdx]
	var helperMC *ssa.MakeClosure
	switch bnd := binding.(type) {
	case *ssa.MakeClosure:
		helperMC = bnd
	case *ssa.Alloc:
		if isLocalCellAlloc(bnd) {
			var found *ssa.MakeClosure
			for _, ref := range liveReferrers(bnd) {
				if st, ok := ref.(*ssa.Store); ok && st.Addr == bnd {
					if m, ok := st.Val.(*ssa.MakeClosure); ok && found == nil {
						found = m
					} else {
						return nil, nil, nil
					}
				}
			}
			helperMC = found
		}
	}
	if helperMC == nil {
		return nil, nil, nil
	}
	helperFn, ok := helperMC.Fn.(*ssa.Function)
	if !ok || helperFn == callerFn || len(helperFn.FreeVars) == 0 || len(helperFn.Blocks) == 0 {
		return nil, nil, nil
	}
	if closureDepth(helperFn) > maxReplayDepth {
		return nil, nil, nil
	}
	// Ensure helperMC is only captured, stored into its single local cell, or called.
	for _, ref := range liveReferrers(helperMC) {
		switch r := ref.(type) {
		case *ssa.MakeClosure:
		case *ssa.Store:
			if r.Addr != binding {
				return nil, nil, nil
			}
		case *ssa.Call:
			if r.Call.Value != helperMC {
				return nil, nil, nil
			}
		default:
			return nil, nil, nil
		}
	}
	fx := b.closureFxFor(helperFn)
	if fx == nil {
		return nil, nil, nil
	}
	// Map helper free-var index -> callerFn free-var index via shared parent bindings.
	bindingToCaller := make(map[ssa.Value]int, len(callerMC.Bindings))
	for ci, cb := range callerMC.Bindings {
		bindingToCaller[cb] = ci
	}
	idxMap := make(map[int]int, len(helperMC.Bindings))
	for hi, hb := range helperMC.Bindings {
		if ci, ok := bindingToCaller[hb]; ok {
			idxMap[hi] = ci
		}
	}
	if len(idxMap) == 0 {
		return nil, nil, nil
	}
	return helperMC, fx, idxMap
}

// trackedClosureCallAt returns the summary and MakeClosure when call is either a direct dominating
// closure call or a range-over-func iterator call. Used by pathTracker to avoid over-killing paths
// across tracked closures.
func (b *packageBuilder) trackedClosureCallAt(call *ssa.Call, callerFn *ssa.Function) (*closureFx, *ssa.MakeClosure) {
	if fx := b.closureEffectsAt(call); fx != nil {
		return fx, call.Call.Value.(*ssa.MakeClosure)
	}
	if mc, fx := b.rangeYieldAt(call); mc != nil && fx != nil {
		return fx, mc
	}
	return nil, nil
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

// closureFxFor summarises closure fn once.
func (b *packageBuilder) closureFxFor(fn *ssa.Function) *closureFx {
	if fx, ok := b.closureFxs[fn]; ok {
		return fx
	}
	// Insert nil sentinel before recursing to guard against mutual recursion.
	b.closureFxs[fn] = nil
	fx := b.buildClosureFx(fn)
	b.closureFxs[fn] = fx
	return fx
}

func closeRecvRootIdent(e ast.Expr) string {
	for {
		e = unparenExpr(e)
		switch x := e.(type) {
		case *ast.Ident:
			return x.Name
		case *ast.SelectorExpr:
			e = x.X
		case *ast.StarExpr:
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		default:
			return ""
		}
	}
}

// closedNameSet is the names of the root variables the package calls Close on.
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
			if name := closeRecvRootIdent(sel.X); name != "" {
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

	freeVarPath := func(v ssa.Value) (fxPath, bool) {
		root, steps, ok := flattenValue(v, localCells)
		if !ok {
			return fxPath{}, false
		}
		fv, ok := root.(*ssa.FreeVar)
		if !ok {
			return fxPath{}, false
		}
		i, ok := rel[fv]
		if !ok {
			return fxPath{}, false
		}
		return fxPath{idx: i, steps: steps}, true
	}

	freeVarLocPath := func(addr ssa.Value) (fxPath, bool) {
		root, steps, ok := flattenLoc(addr, localCells)
		if !ok {
			return fxPath{}, false
		}
		fv, ok := root.(*ssa.FreeVar)
		if !ok {
			return fxPath{}, false
		}
		i, ok := rel[fv]
		if !ok {
			return fxPath{}, false
		}
		return fxPath{idx: i, steps: steps}, true
	}

	unstableRoot := make(map[int]bool)
	unstablePaths := make(map[fxPathMapKey]fxPath)
	markUnstable := func(p fxPath) {
		if len(p.steps) == 0 {
			unstableRoot[p.idx] = true
		}
		unstablePaths[p.mapKey()] = p
	}

	for fv, i := range rel {
		for _, ref := range liveReferrers(fv) {
			b.planWork++
			switch r := ref.(type) {
			case *ssa.UnOp:
				if r.Op != token.MUL {
					unstableRoot[i] = true
				}
			case *ssa.FieldAddr:
				// Field address of a by-ref captured struct; stores/escapes are checked below.
			case *ssa.MakeClosure:
			case *ssa.Call:
				// By-value captured interface/pointer receiver on a resource operation does not mutate fv.
				if methodReceiverVal(&r.Call) != fv || (!isWriteMutatingMethod(&r.Call) && !isCloseMethodCall(&r.Call)) {
					unstableRoot[i] = true
				}
			case *ssa.Defer:
				if methodReceiverVal(&r.Call) != fv || !isCloseMethodCall(&r.Call) {
					unstableRoot[i] = true
				}
			case *ssa.Store:
				if r.Addr == ssa.Value(fv) || r.Val == ssa.Value(fv) {
					unstableRoot[i] = true
				}
			default:
				unstableRoot[i] = true
			}
		}
	}

	info := b.astInfoOf(fn)
	_, isYield := fn.Syntax().(*ast.RangeStmt)
	var deferRuns []bool
	killsShared := false

	writes := make(map[fxPathMapKey]fxPath)
	type closeKey struct {
		pk      fxPathMapKey
		pos     token.Pos
		isDefer bool
	}
	var closes []fxClose
	var deferCloses []fxClose
	seenClose := make(map[closeKey]bool)
	addClose := func(p fxPath, site closeCallAST, asDefer bool) {
		k := closeKey{pk: p.mapKey(), pos: site.pos, isDefer: asDefer}
		if seenClose[k] {
			return
		}
		seenClose[k] = true
		if asDefer {
			deferCloses = append(deferCloses, fxClose{path: p, site: site})
		} else {
			closes = append(closes, fxClose{path: p, site: site})
		}
	}

	liftInner := func(inner *closureFx, liftIdx func(int) (int, bool)) {
		if inner.killsShared {
			killsShared = true
		}
		for _, up := range inner.unstable {
			if i, ok := liftIdx(up.idx); ok {
				markUnstable(fxPath{idx: i, steps: up.steps})
			}
		}
		for _, wp := range inner.writes {
			if i, ok := liftIdx(wp.idx); ok {
				p := fxPath{idx: i, steps: wp.steps}
				writes[p.mapKey()] = p
			}
		}
		for _, c := range inner.closes {
			if i, ok := liftIdx(c.path.idx); ok {
				addClose(fxPath{idx: i, steps: c.path.steps}, c.site, false)
			}
		}
		for _, c := range inner.deferCloses {
			if i, ok := liftIdx(c.path.idx); ok {
				addClose(fxPath{idx: i, steps: c.path.steps}, c.site, isYield)
			}
		}
	}

	for bi, blk := range fn.Blocks {
		if blk == fn.Recover {
			continue
		}
		for _, ins := range blk.Instrs {
			b.planWork++
			switch x := ins.(type) {
			case *ssa.Store:
				if lp, ok := freeVarLocPath(x.Addr); ok {
					markUnstable(lp)
				} else if alloc, ok := x.Addr.(*ssa.Alloc); !ok || !localCells[alloc] {
					killsShared = true
				}
			case *ssa.Call:
				cc := &x.Call
				isResourceOp := false
				if recv := methodReceiverVal(cc); recv != nil {
					if isWriteMutatingMethod(cc) {
						isResourceOp = true
						if p, ok := freeVarPath(recv); ok {
							writes[p.mapKey()] = p
						}
					} else if isCloseMethodCall(cc) {
						isResourceOp = true
						if p, ok := freeVarPath(recv); ok {
							if cl, ok := info.closes[cc.Pos()]; ok && !cl.isDefer {
								addClose(p, cl, false)
							}
						}
					}
				}
				if recv := boundWriteReceiver(cc); recv != nil {
					isResourceOp = true
					if p, ok := freeVarPath(recv); ok {
						writes[p.mapKey()] = p
					}
				}
				if inner := b.closureEffectsAt(x); inner != nil {
					isResourceOp = true
					mc := x.Call.Value.(*ssa.MakeClosure)
					liftInner(inner, func(k int) (int, bool) {
						b.planWork++
						fv, ok := mc.Bindings[k].(*ssa.FreeVar)
						if !ok {
							return 0, false
						}
						i, ok := rel[fv]
						return i, ok
					})
				} else if mc, inner := b.rangeYieldAt(x); mc != nil && inner != nil {
					isResourceOp = true
					liftInner(inner, func(k int) (int, bool) {
						b.planWork++
						fv, ok := mc.Bindings[k].(*ssa.FreeVar)
						if !ok {
							return 0, false
						}
						i, ok := rel[fv]
						return i, ok
					})
				} else if _, inner, idxMap := b.capturedHelperCallAt(x, fn); inner != nil {
					isResourceOp = true
					liftInner(inner, func(k int) (int, bool) {
						b.planWork++
						ci, ok := idxMap[k]
						if !ok || ci >= len(fn.FreeVars) {
							return 0, false
						}
						i, ok := rel[fn.FreeVars[ci]]
						return i, ok
					})
				}
				if !isResourceOp {
					if _, isBuiltin := cc.Value.(*ssa.Builtin); !isBuiltin {
						killsShared = true
					}
				}
			case *ssa.Defer:
				cc := &x.Call
				if recv := methodReceiverVal(cc); recv != nil && isCloseMethodCall(cc) {
					if p, ok := freeVarPath(recv); ok {
						if cl, ok := info.closes[cc.Pos()]; ok && cl.isDefer {
							if deferRuns == nil {
								deferRuns = blocksWhereDefersRun(fn)
							}
							if deferRuns[bi] {
								addClose(p, cl, isYield)
							}
						}
					}
				}
				if mc, inner := b.deferredClosureAt(x); mc != nil && inner != nil {
					if deferRuns == nil {
						deferRuns = blocksWhereDefersRun(fn)
					}
					if deferRuns[bi] {
						for _, c := range inner.closes {
							b.planWork++
							if fv, ok := mc.Bindings[c.path.idx].(*ssa.FreeVar); ok {
								if i, ok := rel[fv]; ok {
									addClose(fxPath{idx: i, steps: c.path.steps}, c.site, isYield)
								}
							}
						}
					}
				}
			case *ssa.Go, *ssa.Send, *ssa.Select:
				killsShared = true
			case *ssa.UnOp:
				if x.Op == token.ARROW {
					killsShared = true
				}
			}
		}
	}

	isPathUnstable := func(p fxPath) bool {
		if unstableRoot[p.idx] {
			return true
		}
		if killsShared && len(p.steps) > 0 {
			return true
		}
		for _, up := range unstablePaths {
			if up.idx != p.idx {
				continue
			}
			if len(up.steps) == 0 || stepsEqual(up.steps, p.steps) || stepsIsProperPrefix(up.steps, p.steps) {
				return true
			}
		}
		return false
	}

	fx := &closureFx{killsShared: killsShared}
	for _, p := range writes {
		if !isPathUnstable(p) {
			fx.writes = append(fx.writes, p)
		}
	}
	for i := range unstableRoot {
		unstablePaths[fxPathMapKey{idx: i}] = fxPath{idx: i}
	}
	for _, up := range unstablePaths {
		fx.unstable = append(fx.unstable, up)
	}
	cmpPath := func(a, c fxPath) int {
		if r := cmp.Compare(a.idx, c.idx); r != 0 {
			return r
		}
		return cmp.Compare(fxPathKey(a), fxPathKey(c))
	}
	slices.SortFunc(fx.writes, cmpPath)
	slices.SortFunc(fx.unstable, cmpPath)

	for _, c := range closes {
		if !isPathUnstable(c.path) && writes[c.path.mapKey()].steps == nil && !func() bool { _, ok := writes[c.path.mapKey()]; return ok }() {
			fx.closes = append(fx.closes, c)
		}
	}
	for _, c := range deferCloses {
		if !isPathUnstable(c.path) {
			if _, wrote := writes[c.path.mapKey()]; !wrote {
				fx.deferCloses = append(fx.deferCloses, c)
			}
		}
	}
	cmpClose := func(a, c fxClose) int {
		if r := cmp.Compare(a.site.pos, c.site.pos); r != 0 {
			return r
		}
		return cmpPath(a.path, c.path)
	}
	slices.SortFunc(fx.closes, cmpClose)
	slices.SortFunc(fx.deferCloses, cmpClose)

	if len(fx.writes) == 0 && len(fx.closes) == 0 && len(fx.deferCloses) == 0 && len(fx.unstable) == 0 && !fx.killsShared {
		return nil
	}
	return fx
}

// translateClosurePath maps a closure's (freeVarIdx, steps) into the creator's (root, steps).
func (fl *funcLowerer) translateClosurePath(mc *ssa.MakeClosure, p fxPath) (ssa.Value, []pathStep, bool) {
	if p.idx < 0 || p.idx >= len(mc.Bindings) {
		return nil, nil, false
	}
	binding := mc.Bindings[p.idx]
	root, baseSteps, ok := flattenValue(binding, fl.localCells)
	if !ok {
		return nil, nil, false
	}
	if len(baseSteps) == 0 && len(p.steps) == 0 {
		return root, nil, true
	}
	steps := make([]pathStep, 0, len(baseSteps)+len(p.steps))
	steps = append(steps, baseSteps...)
	steps = append(steps, p.steps...)
	return root, steps, true
}

func (fl *funcLowerer) registerClosureCallPaths(call *ssa.Call, pt *pathTracker) {
	if fx := fl.pkg.closureEffectsAt(call); fx != nil {
		mc := call.Call.Value.(*ssa.MakeClosure)
		fl.registerFxPaths(mc, fx, pt)
		return
	}
	if mc, fx := fl.pkg.rangeYieldAt(call); mc != nil && fx != nil {
		fl.registerFxPaths(mc, fx, pt)
		return
	}
	if _, fx, idxMap := fl.pkg.capturedHelperCallAt(call, fl.fn); fx != nil {
		for _, wp := range fx.writes {
			if len(wp.steps) > 0 {
				if ci, ok := idxMap[wp.idx]; ok && ci < len(fl.fn.FreeVars) {
					pt.registerPath(fl.fn.FreeVars[ci], wp.steps, nil)
				}
			}
		}
		for _, c := range fx.closes {
			if len(c.path.steps) > 0 {
				if ci, ok := idxMap[c.path.idx]; ok && ci < len(fl.fn.FreeVars) {
					pt.registerPath(fl.fn.FreeVars[ci], c.path.steps, nil)
				}
			}
		}
	}
}

func (fl *funcLowerer) registerDeferredClosurePaths(ins *ssa.Defer, pt *pathTracker) {
	if mc, fx := fl.pkg.deferredClosureAt(ins); mc != nil && fx != nil {
		fl.registerFxPaths(mc, fx, pt)
	}
}

func (fl *funcLowerer) registerReturnedClosurePaths(ret *ssa.Return, pt *pathTracker) {
	for _, rc := range fl.pkg.returnedClosuresAt(ret) {
		fl.registerFxPaths(rc.mc, rc.fx, pt)
	}
}

func (fl *funcLowerer) registerFxPaths(mc *ssa.MakeClosure, fx *closureFx, pt *pathTracker) {
	for _, wp := range fx.writes {
		if root, steps, ok := fl.translateClosurePath(mc, wp); ok && len(steps) > 0 {
			pt.registerPath(root, steps, nil)
		}
	}
	for _, c := range fx.closes {
		if root, steps, ok := fl.translateClosurePath(mc, c.path); ok && len(steps) > 0 {
			pt.registerPath(root, steps, nil)
		}
	}
	for _, c := range fx.deferCloses {
		if root, steps, ok := fl.translateClosurePath(mc, c.path); ok && len(steps) > 0 {
			pt.registerPath(root, steps, nil)
		}
	}
}

// replaySlotForPath resolves the slot in fl for a closure's fxPath at (b, instrIdx).
// If requireUnmutatedPath is true (for deferred closures), multi-step paths that are mutated
// anywhere in fl are skipped so a later store cannot create a stale flag.
func (fl *funcLowerer) replaySlotForPath(mc *ssa.MakeClosure, p fxPath, b *ssa.BasicBlock, instrIdx int, requireUnmutatedPath bool) (uint32, bool) {
	if len(p.steps) == 0 {
		return fl.capturedSlot(mc.Bindings[p.idx])
	}
	if fl.paths == nil {
		return 0, false
	}
	root, steps, ok := fl.translateClosurePath(mc, p)
	if !ok || len(steps) == 0 {
		return 0, false
	}
	pid, ok := fl.paths.lookupPath(root, steps)
	if !ok {
		return 0, false
	}
	if requireUnmutatedPath && fl.paths.pathMutated[pid] {
		return 0, false
	}
	v := fl.paths.versionBefore(pid, b, instrIdx)
	if v == nil {
		return 0, false
	}
	return v.slot, true
}

// replayClosureEffects emits, right after a call that runs a tracked closure (direct dominating
// call, range-over-func iterator call, or captured helper closure), the closure's effects on the
// creator's own variables and tracked paths.
func (fl *funcLowerer) replayClosureEffects(call *ssa.Call, b *ssa.BasicBlock, instrIdx int, deferRuns bool, ops *[]gusseterr.OpIR) {
	if fx := fl.pkg.closureEffectsAt(call); fx != nil {
		mc := call.Call.Value.(*ssa.MakeClosure)
		fl.emitReplayedFx(mc, fx, b, instrIdx, deferRuns, ops)
		return
	}
	if mc, fx := fl.pkg.rangeYieldAt(call); mc != nil && fx != nil {
		fl.emitReplayedFx(mc, fx, b, instrIdx, deferRuns, ops)
		return
	}
	if _, fx, idxMap := fl.pkg.capturedHelperCallAt(call, fl.fn); fx != nil {
		for _, wp := range fx.writes {
			ci, ok := idxMap[wp.idx]
			if !ok || ci >= len(fl.fn.FreeVars) {
				continue
			}
			fv := fl.fn.FreeVars[ci]
			if len(wp.steps) == 0 {
				*ops = append(*ops, gusseterr.OpIR{Kind: gusseterr.OpMarkWritable, SiteID: 0, SlotA: fl.slot(fv)})
			} else if fl.paths != nil {
				if pid, ok := fl.paths.lookupPath(fv, wp.steps); ok {
					if v := fl.paths.versionBefore(pid, b, instrIdx); v != nil {
						*ops = append(*ops, gusseterr.OpIR{Kind: gusseterr.OpMarkWritable, SiteID: 0, SlotA: v.slot})
					}
				}
			}
		}
		for _, c := range fx.closes {
			ci, ok := idxMap[c.path.idx]
			if !ok || ci >= len(fl.fn.FreeVars) {
				continue
			}
			fv := fl.fn.FreeVars[ci]
			if len(c.path.steps) == 0 {
				sid := fl.pkg.addSite(c.site.pos, c.site.recvDesc, "")
				*ops = append(*ops, gusseterr.OpIR{Kind: gusseterr.OpUnhandledClose, SiteID: sid, SlotA: fl.slot(fv), IsDefer: false})
			} else if fl.paths != nil {
				if pid, ok := fl.paths.lookupPath(fv, c.path.steps); ok {
					if v := fl.paths.versionBefore(pid, b, instrIdx); v != nil {
						sid := fl.pkg.addSite(c.site.pos, c.site.recvDesc, "")
						*ops = append(*ops, gusseterr.OpIR{Kind: gusseterr.OpUnhandledClose, SiteID: sid, SlotA: v.slot, IsDefer: false})
					}
				}
			}
		}
	}
}

func (fl *funcLowerer) emitReplayedFx(mc *ssa.MakeClosure, fx *closureFx, b *ssa.BasicBlock, instrIdx int, deferRuns bool, ops *[]gusseterr.OpIR) {
	for _, wp := range fx.writes {
		if slot, ok := fl.replaySlotForPath(mc, wp, b, instrIdx, false); ok {
			*ops = append(*ops, gusseterr.OpIR{Kind: gusseterr.OpMarkWritable, SiteID: 0, SlotA: slot})
		}
	}
	for _, c := range fx.closes {
		if slot, ok := fl.replaySlotForPath(mc, c.path, b, instrIdx, false); ok {
			sid := fl.pkg.addSite(c.site.pos, c.site.recvDesc, "")
			*ops = append(*ops, gusseterr.OpIR{Kind: gusseterr.OpUnhandledClose, SiteID: sid, SlotA: slot, IsDefer: false})
		}
	}
	if deferRuns {
		for _, c := range fx.deferCloses {
			if slot, ok := fl.replaySlotForPath(mc, c.path, b, instrIdx, true); ok {
				sid := fl.pkg.addSite(c.site.pos, c.site.recvDesc, "")
				*ops = append(*ops, gusseterr.OpIR{Kind: gusseterr.OpUnhandledClose, SiteID: sid, SlotA: slot, IsDefer: true})
			}
		}
	}
}

// replayDeferredClosureEffects replays discarded Closes inside a deferred closure as deferred
// Closes at the enclosing function's exit.
func (fl *funcLowerer) replayDeferredClosureEffects(ins *ssa.Defer, b *ssa.BasicBlock, instrIdx int, deferRuns bool, ops *[]gusseterr.OpIR) {
	if !deferRuns {
		return
	}
	mc, fx := fl.pkg.deferredClosureAt(ins)
	if mc == nil || fx == nil {
		return
	}
	for _, c := range fx.closes {
		if slot, ok := fl.replaySlotForPath(mc, c.path, b, instrIdx, true); ok {
			sid := fl.pkg.addSite(c.site.pos, c.site.recvDesc, "")
			*ops = append(*ops, gusseterr.OpIR{Kind: gusseterr.OpUnhandledClose, SiteID: sid, SlotA: slot, IsDefer: true})
		}
	}
	for _, c := range fx.deferCloses {
		if slot, ok := fl.replaySlotForPath(mc, c.path, b, instrIdx, true); ok {
			sid := fl.pkg.addSite(c.site.pos, c.site.recvDesc, "")
			*ops = append(*ops, gusseterr.OpIR{Kind: gusseterr.OpUnhandledClose, SiteID: sid, SlotA: slot, IsDefer: true})
		}
	}
}

// replayReturnedClosureEffects replays discarded Closes inside a closure returned by ret right
// before the return terminator.
func (fl *funcLowerer) replayReturnedClosureEffects(ret *ssa.Return, b *ssa.BasicBlock, instrIdx int, ops *[]gusseterr.OpIR) {
	for _, rc := range fl.pkg.returnedClosuresAt(ret) {
		for _, c := range rc.fx.closes {
			if slot, ok := fl.replaySlotForPath(rc.mc, c.path, b, instrIdx, false); ok {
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
