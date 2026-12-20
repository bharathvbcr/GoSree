package ownership_test

import (
	"strings"
	"testing"
)

func TestGuardedSlotDirectPublish(t *testing.T) {
	t.Run("direct guarded map store and post-unlock write", func(t *testing.T) {
		src := `package p

import "sync"

type Job struct{ ID int }

var mu sync.Mutex
var reg = map[string]*Job{} //gosree:guarded_by mu

func bad() {
	j := &Job{}
	mu.Lock()
	reg["a"] = j
	mu.Unlock()
	j.ID = 1
}
`
		got := advDiagLines(t, src, "SAFE003")
		if len(got) != 1 || !strings.HasPrefix(got[0], "15:") {
			t.Fatalf("expected 1 SAFE003 at line 15, got: %v", got)
		}
	})

	t.Run("direct guarded field store and post-unlock write", func(t *testing.T) {
		src := `package p

import "sync"

type Job struct{ ID int }

type Hub struct {
	mu  sync.Mutex
	cur *Job //gosree:guarded_by mu
}

func bad(h *Hub) {
	j := &Job{}
	h.mu.Lock()
	h.cur = j
	h.mu.Unlock()
	j.ID = 1
}
`
		got := advDiagLines(t, src, "SAFE003")
		if len(got) != 1 || !strings.HasPrefix(got[0], "17:") {
			t.Fatalf("expected 1 SAFE003 at line 17, got: %v", got)
		}
	})

	t.Run("lock-held writes remain valid", func(t *testing.T) {
		src := `package p

import "sync"

type Job struct{ ID int }

var mu sync.Mutex
var reg = map[string]*Job{} //gosree:guarded_by mu

type Hub struct {
	mu  sync.Mutex
	a   *Job //gosree:guarded_by mu
	b   *Job //gosree:guarded_by mu
}

func safeMap() {
	j := &Job{}
	mu.Lock()
	reg["a"] = j
	j.ID = 1
	mu.Unlock()
}

func safeField(h *Hub) {
	j := &Job{}
	h.mu.Lock()
	h.a = j
	j.ID = 1
	h.b = h.a
	h.mu.Unlock()
}

func safeConstructor() *Hub {
	j := &Job{}
	h := &Hub{a: j}
	j.ID = 1
	return h
}
`
		if got := advDiagLines(t, src, ""); len(got) != 0 {
			t.Fatalf("expected 0 diagnostics for safe lock-held writes/moves/constructors, got: %v", got)
		}
	})

	t.Run("lock-held write then post-unlock write reports only post-unlock", func(t *testing.T) {
		src := `package p

import "sync"

type Job struct{ ID int }

var mu sync.Mutex
var reg = map[string]*Job{} //gosree:guarded_by mu

func mixed() {
	j := &Job{}
	mu.Lock()
	reg["a"] = j
	j.ID = 1
	mu.Unlock()
	j.ID = 2
}
`
		got := advDiagLines(t, src, "")
		if len(got) != 1 || !strings.HasPrefix(got[0], "16:") || !strings.Contains(got[0], "SAFE003") {
			t.Fatalf("expected 1 SAFE003 at line 16 only, got: %v", got)
		}
	})
}

func TestGuardedSlotMultiHopWrappers(t *testing.T) {
	t.Run("multi-hop wrapper propagates publication to caller without setter noise", func(t *testing.T) {
		src := `package p

import "sync"

type Job struct{ ID int }

type Registry struct {
	mu sync.Mutex
	m  map[string]*Job //gosree:guarded_by mu
}

//gosree:holds mu
func (r *Registry) putLocked(k string, j *Job) {
	r.m[k] = j
}

func (r *Registry) Put(k string, j *Job) {
	r.mu.Lock()
	r.putLocked(k, j)
	r.mu.Unlock()
}

func SaveJob(r *Registry, j *Job) {
	r.Put("k", j)
}

func badCaller(r *Registry) {
	j := &Job{}
	SaveJob(r, j)
	j.ID = 1
}

func safeCaller(r *Registry, j *Job) {
	SaveJob(r, j)
}

func safeHeldCaller(r *Registry) {
	j := &Job{}
	r.mu.Lock()
	r.putLocked("k", j)
	j.ID = 1
	r.mu.Unlock()
}
`
		got := advDiagLines(t, src, "")
		if len(got) != 1 || !strings.HasPrefix(got[0], "30:") || !strings.Contains(got[0], "SAFE003") {
			t.Fatalf("expected only 1 SAFE003 at line 30, got: %v", got)
		}
	})

	t.Run("interface-dispatched setter catches concrete post-call mutation and avoids SAFE002/TransferCut noise", func(t *testing.T) {
		src := `package p

import "sync"

type Job struct{ ID int }

type Setter interface {
	Set(j *Job)
}

type Box struct {
	mu  sync.Mutex
	cur *Job //gosree:guarded_by mu
}

func (b *Box) Set(j *Job) {
	b.mu.Lock()
	b.cur = j
	b.mu.Unlock()
}

func badConcrete() {
	var s Setter = &Box{}
	j := &Job{}
	s.Set(j)
	j.ID = 1
}

func safeOpenInterface(s Setter, j *Job) {
	s.Set(j)
}
`
		got := advDiagLines(t, src, "")
		if len(got) != 1 || !strings.HasPrefix(got[0], "26:") || !strings.Contains(got[0], "SAFE003") {
			t.Fatalf("expected only 1 SAFE003 at line 26 (no SAFE002 or TransferCut), got: %v", got)
		}
	})
}

func TestGlobalAndGuardedCallbackSinks(t *testing.T) {
	t.Run("init-published global closure writing captured local triggers SAFE008", func(t *testing.T) {
		src := `package p

var hook func()

func init() {
	n := 0
	hook = func() { n++ }
}
`
		got := advDiagLines(t, src, "SAFE008")
		if len(got) != 1 || !strings.HasPrefix(got[0], "7:") {
			t.Fatalf("expected 1 SAFE008 at line 7, got: %v", got)
		}
	})

	t.Run("guarded callback field, map, and slice closures writing captured locals trigger SAFE008", func(t *testing.T) {
		src := `package p

import "sync"

type Bus struct {
	mu  sync.Mutex
	cb  func()            //gosree:guarded_by mu
	cbs []func()          //gosree:guarded_by mu
	m   map[string]func() //gosree:guarded_by mu
}

func register(b *Bus) {
	a, c, d := 0, 0, 0
	b.mu.Lock()
	b.cb = func() { a++ }
	b.cbs = append(b.cbs, func() { c++ })
	b.m["k"] = func() { d++ }
	b.mu.Unlock()
}
`
		got := advDiagLines(t, src, "SAFE008")
		if len(got) != 3 {
			t.Fatalf("expected 3 SAFE008 findings (field, slice, map), got %d: %v", len(got), got)
		}
	})

	t.Run("read-only and guarded init closures are clean", func(t *testing.T) {
		src := `package p

import "sync"

var readHook func() int
var guardedHook func()

func init() {
	n := 42
	readHook = func() int { return n }

	var mu sync.Mutex
	var c int //gosree:guarded_by mu
	guardedHook = func() {
		mu.Lock()
		c++
		mu.Unlock()
	}
}
`
		if got := advDiagLines(t, src, ""); len(got) != 0 {
			t.Fatalf("expected 0 diagnostics for read-only and guarded init closures, got: %v", got)
		}
	})
}
