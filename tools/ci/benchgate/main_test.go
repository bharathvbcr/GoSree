package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const sampleAllocs = `goos: linux
pkg: github.com/bharathvbcr/gosree/cap
BenchmarkBorrowMut-4   	199692001	         0.55 ns/op	       0 B/op	       0 allocs/op
BenchmarkMove-4        	184437804	         0.63 ns/op	       0 B/op	       0 allocs/op
pkg: github.com/bharathvbcr/gosree/internal/gusseterr
BenchmarkSolveFrameFile/SolveFrame/RustGusset-4	      20	   5144813 ns/op	  25.67 MB/s	    132063 frame-B	      6864 rust-live-B	   16709 B/op	       8 allocs/op
PASS
`

func sampleGate() bounds {
	return bounds{
		"BorrowMut":                            0,
		"Move":                                 0,
		"SolveFrameFile/SolveFrame/RustGusset": 16,
	}
}

func TestAllocsPassesAtAndUnderBound(t *testing.T) {
	var out bytes.Buffer
	if err := checkAllocs(strings.NewReader(sampleAllocs), sampleGate(), &out); err != nil {
		t.Fatalf("clean samples rejected: %v", err)
	}
	if !strings.Contains(out.String(), "ok   BorrowMut:") {
		t.Errorf("expected ok summary in stdout, got %q", out.String())
	}
}

func TestAllocsFailsWhenOverBound(t *testing.T) {
	over := sampleAllocs + "BenchmarkBorrowMut-4 \t 1000 \t 1.0 ns/op \t 8 B/op \t 1 allocs/op\n"
	err := checkAllocs(strings.NewReader(over), sampleGate(), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "BorrowMut: 1 allocs/op exceeds the bound of 0") {
		t.Fatalf("want BorrowMut bound breach, got %v", err)
	}
	overRust := strings.Replace(sampleAllocs, "8 allocs/op", "17 allocs/op", 1)
	err = checkAllocs(strings.NewReader(overRust), sampleGate(), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "SolveFrameFile/SolveFrame/RustGusset: 17 allocs/op exceeds the bound of 16") {
		t.Fatalf("want RustGusset bound breach, got %v", err)
	}
}

func TestAllocsFailsWhenBenchmarkMissing(t *testing.T) {
	for name, in := range map[string]string{
		"empty":        "",
		"no -benchmem": "BenchmarkBorrowMut-4 \t 1000 \t 0.5 ns/op\nBenchmarkMove-4 \t 1000 \t 0.6 ns/op\n",
		"missing one":  "BenchmarkBorrowMut-4 \t 1000 \t 0.5 ns/op \t 0 B/op \t 0 allocs/op\n",
	} {
		err := checkAllocs(strings.NewReader(in), sampleGate(), &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "no allocs/op sample") {
			t.Errorf("%s: missing benchmark passed: %v", name, err)
		}
	}
}

func TestAllocsDoesNotPrefixMatch(t *testing.T) {
	in := "BenchmarkBorrowMutExtra-4 \t 1 \t 1 ns/op \t 9 B/op \t 9 allocs/op\n" + sampleAllocs
	if err := checkAllocs(strings.NewReader(in), sampleGate(), &bytes.Buffer{}); err != nil {
		t.Fatalf("unrelated benchmark tripped gate: %v", err)
	}
}

func TestBoundsRejectsMalformed(t *testing.T) {
	for _, v := range []string{"", "Name", "=1", "Name=x", "Name=-1"} {
		if err := (bounds{}).Set(v); err == nil {
			t.Errorf("-max %q accepted", v)
		}
	}
	b := bounds{}
	if err := b.Set("ShadowScan/N=100=400"); err != nil {
		t.Fatalf("-max with '=' in benchmark name rejected: %v", err)
	}
	if b["ShadowScan/N=100"] != 400 {
		t.Fatalf("parsed bound = %v, want 400", b["ShadowScan/N=100"])
	}
}

const csvHeader = `goos: linux
pkg: github.com/bharathvbcr/gosree/internal/gusseterr

,old.txt,,new.txt,,,
,sec/op,CI,sec/op,CI,vs base,P
`

func TestRegressDetectsRealRegression(t *testing.T) {
	in := csvHeader + "SolveFrameFile/SolveFrame/RustGusset-4,1.0,2%,1.3,3%,+30.00%,p=0.000 n=8\n"
	err := checkRegress(strings.NewReader(in), 10, 6, nil, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "SolveFrameFile/SolveFrame/RustGusset-4") {
		t.Fatalf("a +30%% non-overlapping regression passed: %v", err)
	}
}

func TestRegressIgnoresOverlappingConfidenceIntervals(t *testing.T) {
	// +14.55% with 9% and 7% CIs: oldHigh = 1.09, newLow = 1.1455*0.93 = 1.065 -> overlap.
	in := csvHeader + `SolveFrameFile/SolveFrame/RustGusset-4,1.0,9%,1.1455,7%,+14.55%,p=0.004 n=8
BorrowMut-4,5e-10,5%,4e-10,5%,-20.00%,p=0.001 n=8
geomean,2e-06,,3e-06,,+50.00%,
`
	var out bytes.Buffer
	if err := checkRegress(strings.NewReader(in), 10, 6, nil, &out); err != nil {
		t.Fatalf("overlapping intervals failed gate: %v", err)
	}
	if !strings.Contains(out.String(), "noise SolveFrameFile/SolveFrame/RustGusset-4") {
		t.Errorf("expected noise log, got %q", out.String())
	}
}

