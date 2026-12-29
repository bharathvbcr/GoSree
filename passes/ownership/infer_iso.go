package ownership

import (
	"go/types"
	"slices"
	"sort"
	"strings"

	"golang.org/x/tools/go/ssa"
)

// isForwardedCallbackClosure reports whether a *ssa.MakeClosure transfer mc in g.fn is a
// callback-forwarding wrapper whose every evForeign event in foreign comes from a func-typed
// parameter of g.fn that st.summary(g.fn).spawns(i) already tracks for callers (such as
// (*raftState).goFunc). If mc also captures any non-callback borrowed parameter, free variable,
// package global, or shared value, it returns false so SAFE002 remains active.
func (st *state) isForwardedCallbackClosure(g *graph, mc *ssa.MakeClosure, foreign []event) bool {
	if g == nil || g.fn == nil || len(foreign) == 0 || len(mc.Bindings) == 0 {
		return false
	}
	sum := st.summary(g.fn)
	if sum == nil || sum.pessimistic {
		return false
	}
	for _, e := range foreign {
		if e.param < 0 || e.param >= len(g.fn.Params) {
			return false
		}
		p := g.fn.Params[e.param]
		if _, isSig := p.Type().Underlying().(*types.Signature); !isSig {
			return false
		}
		if !sum.spawns(e.param) {
			return false
		}
	}
	body := canonicalBodyFn(g.fn)
	for j, b := range mc.Bindings {
		if g.closureBindingSkipped(mc, j) {
			continue
		}
		idx := paramFlowIndex(b, body)
		if idx < 0 {
			if a, ok := b.(*ssa.Alloc); ok {
				idx = cellParam(a, body)
			}
		}
		if idx >= 0 && idx < len(g.fn.Params) {
			if _, isSig := g.fn.Params[idx].Type().Underlying().(*types.Signature); isSig && sum.spawns(idx) {
				return true
			}
		}
	}
	return false
}

type internalCallSite struct {
	caller *ssa.Function
	ins    ssa.Instruction
	cc     *ssa.CallCommon
}

type returnedClosureSite struct {
	mc     *ssa.MakeClosure
	retIdx int
}

