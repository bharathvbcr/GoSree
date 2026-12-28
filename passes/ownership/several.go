package ownership

import (
	"go/constant"
	"go/token"
	"go/types"
	"slices"
	"unicode/utf8"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// Whether there are two or more of something, for a function that is run that many times (certainRunsIn). A count, a whole
// number, is that only if it is on the list in count: every other may be one, and nothing is reported. A list, which is
// anything that has a length, is that unless it is on the list in small: a function that writes the same memory for each
// element of a list only waits for a second element to race.

// severalAsk is one question about how many there are of something.
type severalAsk struct {
	st *state
	// inHelper: a count that is a parameter is taken to be several. It is asked about where the function is called.
	inHelper bool
	known    map[ssa.Value]bool // the answers
}

func (st *state) newSeveral(inHelper bool) *severalAsk {
	return &severalAsk{st: st, inHelper: inHelper, known: map[ssa.Value]bool{}}
}

// argMayBeOne reports whether v, an argument of a helper, is a count that may be one or a small list.
func (a *severalAsk) argMayBeOne(v ssa.Value) bool {
	t := v.Type()
	return (isInteger(t) && !isNamedIn(t, "time", "Duration") || hasLength(t)) && !a.of(v)
}

func isInteger(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&types.IsInteger != 0
}

// hasLength reports whether t is a type that len takes.
func hasLength(t types.Type) bool {
	switch u := t.Underlying().(type) {
	case *types.Slice, *types.Array, *types.Map, *types.Chan:
		return true
	case *types.Basic:
		return u.Info()&types.IsString != 0
	case *types.Pointer:
		_, ok := u.Elem().Underlying().(*types.Array)
		return ok
	case *types.Interface:
		p, ok := types.Unalias(t).(*types.TypeParam)
		if !ok {
			return false
		}
		// The first type that a type parameter may be says it for all.
		c := p.Constraint().Underlying().(*types.Interface)
		for i := range c.NumEmbeddeds() {
			e := c.EmbeddedType(i)
			if union, ok := e.(*types.Union); ok {
				e = union.Term(0).Type()
			}
			if _, again := e.Underlying().(*types.Interface); !again && hasLength(e) {
				return true
			}
		}
	}
	return false
}

// of reports whether v, a count or a list, is several.
func (a *severalAsk) of(v ssa.Value) bool {
	if known, ok := a.known[v]; ok {
		return known
	}
	a.known[v] = true // for what a loop makes of it
	if hasLength(v.Type()) {
		w := smallWalk{st: a.st, seen: map[ssa.Value]bool{}}
		a.known[v] = !w.small(v)
	} else {
		a.known[v] = a.count(v)
	}
	return a.known[v]
}

func (a *severalAsk) all(vs []ssa.Value) bool {
	return !slices.ContainsFunc(vs, func(v ssa.Value) bool { return !a.of(v) })
}

func (a *severalAsk) count(v ssa.Value) bool {
	switch x := v.(type) {
	case *ssa.Const:
		n, ok := constInt(x)
		return ok && n >= 2
	case *ssa.Parameter:
		return a.inHelper && x.Parent().Parent() == nil
	case *ssa.Phi:
		return a.all(x.Edges)
	case *ssa.ChangeType:
		return a.of(x.X)
	case *ssa.Convert:
		return isInteger(x.X.Type()) && a.of(x.X)
	case *ssa.UnOp:
		return x.Op == token.MUL && a.variable(x)
	case *ssa.BinOp:
		if n, ok := constInt(x.Y); ok && x.Op == token.ADD && n > 0 {
			return a.of(x.X)
		}
		return (x.Op == token.ADD || x.Op == token.MUL) && a.of(x.X) && a.of(x.Y)
	case *ssa.Call:
		if b, ok := x.Call.Value.(*ssa.Builtin); ok {
			switch b.Name() {
			case "len", "cap", "min", "max":
				return a.all(x.Call.Args)
			}
			return false
		}
		if obj := ssaFuncObj(x.Call.StaticCallee()); obj != nil {
			return obj.FullName() == "runtime.NumCPU" || obj.FullName() == "runtime.GOMAXPROCS"
		}
	}
	return false
}

// constInt returns the value of v if it is a constant whole number that fits: ssa.Const.Int64 panics for a string.
func constInt(v ssa.Value) (int64, bool) {
	c, ok := v.(*ssa.Const)
	if !ok || c.Value == nil || c.Value.Kind() != constant.Int {
		return 0, false
	}
	return constant.Int64Val(c.Value)
}

// variable reports whether load reads a local variable all of whose stores are several, one of them before every other use.
func (a *severalAsk) variable(load *ssa.UnOp) bool {
	cell := cellOfLoad(load)
	if cell == nil {
		return false
	}
	uses := usesOfCell(cell)
	if uses.open || slices.ContainsFunc(uses.stores, func(s *ssa.Store) bool { return !a.of(s.Val) }) {
		return false
	}
	// Before the first store it is 0.
	return slices.ContainsFunc(uses.stores, func(s *ssa.Store) bool {
		return s.Addr == cell && !slices.ContainsFunc(*cell.Referrers(), func(r ssa.Instruction) bool {
			_, debug := r.(*ssa.DebugRef)
			return !debug && r != ssa.Instruction(s) && !ssautil.Dominates(s, r)
		})
	})
}

// cellOfLoad returns the local variable that load reads, here or where a function literal captured it, or nil.
func cellOfLoad(load *ssa.UnOp) *ssa.Alloc {
	if load.Op != token.MUL {
		return nil
	}
	if fv, ok := load.X.(*ssa.FreeVar); ok {
		return cellOfFreeVar(fv)
	}
	cell, _ := load.X.(*ssa.Alloc)
	return cell
}

// smallWalk is one question whether a list is small. seen has every value that was looked at: the list is small only if
// all of them are, so one that comes again adds nothing.
type smallWalk struct {
	st   *state
	seen map[ssa.Value]bool
	cell *ssa.Alloc // the one variable whose stores are looked at
}

// small reports whether v is seen to have fewer than two elements: nil, a literal, an array type, what make makes, or a part
// that can be no longer, itself or as what a local variable is set to. What comes from anywhere else is not.
func (w *smallWalk) small(v ssa.Value) bool {
	if w.seen[v] {
		return true
	}
	w.seen[v] = true
	t := v.Type().Underlying()
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem().Underlying()
	}
	switch t := t.(type) {
	case *types.Array:
		return t.Len() < 2
	case *types.Map:
		if w.added(v) {
			return false
		}
	}
	switch x := v.(type) {
	case *ssa.Const:
		return x.Value == nil || x.Value.Kind() == constant.String && utf8.RuneCountInString(constant.StringVal(x.Value)) < 2
	case *ssa.MakeSlice:
		return belowTwo(x.Len) || belowTwo(x.Cap)
	case *ssa.MakeChan:
		return belowTwo(x.Size)
	case *ssa.MakeMap:
		return x.Reserve == nil || belowTwo(x.Reserve)
	case *ssa.Slice:
		return oneAtMost(x) || x.High == nil && w.small(x.X)
	case *ssa.ChangeType:
		return w.small(x.X)
	case *ssa.Phi:
		return !slices.ContainsFunc(x.Edges, func(e ssa.Value) bool { return !w.small(e) })
	case *ssa.UnOp:
		cell := cellOfLoad(x)
		if cell == nil || w.cell != nil && w.cell != cell {
			return false
		}
		if w.cell == cell {
			return true // its stores are being looked at
		}
		w.cell = cell
		uses := usesOfCell(cell)
		return !uses.open &&
			!slices.ContainsFunc(uses.loads, func(l *ssa.UnOp) bool { return isMap(l.Type()) && w.added(l) }) &&
			!slices.ContainsFunc(uses.stores, func(s *ssa.Store) bool { return !w.small(s.Val) })
	}
	return false
}

