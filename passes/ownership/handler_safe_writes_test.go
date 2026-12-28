package ownership_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

func runHandlerFiles(t *testing.T, files map[string]string, pkgs ...string) {
	t.Helper()
	t.Parallel()
	dir, cleanup, err := analysistest.WriteFiles(files)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, pkgs...)
}

// TestConvertedStringIsNewMemory: a conversion between a string and a slice of bytes or runes copies, so
// what is written afterwards is not the memory the string was read from. One between two slices, or of a
// type parameter that may be a slice, does not copy.
func TestConvertedStringIsNewMemory(t *testing.T) {
	runHandlerFiles(t, map[string]string{
		"convlib/convlib.go": `package convlib

type Name string
type Raw []byte

type Config struct {
	Name Name
	Text string
	Data Raw
}

func (c *Config) Self() *Config { return c }
`,
		"conv/conv.go": `package conv

import (
	"net/http"
	"sync/atomic"

	"convlib"
)

type H struct {
	cfg *convlib.Config
	cur atomic.Pointer[convlib.Config]
}

func (h *H) clean(w http.ResponseWriter, r *http.Request) {
	_, _ = w.Write([]byte(h.cfg.Text))
	_, _ = w.Write([]byte(h.cfg.Self().Name))
	b := []byte(h.cfg.Name)
	b[0] = 'x'
	u := []rune(h.cfg.Text)
	u[0] = 'x'
	v := []byte(string(h.cfg.Data))
	v[0] = 'x'
	g := copied(h.cfg.Name)
	g[0] = 'x'
	p := []byte(h.cur.Load().Name)
	p[0] = 'x'
}

func copied[T ~string](s T) []byte { return []byte(s) }

func same[T ~string | ~[]byte](s T) []byte { return []byte(s) }

func (h *H) racy(w http.ResponseWriter, r *http.Request) {
	b := []byte(h.cfg.Data)
	b[0] = 'x' // want "SAFE008"
	_, _ = w.Write([]byte(h.cfg.Data)) // want "SAFE008"
	g := same(h.cfg.Data)
	g[0] = 'x' // want "SAFE008"
	p := []byte(h.cur.Load().Data)
	p[0] = 'x' // want "SAFE005"
}

func reg(m *http.ServeMux) {
	m.HandleFunc("/clean", (&H{cfg: &convlib.Config{}}).clean)
	m.HandleFunc("/racy", (&H{cfg: &convlib.Config{}}).racy)
}
`,
	}, "conv")
}

// TestHandlerWriteInOnce: what the function of a sync.Once writes is written once, and before each Do of
// that Once returns. That is no race when everything else in the package that uses the memory comes after
// such a Do, and nothing but Do is called on the Once, which is held by value: a *sync.Once can be replaced.
func TestHandlerWriteInOnce(t *testing.T) {
	runHandlerFiles(t, map[string]string{
		"oncelib/oncelib.go": `package oncelib

import (
	"fmt"
	"sync"
)

type Page struct{ N int }

func Parse(s string) (*Page, error) { return &Page{N: len(s)}, nil }

func Fill(p *int) { *p = 1 }

func Reset(o *sync.Once) { *o = sync.Once{} }

func Dump[T any](v T) { fmt.Println(v) }

var kept *int

func Keep(p *int) { *p = 1; kept = p }
`,
		"once/once.go": `package once

import (
	"net/http"
	"sync"
	"sync/atomic"

	"oncelib"
)

type S struct {
	once sync.Once
	page *oncelib.Page
	err  error
	n    int

	tabOnce sync.Once
	tab     map[string]string
	list    []string
	cfg     struct{ name string }

	valOnce sync.Once
	x       int
}

func newS() *S { return &S{x: 1, tab: map[string]string{"a": "a"}} }

func (s *S) index(w http.ResponseWriter, r *http.Request) {
	s.once.Do(func() {
		s.page, s.err = oncelib.Parse("x")
		oncelib.Fill(&s.n)
	})
	if s.err != nil {
		return
	}
	s.show()
}

// show runs only after the Do.
func (s *S) show() { println(s.page.N, s.n) }

func (s *S) setup() {
	s.tabOnce.Do(func() {
		s.tab = map[string]string{}
		s.tab["a"] = "b"
		for k := range s.tab {
			s.list = append(s.list, k)
		}
		s.load()
	})
}

// load runs only in the Do.
func (s *S) load() { s.cfg.name = "x" }

func (s *S) table(w http.ResponseWriter, r *http.Request) {
	s.setup()
	println(s.tab["a"], s.cfg.name, s.list[0])
}

func (s *S) setX() { s.x = 1 }

func (s *S) methodValue(w http.ResponseWriter, r *http.Request) {
	s.valOnce.Do(s.setX)
	println(s.x)
}

type entry struct {
	once sync.Once
	val  string
}

type entries struct{ m sync.Map }

func (e *entries) get(w http.ResponseWriter, r *http.Request) {
	v, _ := e.m.LoadOrStore(r.URL.Path, &entry{})
	en := v.(*entry)
	en.once.Do(func() { en.val = "v" })
	println(en.val)
}

func clean(m *http.ServeMux) {
	m.HandleFunc("/index", newS().index)
	m.HandleFunc("/table", newS().table)
	m.HandleFunc("/method", newS().methodValue)
	m.HandleFunc("/entries", (&entries{}).get)
	var once sync.Once
	var greet string
	var t map[string]int
	m.HandleFunc("/local", func(http.ResponseWriter, *http.Request) {
		once.Do(func() { greet = "hello"; t = map[string]int{}; t["a"] = 1 })
		println(greet, t["a"])
	})
}

type R struct {
	o1, o2, o3, o4, o5, o6, o7, o8 sync.Once
	a, b, c, d, e, f               int
	other                          *R
	m                              map[string]int
}

func newR(o *R, m map[string]int) *R { return &R{other: o, m: m} }

func (s *R) readBefore(http.ResponseWriter, *http.Request) {
	if s.a == 0 {
		s.o1.Do(func() { s.a = 1 }) // want "SAFE008"
	}
}

func (s *R) onceOfTheRequest(http.ResponseWriter, *http.Request) {
	var once sync.Once
	once.Do(func() { s.b = 1 }) // want "SAFE008"
}

func (s *R) onceFuncOfTheRequest(http.ResponseWriter, *http.Request) {
	sync.OnceFunc(func() { s.b = 1 })() // want "SAFE008"
}

func (s *R) readElsewhere(http.ResponseWriter, *http.Request) {
	s.o2.Do(func() { s.c = 1 }) // want "SAFE008"
}

func (s *R) reader(http.ResponseWriter, *http.Request) { println(s.c) }

func (s *R) firstOnce(http.ResponseWriter, *http.Request) {
	s.o3.Do(func() { s.d = 1 }) // want "SAFE008"
}

func (s *R) secondOnce(http.ResponseWriter, *http.Request) {
	s.o4.Do(func() { s.d = 2 }) // want "SAFE008"
}

// Two R may have the same other, and the same map.
func (s *R) otherObject(http.ResponseWriter, *http.Request) {
	s.o5.Do(func() { s.other.e++ }) // want "SAFE008"
}

func (s *R) sharedMap(http.ResponseWriter, *http.Request) {
	s.o6.Do(func() { s.m["a"]++ }) // want "SAFE008"
}

func (s *R) goroutineReads(http.ResponseWriter, *http.Request) {
	go func() { println(s.f) }() // want "SAFE002"
	s.o7.Do(func() { s.f = 1 }) // want "SAFE003" "SAFE008"
}

func (s *R) keeps(http.ResponseWriter, *http.Request) {
	s.o8.Do(func() { oncelib.Keep(&s.b) }) // want "SAFE008"
}

type reset struct {
	once sync.Once
	n    int
}

func (s *reset) use(http.ResponseWriter, *http.Request) {
	s.once.Do(func() { s.n++ }) // want "SAFE008"
	println(s.n)
}

func (s *reset) again(http.ResponseWriter, *http.Request) { *s = reset{} } // want "SAFE008"

// A pointer to a Once is replaced under a lock, and its function runs again beside a reader.
type pointer struct {
	mu   sync.RWMutex
	once *sync.Once //gosree:guarded_by mu
	n    int
}

func (s *pointer) use(http.ResponseWriter, *http.Request) {
	s.mu.RLock()
	s.once.Do(func() { s.n++ }) // want "SAFE008"
	s.mu.RUnlock()
	println(s.n)
}

func (s *pointer) again(http.ResponseWriter, *http.Request) {
	s.mu.Lock()
	s.once = &sync.Once{}
	s.mu.Unlock()
}

// A Once held by value whose address goes to a function of another package may be reset there.
type lent struct {
	once sync.Once
	n    int
}

func (s *lent) use(http.ResponseWriter, *http.Request) {
	s.once.Do(func() { s.n++ }) // want "SAFE008"
	println(s.n)
}

func (s *lent) again(http.ResponseWriter, *http.Request) { oncelib.Reset(&s.once) }

// Another package may assign to an exported Once.
type Open struct {
	Once sync.Once
	n    int
}

func (s *Open) use(http.ResponseWriter, *http.Request) {
	s.Once.Do(func() { s.n++ }) // want "SAFE008"
	println(s.n)
}

// What the function of the Do gives to someone else may be read before it returns.
type early struct {
	once sync.Once
	m    map[string]int
	n    int
	ch   chan map[string]int
	at   atomic.Pointer[int]
}

func (s *early) sends(http.ResponseWriter, *http.Request) {
	s.once.Do(func() {
		s.m = map[string]int{} // known miss: it is written after it was sent
		s.ch <- s.m // want "SAFE002"
		s.m["a"] = 1 // want "SAFE003" "SAFE008"
	})
}

func (s *early) stores(http.ResponseWriter, *http.Request) {
	s.once.Do(func() {
		s.at.Store(&s.n) // want "SAFE002"
		s.n = 1 // want "SAFE003" "SAFE008"
	})
}

// The whole struct is read by reflection, before the Do.
type printed struct {
	once sync.Once
	n    int
}

func (s *printed) use(http.ResponseWriter, *http.Request) {
	s.once.Do(func() { s.n++ }) // want "SAFE008"
}

func (s *printed) dump(w http.ResponseWriter, r *http.Request) { oncelib.Dump(s) }

func racy(m *http.ServeMux) {
	m.HandleFunc("/1", (&R{}).readBefore)
	m.HandleFunc("/2", (&R{}).onceOfTheRequest)
	m.HandleFunc("/3", (&R{}).onceFuncOfTheRequest)
	m.HandleFunc("/4", (&R{}).readElsewhere)
	m.HandleFunc("/5", (&R{}).reader)
	m.HandleFunc("/6", (&R{}).firstOnce)
	m.HandleFunc("/7", (&R{}).secondOnce)
	m.HandleFunc("/8", newR(&R{}, nil).otherObject)
	m.HandleFunc("/9", newR(nil, map[string]int{}).sharedMap)
	m.HandleFunc("/10", (&R{}).goroutineReads)
	m.HandleFunc("/11", (&R{}).keeps)
	m.HandleFunc("/12", (&reset{}).use)
	m.HandleFunc("/13", (&reset{}).again)
	m.HandleFunc("/14", (&pointer{once: new(sync.Once)}).use)
	m.HandleFunc("/15", (&pointer{once: new(sync.Once)}).again)
	m.HandleFunc("/16", (&lent{}).use)
	m.HandleFunc("/17", (&lent{}).again)
	m.HandleFunc("/18", (&Open{}).use)
	m.HandleFunc("/19", (&early{}).sends)
	m.HandleFunc("/20", (&early{}).stores)
	m.HandleFunc("/21", (&printed{}).use)
	m.HandleFunc("/22", (&printed{}).dump)
	var count int
	for _, p := range []string{"/a", "/b"} {
		var once sync.Once
		// want +1 "SAFE003"
		m.HandleFunc(p, func(http.ResponseWriter, *http.Request) {
			once.Do(func() { count++ }) // want "SAFE008"
		})
	}
	var once sync.Once
	var late int
	m.HandleFunc("/c", func(http.ResponseWriter, *http.Request) {
		once.Do(func() { late++ }) // want "SAFE008"
	})
	println(late) // want "SAFE003"
}
`,
	}, "once")
}

