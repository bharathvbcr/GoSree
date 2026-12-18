package ownership

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/buildssa"
	"golang.org/x/tools/go/analysis/passes/ctrlflow"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/annot"
)

func runOwnershipOnSrc(t *testing.T, src string) ([]analysis.Diagnostic, *Stats, *state) {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	info := &types.Info{
		Types:      map[ast.Expr]types.TypeAndValue{},
		Defs:       map[*ast.Ident]types.Object{},
		Uses:       map[*ast.Ident]types.Object{},
		Implicits:  map[ast.Node]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
		Scopes:     map[ast.Node]*types.Scope{},
		Instances:  map[*ast.Ident]types.Instance{},
	}
	conf := types.Config{}
	pkg, err := conf.Check("p", fset, []*ast.File{f}, info)
	if err != nil {
		t.Fatalf("typecheck: %v", err)
	}

	annotPass := &analysis.Pass{
		Analyzer:  annot.Analyzer,
		Fset:      fset,
		Files:     []*ast.File{f},
		Pkg:       pkg,
		TypesInfo: info,
		Report:    func(analysis.Diagnostic) {},
	}
	ixRes, err := annot.Analyzer.Run(annotPass)
	if err != nil {
		t.Fatalf("annot: %v", err)
	}

	inspectPass := &analysis.Pass{
		Analyzer:  inspect.Analyzer,
		Fset:      fset,
		Files:     []*ast.File{f},
		Pkg:       pkg,
		TypesInfo: info,
		Report:    func(analysis.Diagnostic) {},
	}
	inspectRes, err := inspect.Analyzer.Run(inspectPass)
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}

	ctrlPass := &analysis.Pass{
		Analyzer:  ctrlflow.Analyzer,
		Fset:      fset,
		Files:     []*ast.File{f},
		Pkg:       pkg,
		TypesInfo: info,
		ResultOf: map[*analysis.Analyzer]any{
			inspect.Analyzer: inspectRes,
		},
		Report: func(analysis.Diagnostic) {},
	}
	ctrlRes, err := ctrlflow.Analyzer.Run(ctrlPass)
	if err != nil {
		t.Fatalf("ctrlflow: %v", err)
	}

	ssaPass := &analysis.Pass{
		Analyzer:  buildssa.Analyzer,
		Fset:      fset,
		Files:     []*ast.File{f},
		Pkg:       pkg,
		TypesInfo: info,
		ResultOf: map[*analysis.Analyzer]any{
			ctrlflow.Analyzer: ctrlRes,
		},
		Report: func(analysis.Diagnostic) {},
	}
	ssaRes, err := buildssa.Analyzer.Run(ssaPass)
	if err != nil {
		t.Fatalf("buildssa: %v", err)
	}

	var diags []analysis.Diagnostic
	ownPass := &analysis.Pass{
		Analyzer:  Analyzer,
		Fset:      fset,
		Files:     []*ast.File{f},
		Pkg:       pkg,
		TypesInfo: info,
		ResultOf: map[*analysis.Analyzer]any{
			annot.Analyzer:    ixRes,
			buildssa.Analyzer: ssaRes,
		},
		Report: func(d analysis.Diagnostic) {
			diags = append(diags, d)
		},
		ExportObjectFact: func(types.Object, analysis.Fact) {},
		ImportObjectFact: func(types.Object, analysis.Fact) bool { return false },
	}
	res, err := Analyzer.Run(ownPass)
	if err != nil {
		t.Fatalf("ownership: %v", err)
	}

	// Build a fresh state with computed summaries for direct writeParam inspection.
	st := &state{
		pass:       ownPass,
		ix:         ixRes.(*annot.Index),
		ssa:        ssaRes.(*buildssa.SSA),
		sums:       map[*ssa.Function]*summary{},
		sumReaders: map[*ssa.Function]map[*ssa.Function]bool{},
		stats:      &Stats{},
		reports:    map[reportKey]bool{},
		suppressed: map[reportKey]bool{},
		graphs:     map[*ssa.Function]*graph{},
		joinCache:  map[ssa.Instruction]map[ssa.Instruction]bool{},
	}
	st.validateImm()
	st.cls = st.newClassifier()
	fns := sourceFuncs(st.ssa)
	st.localGuards = st.guardedCells(fns)
	st.contracts = st.buildContractIndex(fns)
	st.computeSummaries(fns)

	return diags, res.(*Stats), st
}

