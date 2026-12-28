package errcheck

import (
	"cmp"
	"context"
	"fmt"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/buildssa"
	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/internal/gusseterr"
	"github.com/bharathvbcr/gosree/internal/sharedstd"
)

// realCorpusPatterns selects a focused, deterministic multi-package subset of GoSree's
// own packages spanning internal/, passes/, and cmd/ with real intra-module and stdlib
// imports, without external network fetches. They export no FuncFact, so only the
// synthetic module in the tests exercises propagation between packages.
var realCorpusPatterns = []string{
	"./internal/annot",
	"./internal/alias",
	"./internal/kinds",
	"./internal/spawners",
	"./internal/ssautil",
	"./internal/goload",
	"./passes/unsafeban",
	"./passes/borrow",
	"./passes/syncproto",
	"./passes/errcheck",
	"./internal/annot/stale",
	"./internal/pipeline",
	"./cmd/gosree",
}

type realCorpusPkg struct {
	pkgPath    string
	pass       *analysis.Pass
	funcs      []*ssa.Function
	irFuncs    []gusseterr.FuncIR
	frameBytes int
	imports    []string
}

type realCorpus struct {
	pkgs                  []*realCorpusPkg
	totalFuncs            int
	totalFrameBytes       int
	exportedFuncFacts     int
	importedCrossPkgFacts int
}

var (
	realCorpusOnce   sync.Once
	cachedRealCorpus *realCorpus
	realCorpusErr    error
)

func findGoSreeModuleRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("getwd: %w", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("go.mod not found walking up from working directory")
		}
		dir = parent
	}
}

func loadRealCorpus(tb testing.TB) *realCorpus {
	tb.Helper()
	realCorpusOnce.Do(func() {
		cachedRealCorpus, realCorpusErr = buildRealCorpus()
	})
	if realCorpusErr != nil {
		tb.Fatalf("loadRealCorpus: %v", realCorpusErr)
	}
	return cachedRealCorpus
}

// buildRealCorpus loads the module in GOSREE_BENCH_CORPUS, or the one around the working
// directory. The CI job sets the variable so that the base and the head binary solve the
// same input.
func buildRealCorpus() (*realCorpus, error) {
	modRoot := os.Getenv("GOSREE_BENCH_CORPUS")
	if modRoot == "" {
		var err error
		if modRoot, err = findGoSreeModuleRoot(); err != nil {
			return nil, err
		}
	}
	return buildRealCorpusForDir(modRoot, realCorpusPatterns)
}

