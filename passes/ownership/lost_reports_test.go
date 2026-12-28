package ownership_test

import (
	"fmt"
	"strings"
	"testing"
)

// TestMovedParameterThatIsSafeToShare: a parameter of type error is safe to share, and has no node in the graph. The
// pointer that a caller passes for it is not, and moves if the function sends it.
func TestMovedParameterThatIsSafeToShare(t *testing.T) {
	const helpers = `
type Collector struct{ ch chan error }

func (c *Collector) Report(err error)   { c.ch <- err }
func Send(ch chan error, err error)     { ch <- err }
func Read(err error) int                { return len(err.Error()) }
func Joined(err error)                  { done := make(chan int); go func() { println(err.Error()); close(done) }(); <-done }
`
	const uses = `
type E struct{ N int }

func (e *E) Error() string { return "x" } // want Error:"ownership summary"

func report(c *Collector)      { e := &E{}; c.Report(e); e.N = 1 } // want "SAFE003"
func reportTwice(c *Collector) { e := &E{}; c.Report(e); c.Report(e) } // want "SAFE003"
func send(ch chan error)       { e := &E{}; Send(ch, e); e.N = 1 } // want "SAFE003"
func returned(ch chan error) error { e := &E{}; Send(ch, e); return e } // want "SAFE003"

func before(ch chan error)     { e := &E{}; e.N = 1; Send(ch, e) }
func another(ch chan error)    { for i := range 3 { e := &E{}; e.N = i; Send(ch, e) } }
func read()                    { e := &E{}; Read(e); e.N = 1 }
func joined()                  { e := &E{}; Joined(e); e.N = 1 }
func constant(ch chan error)   { var e error; Send(ch, e); Send(ch, e) }
`
	var lib strings.Builder
	for line := range strings.Lines(helpers) {
		if name, ok := strings.CutPrefix(line, "func "); ok {
			name = strings.TrimPrefix(name, "(c *Collector) ")
			name = name[:strings.Index(name, "(")]
			line = strings.TrimSuffix(line, "\n") + " // want " + name + ":\"ownership summary\"\n"
		}
		lib.WriteString(line)
	}
	far := strings.NewReplacer("*Collector", "*lib.Collector", " Send", " lib.Send", " Read", " lib.Read", " Joined", " lib.Joined").Replace(uses)
	runFiles(t, map[string]string{
		"lib/lib.go":   "package lib\n" + lib.String(),
		"use/use.go":   "package use\n\nimport \"lib\"\n" + far,
		"near/near.go": "package near\n" + lib.String() + uses,
	}, "lib", "use", "near")
}

// filledLib are getters whose result a literal fills.
const filledLib = `
type View struct {
	Labels map[string]int
	N      int
}

func (v *View) SetLabels(m map[string]int) { v.Labels = m }

type labeled interface{ SetLabels(m map[string]int) }

func apply(l labeled, m map[string]int) { l.SetLabels(m) }

type Item struct{ N int }

type Config struct {
	mu     sync.Mutex
	Labels map[string]int
	Subs   map[string]*Config
	Items  []*Item
}

func New() *Config { return &Config{Labels: map[string]int{}, Subs: map[string]*Config{}} }

func (c *Config) Picked() *View {
	labels := func() map[string]int { if s := c.Subs["s"]; s != nil { return s.Labels }; return c.Labels }()
	return &View{Labels: labels}
}
func (c *Config) Safe() *View {
	var labels map[string]int
	func() { defer func() { _ = recover() }(); labels = c.Labels }()
	return &View{Labels: labels}
}
func (c *Config) Load() (*View, error) {
	var labels map[string]int
	if err := func() error { labels = c.Labels; return nil }(); err != nil { return nil, err }
	return &View{Labels: labels}, nil
}
func (c *Config) FirstSeq() *View {
	v := &View{}
	for k := range maps.Keys(c.Subs) { if k != "" { v.Labels = c.Subs[k].Labels; break } }
	return v
}
func (c *Config) fill(v *View)  { func() { v.Labels = c.Labels }() }
func (c *Config) Filled() *View { v := &View{}; c.fill(v); return v }
func (c *Config) Section() *View {
	v := &View{}
	func() { c.mu.Lock(); defer c.mu.Unlock(); v.Labels = c.Labels }()
	return v
}
func (c *Config) ByInterface() *View {
	v := &View{}
	func() { defer func() { _ = recover() }(); apply(v, c.Labels) }()
	return v
}
func (c *Config) Each() *View {
	v := &View{}
	for range slices.Values([]int{1}) { apply(v, c.Labels) }
	return v
}
func Lab(m map[string]int) map[string]int { v := &View{}; func() { apply(v, m) }(); return v.Labels }

func (c *Config) Count() *View  { v := &View{}; func() { c.mu.Lock(); defer c.mu.Unlock(); v.N = len(c.Labels) }(); return v }
func (c *Config) Cloned() *View { v := &View{}; func() { apply(v, maps.Clone(c.Labels)) }(); return v }
func (c *Config) At(i int) *Item {
	var it *Item
	func() { c.mu.Lock(); defer c.mu.Unlock(); it = c.Items[i] }()
	return it
}
func (c *Config) Take() *Item {
	var it *Item
	func() { c.mu.Lock(); defer c.mu.Unlock(); it = c.Items[0]; c.Items = c.Items[1:] }()
	return it
}
`

