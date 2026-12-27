package ownership_test

import (
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

// checkPackages runs the ownership pass over files, which hold their expectations, and analyses pkg after what it imports.
func checkPackages(t *testing.T, files map[string]string, pkgs ...string) {
	t.Helper()
	dir, cleanup, err := analysistest.WriteFiles(files)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, pkgs...)
}

// A copy of a struct in a package variable shares the maps, slices and pointers in it until they are replaced.
func TestPrivateCopyOfForeignStruct(t *testing.T) {
	checkPackages(t, map[string]string{
		"lib/lib.go": `package lib

type Options struct {
	Name  string
	Env   map[string]string
	Retry []int
	Next  *Options
}

var Default = Options{Env: map[string]string{}, Retry: []int{1}, Next: &Options{}}

func clone(m map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		out[k] = v
	}
	return out
}

// NewOptions gives the caller a map and a slice of its own, but not a Next.
func NewOptions() Options {
	o := Default
	o.Env = clone(o.Env)
	o.Retry = append([]int(nil), o.Retry...)
	return o
}

func Maybe(b bool) Options {
	o := Default
	if b {
		o.Env = clone(o.Env)
	}
	return o
}

func Shallow() Options { return Default }

func Two() (Options, bool) {
	o := Default
	o.Env = clone(o.Env)
	return o, true
}

var protos = map[string]Options{"a": Default}

func Proto(k string) (Options, bool) {
	p, ok := protos[k]
	p.Env = clone(p.Env)
	return p, ok
}

func (o *Options) Check() bool { return o.Name != "" }

func (o *Options) Reset() { *o = Default }
`,
		"use/use.go": `package use

import "lib"

func clone(m map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		out[k] = v
	}
	return out
}

func cloned() lib.Options {
	o := lib.Default
	o.Env = clone(o.Env)
	o.Env["a"] = "b"
	o.Name = "n"
	return o
}

func newMap() lib.Options {
	o := lib.Default
	o.Env = map[string]string{}
	o.Env["a"] = "b"
	o.Next = &lib.Options{}
	o.Next.Name = "n"
	return o
}

func notCloned() {
	o := lib.Default
	o.Retry = append([]int(nil), o.Retry...)
	o.Env["a"] = "b"  // want "SAFE006: package variable lib\\.Default is written outside init"
	o.Next.Name = "n" // want "SAFE006: package variable lib\\.Default is written outside init"
}

func clonedAfter() {
	o := lib.Default
	o.Env["a"] = "b" // want "SAFE006: package variable lib\\.Default is written outside init"
	o.Env = clone(o.Env)
	o.Env["a"] = "b"
}

func clonedOnOneWay(b bool) {
	o := lib.Default
	if b {
		o.Env = clone(o.Env)
	}
	o.Env["a"] = "b" // want "SAFE006: package variable lib\\.Default is written outside init"
}

func clonedOnBothWays(b bool) {
	o := lib.Default
	if b {
		o.Env = clone(o.Env)
	} else {
		o.Env = nil
	}
	o.Env["a"] = "b"
}

func copiedAgain() {
	o := lib.Default
	o.Env = clone(o.Env)
	o = lib.Default
	o.Env["a"] = "b" // want "SAFE006: package variable lib\\.Default is written outside init"
}

func checkedBetween() {
	o := lib.Default
	o.Env = clone(o.Env)
	if o.Check() {
		o.Env["a"] = "b"
	}
}

func resetBetween() {
	o := lib.Default
	o.Env = clone(o.Env)
	o.Reset()
	o.Env["a"] = "b" // want "SAFE006: package variable lib\\.Default is written outside init"
}

func resetInLiteral() {
	o := lib.Default
	o.Env = clone(o.Env)
	func() { o.Env = lib.Default.Env }()
	o.Env["a"] = "b" // want "SAFE006: package variable lib\\.Default is written outside init"
}

func ofConstructor() {
	o := lib.NewOptions()
	o.Env["a"] = "b"
	o.Retry[0] = 2
	o.Next.Name = "n" // want "SAFE006: package variable returned by lib\\.NewOptions is written outside init"
}

func ofOthers(b bool) {
	m := lib.Maybe(b)
	m.Env["a"] = "b" // want "SAFE006: package variable returned by lib\\.Maybe is written outside init"
	s := lib.Shallow()
	s.Env["a"] = "b" // want "SAFE006: package variable returned by lib\\.Shallow is written outside init"
	s.Env = clone(s.Env)
	s.Env["a"] = "b"
	t, _ := lib.Two()
	t.Env["a"] = "b"
	t.Retry[0] = 1 // want "SAFE006: package variable returned by lib\\.Two is written outside init"
	if p, ok := lib.Proto("a"); ok {
		p.Env["a"] = "b"
		p.Retry[0] = 1 // want "SAFE006: package variable returned by lib\\.Proto is written outside init"
	}
}

func wrap() lib.Options { return lib.NewOptions() }

func ofWrapped() {
	o := wrap()
	o.Env["a"] = "b"
	o.Next.Name = "n" // want "SAFE006: package variable returned by lib\\.NewOptions is written outside init"
}
`,
	}, "use")
}

