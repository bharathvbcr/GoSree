package gusseterr_test

import (
	"context"
	"math/rand/v2"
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

func BenchmarkSolvePackageAB(b *testing.B) {
	ctx := context.Background()
	for _, tc := range benchPackageCases {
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
			b.ReportMetric(float64(len(req)), "frame-B")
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
			b.ReportMetric(float64(len(req)), "frame-B")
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
		// Warm up shared Gusset handle before timed loops.
		if _, err := gusseterr.SolveFrame(ctx, req); err != nil {
			b.Fatal(err)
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