func belowTwo(v ssa.Value) bool {
	n, ok := constInt(v)
	return ok && n < 2
}

func isMap(t types.Type) bool {
	_, ok := t.Underlying().(*types.Map)
	return ok
}

// added reports whether something is put in the map m by this name, here or in a function that is given it, but for the one
// element of a literal.
func (w *smallWalk) added(m ssa.Value) bool {
	if m.Referrers() == nil {
		return false // nil
	}
	own := int64(0)
	made, _ := m.(*ssa.MakeMap)
	if made != nil && made.Reserve != nil {
		own, _ = constInt(made.Reserve)
	}
	return slices.ContainsFunc(*m.Referrers(), func(r ssa.Instruction) bool {
		switch x := r.(type) {
		case *ssa.MapUpdate:
			if x.Map == m && own == 1 && x.Block() == made.Block() {
				own--
				return false
			}
			return x.Map == m
		case ssa.CallInstruction:
			return w.addedBy(x.Common(), m)
		}
		return false
	})
}

// addedBy reports whether the function that c calls may write the map m, which it is given.
func (w *smallWalk) addedBy(c *ssa.CallCommon, m ssa.Value) bool {
	if _, ok := c.Value.(*ssa.Builtin); ok {
		return false
	}
	callee := c.StaticCallee()
	for i, arg := range c.Args {
		if arg == m && (callee == nil || w.st.summary(callee).writes(i)) {
			return true
		}
	}
	return false
}

