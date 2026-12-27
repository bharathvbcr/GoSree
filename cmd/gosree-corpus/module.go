package main

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"sort"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/internal/annot/stale"
	"github.com/bharathvbcr/gosree/internal/goload"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

// ModuleReport is the machine-readable result of -module, written to <out>/module-report.json.
type ModuleReport struct {
	GoVersion string `json:"go_version"`
	// GosreeCommit names the source this gosree-corpus binary was built from: a fixed 7-character
	// hex revision (prefixed "<vcs>:" for a non-git VCS), plus "-dirty" when the build tree had
	// modified or untracked files, or "unknown (no vcs stamp)". It carries no tag name, unlike
	// `git describe`, and is read from the binary's build info, never from the working directory.
	GosreeCommit string   `json:"gosree_commit"`
	Dir          string   `json:"dir"`
	Patterns     []string `json:"patterns"`
	Tests        bool     `json:"tests"`
	// Repo, Rev and Subdir name the archived commit, for -git; Rev is the full SHA.
	Repo   string `json:"repo,omitempty"`
	Rev    string `json:"rev,omitempty"`
	Subdir string `json:"subdir,omitempty"`
	// Annotations counts the rows of the -annotate table added to the copy.
	Annotations int            `json:"annotations"`
	Total       PackageStats   `json:"total"`
	Packages    []PackageStats `json:"packages"`
}

// moduleOpts is what -module and -git measure.
type moduleOpts struct {
	dir      string
	git      *gitSource
	table    *annotationTable
	tests    bool
	patterns []string
	out      string
	list     bool
	census   bool
	// diag receives diagnostics that are not failures: the count of skipped archive links.
	diag io.Writer
}

type gitSource struct{ repo, rev, subdir string }

// PackageStats is what gosree saw in one package (or, for the total, in all of them).
type PackageStats struct {
	Package string `json:"package"`
	ownership.Stats
	// Hatch is HatchRatio(), stored so the JSON carries it.
	Hatch float64 `json:"hatch_ratio"`
	// Findings counts the diagnostics still reported, by category.
	Findings map[string]int `json:"findings"`
	// Clean counts transfers with no finding at all: Transfers - FlaggedTransfers.
	Clean int `json:"clean_transfers"`
	// UnsafeStale counts the //gosree:unsafe directives that muted no finding of any rule: the length
	// of the stale analyzer's result, taken after every pass that mutes has run.
	UnsafeStale int `json:"unsafe_stale"`
}

// HatchRatio is SuppressedTransfers / Transfers: how often memory crossing goroutines needed the
// escape hatch. It is 0 when there are no transfers.
func (s PackageStats) HatchRatio() float64 { return ratio(s.SuppressedTransfers, s.Transfers) }

func ratio(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) / float64(b)
}

// resolveArchiveDir resolves rev in repo to a verified commit SHA and derives the extraction
// directory beneath out solely from the cleaned subdir basename and the first 12 hex digits of sha.
// archiveDir refuses a subdir whose basename is empty, "." or ".." and any result that is not a
// direct child of out, before anything on disk is removed or created.
func resolveArchiveDir(out, repo, rev, subdir string) (sha, dir string, err error) {
	sha, err = resolveCommit(repo, rev)
	if err != nil {
		return "", "", err
	}
	dir, err = archiveDir(out, subdir, sha)
	if err != nil {
		return "", "", err
	}
	return sha, dir, nil
}

