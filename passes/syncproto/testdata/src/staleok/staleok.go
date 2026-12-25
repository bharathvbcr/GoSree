package staleok

import "sync"

func ActiveSyncProtoSuppression() {
	c := make(chan int, 1)
	go func() {
		//gosree:unsafe(SYNC001) intentional suppression tested with safestale
		close(c)
	}()
	c <- 1
}

func ActiveSYNC004Suppression() {
	var mu sync.Mutex
	//gosree:unsafe(SYNC004) intentional suppression tested with safestale
	mu.Unlock()
}

func StaleSuppression() {
	//gosree:unsafe(SYNC001) nothing to mute here // want "SAFE007: stale escape hatch"
	x := 1
	_ = x
}

func StaleSYNC004Suppression() {
	//gosree:unsafe(SYNC004) nothing to mute here // want "SAFE007: stale escape hatch"
	y := 2
	_ = y
}
