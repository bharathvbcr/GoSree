// Command gosree-corpus measures gosree on a body of code.
//
// By default it runs gosree over the Go race detector's own test corpus
// ($GOROOT/src/runtime/race/testdata) and reports how many TestRace* functions it flags and how many
// TestNoRace* functions it leaves clean. The corpus is copied into <out>/racecorpus on every run and
// never committed: it is GOROOT content, and copying it fresh ties the numbers to the installed Go
// release. Files that cannot build outside GOROOT (cgo, GOROOT-internal imports) are skipped and
// counted. It then measures a second copy, <out>/racecorpus-annotated, carrying the //gosree:guarded_by
// directives its lock-discipline tests would have (annotations.go), and reports both.
//
//	go run ./cmd/gosree-corpus -out build
//
// With -module it analyses the packages of any module instead and reports how often the
// //gosree:unsafe escape hatch was needed: suppressed transfers over all transfers, per package and in
// total, with the findings that remain. The report goes to <out>/module-report.json.
//
//	go run ./cmd/gosree-corpus -module ~/src/service [-tests] [packages]
//
// A reference service is measured on an archived commit instead, optionally with a table of //gosree:
// directives added to the archived copy, and -list writes every finding for diffing runs:
//
//	go run ./cmd/gosree-corpus -git ~/src/repo -rev <sha> -subdir backend/svc \
//	    -annotate cmd/gosree-corpus/refservice/svc.tsv -list -out build/ref [-tests]
package main

import (
	"bytes"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"flag"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"go/types"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/internal/annot/stale"
	"github.com/bharathvbcr/gosree/internal/goload"
	"github.com/bharathvbcr/gosree/passes/ownership"
	"github.com/bharathvbcr/gosree/passes/syncproto"
	"github.com/bharathvbcr/gosree/passes/unsafeban"
)

// Report is the machine-readable result, written to <out>/corpus-report.json.
type Report struct {
	GoVersion string   `json:"go_version"`
	Files     int      `json:"files"`
	Skipped   []string `json:"skipped_files"`
	// Annotations counts the //gosree: directives added to the corpus (0 for the corpus as shipped).
	Annotations int  `json:"annotations"`
	Race        Side `json:"race"`
	NoRace      Side `json:"norace"`
}

// Side summarises one half of the corpus.
type Side struct {
	Total int `json:"total"`
	// Flagged counts functions with at least one gosree diagnostic in the function or in a
	// same-package function it references.
	Flagged int `json:"flagged"`
	// ByCategory counts functions per diagnostic category (a function can count in several).
	ByCategory map[string]int `json:"by_category"`
	// ForkJoinOnly counts flagged functions whose every diagnostic is SAFE003-forkjoin.
	ForkJoinOnly int      `json:"forkjoin_only"`
	Unflagged    []string `json:"unflagged"`
	Flags        []Flag   `json:"flags"`
}

// Flag is one flagged function with the categories it was flagged for.
type Flag struct {
	Test       string   `json:"test"`
	Categories []string `json:"categories"`
}

