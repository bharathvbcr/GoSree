package errcheck

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"

	"github.com/bharathvbcr/gosree/internal/gusseterr"
)

func TestLoweredPhisHaveCompletePredecessorCoverage(t *testing.T) {
	const src = `package p

type myErr struct{ msg string }
func (e *myErr) Error() string { return e.msg }

type res struct{ w bool }
func (r *res) Close() error { return nil }
func (r *res) Write(b []byte) (int, error) { return len(b), nil }

func diamondPhi(c bool) error {
	var e *myErr
	if c {
		e = &myErr{msg: "a"}
	} else {
		e = &myErr{msg: "b"}
	}
	return e
}

func loopPhi(n int) error {
	var e *myErr
	for i := 0; i < n; i++ {
		if i%2 == 0 {
			e = &myErr{msg: "even"}
		}
	}
	return e
}

func switchPhi(k int) error {
	var e *myErr
	switch k {
	case 0:
		e = &myErr{msg: "0"}
	case 1:
		e = &myErr{msg: "1"}
	default:
		e = nil
	}
	return e
}

func pathVersionPhi(c bool, r1, r2 *res) {
	type holder struct{ f *res }
	h := holder{f: r1}
	if c {
		h.f = r2
		_, _ = h.f.Write(nil)
	}
	_ = h.f.Close()
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", src, 0)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	info := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
	}
	tpkg := types.NewPackage("p", "p")
	conf := &types.Config{Importer: importer.ForCompiler(fset, "source", nil)}
	if _, err := conf.Check("p", fset, []*ast.File{file}, info); err != nil {
		t.Fatalf("types.Config.Check: %v", err)
	}
	ssaPkg, _, err := ssautil.BuildPackage(conf, fset, types.NewPackage("p", "p"), []*ast.File{file}, ssa.BuilderMode(0))
	if err != nil {
		t.Fatalf("ssautil.BuildPackage: %v", err)
	}

	var funcs []*ssa.Function
	for _, name := range []string{"diamondPhi", "loopPhi", "switchPhi", "pathVersionPhi"} {
		fn := ssaPkg.Func(name)
		if fn == nil {
			t.Fatalf("missing SSA func %s", name)
		}
		funcs = append(funcs, fn)
	}

	pass := &analysis.Pass{
		Fset:      fset,
		Files:     []*ast.File{file},
		Pkg:       tpkg,
		TypesInfo: info,
	}
	pb := newPackageBuilder(pass, funcs)
	lowered := pb.lowerAll()

	totalPhis := 0
	for fi, fnIR := range lowered {
		fnName := funcs[fi].Name()
		// Compute CFG predecessors from lowered FuncIR terminators.
		cfgPreds := make([]map[uint32]bool, len(fnIR.Blocks))
		for bb := range fnIR.Blocks {
			cfgPreds[bb] = make(map[uint32]bool)
		}
		for bb, blk := range fnIR.Blocks {
			switch blk.Term.Kind {
			case gusseterr.TermJump:
				cfgPreds[blk.Term.Target][uint32(bb)] = true
			case gusseterr.TermCond:
				cfgPreds[blk.Term.Target][uint32(bb)] = true
				cfgPreds[blk.Term.FalseBB][uint32(bb)] = true
			}
		}

		for bb, blk := range fnIR.Blocks {
			for pi, phi := range blk.Phis {
				totalPhis++
				if bb == 0 {
					t.Errorf("%s: unexpected entry-block PhiIR[%d] at bb0", fnName, pi)
				}
				listed := make(map[uint32]bool, len(phi.Incoming))
				for _, edge := range phi.Incoming {
					listed[edge.PredBB] = true
				}
				for pred := range cfgPreds[bb] {
					if !listed[pred] {
						t.Errorf("%s: bb%d PhiIR[%d] (dst=%d) omits CFG predecessor bb%d (listed=%v)",
							fnName, bb, pi, phi.DstSlot, pred, phi.Incoming)
					}
				}
			}
		}
	}
	if totalPhis == 0 {
		t.Fatalf("expected lowered test functions to emit at least one PhiIR")
	}
}
