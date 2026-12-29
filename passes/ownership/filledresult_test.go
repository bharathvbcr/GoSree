package ownership_test

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
)

const filledPartsLib = `
type Item struct {
	N    int
	busy atomic.Bool
}

type Options struct {
	Name    string
	Retries int
	Labels  map[string]string
	Extra   map[string]string
	Tags    []string
	Items   []*Item
	Next    *Options
}

type Server struct {
	mu     sync.Mutex
	name   string
	labels map[string]string
	tags   []string
	items  []*Item
	next   atomic.Int64
}

func NewServer() *Server { return &Server{labels: map[string]string{}, tags: []string{"b", "a"}, items: []*Item{{}, {}, {}, {}}} }

func (s *Server) Options() *Options {
	o := &Options{Retries: 3, Extra: map[string]string{}}
	func() { s.mu.Lock(); defer s.mu.Unlock(); o.Name, o.Labels, o.Tags = s.name, s.labels, s.tags }()
	return o
}
func (s *Server) Try() (*Options, error) {
	o := &Options{}
	err := func() error { s.mu.Lock(); defer s.mu.Unlock(); o.Labels = s.labels; return nil }()
	return o, err
}
func (s *Server) Value() Options {
	var o Options
	func() { s.mu.Lock(); defer s.mu.Unlock(); o = Options{Name: s.name, Labels: s.labels} }()
	return o
}
func (s *Server) Copy() *Options {
	o := &Options{}
	func() { s.mu.Lock(); defer s.mu.Unlock(); o.Labels = s.labels }()
	o.Labels = CloneMap(o.Labels)
	return o
}
func (s *Server) CopyOfOther() *Options { o := s.Options(); o.Labels = CloneMap(o.Labels); return o }
func (s *Server) CopyDeferred() (o *Options) {
	o = &Options{}
	defer func() { o.Labels = CloneMap(o.Labels) }()
	func() { o.Labels = s.labels }()
	return o
}
func (s *Server) ItemCopies() *Options {
	o := &Options{}
	func() { o.Items = append(o.Items, s.items[0]) }()
	for i, it := range o.Items { o.Items[i] = &Item{N: it.N} }
	return o
}
func (s *Server) First() *Options { o := &Options{}; func() { o.Items = append(o.Items, s.items[0]) }(); return o }
func (s *Server) Seq() func(func(*Item) bool) {
	return func(yield func(*Item) bool) { for _, it := range s.items { if !yield(it) { return } } }
}
func (s *Server) All() *Options   { o := &Options{}; for it := range s.Seq() { o.Items = append(o.Items, it) }; return o }
func (s *Server) At(i int) *Item  { var it *Item; func() { s.mu.Lock(); defer s.mu.Unlock(); it = s.items[i] }(); return it }
func (s *Server) Robin() *Item    { var it *Item; func() { it = s.items[s.next.Add(1)-1] }(); return it }
func (s *Server) Claim() *Item {
	var it *Item
	func() { for _, x := range s.items { if x.busy.CompareAndSwap(false, true) { it = x; return } } }()
	return it
}

func CloneMap(m map[string]string) map[string]string { o := map[string]string{}; for k, v := range m { o[k] = v }; return o }
func Own(o *Options)  { o.Labels = CloneMap(o.Labels) }
func More(it *Item)   { it.N++ }
func Bump(o *Options) { o.Retries++ }

func Run(n int, f func())       { var wg sync.WaitGroup; for range n { wg.Go(f) }; wg.Wait() }
func RunVia(n int, f func())    { Run(n, f) }
func Each(n int, f func(i int)) { var wg sync.WaitGroup; for i := range n { wg.Go(func() { f(i) }) }; wg.Wait() }
func RunLocked(n int, f func()) { var wg sync.WaitGroup; var mu sync.Mutex; for range n { wg.Go(func() { mu.Lock(); defer mu.Unlock(); f() }) }; wg.Wait() }
func RunInTurn(n int, f func()) { for range n { var wg sync.WaitGroup; wg.Go(f); wg.Wait() } }
`

