package ownership

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
)

// handedLib has helpers that hand on what they are given, handedOwn what starts goroutines.
const (
	handedLib = `package lib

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
`
	handedOwn = `package own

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
`
)

// TestHandedClosuresAndMethods: a helper of another package hands on a closure, or hands its argument to a method of
// an interface, and a goroutine uses what the closure captured or the argument (handover.go). Functions c.. (closures)
// and e.. (methods, and starters in a third package) have no race, as go test -race confirms, or start nothing for
// certain; those named r.. have one. e27 to e30 race for one value of b, and only the rule for moves (forwarded.go)
// says so: of e30 the race is missed.
//
// Where any other of c.. or e.. has a want, the report is false and known to be: the starter is in a
// third package, and so the rule for moves cannot see its body to learn that it is waited for, that it
// uses another part, or that it did not start.
func TestHandedClosuresAndMethods(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"handed/lib/l.go": handedLib,
		"handed/own/o.go": handedOwn,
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
func c29() { n := 0; lib.Run(own.StartF, func() { n++ }); own.WG.Wait(); n++ } // want "SAFE003: .* a goroutine started by .* via "
func c30() { n := 0; _ = func() { lib.Run(start, func() { n++ }) }; n++ }

func e01() { j, o := &J{}, own.Own{WG: &wg}; lib.Put(o, j); wg.Wait(); j.N++ } // want "SAFE003: .* to a goroutine via"
func e02() { j, p := &J{}, &own.Pool{}; lib.Put(p, j); p.WG.Wait(); j.N++ } // want "SAFE003: .* to a goroutine via"
func e03() { j, p := &J{}, &own.Pool{}; lib.Cycle(p, j); j.N++ } // want "SAFE003: .* to a goroutine via"
func e04() { j, p := &J{}, &own.Pool{}; lib.PutAndWait(p, j); j.N++ } // want "SAFE003: .* to a goroutine via"
func e05() { j, p := &J{}, &own.Sync{}; lib.Put(p, j); j.N++ }
func e06() { j, p := &J{}, &own.Serial{}; lib.Put(p, j); lib.Put(p, j); p.WG.Wait() }
func e07() { j, p := &J{}, &own.Quiet{}; lib.Put(p, j); println(j.M); j.N++; p.WG.Wait() }
func e08() {
	j, p := &J{}, &own.Pool{Closed: true}
	if err := lib.Try(p, j); err != nil {
		j.N++ // want "SAFE003: .* to a goroutine via"
	}
	p.Wait()
}
func e09() { j, p := &J{}, &own.Pool{Closed: true}; _ = lib.Try(p, j); j.N++; p.Wait() } // want "SAFE003: .* to a goroutine via"
func e10() { j, p := &J{}, &own.Pool{}; lib.Maybe(false, p, j); j.N++ } // want "SAFE003: .* to a goroutine via"
func e11(b bool) {
	j := &J{}
	var p lib.Putter = &own.Pool{}
	if b {
		p = &own.Sync{}
	}
	lib.Put(p, j)
	if b {
		j.N++ // want "SAFE003: .* to a goroutine via"
	} else {
		p.(*own.Pool).Wait()
	}
}
func e12()             { j, p := &J{}, &own.Pool{}; lib.Put(p, j); j.M++; j.S = "x"; p.Wait() } // want "SAFE003: .* to a goroutine via"
func e13()             { j, k, p := &J{}, &J{}, &own.Pool{}; lib.Put(p, j); k.N++; p.Wait() }
func e14()             { j, p := &J{}, &own.Pool{}; lib.PutG(p, j); p.Wait(); j.N++ }
func e15()             { j, p := &J{}, &own.Pool{}; lib.Many(p, &own.Quiet{}, j); p.Wait(); j.N++ } // want "SAFE003: .* to a goroutine via"
func e16()             { j := &J{}; lib.Apply(own.Start, j); own.WG.Wait(); j.N++ }
func e17()             { j := &J{}; lib.Apply(own.Start, j); j.M++; own.WG.Wait() }
func e18()             { j := &J{}; lib.Apply(func(j *J) { own.StartMaybe(j, false) }, j); j.N++ }
func e19(p lib.Putter) { j := &J{}; lib.Put(p, j); j.N++ }
func e20()             { j, p := &J{}, &own.Pool{}; lib.Many(&own.Quiet{}, p, j); p.Wait() }
func e21()             { j := J{}; p := &own.Pool{}; lib.Put(p, &j); j.M++; p.Wait() } // want "SAFE003: .* to a goroutine via"
func e22() (j J)       { p := &own.Pool{}; defer p.Wait(); lib.Put(p, &j); return j } // want "SAFE003: .* to a goroutine via"

func e26(b bool) {
	j, q := &J{}, &own.Pool{}
	var p lib.Putter = &own.Sync{}
	if b {
		p = q
	}
	lib.Put(p, j)
	if !b {
		j.N++ // want "SAFE003: .* to a goroutine via"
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
	j.N++ // want "SAFE003: .* a goroutine"
	q.Wait()
}
func e27(b bool) {
	j, q := &J{}, &own.Pool{}
	var p lib.Putter = &own.Sync{}
	if b {
		p = q
	}
	lib.Put(p, j)
	j.M++ // want "SAFE003: .* a goroutine"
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
	k.N++ // want "SAFE003: .* a goroutine"
}
func e29(b bool, q lib.Putter) {
	j := &J{}
	var p lib.Putter = &own.Pool{}
	if b {
		p = q
	}
	lib.Put(p, j)
	j.N++ // want "SAFE003: .* a goroutine"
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
func r22()                { n := 0; lib.Run(startGo, func() { n++ }); n++ } // want "SAFE003: .* a goroutine"
func r23()                { n := 0; lib.Run(func(f func()) { wg.Go(f) }, func() { n++ }); n++ } // want "SAFE003: .* a goroutine"
func r01()     { n := 0; lib.Run(start, func() { n++ }); n++ } // want "SAFE003: .* a goroutine"
func r02() int { n := 0; lib.Run(start2, func() { n++ }); return n } // want "SAFE003: .* a goroutine"
func r03()     { j := &J{}; lib.Run(start, func() { j.N++ }); j.N = 1 } // want "SAFE003: .* a goroutine"
func r04()     { j := &job{}; lib.Run(start, j.work); j.N = 1 } // want "SAFE003: .* a goroutine"
func r05()     { n := 0; lib.Run2(start, func() { n++ }); n++ } // want "SAFE003: .* a goroutine"
func r06()     { var j J; lib.Run(start, func() { j.N++ }); j.N++ } // want "SAFE003: .* a goroutine"
func r07()     { n := 0; lib.Run(own.StartF, func() { n++ }); n++ } // want "SAFE003: .* a goroutine"
func r08()     { n := 0; lib.Run(start, func() { n++ }); lib.Run(start, func() { n++ }) } // want "SAFE003: .* a goroutine"
func r09()     { j := &J{}; lib.Put(own.Own{WG: &wg}, j); j.N++ } // want "SAFE003: .* a goroutine"
func r10()     { j, p := &J{}, &own.Pool{}; lib.Put(p, j); j.N++ } // want "SAFE003: .* a goroutine"
func r11()     { j, p := &J{}, &own.Pool{}; lib.Put2(p, j); println(j.N) } // want "SAFE003: .* a goroutine"
func r12() {
	j, p := &J{}, &own.Pool{}
	if err := lib.Try(p, j); err != nil {
		return
	}
	j.N++ // want "SAFE003: .* a goroutine"
}
func r13()     { j := &J{}; lib.Apply(own.Start, j); j.N++ } // want "SAFE003: .* a goroutine"
func r14()     { j := &J{}; lib.Apply((&own.Pool{}).Put, j); j.N++ } // want "SAFE003: .* a goroutine"
func r15()     { j, p := &J{}, &own.Pool{}; lib.PutG(p, j); j.N++ } // want "SAFE003: .* a goroutine"
func r16()     { j, p := &J{}, &own.Pool{}; lib.Put(p, j); lib.Put(p, j) } // want "SAFE003: .* a goroutine"
func r17(j *J) { lib.Run(start, func() { j.N++ }); j.N = 1 } // want "SAFE003: .* a goroutine"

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

func e23() { j, p := &J{}, &wrap{}; lib.Put(p, j); p.Name = "x"; p.Wait(); j.N++ } // want "SAFE003: .* to a goroutine via"
func e24() { j, p := &wrapN{}, &wrap{}; lib.Put(p, &j.J); j.N++; p.Wait() } // want "SAFE003: .* to a goroutine via"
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
func r18() { j, p := &J{}, &wrap{}; lib.Put(p, j); j.N++ } // want "SAFE003: .* a goroutine"
func r19() { n := 0; lib.Run(startSelf, func() { n++ }); n++ } // want "SAFE003: .* a goroutine"

func r20() { j, p := &wrapN{}, &wrap{}; lib.Put(p, &j.J); j.J.N++ } // want "SAFE003: .* a goroutine"
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "handed/user")
}

// TestHandedFieldAddress: a helper of another package hands on the address of a field or of an element, or one is
// taken on the way, and the caller uses the whole of it or the same part (rootOf). Functions c.. have no race, as
// go test -race confirms; those named r.. have one. A want of one of c.. is a false report, as above.
func TestHandedFieldAddress(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"handed/lib/l.go": handedLib,
		"handed/own/o.go": handedOwn,
		"handed/gen/l.go": `package gen

func Apply[T any](f func(*T), v *T) { f(v) }
`,
		"handed/fields/a.go": `package fields

import (
	"sync"

	"handed/lib"
	"handed/own"
	"handed/gen"
)

type J = lib.J

var wg sync.WaitGroup

func start(f func()) { wg.Go(f) }

type K struct{ N, M int }

func (k *K) bump()  { k.N++ }
func (k *K) mbump() { k.M++ }

type W struct {
	K
	J  J
	J2 J
	P  *J
	A  [2]J
	B  [2]J
	S  []J
	N  int
}

func startW(w *W)   { wg.Go(func() { w.J.N++ }) } // want "SAFE002"
func startIn(w *W)  { own.Start(&w.J) }
func startIn2(w *W) { startJ(&w.J2) }
func startJ(j *J)   { wg.Go(func() { j.N++ }) } // want "SAFE002"
func startK(k *K)   { wg.Go(func() { k.bump() }) } // want "SAFE002"
func startP(w *W)   { wg.Go(w.bump) } // want "SAFE002"
func (k *K) start() { wg.Go(func() { k.N++ }) } // want "SAFE002"
func set(j *J)      { j.N = 1 }
func setM(j *J)     { j.M = 1 }
func get(w *W) int  { return w.J.N }
func newW() *W      { return &W{P: &J{}, S: make([]J, 2)} }

func c01() {
	w, p := newW(), &own.Pool{}
	lib.Put(p, &w.J)
	w.J.M++ // want "SAFE003: .* to a goroutine via"
	w.N++
	w.J2.N++
	p.Wait()
	w.J.N++
}
func c02() {
	w, p := newW(), &own.Pool{}
	lib.Put(p, &w.J)
	setM(&w.J) // want "SAFE003: .* to a goroutine via"
	set(&w.J2)
	w.bump()
	p.Wait()
}
func c03() { w, p := newW(), &own.Pool{}; lib.Put(p, &w.A[0]); w.A[1].N++; w.B[0].N++; p.Wait() } // want "SAFE003: .* to a goroutine via"
func c04() { w, p := newW(), &own.Pool{}; lib.Put(p, w.P); w.P = &J{}; w.P.N++; p.Wait() } // want "SAFE003: .* to a goroutine via"
func c05() { w, p := newW(), &own.Pool{}; lib.Put(p, &w.J); w = newW(); w.J.N++; p.Wait() }
func c06() {
	w, p := newW(), &own.Pool{}
	lib.Put(p, &w.S[0])
	w.S = make([]J, 2) // want "SAFE003: .* to a goroutine via"
	w.S[0].N++
	p.Wait()
}
func c07() {
	w, p := newW(), &own.Pool{}
	for i := range w.S {
		lib.Put(p, &w.S[i]) // want "SAFE003: .* to a goroutine via"
	}
	p.Wait()
}
func c08() {
	w, p := newW(), &own.Pool{}
	i := 0
	lib.Put(p, &w.S[i])
	i++
	w.S[i].N++ // want "SAFE003: .* to a goroutine via"
	p.Wait()
}
func c09() {
	var w W
	p := &own.Pool{}
	lib.Put(p, &w.J)
	w.J2 = J{} // want "SAFE003: .* to a goroutine via"
	w.N = w.J.M
	p.Wait()
}
func c10() {
	w := newW()
	lib.Run(start, w.bump)
	w.mbump()
	w.N++
	w.J.N++
	wg.Wait()
}
func c11() {
	w := newW()
	j := &w.J
	lib.Run(start, func() { j.N++ })
	w.J.M++
	w.J2.N++
	wg.Wait()
}
func c12() { w := newW(); lib.Apply(startJ, &w.J); w.J2.N++; wg.Wait(); w.J.N++ }
func c13() {
	ws := []*W{newW(), newW()}
	for _, w := range ws {
		lib.Apply(startJ, &w.J)
		w.J.M++
	}
	wg.Wait()
}
func c14() {
	s := make([]J, 2)
	lib.Apply(startJ, &s[0])
	s[1].N++
	wg.Wait()
}
func c15() { w := newW(); f := func(w *W) { w.J.N++ }; lib.Apply(startJ, &w.J); wg.Wait(); f(w) }
func c16() { w, p := newW(), &own.Sync{}; lib.Put(p, &w.J); w.J.N++ }
func c17() {
	w, p := newW(), &own.Pool{}
	lib.Put(p, &w.J)
	_ = &w.J // want "SAFE003: .* to a goroutine via"
	q := &w.J.M
	*q = 1
	p.Wait()
}
func c18() {
	w, p := newW(), &own.Pool{}
	lib.Put(p, &w.J)
	lib.Put(p, &w.J2) // want "SAFE003: .* to a goroutine via"
	lib.Put(p, &w.A[0]) // want "SAFE003: .* to a goroutine via"
	lib.Put(p, &w.A[1]) // want "SAFE003: .* to a goroutine via"
	p.Wait()
}
func c19(b bool) {
	w, v, p := newW(), newW(), &own.Pool{}
	x := w
	if b {
		x = v
	}
	lib.Put(p, &x.J)
	if b {
		w.J.N++ // want "SAFE003: .* to a goroutine via"
	} else {
		v.J.N++ // want "SAFE003: .* to a goroutine via"
	}
	p.Wait()
}
func c20()         { s := make([]J, 2); t := s[1:]; lib.Apply(startJ, &s[0]); t[0].N++; wg.Wait() }
func c21()         { w := newW(); gen.Apply(startW2, w); w.J2.M++; w.J.N++; wg.Wait() }
func c22()         { w := newW(); old := *w; lib.Apply(startJ, &w.J); old.J.N++; wg.Wait() }
func c23()         { w := newW(); j := w.J; lib.Apply(startJ, &w.J); j.N++; wg.Wait() }
func c24()         { w := newW(); lib.Apply(startJ, w.P); w.P, w.J.N = nil, 1; wg.Wait() }
func startW2(w *W) { startJ(&w.J2) }

func r01()     { w, p := newW(), &own.Pool{}; lib.Put(p, &w.J); w.J.N++ } // want "SAFE003: .* a goroutine"
func r02()     { w, p := newW(), &own.Pool{}; lib.Put(p, &w.J); set(&w.J) } // want "SAFE003: .* a goroutine"
func r03() int { w, p := newW(), &own.Pool{}; lib.Put(p, &w.J); return get(w) } // want "SAFE003: .* a goroutine"
func r04()     { w, p := newW(), &own.Pool{}; lib.Put(p, &w.J); w.J = J{} } // want "SAFE003: .* a goroutine"
func r05()     { w, p := newW(), &own.Pool{}; lib.Put(p, &w.J); *w = W{} } // want "SAFE003: .* a goroutine"
func r06()     { var w W; p := &own.Pool{}; lib.Put(p, &w.J); w.J.N++ } // want "SAFE003: .* a goroutine"
func r07()     { w, p := newW(), &own.Pool{}; lib.Put(p, &w.A[1]); w.A[1].N++ } // want "SAFE003: .* a goroutine"
func r08()     { w := newW(); lib.Run(start, w.bump); w.K.N++ } // want "SAFE003: .* a goroutine"
func r09()     { w := newW(); lib.Run(start, w.bump); w.bump() } // want "SAFE003: .* a goroutine"
func r10()     { w := newW(); j := &w.J; lib.Run(start, func() { j.N++ }); w.J.N++ } // want "SAFE003: .* a goroutine"
func r11()     { w := newW(); gen.Apply(startIn, w); w.J.N++ } // want "SAFE003: .* a goroutine"
func r12()     { w := newW(); gen.Apply(startIn2, w); w.J2.N++ } // want "SAFE003: .* a goroutine"
func r13()     { w := newW(); gen.Apply((*W).start, w); w.N, w.K.N = 1, 2 } // want "SAFE003: .* a goroutine"
func r14()     { w := newW(); lib.Apply(startJ, &w.J); lib.Apply(startJ, &w.J) } // want "SAFE003: .* a goroutine"
func r15()     { w := newW(); gen.Apply(startW, w); lib.Apply(startJ, &w.J) } // want "SAFE003: .* a goroutine"
func r16()     { s := make([]J, 2); lib.Apply(startJ, &s[0]); s[0].N++ } // want "SAFE003: .* a goroutine"
func r17()     { w := newW(); lib.Apply(startJ, &w.J); func() { w.J.N++ }() } // want "SAFE003: .* a goroutine"
func r18()     { w := newW(); lib.Run(start, func() { set(&w.J) }); w.J.N++ } // want "SAFE003: .* a goroutine"
func r19()     { w := newW(); gen.Apply(startP, w); w.bump() } // want "SAFE003: .* a goroutine"
func r20()     { w := newW(); lib.Apply(startJ, &w.J); j := &w.J; f := func() { j.N++ }; f() } // want "SAFE003: .* a goroutine"

func c34() { w := newW(); gen.Apply((*W).start, w); w.M++; w.N++; w.J.N++; wg.Wait() }

func read(j *J) int       { return j.N }
func startRead(w *W)      { wg.Go(func() { println(read(&w.J)) }) } // want "SAFE002"
func startBoth(w *W)      { wg.Go(func() { set(&w.J); set(&w.J2) }) } // want "SAFE002"
func c35()                { w := newW(); gen.Apply(startRead, w); println(w.J.N, read(&w.J)); wg.Wait() }
func c36()                { w, i := newW(), len(newW().S)-1; lib.Apply(startJ, &w.A[i]); w.K.N++; wg.Wait() }
func c37()                { w := newW(); gen.Apply(startBoth, w); w.J2.M++; w.A[0].N++; wg.Wait() }
func r26() { w := newW(); gen.Apply(startBoth, w); w.J2.N++ } // want "SAFE003: .* a goroutine"
func r27() { var v, w W; lib.Apply(startJ, &w.J); func() { v.N++; w.J.N++ }() } // want "SAFE003: .* a goroutine"

type Deep struct {
	W
	In struct{ J, Q J }
	E  *K
}
type like W

func newDeep() *Deep { return &Deep{W: *newW(), E: &K{}} }

func c25() {
	d := newDeep()
	lib.Apply(startJ, &d.In.J)
	d.In.Q.N++
	d.J.N++
	d.W.J2.N++
	wg.Wait()
}
func c26() {
	d := newDeep()
	lib.Run(start, d.E.bump)
	d.K.N++
	d.E.M++
	d.E = nil
	wg.Wait()
}
func c27() { d := newDeep(); lib.Apply(startJ, &d.W.J); d.In.J.N++; d.J.M++; wg.Wait() }
func c28() { w := newW(); l := (*like)(w); lib.Apply(startJ, &l.J); w.J2.N++; wg.Wait() }
func c29() {
	a := [2][2]J{}
	lib.Apply(startJ, &a[0][1])
	a[1][0].N++
	a[0][0].N++
	a[1][1].N++
	wg.Wait()
}
func c30() {
	for i := range 3 {
		w := newW()
		if i > 0 {
			w.J.N++
		}
		lib.Apply(startJ, &w.J)
	}
	wg.Wait()
}
func c31() {
	w := newW()
	var last *J
	for range 3 {
		if last != nil {
			last.M++
		}
		last = &w.J
		w.J.S = ""
	}
	lib.Apply(startJ, &w.J)
	wg.Wait()
}
func c32() {
	var w W
	f := func() { w.J.N++ }
	f()
	lib.Apply(startJ, &w.J)
	wg.Wait()
	f()
}
func c33() {
	ws := [2]W{}
	for i := range ws {
		lib.Apply(startJ, &ws[i].J)
	}
	wg.Wait()
}
func r21() { d := newDeep(); lib.Apply(startJ, &d.In.J); d.In.J.N++ } // want "SAFE003: .* a goroutine"
func r22() { d := newDeep(); lib.Apply(startJ, &d.W.J); d.J.N++ } // want "SAFE003: .* a goroutine"
func r23() { w := newW(); l := (*like)(w); lib.Apply(startJ, &l.J); w.J.N++ } // want "SAFE003: .* a goroutine"
func r24() { a := [2][2]J{}; lib.Apply(startJ, &a[0][1]); a[0][1].N++ } // want "SAFE003: .* a goroutine"
func r25() { var w W; lib.Apply(startJ, &w.J); func() { w.J.N++ }() } // want "SAFE003: .* a goroutine"
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "handed/fields")
}

// TestHelperTakesFieldAddress: the helper of another package itself takes the address of a field or an element of its
// argument, and hands that on (handover.path). Functions c.. have no race, as go test -race confirms, or start nothing
// for certain; those named r.. have one.
func TestHelperTakesFieldAddress(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"handed/lib/l.go": handedLib,
		"handed/own/o.go": handedOwn,
		"handed/parts/p.go": `package parts

import (
	"errors"
	"sync/atomic"

	"handed/lib"
)

type J = lib.J
type In struct{ J, Q J }
type W struct {
	N  int
	J  J
	J2 J
	P  *J
	A  [2]J
	S  []J
	In In
	C  atomic.Int64
}
type G[T any] struct{ K, V T }

func New() *W { return &W{P: &J{}, S: make([]J, 2)} }

func Put(p lib.Putter, w *W)          { p.Put(&w.J) }
func Put2(p lib.Putter, w *W)         { Put(p, w) }
func PutIn(p lib.Putter, w *W)        { putIn(p, &w.In) }
func putIn(p lib.Putter, i *In)       { p.Put(&i.J) }
func PutP(p lib.Putter, w *W)         { p.Put(w.P) }
func PutA(p lib.Putter, w *W)         { p.Put(&w.A[1]) }
func PutAt(p lib.Putter, w *W, i int) { p.Put(&w.A[i]) }
func PutS(p lib.Putter, s []J)        { p.Put(&s[0]) }
func PutBoth(p lib.Putter, w *W)      { p.Put(&w.J); p.Put(&w.J2) }
func PutCopy(p lib.Putter, w *W)      { v := *w; p.Put(&v.J) }
func PutVal(p lib.Putter, w W)        { p.Put(&w.J) }
func PutNew(p lib.Putter, w *W)       { w = New(); p.Put(&w.J) }
func PutIf(p lib.Putter, w *W, b bool) {
	if b {
		p.Put(&w.J)
	}
}
func PutPlain(p lib.Putter, j *J)          { lib.Put(p, j) }
func PutViaLib(p lib.Putter, w *W)         { lib.Put(p, &w.J) }
func Apply(f func(*J), w *W)               { f(&w.J) }
func ApplyN(f func(*int), w *W)            { f(&w.N) }
func ApplyC(f func(*atomic.Int64), w *W)   { f(&w.C) }
func ApplyG[T any](f func(*T), g *G[T])    { f(&g.V) }
func StartStop(start, stop func(*J), w *W) { start(&w.J); stop(&w.J) }
func Try(p lib.Trier, w *W) error {
	if w == nil {
		return errors.New("nil")
	}
	return p.Try(&w.J)
}
`,
		"handed/helper/a.go": `package helper

import (
	"sync"
	"sync/atomic"

	"handed/lib"
	"handed/own"
	"handed/parts"
)

type J = parts.J

var wg sync.WaitGroup

func startJ(j *J)            { wg.Go(func() { j.N++ }) } // want "SAFE002"
func startRead(j *J)         { wg.Go(func() { println(j.N) }) } // want "SAFE002"
func startN(n *int)          { wg.Go(func() { *n++ }) } // want "SAFE002"
func startC(n *atomic.Int64) { wg.Go(func() { n.Add(1) }) }

type Outer struct {
	M, K int
	W    parts.W
}

func c01() {
	w, p := parts.New(), &own.Pool{}
	parts.Put(p, w)
	w.J.M++
	w.N++
	w.J2.N++
	w.P = nil
	p.Wait()
	w.J.N++
}
func c02() { w, p := parts.New(), &own.Pool{}; parts.Put2(p, w); w.J2.N++; p.Wait() }
func c03() {
	w, p := parts.New(), &own.Pool{}
	parts.PutIn(p, w)
	w.In.Q.N++
	w.J.N++
	w.In.J.M++
	p.Wait()
}
func c04() { w, p := parts.New(), &own.Pool{}; parts.PutP(p, w); w.P = nil; w.J.N++; p.Wait() }
func c05() { w, p := parts.New(), &own.Pool{}; parts.PutA(p, w); w.A[0].N++; w.J.N++; p.Wait() }
func c06() { w, p := parts.New(), &own.Pool{}; parts.PutAt(p, w, 1); w.A[0].N++; w.N++; p.Wait() }
func c07() { w, p := parts.New(), &own.Pool{}; parts.PutS(p, w.S); w.S[1].N++; w.S = nil; p.Wait() }
func c08() {
	w, p := parts.New(), &own.Pool{}
	parts.PutBoth(p, w)
	w.N++
	w.J.M++
	w.J2.M++
	p.Wait()
}
func c09() { w, p := parts.New(), &own.Pool{}; parts.PutCopy(p, w); w.J.N++; p.Wait() }
func c10() { w, p := parts.New(), &own.Pool{}; parts.PutNew(p, w); w.J.N++; p.Wait() }
func c11() { w, p := parts.New(), &own.Pool{}; parts.PutIf(p, w, false); w.J.N++; p.Wait() }
func c12() { w := parts.New(); parts.Apply(startJ, w); w.J2.N++; wg.Wait(); w.J.N++ }
func c13() { w := parts.New(); parts.Apply(startRead, w); println(w.J.N); w.J.M++; wg.Wait() }
func c14() { w := parts.New(); parts.ApplyN(startN, w); w.J.N++; wg.Wait() }
func c15() { w := parts.New(); parts.ApplyC(startC, w); w.C.Add(1); println(w.C.Load()); wg.Wait() }
func c16() { g := &parts.G[J]{}; parts.ApplyG(startJ, g); g.K.N++; g.V.M++; wg.Wait() }
func c17() { w := parts.New(); parts.StartStop(startJ, func(*J) { wg.Wait() }, w); w.J.N++ }
func c18() {
	w, p := parts.New(), &own.Pool{Closed: true}
	if err := parts.Try(p, w); err != nil {
		w.J.N++
	}
	p.Wait()
}
func c19() { w, p := parts.New(), &own.Pool{Closed: true}; _ = parts.Try(p, w); w.J.N++; p.Wait() }
func c20() { w, p := parts.New(), &own.Sync{}; parts.Put(p, w); w.J.N++ }
func c21() {
	o, p := &Outer{W: *parts.New()}, &own.Pool{}
	parts.Put(p, &o.W)
	o.M++
	o.W.N++
	o.W.J2.N++
	p.Wait()
}
func c22() { w, v, p := parts.New(), parts.New(), &own.Pool{}; parts.Put(p, w); w = v; w.J.N++; p.Wait() }
func c23() {
	for range 3 {
		w := parts.New()
		w.J.N++
		parts.Apply(startJ, w)
	}
	wg.Wait()
}
func c24()              { w, p := parts.New(), &own.Pool{}; parts.PutViaLib(p, w); w.J2.N++; w.J.S = ""; p.Wait() }
func c25()              { w := parts.New(); parts.Apply(startJ, w); lib.Apply(startJ, &w.J2); wg.Wait() }
func c26(q lib.Putter) { w := parts.New(); parts.Put(q, w); w.J.N++ }

func r01() { w, p := parts.New(), &own.Pool{}; parts.Put(p, w); w.J.N++ } // want "SAFE003: .* on a goroutine"
func r02() { w, p := parts.New(), &own.Pool{}; parts.Put2(p, w); w.J.N++ } // want "SAFE003: .* on a goroutine"
func r03() { w, p := parts.New(), &own.Pool{}; parts.PutIn(p, w); w.In.J.N++ } // want "SAFE003: .* on a goroutine"
func r04() { w, p := parts.New(), &own.Pool{}; parts.PutA(p, w); w.A[1].N++ } // want "SAFE003: .* on a goroutine"
func r05() {
	w, p := parts.New(), &own.Pool{}
	parts.PutS(p, w.S[:2])
	s := make([]J, 1)
	parts.PutS(p, s)
	s[0].N++ // want "SAFE003: .* on a goroutine"
}
func r06() { w, p := parts.New(), &own.Pool{}; parts.PutBoth(p, w); w.J2.N++ } // want "SAFE003: .* on a goroutine"
func r07() { w, p := parts.New(), &own.Pool{}; parts.PutBoth(p, w); w.J.N++ } // want "SAFE003: .* on a goroutine"
func r08() { w := parts.New(); parts.Apply(startJ, w); w.J = J{} } // want "SAFE003: .* on a goroutine"
func r09() { w := parts.New(); parts.Apply(startJ, w); parts.Apply(startJ, w) } // want "SAFE003: .* on a goroutine"
func r10() { w := parts.New(); parts.ApplyN(startN, w); w.N++ } // want "SAFE003: .* on a goroutine"
func r11() { g := &parts.G[J]{}; parts.ApplyG(startJ, g); g.V.N++ } // want "SAFE003: .* on a goroutine"
func r12() {
	w, p := parts.New(), &own.Pool{}
	if err := parts.Try(p, w); err != nil {
		return
	}
	w.J.N++ // want "SAFE003: .* on a goroutine"
}
func r13() { o, p := &Outer{W: *parts.New()}, &own.Pool{}; parts.Put(p, &o.W); o.W.J.N++ } // want "SAFE003: .* on a goroutine"
func r14() { w, p := parts.New(), &own.Pool{}; parts.PutViaLib(p, w); w.J.N++ } // want "SAFE003: .* on a goroutine"
func r15() { w := parts.New(); parts.Apply(startJ, w); lib.Apply(startJ, &w.J) } // want "SAFE003: .* on a goroutine"
func r16() { w := parts.New(); parts.Apply(startRead, w); w.J.N++ } // want "SAFE003: .* on a goroutine"
func r17() { var w parts.W; parts.Apply(startJ, &w); println(w.J.N) } // want "SAFE003: .* on a goroutine"
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "handed/helper")
}

