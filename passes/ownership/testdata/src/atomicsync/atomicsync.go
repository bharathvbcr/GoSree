// Package atomicsync tests pure-atomic local cells, atomic spin-wait joins,
// exact-count N-goroutine last-arriver barriers, DCL mutex-guarded plain reads,
// single-writer plain reads, and atomic-read + plain-write SAFE010 detection.
package atomicsync

import (
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
)

// --- 1. Pure-atomic local cells & atomic-read + plain-write SAFE010 ---

func pureAtomicLocalClean() {
	var s int32
	go func() {
		atomic.AddInt32(&s, 1)
	}()
	_ = atomic.LoadInt32(&s)
}

func raceAtomicLoadPlainStore() {
	c := make(chan bool)
	var a uint64
	go func() {
		_ = atomic.LoadUint64(&a)
		c <- true
	}()
	a = 1 // want `SAFE003:` `SAFE010: local variable a is written plainly here while also read atomically via sync/atomic\.LoadUint64`
	<-c
}

func raceAtomicStorePlainLoad() {
	c := make(chan bool)
	var a uint64
	go func() {
		atomic.StoreUint64(&a, 1)
		c <- true
	}()
	_ = a // want `SAFE003:` `SAFE010: local variable a is read plainly here while also written atomically via sync/atomic\.StoreUint64`
	<-c
}

func raceAtomicAddPlainStore() {
	c := make(chan bool)
	var a uint64
	go func() {
		atomic.AddUint64(&a, 1)
		c <- true
	}()
	a = 42 // want `SAFE003:` `SAFE010: local variable a is written plainly here while also written atomically via sync/atomic\.AddUint64`
	<-c
}

// --- 2. Atomic release-acquire spin-wait joins ---

func spinWaitStoreLoad() {
	var x int64
	var s int32
	go func() {
		x = 2
		atomic.StoreInt32(&s, 1)
	}()
	for atomic.LoadInt32(&s) != 1 {
		runtime.Gosched()
	}
	x = 1
	_ = x
}

func spinWaitAddLoad() {
	var x int64
	var s int64
	go func() {
		x = 2
		atomic.AddInt64(&s, 1)
	}()
	for atomic.LoadInt64(&s) != 1 {
		runtime.Gosched()
	}
	x = 1
	_ = x
}

func spinWaitStoreCAS() {
	var x int64
	var s uint64
	go func() {
		x = 2
		atomic.StoreUint64(&s, 1)
	}()
	for !atomic.CompareAndSwapUint64(&s, 1, 0) {
		runtime.Gosched()
	}
	x = 1
	_ = x
}

func spinWaitCASLoad() {
	var x int64
	var s int32
	go func() {
		x = 2
		if !atomic.CompareAndSwapInt32(&s, 0, 1) {
			panic("")
		}
	}()
	for atomic.LoadInt32(&s) != 1 {
		runtime.Gosched()
	}
	x = 1
	_ = x
}

func spinWaitCASCAS() {
	var x int64
	var s int32
	go func() {
		x = 2
		if !atomic.CompareAndSwapInt32(&s, 0, 1) {
			panic("")
		}
	}()
	for !atomic.CompareAndSwapInt32(&s, 1, 0) {
		runtime.Gosched()
	}
	x = 1
	_ = x
}

func spinWaitPostReleaseAccessRace() {
	var x int64
	var s int32
	go func() {
		atomic.StoreInt32(&s, 1)
		x = 2
	}()
	for atomic.LoadInt32(&s) != 1 {
		runtime.Gosched()
	}
	x = 1 // want `SAFE003:`
	_ = x
}

func spinWaitWrongTargetValRace() {
	var x int64
	var s int32
	go func() {
		x = 2
		atomic.StoreInt32(&s, 1)
	}()
	for atomic.LoadInt32(&s) != 0 {
		runtime.Gosched()
	}
	x = 1 // want `SAFE003:`
	_ = x
}

func spinWaitUseInsideLoopRace() {
	var x int64
	var s int32
	go func() {
		x = 2
		atomic.StoreInt32(&s, 1)
	}()
	for atomic.LoadInt32(&s) != 1 {
		_ = x // want `SAFE003:`
		runtime.Gosched()
	}
	x = 1
	_ = x
}

