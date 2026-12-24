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

func findCall(t *testing.T, fn *ssa.Function, calleeName string) ssa.Instruction {
	t.Helper()
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			if c, ok := ins.(*ssa.Call); ok {
				if callee := c.Call.StaticCallee(); callee != nil && callee.Name() == calleeName {
					return c
				}
			}
		}
	}
	t.Fatalf("call to %s not found in %s", calleeName, fn.Name())
	return nil
}

func TestDominates(t *testing.T) {
	pkg := buildSSA(t, `package p

func mark1() {}
func mark2() {}
func mark3() {}
func mark4() {}

func seq() {
	mark1()
	mark2()
}

func branch(cond bool) {
	mark1()
	if cond {
		mark2()
	} else {
		mark3()
	}
	mark4()
}

func other() {
	mark1()
}
`)
	seqFn := pkg.Func("seq")
	s1 := findCall(t, seqFn, "mark1")
	s2 := findCall(t, seqFn, "mark2")
	orphan := &ssa.Return{}
	other1 := findCall(t, pkg.Func("other"), "mark1")

	// Nil and orphan guards.
	if ssautil.Dominates(nil, s1) {
		t.Error("Dominates(nil, s1) = true, want false")
	}
	if ssautil.Dominates(s1, nil) {
		t.Error("Dominates(s1, nil) = true, want false")
	}
	if ssautil.Dominates(nil, nil) {
		t.Error("Dominates(nil, nil) = true, want false")
	}
	if ssautil.Dominates(orphan, s1) {
		t.Error("Dominates(orphan, s1) = true, want false")
	}
	if ssautil.Dominates(s1, orphan) {
		t.Error("Dominates(s1, orphan) = true, want false")
	}
	if ssautil.Dominates(orphan, orphan) {
		t.Error("Dominates(orphan, orphan) = true, want false")
	}

	// Cross-function pairs must return false.
	if ssautil.Dominates(s1, other1) {
		t.Error("Dominates(s1, other1) = true, want false")
	}

	// Same-block ordering is strict.
	if !ssautil.Dominates(s1, s2) {
		t.Error("Dominates(s1, s2) = false, want true")
	}
	if ssautil.Dominates(s2, s1) {
		t.Error("Dominates(s2, s1) = true, want false")
	}
	if ssautil.Dominates(s1, s1) {
		t.Error("Dominates(s1, s1) = true, want false")
	}

	// Cross-block dominance in diamond CFG.
	brFn := pkg.Func("branch")
	b1 := findCall(t, brFn, "mark1")
	b2 := findCall(t, brFn, "mark2")
	b3 := findCall(t, brFn, "mark3")
	b4 := findCall(t, brFn, "mark4")

	if !ssautil.Dominates(b1, b2) || !ssautil.Dominates(b1, b3) || !ssautil.Dominates(b1, b4) {
		t.Error("entry mark1 should dominate all subsequent calls in branch")
	}
	if ssautil.Dominates(b2, b4) {
		t.Error("Dominates(then-branch, join) = true, want false")
	}
	if ssautil.Dominates(b3, b4) {
		t.Error("Dominates(else-branch, join) = true, want false")
	}
	if ssautil.Dominates(b2, b3) {
		t.Error("Dominates(then-branch, else-branch) = true, want false")
	}
}

func TestReachableAfter(t *testing.T) {
	pkg := buildSSA(t, `package p

func mark1() {}
func mark2() {}
func mark3() {}
func mark4() {}

func seq() {
	mark1()
	mark2()
}

func loop(n int) {
	mark1()
	for i := 0; i < n; i++ {
		mark2()
		mark3()
	}
	mark4()
}

func other() {
	mark1()
}
`)
	seqFn := pkg.Func("seq")
	s1 := findCall(t, seqFn, "mark1")
	s2 := findCall(t, seqFn, "mark2")
	orphan := &ssa.Return{}
	other1 := findCall(t, pkg.Func("other"), "mark1")

	// Nil and orphan guards.
	if ssautil.ReachableAfter(nil)(s1) {
		t.Error("ReachableAfter(nil)(s1) = true, want false")
	}
	if ssautil.ReachableAfter(orphan)(s1) {
		t.Error("ReachableAfter(orphan)(s1) = true, want false")
	}
	afterS1 := ssautil.ReachableAfter(s1)
	if afterS1(nil) {
		t.Error("ReachableAfter(s1)(nil) = true, want false")
	}
	if afterS1(orphan) {
		t.Error("ReachableAfter(s1)(orphan) = true, want false")
	}

	// Cross-function pair must return false.
	if afterS1(other1) {
		t.Error("ReachableAfter(s1)(other1) = true, want false")
	}

	// Same-block ordering without a loop.
	if !afterS1(s2) {
		t.Error("ReachableAfter(s1)(s2) = false, want true")
	}
	if afterS1(s1) {
		t.Error("ReachableAfter(s1)(s1) = true, want false in acyclic block")
	}
	if ssautil.ReachableAfter(s2)(s1) {
		t.Error("ReachableAfter(s2)(s1) = true, want false in acyclic block")
	}

	// Loop back-edges: instructions in the loop body can reach themselves and earlier loop body instructions.
	loopFn := pkg.Func("loop")
	l1 := findCall(t, loopFn, "mark1")
	l2 := findCall(t, loopFn, "mark2")
	l3 := findCall(t, loopFn, "mark3")
	l4 := findCall(t, loopFn, "mark4")

	afterL1 := ssautil.ReachableAfter(l1)
	if afterL1(l1) {
		t.Error("ReachableAfter(pre-loop)(pre-loop) = true, want false")
	}
	if !afterL1(l2) || !afterL1(l3) || !afterL1(l4) {
		t.Error("pre-loop mark1 should reach loop body and post-loop")
	}

	afterL3 := ssautil.ReachableAfter(l3)
	if !afterL3(l3) {
		t.Error("ReachableAfter(loop-body)(self) = false, want true via back-edge")
	}
	if !afterL3(l2) {
		t.Error("ReachableAfter(l3)(earlier l2 in same loop) = false, want true via back-edge")
	}
	if !afterL3(l4) {
		t.Error("ReachableAfter(l3)(post-loop l4) = false, want true")
	}
	if afterL3(l1) {
		t.Error("ReachableAfter(l3)(pre-loop l1) = true, want false")
	}

	afterL4 := ssautil.ReachableAfter(l4)
	if afterL4(l2) || afterL4(l3) || afterL4(l4) {
		t.Error("post-loop mark4 should not reach loop body or itself")
	}
}
