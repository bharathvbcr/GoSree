package extended

import (
	"sync"
	"sync/atomic"
)

// --- Double-close and interprocedural channel tests ---

func DoubleCloseTwoGoroutines() {
	c := make(chan int)
	go func() {
		close(c) // want "SYNC001:"
	}()
	go func() {
		close(c)
	}()
}

func DoubleCloseLoop() {
	c := make(chan int)
	for range 2 {
		go func() {
			close(c) // want "SYNC001:"
		}()
	}
}

func helperClose(c chan int) {
	close(c)
}

func helperSend(c chan int) {
	c <- 42
}

func InterproceduralChanCloseSend() {
	c := make(chan int, 1)
	go func() {
		helperClose(c) // want "SYNC001:"
	}()
	helperSend(c)
}

func SequentialSendBeforeSpawnClean() {
	c := make(chan int, 1)
	c <- 1
	go func() {
		close(c)
	}()
}

func CloseAfterJoinClean() {
	c := make(chan int, 1)
	done := make(chan struct{})
	go func() {
		c <- 1
		close(done)
	}()
	<-done
	close(c)
}

func WorkerPoolWaitGroupCloseClean() {
	results := make(chan int, 4)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(v int) {
			defer wg.Done()
			results <- v
		}(i)
	}
	go func() {
		wg.Wait()
		close(results)
	}()
	for range results {
	}
}

// --- Non-copyable sync and sync/atomic overwrite & copy tests ---

func OverwriteRWMutex() {
	var rw sync.RWMutex
	go func() {
		rw = sync.RWMutex{} // want "SYNC002:"
	}()
	rw.RLock()
}

func OverwriteWaitGroup() {
	var wg sync.WaitGroup
	go func() {
		wg = sync.WaitGroup{} // want "SYNC002:"
	}()
	wg.Wait()
}

func OverwriteOnce() {
	var once sync.Once
	go func() {
		once = sync.Once{} // want "SYNC002:"
	}()
	once.Do(func() {})
}

func OverwriteCond() {
	var mu sync.Mutex
	cond := sync.Cond{L: &mu}
	go func() {
		cond = sync.Cond{L: &mu} // want "SYNC002:"
	}()
	cond.Broadcast()
}

func OverwriteMap() {
	var m sync.Map
	go func() {
		m = sync.Map{} // want "SYNC002:"
	}()
	m.Load("k")
}

func OverwritePool() {
	var p sync.Pool
	go func() {
		p = sync.Pool{} // want "SYNC002:"
	}()
	_ = p.Get()
}

func OverwriteAtomicTypes() {
	var b atomic.Bool
	go func() {
		b = atomic.Bool{} // want "SYNC002:"
	}()
	_ = b.Load()

	var i32 atomic.Int32
	go func() {
		i32 = atomic.Int32{} // want "SYNC002:"
	}()
	_ = i32.Load()

	var i64 atomic.Int64
	go func() {
		i64 = atomic.Int64{} // want "SYNC002:"
	}()
	_ = i64.Load()

	var u32 atomic.Uint32
	go func() {
		u32 = atomic.Uint32{} // want "SYNC002:"
	}()
	_ = u32.Load()

	var u64 atomic.Uint64
	go func() {
		u64 = atomic.Uint64{} // want "SYNC002:"
	}()
	_ = u64.Load()

	var up atomic.Uintptr
	go func() {
		up = atomic.Uintptr{} // want "SYNC002:"
	}()
	_ = up.Load()

	var ptr atomic.Pointer[int]
	go func() {
		ptr = atomic.Pointer[int]{} // want "SYNC002:"
	}()
	_ = ptr.Load()

	var val atomic.Value
	go func() {
		val = atomic.Value{} // want "SYNC002:"
	}()
	_ = val.Load()
}

func CopyMutexByValueToGoroutine() {
	var mu sync.Mutex
	go func(m sync.Mutex) { // want "SYNC002:"
		m.Lock()
	}(mu)
	mu.Lock()
}

func InitialSetupBeforeSpawnClean() {
	var mu sync.Mutex
	mu = sync.Mutex{}
	var cond sync.Cond
	cond = sync.Cond{L: &mu}
	go func() {
		cond.Broadcast()
	}()
	mu.Lock()
	mu.Unlock()
}

func UnsharedLocalOverwriteClean() {
	done := make(chan struct{})
	go func() {
		var mu sync.Mutex
		mu = sync.Mutex{}
		mu.Lock()
		mu.Unlock()
		close(done)
	}()
	<-done
}

// --- WaitGroup helper test ---

func helperWGAdd(wg *sync.WaitGroup) {
	wg.Add(1)
}

func helperWGWait(wg *sync.WaitGroup) {
	wg.Wait()
}

func InterproceduralWaitGroupRace() {
	var wg sync.WaitGroup
	go func() {
		helperWGAdd(&wg) // want "SYNC003:"
		wg.Done()
	}()
	helperWGWait(&wg)
}

// --- //gosree:unsafe suppression ---

func SuppressedCloseSend() {
	c := make(chan int, 1)
	go func() {
		//gosree:unsafe(SYNC001) intentional test of suppression
		close(c)
	}()
	c <- 1
}
