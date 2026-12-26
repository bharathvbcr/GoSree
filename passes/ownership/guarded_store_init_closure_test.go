package ownership_test

import (
	"strings"
	"testing"
)

func TestGuardedStoreTransfers(t *testing.T) {
	t.Run("guarded global map write after unlock reports SAFE003", func(t *testing.T) {
		t.Parallel()
		src := `package p

import "sync"

type Job struct{ ID int }

var regMu sync.Mutex
var registry = map[string]*Job{} //gosree:guarded_by regMu

func register() {
	j := &Job{}
	regMu.Lock()
	registry["a"] = j
	regMu.Unlock()
	j.ID = 1
}
`
		got := advDiagLines(t, src, "SAFE003")
		if len(got) == 0 {
			t.Fatalf("expected SAFE003 on post-Unlock write to j, got none")
		}
		if bad := advDiagLines(t, src, "SAFE002"); len(bad) != 0 {
			t.Errorf("unexpected SAFE002: %s", strings.Join(bad, "; "))
		}
		if bad := advDiagLines(t, src, "SAFE004"); len(bad) != 0 {
			t.Errorf("unexpected SAFE004: %s", strings.Join(bad, "; "))
		}
	})

	t.Run("guarded struct field write after unlock reports SAFE003", func(t *testing.T) {
		src := `package p

import "sync"

type Job struct{ ID int }

type Hub struct {
	mu  sync.Mutex
	cur *Job //gosree:guarded_by mu
}

func hubPublish(h *Hub) {
	j := &Job{}
	h.mu.Lock()
	h.cur = j
	h.mu.Unlock()
	j.ID = 1
}
`
		got := advDiagLines(t, src, "SAFE003")
		if len(got) == 0 {
			t.Fatalf("expected SAFE003 on post-Unlock write to j, got none")
		}
		if bad := advDiagLines(t, src, "SAFE002"); len(bad) != 0 {
			t.Errorf("unexpected SAFE002: %s", strings.Join(bad, "; "))
		}
		if bad := advDiagLines(t, src, "SAFE004"); len(bad) != 0 {
			t.Errorf("unexpected SAFE004: %s", strings.Join(bad, "; "))
		}
	})

	t.Run("write while still holding guard mutex is clean, later write after unlock reports SAFE003", func(t *testing.T) {
		src := `package p

import "sync"

type Job struct{ ID int }

var regMu sync.Mutex
var registry = map[string]*Job{} //gosree:guarded_by regMu

func registerThenMutate() {
	j := &Job{}
	regMu.Lock()
	registry["a"] = j
	j.ID = 1
	regMu.Unlock()
	j.ID = 2
}
`
		got := advDiagLines(t, src, "SAFE003")
		if len(got) != 1 || !strings.HasPrefix(got[0], "16:") {
			t.Fatalf("expected exactly one SAFE003 on line 16 (after Unlock), got: %v", got)
		}
	})

	t.Run("post-store write while holding mutex is clean", func(t *testing.T) {
		src := `package p

import "sync"

type Job struct{ ID int }

var regMu sync.Mutex
var registry = map[string]*Job{} //gosree:guarded_by regMu

type Hub struct {
	mu  sync.Mutex
	cur *Job //gosree:guarded_by mu
}

func registerUnderLock() {
	j := &Job{}
	regMu.Lock()
	registry["a"] = j
	j.ID = 1
	regMu.Unlock()
}

func hubPublishUnderLock(h *Hub) {
	j := &Job{}
	h.mu.Lock()
	h.cur = j
	j.ID = 1
	h.mu.Unlock()
}

func relockAndMutate(h *Hub) {
	j := &Job{}
	h.mu.Lock()
	h.cur = j
	h.mu.Unlock()

	h.mu.Lock()
	j.ID = 2
	h.mu.Unlock()
}
`
		if got := advDiagLines(t, src, ""); len(got) != 0 {
			t.Errorf("expected zero diagnostics for lock-held writes, got: %s", strings.Join(got, "; "))
		}
	})

	t.Run("same-mutex move, constructor init, and unowned setter are clean", func(t *testing.T) {
		src := `package p

import "sync"

type Job struct{ ID int }

type Hub struct {
	mu   sync.Mutex
	cur  *Job //gosree:guarded_by mu
	prev *Job //gosree:guarded_by mu
}

func NewHub(j *Job) *Hub {
	h := &Hub{cur: j}
	h.prev = j
	return h
}

func NewHubFresh() *Hub {
	h := &Hub{}
	j := &Job{}
	h.cur = j
	j.ID = 1
	return h
}

func (h *Hub) Swap() {
	h.mu.Lock()
	h.prev = h.cur
	h.mu.Unlock()
}

func (h *Hub) Set(j *Job) {
	h.mu.Lock()
	h.cur = j
	h.mu.Unlock()
}
`
		if got := advDiagLines(t, src, ""); len(got) != 0 {
			t.Errorf("expected zero diagnostics for same-mutex move, constructor init, and setter, got: %s", strings.Join(got, "; "))
		}
	})

	t.Run("SAFE009 checkLeaves still catches values read out of guarded memory", func(t *testing.T) {
		src := `package p

import "sync"

type Job struct{ ID int }

type Hub struct {
	mu  sync.Mutex
	cur *Job //gosree:guarded_by mu
}

func (h *Hub) Leak() *Job {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cur
}
`
		if got := advDiagLines(t, src, "SAFE009"); len(got) == 0 {
			t.Fatalf("expected SAFE009 when returning guarded pointer, got none")
		}
	})
}

