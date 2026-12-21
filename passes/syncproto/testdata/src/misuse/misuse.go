package misuse

import "sync"

// --- Positive regression cases ---

// SpawnDoneWithoutAdd: WaitGroup.Done in spawned goroutine without any Add.
func SpawnDoneWithoutAdd(n int) {
	var wg sync.WaitGroup
	for range n {
		go func() {
			defer wg.Done() // want "SYNC003:"
		}()
	}
	wg.Wait()
}

// SingleGoroutineDoneWithoutAdd: local WaitGroup.Done without Add in a function with no spawns.
func SingleGoroutineDoneWithoutAdd() {
	var wg sync.WaitGroup
	wg.Done() // want "SYNC003:"
}

// SingleGoroutineNegativeAddWithoutAdd: negative constant Add(-1) without positive Add.
func SingleGoroutineNegativeAddWithoutAdd() {
	var wg sync.WaitGroup
	wg.Add(-1) // want "SYNC003:"
}

func decHelper(wg *sync.WaitGroup) {
	wg.Add(-1)
}

// NegativeAddViaHelperWithoutAdd: negative constant Add(-1) via in-package helper without Add.
func NegativeAddViaHelperWithoutAdd() {
	var wg sync.WaitGroup
	decHelper(&wg) // want "SYNC003:"
}

// Single-goroutine value receiver and value parameter copying non-copyable sync types.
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

// --- Negative cases (must produce zero false positives) ---

func TestNoRaceWaitGroupConcurrentAdd() {
	const P = 4
	waiting := make(chan bool, P)
	var wg sync.WaitGroup
	for p := 0; p < P; p++ {
		go func() {
			wg.Add(1)
			waiting <- true
			wg.Done()
		}()
	}
	for p := 0; p < P; p++ {
		<-waiting
	}
	wg.Wait()
}

func TestNoRaceMutex() {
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

// Parameter WaitGroup: Add happens in caller, so Done here must not be flagged.
func paramWaitGroupDone(wg *sync.WaitGroup) {
	wg.Done()
}

var globalWG sync.WaitGroup

// Global WaitGroup: Add may happen elsewhere, so Done here must not be flagged.
func GlobalWaitGroupDone() {
	globalWG.Done()
}

// Escaping local WaitGroup: opaque callback may call Add, so Done must not be flagged.
func EscapingLocalWaitGroupDone(register func(*sync.WaitGroup)) {
	var wg sync.WaitGroup
	register(&wg)
	wg.Done()
}

// Matching Add and negative Add: valid.
func ProperAddAndNegativeAdd() {
	var wg sync.WaitGroup
	wg.Add(1)
	wg.Add(-1)
	wg.Wait()
}

// Suppressed SYNC003 via //gosree:unsafe.
func SuppressedDoneWithoutAdd() {
	var wg sync.WaitGroup
	//gosree:unsafe(SYNC003) intentional test of suppression
	wg.Done()
}
