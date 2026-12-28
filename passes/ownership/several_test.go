package ownership_test

import (
	"fmt"
	"strings"
	"testing"
)

// forOne marks a case that does not race and is reported: the list has one element, or none, and is not plainly small at
// the call. What writes the same memory for each element of a list only waits for a second one, so a list counts as several
// unless it is itself, or as what a local variable is set to, on the list in several.go.
const forOne = "SAFE004"

// TestFilledResultSeveral has functions that write what a getter returns, on as many goroutines as a count or a length
// says. A count is taken to be two or more only if it is on the list in several.go, a list unless it is. Those with
// "SAFE004" race, as do those marked missed, and the others do not: go test -race says so of each.
func TestFilledResultSeveral(t *testing.T) {
	const lib = `package lib

import (
	"runtime"
	"slices"
	"sync"
)

type Opts struct{ N int; Names []string }

func EachOf[T any](xs []T, f func(T))         { var wg sync.WaitGroup; for _, x := range xs { wg.Go(func() { f(x) }) }; wg.Wait() }
func EachIn[S ~[]E, E any](xs S, f func(E))   { var wg sync.WaitGroup; for _, x := range xs { wg.Go(func() { f(x) }) }; wg.Wait() }
func EachName(f func(string), names ...string) { EachOf(names, f) }
func EachKey(m map[string]int, f func(string, int)) { var wg sync.WaitGroup; for k, n := range m { wg.Go(func() { f(k, n) }) }; wg.Wait() }
func EachRune(s string, f func(rune))         { var wg sync.WaitGroup; for _, r := range s { wg.Go(func() { f(r) }) }; wg.Wait() }
func EachOpt(o Opts, f func(string))          { EachOf(o.Names, f) }
func Slots(c chan int, f func(int))           { Each(cap(c), f) }
func Words() []string                         { return []string{"a", "b", "c"} }
func NumWorkers(n int) int                    { if n <= 0 { return 1 }; return n }

func First(xs []string, f func(string))       { EachOf(xs[:1], f) }
func Rest(xs []string, f func(string))        { EachOf(xs[1:], f) }
func Last(xs []string, f func(string))        { Each(len(xs[len(xs)-1:]), func(i int) { f(xs[i]) }) }
func OneOf(x string, f func(string))          { EachOf([]string{x}, f) }
func OneName(x string, f func(string))        { EachName(f, x) }
func OneMade(f func(string))                  { EachOf(make([]string, 1), f) }
func OneAdded(x string, f func(string))       { var xs []string; xs = append(xs, x); EachOf(xs, f) }
func OneKey(k string, f func(string, int))    { EachKey(map[string]int{k: 1}, f) }
func NoWords(f func(string))                  { EachOf(nil, f) }
func Workers(n int, f func(int))              { Each(NumWorkers(n), f) }
func Default(n int, f func(int))              { if n == 0 { n = 1 }; Each(n, f) }
func Sorted(xs []string, f func(string))      { EachOf(slices.Sorted(slices.Values(xs)), f) }
func Two(xs []string, f func(string))         { EachOf(xs[:2], f) }
func Names(xs []string, f func(int))          { Each(len(xs), f) }
func TwoMade(f func(string))                  { EachOf(make([]string, 2), f) }
func PerCPU(f func(int))                      { Each(max(2, runtime.NumCPU()), f) }

type Runner struct{ n int }

func NewRunner(n int) *Runner { return &Runner{n} }
func (r *Runner) Size() int   { return r.n }
`
	const decls = `
type conf struct{ n int; names []string }

var one = []string{"a"}
var two = []string{"a", "b"}
var oneConf = conf{names: []string{"a"}}

func (c conf) workers() int                { if c.n > 0 { return c.n }; return 1 }
func (c *conf) each(f func(string))        { lib.EachOf(c.names, f) }
func (c *conf) load()                      { c.names = lib.Words() }
func num() int                             { return 1 }
func many() int                            { return 4 }
func numErr() (int, error)                 { return 1, nil }
func single() []string                     { return []string{"a"} }
func double() []string                     { return []string{"a", "b"} }
func loadNames() ([]string, error)         { if len(two) == 0 { return nil, errors.New("none") }; return two, nil }
func process(xs []string) { s := lib.New(); lib.EachOf(xs, X) } // want "SAFE004"
func rest(xs []string) []string            { return xs[1:] }
func fill(m map[string]int)                { for i, x := range two { m[x] = i } }
`
	// I is a function of a number, X one of a string and K one of a key and a number.
	names := strings.NewReplacer(
		"I)", `func(i int) { s.View().Labels["a"] = i })`,
		"X)", `func(x string) { s.View().Labels["a"] = len(x) })`,
		"X,", `func(x string) { s.View().Labels["a"] = len(x) },`,
		"K)", `func(k string, n int) { s.View().Labels["a"] += n + len(k) })`,
	)
	var uses strings.Builder
	for i, c := range []struct{ body, want string }{
		// Lists that are written there.
		{`lib.EachName(X)`, ""},
		{`lib.EachName(X, "a")`, ""},
		{`lib.EachName(X, []string{"a"}...)`, ""},
		{`lib.EachOf(nil, X)`, ""},
		{`var xs []string; lib.EachOf(xs, X)`, ""},
		{`xs := []string{"a"}; lib.EachOf(xs, X)`, ""},
		{`xs := []string{"a"}; lib.EachIn(xs, X)`, ""},
		{`xs := []string{"a"}; lib.Each(len(xs), func(i int) { s.View().Labels["a"] = len(xs[i]) })`, ""},
		{`xs := []string{"a"}; sizes := make([]int, len(xs)); lib.Each(len(sizes), func(i int) { sizes[i] = len(xs[i]); s.View().Labels["a"]++ })`, forOne},
		{`xs := []string{"a", "b"}; func() { xs = xs[1:] }(); lib.EachOf(xs, X)`, forOne},
		{`var xs []string; add := func() { xs = lib.Words() }; if len(two) > 2 { add() }; lib.EachOf(xs, X)`, forOne},
		{`arr := [1]string{"a"}; lib.EachOf(arr[:], X)`, ""},
		{`arr := [1]string{"a"}; lib.Each(len(arr), I)`, ""},
		{`lib.EachKey(map[string]int{"a": 1}, K)`, ""},
		{`m := map[string]int{"a": 1}; lib.EachKey(m, K)`, ""},
		{`m := map[string]int{}; m["a"] = 3; lib.EachKey(m, K)`, forOne},
		{`m := map[string]int{"a": 1}; lib.Each(len(m), func(i int) { s.View().Labels["a"] = m["a"] + i })`, ""},
		{`m := map[string]int{"a": 1, "b": 2}; delete(m, "a"); lib.EachKey(m, K)`, forOne},
		{`m := map[string]int{"a": 1, "b": 2}; drop := func() { delete(m, "a") }; drop(); lib.EachKey(m, K)`, forOne},
		{`k := two[0]; lib.EachKey(map[string]int{k: 1, two[0]: 2}, K)`, forOne},
		{`lib.EachRune("a", func(r rune) { s.View().Labels["a"] = int(r) })`, ""},
		{`lib.EachRune(string(rune(65+len(two))), func(r rune) { s.View().Labels["a"] = int(r) })`, forOne},
		{`lib.EachOf(one, X)`, forOne},
		{`lib.EachOf(oneConf.names, X)`, forOne},
		{`c := &conf{names: []string{"a"}}; lib.EachOf(c.names, X)`, forOne},
		{`c := conf{names: []string{"a"}}; c.each(X)`, forOne},
		{`c := conf{n: 4}; lib.EachOf(c.names, X)`, forOne},
		{`lib.EachOpt(lib.Opts{Names: []string{"a"}}, X)`, forOne},
		{`lib.EachName(X, "a", "b")`, "SAFE004"},
		{`xs := []string{"a", "b"}; lib.EachOf(xs, X)`, "SAFE004"},
		{`xs := []string{"a", "b"}; lib.EachIn(xs, X)`, "SAFE004"},
		{`xs := []string{"a", "b"}; lib.Each(len(xs), func(i int) { s.View().Labels["a"] = len(xs[i]) })`, "SAFE004"},
		{`arr := [2]string{"a", "b"}; lib.EachOf(arr[:], X)`, "SAFE004"},
		{`arr := [2]string{"a", "b"}; lib.Each(len(arr), I)`, "SAFE004"},
		{`lib.EachKey(map[string]int{"a": 1, "b": 2}, K)`, "SAFE004"},
		{`m := map[string]int{"a": 1, "b": 2}; lib.Each(len(m), func(i int) { s.View().Labels["a"] = m["a"] + i })`, "SAFE004"},
		{`lib.EachRune("ab", func(r rune) { s.View().Labels["a"] = int(r) })`, "SAFE004"},
		{`lib.EachOf(two, X)`, "SAFE004"},
		{`c := &conf{names: []string{"a", "b"}}; lib.EachOf(c.names, X)`, "SAFE004"},
		{`c := conf{names: []string{"a", "b"}}; c.each(X)`, "SAFE004"},
		{`c := &conf{}; c.load(); lib.EachOf(c.names, X)`, "SAFE004"},
		{`lib.EachOpt(lib.Opts{Names: []string{"a", "b"}}, X)`, "SAFE004"},

		// Parts of one, and what is made or put together.
		{`xs := lib.Words(); lib.EachOf(xs[:1], X)`, ""},
		{`xs := []string{"a", "b"}; lib.EachOf(xs[1:], X)`, forOne},
		{`xs := lib.Words(); lib.EachOf(xs[len(xs)-1:], X)`, ""},
		{`xs := lib.Words(); lib.EachOf(xs[1:2], X)`, ""},
		{`xs := lib.Words(); k := len(two) - 1; lib.EachOf(xs[k:k+1], X)`, ""},
		{`xs := lib.Words(); k := len(two); lib.EachOf(xs[k-1:k], X)`, ""},
		{`xs := lib.Words(); lib.EachOf(xs[len(xs)-1:len(xs)], X)`, ""},
		{`_ = s; xs := lib.Words(); for i := range xs { s := lib.New(); lib.Each(len(xs[i:i+1]), func(j int) { s.View().Labels["a"] = i + j }) }`, ""},
		{`xs := lib.Words(); lib.Each(len(xs[len(xs)-1:]), func(i int) { s.View().Labels["a"] = len(xs[i]) })`, ""},
		{`c := conf{names: lib.Words()}; lib.EachOf(c.names[len(c.names)-1:], X)`, ""},
		{`arr := [3]string{"a", "b", "c"}; lib.EachOf(arr[2:], X)`, ""},
		{`xs := make([]string, len(two), 4)[:1]; lib.EachOf(xs, X)`, ""},
		{`xs := []string{"a"}; if len(two) > 2 { xs = nil }; lib.EachOf(xs, X)`, ""},
		{`xs := []string{"a"}; if len(two) > 2 { xs = []string{"b"} }; lib.Each(len(xs), func(i int) { s.View().Labels["a"] = len(xs[i]) })`, ""},
		{`m := make(map[string]int); lib.EachKey(m, K)`, ""},
		{`xs := lib.Words(); k := 0; lib.EachOf(xs[k:k+2], X)`, "SAFE004"},
		{`xs := lib.Words(); k := len(two) - 2; lib.EachOf(xs[k:k+2], X)`, "SAFE004"},
		{`xs := lib.Words(); lib.EachOf(xs[len(xs)-2:], X)`, "SAFE004"},
		{`xs := lib.Words(); ys := []string{"a", "b"}; lib.EachOf(xs[len(ys)-1:], X)`, "SAFE004"},
		{`xs := lib.Words(); n := 1; more := func() { n = 3 }; k := n - 1; more(); lib.EachOf(xs[k:n], X)`, "SAFE004"},
		{`arr := [3]string{"a", "b", "c"}; lib.EachOf(arr[1:], X)`, "SAFE004"},
		{`xs := make([]string, 0, 4); for _, x := range two { xs = append(xs, x) }; lib.EachOf(xs, X)`, "SAFE004"},
		{`xs := []string{"a"}; add := func() { xs = append(xs, "b") }; add(); lib.EachOf(xs, X)`, "SAFE004"},
		{`xs := []string{"a"}; set := func(p *[]string) { *p = two }; set(&xs); lib.EachOf(xs, X)`, "SAFE004"},
		{`m := make(map[string]int); for i, x := range two { m[x] = i }; lib.EachKey(m, K)`, "SAFE004"},
		{`m := map[string]int{"a": 1}; m["b"] = 2; lib.EachKey(m, K)`, "SAFE004"},
		{`m := map[string]int{}; add := func(k string) { m[k] = 1 }; add("a"); add("b"); lib.EachKey(m, K)`, "SAFE004"},
		{`m := map[string]int{}; fill(m); lib.EachKey(m, K)`, "SAFE004"},
		{`m := map[string]int{}; maps.Copy(m, map[string]int{"a": 1, "b": 2}); lib.EachKey(m, K)`, "SAFE004"},
		{`xs := lib.Words(); lib.Each(len(xs[2:]), I)`, forOne},
		{`lib.EachOf(rest([]string{"a", "b"}), X)`, forOne},
		{`xs := make([]string, 1); lib.EachOf(xs, X)`, ""},
		{`xs := make([]string, 0, 4); lib.EachOf(xs, X)`, ""},
		{`xs := make([]int, 1); lib.Each(len(xs), func(i int) { xs[i] = i; s.View().Labels["a"] = i })`, ""},
		{`xs := make([]string, len(one)); lib.EachOf(xs, X)`, forOne},
		{`c := make(chan int, 1); lib.Each(cap(c), I)`, ""},
		{`c := make(chan int, 1); lib.Slots(c, I)`, ""},
		{`c := make(chan int, 4); c <- 1; lib.Each(len(c), I)`, forOne},
		{`var xs []string; xs = append(xs, "a"); lib.EachOf(xs, X)`, forOne},
		{`xs := []string{"a"}; if len(two) > 2 { xs = append(xs, "b") }; lib.EachOf(xs, X)`, forOne},
		{`xs := lib.Words(); lib.EachOf(append(xs[:0], "a"), X)`, forOne},
		{`lib.EachOf(slices.Clone([]string{"a"}), X)`, forOne},
		{`m := map[string]int{"a": 1}; lib.EachOf(slices.Sorted(maps.Keys(m)), X)`, forOne},
		{`xs := lib.Words(); lib.EachOf(xs[1:], X)`, "SAFE004"},
		{`var xs []string; xs = append(xs, "a", "b"); lib.EachOf(xs, X)`, "SAFE004"},
		{`xs := lib.Words(); lib.EachOf(xs[:2], X)`, "SAFE004"},
		{`xs := lib.Words(); lib.EachOf(xs[1:3], X)`, "SAFE004"},
		{`xs := lib.Words(); lib.EachOf(xs[:], X)`, "SAFE004"},
		{`xs := make([]string, 2); lib.EachOf(xs, X)`, "SAFE004"},
		{`xs := make([]string, 2*len(two)); lib.EachOf(xs, X)`, "SAFE004"},
		{`c := make(chan int, 2); lib.Each(cap(c), I)`, "SAFE004"},
		{`c := make(chan int, 2); lib.Slots(c, I)`, "SAFE004"},
		{`xs := []string{"a", "b"}; xs = append(xs, "c"); lib.EachOf(xs, X)`, "SAFE004"},
		{`lib.EachOf(slices.Clone(lib.Words()), X)`, "SAFE004"},
		{`m := map[string]int{"a": 1, "b": 2}; lib.EachOf(slices.Sorted(maps.Keys(m)), X)`, "SAFE004"},

		// Counts.
		{`lib.Each(conf{}.workers(), I)`, ""},
		{`lib.Each(num(), I)`, ""},
		{`n := num(); lib.Each(n, func(i int) { s.View().Labels["a"] = i + n })`, ""},
		{`n, _ := numErr(); lib.Each(n, I)`, ""},
		{`lib.Each(lib.NumWorkers(0), I)`, ""},
		{`r := lib.NewRunner(1); lib.Each(r.Size(), I)`, ""},
		{`lib.Each(max(1, num()), I)`, ""},
		{`lib.Each(len(two)-1, I)`, ""},
		{`lib.Each(len(two)/2, I)`, ""},
		{`n, _ := strconv.Atoi("1"); lib.Each(n, I)`, ""},
		{`n := runtime.NumCPU(); if len(two) == 2 { n = 1 }; lib.Each(n, I)`, ""},
		{`var n int; set := func() { n = 4 }; if len(two) > 2 { set() }; lib.Each(n, I)`, ""},
		{`lib.Each(many(), I)`, missed},
		{`lib.Each(conf{n: 4}.workers(), I)`, missed},
		{`lib.Each(lib.NumWorkers(4), I)`, missed},
		{`lib.Each(max(1, len(two)), I)`, missed},
		{`lib.Each(runtime.NumCPU(), I)`, "SAFE004"},
		{`lib.Each(runtime.GOMAXPROCS(0), I)`, "SAFE004"},
		{`lib.Each(min(4, runtime.NumCPU()), I)`, "SAFE004"},
		{`lib.Each(max(2, len(two)), I)`, "SAFE004"},
		{`lib.Each(2*runtime.NumCPU(), I)`, "SAFE004"},
		{`lib.Each(len(two)+1, I)`, "SAFE004"},
		{`lib.Each(len(lib.Words()), I)`, "SAFE004"},
		{`n := runtime.NumCPU(); if n > 8 { n = 8 }; lib.Each(n, I)`, "SAFE004"},
		{`n := len(two); lib.Each(n, func(i int) { s.View().Labels["a"] = i + n })`, "SAFE004"},

		// The length of what a call returns.
		{`lib.EachOf(single(), X)`, forOne},
		{`xss := [][]string{{"a"}, {"b"}}; lib.EachOf(xss[0], X)`, forOne},
		{`_ = s; for _, xs := range map[string][]string{"a": {"a"}} { s := lib.New(); lib.EachOf(xs, X) }`, forOne},
		{`xss := map[string][]string{"a": {"a"}}; lib.EachOf(xss["a"], X)`, forOne},
		{`_ = s; func(xs []string) { s := lib.New(); lib.EachOf(xs, X) }([]string{"a"})`, forOne},
		{`_ = s; run := func(xs []string) { s := lib.New(); lib.EachOf(xs, X) }; run([]string{"a"})`, forOne},
		{`_ = s; process([]string{"a"})`, ""},
		{`xss := [][]string{{"a", "b"}, {"b", "c"}}; lib.EachOf(xss[0], X)`, "SAFE004"},
		{`_ = s; func(xs []string) { s := lib.New(); lib.EachOf(xs, X) }([]string{"a", "b"})`, "SAFE004"},
		{`_ = s; process([]string{"a", "b"})`, ""}, // it is reported in process
		{`lib.EachOf(double(), X)`, "SAFE004"},
		{`lib.EachOf(lib.Words(), X)`, "SAFE004"},
		{`xs, err := loadNames(); if err != nil { return }; lib.EachOf(xs, X)`, "SAFE004"},
		{`lib.EachOf(strings.Split("a,b", ","), X)`, "SAFE004"},

		// In a helper that passes it on.
		{`lib.First(lib.Words(), X)`, ""},
		{`lib.Rest([]string{"a", "b"}, X)`, forOne},
		{`lib.Last(lib.Words(), X)`, ""},
		{`lib.OneOf("a", X)`, ""},
		{`lib.OneName("ab", X)`, ""},
		{`lib.OneMade(X)`, ""},
		{`lib.OneAdded("ab", X)`, ""},
		{`lib.OneKey("ab", K)`, ""},
		{`lib.NoWords(X)`, ""},
		{`lib.Workers(1, I)`, ""},
		{`lib.Default(0, I)`, ""},
		{`lib.Names([]string{"a"}, I)`, ""},
		{`lib.Sorted([]string{"a"}, X)`, ""},
		{`lib.Two(lib.Words(), X)`, "SAFE004"},
		{`lib.Names([]string{"a", "b"}, I)`, "SAFE004"},
		{`lib.TwoMade(X)`, "SAFE004"},
		{`lib.PerCPU(I)`, missed},
		{`lib.Sorted([]string{"a", "b"}, X)`, missed},
	} {
		if c.want != "" {
			c.want = fmt.Sprintf(" // want %q", c.want)
		}
		fmt.Fprintf(&uses, "func f%d() { s := lib.New(); %s }%s\n", i, names.Replace(c.body), c.want)
	}
	runFiles(t, map[string]string{
		"lib/lib.go":  filledRunLib,
		"lib/more.go": lib,
		"a/a.go":      "package a\n\nimport (\n\t\"errors\"\n\t\"lib\"\n\t\"maps\"\n\t\"runtime\"\n\t\"slices\"\n\t\"strconv\"\n\t\"strings\"\n)\n" + names.Replace(decls) + uses.String(),
	}, "a")
}

