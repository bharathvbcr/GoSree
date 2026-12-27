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
	o, ok, cut := GlobalOriginOf(v, budget, nil, nil)
	return o.Global, ok, cut
}

// GlobalRootNoElems is GlobalRoot without the steps through map lookups and the results of a call or
// type assertion with more than one.
func GlobalRootNoElems(v ssa.Value, budget int) (global *ssa.Global, found bool, cut bool) {
	if budget <= 0 {
		budget = DefaultGlobalWalkBudget
	}
	w := globalWalk{budget: budget, noElems: true}
	o, ok := w.root(v, nil)
	return o.Global, ok, w.cut
}

// GlobalOrigin is where a walk back to a package variable ended: at the variable itself, or at a
// function without a body here that returns memory of one. Exactly one field is set.
type GlobalOrigin struct {
	Global *ssa.Global
	Getter *ssa.Function
}

// GlobalOriginOf is GlobalRoot for a caller that also knows functions of other packages: returnsGlobal
// says whether result k of fn, which has no body here, is memory of a package variable. A nil
// returnsGlobal ends the walk at every such function. mayHold says whether a value of the type t, which is
// no interface, may be what the interface variable g holds; a nil mayHold says yes.
func GlobalOriginOf(v ssa.Value, budget int, returnsGlobal func(fn *ssa.Function, k int) bool, mayHold func(g *ssa.Global, t types.Type) bool) (origin GlobalOrigin, found bool, cut bool) {
	if budget <= 0 {
		budget = DefaultGlobalWalkBudget
	}
	w := globalWalk{
		budget:        budget,
		returnsGlobal: returnsGlobal,
		mayHold:       mayHold,
	}
	o, ok := w.root(v, nil)
	return o, ok, w.cut
}

// GlobalOriginsOf is GlobalOriginOf for all the package variables that v may be memory of, in the order they are
// met: pick returns over[k] or def. found is not empty where GlobalOriginOf finds one, and has that one first.
// The walk ends at the first one that last holds for, which is then the last of found. A nil last holds for none.
func GlobalOriginsOf(v ssa.Value, budget int, returnsGlobal func(fn *ssa.Function, k int) bool, mayHold func(g *ssa.Global, t types.Type) bool, last func(GlobalOrigin) bool) (found []GlobalOrigin, cut bool) {
	if budget <= 0 {
		budget = DefaultGlobalWalkBudget
	}
	w := globalWalk{budget: budget, returnsGlobal: returnsGlobal, mayHold: mayHold, all: true, last: last}
	w.root(v, nil)
	return w.found, w.cut
}

// GlobalRootsNoElems is GlobalOriginsOf with the steps of GlobalRootNoElems.
func GlobalRootsNoElems(v ssa.Value, budget int, last func(GlobalOrigin) bool) (found []*ssa.Global, cut bool) {
	if budget <= 0 {
		budget = DefaultGlobalWalkBudget
	}
	w := globalWalk{budget: budget, noElems: true, all: true, last: last}
	w.root(v, nil)
	for _, o := range w.found {
		found = append(found, o.Global)
	}
	return found, w.cut
}

// globalVisits are the values a walk came to, each with the types it was asserted to have on the way, or nil.
// Most have one, and more is only in the second map.
type globalVisits struct {
	first map[ssa.Value]types.Type
	more  map[globalVisit]bool
}

type globalVisit struct {
	v  ssa.Value
	as types.Type
}

// has reports whether a walk from v as as finds nothing new. One that asked for no type found all there is.
func (s *globalVisits) has(v ssa.Value, as types.Type) bool {
	t, ok := s.first[v]
	return ok && (t == nil || t == as || s.more[globalVisit{v, as}] || s.more[globalVisit{v, nil}])
}

func (s *globalVisits) add(v ssa.Value, as types.Type) {
	if s.first == nil {
		s.first = map[ssa.Value]types.Type{}
	}
	if _, ok := s.first[v]; !ok {
		s.first[v] = as
		return
	}
	if s.more == nil {
		s.more = map[globalVisit]bool{}
	}
	s.more[globalVisit{v, as}] = true
}

func (s *globalVisits) len() int { return len(s.first) + len(s.more) }

