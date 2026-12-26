package ownership_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

// TestForwardsOfAnotherPackage: what a function of another package does with an argument it hands to a function
// it is given is decided by that function (exportedForwards).
func TestForwardsOfAnotherPackage(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"helper/helper.go": `package helper

import "sync"

type Taker interface{ Take(p *int) }

func Apply(f func(*int), p *int)                            { f(p) }
func ApplyTo(p *int, f func(*int))                          { f(p) }
func Generic[T any](f func(T), v T)                         { f(v) }
func Twice(f func(*int), p *int)                            { Apply(f, p) }
func Try(f func(*int) error, p *int) error                  { return f(p) }
func With(a, b *int, f func(a, b *int))                     { f(a, b) }
func Locked(mu *sync.Mutex, f func(*int), p *int)           { mu.Lock(); defer mu.Unlock(); f(p) }
func Waits(wg *sync.WaitGroup, f func(*int), p *int)        { f(p); wg.Wait() }
func WaitsLater(wg *sync.WaitGroup, f func(*int), p *int)   { defer wg.Wait(); f(p) }
func WaitsBelow(wg *sync.WaitGroup, f func(*int), p *int)   { f(p); wait(wg) }
func Receives(f func(*int, chan int), p *int)               { c := make(chan int); f(p, c); <-c }
func ThenAsks(f func(*int), p *int, done func())            { f(p); done() }
func Method(t Taker, p *int)                                { t.Take(p) }

func wait(wg *sync.WaitGroup) { wg.Wait() }

var kept *int // want "SAFE006"

func Keeps(f func(*int), p *int) { kept = p; f(p) }

func Tell(f func(*int) bool, p *int) bool { return f(p) }
func Both(f, g func(*int), p *int) { f(p); g(p) }
func Retry(n int, f func(*int) error, p *int) error {
	var err error
	for range n {
		if err = f(p); err == nil {
			return nil
		}
	}
	return err
}
`,
		"middle/middle.go": `package middle

import "helper"

func Apply(f func(*int), p *int) { helper.Apply(f, p) }
`,
		"user/user.go": `package user

import (
	"bufio"
	"helper"
	"io"
	"middle"
	"sync"
	"sync/atomic"
	"time"
)

func start(p *int) { go func() { *p++ }() } // want "SAFE002"
func read(p *int)  { _ = *p }

func startErr(p *int) error { start(p); return nil } // want "SAFE002"

type taker struct{}

func (taker) Take(p *int) { start(p) } // want "SAFE002" Take:"ownership summary"

var current atomic.Pointer[int]

func apply()    { p := new(int); helper.Apply(start, p); *p = 1 }    // want "SAFE003"
func applyTo()  { p := new(int); helper.ApplyTo(p, start); *p = 1 }  // want "SAFE003"
func generic()  { p := new(int); helper.Generic(start, p); *p = 1 }  // want "SAFE003"
func twice()    { p := new(int); helper.Twice(start, p); *p = 1 }    // want "SAFE003"
func try() error { p := new(int); err := helper.Try(startErr, p); *p = 1; return err } // want "SAFE003"
func locked(mu *sync.Mutex) { p := new(int); helper.Locked(mu, start, p); *p = 1 } // want "SAFE003"

func local(f func(*int), p *int) { helper.Apply(f, p) }
func viaLocal() { p := new(int); local(start, p); *p = 1 } // want "SAFE003"

// Only the argument that goes to the goroutine is its.
func two() {
	a, b := new(int), new(int)
	helper.With(a, b, func(a, b *int) { start(a); *b++ }) // want "SAFE002"
	*b = 1
	*a = 1 // want "SAFE003"
}

func reads()             { p := new(int); helper.Apply(read, p); *p = 1 }
func unknown(f func(*int)) { p := new(int); helper.Apply(f, p); *p = 1 }
func last()              { p := new(int); helper.Apply(start, p) }

// The helper may wait for what the function started, so nothing is said.
func waits(wg *sync.WaitGroup)      { p := new(int); helper.Waits(wg, start, p); *p = 1 }
func waitsLater(wg *sync.WaitGroup) { p := new(int); helper.WaitsLater(wg, start, p); *p = 1 }
func waitsBelow(wg *sync.WaitGroup) { p := new(int); helper.WaitsBelow(wg, start, p); *p = 1 }
func thenAsks(done func())          { p := new(int); helper.ThenAsks(start, p, done); *p = 1 }
func receives() {
	p := new(int)
	helper.Receives(func(p *int, c chan int) {
		go func() { *p++; c <- 1 }() // want "SAFE002"
	}, p)
	*p = 1
}

type server struct {
	wg   sync.WaitGroup
	last *int
}

func (s *server) run(p *int) {
	s.wg.Add(1)
	go func() { defer s.wg.Done(); *p++ }() // want "SAFE002"
}

// The function's own WaitGroup is waited for here.
func waitsHere(s *server)           { p := new(int); helper.Apply(s.run, p); s.wg.Wait(); *p = 1 }
func waitsHereLocal(s *server)      { p := new(int); local(s.run, p); s.wg.Wait(); *p = 1 }
func doesNotWait(s *server)         { p := new(int); helper.Apply(s.run, p); *p = 1 } // want "SAFE003"

// A use after something that may have waited is not reported, but a move is (SAFE004).
func movedOn(mu *sync.Mutex, out chan *int) {
	p := new(int)
	helper.Apply(start, p)
	mu.Lock()
	mu.Unlock()
	out <- p // want "SAFE004"
}

func (s *server) runErr(p *int) error { s.run(p); return nil } // want "SAFE002"
func (s *server) keepAndRun(p *int)   { s.last = p; s.run(p) } // want "SAFE002"
func (s *server) close()              { s.wg.Wait() }

func keptToo(s *server, out chan *int) {
	p := new(int)
	helper.Apply(s.keepAndRun, p)
	s.wg.Wait()
	out <- p // want "SAFE004"
}

func oneOfTwo(b bool, mu *sync.Mutex, out chan *int) {
	p := new(int)
	f := start
	if b {
		f = (&server{}).keepAndRun
	}
	helper.Apply(f, p)
	mu.Lock()
	mu.Unlock()
	out <- p // want "SAFE004"
}

func both(out chan *int) {
	p := new(int)
	helper.Both(start, read, p)
	out <- p // want "SAFE004"
	q := new(int)
	helper.Both(read, start, q)
	out <- q // want "SAFE004"
}

// close waits, and where the call failed the goroutine may not have been started.
func closed(s *server) { p := new(int); _ = helper.Retry(3, s.runErr, p); s.close(); *p = 1 }
func failed(s *server) {
	p := new(int)
	if err := helper.Retry(3, s.runErr, p); err != nil {
		*p = 1
	}
}
func notClosed(s *server) { p := new(int); _ = helper.Retry(3, s.runErr, p); *p = 1 } // want "SAFE003"
func harmlessFirst(s *server) error {
	p := new(int)
	if err := helper.Retry(3, readErr, p); err != nil {
		return err
	}
	if err := localRetry(readErr, p); err != nil {
		return err
	}
	return helper.Retry(3, s.runErr, p)
}
func readErr(p *int) error                       { _ = *p; return nil }
func localRetry(f func(*int) error, p *int) error { return helper.Retry(3, f, p) }
func namedResult(s *server) (err error) {
	defer func() {
		if err != nil {
			println("failed")
		}
	}()
	p := new(int)
	if err = helper.Retry(3, s.runErr, p); err != nil {
		*p = 1
	}
	return err
}
func collected(s *server) {
	failed := map[int]*int{}
	for i := range 3 {
		p := new(int)
		if err := helper.Retry(3, s.runErr, p); err != nil {
			failed[i] = p
		}
	}
	for _, p := range failed {
		*p = 1
	}
}
func inLoop(s *server) {
	var err error
	p := new(int)
	for range 3 {
		if err = helper.Try(s.runErr, p); err == nil {
			break
		}
	}
	if err != nil {
		*p = 1
	}
}
func refused() {
	p := new(int)
	if !helper.Tell(func(p *int) bool { start(p); return true }, p) { // want "SAFE002"
		*p = 1
	}
}
func recursive(s *server, n int) {
	s.wg.Wait()
	if n > 0 {
		p := new(int)
		helper.Apply(s.run, p)
		recursive(s, n-1)
		*p = 1
	}
}
func scans() {
	r, w := io.Pipe()
	p := new(int)
	helper.Apply(func(p *int) {
		go func() { *p++; w.Close() }() // want "SAFE002"
	}, p)
	bufio.NewScanner(r).Scan()
	*p = 1
}
func slept() { p := new(int); helper.Apply(start, p); time.Sleep(1); *p = 1 } // want "SAFE003"
func returned(s *server) error { p := new(int); err := localRetry(s.runErr, p); *p = 1; return err } // want "SAFE003"
func notFailed(s *server) {
	p := new(int)
	if err := helper.Retry(3, s.runErr, p); err == nil {
		*p = 1 // want "SAFE003"
	}
}

// Known misses: a method of an interface, a helper that also keeps the argument, a helper that hands it to
// one of a third package, and a function that publishes it.
func through() { p := new(int); middle.Apply(start, p); *p = 1 }
func publish() { p := new(int); helper.Apply(current.Store, p); *p = 1 }
func method() { p := new(int); helper.Method(taker{}, p); *p = 1 }
func keeps()  { p := new(int); helper.Keeps(start, p); *p = 1 }
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "user")
}
