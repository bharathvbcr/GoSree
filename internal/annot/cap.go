package annot

import (
	"go/ast"
	"go/types"
)

// CapPkgPath is the canonical import path of the gosree capability marker package.
// Only symbols originating from this exact package path are recognized as capability markers.
const CapPkgPath = "github.com/bharathvbcr/gosree/cap"

// CapKind identifies a capability marker type alias from github.com/bharathvbcr/gosree/cap.
type CapKind int

const (
	CapNone CapKind = iota
	CapMut          // cap.Mut[T], cap.Mub[T]
	CapRob          // cap.Ref[T], cap.Rob[T]
	CapIso          // cap.Iso[T]
	CapImm          // cap.Imm[T]
)

// BorrowKind converts a CapKind to the corresponding BorrowKind, or BorrowNone.
func (k CapKind) BorrowKind() BorrowKind {
	switch k {
	case CapMut:
		return BorrowMut
	case CapRob:
		return BorrowRob
	default:
		return BorrowNone
	}
}

// ResolveCapType walks *types.Alias chains (before types.Unalias) to determine whether t
// resolves to a capability marker alias in github.com/bharathvbcr/gosree/cap.
// It handles arbitrary chains of user-defined generic or non-generic type aliases and
// never falls back to bare identifier names or package-name/suffix matching.
func ResolveCapType(t types.Type) CapKind {
	for range 64 {
		a, ok := t.(*types.Alias)
		if !ok || a == nil {
			return CapNone
		}
		var obj *types.TypeName
		if orig := a.Origin(); orig != nil {
			obj = orig.Obj()
		} else {
			obj = a.Obj()
		}
		if obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == CapPkgPath {
			switch obj.Name() {
			case "Mut", "Mub":
				return CapMut
			case "Ref", "Rob":
				return CapRob
			case "Iso":
				return CapIso
			case "Imm":
				return CapImm
			}
		}
		rhs := a.Rhs()
		if rhs == nil || rhs == t {
			return CapNone
		}
		t = rhs
	}
	return CapNone
}

// ResolveCapTypeExpr resolves the capability marker kind of an AST type or value expression
// using go/types type information.
func ResolveCapTypeExpr(info *types.Info, expr ast.Expr) CapKind {
	if info == nil || expr == nil {
		return CapNone
	}
	return ResolveCapType(info.TypeOf(ast.Unparen(expr)))
}

// IsBorrowType reports whether t resolves to cap.Mut, cap.Mub, cap.Ref, or cap.Rob.
func IsBorrowType(t types.Type) bool {
	k := ResolveCapType(t)
	return k == CapMut || k == CapRob
}

// IsBorrowTypeExpr reports whether expr has a type resolving to cap.Mut, cap.Mub, cap.Ref, or cap.Rob.
func IsBorrowTypeExpr(info *types.Info, expr ast.Expr) bool {
	k := ResolveCapTypeExpr(info, expr)
	return k == CapMut || k == CapRob
}

// IsCapMoveFunc reports whether fn is github.com/bharathvbcr/gosree/cap.Move.
func IsCapMoveFunc(fn *types.Func) bool {
	if fn == nil {
		return false
	}
	if orig := fn.Origin(); orig != nil {
		fn = orig
	}
	return fn.Pkg() != nil && fn.Pkg().Path() == CapPkgPath && fn.Name() == "Move"
}

// IsCapBorrowFunc reports whether fn is one of the borrow helper intrinsics in
// github.com/bharathvbcr/gosree/cap (BorrowMut, BorrowMub, Borrow, BorrowRef, BorrowRob)
// and returns its BorrowKind.
func IsCapBorrowFunc(fn *types.Func) (BorrowKind, bool) {
	if fn == nil {
		return BorrowNone, false
	}
	if orig := fn.Origin(); orig != nil {
		fn = orig
	}
	if fn.Pkg() == nil || fn.Pkg().Path() != CapPkgPath {
		return BorrowNone, false
	}
	switch fn.Name() {
	case "BorrowMut", "BorrowMub":
		return BorrowMut, true
	case "Borrow", "BorrowRef", "BorrowRob":
		return BorrowRob, true
	default:
		return BorrowNone, false
	}
}

// ResolveCapCallFunc resolves the *types.Func referenced by a call expression's Fun AST node
// (handling Ident, SelectorExpr, IndexExpr, IndexListExpr, and ParenExpr) strictly via TypesInfo.
func ResolveCapCallFunc(info *types.Info, fun ast.Expr) *types.Func {
	if info == nil || fun == nil {
		return nil
	}
	for {
		fun = ast.Unparen(fun)
		switch e := fun.(type) {
		case *ast.IndexExpr:
			fun = e.X
		case *ast.IndexListExpr:
			fun = e.X
		case *ast.Ident:
			fn, _ := info.Uses[e].(*types.Func)
			return fn
		case *ast.SelectorExpr:
			fn, _ := info.Uses[e.Sel].(*types.Func)
			return fn
		default:
			return nil
		}
	}
}

// ResolveCapCallExpr resolves a call expression that is either a borrow helper call
// (cap.BorrowMut, cap.Borrow, ...) or a capability type conversion (cap.Mut[T](&x),
// MyMut[T](&x), cap.Iso[T](p), cap.Imm[T](p)).
func ResolveCapCallExpr(info *types.Info, call *ast.CallExpr) CapKind {
	if info == nil || call == nil {
		return CapNone
	}
	if fn := ResolveCapCallFunc(info, call.Fun); fn != nil {
		if bk, ok := IsCapBorrowFunc(fn); ok {
			if bk == BorrowMut {
				return CapMut
			}
			return CapRob
		}
	}
	// Type conversion (e.g. cap.Mut[T](&x) or nested alias MyMut[T](&x)):
	// info.Types[call.Fun].IsType() is true, and tv.Type preserves *types.Alias.
	if tv, ok := info.Types[ast.Unparen(call.Fun)]; ok && tv.IsType() {
		return ResolveCapType(tv.Type)
	}
	return CapNone
}
