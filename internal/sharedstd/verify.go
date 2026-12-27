package sharedstd

import (
	"fmt"
	"go/types"
	"os"
	"slices"
	"strings"
	"sync"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"
)

var (
	verifying = os.Getenv("GOSREE_SHAREDSTD_VERIFY") != ""
	ordinary  sync.Map // the first package Load returned -> what packages.Load returned there
)

func remember(pkgs []*packages.Package, cfg *packages.Config, patterns []string) {
	want, err := packages.Load(cfg, patterns...)
	if err != nil {
		panic(fmt.Sprintf("sharedstd: Load succeeds where packages.Load does not: %v", err))
	}
	if len(pkgs) > 0 {
		ordinary.Store(pkgs[0], want)
	}
}

// verify panics unless checker.Analyze over packages from packages.Load gives what g holds.
func verify(analyzers []*analysis.Analyzer, pkgs []*packages.Package, g *Graph) {
	want := pkgs
	if len(pkgs) > 0 {
		if v, ok := ordinary.LoadAndDelete(pkgs[0]); ok { // it is big, and a second analysis can do without
			want = v.([]*packages.Package)
		}
	}
	same, err := compare(analyzers, want, g)
	if err != nil {
		panic(err)
	}
	fmt.Fprintf(os.Stderr, "sharedstd: %v: %s\n", pkgs, same)
}

// compare analyses want with package checker, and returns an error that lists the differences if g
// does not hold the same diagnostics, facts and errors. It says what it compared otherwise.
func compare(analyzers []*analysis.Analyzer, want []*packages.Package, g *Graph) (same string, err error) {
	ref, err := checker.Analyze(analyzers, want, nil)
	if err != nil {
		return "", err
	}
	count := map[string]int{}
	diagnostics, facts := 0, 0
	for _, a := range g.Roots {
		for _, line := range describe(a.String(), a.Package, a.Err, a.Diagnostics, a.AllObjectFacts(), a.AllPackageFacts()) {
			count[line]++
		}
		diagnostics += len(a.Diagnostics)
		facts += len(a.AllObjectFacts())
	}
	for _, a := range ref.Roots {
		for _, line := range describe(a.String(), a.Package, a.Err, a.Diagnostics, a.AllObjectFacts(), a.AllPackageFacts()) {
			count[line]--
		}
	}
	var diff []string
	for line, n := range count {
		if n != 0 {
			diff = append(diff, fmt.Sprintf("%+d %s", n, line))
		}
	}
	if diff != nil {
		slices.Sort(diff)
		return "", fmt.Errorf("sharedstd differs from package checker in %d lines (+ only here, - only there):\n%s",
			len(diff), strings.Join(diff[:min(len(diff), 40)], "\n"))
	}
	return fmt.Sprintf("%d diagnostics and %d facts are the same", diagnostics, facts), nil
}

func describe(name string, p *packages.Package, err error, ds []analysis.Diagnostic, objs []analysis.ObjectFact, pkgs []analysis.PackageFact) []string {
	out := []string{fmt.Sprintf("%s: error %v, package errors %v", name, err, p.Errors)}
	for _, d := range ds {
		line := fmt.Sprintf("%s: diagnostic %v-%v [%s %s] %s", name, p.Fset.Position(d.Pos), p.Fset.Position(d.End), d.Category, d.URL, d.Message)
		for _, r := range d.Related {
			line += fmt.Sprintf("; %v %s", p.Fset.Position(r.Pos), r.Message)
		}
		out = append(out, line)
	}
	coded := func(f analysis.Fact) string {
		enc, err := encode(f)
		if err != nil {
			return err.Error()
		}
		return fmt.Sprintf("%T %x", f, enc)
	}
	for _, f := range objs {
		out = append(out, fmt.Sprintf("%s: fact of %s at %v: %s", name, types.ObjectString(f.Object, nil), p.Fset.Position(f.Object.Pos()), coded(f.Fact)))
	}
	for _, f := range pkgs {
		out = append(out, fmt.Sprintf("%s: fact of package %s: %s", name, f.Package.Path(), coded(f.Fact)))
	}
	return out
}