// TestFilledResultPartsRunTwice: of what a getter returns, only the memory that a literal in it put there is shared by
// the goroutines that call it. The struct around it, and what is put in the place of that memory, each has for itself.
// All cases with and without a report were run with the race detector.
func TestFilledResultPartsRunTwice(t *testing.T) {
	var uses strings.Builder
	n := 0
	add := func(run, body, want string) {
		if want != "" {
			want = fmt.Sprintf(" // want %q", want)
		}
		fmt.Fprintf(&uses, "func f%d() { s := L.NewServer(); L.%s { %s }) }%s\n", n, run, body, want)
		n++
	}
	for _, c := range []struct{ body, want string }{
		// The struct is new.
		{`o := s.Options(); o.Retries = 5; _ = o.Labels["a"]`, ""},
		{`o := s.Options(); if o.Name == "" { o.Name = "worker" }`, ""},
		{`o, err := s.Try(); if err != nil { return }; o.Retries = 5`, ""},
		{`o := s.Value(); o.Retries = 5; _ = o.Labels["a"]`, ""},
		{`o := s.Options(); L.Bump(o)`, ""},
		{`o := s.Options(); o.Extra["a"] = "b"`, ""},
		{`o := s.Options(); o.Next = &L.Options{}; o.Next.Retries = 1`, ""},
		{`o, _ := s.Try(); o.Tags = append(o.Tags, "a")`, ""},
		{`o := s.First(); o.Items = append(o.Items, nil)`, ""},
		// So is what was put in the field before the write.
		{`o := s.Options(); o.Labels = map[string]string{"a": "b"}; o.Labels["b"] = "c"`, ""},
		{`o := s.Options(); L.Own(o); o.Labels["b"] = "c"`, ""},
		{`o := s.Options(); if o.Labels != nil { o.Labels = L.CloneMap(o.Labels) } else { o.Labels = map[string]string{} }; o.Labels["b"] = "c"`, ""},
		{`o := s.Options(); func() { o.Labels = map[string]string{} }(); o.Labels["b"] = "c"`, ""},
		{`o := s.Options(); h := struct{ o *L.Options }{o}; h.o.Labels = map[string]string{}; o.Labels["b"] = "c"`, ""},
		{`o := s.Value(); o.Labels = map[string]string{}; o.Labels["b"] = "c"`, ""},
		{`o := *s.Options(); o.Labels = map[string]string{}; o.Labels["b"] = "c"`, ""},
		{`o := s.First(); o.Items[0] = &L.Item{}; o.Items[0].N++`, ""},
		// So is a copy of what is there.
		{`it := *s.At(0); it.N++`, ""},
		{`it := *s.At(0); func() { it.N++ }()`, ""},
		{`it := *s.At(0); L.More(&it)`, ""},
		// The getter does that itself.
		{`o := s.Copy(); o.Labels["b"] = "c"`, ""},
		{`o := s.CopyOfOther(); o.Labels["b"] = "c"`, ""},
		{`o := s.CopyDeferred(); o.Labels["b"] = "c"`, ""},
		{`o := s.ItemCopies(); o.Items[0].N++`, ""},
		// Each gets another item.
		{`s.Robin().N++`, ""},
		{`s.Claim().N++`, ""},

		{`o := s.Options(); o.Labels["a"] = "b"`, "SAFE004"},
		{`o := s.Options(); o.Retries = 5; o.Extra = nil; o.Labels["a"] = "b"`, "SAFE004"},
		{`o, _ := s.Try(); o.Labels["a"] = "b"`, "SAFE004"},
		{`o := s.Value(); o.Labels["a"] = "b"`, "SAFE004"},
		{`o := *s.Options(); o.Labels["a"] = "b"`, "SAFE004"},
		{`o := s.Options(); if o.Labels == nil { o.Labels = map[string]string{} }; o.Labels["a"] = "b"`, "SAFE004"},
		{`o := s.Options(); o.Labels["a"] = "b"; o.Labels = map[string]string{}`, "SAFE004"},
		{`o := s.Options(); l := o.Labels; o.Labels = nil; l["a"] = "b"`, "SAFE004"},
		{`o := s.Options(); if len(o.Labels) > 9 { o.Labels = map[string]string{} }; o.Labels["a"] = "b"`, "SAFE004"},
		{`o := s.Options(); func() { o.Labels["a"] = "b" }()`, "SAFE004"},
		{`o := s.Options(); for i := range o.Tags { o.Tags[i] = "a" }`, "SAFE004"},
		{`s.First().Items[0].N++`, "SAFE004"},
		{`s.All().Items[0].N++`, "SAFE004"},
		{`s.At(0).N++`, "SAFE004"},
		{`o := *s.First(); o.Items[0].N++`, "SAFE004"},
	} {
		add("Run(4, func()", c.body, c.want)
	}
	const racy = `s.Options().Labels["a"] = "b"`
	add("RunVia(4, func()", racy, "SAFE004")
	add("RunLocked(4, func()", racy, "")
	add("RunInTurn(4, func()", racy, "")
	add("Each(4, func(i int)", `s.At(i).N++`, "")
	add("Each(2, func(i int)", `o := s.Options(); o.Tags[i] = "a"`, "")

	imports := "import (\n\t\"sync\"\n\t\"sync/atomic\"\n)\n"
	near := filledPartsLib + strings.ReplaceAll(uses.String(), "L.", "")
	for _, m := range regexp.MustCompile(`(?m)^func (?:\([^)]*\) )?([A-Z]\w*)`).FindAllStringSubmatch(filledPartsLib, -1) {
		near = regexp.MustCompile(`\b`+m[1]+`\(`).ReplaceAllString(near, "x"+m[1]+"(")
	}
	// The runners are reported for their own parameter, which is not what is asked here.
	near = regexp.MustCompile(`(?m)^(func xRun\(.*|func xRunInTurn\(.*)$`).ReplaceAllString(near, "$1 // want \"SAFE003\"")
	near = regexp.MustCompile(`(?m)^(func xEach\(.*|func xRunLocked\(.*)$`).ReplaceAllString(near, "$1 // want \"SAFE002\" \"SAFE003\"")
	runFiles(t, map[string]string{
		"lib/lib.go":   "package lib\n\n" + imports + filledPartsLib,
		"use/use.go":   "package use\n\nimport \"lib\"\n\n" + strings.ReplaceAll(uses.String(), "L.", "lib."),
		"near/near.go": "package near\n\n" + imports + near,
	}, "use", "near")
}

const filledRunLib = `package lib

import "sync"

type Item struct{ ID, N int }

type View struct {
	Labels map[string]int
	Tags   []string
	Items  []*Item
}

type S struct {
	mu     sync.Mutex
	labels map[string]int
	tags   []string
	items  []*Item
}

func New() *S { return &S{labels: map[string]int{}, tags: make([]string, 8), items: Items()} }
func Items() []*Item { return []*Item{{ID: 0}, {ID: 1}, {ID: 2}, {ID: 3}} }

func (s *S) View() *View {
	v := &View{}
	func() { s.mu.Lock(); defer s.mu.Unlock(); v.Labels, v.Tags, v.Items = s.labels, s.tags, s.items }()
	return v
}
func (s *S) For(it *Item) *Item {
	var mine *Item
	func() { s.mu.Lock(); defer s.mu.Unlock(); mine = s.items[it.ID] }()
	return mine
}

func Run(n int, f func())     { var wg sync.WaitGroup; for range n { wg.Go(f) }; wg.Wait() }
func Go(n int, f func())      { for range n { go f() } }
func RunVia(n int, f func())  { Run(n, f) }
func Each(n int, f func(int)) { var wg sync.WaitGroup; for i := range n { wg.Go(func() { f(i) }) }; wg.Wait() }
func ForItems(xs []*Item, f func(*Item)) { var wg sync.WaitGroup; for _, x := range xs { wg.Go(func() { f(x) }) }; wg.Wait() }

type Serial struct {
	mu sync.Mutex
	wg sync.WaitGroup
}

func (e *Serial) Go(f func())           { e.wg.Go(func() { e.mu.Lock(); defer e.mu.Unlock(); f() }) }
func (e *Serial) Times(n int, f func()) { for range n { e.Go(f) }; e.wg.Wait() }

func startWait(f func())        { done := make(chan bool); go func() { f(); close(done) }(); <-done }
func StartWait(n int, f func()) { for range n { startWait(f) } }
func Once(n int, f func())      { var o sync.Once; var wg sync.WaitGroup; for range n { wg.Go(func() { o.Do(f) }) }; wg.Wait() }
func guard(mu *sync.Mutex, f func()) { mu.Lock(); defer mu.Unlock(); f() }
func Guarded(n int, f func())   { var mu sync.Mutex; var wg sync.WaitGroup; for range n { wg.Go(func() { guard(&mu, f) }) }; wg.Wait() }
`

