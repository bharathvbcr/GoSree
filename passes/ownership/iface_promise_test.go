package ownership_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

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
