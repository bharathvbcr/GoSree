package ownership_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

// TestConcurrentContractsAndCrossPkg verifies:
//   - //gosree:concurrent on interfaces, interface methods, and function types/fields
//   - Local verification of concrete implementations (clean guarded/read-only vs failing unguarded)
//   - Cross-package ConcurrentFact propagation so handlers trust verified interfaces/funcs
//   - Fail-closed SAFE008 for unannotated interfaces and unverified implementations
func TestConcurrentContractsAndCrossPkg(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"dep/dep.go": `package dep

import "sync"

//gosree:concurrent
type Store interface { // want Store:"concurrent"
	Get(k string) int // want Get:"concurrent"
	Set(k string, v int) // want Set:"concurrent"
}

type SafeStore struct {
	mu sync.Mutex
	m  map[string]int //gosree:guarded_by mu
}

func NewSafeStore() *SafeStore { // want NewSafeStore:"ownership summary"
	return &SafeStore{m: make(map[string]int)}
}

func (s *SafeStore) Get(k string) int { // want Get:"ownership summary"
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m[k]
}

func (s *SafeStore) Set(k string, v int) { // want Set:"ownership summary"
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[k] = v
}

// ReadOnlyStore reads only and never writes receiver memory.
type ReadOnlyStore struct {
	val int
}

func (r *ReadOnlyStore) Get(k string) int { return r.val } // want Get:"ownership summary"
func (r *ReadOnlyStore) Set(k string, v int) {} // want Set:"ownership summary"

//gosree:concurrent
type BadStore interface {
	Inc()
}

type RacyStore struct {
	n int
}

func (r *RacyStore) Inc() { r.n++ } // want "SAFE008: concrete method .* violates //gosree:concurrent contract on BadStore.Inc" Inc:"ownership summary"

// Interface with one concurrent method and one plain method.
type MixedIface interface {
	//gosree:concurrent
	SafeRead() int // want SafeRead:"concurrent"
	UnsafeWrite()
}

type MixedImpl struct {
	mu  sync.Mutex
	n   int //gosree:guarded_by mu
	raw int
}

func (m *MixedImpl) SafeRead() int { // want SafeRead:"ownership summary"
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.n
}

func (m *MixedImpl) UnsafeWrite() { // want UnsafeWrite:"ownership summary"
	m.raw++
}

// Unannotated interface must still fail closed.
type PlainStore interface {
	Put(k string, v int)
}

//gosree:concurrent
type SafeCallback func(int) int // want SafeCallback:"concurrent"

func PureDouble(x int) int { return x * 2 } // want PureDouble:"ownership summary"

var _ Store = (*SafeStore)(nil)
var _ Store = (*ReadOnlyStore)(nil)
var _ BadStore = (*RacyStore)(nil)
var _ MixedIface = (*MixedImpl)(nil)
`,
		"use/use.go": `package use

import (
	"dep"
	"net/http"
)

type Server struct {
	store dep.Store
	mixed dep.MixedIface
	plain dep.PlainStore
	cb    dep.SafeCallback

	//gosree:concurrent
	hook func(int) int
}

func (s *Server) handleGood(w http.ResponseWriter, r *http.Request) {
	_ = s.store.Get("k")
	s.store.Set("k", 1)
	_ = s.mixed.SafeRead()
	_ = s.cb(2)
	_ = s.hook(3)
}

func (s *Server) handleBad(w http.ResponseWriter, r *http.Request) {
	s.mixed.UnsafeWrite() // want "SAFE008: .*UnsafeWrite, which may write it"
	s.plain.Put("k", 1)   // want "SAFE008: .*Put, which may write it"
}

func registerGood(mux *http.ServeMux) {
	srv := &Server{
		store: dep.NewSafeStore(),
		mixed: &dep.MixedImpl{},
		cb:    dep.PureDouble,
		hook:  func(x int) int { return x + 1 },
	}
	mux.HandleFunc("/good", srv.handleGood)
}

type plainImpl struct{}

func (*plainImpl) Put(string, int) {} // want Put:"ownership summary"

func registerBad(mux *http.ServeMux) {
	shared := 0
	srv := &Server{
		mixed: &dep.MixedImpl{},
		plain: &plainImpl{},
	}
	mux.HandleFunc("/bad", srv.handleBad)

	// Assigning a mutating closure to a //gosree:concurrent field fails locally.
	_ = &Server{
		hook: func(x int) int { shared++; return x + shared }, // want "SAFE008: closure assigned to //gosree:concurrent field hook"
	}
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "dep", "use")
}

// TestImmFrozenAndConfined verifies:
//   - //gosree:imm accepts verified //gosree:concurrent interfaces & func fields
//   - //gosree:imm accepts //gosree:frozen maps/slices populated only during construction
//   - Post-construction writes to //gosree:frozen fields fail with SAFE005
//   - //gosree:imm accepts //gosree:confined channel handles
//   - Unannotated interfaces, non-frozen maps/slices, and non-confined mutable channels still fail closed
func TestImmFrozenAndConfined(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"immext/immext.go": `package immext

type Job struct{ ID int }

//gosree:concurrent
type Lookup interface { // want Lookup:"concurrent"
	Find(k string) int // want Find:"concurrent"
}

type PlainIface interface {
	Find(k string) int
}

//gosree:imm
type GoodImm struct { // want GoodImm:"imm"
	lookup Lookup

	//gosree:concurrent
	transform func(int) int

	//gosree:frozen
	table map[string]int

	//gosree:frozen
	tags []string

	//gosree:confined
	actor chan *Job
}

func NewGoodImm(l Lookup) *GoodImm { // want NewGoodImm:"ownership summary"
	m := make(map[string]int, 2)
	m["a"] = 1
	m["b"] = 2
	s := make([]string, 2)
	s[0] = "x"
	s[1] = "y"
	return &GoodImm{
		lookup:    l,
		transform: func(n int) int { return n + 1 },
		table:     m,
		tags:      s,
		actor:     make(chan *Job, 4),
	}
}

func (g *GoodImm) ReadTable(k string) int { // want ReadTable:"ownership summary"
	return g.table[k]
}

func (g *GoodImm) MutateFrozenMap(k string) { // want MutateFrozenMap:"ownership summary"
	g.table[k] = 99 // want "SAFE005: write to //gosree:frozen"
}

func (g *GoodImm) MutateFrozenSlice() { // want MutateFrozenSlice:"ownership summary"
	g.tags[0] = "z" // want "SAFE005: write to //gosree:frozen"
}

func PostStoreAliasWrite(l Lookup) *GoodImm { // want PostStoreAliasWrite:"ownership summary"
	m := make(map[string]int)
	m["init"] = 1
	g := &GoodImm{lookup: l, table: m}
	m["after"] = 2 // want "SAFE005: write to collection after it was stored into //gosree:frozen"
	return g
}

func ShareGoodImmAcrossGoroutines(g *GoodImm) { // want ShareGoodImmAcrossGoroutines:"ownership summary"
	go func() {
		_ = g.ReadTable("a")
		g.actor <- &Job{ID: 1}
	}()
	_ = g.ReadTable("b")
}

// --- Fail-closed cases ---

//gosree:imm
type BadPlainIface struct { // want "SAFE005: //gosree:imm type BadPlainIface is not immutable"
	p PlainIface
}

//gosree:imm
type BadPlainFunc struct { // want "SAFE005: //gosree:imm type BadPlainFunc is not immutable"
	fn func(int) int
}

//gosree:imm
type BadNonFrozenMap struct { // want "SAFE005: //gosree:imm type BadNonFrozenMap is not immutable"
	m map[string]int
}

//gosree:imm
type BadFrozenElem struct { // want "SAFE005: //gosree:imm type BadFrozenElem is not immutable"
	//gosree:frozen
	m map[string]*Job
}

//gosree:imm
type BadUnconfinedChan struct { // want "SAFE005: //gosree:imm type BadUnconfinedChan is not immutable"
	ch chan *Job
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "immext")
}

