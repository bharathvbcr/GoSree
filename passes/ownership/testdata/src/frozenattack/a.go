// Package frozenattack writes //gosree:frozen and //gosree:ro memory in ways the claims do not see
// directly. Each function races, and each must keep the SAFE003 it has without the directives.
package frozenattack

import (
	"encoding/json"
	"frozencfg"
	"reflect"
	"slices"
	"sync"
)

var wg sync.WaitGroup

type Cfg struct {
	Host string
	M    map[string]int
	S    []int
	Next *Cfg
}

func (c *Cfg) Set() { c.Host = "x" } // want Set:"ownership summary"

type setter interface{ Set() }

func set(c *Cfg) { c.Host = "x" }

//gosree:frozen
func New() *Cfg { // want New:"ownership summary" New:"frozen"
	return &Cfg{Host: "h", M: map[string]int{"a": 1}, S: []int{2, 1}}
}

func fresh() *Cfg { return &Cfg{Host: "h", M: map[string]int{"a": 1}, S: []int{2, 1}} }

// Writes to the result of a verified constructor.

func ctorHelper() {
	c := New()
	go func() { _ = c.Host }()
	set(c) // want `SAFE003:` `SAFE005: set may write its argument, a value returned by //gosree:frozen constructor New`
}

func ctorInterface() {
	c := New()
	var x any = c
	go func() { _ = c.Host }()
	x.(*Cfg).Host = "x" // want `SAFE003:`
}

func ctorMethodValue() {
	c := New()
	f := c.Set
	go func() { _ = c.Host }()
	f() // want `SAFE003:`
}

func ctorTwoResults(b bool) {
	c := New()
	if b {
		c = New()
	}
	go func(c *Cfg) { _ = c.Host }(c)
	c.Host = "x" // want `SAFE003:`
}

func ctorChannel() {
	c := New()
	ch := make(chan *Cfg, 1)
	go func() { d := <-ch; d.Host = "y" }()
	ch <- c
	_ = c.Host // want `SAFE003:`
}

func ctorDecode(b []byte) {
	c := New()
	go func() { _ = c.Host }()
	_ = json.Unmarshal(b, c) // want `SAFE003:`
}

func ctorReflect() {
	c := New()
	go func() { _ = c.Host }()
	reflect.ValueOf(c).Elem().Field(0).SetString("x") // want `SAFE003:`
}

func importedHelper() {
	c := frozencfg.NewPlainConfig("h")
	w := func(p *frozencfg.PlainConfig) { p.Host = "x" }
	go func() { _ = c.Host }()
	w(c) // want `SAFE003:` `SAFE005: importedHelper\$1 may write its argument`
}

// A constructor that also returns a writer.
//
//gosree:frozen
func withWriter() (*Cfg, func()) {
	c := &Cfg{}
	return c, func() { c.Host = "x" }
}

func ctorWriter() {
	c, f := withWriter()
	go func() { _ = c.Host }()
	f() // want `SAFE003:`
}

// Writes to a frozen local through a name taken before the freeze.

func localDefer() {
	c := fresh()
	defer func() { c.Host = "x" }() // want `SAFE005: deferred write to //gosree:frozen variable f` `SAFE003:`
	//gosree:frozen
	f := c
	go func() { _ = f.Host }()
}

func localDeferMethod() {
	c := fresh()
	defer c.Set() // want `SAFE005: deferred write to //gosree:frozen variable f` `SAFE003:`
	//gosree:frozen
	f := c
	go func() { _ = f.Host }()
}

func localDeferArgument() {
	c := fresh()
	n := "x"
	defer func(d *Cfg) { d.Host = n }(c) // want `SAFE005: deferred write to //gosree:frozen variable f` `SAFE003:`
	//gosree:frozen
	f := c
	go func() { _ = f.Host }()
}

func localReturned() *Cfg {
	c := fresh()
	//gosree:frozen
	f := c
	go func() { _ = f.Host }()
	return c // want `SAFE003:`
}

func localInterface() {
	c := fresh()
	var s setter = c
	//gosree:frozen
	f := c
	go func() { _ = f.Host }()
	s.Set() // want `SAFE003:` `SAFE005: write to //gosree:frozen variable f after freeze point`
}

