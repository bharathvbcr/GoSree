package ownership_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"

	"github.com/bharathvbcr/gosree/internal/sharedstd/checker"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

// checkMarkedLines checks the module of files and demands that the lines that end in "// REPORT", and no others, have a
// finding of one of rules.
func checkMarkedLines(t *testing.T, files map[string]string, rules ...string) {
	t.Helper()
	g, err := checker.Analyze([]*analysis.Analyzer{ownership.Analyzer}, loadTempModule(t, "1.27", files), nil)
	if err != nil {
		t.Fatal(err)
	}
	type line struct {
		file string
		n    int
	}
	got := map[line]string{}
	for _, act := range g.Roots {
		for _, d := range act.Diagnostics {
			if slices.ContainsFunc(rules, func(r string) bool { return strings.HasPrefix(d.Message, r) }) {
				p := act.Package.Fset.Position(d.Pos)
				got[line{p.Filename, p.Line}] = d.Message
			}
		}
	}
	for name, src := range files {
		for i, l := range strings.Split(src, "\n") {
			found := ""
			for at, msg := range got {
				if at.n == i+1 && strings.HasSuffix(at.file, "/"+name) {
					found = msg
				}
			}
			if want := strings.HasSuffix(l, "// REPORT"); want != (found != "") {
				t.Errorf("%s:%d: report wanted: %v, got %q\n%s", name, i+1, want, found, l)
			}
		}
	}
}

// A loaded value that is shared leads to the shared memory from inside a struct or an array too.
func TestSharedLoadHandedOverInAStruct(t *testing.T) {
	checkMarkedLines(t, map[string]string{
		"p/p.go": `package p

import (
	"sync"
	"sync/atomic"

	"testmod/ext"
)

type item struct{ n int }

type kv struct {
	k    string
	v, w *item
}

func (e kv) inc()      { e.v.n++ } // REPORT
func (e kv) read() int { return e.v.n }

func use(e kv)              { e.v.n++ } // REPORT
func useLoaded(e kv)        { e.v.n++ } // REPORT
func useOther(e kv)         { e.w.n++ }
func useOwn(e kv)           { e.v.n++ }
func arr(a [1]*item)        { a[0].n++ } // REPORT
func arrOwn(a [1]*item)     { a[0].n++ }
func call(e kv, f func(kv)) { f(e) }

var (
	cur atomic.Pointer[item]
	ec  atomic.Pointer[ext.C]
	m   sync.Map
)

func f(own *item) {
	use(kv{v: cur.Load()})
	kv{v: cur.Load()}.inc()
	arr([1]*item{cur.Load()})
	v, _ := m.Load("a")
	useLoaded(kv{v: v.(*item)})
	ext.Bump(ext.E{P: ec.Load()}) // REPORT
	func(e kv) { e.v.n++ }(kv{v: cur.Load()}) // REPORT
	call(kv{v: cur.Load()}, func(e kv) { e.v.n++ }) // REPORT

	_ = kv{v: cur.Load()}.read()
	useOther(kv{v: cur.Load(), w: &item{}})
	useOwn(kv{v: &item{}, w: cur.Load()})
	arrOwn([1]*item{own})
	_ = ext.Read(ext.E{P: ec.Load()})
}
`,
		"ext/ext.go": `package ext

type C struct{ N int }

type E struct{ P *C }

func Bump(e E)     { e.P.N++ }
func Read(e E) int { return e.P.N }
`}, "SAFE005")
}

// A value of an interface variable that is asserted to a type is not what is of another type.
func TestAssertedTypeRulesOutAPackageVariable(t *testing.T) {
	checkMarkedLines(t, map[string]string{
		"p/p.go": `package p

import (
	"io"
	"net/http"

	"testmod/lib"
)

type counter struct{ n int }

func (c *counter) Write(p []byte) (int, error) { c.n += len(p); return len(p), nil }
func (c *counter) Read(p []byte) (int, error)  { return 0, io.EOF }
func (c *counter) Close() error                { return nil }

func f(b bool) {
	w := io.Discard
	if b {
		w = &counter{}
	}
	if c, ok := w.(*counter); ok {
		c.n++
	}
	var r io.ReadCloser = http.NoBody
	if b {
		r = &counter{}
	}
	switch r := r.(type) {
	case *counter:
		r.n++
	}
	lib.Std.(*lib.W).N++ // REPORT
	lib.Open.(*counter).n++ // REPORT
	lib.Out.(*counter).n++ // REPORT
	lib.Std.(*counter).n++
	http.DefaultTransport.(*http.Transport).MaxIdleConns = 1 // REPORT
}
`,
		"lib/lib.go": `package lib

import "io"

type W struct{ N int }

func (*W) Write(p []byte) (int, error) { return len(p), nil }

var Std io.Writer = &W{}

var Open io.Writer = &W{}

func SetOpen(w io.Writer) { Open = w }

var Out io.Writer
`}, "SAFE006: package variable lib", "SAFE006: package variable io", "SAFE006: package variable http")
}

