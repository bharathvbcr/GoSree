package gusseterr_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"testing"

	"github.com/bharathvbcr/gosree/internal/gusseterr"
)

// TestWriteBenchFrame writes the frame BenchmarkSolveFrameFile solves, so two builds can be
// compared on byte-identical input: GUSSETERR_WRITE_FRAME=<path> go test -run TestWriteBenchFrame.
func TestWriteBenchFrame(t *testing.T) {
	path := os.Getenv("GUSSETERR_WRITE_FRAME")
	if path == "" {
		t.Skip("GUSSETERR_WRITE_FRAME not set")
	}
	req, err := gusseterr.EncodePackage(buildRandomPackage(rand.New(rand.NewPCG(42, 99)), 200, 20))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, req, 0o600); err != nil {
		t.Fatal(err)
	}
}

// BenchmarkSolveFrameFile solves the frame in GUSSETERR_BENCH_FRAME with both engines. Unlike
// BenchmarkSolvePackageAB it does not depend on the generator, so builds compare like with like.
func BenchmarkSolveFrameFile(b *testing.B) {
	path := os.Getenv("GUSSETERR_BENCH_FRAME")
	if path == "" {
		b.Skip("GUSSETERR_BENCH_FRAME not set")
	}
	req, err := os.ReadFile(path)
	if err != nil {
		b.Fatal(err)
	}
	pkg, err := gusseterr.DecodePackage(req)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	if gusseterr.NativeActive() {
		if _, err := gusseterr.SolveFrame(ctx, req); err != nil {
			b.Fatal(err)
		}
	}

	b.Run("SolveFrame/GoOracle", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(req)))
		for b.Loop() {
			if _, err := gusseterr.SolveFrameOracle(ctx, req); err != nil {
				b.Fatal(err)
			}
		}
		b.ReportMetric(float64(len(req)), "frame-B")
	})

	b.Run("SolveFrame/RustGusset", func(b *testing.B) {
		requireNative(b)
		b.ReportAllocs()
		b.SetBytes(int64(len(req)))
		for b.Loop() {
			if _, err := gusseterr.SolveFrame(ctx, req); err != nil {
				b.Fatal(err)
			}
		}
		b.ReportMetric(float64(len(req)), "frame-B")
		b.ReportMetric(float64(gusseterr.RustAllocatedBytes()), "rust-live-B")
	})

	b.Run("EndToEndSolve/GoOracle", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(req)))
		for b.Loop() {
			if _, err := gusseterr.SolveOracle(ctx, pkg); err != nil {
				b.Fatal(err)
			}
		}
		b.ReportMetric(float64(len(req)), "frame-B")
	})

	b.Run("EndToEndSolve/RustGusset", func(b *testing.B) {
		requireNative(b)
		b.ReportAllocs()
		b.SetBytes(int64(len(req)))
		for b.Loop() {
			if _, err := gusseterr.Solve(ctx, pkg); err != nil {
				b.Fatal(err)
			}
		}
		b.ReportMetric(float64(len(req)), "frame-B")
		b.ReportMetric(float64(gusseterr.RustAllocatedBytes()), "rust-live-B")
	})

	b.Run("ParallelSolveFrame/GoOracle", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(req)))
		runParallelBench(b, func() error {
			if _, err := gusseterr.SolveFrameOracle(ctx, req); err != nil {
				return fmt.Errorf("oracle failed: %w", err)
			}
			return nil
		})
		b.ReportMetric(float64(len(req)), "frame-B")
	})

	b.Run("ParallelSolveFrame/RustGusset", func(b *testing.B) {
		requireNative(b)
		b.ReportAllocs()
		b.SetBytes(int64(len(req)))
		runParallelBench(b, func() error {
			if _, err := gusseterr.SolveFrame(ctx, req); err != nil {
				return fmt.Errorf("gusset failed: %w", err)
			}
			return nil
		})
		b.ReportMetric(float64(len(req)), "frame-B")
		b.ReportMetric(float64(gusseterr.RustAllocatedBytes()), "rust-live-B")
	})
}
