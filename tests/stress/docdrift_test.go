package stress_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

type ledgerCounts struct {
	hits               int
	misses             int
	falsePositives     int
	crashes            int
	packages           int
	roots              int
	witnesses          int
	convictedWitnesses int
}

var (
	cgoLibDirRE      = regexp.MustCompile(`(?m)^#cgo\s+LDFLAGS:\s+.*-L\$\{SRCDIR\}/\.\./\.\./(\S+)`)
	staleReleaseLDRE = regexp.MustCompile(`-L(?:\$\{SRCDIR\}/\.\./\.\./|\s+)rust/target/release\b`)

	findingsPkgRootRE   = regexp.MustCompile(`(\d+)\s+packages in\s+(\d+)\s+roots`)
	findingsTotalRE     = regexp.MustCompile(`(?m)^\|\s*\*\*Total\*\*\s*\|\s*\*\*(\d+)\*\*\s*\|\s*\*\*(\d+)\*\*\s*\|\s*\*\*(\d+)\*\*\s*\|`)
	findingsCrashRE     = regexp.MustCompile(`Known analyzer crashes:\s*(\d+)`)
	findingsWitnessRE   = regexp.MustCompile(`Runtime witnesses:\s*(\d+)\s+programs`)
	findingsConvictedRE = regexp.MustCompile("the other\\s+(\\d+)\\s+carry no `MISS`")

	readmeLedgerRE  = regexp.MustCompile(`\*\*(\d+) hits locked\*\*,\s*(\d+) known misses,\s*(\d+) known false positives,\s*and\s*(\d+) crashes across\s*(\d+) fixture packages in\s*(\d+) roots`)
	readmeWitnessRE = regexp.MustCompile(`Of its\s*(\d+) runtime witnesses,\s*(\d+) are convicted statically`)
)

// TestDocDrift guards against documentation drift for two deterministic invariants:
//  1. Build docs (README.md, PROJECT.md, docs/TOOLING_AND_ERASURE.md, docs/ERROR_DISCIPLINE.md)
//     must reference scripts/stage-gusset.sh and the -L archive path declared in
//     internal/gusseterr/engine_unix.go.
//  2. Headline stress ledger counts in README.md must match tests/stress/FINDINGS.md and the
//     live fixture markers checked by TestStress.
func TestDocDrift(t *testing.T) {
	if os.Getenv(rootsEnv) != "" {
		t.Skip("doc drift check requires the full stress suite (GOSREE_STRESS_ROOTS is set)")
	}

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolving repo root: %v", err)
	}

	t.Run("CgoBuildDocs", func(t *testing.T) {
		enginePath := filepath.Join(repoRoot, "internal", "gusseterr", "engine_unix.go")
		engineBytes, err := os.ReadFile(enginePath)
		if err != nil {
			t.Fatalf("reading %s: %v", enginePath, err)
		}
		m := cgoLibDirRE.FindSubmatch(engineBytes)
		if m == nil {
			t.Fatalf("%s: could not find #cgo LDFLAGS -L${SRCDIR}/../../<dir>", enginePath)
		}
		libDir := string(m[1])
		wantArchive := libDir + "/libgusset.a"
		const wantStageScript = "scripts/stage-gusset.sh"

		docs := []string{
			"README.md",
			"PROJECT.md",
			filepath.Join("docs", "TOOLING_AND_ERASURE.md"),
			filepath.Join("docs", "ERROR_DISCIPLINE.md"),
		}
		for _, rel := range docs {
			contentBytes, err := os.ReadFile(filepath.Join(repoRoot, rel))
			if err != nil {
				t.Errorf("reading %s: %v", rel, err)
				continue
			}
			content := string(contentBytes)
			if !strings.Contains(content, wantStageScript) {
				t.Errorf("%s: missing reference to %s", rel, wantStageScript)
			}
			if !strings.Contains(content, wantArchive) {
				t.Errorf("%s: missing reference to %s (engine_unix.go declares -L %s)", rel, wantArchive, libDir)
			}
			if libDir != "rust/target/release" && staleReleaseLDRE.MatchString(content) {
				t.Errorf("%s: contains stale -L rust/target/release reference (engine_unix.go declares -L %s)", rel, libDir)
			}
		}
	})

	t.Run("StressLedgerCounts", func(t *testing.T) {
		live := countLiveStressLedger(t)
		findings := parseFindingsLedger(t, filepath.Join(repoRoot, "tests", "stress", "FINDINGS.md"))
		readme := parseReadmeLedger(t, filepath.Join(repoRoot, "README.md"))

		if findings != live {
			t.Errorf("tests/stress/FINDINGS.md ledger drifted from live fixtures:\n  FINDINGS.md: %+v\n  live:        %+v", findings, live)
		}
		if readme != live {
			t.Errorf("README.md stress ledger drifted from live fixtures:\n  README.md: %+v\n  live:      %+v", readme, live)
		}
		if readme != findings {
			t.Errorf("README.md stress ledger drifted from tests/stress/FINDINGS.md:\n  README.md:   %+v\n  FINDINGS.md: %+v", readme, findings)
		}
	})
}