// TestFilledResultQueues: lists of lists that are cut, grown or swapped while their elements are given to a helper. A walk
// that went from a list to what it was made of did not come to an end here. Those with SAFE004 race; go test -race says so
// of each. The other reports are for the closures themselves, and were there before.
func TestFilledResultQueues(t *testing.T) {
	const more = `package lib

import "sync"

func EachOf[T any](xs []T, f func(T)) { var wg sync.WaitGroup; for _, x := range xs { wg.Go(func() { f(x) }) }; wg.Wait() }
func Words() []string                 { return []string{"a", "b", "c"} }
`
	const queues = `package a

import (
	"lib"
	"sync"
)

func batches() [][]*lib.Item { return [][]*lib.Item{lib.Items(), lib.Items()} }

func f1() {
	s, queue := lib.New(), batches()
	next := func() []*lib.Item { return queue[0] }
	for len(queue) > 0 {
		lib.EachOf(queue[0], func(it *lib.Item) { s.View().Labels["n"] = it.ID }) // want "SAFE003" "SAFE004"
		queue = queue[1:]
	}
	_ = next
}

type conf struct{ names []string; n int }

func f2() {
	s := lib.New()
	cur, old := conf{names: []string{"a", "b"}}, conf{names: []string{"c", "d"}}
	for range 2 {
		lib.EachOf(cur.names, func(x string) { s.View().Labels["n"] = len(x) }) // want "SAFE003" "SAFE004"
		cur, old = old, cur
	}
}

type node struct{ next *node; names []string }

func f3() {
	s := lib.New()
	groups := map[string][]string{"a": {"x", "y"}}
	add := func() { groups["b"] = append(groups["b"], "z") }
	add()
	for _, g := range groups {
		lib.EachOf(g, func(x string) { s.View().Labels["n"] = len(x) }) // want "SAFE003" "SAFE004"
	}
	n := &node{names: []string{"a", "b"}}
	n.next = &node{names: n.names}
	for ; n != nil; n = n.next {
		lib.EachOf(n.names, func(x string) { s.View().Labels["n"] = len(x) }) // want "SAFE003" "SAFE004"
	}
}
func rec(n int) []string { if n == 0 { return []string{"a", "b"} }; return rec(n - 1) }
func f3rec()             { s := lib.New(); lib.EachOf(rec(2), func(x string) { s.View().Labels["n"] = len(x) }) } // want "SAFE004"
func down(xs []string, n int) {
	if n == 0 { return }
	s := lib.New()
	lib.EachOf(xs, func(x string) { s.View().Labels["n"] = len(x) }) // want "SAFE004"
	down(xs, n-1)
}
func f3down() { down(lib.Words(), 2) }

func f4() {
	s := lib.New()
	queue := [][]string{{"a", "b"}, {"c", "d"}}
	left := func() int { return len(queue) }
	for left() > 0 {
		lib.EachOf(queue[0], func(x string) { s.View().Labels["n"] = len(x) }) // want "SAFE003" "SAFE004"
		queue = queue[1:]
	}
}

func f5() {
	var mu sync.Mutex
	sum, queue := 0, batches()
	left := func() int { return len(queue) }
	for left() > 0 {
		lib.EachOf(queue[0], func(it *lib.Item) { mu.Lock(); defer mu.Unlock(); sum += it.N }) // want "SAFE003"
		queue = queue[1:]
	}
}

func f6() {
	s := lib.New()
	var cur, old conf
	cur.names = []string{"a", "b"}
	old.names = []string{"a", "b"}
	show := func() int { return len(cur.names) + len(old.names) }
	for range 2 {
		lib.EachOf(cur.names, func(x string) { s.View().Labels["n"] = len(x) }) // want "SAFE003" "SAFE004"
		cur, old = old, cur
	}
	show()
}

func f7() {
	s := lib.New()
	var cur, old conf
	cur.names = []string{"a", "b"}
	old.names = []string{"a", "b"}
	p := &old
	for range 2 {
		tmp := cur
		cur = old
		old = tmp
		p.n++
		lib.EachOf(cur.names, func(x string) { s.View().Labels["n"] = len(x) }) // want "SAFE003" "SAFE004"
	}
}

func drain(queue [][]string, out func(string)) {
	pop := func() []string { b := queue[0]; queue = queue[1:]; return b }
	pop()
	lib.EachOf(queue[0], out)                       // want "SAFE002"
	lib.EachOf(queue[0], func(x string) { out(x) }) // want "SAFE002" "SAFE003"
}
func f8() { drain([][]string{{"a"}, {"a", "b"}}, func(string) {}) }

func grow(queue [][]string, out func(string)) {
	push := func(b []string) { queue = append(queue, b) }
	push(nil)
	for _, b := range queue { lib.EachOf(b, func(x string) { out(x) }) } // want "SAFE002" "SAFE003"
}
func grow2(out func(string)) {
	var cur [][]string
	push := func(b []string) { cur = append(cur, b); if len(cur) > 3 { cur = cur[:0] } }
	push(nil)
	for _, b := range cur { lib.EachOf(b, func(x string) { out(x) }) } // want "SAFE002" "SAFE003"
}
func f9() { grow([][]string{{"a", "b"}}, func(string) {}); grow2(func(string) {}) }

func eachOf(xs []string, f func(string)) {
	var wg sync.WaitGroup
	for _, x := range xs {
		wg.Go(func() { f(x) }) // want "SAFE002" "SAFE003"
	}
	wg.Wait()
}
func drain2(queue [][]string, handle func(string)) {
	next := func() { queue = queue[1:] }
	for len(queue) > 0 {
		eachOf(queue[0], handle) // want "SAFE003"
		next()
	}
}
func f10() { drain2([][]string{{"a", "b"}, {"c"}}, func(string) {}) }

func number(queue [][]*lib.Item) {
	for len(queue) > 0 {
		lib.Each(len(queue[0]), func(i int) { queue[0][i].N++ }) // want "SAFE002"
		queue = queue[1:] // want "SAFE003"
	}
}
func f11() { number(batches()) }

func f12() {
	queue := batches()
	for len(queue) > 0 {
		lib.Each(len(queue[0]), func(i int) { queue[0][i].N++ })
		queue = queue[1:] // want "SAFE003"
	}
}
`
	runFiles(t, map[string]string{"lib/lib.go": filledRunLib, "lib/more.go": more, "a/a.go": queues}, "a")
}

