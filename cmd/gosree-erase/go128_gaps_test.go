package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	"golang.org/x/tools/go/ast/astutil"
)

func TestExposesCompositeLitOmittedType(t *testing.T) {
	omitted := &ast.CompositeLit{Type: nil}
	if !exposesCompositeLit(omitted) {
		t.Fatal("expected exposesCompositeLit to return true for omitted-type composite literal (Type == nil)")
	}
	if !exposesCompositeLit(&ast.UnaryExpr{Op: token.AND, X: omitted}) {
		t.Fatal("expected exposesCompositeLit to return true for &{...}")
	}
	if !exposesCompositeLit(&ast.BinaryExpr{X: ast.NewIdent("x"), Op: token.EQL, Y: omitted}) {
		t.Fatal("expected exposesCompositeLit to return true for x == {...}")
	}
}

func TestGuardHeaderOmittedTypeCompositeLit(t *testing.T) {
	cases := []struct {
		name  string
		src   string
		check func(t *testing.T, fn *ast.FuncDecl)
	}{
		{
			name: "if_header",
			src: `package p

import "github.com/bharathvbcr/gosree/cap"

type T struct{ v int }

func f(x T) bool {
	if x == cap.Move(T{1}) {
		return true
	}
	return false
}
`,
			check: func(t *testing.T, fn *ast.FuncDecl) {
				ifStmt := fn.Body.List[0].(*ast.IfStmt)
				bin := ifStmt.Cond.(*ast.BinaryExpr)
				paren, ok := bin.Y.(*ast.ParenExpr)
				if !ok {
					t.Fatalf("if header: expected *ast.ParenExpr around omitted-type composite literal, got %T", bin.Y)
				}
				cl, ok := paren.X.(*ast.CompositeLit)
				if !ok || cl.Type != nil {
					t.Fatalf("if header: expected parenthesized omitted-type *ast.CompositeLit, got %T (Type=%v)", paren.X, cl)
				}
			},
		},
		{
			name: "for_header",
			src: `package p

import "github.com/bharathvbcr/gosree/cap"

type T struct{ v int }

func f(x T) {
	for x == cap.Move(T{1}) {
		break
	}
}
`,
			check: func(t *testing.T, fn *ast.FuncDecl) {
				forStmt := fn.Body.List[0].(*ast.ForStmt)
				bin := forStmt.Cond.(*ast.BinaryExpr)
				paren, ok := bin.Y.(*ast.ParenExpr)
				if !ok {
					t.Fatalf("for header: expected *ast.ParenExpr around omitted-type composite literal, got %T", bin.Y)
				}
				cl, ok := paren.X.(*ast.CompositeLit)
				if !ok || cl.Type != nil {
					t.Fatalf("for header: expected parenthesized omitted-type *ast.CompositeLit, got %T", paren.X)
				}
			},
		},
		{
			name: "switch_header",
			src: `package p

import "github.com/bharathvbcr/gosree/cap"

type T struct{ v int }

func f() {
	switch cap.Move(T{1}) {
	default:
	}
}
`,
			check: func(t *testing.T, fn *ast.FuncDecl) {
				swStmt := fn.Body.List[0].(*ast.SwitchStmt)
				paren, ok := swStmt.Tag.(*ast.ParenExpr)
				if !ok {
					t.Fatalf("switch header: expected *ast.ParenExpr around omitted-type composite literal, got %T", swStmt.Tag)
				}
				cl, ok := paren.X.(*ast.CompositeLit)
				if !ok || cl.Type != nil {
					t.Fatalf("switch header: expected parenthesized omitted-type *ast.CompositeLit, got %T", paren.X)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, "source.go", tc.src, parser.ParseComments)
			if err != nil {
				t.Fatalf("ParseFile: %v", err)
			}
			// Simulate Go 1.28 omitted-type composite literal by clearing CompositeLit.Type.
			ast.Inspect(f, func(n ast.Node) bool {
				if cl, ok := n.(*ast.CompositeLit); ok {
					cl.Type = nil
				}
				return true
			})

			e := &eraser{
				fset:     fset,
				file:     f,
				declared: map[string]bool{},
				consts:   map[*ast.ValueSpec]effConst{},
			}
			e.collectImports()
			e.index()
			e.refuseEmbeddedMarkers()

			f = astutil.Apply(f,
				func(c *astutil.Cursor) bool {
					e.stack = append(e.stack, c.Node())
					return true
				},
				func(c *astutil.Cursor) bool {
					e.visit(c)
					e.stack = e.stack[:len(e.stack)-1]
					return true
				}).(*ast.File)
			if len(e.problems) > 0 {
				t.Fatalf("unexpected erase problems: %v", e.problems)
			}

			var fn *ast.FuncDecl
			for _, d := range f.Decls {
				if fd, ok := d.(*ast.FuncDecl); ok && fd.Name.Name == "f" {
					fn = fd
					break
				}
			}
			if fn == nil {
				t.Fatal("function f not found")
			}
			tc.check(t, fn)
		})
	}
}
