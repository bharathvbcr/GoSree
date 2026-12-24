package ownership

import (
	"fmt"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"github.com/bharathvbcr/gosree/internal/ssautil"
	"golang.org/x/tools/go/ssa"
)

// Demand-driven bounded k-CFA specialization for same-package concurrency wrappers and local
// factory helpers.
//
// Specialization is invoked ONLY from check.go when a transfer fails baseline SAFE002 or
// SAFE003-forkjoin checks and the failure involves a same-package call or wrapper. Exported
// FuncFact schemas and GobEncode/GobDecode codecs remain completely unchanged.

const (
	// maxSpecDepth caps the k-CFA call-string depth (k <= 2).
	maxSpecDepth = 2
	// maxSpecContextsPerCallee caps the number of specialized contexts cached per callee.
	maxSpecContextsPerCallee = 8
)

type wrapperKind uint8

const (
	wrapperNone    wrapperKind = iota
	wrapperOneShot             // spawns callback once on a goroutine (not in a loop, no escape)
	wrapperBarrier             // spawns callback once and synchronizes completion on waitTarget
)

type waitTarget struct {
	paramIdx   int
	fieldPath  []int
	waitMethod string // e.g. "(*sync.WaitGroup).Wait"
}

type wrapperInfo struct {
	kind   wrapperKind
	target waitTarget
}

type wrapperKey struct {
	fn      *ssa.Function
	cbParam int
}

type argKind uint8

const (
	argForeign argKind = iota
	argShareableOrNil
	argOwnedFresh
	argFunc
)

type argInfo struct {
	kind    argKind
	isNil   bool
	targets []calledFunc // non-empty when kind == argFunc
}

type specKey struct {
	callee   *ssa.Function
	call0    ssa.Instruction
	call1    ssa.Instruction
	argState string
}

type specResult struct {
	fresh       bool
	freshResult []bool
	leakParam   []bool
	links       []Link
}

func (r *specResult) isFreshResult(k int) bool {
	if r == nil {
		return false
	}
	if k >= 0 && k < len(r.freshResult) {
		return r.freshResult[k]
	}
	return r.fresh
}

func (r *specResult) leaks(i int) bool {
	if r == nil || i < 0 || i >= len(r.leakParam) {
		return true
	}
	return r.leakParam[i]
}

// isSamePkgFunc reports whether fn is a same-package function with an analyzable SSA body.
func (st *state) isSamePkgFunc(fn *ssa.Function) bool {
	if fn == nil || len(fn.Blocks) == 0 {
		return false
	}
	if st.ssa == nil || st.ssa.Pkg == nil {
		return false
	}
	if fn.Pkg != st.ssa.Pkg {
		return false
	}
	if fn.Synthetic != "" && !strings.HasPrefix(fn.Synthetic, "instantiation") {
		return false
	}
	return true
}

// =============================================================================
// Part 1: Same-package concurrency wrapper analysis (SAFE003-forkjoin & SAFE002)
// =============================================================================

// analyzeWrapper inspects whether same-package callee forwards callback parameter cbParam
// once (not in a loop, not escaped) to a goroutine or WaitGroup/errgroup barrier, up to
// call-string depth k <= maxSpecDepth.
func (st *state) analyzeWrapper(callee *ssa.Function, cbParam int) wrapperInfo {
	if !st.isSamePkgFunc(callee) || cbParam < 0 || cbParam >= len(callee.Params) {
		return wrapperInfo{}
	}
	if _, isSig := callee.Params[cbParam].Type().Underlying().(*types.Signature); !isSig {
		return wrapperInfo{}
	}
	key := wrapperKey{fn: callee, cbParam: cbParam}
	if st.specWrappers != nil {
		if info, ok := st.specWrappers[key]; ok {
			return info
		}
	}
	visiting := map[wrapperKey]bool{}
	info := st.analyzeWrapperDepth(callee, cbParam, 1, visiting)
	if st.specWrappers == nil {
		st.specWrappers = map[wrapperKey]wrapperInfo{}
	}
	st.specWrappers[key] = info
	return info
}

func (st *state) analyzeWrapperDepth(callee *ssa.Function, cbParam int, depth int, visiting map[wrapperKey]bool) wrapperInfo {
	if depth > maxSpecDepth || !st.isSamePkgFunc(callee) || cbParam < 0 || cbParam >= len(callee.Params) {
		return wrapperInfo{}
	}
	key := wrapperKey{fn: callee, cbParam: cbParam}
	if visiting[key] {
		return wrapperInfo{}
	}
	visiting[key] = true
	defer delete(visiting, key)

	cb := callee.Params[cbParam]
	// Collect all uses of cb, following a single-store capture cell if SSA boxed the param.
	var cbUses []ssa.Instruction
	var cbVals []ssa.Value
	cbVals = append(cbVals, cb)

	if refs := cb.Referrers(); refs != nil {
		for _, r := range *refs {
			switch x := r.(type) {
			case *ssa.DebugRef:
			case *ssa.BinOp:
				// Nil check (if fn == nil { return }) is safe.
				if x.Op != token.EQL && x.Op != token.NEQ {
					return wrapperInfo{}
				}
			case *ssa.ChangeType:
				cbVals = append(cbVals, x)
			case *ssa.Store:
				// SSA captures a parameter by allocating a local cell and storing the param once.
				alloc, ok := x.Addr.(*ssa.Alloc)
				if !ok || x.Val != cb || !isSingleStoreCell(alloc, x) {
					return wrapperInfo{}
				}
				// Collect uses of the cell (MakeClosure bindings and loads).
				if cellRefs := alloc.Referrers(); cellRefs != nil {
					for _, cr := range *cellRefs {
						if cr == x {
							continue
						}
						switch cx := cr.(type) {
						case *ssa.DebugRef:
						case *ssa.UnOp:
							if cx.Op != token.MUL {
								return wrapperInfo{}
							}
							cbVals = append(cbVals, cx)
						case *ssa.MakeClosure:
							cbUses = append(cbUses, cx)
						default:
							return wrapperInfo{}
						}
					}
				}
			default:
				cbUses = append(cbUses, r)
			}
		}
	}
	// Collect uses of derived values (ChangeType / cell loads).
	for _, v := range cbVals[1:] {
		if refs := v.Referrers(); refs != nil {
			for _, r := range *refs {
				switch x := r.(type) {
				case *ssa.DebugRef:
				case *ssa.BinOp:
					if x.Op != token.EQL && x.Op != token.NEQ {
						return wrapperInfo{}
					}
				default:
					cbUses = append(cbUses, r)
				}
			}
		}
	}

	// Require exactly one spawning/forwarding use of cb.
	if len(cbUses) != 1 {
		return wrapperInfo{}
	}
	useIns := cbUses[0]

	switch u := useIns.(type) {
	case *ssa.Go:
		if !slices.Contains(cbVals, u.Call.Value) || usedAsArgAny(u, cbVals, -1) {
			return wrapperInfo{}
		}
		if ssautil.ReachableAfter(u)(u) {
			return wrapperInfo{}
		}
		return wrapperInfo{kind: wrapperOneShot}

	case *ssa.MakeClosure:
		// cb is captured by an inner closure inside callee; check how that closure is spawned.
		return st.analyzeWrapperInnerClosure(callee, cbParam, u, depth, visiting)

	case *ssa.Call:
		if ssautil.ReachableAfter(u)(u) {
			return wrapperInfo{}
		}
		cc := u.Common()
		if cc.IsInvoke() {
			return wrapperInfo{}
		}
		// Check hardcoded one-shot spawner (e.g. wg.Go(fn), eg.Go(fn)).
		if sp, ok := spawnOf(u); ok && !sp.Repeated && slices.Contains(cbVals, sp.fn) && !usedAsArgAny(u, cbVals, sp.arg) {
			if sp.Wait != "" {
				if recv := sp.receiver(); recv != nil {
					if pIdx, fPath, ok := traceParamFieldPath(callee, recv); ok {
						return wrapperInfo{
							kind:   wrapperBarrier,
							target: waitTarget{paramIdx: pIdx, fieldPath: fPath, waitMethod: sp.Wait},
						}
					}
				}
			}
			return wrapperInfo{kind: wrapperOneShot}
		}
		// Check nested same-package wrapper (k <= 2).
		subCallee := cc.StaticCallee()
		if subCallee == nil || !st.isSamePkgFunc(subCallee) || depth >= maxSpecDepth {
			return wrapperInfo{}
		}
		subIdx := -1
		for i, a := range cc.Args {
			if slices.Contains(cbVals, a) {
				if subIdx >= 0 {
					return wrapperInfo{} // passed in multiple arg slots
				}
				subIdx = i
			}
		}
		if subIdx < 0 {
			return wrapperInfo{}
		}
		subInfo := st.analyzeWrapperDepth(subCallee, subIdx, depth+1, visiting)
		return mapSubWrapperTarget(callee, cc, subInfo)
	}
	return wrapperInfo{}
}

