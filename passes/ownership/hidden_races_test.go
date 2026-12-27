package ownership_test

import (
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

func runFiles(t *testing.T, files map[string]string, pkgs ...string) {
	t.Helper()
	dir, cleanup, err := analysistest.WriteFiles(files)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, pkgs...)
}

// TestFrozenRangedMap: what (*sync.Map).Range hands its callback is memory of the frozen value.
func TestFrozenRangedMap(t *testing.T) {
	const pool = `package pool

import "sync"

type Item struct{ N int }

type notFound struct{ n int }

func (*notFound) Error() string { return "" }

type Registry struct{ m sync.Map }

type Server struct {
	name string
	list []*Item
	m    sync.Map
	mp   *sync.Map
	reg  *Registry
	err  error
}

//gosree:frozen
func New() *Server { // want New:"ownership summary"
	s := &Server{name: "a", list: []*Item{{}}, mp: &sync.Map{}, reg: &Registry{}, err: &notFound{}}
	s.m.Store("a", &Item{})
	return s
}

func bump(i *Item) { i.N++ }

func (s *Server) visit(_, v any) bool { v.(*Item).N++; return true }

func (s *Server) InLiteral()    { s.m.Range(func(_, v any) bool { v.(*Item).N++; return true }) }
func (s *Server) ByHelper()     { s.m.Range(func(_, v any) bool { bump(v.(*Item)); return true }) }
func (s *Server) ByMethod()     { s.m.Range(s.visit) }
func (s *Server) InLoop()       { for _, v := range s.m.Range { v.(*Item).N++ } }
func (s *Server) Key()          { s.m.Range(func(k, _ any) bool { k.(*Item).N++; return true }) }
func (s *Server) Later()        { var it *Item; s.m.Range(func(_, v any) bool { it = v.(*Item); return false }); it.N++ }
func (s *Server) Given(f func(k, v any) bool) { s.m.Range(f) }
func (s *Server) ByPointer()    { s.mp.Range(func(_, v any) bool { v.(*Item).N++; return true }) }
func (s *Server) InRegistry()   { s.reg.m.Range(func(_, v any) bool { v.(*Item).N++; return true }) }
func (s *Server) Err()          { s.err.(*notFound).n++ }
func (s *Server) ErrOK()        { if e, ok := s.err.(*notFound); ok { e.n++ } }

func (s *Server) Reads() (n int) { s.m.Range(func(_, v any) bool { n += v.(*Item).N; return true }); return n }
func (s *Server) ReadsLoop() (n int) { for _, v := range s.m.Range { n += v.(*Item).N }; return n }
func (s *Server) ReadsErr() string { return s.err.Error() + s.name }
`
	main := `package main

import (
	"sync"

	"pool"
)

`
	call := func(m, args, want string) string {
		return "func f" + m + "() {\n\tvar wg sync.WaitGroup\n\ts := pool.New()\n\twg.Go(func() { s." + m + "(" + args + ") })\n\ts." + m + "(" + args + ")" + want + "\n\twg.Wait()\n}\n\n"
	}
	for _, m := range []string{"InLiteral", "ByHelper", "ByMethod", "InLoop", "Key", "Later", "ByPointer", "InRegistry", "Err", "ErrOK"} {
		main += call(m, "", " // want \"SAFE003\"")
	}
	main += call("Given", "nil", " // want \"SAFE003\"")
	for _, m := range []string{"Reads", "ReadsLoop", "ReadsErr"} {
		main += call(m, "", "")
	}
	runFiles(t, map[string]string{"pool/pool.go": pool, "main/main.go": main + "func main() {}\n"}, "main")
}

// TestWriteBehindAcceptedVariable: a write that may go to a variable whose writes a directive accepts, or to another
// one, is reported for the other.
func TestWriteBehindAcceptedVariable(t *testing.T) {
	runFiles(t, map[string]string{
		"lib/lib.go": `package lib

type P struct{ N int }

var over = map[string]*P{} //gosree:unsafe(SAFE006) test seam
var def = &P{}

func Pick(k string) *P { // want Pick:"ownership summary"
	if p := over[k]; p != nil {
		return p
	}
	return def
}

var seam = &P{} //gosree:unsafe(SAFE006) test seam

func Seam() *P { return seam } // want Seam:"ownership summary"
`,
		"main/main.go": `package main

import "lib"

type P struct{ N int }

func set(p *P) { p.N = 1 }

var over = map[string]*P{} //gosree:unsafe(SAFE006) test seam
var env = map[string]*P{}  //gosree:unsafe(SAFE006) test seam
var one = &P{}             //gosree:unsafe(SAFE006) test seam
var def = &P{}             // want "SAFE006"
var def2 = &P{}            // want "SAFE006"
var def3 = &P{}            // want "SAFE006"

func pick(k string) *P {
	if p := over[k]; p != nil {
		return p
	}
	if p := env[k]; p != nil {
		return p
	}
	return def
}

func do(k string) { pick(k).N++ }

func plain(b bool) {
	p := one
	if b {
		p = def2
	}
	p.N++
}

func byHelper(b bool) {
	p := one
	if b {
		p = def3
	}
	set(p)
}

func other(k string) { lib.Pick(k).N++ } // want "SAFE006"
func accepted()      { lib.Seam().N++ }

func main() {
	for range 3 {
		go func() { do("a"); plain(true); byHelper(true); other("a"); accepted() }()
	}
}
`}, "lib", "main")
}

