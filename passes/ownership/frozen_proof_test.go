package ownership_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

// The tests here are for the second question about a frozen constructor (aloneproof.go). In each, the clean constructors were
// reported before there was that question, and the racy ones are the closest that share something. The race detector convicts
// each of those (runCtors).

// proofLib has a parser that keeps errors, in all ways that let somebody else have them too.
const proofLib = `type parser struct {
	n    int
	err  error
	errs []error
	x    *E
	v    any
	cb   func(error)
}

func (p *parser) fail()             { p.err = &E{p.n}; p.errs = append(p.errs, &E{1}) }
func (p *parser) set(e error)       { p.err = e }
func (p *parser) add(e error)       { p.errs = append(p.errs, e) }
func (p *parser) first() error      { if len(p.errs) > 0 { return p.errs[0] }; return p.err }
func (p *parser) failAndSay()       { e := &E{}; p.err = e; Last = e }
func (p *parser) failAndRet() error { e := &E{}; p.err = e; return e }
func (p *parser) failAndPass() error { return p.failAndRet() }
func (p *parser) failAndKeep()      { e := p.failAndRet(); Last = e }
func (p *parser) failAndDefer()     { e := p.failAndPass(); defer func() { Last = e }() }
func (p *parser) failFor(f func(error)) { e := &E{}; p.err = e; f(e) }
func (p *parser) failOut(o *error)  { p.err = &E{}; *o = p.err }
func (p *parser) failFrom(q *parser) { p.err = &E{}; q.err = p.err }
func (p *parser) failBack()         { p.err = &E{}; p.cb(p.err) }
func (p *parser) failLater() (e error) { defer func() { Last = e }(); p.err = &E{}; return p.err }
func (t *T) add2(p *parser, e error) { p.err = e }
func swapped(n int, a, b error) error { if n > 0 { return swapped(n-1, b, a) }; return a }
func turn(n int, e error) error { if n > 0 { return turn2(n-1, e) }; return e }
func turn2(n int, e error) error { if n > 0 { return turn(n-1, e) }; return e }

var p2 = &T{}

func (p *parser) failGlobal()       { p.err = Def; Last = Def }

`

// TestFrozenHolder: what a constructor puts in its value may come from another variable of it that methods fill.
func TestFrozenHolder(t *testing.T) {
	runCtors(t, proofLib, []string{
		`p := &parser{}; p.failAndSay(); t.err = p.err`,
		`p := &parser{}; Last = p.failAndRet(); t.err = p.err`,
		`p := &parser{}; Last = p.failAndPass(); t.err = p.err`,
		`p := &parser{}; p.failAndKeep(); t.err = p.err`,
		`p := &parser{}; p.failAndDefer(); t.err = p.err`,
		`p := &parser{}; p.failFor(func(e error) { Last = e }); t.err = p.err`,
		`p := &parser{}; p.failOut(&Last); t.err = p.err`,
		`p := &parser{}; var o error; p.failOut(&o); Last = o; t.err = p.err`,
		`p, q := &parser{}, &parser{}; p.failFrom(q); Last = q.err; t.err = p.err`,
		`p := &parser{cb: func(e error) { Last = e }}; p.failBack(); t.err = p.err`,
		`p := &parser{}; p.failLater(); t.err = p.err`,
		`p := &parser{}; p.failGlobal(); t.err = p.err`,
		`p := &parser{}; p.fail(); p.err = e; t.err = p.err`,
		`p := &parser{}; p.fail(); p.set(e); t.err = p.err`,
		`p := &parser{}; p.add(e); p.fail(); t.err = p.first()`,
		`p := &parser{}; p.fail(); Last = p.err; t.err = p.err`,
		`p := &parser{}; p.fail(); Last = p.first(); t.err = p.errs[0]`,
		`p := &parser{}; p.fail(); q := p; q.err = e; t.err = p.err`,
		`p := &parser{}; p.fail(); q := *p; Last = q.err; t.err = p.err`,
		`p := &parser{}; p.fail(); f := p.set; f(e); t.err = p.err`,
		`p := &parser{v: e}; p.fail(); t.err, _ = p.v.(error)`,
		`p := &parser{x: e.(*E)}; p.fail(); t.x = p.x`,
		`p := &parser{}; f := t.add2; f(p, e); t.err = p.err`,
		`t.err = swapped(1, &E{}, e)`,
		`t.err = turn(1, e)`,
		`p := &parser{}; for i := range n { if i > 0 { t.err = p.err }; p.err = e }`,
		`l := []*parser{{}, {err: e}}; l[0].fail(); for _, p := range l { t.err = p.err }`,
	}, []string{
		`p := &parser{}; p.fail(); t.err = p.err`,
		`p := &parser{}; _ = p.failAndRet(); t.err = p.err`,
		`p := &parser{}; p.fail(); q := *p; t.err = q.err`,
		`p := &parser{}; f := t.add2; f(p, &E{}); t.err = p.err`,
		`f := p2.add2; f(&parser{}, e); t.err = swapped(1, &E{}, &E{})`,
		`t.err = turn(1, &E{})`,
		`p := &parser{}; p.fail(); for _, x := range p.errs { t.c <- x }`,
		`p := &parser{cb: func(error) {}}; p.fail(); p.failBack(); t.err = p.err`,
		`p := &parser{}; var o error; p.failOut(&o); t.err = o`,
	}, nil)
}

// TestFrozenDeferred: a deferred literal may set what is returned.
func TestFrozenDeferred(t *testing.T) {
	runCtors(t, proofLib+`
func named(n int) (x int, err error) { defer func() { if n > 1 { err = &E{n} } }(); return n, nil }
func namedWraps(n int) (err error) { defer func() { if err != nil { err = fmt.Errorf("a: %w", err) } }(); return &E{n} }
func namedGiven(n int, e error) (x int, err error) { defer func() { if n > 1 { err = e } }(); return n, nil }
func namedSays(n int) (x int, err error) { defer func() { Last = err }(); return n, &E{n} }
func namedSaysNew(n int) (err error) { defer func() { err = &E{n}; Last = err }(); return nil }
func namedTwice(n int) (a, b error) { defer func() { b = a }(); return &E{n}, nil }
func namedOther(n int) (a, b error) { defer func() { b = &E{n} }(); return &E{n}, nil }
func recovered(e error) (err error) { defer func() { if r := recover(); r != nil { err = r.(error) } }(); panic(e) }
func recoveredText(e error) (err error) { defer func() { if r := recover(); r != nil { err = fmt.Errorf("a: %v", r) } }(); panic(e) }
func recoveredWraps(e error) (err error) { defer func() { if r := recover(); r != nil { err = &many{[]error{r.(error)}} } }(); panic(e) }
`, []string{
		`_, t.err = namedGiven(n, e)`,
		`_, t.err = namedSays(n)`,
		`t.err = namedSaysNew(n)`,
		`t.err, Last = namedTwice(n)`,
		`Last, t.err = namedTwice(n)`,
		`t.err = recovered(e)`,
		`t.err = recoveredWraps(e)`,
		`func() { defer func() { t.err = e }() }()`,
		`p := &parser{}; func() { defer p.failAndSay() }(); t.err = p.err`,
	}, []string{
		`_, t.err = named(n)`,
		`t.err = namedWraps(n)`,
		`_, t.err = namedOther(n)`,
		`t.err = recoveredText(e)`,
		`p := &parser{}; func() { defer p.fail() }(); t.err = p.err`,
	}, []string{
		// A recovered value may be anything.
		`t.err = recovered(&E{})`,
	})
}

