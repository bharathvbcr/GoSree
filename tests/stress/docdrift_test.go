package stress_test

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"

	"github.com/bharathvbcr/gosree/internal/pipeline"
	"github.com/bharathvbcr/gosree/tools/docgen"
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

	requiredRuleCodes = []string{
		"SAFE001", "SAFE002", "SAFE003", "SAFE004", "SAFE005",
		"SAFE006", "SAFE007", "SAFE008", "SAFE009", "SAFE010", "SAFE011",
		"BORROW001", "BORROW002", "BORROW003", "BORROW004",
		"CAP003",
		"ERR001", "ERR002", "ERR003", "ERR004", "ERR005",
		"SYNC001", "SYNC002", "SYNC003", "SYNC004",
	}

	staleSafestaleClaimREs = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\b(?:cmd/)?gosree\b[^\n.]{0,80}\bdoes not register\b[^\n.]{0,40}\bsafestale\b`),
		regexp.MustCompile(`(?i)\bsafestale\b[^\n.]{0,80}\b(?:cmd/)?gosree\b[^\n.]{0,40}\bdoes not register\b`),
		regexp.MustCompile(`(?i)stale hatch is never printed by\s+` + "`?gosree`?"),
	}

	benchSweepCaseRE     = regexp.MustCompile(`\{\s*"([A-Za-z0-9_]+)"\s*,\s*\d+\s*,\s*\d+\s*\}`)
	legacySolverBenchRE  = regexp.MustCompile(`BenchmarkSolvePackageAB/[^/\s]+/(?:GoOracle|RustGusset)(?:-\d+)?\b`)
	benchSpreadStatRE    = regexp.MustCompile(`(?:±|\+/-)\s*\d+(?:\.\d+)?%|\bIQR\b`)
	benchSingleBestRE    = regexp.MustCompile(`(?i)\bfastest\s+of\s+\d+\b`)
	benchNoReportClaimRE = regexp.MustCompile(`(?i)\bno\s+(?:toolchain\s+or\s+profile\s+)?report\s+is\s+committed\s+under\s+` + "`?docs/benchmarks/?`?")
	benchReportLinkRE    = regexp.MustCompile(`docs/benchmarks/([A-Za-z0-9._-]+\.txt)\b`)

	requiredSolverBenchModes = []string{
		"/SolveFrame/",
		"/EndToEndSolve/",
		"/ParallelSolveFrame/",
		"/ParallelEndToEndSolve/",
	}

	requiredBenchSuites = []string{
		"internal/gusseterr/bench_test.go",
		"rust/gosree-errsolve/benches/solver.rs",
		"passes/errcheck/bench_test.go",
	}

	// Only what the project is now counts. The README may say that it was archived once.
	lifecycleEnded = `(?:archived|read-only|unmaintained|(?:no\s+longer|not)\s+maintained)\b`

	staleArchiveNoticeREs = []*regexp.Regexp{
		regexp.MustCompile("(?i)\\b(?:gosree|(?:this|the)\\s+(?:repository|repo|project))[*_`]*\\s+(?:is|has\\s+been)\\s+(?:(?:now|currently)\\s+)?" + lifecycleEnded),
		regexp.MustCompile(`(?i)\bstatus[*_]*:[*_]*\s+` + lifecycleEnded),
		regexp.MustCompile(`(?i)\bread-only\s+and\s+(?:unmaintained|no\s+longer\s+maintained)\b`),
		regexp.MustCompile(`(?im)^\s*(?:>\s*)*(?:\*\*|__)?archived\s+on\s+\d{4}-\d{2}-\d{2}\b`),
	}

	staleUnsafeScopingREs = []*regexp.Regexp{
		regexp.MustCompile(`(?i)//gosree:unsafe[^\n.]{0,60}on the registration mutes every\s+` + "`?SAFE008`?"),
		regexp.MustCompile(`(?i)//gosree:unsafe[^\n.]{0,80}on a transfer[^\n.]{0,160}covers everything that transfer causes`),
		regexp.MustCompile(`(?i)//gosree:unsafe[^\n.]{0,120}\bSAFE003\b[^\n.]{0,60}wherever they are`),
	}

	staleGateCacheRE      = regexp.MustCompile(`(?i)needs\s+` + "`?-a`?" + `\s+or its own\s+` + "`?GOCACHE`?")
	staleLeanNotCheckedRE = regexp.MustCompile(`(?i)not machine-checked`)

	readmeRemovedOverrideRE   = regexp.MustCompile(`(?i)(?:Shareable without ownership:|override table)[^\n]*(?:context\.Context|context\.CancelFunc|net\.Listener)`)
	findingsRemovedOverrideRE = regexp.MustCompile(`(?i)(?:context\.Context|context\.CancelFunc|net\.Listener)[^\n]{0,80}are treated as\s+shareable\s*\(` + "`?internal/kinds/kinds\\.go`?")
	findingsOpenRBRE          = regexp.MustCompile(`(?i)(?:\b[1-9]\d*\s+open\s+` + "`?RB-\\*`?" + `|\bOpen:\s*(?:one|two|three|four|[1-9]\d*)\s+` + "`?RB-\\*`?" + `)`)
	safe011RE                 = regexp.MustCompile(`\bSAFE011\b`)
)