// TestFilledResultOddHelpers: helpers whose loop counts in a type that has no whole numbers, or is a type parameter, that
// set function variables from each other, or that start a function by a method value. Each of them made the check panic, or
// not come to an end. Int is one that did so before.
func TestFilledResultOddHelpers(t *testing.T) {
	const helpers = `package lib

import (
	"sync"
	"time"
)

type num interface{ ~int | ~float64 }

func EachOf[T any](xs []T, f func(T)) { var wg sync.WaitGroup; for _, x := range xs { wg.Go(func() { f(x) }) }; wg.Wait() }

func Integrate(f func(float64) float64, end, step float64) float64 { sum := 0.0; for x := 0.5; x < end; x += step { sum += f(x) * step }; return sum }
func Half(f func(float64))                        { for x := 0.0; x < 2.5; x += 0.5 { go f(x) } }
func Ones(n float64, f func(float64))             { for x := 0.5; x < n; x++ { go f(x) } }
func Strings(end string, f func(string))          { for s := ""; s != end; s += "a" { f(s) } }
func Strings2(f func(string))                     { for s := "a"; s < "b"; s += "a" { go f(s) } }
func Complex(n complex128, f func(complex128))    { for x := 1i; x != n; x += 1 { go f(x) } }
func Big(f func(uint64))                          { for i := uint64(1 << 63); i < 1<<63+4; i++ { go f(i) } }
func FromBig(n uint64, f func(uint64))            { for i := uint64(1 << 63); i < n; i++ { go f(i) } }
func Wait(d time.Duration, f func(time.Duration)) { for t := time.Second; t < d; t += time.Second { go f(t) } }

func Sum[T num](n T, f func(T) T) T          { var s T; for i := T(0); i < n; i++ { s += f(i) }; return s }
func Table[T num](from, to, by T, f func(T)) { for x := from; x <= to; x += by { f(x) } }
func Int[T ~int | ~int64](n T, f func(T))    { for i := T(0); i < n; i++ { go f(i) } }
func Num[T num](n T, f func(T))              { for i := T(0); i < n; i++ { go f(i) } }
func One[T num](n T, f func(T))              { for i := T(1); i <= n; i += 1 { go f(i) } }
func Const[T num](f func(T))                 { for i := T(0); i < 10; i++ { go f(i) } }
func Capt[T ~int](n T, f func(T))            { var wg sync.WaitGroup; for i := T(0); i < n; i++ { wg.Go(func() { f(i) }) }; wg.Wait() }
func Array[A ~[4]int](a A, f func(int))      { EachOf(a[:], f) }
func Rest[A ~[4]int](a A, f func(int))       { EachOf(a[1:], f) }

func Self(h func(int)) { var g func(int); r := func() { g(1) }; g = g; if h == nil { g(2); r() }; go h(1) }
func Swap(h func(int)) { var a, b func(int); r := func() { a(1); b(1) }; a, b = b, a; if h == nil { a(2); r() }; go h(1) }

func Value(n int, f func()) { var wg sync.WaitGroup; g := wg.Go; for range n { g(f) }; wg.Wait() }
func Expr(n int, f func())  { var wg sync.WaitGroup; for range n { (*sync.WaitGroup).Go(&wg, f) }; wg.Wait() }
`
	var uses strings.Builder
	for i, c := range []struct{ body, want string }{
		{`lib.Integrate(func(x float64) float64 { WRITE; return x }, 4, 1)`, ""},
		{`lib.Half(func(x float64) { WRITE })`, missed},
		{`lib.Ones(4, func(x float64) { WRITE })`, missed},
		{`lib.Strings("aaa", func(x string) { WRITE })`, ""},
		{`lib.Strings2(func(x string) { WRITE })`, missed},
		{`lib.Complex(4i, func(x complex128) { WRITE })`, missed},
		{`lib.Big(func(x uint64) { WRITE })`, missed},
		{`lib.FromBig(4, func(x uint64) { WRITE })`, ""},
		{`lib.Wait(4*time.Second, func(x time.Duration) { WRITE })`, missed},
		{`lib.Sum(4, func(x int) int { WRITE; return x })`, ""},
		{`lib.Table(0, 4, 1, func(x int) { WRITE })`, ""},
		{`lib.Int(4, func(x int) { WRITE })`, missed},
		{`lib.Num(3.5, func(x float64) { WRITE })`, missed},
		{`lib.One(4, func(x int) { WRITE })`, missed},
		{`lib.Const(func(x int) { WRITE })`, missed},
		{`lib.Capt(4, func(x int) { WRITE })`, missed},
		{`lib.Array([4]int{}, func(x int) { WRITE })`, "SAFE004"},
		{`lib.Rest([4]int{}, func(x int) { WRITE })`, "SAFE004"},
		{`lib.Self(func(x int) { WRITE })`, ""},
		{`lib.Swap(func(x int) { WRITE })`, ""},
		{`lib.Value(4, func() { x := 1; WRITE })`, missed},
		{`lib.Expr(4, func() { x := 1; WRITE })`, "SAFE004"},
	} {
		if c.want != "" {
			c.want = fmt.Sprintf(" // want %q", c.want)
		}
		fmt.Fprintf(&uses, "func f%d() { s := lib.New(); %s }%s\n", i, strings.ReplaceAll(c.body, "WRITE", `fmt.Println(x); s.View().Labels["a"]++`), c.want)
	}
	runFiles(t, map[string]string{
		"lib/lib.go":  filledRunLib,
		"lib/more.go": helpers,
		"a/a.go":      "package a\n\nimport (\n\t\"fmt\"\n\t\"lib\"\n\t\"time\"\n)\n" + uses.String(),
	}, "a")
}