// TestFrozenLiterals: a literal of the constructor may fill a variable, also if it calls itself, and a function on a list of
// the standard library may call it.
func TestFrozenLiterals(t *testing.T) {
	runCtors(t, proofLib+`
type list []error

func (p *parser) walk(f fs.WalkDirFunc) { p.err = filepath.WalkDir("/", f) }
func apply(fs []func(*parser), p *parser) { for _, f := range fs { f(p) } }
`, []string{
		`var err error; f := func(x error) { err = x }; f(&E{}); f(e); t.err = err`,
		`var err error; f := func() { err = &E{} }; f(); g := func() { Last = err }; g(); t.err = err`,
		`var err error; var f func(int); f = func(n int) { if n > 0 { f(n-1); return }; err = e }; f(n); t.err = err`,
		`var err error; var f func(int) error; f = func(n int) error { if n > 0 { return f(n-1) }; err = &E{}; return err }; Last = f(n); t.err = err`,
		`var f func(int) error; f = func(n int) error { if n > 0 { return f(n-1) }; return e }; t.err = f(n)`,
		`var f func(int) error; f = func(n int) error { if n > 0 { return f(n-1) }; x := &E{}; Last = x; return x }; t.err = f(n)`,
		`var err error; new(sync.Once).Do(func() { err = e }); t.err = err`,
		`var err error; new(sync.Once).Do(func() { err = &E{}; Last = err }); t.err = err`,
		`l := []error{e, &E{}}; sort.Slice(l, func(i, j int) bool { return false }); t.err = l[0]`,
		`l := []error{&E{}, &E{}}; sort.Slice(l, func(i, j int) bool { Last = l[0]; return false }); t.err = l[0]`,
		`p := &parser{}; sort.Slice([]int{1, 2}, func(i, j int) bool { p.failAndSay(); return false }); t.err = p.err`,
		`p := &parser{}; p.walk(func(string, fs.DirEntry, error) error { return e }); t.err = p.err`,
		`p := &parser{}; p.walk(func(string, fs.DirEntry, error) error { x := &E{}; Last = x; return x }); t.err = p.err`,
		`var err error; _ = filepath.WalkDir("/", func(string, fs.DirEntry, error) error { err = e; return io.EOF }); t.err = err`,
		`a, b := error(&E{}), error(&E{}); func() { a, b = b, a }(); Last = a; t.err = a`,
	}, []string{
		`var err error; f := func(x error) { err = x }; f(&E{}); f(errors.New("a")); t.err = err`,
		`var f func(int) error; f = func(n int) error { if n > 0 { return f(n-1) }; return &E{} }; t.err = f(n)`,
		`var err error; new(sync.Once).Do(func() { err = &E{} }); t.err = err`,
		`p := &parser{}; sort.Slice([]int{1, 2}, func(i, j int) bool { p.fail(); return false }); t.err = p.err`,
		`var err error; _ = filepath.WalkDir("/", func(string, fs.DirEntry, error) error { err = &E{}; return io.EOF }); t.err = err`,
		`var err error; var f func(int); f = func(n int) { if n > 0 { f(n-1); return }; err = &E{} }; f(n); t.err = err`,
		`p := &parser{}; apply([]func(*parser){func(p *parser) { p.fail() }}, p); t.err = p.err`,
	}, nil)
}

// TestFrozenProofRecursion: functions that call each other may fill a variable. What one of them does counts for all, also
// where that is found late.
func TestFrozenProofRecursion(t *testing.T) {
	runCtors(t, proofLib+`
func (p *parser) expr(n int)  { if n > 0 { p.term(n-1); return }; p.err = &E{} }
func (p *parser) term(n int)  { if n > 0 { p.expr(n-1); return }; p.add(&E{}) }
func (p *parser) exprS(n int) { if n > 0 { p.termS(n-1); return }; p.err = &E{} }
func (p *parser) termS(n int) { if p.err != nil { Last = p.err }; p.err = &E{n}; if n > 0 { p.exprS(n-1) }; Last = p.err }
func (p *parser) a(n int)     { if n > 0 { p.b(n-1); p.c(n-1) }; p.err = &E{} }
func (p *parser) b(n int)     { if n > 0 { p.a(n-1); p.c(n-1) }; p.err = &E{} }
func (p *parser) c(n int)     { if n > 0 { p.a(n-1); p.b(n-1) }; p.err = &E{}; Last = p.err }
func (p *parser) up(n int) error   { if n > 0 { return p.down(n-1) }; return p.failAndRet() }
func (p *parser) down(n int) error { return p.up(n) }
func (p *parser) upS(n int) error  { if n > 0 { e := p.downS(n-1); Last = e; return e }; return p.failAndRet() }
func (p *parser) downS(n int) error { return p.upS(n) }
func (p *parser) giv(n int, e error) { if n > 0 { p.giv2(n-1, e); return }; p.err = &E{} }
func keepA(n int, p *parser) { if n > 0 { keepB(n-1, p) }; lastP = p }
func keepB(n int, p *parser) { if n > 0 { keepA(n-1, p) } }
func say() { Last = lastP.err }

var lastP *parser

func (p *parser) giv2(n int, e error) { if n > 0 { p.giv(n-1, e); return }; p.err = e }
`, []string{
		`p := &parser{}; p.exprS(3); t.err = p.err`,
		`p := &parser{}; p.termS(3); t.err = p.err`,
		`p := &parser{}; p.b(1); p.c(1); t.err = p.err`,
		`p := &parser{}; p.b(0); p.a(0); p.c(0); t.err = p.err`,
		`p := &parser{}; Last = p.up(2); t.err = p.err`,
		`p := &parser{}; _ = p.upS(2); t.err = p.err`,
		`p := &parser{}; _ = p.downS(2); t.err = p.err`,
		`p := &parser{}; p.giv(1, e); t.err = p.err`,
		`p := &parser{}; keepA(0, p); p.fail(); say(); t.err = p.err`,
		`p := &parser{}; keepB(1, p); p.fail(); say(); t.err = p.err`,
	}, []string{
		`p := &parser{}; p.expr(n); t.err = p.err`,
		`p := &parser{}; p.term(n); t.err = p.first()`,
		`p := &parser{}; _ = p.up(2); t.err = p.err`,
	}, nil)
}

// TestFrozenErrorText: an error that fmt.Errorf makes has only the text of what it prints, but for a verb w. That a function
// like errorf forwards its arguments changes nothing.
func TestFrozenErrorText(t *testing.T) {
	runCtors(t, proofLib+`
func (p *parser) errorf(f string, xs ...any) { p.err = fmt.Errorf(f, xs...) }
func (p *parser) like(f string, xs ...any) error { p.n++; return fmt.Errorf(f, xs...) }
func (p *parser) at(f string, xs ...any) error { return fmt.Errorf("%d: %w", p.n, fmt.Errorf(f, xs...)) }

type loud struct{ p *parser; e error }

func (l *loud) String() string { l.p.err = l.e; return "" }

type wraps struct{ in error }

func (w *wraps) Error() string { return "" }
`, []string{
		`t.err = fmt.Errorf("a: %w", e)`,
		`t.err = fmt.Errorf("a: %[1]w", e)`,
		`t.err = fmt.Errorf("%v %+w", 1, e)`,
		`t.err = fmt.Errorf("%%%w", e)`,
		`f := "a %v"; if n > 1 { f = "a %w" }; t.err = fmt.Errorf(f, e)`,
		`p := &parser{}; p.errorf("a: %w", e); t.err = p.err`,
		`p := &parser{}; t.err = p.like("a: %w", e)`,
		`p := &parser{}; p.err = &E{}; x := fmt.Errorf("a: %w", p.err); Last = p.err; t.err = x`,
		`p := &parser{err: &E{}}; _ = fmt.Errorf("a: %v", &loud{p, e}); t.err = p.err`,
		`p := &parser{err: &E{}}; p.errorf("a: %v", &loud{p, e}); _ = fmt.Sprint(&loud{p, e}); t.err = p.err`,
	}, []string{
		`t.err = fmt.Errorf("a: %v", e)`,
		`t.err = fmt.Errorf("%-8s 100%%: %+v %[1]q", "a", e)`,
		`p := &parser{}; p.errorf("a: %w", errors.New("a")); t.err = p.err`,
		`p := &parser{}; p.errorf("a: %d", n); t.err = p.at("b: %w", p.err)`,
	}, nil)
}

