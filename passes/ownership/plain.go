package ownership

import (
	"go/token"
	"go/types"

	"golang.org/x/tools/go/ssa"
)

// A function that starts a callback or waits for one (wrapper.go) may do more: read what the callback writes, run a
// hook, start a second callback. Then a race can be in what it does, and a caller that waits is not told. The
// memory gets to it in too many ways to be followed at the call: as an argument, in a struct, through a
// hook that was set long before. So such a function counts only if it is plain: if it does nothing with what it is
// given that could lead to memory of the caller.

// plain reports whether fn, apart from starting its parameter callback (nil if it only waits), does nothing with its
// parameters and receiver but use their groups, locks, values that are safe to share, and fields
// of their own that hold such a value; and calls no function value and no interface method.
func (st *state) plain(fn *ssa.Function, callback *ssa.Parameter) bool {
	key := plainKey{fn, callback}
	if is, known := st.plainFns[key]; known {
		return is
	}
	if st.plainFns == nil {
		st.plainFns = map[plainKey]bool{}
	}
	st.plainFns[key] = false // while it is computed, for a function that calls itself
	is := len(fn.Blocks) > 0
	family(fn, func(_ *ssa.Function, ins ssa.Instruction) {
		is = is && st.plainAt(fn, callback, ins)
	})
	st.plainFns[key] = is
	return is
}

type plainKey struct {
	fn       *ssa.Function
	callback *ssa.Parameter
}

func (st *state) plainAt(fn *ssa.Function, callback *ssa.Parameter, ins ssa.Instruction) bool {
	if _, dbg := ins.(*ssa.DebugRef); dbg {
		return true
	}
	if c, ok := ins.(ssa.CallInstruction); ok {
		cc := c.Common()
		_, builtin := cc.Value.(*ssa.Builtin)
		switch {
		case cc.IsInvoke():
			// Of a context, only Value leads anywhere.
			return isContext(cc.Value.Type()) && cc.Method.Name() != "Value"
		case !builtin && cc.StaticCallee() == nil:
			if root, _ := givenAs(fn, cc.Value); callback == nil || root != callback {
				return false
			}
		}
	}
	for _, op := range ins.Operands(nil) {
		if *op == nil {
			continue
		}
		root, field := givenAs(fn, *op)
		if root == nil || callback != nil && root == callback {
			continue // what is done with the callback is for startSites
		}
		if field != nil {
			if isGroup(field.Type()) || !field.Exported() && st.leadsNowhere(field.Type()) {
				continue
			}
		} else if _, captured := root.(*ssa.FreeVar); !captured && st.leadsNowhere(root.Type()) || isGroup(root.Type()) {
			continue
		}
		if !st.passedOn(ins, *op) {
			return false
		}
	}
	return true
}

// passedOn reports whether ins only selects a field of v, keeps v in a local variable, compares it or passes it to
// functions that are plain.
func (st *state) passedOn(ins ssa.Instruction, v ssa.Value) bool {
	switch x := ins.(type) {
	case *ssa.FieldAddr, *ssa.Field, *ssa.BinOp:
		return true
	case *ssa.MakeClosure:
		return makerOf(x.Fn.(*ssa.Function)) == x
	case *ssa.Store:
		return x.Val == v && setOnce(x.Addr) != nil
	case ssa.CallInstruction:
		callee := x.Common().StaticCallee()
		if isContext(v.Type()) && (callee == nil || isStdlibFunc(callee)) {
			return true // to the callback, or as in context.WithCancel
		}
		if callee == nil {
			return false
		}
		if w := st.wrapperOf(callee); w != nil {
			// It is plain, or it would have no effect. But v must not be a second callback that it starts.
			for i, a := range x.Common().Args {
				if _, starts := w.start(i); starts && a == v {
					return false
				}
			}
			return true
		}
		return len(callee.Blocks) > 0 && callee.Parent() == nil && st.plain(callee, nil)
	}
	return false
}

// givenAs returns the parameter or captured variable of fn that v is, or whose field v is, or the address of one;
// or nil. A field of a field counts as one of the first.
func givenAs(fn *ssa.Function, v ssa.Value) (root ssa.Value, field *types.Var) {
	for {
		switch x := v.(type) {
		case *ssa.Parameter:
			if x.Parent() == fn {
				return x, field
			}
			return nil, nil
		case *ssa.FreeVar:
			if x.Parent() == fn {
				return x, field
			}
			b := boundValue(x)
			if b == v {
				return x, field // not known what it is
			}
			v = b
		case *ssa.FieldAddr:
			if field == nil {
				field = x.X.Type().Underlying().(*types.Pointer).Elem().Underlying().(*types.Struct).Field(x.Field)
			}
			v = x.X
		case *ssa.Field:
			if field == nil {
				field = x.X.Type().Underlying().(*types.Struct).Field(x.Field)
			}
			v = x.X
		case *ssa.UnOp:
			if x.Op != token.MUL {
				return nil, nil
			}
			if set := setOnce(boundValue(x.X)); set != nil {
				v = set
			} else {
				v = x.X
			}
		default:
			return nil, nil
		}
	}
}

// leadsNowhere reports whether a value of type t is safe to share and gives nothing else away.
func (st *state) leadsNowhere(t types.Type) bool {
	if ch, ok := t.Underlying().(*types.Chan); ok {
		return st.cls.Shareable(ch.Elem())
	}
	if p, ok := t.(*types.Pointer); ok {
		if n, ok := types.Unalias(p.Elem()).(*types.Named); ok && n.Obj().Pkg() != nil {
			switch n.Obj().Pkg().Path() + "." + n.Obj().Name() {
			case "log.Logger", "log/slog.Logger":
				return true
			}
		}
	}
	return st.cls.Shareable(t)
}

// isGroup reports whether t is a sync.WaitGroup or an errgroup.Group, or a pointer to one.
func isGroup(t types.Type) bool {
	return isWaitGroupPtr(t) || isErrgroupPtr(t) || isWaitGroupPtr(types.NewPointer(t)) || isErrgroupPtr(types.NewPointer(t))
}

func isContext(t types.Type) bool {
	n, ok := types.Unalias(t).(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == "context" && n.Obj().Name() == "Context"
}
