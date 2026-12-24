package pipeline_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/bharathvbcr/gosree/internal/pipeline"
)

var forbiddenLocalHelpers = map[string]string{
	"unparenExpr":    "use standard ast.Unparen",
	"indexIn":        "use ssautil.IndexIn",
	"dominates":      "use ssautil.Dominates",
	"reachableAfter": "use ssautil.ReachableAfter",
}

func findRepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not locate repository root containing go.mod")
		}
		dir = parent
	}
}

// canonicalAnalyzerKeys parses internal/pipeline/pipeline.go to extract the
// canonical set of analyzer references (as "<importPath>.<ident>") returned by
// pipeline.Analyzers().
func canonicalAnalyzerKeys(t *testing.T, repoRoot string) map[string]bool {
	t.Helper()
	fset := token.NewFileSet()
	path := filepath.Join(repoRoot, "internal", "pipeline", "pipeline.go")
	f, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parsing %s: %v", path, err)
	}
	imports := fileImportPaths(f)
	keys := map[string]bool{}
	for _, decl := range f.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Recv != nil || fd.Name.Name != "Analyzers" || fd.Body == nil {
			continue
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			cl, ok := n.(*ast.CompositeLit)
			if !ok || !isAnalyzerSliceType(cl.Type) {
				return true
			}
			for _, elt := range cl.Elts {
				if key, ok := analyzerEltKey(elt, imports); ok {
					keys[key] = true
				}
			}
			return false
		})
	}
	if len(keys) != len(pipeline.Analyzers()) {
		t.Fatalf("parsed %d canonical analyzers from pipeline.go, want %d", len(keys), len(pipeline.Analyzers()))
	}
	return keys
}

func fileImportPaths(f *ast.File) map[string]string {
	m := make(map[string]string, len(f.Imports))
	for _, imp := range f.Imports {
		pkgPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		var local string
		if imp.Name != nil {
			local = imp.Name.Name
		} else {
			if i := strings.LastIndex(pkgPath, "/"); i >= 0 {
				local = pkgPath[i+1:]
			} else {
				local = pkgPath
			}
		}
		m[local] = pkgPath
	}
	return m
}

func isAnalyzerSliceType(expr ast.Expr) bool {
	arr, ok := expr.(*ast.ArrayType)
	if !ok || arr.Len != nil {
		return false
	}
	star, ok := arr.Elt.(*ast.StarExpr)
	if !ok {
		return false
	}
	sel, ok := star.X.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == "analysis" && sel.Sel.Name == "Analyzer"
}

func analyzerEltKey(elt ast.Expr, imports map[string]string) (string, bool) {
	sel, ok := ast.Unparen(elt).(*ast.SelectorExpr)
	if !ok {
		return "", false
	}
	id, ok := ast.Unparen(sel.X).(*ast.Ident)
	if !ok {
		return "", false
	}
	pkgPath, ok := imports[id.Name]
	if !ok {
		return "", false
	}
	return pkgPath + "." + sel.Sel.Name, true
}

func checkSourceFile(relPath string, fset *token.FileSet, f *ast.File, canonicalAnalyzers map[string]bool) []string {
	slashPath := filepath.ToSlash(relPath)
	inSSAUtil := strings.HasPrefix(slashPath, "internal/ssautil/")
	inPipeline := strings.HasPrefix(slashPath, "internal/pipeline/")

	var violations []string

	// 1. Disallow local package-level helper duplicates outside internal/ssautil.
	if !inSSAUtil {
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Recv != nil {
				continue
			}
			if hint, forbidden := forbiddenLocalHelpers[fd.Name.Name]; forbidden {
				pos := fset.Position(fd.Pos())
				violations = append(violations, fmt.Sprintf("%s:%d: local helper func %s is forbidden (%s)", slashPath, pos.Line, fd.Name.Name, hint))
			}
		}
	}

	// 2. Disallow duplicate full analyzer slices outside internal/pipeline.
	if !inPipeline && len(canonicalAnalyzers) > 0 {
		imports := fileImportPaths(f)
		ast.Inspect(f, func(n ast.Node) bool {
			cl, ok := n.(*ast.CompositeLit)
			if !ok || !isAnalyzerSliceType(cl.Type) {
				return true
			}
			matched := map[string]bool{}
			for _, elt := range cl.Elts {
				if key, ok := analyzerEltKey(elt, imports); ok && canonicalAnalyzers[key] {
					matched[key] = true
				}
			}
			if len(matched) == len(canonicalAnalyzers) {
				pos := fset.Position(cl.Pos())
				violations = append(violations, fmt.Sprintf("%s:%d: duplicate canonical []*analysis.Analyzer slice is forbidden (use pipeline.Analyzers())", slashPath, pos.Line))
			}
			return true
		})
	}

	return violations
}

