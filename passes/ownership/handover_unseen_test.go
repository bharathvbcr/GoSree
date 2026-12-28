package ownership

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

// What a helper of another package hands to a method of this package is judged by the body of the method, and what it
// hands to one of a third package only by what is certain (unseenMove, usesAfter). Functions c.. have no race and
// those named r.. have one, as go test -race says. Without a want are races that are missed, since the helper may wait
// (r09) or may not start anything (r26), the call may have failed (r23), or the wait may be the one for this goroutine
// (r27); with one are conds.c04, whose second branch is never taken, and bodies.c02, whose group is in a struct literal.
// bodies.r08 follows a pointer that the method keeps, and in bodies.r10 the method fails after the start. In helpers.r07
// the job is not the only argument, and helpers.r18 uses in one loop what another has handed over. In two.c05, c06,
// c07 and c09 the method is of this package, and a use that another variable keeps apart is reported, as after a
// function (forwarded.go). In two.r15 the error of the call says nothing, as neither side does anything with it.
func TestUnseenForwards(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"handed/lib/l.go": handedLib,
		"handed/own/o.go": handedOwn,
		"handed/unseen/a.go": `package unseen

import (
	"os"
	"sync"

	"handed/lib"
	"handed/own"
)

type J = lib.J

type pool struct {
	wg     sync.WaitGroup
	closed bool
	last   *J
}

func (p *pool) Put(j *J)   { p.wg.Add(1); go func() { defer p.wg.Done(); j.N++ }() } // want Put:"ownership summary" "SAFE002"
func (p *pool) Start(j *J) { p.Put(j) } // want Start:"ownership summary" "SAFE002"
func (p *pool) Stop(j *J)  { p.wg.Wait() } // want Stop:"ownership summary"
func (p *pool) Wait()      { p.wg.Wait() } // want Wait:"ownership summary"
func (p *pool) Try(j *J) error { // want Try:"ownership summary"
	if p.closed {
		return os.ErrClosed
	}
	p.Put(j) // want "SAFE002"
	return nil
}

type bare struct{}

func (bare) Put(j *J) { go func() { j.N++ }() } // want Put:"ownership summary" "SAFE002"

type embeds struct{ pool }

var yes = len(os.Args) > 0

// Correct: methods of this package.
func c01() { j, p := &J{}, &pool{}; lib.Put(p, j); p.wg.Wait(); j.N++ }
func c02() { j, p := &J{}, &pool{}; lib.Put(p, j); p.Wait(); j.N++ }
func c03() { j, p := &J{}, &pool{}; lib.Cycle(p, j); j.N++ }
func c04() { j, p := &J{}, &pool{}; lib.PutAndWait(p, j); j.N++ }
func c05() {
	j, p := &J{}, &pool{closed: true}
	if err := lib.Try(p, j); err != nil {
		j.N++
	}
	p.Wait()
}
func c06() { j, p := &J{}, &pool{}; lib.Put(p, j); j.M++; p.Wait() }
func c07() { j, p := &J{}, &pool{}; lib.Put2(p, j); defer p.Wait(); j.M++ }
func c08() { j, p := &J{}, &embeds{}; lib.Put(p, j); p.Wait(); j.N++ }

// Correct: methods and functions of a third package.
func c09() {
	j, p := &J{}, &own.Pool{}
	if yes {
		lib.Put(p, j)
		p.Wait()
	}
	j.N++
}
func c10() {
	p := &own.Pool{}
	for range 3 {
		j := &J{}
		lib.Put(p, j)
		p.Wait()
		j.N++
	}
}
func c11() { j, p := &J{}, &own.Pool{}; lib.Put(p, j); func() { p.Wait() }(); j.N++ }

// Races: methods of this package.
func r01() { j, p := &J{}, &pool{}; lib.Put(p, j); j.N++; p.Wait() } // want "SAFE003: .* a goroutine"
func r02() {
	j, p := &J{}, &pool{}
	lib.Put(p, j)
	if yes {
		j.N++ // want "SAFE003: .* a goroutine"
	}
	p.Wait()
}
func r03() { j := &J{}; lib.Put(bare{}, j); println(j.N) } // want "SAFE003: .* a goroutine"
func r04() { j, p, q := &J{}, &pool{}, &pool{}; lib.Put(p, j); q.Wait(); j.N++; p.Wait() } // want "SAFE003: .* a goroutine"
func r05() { j, p := &J{}, &pool{}; _ = lib.Try(p, j); j.N++; p.Wait() } // want "SAFE003: .* a goroutine"
func r06() {
	j, p := &J{}, &pool{}
	for range 2 {
		lib.Put(p, j) // want "SAFE003: .* a goroutine"
	}
	p.Wait()
}
func r07() { j, p := &J{}, &embeds{}; lib.Put(p, j); j.N++; p.Wait() } // want "SAFE003: .* a goroutine"
func r08() { j, p := &J{}, &pool{}; lib.Maybe(yes, p, j); j.N++; p.Wait() } // want "SAFE003: .* a goroutine"
func r09() { j, p := &J{}, &pool{}; lib.Many(p, bare{}, j); j.N++; p.Wait() }

// Races: methods and functions of a third package.
func r20() { j, p := &J{}, &own.Pool{}; lib.Put(p, j); j.N++; p.Wait() } // want "SAFE003: .* a goroutine"
func r21() {
	j, p := &J{}, &own.Pool{}
	lib.Put(p, j)
	if yes {
		j.N++ // want "SAFE003: .* a goroutine"
	}
	p.Wait()
}
func r22() {
	j, p := &J{}, &own.Pool{}
	for range 2 {
		lib.Put(p, j) // want "SAFE003: .* a goroutine"
	}
	p.Wait()
}
func r23() { j, p := &J{}, &own.Pool{}; _ = lib.Try(p, j); j.N++; p.Wait() }
func r24() {
	j, p := &J{}, &own.Pool{}
	if err := lib.Try(p, j); err != nil {
		return
	}
	j.N++ // want "SAFE003: .* a goroutine"
	p.Wait()
}
func r25() {
	j := &J{}
	lib.Apply(own.Start, j)
	for i := range 2 {
		j.N += i // want "SAFE003: .* a goroutine"
	}
	own.WG.Wait()
}
func r26()     { j, p := &J{}, &own.Pool{}; lib.Maybe(yes, p, j); j.N++; p.Wait() }
func r27()     { j, p, q := &J{}, &own.Pool{}, &own.Pool{}; lib.Put(p, j); q.Wait(); j.N++; p.Wait() }
func r28()     { j, p := &J{}, &own.Pool{}; lib.Put(p, j); lib.Put(p, j); p.Wait() } // want "SAFE003: .* a goroutine"
func r29()     { j, p := &J{}, &own.Pool{}; lib.Put(p, j); add(j); p.Wait() } // want "SAFE003: .* a goroutine"
func add(j *J) { j.N++ }
func r30() {
	j, p := &J{}, &own.Pool{}
	lib.Put(p, j)
	println("x")
	switch {
	case yes:
		println(j.N) // want "SAFE003: .* a goroutine"
	}
	p.Wait()
}
`,
		"handed/bodies/a.go": `package bodies

import (
	"os"
	"sync"

	"handed/lib"
)

type J = lib.J

var yes = len(os.Args) > 0

type pool struct{ wg sync.WaitGroup }

func (p *pool) Put(j *J) { p.wg.Add(1); go func() { defer p.wg.Done(); j.N++ }() } // want Put:"ownership summary" "SAFE002"

type early struct{ wg sync.WaitGroup } // Done before the use

func (p *early) Put(j *J) { p.wg.Add(1); go func() { p.wg.Done(); j.N++ }() } // want Put:"ownership summary" "SAFE002"

type noadd struct{ wg sync.WaitGroup }

func (p *noadd) Put(j *J) { go func() { j.N++ }() } // want Put:"ownership summary" "SAFE002"

type two struct{ a, b sync.WaitGroup }

func (p *two) Put(j *J) { p.a.Add(1); go func() { defer p.a.Done(); j.N++ }() } // want Put:"ownership summary" "SAFE002"

type ref struct{ wg *sync.WaitGroup }

func (p ref) Put(j *J) { p.wg.Add(1); go func() { defer p.wg.Done(); j.N++ }() } // want Put:"ownership summary" "SAFE002"

type keeps struct {
	pool
	last *J
}

func (p *keeps) Put(j *J) { p.last = j; p.pool.Put(j) } // want Put:"ownership summary" "SAFE002"

type reads struct{ wg sync.WaitGroup }

func (p *reads) Put(j *J) { p.wg.Go(func() { println(j.M) }) } // want Put:"ownership summary" "SAFE002"

type now struct{}

func (now) Put(j *J) { j.N++ } // want Put:"ownership summary"

type self struct {
	J
	wg sync.WaitGroup
}

func (p *self) Put(j *J) { p.wg.Go(func() { j.N++ }) } // want Put:"ownership summary" "SAFE002"

type try struct{ wg sync.WaitGroup }

func (p *try) Try(j *J) error { // want Try:"ownership summary"
	p.wg.Go(func() { j.N++ }) // want "SAFE002"
	if yes {
		return os.ErrClosed
	}
	return nil
}

func c01() { j, p := &J{}, &two{}; lib.Put(p, j); p.a.Wait(); j.N++ }
func c02() { j, wg := &J{}, &sync.WaitGroup{}; lib.Put(ref{wg}, j); wg.Wait(); j.N++ } // want "SAFE003: .* a goroutine"
func c03() { j, p := &J{}, &reads{}; lib.Put(p, j); println(j.M); j.N++; p.wg.Wait() }
func c04() { j := &J{}; lib.Put(now{}, j); j.N++ }
func c05() {
	js, p := make([]J, 3), &pool{}
	for i := range js {
		lib.Put(p, &js[i])
	}
	p.wg.Wait()
	js[0].N++
}
func c06() {
	j, p := &J{}, &pool{}
	if yes {
		lib.Put(p, j)
	} else {
		j.N++
	}
	p.wg.Wait()
}
func c07() { p := &self{}; lib.Put(p, &p.J); p.wg.Wait(); p.N++ }
func c08() { j, p := &J{}, &pool{}; lib.PutG(p, j); p.wg.Wait(); j.N++ }
func c09() { j, p := &J{}, &try{}; _ = lib.Try(p, j); p.wg.Wait(); j.N++ }
func c10() { p := &self{}; lib.Put(p, &p.J); p.M++; p.wg.Wait() }

func r01() { j, p := &J{}, &early{}; lib.Put(p, j); p.wg.Wait(); j.N++ } // want "SAFE003: .* a goroutine"
func r02() { j, p := &J{}, &noadd{}; lib.Put(p, j); p.wg.Wait(); j.N++ } // want "SAFE003: .* a goroutine"
func r03() { j, p := &J{}, &two{}; lib.Put(p, j); p.b.Wait(); j.N++; p.a.Wait() } // want "SAFE003: .* a goroutine"
func r04() {
	j, wg, w2 := &J{}, &sync.WaitGroup{}, &sync.WaitGroup{}
	lib.Put(ref{wg}, j)
	w2.Wait()
	j.N++ // want "SAFE003: .* a goroutine"
	wg.Wait()
}
func r05() { j, p := &J{}, &pool{}; p.wg.Wait(); lib.Put(p, j); j.N++; p.wg.Wait() } // want "SAFE003: .* a goroutine"
func r06() {
	j, p := &J{}, &pool{}
	lib.Put(p, j)
	if !yes {
		p.wg.Wait()
	}
	j.N++ // want "SAFE003: .* a goroutine"
	p.wg.Wait()
}
func r07() {
	j, p, q := &J{}, &pool{}, &pool{}
	var x lib.Putter = p
	if yes {
		x = q
	}
	lib.Put(x, j)
	p.wg.Wait()
	j.N++ // want "SAFE003: .* a goroutine"
	q.wg.Wait()
}
func r08() { j, p := &J{}, &keeps{}; lib.Put(p, j); p.last.N++; p.wg.Wait() }
func r09() { p := &self{}; lib.Put(p, &p.J); p.N++; p.wg.Wait() } // want "SAFE003: .* a goroutine"
func r10() {
	j, p := &J{}, &try{}
	if err := lib.Try(p, j); err != nil {
		j.N++
	}
	p.wg.Wait()
}
func r11() {
	js, p := make([]J, 3), &pool{}
	for i := range js {
		lib.Put(p, &js[i])
	}
	js[0].N++ // want "SAFE003: .* a goroutine"
	p.wg.Wait()
}
func r12() { j, p := &J{}, &reads{}; lib.Put(p, j); j.M++; p.wg.Wait() } // want "SAFE003: .* a goroutine"
func r13() { j, p := &J{}, &pool{}; k := j; lib.Put(p, j); k.N++; p.wg.Wait() } // want "SAFE003: .* a goroutine"
func r14() {
	j := &J{}
	{
		p := &pool{}
		lib.Put(p, j)
		p = &pool{}
		p.wg.Wait()
	}
	j.N++ // want "SAFE003: .* a goroutine"
}
`,
		"handed/early/l.go": `package early

import (
	"context"
	"log"
	"sync"
	"sync/atomic"
)

type J struct{ N, M int }
type JM struct {
	N  int
	Mu sync.Mutex
}
type Putter interface{ Put(j *J) }
type PutM interface{ Put(j *JM) }
type PutWait interface {
	Put(j *J)
	Wait()
}
type Ctx interface {
	Put(ctx context.Context, j *J)
}

var mu sync.Mutex
var n atomic.Int64

func Put(p Putter, j *J)  { p.Put(j) }
func PutJM(p PutM, j *JM) { p.Put(j) }
func Log(p Putter, j *J)  { log.Printf("put"); p.Put(j) }
func Nil(p Putter, j *J) {
	if p == nil {
		return
	}
	p.Put(j)
}
func Lock(p Putter, j *J)  { mu.Lock(); p.Put(j); mu.Unlock() }
func Count(p Putter, j *J) { n.Add(1); p.Put(j) }
func Defer(p Putter, j *J) { defer log.Print("done"); p.Put(j) }
func Deep(p Putter, j *J)  { Log(p, j) }
func PutCtx(c context.Context, p Ctx, j *J) {
	if c.Err() != nil {
		return
	}
	p.Put(c, j)
}
func Wait(p PutWait, j *J)              { log.Printf("put"); p.Put(j); p.Wait() }
func After(p Putter, j *J, done func()) { log.Printf("put"); p.Put(j); done() }
func Assert(p Putter, j *J) {
	log.Printf("put")
	p.Put(j)
	if w, ok := p.(interface{ Wait() }); ok {
		w.Wait()
	}
}
func Chan(p Putter, j *J, c chan int)         { log.Printf("put"); p.Put(j); <-c }
func Group(p Putter, j *J, g *sync.WaitGroup) { log.Printf("put"); p.Put(j); g.Wait() }
func help(p PutWait)                          { p.Wait() }
func Help(p PutWait, j *J)                    { log.Printf("put"); p.Put(j); help(p) }
func DeepWait(p PutWait, j *J)                { Wait(p, j) }
func WaitG(g *sync.WaitGroup) { g.Wait() }
`,
		"handed/later/l.go": `package later

import (
	"context"
	"log"
	"sync"

	lib "handed/early"
)

type Putter interface{ Put(j *lib.J) }
type Ctx interface {
	Put(ctx context.Context, j *lib.J)
}
type PutWait interface {
	Put(j *lib.J)
	Wait()
}

func PutCtx(c context.Context, p Ctx, j *lib.J) { // want PutCtx:"ownership summary"
	if c.Err() != nil {
		return
	}
	p.Put(c, j)
}
func Other(p Putter, j *lib.J, g *sync.WaitGroup) { log.Print("put"); p.Put(j); wait(g) } // want Other:"ownership summary"
func wait(g *sync.WaitGroup)                      { g.Wait() }
func Then(p Putter, j *lib.J, done func())        { log.Print("put"); p.Put(j); call(done) } // want Then:"ownership summary"
func call(f func())                               { f() }
func Deep(p PutWait, j *lib.J)                    { log.Print("deep"); both(p, j) } // want Deep:"ownership summary"
func both(p PutWait, j *lib.J)                    { log.Print("put"); p.Put(j); p.Wait() }
`,
		"handed/laterown/a.go": `package laterown

import (
	"context"
	"sync"

	lib "handed/early"
	own "handed/earlyown"
	"handed/later"
)

type J = lib.J
type pool struct{ wg sync.WaitGroup }

func (p *pool) Put(j *J) { p.wg.Add(1); go func() { defer p.wg.Done(); j.N++ }() } // want Put:"ownership summary" "SAFE002"
func (p *pool) Wait()    { p.wg.Wait() } // want Wait:"ownership summary"

type cpool struct{ wg sync.WaitGroup }

func (p *cpool) Put(_ context.Context, j *J) { p.wg.Add(1); go func() { defer p.wg.Done(); j.N++ }() } // want Put:"ownership summary" "SAFE002"

type box struct{ j *J }

func c1() { j, p := &J{}, &pool{}; later.Other(p, j, &p.wg); j.N++ }
func c2() { j, p := &J{}, &pool{}; later.Then(p, j, p.wg.Wait); j.N++ }
func c3() { j, p := &J{}, &pool{}; later.Deep(p, j); j.N++ }
func c4() { s, o, p := &box{&J{}}, box{&J{}}, &own.Pool{}; lib.Put(p, s.j); *s = o; s.j.N++; p.WG.Wait() }
func c5() { js, o, p := []*J{{}}, []*J{{}}, &own.Pool{}; lib.Put(p, js[0]); copy(js, o); js[0].N++; p.WG.Wait() }
func c6() { j, p := &J{}, &own.Nested{}; lib.Put(p, j); lib.Put(p, j); p.WG.Wait(); j.N++ }
func r1() { j, p := &J{}, &cpool{}; later.PutCtx(context.Background(), p, j); j.N++; p.wg.Wait() } // want "SAFE003: .* a goroutine"
func r2() { s, p := &box{&J{}}, &own.Pool{}; lib.Put(p, s.j); s.j.N++; p.WG.Wait() } // want "SAFE003: .* a goroutine"
`,
		"handed/mid/m.go": `package mid

import (
	"context"
	"time"
	"log"
	"sync"

	"handed/early"
)

type Trier interface{ Try(j *early.J) error }
type Pool interface {
	Put(j *early.J)
	Wait()
}
type Hooks struct {
	Done func()
	W    interface{ Wait() }
}

func Try(p Trier, j *early.J) error     { return p.Try(j) }
func Put(p early.Putter, j *early.J)   { log.Print("mid"); early.Put(p, j) }
func Deep(p early.Putter, j *early.J)  { log.Print("mid"); early.Log(p, j) }
func Wait(p early.PutWait, j *early.J) { log.Print("mid"); early.Wait(p, j) }
var mu sync.Mutex

type PutCtx interface{ Put(ctx context.Context, j *early.J) }

func Timeout(p PutCtx, j *early.J) { // want Timeout:"ownership summary"
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	p.Put(ctx, j)
}
func Clock(p early.Putter, j *early.J, h *Hooks) { log.Print("put"); p.Put(j); now := h.Done; now() } // want Clock:"ownership summary"
func Locked(p early.Putter, j *early.J) { mu.Lock(); early.Put(p, j); mu.Unlock() }
func WaitFor(p early.Putter, j *early.J, g *sync.WaitGroup) {
	log.Print("mid")
	p.Put(j)
	early.WaitG(g)
}
func Hook(p early.Putter, j *early.J, h *Hooks)  { log.Print("mid"); p.Put(j); h.Done() }
func HookW(p early.Putter, j *early.J, h *Hooks) { log.Print("mid"); p.Put(j); h.W.Wait() }

type TrierM interface{ Try(j *early.JM) error }

func TryM(p TrierM, j *early.JM) error { return p.Try(j) }
`,
		"handed/two/a.go": `package two

import (
	"context"
	"fmt"
	"os"
	"sync"
	"sync/atomic"

	lib "handed/early"
	own "handed/earlyown"
	mid "handed/mid"
)

type J = lib.J

var yes = len(os.Args) > 0

type pool struct{ wg sync.WaitGroup }

func (p *pool) Put(j *J) { p.wg.Add(1); go func() { defer p.wg.Done(); j.N++ }() } // want Put:"ownership summary" "SAFE002"
func (p *pool) Wait()    { p.wg.Wait() } // want Wait:"ownership summary"

type dpool struct{ done chan int }

func (p *dpool) Put(j *lib.JM) { go func() { j.N++; p.done <- 1 }() } // want Put:"ownership summary" "SAFE002"

type tpool struct {
	wg  sync.WaitGroup
	bad bool
}

func (p *tpool) Try(j *J) error { // want Try:"ownership summary"
	if p.bad {
		return os.ErrClosed
	}
	p.wg.Add(1)
	go func() { defer p.wg.Done(); j.N++ }() // want "SAFE002"
	return nil
}

type mpool struct {
	wg sync.WaitGroup
	c  chan int
	n  atomic.Int64
}

func (p *mpool) Put(j *lib.JM) { p.wg.Go(func() { j.N++ }) } // want Put:"ownership summary" "SAFE002"

type spool struct{ mpool }

func (p *spool) Put(j *lib.JM) { // want Put:"ownership summary"
	p.c <- 1
	p.wg.Add(1)
	go func() { defer p.wg.Done(); defer func() { <-p.c }(); j.N++ }() // want "SAFE002"
}

type npool struct{ mpool }

func (p *npool) Put(j *lib.JM) { // want Put:"ownership summary"
	p.wg.Add(1)
	go func() { defer p.wg.Done(); defer p.n.Add(-1); j.N++ }() // want "SAFE002"
}

func c01() {
	j, p := &lib.JM{}, &dpool{make(chan int, 2)}
	q := &dpool{p.done}
	lib.PutJM(p, j)
	lib.PutJM(q, &lib.JM{})
	for range 2 {
		<-p.done
	}
	j.N++
}
func c02() {
	j, ps := &J{}, []*own.Pool{{}, {}}
	lib.Put(ps[0], j)
	for _, p := range ps {
		p.WG.Wait()
	}
	j.N++
}
func c03() {
	j, ps := &J{}, []*own.Pool{{}, {}}
	lib.Put(ps[0], j)
	for i := range len(ps) {
		ps[i].WG.Wait()
	}
	j.N++
}
func c04() {
	j, ps := &J{}, []*own.Pool{{}, {}}
	lib.Put(ps[0], j)
	for i := 0; i < len(ps); i++ {
		if ps[i] != nil {
			ps[i].WG.Wait()
		}
	}
	j.N++
}
func c05() {
	for i := range 2 {
		j, p := &J{}, &tpool{bad: i == 0}
		sent := false
		if err := mid.Try(p, j); err == nil {
			sent = true
		}
		if !sent {
			j.N++ // want "SAFE003: .* a goroutine"
		}
		p.wg.Wait()
	}
}
func c06() {
	for i := range 2 {
		j, p := &J{}, &tpool{bad: i == 0}
		err := mid.Try(p, j)
		if err != nil {
			err = fmt.Errorf("x: %w", err)
		}
		if err != nil {
			j.N++ // want "SAFE003: .* a goroutine"
		}
		p.wg.Wait()
	}
}
func c07() {
	j, p := &J{}, &tpool{bad: true}
	ok := false
	for range 3 {
		if err := mid.Try(p, j); err == nil {
			ok = true
			break
		}
	}
	if !ok {
		j.N++ // want "SAFE003: .* a goroutine"
	}
	p.wg.Wait()
}
func c08() {
	j, p := &J{}, &own.Pool{}
	lib.Put(p, j)
	if p != nil {
		p.WG.Wait()
	}
	j.N++
}
func c09() {
	j := &J{}
	var p lib.Putter = &pool{}
	lib.Put(p, j)
	if w, ok := p.(interface{ Wait() }); ok {
		w.Wait()
	}
	j.N++ // want "SAFE003: .* a goroutine"
}
func c10() {
	j, ps := &J{}, []*own.Pool{{}}
	lib.Put(ps[0], j)
	if len(ps) > 0 {
		ps[0].WG.Wait()
	}
	j.N++
}
func c11() {
	j, p, xs := &J{}, &own.Pool{}, []int{1, 2, 3}
	for i := range len(xs) {
		j.N += xs[i]
		if i < len(xs)-1 {
			continue
		}
		lib.Put(p, j)
	}
	p.WG.Wait()
}
func c12() {
	j, p, xs := &J{}, &own.Pool{}, []int{1, 2, 3}
	for i, x := range xs {
		j.N += x
		if i < len(xs)-1 {
			continue
		}
		lib.Put(p, j)
	}
	p.WG.Wait()
}
func c13() {
	j, p, xs := &J{}, &own.Pool{}, []int{1, 2, 3}
	for i := 0; i < len(xs); i++ {
		j.N += xs[i]
		if i < len(xs)-1 {
			continue
		}
		lib.Put(p, j)
	}
	p.WG.Wait()
}
func c14() { j, p := &J{}, &pool{}; mid.Wait(p, j); j.N++ }
func c15() { j, p := &J{}, &pool{}; mid.WaitFor(p, j, &p.wg); j.N++ }
func c16() { j, p := &J{}, &pool{}; mid.Hook(p, j, &mid.Hooks{Done: p.wg.Wait}); j.N++ }
func c17() { j, p := &J{}, &pool{}; mid.HookW(p, j, &mid.Hooks{W: p}); j.N++ }
func c18() { j, p := &lib.JM{}, &mpool{}; lib.PutJM(p, j); defer func() { j.N++ }(); defer p.wg.Wait() }
func c19() {
	j, p := &J{}, &own.Pool{}
	lib.Put(p, j)
	for {
		if p != nil {
			p.WG.Wait()
			break
		}
	}
	j.N++
}
func c20() {
	j, p, todo := &J{}, &own.Pool{}, []int{1, 2}
	for len(todo) > 0 {
		k := todo[0]
		todo = todo[1:]
		if k == 1 {
			j.N++
			continue
		}
		lib.Put(p, j)
	}
	p.WG.Wait()
}

func r01() { j, p := &J{}, &pool{}; mid.Put(p, j); j.N++; p.wg.Wait() } // want "SAFE003: .* a goroutine"
func r02() { j, p := &J{}, &pool{}; mid.Deep(p, j); j.N++; p.wg.Wait() } // want "SAFE003: .* a goroutine"
func r03() {
	j, p := &lib.JM{}, &spool{mpool{c: make(chan int, 1)}}
	lib.PutJM(p, j)
	j.N++ // want "SAFE003: .* a goroutine"
	p.wg.Wait()
}
func r04() { j, p := &lib.JM{}, &npool{}; lib.PutJM(p, j); j.N++; p.wg.Wait() } // want "SAFE003: .* a goroutine"
func r05() {
	j, p := &J{}, &own.Pool{}
	for i := range 3 {
		if i == 7 {
			p.WG.Wait()
		}
		lib.Put(p, j)
	}
	j.N++ // want "SAFE003: .* a goroutine"
	p.WG.Wait()
}
func r06() {
	j, ps := &J{}, []*own.Pool{{}, {}}
	for _, p := range ps {
		p.WG.Wait()
		lib.Put(p, j)
	}
	j.N++ // want "SAFE003: .* a goroutine"
	ps[0].WG.Wait()
	ps[1].WG.Wait()
}
func r07() {
	j, p := &J{}, &own.Pool{}
	lib.Put(p, j)
	if p != nil {
		println()
	}
	j.N++ // want "SAFE003: .* a goroutine"
	p.WG.Wait()
}
func r08() {
	j, p := &J{}, &tpool{}
	if err := mid.Try(p, j); err != nil {
		return
	}
	if yes {
		j.N++ // want "SAFE003: .* a goroutine"
	}
	p.wg.Wait()
}
func r09() {
	j, p := &J{}, &tpool{}
	if err := mid.Try(p, j); err != nil {
		println()
	}
	j.N++ // want "SAFE003: .* a goroutine"
	p.wg.Wait()
}
func r10() {
	j, p := &J{}, &own.Pool{}
	lib.Put(p, j)
	s := 0
	for i := range 3 {
		s += i
	}
	j.N += s // want "SAFE003: .* a goroutine"
	p.WG.Wait()
}
func r11() {
	p := &own.Pool{}
	for i := range 3 {
		j := &J{}
		if i == 0 {
			continue
		}
		lib.Put(p, j)
		j.N++ // want "SAFE003: .* a goroutine"
	}
	p.WG.Wait()
}
func r12() {
	j, p := &J{}, &own.Pool{}
	lib.Put(p, j)
	if !yes {
		p.WG.Wait()
	}
	j.N++ // want "SAFE003: .* a goroutine"
	p.WG.Wait()
}

type trym struct {
	mpool
	bad bool
}

func (p *trym) Try(j *lib.JM) error { // want Try:"ownership summary"
	if p.bad {
		return os.ErrClosed
	}
	p.wg.Go(func() { j.N++ }) // want "SAFE002"
	return nil
}
func (p *mpool) Wait() { p.wg.Wait() } // want Wait:"ownership summary"
func c21() {
	for i := range 2 {
		j, p := &lib.JM{}, &trym{bad: i == 0}
		sent := false
		if err := mid.TryM(p, j); err == nil {
			sent = true
		}
		if !sent {
			j.N++
		}
		p.wg.Wait()
	}
}
func c22() {
	for i := range 2 {
		j, p := &lib.JM{}, &trym{bad: i == 0}
		err := mid.TryM(p, j)
		if err != nil {
			err = fmt.Errorf("x: %w", err)
		}
		if err != nil {
			j.N++
		}
		p.wg.Wait()
	}
}
func c23() {
	j, p := &lib.JM{}, &trym{bad: true}
	ok := false
	for range 3 {
		if err := mid.TryM(p, j); err == nil {
			ok = true
			break
		}
	}
	if !ok {
		j.N++
	}
	p.wg.Wait()
}
func r13() {
	j, p := &lib.JM{}, &trym{}
	if err := mid.TryM(p, j); err != nil {
		return
	}
	if yes {
		j.N++ // want "SAFE003: .* a goroutine"
	}
	p.wg.Wait()
}
func r14() {
	j, p := &lib.JM{}, &trym{}
	if err := mid.TryM(p, j); err != nil {
		println()
	}
	j.N++ // want "SAFE003: .* a goroutine"
	p.wg.Wait()
}
func c24() {
	j := &lib.JM{}
	var p lib.PutM = &mpool{}
	lib.PutJM(p, j)
	if w, ok := p.(interface{ Wait() }); ok {
		w.Wait()
	}
	j.N++
}
func c25() {
	j, p := &lib.JM{}, &trym{bad: true}
	var err error
	for range 3 {
		if err = mid.TryM(p, j); err == nil {
			break
		}
	}
	if err != nil {
		j.N++
	}
	p.wg.Wait()
}
func r15() {
	j, p := &lib.JM{}, &trym{}
	for range 3 {
		if err := mid.TryM(p, j); err != nil {
			continue
		}
	}
	j.N++
	p.wg.Wait()
}
func r16() {
	j, p := &J{}, &own.Pool{}
	for i := range 3 {
		if i == 0 {
			continue
		}
		lib.Put(p, j)
	}
	j.N++ // want "SAFE003: .* a goroutine"
	p.WG.Wait()
}

func c30() { j, p := &J{}, &own.Pool{}; ps := []*own.Pool{p}; lib.Put(p, j); for _, q := range ps { q.WG.Wait() }; j.N++ }
func c31() { j, p := &J{}, &own.Pool{}; lib.Put(p, j); for range 2 { p.WG.Wait() }; j.N++ }
func c32() { b, p := &box{&J{}}, &own.Pool{}; lib.Put(p, b.j); if yes { b.j = &J{} }; b.j.N++; p.WG.Wait() }
func c33() {
	for _, async := range []bool{false, true} {
		j, p := &J{}, &own.Pool{}
		if async {
			for _, k := range []int{1, 2} {
				if k == 1 {
					continue
				}
				lib.Put(p, j)
			}
		}
		if !async {
			j.N++
		}
		p.WG.Wait()
	}
}
func c34() { j := &lib.JM{}; var p lib.PutM = &mpool{}; lib.PutJM(p, j); if w, ok := p.(interface{ Wait() }); !ok { println() } else { w.Wait() }; j.N++ }
func c40() { p := &own.Pool{}; for i := 0; i < 3; i++ { j := &J{}; lib.Put(p, j); if p != nil { p.WG.Wait() }; j.N += i } }
func c41() { for _, ps := range [][]*own.Pool{{{}}, {{}}} { j := &J{}; lib.Put(ps[0], j); if len(ps) > 0 { ps[0].WG.Wait() }; j.N++ } }
func c42() { for range 3 { j := &lib.JM{}; var p lib.PutM = &mpool{}; lib.PutJM(p, j); if w, ok := p.(interface{ Wait() }); ok { w.Wait() }; j.N++ } }
func c43() { s, j := &struct{ p *own.Pool }{&own.Pool{}}, &J{}; lib.Put(s.p, j); if s.p != nil { s.p.WG.Wait() }; j.N++ }
func c44() { j, p, started, n := &J{}, &own.Pool{}, false, 0; for { if started { p.WG.Wait() }; j.N++; lib.Put(p, j); started = true; n++; if n == 3 { break } }; p.WG.Wait() }
func c45(next func()) { j, p, started := &J{}, &own.Pool{}, false; for { if started { p.WG.Wait() }; j.N++; lib.Put(p, j); started = true } }
func c46() { j, p := &J{}, &pool{}; mid.Clock(p, j, &mid.Hooks{Done: p.wg.Wait}); j.N++ }
func c47() { j, p := &J{}, &own.Pool{}; for i := range 4 { if i%2 == 0 { lib.Put(p, j) } else { p.WG.Wait(); j.N++ } } }
func c48() { j, p := &J{}, &own.Pool{}; for i := range 4 { if i > 0 { p.WG.Wait() }; j.N++; lib.Put(p, j) }; p.WG.Wait() }

type ctxpool struct{ wg sync.WaitGroup }

func (p *ctxpool) Put(_ context.Context, j *J) { p.wg.Add(1); go func() { defer p.wg.Done(); j.N++ }() } // want Put:"ownership summary" "SAFE002"

func r32() { j, p := &J{}, &ctxpool{}; mid.Timeout(p, j); j.N++; p.wg.Wait() } // want "SAFE003: .* a goroutine"
func r33() { p := &own.Pool{}; for i := 0; i < 3; i++ { j := &J{}; lib.Put(p, j); if p != nil { println() }; j.N += i }; p.WG.Wait() } // want "SAFE003: .* a goroutine"
func r34() { j, p := &J{}, &own.Pool{}; for { lib.Put(p, j); if len(os.Args) > 0 { break } }; j.N++; p.WG.Wait() } // want "SAFE003: .* a goroutine"
func r30() {
	j, p := &lib.JM{}, &trym{}
	for _, k := range []int{1, 2} {
		if err := mid.TryM(p, j); err != nil {
			continue
		}
		if k == 1 {
			j.N++ // want "SAFE003: .* a goroutine"
		}
	}
	p.wg.Wait()
}
func r31() { j, p := &J{}, &pool{}; mid.Locked(p, j); j.N++; p.wg.Wait() } // want "SAFE003: .* a goroutine"

type box struct{ j *J }
`,
		"handed/turns/a.go": `package turns

import (
	"os"
	"sync"

	lib "handed/early"
	own "handed/earlyown"
)

type J = lib.J

type cpool struct{ C chan int }

func (p *cpool) Put(j *lib.JM) { go func() { j.N++; p.C <- 1 }() } // want Put:"ownership summary" "SAFE002"

type mpool struct{ wg sync.WaitGroup }

func (p *mpool) Put(j *lib.JM) { p.wg.Add(1); go func() { defer p.wg.Done(); j.N++ }() } // want Put:"ownership summary" "SAFE002"
func (p *mpool) Wait()         { p.wg.Wait() } // want Wait:"ownership summary"

func c01() {
	s := struct{ p *mpool }{&mpool{}}
	j := &lib.JM{}
	lib.PutJM(s.p, j)
	if s.p != nil {
		s.p.Wait()
	}
	j.N++
}
func c02() {
	j, p := &J{}, &own.Pool{}
	wait := p.WG.Wait
	lib.Put(p, j)
	if wait != nil {
		wait()
	}
	j.N++
}
func c03() {
	j, ps := &J{}, map[string]*own.Pool{"a": {}}
	lib.Put(ps["a"], j)
	if p, ok := ps["a"]; ok {
		p.WG.Wait()
	}
	j.N++
}
func c04() {
	j, ps := &J{}, map[string]*own.Pool{"a": {}}
	lib.Put(ps["a"], j)
	if p := ps["a"]; p != nil {
		p.WG.Wait()
	}
	j.N++
}
func c05() {
	j, p := &J{}, &own.Pool{}
	lib.Put(p, j)
	wg := &p.WG
	if wg != nil {
		wg.Wait()
	}
	j.N++
}
func c06() {
	j, p := &J{}, &own.Pool{}
	for _, s := range []string{"a", "b"} {
		switch s {
		case "a":
			lib.Put(p, j)
		case "b":
			p.WG.Wait()
		}
	}
	j.N++
}
func c07() {
	j, p := &J{}, &own.Pool{}
	for _, s := range []string{"a", "b"} {
		if s == "a" {
			lib.Put(p, j)
		} else {
			p.WG.Wait()
		}
	}
	j.N++
}
func c08() {
	j, p := &J{}, &own.Pool{}
	for i := range 2 {
		if i == 0 {
			lib.Put(p, j)
			continue
		}
		p.WG.Wait()
	}
	j.N++
}
func c09() {
	j, p := &lib.JM{}, &mpool{}
	for _, x := range []int{0, 1} {
		if x == 0 {
			lib.PutJM(p, j)
			continue
		}
		p.Wait()
	}
	j.N++
}
func c10() {
	j, p, start := &lib.JM{}, &cpool{make(chan int, 1)}, make(chan int, 1)
	start <- 1
	for n := 0; n < 1; {
		select {
		case <-start:
			lib.PutJM(p, j)
		case <-p.C:
			n++
		}
	}
	j.N++
}
func c11() {
	j, p := &J{}, &own.Pool{}
	state := 0
	for state != 2 {
		switch state {
		case 0:
			lib.Put(p, j)
			state = 1
		case 1:
			p.WG.Wait()
			state = 2
		}
	}
	j.N++
}
func c12() {
	j, p := &J{}, &own.Pool{}
	started, done := false, false
	for !done {
		if !started {
			lib.Put(p, j)
			started = true
			continue
		}
		p.WG.Wait()
		done = true
	}
	j.N++
}

func mk() (*J, bool)         { return &J{}, false }
func mkP() (*own.Pool, bool) { return &own.Pool{}, true }
func r10() { p := &own.Pool{}; j, last := mk(); lib.Put(p, j); if last { p.WG.Wait() }; j.N++; p.WG.Wait() } // want "SAFE003: .* a goroutine"
func r11() { j := &J{}; p, own := mkP(); lib.Put(p, j); if !own { p.WG.Wait() }; j.N++; p.WG.Wait() } // want "SAFE003: .* a goroutine"
func r12() { p, m := &own.Pool{}, map[string]*J{"a": {}}; j, ok := m["a"]; lib.Put(p, j); if !ok { p.WG.Wait() }; j.N++; p.WG.Wait() } // want "SAFE003: .* a goroutine"
func r01() {
	j, p := &J{}, &own.Pool{}
	var mu sync.Mutex
	for i := range 5 {
		mu.Lock()
		mu.Unlock()
		if i == 1 {
			lib.Put(p, j)
			break
		}
	}
	j.N++ // want "SAFE003: .* a goroutine"
	p.WG.Wait()
}
func r02() {
	j, p := &J{}, &own.Pool{}
	for i := range 5 {
		if i == 1 {
			continue
		}
		println()
		lib.Put(p, j)
	}
	j.N++ // want "SAFE003: .* a goroutine"
	p.WG.Wait()
}
func r03() {
	j, ps := &J{}, map[string]*own.Pool{"a": {}, "b": {}}
	lib.Put(ps["a"], j)
	if p, ok := ps["b"]; ok {
		p.WG.Wait()
	}
	j.N++ // want "SAFE003: .* a goroutine"
	ps["a"].WG.Wait()
}
func r04() {
	j, p := &J{}, &own.Pool{}
	lib.Put(p, j)
	if len(os.Args) > 99 {
		p.WG.Wait()
	}
	j.N++ // want "SAFE003: .* a goroutine"
	p.WG.Wait()
}
func r05() {
	j, p, q := &J{}, &own.Pool{}, &own.Pool{}
	for range 2 {
		q.WG.Wait()
		lib.Put(p, j)
	}
	j.N++ // want "SAFE003: .* a goroutine"
	p.WG.Wait()
}
`,
		"handed/earlyown/o.go": `package earlyown

import (
	"sync"

	"handed/early"
)

type Locked struct {
	mu     sync.Mutex
	WG     sync.WaitGroup
	closed bool
}

func (p *Locked) Put(j *early.J) {
	p.mu.Lock()
	p.WG.Add(1)
	p.mu.Unlock()
	go func() { defer p.WG.Done(); j.N++ }()
}

type Serial struct{ WG sync.WaitGroup }

func (s *Serial) Put(j *early.J) { s.WG.Wait(); s.WG.Go(func() { j.N++ }) }

type Nested struct{ Serial }

func (s *Nested) Put(j *early.J) { s.Serial.Put(j) } // want Put:"ownership summary"

type Slot struct{ C chan int }

func (s *Slot) Put(j *early.J) { s.C <- 1; go func() { j.N++; <-s.C }() }

type Pool struct{ WG sync.WaitGroup }

func (p *Pool) Put(j *early.J) { p.WG.Go(func() { j.N++ }) }
`,
		"handed/helpers/a.go": `package helpers

import (
	"context"
	"log"
	"os"
	"sync"

	lib "handed/early"
	own "handed/earlyown"
)

type J = lib.J

var yes = len(os.Args) > 0

type pool struct{ wg sync.WaitGroup }

func (p *pool) Put(j *J) { p.wg.Add(1); go func() { defer p.wg.Done(); j.N++ }() } // want Put:"ownership summary" "SAFE002"
func (p *pool) Wait()    { p.wg.Wait() } // want Wait:"ownership summary"

type cpool struct{ wg sync.WaitGroup }

func (p *cpool) Put(_ context.Context, j *J) { p.wg.Go(func() { j.N++ }) } // want Put:"ownership summary" "SAFE002"

type mpool struct{ wg sync.WaitGroup }

func (p *mpool) Put(j *lib.JM) { p.wg.Go(func() { j.N++ }) } // want Put:"ownership summary" "SAFE002"

type box struct {
	j, k *J
	n    int
}

func c01() {
	for k := range 4 {
		j, p := &J{}, &own.Pool{}
		switch k {
		case 1, 2:
			lib.Put(p, j)
		}
		if k == 3 {
			j.N++
		}
		p.WG.Wait()
	}
}
func c02() {
	for k := range 4 {
		c02k(k)
	}
}
func c02k(k int) {
	j, p := &J{}, &own.Pool{}
	if k == 1 || k == 2 {
		lib.Put(p, j)
	}
	if k == 0 {
		j.N++
	}
	p.WG.Wait()
}
func c03() {
	p := &own.Pool{}
	for _, k := range []int{1, 2, 3} {
		j := &J{}
		async := k > 1
		if async {
			lib.Put(p, j)
		}
		if !async {
			j.N++
		}
	}
	p.WG.Wait()
}
func c04() {
	j, p := &J{}, &own.Pool{}
	state := 0
	for {
		switch state {
		case 0:
			lib.Put(p, j)
			state = 1
		case 1:
			p.WG.Wait()
			j.N++
			return
		}
	}
}
func c05() {
	j, p := &J{}, &own.Pool{}
	state := 0
	for {
		switch state {
		case 0:
			lib.Put(p, j)
			p.WG.Wait()
			state = 1
		case 1:
			j.N++
			return
		}
	}
}
func c06() {
	j, p := &J{}, &own.Pool{}
	for i := 0; ; i++ {
		if i == 1 {
			p.WG.Wait()
			j.N++
			return
		}
		lib.Put(p, j)
	}
}
func c07() {
	j, p := &J{}, &own.Pool{}
	for i := 0; ; i++ {
		if i == 1 {
			p.WG.Wait()
		}
		if i == 2 {
			j.N++
			return
		}
		if i == 0 {
			lib.Put(p, j)
		}
	}
}
func c08() {
	j, p := &lib.JM{}, &mpool{}
	for i := range 4 {
		if i == 1 {
			lib.PutJM(p, j)
		}
		if i == 0 {
			j.N++
		}
	}
	p.wg.Wait()
}
func c09() { j, p := &J{}, &own.Serial{}; lib.Put(p, j); lib.Put(p, j); p.WG.Wait(); j.N++ }
func c10() { j, p := &J{}, &own.Slot{make(chan int, 1)}; lib.Put(p, j); lib.Put(p, j); p.C <- 1; j.N++ }
func c11() { j, p := &J{}, &pool{}; lib.Wait(p, j); j.N++ }
func c12() { j, p := &J{}, &pool{}; lib.After(p, j, p.wg.Wait); j.N++ }
func c13() { j, p := &J{}, &pool{}; lib.Assert(p, j); j.N++ }
func c14() { j, p := &J{}, &pool{}; lib.Group(p, j, &p.wg); j.N++ }
func c15() { j, p := &J{}, &pool{}; lib.Help(p, j); j.N++ }
func c16() { j, p := &J{}, &pool{}; lib.DeepWait(p, j); j.N++ }
func c17() { j, p := &J{}, &pool{}; lib.Log(p, j); p.wg.Wait(); j.N++ }
func c18() { j, p := &J{}, &pool{}; lib.Defer(p, j); j.M++; p.wg.Wait() }
func c19() { s, p := &box{j: &J{}}, &own.Pool{}; lib.Put(p, s.j); s.j = &J{}; s.j.N++; p.WG.Wait() }
func c20() { s, p := &box{j: &J{}, k: &J{}}, &own.Pool{}; lib.Put(p, s.j); s.k.N++; p.WG.Wait() }
func c21() {
	p := &own.Pool{}
	for _, s := range []*box{{j: &J{}}, {j: &J{}}} {
		s.j.N++
		lib.Put(p, s.j)
	}
	p.WG.Wait()
}
func c22()            { s, p := &box{j: &J{}}, &own.Pool{}; lib.Put(p, s.j); s.reset(); s.j.N++; p.WG.Wait() }
func (b *box) reset() { b.j = &J{} }
func c23() {
	s, p := &box{j: &J{}}, &own.Pool{}
	lib.Put(p, s.j)
	*s = box{j: &J{}}
	s.j.N++
	p.WG.Wait()
}
func c24() { j, p := &J{}, &own.Pool{}; lib.Put(p, j); p.WG.Wait(); log.Print("x"); j.N++ }
func c25() {
	js, p := []*J{{}, {}}, &own.Pool{}
	lib.Put(p, js[0])
	js[1].N++
	js[0] = &J{}
	js[0].N++
	p.WG.Wait()
}
func c26() {
	s, p := &box{j: &J{}}, &own.Pool{}
	for range 3 {
		s.j = &J{}
		lib.Put(p, s.j)
	}
	p.WG.Wait()
}
func c27() {
	j, p := &J{}, &pool{}
	if yes {
		lib.Log(p, j)
	} else {
		j.N++
	}
	p.wg.Wait()
}
func c28() { j, p := &J{}, &own.Locked{}; lib.Put(p, j); p.WG.Wait(); j.N++ }

func r01() { j, p := &J{}, &pool{}; lib.Log(p, j); j.N++; p.wg.Wait() } // want "SAFE003: .* a goroutine"
func r02() { j, p := &J{}, &pool{}; lib.Nil(p, j); j.N++; p.wg.Wait() } // want "SAFE003: .* a goroutine"
func r03() { j, p := &J{}, &pool{}; lib.Lock(p, j); j.N++; p.wg.Wait() } // want "SAFE003: .* a goroutine"
func r04() { j, p := &J{}, &pool{}; lib.Count(p, j); j.N++; p.wg.Wait() } // want "SAFE003: .* a goroutine"
func r05() { j, p := &J{}, &pool{}; lib.Defer(p, j); j.N++; p.wg.Wait() } // want "SAFE003: .* a goroutine"
func r06() { j, p := &J{}, &pool{}; lib.Deep(p, j); j.N++; p.wg.Wait() } // want "SAFE003: .* a goroutine"
func r07() { j, p := &J{}, &cpool{}; lib.PutCtx(context.Background(), p, j); j.N++; p.wg.Wait() }
func r08() { j, p := &J{}, &own.Locked{}; lib.Put(p, j); j.N++; p.WG.Wait() } // want "SAFE003: .* a goroutine"
func r09() { j, p := &J{}, &own.Pool{}; lib.Put(p, j); log.Println("sent"); j.N++; p.WG.Wait() } // want "SAFE003: .* a goroutine"
func r10() { s, p := &box{j: &J{}}, &own.Pool{}; lib.Put(p, s.j); s.j.N++; p.WG.Wait() } // want "SAFE003: .* a goroutine"
func r11() { js, p := []*J{{}, {}}, &own.Pool{}; lib.Put(p, js[0]); js[0].N++; p.WG.Wait() } // want "SAFE003: .* a goroutine"
func r12() {
	j, p := &J{}, &own.Pool{}
	if p == nil || !yes {
		return
	}
	lib.Put(p, j)
	if yes {
		j.N++ // want "SAFE003: .* a goroutine"
	}
	p.WG.Wait()
}
func r13() {
	p := &own.Pool{}
	for i, j := range []*J{nil, {}} {
		if j == nil {
			continue
		}
		lib.Put(p, j)
		if i > 0 {
			j.N++ // want "SAFE003: .* a goroutine"
		}
	}
	p.WG.Wait()
}
func r14() {
	j, p := &J{}, &own.Pool{}
	if yes {
		lib.Put(p, j)
	}
	j.N++ // want "SAFE003: .* a goroutine"
	p.WG.Wait()
}
func r15() {
	j, p := &J{}, &own.Pool{}
	for range 2 {
		lib.Put(p, j)
		if yes {
			j.N++ // want "SAFE003: .* a goroutine"
		}
	}
	p.WG.Wait()
}
func r16() { j, p := &J{}, &own.Serial{}; lib.Put(p, j); j.N++; p.WG.Wait() } // want "SAFE003: .* a goroutine"
func r17() {
	s, p := &box{j: &J{}}, &own.Pool{}
	lib.Put(p, s.j)
	s.n = 3
	log.Print("x")
	s.j.N++ // want "SAFE003: .* a goroutine"
	p.WG.Wait()
}
func r18() {
	js, p := []J{{}, {}}, &own.Pool{}
	for i := range js {
		lib.Put(p, &js[i])
	}
	for i := range js {
		js[i].N++
	}
	p.WG.Wait()
}
func r19() { j, p := &J{}, &own.Pool{}; lib.Log(p, j); j.N++; p.WG.Wait() } // want "SAFE003: .* a goroutine"
func r20() {
	j, p := &J{}, &pool{}
	lib.Log(p, j)
	log.Print("x")
	if yes {
		j.N++ // want "SAFE003: .* a goroutine"
	}
	p.wg.Wait()
}
`,
		"handed/conds/a.go": `package conds

import (
	"log"
	"os"
	"sync"

	lib "handed/early"
	own "handed/earlyown"
)

type J = lib.J

var yes = len(os.Args) > 0

type tpool struct{ WG sync.WaitGroup }

func (p *tpool) Try(j *J) error { // want Try:"ownership summary"
	if !yes {
		return os.ErrClosed
	}
	p.WG.Go(func() { j.N++ }) // want "SAFE002"
	return nil
}

type box struct {
	j    *J
	next *box
}

func c01() {
	j, p := &J{}, &own.Pool{}
	sent := false
	for _, k := range []int{1, 2, 3} {
		if k == 2 {
			lib.Put(p, j)
			sent = true
			break
		}
	}
	if !sent {
		j.N++
	}
	p.WG.Wait()
}
func c02() {
	j, p := &J{}, &own.Pool{}
	sent := false
	for !sent {
		if yes {
			lib.Put(p, j)
			sent = true
		} else {
			j.N++
		}
	}
	p.WG.Wait()
}
func c03() {
	for k := range 3 {
		func() {
			j, p := &J{}, &own.Pool{}
			defer p.WG.Wait()
			if k > 1 {
				j.N++
				return
			}
			lib.Put(p, j)
		}()
	}
}
func c04() {
	for k := range 3 {
		j, p := &J{}, &own.Pool{}
		if k == 0 {
			j.N++
			continue
		}
		lib.Put(p, j)
		if k == 0 {
			j.N++ // want "SAFE003: .* a goroutine"
		}
		p.WG.Wait()
	}
}
func c05() {
	j, p := &J{}, &own.Pool{}
	for k := 0; k < 3; k++ {
		if k < 2 {
			j.N++
			continue
		}
		lib.Put(p, j)
	}
	p.WG.Wait()
}
func c06() {
	j, p := &J{}, &own.Pool{}
	first := true
	for range 3 {
		if first {
			lib.Put(p, j)
			first = false
			continue
		}
		p.WG.Wait()
		j.N++
	}
}
func c07() {
	j, p := &J{}, &own.Pool{}
	a, b := yes, !yes
	if a {
		if !b {
			lib.Put(p, j)
		}
	}
	if b {
		j.N++
	}
	p.WG.Wait()
}
func c08() {
	j, p := &J{}, &own.Pool{}
	a := yes
	if a && len(os.Args) > 0 {
		lib.Put(p, j)
	}
	if !a {
		j.N++
	}
	p.WG.Wait()
}
func c09() {
	j, p := &J{}, &own.Pool{}
	if a := yes; !a || len(os.Args) == 0 {
		j.N++
	} else {
		lib.Put(p, j)
	}
	p.WG.Wait()
}
func c10() {
	p := &own.Pool{}
	for b := (&box{&J{}, &box{&J{}, nil}}); b != nil; b = b.next {
		b.j.N++
		lib.Put(p, b.j)
	}
	p.WG.Wait()
}
func c11() {
	j, p := &J{}, &own.Pool{}
	n := 0
again:
	if n == 1 {
		p.WG.Wait()
		j.N++
		return
	}
	lib.Put(p, j)
	n++
	goto again
}
func c12() {
	j, p := &J{}, &own.Pool{}
	defer func() { log.Print("end"); p.WG.Wait(); j.N++ }()
	lib.Put(p, j)
}
func c13() {
	b, p := &box{&J{}, &box{&J{}, nil}}, &own.Pool{}
	lib.Put(p, b.j)
	b = b.next
	b.j.N++
	p.WG.Wait()
}
func c14() {
	b, p := &box{&J{}, nil}, &own.Pool{}
	lib.Put(p, b.j)
	q := &b.j
	*q = &J{}
	b.j.N++
	p.WG.Wait()
}
func c15() {
	b, p := &box{&J{}, nil}, &own.Pool{}
	lib.Put(p, b.j)
	f := func() { b.j = &J{} }
	f()
	b.j.N++
	p.WG.Wait()
}
func c16() {
	js, p := []*J{{}, {}}, &own.Pool{}
	lib.Put(p, js[0])
	copy(js, []*J{{}})
	js[0].N++
	p.WG.Wait()
}
func c17() {
	js, p := []*J{{}, {}}, &own.Pool{}
	for range 2 {
		js[0].N++
		lib.Put(p, js[0])
		js = []*J{{}, {}}
	}
	p.WG.Wait()
}
func c18() {
	js, p := []*J{{}, {}}, &own.Pool{}
	lib.Put(p, js[0])
	js = js[1:]
	js[0].N++
	p.WG.Wait()
}

func r01() {
	j, p := &J{}, &own.Pool{}
	for k := range 3 {
		if k == 1 {
			continue
		}
		lib.Put(p, j)
	}
	j.N++ // want "SAFE003: .* a goroutine"
	p.WG.Wait()
}
func r02() {
	j, p := &J{}, &own.Pool{}
	for range 1 {
		if !yes {
			return
		}
		lib.Put(p, j)
	}
	j.N++ // want "SAFE003: .* a goroutine"
	p.WG.Wait()
}
func r03() {
	j, p := &J{}, &own.Pool{}
	if yes || len(os.Args) > 5 {
		lib.Put(p, j)
	}
	j.N++ // want "SAFE003: .* a goroutine"
	p.WG.Wait()
}
func r04() {
	b, p := &box{&J{}, nil}, &own.Pool{}
	for range 2 {
		lib.Put(p, b.j)
		b.j.N++ // want "SAFE003: .* a goroutine"
	}
	p.WG.Wait()
}
func r05() {
	b, p := &box{&J{}, nil}, &own.Pool{}
	lib.Put(p, b.j)
	b.next = b
	b.j.N++ // want "SAFE003: .* a goroutine"
	b.next = nil
	p.WG.Wait()
}
func r06() {
	j, p := &J{}, &own.Pool{}
	for i := 0; i < 1; i++ {
		lib.Put(p, j) // want "SAFE003: .* a goroutine"
	}
	j.N++
	p.WG.Wait()
}
`,
		"handed/ways/a.go": `package ways

import (
	"errors"
	"os"

	"handed/lib"
	"handed/own"
)

type J = lib.J

var (
	yes = len(os.Args) > 0
	no  = !yes
)

func c01() {
	j, p := &J{}, &own.Pool{}
	if no {
		lib.Put(p, j)
	} else {
		j.N++
	}
	p.Wait()
}
func c02() {
	j, p := &J{}, &own.Pool{}
	a := yes
	if a {
		lib.Put(p, j)
	}
	if !a {
		j.N++
	}
	p.Wait()
}
func c03() {
	j, p := &J{}, &own.Pool{}
	lib.Put(p, j)
	a := yes
	if a {
		p.Wait()
	}
	if a {
		j.N++
	}
}
func c04() {
	j, p := &J{}, &own.Pool{}
	started := false
	if yes {
		lib.Put(p, j)
		started = true
	}
	if !started {
		j.N++
	}
	p.Wait()
}
func c05() {
	for range 3 {
		j, p := &J{}, &own.Pool{}
		j.N++
		lib.Put(p, j)
		p.Wait()
	}
}
func c06() {
	p := &own.Pool{}
	for range 3 {
		j := &J{}
		j.N++
		lib.Put(p, j)
	}
	p.Wait()
}
func c07() {
	js, p := make([]J, 3), &own.Pool{}
	for i := range js {
		js[i].N++
		lib.Put(p, &js[i])
	}
	p.Wait()
}
func c08() {
	js, p := []*J{{}, {}}, &own.Pool{}
	for _, j := range js {
		j.N++
		lib.Put(p, j)
	}
	p.Wait()
}
func c09() {
	j, p := &J{}, &own.Pool{}
	for i := range 3 {
		if i > 0 {
			p.Wait()
		}
		j.N++
		lib.Put(p, j)
	}
	p.Wait()
}
func c10() {
	j, p := &J{}, &own.Pool{}
	for range 3 {
		lib.Put(p, j)
		p.Wait()
		j.N++
	}
}
func c11() {
	j, p := &J{}, &own.Pool{Closed: true}
	err := lib.Try(p, j)
	if err != nil {
		j.N++
	}
	p.Wait()
}
func c12() {
	j, p := &J{}, &own.Pool{Closed: true}
	err := lib.Try(p, j)
	if errors.Is(err, os.ErrClosed) || err != nil {
		j.N++
	}
	p.Wait()
}
func c13() {
	j, p := &J{}, &own.Pool{}
	lib.Put(p, j)
	if yes {
		p.Wait()
	} else {
		p.Wait()
	}
	j.N++
}
func c14() {
	j, p := &J{}, &own.Pool{}
	lib.Put(p, j)
	for range 2 {
		p.Wait()
		j.N++
	}
}
func c15() {
	j, p := &J{}, &own.Pool{}
	lib.Put(p, j)
	if yes {
		j = &J{}
	} else {
		p.Wait()
	}
	j.N++
	p.Wait()
}
func c16() {
	j, p := &J{}, &own.Pool{}
	for i := 0; ; i++ {
		if i == 1 {
			p.Wait()
			j.N++
			return
		}
		lib.Put(p, j)
	}
}
func c17() {
	j, p := &J{}, &own.Pool{}
	lib.Put(p, j)
	switch yes {
	case true:
		p.Wait()
		j.N++
	default:
		j.M++
	}
}
func c18() {
	a := [2]J{}
	p := &own.Pool{}
	for i := range a {
		lib.Put(p, &a[i])
	}
	p.Wait()
}
func c19() {
	j, p := &J{}, &own.Pool{}
	done := false
	for !done {
		lib.Put(p, j)
		p.Wait()
		done = true
	}
	j.N++
}
func c20() {
	j, p := &J{}, &own.Pool{}
	defer func() { p.Wait(); j.N++ }()
	lib.Put(p, j)
}
func c21() {
	var last *J
	p := &own.Pool{}
	for range 3 {
		if last != nil {
			p.Wait()
			last.N++
		}
		j := &J{}
		lib.Put(p, j)
		last = j
	}
	p.Wait()
}
func c22() {
	p := &own.Pool{}
	for i := range 2 {
		w := struct{ A, B J }{}
		if i == 0 {
			w.A.N++
		}
		lib.Put(p, &w.A)
		w.B.N++
	}
	p.Wait()
}

func r01() {
	j, p := &J{}, &own.Pool{}
	lib.Put(p, j)
	if no {
		p.Wait()
	}
	j.N++ // want "SAFE003: .* a goroutine"
	p.Wait()
}
func r02() {
	j, p := &J{}, &own.Pool{}
	for range 2 {
		j.N++ // want "SAFE003: .* a goroutine"
		lib.Put(p, j)
	}
	p.Wait()
}
func r03() {
	j, p := &J{}, &own.Pool{}
	if yes {
		lib.Put(p, j)
	}
	j.N++ // want "SAFE003: .* a goroutine"
	p.Wait()
}
func r04() {
	j, p := &J{}, &own.Pool{}
	lib.Put(p, j)
	for range 2 {
		j.N++ // want "SAFE003: .* a goroutine"
	}
	p.Wait()
}
func r05() {
	j, p := &J{}, &own.Pool{}
	lib.Put(p, j)
	if yes {
		println("x")
	} else {
		println("y")
	}
	j.N++ // want "SAFE003: .* a goroutine"
	p.Wait()
}
func r06() {
	j, p := &J{}, &own.Pool{}
	for {
		lib.Put(p, j)
		if yes {
			break
		}
	}
	j.N++ // want "SAFE003: .* a goroutine"
	p.Wait()
}
func r07() {
	w, p := &struct{ A, B J }{}, &own.Pool{}
	lib.Put(p, &w.A)
	if yes {
		w.A.N++ // want "SAFE003: .* a goroutine"
	}
	p.Wait()
}
func r08() {
	n := 0
	lib.Run(own.StartF, func() { n++ })
	if yes {
		n++ // want "SAFE003: .* a goroutine"
	}
	own.WG.Wait()
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "handed/unseen", "handed/bodies", "handed/helpers", "handed/laterown", "handed/turns", "handed/two", "handed/conds", "handed/ways")
}

// A use that is only made after the call has failed is no race, however that is known: by the wrapped error, a flag or
// errors.Is. Functions c.. have no race and those named r.. have one, as go test -race says. r02 and r03 are missed: where
// the two sides of the test have met, a later condition may depend on the error (usesAfter).
func TestUseAfterFailedHandover(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"handed/lib/l.go": handedLib,
		"handed/own/o.go": handedOwn,
		"handed/failed/a.go": `package failed

import (
	"errors"
	"fmt"
	"os"

	"handed/lib"
	"handed/own"
)

type J = lib.J

var yes = len(os.Args) > 0

func c01() error {
	j, p := &J{}, &own.Pool{Closed: true}
	defer p.Wait()
	err := lib.Try(p, j)
	if err != nil {
		err = fmt.Errorf("submit: %w", err)
	}
	if err != nil {
		j.N++
		return err
	}
	return nil
}
func c02() {
	j, p := &J{}, &own.Pool{Closed: true}
	defer p.Wait()
	failed := false
	if err := lib.Try(p, j); err != nil {
		println("failed")
		failed = true
	}
	if failed {
		j.N++
	}
}
func c03() {
	j, p := &J{}, &own.Pool{Closed: true}
	defer p.Wait()
	ok := true
	if err := lib.Try(p, j); err != nil {
		ok = false
	}
	if !ok {
		j.N++
	}
}
func c04() {
	j, p := &J{}, &own.Pool{Closed: true}
	defer p.Wait()
	if err := lib.Try(p, j); errors.Is(err, os.ErrClosed) {
		j.N++
	}
}
func r01() error {
	j, p := &J{}, &own.Pool{}
	defer p.Wait()
	err := lib.Try(p, j)
	if err != nil {
		return fmt.Errorf("submit: %w", err)
	}
	if yes {
		j.N++ // want "SAFE003"
	}
	return nil
}
func r02() {
	j, p := &J{}, &own.Pool{}
	defer p.Wait()
	if err := lib.Try(p, j); err != nil {
		println("failed")
	}
	if yes {
		j.N++
	}
}
func r03() {
	j, p := &J{}, &own.Pool{}
	defer p.Wait()
	if err := lib.Try(p, j); err != nil {
		println("failed")
	}
	for i := 0; i < 2; i++ {
		j.N++
	}
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "handed/failed")
}

