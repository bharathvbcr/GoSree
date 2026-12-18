package ownership

import (
	"go/token"
	"go/types"

	"golang.org/x/tools/go/ssa"
)

// Field-sensitive, directed points-to analysis for computing function write summaries
// (s.writeParam and s.writeFree).
//
// Unlike Steensgaard unification (graph.go), which is bidirectional and field-insensitive and
// therefore taints a shared receiver whenever its fields are copied into or stored alongside a
// fresh local allocation that is subsequently mutated, this analysis tracks directed flow with
// distinct abstract locations per struct field and allocation site:
//
//   - Local allocations (Alloc, MakeSlice, MakeMap, MakeClosure) get ptRootLocal locations.
//   - Parameters and free variables get ptRootParam / ptRootFree locations.
//   - FieldAddr(x, f) projects loc -> field(loc, f), keeping sibling fields disjoint.
//   - Store(addr, val) propagates pts[val] -> memPts[pts[addr]] directionally (never addr -> val).
//   - Writing a field of a local allocation or by-value struct copy marks only ptRootLocal
//     locations, never tainting a parameter receiver.
//   - Writing through a pointer/map/slice field loaded from a parameter (even after copying it
//     through a local struct) propagates the ptRootParam location and marks writeParam[i] = true.
//
// The analysis is bounded by explicit location, edge, and round budgets; if any budget is hit,
// computeWriteSummary falls back conservatively to Steensgaard fwdHas (fail closed).

var (
	writePtsMaxLocs   = 8192
	writePtsMaxEdges  = 65536
	writePtsMaxRounds = 32
	writePtsMaxDepth  = 6
)

type ptRootKind uint8

const (
	ptRootLocal ptRootKind = iota
	ptRootParam
	ptRootFree
	ptRootGlobal
	ptRootUnknown
)

type ptStepKind uint8

const (
	ptStepNone ptStepKind = iota
	ptStepField
	ptStepElem
	ptStepDeref
)

type ptNode struct {
	rootKind ptRootKind
	rootIdx  int
	parent   int
	stepKind ptStepKind
	fieldIdx int
	depth    uint8
}

type ptKey struct {
	parent   int
	stepKind ptStepKind
	fieldIdx int
}

type writePts struct {
	st          *state
	fn          *ssa.Function
	nodes       []ptNode
	intern      map[ptKey]int
	valPts      map[ssa.Value]map[int]bool
	memPts      map[int]map[int]bool
	structCopy  map[int]map[int]bool
	callResLoc  map[ssa.Value]int
	nextLocalID int
	edges       int
	cut         bool
}

func newWritePts(st *state, fn *ssa.Function) *writePts {
	return &writePts{
		st:         st,
		fn:         fn,
		intern:     map[ptKey]int{},
		valPts:     map[ssa.Value]map[int]bool{},
		memPts:     map[int]map[int]bool{},
		structCopy: map[int]map[int]bool{},
		callResLoc: map[ssa.Value]int{},
	}
}

func (w *writePts) newRoot(kind ptRootKind, idx int) int {
	if len(w.nodes) >= writePtsMaxLocs {
		w.cut = true
		return -1
	}
	id := len(w.nodes)
	w.nodes = append(w.nodes, ptNode{
		rootKind: kind,
		rootIdx:  idx,
		parent:   -1,
		stepKind: ptStepNone,
	})
	return id
}

func (w *writePts) step(parent int, kind ptStepKind, fieldIdx int) int {
	if parent < 0 || parent >= len(w.nodes) {
		return -1
	}
	p := w.nodes[parent]
	if int(p.depth) >= writePtsMaxDepth {
		// Depth cap: collapse onto parent so root provenance is preserved and termination is guaranteed.
		return parent
	}
	k := ptKey{parent: parent, stepKind: kind, fieldIdx: fieldIdx}
	if id, ok := w.intern[k]; ok {
		return id
	}
	if len(w.nodes) >= writePtsMaxLocs {
		w.cut = true
		return -1
	}
	id := len(w.nodes)
	w.nodes = append(w.nodes, ptNode{
		rootKind: p.rootKind,
		rootIdx:  p.rootIdx,
		parent:   parent,
		stepKind: kind,
		fieldIdx: fieldIdx,
		depth:    p.depth + 1,
	})
	w.intern[k] = id
	return id
}

