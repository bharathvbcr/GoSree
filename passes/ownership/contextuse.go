package ownership

import (
	"go/token"
	"go/types"

	"golang.org/x/tools/go/ssa"
)

// context.WithValue moves the value it stores, as any store into a concurrent container does: whoever
// has the context can hand it to another goroutine. contextUses finds the calls for which that is known
// not to happen, because every use of the context, and of what is read from it, is in the function that
// makes it or in functions of this package that it is passed to, and none of them stores it, returns it,
// starts a goroutine with it or passes it to code that is not known. The value is then only kept by the
// context (keptInContext).
//
// One thing is taken on trust: an http.Handler that is not known is done with the request when it
// returns. docs/RULES.md says so (SAFE003).

// contextUseBudget is how many uses of one context are looked at. Past it the value moves.
const contextUseBudget = 2000

type contextUses struct {
	st *state
	// early: the contract index is being built, so the targets of a call cannot be asked for.
	early bool
	seen  map[ssa.Value]bool
	steps int
}

// keptInContext reports whether ins, in fn, is a call of context.WithValue that does not move the value.
func (st *state) keptInContext(fn *ssa.Function, ins ssa.Instruction, early bool) bool {
	c, ok := ins.(*ssa.Call)
	if !ok || contextFunc(c.Call.StaticCallee()) != "WithValue" {
		return false
	}
	u := &contextUses{st: st, early: early, seen: map[ssa.Value]bool{}}
	return u.stays(c, fn)
}

// contextFunc is the name of fn if it is a function of package context.
func contextFunc(fn *ssa.Function) string {
	if fn == nil {
		return ""
	}
	obj, ok := fn.Object().(*types.Func)
	if !ok || obj.Pkg() == nil || obj.Pkg().Path() != "context" || obj.Signature().Recv() != nil {
		return ""
	}
	return obj.Name()
}

func isNamedIn(t types.Type, pkg, name string) bool {
	n, ok := types.Unalias(t).(*types.Named)
	return ok && n.Obj().Name() == name && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == pkg
}

func isContextType(t types.Type) bool { return isNamedIn(t, "context", "Context") }

func isRequestPtr(t types.Type) bool {
	p, ok := types.Unalias(t).(*types.Pointer)
	return ok && isNamedIn(p.Elem(), "net/http", "Request")
}

// stays reports whether v, a value of fn that leads to the context or to what is in it, goes nowhere
// that is not known.
func (u *contextUses) stays(v ssa.Value, fn *ssa.Function) bool {
	if u.seen[v] {
		return true
	}
	u.seen[v] = true
	if b, ok := v.Type().Underlying().(*types.Basic); ok && b.Kind() != types.UnsafePointer {
		return true
	}
	if v.Referrers() == nil {
		return false
	}
	for _, r := range *v.Referrers() {
		if u.steps++; u.steps > contextUseBudget || !u.use(v, r, fn) {
			return false
		}
	}
	return true
}

func (u *contextUses) use(v ssa.Value, r ssa.Instruction, fn *ssa.Function) bool {
	switch x := r.(type) {
	case *ssa.DebugRef, *ssa.BinOp:
		return true
	case *ssa.FieldAddr:
		// A request's context is in a field that only package net/http can name.
		return isRequestPtr(x.X.Type()) || u.stays(x, fn)
	case *ssa.Phi, *ssa.ChangeInterface, *ssa.ChangeType, *ssa.MakeInterface, *ssa.TypeAssert, *ssa.Extract,
		*ssa.Field, *ssa.Index, *ssa.IndexAddr, *ssa.Slice, *ssa.Lookup:
		return u.stays(r.(ssa.Value), fn)
	case *ssa.UnOp:
		return x.Op == token.MUL && u.stays(x, fn)
	case *ssa.Store:
		if x.Val != v {
			return true
		}
		// Into a variable, an array or a struct that this function made.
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
		return ok && u.stays(a, fn)
	case *ssa.MakeClosure:
		f := x.Fn.(*ssa.Function)
		for i, b := range x.Bindings {
			if b == v && !u.stays(f.FreeVars[i], f) {
				return false
			}
		}
		return u.stays(x, fn)
	case *ssa.Call:
		return u.call(v, x, x, fn)
	case *ssa.Defer:
		return u.call(v, x, nil, fn)
	}
	return false
}

