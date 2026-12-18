package annot

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
)

func runAnnotOnSrc(t *testing.T, src string) (*Index, *token.FileSet, []analysis.Diagnostic) {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	info := &types.Info{
		Types: map[ast.Expr]types.TypeAndValue{},
		Defs:  map[*ast.Ident]types.Object{},
		Uses:  map[*ast.Ident]types.Object{},
	}
	conf := types.Config{}
	pkg, err := conf.Check("p", fset, []*ast.File{f}, info)
	if err != nil {
		t.Fatalf("typecheck: %v", err)
	}
	var diags []analysis.Diagnostic
	pass := &analysis.Pass{
		Analyzer:  Analyzer,
		Fset:      fset,
		Files:     []*ast.File{f},
		Pkg:       pkg,
		TypesInfo: info,
		Report: func(d analysis.Diagnostic) {
			diags = append(diags, d)
		},
	}
	res, err := Analyzer.Run(pass)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	return res.(*Index), fset, diags
}

func posAtLine(fset *token.FileSet, line int) token.Pos {
	var pos token.Pos
	fset.Iterate(func(f *token.File) bool {
		if line >= 1 && line <= f.LineCount() {
			pos = f.LineStart(line) + 1
		}
		return false
	})
	return pos
}

func TestRuleScopedUnsafeHatches(t *testing.T) {
	src := `package p

func f(x int) int {
	//gosree:unsafe(SAFE008) external reflection call
	a := x + 1
	//gosree:unsafe[SAFE002,SAFE003] known handoff
	b := a + 1
	//gosree:unsafe legacy unscoped hatch
	c := b + 1
	//gosree:unsafe(SAFE008) opaque call
	//gosree:unsafe(SAFE002) shared dep
	d := c + 1
	return d
}
`
	ix, fset, diags := runAnnotOnSrc(t, src)
	if len(diags) > 0 {
		t.Fatalf("unexpected diagnostics: %v", diags)
	}

	// Line 5: scoped to SAFE008 only.
	p5 := posAtLine(fset, 5)
	if !ix.SuppressedForRule(p5, "SAFE008") {
		t.Errorf("line 5 should be suppressed for SAFE008")
	}
	if !ix.SuppressedForRule(p5, "SAFE008-incomplete") {
		t.Errorf("line 5 should be suppressed for SAFE008-incomplete")
	}
	for _, other := range []string{"SAFE002", "SAFE003", "SAFE004", "SAFE001", "ERR001"} {
		if ix.SuppressedForRule(p5, other) {
			t.Errorf("line 5 should NOT be suppressed for %s", other)
		}
	}

	// Line 7: scoped to SAFE002 and SAFE003 using bracket syntax.
	p7 := posAtLine(fset, 7)
	if !ix.SuppressedForRule(p7, "SAFE002") || !ix.SuppressedForRule(p7, "SAFE003") || !ix.SuppressedForRule(p7, "SAFE003-forkjoin") {
		t.Errorf("line 7 should be suppressed for SAFE002 and SAFE003")
	}
	if ix.SuppressedForRule(p7, "SAFE004") || ix.SuppressedForRule(p7, "SAFE008") {
		t.Errorf("line 7 should NOT be suppressed for SAFE004 or SAFE008")
	}

	// Line 9: unscoped legacy hatch suppresses every rule.
	p9 := posAtLine(fset, 9)
	for _, r := range []string{"SAFE002", "SAFE003", "SAFE004", "SAFE008", "ERR001"} {
		if !ix.SuppressedForRule(p9, r) {
			t.Errorf("line 9 unscoped hatch should suppress %s", r)
		}
	}

	// Line 12: two disjoint rule-scoped hatches on the same statement.
	p12 := posAtLine(fset, 12)
	if !ix.MuteForRule(p12, "SAFE008") {
		t.Errorf("line 12 should mute SAFE008")
	}
	if !ix.MuteForRule(p12, "SAFE002") {
		t.Errorf("line 12 should mute SAFE002")
	}
	if ix.MuteForRule(p12, "SAFE003") {
		t.Errorf("line 12 should NOT mute SAFE003")
	}
}

func TestRuleScopedUnsafeMalformed(t *testing.T) {
	src := `package p

func f(x int) int {
	//gosree:unsafe() empty scope
	a := x + 1
	//gosree:unsafe(NOTARULE) bad code
	b := a + 1
	//gosree:unsafe(SAFE008 unclosed
	c := b + 1
	//gosree:unsafe(SAFE008)
	d := c + 1
	//gosree:unsafe(SAFE008) first
	//gosree:unsafe(SAFE008) duplicate overlap
	e := d + 1
	return e
}
`
	_, _, diags := runAnnotOnSrc(t, src)
	if len(diags) != 5 {
		t.Fatalf("want 5 SAFE007 diagnostics, got %d: %v", len(diags), diags)
	}
	for _, d := range diags {
		if d.Category != CategoryMalformed || !strings.HasPrefix(d.Message, "SAFE007:") {
			t.Errorf("unexpected diagnostic: %+v", d)
		}
	}
}