// --- 3. Exact-count N-goroutine last-arriver atomic barriers ---

func barrierAddN2Clean() {
	var x1, x2 int8
	_ = x1 + x2
	var s int64
	ch := make(chan bool, 2)
	go func() {
		x1 = 1
		if atomic.AddInt64(&s, 1) == 2 {
			x2 = 1
		}
		ch <- true
	}()
	go func() {
		x2 = 1
		if atomic.AddInt64(&s, 1) == 2 {
			x1 = 1
		}
		ch <- true
	}()
	<-ch
	<-ch
}

func barrierAddN3Clean() {
	var x1, x2, x3 int8
	var s int32
	ch := make(chan bool, 3)
	go func() {
		x1 = 1
		if atomic.AddInt32(&s, 1) == 3 {
			_ = x1 + x2 + x3
		}
		ch <- true
	}()
	go func() {
		x2 = 2
		if atomic.AddInt32(&s, 1) == 3 {
			_ = x1 + x2 + x3
		}
		ch <- true
	}()
	go func() {
		x3 = 3
		if atomic.AddInt32(&s, 1) == 3 {
			_ = x1 + x2 + x3
		}
		ch <- true
	}()
	<-ch
	<-ch
	<-ch
}

func barrierCASN2Clean() {
	var x1, x2 int8
	_ = x1 + x2
	var s int32
	ch := make(chan bool, 2)
	go func() {
		x1 = 1
		if !atomic.CompareAndSwapInt32(&s, 0, 1) {
			x2 = 1
		}
		ch <- true
	}()
	go func() {
		x2 = 1
		if !atomic.CompareAndSwapInt32(&s, 0, 1) {
			x1 = 1
		}
		ch <- true
	}()
	<-ch
	<-ch
}

func barrierWrongCountRace() {
	var x1, x2 int8
	_ = x1 + x2
	var s int64
	ch := make(chan bool, 2)
	go func() {
		x1 = 1
		if atomic.AddInt64(&s, 1) == 1 {
			x2 = 1
		}
		ch <- true
	}()
	go func() { // want `SAFE003:`
		x2 = 1
		if atomic.AddInt64(&s, 1) == 1 {
			x1 = 1
		}
		ch <- true
	}()
	<-ch
	<-ch
}

func barrierNonLastPathAccessRace() {
	var x1, x2 int8
	_ = x1 + x2
	var s int64
	ch := make(chan bool, 2)
	go func() {
		x1 = 1
		if atomic.AddInt64(&s, 1) == 2 {
			x2 = 1
		}
		_ = x2
		ch <- true
	}()
	go func() { // want `SAFE003:`
		x2 = 1
		if atomic.AddInt64(&s, 1) == 2 {
			x1 = 1
		}
		ch <- true
	}()
	<-ch
	<-ch
}

func barrierTwoPreWritersRace() {
	var x1 int8
	_ = x1
	var s int64
	ch := make(chan bool, 2)
	go func() {
		x1 = 1
		if atomic.AddInt64(&s, 1) == 2 {
			x1 = 2
		}
		ch <- true
	}()
	go func() { // want `SAFE003:`
		x1 = 3
		if atomic.AddInt64(&s, 1) == 2 {
			x1 = 4
		}
		ch <- true
	}()
	<-ch
	<-ch
}

// --- 4. Lazy lockset-aware DCL exemption for SAFE010 ---

// sync.Once / gotify-server/api/stream/once.go pattern: clean.
type dclOnce struct {
	m    sync.Mutex
	done uint32
}

func (o *dclOnce) do(f func()) {
	if atomic.LoadUint32(&o.done) == 1 {
		return
	}
	o.m.Lock()
	defer o.m.Unlock()
	if o.done == 0 {
		defer atomic.StoreUint32(&o.done, 1)
		f()
	}
}

// RWMutex: Lock on writes, RLock on plain read: clean.
type dclRW struct {
	mu  sync.RWMutex
	val int64
}

func (d *dclRW) set(v int64) {
	d.mu.Lock()
	atomic.StoreInt64(&d.val, v)
	d.mu.Unlock()
}

func (d *dclRW) fastGet() int64 {
	return atomic.LoadInt64(&d.val)
}

func (d *dclRW) lockedGet() int64 {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.val
}