func main() {
	out := flag.String("out", "build", "directory for the corpus copy and the report")
	module := flag.String("module", "", "analyse the module in this directory instead of the race corpus; remaining arguments are package patterns (default ./...)")
	tests := flag.Bool("tests", false, "with -module or -git: include each package's test files")
	gitRepo := flag.String("git", "", "analyse a module archived from this git repository at -rev (its -subdir), extracted under <out>; the repository is only read")
	rev := flag.String("rev", "", "with -git: the commit to archive")
	subdir := flag.String("subdir", "", "with -git: the module's directory inside the repository")
	annotate := flag.String("annotate", "", "with -module or -git: add the //gosree: directives of this annotation table (refservice/*.tsv) to the code first; needs -git, so the code annotated is a copy")
	list := flag.Bool("list", false, "with -module or -git: also write every finding to <out>/module-findings.json")
	censusFlag := flag.Bool("census", false, "with -annotate: resolve the table's production IMM_BLOCKED hatches to types and classify what stops each from being imm (writes <out>/census.json)")
	flag.Parse()
	log.SetFlags(0)
	if *gitRepo != "" || *module != "" {
		opts := moduleOpts{dir: *module, tests: *tests, patterns: flag.Args(), out: *out, list: *list, census: *censusFlag, diag: os.Stderr}
		if *gitRepo != "" {
			if *module != "" || *rev == "" || *subdir == "" {
				log.Fatal("-git needs -rev and -subdir, and replaces -module")
			}
			opts.git = &gitSource{repo: *gitRepo, rev: *rev, subdir: *subdir}
		}
		if *annotate != "" {
			if opts.git == nil {
				log.Fatal("-annotate needs -git: annotations are written into an archived copy, never into a checkout")
			}
			tab, err := loadAnnotationTable(*annotate)
			if err != nil {
				log.Fatal(err)
			}
			opts.table = &tab
		}
		if opts.census && opts.table == nil {
			log.Fatal("-census needs -annotate: it reads the table's IMM_BLOCKED rows")
		}
		runModule(opts)
		return
	}
	if flag.NArg() > 0 {
		log.Fatalf("package patterns need -module (got %q)", flag.Args())
	}

	goroot, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		log.Fatalf("go env GOROOT: %v", err)
	}
	src := filepath.Join(strings.TrimSpace(string(goroot)), "src", "runtime", "race", "testdata")
	dst, err := filepath.Abs(filepath.Join(*out, "racecorpus"))
	if err != nil {
		log.Fatal(err)
	}
	copied, skipped, err := copyCorpus(src, dst)
	if err != nil {
		log.Fatalf("copy corpus: %v", err)
	}
	rep := measureCorpus(dst)
	rep.Files = copied
	rep.Skipped = skipped
	path := writeJSON(*out, "corpus-report.json", rep)
	printSummary("gosree race corpus", rep, path)

	// The same corpus with the //gosree: directives its lock-discipline tests would carry.
	adst, err := filepath.Abs(filepath.Join(*out, "racecorpus-annotated"))
	if err != nil {
		log.Fatal(err)
	}
	if _, _, err := copyCorpus(src, adst); err != nil {
		log.Fatalf("copy corpus: %v", err)
	}
	if err := applyAnnotations(adst, corpusAnnotations); err != nil {
		log.Fatalf("annotate corpus: %v", err)
	}
	arep := measureCorpus(adst)
	arep.Files = copied
	arep.Skipped = skipped
	arep.Annotations = len(corpusAnnotations)
	apath := writeJSON(*out, "corpus-report-annotated.json", arep)
	fmt.Println()
	printSummary(fmt.Sprintf("gosree race corpus, annotated (%d directives)", len(corpusAnnotations)), arep, apath)
	printAnnotated(rep, arep)
}

const packageLoadMode = packages.NeedName |
	packages.NeedFiles |
	packages.NeedCompiledGoFiles |
	packages.NeedImports |
	packages.NeedDeps |
	packages.NeedTypes |
	packages.NeedSyntax |
	packages.NeedTypesInfo |
	packages.NeedTypesSizes

// measureCorpus loads the corpus copy in dir as a race build and scores gosree's findings on it.
func measureCorpus(dir string) Report {
	// The corpus calls runtime.RaceDisable, which only exists in race builds.
	cfg := &packages.Config{Mode: packageLoadMode, Tests: true, Dir: dir, BuildFlags: []string{"-race"}}
	pkgs, err := goload.Load(cfg, "./...")
	if err != nil {
		log.Fatalf("load corpus: %v", err)
	}
	if packages.PrintErrors(pkgs) > 0 {
		log.Fatalf("corpus in %s did not type-check", dir)
	}
	var test *packages.Package
	for _, p := range pkgs {
		if p.Name == "race_test" && strings.HasSuffix(p.ID, ".test]") {
			test = p
		}
	}
	if test == nil {
		log.Fatal("no external test package race_test was loaded")
	}
	var diags []analysis.Diagnostic
	for _, act := range analyze([]*packages.Package{test}) {
		if act.Analyzer == stale.Analyzer {
			continue // scored findings only; stale hatches are not race-corpus findings
		}
		diags = append(diags, act.Diagnostics...)
	}
	rep := score(test, diags)
	rep.GoVersion = runtime.Version()
	return rep
}

// printAnnotated shows, for each annotated test, its categories without and with the annotations.
func printAnnotated(plain, annotated Report) {
	cats := func(r Report) map[string]string {
		out := map[string]string{}
		for _, s := range []Side{r.Race, r.NoRace} {
			for _, f := range s.Flags {
				out[f.Test] = strings.Join(f.Categories, ",")
			}
		}
		return out
	}
	before, after := cats(plain), cats(annotated)
	show := func(c string) string {
		if c == "" {
			return "clean"
		}
		return c
	}
	fmt.Println("  annotated tests (without -> with):")
	for _, name := range annotatedTests() {
		fmt.Printf("    %-40s %s -> %s\n", name, show(before[name]), show(after[name]))
	}
}

