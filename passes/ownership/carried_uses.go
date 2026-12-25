package ownership

import (
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// Not calling context.WithValue a transfer is only right where every use of the context it returns is
// accounted for: it stays with this goroutine, or it crosses to another one at a place where
// carriedWalk finds the value in what crosses. storedForGood reports whether some use of c's context
// is neither, as when a function that it is passed to starts a goroutine with it, or it goes into a map
// or a package variable. The value then moves at c.
func (g *graph) storedForGood(c *ssa.Call) bool {
	if r, ok := g.stored[c]; ok {
		return r
	}
	if g.stored == nil {
		g.stored = map[*ssa.Call]bool{}
	}
	g.stored[c] = false
	u := &contextUses{g: g, with: c, seen: map[ssa.Value]bool{}}
	lost := !u.accounted(c, g.fn)
	g.stored[c] = lost
	return lost
}

// keptInContext reports whether ins is a call of context.WithValue that moves nothing by itself.
func (g *graph) keptInContext(ins ssa.Instruction) bool {
	c, ok := ins.(*ssa.Call)
	return ok && c.Call.StaticCallee() != nil && contextFunc(c.Call.StaticCallee()) == "WithValue" && !g.storedForGood(c)
}

// contextStaysHere reports whether ins, in fn, is a call of context.WithValue whose context goes no
// further than this goroutine and fn's caller. The contract index asks this of each function before
// there are summaries, so a context that crosses anywhere counts as going further.
func (st *state) contextStaysHere(fn *ssa.Function, ins ssa.Instruction) bool {
	c, ok := ins.(*ssa.Call)
	if !ok || c.Call.StaticCallee() == nil || contextFunc(c.Call.StaticCallee()) != "WithValue" {
		return false
	}
	u := &contextUses{g: &graph{st: st, fn: fn}, with: c, early: true, seen: map[ssa.Value]bool{}}
	return u.accounted(c, fn)
}

// contextUses follows a context forward, in the function that makes it and in the function literals and
// functions of this package that get it. Each value is visited once.
type contextUses struct {
	g    *graph
	with *ssa.Call
	// early: there are no summaries yet, so no crossing is accounted for.
	early bool
	seen  map[ssa.Value]bool
}

// accounted reports whether every use of v, a value of fn that leads to the context, is accounted for.
func (u *contextUses) accounted(v ssa.Value, fn *ssa.Function) bool {
	if u.seen[v] {
		return true
	}
	u.seen[v] = true
	if b, ok := v.Type().Underlying().(*types.Basic); ok && b.Kind() != types.UnsafePointer {
		return true
	}
	if types.Identical(v.Type(), types.Universe.Lookup("error").Type()) {
		return true // an error does not lead to the context of the call that failed
	}
	if v.Referrers() == nil {
		return false
	}
	for _, r := range *v.Referrers() {
		if !u.use(v, r, fn) {
			return false
		}
	}
	return true
}

func (u *contextUses) use(v ssa.Value, r ssa.Instruction, fn *ssa.Function) bool {
	home := fn == u.g.fn
	switch x := r.(type) {
	case *ssa.DebugRef, *ssa.BinOp, *ssa.If:
		return true
	case *ssa.Phi, *ssa.ChangeInterface, *ssa.ChangeType, *ssa.MakeInterface, *ssa.TypeAssert, *ssa.Extract,
		*ssa.Field, *ssa.Index, *ssa.FieldAddr, *ssa.IndexAddr, *ssa.Slice, *ssa.Lookup:
		return u.accounted(r.(ssa.Value), fn)
	case *ssa.UnOp:
		return x.Op == token.MUL && u.accounted(x, fn)
	case *ssa.Store:
		if x.Addr == v {
			return true
		}
		// Into a variable or a struct that this function made.
		addr := x.Addr
		for {
			if fa, ok := addr.(*ssa.FieldAddr); ok {
				addr = fa.X
			} else if ia, ok := addr.(*ssa.IndexAddr); ok {
				addr = ia.X
			} else {
				break
			}
		}
		a, ok := addr.(*ssa.Alloc)
		return ok && u.accounted(a, fn)
	case *ssa.Send:
		return home && u.crosses(x.X)
	case *ssa.Return:
		// The caller sees the value in the context: contextLinks says so, for these results. A function
		// literal's caller may be anyone.
		if fn.Parent() != nil {
			return !home
		}
		return isContextType(v.Type()) || isRequestPtr(v.Type())
	case *ssa.MakeClosure:
		f := x.Fn.(*ssa.Function)
		for i, b := range x.Bindings {
			if b == v && !u.accounted(f.FreeVars[i], f) {
				return false
			}
		}
		return u.accounted(x, fn)
	case ssa.CallInstruction:
		return u.call(v, x, fn, home)
	}
	return false
}

// crosses reports whether carriedWalk finds the value in v, which goes to another goroutine.
func (u *contextUses) crosses(v ssa.Value) bool {
	return !u.early && u.g.carriedBy(v).seen[u.with]
}

func (u *contextUses) call(v ssa.Value, ins ssa.CallInstruction, fn *ssa.Function, home bool) bool {
	cc := ins.Common()
	_, isGo := ins.(*ssa.Go)
	st := u.g.st
	if u.early {
		st = nil
	}
	if _, spawns := spawnOfWithState(st, ins, nil); isGo || spawns {
		return home && (slices.Contains(cc.Args, v) || cc.Value == v) && u.crosses(v)
	}
	if _, ok := cc.Value.(*ssa.Builtin); ok {
		return false // append and copy: the walk back does not go through them
	}
	if cc.IsInvoke() && cc.Value == v && isContextType(v.Type()) {
		// Of the context's own methods, Value gives the value back.
		res, ok := ins.(*ssa.Call)
		return !ok || cc.Method.Name() != "Value" || u.accounted(res, fn)
	}
	callee := cc.StaticCallee()
	if callee != nil {
		if o := callee.Origin(); o != nil {
			callee = o
		}
		if len(callee.Blocks) > 0 && ssaFuncPkg(callee) == u.g.st.pass.Pkg {
			for i, a := range cc.Args {
				if a == v && !u.accounted(callee.Params[i], callee) {
					return false
				}
			}
		}
	}
	if callee == nil && !cc.IsInvoke() && cc.Value != v && !callerSupplied(cc.Value, fn, map[ssa.Value]bool{}) {
		// A function from a variable, a field or a map is this package's own, and may start a goroutine.
		if u.early {
			return false
		}
		targets, all := u.g.st.calledFunctions(fn, cc.Value)
		if !all || len(targets) == 0 {
			return false
		}
		for _, t := range targets {
			body := canonicalBodyFn(t.fn)
			if body == nil || len(body.Blocks) == 0 || len(body.Params) != len(cc.Args) {
				return false
			}
			for i, a := range cc.Args {
				if a == v && !u.accounted(body.Params[i], body) {
					return false
				}
			}
		}
	}
	if _, literal := v.(*ssa.MakeClosure); literal && cc.Value != v && callee == nil {
		return false // who runs it is not known
	}
	// The result may have the context in it, as (*http.Request).WithContext's does.
	res, ok := ins.(*ssa.Call)
	if !ok || res.Referrers() == nil || cc.Signature().Results().Len() == 0 {
		return true
	}
	return u.accounted(res, fn)
}

// callerSupplied reports whether the function value v, in fn, can only be one that fn's caller, or the
// caller of the function around it, passed in: a callback, like the next handler of a middleware. It
// is taken to be done with its arguments when it returns, as a call through an interface is.
func callerSupplied(v ssa.Value, fn *ssa.Function, seen map[ssa.Value]bool) bool {
	if seen[v] {
		return true
	}
	seen[v] = true
	switch x := v.(type) {
	case *ssa.Parameter:
		return true
	case *ssa.ChangeType:
		return callerSupplied(x.X, fn, seen)
	case *ssa.Phi:
		return !slices.ContainsFunc(x.Edges, func(e ssa.Value) bool { return !callerSupplied(e, fn, seen) })
	case *ssa.FreeVar:
		b, in := boundIn(x)
		return b != nil && callerSupplied(b, in, seen)
	case *ssa.UnOp:
		if x.Op != token.MUL {
			return false
		}
		cell, in := x.X, fn
		for {
			fv, ok := cell.(*ssa.FreeVar)
			if !ok {
				break
			}
			if cell, in = boundIn(fv); cell == nil {
				return false
			}
		}
		a, ok := cell.(*ssa.Alloc)
		return ok && storesCallerSupplied(a, in, seen)
	}
	return false
}

// storesCallerSupplied reports whether every value stored in the variable at addr, in fn, is
// callerSupplied, and nothing but loads, stores and closures uses its address.
func storesCallerSupplied(addr ssa.Value, fn *ssa.Function, seen map[ssa.Value]bool) bool {
	for _, r := range *addr.Referrers() {
		switch x := r.(type) {
		case *ssa.UnOp, *ssa.DebugRef:
		case *ssa.Store:
			if x.Addr != addr || !callerSupplied(x.Val, fn, seen) {
				return false
			}
		case *ssa.MakeClosure:
			f := x.Fn.(*ssa.Function)
			for i, b := range x.Bindings {
				if b == addr && !storesCallerSupplied(f.FreeVars[i], f, seen) {
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}

// boundIn returns what the one closure made of fv's function binds to fv, and the function that makes it.
func boundIn(fv *ssa.FreeVar) (ssa.Value, *ssa.Function) {
	fn := fv.Parent()
	i := slices.Index(fn.FreeVars, fv)
	if fn.Parent() == nil || i < 0 || fn.Referrers() == nil {
		return nil, nil
	}
	var bound ssa.Value
	for _, r := range *fn.Referrers() {
		mc, ok := r.(*ssa.MakeClosure)
		if !ok || mc.Fn != fn {
			continue
		}
		if bound != nil {
			return nil, nil
		}
		bound = mc.Bindings[i]
	}
	return bound, fn.Parent()
}

func ssaFuncPkg(fn *ssa.Function) *types.Package {
	for fn.Parent() != nil {
		fn = fn.Parent()
	}
	if fn.Pkg != nil {
		return fn.Pkg.Pkg
	}
	if obj := ssaFuncObj(fn); obj != nil {
		return obj.Pkg()
	}
	return nil
}

func isRequestPtr(t types.Type) bool {
	p, ok := types.Unalias(t).(*types.Pointer)
	if !ok {
		return false
	}
	n, ok := types.Unalias(p.Elem()).(*types.Named)
	return ok && n.Obj().Name() == "Request" && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == "net/http"
}
