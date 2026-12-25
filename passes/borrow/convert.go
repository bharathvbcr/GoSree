package borrow

import (
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// carry says what of a conversion's operand is still reachable from its result.
type carry struct {
	// alias: the result can be the operand's reference, or point into the memory it points to.
	alias bool
	// elems: the result can be an array filled with copies of a slice's elements, and those
	// elements can themselves be references. Like s[0], it is not a borrow of the slice, but it is
	// derived from it (isDerivedFrom), which matters when s is a field of a struct holding a borrow.
	elems bool
}

// conversionCarry returns what converting a value of type from to type to carries over. For a type
// parameter it covers every type in the type set: a conversion that copies for one instantiation and
// aliases for another (~string|~[]byte to []byte) carries an alias.
//
// A conversion between two types that are not type parameters always carries an alias here: what the
// checker says about those does not depend on this function.
func conversionCarry(from, to types.Type) carry {
	if !isTypeParam(from) && !isTypeParam(to) {
		return carry{alias: true}
	}
	srcs, okFrom := typeSet(from)
	dsts, okTo := typeSet(to)
	if !okFrom || !okTo {
		return carry{alias: true} // no type list: any type is possible
	}
	var c carry
	for _, s := range srcs {
		for _, d := range dsts {
			p := underlyingCarry(s, d)
			c.alias = c.alias || p.alias
			c.elems = c.elems || p.elems
		}
	}
	return c
}

// underlyingCarry is conversionCarry for two underlying types.
func underlyingCarry(from, to types.Type) carry {
	fromBasic, _ := from.(*types.Basic)
	toBasic, _ := to.(*types.Basic)
	switch {
	case fromBasic != nil && fromBasic.Kind() == types.UnsafePointer,
		toBasic != nil && toBasic.Kind() == types.UnsafePointer:
		return carry{alias: true} // the address, even when it is written as a uintptr
	case fromBasic != nil || toBasic != nil:
		// Numbers and booleans are copied, and so are a string's bytes, in both directions.
		return carry{}
	}
	if arr, ok := to.(*types.Array); ok {
		if _, ok := from.(*types.Slice); ok {
			return carry{elems: canHoldBorrow(arr.Elem())}
		}
		if b, ok := arr.Elem().Underlying().(*types.Basic); ok && b.Kind() != types.UnsafePointer {
			return carry{} // an array of plain values copied whole
		}
	}
	return carry{alias: true}
}

func isTypeParam(t types.Type) bool {
	_, ok := types.Unalias(t).(*types.TypeParam)
	return ok
}

// typeSet returns the underlying types of the types t stands for: its own, or those its constraint
// lists when t is a type parameter. ok is false when the constraint lists none, so that any type is
// possible. Methods and the difference between ~T and T are ignored, which can only add types.
func typeSet(t types.Type) (set []types.Type, ok bool) {
	if tp, isTP := types.Unalias(t).(*types.TypeParam); isTP {
		return termSet(tp.Constraint())
	}
	return []types.Type{t.Underlying()}, true
}

// termSet is typeSet for a constraint, or for one term or embedded element of one.
func termSet(t types.Type) (set []types.Type, ok bool) {
	if u, isUnion := types.Unalias(t).(*types.Union); isUnion {
		for term := range u.Terms() {
			ts, ok := termSet(term.Type())
			if !ok {
				return nil, false
			}
			set = append(set, ts...)
		}
		return set, true
	}
	iface, isIface := t.Underlying().(*types.Interface)
	if !isIface {
		return []types.Type{t.Underlying()}, true
	}
	// An interface's type set is the intersection of what it embeds.
	for e := range iface.EmbeddedTypes() {
		ts, listed := termSet(e)
		if !listed {
			continue
		}
		if !ok {
			set, ok = ts, true
			continue
		}
		set = slices.DeleteFunc(slices.Clone(set), func(have types.Type) bool {
			return !slices.ContainsFunc(ts, func(t types.Type) bool { return types.Identical(have, t) })
		})
	}
	return set, ok
}

// loadsSliceElements reports whether loading through ptr copies elements out of a slice: ptr is that
// slice converted to an array pointer. [N]T(s) is compiled as *(*[N]T)(s), so the two are one case.
func loadsSliceElements(ptr ssa.Value) bool {
	seen := map[ssa.Value]bool{}
	var walk func(ssa.Value) bool
	walk = func(v ssa.Value) bool {
		v = target(v, 0)
		if seen[v] {
			return true
		}
		seen[v] = true
		switch v := v.(type) {
		case *ssa.SliceToArrayPointer:
			return true
		case *ssa.Phi:
			return !slices.ContainsFunc(v.Edges, func(e ssa.Value) bool { return !walk(e) })
		}
		return false
	}
	return walk(ptr)
}
