package caller

import (
	"sync"

	"xpkg/helpers"
)

func CrossPkgChanRace() {
	c := make(chan int, 1)
	go func() {
		helpers.CloseChan(c) // want "SYNC001:"
	}()
	helpers.SendChan(c, 1)
}

func CrossPkgMutexOverwrite() {
	var mu sync.Mutex
	go func() {
		helpers.ResetMutex(&mu) // want "SYNC002:"
	}()
	mu.Lock()
}

func CrossPkgWaitGroupRace() {
	var wg sync.WaitGroup
	go func() {
		helpers.AddWG(&wg) // want "SYNC003:"
		wg.Done()
	}()
	helpers.WaitWG(&wg)
}