// TestFilledResultRunTwiceApart: a function that uses its parameter may take its own part of what the getter returns, and
// a helper may run it one at a time by another function. Only what is seen to run at the same time, and to write the same,
// is reported. All cases were run with the race detector.
func TestFilledResultRunTwiceApart(t *testing.T) {
	runFiles(t, map[string]string{"lib/lib.go": filledRunLib, "a/a.go": `package a

import "lib"

func item() { s := lib.New(); lib.ForItems(lib.Items(), func(it *lib.Item) { s.For(it).N++ }) }
func shard() { s := lib.New(); lib.Each(4, func(w int) { for i, it := range s.View().Items { if i%4 == w { it.N++ } } }) }
func chunk() { s := lib.New(); lib.Each(4, func(w int) { p := s.View().Tags[w*2 : w*2+2]; for i := range p { p[i] = "x" } }) }
func first() { s := lib.New(); lib.Each(4, func(w int) { v := s.View(); if w == 0 { v.Labels["a"] = 1 } }) }
func inner() { s := lib.New(); lib.Each(4, func(w int) { v := s.View(); func() { if w == 0 { v.Labels["a"] = 1 } }() }) }
func find()  { s := lib.New(); lib.ForItems(lib.Items(), func(x *lib.Item) { for _, it := range s.View().Items { if it.ID == x.ID { it.N++ } } }) }

func serial()    { s := lib.New(); e := &lib.Serial{}; e.Times(4, func() { s.View().Labels["a"] = 1 }) }
func startWait() { s := lib.New(); lib.StartWait(4, func() { s.View().Labels["a"] = 1 }) }
func once()      { s := lib.New(); lib.Once(4, func() { s.View().Labels["a"] = 1 }) }
func guarded()   { s := lib.New(); lib.Guarded(4, func() { s.View().Labels["a"] = 1 }) }

func same()     { s := lib.New(); lib.Run(4, func() { s.View().Labels["a"] = 1 }) } // want "SAFE004"
func started()  { s := lib.New(); lib.Go(4, func() { s.View().Labels["a"] = 1 }) } // want "SAFE004"
func via()      { s := lib.New(); lib.RunVia(4, func() { s.View().Labels["a"] = 1 }) } // want "SAFE004"
func unused()   { s := lib.New(); lib.Each(4, func(int) { s.View().Labels["a"] = 1 }) } // want "SAFE004"
`}, "a")
}

// filledRunMore are more functions of the package of filledRunLib, that run a function with other arguments.
const filledRunMore = `package lib

type Job struct {
	ID   int
	Name string
	Out  []int
}

func (s *S) First() *Item { var it *Item; func() { it = s.items[0] }(); return it }

func ForEach[T any](xs []T, f func(int, T)) { var wg sync.WaitGroup; for i, x := range xs { wg.Go(func() { f(i, x) }) }; wg.Wait() }
func Errs(n int, f func(i int) error) error { errs := make([]error, n); var wg sync.WaitGroup; for i := range n { wg.Go(func() { errs[i] = f(i) }) }; wg.Wait(); return errs[0] }
func Jobs() []Job { return []Job{{ID: 0}, {ID: 1}, {ID: 2}, {ID: 3}} }
func Ks() []func() int { var o []func() int; for i := range 4 { o = append(o, func() int { return i }) }; return o }
`

// What a case of the tables below is expected to give when that is not what the race detector says.
const (
	missed   = ""        // it races, and is not reported: a test that may tell the goroutines apart decides the write
	asBefore = "SAFE004" // it does not race, and is reported: the function starts the closure itself
)

