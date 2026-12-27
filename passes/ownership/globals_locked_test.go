package ownership_test

import "testing"

// Elements of a map in a package variable that have a mutex of their own.
func TestElementsWithTheirOwnMutex(t *testing.T) {
	checkPackages(t, map[string]string{
		"own/own.go": `package own

import (
	"errors"
	"sync"
)

type counter struct {
	mu sync.Mutex
	n  int
	by map[string]int
}

var counters = map[string]*counter{"in": {}, "out": {}}

func add(k string) {
	if c, ok := counters[k]; ok {
		c.mu.Lock()
		c.n++
		c.by[k] = 1
		c.mu.Unlock()
	}
}

func (c *counter) get() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sum()
}

// sum is only called with c.mu held.
func (c *counter) sum() int { return c.n + c.by["in"] }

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

type conn struct {
	mu     sync.Mutex
	closed bool
	sent   int
}

var conns = map[string]*conn{"a": {}}

func acquire(k string) (*conn, error) {
	c := conns[k]
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, errors.New("closed")
	}
	return c, nil // want "SAFE009: early return still holds"
}

func send(k string) error {
	c, err := acquire(k)
	if err != nil {
		return err
	}
	defer c.mu.Unlock()
	c.sent++
	return nil
}
`,
		"racy/racy.go": `package racy

import "sync"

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
	c.by[k] = 1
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

var rows = map[string][]int{"a": {0}}

func setRow(k string) {
	mu.Lock()
	defer mu.Unlock()
	rows[k][0]++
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
`,
	}, "own", "racy")
}

// The map, its elements and their mutex in another package than the write.
func TestForeignElementsUnderALock(t *testing.T) {
	checkPackages(t, map[string]string{
		"lib/lib.go": `package lib

import "sync"

type Item struct {
	Mu sync.Mutex
	N  int
}

type Plain struct{ N int }

var Items = map[string]*Item{"a": {}}

var PlainMu sync.Mutex
var Plains = map[string]*Plain{"a": {}}

func Find(k string) *Item { return Items[k] }

func FindPlain(k string) *Plain { return Plains[k] }
`,
		"use/use.go": `package use

import "lib"

func locked(k string) {
	i := lib.Items[k]
	i.Mu.Lock()
	i.N++
	i.Mu.Unlock()
	f := lib.Find(k)
	f.Mu.Lock()
	defer f.Mu.Unlock()
	f.N++
}

func underMapMutex(k string) {
	lib.PlainMu.Lock()
	lib.Plains[k].N++
	lib.PlainMu.Unlock()
}
`,
		"racy/racy.go": `package racy

import "lib"

func notLocked(k string) {
	i := lib.Items[k]
	i.N++ // want "SAFE006: package variable lib\\.Items is written outside init"
	i.Mu.Lock()
	i.N++ // want "SAFE006: package variable lib\\.Items is written outside init"
	i.Mu.Unlock()
	lib.FindPlain(k).N++ // want "SAFE006: package variable returned by lib\\.FindPlain is written outside init"
	lib.Plains[k].N++    // want "SAFE006: package variable lib\\.Plains is written outside init"
}
`,
	}, "use", "racy")
}

// A subcommand that main calls through a function value runs before anything is started.
func TestSubcommandCalledThroughAValue(t *testing.T) {
	const lib = `package lib

var Level int
`
	checkPackages(t, map[string]string{
		"lib/lib.go": lib,
		"field/main.go": `package main

import "lib"

type command struct {
	run  func(args []string) error
	subs []*command
}

func (c *command) execute() error { return c.subs[0].run(nil) }

func newServe() *command {
	return &command{run: func(args []string) error {
		lib.Level = 1
		return nil
	}}
}

func main() {
	root := &command{}
	root.subs = append(root.subs, newServe())
	_ = root.execute()
}
`,
		"table/main.go": `package main

import "lib"

type command struct {
	name string
	run  func([]string) error
}

var commands = []command{{"serve", serve}, {"work", work}}

func serve(args []string) error { lib.Level = 1; return nil }

func work(args []string) error {
	go func() {}()
	lib.Level = 2 // want "SAFE006: package variable lib\\.Level is written outside init"
	return nil
}

func main() {
	for _, c := range commands {
		if c.name == "x" {
			_ = c.run(nil)
			return
		}
	}
}
`,
		"after/main.go": `package main

import "lib"

type command struct{ run func() error }

var commands = []command{{serve}}

func serve() error {
	lib.Level = 1 // want "SAFE006: package variable lib\\.Level is written outside init"
	return nil
}

func main() {
	go func() {}()
	_ = commands[0].run()
}
`,
		"started/main.go": `package main

import "lib"

type job struct{ run func() error }

var jobs = []job{{serve}, {serve}}

func serve() error {
	lib.Level = 1 // want "SAFE006: package variable lib\\.Level is written outside init"
	return nil
}

func start(f func() error) {
	go func() { _ = f() }() // want "SAFE002"
}

func main() {
	_ = jobs[0].run()
	start(jobs[1].run) // want "SAFE002" "SAFE004"
}
`,
		"away/main.go": `package main

import (
	"lib"
	"run"
)

type job struct{ run func() }

var jobs = []job{{serve}}

func serve() {
	lib.Level = 1 // want "SAFE006: package variable lib\\.Level is written outside init"
}

func main() {
	jobs[0].run()
	run.Keep(jobs[0].run)
}
`,
		"run/run.go": `package run

var kept []func()

func Keep(f func()) { kept = append(kept, f) }
`,
	}, "field", "table", "after", "started", "away")
}
