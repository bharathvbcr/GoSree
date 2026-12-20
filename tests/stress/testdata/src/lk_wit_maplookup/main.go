// WITNESS: race
//
// A guarded map copied out under the lock and read after Unlock. The map header copy is a register,
// and a map lookup (ssa.Lookup) is neither a load nor a write, so the read is never checked.
package main

import (
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Store is imm apart from its guarded field, so goroutines may share it.
//
//gosree:imm
type Store struct {
	mu sync.Mutex
	m  map[string]int //gosree:guarded_by mu
}

func (s *Store) get(k string) int {
	s.mu.Lock()
	m := s.m
	s.mu.Unlock()
	return m[k] // MISS(SAFE009): reads the guarded map after Unlock
}

func (s *Store) put(k string, v int) {
	s.mu.Lock()
	s.m[k] = v
	s.mu.Unlock()
}

// main keeps the writer putting until a put has begun after main's last get returned. In that
// window main only loads started (an acquire, which releases nothing) and sleeps, so nothing orders
// that get's read of the map after Unlock before that put's write, whichever goroutine runs first.
// It sleeps rather than spins: a busy wait fills main's race history, and once the read has aged
// out of it the detector drops the report.
func main() {
	s := &Store{m: map[string]int{}}
	var started atomic.Int64 // puts begun; only the writer adds to it
	var stop atomic.Bool     // only main stores it, after that put has begun
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; !stop.Load(); i++ {
			started.Add(1)
			s.put(strconv.Itoa(i%200), i)
		}
	}()
	t := 0
	for i := range 200 {
		t += s.get(strconv.Itoa(i))
	}
	for seen := started.Load(); started.Load() == seen; {
		time.Sleep(time.Millisecond)
	}
	stop.Store(true)
	wg.Wait()
	_ = t
}
