package ownership_test

import (
	"fmt"
	"maps"
	"slices"
	"strings"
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

// frozenCase is a method of a frozen value that main and a goroutine call at the same time.
type frozenCase struct{ body, more string }

// runFrozen checks that the calls of races are reported, and those of reads are not.
func runFrozen(t *testing.T, races, reads map[string]frozenCase) {
	t.Helper()
	const lib = `package lib

import (
	"errors"
	"fmt"
	"log"
)

type NF struct{ N int }

func (*NF) Error() string { return "" }
func (x *NF) Bump()       { x.N++ }

type Wrapped struct{ Err error }

func (w *Wrapped) Error() string { return fmt.Sprint(w.Err) }
func (w *Wrapped) Unwrap() error { return w.Err }

func Inc(e error)                  { e.(*NF).N++ }
func IncAny(a ...any)              { for _, x := range a { if e, ok := x.(*NF); ok { e.N++ } } }
func As(e error) *NF               { x, _ := e.(*NF); return x }
func Pass(e error) error           { return e }
func Run(f func() error)           { f().(*NF).N++ }
func Do(f func() error) error      { if err := f(); err != nil { return err }; return nil }
func Wrap(e error) error           { return &Wrapped{e} }
func Log(e error)                  { log.Println("x", e) }
func Logf(f string, a ...any)      { log.Printf(f, a...) }
func IsNF(e error) bool            { var x *NF; return errors.As(e, &x) && x.N > 0 }
`
	const head = `package pool

import (
	"bytes"
	"errors"
	"fmt"
	"lib"
	"log"
	"log/slog"
	"net"
	"os"
	"reflect"
	"sync"
	"sync/atomic"
)

type NF = lib.NF
type Item struct{ N int }
type In struct {
	e error
	n int
}
type W struct{ err error }

func (w *W) Err() error { return w.err }

type Server struct {
	name string
	list []*Item
	err  error
	errs []error
	em   map[string]error
	in   In
	ins  []In
	w    *W
	p    *atomic.Pointer[Item]
	ps   *atomic.Pointer[string]
	mp   *sync.Map
	maps []*sync.Map
	ms   map[string]map[string]*sync.Map
	av   *atomic.Value
	log  *log.Logger
	logs map[string]*log.Logger
	typ  reflect.Type
}

//gosree:frozen
func New() *Server {
	m := &sync.Map{}
	m.Store("a", &Item{})
	p, ps, av, str := &atomic.Pointer[Item]{}, &atomic.Pointer[string]{}, &atomic.Value{}, "a"
	p.Store(&Item{})
	ps.Store(&str)
	av.Store(&Item{})
	return &Server{
		name: "a", err: &NF{}, errs: []error{&NF{}}, em: map[string]error{"a": &NF{}}, in: In{e: &NF{}}, ins: []In{{e: &NF{}}},
		w: &W{err: &NF{}}, p: p, ps: ps, mp: m, maps: []*sync.Map{m},
		ms: map[string]map[string]*sync.Map{"a": {"a": m}}, av: av, log: log.New(os.Stderr, "", 0),
		logs: map[string]*log.Logger{"a": log.Default()}, typ: reflect.TypeOf(1),
	}
}

func (s *Server) getErr() error            { return s.err }
func (s *Server) getErr2() (int, error)    { return 1, s.err }
func (s *Server) getMap() (*sync.Map, error) { return s.mp, nil }
func (s *Server) check() error             { if s.err != nil { return fmt.Errorf("x: %w", s.err) }; return nil }

var (
	_ = errors.New
	_ = slog.Info
	_ net.Error
	_ bytes.Buffer
)

`
	pool, main := head, "package main\n\nimport (\n\t\"sync\"\n\n\t\"pool\"\n)\n\n"
	add := func(cases map[string]frozenCase, want string) {
		for _, name := range slices.Sorted(maps.Keys(cases)) {
			c := cases[name]
			pool += c.more + "\nfunc (s *Server) " + name + "() { " + c.body + " }\n"
			main += "func f" + name + "() {\n\tvar wg sync.WaitGroup\n\ts := pool.New()\n\twg.Go(func() { s." + name + "() })\n\ts." + name + "()" + want + "\n\twg.Wait()\n}\n\n"
		}
	}
	add(races, " // want \"SAFE003\"")
	add(reads, "")
	runFiles(t, map[string]string{"lib/lib.go": lib, "pool/pool.go": pool, "main/main.go": main + "func main() {}\n"}, "main")
}

// TestFrozenError: an error of a frozen value is memory of it wherever it goes, and is written where it is asserted to
// be of a type that can be. The race detector convicts each program of the first list.
func TestFrozenError(t *testing.T) {
	runFrozen(t, map[string]frozenCase{
		"As":           {`var x *NF; if errors.As(s.err, &x) { x.N++ }`, ``},
		"AsHelper":     {`if x := asHelper(s.err); x != nil { x.N++ }`, `func asHelper(e error) *NF { var x *NF; errors.As(e, &x); return x }`},
		"AsGeneric":    {`if x := asGeneric[*NF](s.err); x != nil { x.N++ }`, `func asGeneric[T error](e error) (x T) { errors.As(e, &x); return x }`},
		"AsType":       {`if x, ok := errors.AsType[*NF](s.err); ok { x.N++ }`, ``},
		"Helper":       {`inc(s.err)`, `func inc(e error) { e.(*NF).N++ }`},
		"HelperOK":     {`incOK(s.err)`, `func incOK(e error) { if x, ok := e.(*NF); ok { x.N++ } }`},
		"Recursive":    {`incRec(s.err, 3)`, `func incRec(e error, n int) { if n > 0 { incRec(e, n-1); return }; e.(*NF).N++ }`},
		"Generic":      {`conv[*NF](s.err).N++`, `func conv[T error](e error) T { return e.(T) }`},
		"Literal":      {`func(e error) { e.(*NF).N++ }(s.err)`, ``},
		"Deferred":     {`defer func(e error) { e.(*NF).N++ }(s.err)`, ``},
		"Captured":     {`e := s.err; f := func() { e.(*NF).N++ }; f(); f()`, ``},
		"Getter":       {`s.getErr().(*NF).N++`, ``},
		"Getter2":      {`_, e := s.getErr2(); e.(*NF).N++`, ``},
		"MethodExpr":   {`f := (*Server).getErr; f(s).(*NF).N++`, ``},
		"Inner":        {`s.w.Err().(*NF).N++`, ``},
		"InSlice":      {`for _, i := range s.ins { i.e.(*NF).N++ }`, ``},
		"InStruct":     {`c := s.in; c.e.(*NF).N++`, ``},
		"Any":          {`var a any = s.err; a.(*NF).N++`, ``},
		"AnyStruct":    {`var a any = s.in; a.(In).e.(*NF).N++`, ``},
		"LocalSlice":   {`l := []error{s.err}; l[0].(*NF).N++`, ``},
		"LocalStruct":  {`x := struct{ e error }{s.err}; x.e.(*NF).N++`, ``},
		"LocalMap":     {`m := map[string]any{}; m["a"] = s.err; m["a"].(*NF).N++`, ``},
		"LocalKey":     {`for e := range map[error]int{s.err: 1} { e.(*NF).N++ }`, ``},
		"Appended":     {`l := append([]error(nil), s.errs...); l[0].(*NF).N++`, ``},
		"Copied":       {`l := make([]error, 1); copy(l, s.errs); l[0].(*NF).N++`, ``},
		"MapOK":        {`if e, ok := s.em["a"]; ok { e.(*NF).N++ }`, ``},
		"Returned":     {`run(func() error { return s.err })`, `func run(f func() error) { f().(*NF).N++ }`},
		"Wrapped":      {`errors.Unwrap(fmt.Errorf("%w", s.err)).(*NF).N++`, ``},
		"Joined":       {`errors.Join(s.err).(interface{ Unwrap() []error }).Unwrap()[0].(*NF).N++`, ``},
		"Bumped":       {`s.err.(interface{ Bump() }).Bump()`, ``},
		"Kept":         {`last = s.err`, `var last error`},
		"Started":      {`c := make(chan int); go func(e error) { e.(*NF).N++; close(c) }(s.err); <-c`, ``},
		"Far":          {`lib.Inc(s.err)`, ``},
		"FarAny":       {`lib.IncAny(s.err)`, ``},
		"FarAs":        {`lib.As(s.err).N++`, ``},
		"FarPass":      {`lib.Pass(s.err).(*NF).N++`, ``},
		"FarRun":       {`lib.Run(func() error { return s.err })`, ``},
		"FarDo":        {`lib.Do(s.getErr).(*NF).N++`, ``},
		"FarWrap":      {`errors.Unwrap(lib.Wrap(s.err)).(*NF).N++`, ``},
		"FarField":     {`w := &lib.Wrapped{Err: s.err}; w.Unwrap().(*NF).N++`, ``},
		"MapsAppended": {`l := append([]*sync.Map(nil), s.maps...); l[0].Range(func(_, v any) bool { v.(*Item).N++; return true })`, ``},
		"MapGetter":    {`m, err := s.getMap(); if err == nil { v, _ := m.Load("a"); v.(*Item).N++ }`, ``},
		"MapOfMapOK":   {`if m, ok := s.ms["a"]["a"]; ok { v, _ := m.Load("a"); v.(*Item).N++ }`, ``},
		"Loaded":       {`s.p.Load().N++`, ``},
		"LoadedString": {`*s.ps.Load() = "x"`, ``},
		"Assigned":     {`var err error; func() { err = s.err }(); err.(*NF).N++`, ``},
		"AssignedArg":  {`var err error; func(e error) { err = e }(s.err); err.(*NF).N++`, ``},
		"AssignedIn":   {`var err error; f := func() { err = s.err }; g := func() { err.(*NF).N++ }; f(); g()`, ``},
		"AssignedOut":  {`assigned(s).(*NF).N++`, `func assigned(s *Server) (err error) { func() { err = s.err }(); return err }`},
		"Sent":         {`c := make(chan error, 1); c <- s.err; (<-c).(*NF).N++`, ``},
		"SentOK":       {`c := make(chan error, 1); c <- s.err; close(c); if e, ok := <-c; ok { e.(*NF).N++ }`, ``},
		"SentWrapped":  {`c := make(chan error, 1); c <- fmt.Errorf("%w", s.err); errors.Unwrap(<-c).(*NF).N++`, ``},
		"SentRange":    {`c := make(chan error, 9); for _, e := range s.errs { c <- e }; close(c); for e := range c { e.(*NF).N++ }`, ``},
		"SentSelect":   {`c := make(chan error, 1); c <- s.err; select { case e := <-c: e.(*NF).N++; default: }`, ``},
		"SentCaptured": {`c := make(chan error, 1); defer func() { (<-c).(*NF).N++ }(); c <- s.err`, ``},
		"SentAlias":    {`c := make(chan error, 1); var r <-chan error = c; c <- s.err; (<-r).(*NF).N++`, ``},
		"SentAway":     {`c := make(chan error, 1); c <- s.err; receive(c)`, `func receive(c chan error) { (<-c).(*NF).N++ }`},
		"SentInSlice":  {`c := make(chan error, 1); l := []chan error{c}; c <- s.err; (<-l[0]).(*NF).N++`, ``},
		"SentReturned": {`(<-sent(s)).(*NF).N++`, `func sent(s *Server) chan error { c := make(chan error, 1); c <- s.err; return c }`},
		"Panicked":     {`defer func() { recover().(*NF).N++ }(); panic(s.err)`, ``},
	}, map[string]frozenCase{
		"ReadAs":          {`var x *NF; if errors.As(s.err, &x) { _ = x.N }`, ``},
		"ReadAsNet":       {`var ne net.Error; if errors.As(s.err, &ne) { _ = ne.Timeout() }`, ``},
		"ReadAsType":      {`if x, ok := errors.AsType[*NF](s.err); ok { _ = x.N }`, ``},
		"Asserted":        {`if x, ok := s.err.(*NF); ok { _ = x.N }`, ``},
		"Net":             {`if ne, ok := s.err.(net.Error); ok { _ = ne.Timeout() }`, ``},
		"Stringer":        {`if x, ok := s.err.(fmt.Stringer); ok { _ = x.String() }`, ``},
		"Code":            {`if x, ok := s.err.(interface{ Code() int }); ok { _ = x.Code() }`, ``},
		"Unwraps":         {`for e := s.err; e != nil; { u, ok := e.(interface{ Unwrap() error }); if !ok { break }; e = u.Unwrap() }`, ``},
		"Is":              {`for _, e := range s.errs { if errors.Is(e, s.err) { return } }`, ``},
		"Checked":         {`if err := s.check(); err != nil { fmt.Println("a", err) }`, ``},
		"Logged":          {`log.Printf("%v %d", s.err, s.in.n); slog.Error("a", "err", s.err); slog.Default().With("e", s.err).Info("x")`, ``},
		"JoinedAll":       {`_ = errors.Join(s.errs...)`, ``},
		"Strings":         {`var l []string; for k, e := range s.em { l = append(l, k+e.Error()) }; _ = l`, ``},
		"Holder":          {`x := In{s.err, 1}; x.n++; x.e = nil; _ = x`, ``},
		"FarLog":          {`lib.Log(s.err)`, ``},
		"FarLogf":         {`lib.Logf("%v", s.err)`, ``},
		"FarIs":           {`_ = lib.IsNF(s.err)`, ``},
		"ReadAssigned":    {`var err error; func() { err = s.err }(); if err != nil { fmt.Println(err.Error()) }`, ``},
		"ReadAssignedRec": {`var err error; func() { defer func() { if r := recover(); r != nil { err = fmt.Errorf("%v", r) } }(); err = s.err }(); _ = err`, ``},
		"ReadAssignedArg": {`var err error; func(e error) { err = e }(s.err); _ = err.(*NF).N`, ``},
		"ReadSent":        {`c := make(chan error, 1); c <- s.err; fmt.Println((<-c).Error())`, ``},
		"ReadSentWrapped": {`c := make(chan error, 1); c <- fmt.Errorf("a: %w", s.err); fmt.Println((<-c).Error())`, ``},
		"ReadSentRange":   {`c := make(chan error, 9); for _, e := range s.errs { c <- e }; close(c); for e := range c { _ = e.(*NF).N }`, ``},
		"FarChecked":      {`if err := lib.Do(s.check); err != nil { log.Print(err) }`, ``},
		"Logger":          {`s.log.Println("a"); s.log.Printf("a %d", 1); _ = s.log.Prefix(); s.logs["a"].Print("a")`, ``},
		"ReadPointer":     {`_ = s.p.Load().N; _ = s.p.Load() == nil; _ = s.ps.Load()`, ``},
		"ReadMap":         {`v, _ := s.mp.Load("a"); _ = v.(*Item).N; if m := s.ms["a"]["x"]; m != nil { _, _ = m.Load("a") }`, ``},
		"ReadValue":       {`_ = s.av.Load().(*Item).N`, ``},
		"Type":            {`_ = s.typ.Name(); if s.typ.Kind() == reflect.Struct { _ = s.typ.Field(0) }; _ = s.typ.ConvertibleTo(s.typ)`, ``},
	})
}

// TestFrozenErrorWrittenHere: a goroutine only reads the frozen value, and the function that started it writes to
// memory that an error, a sync.Map or an atomic pointer of the value leads to. The race detector convicts each program
// of the first list.
func TestFrozenErrorWrittenHere(t *testing.T) {
	src := `package main

import (
	"errors"
	"fmt"
	"log"
	"slices"
	"sync"
	"sync/atomic"
)

type E struct{ n int }

func (*E) Error() string { return "" } // want Error:"ownership summary"

type Server struct {
	err  error
	errs []error
	em   map[string]error
	mp   *sync.Map
	maps []*sync.Map
	p    *atomic.Pointer[E]
	av   *atomic.Value
}

//gosree:frozen
func New() *Server { // want New:"ownership summary" New:"frozen"
	mp, p, av := &sync.Map{}, &atomic.Pointer[E]{}, &atomic.Value{}
	mp.Store("a", &E{})
	p.Store(&E{})
	av.Store(&E{})
	return &Server{err: &E{}, errs: []error{&E{}}, em: map[string]error{"a": &E{}}, mp: mp, maps: []*sync.Map{mp}, p: p, av: av}
}

var last error // want "SAFE006"

func inc(e error)               { e.(*E).n++ }
func (s *Server) getErr() error { return s.err }
func (s *Server) getMap() *sync.Map { return s.mp }
func (s *Server) bump()         { s.err.(*E).n++ }
func (s *Server) check() error  { if s.err != nil { return errors.New("x") }; return nil }
func (s *Server) read() int {
	n := s.err.(*E).n + s.errs[0].(*E).n + s.em["a"].(*E).n + s.av.Load().(*E).n
	s.mp.Range(func(_, v any) bool { n += v.(*E).n; return true })
	if p := s.p.Load(); p != nil { n += p.n }
	return n
}

`
	writes := []string{
		`s.err.(*E).n++`,
		`inc(s.err)`,
		`s.bump()`,
		`s.getErr().(*E).n++`,
		`var x *E; if errors.As(s.err, &x) { x.n++ }`,
		`if x, ok := errors.AsType[*E](s.err); ok { x.n++ }`,
		`errors.Join(s.err).(interface{ Unwrap() []error }).Unwrap()[0].(*E).n++`,
		`e := s.err; func() { e.(*E).n++ }()`,
		`var e error; func() { e = s.err }(); e.(*E).n++`,
		`x := func() error { return s.err }(); x.(*E).n++`,
		`func(e error) { e.(*E).n++ }(s.err)`,
		`x := struct{ e error }{s.err}; x.e.(*E).n++`,
		`for _, e := range s.errs { e.(*E).n++ }`,
		`for _, e := range slices.All(s.errs) { e.(*E).n++ }`,
		`for _, e := range s.em { e.(*E).n++ }`,
		`l := make([]error, 1); copy(l, s.errs); l[0].(*E).n++`,
		`last = s.err; inc(last)`,
		`v, _ := s.mp.Load("a"); v.(*E).n++`,
		`v, _ := s.maps[0].Load("a"); v.(*E).n++`,
		`v, _ := s.getMap().Load("a"); v.(*E).n++`,
		`l := make([]*sync.Map, 1); copy(l, s.maps); v, _ := l[0].Load("a"); v.(*E).n++`,
		`func() { v, _ := s.mp.Load("a"); v.(*E).n++ }()`,
		`s.mp.Range(func(_, v any) bool { v.(*E).n++; return true })`,
		`for _, v := range s.mp.Range { v.(*E).n++ }`,
		`s.p.Load().n++`,
		`f := s.p.Load; f().n++`,
		`s.av.Load().(*E).n++`,
	}
	reads := []string{
		`fmt.Println(s.err)`,
		`if err := s.check(); err != nil { log.Print(err) }`,
		`e := s.err; _ = e.Error()`,
		`var e error; func() { e = s.err }(); fmt.Println(e)`,
		`func(e error) { fmt.Println(e) }(s.err)`,
		`defer func() { fmt.Println(s.err) }()`,
		`var x *E; if errors.As(s.err, &x) { fmt.Println(x.n) }`,
		`for _, e := range s.errs { if errors.Is(e, s.err) { break } }`,
		`x := struct { e error; n int }{e: s.err}; x.n = 3; fmt.Println(x.n, x.e)`,
		`v, _ := s.mp.Load("a"); fmt.Println(v.(*E).n)`,
		`s.mp.Range(func(_, v any) bool { fmt.Println(v.(*E).n); return true })`,
		`for _, v := range s.mp.Range { fmt.Println(v.(*E).n) }`,
		`for _, m := range s.maps { if _, ok := m.Load("a"); ok { break } }`,
		`if p := s.p.Load(); p != nil { fmt.Println(p.n) }`,
		`fmt.Println(s.av.Load().(*E).n)`,
	}
	for i, list := range [][]string{writes, reads} {
		for j, body := range list {
			want := ` // want "SAFE003"`
			if strings.Contains(body, "Load") {
				want += ` "SAFE005"`
			}
			if i == 1 {
				want = ""
			}
			src += fmt.Sprintf("func f%d_%d() {\n\tvar wg sync.WaitGroup\n\ts := New()\n\twg.Go(func() { _ = s.read() })\n\t%s%s\n\twg.Wait()\n}\n\n", i, j, body, want)
		}
	}
	runFiles(t, map[string]string{"main/main.go": src + "func main() {}\n"}, "main")
}

// TestFrozenConvertedHere: an error or a sync.Map of a frozen value is followed also where it comes out of a field of a
// type that need not be safe to share, by an assertion or a conversion, in the function that starts the goroutine. The
// race detector convicts each program of the first list but the one with defer, whose write comes after the Wait.
func TestFrozenConvertedHere(t *testing.T) {
	src := `package main

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
)

type Coder interface {
	error
	Code() int
}

type E struct{ n int }

func (*E) Error() string { return "" } // want Error:"ownership summary"
func (*E) Code() int     { return 1 }  // want Code:"ownership summary"

type Held struct{ err error }

type Server struct {
	code  Coder
	codes []Coder
	p     *E
	a     any
	held  any
	items any
	errs  []error
	arr   [1]error
	mp    sync.Map
	at    atomic.Pointer[E]
}

//gosree:frozen
func New() *Server { // want New:"ownership summary" New:"frozen"
	m := &sync.Map{}
	m.Store("a", &E{})
	s := &Server{code: &E{}, codes: []Coder{&E{}}, p: &E{}, a: &E{}, held: Held{&E{}}, items: m, errs: []error{&E{}}, arr: [1]error{&E{}}}
	s.mp.Store("a", &E{})
	s.at.Store(&E{})
	return s
}

func inc(e error) { var x *E; if errors.As(e, &x) { x.n++ } }
func get(e error) int { return e.(*E).n }
func (s *Server) read() int {
	v, _ := s.items.(*sync.Map).Load("a")
	w, _ := s.mp.Load("a")
	return s.code.(*E).n + s.codes[0].(*E).n + s.p.n + s.a.(*E).n + s.held.(Held).err.(*E).n + v.(*E).n + w.(*E).n + s.at.Load().n + s.errs[0].(*E).n + s.arr[0].(*E).n
}

`
	writes := []string{
		`inc(s.code)`,
		`var e error = s.code; e.(*E).n++`,
		`var x *E; if errors.As(s.code, &x) { x.n++ }`,
		`for _, e := range s.codes { inc(e) }`,
		`l := []error{s.code}; inc(l[0])`,
		`inc(s.p)`,
		`var e error; if s.a != nil { e = s.p }; e.(*E).n++`,
		`var e error = &E{}; if s.p != nil { e = s.p }; inc(e)`,
		`var e error; for _, p := range []*E{s.p} { e = p }; inc(e)`,
		`var e error; if s.a != nil { e = s.p }; l := []error{e}; inc(l[0])`,
		`inc(s.a.(error))`,
		`if e, ok := s.a.(error); ok { inc(e) }`,
		`switch e := s.a.(type) { case error: inc(e) }`,
		`inc(s.held.(Held).err)`,
		`go inc(s.code)`,
		`defer inc(s.code)`,
		`c := make(chan error, 1); c <- s.code; inc(<-c)`,
		`v, _ := s.items.(*sync.Map).Load("a"); v.(*E).n++`,
		`if m, ok := s.items.(*sync.Map); ok { v, _ := m.Load("a"); v.(*E).n++ }`,
		`s.items.(*sync.Map).Range(func(_, v any) bool { v.(*E).n++; return true })`,
		`v, _ := s.mp.Load("a"); v.(*E).n++`,
		`p := &s.at; p.Load().n++`,
		`l := append([]error(nil), s.errs...); inc(l[0])`,
		`l := [1]error(s.errs); inc(l[0])`,
		`l := s.arr[:]; inc(l[0])`,
		`p := &s.arr[0]; inc(*p)`,
	}
	reads := []string{
		`_ = get(s.code)`,
		`for _, e := range s.codes { _ = get(e) }`,
		`var e error; if s.a != nil { e = s.p }; if e != nil { println(get(e), e.Error()) }`,
		`if e, ok := s.a.(error); ok { fmt.Println(e.Error()) }`,
		`_ = get(s.held.(Held).err)`,
		`v, _ := s.items.(*sync.Map).Load("a"); fmt.Println(v.(*E).n)`,
		`s.items.(*sync.Map).Range(func(_, v any) bool { fmt.Println(v.(*E).n); return true })`,
		`p := &s.arr[0]; fmt.Println((*p).Error())`,
		`c := make(chan error, 1); c <- s.code; _ = get(<-c)`,
		`c := make(chan error); go func() { c <- s.errs[0] }(); fmt.Println(<-c)`,
	}
	for i, list := range [][]string{writes, reads} {
		for j, body := range list {
			want := ` // want "SAFE003"`
			if strings.Contains(body, "Load") {
				want += ` "SAFE005"`
			}
			if i == 1 {
				want = ""
			}
			src += fmt.Sprintf("func f%d_%d() {\n\tvar wg sync.WaitGroup\n\ts := New()\n\twg.Go(func() { _ = s.read() })\n\t%s%s\n\twg.Wait()\n}\n\n", i, j, body, want)
		}
	}
	runFiles(t, map[string]string{"main/main.go": src + "func main() {}\n"}, "main")
}

// TestFrozenLoadedWhileStored: to load from an atomic pointer or a sync.Map of a frozen value is a read, so a goroutine
// that writes to what it has stored there is reported where it writes, or where it hands the memory over.
func TestFrozenLoadedWhileStored(t *testing.T) {
	src := `package main

import (
	"lib"
	"sync"
	"sync/atomic"
)

type Server struct {
	mp *sync.Map
	p  *atomic.Pointer[lib.E]
}

//gosree:frozen
func New() *Server { // want New:"ownership summary" New:"frozen"
	return &Server{mp: &sync.Map{}, p: &atomic.Pointer[lib.E]{}}
}

func (s *Server) read() int {
	n := 0
	if e := s.p.Load(); e != nil { n += e.N }
	if v, ok := s.mp.Load("a"); ok { n += v.(*lib.E).N }
	return n
}

`
	for i, c := range []struct{ body, inBody, atRead string }{
		{`i := &lib.E{}; s.mp.Store("a", i); i.N++`, ` // want "SAFE003"`, ""},
		{`i := &lib.E{}; f := s.p.Store; f(i); i.N++`, ` // want "SAFE003"`, ""},
		{`i := &lib.E{}; j := i; func() { s.p.Store(i) }(); j.N++`, ` // want "SAFE003"`, ""},
		{`i := &lib.E{}; lib.Put(s.mp, i); i.N++`, "", ` // want "SAFE003"`},
		{`i := &lib.E{}; lib.PutP(s.p, i); i.N++`, "", ` // want "SAFE003"`},
		{`i := &lib.E{}; i.N++; s.p.Store(i)`, "", ""},
		{`for j := range 3 { s.mp.Store("a", &lib.E{N: j}) }`, "", ""},
	} {
		src += fmt.Sprintf("func (s *Server) store%d() {\n\t%s%s\n}\n\n", i, c.body, c.inBody)
		src += fmt.Sprintf("func f%d() {\n\tvar wg sync.WaitGroup\n\ts := New()\n\twg.Go(func() { s.store%d() })\n\t_ = s.read()%s\n\twg.Wait()\n}\n\n", i, i, c.atRead)
	}
	runFiles(t, map[string]string{"main/main.go": src + "func main() {}\n", "lib/lib.go": `package lib

import (
	"sync"
	"sync/atomic"
)

type E struct{ N int }

func Put(m *sync.Map, e *E)           { m.Store("a", e) }
func PutP(p *atomic.Pointer[E], e *E) { p.Store(e) }
`}, "main")
}

// TestFrozenErrorReturned: a goroutine that returns an error of the frozen value does not hand out the value.
func TestFrozenErrorReturned(t *testing.T) {
	runFiles(t, map[string]string{
		"pool/pool.go": `package pool

import "sync"

type E struct{ N int }

func (*E) Error() string { return "" }

type Server struct {
	List []*int
	Err  error
}

//gosree:frozen
func New() *Server { return &Server{Err: &E{}} }

type Group struct {
	wg   sync.WaitGroup
	once sync.Once
	err  error
}

func (g *Group) Go(f func() error) {
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		if err := f(); err != nil {
			g.once.Do(func() { g.err = err })
		}
	}()
}

func (g *Group) Wait() error { g.wg.Wait(); return g.err }
`,
		"main/main.go": `package main

import "pool"

func reads() {
	s := pool.New()
	var g pool.Group
	g.Go(func() error { return s.Err })
	_ = len(s.List)
	_ = s.Err.Error()
	_ = g.Wait()
}

func writes() {
	s := pool.New()
	var g pool.Group
	g.Go(func() error { s.Err.(*pool.E).N++; return s.Err })
	s.Err.(*pool.E).N++ // want "SAFE003"
	_ = g.Wait()
}

func main() { reads(); writes() }
`}, "main")
}

// TestGuardedInFilledResultForms: the ways a literal called in place puts guarded memory into a result, and copies,
// which are not that memory. The race detector convicts each program of the first list. Each is asked for in the
// package of the guarded field and through another one.
func TestGuardedInFilledResultForms(t *testing.T) {
	const types = `
type In struct{ Labels map[string]int }

type View struct {
	Labels map[string]int
	N      int
	Tags   []string
	Pin    *In
	L      []map[string]int
	MM     map[string]map[string]int
	Next   *View
}

func (v *View) Set(m map[string]int) { v.Labels = m }
func (v *View) SetTags(t []string)   { v.Tags = t }

type Config struct {
	Labels map[string]int
	Tags   []string
	MM     map[string]map[string]int
}

func fill(v *View, c *Config) { v.Labels = c.Labels }
func it(y func(int) bool)     { y(1) }

func With(m map[string]int) func(*View) { return func(v *View) { v.Labels = m } }

type setter interface{ Set(m map[string]int) }
type tagger interface{ SetTags(t []string) }
type adder interface{ AddTags(t []string) }
type labeler interface{ Get() map[string]int }
type filler interface{ FillView(v *View) }

func (v *View) AddTags(t []string)    { v.Tags = append(v.Tags, t...) }
func (c *Config) Get() map[string]int { return c.Labels }
func (c *Config) FillView(v *View)    { v.Labels = c.Labels }

func apply(s setter, m map[string]int)    { s.Set(m) }
func applyFar(v *View, m map[string]int)  { apply(v, m) }
func applyTags(t tagger, tags []string)   { t.SetTags(tags) }
func applyCopy(a adder, tags []string)    { a.AddTags(tags) }
func applyOption(v *View, o func(*View))  { o(v) }
func collect(v *View, c *Config)          { v.MM = maps.Collect(maps.All(c.MM)) }

func FillIn(v *View, c *Config)          { func() { v.Labels = c.Labels }() }
func fillFar(v *View, c *Config)         { FillIn(v, c) }
func fillPtr(v **View, c *Config)        { func() { *v = &View{Labels: c.Labels} }() }
func fillMap(m map[string]map[string]int, c *Config) { func() { m["a"] = c.Labels }() }
func fillRange(v *View, c *Config)       { for t := range slices.Values(c.Tags) { if t != "" { v.Labels = c.Labels } } }
func fillRec(v *View, c *Config, n int)  { if n > 0 { fillRec(v, c, n-1); return }; func() { v.Labels = c.Labels }() }
func (v *View) load(c *Config)           { func() { v.Labels = c.Labels }() }
func FillCopy(v *View, c *Config)        { func() { v.Tags = append([]string{}, c.Tags...); v.N = len(c.Labels) }() }
func fillGrown(v *View, c *Config)       { func() { v.Tags = append(v.Tags, c.Tags...) }() }

func (c *Config) two() (*View, error)      { v := &View{}; func() { v.Labels = c.Labels }(); return v, nil }
func (c *Config) one() *View               { v := &View{}; func() { v.Labels = c.Labels }(); return v }
func (c *Config) labels() (m map[string]int) { func() { m = c.Labels }(); return }
func (c *Config) copied() (*View, error)   { v := &View{}; func() { v.Tags = append([]string{}, c.Tags...) }(); return v, nil }

type Gen[T any] struct{ V T }

func mk[T any](t T) *Gen[T] { v := &Gen[T]{}; func() { v.V = t }(); return v }
func cp[M ~map[K]V, K comparable, V any](m M) M { o := M{}; for k, x := range m { o[k] = x }; return o }

func (c *Config) a(n int) *View { if n > 0 { return c.q(n) }; v := &View{}; func() { v.Labels = c.Labels }(); return v }
func (c *Config) q(n int) *View { return c.a(n - 1) }
func (c *Config) Z() *View      { return c.a(1) }

func (c *Config) r3(n int) *View { if n > 5 { return c.p3(n) }; return c.q3(n) }
func (c *Config) q3(n int) *View { if n > 2 { return c.r3(n - 1) }; return c.p3(n) }
func (c *Config) p3(n int) *View { if n > 1 { return c.q3(n - 1) }; v := &View{}; func() { v.Labels = c.Labels }(); return v }
`
	filled := []string{
		`v := &View{}; func() { v.Set(c.Labels) }(); return v`,
		`v := &View{}; func() { fill(v, c) }(); return v`,
		`v := &View{L: make([]map[string]int, 1)}; func() { copy(v.L, []map[string]int{c.Labels}) }(); return v`,
		`v := &View{MM: map[string]map[string]int{}}; func() { maps.Copy(v.MM, c.MM) }(); return v`,
		`v := &View{MM: map[string]map[string]int{}}; func() { maps.Insert(v.MM, maps.All(c.MM)) }(); return v`,
		`v := &View{}; func() { v.L = slices.Collect(maps.Values(c.MM)) }(); return v`,
		`v := &View{}; func() { v.MM = maps.Clone(c.MM) }(); return v`,
		`v := &View{}; for i := range it { _ = i; v.Labels = c.Labels }; return v`,
		`v := &View{}; func() { for i := range it { _ = i; v.Labels = c.Labels } }(); return v`,
		`v := &View{}; for range it { v.Set(c.Labels) }; return v`,
		`v := &View{}; v.Labels = func() map[string]int { return c.Labels }(); return v`,
		`v := &View{}; m, _ := func() (map[string]int, error) { return c.Labels, nil }(); v.Labels = m; return v`,
		`v := &View{}; v.Labels = func() *Config { return c }().Labels; return v`,
		`v := &View{}; v.Set(func() map[string]int { return c.Labels }()); return v`,
		`v := &View{}; l := []map[string]int{c.Labels}; func() { v.L = l }(); return v`,
		`v := &View{}; p := &In{Labels: c.Labels}; func() { v.Pin = p }(); return v`,
		`v := &View{}; func() { t := []string{}; if len(c.Tags) > 1 { t = c.Tags }; v.Tags = append(t, "x") }(); return v`,
		`v := &View{Tags: c.Tags}; func() { v.Tags = append(v.Tags[:1], "z") }(); return v`,
		`v := &View{}; w := v; w.Tags = c.Tags; func() { v.Tags = append(v.Tags[:1], "z") }(); return v`,
		`v, _ := c.two(); return v`,
		`return &View{Labels: c.one().Labels}`,
		`v := &View{}; v.Labels = mk(c.Labels).V; return v`,
		`v := &View{}; m := c.labels(); v.Labels = m; return v`,
		`return c.q(3)`,
		`return c.a(3)`,
		`return c.r3(3)`,
		`return c.p3(3)`,
		`v := &View{}; FillIn(v, c); return v`,
		`v := &View{}; fillFar(v, c); return v`,
		`v := new(*View); fillPtr(v, c); return *v`,
		`v := &View{MM: map[string]map[string]int{}}; fillMap(v.MM, c); return v`,
		`v := &View{}; fillRange(v, c); return v`,
		`v := &View{}; fillRec(v, c, 2); return v`,
		`v := &View{}; v.load(c); return v`,
		`v := &View{}; func() { With(c.Labels)(v) }(); return v`,
		`v := &View{}; o := With(c.Labels); func() { o(v) }(); return v`,
		`v := &View{}; os := []func(*View){With(c.Labels)}; func() { for _, o := range os { o(v) } }(); return v`,
		`v := &View{}; func(v *View, c *Config) { v.Labels = c.Labels }(v, c); return v`,
		`v := &View{}; func(v *View, m map[string]int) { With(m)(v) }(v, c.Labels); return v`,
		`return func(c *Config) *View { return &View{Labels: c.Labels} }(c)`,
		`w := func() *View { return &View{Tags: append([]string{}, c.Tags...)} }(); w.Labels = c.Labels; return &View{Next: w}`,
		`w := func() *View { w := &View{Tags: append([]string{}, c.Tags...)}; w.Set(c.Labels); return w }(); return &View{Next: w}`,
		// What the literal does, it does by a method of an interface.
		`v := &View{}; func() { apply(v, c.Labels) }(); return v`,
		`v := &View{}; func() { applyFar(v, c.Labels) }(); return v`,
		`v := &View{}; for range slices.Values(c.Tags) { apply(v, c.Labels) }; return v`,
		`v := &View{}; func() { var s setter = v; s.Set(c.Labels) }(); return v`,
		`v := &View{}; func() { applyTags(v, c.Tags) }(); return v`,
		`v := &View{}; func() { var l labeler = c; v.Labels = l.Get() }(); return v`,
		`v := &View{}; func() { var f filler = c; f.FillView(v) }(); return v`,
		// By an option, or an iterator, in a helper.
		`v := &View{}; func() { applyOption(v, With(c.Labels)) }(); return v`,
		`v := &View{}; func() { collect(v, c) }(); return v`,
		// The iterator hands out the memory.
		`v := &View{}; for _, m := range maps.All(c.MM) { v.Labels = m }; return v`,
		`v := &View{}; for m := range maps.Values(c.MM) { v.L = append(v.L, m) }; return v`,
		`v := &View{}; func() { for m := range maps.Values(c.MM) { v.L = append(v.L, m) } }(); return v`,
	}
	copied := []string{
		`v := &View{}; func() { v.Tags = append([]string{}, c.Tags...) }(); return v`,
		`v := &View{}; func() { v.Tags = append([]string{"h"}, c.Tags...) }(); return v`,
		`v := &View{}; func() { v.Tags = append(v.Tags, c.Tags...) }(); return v`,
		`v := &View{}; func() { v.Tags = append(v.Tags[:0], c.Tags...) }(); return v`,
		`v := &View{}; func() { v.Tags = append(make([]string, 0, len(c.Tags)), c.Tags...) }(); return v`,
		`v := &View{Tags: []string{}}; func() { t := []string{}; t = append(t, c.Tags...); v.Tags = t }(); return v`,
		`v := &View{}; func() { l := append([]string{}, c.Tags...); sort.Strings(l); v.Tags = l }(); return v`,
		`v := &View{}; func() { v.Tags = slices.Concat(c.Tags, c.Tags) }(); return v`,
		`v := &View{}; func() { v.Labels = cp(c.Labels) }(); return v`,
		`v := &View{}; v.Tags = func() []string { return append([]string{}, c.Tags...) }(); return v`,
		`v := &View{}; func(t []string) { v.Tags = t }(append([]string{}, c.Tags...)); return v`,
		`v := &View{}; func() { v.SetTags(append([]string{}, c.Tags...)) }(); return v`,
		`v := &View{}; func() { t := View{Tags: append([]string{}, c.Tags...), N: 2}; *v = t }(); return v`,
		`v := &View{}; func() { v.Tags = append([]string{}, c.Tags...); v.Pin = &In{}; v.Next = &View{N: 3} }(); return v`,
		`v := &View{}; for t := range slices.Values(c.Tags) { v.Tags = append(v.Tags, t) }; return v`,
		`x := func() *Config { return c }(); v := &View{}; v.Tags = append([]string{}, x.Tags...); return v`,
		`v, _ := c.copied(); return v`,
		`return &View{N: c.one().N}`,
		`w := func() *View { return &View{Tags: slices.Concat(c.Tags)} }(); return &View{Next: w}`,
		`w := func() *View { v := &View{}; v.Tags = append([]string{}, c.Tags...); return v }(); return &View{Next: w}`,
		`w, err := func() (*View, error) { return &View{Tags: append([]string{}, c.Tags...)}, nil }(); if err != nil { return nil }; return &View{Next: w}`,
		`return func() *View { v := &View{}; func() { v.Tags = append([]string{}, c.Tags...) }(); return v }()`,
		`v := &View{}; FillCopy(v, c); return v`,
		`v := &View{}; fillGrown(v, c); return v`,
		`return func(c *Config) *View { return &View{Tags: append([]string{}, c.Tags...)} }(c)`,
		`v := &View{}; func() { applyCopy(v, c.Tags) }(); return v`,
		`v := &View{}; func() { var a adder = v; a.AddTags(c.Tags) }(); return v`,
		`v := &View{}; func() { var l labeler = c; v.N = len(l.Get()) }(); return v`,
		`v := &View{Labels: map[string]int{"a": 1}}; func() { maps.DeleteFunc(v.Labels, func(k string, _ int) bool { return c.Labels[k] == 0 }) }(); return v`,
		`v := &View{Labels: map[string]int{}}; for k, n := range maps.All(c.Labels) { v.Labels[k] = n }; return v`,
		`v := &View{}; for _, m := range maps.All(c.MM) { v.L = append(v.L, maps.Clone(m)) }; return v`,
		`v := &View{}; for _, m := range maps.All(c.MM) { v.N += len(m) }; return v`,
		// A store by the function itself.
		`v := &View{}; fill(v, c); return v`,
	}
	imports := "import (\n\t\"maps\"\n\t\"slices\"\n\t\"sort\"\n\t\"sync\"\n)\n\nvar (\n\t_ = maps.Keys[map[int]int]\n\t_ = slices.Sort[[]int]\n\t_ = sort.Strings\n\t_ sync.Mutex\n)\n"
	conf := "package conf\n\n" + imports + types
	mid := "package mid\n\nimport \"conf\"\n\n"
	near := "package a\n\n" + imports + types + "\ntype G struct {\n\tmu  sync.Mutex\n\tcfg *Config //gosree:guarded_by mu\n}\n\n"
	far := "package b\n\nimport (\n\t\"conf\"\n\t\"mid\"\n\t\"sync\"\n)\n\ntype G struct {\n\tmu  sync.Mutex\n\tcfg *conf.Config //gosree:guarded_by mu\n}\n\n"
	for k, list := range [][]string{filled, copied} {
		want := ` // want "SAFE009"`
		if k == 1 {
			want = ""
		}
		for i, body := range list {
			f := fmt.Sprintf("View%d_%d", k, i)
			conf += "func (c *Config) " + f + "() *View { " + body + " }\n"
			mid += "func " + f + "(c *conf.Config) (*conf.View, error) { return c." + f + "(), nil }\n"
			near += "func (c *Config) " + f + "() *View { " + body + " }\n"
			near += "func (g *G) g" + f + "() *View { g.mu.Lock(); defer g.mu.Unlock(); return g.cfg." + f + "() }" + want + "\n"
			far += "func (g *G) g" + f + "() (*conf.View, error) { g.mu.Lock(); defer g.mu.Unlock(); return mid." + f + "(g.cfg) }" + want + "\n"
		}
	}
	// The function that locks calls the helper itself.
	near += `
func (g *G) direct() *View   { g.mu.Lock(); defer g.mu.Unlock(); v := &View{}; FillIn(v, g.cfg); return v } // want "SAFE009"
func (g *G) literal() *View  { g.mu.Lock(); defer g.mu.Unlock(); v := &View{}; func() { FillIn(v, g.cfg) }(); return v } // want "SAFE009"
func (g *G) copied() *View   { g.mu.Lock(); defer g.mu.Unlock(); v := &View{}; FillCopy(v, g.cfg); return v }
func (g *G) counted() int    { g.mu.Lock(); defer g.mu.Unlock(); v := &View{}; FillIn(v, g.cfg); return len(v.Labels) }
`
	far += `
func (g *G) direct() *conf.View  { g.mu.Lock(); defer g.mu.Unlock(); v := &conf.View{}; conf.FillIn(v, g.cfg); return v } // want "SAFE009"
func (g *G) literal() *conf.View { g.mu.Lock(); defer g.mu.Unlock(); v := &conf.View{}; func() { conf.With(g.cfg.Labels)(v) }(); return v }
func (g *G) copied() *conf.View  { g.mu.Lock(); defer g.mu.Unlock(); v := &conf.View{}; conf.FillCopy(v, g.cfg); return v }
func fill(v *conf.View, c *conf.Config) { conf.FillIn(v, c) }
func view(c *conf.Config) *conf.View    { v := &conf.View{}; fill(v, c); return v }
func (g *G) deep() *conf.View    { g.mu.Lock(); defer g.mu.Unlock(); return view(g.cfg) } // want "SAFE009"
`
	noFacts := func(src string) string { // the facts of exported functions are not what is asked here
		return strings.ReplaceAll(strings.ReplaceAll(src, "View0_", "view0_"), "View1_", "view1_")
	}
	near = strings.NewReplacer("Set(", "set(", "SetTags(", "setTags(", "AddTags(", "addTags(", "FillView(", "fillView(", "Get()", "get()", "Z()", "z()", "FillIn(", "fillIn(", "FillCopy(", "fillCopy(", "With(", "with(").Replace(noFacts(near))
	runFiles(t, map[string]string{"conf/conf.go": conf, "mid/mid.go": mid, "a/a.go": near, "b/b.go": far}, "a", "b")
}