// laterSrc has handlers whose data is set up in a Do, and functions that write it later.
const laterSrc = `package later

import (
	"errors"
	"net/http"
	"regexp"
	"sync"
)

type T struct{ n int }

func (t *T) inc()     { t.n++ }
func (t *T) get() int { return t.n }

func set(m map[string]int) { m["a"] = 1 }

type entry struct {
	once sync.Once
	n    int
	tab  map[string]int
	ptrs map[string]*T
	t    *T
	list []int
}

type reload struct{ entry }

func (s *reload) load() { s.once.Do(func() { s.tab = map[string]int{} }) } // DO

func (s *reload) serve(http.ResponseWriter, *http.Request) { s.load(); println(s.tab["a"]) }

func (s *reload) set(k string, v int) { s.load(); s.tab[k] = v }

type number struct{ entry }

func (s *number) load() { s.once.Do(func() { s.n = 1 }) } // DO

func (s *number) serve(http.ResponseWriter, *http.Request) { s.load(); println(s.n) }

func (s *number) setLimit(n int) { s.load(); s.n = n }

type getter struct {
	once sync.Once
	tab  map[string]int
}

func (s *getter) table() map[string]int {
	s.once.Do(func() { s.tab = map[string]int{} }) // DO
	return s.tab
}

func (s *getter) serve(http.ResponseWriter, *http.Request) { println(s.table()["a"]) }

func (s *getter) set(k string) { s.table()[k]++ }

type element struct {
	once sync.Once
	ptrs map[string]*T
}

func (s *element) load() { s.once.Do(func() { s.ptrs = map[string]*T{"a": {}} }) } // known miss: the write is made on a condition

func (s *element) serve(http.ResponseWriter, *http.Request) { s.load(); println(s.ptrs["a"].n) }

func (s *element) inc(k string) {
	s.load()
	if t, ok := s.ptrs[k]; ok {
		t.n++
	}
}

type method struct {
	once sync.Once
	t    *T
}

func (s *method) load() { s.once.Do(func() { s.t = &T{} }) } // DO

func (s *method) serve(http.ResponseWriter, *http.Request) { s.load(); println(s.t.get()) }

func (s *method) inc() { s.load(); s.t.inc() }

type helper struct {
	once sync.Once
	tab  map[string]int
}

func (s *helper) load() { s.once.Do(func() { s.tab = map[string]int{} }) } // DO

func (s *helper) serve(http.ResponseWriter, *http.Request) { s.load(); println(s.tab["a"]) }

func (s *helper) set() { s.load(); set(s.tab) }

// The memory has another name.
type alias struct {
	once     sync.Once
	cur, def map[string]int
}

func (s *alias) load() { s.once.Do(func() { s.cur = s.def }) } // DO

func (s *alias) serve(http.ResponseWriter, *http.Request) { s.load(); println(s.cur["a"]) }

func (s *alias) set(k string) { s.def[k]++ }

// No race: the map is only used under the mutex after the Do.
type locked struct {
	once sync.Once
	mu   sync.Mutex
	tab  map[string]int
}

func (s *locked) load() { s.once.Do(func() { s.tab = map[string]int{} }) }

func (s *locked) serve(http.ResponseWriter, *http.Request) {
	s.load()
	func() { s.mu.Lock(); defer s.mu.Unlock(); s.tab["a"]++ }() // want "SAFE008"
}

// A race: get reads without the mutex.
type half struct {
	once sync.Once
	mu   sync.Mutex
	tab  map[string]int
}

func (s *half) load() { s.once.Do(func() { s.tab = map[string]int{} }) } // DO

func (s *half) serve(http.ResponseWriter, *http.Request) { s.load(); println(s.get("a")) }

func (s *half) get(k string) int { s.load(); return s.tab[k] }

func (s *half) set(k string) { s.load(); s.mu.Lock(); defer s.mu.Unlock(); s.tab[k]++ }

type clean struct {
	once sync.Once
	re   *regexp.Regexp
	err  error
	t    *T
	tab  map[string][]string
	raw  []byte
}

func (s *clean) load() {
	s.once.Do(func() {
		s.re, s.err = regexp.Compile("a")
		s.t = &T{n: 1}
		s.tab = map[string][]string{"a": {"b"}}
		s.raw = []byte("x")
	})
}

func (s *clean) fail() error { s.load(); return s.err }

func (s *clean) serve(http.ResponseWriter, *http.Request) {
	s.load()
	if errors.Is(s.err, http.ErrAbortHandler) || s.t == nil {
		return
	}
	for k, v := range s.tab {
		println(k, len(v), v[0], string(s.raw))
	}
	println(s.t.get(), s.re.MatchString("a"))
}

REGISTER

func local(m *http.ServeMux) (update func()) {
	var once sync.Once
	var v int
	var tab map[string]*T
	m.HandleFunc("/local", func(http.ResponseWriter, *http.Request) {
		once.Do(func() { v = 1 }) // known miss: what runs the literal is not seen
		once.Do(func() { tab = map[string]*T{"a": {}} }) // known miss: as above
		println(v, tab["a"].n)
	})
	return func() { // want "SAFE003"
		once.Do(func() {})
		v = 2
		tab["a"].n++
	}
}
`

// TestHandlerWriteInOnceAndLater: outside the function of the Do only reads are accepted. A write after a Do
// races with a handler that reads after its own, also one to memory that the field leads to. The write in the Do is not
// reported for that, whether the function that writes runs beside the handler or not: known misses.
func TestHandlerWriteInOnceAndLater(t *testing.T) {
	registered := strings.NewReplacer("// DO", "// known miss", "REGISTER", `func register(m *http.ServeMux) {
	m.HandleFunc("/1", (&reload{}).serve)
	m.HandleFunc("/2", (&number{}).serve)
	m.HandleFunc("/3", (&getter{}).serve)
	m.HandleFunc("/4", (&element{}).serve)
	m.HandleFunc("/5", (&method{}).serve)
	m.HandleFunc("/6", (&helper{}).serve)
	m.HandleFunc("/7", (&alias{def: map[string]int{}}).serve)
	m.HandleFunc("/8", (&locked{}).serve)
	m.HandleFunc("/9", (&clean{}).serve)
	m.HandleFunc("/10", (&half{}).serve)
}`)
	runHandlerFiles(t, map[string]string{"later/later.go": registered.Replace(laterSrc)}, "later")

	// The functions run in goroutines.
	started := strings.NewReplacer("// DO", "// known miss", `// want "SAFE008"`, "// REPORT", "REGISTER", `func register(m *http.ServeMux) {
	s0 := &reload{}
	m.HandleFunc("/s0", s0.serve)
	go s0.set("a", 1)
	s1 := &number{}
	m.HandleFunc("/s1", s1.serve)
	go s1.setLimit(1)
	s2 := &getter{}
	m.HandleFunc("/s2", s2.serve)
	go s2.set("a")
	s3 := &element{}
	m.HandleFunc("/s3", s3.serve)
	go s3.inc("a")
	s4 := &method{}
	m.HandleFunc("/s4", s4.serve)
	go s4.inc()
	s5 := &helper{}
	m.HandleFunc("/s5", s5.serve)
	go s5.set()
	s6 := &alias{def: map[string]int{}}
	m.HandleFunc("/s6", s6.serve)
	go s6.set("a")
	s7 := &half{}
	m.HandleFunc("/s7", s7.serve)
	go s7.set("a")
	m.HandleFunc("/8", (&locked{}).serve)
	m.HandleFunc("/9", (&clean{}).serve)
}`)
	checkMarkedLines(t, map[string]string{"p/p.go": strings.Replace(started.Replace(laterSrc), "package later", "package p", 1)}, "SAFE008")
}

