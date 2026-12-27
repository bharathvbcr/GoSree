package ownership_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

func runClosureProjSnippet(t *testing.T, src string) {
	t.Helper()
	dir := t.TempDir()
	pkgDir := filepath.Join(dir, "src", "p")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "p.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	analysistest.Run(t, dir, ownership.Analyzer, "p")
}

func TestClosureProjShareableFields(t *testing.T) {
	runClosureProjSnippet(t, `package p

import (
	"log"
	"sync"
	"time"
)

type raftState struct {
	state         int
	routinesGroup sync.WaitGroup
}

func (r *raftState) goFunc() {
	r.routinesGroup.Add(1)
	go func() {
		defer r.routinesGroup.Done()
	}()
	_ = r.state
}

type manager struct {
	messages chan int
	count    int
}

func (m *manager) start() {
	go func() {
		<-m.messages
	}()
	m.count++
}

type server struct {
	logger    *log.Logger
	errLogger *log.Logger
	name      string
}

func (s *server) start() {
	go func() {
		if s.logger != nil {
			s.logger.Println("started")
		}
	}()
	go func() {
		if s.errLogger != nil {
			s.errLogger.Println("ready")
		}
	}()
	_ = s.name
}

func timerReset() {
	t := time.NewTimer(time.Hour)
	go func() {
		<-t.C
	}()
	t.Stop()
	t.Reset(time.Second)
}
`)
}

func TestClosureProjDisjointStructFields(t *testing.T) {
	runClosureProjSnippet(t, `package p

type point struct{ x, y int }
type nested struct{ s1, s2 point }
type ptrPair struct{ s1, s2 *point }
type slicePair struct{ a, b []int }

func disjointNested() {
	c := make(chan bool, 1)
	var s nested
	go func() {
		s.s2.x = 1
		c <- true
	}()
	s.s2.y = 2
	<-c
}

func disjointPtrFields() {
	c := make(chan bool, 1)
	p := ptrPair{&point{}, &point{}}
	go func() {
		p.s1.x = 1
		c <- true
	}()
	p.s1.y = 2
	<-c
}

func disjointPtrReadWhole() {
	c := make(chan bool, 1)
	p := ptrPair{&point{}, &point{}}
	go func() {
		p.s1.x = 1
		c <- true
	}()
	_ = p
	<-c
}

func disjointWithJoinAndWholeRead() {
	p := point{0, 0}
	ch := make(chan bool, 1)
	go func() {
		p.x = 1
		ch <- true
	}()
	p.y = 1
	<-ch
	_ = p
}

func disjointSlices() {
	ch := make(chan bool, 1)
	var s slicePair
	s.a = make([]int, 10)
	s.b = make([]int, 10)
	go func() {
		for range s.a {
		}
		ch <- true
	}()
	s.b[5] = 5
	<-ch
}
`)
}

func TestClosureProjCapturelessFuncCells(t *testing.T) {
	runClosureProjSnippet(t, `package p

func capturelessLoop() {
	done := make(chan bool, 2)
	empty := func(p *int) { _ = p }
	for i := 0; i < 2; i++ {
		go func() {
			var x int
			empty(&x)
			done <- true
		}()
	}
	for i := 0; i < 2; i++ {
		<-done
	}
}

func capturelessReassigned() {
	done := make(chan bool, 1)
	f := func(p *int) { _ = p }
	go func() {
		var x int
		f(&x)
		done <- true
	}()
	f = func(p *int) { _ = p } // want "used after it was captured by a goroutine"
	<-done
}

func capturingFuncNotFinal() {
	done := make(chan bool, 2)
	shared := 0
	f := func() { shared++ }
	for i := 0; i < 2; i++ {
		go func() { // want "used after it was captured by a goroutine"
			f()
			done <- true
		}()
	}
	for i := 0; i < 2; i++ {
		<-done
	}
}
`)
}

func TestClosureProjSoundnessGuardrails(t *testing.T) {
	runClosureProjSnippet(t, `package p

type point struct{ x, y int }
type nested struct{ s1, s2 point }
type ptrPair struct{ s1, s2 *point }
type slicePair struct{ a, b []int }

func sameFieldWriteWrite() {
	c := make(chan bool, 1)
	var s nested
	go func() {
		s.s2.y = 1
		c <- true
	}()
	s.s2.y = 2 // want "used after it was captured by a goroutine"
	<-c
}

func wholeStructOverwrite() {
	c := make(chan bool, 1)
	var s nested
	go func() {
		s.s1.x = 1
		c <- true
	}()
	s = nested{} // want "used after it was captured by a goroutine"
	<-c
}

func sameFieldReadWrite() {
	p := point{0, 0}
	ch := make(chan bool, 1)
	go func() {
		p.x = 1
		ch <- true
	}()
	_ = p.x // want "used after it was captured by a goroutine"
	<-ch
}

func sameFieldClosureReadParentWrite() {
	p := point{0, 0}
	ch := make(chan bool, 1)
	go func() {
		_ = p.x
		ch <- true
	}()
	p.x = 1 // want "used after it was captured by a goroutine"
	<-ch
}

func aliasedPtrFields() {
	c := make(chan bool, 1)
	q := &point{}
	p := ptrPair{q, q}
	go func() {
		p.s1.x = 1
		c <- true
	}()
	p.s2.x = 2 // want "used after it was captured by a goroutine"
	<-c
}

func aliasedSliceFields() {
	ch := make(chan bool, 1)
	x := make([]int, 10)
	var s slicePair
	s.a = x
	s.b = x
	go func() {
		for range s.a {
		}
		ch <- true
	}()
	s.b[5] = 5 // want "used after it was captured by a goroutine"
	<-ch
}

func outerLoopStructWriteSelfRace() {
	var s nested
	for i := 0; i < 2; i++ {
		go func() { // want "used after it was captured by a goroutine"
			s.s1.x = 1
		}()
	}
}

func outerLoopAliasedPtrWrite() {
	q := &point{}
	for i := 0; i < 2; i++ {
		p := q // want "used after it was captured by a goroutine"
		go func() {
			p.x = 1
		}()
	}
}

func sinkPtr(*point) {}

func opaqueCalleeFallback() {
	p := &point{}
	go func() {
		sinkPtr(p)
	}()
	p.y = 1 // want "used after it was captured by a goroutine"
}

func dynamicIndexFallback(idx int) {
	arr := [4]int{}
	go func() {
		arr[idx] = 1
	}()
	arr[0] = 2 // want "used after it was captured by a goroutine"
}
`)
}

// TestClosureProjForeignMemoryStaysInRegion pins captures whose projected places live in memory the
// function did not allocate: the caller or another goroutine may write them, so a goroutine reading
// them is still told the capture is not owned here, however few fields it reads.
func TestClosureProjForeignMemoryStaysInRegion(t *testing.T) {
	runClosureProjSnippet(t, `package p

type sub struct{ value int }
type cfg struct {
	sub  *sub
	rate int
}
type holder struct{ n int }
type outer struct{ inner *holder }

func byValueStructWithPointerField(c cfg) {
	go func() { // want "is not owned here"
		_ = c.sub.value
	}()
}

func pointerParameterField(p *holder) {
	go func() { // want "is not owned here"
		_ = p.n
	}()
}

func pointerFromParameterField(o *outer) {
	q := o.inner
	go func() { // want "is not owned here"
		_ = q.n
	}()
}

type wrapper struct{ q *holder }

func localStructFieldStoredFromParameter(p *holder) {
	var s wrapper
	s.q = p
	go func() { // want "is not owned here"
		_ = s.q.n
	}()
}
`)
}