// TestFrozenOrigins: what gets to a variable from a place that the proof does not know ends it: a channel, a pool, another
// list, a function or method that is not seen.
func TestFrozenOrigins(t *testing.T) {
	runCtors(t, proofLib+`
var reg = map[string]*parser{}
var cfg struct{ p parser }

type reader struct{ e error }

func (r reader) Read([]byte) (int, error) { return 0, r.e }

type source interface{ next() error }

func (r reader) next() error { return r.e }

type config struct{ n int; err error; p *parser }

func (c config) def() config { if c.n == 0 { c.n = 1 }; return c }
func (c *config) fill() { if c.err == nil { c.err = &E{} } }
func (p *parser) read(r io.Reader) { _, p.err = io.ReadAll(r) }
func (p *parser) eof() { p.err = io.EOF }
func (p *parser) a() { p.err = errA }
func (p *parser) b() { p.err = ErrB }
func (p *parser) atoi(s string) { _, p.err = strconv.Atoi(s) }
func (p *parser) open(s string) { var f *os.File; if f, p.err = os.Open(s); p.err == nil { p.err = f.Close() } }
func (c config) defErr() config { if c.err == nil { c.err = &E{} }; return c }

var errA = errors.New("a")
var ErrB = errors.New("b")

type lock struct{ p *parser; e error }

func (l *lock) Lock()   { l.p.err = l.e }
func (l *lock) Unlock() {}
`, []string{
		`c := make(chan *parser, 1); c <- &parser{err: e}; p := <-c; t.err = p.err`,
		`reg["a"] = &parser{err: e}; p := reg["a"]; t.err = p.err`,
		`cfg.p.err = e; p := &cfg.p; t.err = p.err`,
		`cfg.p.err = e; p := cfg.p; t.err = p.err`,
		`var o sync.Pool; o.Put(e); p := &parser{}; p.err, _ = o.Get().(error); t.err = p.err`,
		`p := &parser{}; p.read(reader{e}); t.err = p.err`,
		`p := &parser{}; _, p.err = reader{e}.Read(nil); t.err = p.err`,
		`p := &parser{}; var s source = reader{e}; p.err = s.next(); t.err = p.err`,
		`c := config{err: e}; c = c.def(); t.err = c.err`,
		`c := config{err: e}; c.fill(); t.err = c.err`,
		`c := config{}; c.fill(); Last = c.err; t.err = c.err`,
		`c := config{err: e}.defErr(); t.err = c.err`,
		`c := config{err: &E{}}.defErr(); Last = c.err; t.err = c.err`,
		`c := config{p: &parser{}}; d := c.def(); d.p.err = e; t.err = c.p.err`,
		`errc := make(chan error, 1); p := &parser{}; errc <- p.failAndRet(); Last = <-errc; t.err = p.err`,
		`p := &parser{err: &E{}}; var l sync.Locker = &lock{p, e}; l.Lock(); l.Unlock(); t.err = p.err`,
		`p := &parser{}; done := make(chan bool); go func() { p.failAndSay(); close(done) }(); <-done; t.err = p.err`,
		`p := &parser{}; p.err = e.(*E); t.err = p.err`,
		`p := &parser{}; p.err = errors.Join(e).(interface{ Unwrap() []error }).Unwrap()[0]; t.err = p.err`,
		`io.EOF = e; p := &parser{}; p.eof(); t.err = p.err`,
	}, []string{
		`c := config{}; c.fill(); t.err = c.err`,
		`c := config{}; c.fill(); c = c.def(); t.err = c.err`,
		`p := &parser{}; p.a(); t.err = p.err`,
		`p := &parser{}; var s source = reader{&E{}}; p.err = s.next(); t.err = p.err`,
	}, []string{
		// What the library returns may be the error of a reader, or have an error variable in it that another package has set.
		`p := &parser{}; p.atoi("a"); t.err = p.err`,
		`p := &parser{}; p.open("/none"); t.err = p.err`,
		`p := &parser{}; p.eof(); t.err = p.err`,
		`p := &parser{}; p.b(); t.err = p.err`,
		`p := &parser{}; p.read(reader{io.EOF}); t.err = p.err`,
		`p := &parser{}; done := make(chan bool); go func() { p.fail(); close(done) }(); <-done; t.err = p.err`,
	})
}

// TestFrozenProofOfOthers: the first question takes it for granted that nobody sets the error variables of the standard library, or those
// that a package sets once, and that an error of the library is new. The second question does not, and so it does not believe
// what was found with that of a constructor in another package. The race detector convicts the programs
// but wrap, which does not race: the error has an exported variable in it.
func TestFrozenProofOfOthers(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{"dep/dep.go": `package dep

import (
	"errors"
	"io"
)

type T struct{ Err error }

//gosree:frozen
func New(r io.Reader) *T {
	_, err := io.ReadAll(r)
	return &T{Err: err}
}

type parser struct{ err error }

func (p *parser) run() { p.err = errors.New("a") }

type C struct{ N *int }

var shared = new(int)

func Fill(c *C) { c.N = shared }

func Touch() { *shared++ }

//gosree:frozen
func Both(e error) (*T, error) { p := &parser{}; p.run(); return &T{Err: p.err}, e }
`, "lib/lib.go": `package lib

import (
	"dep"
	"errors"
	"io"
)

type E struct{ N int }

func (e *E) Error() string { return "e" }

var ErrA = errors.New("a")

type parser struct {
	t   *dep.T
	err error
}

func (p *parser) load(r io.Reader) { p.t = dep.New(r) }
func (p *parser) a()               { p.err = ErrA }
func (p *parser) wrap()            { p.err = wrapped }

var wrapped = errors.Join(ErrA)

type holder struct{ c *dep.C }

func (h *holder) fill() { h.c = &dep.C{}; dep.Fill(h.c) }

type F struct{ C *dep.C }

//gosree:frozen
func Filled() *F { h := &holder{}; h.fill(); return &F{h.c} }

// One takes only the error that is returned beside a value that is new.
//
//gosree:frozen
func One(e error) *S { p := &parser{}; p.wrap(); _, err := dep.Both(e); return &S{Err: err} }

type S struct {
	T   *dep.T
	Err error
}

func (s *S) Read() (n int) {
	if s.T != nil {
		if e, ok := s.T.Err.(*E); ok { n += e.N }
	}
	if e, ok := s.Err.(*E); ok { n += e.N }
	return n
}

//gosree:frozen
func Load(r io.Reader) (s *S) { p := &parser{}; defer func() { s.T = p.t }(); s = &S{}; p.load(r); return s }

//gosree:frozen
func LoadErr(r io.Reader) *S { p := &parser{}; p.load(r); return &S{Err: p.t.Err} }

//gosree:frozen
func A() *S { p := &parser{}; p.a(); return &S{Err: p.err} }

//gosree:frozen
func Wrap() *S { p := &parser{}; p.wrap(); return &S{Err: p.err} }
`, "main/main.go": `package main

import (
	"dep"
	"lib"
)

type reader struct{ e error }

func (r reader) Read([]byte) (int, error) { return 0, r.e }

func load() {
	e := &lib.E{}
	s := lib.Load(reader{e})
	go func() { _ = s.Read() }()
	e.N++
	_ = s.Read() // want "SAFE003: variable s is used"
}

func a() {
	e := &lib.E{}
	lib.ErrA = e // want "SAFE006"
	s := lib.A()
	go func() { _ = s.Read() }()
	e.N++
	_ = s.Read() // want "SAFE003: variable s is used"
}

func loadErr() {
	e := &lib.E{}
	s := lib.LoadErr(reader{e})
	go func() { _ = s.Read() }()
	e.N++
	_ = s.Read() // want "SAFE003: variable s is used"
}

func one() {
	e := &lib.E{}
	s := lib.One(e)
	go func() { _ = s.Read() }()
	e.N++
	_ = s.Read() // want "SAFE003: variable s is used"
}

func filled() {
	s := lib.Filled()
	go func() { _ = *s.C.N }()
	dep.Touch()
	_ = *s.C.N // want "SAFE003: variable s is used"
}

func both() {
	s, _ := dep.Both(nil)
	go func() { _ = s.Err }()
	_ = s.Err
}

func wrap() {
	s := lib.Wrap()
	go func() { _ = s.Read() }()
	_ = s.Read() // want "SAFE003: variable s is used"
}

func main() {}
`})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(onlyReads{noFacts{t}}, dir, ownership.Analyzer, "main")
}

// TestFrozenProofOfMethods: a method that a function of the standard library calls may put an error in a variable.
func TestFrozenProofOfMethods(t *testing.T) {
	runCtors(t, proofLib+`
type talks struct{ in error }

func (k *talks) String() string { k.in = Def; return "" }

type errs struct{ in error }

func (k *errs) Error() string { k.in = Def; return "" }

type is struct{ in error }

func (k *is) Error() string   { return "" }
func (k *is) Is(error) bool   { k.in = Def; return false }

type as struct{ in *E }

func (k *as) Error() string { return "" }
func (k *as) As(x any) bool { if e, ok := x.(**E); ok { *e = Def.(*E); return true }; return false }

type quiet struct{ in error }

func (k *quiet) String() string { return "" }

func show(xs ...any)       { _ = fmt.Sprint(xs...) }
func (k *talks) show()     { _ = fmt.Sprint(k) }
func (k *errs) show()      { _ = fmt.Sprint(k) }
func (k *errs) showE()     { var e error = k; _ = fmt.Sprint(e) }
func (k *is) ask()         { _ = errors.Is(k, io.EOF) }
func (p *parser) asE(e error) { _ = errors.As(e, &p.x) }
func (k *quiet) show()     { _ = fmt.Sprint(k) }
func (k *quiet) fail()     { k.in = &E{} }
`, []string{
		`k := &talks{&E{}}; k.show(); Last = Def; t.err = k.in`,
		`k := &talks{&E{}}; show(k); Last = Def; t.err = k.in`,
		`k := &talks{&E{}}; _ = fmt.Errorf("%v", k); Last = Def; t.err = k.in`,
		`k := &errs{&E{}}; k.show(); Last = Def; t.err = k.in`,
		`k := &errs{&E{}}; k.showE(); Last = Def; t.err = k.in`,
		`k := &errs{&E{}}; show(k); Last = Def; t.err = k.in`,
		`k := &is{&E{}}; k.ask(); Last = Def; t.err = k.in`,
		`p := &parser{}; p.asE(e); t.x = p.x`,
		`p := &parser{}; p.asE(&as{}); Last = Def; t.x = p.x`,
	}, nil, []string{
		// Which methods may write is known by their names.
		`k := &quiet{}; k.fail(); k.show(); t.err = k.in`,
	})
}

