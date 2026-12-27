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

// A clone, a new slice or a copied struct is new only at its first level.
func TestShallowCopyOfForeignStruct(t *testing.T) {
	checkPackages(t, map[string]string{
		"lib/lib.go": `package lib

import (
	"maps"
	"slices"
)

type Peer struct{ W int }

type Retry struct {
	N     int
	Codes []int
}

type Config struct {
	N     int
	Env   map[string]string
	Peers map[string]*Peer
	List  []*Peer
	Codes []int
	Retry *Retry
	Next  *Config
}

var Default = Config{Env: map[string]string{}, Peers: map[string]*Peer{"a": {}}, List: []*Peer{{}}, Codes: []int{1}, Retry: &Retry{Codes: []int{1}}}

// NewShallow clones the containers but not what they hold.
func NewShallow() Config {
	c := Default
	c.Peers = maps.Clone(c.Peers)
	c.List = slices.Clone(c.List)
	r := *c.Retry
	c.Retry = &r
	c.Env = maps.Clone(c.Env)
	return c
}

func NewClip() Config {
	c := Default
	c.Codes = slices.Clip(c.Codes)
	return c
}

func NewReset() (c Config) {
	c = Default
	defer func() { c.Env = Default.Env }()
	c.Env = map[string]string{}
	return c
}

var tab = map[string]map[string]string{}

func NewKept() Config {
	c := Default
	m := map[string]string{}
	tab["a"] = m
	c.Env = m
	return c
}

func BumpPeer(m map[string]*Peer) { m["a"].W++ }

func SetEnv(m map[string]string) { m["a"] = "b" }

func (c *Config) UseEnv(m map[string]string) { c.Env = m }

var kept *Config

func (c *Config) Keep() { kept = c }
`,
		"use/use.go": `package use

import (
	"lib"
	"maps"
	"slices"
	"sync"
)

func clonedMap() {
	c := lib.Default
	c.Peers = maps.Clone(c.Peers)
	c.Peers["z"] = nil
	c.Peers["a"].W++ // want "SAFE006: package variable lib\\.Default is written outside init"
}

func clonedMapInCallee() {
	c := lib.Default
	c.Peers = maps.Clone(c.Peers)
	lib.BumpPeer(c.Peers) // want "SAFE006: package variable lib\\.Default is written outside init"
	c.Env = maps.Clone(c.Env)
	lib.SetEnv(c.Env)
}

func clonedSlice() {
	c := lib.Default
	c.List = slices.Clone(c.List)
	c.List[0] = nil
	c.List[0].W++ // want "SAFE006: package variable lib\\.Default is written outside init"
}

func copiedPointer() {
	c := lib.Default
	r := *c.Retry
	c.Retry = &r
	c.Retry.N++
	c.Retry.Codes[0]++ // want "SAFE006: package variable lib\\.Default is written outside init"
}

func ofConstructor() {
	c := lib.NewShallow()
	c.Env["a"] = "b"
	c.Peers["z"] = nil
	c.Retry.N++
	c.Peers["a"].W++   // want "SAFE006: package variable returned by lib\\.NewShallow is written outside init"
	c.List[0].W++      // want "SAFE006: package variable returned by lib\\.NewShallow is written outside init"
	c.Retry.Codes[0]++ // want "SAFE006: package variable returned by lib\\.NewShallow is written outside init"
}

func appended() {
	c := lib.Default
	c.List = append([]*lib.Peer(nil), c.List...)
	c.List[0].W++ // want "SAFE006: package variable lib\\.Default is written outside init"
}

func copiedInLoop() {
	c := lib.Default
	m := map[string]*lib.Peer{}
	for k, v := range c.Peers {
		m[k] = v
	}
	c.Peers = m
	c.Peers["a"].W++ // want "SAFE006: package variable lib\\.Default is written outside init"
}

func literalWithOldParts() {
	c := lib.Default
	c.Next = &lib.Config{Env: c.Env}
	c.Next.N++
	c.Next.Env["a"] = "b" // want "SAFE006: package variable lib\\.Default is written outside init"
}

func clipped() {
	c := lib.Default
	c.List = slices.Clip(c.List)
	c.List[0] = nil // want "SAFE006: package variable lib\\.Default is written outside init"
	d := lib.NewClip()
	d.Codes[0] = 1 // want "SAFE006: package variable returned by lib\\.NewClip is written outside init"
}

func changedBack() {
	c := lib.NewReset()
	c.Env["a"] = "b" // want "SAFE006: package variable returned by lib\\.NewReset is written outside init"
	d := lib.Default
	d.Env = maps.Clone(d.Env)
	d.UseEnv(lib.Default.Env)
	d.Env["a"] = "b" // want "SAFE006: package variable lib\\.Default is written outside init"
	e := lib.Default
	e.Keep()
	e.Env = maps.Clone(e.Env)
	e.Env["a"] = "b" // want "SAFE006: package variable lib\\.Default is written outside init"
}

func same(m map[string]string) map[string]string {
	if len(m) == 0 {
		return m
	}
	return maps.Clone(m)
}

func maybeSame() {
	c := lib.Default
	c.Env = same(c.Env)
	c.Env["a"] = "b" // want "SAFE006: package variable lib\\.Default is written outside init"
}

var mu sync.Mutex

var tab = map[string]map[string]string{} //gosree:guarded_by mu

// The clone is in tab when it is written.
func keptElsewhere() {
	c := lib.Default
	c.Env = maps.Clone(c.Env)
	mu.Lock()
	tab["a"] = c.Env //gosree:unsafe(SAFE003,SAFE004) what is tested is SAFE006
	mu.Unlock()
	c.Env["a"] = "b" // want "SAFE006: package variable lib\\.Default is written outside init"
	d := lib.NewKept()
	d.Env["a"] = "b" // want "SAFE006: package variable returned by lib\\.NewKept is written outside init"
}
`,
	}, "use")
}