type globalWalk struct {
	seen   globalVisits
	types  []types.Type // the asserted types met
	budget int
	cut    bool

	noElems       bool // GlobalRootNoElems
	oneOfSeveral  bool // the walk went through one of several results
	returnsGlobal func(fn *ssa.Function, k int) bool
	mayHold       func(g *ssa.Global, t types.Type) bool

	all     bool // go on after a package variable is found, and collect them in found
	last    func(GlobalOrigin) bool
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

// root follows v back. as is nil, or the type that an assertion on the way found the interface value v to
// hold: where v was made from a value of another type, the assertion failed and v is not what was written.
func (w *globalWalk) root(v ssa.Value, as types.Type) (GlobalOrigin, bool) {
	for {
		if v != nil && as != nil && !types.IsInterface(v.Type()) {
			as = nil
		}
		if v == nil || w.seen.has(v, as) {
			return GlobalOrigin{}, false
		}
		if w.seen.len() >= w.budget {
			w.cut = true
			return GlobalOrigin{}, false
		}
		w.seen.add(v, as)
		switch x := v.(type) {
		case *ssa.Global:
			// f returns ErrClosed or a new *PathError, and the caller writes to the error where it
			// is a *PathError. That is never the sentinel.
			if w.oneOfSeveral && types.Identical(types.Unalias(x.Type().(*types.Pointer).Elem()), types.Universe.Lookup("error").Type()) {
				return GlobalOrigin{}, false
			}
			return w.at(GlobalOrigin{Global: x})
		case *ssa.FieldAddr:
			v = x.X
		case *ssa.IndexAddr:
			v = x.X
		case *ssa.Field:
			v = x.X
		case *ssa.Index:
			v = x.X
		case *ssa.Lookup:
			if w.noElems || isPlain(x.Type()) {
				return GlobalOrigin{}, false
			}
			v = x.X
		case *ssa.Extract:
			if w.noElems || isPlain(x.Type()) {
				return GlobalOrigin{}, false
			}
			w.oneOfSeveral = true
			switch t := x.Tuple.(type) {
			case *ssa.Call:
				return w.callResult(t, x.Index, as)
			case *ssa.Lookup:
				if x.Index != 0 {
					return GlobalOrigin{}, false
				}
				v = t.X
			case *ssa.TypeAssert:
				if x.Index != 0 {
					return GlobalOrigin{}, false
				}
				v, as = t.X, w.asserted(t, as)
			default:
				return GlobalOrigin{}, false
			}
		case *ssa.Slice:
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		case *ssa.Convert:
			v = x.X
		case *ssa.MakeInterface:
			if as != nil && !mayBe(x.X.Type(), as) {
				return GlobalOrigin{}, false
			}
			v = x.X
		case *ssa.ChangeInterface:
			v = x.X
		case *ssa.TypeAssert:
			v, as = x.X, w.asserted(x, as)
		case *ssa.SliceToArrayPointer:
			v = x.X
		case *ssa.MultiConvert:
			if ConvertsString(x) {
				return GlobalOrigin{}, false
			}
			v = x.X
		case *ssa.Phi:
			for _, e := range x.Edges {
				if g, ok := w.root(e, as); ok {
					return g, true
				}
			}
			return GlobalOrigin{}, false
		case *ssa.UnOp:
			if x.Op != token.MUL {
				return GlobalOrigin{}, false
			}
			// What a local cell holds is what is stored in it: anywhere in it for a load of all of
			// it, and in the field or as a whole for a load of one field.
			stored := func(val ssa.Value) (GlobalOrigin, bool) {
				if !types.Identical(val.Type(), x.Type()) {
					return w.root(val, nil) // what is loaded is a part of it
				}
				return w.root(val, as)
			}
			var alloc *ssa.Alloc
			field := -1
			if a, ok := x.X.(*ssa.Alloc); ok {
				alloc = a
			} else if fa, ok := x.X.(*ssa.FieldAddr); ok {
				alloc, _ = fa.X.(*ssa.Alloc)
				field = fa.Field
			}
			if alloc != nil && alloc.Referrers() != nil {
				for _, ref := range *alloc.Referrers() {
					if st, ok := ref.(*ssa.Store); ok && st.Addr == alloc {
						if g, ok := stored(st.Val); ok {
							return g, true
						}
					}
					if fa, ok := ref.(*ssa.FieldAddr); ok && fa.Referrers() != nil && (field < 0 || fa.Field == field) {
						for _, r2 := range *fa.Referrers() {
							if st, ok := r2.(*ssa.Store); ok && st.Addr == fa {
								if g, ok := stored(st.Val); ok {
									return g, true
								}
							}
						}
					}
					if ia, ok := ref.(*ssa.IndexAddr); ok && ia.Referrers() != nil {
						for _, r2 := range *ia.Referrers() {
							if st, ok := r2.(*ssa.Store); ok && st.Addr == ia {
								if g, ok := stored(st.Val); ok {
									return g, true
								}
							}
						}
					}
				}
			}
			if g, ok := x.X.(*ssa.Global); ok && as != nil && !types.IsInterface(as) && w.mayHold != nil && !w.mayHold(g, as) {
				return GlobalOrigin{}, false
			}
			v = x.X
		case *ssa.Call:
			if x.Call.Signature().Results().Len() != 1 {
				return GlobalOrigin{}, false
			}
			return w.callResult(x, 0, as)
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

// asserted returns what is known of the interface value that x, a value held to be of type as, asserts the
// type of. Each *T of the source is another types.Type, so it returns the first that is identical: a walk that took
// them for different ones would go over the same values again for each assertion.
func (w *globalWalk) asserted(x *ssa.TypeAssert, as types.Type) types.Type {
	if as != nil {
		return as
	}
	for _, t := range w.types {
		if types.Identical(t, x.AssertedType) {
			return t
		}
	}
	w.types = append(w.types, x.AssertedType)
	return x.AssertedType
}

// mayBe reports whether a value of type t, which is no interface, may pass an assertion to the type as. A type
// parameter may stand for anything.
func mayBe(t, as types.Type) bool {
	if i, ok := as.Underlying().(*types.Interface); ok && types.Implements(t, i) || !ok && types.Identical(t, as) {
		return true
	}
	return hasTypeParam(t, map[types.Type]bool{}) || hasTypeParam(as, map[types.Type]bool{})
}

func hasTypeParam(t types.Type, seen map[types.Type]bool) bool {
	t = types.Unalias(t)
	if seen[t] {
		return false
	}
	seen[t] = true
	switch t := t.(type) {
	case *types.TypeParam:
		return true
	case *types.Named:
		for a := range t.TypeArgs().Types() {
			if hasTypeParam(a, seen) {
				return true
			}
		}
		return false
	case *types.Basic:
		return false
	case *types.Pointer:
		return hasTypeParam(t.Elem(), seen)
	case *types.Slice:
		return hasTypeParam(t.Elem(), seen)
	case *types.Array:
		return hasTypeParam(t.Elem(), seen)
	case *types.Map:
		return hasTypeParam(t.Key(), seen) || hasTypeParam(t.Elem(), seen)
	case *types.Chan:
		return hasTypeParam(t.Elem(), seen)
	}
	return true // a struct, function or interface type written out: not looked into
}

func (w *globalWalk) callResult(call *ssa.Call, idx int, as types.Type) (GlobalOrigin, bool) {
	callee := call.Call.StaticCallee()
	if callee == nil {
		return GlobalOrigin{}, false
	}
	if len(callee.Blocks) == 0 {
		if w.returnsGlobal != nil && w.returnsGlobal(callee, idx) {
			return w.at(GlobalOrigin{Getter: callee})
		}
		return GlobalOrigin{}, false
	}
	for _, b := range callee.Blocks {
		for _, ins := range b.Instrs {
			ret, ok := ins.(*ssa.Return)
			if !ok || idx < 0 || idx >= len(ret.Results) {
				continue
			}
			if g, ok := w.root(ret.Results[idx], as); ok {
				return g, true
			}
			index := elemParamRootIndex
			if w.noElems {
				index = ParamRootIndex
			}
			if pi := index(ret.Results[idx], callee); pi >= 0 && pi < len(call.Call.Args) {
				same := as
				if ret.Results[idx] != ssa.Value(callee.Params[pi]) {
					same = nil // it is memory reached from the argument
				}
				if g, ok := w.root(call.Call.Args[pi], same); ok {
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
