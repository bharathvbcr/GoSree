package ownership_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

// TestInterfacePromises: a call through an interface type relies on //gosree:noescape and //gosree:readonly, and
// every way into the type is checked (iface.go).
func TestInterfacePromises(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"api/api.go": `package api

type Event struct {
	N int
	M map[string]int
}

type Logger interface {
	//gosree:noescape
	//gosree:readonly
	Info(e *Event) // want Info:"interface promise"
	Other(e *Event)
}

type Sink interface {
	//gosree:noescape e
	Emit(e, to *Event) *Event // want Emit:"interface promise"
}

type Keyed interface {
	//gosree:noescape k
	//gosree:readonly k
	Put(k string) // want Put:"interface promise"
}

type KeyedByEvent interface {
	//gosree:noescape k
	Put(k *Event) // want Put:"interface promise"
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
	//gosree:readonly v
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

func Keyed(k api.Keyed)               { k.Put("") } // want Keyed:"ownership summary"
func KeyedByEvent(k api.KeyedByEvent) { k.Put(nil) } // want KeyedByEvent:"ownership summary"

func Named(s api.Sink)     { e, to := &Event{}, &Event{}; s.Emit(e, to); go func() { e.N++ }() } // want Named:"ownership summary"
func NotNamed(s api.Sink)  { e, to := &Event{}, &Event{}; s.Emit(e, to); go func() { to.N++ }() } // want NotNamed:"ownership summary" "SAFE004"

var fixed = &Event{}
var changed = &Event{} // want "SAFE006"

func Reads(l api.Logger)     { l.Info(fixed) } // want Reads:"ownership summary"
func MayWrite(l api.Logger)  { l.Other(changed) } // want MayWrite:"ownership summary"
`,
		"impl/impl.go": `package impl

import (
	"api"
	"calls"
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

func (change) View(v *Event) { v.N++ } // want View:"ownership summary"

func values() {
	calls.Promised(good{})
	calls.Promised(embedsGood{})
	calls.Promised(nil)
	calls.Promised(keeps{})       // want "SAFE011: a value of type keeps becomes api.Logger here, whose method Info is //gosree:noescape, but in \\(impl.keeps\\).Info parameter e may be kept or shared"
	calls.Promised(writes{})      // want "SAFE011: .* is //gosree:readonly, but in \\(impl.writes\\).Info parameter e may be written"
	calls.Promised(starts{})      // want "SAFE011"
	calls.Promised(&stores{})     // want "SAFE011: .*the receiver may be kept" "SAFE011: .*parameter e may be kept in another argument or returned" "SAFE011: .*the receiver may be written"
	calls.Promised(embedsKeeps{}) // want "SAFE011"
	calls.Named(returns{})        // want "SAFE011"
	calls.Named(returnsTo{})
}

func interfaces(p api.Plain, l api.Logger, w api.Wider, c calls.Copied, i interface {
	Info(*Event)
	Other(*Event)
}) {
	calls.Promised(p) // want "SAFE011: a value of type api.Plain becomes api.Logger here, whose method Info is //gosree:noescape and //gosree:readonly, but api.Plain is not known to keep that promise"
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
var table = map[string]api.Logger{"a": writes{}}    // want "SAFE011"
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
	m = writes{}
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

// A method may write what it is given through a variable that a function literal captured.
func locked(f func())             { f() }
func three(yield func(int) bool)  { _ = yield(1) && yield(2) && yield(3) }
func incr(e *Event)               { func() { e.N++ }() }

type byDefer struct{ good }
type byCall struct{ good }
type byHelper struct{ good }
type byRange struct{ good }
type byPointer struct{ good }
type byOther struct{ good }
type byMethod struct{ good }
type readsIn struct{ good }
type countsIn struct {
	good
	n int
}

func (byDefer) Info(e *Event)   { defer func() { e.N++ }() } // want Info:"ownership summary"
func (byCall) Info(e *Event)    { func() { func() { e.M["a"] = 1 }() }() } // want Info:"ownership summary"
func (byHelper) Info(e *Event)  { locked(func() { e.N++ }) } // want Info:"ownership summary"
func (byRange) Info(e *Event)   { for i := range three { e.N += i } } // want Info:"ownership summary"
func (byPointer) Info(e *Event) { p := &e.N; defer func() { *p = 1 }() } // want Info:"ownership summary"
func (byOther) Info(e *Event)   { incr(e) } // want Info:"ownership summary"
func (byMethod) Info(e *Event)  { f := func(e *Event) { incr(e) }; f(e) } // want Info:"ownership summary"
func (readsIn) Info(e *Event)   { n := 0; locked(func() { n += e.N }); _ = n } // want Info:"ownership summary"
func (c *countsIn) Info(e *Event) { func() { c.n++ }() } // want Info:"ownership summary"

func literals() {
	calls.Promised(byDefer{})   // want "SAFE011: .*parameter e may be written"
	calls.Promised(byCall{})    // want "SAFE011"
	calls.Promised(byHelper{})  // want "SAFE011"
	calls.Promised(byRange{})   // want "SAFE011"
	calls.Promised(byPointer{}) // want "SAFE011"
	calls.Promised(byOther{})   // want "SAFE011"
	calls.Promised(byMethod{})  // want "SAFE011"
	calls.Promised(readsIn{})
	calls.Promised(&countsIn{}) // want "SAFE011: .*the receiver may be written"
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
	analysistest.Run(t, dir, ownership.Analyzer, "api", "calls", "impl")
}

func TestIfaceEffectFactDecode(t *testing.T) {
	var f ownership.IfaceEffectFact
	f.NoEscape, f.ReadOnly = []bool{false, true}, []bool{true, false}
	data, err := f.GobEncode()
	if err != nil {
		t.Fatal(err)
	}
	var got ownership.IfaceEffectFact
	if err := got.GobDecode(data); err != nil || !got.NoEscape[1] || got.NoEscape[0] || !got.ReadOnly[0] || got.ReadOnly[1] {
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
