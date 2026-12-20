package gusseterr_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"

	"github.com/bharathvbcr/gosree/internal/gusseterr"
)

type benchCase struct {
	name   string
	nFuncs int
	blocks int
}

var benchPackageCases = []benchCase{
	{"TinyPkg_1Func", 1, 4},
	{"SmallPkg_4Funcs", 4, 8},
	{"SmallPkg_8Funcs", 8, 10},
	{"SmallPkg_12Funcs", 12, 10},
	{"CrossoverPkg_16Funcs", 16, 12},
	{"CrossoverPkg_24Funcs", 24, 14},
	{"MediumPkg_50Funcs", 50, 16},
	{"LargePkg_200Funcs", 200, 20},
}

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

func BenchmarkSolveEndToEnd(b *testing.B) {
	ctx := context.Background()
	for _, tc := range benchPackageCases {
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

		b.Run(tc.name+"/SolveOracle", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(req)))
			for b.Loop() {
				if _, err := gusseterr.SolveOracle(ctx, pkg); err != nil {
					b.Fatalf("SolveOracle failed: %v", err)
				}
			}
			b.ReportMetric(float64(len(req)), "frame-B")
		})

		b.Run(tc.name+"/SolveNative", func(b *testing.B) {
			requireNative(b)
			b.ReportAllocs()
			b.SetBytes(int64(len(req)))
			for b.Loop() {
				enc, err := gusseterr.EncodePackage(pkg)
				if err != nil {
					b.Fatalf("EncodePackage failed: %v", err)
				}
				resp, err := gusseterr.SolveFrame(ctx, enc)
				if err != nil {
					b.Fatalf("SolveFrame failed: %v", err)
				}
				if _, err := gusseterr.DecodeResult(resp); err != nil {
					b.Fatalf("DecodeResult failed: %v", err)
				}
			}
			b.ReportMetric(float64(len(req)), "frame-B")
		})

		b.Run(tc.name+"/Solve", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(req)))
			for b.Loop() {
				if _, err := gusseterr.Solve(ctx, pkg); err != nil {
					b.Fatalf("Solve failed: %v", err)
				}
			}
			b.ReportMetric(float64(len(req)), "frame-B")
		})
	}
}
