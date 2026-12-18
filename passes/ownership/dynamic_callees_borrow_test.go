package ownership_test

import "testing"

func TestDynamicInterfaceSpawnersIsoAndHolds(t *testing.T) {
	analyseWalk(t, `package walk

import "sync"

type goer interface{ Go(func()) }

func waitGroupViaInterface() {
	x := 0
	b := &x //gosree:mut
	var wg sync.WaitGroup
	var g goer = &wg
	g.Go(func() { *b = 1 }) // want "CAP003: stack-scoped borrow 'b'"
	*b = 2
	wg.Wait()
}

type Job struct{ ID int }

type Sink interface{ Take(j *Job) }

type worker struct{ done chan struct{} }

//gosree:iso j
func (w worker) Take(j *Job) { // want Take:"ownership summary"
	go func() {
		j.ID++
		close(w.done)
	}()
}

func isoViaInterface() {
	done := make(chan struct{})
	var s Sink = worker{done: done}
	j := &Job{}
	s.Take(j)
	j.ID = 1 // want "SAFE003:"
	<-done
}

//gosree:imm
type Guarded struct { // want Guarded:"imm"
	mu sync.Mutex
	n  int //gosree:guarded_by mu
}

//gosree:holds mu
func (g *Guarded) bumpLocked() { g.n++ }

type bumper interface{ bumpLocked() }

func holdsViaOpenInterface(b bumper) {
	b.bumpLocked() // want "SAFE009: bumpLocked requires mu to be held"
}

func holdsViaConcreteInterfaceLocked(g *Guarded) {
	var b bumper = g
	g.mu.Lock()
	b.bumpLocked()
	g.mu.Unlock()
}

func holdsViaConcreteInterfaceUnlocked(g *Guarded) {
	var b bumper = g
	b.bumpLocked() // want "SAFE009: bumpLocked requires mu to be held"
}

var _ bumper = (*Guarded)(nil)
`)
}

func TestStdlibSpawnersPoolNewAndTimerReset(t *testing.T) {
	analyseWalk(t, `package walk

import (
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"
)

type Job struct{ ID int }

func cleanupRace() {
	j := &Job{}
	k := new([64]byte)
	runtime.AddCleanup(k, func(int) { j.ID = 2 }, 0)
	j.ID = 1 // want "SAFE003:"
}

func poolNewLiteralRace() *sync.Pool {
	n := 0
	return &sync.Pool{New: func() any {
		n++ // want "SAFE008:"
		return new(int)
	}}
}

func poolNewFieldAssignRace() *sync.Pool {
	n := 0
	p := &sync.Pool{}
	p.New = func() any {
		n++ // want "SAFE008:"
		return new(int)
	}
	return p
}

func poolNewCleanPure() *sync.Pool {
	return &sync.Pool{New: func() any { return new(int) }}
}

func runParallelRace(b *testing.B) {
	n := 0
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			n++ // want "SAFE008:"
		}
	})
}

func afterFuncResetRace() {
	j := &Job{}
	t := time.AfterFunc(time.Millisecond, func() {
		j.ID++ // want "SAFE008:"
	})
	t.Reset(0) // want "SAFE003:"
}

func afterFuncStopClean() {
	j := &Job{}
	t := time.AfterFunc(time.Millisecond, func() {
		j.ID++
	})
	t.Stop()
}

func syncCallbacksClean() {
	var once sync.Once
	n := 0
	once.Do(func() { n++ })
	xs := []int{3, 1, 2}
	slices.SortFunc(xs, func(a, b int) int {
		n++
		return a - b
	})
	_ = n
}
`)
}

func TestCAP003IndirectAndFieldAddressBorrows(t *testing.T) {
	analyseWalk(t, `package walk

type Box struct{ in int }

func fieldAddrLocalSend(ch chan *int) {
	v := Box{}
	b := &v //gosree:mut
	ch <- &b.in // want "CAP003: stack-scoped borrow 'b'"
}

//gosree:mub b
func fieldAddrParamSend(ch chan *int, b *Box) {
	ch <- &b.in // want "CAP003: stack-scoped borrow 'b'"
}

type Tuple struct{ p *int }

func (t Tuple) bump() { *t.p++ }

//gosree:mub b
func sendClosureCapturingBorrow(ch chan func(), b *int) {
	ch <- func() { *b = 1 } // want "CAP003: stack-scoped borrow 'b'"
}

//gosree:mub b
func tupleInClosure(b *int) {
	t := Tuple{p: b}
	go func() { *t.p = 1 }() // want "CAP003: stack-scoped borrow 'b'"
}

//gosree:mub b
func boundMethodOfTuple(b *int) {
	t := Tuple{p: b}
	f := t.bump
	go f() // want "CAP003: stack-scoped borrow 'b'"
}

func readTuple(t Tuple) int { return *t.p }

func readOnlyTransientTupleClean() int {
	x := 0
	b := &x //gosree:mut
	t := Tuple{p: b}
	return readTuple(t)
}
`)
}