// TestFilledResultParameterPicks: a function that several goroutines run with other arguments writes what a getter
// returns. It is reported unless its parameter may select which part is written, or whether it is. All cases were run with
// the race detector: those with a report race, and those without do not, but for the last two and those marked missed.
func TestFilledResultParameterPicks(t *testing.T) {
	const helpers = `
var keys = []int{3, 2, 1, 0}

type key struct{ id int }
type holder struct{ k *key }

func (k *key) set(i int)    { k.id = i }
func (h *holder) set(i int) { h.k.id = i }
func hold(k *key) *holder   { return &holder{k} }
func pick(i int) int        { if i > 2 { return 3 }; return i }
func put(m map[string]int, i int)         { m["id"] = i }
func find(v *lib.View, id int) *lib.Item  { for _, it := range v.Items { if it.ID == id { return it } }; return nil }
func bump(v *lib.View, x *lib.Item)       { v.Items[x.ID].N++ }
func bumpAll(l []*lib.Item, x *lib.Item)  { for _, it := range l { if it.ID == x.ID { it.N++ } } }
func own(v *lib.View, i int)              { if i != 0 { v.Labels = map[string]int{} } }
func fill(v *lib.View, i int)             { v.Labels["a"] = i }
func fillMap(m map[string]int, i int)     { m["a"] = i }
func fillIf(v *lib.View, on bool)         { if !on { return }; v.Labels["a"] = 1 }
func fillDeep(v *lib.View, i, n int)      { if n == 0 { fillIf(v, i == 1); return }; fillDeep(v, i, n-1) }
func two(a, b *lib.View, on bool)         { if on { b = a }; b.Labels["a"] = 1 }
func note(v *lib.View, i int)             { println(len(v.Tags), i) }
type rec struct { id int; name string }
type recs struct { v *lib.View; at *lib.Item }
type w struct { v *lib.View; id int }
type doer interface{ do() }
type cursor struct{ n int }

func (r *rec) grow() { r.name += "x" }
func (r *rec) load(j lib.Job) { r.id = j.ID }
func load(r *rec, j lib.Job) { r.load(j) }
func newRec(j lib.Job) *rec { r := &rec{}; r.load(j); return r }
func (r *rec) of(v *lib.View) []*lib.Item { return v.Items[r.id : r.id+1] }
func (r *recs) pick(i int) { r.at = r.v.Items[i] }
func (x *w) nop() {}
func (x *w) do() { x.v.Items[x.id].N++ }
func (c *cursor) next() { c.n++ }
func next(k *int) int { *k++; return *k - 1 }
func swap(l []*lib.Item, i int) { l[0], l[i] = l[i], l[0] }
func match(it *lib.Item, j lib.Job) bool { return it.ID == j.ID }
func check(j lib.Job) error { if j.ID < 0 { return errors.New("neg") }; return nil }
func fillN(v *lib.View, name string, n int) { v.Labels[name] = n }
func fillOuter(v *lib.View, name string, n int) { fillN(v, name, n+1) }
func fillJob(v *lib.View, j lib.Job) { v.Labels[j.Name] = j.ID }
func fillJobPtr(v *lib.View, j *lib.Job) { v.Labels[j.Name] = j.ID }
`
	var uses strings.Builder
	for i, c := range []struct{ run, body, want string }{
		{`Each(4, func(i int)`, `s.View().Labels["a"] = i`, "SAFE004"},
		{`Each(4, func(i int)`, `s.View().Labels[strconv.Itoa(i)] = 1`, "SAFE004"},
		{`Each(4, func(i int)`, `s.View().Tags[0] = strconv.Itoa(i)`, "SAFE004"},
		{`Each(4, func(i int)`, `println(i); s.View().Labels["a"]++`, "SAFE004"},
		{`Each(4, func(i int)`, `fmt.Println("w", i); s.View().Labels["a"]++`, "SAFE004"},
		{`Each(4, func(i int)`, `v := s.View(); fmt.Println(v.Tags, i); v.Labels["a"]++`, "SAFE004"},
		{`Each(4, func(i int)`, `n := fmt.Sprint("w", i); s.View().Labels[n]++`, "SAFE004"},
		{`Each(4, func(i int)`, `j := i * 2; v := s.View(); v.Labels["a"] = j`, "SAFE004"},
		{`Each(4, func(i int)`, `if i < 0 { panic("i") }; s.View().Labels["a"] = 1`, missed},
		{`Each(4, func(i int)`, `if i == 3 { println("last") }; s.View().Labels["a"] = 1`, "SAFE004"},
		{`Each(4, func(i int)`, `n := 1; if i == 3 { n = 2 }; s.View().Labels["a"] = n`, "SAFE004"},
		{`Each(4, func(i int)`, `s.View().Labels["a"] = 1; if i == 3 { return }; println("x")`, "SAFE004"},
		{`Each(4, func(i int)`, `for _, it := range s.View().Items { it.N = i }`, "SAFE004"},
		{`Each(4, func(i int)`, `for _, it := range s.View().Items { it.N++; if it.ID == i { break } }`, missed},
		{`Each(4, func(i int)`, `for j := range 4 { if j == i { continue }; println(j) }; s.View().Labels["a"] = 1`, "SAFE004"},
		{`Each(4, func(i int)`, `fill(s.View(), i)`, "SAFE004"},
		{`Each(4, func(i int)`, `v := s.View(); fillMap(v.Labels, i)`, "SAFE004"},
		{`Each(4, func(i int)`, `v := s.View(); note(v, i); v.Labels["a"] = 1`, "SAFE004"},
		{`Each(4, func(i int)`, `func() { s.View().Labels["a"] = i }()`, "SAFE004"},
		{`Each(4, func(i int)`, `k := func() int { return i }(); s.View().Labels["a"] = k`, "SAFE004"},
		{`Each(4, func(i int)`, `v := s.View(); v.Labels["b"] = i; v.Tags[0] = "x"`, "SAFE004"},
		{`Each(4, func(i int)`, `var sb strings.Builder; fmt.Fprintf(&sb, "%d", i); s.View().Labels[sb.String()] = 1`, "SAFE004"},
		{`Each(4, func(i int)`, `clear(s.View().Labels); _ = i`, "SAFE004"},
		{`Each(4, func(i int)`, `delete(s.View().Labels, strconv.Itoa(i))`, "SAFE004"},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `s.First().N = x.ID`, "SAFE004"},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `x.N++; s.View().Labels["a"]++`, "SAFE004"},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `for _, it := range s.View().Items { it.N += x.N }`, "SAFE004"},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `s.View().Labels[j.Name] = j.ID`, "SAFE004"},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `v := s.View(); v.Labels["a"] += i; v.Tags[0] = j.Name`, "SAFE004"},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `r := rec{id: j.ID, name: j.Name}; s.View().Labels[r.name] = r.id`, "SAFE004"},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `r := &rec{id: j.ID}; r.grow(); s.View().Labels["a"] = r.id`, "SAFE004"},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `l := []int{}; for range i { l = append(l, i) }; s.View().Labels["a"] = len(l)`, "SAFE004"},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `if err := check(j); err != nil { fmt.Println(err) }; s.View().Labels["a"]++`, "SAFE004"},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `defer fmt.Println("done", j.ID); s.View().Labels["a"]++`, "SAFE004"},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `defer func() { fmt.Println("done", j.ID) }(); s.View().Labels["a"]++`, "SAFE004"},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `for _, t := range s.View().Tags { if t == j.Name { println("x") } }; s.View().Tags[0] = "a"`, "SAFE004"},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `start := time.Now(); s.View().Labels["a"]++; fmt.Println(j.ID, time.Since(start))`, "SAFE004"},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `for k := range s.View().Labels { println(k, j.ID) }; clear(s.View().Labels)`, "SAFE004"},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `v := s.View(); for k := range v.Tags { v.Tags[k] = j.Name }`, "SAFE004"},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `total := 0; for _, o := range j.Out { total += o }; s.View().Labels["sum"] += total`, "SAFE004"},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `name := strings.TrimSpace(j.Name); if name == "" { name = "none" }; s.View().Labels[name]++`, "SAFE004"},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `name, ok := strings.CutPrefix(j.Name, "a"); if !ok { name = "b" }; s.View().Labels[name]++`, "SAFE004"},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `switch i { case 0: println("a"); case 1: println("b"); default: println("c") }; s.View().Labels["a"]++`, "SAFE004"},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `x := max(i, 3); s.View().Labels["a"] = x`, "SAFE004"},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `fillN(s.View(), j.Name, i)`, "SAFE004"},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `fillOuter(s.View(), j.Name, i)`, "SAFE004"},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `fillJob(s.View(), j)`, "SAFE004"},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `fillJobPtr(s.View(), &j)`, "SAFE004"},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `(&w{v: s.View(), id: i}).nop(); s.View().Labels["a"]++`, "SAFE004"},
		{`Errs(4, func(i int) error`, `s.View().Labels["a"] = i; return nil`, "SAFE004"},
		{`Errs(4, func(i int) error`, `if err := check(lib.Job{ID: i}); err != nil { return err }; s.View().Labels["a"] = i; return nil`, missed},

		{`ForItems(lib.Items(), func(x *lib.Item)`, `s.For(x).N++`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `s.View().Items[x.ID].N++`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `for _, it := range s.View().Items { if it.ID != x.ID { continue }; it.N++ }`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `find(s.View(), x.ID).N++`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `bump(s.View(), x)`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `bumpAll(s.View().Items, x)`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `y := *x; s.For(&y).N++`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `k := key{id: x.ID}; s.View().Items[k.id].N++`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `k := &key{}; k.set(x.ID); s.View().Items[k.id].N++`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `k := &key{}; p := &k.id; *p = x.ID; s.View().Items[k.id].N++`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `k := &key{}; h := &holder{k}; h.k.id = x.ID; s.View().Items[k.id].N++`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `k := &key{}; h := hold(k); h.k.id = x.ID; s.View().Items[k.id].N++`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `k := &key{}; h := hold(k); h.set(x.ID); s.View().Items[k.id].N++`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `m := map[string]int{"id": x.ID}; s.View().Items[m["id"]].N++`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `m := map[string]int{}; put(m, x.ID); s.View().Items[m["id"]].N++`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `m := map[int]bool{x.ID: true}; for _, it := range s.View().Items { if m[it.ID] { it.N++ } }`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `m := map[int]bool{x.ID: true}; for k := range m { s.View().Items[k].N++ }`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `l := []int{x.ID}; for _, k := range l { s.View().Items[k].N++ }`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `l := make([]int, 1); copy(l, []int{x.ID}); s.View().Items[l[0]].N++`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `var l []int; l = append(l, x.ID); s.View().Items[l[0]].N++`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `n := 0; for range x.ID { n++ }; s.View().Items[n].N++`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `n := 0; for n < 3 { if n == x.ID { break }; n++ }; s.View().Items[n].N++`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `n := 0; func() { if x.ID == 1 { n = 1; return }; if x.ID == 2 { n = 2 } else if x.ID == 3 { n = 3 } }(); s.View().Items[n].N++`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `n := func() int { if x.ID == 1 { return 1 }; if x.ID == 2 { return 2 }; if x.ID == 3 { return 3 }; return 0 }(); s.View().Items[n].N++`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `n := pick(x.ID); s.View().Items[n].N++`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `n, _ := strconv.Atoi(strconv.Itoa(x.ID)); s.View().Items[n].N++`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `var n int; fmt.Sscan(strconv.Itoa(x.ID), &n); s.View().Items[n].N++`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `var sb strings.Builder; fmt.Fprint(&sb, x.ID); if sb.String() == "1" { s.View().Labels["a"]++ }`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `var a any = x.ID; if n, ok := a.(int); ok { s.View().Items[n].N++ }`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `for _, it := range s.View().Items[x.ID:x.ID+1] { it.N++ }`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `if x.ID != 0 { return }; s.View().Labels["a"] = 1`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `v := s.View(); if x.ID != 0 { v.Labels = map[string]int{} }; v.Labels["a"] = 1`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `v := s.View(); own(v, x.ID); v.Labels["a"] = 1`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `v := s.View(); if x.ID != 0 { v = &lib.View{Labels: map[string]int{}} }; v.Labels["a"] = 1`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `v := s.View(); w := &v.Labels; if x.ID != 0 { *w = map[string]int{} }; v.Labels["a"] = 1`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `v := s.View(); v.Tags = nil; v.Items = v.Items[x.ID:]; v.Items[0].N++`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `switch x.ID { case 2: s.View().Labels["a"]++ }`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `ok := x.ID == 1 && len(s.View().Items) > 0; if ok { s.View().Labels["a"]++ }`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `for k := range slices.Values([]int{x.ID}) { s.View().Items[k].N++ }`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `for k := range slices.Values([]int{0, 1, 2, 3}) { if k != x.ID { continue }; s.View().Items[k].N++ }`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `for k := range slices.Values([]int{0}) { if x.ID != k { break }; s.View().Items[k].N++ }`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `n := 0; set := func() { n = x.ID }; set(); s.View().Items[n].N++`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `fillIf(s.View(), x.ID == 1)`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `fillDeep(s.View(), x.ID, 2)`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `two(s.View(), &lib.View{Labels: map[string]int{}}, x.ID == 1)`, ""},
		{`ForItems(lib.Items(), func(x *lib.Item)`, `k := keys[x.ID]; s.View().Items[k].N++`, ""},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `s.View().Items[j.ID].N++`, ""},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `for _, it := range s.View().Items { if match(it, j) { it.N++ } }`, ""},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `r := &rec{}; r.load(j); s.View().Items[r.id].N++`, ""},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `var r rec; load(&r, j); s.View().Items[r.id].N++`, ""},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `r := newRec(j); s.View().Items[r.id].N++`, ""},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `r := newRec(j); for _, it := range r.of(s.View()) { it.N++ }`, ""},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `v := s.View(); r := &recs{v: v}; r.pick(i); r.at.N++`, ""},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `v := s.View(); slot := &v.Items[i]; (*slot).N++`, ""},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `v := s.View(); var at *lib.Item; for k, it := range v.Items { if k == i { at = it } }; at.N++`, ""},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `v := s.View(); v.Items = slices.Clone(v.Items); v.Items[0], v.Items[i] = v.Items[i], v.Items[0]; v.Items[0].N++`, ""},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `v := s.View(); its := slices.Clone(v.Items); swap(its, i); its[0].N++`, ""},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `c := cursor{}; for c.n < i { c.next() }; s.View().Items[c.n].N++`, ""},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `c := cursor{}; for { if c.n == i { break }; c.next() }; s.View().Items[c.n].N++`, ""},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `k := 0; for { x := next(&k); if x == i { s.View().Items[x].N++; return } }`, ""},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `k, x := 0, 0; for { x = next(&k); if x == i { break } }; s.View().Items[x].N++`, ""},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `a := [4]bool{}; a[i] = true; for k, it := range s.View().Items { if a[k] { it.N++ } }`, ""},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `a := make([]bool, 4); b := a[:]; b[i] = true; for k, it := range s.View().Items { if a[k] { it.N++ } }`, ""},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `n := 0; p := &n; if i > 0 { *p = i }; s.View().Items[n].N++`, ""},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `n := 0; for range i { n = n + 1 }; func() { s.View().Items[n].N++ }()`, ""},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `mask := 1 << i; for k, it := range s.View().Items { if mask&(1<<k) != 0 { it.N++ } }`, ""},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `if i > 0 { goto end }; s.View().Labels["a"]++; end: println("x")`, ""},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `own := i == 0; func() { if !own { return }; s.View().Labels["a"]++ }()`, ""},
		{`ForEach(lib.Ks(), func(_ int, f func() int)`, `s.View().Items[f()].N++`, ""},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `defer func() { if i == 0 { s.View().Labels["a"]++ } }()`, ""},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `(&w{v: s.View(), id: i}).do()`, ""},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `var x doer = &w{v: s.View(), id: i}; x.do()`, ""},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `v := s.View(); v.Labels = map[string]int{}; fillN(v, j.Name, i)`, ""},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `v := s.View(); if len(v.Items) > i { v.Items[i].N = i }`, ""},
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `lo, hi := i, i+1; for _, it := range s.View().Items[lo:hi] { it.N++ }`, ""},
		{`Errs(4, func(i int) error`, `if i > 0 { return nil }; s.View().Labels["a"] = i; return nil`, ""},
		{`Errs(4, func(i int) error`, `if err := check(lib.Job{ID: i - 1}); err == nil { return err }; s.View().Labels["a"] = i; return nil`, ""},

		// These race, and are not reported: the body of a range over a function is taken to end the loop, and a branch to select.
		{`ForEach(lib.Jobs(), func(i int, j lib.Job)`, `for k := range slices.Values([]int{0, 1}) { s.View().Items[k].N = i }`, ""},
		{`Errs(4, func(i int) error`, `if i > 9 { return errors.New("x") }; s.View().Labels["a"] = i; return nil`, ""},
	} {
		if c.want != "" {
			c.want = fmt.Sprintf(" // want %q", c.want)
		}
		fmt.Fprintf(&uses, "func f%d() { s := lib.New(); lib.%s { %s }) }%s\n", i, c.run, c.body, c.want)
	}
	runFiles(t, map[string]string{
		"lib/lib.go":  filledRunLib,
		"lib/more.go": strings.Replace(filledRunMore, "package lib\n", "package lib\n\nimport \"sync\"\n", 1),
		"a/a.go":      "package a\n\nimport (\n\t\"errors\"\n\t\"fmt\"\n\t\"lib\"\n\t\"slices\"\n\t\"strconv\"\n\t\"strings\"\n\t\"time\"\n)\n" + helpers + uses.String(),
	}, "a")
}

