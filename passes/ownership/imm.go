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
	"github.com/bharathvbcr/gosree/internal/ssautil"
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

func immNestedProblem(fieldPath string, fieldType, curType, rootNamed types.Type, embedded bool, cls *kinds.Classifier, seen map[types.Type]bool) string {
	cur := types.Unalias(curType)
	if seen[cur] {
		return ""
	}
	if _, isNamed := cur.(*types.Named); isNamed && cur != rootNamed && !embedded {
		return ""
	}
	seen[cur] = true
	switch u := cur.Underlying().(type) {
	case *types.Pointer:
		if embedded {
			if prob := immNestedProblem(fieldPath, fieldType, u.Elem(), rootNamed, true, cls, seen); prob != "" {
				return prob
			}
		}
	case *types.Chan:
		if !cls.Shareable(u.Elem()) {
			return fmt.Sprintf("field %s has type %s", fieldPath, fieldType)
		}
		if prob := immNestedProblem(fieldPath, fieldType, u.Elem(), rootNamed, false, cls, seen); prob != "" {
			return prob
		}
	case *types.Array:
		if prob := immNestedProblem(fieldPath, fieldType, u.Elem(), rootNamed, false, cls, seen); prob != "" {
			return prob
		}
	case *types.Struct:
		for sf := range u.Fields() {
			subPath := fieldPath + "." + sf.Name()
			if sf.Exported() {
				return fmt.Sprintf("field %s is exported, so other packages could write it", subPath)
			}
			if prob := immNestedProblem(subPath, sf.Type(), sf.Type(), rootNamed, embedded && sf.Embedded(), cls, seen); prob != "" {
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
		if prob := immNestedProblem(f.Name(), f.Type(), f.Type(), tn.Type(), f.Embedded(), cls, map[types.Type]bool{}); prob != "" {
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
		return st.imm[tn] || st.ix.ImmTypes[tn].IsValid()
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

// checkImmStores reports SAFE005 for writes into imm memory outside its composite literal, for
// taking the address of an imm variable (which would let it be reassigned under a sharer), and for
// mutable borrows targeting fields of immutable types.
func (st *state) checkImmStores(fn *ssa.Function) {
	final := finalCells(st, fn)
	for _, p := range fn.Params {
		if pt := pointee(p.Type()); pt != nil && st.isImmNamed(pt) {
			st.checkImmDerivedCalls(p.Pos(), pt, p, true, map[ssa.Value]bool{})
		}
	}
	for _, fv := range fn.FreeVars {
		if pt := pointee(fv.Type()); pt != nil && st.isImmNamed(pt) {
			st.checkImmDerivedCalls(fv.Pos(), pt, fv, true, map[ssa.Value]bool{})
		}
	}
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		switch ins := ins.(type) {
		case *ssa.Store:
			st.checkImmStore(ins, final)
		case *ssa.Alloc:
			st.checkImmAddr(ins)
		case *ssa.FieldAddr:
			st.checkImmFieldCall(ins)
		default:
			if w, ok := writeOf(ins); ok {
				st.checkImmWrite(ins, w.addr)
			}
			if call, ok := ins.(ssa.CallInstruction); ok {
				st.checkFrozenArgs(call)
			}
		}
		if v, ok := ins.(ssa.Value); ok {
			if pt := pointee(v.Type()); pt != nil && st.isImmNamed(pt) {
				st.checkImmDerivedCalls(ins.Pos(), pt, v, true, map[ssa.Value]bool{})
			}
		}
	})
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
	if st.immSeen == nil {
		st.immSeen = map[ssa.Value]bool{}
	} else {
		clear(st.immSeen)
	}
	immType, x, firstPos := st.traceImmAddr(addr, st.immSeen)
	if immType == nil && addr != nil && addr.Type() != nil {
		if sl, ok := addr.Type().Underlying().(*types.Slice); ok {
			immType = st.immInValueType(sl.Elem())
		}
	}
	if immType == nil {
		st.checkRoOrFrozenWrite(ins, addr)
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

// immRet is what one return value (at result index resIdx) of a function traces to: the imm type
// met on the way, if any, and the value the trace stopped at. isParam is set when that value is a
// parameter, and param is its index in the function's Params (-1 if it is another function's
// parameter).
type immRet struct {
	resIdx  int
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
			if !ok || len(ret.Results) == 0 {
				continue
			}
			for idx, res := range ret.Results {
				it, root, _ := st.traceImmAddr(res, map[ssa.Value]bool{})
				r := immRet{resIdx: idx, immType: it, root: root, param: -1}
				if p, ok := root.(*ssa.Parameter); ok {
					r.isParam, r.param = true, slices.Index(callee.Params, p)
				}
				rs = append(rs, r)
			}
		}
	}
	return rs
}

func immRetsEqual(a, b []immRet) bool {
	return slices.EqualFunc(a, b, func(x, y immRet) bool {
		sameType := x.immType == y.immType || (x.immType != nil && y.immType != nil && types.Identical(x.immType, y.immType))
		return x.resIdx == y.resIdx && sameType && x.root == y.root && x.isParam == y.isParam && x.param == y.param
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

func (st *state) traceImmCallResult(a *ssa.Call, resIdx int, immType types.Type, firstPos token.Pos, seen map[ssa.Value]bool) (types.Type, ssa.Value, token.Pos) {
	if callee := a.Call.StaticCallee(); callee != nil && len(callee.Blocks) > 0 {
		for _, r := range st.immReturns(callee) {
			if r.resIdx != resIdx {
				continue
			}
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
	return immType, a, firstPos
}

func (st *state) traceImmAddr(v ssa.Value, seen map[ssa.Value]bool) (types.Type, ssa.Value, token.Pos) {
	var immType types.Type
	x := v
	firstPos := token.NoPos
	// Every step goes to a value not seen before, in this function (a call is answered from
	// immReturns, not walked into), so the walk ends when the function's values run out.
	for x != nil && !seen[x] {
		seen[x] = true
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
		case *ssa.SliceToArrayPointer:
			if !firstPos.IsValid() {
				firstPos = a.Pos()
			}
			x = a.X
		case *ssa.MultiConvert:
			if ssautil.ConvertsString(a) {
				return immType, x, firstPos // the result is a copy: a write to it does not reach the imm value
			}
			if t := pointee(a.X.Type()); t != nil && st.isImmNamed(t) && immType == nil {
				immType = t
			}
			if !firstPos.IsValid() {
				firstPos = a.Pos()
			}
			x = a.X
		case *ssa.TypeAssert:
			if !firstPos.IsValid() {
				firstPos = a.Pos()
			}
			x = a.X
		case *ssa.ChangeInterface:
			if !firstPos.IsValid() {
				firstPos = a.Pos()
			}
			x = a.X
		case *ssa.Extract:
			if !firstPos.IsValid() {
				firstPos = a.Pos()
			}
			switch tup := a.Tuple.(type) {
			case *ssa.Call:
				return st.traceImmCallResult(tup, a.Index, immType, firstPos, seen)
			case *ssa.TypeAssert:
				if a.Index == 0 {
					x = tup
					continue
				}
				return immType, x, firstPos
			default:
				return immType, x, firstPos
			}
		case *ssa.Call:
			return st.traceImmCallResult(a, 0, immType, firstPos, seen)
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
			if a.Op == token.MUL && a.X != nil {
				if a.X.Referrers() != nil {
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
				if !firstPos.IsValid() {
					firstPos = a.Pos()
				}
				x = a.X
				continue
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
	if immType == nil || !st.isImmNamed(immType) {
		return
	}
	if a, ok := fa.X.(*ssa.Alloc); ok && a.Comment == "complit" && st.inComplit(a, fa.Pos()) {
		return
	}
	st.checkImmDerivedCalls(fa.Pos(), immType, fa, false, map[ssa.Value]bool{})
}

func (st *state) checkImmDerivedCalls(originPos token.Pos, immType types.Type, val ssa.Value, directImm bool, seen map[ssa.Value]bool) {
	// The walk follows the uses of val forward inside one function and visits each value once.
	if val == nil || seen[val] || val.Referrers() == nil {
		return
	}
	seen[val] = true
	for _, ref := range *val.Referrers() {
		switch r := ref.(type) {
		case *ssa.ChangeType, *ssa.Convert, *ssa.MakeInterface, *ssa.ChangeInterface, *ssa.Phi:
			st.checkImmDerivedCalls(originPos, immType, r.(ssa.Value), directImm, seen)
		case *ssa.FieldAddr, *ssa.IndexAddr, *ssa.Slice, *ssa.UnOp:
			if !directImm {
				st.checkImmDerivedCalls(originPos, immType, r.(ssa.Value), directImm, seen)
			}
		case *ssa.Store:
			if r.Val == val {
				if ia, ok := r.Addr.(*ssa.IndexAddr); ok {
					st.checkImmDerivedCalls(originPos, immType, ia.X, directImm, seen)
				} else if alloc, ok := r.Addr.(*ssa.Alloc); ok {
					if directImm {
						if alloc.Referrers() != nil {
							for _, ar := range *alloc.Referrers() {
								if load, ok := ar.(*ssa.UnOp); ok && load.Op == token.MUL {
									st.checkImmDerivedCalls(originPos, immType, load, directImm, seen)
								}
							}
						}
					} else {
						st.checkImmDerivedCalls(originPos, immType, alloc, directImm, seen)
					}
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
				if callee != nil {
					if i < len(callee.Params) {
						if vr, ok := callee.Params[i].Object().(*types.Var); ok {
							if st.ix.IsRob(vr) {
								continue
							}
							if st.ix.IsMub(vr) {
								continue // checkImmBorrows reports this
							}
						}
					}
					if directImm {
						if callee.Pkg != nil && callee.Pkg.Pkg == st.pass.Pkg && i < len(callee.Params) && types.Identical(pointee(callee.Params[i].Type()), immType) {
							continue
						}
						if obj, ok := callee.Object().(*types.Func); ok {
							if c, has := capContracts[obj.Origin().FullName()]; has && slices.Contains(c.publishArgs, i) {
								continue
							}
						}
						if sum := st.summary(callee); sum != nil && !sum.pessimistic && !sum.writes(i) {
							continue
						}
					} else if sum := st.sums[callee]; sum != nil && !sum.pessimistic {
						if i < len(sum.writeParam) && !sum.writeParam[i] && i < len(sum.leakParam) && !sum.leakParam[i] {
							nArgs := len(cc.Args)
							for _, l := range sum.links {
								if (l.A == i && l.B >= nArgs) || (l.B == i && l.A >= nArgs) {
									st.checkImmDerivedCalls(originPos, immType, r, directImm, seen)
									break
								}
							}
							continue
						}
					}
				}
				pos := r.Pos()
				if !pos.IsValid() {
					pos = originPos
				}
				prefix := annot.Prefix + "imm"
				st.report(pos, Imm, fmt.Sprintf("write to a field of %s, which is %s; imm values are only written by their composite literal", typeName(immType), prefix))
			}
		}
	}
}

func (st *state) checkImmStore(s *ssa.Store, final map[ssa.Value]bool) {
	// Direct store into a variable of imm type (or a struct/array containing an imm value):
	// reassigning a local variable is allowed unless captured/escaped; storing through any other
	// pointer is a write to shared immutable memory.
	if pt := pointee(s.Addr.Type()); pt != nil {
		if t := st.immInValueType(pt); t != nil {
			if a, ok := s.Addr.(*ssa.Alloc); ok {
				if a.Comment == "complit" {
					if st.inComplit(a, s.Pos()) {
						return
					}
				} else if !st.allocEscapedAtStore(a, s, final) {
					return
				}
			}
			st.report(s.Pos(), Imm, fmt.Sprintf("store through a *%s overwrites an immutable value", typeName(pt)))
			return
		}
	}
	// Field or element store: walk back to the root, noting whether any step goes through imm memory.
	if st.immSeen == nil {
		st.immSeen = map[ssa.Value]bool{}
	} else {
		clear(st.immSeen)
	}
	immType, x, firstPos := st.traceImmAddr(s.Addr, st.immSeen)
	if immType == nil {
		st.checkRoOrFrozenWrite(s, s.Addr)
		return
	}
	if a, ok := x.(*ssa.Alloc); ok && a.Comment == "complit" && st.inComplit(a, firstPos) {
		return
	}
	pos := s.Pos()
	if !pos.IsValid() {
		pos = firstPos
	}
	prefix := annot.Prefix + "imm"
	st.report(pos, Imm, fmt.Sprintf("write to a field of %s, which is %s; imm values are only written by their composite literal", typeName(immType), prefix))
}

func (st *state) allocEscapedAtStore(a *ssa.Alloc, s *ssa.Store, final map[ssa.Value]bool) bool {
	if a.Referrers() == nil {
		return false
	}
	for _, r := range *a.Referrers() {
		switch r := r.(type) {
		case *ssa.MakeClosure:
			if !final[a] && reachableWithoutKill(r, s, a) {
				return true
			}
		case *ssa.IndexAddr:
			if !onlyReads(r) && reachableWithoutKill(r, s, a) {
				return true
			}
		case *ssa.FieldAddr:
			if !onlyReads(r) && reachableWithoutKill(r, s, a) {
				return true
			}
		case *ssa.Slice:
			if reachableWithoutKill(r, s, a) {
				return true
			}
		case *ssa.Store:
			if r.Addr != a && reachableWithoutKill(r, s, a) {
				return true
			}
		case *ssa.UnOp:
			if r.Op != token.MUL && reachableWithoutKill(r, s, a) {
				return true
			}
		case *ssa.DebugRef:
		default:
			if reachableWithoutKill(r, s, a) {
				return true
			}
		}
	}
	return false
}

func (st *state) checkImmAddr(a *ssa.Alloc) {
	if a.Comment == "complit" {
		return
	}
	t := pointee(a.Type())
	if t == nil {
		return
	}
	if st.immInValueType(t) == nil {
		return
	}
	isDirect := st.isImmNamed(t)
	if !isDirect && a.Comment == "new" {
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
		case *ssa.IndexAddr:
			if !isDirect && onlyReads(r) {
				continue
			}
		}
		prefix := annot.Prefix + "imm"
		st.report(posOf(r, r), Imm, fmt.Sprintf("taking the address of %s, a variable of %s type %s, exposes it to reassignment; construct shared imm values with &%s{...}",
			describe(a), prefix, typeName(t), typeName(t)))
		return
	}
}

func (st *state) checkImmBorrows(fn *ssa.Function) {
	syntax := fn.Syntax()
	if syntax == nil {
		return
	}
	ast.Inspect(syntax, func(n ast.Node) bool {
		switch stmt := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range stmt.Lhs {
				id, ok := ast.Unparen(lhs).(*ast.Ident)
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
					st.checkMutBorrowExpr(stmt.Pos(), stmt.Rhs[i])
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
					st.checkMutBorrowExpr(stmt.Pos(), stmt.Values[i])
				}
			}
		case *ast.CallExpr:
			tv := st.pass.TypesInfo.TypeOf(stmt.Fun)
			if sig, ok := tv.(*types.Signature); ok {
				for i, arg := range stmt.Args {
					if i < sig.Params().Len() {
						param := sig.Params().At(i)
						if st.ix.IsMub(param) {
							st.checkMutBorrowExpr(arg.Pos(), arg)
						}
					}
				}
			}
		}
		return true
	})
}

func (st *state) checkMutBorrowExpr(pos token.Pos, expr ast.Expr) {
	switch e := ast.Unparen(expr).(type) {
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			x := ast.Unparen(e.X)
			if sel, ok := x.(*ast.SelectorExpr); ok {
				if imm := st.enclosingImmType(sel.X); imm != nil {
					st.report(pos, Imm, fmt.Sprintf("cannot borrow field of immutable type %s as mutable", typeName(imm)))
				}
			} else if idx, ok := x.(*ast.IndexExpr); ok {
				if imm := st.enclosingImmType(idx.X); imm != nil {
					st.report(pos, Imm, fmt.Sprintf("cannot borrow field of immutable type %s as mutable", typeName(imm)))
				}
			} else {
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
	case *ast.CallExpr:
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
			st.checkMutBorrowExpr(pos, arg)
		}
	}
}

func (st *state) enclosingImmType(expr ast.Expr) types.Type {
	curr := expr
	for curr != nil {
		currExpr := ast.Unparen(curr)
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

// //gosree:frozen and //gosree:ro are checked, and not trusted. No type, call result or package
// variable becomes shareable because a claim passed: the verifier does not see every write (one
// through an interface, a wrapper's result, reflection, or a map the caller kept), and a claim that
// silenced SAFE002 or SAFE003 wherever the value goes would hide exactly the races it was wrong
// about. The one thing a claim allows is reading the value while goroutines read it too, in the
// function that froze it, and only where sharedFrozen shows from the function's own alias graph
// that nothing can write it any more.

// frozenRegion records a verified local //gosree:frozen phase transition in a function.
type frozenRegion struct {
	freezeIns ssa.Instruction
	dirPos    token.Pos
	afterMask []bool
	region    map[*node]bool
	// again: the function that freezeIns is in is a literal that is inlined where it can run more than once, so
	// that all it does may come after the freeze.
	again bool
}

func (fr *frozenRegion) isAfter(g *graph, ins ssa.Instruction) bool {
	if fr == nil || ins == nil || ins.Block() == nil {
		return false
	}
	// What an inlined literal does is done where the literal is called.
	if ins = g.siteIn(fr.freezeIns.Parent(), ins); ins == nil {
		return true
	}
	if fr.again || blockInMask(fr.afterMask, ins.Block()) {
		return true
	}
	return ins.Block() == fr.freezeIns.Block() && g.idxOf(ins) > g.idxOf(fr.freezeIns)
}

// isFrozenCallResult reports whether call invokes a verified //gosree:frozen constructor whose
// results nothing may write.
func (st *state) isFrozenCallResult(call *ssa.Call) bool {
	if call == nil || call.Call.IsInvoke() {
		return false
	}
	callee := call.Call.StaticCallee()
	if callee == nil {
		return false
	}
	obj, ok := callee.Object().(*types.Func)
	if !ok || obj == nil {
		return false
	}
	return st.isFrozenFuncObj(obj)
}

// isFrozenExtractResult reports whether ext extracts a result from a verified //gosree:frozen
// constructor call.
func (st *state) isFrozenExtractResult(ext *ssa.Extract) bool {
	if ext == nil {
		return false
	}
	call, ok := ext.Tuple.(*ssa.Call)
	if !ok {
		return false
	}
	return st.isFrozenCallResult(call)
}

// validateFrozenFuncs checks every function annotated //gosree:frozen. A frozen constructor must
// return freshly constructed memory (no unverified foreign aliases, no mutable escapes, no
// deferred writes to the return value, and no spawning of writing goroutines over it).
func (st *state) validateFrozenFuncs(fns []*ssa.Function) {
	if len(st.ix.FrozenFuncs) == 0 {
		return
	}
	if st.frozenFuncObjs == nil {
		st.frozenFuncObjs = map[*types.Func]bool{}
	}
	for _, fn := range fns {
		if len(fn.Blocks) == 0 {
			continue
		}
		obj, ok := fn.Object().(*types.Func)
		if !ok || obj == nil || !st.ix.IsFrozenFunc(obj) {
			continue
		}
		g := st.graphOf(fn)
		valid := true
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				ret, ok := ins.(*ssa.Return)
				if !ok {
					continue
				}
				for _, r := range ret.Results {
					n := g.val(r)
					if n == nil {
						continue
					}
					reg := g.region(n)
					for c := range reg {
						for _, e := range c.Data {
							if e.global != nil && st.isFrozenGlobal(e.global) {
								continue
							}
							switch e.kind {
							case evForeign:
								st.report(fn.Pos(), Imm, fmt.Sprintf(
									"//gosree:frozen constructor %s returns a value that may alias %s%s; frozen constructors must return freshly constructed memory",
									fn.Name(), e.desc, st.at(e.pos)))
								valid = false
							case evEscape:
								st.report(fn.Pos(), Imm, fmt.Sprintf(
									"//gosree:frozen constructor %s leaks a mutable alias to its return value: %s%s",
									fn.Name(), e.desc, st.at(e.pos)))
								valid = false
							}
						}
					}
					// Check deferred calls that may write the return value after return.
					for _, d := range g.defers {
						if st.deferMayWrite(g, d, reg) {
							st.report(d.Pos(), Imm, fmt.Sprintf(
								"//gosree:frozen constructor %s has a deferred write to its return value",
								fn.Name()))
							valid = false
						}
					}
					// Check transfers inside the constructor (e.g. spawned goroutine writing the result).
					for _, t := range g.transfers {
						tn := g.val(t.v)
						if tn == nil || !reg[tn.Find()] || t.guardedStore {
							continue // guarded memory is written under its mutex (SAFE009)
						}
						if isChannelSendInstr(t.instr) || !st.transferIsReadOnly(g, t, reg) {
							st.report(t.pos, Imm, fmt.Sprintf(
								"//gosree:frozen constructor %s hands its return value to a mutable transfer (%s)",
								fn.Name(), t.what))
							valid = false
						}
					}
				}
			}
		}
		if valid {
			st.frozenFuncObjs[obj.Origin()] = true
			c := &newContents{st: st, g: g}
			alone, errs := len(fn.Params) <= argSetSize && st.returnsAlone(c, -1) && c.put.empty(), true
			if !alone {
				alone, errs = st.provedAlone(fn)
			}
			if alone {
				if st.frozenAlone == nil {
					st.frozenAlone = map[*types.Func]FrozenFact{}
				}
				st.frozenAlone[obj.Origin()] = FrozenFact{Frozen: true, Alone: true, ErrsOpen: !errs}
			}
		}
	}
}

// returnsAlone reports whether nothing the function of c did can write or find what it returns once it has returned. That is
// more than validateFrozenFuncs asks, which reports what is seen to. It looks at the result with
// index result, or at all but errors if that is -1. What came from the arguments c.put does not count.
func (st *state) returnsAlone(c *newContents, result int) bool {
	g := c.g
	for _, b := range g.fn.Blocks {
		ret, ok := lastInstr(b).(*ssa.Return)
		if !ok {
			continue
		}
		for i, r := range ret.Results {
			if result >= 0 && i != result {
				continue
			}
			n := g.val(r)
			if n == nil {
				if result >= 0 && !c.resultAlone(ret, r, nil) {
					return false
				}
				continue
			}
			reg := g.region(n)
			for _, ins := range st.effectInstrs(g) {
				e := st.instrEffect(g, ins, reg)
				if e&effectKeep != 0 || e&effectStart != 0 && e&effectWrite != 0 {
					return false
				}
			}
			if !c.resultAlone(ret, r, reg) {
				return false
			}
		}
	}
	return true
}

// validateFrozenLocals verifies local //gosree:frozen bindings in g.fn using O(V + E) forward
// reachability (dominance + exit-liveness): no foreign mutable alias, no mutable escape, no
// reachable post-freeze write (including loop back-edges, guarding C1), and no deferred write.
func (st *state) validateFrozenLocals(g *graph) {
	if len(st.ix.FrozenLocals) == 0 || g == nil || g.fn == nil || len(g.fn.Blocks) == 0 {
		return
	}
	points := st.frozenPointsIn(g.fn)
	if len(points) == 0 {
		return
	}

	// Single O(|Instrs|) pass over fn to match every FrozenPoint to its last SSA instruction and
	// SSA value, and build a node -> transfers index in O(|transfers|).
	freezeInstrs, frozenVals := findAllLocalFreezePoints(g.fn, points)
	transfersByNode := make(map[*node][]transfer, len(g.transfers))
	for _, t := range g.transfers {
		if tn := g.val(t.v); tn != nil {
			root := tn.Find()
			transfersByNode[root] = append(transfersByNode[root], t)
		}
	}

	for pi, fp := range points {
		freezeIns, frozenVal := freezeInstrs[pi], frozenVals[pi]
		if freezeIns == nil || frozenVal == nil {
			// A variable that is never captured and is only given another variable's value leaves no
			// instruction, so where it is frozen is not known. Say so: a claim that is not checked
			// must not look like one that was.
			if !st.cls.Shareable(fp.Var.Type()) && !inNestedFunc(g.fn, fp.StmtPos) {
				st.report(fp.DirPos, Imm, fmt.Sprintf(
					"//gosree:frozen variable %s cannot be checked, since it is only another name for a value made earlier; put the directive where the value is made, or on a //gosree:frozen constructor",
					fp.Var.Name()))
			}
			continue
		}
		fr := newFrozenRegion(g, freezeIns, fp.DirPos)
		n := g.val(frozenVal)
		if n == nil {
			// Nothing to check: no writable memory behind the value (a string, say, or an imm type).
			continue
		}
		reg := g.region(n)
		fr.region = reg
		valid := true

		// Identify the allocating instruction if frozenVal is a fresh local Alloc (for loop-iteration kill).
		var allocKill *ssa.Alloc
		if a, ok := frozenVal.(*ssa.Alloc); ok {
			allocKill = a
		}

		for c := range reg {
			for _, e := range c.Data {
				if e.global != nil && st.isFrozenGlobal(e.global) {
					continue
				}
				switch e.kind {
				case evForeign:
					st.report(fp.DirPos, Imm, fmt.Sprintf(
						"//gosree:frozen variable %s may alias external mutable memory (%s%s)",
						fp.Var.Name(), e.desc, st.at(e.pos)))
					valid = false
				case evEscape:
					st.report(e.pos, Imm, fmt.Sprintf(
						"//gosree:frozen variable %s escapes mutably (%s)",
						fp.Var.Name(), e.desc))
					valid = false
				case evWrite:
					if e.instr != nil && fr.isAfter(g, e.instr) {
						// Starting a goroutine attaches a conservative evWrite to every capture and
						// argument; the transfer loop below checks each transfer by callee summaries.
						if startsClosure(g, e.instr, reg) {
							continue
						}
						// If the write is only reachable on a subsequent loop iteration AFTER
						// re-allocating a fresh local cell, it mutates the new iteration's object,
						// not the frozen one. Otherwise (including C1 loop-spawn aliasing where the
						// cell was allocated outside the loop), it is a post-freeze write!
						if allocKill != nil && !reachableWithoutKill(freezeIns, g.siteIn(g.fn, e.instr), allocKill) {
							continue
						}
						st.report(posOf(e.instr, e.instr), Imm, fmt.Sprintf(
							"write to //gosree:frozen variable %s after freeze point%s",
							fp.Var.Name(), st.at(fp.DirPos)))
						valid = false
					}
				}
			}
		}
		// Check deferred calls registered before the freeze point: they run at function exit (after freeze).
		// A deferred builtin function has no write event, so one registered after it is checked here too.
		for _, d := range g.defers {
			_, isBuiltin := d.Call.Value.(*ssa.Builtin)
			if (isBuiltin || !fr.isAfter(g, d)) && st.deferMayWrite(g, d, reg) {
				st.report(d.Pos(), Imm, fmt.Sprintf(
					"deferred write to //gosree:frozen variable %s runs after freeze point%s",
					fp.Var.Name(), st.at(fp.DirPos)))
				valid = false
			}
		}
		// Check goroutines/closures started after freeze: any writing/leaking goroutine violates freeze.
		for c := range reg {
			for _, t := range transfersByNode[c.Find()] {
				if !fr.isAfter(g, t.instr) || t.guardedStore {
					continue
				}
				if isChannelSendInstr(t.instr) {
					// C2 guard: channel handoff to an unknown receiver may write; do not mark frozen for channel sends
					// (checkTransfers will enforce affine move / SAFE003 on the channel send).
					continue
				}
				if !st.transferIsReadOnly(g, t, reg) {
					st.report(t.pos, Imm, fmt.Sprintf(
						"//gosree:frozen variable %s is handed to a mutable transfer (%s)",
						fp.Var.Name(), t.what))
					valid = false
				}
			}
		}

		if valid {
			st.recordFrozenLocal(g.fn, reg, fr)
			st.shareFrozen(g, freezeIns, reg, fr)
		}
	}
}

// frozenPointsIn returns the //gosree:frozen assignments inside fn, in order.
func (st *state) frozenPointsIn(fn *ssa.Function) []annot.FrozenPoint {
	syn := fn.Syntax()
	if syn == nil {
		return nil
	}
	fnStart, fnEnd := syn.Pos(), syn.End()
	var points []annot.FrozenPoint
	for _, pts := range st.ix.FrozenLocals {
		for _, fp := range pts {
			if fp.StmtPos >= fnStart && fp.StmtPos <= fnEnd {
				points = append(points, fp)
			}
		}
	}
	slices.SortFunc(points, func(a, b annot.FrozenPoint) int {
		return cmp.Or(st.comparePos(a.StmtPos, b.StmtPos), strings.Compare(a.Var.Name(), b.Var.Name()))
	})
	return points
}

// shareInlinedLocals does for the frozen locals of the literals inlined into g.fn what validateFrozenLocals does
// for its own: it lets them be read here while goroutines read them. The claims themselves are checked, and
// reported on, in the graph of the literal.
func (st *state) shareInlinedLocals(g *graph) {
	if len(st.ix.FrozenLocals) == 0 {
		return
	}
	for _, lit := range g.inlinedFuncs {
		points := st.frozenPointsIn(lit)
		if len(points) == 0 {
			continue
		}
		freezeInstrs, frozenVals := findAllLocalFreezePoints(lit, points)
		for pi, fp := range points {
			if freezeInstrs[pi] == nil || frozenVals[pi] == nil || inNestedFunc(lit, fp.StmtPos) {
				continue
			}
			if n := g.val(frozenVals[pi]); n != nil {
				st.shareFrozen(g, freezeInstrs[pi], g.region(n), newFrozenRegion(g, freezeInstrs[pi], fp.DirPos))
			}
		}
	}
}

// inNestedFunc reports whether pos is in a function literal inside fn, which is checked by itself.
func inNestedFunc(fn *ssa.Function, pos token.Pos) bool {
	return slices.ContainsFunc(fn.AnonFuncs, func(f *ssa.Function) bool {
		syn := f.Syntax()
		return syn != nil && syn.Pos() <= pos && pos < syn.End()
	})
}

func (st *state) recordFrozenLocal(fn *ssa.Function, reg map[*node]bool, fr *frozenRegion) {
	if reg != nil {
		if st.frozenLocalRegions == nil {
			st.frozenLocalRegions = map[*ssa.Function]map[*node]*frozenRegion{}
		}
		if st.frozenLocalRegions[fn] == nil {
			st.frozenLocalRegions[fn] = map[*node]*frozenRegion{}
		}
		for c := range reg {
			st.frozenLocalRegions[fn][c.Find()] = fr
		}
	}
}

// findAllLocalFreezePoints matches every FrozenPoint in points (sorted by StmtPos) to its last
// SSA instruction and SSA value in a single O(|Instrs| log |points|) pass over fn.
func findAllLocalFreezePoints(fn *ssa.Function, points []annot.FrozenPoint) ([]ssa.Instruction, []ssa.Value) {
	lastInstrs := make([]ssa.Instruction, len(points))
	vals := make([]ssa.Value, len(points))
	allocByName := map[string]*ssa.Alloc{}
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			if a, ok := ins.(*ssa.Alloc); ok && a.Comment != "" {
				if _, exists := allocByName[a.Comment]; !exists {
					allocByName[a.Comment] = a
				}
			}
			p := ins.Pos()
			if !p.IsValid() {
				continue
			}
			// Binary search for the rightmost point with StmtPos <= p.
			idx, found := slices.BinarySearchFunc(points, p, func(fp annot.FrozenPoint, pos token.Pos) int {
				return cmp.Compare(fp.StmtPos, pos)
			})
			if !found {
				idx--
			}
			for i := idx; i >= 0 && points[i].StmtEnd >= p; i-- {
				fp := points[i]
				if p < fp.StmtPos || p > fp.StmtEnd {
					continue
				}
				if dr, dbg := ins.(*ssa.DebugRef); dbg {
					if dr.Object() == fp.Var && dr.X != nil {
						vals[i] = dr.X
					}
					continue
				}
				lastInstrs[i] = ins
				switch x := ins.(type) {
				case *ssa.Store:
					if a, ok := x.Addr.(*ssa.Alloc); ok && a.Comment == fp.Var.Name() {
						vals[i] = a
					}
				case *ssa.Alloc:
					if x.Comment == fp.Var.Name() {
						vals[i] = x
					}
				}
			}
		}
	}
	for i, fp := range points {
		if vals[i] == nil && lastInstrs[i] != nil {
			if v, ok := lastInstrs[i].(ssa.Value); ok {
				vals[i] = v
			} else if s, ok := lastInstrs[i].(*ssa.Store); ok {
				vals[i] = s.Addr
			}
		}
		if vals[i] == nil {
			if a := allocByName[fp.Var.Name()]; a != nil {
				vals[i] = a
			}
		}
	}
	return lastInstrs, vals
}

func isChannelSendInstr(ins ssa.Instruction) bool {
	switch ins.(type) {
	case *ssa.Send, *ssa.Select:
		return true
	}
	return false
}

// shareFrozen records that the memory of reg may be read here while goroutines read it, if
// sharedFrozen holds for a freeze at freezeIns.
func (st *state) shareFrozen(g *graph, freezeIns ssa.Instruction, reg map[*node]bool, fr *frozenRegion) {
	if !st.sharedFrozen(g, freezeIns, reg, fr) {
		return
	}
	if st.frozenShared == nil {
		st.frozenShared = map[*node]bool{}
	}
	for c := range reg {
		st.frozenShared[c.Find()] = true
	}
}

// sharedFrozen reports whether every goroutine that g.fn, with what is inlined into it, lets have reg starts after
// the freeze and only reads, and nothing here can write reg after the freeze. Then no write can follow the start
// of a reader, whatever path is taken, so reading reg here at the same time is not a race.
//
// reg is a whole region of the alias graph, so it holds every alias this function has; a region
// that comes from elsewhere, or is kept, returned or handed over in any other way, does not qualify,
// since its other holders are not seen. What the graph has no event for counts too: a call must be proved
// harmless (readproof.go), and not only not seen to write.
func (st *state) sharedFrozen(g *graph, freezeIns ssa.Instruction, reg map[*node]bool, fr *frozenRegion) bool {
	// Where the freeze can happen again, what it writes itself must be a variable made anew each time.
	again := fr.isAfter(g, freezeIns)
	var cell *ssa.Alloc
	for c := range reg {
		for _, e := range c.Data {
			switch e.kind {
			case evForeign, evEscape, evReturn, evReflectStruct:
				return false // reflection can write what it was handed, unseen
			case evWrite:
				switch e.instr.(type) {
				case nil, *ssa.Defer, *ssa.MakeClosure:
					return false // when it runs is not known
				}
				if startsClosure(g, e.instr, reg) {
					continue // the transfer is checked below
				}
				if g.siteIn(freezeIns.Parent(), e.instr) == freezeIns {
					if !again {
						continue
					}
					if cell = storedAnew(freezeIns); cell == nil || e.instr != freezeIns {
						return false
					}
					continue
				}
				if fr.isAfter(g, e.instr) {
					return false
				}
			}
		}
	}
	// startsAfter: a goroutine that ins starts has nothing that is still to be frozen.
	startsAfter := func(ins ssa.Instruction) bool {
		site := g.siteIn(freezeIns.Parent(), ins)
		return site != nil && fr.isAfter(g, ins) && (cell == nil || !reachableWithoutKill(site, freezeIns, cell))
	}
	for _, t := range g.transfers {
		if n := g.val(t.v); n == nil || !reg[n.Find()] {
			continue
		}
		if !startsClosure(g, t.instr, reg) || t.held || t.kept || t.guardedStore || t.lent != nil {
			return false
		}
		if !startsAfter(t.instr) || !st.transferOnlyReads(g, t, reg) {
			return false
		}
	}
	for _, ins := range st.effectInstrs(g) {
		if _, isCall := ins.(*ssa.Call); isCall && startsClosure(g, ins, reg) {
			continue // a transfer, checked above
		}
		e := st.instrEffect(g, ins, reg)
		if e&effectKeep != 0 || e&effectStart != 0 && !startsAfter(ins) {
			return false
		}
		if e&effectWrite != 0 {
			if _, isCall := ins.(*ssa.Call); !isCall || e&effectStart != 0 || fr.isAfter(g, ins) {
				return false
			}
		}
	}
	// The same for the errors that are read from reg, and what they are asserted to be. Nobody else may have those that
	// were put there.
	in := &newContents{st: st, g: g, frozenAt: fr}
	if !in.regionNew(reg) || !in.fillsNew() || !in.put.empty() {
		return false
	}
	for ins, e := range st.opaqueEffects(g, reg, in).at {
		if st.onlyStarts(g, ins) {
			e &= effectStart // what the literal does is counted where it is made
		}
		if e&(effectKeep|effectReturn|effectReturnOpaque) != 0 || e&effectStart != 0 && !startsAfter(ins) {
			return false
		}
		if e&effectWrite != 0 {
			switch ins.(type) {
			case *ssa.Go, *ssa.Defer, *ssa.MakeClosure:
				return false // when it runs is not known
			}
			if e&effectStart != 0 || fr.isAfter(g, ins) {
				return false
			}
		}
	}
	return true
}

// onlyStarts reports whether ins is a call like (*sync.WaitGroup).Go that is handed function literals that it runs on
// goroutines, and nothing else that could be an error or hold one.
func (st *state) onlyStarts(g *graph, ins ssa.Instruction) bool {
	call, ok := ins.(*ssa.Call)
	if !ok || !slices.ContainsFunc(g.transfers, func(t transfer) bool { return t.instr == ins }) {
		return false
	}
	return !slices.ContainsFunc(call.Call.Args, func(a ssa.Value) bool {
		if _, ok := a.(*ssa.MakeClosure); ok {
			return !slices.ContainsFunc(g.transfers, func(t transfer) bool { return t.instr == ins && t.v == a })
		}
		return st.holdsInterface(a.Type(), true, map[types.Type]bool{})
	})
}

// storedAnew returns the variable that ins stores to, if there is a new one each time ins runs, or nil.
func storedAnew(ins ssa.Instruction) *ssa.Alloc {
	s, ok := ins.(*ssa.Store)
	if !ok {
		return nil
	}
	cell, ok := s.Addr.(*ssa.Alloc)
	if !ok || reachableWithoutKill(s, s, cell) {
		return nil
	}
	return cell
}

// transferOnlyReads reports whether the goroutine of t, a transfer that startsClosure holds for, is proved only to
// read the memory of reg.
func (st *state) transferOnlyReads(g *graph, t transfer, reg map[*node]bool) bool {
	if goIns, ok := t.instr.(*ssa.Go); ok {
		return st.instrEffect(g, goIns, reg)&(effectWrite|effectKeep) == 0
	}
	mc, ok := t.v.(*ssa.MakeClosure)
	// What the callback returns is there for whoever called it.
	return ok && st.closureEffect(g, mc, reg)&(effectWrite|effectKeep|effectReturn) == 0
}

// startsClosure reports whether ins is a go statement, or a call like (*sync.WaitGroup).Go that is
// handed nothing of reg but closures that are transfers. All such an instruction does with reg is
// what the closures it starts do, which transferIsReadOnly answers for each transfer.
func startsClosure(g *graph, ins ssa.Instruction, reg map[*node]bool) bool {
	switch x := ins.(type) {
	case *ssa.Go:
		return true
	case *ssa.Call:
		found := false
		for _, a := range x.Call.Args {
			if n := g.val(a); n == nil || !reg[n.Find()] {
				continue
			}
			if _, ok := a.(*ssa.MakeClosure); !ok || !slices.ContainsFunc(g.transfers, func(t transfer) bool { return t.instr == ins && t.v == a }) {
				return false
			}
			found = true
		}
		return found
	}
	return false
}

// shareFrozenResults lets the results of //gosree:frozen constructors be read here while goroutines
// read them, where sharedFrozen allows it. The freeze point is the call, or the assignment of its
// result to a variable.
func (st *state) shareFrozenResults(g *graph) {
	if len(st.frozenFuncObjs) == 0 && !st.hasImportedFrozen {
		return
	}
	alone := func(call *ssa.Call) bool {
		return st.isFrozenCallResult(call) && st.isFrozenAlone(call.Call.StaticCallee().Object().(*types.Func))
	}
	for _, fn := range g.funcs() {
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			var v ssa.Value
			switch x := ins.(type) {
			case *ssa.Call:
				if alone(x) && x.Call.Signature().Results().Len() == 1 {
					v = x
				}
			case *ssa.Extract:
				if call, ok := x.Tuple.(*ssa.Call); ok && alone(call) {
					v = x
				}
			}
			if v == nil {
				return
			}
			n := g.val(v)
			if n == nil {
				return
			}
			freeze := ins
			if refs := v.Referrers(); refs != nil {
				for _, ref := range *refs {
					if s, ok := ref.(*ssa.Store); ok && s.Val == v && s.Block() == ins.Block() {
						if _, isCell := s.Addr.(*ssa.Alloc); isCell {
							freeze = s
							break
						}
					}
				}
			}
			st.shareFrozen(g, freeze, g.region(n), newFrozenRegion(g, freeze, v.Pos()))
		})
	}
}

func newFrozenRegion(g *graph, freezeIns ssa.Instruction, dirPos token.Pos) *frozenRegion {
	fn := freezeIns.Parent()
	fr := &frozenRegion{freezeIns: freezeIns, dirPos: dirPos, again: g.runsAgain(fn)}
	if succs := freezeIns.Block().Succs; len(succs) > 0 {
		fr.afterMask = reachableBlockMask(fn, succs)
	}
	return fr
}

// runsAgain reports whether fn, g's function or a literal inlined into it, can run more than once in one call of
// g's function: it is the body of a range over a function, or it, or a literal around it, is called in a loop.
func (g *graph) runsAgain(fn *ssa.Function) bool {
	for site := g.inlineCallee[fn]; site != nil; site = g.inlineCallee[site.call.Parent()] {
		if site.isRange || reachableWithoutKill(site.call, site.call, nil) {
			return true
		}
	}
	return false
}

// deferMayWrite reports whether the deferred call d is seen to write, or keep, memory of reg. This, and
// transferIsReadOnly, are for SAFE005, which says that something breaks a claim. That nothing does is not
// shown by them: see sharedFrozen.
func (st *state) deferMayWrite(g *graph, d *ssa.Defer, reg map[*node]bool) bool {
	var opBuf [8]*ssa.Value
	for _, op := range d.Operands(opBuf[:0]) {
		if op == nil || *op == nil {
			continue
		}
		if on := g.alias.Lookup(*op); on != nil && reg[on.Find()] && st.callMayWriteOperand(g, d.Common(), *op, reg) {
			return true
		}
	}
	return false
}

// transferIsReadOnly reports whether the consumer of transfer t is not seen to write or leak values in reg.
func (st *state) transferIsReadOnly(g *graph, t transfer, reg map[*node]bool) bool {
	if mc, ok := t.v.(*ssa.MakeClosure); ok {
		fn, ok := mc.Fn.(*ssa.Function)
		if !ok || fn == nil || len(fn.Blocks) == 0 {
			return false
		}
		sum := st.summary(fn)
		if sum.pessimistic {
			return false
		}
		for j, bnd := range mc.Bindings {
			if bn := g.val(bnd); bn != nil && reg[bn.Find()] {
				if sum.writesFree(j) || sum.freeLeaks(j) || sum.reflectsStructFree(j) {
					return false
				}
			}
		}
		return true
	}
	if ci, ok := t.instr.(ssa.CallInstruction); ok {
		cc := ci.Common()
		if cc.IsInvoke() {
			return false
		}
		callee := cc.StaticCallee()
		if callee == nil {
			return false
		}
		sum := st.summary(callee)
		if sum.pessimistic {
			return false
		}
		if t.index >= 0 && t.index < len(cc.Args) {
			// The callee may keep the argument in what another one points to.
			if slices.ContainsFunc(sum.links, func(l Link) bool { return l.A == t.index || l.B == t.index }) {
				return false
			}
			return !sum.writes(t.index) && !sum.leaks(t.index) && !sum.reflectsStruct(t.index)
		}
	}
	return false
}

func (st *state) callMayWriteOperand(g *graph, cc *ssa.CallCommon, op ssa.Value, reg map[*node]bool) bool {
	if cc == nil {
		return true
	}
	if cc.IsInvoke() {
		return true
	}
	if b, ok := cc.Value.(*ssa.Builtin); ok {
		return st.builtinEffect(b, cc.Args, func(a ssa.Value) bool { return a == op })&(effectWrite|effectKeep) != 0
	}
	if mc, ok := cc.Value.(*ssa.MakeClosure); ok {
		fn, ok := mc.Fn.(*ssa.Function)
		if !ok || fn == nil {
			return true
		}
		sum := st.summary(fn)
		if sum.pessimistic {
			return true
		}
		for j, bnd := range mc.Bindings {
			if n := g.val(bnd); n != nil && reg[n.Find()] && (sum.writesFree(j) || sum.freeLeaks(j)) {
				return true
			}
		}
	}
	callee := cc.StaticCallee()
	if callee == nil {
		return true
	}
	sum := st.summary(callee)
	if sum.pessimistic {
		return true
	}
	for i, a := range cc.Args {
		if a == op && (sum.writes(i) || sum.leaks(i)) {
			return true
		}
	}
	return false
}

// inPreFreezeInit reports whether ins writes to x during a verified pre-freeze initialization
// phase: either inside a //gosree:frozen constructor on a fresh local Alloc (outside defer), or
// before a verified local //gosree:frozen freeze point covering x.
func (st *state) inPreFreezeInit(ins ssa.Instruction, x ssa.Value) bool {
	if ins == nil || ins.Parent() == nil {
		return false
	}
	fn := ins.Parent()
	// 1. Inside a //gosree:frozen constructor on a fresh local Alloc.
	if obj, ok := fn.Object().(*types.Func); ok && st.ix.IsFrozenFunc(obj) {
		if _, isAlloc := x.(*ssa.Alloc); isAlloc {
			return true
		}
	}
	// 2. Before a verified local //gosree:frozen freeze point in fn.
	if st.frozenLocalRegions != nil && st.frozenLocalRegions[fn] != nil {
		g := st.graphOf(fn)
		if n := g.val(x); n != nil {
			if fr := st.frozenLocalRegions[fn][n.Find()]; fr != nil && !fr.isAfter(g, ins) {
				return true
			}
		}
	}
	return false
}

// roOrFrozenRoot walks back from v to the value it was reached from. It returns the outermost
// //gosree:ro field on the way (nil for none), the name of the //gosree:frozen constructor whose
// result v was reached from ("" for none), and the value the walk stopped at.
//
// The walk only follows steps that keep the memory the same: it stops at a copy (a string
// conversion, a call, a struct value stored in a variable). A variable is followed to what is
// stored in it only when every store agrees, so a variable that also holds other values is not
// taken for a frozen one.
func (st *state) roOrFrozenRoot(v ssa.Value) (roField *types.Var, ctor string, root ssa.Value) {
	seen := map[ssa.Value]bool{}
	for v != nil && !seen[v] {
		seen[v] = true
		root = v
		switch a := v.(type) {
		case *ssa.FieldAddr:
			if _, guarded := st.guardedAt(a); guarded {
				return nil, "", root
			}
			if roField == nil {
				if pt := pointee(a.X.Type()); pt != nil {
					if s, ok := pt.Underlying().(*types.Struct); ok && a.Field < s.NumFields() && st.isReadOnlyField(s.Field(a.Field)) {
						roField = s.Field(a.Field)
					}
				}
			}
			v = a.X
		case *ssa.IndexAddr:
			v = a.X
		case *ssa.Slice:
			v = a.X
		case *ssa.ChangeType:
			v = a.X
		case *ssa.Convert:
			if b, ok := a.X.Type().Underlying().(*types.Basic); ok && b.Info()&types.IsString != 0 {
				return roField, "", root
			}
			v = a.X
		case *ssa.UnOp:
			if a.Op != token.MUL {
				return roField, "", root
			}
			switch cell := a.X.(type) {
			case *ssa.FieldAddr, *ssa.IndexAddr:
				v = a.X
			case *ssa.Alloc:
				v = soleStored(cell)
			case *ssa.FreeVar:
				v = soleStored(cellOfFreeVar(cell))
			default:
				return roField, "", root
			}
		case *ssa.Call:
			if st.isFrozenCallResult(a) {
				ctor = a.Call.StaticCallee().Name()
			}
			return roField, ctor, root
		case *ssa.Extract:
			if st.isFrozenExtractResult(a) {
				ctor = a.Tuple.(*ssa.Call).Call.StaticCallee().Name()
			}
			return roField, ctor, root
		default:
			return roField, "", root
		}
	}
	return roField, "", root
}

// soleStored is the value stored in a variable that is stored to once, here or in a closure that
// captures it, or nil.
func soleStored(cell *ssa.Alloc) ssa.Value {
	if cell == nil {
		return nil
	}
	var val ssa.Value
	stores := 0
	var visit func(v ssa.Value)
	visit = func(v ssa.Value) {
		if v.Referrers() == nil {
			return
		}
		for _, ref := range *v.Referrers() {
			switch r := ref.(type) {
			case *ssa.Store:
				if r.Addr == v {
					val = r.Val
					stores++
				}
			case *ssa.MakeClosure:
				if fn, ok := r.Fn.(*ssa.Function); ok {
					for i, b := range r.Bindings {
						if b == v && i < len(fn.FreeVars) {
							visit(fn.FreeVars[i])
						}
					}
				}
			}
		}
	}
	visit(cell)
	if stores != 1 {
		return nil
	}
	return val
}

// isReadOnlyField reports whether f is a //gosree:ro field, of this package or of an imported one.
func (st *state) isReadOnlyField(f *types.Var) bool {
	if f.Pkg() == st.pass.Pkg {
		return st.ix.IsReadOnlyField(f)
	}
	if !st.hasImportedFrozen {
		return false
	}
	var fact FrozenFact
	return st.pass.ImportObjectFact(f.Origin(), &fact) && fact.Frozen
}

// claimsReadOnly reports whether any //gosree:ro field or verified //gosree:frozen constructor is
// in sight, so packages without either pay nothing for the checks below.
func (st *state) claimsReadOnly() bool {
	return len(st.ix.ReadOnlyFields) > 0 || len(st.frozenFuncObjs) > 0 || st.hasImportedFrozen
}

// checkRoOrFrozenWrite reports SAFE005 if addr writes to a //gosree:ro struct field (or its
// map/slice contents) or to a value returned by a verified //gosree:frozen constructor.
func (st *state) checkRoOrFrozenWrite(ins ssa.Instruction, addr ssa.Value) {
	if !st.claimsReadOnly() {
		return
	}
	roField, ctor, root := st.roOrFrozenRoot(addr)
	if ctor != "" {
		st.report(posOf(ins, ins), Imm, fmt.Sprintf("write to value returned by //gosree:frozen constructor %s", ctor))
		return
	}
	if roField == nil {
		return
	}
	if a, ok := root.(*ssa.Alloc); ok && a.Comment == "complit" && st.inComplit(a, ins.Pos()) {
		return
	}
	if st.inPreFreezeInit(ins, root) {
		return
	}
	st.report(posOf(ins, ins), Imm, fmt.Sprintf("write to //gosree:ro field %s outside construction or pre-freeze initialization", roField.Name()))
}

// checkFrozenArgs reports SAFE005 for a call that hands the result of a //gosree:frozen constructor
// to a function of this package that may write it. A function of another package is left out: some
// (slices.Clone, say) are only not known not to write, and a report there would be about code that
// did nothing wrong. A write that races is reported by SAFE003 either way.
func (st *state) checkFrozenArgs(call ssa.CallInstruction) {
	if !st.claimsReadOnly() {
		return
	}
	callee := call.Common().StaticCallee()
	if callee == nil || callee.Pkg != st.ssa.Pkg {
		return
	}
	for i, arg := range call.Common().Args {
		_, ctor, _ := st.roOrFrozenRoot(arg)
		if ctor == "" {
			continue
		}
		// What an unknown function does is not known to be a write.
		if sum := st.summary(callee); sum != nil && !sum.pessimistic && sum.writes(i) {
			st.report(posOf(call, call), Imm, fmt.Sprintf(
				"%s may write its argument, a value returned by //gosree:frozen constructor %s", callee.Name(), ctor))
		}
	}
}
