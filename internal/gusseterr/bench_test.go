package gusseterr_test

import (
	"context"
	"math/rand/v2"
	"testing"

	"github.com/bharathvbcr/gosree/internal/gusseterr"
)

func BenchmarkSolvePackageAB(b *testing.B) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		nFuncs int
		blocks int
	}{
		{"F001_B04", 1, 4},
		{"F002_B08", 2, 8},
		{"F005_B12", 5, 12},
		{"F010_B12", 10, 12},
		{"F025_B16", 25, 16},
		{"F050_B16", 50, 16},
		{"F200_B20", 200, 20},
	} {
		rng := rand.New(rand.NewPCG(42, 99))
		pkg := buildRandomPackage(rng, tc.nFuncs, tc.blocks)
		req, err := gusseterr.EncodePackage(pkg)
		if err != nil {
			b.Fatal(err)
		}
		// Warm up shared Gusset handle before timed loops when native engine is active.
		if gusseterr.NativeActive() {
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
		})

		b.Run(tc.name+"/SolveFrame/RustGusset", func(b *testing.B) {
			if !gusseterr.NativeActive() {
				b.Skip("native Rust Gusset engine inactive (!unix or !cgo)")
			}
			b.ReportAllocs()
			b.SetBytes(int64(len(req)))
			for b.Loop() {
				out, err := gusseterr.SolveFrame(ctx, req)
				if err != nil || len(out) == 0 {
					b.Fatalf("gusset failed: %v", err)
				}
			}
			b.ReportMetric(float64(gusseterr.RustAllocatedBytes()), "rust-live-B")
		})

		b.Run(tc.name+"/EndToEndSolve/GoOracle", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(req)))
			for b.Loop() {
				res, err := gusseterr.SolveOracle(ctx, pkg)
				if err != nil || len(res.MayReturnNil) != tc.nFuncs {
					b.Fatalf("oracle end-to-end failed: err=%v funcs=%d", err, len(res.MayReturnNil))
				}
			}
		})

		b.Run(tc.name+"/EndToEndSolve/RustGusset", func(b *testing.B) {
			if !gusseterr.NativeActive() {
				b.Skip("native Rust Gusset engine inactive (!unix or !cgo)")
			}
			b.ReportAllocs()
			b.SetBytes(int64(len(req)))
			for b.Loop() {
				res, err := gusseterr.Solve(ctx, pkg)
				if err != nil || len(res.MayReturnNil) != tc.nFuncs {
					b.Fatalf("gusset end-to-end failed: err=%v funcs=%d", err, len(res.MayReturnNil))
				}
			}
			b.ReportMetric(float64(gusseterr.RustAllocatedBytes()), "rust-live-B")
		})

		b.Run(tc.name+"/SolveFrameParallel/GoOracle", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(req)))
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					out, err := gusseterr.SolveFrameOracle(ctx, req)
					if err != nil || len(out) == 0 {
						b.Errorf("oracle parallel failed: %v", err)
						return
					}
				}
			})
		})

		b.Run(tc.name+"/SolveFrameParallel/RustGusset", func(b *testing.B) {
			if !gusseterr.NativeActive() {
				b.Skip("native Rust Gusset engine inactive (!unix or !cgo)")
			}
			b.ReportAllocs()
			b.SetBytes(int64(len(req)))
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					out, err := gusseterr.SolveFrame(ctx, req)
					if err != nil || len(out) == 0 {
						b.Errorf("gusset parallel failed: %v", err)
						return
					}
				}
			})
			b.ReportMetric(float64(gusseterr.RustAllocatedBytes()), "rust-live-B")
		})
	}
}
