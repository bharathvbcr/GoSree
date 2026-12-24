package ownership

import (
	"go/token"
	"go/types"
	"slices"
	"sort"

	"github.com/bharathvbcr/gosree/internal/ssautil"
	"golang.org/x/tools/go/ssa"
)

// Memory bounds for the per-package RTA/VTA type-flow graph. Exceeding either budget causes
// devirtualization to fall back soundly to pessimistic with reasonBudgetExceeded.
var (
	devirtNodeBudget = 4096
	devirtEdgeBudget = 16384
)

// devirtMethodTarget is one concrete method implementation resolved for an interface invocation.
type devirtMethodTarget struct {
	recvType types.Type
	fnObj    *types.Func
	sum      *summary
	promoted bool
}

type devirtNode struct {
	ifaceTypes []types.Type
	funcs      []calledFunc
	open       pessimisticReason
	edges      []int
}

type devirtIndex struct {
	nodes          []devirtNode
	valNode        map[ssa.Value]int
	fieldNode      map[structFieldKey]int
	globalNode     map[*ssa.Global]int
	boxedTypes     []types.Type
	hasReflect     bool
	hasPlugin      bool
	budgetExceeded bool
	edgeCount      int
}

func isTrackedDevirtType(t types.Type) bool {
	if t == nil {
		return false
	}
	if types.IsInterface(t) {
		return true
	}
	_, isSig := t.Underlying().(*types.Signature)
	return isSig
}

func isNilConst(v ssa.Value) bool {
	c, ok := v.(*ssa.Const)
	return ok && c.Value == nil
}

func isReflectCreationCall(fn *ssa.Function) bool {
	if fn == nil {
		return false
	}
	obj, ok := fn.Object().(*types.Func)
	if !ok || obj.Pkg() == nil || obj.Pkg().Path() != "reflect" {
		return false
	}
	switch obj.Name() {
	case "MakeFunc", "New", "NewAt", "Zero", "Interface", "Call", "CallSlice", "ValueOf":
		return true
	}
	return false
}

func isPluginCall(fn *ssa.Function) bool {
	if fn == nil {
		return false
	}
	obj, ok := fn.Object().(*types.Func)
	if !ok || obj.Pkg() == nil || obj.Pkg().Path() != "plugin" {
		return false
	}
	return true
}

func (di *devirtIndex) allocNode() (int, bool) {
	if di.budgetExceeded || len(di.nodes) >= devirtNodeBudget {
		di.budgetExceeded = true
		return -1, false
	}
	id := len(di.nodes)
	di.nodes = append(di.nodes, devirtNode{})
	return id, true
}

func (di *devirtIndex) nodeForVal(v ssa.Value) (int, bool) {
	if v == nil || di.budgetExceeded {
		return -1, false
	}
	if id, ok := di.valNode[v]; ok {
		return id, true
	}
	id, ok := di.allocNode()
	if !ok {
		return -1, false
	}
	di.valNode[v] = id
	return id, true
}

func (di *devirtIndex) nodeForField(key structFieldKey) (int, bool) {
	if di.budgetExceeded {
		return -1, false
	}
	if id, ok := di.fieldNode[key]; ok {
		return id, true
	}
	id, ok := di.allocNode()
	if !ok {
		return -1, false
	}
	di.fieldNode[key] = id
	return id, true
}

func (di *devirtIndex) nodeForGlobal(g *ssa.Global) (int, bool) {
	if g == nil || di.budgetExceeded {
		return -1, false
	}
	if id, ok := di.globalNode[g]; ok {
		return id, true
	}
	id, ok := di.allocNode()
	if !ok {
		return -1, false
	}
	di.globalNode[g] = id
	return id, true
}

func (di *devirtIndex) addEdge(from, to int) {
	if di.budgetExceeded || from < 0 || to < 0 || from == to {
		return
	}
	n := &di.nodes[from]
	if slices.Contains(n.edges, to) {
		return
	}
	if di.edgeCount >= devirtEdgeBudget {
		di.budgetExceeded = true
		return
	}
	n.edges = append(n.edges, to)
	di.edgeCount++
}

