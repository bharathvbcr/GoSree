package ownership_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

const sharedStartHelpers = `
type X struct{ N int }

func (x *X) Bump()     { x.N++ }
func (x *X) StartTwo() { go x.Bump(); go x.Bump() }
func (x *X) StartOne() { go x.Bump() }

type Job interface{ Run() }

func Par(a, b func()) {
	var wg sync.WaitGroup
	wg.Go(a)
	wg.Go(b)
	wg.Wait()
}

func Go2(a, b func()) { go a(); go b() }

func Seq(a, b func()) { a(); b() }

func Go(f func()) { go f() }

func Each(n int, f func(int)) {
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { f(i) })
	}
	wg.Wait()
}

func EachOf(n int, f func(int)) { Each(n, f) }

func EachArg(n int, f func(int)) {
	for i := n - 1; i >= 0; i-- {
		go func(i int) { f(i) }(i)
	}
}

func EachFor(n int, f func(int)) {
	for i := 0; i < n; i++ {
		go func() { f(i) }()
	}
}

func Each0(n int, f func(int)) {
	for range n {
		go func() { f(0) }()
	}
}

func EachHalf(n int, f func(int)) {
	for i := range n {
		go func() { f(i / 2) }()
	}
}

func EachTwice(n int, f func(int)) {
	for range 2 {
		for i := range n {
			go func() { f(i) }()
		}
	}
}

func EachLast(n int, f func(int)) {
	var j int
	for i := range n {
		j = i
		go func() { f(j) }()
	}
}

func EachSkip(n int, f func(int)) {
	for i := 0; i < n; i++ {
		go func() { f(i) }()
		if n > 100 {
			i--
		}
	}
}

func Work(n int, f func(int)) {
	ch := make(chan int)
	for range n {
		go func() {
			for i := range ch {
				f(i)
			}
		}()
	}
}

func Two(a, b *X) {
	go func() { a.N++ }()
	go func() { b.N++ }()
}

func One(a *X) { go func() { a.N++ }() }

func OneSafely(a *X) { Go(func() { a.N++ }) }

func OneRound(a *X) {
	for range 2 {
		go func() { a.N++ }()
	}
}

func Jobs(a, b Job) { go a.Run(); go b.Run() }

func ParT[A any](x A, n int, f func(A)) {
	for range n {
		go func() { f(x) }()
	}
}
`

const sharedStartVars = `	x, y, n := &T{}, &T{}, 0
	out, ps, sums := make([]int, 8), []*T{x, x}, make([]T, 8)
	in, whole := make([]int, 8), make([]int, 9)
	tail, first := whole[1:], &whole[0]
	v, w := &X{}, &X{}
	x.P = y; x.Q = y
	_, _, _, _, _, _, _, _, _, _, _ = x, y, n, in, out, ps, sums, v, w, tail, first
`