func TestNoDuplicatedHelpers(t *testing.T) {
	repoRoot := findRepoRoot(t)
	canonical := canonicalAnalyzerKeys(t, repoRoot)

	skipDirs := map[string]bool{
		".git":        true,
		"testdata":    true,
		"third_party": true,
		"vendor":      true,
	}

	var allViolations []string
	var filesChecked int

	err := filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if skipDirs[name] || (strings.HasPrefix(name, ".") && path != repoRoot) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		rel, err := filepath.Rel(repoRoot, path)
		if err != nil {
			return err
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return fmt.Errorf("parse %s: %w", rel, err)
		}
		filesChecked++
		allViolations = append(allViolations, checkSourceFile(rel, fset, f, canonical)...)
		return nil
	})
	if err != nil {
		t.Fatalf("walking repository: %v", err)
	}
	if filesChecked == 0 {
		t.Fatal("guard checked zero Go files")
	}
	for _, v := range allViolations {
		t.Error(v)
	}
}

func TestGuardCatchesReintroducedDuplicates(t *testing.T) {
	repoRoot := findRepoRoot(t)
	canonical := canonicalAnalyzerKeys(t, repoRoot)

	cases := []struct {
		name     string
		relPath  string
		src      string
		wantFail bool
	}{
		{
			name:     "local unparenExpr",
			relPath:  "passes/errcheck/foo.go",
			src:      `package errcheck; func unparenExpr(x int) int { return x }`,
			wantFail: true,
		},
		{
			name:     "local indexIn",
			relPath:  "passes/syncproto/foo.go",
			src:      `package syncproto; func indexIn() int { return -1 }`,
			wantFail: true,
		},
		{
			name:     "local dominates",
			relPath:  "passes/ownership/foo.go",
			src:      `package ownership; func dominates() bool { return false }`,
			wantFail: true,
		},
		{
			name:     "local reachableAfter",
			relPath:  "passes/syncproto/foo.go",
			src:      `package syncproto; func reachableAfter() {}`,
			wantFail: true,
		},
		{
			name:     "method dominates on receiver is allowed",
			relPath:  "passes/ownership/graph.go",
			src:      `package ownership; type graph struct{}; func (g *graph) dominates() bool { return false }`,
			wantFail: false,
		},
		{
			name:    "duplicate canonical analyzer slice outside internal/pipeline",
			relPath: "tests/stress/harness_test.go",
			src: `package stress_test
import (
	"golang.org/x/tools/go/analysis"
	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/internal/annot/stale"
	"github.com/bharathvbcr/gosree/passes/borrow"
	"github.com/bharathvbcr/gosree/passes/errcheck"
	"github.com/bharathvbcr/gosree/passes/ownership"
	"github.com/bharathvbcr/gosree/passes/syncproto"
	"github.com/bharathvbcr/gosree/passes/unsafeban"
	gussetanalyzers "github.com/bharathvbcr/gusset/tools/gussetvet/analyzers"
)
func cliAnalyzers() []*analysis.Analyzer {
	return []*analysis.Analyzer{annot.Analyzer, unsafeban.Analyzer, ownership.Analyzer, borrow.Analyzer, errcheck.Analyzer, syncproto.Analyzer, stale.Analyzer, gussetanalyzers.R4Analyzer, gussetanalyzers.R5Analyzer, gussetanalyzers.R6Analyzer}
}`,
			wantFail: true,
		},
		{
			name:    "partial analyzer slice is allowed",
			relPath: "cmd/gosree-corpus/main.go",
			src: `package main
import (
	"golang.org/x/tools/go/analysis"
	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/passes/ownership"
)
func subset() []*analysis.Analyzer {
	return []*analysis.Analyzer{annot.Analyzer, ownership.Analyzer}
}`,
			wantFail: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, tc.relPath, tc.src, 0)
			if err != nil {
				t.Fatalf("ParseFile: %v", err)
			}
			got := checkSourceFile(tc.relPath, fset, f, canonical)
			if tc.wantFail && len(got) == 0 {
				t.Errorf("expected guard violation for %s, got none", tc.name)
			}
			if !tc.wantFail && len(got) > 0 {
				t.Errorf("unexpected guard violation(s) for %s: %v", tc.name, got)
			}
		})
	}
}