// TestGuardedInFilledResult: a result that a literal, called where it is written, fills with guarded memory
// takes it out of the lock.
func TestGuardedInFilledResult(t *testing.T) {
	runFiles(t, map[string]string{
		"conf/conf.go": `package conf

type View struct {
	Labels map[string]int
	N      int
}

type Config struct{ Labels map[string]int }

func (c *Config) View() *View { v := &View{}; func() { v.Labels = c.Labels }(); return v } // want View:"ownership summary"
func (c *Config) Outer() *View { return c.View() } // want Outer:"ownership summary"
func (c *Config) Count() *View { v := &View{}; func() { v.N = len(c.Labels) }(); return v } // want Count:"ownership summary"
`,
		"a/a.go": `package a

import (
	"conf"
	"slices"
	"sync"
)

type View struct {
	Labels map[string]int
	N      int
	Tags   []string
	More   []string
}

type Config struct {
	Labels map[string]int
	Tags   []string
}

type G struct {
	mu    sync.Mutex
	cfg   *Config      //gosree:guarded_by mu
	other *conf.Config //gosree:guarded_by mu
}

func (c *Config) view() *View { v := &View{}; func() { v.Labels = c.Labels }(); return v }
func (c *Config) named() (v *View) { v = &View{}; func() { v.Labels = c.Labels }(); return }
func (c *Config) whole() *View { var v *View; func() { v = &View{Labels: c.Labels} }(); return v }
func (c *Config) nested() *View { v := &View{}; func() { func() { v.Labels = c.Labels }() }(); return v }
func (c *Config) arg() *View { v := &View{}; func(d *View) { d.Labels = c.Labels }(v); return v }
func (c *Config) outer() *View { return c.view() }
func (c *Config) inMap() map[string]map[string]int { m := map[string]map[string]int{}; func() { m["a"] = c.Labels }(); return m }

func (c *Config) cloned() *View { v := &View{}; func() { v.Tags = slices.Clone(c.Tags); v.More = append([]string(nil), c.Tags...) }(); return v }
func (c *Config) counted() *View { v := &View{}; func() { v.N = len(c.Labels) }(); return v }
func (c *Config) aside() *View {
	v := &View{}
	func() { l := c.Labels; v.N = len(l) }()
	return v
}

func (g *G) View() *View   { g.mu.Lock(); defer g.mu.Unlock(); return g.cfg.view() }   // want View:"ownership summary" "SAFE009"
func (g *G) Named() *View  { g.mu.Lock(); defer g.mu.Unlock(); return g.cfg.named() }  // want Named:"ownership summary" "SAFE009"
func (g *G) Whole() *View  { g.mu.Lock(); defer g.mu.Unlock(); return g.cfg.whole() }  // want Whole:"ownership summary" "SAFE009"
func (g *G) Nested() *View { g.mu.Lock(); defer g.mu.Unlock(); return g.cfg.nested() } // want Nested:"ownership summary" "SAFE009"
func (g *G) Arg() *View    { g.mu.Lock(); defer g.mu.Unlock(); return g.cfg.arg() }    // want Arg:"ownership summary" "SAFE009"
func (g *G) Outer() *View  { g.mu.Lock(); defer g.mu.Unlock(); return g.cfg.outer() }  // want Outer:"ownership summary" "SAFE009"
func (g *G) InMap() map[string]map[string]int { g.mu.Lock(); defer g.mu.Unlock(); return g.cfg.inMap() } // want InMap:"ownership summary" "SAFE009"
func (g *G) Far() *conf.View      { g.mu.Lock(); defer g.mu.Unlock(); return g.other.View() }  // want Far:"ownership summary" "SAFE009"
func (g *G) FarOuter() *conf.View { g.mu.Lock(); defer g.mu.Unlock(); return g.other.Outer() } // want FarOuter:"ownership summary" "SAFE009"

func (g *G) Cloned() *View  { g.mu.Lock(); defer g.mu.Unlock(); return g.cfg.cloned() } // want Cloned:"ownership summary"
func (g *G) Counted() *View { g.mu.Lock(); defer g.mu.Unlock(); return g.cfg.counted() } // want Counted:"ownership summary"
func (g *G) Aside() *View   { g.mu.Lock(); defer g.mu.Unlock(); return g.cfg.aside() } // want Aside:"ownership summary"
func (g *G) FarCount() *conf.View { g.mu.Lock(); defer g.mu.Unlock(); return g.other.Count() } // want FarCount:"ownership summary"
`}, "a")
}
