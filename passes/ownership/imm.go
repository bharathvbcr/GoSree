package ownership

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/internal/kinds"
)

// validateImm decides which //gosree:imm annotations hold. An imm type must be a struct whose fields
// are all unexported (so only its own package can write them) and all shareable, except fields
// annotated //gosree:guarded_by, which may have any type: SAFE009 checks every access to them under the
// struct's own mutex. Validity is computed to a fixpoint because a field may point to another imm
// type of the same package.
func (st *state) validateImm() {
	st.imm = map[*types.TypeName]bool{}
	for tn := range st.ix.ImmTypes {
		st.imm[tn] = true
	}
	problems := map[*types.TypeName]string{}
	for changed := true; changed; {
		changed = false
		cls := kinds.NewClassifier(func(tn *types.TypeName) bool {
			if tn.Pkg() == st.pass.Pkg {
				return st.imm[tn]
			}
			var f ImmFact
			return st.pass.ImportObjectFact(tn, &f) && f.Imm
		})
		for _, tn := range slices.SortedFunc(maps.Keys(st.imm), func(a, b *types.TypeName) int {
			return cmp.Or(cmp.Compare(st.ix.ImmTypes[a], st.ix.ImmTypes[b]), strings.Compare(a.Name(), b.Name()))
		}) {
			if !st.imm[tn] {
				continue
			}
			if msg := immShapeProblem(tn, cls, st.ix.Guarded); msg != "" {
				st.imm[tn] = false
				problems[tn] = msg
				changed = true
			}
		}
	}
	bad := slices.SortedFunc(maps.Keys(problems), func(a, b *types.TypeName) int {
		return cmp.Or(cmp.Compare(st.ix.ImmTypes[a], st.ix.ImmTypes[b]), strings.Compare(a.Name(), b.Name()))
	})
	for _, tn := range bad {
		prefix := annot.Prefix + "imm"
		st.report(st.ix.ImmTypes[tn], Imm, fmt.Sprintf("%s type %s is not immutable: %s", prefix, tn.Name(), problems[tn]))
	}
}

func immNestedProblem(fieldPath string, fieldType, curType, rootNamed types.Type, cls *kinds.Classifier, seen map[types.Type]bool) string {
	cur := types.Unalias(curType)
	if seen[cur] {
		return ""
	}
	if _, isNamed := cur.(*types.Named); isNamed && cur != rootNamed {
		return ""
	}
	seen[cur] = true
	switch u := cur.Underlying().(type) {
	case *types.Chan:
		if !cls.Shareable(u.Elem()) {
			return fmt.Sprintf("field %s has type %s", fieldPath, fieldType)
		}
		if prob := immNestedProblem(fieldPath, fieldType, u.Elem(), rootNamed, cls, seen); prob != "" {
			return prob
		}
	case *types.Array:
		if prob := immNestedProblem(fieldPath, fieldType, u.Elem(), rootNamed, cls, seen); prob != "" {
			return prob
		}
	case *types.Struct:
		for sf := range u.Fields() {
			subPath := fieldPath + "." + sf.Name()
			if sf.Exported() {
				return fmt.Sprintf("field %s is exported, so other packages could write it", subPath)
			}
			if prob := immNestedProblem(subPath, sf.Type(), sf.Type(), rootNamed, cls, seen); prob != "" {
				return prob
			}
		}
	}
	return ""
}

func immShapeProblem(tn *types.TypeName, cls *kinds.Classifier, guarded map[*types.Var]*types.Var) string {
	if _, isNamed := tn.Type().(*types.Named); !isNamed {
		return "it must be a defined struct type"
	}
	s, ok := tn.Type().Underlying().(*types.Struct)
	if !ok {
		return "it must be a struct type"
	}
	for f := range s.Fields() {
		if f.Exported() {
			return fmt.Sprintf("field %s is exported, so other packages could write it", f.Name())
		}
		if guarded[f.Origin()] != nil {
			continue
		}
		if prob := immNestedProblem(f.Name(), f.Type(), f.Type(), tn.Type(), cls, map[types.Type]bool{}); prob != "" {
			return prob
		}
		if !cls.Shareable(f.Type()) {
			return fmt.Sprintf("field %s has type %s, which can hold shared mutable memory (imm fields may be pointer-free values, strings, pointers to imm types, or shared-by-design types)", f.Name(), f.Type())
		}
	}
	return ""
}

func (st *state) isImmNamed(t types.Type) bool {
	n, ok := types.Unalias(t).(*types.Named)
	if !ok {
		return false
	}
	tn := n.Origin().Obj()
	if tn.Pkg() == st.pass.Pkg {
		return st.imm[tn]
	}
	var f ImmFact
	return st.pass.ImportObjectFact(tn, &f) && f.Imm
}

func pointee(t types.Type) types.Type {
	if p, ok := t.Underlying().(*types.Pointer); ok {
		return p.Elem()
	}
	return nil
}

