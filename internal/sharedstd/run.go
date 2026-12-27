package sharedstd

import (
	"fmt"
	"go/types"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"
	"golang.org/x/tools/go/packages"
)

// Testing is analysistest.Testing.
type Testing = analysistest.Testing

// A Result is an analysistest.Result.
type Result struct {
	Action      *Action
	Facts       map[types.Object][]analysis.Fact // of this package; its package facts are under nil
	Pass        *analysis.Pass
	Diagnostics []analysis.Diagnostic
	Result      any
	Err         error
}

// Run is analysistest.Run on top of Load and Analyze.
func Run(t Testing, dir string, a *analysis.Analyzer, patterns ...string) []*Result {
	if t, ok := t.(testing.TB); ok {
		t.Helper()
		if _, err := exec.LookPath("go"); err != nil {
			t.Skip("no go command")
		}
	}
	pkgs, err := loadTree(dir, patterns)
	if err != nil {
		t.Errorf("loading %s: %v", patterns, err)
		return nil
	}
	if t, ok := t.(testing.TB); ok && !a.RunDespiteErrors {
		packages.Visit(pkgs, nil, func(pkg *packages.Package) {
			for _, err := range pkg.Errors {
				t.Log(err)
			}
		})
	}
	g, err := Analyze([]*analysis.Analyzer{a}, pkgs, nil)
	if err != nil {
		t.Errorf("Analyze: %v", err)
		return nil
	}
	var results []*Result
	for _, act := range g.Roots {
		if act.Err != nil {
			t.Errorf("error analyzing %s: %v", act, act.Err)
		} else {
			check(t, dir, act)
		}
		facts := map[types.Object][]analysis.Fact{}
		for k, f := range act.own {
			facts[k.obj] = append(facts[k.obj], f)
		}
		results = append(results, &Result{
			Action: act, Facts: facts, Pass: act.pass, Diagnostics: act.Diagnostics, Result: act.Result, Err: act.Err,
		})
	}
	return results
}

// loadTree loads packages of dir, a GOPATH or, if it has a go.mod, a module.
func loadTree(dir string, patterns []string) ([]*packages.Package, error) {
	env := []string{"GOPATH=" + dir, "GO111MODULE=off", "GOWORK=off"}
	if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
		work := filepath.Join(dir, "go.work")
		if _, err := os.Stat(work); err != nil {
			work = "off"
		}
		env = []string{"GO111MODULE=on", "GOPROXY=off", "GOWORK=" + work}
	}
	pkgs, err := Load(&packages.Config{
		Mode:  needAll | packages.NeedModule,
		Dir:   dir,
		Tests: true,
		Env:   append(os.Environ(), env...),
	}, patterns...)
	if err != nil {
		return nil, err
	}
	for _, p := range pkgs {
		if p.Name == "" {
			return nil, fmt.Errorf("failed to load %q: Errors=%v", p.PkgPath, p.Errors)
		}
	}
	if len(pkgs) == 0 {
		return nil, fmt.Errorf("no packages matched %s", patterns)
	}
	return pkgs, nil
}
