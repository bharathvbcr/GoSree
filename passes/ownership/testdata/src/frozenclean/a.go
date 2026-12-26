// Package frozenclean reads frozen memory from several goroutines, and uses the results of frozen
// constructors as ordinary code does. Nothing here is reported.
package frozenclean

import (
	"fmt"
	"frozencfg"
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