type immVarInfo struct {
	vals  map[ssa.Value]types.Type
	cells map[ssa.Value]types.Type
}

func (st *state) immVarInfoOf(fn *ssa.Function) *immVarInfo {
	if fn == nil || st.ix == nil || len(st.ix.ImmVars) == 0 {
		return nil
	}
	if st.immVars == nil {
		st.immVars = map[*ssa.Function]*immVarInfo{}
	}
	if info, ok := st.immVars[fn]; ok {
		return info
	}
	info := &immVarInfo{
		vals:  map[ssa.Value]types.Type{},
		cells: map[ssa.Value]types.Type{},
	}
	for _, p := range fn.Params {
		if v, ok := p.Object().(*types.Var); ok && st.ix.IsImm(v) {
			if pt := pointee(v.Type()); pt != nil {
				info.vals[p] = pt
			}
		}
	}
	for _, fv := range fn.FreeVars {
		if !fv.Pos().IsValid() {
			continue
		}
		for v := range st.ix.ImmVars {
			if v.Pos() == fv.Pos() && v.Name() == fv.Name() {
				if pt := pointee(v.Type()); pt != nil {
					if types.Identical(fv.Type(), v.Type()) {
						info.vals[fv] = pt
					} else {
						info.cells[fv] = pt
					}
				}
				break
			}
		}
	}
	for _, l := range fn.Locals {
		if !l.Pos().IsValid() {
			continue
		}
		for v := range st.ix.ImmVars {
			if v.Pos() == l.Pos() && v.Name() == l.Name() {
				if pt := pointee(v.Type()); pt != nil {
					info.cells[l] = pt
				}
				break
			}
		}
	}
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			switch ins := ins.(type) {
			case *ssa.Alloc:
				if !ins.Pos().IsValid() {
					continue
				}
				for v := range st.ix.ImmVars {
					if v.Pos() == ins.Pos() && v.Name() == ins.Comment {
						if pt := pointee(v.Type()); pt != nil {
							info.cells[ins] = pt
						}
						break
					}
				}
			case *ssa.DebugRef:
				v, ok := ins.Object().(*types.Var)
				if !ok || !st.ix.IsImm(v) {
					continue
				}
				pt := pointee(v.Type())
				if pt == nil {
					continue
				}
				if ins.IsAddr {
					info.cells[ins.X] = pt
				} else {
					info.vals[ins.X] = pt
				}
			}
		}
	}
	if syntax := fn.Syntax(); syntax != nil && st.pass != nil && st.pass.TypesInfo != nil {
		bindRHS := func(rhs ast.Expr, pt types.Type) {
			if rhs == nil || pt == nil {
				return
			}
			r := unparen(rhs)
			if id, ok := r.(*ast.Ident); ok {
				if srcVar, ok := st.pass.TypesInfo.ObjectOf(id).(*types.Var); ok {
					for _, p := range fn.Params {
						if p.Object() == srcVar {
							info.vals[p] = pt
						}
					}
					for _, l := range fn.Locals {
						if l.Pos().IsValid() && l.Pos() == srcVar.Pos() && l.Comment == srcVar.Name() {
							info.cells[l] = pt
						}
					}
					for _, b := range fn.Blocks {
						for _, ins := range b.Instrs {
							if a, ok := ins.(*ssa.Alloc); ok && a.Pos().IsValid() && a.Pos() == srcVar.Pos() && a.Comment == srcVar.Name() {
								info.cells[a] = pt
							}
						}
					}
				}
			} else if ue, ok := r.(*ast.UnaryExpr); ok && ue.Op == token.AND {
				if id, ok := unparen(ue.X).(*ast.Ident); ok {
					if srcVar, ok := st.pass.TypesInfo.ObjectOf(id).(*types.Var); ok {
						for _, l := range fn.Locals {
							if l.Pos().IsValid() && l.Pos() == srcVar.Pos() && l.Comment == srcVar.Name() {
								info.vals[l] = pt
							}
						}
						for _, b := range fn.Blocks {
							for _, ins := range b.Instrs {
								if a, ok := ins.(*ssa.Alloc); ok && a.Pos().IsValid() && a.Pos() == srcVar.Pos() && a.Comment == srcVar.Name() {
									info.vals[a] = pt
								}
							}
						}
					}
				}
			}
			lo, hi := rhs.Pos(), rhs.End()
			if lo.IsValid() && hi.IsValid() {
				for _, b := range fn.Blocks {
					for _, ins := range b.Instrs {
						val, ok := ins.(ssa.Value)
						if !ok || !ins.Pos().IsValid() || ins.Pos() < lo || ins.Pos() > hi {
							continue
						}
						if p := pointee(val.Type()); p != nil && types.Identical(p, pt) {
							info.vals[val] = pt
						}
					}
				}
			}
		}
		ast.Inspect(syntax, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.ValueSpec:
				for i, id := range node.Names {
					v, ok := st.pass.TypesInfo.Defs[id].(*types.Var)
					if !ok || !st.ix.IsImm(v) {
						continue
					}
					pt := pointee(v.Type())
					if i < len(node.Values) {
						bindRHS(node.Values[i], pt)
					}
				}
			case *ast.AssignStmt:
				for i, lhs := range node.Lhs {
					id, ok := unparen(lhs).(*ast.Ident)
					if !ok {
						continue
					}
					v, ok := st.pass.TypesInfo.ObjectOf(id).(*types.Var)
					if !ok || !st.ix.IsImm(v) {
						continue
					}
					pt := pointee(v.Type())
					if i < len(node.Rhs) {
						bindRHS(node.Rhs[i], pt)
					}
				}
			case *ast.Ident:
				v, ok := st.pass.TypesInfo.ObjectOf(node).(*types.Var)
				if !ok || !st.ix.IsImm(v) {
					return true
				}
				pt := pointee(v.Type())
				if pt == nil {
					return true
				}
				if val, isAddr := fn.ValueForExpr(node); val != nil {
					if isAddr {
						info.cells[val] = pt
					} else {
						info.vals[val] = pt
					}
				}
			}
			return true
		})
	}
	st.immVars[fn] = info
	return info
}