// What is only waited for if it is not nil is taken to be waited for, whatever the pool is held in, and so is a channel
// that the call returned. Functions c.. have no race and those named r.. have one, as go test -race says.
func TestWaitIfNotNil(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"handed/chlib/l.go": `package chlib

import "sync"

type J struct {
	Mu sync.Mutex
	WG sync.WaitGroup
	N  int
}

func (j *J) Wait() { j.WG.Wait() }

type Putter interface{ Put(*J) }
type Starter interface{ Start(*J) <-chan struct{} }

func Put(p Putter, j *J)                      { p.Put(j) }
func Start(s Starter, j *J) <-chan struct{} { return s.Start(j) }
func Run(start func(func()), f func())        { start(f) }
`,
		"handed/chown/o.go": `package chown

import (
	"sync"

	"handed/chlib"
)

type Pool struct{ WG sync.WaitGroup }

func (p *Pool) Put(j *chlib.J) { p.WG.Add(1); go func() { defer p.WG.Done(); j.N++ }() }
func (p *Pool) Go(f func())    { p.WG.Add(1); go func() { defer p.WG.Done(); f() }() }
func (p *Pool) Wait()          { p.WG.Wait() }

type Joins struct{}

func (Joins) Put(j *chlib.J) { j.WG.Add(1); go func() { defer j.WG.Done(); j.N++ }() }

func (p *Pool) Start(j *chlib.J) <-chan struct{} {
	done := make(chan struct{})
	go func() { j.N++; close(done) }()
	return done
}
`,
		"handed/notnil/a.go": `package notnil

import (
	"errors"
	"os"

	"handed/chlib"
	"handed/chown"
)

type server struct{ pool *chown.Pool }
type embeds struct{ *chown.Pool }
type joins = chown.Joins

func check() error {
	if len(os.Args) > 100 {
		return errors.New("args")
	}
	return nil
}

func (s *server) c01() int {
	j := &chlib.J{}
	chlib.Put(s.pool, j)
	if s.pool != nil {
		s.pool.Wait()
	}
	return j.N
}
func c02(p *chown.Pool) int {
	n := 0
	chlib.Run(p.Go, func() { n++ })
	if p != nil {
		p.Wait()
	}
	return n
}
func c03(e embeds) int {
	j := &chlib.J{}
	chlib.Put(e, j)
	if e.Pool != nil {
		e.Wait()
	}
	return j.N
}
func c04(p *chown.Pool) int {
	j := &chlib.J{}
	if done := chlib.Start(p, j); done != nil {
		<-done
	}
	return j.N
}
func c05(p *chown.Pool) (n int) {
	for range 3 {
		j := &chlib.J{}
		done := chlib.Start(p, j)
		if done != nil {
			<-done
		}
		n += j.N
	}
	return n
}
func c06(p *chown.Pool, js []*chlib.J) int {
	chlib.Put(p, js[0])
	if len(js) > 0 {
		p.Wait()
	}
	return js[0].N
}
func c07(j *chlib.J) int {
	chlib.Put(joins{}, j)
	var x any = j
	if w, ok := x.(interface{ Wait() }); ok {
		w.Wait()
	}
	return j.N
}
func r04(p *chown.Pool, names []string) (int, error) {
	j := &chlib.J{}
	for _, name := range names {
		if _, err := os.ReadFile(name); err != nil {
			return 0, err
		}
		chlib.Put(p, j)
	}
	return j.N, nil // want "SAFE003"
}
func r05(p *chown.Pool) int {
	j := &chlib.J{}
	for i := range 3 {
		if _, err := os.ReadFile(os.Args[i]); err != nil {
			panic(err)
		}
		chlib.Put(p, j)
	}
	return j.N // want "SAFE003"
}
func c08(p *chown.Pool, names []string) int {
	j := &chlib.J{}
	for _, name := range names {
		if name == "" {
			p.Wait()
			continue
		}
		chlib.Put(p, j)
	}
	return j.N // may be a race, but the last turn may have waited
}
func (s *server) r01() int {
	j := &chlib.J{}
	chlib.Put(s.pool, j)
	if s.pool != nil {
		println("queued")
	}
	return j.N // want "SAFE003"
}
func r03(p *chown.Pool) (n int) {
	for range 3 {
		j := &chlib.J{}
		done := chlib.Start(p, j)
		if done != nil {
			println("started")
		}
		n += j.N // want "SAFE003"
	}
	return n
}
func r02(p *chown.Pool) int {
	j := &chlib.J{}
	chlib.Put(p, j)
	if err := check(); err != nil {
		p.Wait()
	}
	return j.N // want "SAFE003"
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "handed/notnil")
}
