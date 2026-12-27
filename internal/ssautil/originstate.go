package ssautil

import (
	"go/token"
	"go/types"

	"golang.org/x/tools/go/ssa"
)

// walkState is what globalWalk knows about the value it is at besides the value.
type walkState struct {
	// field, if not 0, says that only what field field-1 of the struct holds is asked about, where the
	// value is the struct or a pointer to it.
	field int
	// elem says that the walk came through a map lookup.
	elem bool
	// call is the call the walk came in by, if it has arguments that are known not to be nil.
	call *ssa.Call
}

type walkKey struct {
	v ssa.Value
	s walkState
}

func (s walkState) whole() walkState {
	s.field = 0
	return s
}

func (w *globalWalk) inField(s walkState, field int) walkState {
	if w.all {
		s.field = field + 1
	}
	return s
}

func (w *globalWalk) inElem(s walkState) walkState {
	s.field, s.elem = 0, w.all
	return s
}

func lookupOf(v ssa.Value) *ssa.Lookup {
	if x, ok := v.(*ssa.Extract); ok {
		v = x.Tuple
	}
	l, _ := v.(*ssa.Lookup)
	return l
}

// isTaken asks taken about the element v that is read in a function: in the one the walk started in it
// counts up to the use there, in one it entered up to the return.
func (w *globalWalk) isTaken(v ssa.Instruction) bool {
	if w.taken == nil {
		return false
	}
	elem := v.(ssa.Value)
	if u, ok := elem.(*ssa.UnOp); ok {
		if _, ok := u.X.(*ssa.IndexAddr); !ok {
			return false
		}
	}
	if w.use != nil && w.use.Parent() == v.Parent() {
		return w.taken(elem, w.use)
	}
	return w.taken(elem, nil)
}

// A fieldStore is a store into a local struct: of what field of the value it stores, or of all of it for -1.
type fieldStore struct {
	store *ssa.Store
	field int
}

// storesInto returns the stores that load, of all of the local variable cell for field < 0 or of one field of
// it, may read. inner is the field of the loaded value, or of what it points to, that is asked about, or -1.
//
// c := def; c.M = maps.Clone(c.M); c.M[k] = v writes to the clone only: a store to all of the cell or to the field
// hides those before it. That is given up, and all stores count, where something else may write to the cell in
// between: a call that is given its address, a closure that captures it, or a copy of the address.
func (w *globalWalk) storesInto(cell *ssa.Alloc, field, inner int, load *ssa.UnOp) []fieldStore {
	if cell.Referrers() == nil {
		return nil
	}
	var whole []*ssa.Store
	byField := map[int][]*ssa.Store{}
	var stores []fieldStore // all, with the field that is stored to, or elemStore
	const elemStore = -2
	add := func(ref ssa.Instruction, addr ssa.Value, field int) {
		s, ok := ref.(*ssa.Store)
		if !ok || s.Addr != addr {
			return
		}
		stores = append(stores, fieldStore{s, field})
		switch {
		case field >= 0:
			byField[field] = append(byField[field], s)
		case field == -1:
			whole = append(whole, s)
		}
	}
	for _, ref := range *cell.Referrers() {
		add(ref, cell, -1)
		switch x := ref.(type) {
		case *ssa.FieldAddr:
			for _, r := range *x.Referrers() {
				add(r, x, x.Field)
			}
		case *ssa.IndexAddr:
			for _, r := range *x.Referrers() {
				add(r, x, elemStore)
			}
		}
	}
	var out []fieldStore
	t, isStruct := cell.Type().(*types.Pointer).Elem().Underlying().(*types.Struct)
	if isStruct && field < 0 && inner >= 0 {
		field, inner = inner, -1 // a field of a load of all of the struct
	}
	if !isStruct || field >= 0 {
		live, ok := w.reaching(cell, field, load, whole, byField[field])
		for _, s := range stores {
			switch {
			case s.field == elemStore:
				out = append(out, fieldStore{s.store, -1})
			case ok && !live[s.store]:
			case s.field == -1 && isStruct:
				out = append(out, fieldStore{s.store, field})
			case s.field == field:
				out = append(out, fieldStore{s.store, inner})
			}
		}
		return out
	}
	// All of a struct: the stores that some field of it may be read from. A store to all of it that some field was
	// given a new value after counts for the other fields only.
	liveFor := map[int]map[*ssa.Store]bool{}
	hidden := map[*ssa.Store]bool{}
	for f, parts := range byField {
		live, ok := w.reaching(cell, f, load, whole, parts)
		if !ok {
			continue
		}
		liveFor[f] = live
		for _, s := range whole {
			hidden[s] = hidden[s] || !live[s]
		}
	}
	live, ok := w.reaching(cell, -1, load, whole, nil)
	for _, s := range stores {
		switch {
		case s.field >= 0:
			if l := liveFor[s.field]; l == nil || l[s.store] {
				out = append(out, fieldStore{s.store, -1})
			}
		case s.field == elemStore || !hidden[s.store]:
			out = append(out, fieldStore{s.store, -1})
		default:
			for f := range t.NumFields() {
				l := liveFor[f]
				if l == nil && ok {
					l = live
				}
				if (l == nil || l[s.store]) && !isPlain(t.Field(f).Type()) {
					out = append(out, fieldStore{s.store, f})
				}
			}
		}
	}
	return out
}