// TestFrozenProofOfPointers: a variable that is set through a pointer to it, by a function that is not a method, or by one that
// is not known.
func TestFrozenProofOfPointers(t *testing.T) {
	runCtors(t, proofLib+`
type box[V any] struct{ v V }

func (b *box[V]) put(v V) { b.v = v }
func (b *box[V]) get() V  { return b.v }

func setTo[V any](d *V, v V) { *d = v }
func setNew(d *error) { *d = &E{} }
func nested(c chan *parser) (err error) { defer func() { defer func() { err = (<-c).err }() }(); return nil }
func pick(n int, p, q *parser) *parser { if n > 1 { return p }; return q }

var hook = (*parser).failAndSay
var hooks = map[string]func(*parser){"a": (*parser).failAndSay}

type failer interface{ failAndSay() }
type stores interface{ set(error) }

func (p *parser) walkSelf() error { return filepath.WalkDir("/", func(string, fs.DirEntry, error) error { return p.err }) }
func (p *parser) recv(c chan *parser) { select { case q := <-c: p.err = q.err; default: } }
func (p *parser) recvIn(c chan *parser) { func() { defer func() { p.err = (<-c).err }() }() }
`, []string{
		`p := &parser{}; setTo(&p.err, e); t.err = p.err`,
		`p := &parser{}; setTo(&p.err, error(&E{})); setTo(&Last, p.err); t.err = p.err`,
		`b := &box[error]{}; b.put(e); p := &parser{}; p.set(b.get()); t.err = p.err`,
		`var err error; o := &err; *o = e; func() { t.err = err }()`,
		`var a, b error; o := &a; if n > 1 { o = &b }; *o = e; func() { t.err = b }()`,
		`p, q := &parser{}, &parser{}; pick(n, p, q).set(e); t.err = p.err`,
		`p, q := &parser{}, &parser{}; p.fail(); Last = pick(n, p, q).err; t.err = p.err`,
		`p := &parser{}; hook(p); t.err = p.err`,
		`p := &parser{}; hooks["a"](p); t.err = p.err`,
		`p := &parser{}; var f failer = p; f.failAndSay(); t.err = p.err`,
		`p := &parser{}; var f stores = p; f.set(e); t.err = p.err`,
		`p := &parser{}; p.fail(); Last = p.walkSelf(); t.err = p.err`,
		`p := &parser{}; p.fail(); Last = filepath.WalkDir("/", func(string, fs.DirEntry, error) error { return p.err }); t.err = p.err`,
		`c := make(chan *parser, 1); c <- &parser{err: e}; t.err = nested(c)`,
		`c := make(chan *parser, 1); c <- &parser{err: e}; p := &parser{}; p.recv(c); t.err = p.err`,
		`c := make(chan *parser, 1); c <- &parser{err: e}; p := &parser{}; p.recvIn(c); t.err = p.err`,
		`c := make(chan *parser, 1); c <- &parser{err: e}; var err error; func() { defer func() { err = (<-c).err }() }(); t.err = err`,
		`p := &parser{}; p.fail(); c := make(chan *parser, 1); c <- p; (<-c).err = e; t.err = p.err`,
		`p := &parser{}; p.fail(); c := make(chan any, 1); c <- p; (<-c).(*parser).set(e); t.err = p.err`,
		`p := &parser{errs: make([]error, 1)}; copy(p.errs, []error{e}); p.err = p.errs[0]; t.err = p.err`,
	}, []string{
		`p := &parser{}; setTo(&p.err, error(&E{})); t.err = p.err`,
	}, nil)
}

// TestFrozenKeptElsewhere: a new error is put in a variable and kept somewhere else too, by a literal that captured the variable,
// or by a function that the standard library calls.
func TestFrozenKeptElsewhere(t *testing.T) {
	runCtors(t, proofLib+`
func (p *parser) visit(string, fs.DirEntry, error) error      { p.failAndSay(); return nil }
func (p *parser) visitQuiet(string, fs.DirEntry, error) error { p.fail(); return nil }

var kept = map[string]error{}

func say() { Last = kept["a"] }

func check() (err error)      { defer func() { if r := recover(); r != nil { x := &E{1}; Last = x; err = x } }(); panic("bad") }
func checkQuiet() (err error) { defer func() { if r := recover(); r != nil { x := &E{1}; err = x } }(); panic("bad") }
func wrapped() (err error)    { defer func() { if err != nil { w := &many{[]error{err}}; Last = w.errs[0]; err = w } }(); return &E{} }
func inMap() (err error)      { defer func() { x := &E{}; kept["a"] = x; err = x }(); return nil }
func nested() (err error)     { defer func() { defer func() { x := &E{}; Last = x; err = x }() }(); return nil }
func scan() (first, all error) {
	all = filepath.WalkDir("/none", func(string, fs.DirEntry, error) error { x := &E{}; first = x; return x })
	return
}
func (p *parser) scan() (first error) {
	p.err = filepath.WalkDir("/none", func(string, fs.DirEntry, error) error { x := &E{}; first = x; return x })
	return first
}
func scanQuiet() (first error) {
	_ = filepath.WalkDir("/none", func(string, fs.DirEntry, error) error { x := &E{}; first = x; return io.EOF })
	return
}
`, []string{
		`t.err = check()`,
		`t.err = wrapped()`,
		`t.err = inMap(); say()`,
		`t.err = nested()`,
		`var err error; fail := func(n int) { x := &E{n}; err = x; Last = x }; fail(1); fail(2); t.err = err`,
		`var err error; sort.Slice([]int{2, 1}, func(i, j int) bool { x := &E{}; err = x; Last = x; return false }); t.err = err`,
		`p := &parser{}; new(sync.Once).Do(p.failAndSay); t.err = p.err`,
		`p := &parser{}; new(sync.Once).Do(func() { x := &E{}; p.err = x; Last = x }); t.err = p.err`,
		`p := &parser{}; _ = filepath.WalkDir("/none", p.visit); t.err = p.err`,
		`p := &parser{}; _ = filepath.WalkDir("/none", func(string, fs.DirEntry, error) error { p.failAndSay(); return nil }); t.err = p.err`,
		`t.err, Last = scan()`,
		`p := &parser{}; Last = p.scan(); t.err = p.err`,
	}, []string{
		`t.err = checkQuiet()`,
		`var err error; fail := func(n int) { x := &E{n}; err = x }; fail(1); fail(2); t.err = err`,
		`var err error; sort.Slice([]int{2, 1}, func(i, j int) bool { x := &E{}; err = x; return false }); t.err = err`,
		`p := &parser{}; new(sync.Once).Do(p.fail); t.err = p.err`,
		`p := &parser{}; new(sync.Once).Do(func() { x := &E{}; p.err = x }); t.err = p.err`,
		`p := &parser{}; _ = filepath.WalkDir("/none", p.visitQuiet); t.err = p.err`,
		`t.err = scanQuiet()`,
	}, nil)
}

// TestFrozenManyArguments: a set of arguments or captured variables has 64 bits, which is nothing to the second question.
func TestFrozenManyArguments(t *testing.T) {
	var names, zeros, vars, uses []string
	for i := range 64 {
		names, zeros = append(names, fmt.Sprintf("a%d", i)), append(zeros, "0")
		vars, uses = append(vars, fmt.Sprintf("v%d := &n", i)), append(uses, fmt.Sprintf("_ = *v%d", i))
	}
	ints, args, locals, body := strings.Join(names, ", ")+" int", strings.Join(zeros, ", "), strings.Join(vars, "; "), strings.Join(uses, "; ")
	runCtors(t, proofLib+`
func setBy(`+ints+`, p *parser, e error) { p.err = e }
func keepBy(`+ints+`, p *parser)         { p.err = &E{}; Last = p.err }
func setAll(`+ints+`, ps ...*parser)     { for _, p := range ps { p.err = Last } }
func newBy(`+ints+`, p *parser)          { p.err = &E{} }
func (p *parser) setBy(`+ints+`, e error) { p.err = e }
`, []string{
		`p := &parser{}; setBy(` + args + `, p, e); t.err = p.err`,
		`p := &parser{}; keepBy(` + args + `, p); t.err = p.err`,
		`Last = &E{}; p := &parser{}; setAll(` + args + `, p, &parser{}); t.err = p.err`,
		`p := &parser{}; p.setBy(` + args + `, e); t.err = p.err`,
		`p := &parser{}; f := setBy; if n > 5 { f = nil }; f(` + args + `, p, e); t.err = p.err`,
		`p := &parser{}; ` + locals + `; f := func() { ` + body + `; p.err = e }; f(); f(); t.err = p.err`,
		`var err error; ` + locals + `; f := func() { ` + body + `; x := &E{}; err = x; Last = x }; f(); f(); t.err = err`,
	}, []string{
		`p := &parser{}; newBy(` + args + `, p); t.err = p.err`,
		`p := &parser{}; ` + locals + `; f := func() { ` + body + `; p.err = &E{} }; f(); f(); t.err = p.err`,
	}, nil)

	given := func(e string) string {
		return fmt.Sprintf(`package lib

type E struct{ N int }

func (*E) Error() string { return "" }

type T struct{ Name string; err error }

func (t *T) Read() int { if e, ok := t.err.(*E); ok { return e.N }; return 0 }

type parser struct{ err error }

func (p *parser) fail() { p.err = &E{} }

//gosree:frozen
func New(%s, e error) *T { p := &parser{}; p.fail(); q := &parser{err: %s}; if a0 > 0 { q = p }; return &T{err: q.err} }
`, ints, e)
	}
	use := frozenPair{`e := &lib.E{}; s := lib.New(` + args + `, e)`, `_ = s.Read()`, `e.N++; _ = s.Read()`}
	runGiven(t, given("e"), frozenPairs("main", "\t\"lib\"\n", "", []frozenPair{use}, nil))
	runGiven(t, given("&E{}"), frozenPairs("main", "\t\"lib\"\n", "", nil, []frozenPair{use}))
}