func countLiveStressLedger(t *testing.T) ledgerCounts {
	t.Helper()
	plain, crash := splitRoots(t)
	var counts ledgerCounts
	counts.roots = len(plain) + len(crash)
	counts.crashes = len(crash)

	var patterns []string
	for _, r := range plain {
		patterns = append(patterns, r+"/...")
	}
	cfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax,
		Dir:  filepath.Join("testdata", "src"),
		Env: append(os.Environ(),
			"GOPATH="+gopath(t), "GO111MODULE=off", "GOPROXY=off", "GOWORK=off", "GOFLAGS="),
	}
	pkgs, err := packages.Load(cfg, patterns...)
	if err != nil {
		t.Fatalf("loading stress fixtures: %v", err)
	}
	counts.packages = len(pkgs)
	for _, p := range pkgs {
		fx := readMarkers(t, p)
		for _, codes := range fx.hit {
			counts.hits += len(codes)
		}
		for _, codes := range fx.miss {
			counts.misses += len(codes)
		}
		for _, codes := range fx.fp {
			counts.falsePositives += len(codes)
		}
	}

	files, err := filepath.Glob(filepath.Join("testdata", "src", "*", "*.go"))
	if err != nil {
		t.Fatalf("globbing witness fixtures: %v", err)
	}
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("reading %s: %v", f, err)
		}
		isWitness := false
		hasHit := false
		hasMiss := false
		for line := range strings.SplitSeq(string(src), "\n") {
			if witnessRE.MatchString(strings.TrimSpace(line)) {
				isWitness = true
			}
			for _, m := range markerRE.FindAllStringSubmatch(line, -1) {
				switch m[1] {
				case "HIT":
					hasHit = true
				case "MISS":
					hasMiss = true
				}
			}
		}
		if isWitness {
			counts.witnesses++
			if !hasMiss && hasHit {
				counts.convictedWitnesses++
			}
		}
	}
	return counts
}

func parseFindingsLedger(t *testing.T, path string) ledgerCounts {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	text := string(b)

	pkgRoot := mustSubmatch(t, path, findingsPkgRootRE, text)
	totals := mustSubmatch(t, path, findingsTotalRE, text)
	crashes := mustSubmatch(t, path, findingsCrashRE, text)
	witnesses := mustSubmatch(t, path, findingsWitnessRE, text)
	convicted := mustSubmatch(t, path, findingsConvictedRE, text)

	return ledgerCounts{
		hits:               mustAtoi(t, totals[1]),
		misses:             mustAtoi(t, totals[2]),
		falsePositives:     mustAtoi(t, totals[3]),
		crashes:            mustAtoi(t, crashes[1]),
		packages:           mustAtoi(t, pkgRoot[1]),
		roots:              mustAtoi(t, pkgRoot[2]),
		witnesses:          mustAtoi(t, witnesses[1]),
		convictedWitnesses: mustAtoi(t, convicted[1]),
	}
}

func parseReadmeLedger(t *testing.T, path string) ledgerCounts {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	text := string(b)

	ledger := mustSubmatch(t, path, readmeLedgerRE, text)
	witness := mustSubmatch(t, path, readmeWitnessRE, text)

	return ledgerCounts{
		hits:               mustAtoi(t, ledger[1]),
		misses:             mustAtoi(t, ledger[2]),
		falsePositives:     mustAtoi(t, ledger[3]),
		crashes:            mustAtoi(t, ledger[4]),
		packages:           mustAtoi(t, ledger[5]),
		roots:              mustAtoi(t, ledger[6]),
		witnesses:          mustAtoi(t, witness[1]),
		convictedWitnesses: mustAtoi(t, witness[2]),
	}
}

func mustSubmatch(t *testing.T, path string, re *regexp.Regexp, text string) []string {
	t.Helper()
	m := re.FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("%s: did not match pattern %s", path, re.String())
	}
	return m
}

func mustAtoi(t *testing.T, s string) int {
	t.Helper()
	n, err := strconv.Atoi(s)
	if err != nil {
		t.Fatalf("parsing integer %q: %v", s, err)
	}
	return n
}