func (w *writePts) addVal(v ssa.Value, loc int) bool {
	if v == nil || loc < 0 {
		return false
	}
	s := w.valPts[v]
	if s == nil {
		s = map[int]bool{}
		w.valPts[v] = s
	}
	if s[loc] {
		return false
	}
	if w.edges >= writePtsMaxEdges {
		w.cut = true
		return false
	}
	s[loc] = true
	w.edges++
	return true
}

func (w *writePts) addMem(dst, src int) bool {
	if dst < 0 || src < 0 {
		return false
	}
	s := w.memPts[dst]
	if s == nil {
		s = map[int]bool{}
		w.memPts[dst] = s
	}
	if s[src] {
		return false
	}
	if w.edges >= writePtsMaxEdges {
		w.cut = true
		return false
	}
	s[src] = true
	w.edges++
	return true
}

func (w *writePts) addStructCopy(dst, src int) bool {
	if dst < 0 || src < 0 {
		return false
	}
	s := w.structCopy[dst]
	if s == nil {
		s = map[int]bool{}
		w.structCopy[dst] = s
	}
	if s[src] {
		return false
	}
	if w.edges >= writePtsMaxEdges {
		w.cut = true
		return false
	}
	s[src] = true
	w.edges++
	return true
}

func (w *writePts) copyVal(dst, src ssa.Value) bool {
	changed := false
	for loc := range w.valPts[src] {
		if w.addVal(dst, loc) {
			changed = true
		}
	}
	return changed
}

