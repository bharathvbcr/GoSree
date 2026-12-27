// Package ssautil provides shared SSA traversal and root-resolution helpers
// used across GoSree analysis passes.
package ssautil

import (
	"go/token"
	"go/types"

	"golang.org/x/tools/go/ssa"
)

// DefaultGlobalWalkBudget is the default maximum number of SSA values that
// GlobalRoot may visit in a single walk before stopping and reporting cut=true.
const DefaultGlobalWalkBudget = 4096

// ForEachInstr invokes f for every instruction in fn in basic-block order.
// If fn is nil, ForEachInstr is a no-op.
func ForEachInstr(fn *ssa.Function, f func(ssa.Instruction)) {
	if fn == nil {
		return
	}
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			f(ins)
		}
	}
}

// IndexIn returns the index of ins within its enclosing basic block, or -1 if
// ins is nil, has no enclosing block, or is not present in its block.
func IndexIn(ins ssa.Instruction) int {
	if ins == nil || ins.Block() == nil {
		return -1
	}
	for i, x := range ins.Block().Instrs {
		if x == ins {
			return i
		}
	}
	return -1
}

// Dominates reports whether a runs strictly before b on every path to b in the
// same function. It returns false if either instruction is nil, lacks an
// enclosing basic block or parent function, or belongs to a different function.
func Dominates(a, b ssa.Instruction) bool {
	if a == nil || b == nil {
		return false
	}
	ab, bb := a.Block(), b.Block()
	if ab == nil || bb == nil {
		return false
	}
	if ab.Parent() == nil || ab.Parent() != bb.Parent() {
		return false
	}
	if ab == bb {
		ai, bi := IndexIn(a), IndexIn(b)
		return ai >= 0 && bi >= 0 && ai < bi
	}
	return ab.Dominates(bb)
}

// ReachableAfter returns a predicate reporting whether target can execute
// strictly after start on some path in the same function's CFG (including
// later iterations of a loop containing start). If start is nil, lacks an
// enclosing basic block or parent function, or is not present in its block,
// the returned predicate always returns false.
func ReachableAfter(start ssa.Instruction) func(ssa.Instruction) bool {
	if start == nil || start.Block() == nil {
		return func(ssa.Instruction) bool { return false }
	}
	sb := start.Block()
	fn := sb.Parent()
	if fn == nil {
		return func(ssa.Instruction) bool { return false }
	}
	sIdx := IndexIn(start)
	if sIdx < 0 {
		return func(ssa.Instruction) bool { return false }
	}

	seen := make([]bool, len(fn.Blocks))
	var stackBuf [16]*ssa.BasicBlock
	stack := stackBuf[:0]
	for _, succ := range sb.Succs {
		if succ != nil && succ.Index >= 0 && succ.Index < len(seen) && !seen[succ.Index] {
			seen[succ.Index] = true
			stack = append(stack, succ)
		}
	}
	for len(stack) > 0 {
		b := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, succ := range b.Succs {
			if succ != nil && succ.Index >= 0 && succ.Index < len(seen) && !seen[succ.Index] {
				seen[succ.Index] = true
				stack = append(stack, succ)
			}
		}
	}

	return func(target ssa.Instruction) bool {
		if target == nil || target.Block() == nil {
			return false
		}
		tb := target.Block()
		if tb.Parent() != fn {
			return false
		}
		if tb.Index >= 0 && tb.Index < len(seen) && seen[tb.Index] {
			return true
		}
		if tb == sb {
			tIdx := IndexIn(target)
			return tIdx >= 0 && tIdx > sIdx
		}
		return false
	}
}

// anyString is the constraint interface{ ~string }.
var anyString = types.NewInterfaceType(nil, []types.Type{
	types.NewUnion([]*types.Term{types.NewTerm(true, types.Typ[types.String])}),
}).Complete()

// ConvertsString reports whether x converts a string, whatever types the
// function is instantiated with. A string's bytes are immutable, so such a
// conversion copies them: a write to its result never reaches the operand.
func ConvertsString(x *ssa.MultiConvert) bool {
	t := x.X.Type()
	return t != nil && types.Satisfies(t, anyString)
}

