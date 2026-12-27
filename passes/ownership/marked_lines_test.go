package ownership_test

import (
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
