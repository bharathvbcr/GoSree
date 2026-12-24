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

// Known misses, pinned so that closing them is a decision and not an accident. #131 proposed these
// cases with the diagnostics named below; the guarded-store check this branch carries (#132)
// reports none of them, and neither does main before it. Sources verbatim from #131 (ffbc497).
func TestGuardedSlotWrappersAreAKnownMiss(t *testing.T) {
	t.Run("multi-hop wrapper SaveJob -> Put -> putLocked", func(t *testing.T) {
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
		if got := advDiagLines(t, src, ""); len(got) != 0 {
			t.Fatalf("the miss is closed (good): #131 expects only 1 SAFE003 at line 30; move this case to TestGuardedSlotDirectPublish and update tests/stress/FINDINGS.md. Got %v", got)
		}
	})

	t.Run("interface-dispatched setter", func(t *testing.T) {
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
		if got := advDiagLines(t, src, ""); len(got) != 0 {
			t.Fatalf("the miss is closed (good): #131 expects only 1 SAFE003 at line 26; move this case to TestGuardedSlotDirectPublish and update tests/stress/FINDINGS.md. Got %v", got)
		}
	})
}

func TestGuardedCallbackClosuresAreAKnownMiss(t *testing.T) {
	t.Run("guarded callback field, map, and slice closures writing captured locals", func(t *testing.T) {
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
		if got := advDiagLines(t, src, "SAFE008"); len(got) != 0 {
			t.Fatalf("the miss is closed (good): #131 expects 3 SAFE008 findings (field, slice, map); move this case to a reported test and update tests/stress/FINDINGS.md. Got %v", got)
		}
	})
}

// The init-closure group from #131: its clean case, and an init-published closure in an unexported
// global that nothing reads. #131 expected SAFE008 there; that expectation is rejected, because a
// hook nothing calls cannot be run concurrently, so the case is carried as clean.
func TestGlobalAndGuardedCallbackSinksClean(t *testing.T) {
	t.Run("init-published closure in an unexported global nothing reads is clean", func(t *testing.T) {
		src := `package p

var hook func()

func init() {
	n := 0
	hook = func() { n++ }
}
`
		if got := advDiagLines(t, src, ""); len(got) != 0 {
			t.Fatalf("expected 0 diagnostics for a hook nothing calls, got: %v", got)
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
