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
// finding of one of rules. Those that end in "// EITHER" are not looked at.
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
			if strings.HasSuffix(l, "// EITHER") {
				continue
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
// function value, an iterator or a method value writes, it does not see, and there the registration is reported if all
// of the way to the write is in this package.
func TestHandlerWritesOutOfSight(t *testing.T) {
	racy := []string{
		"adder(x)()", "rec(x, 3)", "ev(x, 3)",
		// Package variables, where the write is not to the variable by its name (SAFE006).
		"y := g; func() { y.P.N++ }()", "for range g.EachW { }", "for t := range vals(g) { t.P.N++ }", "f := g.Inc; f()", "useG()",
	}
	clean := []string{
		"", "println(x.N)", "logf()", "for _, u := range x.Us { println(u.N) }", "y := *x; y.N = 3; println(y.N)",
		"ch <- x.N", "http.Error(w, fmt.Sprint(x.N), 500)", "even(x, 3)", "lib.Do(func() { println(x.N) })",
		"http.ServeContent(w, r, \"a\", time.Time{}, bytes.NewReader(data))",
		"c, stop := context.WithCancel(ctx); defer stop(); _ = c",
		`println(cfg["a"])`, "for k, v := range cfg { fmt.Fprintln(w, k, v) }", "y := g; println(y.N, y.Get())",
		`http.DefaultClient.Get("x")`,
		// Known misses: a result of another package leads to the write, or another package runs the literal, maybe under a
		// lock.
		"lib.MkF(x)()", "lib.MkH(x)(w, r)", "lib.NewSrv(x).ServeHTTP(w, r)", "for u := range lib.All(x) { u.N++ }",
		"lib.Par(func() { x.P.N++ })", "y := g; lib.Do(func() { y.P.N++ })",
	}
	const vars = "x, m, ch, data, ctx := &lib.T{P: &lib.U{}}, http.NewServeMux(), make(chan int, 9), []byte{1}, context.Background(); " +
		"logf := func() { println(x.N) }; _, _, _, _ = ch, data, ctx, logf; "
	checkMarkedLines(t, map[string]string{
		"lib/lib.go": outOfSightLib,
		"p/p.go": outOfSightHead +
			perLine(vars+`reg := func(f http.HandlerFunc) { m.HandleFunc("/", f) }; reg(func(w W, r R) { %s })`, racy, clean),
	}, "SAFE002: ", "SAFE008: ")
}

// The same for what an error leads to. That is written once it is asserted to be a type that is no interface, but the way
// there is through package errors or an interface, and is not followed.
func TestHandlerWritesErrorOutOfSight(t *testing.T) {
	misses := []string{
		"var e *E; if errors.As(s.err, &e) { e.N++ }", "if e, ok := errors.AsType[*E](s.err); ok { e.N++ }",
		"lib.Wrap(s.err).(*E).N++", "lib.BumpErr(s.err)", `var m sync.Map; m.Store("a", s.err); v, _ := m.Load("a"); v.(*E).N++`,
	}
	racy := []string{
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

` + perLine(vars+`func() { m.HandleFunc("/", func(http.ResponseWriter, *http.Request) { _ = *s; %s }) }()`, racy, append(clean, misses...)),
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
		"each(4, func(int) { adder(x)() })",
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
		// One writes a package variable, not what both share.
		"par(func() { lib.Use(x.Us[0].N); incOther() }, func() { lib.Use(x.Us[0].N) })",
		// Known miss: a function that another package returned writes it.
		"each(4, func(int) { lib.MkF(x)() })",
	}
	checkMarkedLines(t, map[string]string{
		"lib/lib.go": outOfSightLib + "\nvar sink = make(chan int, 1)\n\nfunc Use(n int) { sink <- n; <-sink }\n",
		"p/p.go": outOfSightHead + "func par(a, b func()) { done := make(chan int); go func() { a(); close(done) }(); b(); <-done }\n" +
			"var other = &lib.U{}\n\nfunc incOther() { u := other; func() { u.N++ }() }\n" +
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
		"lib.IncHidden()", "f := rd.ReadByte; f()", "f := lib.Num.Inc; f()",
	}
	clean := []string{
		"lib.GetReg().Inc()", "lib.Def.Inc()", "f := lib.Def.Inc; f()", "ops[\"a\"](2)", "for _, f := range list { f() }",
		"c := root.clone(); c.v = 2", "h := hdr.Clone(); h.Set(\"a\", \"b\")", "q := base.Query(); q.Set(\"a\", \"b\")",
		"b := bytes.Clone(raw); b[0]++", "x := lib.Fresh(raw); x[0]++", "_ = num + pt.n",
		// Known misses: a type with a mutex may write under it, what a sync.Map or an atomic.Pointer keeps is not followed, nor
		// what a table of functions holds or a list of arguments.
		"f := lib.Bad.Inc; f()", "var a atomic.Pointer[lib.T]; a.Store(g); a.Load().N++",
		"var a atomic.Value; a.Store(g); a.Load().(*lib.T).N++", "fmt.Sscan(\"1\", &num)", "writers[\"a\"]()",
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
	Num    T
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
		"f := g.Inc; f()", "adder(g)()", "f := g.Sort; f()",
	}
	clean := []string{
		"", "_ = g.n", "mu.Lock(); defer mu.Unlock(); f := g.Inc; f()",
		// Known miss: an iterator of another package.
		"for p := range slices.Values([]*T{g}) { p.n++ }",
	}
	src := `package p

import (
	"slices"
	"sync"
)

type T struct{ n int; xs []int }

func (t *T) Inc()  { t.n++ }
func (t *T) Sort() { slices.Sort(t.xs) }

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

// inHandler registers a handler with the body %s through a literal.
const inHandler = `m := http.NewServeMux(); reg := func(f http.HandlerFunc) { m.HandleFunc("/", f) }; reg(func(w http.ResponseWriter, r *http.Request) { %s })`

// Only a write to a variable of another package that SAFE006 reports stands for the other writes to it: not one at the
// start of main, and not one that a directive accepts.
func TestQuietWriteHidesNoOther(t *testing.T) {
	src := `package main

import (
	"net/http"

	"testmod/lib"
)

func main() {
	lib.Def = lib.New()
	lib.Def.N = 3
	lib.Def.Inc()
	setup()
}

func reset() {
	lib.Accepted = 1 //gosree:unsafe(SAFE006) one at a time
}

func setup() { lib.Count = 5 }

func loud() { go func() { lib.Loud.N++ }() } // REPORT

func adder(n *int) func() { return func() { *n++ } }

`
	checkMarkedLines(t, map[string]string{
		"lib/lib.go": `package lib

type T struct{ N int; M map[string]int }

func New() *T { return &T{M: map[string]int{}} }

func (t *T) Inc()          { t.N++ }
func (t *T) Get() int      { return t.N }
func (t *T) Adder() func() { return func() { t.N++ } }

var (
	Def, Loud       = New(), New()
	Count, Accepted int
)
`,
		"p/p.go": src + perLine(inHandler, []string{
			"inc := lib.Def.Inc; inc()", "m := lib.Def.M; func() { m[\"a\"]++ }()", "adder(&lib.Count)()",
			"adder(&lib.Accepted)()",
		}, []string{
			"_ = lib.Def.N + lib.Count", "get := lib.Def.Get; _ = get()", "inc := lib.Loud.Inc; inc()",
			"lib.Def.Adder()()", // a known miss: a function that another package returned
		}),
	}, "SAFE002: ", "SAFE006: ")
}

// What a sync.Once fills is no write of the handler that calls Do.
func TestHandlerFillsOnce(t *testing.T) {
	src := `package p

import (
	"net/http"
	"sync"

	"testmod/lib"
)

type T struct{ n int }

func (t *T) Inc() { t.n++ }

var (
	once, once2, once3, once4, once5, once6 sync.Once

	v    *T
	cfg  map[string]string
	bare *T // read without the Once
	hid  *T // written out of sight elsewhere
	late *T
	seen *T // read by a function that is only called after the Once
)

func get() *T      { once.Do(func() { v = &T{} }); return v }
func load()        { cfg = map[string]string{"a": "b"} }
func ready()       { once2.Do(load) }
func getBare() *T  { once3.Do(func() { bare = &T{} }); return bare }
func peek() int    { return bare.n }
func getHid() *T   { once4.Do(func() { hid = &T{} }); return hid }
func bump()        { inc := getHid().Inc; inc() }
func getLate() *T  { l := late; once5.Do(func() { late = &T{} }); if l != nil { return l }; return late }
func render() int  { return seen.n }
func getSeen() int { once6.Do(func() { seen = &T{} }); return render() }

type lazy struct {
	once sync.Once
	t    *T
	n    int
	name string
}

func (l *lazy) get() *T { l.once.Do(func() { l.t = &T{}; l.n = 2 }); return l.t }

type lazy2 struct {
	once sync.Once
	t    *T
}

func (l *lazy2) init()        { l.once.Do(func() { l.t = &T{} }) }
func (l *lazy2) viaInit() int { l.init(); return l.t.n }

type early struct {
	once sync.Once
	t    *T
}

func (e *early) get() *T { e.once.Do(func() { e.t = &T{} }); return e.t }
func (e *early) has() bool { return e.t != nil }

type kept struct {
	once sync.Once
	t    *T
}

func (k *kept) get() *T { k.once.Do(func() { k.t = &T{} }); return k.t }
func (k *kept) bump()   { inc := k.get().Inc; inc() }

type other struct {
	once sync.Once
	t    *T
}

func (o *other) get(p *other) *T { p.once.Do(func() { o.t = &T{} }); return o.t }

type again struct {
	once sync.Once
	t    *T
}

func (a *again) get() *T { a.once.Do(func() { a.t = &T{} }); return a.t }
func (a *again) reset()  { a.once = sync.Once{} }

type counted struct {
	once sync.Once
	n    *int
}

func (c *counted) get() int { c.once.Do(func() { *c.n++ }); return 0 }

var (
	lz = &lazy{name: "a"}
	l2 = &lazy2{}
	er = &early{}
	kp = &kept{}
	ag = &again{}
	ot = &other{}
	co = &counted{n: new(int)}
	ov = sync.OnceValue(func() *T { return &T{} })
)

`
	checkMarkedLines(t, map[string]string{
		"lib/lib.go": `package lib

import "sync"

type T struct{ N int }

var (
	once, once2 sync.Once
	inst, bare  *T
	Lz          = &Lazy{}
)

func Get() *T  { once.Do(func() { inst = &T{} }); return inst }
func Bare() *T { once2.Do(func() { bare = &T{} }); return bare }
func Peek() *T { return bare }

type Lazy struct {
	once sync.Once
	t    *T
}

func (l *Lazy) Get() *T { l.once.Do(func() { l.t = &T{} }); return l.t }
`,
		"p/p.go": src + perLine(inHandler, []string{
			"inc := get().Inc; inc()", "inc := lz.get().Inc; inc()",
		}, []string{
			// Known misses: something else reads or writes the memory without the Once, or the Once runs again.
			"_ = getBare().n", "_ = getHid().n", "_ = getLate().n", "_ = er.get().n", "_ = kp.get().n", "_ = ag.get().n", "_ = ot.get(ot).n",
			"_ = lib.Bare().N",
			"", "_ = co.get()", "_ = getSeen()", "_ = ov().n", "_ = lib.Get().N", "_ = lib.Lz.Get().N",
		}),
		// In a package of their own, since a write out of sight anywhere counts.
		"q/q.go": strings.Replace(src, "package p", "package q", 1) + perLine(inHandler, nil, []string{
			"_ = get().n", "ready(); _ = cfg[\"a\"]", "once2.Do(load); println(cfg[\"a\"])", "_ = lz.get().n", "_ = l2.viaInit()",
			"_ = lib.Get().N",
		}),
	}, "SAFE002: ")
}

// A write that a helper makes under a package mutex is left out, whatever else uses the variable.
func TestHandlerWritesUnderLockOfHelper(t *testing.T) {
	src := `package p

import (
	"net/http"
	"sync"
)

type T struct{ n int }

func (t *T) Inc()     { t.n++ }
func (t *T) Get() int { return t.n }

var (
	mu, mu2 sync.Mutex
	rw      sync.RWMutex

	a, b, c, d, e, f, g, i, j, k, l = &T{}, &T{}, &T{}, &T{}, &T{}, &T{}, &T{}, &T{}, &T{}, &T{}, &T{}

	kept *T
)

func asm() // in a file for the assembler

func locked(f func())   { mu.Lock(); defer mu.Unlock(); f() }
func locked2(f func())  { mu2.Lock(); defer mu2.Unlock(); f() }
func rlocked(f func())  { rw.RLock(); defer rw.RUnlock(); f() }
func after(f func())    { mu.Lock(); mu.Unlock(); f() }
func lock() func()      { mu.Lock(); return mu.Unlock }
func unlocked() func()  { mu.Lock(); mu.Unlock(); return func() {} }
func readB() int        { return b.n }
func leakC() *T         { return c }
func leakI() *T         { mu.Lock(); defer mu.Unlock(); return i }
func leakJ()            { mu.Lock(); kept = j; mu.Unlock() }
func leakK() int        { mu.Lock(); x := id(k); mu.Unlock(); return x.n }
func id(t *T) *T        { return t }


`
	checkMarkedLines(t, map[string]string{
		"p/p.s": "",
		"p/p.go": src + perLine(inHandler, []string{
			"rlocked(d.Inc)", "after(e.Inc)", "asm(); f := l.Inc; f()",
		}, []string{
			"locked(a.Inc)", "defer lock()(); f := a.Inc; f()", "locked(func() { println(a.n) })", "mu.Lock(); println(a.Get()); mu.Unlock()",
			// Known misses: other uses of the variable have no lock, or another one, or the helper has released it again.
			"locked(b.Inc)", "locked(c.Inc)", "locked(i.Inc)", "locked(j.Inc)", "locked(k.Inc)", "locked(f.Inc); locked2(f.Inc)",
			"defer unlocked()(); f := g.Inc; f()",
		}),
	}, "SAFE002: ")
}

// A value that is given as an interface is written where a method that is called writes it, and it is seen which one that is.
func TestHandlerReadsThroughInterface(t *testing.T) {
	src := `package p

import (
	"fmt"
	"log"
	"net/http"
)

var _ = log.Flags

type T struct{ n int; m map[string]int }

func (t *T) Get() int       { return t.n }
func (t *T) Inc() int       { t.n++; return t.n }
func (t *T) String() string { return fmt.Sprint(t.n) }
func (t *T) Self() *T       { return t }

// Bad counts how often it is printed.
type Bad struct{ n int }

func (b *Bad) String() string { b.n++; return "" }
func (b *Bad) Get() int       { b.n++; return b.n }

type (
	getter interface{ Get() int }
	incer  interface{ Inc() int }
	selfer interface{ Self() *T }
	wrap   struct{ *T }
	holds  struct{ B *Bad }
)

var (
	st   = &T{}
	hits = map[string]int{}
	ws   = wrap{st}
)

// num reads what the value holds.
func num(v any) int {
	switch v := v.(type) {
	case *T:
		return v.n
	case *Bad:
		return v.n
	}
	return 0
}

func show(g getter) int { return g.Get() }
func more(g incer) int  { return g.Inc() }
func both(g getter) int { return deep(3, g) }
func cast(g getter) int { if i, ok := g.(incer); ok { return i.Inc() }; return 0 }

func deep(n int, g getter) int {
	if n == 0 {
		return show(g)
	}
	return deep(n-1, g)
}

func mixed(c bool, a *T, b *Bad) int {
	var g getter = a
	if c {
		g = b
	}
	return g.Get()
}

`
	// Each has variables of its own, since SAFE006 reports a variable once.
	racy := ""
	for i, b := range []string{
		"_ = show(bad)", "_ = more(own)", "_ = both(bad)", "_ = cast(own)", "_ = mixed(true, own, bad)", "var g getter = bad; f := g.Get; f()", "var s selfer = own; f := s.Self().Inc; f()",
	} {
		b = strings.NewReplacer("bad", fmt.Sprint("bad", i), "own", fmt.Sprint("own", i)).Replace(b)
		racy += fmt.Sprintf("var bad%d, own%d = &Bad{}, &T{}; func _() { %s } // REPORT\n", i, i, strings.Replace(inHandler, "%s", b, 1))
	}
	checkMarkedLines(t, map[string]string{
		"p/p.go": src + racy,
		// Not beside the ones that write: a call of show is one for all that is passed to it.
		"q/q.go": strings.Replace(src, "package p", "package q", 1) + "var bad, own = &Bad{}, &T{}\n" + perLine(inHandler, nil, []string{
			// Known misses: a method that fmt calls.
			`fmt.Println("a", &holds{B: bad}, 1)`, "fmt.Fprintln(w, bad)", `log.Printf("%v", bad)`, "xs := []any{bad}; fmt.Println(xs...)",
			"_ = show(st)", "_ = both(st)", "_ = num(st)", "_ = show(ws)", "fmt.Fprintln(w, st)", `fmt.Fprintf(w, "%v", hits)`, `log.Printf("%v", st)`,
		}),
	}, "SAFE002: ", "SAFE006: ")
}

// A type assertion rules out no variable whose package has stored its address during initialisation.
func TestAssertedTypeOfVariableSetByAddress(t *testing.T) {
	checkMarkedLines(t, map[string]string{
		"lib/lib.go": `package lib

import (
	"bytes"
	"io"
)

type setter struct{ to *io.Writer }

func (s setter) Set(w io.Writer) { *s.to = w }

var (
	OutA, OutB, OutC, Fixed, InInit io.Writer = new(bytes.Buffer), new(bytes.Buffer), new(bytes.Buffer), new(bytes.Buffer), nil

	A  = setter{&OutA}
	to = map[string]*io.Writer{"b": &OutB}
	c  *io.Writer
)

func init() { c = &OutC; InInit = new(bytes.Buffer) }

func SetB(w io.Writer) { *to["b"] = w }
func SetC(w io.Writer) { *c = w }
`,
		"p/p.go": `package p

import "testmod/lib"

type T struct{ n int }

func (*T) Write(p []byte) (int, error) { return len(p), nil }

func a() { if t, ok := lib.OutA.(*T); ok { t.n++ } } // REPORT
func b() { if t, ok := lib.OutB.(*T); ok { t.n++ } } // REPORT
func c() { if t, ok := lib.OutC.(*T); ok { t.n++ } } // REPORT
func d() { if t, ok := lib.Fixed.(*T); ok { t.n++ } }
func e() { if t, ok := lib.InInit.(*T); ok { t.n++ } }
`,
	}, "SAFE006: package variable lib.")
}

// Known misses, pinned so that closing them is a decision and not an accident. A write under a lock that a helper takes, or
// in the function given to a sync.Once, is left out although the memory is used by another name too, or without the lock.
func TestExcusedMemoryWithTwoNames(t *testing.T) {
	src := `package p

import (
	"net/http"
	"sync"
)

type U struct{ n int }

type T struct {
	n  int
	in *U
	m  map[string]int
}

func (t *T) Inc()        { t.n++ }
func (t *T) IncIn()      { t.in.n++ }
func (t *T) Put()        { t.m["a"]++ }
func (t *T) Get() int    { return t.n }
func (t *T) set(u *U)    { t.in = u }
func (t *T) useShared()  { t.in = shared }

func newT() *T            { return &T{in: &U{}, m: map[string]int{}} }
func with(u *U) *T        { return &T{in: u} }
func listed() *T          { t := newT(); all = append(all, t); return t }

type Srv struct{ stats *T }

func newSrv(t *T) *Srv { return &Srv{t} }

var (
	mu, mu2 sync.Mutex
	all     []*T
	shared  = &U{}
	hits    = map[string]int{}

	a, b, c, d, e, f, g, h, i, j, k = newT(), newT(), newT(), newT(), listed(), &T{m: hits}, T{in: shared}, with(shared), newT(), newT(), newT()

	srv   = &Srv{stats: a}
	built = newSrv(b)
	bb    = c
	count = &d.n

	own   = newT()
	given = with(&U{})
	val   = T{in: &U{}, m: map[string]int{}}

	one, two = pair()
	viaIface = newT()
	started  = newT()

	late  *T
)

func init() { j.set(shared); k.useShared(); reg(i); late = newT(); late.set(&U{n: 1}) }

func init() { var s interface{ set(*U) } = viaIface; s.set(shared) }
func init() { t := started; go func() { println(t.n) }() } // REPORT

func pair() (*T, *T) { t := newT(); return t, t }

func reg(t *T) { all = append(all, t) }

func locked(f func()) { mu.Lock(); defer mu.Unlock(); f() }
func lock() func()    { mu.Lock(); return mu.Unlock }

var (
	once, once2, once3, once4, once5, once6, once7, once8 sync.Once

	oa, ob, oc, od, oe, of, og *T
	tab                        []string
	def, def2, def3            = newT(), newT(), newT()
	kept                       *T
	ptr                        = new(sync.Once)
)

func getA() *T { once.Do(func() { oa = def; oa.n = 5 }); return oa }
func getB() *T { once2.Do(func() { ob = def2; f := ob.Inc; f() }); return ob }
func getC() *T { once3.Do(func() { oc = &T{in: def3.in}; oc.in.n = 3 }); return oc }
func getD() *T { once4.Do(func() { od = newT(); kept = od; od.n = 3 }); return od }

func getE() *T { once5.Do(func() { oe = newT() }); return oe }
func again()   { reset(&once5) }

func reset(o *sync.Once) { *o = sync.Once{} }

func getF() *T       { once6.Do(func() { of = newT(); of.n = 3; of.set(&U{}); of.m["a"] = 1 }); return of }
func getG() *T       { ptr.Do(func() { og = with(&U{}); og.in.n = 3 }); return og }
func names() []string { once7.Do(func() { tab = append(tab, "a", "b") }); return tab }

`
	checkMarkedLines(t, map[string]string{
		"p/p.go": src + perLine(inHandler, []string{
			"inc := started.Inc; inc()",
		}, []string{
			// The misses.
			"locked(started.Inc)", "_ = getE().n",
			"locked(a.Inc)", "locked(b.Inc)", "locked(c.Inc)", "locked(d.Inc)", "locked(e.Inc)", "locked(f.Put)", "defer lock()(); p := f.Put; p()",
			"locked(g.IncIn)", "locked(h.IncIn)", "locked(i.Inc)", "locked(j.IncIn)", "locked(k.IncIn)",
			"locked(one.Inc)", "locked(viaIface.IncIn)",
			"_ = getA().n", "_ = getB().n", "_ = getC().in.n", "_ = getD().n",
			// These have one name.
			"locked(own.Inc)", "defer lock()(); p := own.Put; p()", "locked(given.IncIn)", "locked(val.IncIn)", "locked(late.Put)",
			"_ = getF().n", "_ = getG().in.n", "_ = names()[0]",
		}),
	}, "SAFE002: ")
}

// A lock that a helper takes does not count where it is seen to be released before the write.
func TestHelperLockIsReleased(t *testing.T) {
	src := `package p

import (
	"net/http"
	"sync"
)

type T struct{ n int }

func (t *T) Inc() { t.n++ }

var (
	mu sync.Mutex
	mp = &mu

	a, b, c, d, e, f, g, h, ok = &T{}, &T{}, &T{}, &T{}, &T{}, &T{}, &T{}, &T{}, &T{}
)

func lk()                { mu.Lock() }
func lock() func()       { mu.Lock(); return mu.Unlock }
func locker() sync.Locker { mu.Lock(); return &mu }
func done(l sync.Locker) { l.Unlock() }
func run(f func())       { f() }
func early(f func())     { mu.Lock(); run(mu.Unlock); f() }
func locked(f func())    { mu.Lock(); f(); mu.Unlock() }

`
	checkMarkedLines(t, map[string]string{
		"p/p.go": src + perLine(inHandler, []string{
			"un := lock(); un(); f := h.Inc; f()", "lk(); mu.Unlock(); f := h.Inc; f()",
			"l := locker(); done(l); p := f.Inc; p()",
		}, []string{
			"defer lock()(); f := ok.Inc; f()", "un := lock(); f := ok.Inc; f(); un()", "un := lock(); defer un(); f := ok.Inc; f()",
			"lk(); defer mu.Unlock(); f := ok.Inc; f()", "lk(); f := ok.Inc; f(); mu.Unlock()", "locked(ok.Inc)",
			// Known misses: the lock is released in another function, or by another name.
			"un := lock(); func() { defer un() }(); f := a.Inc; f()", "un := lock(); run(un); f := b.Inc; f()", "lk(); run(mu.Unlock); f := c.Inc; f()",
			"lk(); d := make(chan int); go func() { mu.Unlock(); close(d) }(); <-d; f := e.Inc; f()",
			"early(g.Inc)",
		}),
	}, "SAFE002: ")
}

// A struct that is filled under its sync.Once, in any way.
func TestHandlerFillsStructOnce(t *testing.T) {
	src := `package p

import (
	"net/http"
	"sync"
)

type T struct {
	n int
	m map[string]int
}

func (t *T) Inc() { t.n++ }

func newT() *T { return &T{m: map[string]int{}} }

type set struct {
	once sync.Once
	t    *T
}

func (s *set) get() *T { s.once.Do(func() { s.t = &T{}; s.t.n = 4; s.t.m = map[string]int{"a": 1}; s.t.Inc() }); return s.t }

type loads struct {
	once sync.Once
	t    *T
	err  error
	name string
}

func (l *loads) load() (*T, error) { return &T{n: len(l.name)}, nil }
func (l *loads) get() *T           { l.once.Do(func() { l.t, l.err = l.load() }); return l.t }

var (
	def  = newT()
	last *loadsKept
)

type setDef struct {
	once sync.Once
	t    *T
}

func (s *setDef) get() *T { s.once.Do(func() { s.t = def; s.t.n = 4 }); return s.t }

type setOld struct {
	once sync.Once
	t    *T
}

func (s *setOld) get() *T { s.once.Do(func() { s.t.n = 4; s.t = newT() }); return s.t }

type loadsKept struct {
	once sync.Once
	t    *T
}

func (l *loadsKept) load() *T { last = l; return newT() }
func (l *loadsKept) get() *T  { l.once.Do(func() { l.t = l.load() }); return l.t }

type setEarly struct {
	once sync.Once
	t    *T
}

func (s *setEarly) get() *T   { s.once.Do(func() { s.t = &T{}; s.t.n = 4 }); return s.t }
func (s *setEarly) has() bool { return s.t != nil }

type turned struct {
	once sync.Once
	t    *T
}

func (s *turned) get() *T { s.once.Do(func() { s.t = &T{} }); return s.t }

type bare turned

func (b *bare) has() bool { return b.t != nil }

var (
	vs, vl, vd, vo, vk, ve, vt = &set{}, &loads{name: "a"}, &setDef{}, &setOld{t: newT()}, &loadsKept{}, &setEarly{}, &turned{}

	anon, anonEarly, anonReset struct {
		once sync.Once
		t    *T
	}
)

func getAnon() *T  { anon.once.Do(func() { anon.t = &T{} }); return anon.t }
func getEarly() *T { anonEarly.once.Do(func() { anonEarly.t = &T{} }); return anonEarly.t }
func hasEarly() bool { return anonEarly.t != nil }
func getReset() *T { anonReset.once.Do(func() { anonReset.t = &T{} }); return anonReset.t }
func reset(o *sync.Once) { *o = sync.Once{} }
func resetAnon()   { reset(&anonReset.once) }

func isSet(s *turned) bool { return (*bare)(s).has() }

`
	checkMarkedLines(t, map[string]string{
		"p/p.go": src + perLine(inHandler, []string{"inc := vd.get().Inc; inc()"}, []string{
			"_ = vs.get().n", "_ = vl.get().n", "_ = getAnon().n",
			// Known misses: the value has another name, is written before it is replaced or used without the Once.
			"_ = ve.get().n", "_ = vt.get().n", "_ = getEarly().n", "_ = getReset().n",
			"_ = vd.get().n", "_ = vo.get().n", "_ = vk.get().n",
		}),
	}, "SAFE002: ")
}

// What the function given to a sync.Once does with the memory does not matter, whatever has the Once and the memory.
func TestHandlerFillsOnceInAnyWay(t *testing.T) {
	src := `package p

import (
	"encoding/json"
	"html/template"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
)

type T struct {
	n    int
	name string
	m    map[string]int
	l    []string
}

func (t *T) Inc() { t.n++ }

type store interface{ Get(string) int }

type mem struct{ m map[string]int }

func (m *mem) Get(k string) int { return m.m[k] }

type S struct {
	once, once2 sync.Once
	ready       chan int
	done        atomic.Bool

	js, js2 T
	l, srt  []string
	c, c2   *T
	st      store
	fn      func(int) int
	tmpl    *template.Template
	arr     [2]int
	late    *T
	sub     struct{ t, early *T }
	bumped  *T
	name    string
}

func (s *S) init() { s.c2 = &T{}; s.c2.n = 3; s.c2.Inc() }

func (s *S) get() *S {
	s.once.Do(func() {
		if err := json.Unmarshal([]byte("{}"), &s.js); err != nil {
			panic(err)
		}
		for _, w := range []string{"b", "a"} {
			s.l = append(s.l, w)
		}
		s.srt = []string{"b", "a"}
		sort.Slice(s.srt, func(i, j int) bool { return s.srt[i] < s.srt[j] })
		if s.c == nil {
			s.c = &T{}
		}
		s.init()
		s.st = &mem{}
		s.fn = func(x int) int { return x + 1 }
		s.tmpl = template.Must(template.New("a").Parse("x"))
		s.arr[1] = 2
		s.sub.t = &T{}
		s.done.Store(true)
	})
	return s
}

func (s *S) templ() *template.Template { return s.get().tmpl }
func (s *S) stor() store     { return s.get().st }
func (s *S) Close()          { s.once.Do(func() {}); if s.c != nil { println(s.c.n) } }
func (s *S) quick() *T       { if s.done.Load() { return s.c }; return s.get().c }
func (s *S) wait() *T        { <-s.ready; return s.c }
func (s *S) label() string   { return s.name }
func (s *S) show() int       { return s.arr[1] }
func (s *S) Show() int       { s.get(); return s.show() }

type R struct {
	once sync.Once
	js   T
	m    map[string]int
	c    *T
}

func (s *R) readAll() { s.once.Do(func() { _ = json.Unmarshal(nil, &s.js) }) }
func (s *R) peek() string { return s.js.name }

type W struct {
	once sync.Once
	t    *T
}

func (w *W) get() *T { w.once.Do(func() { w.t = &T{} }); return w.t }
func (w *W) set(t *T) { w.t = t }

type G[V any] struct {
	once sync.Once
	v    V
	f    func() V
}

func (g *G[V]) get() V { g.once.Do(func() { g.v = g.f() }); return g.v }

var (
	s  = &S{}
	rd = &R{}
	wr = &W{}
	g  = &G[*T]{f: func() *T { return &T{} }}

	once, once2, once3 sync.Once

	cfg, seen T
	conf      = &T{name: "a"}
)

func getCfg() *T  { once.Do(func() { _ = json.Unmarshal(nil, &cfg) }); return &cfg }
func getSeen() *T { once2.Do(func() { _ = json.Unmarshal(nil, &seen) }); return &seen }
func peek() int   { return len(seen.m) }
func fill(t *T)   { t.n = 3 }
func getConf() *T { once3.Do(func() { fill(conf) }); return conf }

`
	checkMarkedLines(t, map[string]string{
		"p/p.go": src + perLine(inHandler, []string{
			"f := getConf().Inc; f()", "once.Do(func() {}); f := conf.Inc; f()",
		}, []string{
			// Known misses: something else uses the memory without the Once, or the Once is another one for each request.
			"rd.readAll()", "_ = wr.get().n", "_ = getSeen().n", "var once sync.Once; once.Do(func() { f := conf.Inc; f() })",
			"_ = s.get().c.n", "_ = s.Show()", "_ = s.templ().Execute(w, nil)", `_ = s.stor().Get("a")`, "s.Close(); _ = s.quick(); _ = s.wait()",
			"_ = getCfg().name", "_ = g.get().n", "_ = s.label()",
		}),
		// Without a handler that writes conf.
		"q/q.go": strings.Replace(src, "package p", "package q", 1) + perLine(inHandler, nil, []string{"_ = getConf().n", "println(conf.name)"}),
	}, "SAFE002: ")
}

// The same for a mutex that a helper locks: one of a struct, and helpers of other forms.
func TestHandlerWritesUnderLockOfAnyHelper(t *testing.T) {
	src := `package p

import (
	"net/http"
	"sync"
)

type T struct {
	n    int
	name string
}

func (t *T) Inc()      { t.n++ }
func (t *T) Get() int  { return t.n }
func (t *T) next() int { t.n++; return t.n }

type N struct {
	n    int
	next *N
}

type S struct {
	mu sync.Mutex
	t  *T
	n  int
	m  map[string]int
}

func (s *S) with(f func()) { s.mu.Lock(); defer s.mu.Unlock(); f() }
func (s *S) lock() func()  { s.mu.Lock(); return s.mu.Unlock }
func (s *S) add()          { s.n++; s.m["a"]++ }
func (s *S) Add()          { s.with(s.add) }

type E struct {
	sync.Mutex
	t *T
}

func (e *E) do(f func()) { e.Lock(); defer e.Unlock(); f() }

var (
	rw sync.RWMutex
	mu sync.Mutex
	m2 sync.Mutex

	a, b, c, d, e, g, bare, bare2 = &T{}, &T{}, &T{}, &T{}, &T{}, &T{}, &T{}, &T{}

	s, s2, s3 = &S{t: &T{}, m: map[string]int{}}, &S{t: &T{}}, &S{t: &T{}}
	em        = &E{t: &T{}}
	list      = &N{next: &N{}}
)

func update(f func())               { rw.Lock(); defer rw.Unlock(); f() }
func view(f func())                 { rw.RLock(); defer rw.RUnlock(); f() }
func locked[V any](f func() V) V    { mu.Lock(); defer mu.Unlock(); return f() }
func late(f func())                 { mu.Lock(); defer func() { mu.Unlock() }(); f() }
func try(f func())                  { if mu.TryLock() { defer mu.Unlock(); f() } }
func retry(f func())                { for range 3 { late(func() { f() }) } }
func safe() int                     { mu.Lock(); defer mu.Unlock(); return c.n }
func with(l sync.Locker, f func())  { l.Lock(); defer l.Unlock(); f() }
func on(m *sync.Mutex, f func())    { m.Lock(); defer m.Unlock(); f() }
func rec(i int, f func())           { if i == 0 { late(f); return }; rec(i-1, f) }
func swap(f func())                 { g := f; func() { late(func() { f() }) }(); f = g }
func next(t *N)                     { func() { t = t.next }(); func() { late(func() { t.n++ }) }() }
func init()                         { a.n = 1 }

`
	checkMarkedLines(t, map[string]string{
		"p/p.go": src + perLine(inHandler, []string{
			"view(d.Inc)", "late(func() {}); f := d.Inc; f()", "s.with(s.add); f := s.add; f()",
		}, []string{
			// Known misses: something else uses the memory with another mutex or with none.
			"update(bare.Inc)", "s2.with(s2.t.Inc)", "new(S).with(bare2.Inc)", "late(d.Inc)", "on(&mu, g.Inc)", "on(&m2, g.Inc)",
			"_ = bare.Get()", "_ = s2.t.n", "mu.Lock(); go func() { println(d.n) }(); mu.Unlock()",
		}),
		"q/q.go": strings.Replace(src, "package p", "package q", 1) + perLine(inHandler, nil, []string{
			"update(a.Inc)", "view(func() { _ = a.n })", "view(func() { _ = a.Get() })", "_ = locked(b.next)", "_ = locked(b.Get)",
			"late(c.Inc)", "late(func() { _ = c.n })", "_ = safe()", "_ = c.name", "try(c.Inc)", "retry(c.Inc)",
			"with(&mu, e.Inc)", "on(&mu, e.Inc)", "rec(3, e.Inc)", "swap(e.Inc)", "next(list)", "with(&mu, func() { _ = e.n })",
			"s.with(s.add)", "s.Add()", "s.with(func() { _ = s.n })", "defer s.lock()(); f := s3.t.Inc; f()", "s.with(func() { _ = s3.t.Get() })",
			"em.do(em.t.Inc)", "em.Lock(); println(em.t.n); em.Unlock()",
		}),
	}, "SAFE002: ")
}

// A handler, and a function that is started several times, that go through a literal called once: race-free forms of
// ordinary code, each a way from a package variable to something that is written and is not the variable, or is written
// one at a time. Beside them forms with a write that is in sight.
func TestSharedThroughLocalLiteral(t *testing.T) {
	src := `package p

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

type apiError struct {
	Code int
	Msg  string
}

func (e *apiError) Error() string { return e.Msg }

type user struct {
	id, n int
	tags  []string
	hits  map[string]int
	next  *user
}

func (u *user) bump()        { u.n++ }
func (u *user) self() *user  { return u }
func (u *user) with(n int) *user { c := *u; c.n = n; return &c }

type ctxKey struct{}

type repo struct {
	lock chan struct{}
	n    int
	sem  interface{ Acquire(context.Context, int64) error }
	busy atomic.Bool
}

func (r *repo) with(f func()) { r.lock <- struct{}{}; defer func() { <-r.lock }(); f() }
func (r *repo) inc()          { r.n++ }
func (r *repo) acquire()      { r.lock <- struct{}{} }
func (r *repo) release()      { <-r.lock }

type conf struct{ m map[string]string }

func (c *conf) lookup() func(string) string { return func(k string) string { return c.m[k] } }

type getter interface{ Get(string) string }

func (c *conf) Get(k string) string { return c.m[k] }

var (
	ErrNotFound = &apiError{404, "not found"}
	ErrShared   = &apiError{500, "shared"}

	baseArgs = []string{"a", "b"}
	defaults = url.Values{"page": {"1"}}
	hdr      = http.Header{"A": {"1"}}
	users    = []*user{{id: 1, n: 1, tags: []string{"x"}}, {id: 2}}
	byID     = map[int]*user{1: users[0]}
	public   = &user{id: 7}
	rp       = &repo{lock: make(chan struct{}, 1)}
	cf       = &conf{m: map[string]string{"a": "b"}}
	tables   = []getter{cf}
	repl     = strings.NewReplacer("a", "b")
	client   = &http.Client{}
	mu       sync.Mutex

	_ = cmp.Compare[int]
	_ = maps.Clone[map[string]string]
	_ = log.Println
	_ = sort.Strings
	_ = errors.New
	_ = slices.Clone[[]int]
	_ http.Handler
)

func find(id string) error   { return fmt.Errorf("find %s: %w", id, ErrNotFound) }
func from(ctx context.Context) *user { u, _ := ctx.Value(ctxKey{}).(*user); return u }
func ctxOf() context.Context { return context.WithValue(context.Background(), ctxKey{}, user{id: 7}) }
func byIDOr(id int) *user {
	mu.Lock()
	defer mu.Unlock()
	u := byID[id]
	if u == nil {
		u = &user{}
	}
	return u
}
func get(id int) *user       { return byID[id] }
func adder(p *int) func()    { return func() { *p++ } }
func each(us []*user, f func(*user)) { for _, u := range us { f(u) } }

`
	clean := []string{
		// 1. An error that is wrapped.
		`if err := find("a"); err != nil { println(err.Error()) }`, `println(errors.Is(find("a"), ErrNotFound))`, `_ = find("a") != nil`,
		`var ae *apiError; if errors.As(find("a"), &ae) { println(ae.Code) }`, `if ae, ok := errors.AsType[*apiError](find("a")); ok { println(ae.Code) }`,
		`log.Println(find("a"))`,
		// 2. A new slice of what a package variable has.
		`as := slices.Concat(baseArgs, []string{"a"}); as[0] = "q"`, `as := slices.Concat(baseArgs); as = append(as, "q"); _ = as`,
		`as := append(slices.Clip(baseArgs), "q"); as[0] = "r"`, `extra := []string{"x"}; as := append(baseArgs[:len(baseArgs):len(baseArgs)], extra...); as[0] = "r"`,
		`as := slices.Clone(baseArgs); sort.Strings(as)`, `as := append([]string(nil), baseArgs...); as[0] = "q"`,
		`as := make([]string, len(baseArgs)); copy(as, baseArgs); as[0] = "q"`,
		// 3. New url.Values and http.Header.
		`q := make(url.Values); for k, v := range defaults { q[k] = v }; q.Set("a", "b")`, `q := url.Values{}; for k, v := range defaults { q[k] = slices.Clone(v) }; q.Set("a", "b")`,
		`h := make(http.Header); for k, v := range hdr { h[k] = v }; h.Set("a", "b"); h.Add("a", "c")`, `h := maps.Clone(hdr); h["a"] = nil`,
		// 4. Groups, and 5. a filtered copy.
		`by := map[string][]*user{}; for _, u := range users { for _, t := range u.tags { by[t] = append(by[t], u) } }; println(len(by))`,
		`var out []*user; for _, u := range users { if u.n > 0 { out = append(out, u) } }; sort.Slice(out, func(i, j int) bool { return out[i].n < out[j].n })`,
		`out := slices.DeleteFunc(slices.Clone(users), func(u *user) bool { return u.n == 0 }); slices.Reverse(out)`,
		// 6. A channel as a lock, a literal that reads, and a value of a context.
		"rp.with(rp.inc)", "rp.acquire(); f := rp.inc; f(); rp.release()", "rp.acquire(); defer rp.release(); f := rp.inc; f()",
		`get := cf.lookup(); println(get("a"))`, "ctx := context.WithValue(context.Background(), ctxKey{}, 7); println(ctx.Value(ctxKey{}))", "if u := from(ctxOf()); u != nil { u.n = 3 }",
		// Others.
		"rp.sem.Acquire(context.Background(), 1); f := rp.inc; f()", "if rp.busy.CompareAndSwap(false, true) { f := rp.inc; f(); rp.busy.Store(false) }",
		"if !rp.busy.Swap(true) { f := rp.inc; f() }", "var a any = cf; if g, ok := a.(getter); ok { println(g.Get(`a`)) }", "for _, g := range tables { g.Get(`a`) }",
		"u := public.with(3); u.n = 4; f := u.bump; f()", "u := *public; f := u.bump; f()", "u := *public; u.hits = map[string]int{}; f := func() { u.hits[`a`]++ }; f()",
		"u := public; if u.n > 100 { c := *u; u = &c; f := u.bump; f() }", "c := map[int]*user{}; for _, u := range users { c[u.id] = &user{} }; f := c[1].bump; f()",
		`f := repl.Replace; f("a")`, `f := client.Get; f("a")`, "each(users, func(u *user) { println(u.n) })", "n := 0; each(users, func(u *user) { n += u.n }); println(n)", "for range public.tags { }",
		"c := cf; if c.m == nil { c = &conf{m: map[string]string{}}; func() { c.m[`a`] = `b` }() }",
	}
	racy := []string{
		"f := ErrShared.bump; f()", "e := ErrShared; func() { e.Code++ }()",
		`as := baseArgs; func() { as[0] = "q" }()`, `as := baseArgs[:1:1]; func() { as[0] = "q" }()`, `as := baseArgs; func() { sort.Strings(as) }()`,
		`q := defaults; func() { q["a"] = nil }()`, `q := defaults; func() { q.Set("a", "b") }()`, `h := hdr; func() { delete(h, "a") }()`,
		"for _, u := range users { f := u.bump; f() }", "us := users; func() { for _, u := range us { u.n++ } }()", "f := get(1).bump; f()",
		"for u := public; u != nil; u = u.next { f := u.bump; f() }",
		"f := rp.inc; f()", "f := rp.with; f(func() {}); g := public.self().bump; g()", "adder(&public.n)()", "u := *public; f := func() { u.next.n++ }; f()",
		"mu.Lock(); mu.Unlock(); f := public.bump; f()", "go func() { f := public.bump; f() }()", "defer func() { f := public.bump; f() }()",
		"us := users; func() { copy(us, us[1:]) }()", "us := users; func() { clear(us) }()",
		"p := &baseArgs; func() { *p = append(*p, `q`) }()",
	}
	src = strings.Replace(src, "func (e *apiError) Error()", "func (e *apiError) bump() { e.Code++ }\nfunc (e *apiError) Error()", 1)
	files := map[string]string{}
	for name, form := range map[string]string{
		"handler": inHandler,
		"started": "var wg sync.WaitGroup; run := func(f func()) { for range 8 { wg.Go(f) } }; run(func() { %s }); wg.Wait()",
	} {
		files[name+"/p.go"] = src + perLine(form, nil, clean)
		for i, b := range racy { // each beside no other, since SAFE006 answers for a variable that it sees written
			files[fmt.Sprintf("%s%d/p.go", name, i)] = src + perLine(form, []string{b}, nil)
		}
	}
	checkMarkedLines(t, files, "SAFE002: parameter f is reg", "SAFE003: parameter f", "SAFE008: ")
}
