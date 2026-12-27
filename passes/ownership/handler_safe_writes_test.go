package ownership_test

import (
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
// such a Do.
func TestHandlerWriteInOnce(t *testing.T) {
	runHandlerFiles(t, map[string]string{
		"oncelib/oncelib.go": `package oncelib

type Page struct{ N int }

func Parse(s string) (*Page, error) { return &Page{N: len(s)}, nil }

func Fill(p *int) { *p = 1 }

var kept *int

func Keep(p *int) { *p = 1; kept = p }
`,
		"once/once.go": `package once

import (
	"net/http"
	"sync"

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

	ptrOnce *sync.Once
	y       int

	valOnce sync.Once
	x       int
}

func newS() *S { return &S{ptrOnce: new(sync.Once), y: 1} }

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

func (s *S) byPointer(w http.ResponseWriter, r *http.Request) {
	s.ptrOnce.Do(func() { s.y++ })
	println(s.y)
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
	m.HandleFunc("/pointer", newS().byPointer)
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

// TestHandlerWriteInLockedLiteral: a literal that a handler hands to a helper, which calls it only while it
// holds a mutex, writes under that mutex. It is not reported when every other access holds it too, as SAFE009
// asks of a field with a directive. A helper of another package says in its fact what it holds.
func TestHandlerWriteInLockedLiteral(t *testing.T) {
	runHandlerFiles(t, map[string]string{
		"locklib/locklib.go": `package locklib

import "sync"

func With(mu *sync.Mutex, f func()) { mu.Lock(); defer mu.Unlock(); f() }

func RWith(mu *sync.RWMutex, f func()) { mu.RLock(); defer mu.RUnlock(); f() }

type Locker struct{ mu sync.Mutex }

func (l *Locker) Do(f func()) { l.mu.Lock(); f(); l.mu.Unlock() }

func (l *Locker) After(f func()) { l.mu.Lock(); l.mu.Unlock(); f() }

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
	log  []string
	set  int //gosree:guarded_by mu
}

func newCounter() *counter { return &counter{hits: map[string]int{}, in: map[string]int{}} }

func (c *counter) locked(f func()) { c.mu.Lock(); defer c.mu.Unlock(); f() }

func (c *counter) add(k string) { c.locked(func() { c.hits[k]++; c.n++; c.log = append(c.log, k) }) }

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

func (c *counter) total(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	n := c.n + len(c.hits)
	c.mu.Unlock()
	println(n)
}

type racer struct {
	mu, mu2                sync.Mutex
	rw                     sync.RWMutex
	l                      locklib.Locker
	a, b, c, d, e, f       int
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

func reg(m *http.ServeMux) {
	m.HandleFunc("/same", newCounter().same)
	m.HandleFunc("/other", newCounter().other)
	m.HandleFunc("/place", newCounter().inPlace)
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
}
`,
	}, "locked")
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
	"sync"

	"deeplib"
)

type config struct {
	A, B *deeplib.TLS
	In   struct{ P *deeplib.TLS }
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
}

func reg(m *http.ServeMux) {
	m.HandleFunc("/clean", (&S{c: &config{}}).clean)
	m.HandleFunc("/racy", (&S{c: &config{}}).racy)
}
`,
	}, "deep")
}
