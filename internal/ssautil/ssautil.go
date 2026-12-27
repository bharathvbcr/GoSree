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
	o, ok := w.root(v, walkState{})
	return o, ok, w.cut
}

// OriginOptions is what a caller of GlobalOriginsOf and GlobalRootsNoElems knows besides the value.
type OriginOptions struct {
	// Budget is the number of values the walk may visit; DefaultGlobalWalkBudget if it is not positive.
	Budget int
	// Deep says that the question is also about memory that is reached from the value by a pointer in it.
	Deep bool
	// ReturnsGlobal and MayHold are as for GlobalOriginOf.
	ReturnsGlobal func(fn *ssa.Function, k int) bool
	MayHold       func(g *ssa.Global, t types.Type) bool
	// Last ends the walk at the first variable it holds for. A nil Last holds for none.
	Last func(GlobalOrigin) bool
	Private
}

// GlobalOriginsOf is GlobalOriginOf for all the package variables that v may be memory of, in the order they are
// met: pick returns over[k] or def. found has the one GlobalOriginOf finds first, unless the memory is known to be
// private (private.go). The walk ends at the first one that o.Last holds for, which is then the last of found.
func GlobalOriginsOf(v ssa.Value, o OriginOptions) (found []GlobalOrigin, cut bool) {
	w := newOriginWalk(o)
	w.root(v, walkState{deep: o.Deep})
	return w.found, w.cut
}

// GlobalRootsNoElems is GlobalOriginsOf with the steps of GlobalRootNoElems.
func GlobalRootsNoElems(v ssa.Value, o OriginOptions) (found []*ssa.Global, cut bool) {
	w := newOriginWalk(o)
	w.noElems = true
	w.root(v, walkState{deep: o.Deep})
	for _, o := range w.found {
		found = append(found, o.Global)
	}
	return found, w.cut
}

func newOriginWalk(o OriginOptions) *globalWalk {
	w := &globalWalk{
		budget: o.Budget, returnsGlobal: o.ReturnsGlobal, mayHold: o.MayHold, all: true, last: o.Last, private: o.Private,
	}
	if w.budget <= 0 {
		w.budget = DefaultGlobalWalkBudget
	}
	return w
}

// walkState is what globalWalk knows about the value it is at besides the value.
type walkState struct {
	// as is nil, or the type that an assertion on the way found the interface value to hold: where it was made from a
	// value of another type, the assertion failed and it is not what was written.
	as types.Type
	// deep says that the walk is about memory that a pointer in the memory of the value leads to, or may be.
	deep bool
	// elem says that the walk came through a map lookup.
	elem bool
}

// globalVisits are the values a walk came to, each with the states it was in there. Most have one, and more is only
// in the second map.
type globalVisits struct {
	first map[ssa.Value]walkState
	more  map[globalVisit]bool
}

type globalVisit struct {
	v ssa.Value
	s walkState
}

// has reports whether a walk from v in state s finds nothing new. One that asked for no type found all there is.
func (g *globalVisits) has(v ssa.Value, s walkState) bool {
	any := s
	any.as = nil
	t, ok := g.first[v]
	return ok && (t == s || t == any || g.more[globalVisit{v, s}] || g.more[globalVisit{v, any}])
}

func (g *globalVisits) add(v ssa.Value, s walkState) {
	if g.first == nil {
		g.first = map[ssa.Value]walkState{}
	}
	if _, ok := g.first[v]; !ok {
		g.first[v] = s
		return
	}
	if g.more == nil {
		g.more = map[globalVisit]bool{}
	}
	g.more[globalVisit{v, s}] = true
}

func (g *globalVisits) len() int { return len(g.first) + len(g.more) }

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
	private Private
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

