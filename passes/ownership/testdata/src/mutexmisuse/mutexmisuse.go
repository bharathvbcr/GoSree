package mutexmisuse

import "sync"

type acct struct {
	mu  sync.Mutex
	bal int
}

// --- Positive regression cases (unannotated package) ---

func (a *acct) doubleLock() {
	a.mu.Lock()
	a.mu.Lock() // want `SAFE009: mutex a\.mu is already held here`
	a.bal++
	a.mu.Unlock()
	a.mu.Unlock() // want `SAFE009: Unlock called on mutex a\.mu which is not held here`
}

func (a *acct) ReleaseUnheld() { // want ReleaseUnheld:"ownership summary"
	a.mu.Unlock() // want `SAFE009: Unlock called on mutex a\.mu which is not held here`
}

func doubleUnlockLocal() {
	var mu sync.Mutex
	mu.Lock()
	mu.Unlock()
	mu.Unlock() // want `SAFE009: Unlock called on mutex mu which is not held here`
}

func rwMutexDoubleLock() {
	var rw sync.RWMutex
	rw.Lock()
	rw.RLock() // want `SAFE009: mutex rw is already write-locked here`
	rw.Unlock()
}

func rwMutexUpgradeDeadlock() {
	var rw sync.RWMutex
	rw.RLock()
	rw.Lock() // want `SAFE009: mutex rw is already held here`
	rw.Unlock()
}

func rwMutexUnheldRUnlock() {
	var rw sync.RWMutex
	rw.RUnlock() // want `SAFE009: RUnlock called on mutex rw which is not held here`
}

func rwMutexUnlockOnRLock() {
	var rw sync.RWMutex
	rw.RLock()
	rw.Unlock() // want `SAFE009: Unlock called on read-locked mutex rw`
}

func rwMutexRUnlockOnLock() {
	var rw sync.RWMutex
	rw.Lock()
	rw.RUnlock() // want `SAFE009: RUnlock called on write-locked mutex rw`
}

// --- Negative cases (must produce zero false positives) ---

// testNoRaceFuncUnlock: helper locks and returns holding the mutex; caller unlocks.
func testNoRaceFuncUnlock() {
	ch := make(chan bool, 1)
	var mu sync.Mutex
	go func() {
		mu.Lock()
		mu.Unlock()
		ch <- true
	}()
	_ = func(m *sync.Mutex) int {
		m.Lock()
		return 43
	}(&mu)
	mu.Unlock()
	<-ch
}

// testNoRaceAsFunc4: closure locks captured mutex and returns holding it; caller unlocks.
func testNoRaceAsFunc4() {
	c := make(chan bool, 1)
	var mu sync.Mutex
	go func() {
		_ = func() int {
			mu.Lock()
			return 42
		}()
		mu.Unlock()
		c <- true
	}()
	mu.Lock()
	mu.Unlock()
	<-c
}

// testNoRaceMutex: two goroutines properly locking and unlocking.
func testNoRaceMutex() {
	var mu sync.Mutex
	ch := make(chan bool, 2)
	go func() {
		mu.Lock()
		defer mu.Unlock()
		ch <- true
	}()
	go func() {
		mu.Lock()
		mu.Unlock()
		ch <- true
	}()
	<-ch
	<-ch
}

// Intentional unlock wrapper whose in-package caller holds the mutex.
func releaseHelper(mu *sync.Mutex) {
	mu.Unlock()
}

func callerUsingReleaseHelper() {
	var mu sync.Mutex
	mu.Lock()
	releaseHelper(&mu)
}

// Correlated branch lock/unlock must not be flagged.
func correlatedBranch(cond bool) {
	var mu sync.Mutex
	if cond {
		mu.Lock()
	}
	if cond {
		mu.Unlock()
	}
}

// Deferred closure unlock must not be flagged.
func deferredClosureUnlock() {
	var mu sync.Mutex
	mu.Lock()
	defer func() {
		mu.Unlock()
	}()
}

// //gosree:unsafe(SAFE009) suppression works on mutex misuse findings.
func suppressedUnheldUnlock() {
	var mu sync.Mutex
	//gosree:unsafe(SAFE009) intentional test of suppression
	mu.Unlock()
}

// Re-evaluated indexed shard lock/unlock (IndexAddr root) must not be falsely flagged.
type shard struct {
	mu sync.Mutex
	v  int
}

type sharded struct {
	shards [4]shard
}

func (s *sharded) put(k string, v int) {
	i := len(k) % len(s.shards)
	s.shards[i].mu.Lock()
	s.shards[i].v = v
	s.shards[i].mu.Unlock()
}

// Interface method unlocking a package-level mutex whose caller holds it must not be flagged.
var globalIfaceMu sync.Mutex

type globalReleaser interface{ releaseGlobal() }

type globalRelImpl struct{}

func (globalRelImpl) releaseGlobal() { globalIfaceMu.Unlock() }

func callGlobalIfaceRelease(r globalReleaser) {
	globalIfaceMu.Lock()
	r.releaseGlobal()
}

var _ globalReleaser = globalRelImpl{}

// Unlock-then-relock helper called while holding the mutex must not be falsely flagged.
func withUnlockHelper(mu *sync.Mutex, f func()) {
	mu.Unlock()
	f()
	mu.Lock()
}

func useWithUnlockHelper() {
	var mu sync.Mutex
	mu.Lock()
	defer mu.Unlock()
	withUnlockHelper(&mu, func() {})
}
