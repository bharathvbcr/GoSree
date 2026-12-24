package ownership

import (
	"cmp"
	"go/constant"
	"go/token"
	"go/types"

	"golang.org/x/tools/go/ssa"
)

// Oxide place projections for Tier 2 refinement.
//
// A place identifies a memory location rooted at an SSA base value (such as an Alloc, Parameter,
// FreeVar, Global, MakeSlice, MakeMap, or call result) followed by a bounded sequence of projection
// steps:
//   - stepField:      struct field projection (base.f), distinct for f1 != f2
//   - stepDeref:      pointer / slice-backing-array dereference (*base)
//   - stepConstIndex: constant non-negative array/slice index (base[k]), distinct for k1 != k2
//   - stepWildcard:   conservative collapse of any dynamic slice/array/map index or sub-slice (base[*])
//   - stepHeader:     slice/string/interface/map header word itself (disjoint from backing elements)

type placeStepKind uint8

const (
	stepField placeStepKind = iota
	stepDeref
	stepConstIndex
	stepConstRange
	stepWildcard
	stepHeader
)

type oxideStep struct {
	kind  placeStepKind
	field int
	index int64
	high  int64 // exclusive upper bound for stepConstRange [index, high)
}

const maxPlaceDepth = 8

type place struct {
	root  ssa.Value
	steps []oxideStep
}

func (p place) valid() bool { return p.root != nil }

func (p place) appendStep(s oxideStep) place {
	if len(p.steps) >= maxPlaceDepth {
		// Truncating to prefix is strictly conservative because a prefix overlaps all extensions.
		return p
	}
	steps := make([]oxideStep, len(p.steps)+1)
	copy(steps, p.steps)
	steps[len(p.steps)] = s
	return place{root: p.root, steps: steps}
}

func (p place) withRoot(newRoot ssa.Value, prefix []oxideStep) place {
	total := len(prefix) + len(p.steps)
	if total > maxPlaceDepth {
		total = maxPlaceDepth
	}
	steps := make([]oxideStep, 0, total)
	for _, s := range prefix {
		if len(steps) >= maxPlaceDepth {
			break
		}
		steps = append(steps, s)
	}
	for _, s := range p.steps {
		if len(steps) >= maxPlaceDepth {
			break
		}
		steps = append(steps, s)
	}
	return place{root: newRoot, steps: steps}
}

func constNonNegInt(v ssa.Value) (int64, bool) {
	c, ok := v.(*ssa.Const)
	if !ok || c.Value == nil || c.Value.Kind() != constant.Int {
		return 0, false
	}
	n, ok := constant.Int64Val(c.Value)
	if !ok || n < 0 {
		return 0, false
	}
	return n, true
}

// isIndirectElem reports whether dereferencing an address of type *T yields a reference-bearing
// value whose own dereference/indexing/invocation reaches a separate heap object (e.g., *T, []T,
// map[K]V, interface, or closure/func).
func isIndirectElem(t types.Type) bool {
	p, ok := t.Underlying().(*types.Pointer)
	if !ok {
		return false
	}
	switch p.Elem().Underlying().(type) {
	case *types.Pointer, *types.Slice, *types.Map, *types.Interface, *types.Signature:
		return true
	}
	return false
}

// placeOf extracts the Oxide place projection for an SSA value.
// For a local variable or struct pointer, derivations project struct fields as stepField,
// constant non-negative indices as stepConstIndex, and dynamic indices/slices as stepWildcard.
func placeOf(v ssa.Value) (place, bool) {
	return placeOfDepth(v, 0)
}

