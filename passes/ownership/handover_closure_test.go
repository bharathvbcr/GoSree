package ownership

import (
	"slices"
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
)

// TestHandedClosuresAndMethods: a helper of another package hands on a closure, or hands its argument to a method of
// an interface, and a goroutine uses what the closure captured or the argument (handover.go). Functions c.. (closures)
// and e.. (methods, and starters in a third package) have no race, as go test -race confirms, or start nothing for
// certain, or not known which (e27 to e30); those named r.. have one.
func TestHandedClosuresAndMethods(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"handed/lib/l.go": `package lib

import "fmt"

type J struct {
	N, M int
	S    string
}
type Putter interface{ Put(j *J) }
type Trier interface{ Try(j *J) error }
type Life interface {
	Start(j *J)
	Stop(j *J)
}
type PutWait interface {
	Put(j *J)
	Wait()
}

func Run(start func(func()), f func())           { start(f) }
func Run2(start func(func()), f func())          { Run(start, f) }
func RunStop(start func(func()), stop, f func()) { start(f); stop() }
func Call(f func())                              { f() }
func Put(p Putter, j *J)                         { p.Put(j) }
func Put2(p Putter, j *J)                        { Put(p, j) }
func PutG[T Putter](p T, j *J)                   { p.Put(j) }
func Try(p Trier, j *J) error {
	if err := p.Try(j); err != nil {
		return fmt.Errorf("try: %w", err)
	}
	return nil
}
func Cycle(l Life, j *J)         { l.Start(j); l.Stop(j) }
func PutAndWait(p PutWait, j *J) { p.Put(j); p.Wait() }
func Apply(f func(*J), j *J)     { f(j) }
func Maybe(b bool, p Putter, j *J) {
	if b {
		p.Put(j)
	}
}
func Apply2(f func(j, k *J), j, k *J) { f(j, k) }
func Many(p, q Putter, j *J) { p.Put(j); q.Put(j) }
`,
		"handed/own/o.go": `package own

import (
	"errors"
	"sync"

	"handed/lib"
)

type Own struct{ WG *sync.WaitGroup }

func (o Own) Put(j *lib.J) { o.WG.Add(1); go func() { defer o.WG.Done(); j.N++ }() }

type Pool struct {
	WG     sync.WaitGroup
	Closed bool
	mu     sync.Mutex
}

func (p *Pool) Put(j *lib.J)   { p.WG.Add(1); go func() { defer p.WG.Done(); j.N++ }() }
func (p *Pool) Start(j *lib.J) { p.Put(j) }
func (p *Pool) Stop(j *lib.J)  { p.WG.Wait() }
func (p *Pool) Wait()          { p.WG.Wait() }
func (p *Pool) Try(j *lib.J) error {
	if p.Closed {
		return errors.New("closed")
	}
	p.Put(j)
	return nil
}

type Sync struct{ WG sync.WaitGroup }

func (s *Sync) Put(j *lib.J) { s.WG.Go(func() { j.N++ }); s.WG.Wait() }

type Serial struct{ WG sync.WaitGroup }

func (s *Serial) Put(j *lib.J) { s.WG.Wait(); s.WG.Go(func() { j.N++ }) }

type Quiet struct{ WG sync.WaitGroup }

func (s *Quiet) Put(j *lib.J) { s.WG.Go(func() { _ = j.S; println(j.M) }) }

func finish(j *lib.J)      { WG.Wait() }
func StartFinish(j *lib.J) { WG.Go(func() { j.N++ }); finish(j) }

type Finishing struct{ WG sync.WaitGroup }

func (s *Finishing) Put(j *lib.J)    { s.WG.Go(func() { j.N++ }); s.finish(j) }
func (s *Finishing) finish(j *lib.J) { s.WG.Wait() }

var WG sync.WaitGroup

func Start(j *lib.J)  { WG.Go(func() { j.N++ }) }
func StartF(f func()) { WG.Go(f) }
func Start2(j, k *lib.J) { WG.Go(func() { k.N++; println(j.M) }) }
func StartMaybe(j *lib.J, b bool) {
	if b {
		Start(j)
	}
}
`,
		"handed/user/a.go": `package user

import (
	"strings"
	"sync"

	"handed/lib"
	"handed/own"
)

type J = lib.J

var wg sync.WaitGroup

func start(f func())     { wg.Go(f) }
func start2(f func())    { wg.Add(1); go func() { defer wg.Done(); f() }() } // want "SAFE002"
func startWait(f func()) { wg.Go(f); wg.Wait() }
func serial(f func())    { wg.Wait(); wg.Go(f) }
func now(f func())       { f() }
func never(f func())     {}

type job struct {
	J
	k int
}

func (j *job) work()  { j.N++ }
func (j *job) read()  { println(j.M) }
func (j job) copied() { println(j.N) }

func c01() int { n := 0; lib.Run(start, func() { n++ }); wg.Wait(); return n }
func c02() int { n, d := 0, make(chan int); lib.Run(start, func() { n++; close(d) }); <-d; return n }
func c03() int { n := 0; lib.Run(startWait, func() { n++ }); return n }
func c04() int { n := 0; lib.Run(now, func() { n++ }); return n }
func c05() int { n := 0; lib.Run(never, func() { n++ }); return n }
func c06() int { n := 0; lib.Call(func() { n++ }); return n }
func c07() int { n := 0; lib.RunStop(start, wg.Wait, func() { n++ }); return n }
func c08() int { n, m := 0, 0; lib.Run(start, func() { n++ }); m++; wg.Wait(); return n + m }
func c09()     { j := &J{}; lib.Run(start, func() { j.N++ }); j.M++; wg.Wait() }
func c10()     { j := &J{}; lib.Run(start, func() { println(j.N) }); println(j.N); wg.Wait() }
func c11()     { j := &J{}; lib.Run(start, func() { j := &J{}; j.N++ }); j.N++; wg.Wait() }
func c12() {
	for i := 0; i < 3; i++ {
		n := i
		lib.Run(start, func() { println(n) })
	}
	wg.Wait()
}
func c13() {
	n := 0
	for range 3 {
		lib.Run(serial, func() { n++ })
	}
	wg.Wait()
}
func c14()         { n := 0; lib.Run(serial, func() { n++ }); lib.Run(serial, func() { n++ }); wg.Wait() }
func c15() (n int) { defer wg.Wait(); lib.Run(start, func() { n++ }); return }
func c16(b bool) {
	n := 0
	lib.Run(start, func() {
		if b {
			n++
		}
	})
	if !b {
		n++
	}
	wg.Wait()
}
func c17(b bool) {
	n := 0
	if b {
		lib.Run(start, func() { n++ })
	} else {
		n++
	}
	wg.Wait()
}
func c18() {
	var mu sync.Mutex
	n := 0
	lib.Run(start, func() { mu.Lock(); n++; mu.Unlock() })
	mu.Lock()
	n++
	mu.Unlock()
	wg.Wait()
}
func c19() { j := &job{}; lib.Run(start, j.work); j.k++; j.M = 2; wg.Wait() }
func c20() { j := &job{}; lib.Run(start, j.copied); j.N++; wg.Wait() }
func c21() { j := &job{}; lib.Run(start, j.read); println(j.M); j.N++; wg.Wait() }
func c22() {
	a, b := &J{}, &J{}
	j := a
	lib.Run(start, func() { a.N++ })
	j = b
	j.N++
	wg.Wait()
}
func c23() {
	r := make(chan int)
	n := 0
	lib.Run(start, func() { <-r; n++ })
	n = 1
	r <- 0
	wg.Wait()
}
func c24() {
	n := 0
	f := func() { n++ }
	g := func() {}
	if len(strings.Fields("a")) == 1 {
		f = g
	}
	lib.Run(start, f)
	n++
	wg.Wait()
}
func c25() { s := []int{1, 2}; lib.Run(start, func() { s[0]++ }); s[1]++; wg.Wait() }
func c26() { n := 0; lib.Run(start2, func() { defer func() { n++ }() }); wg.Wait(); n++ }
func c27() { n := 0; lib.Run2(startWait, func() { n++ }); n++ }
func c28() { x := &J{}; y := x; lib.Run(start, func() { y = &J{}; y.N = 2 }); x.N = 3; wg.Wait() }
func c29() { n := 0; lib.Run(own.StartF, func() { n++ }); own.WG.Wait(); n++ }
func c30() { n := 0; _ = func() { lib.Run(start, func() { n++ }) }; n++ }

func e01() { j, o := &J{}, own.Own{WG: &wg}; lib.Put(o, j); wg.Wait(); j.N++ }
func e02() { j, p := &J{}, &own.Pool{}; lib.Put(p, j); p.WG.Wait(); j.N++ }
func e03() { j, p := &J{}, &own.Pool{}; lib.Cycle(p, j); j.N++ }
func e04() { j, p := &J{}, &own.Pool{}; lib.PutAndWait(p, j); j.N++ }
func e05() { j, p := &J{}, &own.Sync{}; lib.Put(p, j); j.N++ }
func e06() { j, p := &J{}, &own.Serial{}; lib.Put(p, j); lib.Put(p, j); p.WG.Wait() }
func e07() { j, p := &J{}, &own.Quiet{}; lib.Put(p, j); println(j.M); j.N++; p.WG.Wait() }
func e08() {
	j, p := &J{}, &own.Pool{Closed: true}
	if err := lib.Try(p, j); err != nil {
		j.N++
	}
	p.Wait()
}
func e09() { j, p := &J{}, &own.Pool{Closed: true}; _ = lib.Try(p, j); j.N++; p.Wait() }
func e10() { j, p := &J{}, &own.Pool{}; lib.Maybe(false, p, j); j.N++ }
func e11(b bool) {
	j := &J{}
	var p lib.Putter = &own.Pool{}
	if b {
		p = &own.Sync{}
	}
	lib.Put(p, j)
	if b {
		j.N++
	} else {
		p.(*own.Pool).Wait()
	}
}
func e12()             { j, p := &J{}, &own.Pool{}; lib.Put(p, j); j.M++; j.S = "x"; p.Wait() }
func e13()             { j, k, p := &J{}, &J{}, &own.Pool{}; lib.Put(p, j); k.N++; p.Wait() }
func e14()             { j, p := &J{}, &own.Pool{}; lib.PutG(p, j); p.Wait(); j.N++ }
func e15()             { j, p := &J{}, &own.Pool{}; lib.Many(p, &own.Quiet{}, j); p.Wait(); j.N++ }
func e16()             { j := &J{}; lib.Apply(own.Start, j); own.WG.Wait(); j.N++ }
func e17()             { j := &J{}; lib.Apply(own.Start, j); j.M++; own.WG.Wait() }
func e18()             { j := &J{}; lib.Apply(func(j *J) { own.StartMaybe(j, false) }, j); j.N++ }
func e19(p lib.Putter) { j := &J{}; lib.Put(p, j); j.N++ }
func e20()             { j, p := &J{}, &own.Pool{}; lib.Many(&own.Quiet{}, p, j); p.Wait() }
func e21()             { j := J{}; p := &own.Pool{}; lib.Put(p, &j); j.M++; p.Wait() }
func e22() (j J)       { p := &own.Pool{}; defer p.Wait(); lib.Put(p, &j); return j }

func e26(b bool) {
	j, q := &J{}, &own.Pool{}
	var p lib.Putter = &own.Sync{}
	if b {
		p = q
	}
	lib.Put(p, j)
	if !b {
		j.N++
	}
	q.Wait()
}
func e28(b bool) {
	j, q := &J{}, &own.Pool{}
	var p lib.Putter = q
	if b {
		p = &own.Sync{}
	}
	lib.Put(p, j)
	j.N++
	q.Wait()
}
func e27(b bool) {
	j, q := &J{}, &own.Pool{}
	var p lib.Putter = &own.Sync{}
	if b {
		p = q
	}
	lib.Put(p, j)
	j.M++
	j.N++
	q.Wait()
}
func e25() {
	j, k := &J{}, &J{}
	lib.Apply2(own.Start2, j, k)
	j.N++
	k.M++
	own.WG.Wait()
}
func r21() {
	j, k := &J{}, &J{}
	lib.Apply2(own.Start2, j, k)
	k.N++ // want "SAFE003: .* on a goroutine"
}
func e29(b bool, q lib.Putter) {
	j := &J{}
	var p lib.Putter = &own.Pool{}
	if b {
		p = q
	}
	lib.Put(p, j)
	j.N++
}
func e30(b bool, g func(func())) {
	n, f := 0, start
	if b {
		f = g
	}
	lib.Run(f, func() { n++ })
	n++
}
func e31()                { j := &J{}; lib.Apply(own.StartFinish, j); j.N++ }
func e32()                { j, p := &J{}, &own.Finishing{}; lib.Put(p, j); j.N++ }
func startGo(f func())    { wg.Go(f) }
func r22()                { n := 0; lib.Run(startGo, func() { n++ }); n++ } // want "SAFE003: .* on a goroutine"
func r23()                { n := 0; lib.Run(func(f func()) { wg.Go(f) }, func() { n++ }); n++ } // want "SAFE003: .* on a goroutine"
func r01()     { n := 0; lib.Run(start, func() { n++ }); n++ } // want "SAFE003: .* on a goroutine"
func r02() int { n := 0; lib.Run(start2, func() { n++ }); return n } // want "SAFE003: .* on a goroutine"
func r03()     { j := &J{}; lib.Run(start, func() { j.N++ }); j.N = 1 } // want "SAFE003: .* on a goroutine"
func r04()     { j := &job{}; lib.Run(start, j.work); j.N = 1 } // want "SAFE003: .* on a goroutine"
func r05()     { n := 0; lib.Run2(start, func() { n++ }); n++ } // want "SAFE003: .* on a goroutine"
func r06()     { var j J; lib.Run(start, func() { j.N++ }); j.N++ } // want "SAFE003: .* on a goroutine"
func r07()     { n := 0; lib.Run(own.StartF, func() { n++ }); n++ } // want "SAFE003: .* on a goroutine"
func r08()     { n := 0; lib.Run(start, func() { n++ }); lib.Run(start, func() { n++ }) } // want "SAFE003: .* on a goroutine"
func r09()     { j := &J{}; lib.Put(own.Own{WG: &wg}, j); j.N++ } // want "SAFE003: .* on a goroutine"
func r10()     { j, p := &J{}, &own.Pool{}; lib.Put(p, j); j.N++ } // want "SAFE003: .* on a goroutine"
func r11()     { j, p := &J{}, &own.Pool{}; lib.Put2(p, j); println(j.N) } // want "SAFE003: .* on a goroutine"
func r12() {
	j, p := &J{}, &own.Pool{}
	if err := lib.Try(p, j); err != nil {
		return
	}
	j.N++ // want "SAFE003: .* on a goroutine"
}
func r13()     { j := &J{}; lib.Apply(own.Start, j); j.N++ } // want "SAFE003: .* on a goroutine"
func r14()     { j := &J{}; lib.Apply((&own.Pool{}).Put, j); j.N++ } // want "SAFE003: .* on a goroutine"
func r15()     { j, p := &J{}, &own.Pool{}; lib.PutG(p, j); j.N++ } // want "SAFE003: .* on a goroutine"
func r16()     { j, p := &J{}, &own.Pool{}; lib.Put(p, j); lib.Put(p, j) } // want "SAFE003: .* on a goroutine"
func r17(j *J) { lib.Run(start, func() { j.N++ }); j.N = 1 } // want "SAFE003: .* on a goroutine"

type wrap struct {
	Name string
	own.Pool
}
type wrapN struct {
	N int
	J
}

var gate = make(chan int)

func startLate(f func())           { wg.Go(func() { <-gate; f() }) } // want "SAFE002"
func startG[T any](f func(T), v T) { wg.Go(func() { f(v) }) } // want "SAFE002"
func startSelf(f func())           { wg.Go(func() { f() }); f2 := f; _ = f2 } // want "SAFE002" "SAFE003"

func e23() { j, p := &J{}, &wrap{}; lib.Put(p, j); p.Name = "x"; p.Wait(); j.N++ }
func e24() { j, p := &wrapN{}, &wrap{}; lib.Put(p, &j.J); j.N++; p.Wait() }
func c31() { n := 0; lib.Run(startLate, func() { n++ }); n++; gate <- 0; wg.Wait() }
func c32() {
	n := 0
	func() { defer func() { _ = recover() }(); lib.Run(func(f func()) { panic("x") }, func() { n++ }) }()
	n++
}
func c33() {
	var s []int
	lib.Run(start, func() { t := append(s, 1); t[0] = 2 })
	println(len(s))
	wg.Wait()
}
func c34() {
	m := map[int]int{}
	lib.Run(start, func() { k := map[int]int{}; k[1] = 2 })
	m[1] = 1
	wg.Wait()
}
func c35() {
	n := 0
	f := func() { n++ }
	f()
	lib.Run(start, func() {})
	f()
	wg.Wait()
}
func c36() {
	n := 0
	lib.Run(start, func() {
		if n := 1; n > 0 {
			n++
		}
	})
	n++
	wg.Wait()
}
func c37() { n := 0; lib.Run(func(f func()) { wg.Go(func() {}) }, func() { n++ }); n++; wg.Wait() }
func c38() {
	n := 0
	lib.Run(func(f func()) { wg.Go(func() { g := f; _ = g }) }, func() { n++ }) // want "SAFE002"
	n++
	wg.Wait()
}
func c39() { a := [2]int{}; lib.Run(start, func() { a[0]++ }); a[1]++; wg.Wait() }
func c40() {
	n := 0
	var once sync.Once
	f := func() { once.Do(func() { n++ }) }
	lib.Run(start, f)
	once.Do(func() { n++ })
	wg.Wait()
	n++
}
func r18() { j, p := &J{}, &wrap{}; lib.Put(p, j); j.N++ } // want "SAFE003: .* on a goroutine"
func r19() { n := 0; lib.Run(startSelf, func() { n++ }); n++ } // want "SAFE003: .* on a goroutine"

// The address of a field is another value each time it is taken, so this race is missed.
func m01() { j, p := &wrapN{}, &wrap{}; lib.Put(p, &j.J); j.J.N++ }
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "handed/user")
}

// Nothing races on an argument that is safe to share, so it is not recorded, as for the string of io.WriteString.
func TestHandoverOfSharedValueIsNotExported(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"hos/s.go": `package hos

type W interface{ Write(n string, b []byte) }

func Both(w W, n string, b []byte) { w.Write(n, b) }
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	var got []handover
	for _, r := range analysistest.Run(quiet{}, dir, Analyzer, "hos") {
		for obj, facts := range r.Facts {
			for _, f := range facts {
				if f, ok := f.(*FuncFact); ok && obj != nil && obj.Name() == "Both" {
					got = f.Handovers
				}
			}
		}
	}
	if want := []handover{{target: 0, slot: 2, arg: 2, method: "Write"}}; !slices.Equal(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

// quiet takes the complaints about facts that have no want comment.
type quiet struct{}

func (quiet) Errorf(string, ...any) {}