// oneAtMost reports whether the bounds of x are the same but for constants less than two apart: xs[:1], xs[k:k+1],
// xs[len(xs)-1:].
func oneAtMost(x *ssa.Slice) bool {
	low, from := bound(x.Low)
	high, to := bound(x.High)
	if x.High == nil {
		p, ok := x.X.Type().Underlying().(*types.Pointer)
		if !ok {
			xs := lenOf(low)
			return xs != nil && sameNow(xs, x.X) && to-from < 2
		}
		array, ok := p.Elem().Underlying().(*types.Array)
		if !ok {
			return false // a type parameter
		}
		to = array.Len()
	}
	return to-from < 2 && (low == high || low != nil && high != nil && sameNow(low, high))
}

// bound returns a bound of a part as a value, nil for none, and the constant that is added to it.
func bound(v ssa.Value) (ssa.Value, int64) {
	plus := int64(0)
	for v != nil {
		if n, ok := constInt(v); ok {
			return nil, plus + n
		}
		b, ok := v.(*ssa.BinOp)
		if !ok {
			break
		}
		n, ok := constInt(b.Y)
		if !ok || b.Op != token.ADD && b.Op != token.SUB {
			break
		}
		if b.Op == token.SUB {
			n = -n
		}
		v, plus = b.X, plus+n
	}
	return v, plus
}

// lenOf returns xs if v is len(xs), or nil.
func lenOf(v ssa.Value) ssa.Value {
	call, ok := v.(*ssa.Call)
	if !ok {
		return nil
	}
	if b, ok := call.Call.Value.(*ssa.Builtin); !ok || b.Name() != "len" {
		return nil
	}
	return call.Call.Args[0]
}

// sameNow reports whether a and b are one value, or are loaded from one variable, field or package variable, or are the
// length of one, with nothing between them that may set it.
func sameNow(a, b ssa.Value) bool {
	first, _ := a.(ssa.Instruction)
	second, _ := b.(ssa.Instruction)
	for a != b {
		switch x := a.(type) {
		case *ssa.UnOp:
			y, ok := b.(*ssa.UnOp)
			if !ok || x.Op != token.MUL || y.Op != token.MUL {
				return false
			}
			a, b = x.X, y.X
		case *ssa.FieldAddr:
			y, ok := b.(*ssa.FieldAddr)
			if !ok || x.Field != y.Field {
				return false
			}
			a, b = x.X, y.X
		case *ssa.Call:
			xs, ys := lenOf(x), lenOf(b)
			if xs == nil || ys == nil {
				return false
			}
			a, b = xs, ys
		default:
			return false
		}
	}
	return first == second || first != nil && second != nil && nothingSetBetween(first, second)
}

// nothingSetBetween reports whether a and b are in one block, with no store and no call but of a builtin between them.
func nothingSetBetween(a, b ssa.Instruction) bool {
	if a.Block() != b.Block() {
		return false
	}
	i, j := slices.Index(a.Block().Instrs, a), slices.Index(b.Block().Instrs, b)
	return !slices.ContainsFunc(a.Block().Instrs[min(i, j):max(i, j)], func(ins ssa.Instruction) bool {
		if call, ok := ins.(ssa.CallInstruction); ok {
			_, builtin := call.Common().Value.(*ssa.Builtin)
			return !builtin
		}
		_, store := ins.(*ssa.Store)
		return store
	})
}