func (st *state) immVarType(v ssa.Value) types.Type {
	if v == nil || st.ix == nil || len(st.ix.ImmVars) == 0 {
		return nil
	}
	if p, ok := v.(*ssa.Parameter); ok {
		if vr, ok := p.Object().(*types.Var); ok && st.ix.IsImm(vr) {
			return pointee(vr.Type())
		}
	}
	fn := v.Parent()
	if info := st.immVarInfoOf(fn); info != nil {
		if it := info.vals[v]; it != nil {
			return it
		}
	}
	if u, ok := v.(*ssa.UnOp); ok && u.Op == token.MUL {
		if g, ok := u.X.(*ssa.Global); ok {
			if vr, ok := g.Object().(*types.Var); ok && st.ix.IsImm(vr) {
				return pointee(vr.Type())
			}
		}
		if info := st.immVarInfoOf(fn); info != nil {
			if it := info.cells[u.X]; it != nil {
				return it
			}
		}
	}
	return nil
}

// checkImmStores reports SAFE005 for writes into imm memory outside its composite literal, for
// taking the address of an imm variable (which would let it be reassigned under a sharer), and for
// mutable borrows targeting fields of immutable types.
func (st *state) checkImmStores(fn *ssa.Function) {
	forEachInstr(fn, func(ins ssa.Instruction) {
		switch ins := ins.(type) {
		case *ssa.Store:
			st.checkImmStore(ins)
		case *ssa.Alloc:
			st.checkImmAddr(ins)
		case *ssa.FieldAddr:
			st.checkImmFieldCall(ins)
		case *ssa.UnOp:
			if ins.Op == token.MUL {
				if it := st.immVarType(ins); it != nil {
					st.checkImmDerivedCalls(ins.Pos(), it, ins, map[ssa.Value]bool{})
				}
			}
		default:
			if w, ok := writeOf(ins); ok {
				st.checkImmWrite(ins, w.addr)
			}
		}
	})
	if info := st.immVarInfoOf(fn); info != nil {
		for _, p := range fn.Params {
			if it := info.vals[p]; it != nil {
				st.checkImmDerivedCalls(p.Pos(), it, p, map[ssa.Value]bool{})
			}
		}
		for _, fv := range fn.FreeVars {
			if it := info.vals[fv]; it != nil {
				st.checkImmDerivedCalls(fv.Pos(), it, fv, map[ssa.Value]bool{})
			}
		}
		forEachInstr(fn, func(ins ssa.Instruction) {
			if val, ok := ins.(ssa.Value); ok {
				if it := info.vals[val]; it != nil {
					st.checkImmDerivedCalls(ins.Pos(), it, val, map[ssa.Value]bool{})
				}
			}
		})
	}
	st.checkImmBorrows(fn)
}

// immInValueType returns the first imm type a value of type t holds by value (t itself, an array
// element, or a field that is not guarded), or nil. The answer depends on the type alone, so it is
// kept for the pass: the search used to start again at every store and to stop after 16 types,
// which made any struct with more field types than that look free of imm values.
func (st *state) immInValueType(t types.Type) types.Type {
	if t == nil {
		return nil
	}
	if it, ok := st.immIn[t]; ok {
		return it
	}
	if st.immIn == nil {
		st.immIn = map[types.Type]types.Type{}
	}
	// A value cannot hold itself, so a type met again while it is being searched (only possible in
	// code that does not type-check) adds nothing.
	st.immIn[t] = nil
	var it types.Type
	if st.isImmNamed(t) {
		it = t
	} else {
		switch u := t.Underlying().(type) {
		case *types.Array:
			it = st.immInValueType(u.Elem())
		case *types.Struct:
			for i := 0; i < u.NumFields() && it == nil; i++ {
				if f := u.Field(i); st.ix.Guarded[f.Origin()] == nil {
					it = st.immInValueType(f.Type())
				}
			}
		}
	}
	st.immIn[t] = it
	return it
}