// TestFieldSensitiveWriteSummaries verifies that writes to fresh local allocations and by-value
// struct copies do NOT taint shared receivers (eliminating Steensgaard alias over-counts), while
// real writes through receiver fields/pointers/maps ARE detected.
func TestFieldSensitiveWriteSummaries(t *testing.T) {
	src := `package p

type Cfg struct {
	Name  string
	Count int
}

type Entry struct {
	Cfg    *Cfg
	Status string
}

type Server struct {
	cfg   *Cfg
	items map[string]int
	val   int
}

// ReadOnlyWithLocalAlloc copies s.cfg into a fresh local struct and mutates a sibling local field.
// Under Steensgaard unification, local and s.cfg unified and tainted s as written.
// Field-sensitive points-to must prove s is NOT written.
func (s *Server) ReadOnlyWithLocalAlloc() string {
	local := &Entry{Cfg: s.cfg, Status: "pending"}
	local.Status = "done"
	return local.Cfg.Name + local.Status
}

// ReadOnlyValueCopy copies *s by value and mutates a scalar field on the stack copy.
func (s *Server) ReadOnlyValueCopy() int {
	cp := *s
	cp.val = 42
	return cp.val
}

// WritesThroughLocalStruct reads s.cfg into local.Cfg and mutates local.Cfg.Count.
// Must STILL mark s as written!
func (s *Server) WritesThroughLocalStruct() {
	local := &Entry{Cfg: s.cfg, Status: "pending"}
	local.Cfg.Count++
}

// WritesMapThroughValueCopy copies *s by value and mutates the shared map header cp.items.
// Must STILL mark s as written!
func (s *Server) WritesMapThroughValueCopy() {
	cp := *s
	cp.items["k"] = 1
}

// DirectFieldWrite mutates s.val directly. Must mark s as written.
func (s *Server) DirectFieldWrite() {
	s.val++
}

// clone returns a shallow copy of s (DepthA=1, DepthB=1 link).
func (s *Server) clone() *Server {
	cp := *s
	return &cp
}

// ReadOnlyThroughCloneHelper mutates only a scalar field on the shallow copy returned by clone.
// Must NOT mark s as written.
func (s *Server) ReadOnlyThroughCloneHelper(v int) *Server {
	cp := s.clone()
	cp.val = v
	return cp
}

// WritesMapThroughCloneHelper mutates the shared map through the shallow copy returned by clone.
// Must STILL mark s as written!
func (s *Server) WritesMapThroughCloneHelper() {
	cp := s.clone()
	cp.items["k"] = 1
}

// WritesPtrThroughCloneHelper mutates the shared *Cfg through the shallow copy returned by clone.
// Must STILL mark s as written!
func (s *Server) WritesPtrThroughCloneHelper() {
	cp := s.clone()
	cp.cfg.Count++
}
`
	_, _, st := runOwnershipOnSrc(t, src)

	wantWrites := map[string]bool{
		"ReadOnlyWithLocalAlloc":      false,
		"ReadOnlyValueCopy":           false,
		"WritesThroughLocalStruct":    true,
		"WritesMapThroughValueCopy":   true,
		"DirectFieldWrite":            true,
		"ReadOnlyThroughCloneHelper":  false,
		"WritesMapThroughCloneHelper": true,
		"WritesPtrThroughCloneHelper": true,
	}
	found := map[string]bool{}
	for fn, sum := range st.sums {
		if want, ok := wantWrites[fn.Name()]; ok {
			found[fn.Name()] = true
			got := sum.writes(0)
			if got != want {
				t.Errorf("%s: writeParam[0] = %v, want %v", fn.Name(), got, want)
			}
		}
	}
	for name := range wantWrites {
		if !found[name] {
			t.Errorf("function %s not found in summaries", name)
		}
	}
}

// TestRuleScopedTransferHatchPreservesOtherRules verifies that a //gosree:unsafe(SAFE008) hatch on
// a transfer suppresses SAFE008 while preserving SAFE002, SAFE003, and SAFE004 diagnostics.
func TestRuleScopedTransferHatchPreservesOtherRules(t *testing.T) {
	src := `package p

type Box struct {
	V int
}

var sink *Box

func SendUnownedAndUseAfter(b *Box, ch chan *Box) int {
	sink = b
	//gosree:unsafe(SAFE008) only suppress handler write rule, not ownership rules
	ch <- b
	return b.V
}

func SendScopedSAFE002Only(b *Box, ch chan *Box) int {
	//gosree:unsafe(SAFE002) only suppress not-owned, keep use-after-move
	ch <- b
	return b.V
}
`
	diags, _, _ := runOwnershipOnSrc(t, src)

	// Collect diagnostics by rule category.
	byCat := map[string][]string{}
	for _, d := range diags {
		byCat[d.Category] = append(byCat[d.Category], d.Message)
	}

	// SendUnownedAndUseAfter has //gosree:unsafe(SAFE008) on `ch <- b`:
	// SAFE002 (not owned), SAFE003 (use after move), and SAFE004 (escapes to sink) must ALL be preserved!
	if len(byCat[NotOwned]) == 0 {
		t.Errorf("expected SAFE002 to be preserved when only SAFE008 is suppressed; got diags=%v", byCat)
	}
	if len(byCat[UseAfter]) < 2 {
		t.Errorf("expected SAFE003 to be preserved in both functions; got SAFE003=%v", byCat[UseAfter])
	}
	if len(byCat[Escapes]) == 0 {
		t.Errorf("expected SAFE004 to be preserved when only SAFE008 is suppressed; got diags=%v", byCat)
	}

	// Verify SendScopedSAFE002Only suppressed its SAFE002 (only 1 SAFE002 total, from SendUnownedAndUseAfter).
	if len(byCat[NotOwned]) != 1 {
		t.Errorf("expected exactly 1 SAFE002 (from SendUnownedAndUseAfter, suppressed in SendScopedSAFE002Only), got %d: %v", len(byCat[NotOwned]), byCat[NotOwned])
	}
	if !strings.Contains(byCat[NotOwned][0], "parameter b") {
		t.Errorf("unexpected SAFE002 message: %s", byCat[NotOwned][0])
	}
}