// TestHandlerWriteAndCopiedSlice: a struct with its own mutex or Once that lies in a slice is copied or
// overwritten, without the mutex, by whatever copies the elements of that slice. These are known misses: a copy that is seen is
// only known to be of a struct of the same type, and not of this one.
func TestHandlerWriteAndCopiedSlice(t *testing.T) {
	type shape struct{ name, elems, use, want string }
	const racy = " // known miss"
	var b strings.Builder
	b.WriteString(`package copies

import (
	"net/http"
	"slices"
	"sync"
)

type list []list

func grow(l list) list { return append(l, nil) }

func more[T any](s *[]T) { *s = append(*s, make([]T, 1)...) }

`)
	for _, s := range []shape{
		{"clone", "[]cloneT", "_ = slices.Clone(s.a)", racy},
		{"appends", "[]appendsT", "_ = append([]appendsT(nil), s.a...)", racy},
		{"grows", "[]growsT", "s.a = append(s.a, make([]growsT, 1)...)", racy},
		{"copies", "[]copiesT", "copy(s.a, make([]copiesT, 2))", racy},
		{"copyLater", "[]copyLaterT", "defer copy(make([]copyLaterT, 2), s.a)", racy},
		{"clears", "[]clearsT", "clear(s.a)", racy},
		{"array", "*[2]arrayT", "_ = slices.Clone(s.a[:])", racy},
		{"nested", "[]struct{ x, y nestedT }", "_ = slices.Clone(s.a)", racy},
		{"value", "[]valueT", "f := slices.Clone[[]valueT]; _ = f(s.a)", racy},
		{"growsThere", "[]growsThereT", "more(&s.a)", racy},
		{"concat", "[][]concatT", "_ = slices.Concat(s.a...)", racy},
		{"ranges", "[]rangesT", "for x := range slices.Values(s.a) { println(x.hits) }", racy},
		{"pointers", "[]*pointersT", "_ = slices.Clone(s.a)", ""},
		{"counts", "[]countsT", "println(len(s.a), cap(s.a))", ""},
	} {
		elem := map[string]string{"nested": "&s.a[0].x", "concat": "&s.a[0][0]", "pointers": "s.a[0]"}[s.name]
		if elem == "" {
			elem = "&s.a[0]"
		}
		fmt.Fprintf(&b, `type %[1]sT struct {
	mu   sync.Mutex
	once sync.Once
	hits, %[1]sLazy int
}

func (c *%[1]sT) locked(f func()) { c.mu.Lock(); defer c.mu.Unlock(); f() }

type %[1]s struct{ a %[2]s }

func (s *%[1]s) serve(http.ResponseWriter, *http.Request) {
	c := %[5]s
	c.locked(func() { c.hits++ })%[4]s
	c.once.Do(func() { c.%[1]sLazy = 1 })%[4]s
}

func (s *%[1]s) use() { %[3]s }

func handle%[1]s(m *http.ServeMux, a %[2]s) { m.HandleFunc("/%[1]s", (&%[1]s{a: a}).serve) } // want "SAFE002"

`, s.name, s.elems, s.use, s.want, elem)
	}
	runHandlerFiles(t, map[string]string{"copies/copies.go": b.String()}, "copies")
}

// TestHandlerWriteInLockedLiteral: a literal that a handler hands to a helper, which calls it only while it
// holds a mutex, writes under that mutex. It is not reported when every use of the field holds it too and is
// direct. A helper of another package says in its fact what it holds.
func TestHandlerWriteInLockedLiteral(t *testing.T) {
	runHandlerFiles(t, map[string]string{
		"locklib/locklib.go": `package locklib

import "sync"

func With(mu *sync.Mutex, f func()) { mu.Lock(); defer mu.Unlock(); f() }

func RWith(mu *sync.RWMutex, f func()) { mu.RLock(); defer mu.RUnlock(); f() }

type Locker struct{ mu sync.Mutex }

func (l *Locker) Do(f func()) { l.mu.Lock(); f(); l.mu.Unlock() }

func (l *Locker) After(f func()) { l.mu.Lock(); l.mu.Unlock(); f() }

func Lend(mu *sync.Mutex, f func(*sync.Mutex)) { mu.Lock(); f(mu); mu.TryLock(); mu.Unlock() }

func Early(mu *sync.Mutex, f func(unlock func())) { mu.Lock(); f(sync.OnceFunc(mu.Unlock)) }

func hold(mu *sync.Mutex) (release func()) { mu.Lock(); return mu.Unlock }

func Notify(mu *sync.Mutex, f func()) { release := hold(mu); release(); f() }

func (l *Locker) Maybe(b bool, f func()) {
	if b {
		l.mu.Lock()
		defer l.mu.Unlock()
	}
	f()
}
`,
		"locked/locked.go": `package locked

import (
	"maps"
	"net/http"
	"sync"

	"locklib"
)

type counter struct {
	mu   sync.Mutex
	hits map[string]int
	n    int
	l    locklib.Locker
	in   map[string]int
	xs   []item
	set  int //gosree:guarded_by mu
}

type item struct{ v int }

func newCounter() *counter {
	c := &counter{hits: map[string]int{"a": 1}, in: map[string]int{}}
	c.n = 1
	return c
}

func (c *counter) locked(f func()) { c.mu.Lock(); defer c.mu.Unlock(); f() }

func (c *counter) add(k string) { c.locked(func() { c.hits[k]++; c.n++; delete(c.hits, "b") }) }

func (c *counter) same(w http.ResponseWriter, r *http.Request) { c.add(r.URL.Path) }

func (c *counter) other(w http.ResponseWriter, r *http.Request) {
	locklib.With(&c.mu, func() { c.hits[r.URL.Path]++; c.n++; c.set++ })
	c.l.Do(func() { c.in[r.URL.Path]++ })
}

func (c *counter) inPlace(w http.ResponseWriter, r *http.Request) {
	func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.n++
	}()
}

func (c *counter) reset(w http.ResponseWriter, r *http.Request) {
	c.locked(func() { c.hits = map[string]int{} })
	c.locked(func() { c.xs = make([]item, 3); c.xs[0].v++ })
}

func (c *counter) total(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	n := c.n + len(c.hits)
	for _, v := range c.hits {
		n += v
	}
	for i := range c.xs {
		n += c.xs[i].v
	}
	c.mu.Unlock()
	println(n)
}

type racer struct {
	mu, mu2                sync.Mutex
	rw                     sync.RWMutex
	l                      locklib.Locker
	a, b, c, d, e, f, g, h, i int
	set                    int //gosree:guarded_by mu
	given, out, kept, held map[string]int
	buf, str               []byte
}

func newRacer(m map[string]int) *racer {
	return &racer{given: m, out: map[string]int{}, kept: map[string]int{}, buf: []byte{0}, str: []byte{0}}
}

func (r *racer) locked(f func())  { r.mu.Lock(); defer r.mu.Unlock(); f() }
func (r *racer) locked2(f func()) { r.mu2.Lock(); defer r.mu2.Unlock(); f() }

func (r *racer) readOutside(http.ResponseWriter, *http.Request) {
	r.locked(func() { r.a++ }) // want "SAFE008"
	println(r.a)
}

func (r *racer) twoLocks(http.ResponseWriter, *http.Request) {
	r.locked(func() { r.b++ }) // want "SAFE008"
	r.locked2(func() { r.b++ }) // want "SAFE008"
}

func (r *racer) readLock(http.ResponseWriter, *http.Request) {
	locklib.RWith(&r.rw, func() { r.c++ }) // want "SAFE008"
}

func (r *racer) unlocked(http.ResponseWriter, *http.Request) {
	r.l.After(func() { r.d++ }) // want "SAFE008"
	r.l.Maybe(false, func() { r.e++ }) // want "SAFE008"
}

// The literal is given what it unlocks the mutex with.
func (r *racer) unlocks(http.ResponseWriter, *http.Request) {
	locklib.Lend(&r.mu, func(m *sync.Mutex) { m.Unlock(); r.g++ }) // want "SAFE008"
	locklib.Early(&r.mu, func(unlock func()) { unlock(); r.h++ }) // want "SAFE008"
	locklib.Lend(&r.mu, func(m *sync.Mutex) { m.Unlock(); r.set++ }) // want "SAFE009"
}

func (r *racer) lock() (unlock func()) { r.mu.Lock(); return r.mu.Unlock }

func (r *racer) notify(f func()) { unlock := r.lock(); unlock(); f() }

func (r *racer) unlocksItself(http.ResponseWriter, *http.Request) {
	r.notify(func() { r.i++ }) // want "SAFE008"
	locklib.Notify(&r.mu, func() { r.i++ }) // want "SAFE008"
	locklib.Notify(&r.mu, func() { r.set++ }) // want "SAFE009"
	func() {
		unlock := r.lock()
		unlock()
		r.i++ // want "SAFE008"
	}()
}

func (r *racer) lockOfTheRequest(http.ResponseWriter, *http.Request) {
	var mu sync.Mutex
	locklib.With(&mu, func() { r.f++ }) // want "SAFE008"
}

// Two racers may have been given one map.
func (r *racer) givenMap(http.ResponseWriter, *http.Request) {
	r.locked(func() { r.given["a"]++ }) // want "SAFE008"
}

func (r *racer) snapshot() map[string]int { r.mu.Lock(); defer r.mu.Unlock(); return r.out }

func (r *racer) leaves(http.ResponseWriter, *http.Request) {
	r.locked(func() { r.out["a"]++ }) // want "SAFE008"
	println(r.snapshot()["a"])
}

func (r *racer) putAway(all map[string]map[string]int) { r.mu.Lock(); all["a"] = r.kept; r.mu.Unlock() }

func (r *racer) leavesInMap(http.ResponseWriter, *http.Request) {
	r.locked(func() { r.kept["a"]++ }) // want "SAFE008"
	all := map[string]map[string]int{}
	r.putAway(all)
	println(all["a"]["a"])
}

func (r *racer) copies(http.ResponseWriter, *http.Request) {
	r.locked(func() { r.buf[0]++ }) // want "SAFE008"
	r.mu.Lock()
	b := r.buf
	r.mu.Unlock()
	println(len(append([]byte(nil), b...)))
}

func (r *racer) converts(http.ResponseWriter, *http.Request) {
	r.locked(func() { r.str[0]++ }) // want "SAFE008"
	r.mu.Lock()
	b := r.str
	r.mu.Unlock()
	println(string(b))
}

// These are safe and still reported: a use that is not on the short list of direct ones.
type kept struct {
	mu   sync.Mutex
	log  []string
	m, n map[string]int
}

func (k *kept) locked(f func()) { k.mu.Lock(); defer k.mu.Unlock(); f() }

func (k *kept) use(w http.ResponseWriter, r *http.Request) {
	k.locked(func() { k.log = append(k.log, "a") }) // want "SAFE008"
	k.locked(func() { k.m["a"]++ }) // want "SAFE008"
	k.locked(func() {
		if k.n == nil {
			k.n = map[string]int{} // want "SAFE008"
		}
	})
}

func (k *kept) all() map[string]int { k.mu.Lock(); defer k.mu.Unlock(); return maps.Clone(k.m) }

func reg(m *http.ServeMux) {
	m.HandleFunc("/kept", (&kept{m: map[string]int{}}).use)
	m.HandleFunc("/same", newCounter().same)
	m.HandleFunc("/other", newCounter().other)
	m.HandleFunc("/place", newCounter().inPlace)
	m.HandleFunc("/reset", newCounter().reset)
	m.HandleFunc("/total", newCounter().total)
	m.HandleFunc("/1", newRacer(map[string]int{}).readOutside)
	m.HandleFunc("/2", newRacer(map[string]int{}).twoLocks)
	m.HandleFunc("/3", newRacer(map[string]int{}).readLock)
	m.HandleFunc("/4", newRacer(map[string]int{}).unlocked)
	m.HandleFunc("/5", newRacer(map[string]int{}).lockOfTheRequest)
	m.HandleFunc("/6", newRacer(map[string]int{}).givenMap)
	m.HandleFunc("/7", newRacer(map[string]int{}).leaves)
	m.HandleFunc("/8", newRacer(map[string]int{}).leavesInMap)
	m.HandleFunc("/9", newRacer(map[string]int{}).copies)
	m.HandleFunc("/10", newRacer(map[string]int{}).converts)
	m.HandleFunc("/11", newRacer(map[string]int{}).unlocks)
	m.HandleFunc("/12", newRacer(map[string]int{}).unlocksItself)
}
`,
	}, "locked")
}