// TestDocDrift guards against documentation drift for six deterministic invariants:
//  1. Build docs (README.md, PROJECT.md, docs/TOOLING_AND_ERASURE.md, docs/ERROR_DISCIPLINE.md)
//     must reference scripts/stage-gusset.sh and the -L archive path declared in
//     internal/gusseterr/engine_unix.go.
//  2. Headline stress ledger counts in README.md must match tests/stress/FINDINGS.md and the
//     live fixture markers checked by TestStress.
//  3. Core pipeline and rules docs must list every registered analyzer from pipeline.Analyzers(),
//     every required rule code, and must not claim that cmd/gosree omits safestale.
//  4. Committed benchmark reports under docs/benchmarks/ must be indexed by docs/benchmarks/README.md,
//     use current mode-qualified sub-benchmark names covering all sweep sizes and custom metrics,
//     record median and spread statistics rather than single-best timing, and match README.md and
//     docs/ERROR_DISCIPLINE.md references.
//  5. README.md must not carry a stale archive, read-only, or unmaintained repository notice.
//  6. The generated blocks must match what tools/docgen derives from the code, and the prose around them must
//     not repeat claims that no longer hold.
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

	t.Run("PipelineAndRuleCatalog", func(t *testing.T) {
		var analyzerNames []string
		for _, a := range pipeline.Analyzers() {
			analyzerNames = append(analyzerNames, a.Name)
		}
		if len(analyzerNames) == 0 {
			t.Fatal("pipeline.Analyzers() returned no analyzers")
		}

		allDocs := []string{
			"README.md",
			filepath.Join("docs", "RULES.md"),
			filepath.Join("docs", "ARCHITECTURE.md"),
			"PROJECT.md",
			filepath.Join("tests", "stress", "FINDINGS.md"),
		}
		contents := make(map[string]string, len(allDocs))
		for _, rel := range allDocs {
			b, err := os.ReadFile(filepath.Join(repoRoot, rel))
			if err != nil {
				t.Fatalf("reading %s: %v", rel, err)
			}
			contents[rel] = string(b)
		}

		for _, issue := range checkPipelineAndRuleCatalog(contents, analyzerNames) {
			t.Error(issue)
		}
	})

	t.Run("BenchmarkDocs", func(t *testing.T) {
		benchHarnessPath := filepath.Join(repoRoot, "internal", "gusseterr", "bench_test.go")
		benchHarnessBytes, err := os.ReadFile(benchHarnessPath)
		if err != nil {
			t.Fatalf("reading %s: %v", benchHarnessPath, err)
		}
		sweepSizes := extractBenchmarkSweepSizes(string(benchHarnessBytes))
		if len(sweepSizes) == 0 {
			t.Fatalf("%s: failed to extract BenchmarkSolvePackageAB sweep sizes", benchHarnessPath)
		}

		benchDir := filepath.Join(repoRoot, "docs", "benchmarks")
		entries, err := os.ReadDir(benchDir)
		if err != nil {
			t.Fatalf("reading %s: %v", benchDir, err)
		}
		reports := make(map[string]string)
		for _, ent := range entries {
			if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".txt") {
				continue
			}
			b, err := os.ReadFile(filepath.Join(benchDir, ent.Name()))
			if err != nil {
				t.Fatalf("reading %s: %v", filepath.Join(benchDir, ent.Name()), err)
			}
			reports[ent.Name()] = string(b)
		}

		readDoc := func(rel string) string {
			b, err := os.ReadFile(filepath.Join(repoRoot, rel))
			if err != nil {
				t.Fatalf("reading %s: %v", rel, err)
			}
			return string(b)
		}

		in := benchmarkDocsInput{
			benchReadme:     readDoc(filepath.Join("docs", "benchmarks", "README.md")),
			readme:          readDoc("README.md"),
			errorDiscipline: readDoc(filepath.Join("docs", "ERROR_DISCIPLINE.md")),
			reports:         reports,
			sweepSizes:      sweepSizes,
		}
		for _, issue := range checkBenchmarkDocs(in) {
			t.Error(issue)
		}
	})

	t.Run("ReadmeLifecycleNotice", func(t *testing.T) {
		readmePath := filepath.Join(repoRoot, "README.md")
		b, err := os.ReadFile(readmePath)
		if err != nil {
			t.Fatalf("reading %s: %v", readmePath, err)
		}
		for _, issue := range checkReadmeLifecycleNotice(map[string]string{"README.md": string(b)}) {
			t.Error(issue)
		}
	})

	t.Run("GeneratedBlocksInSync", func(t *testing.T) {
		diffs, err := docgen.Check(repoRoot)
		if err != nil {
			t.Fatalf("docgen.Check failed: %v", err)
		}
		for _, d := range diffs {
			t.Error(d.String())
		}
	})

	t.Run("ProseInvariants", func(t *testing.T) {
		proseDocs := []string{
			"README.md",
			"PROJECT.md",
			filepath.Join("docs", "ROADMAP.md"),
			filepath.Join("tests", "stress", "FINDINGS.md"),
		}
		contents := make(map[string]string, len(proseDocs))
		for _, rel := range proseDocs {
			b, err := os.ReadFile(filepath.Join(repoRoot, rel))
			if err != nil {
				t.Fatalf("reading %s: %v", rel, err)
			}
			contents[rel] = string(b)
		}
		for _, issue := range checkProseInvariants(contents) {
			t.Error(issue)
		}
	})
}