// The same with the variable, the constructor and the caller in one package.
func TestPrivateCopyInOnePackage(t *testing.T) {
	checkPackages(t, map[string]string{
		"own/own.go": `package own

type options struct {
	env   map[string]string
	retry []int
}

var cloned = options{env: map[string]string{}}

func newOptions() options {
	o := cloned
	o.env = map[string]string{}
	return o
}

func use() {
	o := newOptions()
	o.env["a"] = "b"
}

var shared = options{env: map[string]string{}} // want "SAFE006: package variable shared is written outside init \\(line 31\\)"

func newShared() options {
	o := shared
	o.retry = nil
	return o
}

func useShared() {
	o := newShared()
	o.env["a"] = "b"
}
`,
	}, "own")
}

// What a function takes out of its own map or slice belongs to the caller.
func TestTakenOutOfForeignContainer(t *testing.T) {
	checkPackages(t, map[string]string{
		"lib/lib.go": `package lib

import "sync"

type Conn struct {
	Addr string
	N    int
}

var (
	mu      sync.Mutex
	free    []*Conn
	pending = map[int]*Conn{}
	rows    = map[string][]*Conn{}
	last    *Conn
)

func Get() *Conn {
	mu.Lock()
	defer mu.Unlock()
	if n := len(free); n > 0 {
		c := free[n-1]
		free = free[:n-1]
		return c
	}
	return &Conn{}
}

func Head() (*Conn, bool) {
	mu.Lock()
	defer mu.Unlock()
	if len(free) == 0 {
		return nil, false
	}
	c := free[0]
	free = free[1:]
	return c, true
}

func Middle(n int) *Conn {
	mu.Lock()
	defer mu.Unlock()
	for i, c := range free {
		if c.N == n {
			free = append(free[:i], free[i+1:]...)
			return c
		}
	}
	return nil
}

func Take(id int) (*Conn, bool) {
	mu.Lock()
	defer mu.Unlock()
	c, ok := pending[id]
	delete(pending, id)
	return c, ok
}

func TakeIf(id int) (*Conn, bool) {
	mu.Lock()
	defer mu.Unlock()
	c, ok := pending[id]
	if ok {
		delete(pending, id)
	}
	return c, ok
}

func TakeRow(k string) *Conn {
	mu.Lock()
	defer mu.Unlock()
	q := rows[k]
	if len(q) == 0 {
		return nil
	}
	c := q[len(q)-1]
	rows[k] = q[:len(q)-1]
	return c
}

func Peek() *Conn {
	mu.Lock()
	defer mu.Unlock()
	return free[len(free)-1]
}

// Sometimes removes the connection on one of two ways.
func Sometimes(id int, b bool) *Conn {
	mu.Lock()
	defer mu.Unlock()
	c := pending[id]
	if b {
		delete(pending, id)
	}
	return c
}

// Other removes another one.
func Other(id int) *Conn {
	mu.Lock()
	defer mu.Unlock()
	c := pending[id]
	delete(pending, id+1)
	return c
}

// First returns the first one and removes the last.
func First() *Conn {
	mu.Lock()
	defer mu.Unlock()
	c := free[0]
	free = free[:len(free)-1]
	return c
}

// Front moves the connection to the end.
func Front(i int) *Conn {
	mu.Lock()
	defer mu.Unlock()
	c := free[i]
	free = append(free[:i], free[i+1:]...)
	free = append(free, c)
	return c
}

// Keep also keeps what it takes out.
func Keep(id int) *Conn {
	mu.Lock()
	defer mu.Unlock()
	c := pending[id]
	delete(pending, id)
	last = c
	return c
}
`,
		"use/use.go": `package use

import "lib"

func taken(id int) {
	c := lib.Get()
	c.N = 1
	if c, ok := lib.Head(); ok {
		c.N = 1
	}
	lib.Middle(id).N = 1
	if c, ok := lib.Take(id); ok {
		c.N = 1
	}
	if c, ok := lib.TakeIf(id); ok {
		c.N = 1
	}
	lib.TakeRow("a").N = 1
}

func shared(id int) {
	lib.Peek().N = 1               // want "SAFE006: package variable returned by lib\\.Peek is written outside init"
	lib.Sometimes(id, true).N = 1  // want "SAFE006: package variable returned by lib\\.Sometimes is written outside init"
	lib.Other(id).N = 1            // want "SAFE006: package variable returned by lib\\.Other is written outside init"
	lib.First().N = 1              // want "SAFE006: package variable returned by lib\\.First is written outside init"
	lib.Front(id).N = 1            // want "SAFE006: package variable returned by lib\\.Front is written outside init"
	lib.Keep(id).N = 1             // want "SAFE006: package variable returned by lib\\.Keep is written outside init"
}
`,
	}, "use")
}

