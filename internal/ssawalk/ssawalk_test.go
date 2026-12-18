package ssawalk_test

import (
	"go/token"
	"go/types"
	"testing"

	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssawalk"
)

func TestConversionOperandAndStep(t *testing.T) {
	sentinel := &ssa.Parameter{}

	conversions := []struct {
		name string
		val  ssa.Value
	}{
		{"ChangeType", &ssa.ChangeType{X: sentinel}},
		{"Convert", &ssa.Convert{X: sentinel}},
		{"SliceToArrayPointer", &ssa.SliceToArrayPointer{X: sentinel}},
		{"MultiConvert", &ssa.MultiConvert{X: sentinel}},
	}
	for _, tc := range conversions {
		got, ok := ssawalk.ConversionOperand(tc.val)
		if !ok || got != sentinel {
			t.Errorf("ConversionOperand(%s) = (%v, %v), want (sentinel, true)", tc.name, got, ok)
		}
		got, ok = ssawalk.Step(tc.val, ssawalk.Conversions)
		if !ok || got != sentinel {
			t.Errorf("Step(%s, Conversions) = (%v, %v), want (sentinel, true)", tc.name, got, ok)
		}
		if _, ok := ssawalk.Step(tc.val, ssawalk.All&^ssawalk.Conversions); ok {
			t.Errorf("Step(%s, All&^Conversions) = true, want false", tc.name)
		}
	}

	steps := []struct {
		name string
		val  ssa.Value
		mask ssawalk.Mask
	}{
		{"FieldAddr", &ssa.FieldAddr{X: sentinel}, ssawalk.AddrProjections},
		{"IndexAddr", &ssa.IndexAddr{X: sentinel}, ssawalk.AddrProjections},
		{"Slice", &ssa.Slice{X: sentinel}, ssawalk.AddrProjections},
		{"Field", &ssa.Field{X: sentinel}, ssawalk.ValueProjections},
		{"Index", &ssa.Index{X: sentinel}, ssawalk.ValueProjections},
		{"MakeInterface", &ssa.MakeInterface{X: sentinel}, ssawalk.Interfaces},
		{"ChangeInterface", &ssa.ChangeInterface{X: sentinel}, ssawalk.Interfaces},
		{"TypeAssert", &ssa.TypeAssert{X: sentinel}, ssawalk.Interfaces},
		{"UnOp(MUL)", &ssa.UnOp{Op: token.MUL, X: sentinel}, ssawalk.Deref},
	}
	for _, tc := range steps {
		if _, ok := ssawalk.ConversionOperand(tc.val); ok {
			t.Errorf("ConversionOperand(%s) = true, want false", tc.name)
		}
		got, ok := ssawalk.Step(tc.val, tc.mask)
		if !ok || got != sentinel {
			t.Errorf("Step(%s, mask) = (%v, %v), want (sentinel, true)", tc.name, got, ok)
		}
		if _, ok := ssawalk.Step(tc.val, ssawalk.All&^tc.mask); ok {
			t.Errorf("Step(%s, All&^mask) = true, want false", tc.name)
		}
	}

	// Non-dereference UnOp must not be unwrapped even with Deref set.
	for _, op := range []token.Token{token.SUB, token.NOT, token.XOR, token.ARROW} {
		if _, ok := ssawalk.Step(&ssa.UnOp{Op: op, X: sentinel}, ssawalk.All); ok {
			t.Errorf("Step(UnOp(%v), All) = true, want false", op)
		}
	}
}

