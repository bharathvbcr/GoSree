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

var secOnly = map[string]float64{"sec/op": 10}

func multiMetrics() map[string]float64 {
	return map[string]float64{
		"sec/op":      10,
		"B/op":        10,
		"rust-live-B": 10,
	}
}

func TestRegressDetectsRealRegression(t *testing.T) {
	in := csvHeader + "SolveFrameFile/SolveFrame/RustGusset-4,1.0,2%,1.3,3%,+30.00%,p=0.000 n=8\n"
	err := checkRegress(strings.NewReader(in), secOnly, 6, nil, &bytes.Buffer{})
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
	if err := checkRegress(strings.NewReader(in), secOnly, 6, nil, &out); err != nil {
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
	if err := checkRegress(strings.NewReader(in), secOnly, 6, nil, &bytes.Buffer{}); err != nil {
		t.Fatalf("below-threshold and non-significant rows failed: %v", err)
	}
}

func TestRegressEnforcesMinSamples(t *testing.T) {
	// Even when benchstat marks the row "~", fewer than minSamples fails closed.
	in := csvHeader + "A-4,1.0,2%,1.01,2%,~,p=0.500 n=5\n"
	err := checkRegress(strings.NewReader(in), secOnly, 6, nil, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "fewer than -min-samples 6") {
		t.Fatalf("n=5 passed -min-samples 6: %v", err)
	}
	unequal := csvHeader + "A-4,1.0,2%,1.01,2%,~,p=0.500 n=8+5\n"
	err = checkRegress(strings.NewReader(unequal), secOnly, 6, nil, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "5 sample(s) on the smaller side") {
		t.Fatalf("n=8+5 passed -min-samples 6: %v", err)
	}
}

func TestRegressFailsClosedOnMissingOrBaseOnlyBenchmark(t *testing.T) {
	in := csvHeader + `Steady-4,1.0,2%,1.01,2%,~,p=0.5 n=8
DroppedBench-4,1.0,2%
LaterRegress-4,1.0,2%,1.3,3%,+30.00%,p=0.000 n=8
`
	err := checkRegress(strings.NewReader(in), secOnly, 6, nil, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "DroppedBench-4") || !strings.Contains(err.Error(), "LaterRegress-4") {
		t.Fatalf("expected both DroppedBench-4 and LaterRegress-4 to fail, got %v", err)
	}

	// Allow-listing without -N suffix permits the base-only row while still gating LaterRegress.
	allow := map[string]struct{}{"DroppedBench": {}}
	err = checkRegress(strings.NewReader(in), secOnly, 6, allow, &bytes.Buffer{})
	if err == nil || strings.Contains(err.Error(), "DroppedBench-4") || !strings.Contains(err.Error(), "LaterRegress-4") {
		t.Fatalf("unexpected error with allow-list: %v", err)
	}

	// New-only rows emit a notice and do not fail.
	newOnlyCSV := csvHeader + `Steady-4,1.0,2%,1.01,2%,~,p=0.5 n=8
AddedBench-4,,,1.2,2%
`
	var out bytes.Buffer
	if err := checkRegress(strings.NewReader(newOnlyCSV), secOnly, 6, nil, &out); err != nil {
		t.Fatalf("new-only benchmark failed: %v", err)
	}
	if !strings.Contains(out.String(), "::notice title=New benchmark::AddedBench-4") {
		t.Errorf("expected notice for AddedBench-4, got %q", out.String())
	}
}

func TestRegressFailsClosedOnEmptyOrNoSecPerOp(t *testing.T) {
	if err := checkRegress(strings.NewReader(""), secOnly, 6, nil, &bytes.Buffer{}); err == nil {
		t.Error("empty csv passed")
	}
	allocsOnly := ",old.txt,,new.txt,,,\n,allocs/op,CI,allocs/op,CI,vs base,P\nA-4,1,0%,1,0%,~,p=1.000 n=8\n"
	if err := checkRegress(strings.NewReader(allocsOnly), secOnly, 6, nil, &bytes.Buffer{}); err == nil {
		t.Error("allocs-only csv passed")
	}
}

func TestRegressDetectsMemoryRegressions(t *testing.T) {
	bopRegress := csvHeader + `A-4,1.0,2%,1.01,2%,~,p=0.5 n=8
geomean,1e-06,,1e-06,,+0.00%,

,old.txt,,new.txt,,,
,B/op,CI,B/op,CI,vs base,P
A-4,1.000,1%,9.000,1%,+800.00%,p=0.000 n=8

,old.txt,,new.txt,,,
,rust-live-B,CI,rust-live-B,CI,vs base,P
A-4,6864,0%,6864,0%,~,p=1.000 n=8
`
	err := checkRegress(strings.NewReader(bopRegress), multiMetrics(), 6, nil, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "A-4 [B/op]") || !strings.Contains(err.Error(), "+800.00%") {
		t.Fatalf("planted +800%% B/op regression passed: %v", err)
	}

	rustLiveRegress := csvHeader + `A-4,1.0,2%,1.01,2%,~,p=0.5 n=8

,old.txt,,new.txt,,,
,B/op,CI,B/op,CI,vs base,P
A-4,1024,0%,1024,0%,~,p=1.000 n=8

,old.txt,,new.txt,,,
,rust-live-B,CI,rust-live-B,CI,vs base,P
A-4,1000,1%,9000,1%,+800.00%,p=0.000 n=8
`
	err = checkRegress(strings.NewReader(rustLiveRegress), multiMetrics(), 6, nil, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "A-4 [rust-live-B]") || !strings.Contains(err.Error(), "+800.00%") {
		t.Fatalf("planted +800%% rust-live-B regression passed: %v", err)
	}
}

func TestRegressDetectsAllocsRegressionWhenBytesWithinThreshold(t *testing.T) {
	metrics := map[string]float64{
		"sec/op":      10,
		"B/op":        10,
		"allocs/op":   10,
		"rust-live-B": 10,
	}
	in := csvHeader + `SolveFrameFile/SolveFrame/RustGusset-4,1.0,2%,1.01,2%,~,p=0.500 n=8
BorrowMut-4,5e-10,1%,5e-10,1%,~,p=1.000 n=8

,old.txt,,new.txt,,,
,B/op,CI,B/op,CI,vs base,P
SolveFrameFile/SolveFrame/RustGusset-4,1000,1%,1050,1%,+5.00%,p=0.000 n=8
BorrowMut-4,0,0%,0,0%,~,p=1.000 n=8

,old.txt,,new.txt,,,
,allocs/op,CI,allocs/op,CI,vs base,P
SolveFrameFile/SolveFrame/RustGusset-4,1,0%,2,0%,+100.00%,p=0.000 n=8
BorrowMut-4,0,0%,0,0%,~,p=1.000 n=8

,old.txt,,new.txt,,,
,rust-live-B,CI,rust-live-B,CI,vs base,P
SolveFrameFile/SolveFrame/RustGusset-4,6864,0%,6864,0%,~,p=1.000 n=8
BorrowMut-4,0,0%,0,0%,~,p=1.000 n=8
`
	err := checkRegress(strings.NewReader(in), metrics, 8, nil, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "SolveFrameFile/SolveFrame/RustGusset-4 [allocs/op]") || !strings.Contains(err.Error(), "+100.00%") {
		t.Fatalf("allocs/op regression with B/op within 10%% passed: %v", err)
	}
	if strings.Contains(err.Error(), "[B/op]") {
		t.Errorf("B/op within 10%% should not fail, got: %v", err)
	}
	if strings.Contains(err.Error(), "BorrowMut-4") {
		t.Errorf("zero-alloc benchmark staying at 0 should not fail, got: %v", err)
	}

	fromZero := strings.Replace(in,
		"SolveFrameFile/SolveFrame/RustGusset-4,1,0%,2,0%,+100.00%,p=0.000 n=8\nBorrowMut-4,0,0%,0,0%,~,p=1.000 n=8",
		"SolveFrameFile/SolveFrame/RustGusset-4,1,0%,1,0%,~,p=1.000 n=8\nBorrowMut-4,0,0%,1,0%,?,p=0.000 n=8",
		1)
	err = checkRegress(strings.NewReader(fromZero), metrics, 8, nil, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "BorrowMut-4 [allocs/op]: went from 0 to 1") {
		t.Fatalf("allocs/op growth from 0 passed: %v", err)
	}
}

// benchstat prints "?" for a change from 0. That row must fail with a clear reason, and
// neither it nor another unreadable row may hide the failures after it.
func TestRegressReportsGrowthFromZeroWithTheOtherFailures(t *testing.T) {
	in := `,old.txt,,new.txt
,B/op,CI,B/op,CI,vs base,P
Move-4,0,0%,8,0%,?,p=0.000 n=8
StaysZero-4,0,0%,0,0%,~,p=1.000 n=8
Odd-4,5,0%,8,0%,??,p=0.000 n=8
NoCI-4,10,∞,20,∞,+100.00%,p=0.000 n=8
A-4,10,0%,90,0%,+800.00%,p=0.000 n=8
`
	err := checkRegress(strings.NewReader(in), map[string]float64{"B/op": 10}, 8, nil, &bytes.Buffer{})
	if err == nil {
		t.Fatal("growth from 0 B/op passed")
	}
	for _, want := range []string{
		"Move-4 [B/op]: went from 0 to 8",
		`Odd-4 [B/op]: unreadable delta "??"`,
		"NoCI-4 [B/op]: regressed by +100.00% but its confidence interval is unreadable",
		"A-4 [B/op]: +800.00% regression",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in:\n%v", want, err)
		}
	}
	if strings.Contains(err.Error(), "StaysZero") {
		t.Errorf("a benchmark that stays at 0 failed:\n%v", err)
	}
}