func (di *devirtIndex) markOpen(id int, r pessimisticReason) {
	if di.budgetExceeded || id < 0 || r == reasonNone {
		return
	}
	cur := di.nodes[id].open
	if cur == reasonNone || (cur == reasonOpenWorld && (r == reasonReflection || r == reasonPlugin)) {
		di.nodes[id].open = r
	}
}

func (di *devirtIndex) addType(id int, t types.Type) bool {
	if di.budgetExceeded || id < 0 || t == nil || types.IsInterface(t) {
		return false
	}
	n := &di.nodes[id]
	for _, ex := range n.ifaceTypes {
		if types.Identical(ex, t) {
			return false
		}
	}
	n.ifaceTypes = append(n.ifaceTypes, t)
	return true
}

func (di *devirtIndex) addFunc(id int, cf calledFunc) bool {
	if di.budgetExceeded || id < 0 || cf.fn == nil {
		return false
	}
	n := &di.nodes[id]
	if slices.Contains(n.funcs, cf) {
		return false
	}
	n.funcs = append(n.funcs, cf)
	return true
}

func (di *devirtIndex) recordBoxedType(t types.Type) {
	if t == nil || types.IsInterface(t) {
		return
	}
	for _, ex := range di.boxedTypes {
		if types.Identical(ex, t) {
			return
		}
	}
	di.boxedTypes = append(di.boxedTypes, t)
}

func (di *devirtIndex) connectValueToNode(v ssa.Value, dst int) {
	if di.budgetExceeded || v == nil || dst < 0 || isNilConst(v) {
		return
	}
	switch x := v.(type) {
	case *ssa.Function:
		di.addFunc(dst, calledFunc{fn: x})
	case *ssa.MakeClosure:
		if fn, ok := x.Fn.(*ssa.Function); ok {
			di.addFunc(dst, calledFunc{fn: fn, mc: x})
		} else {
			di.markOpen(dst, reasonOpenWorld)
		}
	case *ssa.MakeInterface:
		if x.X != nil && !types.IsInterface(x.X.Type()) {
			di.addType(dst, x.X.Type())
		} else if src, ok := di.nodeForVal(x); ok {
			di.addEdge(src, dst)
		}
	default:
		if src, ok := di.nodeForVal(v); ok {
			di.addEdge(src, dst)
		}
	}
}

