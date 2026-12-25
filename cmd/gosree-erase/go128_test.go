package main

import (
	"bytes"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"golang.org/x/tools/go/ast/astutil"
)

func TestExposesCompositeLitOmittedTypeExpressions(t *testing.T) {
	omitted := &ast.CompositeLit{
		Elts: []ast.Expr{&ast.BasicLit{Kind: token.INT, Value: "1"}},
	}
	cases := []struct {
		name string
		expr ast.Expr
	}{
		{"bare", omitted},
		{"unary_addr", &ast.UnaryExpr{Op: token.AND, X: omitted}},
		{"binary_eq", &ast.BinaryExpr{X: ast.NewIdent("x"), Op: token.EQL, Y: omitted}},
		{"selector", &ast.SelectorExpr{X: omitted, Sel: ast.NewIdent("V")}},
		{"index", &ast.IndexExpr{X: omitted, Index: &ast.BasicLit{Kind: token.INT, Value: "0"}}},
	}
	for _, tc := range cases {
		if !exposesCompositeLit(tc.expr) {
			t.Errorf("exposesCompositeLit(%s) = false, want true", tc.name)
		}
	}
}

func TestEraseOmittedTypeCompositeLitInControlHeaders(t *testing.T) {
	cases := []struct {
		name     string
		src      string
		wantSub  string
		checkAST func(t *testing.T, f *ast.File)
	}{
		{
			name: "if_header",
			src: `package p

import "github.com/bharathvbcr/gosree/cap"

type T struct{ v int }

func f(x T) {
	if x == cap.Move(T{1}) {
		_ = x
	}
}
`,
			wantSub: "if x == ({1}) {",
			checkAST: func(t *testing.T, f *ast.File) {
				var found bool
				ast.Inspect(f, func(n ast.Node) bool {
					ifStmt, ok := n.(*ast.IfStmt)
					if !ok {
						return true
					}
					bin, ok := ifStmt.Cond.(*ast.BinaryExpr)
					if !ok {
						t.Fatalf("expected *ast.BinaryExpr in if cond, got %T", ifStmt.Cond)
					}
					paren, ok := bin.Y.(*ast.ParenExpr)
					if !ok {
						t.Fatalf("expected *ast.ParenExpr wrapping omitted-type literal, got %T", bin.Y)
					}
					lit, ok := paren.X.(*ast.CompositeLit)
					if !ok || lit.Type != nil {
						t.Fatalf("expected omitted-type *ast.CompositeLit inside parens, got %T (Type=%v)", paren.X, lit.Type)
					}
					found = true
					return false
				})
				if !found {
					t.Fatal("did not find IfStmt in erased AST")
				}
			},
		},
		{
			name: "for_header",
			src: `package p

import "github.com/bharathvbcr/gosree/cap"

type T struct{ v int }

func f() {
	for x := cap.Move(T{1}); x.v > 0; x.v-- {
		_ = x
	}
}
`,
			wantSub: "for x := ({1}); x.v > 0; x.v-- {",
			checkAST: func(t *testing.T, f *ast.File) {
				var found bool
				ast.Inspect(f, func(n ast.Node) bool {
					forStmt, ok := n.(*ast.ForStmt)
					if !ok {
						return true
					}
					assign, ok := forStmt.Init.(*ast.AssignStmt)
					if !ok || len(assign.Rhs) != 1 {
						t.Fatalf("expected *ast.AssignStmt in for init, got %T", forStmt.Init)
					}
					paren, ok := assign.Rhs[0].(*ast.ParenExpr)
					if !ok {
						t.Fatalf("expected *ast.ParenExpr wrapping omitted-type literal, got %T", assign.Rhs[0])
					}
					lit, ok := paren.X.(*ast.CompositeLit)
					if !ok || lit.Type != nil {
						t.Fatalf("expected omitted-type *ast.CompositeLit inside parens, got %T", paren.X)
					}
					found = true
					return false
				})
				if !found {
					t.Fatal("did not find ForStmt in erased AST")
				}
			},
		},
		{
			name: "switch_header",
			src: `package p

import "github.com/bharathvbcr/gosree/cap"

type T struct{ v int }

func f(x T) {
	switch x == cap.Move(T{1}) {
	default:
	}
}
`,
			wantSub: "switch x == ({1}) {",
			checkAST: func(t *testing.T, f *ast.File) {
				var found bool
				ast.Inspect(f, func(n ast.Node) bool {
					sw, ok := n.(*ast.SwitchStmt)
					if !ok {
						return true
					}
					bin, ok := sw.Tag.(*ast.BinaryExpr)
					if !ok {
						t.Fatalf("expected *ast.BinaryExpr in switch tag, got %T", sw.Tag)
					}
					paren, ok := bin.Y.(*ast.ParenExpr)
					if !ok {
						t.Fatalf("expected *ast.ParenExpr wrapping omitted-type literal, got %T", bin.Y)
					}
					lit, ok := paren.X.(*ast.CompositeLit)
					if !ok || lit.Type != nil {
						t.Fatalf("expected omitted-type *ast.CompositeLit inside parens, got %T", paren.X)
					}
					found = true
					return false
				})
				if !found {
					t.Fatal("did not find SwitchStmt in erased AST")
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, "source.go", tc.src, parser.ParseComments)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			// Simulate Go 1.28 omitted-type composite literal (x.Type == nil).
			var cleared bool
			ast.Inspect(f, func(n ast.Node) bool {
				if lit, ok := n.(*ast.CompositeLit); ok {
					lit.Type = nil
					cleared = true
				}
				return true
			})
			if !cleared {
				t.Fatal("expected CompositeLit in test source")
			}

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
				},
			).(*ast.File)
			if len(e.problems) > 0 {
				t.Fatalf("unexpected erase problems: %v", e.problems)
			}
			astutil.DeleteImport(fset, f, capPath)

			tc.checkAST(t, f)

			var buf bytes.Buffer
			if err := format.Node(&buf, fset, f); err != nil {
				t.Fatalf("format.Node: %v", err)
			}
			got := buf.String()
			if !strings.Contains(got, tc.wantSub) {
				t.Errorf("erased output missing %q:\n%s", tc.wantSub, got)
			}
		})
	}
}