// var orig = dial holds what dial holds when the variable is set, and nothing that a function stores there later.
func TestInitialValueOfAnotherVariable(t *testing.T) {
	checkMarkedLines(t, map[string]string{"p/p.go": `package p

import "testing"

func real() error { return nil }

var dial = real

var orig = dial

var hooks = struct{ dial, other func() error }{dial: real}

var origHook = hooks.dial

func restore() { dial, hooks.dial = orig, origHook }

func Dial() error { return dial() }

func TestCount(t *testing.T) {
	defer restore()
	n := 0
	dial = func() error { n++; return nil }
	hooks.dial = func() error { t.Logf("dial"); return nil }
	if err := Dial(); err != nil || n != 1 {
		t.Fatal(n, err)
	}
}

// What is stored during initialisation is in the other variable too.
func count() func() int {
	n := 0
	return func() int { n++; return n } // REPORT
}

var next func() int

var hidden func() int

func init() { next = count(); hidden = next; next = nil }

func Next() int { return hidden() }
`}, "SAFE008: ")
}

const outOfSightLib = `package lib

import (
	"iter"
	"net/http"
)

type U struct{ N int }

type T struct {
	N  int
	P  *U
	Us []*U
}

func (t *T) Inc()                { t.P.N++ }
func (t *T) EachW(y func() bool) { t.P.N++; y() }
func (t *T) Get() int            { return t.P.N }

func Do(f func()) { f() }

func Par(fs ...func()) {
	for _, f := range fs {
		f()
	}
}

func MkF(t *T) func()           { return func() { t.P.N++ } }
func MkH(t *T) http.HandlerFunc { return func(http.ResponseWriter, *http.Request) { t.P.N++ } }

type Srv struct{ t *T }

func NewSrv(t *T) *Srv { return &Srv{t} }

func (s *Srv) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.t.P.N++ }

func All(t *T) iter.Seq[*U] {
	return func(y func(*U) bool) {
		for _, u := range t.Us {
			if !y(u) {
				return
			}
		}
	}
}
`

const outOfSightHead = `package p

import (
	"bytes"
	"context"
	"fmt"
	"iter"
	"net/http"
	"time"

	"testmod/lib"
)

type (
	W = http.ResponseWriter
	R = *http.Request
)

var (
	g   = &lib.T{P: &lib.U{}}
	cfg = map[string]string{"a": "b"}
	_   = fmt.Sprint
	_   = context.Background
	_   = time.Now
	_   bytes.Buffer
)

func adder(t *lib.T) func()           { return func() { t.P.N++ } }
func vals(t *lib.T) iter.Seq[*lib.T]  { return func(y func(*lib.T) bool) { y(t) } }
func useG()                           { y := g; func() { y.P.N++ }() }
func rec(t *lib.T, n int)             { if n > 0 { rec(t, n-1); adder(t)() } }
func od(t *lib.T, n int)              { if n > 0 { ev(t, n-1) }; adder(t)() }
func ev(t *lib.T, n int)              { if n > 0 { od(t, n-1) } }
func even(t *lib.T, n int) bool       { return n == 0 || odd(t, n-1) }
func odd(t *lib.T, n int) bool        { return n != 0 && even(t, n-1) }

func each(n int, f func(int)) {
	for i := range n {
		go f(i)
	}
}

`

