package stress_test

import (
	"os"
	"path/filepath"
	"regexp"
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

	staleArchiveNoticeREs = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bthis\s+(?:repository|repo|project)\s+is\s+(?:archived|read-only|unmaintained|no\s+longer\s+maintained)\b`),
		regexp.MustCompile(`(?i)\bread-only\s+and\s+(?:unmaintained|no\s+longer\s+maintained)\b`),
		regexp.MustCompile(`(?i)\bno\s+longer\s+maintained\b`),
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

// TestDocDrift guards against documentation drift for four deterministic invariants:
//  1. Build docs (README.md, PROJECT.md, docs/TOOLING_AND_ERASURE.md, docs/ERROR_DISCIPLINE.md)
//     must reference scripts/stage-gusset.sh and the -L archive path declared in
//     internal/gusseterr/engine_unix.go.
//  2. Headline stress ledger counts in README.md must match tests/stress/FINDINGS.md and the
//     live fixture markers checked by TestStress.
//  3. Core pipeline and rules docs must list every registered analyzer from pipeline.Analyzers(),
//     every required rule code, and must not claim that cmd/gosree omits safestale.
//  4. README.md must not carry a stale archive, read-only, or unmaintained repository notice.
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

	tampered := strings.Replace(synced, "29 `capContracts`", "15 `capContracts`", 1)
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
