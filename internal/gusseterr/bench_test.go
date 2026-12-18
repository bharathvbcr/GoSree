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
		// Inline frames (<= maxInlineFrame = 4096 B -> Gusset h.Call):
		{"TinyPkg_1Func", 1, 4},       // 271 B
		{"SmallPkg_5Funcs", 5, 8},     // 2,045 B (~2.0 KB)
		{"InlinePkg_12Funcs", 12, 10}, // 3,701 B (~3.7 KB)
		// Buffer frames (> maxInlineFrame = 4096 B -> Gusset h.CallBuffer):
		{"Crossover8K_18Funcs", 18, 12},  // 8,460 B (~8.5 KB)
		{"Crossover16K_28Funcs", 28, 16}, // 16,207 B (~16.2 KB)
		{"MediumPkg_50Funcs", 50, 16},    // 28,904 B (~28.9 KB)
		{"LargePkg_200Funcs", 200, 20},   // 132,063 B (~132 KB)
	} {
		rng := rand.New(rand.NewPCG(42, 99))
		pkg := buildRandomPackage(rng, tc.nFuncs, tc.blocks)
		req, err := gusseterr.EncodePackage(pkg)
		if err != nil {
			b.Fatal(err)
		}
		// Warm up shared Gusset handle before timed loops.
		if _, err := gusseterr.SolveFrame(ctx, req); err != nil {
			b.Fatal(err)
		}

		b.Run(tc.name+"/GoOracle", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(req)))
			for b.Loop() {
				out, err := gusseterr.SolveFrameOracle(ctx, req)
				if err != nil || len(out) == 0 {
					b.Fatalf("oracle failed: %v", err)
				}
			}
		})

		b.Run(tc.name+"/RustGusset", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(req)))
			for b.Loop() {
				out, err := gusseterr.SolveFrame(ctx, req)
				if err != nil || len(out) == 0 {
					b.Fatalf("gusset failed: %v", err)
				}
			}
		})
	}
}