// inferInternalIso runs one bounded, deterministic pass over fns after computeSummaries(fns) to
// infer ownership for unexported package-internal helper parameters and non-escaping package-internal
// closure free variables when every in-package call site passes a uniquely owned, non-escaping,
// last-use value. Inferred-iso flags stay strictly package-local in st.inferredIsoParams and
// st.inferredIsoFree and are never exported in FuncFact.
func (st *state) inferInternalIso(fns []*ssa.Function) {
	if len(fns) == 0 || st.pass == nil || st.pass.Pkg == nil {
		return
	}

	inPkg := make(map[*ssa.Function]bool, len(fns))
	for _, fn := range fns {
		inPkg[fn] = true
	}

	// Scan list includes pkgInit if present so references in package init (e.g. storing a function
	// in a package global) are never missed.
	scanFns := fns
	if st.ssa != nil && st.ssa.Pkg != nil {
		if pkgInit := st.ssa.Pkg.Func("init"); pkgInit != nil && !inPkg[pkgInit] {
			scanFns = append(append([]*ssa.Function(nil), fns...), pkgInit)
		}
	}

	ifaceMethods := st.collectPackageInterfaceMethods(scanFns)

	disqualified := make(map[*ssa.Function]bool, len(fns))
	for _, fn := range fns {
		if len(fn.Blocks) == 0 || fn.Synthetic != "" {
			disqualified[fn] = true
			continue
		}
		if fn.Parent() == nil {
			obj, ok := fn.Object().(*types.Func)
			if !ok || obj.Pkg() != st.pass.Pkg || obj.Exported() {
				disqualified[fn] = true
				continue
			}
			if fn.Name() == "init" || strings.HasPrefix(fn.Name(), "init#") {
				disqualified[fn] = true
				continue
			}
			if fn.Signature.Recv() != nil && implementsPackageInterface(fn, obj, ifaceMethods) {
				disqualified[fn] = true
				continue
			}
		}
	}

	callSites := make(map[*ssa.Function][]internalCallSite)
	closureMCs := make(map[*ssa.Function][]*ssa.MakeClosure)
	returnedMCs := make(map[*ssa.Function][]returnedClosureSite)

	var opBuf [8]*ssa.Value
	for _, caller := range scanFns {
		if len(caller.Blocks) == 0 {
			continue
		}
		for _, b := range caller.Blocks {
			for _, ins := range b.Instrs {
				if mc, ok := ins.(*ssa.MakeClosure); ok {
					target, ok := mc.Fn.(*ssa.Function)
					if ok {
						if m := methodBehind(target); m != nil {
							// Bound method value (x.method): method escapes as a function value.
							if inPkg[m] {
								disqualified[m] = true
							}
						} else if inPkg[target] {
							closureMCs[target] = append(closureMCs[target], mc)
							st.classifyClosureUses(caller, target, mc, disqualified, callSites, returnedMCs)
						}
					}
				}
				for _, op := range ins.Operands(opBuf[:0]) {
					if op == nil || *op == nil {
						continue
					}
					target, ok := (*op).(*ssa.Function)
					if !ok {
						continue
					}
					if m := methodBehind(target); m != nil {
						if !inPkg[m] {
							continue
						}
						if isDirectCallOf(ins, target) {
							callSites[m] = append(callSites[m], internalCallSite{
								caller: caller,
								ins:    ins,
								cc:     ins.(ssa.CallInstruction).Common(),
							})
						} else {
							disqualified[m] = true
						}
						continue
					}
					if orig := target.Origin(); orig != nil && orig != target {
						if inPkg[orig] {
							disqualified[orig] = true
						}
						continue
					}
					if !inPkg[target] {
						continue
					}
					if _, isDebug := ins.(*ssa.DebugRef); isDebug {
						continue
					}
					if mc, isMC := ins.(*ssa.MakeClosure); isMC && mc.Fn == target {
						continue
					}
					if isDirectCallOf(ins, target) {
						callSites[target] = append(callSites[target], internalCallSite{
							caller: caller,
							ins:    ins,
							cc:     ins.(ssa.CallInstruction).Common(),
						})
					} else {
						disqualified[target] = true
					}
				}
			}
		}
	}

	// One deterministic pass over fns in source order.
	for _, fn := range fns {
		if disqualified[fn] {
			continue
		}
		sum := st.sums[fn]
		if sum == nil || sum.pessimistic {
			continue
		}
		promoted := false

		// 1. Eligible parameters of unexported functions/methods and non-returned local closures.
		if sites := callSites[fn]; len(sites) > 0 && len(returnedMCs[fn]) == 0 {
			for i, p := range fn.Params {
				if st.isIsoParam(p) || st.cls.Shareable(p.Type()) || sum.spawns(i) {
					continue
				}
				if !st.paramEligibleForInferredIso(fn, sum, i) {
					continue
				}
				if st.allCallSitesOwnArg(sites, i) {
					if st.inferredIsoParams == nil {
						st.inferredIsoParams = map[*ssa.Parameter]bool{}
					}
					st.inferredIsoParams[p] = true
					promoted = true
				}
			}
		}

		// 2. Eligible free variables of non-goroutine package-internal closures.
		if fn.Parent() != nil && len(fn.FreeVars) > 0 && !closureIsGoroutineBody(fn) && len(closureMCs[fn]) > 0 {
			mcs := closureMCs[fn]
			sites := callSites[fn]
			rets := returnedMCs[fn]
			for j, fv := range fn.FreeVars {
				if st.cls.Shareable(fv.Type()) || !st.freeVarEligibleForInferredIso(fn, sum, j) {
					continue
				}
				ok := false
				switch {
				case len(sites) > 0 && len(rets) == 0:
					ok = st.localClosureOwnsFreeVar(fn.Parent(), mcs, sites, j)
				case len(rets) > 0 && len(sites) == 0:
					parent := fn.Parent()
					if !disqualified[parent] && len(callSites[parent]) > 0 && len(returnedMCs[parent]) == 0 {
						ok = st.returnedClosureOwnsFreeVar(parent, mcs, rets, callSites[parent], j)
					}
				}
				if ok {
					if st.inferredIsoFree == nil {
						st.inferredIsoFree = map[*ssa.FreeVar]bool{}
					}
					st.inferredIsoFree[fv] = true
					promoted = true
				}
			}
		}

		// At most one graph rebuild per promoted function when run() subsequently checks fn.
		if promoted {
			delete(st.graphs, fn)
		}
	}
}