func (st *state) checkImmWrite(ins ssa.Instruction, addr ssa.Value) {
	immType, x, firstPos := st.traceImmAddr(addr, map[ssa.Value]bool{})
	if immType == nil && addr != nil && addr.Type() != nil {
		if sl, ok := addr.Type().Underlying().(*types.Slice); ok {
			immType = st.immInValueType(sl.Elem())
		}
	}
	if immType == nil {
		return
	}
	if a, ok := x.(*ssa.Alloc); ok && a.Comment == "complit" && st.inComplit(a, firstPos) {
		return
	}
	pos := ins.Pos()
	if !pos.IsValid() {
		pos = firstPos
	}
	prefix := annot.Prefix + "imm"
	st.report(pos, Imm, fmt.Sprintf("write to a field of %s, which is %s; imm values are only written by their composite literal", typeName(immType), prefix))
}

// immRet is what one single-result return of a function traces to: the imm type met on the way,
// if any, and the value the trace stopped at. isParam is set when that value is a parameter, and
// param is its index in the function's Params (-1 if it is another function's parameter).
type immRet struct {
	immType types.Type
	root    ssa.Value
	isParam bool
	param   int
}

// immReturns says what each single-result return of callee traces to, computing it once per pass
// where it can. Tracing each return afresh at every call site, with a copy of the caller's seen
// set, explored every ordering of a recursive function's returns: exponential in the number of
// recursive return sites.
//
// Recursion is solved as a fixpoint. A call to a function whose returns are still being traced
// reads its partial result (empty at first). A trace that read its own partial result is repeated
// from its latest result until that result stops changing (at most immMaxRounds rounds), so a
// self-recursive function that passes an imm address down through a parameter is still followed.
// A trace that read the partial result of a function further out (a member of a larger cycle) is
// provisional: it is kept, with the round it was made in, only until the outermost trace returns,
// and a trace that starts at that function later computes it whole. Caching provisional results
// for the pass made the reported findings depend on which store was checked first.
func (st *state) immReturns(callee *ssa.Function) []immRet {
	if rs, ok := st.immRets[callee]; ok {
		return rs
	}
	if i, busy := st.immBusy[callee]; busy {
		st.readOpen(i) // the frames above i read callee before its returns were known
		return st.immStack[i].partial
	}
	prev, seen := st.immScratch[callee]
	if seen && prev.round == st.immRound {
		// A provisional result stands for a read of the frame it depends on, and only that frame
		// and those above it become provisional. Marking every frame provisional stopped the
		// cycle head after one round whenever a cycle member was called twice in a round.
		if i := st.openDep(prev); i >= 0 {
			st.readOpen(i)
		}
		return prev.rets
	}
	if st.immRets == nil {
		st.immRets = map[*ssa.Function][]immRet{}
		st.immScratch = map[*ssa.Function]immScratchEntry{}
		st.immBusy = map[*ssa.Function]int{}
	}
	top := len(st.immStack)
	st.immBusy[callee] = top
	st.immStack = append(st.immStack, immFrame{fn: callee, partial: prev.rets, dep: -1})
	defer func() {
		delete(st.immBusy, callee)
		if len(st.immStack) == 0 {
			clear(st.immScratch)
		}
	}()
	var rs []immRet
	for round := 1; ; round++ {
		st.immStack[top].read, st.immStack[top].dep = false, -1
		rs = st.traceReturns(callee)
		f := st.immStack[top]
		if !f.read || f.dep >= 0 || immRetsEqual(rs, f.partial) {
			break
		}
		if round == immMaxRounds {
			st.report(callee.Pos(), ImmCut, fmt.Sprintf(
				"what %s returns did not settle after %d passes over its recursive calls, so the result of the last pass is used: a write through what it returns may be missed, or reported against the wrong value",
				callee.Name(), immMaxRounds))
			st.immRound++ // results read from the unsettled partial result are stale
			break
		}
		st.immStack[top].partial = rs
		st.immRound++ // results computed from the old partial result are stale
	}
	dep := st.immStack[top].dep
	st.immStack = st.immStack[:top]
	if dep >= 0 {
		st.immScratch[callee] = immScratchEntry{rets: rs, round: st.immRound, dep: st.immStack[dep].fn}
	} else {
		st.immRets[callee] = rs
	}
	return rs
}

// immMaxRounds bounds the fixpoint for one recursive function. The rounds need not settle: each
// return takes the first entry of the previous result that fits, so a function that calls itself
// with two parameters swapped can alternate between two results for ever. A result that has not
// settled by then is used as it stands and reported (ImmCut), never passed as final.
const immMaxRounds = 8

