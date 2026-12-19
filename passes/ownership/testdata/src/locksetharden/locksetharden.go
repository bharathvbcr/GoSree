package locksetharden

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"sync"
)

type S struct {
	mu   sync.Mutex
	n    int            //gosree:guarded_by mu
	m    map[string]int //gosree:guarded_by mu
	data []int          //gosree:guarded_by mu
	str  string         //gosree:guarded_by mu
	buf  bytes.Buffer   //gosree:guarded_by mu
	cond *sync.Cond
}

type RW struct {
	rw  sync.RWMutex
	buf bytes.Buffer //gosree:guarded_by rw
	n   int          //gosree:guarded_by rw
}

// --- Family 1: Guarded accesses (map lookup/range, copy src, struct load/eq) ---

func (s *S) mapLookupUnlocked() int {
	s.mu.Lock()
	m := s.m
	s.mu.Unlock()
	return m["k"] // want `SAFE009: field m is guarded by mu but is read here without holding it`
}

func (s *S) mapRangeUnlocked() int {
	s.mu.Lock()
	m := s.m
	s.mu.Unlock()
	sum := 0
	for _, v := range m { // want `SAFE009: field m is guarded by mu but is read here without holding it`
		sum += v
	}
	return sum
}

func (s *S) copySrcUnlocked(dst []int) {
	s.mu.Lock()
	d := s.data
	s.mu.Unlock()
	copy(dst, d) // want `SAFE009: field data is guarded by mu but is read here without holding it`
}

func (s *S) copyStringSafe(dst []byte) {
	s.mu.Lock()
	str := s.str
	s.mu.Unlock()
	copy(dst, str)
}

func (s *S) wholeStructLoadUnlocked() int {
	cp := *s // want `SAFE009: field buf is guarded by mu but is read here without holding it` `SAFE009: field data is guarded by mu but is read here without holding it` `SAFE009: field m is guarded by mu but is read here without holding it` `SAFE009: field n is guarded by mu but is read here without holding it` `SAFE009: field str is guarded by mu but is read here without holding it`
	return cp.n
}

type Pair struct {
	mu sync.Mutex
	n  int //gosree:guarded_by mu
}

func equalUnlocked(a, b *Pair) bool {
	return *a == *b // want `SAFE009: field n is guarded by mu but is read here without holding it`
}

func (s *S) lockedAccessesClean(dst []int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.m["k"]
	for _, x := range s.m {
		v += x
	}
	copy(dst, s.data)
	return v
}

// --- Family 2: Field-address calls, reflection sinks, phi/call laundering, SAFE008 alignment ---

func writePtr(p *int) { *p = 1 }

func (s *S) addrToHelperUnlocked() {
	writePtr(&s.n) // want `SAFE009: field n is guarded by mu but is written here without holding it`
}

func (s *S) methodOnGuardedFieldUnlocked() {
	s.buf.WriteString("x") // want `SAFE009: field buf is guarded by mu but is written here without holding it`
}

func (s *S) methodOnGuardedFieldLocked() {
	s.mu.Lock()
	s.buf.WriteString("x")
	s.mu.Unlock()
}

func (r *RW) readOnlyUnderRLock() int {
	r.rw.RLock()
	defer r.rw.RUnlock()
	n := r.buf.Len()
	fmt.Fprintf(io.Discard, "%v", r)
	return n
}

func (s *S) constructorInitExempt() *S {
	ns := &S{}
	ns.buf.WriteString("init")
	return ns
}

func useInt(int) {}

func (s *S) printValueCopyAfterUnlock() {
	s.mu.Lock()
	n := s.n
	s.mu.Unlock()
	useInt(n)
}

func (s *S) reflectionUnlocked() {
	fmt.Fprintf(io.Discard, "%+v\n", s) // want `SAFE009: field buf is guarded by mu but is read here without holding it` `SAFE009: field data is guarded by mu but is read here without holding it` `SAFE009: field m is guarded by mu but is read here without holding it` `SAFE009: field n is guarded by mu but is read here without holding it` `SAFE009: field str is guarded by mu but is read here without holding it`
}

