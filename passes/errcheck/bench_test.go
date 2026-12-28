package errcheck

import (
	"context"
	"fmt"
	"go/types"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"
	"golang.org/x/tools/go/analysis/passes/buildssa"
	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/internal/gusseterr"
)

type benchFixture struct {
	pass       *analysis.Pass
	funcs      []*ssa.Function
	irFuncs    []gusseterr.FuncIR
	frameBytes int
}

func requireNative(b *testing.B) {
	b.Helper()
	if !gusseterr.NativeActive() {
		b.Skip("native Rust Gusset engine inactive (CGO_ENABLED=0 or not Linux/macOS)")
	}
}

func reportBenchMetrics(b *testing.B, frameBytes int, includeRustLive bool) {
	b.Helper()
	b.ReportMetric(float64(frameBytes), "frame-B")
	if includeRustLive && gusseterr.NativeActive() {
		b.ReportMetric(float64(gusseterr.RustAllocatedBytes()), "rust-live-B")
	}
}

// generateBenchPackage synthesizes a realistic Go package with exact function count nFuncs.
// It exercises (T, error) tuple unwraps, error-checking branches, concrete pointer error types,
// writable resource Close() patterns, and intra-package calls.
func generateBenchPackage(nFuncs int) string {
	var src strings.Builder
	src.WriteString("package benchpkg\n\n")

	if nFuncs == 1 {
		src.WriteString(`func Handle0(x int, step func(int) (int, error)) (int, error) {
	v, err := step(x)
	if err != nil {
		return 0, err
	}
	if v > 10 {
		v2, err := step(v)
		if err != nil {
			return 0, err
		}
		v += v2
	}
	return v + 1, nil
}
`)
		return src.String()
	}

	// 3 helper methods (benchErr.Error, benchWriter.Write, benchWriter.Close) plus nFuncs-3 functions.
	src.WriteString(`type benchErr struct {
	code int
}

func (e *benchErr) Error() string { return "bench error" }

type benchWriter struct {
	n int
}

func (w *benchWriter) Write(p []byte) (int, error) {
	w.n += len(p)
	if w.n < 0 {
		return 0, &benchErr{code: 1}
	}
	return len(p), nil
}

func (w *benchWriter) Close() error {
	if w.n < 0 {
		return &benchErr{code: 2}
	}
	return nil
}
`)

	remaining := nFuncs - 3
	for i := range remaining {
		switch i % 4 {
		case 0:
			// Concrete error pointer producer (may return nil when ok).
			fmt.Fprintf(&src, `
func check%d(x int) *benchErr {
	if x < 0 {
		return &benchErr{code: %d}
	}
	return nil
}
`, i, i+1)
		case 1:
			// Fallible (int, error) helper with checked branches.
			prev := i - 1
			fmt.Fprintf(&src, `
func step%d(x int) (int, error) {
	if e := check%d(x); e != nil {
		return 0, e
	}
	if x == 0 {
		return 1, nil
	}
	return x + %d, nil
}
`, i, prev, i)
		case 2:
			// Writable resource lifecycle with checked Write and Close.
			prev := i - 1
			fmt.Fprintf(&src, `
func write%d(x int, buf []byte) (int, error) {
	v, err := step%d(x)
	if err != nil {
		return 0, err
	}
	w := &benchWriter{n: v}
	n, err := w.Write(buf)
	if err != nil {
		_ = w.Close()
		return 0, err
	}
	if err := w.Close(); err != nil {
		return 0, err
	}
	return n + v, nil
}
`, i, prev)
		default:
			// Multi-step orchestration with companion unwrap and loop.
			prev := i - 2
			fmt.Fprintf(&src, `
func run%d(x int) (int, error) {
	total := 0
	for k := 0; k < 3; k++ {
		v, err := step%d(x + k)
		if err != nil {
			return 0, err
		}
		total += v
	}
	return total, nil
}
`, i, prev)
		}
	}
	return src.String()
}

// buildBenchFixture generates, type-checks, and runs annot + buildssa once outside the timed loop,
// returning a reusable *analysis.Pass with no-op Report and ExportObjectFact callbacks.
func buildBenchFixture(b *testing.B, nFuncs int) *benchFixture {
	b.Helper()
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"benchpkg/bench.go": generateBenchPackage(nFuncs),
	})
	if err != nil {
		b.Fatalf("WriteFiles(%d): %v", nFuncs, err)
	}
	b.Cleanup(cleanup)

	var captured *analysis.Pass
	probe := &analysis.Analyzer{
		Name:     "benchprobe",
		Doc:      "captures analysis.Pass with annot and buildssa results for benchmarking",
		Requires: []*analysis.Analyzer{annot.Analyzer, buildssa.Analyzer},
		Run: func(pass *analysis.Pass) (any, error) {
			clone := *pass
			clone.Analyzer = Analyzer
			clone.Report = func(analysis.Diagnostic) {}
			clone.ExportObjectFact = func(types.Object, analysis.Fact) {}
			captured = &clone
			return nil, nil
		},
	}

	results := analysistest.Run(discardT{}, dir, probe, "benchpkg")
	if len(results) != 1 || results[0].Err != nil || captured == nil {
		b.Fatalf("failed to build fixture for %d funcs: results=%d", nFuncs, len(results))
	}

	ssaRes := captured.ResultOf[buildssa.Analyzer].(*buildssa.SSA)
	var extraRoots []*ssa.Function
	if ssaRes.Pkg != nil {
		if pkgInit := ssaRes.Pkg.Func("init"); pkgInit != nil {
			extraRoots = pkgInit.AnonFuncs
		}
	}
	funcs := collectPackageFuncs(ssaRes.SrcFuncs, extraRoots...)
	if len(funcs) != nFuncs {
		b.Fatalf("fixture func count = %d, want %d", len(funcs), nFuncs)
	}

	pb := newPackageBuilder(captured, funcs)
	irFuncs := pb.lowerAll()
	frame, err := gusseterr.EncodePackage(irFuncs)
	if err != nil {
		b.Fatalf("EncodePackage(%d): %v", nFuncs, err)
	}

	if gusseterr.NativeActive() {
		// Warm up shared Gusset handle before timed loops.
		if _, err := gusseterr.Solve(context.Background(), irFuncs); err != nil {
			b.Fatalf("warmup Solve(%d): %v", nFuncs, err)
		}
	}

	return &benchFixture{
		pass:       captured,
		funcs:      funcs,
		irFuncs:    irFuncs,
		frameBytes: len(frame),
	}
}

