// Package buildmatrix discovers build configurations (GOOS, GOARCH, //go:build tags,
// and //go:build ignore files) in Go package directories, runs full type-checked
// analysis for each buildable configuration, and merges deduplicated diagnostics.
package buildmatrix

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/passes/unsafeban"
)

// DefaultMaxConfigs is the default upper bound on discovered build configurations per run.
const DefaultMaxConfigs = 16

// Exit codes matching cmd/gosree.
const (
	ExitClean    = 0
	ExitFailed   = 1
	ExitFindings = 3
)

// Target represents one Go build configuration.
type Target struct {
	GOOS   string
	GOARCH string
	Tags   []string // sorted, deduplicated
}

// String formats the target in a human-readable form.
func (t Target) String() string {
	base := t.GOOS + "/" + t.GOARCH
	if len(t.Tags) > 0 {
		return base + " -tags=" + strings.Join(t.Tags, ",")
	}
	return base
}

// Key returns a canonical deduplication key for t.
func (t Target) Key() string {
	return t.GOOS + "\x00" + t.GOARCH + "\x00" + strings.Join(t.Tags, ",")
}

// MatchesExclude reports whether t matches a user-supplied exclusion spec such as
// "windows", "windows/amd64", "GOOS=windows", "GOARCH=arm64", "tag:gosree_off", or "gosree_off".
func (t Target) MatchesExclude(spec string) bool {
	s := strings.TrimSpace(spec)
	if s == "" {
		return false
	}
	if s == t.String() || s == t.GOOS+"/"+t.GOARCH {
		return true
	}
	if strings.HasPrefix(s, "GOOS=") {
		return t.GOOS == strings.TrimPrefix(s, "GOOS=")
	}
	if strings.HasPrefix(s, "GOARCH=") {
		return t.GOARCH == strings.TrimPrefix(s, "GOARCH=")
	}
	if strings.HasPrefix(s, "tag:") {
		tag := strings.TrimPrefix(s, "tag:")
		return slices.Contains(t.Tags, tag)
	}
	if strings.HasPrefix(s, "tags=") {
		want := strings.TrimPrefix(s, "tags=")
		for _, part := range strings.Split(want, ",") {
			part = strings.TrimSpace(part)
			if part != "" && slices.Contains(t.Tags, part) {
				return true
			}
		}
		return false
	}
	if knownGOOS[s] && t.GOOS == s {
		return true
	}
	if knownGOARCH[s] && t.GOARCH == s {
		return true
	}
	return slices.Contains(t.Tags, s)
}

// Plan holds the discovered build configurations and //go:build ignore files.
type Plan struct {
	Targets     []Target
	IgnoreFiles []string
	Capped      bool
	CapWarnings []string
}

// NeedsMatrix reports whether the plan requires multi-target or ignore-file analysis
// beyond a single host-only multichecker run.
func (p *Plan) NeedsMatrix() bool {
	if p == nil {
		return false
	}
	return len(p.Targets) > 1 || len(p.IgnoreFiles) > 0 || p.Capped
}

// DiscoverOptions configures target discovery.
type DiscoverOptions struct {
	Dir            string
	HostGOOS       string
	HostGOARCH     string
	BaseTags       []string
	ExcludeTargets []string
	IncludeTests   bool
	MaxConfigs     int
}

// RunOptions configures matrix execution and output formatting.
type RunOptions struct {
	Dir          string
	IncludeTests bool
	JSON         bool
	Stdout       io.Writer
	Stderr       io.Writer
}

// Diagnostic is one deduplicated finding from a target analysis or ignore-file check.
type Diagnostic struct {
	PkgPath  string
	Analyzer string
	Filename string
	Line     int
	Column   int
	Message  string
}

// Result holds the merged diagnostics, errors, and exit status of a matrix run.
type Result struct {
	Diagnostics []Diagnostic
	Errors      []string
	ExitCode    int
}