func (st *state) traceReturns(callee *ssa.Function) []immRet {
	var rs []immRet
	for _, b := range callee.Blocks {
		for _, ins := range b.Instrs {
			ret, ok := ins.(*ssa.Return)
			if !ok || len(ret.Results) != 1 {
				continue
			}
			it, root, _ := st.traceImmAddr(ret.Results[0], map[ssa.Value]bool{})
			r := immRet{immType: it, root: root, param: -1}
			if p, ok := root.(*ssa.Parameter); ok {
				r.isParam, r.param = true, slices.Index(callee.Params, p)
			}
			rs = append(rs, r)
		}
	}
	return rs
}

func immRetsEqual(a, b []immRet) bool {
	return slices.EqualFunc(a, b, func(x, y immRet) bool {
		sameType := x.immType == y.immType || (x.immType != nil && y.immType != nil && types.Identical(x.immType, y.immType))
		return sameType && x.root == y.root && x.isParam == y.isParam && x.param == y.param
	})
}

// immFrame is one immReturns trace in progress. partial is its latest result, read by recursive
// calls; read says a recursive call read it this round. dep is the outermost frame further out
// whose partial result this round's trace read, directly or through a scratch entry, or -1: a
// frame with a dep is provisional, its result not final.
type immFrame struct {
	fn      *ssa.Function
	partial []immRet
	read    bool
	dep     int
}

// immScratchEntry is a provisional result, the round it was computed in, and the function in
// progress, further out, whose partial result it read.
type immScratchEntry struct {
	rets  []immRet
	round int
	dep   *ssa.Function
}

// readOpen records that the trace on top read the partial result of frame i: frame i repeats
// until that result settles, and every frame above it depends on it.
func (st *state) readOpen(i int) {
	st.immStack[i].read = true
	for j := i + 1; j < len(st.immStack); j++ {
		if d := st.immStack[j].dep; d < 0 || i < d {
			st.immStack[j].dep = i
		}
	}
}

// openDep is the frame in progress that a scratch entry of this round depends on, or -1 if none
// is in progress. A dependency that has finished is followed through its own scratch entry when
// it was provisional (it stopped without settling because it read a frame further out), so the
// read lands on that frame. A dependency that finished final in this round ended on the partial
// result the entry read: a frame that went on to another round would have started a new round,
// which makes the entry stale.
func (st *state) openDep(e immScratchEntry) int {
	for fn := e.dep; fn != nil; {
		if i, busy := st.immBusy[fn]; busy {
			return i
		}
		next, ok := st.immScratch[fn]
		if !ok || next.round != st.immRound {
			return -1
		}
		fn = next.dep
	}
	return -1
}

func (st *state) traceImmAddr(v ssa.Value, seen map[ssa.Value]bool) (types.Type, ssa.Value, token.Pos) {
	var immType types.Type
	x := v
	firstPos := token.NoPos
	// Every step goes to a value not seen before, in this function (a call is answered from
	// immReturns, not walked into), so the walk ends when the function's values run out.
	for x != nil && !seen[x] {
		seen[x] = true
		if immType == nil {
			if it := st.immVarType(x); it != nil {
				return it, x, firstPos
			}
		}
		switch a := x.(type) {
		case *ssa.FieldAddr:
			if _, guarded := st.guardedAt(a); guarded {
				return nil, nil, token.NoPos // a guarded field is written under its mutex; SAFE009 checks it
			}
			if t := pointee(a.X.Type()); t != nil && st.isImmNamed(t) && immType == nil {
				immType = t
			}
			if !firstPos.IsValid() {
				firstPos = a.Pos()
			}
			x = a.X
		case *ssa.IndexAddr:
			if !firstPos.IsValid() {
				firstPos = a.Pos()
			}
			x = a.X
		case *ssa.Slice:
			if !firstPos.IsValid() {
				firstPos = a.Pos()
			}
			x = a.X
		case *ssa.ChangeType:
			if t := pointee(a.X.Type()); t != nil && st.isImmNamed(t) && immType == nil {
				immType = t
			}
			if !firstPos.IsValid() {
				firstPos = a.Pos()
			}
			x = a.X
		case *ssa.Convert:
			x = a.X
		case *ssa.Call:
			if callee := a.Call.StaticCallee(); callee != nil && len(callee.Blocks) > 0 {
				for _, r := range st.immReturns(callee) {
					switch {
					case r.isParam:
						if r.param < 0 || r.param >= len(a.Call.Args) {
							continue
						}
						if r.immType != nil {
							if !firstPos.IsValid() {
								firstPos = a.Pos()
							}
							return r.immType, a.Call.Args[r.param], firstPos
						}
						if argIt, argRoot, _ := st.traceImmAddr(a.Call.Args[r.param], seen); argIt != nil {
							if !firstPos.IsValid() {
								firstPos = a.Pos()
							}
							return argIt, argRoot, firstPos
						}
					case r.immType != nil:
						if !firstPos.IsValid() {
							firstPos = a.Pos()
						}
						return r.immType, r.root, firstPos
					}
				}
			}
			return immType, x, firstPos
		case *ssa.Phi:
			for _, e := range a.Edges {
				if it, root, fp := st.traceImmAddr(e, seen); it != nil {
					if !firstPos.IsValid() {
						firstPos = fp
					}
					return it, root, firstPos
				}
			}
			return immType, x, firstPos
		case *ssa.UnOp:
			if a.Op == token.MUL && a.X != nil && a.X.Referrers() != nil {
				for _, ref := range *a.X.Referrers() {
					if store, ok := ref.(*ssa.Store); ok && store.Addr == a.X {
						if it, root, fp := st.traceImmAddr(store.Val, seen); it != nil {
							if !firstPos.IsValid() {
								firstPos = fp
							}
							return it, root, firstPos
						}
					}
				}
			}
			return immType, x, firstPos
		default:
			return immType, x, firstPos
		}
	}
	return immType, x, firstPos
}