func (st *state) analyzeWrapperInnerClosure(callee *ssa.Function, cbParam int, innerMC *ssa.MakeClosure, depth int, visiting map[wrapperKey]bool) wrapperInfo {
	innerFn, ok := innerMC.Fn.(*ssa.Function)
	if !ok || innerFn == nil || len(innerFn.Blocks) == 0 {
		return wrapperInfo{}
	}
	// innerMC must be used at exactly one spawn instruction (not stored/escaped/returned).
	var spawnIns ssa.Instruction
	if refs := innerMC.Referrers(); refs != nil {
		for _, r := range *refs {
			if _, dbg := r.(*ssa.DebugRef); dbg {
				continue
			}
			if spawnIns != nil {
				return wrapperInfo{}
			}
			spawnIns = r
		}
	}
	if spawnIns == nil || ssautil.ReachableAfter(spawnIns)(spawnIns) {
		return wrapperInfo{}
	}

	// Find which FreeVar of innerFn corresponds to callee.Params[cbParam].
	cbFVIdx := -1
	for j, b := range innerMC.Bindings {
		if paramOfBinding(callee, b) == cbParam {
			if cbFVIdx >= 0 {
				return wrapperInfo{}
			}
			cbFVIdx = j
		}
	}
	if cbFVIdx < 0 || cbFVIdx >= len(innerFn.FreeVars) {
		return wrapperInfo{}
	}

	// Inside innerFn, verify cbFV is only called (not escaped/stored/re-spawned) and not in a loop.
	cbCalls, cbDefers, ok := verifyCallbackCallsInInner(innerFn.FreeVars[cbFVIdx])
	if !ok || len(cbCalls) == 0 {
		return wrapperInfo{}
	}

	switch s := spawnIns.(type) {
	case *ssa.Go:
		if s.Call.Value != innerMC || usedAsArg(s, innerMC, -1) {
			return wrapperInfo{}
		}
		// Check for WaitGroup barrier: Add(1) dominating s in callee + Done() after cbCalls in innerFn.
		if wt, ok := findWaitGroupBarrier(callee, innerMC, innerFn, s, cbCalls, cbDefers); ok {
			return wrapperInfo{kind: wrapperBarrier, target: wt}
		}
		return wrapperInfo{kind: wrapperOneShot}

	case *ssa.Call:
		cc := s.Common()
		if cc.IsInvoke() {
			return wrapperInfo{}
		}
		if sp, ok := spawnOf(s); ok && !sp.Repeated && sp.fn == innerMC && !usedAsArg(s, innerMC, sp.arg) {
			if sp.Wait != "" {
				if recv := sp.receiver(); recv != nil {
					if pIdx, fPath, ok := traceParamFieldPath(callee, recv); ok {
						return wrapperInfo{
							kind:   wrapperBarrier,
							target: waitTarget{paramIdx: pIdx, fieldPath: fPath, waitMethod: sp.Wait},
						}
					}
				}
			}
			return wrapperInfo{kind: wrapperOneShot}
		}
		// Nested same-package wrapper (k <= 2).
		subCallee := cc.StaticCallee()
		if subCallee == nil || !st.isSamePkgFunc(subCallee) || depth >= maxSpecDepth {
			return wrapperInfo{}
		}
		subIdx := -1
		for i, a := range cc.Args {
			if a == innerMC {
				if subIdx >= 0 {
					return wrapperInfo{}
				}
				subIdx = i
			}
		}
		if subIdx < 0 {
			return wrapperInfo{}
		}
		subInfo := st.analyzeWrapperDepth(subCallee, subIdx, depth+1, visiting)
		return mapSubWrapperTarget(callee, cc, subInfo)
	}
	return wrapperInfo{}
}

func mapSubWrapperTarget(callee *ssa.Function, cc *ssa.CallCommon, subInfo wrapperInfo) wrapperInfo {
	if subInfo.kind == wrapperNone {
		return wrapperInfo{}
	}
	if subInfo.kind == wrapperOneShot {
		return subInfo
	}
	if subInfo.target.paramIdx >= 0 && subInfo.target.paramIdx < len(cc.Args) {
		if pIdx, outerPath, ok := traceParamFieldPath(callee, cc.Args[subInfo.target.paramIdx]); ok {
			fullPath := append(slices.Clone(outerPath), subInfo.target.fieldPath...)
			return wrapperInfo{
				kind: wrapperBarrier,
				target: waitTarget{
					paramIdx:   pIdx,
					fieldPath:  fullPath,
					waitMethod: subInfo.target.waitMethod,
				},
			}
		}
	}
	return wrapperInfo{kind: wrapperOneShot}
}

// verifyCallbackCallsInInner checks that fv (a FreeVar holding the callback parameter, either
// directly or via a single-store cell) is only invoked synchronously (not in a loop, not stored,
// not escaped, not passed to another goroutine).
func verifyCallbackCallsInInner(fv *ssa.FreeVar) (calls []ssa.Instruction, defers []*ssa.Defer, ok bool) {
	var vals []ssa.Value
	// fv may be *func(...) (captured cell) or func(...) directly.
	if refs := fv.Referrers(); refs != nil {
		for _, r := range *refs {
			switch x := r.(type) {
			case *ssa.DebugRef:
			case *ssa.UnOp:
				if x.Op != token.MUL {
					return nil, nil, false
				}
				vals = append(vals, x)
			case *ssa.Call:
				if x.Common().Value != fv || usedAsArg(x, fv, -1) {
					return nil, nil, false
				}
				if ssautil.ReachableAfter(x)(x) {
					return nil, nil, false
				}
				calls = append(calls, x)
			case *ssa.Defer:
				if x.Common().Value != fv || usedAsArg(x, fv, -1) {
					return nil, nil, false
				}
				if ssautil.ReachableAfter(x)(x) {
					return nil, nil, false
				}
				calls = append(calls, x)
				defers = append(defers, x)
			default:
				return nil, nil, false
			}
		}
	}
	for _, v := range vals {
		if refs := v.Referrers(); refs != nil {
			for _, r := range *refs {
				switch x := r.(type) {
				case *ssa.DebugRef:
				case *ssa.BinOp:
					if x.Op != token.EQL && x.Op != token.NEQ {
						return nil, nil, false
					}
				case *ssa.Call:
					if x.Common().Value != v || usedAsArg(x, v, -1) {
						return nil, nil, false
					}
					if ssautil.ReachableAfter(x)(x) {
						return nil, nil, false
					}
					calls = append(calls, x)
				case *ssa.Defer:
					if x.Common().Value != v || usedAsArg(x, v, -1) {
						return nil, nil, false
					}
					if ssautil.ReachableAfter(x)(x) {
						return nil, nil, false
					}
					calls = append(calls, x)
					defers = append(defers, x)
				default:
					return nil, nil, false
				}
			}
		}
	}
	return calls, defers, len(calls) > 0
}