func runModule(o moduleOpts) {
	rep := ModuleReport{GoVersion: runtime.Version(), GosreeCommit: gosreeCommit(), Tests: o.tests}
	if o.git != nil {
		sha, dir, err := resolveArchiveDir(o.out, o.git.repo, o.git.rev, o.git.subdir)
		if err != nil {
			log.Fatal(err)
		}
		o.dir = dir
		sha, err = archiveRev(o.git.repo, sha, o.git.subdir, o.dir, o.diag)
		if err != nil {
			log.Fatal(err)
		}
		rep.Repo, rep.Rev, rep.Subdir = o.git.repo, sha, o.git.subdir
	}
	if o.table != nil {
		if o.table.rev == "" || !strings.HasPrefix(rep.Rev, o.table.rev) {
			log.Fatalf("-annotate: the table was written for #rev %q, not %s", o.table.rev, rep.Rev)
		}
		if err := applyAnnotations(o.dir, o.table.rows); err != nil {
			log.Fatalf("-annotate: %v", err)
		}
		rep.Annotations = len(o.table.rows)
	}
	dir, tests, patterns, out := o.dir, o.tests, o.patterns, o.out
	abs, err := filepath.Abs(dir)
	if err != nil {
		log.Fatal(err)
	}
	// go/packages runs `go list` in this directory; a missing one surfaces as "fork/exec .../go: no
	// such file or directory", which blames the toolchain. Say what is actually wrong.
	if fi, err := os.Stat(abs); err != nil {
		log.Fatalf("-module %s: %v", dir, err)
	} else if !fi.IsDir() {
		log.Fatalf("-module %s: not a directory", dir)
	}
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	cfg := &packages.Config{Mode: packageLoadMode, Tests: tests, Dir: abs}
	pkgs, err := goload.Load(cfg, patterns...)
	if err != nil {
		log.Fatalf("load %s: %v", abs, err)
	}
	if packages.PrintErrors(pkgs) > 0 {
		log.Fatalf("%s did not type-check", abs)
	}
	pkgs = distinctPackages(pkgs)
	if len(pkgs) == 0 {
		log.Fatalf("no packages matched %q in %s", patterns, abs)
	}
	acts := analyze(pkgs)
	if o.census {
		runCensus(pkgs, acts, o.table.rows, abs, out)
	}
	rep.Dir, rep.Patterns = abs, patterns
	rep.Packages, rep.Total = moduleStats(acts)
	if o.table != nil {
		if err := checkApplied(o.table.rows, rep.Total, tests); err != nil {
			for _, f := range malformedFindings(acts, abs) {
				log.Printf("%s: %s", f.Pos, f.Message)
			}
			log.Fatalf("-annotate: %v", err)
		}
	}
	path := writeJSON(out, "module-report.json", rep)
	if o.list {
		writeJSON(out, "module-findings.json", listFindings(acts, abs))
	}
	printModuleSummary(rep, path)
}

// moduleStats totals what the analyzers found, per package and overall. The stale analyzer's SAFE007
// reports are counted as UnsafeStale, not as findings; findingDiagnostics is the one place that
// says so, for the report and for -list alike.
func moduleStats(acts []*checker.Action) ([]PackageStats, PackageStats) {
	byID := map[string]*PackageStats{}
	for _, act := range acts {
		ps := byID[act.Package.ID]
		if ps == nil {
			ps = &PackageStats{Package: act.Package.ID, Findings: map[string]int{}}
			byID[act.Package.ID] = ps
		}
		if act.Analyzer == stale.Analyzer {
			hatches, ok := act.Result.([]annot.Hatch)
			if !ok {
				log.Fatalf("%s returned no hatches for %s", act.Analyzer.Name, act.Package.ID)
			}
			ps.UnsafeStale = len(hatches)
		}
		for _, d := range findingDiagnostics(act) {
			ps.Findings[d.Category]++
		}
		if act.Analyzer == ownership.Analyzer {
			s, ok := act.Result.(*ownership.Stats)
			if !ok || s == nil {
				log.Fatalf("%s returned no stats for %s", act.Analyzer.Name, act.Package.ID)
			}
			ps.Stats = *s
		}
	}
	var pkgs []PackageStats
	total := PackageStats{Package: "total", Findings: map[string]int{}}
	for _, ps := range byID {
		ps.Hatch = ps.HatchRatio()
		ps.Clean = ps.Transfers - ps.FlaggedTransfers
		pkgs = append(pkgs, *ps)
		total.add(ps.Stats)
		total.UnsafeStale += ps.UnsafeStale
		for c, n := range ps.Findings {
			total.Findings[c] += n
		}
	}
	total.Hatch = total.HatchRatio()
	total.Clean = total.Transfers - total.FlaggedTransfers
	sort.Slice(pkgs, func(i, j int) bool { return pkgs[i].Package < pkgs[j].Package })
	return pkgs, total
}

// findingDiagnostics returns the diagnostics of act that count as findings.
func findingDiagnostics(act *checker.Action) []analysis.Diagnostic {
	if act.Analyzer == stale.Analyzer {
		return nil
	}
	return act.Diagnostics
}

// malformedFindings lists the directives gosree could not apply (SAFE007 from the parser or a pass),
// positioned relative to dir: what a table that did not apply has to be fixed against.
func malformedFindings(acts []*checker.Action, dir string) []Finding {
	var out []Finding
	for _, f := range listFindings(acts, dir) {
		if f.Category == annot.CategoryMalformed {
			out = append(out, f)
		}
	}
	return out
}