// perLine puts each of racy and clean into a function on one line, in the place of %s in form.
func perLine(form string, racy, clean []string) string {
	out := ""
	for _, b := range racy {
		out += "func _() { " + strings.Replace(form, "%s", b, 1) + " } // REPORT\n"
	}
	for _, b := range clean {
		out += "func _() { " + strings.Replace(form, "%s", b, 1) + " }\n"
	}
	return out
}

// SAFE008 follows a handler that a literal registers as far as it can name what is written. What a returned function, a
// function value, an iterator or a method value of another package writes, it does not see, and there the registration
// is reported.
func TestHandlerWritesOutOfSight(t *testing.T) {
	racy := []string{
		"lib.MkF(x)()", "lib.MkH(x)(w, r)", "lib.NewSrv(x).ServeHTTP(w, r)", "for u := range lib.All(x) { u.N++ }",
		"lib.Par(func() { x.P.N++ })", "adder(x)()", "rec(x, 3)", "ev(x, 3)", "lib.Do(x.Inc)",
		// Package variables, where the write is not to the variable by its name (SAFE006).
		"y := g; func() { y.P.N++ }()", "for range g.EachW { }", "for t := range vals(g) { t.P.N++ }",
		"y := g; lib.Do(func() { y.P.N++ })", "f := g.Inc; f()", "useG()",
	}
	clean := []string{
		"", "println(x.N)", "logf()", "for _, u := range x.Us { println(u.N) }", "y := *x; y.N = 3; println(y.N)",
		"ch <- x.N", "http.Error(w, fmt.Sprint(x.N), 500)", "even(x, 3)", "lib.Do(func() { println(x.N) })",
		"http.ServeContent(w, r, \"a\", time.Time{}, bytes.NewReader(data))",
		"c, stop := context.WithCancel(ctx); defer stop(); _ = c",
		`println(cfg["a"])`, "for k, v := range cfg { fmt.Fprintln(w, k, v) }", "y := g; println(y.N, y.Get())",
		`http.DefaultClient.Get("x")`,
	}
	const vars = "x, m, ch, data, ctx := &lib.T{P: &lib.U{}}, http.NewServeMux(), make(chan int, 9), []byte{1}, context.Background(); " +
		"logf := func() { println(x.N) }; _, _, _, _ = ch, data, ctx, logf; "
	checkMarkedLines(t, map[string]string{
		"lib/lib.go": outOfSightLib,
		"p/p.go": outOfSightHead +
			perLine(vars+`reg := func(f http.HandlerFunc) { m.HandleFunc("/", f) }; reg(func(w W, r R) { %s })`, racy, clean),
	}, "SAFE002: ", "SAFE008: ")
}

// The same for what an error leads to, which is written once it is asserted to be a type that is no interface.
func TestHandlerWritesErrorOutOfSight(t *testing.T) {
	racy := []string{
		"var e *E; if errors.As(s.err, &e) { e.N++ }", "if e, ok := errors.AsType[*E](s.err); ok { e.N++ }",
		"lib.Wrap(s.err).(*E).N++", "lib.BumpErr(s.err)", `var m sync.Map; m.Store("a", s.err); v, _ := m.Load("a"); v.(*E).N++`,
		// The function has an error among its arguments, and writes a package variable.
		"lib.Count(1, nil)",
	}
	clean := []string{
		"println(s.err.Error(), errors.Is(s.err, context.Canceled))", "lib.Msg(s.err)", "logErr(s.err)", "stop(s.err)",
		`_ = fmt.Errorf("x: %w", s.err); _ = errors.Join(s.errs...)`, "logErrs([]error{s.err})", "to.Put(s.err)",
		"var e *E; if errors.As(s.err, &e) { println(e.N) }", "println(lib.Wrap(s.err).(*E).N)", "h := &S{err: s.err}; h.err = nil",
		"mu.Lock(); lib.BumpErr(s.err); mu.Unlock()", "println(v.Get())",
	}
	const vars = "s, m, v := &S{err: &E{}, errs: []error{&E{}}}, http.NewServeMux(), val{p: &atomic.Pointer[E]{}}; _ = v; "
	checkMarkedLines(t, map[string]string{
		"lib/lib.go": `package lib

import "errors"

type E struct{ N int }

func (e *E) Error() string { return "e" }

func Wrap(err error) error { return errors.Join(err) }

func Msg(err error) string { return err.Error() }

func BumpErr(err error) {
	var e *E
	if errors.As(err, &e) {
		e.N++
	}
}

var counts = map[int]int{}

func Count(n int, err error) { m := counts; func() { m[n]++ }() }
`,
		"p/p.go": `package p

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"

	"testmod/lib"
)

type (
	E = lib.E
	S struct {
		err  error
		errs []error
	}
	val struct{ p *atomic.Pointer[E] }
)

// Get has a receiver that is no pointer, and keeps memory behind one of sync/atomic.
func (v val) Get() int { return v.p.Load().N }

var (
	mu      sync.Mutex
	logErr  func(error)
	logErrs func([]error)
	stop    context.CancelCauseFunc
	to      interface{ Put(error) }
)

` + perLine(vars+`func() { m.HandleFunc("/", func(http.ResponseWriter, *http.Request) { _ = *s; %s }) }()`, racy, clean),
	}, "SAFE002: ", "SAFE008: ")
}