// lockedReaders are methods that use the map s.m or the slice s.b of a struct whose handler use writes to both in
// a literal under s.mu. Those in racy take the memory out of the lock.
var lockedReaders = []struct{ name, body, racy string }{
	{"reader", "s.mu.Lock(); x := bytes.NewReader(s.b); s.mu.Unlock(); _, _ = io.Copy(w, x)", "b"},
	{"buffered", "s.mu.Lock(); x := bufio.NewReader(bytes.NewReader(s.b)); s.mu.Unlock(); _, _ = io.Copy(w, x)", "b"},
	{"request", "s.mu.Lock(); x, _ := http.NewRequest(\"POST\", \"http://x\", bytes.NewReader(s.b)); s.mu.Unlock(); _, _ = io.Copy(w, x.Body)", "b"},
	{"keys", "s.mu.Lock(); x := maps.Keys(s.m); s.mu.Unlock(); for v := range x { println(v) }", "m"},
	{"values", "s.mu.Lock(); x := slices.Values(s.b); s.mu.Unlock(); for v := range x { println(v) }", "b"},
	{"sorted", "s.mu.Lock(); x := maps.Keys(s.m); s.mu.Unlock(); println(len(slices.Sorted(x)))", "m"},
	{"ctx", "s.mu.Lock(); x := context.WithValue(r.Context(), 1, s.m); s.mu.Unlock(); println(len(x.Value(1).(map[string]int))) // want \"SAFE002\" \"SAFE003\"", "m"},
	{"wrap", "s.mu.Lock(); x := readlib.Wrap(s.m); s.mu.Unlock(); println(x.Size())", "m"},
	{"seq", "s.mu.Lock(); x := readlib.All(s.m); s.mu.Unlock(); for v := range x { println(v) }", "m"},
	{"closure", "s.mu.Lock(); x := readlib.Lazy(s.m); s.mu.Unlock(); println(x())", "m"},
	{"unsafeString", "s.mu.Lock(); x := unsafe.String(&s.b[0], len(s.b)); s.mu.Unlock(); _, _ = io.WriteString(w, x)", "b"},
	{"variable", "s.mu.Lock(); x := s.m; s.mu.Unlock(); println(x[\"a\"])", "m"},
	{"element", "s.mu.Lock(); x := &s.b[0]; s.mu.Unlock(); println(*x)", "b"},
	{"part", "s.mu.Lock(); x := s.b[1:]; s.mu.Unlock(); println(x[0])", "b"},
	{"captured", "s.mu.Lock(); x := func() int { return len(s.m) }; s.mu.Unlock(); println(x())", "m"},
	{"deferred", "s.mu.Lock(); defer delete(s.m, \"a\"); s.mu.Unlock()", "m"},
	{"given", "m := map[string]int{}; s.mu.Lock(); s.m = m; s.mu.Unlock(); m[\"a\"] = 1", "m"},
	{"array", "var a [4]byte; p := &a; s.mu.Lock(); s.b = a[:]; s.mu.Unlock(); println(p[0])", "b"},
	{"readLock", "s.rw.RLock(); println(s.m[\"a\"], s.b[0]); s.rw.RUnlock()", "mb"},

	{"direct", "s.mu.Lock(); n := len(s.b); for i := range s.b { n += int(s.b[i]) }; for _, v := range s.m { n += v }; s.mu.Unlock(); println(n)", ""},
	{"writes", "s.mu.Lock(); defer s.mu.Unlock(); s.m[\"b\"] = 1; delete(s.m, \"a\"); s.b[1] = 2; s.m = map[string]int{}", ""},
	{"element2", "s.mu.Lock(); v, ok := s.m[\"a\"]; s.mu.Unlock(); println(v, ok)", ""},
}

// TestLockedLiteralKeepsRacyReaders: the write in the literal is reported where some other method, although it
// loads the map or slice under the lock, uses it after the unlock.
func TestLockedLiteralKeepsRacyReaders(t *testing.T) {
	var types, reg strings.Builder
	for _, r := range lockedReaders {
		want := func(field string) string {
			if strings.Contains(r.racy, field) {
				return " // want \"SAFE008\""
			}
			return ""
		}
		fmt.Fprintf(&types, `
type %[1]s struct {
	mu sync.Mutex
	rw sync.RWMutex
	m  map[string]int
	b  []byte
}

func (s *%[1]s) locked(f func()) { s.mu.Lock(); defer s.mu.Unlock(); f() }

func (s *%[1]s) use(w http.ResponseWriter, r *http.Request) {
	s.locked(func() {
		s.m["a"]++%[3]s
		s.b[0]++%[4]s
	})
}

func (s *%[1]s) read(w http.ResponseWriter, r *http.Request) {
	%[2]s
}
`, r.name, r.body, want("m"), want("b"))
		fmt.Fprintf(&reg, "\tm.HandleFunc(\"/%[1]s\", (&%[1]s{m: map[string]int{}, b: []byte{1, 2}}).use)\n", r.name)
	}
	runHandlerFiles(t, map[string]string{
		"readlib/readlib.go": `package readlib

import "iter"

type Set struct{ m map[string]int }

func Wrap(m map[string]int) *Set { return &Set{m} }

func (s *Set) Size() int { return len(s.m) }

func All(m map[string]int) iter.Seq[int] {
	return func(yield func(int) bool) {
		for _, v := range m {
			if !yield(v) {
				return
			}
		}
	}
}

func Lazy(m map[string]int) func() int { return func() int { return len(m) } }
`,
		"readers/readers.go": `package readers

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"maps"
	"net/http"
	"slices"
	"sync"
	"unsafe"

	"readlib"
)
` + types.String() + "\nfunc register(m *http.ServeMux) {\n" + reg.String() + "}\n",
	}, "readers")
}