// What a function returns after it removed it from a map or slice may be held by something else as well.
func TestRemovedFromForeignContainer(t *testing.T) {
	checkPackages(t, map[string]string{
		"lib/lib.go": `package lib

import "sync"

type Buf struct{ B []byte }

var (
	mu     sync.Mutex
	free   []*Buf
	byID   = map[int]*Buf{}
	byName = map[string]*Buf{}
)

func Get() *Buf {
	mu.Lock()
	defer mu.Unlock()
	if len(free) == 0 {
		return &Buf{}
	}
	b := free[len(free)-1]
	free = free[:len(free)-1]
	return b
}

func Put(b *Buf) {
	mu.Lock()
	free = append(free, b)
	mu.Unlock()
}

func Take(id int) *Buf {
	mu.Lock()
	defer mu.Unlock()
	b := byID[id]
	delete(byID, id)
	return b
}

func ByName(s string) *Buf {
	mu.Lock()
	defer mu.Unlock()
	return byName[s]
}
`,
		"use/use.go": `package use

import "lib"

func writtenAfterPut() {
	b := lib.Get()
	lib.Put(b)
	b.B = nil // want "SAFE006: package variable returned by lib\\.Get is written outside init"
}

func inTwoMaps(id int) {
	lib.Take(id).B = nil // want "SAFE006: package variable returned by lib\\.Take is written outside init"
}
`,
	}, "use")
}

// A function that returns its argument, and a package variable only for a nil one, is one that returns the variable: what
// it does with the argument besides is not known here. own and use in the packages below are false reports (FINDINGS.md).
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

// Fill gives the argument what it lacks from the default.
func Fill(c *Config) *Config {
	if c == nil {
		return DefaultP
	}
	if c.Env == nil {
		c.Env = DefaultP.Env
	}
	return c
}

