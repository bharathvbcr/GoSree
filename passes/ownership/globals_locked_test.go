package ownership_test

import "testing"

// Elements of a map in a package variable that have a mutex of their own. Those in own do not race.
func TestElementsWithTheirOwnMutex(t *testing.T) {
	checkPackages(t, map[string]string{
		"own/own.go": `package own

import "sync"

type counter struct {
	mu    sync.Mutex
	n     int
	hist  [4]int
	total struct{ n int }
}

var counters = map[string]*counter{"in": {}, "out": {}}

func add(k string) {
	if c, ok := counters[k]; ok {
		c.mu.Lock()
		c.n++
		c.hist[1]++
		c.total.n++
		c.mu.Unlock()
	}
}

func (c *counter) get() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sum()
}

// sum is only called with c.mu held.
func (c *counter) sum() int { return c.n + c.hist[1] + c.total.n }

func getOne(k string) int { return counters[k].get() }

type session struct {
	mu   sync.Mutex
	hits int
}

var tableMu sync.Mutex

//gosree:guarded_by tableMu
var sessions = map[string]*session{}

func find(k string) *session {
	tableMu.Lock()
	defer tableMu.Unlock()
	s, ok := sessions[k]
	if !ok {
		return nil
	}
	return s //gosree:unsafe(SAFE009) a session has its own lock
}

func hit(k string) {
	s := find(k)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hits++
}
`,
		"racy/racy.go": `package racy

import (
	"fmt"
	"sync"
)

type a struct {
	mu sync.RWMutex
	n  int
}

var unlocked = map[string]*a{"in": {}} // want "SAFE006: package variable unlocked is written outside init"

func inc(k string) {
	c := unlocked[k]
	c.mu.Lock()
	c.n++
	c.mu.Unlock()
	c.n = 0
}

type b struct {
	mu sync.RWMutex
	n  int
}

var readLocked = map[string]*b{"in": {}} // want "SAFE006: package variable readLocked is written outside init"

func incRead(k string) {
	c := readLocked[k]
	c.mu.RLock()
	c.n++
	c.mu.RUnlock()
}

type b2 struct {
	mu sync.RWMutex
	n  int
}

var readAfter = map[string]*b2{"in": {}} // want "SAFE006: package variable readAfter is written outside init"

func incB2(k string) {
	c := readAfter[k]
	c.mu.Lock()
	c.n++
	c.mu.Unlock()
}

func readB2(k string) int {
	c := readAfter[k]
	c.mu.RLock()
	n := c.n
	c.mu.RUnlock()
	return n + c.n
}

type b3 struct {
	mu sync.RWMutex
	n  int
}

var upgraded = map[string]*b3{"in": {}} // want "SAFE006: package variable upgraded is written outside init"

func incB3(k string) {
	c := upgraded[k]
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.n == 0 {
		c.n = 1
	}
}

type c struct {
	mu sync.Mutex
	n  int
}

var readElsewhere = map[string]*c{"in": {}} // want "SAFE006: package variable readElsewhere is written outside init"

func incC(k string) {
	c := readElsewhere[k]
	c.mu.Lock()
	c.n++
	c.mu.Unlock()
}

func (c *c) get() int { return c.n }

type d struct {
	mu sync.Mutex
	n  int
}

var another = map[string]*d{"in": {}, "out": {}} // want "SAFE006: package variable another is written outside init"

func incOther(k string) {
	c, o := another[k], another["out"]
	o.mu.Lock()
	c.n++
	o.mu.Unlock()
}

type e struct {
	mu, mu2 sync.Mutex
	n       int
}

var twoLocks = map[string]*e{"in": {}} // want "SAFE006: package variable twoLocks is written outside init"

func incOne(k string) {
	c := twoLocks[k]
	c.mu.Lock()
	c.n++
	c.mu.Unlock()
}

func incTwo(k string) {
	c := twoLocks[k]
	c.mu2.Lock()
	c.n++
	c.mu2.Unlock()
}

type f struct {
	mu sync.Mutex
	by map[string]int
}

var leaves = map[string]*f{"in": {}} // want "SAFE006: package variable leaves is written outside init"

func set(k string) {
	c := leaves[k]
	c.mu.Lock()
	defer c.mu.Unlock()
	c.by = nil
}

func all(k string) map[string]int {
	c := leaves[k]
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.by
}

type g struct {
	mu sync.Mutex
	n  int
}

var one = &g{} // want "SAFE006: package variable one is written outside init"

func incOneVar() {
	one.mu.Lock()
	one.n++
	one.mu.Unlock()
}

type h struct {
	mu     sync.Mutex
	n      int
	parent *total
	next   *h
	by     map[string]int
}

type total struct{ n int }

// Two elements hold different mutexes and write the same parent.
var children = map[string]*h{"a": {}, "b": {}} // want "SAFE006: package variable children is written outside init"

func incParent(k string) {
	c := children[k]
	c.mu.Lock()
	c.n++
	c.parent.n++
	c.mu.Unlock()
}

type i struct {
	mu   sync.Mutex
	n    int
	next *i
}

var ring = map[string]*i{"a": {}, "b": {}} // want "SAFE006: package variable ring is written outside init"

func incNext(k string) {
	c := ring[k]
	c.mu.Lock()
	c.n--
	c.next.n++
	c.mu.Unlock()
}

type j struct {
	mu sync.Mutex
	by map[string]int
}

// Two elements may have the same map.
var maps = map[string]*j{"a": {}, "b": {}} // want "SAFE006: package variable maps is written outside init"

func incMap(k string) {
	c := maps[k]
	c.mu.Lock()
	c.by["n"]++
	c.mu.Unlock()
}

type l struct {
	mu *sync.Mutex
	n  int
}

var pointers = map[string]*l{"a": {}, "b": {}} // want "SAFE006: package variable pointers is written outside init"

func incPointer(k string) {
	c := pointers[k]
	c.mu.Lock()
	c.n++
	c.mu.Unlock()
}

type m struct {
	mu sync.Mutex
	n  int
}

var printed = map[string]*m{"a": {}} // want "SAFE006: package variable printed is written outside init"

func incPrinted(k string) {
	c := printed[k]
	c.mu.Lock()
	c.n++
	c.mu.Unlock()
}

func show(k string) string { return fmt.Sprint(printed[k]) }

type half struct {
	mu sync.Mutex
	n  int
}

type q struct{ a, b half }

var halves = map[string]*q{"a": {}} // want "SAFE006: package variable halves is written outside init"

func incHalf(k string) {
	c := halves[k]
	c.a.mu.Lock()
	c.b.n++
	c.a.mu.Unlock()
}

func incSameHalf(k string) {
	c := halves[k]
	c.b.mu.Lock()
	c.b.n++
	c.b.mu.Unlock()
}

type o struct {
	mu sync.Mutex
	n  int
}

var unlockedLater = map[string]*o{"a": {}} // want "SAFE006: package variable unlockedLater is written outside init"

func incBeforeLock(k string) {
	c := unlockedLater[k]
	defer c.mu.Unlock()
	c.n++
	lock(c)
}

func lock(c *o) { c.mu.Lock() }
`,
	}, "own", "racy")
}

