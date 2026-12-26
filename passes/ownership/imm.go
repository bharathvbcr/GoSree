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
			if msg := immShapeProblem(tn, cls, st.ix.Guarded, st.ix.ReadOnlyFields); msg != "" {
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

func immNestedProblem(fieldPath string, fieldType, curType, rootNamed types.Type, embedded bool, cls *kinds.Classifier, readOnly map[*types.Var]token.Pos, seen map[types.Type]bool) string {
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
			if prob := immNestedProblem(fieldPath, fieldType, u.Elem(), rootNamed, true, cls, readOnly, seen); prob != "" {
				return prob
			}
		}
	case *types.Chan:
		if !cls.Shareable(u.Elem()) {
			return fmt.Sprintf("field %s has type %s", fieldPath, fieldType)
		}
		if prob := immNestedProblem(fieldPath, fieldType, u.Elem(), rootNamed, false, cls, readOnly, seen); prob != "" {
			return prob
		}
	case *types.Array:
		if prob := immNestedProblem(fieldPath, fieldType, u.Elem(), rootNamed, false, cls, readOnly, seen); prob != "" {
			return prob
		}
	case *types.Struct:
		for sf := range u.Fields() {
			subPath := fieldPath + "." + sf.Name()
			if sf.Exported() && !readOnly[sf.Origin()].IsValid() {
				return fmt.Sprintf("field %s is exported, so other packages could write it", subPath)
			}
			if prob := immNestedProblem(subPath, sf.Type(), sf.Type(), rootNamed, embedded && sf.Embedded(), cls, readOnly, seen); prob != "" {
				return prob
			}
		}
	}
	return ""
}

// roFieldShareable reports whether a //gosree:ro field of type t qualifies in a //gosree:imm struct:
// any Shareable type, or a slice/map whose element (and key) types are shareable or recursively
// ro-shareable.
func roFieldShareable(t types.Type, cls *kinds.Classifier, seen map[types.Type]bool) bool {
	if cls.Shareable(t) {
		return true
	}
	cur := types.Unalias(t)
	if seen[cur] {
		return true
	}
	seen[cur] = true
	switch u := cur.Underlying().(type) {
	case *types.Slice:
		return roFieldShareable(u.Elem(), cls, seen)
	case *types.Map:
		return roFieldShareable(u.Key(), cls, seen) && roFieldShareable(u.Elem(), cls, seen)
	case *types.Array:
		return roFieldShareable(u.Elem(), cls, seen)
	}
	return false
}