func checkProseInvariants(docs map[string]string) []string {
	var issues []string

	if readme, ok := docs["README.md"]; ok {
		for _, re := range staleUnsafeScopingREs {
			if match := re.FindString(readme); match != "" {
				issues = append(issues, "README.md: contains pre-#109 broad //gosree:unsafe scoping claim "+strconv.Quote(match))
			}
		}
		if match := readmeRemovedOverrideRE.FindString(readme); match != "" {
			issues = append(issues, "README.md: lists removed #98 type override in active override summary "+strconv.Quote(match))
		}
	}

	if project, ok := docs["PROJECT.md"]; ok {
		if match := staleGateCacheRE.FindString(project); match != "" {
			issues = append(issues, "PROJECT.md: contains stale gosree-gate -a/GOCACHE claim "+strconv.Quote(match))
		}
		if match := staleLeanNotCheckedRE.FindString(project); match != "" {
			issues = append(issues, "PROJECT.md: contains stale Lean claim "+strconv.Quote(match))
		}
		if !safe011RE.MatchString(project) {
			issues = append(issues, "PROJECT.md: missing SAFE011 rule code")
		}
	}

	if roadmap, ok := docs[filepath.Join("docs", "ROADMAP.md")]; ok {
		if match := staleLeanNotCheckedRE.FindString(roadmap); match != "" {
			issues = append(issues, "docs/ROADMAP.md: contains stale Lean claim "+strconv.Quote(match))
		}
	}

	if findings, ok := docs[filepath.Join("tests", "stress", "FINDINGS.md")]; ok {
		if match := findingsRemovedOverrideRE.FindString(findings); match != "" {
			issues = append(issues, "tests/stress/FINDINGS.md: lists removed #98 type override as active "+strconv.Quote(match))
		}
		if match := findingsOpenRBRE.FindString(findings); match != "" {
			issues = append(issues, "tests/stress/FINDINGS.md: claims open RB-* scale bugs "+strconv.Quote(match))
		}
	}

	return issues
}