// GlobalRoot follows field, index, map lookup, tuple extract, slice, conversion,
// interface, phi, local cell store, and getter call steps back to a package variable.
// If budget <= 0, DefaultGlobalWalkBudget is used.
//
// It returns the resolved global, whether a global was found, and whether the
// walk exhausted its value budget before finishing.
func GlobalRoot(v ssa.Value, budget int) (global *ssa.Global, found bool, cut bool) {
	o, ok, cut := GlobalOriginOf(v, budget, nil)
	return o.Global, ok, cut
}

// GlobalRootNoElems is GlobalRoot without the steps through map lookups and the results of a call or
// type assertion with more than one.
func GlobalRootNoElems(v ssa.Value, budget int) (global *ssa.Global, found bool, cut bool) {
	if budget <= 0 {
		budget = DefaultGlobalWalkBudget
	}
	w := globalWalk{seen: map[walkKey]bool{}, budget: budget, noElems: true}
	o, ok := w.root(v, walkState{})
	return o.Global, ok, w.cut
}

// GlobalOrigin is where a walk back to a package variable ended: at the variable itself, or at a
// function without a body here that returns memory of one. Exactly one of Global and Getter is set.
type GlobalOrigin struct {
	Global *ssa.Global
	Getter *ssa.Function
	// Elem says that the walk came through a map lookup: what it started from is an element of a map
	// that the variable holds, or memory reached from one. Only GlobalOriginsOf sets it.
	Elem bool
}

// GlobalOriginOf is GlobalRoot for a caller that also knows functions of other packages: returnsGlobal
// says whether result k of fn, which has no body here, is memory of a package variable. A nil
// returnsGlobal ends the walk at every such function.
func GlobalOriginOf(v ssa.Value, budget int, returnsGlobal func(fn *ssa.Function, k int) bool) (origin GlobalOrigin, found bool, cut bool) {
	if budget <= 0 {
		budget = DefaultGlobalWalkBudget
	}
	w := globalWalk{seen: map[walkKey]bool{}, budget: budget}
	if returnsGlobal != nil {
		w.returnsGlobal = func(fn *ssa.Function, k, _ int, _ func(int) bool) (bool, []int) { return returnsGlobal(fn, k), nil }
	}
	o, ok := w.root(v, walkState{})
	return o, ok, w.cut
}

// OriginOptions is what a caller of GlobalOriginsOf and GlobalRootsNoElems knows besides the value.
type OriginOptions struct {
	// Budget is the number of values the walk may visit; DefaultGlobalWalkBudget if it is not positive.
	Budget int
	// Returns says of result k of fn, which has no body here, whether it is memory of a package variable:
	// the result itself for field < 0, or what that field of it, or of what it points to, holds.
	// nonNil says of an argument of the call whether it is known not to be nil. If the result is not such
	// memory because of that, args are the arguments it may be instead. A nil Returns ends the walk at
	// every such function.
	Returns func(fn *ssa.Function, k, field int, nonNil func(i int) bool) (global bool, args []int)
	// Last ends the walk at the first variable it holds for. A nil Last holds for none.
	Last func(GlobalOrigin) bool
	// Taken says of the read of an element of a map or a slice that the element is taken out of it
	// before at, which is nil for the return of the function that reads it.
	Taken func(elem ssa.Value, at ssa.Instruction) bool
	// Stores says whether argument i of a call, the address of a local struct or of a field of one, may be stored
	// to by it. A nil Stores says yes.
	Stores func(call *ssa.CallCommon, i int) bool
	// At is the instruction that uses the value, or nil if it is not known.
	At ssa.Instruction
	// Field, if positive, asks only about what field Field-1 of the value, a struct, holds.
	Field int
	// NonNil are parameters of the function around the value that are taken not to be nil.
	NonNil []*ssa.Parameter
}