// TestDeepCopyUnlessNil: a copy whose pointer is replaced unless it is nil shares nothing through it. It does
// where the pointer is not replaced on some path, where another one is tested, and where the tested one may
// have changed since the copy.
func TestDeepCopyUnlessNil(t *testing.T) {
	runHandlerFiles(t, map[string]string{
		"deeplib/deeplib.go": `package deeplib

type TLS struct{ N int }
`,
		"deep/deep.go": `package deep

import (
	"net/http"
	"strings"
	"sync"

	"deeplib"
)

type config struct {
	A, B *deeplib.TLS
	In   struct{ P *deeplib.TLS }
	Name string
}

func (c *config) clone() *config {
	d := *c
	if c.A != nil {
		t := *c.A
		d.A = &t
	}
	if d.B != nil {
		t := *d.B
		d.B = &t
	}
	if nil == c.In.P {
		return &d
	}
	t := *c.In.P
	d.In.P = &t
	return &d
}

func (c config) byValue() config {
	if c.A != nil {
		t := *c.A
		c.A = &t
	}
	return c
}

type S struct {
	mu  sync.Mutex
	cfg *config //gosree:guarded_by mu
	c   *config
}

func (s *S) guarded() {
	s.mu.Lock()
	x, y, z := s.cfg.clone(), s.cfg.byValue(), *s.cfg
	if z.A != nil {
		t := *z.A
		z.A = &t
	}
	s.mu.Unlock()
	x.A.N++
	y.A.N++
	z.A.N++
	y.B.N++ // want "SAFE009"
	z.B.N++ // want "SAFE009"
}

func (s *S) clean(http.ResponseWriter, *http.Request) {
	x, y := s.c.clone(), s.c.byValue()
	x.A.N++
	x.B.N++
	y.A.N++
	s.c.cloned().A.N++
}

func (c *config) one() *config {
	d := *c
	if c.A != nil {
		t := *c.A
		d.A = &t
	}
	return &d
}

func (c *config) sometimes(b bool) *config {
	d := *c
	if c.A != nil {
		if b {
			t := *c.A
			d.A = &t
		}
	}
	return &d
}

func (c *config) ifNil() *config {
	d := *c
	if c.A == nil {
		d.A = &deeplib.TLS{}
	}
	return &d
}

func (c *config) testsOther() *config {
	d := *c
	if c.B != nil {
		t := *c.B
		d.A = &t
	}
	return &d
}

func (c *config) changed() *config {
	d := *c
	c.A = nil // want "SAFE008"
	if c.A != nil {
		d.A = &deeplib.TLS{}
	}
	return &d
}

func (c *config) clear() { c.A = nil } // want "SAFE008"

func (c *config) cleared() *config {
	d := *c
	c.clear()
	if c.A != nil {
		d.A = &deeplib.TLS{}
	}
	return &d
}

var current *config // want "SAFE006"

func reload() { current.A = nil }

// reload may change what c points to between the copy and the test.
func (c *config) reloaded() *config {
	d := *c
	reload()
	if c.A != nil {
		d.A = &deeplib.TLS{}
	}
	return &d
}

func (c *config) cloned() *config {
	d := *c
	d.Name = strings.Clone(c.Name)
	if c.A != nil {
		t := *c.A
		d.A = &t
	}
	return &d
}

func (c *config) early(b bool) *config {
	d := *c
	if b {
		return &d
	}
	if c.A != nil {
		d.A = &deeplib.TLS{}
	}
	return &d
}

func (s *S) racy(_ http.ResponseWriter, r *http.Request) {
	s.c.one().B.N++ // want "SAFE008"
	s.c.sometimes(r == nil).A.N++ // want "SAFE008"
	s.c.ifNil().A.N++ // want "SAFE008"
	s.c.testsOther().A.N++ // want "SAFE008"
	s.c.changed().A.N++ // want "SAFE008"
	s.c.cleared().A.N++ // want "SAFE008"
	s.c.early(r == nil).A.N++ // want "SAFE008"
	s.c.reloaded().A.N++ // want "SAFE008"
}

func reg(m *http.ServeMux) {
	m.HandleFunc("/clean", (&S{c: &config{}}).clean)
	m.HandleFunc("/racy", (&S{c: &config{}}).racy)
}
`,
	}, "deep")
}

// Outside the Do, a literal in the function that is called may write. In the Do, what is stored may be memory
// that something else holds. Neither is a reason to report the write in the Do: known misses (docs/RULES.md).
func TestHandlerWriteInOnceAndHeldElsewhere(t *testing.T) {
	runHandlerFiles(t, map[string]string{
		"held/held.go": `package held

import (
	"net/http"
	"sync"
)

type limits struct {
	mu  sync.Mutex
	max int
}

func (l *limits) locked(f func()) { l.mu.Lock(); defer l.mu.Unlock(); f() }
func (l *limits) set(n int)       { l.locked(func() { l.max = n }) }
func (l *limits) setLater(n int)  { defer func() { l.max = n }() }
func (l *limits) get() int        { return l.max }

type server struct {
	once   sync.Once
	region string
	lim    *limits
	lim2   *limits
	lim3   *limits
}

func (s *server) load() {
	s.once.Do(func() {
		s.lim = &limits{max: 1}  // known miss
		s.lim2 = &limits{max: 1} // known miss
		s.lim3 = &limits{max: 1}
	})
}

func (s *server) serve(http.ResponseWriter, *http.Request) {
	s.load()
	println(s.lim.max, s.lim2.max, s.lim3.max)
}

func (s *server) setMax(n int)  { s.load(); s.lim.set(n) }
func (s *server) setMax2(n int) { s.load(); s.lim2.setLater(n) }
func (s *server) max3() int     { s.load(); return s.lim3.get() }

type conf struct {
	limit int
	names []string
	tab   map[string]int
}

type picker struct {
	once    sync.Once
	region  string
	tables  map[string]map[string]int
	all     []int
	opt     *conf
	confs   []*conf
	names   []string
	looked  map[string]int
	checked map[string]int
	top     []int
	byDef   *conf
	inside  *conf
	listed  []map[string]int
	fresh   *conf
	built   []string
	reg     *registry
	added   map[string]int
	copied  []*conf
	sized   []*conf
	keys    map[*conf]bool
	copied2 []int
}

type registry struct{ all []map[string]int }

func (r *registry) add(m map[string]int) { r.all = append(r.all, m) } // want "SAFE008"
func (r *registry) reset()               { r.all[0]["a"] = 0 }

func (s *picker) load() {
	s.once.Do(func() {
		s.looked = s.tables[s.region] // known miss
		if t, ok := s.tables[s.region]; ok {
			s.checked = t // known miss
		}
		s.top = s.all[:2] // known miss
		c := s.opt
		if c == nil {
			c = &conf{}
		}
		s.byDef = c                                       // known miss
		s.inside = &conf{tab: s.tables[s.region]}         // known miss
		s.listed = append(s.listed, s.tables[s.region])   // known miss
		s.fresh = &conf{limit: 1, tab: map[string]int{}}
		var out []string
		for _, n := range s.names {
			out = append(out, n+"!")
		}
		s.built = out
		m := map[string]int{"a": 1}
		s.reg.add(m)
		s.added = m  // known miss
		some := make([]*conf, len(s.confs))
		copy(some, s.confs)
		s.copied = some // known miss
		one := make([]*conf, 1)
		one[0] = s.confs[0]
		s.sized = one                          // known miss
		s.keys = map[*conf]bool{s.opt: true} // known miss
		ints := make([]int, 2)
		copy(ints, s.all)
		s.copied2 = ints
	})
}

// The memory that is stored above is written where it came from: this races with the handler.
func (s *picker) poke() {
	s.tables["b"]["a"] = 2
	s.all[0] = 2
	s.opt.limit = 2
	s.confs[0].limit = 2
}

func (s *picker) serve(http.ResponseWriter, *http.Request) {
	s.load()
	println(s.looked["a"], s.checked["a"], s.top[0], s.byDef.limit, s.inside.tab["a"], s.listed[0]["a"], s.fresh.tab["a"], s.built[0], s.added["a"], s.copied[0].limit, s.sized[0].limit, len(s.keys), s.copied2[0])
}

func register(s *server, p *picker) {
	http.HandleFunc("/a", s.serve) // want "SAFE002"
	go s.setMax(2) // want "SAFE003" "SAFE002"
	go s.setMax2(2) // want "SAFE003" "SAFE002"
	http.HandleFunc("/b", p.serve) // want "SAFE002"
}
`,
	}, "held")
}

