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

func TestSyncCounterShareable(t *testing.T) {
	// Verify sync.Counter is registered as a pointer override.
	found := false
	for _, o := range Overrides() {
		if o.Name == "sync.Counter" {
			found = true
			if !o.Pointer {
				t.Fatalf("expected sync.Counter override to have Pointer: true")
			}
		}
	}
	if !found {
		t.Fatalf("expected sync.Counter in Overrides()")
	}

	// Construct a synthetic generic sync.Counter[T] with non-shareable internal state
	// (mirroring Go 1.28's sync.Counter[T], which cannot be copied by value after first use).
	syncPkg := types.NewPackage("sync", "sync")
	tParamName := types.NewTypeName(token.NoPos, syncPkg, "T", nil)
	tParam := types.NewTypeParam(tParamName, types.NewInterfaceType(nil, nil))
	counterObj := types.NewTypeName(token.NoPos, syncPkg, "Counter", nil)
	shardsField := types.NewField(token.NoPos, syncPkg, "shards", types.NewSlice(tParam), false)
	counterNamed := types.NewNamed(counterObj, types.NewStruct([]*types.Var{shardsField}, nil), nil)
	counterNamed.SetTypeParams([]*types.TypeParam{tParam})

	inst, err := types.Instantiate(nil, counterNamed, []types.Type{types.Typ[types.Int64]}, false)
	if err != nil {
		t.Fatalf("types.Instantiate(sync.Counter[int64]): %v", err)
	}

	c := NewClassifier(nil)
	if !c.Shareable(types.NewPointer(inst)) {
		t.Errorf("expected *sync.Counter[int64] to be shareable")
	}
	if c.Shareable(inst) {
		t.Errorf("expected value sync.Counter[int64] not to be shareable")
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

// TestShareableThroughOwnTypeArgument: a type that has a unique.Handle of itself leads back to itself,
// and deciding it never ended. What such types are does not depend on which of them is asked about
// first: Up and Down are only unshareable because of the pointer in Up, and Down asked about alone,
// or while Up is being decided, looks shareable until that field is read.
func TestShareableThroughOwnTypeArgument(t *testing.T) {
	const src = `package p

import "unique"

type Path struct {
	parent unique.Handle[Path]
	name   string
}

type Up struct {
	down unique.Handle[Down]
	n    *int
}

type Down struct {
	up   unique.Handle[Up]
	name string
}

type Left struct{ right [2]unique.Handle[Right] }
type Right struct{ left unique.Handle[Left] }

type Node[T comparable] struct {
	next unique.Handle[Node[T]]
	v    T
}

var (
	Ints     Node[int]
	Pointers Node[*int]
	Handle   unique.Handle[Path]
	Both     struct { l Left; d Down }
)
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{
		"Path": true, "Handle": true, "Up": false, "Down": false, "Left": true, "Right": true,
		"Ints": true, "Pointers": false, "Both": false,
	}
	for first := range want {
		for second := range want {
			// A new package each time: types.Type values are the memo's keys.
			conf := types.Config{Importer: importer.Default()}
			pkg, err := conf.Check("example.com/p", fset, []*ast.File{f}, nil)
			if err != nil {
				t.Fatal(err)
			}
			c := NewClassifier(nil)
			for _, name := range []string{first, second, first} {
				if got := c.Shareable(pkg.Scope().Lookup(name).Type()); got != want[name] {
					t.Errorf("asked %s, then %s: %s shareable = %v, want %v", first, second, name, got, want[name])
				}
			}
		}
	}
}
