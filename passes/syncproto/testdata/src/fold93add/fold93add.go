package fold93add

import "sync"

// Add inside the goroutine may run after Wait has already returned.
func addInGoroutine() int {
	x := 0
	var wg sync.WaitGroup
	go func() {
		wg.Add(1) // want "SYNC003:"
		x = 1
		wg.Done()
	}()
	wg.Wait()
	return x // SAFE003 here is safeownership's; passes/ownership/testdata/src/moves/forkjoin.go expects it
}