// A handler that a literal passes on to another package is reported where the literal has it from outside, also if it is
// checked in place.
func TestHandlerPassedOnInACallback(t *testing.T) {
	racy := []string{"n++", "func() { n++ }()", "y := g; lib.Do(func() { y.P.N++ })"}
	const vars = "m, n := http.NewServeMux(), 0; _ = n; "
	src := outOfSightHead
	for _, form := range []string{
		`reg := func(f http.HandlerFunc) { lib.Handle(m, f) }; reg(func(W, R) { %s })`,
		`func(f http.HandlerFunc) { lib.Handle(m, f) }(func(W, R) { %s })`,
	} {
		src += perLine(vars+form, racy, []string{"", "println(n)"})
		// In a callback n is not owned, whatever the handler does with it: the function around it may write n.
		src += perLine(vars+"lib.Do(func() { "+form+" }); n++", append(racy, "println(n)"), []string{""})
	}
	checkMarkedLines(t, map[string]string{
		"lib/lib.go": outOfSightLib + `
func Handle(m *http.ServeMux, f http.HandlerFunc) { m.HandleFunc("/", f) } // REPORT
`,
		"p/p.go": src,
	}, "SAFE002: ", "SAFE008: ")
}

// One literal that a call starts several times, and two that it starts at once.
func TestStartedTogetherWriteOutOfSight(t *testing.T) {
	racy := []string{
		"each(4, func(int) { adder(x)() })", "each(4, func(int) { lib.MkF(x)() })",
		"par(func() { x.Us[0].N++ }, func() { lib.Use(x.Us[0].N) })",
		"par(func() { i := 0; x.Us[i].N++ }, func() { i := 0; lib.Use(x.Us[i].N) })",
		"par(func() { u := x.Us[0]; u.N++ }, func() { lib.Use(x.Us[0].N) })",
		"par(func() { lib.Use(x.Us[0].N) }, func() { x.Us[0].N++ })",
		"par(func() { for _, u := range x.Us { u.N++ } }, func() { lib.Use(x.Us[0].N) })",
		"par(func() { x.Us[0].N++ }, func() { lib.Use(x.P.N) })",
		"par(func() { adder(x)() }, func() { lib.Use(x.P.N) })",
	}
	clean := []string{
		"each(4, func(int) { lib.Use(x.Us[0].N) })",
		"par(func() { x.Us[0].N++ }, func() { x.N++; lib.Use(x.N) })",
		"par(func() { x.N++; lib.Use(x.Us[0].N) }, func() { lib.Use(x.Us[0].N) })",
		"par(func() { lib.Use(x.Us[0].N) }, func() { lib.Use(x.Us[0].N) })",
		"par(func() { s.a[0]++ }, func() { lib.Use(s.us[0].N) })",
	}
	checkMarkedLines(t, map[string]string{
		"lib/lib.go": outOfSightLib + "\nvar sink = make(chan int, 1)\n\nfunc Use(n int) { sink <- n; <-sink }\n",
		"p/p.go": outOfSightHead + "func par(a, b func()) { done := make(chan int); go func() { a(); close(done) }(); b(); <-done }\n" +
			perLine("x, s := &lib.T{P: &lib.U{}, Us: []*lib.U{{}}}, &struct{ a []int; us []*lib.U }{}; _, _ = x, s; func() { %s }()", racy, clean),
	}, "SAFE002: the closure is captured by a goroutine started by", "SAFE004: ")
}

