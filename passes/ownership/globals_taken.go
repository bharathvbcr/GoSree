package ownership

import (
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// An element that a function takes out of a package variable's map or slice is no longer the variable's memory:
//
//	c := free[len(free)-1]
//	free = free[:len(free)-1]
//	return c
//
// Whoever gets c may write it. This is about the element that is deleted, or cut off at either end or from the
// middle of the slice, on every way to where it is used, and that is not put anywhere else before. Whether another
// variable holds it as well is not looked at. An element unlinked from a list, a part of a slice, and a whole
// container that is replaced are not recognised.

type takenKey struct {
	elem ssa.Value
	at   ssa.Instruction
}

// takenOut is ssautil.OriginOptions.Taken.
func (st *state) takenOut(elem ssa.Value, at ssa.Instruction) bool {
	k := takenKey{elem, at}
	taken, ok := st.taken[k]
	if !ok {
		taken = st.isTakenOut(elem, at)
		if st.taken == nil {
			st.taken = map[takenKey]bool{}
		}
		st.taken[k] = taken
	}
	return taken
}

func (st *state) isTakenOut(elem ssa.Value, at ssa.Instruction) bool {
	read := elem.(ssa.Instruction)
	removes := st.removalsOf(elem)
	if len(removes) == 0 || !st.staysHere(elem, at, map[ssa.Value]bool{}) {
		return false
	}
	// Is there a way from the read to the use without a removal? Not one where there is no element.
	seen := map[*ssa.BasicBlock]bool{}
	var kept func(b *ssa.BasicBlock, from int) bool
	kept = func(b *ssa.BasicBlock, from int) bool {
		for _, ins := range b.Instrs[from:] {
			if removes[ins] || ins == read {
				return false
			}
			if _, isRet := ins.(*ssa.Return); ins == at || at == nil && isRet {
				return true
			}
		}
		none := noElemSucc(b, elem)
		for i, s := range b.Succs {
			if i == none || seen[s] {
				continue
			}
			seen[s] = true
			if kept(s, 0) {
				return true
			}
		}
		return false
	}
	return !kept(read.Block(), ssautil.IndexIn(read)+1)
}

// noElemSucc returns which successor of b is taken where the lookup elem found nothing, or where what it found is
// nil, or -1.
func noElemSucc(b *ssa.BasicBlock, elem ssa.Value) int {
	iff, ok := b.Instrs[len(b.Instrs)-1].(*ssa.If)
	if !ok {
		return -1
	}
	is := func(v ssa.Value, index int) bool {
		if x, ok := v.(*ssa.Extract); ok {
			return x.Tuple == elem && x.Index == index
		}
		return index == 0 && v == elem
	}
	switch c := iff.Cond.(type) {
	case *ssa.Extract:
		if is(c, 1) {
			return 1
		}
	case *ssa.BinOp:
		if is(c.X, 0) && ssautil.NilCompare(c, c.X) || is(c.Y, 0) && ssautil.NilCompare(c, c.Y) {
			if c.Op == token.EQL {
				return 0
			}
			return 1
		}
	}
	return -1
}

// containerWrites are the instructions of a function that may take an element out of a map or slice, or change what
// one is read with.
type containerWrites struct {
	deletes []*ssa.Call
	stores  []*ssa.Store
	updates []*ssa.MapUpdate
}

func (st *state) containerWritesOf(fn *ssa.Function) *containerWrites {
	if w := st.containerWrites[fn]; w != nil {
		return w
	}
	w := &containerWrites{}
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		switch x := ins.(type) {
		case *ssa.Call:
			if isBuiltinCall(x, "delete") {
				w.deletes = append(w.deletes, x)
			}
		case *ssa.Store:
			w.stores = append(w.stores, x)
		case *ssa.MapUpdate:
			w.updates = append(w.updates, x)
		}
	})
	if st.containerWrites == nil {
		st.containerWrites = map[*ssa.Function]*containerWrites{}
	}
	st.containerWrites[fn] = w
	return w
}

