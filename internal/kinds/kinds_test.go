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