// TestHandoverLimit: helpers that call each other with both halves of their argument hand over twice as much at each
// level. Of one that hands over more than handoverLimit nothing is known.
func TestHandoverLimit(t *testing.T) {
	var lib strings.Builder
	lib.WriteString("package tree\n\ntype T0 struct{ N int }\ntype P interface{ Put(*T0) }\n\nfunc H0(p P, t *T0) { p.Put(t) }\n")
	for k := 1; k <= 12; k++ {
		fmt.Fprintf(&lib, "\ntype T%d struct{ L, R T%d }\n\nfunc H%d(p P, t *T%d) { H%d(p, &t.L); H%d(p, &t.R) }\n", k, k-1, k, k, k-1, k-1)
	}
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"tree/t.go": lib.String(),
		"limit/a.go": `package limit

import (
	"sync"
	"tree"
)

type pool struct{ wg sync.WaitGroup }

func (p *pool) Put(t *tree.T0) { p.wg.Go(func() { t.N++ }) } // want Put:"ownership summary" "SAFE002"

func at()    { p, t := &pool{}, &tree.T8{}; tree.H8(p, t); t.L = tree.T7{} } // want "SAFE003: .* on a goroutine"
func above() { p, t := &pool{}, &tree.T9{}; tree.H9(p, t); t.L = tree.T8{} }
func far()   { p, t := &pool{}, &tree.T12{}; tree.H12(p, t); t.L = tree.T11{} }
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "limit")
}

// Nothing races on an argument that is safe to share, so it is not recorded, as for the string of io.WriteString.
func TestHandoverOfSharedValueIsNotExported(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"hos/s.go": `package hos

import "sync/atomic"

type W interface{ Write(n string, b []byte) }

func Both(w W, n string, b []byte) { w.Write(n, b) }

type T struct {
	N atomic.Int64
	B []byte
}
type U interface{ Use(n *atomic.Int64, b *[]byte) }

func Parts(u U, t *T) { u.Use(&t.N, &t.B) }
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	got := map[string][]CallForwardRule{}
	for _, r := range analysistest.Run(quiet{}, dir, Analyzer, "hos") {
		for obj, facts := range r.Facts {
			for _, f := range facts {
				if f, ok := f.(*FuncFact); ok && obj != nil {
					got[obj.Name()] = f.CallForwards
				}
			}
		}
	}
	for name, want := range map[string]CallForwardRule{
		"Both":  {TargetParam: 0, MethodName: "Write", Slot: 1, ArgParam: 2, Sure: true},
		"Parts": {TargetParam: 0, MethodName: "Use", Slot: 1, ArgParam: 1, Path: ".1;", Sure: true},
	} {
		if !slices.Equal(got[name], []CallForwardRule{want}) {
			t.Errorf("%s: got %+v, want %+v", name, got[name], want)
		}
	}
}

