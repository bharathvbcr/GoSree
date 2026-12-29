package ownership_test

import "testing"

const errgroupStub = `package errgroup

import "context"

type Group struct{ err error }

func WithContext(ctx context.Context) (*Group, context.Context) { return &Group{}, ctx }
func (g *Group) Go(f func() error) { go f() }
func (g *Group) Wait() error       { return g.err }
`

// TestScopedReadOnlyBorrowRaceCorpus verifies all 7 Go 1.27 race-corpus TestNoRace* patterns
// pass with zero SAFE003 findings under automatic scoped read-only borrow inference.
func TestScopedReadOnlyBorrowRaceCorpus(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "TestNoRaceMapRR",
			src: `package p

func f() {
	m := make(map[int]int)
	m[1] = 2
	ch := make(chan bool, 1)
	go func() {
		_ = m[1]
		ch <- true
	}()
	_ = m[1]
	<-ch
}
`,
		},
		{
			name: "TestNoRaceMapRangeRange",
			src: `package p

func f() {
	m := make(map[int]int)
	m[1] = 2
	m[2] = 3
	ch := make(chan bool, 1)
	go func() {
		for k, v := range m {
			_, _ = k, v
		}
		ch <- true
	}()
	for k, v := range m {
		_, _ = k, v
	}
	<-ch
	m[3] = 4
}
`,
		},
		{
			name: "TestNoRaceBlank",
			src: `package p

func f() {
	var x int
	ch := make(chan bool, 1)
	go func() {
		_ = x
		ch <- true
	}()
	_ = x
	<-ch
	x = 1
}
`,
		},
		{
			name: "TestNoRaceSliceLenCap",
			src: `package p

func f() {
	s := make([]int, 10)
	ch := make(chan bool, 1)
	go func() {
		_ = len(s)
		_ = cap(s)
		ch <- true
	}()
	_ = len(s)
	_ = cap(s)
	<-ch
}
`,
		},
		{
			name: "TestNoRaceSliceCopyRead",
			src: `package p

func f() {
	src := []int{1, 2, 3}
	dst := make([]int, len(src))
	ch := make(chan bool, 1)
	go func() {
		dst2 := make([]int, len(src))
		copy(dst2, src)
		ch <- true
	}()
	copy(dst, src)
	<-ch
}
`,
		},
		{
			name: "TestNoRacePointerSliceCopyRead",
			src: `package p

func f() {
	a, b := 1, 2
	src := []*int{&a, &b}
	dst := make([]*int, len(src))
	ch := make(chan bool, 1)
	go func() {
		dst2 := make([]*int, len(src))
		copy(dst2, src)
		_ = *dst2[0]
		ch <- true
	}()
	copy(dst, src)
	_ = *dst[0]
	<-ch
}
`,
		},
		{
			name: "TestNoRaceStackPushPop",
			src: `package p

type stack []int

func (s *stack) push(x int) { *s = append(*s, x) }
func (s *stack) pop() int {
	n := len(*s) - 1
	x := (*s)[n]
	*s = (*s)[:n]
	return x
}

func f() {
	var s stack
	go func(s *stack) {}(&s)
	s.push(1)
	x := s.pop()
	_ = x
}
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := advDiagLines(t, tc.src, "SAFE003"); len(got) != 0 {
				t.Fatalf("expected 0 SAFE003 findings, got lines %v", got)
			}
			if got := advDiagLines(t, tc.src, "SAFE002"); len(got) != 0 {
				t.Fatalf("expected 0 SAFE002 findings, got lines %v", got)
			}
			if got := advDiagLines(t, tc.src, "SAFE004"); len(got) != 0 {
				t.Fatalf("expected 0 SAFE004 findings, got lines %v", got)
			}
		})
	}
}

// TestScopedReadOnlyBorrowErrgroupServer models oauth2-proxy (*server).Start errgroup.Group.Go
// read-only worker fan-out on a receiver struct.
func TestScopedReadOnlyBorrowErrgroupServer(t *testing.T) {
	t.Run("readOnlyFanOutDropsSAFE003KeepsSAFE002", func(t *testing.T) {
		runFiles(t, map[string]string{
			"golang.org/x/sync/errgroup/errgroup.go": errgroupStub,
			"a/a.go": `package a

import (
	"golang.org/x/sync/errgroup"
)

type server struct {
	addr    string
	metrics string
	count   int
}

func (s *server) runServer() error {
	_ = s.addr
	return nil
}

func (s *server) runMetrics() error {
	_ = s.metrics
	return nil
}

func (s *server) start() error {
	var g errgroup.Group
	g.Go(func() error { return s.runServer() })  // want "SAFE002"
	g.Go(func() error { return s.runMetrics() }) // want "SAFE002"
	return g.Wait()
}
`,
		}, "a")
	})

	t.Run("writeBeforeWaitStillFlagsSAFE003", func(t *testing.T) {
		runFiles(t, map[string]string{
			"golang.org/x/sync/errgroup/errgroup.go": errgroupStub,
			"a/a.go": `package a

import (
	"golang.org/x/sync/errgroup"
)

type server struct {
	addr  string
	count int
}

func (s *server) runServer() error {
	_ = s.addr
	return nil
}

func startOwned() error {
	s := &server{addr: ":8080"}
	var g errgroup.Group
	g.Go(func() error { return s.runServer() })
	s.count = 1 // want "SAFE003"
	return g.Wait()
}
`,
		}, "a")
	})

	t.Run("localStructFanOutAndPostWaitMutateClean", func(t *testing.T) {
		runFiles(t, map[string]string{
			"golang.org/x/sync/errgroup/errgroup.go": errgroupStub,
			"a/a.go": `package a

import (
	"golang.org/x/sync/errgroup"
)

type server struct {
	addr    string
	metrics string
	count   int
}

func (s *server) runServer() error {
	_ = s.addr
	return nil
}

func (s *server) runMetrics() error {
	_ = s.metrics
	return nil
}

func startLocal() error {
	s := &server{addr: ":8080", metrics: ":9090"}
	var g errgroup.Group
	g.Go(func() error { return s.runServer() })
	g.Go(func() error { return s.runMetrics() })
	_ = s.addr
	err := g.Wait()
	s.count = 1
	return err
}
`,
		}, "a")
	})
}

// TestScopedReadOnlyBorrowRaces verifies zero false negatives on concurrent read-write races,
// pointer-alias writes, fire-and-forget goroutines, C1 loop-spawn guards, and C2 channel hand-offs.
func TestScopedReadOnlyBorrowRaces(t *testing.T) {
	raceCases := []struct {
		name string
		src  string
	}{
		{
			name: "mapReadWriteBeforeJoin",
			src: `package p

func f() {
	m := make(map[int]int)
	m[1] = 2
	ch := make(chan bool, 1)
	go func() {
		_ = m[1]
		ch <- true
	}()
	m[2] = 3
	<-ch
}
`,
		},
		{
			name: "sliceReadAppendBeforeJoin",
			src: `package p

func f() {
	s := make([]int, 1, 4)
	ch := make(chan bool, 1)
	go func() {
		_ = s[0]
		ch <- true
	}()
	_ = append(s, 2)
	<-ch
}
`,
		},
		{
			name: "structReadWriteBeforeJoin",
			src: `package p

type S struct{ X int }

func f() {
	s := &S{X: 1}
	ch := make(chan bool, 1)
	go func() {
		_ = s.X
		ch <- true
	}()
	s.X = 2
	<-ch
}
`,
		},
		{
			name: "pointerAliasWriteBeforeJoin",
			src: `package p

type S struct{ X int }

func f() {
	s := &S{X: 1}
	alias := &s.X
	ch := make(chan bool, 1)
	go func() {
		_ = s.X
		ch <- true
	}()
	*alias = 2
	<-ch
}
`,
		},
		{
			name: "copiedPointerElemWriteBeforeJoin",
			src: `package p

func f() {
	a := 1
	src := []*int{&a}
	dst := make([]*int, len(src))
	ch := make(chan bool, 1)
	go func() {
		_ = *src[0]
		ch <- true
	}()
	copy(dst, src)
	*dst[0] = 2
	<-ch
}
`,
		},
		{
			name: "fireAndForgetNoJoin",
			src: `package p

func f() {
	m := make(map[int]int)
	m[1] = 2
	go func() {
		_ = m[1]
	}()
	_ = m[1]
}
`,
		},
		{
			name: "C1_loopSpawnReaderPlusParentWriteAfterSpawn",
			src: `package p

import "sync"

func f() {
	m := make(map[int]int)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Go(func() {
			_ = m[0]
		})
		m[1] = i
	}
	wg.Wait()
}
`,
		},
		{
			name: "C1_loopSpawnReaderPlusParentWriteBeforeSpawn",
			src: `package p