// buildDevirtIndex builds a per-package VTA type-flow graph and RTA boxed-type table scoped to the
// analyzed package. Any open-world, reflection, plugin, or budget boundary is marked soundly so
// callers fall back to pessimistic rather than dropping possible targets.
func (st *state) buildDevirtIndex(fns []*ssa.Function) *devirtIndex {
	di := &devirtIndex{
		valNode:    map[ssa.Value]int{},
		fieldNode:  map[structFieldKey]int{},
		globalNode: map[*ssa.Global]int{},
	}
	isMainPkg := st.pass != nil && st.pass.Pkg != nil && st.pass.Pkg.Name() == "main"
	if st.pass != nil && st.pass.Pkg != nil {
		for _, imp := range st.pass.Pkg.Imports() {
			switch imp.Path() {
			case "reflect":
				di.hasReflect = true
			case "plugin":
				di.hasPlugin = true
			}
		}
	}

	scanFns := fns
	if st.ssa != nil && st.ssa.Pkg != nil {
		if pkgInit := st.ssa.Pkg.Func("init"); pkgInit != nil {
			scanFns = append(append([]*ssa.Function(nil), fns...), pkgInit)
		}
	}

	inPkg := make(map[*ssa.Function]bool, len(scanFns))
	for _, fn := range scanFns {
		inPkg[canonicalBodyFn(fn)] = true
	}

	// Track struct types whose pointer escapes to an external/interface/dynamic call or is stored
	// whole, so we soundly mark their interface/function fields open.
	escapedStructTypes := map[string]bool{}
	markStructEscaped := func(t types.Type) {
		if key, ok := derefStructTypeKey(t); ok {
			escapedStructTypes[key] = true
		} else if key, ok := structValueTypeKey(t); ok {
			escapedStructTypes[key] = true
		}
	}

	for _, fn := range scanFns {
		if di.budgetExceeded {
			break
		}
		bodyFn := canonicalBodyFn(fn)
		isOpenFn := false
		if st.contracts != nil && st.contracts.openCallers[bodyFn] {
			isOpenFn = true
		}
		if bodyFn.Parent() == nil && token.IsExported(bodyFn.Name()) && !isMainPkg {
			isOpenFn = true
		}
		if st.contracts == nil || len(st.contracts.callSitesOf[bodyFn]) == 0 {
			isOpenFn = true
		}
		for _, p := range fn.Params {
			if !isTrackedDevirtType(p.Type()) {
				continue
			}
			if id, ok := di.nodeForVal(p); ok && isOpenFn {
				di.markOpen(id, reasonOpenWorld)
			}
		}
		for _, fv := range fn.FreeVars {
			if !isTrackedDevirtType(fv.Type()) {
				continue
			}
			if id, ok := di.nodeForVal(fv); ok {
				if st.contracts == nil || len(st.contracts.closuresOf[bodyFn]) == 0 {
					di.markOpen(id, reasonOpenWorld)
				}
			}
		}

		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			if di.budgetExceeded {
				return
			}
			switch x := ins.(type) {
			case *ssa.MakeInterface:
				if x.X != nil {
					di.recordBoxedType(x.X.Type())
					markStructEscaped(x.X.Type())
				}
				if id, ok := di.nodeForVal(x); ok {
					if x.X != nil && !types.IsInterface(x.X.Type()) {
						di.addType(id, x.X.Type())
					} else {
						di.connectValueToNode(x.X, id)
					}
				}
			case *ssa.MakeClosure:
				if id, ok := di.nodeForVal(x); ok {
					if mcFn, isFn := x.Fn.(*ssa.Function); isFn {
						di.addFunc(id, calledFunc{fn: mcFn, mc: x})
						mcBody := canonicalBodyFn(mcFn)
						for j, b := range x.Bindings {
							if j < len(mcBody.FreeVars) && isTrackedDevirtType(mcBody.FreeVars[j].Type()) {
								if fvID, ok := di.nodeForVal(mcBody.FreeVars[j]); ok {
									di.connectValueToNode(b, fvID)
								}
							}
						}
					} else {
						di.markOpen(id, reasonOpenWorld)
					}
				}
			case *ssa.ChangeInterface:
				if isTrackedDevirtType(x.Type()) {
					if id, ok := di.nodeForVal(x); ok {
						di.connectValueToNode(x.X, id)
					}
				}
			case *ssa.ChangeType:
				if isTrackedDevirtType(x.Type()) {
					if id, ok := di.nodeForVal(x); ok {
						di.connectValueToNode(x.X, id)
					}
				}
			case *ssa.TypeAssert:
				if !x.CommaOk && isTrackedDevirtType(x.Type()) {
					if id, ok := di.nodeForVal(x); ok {
						di.connectValueToNode(x.X, id)
					}
				}
			case *ssa.Phi:
				if isTrackedDevirtType(x.Type()) {
					if id, ok := di.nodeForVal(x); ok {
						if len(x.Edges) == 0 {
							di.markOpen(id, reasonOpenWorld)
						}
						for _, e := range x.Edges {
							di.connectValueToNode(e, id)
						}
					}
				}
			case *ssa.Store:
				if _, ok := structValueTypeKey(x.Val.Type()); ok {
					markStructEscaped(x.Val.Type())
				}
				if isTrackedDevirtType(x.Val.Type()) {
					switch addr := x.Addr.(type) {
					case *ssa.Alloc:
						if id, ok := di.nodeForVal(addr); ok {
							di.connectValueToNode(x.Val, id)
							if usesOfCell(addr).open {
								di.markOpen(id, reasonOpenWorld)
							}
						}
					case *ssa.Global:
						if id, ok := di.nodeForGlobal(addr); ok {
							di.connectValueToNode(x.Val, id)
						}
					case *ssa.FieldAddr:
						if keyStr, ok := derefStructTypeKey(addr.X.Type()); ok {
							if id, ok := di.nodeForField(structFieldKey{typ: keyStr, field: addr.Field}); ok {
								di.connectValueToNode(x.Val, id)
							}
						}
					}
				}
			case *ssa.UnOp:
				if !isTrackedDevirtType(x.Type()) {
					return
				}
				id, ok := di.nodeForVal(x)
				if !ok {
					return
				}
				if x.Op == token.MUL {
					switch addr := x.X.(type) {
					case *ssa.Alloc:
						if src, ok := di.nodeForVal(addr); ok {
							di.addEdge(src, id)
							if usesOfCell(addr).open {
								di.markOpen(id, reasonOpenWorld)
							}
						}
					case *ssa.Global:
						if src, ok := di.nodeForGlobal(addr); ok {
							di.addEdge(src, id)
							if (!isMainPkg && token.IsExported(addr.Name())) || (st.contracts != nil && st.contracts.globalAddrTaken[addr]) {
								di.markOpen(id, reasonOpenWorld)
							}
						}
					case *ssa.FieldAddr:
						if keyStr, ok := derefStructTypeKey(addr.X.Type()); ok {
							fk := structFieldKey{typ: keyStr, field: addr.Field}
							if src, ok := di.nodeForField(fk); ok {
								di.addEdge(src, id)
								if !isMainPkg && fieldIsExported(addr.X.Type(), addr.Field) {
									di.markOpen(src, reasonOpenWorld)
								}
							}
						} else {
							di.markOpen(id, reasonOpenWorld)
						}
					default:
						di.markOpen(id, reasonOpenWorld)
					}
				} else {
					di.markOpen(id, reasonOpenWorld)
				}
			case *ssa.Field, *ssa.Lookup, *ssa.Index:
				if v, ok := ins.(ssa.Value); ok && isTrackedDevirtType(v.Type()) {
					if id, ok := di.nodeForVal(v); ok {
						di.markOpen(id, reasonOpenWorld)
					}
				}
			case *ssa.Extract:
				if !isTrackedDevirtType(x.Type()) {
					return
				}
				id, ok := di.nodeForVal(x)
				if !ok {
					return
				}
				switch tup := x.Tuple.(type) {
				case *ssa.TypeAssert:
					if x.Index == 0 {
						di.connectValueToNode(tup.X, id)
					} else {
						di.markOpen(id, reasonOpenWorld)
					}
				case *ssa.Call:
					// Connected by *ssa.Call handling below.
				default:
					di.markOpen(id, reasonOpenWorld)
				}
			case ssa.CallInstruction:
				cc := x.Common()
				callee := cc.StaticCallee()
				if callee != nil {
					if isReflectCreationCall(callee) {
						di.hasReflect = true
					}
					if isPluginCall(callee) {
						di.hasPlugin = true
					}
				}
				isInternal := !cc.IsInvoke() && callee != nil && inPkg[canonicalBodyFn(callee)] && len(canonicalBodyFn(callee).Blocks) > 0
				if !isInternal {
					if cc.IsInvoke() {
						markStructEscaped(cc.Value.Type())
					}
					for _, a := range cc.Args {
						markStructEscaped(a.Type())
					}
				} else {
					cBody := canonicalBodyFn(callee)
					for i, a := range cc.Args {
						if i < len(cBody.Params) && isTrackedDevirtType(cBody.Params[i].Type()) {
							if pID, ok := di.nodeForVal(cBody.Params[i]); ok {
								di.connectValueToNode(a, pID)
							}
						}
					}
				}
				callVal, isCall := ins.(*ssa.Call)
				if !isCall {
					return
				}
				reason := reasonOpenWorld
				if callee != nil {
					if isReflectCreationCall(callee) {
						reason = reasonReflection
					} else if isPluginCall(callee) {
						reason = reasonPlugin
					}
				}
				if _, isTuple := callVal.Type().(*types.Tuple); isTuple {
					if callVal.Referrers() != nil {
						for _, ref := range *callVal.Referrers() {
							ext, ok := ref.(*ssa.Extract)
							if !ok || ext.Tuple != callVal || !isTrackedDevirtType(ext.Type()) {
								continue
							}
							extID, ok := di.nodeForVal(ext)
							if !ok {
								continue
							}
							if !isInternal {
								di.markOpen(extID, reason)
								continue
							}
							connectCalleeReturns(di, canonicalBodyFn(callee), ext.Index, extID)
						}
					}
				} else if isTrackedDevirtType(callVal.Type()) {
					if resID, ok := di.nodeForVal(callVal); ok {
						if !isInternal {
							di.markOpen(resID, reason)
						} else {
							connectCalleeReturns(di, canonicalBodyFn(callee), 0, resID)
						}
					}
				}
			}
		})
	}

	// Mark tracked fields of any struct type that escaped to external/interface calls as open.
	if !di.budgetExceeded {
		for fk, id := range di.fieldNode {
			if escapedStructTypes[fk.typ] {
				di.markOpen(id, reasonOpenWorld)
			}
			if st.contracts != nil && len(st.contracts.structConv[fk.typ]) > 0 {
				di.markOpen(id, reasonOpenWorld)
			}
		}
		di.propagate()
	}
	return di
}