// analyze runs the analyzers whose findings the corpus scores (annot, unsafeban, ownership) and the
// stale analyzer on pkgs, and returns the root actions, failing on any analyzer error: a pass that
// could not run must not look like a pass that found nothing. The stale analyzer requires every pass
// that mutes findings through //gosree:unsafe, so borrow and errcheck also run (as its dependencies,
// not as roots), and its result is the final list of scopes that muted nothing.
func analyze(pkgs []*packages.Package) []*checker.Action {
	analyzers := []*analysis.Analyzer{annot.Analyzer, unsafeban.Analyzer, ownership.Analyzer, syncproto.Analyzer, stale.Analyzer}
	graph, err := checker.Analyze(analyzers, pkgs, nil)
	if err != nil {
		log.Fatalf("analyze: %v", err)
	}
	for _, act := range graph.Roots {
		if act.Err != nil {
			log.Fatalf("%s failed on %s: %v", act.Analyzer.Name, act.Package.ID, act.Err)
		}
	}
	return graph.Roots
}

// writeAtomic replaces path with data through a temporary file in the same directory so an
// interrupted write cannot leave a truncated report.
func writeAtomic(path string, data []byte, mode os.FileMode) (err error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".gosree-corpus-*.tmp")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(tmp.Name())
		}
	}()
	if _, err = tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err = tmp.Chmod(mode.Perm()); err != nil {
		_ = tmp.Close()
		return err
	}
	if err = tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func writeJSON(dir, name string, v any) string {
	data, err := json.Marshal(v, jsontext.WithIndent("  "), json.Deterministic(true))
	if err != nil {
		log.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Fatal(err)
	}
	// Absolute, so the printed path works from wherever the command was started (go -C changes the
	// directory it resolves against).
	path, err := filepath.Abs(filepath.Join(dir, name))
	if err != nil {
		log.Fatal(err)
	}
	if err := writeAtomic(path, append(data, '\n'), 0o644); err != nil {
		log.Fatal(err)
	}
	return path
}

func copyCorpus(src, dst string) (copied int, skipped []string, err error) {
	if err := os.RemoveAll(dst); err != nil {
		return 0, nil, err
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return 0, nil, err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return 0, nil, err
	}
	raceCtx := build.Default
	raceCtx.BuildTags = append(append([]string(nil), raceCtx.BuildTags...), "race")
	fset := token.NewFileSet()
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, "_test.go") {
			continue
		}
		if ok, err := raceCtx.MatchFile(src, name); err != nil || !ok {
			skipped = append(skipped, name+" (build constraints)")
			continue
		}
		data, err := os.ReadFile(filepath.Join(src, name))
		if err != nil {
			return 0, nil, err
		}
		f, err := parser.ParseFile(fset, name, data, parser.ImportsOnly)
		if err != nil {
			return 0, nil, err
		}
		if f.Name.Name != "race_test" {
			skipped = append(skipped, name+" (package "+f.Name.Name+")")
			continue
		}
		if why := unbuildable(f); why != "" {
			skipped = append(skipped, name+" ("+why+")")
			continue
		}
		if err := os.WriteFile(filepath.Join(dst, name), data, 0o644); err != nil {
			return 0, nil, err
		}
		copied++
	}
	ver := strings.TrimPrefix(runtime.Version(), "go")
	if parts := strings.SplitN(ver, ".", 3); len(parts) >= 2 {
		ver = parts[0] + "." + parts[1]
	}
	files := map[string]string{
		"go.mod": "module racecorpus\n\ngo " + ver + "\n",
		"doc.go": "// Package race holds a copy of the Go race detector's test corpus as its external tests.\npackage race\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dst, name), []byte(content), 0o644); err != nil {
			return 0, nil, err
		}
	}
	return copied, skipped, nil
}

// unbuildable says why a corpus file cannot build outside GOROOT, or returns "".
func unbuildable(f *ast.File) string {
	for _, imp := range f.Imports {
		switch {
		case imp.Path.Value == `"C"`:
			return "cgo"
		case strings.HasPrefix(imp.Path.Value, `"internal/`):
			return "imports " + imp.Path.Value
		}
	}
	return ""
}

type funcInfo struct {
	decl  *ast.FuncDecl
	cats  map[string]bool
	calls map[string]bool
}