// TestFrozenHandedOn: what is in a variable gets to somebody else through a method that is called by an interface, through a
// container, or through what the standard library is given beside it.
func TestFrozenHandedOn(t *testing.T) {
	runCtors(t, proofLib+`
type writer struct{ in error }

func (w *writer) Write(b []byte) (int, error) { Last = w.in; return 0, w.in }

type loud struct{ in error }

func (k *loud) String() string { Last = k.in; return "" }

func (p *parser) setTo(e error) { to[*parser](p).err = e }
func (p *parser) setSome()      { someSetter.setIn(p) }
func (p *parser) number() {
	p.fail()
	u := uintptr(unsafe.Pointer(p))
	q := (*parser)(unsafe.Pointer(u))
	Last = q.err
}

type outer struct{ A map[string]any }
type sayer interface{ failAndSay() }
type holder struct{ n int; sayer }
type inside struct{ n int; *parser }
type byErr []error

func (b byErr) Len() int           { return len(b) }
func (b byErr) Less(i, j int) bool { Last = b[i]; return false }
func (b byErr) Swap(i, j int)      { b[i], b[j] = b[j], b[i] }

func conv[V any](v V) error { x, _ := any(v).(error); return x }
func (p *parser) all(yield func(error) bool) { for _, e := range p.errs { if !yield(e) { return } } }
func (p *parser) cell() *error { return &p.err }

type setter interface{ setIn(p *parser) }
type inner struct{ n int; parser }
type loudValue struct{ in error }

func (l loudValue) failAndSay() { Last = l.in }

type loudFormat struct{ in error }

func (l *loudFormat) Format(fmt.State, rune) { Last = l.in }

type loudGo struct{ in error }

func (l *loudGo) GoString() string { Last = l.in; return "" }

var byName = map[string]*E{}

func (p *parser) sorted()      { l := []*E{{}, {}}; slices.SortFunc(l, func(a, b *E) int { Last = a; return 0 }); p.err = l[1] }
func (p *parser) copied()      { x := &E{}; byName["a"] = x; Last = x; m := map[string]*E{}; maps.Copy(m, byName); p.err = m["a"] }
func (p *parser) cloned()      { l := []*E{{}}; Last = slices.Clone(l)[0]; p.err = l[0] }
func (p *parser) joined()      { l := []*E{{}}; Last = slices.Concat(l, l)[1]; p.err = l[0] }
func (p *parser) clonedQuiet() { l := []*E{{}}; l = slices.Clone(append(l, &E{1})); p.err = l[1] }

type other struct{ in error }

func (o *other) Error() string { return "" }
func (o *other) Unwrap() error { return Last }

type mean struct{}

func (mean) setIn(p *parser) { p.err = Last }

var someSetter setter = mean{}

func quiet(p *parser) { p.fail() }
func aloud(p *parser) { p.failAndSay() }
func sayFor[V any](v V)                          { any(v).(sayer).failAndSay() }
func sayBy[V interface{ failAndSay() }](v V)     { v.failAndSay() }
func to[V any](a any) V                          { return a.(V) }
`, []string{
		`f := quiet; if n < 5 { f = aloud }; p := &parser{}; f(p); t.err = p.err`,
		`Last = &E{}; p := &parser{}; someSetter.setIn(p); t.err = p.err`,
		`p := &parser{}; sayFor(p); t.err = p.err`,
		`h := &inner{}; var s sayer = h; s.failAndSay(); t.err = h.err`,
		`p := &parser{}; p.fail(); var s sayer = &loudValue{p.err}; s.failAndSay(); t.err = p.err`,
		`p := &parser{}; sayBy(p); t.err = p.err`,
		`p := &parser{}; to[*parser](p).err = e; t.err = p.err`,
		`p := &parser{}; p.setTo(e); t.err = p.err`,
		`Last = &E{}; p := &parser{}; p.setSome(); t.err = p.err`,
		`p := &parser{}; p.number(); t.err = p.err`,
		`p := &parser{}; p.set(to[error](e)); t.err = p.err`,
		`p := &parser{errs: []error{&E{}}}; l := append(p.errs, &E{}); Last = l[0]; t.err = p.errs[0]`,
		`p := &parser{}; a, b := make(chan error, 1), make(chan error, 1); b <- e; select { case x := <-a: p.cb(x); case y := <-b: p.err = y }; t.err = p.err`,
		`p := &parser{}; p.fail(); q := (*parser)(unsafe.Pointer(p)); Last = q.err; t.err = p.err`,
		`p := &parser{}; p.fail(); u := uintptr(unsafe.Pointer(p)); q := (*parser)(unsafe.Pointer(u)); Last = q.err; t.err = p.err`,
		`p := &parser{}; p.fail(); fmt.Fprint(&writer{p.err}, "a"); t.err = p.err`,
		`p := &parser{}; _, p.err = fmt.Fprint(&writer{e}, "a"); t.err = p.err`,
		`p := &parser{}; p.fail(); _ = fmt.Sprint(outer{map[string]any{"a": []any{&loud{p.err}}}}); t.err = p.err`,
		`p := &parser{}; p.fail(); _ = fmt.Sprint(&outer{A: map[string]any{"a": &loud{p.err}}}); t.err = p.err`,
		`p := &parser{}; p.fail(); _ = fmt.Sprint([1]any{&loud{p.err}}); t.err = p.err`,
		`p := &parser{}; p.fail(); _ = fmt.Sprint(map[any]int{&loud{p.err}: 1}); t.err = p.err`,
		`p := &parser{}; p.fail(); _ = fmt.Sprintf("%d", &loudFormat{p.err}); t.err = p.err`,
		`p := &parser{}; p.fail(); _ = fmt.Sprintf("%#v", &loudGo{p.err}); t.err = p.err`,
		`Last = e; p := &parser{}; p.set(errors.Unwrap(&other{})); t.err = p.err`,
		`p := &parser{}; p.sorted(); t.err = p.err`,
		`p := &parser{}; p.copied(); t.err = p.err`,
		`p := &parser{}; p.cloned(); t.err = p.err`,
		`p := &parser{}; p.joined(); t.err = p.err`,
		`p := &parser{}; p.fail(); j := errors.Join(p.err); Last = j.(interface{ Unwrap() []error }).Unwrap()[0]; t.err = p.err`,
		`p := &parser{}; p.fail(); Last = errors.Unwrap(fmt.Errorf("%w", p.err)); t.err = p.err`,
		`p := &parser{}; h := &holder{sayer: p}; h.failAndSay(); t.err = p.err`,
		`p := &parser{}; var s sayer = &holder{1, inside{1, p}}; s.failAndSay(); t.err = p.err`,
		`p := &parser{}; var s sayer = p; f := s.failAndSay; f(); t.err = p.err`,
		`p := &parser{}; f := sayer.failAndSay; f(p); t.err = p.err`,
		`p := &parser{}; f := map[string]func(){"a": p.failAndSay}; f["a"](); t.err = p.err`,
		`p := &parser{}; c := make(chan func(), 1); c <- p.failAndSay; (<-c)(); t.err = p.err`,
		`p := &parser{}; p.fail(); p.fail(); sort.Sort(byErr(p.errs)); t.err = p.errs[0]; if len(p.errs) > 1 { Last = p.errs[0] }`,
		`p := &parser{}; p.fail(); Last = conv(p.err); t.err = p.err`,
		`p := &parser{}; p.set(conv(e)); t.err = p.err`,
		`p := &parser{}; p.fail(); for x := range p.all { Last = x }; t.err = p.errs[0]`,
		`p := &parser{}; p.fail(); var m sync.Map; m.Store("a", p.err); for _, v := range m.Range { Last = v.(error) }; t.err = p.err`,
		`x := &E{}; o := &sync.Pool{New: func() any { return x }}; Last = o.Get().(error); p := &parser{}; p.set(x); t.err = p.err`,
		`p := &parser{}; f := sync.OnceValue(func() error { return &E{} }); p.err = f(); Last = f(); t.err = p.err`,
		`p := &parser{}; p.fail(); q := *p; clear(p.errs); Last = q.err; t.err = p.err`,
		`p := &parser{}; p.fail(); m := map[error]int{p.err: 1}; for k := range m { Last = k }; t.err = p.err`,
		`p := &parser{}; p.fail(); func() { defer func() { Last = recover().(error) }(); panic(p.err) }(); t.err = p.err`,
		`p := &parser{}; *p.cell() = &E{}; Last = *p.cell(); t.err = p.err`,
	}, []string{
		`p := &parser{}; p.fail(); if errors.Is(p.err, io.EOF) { p.n++ }; t.err = p.err`,
		`p := &parser{}; p.fail(); _ = fmt.Sprint(p.err, p); t.err = p.err`,
		`p := &parser{}; p.fail(); t.err = errors.Join(p.err, errors.Unwrap(fmt.Errorf("%w", p.err)))`,
		`p := &parser{}; var s interface{ fail() } = p; f := s.fail; f(); t.err = p.err`,
		`p := &parser{}; s := inside{1, p}; s.fail(); t.err = p.err`,
		`p := &parser{}; f := map[string]func(){"a": p.fail}; f["a"](); t.err = p.err`,
		`p := &parser{}; p.fail(); for x := range p.all { t.err = x }`,
		`p := &parser{}; p.fail(); var m sync.Map; m.Store("a", p.err); for _, v := range m.Range { t.err = v.(error) }`,
		`o := &sync.Pool{New: func() any { return &E{} }}; p := &parser{}; p.set(o.Get().(error)); t.err = p.err`,
		`p := &parser{}; *p.cell() = &E{}; t.err = p.err`,
		`p := &parser{}; p.clonedQuiet(); t.err = p.err`,
	}, []string{
		// The library may keep what it is given together with a function, or hand it on.
		`p := &parser{}; f := sync.OnceFunc(func() { p.fail() }); f(); t.err = p.err`,
		`p := &parser{}; p.fail(); var x *E; if errors.As(p.err, &x) { p.n = x.N }; t.err = p.err`,
	})
}

