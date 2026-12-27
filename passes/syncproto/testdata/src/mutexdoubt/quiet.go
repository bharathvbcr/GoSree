package mutexdoubt

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
)

// quiet's calls between the two Locks run nothing that could unlock.
type quiet struct {
	mu sync.Mutex
	s  string
}

func (q *quiet) twice(n int) {
	q.mu.Lock()
	var b strings.Builder
	b.WriteString(strconv.Itoa(n))
	q.s = strings.ToUpper(b.String())
	q.mu.Lock() // want "SYNC004: Lock of a mutex that this function has already locked"
	q.mu.Unlock()
}

func (q *quiet) again(n int) {
	q.mu.Lock()
	q.mu.Unlock()
	q.s = strconv.Itoa(n)
	q.mu.Unlock() // want "SYNC004: Unlock of a mutex that is already unlocked"
}

// unlocker's String unlocks, and locker's callback locks: fmt and strings run them.
type unlocker struct {
	mu sync.Mutex
	n  int
}

func (u *unlocker) String() string {
	u.mu.Unlock()
	return "u"
}

func (u *unlocker) print() string {
	u.mu.Lock()
	s := fmt.Sprint(u)
	u.mu.Lock()
	u.mu.Unlock()
	return s
}

type locker struct {
	mu sync.Mutex
	n  int
}

func (l *locker) each(s string) string {
	l.mu.Lock()
	l.mu.Unlock()
	s = strings.Map(func(r rune) rune { l.mu.Lock(); return r }, s)
	l.mu.Unlock()
	return s
}

// repeat may panic, for all that strings.Repeat runs no code of ours.
type repeat struct {
	mu sync.Mutex
	s  string
}

func (r *repeat) set(n int) {
	r.mu.Lock()
	r.s = strings.Repeat("x", n)
	r.mu.Unlock()
}

func (r *repeat) recovery() {
	if recover() != nil {
		r.mu.Unlock()
	}
}