func (st *state) checkImmFieldCall(fa *ssa.FieldAddr) {
	if _, guarded := st.guardedAt(fa); guarded {
		return
	}
	if st.cls != nil && st.cls.Shareable(fa.Type()) {
		return
	}
	immType := pointee(fa.X.Type())
	if immType != nil && st.isImmNamed(immType) {
		if a, ok := fa.X.(*ssa.Alloc); ok && a.Comment == "complit" && st.inComplit(a, fa.Pos()) {
			return
		}
		st.checkImmDerivedCalls(fa.Pos(), immType, fa, map[ssa.Value]bool{})
		return
	}
	immType, x, firstPos := st.traceImmAddr(fa, map[ssa.Value]bool{})
	if immType == nil {
		return
	}
	checkPos := firstPos
	if !checkPos.IsValid() {
		checkPos = fa.Pos()
	}
	if a, ok := x.(*ssa.Alloc); ok && a.Comment == "complit" && st.inComplit(a, checkPos) {
		return
	}
	st.checkImmDerivedCalls(fa.Pos(), immType, fa, map[ssa.Value]bool{})
}

func (st *state) checkImmDerivedCalls(fallbackPos token.Pos, immType types.Type, val ssa.Value, seen map[ssa.Value]bool) {
	// The walk follows the uses of val forward inside one function and visits each value once.
	if val == nil || seen[val] || val.Referrers() == nil {
		return
	}
	seen[val] = true
	for _, ref := range *val.Referrers() {
		switch r := ref.(type) {
		case *ssa.FieldAddr, *ssa.IndexAddr, *ssa.Slice, *ssa.ChangeType, *ssa.Convert, *ssa.MakeInterface, *ssa.ChangeInterface, *ssa.Phi, *ssa.UnOp:
			st.checkImmDerivedCalls(fallbackPos, immType, r.(ssa.Value), seen)
		case *ssa.Store:
			if r.Val == val {
				if ia, ok := r.Addr.(*ssa.IndexAddr); ok {
					st.checkImmDerivedCalls(fallbackPos, immType, ia.X, seen)
				} else if alloc, ok := r.Addr.(*ssa.Alloc); ok {
					st.checkImmDerivedCalls(fallbackPos, immType, alloc, seen)
				}
			}
		case *ssa.Call:
			cc := r.Common()
			if _, isBuiltin := cc.Value.(*ssa.Builtin); isBuiltin {
				continue
			}
			callee := cc.StaticCallee()
			if isCapBorrowHelper(callee) {
				continue
			}
			for i, arg := range cc.Args {
				if arg != val {
					continue
				}
				if callee != nil && i < len(callee.Params) {
					if vr, ok := callee.Params[i].Object().(*types.Var); ok {
						if st.ix.IsRob(vr) || st.ix.IsImm(vr) {
							continue
						}
						if st.ix.IsMub(vr) {
							continue // checkImmBorrows reports this
						}
					}
					if sum := st.sums[callee]; sum != nil && !sum.pessimistic {
						if i < len(sum.writeParam) && !sum.writeParam[i] && i < len(sum.leakParam) && !sum.leakParam[i] {
							nArgs := len(cc.Args)
							for _, l := range sum.links {
								if (l.A == i && l.B >= nArgs) || (l.B == i && l.A >= nArgs) {
									st.checkImmDerivedCalls(fallbackPos, immType, r, seen)
									break
								}
							}
							continue
						}
					}
				}
				pos := r.Pos()
				if !pos.IsValid() {
					pos = fallbackPos
				}
				prefix := annot.Prefix + "imm"
				st.report(pos, Imm, fmt.Sprintf("write to a field of %s, which is %s; imm values are only written by their composite literal", typeName(immType), prefix))
			}
		}
	}
}