// findWaitGroupBarrier checks whether callee calls wg.Add(1) dominating spawnIns and innerFn
// calls wg.Done() cleanly after all cbCalls (either via defer wg.Done(), a deferred closure
// calling wg.Done(), or a post-call wg.Done()).
func findWaitGroupBarrier(callee *ssa.Function, innerMC *ssa.MakeClosure, innerFn *ssa.Function, spawnIns *ssa.Go, cbCalls []ssa.Instruction, cbDefers []*ssa.Defer) (waitTarget, bool) {
	type doneSite struct {
		ins      ssa.Instruction // instruction in innerFn (Defer or Call)
		paramIdx int
		fields   []int
	}
	var dones []doneSite

	recordDone := func(insInInner ssa.Instruction, wgVal ssa.Value, mc *ssa.MakeClosure) {
		pIdx, fPath, ok := traceInnerParamFieldPath(callee, mc, wgVal)
		if !ok {
			return
		}
		dones = append(dones, doneSite{ins: insInInner, paramIdx: pIdx, fields: fPath})
	}

	ssautil.ForEachInstr(innerFn, func(ins ssa.Instruction) {
		switch x := ins.(type) {
		case *ssa.Call:
			if isWaitGroupMethod(x.Common(), "(*sync.WaitGroup).Done") && len(x.Common().Args) > 0 {
				recordDone(x, x.Common().Args[0], innerMC)
			}
		case *ssa.Defer:
			cc := x.Common()
			if isWaitGroupMethod(cc, "(*sync.WaitGroup).Done") && len(cc.Args) > 0 {
				recordDone(x, cc.Args[0], innerMC)
				return
			}
			// Also recognize `defer func() { ... wg.Done() }()` inside the wrapper goroutine.
			if dmc, ok := cc.Value.(*ssa.MakeClosure); ok {
				if dfn, ok := dmc.Fn.(*ssa.Function); ok && len(dfn.Blocks) > 0 {
					ssautil.ForEachInstr(dfn, func(dins ssa.Instruction) {
						var dcc *ssa.CallCommon
						switch dx := dins.(type) {
						case *ssa.Call:
							dcc = dx.Common()
						case *ssa.Defer:
							dcc = dx.Common()
						}
						if dcc != nil && isWaitGroupMethod(dcc, "(*sync.WaitGroup).Done") && len(dcc.Args) > 0 {
							// Trace from dfn's FreeVar -> dmc.Bindings -> innerFn -> innerMC -> callee.
							if pIdx, fPath, ok := traceNestedInnerParamFieldPath(callee, innerMC, dmc, dcc.Args[0]); ok {
								dones = append(dones, doneSite{ins: x, paramIdx: pIdx, fields: fPath})
							}
						}
					})
				}
			}
		}
	})

	if len(dones) == 0 {
		return waitTarget{}, false
	}

	// Verify each Done runs cleanly after all callback calls, and matches a dominating Add(1) in callee.
	for _, d := range dones {
		if !releasedClean([]ssa.Instruction{d.ins}, cbCalls, cbDefers) {
			continue
		}
		// Look for a dominating Add(1) on the exact same (paramIdx, fields) in callee, with no
		// stray Done or negative Add in callee.
		var addCount int
		var badOp bool
		ssautil.ForEachInstr(callee, func(ins ssa.Instruction) {
			c, ok := ins.(*ssa.Call)
			if !ok {
				return
			}
			cc := c.Common()
			if len(cc.Args) == 0 {
				return
			}
			pIdx, fPath, ok := traceParamFieldPath(callee, cc.Args[0])
			if !ok || pIdx != d.paramIdx || !slices.Equal(fPath, d.fields) {
				return
			}
			if isWaitGroupMethod(cc, "(*sync.WaitGroup).Add") && len(cc.Args) >= 2 {
				kConst, ok := cc.Args[1].(*ssa.Const)
				if !ok || kConst.Value == nil || kConst.Int64() != 1 {
					badOp = true
					return
				}
				if ssautil.ReachableAfter(c)(c) || !ssautil.Dominates(c, spawnIns) {
					badOp = true
					return
				}
				addCount++
			} else if isWaitGroupMethod(cc, "(*sync.WaitGroup).Done") {
				badOp = true
			}
		})
		if !badOp && addCount == 1 {
			return waitTarget{
				paramIdx:   d.paramIdx,
				fieldPath:  d.fields,
				waitMethod: "(*sync.WaitGroup).Wait",
			}, true
		}
	}
	return waitTarget{}, false
}

func isWaitGroupMethod(cc *ssa.CallCommon, fullName string) bool {
	if cc == nil || cc.IsInvoke() {
		return false
	}
	callee := cc.StaticCallee()
	if callee == nil {
		return false
	}
	obj, ok := callee.Object().(*types.Func)
	return ok && obj.FullName() == fullName
}

func isSingleStoreCell(alloc *ssa.Alloc, store *ssa.Store) bool {
	if alloc == nil || alloc.Referrers() == nil {
		return false
	}
	for _, r := range *alloc.Referrers() {
		if r == store {
			continue
		}
		if stIns, ok := r.(*ssa.Store); ok && stIns.Addr == alloc {
			return false
		}
	}
	return true
}

func paramOfBinding(fn *ssa.Function, b ssa.Value) int {
	for i, p := range fn.Params {
		if b == p {
			return i
		}
	}
	if alloc, ok := b.(*ssa.Alloc); ok && alloc.Referrers() != nil {
		var found int = -1
		for _, r := range *alloc.Referrers() {
			stIns, ok := r.(*ssa.Store)
			if !ok || stIns.Addr != alloc {
				continue
			}
			if found >= 0 {
				return -1
			}
			for i, p := range fn.Params {
				if stIns.Val == p {
					found = i
					break
				}
			}
			if found < 0 {
				return -1
			}
		}
		return found
	}
	return -1
}

// traceParamFieldPath traces v in fn back to (paramIdx, fieldPath) through FieldAddr,
// ChangeType, and single-store local cells.
func traceParamFieldPath(fn *ssa.Function, v ssa.Value) (int, []int, bool) {
	base, fields := normalizeFieldPath(v)
	for i, p := range fn.Params {
		if base == p {
			return i, fields, true
		}
	}
	return -1, nil, false
}

// traceInnerParamFieldPath traces v inside innerFn back through innerMC.Bindings to callee's
// (paramIdx, fieldPath).
func traceInnerParamFieldPath(callee *ssa.Function, innerMC *ssa.MakeClosure, v ssa.Value) (int, []int, bool) {
	base, fields := normalizeFieldPath(v)
	fv, ok := base.(*ssa.FreeVar)
	if !ok {
		return -1, nil, false
	}
	innerFn, ok := innerMC.Fn.(*ssa.Function)
	if !ok {
		return -1, nil, false
	}
	fvIdx := slices.Index(innerFn.FreeVars, fv)
	if fvIdx < 0 || fvIdx >= len(innerMC.Bindings) {
		return -1, nil, false
	}
	bound := innerMC.Bindings[fvIdx]
	if pIdx := paramOfBinding(callee, bound); pIdx >= 0 {
		return pIdx, fields, true
	}
	if pIdx, outerFields, ok := traceParamFieldPath(callee, bound); ok {
		return pIdx, append(outerFields, fields...), true
	}
	return -1, nil, false
}

