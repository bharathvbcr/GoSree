package ssautil

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"testing"

	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

func buildTestSSA(t *testing.T, src string) *ssa.Package {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, 0)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	pkg := types.NewPackage("example.com/p", "p")
	conf := &types.Config{Importer: importer.Default()}
	ssaPkg, _, err := ssautil.BuildPackage(conf, fset, pkg, []*ast.File{f}, ssa.SanityCheckFunctions)
	if err != nil {
		t.Fatalf("BuildPackage: %v", err)
	}
	return ssaPkg
}

func TestForEachInstrAndIndexIn(t *testing.T) {
	// Nil safety
	ForEachInstr(nil, func(ssa.Instruction) {
		t.Fatal("callback invoked for nil function")
	})
	if got := IndexIn(nil); got != -1 {
		t.Fatalf("IndexIn(nil) = %d, want -1", got)
	}
	var orphan ssa.DebugRef
	if got := IndexIn(&orphan); got != -1 {
		t.Fatalf("IndexIn(orphan) = %d, want -1", got)
	}

	ssaPkg := buildTestSSA(t, `package p
func add(a, b int) int {
	c := a + b
	return c
}
`)
	fn := ssaPkg.Func("add")
	if fn == nil {
		t.Fatal("missing SSA function add")
	}

	var visited int
	ForEachInstr(fn, func(ins ssa.Instruction) {
		visited++
		idx := IndexIn(ins)
		if idx < 0 || idx >= len(ins.Block().Instrs) || ins.Block().Instrs[idx] != ins {
			t.Errorf("IndexIn(%v) = %d does not match block position", ins, idx)
		}
	})
	if visited == 0 {
		t.Fatal("ForEachInstr visited 0 instructions")
	}
}