// isPointerLike reports whether values of type t can carry references to heap memory.
func isPointerLike(t types.Type) bool {
	if t == nil {
		return false
	}
	switch u := t.Underlying().(type) {
	case *types.Pointer, *types.Slice, *types.Map, *types.Interface, *types.Signature, *types.Chan, *types.TypeParam:
		return true
	case *types.Array:
		return isPointerLike(u.Elem())
	case *types.Struct:
		for f := range u.Fields() {
			if isPointerLike(f.Type()) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// computeWriteSummary computes field-sensitive writeParam and writeFree for fn.
// Falls back to Steensgaard fwdHas if any analysis budget is exceeded.
func computeWriteSummary(fn *ssa.Function, g *graph, st *state) (writeParam, writeFree []bool) {
	writeParam = make([]bool, len(fn.Params))
	writeFree = make([]bool, len(fn.FreeVars))
	if len(fn.Blocks) == 0 {
		return writeParam, writeFree
	}

	w := newWritePts(st, fn)

	// 1. Seed parameters, free variables, and local allocations / globals.
	for i, p := range fn.Params {
		w.addVal(p, w.newRoot(ptRootParam, i))
	}
	for j, fv := range fn.FreeVars {
		w.addVal(fv, w.newRoot(ptRootFree, j))
	}
	globalIDs := map[*ssa.Global]int{}
	globalRoot := func(gl *ssa.Global) int {
		if id, ok := globalIDs[gl]; ok {
			return id
		}
		id := w.newRoot(ptRootGlobal, len(globalIDs))
		globalIDs[gl] = id
		return id
	}
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			switch x := ins.(type) {
			case *ssa.Alloc, *ssa.MakeSlice, *ssa.MakeMap, *ssa.MakeClosure:
				w.addVal(x.(ssa.Value), w.newRoot(ptRootLocal, w.nextLocalID))
				w.nextLocalID++
			}
			var opBuf [8]*ssa.Value
			for _, op := range ins.Operands(opBuf[:0]) {
				if op != nil && *op != nil {
					if gl, ok := (*op).(*ssa.Global); ok {
						w.addVal(gl, globalRoot(gl))
					}
				}
			}
		}
	}

	// 2. Fixed-point propagation of directed field-sensitive points-to constraints.
	for round := 0; round < writePtsMaxRounds && !w.cut; round++ {
		changed := false
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				if w.cut {
					break
				}
				if w.propagateInstr(ins) {
					changed = true
				}
			}
		}
		if !changed {
			break
		}
	}

	if w.cut {
		// Budget exceeded: fail closed to Steensgaard fwdHas.
		isWrite := func(e event) bool { return e.kind == evWrite }
		for i, p := range fn.Params {
			if n := g.val(p); n != nil {
				writeParam[i] = fwdHas(g, n, isWrite)
			}
		}
		for j, fv := range fn.FreeVars {
			if n := g.val(fv); n != nil {
				writeFree[j] = fwdHas(g, n, isWrite)
			}
		}
		return writeParam, writeFree
	}

	// 3. Collect all unguarded writes and map written abstract locations back to root params/freevars.
	markWritten := func(v ssa.Value) {
		for loc := range w.valPts[v] {
			if loc < 0 || loc >= len(w.nodes) {
				continue
			}
			nd := w.nodes[loc]
			switch nd.rootKind {
			case ptRootParam:
				if nd.rootIdx >= 0 && nd.rootIdx < len(writeParam) {
					writeParam[nd.rootIdx] = true
				}
			case ptRootFree:
				if nd.rootIdx >= 0 && nd.rootIdx < len(writeFree) {
					writeFree[nd.rootIdx] = true
				}
			}
		}
	}

	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			if wr, ok := writeOf(ins); ok {
				if _, guarded := st.slotOf(wr.addr); guarded {
					continue
				}
				if st.isWholeProgVerifiedLockedWrite(fn, ins, wr.addr) {
					continue
				}
				markWritten(wr.addr)
				continue
			}
			c, ok := ins.(ssa.CallInstruction)
			if !ok {
				continue
			}
			cc := c.Common()
			if _, isBuiltin := cc.Value.(*ssa.Builtin); isBuiltin {
				continue
			}
			if cc.IsInvoke() {
				if st.wp != nil {
					if res := st.wp.ResolveCall(c); res.Closed && len(res.Targets) > 0 {
						// Check receiver (index 0) and args (index i+1) against every VTA target.
						for _, callee := range res.Targets {
							if st.wholeProgTargetWrites(callee, 0) && !st.cls.Shareable(cc.Value.Type()) {
								if _, guarded := st.slotOf(cc.Value); !guarded {
									markWritten(cc.Value)
								}
							}
							for i, a := range cc.Args {
								if st.wholeProgTargetWrites(callee, i+1) && !st.cls.Shareable(a.Type()) {
									if _, guarded := st.slotOf(a); !guarded {
										markWritten(a)
									}
								}
							}
						}
						continue
					}
				}
				if !st.cls.Shareable(cc.Value.Type()) {
					if _, guarded := st.slotOf(cc.Value); !guarded {
						markWritten(cc.Value)
					}
				}
				for _, a := range cc.Args {
					if !st.cls.Shareable(a.Type()) {
						if _, guarded := st.slotOf(a); !guarded {
							markWritten(a)
						}
					}
				}
				continue
			}
			targets, rest := callTargets(cc.Value)
			if len(rest) > 0 {
				if known, all := st.calledFunctions(fn, cc.Value); all {
					targets, rest = targets[:0], nil
					for _, k := range known {
						t := callTarget{fn: k.fn}
						if k.mc != nil && k.mc.Parent() == fn {
							t.mc = k.mc
						}
						targets = append(targets, t)
					}
				}
			}
			if len(rest) > 0 && st.wp != nil {
				if res := st.wp.ResolveCall(c); res.Closed && len(res.Targets) > 0 {
					targets, rest = targets[:0], nil
					for _, callee := range res.Targets {
						targets = append(targets, callTarget{fn: callee})
					}
				}
			}
			for _, t := range targets {
				sum := st.summary(t.fn)
				for i, a := range cc.Args {
					writesArg := sum.writes(i)
					if st.wp != nil && t.fn.Pkg != st.ssa.Pkg {
						writesArg = st.wholeProgTargetWrites(t.fn, i)
					}
					if writesArg && !st.cls.Shareable(a.Type()) {
						if _, guarded := st.slotOf(a); !guarded {
							markWritten(a)
						}
					}
				}
				if t.mc != nil {
					for j, bv := range t.mc.Bindings {
						if sum.writesFree(j) && !st.cls.Shareable(bv.Type()) {
							if _, guarded := st.slotOf(bv); !guarded {
								markWritten(bv)
							}
						}
					}
				}
			}
			if len(rest) > 0 {
				for _, a := range cc.Args {
					if !st.cls.Shareable(a.Type()) {
						if _, guarded := st.slotOf(a); !guarded {
							markWritten(a)
						}
					}
				}
				for _, r := range rest {
					if !st.cls.Shareable(r.Type()) {
						if _, guarded := st.slotOf(r); !guarded {
							markWritten(r)
						}
					}
				}
			}
		}
	}

	return writeParam, writeFree
}