func traceNestedInnerParamFieldPath(callee *ssa.Function, outerMC, innerMC *ssa.MakeClosure, v ssa.Value) (int, []int, bool) {
	base, fields := normalizeFieldPath(v)
	fv, ok := base.(*ssa.FreeVar)
	if !ok {
		return -1, nil, false
	}
	innerFn, ok := innerMC.Fn.(*ssa.Function)
	if !ok {
		return -1, nil, false
	}
	fvIdx := slices.Index(innerFn.FreeVars, fv)
	if fvIdx < 0 || fvIdx >= len(innerMC.Bindings) {
		return -1, nil, false
	}
	pIdx, outerFields, ok := traceInnerParamFieldPath(callee, outerMC, innerMC.Bindings[fvIdx])
	if !ok {
		return -1, nil, false
	}
	return pIdx, append(outerFields, fields...), true
}

// normalizeFieldPath strips FieldAddr, ChangeType, and single-store cell loads from v, returning
// the underlying base value and the sequence of struct field indices (outermost first).
func normalizeFieldPath(v ssa.Value) (ssa.Value, []int) {
	var revFields []int
	seen := map[ssa.Value]bool{}
	for v != nil && !seen[v] {
		seen[v] = true
		switch x := v.(type) {
		case *ssa.FieldAddr:
			revFields = append(revFields, x.Field)
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		case *ssa.UnOp:
			if x.Op != token.MUL {
				goto done
			}
			// Follow single-store parameter/local cell loads, or FreeVar cell loads.
			switch ptr := x.X.(type) {
			case *ssa.Alloc:
				if sv := singleStoreVal(ptr); sv != nil {
					v = sv
					continue
				}
				goto done
			case *ssa.FreeVar:
				// FreeVar of type *T holds the captured cell; unwrap the deref to the FreeVar.
				v = ptr
				continue
			default:
				goto done
			}
		default:
			goto done
		}
	}
done:
	if len(revFields) > 1 {
		slices.Reverse(revFields)
	}
	return v, revFields
}

func singleStoreVal(alloc *ssa.Alloc) ssa.Value {
	if alloc == nil || alloc.Referrers() == nil {
		return nil
	}
	var val ssa.Value
	for _, r := range *alloc.Referrers() {
		if stIns, ok := r.(*ssa.Store); ok && stIns.Addr == alloc {
			if val != nil {
				return nil
			}
			val = stIns.Val
		}
	}
	return val
}

func usedAsArgAny(ins ssa.Instruction, vals []ssa.Value, skip int) bool {
	c, ok := ins.(ssa.CallInstruction)
	if !ok {
		return false
	}
	for i, a := range c.Common().Args {
		if i != skip && slices.Contains(vals, a) {
			return true
		}
	}
	return false
}

// specializedJoins computes fork-join points for a transfer whose baseline check produced
// SAFE003-forkjoin and whose instruction is a call to a same-package concurrency wrapper.
func (st *state) specializedJoins(g *graph, t transfer) map[ssa.Instruction]bool {
	callIns, ok := t.instr.(*ssa.Call)
	if !ok || callIns.Common().IsInvoke() {
		return nil
	}
	if st.specJoins != nil {
		if j, cached := st.specJoins[t.instr]; cached {
			return j
		}
	}
	j := st.computeSpecializedJoins(g, callIns, t)
	if st.specJoins == nil {
		st.specJoins = map[ssa.Instruction]map[ssa.Instruction]bool{}
	}
	st.specJoins[t.instr] = j
	return j
}

func (st *state) computeSpecializedJoins(g *graph, callIns *ssa.Call, t transfer) map[ssa.Instruction]bool {
	cc := callIns.Common()
	callee := cc.StaticCallee()
	if !st.isSamePkgFunc(callee) || t.index < 0 || t.index >= len(cc.Args) {
		return nil
	}
	wi := st.analyzeWrapper(callee, t.index)
	if wi.kind == wrapperNone {
		return nil
	}

	mc, ok := t.v.(*ssa.MakeClosure)
	if !ok {
		return nil
	}
	// Verify mc is used only at callIns (in slot t.index).
	if !soleUseAtCall(mc, callIns, t.index) {
		return nil
	}
	f, ok := mc.Fn.(*ssa.Function)
	if !ok || f == nil {
		return nil
	}

	// Verify the callback closure neither escapes nor transfers any captured memory (preserves C2).
	var roots []ssa.Value
	for j, b := range mc.Bindings {
		if g.val(b) != nil && j < len(f.FreeVars) {
			roots = append(roots, f.FreeVars[j])
		}
	}
	if len(roots) == 0 {
		return nil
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
				return nil
			}
		}
	}

	var out map[ssa.Instruction]bool
	join := func(ins ssa.Instruction) {
		if out == nil {
			out = map[ssa.Instruction]bool{}
		}
		out[ins] = true
	}

	// 1. Barrier join (WaitGroup.Wait / errgroup.Group.Wait on matching receiver/field path).
	if wi.kind == wrapperBarrier && wi.target.paramIdx >= 0 && wi.target.paramIdx < len(cc.Args) {
		baseArg, baseFields := normalizeFieldPath(cc.Args[wi.target.paramIdx])
		fullFields := append(slices.Clone(baseFields), wi.target.fieldPath...)
		for _, w := range st.matchingWaitCalls(g.fn, baseArg, fullFields, wi.target.waitMethod) {
			join(w)
		}
	}

	// 2. Captured sync object (local channel / local WaitGroup) when wrapper call is outside a loop.
	if !ssautil.ReachableAfter(callIns)(callIns) {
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
					if d, ok := ins.(*ssa.Defer); ok {
						defers = append(defers, d)
					}
					return
				}
			}
		})
		for _, b := range mc.Bindings {
			so := syncObjectWithSpawn(st, g.fn, b, callIns)
			if so == nil {
				continue
			}
			rels := so.releases[f]
			if len(rels) == 0 || !releasedClean(rels, accesses, defers) {
				continue
			}
			if so.isChan && len(so.releases) != 1 {
				continue
			}
			for _, a := range so.acquires {
				join(a)
			}
		}
	}

	return out
}

func soleUseAtCall(mc *ssa.MakeClosure, callIns *ssa.Call, slot int) bool {
	if mc == nil || mc.Referrers() == nil {
		return false
	}
	seen := false
	for _, r := range *mc.Referrers() {
		if _, dbg := r.(*ssa.DebugRef); dbg {
			continue
		}
		if r != callIns || seen || usedAsArg(r, mc, slot) {
			return false
		}
		seen = true
	}
	return seen
}

// matchingWaitCalls returns all non-deferred calls in fn that wait on (baseVal, fieldPath) via
// waitMethod, including 1-level same-package wait helpers (e.g. r.waitShutdown()).
func (st *state) matchingWaitCalls(fn *ssa.Function, baseVal ssa.Value, fieldPath []int, waitMethod string) []ssa.Instruction {
	var out []ssa.Instruction
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		c, ok := ins.(*ssa.Call)
		if !ok || c.Common().IsInvoke() || len(c.Common().Args) == 0 {
			return
		}
		cc := c.Common()
		callee := cc.StaticCallee()
		if callee == nil {
			return
		}
		// Direct Wait call: e.g. wg.Wait() or r.routinesGroup.Wait().
		if obj, ok := callee.Object().(*types.Func); ok && obj.FullName() == waitMethod {
			rb, rf := normalizeFieldPath(cc.Args[0])
			if rb == baseVal && slices.Equal(rf, fieldPath) {
				out = append(out, c)
			}
			return
		}
		// 1-level same-package wait helper: e.g. r.waitShutdown() calling r.routinesGroup.Wait().
		if st.isSamePkgFunc(callee) {
			if st.isWaitHelperFor(callee, cc, baseVal, fieldPath, waitMethod) {
				out = append(out, c)
			}
		}
	})
	return out
}