// Unexported package global with common global mutex: clean.
var (
	dclGlobalMu  sync.Mutex
	dclGlobalVal int64
)

func setDCLGlobal(v int64) {
	dclGlobalMu.Lock()
	atomic.StoreInt64(&dclGlobalVal, v)
	dclGlobalMu.Unlock()
}

func readDCLGlobalLocked() int64 {
	dclGlobalMu.Lock()
	defer dclGlobalMu.Unlock()
	return dclGlobalVal
}

// Negative: plain write under mutex still races with atomic.Load -> SAFE010 MUST fire!
type dclPlainWriteRace struct {
	mu  sync.Mutex
	val int64
}

func (d *dclPlainWriteRace) load() int64 {
	return atomic.LoadInt64(&d.val)
}

func (d *dclPlainWriteRace) writeLocked(v int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.val = v // want `SAFE010: field val is written plainly here while also read atomically via sync/atomic\.LoadInt64`
}

// Negative: plain write under mutex when also written atomically -> SAFE010 MUST fire!
type dclPlainWriteMixedRace struct {
	mu  sync.Mutex
	val int64
}

func (d *dclPlainWriteMixedRace) atomicWrite(v int64) {
	d.mu.Lock()
	atomic.StoreInt64(&d.val, v)
	d.mu.Unlock()
}

func (d *dclPlainWriteMixedRace) plainWrite(v int64) {
	d.mu.Lock()
	d.val = v // want `SAFE010: field val is written plainly here while also written atomically via sync/atomic\.StoreInt64`
	d.mu.Unlock()
}

// Negative: unguarded atomic write breaks common write mutex -> SAFE010 MUST fire on plain read!
type dclMissingWriteLockRace struct {
	mu  sync.Mutex
	val int64
}

func (d *dclMissingWriteLockRace) lockedWrite(v int64) {
	d.mu.Lock()
	atomic.StoreInt64(&d.val, v)
	d.mu.Unlock()
}

func (d *dclMissingWriteLockRace) unguardedWrite(v int64) {
	atomic.StoreInt64(&d.val, v)
}

func (d *dclMissingWriteLockRace) lockedRead() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.val // want `SAFE010: field val is read plainly here while also written atomically via sync/atomic\.StoreInt64`
}

// --- 5. Single-writer plain-read exemption for SAFE010 ---

// raft/replication.go pattern: single goroutine owns writes & plain reads; external reads use atomic.Load.
type followerRepl struct {
	nextIndex uint64
}

func (f *followerRepl) getNextIndex() uint64 {
	return atomic.LoadUint64(&f.nextIndex)
}

func startReplication() {
	s := &followerRepl{nextIndex: 1}
	go replicate(s)
}

func replicate(s *followerRepl) {
	if s.nextIndex > 0 {
		replicateTo(s, s.nextIndex+1)
	}
}

func replicateTo(s *followerRepl, next uint64) {
	if s.nextIndex < next {
		atomic.StoreUint64(&s.nextIndex, next)
	}
}

// Negative: two independent unexported methods -> NOT single-writer -> SAFE010 MUST fire!
type indepMethods struct {
	n int64
}

func (m *indepMethods) inc() {
	atomic.AddInt64(&m.n, 1)
}

func (m *indepMethods) read() int64 {
	return m.n // want `SAFE010: field n is read plainly here while also written atomically via sync/atomic\.AddInt64`
}

// Negative: concurrent go statement reaches atomic write -> SAFE010 MUST fire!
type concurrentGoWriter struct {
	n int64
}

func runConcurrentGoWriter() int64 {
	c := &concurrentGoWriter{}
	go func() {
		atomic.StoreInt64(&c.n, 1)
	}()
	return c.n // want `SAFE003:` `SAFE010: field n is read plainly here while also written atomically via sync/atomic\.StoreInt64`
}

// Negative: repeated HTTP handler reaches atomic write -> SAFE010 MUST fire!
type handlerWriter struct {
	n int64
}

func registerHandlerWriter() {
	h := &handlerWriter{}
	http.HandleFunc("/w", func(http.ResponseWriter, *http.Request) {
		v := h.n // want `SAFE010: field n is read plainly here while also written atomically via sync/atomic\.StoreInt64`
		atomic.StoreInt64(&h.n, v+1)
	})
}