// Elements that are written while one mutex for all of the map is held. Those in own do not race, though a caller takes the
// lock.
func TestElementsUnderTheMutexOfTheMap(t *testing.T) {
	checkPackages(t, map[string]string{
		"own/own.go": `package own

import "sync"

type counter struct{ n int }

var (
	mu       sync.Mutex
	counters = map[string]*counter{"in": {}, "out": {}}
)

func each(words []string, f func(string)) {
	for _, w := range words {
		f(w)
	}
}

func names(yield func(string) bool) { _ = yield("in") && yield("out") }

func inc(k string) {
	mu.Lock()
	defer mu.Unlock()
	counters[k].n++
}

func reset() {
	mu.Lock()
	for k := range names {
		counters[k].n = 0
	}
	mu.Unlock()
}

func count(words []string) {
	mu.Lock()
	defer mu.Unlock()
	each(words, func(w string) {
		if c, ok := counters[w]; ok {
			c.n++
		}
	})
}

func get(k string) int {
	mu.Lock()
	defer mu.Unlock()
	return getLocked(k)
}

func getLocked(k string) int { return counters[k].n }

type node struct {
	seen bool
	deps []string
}

var nodes = map[string]*node{"a": {}}

func mark(root string) {
	mu.Lock()
	defer mu.Unlock()
	var visit func(string)
	visit = func(k string) {
		n := nodes[k]
		if n == nil || n.seen {
			return
		}
		n.seen = true
		for _, d := range n.deps {
			visit(d)
		}
	}
	visit(root)
}

type depth struct{ n int }

var depths = map[string]*depth{"a": {}}

func down(k string, i int) {
	depths[k].n++
	if i > 0 {
		down(k, i-1)
	}
}

func walk(k string) {
	mu.Lock()
	defer mu.Unlock()
	down(k, 3)
}

type rec struct{ n int }

//gosree:guarded_by mu
var table = map[string]*rec{}

//gosree:holds mu
func find(k string) *rec {
	r, ok := table[k]
	if !ok {
		r = &rec{}
		table[k] = r //gosree:unsafe(SAFE003) the caller holds mu
	}
	return r //gosree:unsafe(SAFE009) the caller holds mu
}

func bump(k string) {
	mu.Lock()
	defer mu.Unlock()
	find(k).n++
}
`,
		"racy/racy.go": `package racy

import "sync"

var mu, mu2 sync.Mutex
var rw sync.RWMutex

type a struct{ n int }

var readElsewhere = map[string]*a{"in": {}} // want "SAFE006: package variable readElsewhere is written outside init"

func incA(k string) {
	mu.Lock()
	defer mu.Unlock()
	readElsewhere[k].n++
}

func getA(k string) int { return readElsewhere[k].n }

type b struct{ n int }

var twoLocks = map[string]*b{"in": {}} // want "SAFE006: package variable twoLocks is written outside init"

func incB(k string) {
	mu.Lock()
	twoLocks[k].n++
	mu.Unlock()
}

func incB2(k string) {
	mu2.Lock()
	twoLocks[k].n++
	mu2.Unlock()
}

type c struct{ n int }

var readLocked = map[string]*c{"in": {}} // want "SAFE006: package variable readLocked is written outside init"

func incC(k string) {
	rw.RLock()
	readLocked[k].n++
	rw.RUnlock()
}

type d struct{ n int }

var afterUnlock = map[string]*d{"in": {}} // want "SAFE006: package variable afterUnlock is written outside init"

func incD(k string) {
	mu.Lock()
	c := afterUnlock[k]
	mu.Unlock()
	c.n++
}

type e struct{ n int }

var started = map[string]*e{"in": {}} // want "SAFE006: package variable started is written outside init"

func incE(k string) {
	mu.Lock()
	defer mu.Unlock()
	go func() { started[k].n++ }()
}

type f struct{ n int }

var handedOut = map[string][]int{"in": {0}} // want "SAFE006: package variable handedOut is written outside init"

func incF(k string) {
	mu.Lock()
	defer mu.Unlock()
	handedOut[k][0]++
}

func row(k string) []int {
	mu.Lock()
	defer mu.Unlock()
	return handedOut[k]
}

type g struct{ n int }

var over = map[string]*g{"in": {}} // want "SAFE006: package variable over is written outside init"
var def = &g{}

// def is written as well: it is no element, and the lock is not declared for it. One report is enough (openOrigin).
func incG(k string) {
	mu.Lock()
	defer mu.Unlock()
	p, ok := over[k]
	if !ok {
		p = def
	}
	p.n++
}

type h struct{ n int }

var helper = map[string]*h{"in": {}} // want "SAFE006: package variable helper is written outside init"

func incH(k string) { helper[k].n++ }

func locked(k string) {
	mu.Lock()
	defer mu.Unlock()
	incH(k)
}

func notLocked(k string) { incH(k) }

// The slice in it may be one that something else holds.
var first = []int{0}
var rows = map[string][]int{"a": first} // want "SAFE006: package variable rows is written outside init"

func setRow(k string) {
	mu.Lock()
	defer mu.Unlock()
	rows[k][0]++
}

func getRow() int { return first[0] }

type inner struct{ n int }

type p struct{ in inner }

var copied = map[string]*p{"in": {}} // want "SAFE006: package variable copied is written outside init"

func incP(k string) {
	mu.Lock()
	defer mu.Unlock()
	copied[k].in.n++
}

func getP(k string) int {
	c := *copied[k]
	return c.in.n
}
`,
	}, "own", "racy")
}

