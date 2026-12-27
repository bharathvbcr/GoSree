package ownership_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

// lazyLib has errors whose methods write to them. No other package can name the types.
const lazyLib = `package lazy

import (
	"context"
	"fmt"
	"log/slog"
)

type text struct{ s string }

func (e *text) Error() string { if e.s == "" { e.s = "x" }; return e.s }

type unwraps struct{ n int }

func (e *unwraps) Error() string { return "" }
func (e *unwraps) Unwrap() error { e.n++; return nil }

type counter struct{ n int }

func (c *counter) Is(error) bool               { c.n++; return false }
func (c *counter) As(any) bool                 { c.n++; return false }
func (c *counter) Format(f fmt.State, _ rune)  { c.n++ }
func (c *counter) LogValue() slog.Value        { c.n++; return slog.Value{} }

type promoted struct{ *counter }

func (promoted) Error() string { return "" }

type wraps struct{ err error }

func (w *wraps) Error() string { return "a: " + w.err.Error() }

type ctx struct{ context.Context; n int }

func (c *ctx) Err() error { c.n++; return nil }

type Server struct {
	err, unwraps, counts, wraps error
	ctx context.Context
	n   int
}

//gosree:frozen
func New() *Server {
	return &Server{err: &text{}, unwraps: &unwraps{}, counts: promoted{&counter{}}, wraps: &wraps{&text{}}, ctx: &ctx{Context: context.Background()}, n: 1}
}

func (s *Server) Err() error           { return s.err }
func (s *Server) Unwraps() error       { return s.unwraps }
func (s *Server) Counts() error        { return s.counts }
func (s *Server) Wraps() error         { return s.wraps }
func (s *Server) Ctx() context.Context { return s.ctx }
func (s *Server) N() int               { return s.n }
`

// frozenPair is a program in which a goroutine calls read of a frozen value while its function runs body. body has the
// want comment if it is not one SAFE003.
type frozenPair struct{ make, read, body string }

func frozenPairs(pkg, imports, lib string, racy, clean []frozenPair) string {
	src := "package " + pkg + "\n\nimport (\n\t\"sync\"\n" + imports + ")\n\n" + lib
	for i, list := range [][]frozenPair{racy, clean} {
		for j, p := range list {
			want := ` // want "SAFE003"`
			if i == 1 || strings.Contains(p.body, "// want") {
				want = ""
			}
			src += fmt.Sprintf("func F%d_%d() {\n\tvar wg sync.WaitGroup\n\t%s\n\twg.Go(func() { %s })\n\t%s%s\n\twg.Wait()\n}\n\n", i, j, p.make, p.read, p.body, want)
		}
	}
	return src
}

// TestFrozenErrorMethodWrites: a method of an error of a frozen value may write to the error, also when a function of the
// standard library calls it. The race detector convicts each program of the first list but that of log, where the pools
// of the library hide it.
func TestFrozenErrorMethodWrites(t *testing.T) {
	const pool = `package pool

import "lazy"

//gosree:frozen
func New() *lazy.Server { return lazy.New() }
`
	// It does not know the package of the errors.
	const log = `package log2

import "fmt"

type Holder struct{ Err error }

func (h *Holder) Text() string { return h.Err.Error() }
func (h *Holder) Has() bool    { return h.Err != nil }

func Text(e error) string  { return fmt.Sprint("a", e) }
func Texts(e ...any) string { return fmt.Sprint(e...) }
func Is(e error) bool      { return e == nil }
func Do(f func() error) string { if err := f(); err != nil { return err.Error() }; return "" }
`
	twice := func(call string) frozenPair { return frozenPair{"s := pool.New()", call, call} }
	main := frozenPairs("main", "\t\"errors\"\n\t\"log2\"\n\t\"os\"\n\t\"fmt\"\n\t\"log\"\n\t\"log/slog\"\n\t\"io\"\n\t\"pool\"\n", "var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))\nvar _ = os.IsNotExist\n\nfunc text[T error](e T) string { return e.Error() }\n\n", []frozenPair{
		twice(`_ = s.Err().Error()`),
		twice(`fmt.Fprintln(io.Discard, s.Err())`),
		twice(`_ = fmt.Errorf("a: %w", s.Err())`),
		twice(`log.New(io.Discard, "", 0).Print(s.Err())`),
		twice(`quiet.Info("a", "err", s.Err())`),
		twice(`_ = s.Wraps().Error()`),
		twice(`_ = errors.Unwrap(s.Unwraps())`),
		twice(`_ = errors.Is(s.Unwraps(), io.EOF)`),
		twice(`_ = errors.Is(s.Counts(), io.EOF)`),
		twice(`var e interface{ Code() }; _ = errors.As(s.Counts(), &e)`),
		twice(`fmt.Fprint(io.Discard, s.Counts())`),
		twice(`quiet.Info("a", "err", s.Counts())`),
		twice(`_ = s.Ctx().Err()`),
		twice(`_ = log2.Do(s.Err)`),
		twice(`f := s.Err().Error; _ = f()`),
		twice(`func() { defer s.Err().Error() }()`),
		twice(`e := s.Err(); func() { _ = e.Error() }()`),
		twice(`_ = errors.Join(s.Err()).Error()`),
		twice(`_ = text(s.Err())`),
	}, []frozenPair{
		twice(`_ = s.N()`),
		twice(`_ = s.Err() == nil`),
		twice(`_ = log2.Is(s.Err())`),
		twice(`_ = (&log2.Holder{Err: s.Err()}).Has()`),
		// Known misses: package log2 calls the method, and does not know that it writes.
		twice(`_ = log2.Text(s.Err())`),
		twice(`_ = log2.Texts(1, s.Err())`),
		twice(`_ = log2.Do(func() error { return s.Err() })`),
		twice(`_ = (&log2.Holder{Err: s.Err()}).Text()`),
	})
	runNoFacts(t, map[string]string{"lazy/lazy.go": lazyLib, "log2/log2.go": log, "pool/pool.go": pool, "main/main.go": main + "func main() {}\n"}, "main")
}