// Discover inspects target package directories for GOOS/GOARCH suffixes, //go:build constraints,
// and //go:build ignore files, synthesizing a bounded set of covering build targets.
func Discover(patterns []string, opts DiscoverOptions) (*Plan, error) {
	if len(patterns) == 0 || hasExplicitGoFiles(patterns) {
		return &Plan{}, nil
	}
	dir := opts.Dir
	if dir == "" {
		dir = "."
	}
	hostGOOS := opts.HostGOOS
	if hostGOOS == "" {
		hostGOOS = os.Getenv("GOOS")
	}
	if hostGOOS == "" {
		hostGOOS = runtime.GOOS
	}
	hostGOARCH := opts.HostGOARCH
	if hostGOARCH == "" {
		hostGOARCH = os.Getenv("GOARCH")
	}
	if hostGOARCH == "" {
		hostGOARCH = runtime.GOARCH
	}
	maxConfigs := opts.MaxConfigs
	if maxConfigs <= 0 {
		maxConfigs = DefaultMaxConfigs
	}

	baseTags := normalizeTags(opts.BaseTags)
	host := Target{GOOS: hostGOOS, GOARCH: hostGOARCH, Tags: baseTags}

	dirs := resolvePackageDirs(dir, patterns, baseTags)
	if len(dirs) == 0 {
		return &Plan{Targets: []Target{host}}, nil
	}

	plan := &Plan{}
	seenTargets := map[string]bool{}
	addTarget := func(t Target) bool {
		t.Tags = normalizeTags(t.Tags)
		if isExcluded(t, opts.ExcludeTargets) {
			return false
		}
		k := t.Key()
		if seenTargets[k] {
			return true
		}
		seenTargets[k] = true
		plan.Targets = append(plan.Targets, t)
		return true
	}
	addTarget(host)

	seenIgnore := map[string]bool{}
	for _, pkgDir := range dirs {
		entries, err := os.ReadDir(pkgDir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			if !strings.HasSuffix(name, ".go") || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
				continue
			}
			if !opts.IncludeTests && strings.HasSuffix(name, "_test.go") {
				continue
			}
			fullPath := filepath.Join(pkgDir, name)
			fileGOOS, fileGOARCH := parseFilenameConstraint(name)
			expr, err := parseBuildConstraint(fullPath)
			if err != nil {
				continue
			}
			if isIgnoreConstraint(expr) {
				absPath, err := filepath.Abs(fullPath)
				if err != nil {
					absPath = fullPath
				}
				if !seenIgnore[absPath] {
					seenIgnore[absPath] = true
					plan.IgnoreFiles = append(plan.IgnoreFiles, absPath)
				}
				continue
			}

			// Check if any already-selected target satisfies this file.
			covered := false
			for _, t := range plan.Targets {
				if targetMatchesFile(t, fileGOOS, fileGOARCH, expr) {
					covered = true
					break
				}
			}
			if covered {
				continue
			}

			cand, ok := synthesizeTarget(host, fileGOOS, fileGOARCH, expr)
			if !ok {
				continue
			}
			cand.Tags = normalizeTags(cand.Tags)
			if isExcluded(cand, opts.ExcludeTargets) {
				continue
			}
			if seenTargets[cand.Key()] {
				continue
			}
			if len(plan.Targets) >= maxConfigs {
				plan.Capped = true
				plan.CapWarnings = append(plan.CapWarnings, fmt.Sprintf(
					"gosree: build-matrix configuration limit (%d) reached in %s; skipping additional target %s (for %s)",
					maxConfigs, pkgDir, cand.String(), name,
				))
				continue
			}
			addTarget(cand)
		}
	}

	slices.Sort(plan.IgnoreFiles)
	return plan, nil
}