// TestFilledResultRunByHelper: the function is given to a helper for each goroutine. One that only calls or starts it is
// followed, in the same package and in another one. One that locks, waits or uses a sync.Once around the call is not, nor
// one that asks anything before it: an argument, an error, a state, whether the function is nil. All cases were run with the
// race detector.
func TestFilledResultRunByHelper(t *testing.T) {
	const helpers = `package lib

import (
	"context"
	"errors"
	"log"
	"os"
	"sync"
)

func Recovered(f func())    { defer func() { if r := recover(); r != nil { log.Println(r) } }(); f() }
func Nested(f func())       { Recovered(f) }
func InLiteral(f func())    { func() { defer func() { _ = recover() }(); f() }() }
func Retry(n int, f func()) { for range n { f() } }
func When(on bool, f func()) { if on { f() } }
func Unless(i int, f func()) { if i != 0 { return }; f() }
func WhenVia(i int, f func()) { on := i == 0; When(on, f) }
func NotNil(f func())       { if f != nil { f() } }
func Start(f func())        { go f() }
func StartVia(f func())     { Start(f) }
func StartSafe(f func())    { go func() { defer func() { _ = recover() }(); f() }() }
func StartWhen(on bool, f func()) { if on { go f() } }
func StartIn(wg *sync.WaitGroup, f func()) { wg.Go(f) }
func StartAdd(wg *sync.WaitGroup, f func()) { wg.Add(1); go func() { defer wg.Done(); f() }() }
func StartLog(wg *sync.WaitGroup, f func()) { wg.Add(1); go func() { defer wg.Done(); defer func() { if r := recover(); r != nil { log.Println(r) } }(); f() }() }
func StartGiven(wg *sync.WaitGroup, f func()) { wg.Go(func() { Recovered(f) }) }
func StartGo(f func())      { go Recovered(f) }
func StartAt(wg *sync.WaitGroup, i int, f func()) { wg.Go(func() { When(i == 0, f) }) }
func StartGuard(wg *sync.WaitGroup, mu *sync.Mutex, f func()) { wg.Add(1); go func() { defer wg.Done(); Guard(mu, f) }() }
func Alive(ctx context.Context, f func()) { if ctx.Err() != nil { return }; f() }
func NoErr(err error, f func()) { if err != nil { return }; f() }
func First(i int) error     { if i > 0 { return errors.New("no") }; return nil }
func Checked(i int, f func()) error { if err := First(i); err != nil { return err }; f(); return nil }
func Rec(n int, f func())   { if n == 0 { return }; go f(); Rec(n-1, f) }

type Runner struct{ n int }

func (r *Runner) Run(f func()) { r.n++; f() }

type Phase struct{ begun bool }

func (p *Phase) Start(f func()) { if p.begun { return }; p.begun = true; go f() }
func (p *Phase) Next(f func())  { if !p.begun { go f() } }

var debug = len(os.Getenv("X")) > 100

func IfDebug(f func()) { if debug { f() } }

func Guard(mu *sync.Mutex, f func())     { mu.Lock(); defer mu.Unlock(); f() }
func DeepGuard(mu *sync.Mutex, f func()) { Guard(mu, func() { f() }) }
func OnceDo(o *sync.Once, f func())      { o.Do(f) }
func Then(f func(), d chan bool)         { f(); d <- true }
func StartSem(sem chan bool, f func())   { sem <- true; go func() { defer func() { <-sem }(); f() }() }
func StartJoin(wg *sync.WaitGroup, f func()) { wg.Go(f); wg.Wait() }
`
	var near, far, uses strings.Builder
	far.WriteString("package far\n\nimport (\n\t\"context\"\n\t\"lib\"\n\t\"sync\"\n)\n\n")
	for i, c := range []struct{ start, want string }{
		{`wg.Go(func() { L.Recovered(f) })`, "SAFE004"},
		{`wg.Go(func() { L.Nested(f) })`, "SAFE004"},
		{`wg.Go(func() { L.InLiteral(f) })`, "SAFE004"},
		{`wg.Go(func() { L.Retry(3, f) })`, missed},
		{`wg.Go(func() { L.Retry(n, f) })`, missed},
		{`wg.Go(func() { L.When(true, f) })`, missed},
		{`wg.Go(func() { L.NotNil(f) })`, missed},
		{`wg.Go(func() { (&L.Runner{}).Run(f) })`, missed},
		{`L.Start(f)`, "SAFE004"},
		{`L.StartVia(f)`, "SAFE004"},
		{`L.StartSafe(f)`, "SAFE004"},
		{`L.StartWhen(true, f)`, missed},
		{`L.StartIn(&wg, f)`, "SAFE004"},
		{`if i == 0 { L.Rec(4, f) }`, missed},
		{`L.StartAdd(&wg, f)`, "SAFE004"},
		{`L.StartLog(&wg, f)`, "SAFE004"},
		{`L.StartGiven(&wg, f)`, "SAFE004"},
		{`L.StartGo(f)`, "SAFE004"},
		{`go L.Recovered(f)`, "SAFE004"},
		{`L.StartAt(&wg, 0, f)`, missed},
		{`wg.Go(func() { L.When(n > 1, f) })`, missed},
		{`wg.Go(func() { L.Alive(context.Background(), f) })`, missed},
		{`wg.Go(func() { L.NoErr(nil, f) })`, missed},

		{`wg.Go(func() { L.Retry(i/3, f) })`, ""},
		{`wg.Go(func() { L.When(i == 0, f) })`, ""},
		{`wg.Go(func() { L.Unless(i, f) })`, ""},
		{`wg.Go(func() { L.WhenVia(i, f) })`, ""},
		{`L.StartWhen(i == 0, f)`, ""},
		{`wg.Go(func() { L.Guard(&mu, f) })`, ""},
		{`wg.Go(func() { L.DeepGuard(&mu, f) })`, ""},
		{`wg.Go(func() { L.OnceDo(&o, f) })`, ""},
		{`wg.Go(func() { o.Do(f) })`, ""},
		{`d := make(chan bool); go L.Then(f, d); <-d`, ""},
		{`d := make(chan bool); go func() { L.Then(f, d) }(); <-d`, ""},
		{`L.StartSem(sem, f)`, ""},
		{`L.StartJoin(&wg, f)`, ""},
		{`L.StartAt(&wg, i, f)`, ""},
		{`L.StartGuard(&wg, &mu, f)`, ""},
		{`wg.Go(func() { L.When(i*n == 0, f) })`, ""},
		{`wg.Go(func() { L.NoErr(L.First(i), f) })`, ""},
		{`wg.Go(func() { _ = L.Checked(i, f) })`, ""},
		{`ph.Start(f)`, ""},
		{`ph.Next(f); ph.Start(func() {})`, ""},
		{`wg.Go(func() { L.IfDebug(f) })`, ""},
	} {
		if c.want != "" {
			c.want = fmt.Sprintf(" // want %q", c.want)
		}
		run := fmt.Sprintf("func Run%d(n int, f func()) { var wg sync.WaitGroup; var mu sync.Mutex; var o sync.Once; sem := make(chan bool, 1); ph := &L.Phase{}; _, _, _, _ = &mu, &o, sem, ph; for i := range n { _ = i; %s }; wg.Wait() }\n", i, c.start)
		near.WriteString(strings.ReplaceAll(run, "L.", ""))
		far.WriteString(strings.ReplaceAll(run, "L.", "lib."))
		for _, pkg := range []string{"lib", "far"} {
			fmt.Fprintf(&uses, "func %s%d() { s := lib.New(); %s.Run%d(4, func() { s.View().Labels[\"a\"] = 1 }) }%s\n", pkg+"_", i, pkg, i, c.want)
		}
	}
	runFiles(t, map[string]string{
		"lib/lib.go":     filledRunLib,
		"lib/helpers.go": helpers + near.String(),
		"far/far.go":     far.String(),
		"a/a.go":         "package a\n\nimport (\n\t\"far\"\n\t\"lib\"\n)\n\n" + uses.String(),
	}, "a")
}