// TestFrozenErrorMethodsRead: the methods of these errors only read, so the frozen values that hold them are read by
// everybody.
func TestFrozenErrorMethodsRead(t *testing.T) {
	const pool = `package pool

import (
	"errors"
	"fmt"
	"strings"
)

type parse struct {
	file string
	line int
	why  []string
}

func (e *parse) Error() string { return fmt.Sprintf("%s:%d: %s", e.file, e.line, strings.Join(e.why, "; ")) }

type wrapped struct {
	op  string
	err error
}

func (e *wrapped) Error() string        { return e.op + ": " + e.err.Error() }
func (e *wrapped) Unwrap() error        { return e.err }
func (e *wrapped) Is(target error) bool { return target == ErrBad }

type list []error

func (l list) Error() string {
	var b strings.Builder
	for _, e := range l { b.WriteString(e.Error()) }
	return b.String()
}
func (l list) Unwrap() []error { return l }

var ErrBad = errors.New("bad")

type Server struct{ err error }

//gosree:frozen
func New() *Server {
	return &Server{list{&wrapped{"a", &parse{file: "f"}}, ErrBad, fmt.Errorf("x: %w", ErrBad)}}
}

func (s *Server) Err() error { return s.err }
`
	twice := func(call string) frozenPair { return frozenPair{"s := pool.New()", call, call} }
	main := frozenPairs("main", "\t\"errors\"\n\t\"fmt\"\n\t\"log/slog\"\n\t\"pool\"\n", "", nil, []frozenPair{
		twice(`_ = s.Err().Error()`),
		twice(`fmt.Println(s.Err())`),
		twice(`slog.Info("a", "err", s.Err())`),
		twice(`_ = errors.Is(s.Err(), pool.ErrBad)`),
		twice(`_ = fmt.Errorf("a: %w", s.Err())`),
	})
	runNoFacts(t, map[string]string{"pool/pool.go": pool, "main/main.go": main + "func main() {}\n"}, "main")
}

// TestFrozenFromGetter: a frozen value that comes out of a function value which a function of the package returned.
// The race detector convicts each program of the first list.
func TestFrozenFromGetter(t *testing.T) {
	const lib = `type Item struct{ n int }
type C struct { v int; it *Item; err error }
type E struct{ n int }

func (*E) Error() string { return "" }

//gosree:frozen
func New() *C { return &C{it: &Item{}, err: &E{}} }

func getter(c *C) func() *C              { return func() *C { return c } }
func pair(c *C) func() (*C, int)         { return func() (*C, int) { return c, 1 } }
func item(c *C) func() *Item             { return func() *Item { return c.it } }
func fail(c *C) func() error             { return func() error { return c.err } }
func (c *C) self() func() *C             { return func() *C { return c } }

`
	const read = `println(d.v, d.it.n, d.err.(*E).n)`
	runNoFacts(t, map[string]string{"main/main.go": frozenPairs("main", "", lib, []frozenPair{
		{`d := New(); w := getter(d)`, read, `w().v = 7`},
		{`d := New(); w := d.self()`, read, `w().v = 7`},
		{`d := New()`, read, `getter(d)().v = 7`},
		{`d := New(); w := getter(d)`, read, `w().it.n = 7`},
		{`d := New(); w := item(d)`, read, `w().n = 7`},
		{`d := New(); w := pair(d)`, read, `c, _ := w(); c.v = 7`},
		{`d := New(); w := fail(d)`, read, `w().(*E).n = 7`},
		{`d := New(); w := getter(d)`, `w().v = 7`, `println(d.v)`},
	}, []frozenPair{
		{`d := New(); w := getter(d)`, read, `println(w().v)`},
		{`d := New(); w := item(d)`, read, `println(w().n)`},
		{`d := New(); w := pair(d)`, read, `c, _ := w(); println(c.v)`},
	}) + "func main() {}\n"}, "main")
}