func TestRegressIgnoresOverlappingMemoryConfidenceIntervalsAndUnconfiguredTables(t *testing.T) {
	in := csvHeader + `A-4,1.0,2%,1.01,2%,~,p=0.5 n=8

,old.txt,,new.txt,,,
,frame-B,CI,frame-B,CI,vs base,P
A-4,1000,0%,9000,0%,+800.00%,p=0.000 n=8

,old.txt,,new.txt,,,
,B/s,CI,B/s,CI,vs base,P
A-4,1000,0%,9000,0%,+800.00%,p=0.000 n=8

,old.txt,,new.txt,,,
,B/op,CI,B/op,CI,vs base,P
A-4,100,9%,114.55,7%,+14.55%,p=0.004 n=8

,old.txt,,new.txt,,,
,rust-live-B,CI,rust-live-B,CI,vs base,P
A-4,1000,9%,1145.5,7%,+14.55%,p=0.004 n=8
`
	var out bytes.Buffer
	if err := checkRegress(strings.NewReader(in), multiMetrics(), 6, nil, &out); err != nil {
		t.Fatalf("overlapping memory CIs or unconfigured tables failed gate: %v", err)
	}
	if !strings.Contains(out.String(), "noise A-4 [B/op]") || !strings.Contains(out.String(), "noise A-4 [rust-live-B]") {
		t.Errorf("expected noise logs for B/op and rust-live-B, got %q", out.String())
	}
}