// TestFilledResultWrittenByCalls: functions that write what they are given, asked about once for each parameter and part.
func TestFilledResultWrittenByCalls(t *testing.T) {
	runFiles(t, map[string]string{"lib/lib.go": filledRunLib, "a/a.go": `package a

import "lib"

func fill(v *lib.View)  { v.Labels["a"] = 1 }
func fresh(v *lib.View) { v.Labels = map[string]int{} }
func box(v *any, n int) { if x, ok := (*v).(*lib.View); ok { x.Labels["a"] = 1 }; *v = nil; if n > 0 { var w any = v; box(&w, n-1) } } // asking did not end
func even(v *lib.View, n int) { if n > 0 { odd(v, n-1) } }
func odd(v *lib.View, n int)  { if n == 0 { v.Labels["a"] = 1; return }; even(v, n-1) }
func evenNew(v *lib.View, n int) { v.Labels = nil; if n > 0 { oddNew(v, n-1) } }
func oddNew(v *lib.View, n int)  { if n > 0 { evenNew(v, n-1) } }

func boxed()   { s := lib.New(); lib.Run(4, func() { var v any = s.View(); box(&v, 3) }) } // want "SAFE004"
func again()   { s := lib.New(); lib.Run(4, func() { v := s.View(); if len(v.Tags) == 0 { fresh(v); fill(v); return }; fill(v) }) } // want "SAFE004"
func rec()     { s := lib.New(); lib.Run(4, func() { even(s.View(), 3) }) } // want "SAFE004"
func refill()  { s := lib.New(); lib.Run(4, func() { v := s.View(); fresh(v); fill(v) }) }
func recNew()  { s := lib.New(); lib.Run(4, func() { evenNew(s.View(), 3) }) }
`}, "a")
}