func buildRealCorpusForDir(dir string, patterns []string) (*realCorpus, error) {
	pkgs, err := sharedstd.Load(&packages.Config{
		Dir: dir,
		Mode: packages.NeedName |
			packages.NeedFiles |
			packages.NeedCompiledGoFiles |
			packages.NeedImports |
			packages.NeedDeps |
			packages.NeedTypes |
			packages.NeedSyntax |
			packages.NeedTypesInfo |
			packages.NeedTypesSizes,
	}, patterns...)
	if err != nil {
		return nil, fmt.Errorf("sharedstd.Load: %w", err)
	}
	var loadErrs []error
	packages.Visit(pkgs, nil, func(p *packages.Package) {
		for _, e := range p.Errors {
			loadErrs = append(loadErrs, fmt.Errorf("%s: %w", p.PkgPath, e))
		}
	})
	if len(loadErrs) > 0 {
		return nil, fmt.Errorf("loaded packages had errors (first of %d): %w", len(loadErrs), loadErrs[0])
	}

	targetPaths := make(map[string]bool, len(pkgs))
	for _, p := range pkgs {
		targetPaths[p.PkgPath] = true
	}

	var (
		mu                    sync.Mutex
		captured              = make(map[string]*analysis.Pass, len(pkgs))
		exportedFuncFacts     int
		importedCrossPkgFacts int
	)

	// Run safeerr through sharedstd.Analyze so annot, buildssa, and gob-serialized
	// FuncFacts execute in dependency order across all imports before timing starts.
	captureAnalyzer := &analysis.Analyzer{
		Name:       "safeerr_real_corpus_capture",
		Doc:        "captures reusable analysis.Pass instances with propagated FuncFacts for real-corpus benchmarks",
		Requires:   []*analysis.Analyzer{annot.Analyzer, buildssa.Analyzer},
		FactTypes:  []analysis.Fact{new(FuncFact)},
		ResultType: Analyzer.ResultType,
		Run: func(pass *analysis.Pass) (any, error) {
			origExport := pass.ExportObjectFact
			origImport := pass.ImportObjectFact
			pkgPath := pass.Pkg.Path()

			setupPass := *pass
			setupPass.Report = func(analysis.Diagnostic) {}
			setupPass.ExportObjectFact = func(obj types.Object, fact analysis.Fact) {
				if _, ok := fact.(*FuncFact); ok {
					mu.Lock()
					exportedFuncFacts++
					mu.Unlock()
				}
				origExport(obj, fact)
			}
			setupPass.ImportObjectFact = func(obj types.Object, fact analysis.Fact) bool {
				ok := origImport(obj, fact)
				if ok && obj != nil && obj.Pkg() != pass.Pkg {
					if _, isFF := fact.(*FuncFact); isFF {
						mu.Lock()
						importedCrossPkgFacts++
						mu.Unlock()
					}
				}
				return ok
			}

			res, runErr := run(&setupPass)
			if runErr != nil {
				return nil, runErr
			}

			if targetPaths[pkgPath] {
				benchPass := *pass
				benchPass.Analyzer = Analyzer
				benchPass.Report = func(analysis.Diagnostic) {}
				benchPass.ExportObjectFact = func(types.Object, analysis.Fact) {}
				benchPass.ImportObjectFact = origImport
				mu.Lock()
				captured[pkgPath] = &benchPass
				mu.Unlock()
			}
			return res, nil
		},
	}

	graph, err := sharedstd.Analyze([]*analysis.Analyzer{captureAnalyzer}, pkgs, nil)
	if err != nil {
		return nil, fmt.Errorf("sharedstd.Analyze: %w", err)
	}
	for _, act := range graph.Roots {
		if act.Err != nil {
			return nil, fmt.Errorf("analyze %s: %w", act.Package.PkgPath, act.Err)
		}
	}

	orderedPaths := topoSortCapturedPackages(captured)
	corpus := &realCorpus{
		pkgs:                  make([]*realCorpusPkg, 0, len(orderedPaths)),
		exportedFuncFacts:     exportedFuncFacts,
		importedCrossPkgFacts: importedCrossPkgFacts,
	}

	ctx := context.Background()
	for _, pkgPath := range orderedPaths {
		pass := captured[pkgPath]
		ssaRes := pass.ResultOf[buildssa.Analyzer].(*buildssa.SSA)
		var extraRoots []*ssa.Function
		if ssaRes.Pkg != nil {
			if pkgInit := ssaRes.Pkg.Func("init"); pkgInit != nil {
				extraRoots = pkgInit.AnonFuncs
			}
		}
		funcs := collectPackageFuncs(ssaRes.SrcFuncs, extraRoots...)
		pb := newPackageBuilder(pass, funcs)
		irFuncs := pb.lowerAll()
		frame, err := gusseterr.EncodePackage(irFuncs)
		if err != nil {
			return nil, fmt.Errorf("EncodePackage(%s): %w", pkgPath, err)
		}
		if gusseterr.NativeActive() && len(irFuncs) > 0 {
			// Warm up shared Gusset handle before timed loops.
			if _, err := gusseterr.Solve(ctx, irFuncs); err != nil {
				return nil, fmt.Errorf("warmup Solve(%s): %w", pkgPath, err)
			}
		}
		imports := make([]string, 0, len(pass.Pkg.Imports()))
		for _, imp := range pass.Pkg.Imports() {
			imports = append(imports, imp.Path())
		}
		slices.Sort(imports)

		rcPkg := &realCorpusPkg{
			pkgPath:    pkgPath,
			pass:       pass,
			funcs:      funcs,
			irFuncs:    irFuncs,
			frameBytes: len(frame),
			imports:    imports,
		}
		corpus.pkgs = append(corpus.pkgs, rcPkg)
		corpus.totalFuncs += len(funcs)
		corpus.totalFrameBytes += len(frame)
	}

	return corpus, nil
}