func (s *S) phiLaunders(b bool, other []int) {
	s.mu.Lock()
	d := other
	if b {
		d = s.data
	}
	s.mu.Unlock()
	d[0] = 1 // want `SAFE009: field data is guarded by mu but is written here without holding it`
}

func idSlice(xs []int) []int { return xs }

func (s *S) callLaunders() {
	s.mu.Lock()
	d := idSlice(s.data)
	s.mu.Unlock()
	d[0] = 1 // want `SAFE009: field data is guarded by mu but is written here without holding it`
}

func registerHandlerLocked(mux *http.ServeMux) {
	s := &S{}
	mux.HandleFunc("/ok", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.buf.WriteString("ok")
		s.mu.Unlock()
	})
}

// --- Family 3: Pointer redirect stability ---

//gosree:holds mu
func (s *S) bumpLocked() { s.n++ }

func redirect(pp **S, to *S) { *pp = to }

func redirectWrite(a, b *S) {
	p := a
	p.mu.Lock()
	redirect(&p, b)
	p.n = 1 // want `SAFE009: field n is guarded by mu but is written here without holding it`
	a.mu.Unlock()
}

func redirectHolds(a, b *S) {
	p := a
	p.mu.Lock()
	redirect(&p, b)
	p.bumpLocked() // want `SAFE009: bumpLocked requires mu to be held \(//gosree:holds mu\), but it is not held here`
	a.mu.Unlock()
}

func stableLocalClean(a *S) {
	p := a
	p.mu.Lock()
	p.n = 1
	p.mu.Unlock()
}

// --- Family 4: Indirect unlocks (sync.Cond.L, slice helper, global iface/callback) ---

func (s *S) condLockerUnlock() {
	s.mu.Lock()
	s.cond.L.Unlock()
	s.n = 1 // want `SAFE009: field n is guarded by mu but is written here without holding it`
}

func condUnlockPreservesOther(a, b *S) {
	a.mu.Lock()
	b.mu.Lock()
	a.cond.L.Unlock()
	b.n = 1
	b.mu.Unlock()
}

func unlockAll(ss []*S) {
	for _, s := range ss {
		s.mu.Unlock()
	}
}

func (s *S) sliceHelperUnlock() {
	s.mu.Lock()
	unlockAll([]*S{s})
	s.n = 1 // want `SAFE009: field n is guarded by mu but is written here without holding it`
}

var (
	gmu   sync.Mutex
	total int //gosree:guarded_by gmu
)

type releaser interface{ release() }

func globalIfaceUnlock(r releaser) {
	gmu.Lock()
	r.release()
	total = 1 // want `SAFE009: package variable total is guarded by gmu but is written here without holding it`
}

func globalCallbackUnlock(done func()) {
	gmu.Lock()
	done()
	total = 2 // want `SAFE009: package variable total is guarded by gmu but is written here without holding it`
}

// --- Family 5: Early-return lock leaks ---

func (s *S) earlyReturnLeak(n int) bool {
	s.mu.Lock()
	if s.n < n {
		return false // want `SAFE009: mutex mu is acquired in earlyReturnLeak and left held on this return path while another return releases it`
	}
	s.n -= n
	s.mu.Unlock()
	return true
}

func (s *S) earlyReturnBeforeDefer(n int) bool {
	s.mu.Lock()
	if s.n < n {
		return false // want `SAFE009: mutex mu is acquired in earlyReturnBeforeDefer and left held on this return path while another return releases it`
	}
	defer s.mu.Unlock()
	s.n -= n
	return true
}

func (s *S) deferBeforeEarlyReturnClean(n int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.n < n {
		return false
	}
	s.n -= n
	return true
}

func (s *S) intentionalAcquireHelper() {
	s.mu.Lock()
}

func (s *S) conditionalAcquireHelper(ok bool) bool {
	if ok {
		s.mu.Lock()
		return true
	}
	return false
}

//gosree:holds mu
func (s *S) holdsEarlyReturnClean(n int) bool {
	if s.n < n {
		return false
	}
	s.n -= n
	return true
}
