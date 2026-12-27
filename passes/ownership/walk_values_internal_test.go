package ownership

import (
	"fmt"
	"go/types"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
)

// analyseEach analyses several packages in one run: net/http is analysed once for all of them. libs are
// packages they import, whose bodies the walk does not have.
func analyseEach(t *testing.T, srcs, libs map[string]string) {
	t.Helper()
	files := map[string]string{}
	for _, m := range []map[string]string{srcs, libs} {
		for path, src := range m {
			files[path+"/p.go"] = src
		}
	}
	dir, cleanup, err := analysistest.WriteFiles(files)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, slices.Sorted(maps.Keys(srcs))...)
}

// TestSearchesForTwoTypesAreTwoSearches: both writes come to helper's parameter by a load a summary
// tells of, one of an *A and one of a *B, and only the *B is shared. The paths were numbered without
// the type, so whichever search came first answered for the other: with the *A first, the write to
// shared memory was missed without a word.
func TestSearchesForTwoTypesAreTwoSearches(t *testing.T) {
	const ext = `package ext

type A struct{ N int }
type B struct{ N int }
type Box struct {
	PA *A
	PB *B
}

func GetA(b *Box) *A { return b.PA }
func GetB(b *Box) *B { return b.PB }
`
	const a, b = "	ext.GetA(x).N = 1\n", "	ext.GetB(x).N = 2 // want \"receiver is written here by a handler\"\n"
	srcs := map[string]string{}
	for path, body := range map[string]string{"own_first": a + b, "shared_first": b + a} {
		srcs[path] = `package caps

import (
	"ext"
	"net/http"
)

type srv struct{ b *ext.B }

func (s *srv) serve(http.ResponseWriter, *http.Request) {
	x := &ext.Box{PA: &ext.A{}, PB: s.b}
	helper(x)
}

func helper(x *ext.Box) {
` + body + `}

func register(mux *http.ServeMux) { mux.HandleFunc("/", (&srv{}).serve) }
`
	}
	analyseEach(t, srcs, map[string]string{"ext": ext})
}

// valueHandler is a handler with the given body, and declarations next to it.
func valueHandler(imports, decls, body string) string {
	return `package caps

import (
	"net/http"
` + imports + `)

type srv struct{ n *node }
` + decls + `
func (s *srv) serve(http.ResponseWriter, *http.Request) {
	` + body + `
}

func register(mux *http.ServeMux) { mux.HandleFunc("/", (&srv{}).serve) }
`
}

// TestHandlerWriteThroughStructValue: a struct handed over by value leads to what its fields point to.
// The search for shared memory in it asked for a load of the whole struct, which no store to one field
// answers, so a helper that writes through a field was never looked at. What is the request's own in
// such a struct stays the request's own.
func TestHandlerWriteThroughStructValue(t *testing.T) {
	const decls = `
type node struct {
	name string
	next *node
}

type box struct{ n, own *node }

type nest struct {
	in box
	p  *box
}
`
	const want = ` // want "receiver is written here by a handler"`
	const use = "\nfunc use(b box) { b.n.name = \"a\" }" + want + "\n"
	const clean = "\nfunc use(b box) { b.own.name = \"a\" }\n"
	srcs := map[string]string{}
	for _, c := range []struct{ name, decls, body string }{
		{"loaded from new memory", use, `b := &box{n: s.n}; use(*b)`},
		{"local variable", use, `b := box{n: s.n}; use(b)`},
		{"literal", use, `use(box{n: s.n})`},
		{"handed on", "\nfunc via(b box) { use(b) }\n" + use, `via(box{n: s.n})`},
		{"element of a slice", use, `bs := []box{{n: s.n}}; use(bs[0])`},
		{"value of a map", use, `bs := map[string]box{"a": {n: s.n}}; use(bs["a"])`},
		{"method", "\nfunc (b box) put() { b.n.name = \"a\" }" + want + "\n", `b := box{n: s.n}; b.put()`},
		{"method value", "\nfunc (b box) put() { b.n.name = \"a\" }" + want + "\n", `b := box{n: s.n}; f := b.put; f()`},
		{"in an interface", "\nfunc use(b any) { b.(box).n.name = \"a\" }" + want + "\n", `var b any = box{n: s.n}; use(b)`},
		{"interface in a struct", "\ntype any1 struct{ v any }\n\nfunc use(b any1) { b.v.(*node).name = \"a\" }" + want + "\n", `use(any1{v: s.n})`},
		{"struct in a struct", "\nfunc use(b nest) { b.in.n.name = \"a\" }" + want + "\n", `use(nest{in: box{n: s.n}})`},
		{"struct behind a field", "\nfunc use(b nest) { b.p.n.name = \"a\" }" + want + "\n", `use(nest{p: &box{n: s.n}})`},
		{"array", "\nfunc use(b [2]*node) { b[1].name = \"a\" }" + want + "\n", `use([2]*node{nil, s.n})`},
		{"further down", "\nfunc use(b box) { b.n.next.name = \"a\" }" + want + "\n", `use(box{n: &node{next: s.n}})`},
		{"own field variable", clean, `b := box{n: s.n, own: &node{}}; use(b)`},
		{"own field loaded", clean, `b := &box{n: s.n, own: &node{}}; use(*b)`},
	} {
		srcs[strings.ReplaceAll(c.name, " ", "_")] = valueHandler("", decls+c.decls, c.body)
	}
	analyseEach(t, srcs, nil)
}