// topoSortCapturedPackages returns captured package paths in deterministic topological order
// (dependencies before dependents, breaking ties lexicographically by package path).
func topoSortCapturedPackages(captured map[string]*analysis.Pass) []string {
	keys := make([]string, 0, len(captured))
	for k := range captured {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	visited := make(map[*types.Package]bool, len(captured)*4)
	emitted := make(map[string]bool, len(captured))
	ordered := make([]string, 0, len(captured))

	var visit func(p *types.Package)
	visit = func(p *types.Package) {
		if p == nil || visited[p] {
			return
		}
		visited[p] = true
		imps := slices.Clone(p.Imports())
		slices.SortFunc(imps, func(a, b *types.Package) int {
			return cmp.Compare(a.Path(), b.Path())
		})
		for _, imp := range imps {
			visit(imp)
		}
		path := p.Path()
		if _, isTarget := captured[path]; isTarget && !emitted[path] {
			emitted[path] = true
			ordered = append(ordered, path)
		}
	}

	for _, k := range keys {
		visit(captured[k].Pkg)
	}
	return ordered
}

func TestRealCorpusLoadAndFacts(t *testing.T) {
	corpus := loadRealCorpus(t)
	if len(corpus.pkgs) < 3 {
		t.Fatalf("loaded %d real packages, want at least 3", len(corpus.pkgs))
	}
	if corpus.totalFuncs == 0 {
		t.Fatal("expected totalFuncs > 0 across real corpus")
	}
	if corpus.totalFrameBytes == 0 {
		t.Fatal("expected totalFrameBytes > 0 across real corpus")
	}

	// Verify real imports (including intra-corpus dependencies) and topological ordering.
	indexByPath := make(map[string]int, len(corpus.pkgs))
	for i, p := range corpus.pkgs {
		indexByPath[p.pkgPath] = i
	}
	intraDeps := 0
	totalImports := 0
	for i, p := range corpus.pkgs {
		totalImports += len(p.imports)
		for _, imp := range p.imports {
			if depIdx, ok := indexByPath[imp]; ok {
				intraDeps++
				if depIdx >= i {
					t.Errorf("topological order violated: %s (idx %d) imports %s (idx %d)", p.pkgPath, i, imp, depIdx)
				}
			}
		}
	}
	if totalImports == 0 || intraDeps == 0 {
		t.Fatalf("expected real imports across corpus (totalImports=%d, intraDeps=%d)", totalImports, intraDeps)
	}
	for _, p := range corpus.pkgs {
		if p.pass.ImportObjectFact == nil {
			t.Fatalf("%s: ImportObjectFact is nil on captured benchmark pass", p.pkgPath)
		}
	}

	t.Logf("loaded %d GoSree packages (%d funcs, %d frame bytes, %d intra-corpus imports, %d exported FuncFacts, %d cross-pkg FuncFact imports)",
		len(corpus.pkgs), corpus.totalFuncs, corpus.totalFrameBytes, intraDeps, corpus.exportedFuncFacts, corpus.importedCrossPkgFacts)

	// Verify that the exact same multi-package corpus loader propagates exported FuncFacts
	// across package boundaries and preserves them on the captured benchmark passes.
	tmpDir := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.com/realcorpusxpkg\n\ngo 1.24\n",
		"a/a.go": `package a

type DomainErr struct{ Code int }

func (e *DomainErr) Error() string { return "domain error" }

func MayNil(fail bool) *DomainErr {
	if fail {
		return &DomainErr{Code: 1}
	}
	return nil
}

func NonNil() *DomainErr {
	return &DomainErr{Code: 2}
}
`,
		"b/b.go": `package b

import "example.com/realcorpusxpkg/a"

func ForwardMayNil(fail bool) *a.DomainErr {
	return a.MayNil(fail)
}

func ForwardNonNil() *a.DomainErr {
	return a.NonNil()
}
`,
		"c/c.go": `package c

import "example.com/realcorpusxpkg/b"

func BoxMayNil(fail bool) error {
	return b.ForwardMayNil(fail)
}

func BoxNonNil() error {
	return b.ForwardNonNil()
}
`,
	}
	for rel, content := range files {
		full := filepath.Join(tmpDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("MkdirAll(%s): %v", full, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("WriteFile(%s): %v", full, err)
		}
	}

	xpkgCorpus, err := buildRealCorpusForDir(tmpDir, []string{"./c", "./a", "./b"})
	if err != nil {
		t.Fatalf("buildRealCorpusForDir(xpkg): %v", err)
	}
	if len(xpkgCorpus.pkgs) != 3 {
		t.Fatalf("xpkg loaded %d packages, want 3", len(xpkgCorpus.pkgs))
	}
	wantOrder := []string{
		"example.com/realcorpusxpkg/a",
		"example.com/realcorpusxpkg/b",
		"example.com/realcorpusxpkg/c",
	}
	for i, want := range wantOrder {
		if xpkgCorpus.pkgs[i].pkgPath != want {
			t.Fatalf("xpkg topo order[%d] = %s, want %s", i, xpkgCorpus.pkgs[i].pkgPath, want)
		}
	}
	if xpkgCorpus.exportedFuncFacts == 0 {
		t.Fatal("expected exportedFuncFacts > 0 for cross-package corpus")
	}
	if xpkgCorpus.importedCrossPkgFacts == 0 {
		t.Fatal("expected importedCrossPkgFacts > 0 for cross-package corpus")
	}

	// Confirm the captured downstream pass for package c sees b's propagated FuncFacts
	// and reports ERR004 only for BoxMayNil (not BoxNonNil) under both engines.
	pkgC := xpkgCorpus.pkgs[2]
	checkPkgC := func(name string, solve func(context.Context, []gusseterr.FuncIR) (gusseterr.PackageResult, error), usedRust bool) {
		var diags []analysis.Diagnostic
		passCopy := *pkgC.pass
		passCopy.Report = func(d analysis.Diagnostic) {
			diags = append(diags, d)
		}
		var runErr error
		withSolver(solve, usedRust, func() {
			_, runErr = Analyzer.Run(&passCopy)
		})
		if runErr != nil {
			t.Fatalf("Analyzer.Run(c, %s): %v", name, runErr)
		}
		if len(diags) != 1 || diags[0].Category != TypedNilError {
			t.Fatalf("Analyzer.Run(c, %s): got %d diagnostics (%+v), want exactly 1 %s diagnostic", name, len(diags), diags, TypedNilError)
		}
	}
	checkPkgC("GoOracle", gusseterr.SolveOracle, false)
	if gusseterr.NativeActive() {
		checkPkgC("RustGusset", gusseterr.Solve, true)
	}
}

func TestRealCorpusRustOracleParity(t *testing.T) {
	corpus := loadRealCorpus(t)
	ctx := context.Background()

	type capturedDiag struct {
		pos      string
		category string
		message  string
	}

	runAnalyzerWith := func(pkg *realCorpusPkg, solve func(context.Context, []gusseterr.FuncIR) (gusseterr.PackageResult, error), usedRust bool) (*Summary, []capturedDiag) {
		var diags []capturedDiag
		passCopy := *pkg.pass
		passCopy.Report = func(d analysis.Diagnostic) {
			posn := passCopy.Fset.Position(d.Pos)
			diags = append(diags, capturedDiag{
				pos:      fmt.Sprintf("%s:%d:%d", posn.Filename, posn.Line, posn.Column),
				category: d.Category,
				message:  d.Message,
			})
		}
		var (
			res any
			err error
		)
		withSolver(solve, usedRust, func() {
			res, err = Analyzer.Run(&passCopy)
		})
		if err != nil {
			t.Fatalf("Analyzer.Run(%s, usedRust=%v) failed: %v", pkg.pkgPath, usedRust, err)
		}
		sum, ok := res.(*Summary)
		if !ok || sum == nil {
			t.Fatalf("Analyzer.Run(%s) returned %T, want *Summary", pkg.pkgPath, res)
		}
		if sum.UsedRustGusset != usedRust {
			t.Fatalf("Analyzer.Run(%s): UsedRustGusset = %v, want %v", pkg.pkgPath, sum.UsedRustGusset, usedRust)
		}
		return sum, diags
	}

	totalOracleDiags := 0
	for _, pkg := range corpus.pkgs {
		oracleIRRes, err := gusseterr.SolveOracle(ctx, pkg.irFuncs)
		if err != nil {
			t.Fatalf("SolveOracle(%s): %v", pkg.pkgPath, err)
		}
		oracleSum, oracleDiags := runAnalyzerWith(pkg, gusseterr.SolveOracle, false)
		totalOracleDiags += len(oracleDiags)

		if !gusseterr.NativeActive() {
			continue
		}

		rustIRRes, err := gusseterr.Solve(ctx, pkg.irFuncs)
		if err != nil {
			t.Fatalf("Solve(%s): %v", pkg.pkgPath, err)
		}
		if !slices.Equal(rustIRRes.Findings, oracleIRRes.Findings) {
			t.Fatalf("%s: Solve vs SolveOracle findings mismatch: rust=%d oracle=%d",
				pkg.pkgPath, len(rustIRRes.Findings), len(oracleIRRes.Findings))
		}
		if !slices.Equal(rustIRRes.MayReturnNil, oracleIRRes.MayReturnNil) {
			t.Fatalf("%s: Solve vs SolveOracle MayReturnNil mismatch", pkg.pkgPath)
		}

		rustSum, rustDiags := runAnalyzerWith(pkg, gusseterr.Solve, true)
		if rustSum.FunctionsAnalyzed != oracleSum.FunctionsAnalyzed ||
			rustSum.FindingsReported != oracleSum.FindingsReported ||
			rustSum.FindingsMuted != oracleSum.FindingsMuted ||
			rustSum.FindingsUnsited != oracleSum.FindingsUnsited {
			t.Fatalf("%s: Summary mismatch: rust=%+v oracle=%+v", pkg.pkgPath, rustSum, oracleSum)
		}
		if !slices.Equal(rustDiags, oracleDiags) {
			t.Fatalf("%s: diagnostics mismatch:\nrust:   %+v\noracle: %+v", pkg.pkgPath, rustDiags, oracleDiags)
		}
	}

	t.Logf("verified parity across %d packages (%d funcs, %d diagnostics, native=%v)",
		len(corpus.pkgs), corpus.totalFuncs, totalOracleDiags, gusseterr.NativeActive())
}

func BenchmarkSafeErrRealCorpusAB(b *testing.B) {
	corpus := loadRealCorpus(b)
	ctx := context.Background()

	b.Run("LowerOnly", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(corpus.totalFrameBytes))
		for b.Loop() {
			total := 0
			for _, pkg := range corpus.pkgs {
				pb := newPackageBuilder(pkg.pass, pkg.funcs)
				ir := pb.lowerAll()
				total += len(ir)
			}
			if total != corpus.totalFuncs {
				b.Fatalf("lowerAll returned %d funcs, want %d", total, corpus.totalFuncs)
			}
		}
		reportBenchMetrics(b, corpus.totalFrameBytes, false)
	})

	b.Run("SolveOnly/GoOracle", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(corpus.totalFrameBytes))
		for b.Loop() {
			for _, pkg := range corpus.pkgs {
				if _, err := gusseterr.SolveOracle(ctx, pkg.irFuncs); err != nil {
					b.Fatalf("SolveOracle(%s) failed: %v", pkg.pkgPath, err)
				}
			}
		}
		reportBenchMetrics(b, corpus.totalFrameBytes, false)
	})

	b.Run("SolveOnly/RustGusset", func(b *testing.B) {
		requireNative(b)
		b.ReportAllocs()
		b.SetBytes(int64(corpus.totalFrameBytes))
		for b.Loop() {
			for _, pkg := range corpus.pkgs {
				if _, err := gusseterr.Solve(ctx, pkg.irFuncs); err != nil {
					b.Fatalf("Solve(%s) failed: %v", pkg.pkgPath, err)
				}
			}
		}
		reportBenchMetrics(b, corpus.totalFrameBytes, true)
	})

	b.Run("LowerAndSolve/GoOracle", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(corpus.totalFrameBytes))
		for b.Loop() {
			for _, pkg := range corpus.pkgs {
				pb := newPackageBuilder(pkg.pass, pkg.funcs)
				ir := pb.lowerAll()
				if _, err := gusseterr.SolveOracle(ctx, ir); err != nil {
					b.Fatalf("SolveOracle(%s) failed: %v", pkg.pkgPath, err)
				}
			}
		}
		reportBenchMetrics(b, corpus.totalFrameBytes, false)
	})

	b.Run("LowerAndSolve/RustGusset", func(b *testing.B) {
		requireNative(b)
		b.ReportAllocs()
		b.SetBytes(int64(corpus.totalFrameBytes))
		for b.Loop() {
			for _, pkg := range corpus.pkgs {
				pb := newPackageBuilder(pkg.pass, pkg.funcs)
				ir := pb.lowerAll()
				if _, err := gusseterr.Solve(ctx, ir); err != nil {
					b.Fatalf("Solve(%s) failed: %v", pkg.pkgPath, err)
				}
			}
		}
		reportBenchMetrics(b, corpus.totalFrameBytes, true)
	})

	b.Run("FullAnalyzer/GoOracle", func(b *testing.B) {
		withSolver(gusseterr.SolveOracle, false, func() {
			b.ReportAllocs()
			b.SetBytes(int64(corpus.totalFrameBytes))
			for b.Loop() {
				for _, pkg := range corpus.pkgs {
					res, err := Analyzer.Run(pkg.pass)
					if err != nil {
						b.Fatalf("Analyzer.Run(%s, GoOracle) failed: %v", pkg.pkgPath, err)
					}
					sum, ok := res.(*Summary)
					if !ok || sum == nil {
						b.Fatalf("unexpected summary type: %T", res)
					}
					if sum.UsedRustGusset {
						b.Fatalf("UsedRustGusset = true, want false for GoOracle")
					}
				}
			}
			reportBenchMetrics(b, corpus.totalFrameBytes, false)
		})
	})

	b.Run("FullAnalyzer/RustGusset", func(b *testing.B) {
		requireNative(b)
		withSolver(gusseterr.Solve, true, func() {
			b.ReportAllocs()
			b.SetBytes(int64(corpus.totalFrameBytes))
			for b.Loop() {
				for _, pkg := range corpus.pkgs {
					res, err := Analyzer.Run(pkg.pass)
					if err != nil {
						b.Fatalf("Analyzer.Run(%s, RustGusset) failed: %v", pkg.pkgPath, err)
					}
					sum, ok := res.(*Summary)
					if !ok || sum == nil {
						b.Fatalf("unexpected summary type: %T", res)
					}
					if !sum.UsedRustGusset {
						b.Fatalf("UsedRustGusset = false, want true for RustGusset")
					}
				}
			}
			reportBenchMetrics(b, corpus.totalFrameBytes, true)
		})
	})
}