// Run executes full type-checked analysis for each target in plan, checks any //go:build ignore
// files for unsafe code, merges deduplicated diagnostics, writes formatted output, and returns
// the aggregated result.
func Run(patterns []string, analyzers []*analysis.Analyzer, plan *Plan, opts RunOptions) *Result {
	res := &Result{ExitCode: ExitClean}
	stdout := opts.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	stderr := opts.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	dir := opts.Dir
	if dir == "" {
		dir = "."
	}

	for _, w := range plan.CapWarnings {
		fmt.Fprintln(stderr, w)
	}

	type diagKey struct {
		file, analyzer, msg string
		line, col           int
	}
	seen := map[diagKey]bool{}
	addDiag := func(d Diagnostic) {
		k := diagKey{
			file:     d.Filename,
			line:     d.Line,
			col:      d.Column,
			analyzer: d.Analyzer,
			msg:      d.Message,
		}
		if seen[k] {
			return
		}
		seen[k] = true
		res.Diagnostics = append(res.Diagnostics, d)
	}

	// Track per-package errors for JSON output.
	pkgErrors := map[string]map[string]string{}
	addPkgErr := func(pkgPath, analyzer, msg string) {
		res.Errors = append(res.Errors, msg)
		if pkgErrors[pkgPath] == nil {
			pkgErrors[pkgPath] = map[string]string{}
		}
		pkgErrors[pkgPath][analyzer] = msg
	}

	failed := false
	for _, target := range plan.Targets {
		env := envWithTarget(os.Environ(), target.GOOS, target.GOARCH)
		var buildFlags []string
		if len(target.Tags) > 0 {
			buildFlags = append(buildFlags, "-tags="+strings.Join(target.Tags, ","))
		}
		cfg := &packages.Config{
			Mode:       packages.LoadAllSyntax,
			Dir:        dir,
			Env:        env,
			BuildFlags: buildFlags,
			Tests:      opts.IncludeTests,
		}
		pkgs, err := packages.Load(cfg, patterns...)
		if err != nil {
			failed = true
			addPkgErr(strings.Join(patterns, ","), "buildmatrix", fmt.Sprintf("target %s: failed to load packages: %v", target.String(), err))
			continue
		}
		var cleanPkgs []*packages.Package
		for _, pkg := range pkgs {
			if len(pkg.Errors) > 0 {
				failed = true
				for _, pe := range pkg.Errors {
					addPkgErr(pkg.PkgPath, "buildmatrix", fmt.Sprintf("target %s: %v", target.String(), pe))
				}
				continue
			}
			cleanPkgs = append(cleanPkgs, pkg)
		}
		if len(cleanPkgs) == 0 {
			if len(pkgs) == 0 {
				failed = true
				addPkgErr(strings.Join(patterns, ","), "buildmatrix", fmt.Sprintf("target %s: matched no packages", target.String()))
			}
			continue
		}
		graph, err := checker.Analyze(analyzers, cleanPkgs, nil)
		if err != nil {
			failed = true
			addPkgErr(strings.Join(patterns, ","), "buildmatrix", fmt.Sprintf("target %s: analysis failed: %v", target.String(), err))
			continue
		}
		for _, act := range graph.Roots {
			if act.Err != nil {
				failed = true
				addPkgErr(act.Package.PkgPath, act.Analyzer.Name, fmt.Sprintf("target %s: %v", target.String(), act.Err))
				continue
			}
			for _, d := range act.Diagnostics {
				pos := act.Package.Fset.Position(d.Pos)
				addDiag(Diagnostic{
					PkgPath:  act.Package.PkgPath,
					Analyzer: act.Analyzer.Name,
					Filename: pos.Filename,
					Line:     pos.Line,
					Column:   pos.Column,
					Message:  d.Message,
				})
			}
		}
	}

	// Check //go:build ignore files when safeunsafe is active.
	if hasAnalyzer(analyzers, unsafeban.Analyzer.Name) {
		for _, ignoreFile := range plan.IgnoreFiles {
			diags := analyzeIgnoreFile(dir, ignoreFile)
			for _, d := range diags {
				addDiag(d)
			}
		}
	}

	slices.SortFunc(res.Diagnostics, func(a, b Diagnostic) int {
		return cmp.Or(
			cmp.Compare(a.Filename, b.Filename),
			cmp.Compare(a.Line, b.Line),
			cmp.Compare(a.Column, b.Column),
			cmp.Compare(a.Analyzer, b.Analyzer),
			cmp.Compare(a.Message, b.Message),
		)
	})

	if opts.JSON {
		writeJSONOutput(stdout, res.Diagnostics, pkgErrors)
	} else {
		for _, e := range res.Errors {
			fmt.Fprintln(stderr, "gosree:", e)
		}
		for _, d := range res.Diagnostics {
			fmt.Fprintf(stderr, "%s:%d:%d: %s\n", d.Filename, d.Line, d.Column, d.Message)
		}
	}

	switch {
	case failed:
		res.ExitCode = ExitFailed
	case len(res.Diagnostics) > 0:
		res.ExitCode = ExitFindings
	default:
		res.ExitCode = ExitClean
	}
	return res
}