// GlobalOriginsOf is GlobalOriginOf for all the package variables that v may be memory of, in the order they are
// met: pick returns over[k] or def. The walk ends at the first one that o.Last holds for, which is then the
// last of found.
//
// It leaves out what GlobalOriginOf does not tell apart: a field of a local struct that was given a new
// value after the struct was copied from a variable (originstate.go), an element that was taken out of its
// container (o.Taken), and what a function returns only for a nil argument where the argument is not nil.
func GlobalOriginsOf(v ssa.Value, o OriginOptions) (found []GlobalOrigin, cut bool) {
	w := newOriginWalk(o)
	if o.At == nil || !w.needsNil(walkState{}, o.At.Block()) {
		w.root(v, walkState{field: o.Field})
	}
	return w.found, w.cut
}

// GlobalRootsNoElems is GlobalOriginsOf with the steps of GlobalRootNoElems.
func GlobalRootsNoElems(v ssa.Value, o OriginOptions) (found []*ssa.Global, cut bool) {
	w := newOriginWalk(o)
	w.noElems = true
	w.root(v, walkState{field: o.Field})
	for _, o := range w.found {
		found = append(found, o.Global)
	}
	return found, w.cut
}

func newOriginWalk(o OriginOptions) *globalWalk {
	w := &globalWalk{
		seen: map[walkKey]bool{}, budget: o.Budget, returnsGlobal: o.Returns,
		all: true, last: o.Last, taken: o.Taken, stores: o.Stores, use: o.At,
	}
	if w.budget <= 0 {
		w.budget = DefaultGlobalWalkBudget
	}
	if len(o.NonNil) > 0 {
		w.nonNil = map[*ssa.Call][]*ssa.Parameter{nil: o.NonNil}
	}
	return w
}

type globalWalk struct {
	seen   map[walkKey]bool
	budget int
	cut    bool

	noElems       bool // GlobalRootNoElems
	oneOfSeveral  bool // the walk went through one of several results
	returnsGlobal func(fn *ssa.Function, k, field int, nonNil func(int) bool) (bool, []int)

	all     bool // go on after a package variable is found, and collect them in found; see GlobalOriginsOf
	last    func(GlobalOrigin) bool
	taken   func(elem ssa.Value, at ssa.Instruction) bool
	stores  func(call *ssa.CallCommon, i int) bool
	use     ssa.Instruction
	nonNil  map[*ssa.Call][]*ssa.Parameter // of the function called there; at nil, of the one the walk starts in
	found   []GlobalOrigin
	inFound map[GlobalOrigin]bool
}

// at is what root returns when it has come to o.
func (w *globalWalk) at(o GlobalOrigin) (GlobalOrigin, bool) {
	if !w.all {
		return o, true
	}
	if w.inFound[o] {
		return GlobalOrigin{}, false
	}
	if w.inFound == nil {
		w.inFound = map[GlobalOrigin]bool{}
	}
	w.inFound[o] = true
	w.found = append(w.found, o)
	return o, w.last != nil && w.last(o)
}

