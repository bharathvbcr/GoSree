package ownership_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

// A handler registered in a function literal that is checked in place is found where the literal has it from: a
// variable it captured, or what it is called with.
func TestHandlerRegisteredInALiteralIsFound(t *testing.T) {
	const head = `package p

import "net/http"

type W = http.ResponseWriter
type R = http.Request

type H struct{ n int }

func (h *H) inc(W, *R) { h.n++ }

type routes struct{ h http.HandlerFunc }

func once(yield func() bool) { yield() }

`
	fn := func(i int, body string) string {
		return fmt.Sprintf(`func use%d(c bool) {
	n, m := 0, http.NewServeMux()
	count := func(W, *R) { n++ }
	show := func(W, *R) { println(n) }
	_, _, _ = m, count, show
	%s
}`, i, body)
	}
	cases := []struct{ name, body, want string }{
		{"captured", `func() { m.HandleFunc("/", count) }()`, "SAFE008"},
		{"captured twice", `func() { func() { m.HandleFunc("/", count) }() }()`, "SAFE008"},
		{"one of two", `if c { count = show }; func() { m.HandleFunc("/", count) }()`, "SAFE008"},
		{"set by another literal", `var f http.HandlerFunc; func() { f = count }(); func() { m.HandleFunc("/", f) }()`, "SAFE008"},
		{"parameter", `func(f http.HandlerFunc) { m.HandleFunc("/", f) }(count)`, "SAFE008"},
		{"parameter of a named literal", `reg := func(p string, f http.HandlerFunc) { m.HandleFunc(p, f) }; reg("/", func(W, *R) { n++ })`, "SAFE008"},
		{"parameter of an inner literal", `func() { func(f http.HandlerFunc) { m.HandleFunc("/", f) }(count) }()`, "SAFE008"},
		{"captured by a named literal", `reg := func(p string) { m.HandleFunc(p, count) }; reg("/")`, "SAFE008"},
		{"range body", `for range once { m.HandleFunc("/", count) }`, "SAFE008"},
		{"map", `t := map[string]http.HandlerFunc{"/": count}; func() { for p, h := range t { m.HandleFunc(p, h) } }()`, "SAFE008"},
		{"slice", `t := []http.HandlerFunc{count}; func() { for _, h := range t { m.HandleFunc("/", h) } }()`, "SAFE008"},
		{"wrapped by another package", `func() { m.Handle("/", http.StripPrefix("/", http.HandlerFunc(count))) }()`, "SAFE008"},
		{"directly", `m.HandleFunc("/", count)`, "SAFE008"},
		// Where the handler may write what the literal captured and SAFE008 does not follow it, the registration
		// is reported, as it is in a literal that is not checked in place.
		{"field of a struct passed", `reg := func(r routes) { m.HandleFunc("/", r.h) }; reg(routes{count})`, "SAFE002"},
		{"field of a struct passed in place", `func(r routes) { m.HandleFunc("/", r.h) }(routes{count})`, "SAFE002"},
		{"field of a pointer passed", `func(r *routes) { m.HandleFunc("/", r.h) }(&routes{count})`, "SAFE002"},
		{"field of an element passed", `func(r []routes) { m.HandleFunc("/", r[0].h) }([]routes{{count}})`, "SAFE002"},
		{"field of a captured struct", `s := &routes{h: count}; func() { m.HandleFunc("/", s.h) }()`, "SAFE002"},

		{"captured, writes nothing", `func() { m.HandleFunc("/", show) }()`, ""},
		{"parameter, writes nothing", `func(f http.HandlerFunc) { m.HandleFunc("/", f) }(show)`, ""},
		{"parameter of a named literal, writes nothing", `reg := func(p string, f http.HandlerFunc) { m.HandleFunc(p, f) }; reg("/", show)`, ""},
		{"range body, writes nothing", `for range once { m.HandleFunc("/", show); break }`, ""},
	}
	var bodies []string
	for _, tc := range cases {
		bodies = append(bodies, tc.body)
	}
	for i, got := range reportsPerCase(t, head, bodies, fn) {
		tc := cases[i]
		if tc.want == "" && len(got) != 0 {
			t.Errorf("%s: want nothing, got %q", tc.name, got)
		}
		if tc.want != "" && !strings.Contains(strings.Join(got, "\n"), tc.want) {
			t.Errorf("%s: want %s, got %q", tc.name, tc.want, got)
		}
	}

	// These write their receiver, in the method.
	got := advDiagLines(t, head+`
func use(m *http.ServeMux) {
	f := (&H{}).inc
	func() { m.HandleFunc("/", f) }()
	var h http.Handler = &V{}
	func() { m.Handle("/v", h) }()
	func(h http.Handler) { m.Handle("/p", h) }(&P{})
}

type V struct{ n int }

func (v *V) ServeHTTP(W, *R) { v.n++ }

type P struct{ n int }

func (p *P) ServeHTTP(W, *R) { p.n++ }
`, "SAFE008")
	if len(got) != 3 {
		t.Errorf("want SAFE008 in the three methods, got %q", got)
	}
}

