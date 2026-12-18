package gusseterr_test

import (
	"context"
	"fmt"
	"math/rand/v2"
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
		{"TinyPkg_1Func", 1, 12},
		{"SmallPkg_4Funcs", 4, 12},
		{"SmallPkg_8Funcs", 8, 12},
		{"SmallPkg_10Funcs", 10, 12},
		{"MediumPkg_50Funcs", 50, 16},
		{"LargePkg_200Funcs", 200, 20},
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