// An exported variable is guarded by an exported mutex, and that is held across a builtin too.
func TestExportedMutexAtBuiltin(t *testing.T) {
	const lib = `package lib

import "sync"

var Mu sync.Mutex

//gosree:guarded_by Mu
var L []*int

//gosree:guarded_by Mu
var N int

var MuPtr = &Mu

func Un() { Mu.Unlock() }

func Add(p *int) { Mu.Lock(); L = append(L, p); Mu.Unlock() } // REPORT
`
	const own = `package own

import "sync"

var Mu sync.Mutex

//gosree:guarded_by Mu
var L []*int

func Add(p *int) { Mu.Lock(); L = append(L, p); Mu.Unlock() }
func Bad(p *int) { Mu.Lock(); Mu.Unlock(); L = append(L, p) } // REPORT
`
	// Each is a package of its own: what it does with a mutex anywhere counts.
	pkg := func(body string) string {
		return "package p\n\nimport (\n\t\"sync\"\n\n\t\"testmod/lib\"\n)\n\nvar _ sync.Mutex\n\n" + body + "\n"
	}
	checkMarkedLines(t, map[string]string{
		"lib/lib.go": lib,
		"own/own.go": own,
		"ok/p.go": pkg(`func f(p *int) { lib.Mu.Lock(); lib.L = append(lib.L, p); lib.Mu.Unlock() }
func g() { lib.Mu.Lock(); defer lib.Mu.Unlock(); lib.N = len(lib.L); println(); lib.N = min(lib.N, 3) }
func h(p *int) { lib.Mu.Lock(); lib.Mu.Unlock(); lib.L = append(lib.L, p) } // REPORT
type S struct{ mu sync.Mutex }
func (s *S) other() { var l sync.Mutex; s.mu.Lock(); l.Lock(); l.Unlock(); s.mu.Unlock() }`),
		"p1/p.go": pkg(`func f(p *int, m *sync.Mutex) { lib.Mu.Lock(); m.Unlock(); lib.L = append(lib.L, p) } // REPORT`),
		"p2/p.go": pkg(`func f(p *int) { lib.Mu.Lock(); go lib.Un(); lib.L = append(lib.L, p) } // REPORT`),
		"p3/p.go": pkg(`func f(p *int) { lib.Mu.Lock(); lib.MuPtr.Unlock(); lib.L = append(lib.L, p) } // REPORT`),
		"p4/p.go": pkg("var u = lib.Mu.Unlock\nfunc f(p *int) { lib.Mu.Lock(); u(); lib.L = append(lib.L, p) } // REPORT"),
		"p5/p.go": pkg("func un() { lib.Mu.Unlock() }\nfunc f(p *int) { lib.Mu.Lock(); go un(); lib.L = append(lib.L, p) } // REPORT"),
		"p6/p.go": pkg("func un(l sync.Locker) { l.Unlock() }\nfunc f(p *int) { lib.Mu.Lock(); go un(lib.MuPtr); lib.L = append(lib.L, p) } // REPORT"),
	}, "SAFE009: ")
}