// TestSSAInstructionCoverage inspects golang.org/x/tools/go/ssa and fails if any
// value-producing SSA instruction (including any newly added single-operand
// conversion instruction) is omitted from ssawalk or the explicit non-unwrapped set.
func TestSSAInstructionCoverage(t *testing.T) {
	pkgs, err := packages.Load(&packages.Config{Mode: packages.NeedTypes}, "golang.org/x/tools/go/ssa")
	if err != nil {
		t.Fatalf("loading golang.org/x/tools/go/ssa: %v", err)
	}
	if len(pkgs) != 1 || len(pkgs[0].Errors) > 0 {
		t.Fatalf("unexpected package load result: %d pkgs, errors: %v", len(pkgs), pkgs[0].Errors)
	}
	ssaPkg := pkgs[0].Types
	scope := ssaPkg.Scope()

	instrIface := scope.Lookup("Instruction").Type().Underlying().(*types.Interface)
	valueIface := scope.Lookup("Value").Type().Underlying().(*types.Interface)

	sentinel := &ssa.Parameter{}

	// Conversion instructions that must be handled by ConversionOperand and Step(..., Conversions).
	conversionInstances := map[string]ssa.Value{
		"ChangeType":          &ssa.ChangeType{X: sentinel},
		"Convert":             &ssa.Convert{X: sentinel},
		"SliceToArrayPointer": &ssa.SliceToArrayPointer{X: sentinel},
		"MultiConvert":        &ssa.MultiConvert{X: sentinel},
	}

	// Non-conversion single-operand instructions that must be handled by Step(..., All).
	stepInstances := map[string]ssa.Value{
		"FieldAddr":       &ssa.FieldAddr{X: sentinel},
		"IndexAddr":       &ssa.IndexAddr{X: sentinel},
		"Slice":           &ssa.Slice{X: sentinel},
		"Field":           &ssa.Field{X: sentinel},
		"Index":           &ssa.Index{X: sentinel},
		"MakeInterface":   &ssa.MakeInterface{X: sentinel},
		"ChangeInterface": &ssa.ChangeInterface{X: sentinel},
		"TypeAssert":      &ssa.TypeAssert{X: sentinel},
		"UnOp":            &ssa.UnOp{Op: token.MUL, X: sentinel},
	}

	// Value-producing instructions that are intentionally not single-operand value unwraps.
	nonUnwrapped := map[string]bool{
		"Alloc":       true, // introduces a new allocation
		"BinOp":       true, // binary arithmetic/comparison
		"Call":        true, // function/method call (handled per-pass)
		"Extract":     true, // tuple element extraction
		"Lookup":      true, // map/string lookup
		"MakeChan":    true, // allocates a channel
		"MakeClosure": true, // captures free variables
		"MakeMap":     true, // allocates a map
		"MakeSlice":   true, // allocates a slice
		"Next":        true, // iterator step
		"Phi":         true, // multi-edge SSA merge (handled per-pass)
		"Range":       true, // iterator creation
		"Select":      true, // multi-channel select
	}

	seen := map[string]bool{}
	for _, name := range scope.Names() {
		tn, ok := scope.Lookup(name).(*types.TypeName)
		if !ok || !tn.Exported() {
			continue
		}
		if _, isIface := tn.Type().Underlying().(*types.Interface); isIface {
			continue
		}
		ptr := types.NewPointer(tn.Type())
		if !types.Implements(ptr, instrIface) || !types.Implements(ptr, valueIface) {
			continue
		}
		seen[name] = true

		switch {
		case conversionInstances[name] != nil:
			v := conversionInstances[name]
			if got, ok := ssawalk.ConversionOperand(v); !ok || got != sentinel {
				t.Errorf("ssawalk.ConversionOperand failed to unwrap *ssa.%s", name)
			}
			if got, ok := ssawalk.Step(v, ssawalk.Conversions); !ok || got != sentinel {
				t.Errorf("ssawalk.Step(..., Conversions) failed to unwrap *ssa.%s", name)
			}
		case stepInstances[name] != nil:
			v := stepInstances[name]
			if got, ok := ssawalk.Step(v, ssawalk.All); !ok || got != sentinel {
				t.Errorf("ssawalk.Step(..., All) failed to unwrap *ssa.%s", name)
			}
		case nonUnwrapped[name]:
			// Explicitly classified as non-unwrapped.
		default:
			t.Errorf("unclassified value-producing SSA instruction *ssa.%s in golang.org/x/tools/go/ssa; "+
				"add it to internal/ssawalk (if it is a conversion/projection) or classify it in TestSSAInstructionCoverage", name)
		}
	}

	for name := range conversionInstances {
		if !seen[name] {
			t.Errorf("conversionInstances entry %q not found in golang.org/x/tools/go/ssa", name)
		}
	}
	for name := range stepInstances {
		if !seen[name] {
			t.Errorf("stepInstances entry %q not found in golang.org/x/tools/go/ssa", name)
		}
	}
}
