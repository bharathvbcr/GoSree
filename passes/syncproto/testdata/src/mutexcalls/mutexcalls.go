// Package mutexcalls has locks behind helpers, goroutines, generics and interfaces, and the uses of a
// sync.WaitGroup that hide an Add.
package mutexcalls

import (
	"sync"
	"time"
)

type S struct {
	mu sync.Mutex
	rw sync.RWMutex
	n  int
}

func (s *S) lock()   { s.mu.Lock() }
func (s *S) unlock() { s.mu.Unlock() }
func (s *S) incr()   { s.mu.Lock(); defer s.mu.Unlock(); s.n++ }
func (s *S) incr2()  { s.lock(); defer s.unlock(); s.n++ }

// Deadlocks. D6 has a goroutine that unlocks S.mu for whoever locked it, so for all but D7, which locks
// S.rw, a second Lock may just be waiting for it.
func D1(s *S) { go s.incr(); s.mu.Lock(); s.mu.Lock(); s.mu.Unlock() }  // want D1:"syncproto"
func D2(s *S) { go s.incr2(); s.mu.Lock(); s.mu.Lock(); s.mu.Unlock() } // want D2:"syncproto"
func D3(s *S) { go func() { s.lock(); s.n++; s.unlock() }(); s.mu.Lock(); s.mu.Lock(); s.mu.Unlock() }
func D4(s *S, c bool) {
	go func() {
		if c {
			s.mu.Lock()
		} else {
			s.mu.Lock()
		}
		s.n++
		s.mu.Unlock()
	}()
	s.mu.Lock()
	s.mu.Lock()
	s.mu.Unlock()
}
func D5(s *S) {
	go func() {
		for {
			if !s.mu.TryLock() {
				time.Sleep(1)
				continue
			}
			s.n++
			s.mu.Unlock()
		}
	}()
	s.mu.Lock()
	s.mu.Lock()
	s.mu.Unlock()
}
func D6(s *S) { s.mu.Lock(); s.mu.Lock(); s.mu.Unlock(); go func() { s.mu.Unlock() }() }
func D7(s *S) {
	s.rw.RLock()
	go func() { s.rw.RLock(); defer s.rw.RUnlock(); s.n++ }()
	s.rw.Lock() // want "SYNC004:"
	s.rw.Unlock()
}
func D8(s *S) { s.incr(); s.mu.Lock(); s.incr(); s.mu.Unlock() }

// WaitGroup
func add1(wg *sync.WaitGroup) { add2(wg) }
func add2(wg *sync.WaitGroup) { add3(wg) }
func add3(wg *sync.WaitGroup) { add4(wg) }
func add4(wg *sync.WaitGroup) { add5(wg) }
func add5(wg *sync.WaitGroup) { wg.Add(1) }
func WDeep()                  { var wg sync.WaitGroup; add1(&wg); go func() { wg.Done() }(); wg.Wait() }
func WBound()                 { var wg sync.WaitGroup; a := wg.Add; a(1); go wg.Done(); wg.Wait() }
func WDeferAdd()              { var wg sync.WaitGroup; func() { defer wg.Add(1) }(); wg.Done(); wg.Wait() }
func spawn(wg *sync.WaitGroup, d int) {
	if d == 0 {
		return
	}
	wg.Add(1)
	go func() { defer wg.Done(); spawn(wg, d-1) }()
}
func WRec() { var wg sync.WaitGroup; spawn(&wg, 3); wg.Wait() }
func WNeg(k int) {
	var wg sync.WaitGroup
	wg.Add(k)
	for range k {
		wg.Add(-1)
	}
	wg.Wait()
}
func WGo() { var wg sync.WaitGroup; wg.Go(func() {}); wg.Wait() }
func wInt(wg interface {
	Add(int)
	Done()
}) {
	wg.Add(1)
	go wg.Done()
}
func WInt() { var wg sync.WaitGroup; wInt(&wg); wg.Wait() }
func WDead() {
	var wg sync.WaitGroup
	if false {
		wg.Done() // want "SYNC003:"
	}
	wg.Wait()
}
func genAdd[T interface{ Add(int) }](t T) { t.Add(1) }
func WGen()                               { var wg sync.WaitGroup; genAdd(&wg); wg.Done(); wg.Wait() }

type wgs struct{ wg sync.WaitGroup }

func WField()  { var w wgs; w.wg.Done() }
func WStruct() { var a [2]sync.WaitGroup; a[0].Add(1); a[0].Done() }

// generics
type G[T any] struct {
	mu sync.Mutex
	m  map[string]T
}

func (g *G[T]) lock()             { g.mu.Lock() }
func (g *G[T]) unlock()           { g.mu.Unlock() }
func (g *G[T]) Put(k string, v T) { g.lock(); defer g.unlock(); g.m[k] = v }

// interface
type evictor interface{ evictLocked() }
type C struct {
	mu sync.Mutex
	e  evictor
}

func (c *C) evictLocked() { c.mu.Unlock(); time.Sleep(1); c.mu.Lock() }
func (c *C) Run()         { c.mu.Lock(); defer c.mu.Unlock(); c.e.evictLocked() }

var fns = map[string]func(*C){"a": func(c *C) { c.mu.Unlock(); c.mu.Lock() }}

func (c *C) Run2() { c.mu.Lock(); fns["a"](c); c.mu.Unlock() }
func (c *C) LockAll() (release func()) {
	c.mu.Lock()
	var o sync.Once
	return func() { o.Do(c.mu.Unlock) }
}

type tx struct{ c *C }

func (c *C) Begin() *tx { c.mu.Lock(); return &tx{c} }
func (t *tx) Commit()   { t.c.mu.Unlock() }
func UseTx(c *C)        { t := c.Begin(); t.Commit(); c.mu.Lock(); c.mu.Unlock() }

type emb struct {
	sync.Mutex
	n int
}

func UseEmb(e *emb)  { e.Lock(); defer e.Unlock(); e.n++ }
func UseEmbD(e *emb) { e.Lock(); e.Lock(); e.n++ } // another package may unlock it