const filledImports = "import (\n\t\"maps\"\n\t\"slices\"\n\t\"sync\"\n)\n\nvar (\n\t_ = maps.Keys[map[int]int]\n\t_ = slices.Sort[[]int]\n\t_ sync.Mutex\n)\n"

// runFilled analyses uses beside filledLib, and in a package that imports it. L is the package of the library.
func runFilled(t *testing.T, uses string) {
	t.Helper()
	runFiles(t, map[string]string{
		"lib/lib.go":   "package lib\n\n" + filledImports + filledLib,
		"use/use.go":   "package use\n\nimport (\n\t\"lib\"\n\t\"sync\"\n)\n\nvar _ sync.Mutex\n" + strings.ReplaceAll(uses, "L.", "lib."),
		"near/near.go": "package near\n\n" + filledImports + unfacted.Replace(filledLib+strings.ReplaceAll(uses, "L.", "")),
	}, "use", "near")
}

// unfacted makes the functions of filledLib unexported, whose facts are not what is asked.
var unfacted = func() *strings.Replacer {
	var pairs []string
	for _, f := range []string{"SetLabels", "New", "Picked", "Safe", "Load", "FirstSeq", "Filled", "Section", "ByInterface", "Each", "Lab", "Count", "Cloned", "At", "Take"} {
		pairs = append(pairs, f+"(", strings.ToLower(f[:1])+f[1:]+"(")
	}
	return strings.NewReplacer(pairs...)
}()

// TestFilledResultRunTwice: a function that is run on two goroutines writes to what a getter returns, and a literal in
// the getter filled that with memory all calls share.
func TestFilledResultRunTwice(t *testing.T) {
	uses := `
func twice(f func()) { var wg sync.WaitGroup; wg.Go(f); wg.Go(f); wg.Wait() } // want "SAFE003"
func once(f func())  { var wg sync.WaitGroup; wg.Go(f); wg.Wait() }
`
	for i, c := range []struct{ body, want string }{
		{`v := c.Picked(); v.Labels["a"] = 1`, "SAFE004"},
		{`v := c.Safe(); v.Labels["a"] = 1`, "SAFE004"},
		{`v, _ := c.Load(); v.Labels["a"] = 1`, "SAFE004"},
		{`v := c.FirstSeq(); v.Labels["a"] = 1`, "SAFE004"},
		{`v := c.Filled(); v.Labels["a"] = 1`, "SAFE004"},
		{`c.Section().Labels["a"] = 1`, "SAFE004"},
		{`for range 3 { c.Section().Labels["a"]++ }`, "SAFE004"},
		{`c.ByInterface().Labels["a"] = 1`, "SAFE004"},
		{`c.Each().Labels["a"] = 1`, "SAFE004"},
		{`clear(c.Section().Labels)`, "SAFE004"},

		{`v := c.Section(); _ = v.Labels["a"]`, ""},
		{`v := c.Section(); n := 0; for range v.Labels { n++ }; _ = n`, ""},
		{`v := c.Section(); w := &L.View{N: len(v.Labels)}; w.N++`, ""},
		{`v := c.Count(); v.N++`, ""},
		{`mu.Lock(); defer mu.Unlock(); c.Section().Labels["a"] = 1`, ""},
		{`v := c.Section(); mu.Lock(); v.Labels["a"] = 1; mu.Unlock()`, ""},
		{`it := c.Take(); it.N++`, ""},
		{`it := c.At(<-next); it.N++`, ""},
	} {
		want := ""
		if c.want != "" {
			want = fmt.Sprintf(" // want %q", c.want)
		}
		uses += fmt.Sprintf("func f%d() { c := L.New(); var mu sync.Mutex; next := make(chan int, 2); _, _ = &mu, next; twice(func() { %s }) }%s\n", i, c.body, want)
	}
	uses += "func single() { c := L.New(); once(func() { c.Section().Labels[\"a\"] = 1 }) }\n"
	runFilled(t, uses)
}

