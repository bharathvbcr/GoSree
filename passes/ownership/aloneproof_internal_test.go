package ownership

import (
	"fmt"
	"go/types"
	"runtime/debug"
	"strings"
	"sync"
	"testing"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
)

// The second proof of a //gosree:frozen constructor runs seldom, so a kind of instruction that it cannot take may go unseen for
// long. Here it is asked about every function that has a result, in every package that a test of this directory analyses, and
// it must neither panic nor go on past its budget. TestMain fails if it did (AloneFaults).
var aloneSeen struct {
	sync.Mutex
	fns, steps int
	faults     []string
}

func init() { observeState = proveAll }

// AloneFaults returns what went wrong when the second proof was asked about all functions.
func AloneFaults() []string {
	aloneSeen.Lock()
	defer aloneSeen.Unlock()
	return aloneSeen.faults
}

func proveAll(st *state, fns []*ssa.Function) {
	for _, fn := range fns {
		if len(fn.Blocks) == 0 || fn.Signature.Results().Len() == 0 {
			continue
		}
		_, _, steps, fault := proveOne(st, fn)
		aloneSeen.Lock()
		aloneSeen.fns++
		aloneSeen.steps += steps
		if fault != "" {
			aloneSeen.faults = append(aloneSeen.faults, fault)
		}
		aloneSeen.Unlock()
	}
}

// proveOne asks the second proof about fn, with all of the budget. What one instruction or one look at a type takes may still be
// counted when that is used up.
func proveOne(st *state, fn *ssa.Function) (alone, errs bool, steps int, fault string) {
	defer func() {
		if r := recover(); r != nil {
			fault = fmt.Sprintf("the second proof of %s panics: %v\n%s", fn, r, debug.Stack())
		}
	}()
	st.aloneSteps = 0
	alone, errs = st.provedAlone(fn)
	if steps = st.aloneSteps; steps > maxAloneSteps+maxAloneSteps/100 {
		fault = fmt.Sprintf("the second proof of %s took %d steps, of %d", fn, steps, maxAloneSteps)
	}
	return alone, errs, steps, fault
}

// TestAloneProofOfChains: a type that embeds an interface hands a call on to the value in it, so there are as many ways through a
// chain of errors, each in one of several types, as the types to the power of its length. Each is gone through once.
func TestAloneProofOfChains(t *testing.T) {
	const small, factor, kinds = 12, 4, 3
	src := "package chains\n\nimport (\n\t\"errors\"\n\t\"fmt\"\n)\n\ntype E struct{ N int }\n\nfunc (*E) Error() string { return \"\" }\n\ntype sayer interface {\n\terror\n\tIs(error) bool\n\tSelf(error) error\n}\n\ntype w struct{ in error }\n\nfunc (w) Error() string { return \"\" }\nfunc (w) Is(error) bool { return false }\nfunc (x w) Self(error) error { return x.in }\n\ntype T struct {\n\tErr error\n\tS any\n}\n"
	for k := range kinds {
		src += fmt.Sprintf("\ntype w%d struct {\n\tsayer\n\tn%d int\n}\n", k, k)
	}
	calls := map[string]string{
		"Error":  "e.Error()",
		"Is":     "e.Is(p[0])",
		"Self":   "e.Self(p[0])",
		"Sprint": "fmt.Sprint(e)",
		"Errorf": "fmt.Errorf(\"a: %w\", e)",
		"ErrIs":  "errors.Is(e, p[0])",
	}
	for name, call := range calls {
		for _, n := range []int{small, small * factor} {
			src += fmt.Sprintf("\nfunc %s%d(n int) *T {\n\tp := []error{&E{}}\n\tvar e0 sayer = w{&E{}}\n", name, n)
			for i := 1; i <= n; i++ { // no two of the variables are at one place
				src += fmt.Sprintf("\tvar e%d sayer\n\tswitch n >> %d {\n", i, i)
				for k := range kinds {
					src += fmt.Sprintf("\tcase %d:\n\t\te%d = w%d{e%d, n}\n", k, i, k, i-1)
				}
				src += "\t}\n"
			}
			src += fmt.Sprintf("\te := e%d\n\treturn &T{p[0], %s}\n}\n", n, call)
		}
	}
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{"chains/chains.go": src})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	steps := map[string]int{}
	observeState = func(st *state, fns []*ssa.Function) {
		if st.pass.Pkg.Name() != "chains" {
			return
		}
		for _, fn := range fns {
			if fn.Signature.Results().Len() > 0 {
				_, _, n, fault := proveOne(st, fn)
				if steps[fn.Name()] = n; fault != "" {
					t.Error(fault)
				}
			}
		}
	}
	defer func() { observeState = proveAll }()
	analysistest.Run(noFindings{t}, dir, Analyzer, "chains")
	for name := range calls {
		few, many := steps[fmt.Sprint(name, small)], steps[fmt.Sprint(name, small*factor)]
		t.Logf("%s: %d steps for %d errors, %d for %d", name, few, small, many, small*factor)
		if few == 0 || many > (factor+1)*few || many > maxAloneSteps/10 {
			t.Errorf("%s: %d steps for %d errors and %d for %d, which should be some %d times as many, and far from the budget", name, few, small, many, small*factor, factor)
		}
	}
}