type jsonDiag struct {
	Posn    string `json:"posn"`
	Message string `json:"message"`
}

func writeJSONOutput(w io.Writer, diags []Diagnostic, pkgErrors map[string]map[string]string) {
	tree := map[string]map[string]any{}
	for _, d := range diags {
		pkg := d.PkgPath
		if pkg == "" {
			pkg = filepath.Dir(d.Filename)
		}
		if tree[pkg] == nil {
			tree[pkg] = map[string]any{}
		}
		list, _ := tree[pkg][d.Analyzer].([]jsonDiag)
		list = append(list, jsonDiag{
			Posn:    fmt.Sprintf("%s:%d:%d", d.Filename, d.Line, d.Column),
			Message: d.Message,
		})
		tree[pkg][d.Analyzer] = list
	}
	for pkg, byAnalyzer := range pkgErrors {
		if tree[pkg] == nil {
			tree[pkg] = map[string]any{}
		}
		for an, msg := range byAnalyzer {
			tree[pkg][an] = map[string]string{"error": msg}
		}
	}
	encoded, err := json.Marshal(tree, json.Deterministic(true), jsontext.WithIndent("\t"))
	if err != nil {
		fmt.Fprintln(w, "{}")
		return
	}
	w.Write(append(encoded, '\n'))
}

func hasAnalyzer(analyzers []*analysis.Analyzer, name string) bool {
	for _, a := range analyzers {
		if a.Name == name {
			return true
		}
	}
	return false
}

func hasExplicitGoFiles(patterns []string) bool {
	for _, p := range patterns {
		if strings.HasSuffix(p, ".go") {
			return true
		}
	}
	return false
}

func resolvePackageDirs(workDir string, patterns []string, baseTags []string) []string {
	args := []string{"list", "-e", "-f", "{{.Dir}}"}
	if len(baseTags) > 0 {
		args = append(args, "-tags="+strings.Join(baseTags, ","))
	}
	args = append(args, patterns...)
	cmd := exec.Command("go", args...)
	cmd.Dir = workDir
	var out bytes.Buffer
	cmd.Stdout = &out

	seen := map[string]bool{}
	var dirs []string
	addDir := func(d string) {
		d = strings.TrimSpace(d)
		if d == "" {
			return
		}
		abs, err := filepath.Abs(d)
		if err != nil {
			abs = d
		}
		if fi, err := os.Stat(abs); err != nil || !fi.IsDir() {
			return
		}
		if !seen[abs] {
			seen[abs] = true
			dirs = append(dirs, abs)
		}
	}

	if err := cmd.Run(); err == nil {
		for _, line := range strings.Split(out.String(), "\n") {
			addDir(line)
		}
	}

	// Fallback for direct local directory patterns that may have no host-matching files.
	for _, p := range patterns {
		if strings.Contains(p, "...") {
			continue
		}
		cand := p
		if !filepath.IsAbs(cand) {
			cand = filepath.Join(workDir, cand)
		}
		addDir(cand)
	}
	return dirs
}

func normalizeTags(tags []string) []string {
	if len(tags) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, t := range tags {
		for _, part := range strings.Split(t, ",") {
			part = strings.TrimSpace(part)
			if part != "" && !seen[part] {
				seen[part] = true
				out = append(out, part)
			}
		}
	}
	slices.Sort(out)
	return out
}

func isExcluded(t Target, excludes []string) bool {
	for _, ex := range excludes {
		if t.MatchesExclude(ex) {
			return true
		}
	}
	return false
}

func envWithTarget(base []string, goos, goarch string) []string {
	out := make([]string, 0, len(base)+2)
	for _, kv := range base {
		if strings.HasPrefix(kv, "GOOS=") || strings.HasPrefix(kv, "GOARCH=") {
			continue
		}
		out = append(out, kv)
	}
	out = append(out, "GOOS="+goos, "GOARCH="+goarch)
	return out
}