func isDirectCallOf(ins ssa.Instruction, target ssa.Value) bool {
	c, ok := ins.(ssa.CallInstruction)
	if !ok {
		return false
	}
	cc := c.Common()
	if cc.IsInvoke() || cc.Value != target {
		return false
	}
	return !slices.Contains(cc.Args, target)
}

func (st *state) classifyClosureUses(
	caller, target *ssa.Function,
	mc *ssa.MakeClosure,
	disqualified map[*ssa.Function]bool,
	callSites map[*ssa.Function][]internalCallSite,
	returnedMCs map[*ssa.Function][]returnedClosureSite,
) {
	refs := mc.Referrers()
	if refs == nil || len(*refs) == 0 {
		disqualified[target] = true
		return
	}
	for _, r := range *refs {
		switch x := r.(type) {
		case *ssa.DebugRef:
			continue
		case *ssa.BinOp:
			if !isNilCheck(x, mc) {
				disqualified[target] = true
				return
			}
		case *ssa.Call, *ssa.Defer, *ssa.Go:
			if !isDirectCallOf(r, mc) {
				disqualified[target] = true
				return
			}
			callSites[target] = append(callSites[target], internalCallSite{
				caller: caller,
				ins:    r,
				cc:     r.(ssa.CallInstruction).Common(),
			})
		case *ssa.Return:
			retIdx := -1
			for k, res := range x.Results {
				if res == mc {
					if retIdx >= 0 {
						disqualified[target] = true
						return
					}
					retIdx = k
				}
			}
			if retIdx < 0 {
				disqualified[target] = true
				return
			}
			returnedMCs[target] = append(returnedMCs[target], returnedClosureSite{mc: mc, retIdx: retIdx})
		default:
			disqualified[target] = true
			return
		}
	}
}

func (st *state) collectPackageInterfaceMethods(scanFns []*ssa.Function) map[string][]*types.Interface {
	byName := map[string][]*types.Interface{}
	seenIface := map[*types.Interface]bool{}
	addType := func(t types.Type) {
		if t == nil {
			return
		}
		iface, ok := t.Underlying().(*types.Interface)
		if !ok || iface.NumMethods() == 0 || seenIface[iface] {
			return
		}
		seenIface[iface] = true
		for i := range iface.NumMethods() {
			m := iface.Method(i)
			if !m.Exported() && m.Pkg() == st.pass.Pkg {
				byName[m.Name()] = append(byName[m.Name()], iface)
			}
		}
	}
	scope := st.pass.Pkg.Scope()
	names := scope.Names()
	sort.Strings(names)
	for _, name := range names {
		if obj := scope.Lookup(name); obj != nil {
			addType(obj.Type())
		}
	}
	if st.pass.TypesInfo != nil {
		for _, tv := range st.pass.TypesInfo.Types {
			addType(tv.Type)
		}
		for _, obj := range st.pass.TypesInfo.Defs {
			if obj != nil {
				addType(obj.Type())
			}
		}
	}
	for _, fn := range scanFns {
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				switch x := ins.(type) {
				case *ssa.MakeInterface:
					addType(x.Type())
				case *ssa.ChangeInterface:
					addType(x.Type())
				}
			}
		}
	}
	return byName
}