// noFindings leaves out what is reported and which facts there are.
type noFindings struct{ *testing.T }

func (t noFindings) Errorf(format string, args ...any) {
	if s := fmt.Sprintf(format, args...); !strings.Contains(s, ": unexpected ") {
		t.T.Helper()
		t.T.Error(s)
	}
}

// TestAloneProofOfOddGenerics: the proof knows all instructions with operands of a type parameter. The file has to have them.
func TestAloneProofOfOddGenerics(t *testing.T) {
	kinds := map[string]bool{}
	note := func(fn *ssa.Function) {
		of := func(v ssa.Value) string {
			if v == nil || v.Type() == nil {
				return ""
			}
			t := v.Type()
			if ptr, ok := t.Underlying().(*types.Pointer); ok && hasTypeParam(ptr.Elem()) {
				t = ptr.Elem()
			}
			switch {
			case !hasTypeParam(t):
				return ""
			case coreOf(t) != nil:
				return " one"
			}
			return " mixed"
		}
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				name := strings.TrimPrefix(fmt.Sprintf("%T", ins), "*ssa.")
				if u, ok := ins.(*ssa.UnOp); ok {
					name += u.Op.String()
				}
				if c, ok := ins.(ssa.CallInstruction); ok {
					if b, ok := c.Common().Value.(*ssa.Builtin); ok {
						name = b.Name()
					}
				}
				if v, ok := ins.(ssa.Value); ok {
					kinds[name+of(v)] = true
				}
				for _, op := range ins.Operands(nil) {
					if *op != nil {
						kinds[name+of(*op)] = true
					}
				}
			}
		}
	}
	observeState = func(st *state, fns []*ssa.Function) {
		proveAll(st, fns)
		if st.pass.Pkg.Name() == "aloneodd" {
			for _, fn := range fns {
				note(fn)
			}
		}
	}
	defer func() { observeState = proveAll }()
	before := len(AloneFaults())
	analysistest.Run(noFindings{t}, analysistest.TestData(), Analyzer, "aloneodd")
	for _, s := range AloneFaults()[before:] {
		t.Error(s)
	}
	for _, want := range strings.Split(`Alloc one|FieldAddr one|IndexAddr one|IndexAddr mixed|Index one|Index mixed|Slice one|Slice mixed|
SliceToArrayPointer one|Lookup one|UnOp* one|UnOp* mixed|UnOp<- one|UnOp- one|Range one|Store one|Store mixed|MapUpdate one|
Send one|Select one|Phi one|Phi mixed|ChangeType one|Convert one|Convert mixed|MultiConvert one|MultiConvert mixed|MakeSlice one|
MakeMap one|MakeChan one|MakeInterface mixed|TypeAssert mixed|MakeClosure mixed|Call one|Call mixed|Defer one|Go one|Go mixed|
Return one|Return mixed|Extract mixed|BinOp mixed|append one|copy one|clear one|clear mixed|len one|len mixed|
cap one|min one|max one|delete one|close one`, "|") {
		if want = strings.TrimSpace(want); !kinds[want] {
			t.Errorf("no function in testdata/src/aloneodd has %q", want)
		}
	}
	if t.Failed() {
		t.Log(kinds)
	}
}