func fieldIsExported(ptrType types.Type, field int) bool {
	p, ok := ptrType.Underlying().(*types.Pointer)
	if !ok {
		return true
	}
	st, ok := p.Elem().Underlying().(*types.Struct)
	if !ok || field < 0 || field >= st.NumFields() {
		return true
	}
	return st.Field(field).Exported()
}

func connectCalleeReturns(di *devirtIndex, callee *ssa.Function, resIdx int, dst int) {
	sawRet := false
	for _, b := range callee.Blocks {
		if len(b.Instrs) == 0 {
			continue
		}
		ret, ok := b.Instrs[len(b.Instrs)-1].(*ssa.Return)
		if !ok || resIdx >= len(ret.Results) {
			continue
		}
		sawRet = true
		di.connectValueToNode(ret.Results[resIdx], dst)
	}
	if !sawRet {
		di.markOpen(dst, reasonOpenWorld)
	}
}

func (di *devirtIndex) propagate() {
	n := len(di.nodes)
	if n == 0 {
		return
	}
	inQueue := make([]bool, n)
	queue := make([]int, 0, n)
	for i := range n {
		nd := &di.nodes[i]
		if len(nd.ifaceTypes) > 0 || len(nd.funcs) > 0 || nd.open != reasonNone {
			inQueue[i] = true
			queue = append(queue, i)
		}
	}
	for len(queue) > 0 {
		u := queue[0]
		queue = queue[1:]
		inQueue[u] = false
		src := &di.nodes[u]
		for _, v := range src.edges {
			changed := false
			if src.open != reasonNone {
				prev := di.nodes[v].open
				di.markOpen(v, src.open)
				if di.nodes[v].open != prev {
					changed = true
				}
			}
			for _, t := range src.ifaceTypes {
				if di.addType(v, t) {
					changed = true
				}
			}
			for _, cf := range src.funcs {
				if di.addFunc(v, cf) {
					changed = true
				}
			}
			if changed && !inQueue[v] {
				inQueue[v] = true
				queue = append(queue, v)
			}
		}
	}
}