// TestFilledByInterfaceMethod: a literal that is called in place fills the result by a method of an interface, in a
// helper. A goroutine or a handler that has the result has the memory it was filled with.
func TestFilledByInterfaceMethod(t *testing.T) {
	runFilled(t, `
func use(v *L.View) { v.Labels["x"]++ }

func inLiteral() { c := L.New(); v := c.ByInterface(); go use(v); c.Labels["a"] = 1 } // want "SAFE003"
func inRange()   { c := L.New(); v := c.Each(); go use(v); c.Labels["a"] = 1 } // want "SAFE003"
func ofMap()     { m := map[string]int{}; v := L.Lab(m); go func() { v["a"]++ }(); m["a"] = 1 } // want "SAFE003"
func inOrder()   { c := L.New(); c.Labels["a"] = 1; v := c.ByInterface(); go use(v) }
`)
}

// TestFilledByInterfaceMethodInHandler is TestFilledByInterfaceMethod for handlers.
func TestFilledByInterfaceMethodInHandler(t *testing.T) {
	runFiles(t, map[string]string{"lib/lib.go": "package lib\n\n" + filledImports + filledLib, "use/use.go": `package use

import (
	"lib"
	"net/http"
)

type server struct{ cfg *lib.Config }

func (s *server) a(w http.ResponseWriter, r *http.Request) { v := s.cfg.ByInterface(); v.Labels["a"] = 1 } // want "SAFE008"
func (s *server) b(w http.ResponseWriter, r *http.Request) { v := s.cfg.Each(); v.Labels["a"] = 1 } // want "SAFE008"
func (s *server) c(w http.ResponseWriter, r *http.Request) { v := s.cfg.Count(); v.N++ }

func register() {
	http.HandleFunc("/a", (&server{cfg: lib.New()}).a)
	http.HandleFunc("/b", (&server{cfg: lib.New()}).b)
	http.HandleFunc("/c", (&server{cfg: lib.New()}).c)
}
`}, "use")
}

// TestCopiedByInterfaceMethod: a method that copies the elements of what it is given joins nothing, in a literal too.
func TestCopiedByInterfaceMethod(t *testing.T) {
	runFiles(t, map[string]string{"a/a.go": `package a

import (
	"io"
	"strings"
)

type sink struct{ b []byte }

func (s *sink) emit(p []byte) { s.b = append(s.b, p...) }
func (s *sink) keep(p []byte) { s.b = p }

type emitter interface{ emit(p []byte) }
type keeper interface{ keep(p []byte) }

func write(w io.Writer, p []byte)  { _, _ = w.Write(p) }
func emit(e emitter, p []byte)     { e.emit(p) }
func keep(k keeper, p []byte)      { k.keep(p) }

func builder(out chan []byte) string { var sb strings.Builder; p := []byte("a"); func() { write(&sb, p) }(); out <- p; return sb.String() }
func emitted(out chan []byte) []byte { s, p := &sink{}, []byte("a"); func() { emit(s, p) }(); out <- p; return s.b }
func kept(out chan []byte) []byte    { s, p := &sink{}, []byte("a"); func() { keep(s, p) }(); out <- p; return s.b } // want "SAFE003"
`}, "a")
}

// TestWaitAroundStartsMore: a Wait around the literal that starts a callback does not wait for a goroutine that the callback
// starts. All functions with a report were run with the race detector.
func TestWaitAroundStartsMore(t *testing.T) {
	runFiles(t, map[string]string{"a/a.go": `package a

import (
	"slices"
	"sync"
	"time"
)

type T struct{ n int }

func start(f func()) { go f() }

func goes() {
	t := &T{}
	var wg sync.WaitGroup
	func() { wg.Go(func() { go func() { t.n = 1 }() }) }()
	wg.Wait()
	t.n = 2 // want "SAFE003"
}

func timer() {
	t := &T{}
	var wg sync.WaitGroup
	func() { wg.Go(func() { time.AfterFunc(0, func() { t.n = 1 }) }) }()
	wg.Wait()
	t.n = 2 // want "SAFE003"
}

func otherGroup() {
	t := &T{}
	var wg, other sync.WaitGroup
	func() { wg.Go(func() { other.Go(func() { t.n = 1 }) }) }()
	wg.Wait()
	t.n = 2 // want "SAFE003"
}

func helper() {
	t := &T{}
	var wg sync.WaitGroup
	func() { wg.Go(func() { start(func() { t.n = 1 }) }) }()
	wg.Wait()
	t.n = 2 // want "SAFE003"
}

func sent(fs chan func()) {
	t := &T{}
	var wg sync.WaitGroup
	func() { wg.Go(func() { fs <- func() { t.n = 1 } }) }()
	wg.Wait()
	t.n = 2 // want "SAFE003"
}

func inDefer() {
	t := &T{}
	var wg sync.WaitGroup
	func() { wg.Go(func() { defer func() { time.AfterFunc(0, func() { t.n = 1 }) }() }) }() // want "SAFE002"
	wg.Wait()
	t.n = 2 // want "SAFE003"
}

func inLoop(xs []int) {
	t := &T{}
	var wg sync.WaitGroup
	for x := range slices.Values(xs) {
		wg.Go(func() { go func() { t.n = x }() }) // want "SAFE003"
	}
	wg.Wait()
	t.n = 2 // want "SAFE003"
}

func plain() {
	t := &T{}
	var wg sync.WaitGroup
	func() { wg.Go(func() { t.n = 1 }) }()
	wg.Wait()
	t.n = 2
}

func deferred() {
	t := &T{}
	var wg sync.WaitGroup
	func() { wg.Go(func() { defer func() { if recover() != nil { t.n = 1 } }() }) }()
	wg.Wait()
	t.n = 2
}
`}, "a")
}