func (w *writePts) propagateInstr(ins ssa.Instruction) bool {
	changed := false
	switch x := ins.(type) {
	case *ssa.FieldAddr:
		for loc := range w.valPts[x.X] {
			floc := w.step(loc, ptStepField, x.Field)
			if w.addVal(x, floc) {
				changed = true
			}
			// If loc holds a value-copied struct from src, project src's field into floc's contents.
			for src := range w.structCopy[loc] {
				srcField := w.step(src, ptStepField, x.Field)
				if w.addStructCopy(floc, srcField) {
					changed = true
				}
				if elemType := pointee(x.Type()); elemType != nil && isPointerLike(elemType) {
					if w.addMem(floc, w.step(srcField, ptStepDeref, 0)) {
						changed = true
					}
				}
			}
		}
	case *ssa.IndexAddr:
		for loc := range w.valPts[x.X] {
			eloc := w.step(loc, ptStepElem, 0)
			if w.addVal(x, eloc) {
				changed = true
			}
			for src := range w.structCopy[loc] {
				srcElem := w.step(src, ptStepElem, 0)
				if w.addStructCopy(eloc, srcElem) {
					changed = true
				}
				if elemType := pointee(x.Type()); elemType != nil && isPointerLike(elemType) {
					if w.addMem(eloc, w.step(srcElem, ptStepDeref, 0)) {
						changed = true
					}
				}
			}
		}
	case *ssa.Slice:
		if w.copyVal(x, x.X) {
			changed = true
		}
	case *ssa.Field:
		for loc := range w.valPts[x.X] {
			floc := w.step(loc, ptStepField, x.Field)
			if w.addVal(x, floc) {
				changed = true
			}
			for vloc := range w.memPts[floc] {
				if w.addVal(x, vloc) {
					changed = true
				}
			}
			for src := range w.structCopy[loc] {
				srcField := w.step(src, ptStepField, x.Field)
				if w.addStructCopy(floc, srcField) {
					changed = true
				}
				if isPointerLike(x.Type()) {
					if w.addVal(x, srcField) {
						changed = true
					}
				}
			}
		}
	case *ssa.Index:
		for loc := range w.valPts[x.X] {
			eloc := w.step(loc, ptStepElem, 0)
			if w.addVal(x, eloc) {
				changed = true
			}
			for vloc := range w.memPts[eloc] {
				if w.addVal(x, vloc) {
					changed = true
				}
			}
			for src := range w.structCopy[loc] {
				srcElem := w.step(src, ptStepElem, 0)
				if w.addStructCopy(eloc, srcElem) {
					changed = true
				}
				if isPointerLike(x.Type()) {
					if w.addVal(x, srcElem) {
						changed = true
					}
				}
			}
		}
	case *ssa.Lookup:
		elemType := x.Type()
		if x.CommaOk {
			if tup, ok := elemType.(*types.Tuple); ok && tup.Len() > 0 {
				elemType = tup.At(0).Type()
			}
		}
		for loc := range w.valPts[x.X] {
			eloc := w.step(loc, ptStepElem, 0)
			if w.addVal(x, eloc) {
				changed = true
			}
			for vloc := range w.memPts[eloc] {
				if w.addVal(x, vloc) {
					changed = true
				}
			}
			for src := range w.structCopy[loc] {
				if isPointerLike(elemType) {
					if w.addVal(x, w.step(src, ptStepElem, 0)) {
						changed = true
					}
				}
			}
		}
	case *ssa.ChangeType:
		changed = w.copyVal(x, x.X)
	case *ssa.Convert:
		changed = w.copyVal(x, x.X)
	case *ssa.MakeInterface:
		changed = w.copyVal(x, x.X)
	case *ssa.ChangeInterface:
		changed = w.copyVal(x, x.X)
	case *ssa.TypeAssert:
		changed = w.copyVal(x, x.X)
	case *ssa.Phi:
		for _, e := range x.Edges {
			if w.copyVal(x, e) {
				changed = true
			}
		}
	case *ssa.Extract:
		if call, ok := x.Tuple.(*ssa.Call); ok {
			if w.propagateCallResult(call, x, x.Index) {
				changed = true
			}
		} else if w.copyVal(x, x.Tuple) {
			changed = true
		}
	case *ssa.Store:
		_, isStruct := x.Val.Type().Underlying().(*types.Struct)
		_, isArray := x.Val.Type().Underlying().(*types.Array)
		for dst := range w.valPts[x.Addr] {
			for src := range w.valPts[x.Val] {
				if isStruct || isArray {
					if w.addStructCopy(dst, src) {
						changed = true
					}
				} else {
					if w.addMem(dst, src) {
						changed = true
					}
				}
			}
		}
	case *ssa.MapUpdate:
		for mloc := range w.valPts[x.Map] {
			eloc := w.step(mloc, ptStepElem, 0)
			for src := range w.valPts[x.Value] {
				if w.addMem(eloc, src) {
					changed = true
				}
			}
		}
	case *ssa.UnOp:
		if x.Op == token.MUL {
			for loc := range w.valPts[x.X] {
				for vloc := range w.memPts[loc] {
					if w.addVal(x, vloc) {
						changed = true
					}
				}
				for src := range w.structCopy[loc] {
					if w.addVal(x, src) {
						changed = true
					}
				}
				if loc >= 0 && loc < len(w.nodes) && w.nodes[loc].rootKind != ptRootLocal {
					if w.addVal(x, w.step(loc, ptStepDeref, 0)) {
						changed = true
					}
				}
			}
		}
	case *ssa.Call:
		if x.Call.Signature().Results().Len() == 1 {
			if w.propagateCallResult(x, x, 0) {
				changed = true
			}
		}
		if w.propagateCallArgLinks(x) {
			changed = true
		}
	}
	return changed
}

