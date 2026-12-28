package ownership_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

// TestHandovers: a function of another package hands its argument to one that uses it on a goroutine
// (handover.go). In the functions a.., f.. and h1 to h4 of user there is no race, or it cannot be told. In b.., g.. and
// h5 there is; those without a want need a condition, a loop or an error to be looked at that the check does not decide.
//
// In cond and third the argument has no mutex, so it moves as well (forwarded.go), and a use after that is reported
// unless a rule says that it does not race. Those of e5, e6, k4, k6 and k7 of cond and c2 to c4 of third do race, by the
// race detector. Free of races but reported are a5, b3, b4, b6, b8, d1 to d4, d7, e1 to e4, f1, f2, g1, g2, h1, h2, k2
// and k5 of cond: nothing tells them from programs with a race that a move has been reported in since #145.
func TestHandovers(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"lib/lib.go": `package lib

import (
	"errors"
	"fmt"
	"sync"
	"time"
)

type J struct {
	N, M int
	S    string
	In   struct{ A, B int }
	Arr  [4]int
	Next *J
	Mu   sync.Mutex
}

func Apply(f func(*J), j *J)           { f(j) }
func Try(f func(*J) error, j *J) error { return f(j) }
func Hides(f func(*J) error, j *J)     { _ = f(j) }
func Wraps(f func(*J) error, j *J) error {
	if err := f(j); err != nil {
		return fmt.Errorf("x: %w", err)
	}
	return nil
}
func If(b bool, f func(*J), j *J) {
	if b {
		f(j)
	}
}
func IfErr(b bool, f func(*J), j *J) error {
	if !b {
		return errors.New("no")
	}
	f(j)
	return nil
}
func check() error { return nil }
func IfCheck(b bool, f func(*J), j *J) error {
	if !b {
		return check()
	}
	f(j)
	return nil
}
func Swap(f func(*J), j, k *J)              { j = k; f(j) }
func OnceDo(o *sync.Once, f func(*J), j *J) { o.Do(func() { f(j) }) }
func Later(f func(*J), j *J) func()         { return func() { f(j) } }
func Defers(f func(*J), j *J)               { defer f(j) }
func Goes(f func(*J), j *J)                 { go f(j) }
func Timed(f func(*J) error, j *J) error {
	t := time.Now()
	err := f(j)
	fmt.Println(time.Since(t))
	return err
}
func Map(f func(map[string]int), m map[string]int) { f(m) }
func Slice(f func([]int), s []int)                 { f(s) }
func Two(f func(a, b *J), a, b *J)                 { f(a, b) }
func Gen[T any](f func(T), v T)                    { f(v) }
func All[T any](f func(T), vs []T) {
	for _, v := range vs {
		f(v)
	}
}
func Panics(f func(*J), j *J) {
	if j == nil {
		panic("nil")
	}
	f(j)
}

type R struct{ F func(*J) }

func (r *R) Run(f func(*J), j *J)                    { f(j) }
func (r *R) RunF(j *J)                               { r.F(j) }
func Waits(g *sync.WaitGroup, f func(*J), j *J)      { f(j); g.Wait() }
func WaitsBelow(g *sync.WaitGroup, f func(*J), j *J) { f(j); wait(g) }
func wait(g *sync.WaitGroup)                         { g.Wait() }
func ThenAsks(f func(*J), j *J, done func())         { f(j); done() }
func Retry(n int, f func(*J) error, j *J) error {
	var err error
	for range n {
		if err = f(j); err == nil {
			return nil
		}
	}
	return err
}
`,
		"mid/mid.go": `package mid

import "lib"

func Apply(f func(*lib.J), j *lib.J) { lib.Apply(f, j) }
func Try(f func(*lib.J) error, j *lib.J) error {
	if err := lib.Try(f, j); err != nil {
		return err
	}
	return nil
}
`,
		"user/user.go": `package user

import (
	"context"
	"errors"
	"lib"
	"mid"
	"sync"
	"sync/atomic"
)

type J = lib.J

func w(j *J) { go func() { j.N++ }() } // want "SAFE002"
func wErr(j *J) error {
	if j == nil {
		return errors.New("x")
	}
	go func() { j.N++ }() // want "SAFE002"
	return nil
}
func wBool(j *J, b bool) {
	if b {
		go func() { j.N++ }() // want "SAFE002"
	}
}
func deep(j *J)    { go func() { set(j) }() } // want "SAFE002"
func set(j *J)     { j.N = 1 }
func param(j *J)   { go func(k *J) { k.N = 1 }(j) } // want "SAFE002"
func named(j *J)   { go set(j) } // want "SAFE002"
func nested(j *J)  { w(j) }
func inner(j *J)   { go func() { j.In.A = 1 }() } // want "SAFE002"
func arr(j *J)     { go func() { j.Arr[1] = 1 }() } // want "SAFE002"
func whole(j *J)   { go func() { *j = J{} }() } // want "SAFE002"
func get(j *J) int { return j.N }

var ready atomic.Bool
var gate = make(chan int)
var mu sync.Mutex

func a01(b bool) {
	j := &J{}
	lib.Apply(func(j *J) {
		if b {
			go func() { j.N++ }() // want "SAFE002"
		}
	}, j)
	if !b {
		j.N++
	}
}
func a02() {
	j := &J{}
	lib.Apply(func(j *J) { go func() { <-gate; j.N++ }() }, j) // want "SAFE002"
	j.N = 1
	close(gate)
}
func a03() {
	j := &J{}
	lib.Apply(func(j *J) {
		go func() { // want "SAFE002"
			for !ready.Load() {
			}
			j.N++
		}()
	}, j)
	j.N = 1
	ready.Store(true)
}
func a04() {
	j := &J{}
	lib.Apply(func(j *J) { go func() { mu.Lock(); j.N++; mu.Unlock() }() }, j) // want "SAFE002"
	mu.Lock()
	j.N++
	mu.Unlock()
}
func a05() { j := &J{}; lib.Apply(w, j); j = &J{}; j.N++ }
func a06() { j := &J{}; lib.Apply(w, j); j.M++; j.S = "x"; j.In.A = 2 }
func a07() { j := &J{}; lib.If(false, w, j); j.N++ }
func a08() { j := &J{}; _ = lib.IfCheck(false, w, j); j.N++ }
func a09() {
	j := &J{}
	if err := lib.IfErr(false, w, j); err != nil {
		j.N++
	}
}
func a10() { j, k := &J{}, &J{}; lib.Swap(w, j, k); j.N++ }
func a11() { j := &J{}; lib.Later(w, j); j.N++ }
func a12() { j := &J{}; lib.Hides(wErr, j); j.N++ }
func a13() { j := &J{}; lib.Apply(inner, j); j.In.B = 1; j.N = 2 }
func a14() { j := &J{}; lib.Apply(arr, j); j.Arr[2] = 1 }
func a15(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	j := &J{}
	lib.Apply(func(j *J) { go func() { <-ctx.Done(); j.N++ }() }, j) // want "SAFE002"
	j.N = 1
	cancel()
}
func a16() { j := &J{}; lib.Two(func(a, b *J) { w(a) }, j, &J{}); j.M = 1 }
func a17() { a, b := &J{}, &J{}; lib.Two(func(a, b *J) { w(a) }, a, b); b.N = 1 }
func a18() {
	j := &J{}
	if lib.Try(wErr, j) != nil {
		j.N = 1
	}
}
func a19() {
	j := &J{}
	err := lib.Try(wErr, j)
	if err != nil {
		j.N = 1
		return
	}
	<-gate
}
func a20() {
	j := &J{}
	for i := range 3 {
		if i == 2 {
			lib.Apply(w, j)
			return
		}
		j.N++
	}
}
func a21() { js := []*J{{}, {}}; lib.All(w, js); js[0].M++ }
func a22() { j := &J{}; lib.Apply(func(k *J) { j := &J{}; w(j) }, j); j.N++ }
func a23() { j := &J{}; j.N = 1; lib.Apply(w, j) }
func a24() {
	j := &J{}
	lib.Apply(func(j *J) { done := make(chan int); go func() { j.N++; close(done) }(); <-done }, j) // want "SAFE002"
	j.N++
}
func a25() {
	j := &J{}
	lib.Apply(func(j *J) { var g sync.WaitGroup; g.Go(func() { j.N++ }); g.Wait() }, j) // want "SAFE002"
	j.N++
}
func a26() {
	j := &J{}
	lib.Apply(func(j *J) { var g sync.WaitGroup; defer g.Wait(); g.Go(func() { j.N++ }) }, j) // want "SAFE002"
	j.N++
}
func a27() { var j J; p := &j; lib.Apply(w, p); p = nil; _ = p }
func a28() { j := &J{}; lib.Apply(func(j *J) { go func() { c := *j; c.N++ }() }, j); println(j.N) } // want "SAFE002"
func a29() { j := &J{}; lib.Apply(w, j); _ = &j.N; _ = j.Next }
func a30() {
	j := &J{}
	if j.N == 0 {
		lib.Apply(w, j)
	} else {
		j.N = 2
	}
}
func a31() { j := &J{}; f := w; f = set; lib.Apply(f, j); j.N++ }
func a32() { j := &J{}; lib.Apply(func(j *J) { j2 := j; j2 = &J{}; go func() { j2.N++ }() }, j); j.N++ } // want "SAFE002"
func a33() {
	var x *J
	for range 3 {
		j := &J{}
		lib.Apply(w, j)
		x = j
	}
	_ = x
}

func b01() { j := &J{}; lib.Apply(deep, j); j.N++ } // want "SAFE003: .* a goroutine"
func b02() { j := &J{}; lib.Apply(param, j); j.N++ } // want "SAFE003: .* a goroutine"
func b03() { j := &J{}; lib.Apply(named, j); j.N++ } // want "SAFE003: .* a goroutine"
func b04() { j := &J{}; lib.Apply(nested, j); set(j) } // want "SAFE003: .* a goroutine"
func b05() { j := &J{}; lib.Apply(inner, j); println(j.In.A) } // want "SAFE003: .* a goroutine"
func b06() { j := &J{}; lib.Apply(whole, j); println(j.In.A) } // want "SAFE003: .* a goroutine"
func b07() { j := &J{}; mid.Apply(w, j); j.N++ } // want "SAFE003: .* a goroutine"
func b08() {
	j := &J{}
	if err := mid.Try(wErr, j); err == nil {
		j.N++ // want "SAFE003: .* a goroutine"
	}
}
func b09() {
	j := &J{}
	if lib.Wraps(wErr, j) == nil {
		j.N++ // want "SAFE003: .* a goroutine"
	}
}
func b10() { j := &J{}; lib.Timed(wErr, j); j.N++ }
func b11() {
	m := map[string]int{}
	lib.Map(func(m map[string]int) { go func() { m["a"] = 1 }() }, m) // want "SAFE002"
	m["b"] = 1 // want "SAFE003: .* a goroutine"
}
func b12() {
	m := map[string]int{}
	lib.Map(func(m map[string]int) { go func() { m["a"] = 1 }() }, m) // want "SAFE002"
	for range m { // want "SAFE003: .* a goroutine"
	}
}
func b13() { j := &J{}; lib.Gen(w, j); println(get(j)) } // want "SAFE003: .* a goroutine"
func b14() { j := &J{}; lib.Panics(w, j); j.N++ } // want "SAFE003: .* a goroutine"
func b15() { j := &J{}; (&lib.R{}).Run(w, j); j.N++ } // want "SAFE003: .* a goroutine"
func b16() { j := &J{}; lib.Apply(w, j); lib.Apply(w, j) } // want "SAFE003: .* a goroutine"
func b17() { j := &J{}; lib.Apply(w, j); go func() { j.N++ }() } // want "SAFE003: .* a goroutine" "SAFE004"
func b18() {
	j := &J{}
	var g sync.WaitGroup
	lib.Apply(func(j *J) { g.Go(func() { j.N++ }) }, j) // want "SAFE002"
	j.N++ // want "SAFE003: .* a goroutine"
	g.Wait()
}
func b19() {
	j := &J{}
	if err := lib.IfErr(true, w, j); err != nil {
		return
	}
	j.N++ // want "SAFE003: .* a goroutine"
}
func b20() { j := &J{}; lib.Apply(arr, j); j.Arr[1] = 1 } // want "SAFE003: .* a goroutine"
func b21() {
	m := map[string]int{}
	lib.Map(func(m map[string]int) { go func() { m["a"] = 1 }() }, m) // want "SAFE002"
	println(len(m)) // want "SAFE003: .* a goroutine"
	delete(m, "x")
}

type pool struct {
	wg    sync.WaitGroup
	mu    sync.Mutex
	queue []*J
}

func (p *pool) submit(j *J) error {
	if j == nil {
		return errors.New("x")
	}
	p.wg.Add(1)
	go func() { defer p.wg.Done(); j.N++ }() // want "SAFE002"
	return nil
}
func (p *pool) run(j *J)     { p.wg.Add(1); go func() { defer p.wg.Done(); j.N++ }() } // want "SAFE002"
func (p *pool) print(j *J)   { p.wg.Add(1); go func() { defer p.wg.Done(); println(j.S) }() } // want "SAFE002"
func startN(j *J)            { go func() { j.N++ }() } // want "SAFE002"
func onlyReads(j *J)         { go func() { println(j.S) }() } // want "SAFE002"
func (p *pool) waitFor(j *J) { p.wg.Wait(); j.N++ }
func (p *pool) locked(j *J)  { p.mu.Lock(); j.N++; p.mu.Unlock() }

func f1a(p *pool, js []*J) {
	for _, j := range js {
		lib.Apply(p.run, j)
	}
	p.wg.Wait()
}
func f1b(p *pool) {
	js := make([]J, 3)
	for i := range js {
		lib.Apply(p.run, &js[i])
	}
	p.wg.Wait()
}
func f1c() {
	js := make([]J, 3)
	for i := range js {
		lib.Apply(startN, &js[i])
	}
}
func f1d() {
	js := map[int]*J{1: {}, 2: {}}
	for _, j := range js {
		lib.Apply(startN, j)
	}
}
func f1e() { var t struct{ a, b J }; lib.Apply(startN, &t.a); lib.Apply(startN, &t.b) }
func f1f() {
	js := []*J{{}, {}}
	for _, j := range js {
		lib.Apply(startN, j)
	}
}
func f2a(p *pool) []*J {
	var out []*J
	for range 3 {
		j := &J{}
		lib.Apply(p.run, j)
		out = append(out, j)
	}
	p.wg.Wait()
	return out
}
func f2b(p *pool) *J {
	j := &J{}
	if err := lib.Retry(3, p.submit, j); err == nil {
		p.wg.Wait()
		return j
	}
	return nil
}
func f2c(p *pool) *J { j := &J{}; lib.Apply(p.run, j); defer p.wg.Wait(); return j }
func f2d() []*J {
	var out []*J
	for range 3 {
		j := &J{}
		lib.Apply(startN, j)
		out = append(out, j)
	}
	return out
}
func f3a(p *pool) int {
	j := &J{S: "x"}
	if err := lib.Retry(3, p.submit, j); err != nil {
		return 0
	}
	return len(j.S)
}
func f3b() int    { j := &J{S: "x"}; lib.Apply(startN, j); return len(j.S) }
func f3c() int    { j := &J{S: "x"}; lib.Apply(onlyReads, j); return len(j.S) }
func f4a(p *pool) { j := &J{}; lib.Apply(p.run, j); p.waitFor(j) }
func f4b(p *pool) { j := &J{}; lib.Apply(p.run, j); lib.Apply(p.waitFor, j) }

func g1()        { j := &J{}; lib.Apply(startN, j); j.N++ } // want "SAFE003: .* a goroutine"
func g2() int    { j := &J{}; lib.Apply(startN, j); return j.N } // want "SAFE003: .* a goroutine"
func g3()        { j := &J{}; lib.Apply(startN, j); startN(j) } // want "SAFE003: .* a goroutine"
func g4()        { j := &J{}; lib.Apply(onlyReads, j); j.S = "y" } // want "SAFE003: .* a goroutine"
func g5(p *pool) { j := &J{}; lib.Apply(p.run, j); j.N++; p.wg.Wait() } // want "SAFE003: .* a goroutine"
func g6()        { j := &J{}; lib.Apply(func(j *J) { go func() { j.N++ }() }, j); j.N++ } // want "SAFE002" "SAFE003: .* a goroutine"
func g7(b *J)    { lib.Apply(startN, b); b.N++ } // want "SAFE003: .* a goroutine"
func g8() {
	j := &J{}
	for range 2 {
		lib.Apply(startN, j) // want "SAFE003: .* a goroutine"
	}
}
func g9(out chan *J) { j := &J{}; lib.Apply(func(j *J) { out <- j }, j); j.N++ } // want "SAFE002"

func h1(p *pool) { j := &J{}; lib.Waits(&p.wg, p.run, j); j.N++ }
func h2(p *pool) { j := &J{}; lib.WaitsBelow(&p.wg, p.run, j); j.N++ }
func h3(p *pool) { j := &J{}; lib.ThenAsks(p.run, j, p.wg.Wait); j.N++ }
func h4(p *pool) { j := &J{}; lib.Apply(p.run, j); p.wg.Wait(); j.N++ }
func h5(p *pool) { j := &J{}; _ = lib.Retry(3, p.submit, j); j.N++ }
`,
		// What excludes the race: a branch, an error, a wait or a recover. Only the functions race.. have one.
		"lib2/lib.go": `package lib2

import (
	"fmt"
	"sync"
	"sync/atomic"
)

type J struct {
	N, M int
	S    string
	Arr  [4]int
}

func Apply(f func(*J), j *J) { f(j) }
func Step(name string, f func(*J) error, j *J) error {
	if err := f(j); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}
func Retry(n int, f func(*J) error, j *J) error {
	var err error
	for range n {
		if err = f(j); err == nil {
			return nil
		}
	}
	return err
}
func AfterWait(g *sync.WaitGroup, f func(*J), j *J) { g.Wait(); f(j) }
func Sem(c chan int, f func(*J), j *J)              { c <- 1; f(j) }
func Maybe(b bool, f func(*J) error, j *J) error {
	var err error
	if b {
		err = f(j)
	}
	return err
}
func Safe(f func(*J), j *J) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()
	f(j)
	return nil
}
func Safe2(f func(*J), j *J)                  { defer func() { _ = recover() }(); f(j) }
func Count(n *atomic.Int32, f func(*J), j *J) { n.Add(1); f(j) }
func Drop(f func(*J) error, j *J)             { f(j) }
func Drop2(f func(*J) error, j *J) error      { f(j); return nil }
func Pick(b bool, f, g func(*J), j *J) {
	h := f
	if b {
		h = g
	}
	h(j)
}
`,
		"mid2/mid.go": `package mid2

import (
	"lib2"
	"sync"
)

func Both(g *sync.WaitGroup, f func(*lib2.J), j *lib2.J) {
	lib2.AfterWait(g, f, j)
	lib2.AfterWait(g, f, j)
}
`,
		"cond/cond.go": `package cond

import (
	"errors"
	"fmt"
	"lib2"
	"mid2"
	"strings"
	"sync"
	"sync/atomic"
)

type J = lib2.J
type pool struct {
	wg    sync.WaitGroup
	quiet bool
	sem   chan int
}

func (p *pool) run(j *J) { p.wg.Add(1); go func() { defer p.wg.Done(); j.N++; j.S = "run" }() } // want "SAFE002"
func (p *pool) submit(j *J) error {
	p.wg.Add(1)
	go func() { defer p.wg.Done(); j.N++; j.S = "run" }() // want "SAFE002"
	return nil
}
func (p *pool) guarded(j *J) error {
	if p.quiet {
		return errors.New("closed")
	}
	go func() { j.N++; j.S = "" }() // want "SAFE002"
	return nil
}
func (p *pool) shut()        { p.wg.Wait() }
func (p *pool) waitRun(j *J) { p.wg.Wait(); p.run(j) }                      // want "SAFE002"
func (p *pool) semRun(j *J)  { p.sem <- 1; go func() { j.N++; <-p.sem }() } // want "SAFE002"
func (p *pool) loud(j *J) {
	p.wg.Add(1)
	go func() { // want "SAFE002"
		defer p.wg.Done()
		if !p.quiet {
			j.N++
		}
	}()
}
func work(j *J) { j.N++; j.S = "x" }
func set(j *J, b bool) int {
	if b {
		j.N = 1
	}
	return j.M
}
func mark(j *J, b bool) {
	if b {
		j.N++
	} else {
		j.M++
	}
}
func (p *pool) String() string { p.wg.Wait(); return "" } // want String:"ownership summary"

const debug = false

func a1(p *pool) error {
	j := &J{}
	if err := lib2.Step("s", p.submit, j); err != nil {
		j.S = "failed"
		return err
	}
	return nil
}
func a2(p *pool) {
	j := &J{}
	for range 3 {
		if err := lib2.Step("s", p.submit, j); err == nil {
			break
		}
		j.N++
	}
}
func a3(p *pool) {
	j := &J{}
	if err := lib2.Step("s", p.submit, j); err == nil {
		p.shut()
	}
	j.N++
}
func a4(p *pool) {
	j := &J{}
	switch err := lib2.Step("s", p.submit, j); err {
	case nil:
	default:
		j.N++
	}
}
func a5(p *pool) error {
	j := &J{}
	err := lib2.Step("s", p.submit, j)
	err2 := errors.Join(err, nil)
	if err2 != nil {
		j.N++ // want "SAFE003: .* a goroutine"
	}
	return err2
}
func a6(p *pool) {
	j := &J{}
	err := lib2.Retry(3, p.submit, j)
	if err != nil {
		j.N++
	}
}
func a7(p *pool) {
	j := &J{}
	err := lib2.Step("s", p.submit, j)
	if errors.Is(err, nil) {
		return
	}
	j.N++
}
func b1(p *pool, async bool) {
	j := &J{}
	if async {
		lib2.Apply(p.run, j)
	}
	if !async {
		j.N++
	}
}
func b2(p *pool, async bool) int {
	j := &J{}
	if async {
		lib2.Apply(p.run, j)
	} else {
		work(j)
	}
	if async {
		p.shut()
	}
	return j.N
}
func b3(p *pool) {
	j := &J{}
	started := false
	for i := range 3 {
		if started {
			p.shut()
		}
		j.N = i // want "SAFE003: .* a goroutine"
		lib2.Apply(p.run, j)
		started = true
	}
	p.shut()
}
func b4(p *pool) {
	j := &J{}
	lib2.Apply(p.loud, j)
	if p.quiet {
		j.N++ // want "SAFE003: .* a goroutine"
	}
}
func b5() {
	j := &J{}
	lib2.Apply(func(j *J) {
		go func() { // want "SAFE002"
			if debug {
				j.N++
			}
		}()
	}, j)
	j.N++
}
func b6(p *pool) {
	j := &J{}
	lib2.Apply(p.loud, j)
	if !p.quiet {
		p.shut()
	}
	j.N++ // want "SAFE003: .* a goroutine"
}
func b7(p *pool) {
	j := &J{}
	lib2.Apply(p.run, j)
	if debug {
		j.N++
	}
}
func b8(p *pool) { j := &J{}; lib2.Apply(p.run, j); defer func() { p.shut(); j.N++ }() } // want "SAFE002" "SAFE003: .* a goroutine"
func d1(p *pool) {
	j := &J{}
	lib2.AfterWait(&p.wg, p.run, j)
	lib2.AfterWait(&p.wg, p.run, j) // want "SAFE003: .* a goroutine"
	p.shut()
}
func d2(p *pool) {
	j := &J{}
	for range 3 {
		lib2.Apply(p.waitRun, j) // want "SAFE003: .* a goroutine"
	}
}
func d3(p *pool) { j := &J{}; lib2.Apply(p.waitRun, j); lib2.Apply(p.waitRun, j) } // want "SAFE003: .* a goroutine"
func d4(p *pool) { j := &J{}; lib2.Apply(p.semRun, j); lib2.Apply(p.semRun, j) } // want "SAFE003: .* a goroutine"
func d6(p *pool) { j := &J{}; mid2.Both(&p.wg, p.run, j) }
func d7(p *pool) { j := &J{}; lib2.Sem(p.sem, p.run, j); lib2.Sem(p.sem, p.run, j) } // want "SAFE003: .* a goroutine"
func e1(p *pool, b bool) {
	j := &J{}
	if err := lib2.Maybe(b, p.submit, j); err == nil {
		if !b {
			j.N++ // want "SAFE003: .* a goroutine"
		}
	}
}
func e2(p *pool) {
	j := &J{}
	if err := lib2.Maybe(false, p.submit, j); err == nil {
		j.N++ // want "SAFE003: .* a goroutine"
	}
}
func e3() {
	var p *pool
	j := &J{}
	if err := lib2.Safe(p.run, j); err != nil {
		j.N++ // want "SAFE003: .* a goroutine"
	}
}
func e4()        { var p *pool; j := &J{}; lib2.Safe2(p.run, j); j.N++ } // want "SAFE003: .* a goroutine"
func e5(p *pool) { j := &J{}; lib2.Drop(p.guarded, j); j.N++ } // want "SAFE003: .* a goroutine"
func e6(p *pool) {
	j := &J{}
	if err := lib2.Drop2(p.guarded, j); err == nil {
		j.N++ // want "SAFE003: .* a goroutine"
	}
}
func e7(p *pool) { j := &J{}; lib2.Pick(true, p.run, work, j); j.N++ }
func f1() {
	j := &J{}
	var left atomic.Int32
	left.Store(2)
	lib2.Apply(func(j *J) { go func() { j.N++; left.Add(-1) }() }, j) // want "SAFE002"
	if left.Add(-1) == 0 {
		j.N++ // want "SAFE003: .* a goroutine"
	}
}
func f2() {
	j := &J{}
	var left int32 = 2
	lib2.Apply(func(j *J) { go func() { j.N++; atomic.AddInt32(&left, -1) }() }, j) // want "SAFE002"
	if atomic.AddInt32(&left, -1) == 0 {
		println(j.N) // want "SAFE003: .* a goroutine"
	}
}
func g1()        { j := &J{}; lib2.Apply(func(j *J) { go set(j, false) }, j); set(j, false) }  // want "SAFE002" "SAFE003: .* a goroutine"
func g2()        { j := &J{}; lib2.Apply(func(j *J) { go mark(j, true) }, j); mark(j, false) } // want "SAFE002" "SAFE003: .* a goroutine"
func h1(p *pool) { j := &J{}; lib2.Apply(p.run, j); fmt.Println(p); j.N++ } // want "SAFE003: .* a goroutine"
func h2(p *pool) { j := &J{}; lib2.Apply(p.run, j); _ = fmt.Sprint(p); j.N++ } // want "SAFE003: .* a goroutine"
func i1() {
	j := &J{}
	lib2.Apply(func(j *J) { go func() { j.Arr[1] = 1 }() }, j) // want "SAFE002"
	for i := range j.Arr {
		println(i)
	}
}
func i2() { j := &J{}; lib2.Apply(func(j *J) { go func() { j.Arr[1] = 1 }() }, j); println(len(j.Arr)) } // want "SAFE002"
func i3() {
	j := &J{}
	lib2.Apply(func(j *J) {
		go func() { // want "SAFE002"
			for i := range j.Arr {
				println(i)
			}
		}()
	}, j)
	j.Arr[1] = 1
}

func race1(p *pool) error {
	j := &J{}
	if err := lib2.Step("s", p.submit, j); err != nil {
		return err
	}
	j.S = "ok" // want "SAFE003: .* a goroutine"
	return nil
}
func race2(p *pool) error {
	j := &J{}
	if err := lib2.Step("s", p.guarded, j); err != nil {
		return err
	}
	j.S = "ok" // want "SAFE003: .* a goroutine"
	return nil
}
func race3(p *pool) { j := &J{}; lib2.Apply(p.run, j); j.S = "queued"; p.shut() } // want "SAFE003: .* a goroutine"
func race4(p *pool, async bool) {
	j := &J{}
	if async {
		lib2.Apply(p.run, j)
		j.N++ // want "SAFE003: .* a goroutine"
	}
}
func race5(p *pool) { j := &J{}; lib2.Apply(p.run, j); work(j) } // want "SAFE003: .* a goroutine"

// Each turn has a j of its own.
func k1(p *pool) {
	for {
		j := &J{}
		j.N++
		lib2.Apply(p.run, j)
	}
}

func k2(p *pool) {
	j := &J{}
	lib2.Apply(p.run, j)
	_ = strings.Map(func(r rune) rune { p.shut(); return r }, "a")
	j.N++ // want "SAFE003: .* a goroutine"
}

// A helper of this package is judged by its body, as before.
func apply(f func(*J), j *J) { f(j) }

func k3(p *pool) {
	j := &J{}
	apply(p.run, j)
	j.N++ // want "SAFE003"
}

// Whether the goroutine runs is not known before err is.
func k4(p *pool) error {
	j := &J{}
	err := lib2.Step("s", p.guarded, j)
	j.N++ // want "SAFE003: .* a goroutine"
	return err
}

func k5(p *pool, b bool) {
	j := &J{}
	f := work
	if b {
		f = p.run
	}
	lib2.Apply(f, j)
	if !b {
		j.N++ // want "SAFE003: .* a goroutine"
	}
}

func k6(p *pool, b bool) {
	j := &J{}
	f := work
	if b {
		f = p.run
	}
	lib2.Apply(f, j)
	j.M++
	j.N++ // want "SAFE003: .* a goroutine"
}

func start(j *J) { go func() { j.N++ }() } // want "SAFE002"

func k7(b bool) {
	j := &J{}
	f := start
	if b {
		f = work
	}
	lib2.Apply(f, j)
	j.N++ // want "SAFE003: .* a goroutine"
}
`,
		// A wait in a deferred call, a promoted method, a result that may be an error.
		"lib3/lib.go": `package lib3

import "time"

func Apply[T any](f func(T), j T) { f(j) }
func Measure[T, R any](f func(T) R, v T) (R, time.Duration) {
	t := time.Now()
	r := f(v)
	return r, time.Since(t)
}
func Call[T, R any](f func(T) R, v T) R                { return f(v) }
func Run[T any](start, stop func(T), v T) { start(v); stop(v) }

func Run2[T any](start, stop func(T), v T) { Run(start, stop, v) }

func Call2[T, R any](f func(T) (int, R), v T) (int, R) { return f(v) }
`,
		"third/third.go": `package third

import (
	"errors"
	"sync"

	"lib3"
)

type R struct{ N, M int }
type pool struct {
	wg     sync.WaitGroup
	closed bool
}

func (p *pool) load(r *R) { p.wg.Add(1); go func() { defer p.wg.Done(); r.N = 1 }() } // want "SAFE002"
func (p *pool) shut()     { p.wg.Wait() }
func (p *pool) try(r *R) error {
	if p.closed {
		return errors.New("closed")
	}
	p.load(r) // want "SAFE002"
	return nil
}
func (p *pool) try2(r *R) (int, error) {
	if p.closed {
		return 0, errors.New("closed")
	}
	p.load(r) // want "SAFE002"
	return 1, nil
}

func a1(p *pool) (r R) { defer p.wg.Wait(); lib3.Apply(p.load, &r); return }
func a2(p *pool) (r R) { defer p.wg.Wait(); lib3.Apply(p.load, &r); return r }
func a3(p *pool) (r R) { defer func() { p.wg.Wait() }(); lib3.Apply(p.load, &r); return }
func a4(p *pool) (r R) { defer p.shut(); lib3.Apply(p.load, &r); return }
func a5(p *pool) (int, R) {
	r := R{}
	func() { defer p.shut(); lib3.Apply(p.load, &r) }()
	return r.N, r
}

type runner struct {
	done bool
	wg   sync.WaitGroup
}

func (r *runner) start() { r.wg.Add(1); go func() { defer r.wg.Done(); r.done = true }() } // want "SAFE002"

type Job struct {
	Name string
	runner
}
type PJob struct {
	Name string
	*runner
}

func b1() { j := &Job{}; lib3.Apply((*Job).start, j); j.Name = "x"; j.wg.Wait() }
func b2() { j := &PJob{runner: &runner{}}; lib3.Apply((*PJob).start, j); j.Name = "x"; j.wg.Wait() }
func b3() { j := &Job{}; f := (*Job).start; lib3.Apply(f, j); j.Name = "x"; j.wg.Wait() }
func b4() { j := PJob{runner: &runner{}}; lib3.Apply(PJob.start, j); j.Name = "x"; j.wg.Wait() }

func c1(p *pool) {
	r := &R{}
	err, _ := lib3.Measure(p.try, r)
	if err != nil {
		r.N = 2
	}
}
func c2(p *pool) error { r := &R{}; err, _ := lib3.Measure(p.try, r); r.N = 2; return err } // want "SAFE003: .* a goroutine"
func c3(p *pool) error { r := &R{}; err := lib3.Call(p.try, r); r.N = 2; return err } // want "SAFE003: .* a goroutine"
func c4(p *pool) error { r := &R{}; _, err := lib3.Call2(p.try2, r); r.N = 2; return err } // want "SAFE003: .* a goroutine"

// stop waits for what start started. d1 and d2 are free of races too: the use after a move does not see that wait.
func d1(p *pool) int { r := &R{}; lib3.Run(p.load, func(*R) { p.shut() }, r); return r.N } // want "SAFE003: .* passes it to a goroutine via lib3.Run"

func d2(p *pool) int { r := &R{}; lib3.Run2(p.load, func(*R) { p.shut() }, r); return r.N } // want "SAFE003: .* passes it to a goroutine via lib3.Run2"

type locked struct { mu sync.Mutex; N int }

func (p *pool) loadLocked(r *locked) { p.wg.Add(1); go func() { defer p.wg.Done(); r.N = 1 }() } // want "SAFE002"

func d3(p *pool) int { r := &locked{}; lib3.Run(p.loadLocked, func(*locked) { p.shut() }, r); return r.N }

func d4(p *pool) int { r := &locked{}; lib3.Run2(p.loadLocked, func(*locked) { p.shut() }, r); return r.N }

func race1() { j := &Job{}; lib3.Apply((*Job).start, j); j.done = false } // want "SAFE003: .* a goroutine"
func race2() { r := &runner{}; lib3.Apply((*runner).start, r); r.done = false } // want "SAFE003: .* a goroutine"
func race3(p *pool) {
	r := &R{}
	if err := lib3.Call(p.try, r); err == nil {
		r.N = 2 // want "SAFE003: .* a goroutine"
	}
}
func race4(p *pool) (r R) { lib3.Apply(p.load, &r); r.N = 2; return }                     // want "SAFE003: .* a goroutine"
func race5(p *pool) R     { r := R{}; lib3.Apply(p.load, &r); return r }                  // want "SAFE003: .* a goroutine"
func race6(p *pool) (r R) { defer println("x"); lib3.Apply(p.load, &r); r.N = 2; return } // want "SAFE003: .* a goroutine"
`,
		// Every function calls the one before twice: what is known of each must not double.
		"lib4/lib.go": `package lib4

type J struct{ N int }

func H0(f func(*J), j *J)    { f(j) }
func Quiet(f func(*J), j *J) { f(j) }
func H1(f func(*J), j *J)    { H0(f, j); H0(f, j) }
func H2(f func(*J), j *J)    { H1(f, j); H1(f, j) }
func H3(f func(*J), j *J)    { H2(f, j); H2(f, j) }
func H4(f func(*J), j *J)    { H3(f, j); H3(f, j) }
func H5(f func(*J), j *J)    { H4(f, j); H4(f, j) }
func H6(f func(*J), j *J)    { H5(f, j); H5(f, j) }
func H7(f func(*J), j *J)    { H6(f, j); H6(f, j) }
func H8(f func(*J), j *J)    { H7(f, j); H7(f, j) }
func H9(f func(*J), j *J)    { H8(f, j); H8(f, j) }
func H10(f func(*J), j *J)   { H9(f, j); H9(f, j) }
func H11(f func(*J), j *J)   { H10(f, j); H10(f, j) }
func H12(f func(*J), j *J)   { H11(f, j); H11(f, j) }
func H13(f func(*J), j *J)   { H12(f, j); H12(f, j) }
func H14(f func(*J), j *J)   { H13(f, j); H13(f, j) }
func H15(f func(*J), j *J)   { H14(f, j); H14(f, j) }
func H16(f func(*J), j *J)   { H15(f, j); H15(f, j) }
func H17(f func(*J), j *J)   { H16(f, j); H16(f, j) }
func H18(f func(*J), j *J)   { H17(f, j); H17(f, j) }
func H19(f func(*J), j *J)   { H18(f, j); H18(f, j) }
func H20(f func(*J), j *J)   { H19(f, j); H19(f, j) }
func H21(f func(*J), j *J)   { H20(f, j); H20(f, j) }
func H22(f func(*J), j *J)   { H21(f, j); H21(f, j) }
func H23(f func(*J), j *J)   { H22(f, j); H22(f, j) }
func H24(f func(*J), j *J)   { H23(f, j); H23(f, j) }
func H25(f func(*J), j *J)   { H24(f, j); H24(f, j) }
func H26(f func(*J), j *J)   { H25(f, j); H25(f, j) }
func H27(f func(*J), j *J)   { H26(f, j); H26(f, j) }
func H28(f func(*J), j *J)   { H27(f, j); H27(f, j) }
func H29(f func(*J), j *J)   { H28(f, j); H28(f, j) }
func H30(f func(*J), j *J)   { H29(f, j); H29(f, j) }
func H31(f func(*J), j *J)   { H30(f, j); H30(f, j) }
func H32(f func(*J), j *J)   { H31(f, j); H31(f, j) }
func H33(f func(*J), j *J)   { H32(f, j); H32(f, j) }
func H34(f func(*J), j *J)   { H33(f, j); H33(f, j) }
func H35(f func(*J), j *J)   { H34(f, j); H34(f, j) }
func H36(f func(*J), j *J)   { H35(f, j); H35(f, j) }
func H37(f func(*J), j *J)   { H36(f, j); H36(f, j) }
func H38(f func(*J), j *J)   { H37(f, j); H37(f, j) }
func H39(f func(*J), j *J)   { H38(f, j); H38(f, j) }
func H40(f func(*J), j *J)   { H39(f, j); H39(f, j) }
`,
		"twice/twice.go": `package twice

import "lib4"

type J = lib4.J

func use() {
	j := &J{}
	lib4.H40(s40, j)
	j.N++ // want "SAFE003: .* a goroutine"
}

func s0(j *J)  { go func() { j.N++ }() } // want "SAFE002"
func s1(j *J)  { s0(j); s0(j) }          // want "SAFE002" "SAFE002" "SAFE003"
func s2(j *J)  { s1(j); s1(j) }          // want "SAFE002" "SAFE002" "SAFE003"
func s3(j *J)  { s2(j); s2(j) }          // want "SAFE002" "SAFE002" "SAFE003"
func s4(j *J)  { s3(j); s3(j) }          // want "SAFE002" "SAFE002" "SAFE003"
func s5(j *J)  { s4(j); s4(j) }          // want "SAFE002" "SAFE002" "SAFE003"
func s6(j *J)  { s5(j); s5(j) }          // want "SAFE002" "SAFE002" "SAFE003"
func s7(j *J)  { s6(j); s6(j) }          // want "SAFE002" "SAFE002" "SAFE003"
func s8(j *J)  { s7(j); s7(j) }          // want "SAFE002" "SAFE002" "SAFE003"
func s9(j *J)  { s8(j); s8(j) }          // want "SAFE002" "SAFE002" "SAFE003"
func s10(j *J) { s9(j); s9(j) }          // want "SAFE002" "SAFE002" "SAFE003"
func s11(j *J) { s10(j); s10(j) }        // want "SAFE002" "SAFE002" "SAFE003"
func s12(j *J) { s11(j); s11(j) }        // want "SAFE002" "SAFE002" "SAFE003"
func s13(j *J) { s12(j); s12(j) }        // want "SAFE002" "SAFE002" "SAFE003"
func s14(j *J) { s13(j); s13(j) }        // want "SAFE002" "SAFE002" "SAFE003"
func s15(j *J) { s14(j); s14(j) }        // want "SAFE002" "SAFE002" "SAFE003"
func s16(j *J) { s15(j); s15(j) }        // want "SAFE002" "SAFE002" "SAFE003"
func s17(j *J) { s16(j); s16(j) }        // want "SAFE002" "SAFE002" "SAFE003"
func s18(j *J) { s17(j); s17(j) }        // want "SAFE002" "SAFE002" "SAFE003"
func s19(j *J) { s18(j); s18(j) }        // want "SAFE002" "SAFE002" "SAFE003"
func s20(j *J) { s19(j); s19(j) }        // want "SAFE002" "SAFE002" "SAFE003"
func s21(j *J) { s20(j); s20(j) }        // want "SAFE002" "SAFE002" "SAFE003"
func s22(j *J) { s21(j); s21(j) }        // want "SAFE002" "SAFE002" "SAFE003"
func s23(j *J) { s22(j); s22(j) }        // want "SAFE002" "SAFE002" "SAFE003"
func s24(j *J) { s23(j); s23(j) }        // want "SAFE002" "SAFE002" "SAFE003"
func s25(j *J) { s24(j); s24(j) }        // want "SAFE002" "SAFE002" "SAFE003"
func s26(j *J) { s25(j); s25(j) }        // want "SAFE002" "SAFE002" "SAFE003"
func s27(j *J) { s26(j); s26(j) }        // want "SAFE002" "SAFE002" "SAFE003"
func s28(j *J) { s27(j); s27(j) }        // want "SAFE002" "SAFE002" "SAFE003"
func s29(j *J) { s28(j); s28(j) }        // want "SAFE002" "SAFE002" "SAFE003"
func s30(j *J) { s29(j); s29(j) }        // want "SAFE002" "SAFE002" "SAFE003"
func s31(j *J) { s30(j); s30(j) }        // want "SAFE002" "SAFE002" "SAFE003"
func s32(j *J) { s31(j); s31(j) }        // want "SAFE002" "SAFE002" "SAFE003"
func s33(j *J) { s32(j); s32(j) }        // want "SAFE002" "SAFE002" "SAFE003"
func s34(j *J) { s33(j); s33(j) }        // want "SAFE002" "SAFE002" "SAFE003"
func s35(j *J) { s34(j); s34(j) }        // want "SAFE002" "SAFE002" "SAFE003"
func s36(j *J) { s35(j); s35(j) }        // want "SAFE002" "SAFE002" "SAFE003"
func s37(j *J) { s36(j); s36(j) }        // want "SAFE002" "SAFE002" "SAFE003"
func s38(j *J) { s37(j); s37(j) }        // want "SAFE002" "SAFE002" "SAFE003"
func s39(j *J) { s38(j); s38(j) }        // want "SAFE002" "SAFE002" "SAFE003"
func s40(j *J) { s39(j); s39(j) }        // want "SAFE002" "SAFE002" "SAFE003"
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "user", "cond", "third", "twice")
}
