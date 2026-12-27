package ownership_test

import (
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

// TestInterfacePromises: a call through an interface type relies on //gosree:noescape, and every way into the type is checked (iface.go).
func TestInterfacePromises(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"api/api.go": `package api

type Event struct {
	N int
	M map[string]int
}

type Logger interface {
	//gosree:noescape
	Info(e *Event) // want Info:"interface promise"
	Other(e *Event)
}

type Sink interface {
	//gosree:noescape e
	Emit(e, to *Event) *Event // want Emit:"interface promise"
}

type Keyed interface {
	//gosree:noescape k
	Put(k string) // want Put:"interface promise"
}

type KeyedByEvent interface {
	//gosree:noescape k
	Put(k *Event) // want Put:"interface promise"
}

type Named interface {
	//gosree:noescape e
	Info(e *Event) // want Info:"interface promise"
}

type Plain interface {
	Info(e *Event)
	Other(e *Event)
}

type Wider interface {
	Logger
	Close() error
}

type Viewer[T any] interface {
	//gosree:noescape v
	View(v T) // want View:"interface promise"
}
`,
		"calls/calls.go": `package calls

import "api"

type Event = api.Event

type Copied api.Logger
type CopiedWider api.Wider

func Promised(l api.Logger)       { e := &Event{}; l.Info(e); go func() { e.N++ }() } // want Promised:"ownership summary"
func Embedded(l api.Wider)        { e := &Event{}; l.Info(e); go func() { e.N++ }() } // want Embedded:"ownership summary"
func CopyKeeps(l CopiedWider)     { e := &Event{}; l.Info(e); go func() { e.N++ }() } // want CopyKeeps:"ownership summary"
func NotPromised(l api.Logger)    { e := &Event{}; l.Other(e); go func() { e.N++ }() } // want NotPromised:"ownership summary" "SAFE004"
func OtherType(l api.Plain)       { e := &Event{}; l.Info(e); go func() { e.N++ }() }  // want OtherType:"ownership summary" "SAFE004"
func CopyDoesNot(l Copied)        { e := &Event{}; l.Info(e); go func() { e.N++ }() }  // want CopyDoesNot:"ownership summary" "SAFE004"
func TypeParam[L api.Logger](l L) { e := &Event{}; l.Info(e); go func() { e.N++ }() }  // want TypeParam:"ownership summary" "SAFE004"

func Literal(l interface{ api.Logger }) { e := &Event{}; l.Info(e); go func() { e.N++ }() } // want Literal:"ownership summary" "SAFE004"

func Named2(l api.Named) { l.Info(nil) } // want Named2:"ownership summary"
func Keyed(k api.Keyed)               { k.Put("") } // want Keyed:"ownership summary"
func KeyedByEvent(k api.KeyedByEvent) { k.Put(nil) } // want KeyedByEvent:"ownership summary"

func Named(s api.Sink)     { e, to := &Event{}, &Event{}; s.Emit(e, to); go func() { e.N++ }() } // want Named:"ownership summary"
func NotNamed(s api.Sink)  { e, to := &Event{}, &Event{}; s.Emit(e, to); go func() { to.N++ }() } // want NotNamed:"ownership summary" "SAFE004"

// The promise is not about writes.
var changed = &Event{} // want "SAFE006"

func MayWrite(l api.Logger) { l.Info(changed) } // want MayWrite:"ownership summary"
`,
		"other/other.go": `package other

import "api"

type Run struct{ n int }
type Stored struct{ n int; cb func() }

func (r *Run) Info(e *api.Event)    { defer func() { r.n += e.N }() } // want Info:"ownership summary"
func (s *Stored) Info(e *api.Event) { s.cb = func() { s.n += e.N } } // want Info:"ownership summary"
`,
		"impl/impl.go": `package impl

import (
	"api"
	"calls"
	"other"
	"sync"
)

type Event = api.Event

type good struct{}

func (good) Info(e *Event)  { _ = e.N } // want Info:"ownership summary"
func (good) Other(e *Event) { e.N++ } // want Other:"ownership summary"
func (good) Close() error   { return nil } // want Close:"ownership summary"

type keeps struct{}

var kept *Event // want "SAFE006"

func (keeps) Info(e *Event)  { kept = e } // want Info:"ownership summary"
func (keeps) Other(e *Event) {} // want Other:"ownership summary"
func (keeps) Close() error   { return nil } // want Close:"ownership summary"

type writes struct{}

func (writes) Info(e *Event)  { e.M["a"] = 1 } // want Info:"ownership summary"
func (writes) Other(e *Event) {} // want Other:"ownership summary"

type starts struct{}

func (starts) Info(e *Event)  { go func() { _ = e.N }() } // want Info:"ownership summary" "SAFE002"
func (starts) Other(e *Event) {} // want Other:"ownership summary"

type stores struct{ last *Event }

func (s *stores) Info(e *Event)  { s.last = e } // want Info:"ownership summary"
func (s *stores) Other(e *Event) {} // want Other:"ownership summary"

type embedsKeeps struct{ keeps }
type embedsGood struct{ *good }
type embedsPlain struct{ api.Plain }
type embedsLogger struct{ api.Logger }

type returns struct{}

func (returns) Emit(e, to *Event) *Event { return e } // want Emit:"ownership summary"

type returnsTo struct{}

func (returnsTo) Emit(e, to *Event) *Event { return to } // want Emit:"ownership summary"

type look[T any] struct{}

func (look[T]) View(v T) {} // want View:"ownership summary"

type change struct{}

func (change) View(v *Event) { kept = v } // want View:"ownership summary"

func values() {
	calls.Promised(good{})
	calls.Promised(embedsGood{})
	calls.Promised(nil)
	calls.Promised(keeps{})       // want "SAFE011: a value of type keeps becomes api.Logger here, whose method Info is //gosree:noescape, but in \\(impl.keeps\\).Info parameter e may be kept or shared"
	calls.Promised(writes{})
	calls.Promised(starts{})      // want "SAFE011"
	calls.Promised(&stores{})     // want "SAFE011: .*the receiver may be kept" "SAFE011: .*parameter e may be kept in another argument or returned"
	calls.Promised(embedsKeeps{}) // want "SAFE011"
	calls.Named(returns{})        // want "SAFE011"
	calls.Named(returnsTo{})
}

func interfaces(p api.Plain, l api.Logger, w api.Wider, c calls.Copied, i interface {
	Info(*Event)
	Other(*Event)
}) {
	calls.Promised(p) // want "SAFE011: a value of type api.Plain becomes api.Logger here, whose method Info is //gosree:noescape, but api.Plain is not known to keep that promise"
	calls.Promised(i) // want "SAFE011"
	calls.Promised(c) // want "SAFE011"
	calls.Promised(w)
	calls.Promised(embedsPlain{p}) // want "SAFE011"
	calls.Promised(embedsLogger{l})
	calls.CopyDoesNot(l)
	calls.CopyDoesNot(keeps{})
	calls.CopyKeeps(w)
	calls.CopyKeeps(keeps{}) // want "SAFE011"
	calls.Promised(*(*api.Logger)(&p)) // want "SAFE011"
	*(*api.Plain)(&l) = keeps{}        // want "SAFE011"
}

func asserted(x any, l api.Logger) {
	calls.Promised(x.(api.Logger)) // want "SAFE011"
	if w, ok := l.(api.Wider); ok {
		calls.Embedded(w)
	}
	switch v := x.(type) {
	case api.Logger: // want "SAFE011"
		calls.Promised(v)
	case api.Plain:
	}
}

func typeParam[L api.Logger](l L) { calls.Promised(l) } // want "SAFE011"

var global api.Logger = keeps{}                     // want "SAFE011"
var table = map[string]api.Logger{"a": keeps{}}     // want "SAFE011"
var fine = []api.Logger{good{}, embedsLogger{nil}}

func result() api.Logger { return keeps{} } // want "SAFE011"

func generic() {
	var v api.Viewer[*Event] = look[*Event]{}
	v = change{} // want "SAFE011"
	_ = v
}

// Each finding is where the value is converted, so that a hatch there covers it.
func placed(c chan api.Logger, k keeps, p api.Plain) (l api.Logger) {
	l = k // want "SAFE011"
	_ = 1
	var m api.Logger = keeps{} // want "SAFE011"
	_ = 1
	//gosree:unsafe(SAFE011) reviewed
	m = keeps{}
	_ = m
	c <- k                                     // want "SAFE011"
	_ = struct{ l api.Logger }{l: k}           // want "SAFE011"
	_ = struct{ l api.Logger }{k}              // want "SAFE011"
	_ = []*struct{ l api.Logger }{{l: k}}      // want "SAFE011"
	_ = map[string]api.Logger{"": k}           // want "SAFE011"
	_ = append([]api.Logger(nil), good{}, k)   // want "SAFE011"
	func(int, ...api.Logger) {}(1, good{}, k)  // want "SAFE011"
	func() { l = p }()                         // want "SAFE011"
	if l == nil {
		return p // want "SAFE011"
	}
	return
}

// A method may keep what it is given by way of a function literal.
func locked(f func())            { f() }
func three(yield func(int) bool) { _ = yield(1) && yield(2) && yield(3) }

type byDefer struct{ good }
type byHelper struct{ good }
type byRange struct{ good }
type readsIn struct{ good }

func (byDefer) Info(e *Event)  { defer func() { kept = e }() } // want Info:"ownership summary"
func (byHelper) Info(e *Event) { locked(func() { kept = e }) } // want Info:"ownership summary"
func (byRange) Info(e *Event)  { for range three { kept = e } } // want Info:"ownership summary"
func (readsIn) Info(e *Event)  { n := 0; locked(func() { n += e.N }); defer func() { n += e.N }(); _ = n } // want Info:"ownership summary"

// A literal that is only run puts nothing of what it captures together. One that is stored has all of it.
type counts struct {
	good
	mu   sync.Mutex
	n    int
	last *Event
	cb   func()
}

func (c *counts) locked(f func()) { c.mu.Lock(); defer c.mu.Unlock(); f() }

type byRun struct{ counts }
type byStored struct{ counts }
type byResult struct{ counts }
type byPlace struct{ counts }
type byVariable struct{ counts }

func (c *byRun) Info(e *Event)      { c.locked(func() { c.n += e.N }); defer func() { c.n += e.N }() } // want Info:"ownership summary"
func (c *byStored) Info(e *Event)   { f := func() { c.n += e.N }; f(); c.cb = f } // want Info:"ownership summary"
func (c *byResult) Info(e *Event)   { c.last = func() *Event { return e }() } // want Info:"ownership summary"
func (c *byPlace) Info(e *Event)    { p := &c.last; func() { *p = e }() } // want Info:"ownership summary"
func (c *byVariable) Info(e *Event) { var x *Event; func() { x = e }(); c.last = x } // want Info:"ownership summary"

func together() {
	calls.Named2(&byRun{})
	calls.Named2(&byStored{})   // want "SAFE011"
	calls.Named2(&byResult{})   // want "SAFE011"
	calls.Named2(&byPlace{})    // want "SAFE011"
	calls.Named2(&byVariable{}) // want "SAFE011"
	calls.Named2(&other.Run{})
	calls.Named2(&other.Stored{}) // want "SAFE011"
}

func literals() {
	calls.Promised(byDefer{})  // want "SAFE011"
	calls.Promised(byHelper{}) // want "SAFE011"
	calls.Promised(byRange{})  // want "SAFE011"
	calls.Promised(readsIn{})
}

// Where a statement converts one of several values.
func open() (*keeps, error) { return nil, nil }

func several(m map[string]*keeps, c chan *keeps, x any, all []*keeps, seq func(func(*keeps) bool)) (l api.Logger, err error) {
	var ok bool
	//gosree:unsafe(SAFE011) reviewed
	l, err = open()
	_ = 1
	l, err = open() // want "SAFE011"
	_ = 1
	l, ok = m[""] // want "SAFE011"
	_ = 1
	l, ok = <-c // want "SAFE011"
	_ = 1
	l, ok = x.(*keeps) // want "SAFE011"
	_ = ok
	for _, l = range all { // want "SAFE011"
	}
	for _, l = range m { // want "SAFE011"
	}
	for l = range c { // want "SAFE011"
	}
	for l = range seq { // want "SAFE011"
	}
	select {
	case l = <-c: // want "SAFE011"
	case l, ok = <-c: // want "SAFE011"
	}
	func(api.Logger, error) {}(open()) // want "SAFE011"
	return open()                      // want "SAFE011"
}

func inLoopBody(files func(func(*keeps) bool)) (api.Logger, error) {
	for f := range files {
		for range files {
			return f, nil // want "SAFE011"
		}
	}
	for f := range files {
		return f, nil // want "SAFE011"
	}
	return nil, nil
}

func inLoopOfLiteral(files func(func(*keeps) bool)) {
	_ = func() (int, api.Logger) {
		for f := range files {
			return 1, f // want "SAFE011"
		}
		return 0, nil
	}
	for f := range files {
		_ = f
		return
	}
}

func compared(l api.Logger, k *keeps) bool { return l == k }

// T of the method is string here, which is nothing to keep.
type cache[K comparable] struct{ m map[K]int }

func (c cache[K]) Put(k K) { c.m[k]++ } // want Put:"ownership summary"

func instantiated() {
	calls.Keyed(cache[string]{})
	calls.KeyedByEvent(cache[*Event]{}) // want "SAFE011"
}

func hatched() {
	//gosree:unsafe(SAFE011) the history is read only after the server has stopped
	calls.Promised(keeps{})
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "api", "calls", "other", "impl")
}

// TestInterfacePromiseHandedOn: an argument may get to where it is kept by way of a function literal, an interface or
// a literal that calls itself, and a function value that hands out no memory keeps nothing.
func TestInterfacePromiseHandedOn(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"h/h.go": `package h

import "iter"

type Event struct {
	N    int
	M    map[string]int
	Next *Event
}

type R struct {
	N      int
	M      map[string]int
	Ns     []int
	Keys   []string
	Last   *Event
	Events []*Event
	F      func(*Event)
	Cb     func()
	Seq    iter.Seq[string]
	In     Putter
}

func (r *R) Put(e *Event)   { r.Last = e } // want Put:"ownership summary"
func (r *R) Count(e *Event) { r.N += e.N } // want Count:"ownership summary"

type Putter interface{ Put(e *Event) }
type Counter interface{ Count(e *Event) }
type Getter interface{ Get() *Event }

type Holder struct{ X *Event }

func (h *Holder) Get() *Event { return h.X } // want Get:"ownership summary"

var kept *Event // want "SAFE006"

func Run(f func())                          { f() } // want Run:"ownership summary"
func Filled(f func(**Event)) *Event         { var x *Event; f(&x); return x } // want Filled:"ownership summary"
func Shared(f func(**Event))                { var x *Event; f(&x); kept = x } // want Shared:"ownership summary"
func Started(f func(**Event))               { var x *Event; f(&x); go func() { x.N++ }() } // want Started:"ownership summary" "SAFE00[24]"
func Relay(f func(**Event), g func(*Event)) { var x *Event; f(&x); g(x) } // want Relay:"ownership summary"
func Changed(f func(*Event)) *Event         { x := &Event{}; f(x); return x } // want Changed:"ownership summary"
`,
		"a/a.go": `package a

import (
	"cmp"
	"h"
	"iter"
	"maps"
	"slices"
)

type Event = h.Event
type R = h.R

type Logger interface {
	//gosree:noescape e
	Info(e *Event) // want Info:"interface promise"
}

func use(Logger) {}

type outer struct{ *R }

var kept *Event // want "SAFE006"

func filled(f func(**Event)) *Event { var x *Event; f(&x); return x }
func shared(f func(**Event))        { var x *Event; f(&x); kept = x }
func handTo(p h.Putter, e *Event)   { p.Put(e) }
func getFrom(g h.Getter) *Event         { return g.Get() }

func sorted[T cmp.Ordered](seq iter.Seq[T]) []T  { s := slices.Collect(seq); slices.Sort(s); return s }
func same[T cmp.Ordered](seq iter.Seq[T]) iter.Seq[T] { return seq }

type returned struct{ r *R }

func (t returned) Info(e *Event) { r := t.r; r.Last = h.Filled(func(p **Event) { *p = e }) } // want Info:"ownership summary"
type global struct{ r *R }

func (t global) Info(e *Event) { h.Shared(func(p **Event) { *p = e }) } // want Info:"ownership summary"
type deferred struct{ r *R }

func (t deferred) Info(e *Event) { defer h.Shared(func(p **Event) { *p = e }) } // want Info:"ownership summary"
type started struct{ r *R }

func (t started) Info(e *Event) { h.Started(func(p **Event) { *p = e }) } // want Info:"ownership summary"
type second struct{ r *R }

func (t second) Info(e *Event) { r := t.r; h.Relay(func(p **Event) { *p = e }, func(x *Event) { r.Last = x }) } // want Info:"ownership summary"
type linked struct{ r *R }

func (t linked) Info(e *Event) { r := t.r; r.Last = h.Changed(func(x *Event) { x.Next = e }) } // want Info:"ownership summary"
type nested struct{ r *R }

func (t nested) Info(e *Event) { r := t.r; h.Run(func() { r.Last = h.Filled(func(p **Event) { *p = e }) }) } // want Info:"ownership summary"
type later struct{ r *R }

func (t later) Info(e *Event) { var p **Event; h.Shared(func(q **Event) { p = q }); *p = e } // want Info:"ownership summary"
type near struct{ r *R }

func (t near) Info(e *Event) { r := t.r; r.Last = filled(func(p **Event) { *p = e }) } // want Info:"ownership summary"
type nearGlobal struct{ r *R }

func (t nearGlobal) Info(e *Event) { shared(func(p **Event) { *p = e }) } // want Info:"ownership summary"
type put struct{ r *R }

func (t put) Info(e *Event) { r := t.r; h.Putter(r).Put(e) } // want Info:"ownership summary"
type putIn struct{ r *R }

func (t putIn) Info(e *Event) { r := t.r; h.Run(func() { h.Putter(r).Put(e) }) } // want Info:"ownership summary"
type putPart struct{ r *R }

func (t putPart) Info(e *Event) { r := t.r; h.Putter(r).Put(e.Next) } // want Info:"ownership summary"
type got struct{ r *R }

func (t got) Info(e *Event) { r := t.r; r.Last = h.Getter(&h.Holder{X: e}).Get() } // want Info:"ownership summary"
type gotFrom struct{ r *R }

func (t gotFrom) Info(e *Event) { r := t.r; r.Last = getFrom(&h.Holder{X: e}) } // want Info:"ownership summary"
type putBy struct{ r *R }

func (t putBy) Info(e *Event) { r := t.r; handTo(r, e) } // want Info:"ownership summary"
type embedded struct{ r *R }

func (t embedded) Info(e *Event) { r := t.r; h.Putter(outer{r}).Put(e) } // want Info:"ownership summary"
type unknown struct{ r *R }

func (t unknown) Info(e *Event) { r := t.r; r.In.Put(e) } // want Info:"ownership summary"
type walk struct{ r *R }

func (t walk) Info(e *Event) { r := t.r; var walk func(x *Event); walk = func(x *Event) { if x != nil { r.Last = x; walk(x.Next) } }; walk(e) } // want Info:"ownership summary"
type walkCaptured struct{ r *R }

func (t walkCaptured) Info(e *Event) { r := t.r; var walk func(n int); walk = func(n int) { if n == 0 { r.Last = e; return }; walk(n - 1) }; walk(2) } // want Info:"ownership summary"
type walkPlace struct{ r *R }

func (t walkPlace) Info(e *Event) { r := t.r; var walk func(n int, p **Event); walk = func(n int, p **Event) { if n == 0 { *p = e; return }; walk(n-1, p) }; walk(2, &r.Last) } // want Info:"ownership summary"
type walkBoth struct{ r *R }

func (t walkBoth) Info(e *Event) { r := t.r; var odd, even func(x *Event); odd = func(x *Event) { if x != nil { even(x.Next) } }; even = func(x *Event) { r.Last = x; odd(x.Next) }; odd(e) } // want Info:"ownership summary"
type walkVariable struct{ r *R }

func (t walkVariable) Info(e *Event) { r := t.r; var last *Event; var walk func(x *Event); walk = func(x *Event) { if x != nil { last = x; walk(x.Next) } }; walk(e); r.Last = last } // want Info:"ownership summary"
type walkStored struct{ r *R }

func (t walkStored) Info(e *Event) { r := t.r; var walk func(x *Event); walk = func(x *Event) { if x != nil { r.N++; walk(x.Next) } }; r.F = walk; r.Cb = func() { walk(e) } } // want Info:"ownership summary"
type walkStarted struct{ r *R }

func (t walkStarted) Info(e *Event) { r := t.r; var walk func(x *Event); walk = func(x *Event) { if x != nil { r.N++; go walk(x.Next) } }; walk(e) } // want Info:"ownership summary" "SAFE002" "SAFE002"
type walkSwapped struct{ r *R }

func (t walkSwapped) Info(e *Event) { r := t.r; var walk func(a, b *R, x *Event); walk = func(a, b *R, x *Event) { if x != nil { a.Last = x; walk(b, a, x.Next) } }; walk(&R{}, r, e) } // want Info:"ownership summary"
type loopOver struct{ r *R }

func (t loopOver) Info(e *Event) { r := t.r; for range func(y func(*Event) bool) { y(r.Last) } { r.Last = func() *Event { return e }() } } // want Info:"ownership summary"
type givenLast struct{ r *R }

func (t givenLast) Info(e *Event) { r := t.r; func(f func(*Event)) { f(r.Last) }(func(*Event) { r.Last = func() *Event { return e }() }) } // want Info:"ownership summary"
type givenLastBy struct{ r *R }

func (t givenLastBy) Info(e *Event) { r := t.r; g := func(f func(*Event)) { f(r.Last) }; if e.N > 0 { g = func(f func(*Event)) { r.N++; f(r.Last) } }; g(func(*Event) { r.Last = func() *Event { return e }() }) } // want Info:"ownership summary"
type keptKeys struct{ r *R }

func (t keptKeys) Info(e *Event) { r := t.r; r.Events = slices.Collect(maps.Values(map[int]*Event{1: e})) } // want Info:"ownership summary"
type keptSorted struct{ r *R }

func (t keptSorted) Info(e *Event) { r := t.r; r.Events = slices.SortedFunc(slices.Values([]*Event{e}), func(a, b *Event) int { return a.N - b.N }) } // want Info:"ownership summary"
type keptSeq struct{ r *R }

func (t keptSeq) Info(e *Event) { r := t.r; r.Seq = maps.Keys(e.M) } // want Info:"ownership summary"
type keptOwn struct{ r *R }

func (t keptOwn) Info(e *Event) { r := t.r; r.Seq = same(maps.Keys(e.M)) } // want Info:"ownership summary"

type filledCopy struct{ r *R }

func (t filledCopy) Info(e *Event) { r := t.r; r.Last = h.Filled(func(p **Event) { *p = &Event{N: e.N} }) } // want Info:"ownership summary"
type nearCopy struct{ r *R }

func (t nearCopy) Info(e *Event) { r := t.r; r.Last = filled(func(p **Event) { *p = &Event{N: e.N} }) } // want Info:"ownership summary"
type count struct{ r *R }

func (t count) Info(e *Event) { r := t.r; h.Counter(r).Count(e) } // want Info:"ownership summary"
type gotN struct{ r *R }

func (t gotN) Info(e *Event) { r := t.r; r.N += h.Getter(&h.Holder{X: e}).Get().N } // want Info:"ownership summary"
type keys struct{ r *R }

func (t keys) Info(e *Event) { r := t.r; r.Keys = slices.Sorted(maps.Keys(e.M)) } // want Info:"ownership summary"
type values struct{ r *R }

func (t values) Info(e *Event) { r := t.r; r.Ns = slices.Collect(maps.Values(e.M)) } // want Info:"ownership summary"
type byLength struct{ r *R }

func (t byLength) Info(e *Event) { r := t.r; r.Keys = slices.SortedFunc(maps.Keys(e.M), func(a, b string) int { return len(a) - len(b) }) } // want Info:"ownership summary"
type keysInLoop struct{ r *R }

func (t keysInLoop) Info(e *Event) { r := t.r; for _, k := range slices.Sorted(maps.Keys(e.M)) { r.N += e.M[k] } } // want Info:"ownership summary"
type collected struct{ r *R }

func (t collected) Info(e *Event) { r := t.r; r.M = maps.Collect(maps.All(e.M)) } // want Info:"ownership summary"
type ownKeys struct{ r *R }

func (t ownKeys) Info(e *Event) { r := t.r; r.Keys = sorted(maps.Keys(e.M)) } // want Info:"ownership summary"
type walkCount struct{ r *R }

func (t walkCount) Info(e *Event) { r := t.r; var walk func(x *Event); walk = func(x *Event) { if x != nil { r.N += x.N; walk(x.Next) } }; walk(e) } // want Info:"ownership summary"
type walkDepth struct{ r *R }

func (t walkDepth) Info(e *Event) { r := t.r; var depth func(x *Event) int; depth = func(x *Event) int { if x == nil { return 0 }; return 1 + depth(x.Next) }; r.N = depth(e) } // want Info:"ownership summary"
type walkBothCount struct{ r *R }

func (t walkBothCount) Info(e *Event) { r := t.r; var odd, even func(x *Event); odd = func(x *Event) { if x != nil { even(x.Next) } }; even = func(x *Event) { if x != nil { r.N++; odd(x.Next) } }; odd(e) } // want Info:"ownership summary"
type walkWith struct{ r *R }

func (t walkWith) Info(e *Event) { r := t.r; var walk func(q *R, x *Event); walk = func(q *R, x *Event) { if x != nil { q.N++; walk(q, x.Next) } }; walk(r, e) } // want Info:"ownership summary"
type walkInRun struct{ r *R }

func (t walkInRun) Info(e *Event) { r := t.r; var walk func(x *Event); walk = func(x *Event) { if x != nil { r.N++; h.Run(func() { walk(x.Next) }) } }; walk(e) } // want Info:"ownership summary"

func handedOn() {
	use(returned{}) // want "SAFE011"
	use(global{}) // want "SAFE011"
	use(deferred{}) // want "SAFE011"
	use(started{}) // want "SAFE011"
	use(second{}) // want "SAFE011"
	use(linked{}) // want "SAFE011"
	use(nested{}) // want "SAFE011"
	use(later{}) // want "SAFE011"
	use(near{}) // want "SAFE011"
	use(nearGlobal{}) // want "SAFE011"
	use(put{}) // want "SAFE011"
	use(putIn{}) // want "SAFE011"
	use(putPart{}) // want "SAFE011"
	use(got{}) // want "SAFE011"
	use(gotFrom{}) // want "SAFE011"
	use(putBy{}) // want "SAFE011"
	use(embedded{}) // want "SAFE011"
	use(unknown{}) // want "SAFE011"
	use(walk{}) // want "SAFE011"
	use(walkCaptured{}) // want "SAFE011"
	use(walkPlace{}) // want "SAFE011"
	use(walkBoth{}) // want "SAFE011"
	use(walkVariable{}) // want "SAFE011"
	use(walkStored{}) // want "SAFE011"
	use(walkStarted{}) // want "SAFE011"
	use(loopOver{}) // want "SAFE011"
	use(givenLast{}) // want "SAFE011"
	use(givenLastBy{}) // want "SAFE011"
	use(walkSwapped{}) // want "SAFE011"
	use(keptKeys{}) // want "SAFE011"
	use(keptSorted{}) // want "SAFE011"
	use(keptSeq{}) // want "SAFE011"
	use(keptOwn{}) // want "SAFE011"
}

func keptNothing() {
	use(filledCopy{})
	use(nearCopy{})
	use(count{})
	use(gotN{})
	use(keys{})
	use(values{})
	use(byLength{})
	use(keysInLoop{})
	use(collected{})
	use(ownKeys{})
	use(walkCount{})
	use(walkDepth{})
	use(walkBothCount{})
	use(walkWith{})
	use(walkInRun{})
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "h", "a")
}

// TestInterfaceCallJoinsOnlyForPromises: outside of a promise, what a method of a known type joins is left out,
// since most methods copy what they are given. Inside one it is not.
func TestInterfaceCallJoinsOnlyForPromises(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{"a/a.go": `package a

import (
	"bytes"
	"io"
	"strings"
)

type Event struct{ N int }

type R struct{ m map[int]*Event }

func (r *R) Put(e *Event)         { r.m[e.N] = e } // want Put:"ownership summary"
func (r *R) Same(e *Event) *Event { return e } // want Same:"ownership summary"
func (r *R) Count() int           { return len(r.m) } // want Count:"ownership summary"

type Repo interface {
	Put(e *Event)
	Same(e *Event) *Event
	Count() int
}

type outer struct{ *R }

func welcome(e *Event) { e.N++ }
func serve(r Repo)     { r.Count() }

func writeLine(w io.Writer, p []byte) error { _, err := w.Write(p); return err }

func lines(out chan []byte) string {
	var sb strings.Builder
	p := []byte("line")
	_ = writeLine(&sb, p)
	out <- p
	return sb.String()
}

func buffered() string {
	var b bytes.Buffer
	p := []byte("x")
	_, _ = io.Writer(&b).Write(p)
	go func() { p[0] = 'y' }()
	return b.String()
}

type lineSink struct{ b []byte }

func (s *lineSink) Emit(p []byte) { s.b = append(s.b, p...) } // want Emit:"ownership summary"

func emitted(out chan []byte) {
	var s interface{ Emit(p []byte) } = &lineSink{}
	for range 3 {
		p := []byte("line")
		s.Emit(p)
		out <- p
	}
}

func seeded() int {
	var r Repo = &R{m: map[int]*Event{}}
	for i := range 3 {
		e := &Event{N: i}
		r.Put(e)
		go welcome(e)
	}
	return r.Count()
}

func embedded() {
	var r Repo = outer{&R{m: map[int]*Event{}}}
	r.Put(&Event{})
	go serve(r)
}

type Logger interface {
	//gosree:noescape e
	Info(e *Event) // want Info:"interface promise"
}

type puts struct{ r *R }

func (t puts) Info(e *Event) { var r Repo = t.r; r.Put(e) } // want Info:"ownership summary"

type putsEmbedded struct{ r *R }

func (t putsEmbedded) Info(e *Event) { var r Repo = outer{t.r}; r.Put(e) } // want Info:"ownership summary"

func put(r *R, e *Event) { var p Repo = r; p.Put(e) }

type putsByHelper struct{ r *R }

func (t putsByHelper) Info(e *Event) { put(t.r, e) } // want Info:"ownership summary"

type keepsSame struct{ r *R }

func (t keepsSame) Info(e *Event) { var p Repo = &R{}; t.r.m[0] = p.Same(e) } // want Info:"ownership summary"

type counts struct{ r *R }

func (t counts) Info(e *Event) { var p Repo = t.r; e.N = p.Count() } // want Info:"ownership summary"

func use(Logger) {}

func promises() {
	use(puts{})         // want "SAFE011"
	use(putsEmbedded{}) // want "SAFE011"
	use(putsByHelper{}) // want "SAFE011"
	use(keepsSame{})    // want "SAFE011"
	use(counts{})
}
`})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "a")
}

func TestIfaceEffectFactDecode(t *testing.T) {
	var f ownership.IfaceEffectFact
	f.NoEscape = []bool{false, true}
	data, err := f.GobEncode()
	if err != nil {
		t.Fatal(err)
	}
	var got ownership.IfaceEffectFact
	if err := got.GobDecode(data); err != nil || !got.NoEscape[1] || got.NoEscape[0] {
		t.Fatalf("round trip gives %+v, %v", got, err)
	}
	for i := range data {
		if err := new(ownership.IfaceEffectFact).GobDecode(data[:i]); err == nil {
			t.Errorf("decoding the first %d of %d bytes gives no error", i, len(data))
		}
	}
	if err := new(ownership.IfaceEffectFact).GobDecode(append(data, 0)); err == nil {
		t.Error("decoding a trailing byte gives no error")
	}
}
