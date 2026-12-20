package gusseterr_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"runtime"
	"sync"
	"testing"

	"github.com/bharathvbcr/gosree/internal/gusseterr"
)

func requireNative(b *testing.B) {
	b.Helper()
	if !gusseterr.NativeActive() {
		b.Skip("native Rust Gusset engine inactive (CGO_ENABLED=0 or !unix)")
	}
}

func runParallelBench(b *testing.B, fn func() error) {
	b.Helper()
	var (
		errOnce  sync.Once
		firstErr error
	)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if err := fn(); err != nil {
				errOnce.Do(func() { firstErr = err })
				return
			}
		}
	})
	if firstErr != nil {
		b.Fatal(firstErr)
	}
}

func BenchmarkSolvePackageAB(b *testing.B) {
	ctx := context.Background()
	cases := []struct {
		name   string
		nFuncs int
		blocks int
	}{
		// Inline frames (<= maxInlineFrame = 4096 B -> Gusset h.Call):
		{"TinyPkg_1Func", 1, 4},       // 271 B
		{"SmallPkg_5Funcs", 5, 8},     // 2,045 B (~2.0 KB)
		{"InlinePkg_12Funcs", 12, 10}, // 3,701 B (~3.7 KB)
		// Small-package crossover cases (#45):
		{"SmallPkg_4Funcs", 4, 12},
		{"SmallPkg_8Funcs", 8, 12},
		{"SmallPkg_10Funcs", 10, 12},
		// Buffer frames (> maxInlineFrame = 4096 B -> Gusset h.CallBuffer):
		{"Crossover8K_18Funcs", 18, 12},  // 8,460 B (~8.5 KB)
		{"Crossover16K_28Funcs", 28, 16}, // 16,207 B (~16.2 KB)
		{"MediumPkg_50Funcs", 50, 16},    // 28,904 B (~28.9 KB)
		{"LargePkg_200Funcs", 200, 20},   // 132,063 B (~132 KB)
	}

	for _, tc := range cases {
		rng := rand.New(rand.NewPCG(42, 99))
		pkg := buildRandomPackage(rng, tc.nFuncs, tc.blocks)
		req, err := gusseterr.EncodePackage(pkg)
		if err != nil {
			b.Fatal(err)
		}
		if gusseterr.NativeActive() {
			// Warm up shared Gusset handle before timed loops.
			if _, err := gusseterr.SolveFrame(ctx, req); err != nil {
				b.Fatal(err)
			}
		}

		b.Run(tc.name+"/SolveFrame/GoOracle", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(req)))
			for b.Loop() {
				out, err := gusseterr.SolveFrameOracle(ctx, req)
				if err != nil || len(out) == 0 {
					b.Fatalf("oracle failed: %v", err)
				}
			}
			b.ReportMetric(float64(len(req)), "frame-B")
		})

		b.Run(tc.name+"/SolveFrame/RustGusset", func(b *testing.B) {
			requireNative(b)
			b.ReportAllocs()
			b.SetBytes(int64(len(req)))
			for b.Loop() {
				out, err := gusseterr.SolveFrame(ctx, req)
				if err != nil || len(out) == 0 {
					b.Fatalf("gusset failed: %v", err)
				}
			}
			b.ReportMetric(float64(len(req)), "frame-B")
			b.ReportMetric(float64(gusseterr.RustAllocatedBytes()), "rust-live-B")
		})

		b.Run(tc.name+"/EndToEndSolve/GoOracle", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(req)))
			for b.Loop() {
				if _, err := gusseterr.SolveOracle(ctx, pkg); err != nil {
					b.Fatalf("oracle solve failed: %v", err)
				}
			}
			b.ReportMetric(float64(len(req)), "frame-B")
		})

		b.Run(tc.name+"/EndToEndSolve/RustGusset", func(b *testing.B) {
			requireNative(b)
			b.ReportAllocs()
			b.SetBytes(int64(len(req)))
			for b.Loop() {
				if _, err := gusseterr.Solve(ctx, pkg); err != nil {
					b.Fatalf("gusset solve failed: %v", err)
				}
			}
			b.ReportMetric(float64(len(req)), "frame-B")
			b.ReportMetric(float64(gusseterr.RustAllocatedBytes()), "rust-live-B")
		})

		b.Run(tc.name+"/ParallelSolveFrame/GoOracle", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(req)))
			runParallelBench(b, func() error {
				out, err := gusseterr.SolveFrameOracle(ctx, req)
				if err != nil || len(out) == 0 {
					return fmt.Errorf("oracle failed: %w", err)
				}
				return nil
			})
			b.ReportMetric(float64(len(req)), "frame-B")
		})

		b.Run(tc.name+"/ParallelSolveFrame/RustGusset", func(b *testing.B) {
			requireNative(b)
			b.ReportAllocs()
			b.SetBytes(int64(len(req)))
			runParallelBench(b, func() error {
				out, err := gusseterr.SolveFrame(ctx, req)
				if err != nil || len(out) == 0 {
					return fmt.Errorf("gusset failed: %w", err)
				}
				return nil
			})
			b.ReportMetric(float64(len(req)), "frame-B")
			b.ReportMetric(float64(gusseterr.RustAllocatedBytes()), "rust-live-B")
		})

		b.Run(tc.name+"/ParallelEndToEndSolve/GoOracle", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(req)))
			runParallelBench(b, func() error {
				if _, err := gusseterr.SolveOracle(ctx, pkg); err != nil {
					return fmt.Errorf("oracle solve failed: %w", err)
				}
				return nil
			})
			b.ReportMetric(float64(len(req)), "frame-B")
		})

		b.Run(tc.name+"/ParallelEndToEndSolve/RustGusset", func(b *testing.B) {
			requireNative(b)
			b.ReportAllocs()
			b.SetBytes(int64(len(req)))
			runParallelBench(b, func() error {
				if _, err := gusseterr.Solve(ctx, pkg); err != nil {
					return fmt.Errorf("gusset solve failed: %w", err)
				}
				return nil
			})
			b.ReportMetric(float64(len(req)), "frame-B")
			b.ReportMetric(float64(gusseterr.RustAllocatedBytes()), "rust-live-B")
		})
	}
}