func implementsPackageInterface(fn *ssa.Function, obj *types.Func, ifaceMethods map[string][]*types.Interface) bool {
	ifaces := ifaceMethods[obj.Name()]
	if len(ifaces) == 0 {
		return false
	}
	recv := fn.Signature.Recv()
	if recv == nil {
		return false
	}
	recvType := recv.Type()
	ptrType := types.NewPointer(recvType)
	for _, iface := range ifaces {
		if types.Implements(recvType, iface) {
			return true
		}
		if _, isPtr := recvType.(*types.Pointer); !isPtr && types.Implements(ptrType, iface) {
			return true
		}
	}
	return false
}

// paramEligibleForInferredIso reports whether parameter i of fn reaches evTransfer (either via
// summary crosses/moves or via a capContract transfer such as (*sync.Pool).Put).
func (st *state) paramEligibleForInferredIso(fn *ssa.Function, sum *summary, i int) bool {
	if sum.crosses(i) || sum.moves(i) {
		return true
	}
	if !sum.leaks(i) {
		return false
	}
	g := st.graphOf(fn)
	n := g.val(fn.Params[i])
	if n == nil {
		return false
	}
	return regionHas(g, n, func(e event) bool { return e.kind == evTransfer })
}

// freeVarEligibleForInferredIso reports whether free variable j of closure fn reaches evTransfer
// (either via summary transfersFree or via a capContract transfer such as (*sync.Pool).Put).
func (st *state) freeVarEligibleForInferredIso(fn *ssa.Function, sum *summary, j int) bool {
	if sum.transfersFree(j) {
		return true
	}
	if !sum.freeLeaks(j) {
		return false
	}
	g := st.graphOf(fn)
	n := g.val(fn.FreeVars[j])
	if n == nil {
		return false
	}
	return regionHas(g, n, func(e event) bool { return e.kind == evTransfer })
}

func (st *state) allCallSitesOwnArg(sites []internalCallSite, paramIdx int) bool {
	for _, cs := range sites {
		if paramIdx >= len(cs.cc.Args) {
			return false
		}
		if !st.callSiteOwnsArg(cs, paramIdx) {
			return false
		}
	}
	return true
}

func (st *state) callSiteOwnsArg(cs internalCallSite, paramIdx int) bool {
	g := st.graphOf(cs.caller)
	arg := cs.cc.Args[paramIdx]
	n := g.val(arg)
	if n == nil {
		_, isConst := arg.(*ssa.Const)
		return isConst
	}
	reg := g.region(n)

	// Reject if another argument of the same call aliases arg's region (e.g. helper(j, j)).
	for k, other := range cs.cc.Args {
		if k == paramIdx {
			continue
		}
		if on := g.val(other); on != nil && reg[on.Find()] {
			return false
		}
	}

	t := transfer{instr: cs.ins, v: arg, index: paramIdx}
	reach := reachForTransfer(g, t)

	for c := range reg {
		for _, e := range c.Data {
			switch e.kind {
			case evForeign:
				if e.instr != nil && e.instr == cs.ins && !reach.after(e.instr) {
					continue
				}
				return false
			case evEscape:
				if e.instr != nil && e.instr == cs.ins {
					continue
				}
				return false
			case evReturn:
				return false
			case evTransfer:
				if e.instr != nil && e.instr == cs.ins {
					continue
				}
				return false
			}
		}
	}

	if st.hasUseAfter(g, cs.ins, reg, reach) {
		return false
	}
	if st.hasEarlierDeferUse(g, t, reg, reach, nil) {
		return false
	}
	return true
}

func (st *state) hasUseAfter(g *graph, start ssa.Instruction, reg map[*node]bool, reach transferReach) bool {
	vals := regionValuesSorted(g, reg)
	for _, w := range vals {
		_, used, cut := useAfterForGraph(g, start, nil, w, joinSet{}, &reach, &st.useScratch, nil, nil)
		if used || cut {
			return true
		}
	}
	return false
}

func regionValuesSorted(g *graph, reg map[*node]bool) []ssa.Value {
	classVals := g.ensureClassVals()
	var vals []ssa.Value
	for c := range reg {
		vals = append(vals, classVals[c]...)
	}
	sort.Slice(vals, func(i, j int) bool { return compareSSAValOrder(g, vals[i], vals[j]) < 0 })
	return vals
}