import "sync"

func f() {
	m := make(map[int]int)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		m[1] = i
		wg.Go(func() {
			_ = m[0]
		})
	}
	wg.Wait()
}
`,
		},
		{
			name: "C1_loopSpawnReaderPlusSiblingWriterGoroutine",
			src: `package p

import "sync"

func f() {
	m := make(map[int]int)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		if i == 0 {
			wg.Go(func() {
				_ = m[0]
			})
		} else {
			wg.Go(func() {
				m[1] = 2
			})
		}
	}
	wg.Wait()
}
`,
		},
		{
			name: "C2_readerForwardsBorrowedPointerOverChannel",
			src: `package p

func f() {
	x := new(int)
	out := make(chan *int, 1)
	done := make(chan bool, 1)
	go func() {
		out <- x
		done <- true
	}()
	_ = *x
	<-done
	_ = <-out
}
`,
		},
		{
			name: "C2_readerSpawnsNestedGoroutine",
			src: `package p

func f() {
	m := make(map[int]int)
	m[1] = 2
	done := make(chan bool, 1)
	go func() {
		go func() { _ = m[1] }()
		done <- true
	}()
	_ = m[1]
	<-done
	m[1] = 3
}
`,
		},
		{
			name: "C2_readerCallsInterfaceMethodWithBorrowedValue",
			src: `package p