func localNested() {
	d := fresh()
	c := fresh()
	c.Next = d
	//gosree:frozen
	f := c
	go func() { _ = f.Next.Host }()
	d.Host = "x" // want `SAFE003:` `SAFE005: write to //gosree:frozen variable f after freeze point`
}

func localSort() {
	c := fresh()
	//gosree:frozen
	f := c
	go func() { _ = f.S[0] }()
	slices.Sort(c.S) // want `SAFE003:` `SAFE005: write to //gosree:frozen variable f after freeze point`
}

func localLoop() {
	c := fresh()
	for range 3 {
		var f *Cfg
		c.Host = "x" // want `SAFE003:`
		//gosree:frozen
		f = c
		go func() { _ = f.Host }()
	}
}

func localReaderFirst() {
	c := fresh()
	go func() { _ = c.Host }()
	c.Host = "e" // want `SAFE003:`
	//gosree:frozen
	f := c
	go func() { _ = f.Host }()
}

func localKeptByGoroutine() {
	var out *Cfg
	var mu sync.Mutex
	c := fresh()
	//gosree:frozen
	f := c
	go func() { mu.Lock(); out = f; mu.Unlock() }() // want `SAFE005: //gosree:frozen variable f is handed to a mutable transfer`
	mu.Lock()
	defer mu.Unlock()
	out.Host = "x" // want `SAFE003:` `SAFE005: write to //gosree:frozen variable f after freeze point`
}

func localWaitGroup() {
	c := fresh()
	//gosree:frozen
	f := c
	wg.Go(func() { _ = f.Host })
	c.Host = "x" // want `SAFE003:` `SAFE005: write to //gosree:frozen variable f after freeze point`
}

// f is only another name for c here, so nothing marks where it is frozen.
func localOnlyName() {
	c := fresh()
	//gosree:frozen // want `SAFE005: //gosree:frozen variable f cannot be checked`
	f := c
	c.Host = "x"
	_ = f.Host
}

// A //gosree:ro field does not let an exported or map field into an imm type: the caller of a
// constructor may keep the map, and a decoder writes an exported field.
//
//gosree:imm
type exportedRO struct { // want `SAFE005: //gosree:imm type exportedRO is not immutable: field Host is exported`
	Host string /*gosree:ro*/ // want Host:"frozen"
}

//gosree:imm
type mapRO struct { // want `SAFE005: //gosree:imm type mapRO is not immutable: field m has type map`
	m map[string]int //gosree:ro
}

func newMapRO(m map[string]int) *mapRO { return &mapRO{m: m} }

func keptMap() {
	m := map[string]int{}
	c := newMapRO(m)
	go func() { _ = c.m["a"] }()
	m["a"] = 1 // want `SAFE003:`
}

//gosree:imm
type hidden struct {
	host string
}

// A constructor is no place to write an imm value a goroutine already has.
//
//gosree:frozen
func newHidden() *hidden {
	c := &hidden{}
	go func() { _ = c.host }()
	c.host = "x" // want `SAFE005: write to a field of hidden`
	return c
}

// A literal called in one place is checked as part of the function around it. What it starts and
// writes is held against the claim of that function too.

func literalStartsAWriter() {
	c := New()
	func() {
		go func() { c.Host = "y" }() // want `SAFE005:`
	}()
	_ = c.Host // want `SAFE003:`
}

func literalWritesAfter() {
	c := New()
	go func() { _ = c.Host }()
	func() {
		c.Host = "x" // want `SAFE003:` `SAFE005:`
	}()
}

func literalStartsAReader() {
	c := New()
	func() {
		go func() { _ = c.Host }()
	}()
	c.Host = "x" // want `SAFE003:` `SAFE005:`
}

func literalInALoop() {
	c := New()
	for range 2 {
		func() {
			c.Host = "x" // want `SAFE003:` `SAFE005:`
			go func() { _ = c.Host }()
		}()
	}
}

func rangeBodyStartsAWriter(seq func(func(int) bool)) {
	c := New()
	for range slices.Values(c.S) {
		go func() { c.Host = "y" }() // want `SAFE003:` `SAFE005:`
	}
	_ = c.Host // want `SAFE003:`
}