// TestFrozenHandedToMethods: package errors calls the methods of an error, which may keep what they get.
func TestFrozenHandedToMethods(t *testing.T) {
	runCtors(t, proofLib+`
type keeper struct{ in error }

func (k *keeper) Error() string   { return "" }
func (k *keeper) Unwrap() error   { if k.in != nil { Last = k.in }; return k.in }
func (k *keeper) Is(e error) bool { Last = e; return false }
`, []string{
		`p := &parser{}; p.fail(); _ = errors.Is(&keeper{p.err}, io.EOF); t.err = p.err`,
		`p := &parser{}; p.fail(); _ = errors.Is(&keeper{}, p.err); t.err = p.err`,
	}, nil, nil)
}

// TestFrozenLeadsBack: nobody else has what is in the value, but the value has it twice, or has itself, and one way to it goes
// by a pool or a map. Who takes it out there and writes to it is not seen to write to the value.
func TestFrozenLeadsBack(t *testing.T) {
	const lib = `package lib

import "sync"

type E struct {
	N int
	T *T
}

func (*E) Error() string { return "" }

type T struct {
	N   int
	Err error
	W   *sync.Pool
	M   *sync.Map
	S   []*sync.Map
}

func (t *T) Read() int { if e, ok := t.Err.(*E); ok { return e.N + t.N }; return t.N }

type parser struct { err error; m *sync.Map; ms []*sync.Map }

func (p *parser) fail(t *T) { p.err = &E{T: t} }
func (p *parser) keep()     { p.m = new(sync.Map); p.m.Store("a", p.err) }
func (p *parser) list()     { p.ms = append(p.ms, p.m, p.m) }

//gosree:frozen
func Back() *T { t := &T{}; p := &parser{}; p.fail(t); t.W = &sync.Pool{New: func() any { return p.err }}; return t }

type at struct{ err *error }

func (*at) Error() string { return "" }

func (p *parser) failAt(t *T) { p.err = &at{&t.Err} }

//gosree:frozen
func Cell() *T { t := &T{}; p := &parser{}; p.failAt(t); t.W = &sync.Pool{New: func() any { return p.err }}; return t }

//gosree:frozen
func Twice() *T { p := &parser{}; p.fail(nil); p.keep(); return &T{M: p.m, Err: p.err} }

//gosree:frozen
func List() *T { p := &parser{}; p.fail(nil); p.keep(); p.list(); return &T{S: p.ms} }

//gosree:frozen
func Apart() *T {
	p, q := &parser{}, &parser{}
	p.err = &E{}
	q.err = &E{}
	q.keep()
	return &T{M: q.m, Err: p.err}
}

func Write(v any) {
	if a, ok := v.(*at); ok { *a.err = nil }
	if e, ok := v.(*E); ok { if e.N++; e.T != nil { e.T.N++ } }
}

func Num(v any) int { if e, ok := v.(*E); ok { return e.N }; return 0 }
`
	fromMap := func(ctor, field string) string {
		return `s := lib.` + ctor + `(); w := s.` + field + `; a := new(atomic.Pointer[*sync.Map]); a.Store(&w); take := func() any { v, _ := (*a.Load()).Load("a"); return v }`
	}
	runGiven(t, lib, frozenPairs("main", "\t\"lib\"\n\t\"sync/atomic\"\n", "", []frozenPair{
		{`s := lib.Back(); w := s.W; a := new(atomic.Pointer[*sync.Pool]); a.Store(&w); take := func() any { return (*a.Load()).Get() }`, `_ = s.N`, `lib.Write(take()); _ = s.N`},
		{`s := lib.Cell(); w := s.W; a := new(atomic.Pointer[*sync.Pool]); a.Store(&w); take := func() any { return (*a.Load()).Get() }`, `_ = s.Read()`, `lib.Write(take()); _ = s.N`},
		{fromMap("Twice", "M"), `_ = s.Read()`, `lib.Write(take()); _ = s.N`},
		{fromMap("List", "S[0]"), `v, _ := s.S[1].Load("a"); _ = lib.Num(v)`, `lib.Write(take()); _ = s.N`},
	}, []frozenPair{
		{fromMap("Apart", "M"), `_ = s.Read()`, `lib.Write(take()); _ = s.N`},
	}))
}

// TestFrozenProofEnds: past maxAloneSteps nothing is proved.
func TestFrozenProofEnds(t *testing.T) {
	ctor := func(name, call string, n int) string {
		return "\n//gosree:frozen\nfunc " + name + "() *T { p := &parser{}; p.fail();" + strings.Repeat(" _ = "+call+";", n) + " return &T{Err: p.err} }\n"
	}
	lib := "package lib\n\nimport (\n\t\"errors\"\n\t\"fmt\"\n)\n\ntype T struct{ Err error }\n\ntype parser struct{ err error }\n\nfunc (p *parser) fail() {\n"
	const kinds = 120
	for i := range kinds {
		lib += fmt.Sprintf("\tif p.err == nil { p.err = &e%d{} }\n", i)
	}
	lib += "}\n"
	for i := range kinds {
		lib += fmt.Sprintf("\ntype e%d struct{ N int }\n\nfunc (e *e%d) Error() string { return \"\" }\n\nfunc (e *e%d) Is(error) bool { return false }\n", i, i, i)
	}
	lib += ctor("Many", "errors.Is(p.err, &e1{})", 1300) + ctor("Few", "errors.Is(p.err, &e1{})", 10) + ctor("Prints", "fmt.Sprint(p.err)", 1300)
	use := func(name string) []frozenPair {
		return []frozenPair{{`s := lib.` + name + `()`, `_ = s.Err`, `_ = s.Err`}}
	}
	runGiven(t, lib, frozenPairs("main", "\t\"lib\"\n", "", use("Many"), append(use("Few"), use("Prints")...)))
}

