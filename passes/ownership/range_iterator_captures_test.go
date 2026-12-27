package ownership_test

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

// A range over a function applies what the iterator does to what it captured, as any other call of a closure does:
// checking the loop body in place says nothing of the receiver of t.each. The facts carry it to other packages.
func TestRangeOverIteratorAppliesWhatItCaptured(t *testing.T) {
	t.Parallel()
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"iters/dep/dep.go": `package dep

type Stats struct{ N int }

type Pool struct{ st *Stats }

func New() *Pool { return &Pool{&Stats{}} }

func (p *Pool) each(yield func(*Stats) bool) { yield(p.st) }

func (p *Pool) count(yield func(int) bool) { p.st.N++; yield(1) }

func (p *Pool) size(yield func(int) bool) { yield(p.st.N) }

func (p *Pool) Bump() {
	for s := range p.each {
		s.N++
	}
}

func (p *Pool) Drain() {
	for range p.count {
	}
}

func Literal(p *Pool) {
	for range func(yield func() bool) { p.st.N++; yield() } {
	}
}

func Repoint(p *Pool) {
	for range func(yield func() bool) { p = New(); yield() } {
	}
}

func (p *Pool) Size() (n int) {
	for v := range p.size {
		n += v
	}
	return n
}
`,
		"iters/iters.go": `package iters

import (
	"net/http"
	"sync"

	"iters/dep"
)

var bumped = dep.New()  // want "SAFE006: package variable bumped is written outside init"
var drained = dep.New() // want "SAFE006: package variable drained is written outside init"
var literal = dep.New() // want "SAFE006: package variable literal is written outside init"
var sized = dep.New()
var pointed = dep.New()

func work() {
	bumped.Bump()
	drained.Drain()
	dep.Literal(literal)
	sized.Size()
	dep.Repoint(pointed)
}

func start(wg *sync.WaitGroup) {
	wg.Go(work)
	wg.Go(work)
}

type handler struct{ p *dep.Pool }

func (h *handler) ServeHTTP(http.ResponseWriter, *http.Request) { // want ServeHTTP:"ownership summary"
	h.p.Bump() // want "SAFE008: receiver h is passed to .*Bump, which may write it"
	h.p.Size()
}

func register() { http.Handle("/", &handler{dep.New()}) }
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	analysistest.Run(t, dir, ownership.Analyzer, "iters")
}

// reportsPerCase checks one package made of head and a function for each body, which gen writes for case i, and
// returns the diagnostics in each of those functions. (A package per case takes seconds each.)
func reportsPerCase(t *testing.T, head string, bodies []string, gen func(i int, body string) string) [][]string {
	t.Helper()
	src, ends := head, []int{strings.Count(head, "\n")}
	for i, body := range bodies {
		src += gen(i, body) + "\n"
		ends = append(ends, strings.Count(src, "\n"))
	}
	out := make([][]string, len(bodies))
	for _, d := range advDiagLines(t, src, "") {
		line, _, _ := strings.Cut(d, ":")
		n, err := strconv.Atoi(line)
		if err != nil {
			t.Fatal(err)
		}
		if i := sort.SearchInts(ends, n) - 1; i >= 0 {
			out[i] = append(out[i], d)
		}
	}
	return out
}

// What the iterator starts, sends or uses is done by the loop, before, between and after the rounds of its body.
func TestRangeOverIteratorIsAUseOfWhatItCaptured(t *testing.T) {
	const head = `package p

type T struct {
	n    int
	xs   []int
	done bool
}

func (t *T) start(yield func(int) bool) { go func() { t.n++ }(); yield(1) }

func (t *T) read(yield func(int) bool) { yield(t.n) }

func (t *T) each(yield func(int) bool) {
	for _, x := range t.xs {
		if !yield(x) {
			return
		}
	}
}

func (t *T) marks(yield func(int) bool) {
	for _, x := range t.xs {
		if !yield(x) {
			break
		}
	}
	t.done = true
}

func (t *T) unlocks(yield func(int) bool) {
	defer func() { t.done = true }()
	yield(1)
}

func (t *T) All() func(func(int) bool)  { return func(yield func(int) bool) { yield(1); t.done = true } }
func (t *T) Fine() func(func(int) bool) { return func(yield func(int) bool) { yield(len(t.xs)) } }

`
	cases := []struct{ name, body, want string }{
		{"iterator starts a goroutine", "for range t.start {\n\t}\n\tgo func() { t.n++ }()", "SAFE004"},
		{"method value ranged over after a send", "it := t.read\n\tch <- t\n\tfor range it {\n\t}", "SAFE003"},
		{"literal ranged over after a send", "it := func(yield func() bool) { t.n++; yield() }\n\tch <- t\n\tfor range it {\n\t}", "SAFE003"},
		{"one of two ranged over after a send", "it := t.read\n\tif c {\n\t\tit = t.each\n\t}\n\tch <- t\n\tfor range it {\n\t}", "SAFE003"},
		{"literal sends", "for range func(yield func() bool) { ch <- t; yield() } {\n\t}\n\tt.n++", "SAFE003"},
		{"method goes on after break", "for range t.marks {\n\t\tch <- t\n\t\tbreak\n\t}", "SAFE003"},
		{"method goes on after return", "for range t.marks {\n\t\tch <- t\n\t\treturn\n\t}", "SAFE003"},
		{"deferred call goes on after break", "for range t.unlocks {\n\t\tch <- t\n\t\tbreak\n\t}", "SAFE003"},
		{"literal goes on after break", "for range func(yield func() bool) { yield(); t.n++ } {\n\t\tch <- t\n\t\tbreak\n\t}", "SAFE003"},
		{"returned iterator goes on after break", "for range t.All() {\n\t\tch <- t\n\t\tbreak\n\t}", "SAFE003"},

		{"nothing after break", "for range t.each {\n\t\tch <- t\n\t\tbreak\n\t}", ""},
		{"nothing after break, returned iterator", "for range t.Fine() {\n\t\tch <- t\n\t\tbreak\n\t}", ""},
		{"writes, and sent after the loop", "for range func(yield func() bool) { t.n++; yield() } {\n\t\tt.n++\n\t}\n\tch <- t", ""},
		{"read, and sent after the loop", "for range t.read {\n\t\tt.n++\n\t}\n\tch <- t", ""},
	}
	var bodies []string
	for _, tc := range cases {
		bodies = append(bodies, tc.body)
	}
	reports := reportsPerCase(t, head, bodies, func(i int, body string) string {
		return fmt.Sprintf("func use%d(ch chan *T, c bool) {\n\tt := &T{}\n\t%s\n}", i, body)
	})
	for i, tc := range cases {
		got := reports[i]
		if tc.want == "" && len(got) != 0 {
			t.Errorf("%s: want nothing, got %q", tc.name, got)
		}
		if tc.want != "" && !strings.Contains(strings.Join(got, "\n"), tc.want) {
			t.Errorf("%s: want %s, got %q", tc.name, tc.want, got)
		}
	}
}

// A lock that an iterator lets go of is not held after the loop.
func TestRangeOverIteratorThatUnlocks(t *testing.T) {
	got := advDiagLines(t, `package p

import "sync"

type T struct {
	mu sync.Mutex
	//gosree:guarded_by mu
	n int
}

func (t *T) free(yield func() bool) { t.mu.Unlock(); yield() }

func (t *T) loop() {
	for range t.free {
	}
}

func (t *T) direct() {
	t.mu.Lock()
	for range t.free {
	}
	t.n++
}

func (t *T) helper() {
	t.mu.Lock()
	t.loop()
	t.n++
}
`, "SAFE009")
	if len(got) != 2 || !strings.HasPrefix(got[0], "22:") || !strings.HasPrefix(got[1], "28:") {
		t.Errorf("want SAFE009 at lines 22 and 28, got %q", got)
	}
}

// An implementation of a //gosree:noescape method keeps the argument in the body of a range whose iterator calls
// the body from a literal of its own. (A strict graph took the iterator for a callee that applies the body, and its
// summary does not say SyncCall.)
func TestInterfacePromiseBrokenInARangeBody(t *testing.T) {
	const head = `package p

import "sync"

type Event struct{ N int }

type Logger interface {
	//gosree:noescape
	Info(e *Event)
}

var mu sync.Mutex

//gosree:guarded_by mu
var kept []*Event

func keep(e *Event) { mu.Lock(); kept = append(kept, e); mu.Unlock() }

func three(yield func(int) bool) { func() { _ = yield(0) && yield(1) && yield(2) }() }

func late(yield func(int) bool) { defer func() { yield(0) }() }

func twice(yield func(int) bool) { f := func() { yield(0) }; f(); f() }

func nested(yield func(int) bool) {
	for i := range three {
		yield(i)
	}
}

func (e *Event) self(yield func(*Event) bool) { func() { yield(e) }() }

func (e *Event) keeps(yield func(int) bool) { keep(e); func() { yield(0) }() }

func log(l Logger) { l.Info(&Event{}) }

`
	keeps := map[string]bool{
		"for range three { keep(e) }":                                                        true,
		"for range late { keep(e) }":                                                         true,
		"for range twice { keep(e) }":                                                        true,
		"for range nested { keep(e) }":                                                       true,
		"for range three { for range three { keep(e) } }":                                    true,
		"for range func(yield func() bool) { func() { yield() }() } { keep(e) }":             true,
		"for range func(yield func() bool) { keep(e); func() { yield() }() } { }":            true,
		"for x := range func(yield func(*Event) bool) { func() { yield(e) }() } { keep(x) }": true,
		"for x := range e.self { keep(x) }":                                                  true,
		"for range e.keeps { }":                                                              true,
		"for i := range three { e.N += i }":                                                  false,
		"for i := range nested { e.N += i }":                                                 false,
	}
	bodies := slices.Sorted(maps.Keys(keeps))
	reports := reportsPerCase(t, head, bodies, func(i int, body string) string {
		return fmt.Sprintf("type impl%d struct{}\n\nfunc (impl%[1]d) Info(e *Event) { %s }\n\nfunc use%[1]d() { log(impl%[1]d{}) }", i, body)
	})
	for i, body := range bodies {
		got := strings.Contains(strings.Join(reports[i], "\n"), "SAFE011")
		if got != keeps[body] {
			t.Errorf("%s: SAFE011 reported: %v, want %v (%q)", body, got, keeps[body], reports[i])
		}
	}
}