func (w *globalWalk) root(v ssa.Value, s walkState) (GlobalOrigin, bool) {
	for {
		if v == nil || w.seen[walkKey{v, walkState{elem: s.elem, call: s.call}}] || w.seen[walkKey{v, s}] {
			return GlobalOrigin{}, false
		}
		if len(w.seen) >= w.budget {
			w.cut = true
			return GlobalOrigin{}, false
		}
		w.seen[walkKey{v, s}] = true
		switch x := v.(type) {
		case *ssa.Global:
			// f returns ErrClosed or a new *PathError, and the caller writes to the error where it
			// is a *PathError. That is never the sentinel.
			if w.oneOfSeveral && types.Identical(types.Unalias(x.Type().(*types.Pointer).Elem()), types.Universe.Lookup("error").Type()) {
				return GlobalOrigin{}, false
			}
			return w.at(GlobalOrigin{Global: x, Elem: s.elem})
		case *ssa.FieldAddr:
			v, s = x.X, w.inField(s, x.Field)
		case *ssa.IndexAddr:
			v, s = x.X, s.whole()
		case *ssa.Field:
			v, s = x.X, w.inField(s, x.Field)
		case *ssa.Index:
			v, s = x.X, s.whole()
		case *ssa.Lookup:
			if w.noElems || isPlain(x.Type()) {
				return GlobalOrigin{}, false
			}
			if w.isTaken(x) {
				return GlobalOrigin{}, false
			}
			v, s = x.X, w.inElem(s)
		case *ssa.Extract:
			if w.noElems || isPlain(x.Type()) {
				return GlobalOrigin{}, false
			}
			w.oneOfSeveral = true
			switch t := x.Tuple.(type) {
			case *ssa.Call:
				return w.callResult(t, x.Index, s)
			case *ssa.Lookup:
				if x.Index != 0 {
					return GlobalOrigin{}, false
				}
				if w.isTaken(t) {
					return GlobalOrigin{}, false
				}
				v, s = t.X, w.inElem(s)
			case *ssa.TypeAssert:
				if x.Index != 0 {
					return GlobalOrigin{}, false
				}
				v, s = t.X, s.whole()
			default:
				return GlobalOrigin{}, false
			}
		case *ssa.Slice:
			v, s = x.X, s.whole()
		case *ssa.ChangeType:
			v = x.X
		case *ssa.Convert:
			v, s = x.X, s.whole()
		case *ssa.MakeInterface:
			v, s = x.X, s.whole()
		case *ssa.ChangeInterface:
			v, s = x.X, s.whole()
		case *ssa.TypeAssert:
			v, s = x.X, s.whole()
		case *ssa.SliceToArrayPointer:
			v, s = x.X, s.whole()
		case *ssa.MultiConvert:
			if ConvertsString(x) {
				return GlobalOrigin{}, false
			}
			v, s = x.X, s.whole()
		case *ssa.Phi:
			for i, e := range x.Edges {
				if w.edgeNeedsNil(s, x.Block(), i) {
					continue
				}
				if g, ok := w.root(e, s); ok {
					return g, true
				}
			}
			return GlobalOrigin{}, false
		case *ssa.UnOp:
			if x.Op != token.MUL {
				return GlobalOrigin{}, false
			}
			if w.isTaken(x) {
				return GlobalOrigin{}, false
			}
			// What a local cell holds is what is stored in it: anywhere in it for a load of all of
			// it, and in the field or as a whole for a load of one field.
			var alloc *ssa.Alloc
			field := -1
			if a, ok := x.X.(*ssa.Alloc); ok {
				alloc = a
			} else if fa, ok := x.X.(*ssa.FieldAddr); ok {
				alloc, _ = fa.X.(*ssa.Alloc)
				field = fa.Field
			}
			if alloc != nil && w.all {
				stores := w.storesInto(alloc, field, s.field-1, x)
				for _, d := range stores {
					if w.needsNil(s, d.store.Block()) {
						continue
					}
					in := s
					in.field = d.field + 1
					if g, ok := w.root(d.store.Val, in); ok {
						return g, true
					}
				}
			} else if alloc != nil && alloc.Referrers() != nil {
				for _, ref := range *alloc.Referrers() {
					if st, ok := ref.(*ssa.Store); ok && st.Addr == alloc {
						if g, ok := w.root(st.Val, s); ok {
							return g, true
						}
					}
					if fa, ok := ref.(*ssa.FieldAddr); ok && fa.Referrers() != nil && (field < 0 || fa.Field == field) {
						for _, r2 := range *fa.Referrers() {
							if st, ok := r2.(*ssa.Store); ok && st.Addr == fa {
								if g, ok := w.root(st.Val, s); ok {
									return g, true
								}
							}
						}
					}
					if ia, ok := ref.(*ssa.IndexAddr); ok && ia.Referrers() != nil {
						for _, r2 := range *ia.Referrers() {
							if st, ok := r2.(*ssa.Store); ok && st.Addr == ia {
								if g, ok := w.root(st.Val, s); ok {
									return g, true
								}
							}
						}
					}
				}
			}
			if fa, ok := x.X.(*ssa.FieldAddr); ok && w.all {
				v, s = fa.X, w.inField(s, fa.Field) // the field of what fa.X points to
				continue
			}
			v, s = x.X, s.whole()
		case *ssa.Call:
			if x.Call.Signature().Results().Len() != 1 {
				return GlobalOrigin{}, false
			}
			return w.callResult(x, 0, s)
		default:
			return GlobalOrigin{}, false
		}
	}
}

