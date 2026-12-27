// Package frozenclean reads frozen memory from several goroutines, and uses the results of frozen
// constructors as ordinary code does. Nothing here is reported.
package frozenclean

import (
	"fmt"
	"frozencfg"
	"frozendep"
	"slices"
	"strings"
	"sync"
)

type cfg struct {
	host string
	m    map[string]int
}

func fresh() *cfg { return &cfg{m: map[string]int{}} }

func (c *cfg) get() string { return c.host }

func read(c *cfg) { _ = c.get() }

func initThenShare() {
	c := fresh()
	c.host = "i"
	c.m["z"] = 3
	//gosree:frozen
	f := c
	go func() { _ = f.host }()
	go func() { _ = f.m["z"] }()
	_ = c.m["a"]
}

func waitGroupLoop() {
	var wg sync.WaitGroup
	c := fresh()
	//gosree:frozen
	f := c
	for range 3 {
		wg.Go(func() { _ = f.host })
	}
	_ = f.host
	wg.Wait()
}

func asArgument() {
	//gosree:frozen
	c := fresh()
	go read(c)
	go read(c)
	_ = c.get()
}

func insideGoroutine() {
	go func() {
		c := fresh()
		//gosree:frozen
		f := c
		go func() { _ = f.host }()
		_ = f.host
	}()
}

func constructorResult() {
	c := frozencfg.NewPlainConfig("h")
	go func() { _ = c.Host }()
	go func() { _ = c.Routes["/"] }()
	_ = c.Host
}

func ordinaryUse() string {
	c := frozencfg.NewExportedConfig("h")
	tags := slices.Clone(c.Tags)
	tags[0] = "z"
	b := []byte(c.Host)
	b[0] = 'x'
	lit := &frozencfg.ExportedConfig{Host: "x", Routes: map[string]string{}}
	return fmt.Sprint(c, lit.Host, strings.Join(c.Tags, ","), string(b), tags)
}

func reassigned() func() {
	c := frozencfg.NewPlainConfig("h")
	return func() {
		c = &frozencfg.PlainConfig{}
		c.Host = "mine"
	}
}

func literalStartsReaders() {
	c := fresh()
	func() { c.host = "i" }()
	//gosree:frozen
	f := c
	func() {
		go func() { _ = f.host }()
	}()
	_ = f.host
}

// A literal called in place, and the body of a range over a function, may read what they froze.

func seq(yield func(int) bool) { _ = yield(0) && yield(1) }

//gosree:frozen
func made(n int) *cfg { return &cfg{m: map[string]int{"a": n}} }

func literalFreezes(k int) {
	func() {
		//gosree:frozen
		m := map[string]int{"a": k}
		go func() { _ = m["a"] }()
		_ = m["a"]
	}()
}

func literalFreezesLater() {
	var wg sync.WaitGroup
	func() {
		c := fresh()
		c.host = "a"
		c.m["z"] = 1
		//gosree:frozen
		f := c
		wg.Go(func() { _ = f.m["z"] })
		_ = f.m["z"]
	}()
	wg.Wait()
}

func literalGetsResult() {
	func() {
		c := frozencfg.NewPlainConfig("h")
		go func() { _ = c.Routes["/"] }()
		_ = c.Routes["/"]
	}()
}

func rangeBody() {
	var wg sync.WaitGroup
	for k := range seq {
		c := made(k)
		wg.Go(func() { _ = c.m["a"] })
		_ = c.m["a"]
	}
	wg.Wait()
}

func literalInLoop() {
	for k := range 3 {
		func() {
			c := made(k)
			go func() { _ = c.m["a"] }()
			_ = c.m["a"]
		}()
	}
}

func rangeBodyInLiteral() {
	func() {
		for k := range seq {
			c := made(k)
			go read(c)
			_ = c.get()
		}
	}()
}

// What a goroutine does with the value is followed as far as it goes.

func readsEveryWay() {
	c := frozendep.New()
	go func() {
		func() { _ = c.S[0] }()
		_ = frozendep.Sum(c) + frozendep.Len(c) + c.Get()
		for k, v := range c.M {
			_ = len(k) + v
		}
		mine := append([]int(nil), c.S...)
		mine[0] = 7
		d := *c
		_ = d.N
		all := []*frozendep.T{c}
		all = append(all, c.Next)
		_ = len(all)
		names := []string{"b", "a"}
		slices.SortFunc(names, func(a, b string) int { return c.M[a] - c.M[b] })
		var once sync.Once
		once.Do(func() { _ = c.N })
	}()
	_ = frozendep.Sum(c)
}

func startsReadersDeeper() {
	c := frozendep.New()
	go func() {
		go func() { _ = c.N }()
	}()
	_ = c.N
}

// So is what a builtin function does that a go or defer statement runs.
func readsByBuiltin() {
	c := frozendep.New()
	out := make([]int, 1)
	go copy(out, c.S)
	go println(c.N, len(c.S))
	defer copy(make([]int, 1), c.S)
	defer println(c.M)
	_ = c.S[0]
}

func readsLocalByBuiltin() {
	s := []int{1, 2}
	//gosree:frozen
	f := s
	go func() { _ = f[0] }()
	defer copy(make([]int, 1), f)
	defer println(f)
	_ = f[0]
}
