// Package frozenproof writes the memory of verified //gosree:frozen values where no summary sees the write, or
// freezes it more than once. Every function races, but for the last ones, and must keep the report it has without
// the directive.
package frozenproof

import (
	"slices"
	"sync"
	"time"

	"frozendep"
)

type T = frozendep.T

//gosree:frozen
func newT() *T { return &T{N: 1, S: []int{1, 2}, M: map[string]int{"a": 1}} }

func use(int) {}

type runner interface{ do(func()) }
type direct struct{}

func (direct) do(f func()) { f() }

func call(f func()) { f() }

func once(yield func(int) bool) { _ = yield(1) }

func twice(yield func(int) bool) { _ = yield(1) && yield(2) }

func items(x *T) func(func(*T) bool) {
	return func(yield func(*T) bool) { yield(x) }
}

func bump(t *T) {
	for y := range items(t) {
		y.N++
	}
}

func iterInLiteral() {
	x := newT()
	func() {
		go func() {
			for y := range slices.Values([]*T{x}) {
				y.N++
			}
		}()
	}()
	use(x.N) // want `SAFE003:`
}

func iter() {
	x := newT()
	go func() {
		for y := range slices.Values([]*T{x}) {
			y.N++
		}
	}()
	use(x.N) // want `SAFE003:`
}

func ifaceRunner() {
	x := newT()
	go func(z *T) {
		var r runner = direct{}
		r.do(func() { z.N++ })
	}(x)
	use(x.N) // want `SAFE003:`
}

func deferredIter() {
	x := &T{}
	x.N = 1
	//gosree:frozen
	y := x
	go func() { use(y.N) }()
	func() {
		defer func() { // want `SAFE003:`
			for z := range slices.Values([]*T{y}) {
				z.N++
			}
		}()
	}()
}

func deeper() {
	x := newT()
	go func() {
		call(func() {
			for y := range items(x) {
				y.N++
			}
		})
	}()
	use(x.N) // want `SAFE003:`
}

// The writer may as well be here, and the reader on the goroutine.
func helperHere() {
	x := newT()
	go func() { use(x.N) }()
	bump(x) // want `SAFE003:`
}

func helperImported() {
	x := newT()
	go frozendep.Bump(x)
	use(x.N) // want `SAFE003:`
}

func helperImportedHere() {
	x := newT()
	go func() { use(x.N) }()
	frozendep.Bump(x) // want `SAFE003:`
}

// The constructor left a goroutine behind, so what it returns is not frozen.
func laterCtor() {
	x := frozendep.NewLater()
	go func() { use(x.N) }()
	use(x.N) // want `SAFE003:`
}

func viaMapOfFuncs() {
	x := newT()
	go func() {
		fs := map[string]func(){"a": func() { x.N++ }} // want `SAFE005:`
		fs["a"]()
	}()
	use(x.N) // want `SAFE003:`
}

func waitGroupIter() {
	var wg sync.WaitGroup
	x := newT()
	wg.Go(func() { bump(x) })
	use(x.N) // want `SAFE003:`
	wg.Wait()
}

func deferredArg() {
	x := newT()
	n := 0
	go func() { use(x.N) }()
	defer func(p *T) { p.N = n }(x) // want `SAFE003:` `SAFE005:`
}

// Freezes that happen again, and those in literals called in place and in bodies of ranges over functions.

// The variable is one for all rounds, so the freeze of a round writes what a goroutine of the last one reads.
func loopSharedCell() {
	var c *T
	for range 3 {
		c = newT()
		go func() { use(c.N) }()
		use(c.N) // want `SAFE003:`
	}
}

// The goroutine starts before the freeze of its own round.
func loopStartBeforeFreeze() {
	for range 2 {
		var c *T
		go func() {
			time.Sleep(time.Millisecond)
			if c != nil {
				use(c.N)
			}
		}()
		c = newT() // want `SAFE003:`
		use(c.N)
	}
}

func bodyWritesLast() {
	last := &T{}
	for range twice {
		last.N++ // want `SAFE003:`
		//gosree:frozen // want `SAFE005:`
		f := last
		go func() { use(f.N) }()
		use(f.N) // want `SAFE003:`
	}
}

func bodyKeepsLast() {
	var last *T
	for range twice {
		if last != nil {
			last.N++ // want `SAFE005:`
		}
		c := newT()
		go func() { use(c.N) }()
		use(c.N) // want `SAFE003:`
		last = c // want `SAFE003:`
	}
}

func literalInLoopSharedCell() {
	var c *T
	for range 3 {
		func() {
			c = newT()
			go func() { use(c.N) }()
			use(c.N) // want `SAFE003:`
		}()
	}
}

func literalOuterWrites() {
	var out *T
	func() {
		c := newT()
		go func() { use(c.N) }()
		use(c.N) // want `SAFE003:`
		out = c  // want `SAFE003:`
	}()
	out.N++ // want `SAFE003:` `SAFE005:`
}

// What leaves a literal is written outside of it.
func literalReturned() {
	c := func() *T {
		c := newT()
		go func() { use(c.N) }()
		return c // want `SAFE003:`
	}()
	c.N++
}

func bodyWriterIter() {
	for range once {
		c := newT()
		go func() { bump(c) }()
		use(c.N) // want `SAFE003:`
	}
}

func bodyDeferred() {
	for range once {
		c := newT()
		defer func() { c.N++ }() // want `SAFE003:` `SAFE005:`
		go func() { use(c.N) }()
		use(c.N) // want `SAFE003:`
	}
}

func literalFrozenLocalWrites() {
	func() {
		c := &T{}
		c.N = 1
		//gosree:frozen
		f := c
		go func() { use(frozendep.Sum(f)) }()
		bump(c) // want `SAFE003:`
	}()
}

func literalCalledTwice() {
	x := newT()
	f := func(t *T) { bump(t) }
	go func() { use(x.N) }()
	f(x) // want `SAFE003:`
	f(x)
}

// These do not race, and are reported as they are without the directive: that they only read is not proved
// (docs/DIRECTIVES.md, 2.9).

func readsByIterator() {
	x := newT()
	go func() {
		for _, v := range slices.All(x.S) {
			use(v)
		}
	}()
	use(x.S[0]) // want `SAFE003:`
}

func capturedWithResults() {
	x := newT()
	out := make([]int, 2)
	go func() { out[0] = x.S[0] }()
	use(x.S[0]) // want `SAFE003:`
}

func writtenBeforeFreezeInBody() {
	for k := range twice {
		c := &T{M: map[string]int{}}
		c.M["a"] = k
		//gosree:frozen
		f := c
		go func() { use(f.M["a"]) }()
		use(f.M["a"]) // want `SAFE003:`
	}
}