// TestFilledByOptionThatClones: an option that keeps a copy of its argument hands on the copy.
func TestFilledByOptionThatClones(t *testing.T) {
	runFiles(t, map[string]string{"a/a.go": `package a

import (
	"slices"
	"sync"
)

type view struct{ tags []string }
type config struct{ tags []string }

func apply(v *view, fs ...func(*view)) { for _, f := range fs { f(v) } }

func cloned(t []string) func(*view)   { t = slices.Clone(t); return func(v *view) { v.tags = t } }
func other(t []string) func(*view)    { u := slices.Clone(t); return func(v *view) { v.tags = u } }
func inside(t []string) func(*view)   { return func(v *view) { v.tags = slices.Clone(t) } }
func kept(t []string) func(*view)     { return func(v *view) { v.tags = t } }
func undone(t []string) func(*view)   { u := t; t = slices.Clone(t); t = u; return func(v *view) { v.tags = t } }
func part(t []string) func(*view)     { n := len(t); t = t[:n:n]; return func(v *view) { v.tags = t } }
func both(t []string) func(*view)     { return func(v *view) { v.tags = slices.Clone(t); v.tags = t } }

func (c *config) byCloned() *view { v := &view{}; func() { apply(v, cloned(c.tags)) }(); return v }
func (c *config) byOther() *view  { v := &view{}; func() { apply(v, other(c.tags)) }(); return v }
func (c *config) byInside() *view { v := &view{}; func() { apply(v, inside(c.tags)) }(); return v }
func (c *config) byKept() *view   { v := &view{}; func() { apply(v, kept(c.tags)) }(); return v }
func (c *config) byUndone() *view { v := &view{}; func() { apply(v, undone(c.tags)) }(); return v }
func (c *config) byPart() *view   { v := &view{}; func() { apply(v, part(c.tags)) }(); return v }
func (c *config) byBoth() *view   { v := &view{}; func() { apply(v, both(c.tags)) }(); return v }
func (c *config) byTwo() *view    { v := &view{}; func() { apply(v, cloned(c.tags), kept(c.tags)) }(); return v }

type server struct {
	mu sync.Mutex
	//gosree:guarded_by mu
	cfg *config
}

func (s *server) a() *view { s.mu.Lock(); defer s.mu.Unlock(); return s.cfg.byCloned() }
func (s *server) b() *view { s.mu.Lock(); defer s.mu.Unlock(); return s.cfg.byOther() }
func (s *server) c() *view { s.mu.Lock(); defer s.mu.Unlock(); return s.cfg.byInside() }
func (s *server) d() *view { s.mu.Lock(); defer s.mu.Unlock(); return s.cfg.byKept() } // want "SAFE009"
func (s *server) e() *view { s.mu.Lock(); defer s.mu.Unlock(); return s.cfg.byUndone() } // want "SAFE009"
func (s *server) f() *view { s.mu.Lock(); defer s.mu.Unlock(); return s.cfg.byPart() } // want "SAFE009"
func (s *server) g() *view { s.mu.Lock(); defer s.mu.Unlock(); return s.cfg.byBoth() } // want "SAFE009"
func (s *server) h() *view { s.mu.Lock(); defer s.mu.Unlock(); return s.cfg.byTwo() } // want "SAFE009"
`}, "a")
}