func checkPipelineAndRuleCatalog(docs map[string]string, analyzerNames []string) []string {
	var issues []string

	analyzerDocs := []string{
		"README.md",
		filepath.Join("docs", "RULES.md"),
		filepath.Join("docs", "ARCHITECTURE.md"),
	}
	for _, rel := range analyzerDocs {
		content := docs[rel]
		for _, name := range analyzerNames {
			re := regexp.MustCompile(`\b` + regexp.QuoteMeta(name) + `\b`)
			if !re.MatchString(content) {
				issues = append(issues, rel+": missing registered analyzer "+strconv.Quote(name)+" from pipeline.Analyzers()")
			}
		}
	}

	ruleDocs := []string{
		"README.md",
		filepath.Join("docs", "RULES.md"),
	}
	for _, rel := range ruleDocs {
		content := docs[rel]
		for _, code := range requiredRuleCodes {
			re := regexp.MustCompile(`\b` + regexp.QuoteMeta(code) + `\b`)
			if !re.MatchString(content) {
				issues = append(issues, rel+": missing required rule code "+strconv.Quote(code))
			}
		}
	}

	staleClaimDocs := []string{
		"README.md",
		filepath.Join("docs", "RULES.md"),
		filepath.Join("docs", "ARCHITECTURE.md"),
		"PROJECT.md",
		filepath.Join("tests", "stress", "FINDINGS.md"),
	}
	for _, rel := range staleClaimDocs {
		content := docs[rel]
		for _, re := range staleSafestaleClaimREs {
			if match := re.FindString(content); match != "" {
				issues = append(issues, rel+": contains stale safestale claim "+strconv.Quote(match))
			}
		}
	}

	return issues
}

func TestDocDriftPipelineAndRuleCatalogDetectsDrift(t *testing.T) {
	var analyzerNames []string
	for _, a := range pipeline.Analyzers() {
		analyzerNames = append(analyzerNames, a.Name)
	}

	baseDoc := strings.Join(analyzerNames, " ") + "\n" + strings.Join(requiredRuleCodes, " ")
	makeDocs := func() map[string]string {
		return map[string]string{
			"README.md":                                     baseDoc,
			filepath.Join("docs", "RULES.md"):               baseDoc,
			filepath.Join("docs", "ARCHITECTURE.md"):        baseDoc,
			"PROJECT.md":                                    baseDoc,
			filepath.Join("tests", "stress", "FINDINGS.md"): baseDoc,
		}
	}

	if issues := checkPipelineAndRuleCatalog(makeDocs(), analyzerNames); len(issues) != 0 {
		t.Fatalf("clean baseline reported issues: %v", issues)
	}

	t.Run("missing analyzer in README", func(t *testing.T) {
		docs := makeDocs()
		docs["README.md"] = strings.ReplaceAll(docs["README.md"], "safestale", "")
		if issues := checkPipelineAndRuleCatalog(docs, analyzerNames); len(issues) == 0 {
			t.Fatal("expected drift error when safestale is removed from README.md")
		}
	})

	t.Run("missing rule code in RULES", func(t *testing.T) {
		docs := makeDocs()
		docs[filepath.Join("docs", "RULES.md")] = strings.ReplaceAll(docs[filepath.Join("docs", "RULES.md")], "SAFE010", "")
		if issues := checkPipelineAndRuleCatalog(docs, analyzerNames); len(issues) == 0 {
			t.Fatal("expected drift error when SAFE010 is removed from docs/RULES.md")
		}
	})

	t.Run("stale safestale claim reintroduced", func(t *testing.T) {
		docs := makeDocs()
		docs[filepath.Join("docs", "RULES.md")] += "\ncmd/gosree does not register safestale.\n"
		if issues := checkPipelineAndRuleCatalog(docs, analyzerNames); len(issues) == 0 {
			t.Fatal("expected drift error when stale safestale claim is reintroduced")
		}
	})
}

type benchmarkDocsInput struct {
	benchReadme     string
	readme          string
	errorDiscipline string
	reports         map[string]string
	sweepSizes      []string
}

func extractBenchmarkSweepSizes(benchTestSrc string) []string {
	matches := benchSweepCaseRE.FindAllStringSubmatch(benchTestSrc, -1)
	sizes := make([]string, 0, len(matches))
	for _, m := range matches {
		sizes = append(sizes, m[1])
	}
	return sizes
}