func BenchmarkSafeErrAnalyzer(b *testing.B) {
	ctx := context.Background()
	sizes := []struct {
		name   string
		nFuncs int
	}{
		{"TinyPkg_1Func", 1},
		{"SmallPkg_5Funcs", 5},
		{"MediumPkg_50Funcs", 50},
		{"LargePkg_200Funcs", 200},
	}

	for _, tc := range sizes {
		fx := buildBenchFixture(b, tc.nFuncs)

		b.Run(tc.name+"/FullAnalyzer/GoOracle", func(b *testing.B) {
			withSolver(gusseterr.SolveOracle, false, func() {
				b.ReportAllocs()
				b.SetBytes(int64(fx.frameBytes))
				for b.Loop() {
					res, err := Analyzer.Run(fx.pass)
					if err != nil {
						b.Fatalf("Analyzer.Run (GoOracle) failed: %v", err)
					}
					sum, ok := res.(*Summary)
					if !ok || sum == nil {
						b.Fatalf("unexpected summary type: %T", res)
					}
					if sum.UsedRustGusset {
						b.Fatalf("UsedRustGusset = true, want false for GoOracle")
					}
				}
				reportBenchMetrics(b, fx.frameBytes, false)
			})
		})

		b.Run(tc.name+"/FullAnalyzer/RustGusset", func(b *testing.B) {
			requireNative(b)
			withSolver(gusseterr.Solve, true, func() {
				b.ReportAllocs()
				b.SetBytes(int64(fx.frameBytes))
				for b.Loop() {
					res, err := Analyzer.Run(fx.pass)
					if err != nil {
						b.Fatalf("Analyzer.Run (RustGusset) failed: %v", err)
					}
					sum, ok := res.(*Summary)
					if !ok || sum == nil {
						b.Fatalf("unexpected summary type: %T", res)
					}
					if !sum.UsedRustGusset {
						b.Fatalf("UsedRustGusset = false, want true for RustGusset")
					}
				}
				reportBenchMetrics(b, fx.frameBytes, true)
			})
		})

		b.Run(tc.name+"/LowerOnly", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(fx.frameBytes))
			for b.Loop() {
				pb := newPackageBuilder(fx.pass, fx.funcs)
				ir := pb.lowerAll()
				if len(ir) != tc.nFuncs {
					b.Fatalf("lowerAll returned %d funcs, want %d", len(ir), tc.nFuncs)
				}
			}
			reportBenchMetrics(b, fx.frameBytes, false)
		})

		b.Run(tc.name+"/SolveOnly/GoOracle", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(fx.frameBytes))
			for b.Loop() {
				if _, err := gusseterr.SolveOracle(ctx, fx.irFuncs); err != nil {
					b.Fatalf("SolveOracle failed: %v", err)
				}
			}
			reportBenchMetrics(b, fx.frameBytes, false)
		})

		b.Run(tc.name+"/SolveOnly/RustGusset", func(b *testing.B) {
			requireNative(b)
			b.ReportAllocs()
			b.SetBytes(int64(fx.frameBytes))
			for b.Loop() {
				if _, err := gusseterr.Solve(ctx, fx.irFuncs); err != nil {
					b.Fatalf("Solve failed: %v", err)
				}
			}
			reportBenchMetrics(b, fx.frameBytes, true)
		})

		b.Run(tc.name+"/LowerAndSolve/GoOracle", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(fx.frameBytes))
			for b.Loop() {
				pb := newPackageBuilder(fx.pass, fx.funcs)
				ir := pb.lowerAll()
				if _, err := gusseterr.SolveOracle(ctx, ir); err != nil {
					b.Fatalf("SolveOracle failed: %v", err)
				}
			}
			reportBenchMetrics(b, fx.frameBytes, false)
		})

		b.Run(tc.name+"/LowerAndSolve/RustGusset", func(b *testing.B) {
			requireNative(b)
			b.ReportAllocs()
			b.SetBytes(int64(fx.frameBytes))
			for b.Loop() {
				pb := newPackageBuilder(fx.pass, fx.funcs)
				ir := pb.lowerAll()
				if _, err := gusseterr.Solve(ctx, ir); err != nil {
					b.Fatalf("Solve failed: %v", err)
				}
			}
			reportBenchMetrics(b, fx.frameBytes, true)
		})
	}
}