// noFacts does not ask for a want comment for each fact.
type noFacts struct{ *testing.T }

func (t noFacts) Errorf(format string, args ...any) {
	if s := fmt.Sprintf(format, args...); !strings.Contains(s, "unexpected fact") {
		t.T.Helper()
		t.T.Error(s)
	}
}

func runNoFacts(t *testing.T, files map[string]string, pkg string) {
	t.Helper()
	dir, cleanup, err := analysistest.WriteFiles(files)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(noFacts{t}, dir, ownership.Analyzer, pkg)
}

const sharedLib = `type E struct{ N int }

func (*E) Error() string { return "" }

type S struct {
	name string
	m    *sync.Map
	p    *atomic.Pointer[E]
	v    *atomic.Value
	c    chan *E
	err  error
	errs []error
}

func (s *S) Read() (n int) {
	if s.m != nil { for _, v := range s.m.Range { n += v.(*E).N } }
	if s.p != nil { n += s.p.Load().N }
	if s.v != nil { n += s.v.Load().(*E).N }
	if e, ok := s.err.(*E); ok { n += e.N }
	for _, e := range s.errs { n += e.(*E).N }
	return n
}

func Map() *sync.Map              { m := &sync.Map{}; m.Store("a", &E{}); return m }
func Pointer() *atomic.Pointer[E] { p := &atomic.Pointer[E]{}; p.Store(&E{}); return p }
func Value() *atomic.Value        { v := &atomic.Value{}; v.Store(&E{}); return v }
func Bump(m *sync.Map)            { v, _ := m.Load("a"); v.(*E).N++ } // want "SAFE005"
func Inc(e error)                 { e.(*E).N++ }

var All = Map()
var Last error // want "SAFE006"
var Bad error = &E{}
var Out = make(chan error, 99)
var errPlain = errors.New("x")

func Shared() error    { return Bad }
func fresh() error     { return &E{} }
func noted() error     { e := &E{}; Last = e; return e }
func wrap(e error) error { return fmt.Errorf("a: %w", e) }

//gosree:frozen
func WithMap(m *sync.Map) *S { return &S{m: m} }

//gosree:frozen
func WithPointer(p *atomic.Pointer[E]) *S { return &S{p: p} }

//gosree:frozen
func WithValue(v *atomic.Value) *S { return &S{v: v} }

//gosree:frozen
func WithChan(c chan *E) *S { return &S{c: c} }

//gosree:frozen
func WithErr(err error) *S { return &S{err: err} }

//gosree:frozen
func WithErrs(err error) *S { return &S{errs: []error{err}} }

//gosree:frozen
func WithSet(err error) *S { s := &S{}; s.set(err); return s }

func (s *S) set(err error) { s.err = err }

//gosree:frozen
func WithAll() *S { return &S{m: All} }

//gosree:frozen
func WithBad() *S { return &S{err: Bad} }

//gosree:frozen
func WithShared() *S { return &S{err: Shared()} }

//gosree:frozen
func WithNoted() *S { return &S{err: noted()} }

//gosree:frozen
func Keeps() *S { s := &S{err: &E{}}; Last = s.err; return s }

//gosree:frozen
func Sends() *S { s := &S{err: &E{}}; Out <- s.err; return s }

//gosree:frozen
func Starts() *S { s := &S{err: &E{}}; go Inc(s.err); return s }

//gosree:frozen
func StartsLiteral() *S { s := &S{err: &E{}}; e := s.err; go func() { Inc(e) }(); return s }

//gosree:frozen
func Queued() *S { s := &S{err: &E{}, c: make(chan *E, 1)}; s.c <- s.err.(*E); return s } // want "SAFE002"

func (s *S) take() { (<-s.c).N++ }

//gosree:frozen
func Both() (*S, error) { e := &E{}; return &S{err: e}, e }

//gosree:frozen
func Alone(bad bool) *S {
	s := &S{name: "a", m: Map(), p: Pointer(), v: Value(), c: make(chan *E, 1), err: fresh(), errs: []error{&E{}}}
	s.m.Store("b", &E{})
	if bad { s.errs = append(s.errs, fresh()) }
	return s
}

//gosree:frozen
func Plain() *S {
	s := &S{err: errPlain, m: &sync.Map{}}
	if _, err := os.Open("/none"); err != nil { s.err = wrap(errPlain) }
	if s.err == nil { s.err = io.EOF }
	return s
}

//gosree:frozen
func Checked(bad bool) (*S, error) {
	if bad { return nil, Bad }
	m, err := opened()
	if err != nil { return nil, err }
	return &S{m: m, err: wrap(fresh())}, nil
}

func opened() (*sync.Map, error) { if All == nil { return nil, Bad }; return Map(), nil }

func (s *S) Err() error   { return s.err }
func (s *S) Chan() chan *E { return s.c }

`