// TestStoredCopyOfNewStruct: a method of an interface that stores a copy of a struct shares what the fields of it lead to,
// and for a new struct in which none was set that is nothing.
func TestStoredCopyOfNewStruct(t *testing.T) {
	runFiles(t, map[string]string{"a/a.go": `package a

import "slices"

type job struct {
	id   int
	tags map[string]int
}

type store interface{ put(j *job) }

type copies struct{ m map[int]*job }

func (s *copies) put(j *job) { c := *j; s.m[j.id] = &c }

type keeps struct{ m map[int]*job }

func (s *keeps) put(j *job) { s.m[j.id] = j }

func empty(ch chan *job, xs []int) {
	var s store = &copies{m: map[int]*job{}}
	for x := range slices.Values(xs) { j := &job{id: x}; s.put(j); ch <- j }
}

func withMap(ch chan *job, xs []int) {
	var s store = &copies{m: map[int]*job{}}
	for x := range slices.Values(xs) { j := &job{id: x, tags: map[string]int{}}; s.put(j); ch <- j } // want "SAFE00[34]"
}

func setLater(ch chan *job, xs []int) {
	var s store = &copies{m: map[int]*job{}}
	for x := range slices.Values(xs) { j := &job{id: x}; j.tags = map[string]int{}; s.put(j); ch <- j } // want "SAFE00[34]"
}

func kept(ch chan *job, xs []int) {
	var s store = &keeps{m: map[int]*job{}}
	for x := range slices.Values(xs) { j := &job{id: x}; s.put(j); ch <- j } // want "SAFE00[34]"
}
`}, "a")
}
