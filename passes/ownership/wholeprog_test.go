package ownership_test

import (
	"errors"
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/internal/wholeprog"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

// writeTempModule writes a multi-file Go module into t.TempDir() and loads it with go/packages.
func loadWPTempModule(t *testing.T, files map[string]string, patterns ...string) (string, []*packages.Package) {
	t.Helper()
	dir := t.TempDir()
	for rel, content := range files {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	cfg := &packages.Config{
		Mode:  packages.LoadAllSyntax,
		Dir:   dir,
		Tests: false,
	}
	pkgs, err := packages.Load(cfg, patterns...)
	if err != nil {
		t.Fatalf("packages.Load: %v", err)
	}
	if packages.PrintErrors(pkgs) > 0 {
		t.Fatalf("test module did not type-check")
	}
	return dir, pkgs
}

func runWholeProgOwnership(t *testing.T, pkgs []*packages.Package, cfg wholeprog.Config) ([]analysis.Diagnostic, ownership.Stats, *wholeprog.Program) {
	t.Helper()
	wp, err := wholeprog.Build(pkgs, cfg)
	if err != nil {
		t.Fatalf("wholeprog.Build: %v", err)
	}
	seen := map[*types.Package]bool{}
	var typePkgs []*types.Package
	var visit func(p *packages.Package)
	visit = func(p *packages.Package) {
		if p == nil || p.Types == nil || seen[p.Types] {
			return
		}
		seen[p.Types] = true
		typePkgs = append(typePkgs, p.Types)
		for _, imp := range p.Imports {
			visit(imp)
		}
	}
	for _, p := range pkgs {
		visit(p)
	}
	unregister := ownership.RegisterWholeProgram(typePkgs, wp)
	defer unregister()

	analyzers := []*analysis.Analyzer{annot.Analyzer, ownership.Analyzer}
	graph, err := checker.Analyze(analyzers, pkgs, nil)
	if err != nil {
		t.Fatalf("checker.Analyze: %v", err)
	}

	var diags []analysis.Diagnostic
	var total ownership.Stats
	for _, act := range graph.Roots {
		if act.Err != nil {
			t.Fatalf("%s on %s: %v", act.Analyzer.Name, act.Package.ID, act.Err)
		}
		diags = append(diags, act.Diagnostics...)
		if act.Analyzer == ownership.Analyzer {
			if st, ok := act.Result.(*ownership.Stats); ok && st != nil {
				total.Transfers += st.Transfers
				total.FlaggedTransfers += st.FlaggedTransfers
				total.SuppressedTransfers += st.SuppressedTransfers
				total.Suppressed += st.Suppressed
				total.UnsafeScope += st.UnsafeScope
			}
		}
	}
	return diags, total, wp
}

// TestWholeProgRejectsLibrary verifies the closed-world binary guardrail: standalone libraries
// without a main package / main() entry point are rejected with ErrNotClosedWorld.
func TestWholeProgRejectsLibrary(t *testing.T) {
	_, pkgs := loadWPTempModule(t, map[string]string{
		"go.mod": "module example.com/libonly\n\ngo 1.24\n",
		"lib.go": `package libonly

func Hello() string { return "hi" }
`,
	})
	_, err := wholeprog.Build(pkgs, wholeprog.Config{})
	if !errors.Is(err, wholeprog.ErrNotClosedWorld) {
		t.Fatalf("expected ErrNotClosedWorld for library package, got %v", err)
	}
}

// TestWholeProgVTAInterfaceResolution verifies:
// 1. Read-only in-module interface implementations clear SAFE008 automatically.
// 2. Mutex-synchronized in-module interface implementations clear SAFE008 automatically.
// 3. Unguarded writing concrete implementations report SAFE008 naming the exact concrete
//    implementation and write instruction.
func TestWholeProgVTAInterfaceResolution(t *testing.T) {
	_, pkgs := loadWPTempModule(t, map[string]string{
		"go.mod": "module example.com/svc\n\ngo 1.24\n",
		"store/store.go": `package store

import "sync"

type Provider interface {
	Name() string
}

type SearchProvider struct {
	name string
}

func NewSearchProvider(n string) *SearchProvider { return &SearchProvider{name: n} }
func (p *SearchProvider) Name() string           { return p.name }

type SessionStore interface {
	Get(k string) (string, bool)
}

type InMemorySessionStore struct {
	mu       sync.Mutex
	sessions map[string]string
}

func NewInMemorySessionStore() *InMemorySessionStore {
	return &InMemorySessionStore{sessions: map[string]string{"a": "1"}}
}

// Get writes to s.sessions (eviction) under its own mutex lock.
func (s *InMemorySessionStore) Get(k string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.sessions[k]
	if !ok {
		delete(s.sessions, "stale")
	}
	return v, ok
}

type RacyStore interface {
	Put(k, v string)
}

type UnsafeMapStore struct {
	data map[string]string
}

func NewUnsafeMapStore() *UnsafeMapStore {
	return &UnsafeMapStore{data: map[string]string{}}
}

// Put writes s.data without any lock -> must be reported as SAFE008 naming UnsafeMapStore.Put!
func (s *UnsafeMapStore) Put(k, v string) {
	s.data[k] = v
}
`,
		"main.go": `package main

import (
	"net/http"

	"example.com/svc/store"
)

type Server struct {
	provider store.Provider
	sessions store.SessionStore
	racy     store.RacyStore
}

func (s *Server) handleSafe(w http.ResponseWriter, r *http.Request) {
	_ = s.provider.Name()
	_, _ = s.sessions.Get("a")
}

func (s *Server) handleRacy(w http.ResponseWriter, r *http.Request) {
	s.racy.Put("k", "v")
}

func main() {
	srv := &Server{
		provider: store.NewSearchProvider("scholar"),
		sessions: store.NewInMemorySessionStore(),
		racy:     store.NewUnsafeMapStore(),
	}
	http.HandleFunc("/safe", srv.handleSafe)
	http.HandleFunc("/racy", srv.handleRacy)
	_ = http.ListenAndServe(":0", nil)
}
`,
	})

	diags, _, _ := runWholeProgOwnership(t, pkgs, wholeprog.Config{})

	var safe008 []analysis.Diagnostic
	for _, d := range diags {
		if d.Category == ownership.HandlerWrite {
			safe008 = append(safe008, d)
		}
	}

	// handleSafe must have ZERO SAFE008 findings (both read-only Provider.Name and mutex-synced SessionStore.Get clear!).
	// handleRacy must report SAFE008 naming UnsafeMapStore.Put!
	if len(safe008) != 1 {
		t.Fatalf("expected exactly 1 SAFE008 (for UnsafeMapStore.Put), got %d: %v", len(safe008), safe008)
	}
	msg := safe008[0].Message
	if !strings.Contains(msg, "UnsafeMapStore") || !strings.Contains(msg, "Put") {
		t.Errorf("expected SAFE008 to name concrete implementation UnsafeMapStore.Put, got: %s", msg)
	}
	if len(safe008[0].Related) == 0 {
		t.Errorf("expected RelatedInformation pointing to write instruction in concrete implementation")
	}
}

// TestWholeProgStartupFrozenAndGoroutineConfined verifies:
// 1. Initialization-only maps populated before concurrent dispatch pass ownership checks and
//    //gosree:imm without SAFE005 shape errors.
// 2. Goroutine-confined structures (e.g. circuit breaker touched only by one non-repeated worker
//    goroutine) pass ownership checks and //gosree:imm without SAFE005 shape errors.
// 3. A realistic net/http service with all these patterns has 0% hatches (well under 20%).
func TestWholeProgStartupFrozenAndGoroutineConfined(t *testing.T) {
	_, pkgs := loadWPTempModule(t, map[string]string{
		"go.mod": "module example.com/service\n\ngo 1.24\n",
		"main.go": `package main

import (
	"net/http"
	"sync"
)

// CircuitBreaker keeps mutable failure counts confined to one background goroutine.
// Handlers only communicate over reqCh.
//gosree:imm
type CircuitBreaker struct {
	reqCh    chan string
	failures map[string]int
}

func newCircuitBreaker() *CircuitBreaker {
	return &CircuitBreaker{
		reqCh:    make(chan string, 16),
		failures: map[string]int{},
	}
}

func (cb *CircuitBreaker) runLoop() {
	for host := range cb.reqCh {
		cb.failures[host]++
	}
}

type Provider interface {
	Name() string
}

type StaticProvider struct {
	label string
}

func (p *StaticProvider) Name() string { return p.label }

// Server holds a startup-frozen routes map, an interface field, a mutex-synced cache,
// and a goroutine-confined CircuitBreaker.
//gosree:imm
type Server struct {
	Routes   map[string]string
	provider Provider
	cb       *CircuitBreaker
	mu       sync.Mutex
	cache    map[string]string
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	_ = s.Routes["/health"]
	_ = s.provider.Name()
	s.mu.Lock()
	_ = s.cache["k"]
	s.cache["k"] = "v"
	s.mu.Unlock()
	s.cb.reqCh <- "upstream"
}

func main() {
	cb := newCircuitBreaker()
	srv := &Server{
		Routes:   map[string]string{},
		provider: &StaticProvider{label: "v1"},
		cb:       cb,
		cache:    map[string]string{},
	}
	// Populate map during single-threaded init phase before any concurrent dispatch.
	srv.Routes["/health"] = "ok"
	srv.Routes["/ready"] = "ok"

	go cb.runLoop()
	http.HandleFunc("/", srv.handle)
	_ = http.ListenAndServe(":0", nil)
}
`,
	})

	diags, stats, wp := runWholeProgOwnership(t, pkgs, wholeprog.Config{})
	if len(diags) > 0 {
		t.Fatalf("expected 0 diagnostics for startup-frozen + goroutine-confined + mutex-synced service, got: %v", diags)
	}
	if stats.SuppressedTransfers != 0 {
		t.Errorf("expected 0 suppressed transfers (0%% hatch ratio), got %d/%d", stats.SuppressedTransfers, stats.Transfers)
	}
	if len(wp.StartupFrozenTypes) == 0 {
		t.Errorf("expected StartupFrozenTypes to be populated")
	}
	if len(wp.GoroutineConfinedTypes) == 0 {
		t.Errorf("expected GoroutineConfinedTypes to be populated")
	}
	if len(wp.MutexSyncedFields) == 0 {
		t.Errorf("expected MutexSyncedFields to be populated for Server.cache")
	}
}

// TestWholeProgBudgetCutAndReflectionFailClosed verifies:
// 1. Calls crossing reflection fail closed with SAFE008.
// 2. Exceeding MaxFunctions budget emits SAFE008-incomplete (HandlerWriteCut).
func TestWholeProgBudgetCutAndReflectionFailClosed(t *testing.T) {
	files := map[string]string{
		"go.mod": "module example.com/reflectsvc\n\ngo 1.24\n",
		"main.go": `package main

import (
	"net/http"
	"reflect"
)

type Invoker interface {
	Invoke(x *int)
}

type ReflectInvoker struct {
	fn any
}

func (r *ReflectInvoker) Invoke(x *int) {
	reflect.ValueOf(r.fn).Call([]reflect.Value{reflect.ValueOf(x)})
}

type Server struct {
	inv Invoker
	val *int
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	s.inv.Invoke(s.val)
}

func noop(x *int) {}

func main() {
	v := 1
	srv := &Server{
		inv: &ReflectInvoker{fn: noop},
		val: &v,
	}
	http.HandleFunc("/", srv.handle)
	_ = http.ListenAndServe(":0", nil)
}
`,
	}

	// 1. Reflection must fail closed with SAFE008.
	_, pkgs1 := loadWPTempModule(t, files)
	diags1, _, _ := runWholeProgOwnership(t, pkgs1, wholeprog.Config{})
	hasReflectFailClosed := false
	for _, d := range diags1 {
		if d.Category == ownership.HandlerWrite && strings.Contains(d.Message, "reflection") {
			hasReflectFailClosed = true
		}
	}
	if !hasReflectFailClosed {
		t.Errorf("expected SAFE008 fail-closed diagnostic mentioning reflection, got: %v", diags1)
	}

	// 2. Exceeding MaxFunctions budget must emit SAFE008-incomplete (HandlerWriteCut).
	_, pkgs2 := loadWPTempModule(t, files)
	diags2, _, wp2 := runWholeProgOwnership(t, pkgs2, wholeprog.Config{MaxFunctions: 2})
	if !wp2.BudgetCut {
		t.Fatalf("expected wp2.BudgetCut == true with MaxFunctions=2")
	}
	hasCut := false
	for _, d := range diags2 {
		if d.Category == ownership.HandlerWriteCut {
			hasCut = true
		}
	}
	if !hasCut {
		t.Errorf("expected SAFE008-incomplete (HandlerWriteCut) when budget is exceeded, got: %v", diags2)
	}
}
