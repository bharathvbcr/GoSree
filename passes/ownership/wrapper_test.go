package ownership_test

import (
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

// TestWrapperFunctions: what is started by a function that starts its callback is joined by a function that
// waits, if the count of the WaitGroup can be relied on and one call starts the callback at most once (wrapper.go).
func TestWrapperFunctions(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"h/h.go": `package h

import (
	"context"
	"log"
	"sync"
)

func Safe(wg *sync.WaitGroup, f func()) { // want Safe:"ownership summary"
	wg.Add(1)
	go func() { // want ` + "`SAFE002: `" + `
		defer wg.Done()
		defer func() {
			if r := recover(); r != nil {
				log.Println(r)
			}
		}()
		f()
	}()
}

func Outer(wg *sync.WaitGroup, f func()) { Safe(wg, func() { f() }) } // want Outer:"ownership summary" ` + "`SAFE002: `" + `

func Early(wg *sync.WaitGroup, f func()) { // want Early:"ownership summary"
	wg.Add(1)
	go func() { wg.Done(); f() }() // want ` + "`SAFE002: `" + `
}

func NoAdd(wg *sync.WaitGroup, f func()) { // want NoAdd:"ownership summary"
	go func() { defer wg.Done(); f() }() // want ` + "`SAFE002: `" + `
}

func Bare(f func()) { go f() } // want Bare:"ownership summary"

func Workers(n int, f func()) { // want Workers:"ownership summary"
	var wg sync.WaitGroup
	for range n {
		wg.Go(f) // want ` + "`SAFE003: `" + `
	}
	wg.Wait()
}

func Serial(n int, f func()) { // want Serial:"ownership summary"
	go func() { // want ` + "`SAFE002: `" + `
		for range n {
			f()
		}
	}()
}

func Locked(n int, f func()) { // want Locked:"ownership summary"
	var mu sync.Mutex
	for range n {
		go func() { mu.Lock(); defer mu.Unlock(); f() }() // want ` + "`SAFE002: ` `SAFE003: `" + `
	}
}

func Two(wg *sync.WaitGroup, f, g func()) { // want Two:"ownership summary"
	wg.Add(2)
	go func() { defer wg.Done(); f() }() // want ` + "`SAFE002: `" + `
	go func() { defer wg.Done(); g() }() // want ` + "`SAFE002: `" + `
}

func StartThen(wg *sync.WaitGroup, f, then func()) { // want StartThen:"ownership summary"
	wg.Add(1)
	go func() { defer wg.Done(); f() }() // want ` + "`SAFE002: `" + `
	then()
}

type Simple struct {
	mu     sync.Mutex
	wg     sync.WaitGroup
	n      int
	closed bool
	err    error
	slots  chan struct{}
	hook   func()
	last   *int
}

// A second callback, started through another starter.
func (p *Pool2) Go(f func()) { p.wg.Go(f) } // want Go:"ownership summary"
func (p *Pool2) Wait() { p.wg.Wait() } // want Wait:"ownership summary"
func (p *Pool2) GoWithProgress(work, progress func()) { p.Go(work); p.Go(progress) } // want GoWithProgress:"ownership summary"
// A context can lead to anything.
func (p *Pool2) GoCtx(ctx context.Context, f func()) { // want GoCtx:"ownership summary"
	p.wg.Go(func() { // want ` + "`SAFE002: `" + `
		if ctx.Err() == nil {
			f()
		}
	})
}

type Stats struct{ Done int }

type Pool2 struct{ wg sync.WaitGroup }

func one(wg *sync.WaitGroup, f func()) { wg.Go(f) }
func Pair(wg *sync.WaitGroup, a, b func()) { one(wg, a); one(wg, b) } // want Pair:"ownership summary"

type Hooks struct{ Done func() }
type Reporter interface{ Report() }

// These use locks, and simple fields of their own.
func (p *Simple) Count(f func()) { // want Count:"ownership summary"
	p.mu.Lock()
	p.n++
	p.mu.Unlock()
	p.slots <- struct{}{}
	p.wg.Add(1)
	go func() { // want ` + "`SAFE002: `" + `
		defer p.wg.Done()
		defer func() { <-p.slots }()
		f()
	}()
}

func (p *Simple) Err(f func() error) { // want Err:"ownership summary"
	p.wg.Add(1)
	go func() { // want ` + "`SAFE002: `" + `
		defer p.wg.Done()
		if err := f(); err != nil {
			p.mu.Lock()
			p.err = err
			p.mu.Unlock()
		}
	}()
}

func (p *Simple) Close() error { // want Close:"ownership summary"
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	p.wg.Wait()
	return p.err
}

func (p *Simple) CloseTwice() { _ = p.Close(); _ = p.Close() } // want CloseTwice:"ownership summary"

// These run something else, or use memory that is not theirs.
func (p *Simple) StartHooks(f func(), h Hooks) { p.Count(f); h.Done() } // want StartHooks:"ownership summary"
func (p *Simple) StartReport(f func(), r Reporter) { p.Count(f); r.Report() } // want StartReport:"ownership summary"
func (p *Simple) CloseHook() { p.hook(); p.wg.Wait() } // want CloseHook:"ownership summary"
func (p *Simple) CloseLast() { println(*p.last); p.wg.Wait() } // want CloseLast:"ownership summary"

func ReadAndWait(wg *sync.WaitGroup, n *int) { println(*n); wg.Wait() } // want ReadAndWait:"ownership summary"

type Server struct {
	mu   sync.Mutex
	wg   sync.WaitGroup
	Last *int
}

func (s *Server) Go(f func()) { s.wg.Go(f) } // want Go:"ownership summary"

func (s *Server) Shutdown() error { // want Shutdown:"ownership summary"
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wg.Wait()
	return nil
}

func (s *Server) Deferred() { defer s.wg.Wait() } // want Deferred:"ownership summary"

func (s *Server) Maybe(b bool) { // want Maybe:"ownership summary"
	if b {
		s.wg.Wait()
	}
}

func (s *Server) Touch() { *s.Last++; s.wg.Wait() } // want Touch:"ownership summary"

type Log interface{ Info(string) }

// Pool has functions that start a callback more than once in a call.
type Pool struct {
	wg    sync.WaitGroup
	mu    sync.Mutex
	log   Log
	ready chan bool
}

func (p *Pool) Wait() { p.wg.Wait() } // want Wait:"ownership summary"

func (p *Pool) Logged(n int, f func()) { // want Logged:"ownership summary"
	for range n {
		p.wg.Go(func() { p.log.Info("started"); f() }) // want ` + "`SAFE002: ` `SAFE003: variable p` `SAFE003: variable f`" + `
	}
}

func (p *Pool) Twice(f func()) { // want Twice:"ownership summary"
	p.wg.Go(f)
	p.log.Info("started")
	p.wg.Go(f) // want ` + "`SAFE003: `" + `
}

func (p *Pool) Released(n int, f func()) { // want Released:"ownership summary"
	for range n {
		p.wg.Go(func() { p.mu.Lock(); p.mu.Unlock(); f() }) // want ` + "`SAFE002: ` `SAFE003: `" + `
	}
}

func (p *Pool) Gate(n int, f func()) { // want Gate:"ownership summary"
	for range n {
		p.wg.Go(func() { <-p.ready; f() }) // want ` + "`SAFE002: ` `SAFE003: `" + `
	}
}

func (p *Pool) Again(n int, f func()) { // want Again:"ownership summary"
	if n > 0 {
		p.wg.Go(f)
		p.Again(n-1, f) // want ` + "`SAFE003: `" + `
	}
}

func (p *Pool) EachItem(in []string, f func(string)) { // want EachItem:"ownership summary"
	for _, s := range in {
		p.wg.Go(func() { f(s) }) // want ` + "`SAFE002: ` `SAFE003: `" + `
	}
}

func (p *Pool) Either(b bool, f func()) { // want Either:"ownership summary"
	if b {
		p.wg.Go(func() { p.log.Info("started"); f() }) // want ` + "`SAFE002: `" + `
	} else {
		p.wg.Go(f) // want ` + "`SAFE002: `" + `
	}
}

type Open struct{ WG sync.WaitGroup }

func (o *Open) Finish() { o.WG.Done() } // want Finish:"ownership summary"

func Start(wg *sync.WaitGroup, f func()) { wg.Go(f) } // want Start:"ownership summary"
func WaitFor(wg *sync.WaitGroup)         { wg.Wait() } // want WaitFor:"ownership summary"

// Cleared is overwritten by another package.
type Cleared struct{ wg sync.WaitGroup }

func (s *Cleared) Go(f func()) { s.wg.Go(f) } // want Go:"ownership summary"
func (s *Cleared) Wait()       { s.wg.Wait() } // want Wait:"ownership summary"

// Reset forgets the goroutines that are running.
type Reset struct{ wg sync.WaitGroup }

func (s *Reset) Go(f func()) { s.wg.Go(f) } // want Go:"ownership summary"
func (s *Reset) Wait()       { s.wg.Wait() } // want Wait:"ownership summary"
func (s *Reset) Reset()      { *s = Reset{} } // want Reset:"ownership summary"

// Wiped, Over and Set are overwritten too, by a builtin or a generic function.
type Wiped struct{ wg sync.WaitGroup }

func (s *Wiped) Go(f func()) { s.wg.Go(f) } // want Go:"ownership summary"
func (s *Wiped) Wait()       { s.wg.Wait() } // want Wait:"ownership summary"
func Wipe(ss []Wiped)        { clear(ss) } // want Wipe:"ownership summary"

type Over struct{ wg sync.WaitGroup }

func (s *Over) Go(f func()) { s.wg.Go(f) } // want Go:"ownership summary"
func (s *Over) Wait()       { s.wg.Wait() } // want Wait:"ownership summary"
func Copy(to, from []Over)  { copy(to, from) } // want Copy:"ownership summary"

type Set struct{ wg sync.WaitGroup }

func (s *Set) Go(f func())  { s.wg.Go(f) } // want Go:"ownership summary"
func (s *Set) Wait()        { s.wg.Wait() } // want Wait:"ownership summary"
func set[T any](p *T, v T)  { *p = v }
func (s *Set) Forget()      { set(s, Set{}) } // want Forget:"ownership summary"
`,
		"a/a.go": `package a

import (
	"context"
	"fmt"
	"io"
	"sync"
	"sync/atomic"

	"h"
)

func direct() {
	var wg sync.WaitGroup
	n := 0
	wg.Go(func() { n++ })
	wg.Wait()
	n++
}

func ok() {
	var wg sync.WaitGroup
	n := 0
	h.Safe(&wg, func() { n++ })
	wg.Wait()
	n++
	h.Outer(&wg, func() { n++ })
	wg.Wait()
	n++
}

func early() {
	var wg sync.WaitGroup
	n := 0
	h.Early(&wg, func() { n++ })
	wg.Wait()
	n++ // want ` + "`SAFE003: `" + `
}

func noAdd() {
	var wg sync.WaitGroup
	n := 0
	h.NoAdd(&wg, func() { n++ })
	wg.Wait()
	n++ // want ` + "`SAFE003: `" + `
}

func strayDone() {
	var wg sync.WaitGroup
	n := 0
	wg.Add(1)
	h.Safe(&wg, func() { n++ })
	wg.Done()
	wg.Done()
	wg.Wait()
	n++ // want ` + "`SAFE003: `" + `
}

func otherGroup() {
	var wg, other sync.WaitGroup
	n := 0
	h.Safe(&wg, func() { n++ })
	other.Wait()
	n++ // want ` + "`SAFE003: `" + `
}

func bare() {
	n := 0
	h.Bare(func() { n++ })
	n++ // want ` + "`SAFE003: `" + `
}

func server(s *h.Server) {
	n := 0
	s.Go(func() { n++ })
	_ = s.Shutdown()
	n++
	s.Go(func() { n++ })
	s.Deferred()
	n++
}

func serverMaybe(s *h.Server) {
	n := 0
	s.Go(func() { n++ })
	s.Maybe(false)
	n++ // want ` + "`SAFE003: `" + `
}

func serverOther(s, t *h.Server) {
	n := 0
	s.Go(func() { n++ })
	_ = t.Shutdown()
	n++ // want ` + "`SAFE003: `" + `
}

func clear(s *h.Cleared) { *s = h.Cleared{} }

func clearedElsewhere(s *h.Cleared) {
	n := 0
	s.Go(func() { n++ })
	clear(s)
	s.Wait()
	n++ // want ` + "`SAFE003: `" + `
}

func wiped() {
	n := 0
	ss := make([]h.Wiped, 1)
	ss[0].Go(func() { n++ })
	h.Wipe(ss)
	ss[0].Wait()
	n++ // want ` + "`SAFE003: `" + `
}

func over(s *h.Over) {
	n := 0
	s.Go(func() { n++ })
	s.Wait()
	n++ // want ` + "`SAFE003: `" + `
}

func forget(s *h.Set) {
	n := 0
	s.Go(func() { n++ })
	s.Forget()
	s.Wait()
	n++ // want ` + "`SAFE003: `" + `
}

func reset(s *h.Reset) {
	n := 0
	s.Go(func() { n++ })
	s.Wait()
	n++ // want ` + "`SAFE003: `" + `
}

// touch: Touch writes the number before it waits.
func touch() {
	n := new(int)
	s := &h.Server{Last: n}
	s.Go(func() { *n++ })
	s.Touch() // want ` + "`SAFE003: `" + `
}

func workers() {
	n := 0
	h.Workers(3, func() { n++ }) // a known miss: many such callbacks take turns in ways that are not seen
}

func claims() {
	in, out := make([]string, 9), make([]string, 9)
	var next atomic.Int64
	h.Workers(3, func() {
		for i := int(next.Add(1)) - 1; i < len(in); i = int(next.Add(1)) - 1 {
			out[i] = in[i]
		}
	})
}

func logged(p *h.Pool) {
	n := 0
	p.Logged(3, func() { n++ })
	p.Wait()
	n++ // want ` + "`SAFE003: `" + `
}

func twice(p *h.Pool) {
	n := 0
	p.Twice(func() { n++ })
	p.Wait()
	n++ // want ` + "`SAFE003: `" + `
}

func released(p *h.Pool) {
	n := 0
	p.Released(3, func() { n++ })
	p.Wait()
	n++ // want ` + "`SAFE003: `" + `
}

func gate(p *h.Pool) {
	n := 0
	p.Gate(3, func() { n++ })
	p.Wait()
	n++ // want ` + "`SAFE003: `" + `
}

func again(p *h.Pool) {
	n := 0
	p.Again(3, func() { n++ })
	p.Wait()
	n++ // want ` + "`SAFE003: `" + `
}

func eachItem(p *h.Pool) {
	n := 0
	p.EachItem(make([]string, 3), func(s string) { n += len(s) })
	p.Wait()
	n++ // want ` + "`SAFE003: `" + `
}

func either(p *h.Pool, b bool) {
	n := 0
	p.Either(b, func() { n++ })
	p.Wait()
	n++ // want ` + "`SAFE003: `" + `
}

// pool: any package may use an exported field, so its count is not relied on.
type pool struct{ h.Open }

func openField(p *h.Open) {
	n := 0
	h.Start(&p.WG, func() { n++ })
	p.WG = sync.WaitGroup{}
	h.WaitFor(&p.WG)
	n++ // want ` + "`SAFE003: `" + `
}

func openFinished(p *pool) {
	n := 0
	h.Start(&p.WG, func() { n++ })
	p.Finish()
	h.WaitFor(&p.WG)
	n++ // want ` + "`SAFE003: `" + `
}

// What the call waits for may still run when the function called reads n.
func readBeforeWait() {
	var wg sync.WaitGroup
	n := new(int)
	wg.Add(1)
	go func(n *int) { defer wg.Done(); *n++ }(n)
	h.ReadAndWait(&wg, n) // want ` + "`SAFE003: `" + `
}

// A function that does more than start its callback, or than wait, is taken for neither, since what it does more may
// use the same memory. That is said of it also where it does not.
// Two callbacks that share memory which one of them writes race with each other as well: that is the SAFE004 at the
// call, and waiting does not help.
func twoShare() {
	var wg sync.WaitGroup
	n := 0
	h.Two(&wg, func() { n++ }, func() { n++ }) // want ` + "`SAFE004: `" + `
	wg.Wait()
	n++ // want ` + "`SAFE003: `" + `
}

func twoApart() {
	var wg sync.WaitGroup
	n, m := 0, 0
	h.Two(&wg, func() { n++ }, func() { m++ })
	wg.Wait()
	n += m // want ` + "`SAFE003: ` `SAFE003: `" + `
}

func thenShares() {
	var wg sync.WaitGroup
	n := 0
	h.StartThen(&wg, func() { n++ }, func() { n++ }) // want ` + "`SAFE004: `" + `
	wg.Wait()
	n++ // want ` + "`SAFE003: `" + `
}

func thenApart() {
	var wg sync.WaitGroup
	n, m := 0, 0
	h.StartThen(&wg, func() { n++ }, func() { m++ })
	wg.Wait()
	n += m // want ` + "`SAFE003: `" + `
}

type stats struct {
	done int
	err  error
}

// One callback only reads what the other writes.
func twoReadOnly() {
	var wg sync.WaitGroup
	st := &stats{}
	h.Two(&wg, func() { st.done++ }, func() { println(st.done) }) // want ` + "`SAFE004: `" + `
	wg.Wait()
	st.done++ // want ` + "`SAFE003: `" + `
}

func twoReadOnlyFirst() {
	var wg sync.WaitGroup
	st := &stats{}
	h.Two(&wg, func() { println(st.done) }, func() { st.done++ }) // want ` + "`SAFE004: `" + `
	wg.Wait()
	st.done++ // want ` + "`SAFE003: `" + `
}

// A literal of the function has what it captured.
func literalWaits() {
	var wg sync.WaitGroup
	n := 0
	finish := func(wg *sync.WaitGroup) { println(n); h.WaitFor(wg) }
	h.Start(&wg, func() { n++ })
	finish(&wg) // want ` + "`SAFE003: `" + `
}

func literalOnlyWaits() {
	var wg sync.WaitGroup
	n := 0
	finish := func(wg *sync.WaitGroup) { h.WaitFor(wg) }
	h.Start(&wg, func() { n++ })
	finish(&wg)
	n++
}

func literalStarts() {
	var wg sync.WaitGroup
	n := 0
	start := func(wg *sync.WaitGroup, f func()) { h.Start(wg, f); n++ } // want ` + "`SAFE003: `" + `
	start(&wg, func() { n++ })
	wg.Wait()
	n++ // want ` + "`SAFE003: `" + `
}

func literalCounts() {
	var wg sync.WaitGroup
	n, m := 0, 0
	start := func(wg *sync.WaitGroup, f func()) { h.Start(wg, f); m++ }
	start(&wg, func() { n++ })
	wg.Wait()
	n += m // want ` + "`SAFE003: `" + `
}

// What a literal called in place does before it waits is looked at in it.
func inPlace() int {
	var st stats
	done := make(chan struct{})
	go func() { defer close(done); st.done = 3 }()
	func(st *stats) {
		<-done
		if st.err != nil {
			st.done = 0
		}
	}(&st)
	return st.done
}

func plain(p *h.Simple) int {
	n := 0
	p.Count(func() { n++ })
	p.Err(func() error { return nil })
	p.Close()
	n++
	p.Count(func() { n++ })
	p.CloseTwice()
	return n
}

func secondThroughAnother(p *h.Pool2) int {
	st := &h.Stats{}
	p.GoWithProgress(func() { st.Done++ }, func() { fmt.Fprintln(io.Discard, st.Done) }) // want ` + "`SAFE004: `" + `
	p.Wait()
	return st.Done // want ` + "`SAFE003: `" + `
}

func pair() int {
	var wg sync.WaitGroup
	st := &h.Stats{}
	h.Pair(&wg, func() { st.Done++ }, func() { fmt.Fprintln(io.Discard, st.Done) }) // want ` + "`SAFE004: `" + `
	wg.Wait()
	return st.Done // want ` + "`SAFE003: `" + `
}

func withContext(ctx context.Context, p *h.Pool2) int {
	st := &h.Stats{}
	p.GoCtx(ctx, func() { st.Done++ })
	p.Wait()
	return st.Done // want ` + "`SAFE003: `" + `
}

func hookInStruct(p *h.Simple) int {
	n := 0
	p.StartHooks(func() { n++ }, h.Hooks{Done: func() { println(n) }})
	p.Close()
	return n // want ` + "`SAFE003: `" + `
}

type report func()

func (r report) Report() { r() } // want Report:"ownership summary"

func hookInInterface(p *h.Simple) int {
	n := 0
	p.StartReport(func() { n++ }, report(func() { println(n) })) // want ` + "`SAFE004: `" + `
	p.Close()
	return n // want ` + "`SAFE003: `" + `
}

func hookOfPool(p *h.Simple) int {
	n := 0
	p.Count(func() { n++ })
	p.CloseHook()
	return n // want ` + "`SAFE003: `" + `
}

func memoryOfPool(p *h.Simple) int {
	n := 0
	p.Count(func() { n++ })
	p.CloseLast()
	return n // want ` + "`SAFE003: `" + `
}

func ownGroup() {
	var wg sync.WaitGroup
	n := 0
	h.Start(&wg, func() { n++ })
	h.WaitFor(&wg)
	n++
}

func workersLocked() {
	var mu sync.Mutex
	n := 0
	h.Workers(3, func() { mu.Lock(); n++; mu.Unlock() })
}

func locked() {
	n := 0
	h.Locked(3, func() { n++ })
}

func serial() {
	n := 0
	h.Serial(3, func() { n++ })
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "h", "a")
}