func checkBenchmarkDocs(in benchmarkDocsInput) []string {
	var issues []string

	reportNames := make([]string, 0, len(in.reports))
	for name := range in.reports {
		reportNames = append(reportNames, name)
	}
	slices.Sort(reportNames)

	if len(reportNames) == 0 {
		issues = append(issues, "docs/benchmarks: no committed benchmark report (*.txt) found")
	}

	if m := benchNoReportClaimRE.FindString(in.benchReadme); m != "" {
		issues = append(issues, "docs/benchmarks/README.md: contains false no-report claim "+strconv.Quote(m))
	}

	for _, suite := range requiredBenchSuites {
		if !strings.Contains(in.benchReadme, suite) {
			issues = append(issues, "docs/benchmarks/README.md: missing benchmark suite link "+strconv.Quote(suite))
		}
	}

	solverReportCount := 0
	for _, name := range reportNames {
		if !strings.Contains(in.benchReadme, name) {
			issues = append(issues, "docs/benchmarks/README.md: does not reference committed report "+strconv.Quote(name))
		}

		content := in.reports[name]
		if !strings.Contains(content, "BenchmarkSolvePackageAB") {
			continue
		}
		solverReportCount++
		rel := "docs/benchmarks/" + name

		if m := legacySolverBenchRE.FindString(content); m != "" {
			issues = append(issues, rel+": contains legacy unqualified sub-benchmark name "+strconv.Quote(m))
		}
		for _, mode := range requiredSolverBenchModes {
			if !strings.Contains(content, mode) {
				issues = append(issues, rel+": missing execution-mode path "+strconv.Quote(mode))
			}
		}
		for _, size := range in.sweepSizes {
			if !strings.Contains(content, "BenchmarkSolvePackageAB/"+size+"/") {
				issues = append(issues, rel+": missing sweep size "+strconv.Quote(size))
			}
		}
		if !strings.Contains(content, "frame-B") {
			issues = append(issues, rel+": missing custom metric \"frame-B\"")
		}
		if !strings.Contains(content, "rust-live-B") {
			issues = append(issues, rel+": missing custom metric \"rust-live-B\"")
		}
		if !benchSpreadStatRE.MatchString(content) {
			issues = append(issues, rel+": missing median/spread statistics (±, +/-, or IQR)")
		}
		if m := benchSingleBestRE.FindString(content); m != "" {
			issues = append(issues, rel+": reports single-best timing "+strconv.Quote(m))
		}
	}

	if solverReportCount == 0 {
		issues = append(issues, "docs/benchmarks: no committed BenchmarkSolvePackageAB report found")
	}

	checkReportRefs := func(docRel, content string) {
		matches := benchReportLinkRE.FindAllStringSubmatch(content, -1)
		if len(matches) == 0 {
			issues = append(issues, docRel+": missing reference to a committed report under docs/benchmarks/")
			return
		}
		for _, m := range matches {
			if _, ok := in.reports[m[1]]; !ok {
				issues = append(issues, docRel+": references missing report "+strconv.Quote("docs/benchmarks/"+m[1]))
			}
		}
	}

	checkReportRefs("README.md", in.readme)
	checkReportRefs("docs/ERROR_DISCIPLINE.md", in.errorDiscipline)

	if m := benchSingleBestRE.FindString(in.readme); m != "" {
		issues = append(issues, "README.md: reports single-best timing "+strconv.Quote(m)+" instead of median and spread")
	}

	return issues
}