func (st *state) isWaitHelperFor(helper *ssa.Function, cc *ssa.CallCommon, baseVal ssa.Value, fieldPath []int, waitMethod string) bool {
	// Helper must unconditionally (on every path to return, i.e., post-dominated or in entry block)
	// call waitMethod on the matching parameter/field path.
	if len(helper.Blocks) == 0 {
		return false
	}
	// Check entry block (dominates all returns) for a direct Wait call on the matching target.
	for _, ins := range helper.Blocks[0].Instrs {
		c, ok := ins.(*ssa.Call)
		if !ok || c.Common().IsInvoke() || len(c.Common().Args) == 0 {
			continue
		}
		if !isWaitGroupMethod(c.Common(), waitMethod) {
			continue
		}
		pIdx, hFields, ok := traceParamFieldPath(helper, c.Common().Args[0])
		if !ok || pIdx < 0 || pIdx >= len(cc.Args) {
			continue
		}
		ab, af := normalizeFieldPath(cc.Args[pIdx])
		full := append(slices.Clone(af), hFields...)
		if ab == baseVal && slices.Equal(full, fieldPath) {
			return true
		}
	}
	return false
}

// closureIsOneShotWrapperBody reports whether fn is an anonymous closure whose every MakeClosure
// in its parent is started once by a go statement, hardcoded one-shot spawner, or same-package
// one-shot concurrency wrapper (wrapperOneShot / wrapperBarrier).
func (st *state) closureIsOneShotWrapperBody(fn *ssa.Function) bool {
	parent := fn.Parent()
	if parent == nil || len(fn.FreeVars) == 0 {
		return false
	}
	seen := false
	for _, b := range parent.Blocks {
		for _, ins := range b.Instrs {
			mc, ok := ins.(*ssa.MakeClosure)
			if !ok || mc.Fn != fn {
				continue
			}
			seen = true
			if mc.Referrers() == nil {
				return false
			}
			for _, r := range *mc.Referrers() {
				if _, dbg := r.(*ssa.DebugRef); dbg {
					continue
				}
				if sp, ok := spawnOf(r); ok && sp.fn == mc && !sp.Repeated && !usedAsArg(r, mc, sp.arg) {
					continue
				}
				callIns, ok := r.(*ssa.Call)
				if !ok || callIns.Common().IsInvoke() {
					return false
				}
				cc := callIns.Common()
				callee := cc.StaticCallee()
				if !st.isSamePkgFunc(callee) {
					return false
				}
				slot := -1
				for i, a := range cc.Args {
					if a == mc {
						if slot >= 0 {
							return false
						}
						slot = i
					}
				}
				if slot < 0 {
					return false
				}
				wi := st.analyzeWrapper(callee, slot)
				if wi.kind == wrapperNone {
					return false
				}
			}
		}
	}
	return seen
}

// =============================================================================
// Part 2: Demand-driven bounded k-CFA specializer for SAFE002 (local factories)
// =============================================================================

// specializeClearsNotOwned is called from checkTransfer ONLY when baseline SAFE002 would fire
// (len(foreign) > 0). It returns (clearNotOwned, clearedCalls) where clearNotOwned is true iff
// every evForeign event in foreign is proven safe by bounded k-CFA specialization (k <= 2,
// <= 8 contexts per callee), and clearedCalls records the call instructions whose specialized
// analysis succeeded (so any matching evEscape from those exact calls can also be re-checked).
func (st *state) specializeClearsNotOwned(g *graph, t transfer, reg map[*node]bool, foreign []event) (bool, map[ssa.Instruction]*specResult) {
	if len(foreign) == 0 {
		return false, nil
	}

	// Fast check: is there any same-package call, dynamic call, or closure capture involved?
	// Also handle the case where t.v is a same-package call result whose baseline Link merged it
	// with a foreign parameter (e.g. Clone / getRPCHeader).
	if st.checkSpuriousLinkFactory(g, t, foreign) {
		return true, nil
	}

	var clearedCalls map[ssa.Instruction]*specResult
	var oneShotClosureChecked bool
	var oneShotClosureOK bool

	for _, e := range foreign {
		// Case 1: evForeign on a FreeVar of a closure passed to a one-shot same-package wrapper.
		if e.free >= 0 && e.instr == nil {
			if !oneShotClosureChecked {
				oneShotClosureChecked = true
				oneShotClosureOK = st.closureIsOneShotWrapperBody(g.fn)
			}
			if oneShotClosureOK {
				continue
			}
			return false, nil
		}

		// Case 1b: evForeign on a forwarded callback parameter captured by a wrapper's inner
		// goroutine closure (e.g. SafeGoWG's `go func() { defer wg.Done(); fn() }()`): every
		// caller of g.fn already checks ownership of the callback at the call site via sum.spawns.
		if e.param >= 0 && e.instr == nil && e.param < len(g.fn.Params) {
			if _, isSig := g.fn.Params[e.param].Type().Underlying().(*types.Signature); isSig {
				if st.summary(g.fn).spawns(e.param) && st.analyzeWrapper(g.fn, e.param).kind != wrapperNone {
					continue
				}
			}
		}

		// Case 2: evForeign from a *ssa.Call result (not known to return a fresh value).
		callIns, ok := e.instr.(*ssa.Call)
		if !ok || callIns.Common().IsInvoke() {
			return false, nil
		}
		spec, ok := st.verifyCallResultFresh(g, callIns, reg)
		if !ok {
			return false, nil
		}
		if spec != nil {
			if clearedCalls == nil {
				clearedCalls = map[ssa.Instruction]*specResult{}
			}
			clearedCalls[callIns] = spec
		}
	}

	return true, clearedCalls
}

// checkSpuriousLinkFactory checks if t.v directly originates from a same-package call (such as
// Clone or getRPCHeader) whose baseline summary linked its result to a foreign argument (e.g. via
// append([]byte(nil), src...)), whereas k-CFA specialization proves the result is fresh with no
// link to any foreign argument and t.v is not otherwise mixed with foreign memory in g.
func (st *state) checkSpuriousLinkFactory(g *graph, t transfer, foreign []event) bool {
	callIns, resIdx := directCallResult(t.v)
	if callIns == nil || callIns.Common().IsInvoke() {
		return false
	}
	cc := callIns.Common()
	callee := cc.StaticCallee()
	if !st.isSamePkgFunc(callee) {
		return false
	}
	// Only relevant when baseline summary linked the result to a parameter.
	baseSum := st.summary(callee)
	resPos := len(callee.Params) + resIdx
	hasResultLink := false
	for _, l := range baseSum.links {
		if l.A == resPos || l.B == resPos {
			hasResultLink = true
			break
		}
	}
	if !hasResultLink {
		return false
	}
	// Specialize the call and check that the result is fresh and NOT linked to any foreign arg.
	args := st.callerArgInfos(g, callIns, cc)
	spec := st.specializeCall(callee, callIns, cc, args, [2]ssa.Instruction{callIns, nil}, 1)
	if spec == nil || !spec.isFreshResult(resIdx) {
		return false
	}
	if specLinksResultToForeign(spec, len(callee.Params), resIdx, args) {
		return false
	}
	// Soundness check: verify that in the caller, the call result itself is not mixed with any
	// foreign memory (e.g., via a Store of a foreign pointer, Phi, or escaping call).
	return st.callResultUnmixedInCaller(g, t.v, callIns, t.instr)
}

func directCallResult(v ssa.Value) (*ssa.Call, int) {
	for v != nil {
		switch x := v.(type) {
		case *ssa.Call:
			return x, 0
		case *ssa.Extract:
			if c, ok := x.Tuple.(*ssa.Call); ok {
				return c, x.Index
			}
			return nil, 0
		case *ssa.ChangeType:
			v = x.X
		case *ssa.Convert:
			v = x.X
		case *ssa.MakeInterface:
			v = x.X
		default:
			return nil, 0
		}
	}
	return nil, 0
}

