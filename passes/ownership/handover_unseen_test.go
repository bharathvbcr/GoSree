package ownership

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

// What a helper of another package hands to a method of this package is judged by the body of the method, and what it
// hands to one of a third package only by what is certain (unseenMove, usesAfter). Functions c.. have no race and
// those named r.. have one, as go test -race says. Without a want are races that are missed, since the helper may wait
// (r08, r09, r26), the call may have failed (r23), or the wait may be the one for this goroutine (r27); with one are
// ways.c16, whose loop runs once, and bodies.c02, whose group is in a struct literal. bodies.r08 follows a pointer that
// the method keeps, and in bodies.r10 the method fails after the start.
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
func r08() { j, p := &J{}, &pool{}; lib.Maybe(yes, p, j); j.N++; p.Wait() }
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
		lib.Put(p, j) // want "SAFE003: .* a goroutine"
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
	analysistest.Run(t, dir, Analyzer, "handed/unseen", "handed/bodies", "handed/ways")
}
