package ownership_test

import "testing"

// Elements of a map in a package variable that have a mutex of their own.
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

// Elements that are written while one mutex for all of the map is held.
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

var table = map[string]*rec{} //gosree:guarded_by mu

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

var over = map[string]*g{"in": {}}
var def = &g{} // want "SAFE006: package variable def is written outside init"

// def is written as well: it is no element, and the lock is not declared for it.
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
