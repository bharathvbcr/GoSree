package stale_test

import (
	"go/ast"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/internal/annot/stale"
)

// TestStaleOwnershipSupp runs the stale analyzer over the ownership pass's supp fixture, which
// declares eight //gosree:unsafe scopes: six mute an ownership finding, rawPointer's mutes a SAFE001
// (unsafeban), and cleanTransferInScope's mutes nothing. Exactly that one is stale. The fixture's // want
// lines are for the ownership pass, so it is loaded directly instead of through analysistest.
func TestStaleOwnershipSupp(t *testing.T) {
	gopath, err := filepath.Abs(filepath.Join("..", "..", "..", "passes", "ownership", "testdata"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := &packages.Config{
		Mode: packages.NeedName |
			packages.NeedFiles |
			packages.NeedCompiledGoFiles |
			packages.NeedImports |
			packages.NeedDeps |
			packages.NeedTypes |
			packages.NeedSyntax |
			packages.NeedTypesInfo |
			packages.NeedTypesSizes,
		Dir: filepath.Join(gopath, "src", "supp"),
		Env: append(os.Environ(), "GOPATH="+gopath, "GO111MODULE=off", "GOPROXY=off", "GOWORK=off"),
	}
	pkgs, err := packages.Load(cfg, "supp")
	if err != nil {
		t.Fatal(err)
	}
	if packages.PrintErrors(pkgs) > 0 {
		t.Fatal("supp fixture did not load")
	}
	graph, err := checker.Analyze([]*analysis.Analyzer{stale.Analyzer}, pkgs, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(graph.Roots) != 1 || graph.Roots[0].Err != nil {
		t.Fatalf("stale analysis failed: %v", graph.Roots)
	}
	hatches := graph.Roots[0].Result.([]annot.Hatch)
	if len(hatches) != 1 {
		t.Fatalf("stale hatches in supp: got %d, want 1 (cleanTransferInScope)", len(hatches))
	}
	if got := pkgs[0].Fset.Position(hatches[0].Pos); !containsFunc(pkgs[0], got.Line, "cleanTransferInScope") {
		t.Errorf("stale hatch at %s, want the one in cleanTransferInScope", got)
	}
}

// containsFunc reports whether line lies inside the function name declared in pkg.
func containsFunc(pkg *packages.Package, line int, name string) bool {
	for _, f := range pkg.Syntax {
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == name {
				start, end := pkg.Fset.Position(fn.Pos()).Line, pkg.Fset.Position(fn.End()).Line
				if line >= start && line <= end {
					return true
				}
			}
		}
	}
	return false
}

// TestStale checks that a hatch is stale only when no pass muted a finding through it: hatches that
// mute an unsafeban, ownership, borrow-conflict or borrow-storage finding are not stale.
func TestStale(t *testing.T) {
	results := analysistest.Run(t, analysistest.TestData(), stale.Analyzer, "st")
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	got := results[0].Result.([]annot.Hatch)
	if len(got) != 2 {
		t.Fatalf("stale hatches: got %d, want 2 (plain, partialStale SAFE003)", len(got))
	}
	if got[0].Rule != "" {
		t.Errorf("first stale hatch Rule = %q, want empty (whole hatch in plain)", got[0].Rule)
	}
	if got[1].Rule != "SAFE003" {
		t.Errorf("second stale hatch Rule = %q, want SAFE003 (partialStale)", got[1].Rule)
	}
}

// TestStaleHatchOnAnExportedVariable: a //gosree:unsafe(SAFE006) at a variable that other packages can
// write accepts their writes, which its own package does not see. It is stale only where none of them
// can.
func TestStaleHatchOnAnExportedVariable(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{"seam/seam.go": `package seam

//gosree:unsafe(SAFE006) a seam for tests
var Exported = 1

type T struct{ N int }

//gosree:unsafe(SAFE006) a seam for tests
var returned = &T{}

func Returned() *T { return returned }

//gosree:unsafe(SAFE006) out of reach // want "SAFE007: stale escape hatch"
var hidden = 1

func Read() int { return hidden }
`})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, stale.Analyzer, "seam")
}