// removalsOf lists the instructions of the function around elem that take it out of the map or slice it was read from.
func (st *state) removalsOf(elem ssa.Value) map[ssa.Instruction]bool {
	writes := st.containerWritesOf(elem.(ssa.Instruction).Parent())
	out := map[ssa.Instruction]bool{}
	same := &sameExpr{}
	switch x := elem.(type) {
	case *ssa.Lookup:
		for _, c := range writes.deletes {
			if same.as(c.Call.Args[0], x.X) && same.as(c.Call.Args[1], x.Index) {
				out[c] = true
			}
		}
	case *ssa.UnOp:
		ia := x.X.(*ssa.IndexAddr)
		if _, ok := ia.X.Type().Underlying().(*types.Slice); !ok {
			return nil
		}
		from := ia.X
		if e, ok := from.(*ssa.Extract); ok && e.Index == 0 {
			from = e.Tuple
		}
		switch from := from.(type) {
		case *ssa.UnOp:
			for _, s := range writes.stores {
				if same.as(s.Addr, from.X) && same.leavesOut(s.Val, ia.X, ia.Index) {
					out[s] = true
				}
			}
		case *ssa.Lookup:
			for _, u := range writes.updates {
				if same.as(u.Map, from.X) && same.as(u.Key, from.Index) && same.leavesOut(u.Value, ia.X, ia.Index) {
					out[u] = true
				}
			}
		}
	}
	if len(out) == 0 || len(same.loads) == 0 {
		return out
	}
	// What was read twice must not have changed in between.
	for _, s := range writes.stores {
		if !slices.ContainsFunc(same.loads, func(l ssa.Value) bool { return (&sameExpr{}).as(s.Addr, l) }) {
			continue
		}
		after := ssautil.ReachableAfter(s)
		for r := range out {
			if r != ssa.Instruction(s) && after(r) {
				delete(out, r)
			}
		}
	}
	return out
}

func isBuiltinCall(c *ssa.Call, name string) bool {
	b, ok := c.Call.Value.(*ssa.Builtin)
	return ok && b.Name() == name
}

// sameExpr compares values by how they are computed. loads are the addresses that were read more than once for it.
type sameExpr struct{ loads []ssa.Value }

func (e *sameExpr) as(a, b ssa.Value) bool {
	if a == b {
		return true
	}
	switch x := a.(type) {
	case *ssa.Const:
		y, ok := b.(*ssa.Const)
		return ok && types.Identical(x.Type(), y.Type()) && x.String() == y.String()
	case *ssa.UnOp:
		y, ok := b.(*ssa.UnOp)
		if !ok || x.Op != y.Op || x.Op == token.ARROW || !e.as(x.X, y.X) {
			return false
		}
		if x.Op == token.MUL {
			e.loads = append(e.loads, x.X)
		}
		return true
	case *ssa.FieldAddr:
		y, ok := b.(*ssa.FieldAddr)
		return ok && x.Field == y.Field && e.as(x.X, y.X)
	case *ssa.Field:
		y, ok := b.(*ssa.Field)
		return ok && x.Field == y.Field && e.as(x.X, y.X)
	case *ssa.BinOp:
		y, ok := b.(*ssa.BinOp)
		return ok && x.Op == y.Op && e.as(x.X, y.X) && e.as(x.Y, y.Y)
	case *ssa.Call:
		y, ok := b.(*ssa.Call)
		return ok && isBuiltinCall(x, "len") && isBuiltinCall(y, "len") && e.as(x.Call.Args[0], y.Call.Args[0])
	}
	return false
}