// call reports whether v stays where it is known in the call ins, which has v as an argument, the
// receiver or the called function. result is the call's result, or nil for a deferred call.
func (u *contextUses) call(v ssa.Value, ins ssa.CallInstruction, result *ssa.Call, fn *ssa.Function) bool {
	cc := ins.Common()
	kept := func() bool { return result == nil || u.stays(result, fn) }
	if b, ok := cc.Value.(*ssa.Builtin); ok {
		return b.Name() == "len" || b.Name() == "cap"
	}
	if cc.IsInvoke() {
		if cc.Value == v {
			// The context's own methods: only Value leads to what is in it.
			return isContextType(v.Type()) && !passes(cc.Args, v) && (cc.Method.Name() != "Value" || kept())
		}
		return cc.Method.Name() == "ServeHTTP" && isNamedIn(cc.Value.Type(), "net/http", "Handler") &&
			u.handler(v, cc, fn)
	}
	callee := cc.StaticCallee()
	if callee == nil {
		return cc.Value != v && isNamedIn(cc.Value.Type(), "net/http", "HandlerFunc") && u.handler(v, cc, fn)
	}
	if body := u.body(callee); body != nil {
		// What the function returns is not followed (use): it returns nothing of the context's.
		return u.into(v, cc.Args, body, 0)
	}
	switch contextFunc(callee) {
	case "WithValue":
		return v == cc.Args[1] || kept()
	case "Cause":
		return true
	case "WithCancel", "WithCancelCause", "WithDeadline", "WithDeadlineCause", "WithTimeout", "WithTimeoutCause":
		if result == nil {
			return true
		}
		for _, r := range *result.Referrers() {
			if x, ok := r.(*ssa.Extract); ok && x.Index == 0 && !u.stays(x, fn) {
				return false
			}
		}
		return true
	case "WithoutCancel":
		return kept()
	}
	if obj, ok := callee.Object().(*types.Func); ok {
		switch obj.FullName() {
		case "(*net/http.Request).WithContext", "(*net/http.Request).Clone", "(*net/http.Request).Context":
			return kept()
		}
	}
	return false
}

func passes(args []ssa.Value, v ssa.Value) bool {
	for _, a := range args {
		if a == v {
			return true
		}
	}
	return false
}

// into follows v, where it is one of args, into body, whose parameters begin with skip others.
func (u *contextUses) into(v ssa.Value, args []ssa.Value, body *ssa.Function, skip int) bool {
	if len(body.Params) != len(args)+skip {
		return false
	}
	for i, a := range args {
		if a == v && !u.stays(body.Params[i+skip], body) {
			return false
		}
	}
	return true
}

// body is the function of this package that fn is, or nil.
func (u *contextUses) body(fn *ssa.Function) *ssa.Function {
	if o := fn.Origin(); o != nil {
		fn = o
	}
	top := fn
	for top.Parent() != nil {
		top = top.Parent()
	}
	if len(fn.Blocks) == 0 || top.Pkg == nil || top.Pkg.Pkg != u.st.pass.Pkg {
		return nil
	}
	return fn
}

// handler reports whether the http.Handler or http.HandlerFunc called by cc is done with the request v
// when it returns. Those that it is known to be are followed. One that is not known is trusted.
func (u *contextUses) handler(v ssa.Value, cc *ssa.CallCommon, fn *ssa.Function) bool {
	if u.early || !isRequestPtr(v.Type()) {
		return false
	}
	if cc.IsInvoke() {
		targets, spawns, complete, cut := u.st.interfaceCallTargets(fn, cc)
		if cut || len(spawns) > 0 || complete && len(targets) == 0 {
			return false
		}
		for _, t := range targets {
			if body := u.body(t); body == nil || !u.into(v, cc.Args, body, 1) {
				return false
			}
		}
		return true
	}
	q := u.st.ask()
	leaves, _ := q.origins(fn, cc.Value)
	if q.cut {
		return false
	}
	for _, l := range leaves {
		f, ok := l.v.(*ssa.Function)
		if mc, isClosure := l.v.(*ssa.MakeClosure); isClosure {
			f, ok = mc.Fn.(*ssa.Function), true
		}
		if !ok {
			continue // where the walk ended without a function
		}
		if body := u.body(f); body == nil || !u.into(v, cc.Args, body, 0) {
			return false
		}
	}
	return true
}