// A variable of a number or of a plain struct, which is safe to share as a value, is written by a handler out of sight
// too, and so is one of another package or behind an interface method. What has a lock of its own, what is a copy and what
// a table of functions holds is not written.
func TestHandlerWritesPlainAndForeignVariables(t *testing.T) {
	racy := []string{
		"f := hits.Inc; f()", "adder(&num)()", "f := pt.Inc; f()", "adder(&arr[0])()", "var i incer = viaNum{}; i.Inc()",
		"f := lib.Bad.Inc; f()", "lib.IncHidden()", "fmt.Sscan(\"1\", &num)", "f := rd.ReadByte; f()",
		"var a atomic.Pointer[lib.T]; a.Store(g); a.Load().N++", "var m sync.Map; m.Store(1, g); v, _ := m.Load(1); v.(*lib.T).N++",
		"writers[\"a\"]()",
	}
	clean := []string{
		"lib.GetReg().Inc()", "lib.Def.Inc()", "f := lib.Def.Inc; f()", "ops[\"a\"](2)", "for _, f := range list { f() }",
		"c := root.clone(); c.v = 2", "h := hdr.Clone(); h.Set(\"a\", \"b\")", "q := base.Query(); q.Set(\"a\", \"b\")",
		"b := bytes.Clone(raw); b[0]++", "x := lib.Fresh(raw); x[0]++", "_ = num + pt.n",
	}
	const vars = "m, n := http.NewServeMux(), new(int); "
	checkMarkedLines(t, map[string]string{
		"lib/lib.go": `package lib

import "sync"

type T struct{ N int; B []int }

func (t *T) Inc() { t.N++ }

type Reg struct { mu sync.Mutex; m map[string]int }

func (r *Reg) Inc() { r.mu.Lock(); defer r.mu.Unlock(); r.m["a"]++ }

type Unlocked struct { mu sync.Mutex; N int }

func (u *Unlocked) Inc() { u.N++ }
func (u *Unlocked) Do()  { u.mu.Lock(); u.mu.Unlock() }

var (
	Def    = &Reg{m: map[string]int{}}
	Bad    Unlocked
	hidden = &T{}
)

func GetReg() *Reg          { return Def }
func IncHidden()            { f := hidden.Inc; f() }
func Fresh(b []byte) []byte { return append([]byte(nil), b...) }
`,
		"p/p.go": `package p

import (
	"bytes"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"

	"testmod/lib"
)

type counter int

func (c *counter) Inc() { *c++ }

type point struct{ n int }

func (p *point) Inc() { p.n++ }

type incer interface{ Inc() }

type viaNum struct{}

func (viaNum) Inc() { f := hits.Inc; f() }

type node struct { v int; next *node }

func (n *node) clone() *node { c := *n; return &c }

func adder(p *int) func() { return func() { *p++ } }

var (
	hits    counter
	num     int
	pt      point
	arr     [4]int
	g       = &lib.T{}
	rd      = bytes.NewBufferString("abc")
	root    = &node{}
	hdr     = http.Header{}
	base    = &url.URL{}
	raw     = []byte("abc")
	ops     = map[string]func(int) int{"a": func(i int) int { return 2 * i }}
	list    = []func(){func() {}}
	writers = map[string]func(){"a": func() { f := hits.Inc; f() }}
	_       = fmt.Sprint
	_       sync.Map
	_       atomic.Int32
)

` + perLine(vars+`func() { m.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { _ = *n; %s }) }()`, racy, clean),
	}, "SAFE002: ", "SAFE008: ")
}

// A function that captured nothing and is given to several goroutines is reported if it writes a package variable out
// of sight.
func TestFunctionStartedSeveralTimes(t *testing.T) {
	racy := []string{
		"f := g.Inc; f()", "adder(g)()", "for p := range slices.Values([]*T{g}) { p.n++ }",
	}
	clean := []string{"", "_ = g.n", "mu.Lock(); defer mu.Unlock(); f := g.Inc; f()"}
	src := `package p

import (
	"slices"
	"sync"
)

type T struct{ n int; xs []int }

func (t *T) Inc() { t.n++ }

func adder(t *T) func() { return func() { t.n++ } }

var (
	g  = &T{}
	mu sync.Mutex
	_  = slices.Values[[]int]
)

`
	for _, run := range []string{"for range 2 { wg.Go(f) }", "wg.Go(f); wg.Go(f)"} {
		src += perLine("var wg sync.WaitGroup; run := func(f func()) { "+run+" }; run(func() { %s }); wg.Wait()", racy, clean)
	}
	checkMarkedLines(t, map[string]string{"p/p.go": src}, "SAFE003: ")
}