// callResultUnmixedInCaller verifies that res (the result of callIns, transferred at transferIns)
// has no other uses in g that could attach foreign memory to it (conservative whitelist).
func (st *state) callResultUnmixedInCaller(g *graph, res ssa.Value, callIns, transferIns ssa.Instruction) bool {
	seen := map[ssa.Value]bool{}
	var check func(v ssa.Value) bool
	check = func(v ssa.Value) bool {
		if v == nil || seen[v] {
			return true
		}
		seen[v] = true
		refs := v.Referrers()
		if refs == nil {
			return false
		}
		for _, r := range *refs {
			if r == transferIns || r == callIns {
				continue
			}
			switch x := r.(type) {
			case *ssa.DebugRef:
			case *ssa.FieldAddr:
				if !check(x) {
					return false
				}
			case *ssa.IndexAddr:
				if !check(x) {
					return false
				}
			case *ssa.UnOp:
				if x.Op == token.MUL {
					// Reading from res does not inject foreign memory into res.
					continue
				}
				return false
			case *ssa.Store:
				if x.Addr == v {
					// Storing a shareable value into res is safe; storing a non-shareable value
					// might inject foreign memory unless it's proven owned.
					if g.val(x.Val) != nil {
						return false
					}
					continue
				}
				return false
			case *ssa.ChangeType:
				if !check(x) {
					return false
				}
			case *ssa.MakeInterface:
				if !check(x) {
					return false
				}
			default:
				return false
			}
		}
		return true
	}
	return check(res)
}

func (st *state) verifyCallResultFresh(g *graph, callIns *ssa.Call, reg map[*node]bool) (*specResult, bool) {
	cc := callIns.Common()
	// Determine which result indices of callIns are in reg.
	resIndices := resultIndicesInRegion(g, callIns, reg)
	if len(resIndices) == 0 {
		resIndices = []int{0}
	}

	args := st.callerArgInfos(g, callIns, cc)

	if callee := cc.StaticCallee(); callee != nil {
		if !st.isSamePkgFunc(callee) {
			return nil, false
		}
		spec := st.specializeCall(callee, callIns, cc, args, [2]ssa.Instruction{callIns, nil}, 1)
		if spec == nil {
			return nil, false
		}
		for _, k := range resIndices {
			if !spec.isFreshResult(k) || specLinksResultToForeign(spec, len(callee.Params), k, args) {
				return nil, false
			}
		}
		return spec, true
	}

	// Dynamic call whose targets are all known same-package functions.
	targets, all := st.calledFunctions(g.fn, cc.Value)
	if !all || len(targets) == 0 {
		return nil, false
	}
	for _, tgt := range targets {
		if !st.isSamePkgFunc(tgt.fn) {
			return nil, false
		}
		spec := st.specializeCall(tgt.fn, callIns, cc, args, [2]ssa.Instruction{callIns, nil}, 1)
		if spec == nil {
			return nil, false
		}
		for _, k := range resIndices {
			if !spec.isFreshResult(k) || specLinksResultToForeign(spec, len(tgt.fn.Params), k, args) {
				return nil, false
			}
		}
	}
	return nil, true
}

func resultIndicesInRegion(g *graph, callIns *ssa.Call, reg map[*node]bool) []int {
	if callIns.Common().Signature().Results().Len() <= 1 {
		return []int{0}
	}
	var out []int
	if callIns.Referrers() != nil {
		for _, r := range *callIns.Referrers() {
			if ext, ok := r.(*ssa.Extract); ok && ext.Tuple == callIns {
				if n := g.nodes[ext]; n != nil && reg[n.find()] {
					if !slices.Contains(out, ext.Index) {
						out = append(out, ext.Index)
					}
				}
			}
		}
	}
	slices.Sort(out)
	return out
}

func specLinksResultToForeign(spec *specResult, nParams, resIdx int, args []argInfo) bool {
	resPos := nParams + resIdx
	for _, l := range spec.links {
		other := -1
		if l.A == resPos && l.B < nParams {
			other = l.B
		} else if l.B == resPos && l.A < nParams {
			other = l.A
		}
		if other >= 0 && other < len(args) {
			if args[other].kind == argForeign {
				return true
			}
		}
	}
	return false
}

// callerArgInfos classifies each argument at callIns in caller g.
func (st *state) callerArgInfos(g *graph, callIns ssa.Instruction, cc *ssa.CallCommon) []argInfo {
	infos := make([]argInfo, len(cc.Args))
	for i, a := range cc.Args {
		infos[i] = st.classifyArgInGraph(g, callIns, a)
	}
	return infos
}

func (st *state) classifyArgInGraph(g *graph, callIns ssa.Instruction, a ssa.Value) argInfo {
	if a == nil {
		return argInfo{kind: argShareableOrNil, isNil: true}
	}
	if c, ok := a.(*ssa.Const); ok {
		return argInfo{kind: argShareableOrNil, isNil: c.IsNil()}
	}
	if _, ok := a.(*ssa.Builtin); ok {
		return argInfo{kind: argShareableOrNil}
	}
	// Concrete function or closure argument.
	if _, isSig := a.Type().Underlying().(*types.Signature); isSig {
		if targets, all := st.resolveFuncArgTargets(g.fn, a); all && len(targets) > 0 {
			return argInfo{kind: argFunc, targets: targets}
		}
		return argInfo{kind: argForeign}
	}
	// Variadic slice of option functions (e.g. opts ...func(*T)).
	if sl, isSlice := a.Type().Underlying().(*types.Slice); isSlice {
		if _, elemIsSig := sl.Elem().Underlying().(*types.Signature); elemIsSig {
			if targets, ok := resolveVarargsFuncSlice(a); ok {
				if len(targets) == 0 {
					return argInfo{kind: argShareableOrNil, isNil: true}
				}
				return argInfo{kind: argFunc, targets: targets}
			}
		}
	}
	n := g.val(a)
	if n == nil {
		return argInfo{kind: argShareableOrNil}
	}
	// Check if a's region in g has no foreign events and no escape events from other instructions.
	for c := range g.region(n) {
		for _, e := range c.events {
			switch e.kind {
			case evForeign:
				if e.instr != callIns {
					return argInfo{kind: argForeign}
				}
			case evEscape:
				if e.instr != callIns {
					return argInfo{kind: argForeign}
				}
			}
		}
	}
	return argInfo{kind: argOwnedFresh}
}

func (st *state) resolveFuncArgTargets(fn *ssa.Function, v ssa.Value) ([]calledFunc, bool) {
	switch x := v.(type) {
	case *ssa.Function:
		return []calledFunc{{fn: x}}, true
	case *ssa.MakeClosure:
		if f, ok := x.Fn.(*ssa.Function); ok {
			return []calledFunc{{fn: f, mc: x}}, true
		}
		return nil, false
	case *ssa.ChangeType:
		return st.resolveFuncArgTargets(fn, x.X)
	}
	return st.calledFunctions(fn, v)
}

// resolveVarargsFuncSlice extracts concrete function/closure targets stored into a fresh
// compiler-generated varargs slice (e.g. New(opt1, opt2)).
func resolveVarargsFuncSlice(v ssa.Value) ([]calledFunc, bool) {
	if c, ok := v.(*ssa.Const); ok && c.IsNil() {
		return nil, true
	}
	sl, ok := v.(*ssa.Slice)
	if !ok {
		return nil, false
	}
	alloc, ok := sl.X.(*ssa.Alloc)
	if !ok || alloc.Referrers() == nil {
		return nil, false
	}
	var targets []calledFunc
	for _, r := range *alloc.Referrers() {
		switch x := r.(type) {
		case *ssa.DebugRef, *ssa.Slice:
		case *ssa.IndexAddr:
			if x.Referrers() == nil {
				return nil, false
			}
			for _, ir := range *x.Referrers() {
				stIns, ok := ir.(*ssa.Store)
				if !ok || stIns.Addr != x {
					return nil, false
				}
				switch sv := stIns.Val.(type) {
				case *ssa.Function:
					targets = append(targets, calledFunc{fn: sv})
				case *ssa.MakeClosure:
					f, ok := sv.Fn.(*ssa.Function)
					if !ok {
						return nil, false
					}
					targets = append(targets, calledFunc{fn: f, mc: sv})
				case *ssa.Const:
					if !sv.IsNil() {
						return nil, false
					}
				default:
					return nil, false
				}
			}
		default:
			return nil, false
		}
	}
	return targets, true
}