// What one call gives to several goroutines, in a literal that is checked in place: want says whether it is reported.
var sharedStartCases = []struct {
	body string
	want bool
}{
	// Each goroutine has an element of its own only if its index is its own, and if the element is all it uses.
	{"Each(4, func(i int) { out[i]++ })", false},
	{"EachOf(4, func(i int) { out[i] = i })", false},
	{"EachArg(4, func(i int) { out[i] = i })", false},
	{"EachFor(4, func(i int) { out[i] = i })", false},
	{"Each(4, func(i int) { sums[i].N++ })", false},
	{"Each(2, func(i int) { ps[i] = &T{} })", false},
	{"Each(2, func(i int) { ps[i].N++ })", true},
	{"Each(2, func(i int) { sums[i].P.N++ })", true},
	{"Each(2, func(i int) { out[i] = out[i+1] })", true},
	{"Each(4, func(i int) { whole[i] = tail[i] })", true},
	{"Each(4, func(i int) { whole[i]++; *first = 1 })", true},
	{"Each(4, func(i int) { in[i] = out[i] })", false},
	{"lent := in; Each(4, func(i int) { in[i] = lent[i+1] })", true},
	{"Each0(4, func(i int) { out[i]++ })", true},
	{"EachHalf(4, func(i int) { out[i]++ })", true},
	{"EachTwice(4, func(i int) { out[i]++ })", true},
	{"EachLast(4, func(i int) { out[i]++ })", true},
	{"EachSkip(4, func(i int) { out[i]++ })", true},
	{"Work(4, func(i int) { out[i]++ })", true},

	// Two paths from one variable may lead to one place.
	{"Go2(func() { x.N++ }, func() { x.M++ })", false},
	{"Go2(func() { x.P.N++ }, func() { x.Q.N++ })", true},
	{"Go2(func() { x.N++ }, func() { x.P.N++ })", true},
	{"Go2(func() { x.N++ }, func() { x.P.M++ })", false},
	{"Go2(func() { x.P.N++ }, func() { x.P = nil })", true},
	{"Go2(func() { x.A[0]++ }, func() { x.B[0]++ })", true},
	{"Go2(func() { x.A[0]++ }, func() { x.N++ })", false},
	{"Go2(func() { *x.I++ }, func() { x.N++ })", true},
	{"Go2(func() { x.In.K++ }, func() { x.Im.K++ })", false},

	// A helper that is itself started with go.
	{"go Par(func() { x.N++ }, func() { x.N++ })", true},
	{"go Par(func() { x.N++ }, func() { v.N++ })", false},
	{"go Each(4, func(int) { x.N++ })", true},
	{"go Seq(func() { x.N++ }, func() { x.N++ })", false},
	{"go Two(v, v)", true},
	{"go v.StartTwo()", true},
	{"go v.StartOne()", false},
	{"defer Par(func() { x.N++ }, func() { x.N++ })", true},

	// Memory given as it is.
	{"Two(v, v)", true},
	{"Two(v, w)", false},
	{"One(v)", false},
	{"OneSafely(v)", false},
	{"OneRound(v)", true},
	{"Jobs(j{x}, j{x})", true},
	{"ParT(x, 2, func(x *T) { x.N++ })", true},
}

const sharedStartTypes = `
type In struct{ K int }

type T struct {
	N, M   int
	P, Q   *T
	A, B   []int
	I      *int
	In, Im In
}

type j struct{ x *T }

func (a j) Run() { a.x.N++ } // want Run:"ownership summary"
`

func TestOneCallGivesMemoryToSeveralGoroutines(t *testing.T) {
	var bodies []string
	for _, tc := range sharedStartCases {
		bodies = append(bodies, tc.body)
	}
	head := "package p\n\nimport \"sync\"\n" + sharedStartHelpers + sharedStartTypes + "\n"
	// The memory is captured by the literal around the call, or is what that is called with.
	for name, format := range map[string]string{
		"captured": "func use%d() {\n%s\tfunc() { %s }()\n}",
		"passed": "func use%d() {\n%s\tfunc(x, y *T, out []int, ps []*T, sums []T, v, w *X) { _, _, _, _, _, _, _ = x, y, out, ps, sums, v, w; n++; " +
			"%s }(x, y, out, ps, sums, v, w)\n}",
	} {
		reports := reportsPerCase(t, head, bodies, func(i int, body string) string {
			return fmt.Sprintf(format, i, sharedStartVars, body)
		})
		for i, tc := range sharedStartCases {
			if got := reports[i]; (len(got) != 0) != tc.want {
				t.Errorf("%s, %s: want a report: %v, got %q", tc.body, name, tc.want, got)
			}
		}
	}
}

// What gets a second name for the slice only after the call is a use after the move, and not a share in the call.
func TestSliceLentAfterEachGoroutineHadItsElement(t *testing.T) {
	got := reportsPerCase(t, "package p\n\nimport \"sync\"\n"+sharedStartHelpers+sharedStartTypes+"\n",
		[]string{"Each(4, func(i int) { in[i] = out[i] }); lent := in; _ = lent"}, func(i int, body string) string {
			return fmt.Sprintf("func use%d() {\n%s\tfunc() { %s }()\n}", i, sharedStartVars, body)
		})
	if len(got[0]) != 1 || !strings.Contains(got[0][0], "SAFE003") {
		t.Errorf("want SAFE003 only, got %q", got[0])
	}
}

