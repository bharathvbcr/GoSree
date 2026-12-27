package ownership

import (
	"fmt"
	"go/token"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// What is stored in a local variable, or in a field of one: the answer is complete, or there is none. It covers the
// literals that capture the variable, whenever they run.

// localPlace is a variable, or new memory, of a function, or what is reached in it by fields. anyIndex stands for
// each element of an array.
type localPlace struct {
	alloc *ssa.Alloc
	path  []int
}

const anyIndex = -1

type localStore struct {
	path []int
	val  ssa.Value
}

type localLoad struct {
	path []int
	load *ssa.UnOp
}

// localUses is what is done with the memory of an Alloc.
type localUses struct {
	known  bool // all stores that go there by a pointer that is followed are in stores
	kept   bool // a pointer to it is also stored where it is not followed
	stores []localStore
	loads  []localLoad
}

func (st *state) usesOfLocal(a *ssa.Alloc) *localUses {
	if u, ok := st.localUses[a]; ok {
		return u
	}
	if st.localUses == nil {
		st.localUses = map[*ssa.Alloc]*localUses{}
	}
	st.localUses[a] = &localUses{} // memory that leads to itself is not known
	u := &localUses{known: true}
	st.followLocal(u, a, nil, map[ssa.Value]bool{})
	st.localUses[a] = u
	return u
}

// followLocal adds to u what is done with p, which points to what path leads to in the memory of u.
func (st *state) followLocal(u *localUses, p ssa.Value, path []int, seen map[ssa.Value]bool) {
	if seen[p] || !u.known {
		return
	}
	seen[p] = true
	refs := p.Referrers()
	if refs == nil {
		u.known = false
		return
	}
	below := func(i int) []int { return append(slices.Clip(path), i) }
	for _, ref := range *refs {
		switch x := ref.(type) {
		case *ssa.DebugRef, *ssa.BinOp:
		case *ssa.UnOp:
			u.loads = append(u.loads, localLoad{path, x})
		case *ssa.FieldAddr:
			st.followLocal(u, x, below(x.Field), seen)
		case *ssa.IndexAddr:
			st.followLocal(u, x, below(anyIndex), seen)
		case *ssa.Slice:
			if !st.cls.Shareable(elemType(x.Type())) {
				u.known = false
			}
		case *ssa.Phi:
			st.followLocal(u, x, path, seen)
		case *ssa.ChangeType:
			st.followLocal(u, x, path, seen)
		case *ssa.Store:
			if x.Addr == p {
				u.stores = append(u.stores, localStore{path, x.Val})
			}
			if x.Val == p {
				st.followStored(u, x.Addr, path, seen)
			}
		case *ssa.MakeClosure:
			for j, b := range x.Bindings {
				if b == p {
					st.followLocal(u, x.Fn.(*ssa.Function).FreeVars[j], path, seen)
				}
			}
		case *ssa.MakeInterface:
			for _, ref := range *x.Referrers() {
				switch ref.(type) {
				case *ssa.DebugRef:
				case *ssa.Return:
					u.known = u.known && x.Parent().Parent() == nil
				default:
					u.known = false
				}
			}
		case *ssa.Return:
			u.known = u.known && x.Parent().Parent() == nil // else the caller is of the same function
		case ssa.CallInstruction:
			mc, ok := x.Common().Value.(*ssa.MakeClosure)
			if !ok {
				u.known = false
				break
			}
			fn := mc.Fn.(*ssa.Function)
			for i, a := range x.Common().Args {
				if a == p && i < len(fn.Params) {
					st.followLocal(u, fn.Params[i], path, seen)
				}
			}
		default:
			u.known = false
		}
	}
}

// followStored is followLocal for a pointer that is stored at addr: it goes on where it is loaded from there again.
func (st *state) followStored(u *localUses, addr ssa.Value, path []int, seen map[ssa.Value]bool) {
	places, ok := st.placesOf(nil, addr)
	if !ok {
		u.kept = true
		return
	}
	for _, p := range places {
		at := st.usesOfLocal(p.alloc)
		if !at.known || at.kept {
			u.kept = true
			return
		}
		for _, l := range at.loads {
			switch {
			case slices.Equal(l.path, p.path):
				st.followLocal(u, l.load, path, seen)
			case overlap(l.path, p.path):
				u.kept = true
				return
			}
		}
	}
}

// overlap reports whether one of a and b is in the other.
func overlap(a, b []int) bool {
	n := min(len(a), len(b))
	return slices.Equal(a[:n], b[:n])
}

// placesOf returns the local memory that addr may point to, and whether that is all it may point to. g, if it is not
// nil, has the arguments of the literals that are called in place.
func (st *state) placesOf(g *graph, addr ssa.Value) ([]localPlace, bool) {
	type step struct {
		v    ssa.Value
		path string
	}
	var out []localPlace
	seen := map[step]bool{}
	var walk func(v ssa.Value, path []int) bool
	walk = func(v ssa.Value, path []int) bool {
		k := step{v, fmt.Sprint(path)}
		if seen[k] {
			return true
		}
		seen[k] = true
		all := func(vs []ssa.Value) bool {
			return !slices.ContainsFunc(vs, func(v ssa.Value) bool { return !walk(v, path) })
		}
		switch x := v.(type) {
		case *ssa.Alloc:
			out = append(out, localPlace{x, path})
			return true
		case *ssa.Const:
			return true // nothing is read or written through nil
		case *ssa.FieldAddr:
			return walk(x.X, append([]int{x.Field}, path...))
		case *ssa.Phi:
			return all(x.Edges)
		case *ssa.ChangeType:
			return walk(x.X, path)
		case *ssa.Parameter:
			return g != nil && g.inlinedArgs[x] != nil && walk(g.inlinedArgs[x], path)
		case *ssa.FreeVar:
			bs := bindingsOf(x)
			return len(bs) > 0 && all(bs)
		case *ssa.UnOp:
			vals, ok := st.loadedLocal(g, x)
			return ok && all(vals)
		}
		return false
	}
	ok := walk(addr, nil)
	return out, ok
}

// loadedLocal returns all values that x, a load from local memory, may have, but for the zero value, and whether that
// is all of them. A load that leads to itself, as in p = p.next, is not known.
func (st *state) loadedLocal(g *graph, x *ssa.UnOp) ([]ssa.Value, bool) {
	if x.Op != token.MUL {
		return nil, false
	}
	k := localLoadKey{g, x}
	if l, ok := st.localLoads[k]; ok {
		return l.vals, l.known
	}
	if st.localLoads == nil {
		st.localLoads = map[localLoadKey]localValues{}
	}
	st.localLoads[k] = localValues{}
	var l localValues
	places, ok := st.placesOf(g, x.X)
	for _, p := range places {
		u := st.usesOfLocal(p.alloc)
		ok = ok && u.known && !u.kept
		for _, s := range u.stores {
			if overlap(s.path, p.path) {
				l.vals = append(l.vals, s.val)
			}
		}
	}
	l.known = ok
	st.localLoads[k] = l
	return l.vals, ok
}

type localLoadKey struct {
	g *graph
	x *ssa.UnOp
}

type localValues struct {
	vals  []ssa.Value
	known bool
}

// bindingsOf returns what the literal of fv captures as fv, wherever it is made.
func bindingsOf(fv *ssa.FreeVar) []ssa.Value {
	lit := fv.Parent()
	j := slices.Index(lit.FreeVars, fv)
	var out []ssa.Value
	refs := lit.Referrers()
	if refs == nil {
		return nil
	}
	for _, ref := range *refs {
		if mc, ok := ref.(*ssa.MakeClosure); ok && mc.Fn == lit && j < len(mc.Bindings) {
			out = append(out, mc.Bindings[j])
		}
	}
	return out
}