// parseFilenameConstraint extracts GOOS and GOARCH constraints from a Go filename
// according to go/build rules (*_GOOS.go, *_GOARCH.go, *_GOOS_GOARCH.go, with optional _test).
func parseFilenameConstraint(filename string) (goos, goarch string) {
	name := strings.TrimSuffix(filename, ".go")
	name = strings.TrimSuffix(name, "_test")
	parts := strings.Split(name, "_")
	if len(parts) < 2 {
		return "", ""
	}
	last := parts[len(parts)-1]
	if len(parts) >= 3 {
		prev := parts[len(parts)-2]
		if knownGOOS[prev] && knownGOARCH[last] {
			return prev, last
		}
	}
	if knownGOOS[last] {
		return last, ""
	}
	if knownGOARCH[last] {
		return "", last
	}
	return "", ""
}

// parseBuildConstraint reads //go:build or // +build constraints from the file header.
func parseBuildConstraint(path string) (constraint.Expr, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var goBuild constraint.Expr
	var plusBuilds []constraint.Expr

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "package ") {
			break
		}
		if !strings.HasPrefix(line, "//") {
			// Skip block comments or stop at code.
			if strings.HasPrefix(line, "/*") || strings.HasPrefix(line, "*") {
				continue
			}
			break
		}
		if constraint.IsGoBuild(line) {
			expr, err := constraint.Parse(line)
			if err != nil {
				return nil, err
			}
			goBuild = expr
		} else if constraint.IsPlusBuild(line) {
			expr, err := constraint.Parse(line)
			if err != nil {
				return nil, err
			}
			plusBuilds = append(plusBuilds, expr)
		}
	}
	if goBuild != nil {
		return goBuild, nil
	}
	if len(plusBuilds) == 0 {
		return nil, nil
	}
	combined := plusBuilds[0]
	for _, e := range plusBuilds[1:] {
		combined = &constraint.AndExpr{X: combined, Y: e}
	}
	return combined, nil
}

// isIgnoreConstraint reports whether expr requires the conventional "ignore" build tag.
func isIgnoreConstraint(expr constraint.Expr) bool {
	if expr == nil {
		return false
	}
	hasIgnore := false
	walkConstraint(expr, func(tag string) {
		if tag == "ignore" {
			hasIgnore = true
		}
	})
	if !hasIgnore {
		return false
	}
	evalWith := func(ignoreVal bool) bool {
		return expr.Eval(func(tag string) bool {
			if tag == "ignore" {
				return ignoreVal
			}
			return true
		})
	}
	return !evalWith(false) && evalWith(true)
}

func walkConstraint(expr constraint.Expr, fn func(tag string)) {
	switch e := expr.(type) {
	case *constraint.TagExpr:
		fn(e.Tag)
	case *constraint.NotExpr:
		walkConstraint(e.X, fn)
	case *constraint.AndExpr:
		walkConstraint(e.X, fn)
		walkConstraint(e.Y, fn)
	case *constraint.OrExpr:
		walkConstraint(e.X, fn)
		walkConstraint(e.Y, fn)
	}
}

func targetMatchesFile(t Target, fileGOOS, fileGOARCH string, expr constraint.Expr) bool {
	if fileGOOS != "" && t.GOOS != fileGOOS {
		return false
	}
	if fileGOARCH != "" && t.GOARCH != fileGOARCH {
		return false
	}
	if expr == nil {
		return true
	}
	return expr.Eval(func(tag string) bool {
		return evalTagForTarget(t, tag)
	})
}

func evalTagForTarget(t Target, tag string) bool {
	if tag == t.GOOS || tag == t.GOARCH {
		return true
	}
	if tag == "unix" && unixGOOS[t.GOOS] {
		return true
	}
	if tag == "gc" {
		return true
	}
	if strings.HasPrefix(tag, "go1.") {
		return true
	}
	if slices.Contains(t.Tags, tag) {
		return true
	}
	return false
}

type synthState struct {
	goos        string
	goosFixed   bool
	goarch      string
	goarchFixed bool
	tags        map[string]bool
	notTags     map[string]bool
}

func (s synthState) clone() synthState {
	c := synthState{
		goos:        s.goos,
		goosFixed:   s.goosFixed,
		goarch:      s.goarch,
		goarchFixed: s.goarchFixed,
		tags:        make(map[string]bool, len(s.tags)),
		notTags:     make(map[string]bool, len(s.notTags)),
	}
	for k, v := range s.tags {
		c.tags[k] = v
	}
	for k, v := range s.notTags {
		c.notTags[k] = v
	}
	return c
}