// isSealedInterface reports whether t is a named interface defined in the current package that has
// at least one unexported method and no exported concrete type in this package implementing it.
// In Go, no external package can implement such an interface (nor embed an exported type from this
// package to implement it), so RTA over this package's boxed types is sound when reflect/plugin are
// absent.
func (st *state) isSealedInterface(t types.Type) bool {
	if st.pass == nil || st.pass.Pkg == nil || st.devirt == nil {
		return false
	}
	if st.devirt.hasReflect || st.devirt.hasPlugin {
		return false
	}
	named, ok := types.Unalias(t).(*types.Named)
	if !ok || named.Obj() == nil || named.Obj().Pkg() != st.pass.Pkg {
		return false
	}
	iface, ok := named.Underlying().(*types.Interface)
	if !ok || iface.NumMethods() == 0 {
		return false
	}
	hasUnexported := false
	for i := range iface.NumMethods() {
		if !iface.Method(i).Exported() {
			hasUnexported = true
			break
		}
	}
	if !hasUnexported {
		return false
	}
	// If any exported concrete type in this package implements iface, another package could embed
	// it and override an exported method, breaking closed-world sealing.
	scope := st.pass.Pkg.Scope()
	for _, name := range scope.Names() {
		tn, ok := scope.Lookup(name).(*types.TypeName)
		if !ok || !tn.Exported() {
			continue
		}
		if types.IsInterface(tn.Type()) {
			continue
		}
		if types.Implements(tn.Type(), iface) || types.Implements(types.NewPointer(tn.Type()), iface) {
			return false
		}
	}
	return true
}

