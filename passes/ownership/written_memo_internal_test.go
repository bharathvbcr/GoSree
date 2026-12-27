package ownership

import (
	"go/types"
	"testing"

	"golang.org/x/tools/go/analysis/passes/buildssa"
	"golang.org/x/tools/go/ssa"
)

// Handlers of one package mostly call the same functions, so globalWrittenBy asks each function once.
func TestGlobalWrittenByKeepsAnswers(t *testing.T) {
	pkg := &ssa.Package{Pkg: types.NewPackage("p", "p")}
	fns := make([]*ssa.Function, 5)
	st := &state{ssa: &buildssa.SSA{Pkg: pkg}, globalUses: map[*ssa.Function]globalUse{}}
	for i := range fns {
		fns[i] = &ssa.Function{Pkg: pkg, Blocks: []*ssa.BasicBlock{{}}}
	}
	// 0 and 1 call each other and 2; 3 calls 4, which writes.
	for from, to := range [][]int{{1, 2}, {0, 2}, {}, {2, 4}} {
		var u globalUse
		for _, k := range to {
			u.runs = append(u.runs, fns[k])
		}
		st.globalUses[fns[from]] = u
	}
	st.globalUses[fns[4]] = globalUse{writes: "g"}
	for i, want := range []string{"", "", "", "g", "g"} {
		if got := st.globalWrittenBy(fns[i]); got != want {
			t.Errorf("function %d writes %q, want %q", i, got, want)
		}
	}
	for i, fn := range fns {
		if _, ok := st.writtenGlobal[fn]; !ok {
			t.Errorf("no answer kept for function %d", i)
		}
	}
}
