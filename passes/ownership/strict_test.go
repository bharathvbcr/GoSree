package ownership_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

// What a method does with its argument by way of a function value, for a promise that it is not kept.
func TestPromisesThroughFunctionValues(t *testing.T) {
	cases := []struct {
		body  string // of Info(e *lib.Event), a method of *base
		keeps bool
	}{
		// What an iterator hands out is of what it was made from.
		{`for it := range e.All() { s.items[it.ID] = it }`, true},
		{`s.list = slices.Collect(e.All())`, true},
		{`for it := range slices.Values(e.Items) { s.list = append(s.list, it) }`, true},
		{`for _, it := range slices.All(e.Items) { s.list = append(s.list, it) }`, true},
		{`for c := range slices.Chunk(e.Items, 2) { s.list = c }`, true},
		{`for it := range maps.Values(e.M) { s.list = append(s.list, it) }`, true},
		{`for p := range bytes.SplitSeq(e.B, nil) { s.b = p }`, true},
		{`s.list = lib.Collect(e)`, true},
		{`s.keep.From(e)`, true},
		{`for it := range e.All() { s.n += it.N }`, false},
		{`for _, it := range slices.Backward(e.Items) { s.n += it.N }`, false},
		{`for p := range strings.SplitSeq(e.Path, "/") { s.last = p }`, false},
		{`s.n += s.keep.Count(e)`, false},
		// So is what another function value returns, or puts in what it is given.
		{`lib.Apply(&s.opt, lib.WithX(e))`, true},
		{`lib.WithX(e)(&s.opt)`, true},
		{`f := lib.Lazy(e); s.any = f()`, true},
		{`f := lib.Lazy(e); func() { s.any = f() }()`, true},
		{`s.f = lib.Lazy(e)`, true},
		// A literal that is only run.
		{`s.locked(func() { s.any = e })`, true},
		{`lib.Each(e.Items, func(x *lib.Item) { s.any = x })`, true},
		{`s.locked(func() { fmt.Fprintln(s.w, e.Path) })`, false},
		{`defer func() { fmt.Fprintln(s.w, e.Path) }()`, false},
		{`s.once.Do(func() { fmt.Fprintln(s.w, e.Path) })`, false},
		{`s.locked(func() { s.last = e.Path })`, false},
		// One call down, and in functions that call each other.
		// An append copies.
		{`s.b = append(s.b[:0], e.B...)`, false},
		{`s.locked(func() { s.b = append(s.b, e.B...) })`, false},
		{`s.list = append(s.list, e.Items...)`, true},
		{`s.b = append(e.B, 1)`, true},
		{`s.b = append(e.B[:0], s.b...)`, true},
		{`s.keepIn(e)`, true},
		{`s.count(e)`, false},
		{`s.keepA(e, 3)`, true},
		{`s.keepB(e, 3)`, true},
		{`s.countA(e, 3)`, false},
		{`s.countB(e, 3)`, false},
		// What is put in an error is not followed further.
		{`s.err = &holds{e}`, true},
		{`s.err = errors.Join(&holds{e})`, true},
		{`s.err = fmt.Errorf("x: %w", &holds{e})`, true},
		{`s.err = &names{e.Path}`, false},
		{`s.err = fmt.Errorf("x: %s", e.Path)`, false},
	}
	var src strings.Builder
	src.WriteString(`package impl

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"

	"lib"
)

type base struct {
	mu    sync.Mutex
	once  sync.Once
	w     io.Writer
	n     int
	items map[int]*lib.Item
	list  []*lib.Item
	any   any
	opt   lib.Options
	keep  lib.Keep
	b     []byte
	last  string
	err   error
	f     func() *lib.Item
}

type holds struct{ e *lib.Event }
type names struct{ p string }

func (*holds) Error() string { return "" } // want Error:"ownership summary"
func (*names) Error() string { return "" } // want Error:"ownership summary"

func (s *base) locked(f func())      { s.mu.Lock(); defer s.mu.Unlock(); f() }
func (s *base) keepIn(e *lib.Event) { s.locked(func() { s.any = e }) }
func (s *base) count(e *lib.Event)  { defer func() { s.n += e.N }() }
func (s *base) keepA(e *lib.Event, n int) {
	if n > 0 {
		s.keepB(e, n-1)
	}
}
func (s *base) keepB(e *lib.Event, n int) {
	for it := range e.All() {
		s.items[it.ID] = it
	}
	s.keepA(e, n)
}
func (s *base) countA(e *lib.Event, n int) {
	defer func() { s.n += e.N }()
	if n > 0 {
		s.countB(e, n-1)
	}
}
func (s *base) countB(e *lib.Event, n int) {
	for it := range e.All() {
		s.n += it.N
	}
	s.countA(e, n)
}

`)
	for i, c := range cases {
		want := ""
		if c.keeps {
			want = ` // want "SAFE011: .*parameter e may be kept"`
		}
		fmt.Fprintf(&src, "type t%d struct{ base }\n\nfunc (s *t%d) Info(e *lib.Event) { %s } // want Info:\"ownership summary\"\n\nvar v%d lib.Logger = &t%d{}%s\n\n", i, i, c.body, i, i, want)
	}
	src.WriteString("var _ = []any{bytes.Clone, errors.New, maps.Keys[map[int]int], slices.Max[[]int], strings.Clone}\n")
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"lib/lib.go": `package lib

type Item struct{ ID, N int }

type Event struct {
	Items []*Item
	M     map[int]*Item
	B     []byte
	N     int
	Path  string
}

func (e *Event) All() func(yield func(*Item) bool) {
	return func(yield func(*Item) bool) {
		for _, it := range e.Items {
			if !yield(it) {
				return
			}
		}
	}
}

type Logger interface {
	//gosree:noescape e
	Info(e *Event)
}

type Options struct{ e *Event }
type Option func(*Options)

func WithX(e *Event) Option { return func(o *Options) { o.e = e } }

func Apply(o *Options, opts ...Option) {
	for _, f := range opts {
		f(o)
	}
}

func Collect(e *Event) []*Item {
	var out []*Item
	for it := range e.All() {
		out = append(out, it)
	}
	return out
}

func Lazy(e *Event) func() *Item { return func() *Item { return e.Items[0] } }

func Each(xs []*Item, f func(*Item)) {
	for _, x := range xs {
		f(x)
	}
}

type Keep struct{ c []*Item }

func (k *Keep) From(e *Event) {
	for it := range e.All() {
		k.c = append(k.c, it)
	}
}

func (k *Keep) Count(e *Event) (n int) {
	func() { n += e.N; k.c = nil }()
	return
}
`,
		"impl/impl.go": src.String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "impl")
}
