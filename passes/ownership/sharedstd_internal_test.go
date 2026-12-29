package ownership

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd"
)

// limits are the variables of this package that tests change. What the analyzer says of the standard
// library may depend on them, so sharedstd is told their values.
var limits = map[string]*int{
	"globalWalkBudget":   &globalWalkBudget,
	"handlerStepLimit":   &handlerStepLimit,
	"rootSolveBudget":    &rootSolveBudget,
	"rootWalkBudget":     &rootWalkBudget,
	"sharedPartBudget":   &sharedPartBudget,
	"summaryIterBudget":  &summaryIterBudget,
	"useAfterStepBudget": &useAfterStepBudget,
}

func limitValues() string {
	now := map[string]int{}
	for name, p := range limits {
		now[name] = *p
	}
	return fmt.Sprint(now)
}

func init() {
	usual := limitValues()
	sharedstd.SetState(func() (string, bool) {
		observeBudgetsMu.RLock()
		watched := observeBudgets != nil || observeRelease != nil || observeWalk != nil
		observeBudgetsMu.RUnlock()
		now := limitValues()
		if now == usual {
			now = ""
		}
		return now, !watched
	})
}

// TestChangedLimitsAreKnown: a test that changes a package variable missing from limits would read,
// or leave behind, results made under another value. The observers are the exception: while one is
// set nothing is shared, but for observeState, which is set for all tests and changes nothing.
func TestChangedLimitsAreKnown(t *testing.T) {
	known := map[string]bool{"observeBudgets": true, "observeRelease": true, "observeWalk": true, "observeState": true}
	for name := range limits {
		known[name] = true
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	vars := map[string]bool{}
	var tests []*ast.File
	for _, name := range files {
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(name, "_test.go") {
			if f.Name.Name == "ownership" {
				tests = append(tests, f)
			}
			continue
		}
		for _, d := range f.Decls {
			if d, ok := d.(*ast.GenDecl); ok && d.Tok == token.VAR {
				for _, s := range d.Specs {
					for _, id := range s.(*ast.ValueSpec).Names {
						vars[id.Name] = true
					}
				}
			}
		}
	}
	changed := func(e ast.Expr) {
		for {
			switch x := e.(type) {
			case *ast.IndexExpr:
				e = x.X
				continue
			case *ast.SelectorExpr:
				e = x.X
				continue
			case *ast.ParenExpr:
				e = x.X
				continue
			case *ast.Ident:
				// The parser resolves names declared in the same file, locals among them.
				if x.Obj == nil && vars[x.Name] && !known[x.Name] {
					t.Errorf("%s: %s is changed here and is not in limits", fset.Position(x.Pos()), x.Name)
				}
			}
			return
		}
	}
	for _, f := range tests {
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.AssignStmt:
				if n.Tok != token.DEFINE {
					for _, e := range n.Lhs {
						changed(e)
					}
				}
			case *ast.IncDecStmt:
				changed(n.X)
			case *ast.UnaryExpr:
				if n.Op == token.AND {
					changed(n.X)
				}
			}
			return true
		})
	}
}
