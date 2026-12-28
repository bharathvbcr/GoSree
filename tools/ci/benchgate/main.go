// Command benchgate enforces GoSree's CI benchmark regression and allocation gates.
//
//	benchgate allocs -max Name=N [-max Name=N ...] results.txt
//	benchgate regress [-threshold PCT] [-metric Metric=PCT ...] [-min-samples N] [-allow-one-sided Name]... benchstat.csv
//
// allocs reads raw `go test -bench -benchmem` output and fails when any sample of
// a named benchmark reports more allocs/op than its bound, or when a named
// benchmark has no sample at all.
//
// regress reads `benchstat -format csv old new` and fails on any row in a
// configured metric table (default sec/op at -threshold PCT, or the metrics
// listed via repeatable -metric Metric=PCT flags) that regresses by more than
// its threshold AND whose confidence intervals do not overlap (honouring
// benchstat's "~" noise marker first). A significant change from 0 always
// fails, as it has no percentage. Base-only rows (dropped or renamed
// benchmarks) fail closed unless passed to -allow-one-sided; new-only rows
// emit a ::notice. Every compared row must have at least -min-samples
// (default 6, the minimum for benchstat confidence intervals) on its smaller
// side, and every configured metric must have at least one compared row.
package main

import (
	"bufio"
	"encoding/csv"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: benchgate allocs|regress ...")
		return 2
	}
	var err error
	switch args[0] {
	case "allocs":
		err = runAllocs(args[1:], stdout)
	case "regress":
		err = runRegress(args[1:], stdout)
	default:
		fmt.Fprintf(stderr, "benchgate: unknown subcommand %q\n", args[0])
		return 2
	}
	if err != nil {
		fmt.Fprintf(stderr, "benchgate: %v\n", err)
		return 1
	}
	return 0
}

type bounds map[string]float64

func (b bounds) String() string { return fmt.Sprint(map[string]float64(b)) }

func (b bounds) Set(v string) error {
	idx := strings.LastIndex(v, "=")
	if idx <= 0 {
		return fmt.Errorf("-max %q: want Name=N", v)
	}
	name, num := v[:idx], v[idx+1:]
	n, err := strconv.ParseFloat(num, 64)
	if err != nil || n < 0 {
		return fmt.Errorf("-max %q: bound must be a non-negative number", v)
	}
	b[name] = n
	return nil
}

func runAllocs(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("allocs", flag.ContinueOnError)
	limits := bounds{}
	fs.Var(limits, "max", "Name=N: the most allocs/op any sample of Name may report (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 || len(limits) == 0 {
		return errors.New("usage: benchgate allocs -max Name=N [...] results.txt")
	}
	f, err := os.Open(fs.Arg(0))
	if err != nil {
		return err
	}
	defer f.Close()
	return checkAllocs(f, limits, stdout)
}

// benchLine matches one result row. The trailing -N is GOMAXPROCS.
var benchLine = regexp.MustCompile(`^(Benchmark\S+?)(?:-\d+)?\s+\d+\s+.*?([0-9.]+)\s+allocs/op`)

