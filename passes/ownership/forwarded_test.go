package ownership_test

import (
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

// TestForwardedMoves: a helper of another package hands its argument to a function that starts a goroutine with it, and
// that is a move (forwarded.go). In the functions r.. a use after it races, as the race detector shows, and in f.. none
// does, by one of the rules of forwarded.go. Of r09 the race is missed: the goroutine uses a pointer that was found in
// the argument before. Of open1 a caller can race.
func TestForwardedMoves(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"lib/lib.go": `package lib

import (
	"fmt"
	"sync"
)

type J struct {
	N, M int
	S    string
	B    []int
	In   struct{ A, B int }
	Arr  [4]int
	Next *J
}

func Apply(f func(*J), j *J)           { f(j) }
func Gen[T any](f func(T), v T)        { f(v) }
func Try(f func(*J) error, j *J) error { return f(j) }
func Touch(f func(*J), j *J)           { j.N = 0; f(j) }
func Twice(f func(*J) error, j *J) error {
	f(j)
	return f(j)
}
func ThenFail(f func(*J) error, j *J) error {
	if err := f(j); err != nil {
		return err
	}
	return fmt.Errorf("late")
}
func Loop(f func(*J) error, j *J) error {
	var err error
	for range 2 {
		err = f(j)
	}
	return err
}
func Two(f func(a, b *J), a, b *J)    { f(a, b) }
func Goes(f func(*J), j *J)           { go f(j) } // want "SAFE002"
func Both(f, g func(*J), j *J)        { f(j); g(j) }
func Then(f func(*J), j *J, g func()) { f(j); g() }
func Done(w *sync.WaitGroup)          { w.Done() }

type Runner interface{ Run(j *J) }

func Do(r Runner, j *J) { r.Run(j) }
`,
		"adv/adv.go": `package adv

import (
	"errors"
	"log"
	"sync"
	"lib"
)

type J = lib.J

type pool struct {
	wg, other sync.WaitGroup
	quiet     bool
	last      *J
}

var fails = errors.New("x")
var n int

func startN(j *J)      { go func() { j.N++ }() } // want "SAFE002"
func startNext(j *J)   { go func() { j.Next.N++ }() } // want "SAFE002"
func startAll(j *J)    { go func() { *j = J{} }() } // want "SAFE002"
func startB(j *J)      { go func() { j.B[0]++ }() } // want "SAFE002"
func startAlias(j *J)  { p := &j.M; go func() { *p++ }() } // want "SAFE002"
func startFrom(j *J)   { k := j.Next; go func() { k.N++ }() } // want "SAFE002"
func startCopy(j *J)   { k := j; go func() { k.M++ }() } // want "SAFE002"
func startHelper(j *J) { go func() { bump(&j.M) }() } // want "SAFE002"
func startMeth(j *J)   { go func() { inc(j) }() } // want "SAFE002"
func startIdx(j *J)    { i := n; go func() { j.Arr[i]++ }() } // want "SAFE002"
func startTwo(j *J)    { go func() { j.N++ }(); go func() { j.M++ }() } // want "SAFE002" "SAFE002" "SAFE003: .* a goroutine"
func startNested(j *J) { go func() { go func() { j.M++ }() }() } // want "SAFE002"
func bump(p *int)      { *p++ }
func inc(j *J)         { j.M++ }
func startThenErr(j *J) error {
	go func() { j.N++ }() // want "SAFE002"
	return fails
}
func startNil(j *J) error {
	go func() { j.N++ }() // want "SAFE002"
	return nil
}
func (p *pool) run(j *J)   { p.wg.Add(1); go func() { defer p.wg.Done(); j.N++ }() } // want "SAFE002"
func (p *pool) early(j *J) { p.wg.Add(1); go func() { p.wg.Done(); j.N++ }() } // want "SAFE002"
func (p *pool) lateDefer(j *J) {
	p.wg.Add(1)
	go func() { defer func() { j.N++ }(); defer p.wg.Done(); j.M++ }() // want "SAFE002"
}
func (p *pool) noAdd(j *J) { go func() { defer p.wg.Done(); j.N++ }() } // want "SAFE002"
func (p *pool) two(j *J) {
	p.wg.Add(1)
	go func() { defer p.wg.Done(); j.N++ }() // want "SAFE002"
	go func() { j.M++ }() // want "SAFE002" "SAFE003: .* a goroutine"
}
func (p *pool) keep(j *J) { p.last = j }
func (p *pool) shut()     { p.wg.Wait() }
func (p *pool) maybe(b bool) {
	if b {
		p.wg.Wait()
	}
}
func (p *pool) shutOther()    { p.other.Wait() }
func (p *pool) bumpWait(j *J) { j.N++; p.wg.Wait() }

type own struct{ n int }

func (*own) Run(j *J) { go func() { j.N++ }() } // want "SAFE002" Run:"ownership summary"

// races
func r01() { j := &J{}; lib.Apply(startN, j); log.SetFlags(0); j.N++ } // want "SAFE003: .* a goroutine"
func r02() {
	j := &J{}
	for range 2 {
		lib.Apply(startN, j) // want "SAFE003: .* a goroutine"
	}
}
func r03(b bool) {
	j := &J{}
	lib.Apply(startN, j)
	if b {
		j.N++ // want "SAFE003: .* a goroutine"
	}
}
func r04() { j := &J{Next: &J{}}; lib.Apply(startNext, j); j.Next.N++ } // want "SAFE003: .* a goroutine"
func r05() { j := &J{Next: &J{}}; k := j.Next; lib.Apply(startNext, j); k.N++ } // want "SAFE003: .* a goroutine"
func r06() { j := &J{}; lib.Apply(startAll, j); j.M++ } // want "SAFE003: .* a goroutine"
func r07() { j := &J{B: []int{1}}; lib.Apply(startB, j); j.B[0]++ } // want "SAFE003: .* a goroutine"
func r08() { j := &J{}; lib.Apply(startAlias, j); j.M++ } // want "SAFE003: .* a goroutine"
func r09() { j := &J{Next: &J{}}; lib.Apply(startFrom, j); j.Next.N++ }
func r10() { j := &J{}; lib.Apply(startCopy, j); j.M++ } // want "SAFE003: .* a goroutine"
func r11() { j := &J{}; lib.Apply(startHelper, j); j.M++ } // want "SAFE003: .* a goroutine"
func r12() { j := &J{}; lib.Apply(startMeth, j); j.M++ } // want "SAFE003: .* a goroutine"
func r13() { j := &J{}; lib.Apply(startIdx, j); j.Arr[0]++ } // want "SAFE003: .* a goroutine"
func r14() { j := &J{}; lib.Apply(startTwo, j); j.M++ } // want "SAFE003: .* a goroutine"
func r15() { j := &J{}; lib.Apply(startNested, j); j.M++ } // want "SAFE003: .* a goroutine"
func r16() {
	j := &J{}
	if err := lib.Try(startThenErr, j); err != nil {
		j.N++ // want "SAFE003: .* a goroutine"
	}
}
func r17() {
	j := &J{}
	if err := lib.ThenFail(startNil, j); err != nil {
		j.N++ // want "SAFE003: .* a goroutine"
	}
}
func r18() {
	j, k := &J{}, 0
	f := func(j *J) error {
		if k++; k > 1 {
			return fails
		}
		go func() { j.N++ }() // want "SAFE002"
		return nil
	}
	if err := lib.Twice(f, j); err != nil {
		j.N++ // want "SAFE003: .* a goroutine"
	}
}
func r19() {
	j, k := &J{}, 0
	f := func(j *J) error {
		if k++; k > 1 {
			return fails
		}
		go func() { j.N++ }() // want "SAFE002"
		return nil
	}
	if err := lib.Loop(f, j); err != nil {
		j.N++ // want "SAFE003: .* a goroutine"
	}
}
func r20(p *pool)         { j := &J{}; lib.Apply(p.early, j); p.wg.Wait(); j.N++ } // want "SAFE003: .* a goroutine"
func r21(p *pool)         { j := &J{}; lib.Apply(p.lateDefer, j); p.wg.Wait(); j.N++ } // want "SAFE003: .* a goroutine"
func r22(p *pool)         { j := &J{}; lib.Apply(p.noAdd, j); p.other.Wait(); j.N++ } // want "SAFE003: .* a goroutine"
func r23(p *pool)         { j := &J{}; lib.Apply(p.two, j); p.wg.Wait(); j.M++ } // want "SAFE003: .* a goroutine"
func r24(p *pool)         { j := &J{}; lib.Apply(p.run, j); p.shutOther(); j.N++ } // want "SAFE003: .* a goroutine"
func r25(p *pool, b bool) { j := &J{}; lib.Apply(p.run, j); p.maybe(b); j.N++ } // want "SAFE003: .* a goroutine"
func r26(p *pool)         { j := &J{}; q := &pool{}; lib.Apply(p.run, j); q.wg.Wait(); j.N++ } // want "SAFE003: .* a goroutine"
func r27(p *pool)         { j := &J{}; lib.Apply(p.run, j); p.bumpWait(j) } // want "SAFE003: .* a goroutine"
func r28(p *pool) *J      { j := &J{}; lib.Apply(p.run, j); defer p.wg.Wait(); j.N++; return j } // want "SAFE003: .* a goroutine"
func r29(b bool) {
	j := &J{}
	for i := range 2 {
		c := (i == 0) == b
		if c {
			lib.Apply(startN, j)
		}
		if !c {
			j.N++ // want "SAFE003: .* a goroutine"
		}
	}
}
func r30() {
	js := []*J{{}, {}}
	for _, j := range js {
		lib.Apply(startN, j)
	}
	js[0].N++ // want "SAFE003: .* a goroutine"
}
func r31() {
	js := []*J{{}, {}}
	for _, j := range js {
		lib.Apply(startN, j)
		j.N++ // want "SAFE003: .* a goroutine"
	}
}
func r32() {
	js := make([]J, 2)
	for range 2 {
		lib.Apply(startN, &js[0]) // want "SAFE003: .* a goroutine"
	}
}
func r33() {
	js := make([]J, 2)
	for i := range js {
		lib.Apply(startN, &js[i])
		js[i].N++ // want "SAFE003: .* a goroutine"
	}
}
func r34() {
	j := &J{}
	js := []*J{j, j}
	for _, j := range js { // want "SAFE003: .* a goroutine"
		lib.Apply(startN, j)
	}
}
func r35() {
	js := make([]J, 2)
	for i := range 4 {
		lib.Apply(startN, &js[i%2]) // want "SAFE003: .* a goroutine"
	}
}
func r36() {
	js := make([]J, 2)
	for i := range js {
		lib.Apply(startN, &js[i])
	}
	for i := range js {
		js[i].N++ // want "SAFE003: .* a goroutine"
	}
}
func r37(p *pool) {
	var out []*J
	for range 2 {
		j := &J{}
		lib.Apply(p.run, j)
		out = append(out, j) // want "SAFE003: .* a goroutine" "SAFE003: .* a goroutine"
		out[0].N++
	}
	p.wg.Wait()
}
func r38(p *pool) {
	var out []*J
	j := &J{}
	lib.Apply(p.run, j)
	out = append(out, j) // want "SAFE003: .* a goroutine"
	for _, k := range out {
		k.N++
	}
	p.wg.Wait()
}
func r39() { j := &J{}; lib.Goes(func(j *J) { j.M++; startN(j) }, j); j.M++ } // want "SAFE002" "SAFE003: .* a goroutine"
func r40() { j := &J{}; lib.Both(startN, startMeth, j); j.M++ } // want "SAFE003: .* a goroutine"
func r41() { j := &J{}; lib.Do(&own{}, j); j.N++ } // want "SAFE003: .* a goroutine"
func r42() { j := &J{}; lib.Apply(startMeth, j); inc(j) } // want "SAFE003: .* a goroutine"
func r43() { j := &J{}; lib.Apply(startN, j); p := &j.N; *p = 3 } // want "SAFE003: .* a goroutine"
func r44() { j := &J{}; lib.Apply(startN, j); k := *j; _ = k.N; println(k.M) } // want "SAFE003: .* a goroutine"
func r45() {
	m := map[string]int{}
	lib.Gen(func(m map[string]int) { go func() { m["a"]++ }() }, m) // want "SAFE002"
	m["b"]++ // want "SAFE003: .* a goroutine"
}
func r46() {
	m := map[string]*J{"a": {}}
	lib.Gen(func(m map[string]*J) { go func() { m["a"].N++ }() }, m) // want "SAFE002"
	m["a"].N++ // want "SAFE003: .* a goroutine"
}
func r47() { s := make([]int, 3); lib.Gen(func(s []int) { go func() { s[1]++ }() }, s); s[1]++ } // want "SAFE002" "SAFE003: .* a goroutine"
func r48() {
	s := make([]int, 1, 3)
	lib.Gen(func(s []int) { go func() { s = append(s[:1], 4) }() }, s) // want "SAFE002"
	s = append(s, 1) // want "SAFE003: .* a goroutine"
	println(s[1])
}
func r49() { t := struct{ a, b J }{}; lib.Apply(startN, &t.a); t.a.N++ } // want "SAFE003: .* a goroutine"
func r50() {
	t := struct{ a, b J }{}
	lib.Apply(startN, &t.a)
	lib.Gen(func(p *struct{ a, b J }) { p.a.N++ }, &t) // want "SAFE003: .* a goroutine"
}
func r51()        { j := &J{}; lib.Apply(startN, j); func() { j.N++ }() } // want "SAFE003: .* a goroutine"
func r52(p *pool) { j := &J{}; func() { defer p.shut(); j.M++ }(); lib.Apply(p.run, j); j.N++ } // want "SAFE003: .* a goroutine"
func r53(b bool) {
	j := &J{}
	c := b
	if c {
		lib.Apply(startN, j)
	}
	c = !c
	if !c {
		j.N++ // want "SAFE003: .* a goroutine"
	}
}
func r54() { j := &J{}; j.Next = j; lib.Apply(startN, j); j.Next.N++ } // want "SAFE003: .* a goroutine"
func r55() { a, b := &J{}, &J{}; lib.Two(func(a, b *J) { startN(a); startN(b) }, a, b); b.N++ } // want "SAFE002" "SAFE002" "SAFE003: .* a goroutine"
func r56(p *pool) {
	j := &J{}
	for range 2 {
		lib.Apply(p.run, j)
		j.N++ // want "SAFE003: .* a goroutine"
		p.wg.Wait()
	}
}
func r57() { j := &J{}; lib.Apply(startN, j); println(j.S, j.N) } // want "SAFE003: .* a goroutine"
func r58() { j := &J{}; lib.Gen(func(p **J) { go func() { (*p).N++ }() }, &j); j.N++ } // want "SAFE002" "SAFE003: .* a goroutine"
func r59() { j := &J{}; lib.Gen(func(p **J) { go func() { *p = nil }() }, &j); println(j) } // want "SAFE002" "SAFE003: .* a goroutine"
func r60(b bool) {
	j := &J{}
	if err := lib.Try(func(j *J) error {
		go func() { j.N++ }() // want "SAFE002"
		if b {
			return fails
		}
		return nil
	}, j); err != nil {
		j.N++ // want "SAFE003: .* a goroutine"
	}
}

func r61() {
	j := &J{}
	hook := func() { j.N++ }
	lib.Apply(func(j *J) { go func() { j.M++; hook() }() }, j) // want "SAFE002" "SAFE004"
	j.N++ // want "SAFE003: .* a goroutine"
}
func r62() {
	j := &J{}
	k := j
	lib.Apply(func(j *J) { go func() { j.M++; k.N++ }() }, j) // want "SAFE002" "SAFE004"
	j.N++ // want "SAFE003: .* a goroutine"
}
func r63(p *pool) {
	j := &J{}
	p.last = j
	lib.Apply(func(j *J) { go func() { j.M++; p.last.N++ }() }, j) // want "SAFE002" "SAFE002" "SAFE004"
	j.N++ // want "SAFE003: .* a goroutine"
}

// free
func f01()           { j := &J{}; lib.Apply(startN, j); j.M++ }
func f02()           { j := &J{}; lib.Apply(startN, j); bump(&j.M) }
func f03()           { j := &J{}; lib.Apply(startN, j); inc(j) }
func f04(p *pool) *J { j := &J{}; lib.Apply(p.run, j); p.shut(); return j }
func f05() {
	j := &J{}
	lib.Apply(startN, j)
	if j == nil {
		return
	}
}
func f06(p *pool, b bool) {
	j := &J{}
	if b {
		lib.Apply(p.run, j)
	} else {
		j.N++
	}
	if b {
		p.shut()
	}
	j.N++
}
func f07(p *pool) {
	js := make([]J, 3)
	for i := range js {
		js[i].M = i
		lib.Apply(p.run, &js[i])
	}
	p.wg.Wait()
	println(js[0].N)
}
func f08(p *pool) []*J {
	js := []*J{{}, {}}
	for i := 0; i < len(js); i++ {
		lib.Apply(p.run, js[i])
	}
	p.shut()
	return js
}
func f09() error {
	j := &J{}
	if err := lib.Try(startNil, j); err != nil {
		j.N++
		return err
	}
	return nil
}
func f10() {
	js := make([]J, 3)
	for i := range js {
		lib.Apply(startN, &js[i])
	}
}
func f11() {
	js := map[int]*J{1: {}, 2: {}}
	for _, j := range js {
		lib.Apply(startN, j)
	}
}
func f13(p *pool) []*J {
	var out []*J
	for range 3 {
		j := &J{}
		lib.Apply(p.run, j)
		out = append(out, j)
	}
	p.wg.Wait()
	return out
}
func f14(p *pool) *J { j := &J{}; lib.Apply(p.run, j); defer p.wg.Wait(); return j }
func f15() int       { j := &J{S: "x"}; lib.Apply(startN, j); return len(j.S) }
func f16() {
	j := &J{}
	lib.Apply(func(j *J) { go func() { j.Arr[1] = 1 }() }, j) // want "SAFE002"
	j.Arr[2] = 1
	for i := range j.Arr {
		println(i)
	}
}
func f17() { j := &J{}; lib.Apply(func(j *J) { go func() { println(j.S) }() }, j); println(len(j.S)) } // want "SAFE002"
func f18(b bool) {
	j := &J{}
	lib.Apply(func(j *J) {
		if b {
			startN(j) // want "SAFE002"
		}
	}, j)
	if !b {
		j.N++
	}
}

// A result that others get to while the goroutine runs, and a turn that is not known to be another element's.
func open1() *J { j := &J{}; lib.Apply(startN, j); return j } // want "SAFE003: .* a goroutine"
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "adv")
}

// TestForwardedMovesDoubt: where a rule of forwarded.go cannot prove that there is no race it says nothing, and the use
// is reported. The race detector finds a race in every function r.. and none in f.. . In open.. it finds none either,
// but nothing here tells them from one with a race; main reports them too.
func TestForwardedMovesDoubt(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"lib/lib.go": `package lib

import (
	"errors"
	"sync"
)

type J struct {
	N, M int
	Arr  [4]int
	Buf  []int
	P    *int
	Next *J
	F    func()
}

// Q does not move: it may be locked.
type Q struct {
	N, M int
	Mu   sync.Mutex
}

func NewRing() *J { j := &J{}; j.Next, j.P, j.Buf = j, &j.N, j.Arr[:]; return j }

func Apply[T any](f func(T), v T)           { f(v) }
func Try[T any](f func(T) error, v T) error { return f(v) }
func Both(f func(j *J, p *int), j *J)       { f(j, &j.M) }

var Err = errors.New("x")
`,
		"adv/adv.go": `package adv

import (
	"errors"
	"lib"
	"sync"
)

type J = lib.J
type Q = lib.Q

type pool struct {
	wg sync.WaitGroup
	j  *J
	js []*J
}

func start(j *J)     { go func() { j.N++ }() } // want "SAFE002"
func startArr(j *J)  { go func() { j.Arr[0]++ }() } // want "SAFE002"
func startNext(j *J) { go func() { j.Next = nil }() } // want "SAFE002"
func startDeep(j *J) { // the goroutine follows a pointer
	go func() { // want "SAFE002"
		if j.Next != nil {
			j.Next.N++
		}
		j.N++
	}()
}
func startErr(j *J) error {
	if j.M == 1 {
		return lib.Err
	}
	go func() { j.N++ }() // want "SAFE002"
	return nil
}
func (p *pool) run(j *J) { p.wg.Add(1); go func() { defer p.wg.Done(); j.N++ }() } // want "SAFE002"

// A: the loop is run again before a wait, over the same slice.
func r01() {
	js := []*J{{}, {}}
	for range 2 {
		for _, j := range js { // want "SAFE003: .* a goroutine"
			lib.Apply(start, j)
		}
	}
}
func r02() {
	js := make([]J, 2)
	for range 2 {
		for i := range js {
			lib.Apply(start, &js[i]) // want "SAFE003: .* a goroutine"
		}
	}
}
func r03() {
	js, n := []*J{{}, {}}, 0
again:
	for i := len(js) - 1; i >= 0; i-- {
		lib.Apply(start, js[i]) // want "SAFE003: .* a goroutine"
	}
	if n++; n < 2 {
		goto again
	}
}
func r04() {
	js := []*J{{}, {}}
	round := func() {
		for _, j := range js { // want "SAFE003: .* a goroutine"
			lib.Apply(start, j) // want "SAFE002: .* not owned here"
		}
	}
	round()
	round()
}
func r05() {
	p := &pool{js: []*J{{}, {}}}
	p.round()
	p.round()
}
func (p *pool) round() {
	for _, j := range p.js { // want "SAFE003: .* a goroutine"
		lib.Apply(start, j) // want "SAFE002: .* not owned here"
	}
}
func r06() {
	js, n := make([]*J, 256), 0
	for i := range js {
		js[i] = &J{}
	}
	for i := uint8(0); n < 300; i++ {
		n++
		lib.Apply(start, js[i]) // want "SAFE003: .* a goroutine"
	}
}
func r07() {
	js := map[int]*J{1: {}, 2: {}}
	for range 2 {
		for _, j := range js { // want "SAFE003: .* a goroutine"
			lib.Apply(start, j) // want "SAFE003: .* a goroutine"
		}
	}
}
func r08() {
	js := []*J{{}, {}}
	js[1].Next = js[0]
	for _, j := range js { // want "SAFE003: .* a goroutine"
		if j.Next != nil {
			j.Next.N = 3
		}
		lib.Apply(start, j)
	}
}
func r09() {
	js := []*J{{}, {}}
	js[1].Next = js[0]
	for _, j := range js { // want "SAFE003: .* a goroutine"
		lib.Apply(startDeep, j)
	}
}
func r10() {
	a, b := &J{}, &J{}
	for i := range 4 {
		js := []*J{a, b} // want "SAFE003: .* a goroutine" "SAFE003: .* a goroutine"
		lib.Apply(start, js[i%2])
	}
}
func f01(p *pool) {
	js := []*J{{}, {}}
	for range 2 {
		for _, j := range js {
			j.M++
			lib.Apply(p.run, j)
		}
		p.wg.Wait()
	}
}

type jobs struct{ js []*J }

func f02(p *pool) { w := &jobs{[]*J{{}, {}}}; w.waited(p); w.waited(p) }
func (w *jobs) waited(p *pool) {
	for _, j := range w.js {
		lib.Apply(p.run, j) // want "SAFE002: .* not owned here"
	}
	p.wg.Wait()
}
func f03() {
	js := make([]J, 3)
	for i := len(js) - 1; i >= 0; i-- {
		js[i].M = i
		lib.Apply(start, &js[i])
	}
}
func open1() {
	for range 2 {
		js := []*J{{}, {}}
		for _, j := range js { // want "SAFE003: .* a goroutine"
			lib.Apply(start, j)
		}
	}
}
func open2() { var t struct{ a, b J }; lib.Apply(start, &t.a); lib.Apply(start, &t.b) } // want "SAFE003: .* a goroutine"

// B: a pointer in a part that the goroutine leaves alone leads back.
func r11() { j := lib.NewRing(); lib.Apply(start, j); j.Next.N = 3 } // want "SAFE003: .* a goroutine"
func r12() { j := lib.NewRing(); lib.Apply(start, j); *j.P = 3 } // want "SAFE003: .* a goroutine"
func r13() { j := lib.NewRing(); lib.Apply(startArr, j); j.Buf[0] = 3 } // want "SAFE003: .* a goroutine"
func r14() { j := &J{}; j.P = &j.N; lib.Apply(start, j); println(*j.P) } // want "SAFE003: .* a goroutine"
func r15() { j := lib.NewRing(); lib.Apply(start, j); up(j) } // want "SAFE003: .* a goroutine"
func up(j *J) { j.Next.N++ }

type node struct {
	child *child
	any   interface{ bump() }
	f     func()
	v     int
}
type child struct{ up *node }

func (n *node) bump()  { n.v++ }
func (c *child) bump() { c.up.v++ }
func newNode() *node {
	n := &node{}
	n.child, n.any, n.f = &child{n}, n, func() { n.v++ }
	return n
}
func startV(n *node) { go func() { n.v++ }() } // want "SAFE002"
func r16()           { n := newNode(); lib.Apply(startV, n); n.child.bump() } // want "SAFE003: .* a goroutine"
func r17()           { n := newNode(); lib.Apply(startV, n); n.any.bump() } // want "SAFE003: .* a goroutine"
func r18()           { n := newNode(); lib.Apply(startV, n); n.f() } // want "SAFE003: .* a goroutine"

var last *J // want "SAFE006"

func startLast(j *J) { go func() { j.N++; last.M++ }() } // want "SAFE002"
func keep(j *J) *J   { last = j; return j }
func r19()           { j := keep(&J{}); lib.Apply(startLast, j); j.M++ } // want "SAFE002" "SAFE003: .* a goroutine" "SAFE004"
func r20()           { j := &J{}; lib.Both(func(j *J, p *int) { go func() { j.N++; *p++ }() }, j); j.M++ } // want "SAFE002" "SAFE003: .* a goroutine"
func f04() { // the memory of the field, and not what it leads to
	j := lib.NewRing()
	lib.Apply(start, j)
	if j.M++; j.Next != nil && len(j.Buf) > 0 {
		j.Next = nil
	}
}
func open3() { j := &J{Next: &J{}}; lib.Apply(start, j); j.Next.N = 3 } // want "SAFE003: .* a goroutine"

// C: the condition, or the error, is of one call, and the value was there before it.
func r21() {
	j := &J{}
	g := func(b bool) {
		if b {
			lib.Apply(start, j) // want "SAFE002: .* not owned here"
		}
		if !b {
			j.N = 3 // want "SAFE003: .* a goroutine"
		}
	}
	g(true)
	g(false)
}
func (p *pool) either(b bool) {
	if b {
		lib.Apply(start, p.j) // want "SAFE002: .* not owned here"
	}
	if !b {
		p.j.N = 3 // want "SAFE003: .* a goroutine"
	}
}
func r22() { p := &pool{j: &J{}}; p.either(true); p.either(false) }
func (p *pool) try() {
	if err := lib.Try(startErr, p.j); err != nil { // want "SAFE002: .* not owned here"
		p.j.N = 3 // want "SAFE003: .* a goroutine"
	}
	p.j.M = 1
}
func r23() { p := &pool{j: &J{}}; p.try(); p.try() }
func f05(b bool) {
	j := &J{}
	if b {
		lib.Apply(start, j)
	}
	if !b {
		j.N = 3
	}
}
func f06(p *pool) { w := &one{&J{}}; w.waits(p, true); w.waits(p, false) }

type one struct{ j *J }

func (w *one) waits(p *pool, b bool) {
	j := w.j
	if b {
		lib.Apply(p.run, j) // want "SAFE002: .* not owned here"
	}
	if !b {
		j.N = 3
	}
	p.wg.Wait()
}

// D: a value that is thrown away is read.
func r24() { j := &J{}; lib.Apply(start, j); _ = j.N } // want "SAFE003: .* a goroutine"
func r25() { j := &J{}; lib.Apply(start, j); _ = *j } // want "SAFE003: .* a goroutine"
func r26() { j := &J{}; lib.Apply(startNext, j); _ = j.Next } // want "SAFE003: .* a goroutine"
func r27() { j := &J{}; lib.Apply(startArr, j); _ = j.Arr } // want "SAFE003: .* a goroutine"
func r28() { j := &J{}; lib.Apply(func(j *J) { go func() { _ = j.N }() }, j); j.N = 1 } // want "SAFE002" "SAFE003: .* a goroutine"
func startQ(q *Q) { go func() { q.N++ }() } // want "SAFE002"
func r29()        { q := &Q{}; lib.Apply(startQ, q); _ = q.N } // want "SAFE003: .* a goroutine"
func f07()        { j := &J{}; lib.Apply(start, j); _ = &j.N; _ = j.Next; _ = j.M }
func f08() {
	j := &J{}
	lib.Apply(startArr, j)
	for i := range j.Arr {
		println(i, len(j.Arr))
	}
}
func f09() { q := &Q{}; lib.Apply(startQ, q); _ = &q.N; _ = q.M }

// E: a function that fails whenever it has started the goroutine, so nothing runs where there is no error.
func fails1(q *Q) error { go func() { q.N++ }(); return lib.Err } // want "SAFE002"
func fails2(q *Q) error { go func() { q.N++ }(); return errors.New("a") } // want "SAFE002"
func fails3(q *Q) error { go func() { q.N++ }(); return fail() } // want "SAFE002"
func fails4(q *Q) error {
	go func() { q.N++ }() // want "SAFE002"
	if lib.Err != nil {
		return lib.Err
	}
	return nil
}
func fail() error { return lib.Err }
func works(q *Q) error {
	if q == nil {
		return lib.Err
	}
	go func() { q.N++ }() // want "SAFE002"
	return nil
}
func f10() {
	q := &Q{}
	if err := lib.Try(fails1, q); err == nil {
		q.N = 3
	}
}
func f11() {
	q := &Q{}
	if err := lib.Try(fails2, q); err != nil {
		return
	}
	q.N = 3
}
func f12() {
	q := &Q{}
	if err := lib.Try(fails3, q); err == nil {
		q.N = 3
	}
}
func f13() {
	q := &Q{}
	if err := lib.Try(fails4, q); err == nil {
		q.N = 3
	}
}
func r30() {
	q := &Q{}
	if err := lib.Try(works, q); err == nil {
		q.N = 3 // want "SAFE003: .* a goroutine"
	}
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "adv")
}

// The error is that of the last call, so in a loop it says nothing of what was started in an earlier turn. The race
// detector reports each function whose name begins with r, and none of the others.
func TestForwardedErrorInLoop(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"lib/lib.go": `package lib

import "errors"

type J struct {
	N, K int
	Next *J
}

func Many(n int) []*J {
	js := make([]*J, n)
	for i := range js {
		js[i] = &J{K: i}
	}
	return js
}

func Try[T any](f func(T) error, v T) error         { return f(v) }
func Try2[T any](f func(T) error, v T) (int, error) { return 0, f(v) }
func Apply[T any](f func(T), v T)                   { f(v) }

var Err = errors.New("x")
`,
		"loop/loop.go": `package loop

import (
	"errors"
	"lib"
	"sync"
)

type J = lib.J

type pool struct{ wg sync.WaitGroup }

// The last of three fails.
func start(j *J) error {
	if j.K == 2 {
		return lib.Err
	}
	go func() { j.N++ }() // want "SAFE002"
	return nil
}
func (p *pool) start(j *J) error {
	if j.K == 2 {
		return lib.Err
	}
	p.wg.Add(1)
	go func() { defer p.wg.Done(); j.N++ }() // want "SAFE002"
	return nil
}

// The error is of the last call. What was started in an earlier turn still runs.
func r01() {
	js := lib.Many(3)
	for i, j := range js {
		if err := lib.Try(start, j); err != nil {
			for _, q := range js[:i] { // want "SAFE003: .* a goroutine"
				q.N = 0
			}
			return
		}
	}
}
func r02() {
	js := lib.Many(3)
	for _, j := range js {
		if err := lib.Try(start, j); err != nil {
			for _, q := range js { // want "SAFE003: .* a goroutine"
				q.N = 0
			}
			return
		}
	}
}
func r03() {
	js := lib.Many(3)
	for i := range js {
		if err := lib.Try(start, js[i]); err != nil {
			for i--; i >= 0; i-- {
				js[i].N = 0 // want "SAFE003: .* a goroutine"
			}
			return
		}
	}
}
func reset(js []*J) {
	for _, q := range js {
		q.N = 0
	}
}
func r04() {
	js := lib.Many(3)
	for i, j := range js {
		if err := lib.Try(start, j); err != nil {
			reset(js[:i]) // want "SAFE003: .* a goroutine"
			return
		}
	}
}
func r05(p *pool) {
	js := lib.Many(3)
	for i, j := range js {
		if err := lib.Try(p.start, j); err != nil {
			reset(js[:i]) // want "SAFE003: .* a goroutine"
			p.wg.Wait()
			return
		}
	}
	p.wg.Wait()
}
func r06() (sum int) {
	js := lib.Many(3)
	for _, j := range js {
		if err := lib.Try(start, j); err != nil {
			for _, q := range js { // want "SAFE003: .* a goroutine"
				sum += q.N
			}
			break
		}
	}
	return sum
}
func r07() {
	js := lib.Many(3)
	for _, j := range js {
		if err := lib.Try(start, j); err != nil {
			js[0].N++ // want "SAFE003: .* a goroutine"
		}
	}
}
func r08() {
	js := lib.Many(3)
	for i := range js {
		if _, err := lib.Try2(start, js[i]); err != nil {
			js[i-1].N++ // want "SAFE003: .* a goroutine"
		}
	}
}
func r09() {
	js := make([]J, 3)
	js[2].K = 2
	for i := range js {
		if err := lib.Try(start, &js[i]); errors.Is(err, lib.Err) {
			js[0].N++ // want "SAFE003: .* a goroutine"
		}
	}
}
func r10() {
	js := map[int]*J{0: {}, 1: {}, 2: {K: 2}, 3: {K: 2}}
	for _, j := range js {
		if err := lib.Try(start, j); err != nil {
			for _, q := range js { // want "SAFE003: .* a goroutine"
				q.N = 0
			}
		}
	}
}
func r11(p *pool) {
	var out []*J
	for i := range 3 {
		j := &J{K: i}
		if err := lib.Try(p.start, j); err != nil {
			for _, q := range out {
				q.N = 0
			}
			break
		}
		out = append(out, j) // want "SAFE003: .* a goroutine" "SAFE003: .* a goroutine"
	}
	p.wg.Wait()
}
func r12() {
	js := [3]*J{{}, {}, {K: 2}}
	for i := 0; i < len(js); {
		if err := lib.Try(start, js[i]); err != nil {
			js[0].N++ // want "SAFE003: .* a goroutine"
		}
		i++
	}
}
func r13(p *pool) { // the loop is run again after the error
	js := lib.Many(3)
	for range 2 {
		for _, j := range js { // want "SAFE003: .* a goroutine"
			if err := lib.Try(p.start, j); err != nil {
				break
			}
		}
	}
	p.wg.Wait()
}

// The element of this turn, which was not started, and a rollback after the wait.
func f01() error {
	js := lib.Many(3)
	for _, j := range js {
		if err := lib.Try(start, j); err != nil {
			j.N = 0
			return err
		}
	}
	return nil
}
func f02() {
	js := lib.Many(3)
	for i := range js {
		if err := lib.Try(start, js[i]); err != nil {
			js[i].N = 0
		}
	}
}
func f03() {
	js := make([]J, 3)
	js[1].K = 2
	for i := range js {
		if err := lib.Try(start, &js[i]); err != nil {
			js[i].N = 0
			continue
		}
	}
}
func f04() {
	js := map[int]*J{0: {}, 1: {}, 2: {K: 2}}
	for _, j := range js {
		if err := lib.Try(start, j); err != nil {
			j.N = 0
		}
	}
}
func f05(p *pool) {
	js := lib.Many(3)
	for i, j := range js {
		if err := lib.Try(p.start, j); err != nil {
			p.wg.Wait()
			reset(js[:i])
			return
		}
	}
	p.wg.Wait()
}
func f06(p *pool) error { // stops at the first error, and what was started is not touched
	js := lib.Many(3)
	var err error
	for _, j := range js {
		if err = lib.Try(p.start, j); err != nil {
			break
		}
	}
	p.wg.Wait()
	reset(js)
	return err
}
func f07(p *pool, js []*J) error {
	defer p.wg.Wait()
	for _, j := range js {
		if err := lib.Try(p.start, j); err != nil { // want "SAFE002: .* not owned here"
			j.N = 0
			return err
		}
	}
	return nil
}
func f08(p *pool) {
	var out []*J
	for i := range 3 {
		j := &J{K: i}
		if err := lib.Try(p.start, j); err != nil {
			j.N = 0
			break
		}
		out = append(out, j)
	}
	p.wg.Wait()
	reset(out)
}
func f09() { // again until it is started once
	j := &J{K: 2}
	for range 3 {
		if err := lib.Try(start, j); err == nil {
			return
		}
		j.K--
	}
}
func f10(b bool) { // the condition is the same in every turn
	js := lib.Many(2)
	for i := range js {
		if b {
			lib.Try(start, js[i])
		}
		if !b {
			js[0].N++
		}
	}
}
func f11(p *pool) {
	for range 2 {
		js := lib.Many(3)
		for _, j := range js {
			if err := lib.Try(p.start, j); err != nil {
				j.N = 0
				break
			}
		}
		p.wg.Wait()
	}
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "loop")
}
