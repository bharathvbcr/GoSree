// Package mutexlib nests read locks, returns with a lock held and swaps the object that a lock is in.
// Nothing is reported.
package mutexlib

import "sync"

type S struct {
	rw   sync.RWMutex
	mu   sync.Mutex
	n    int
	next *S
}

func (s *S) Get() int { s.rw.RLock(); defer s.rw.RUnlock(); return s.n }
func (s *S) Nested() int {
	s.rw.RLock()
	x := s.Get()
	s.rw.RUnlock()
	return x
}
func (s *S) NestedDefer() int {
	s.rw.RLock()
	defer s.rw.RUnlock()
	return s.Get()
}

// lock released by returned-early helper with bool
func (s *S) tryDo() bool {
	s.mu.Lock()
	if s.n > 0 {
		return true
	}
	s.mu.Unlock()
	return false
}
func (s *S) UseTryDo() {
	if s.tryDo() {
		s.n++
		s.mu.Unlock()
	}
	s.mu.Lock()
	s.mu.Unlock()
}

// lock or fail
func (s *S) lockErr() error { s.mu.Lock(); return nil }
func (s *S) UseLockErr() error {
	if err := s.lockErr(); err != nil {
		return err
	}
	defer s.mu.Unlock()
	s.n++
	return nil
}

// package-level interface global
var gmu sync.Mutex

func ULock()   { gmu.Lock() }
func UUnlock() { gmu.Unlock() }

// cleanup list
func (s *S) Cleanups() {
	var cl []func()
	s.mu.Lock()
	cl = append(cl, s.mu.Unlock)
	for _, f := range cl {
		f()
	}
	s.mu.Lock()
	s.mu.Unlock()
}

// done in closure var used twice
func (s *S) UnlockVar(c bool) {
	s.mu.Lock()
	unlock := s.mu.Unlock
	if c {
		unlock = func() {}
		s.mu.Unlock()
	}
	unlock()
}

// lockless wait loop
func (s *S) Wait(ch chan int) {
	s.mu.Lock()
	for s.n == 0 {
		s.mu.Unlock()
		<-ch
		s.mu.Lock()
	}
	s.mu.Unlock()
}

// pointer reload under field swap
type P struct{ cur *S }

func (p *P) Rotate() {
	p.cur.mu.Lock()
	old := p.cur
	p.cur = &S{}
	p.cur.mu.Lock()
	old.mu.Unlock()
	p.cur.mu.Unlock()
}

// The mutex passes back and forth: each round, Next unlocks what Rounds has locked.
type turn struct {
	mu sync.Mutex
	ch chan int
}

func (t *turn) Rounds() {
	t.mu.Lock()
	for {
		<-t.ch
		t.mu.Lock()
	}
}

func (t *turn) Next() { t.mu.Unlock(); t.ch <- 1 }

// Range-over-func bodies, deferred helpers and a recover that unlocks.
type box struct {
	mu sync.Mutex
	n  int
}

func (b *box) Each(seq func(func(int) bool)) {
	b.mu.Lock()
	for v := range seq {
		b.mu.Unlock()
		b.n = v
		b.mu.Lock()
	}
	b.mu.Unlock()
}

func (b *box) release() { b.mu.Unlock() }

func (b *box) Do(f func()) {
	b.mu.Lock()
	defer b.release()
	f()
}

func (b *box) Loop(xs []*box) {
	for _, x := range xs {
		x.mu.Lock()
		if x.n > 0 {
			x.mu.Unlock()
			continue
		}
		x.n++
		x.mu.Unlock()
	}
}

func (b *box) Switch(k int) {
	b.mu.Lock()
	switch k {
	case 0:
		b.mu.Unlock()
		return
	case 1:
		b.mu.Unlock()
		b.mu.Lock()
	}
	b.mu.Unlock()
}