// TestHandlerWriteInOnceGivenAway: what a Do stores is given to something else as well, or something else is put into it.
// A known miss is a race, since poke writes what was given away. The others put new memory together. The reports that are
// wanted here are of other writes on these lines: to s.bases, s.other and s.reg, and by the call of s.hook.
func TestHandlerWriteInOnceGivenAway(t *testing.T) {
	runHandlerFiles(t, map[string]string{
		"given/given.go": `package given

import (
	"encoding/json"
	"maps"
	"net/http"
	"sort"
	"sync"
)

type opts struct { n int; tab map[string]int }

type conf struct {
	n      int
	sub    opts
	opts   *opts
	tab    map[string]int
	all    []*opts
	names  []string
	idx    map[string][]string
	byName map[string]*opts
}

func (c *conf) set(m map[string]int) { c.tab = m }
func (c *conf) def()                 { if c.n == 0 { c.n = 1 } }

func defaults() *conf       { return &conf{n: 1} }
func parse() (*conf, error) { return &conf{n: 1}, nil }

type reg struct {
	mu   sync.Mutex
	all  []*conf
	any  []any
	tabs []map[string]int
	subs []*opts
	last *conf
}

func (r *reg) add(c *conf)            { r.mu.Lock(); r.all = append(r.all, c); r.mu.Unlock() } // want "SAFE008"
func (r *reg) keep(c any)             { r.mu.Lock(); r.any = append(r.any, c); r.mu.Unlock() } // want "SAFE008"
func (r *reg) track(m map[string]int) { r.mu.Lock(); r.tabs = append(r.tabs, m); r.mu.Unlock() } // want "SAFE008"
func (r *reg) addSub(o *opts)         { r.mu.Lock(); r.subs = append(r.subs, o); r.mu.Unlock() } // want "SAFE008"
func (r *reg) self() *reg             { return r }

var (
	mu   sync.Mutex
	last *conf // want "SAFE006"
)

type server struct {
	on     bool
	reg    *reg
	ch     chan *conf
	sm     sync.Map
	shared map[string]int
	base   *opts
	bases  map[string]*opts
	words  []string
	hook   func(*conf)
	other  *conf
	q0, q1, q2 sync.Once
	h0, h1, h2 *conf
	p26, p27, p28, p29, p30, p31, p32, p33, p34, p35, p36 sync.Once
	g26, g27, g28, g29, g30, g31, g32, g33, g34, g35, g36 *conf
	o0, o1, o2, o3, o4, o5, o6, o7, o8, o9, o10, o11, o12, o13, o14, o15, o16, o17, o18, o19, o20, o21, o22, o23, o24, o25 sync.Once
	f0, f1, f2, f3, f4, f5, f6, f7, f8, f9, f10, f11, f12, f13, f14, f15, f16, f17, f18, f19, f20, f21, f22, f23, f24, f25 *conf
}

func (s *server) more(http.ResponseWriter, *http.Request) {
	// a literal that is kept
	s.p26.Do(func() { c := &conf{}; on(func() { c.n++ }); s.g26 = c }) // known miss
	// a literal that is kept, later
	s.p27.Do(func() { m := map[string]int{}; s.g27 = &conf{tab: m}; on(func() { m["a"]++ }) }) // known miss
	// a method value
	s.p28.Do(func() { c := &conf{}; on(c.def); s.g28 = c }) // known miss
	// range
	s.p29.Do(func() { m := map[string]*opts{"a": {}}; for _, o := range m { s.reg.addSub(o) }; s.g29 = &conf{byName: m} }) // known miss
	// range, put in
	s.p30.Do(func() { m := map[string]*opts{"a": {}}; for _, o := range m { o.tab = s.shared }; s.g30 = &conf{byName: m} }) // known miss
	// read back
	s.p31.Do(func() { s.g31 = defaults(); s.reg.track(s.g31.tab) }) // known miss
	// read back with a range
	s.p32.Do(func() { s.g32 = defaults(); for _, o := range s.g32.byName { s.reg.addSub(o) } }) // known miss
	s.p33.Do(func() { c := defaults(); c.each(func(o *opts) { o.n = c.n }); s.g33 = c })
	s.p34.Do(func() { s.g34 = &conf{}; s.g34.tab = map[string]int{}; s.g34.n = 1 })
	// put in one of two maps
	s.q0.Do(func() { m := map[string]*opts{}; dst := s.bases; if dst == nil { dst = m }; for _, k := range s.words { o := &opts{}; m[k] = o; dst[k] = o } // want "SAFE008"
		s.h0 = &conf{byName: m} }) // known miss
	// put in a part of one of two
	s.q1.Do(func() { c := &conf{opts: &opts{}}; d := s.other; if d == nil { d = c }; t := map[string]int{}; d.opts.tab = t; c.tab = t // want "SAFE008"
		s.h1 = c }) // known miss
	s.q2.Do(func() { m := map[string]*opts{}; dst := map[string]*opts{}; if s.on { dst = m }; for _, k := range s.words { o := &opts{}; m[k] = o; dst[k] = o }; s.h2 = &conf{byName: m} })
	println(s.h0.n, s.h1.n, s.h2.n)
	// written after the Do
	c := defaults()
	s.p35.Do(func() { s.g35 = c }) // known miss
	c.n = 2
	var made *conf
	s.p36.Do(func() { c := &conf{}; s.g36 = c; made = c }) // known miss
	if made != nil { made.n = 1 }
	println(s.g26.n, s.g27.n, s.g28.n, s.g29.n, s.g30.n, s.g31.n, s.g32.n, s.g33.n, s.g34.n, s.g35.n, s.g36.n)
}

func (c *conf) each(f func(*opts)) { for _, o := range c.all { f(o) } }

// What writes the memory that the Dos have given away or taken from here: this races with the handlers.
func (r *reg) poke() {
	r.all[0].n = 2
	r.any[0].(*conf).n = 2
	r.tabs[0]["a"] = 2
	r.subs[0].n = 2
	r.last.n = 2
}

func (s *server) poke() {
	s.shared["a"] = 2
	s.base.n = 2
	s.bases["a"].n = 2
	s.other.opts.tab["a"] = 2
	last.n = 2
	(<-s.ch).n = 2
	if c, ok := s.sm.Load(1); ok {
		c.(*conf).n = 2 // want "SAFE005"
	}
	for _, f := range hooks {
		f()
	}
}

var (
	hmu   sync.Mutex
	hooks []func() // want "SAFE006"
)

func on(f func()) { hmu.Lock(); hooks = append(hooks, f); hmu.Unlock() }

func (s *server) serve(http.ResponseWriter, *http.Request) {
	// reg.add(call result)
	s.o0.Do(func() { c := defaults(); s.reg.add(c); s.f0 = c }) // known miss
	// interface
	s.o1.Do(func() { c := &conf{}; s.reg.keep(c); s.f1 = c }) // known miss
	// phi
	s.o2.Do(func() { var c *conf; if s.on { c = &conf{} } else { c = defaults() }; s.reg.add(c); s.f2 = c }) // known miss
	// part
	s.o3.Do(func() { c := defaults(); s.reg.track(c.tab); s.f3 = c }) // known miss
	// part address
	s.o4.Do(func() { c := &conf{}; s.reg.addSub(&c.sub); s.f4 = c }) // known miss
	// part address, later
	s.o5.Do(func() { c := &conf{}; s.f5 = c; s.reg.addSub(&c.sub) }) // known miss
	// global
	s.o6.Do(func() { c := &conf{}; mu.Lock(); last = c; mu.Unlock(); s.f6 = c }) // known miss
	// channel: SAFE008 is a known miss
	s.o7.Do(func() { c := &conf{}; s.f7 = c; s.ch <- c }) // want "SAFE002"
	// sync.Map: SAFE008 is a known miss
	s.o8.Do(func() { c := &conf{}; s.sm.Store(1, c); s.f8 = c }) // want "SAFE002" "SAFE003" "SAFE003"
	// getter
	s.o9.Do(func() { c := &conf{}; s.reg.self().last = c; s.f9 = c }) // want "SAFE008"
	// put in a result
	s.o10.Do(func() { c := defaults(); c.tab = s.shared; s.f10 = c }) // known miss
	// put in a result with an error
	s.o11.Do(func() { c, err := parse(); if err != nil { return }; c.tab = s.shared; s.f11 = c }) // known miss
	// nested
	s.o12.Do(func() { c := &conf{opts: &opts{}}; c.opts.tab = s.shared; s.f12 = c }) // known miss
	// element
	s.o13.Do(func() { c := &conf{all: make([]*opts, 1)}; c.all[0] = s.base; s.f13 = c }) // known miss
	// setter
	s.o14.Do(func() { c := defaults(); c.set(s.shared); s.f14 = c }) // known miss
	// in place
	s.o15.Do(func() { c := &conf{}; func() { last = c }(); s.f15 = c }) // known miss
	// map of others
	s.o16.Do(func() { m := map[string]*opts{}; maps.Copy(m, s.bases); s.f16 = &conf{byName: m} }) // known miss
	// dynamic
	s.o17.Do(func() { c := &conf{}; s.hook(c); s.f17 = c }) // want "SAFE008"
	s.o18.Do(func() { c := &conf{}; if json.Unmarshal(nil, c) != nil { return }; s.f18 = c })
	s.o19.Do(func() { c, err := parse(); if err != nil { return }; c.def(); c.tab = map[string]int{}; s.f19 = c })
	s.o20.Do(func() { l := []string{"b", "a"}; sort.Slice(l, func(i, j int) bool { return l[i] < l[j] }); s.f20 = &conf{names: l} })
	s.o21.Do(func() { m := map[string][]string{}; for _, n := range s.words { m[n] = append(m[n], n) }; s.f21 = &conf{idx: m} })
	s.o22.Do(func() { m := map[string]int{}; maps.Copy(m, s.shared); s.f22 = &conf{tab: m} })
	s.o23.Do(func() { c := &conf{opts: &opts{}}; c.opts.tab = map[string]int{}; c.all = append(c.all, c.opts); s.f23 = c })
	s.o24.Do(func() { m := map[string]*opts{}; for _, n := range s.words { o := &opts{}; m[n] = o; o.n = 2 }; s.f24 = &conf{byName: m} })
	s.o25.Do(func() { c := &conf{}; func() { c.n = 1 }(); s.f25 = c })
	println(s.f0.n, s.f1.n, s.f2.n, s.f3.n, s.f4.n, s.f5.n, s.f6.n, s.f7.n, s.f8.n, s.f9.n, s.f10.n, s.f11.n, s.f12.n, s.f13.n, s.f14.n, s.f15.n, s.f16.n, s.f17.n, s.f18.n, s.f19.n, s.f20.n, s.f21.n, s.f22.n, s.f23.n, s.f24.n, s.f25.n)
}

func register(s *server) {
	http.HandleFunc("/", s.serve)  // want "SAFE002"
	http.HandleFunc("/m", s.more) // want "SAFE003" "SAFE002"
	go s.reg.poke() // want "SAFE003" "SAFE002"
	go s.poke() // want "SAFE003" "SAFE002"
}
`,
	}, "given")
}