// isPlain reports whether a value of type t is a copy that leads to no memory: a number, a string, a bool.
func isPlain(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Kind() != types.UnsafePointer
}

func (w *globalWalk) callResult(call *ssa.Call, idx int, s walkState) (GlobalOrigin, bool) {
	callee := call.Call.StaticCallee()
	if callee == nil {
		return GlobalOrigin{}, false
	}
	args := call.Call.Args
	if len(callee.Blocks) == 0 {
		if w.returnsGlobal == nil {
			return GlobalOrigin{}, false
		}
		global, instead := w.returnsGlobal(callee, idx, s.field-1, func(i int) bool { return i < len(args) && neverNil(args[i]) })
		if global {
			return w.at(GlobalOrigin{Getter: callee, Elem: s.elem})
		}
		for _, i := range instead {
			if g, ok := w.argument(args[i], s); ok {
				return g, true
			}
		}
		return GlobalOrigin{}, false
	}
	in := walkState{field: s.field, elem: s.elem, call: w.nonNilCall(call, callee)}
	for _, b := range callee.Blocks {
		for _, ins := range b.Instrs {
			ret, ok := ins.(*ssa.Return)
			if !ok || idx < 0 || idx >= len(ret.Results) || w.needsNil(in, b) {
				continue
			}
			if g, ok := w.root(ret.Results[idx], in); ok {
				return g, true
			}
			index := elemParamRootIndex
			if w.noElems {
				index = ParamRootIndex
			}
			if pi := index(ret.Results[idx], callee); pi >= 0 && pi < len(args) {
				out := s.whole()
				if ret.Results[idx] == ssa.Value(callee.Params[pi]) {
					out = s
				} else if elem := lookupOf(ret.Results[idx]); elem != nil {
					if w.isTaken(elem) {
						continue
					}
					out = w.inElem(s)
				}
				if g, ok := w.root(args[pi], out); ok {
					return g, true
				}
			}
		}
	}
	return GlobalOrigin{}, false
}

// ParamRootIndex returns the index of the parameter of callee that v is, or is
// memory reached from via projections and conversions, or -1 if none.
func ParamRootIndex(v ssa.Value, callee *ssa.Function) int {
	for {
		for i, p := range callee.Params {
			if v == p {
				return i
			}
		}
		switch x := v.(type) {
		case *ssa.FieldAddr:
			v = x.X
		case *ssa.IndexAddr:
			v = x.X
		case *ssa.Slice:
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		case *ssa.Convert:
			v = x.X
		case *ssa.SliceToArrayPointer:
			v = x.X
		case *ssa.MultiConvert:
			if ConvertsString(x) {
				return -1
			}
			v = x.X
		default:
			return -1
		}
	}
}

// elemParamRootIndex is ParamRootIndex, and also goes from an element a map lookup returns, with or without
// its ok, to the map: func(m map[K]*V, k K) (*V, bool) { v, ok := m[k]; return v, ok }. The walk back to a
// package variable asks it. ParamRootIndex must not do so, nor follow loads: those who ask it about borrows
// mean the parameter itself, and a copy of an element or of a field is not the borrowed memory.
func elemParamRootIndex(v ssa.Value, callee *ssa.Function) int {
	if isPlain(v.Type()) {
		return -1
	}
	if x, ok := v.(*ssa.Extract); ok && x.Index == 0 {
		v = x.Tuple
	}
	if x, ok := v.(*ssa.Lookup); ok {
		v = x.X
	}
	return ParamRootIndex(v, callee)
}