func placeOfDepth(v ssa.Value, depth int) (place, bool) {
	if v == nil || depth > 32 {
		return place{}, false
	}
	switch x := v.(type) {
	case *ssa.FieldAddr:
		base, ok := placeOfDepth(x.X, depth+1)
		if !ok {
			return place{}, false
		}
		return base.appendStep(oxideStep{kind: stepField, field: x.Field}), true
	case *ssa.Field:
		base, ok := placeOfDepth(x.X, depth+1)
		if !ok {
			return place{}, false
		}
		p := base.appendStep(oxideStep{kind: stepField, field: x.Field})
		switch x.Type().Underlying().(type) {
		case *types.Pointer, *types.Slice, *types.Map, *types.Interface, *types.Signature:
			p = p.appendStep(oxideStep{kind: stepDeref})
		}
		return p, true
	case *ssa.IndexAddr:
		base, ok := placeOfDepth(x.X, depth+1)
		if !ok {
			return place{}, false
		}
		if idx, isConst := constNonNegInt(x.Index); isConst {
			return base.appendStep(oxideStep{kind: stepConstIndex, index: idx}), true
		}
		return base.appendStep(oxideStep{kind: stepWildcard}), true
	case *ssa.Index:
		base, ok := placeOfDepth(x.X, depth+1)
		if !ok {
			return place{}, false
		}
		if idx, isConst := constNonNegInt(x.Index); isConst {
			return base.appendStep(oxideStep{kind: stepConstIndex, index: idx}), true
		}
		return base.appendStep(oxideStep{kind: stepWildcard}), true
	case *ssa.Slice:
		base, ok := placeOfDepth(x.X, depth+1)
		if !ok {
			return place{}, false
		}
		// Constant-bound slice a[low:high] produces stepConstRange [low, high); any dynamic bound
		// conservatively collapses to wildcard elements s[*].
		low := int64(0)
		lowOK := true
		if x.Low != nil {
			low, lowOK = constNonNegInt(x.Low)
		}
		if lowOK && x.High != nil {
			if high, highOK := constNonNegInt(x.High); highOK && high >= low {
				return base.appendStep(oxideStep{kind: stepConstRange, index: low, high: high}), true
			}
		}
		return base.appendStep(oxideStep{kind: stepWildcard}), true
	case *ssa.Lookup:
		base, ok := placeOfDepth(x.X, depth+1)
		if !ok {
			return place{}, false
		}
		return base.appendStep(oxideStep{kind: stepWildcard}), true
	case *ssa.Next:
		base, ok := placeOfDepth(x.Iter, depth+1)
		if !ok {
			return place{}, false
		}
		return base.appendStep(oxideStep{kind: stepWildcard}), true
	case *ssa.Range:
		return placeOfDepth(x.X, depth+1)
	case *ssa.UnOp:
		if x.Op == token.MUL {
			base, ok := placeOfDepth(x.X, depth+1)
			if !ok {
				return place{}, false
			}
			// Loading a struct/scalar value from its Alloc cell reads the cell itself; loading a
			// pointer/slice/map from a cell produces a value whose further projections go through
			// a dereference step.
			if isIndirectElem(x.X.Type()) {
				return base.appendStep(oxideStep{kind: stepDeref}), true
			}
			return base, true
		}
		return place{root: v}, true
	case *ssa.ChangeType:
		return placeOfDepth(x.X, depth+1)
	case *ssa.MakeInterface:
		return placeOfDepth(x.X, depth+1)
	case *ssa.ChangeInterface:
		return placeOfDepth(x.X, depth+1)
	case *ssa.TypeAssert:
		return placeOfDepth(x.X, depth+1)
	case *ssa.Extract:
		if x.Index == 0 {
			switch x.Tuple.(type) {
			case *ssa.TypeAssert, *ssa.Lookup:
				return placeOfDepth(x.Tuple, depth+1)
			}
		}
		return place{root: v}, true
	case *ssa.SliceToArrayPointer:
		return placeOfDepth(x.X, depth+1)
	case *ssa.Convert:
		// string <-> []byte/[]rune conversions copy; pointer conversions preserve place.
		if _, isPtr := x.Type().Underlying().(*types.Pointer); isPtr {
			return placeOfDepth(x.X, depth+1)
		}
		return place{root: v}, true
	case *ssa.MultiConvert:
		return placeOfDepth(x.X, depth+1)
	case *ssa.Call:
		if b, ok := x.Call.Value.(*ssa.Builtin); ok && b.Name() == "ssa:wrapnilchk" && len(x.Call.Args) > 0 {
			return placeOfDepth(x.Call.Args[0], depth+1)
		}
		return place{root: v}, true
	case *ssa.Const, *ssa.Function, *ssa.Builtin:
		return place{}, false
	default:
		return place{root: v}, true
	}
}