func synthesizeTarget(host Target, fileGOOS, fileGOARCH string, expr constraint.Expr) (Target, bool) {
	st := synthState{
		goos:    host.GOOS,
		goarch:  host.GOARCH,
		tags:    map[string]bool{},
		notTags: map[string]bool{},
	}
	for _, tag := range host.Tags {
		st.tags[tag] = true
	}
	if fileGOOS != "" {
		st.goos = fileGOOS
		st.goosFixed = true
	}
	if fileGOARCH != "" {
		st.goarch = fileGOARCH
		st.goarchFixed = true
	}
	if expr != nil {
		var ok bool
		st, ok = satisfyExpr(st, expr)
		if !ok {
			return Target{}, false
		}
	}
	var tags []string
	for tag := range st.tags {
		tags = append(tags, tag)
	}
	slices.Sort(tags)
	cand := Target{GOOS: st.goos, GOARCH: st.goarch, Tags: tags}
	if !targetMatchesFile(cand, fileGOOS, fileGOARCH, expr) {
		return Target{}, false
	}
	return cand, true
}

func satisfyExpr(st synthState, expr constraint.Expr) (synthState, bool) {
	switch e := expr.(type) {
	case *constraint.TagExpr:
		return satisfyTag(st, e.Tag)
	case *constraint.NotExpr:
		if te, ok := e.X.(*constraint.TagExpr); ok {
			return satisfyNotTag(st, te.Tag)
		}
		// De Morgan for compound negations.
		switch inner := e.X.(type) {
		case *constraint.NotExpr:
			return satisfyExpr(st, inner.X)
		case *constraint.AndExpr:
			return satisfyExpr(st, &constraint.OrExpr{
				X: &constraint.NotExpr{X: inner.X},
				Y: &constraint.NotExpr{X: inner.Y},
			})
		case *constraint.OrExpr:
			return satisfyExpr(st, &constraint.AndExpr{
				X: &constraint.NotExpr{X: inner.X},
				Y: &constraint.NotExpr{X: inner.Y},
			})
		}
		return st, true
	case *constraint.AndExpr:
		s1, ok := satisfyExpr(st, e.X)
		if !ok {
			return st, false
		}
		return satisfyExpr(s1, e.Y)
	case *constraint.OrExpr:
		if s1, ok := satisfyExpr(st.clone(), e.X); ok {
			return s1, true
		}
		return satisfyExpr(st.clone(), e.Y)
	}
	return st, false
}

func satisfyTag(st synthState, tag string) (synthState, bool) {
	if tag == "ignore" {
		return st, false
	}
	if knownGOOS[tag] {
		if st.goosFixed && st.goos != tag {
			return st, false
		}
		if st.notTags[tag] {
			return st, false
		}
		st.goos = tag
		st.goosFixed = true
		return st, true
	}
	if knownGOARCH[tag] {
		if st.goarchFixed && st.goarch != tag {
			return st, false
		}
		if st.notTags[tag] {
			return st, false
		}
		st.goarch = tag
		st.goarchFixed = true
		return st, true
	}
	if tag == "unix" {
		if unixGOOS[st.goos] {
			return st, true
		}
		if st.goosFixed {
			return st, false
		}
		st.goos = "linux"
		st.goosFixed = true
		return st, true
	}
	if tag == "gc" || strings.HasPrefix(tag, "go1.") {
		return st, true
	}
	if st.notTags[tag] {
		return st, false
	}
	st.tags[tag] = true
	return st, true
}

func satisfyNotTag(st synthState, tag string) (synthState, bool) {
	if tag == "ignore" {
		return st, true
	}
	st.notTags[tag] = true
	if knownGOOS[tag] {
		if st.goos == tag {
			if st.goosFixed {
				return st, false
			}
			for _, alt := range []string{"linux", "darwin", "windows"} {
				if alt != tag && !st.notTags[alt] {
					st.goos = alt
					return st, true
				}
			}
			return st, false
		}
		return st, true
	}
	if knownGOARCH[tag] {
		if st.goarch == tag {
			if st.goarchFixed {
				return st, false
			}
			for _, alt := range []string{"amd64", "arm64"} {
				if alt != tag && !st.notTags[alt] {
					st.goarch = alt
					return st, true
				}
			}
			return st, false
		}
		return st, true
	}
	if tag == "unix" {
		if unixGOOS[st.goos] {
			if st.goosFixed {
				return st, false
			}
			st.goos = "windows"
			return st, true
		}
		return st, true
	}
	delete(st.tags, tag)
	return st, true
}

