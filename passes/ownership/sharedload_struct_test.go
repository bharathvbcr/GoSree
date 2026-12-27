package ownership_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

// Memory loaded from a shared container stays shared when it is handed on in a struct or array by
// value. The check looked at the struct itself, which is a copy, and not at what its fields point
// to, so a write in the function that got it was not reported.
//
// The functions named clean write memory of their own that travels in the same struct.
const structLoadProgram = `package a

import (
	"sync"
	"sync/atomic"

	"b"
)

type item struct{ n int }

type kv struct {
	k   string
	v   any
	own *item
}

type entry struct{ it *item }

var (
	cur atomic.Pointer[item]
	ckv atomic.Pointer[kv]
	ext atomic.Pointer[b.Item]
	m   sync.Map
)

func named(e kv) { e.v.(*item).n++ } // want "SAFE005: write through shared value loaded from .*Map"

func toNamed() { i, _ := m.Load("a"); named(kv{"a", i, nil}) }

func do(f func(kv)) { i, _ := m.Load("a"); f(kv{"a", i, nil}) }

func callback() {
	do(func(e kv) { e.v.(*item).n++ }) // want "SAFE005: write through shared value loaded from .*Map"
}

func inPlace() {
	func(e entry) { e.it.n++ }(entry{cur.Load()}) // want "SAFE005: write through shared value loaded from .*Pointer"
}

func (e entry) inc() { e.it.n++ } // want "SAFE005: write through shared value loaded from .*Pointer"

func method() { entry{cur.Load()}.inc() }

type incer interface{ inc() }

func (e *item) inc() {}

type viaIface struct{ it *item }

func (e viaIface) inc() { e.it.n++ } // want "SAFE005: write through shared value loaded from .*Pointer"

func iface() { var i incer = viaIface{cur.Load()}; i.inc() }

type viaValue struct{ it *item }

func (e viaValue) inc() { e.it.n++ } // want "SAFE005: write through shared value loaded from .*Pointer"

func methodValue() { f := viaValue{cur.Load()}.inc; f() }

func array(a [1]*item) { a[0].n++ } // want "SAFE005: write through shared value loaded from .*Pointer"

func toArray() { array([1]*item{cur.Load()}) }

type deep struct{ a [2]kv }

func nested(d deep) { d.a[1].v.(*item).n++ } // want "SAFE005: write through shared value loaded from .*Pointer"

func toNested() { nested(deep{[2]kv{{}, {"a", cur.Load(), nil}}}) }

func first(e kv)  { second(e) }
func second(e kv) { e.v.(*item).n++ } // want "SAFE005: write through shared value loaded from .*Pointer"

func twoCalls() { first(kv{"a", cur.Load(), nil}) }

func boxed(a any) { a.(kv).v.(*item).n++ } // want "SAFE005: write through shared value loaded from .*Pointer"

func toBoxed() { boxed(kv{"a", cur.Load(), nil}) }

func get() kv { return kv{"a", cur.Load(), &item{}} }

func result() { get().v.(*item).n++ } // want "SAFE005: write through shared value loaded from .*Pointer"

func cleanResult() { get().own.n++ }

func copied(e kv) { e.own.n++ } // want "SAFE005: write through shared value loaded from .*Pointer"

func toCopied() { copied(*ckv.Load()) }

// swap hands the shared memory to itself in the other field.
func swap(e struct{ a, b *item }, n int) {
	if n > 0 {
		swap(struct{ a, b *item }{e.b, e.a}, n-1)
	}
	e.b.n++ // want "SAFE005: write through shared value loaded from .*Pointer"
}

func toSwap() { swap(struct{ a, b *item }{cur.Load(), &item{}}, 1) }

type myErr struct {
	error
	n int
}

type failed struct {
	err error
	it  *item
}

var cfail atomic.Pointer[failed]

func errField(f failed) { f.err.(*myErr).n++ } // want "SAFE005: write through shared value loaded from .*Pointer"

func toErrField() { errField(*cfail.Load()) }

func errAny(a any) { a.(*myErr).n++ } // want "SAFE005: write through shared value loaded from .*Pointer"

func toErrAny() { errAny(cfail.Load().err) }

type onlyErr struct{ err error }

var conly atomic.Pointer[onlyErr]

func errStructAny(a any) { a.(onlyErr).err.(*myErr).n++ } // want "SAFE005: write through shared value loaded from .*Pointer"

func toErrStructAny() { errStructAny(*conly.Load()) }

func maybe(a any) { a.(entry).it.n++ } // want "SAFE005: write through shared value loaded from .*Pointer"

func toMaybe(b bool) {
	var a any = entry{cur.Load()}
	if b {
		a = nil
	}
	maybe(a)
}

type wrapped struct{ in incer }

type inner struct{ it *item }

func (i inner) inc() { i.it.n++ } // want "SAFE005: write through shared value loaded from .*Pointer"

func (w wrapped) inc() { w.in.inc() }

func act(i incer) { i.inc() }

func toWrapped() { act(wrapped{inner{cur.Load()}}) }

func anyResult(b bool) (r any) {
	if b {
		r = entry{cur.Load()}
	}
	return r
}

func useAnyResult() { anyResult(true).(entry).it.n++ } // want "SAFE005: write through shared value loaded from .*Pointer"

func ofSlice(a any) { a.(entry).it.n++ } // want "SAFE005: write through shared value loaded from .*Pointer"

func toOfSlice() { ofSlice([]any{entry{cur.Load()}}[0]) }

func cleanBox(a any) { a.(kv).own.n++ }

func toCleanBox(b bool) {
	var a any = kv{"a", cur.Load(), &item{}}
	if b {
		a = nil
	}
	cleanBox(a)
}

func otherPackage() {
	b.Bump(b.KV{"a", ext.Load()}) // want "SAFE005: shared value loaded from .* is passed to .*Bump, which writes it"
	b.KV{"a", ext.Load()}.Inc()   // want "SAFE005: shared value loaded from .* is passed to .*Inc, which writes it"
	b.Read(b.KV{"a", ext.Load()})
}

func cleanField(e kv) { e.own.n++ }

func toCleanField() { cleanField(kv{"a", cur.Load(), &item{}}) }

func cleanReplaced(e kv) {
	e.k = "b"
	e.own = &item{}
	e.own.n++
}

func toCleanReplaced() { cleanReplaced(*ckv.Load()) }
`

