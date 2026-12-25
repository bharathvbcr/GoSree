// Package mutexdoubt has locks that look wrong and may be right: another object, another goroutine or
// another path accounts for each. Only B7 is certain.
package mutexdoubt

import (
	"fmt"
	"sync"
	"sync/atomic"
)

type S struct {
	mu   sync.Mutex
	smu  sync.Mutex
	rw   sync.RWMutex
	a, b sync.Mutex
	n    int
}

func B2(xs []*S) {
	var prev *S
	first := true
	defer func() { _ = prev }()
	for _, x := range xs {
		if !first {
			prev.mu.Lock()
			x.mu.Lock()
			x.mu.Unlock()
			prev.mu.Unlock()
		}
		first = false
		prev = x
	}
}

type bm struct{ mu sync.Mutex }

func (s *bm) take() { s.mu.Lock() }
func B3(s *bm) {
	f := s.take
	s.mu.Lock()
	s.mu.Unlock()
	f()
	s.mu.Unlock()
}

type two struct{ x, y sync.Mutex }

func (s *two) pick(second bool) {
	m := &s.x
	if second {
		m = &s.y
	}
	m.Lock()
}
func (s *two) unpick() { s.x.Unlock() }

type later struct{ smu sync.Mutex }

func helper(m *sync.Mutex) {
	m.Lock()
	m.Lock()
	m.Unlock()
}
func (s *later) later() { s.smu.Unlock() }
func B5(s *later)       { go s.later(); helper(&s.smu) } // want B5:"syncproto"

type gate struct{ g sync.Mutex }

func (s *gate) Wait() {
	s.g.Lock()
	s.g.Lock()
	s.g.Unlock()
}
func (s *gate) Release() { s.g.Unlock() }

func process(n int, wg *sync.WaitGroup, done bool) {
	if done {
		wg.Done()
	}
}
func B6() { var wg sync.WaitGroup; process(1, &wg, false); wg.Wait() }

func B7(s *S) {
	s.rw.RLock()
	s.rw.Unlock() // want "SYNC004:"
}
func B8(s *S) {
	for i := 0; i < 3; i++ {
		s.mu.Lock() // a known miss: only the second round blocks
	}
}

type flag struct {
	fm sync.Mutex
	f  atomic.Bool
}

func B9(s *flag) {
	go func() {
		s.fm.Lock()
		s.f.Store(true)
	}()
	s.fm.Lock()
	s.fm.Unlock()
	for !s.f.Load() {
	}
	s.fm.Unlock()
}

func B2b(xs []*S) {
	var prev *S
	defer func() { fmt.Println(prev) }()
	for _, x := range xs {
		if prev != nil {
			prev.mu.Lock()
			x.mu.Lock()
			prev.mu.Unlock()
			x.mu.Unlock()
		}
		prev = x
	}
}

// Toggle's captured variable is set only from itself: following it back has to end.
func Toggle(mu *sync.Mutex, n int) {
	var on bool
	defer func() { fmt.Println(on) }()
	for range n {
		mu.Lock()
		on = !on
		if on {
			n++
		}
		mu.Unlock()
	}
}

func BoundLock() {
	var mu sync.Mutex
	lock := mu.Lock
	lock()
	mu.Unlock()
}

// keeper's begin unlocks before it returns, or leaves that to end.
type keeper struct {
	mu sync.Mutex
	n  int
}

func (k *keeper) begin(keep bool) int {
	k.mu.Lock()
	if !keep {
		defer k.mu.Unlock()
	}
	k.n++
	return k.n
}

func (k *keeper) end() { k.mu.Unlock() }

// table's set may panic with the mutex locked, and recovery unlocks it.
type table struct {
	mu sync.Mutex
	xs []int
}

func (t *table) set(i int) {
	t.mu.Lock()
	t.xs[i]++
	t.mu.Unlock()
}

func (t *table) recovery() {
	if recover() != nil {
		t.mu.Unlock()
	}
}

type checked struct {
	mu sync.Mutex
	n  int
}

func (c *checked) add(n int) {
	c.mu.Lock()
	if n < 0 {
		panic("negative")
	}
	c.n += n
	c.mu.Unlock()
}

func (c *checked) recovery() {
	if recover() != nil {
		c.mu.Unlock()
	}
}

// guarded cannot be left locked by a panic, so its Unlock alone is wrong.
type guarded struct {
	mu sync.Mutex
	xs []int
	n  int
}

func (g *guarded) set(i int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.xs[i]++
}

func (g *guarded) inc() {
	g.mu.Lock()
	g.n++
	g.mu.Unlock()
}

func (g *guarded) wrong() {
	g.mu.Unlock() // want "SYNC004: Unlock of mu, which is not locked here"
}

// handoff's producer locks the mutex and signals; the wait for it is in a helper.
type handoff struct {
	mu    sync.Mutex
	ready chan int
	n     int
}

func (h *handoff) wait() { <-h.ready }

func (h *handoff) consume() {
	h.mu.Lock()
	h.n = 0
	h.mu.Unlock()
	h.wait()
	h.n++
	h.mu.Unlock()
}

func (h *handoff) produce() {
	h.mu.Lock()
	h.n++
	h.ready <- 1
}

func waitVia(h *handoff) { h.wait() }

func (h *handoff) consumeVia() {
	h.mu.Lock()
	h.mu.Unlock()
	waitVia(h)
	h.mu.Unlock()
}