// resolveInterfaceCall resolves an interface invocation cc.IsInvoke() to a closed set of concrete
// method targets with non-pessimistic summaries. On any open-world, reflection, plugin, budget,
// or unanalyzed-receiver boundary it returns nil and a structured pessimisticReason.
func (st *state) resolveInterfaceCall(fn *ssa.Function, cc *ssa.CallCommon) ([]devirtMethodTarget, pessimisticReason) {
	if st.devirt == nil || cc == nil || !cc.IsInvoke() || cc.Value == nil || cc.Method == nil {
		return nil, reasonOpenWorld
	}
	if st.devirt.budgetExceeded {
		return nil, reasonBudgetExceeded
	}
	iface, ok := cc.Value.Type().Underlying().(*types.Interface)
	if !ok {
		return nil, reasonOpenWorld
	}

	var concreteTypes []types.Type
	openReason := reasonOpenWorld

	if id, ok := st.devirt.valNode[cc.Value]; ok {
		nd := &st.devirt.nodes[id]
		if nd.open == reasonNone && len(nd.ifaceTypes) > 0 {
			concreteTypes = nd.ifaceTypes
			openReason = reasonNone
		} else if nd.open != reasonNone {
			openReason = nd.open
		}
	}

	// If VTA found an open boundary solely due to open-world flow (not reflection/plugin/budget),
	// check whether the receiver interface is a sealed package-local interface for RTA.
	if openReason == reasonOpenWorld && st.isSealedInterface(cc.Value.Type()) {
		var rtaTypes []types.Type
		for _, bt := range st.devirt.boxedTypes {
			if types.Implements(bt, iface) {
				rtaTypes = append(rtaTypes, bt)
			}
		}
		if len(rtaTypes) > 0 {
			concreteTypes = rtaTypes
			openReason = reasonNone
		}
	}

	if openReason != reasonNone {
		return nil, openReason
	}
	if len(concreteTypes) == 0 {
		return nil, reasonOpenWorld
	}

	var targets []devirtMethodTarget
	seenObj := map[*types.Func]bool{}
	for _, ct := range concreteTypes {
		if !types.Implements(ct, iface) {
			continue
		}
		sel := types.NewMethodSet(ct).Lookup(cc.Method.Pkg(), cc.Method.Name())
		if sel == nil {
			return nil, reasonUnanalyzedReceiver
		}
		fnObj, ok := sel.Obj().(*types.Func)
		if !ok {
			return nil, reasonUnanalyzedReceiver
		}
		origObj := fnObj.Origin()
		if seenObj[origObj] {
			continue
		}
		seenObj[origObj] = true
		sum := st.summaryForFuncObj(origObj)
		if sum == nil || sum.pessimistic {
			if sum != nil && sum.reason == reasonMissingFact {
				return nil, reasonMissingFact
			}
			return nil, reasonUnanalyzedReceiver
		}
		promoted := len(sel.Index()) > 1 || sel.Indirect()
		targets = append(targets, devirtMethodTarget{
			recvType: ct,
			fnObj:    origObj,
			sum:      adjustPromotedMethodSummary(sum, promoted),
			promoted: promoted,
		})
	}
	if len(targets) == 0 {
		return nil, reasonOpenWorld
	}
	sort.Slice(targets, func(i, j int) bool {
		return targets[i].fnObj.FullName() < targets[j].fnObj.FullName()
	})
	return targets, reasonNone
}