// reaching returns those of the stores to all of cell and to one field of it that a load may read. ok is false
// where that is not known.
func (w *globalWalk) reaching(cell *ssa.Alloc, field int, load *ssa.UnOp, whole, parts []*ssa.Store) (live map[*ssa.Store]bool, ok bool) {
	if len(whole)+len(parts) < 2 {
		return nil, false // nothing to tell apart
	}
	stores := map[ssa.Instruction]*ssa.Store{}
	for _, s := range whole {
		stores[s] = s
	}
	for _, s := range parts {
		stores[s] = s
	}
	writers := map[ssa.Instruction]bool{}
	if !w.addressStays(cell, field, writers) {
		return nil, false
	}
	live = map[*ssa.Store]bool{}
	seen := map[*ssa.BasicBlock]bool{}
	known := true
	var before func(b *ssa.BasicBlock, end int)
	before = func(b *ssa.BasicBlock, end int) {
		for i := end - 1; i >= 0; i-- {
			if writers[b.Instrs[i]] {
				known = false
				return
			}
			if s := stores[b.Instrs[i]]; s != nil {
				live[s] = true
				return
			}
		}
		for _, p := range b.Preds {
			if !seen[p] {
				seen[p] = true
				before(p, len(p.Instrs))
			}
		}
	}
	before(load.Block(), IndexIn(load))
	return live, known
}

// addressStays reports whether every use of the address of cell, or of the field of it (all fields for
// field < 0), is one that reads it, stores to it, or hands it to a call. The calls that may store to it are
// added to writers.
func (w *globalWalk) addressStays(cell *ssa.Alloc, field int, writers map[ssa.Instruction]bool) bool {
	var stays func(addr ssa.Value, inside bool) bool
	stays = func(addr ssa.Value, inside bool) bool {
		if addr.Referrers() == nil {
			return false
		}
		for _, ref := range *addr.Referrers() {
			switch x := ref.(type) {
			case *ssa.Store:
				if x.Addr != addr {
					return false
				}
			case *ssa.UnOp, *ssa.DebugRef, *ssa.Return:
			case *ssa.FieldAddr:
				if !inside && field >= 0 && x.Field != field {
					continue
				}
				if !stays(x, true) {
					return false
				}
			case *ssa.IndexAddr:
				if !stays(x, true) {
					return false
				}
			case *ssa.MakeInterface:
				if x.Referrers() == nil {
					return false
				}
				for _, r := range *x.Referrers() {
					switch r.(type) {
					case *ssa.Call:
						writers[r] = true
					case *ssa.DebugRef:
					default:
						return false
					}
				}
			case *ssa.Call:
				for i, a := range x.Call.Args {
					if a == addr && (w.stores == nil || w.stores(&x.Call, i)) {
						writers[x] = true
					}
				}
			case *ssa.MakeClosure:
				fn, ok := x.Fn.(*ssa.Function)
				if !ok {
					return false
				}
				for i, b := range x.Bindings {
					if b == addr && (inside || !onlyRead(fn.FreeVars[i], field)) {
						return false
					}
				}
			default:
				return false
			}
		}
		return true
	}
	return stays(cell, false)
}