func checkAllocs(r io.Reader, limits bounds, stdout io.Writer) error {
	worst := map[string]float64{}
	samples := map[string]int{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		m := benchLine.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		name := strings.TrimPrefix(m[1], "Benchmark")
		if _, tracked := limits[name]; !tracked {
			continue
		}
		v, err := strconv.ParseFloat(m[2], 64)
		if err != nil {
			return fmt.Errorf("%s: unreadable allocs/op %q", name, m[2])
		}
		samples[name]++
		if v > worst[name] {
			worst[name] = v
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	names := make([]string, 0, len(limits))
	for name := range limits {
		names = append(names, name)
	}
	sort.Strings(names)
	var failures []string
	for _, name := range names {
		bound := limits[name]
		switch {
		case samples[name] == 0:
			failures = append(failures, fmt.Sprintf("%s: no allocs/op sample (not run, or run without -benchmem/ReportAllocs); a gate that did not run is not a pass", name))
		case worst[name] > bound:
			failures = append(failures, fmt.Sprintf("%s: %v allocs/op exceeds the bound of %v", name, worst[name], bound))
		default:
			fmt.Fprintf(stdout, "ok   %s: worst %v allocs/op over %d samples (bound %v)\n", name, worst[name], samples[name], bound)
		}
	}
	if len(failures) > 0 {
		return errors.New(strings.Join(sorted(failures), "\n"))
	}
	return nil
}

// nameSet is the repeatable -allow-one-sided list. Empty is fail closed:
// a benchmark on only the base side of the comparison is a failure.
type nameSet map[string]struct{}

func (s nameSet) String() string {
	names := make([]string, 0, len(s))
	for n := range s {
		names = append(names, n)
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}

func (s nameSet) Set(v string) error {
	if v == "" {
		return errors.New("empty benchmark name")
	}
	s[v] = struct{}{}
	return nil
}

// metricThresholds is the repeatable -metric Metric=ThresholdPct map.
type metricThresholds map[string]float64

func (m metricThresholds) String() string { return fmt.Sprint(map[string]float64(m)) }

func (m metricThresholds) Set(v string) error {
	idx := strings.LastIndex(v, "=")
	if idx <= 0 {
		return fmt.Errorf("-metric %q: want Metric=ThresholdPct", v)
	}
	name, num := strings.TrimSpace(v[:idx]), strings.TrimSpace(v[idx+1:])
	if name == "" {
		return fmt.Errorf("-metric %q: empty metric name", v)
	}
	n, err := strconv.ParseFloat(num, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 {
		return fmt.Errorf("-metric %q: threshold must be a non-negative finite number", v)
	}
	m[name] = n
	return nil
}

func runRegress(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("regress", flag.ContinueOnError)
	threshold := fs.Float64("threshold", 10, "default sec/op percent regression threshold when no -metric flag is given")
	metrics := metricThresholds{}
	fs.Var(metrics, "metric", "Metric=ThresholdPct: metric table to gate and its percent regression threshold (repeatable)")
	minSamples := fs.Int("min-samples", 6, "fewest samples either side of a compared row may have; below it the gate fails (benchstat cannot give a confidence interval under 6)")
	allow := nameSet{}
	fs.Var(allow, "allow-one-sided", "benchmark present on only one side; repeatable, default none (a renamed benchmark fails)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: benchgate regress [-threshold PCT] [-metric Metric=PCT ...] [-min-samples N] [-allow-one-sided Name]... benchstat.csv")
	}
	if *minSamples < 1 {
		return fmt.Errorf("-min-samples %d: must be at least 1", *minSamples)
	}
	if len(metrics) == 0 {
		if math.IsNaN(*threshold) || math.IsInf(*threshold, 0) || *threshold < 0 {
			return fmt.Errorf("-threshold %v: must be a non-negative finite number", *threshold)
		}
		metrics["sec/op"] = *threshold
	}
	f, err := os.Open(fs.Arg(0))
	if err != nil {
		return err
	}
	defer f.Close()
	return checkRegress(f, metrics, *minSamples, allow, stdout)
}

func parsePercent(s string) (float64, bool) {
	s = strings.TrimSuffix(strings.TrimSpace(s), "%")
	v, err := strconv.ParseFloat(strings.TrimPrefix(s, "+"), 64)
	return v, err == nil
}

func checkRegress(r io.Reader, metrics map[string]float64, minSamples int, allowOneSided map[string]struct{}, stdout io.Writer) error {
	if len(metrics) == 0 {
		return errors.New("no metrics configured for regression check")
	}
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	cr.LazyQuotes = true
	records, err := cr.ReadAll()
	if err != nil {
		return fmt.Errorf("benchstat csv: %w", err)
	}
	base, head, placed := fileSides(records)
	activeMetric := ""
	tableSide := sideUnknown
	rowsByMetric := make(map[string]int, len(metrics))
	var failures []string
	for _, rec := range records {
		if len(rec) == 0 {
			continue
		}
		if rec[0] == "" {
			if names, ok := fileHeader(rec); ok {
				tableSide = sideUnknown
				if len(names) == 1 && placed {
					switch names[0] {
					case head:
						tableSide = sideHead
					case base:
						tableSide = sideBase
					}
				}
				activeMetric = ""
				continue
			}
			activeMetric = ""
			if len(rec) > 1 {
				metric := strings.TrimSpace(rec[1])
				if _, ok := metrics[metric]; ok {
					activeMetric = metric
				}
			}
			continue
		}
		if len(rec) == 1 && strings.Contains(rec[0], ": ") {
			activeMetric = ""
			continue
		}
		if activeMetric == "" || rec[0] == "geomean" {
			continue
		}
		threshold := metrics[activeMetric]
		if len(rec) < 7 {
			switch {
			case allowed(allowOneSided, rec[0]):
			case tableSide == sideHead || (tableSide != sideBase && newOnly(rec)):
				fmt.Fprintf(stdout, "::notice title=New benchmark::%s (%s) has no base sample, so it was not compared\n", rec[0], activeMetric)
			default:
				failures = append(failures, fmt.Sprintf("%s: base-only %s row (%d fields); a renamed or dropped benchmark is not a pass (allow it with -allow-one-sided)", rec[0], activeMetric, len(rec)))
			}
			continue
		}
		rowsByMetric[activeMetric]++
		if lo, ok := minSampleCount(rec[6]); !ok {
			failures = append(failures, fmt.Sprintf("%s [%s]: no sample count in %q; cannot show the comparison had %d samples per side", rec[0], activeMetric, rec[6], minSamples))
			continue
		} else if lo < minSamples {
			failures = append(failures, fmt.Sprintf("%s [%s]: %d sample(s) on the smaller side, fewer than -min-samples %d; a comparison that thin reports \"~\" for everything and is not a pass", rec[0], activeMetric, lo, minSamples))
			continue
		}
		delta := strings.TrimSpace(rec[5])
		if delta == "~" || delta == "" {
			continue
		}
		oldC, e1 := strconv.ParseFloat(rec[1], 64)
		newC, e2 := strconv.ParseFloat(rec[3], 64)
		pct, ok := parsePercent(delta)
		if !ok {
			// benchstat prints "?" for a significant change from 0, which has no percentage.
			if e1 == nil && e2 == nil && oldC == 0 && newC > 0 {
				failures = append(failures, fmt.Sprintf("%s [%s]: went from 0 to %v, which is beyond any percent threshold", rec[0], activeMetric, newC))
			} else {
				failures = append(failures, fmt.Sprintf("%s [%s]: unreadable delta %q (old %q, new %q)", rec[0], activeMetric, delta, rec[1], rec[3]))
			}
			continue
		}
		if pct <= threshold {
			continue
		}
		oldCI, ok1 := parsePercent(rec[2])
		newCI, ok2 := parsePercent(rec[4])
		if e1 != nil || e2 != nil || !ok1 || !ok2 {
			failures = append(failures, fmt.Sprintf("%s [%s]: regressed by %s but its confidence interval is unreadable (%q, %q); not enough samples to call it noise or a regression", rec[0], activeMetric, delta, rec[2], rec[4]))
			continue
		}
		oldHigh := oldC * (1 + oldCI/100)
		newLow := newC * (1 - newCI/100)
		if newLow <= oldHigh {
			fmt.Fprintf(stdout, "noise %s [%s]: %s but intervals overlap (old %v ± %v%%, new %v ± %v%%)\n", rec[0], activeMetric, delta, oldC, oldCI, newC, newCI)
			continue
		}
		failures = append(failures, fmt.Sprintf("%s [%s]: %s regression with non-overlapping intervals (old %v ± %v%%, new %v ± %v%%), beyond %v%%", rec[0], activeMetric, delta, oldC, oldCI, newC, newCI, threshold))
	}
	metricNames := make([]string, 0, len(metrics))
	for metric := range metrics {
		metricNames = append(metricNames, metric)
	}
	sort.Strings(metricNames)
	for _, metric := range metricNames {
		if rowsByMetric[metric] == 0 {
			failures = append(failures, fmt.Sprintf("no %s rows in the benchstat output; the comparison did not happen", metric))
		}
	}
	if len(failures) > 0 {
		return errors.New(strings.Join(sorted(failures), "\n"))
	}
	for _, metric := range metricNames {
		fmt.Fprintf(stdout, "ok   %s: no regression beyond %v%% across %d benchmarks\n", metric, metrics[metric], rowsByMetric[metric])
	}
	return nil
}

// sampleCount matches benchstat's "n=10" (equal sides) or "n=8+7" (unequal).
var sampleCount = regexp.MustCompile(`\bn=(\d+)(?:\+(\d+))?`)

// minSampleCount returns the smaller side's sample count from a P column such
// as "p=0.001 n=8+7".
func minSampleCount(p string) (int, bool) {
	m := sampleCount.FindStringSubmatch(p)
	if m == nil {
		return 0, false
	}
	lo, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, false
	}
	if m[2] != "" {
		hi, err := strconv.Atoi(m[2])
		if err != nil {
			return 0, false
		}
		lo = min(lo, hi)
	}
	return lo, true
}

const (
	sideUnknown = iota
	sideBase
	sideHead
)

func fileHeader(rec []string) ([]string, bool) {
	if len(rec) < 2 || rec[0] != "" {
		return nil, false
	}
	var names []string
	for _, c := range rec[1:] {
		c = strings.TrimSpace(c)
		if c == "CI" {
			return nil, false
		}
		if c != "" {
			names = append(names, c)
		}
	}
	return names, len(names) > 0
}

func fileSides(records [][]string) (base, head string, ok bool) {
	for _, rec := range records {
		if names, isHeader := fileHeader(rec); isHeader && len(names) == 2 {
			return names[0], names[1], true
		}
	}
	return "", "", false
}

func newOnly(rec []string) bool {
	return len(rec) >= 4 && strings.TrimSpace(rec[1]) == "" && strings.TrimSpace(rec[2]) == "" &&
		strings.TrimSpace(rec[3]) != ""
}

// procsSuffix is the -N GOMAXPROCS suffix go test appends to a benchmark name.
var procsSuffix = regexp.MustCompile(`-\d+$`)

func allowed(allow map[string]struct{}, name string) bool {
	if _, ok := allow[name]; ok {
		return true
	}
	_, ok := allow[procsSuffix.ReplaceAllString(name, "")]
	return ok
}

func sorted(s []string) []string {
	sort.Strings(s)
	return s
}