// add sums s into the total. It names every Stats field, so a field added to Stats without a line
// here fails TestTotalAddsEveryField instead of totalling 0.
func (ps *PackageStats) add(s ownership.Stats) {
	t := &ps.Stats
	t.Transfers += s.Transfers
	t.FlaggedTransfers += s.FlaggedTransfers
	t.SuppressedTransfers += s.SuppressedTransfers
	t.Suppressed += s.Suppressed
	t.UnsafeScope += s.UnsafeScope
	t.Guarded += s.Guarded
	t.Holds += s.Holds
	t.Imm += s.Imm
	t.Iso += s.Iso
	t.Frozen += s.Frozen
	t.ReadOnly += s.ReadOnly
}

// checkApplied fails unless every table row took effect: no directive is malformed (SAFE007), and the
// counts gosree parsed match the table's. A row that anchored but did not parse would otherwise leave
// the run measuring less than the table claims. Without tests, rows in _test.go files are written but
// not loaded, so they are not expected.
func checkApplied(rows []annotation, t PackageStats, tests bool) error {
	if !tests {
		rows = slices.DeleteFunc(slices.Clone(rows), func(a annotation) bool { return strings.HasSuffix(a.file, "_test.go") })
	}
	want := directiveCounts(rows)
	got := map[string]int{"unsafe": t.UnsafeScope, "guarded_by": t.Guarded, "holds": t.Holds, "iso": t.Iso, "imm": t.Imm, "frozen": t.Frozen, "ro": t.ReadOnly}
	var bad []string
	for verb := range want {
		if _, ok := got[verb]; !ok {
			bad = append(bad, "unknown directive //gosree:"+verb)
		}
	}
	for verb, n := range got {
		if n != want[verb] {
			bad = append(bad, fmt.Sprintf("%s: table has %d, gosree parsed %d", verb, want[verb], n))
		}
	}
	if n := t.Findings[annot.CategoryMalformed]; n > 0 {
		bad = append(bad, fmt.Sprintf("%d malformed directives (%s)", n, annot.CategoryMalformed))
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		return fmt.Errorf("the table did not apply as written: %s", strings.Join(bad, "; "))
	}
	return nil
}

// noVCSStamp is what gosreeCommit reports for a binary built without version control information.
const noVCSStamp = "unknown (no vcs stamp)"

// readBuildInfo is where gosreeCommit reads the binary's build stamp; tests replace it.
var readBuildInfo = debug.ReadBuildInfo

// gosreeCommit names the source this binary was built from, read from the vcs, vcs.revision and
// vcs.modified settings that `go build` stamps when it builds inside a checkout (-buildvcs=auto).
// The result is:
//   - a fixed 7-character lowercase hex revision prefix, e.g. "8df1d77", for git;
//   - the same prefix preceded by "<vcs>:" for any other VCS, e.g. "hg:0123456";
//   - "-dirty" appended when the build tree had modified OR untracked files (Go's vcs.modified,
//     which counts untracked files; `git describe --dirty` does not). Any vcs.modified value other
//     than exactly "false" counts as dirty, or the flag is missing (the tree's state is then unknown);
//   - never a tag name or a commit count, unlike `git describe`;
//   - noVCSStamp when there is no stamp, no vcs setting, a revision that is not at least 7 lowercase
//     hex digits (so a non-hex svn or bzr revision is reported as unstamped, not guessed at), or
//     conflicting duplicate settings.
//
// It never consults the working directory, which says nothing about how the binary was built.
func gosreeCommit() string {
	info, ok := readBuildInfo()
	if !ok || info == nil {
		return noVCSStamp
	}
	seen := map[string]string{}
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs", "vcs.revision", "vcs.modified":
			if prev, dup := seen[s.Key]; dup && prev != s.Value {
				return noVCSStamp
			}
			seen[s.Key] = s.Value
		}
	}
	vcs, rev := seen["vcs"], seen["vcs.revision"]
	if vcs == "" || len(rev) < 7 {
		return noVCSStamp
	}
	for i := 0; i < len(rev); i++ {
		if c := rev[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return noVCSStamp
		}
	}
	out := rev[:7]
	if vcs != "git" {
		if !validVCSName(vcs) {
			return noVCSStamp
		}
		out = vcs + ":" + out
	}
	if seen["vcs.modified"] != "false" {
		out += "-dirty"
	}
	return out
}

// validVCSName reports whether s is a short lowercase ASCII word, so a stamped vcs name cannot
// smuggle other characters into the recorded field.
func validVCSName(s string) bool {
	if s == "" || len(s) > 16 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 'a' || s[i] > 'z' {
			return false
		}
	}
	return true
}

