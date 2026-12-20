package kinds

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"testing"
)

func TestChanShareable(t *testing.T) {
	c := NewClassifier(nil)
	intType := types.Typ[types.Int]
	chanInt := types.NewChan(types.SendRecv, intType)

	if !c.Shareable(chanInt) {
		t.Errorf("expected chan int to be shareable")
	}
}

func TestUniqueHandleShareable(t *testing.T) {
	const src = `package p

import "unique"

type State struct{ V int }

var (
	HString       unique.Handle[string]
	HPState       unique.Handle[*State]
	HNestedString unique.Handle[unique.Handle[string]]
	HNestedPState unique.Handle[unique.Handle[*State]]
)

func Generic[T comparable](h unique.Handle[T]) { _ = h }
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	conf := types.Config{Importer: importer.Default()}
	pkg, err := conf.Check("example.com/p", fset, []*ast.File{f}, nil)
	if err != nil {
		t.Fatal(err)
	}

	c := NewClassifier(nil)
	lookup := func(name string) types.Type {
		obj := pkg.Scope().Lookup(name)
		if obj == nil {
			t.Fatalf("missing %s", name)
		}
		return obj.Type()
	}

	if !c.Shareable(lookup("HString")) {
		t.Error("expected unique.Handle[string] to be shareable")
	}
	if c.Shareable(lookup("HPState")) {
		t.Error("expected unique.Handle[*State] NOT to be shareable")
	}
	if !c.Shareable(lookup("HNestedString")) {
		t.Error("expected unique.Handle[unique.Handle[string]] to be shareable")
	}
	if c.Shareable(lookup("HNestedPState")) {
		t.Error("expected unique.Handle[unique.Handle[*State]] NOT to be shareable")
	}
	genericFn := pkg.Scope().Lookup("Generic").(*types.Func)
	hParam := genericFn.Signature().Params().At(0).Type()
	if c.Shareable(hParam) {
		t.Error("expected unique.Handle[T] with uninstantiated type param NOT to be shareable")
	}
}