// TestWaitAroundRangeBody: goroutines that the body of a range over a function starts are done after the Wait that
// follows the loop.
func TestWaitAroundRangeBody(t *testing.T) {
	const group = `package errgroup

import "context"

type Group struct{ err error }

func WithContext(ctx context.Context) (*Group, context.Context) { return &Group{}, ctx }
func (g *Group) Go(f func() error) { go f() }
func (g *Group) Wait() error       { return g.err }
`
	runFiles(t, map[string]string{"golang.org/x/sync/errgroup/errgroup.go": group, "a/a.go": `package a

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"

	"golang.org/x/sync/errgroup"
)

func all(xs []int) []int {
	out := make([]int, len(xs))
	var wg sync.WaitGroup
	for i, x := range slices.All(xs) {
		wg.Go(func() { out[i] = x }) // want "SAFE003"
	}
	wg.Wait()
	return out
}

func allMap(m map[string]int) map[string]int {
	out := map[string]int{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for k, x := range maps.All(m) {
		wg.Go(func() { mu.Lock(); defer mu.Unlock(); out[k] = x }) // want "SAFE003"
	}
	wg.Wait()
	return out
}

func split(s string) (int, error) {
	total := map[string]int{}
	var mu sync.Mutex
	var g errgroup.Group
	for l := range strings.SplitSeq(s, ",") {
		g.Go(func() error { mu.Lock(); defer mu.Unlock(); total[l]++; return nil }) // want "SAFE003"
	}
	if err := g.Wait(); err != nil {
		return 0, err
	}
	return len(total), nil
}

func withContext(ctx context.Context, s string) (int, error) {
	total := map[string]int{}
	var mu sync.Mutex
	g, _ := errgroup.WithContext(ctx)
	for l := range strings.SplitSeq(s, ",") {
		g.Go(func() error { mu.Lock(); defer mu.Unlock(); total[l]++; return nil }) // want "SAFE003"
	}
	if err := g.Wait(); err != nil {
		return 0, err
	}
	return len(total), nil
}

func nested(xs [][]int) []int {
	out := make([]int, len(xs))
	var wg sync.WaitGroup
	for i, x := range slices.All(xs) {
		for _, y := range slices.All(x) {
			wg.Go(func() { out[i] = y }) // want "SAFE003"
		}
	}
	wg.Wait()
	return out
}

func literal(x int) *int {
	p := new(int)
	var wg sync.WaitGroup
	func() { wg.Go(func() { *p = x }) }()
	wg.Wait()
	return p
}

func early(xs []int) int {
	out := make([]int, len(xs))
	var wg sync.WaitGroup
	for i, x := range slices.All(xs) {
		wg.Go(func() { out[i] = x }) // want "SAFE003"
	}
	n := out[0] // want "SAFE003"
	wg.Wait()
	return n
}

func otherGroup(xs []int) []int {
	out := make([]int, len(xs))
	var wg, other sync.WaitGroup
	for i, x := range slices.All(xs) {
		wg.Go(func() { out[i] = x }) // want "SAFE003"
	}
	other.Wait()
	return out // want "SAFE003"
}

func ofTheRound(xs []int) []int {
	out := make([]int, len(xs))
	var wg sync.WaitGroup
	for i, x := range slices.All(xs) {
		var wg sync.WaitGroup
		wg.Go(func() { out[i] = x }) // want "SAFE003"
	}
	wg.Wait()
	return out // want "SAFE003"
}

func miscounted(xs []int) []int {
	out := make([]int, len(xs))
	var wg sync.WaitGroup
	for i, x := range slices.All(xs) {
		wg.Add(1)
		wg.Go(func() { out[i] = x }) // want "SAFE003"
		wg.Done()
		wg.Done()
	}
	wg.Wait()
	return out // want "SAFE003"
}

func groupReplaced(ctx context.Context, xs []int) []int {
	out := make([]int, len(xs))
	g, _ := errgroup.WithContext(ctx)
	for i, x := range slices.All(xs) {
		g.Go(func() error { out[i] = x; return nil }) // want "SAFE003"
	}
	g = new(errgroup.Group)
	_ = g.Wait()
	return out // want "SAFE003"
}
`}, "a")
}
