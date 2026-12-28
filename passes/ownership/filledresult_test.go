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