// What the rule for elements under a lock allows.
func TestElementsLockedInPlace(t *testing.T) {
	checkPackages(t, map[string]string{
		"own/own.go": `package own

import "sync"

type counter struct {
	mu   sync.Mutex
	n    int
	last string
}

var counters = map[string]*counter{"in": {}, "out": {last: "x"}}

func add(k string) {
	if c, ok := counters[k]; ok {
		c.mu.Lock()
		c.n++
		c.mu.Unlock()
	}
}

func (c *counter) set(s string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.last == s {
		return false
	}
	c.last = s
	return true
}

func setAll(s string) {
	for _, c := range counters {
		c.set(s)
	}
}

func snapshot() map[string]int {
	out := make(map[string]int, len(counters))
	for k, c := range counters {
		c.mu.Lock()
		if c.n == 0 {
			c.mu.Unlock()
			continue
		}
		out[k] = c.n
		c.mu.Unlock()
	}
	return out
}

func either(a, b string) {
	c := counters[a]
	if c == nil {
		c = counters[b]
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n--
}

type stat struct{ hits, misses int }

var (
	mu    sync.RWMutex
	stats = map[string]*stat{"a": {}}
)

func hit(k string, ok bool) {
	mu.Lock()
	defer mu.Unlock()
	if s := stats[k]; ok {
		s.hits++
	} else {
		s.misses++
	}
}

func total() (n int) {
	mu.Lock()
	for _, s := range stats {
		n += s.hits + s.misses
	}
	mu.Unlock()
	return n
}

func hits(k string) int {
	mu.RLock()
	defer mu.RUnlock()
	return stats[k].hits
}

type session struct {
	mu   sync.RWMutex
	seen int
}

var sessions = map[string]*session{"a": {}}

func see(k string) {
	s := sessions[k]
	s.mu.Lock()
	s.seen++
	s.mu.Unlock()
}

func seen(k string) int {
	s := sessions[k]
	s.mu.RLock()
	n := s.seen
	s.mu.RUnlock()
	return n
}
`,
	}, "own")
}

