package ownership

import (
	"go/token"
	"go/types"

	"golang.org/x/tools/go/ssa"
)

// accessedAt is what is read or written at an address, as far as it can be told from the types and fields: the field f,
// or the elements of the map or slice that f holds, or else some memory of type t.
type accessedAt struct {
	f     *types.Var
	elems bool
	t     types.Type
}

// placeOf returns what an instruction accesses at addr: an address, a map, or an argument that is written.
func placeOf(addr ssa.Value) accessedAt {
	at := accessedAt{t: addr.Type()}
	if p, ok := addr.Type().Underlying().(*types.Pointer); ok {
		at.t = p.Elem()
	}
	for {
		switch x := addr.(type) {
		case *ssa.FieldAddr:
			if s, ok := derefStruct(x.X.Type()); ok {
				at.f = s.Field(x.Field).Origin()
			}
			return at
		case *ssa.IndexAddr:
			addr = x.X
			if isPointer(addr.Type()) {
				continue // of an array
			}
			at.t = addr.Type()
		case *ssa.MakeInterface:
			if addr = x.X; isPointer(addr.Type()) {
				at.t = pointee(addr.Type())
				continue
			}
			at.t = addr.Type()
		}
		break
	}
	switch at.t.Underlying().(type) {
	case *types.Slice, *types.Map:
	default:
		return at
	}
	if isPointer(addr.Type()) {
		return at // of a variable that has a slice or map
	}
	at.elems, at.t = true, addr.Type()
	for {
		switch x := addr.(type) {
		case *ssa.Slice:
			if addr = x.X; !isPointer(addr.Type()) {
				continue
			}
		case *ssa.ChangeType:
			addr = x.X
			continue
		case *ssa.Call:
			if isAppend(x) {
				addr = x.Call.Args[0]
				continue
			}
		case *ssa.UnOp:
			if fa, ok := x.X.(*ssa.FieldAddr); ok && x.Op == token.MUL {
				if s, ok := derefStruct(fa.X.Type()); ok {
					at.f = s.Field(fa.Field).Origin()
				}
			}
		}
		return at
	}
}

// parts calls each for the types of the values that at consists of, and the fields in it.
func (at accessedAt) parts(each func(t types.Type, f *types.Var)) {
	var part func(t types.Type, f *types.Var)
	part = func(t types.Type, f *types.Var) {
		each(t, f)
		switch u := t.Underlying().(type) {
		case *types.Array:
			part(u.Elem(), nil)
		case *types.Struct:
			for g := range u.Fields() {
				part(g.Type(), g.Origin())
			}
		}
	}
	if at.elems {
		switch u := at.t.Underlying().(type) {
		case *types.Slice:
			part(u.Elem(), nil)
		case *types.Map:
			part(u.Elem(), nil)
		}
		return
	}
	part(at.t, at.f)
}

// mayMeet reports whether a and b can be the same memory, or one a part of the other. Two fields of a struct are not, nor
// what two fields hold if each only ever gets new maps or slices.
func (x *onceIndex) mayMeet(a, b accessedAt) bool {
	if a.elems && b.elems {
		if !types.Identical(unnamed(a.t), unnamed(b.t)) {
			return x.partOf(a, b) || x.partOf(b, a)
		}
		return a.f == nil || b.f == nil || a.f == b.f || !x.givenNew(a.f) || !x.givenNew(b.f)
	}
	return x.partOf(a, b) || x.partOf(b, a)
}

// partOf reports whether a may be b or a part of it.
func (x *onceIndex) partOf(a, b accessedAt) (is bool) {
	if a.elems {
		return false
	}
	b.parts(func(t types.Type, f *types.Var) {
		if is {
			return
		}
		if a.f != nil && f != nil {
			is = a.f == f
			return
		}
		// One of them is named by a pointer, which may be to a field if the address of that is taken somewhere.
		is = types.Identical(a.t, t) && (a.f == nil || x.addressUsed(a.f)) && (f == nil || x.addressUsed(f))
	})
	return is
}

// addressUsed reports whether the package takes the address of f for something else than to read or write it in place.
func (x *onceIndex) addressUsed(f *types.Var) bool {
	var used func(v ssa.Value) bool
	used = func(v ssa.Value) bool {
		for _, ref := range *v.Referrers() {
			switch r := ref.(type) {
			case *ssa.DebugRef:
			case *ssa.UnOp:
			case *ssa.Store:
				if r.Val == v {
					return true
				}
			case *ssa.FieldAddr:
			case *ssa.IndexAddr:
				if used(r) {
					return true
				}
			default:
				return true
			}
		}
		return false
	}
	return remember(&x.addressed, f, func() bool {
		for _, ins := range x.fields[f] {
			if used(ins.(*ssa.FieldAddr)) {
				return true
			}
		}
		return false
	})
}