// In one package, with the container guarded.
func TestTakenOutOfGuardedContainer(t *testing.T) {
	checkPackages(t, map[string]string{
		"own/own.go": `package own

import "sync"

type job struct{ n int }

var mu sync.Mutex

var pending = map[string]*job{} //gosree:guarded_by mu

func pop(k string) *job {
	mu.Lock()
	defer mu.Unlock()
	j := pending[k]
	delete(pending, k)
	return j //gosree:unsafe(SAFE009) removed above
}

func use() {
	if j := pop("a"); j != nil {
		j.n = 1
	}
}

var kept = map[string]*job{} //gosree:guarded_by mu // want "SAFE006: package variable kept is written outside init"

func find(k string) *job {
	mu.Lock()
	defer mu.Unlock()
	return kept[k] //gosree:unsafe(SAFE009) the caller writes it, which is what is tested
}

func useKept() {
	if j := find("a"); j != nil {
		j.n = 1
	}
}

var early = map[string]*job{"a": {}} // want "SAFE006: package variable early is written outside init"

func writtenBefore(k string) {
	j := early[k]
	j.n = 1
	delete(early, k)
}
`,
	}, "own")
}

// A function that returns its argument, and a package variable only for a nil one.
func TestDefaultForNilArgument(t *testing.T) {
	checkPackages(t, map[string]string{
		"lib/lib.go": `package lib

type Config struct {
	Name string
	Env  map[string]string
}

var DefaultP = &Config{Env: map[string]string{}}

func OrDefault(c *Config) *Config {
	if c == nil {
		return DefaultP
	}
	return c
}

func Merge(c *Config) *Config {
	if c == nil {
		c = DefaultP
	}
	return c
}

func Pick(c *Config, b bool) *Config {
	if c != nil && b {
		return c
	}
	return DefaultP
}
`,
		"use/use.go": `package use

import "lib"

func own() {
	c := lib.OrDefault(&lib.Config{})
	c.Name = "n"
	d := lib.Merge(&lib.Config{Env: map[string]string{}})
	d.Env["a"] = "b"
}

func shared(o *lib.Config) {
	lib.OrDefault(nil).Name = "n"          // want "SAFE006: package variable returned by lib\\.OrDefault is written outside init"
	lib.OrDefault(o).Name = "n"            // want "SAFE006: package variable returned by lib\\.OrDefault is written outside init"
	lib.Merge(o).Name = "n"                // want "SAFE006: package variable returned by lib\\.Merge is written outside init"
	lib.OrDefault(lib.DefaultP).Name = "n" // want "SAFE006: package variable returned by lib\\.OrDefault is written outside init"
	lib.Pick(&lib.Config{}, false).Name = "n" // want "SAFE006: package variable returned by lib\\.Pick is written outside init"
	c := lib.OrDefault(&lib.Config{Env: lib.DefaultP.Env})
	c.Env["a"] = "b" // want "SAFE006: package variable lib\\.DefaultP is written outside init"
}
`,
		"own/own.go": `package own

type config struct{ name string }

var def = &config{}

func orDefault(c *config) *config {
	if c == nil {
		return def
	}
	return c
}

func use() { orDefault(&config{}).name = "n" }

var def2 = &config{} // want "SAFE006: package variable def2 is written outside init"

func orDefault2(c *config) *config {
	if c == nil {
		c = def2
	}
	return c
}

func use2(c *config) {
	orDefault2(&config{}).name = "n"
	orDefault2(c).name = "n"
}
`,
	}, "use", "own")
}