// Races of elements that are written under a lock, but not only.
func TestElementsAlsoUsedWithoutTheLock(t *testing.T) {
	checkPackages(t, map[string]string{
		"racy/racy.go": `package racy

import (
	"encoding/json"
	"expvar"
	"io"
	"sync"
)

var mu, mu2 sync.Mutex

type a struct{ N int }

var overwritten = map[string]*a{"in": {}} // want "SAFE006: package variable overwritten is written outside init"

func incA() { mu.Lock(); defer mu.Unlock(); overwritten["in"].N++ }

func resetA() {
	for _, s := range overwritten {
		*s = a{}
	}
}

type in struct{ N int }

type b struct{ S in }

var part = map[string]*b{"in": {}} // want "SAFE006: package variable part is written outside init"

func incB() { mu.Lock(); defer mu.Unlock(); part["in"].S.N++ }

func resetB() {
	for _, s := range part {
		s.S = in{}
	}
}

type c struct {
	mu sync.Mutex
	N  int
}

var ownMutex = map[string]*c{"in": {}} // want "SAFE006: package variable ownMutex is written outside init"

func incC() { c := ownMutex["in"]; c.mu.Lock(); c.N++; c.mu.Unlock() }

func resetC() { *ownMutex["in"] = c{} }

type d struct{ Hits int }

var status = map[string]*d{"in": {}} // want "SAFE006: package variable status is written outside init"

func incD() { mu.Lock(); defer mu.Unlock(); status["in"].Hits++ }

func statusTo(w io.Writer) {
	mu.Lock()
	data := map[string]any{"in": status["in"]}
	mu.Unlock()
	json.NewEncoder(w).Encode(data)
}

type e struct{ N int }

var returned = map[string]*e{"in": {}} // want "SAFE006: package variable returned is written outside init"

func incE() { mu.Lock(); defer mu.Unlock(); returned["in"].N++ }

func snapE() any { mu.Lock(); defer mu.Unlock(); return returned["in"] }

type f struct{ N int }

var deferred = map[string]*f{"in": {}} // want "SAFE006: package variable deferred is written outside init"

func incF() { mu.Lock(); defer mu.Unlock(); deferred["in"].N++ }

func putF(w io.Writer) { mu.Lock(); defer json.NewEncoder(w).Encode(deferred["in"]); mu.Unlock() }

type g struct {
	mu sync.Mutex
	n  int
}

func (g *g) count() any { return g.n }

var published = map[string]*g{"in": {}} // want "SAFE006: package variable published is written outside init"

func incG() { g := published["in"]; g.mu.Lock(); g.n++; g.count(); g.mu.Unlock() }

func publish() {
	for k, g := range published {
		expvar.Publish(k, expvar.Func(g.count)) //gosree:unsafe(SAFE002,SAFE003,SAFE004) what is tested is SAFE006
	}
}

type h struct{ N int }

var address = map[string]*h{"in": {}} // want "SAFE006: package variable address is written outside init"

func incH() { mu.Lock(); defer mu.Unlock(); address["in"].N++ }

type source struct{ p *int }

func newSource(p *int) *source { return &source{p} }

func readH() int {
	mu.Lock()
	s := newSource(&address["in"].N)
	mu.Unlock()
	return *s.p
}

type i struct{ n int }

var atInit = map[string]*i{"in": {}} // want "SAFE006: package variable atInit is written outside init"

func incI() { mu.Lock(); defer mu.Unlock(); atInit["in"].n++ }

func init() {
	go incI()
	println(atInit["in"].n)
}

type k struct {
	mu sync.Mutex
	n  int
}

var nextInLoop = map[string]*k{"in": {}, "out": {}} // want "SAFE006: package variable nextInLoop is written outside init"

func incK() {
	for _, name := range []string{"in", "out"} {
		k := nextInLoop[name]
		if name == "in" {
			k.mu.Lock()
		}
		k.n++
	}
}

type l struct{ n int }

var releasedByCallee = map[string]*l{"in": {}} // want "SAFE006: package variable releasedByCallee is written outside init"

func incL() { mu2.Lock(); wait(); releasedByCallee["in"].n++; mu2.Unlock() }

func wait() { mu2.Unlock(); mu2.Lock() }

type n struct{ n int }

type pair struct{ a, b n }

var both = &pair{}

var ofPair = map[string]*n{"a": &both.a} // want "SAFE006: package variable ofPair is written outside init"

func incN() { mu.Lock(); defer mu.Unlock(); ofPair["a"].n++ }

func resetN(p *pair) { *p = pair{} }

type m struct{ n int }

var condMu sync.Mutex

var cond = sync.NewCond(&condMu)

var releasedByWait = map[string]*m{"in": {}} // want "SAFE006: package variable releasedByWait is written outside init"

func incM() { condMu.Lock(); cond.Wait(); releasedByWait["in"].n++; condMu.Unlock() }
`,
	}, "racy")
}