func (w *writePts) callResultLocal(res ssa.Value) int {
	if id, ok := w.callResLoc[res]; ok {
		return id
	}
	id := w.newRoot(ptRootLocal, w.nextLocalID)
	w.nextLocalID++
	if id >= 0 {
		w.callResLoc[res] = id
	}
	return id
}

func (w *writePts) propagateCallResult(call *ssa.Call, res ssa.Value, k int) bool {
	cc := call.Common()
	if b, ok := cc.Value.(*ssa.Builtin); ok {
		if b.Name() == "append" && len(cc.Args) > 0 {
			return w.copyVal(res, cc.Args[0])
		}
		return false
	}
	callee := cc.StaticCallee()
	if callee == nil {
		return false
	}
	sum := w.st.summary(callee)
	if sum == nil || sum.pessimistic {
		return false
	}
	changed := false
	nArgs := len(cc.Args)
	for _, l := range sum.links {
		if l.B == nArgs+k && l.A < nArgs {
			for loc := range w.valPts[cc.Args[l.A]] {
				target := loc
				for d := 0; d < l.DepthA; d++ {
					target = w.step(target, ptStepDeref, 0)
				}
				if l.DepthB == 0 {
					if w.addVal(res, target) {
						changed = true
					}
				} else {
					// DepthB > 0: res is a fresh local container whose pointees
					// (at least DepthB pointers below res) alias target. Writing
					// fields of res itself writes only the local container; writing
					// through pointer/map/slice fields loaded from res reaches target.
					localRes := w.callResultLocal(res)
					if w.addVal(res, localRes) {
						changed = true
					}
					if w.addStructCopy(localRes, target) {
						changed = true
					}
					if w.addMem(localRes, target) {
						changed = true
					}
				}
			}
		}
	}
	return changed
}

func (w *writePts) propagateCallArgLinks(call *ssa.Call) bool {
	cc := call.Common()
	callee := cc.StaticCallee()
	if callee == nil {
		return false
	}
	sum := w.st.summary(callee)
	if sum == nil || sum.pessimistic {
		return false
	}
	changed := false
	nArgs := len(cc.Args)
	for _, l := range sum.links {
		if l.A < nArgs && l.B < nArgs {
			// Link between two arguments: propagate pointees into each other's deref memory.
			for locA := range w.valPts[cc.Args[l.A]] {
				for locB := range w.valPts[cc.Args[l.B]] {
					if w.addMem(locA, locB) {
						changed = true
					}
					if w.addMem(locB, locA) {
						changed = true
					}
				}
			}
		}
	}
	return changed
}