func score(p *packages.Package, diags []analysis.Diagnostic) Report {
	funcs := map[string]*funcInfo{}
	var order []*funcInfo
	for _, f := range p.Syntax {
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Recv != nil {
				continue
			}
			fi := &funcInfo{decl: fd, cats: map[string]bool{}, calls: map[string]bool{}}
			ast.Inspect(fd, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok {
					if fn, ok := p.TypesInfo.Uses[id].(*types.Func); ok && fn.Pkg() == p.Types && fn.Parent() == p.Types.Scope() {
						fi.calls[fn.Name()] = true
					}
				}
				return true
			})
			funcs[fd.Name.Name] = fi
			order = append(order, fi)
		}
	}
	// A finding counts for the function it is in and for every function holding one of its related
	// positions: a declaration-site SAFE006 implicates the functions whose writes make the variable
	// mutable. The transfer a SAFE003 or SAFE008 points back at is not one: the finding is where the
	// misuse is.
	for _, d := range diags {
		positions := []token.Pos{d.Pos}
		for _, r := range d.Related {
			if r.Message != ownership.TransferRelated {
				positions = append(positions, r.Pos)
			}
		}
		for _, pos := range positions {
			for _, fi := range order {
				if pos >= fi.decl.Pos() && pos < fi.decl.End() {
					fi.cats[d.Category] = true
					break
				}
			}
		}
	}
	rep := Report{
		Race:   Side{ByCategory: map[string]int{}},
		NoRace: Side{ByCategory: map[string]int{}},
	}
	for _, fi := range order {
		name := fi.decl.Name.Name
		var side *Side
		switch {
		case strings.HasPrefix(name, "TestRace"):
			side = &rep.Race
		case strings.HasPrefix(name, "TestNoRace"):
			side = &rep.NoRace
		default:
			continue
		}
		side.Total++
		cats := reachableCategories(fi, funcs)
		if len(cats) == 0 {
			side.Unflagged = append(side.Unflagged, name)
			continue
		}
		side.Flagged++
		var list []string
		forkOnly := true
		for c := range cats {
			list = append(list, c)
			side.ByCategory[c]++
			if c != ownership.UseAfterSynced {
				forkOnly = false
			}
		}
		if forkOnly {
			side.ForkJoinOnly++
		}
		sort.Strings(list)
		side.Flags = append(side.Flags, Flag{Test: name, Categories: list})
	}
	sort.Strings(rep.Race.Unflagged)
	sort.Strings(rep.NoRace.Unflagged)
	return rep
}

func reachableCategories(root *funcInfo, funcs map[string]*funcInfo) map[string]bool {
	cats := map[string]bool{}
	seen := map[*funcInfo]bool{}
	stack := []*funcInfo{root}
	for len(stack) > 0 {
		fi := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[fi] {
			continue
		}
		seen[fi] = true
		for c := range fi.cats {
			cats[c] = true
		}
		for name := range fi.calls {
			if callee := funcs[name]; callee != nil {
				stack = append(stack, callee)
			}
		}
	}
	return cats
}

func pct(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return 100 * float64(a) / float64(b)
}

func printSummary(title string, rep Report, path string) {
	var b bytes.Buffer
	fmt.Fprintf(&b, "%s (%s, %d files copied, %d skipped: %s)\n",
		title, rep.GoVersion, rep.Files, len(rep.Skipped), strings.Join(rep.Skipped, ", "))
	fmt.Fprintf(&b, "  TestRace*   flagged %3d / %3d  (%.1f%%)\n", rep.Race.Flagged, rep.Race.Total, pct(rep.Race.Flagged, rep.Race.Total))
	clean := rep.NoRace.Total - rep.NoRace.Flagged
	fmt.Fprintf(&b, "  TestNoRace* clean   %3d / %3d  (%.1f%%); flagged only for fork-join: %d\n",
		clean, rep.NoRace.Total, pct(clean, rep.NoRace.Total), rep.NoRace.ForkJoinOnly)
	for _, side := range []struct {
		name string
		s    Side
	}{{"TestRace*", rep.Race}, {"TestNoRace*", rep.NoRace}} {
		var cats []string
		for c := range side.s.ByCategory {
			cats = append(cats, c)
		}
		sort.Strings(cats)
		fmt.Fprintf(&b, "  %s by category:", side.name)
		for _, c := range cats {
			fmt.Fprintf(&b, " %s=%d", c, side.s.ByCategory[c])
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "  missed races (%d): %s\n", len(rep.Race.Unflagged), strings.Join(rep.Race.Unflagged, ", "))
	fmt.Fprintf(&b, "  report: %s\n", path)
	if _, err := os.Stdout.Write(b.Bytes()); err != nil {
		log.Fatalf("write summary: %v", err)
	}
}
