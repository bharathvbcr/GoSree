package ssautil_test

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"strings"
	"testing"

	"golang.org/x/tools/go/ssa"
	xssa "golang.org/x/tools/go/ssa/ssautil"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

func buildSSA(t *testing.T, src string) *ssa.Package {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	pkg, _, err := xssa.BuildPackage(
		&types.Config{Importer: importer.Default()},
		fset,
		types.NewPackage("p", "p"),
		[]*ast.File{file},
		ssa.BuilderMode(0),
	)
	if err != nil {
		t.Fatal(err)
	}
	return pkg
}

func singleReturn(t *testing.T, fn *ssa.Function) ssa.Value {
	t.Helper()
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			if ret, ok := ins.(*ssa.Return); ok && len(ret.Results) == 1 {
				return ret.Results[0]
			}
		}
	}
	t.Fatalf("%s has no single-result return", fn.Name())
	return nil
}

func TestForEachInstr(t *testing.T) {
	// Nil function must not panic.
	called := 0
	ssautil.ForEachInstr(nil, func(ssa.Instruction) { called++ })
	if called != 0 {
		t.Fatalf("ForEachInstr(nil) called callback %d times, want 0", called)
	}

	pkg := buildSSA(t, `package p
func add(a, b int) int {
	return a + b
}
`)
	fn := pkg.Func("add")
	var got []ssa.Instruction
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		got = append(got, ins)
	})
	var want int
	for _, b := range fn.Blocks {
		want += len(b.Instrs)
	}
	if len(got) == 0 || len(got) != want {
		t.Fatalf("ForEachInstr visited %d instructions, want %d", len(got), want)
	}
}

func TestIndexIn(t *testing.T) {
	if got := ssautil.IndexIn(nil); got != -1 {
		t.Errorf("IndexIn(nil) = %d, want -1", got)
	}

	// Instruction with a nil enclosing block must return -1 safely.
	orphan := &ssa.Return{}
	if orphan.Block() != nil {
		t.Fatal("expected orphan instruction to have nil block")
	}
	if got := ssautil.IndexIn(orphan); got != -1 {
		t.Errorf("IndexIn(orphan with nil block) = %d, want -1", got)
	}

	// Real instructions within a function block must report their exact indices.
	pkg := buildSSA(t, `package p
func f(x int) int {
	y := x + 1
	return y * 2
}
`)
	fn := pkg.Func("f")
	for _, b := range fn.Blocks {
		for wantIdx, ins := range b.Instrs {
			if got := ssautil.IndexIn(ins); got != wantIdx {
				t.Errorf("IndexIn(%v) = %d, want %d", ins, got, wantIdx)
			}
		}
	}
}

func TestGlobalRoot(t *testing.T) {
	if g, ok, cut := ssautil.GlobalRoot(nil, 0); g != nil || ok || cut {
		t.Fatalf("GlobalRoot(nil, 0) = (%v, %v, %v), want (nil, false, false)", g, ok, cut)
	}

	pkg := buildSSA(t, `package p

type node struct {
	next *node
	val  int
}

var root = &node{}

func getRoot() *node {
	return root
}

func viaGetter() *int {
	return &getRoot().val
}

func localOnly() *int {
	n := &node{}
	return &n.val
}

func deep() *int {
	return &root`+strings.Repeat(".next", 10)+`.val
}
`)

	// Getter call leading to a package global should resolve with cut=false.
	g, ok, cut := ssautil.GlobalRoot(singleReturn(t, pkg.Func("viaGetter")), 0)
	if !ok || cut || g == nil || g.Name() != "root" {
		t.Fatalf("GlobalRoot(viaGetter) = (%v, %v, %v), want (root, true, false)", g, ok, cut)
	}

	// Local-only allocation should not resolve and should not hit budget.
	g, ok, cut = ssautil.GlobalRoot(singleReturn(t, pkg.Func("localOnly")), 0)
	if ok || cut || g != nil {
		t.Fatalf("GlobalRoot(localOnly) = (%v, %v, %v), want (nil, false, false)", g, ok, cut)
	}

	// Deep chain with generous default budget should resolve.
	deepVal := singleReturn(t, pkg.Func("deep"))
	g, ok, cut = ssautil.GlobalRoot(deepVal, ssautil.DefaultGlobalWalkBudget)
	if !ok || cut || g == nil || g.Name() != "root" {
		t.Fatalf("GlobalRoot(deep, default) = (%v, %v, %v), want (root, true, false)", g, ok, cut)
	}

	// Deep chain with tight budget should report budget exhaustion (cut=true, found=false).
	g, ok, cut = ssautil.GlobalRoot(deepVal, 4)
	if ok || !cut || g != nil {
		t.Fatalf("GlobalRoot(deep, 4) = (%v, %v, %v), want (nil, false, true)", g, ok, cut)
	}
}
