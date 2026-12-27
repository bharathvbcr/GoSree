package ownership_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

// TestHandovers: a function of another package hands its argument to one that uses it on a goroutine
// (handover.go). Reported are uses that race with that for certain. In the functions a.., f.. and h1 to h4 there is
// no race, or it cannot be told. In b.., g.. and h5 there is; those without a want need a condition, a loop or an
// error to be looked at that the check does not decide.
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

func b01() { j := &J{}; lib.Apply(deep, j); j.N++ } // want "SAFE003: .* which uses it on a goroutine"
func b02() { j := &J{}; lib.Apply(param, j); j.N++ } // want "SAFE003: .* which uses it on a goroutine"
func b03() { j := &J{}; lib.Apply(named, j); j.N++ } // want "SAFE003: .* which uses it on a goroutine"
func b04() { j := &J{}; lib.Apply(nested, j); set(j) } // want "SAFE003: .* which uses it on a goroutine"
func b05() { j := &J{}; lib.Apply(inner, j); println(j.In.A) } // want "SAFE003: .* which uses it on a goroutine"
func b06() { j := &J{}; lib.Apply(whole, j); println(j.In.A) } // want "SAFE003: .* which uses it on a goroutine"
func b07() { j := &J{}; mid.Apply(w, j); j.N++ } // want "SAFE003: .* which uses it on a goroutine"
func b08() {
	j := &J{}
	if err := mid.Try(wErr, j); err == nil {
		j.N++ // want "SAFE003: .* which uses it on a goroutine"
	}
}
func b09() {
	j := &J{}
	if lib.Wraps(wErr, j) == nil {
		j.N++ // want "SAFE003: .* which uses it on a goroutine"
	}
}
func b10() { j := &J{}; lib.Timed(wErr, j); j.N++ }
func b11() {
	m := map[string]int{}
	lib.Map(func(m map[string]int) { go func() { m["a"] = 1 }() }, m) // want "SAFE002"
	m["b"] = 1 // want "SAFE003: .* which uses it on a goroutine"
}
func b12() {
	m := map[string]int{}
	lib.Map(func(m map[string]int) { go func() { m["a"] = 1 }() }, m) // want "SAFE002"
	for range m { // want "SAFE003: .* which uses it on a goroutine"
	}
}
func b13() { j := &J{}; lib.Gen(w, j); println(get(j)) } // want "SAFE003: .* which uses it on a goroutine"
func b14() { j := &J{}; lib.Panics(w, j); j.N++ } // want "SAFE003: .* which uses it on a goroutine"
func b15() { j := &J{}; (&lib.R{}).Run(w, j); j.N++ } // want "SAFE003: .* which uses it on a goroutine"
func b16() { j := &J{}; lib.Apply(w, j); lib.Apply(w, j) } // want "SAFE003: .* which uses it on a goroutine"
func b17() { j := &J{}; lib.Apply(w, j); go func() { j.N++ }() } // want "SAFE003: .* which uses it on a goroutine" "SAFE004"
func b18() {
	j := &J{}
	var g sync.WaitGroup
	lib.Apply(func(j *J) { g.Go(func() { j.N++ }) }, j) // want "SAFE002"
	j.N++ // want "SAFE003: .* which uses it on a goroutine"
	g.Wait()
}
func b19() {
	j := &J{}
	if err := lib.IfErr(true, w, j); err != nil {
		return
	}
	j.N++ // want "SAFE003: .* which uses it on a goroutine"
}
func b20() { j := &J{}; lib.Apply(arr, j); j.Arr[1] = 1 } // want "SAFE003: .* which uses it on a goroutine"
func b21() {
	m := map[string]int{}
	lib.Map(func(m map[string]int) { go func() { m["a"] = 1 }() }, m) // want "SAFE002"
	println(len(m)) // want "SAFE003: .* which uses it on a goroutine"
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

func g1()        { j := &J{}; lib.Apply(startN, j); j.N++ } // want "SAFE003: .* which uses it on a goroutine"
func g2() int    { j := &J{}; lib.Apply(startN, j); return j.N } // want "SAFE003: .* which uses it on a goroutine"
func g3()        { j := &J{}; lib.Apply(startN, j); startN(j) } // want "SAFE003: .* which uses it on a goroutine"
func g4()        { j := &J{}; lib.Apply(onlyReads, j); j.S = "y" } // want "SAFE003: .* which uses it on a goroutine"
func g5(p *pool) { j := &J{}; lib.Apply(p.run, j); j.N++; p.wg.Wait() } // want "SAFE003: .* which uses it on a goroutine"
func g6()        { j := &J{}; lib.Apply(func(j *J) { go func() { j.N++ }() }, j); j.N++ } // want "SAFE002" "SAFE003: .* which uses it on a goroutine"
func g7(b *J)    { lib.Apply(startN, b); b.N++ } // want "SAFE003: .* which uses it on a goroutine"
func g8() {
	j := &J{}
	for range 2 {
		lib.Apply(startN, j)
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
		j.N++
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
		j.N = i
		lib2.Apply(p.run, j)
		started = true
	}
	p.shut()
}
func b4(p *pool) {
	j := &J{}
	lib2.Apply(p.loud, j)
	if p.quiet {
		j.N++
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
	j.N++
}
func b7(p *pool) {
	j := &J{}
	lib2.Apply(p.run, j)
	if debug {
		j.N++
	}
}
func b8(p *pool) { j := &J{}; lib2.Apply(p.run, j); defer func() { p.shut(); j.N++ }() }
func d1(p *pool) {
	j := &J{}
	lib2.AfterWait(&p.wg, p.run, j)
	lib2.AfterWait(&p.wg, p.run, j)
	p.shut()
}
func d2(p *pool) {
	j := &J{}
	for range 3 {
		lib2.Apply(p.waitRun, j)
	}
}
func d3(p *pool) { j := &J{}; lib2.Apply(p.waitRun, j); lib2.Apply(p.waitRun, j) }
func d4(p *pool) { j := &J{}; lib2.Apply(p.semRun, j); lib2.Apply(p.semRun, j) }
func d6(p *pool) { j := &J{}; mid2.Both(&p.wg, p.run, j) }
func d7(p *pool) { j := &J{}; lib2.Sem(p.sem, p.run, j); lib2.Sem(p.sem, p.run, j) }
func e1(p *pool, b bool) {
	j := &J{}
	if err := lib2.Maybe(b, p.submit, j); err == nil {
		if !b {
			j.N++
		}
	}
}
func e2(p *pool) {
	j := &J{}
	if err := lib2.Maybe(false, p.submit, j); err == nil {
		j.N++
	}
}
func e3() {
	var p *pool
	j := &J{}
	if err := lib2.Safe(p.run, j); err != nil {
		j.N++
	}
}
func e4()        { var p *pool; j := &J{}; lib2.Safe2(p.run, j); j.N++ }
func e5(p *pool) { j := &J{}; lib2.Drop(p.guarded, j); j.N++ }
func e6(p *pool) {
	j := &J{}
	if err := lib2.Drop2(p.guarded, j); err == nil {
		j.N++
	}
}
func e7(p *pool) { j := &J{}; lib2.Pick(true, p.run, work, j); j.N++ }
func f1() {
	j := &J{}
	var left atomic.Int32
	left.Store(2)
	lib2.Apply(func(j *J) { go func() { j.N++; left.Add(-1) }() }, j) // want "SAFE002"
	if left.Add(-1) == 0 {
		j.N++
	}
}
func f2() {
	j := &J{}
	var left int32 = 2
	lib2.Apply(func(j *J) { go func() { j.N++; atomic.AddInt32(&left, -1) }() }, j) // want "SAFE002"
	if atomic.AddInt32(&left, -1) == 0 {
		println(j.N)
	}
}
func g1()        { j := &J{}; lib2.Apply(func(j *J) { go set(j, false) }, j); set(j, false) }  // want "SAFE002"
func g2()        { j := &J{}; lib2.Apply(func(j *J) { go mark(j, true) }, j); mark(j, false) } // want "SAFE002"
func h1(p *pool) { j := &J{}; lib2.Apply(p.run, j); fmt.Println(p); j.N++ }
func h2(p *pool) { j := &J{}; lib2.Apply(p.run, j); _ = fmt.Sprint(p); j.N++ }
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
	j.S = "ok" // want "SAFE003: .* which uses it on a goroutine"
	return nil
}
func race2(p *pool) error {
	j := &J{}
	if err := lib2.Step("s", p.guarded, j); err != nil {
		return err
	}
	j.S = "ok" // want "SAFE003: .* which uses it on a goroutine"
	return nil
}
func race3(p *pool) { j := &J{}; lib2.Apply(p.run, j); j.S = "queued"; p.shut() } // want "SAFE003: .* which uses it on a goroutine"
func race4(p *pool, async bool) {
	j := &J{}
	if async {
		lib2.Apply(p.run, j)
		j.N++ // want "SAFE003: .* which uses it on a goroutine"
	}
}
func race5(p *pool) { j := &J{}; lib2.Apply(p.run, j); work(j) } // want "SAFE003: .* which uses it on a goroutine"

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
	j.N++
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
	j.N++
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
		j.N++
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
	j.N++
}

func start(j *J) { go func() { j.N++ }() } // want "SAFE002"

func k7(b bool) {
	j := &J{}
	f := start
	if b {
		f = work
	}
	lib2.Apply(f, j)
	j.N++
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "user", "cond")
}