// Other returns another argument.
func Other(c, d *Config) *Config {
	if c == nil {
		return DefaultP
	}
	if d != nil {
		return d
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
	c.Name = "n" // want "SAFE006: package variable returned by lib\\.OrDefault is written outside init"
	d := lib.Merge(&lib.Config{})
	d.Env = map[string]string{} // want "SAFE006: package variable returned by lib\\.Merge is written outside init"
	lib.Fill(&lib.Config{}).Name = "n" // want "SAFE006: package variable returned by lib\\.Fill is written outside init"
}

func filled() {
	c := lib.Fill(&lib.Config{})
	c.Env["a"] = "b" // want "SAFE006: package variable returned by lib\\.Fill is written outside init"
	lib.Other(&lib.Config{}, lib.DefaultP).Name = "n" // want "SAFE006: package variable returned by lib\\.Other is written outside init"
	d := lib.OrDefault(&lib.Config{})
	d.Env = lib.DefaultP.Env // want "SAFE006: package variable returned by lib\\.OrDefault is written outside init"
	d.Env["a"] = "b" // want "SAFE006: package variable returned by lib\\.OrDefault is written outside init"
}

func shared(o *lib.Config) {
	lib.OrDefault(nil).Name = "n"          // want "SAFE006: package variable returned by lib\\.OrDefault is written outside init"
	lib.OrDefault(o).Name = "n"            // want "SAFE006: package variable returned by lib\\.OrDefault is written outside init"
	lib.Merge(o).Name = "n"                // want "SAFE006: package variable returned by lib\\.Merge is written outside init"
	lib.OrDefault(lib.DefaultP).Name = "n" // want "SAFE006: package variable returned by lib\\.OrDefault is written outside init"
	lib.Pick(&lib.Config{}, false).Name = "n" // want "SAFE006: package variable returned by lib\\.Pick is written outside init"
	c := lib.OrDefault(&lib.Config{Env: lib.DefaultP.Env})
	c.Env["a"] = "b" // want "SAFE006: package variable returned by lib\\.OrDefault is written outside init"
}
`,
		"own/own.go": `package own

type config struct {
	name string
	env  map[string]string
}

var def = &config{} // want "SAFE006: package variable def is written outside init"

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

var def3 = &config{env: map[string]string{}} // want "SAFE006: package variable def3 is written outside init"

func fill(c *config) *config {
	if c == nil {
		c = def3
	} else if c.env == nil {
		c.env = def3.env
	}
	return c
}

func use3() { fill(&config{}).env["a"] = "b" }
`,
	}, "use", "own")
}

// The argument that is given back is also kept.
func TestArgumentGivenBackIsKept(t *testing.T) {
	checkPackages(t, map[string]string{
		"lib/lib.go": `package lib

import "sync"

type Logger struct{ Level int }

type Set struct {
	mu   sync.Mutex
	list []*Logger
}

var std = &Logger{}

func (s *Set) Add(l *Logger) *Logger {
	if l == nil {
		return std
	}
	s.mu.Lock()
	s.list = append(s.list, l)
	s.mu.Unlock()
	return l
}

func Start(l *Logger) *Logger {
	if l == nil {
		return std
	}
	go func() { println(l.Level) }() //gosree:unsafe(SAFE002) what is tested is SAFE006
	return l                       //gosree:unsafe(SAFE003) what is tested is SAFE006
}
`,
		"use/use.go": `package use

import "lib"

func add(s *lib.Set) {
	s.Add(&lib.Logger{}).Level = 2 // want "SAFE006: package variable returned by \\*lib\\.Set\\.Add is written outside init"
	lib.Start(&lib.Logger{}).Level = 2 // want "SAFE006: package variable returned by lib\\.Start is written outside init"
}
`,
		"own/own.go": `package own

import "sync/atomic"

type config struct{ n int }

var (
	dflt    = &config{} // want "SAFE006: package variable dflt is written outside init"
	current atomic.Pointer[config]
)

func install(c *config) *config {
	if c == nil {
		return dflt
	}
	current.Store(c) //gosree:unsafe(SAFE002,SAFE004) what is tested is SAFE006
	return c         //gosree:unsafe(SAFE003) what is tested is SAFE006
}

func use() { install(&config{}).n = 2 }
`,
	}, "use", "own")
}

// The new map of a copied struct is in a package variable when it is written: under the name of another copy, of the
// map itself, or put there by a closure or by a function that is given one of them.
func TestPrivateCopyIsPublished(t *testing.T) {
	checkPackages(t, map[string]string{
		"lib/lib.go": `package lib

import "maps"

type C struct{ Env, Tags map[string]string }

var Default = C{Env: map[string]string{}}

func New() C {
	c := Default
	c.Env = maps.Clone(c.Env)
	return c
}
`,
		"use/use.go": `package use

import (
	"lib"
	"maps"
	"sync"
)

var mu sync.Mutex

//gosree:guarded_by mu
var pub lib.C

//gosree:guarded_by mu
var env map[string]string

func secondCopy() {
	c := lib.Default
	c.Env = maps.Clone(c.Env)
	d := c
	mu.Lock()
	pub = c
	mu.Unlock()
	d.Env["a"] = "b" // want "SAFE006: package variable lib\\.Default is written outside init"
}

func secondCopyOfResult() {
	c := lib.New()
	d := c
	mu.Lock()
	pub = c
	mu.Unlock()
	d.Env["a"] = "b" // want "SAFE006: package variable returned by lib\\.New is written outside init"
}

func mapRead() {
	c := lib.New()
	m := c.Env
	mu.Lock()
	pub = c
	mu.Unlock()
	m["a"] = "b" // want "SAFE003" "SAFE006: package variable returned by lib\\.New is written outside init"
}

func byClosure() {
	c := lib.New()
	save := func() {
		mu.Lock()
		defer mu.Unlock()
		pub = c //gosree:unsafe(SAFE002,SAFE003,SAFE004) what is tested is SAFE006
	}
	save()
	c.Env["a"] = "b" // want "SAFE006: package variable returned by lib\\.New is written outside init"
}

func otherField() {
	c := lib.Default
	m := maps.Clone(c.Env)
	c.Env, c.Tags = m, m
	mu.Lock()
	env = c.Tags //gosree:unsafe(SAFE003,SAFE004) what is tested is SAFE006
	mu.Unlock()
	c.Env["a"] = "b" // want "SAFE006: package variable lib\\.Default is written outside init"
}

func same(m map[string]string) map[string]string { return m }

func ofFunction() {
	c := lib.New()
	m := same(c.Env)
	mu.Lock()
	env = m //gosree:unsafe(SAFE003,SAFE004) what is tested is SAFE006
	mu.Unlock()
	c.Env["a"] = "b" // want "SAFE006: package variable returned by lib\\.New is written outside init"
}

func two() (lib.C, map[string]string) {
	c := lib.New()
	return c, c.Env
}

func ofTwoResults() {
	c, m := two()
	mu.Lock()
	env = m
	mu.Unlock()
	c.Env["a"] = "b" // want "SAFE006: package variable returned by lib\\.New is written outside init"
}

type server struct{ c lib.C }

// Nothing writes the map after it was put in the server.
func publishedLast() *server {
	c := lib.New()
	c.Env["a"] = "b"
	return &server{c}
}
`,
	}, "use")
}

// A map or slice that a method stores in a shared struct, or that a function of package slices gives back, is
// published too.
func TestPrivateCopyIsPublishedByACall(t *testing.T) {
	checkPackages(t, map[string]string{
		"lib/lib.go": `package lib

type C struct {
	Env   map[string]string
	Hosts []string
}

var Default = C{Env: map[string]string{}, Hosts: []string{"a", "b"}}
`,
		"use/use.go": `package use

import (
	"lib"
	"maps"
	"slices"
	"sync"
)

type Server struct {
	mu    sync.Mutex
	cfg   lib.C
	env   map[string]string
	hosts []string
}

func (s *Server) SetConfig(c lib.C)          { s.mu.Lock(); s.cfg = c; s.mu.Unlock() } // want SetConfig:"ownership summary"
func (s *Server) SetEnv(m map[string]string) { s.mu.Lock(); s.env = m; s.mu.Unlock() } // want SetEnv:"ownership summary"
func (s *Server) SetHosts(h []string)        { s.mu.Lock(); s.hosts = h; s.mu.Unlock() } // want SetHosts:"ownership summary"

type setter interface{ SetEnv(map[string]string) }

func setVia(s setter, m map[string]string) { s.SetEnv(m) }

func wholeStruct(s *Server) {
	c := lib.Default
	c.Env = maps.Clone(c.Env)
	s.SetConfig(c)
	c.Env["a"] = "b" // want "SAFE006"
}

func field(s *Server) {
	c := lib.Default
	c.Env = maps.Clone(c.Env)
	s.SetEnv(c.Env)
	c.Env["a"] = "b" // want "SAFE006"
}

func byInterface(s *Server) {
	c := lib.Default
	c.Env = maps.Clone(c.Env)
	setVia(s, c.Env)
	c.Env["a"] = "b" // want "SAFE006"
}

func clipped(s *Server) {
	c := lib.Default
	c.Hosts = slices.Clone(c.Hosts)
	s.SetHosts(slices.Clip(c.Hosts))
	c.Hosts[0] = "b" // want "SAFE006"
}

func chunked(s *Server) [][]string {
	c := lib.Default
	c.Hosts = slices.Clone(c.Hosts)
	parts := slices.Collect(slices.Chunk(c.Hosts, 2))
	s.SetHosts(parts[0])
	c.Hosts[0] = "b" // want "SAFE006"
	return nil
}

func cloned(s *Server) {
	c := lib.Default
	c.Env = maps.Clone(c.Env)
	c.Hosts = slices.Clone(c.Hosts)
	s.SetEnv(maps.Clone(c.Env))
	s.SetHosts(slices.Clone(c.Hosts))
	slices.Sort(c.Hosts)
	println(len(slices.Sorted(maps.Keys(c.Env))))
	c.Env["a"] = "b"
	c.Hosts[0] = "b"
}
`,
	}, "use")
}
