package errcheck

import (
	"context"
	"fmt"
	"go/types"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/internal/gusseterr"
	"github.com/bharathvbcr/gosree/internal/scope"
)

func loadErrcheckTempModule(t *testing.T, files map[string]string, patterns ...string) []*packages.Package {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/errtest\n\ngo 1.25\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for rel, content := range files {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &packages.Config{
		Mode: packages.LoadAllSyntax | packages.NeedModule,
		Dir:  dir,
	}
	pkgs, err := packages.Load(cfg, patterns...)
	if err != nil {
		t.Fatalf("packages.Load: %v", err)
	}
	if packages.PrintErrors(pkgs) > 0 {
		t.Fatalf("package load errors")
	}
	return pkgs
}

func collectErrFacts(act *checker.Action) map[string]FuncFact {
	out := map[string]FuncFact{}
	for _, f := range act.AllObjectFacts() {
		if f.Object == nil || f.Object.Pkg() != act.Package.Types {
			continue
		}
		if ff, ok := f.Fact.(*FuncFact); ok {
			out[f.Object.Name()] = *ff
		}
	}
	return out
}

func collectErrDiags(act *checker.Action) []string {
	var out []string
	for _, d := range act.Diagnostics {
		posn := act.Package.Fset.Position(d.Pos)
		out = append(out, fmt.Sprintf("%s:%d:%s:%s", filepath.Base(posn.Filename), posn.Line, d.Category, d.Message))
	}
	sort.Strings(out)
	return out
}

func TestSummaryOnlyExportsIdenticalFactsAndSkipsDiagnostics(t *testing.T) {
	files := map[string]string{
		"dep/dep.go": `package dep

import "errors"

type MyErr struct{ Msg string }

func (e *MyErr) Error() string { return e.Msg }

func helperNonNil() *MyErr { return &MyErr{Msg: "boom"} }

func helperMayNil(flag bool) *MyErr {
	if flag {
		return nil
	}
	return &MyErr{Msg: "boom"}
}

func AlwaysNonNil() *MyErr {
	return helperNonNil()
}

func MaybeNil(flag bool) *MyErr {
	return helperMayNil(flag)
}

func helperBoxedNil(flag bool) any {
	var e *MyErr
	if !flag {
		e = &MyErr{Msg: "ok"}
	}
	return e
}

func ExportedBoxedNil(flag bool) any {
	return helperBoxedNil(flag)
}

func fail() error { return errors.New("fail") }

func UnrelatedBuggyDepFunc() {
	fail() // ERR001 in full mode, skipped in summary-only mode
}
`,
		"root/root.go": `package root

import "example.com/errtest/dep"

func UseNonNil() error {
	return dep.AlwaysNonNil() // clean: FuncFact says MayReturnNilConcrete=false
}

func UseMaybeNil(b bool) error {
	return dep.MaybeNil(b) // ERR004: FuncFact says MayReturnNilConcrete=true
}

func UseBoxed(b bool) error {
	v := dep.ExportedBoxedNil(b)
	e, ok := v.(error)
	if ok {
		return e // ERR004: FuncFact says MayReturnBoxedNilConcrete=true
	}
	return nil
}
`,
	}

	// Run 1: Full mode.
	pkgsFull := loadErrcheckTempModule(t, files, "./root")
	gFull, err := checker.Analyze([]*analysis.Analyzer{annot.Analyzer, Analyzer}, pkgsFull, nil)
	if err != nil {
		t.Fatalf("full checker.Analyze: %v", err)
	}
	var fullDepAct, fullRootAct *checker.Action
	for act := range gFull.All() {
		if act.Analyzer != Analyzer {
			continue
		}
		switch act.Package.PkgPath {
		case "example.com/errtest/dep":
			fullDepAct = act
		case "example.com/errtest/root":
			fullRootAct = act
		}
	}
	if fullDepAct == nil || fullRootAct == nil {
		t.Fatalf("missing actions in full run")
	}
	if len(collectErrDiags(fullDepAct)) == 0 {
		t.Fatalf("expected diagnostics on dep in full mode")
	}
	fullDepFacts := collectErrFacts(fullDepAct)
	fullRootDiags := collectErrDiags(fullRootAct)

	// Run 2: Summary-only mode on dep.
	pkgsScoped := loadErrcheckTempModule(t, files, "./root")
	var rootPkg *types.Package
	for _, p := range pkgsScoped {
		if p.PkgPath == "example.com/errtest/root" {
			rootPkg = p.Types
		}
	}
	defer scope.SetTargetPackages([]*types.Package{rootPkg})()

	gScoped, err := checker.Analyze([]*analysis.Analyzer{annot.Analyzer, Analyzer}, pkgsScoped, nil)
	if err != nil {
		t.Fatalf("scoped checker.Analyze: %v", err)
	}
	var scopedDepAct, scopedRootAct *checker.Action
	for act := range gScoped.All() {
		if act.Analyzer != Analyzer {
			continue
		}
		switch act.Package.PkgPath {
		case "example.com/errtest/dep":
			scopedDepAct = act
		case "example.com/errtest/root":
			scopedRootAct = act
		}
	}
	if scopedDepAct == nil || scopedRootAct == nil {
		t.Fatalf("missing actions in scoped run")
	}

	if got := collectErrDiags(scopedDepAct); len(got) != 0 {
		t.Fatalf("expected 0 diagnostics on dep in summary-only mode, got:\n%s", strings.Join(got, "\n"))
	}
	scopedDepFacts := collectErrFacts(scopedDepAct)
	if !reflect.DeepEqual(fullDepFacts, scopedDepFacts) {
		t.Fatalf("FuncFact mismatch:\nfull:   %#v\nscoped: %#v", fullDepFacts, scopedDepFacts)
	}
	scopedRootDiags := collectErrDiags(scopedRootAct)
	if !reflect.DeepEqual(fullRootDiags, scopedRootDiags) {
		t.Fatalf("root diagnostics mismatch:\nfull:\n%s\nscoped:\n%s",
			strings.Join(fullRootDiags, "\n"), strings.Join(scopedRootDiags, "\n"))
	}
}

func TestSummaryOnlySkipsSolveWhenNoConcreteErrPtrRoots(t *testing.T) {
	files := map[string]string{
		"nobugs/nobugs.go": `package nobugs

import "errors"

func ExportedErr() error {
	return errors.New("x")
}

func ExportedPlain(x int) int {
	ExportedErr() // would be ERR001 in full mode
	return x + 1
}
`,
	}

	pkgs := loadErrcheckTempModule(t, files, "./nobugs")
	defer scope.SetSummaryOnlyAll()()

	solveCalls := 0
	withSolver(func(ctx context.Context, ir []gusseterr.FuncIR) (gusseterr.PackageResult, error) {
		solveCalls++
		return gusseterr.Solve(ctx, ir)
	}, gusseterr.NativeActive(), func() {
		g, err := checker.Analyze([]*analysis.Analyzer{annot.Analyzer, Analyzer}, pkgs, nil)
		if err != nil {
			t.Fatalf("checker.Analyze: %v", err)
		}
		for _, root := range g.Roots {
			if root.Analyzer == Analyzer {
				if len(root.Diagnostics) != 0 {
					t.Fatalf("expected 0 diagnostics in summary-only mode, got %d", len(root.Diagnostics))
				}
				sum, ok := root.Result.(*Summary)
				if !ok || sum.FunctionsAnalyzed != 0 {
					t.Fatalf("expected FunctionsAnalyzed=0 when no concrete err ptr roots exist, got %#v", sum)
				}
			}
		}
	})
	if solveCalls != 0 {
		t.Fatalf("expected 0 solver invocations in summary-only mode with no concrete err ptr roots, got %d", solveCalls)
	}
}