// Of two arguments that a helper hands on, the rule for moves reports one, and the other, which has a mutex in it, does
// not count as moved. The race on that one is reported too, and each only once.
func TestHandedTwoArguments(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"two/lib/l.go": `package lib

func Apply2[A, B any](f func(*A, *B), a *A, b *B) { f(a, b) }

func Run(start func(func()), f func()) { start(f) }
`,
		"two/a.go": `package two

import (
	"sync"

	"two/lib"
)

type J struct{ N int }

type L struct {
	mu sync.Mutex
	N  int
}

func start(j *J, l *L) { go func() { j.N++; l.N++ }() } // want "SAFE002"

func both() {
	j, l := &J{}, &L{}
	lib.Apply2(start, j, l)
	j.N++ // want "SAFE003: .* a goroutine"
	l.N++ // want "SAFE003: .* on a goroutine"
}

func captured() {
	a, b := 0, 0
	lib.Run(func(f func()) { go f() }, func() { a++; b++ })
	a++ // want "SAFE003: .* a goroutine"
	b++ // want "SAFE003: .* a goroutine"
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "two")
}

// TestHandedOverManyTimes: a function with many calls that hand something over, each of which is followed to the end of the
// function. Whether a variable is set once was found out anew at each step, over all its uses, which took 43 s for these 600 lines.
// The bound is against a tenth of the lines, analysed just before, so that it holds on a busy machine too.
func TestHandedOverManyTimes(t *testing.T) {
	t.Parallel()
	analyse := func(lines int) time.Duration {
		dir, cleanup, err := analysistest.WriteFiles(map[string]string{
			"lib/lib.go": `package lib

import "sync"

type S struct {
	mu sync.Mutex
	N  int
}

type W struct {
	A, B S
	N    int
}

func Put(p interface{ Put(*S) }, s *S) { p.Put(s) }

func Run(e interface{ Go(func()) }, f func()) { e.Go(f) }
`,
			"many/many.go": `package many

import (
	"sync"

	"lib"
)

type group struct{ wg sync.WaitGroup }

func (g *group) Go(f func()) { g.wg.Go(f) } // want Go:"ownership summary"

func (g *group) Put(s *lib.S) { g.wg.Go(func() { println(s.N) }) } // want Put:"ownership summary" "SAFE002"

func many() {
	g, w := &group{}, &lib.W{}
` + strings.Repeat("\tlib.Put(g, &w.A); w.N++; lib.Run(g, func() { w.B.N++ })\n", lines) + `	w.N++
	lib.Run(g, func() { w.N++ })
	w.N++ // want "SAFE003: .* is used after it was captured by a function passed to"
	g.wg.Wait()
}
`,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		start := time.Now()
		analysistest.Run(t, dir, Analyzer, "many")
		return time.Since(start)
	}
	few := analyse(60)
	many := analyse(600)
	if limit := 3*few + 20*time.Second; many > limit {
		t.Errorf("600 lines took %s and 60 took %s (want under %s)", many, few, limit)
	}
}