// Elements that do not race, by how they are written and by what else is done with them.
func TestElementsWithTheLockInPlainForms(t *testing.T) {
	checkMarkedLines(t, map[string]string{
		"own/own.go": `package own

import (
	"encoding/json"
	"fmt"
	"sync"
)

type counter struct {
	mu   sync.Mutex
	name string
	n    int
	hist []int
	by   map[string]int
}

func newCounter(name string) *counter {
	c := &counter{name: name}
	c.hist = make([]int, 3)
	c.by = map[string]int{}
	return c
}

var counters = map[string]*counter{"in": newCounter("in"), "out": newCounter("out")}

func init() {
	for k, c := range counters {
		c.name = k
	}
}

func names() (out []string) {
	for _, c := range counters {
		out = append(out, c.name)
	}
	return out
}

func add(k string) {
	c := counters[k]
	c.mu.Lock()
	defer func() { c.mu.Unlock() }()
	c.incLocked()
	c.hist[0]++
	c.by[k]++
}

func (c *counter) incLocked() { c.n++ }

func get(k string) *counter { return counters[k] }

func viaGet(k string) { c := get(k); c.mu.Lock(); c.n++; c.mu.Unlock() }

func inPlace() { counters["in"].mu.Lock(); counters["in"].n++; counters["in"].mu.Unlock() }

func copied(k string) (n int, by map[string]int) {
	c := counters[k]
	c.mu.Lock()
	defer c.mu.Unlock()
	by = make(map[string]int, len(c.by))
	for k, v := range c.by {
		by[k] = v
	}
	return c.n, by
}

func (c *counter) String() string { c.mu.Lock(); defer c.mu.Unlock(); return fmt.Sprint(c.name, c.n) }

func show(k string) { fmt.Println(counters[k]) }

type inner struct{ N int }
type stat struct {
	in  *inner
	Hits int
}

var (
	mu     sync.Mutex
	stats  = map[string]*stat{"a": {in: &inner{}}}
	groups = map[string][]*stat{"a": {{in: &inner{}}}}
)

func with(f func()) { mu.Lock(); defer mu.Unlock(); f() }

func deep()  { mu.Lock(); stats["a"].in.N++; mu.Unlock() }
func group() { mu.Lock(); groups["a"][0].Hits++; mu.Unlock() }
func inLit() { with(func() { stats["a"].Hits++ }) }

var list = []*counter{newCounter("a")}
var table = &struct{ by map[string]*counter }{by: map[string]*counter{"a": newCounter("a")}}

func addList()  { c := list[0]; c.mu.Lock(); c.n++; c.mu.Unlock() }
func addTable() { c := table.by["a"]; c.mu.Lock(); c.n++; c.mu.Unlock() }

func dump() ([]byte, error) { mu.Lock(); defer mu.Unlock(); return json.Marshal(stats) }
`,
	}, "SAFE006")
}

