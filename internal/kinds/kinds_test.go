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

func TestNetipAddrShareable(t *testing.T) {
	pkg, err := importer.Default().Import("net/netip")
	if err != nil {
		t.Fatalf("import net/netip: %v", err)
	}
	addrObj := pkg.Scope().Lookup("Addr")
	if addrObj == nil {
		t.Fatal("net/netip.Addr not found")
	}
	addrType := addrObj.Type()
	c := NewClassifier(nil)

	if !c.Shareable(addrType) {
		t.Errorf("expected net/netip.Addr to be shareable")
	}
	if c.Shareable(types.NewPointer(addrType)) {
		t.Errorf("expected *net/netip.Addr to NOT be shareable")
	}

	// Struct embedding/containing net/netip.Addr alongside shareable fields must be shareable.
	embedded := types.NewStruct([]*types.Var{
		types.NewField(0, nil, "IP", addrType, false),
		types.NewField(0, nil, "Port", types.Typ[types.Uint16], false),
	}, nil)
	if !c.Shareable(embedded) {
		t.Errorf("expected struct containing net/netip.Addr to be shareable")
	}

	if addrPortObj := pkg.Scope().Lookup("AddrPort"); addrPortObj != nil {
		if !c.Shareable(addrPortObj.Type()) {
			t.Errorf("expected net/netip.AddrPort to be shareable")
		}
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

func TestUniqueHandleShareableCases(t *testing.T) {
	src := `package p

import "unique"

type State struct{ N int }
type Pair struct{ A int; B string }
type MutablePair struct{ P *int }
type ImmStruct struct{ A int }
type AliasStr = unique.Handle[string]

var (
	HString      unique.Handle[string]
	HAliasStr    AliasStr
	HPair        unique.Handle[Pair]
	HStatePtr    unique.Handle[*State]
	HMutablePair unique.Handle[MutablePair]
	HImmPtr      unique.Handle[*ImmStruct]
	PtrHString   *unique.Handle[string]
)
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	conf := types.Config{Importer: importer.Default()}
	pkg, err := conf.Check("p", fset, []*ast.File{f}, nil)
	if err != nil {
		t.Fatal(err)
	}
	immObj := pkg.Scope().Lookup("ImmStruct").(*types.TypeName)
	c := NewClassifier(func(tn *types.TypeName) bool { return tn == immObj })

	cases := []struct {
		name string
		want bool
	}{
		{"HString", true},
		{"HAliasStr", true},
		{"HPair", true},
		{"HStatePtr", false},
		{"HMutablePair", false},
		{"HImmPtr", true},
		{"PtrHString", false},
	}
	for _, tc := range cases {
		obj := pkg.Scope().Lookup(tc.name)
		if obj == nil {
			t.Fatalf("missing %s", tc.name)
		}
		if got := c.Shareable(obj.Type()); got != tc.want {
			t.Errorf("Shareable(%s: %s) = %v, want %v", tc.name, obj.Type(), got, tc.want)
		}
	}
}