// root follows v back.
func (w *globalWalk) root(v ssa.Value, s walkState) (GlobalOrigin, bool) {
	for {
		if !w.all {
			s.deep, s.elem = false, false
		}
		if v != nil && s.as != nil && !types.IsInterface(v.Type()) {
			s.as = nil
		}
		if v == nil || w.seen.has(v, s) {
			return GlobalOrigin{}, false
		}
		if w.seen.len() >= w.budget {
			w.cut = true
			return GlobalOrigin{}, false
		}
		w.seen.add(v, s)
		switch x := v.(type) {
		case *ssa.Global:
			// f returns ErrClosed or a new *PathError, and the caller writes to the error where it
			// is a *PathError. That is never the sentinel.
			if w.oneOfSeveral && types.Identical(types.Unalias(x.Type().(*types.Pointer).Elem()), types.Universe.Lookup("error").Type()) {
				return GlobalOrigin{}, false
			}
			return w.at(GlobalOrigin{Global: x, Elem: s.elem})
		case *ssa.FieldAddr:
			v = x.X
		case *ssa.IndexAddr:
			v = x.X
		case *ssa.Field:
			if w.all && w.private.field(x.X, x.Field, s.deep) {
				return GlobalOrigin{}, false
			}
			v = x.X
		case *ssa.Index:
			v = x.X
		case *ssa.Lookup:
			if w.noElems || isPlain(x.Type()) {
				return GlobalOrigin{}, false
			}
			v, s = x.X, walkState{deep: true, elem: true}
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
				v, s = t.X, walkState{deep: true, elem: true}
			case *ssa.TypeAssert:
				if x.Index != 0 {
					return GlobalOrigin{}, false
				}
				v, s.as = t.X, w.asserted(t, s.as)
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
			if s.as != nil && !mayBe(x.X.Type(), s.as) {
				return GlobalOrigin{}, false
			}
			v = x.X
		case *ssa.ChangeInterface:
			v = x.X
		case *ssa.TypeAssert:
			v, s.as = x.X, w.asserted(x, s.as)
		case *ssa.SliceToArrayPointer:
			v = x.X
		case *ssa.MultiConvert:
			if ConvertsString(x) {
				return GlobalOrigin{}, false
			}
			v = x.X
		case *ssa.Phi:
			for _, e := range x.Edges {
				if g, ok := w.root(e, s); ok {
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
				in := s
				if !types.Identical(val.Type(), x.Type()) {
					in.as = nil // what is loaded is a part of it
				}
				return w.root(val, in)
			}
			var alloc *ssa.Alloc
			field := -1
			if a, ok := x.X.(*ssa.Alloc); ok {
				alloc = a
			} else if fa, ok := x.X.(*ssa.FieldAddr); ok {
				alloc, _ = fa.X.(*ssa.Alloc)
				field = fa.Field
			}
			if w.all && alloc != nil && field >= 0 && w.private.fieldAt(alloc, field, x, s.deep) {
				return GlobalOrigin{}, false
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
			if g, ok := x.X.(*ssa.Global); ok && s.as != nil && !types.IsInterface(s.as) && w.mayHold != nil && !w.mayHold(g, s.as) {
				return GlobalOrigin{}, false
			}
			v = x.X
			if alloc == nil {
				s.deep = true
			}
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

func (w *globalWalk) callResult(call *ssa.Call, idx int, s walkState) (GlobalOrigin, bool) {
	callee := call.Call.StaticCallee()
	if callee == nil {
		return GlobalOrigin{}, false
	}
	if w.all && !s.deep {
		if arg := w.private.givenBack(call, callee, idx); arg != nil {
			return w.root(arg, s)
		}
	}
	if len(callee.Blocks) == 0 {
		if w.returnsGlobal != nil && w.returnsGlobal(callee, idx) {
			return w.at(GlobalOrigin{Getter: callee, Elem: s.elem})
		}
		return GlobalOrigin{}, false
	}
	for _, b := range callee.Blocks {
		for _, ins := range b.Instrs {
			ret, ok := ins.(*ssa.Return)
			if !ok || idx < 0 || idx >= len(ret.Results) {
				continue
			}
			if g, ok := w.root(ret.Results[idx], s); ok {
				return g, true
			}
			index := elemParamRootIndex
			if w.noElems {
				index = ParamRootIndex
			}
			if pi := index(ret.Results[idx], callee); pi >= 0 && pi < len(call.Call.Args) {
				in := s
				if ret.Results[idx] != ssa.Value(callee.Params[pi]) {
					in = walkState{deep: true, elem: s.elem || lookedUp(ret.Results[idx])} // memory reached from the argument
				}
				if g, ok := w.root(call.Call.Args[pi], in); ok {
					return g, true
				}
			}
		}
	}
	return GlobalOrigin{}, false
}

// lookedUp reports whether v is the result of a map lookup.
func lookedUp(v ssa.Value) bool {
	if x, ok := v.(*ssa.Extract); ok {
		v = x.Tuple
	}
	_, ok := v.(*ssa.Lookup)
	return ok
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