func TestSharedLoadInStruct(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"b/b.go": "package b\n\ntype Item struct{ N int }\n\ntype KV struct {\n\tK string\n\tV *Item\n}\n\n" +
			"func Bump(e KV) { e.V.N++ }\n\nfunc (e KV) Inc() { e.V.N++ }\n\nfunc Read(e KV) int { return e.V.N }\n",
		"a/a.go": structLoadProgram,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	analysistest.Run(t, dir, ownership.Analyzer, "a")
}

// TestSharedLoadPartsAreBounded: each turn of grow doubles the fields that lead to the loaded memory, and
// the analysis did not end. The second program builds the same shape without a loop and holds nothing
// loaded in it: with few interface values to look into, the call says that it was not followed.
func TestSharedLoadPartsAreBounded(t *testing.T) {
	const head = "package walk\n\nimport \"sync/atomic\"\n\ntype item struct{ n int }\n\nvar cur atomic.Pointer[item]\n\ntype node struct{ l, r, v any }\n\n"
	analyseWalk(t, head+`func grow(x any, n int) any {
	if n == 0 {
		return x
	}
	return grow(node{l: x, r: x}, n-1)
}

func run() { grow(node{v: cur.Load()}, 3).(node).v.(*item).n++ } // want "SAFE005: write through shared value loaded from .*Pointer"
`)
	var b strings.Builder
	b.WriteString(head + "func use(any) {}\n\nfunc run() {\n\t_ = cur.Load()\n\tvar x0 any = node{}\n")
	for i := range 40 {
		fmt.Fprintf(&b, "\tvar x%d any = node{l: x%d, r: x%d}\n", i+1, i, i)
	}
	b.WriteString("\tuse(x40) // want \"SAFE005: where a value used here comes from could not be followed to the end .*more than 256 structs in interfaces\"\n}\n")
	analyseWalk(t, b.String())
}