func (st *state) checkImmStore(s *ssa.Store) {
	// Direct store into a variable of imm type (or a struct/array containing an imm value):
	// reassigning a local variable is allowed; storing through any other pointer is a write to shared immutable memory.
	if pt := pointee(s.Addr.Type()); pt != nil {
		if t := st.immInValueType(pt); t != nil {
			if a, ok := s.Addr.(*ssa.Alloc); ok {
				if a.Comment != "complit" || st.inComplit(a, s.Pos()) {
					return
				}
			}
			st.report(s.Pos(), Imm, fmt.Sprintf("store through a *%s overwrites an immutable value", typeName(pt)))
			return
		}
	}
	// Field or element store: walk back to the root, noting whether any step goes through imm memory.
	immType, x, firstPos := st.traceImmAddr(s.Addr, map[ssa.Value]bool{})
	if immType == nil {
		return
	}
	checkPos := firstPos
	if !checkPos.IsValid() {
		checkPos = s.Pos()
	}
	if a, ok := x.(*ssa.Alloc); ok && a.Comment == "complit" && st.inComplit(a, checkPos) {
		return
	}
	pos := s.Pos()
	if !pos.IsValid() {
		pos = firstPos
	}
	prefix := annot.Prefix + "imm"
	st.report(pos, Imm, fmt.Sprintf("write to a field of %s, which is %s; imm values are only written by their composite literal", typeName(immType), prefix))
}

func (st *state) checkImmAddr(a *ssa.Alloc) {
	if a.Comment == "complit" {
		return
	}
	t := pointee(a.Type())
	if t == nil || !st.isImmNamed(t) {
		return
	}
	for _, r := range *a.Referrers() {
		switch r := r.(type) {
		case *ssa.Store:
			if r.Addr == a {
				continue
			}
		case *ssa.UnOp:
			if r.Op == token.MUL {
				continue
			}
		case *ssa.DebugRef, *ssa.MakeClosure:
			continue
		case *ssa.FieldAddr:
			if onlyReads(r) {
				continue
			}
		}
		prefix := annot.Prefix + "imm"
		st.report(posOf(r, r), Imm, fmt.Sprintf("taking the address of %s, a variable of %s type %s, exposes it to reassignment; construct shared imm values with &%s{...}",
			describe(a), prefix, typeName(t), typeName(t)))
		return
	}
}

func unparen(e ast.Expr) ast.Expr {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok {
			return e
		}
		e = p.X
	}
}

func (st *state) checkImmBorrows(fn *ssa.Function) {
	syntax := fn.Syntax()
	if syntax == nil {
		return
	}
	checkedCalls := map[*ast.CallExpr]bool{}
	ast.Inspect(syntax, func(n ast.Node) bool {
		switch stmt := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range stmt.Lhs {
				id, ok := unparen(lhs).(*ast.Ident)
				if !ok {
					continue
				}
				vr, _ := st.pass.TypesInfo.Defs[id].(*types.Var)
				if vr == nil {
					vr, _ = st.pass.TypesInfo.Uses[id].(*types.Var)
				}
				isMutBorrow := (vr != nil && st.ix.IsMub(vr)) || st.ix.BorrowAt(stmt.Pos()) == annot.BorrowMut
				if !isMutBorrow {
					continue
				}
				if i < len(stmt.Rhs) {
					st.checkMutBorrowExpr(stmt.Pos(), stmt.Rhs[i], checkedCalls)
				}
			}
		case *ast.ValueSpec:
			for i, name := range stmt.Names {
				vr, _ := st.pass.TypesInfo.Defs[name].(*types.Var)
				isMutBorrow := (vr != nil && st.ix.IsMub(vr)) || st.ix.BorrowAt(stmt.Pos()) == annot.BorrowMut
				if !isMutBorrow {
					continue
				}
				if i < len(stmt.Values) {
					st.checkMutBorrowExpr(stmt.Pos(), stmt.Values[i], checkedCalls)
				}
			}
		case *ast.CallExpr:
			if !checkedCalls[stmt] {
				if sym := annot.CapSymbol(st.pass.TypesInfo, stmt.Fun); sym == "BorrowMut" || sym == "BorrowMub" {
					checkedCalls[stmt] = true
					for _, arg := range stmt.Args {
						st.checkMutBorrowExpr(stmt.Pos(), arg, checkedCalls)
					}
					return true
				}
			}
			tv := st.pass.TypesInfo.TypeOf(stmt.Fun)
			if sig, ok := tv.(*types.Signature); ok {
				for i, arg := range stmt.Args {
					if i < sig.Params().Len() {
						param := sig.Params().At(i)
						if st.ix.IsMub(param) {
							st.checkMutBorrowExpr(arg.Pos(), arg, checkedCalls)
						}
					}
				}
			}
		}
		return true
	})
}