func TestInitClosureChecks(t *testing.T) {
	t.Run("init-assigned closure mutating captured local called concurrently reports SAFE008", func(t *testing.T) {
		src := `package p

var hook func()

func init() {
	n := 0
	hook = func() { n++ }
}

func callHooks() {
	go func() { hook() }()
	go func() { hook() }()
}
`
		got := advDiagLines(t, src, "SAFE008")
		if len(got) == 0 {
			t.Fatalf("expected SAFE008 on racy init-assigned closure, got none")
		}
		if bad := advDiagLines(t, src, "SAFE006"); len(bad) != 0 {
			t.Errorf("unexpected SAFE006 on init-only global: %s", strings.Join(bad, "; "))
		}
	})

	t.Run("exported init-assigned closure mutating captured local reports SAFE008", func(t *testing.T) {
		src := `package p

var Hook func()

func init() {
	n := 0
	Hook = func() { n++ }
}
`
		got := advDiagLines(t, src, "SAFE008")
		if len(got) == 0 {
			t.Fatalf("expected SAFE008 on exported init-assigned closure with mutable capture, got none")
		}
	})

	t.Run("package var initializer closure mutating captured local reports SAFE008", func(t *testing.T) {
		src := `package p

var Hook = makeCounter()

func makeCounter() func() {
	n := 0
	return func() { n++ }
}
`
		got := advDiagLines(t, src, "SAFE008")
		if len(got) == 0 {
			t.Fatalf("expected SAFE008 on package var initializer closure, got none")
		}
	})

	t.Run("read-only and synchronized init closures are clean", func(t *testing.T) {
		src := `package p

import "sync/atomic"

var ReadHook func() int
var AtomicHook func() int64

func init() {
	base := 42
	ReadHook = func() int { return base }

	var counter atomic.Int64
	AtomicHook = func() int64 { return counter.Add(1) }
}

func callBoth() {
	go func() { _ = ReadHook() }()
	go func() { _ = AtomicHook() }()
}
`
		if got := advDiagLines(t, src, ""); len(got) != 0 {
			t.Errorf("expected zero diagnostics for read-only and atomic init closures, got: %s", strings.Join(got, "; "))
		}
	})

	t.Run("init-assigned closure in main called only synchronously is clean", func(t *testing.T) {
		src := `package main

var hook func()

func init() {
	n := 0
	hook = func() { n++ }
}

func main() {
	hook()
}
`
		if got := advDiagLines(t, src, ""); len(got) != 0 {
			t.Errorf("expected zero diagnostics for single-goroutine main init closure, got: %s", strings.Join(got, "; "))
		}
	})
}