func TestRegressHonoursThresholdAndNotSignificant(t *testing.T) {
	in := csvHeader + `A-4,1.0,1%,1.05,1%,+5.00%,p=0.000 n=8
B-4,1.0,50%,3.0,1%,~,p=0.300 n=8
`
	if err := checkRegress(strings.NewReader(in), 10, 6, nil, &bytes.Buffer{}); err != nil {
		t.Fatalf("below-threshold and non-significant rows failed: %v", err)
	}
}

func TestRegressEnforcesMinSamples(t *testing.T) {
	// Even when benchstat marks the row "~", fewer than minSamples fails closed.
	in := csvHeader + "A-4,1.0,2%,1.01,2%,~,p=0.500 n=5\n"
	err := checkRegress(strings.NewReader(in), 10, 6, nil, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "fewer than -min-samples 6") {
		t.Fatalf("n=5 passed -min-samples 6: %v", err)
	}
	unequal := csvHeader + "A-4,1.0,2%,1.01,2%,~,p=0.500 n=8+5\n"
	err = checkRegress(strings.NewReader(unequal), 10, 6, nil, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "5 sample(s) on the smaller side") {
		t.Fatalf("n=8+5 passed -min-samples 6: %v", err)
	}
}

func TestRegressFailsClosedOnMissingOrBaseOnlyBenchmark(t *testing.T) {
	in := csvHeader + `Steady-4,1.0,2%,1.01,2%,~,p=0.5 n=8
DroppedBench-4,1.0,2%
LaterRegress-4,1.0,2%,1.3,3%,+30.00%,p=0.000 n=8
`
	err := checkRegress(strings.NewReader(in), 10, 6, nil, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "DroppedBench-4") || !strings.Contains(err.Error(), "LaterRegress-4") {
		t.Fatalf("expected both DroppedBench-4 and LaterRegress-4 to fail, got %v", err)
	}

	// Allow-listing without -N suffix permits the base-only row while still gating LaterRegress.
	allow := map[string]struct{}{"DroppedBench": {}}
	err = checkRegress(strings.NewReader(in), 10, 6, allow, &bytes.Buffer{})
	if err == nil || strings.Contains(err.Error(), "DroppedBench-4") || !strings.Contains(err.Error(), "LaterRegress-4") {
		t.Fatalf("unexpected error with allow-list: %v", err)
	}

	// New-only rows emit a notice and do not fail.
	newOnlyCSV := csvHeader + `Steady-4,1.0,2%,1.01,2%,~,p=0.5 n=8
AddedBench-4,,,1.2,2%
`
	var out bytes.Buffer
	if err := checkRegress(strings.NewReader(newOnlyCSV), 10, 6, nil, &out); err != nil {
		t.Fatalf("new-only benchmark failed: %v", err)
	}
	if !strings.Contains(out.String(), "::notice title=New benchmark::AddedBench-4") {
		t.Errorf("expected notice for AddedBench-4, got %q", out.String())
	}
}

func TestRegressFailsClosedOnEmptyOrNoSecPerOp(t *testing.T) {
	if err := checkRegress(strings.NewReader(""), 10, 6, nil, &bytes.Buffer{}); err == nil {
		t.Error("empty csv passed")
	}
	allocsOnly := ",old.txt,,new.txt,,,\n,allocs/op,CI,allocs/op,CI,vs base,P\nA-4,1,0%,1,0%,~,p=1.000 n=8\n"
	if err := checkRegress(strings.NewReader(allocsOnly), 10, 6, nil, &bytes.Buffer{}); err == nil {
		t.Error("allocs-only csv passed")
	}
}

func TestRegressStopsAtNextMetricTable(t *testing.T) {
	in := csvHeader + `A-4,1.0,2%,1.01,2%,~,p=0.5 n=8
geomean,1e-06,,1e-06,,+0.00%,

,old.txt,,new.txt,,,
,B/op,CI,B/op,CI,vs base,P
A-4,1.000,1%,9.000,1%,+800.00%,p=0.000 n=8
`
	if err := checkRegress(strings.NewReader(in), 10, 6, nil, &bytes.Buffer{}); err != nil {
		t.Fatalf("B/op table gated as sec/op: %v", err)
	}
}

func TestRunExitCodes(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.txt")
	bad := filepath.Join(dir, "bad.txt")
	if err := os.WriteFile(good, []byte(sampleAllocs), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte(strings.Replace(sampleAllocs, "0 allocs/op", "2 allocs/op", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	args := func(f string) []string {
		return []string{"allocs", "-max", "BorrowMut=0", "-max", "Move=0", f}
	}
	if code := run(args(good), &bytes.Buffer{}, &bytes.Buffer{}); code != 0 {
		t.Errorf("clean file exit %d, want 0", code)
	}
	if code := run(args(bad), &bytes.Buffer{}, &bytes.Buffer{}); code != 1 {
		t.Errorf("over-bound file exit %d, want 1", code)
	}
	if code := run(nil, &bytes.Buffer{}, &bytes.Buffer{}); code != 2 {
		t.Errorf("no args exit %d, want 2", code)
	}
}
