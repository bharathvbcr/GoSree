package ownership_test

import (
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