// TestWriteSummaryFieldAndFreshnessPrecision verifies that receiver methods writing only to
// fresh local allocations or disjoint local struct fields do not trigger false-positive SAFE008,
// while genuine receiver writes still trigger SAFE008.
func TestWriteSummaryFieldAndFreshnessPrecision(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"prec/prec.go": `package prec

import "net/http"

type Config struct{ Name string }
type State struct{ Count int }

type Service struct {
	prefix []byte
	cfg    *Config
	state  *State
}

type localPair struct {
	ro *Config
	rw *int
}

// ReadOnlyWithLocalAllocs allocates and mutates only fresh local memory,
// even when reading s.prefix / s.cfg and storing s.cfg alongside a fresh *int.
func (s *Service) ReadOnlyWithLocalAllocs(cond bool) int { // want ReadOnlyWithLocalAllocs:"ownership summary"
	buf := make([]byte, 0, 16)
	buf = append(buf, s.prefix...)
	buf = append(buf, '!')

	var p *int
	if cond {
		p = new(int)
	} else {
		p = new(int)
	}
	*p = len(buf)

	pair := localPair{ro: s.cfg, rw: new(int)}
	*pair.rw = *p + len(pair.ro.Name)
	return *pair.rw
}

// MutateThroughLocalPair writes through a field alias back into s.state.
func (s *Service) MutateThroughLocalPair() { // want MutateThroughLocalPair:"ownership summary"
	pair := localPair{ro: s.cfg, rw: &s.state.Count}
	*pair.rw++ // want "SAFE008: captured variable svc is written here by a handler"
}

func registerClean(mux *http.ServeMux) {
	svc := &Service{
		prefix: []byte("ok"),
		cfg:    &Config{Name: "srv"},
		state:  &State{},
	}
	mux.HandleFunc("/clean", func(w http.ResponseWriter, r *http.Request) {
		_ = svc.ReadOnlyWithLocalAllocs(r.Method == "GET")
	})
}

func registerMut(mux *http.ServeMux) {
	svc := &Service{
		prefix: []byte("ok"),
		cfg:    &Config{Name: "srv"},
		state:  &State{},
	}
	mux.HandleFunc("/mut", func(w http.ResponseWriter, r *http.Request) {
		svc.MutateThroughLocalPair()
	})
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "prec")
}

// TestRuleScopedUnsafeSuppression verifies that //gosree:unsafe <RULE> <reason> mutes ONLY
// diagnostics matching <RULE>, never unrelated rules on the same transfer or statement.
func TestRuleScopedUnsafeSuppression(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"scoped/scoped.go": `package scoped

type Job struct{ ID int }

func work(*Job) {}

// SAFE008 hatch must NOT mute SAFE002 or SAFE003 on the transfer.
func wrongRuleDoesNotMute(p *Job) {
	//gosree:unsafe SAFE008 unrelated rule
	go work(p) // want "SAFE002: parameter p is passed to a goroutine but is not owned here"
	p.ID = 1   // want "SAFE003: parameter p is used after it was passed to a goroutine"
}

// SAFE002 hatch mutes SAFE002 on the transfer, while SAFE003 is still reported.
func partialRuleMutesOnlyItsRule(p *Job) {
	//gosree:unsafe SAFE002 ownership reviewed
	go work(p)
	p.ID = 1 // want "SAFE003: parameter p is used after it was passed to a goroutine"
}

// Stacking SAFE002 and SAFE003 mutes both cleanly.
func stackedRulesMuteBoth(p *Job) {
	//gosree:unsafe SAFE002 ownership reviewed
	//gosree:unsafe SAFE003 read-only in goroutine
	go work(p)
	p.ID = 1
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "scoped")
}