// onlyRead reports whether a closure only reads field of the variable it captured as addr, or all of it.
func onlyRead(addr ssa.Value, field int) bool {
	if addr.Referrers() == nil {
		return false
	}
	for _, ref := range *addr.Referrers() {
		switch x := ref.(type) {
		case *ssa.UnOp, *ssa.DebugRef:
		case *ssa.FieldAddr:
			if field >= 0 && x.Field != field {
				continue
			}
			if !onlyRead(x, -1) {
				return false
			}
		case *ssa.IndexAddr:
			if !onlyRead(x, -1) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// neverNil reports whether v is the address of something, or a map, slice or function made here.
func neverNil(v ssa.Value) bool {
	switch x := v.(type) {
	case *ssa.Alloc, *ssa.FieldAddr, *ssa.IndexAddr, *ssa.Global, *ssa.MakeMap, *ssa.MakeSlice, *ssa.MakeClosure, *ssa.Function:
		return true
	case *ssa.ChangeType:
		return neverNil(x.X)
	}
	return false
}

// argument goes on from a call to argument v, which the call may return. The memory of a new struct is no
// package variable's, but what was stored in it may be.
func (w *globalWalk) argument(v ssa.Value, s walkState) (GlobalOrigin, bool) {
	if cell, ok := v.(*ssa.Alloc); ok && cell.Referrers() != nil {
		for _, ref := range *cell.Referrers() {
			switch x := ref.(type) {
			case *ssa.Store:
				if x.Addr == cell {
					if g, ok := w.root(x.Val, s); ok {
						return g, true
					}
				}
			case *ssa.FieldAddr:
				if x.Referrers() == nil || s.field > 0 && x.Field != s.field-1 {
					continue
				}
				for _, r := range *x.Referrers() {
					if st, ok := r.(*ssa.Store); ok && st.Addr == x {
						if g, ok := w.root(st.Val, s.whole()); ok {
							return g, true
						}
					}
				}
			}
		}
		return GlobalOrigin{}, false
	}
	return w.root(v, s)
}

// nonNilCall notes which parameters of callee are not nil in call and are compared with nil there, and
// returns the call if there are any.
func (w *globalWalk) nonNilCall(call *ssa.Call, callee *ssa.Function) *ssa.Call {
	if !w.all {
		return nil
	}
	if _, ok := w.nonNil[call]; !ok {
		var ps []*ssa.Parameter
		for i, p := range callee.Params {
			if i < len(call.Call.Args) && neverNil(call.Call.Args[i]) && ComparedWithNil(p) {
				ps = append(ps, p)
			}
		}
		if w.nonNil == nil {
			w.nonNil = map[*ssa.Call][]*ssa.Parameter{}
		}
		w.nonNil[call] = ps
	}
	if len(w.nonNil[call]) == 0 {
		return nil
	}
	return call
}

// ComparedWithNil reports whether the function of p branches on whether p is nil.
func ComparedWithNil(p *ssa.Parameter) bool {
	if p.Referrers() == nil {
		return false
	}
	for _, r := range *p.Referrers() {
		if b, ok := r.(*ssa.BinOp); ok && NilCompare(b, p) {
			return true
		}
	}
	return false
}

// NilCompare reports whether b is v == nil or v != nil.
func NilCompare(b *ssa.BinOp, v ssa.Value) bool {
	if b.Op != token.EQL && b.Op != token.NEQ {
		return false
	}
	other := b.Y
	if b.X != v {
		if b.Y != v {
			return false
		}
		other = b.X
	}
	c, ok := other.(*ssa.Const)
	return ok && c.IsNil()
}

// nilSucc returns which successor of b is taken where v is nil, or -1 if b does not branch on that.
func nilSucc(b *ssa.BasicBlock, is func(v ssa.Value) bool) int {
	if len(b.Instrs) == 0 {
		return -1
	}
	iff, ok := b.Instrs[len(b.Instrs)-1].(*ssa.If)
	if !ok {
		return -1
	}
	c, ok := iff.Cond.(*ssa.BinOp)
	if !ok || !(is(c.X) && NilCompare(c, c.X)) && !(is(c.Y) && NilCompare(c, c.Y)) {
		return -1
	}
	if c.Op == token.EQL {
		return 0
	}
	return 1
}

func (w *globalWalk) isNonNil(s walkState) func(v ssa.Value) bool {
	ps := w.nonNil[s.call]
	return func(v ssa.Value) bool {
		for _, p := range ps {
			if v == p {
				return true
			}
		}
		return false
	}
}

// needsNil reports whether b runs only where a parameter is nil that is known not to be.
func (w *globalWalk) needsNil(s walkState, b *ssa.BasicBlock) bool {
	if len(w.nonNil[s.call]) == 0 {
		return false
	}
	is := w.isNonNil(s)
	for d := b.Idom(); d != nil; d = d.Idom() {
		if i := nilSucc(d, is); i >= 0 {
			if t := d.Succs[i]; len(t.Preds) == 1 && t.Dominates(b) {
				return true
			}
		}
	}
	return false
}

// edgeNeedsNil is needsNil for the way into b from its predecessor i.
func (w *globalWalk) edgeNeedsNil(s walkState, b *ssa.BasicBlock, i int) bool {
	if len(w.nonNil[s.call]) == 0 {
		return false
	}
	p := b.Preds[i]
	if n := nilSucc(p, w.isNonNil(s)); n >= 0 && p.Succs[n] == b && p.Succs[1-n] != b {
		return true
	}
	return w.needsNil(s, p)
}
