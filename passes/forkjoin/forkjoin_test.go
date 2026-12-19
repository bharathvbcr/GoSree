package forkjoin_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/forkjoin"
)

func TestForkJoinAcceptedAndRejected(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"fj/fj.go": `package fj

import (
	"context"
	"sync"
	"time"
)

type Job struct {
	ID   int
	Data []byte
}

// ---- Accepted fork-join patterns (zero diagnostics) ----

func joinWaitGroup() int {
	x := 0
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		x = 1
		wg.Done()
	}()
	wg.Wait()
	return x
}

func joinDeferDone() int {
	x := 0
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		x = 1
	}()
	wg.Wait()
	return x
}

func joinTwoGoroutines() int {
	x, y := 0, 0
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		x = 1
		wg.Done()
	}()
	go func() {
		y = 1
		wg.Done()
	}()
	wg.Wait()
	return x + y
}

func joinPointer() int {
	j := &Job{}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		j.Data = make([]byte, 4)
		wg.Done()
	}()
	wg.Wait()
	return len(j.Data)
}

func joinSend() int {
	v := 0
	_ = v
	c := make(chan int)
	go func() {
		v = 1
		c <- 0
	}()
	<-c
	v = 2
	return v
}

func joinClose() int {
	v := 0
	_ = v
	c := make(chan int, 1)
	go func() {
		v = 1
		close(c)
	}()
	_, _ = <-c
	v = 2
	return v
}

func joinRange() int {
	v := 0
	_ = v
	c := make(chan int)
	go func() {
		v = 1
		close(c)
	}()
	for range c {
	}
	v = 2
	return v
}

func joinSelectSend() int {
	x := 0
	_ = x
	c := make(chan bool, 1)
	other := make(chan bool)
	go func() {
		x = 1
		select {
		case c <- true:
		case <-other:
		}
	}()
	<-c
	x = 2
	return x
}

func joinArgument() int {
	j := &Job{}
	c := make(chan int)
	go func(j *Job) {
		j.ID = 1
		c <- 0
	}(j)
	<-c
	j.ID = 2
	return j.ID
}

func joinWaitGroupGo() int {
	x := 0
	var wg sync.WaitGroup
	wg.Go(func() {
		x = 1
	})
	wg.Wait()
	return x
}

func joinTimeAfterFuncStop() int {
	x := 0
	t := time.AfterFunc(time.Hour, func() {
		x = 1
	})
	if t.Stop() {
		x = 2
		return x
	}
	return 0
}

func joinTimeAfterFuncChan() int {
	x := 0
	c := make(chan struct{})
	time.AfterFunc(time.Millisecond, func() {
		x = 1
		close(c)
	})
	<-c
	return x
}

func joinContextAfterFuncStop(ctx context.Context) int {
	x := 0
	stop := context.AfterFunc(ctx, func() {
		x = 1
	})
	if !stop() {
		return 0
	}
	x = 2
	return x
}

// ---- Clean controls: read-only, mutex-protected, dependency structs ----

type Service struct {
	client interface{ Do() }
	hook   func()
	Name   string
}

func cleanReadOnlyCapture() int {
	x := 42
	go func() {
		_ = x
	}()
	return x
}

func cleanMutexProtected() int {
	var mu sync.Mutex
	x := 0
	go func() {
		mu.Lock()
		x = 1
		mu.Unlock()
	}()
	mu.Lock()
	y := x
	mu.Unlock()
	return y
}

func cleanDependencyStruct(s *Service) {
	go func() {
		s.client.Do()
		if s.hook != nil {
			s.hook()
		}
	}()
	_ = s.Name
}

// ---- Pre-join & near-miss bugs (expected diagnostics) ----

func preJoinAccessBeforeWait() int {
	x := 0
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		x = 1
		wg.Done()
	}()
	y := x // want "access to variable x before goroutine spawned at line .* joins"
	wg.Wait()
	return y
}

func doneBeforeWrite() int {
	x := 0
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		wg.Done()
		x = 1
	}()
	wg.Wait()
	return x // want "access to variable x after synchronization that does not join goroutine spawned at line"
}

func waitOtherGroup() int {
	x := 0
	var wg1, wg2 sync.WaitGroup
	wg1.Add(1)
	wg2.Add(1)
	go func() {
		x = 1
		wg1.Done()
	}()
	go func() {
		wg2.Done()
	}()
	wg2.Wait()
	return x // want "access to variable x after synchronization that does not join goroutine spawned at line"
}

func loopOfGoroutines() int {
	x := 0
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() { // want "access to variable x before goroutine spawned at line .* joins"
			x++
			wg.Done()
		}()
	}
	wg.Wait()
	return x
}

func twoSenders() int {
	v1, v2 := 0, 0
	_ = v1 + v2
	c := make(chan int, 2)
	go func() {
		v1 = 1
		c <- 1
	}()
	go func() {
		v2 = 2
		c <- 2
	}()
	<-c
	v1 = 3 // want "access to variable v1 after synchronization that does not join goroutine spawned at line"
	return v1
}

func parentSendsFirst() int {
	x := 0
	_ = x
	c := make(chan int, 2)
	c <- 0
	go func() {
		x = 1
		c <- 1
	}()
	<-c
	x = 2 // want "access to variable x after synchronization that does not join goroutine spawned at line"
	return x
}

func deferredWriteAfterDone() int {
	x := 0
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer func() { x = 1 }()
		defer wg.Done()
	}()
	wg.Wait()
	return x // want "access to variable x after synchronization that does not join goroutine spawned at line"
}

func movedOn() int {
	x := 0
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		go func() { x = 1 }()
		wg.Done()
	}()
	wg.Wait()
	return x // want "access to variable x after synchronization that does not join goroutine spawned at line"
}

func closureCalledAfterDone() int {
	x := 0
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		set := func() { x = 1 }
		wg.Done()
		set()
	}()
	wg.Wait()
	return x // want "access to variable x after synchronization that does not join goroutine spawned at line"
}

func addInGoroutine() int {
	x := 0
	var wg sync.WaitGroup
	go func() {
		wg.Add(1)
		x = 1
		wg.Done()
	}()
	wg.Wait()
	return x // want "access to variable x after synchronization that does not join goroutine spawned at line"
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, forkjoin.Analyzer, "fj")
}

func TestForkJoinSelectRecvAndErrgroup(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"golang.org/x/sync/errgroup/errgroup.go": `package errgroup

type Group struct{}

func (g *Group) Go(f func() error)    {}
func (g *Group) TryGo(f func() error) bool { return true }
func (g *Group) Wait() error          { return nil }
`,
		"eg/eg.go": `package eg

import (
	"context"

	"golang.org/x/sync/errgroup"
)

func joinErrgroupGo() int {
	x := 0
	var g errgroup.Group
	g.Go(func() error {
		x = 1
		return nil
	})
	_ = g.Wait()
	return x
}

func preJoinErrgroupGo() int {
	x := 0
	var g errgroup.Group
	g.Go(func() error {
		x = 1
		return nil
	})
	y := x // want "access to variable x before goroutine spawned at line .* joins"
	_ = g.Wait()
	return y
}

func joinSelectRecv(ctx context.Context) int {
	x := 0
	done := make(chan struct{})
	go func() {
		defer close(done)
		x = 1
	}()
	select {
	case <-ctx.Done():
		<-done
		return 0
	case <-done:
	}
	return x
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, forkjoin.Analyzer, "eg")
}