type Reader interface {
	Read(*int)
}

func f(r Reader) {
	x := new(int)
	done := make(chan bool, 1)
	go func() {
		r.Read(x)
		done <- true
	}()
	_ = *x
	<-done
}
`,
		},
	}

	for _, tc := range raceCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := advDiagLines(t, tc.src, "SAFE003"); len(got) == 0 {
				t.Fatalf("expected SAFE003 finding for %s, got none", tc.name)
			}
		})
	}
}

// TestScopedReadOnlyBorrowLoopSemantics verifies that loop-repeated spawns without a per-iteration
// join still report SAFE003 (preserving GoSree's one-owner-at-a-time loop invariant, as locked in
// sp_forkjoin/loopGoOneWait), while a loop with a per-iteration join barrier is clean.
func TestScopedReadOnlyBorrowLoopSemantics(t *testing.T) {
	t.Run("loopRepeatedSpawnOuterWaitStillFlagsSAFE003", func(t *testing.T) {
		const src = `package p

import "sync"

func f() {
	m := make(map[int]int)
	m[0] = 42
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Go(func() {
			_ = m[0]
		})
	}
	wg.Wait()
	m[1] = 99
}
`
		if got := advDiagLines(t, src, "SAFE003"); len(got) == 0 {
			t.Fatalf("expected SAFE003 finding for loop-repeated spawn with outer Wait, got none")
		}
	})

	t.Run("loopPerIterationJoinClean", func(t *testing.T) {
		const src = `package p

import "sync"

func f() {
	m := make(map[int]int)
	m[0] = 42
	for i := 0; i < 4; i++ {
		var wg sync.WaitGroup
		wg.Go(func() {
			_ = m[0]
		})
		_ = m[0]
		wg.Wait()
	}
	m[1] = 99
}
`
		if got := advDiagLines(t, src, "SAFE003"); len(got) != 0 {
			t.Fatalf("expected 0 SAFE003 findings for per-iteration joined loop readers, got %v", got)
		}
	})
}

// TestScopedReadOnlyBorrowPreservesCAP003 verifies stack-scoped //gosree:rob and //gosree:mub
// variables still report CAP003 even when captured by a read-only joined goroutine.
func TestScopedReadOnlyBorrowPreservesCAP003(t *testing.T) {
	const src = `package p

type S struct{ X int }

func f() {
	s := &S{X: 1}
	//gosree:rob
	r := s
	ch := make(chan bool, 1)
	go func() {
		_ = r.X
		ch <- true
	}()
	_ = r.X
	<-ch
}
`
	if got := advDiagLines(t, src, "CAP003"); len(got) == 0 {
		t.Fatal("expected CAP003 for stack-scoped //gosree:rob captured by goroutine, got none")
	}
}