func TestDocDriftBenchmarkDocsDetectsDrift(t *testing.T) {
	sweepSizes := []string{"TinyPkg_1Func", "MediumPkg_50Funcs", "LargePkg_200Funcs"}
	const reportName = "solver-ab-2026-12-27.txt"

	makeCleanReport := func() string {
		var b strings.Builder
		b.WriteString("# benchstat summary\n")
		b.WriteString("# SolvePackageAB/MediumPkg_50Funcs/SolveFrame/RustGusset-4  1.343m ± 6%\n")
		for _, sz := range sweepSizes {
			for _, mode := range requiredSolverBenchModes {
				b.WriteString("BenchmarkSolvePackageAB/" + sz + mode + "GoOracle-4\t10\t1000 ns/op\t100 frame-B\t100 B/op\t1 allocs/op\n")
				b.WriteString("BenchmarkSolvePackageAB/" + sz + mode + "RustGusset-4\t10\t500 ns/op\t100 frame-B\t7164 rust-live-B\t10 B/op\t1 allocs/op\n")
			}
		}
		return b.String()
	}

	makeInput := func() benchmarkDocsInput {
		return benchmarkDocsInput{
			benchReadme: strings.Join(append([]string{reportName}, requiredBenchSuites...), "\n"),
			readme:      "See [recorded output](docs/benchmarks/" + reportName + "): median 1.34 ms (± 6%).",
			errorDiscipline: "Current numbers live in [docs/benchmarks/" + reportName +
				"](benchmarks/" + reportName + ").",
			reports: map[string]string{
				reportName: makeCleanReport(),
			},
			sweepSizes: sweepSizes,
		}
	}

	if issues := checkBenchmarkDocs(makeInput()); len(issues) != 0 {
		t.Fatalf("clean baseline reported issues: %v", issues)
	}

	t.Run("unindexed committed report", func(t *testing.T) {
		in := makeInput()
		in.benchReadme = strings.ReplaceAll(in.benchReadme, reportName, "")
		if issues := checkBenchmarkDocs(in); len(issues) == 0 {
			t.Fatal("expected drift error when committed report is not referenced in docs/benchmarks/README.md")
		}
	})

	t.Run("legacy unqualified sub-benchmark name", func(t *testing.T) {
		in := makeInput()
		in.reports[reportName] += "BenchmarkSolvePackageAB/MediumPkg_50Funcs/GoOracle-18\t10\t1000 ns/op\n"
		if issues := checkBenchmarkDocs(in); len(issues) == 0 {
			t.Fatal("expected drift error when legacy unqualified sub-benchmark name is present")
		}
	})

	t.Run("missing sweep size", func(t *testing.T) {
		in := makeInput()
		in.reports[reportName] = strings.ReplaceAll(in.reports[reportName], "TinyPkg_1Func", "OtherPkg")
		if issues := checkBenchmarkDocs(in); len(issues) == 0 {
			t.Fatal("expected drift error when a sweep size is omitted from the report")
		}
	})

	t.Run("missing median and spread statistics", func(t *testing.T) {
		in := makeInput()
		in.reports[reportName] = strings.ReplaceAll(in.reports[reportName], "± 6%", "")
		if issues := checkBenchmarkDocs(in); len(issues) == 0 {
			t.Fatal("expected drift error when median/spread statistics are absent")
		}
	})

	t.Run("missing custom metric", func(t *testing.T) {
		in := makeInput()
		in.reports[reportName] = strings.ReplaceAll(in.reports[reportName], "rust-live-B", "other-metric")
		if issues := checkBenchmarkDocs(in); len(issues) == 0 {
			t.Fatal("expected drift error when rust-live-B metric is omitted")
		}
	})

	t.Run("false no-report claim in benchmarks README", func(t *testing.T) {
		in := makeInput()
		in.benchReadme += "\nNo toolchain or profile report is committed under `docs/benchmarks/`.\n"
		if issues := checkBenchmarkDocs(in); len(issues) == 0 {
			t.Fatal("expected drift error when docs/benchmarks/README.md claims no report is committed")
		}
	})

	t.Run("missing benchmark suite link", func(t *testing.T) {
		in := makeInput()
		in.benchReadme = strings.ReplaceAll(in.benchReadme, "passes/errcheck/bench_test.go", "")
		if issues := checkBenchmarkDocs(in); len(issues) == 0 {
			t.Fatal("expected drift error when a benchmark suite link is omitted")
		}
	})

	t.Run("dangling report link in README", func(t *testing.T) {
		in := makeInput()
		in.readme = "See docs/benchmarks/solver-ab-2026-11-10.txt"
		if issues := checkBenchmarkDocs(in); len(issues) == 0 {
			t.Fatal("expected drift error when README.md references a non-existent report")
		}
	})

	t.Run("single-best timing in README", func(t *testing.T) {
		in := makeInput()
		in.readme += " fastest of 6 runs: 9.4 ms."
		if issues := checkBenchmarkDocs(in); len(issues) == 0 {
			t.Fatal("expected drift error when README.md reports fastest-of-N timing")
		}
	})
}

func checkReadmeLifecycleNotice(docs map[string]string) []string {
	var issues []string
	content := docs["README.md"]
	for _, re := range staleArchiveNoticeREs {
		if match := re.FindString(content); match != "" {
			issues = append(issues, "README.md: contains stale archive/unmaintained notice "+strconv.Quote(strings.TrimSpace(match)))
		}
	}
	return issues
}