// A handler that another package makes out of what the literal captured: only its summary is known here.
func TestHandlerMadeByAnotherPackageInALiteral(t *testing.T) {
	t.Parallel()
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"hlit/dep/dep.go": `package dep

import "net/http"

type P struct{ N int }

func Counter(p *P) http.Handler {
	return http.HandlerFunc(func(http.ResponseWriter, *http.Request) { p.N++ })
}
`,
		"hlit/hlit.go": `package hlit

import (
	"net/http"

	"hlit/dep"
)

func routes() http.Handler {
	m := http.NewServeMux()
	p := &dep.P{}
	func() {
		m.Handle("/", dep.Counter(p)) // want "SAFE002: the result of Counter is registered as a handler .* may alias captured variable p"
	}()
	func() { m.Handle("/files", http.FileServer(http.Dir("."))) }()
	return m
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	analysistest.Run(t, dir, ownership.Analyzer, "hlit")
}

// One call that starts two function literals, one of which writes what the other uses. Nothing is used after the
// call, so no other rule says anything of it.
func TestOneCallStartsTwoThatShareMemory(t *testing.T) {
	const head = `package p

import "sync"

type T struct{ N, M int }

func par(a, b func()) {
	var wg sync.WaitGroup
	wg.Go(a)
	wg.Go(b)
	wg.Wait()
}

func parVia(a, b func()) { par(a, b) }

func parWrapped(a, b func()) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); a() }()
	go func() { defer wg.Done(); b() }()
	wg.Wait()
}

func oneHere(a, b func()) { go a(); b() }

func inTurn(a, b func()) {
	var wg sync.WaitGroup
	wg.Go(a)
	wg.Wait()
	wg.Go(b)
	wg.Wait()
}

func bg(f func()) { go f() }

func each(f func()) {
	for range 3 {
		go f()
	}
}

func keep(*func()) {}

