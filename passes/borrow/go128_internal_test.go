package borrow

import (
	"go/ast"
	"go/token"
	"go/types"
	"testing"

	"golang.org/x/tools/go/analysis"
)

func TestResolveStructLitKeyPromotedAndSelector(t *testing.T) {
	pkg := types.NewPackage("p", "p")
	anyType := types.Universe.Lookup("any").Type()
	ptrIntType := types.NewPointer(types.Typ[types.Int])

	innerName := types.NewTypeName(token.NoPos, pkg, "Inner", nil)
	innerStruct := types.NewStruct([]*types.Var{
		types.NewField(token.NoPos, pkg, "Box", anyType, false),
		types.NewField(token.NoPos, pkg, "Ptr", ptrIntType, false),
	}, nil)
	innerType := types.NewNamed(innerName, innerStruct, nil)

	outerName := types.NewTypeName(token.NoPos, pkg, "Outer", nil)
	outerStruct := types.NewStruct([]*types.Var{
		types.NewField(token.NoPos, pkg, "Inner", innerType, true),
	}, nil)
	outerType := types.NewNamed(outerName, outerStruct, nil)

	sc := &storageChecker{
		pass: &analysis.Pass{
			Pkg: pkg,
			TypesInfo: &types.Info{
				Uses:       map[*ast.Ident]types.Object{},
				Selections: map[*ast.SelectorExpr]*types.Selection{},
			},
		},
	}

	// Promoted *ast.Ident key: Outer{Box: b}
	name, ft := sc.resolveStructLitKey(outerType, ast.NewIdent("Box"))
	if name != "Box" || !types.Identical(ft, anyType) {
		t.Errorf("resolveStructLitKey(Box) = (%q, %v), want (\"Box\", any)", name, ft)
	}

	// Selector key: Outer{Inner.Box: b}
	selBox := &ast.SelectorExpr{X: ast.NewIdent("Inner"), Sel: ast.NewIdent("Box")}
	name, ft = sc.resolveStructLitKey(outerType, selBox)
	if name != "Box" || !types.Identical(ft, anyType) {
		t.Errorf("resolveStructLitKey(Inner.Box) = (%q, %v), want (\"Box\", any)", name, ft)
	}

	// Selector key: Outer{Inner.Ptr: b}
	selPtr := &ast.SelectorExpr{X: ast.NewIdent("Inner"), Sel: ast.NewIdent("Ptr")}
	name, ft = sc.resolveStructLitKey(outerType, selPtr)
	if name != "Ptr" || !types.Identical(ft, ptrIntType) {
		t.Errorf("resolveStructLitKey(Inner.Ptr) = (%q, %v), want (\"Ptr\", *int)", name, ft)
	}
}
