package spawners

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

func TestRegistryEntries(t *testing.T) {
	if got := Count(); got != 11 {
		t.Fatalf("Count() = %d, want 11", got)
	}
	entries := Entries()
	if len(entries) != 11 {
		t.Fatalf("len(Entries()) = %d, want 11", len(entries))
	}
	for i := 1; i < len(entries); i++ {
		if entries[i-1].Name >= entries[i].Name {
			t.Fatalf("Entries() not strictly sorted at %d: %q >= %q", i, entries[i-1].Name, entries[i].Name)
		}
	}

	cleanup, ok := Lookup("runtime.AddCleanup")
	if !ok {
		t.Fatal("runtime.AddCleanup missing from registry")
	}
	if cleanup.CallbackArg != 1 || len(cleanup.PayloadArgs) != 1 || cleanup.PayloadArgs[0] != 2 {
		t.Fatalf("runtime.AddCleanup spec = %+v, want CallbackArg=1 PayloadArgs=[2]", cleanup)
	}

	fin, ok := Lookup("runtime.SetFinalizer")
	if !ok {
		t.Fatal("runtime.SetFinalizer missing from registry")
	}
	if fin.CallbackArg != 1 || !fin.Boxed || !fin.SkipNil {
		t.Fatalf("runtime.SetFinalizer spec = %+v, want CallbackArg=1 Boxed=true SkipNil=true", fin)
	}
}

func buildSSAPkg(t *testing.T, src string) *ssa.Package {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	pkg := types.NewPackage("example.com/p", "p")
	conf := types.Config{Importer: importer.Default()}
	ssaPkg, _, err := ssautil.BuildPackage(&conf, fset, pkg, []*ast.File{f}, ssa.InstantiateGenerics)
	if err != nil {
		t.Fatal(err)
	}
	return ssaPkg
}

func TestMatchCallRuntimeCleanupAndFinalizer(t *testing.T) {
	const src = `package p

import "runtime"

type State struct{ v int }

func cleanupCase() {
	obj := new(int)
	s := &State{}
	runtime.AddCleanup(obj, func(st *State) { st.v = 1 }, s)
}

func finalizerCase() {
	obj := new(int)
	s := &State{}
	runtime.SetFinalizer(obj, func(_ *int) { s.v = 1 })
}

func finalizerNilCase() {
	obj := new(int)
	runtime.SetFinalizer(obj, nil)
}
`
	ssaPkg := buildSSAPkg(t, src)

	findMatch := func(fnName string) (Match, bool) {
		fn := ssaPkg.Func(fnName)
		if fn == nil {
			t.Fatalf("function %s not found", fnName)
		}
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				if call, ok := ins.(*ssa.Call); ok {
					if m, ok := MatchCall(call.Common()); ok {
						return m, true
					}
				}
			}
		}
		return Match{}, false
	}

	m, ok := findMatch("cleanupCase")
	if !ok {
		t.Fatal("cleanupCase: expected MatchCall to match runtime.AddCleanup")
	}
	if m.Name != "runtime.AddCleanup" {
		t.Fatalf("cleanupCase: Name = %q, want runtime.AddCleanup", m.Name)
	}
	if len(m.Payloads) != 1 || len(m.PayloadIndices) != 1 || m.PayloadIndices[0] != 2 {
		t.Fatalf("cleanupCase: Payloads=%v PayloadIndices=%v, want 1 payload at index 2", m.Payloads, m.PayloadIndices)
	}
	if !m.HasArg(1) || !m.HasArg(2) || m.HasArg(0) {
		t.Fatalf("cleanupCase: HasArg mismatch: 0=%v 1=%v 2=%v", m.HasArg(0), m.HasArg(1), m.HasArg(2))
	}

	m, ok = findMatch("finalizerCase")
	if !ok {
		t.Fatal("finalizerCase: expected MatchCall to match runtime.SetFinalizer")
	}
	if m.Name != "runtime.SetFinalizer" {
		t.Fatalf("finalizerCase: Name = %q, want runtime.SetFinalizer", m.Name)
	}
	if _, isClosure := m.Callback.(*ssa.MakeClosure); !isClosure {
		t.Fatalf("finalizerCase: expected unwrapped *ssa.MakeClosure, got %T", m.Callback)
	}
	if _, isMI := m.RawCallback.(*ssa.MakeInterface); !isMI {
		t.Fatalf("finalizerCase: expected RawCallback *ssa.MakeInterface, got %T", m.RawCallback)
	}

	if m, ok := findMatch("finalizerNilCase"); ok {
		t.Fatalf("finalizerNilCase: expected nil finalizer to be skipped, matched %+v", m)
	}
}