`
	const vars = "\tx, y, n, out, mu, c := &T{}, &T{}, 0, []int{0, 0}, sync.Mutex{}, make(chan int)\n\t_, _, _, _, _, _ = x, y, n, out, &mu, c\n"
	cases := []struct {
		body     string
		reported bool
	}{
		{"par(func() { x.N++ }, func() { x.N++ })", true},
		{"par(func() { x.N = 1 }, func() { println(x.N) })", true},
		{"par(func() { println(n) }, func() { n++ })", true},
		{"par(func() { out[0] = 1 }, func() { println(out[0]) })", true},
		{"parVia(func() { x.N++ }, func() { x.N++ })", true},
		{"parWrapped(func() { x.N++ }, func() { x.N++ })", true},
		{"oneHere(func() { x.N++ }, func() { x.N++ })", true},
		{"par(func() { x.N++ }, func() { x.M++ })", false},
		{"par(func() { x.N++ }, func() { y.N++ })", false},
		{"par(func() { println(x.N) }, func() { println(x.N) })", false},
		{"par(func() { out[0] = 1 }, func() { out[1] = 2 })", false},
		{"par(func() { mu.Lock(); n++; mu.Unlock() }, func() { mu.Lock(); n++; mu.Unlock() })", false},
		{"par(func() { x.N++; close(c) }, func() { <-c; x.N++ })", false},
		{"inTurn(func() { x.N++ }, func() { x.N++ })", false},
		{"bg(func() { x.N++ })", false},

		// In a literal, what is shared or started more than once is only quiet if it is seen not to be.
		{"func() { par(func() { x.N++ }, func() { x.N++ }) }()", true},
		{"func() { par(func() { x.N = 1 }, func() { println(x.N) }) }()", true},
		{"func() { par(func() { println(n) }, func() { n++ }) }()", true},
		{"func() { par(func() { out[0] = 1 }, func() { println(out[0]) }) }()", true},
		{"func() { parVia(func() { x.N++ }, func() { x.N++ }) }()", true},
		{"func() { parWrapped(func() { x.N++ }, func() { x.N++ }) }()", true},
		{"func() { oneHere(func() { x.N++ }, func() { x.N++ }) }()", true},
		{"func() { bg(func() { x.N++ }) }()", false},
		{"func() { par(func() { x.N++ }, func() { y.N++ }) }()", false},
		{"func() { par(func() { x.N++ }, func() { x.M++ }) }()", false},
		{"func() { par(func() { println(x.N) }, func() { println(x.N) }) }()", false},
		{"func() { par(func() { x.N++ }, func() { func() { x.N++ }() }) }()", true},
		{"f := func() { x.N++ }; func() { each(f) }()", true},
		{"f := func() { println(x.N) }; func() { each(f) }()", false},
		{"f := func() { x.N++ }; func() { bg(f) }()", false},
		{"f, g := func() { x.N++ }, func() { x.N++ }; func() { par(f, g) }()", true},
		{"f, g := func() { x.N++ }, func() { x.M++ }; func() { par(f, g) }()", false},
		{"var h struct{ f func() }; h.f = func() { x.N++ }; keep(&h.f); func() { each(h.f) }()", true},
		{"var h struct{ f func() }; h.f = func() { x.N++ }; keep(&h.f); func() { bg(h.f) }()", false},
		{"func() { for range 2 { bg(func() { x.N++ }) } }()", true},
	}
	var bodies []string
	for _, tc := range cases {
		bodies = append(bodies, tc.body)
	}
	reports := reportsPerCase(t, head, bodies, func(i int, body string) string {
		return fmt.Sprintf("func use%d() {\n%s\t%s\n}", i, vars, body)
	})
	for i, tc := range cases {
		if got := reports[i]; (len(got) != 0) != tc.reported {
			t.Errorf("%s: want a report: %v, got %q", tc.body, tc.reported, got)
		}
	}
}

// The same, where the functions that start the goroutines are in another package: FuncFact.Together.
func TestOneCallToAnotherPackageStartsTwoThatShareMemory(t *testing.T) {
	t.Parallel()
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"together/dep/dep.go": `package dep

import "sync"

func Par(a, b func()) {
	var wg sync.WaitGroup
	wg.Go(a)
	wg.Go(b)
	wg.Wait()
}

func Each(n int, f func(int)) {
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { f(i) })
	}
	wg.Wait()
}

func Go(f func()) { go f() }
`,
		"together/together.go": `package together

import "together/dep"

type T struct{ N, M int }

func direct() {
	x := &T{}
	dep.Par(func() { x.N++ }, func() { x.N++ }) // want "SAFE004: the closure is captured by a goroutine started by .*Par but also escapes: argument 1"
	y := &T{}
	dep.Par(func() { y.N++ }, func() { y.M++ })
}

func literal() {
	x, y, z, w, out := &T{}, &T{}, &T{}, &T{}, make([]int, 3)
	func() {
		dep.Par(func() { x.N++ }, func() { x.N++ }) // want "SAFE004"
		dep.Par(func() { y.N++ }, func() { y.M++ })
	}()
	func() { dep.Go(func() { z.N++ }) }()
	func() { dep.Each(3, func(int) { w.N++ }) }() // want "SAFE002: .* may alias captured variable w.*, which the call may give to more than one goroutine"
	func() { dep.Each(3, func(i int) { out[i] = i }) }()
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	analysistest.Run(t, dir, ownership.Analyzer, "together")
}