// Races of elements whose lock is not the one that is held, or not held any more, or not by all.
func TestElementsWithTheWrongLock(t *testing.T) {
	line := func(k, body string) string {
		return "\ntype " + k + " struct { mu sync.Mutex; n int; hist []int; next *" + k + " }\n" +
			"var m" + k + ` = map[string]*` + k + `{"a": {}, "b": {}} // REPORT` + "\n" +
			"func _() { x := m" + k + `["a"]; mu.Lock(); x.n++; x.hist[0]++; mu.Unlock() }` + "\n" + body + "\n"
	}
	src := "package racy\n\nimport (\"encoding/json\"; \"fmt\"; \"io\"; \"sort\"; \"sync\"; \"time\")\n\nvar mu, mu2 sync.Mutex\n\nfunc unlocked(f func()) { mu.Lock(); mu.Unlock(); f() }\n" +
		line("t1", `func _() { x := mt1["a"]; mu2.Lock(); x.n++; mu2.Unlock() }`) +
		line("t2", `func _() { x := mt2["a"]; x.mu.Lock(); x.n++; x.mu.Unlock() }`) +
		line("t3", `func _() { x := mt3["a"]; unlocked(func() { x.n++ }) }`) +
		line("t4", `func (x *t4) inc() { x.n++ }; func _() { mu.Lock(); mt4["a"].inc(); mu.Unlock(); mt4["a"].inc() }`) +
		line("t5", `func (x *t5) inc() { x.n++ }; func _() { mu.Lock(); defer mu.Unlock(); go mt5["a"].inc() }`) +
		line("t6", `func (x *t6) inc() { x.n++ }; func _() { mu.Lock(); defer mt6["a"].inc(); mu.Unlock() }`) +
		line("t7", `func _() { x := mt7["a"]; mu.Lock(); time.AfterFunc(0, func() { x.n++ }); mu.Unlock() }`) +
		line("t8", `func (x *t8) ptr() *int { return &x.n }; func _() { *mt8["a"].ptr()++ }`) +
		line("t9", `func _() { x := *mt9["a"]; println(x.n) }`) + // copies the mutex as well, which is not the matter here
		line("t10", `func _() { fmt.Fprintln(io.Discard, mt10["a"]) }`) +
		line("t11", `func _() { _ = json.Unmarshal(nil, mt11["a"]) }`) +
		line("t12", `func _() { xs := []*t12{mt12["a"]}; sort.Slice(xs, func(i, j int) bool { return xs[i].n < xs[j].n }) }`) +
		line("t13", `func _() { mu.Lock(); h := mt13["a"].hist; mu.Unlock(); println(h[0]) }`) +
		line("t14", `func _() { mu.Lock(); defer func() { mu.Unlock(); mt14["a"].n++ }() }`) +
		line("t15", `func hook15(x *t15) { x.n++ }; var h15 = hook15; func _() { h15(mt15["a"]) }`) +
		line("t16", `type d16 t16; func _() { (*d16)(mt16["a"]).n++ }`) +
		`
type own struct { mu sync.Mutex; n int; hist []int; next *own }

var owned = map[string]*own{"a": {}, "b": {}} // REPORT

func _() { owned["a"].mu.Lock(); owned["b"].n++; owned["a"].mu.Unlock() }

type own2 struct { mu sync.Mutex; n int; next *own2 }

var chained = map[string]*own2{"a": {}, "b": {}} // REPORT

func _() { x := chained["a"]; x.mu.Lock(); for y := x; y != nil; y = y.next { y.n++ }; x.mu.Unlock() }

type own3 struct { mu sync.Mutex; hist []int }

var hist = make([]int, 3)
var shared = map[string]*own3{"a": {hist: hist}, "b": {hist: hist}} // REPORT

func _() { x := shared["a"]; x.mu.Lock(); x.hist[0]++; x.mu.Unlock() }

type own5 struct { mu sync.Mutex; n int }

var list = []*own5{{}, {}} // REPORT
var table = &struct{ by map[string]*own5 }{} // REPORT

func _() { list[0].mu.Lock(); list[1].n++; list[0].mu.Unlock() }
func _() { x := table.by["a"]; x.mu.Lock(); x.n++; x.mu.Unlock() }

type own4 struct { mu sync.Mutex; n int }

var moved = map[string]*own4{"a": {}, "b": {}} // REPORT

func _() { x := moved["a"]; next := func() { x = moved["b"] }; x.mu.Lock(); next(); x.n++; moved["a"].mu.Unlock() }
`
	checkMarkedLines(t, map[string]string{"racy/racy.go": src}, "SAFE006")
}
