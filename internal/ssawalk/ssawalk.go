// Package ssawalk centralizes single-operand SSA value unwrapping across GoSree passes
// so conversion and projection switches stay consistent as golang.org/x/tools/go/ssa evolves.
package ssawalk

import (
	"go/token"
	"go/types"

	"golang.org/x/tools/go/ssa"
)

// anyString is the constraint interface{ ~string }.
var anyString = types.NewInterfaceType(nil, []types.Type{
	types.NewUnion([]*types.Term{types.NewTerm(true, types.Typ[types.String])}),
}).Complete()

// ConvertsString reports whether x converts a string, whatever types the
// function is instantiated with. A string's bytes are immutable, so such a
// conversion copies them: a write to its result never reaches the operand.
func ConvertsString(x *ssa.MultiConvert) bool {
	if x == nil || x.X == nil {
		return false
	}
	t := x.X.Type()
	return t != nil && types.Satisfies(t, anyString)
}

// Mask selects which classes of single-operand SSA instructions Step unwraps.
type Mask uint8

const (
	// Conversions unwraps pure type and representation conversions:
	// *ssa.ChangeType, *ssa.Convert, *ssa.SliceToArrayPointer, and *ssa.MultiConvert.
	Conversions Mask = 1 << iota
	// AddrProjections unwraps address and slice projections:
	// *ssa.FieldAddr, *ssa.IndexAddr, and *ssa.Slice.
	AddrProjections
	// ValueProjections unwraps by-value projections:
	// *ssa.Field and *ssa.Index.
	ValueProjections
	// Interfaces unwraps interface boxing, widening, and assertions:
	// *ssa.MakeInterface, *ssa.ChangeInterface, and *ssa.TypeAssert.
	Interfaces
	// Deref unwraps pointer loads (*ssa.UnOp with token.MUL).
	Deref
)

// Common combinations of instruction masks.
const (
	// AddrChain unwraps conversions and address/slice projections.
	AddrChain = Conversions | AddrProjections
	// Projections unwraps address/slice and by-value projections.
	Projections = AddrProjections | ValueProjections
	// AllProjections unwraps conversions and all projections.
	AllProjections = Conversions | Projections
	// All unwraps conversions, projections, interface operations, and dereferences.
	All = Conversions | Projections | Interfaces | Deref
)

// ConversionOperand returns the underlying operand of a single-operand SSA
// conversion instruction (*ssa.ChangeType, *ssa.Convert, *ssa.SliceToArrayPointer,
// *ssa.MultiConvert).
func ConversionOperand(v ssa.Value) (ssa.Value, bool) {
	switch x := v.(type) {
	case *ssa.ChangeType:
		return x.X, true
	case *ssa.Convert:
		return x.X, true
	case *ssa.SliceToArrayPointer:
		return x.X, true
	case *ssa.MultiConvert:
		if ConvertsString(x) {
			return nil, false
		}
		return x.X, true
	}
	return nil, false
}

// Step returns the single source operand of v if v belongs to one of the
// instruction classes selected by mask.
func Step(v ssa.Value, mask Mask) (ssa.Value, bool) {
	if mask&Conversions != 0 {
		if x, ok := ConversionOperand(v); ok {
			return x, true
		}
	}
	switch x := v.(type) {
	case *ssa.FieldAddr:
		if mask&AddrProjections != 0 {
			return x.X, true
		}
	case *ssa.IndexAddr:
		if mask&AddrProjections != 0 {
			return x.X, true
		}
	case *ssa.Slice:
		if mask&AddrProjections != 0 {
			return x.X, true
		}
	case *ssa.Field:
		if mask&ValueProjections != 0 {
			return x.X, true
		}
	case *ssa.Index:
		if mask&ValueProjections != 0 {
			return x.X, true
		}
	case *ssa.MakeInterface:
		if mask&Interfaces != 0 {
			return x.X, true
		}
	case *ssa.ChangeInterface:
		if mask&Interfaces != 0 {
			return x.X, true
		}
	case *ssa.TypeAssert:
		if mask&Interfaces != 0 {
			return x.X, true
		}
	case *ssa.UnOp:
		if mask&Deref != 0 && x.Op == token.MUL {
			return x.X, true
		}
	}
	return nil, false
}