func (st *state) hasEarlierDeferUse(g *graph, t transfer, reg map[*node]bool, reach transferReach, skipDefer ssa.Instruction) bool {
	if len(g.defers) == 0 {
		return false
	}
	var opBuf [8]*ssa.Value
	for _, d := range g.defers {
		if d == skipDefer || reach.afterInCall(t, d) {
			continue
		}
		for _, op := range d.Operands(opBuf[:0]) {
			if op == nil || *op == nil {
				continue
			}
			if n := g.alias.Lookup(*op); n != nil && reg[n] {
				return true
			}
		}
	}
	return false
}

func (st *state) localClosureOwnsFreeVar(
	parent *ssa.Function,
	mcs []*ssa.MakeClosure,
	sites []internalCallSite,
	freeIdx int,
) bool {
	if parent == nil || len(mcs) == 0 || len(sites) == 0 {
		return false
	}
	g := st.graphOf(parent)
	r := g.ensureReach()
	if r == nil {
		return false
	}
	// Every call site must belong to parent and no call site may reach any call site (including
	// itself), guaranteeing the closure runs at most once.
	for _, cs := range sites {
		if cs.caller != parent {
			return false
		}
		tr := reachForTransfer(g, transfer{instr: cs.ins})
		for _, cs2 := range sites {
			if tr.after(cs2.ins) {
				return false
			}
		}
	}

	siteInstrs := make(map[ssa.Instruction]bool, len(sites))
	for _, cs := range sites {
		siteInstrs[cs.ins] = true
	}
	mcInstrs := make(map[ssa.Instruction]bool, len(mcs))
	for _, mc := range mcs {
		mcInstrs[mc] = true
	}

	for _, mc := range mcs {
		if freeIdx >= len(mc.Bindings) {
			return false
		}
		b := mc.Bindings[freeIdx]
		n := g.val(b)
		if n == nil {
			if _, isConst := b.(*ssa.Const); !isConst {
				return false
			}
			continue
		}
		reg := g.region(n)
		for c := range reg {
			for _, e := range c.Data {
				switch e.kind {
				case evForeign, evReturn:
					return false
				case evEscape:
					if e.instr != nil && (mcInstrs[e.instr] || siteInstrs[e.instr]) {
						continue
					}
					return false
				case evTransfer:
					if e.instr != nil && siteInstrs[e.instr] {
						continue
					}
					return false
				}
			}
		}
		for _, cs := range sites {
			t := transfer{instr: cs.ins, v: b}
			reach := reachForTransfer(g, t)
			if _, isDefer := cs.ins.(*ssa.Defer); isDefer {
				// A deferred closure runs on function exit; no other defer may touch reg.
				if st.hasEarlierDeferUse(g, t, reg, reach, cs.ins) {
					return false
				}
				// Also check defers registered after cs.ins (they run in LIFO order before cs.ins,
				// which is fine as long as they don't escape, already checked above).
			} else {
				if st.hasUseAfter(g, cs.ins, reg, reach) {
					return false
				}
				if st.hasEarlierDeferUse(g, t, reg, reach, nil) {
					return false
				}
			}
		}
	}
	return true
}