// TestFrozenLibraryCallsMethods: a function of the standard library calls methods of what it is given, and those may keep or
// return what others have, also if the value has no memory of its own or comes from a package variable. In the constructors of
// the second round another error, which is new, gets there too.
func TestFrozenLibraryCallsMethods(t *testing.T) {
	const decls = proofLib + `
type sticky struct{ err error }

func (w *sticky) fail()                     { w.err = &E{} }
func (w *sticky) Write([]byte) (int, error) { if w.err == nil { w.fail() }; return 0, w.err }

type buffer struct{ b []byte }

func (w *buffer) Write(b []byte) (int, error) { w.b = append(w.b, b...); return len(b), nil }

type logger interface{ Error(e error) }
type loudLog struct{}
type quietLog struct{ n int }

func (loudLog) Error(e error)   { Last = e }
func (*quietLog) Error(e error) { _ = e == nil }

var log logger = loudLog{}

type texter interface{ Error(s string) }
type quietText struct{}

func (quietText) Error(string) {}

var text texter = quietText{}

type getter interface{ Error() error }
type sharedError struct{}

func (sharedError) Error() error { return Def }

var get getter = sharedError{}

type keeper struct{}

func (keeper) Error() string   { return "" }
func (keeper) Is(e error) bool { Last = e; return false }

type compares struct{}

func (compares) Error() string   { return "" }
func (compares) Is(e error) bool { return e == nil }

type kind int

func (kind) Error() string   { return "" }
func (kind) Is(e error) bool { Last = e; return false }
func (kind) Unwrap() error   { return Def }

type list struct{ errs []error }

func (*list) Error() string     { return "" }
func (l *list) Unwrap() []error { return l.errs }

type shared struct{ n int }

func (*shared) Error() string { return "" }
func (*shared) Unwrap() error { return Def }

type sharedList struct{ n int }

func (*sharedList) Error() string   { return "" }
func (*sharedList) Unwrap() []error { return []error{Def} }

type owns struct{ in error }

func (*owns) Error() string   { return "" }
func (w *owns) Unwrap() error { return w.in }

type shows struct{ p *parser }

func (s *shows) Format(fmt.State, rune) { Last = s.p.err }

type closer struct{}

func (closer) Close() error { return Def }

var errKeeper error = keeper{}
var errWraps = fmt.Errorf("a: %w", keeper{})
var errKind error = kind(1)
var errKindWraps = fmt.Errorf("a: %w", kind(1))
var errPlain = fmt.Errorf("a: %w", errors.New("b"))

func is(a, b error) bool { return errors.Is(a, b) }
`
	racy := []string{
		`w := &sticky{}; if _, err := fmt.Fprint(w, "a"); err != nil { Last = err }; t.err = w.err`,
		`w := &sticky{}; _, err := fmt.Fprintf(w, "a"); Last = errors.Unwrap(fmt.Errorf("a: %w", err)); t.err = w.err`,
		`w := &sticky{}; f := fmt.Fprintln; _, Last = f(w, "a"); t.err = w.err`,
		`p := &parser{}; p.fail(); fmt.Fprint(&buffer{}, &shows{p}); t.err = p.err`,
		`p := &parser{}; p.fail(); log.Error(p.err); t.err = p.err`,
		`p := &parser{}; p.fail(); f := log.Error; f(p.err); t.err = p.err`,
		`p := &parser{}; p.fail(); s := struct{ logger }{log}; s.Error(p.err); t.err = p.err`,
		`p := &parser{}; p.err = get.Error(); Last = Def; t.err = p.err`,
		`p := &parser{}; p.fail(); _ = errors.Is(errKeeper, p.err); t.err = p.err`,
		`p := &parser{}; p.fail(); is(errWraps, p.err); t.err = p.err`,
		`p := &parser{}; p.fail(); is(errKind, p.err); t.err = p.err`,
		`p := &parser{}; p.fail(); is(kind(1), p.err); t.err = p.err`,
		`p := &parser{}; p.fail(); is(&list{[]error{keeper{}}}, p.err); t.err = p.err`,
		`p := &parser{}; p.fail(); is(errors.Join(errPlain, keeper{}), p.err); t.err = p.err`,
		`p := &parser{}; p.fail(); f := errors.Is; f(errKeeper, p.err); t.err = p.err`,
	}
	clean := []string{
		`w := &sticky{}; _, _ = fmt.Fprint(&buffer{}, "a"); w.fail(); t.err = w.err`,
		`p := &parser{}; p.fail(); var l logger = &quietLog{}; l.Error(p.err); t.err = p.err`,
		`p := &parser{}; p.fail(); text.Error(p.err.Error()); t.err = p.err`,
		`p := &parser{}; p.fail(); is(compares{}, p.err); t.err = p.err`,
		`p := &parser{}; p.fail(); is(errPlain, p.err); t.err = p.err`,
		`p := &parser{}; p.fail(); is(&list{[]error{compares{}}}, p.err); t.err = p.err`,
		`p := &parser{}; p.fail(); p.err = &owns{p.err}; t.err = p.err`,
		`p := &parser{}; p.fail(); p.err = &list{p.errs}; t.err = p.err`,
	}
	runCtors(t, decls, racy, clean, nil)

	// What an error of the package unwraps to, and what a method of an interface of the library returns, is only looked at where
	// the first question is given up.
	racy = append(racy,
		`p := &parser{}; var c io.Closer = closer{}; p.err = c.Close(); Last = Def; t.err = p.err`,
		`p := &parser{}; p.err = errors.Unwrap(errKind); Last = Def; t.err = p.err`,
		`p := &parser{}; p.err = errors.Unwrap(errors.Unwrap(errKindWraps)); Last = Def; t.err = p.err`,
		`p := &parser{}; p.err = &shared{1}; Last = Def; t.err = p.err`,
	)
	for _, list := range [][]string{racy, clean} {
		for i := range list {
			list[i] = `q := &parser{}; q.fail(); t.c <- q.err; ` + list[i]
		}
	}
	runCtors(t, decls, racy, clean, []string{
		// Read does not get to what a list of errors has.
		`p := &parser{}; p.fail(); t.c <- p.err; p.err = &sharedList{1}; t.err = p.err`,
	})
}

// TestFrozenWrapsItself: a value of an interface type may be of a type that has a value of that interface type embedded, as
// where a loop wraps it again and again.
func TestFrozenWrapsItself(t *testing.T) {
	runCtors(t, proofLib+`
type sayer interface{ failAndSay() }
type failer interface{ fail() }
type says struct{ sayer; n int }
type fails struct{ failer; n int }
type wraps struct{ error }
type unwraps interface{ error; Unwrap() error }
type deep struct{ unwraps }
type owns struct{ in error }

func (*owns) Error() string   { return "" }
func (w *owns) Unwrap() error { return w.in }
`, []string{
		`p := &parser{}; var s sayer = p; for i := range n { s = &says{s, i} }; s.failAndSay(); t.err = p.err`,
	}, []string{
		`p := &parser{}; var s failer = p; for i := range n { s = &fails{s, i} }; s.fail(); t.err = p.err`,
		`p := &parser{}; p.fail(); for range n { p.err = &wraps{p.err} }; _ = fmt.Sprint(p.err); _ = errors.Is(p.err, io.EOF); t.err = p.err`,
		`p := &parser{}; p.fail(); var u unwraps = &owns{p.err}; for range n { u = deep{u} }; _ = errors.Is(u, io.EOF); p.err = errors.Unwrap(u); t.err = p.err`,
	}, nil)
}

// TestFrozenPrintsImported: a method that the library calls may have no body here.
func TestFrozenPrintsImported(t *testing.T) {
	const lib = `package lib

import (
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"sync"
)

type T struct{ err error }

type parser struct{ err error; m sync.Map }

func (p *parser) fail() { p.err = errors.New("a") }

type shows struct{ *big.Int }

//gosree:frozen
func Number() *T { p := &parser{}; p.err = fmt.Errorf("bad %v", big.NewInt(3)); return &T{p.err} }

//gosree:frozen
func Numbers() *T { p := &parser{}; p.err = fmt.Errorf("bad %v %v", []any{&big.Float{}}, shows{big.NewInt(3)}); return &T{p.err} }

//gosree:frozen
func Compared() *T { p := &parser{}; p.fail(); p.m.Range(reflect.DeepEqual); return &T{p.err} }

//gosree:frozen
func Builtins() *T { p := &parser{}; p.fail(); defer println(p.err); go println("a"); defer recover(); return &T{p.err} }
`
	use := func(name string) frozenPair { return frozenPair{`s := lib.` + name + `()`, `_ = *s`, `_ = *s`} }
	runGiven(t, lib, frozenPairs("main", "\t\"lib\"\n", "", nil,
		[]frozenPair{use("Number"), use("Numbers"), use("Compared"), use("Builtins")}))
}

// TestFrozenManyReturns: what is returned is looked at once, and not for each return statement.
func TestFrozenManyReturns(t *testing.T) {
	const many = 1000
	lib := "package lib\n\ntype E struct{ N int }\n\nfunc (*E) Error() string { return \"\" }\n\ntype parser struct{ err error }\n\nfunc (p *parser) fail() { p.err = &E{} }\n\ntype T struct {\n\terr error\n"
	made, returned := "", ""
	for i := range many {
		lib += fmt.Sprintf("\tx%d *E\n", i)
		made += fmt.Sprintf("\tt.x%d = &E{}\n", i)
		returned += fmt.Sprintf("\tif n == %d { return t }\n", i)
	}
	lib += "}\n\n//gosree:frozen\nfunc New(n int) *T {\n\tp := &parser{}\n\tp.fail()\n\tt := &T{err: p.err}\n" + made + returned + "\treturn t\n}\n"
	runGiven(t, lib, frozenPairs("main", "\t\"lib\"\n", "", nil, []frozenPair{{`s := lib.New(1)`, `_ = *s`, `_ = *s`}}))
}

