package ownership_test

import (
	"fmt"
	"go/types"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/internal/scope"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

func loadPerfOptModule(t *testing.T, files map[string]string, patterns ...string) []*packages.Package {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/testmod\n\ngo 1.25\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for rel, content := range files {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &packages.Config{
		Mode: packages.LoadAllSyntax | packages.NeedModule,
		Dir:  dir,
	}
	pkgs, err := packages.Load(cfg, patterns...)
	if err != nil {
		t.Fatalf("packages.Load: %v", err)
	}
	if packages.PrintErrors(pkgs) > 0 {
		t.Fatalf("package load errors")
	}
	return pkgs
}

func collectFactsByObject(act *checker.Action) map[string]map[string]string {
	out := map[string]map[string]string{}
	for _, f := range act.AllObjectFacts() {
		if f.Object == nil || f.Object.Pkg() != act.Package.Types {
			continue
		}
		key := fmt.Sprintf("%T:%s", f.Object, f.Object.Name())
		if out[key] == nil {
			out[key] = map[string]string{}
		}
		ft := reflect.TypeOf(f.Fact).String()
		out[key][ft] = fmt.Sprintf("%#v", f.Fact)
	}
	return out
}

func collectDiagStrings(act *checker.Action) []string {
	var out []string
	for _, d := range act.Diagnostics {
		posn := act.Package.Fset.Position(d.Pos)
		out = append(out, fmt.Sprintf("%s:%d:%s:%s", filepath.Base(posn.Filename), posn.Line, d.Category, d.Message))
	}
	sort.Strings(out)
	return out
}

func TestBuildLocalInterfaceContractsIndexedEquivalence(t *testing.T) {
	files := map[string]string{
		"ifacepkg/ifacepkg.go": `package ifacepkg

import "sync"

type Payload struct{ X int }

// Value-receiver implementor of ValRunner.
type ValImpl struct{}

//gosree:iso p
func (ValImpl) RunVal(p *Payload) {
	go func(q *Payload) { _ = q.X }(p)
}

func (ValImpl) Extra() {}

// Pointer-receiver-only implementor of PtrRunner.
type PtrImpl struct {
	mu sync.Mutex
}

//gosree:iso p
func (s *PtrImpl) RunPtr(p *Payload) {
	go func(q *Payload) { _ = q.X }(p)
}

//gosree:holds mu
func (s *PtrImpl) LockedStep() {}

func (s *PtrImpl) Spawn(fn func()) {
	go fn()
}

// Unrelated concrete type with overlapping method name.
type Decoy struct{}

func (Decoy) Extra() {}

// Generic concrete type (should not break indexing).
type Box[T any] struct{ V T }

func (b *Box[T]) Get() T { return b.V }

// Interfaces: value receiver, pointer receiver, embedded, zero-implementor directive, generic.
type ValRunner interface {
	RunVal(p *Payload)
	Extra()
}

type PtrBase interface {
	RunPtr(p *Payload)
}

type PtrEmbedded interface {
	PtrBase
	LockedStep()
	Spawn(fn func())
}

type DirectiveOnly interface {
	//gosree:iso p
	Consume(p *Payload)
}

type GenericIface[T any] interface {
	Get() T
}

func UseAll(vr ValRunner, pe PtrEmbedded, do DirectiveOnly) {
	p1 := &Payload{X: 1}
	vr.RunVal(p1)
	_ = p1.X // SAFE003 via ValRunner.RunVal iso contract

	p2 := &Payload{X: 2}
	pe.RunPtr(p2)
	_ = p2.X // SAFE003 via PtrEmbedded.RunPtr iso contract

	p3 := &Payload{X: 3}
	do.Consume(p3)
	_ = p3.X // SAFE003 via DirectiveOnly.Consume iso contract
}
`,
	}

	pkgs := loadPerfOptModule(t, files, "./ifacepkg")
	g, err := checker.Analyze([]*analysis.Analyzer{annot.Analyzer, ownership.Analyzer}, pkgs, nil)
	if err != nil {
		t.Fatalf("checker.Analyze: %v", err)
	}

	var ownAct *checker.Action
	for _, root := range g.Roots {
		if root.Analyzer == ownership.Analyzer && root.Package.PkgPath == "example.com/testmod/ifacepkg" {
			ownAct = root
		}
	}
	if ownAct == nil {
		t.Fatal("missing ownership action for ifacepkg")
	}

	ifaceFacts := map[string]*ownership.InterfaceFact{}
	for _, f := range ownAct.AllObjectFacts() {
		if ifact, ok := f.Fact.(*ownership.InterfaceFact); ok && f.Object.Pkg() == ownAct.Package.Types {
			ifaceFacts[f.Object.Name()] = ifact
		}
	}

	// Verify ValRunner got RunVal iso=true from value receiver ValImpl.
	vr, ok := ifaceFacts["ValRunner"]
	if !ok || len(vr.Methods) != 1 || vr.Methods[0].Name != "RunVal" || !reflect.DeepEqual(vr.Methods[0].Iso, []bool{true}) {
		t.Fatalf("unexpected ValRunner InterfaceFact: %#v", vr)
	}

	// Verify PtrEmbedded got RunPtr (from embedded PtrBase), LockedStep (holds mu), and Spawn (spawns=true) from *PtrImpl.
	pe, ok := ifaceFacts["PtrEmbedded"]
	if !ok {
		t.Fatalf("missing PtrEmbedded InterfaceFact; got %#v", ifaceFacts)
	}
	byName := map[string]ownership.InterfaceMethodFact{}
	for _, m := range pe.Methods {
		byName[m.Name] = m
	}
	if !reflect.DeepEqual(byName["RunPtr"].Iso, []bool{true}) {
		t.Fatalf("PtrEmbedded.RunPtr iso mismatch: %#v", byName["RunPtr"])
	}
	if !reflect.DeepEqual(byName["LockedStep"].Holds, []string{"mu"}) {
		t.Fatalf("PtrEmbedded.LockedStep holds mismatch: %#v", byName["LockedStep"])
	}
	if !reflect.DeepEqual(byName["Spawn"].Spawns, []bool{true}) {
		t.Fatalf("PtrEmbedded.Spawn spawns mismatch: %#v", byName["Spawn"])
	}

	// Verify DirectiveOnly got Consume iso=true even with zero local implementors.
	do, ok := ifaceFacts["DirectiveOnly"]
	if !ok || len(do.Methods) != 1 || do.Methods[0].Name != "Consume" || !reflect.DeepEqual(do.Methods[0].Iso, []bool{true}) {
		t.Fatalf("unexpected DirectiveOnly InterfaceFact: %#v", do)
	}

	// Verify cached graph invalidation caused SAFE003 on all three local interface calls in UseAll!
	diags := collectDiagStrings(ownAct)
	safe003Count := 0
	for _, d := range diags {
		if strings.Contains(d, ":SAFE003:") {
			safe003Count++
		}
	}
	if safe003Count < 3 {
		t.Fatalf("expected at least 3 SAFE003 diagnostics from local interface contracts, got %d:\n%s", safe003Count, strings.Join(diags, "\n"))
	}
}

func TestGraphCacheReuseAndInlinedClosureInvalidation(t *testing.T) {
	files := map[string]string{
		"cachepkg/cachepkg.go": `package cachepkg

type Msg struct{ V int }

type Sink interface {
	Send(m *Msg)
}

type ChanSink struct{ ch chan *Msg }

//gosree:iso m
func (c *ChanSink) Send(m *Msg) {
	c.ch <- m
}

func DirectCaller(s Sink) {
	m := &Msg{V: 1}
	s.Send(m)
	_ = m.V // SAFE003 after local interface contract invalidates cached graph
}

func ClosureCaller(s Sink) {
	m := &Msg{V: 2}
	func() {
		s.Send(m)
	}()
	_ = m.V // SAFE003 inside function whose inlined closure invoked local interface
}

func PlainTransfer() {
	ch := make(chan *Msg, 1)
	m := &Msg{V: 3}
	ch <- m
	_ = m.V // SAFE003 using cached graph directly from computeSummaries
}
`,
	}

	pkgs := loadPerfOptModule(t, files, "./cachepkg")
	g, err := checker.Analyze([]*analysis.Analyzer{annot.Analyzer, ownership.Analyzer}, pkgs, nil)
	if err != nil {
		t.Fatalf("checker.Analyze: %v", err)
	}
	var ownAct *checker.Action
	for _, root := range g.Roots {
		if root.Analyzer == ownership.Analyzer && root.Package.PkgPath == "example.com/testmod/cachepkg" {
			ownAct = root
		}
	}
	if ownAct == nil {
		t.Fatal("missing ownership action")
	}
	diags := collectDiagStrings(ownAct)
	safe003 := 0
	for _, d := range diags {
		if strings.Contains(d, ":SAFE003:") {
			safe003++
		}
	}
	if safe003 != 3 {
		t.Fatalf("expected 3 SAFE003 diagnostics (DirectCaller, ClosureCaller, PlainTransfer), got %d:\n%s", safe003, strings.Join(diags, "\n"))
	}
}

func TestSummaryOnlyExportsIdenticalFactsAndZeroDiagnostics(t *testing.T) {
	files := map[string]string{
		"dep/dep.go": `package dep

type Data struct{ N int }

//gosree:imm
type Config struct{ port int }

//gosree:imm
type BadImm struct{ Exported int } // would trigger SAFE005 in full mode

//gosree:frozen
func NewFrozen() *Data { return &Data{N: 7} }

//gosree:iso d
func Consume(d *Data) {
	go func(x *Data) { _ = x.N }(d)
}

func Spawn(fn func()) {
	go fn()
}

type Worker interface {
	Work(d *Data)
}

type Impl struct{}

//gosree:iso d
func (*Impl) Work(d *Data) {
	go func(x *Data) { _ = x.N }(d)
}

var GlobalSpawner = func(fn func()) {
	go fn()
}

var MutatedGlobal int

func DepBug() {
	MutatedGlobal = 1 // SAFE006 in full mode
	d := &Data{N: 1}
	go func(x *Data) { _ = x.N }(d)
	_ = d.N // SAFE003 in full mode
}
`,
		"root/root.go": `package root

import "example.com/testmod/dep"

func UseDep(w dep.Worker, cfg *dep.Config) {
	d1 := &dep.Data{N: 1}
	dep.Consume(d1)
	_ = d1.N // SAFE003 via FuncFact.Iso

	d2 := &dep.Data{N: 2}
	w.Work(d2)
	_ = d2.N // SAFE003 via InterfaceFact.Iso

	d3 := &dep.Data{N: 3}
	dep.GlobalSpawner(func() { _ = d3.N })
	_ = d3.N // SAFE003 via GlobalFact.Summary.Spawns

	// Shareable via ImmFact and FrozenFact (no SAFE002/SAFE003).
	go func() { _ = cfg }()
	f := dep.NewFrozen()
	go func() { _ = f.N }()
	_ = f.N
}
`,
	}

	// Run 1: Full mode (no scope filter).
	pkgsFull := loadPerfOptModule(t, files, "./root")
	gFull, err := checker.Analyze([]*analysis.Analyzer{annot.Analyzer, ownership.Analyzer}, pkgsFull, nil)
	if err != nil {
		t.Fatalf("full checker.Analyze: %v", err)
	}
	var fullDepAct, fullRootAct *checker.Action
	for act := range gFull.All() {
		if act.Analyzer != ownership.Analyzer {
			continue
		}
		switch act.Package.PkgPath {
		case "example.com/testmod/dep":
			fullDepAct = act
		case "example.com/testmod/root":
			fullRootAct = act
		}
	}
	if fullDepAct == nil || fullRootAct == nil {
		t.Fatalf("missing actions in full run: dep=%v root=%v", fullDepAct, fullRootAct)
	}
	fullDepDiags := collectDiagStrings(fullDepAct)
	if len(fullDepDiags) == 0 {
		t.Fatalf("expected diagnostics on dep in full mode, got 0")
	}
	fullDepFacts := collectFactsByObject(fullDepAct)
	fullRootDiags := collectDiagStrings(fullRootAct)
	if len(fullRootDiags) == 0 {
		t.Fatalf("expected diagnostics on root in full mode, got 0")
	}

	// Run 2: Summary-only mode for dep (only root is in target scope).
	pkgsScoped := loadPerfOptModule(t, files, "./root")
	var rootTypes []*packages.Package
	for _, p := range pkgsScoped {
		if p.PkgPath == "example.com/testmod/root" {
			rootTypes = append(rootTypes, p)
		}
	}
	restore := scope.SetTargetPackages([]*types.Package{rootTypes[0].Types})
	defer restore()

	gScoped, err := checker.Analyze([]*analysis.Analyzer{annot.Analyzer, ownership.Analyzer}, pkgsScoped, nil)
	if err != nil {
		t.Fatalf("scoped checker.Analyze: %v", err)
	}
	var scopedDepAct, scopedRootAct *checker.Action
	for act := range gScoped.All() {
		if act.Analyzer != ownership.Analyzer {
			continue
		}
		switch act.Package.PkgPath {
		case "example.com/testmod/dep":
			scopedDepAct = act
		case "example.com/testmod/root":
			scopedRootAct = act
		}
	}
	if scopedDepAct == nil || scopedRootAct == nil {
		t.Fatalf("missing actions in scoped run: dep=%v root=%v", scopedDepAct, scopedRootAct)
	}

	scopedDepDiags := collectDiagStrings(scopedDepAct)
	if len(scopedDepDiags) != 0 {
		t.Fatalf("expected 0 diagnostics on dep in summary-only mode, got %d:\n%s", len(scopedDepDiags), strings.Join(scopedDepDiags, "\n"))
	}

	scopedDepFacts := collectFactsByObject(scopedDepAct)
	if !reflect.DeepEqual(fullDepFacts, scopedDepFacts) {
		t.Fatalf("exported facts mismatch between full and summary-only mode:\nfull:   %#v\nscoped: %#v", fullDepFacts, scopedDepFacts)
	}

	scopedRootDiags := collectDiagStrings(scopedRootAct)
	if !reflect.DeepEqual(fullRootDiags, scopedRootDiags) {
		t.Fatalf("root diagnostics mismatch between full and summary-only mode:\nfull:\n%s\nscoped:\n%s",
			strings.Join(fullRootDiags, "\n"), strings.Join(scopedRootDiags, "\n"))
	}
}