func (st *state) immVarTypeOfExpr(expr ast.Expr) types.Type {
	id, ok := unparen(expr).(*ast.Ident)
	if !ok || st.pass == nil || st.pass.TypesInfo == nil {
		return nil
	}
	v, ok := st.pass.TypesInfo.ObjectOf(id).(*types.Var)
	if !ok || !st.ix.IsImm(v) {
		return nil
	}
	if pt := pointee(v.Type()); pt != nil {
		return pt
	}
	return v.Type()
}

func (st *state) checkMutBorrowExpr(pos token.Pos, expr ast.Expr, checkedCalls map[*ast.CallExpr]bool) {
	switch e := unparen(expr).(type) {
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			x := unparen(e.X)
			if sel, ok := x.(*ast.SelectorExpr); ok {
				if imm := st.enclosingImmType(sel.X); imm != nil {
					st.report(pos, Imm, fmt.Sprintf("cannot borrow field of immutable type %s as mutable", typeName(imm)))
				}
			} else if idx, ok := x.(*ast.IndexExpr); ok {
				if imm := st.enclosingImmType(idx.X); imm != nil {
					st.report(pos, Imm, fmt.Sprintf("cannot borrow field of immutable type %s as mutable", typeName(imm)))
				}
			} else {
				if imm := st.immVarTypeOfExpr(x); imm != nil {
					st.report(pos, Imm, fmt.Sprintf("cannot borrow immutable type %s as mutable", typeName(imm)))
					return
				}
				tv := st.pass.TypesInfo.TypeOf(x)
				if tv != nil {
					elem := pointee(tv)
					if elem == nil {
						elem = tv
					}
					if st.isImmNamed(elem) {
						st.report(pos, Imm, fmt.Sprintf("cannot borrow immutable type %s as mutable", typeName(elem)))
					}
				}
			}
		}
	case *ast.Ident, *ast.SelectorExpr:
		if imm := st.enclosingImmType(e); imm != nil {
			st.report(pos, Imm, fmt.Sprintf("cannot borrow immutable type %s as mutable", typeName(imm)))
		}
	case *ast.CallExpr:
		checkedCalls[e] = true
		tv := st.pass.TypesInfo.TypeOf(e)
		if tv != nil {
			elem := pointee(tv)
			if elem == nil {
				elem = tv
			}
			if st.isImmNamed(elem) {
				st.report(pos, Imm, fmt.Sprintf("cannot borrow immutable type %s as mutable", typeName(elem)))
			}
		}
		for _, arg := range e.Args {
			st.checkMutBorrowExpr(pos, arg, checkedCalls)
		}
	}
}

func (st *state) enclosingImmType(expr ast.Expr) types.Type {
	curr := expr
	for curr != nil {
		currExpr := unparen(curr)
		if imm := st.immVarTypeOfExpr(currExpr); imm != nil {
			return imm
		}
		tv := st.pass.TypesInfo.TypeOf(currExpr)
		if tv != nil {
			elem := pointee(tv)
			if elem == nil {
				elem = tv
			}
			if st.isImmNamed(elem) {
				return elem
			}
		}
		switch c := currExpr.(type) {
		case *ast.SelectorExpr:
			curr = c.X
		case *ast.StarExpr:
			curr = c.X
		case *ast.IndexExpr:
			curr = c.X
		default:
			curr = nil
		}
	}
	return nil
}

func onlyReads(v ssa.Value) bool {
	for _, r := range *v.Referrers() {
		switch r := r.(type) {
		case *ssa.UnOp:
			if r.Op != token.MUL {
				return false
			}
		case *ssa.FieldAddr:
			if !onlyReads(r) {
				return false
			}
		case *ssa.DebugRef:
		default:
			return false
		}
	}
	return true
}

func typeName(t types.Type) string {
	if n, ok := types.Unalias(t).(*types.Named); ok {
		return n.Obj().Name()
	}
	return t.String()
}

// inComplit reports whether pos lies inside the composite literal that allocated a.
func (st *state) inComplit(a *ssa.Alloc, pos token.Pos) bool {
	if !pos.IsValid() {
		return false
	}
	lit := st.complitAt(a.Pos())
	return lit != nil && pos >= lit.Lbrace && pos <= lit.Rbrace
}

func (st *state) complitAt(lbrace token.Pos) *ast.CompositeLit {
	for _, f := range st.pass.Files {
		if lbrace < f.FileStart || lbrace > f.FileEnd {
			continue
		}
		var found *ast.CompositeLit
		ast.Inspect(f, func(n ast.Node) bool {
			if found != nil {
				return false
			}
			if cl, ok := n.(*ast.CompositeLit); ok && cl.Lbrace == lbrace {
				found = cl
				return false
			}
			return n == nil || (n.Pos() <= lbrace && lbrace <= n.End())
		})
		return found
	}
	return nil
}