// TestOnceMemoryGivenToAnotherPackage: what a Do stored is passed to a function of another package. The write in the Do
// is not reported for that, also not if the function writes: a race, which is a known miss there. It is reported at the call.
func TestOnceMemoryGivenToAnotherPackage(t *testing.T) {
	values := map[string]string{
		"[]string":       `[]string{"a", "b", "c"}`,
		"[]byte":         `[]byte("abcdefgh")`,
		"map[string]int": `map[string]int{"a": 1}`,
		"url.Values":     `url.Values{"a": {"b"}}`,
		"http.Header":    `http.Header{"A": {"b"}}`,
		"*url.URL":       `&url.URL{Host: "x"}`,
		"*lib.Item":      `&lib.Item{N: 1}`,
		"*lib.Tab":       `lib.NewTab()`,
		"*lib.LTab":      `lib.NewLTab()`,
		"*lib.Box[int]":  `lib.NewBox(1, 2)`,
	}
	var src strings.Builder
	var routes strings.Builder
	n := 0
	add := func(typ, use, wantLoad, wantUse string) {
		value, ok := values[typ]
		if !ok {
			t.Fatalf("no value of type %s", typ)
		}
		fmt.Fprintf(&src, `
type s%[1]d struct { once sync.Once; v %[2]s }

func (s *s%[1]d) load() { s.v = %[3]s }%[5]s

func (s *s%[1]d) serve(http.ResponseWriter, *http.Request) {
	s.once.Do(s.load)
	%[4]s%[6]s
}
`, n, typ, value, use, wantLoad, wantUse)
		fmt.Fprintf(&routes, "\tmux.HandleFunc(\"/%[1]d\", (&s%[1]d{}).serve)\n", n)
		n++
	}
	for _, c := range [][2]string{
		{"[]string", `_ = slices.Contains(s.v, "a")`},
		{"[]string", `_ = slices.Index(s.v, "a")`},
		{"[]string", `_ = slices.Max(s.v)`},
		{"[]string", `_ = slices.Equal(s.v, s.v)`},
		{"[]string", `_ = slices.IsSorted(s.v)`},
		{"[]string", `_, _ = slices.BinarySearch(s.v, "a")`},
		{"[]string", `_ = strings.Join(s.v, ",")`},
		{"[]string", `_ = sort.SearchStrings(s.v, "a")`},
		{"[]string", `_ = sort.StringsAreSorted(s.v)`},
		{"[]byte", `_ = bytes.Contains(s.v, []byte("a"))`},
		{"[]byte", `_ = bytes.Index(s.v, []byte("a"))`},
		{"[]byte", `_ = bytes.IndexByte(s.v, 'a')`},
		{"[]byte", `_ = bytes.Compare(s.v, s.v)`},
		{"[]byte", `_ = bytes.Equal(s.v, s.v)`},
		{"[]byte", `_ = bytes.HasPrefix(s.v, s.v)`},
		{"[]byte", `_ = bytes.LastIndex(s.v, []byte("a"))`},
		{"[]byte", `_ = bytes.LastIndexByte(s.v, 'a')`},
		{"[]byte", `_ = bytes.EqualFold(s.v, s.v)`},
		{"[]byte", `_ = utf8.Valid(s.v)`},
		{"[]byte", `_ = utf8.RuneCount(s.v)`},
		{"[]byte", `_ = hex.EncodeToString(s.v)`},
		{"[]byte", `_ = base64.StdEncoding.EncodeToString(s.v)`},
		{"[]byte", `_ = binary.BigEndian.Uint32(s.v)`},
		{"[]byte", `_ = bytes.Join([][]byte{{1}}, s.v)`},
		{"map[string]int", `_ = maps.Equal(s.v, s.v)`},
		{"url.Values", `_ = s.v.Get("a")`},
		{"url.Values", `_ = s.v.Encode()`},
		{"url.Values", `_ = s.v.Has("a")`},
		{"http.Header", `_ = s.v.Get("a")`},
		{"*url.URL", `_ = s.v.String()`},
		{"*url.URL", `_ = s.v.Query()`},
		{"[]string", `_ = lib.Len(s.v)`},
		{"[]string", `_ = lib.Has(s.v, "a")`},
		{"[]string", `_ = lib.HasAny("a", s.v...)`},
		{"[]string", `_ = lib.Max(s.v)`},
		{"map[string]int", `_ = lib.Look(s.v, "a")`},
		{"*lib.Item", `_ = lib.Num(s.v)`},
		{"*lib.Item", `_ = lib.Value(s.v)`},
		{"*lib.Tab", `_ = s.v.Get("a")`},
		{"*lib.Tab", `_ = s.v.Size()`},
		{"*lib.Tab", `_ = s.v.Same(s.v)`},
		{"*lib.LTab", `_ = s.v.Get("a")`},
		{"*lib.Box[int]", `_ = s.v.Len()`},
	} {
		add(c[0], c[1], "", "")
	}
	for _, c := range [][2]string{
		{"[]string", `sort.Strings(s.v)`},
		{"[]string", `slices.Sort(s.v)`},
		{"[]string", `slices.Reverse(s.v)`},
		{"[]string", `slices.SortFunc(s.v, strings.Compare)`},
		{"[]string", `sort.Slice(s.v, func(i, j int) bool { return s.v[i] < s.v[j] })`},
		{"[]string", `lib.Into(s.v, []string{"q"})`},
		{"[]string", `lib.First(s.v)`},
		{"[]string", `lib.FirstOf("z", s.v...)`},
		{"[]string", `lib.Id(s.v)[0] = "p"`},
		{"[]string", `lib.Tail(s.v)[0] = "p"`},
		{"[]string", `_ = slices.Compact(s.v)`},
		{"[]string", `_ = slices.Delete(s.v, 0, 1)`},
		{"[]string", `_ = slices.Insert(s.v[:1], 1, "b")`},
		{"[]string", `copy(slices.Clip(s.v), []string{"q"})`},
		{"map[string]int", `maps.Copy(s.v, map[string]int{"a": 2})`},
		{"map[string]int", `maps.DeleteFunc(s.v, func(string, int) bool { return true })`},
		{"[]byte", `_, _ = io.ReadFull(rand.Reader, s.v)`},
		{"[]byte", `binary.BigEndian.PutUint32(s.v, 7)`},
		{"[]byte", `hex.Encode(s.v, []byte("a"))`},
		{"[]byte", `bytes.TrimSpace(s.v)[0] = 'a'`},
		{"url.Values", `s.v.Set("a", "b")`},
		{"http.Header", `s.v.Add("A", "b")`},
		{"*lib.Item", `lib.Inc(s.v)`},
		{"*lib.Tab", `s.v.Set("a")`},
		{"*lib.Tab", `s.v.Map()["a"]++`},
		{"*lib.Tab", `lib.NewTab().From(s.v); s.v.Map()["a"]++`},
		{"*lib.Box[int]", `s.v.All()[0]++`},
	} {
		add(c[0], c[1], " // known miss", ` // want "SAFE008"`)
	}
	// The call itself is not said to be a write either.
	add("[]string", `lib.Later(s.v)()`, " // known miss", "")
	// All that is written is written under the mutex of lib, and nothing is read without it: no race.
	add("[]string", `lib.Keep(s.v); lib.Touch()`, "", "")
	add("[]string", `lib.Go(s.v)`, " // known miss", ` // want "SAFE002"`)
	t.Parallel()
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"lib/lib.go": `package lib

import "sync"

type Item struct{ N int }

func Len(l []string) int { return len(l) }

func Has(l []string, s string) bool {
	for _, e := range l {
		if e == s {
			return true
		}
	}
	return false
}
func HasAny(s string, l ...string) bool     { return Has(l, s) }
func Look(m map[string]int, k string) int   { return m[k] }
func Num(p *Item) int                       { return p.N }
func Value(p *Item) Item                    { return *p }
func Max[T int | string](l []T) (m T) {
	for _, e := range l {
		m = max(m, e)
	}
	return m
}

type Tab struct{ m map[string]int }

func NewTab() *Tab                { return &Tab{m: map[string]int{"a": 1}} }
func (t *Tab) Get(k string) int   { return t.m[k] }
func (t Tab) Size() int           { return len(t.m) }
func (t *Tab) Same(o *Tab) bool   { return len(t.m) == len(o.m) }
func (t *Tab) Set(k string)       { t.m[k]++ }
func (t *Tab) Map() map[string]int { return t.m }
func (t *Tab) From(o *Tab)        { t.m = o.m }

type Box[T any] struct{ v []T }

func NewBox[T any](v ...T) *Box[T] { return &Box[T]{v} }
func (b *Box[T]) Len() int         { return len(b.v) }
func (b *Box[T]) All() []T         { return b.v }

type LTab struct {
	mu sync.Mutex
	m  map[string]int
}

func NewLTab() *LTab              { return &LTab{m: map[string]int{"a": 1}} }
func (t *LTab) Get(k string) int  { t.mu.Lock(); defer t.mu.Unlock(); return t.m[k] }

func First(l []string)               { l[0] = "x" }
func Into(dst, src []string)         { copy(dst, src) }
func FirstOf(s string, l ...string)  { l[0] = s }
func Inc(p *Item)                    { p.N++ }

var (
	mu   sync.Mutex
	kept []string // want "SAFE006"
)

func Keep(l []string)              { mu.Lock(); kept = l; mu.Unlock() }
func Touch()                       { mu.Lock(); if len(kept) > 0 { kept[0] = "y" }; mu.Unlock() }
func Id(l []string) []string       { return l }
func Tail(l []string) []string     { return l[1:] }
func Later(l []string) func()      { return func() { l[0] = "z" } }
func Go(l []string)                { go func() { l[0] = "q" }() } // want "SAFE002"
`,
		"given/given.go": `package given

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"lib"
)
` + src.String() + `
func Routes(mux *http.ServeMux) {
` + routes.String() + `}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(noFacts{t}, dir, ownership.Analyzer, "lib", "given")
}

// TestOnceMemoryThatNothingWritesLater: ordinary uses of what a Do stored, which only read it or copy it. They are not
// reported in the Do, but for a known false report: a handler that gives a part of its receiver to a function that uses
// reflection counts as one that uses the whole struct. Those in the second list are reported where the value is used, by the
// rule that a call may write what it is given (docs/RULES.md). In the last list the same values are written after the Do:
// races, which are known misses in the Do.
func TestOnceMemoryThatNothingWritesLater(t *testing.T) {
	const loadTags, loadEnv = `s.c = load()`, `s.c = &conf{env: map[string]string{"a": "b"}}`
	type use struct{ do, later string }
	clean := []use{
		// copies
		{loadTags, `l := make([]string, len(s.c.tags)); copy(l, s.c.tags); l[0] = "x"`},
		{loadTags, `l := append([]string(nil), s.c.tags...); l[0] = "x"`},
		{loadTags, `l := append([]string{"a"}, s.c.tags...); sort.Strings(l)`},
		{loadTags, `l := slices.Sorted(slices.Values(s.c.tags)); l[0] = "x"`},
		{loadEnv, `m := map[string]string{}; maps.Copy(m, s.c.env); m["x"] = "y"`},
		{loadEnv, `for _, k := range slices.Sorted(maps.Keys(s.c.env)) { println(k) }`},
		{loadEnv, `for k := range maps.Keys(s.c.env) { println(k) }`},
		{loadTags, `c := *s.c; c.name = "x"; c.tags = append([]string{"y"}, c.tags...); println(c.name)`},
		// calls
		{loadTags, `println(sort.Search(len(s.c.tags), func(i int) bool { return s.c.tags[i] >= "a" }))`},
		{loadTags, `log.Printf("%v", s.c)`},
		{loadTags, `println(s.c.getTags()[0], len(s.c.getTags()))`},
		// what the Do does with it before it is stored
		{`c := load(); c.tags = append(c.tags, "z"); s.c = c`, `println(s.c.name)`},
		{`c, err := loadE("a"); if err != nil { s.err = err; return }; c.tags = append(c.tags, "z"); s.c = c`, `println(s.c, s.err)`},
		{`c := load(); slices.Sort(c.tags); c.tags = slices.Compact(c.tags); s.c = c`, `println(s.c.name)`},
		{`c := load(); c.sub = &sub{}; c.sub.l = append(c.sub.l, "x"); s.c = c`, `println(s.c.name)`},
		{`c := load(); c.subs = append(c.subs, &sub{n: 1}); s.c = c`, `println(s.c.name)`},
		{`a, b := load(), load(); a.tags = append(a.tags, b.tags...); s.c = a`, `println(s.c.name)`},
		{`c := load(); c.by = map[string]*sub{}; for _, x := range c.subs { c.by[x.l[0]] = x }; s.c = c`, `println(s.c.name)`},
		{`c := load(); for _, f := range []func(*conf){func(c *conf) { c.name = "x" }} { f(c) }; s.c = c`, `println(s.c.name)`},
		{`m := map[string][]string{}; for _, k := range os.Args { m[k] = append(m[k], k) }; s.m = m`, `println(len(s.m["a"]))`},
		{`c := &conf{}; if json.Unmarshal([]byte("{}"), c) == nil { s.c = c }`, `println(s.c.name)`},
	}
	passed := []use{
		{loadTags, `l := slices.Concat(s.c.tags, []string{"x"}); l[0] = "y"`},
		{loadTags, `l := slices.Clone(s.c.tags); sort.Strings(l); println(len(l))`},
		{loadEnv, `m := maps.Clone(s.c.env); m["x"] = "y"`},
		{loadTags, `println(slices.ContainsFunc(s.c.tags, func(t string) bool { return t == "a" }))`},
		{loadTags, `println(slices.IndexFunc(s.c.tags, func(t string) bool { return t == "a" }))`},
		{`s.b = []byte("ab")`, `println(bytes.Count(s.b, []byte("a")))`},
		{`s.b = []byte("ab")`, `println(sha256.Sum256(s.b)[0], crc32.ChecksumIEEE(s.b))`},
		{`s.b = []byte("ab")`, `_, _ = w.Write(s.b)`},
		{loadTags, `var n named = s.c; println(n.getName())`},
		{`s.n = load()`, `println(s.n.getName())`},
		{loadTags, `println(s.f(s.c))`},
	}
	// No race, but reported in the Do as well: known false reports.
	reflected := []use{
		{loadTags, `_ = json.NewEncoder(w).Encode(s.c)`},
		{loadTags, `b, _ := json.Marshal(s.c); println(len(b))`},
		{`s.t = template.Must(template.New("").Parse("{{.}}")); s.c = load()`, `_ = s.t.Execute(w, s.c)`},
	}
	// Races that are only reported where the value is written. In the Do they are known misses.
	missed := []use{
		{loadTags, `sort.Strings(s.c.tags)`},
		{loadTags, `slices.SortFunc(s.c.tags, strings.Compare)`},
		{loadEnv, `maps.Copy(s.c.env, map[string]string{"x": "y"})`},
		{`c := load(); c.subs = append(c.subs, &sub{n: 1}); s.c = c`, `for _, x := range s.c.subs { x.n++ }`},
		{loadTags, `c := *s.c; c.tags[0] = "x"`},
		{loadTags, `copy(s.c.tags, []string{"x"})`},
		{loadTags, `l := s.c.tags; l[0] = "x"`},
		{`s.b = []byte("ab")`, `copy(s.b, "x"); println(bytes.Count(s.b, []byte("a")))`},
		{loadTags, `s.c.getTags()[0] = "x"`},
		{`c := load(); c.tags = append(c.tags, "z"); s.c = c`, `s.c.tags[0] = "x"`},
		{`c := load(); c.sub = &sub{}; s.c = c`, `s.c.sub.n++`},
		{`m := map[string][]string{"a": {"b"}}; s.m = m`, `s.m["a"][0] = "x"`},
		{`s.c = load(); s.c2 = s.c`, `s.c2.name = "x"`},
	}
	files := map[string]string{} // each program is a package of its own
	var pkgs []string
	add := func(c use, wantDo, want string) {
		name, set, global := fmt.Sprintf("used%d", len(files)), "", ""
		if strings.Contains(c.later, "setName") {
			set = ` // want "SAFE008"`
		}
		if strings.Contains(c.do, "last =") {
			global = ` // want "SAFE006"`
		}
		pkgs = append(pkgs, name)
		files[name+"/used.go"] = fmt.Sprintf(`package used

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"log"
	"maps"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"text/template"
)

var (
	_ = bytes.Count
	_ = sha256.New
	_ = json.Marshal
	_ = fmt.Sprint
	_ = crc32.ChecksumIEEE
	_ = log.Print
	_ = maps.Clone[map[int]int]
	_ = os.Exit
	_ = slices.Clip[[]int]
	_ = sort.Strings
	_ = strings.Compare
)

type sub struct {
	n int
	l []string
}

type conf struct {
	N    int
	name string
	tags []string
	env  map[string]string
	sub  *sub
	subs []*sub
	by   map[string]*sub
}

type named interface{ getName() string }

var last *conf%[1]s

func (c *conf) getTags() []string { return c.tags }
func (c *conf) getName() string   { return c.name }
func (c *conf) setName(n string)  { c.name = n }%[2]s

func load() *conf { return &conf{name: "a", tags: []string{"b", "a"}} }

func loadE(n string) (*conf, error) {
	if n == "" {
		return nil, errors.New("no name")
	}
	return load(), nil
}

type server struct {
	once  sync.Once
	c, c2 *conf
	b     []byte
	m     map[string][]string
	n     named
	t     *template.Template
	f     func(*conf) string
	err   error
}

func (s *server) serve(w http.ResponseWriter, _ *http.Request) {
	s.once.Do(func() { %[3]s })%[5]s
	%[4]s%[6]s
}

func Routes(mux *http.ServeMux) { mux.HandleFunc("/", (&server{}).serve) }
`, global, set, c.do, c.later, wantDo, want)
	}
	for _, c := range clean {
		add(c, "", "")
	}
	for _, c := range passed {
		add(c, "", ` // want "SAFE008"`)
	}
	for _, c := range reflected {
		add(c, ` // want "SAFE008"`, ` // want "SAFE008"`)
	}
	add(use{loadTags, `fmt.Fprintln(w, s.c, s.c.tags)`}, ` // want "SAFE008"`, "") // the same
	for _, c := range missed {
		add(c, " // known miss", ` // want "SAFE008"`)
	}
	// Races that are reported in the Do, since the struct counts as used whole.
	add(use{loadTags, `_ = json.Unmarshal([]byte("{\"N\":1}"), s.c)`}, ` // want "SAFE008"`, ` // want "SAFE008"`)
	add(use{loadTags, `s.c.name = "x"; fmt.Fprintln(w, s.c)`}, ` // want "SAFE008"`, ` // want "SAFE008"`)
	add(use{loadTags, `l := append(s.c.tags[:0], "x"); println(l[0])`}, "", ` // want "SAFE008"`)
	// Known miss: the literal that the iterator of another package runs.
	add(use{loadEnv, `for k := range maps.Keys(s.c.env) { delete(s.c.env, k) }`}, "", "")
	// These are only reported where the function that is called writes, or not at all.
	add(use{loadTags, `s.c.setName("x")`}, " // known miss", "")
	add(use{`c := load(); s.c = c; last = c`, `last.name = "x"`}, " // known miss", "")
	t.Parallel()
	dir, cleanup, err := analysistest.WriteFiles(files)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(noFacts{t}, dir, ownership.Analyzer, pkgs...)
}
