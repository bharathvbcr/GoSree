package syncproto

import (
	"sync"
	"time"
)

// --- Channel send vs close: race patterns (must be flagged) ---

// Matches TestRaceChanCloseSend: goroutine closes c while parent sends on c.
func raceChanCloseSend() {
	compl := make(chan bool, 1)
	c := make(chan int, 10)
	go func() {
		close(c) // want `SAFE010: channel close may race with concurrent send`
		compl <- true
	}()
	c <- 0
	<-compl
}

// Matches TestRaceChanSendClose: one goroutine sends on c while another closes c.
func raceChanSendClose() {
	compl := make(chan bool, 2)
	c := make(chan int, 1)
	go func() {
		defer func() {
			recover()
			compl <- true
		}()
		c <- 1
	}()
	go func() {
		time.Sleep(10 * time.Millisecond)
		close(c) // want `SAFE010: channel close may race with concurrent send`
		compl <- true
	}()
	<-compl
	<-compl
}

// Matches TestRaceChanSendSelectClose: one goroutine sends on c in select while another closes c.
func raceChanSendSelectClose() {
	compl := make(chan bool, 2)
	c := make(chan int, 1)
	c1 := make(chan int)
	go func() {
		defer func() {
			recover()
			compl <- true
		}()
		time.Sleep(10 * time.Millisecond)
		select {
		case c <- 1:
		case <-c1:
		}
	}()
	go func() {
		close(c) // want `SAFE010: channel close may race with concurrent send`
		compl <- true
	}()
	<-compl
	<-compl
}

// Parent closes c while spawned goroutine sends on c without joining first.
func raceChanParentCloseChildSend() {
	c := make(chan int, 1)
	go func() {
		c <- 1
	}()
	close(c) // want `SAFE010: channel close may race with concurrent send`
}

// --- Channel send vs close: clean patterns (must NOT be flagged) ---

// Matches TestNoRaceChanCloseLen.
func noRaceChanCloseLen() {
	c := make(chan int, 10)
	r := make(chan int, 10)
	go func() {
		r <- len(c)
	}()
	go func() {
		close(c)
		r <- 0
	}()
	<-r
	<-r
}

// Matches TestNoRaceChanCloseCap.
func noRaceChanCloseCap() {
	c := make(chan int, 10)
	r := make(chan int, 10)
	go func() {
		r <- cap(c)
	}()
	go func() {
		close(c)
		r <- 0
	}()
	<-r
	<-r
}

// Matches TestNoRaceChanAsyncCloseRecv2.
func noRaceChanAsyncCloseRecv2() {
	v := 0
	_ = v
	c := make(chan int, 10)
	go func() {
		v = 1
		close(c)
	}()
	_, _ = <-c
	v = 2
}

// Parent sends before spawning goroutine that closes c: ordered by spawn.
func noRaceChanSendBeforeSpawnClose() {
	done := make(chan struct{})
	c := make(chan int, 1)
	c <- 1
	go func() {
		close(c)
		done <- struct{}{}
	}()
	<-done
}

// Parent joins sender goroutine via WaitGroup before closing c.
func noRaceChanCloseAfterJoin() {
	c := make(chan int, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		c <- 1
		wg.Done()
	}()
	wg.Wait()
	close(c)
}

// Closer goroutine waits on WaitGroup before closing results channel (worker pool idiom).
func noRaceWorkerPoolCloseAfterWait() {
	results := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < 2; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- 1
		}()
	}
	go func() {
		wg.Wait()
		close(results)
	}()
	for range results {
	}
}

// --- Shared mutex overwrite: race patterns (must be flagged) ---

// Matches TestRaceMutexOverwrite: goroutine overwrites mu while parent locks it.
func raceMutexOverwriteInChild() {
	c := make(chan bool, 1)
	var mu sync.Mutex
	go func() {
		mu = sync.Mutex{} // want `SAFE010: overwriting shared sync\.Mutex`
		c <- true
	}()
	mu.Lock()
	<-c
}

// Parent overwrites shared RWMutex after spawning goroutine that uses it.
func raceRWMutexOverwriteInParent() {
	c := make(chan bool, 1)
	var mu sync.RWMutex
	go func() {
		mu.RLock()
		mu.RUnlock()
		c <- true
	}()
	mu = sync.RWMutex{} // want `SAFE010: overwriting shared sync\.RWMutex`
	<-c
}

// --- Shared mutex overwrite: clean patterns (must NOT be flagged) ---

// Matches TestNoRaceMutex (with guarded local x).
func noRaceMutex() {
	var mu sync.Mutex
	var x int16 //gosree:guarded_by mu
	_ = x
	ch := make(chan bool, 2)
	go func() {
		mu.Lock()
		defer mu.Unlock()
		x = 1
		ch <- true
	}()
	go func() {
		mu.Lock()
		x = 2
		mu.Unlock()
		ch <- true
	}()
	<-ch
	<-ch
}

// Initial setup store before spawn is safe.
func noRaceMutexInitBeforeSpawn() {
	c := make(chan bool, 1)
	var mu sync.Mutex
	mu = sync.Mutex{}
	go func() {
		mu.Lock()
		mu.Unlock()
		c <- true
	}()
	<-c
}

// Unshared local mutex overwrite is safe.
func noRaceMutexUnsharedOverwrite() {
	var mu sync.Mutex
	mu.Lock()
	mu.Unlock()
	mu = sync.Mutex{}
	mu.Lock()
	mu.Unlock()
}

// --- WaitGroup.Add in goroutine: race patterns (must be flagged) ---

// Matches TestRaceWaitGroupWrongAdd: children call wg.Add(1) while parent calls wg.Wait() without barrier.
func raceWaitGroupWrongAdd() {
	c := make(chan bool, 2)
	var wg sync.WaitGroup
	go func() {
		wg.Add(1) // want `SAFE010: WaitGroup\.Add called in a goroutine may race with Wait`
		time.Sleep(100 * time.Millisecond)
		wg.Done()
		c <- true
	}()
	go func() {
		wg.Add(1) // want `SAFE010: WaitGroup\.Add called in a goroutine may race with Wait`
		time.Sleep(100 * time.Millisecond)
		wg.Done()
		c <- true
	}()
	time.Sleep(50 * time.Millisecond)
	wg.Wait()
	<-c
	<-c
}

// --- WaitGroup.Add in goroutine: clean patterns (must NOT be flagged) ---

// Matches TestNoRaceWaitGroupConcurrentAdd: channel handshake orders wg.Add before wg.Wait.
func noRaceWaitGroupConcurrentAdd() {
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

// Suppression via //gosree:unsafe works consistently.
func suppressedSyncProtocol() {
	compl := make(chan bool, 1)
	c := make(chan int, 10)
	go func() {
		//gosree:unsafe intentional test suppression
		close(c)
		compl <- true
	}()
	c <- 0
	<-compl
}