// TestHandlerWriteThroughStructValueOfAnotherPackage is the same for functions known by their summary,
// which take or return a struct by value.
func TestHandlerWriteThroughStructValueOfAnotherPackage(t *testing.T) {
	const ext = `package ext

type Node struct {
	Name string
	Next *Node
}

type Box struct {
	K string
	N *Node
}

type Pair struct{ N, Own *Node }

type Any struct{ V any }

type Nest struct {
	In Box
	P  *Box
}

func Get(b Box) *Node       { return b.N }
func Next(b Box) *Node      { return b.N.Next }
func Elem(a [2]*Node) *Node { return a[1] }
func AnyOf(a Any) any       { return a.V }
func In(n Nest) *Node       { return n.In.N }
func Below(n Nest) *Node    { return n.P.N }
func Wrap(n *Node) Box      { return Box{N: n} }
func Load(b *Box) Box       { return *b }
func Same(p Pair) Pair      { return p }
`
	const want = ` // want "receiver is written here by a handler"`
	srcs := map[string]string{}
	for _, c := range []struct{ name, body string }{
		{"field", `ext.Get(ext.Box{N: s.n}).Name = "a"` + want},
		{"below a field", `ext.Next(ext.Box{N: &ext.Node{Next: s.n}}).Name = "a"` + want},
		{"element", `ext.Elem([2]*ext.Node{nil, s.n}).Name = "a"` + want},
		{"interface", `ext.AnyOf(ext.Any{V: s.n}).(*ext.Node).Name = "a"` + want},
		{"nested", `ext.In(ext.Nest{In: ext.Box{N: s.n}}).Name = "a"` + want},
		{"nested behind a field", `ext.Below(ext.Nest{P: &ext.Box{N: s.n}}).Name = "a"` + want},
		{"returned", `b := ext.Wrap(s.n); b.N.Name = "a"` + want},
		{"returned further down", `b := ext.Wrap(&ext.Node{Next: s.n}); b.N.Next.Name = "a"` + want},
		{"returned own", `b := ext.Wrap(&ext.Node{Next: s.n}); b.N.Name = "a"`},
		{"loaded", `b := ext.Load(&ext.Box{N: s.n}); b.N.Name = "a"` + want},
		{"in and out", `p := ext.Same(ext.Pair{N: s.n, Own: &ext.Node{}}); p.N.Name = "a"` + want},
		{"in and out own field", `p := ext.Same(ext.Pair{N: s.n, Own: &ext.Node{}}); p.Own.Name = "a"`},
	} {
		srcs[strings.ReplaceAll(c.name, " ", "_")] = valueHandler("\t\"ext\"\n", "\ntype node = ext.Node\n", c.body)
	}
	analyseEach(t, srcs, map[string]string{"ext": ext})
}

// valueParser is a parser of n functions that call each other and take and return the parser, a struct
// of pointers with the given number of fields, by value. Each of the handlers starts it on what its requests share.
func valueParser(n, fields, handlers int) string {
	var b strings.Builder
	b.WriteString("package caps\n\nimport \"net/http\"\n\ntype node struct {\n\tkids     []*node\n\tnext, up *node\n\tname     string\n}\n\ntype parser struct {\n\tcur *node\n")
	for i := range fields {
		fmt.Fprintf(&b, "\tf%d *node\n", i)
	}
	b.WriteString("}\n\n")
	for i := range n {
		fmt.Fprintf(&b, `func parse%d(p parser, in *node) parser {
	if in == nil {
		return p
	}
	q := parse%d(p, p.f%d)
	q.f%d = &node{next: in, up: p.cur}
	r := parse%d(q, q.f%d)
	r.cur = in
	r.cur.name = "b"`, i, (i+1)%n, i%fields, (i+1)%fields, (i*3+1)%n, (i+2)%fields)
		for j := range 5 {
			fmt.Fprintf(&b, "; r.f%d.kids = append(q.f%d.kids, r.f%d); q.f%d.up.next = r.cur.up", j, j*3%fields, j+1, j)
		}
		fmt.Fprintf(&b, " // want \"receiver is written here by a handler\"\n\treturn parse%d(r, in.next)\n}\n\n", (i*5+2)%n)
	}
	for h := range handlers {
		fmt.Fprintf(&b, "type s%d struct{ last *node }\n\nfunc (s *s%d) serve(http.ResponseWriter, *http.Request) { parse0(parser{f0: s.last}, s.last) }\n\nfunc register%d(mux *http.ServeMux) { mux.HandleFunc(\"/%d\", (&s%d{}).serve) }\n\n", h, h, h, h, h)
	}
	return b.String()
}

// TestHandlerWalkInParserByValue: what the functions of a parser return is worked out once for all
// handlers. It was worked out again for each, over 1,000,000 steps a time, and 31 handlers took 14 s.
// The wide parser is 700 short lines and one walk in it takes over 1<<20 steps: the
// budget must not cut it. When that was the budget it did, and every function had a report that a walk was not followed
// to the end.
func TestHandlerWalkInParserByValue(t *testing.T) {
	var steps []int
	observeWalk = func(pkg *types.Package, n int) {
		if pkg.Path() == "caps" {
			steps = append(steps, n)
		}
	}
	defer func() { observeWalk = nil }()
	analyseEach(t, map[string]string{"caps": valueParser(16, 6, 4), "wide": strings.Replace(valueParser(60, 12, 1), "package caps", "package wide", 1)}, nil)
	t.Logf("steps for each handler: %d", steps)
	if len(steps) != 4 {
		t.Fatalf("%d handlers were checked, want 4", len(steps))
	}
	for i, n := range steps[1:] {
		if n > steps[0]/2 {
			t.Errorf("the walks back for handler %d took %d steps and those for the first %d: the functions were walked again", i+2, n, steps[0])
		}
	}
}
