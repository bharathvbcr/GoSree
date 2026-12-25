package borrow

import (
	"go/ast"
	"go/token"
	"go/types"
	"testing"

	"github.com/bharathvbcr/gosree/internal/ssautil"
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/ssa"
)

func TestStructLitKeyFieldSelectorAndPromoted(t *testing.T) {
	pkg := types.NewPackage("p", "p")
	anyType := types.Universe.Lookup("any").Type()
	intPtr := types.NewPointer(types.Typ[types.Int])

	innerObj := types.NewTypeName(token.NoPos, pkg, "Inner", nil)
	innerStruct := types.NewStruct([]*types.Var{
		types.NewField(token.NoPos, pkg, "A", anyType, false),
		types.NewField(token.NoPos, pkg, "P", intPtr, false),
	}, nil)
	innerType := types.NewNamed(innerObj, innerStruct, nil)

	outerObj := types.NewTypeName(token.NoPos, pkg, "Outer", nil)
	outerStruct := types.NewStruct([]*types.Var{
		types.NewField(token.NoPos, pkg, "Inner", innerType, true),
	}, nil)
	outerType := types.NewNamed(outerObj, outerStruct, nil)

	sc := &storageChecker{
		pass: &analysis.Pass{
			Pkg: pkg,
			TypesInfo: &types.Info{
				Types:      map[ast.Expr]types.TypeAndValue{},
				Uses:       map[*ast.Ident]types.Object{},
				Selections: map[*ast.SelectorExpr]*types.Selection{},
			},
		},
	}

	// Promoted key: Outer{A: ...}
	name, ft := sc.structLitKeyField(outerType, ast.NewIdent("A"))
	if name != "A" || ft == nil || !types.IsInterface(ft.Underlying()) {
		t.Fatalf("promoted key A: got (%q, %v), want (\"A\", any)", name, ft)
	}

	// Selector key: Outer{Inner.A: ...}
	selKey := &ast.SelectorExpr{X: ast.NewIdent("Inner"), Sel: ast.NewIdent("A")}
	name, ft = sc.structLitKeyField(outerType, selKey)
	if name != "A" || ft == nil || !types.IsInterface(ft.Underlying()) {
		t.Fatalf("selector key Inner.A: got (%q, %v), want (\"A\", any)", name, ft)
	}

	// Selector key in findBorrowInExpr: Outer{Inner.P: b}
	bVar := types.NewVar(token.NoPos, pkg, "b", intPtr)
	bIdent := ast.NewIdent("b")
	sc.pass.TypesInfo.Uses[bIdent] = bVar
	lit := &ast.CompositeLit{
		Elts: []ast.Expr{
			&ast.KeyValueExpr{
				Key:   &ast.SelectorExpr{X: ast.NewIdent("Inner"), Sel: ast.NewIdent("P")},
				Value: bIdent,
			},
		},
	}
	sc.pass.TypesInfo.Types[lit] = types.TypeAndValue{Type: outerType}
	gotFld := sc.findBorrowInExpr(lit, map[*types.Var]bool{bVar: true}, nil)
	if gotFld != "P" {
		t.Fatalf("findBorrowInExpr selector key Inner.P: got %q, want \"P\"", gotFld)
	}
}

func TestIsDerivedFromAndGlobalRootSSAEdges(t *testing.T) {
	g := &ssa.Global{}
	s2a := &ssa.SliceToArrayPointer{X: g}
	mc := &ssa.MultiConvert{X: s2a}

	if !isDerivedFrom(s2a, g) {
		t.Fatal("expected isDerivedFrom(*ssa.SliceToArrayPointer, root) to be true")
	}
	if !isDerivedFrom(mc, g) {
		t.Fatal("expected isDerivedFrom(*ssa.MultiConvert, root) to be true")
	}
	if got, ok, _ := ssautil.GlobalRoot(s2a, 0); !ok || got != g {
		t.Fatalf("ssautil.GlobalRoot(*ssa.SliceToArrayPointer): got (%v, %v), want (%v, true)", got, ok, g)
	}
	if got, ok, _ := ssautil.GlobalRoot(mc, 0); !ok || got != g {
		t.Fatalf("ssautil.GlobalRoot(*ssa.MultiConvert): got (%v, %v), want (%v, true)", got, ok, g)
	}
}