func TestDocDriftReadmeLifecycleNoticeDetectsDrift(t *testing.T) {
	makeDocs := func() map[string]string {
		return map[string]string{
			"README.md": "# GoSree\n\nRead-Only Borrow (`\\rob`) and measured on an archived commit.\n",
			filepath.Join("docs", "ROADMAP.md"): "The project should be abandoned if a net/http reference service has a hatch ratio above 20%.\n" +
				"**Analysis stack, 2026-12-19: what no longer matches the figures above.**\n",
		}
	}

	t.Run("clean README and historical ROADMAP notes", func(t *testing.T) {
		if issues := checkReadmeLifecycleNotice(makeDocs()); len(issues) != 0 {
			t.Fatalf("clean baseline reported issues: %v", issues)
		}
	})

	t.Run("reintroduced archive banner in README", func(t *testing.T) {
		docs := makeDocs()
		docs["README.md"] = "> [!IMPORTANT]\n> **Archived on 2026-11-25. This repository is read-only and no longer maintained.**\n\n" + docs["README.md"]
		if issues := checkReadmeLifecycleNotice(docs); len(issues) == 0 {
			t.Fatal("expected drift error when stale archive banner is reintroduced in README.md")
		}
	})

	t.Run("brief historical reactivation note in README", func(t *testing.T) {
		docs := makeDocs()
		docs["README.md"] += "\nGoSree was briefly archived on 2026-11-25 and resumed active maintenance on 2026-12-19.\n"
		if issues := checkReadmeLifecycleNotice(docs); len(issues) != 0 {
			t.Fatalf("historical reactivation note in README.md should not be flagged: %v", issues)
		}
	})

	t.Run("other banners for a project that has ended", func(t *testing.T) {
		for _, banner := range []string{
			"> **Status: archived.** See docs/ROADMAP.md.",
			"> **Status:** read-only since 2026-11-25.",
			"> **GoSree** is no longer maintained.",
			"> GoSree has been archived.",
			"> The project is currently unmaintained.",
			"> This repo is now read-only.",
		} {
			docs := makeDocs()
			docs["README.md"] = banner + "\n\n" + docs["README.md"]
			if issues := checkReadmeLifecycleNotice(docs); len(issues) == 0 {
				t.Errorf("banner passed: %s", banner)
			}
		}
	})

	t.Run("status note that names the past archive", func(t *testing.T) {
		docs := makeDocs()
		docs["README.md"] = "> [!NOTE]\n> **Status: in active development again since December 2026.** GoSree was archived on 2026-11-25 because it missed its own target.\n\n" + docs["README.md"]
		if issues := checkReadmeLifecycleNotice(docs); len(issues) != 0 {
			t.Fatalf("the note should not be flagged: %v", issues)
		}
	})

	t.Run("archive wording in ROADMAP is ignored", func(t *testing.T) {
		docs := makeDocs()
		docs[filepath.Join("docs", "ROADMAP.md")] += "\nArchived on 2026-11-25. This repository is read-only and no longer maintained.\n"
		if issues := checkReadmeLifecycleNotice(docs); len(issues) != 0 {
			t.Fatalf("historical archive wording in docs/ROADMAP.md should not be flagged: %v", issues)
		}
	})
}