// TestFrozenGivenAway: an error or a container of a frozen value that somebody else has too. The race detector convicts
// each program of the first list.
func TestFrozenGivenAway(t *testing.T) {
	libImports := "\t\"errors\"\n\t\"fmt\"\n\t\"io\"\n\t\"os\"\n\t\"sync/atomic\"\n"
	const read = `_ = s.Read()`
	racy := []frozenPair{
		{`m := lib.Map(); s := lib.WithMap(m)`, read, `lib.Bump(m); _ = s.Err()`},
		{`var m sync.Map; m.Store("a", &lib.E{}); s := lib.WithMap(&m)`, read, `lib.Bump(&m); _ = s.Err()`},
		{`p := lib.Pointer(); s := lib.WithPointer(p)`, read, `p.Load().N++; _ = s.Err() // want "SAFE003" "SAFE005"`},
		{`v := lib.Value(); s := lib.WithValue(v)`, read, `v.Load().(*lib.E).N++; _ = s.Err() // want "SAFE003" "SAFE005"`},
		{`e := &lib.E{}; s := lib.WithErr(e)`, read, `lib.Inc(e); _ = s.Err()`},
		{`e := &lib.E{}; s := lib.WithSet(e)`, read, `lib.Inc(e); _ = s.Err()`},
		{`e := &lib.E{}; s := lib.WithErrs(e)`, read, `lib.Inc(e); _ = s.Err()`},
		{`s := lib.WithAll()`, read, `lib.Bump(lib.All); _ = s.Err()`},
		{`s := lib.WithBad()`, read, `lib.Inc(lib.Bad); _ = s.Err()`},
		{`s := lib.WithShared()`, read, `lib.Inc(lib.Shared()); _ = s.Err()`},
		{`s := lib.WithNoted()`, read, `lib.Inc(lib.Last); _ = s.Err()`},
		{`s := lib.Keeps()`, read, `lib.Inc(lib.Last); _ = s.Err()`},
		{`s := lib.Sends()`, read, `lib.Inc(<-lib.Out); _ = s.Err()`},
		{`s := lib.Starts()`, read, `_ = s.Read()`},
		{`s := lib.StartsLiteral()`, read, `_ = s.Read()`},
	}
	clean := []frozenPair{
		{`s := lib.Alone(true)`, read, read},
		{`s := lib.Alone(true)`, `_ = s.Err().Error()`, `s.Chan() <- &lib.E{}; _ = s.Read()`},
		{`s, _ := lib.Checked(false)`, read, read},
		{`s := lib.Plain()`, read, `println(s.Err().Error())`},
		// Known miss: the constructor returns the error too, as one that reports it does.
		{`s, e := lib.Both()`, read, `lib.Inc(e); _ = s.Err()`},
	}
	local := func(l []frozenPair) (out []frozenPair) {
		for _, p := range l {
			out = append(out, frozenPair{strings.ReplaceAll(p.make, "lib.", ""), strings.ReplaceAll(p.read, "lib.", ""), strings.ReplaceAll(p.body, "lib.", "")})
		}
		return out
	}
	// A value that is frozen where it is used.
	racyLocal := append(local(racy), []frozenPair{
		{"e := &E{}; c := &S{err: e}\n\t//gosree:frozen\n\ts := c", read, `Inc(e); _ = s.Err() // want "SAFE003" "SAFE003"`},
		{"e := &E{}; c := &S{}; c.err = e\n\t//gosree:frozen\n\ts := c", read, `e.N++; _ = s.Err() // want "SAFE003" "SAFE003" "SAFE005"`},
		{"c := &S{err: Shared()}\n\t//gosree:frozen\n\ts := c", read, `Inc(Bad); _ = s.Err()`},
		{"c := made()\n\t//gosree:frozen\n\ts := c", read, `Inc(Last); _ = s.Err()`},
	}...)
	cleanLocal := append(local(clean), []frozenPair{
		{"m := Map(); c := &S{m: m}\n\t//gosree:frozen\n\ts := c", read, read},
		{"e := &E{}; e.N = 3; c := &S{err: e}\n\t//gosree:frozen\n\ts := c", read, `println(e.N, s.name)`},
		{"c := &S{err: fresh()}\n\t//gosree:frozen\n\ts := c", read, read},
		// Known misses: what is read out of a map by another name, or out of a channel.
		{"m := Map(); c := &S{m: m}\n\t//gosree:frozen\n\ts := c", read, `Bump(m); _ = s.Err()`},
		{`s := Queued()`, `s.take()`, read},
	}...)
	made := "func made() *S { s := &S{err: &E{}}; Last = s.err; return s }\n\n"
	runNoFacts(t, map[string]string{
		"lib/lib.go":   "package lib\n\nimport (\n\t\"sync\"\n" + libImports + ")\n\n" + sharedLib,
		"main/main.go": frozenPairs("main", "\t\"lib\"\n", "", racy, clean) + "func main() {}\n",
	}, "main")
	runNoFacts(t, map[string]string{"one/one.go": frozenPairs("one", libImports, sharedLib+made, racyLocal, cleanLocal)}, "one")
}

