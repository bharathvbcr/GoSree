// Package atomicdisc tests SAFE010 (mixed sync/atomic and plain accesses) and SAFE009
// (unguarded sync/atomic writes on //gosree:guarded_by memory).
package atomicdisc

import (
	"net/http"
	"sync"
	"sync/atomic"
)

// --- 1. Package globals ---

var mixedReadGlobal int64

func incMixedReadGlobal() {
	atomic.AddInt64(&mixedReadGlobal, 1)
}

func readMixedReadGlobal() int64 {
	return mixedReadGlobal // want `SAFE010: package variable mixedReadGlobal is read plainly here while also written atomically via sync/atomic\.AddInt64 \(line 16\)`
}

var mixedWriteGlobal int64 // want `SAFE006: package variable mixedWriteGlobal is written outside init`

func storeMixedWriteGlobal(v int64) {
	atomic.StoreInt64(&mixedWriteGlobal, v)
}

func resetMixedWriteGlobal() {
	mixedWriteGlobal = 0 // want `SAFE010: package variable mixedWriteGlobal is written plainly here while also written atomically via sync/atomic\.StoreInt64 \(line 26\)`
}

// Init-only plain initialization followed by pure-atomic accesses is clean.
var initThenAtomic int64

func init() {
	initThenAtomic = 42
	initGlobalHelper()
}

var initHelperAtomic int64

func initGlobalHelper() {
	initHelperAtomic = 7
}

func usePureAtomicGlobals() int64 {
	atomic.AddInt64(&initThenAtomic, 1)
	atomic.AddInt64(&initHelperAtomic, 1)
	return atomic.LoadInt64(&initThenAtomic) + atomic.LoadInt64(&initHelperAtomic)
}

// Pure-atomic package global with no plain accesses is clean.
var pureGlobal int64

func usePureGlobal() int64 {
	atomic.AddInt64(&pureGlobal, 1)
	return atomic.LoadInt64(&pureGlobal)
}

// --- 2. Struct fields ---

type stats struct {
	hits int64
}

func (s *stats) hit() {
	atomic.AddInt64(&s.hits, 1)
}

func (s *stats) read() int64 {
	return s.hits // want `SAFE010: field hits is read plainly here while also written atomically via sync/atomic\.AddInt64 \(line 68\)`
}

func (s *stats) reset() {
	s.hits = 0 // want `SAFE010: field hits is written plainly here while also written atomically via sync/atomic\.AddInt64 \(line 68\)`
}

// Constructor / composite literal initialization of a pure-atomic struct field is clean.
type pureCounter struct {
	n int64
}

func newPureCounter() *pureCounter {
	c := &pureCounter{n: 1}
	c.n = 2
	return c
}

func (c *pureCounter) inc() {
	atomic.AddInt64(&c.n, 1)
}

func (c *pureCounter) load() int64 {
	return atomic.LoadInt64(&c.n)
}

// Pure-atomic counter in an HTTP handler stays clean under SAFE008 and SAFE010.
func pureAtomicHandler() {
	c := newPureCounter()
	http.HandleFunc("/metrics", func(http.ResponseWriter, *http.Request) {
		c.inc()
		_ = c.load()
	})
}

// --- 3. Captured locals ---

// Pre-escape initialization followed by pure-atomic accesses in goroutines is clean.
func pureAtomicLocal() {
	var count int64 = 0
	count = 1
	go func() {
		atomic.AddInt64(&count, 1)
		_ = atomic.LoadInt64(&count)
	}()
}

// Post-escape plain read of a captured local updated via sync/atomic is flagged.
func mixedLocalRead() int64 {
	var count int64 = 0
	var wg sync.WaitGroup
	wg.Go(func() {
		atomic.AddInt64(&count, 1)
	})
	v := count // want `SAFE003:` `SAFE010: local variable count is read plainly here while also written atomically via sync/atomic\.AddInt64 \(line 124\)`
	wg.Wait()
	return v
}

// Nested closure atomic write + post-escape plain write is flagged.
func mixedNestedLocalWrite() {
	var count int64
	count = 1 // pre-escape initialization: exempt
	var wg sync.WaitGroup
	wg.Go(func() {
		func() {
			atomic.StoreInt64(&count, 2)
		}()
	})
	count = 3 // want `SAFE003:` `SAFE010: local variable count is written plainly here while also written atomically via sync/atomic\.StoreInt64 \(line 138\)`
	wg.Wait()
}

// --- 4. Mixed sync/atomic writes with //gosree:guarded_by ---

type guardedStats struct {
	mu   sync.Mutex
	hits int64 //gosree:guarded_by mu
}

func (g *guardedStats) fastHit() {
	atomic.StoreInt64(&g.hits, 1) // want `SAFE009: field hits is guarded by mu but is written atomically via sync/atomic\.StoreInt64 here without holding it`
}

func (g *guardedStats) readLocked() int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.hits
}

var (
	gMu      sync.Mutex
	gCounter int64 //gosree:guarded_by gMu
)

func bumpGuardedGlobalAtomically() {
	atomic.AddInt64(&gCounter, 1) // want `SAFE009: package variable gCounter is guarded by gMu but is written atomically via sync/atomic\.AddInt64 here without holding it`
}

func readGuardedGlobalLocked() int64 {
	gMu.Lock()
	defer gMu.Unlock()
	return gCounter
}

func mixedGuardedLocal() {
	var mu sync.Mutex
	var x int64 //gosree:guarded_by mu
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		atomic.AddInt64(&x, 1) // want `SAFE009: local variable x is guarded by mu but is written atomically via sync/atomic\.AddInt64 here without holding it`
	}()
	mu.Lock()
	x++
	mu.Unlock()
	wg.Wait()
}

// --- 5. Helper calls (pure-atomic wrapper vs plain-writing helper) ---

var wrappedAtomic int64

func atomicHelper(p *int64) {
	atomic.AddInt64(p, 1)
}

func useAtomicHelper() int64 {
	atomicHelper(&wrappedAtomic)
	return atomic.LoadInt64(&wrappedAtomic)
}

var helperWritten int64 // want `SAFE006: package variable helperWritten is written outside init`

func plainInc(p *int64) {
	*p++
}

func mixWithHelper() {
	atomic.AddInt64(&helperWritten, 1)
	plainInc(&helperWritten) // want `SAFE010: package variable helperWritten is written plainly here while also written atomically via sync/atomic\.AddInt64 \(line 212\)`
}

// --- 6. //gosree:unsafe suppression ---

var suppressedGlobal int64

func incSuppressed() {
	atomic.AddInt64(&suppressedGlobal, 1)
}

func readSuppressedLine() int64 {
	//gosree:unsafe(SAFE010) read only after all workers have stopped
	return suppressedGlobal
}

//gosree:unsafe(SAFE010) diagnostic snapshot after shutdown
func readSuppressedScope() int64 {
	return suppressedGlobal
}
