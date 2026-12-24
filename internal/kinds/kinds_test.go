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
	c := NewClassifier(nil)

	// Construct a synthetic generic sync.Counter[T] matching Go 1.28's sync.Counter[T]:
	// non-copyable after first use (so value sync.Counter[T] is not shareable)
	// and concurrent-safe through *sync.Counter[T].
	syncPkg := types.NewPackage("sync", "sync")
	tParamName := types.NewTypeName(0, syncPkg, "T", nil)
	tParam := types.NewTypeParam(tParamName, types.Universe.Lookup("any").Type())
	// Underlying struct contains a non-shareable field (a slice), modeling internal sharded state.
	underlying := types.NewStruct([]*types.Var{
		types.NewField(0, syncPkg, "shards", types.NewSlice(tParam), false),
	}, nil)
	counterName := types.NewTypeName(0, syncPkg, "Counter", nil)
	counterType := types.NewNamed(counterName, underlying, nil)
	counterType.SetTypeParams([]*types.TypeParam{tParam})

	inst, err := types.Instantiate(nil, counterType, []types.Type{types.Typ[types.Int64]}, false)
	if err != nil {
		t.Fatalf("instantiating sync.Counter[int64]: %v", err)
	}

	if !c.Shareable(types.NewPointer(inst)) {
		t.Errorf("expected *sync.Counter[int64] to be shareable")
	}
	if c.Shareable(inst) {
		t.Errorf("expected value sync.Counter[int64] not to be shareable")
	}

	foundOverride := false
	for _, o := range Overrides() {
		if o.Name == "sync.Counter" && o.Pointer {
			foundOverride = true
			break
		}
	}
	if !foundOverride {
		t.Errorf("expected Overrides() to contain pointer override for sync.Counter")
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