func BenchmarkSolvePackageParallel(b *testing.B) {
	ctx := context.Background()
	procs := runtime.GOMAXPROCS(0)
	for _, tc := range []struct {
		name   string
		nFuncs int
		blocks int
	}{
		{"MediumPkg_50Funcs", 50, 16},
		{"LargePkg_200Funcs", 200, 20},
	} {
		rng := rand.New(rand.NewPCG(42, 99))
		pkg := buildRandomPackage(rng, tc.nFuncs, tc.blocks)
		req, err := gusseterr.EncodePackage(pkg)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := gusseterr.SolveFrame(ctx, req); err != nil {
			b.Fatal(err)
		}

		for _, g := range []int{1, 4, 16, 64} {
			name := fmt.Sprintf("%s/RustGusset/g=%d", tc.name, g)
			b.Run(name, func(b *testing.B) {
				b.ReportAllocs()
				b.SetBytes(int64(len(req)))
				if g == 1 {
					for b.Loop() {
						out, err := gusseterr.SolveFrame(ctx, req)
						if err != nil || len(out) == 0 {
							b.Fatalf("gusset failed: %v", err)
						}
					}
				} else {
					p := (g + procs - 1) / procs
					b.SetParallelism(p)
					b.RunParallel(func(pb *testing.PB) {
						for pb.Next() {
							out, err := gusseterr.SolveFrame(ctx, req)
							if err != nil || len(out) == 0 {
								b.Errorf("gusset failed: %v", err)
								return
							}
						}
					})
				}
				b.ReportMetric(float64(gusseterr.RustAllocatedBytes()), "rust-live-B")
			})
		}
	}
}