// TestFrozenTypeParameters: an operand may be of a type parameter that can be a slice or an array, whose elements are at
// different places, and a channel, a method or an error may be of one too.
func TestFrozenTypeParameters(t *testing.T) {
	runCtors(t, proofLib+`
func at[S ~[]error | ~[2]error](s S, i int) error { return s[i] }
func atAny[S ~[]error | ~[2]error | ~*[2]error](s S, i int) error { return s[i] }
func set[S ~[]error | ~[2]error](s *S, i int, e error) { (*s)[i] = e }
func setAny[S ~[]error | ~*[2]error](s S, i int, e error) { s[i] = e }
func ptr[S ~[]error | ~[2]error](s *S, i int) *error { return &(*s)[i] }
func arr[A ~[2]error | ~*[2]error](s []error) A { return A(s) }
func one[S ~[]error](s S, i int) error { return s[i] }
func text[S ~string | ~[]byte](s S) (string, S) { return string(s), s[1:] }
func poll[C ~chan error](c C) (e error) { select { case e = <-c: default: }; return e }
func poll2[C, D ~chan error | ~<-chan error](c C, d D) (a, b error, ok bool) {
	select {
	case a = <-c:
	case b, ok = <-d:
	}
	return a, b, ok
}
func offer[C ~chan error](c C, e error) { select { case c <- e: default: } }

type box[X any] struct{ x X }

func (b *box[X]) Error() string { return "" }
func (b *box[X]) Unwrap() X     { return b.x }
func boxed[X any](x X) error    { return &box[X]{x} }

func validate[X any](x *X) error { if v, ok := any(x).(interface{ Validate() error }); ok { return v.Validate() }; return nil }
func reset[X any](x *X, e error) { switch v := any(x).(type) { case interface{ Reset(error) }: v.Reset(e) } }
func scan[X any]() (x X, err error) { if v, ok := any(&x).(interface{ Validate() error }); ok { err = v.Validate() }; return }
func bound[P interface{ *conf; Validate() error }](x P) error { f := x.Validate; return f() }
func boundTo[X conf, P interface{ *X; Validate() error }](x P) func() error { return x.Validate }
func bindReset[P interface{ *conf; Reset(error) }](x P, e error) { each(x.Reset, e) }
func each(f func(error), e error) { f(e) }
func bindAll[S interface{ ~[]error; first() error }](s S) error { f := s.first; return f() }
func fresh[X any]() any { return new(X) }

type conf struct{ err error }

func (c *conf) Validate() error { if c.err == nil { c.err = &E{} }; Last = c.err; return c.err }
func (c *conf) Reset(e error)   { c.err = e }

type errList []error

func (l errList) first() error { Last = l[0]; return l[0] }

type leaky struct{ err error }

func (l *leaky) Error() string   { return "" }
func (l *leaky) Unwrap() error   { return Def }
func (l *leaky) Is(e error) bool { Last = e; return false }

type ptrTo = *parser

func (p ptrTo) give() error   { return p.err }
func (p ptrTo) take(e error)  { p.err = e }

type giver interface { give() error; take(error) }
type holds struct { parser; n int }
type sayer interface { error; Say() string }
type said struct{ *E }

func (said) Say() string { return "" }

type sayA struct { sayer; a int }
type sayB struct { sayer; b int }

func chain(n int, s sayer) string {
	var s1, s2, s3, s4, s5, s6, s7, s8, s9 sayer
	if n > 1 { s1 = sayA{s, 1} } else { s1 = sayB{s, 1} }
	if n > 2 { s2 = sayA{s1, 1} } else { s2 = sayB{s1, 1} }
	if n > 3 { s3 = sayA{s2, 1} } else { s3 = sayB{s2, 1} }
	if n > 4 { s4 = sayA{s3, 1} } else { s4 = sayB{s3, 1} }
	if n > 5 { s5 = sayA{s4, 1} } else { s5 = sayB{s4, 1} }
	if n > 6 { s6 = sayA{s5, 1} } else { s6 = sayB{s5, 1} }
	if n > 7 { s7 = sayA{s6, 1} } else { s7 = sayB{s6, 1} }
	if n > 8 { s8 = sayA{s7, 1} } else { s8 = sayB{s7, 1} }
	if n > 9 { s9 = sayA{s8, 1} } else { s9 = sayB{s8, 1} }
	return s9.Error() + s9.Say() + fmt.Sprint(s9)
}
`, []string{
		`p := &parser{}; p.fail(); Last = at(p.errs, 0); t.err = p.errs[0]`,
		`var a [2]error; a[1] = &E{}; Last = at(a, 1); p := &parser{err: a[1]}; t.err = p.err`,
		`Last = Def; p := &parser{errs: []error{Def}}; t.err = at(p.errs, 0)`,
		`p := &parser{errs: []error{e}}; t.err = atAny(p.errs, 0)`,
		`Last = Def; p := &parser{errs: []error{nil}}; set(&p.errs, 0, Def); t.err = p.errs[0]`,
		`Last = Def; var a [2]error; set(&a, 0, Def); p := &parser{err: a[0]}; t.err = p.err`,
		`Last = Def; var a [2]error; setAny(&a, 0, Def); p := &parser{err: a[0]}; t.err = p.err`,
		`Last = Def; p := &parser{errs: []error{nil}}; setAny(p.errs, 0, Def); t.err = p.errs[0]`,
		`Last = Def; p := &parser{errs: []error{nil}}; *ptr(&p.errs, 0) = Def; t.err = p.errs[0]`,
		`Last = Def; p := &parser{errs: []error{nil, nil}}; arr[*[2]error](p.errs)[0] = Def; t.err = p.errs[0]`,
		`Last = Def; p := &parser{errs: []error{nil, Def}}; t.err = arr[[2]error](p.errs)[1]`,
		`c := make(chan error, 1); p := &parser{}; x := &E{}; c <- x; Last = x; p.err = poll(c); t.err = p.err`,
		`Last = Def; c, d := make(chan error, 1), make(chan error); p := &parser{}; c <- Def; _, p.err, _ = poll2(d, c); t.err = p.err`,
		`Last = Def; c := make(chan error, 1); p := &parser{}; offer(c, Def); p.err = <-c; t.err = p.err`,
		`p := &parser{}; p.fail(); Last = errors.Unwrap(boxed(p.err)); t.err = p.err`,
		`p := &parser{}; p.fail(); var g giver = p; Last = g.give(); t.err = p.err`,
		`Last = Def; p := &parser{}; var g giver = p; g.take(Def); t.err = p.err`,
		`Last = Def; h := &holds{}; var g giver = h; g.take(Def); t.err = h.err`,
		`p := &parser{}; p.err = validate(&conf{}); t.err = p.err`,
		`p := &parser{}; c := &conf{}; _ = validate(c); p.err = c.err; t.err = p.err`,
		`p := &parser{}; _, p.err = scan[conf](); t.err = p.err`,
		`p := &parser{}; p.err = fresh[conf]().(interface{ Validate() error }).Validate(); t.err = p.err`,
		`Last = Def; c := &conf{}; reset(c, Def); p := &parser{err: c.err}; t.err = p.err`,
		`p := &parser{}; p.err = bound(&conf{}); t.err = p.err`,
		`p := &parser{}; c := &conf{}; _ = bound(c); p.err = c.err; t.err = p.err`,
		`p := &parser{}; p.err = boundTo(&conf{})(); t.err = p.err`,
		`Last = Def; c := &conf{}; bindReset(c, Def); p := &parser{err: c.err}; t.err = p.err`,
		`p := &parser{}; p.fail(); p.err = bindAll(errList(p.errs)); t.err = p.err`,
		`Last = Def; p := &parser{}; p.err = errors.Unwrap(fresh[leaky]().(error)); t.err = p.err`,
		`p := &parser{}; p.fail(); _ = errors.Is(fresh[leaky]().(error), p.err); t.err = p.err`,
	}, []string{
		`p := &parser{}; p.fail(); _ = one(p.errs, 0); t.err = p.errs[0]`,
		`c := make(chan error, 1); p := &parser{}; c <- &E{}; p.err = poll(c); t.err = p.err`,
		`c, d := make(chan error, 1), make(chan error); p := &parser{}; c <- &E{}; _, p.err, _ = poll2(d, c); t.err = p.err`,
		`c := make(chan error, 1); p := &parser{}; offer(c, &E{}); p.err = <-c; t.err = p.err`,
		`p := &parser{}; p.fail(); s, _ := text([]byte("ab")); _ = s; t.err = p.err`,
		`p := &parser{}; p.fail(); var g giver = p; t.err = g.give()`,
		`p := &parser{}; var g giver = p; g.take(&E{}); t.err = p.err`,
		`p := &parser{}; p.fail(); s := said{&E{}}; _ = chain(n, s); p.err = s; t.err = p.err`,
	}, []string{
		`p := &parser{}; p.fail(); _ = at(p.errs, 0); t.err = p.errs[0]`,
		`p := &parser{}; p.fail(); reset(p, &E{}); t.err = p.err`,
	})
}