func TestRegressFailsClosedWhenConfiguredMemoryTableMissing(t *testing.T) {
	in := csvHeader + `A-4,1.0,2%,1.01,2%,~,p=0.5 n=8

,old.txt,,new.txt,,,
,B/op,CI,B/op,CI,vs base,P
A-4,1024,0%,1024,0%,~,p=1.000 n=8
`
	err := checkRegress(strings.NewReader(in), multiMetrics(), 6, nil, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "no rust-live-B rows in the benchstat output") {
		t.Fatalf("missing rust-live-B table passed: %v", err)
	}
}

func TestRegressEnforcesBaseOnlyAndMinSamplesOnMemoryMetrics(t *testing.T) {
	baseOnlyMem := csvHeader + `A-4,1.0,2%,1.01,2%,~,p=0.5 n=8

,old.txt,,new.txt,,,
,B/op,CI,B/op,CI,vs base,P
A-4,1024,0%,1024,0%,~,p=1.000 n=8
DroppedMem-4,512,0%

,old.txt,,new.txt,,,
,rust-live-B,CI,rust-live-B,CI,vs base,P
A-4,6864,0%,6864,0%,~,p=1.000 n=5
`
	err := checkRegress(strings.NewReader(baseOnlyMem), multiMetrics(), 6, nil, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "DroppedMem-4: base-only B/op row") || !strings.Contains(err.Error(), "A-4 [rust-live-B]: 5 sample(s)") {
		t.Fatalf("expected base-only B/op and low-sample rust-live-B failures, got %v", err)
	}

	// Allow-listing DroppedMem clears only the base-only failure; low-sample rust-live-B still fails.
	allow := map[string]struct{}{"DroppedMem": {}}
	err = checkRegress(strings.NewReader(baseOnlyMem), multiMetrics(), 6, allow, &bytes.Buffer{})
	if err == nil || strings.Contains(err.Error(), "DroppedMem-4") || !strings.Contains(err.Error(), "A-4 [rust-live-B]") {
		t.Fatalf("unexpected error with allow-list: %v", err)
	}
}

