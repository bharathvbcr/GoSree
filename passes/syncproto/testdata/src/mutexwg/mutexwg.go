package mutexwg

import "sync"

// --- SYNC004: Double Lock (self-deadlock) ---

type Acct struct {
	mu  sync.Mutex
	rw  sync.RWMutex
	bal int
}

func (a *Acct) DoubleLock() {
	a.mu.Lock()
	a.mu.Lock() // want "SYNC004:"
	a.bal++
	a.mu.Unlock()
	a.mu.Unlock()
}

func (a *Acct) DoubleLockAfterDefer() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.mu.Lock() // want "SYNC004:"
}

func (a *Acct) RWMutexRLockWhileWriteLocked() {
	a.rw.Lock()
	a.rw.RLock() // want "SYNC004:"
	a.rw.RUnlock()
	a.rw.Unlock()
}

func (a *Acct) RWMutexLockWhileReadLocked() {
	a.rw.RLock()
	a.rw.Lock() // want "SYNC004:"
	a.rw.Unlock()
	a.rw.RUnlock()
}

// --- SYNC004: Unheld Unlock / RUnlock ---

func (a *loose0) UnheldUnlock() {
	a.mu.Unlock() // want "SYNC004:"
}

func (a *loose1) UnheldRUnlock() {
	a.rw.RUnlock() // want "SYNC004:"
}

func (a *Acct) MismatchedLockRUnlock() {
	a.rw.Lock()
	a.rw.RUnlock() // want "SYNC004:"
	a.rw.Unlock()
}

func (a *loose2) UnheldDeferredUnlock() {
	defer a.mu.Unlock() // want "SYNC004:"
}

func (a *Acct) DoubleUnlockWithDefer() {
	a.mu.Lock()
	defer a.mu.Unlock() // want "SYNC004:"
	a.mu.Unlock()
}

// --- SYNC004: Clean patterns (must NOT report) ---

func (a *Acct) BalancedLockUnlock() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.bal++
}

func (a *Acct) TryLockClean() {
	if a.mu.TryLock() {
		defer a.mu.Unlock()
		a.bal++
	}
}

func (a *Acct) TryLockNegatedClean() {
	if !a.mu.TryLock() {
		return
	}
	defer a.mu.Unlock()
	a.bal++
}

func (a *Acct) TryRLockClean() {
	if a.rw.TryRLock() {
		defer a.rw.RUnlock()
		_ = a.bal
	}
}

func (a *Acct) ReentrantRLockClean() {
	a.rw.RLock()
	a.rw.RLock()
	a.rw.RUnlock()
	a.rw.RUnlock()
}

//gosree:holds mu
func (a *loose3) HoldsAnnotatedUnlockExempt() {
	a.mu.Unlock()
}

func lockHelper(mu *sync.Mutex) {
	mu.Lock()
}

func UseLockHelperClean() {
	var mu sync.Mutex
	lockHelper(&mu)
	mu.Unlock()
}

// Pattern from TestNoRaceFuncUnlock: closure parameter acquires lock and returns holding it.
func ClosureParamLockHelperClean() {
	var mu sync.Mutex
	_ = func(m *sync.Mutex) int {
		m.Lock()
		return 43
	}(&mu)
	mu.Unlock()
}

// Pattern from TestNoRaceAsFunc4: closure captures mutex, acquires lock, returns holding it.
func ClosureCaptureLockHelperClean() {
	var mu sync.Mutex
	_ = func() int {
		mu.Lock()
		return 42
	}()
	mu.Unlock()
}

func unlockHelper(mu *sync.Mutex) {
	mu.Unlock()
}

func UseUnlockHelperClean() {
	var mu sync.Mutex
	mu.Lock()
	unlockHelper(&mu)
}

func SuppressedSYNC004() {
	var mu sync.Mutex
	//gosree:unsafe(SYNC004) intentional test of SYNC004 suppression
	mu.Unlock()
}

// --- SYNC003: WaitGroup.Done / negative constant Add without Add ---

func SpawnDoneWithoutAdd(n int) {
	var wg sync.WaitGroup
	for range n {
		go func() {
			defer wg.Done() // want "SYNC003:"
		}()
	}
	wg.Wait()
}

func SingleGoroutineDoneWithoutAdd() {
	var wg sync.WaitGroup
	wg.Done() // want "SYNC003:"
}

func SingleGoroutineNegativeAddWithoutAdd() {
	var wg sync.WaitGroup
	wg.Add(-1) // want "SYNC003:"
}

func paramWaitGroupDoneClean(wg *sync.WaitGroup) {
	wg.Done()
}

func EscapingWaitGroupDoneClean(register func(*sync.WaitGroup)) {
	var wg sync.WaitGroup
	register(&wg)
	wg.Done()
}

func BalancedWaitGroupClean() {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
	}()
	wg.Wait()
}

// --- SYNC002: Single-goroutine value receiver and value parameter sync copies ---

type Guarded struct {
	mu sync.Mutex
	n  int
}

func (g Guarded) Get() int { // want "SYNC002:"
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.n
}

func WaitByValue(wg sync.WaitGroup) { // want "SYNC002:"
	wg.Wait()
}

func (g *Guarded) GetPtrClean() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.n
}

func waitByPtrClean(wg *sync.WaitGroup) {
	wg.Wait()
}

// Function literals in a package variable are checked too.
var misuses = []func(){
	func() {
		var mu sync.Mutex
		mu.Unlock() // want "SYNC004:"
	},
}

type wrapped struct {
	mu sync.Mutex
	n  int
}

// An exported pair: whoever calls Unlock has called Lock.
func (w *wrapped) Lock()   { w.mu.Lock() }
func (w *wrapped) Unlock() { w.mu.Unlock() }

func UnlockTwice(w *wrapped) {
	w.mu.Unlock()
	w.n++
	w.mu.Unlock() // want "SYNC004:"
}

func doneFor(wg *sync.WaitGroup) { wg.Done() }

func DoneInHelperWithoutAdd() {
	var wg sync.WaitGroup
	doneFor(&wg) // want "SYNC003:"
}

// Each of these unlocks a mutex that it did not lock, which leaves the type's other methods with no
// certainty about it, so each has its own type.
type (
	loose0 struct {
		mu sync.Mutex
		rw sync.RWMutex
	}
	loose1 struct {
		mu sync.Mutex
		rw sync.RWMutex
	}
	loose2 struct {
		mu sync.Mutex
		rw sync.RWMutex
	}
	loose3 struct {
		mu sync.Mutex
		rw sync.RWMutex
	}
)

func (a *Acct) UnlockWhileReadLocked() {
	a.rw.RLock()
	a.rw.Unlock() // want "SYNC004:"
}