// placesOverlap reports whether two Oxide places may refer to overlapping memory.
// Callers must only compare places whose roots may alias; if a.root != b.root and the roots are
// known distinct allocations/variables, they do not overlap.
func placesOverlap(a, b place) bool {
	if !a.valid() || !b.valid() {
		return true
	}
	if a.root != b.root {
		return false
	}
	return stepsOverlap(a.steps, b.steps)
}

func hasStepDeref(steps []oxideStep) bool {
	for _, s := range steps {
		if s.kind == stepDeref {
			return true
		}
	}
	return false
}

// stepsOverlap compares two projection paths from the same root.
// A prefix always overlaps an extension (e.g. s overlaps s.x), except that a slice header
// (stepHeader) does not overlap backing-array element accesses (stepDeref / stepConstIndex / stepWildcard).
func stepsOverlap(a, b []oxideStep) bool {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		sa, sb := a[i], b[i]
		if sa == sb {
			continue
		}
		// Distinct struct fields are disjoint unless both paths subsequently dereference
		// pointers/slices/maps stored in those fields (which may alias the same target).
		if sa.kind == stepField && sb.kind == stepField {
			return hasStepDeref(a[i+1:]) && hasStepDeref(b[i+1:])
		}
		// Distinct constant indices are disjoint unless both paths subsequently dereference.
		if sa.kind == stepConstIndex && sb.kind == stepConstIndex {
			return hasStepDeref(a[i+1:]) && hasStepDeref(b[i+1:])
		}
		// Constant index vs constant slice range [low, high).
		if sa.kind == stepConstIndex && sb.kind == stepConstRange {
			if sa.index >= sb.index && sa.index < sb.high {
				return true
			}
			return hasStepDeref(a[i+1:]) && hasStepDeref(b[i+1:])
		}
		if sb.kind == stepConstIndex && sa.kind == stepConstRange {
			if sb.index >= sa.index && sb.index < sa.high {
				return true
			}
			return hasStepDeref(a[i+1:]) && hasStepDeref(b[i+1:])
		}
		// Constant slice range vs constant slice range.
		if sa.kind == stepConstRange && sb.kind == stepConstRange {
			if sa.index < sb.high && sb.index < sa.high {
				return true
			}
			return hasStepDeref(a[i+1:]) && hasStepDeref(b[i+1:])
		}
		// Slice header vs backing-array deref/element indexing are disjoint.
		if sa.kind == stepHeader && (sb.kind == stepDeref || sb.kind == stepConstIndex || sb.kind == stepConstRange || sb.kind == stepWildcard) {
			return false
		}
		if sb.kind == stepHeader && (sa.kind == stepDeref || sa.kind == stepConstIndex || sa.kind == stepConstRange || sa.kind == stepWildcard) {
			return false
		}
		// Wildcard overlaps any index or wildcard; any other mismatch conservatively overlaps.
		return true
	}
	// If one path ends at a struct/pointer/slice cell and the other continues through stepDeref
	// into a separate pointed-to heap object (e.g., copying struct p vs writing (*p.s1).x, or
	// reading pointer field p.s1 vs writing (*p.s1).y), the cell and the dereferenced pointee are
	// distinct memory locations.
	if len(a) < len(b) {
		for _, s := range b[len(a):] {
			if s.kind == stepDeref {
				return false
			}
		}
	}
	if len(b) < len(a) {
		for _, s := range a[len(b):] {
			if s.kind == stepDeref {
				return false
			}
		}
	}
	return true
}

// comparePlace defines a deterministic total order on Oxide places using compareSSAValOrder.
func comparePlace(g *graph, a, b place) int {
	if a.root != b.root {
		if a.root == nil {
			return -1
		}
		if b.root == nil {
			return 1
		}
		return compareSSAValOrder(g, a.root, b.root)
	}
	n := len(a.steps)
	if len(b.steps) < n {
		n = len(b.steps)
	}
	for i := 0; i < n; i++ {
		if c := cmp.Compare(a.steps[i].kind, b.steps[i].kind); c != 0 {
			return c
		}
		if c := cmp.Compare(a.steps[i].field, b.steps[i].field); c != 0 {
			return c
		}
		if c := cmp.Compare(a.steps[i].index, b.steps[i].index); c != 0 {
			return c
		}
		if c := cmp.Compare(a.steps[i].high, b.steps[i].high); c != 0 {
			return c
		}
	}
	return cmp.Compare(len(a.steps), len(b.steps))
}