// The package that declares an exported mutex may unlock it where an importer cannot tell: in a method called through
// an interface, or by the address in some value.
func TestExportedMutexUnlockedOutOfSight(t *testing.T) {
	const head = `package %s

import "sync"

var Mu sync.Mutex

//gosree:guarded_by Mu
var N int

`
	user := func(lib, body string) string {
		return "package p\n\nimport \"testmod/" + lib + "\"\n\n" +
			"func closeIt(c interface{ Close() }) { c.Close() }\n\n" + body + "\n"
	}
	checkMarkedLines(t, map[string]string{
		"iface/l.go":  fmt.Sprintf(head, "iface") + "type fin struct{}\n\nfunc (fin) Close() { Mu.Unlock() }\n\nvar F interface{ Close() } = fin{}\n",
		"deep/l.go":   fmt.Sprintf(head, "deep") + "type fin struct{}\n\nfunc un() { Mu.Unlock() }\nfunc (fin) Close() { un() }\n\nvar F interface{ Close() } = fin{}\n",
		"locker/l.go": fmt.Sprintf(head, "locker") + "type Lk struct{ *sync.Mutex }\n\nfunc Handle() Lk { return Lk{&Mu} }\nfunc Rel(l sync.Locker) { l.Unlock() }\n",
		"clean/l.go":  fmt.Sprintf(head, "clean") + "type fin struct{}\n\nfunc (fin) Close() { Mu.Lock(); defer Mu.Unlock() }\n\nvar F interface{ Close() } = fin{}\n",
		"p1/p.go":     user("iface", "func f(x []int) { iface.Mu.Lock(); closeIt(iface.F); x = append(x, 1); iface.N = len(x) } // REPORT"),
		"p2/p.go":     user("deep", "func f(x []int) { deep.Mu.Lock(); x = append(x, 1); closeIt(deep.F); deep.N = len(x) } // REPORT"),
		"p3/p.go":     user("locker", "func f(x []int) { locker.Mu.Lock(); x = append(x, 1); locker.Rel(locker.Handle()); locker.N = len(x) } // REPORT"),
		"p4/p.go":     user("clean", "func f(x []int) { clean.Mu.Lock(); x = append(x, 1); clean.N = len(x); clean.Mu.Unlock() }"),
	}, "SAFE009: ")
}

// The findings of a package come in the same order each time, also where a handler variable has several values.
func TestOrderOfHandlersHeldAtInit(t *testing.T) {
	src := "package p\n\nimport \"net/http\"\n\nvar H http.HandlerFunc\n\n"
	for i := range 6 {
		src += fmt.Sprintf("func h%d() http.HandlerFunc { n := 0; return func(http.ResponseWriter, *http.Request) { n++; println(n) } }\n", i) +
			fmt.Sprintf("func init() { H = h%d() }\nfunc init() { http.HandleFunc(\"/%d\", H) }\n", i, i)
	}
	pkgs := loadTempModule(t, "1.27", map[string]string{"p/p.go": src})
	var first []string
	for range 8 {
		g, err := checker.Analyze([]*analysis.Analyzer{ownership.Analyzer}, pkgs, nil)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, d := range g.Roots[0].Diagnostics {
			got = append(got, fmt.Sprint(g.Roots[0].Package.Fset.Position(d.Pos), d.Message))
		}
		if len(got) < 6 {
			t.Fatalf("%d findings, want one for each handler at least", len(got))
		}
		if first == nil {
			first = got
		} else if !slices.Equal(got, first) {
			t.Fatalf("got\n%s\nbefore it was\n%s", strings.Join(got, "\n"), strings.Join(first, "\n"))
		}
	}
}

// Each *T of the source is a types.Type of its own. A walk that takes them for different types goes over a chain of
// assertions once for each, and stops at its limit.
func TestLongChainOfAssertions(t *testing.T) {
	src := "package p\n\nimport \"io\"\n\ntype C struct{ n int }\n\nfunc (c *C) Write(p []byte) (int, error) { return 0, nil }\n\nfunc F(k int) {\n\tw := io.Discard\n"
	for i := range 300 {
		src += fmt.Sprintf("\tif k == %d { if c, ok := w.(*C); ok { c.n++; w = c } else if d, ok := w.(io.StringWriter); ok { w = d.(io.Writer) } }\n", i)
	}
	checkMarkedLines(t, map[string]string{"p/p.go": src + "}\n"}, "SAFE006: ")
}

// t.Run waits for what it is given, so a literal that passes its parameter to it hands nothing over.
func TestLiteralGivesItsParameterToRun(t *testing.T) {
	checkMarkedLines(t, map[string]string{
		"p/p.go": `package p

import "testing"

func via(t *testing.T, f func(*testing.T)) {
	each := func(g func(*testing.T)) { t.Run("x", g) }
	each(f)
}
`,
	}, "SAFE002: ")
}