func encodeArgState(args []argInfo) string {
	var b strings.Builder
	for i, a := range args {
		if i > 0 {
			b.WriteByte(';')
		}
		switch a.kind {
		case argForeign:
			b.WriteByte('F')
		case argShareableOrNil:
			if a.isNil {
				b.WriteByte('N')
			} else {
				b.WriteByte('S')
			}
		case argOwnedFresh:
			b.WriteByte('O')
		case argFunc:
			b.WriteByte('C')
			for _, t := range a.targets {
				b.WriteByte(',')
				if t.fn != nil {
					b.WriteString(t.fn.String())
				}
			}
		}
	}
	return b.String()
}

// specializeCall computes (or retrieves from cache) a specialized summary for callee under
// (callString, args) up to depth <= maxSpecDepth and <= maxSpecContextsPerCallee contexts.
func (st *state) specializeCall(callee *ssa.Function, callIns ssa.Instruction, cc *ssa.CallCommon, args []argInfo, callString [2]ssa.Instruction, depth int) *specResult {
	if depth > maxSpecDepth || !st.isSamePkgFunc(callee) {
		return nil
	}
	if st.specActive != nil && st.specActive[callee] {
		return nil // recursive beyond current call chain: fall back to baseline
	}

	key := specKey{
		callee:   callee,
		call0:    callString[0],
		call1:    callString[1],
		argState: encodeArgState(args),
	}
	if st.specCache != nil {
		if res, ok := st.specCache[key]; ok {
			return res
		}
	}

	// Enforce strict per-callee specialization budget (8 contexts per callee).
	if st.specCounts != nil && st.specCounts[callee] >= maxSpecContextsPerCallee {
		return nil
	}

	if st.specCache == nil {
		st.specCache = map[specKey]*specResult{}
	}
	if st.specCounts == nil {
		st.specCounts = map[*ssa.Function]int{}
	}
	if st.specActive == nil {
		st.specActive = map[*ssa.Function]bool{}
	}

	st.specCounts[callee]++
	st.specActive[callee] = true
	res := st.buildSpecializedResult(callee, args, callString, depth)
	delete(st.specActive, callee)

	st.specCache[key] = res
	return res
}

// buildSpecializedResult constructs a specialized Steensgaard graph for callee using the
// caller's concrete argument ownership, freshness, nilness, and closure bindings, and summarizes
// its freshness, leaks, and parameter-to-result links.
func (st *state) buildSpecializedResult(fn *ssa.Function, args []argInfo, callString [2]ssa.Instruction, depth int) *specResult {
	sg := &specGraph{
		graph: &graph{
			st:         st,
			fn:         fn,
			nodes:      map[ssa.Value]*node{},
			idx:        map[ssa.Instruction]int{},
			regions:    map[*node]map[*node]bool{},
			regionVals: map[*node][]ssa.Value{},
		},
		args:       args,
		callString: callString,
		depth:      depth,
	}
	for _, b := range fn.Blocks {
		for i, ins := range b.Instrs {
			sg.idx[ins] = i
			if d, ok := ins.(*ssa.Defer); ok {
				sg.defers = append(sg.defers, d)
			}
		}
	}
	sg.final = finalCells(st, fn)
	sg.ownedFree = closureIsGoroutineBody(fn)
	for i, p := range fn.Params {
		n := sg.val(p)
		if n == nil || st.isIsoParam(p) {
			continue
		}
		if i < len(args) && args[i].kind == argShareableOrNil {
			continue
		}
		n.events = append(n.events, event{kind: evForeign, pos: p.Pos(), desc: "parameter " + p.Name(), param: i, free: -1})
	}
	for i, fv := range fn.FreeVars {
		n := sg.val(fv)
		if n == nil || sg.ownedFree {
			continue
		}
		n.events = append(n.events, event{kind: evForeign, pos: fv.Pos(), desc: "captured variable " + fv.Name(), param: -1, free: i})
	}
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			sg.specInstr(ins)
		}
	}
	sum := summarise(fn, sg.graph, st)
	return &specResult{
		fresh:       sum.fresh,
		freshResult: sum.freshResult,
		leakParam:   sum.leakParam,
		links:       sum.links,
	}
}

type specGraph struct {
	*graph
	args       []argInfo
	callString [2]ssa.Instruction
	depth      int
}

func (sg *specGraph) specInstr(ins ssa.Instruction) {
	switch x := ins.(type) {
	case *ssa.Call:
		sg.specCall(x, x.Common(), x)
		return
	case *ssa.Defer:
		sg.specCall(x, x.Common(), nil)
		return
	}
	sg.graph.instr(ins)
}

func (sg *specGraph) specCall(ins ssa.Instruction, cc *ssa.CallCommon, result ssa.Value) {
	if cc.IsInvoke() {
		sg.graph.call(ins, cc, result)
		return
	}
	if b, ok := cc.Value.(*ssa.Builtin); ok {
		sg.specBuiltin(ins, b, cc.Args, result)
		return
	}
	callee := cc.StaticCallee()
	if callee == nil {
		// Check if the dynamic callee traces to a parameter bound to concrete closures or nil.
		if pIdx, isSliceElem := sg.paramIndexOfCallable(cc.Value); pIdx >= 0 && pIdx < len(sg.args) {
			ai := sg.args[pIdx]
			if ai.kind == argShareableOrNil && ai.isNil {
				// Known nil callback (or empty variadic option slice): cannot execute.
				if result != nil {
					sg.val(result)
				}
				return
			}
			if ai.kind == argFunc && len(ai.targets) > 0 {
				_ = isSliceElem
				sg.specCallOfTargets(ins, cc, result, ai.targets)
				return
			}
		}
		sg.graph.call(ins, cc, result)
		return
	}
	if isCapMove(callee) || isCapBorrowHelper(callee) {
		sg.graph.call(ins, cc, result)
		return
	}
	// Static call to a same-package function: if depth < maxSpecDepth and baseline summary is
	// pessimistic/non-fresh or leaks an arg, try recursive specialization at depth + 1.
	baseSum := sg.st.summary(callee)
	if sg.st.isSamePkgFunc(callee) && sg.depth < maxSpecDepth && (!baseSum.fresh || slices.Contains(baseSum.leakParam, true) || len(baseSum.links) > 0) {
		subArgs := sg.subArgInfos(ins, cc)
		nextCS := sg.callString
		if sg.depth < len(nextCS) {
			nextCS[sg.depth] = ins
		}
		if spec := sg.st.specializeCall(callee, ins, cc, subArgs, nextCS, sg.depth+1); spec != nil {
			sg.applySpecResult(ins, cc, callee, result, baseSum, spec)
			return
		}
	}
	sg.graph.call(ins, cc, result)
}

func (sg *specGraph) specBuiltin(ins ssa.Instruction, b *ssa.Builtin, args []ssa.Value, result ssa.Value) {
	if b.Name() == "append" && result != nil && len(args) >= 1 {
		// append(dst, src...) copies elements into dst's backing array (or a newly allocated
		// array). When the element type is shareable (e.g. byte, int, string), copying elements
		// never aliases src — only dst can alias result.
		if sg.st.cls.Shareable(elemType(args[0].Type())) {
			sg.join(result, args[0])
			return
		}
	}
	sg.graph.builtin(ins, b, args, result)
}