func immShapeProblem(tn *types.TypeName, cls *kinds.Classifier, guarded map[*types.Var]*types.Var, readOnly map[*types.Var]token.Pos) string {
	if _, isNamed := tn.Type().(*types.Named); !isNamed {
		return "it must be a defined struct type"
	}
	s, ok := tn.Type().Underlying().(*types.Struct)
	if !ok {
		return "it must be a struct type"
	}
	for f := range s.Fields() {
		isRO := readOnly != nil && (readOnly[f].IsValid() || readOnly[f.Origin()].IsValid())
		if f.Exported() && !isRO {
			return fmt.Sprintf("field %s is exported, so other packages could write it", f.Name())
		}
		if guarded[f.Origin()] != nil {
			continue
		}
		if prob := immNestedProblem(f.Name(), f.Type(), f.Type(), tn.Type(), f.Embedded(), cls, readOnly, map[types.Type]bool{}); prob != "" {
			return prob
		}
		if !cls.Shareable(f.Type()) {
			if isRO && roFieldShareable(f.Type(), cls, map[types.Type]bool{}) {
				continue
			}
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
	if st.inPreFreezeInit(ins, x) {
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
	if st.inPreFreezeInit(fa, fa.X) {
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
	if st.inPreFreezeInit(s, x) {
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

// frozenRegion records a verified local //gosree:frozen phase transition in a function.
type frozenRegion struct {
	freezeIns ssa.Instruction
	dirPos    token.Pos
	afterMask []bool
	region    map[*node]bool
}

func (fr *frozenRegion) isAfter(g *graph, ins ssa.Instruction) bool {
	if fr == nil || ins == nil || ins.Block() == nil {
		return false
	}
	if blockInMask(fr.afterMask, ins.Block()) {
		return true
	}
	return ins.Block() == fr.freezeIns.Block() && g.idxOf(ins) > g.idxOf(fr.freezeIns)
}

// isFrozenCallResult reports whether call invokes a verified //gosree:frozen constructor whose
// single result is shareable.
func (st *state) isFrozenCallResult(call *ssa.Call) bool {
	if call == nil || st.cls == nil || call.Call.IsInvoke() {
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
	return st.cls.IsFrozenFunc != nil && st.cls.IsFrozenFunc(obj.Origin())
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

// allocStoresOnlyFrozen reports whether a heap Alloc has at least one store and every store into
// it writes a verified frozen constructor result or a verified frozen package variable.
func (st *state) allocStoresOnlyFrozen(a *ssa.Alloc) bool {
	if a == nil || a.Referrers() == nil {
		return false
	}
	if len(st.frozenFuncs) == 0 && len(st.frozenGlobals) == 0 && !st.hasImportedFrozen {
		return false
	}
	stores := 0
	for _, ref := range *a.Referrers() {
		s, ok := ref.(*ssa.Store)
		if !ok || s.Addr != a {
			continue
		}
		stores++
		if !st.isFrozenSSAValue(s.Val) {
			return false
		}
	}
	return stores > 0
}

func (st *state) isFrozenSSAValue(v ssa.Value) bool {
	if v == nil {
		return false
	}
	switch x := v.(type) {
	case *ssa.Call:
		return st.isFrozenCallResult(x)
	case *ssa.Extract:
		return st.isFrozenExtractResult(x)
	case *ssa.Global:
		return st.isFrozenGlobal(x)
	case *ssa.UnOp:
		if x.Op == token.MUL {
			if g, ok := x.X.(*ssa.Global); ok {
				return st.isFrozenGlobal(g)
			}
		}
	}
	return false
}

// validateFrozenFuncs checks every function annotated //gosree:frozen. A frozen constructor must
// return freshly constructed memory (no unverified foreign aliases, no mutable escapes, no
// deferred writes to the return value, and no spawning of writing goroutines over it).
func (st *state) validateFrozenFuncs(fns []*ssa.Function) {
	if len(st.ix.FrozenFuncs) == 0 {
		return
	}
	if st.frozenFuncs == nil {
		st.frozenFuncs = map[*ssa.Function]bool{}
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
					var opBuf [8]*ssa.Value
					for _, d := range g.defers {
						for _, op := range d.Operands(opBuf[:0]) {
							if op == nil || *op == nil {
								continue
							}
							if on := g.alias.Lookup(*op); on != nil && reg[on] {
								if st.callMayWriteOperand(d.Common(), *op, reg) {
									st.report(d.Pos(), Imm, fmt.Sprintf(
										"//gosree:frozen constructor %s has a deferred write to its return value",
										fn.Name()))
									valid = false
								}
							}
						}
					}
					// Check transfers inside the constructor (e.g. spawned goroutine writing the result).
					for _, t := range g.transfers {
						tn := g.val(t.v)
						if tn == nil || !reg[tn.Find()] {
							continue
						}
						if isChannelSendInstr(t.instr) || !st.transferIsReadOnly(t, reg) {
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
			st.frozenFuncs[fn] = true
			st.frozenFuncObjs[obj.Origin()] = true
		}
	}
}

// validateFrozenLocals verifies local //gosree:frozen bindings in g.fn using O(V + E) forward
// reachability (dominance + exit-liveness): no foreign mutable alias, no mutable escape, no
// reachable post-freeze write (including loop back-edges, guarding C1), and no deferred write.
func (st *state) validateFrozenLocals(g *graph) {
	if len(st.ix.FrozenLocals) == 0 || g == nil || g.fn == nil || len(g.fn.Blocks) == 0 {
		return
	}
	syn := g.fn.Syntax()
	if syn == nil {
		return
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
	if len(points) == 0 {
		return
	}
	slices.SortFunc(points, func(a, b annot.FrozenPoint) int {
		return cmp.Or(st.comparePos(a.StmtPos, b.StmtPos), strings.Compare(a.Var.Name(), b.Var.Name()))
	})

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
			continue
		}
		var afterMask []bool
		if len(freezeIns.Block().Succs) > 0 {
			afterMask = reachableBlockMask(g.fn, freezeIns.Block().Succs)
		}
		fr := &frozenRegion{
			freezeIns: freezeIns,
			dirPos:    fp.DirPos,
			afterMask: afterMask,
		}
		n := g.val(frozenVal)
		if n == nil {
			// Already shareable (e.g. primitive, verified imm, verified frozen constructor).
			st.recordFrozenLocal(g.fn, frozenVal, nil, fr)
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
						// go statements attach a conservative evWrite to every capture/arg; the
						// transfer loop below checks each transfer accurately via callee summaries.
						if _, isGo := e.instr.(*ssa.Go); isGo {
							continue
						}
						// If the write is only reachable on a subsequent loop iteration AFTER
						// re-allocating a fresh local cell, it mutates the new iteration's object,
						// not the frozen one. Otherwise (including C1 loop-spawn aliasing where the
						// cell was allocated outside the loop), it is a post-freeze write!
						if allocKill != nil && !reachableWithoutKill(freezeIns, e.instr, allocKill) {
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
		var opBuf [8]*ssa.Value
		for _, d := range g.defers {
			if fr.isAfter(g, d) {
				continue
			}
			for _, op := range d.Operands(opBuf[:0]) {
				if op == nil || *op == nil {
					continue
				}
				if on := g.alias.Lookup(*op); on != nil && reg[on] {
					if st.callMayWriteOperand(d.Common(), *op, reg) {
						st.report(d.Pos(), Imm, fmt.Sprintf(
							"deferred write to //gosree:frozen variable %s runs after freeze point%s",
							fp.Var.Name(), st.at(fp.DirPos)))
						valid = false
					}
				}
			}
		}
		// Check goroutines/closures started after freeze: any writing/leaking goroutine violates freeze.
		for c := range reg {
			for _, t := range transfersByNode[c.Find()] {
				if !fr.isAfter(g, t.instr) {
					continue
				}
				if isChannelSendInstr(t.instr) {
					// C2 guard: channel handoff to an unknown receiver may write; do not mark frozen for channel sends
					// (checkTransfers will enforce affine move / SAFE003 on the channel send).
					continue
				}
				if !st.transferIsReadOnly(t, reg) {
					st.report(t.pos, Imm, fmt.Sprintf(
						"//gosree:frozen variable %s is handed to a mutable transfer (%s)",
						fp.Var.Name(), t.what))
					valid = false
				}
			}
		}

		if valid {
			st.recordFrozenLocal(g.fn, frozenVal, reg, fr)
		}
	}
}

func (st *state) recordFrozenLocal(fn *ssa.Function, val ssa.Value, reg map[*node]bool, fr *frozenRegion) {
	if st.frozenLocalVals == nil {
		st.frozenLocalVals = map[*ssa.Function]map[ssa.Value]*frozenRegion{}
	}
	if st.frozenLocalVals[fn] == nil {
		st.frozenLocalVals[fn] = map[ssa.Value]*frozenRegion{}
	}
	st.frozenLocalVals[fn][val] = fr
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

// isFrozenLocalTransfer reports whether t transfers a verified local //gosree:frozen value after
// its freeze point to a provably read-only consumer (never a channel send — C2 guard).
func (st *state) isFrozenLocalTransfer(g *graph, t transfer, n *node) bool {
	if st.frozenLocalRegions == nil || g == nil || n == nil {
		return false
	}
	fr := st.frozenLocalRegions[g.fn][n.Find()]
	if fr == nil {
		return false
	}
	if !fr.isAfter(g, t.instr) {
		return false
	}
	// C2 guard: channel sends hand the value to an unknown receiver that could mutate it.
	if isChannelSendInstr(t.instr) {
		return false
	}
	return st.transferIsReadOnly(t, fr.region)
}

// transferIsReadOnly reports whether the consumer of transfer t only reads values in reg
// (never writes or leaks them).
func (st *state) transferIsReadOnly(t transfer, reg map[*node]bool) bool {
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
			if bn := st.graphOf(t.instr.Parent()).val(bnd); bn != nil && reg[bn.Find()] {
				if sum.writesFree(j) || sum.freeLeaks(j) {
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
			return !sum.writes(t.index) && !sum.leaks(t.index)
		}
	}
	return false
}

func (st *state) callMayWriteOperand(cc *ssa.CallCommon, op ssa.Value, reg map[*node]bool) bool {
	if cc == nil {
		return true
	}
	if cc.IsInvoke() {
		return true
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
			if bnd == op && (sum.writesFree(j) || sum.freeLeaks(j)) {
				return true
			}
		}
		return false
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

// checkRoOrFrozenWrite reports SAFE005 if addr writes to a //gosree:ro struct field (or its
// map/slice contents) or to a value returned by a verified //gosree:frozen constructor.
func (st *state) checkRoOrFrozenWrite(ins ssa.Instruction, addr ssa.Value) {
	if len(st.ix.ReadOnlyFields) == 0 && len(st.frozenFuncs) == 0 && !st.hasImportedFrozen {
		return
	}
	var roField *types.Var
	var frozenCtor string
	var root ssa.Value
	seen := map[ssa.Value]bool{}
	x := addr
	for x != nil && !seen[x] {
		seen[x] = true
		root = x
		switch a := x.(type) {
		case *ssa.FieldAddr:
			if _, guarded := st.guardedAt(a); guarded {
				return
			}
			if roField == nil {
				if pt := pointee(a.X.Type()); pt != nil {
					if s, ok := pt.Underlying().(*types.Struct); ok && a.Field >= 0 && a.Field < s.NumFields() {
						f := s.Field(a.Field)
						if st.ix.IsReadOnlyField(f) {
							roField = f
						}
					}
				}
			}
			x = a.X
		case *ssa.IndexAddr:
			x = a.X
		case *ssa.Slice:
			x = a.X
		case *ssa.ChangeType:
			x = a.X
		case *ssa.Convert:
			x = a.X
		case *ssa.UnOp:
			if a.Op == token.MUL && a.X != nil {
				if _, isFA := a.X.(*ssa.FieldAddr); isFA {
					x = a.X
					continue
				}
				if _, isIA := a.X.(*ssa.IndexAddr); isIA {
					x = a.X
					continue
				}
				if fv, isFV := a.X.(*ssa.FreeVar); isFV {
					if cell := cellOfFreeVar(fv); cell != nil && cell.Referrers() != nil {
						for _, ref := range *cell.Referrers() {
							if s, ok := ref.(*ssa.Store); ok && s.Addr == cell {
								if c, ok := s.Val.(*ssa.Call); ok && st.isFrozenCallResult(c) {
									frozenCtor = c.Call.StaticCallee().Name()
								} else if ext, ok := s.Val.(*ssa.Extract); ok && st.isFrozenExtractResult(ext) {
									frozenCtor = ext.Tuple.(*ssa.Call).Call.StaticCallee().Name()
								}
							}
						}
					}
					x = nil
					continue
				}
				if a.X.Referrers() != nil {
					found := false
					for _, ref := range *a.X.Referrers() {
						if s, ok := ref.(*ssa.Store); ok && s.Addr == a.X {
							x = s.Val
							found = true
							break
						}
					}
					if found {
						continue
					}
				}
			}
			x = nil
		case *ssa.Call:
			if st.isFrozenCallResult(a) {
				frozenCtor = a.Call.StaticCallee().Name()
			}
			x = nil
		case *ssa.Extract:
			if st.isFrozenExtractResult(a) {
				frozenCtor = a.Tuple.(*ssa.Call).Call.StaticCallee().Name()
			}
			x = nil
		default:
			x = nil
		}
	}
	if roField == nil && frozenCtor == "" {
		return
	}
	if a, ok := root.(*ssa.Alloc); ok && a.Comment == "complit" && st.inComplit(a, ins.Pos()) {
		return
	}
	if st.inPreFreezeInit(ins, root) {
		return
	}
	pos := posOf(ins, ins)
	if frozenCtor != "" {
		st.report(pos, Imm, fmt.Sprintf("write to value returned by //gosree:frozen constructor %s", frozenCtor))
		return
	}
	st.report(pos, Imm, fmt.Sprintf("write to //gosree:ro field %s outside construction or pre-freeze initialization", roField.Name()))
}
