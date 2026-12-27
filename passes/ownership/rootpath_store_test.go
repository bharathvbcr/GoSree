package ownership_test

import (
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

func analyseStores(t *testing.T, name, src string) {
	t.Helper()
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		name + "/" + name + ".go": src,
		name + "/dep/dep.go": `package dep

type Loop struct{ N int }

type Pair struct{ Shared, Fresh *Loop }

func NewPair(l *Loop) *Pair { return &Pair{Shared: l, Fresh: &Loop{}} }
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, name)
}

// TestHandlerWriteStoredThroughCalls: shared memory gets into the request's own objects through the
// result of a constructor, through a parameter of a method, and through a variable a closure captures.
// Beside each stands a write to what the request put there itself.
func TestHandlerWriteStoredThroughCalls(t *testing.T) {
	t.Parallel()
	analyseStores(t, "putin", `package putin

import (
	"net/http"
	"sync"

	"putin/dep"
)

type loop struct {
	n    int
	tags []string
}

type srv struct {
	l  *loop
	d  *dep.Loop
	m  map[string]*loop
	mu sync.Mutex
	//gosree:guarded_by mu
	g map[string]*loop
}

type req struct {
	l, own *loop
	by     map[string]*loop
	next   *req
}

func newReq() *req                     { return &req{by: map[string]*loop{}, own: &loop{}} }
func (r *req) init(s *srv)             { r.l = s.l; r.own = &loop{}; r.by = map[string]*loop{} }
func (r *req) put(l *loop)             { r.by["x"] = l }
func put(m map[string]*loop, l *loop)  { m["x"] = l }
func with(r *req, l *loop) *req        { r.l = l; return r }
func (l *loop) clone() *loop           { d := *l; return &d }
func bump(l *loop)                     { l.n++ }

func (s *srv) racy(http.ResponseWriter, *http.Request) {
	r := newReq()
	r.l = s.l
	r.l.n++ // want "receiver is written here by a handler"
	r.by["a"] = s.l
	r.by["a"].n++ // want "receiver is written here by a handler"

	r2 := &req{}
	r2.init(s)
	r2.l.n++ // want "receiver is written here by a handler"
	r2.put(s.l)
	r2.by["x"].n++ // want "receiver is written here by a handler"
	m := map[string]*loop{}
	put(m, s.l)
	m["x"].n++ // want "receiver is written here by a handler"
	with(&req{}, s.l).l.n++ // want "receiver is written here by a handler"
	r3 := &req{next: &req{}}
	r3.next.l = s.l
	r3.next.l.n++ // want "receiver is written here by a handler"

	c := s.l.clone()
	c.tags[0] = "a" // want "receiver is written here by a handler"

	var p *loop
	set := func(l *loop) { p = l }
	set(s.l)
	p.n++ // want "receiver is written here by a handler"
	get := func() *loop { return s.l }
	get().n++ // want "receiver is written here by a handler"
	for _, l := range s.m {
		l.n++ // want "receiver is written here by a handler"
	}
	type box struct{ l *loop }
	boxes := [1]box{{s.l}}
	copied := boxes
	copied[0].l.n++ // want "receiver is written here by a handler"
}

func (s *srv) clean(http.ResponseWriter, *http.Request) {
	r := newReq()
	r.l = s.l
	r.own.n++
	r.by["a"] = &loop{}
	r.by["a"].n++
	r2 := &req{}
	r2.init(s)
	r2.own.n++
	r2.put(&loop{})
	r2.by["x"].n++

	c := s.l.clone()
	c.n++
	c.tags = append([]string(nil), c.tags...)
	c.tags[0] = "a"

	head := &req{l: s.l, own: &loop{}}
	for range 3 {
		head = &req{next: head, l: s.l, own: &loop{}}
	}
	for h := head; h != nil; h = h.next {
		h.own.n++
		h.by = nil
	}
	dep.NewPair(s.d).Fresh.N++

	s.mu.Lock()
	var all []*loop
	for _, l := range s.g {
		l.n++
		bump(l)
		all = append(all, l)
	}
	for _, l := range all {
		l.n++
		bump(l)
	}
	s.mu.Unlock()
}

func register(s *srv) {
	http.HandleFunc("/r", s.racy)  // want "SAFE002"
	http.HandleFunc("/c", s.clean) // want "SAFE002" "SAFE003"
}
`)
}

// TestLocksetCopyMadeUnderLock: a copy of a guarded container made under the lock is the usual way to
// use its objects after the Unlock. Making it and reading them is not reported; a write to one is,
// unless the object has a mutex of its own.
func TestLocksetCopyMadeUnderLock(t *testing.T) {
	t.Parallel()
	analyseStores(t, "copyout", `package copyout

import "sync"

type job struct {
	id string
	n  int
}

type conn struct {
	mu sync.Mutex
	n  int
}

type S struct {
	mu sync.Mutex
	//gosree:guarded_by mu
	jobs map[string]*job
	//gosree:guarded_by mu
	conns map[string]*conn
}

func (s *S) late() {
	s.mu.Lock()
	var snap []*job
	for _, j := range s.jobs {
		snap = append(snap, j)
	}
	byID := map[string]*job{}
	for id, j := range s.jobs {
		byID[id] = j
	}
	s.mu.Unlock()
	for _, j := range snap {
		println(j.id)
		j.n++ // want "field jobs is guarded by mu but is written here without holding it"
	}
	byID["a"].n = 1 // want "field jobs is guarded by mu but is written here without holding it"
	snap[0] = nil
	delete(byID, "a")
}

func (s *S) ownLock() {
	s.mu.Lock()
	var snap []*conn
	for _, c := range s.conns {
		snap = append(snap, c)
	}
	s.mu.Unlock()
	for _, c := range snap {
		c.mu.Lock()
		c.n++
		c.mu.Unlock()
	}
}

func (s *S) find(id string) *job {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.jobs {
		if j.id == id {
			return j
		}
	}
	return nil
}
`)
}

// TestSelfRecursiveSummary: what a function does with its parameters when it calls itself with them in
// another order takes several rounds to find. A function was not summarised again when only its own
// summary changed, so what it did after the first call to itself was missing.
func TestSelfRecursiveSummary(t *testing.T) {
	t.Parallel()
	analyseStores(t, "selfrec", `package selfrec

type T struct{ n int }

func give(a, b, c *T, n int) {
	if n > 0 {
		give(b, c, a, n-1) // want "SAFE002" "SAFE002" "SAFE002"
		return
	}
	go func() { a.n = 1 }() // want "SAFE002"
}

func useGive() {
	x, y, z := &T{}, &T{}, &T{}
	give(x, y, z, 2)
	z.n++ // want "SAFE003"
	y.n++ // want "SAFE003"
	x.n++ // want "SAFE003"
}

func pick(a, b *T, n int) *T {
	if n > 0 {
		return pick(b, a, n-1)
	}
	return a
}

func usePick() {
	x, y := &T{}, &T{}
	p := pick(x, y, 1)
	go func() { p.n = 1 }()
	y.n++ // want "SAFE003"
	x.n++ // want "SAFE003"
}
`)
}