// analyzeIgnoreFile checks a //go:build ignore file for SAFE001 unsafe constructs.
// It first attempts a full type-checked load with -tags=ignore; if the file is unbuildable
// in isolation, it falls back to AST inspection so unsafe code in ignore files is never missed.
func analyzeIgnoreFile(workDir, ignoreFile string) []Diagnostic {
	cfg := &packages.Config{
		Mode:       packages.LoadAllSyntax,
		Dir:        filepath.Dir(ignoreFile),
		BuildFlags: []string{"-tags=ignore"},
	}
	pkgs, err := packages.Load(cfg, ignoreFile)
	if err == nil && len(pkgs) > 0 && len(pkgs[0].Errors) == 0 {
		graph, err := checker.Analyze([]*analysis.Analyzer{annot.Analyzer, unsafeban.Analyzer}, pkgs, nil)
		if err == nil {
			var out []Diagnostic
			for _, act := range graph.Roots {
				if act.Err != nil {
					continue
				}
				for _, d := range act.Diagnostics {
					pos := act.Package.Fset.Position(d.Pos)
					out = append(out, Diagnostic{
						PkgPath:  act.Package.PkgPath,
						Analyzer: act.Analyzer.Name,
						Filename: pos.Filename,
						Line:     pos.Line,
						Column:   pos.Column,
						Message:  d.Message,
					})
				}
			}
			return out
		}
	}
	return scanIgnoreFileAST(ignoreFile)
}

var astUnsafeMembers = map[string]bool{
	"Pointer": true, "Add": true, "Slice": true, "SliceData": true, "String": true, "StringData": true,
}

var astReflectFuncs = map[string]bool{
	"NewAt": true, "Copy": true, "Swapper": true, "SliceAt": true, "SliceHeader": true, "StringHeader": true,
}

var astRawSyscalls = map[string]bool{
	"Syscall": true, "Syscall6": true, "Syscall9": true, "Syscall12": true,
	"Syscall15": true, "Syscall18": true, "SyscallN": true,
	"RawSyscall": true, "RawSyscall6": true,
	"SyscallNoError": true, "RawSyscallNoError": true,
}

