package borrow

import (
	"go/token"

	"golang.org/x/tools/go/ssa"
)

// The alias graph joins everything one container holds, because it does not tell fields, elements or
// keys apart. That makes it right for ruling a conflict out and wrong for reporting one: two pointers
// kept in one slice are not one borrow. sameTarget is the evidence a report needs.

// maxTargetDepth bounds the walk back from a borrowed pointer. A walk that stops early leaves the
// pointers distinct, so no conflict is reported.
const maxTargetDepth = 16

// sameTarget reports whether a and b certainly hold the same pointer: both lead back, through copies,
// interface boxing, single-store variables and containers that only ever held one pointer, to one
// SSA value.
func sameTarget(a, b ssa.Value) bool {
	if a == nil || b == nil {
		return false
	}
	return target(a, 0) == target(b, 0)
}

func target(v ssa.Value, depth int) ssa.Value {
	if depth > maxTargetDepth {
		return v
	}
	var from ssa.Value
	switch x := v.(type) {
	case *ssa.ChangeType:
		from = x.X
	case *ssa.ChangeInterface:
		from = x.X
	case *ssa.MakeInterface:
		from = x.X
	case *ssa.TypeAssert:
		if !x.CommaOk {
			from = x.X
		}
	case *ssa.Lookup:
		if !x.CommaOk {
			from = onlyElement(x.X, depth+1)
		}
	case *ssa.Extract:
		switch t := x.Tuple.(type) {
		case *ssa.TypeAssert:
			if x.Index == 0 {
				from = t.X
			}
		case *ssa.Lookup:
			if x.Index == 0 {
				from = onlyElement(t.X, depth+1)
			}
		case *ssa.Next:
			if r, ok := t.Iter.(*ssa.Range); ok && x.Index == 2 {
				from = onlyElement(r.X, depth+1)
			}
		}
	case *ssa.UnOp:
		if x.Op != token.MUL {
			break
		}
		switch addr := x.X.(type) {
		case *ssa.Alloc:
			from = onlyStore(addr)
		case *ssa.IndexAddr:
			from = onlyElement(addr.X, depth+1)
		}
	}
	if from == nil {
		return v
	}
	return target(from, depth+1)
}

// onlyStore returns the one value ever stored in cell, or nil when there are more, or when its address
// is used for anything but loading and storing.
func onlyStore(cell *ssa.Alloc) ssa.Value {
	var val ssa.Value
	for _, r := range *cell.Referrers() {
		switch r := r.(type) {
		case *ssa.Store:
			if r.Addr != cell || val != nil {
				return nil
			}
			val = r.Val
		case *ssa.UnOp, *ssa.DebugRef:
		default:
			return nil
		}
	}
	return val
}

// onlyElement returns the pointer a local map, array or slice holds when it has only ever been given
// one, or nil when it was given several or something else could have written to it.
func onlyElement(container ssa.Value, depth int) ssa.Value {
	root := container
	for ; depth <= maxTargetDepth; depth++ {
		switch x := root.(type) {
		case *ssa.Slice:
			root = x.X
			continue
		case *ssa.SliceToArrayPointer:
			root = x.X
			continue
		case *ssa.ChangeType:
			root = x.X
			continue
		case *ssa.UnOp:
			if cell, ok := x.X.(*ssa.Alloc); ok && x.Op == token.MUL {
				if v := onlyStore(cell); v != nil {
					root = v
					continue
				}
			}
		}
		break
	}
	switch root.(type) {
	case *ssa.Alloc, *ssa.MakeMap:
	default:
		return nil
	}
	var elem ssa.Value
	ok := true
	add := func(v ssa.Value) {
		if v = target(v, depth+1); elem != nil && elem != v {
			ok = false
		}
		elem = v
	}
	var scan func(v ssa.Value, depth int)
	scan = func(v ssa.Value, depth int) {
		if depth > maxTargetDepth {
			ok = false
			return
		}
		for _, r := range *v.Referrers() {
			switch r := r.(type) {
			case *ssa.MapUpdate:
				if r.Map != v {
					ok = false
				} else {
					add(r.Value)
				}
			case *ssa.IndexAddr:
				for _, u := range *r.Referrers() {
					switch u := u.(type) {
					case *ssa.Store:
						if u.Addr != r {
							ok = false
						} else {
							add(u.Val)
						}
					case *ssa.UnOp, *ssa.DebugRef:
					default:
						ok = false
					}
				}
			case *ssa.Slice:
				scan(r, depth+1)
			case *ssa.SliceToArrayPointer:
				scan(r, depth+1)
			case *ssa.ChangeType:
				scan(r, depth+1)
			case *ssa.Lookup, *ssa.Range, *ssa.UnOp, *ssa.DebugRef:
			default:
				ok = false
			}
		}
	}
	scan(root, depth)
	if !ok {
		return nil
	}
	return elem
}