// TestOneCallGivesMemoryToSeveralGoroutines with the helpers in another package, where all that is known of them is their facts.
func TestOneCallToAnotherPackageGivesMemoryToSeveralGoroutines(t *testing.T) {
	t.Parallel()
	src := "package sharedstart\n\nimport . \"sharedstart/dep\"\n" + sharedStartTypes
	for i, tc := range sharedStartCases {
		want := ""
		if tc.want {
			want = " // want `SAFE00[234]: `"
			if strings.HasPrefix(tc.body, "defer") {
				want += " `SAFE003: `"
			}
		}
		src += fmt.Sprintf("\nfunc use%d() {\n%s\tfunc() {\n\t\t%s%s\n\t}()\n}\n", i, sharedStartVars, tc.body, want)
	}
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"sharedstart/dep/dep.go":     "package dep\n\nimport \"sync\"\n" + sharedStartHelpers,
		"sharedstart/sharedstart.go": src,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	analysistest.Run(t, dir, ownership.Analyzer, "sharedstart")
}

// Two literals that one call starts are only said to race if nothing they or the helper call may order them. What a
// function of another package does, or a method called through an interface, is not known.
func TestWhatMayOrderTwoLiteralsIsNotReported(t *testing.T) {
	t.Parallel()
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"mayorder/dep/dep.go": `package dep

import "sync"

var mu sync.Mutex

func Lock()   { mu.Lock() }
func Unlock() { mu.Unlock() }

type Box struct {
	mu sync.Mutex
	N  int
}

func (b *Box) Lock()   { b.mu.Lock() }
func (b *Box) Unlock() { b.mu.Unlock() }

type Group struct{ wg sync.WaitGroup }

func (g *Group) Go(f func()) { g.wg.Go(f) }
func (g *Group) Wait()       { g.wg.Wait() }

type Sem chan struct{}

func (s Sem) Wait() { <-s }
func (s Sem) Done() { close(s) }
`,
		"mayorder/mayorder.go": `package mayorder

import (
	"fmt"
	"strconv"
	"sync"
	"time"

	"mayorder/dep"
)

type T struct {
	N int
	S string
}

type locker interface{ Lock(); Unlock() }

type waiter interface{ Wait() }

func par(a, b func()) {
	var wg sync.WaitGroup
	wg.Go(a)
	wg.Go(b)
	wg.Wait()
}

func inTurn(a, b func()) {
	var g dep.Group
	g.Go(a)
	g.Wait()
	b()
}

func inTurnByInterface(a, b func()) {
	var g sync.WaitGroup
	g.Go(a)
	var w waiter = &g
	w.Wait()
	b()
}

func locked(a, b func()) {
	go func() { dep.Lock(); a(); dep.Unlock() }() // want "SAFE002"
	go func() { dep.Lock(); b(); dep.Unlock() }() // want "SAFE002"
}

func use() {
	var l locker = &sync.Mutex{}
	x, b, s := &T{}, &dep.Box{}, make(dep.Sem)
	par(func() { dep.Lock(); x.N++; dep.Unlock() }, func() { dep.Lock(); x.N++; dep.Unlock() })
	par(func() { b.Lock(); b.N++; b.Unlock() }, func() { b.Lock(); b.N++; b.Unlock() })
	y := &T{}
	par(func() { l.Lock(); y.N++; l.Unlock() }, func() { l.Lock(); y.N++; l.Unlock() })
	z := &T{}
	par(func() { z.N++; s.Done() }, func() { s.Wait(); z.N++ })
	u, v, w := &T{}, &T{}, &T{}
	inTurn(func() { u.N++ }, func() { u.N++ })
	inTurnByInterface(func() { v.N++ }, func() { v.N++ })
	locked(func() { w.N++ }, func() { w.N++ })
}

func three(a, b, c func()) {
	var wg sync.WaitGroup
	wg.Go(a)
	wg.Go(b)
	wg.Go(c)
	wg.Wait()
}

// These order nothing.
func racy() {
	x, y, z := &T{}, &T{}, &T{}
	par(func() { x.S = strconv.Itoa(1) }, func() { fmt.Println(x.S) }) // want "SAFE004"
	par(func() { time.Sleep(1); y.N++ }, func() { y.N++ }) // want "SAFE004"
	three(func() { z.N++ }, func() {}, func() { z.N++ }) // want "SAFE004"
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	analysistest.Run(t, dir, ownership.Analyzer, "mayorder")
}
