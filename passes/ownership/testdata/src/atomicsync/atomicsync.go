package atomicsync

import (
	"net/http"
	"sync"
	"sync/atomic"
)

// --- 1. Package globals ---

var globalMixed int64

func globalMixedRace() int64 {
	go func() { atomic.AddInt64(&globalMixed, 1) }()
	return globalMixed // want `SAFE010: package variable globalMixed is read plainly here while also written atomically`
}

var globalPure int64

func globalPureAtomic() int64 {
	go func() { atomic.AddInt64(&globalPure, 1) }()
	return atomic.LoadInt64(&globalPure)
}

var globalStruct struct {
	hits int64
	name string
}

func init() {
	globalStruct.name = "svc"
}

func globalStructMixed() (string, int64) {
	go func() { atomic.AddInt64(&globalStruct.hits, 1) }()
	// Reading unrelated field name is clean; reading hits plainly is a race.
	return globalStruct.name, globalStruct.hits // want `SAFE010: field hits is read plainly here while also written atomically`
}

// --- 2. Struct fields ---

type mixedField struct {
	hits int64
}

func (m *mixedField) hit()        { atomic.AddInt64(&m.hits, 1) }
func (m *mixedField) read() int64 { return m.hits } // want `SAFE010: field hits is read plainly here while also written atomically`
func (m *mixedField) reset()      { m.hits = 0 }    // want `SAFE010: field hits is written plainly here while also written atomically`

type pureField struct {
	hits int64
}

func newPureField() *pureField   { return &pureField{hits: 1} }
func (p *pureField) hit()        { atomic.AddInt64(&p.hits, 1) }
func (p *pureField) read() int64 { return atomic.LoadInt64(&p.hits) }

// --- 3. Captured locals ---

func capturedMixed() int64 {
	var count int64
	inc := func() { atomic.AddInt64(&count, 1) }
	_ = inc
	return count // want `SAFE010: local variable count is read plainly here while also written atomically`
}

func capturedPure() int64 {
	var count int64 = 1
	inc := func() { atomic.AddInt64(&count, 1) }
	_ = inc
	return atomic.LoadInt64(&count)
}

// --- 4. Hybrid mutex-plus-atomic (annotated //gosree:guarded_by) ---

type guardedHybrid struct {
	mu  sync.Mutex
	val int64 //gosree:guarded_by mu
}

func (g *guardedHybrid) set(v int64) {
	g.mu.Lock()
	atomic.StoreInt64(&g.val, v)
	g.mu.Unlock()
}

func (g *guardedHybrid) getLocked() int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.val
}

func (g *guardedHybrid) getFast() int64 {
	return atomic.LoadInt64(&g.val)
}

type guardedHybridBad struct {
	mu  sync.Mutex
	val int64 //gosree:guarded_by mu
}

func (g *guardedHybridBad) set(v int64) {
	g.mu.Lock()
	atomic.StoreInt64(&g.val, v)
	g.mu.Unlock()
}

func (g *guardedHybridBad) badWrite(v int64) {
	atomic.StoreInt64(&g.val, v) // want `SAFE009: field val is guarded by mu but is written atomically via sync/atomic\.StoreInt64 here without holding it`
}

func (g *guardedHybridBad) badRead() int64 {
	return g.val // want `SAFE009: field val is guarded by mu but is read here without holding it`
}

type guardedPlainWriteWithAtomicRead struct {
	mu  sync.Mutex
	val int64 //gosree:guarded_by mu
}

func (g *guardedPlainWriteWithAtomicRead) setPlain(v int64) {
	g.mu.Lock()
	g.val = v
	g.mu.Unlock()
}

func (g *guardedPlainWriteWithAtomicRead) badAtomicRead() int64 {
	return atomic.LoadInt64(&g.val) // want `SAFE009: field val is guarded by mu but is read here without holding it`
}

// --- 5. Hybrid mutex-plus-atomic (unannotated) ---

type unannotatedHybrid struct {
	mu  sync.Mutex
	val int64
}

func (h *unannotatedHybrid) set(v int64) {
	h.mu.Lock()
	atomic.StoreInt64(&h.val, v)
	h.mu.Unlock()
}

func (h *unannotatedHybrid) getLocked() int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.val
}

func (h *unannotatedHybrid) getFast() int64 {
	return atomic.LoadInt64(&h.val)
}

type unannotatedHybridBad struct {
	mu  sync.Mutex
	val int64
}

func (h *unannotatedHybridBad) set(v int64) {
	h.mu.Lock()
	atomic.StoreInt64(&h.val, v)
	h.mu.Unlock()
}

func (h *unannotatedHybridBad) getLocked() int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.val
}

func (h *unannotatedHybridBad) badRead() int64 {
	return h.val // want `SAFE010: field val is read plainly here while also written atomically`
}

// --- 6. HTTP handlers ---

type handlerPureState struct{ hits int64 }

func handlerPureAtomic() {
	s := &handlerPureState{}
	http.HandleFunc("/pure", func(http.ResponseWriter, *http.Request) {
		atomic.AddInt64(&s.hits, 1)
		_ = atomic.LoadInt64(&s.hits)
	})
}

type handlerMixedState struct{ hits int64 }

func handlerMixedAtomic() {
	s := &handlerMixedState{}
	http.HandleFunc("/mixed", func(http.ResponseWriter, *http.Request) {
		atomic.AddInt64(&s.hits, 1)
		_ = s.hits // want `SAFE010: field hits is read plainly here while also written atomically`
	})
}