func TestDocDriftProseInvariantsDetectsDrift(t *testing.T) {
	makeCleanDocs := func() map[string]string {
		return map[string]string{
			"README.md":                         "Shareable without ownership: *sync.Mutex, error.\n",
			"PROJECT.md":                        "passes/ownership/ enforces SAFE002-SAFE011.\nspecs/ verified in CI.\n",
			filepath.Join("docs", "ROADMAP.md"): "specs/ verified in CI under leanprover/lean4:v4.16.0.\n",
			filepath.Join("tests", "stress", "FINDINGS.md"): "Open: 0 `RB-*` scale assertions.\n",
		}
	}

	if issues := checkProseInvariants(makeCleanDocs()); len(issues) != 0 {
		t.Fatalf("clean baseline reported prose issues: %v", issues)
	}

	t.Run("pre-#109 handler unsafe scoping", func(t *testing.T) {
		docs := makeCleanDocs()
		docs["README.md"] += "A `//gosree:unsafe` on the registration mutes every `SAFE008` of that handler.\n"
		if issues := checkProseInvariants(docs); len(issues) == 0 {
			t.Fatal("expected drift error for pre-#109 handler //gosree:unsafe scoping")
		}
	})

	t.Run("pre-#109 transfer unsafe scoping", func(t *testing.T) {
		docs := makeCleanDocs()
		docs["README.md"] += "A `//gosree:unsafe` on a transfer covers everything that transfer causes: the `SAFE003` uses after it, wherever they are.\n"
		if issues := checkProseInvariants(docs); len(issues) == 0 {
			t.Fatal("expected drift error for pre-#109 transfer //gosree:unsafe scoping")
		}
	})

	t.Run("stale gosree-gate -a/GOCACHE claim", func(t *testing.T) {
		docs := makeCleanDocs()
		docs["PROJECT.md"] += "needs `-a` or its own `GOCACHE` to see cached packages\n"
		if issues := checkProseInvariants(docs); len(issues) == 0 {
			t.Fatal("expected drift error for stale -a/GOCACHE claim in PROJECT.md")
		}
	})

	t.Run("missing SAFE011 in PROJECT.md", func(t *testing.T) {
		docs := makeCleanDocs()
		docs["PROJECT.md"] = strings.ReplaceAll(docs["PROJECT.md"], "SAFE011", "SAFE010")
		if issues := checkProseInvariants(docs); len(issues) == 0 {
			t.Fatal("expected drift error when SAFE011 is missing from PROJECT.md")
		}
	})

	t.Run("removed override in README.md", func(t *testing.T) {
		docs := makeCleanDocs()
		docs["README.md"] = "Shareable without ownership: curated override table (`context.Context`, `context.CancelFunc`, `net.Listener`).\n"
		if issues := checkProseInvariants(docs); len(issues) == 0 {
			t.Fatal("expected drift error for removed overrides in README.md")
		}
	})

	t.Run("removed override in FINDINGS.md", func(t *testing.T) {
		docs := makeCleanDocs()
		docs[filepath.Join("tests", "stress", "FINDINGS.md")] += "`error`, `context.Context`, `context.CancelFunc`, `net.Listener` and `testing.TB` are treated as shareable (`internal/kinds/kinds.go`).\n"
		if issues := checkProseInvariants(docs); len(issues) == 0 {
			t.Fatal("expected drift error for removed overrides in tests/stress/FINDINGS.md")
		}
	})

	t.Run("open RB-* scale claim in FINDINGS.md", func(t *testing.T) {
		docs := makeCleanDocs()
		docs[filepath.Join("tests", "stress", "FINDINGS.md")] = "4 open `RB-*` scale assertions (`RB-DIAMOND`).\n"
		if issues := checkProseInvariants(docs); len(issues) == 0 {
			t.Fatal("expected drift error for open RB-* scale claim in tests/stress/FINDINGS.md")
		}
	})

	t.Run("not machine-checked Lean wording", func(t *testing.T) {
		docs := makeCleanDocs()
		docs[filepath.Join("docs", "ROADMAP.md")] += "the Lean sketch in `specs/` is not machine-checked\n"
		if issues := checkProseInvariants(docs); len(issues) == 0 {
			t.Fatal("expected drift error for not machine-checked Lean wording in docs/ROADMAP.md")
		}
	})
}

func TestDocDriftGeneratedBlocksDetectsTampering(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolving repo root: %v", err)
	}
	facts, err := docgen.Collect(repoRoot)
	if err != nil {
		t.Fatalf("docgen.Collect: %v", err)
	}

	body, err := docgen.RenderBlock("readme-cap-contracts", facts)
	if err != nil {
		t.Fatalf("RenderBlock: %v", err)
	}
	synced := docgen.BeginMarker("readme-cap-contracts") + "\n" + body + "\n" + docgen.EndMarker("readme-cap-contracts") + "\n"
	if _, diffs, err := docgen.SyncContent("README.md", synced, []string{"readme-cap-contracts"}, facts); err != nil || len(diffs) != 0 {
		t.Fatalf("expected clean sync, got err=%v diffs=%v", err, diffs)
	}

	n := len(facts.CapContracts)
	tampered := strings.Replace(synced, fmt.Sprintf("%d `capContracts`", n), fmt.Sprintf("%d `capContracts`", n+1), 1)
	if _, diffs, err := docgen.SyncContent("README.md", tampered, []string{"readme-cap-contracts"}, facts); err != nil || len(diffs) == 0 {
		t.Fatalf("expected tampering diff, got err=%v diffs=%v", err, diffs)
	}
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