// scanIgnoreFileAST inspects an unbuildable //go:build ignore file for SAFE001 constructs.
func scanIgnoreFileAST(filePath string) []Diagnostic {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filePath, nil, parser.ParseComments)
	if err != nil {
		return nil
	}
	pkgPath := file.Name.Name
	hatchedLines := collectSAFE001HatchLines(fset, file)

	unsafeAliases := map[string]bool{}
	reflectAliases := map[string]bool{}
	syscallAliases := map[string]bool{}
	var dotUnsafe, dotReflect, dotSyscall bool

	var out []Diagnostic
	emit := func(pos token.Pos, msg string) {
		p := fset.Position(pos)
		if hatchedLines[p.Line] {
			return
		}
		out = append(out, Diagnostic{
			PkgPath:  pkgPath,
			Analyzer: unsafeban.Analyzer.Name,
			Filename: p.Filename,
			Line:     p.Line,
			Column:   p.Column,
			Message:  unsafeban.Category + ": " + msg,
		})
	}

	for _, imp := range file.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		alias := filepath.Base(path)
		if imp.Name != nil {
			alias = imp.Name.Name
		}
		switch {
		case path == "C":
			emit(imp.Pos(), `cgo (import "C") bypasses Go's memory safety; wrap it in //gosree:unsafe <reason>`)
		case path == "unsafe":
			if alias == "." {
				dotUnsafe = true
			} else if alias != "_" {
				unsafeAliases[alias] = true
			}
		case path == "reflect":
			if alias == "." {
				dotReflect = true
			} else if alias != "_" {
				reflectAliases[alias] = true
			}
		case path == "syscall" || strings.HasPrefix(path, "golang.org/x/sys/"):
			if alias == "." {
				dotSyscall = true
			} else if alias != "_" {
				syscallAliases[alias] = true
			}
		}
	}

	for _, cg := range file.Comments {
		for _, c := range cg.List {
			if strings.HasPrefix(c.Text, "//go:linkname") {
				emit(c.Pos(), "//go:linkname reaches unexported symbols and bypasses type safety")
			} else if strings.HasPrefix(c.Text, "//go:noescape") {
				emit(c.Pos(), "//go:noescape disables escape analysis and bypasses Go's memory safety")
			}
		}
	}

	ast.Inspect(file, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncDecl:
			if x.Body == nil {
				emit(x.Pos(), "function "+x.Name.Name+" has no Go body: it is implemented in assembly or linked in, which bypasses Go's memory safety")
			}
		case *ast.SelectorExpr:
			id, ok := x.X.(*ast.Ident)
			if !ok {
				return true
			}
			switch {
			case unsafeAliases[id.Name] && astUnsafeMembers[x.Sel.Name]:
				emit(x.Sel.Pos(), "unsafe."+x.Sel.Name+" bypasses Go's memory safety; wrap it in //gosree:unsafe <reason>")
			case reflectAliases[id.Name] && astReflectFuncs[x.Sel.Name]:
				emit(x.Pos(), "reflect."+x.Sel.Name+" writes or exposes memory through reflection")
			case syscallAliases[id.Name] && astRawSyscalls[x.Sel.Name]:
				emit(x.Pos(), id.Name+"."+x.Sel.Name+" invokes a raw syscall and bypasses Go's memory safety; wrap it in //gosree:unsafe <reason>")
			}
		case *ast.Ident:
			if dotUnsafe && astUnsafeMembers[x.Name] {
				emit(x.Pos(), "unsafe."+x.Name+" bypasses Go's memory safety; wrap it in //gosree:unsafe <reason>")
			} else if dotReflect && astReflectFuncs[x.Name] {
				emit(x.Pos(), "reflect."+x.Name+" writes or exposes memory through reflection")
			} else if dotSyscall && astRawSyscalls[x.Name] {
				emit(x.Pos(), "syscall."+x.Name+" invokes a raw syscall and bypasses Go's memory safety; wrap it in //gosree:unsafe <reason>")
			}
		}
		return true
	})
	return out
}

func collectSAFE001HatchLines(fset *token.FileSet, file *ast.File) map[int]bool {
	lines := map[int]bool{}
	for _, cg := range file.Comments {
		for _, c := range cg.List {
			text := strings.TrimSpace(c.Text)
			if !strings.HasPrefix(text, "//gosree:unsafe") && !strings.HasPrefix(text, "/*gosree:unsafe") {
				continue
			}
			// Only unscoped //gosree:unsafe or explicit SAFE001 hatch mutes SAFE001.
			body := strings.TrimPrefix(strings.TrimPrefix(text, "//gosree:"), "/*gosree:")
			if strings.HasPrefix(body, "unsafe(") {
				closeIdx := strings.IndexByte(body, ')')
				if closeIdx < 0 || !strings.Contains(body[len("unsafe("):closeIdx], unsafeban.Category) {
					continue
				}
			}
			line := fset.PositionFor(c.Pos(), false).Line
			lines[line] = true
			lines[line+1] = true
		}
	}
	return lines
}

var knownGOOS = map[string]bool{
	"aix": true, "android": true, "darwin": true, "dragonfly": true,
	"freebsd": true, "hurd": true, "illumos": true, "ios": true,
	"js": true, "linux": true, "netbsd": true, "openbsd": true,
	"plan9": true, "solaris": true, "wasip1": true, "windows": true, "zos": true,
}

var unixGOOS = map[string]bool{
	"aix": true, "android": true, "darwin": true, "dragonfly": true,
	"freebsd": true, "hurd": true, "illumos": true, "ios": true,
	"linux": true, "netbsd": true, "openbsd": true, "solaris": true,
}

var knownGOARCH = map[string]bool{
	"386": true, "amd64": true, "arm": true, "arm64": true,
	"loong64": true, "mips": true, "mips64": true, "mips64le": true,
	"mipsle": true, "ppc64": true, "ppc64le": true, "riscv64": true,
	"s390x": true, "sparc64": true, "wasm": true,
}