// adjustPromotedMethodSummary conservatively widens receiver links for promoted methods (whose
// receiver is an embedded field rather than the outer concrete value), mirroring wrapperSummary.
func adjustPromotedMethodSummary(s *summary, promoted bool) *summary {
	if !promoted || s == nil || s.pessimistic || len(s.links) == 0 {
		return s
	}
	hasRecvLink := false
	for _, l := range s.links {
		if l.A == 0 {
			hasRecvLink = true
			break
		}
	}
	if !hasRecvLink {
		return s
	}
	out := *s
	out.leakParam = slices.Clone(s.leakParam)
	out.freshResult = slices.Clone(s.freshResult)
	nParams := len(out.leakParam)
	var kept []Link
	for _, l := range s.links {
		if l.A != 0 {
			kept = append(kept, l)
			continue
		}
		if nParams > 0 {
			out.leakParam[0] = true
		}
		if l.B < nParams {
			out.leakParam[l.B] = true
		} else {
			out.fresh = false
			if k := l.B - nParams; k >= 0 && k < len(out.freshResult) {
				out.freshResult[k] = false
			}
		}
	}
	out.links = kept
	return &out
}

// resolveDynamicCall resolves an unresolved dynamic function value using bounded origin tracing
// first and the VTA function-flow graph second, returning a structured pessimisticReason on
// fallback. If the bounded origin walk is cut (q.cut), resolveDynamicCall stops and returns
// reasonBudgetExceeded so the call remains consistent with applyCallContract's cut reporting.
func (st *state) resolveDynamicCall(fn *ssa.Function, v ssa.Value) ([]calledFunc, pessimisticReason) {
	if st.contracts != nil {
		q := st.ask()
		leaves, incomplete := q.origins(fn, v)
		if q.cut {
			return nil, reasonBudgetExceeded
		}
		if !incomplete && len(leaves) > 0 {
			var targets []calledFunc
			allKnown := true
			for _, lf := range leaves {
				var t calledFunc
				switch x := lf.v.(type) {
				case *ssa.Function:
					t.fn = x
				case *ssa.MakeClosure:
					t.fn, _ = x.Fn.(*ssa.Function)
					t.mc = x
				}
				if t.fn == nil {
					allKnown = false
					break
				}
				if !slices.Contains(targets, t) {
					targets = append(targets, t)
				}
			}
			if allKnown && len(targets) > 0 {
				return targets, reasonNone
			}
		}
	}
	if st.devirt == nil {
		return nil, reasonOpenWorld
	}
	if st.devirt.budgetExceeded {
		return nil, reasonBudgetExceeded
	}
	id, ok := st.devirt.valNode[v]
	if !ok {
		return nil, reasonOpenWorld
	}
	nd := &st.devirt.nodes[id]
	if nd.open != reasonNone {
		return nil, nd.open
	}
	if len(nd.funcs) == 0 {
		return nil, reasonOpenWorld
	}
	out := slices.Clone(nd.funcs)
	sort.Slice(out, func(i, j int) bool {
		return out[i].fn.String() < out[j].fn.String()
	})
	return out, reasonNone
}