// distinctPackages drops the copies go/packages makes when tests are loaded, so no file is counted
// twice: package p also loads as "p [p.test]" (p plus its in-package tests), and "p.test" is the
// generated test main. Keep the test variant over the plain package, keep external "p_test [p.test]"
// packages, and drop the generated mains.
func distinctPackages(pkgs []*packages.Package) []*packages.Package {
	hasTestVariant := map[string]bool{}
	for _, p := range pkgs {
		if strings.HasSuffix(p.ID, ".test]") && p.PkgPath+" ["+p.PkgPath+".test]" == p.ID {
			hasTestVariant[p.PkgPath] = true
		}
	}
	var keep []*packages.Package
	for _, p := range pkgs {
		switch {
		case strings.HasSuffix(p.ID, ".test]"):
			keep = append(keep, p)
		case p.Name == "main" && strings.HasSuffix(p.ID, ".test"):
			// generated test main
		case hasTestVariant[p.PkgPath]:
			// counted through its test variant
		default:
			keep = append(keep, p)
		}
	}
	return keep
}

func printModuleSummary(rep ModuleReport, path string) {
	var b bytes.Buffer
	fmt.Fprintf(&b, "gosree on %s (%s, %s, tests=%v)\n", rep.Dir, strings.Join(rep.Patterns, " "), rep.GoVersion, rep.Tests)
	var shown []PackageStats
	width := len("package")
	quiet := 0
	for _, ps := range rep.Packages {
		if ps.Transfers == 0 && ps.Suppressed == 0 && len(ps.Findings) == 0 {
			quiet++
			continue
		}
		shown = append(shown, ps)
		width = max(width, len(displayName(ps.Package)))
	}
	fmt.Fprintf(&b, "  %-*s %9s %10s %9s  %s\n", width, "package", "transfers", "suppressed", "hatch", "findings")
	for _, ps := range shown {
		fmt.Fprintf(&b, "  %-*s %9d %10d %8.1f%%  %s\n", width, displayName(ps.Package), ps.Transfers,
			ps.SuppressedTransfers, 100*ps.HatchRatio(), findings(ps.Findings))
	}
	if quiet > 0 {
		fmt.Fprintf(&b, "  (%d packages with no transfers, suppressions or findings)\n", quiet)
	}
	t := rep.Total
	fmt.Fprintf(&b, "  total: %d transfers, %d needed //gosree:unsafe = %.1f%% (abandon threshold 20%%)\n",
		t.Transfers, t.SuppressedTransfers, 100*t.HatchRatio())
	fmt.Fprintf(&b, "         %d flagged (muted or not), %d clean\n", t.FlaggedTransfers, t.Clean)
	fmt.Fprintf(&b, "         %d findings muted, %d //gosree:unsafe directives (%d muted nothing); remaining findings: %s\n",
		t.Suppressed, t.UnsafeScope, t.UnsafeStale, findings(t.Findings))
	fmt.Fprintf(&b, "         checked claims (not counted as escape hatches): %d guarded_by, %d holds, %d imm, %d iso\n",
		t.Guarded, t.Holds, t.Imm, t.Iso)
	if rep.Rev != "" {
		fmt.Fprintf(&b, "  archived %s at %s (%s); %d annotations; gosree %s\n", rep.Subdir, rep.Rev, rep.Repo, rep.Annotations, rep.GosreeCommit)
	}
	b.WriteString("  transfers are go statements, callbacks run on another goroutine (time.AfterFunc, WaitGroup.Go,\n" +
		"  errgroup, net/http handlers), channel sends and //gosree:iso arguments\n")
	fmt.Fprintf(&b, "  report: %s\n", path)
	if _, err := os.Stdout.Write(b.Bytes()); err != nil {
		log.Fatalf("write summary: %v", err)
	}
}

// displayName shortens a test variant's ID, "p [p.test]", to "p +tests" for the table; the JSON
// keeps the full ID.
func displayName(id string) string {
	if base, rest, ok := strings.Cut(id, " ["); ok && rest == base+".test]" {
		return base + " +tests"
	}
	return id
}

func findings(m map[string]int) string {
	if len(m) == 0 {
		return "none"
	}
	var cats []string
	for c := range m {
		cats = append(cats, c)
	}
	sort.Strings(cats)
	var parts []string
	for _, c := range cats {
		parts = append(parts, fmt.Sprintf("%s=%d", c, m[c]))
	}
	return strings.Join(parts, " ")
}
