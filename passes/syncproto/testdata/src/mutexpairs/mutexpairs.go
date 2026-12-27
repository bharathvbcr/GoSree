// Package mutexpairs locks and unlocks in different places, or in ways that depend on a condition. All of
// it is right or not known to be wrong: nothing is reported.
package mutexpairs

import (
	"sync"
	"time"
)

type S struct {
	mu   sync.Mutex
	rw   sync.RWMutex
	n    int
	cond *sync.Cond
	next *S
	kids []*S
}

// exported wrappers, no in-package caller
func (s *S) Lock()   { s.mu.Lock() }
func (s *S) Unlock() { s.mu.Unlock() }

// handing out an unlock func
func (s *S) Acquire() func()  { s.rw.Lock(); return s.rw.Unlock }
func (s *S) Acquire2() func() { s.rw.Lock(); return func() { s.rw.Unlock() } }

func UseAcquire(s *S) {
	u := s.Acquire()
	s.n++
	u()
	s.rw.Lock()
	s.rw.Unlock()
}
func UseAcquire2(s *S) {
	u := s.Acquire2()
	s.n++
	u()
	s.rw.Lock()
	s.rw.Unlock()
}
func BoundUnlock(s *S) {
	s.mu.Lock()
	u := s.mu.Unlock
	u()
	s.mu.Lock()
	s.mu.Unlock()
}
func CondL() {
	var mu sync.Mutex
	c := sync.NewCond(&mu)
	c.L.Lock()
	c.Wait()
	mu.Unlock()
}
func CondL2() {
	var mu sync.Mutex
	c := sync.NewCond(&mu)
	mu.Lock()
	c.Wait()
	c.L.Unlock()
	mu.Lock()
	mu.Unlock()
}
func Locker(mu *sync.Mutex) {
	var l sync.Locker = mu
	l.Lock()
	mu.Unlock()
}
func Once(s *S, once *sync.Once) {
	s.mu.Lock()
	once.Do(func() { s.mu.Unlock() })
	s.mu.Lock()
	s.mu.Unlock()
}
func Once2(s *S) {
	s.mu.Lock()
	var once sync.Once
	unlock := func() { once.Do(s.mu.Unlock) }
	defer unlock()
	if s.n > 0 {
		unlock()
		s.mu.Lock()
		s.n = 0
		s.mu.Unlock()
	}
}
func AfterFunc(s *S) {
	s.mu.Lock()
	time.AfterFunc(time.Second, s.mu.Unlock)
	s.mu.Lock()
	s.mu.Unlock()
}
func AfterFunc2(s *S) {
	s.mu.Lock()
	time.AfterFunc(time.Second, func() { s.mu.Unlock() })
	s.mu.Lock()
	s.mu.Unlock()
}
func Chain(s *S) {
	s.mu.Lock()
	for s.next != nil {
		n := s.next
		n.mu.Lock()
		s.mu.Unlock()
		s = n
	}
	s.mu.Unlock()
}
func Chain2(s *S) {
	s.next.mu.Lock()
	s.next.next.mu.Lock()
	s.next.mu.Unlock()
	s.next = s.next.next
	s.next.mu.Unlock()
}
func All(s *S) {
	for _, k := range s.kids {
		k.mu.Lock()
	}
	for _, k := range s.kids {
		k.mu.Unlock()
	}
}
func All2(s *S) {
	for i := range s.kids {
		s.kids[i].mu.Lock()
		defer s.kids[i].mu.Unlock()
	}
}

type Arr struct {
	sh [8]struct {
		mu sync.Mutex
		n  int
	}
}

func (a *Arr) Two(i, j int) {
	a.sh[i].mu.Lock()
	a.sh[j].mu.Lock()
	a.sh[i].n++
	a.sh[j].mu.Unlock()
	a.sh[i].mu.Unlock()
}
func (a *Arr) Two01() {
	a.sh[0].mu.Lock()
	a.sh[1].mu.Lock()
	a.sh[1].mu.Unlock()
	a.sh[0].mu.Unlock()
}
func Slices(m []sync.Mutex) {
	m[0].Lock()
	m[1].Lock()
	m[1].Unlock()
	m[0].Unlock()
}
func CondLock(s *S, need bool) {
	if need {
		s.mu.Lock()
	}
	s.n++
	if need {
		s.mu.Unlock()
	}
}
func CondLock2(s *S, need bool) {
	if need {
		s.mu.Lock()
		defer s.mu.Unlock()
	}
	s.n++
}
func Try(s *S) bool {
	ok := s.mu.TryLock()
	if ok {
		defer s.mu.Unlock()
	}
	return ok
}
func TryHelper(s *S) bool { return s.mu.TryLock() }
func UseTry(s *S) {
	if TryHelper(s) {
		s.n++
		s.mu.Unlock()
	}
}
func TryLoop(s *S) {
	for !s.mu.TryLock() {
	}
	s.n++
	s.mu.Unlock()
}
func Upgrade(s *S) {
	s.rw.RLock()
	if s.n == 0 {
		s.rw.RUnlock()
		s.rw.Lock()
		s.n = 1
		s.rw.Unlock()
		s.rw.RLock()
	}
	defer s.rw.RUnlock()
	_ = s.n
}
func DeferUnlockRelock(s *S) {
	s.mu.Lock()
	defer s.mu.Unlock()
	func() { s.mu.Unlock(); defer s.mu.Lock(); time.Sleep(1) }()
	s.n++
}
func RunUnlocked(s *S, f func()) { s.mu.Unlock(); defer s.mu.Lock(); f() }
func (s *S) callLocked(f func()) { s.mu.Lock(); f(); s.mu.Unlock() }
func (s *S) W()                  { s.callLocked(func() { s.mu.Unlock(); s.n++; s.mu.Lock() }) }
func WgGo(s *S) {
	var wg sync.WaitGroup
	s.mu.Lock()
	wg.Go(func() { s.n++; s.mu.Unlock() })
	s.mu.Lock()
	s.mu.Unlock()
	wg.Wait()
}
func starter(f func()) { go f() }
func Starter(s *S) {
	s.mu.Lock()
	starter(func() { s.mu.Unlock() })
	s.mu.Lock()
	s.mu.Unlock()
}
func Reassign(a, b *S) {
	p := a
	p.mu.Lock()
	p = b
	p.mu.Lock()
	p.mu.Unlock()
	a.mu.Unlock()
}
func Fresh() {
	for i := 0; i < 3; i++ {
		var mu sync.Mutex
		mu.Lock()
		if i == 2 {
			continue
		}
		mu.Unlock()
	}
}
func Fresh2() {
	var last *S
	for i := 0; i < 3; i++ {
		x := new(S)
		x.mu.Lock()
		last = x
	}
	last.mu.Unlock()
}
func unlockAll(ss ...*S) {
	for _, s := range ss {
		s.mu.Unlock()
	}
}
func Var(x, y *S)         { x.mu.Lock(); y.mu.Lock(); unlockAll(x, y); x.mu.Lock(); x.mu.Unlock() }
func Map(m map[string]*S) { m["a"].mu.Lock(); m["b"].mu.Lock(); m["b"].mu.Unlock(); m["a"].mu.Unlock() }
func Panic(s *S) {
	s.mu.Lock()
	defer func() {
		if recover() != nil {
			s.mu.Unlock()
		}
	}()
	s.n++
	s.mu.Unlock()
}
func Flag(s *S) {
	s.mu.Lock()
	locked := true
	defer func() {
		if locked {
			s.mu.Unlock()
		}
	}()
	s.n++
	s.mu.Unlock()
	locked = false
	s.n++
	s.mu.Lock()
	locked = true
}