// TestFrozenChannelAndCond: who receives something from a channel of a frozen value has it alone, so a write to it is a race only
// if somebody else kept it, which is not seen. The Locker of a sync.Cond is not followed: s.Cond() is a known miss.
func TestFrozenChannelAndCond(t *testing.T) {
	const lib = `package lib

import "sync"

type E struct{ N int }
type mu struct{ n int }

func (m *mu) Lock()   {}
func (m *mu) Unlock() {}

type S struct {
	c    *sync.Cond
	ch   chan *E
	done chan struct{}
}

//gosree:frozen
func New() *S {
	s := &S{c: sync.NewCond(&mu{}), ch: make(chan *E, 9), done: make(chan struct{})}
	s.ch <- &E{}
	return s
}

func (s *S) Cond()      { s.c.L.(*mu).n++ }
func (s *S) Receive()   { e := <-s.ch; s.ch <- e; e.N++ }
func (s *S) ReceiveOK() { if e, ok := <-s.ch; ok { e.N++ } }
func (s *S) Select()    { select { case e := <-s.ch: e.N++; case <-s.done: } }
func (s *S) Range()     { for e := range s.ch { e.N++ } }

func (s *S) Signal() { s.c.L.Lock(); s.c.Signal(); s.c.L.Unlock() }
func (s *S) Read() (n int) { select { case e := <-s.ch: n = e.N; case <-s.done: default: }; return n }
func (s *S) Send()   { select { case s.ch <- &E{}: default: } }
func (s *S) Len() int { return len(s.ch) }
`
	twice := func(call string) frozenPair { return frozenPair{"s := lib.New()", call, call} }
	runNoFacts(t, map[string]string{"lib/lib.go": lib, "main/main.go": frozenPairs("main", "\t\"lib\"\n", "", nil, []frozenPair{
		twice("s.Cond()"), twice("s.Receive()"), twice("s.ReceiveOK()"), twice("s.Select()"), twice("s.Range()"),
		twice("s.Signal()"), twice("_ = s.Read()"), twice("s.Send()"), twice("_ = s.Len()"),
	}) + "func main() {}\n"}, "main")
}

func TestErrorsFactGobRoundTrip(t *testing.T) {
	want := ownership.ErrorsFact{Methods: []string{"Error", "Unwrap"}}
	data, err := want.GobEncode()
	if err != nil {
		t.Fatal(err)
	}
	var got ownership.ErrorsFact
	if err := got.GobDecode(data); err != nil || fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("round trip got %v, %v, want %v", got, err, want)
	}
	for _, bad := range []string{"", " ", "Error ", "Error  Unwrap", "\nError"} {
		if err := new(ownership.ErrorsFact).GobDecode([]byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