func (sg *specGraph) specCallOfTargets(ins ssa.Instruction, cc *ssa.CallCommon, result ssa.Value, targets []calledFunc) {
	published, rc, hasContract := sg.applyCallContract(ins, cc)
	if sg.depth < maxSpecDepth {
		// Try specializing each concrete target at depth + 1.
		subArgs := sg.subArgInfos(ins, cc)
		nextCS := sg.callString
		if sg.depth < len(nextCS) {
			nextCS[sg.depth] = ins
		}
		allSpec := true
		specs := make([]*specResult, len(targets))
		for k, t := range targets {
			if !sg.st.isSamePkgFunc(t.fn) {
				allSpec = false
				break
			}
			sp := sg.st.specializeCall(t.fn, ins, cc, subArgs, nextCS, sg.depth+1)
			if sp == nil {
				allSpec = false
				break
			}
			specs[k] = sp
		}
		if allSpec {
			sg.applySpecTargets(ins, cc, result, targets, specs, published, rc, hasContract)
			return
		}
	}
	sg.callOfKnown(ins, cc, result, targets, published, rc, hasContract)
}

func (sg *specGraph) applySpecTargets(ins ssa.Instruction, cc *ssa.CallCommon, result ssa.Value, targets []calledFunc, specs []*specResult, published map[int]bool, rc resolvedCallContract, hasContract bool) {
	for k, sp := range specs {
		baseSum := sg.st.summary(targets[k].fn)
		synth := &summary{
			leakParam:   sp.leakParam,
			isoParam:    baseSum.isoParam,
			spawnParam:  baseSum.spawnParam,
			writeParam:  baseSum.writeParam,
			fresh:       sp.fresh,
			freshResult: sp.freshResult,
			links:       sp.links,
		}
		sg.link(cc, synth, result, nil, published, rc)
	}
	for i, a := range cc.Args {
		an := sg.val(a)
		if an == nil {
			continue
		}
		if published[i] {
			if rc.alsoEscapes(i) {
				sg.add(an, ev(evEscape, ins, "passed to a dynamic function call"))
			}
			continue
		}
		leaks := false
		writes := false
		for k, sp := range specs {
			baseSum := sg.st.summary(targets[k].fn)
			if baseSum.isIso(i) || baseSum.spawns(i) || sp.leaks(i) {
				leaks = true
			}
			if baseSum.writes(i) {
				writes = true
			}
		}
		if leaks {
			sg.add(an, ev(evEscape, ins, "passed to a specialized callback"))
		}
		if writes && (!hasContract || !rc.suppressWrite) {
			sg.written(ins, a, "passed to a specialized callback, which may write it")
		}
	}
	if result == nil {
		return
	}
	fresh := func(k int) bool {
		for _, sp := range specs {
			if !sp.isFreshResult(k) {
				return false
			}
		}
		return true
	}
	if cc.Signature().Results().Len() > 1 && result.Referrers() != nil {
		for _, r := range *result.Referrers() {
			if ext, ok := r.(*ssa.Extract); ok && ext.Tuple == result && !fresh(ext.Index) && !(ext.Index == 0 && hasContract && rc.freshResult) {
				sg.add(sg.val(ext), ev(evForeign, ins, "result of a specialized callback"))
			}
		}
	} else if !fresh(0) && (!hasContract || !rc.freshResult) {
		sg.add(sg.val(result), ev(evForeign, ins, "result of a specialized callback"))
	}
}

func (sg *specGraph) applySpecResult(ins ssa.Instruction, cc *ssa.CallCommon, callee *ssa.Function, result ssa.Value, baseSum *summary, spec *specResult) {
	published, rc, hasContract := sg.applyCallContract(ins, cc)
	synth := &summary{
		leakParam:   spec.leakParam,
		isoParam:    baseSum.isoParam,
		spawnParam:  baseSum.spawnParam,
		writeParam:  baseSum.writeParam,
		fresh:       spec.fresh,
		freshResult: spec.freshResult,
		links:       spec.links,
	}
	name := calleeName(callee)
	sg.link(cc, synth, result, nil, published, rc)
	for i, a := range cc.Args {
		an := sg.val(a)
		if an == nil {
			continue
		}
		switch {
		case published[i]:
			if rc.alsoEscapes(i) {
				sg.add(an, ev(evEscape, ins, "passed to "+name+", which publishes it and may also retain or share it"))
			}
		case synth.isIso(i):
			sg.transferWithOp(ins, a, token.NoPos, i, fmt.Sprintf("passed to owned parameter %d of %s", i, name))
			sg.writtenCaptures(ins, a, "captured by a closure passed to "+name+", which may write it")
		case synth.spawns(i):
			what := "started on a goroutine by " + name
			if _, closure := a.(*ssa.MakeClosure); closure {
				what = "captured by a goroutine started by " + name
			}
			sg.transferWithOp(ins, a, token.NoPos, i, what)
			sg.writtenCaptures(ins, a, "captured by a callback started by "+name+", which may write it")
		case synth.leaks(i):
			sg.add(an, ev(evEscape, ins, "passed to "+name+", which may retain or share it"))
		}
		if synth.writes(i) && (!hasContract || !rc.suppressWrite) {
			sg.written(ins, a, "passed to "+name+", which may write it")
		}
	}
	if result != nil {
		if cc.Signature().Results().Len() > 1 && result.Referrers() != nil {
			for _, r := range *result.Referrers() {
				if ext, ok := r.(*ssa.Extract); ok && ext.Tuple == result && !spec.isFreshResult(ext.Index) && !(ext.Index == 0 && hasContract && rc.freshResult) {
					sg.add(sg.val(ext), ev(evForeign, ins, "result of "+name+" (not known to return a fresh value)"))
				}
			}
		} else if !spec.isFreshResult(0) && (!hasContract || !rc.freshResult) {
			sg.add(sg.val(result), ev(evForeign, ins, "result of "+name+" (not known to return a fresh value)"))
		}
	}
}

func (sg *specGraph) subArgInfos(ins ssa.Instruction, cc *ssa.CallCommon) []argInfo {
	out := make([]argInfo, len(cc.Args))
	for i, a := range cc.Args {
		// Propagate concrete caller argInfo if a directly matches one of sg.fn's parameters.
		if pIdx := paramFlowIndex(a, sg.fn); pIdx >= 0 && pIdx < len(sg.args) {
			out[i] = sg.args[pIdx]
			continue
		}
		out[i] = sg.st.classifyArgInGraph(sg.graph, ins, a)
	}
	return out
}

// paramIndexOfCallable traces a dynamic call target v back to a parameter of sg.fn (either a
// direct function parameter or an element loaded from a variadic slice parameter like `for _, opt := range opts`).
func (sg *specGraph) paramIndexOfCallable(v ssa.Value) (int, bool) {
	if pIdx := paramFlowIndex(v, sg.fn); pIdx >= 0 {
		return pIdx, false
	}
	// Check `opt := opts[i]` -> UnOp(MUL, IndexAddr(opts, i)).
	if load, ok := v.(*ssa.UnOp); ok && load.Op == token.MUL {
		if idxAddr, ok := load.X.(*ssa.IndexAddr); ok {
			if pIdx := paramFlowIndex(idxAddr.X, sg.fn); pIdx >= 0 {
				return pIdx, true
			}
		}
	}
	return -1, false
}

// filterClearedEscapes removes evEscape events that were attached solely by a call instruction
// whose specialized result proved that the argument does not leak.
func filterClearedEscapes(g *graph, escape []event, clearedCalls map[ssa.Instruction]*specResult) []event {
	if len(escape) == 0 || len(clearedCalls) == 0 {
		return escape
	}
	out := escape[:0]
	for _, e := range escape {
		if spec, ok := clearedCalls[e.instr]; ok && spec != nil {
			if callIns, ok := e.instr.(*ssa.Call); ok {
				allSafe := true
				for i, a := range callIns.Common().Args {
					if g.val(a) != nil && spec.leaks(i) {
						allSafe = false
						break
					}
				}
				if allSafe {
					continue
				}
			}
		}
		out = append(out, e)
	}
	return out
}