func (st *state) returnedClosureOwnsFreeVar(
	parent *ssa.Function,
	mcs []*ssa.MakeClosure,
	rets []returnedClosureSite,
	parentSites []internalCallSite,
	freeIdx int,
) bool {
	if parent == nil || len(mcs) == 0 || len(rets) == 0 || len(parentSites) == 0 {
		return false
	}
	retIdx := rets[0].retIdx
	for _, rc := range rets[1:] {
		if rc.retIdx != retIdx {
			return false
		}
	}

	pg := st.graphOf(parent)
	mcInstrs := make(map[ssa.Instruction]bool, len(mcs))
	for _, mc := range mcs {
		mcInstrs[mc] = true
	}

	// Collect which return result indices of parent alias the captured binding.
	aliasedRetIdxs := map[int]bool{}
	for _, mc := range mcs {
		if freeIdx >= len(mc.Bindings) {
			return false
		}
		b := mc.Bindings[freeIdx]
		n := pg.val(b)
		if n == nil {
			if _, isConst := b.(*ssa.Const); !isConst {
				return false
			}
			continue
		}
		reg := pg.region(n)
		for c := range reg {
			for _, e := range c.Data {
				switch e.kind {
				case evForeign, evTransfer:
					return false
				case evEscape:
					if e.instr != nil && mcInstrs[e.instr] {
						continue
					}
					return false
				}
			}
		}
		for _, blk := range parent.Blocks {
			if len(blk.Instrs) == 0 {
				continue
			}
			ret, ok := blk.Instrs[len(blk.Instrs)-1].(*ssa.Return)
			if !ok {
				continue
			}
			for k, res := range ret.Results {
				if k == retIdx {
					continue
				}
				if rn := pg.val(res); rn != nil && reg[rn.Find()] {
					aliasedRetIdxs[k] = true
				}
			}
		}
	}

	// Verify every in-package call site of parent.
	for _, pcs := range parentSites {
		call, ok := pcs.ins.(*ssa.Call)
		if !ok {
			return false
		}
		cg := st.graphOf(pcs.caller)
		var closureVals []ssa.Value
		var aliasedVals []ssa.Value

		// Single-return vs tuple-return extraction.
		if parent.Signature.Results().Len() == 1 {
			if retIdx != 0 {
				return false
			}
			closureVals = append(closureVals, call)
		} else {
			if refs := call.Referrers(); refs != nil {
				for _, r := range *refs {
					ext, ok := r.(*ssa.Extract)
					if !ok {
						return false
					}
					if ext.Index == retIdx {
						closureVals = append(closureVals, ext)
					} else if aliasedRetIdxs[ext.Index] {
						aliasedVals = append(aliasedVals, ext)
					}
				}
			}
		}

		// Every returned closure value must only be nil-checked or directly called/deferred at most once.
		var extCalls []ssa.Instruction
		extCallSet := map[ssa.Instruction]bool{}
		for _, cv := range closureVals {
			refs := cv.Referrers()
			if refs == nil {
				continue
			}
			for _, r := range *refs {
				switch x := r.(type) {
				case *ssa.DebugRef:
					continue
				case *ssa.BinOp:
					if !isNilCheck(x, cv) {
						return false
					}
				case *ssa.Call, *ssa.Defer:
					if !isDirectCallOf(r, cv) {
						return false
					}
					extCalls = append(extCalls, r)
					extCallSet[r] = true
				default:
					return false
				}
			}
		}
		// No closure call may reach another (or itself in a loop).
		for _, ec := range extCalls {
			tr := reachForTransfer(cg, transfer{instr: ec})
			for _, ec2 := range extCalls {
				if tr.after(ec2) {
					return false
				}
			}
		}
		// Any aliased value returned alongside the cleanup closure must not escape or be used after
		// a synchronous cleanup call.
		for _, av := range aliasedVals {
			vn := cg.val(av)
			if vn == nil {
				continue
			}
			vreg := cg.region(vn)
			for c := range vreg {
				for _, e := range c.Data {
					switch e.kind {
					case evReturn:
						return false
					case evEscape, evTransfer:
						if e.instr != nil && extCallSet[e.instr] {
							continue
						}
						return false
					}
				}
			}
			for _, ec := range extCalls {
				t := transfer{instr: ec, v: av}
				reach := reachForTransfer(cg, t)
				if _, isDefer := ec.(*ssa.Defer); isDefer {
					if st.hasEarlierDeferUse(cg, t, vreg, reach, ec) {
						return false
					}
				} else {
					if st.hasUseAfter(cg, ec, vreg, reach) {
						return false
					}
					if st.hasEarlierDeferUse(cg, t, vreg, reach, nil) {
						return false
					}
				}
			}
		}
	}
	return true
}