func TestMetricThresholdsFlagAndCLI(t *testing.T) {
	for _, v := range []string{"", "sec/op", "=10", " =10", "sec/op=x", "sec/op=-1", "sec/op=NaN", "sec/op=Inf"} {
		if err := (metricThresholds{}).Set(v); err == nil {
			t.Errorf("-metric %q accepted", v)
		}
	}
	mt := metricThresholds{}
	if err := mt.Set("rust-live-B=12.5"); err != nil {
		t.Fatalf("valid -metric rejected: %v", err)
	}
	if mt["rust-live-B"] != 12.5 {
		t.Fatalf("parsed threshold = %v, want 12.5", mt["rust-live-B"])
	}

	dir := t.TempDir()
	csvPath := filepath.Join(dir, "delta.csv")
	csvData := csvHeader + `A-4,1.0,2%,1.01,2%,~,p=0.5 n=8

,old.txt,,new.txt,,,
,B/op,CI,B/op,CI,vs base,P
A-4,100,1%,900,1%,+800.00%,p=0.000 n=8

,old.txt,,new.txt,,,
,rust-live-B,CI,rust-live-B,CI,vs base,P
A-4,1000,1%,1000,1%,~,p=1.000 n=8
`
	if err := os.WriteFile(csvPath, []byte(csvData), 0o644); err != nil {
		t.Fatal(err)
	}
	// Legacy -threshold mode gates sec/op only and passes.
	if code := run([]string{"regress", "-threshold", "10", "-min-samples", "8", csvPath}, &bytes.Buffer{}, &bytes.Buffer{}); code != 0 {
		t.Errorf("legacy -threshold regress exit %d, want 0", code)
	}
	// Multi-metric mode catches the planted B/op regression.
	var stderr bytes.Buffer
	if code := run([]string{"regress", "-min-samples", "8", "-metric", "sec/op=10", "-metric", "B/op=10", "-metric", "rust-live-B=10", csvPath}, &bytes.Buffer{}, &stderr); code != 1 {
		t.Errorf("multi-metric regress exit %d, want 1 (stderr: %s)", code, stderr.String())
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