// leavesOut reports whether v is the slice s without its element i, where i is the first or the last one, or is
// left out from the middle: s[:i], s[i+1:], append(s[:i], s[i+1:]...).
func (e *sameExpr) leavesOut(v, s, i ssa.Value) bool {
	before := func(v ssa.Value) bool {
		x, ok := v.(*ssa.Slice)
		return ok && x.High != nil && x.Max == nil && e.as(x.X, s) && e.as(x.High, i)
	}
	after := func(v ssa.Value) bool {
		x, ok := v.(*ssa.Slice)
		return ok && x.Low != nil && x.High == nil && e.as(x.X, s) && e.isNext(x.Low, i)
	}
	if before(v) || after(v) {
		return true
	}
	c, ok := v.(*ssa.Call)
	return ok && isBuiltinCall(c, "append") && len(c.Call.Args) == 2 && before(c.Call.Args[0]) && after(c.Call.Args[1])
}

// isNext reports whether v is i+1.
func (e *sameExpr) isNext(v, i ssa.Value) bool {
	if a, ok := v.(*ssa.Const); ok {
		b, ok := i.(*ssa.Const)
		return ok && a.Value != nil && b.Value != nil && a.Int64() == b.Int64()+1
	}
	b, ok := v.(*ssa.BinOp)
	if !ok || b.Op != token.ADD {
		return false
	}
	one, ok := b.Y.(*ssa.Const)
	return ok && one.Value != nil && one.Int64() == 1 && e.as(b.X, i)
}

// staysHere reports whether v is put nowhere, before at, where anyone but the caller finds it.
func (st *state) staysHere(v ssa.Value, at ssa.Instruction, seen map[ssa.Value]bool) bool {
	if seen[v] {
		return true
	}
	seen[v] = true
	if v.Referrers() == nil {
		return false
	}
	for _, ref := range *v.Referrers() {
		if at != nil && !ssautil.ReachableAfter(ref)(at) {
			continue
		}
		switch x := ref.(type) {
		case *ssa.Extract:
			if x.Index == 0 && !st.staysHere(x, at, seen) {
				return false
			}
		case *ssa.Phi, *ssa.ChangeType, *ssa.ChangeInterface, *ssa.MakeInterface, *ssa.TypeAssert, *ssa.Slice:
			if !st.staysHere(x.(ssa.Value), at, seen) {
				return false
			}
		case *ssa.FieldAddr, *ssa.IndexAddr, *ssa.UnOp, *ssa.Field, *ssa.Index, *ssa.Lookup, *ssa.Range, *ssa.BinOp, *ssa.If,
			*ssa.Return, *ssa.DebugRef:
		case *ssa.MapUpdate:
			if x.Key == v || x.Value == v {
				return false
			}
		case *ssa.Store:
			if x.Val != v {
				continue
			}
			cell, ok := x.Addr.(*ssa.Alloc)
			if !ok {
				return false
			}
			for _, r := range *cell.Referrers() {
				switch r := r.(type) {
				case *ssa.UnOp:
					if !st.staysHere(r, at, seen) {
						return false
					}
				case *ssa.Store:
					if r.Addr != cell {
						return false
					}
				case *ssa.DebugRef:
				default:
					return false
				}
			}
		case *ssa.Call, *ssa.Defer:
			cc := x.(ssa.CallInstruction).Common()
			if _, ok := cc.Value.(*ssa.Builtin); ok {
				if r, ok := x.(*ssa.Call); ok && isBuiltinCall(r, "append") && !st.staysHere(r, at, seen) {
					return false
				}
				continue
			}
			callee := cc.StaticCallee()
			if callee == nil {
				return false
			}
			sum := st.summary(callee)
			for i, a := range cc.Args {
				if a == v && (sum.leaks(i) || sum.crosses(i)) {
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}

// mayStoreTo is ssautil.OriginOptions.Stores: whether a call may store to its argument i.
func (st *state) mayStoreTo(cc *ssa.CallCommon, i int) bool {
	callee := cc.StaticCallee()
	if callee == nil {
		return true
	}
	if len(callee.Blocks) == 0 {
		if f := st.resultFact(callee); f == nil || f.Unknown {
			return true
		}
	}
	return at(st.storesTo(callee), i)
}
