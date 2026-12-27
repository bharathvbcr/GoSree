package ownership

import (
	"go/token"
	"slices"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// The exemptions for a lock that a helper takes (alwaysUnder) and for a sync.Once (filledOnce, fillsOnce) look at the
// uses of one variable. That says nothing of
//
//	var stats = &T{}; var srv = &Srv{stats: stats}
//
// where srv.stats.n is read, so they ask first that the memory has no other name. What is not understood here has one.

// oneName reports whether what g leads to is reached only by way of g in this package: all that is stored there is made
// for it (madeFor), and nothing that is loaded from it is stored anywhere else, during initialisation or later. With
// given, what is stored there may have a name already.
func (st *state) oneName(g *ssa.Global, given bool) bool {
	n := &nameWalk{st: st, g: g, mayBeGiven: given, made: map[ssa.Value]bool{}, given: map[ssa.Value]bool{}}
	return !slices.ContainsFunc(st.usersOf(g), func(u globalUser) bool { return !n.usedBy(u) })
}

// globalUser is what one function has to do with a package variable.
type globalUser struct {
	fn       *ssa.Function
	at       []ssa.Instruction // that use the variable
	returned []ssa.Value       // what calls in fn return of it (globalsReturned)
}

// usersOf returns the functions that use the package variable g, the initialisation of the package among them.
func (st *state) usersOf(g *ssa.Global) []globalUser {
	if st.globalUsers != nil {
		return st.globalUsers[g]
	}
	st.globalUsers = map[*ssa.Global][]globalUser{}
	fns := st.globalFns
	if pkgInit := st.ssa.Pkg.Func("init"); pkgInit != nil && !slices.Contains(fns, pkgInit) {
		fns = append(slices.Clip(fns), pkgInit)
	}
	var opBuf [8]*ssa.Value
	for _, fn := range fns {
		user := func(g *ssa.Global) *globalUser {
			us := st.globalUsers[g]
			if len(us) == 0 || us[len(us)-1].fn != fn {
				us = append(us, globalUser{fn: fn})
				st.globalUsers[g] = us
			}
			return &us[len(us)-1]
		}
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			for _, op := range ins.Operands(opBuf[:0]) {
				if g, ok := (*op).(*ssa.Global); ok {
					if u := user(g); len(u.at) == 0 || u.at[len(u.at)-1] != ins {
						u.at = append(u.at, ins)
					}
				}
			}
		})
		for _, r := range st.globalsReturned(fn) {
			if g := r.origin.Global; g != nil {
				u := user(g)
				u.returned = append(u.returned, r.v)
			}
		}
	}
	return st.globalUsers[g]
}

// nameWalk looks for a second name of what g leads to: a package variable, or one that a literal captured.
type nameWalk struct {
	st *state
	g  ssa.Value
	// mayBeGiven is given of oneName.
	mayBeGiven bool
	// The answers of madeFor and of storesMade for a parameter. One that is still being asked about is yes: what makes it
	// no is found on the way.
	made  map[ssa.Value]bool
	given map[ssa.Value]bool
}

// usedBy reports whether the function u gives the memory of n.g no other name.
func (n *nameWalk) usedBy(u globalUser) bool {
	w := n.st.walkOf(u.fn, true)
	w.self = n.g
	w.uses[n.g] = useShared
	for _, ins := range u.at {
		w.step(ins)
	}
	for _, v := range u.returned {
		w.mark(v, useShared)
	}
	hides := effectKeep
	if n.st.once.initOnly[u.fn] {
		hides |= effectStart // a goroutine goes on when the initialisation is over
	}
	return w.run()&hides == 0 && (n.mayBeGiven || n.storesMade(w, u.at))
}

// storesMade reports whether all that is stored in the memory that w has followed through its function, there or in the
// functions that it is given to, is made for it. at are the uses of n.g, which has no list of them.
func (n *nameWalk) storesMade(w *effectWalk, at []ssa.Instruction) bool {
	ok := true
	shared := func(v ssa.Value) bool { return w.uses[v]&useShared != 0 }
	made := func(vs ...ssa.Value) {
		ok = ok && !slices.ContainsFunc(vs, func(v ssa.Value) bool { return !n.madeFor(v) })
	}
	check := func(ins ssa.Instruction) {
		switch x := ins.(type) {
		case *ssa.Store:
			if shared(x.Addr) {
				made(x.Val)
			}
		case *ssa.MapUpdate:
			if shared(x.Map) {
				made(x.Key, x.Value)
			}
		case *ssa.MakeClosure:
			// What it is called with is not known.
			lit := x.Fn.(*ssa.Function)
			given := slices.ContainsFunc(lit.Params, func(p *ssa.Parameter) bool { return !n.st.cls.Shareable(p.Type()) })
			for j, b := range x.Bindings {
				if !ok || !shared(b) || n.plain(b) || !n.st.mayWriteFree(lit, j) {
					continue
				}
				if m := methodBehind(lit); m != nil {
					ok = !given && n.fills(m, 0)
				} else {
					ok = !given && n.fillsBy(lit, lit.FreeVars[j])
				}
			}
		case ssa.CallInstruction:
			cc := x.Common()
			args := cc.Args
			if b, isBuiltin := cc.Value.(*ssa.Builtin); isBuiltin {
				if (b.Name() == "append" || b.Name() == "copy") && shared(args[0]) && !n.st.cls.Shareable(elemType(args[1].Type())) {
					made(args[1])
				}
				return
			}
			if cc.IsInvoke() && shared(cc.Value) && slices.ContainsFunc(args, func(a ssa.Value) bool { return !n.st.cls.Shareable(a.Type()) }) {
				ok = false
				return
			}
			callee := cc.StaticCallee()
			for i, a := range args {
				if !ok || !shared(a) || n.plain(a) || callee != nil && !n.st.mayWriteParam(callee, i) {
					continue
				}
				made(args...)
				ok = ok && callee != nil && n.fills(callee, i)
			}
		}
	}
	for _, ins := range at {
		check(ins)
	}
	for v := range w.uses {
		if refs := v.Referrers(); ok && refs != nil && shared(v) {
			for _, ins := range *refs {
				check(ins)
			}
		}
	}
	return ok
}

// plain reports whether v leads to memory that holds nothing but values that are safe to share.
func (n *nameWalk) plain(v ssa.Value) bool { return n.st.cls.Shareable(deref(v.Type())) }

// fills is storesMade for what parameter i of fn leads to. The other arguments are made for it.
func (n *nameWalk) fills(fn *ssa.Function, i int) bool {
	fn = canonicalBodyFn(fn)
	if len(fn.Blocks) == 0 {
		return true // it knows no other memory of this package than its arguments
	}
	if i >= len(fn.Params) {
		return false
	}
	return n.fillsBy(fn, fn.Params[i])
}

// fillsBy is fills for v, a parameter of fn or a variable that it captured.
func (n *nameWalk) fillsBy(fn *ssa.Function, v ssa.Value) bool {
	ok, known := n.given[v]
	if !known {
		n.given[v] = true
		w := n.st.walkOf(fn, true)
		w.mark(v, useShared)
		ok = w.run()&effectKeep == 0 && n.storesMade(w, nil)
		n.given[v] = ok
	}
	return ok
}

// madeFor reports whether v leads only to memory that the function it is in makes, or that a function which keeps no
// reference to it returns, and that has no other name than what n.g leads to. A parameter counts as such: the
// arguments are asked about at the call.
func (n *nameWalk) madeFor(v ssa.Value) bool {
	if n.st.cls.Shareable(v.Type()) {
		return true
	}
	ok, known := n.made[v]
	if !known {
		n.made[v] = true
		ok = n.findMade(v)
		n.made[v] = ok
	}
	return ok
}

func (n *nameWalk) findMade(v ssa.Value) bool {
	all := func(vs []ssa.Value) bool {
		return !slices.ContainsFunc(vs, func(v ssa.Value) bool { return !n.madeFor(v) })
	}
	switch x := v.(type) {
	case *ssa.Const, *ssa.Function, *ssa.Parameter:
		return true
	case *ssa.Global, *ssa.FreeVar:
		return v == n.g
	case *ssa.Alloc, *ssa.MakeMap, *ssa.MakeSlice, *ssa.MakeChan:
		return n.onlyHere(v)
	case *ssa.MakeClosure:
		return all(x.Bindings)
	case *ssa.FieldAddr:
		return n.madeFor(x.X)
	case *ssa.IndexAddr:
		return n.madeFor(x.X)
	case *ssa.Slice:
		return n.madeFor(x.X)
	case *ssa.Field:
		return n.madeFor(x.X)
	case *ssa.Index:
		return n.madeFor(x.X)
	case *ssa.Lookup:
		return n.madeFor(x.X)
	case *ssa.UnOp:
		// A variable is made here if all that is in it is.
		return x.Op == token.MUL && n.madeFor(x.X)
	case *ssa.Phi:
		return all(x.Edges)
	case *ssa.MakeInterface:
		return n.madeFor(x.X)
	case *ssa.ChangeInterface:
		return n.madeFor(x.X)
	case *ssa.ChangeType:
		return n.madeFor(x.X)
	case *ssa.Convert:
		return n.st.cls.Shareable(x.X.Type()) && !isUnsafeOrUintptr(x.X.Type())
	case *ssa.Call:
		if b, ok := x.Call.Value.(*ssa.Builtin); ok {
			return b.Name() == "append" && n.madeFor(x.Call.Args[0]) &&
				(n.st.cls.Shareable(elemType(x.Call.Args[1].Type())) || n.madeFor(x.Call.Args[1])) && n.onlyHere(v)
		}
		return n.constructs(x, 0) && n.onlyHere(v)
	case *ssa.Extract:
		call, ok := x.Tuple.(*ssa.Call)
		if !ok || slices.ContainsFunc(*call.Referrers(), func(r ssa.Instruction) bool {
			other, isResult := r.(*ssa.Extract)
			return isResult && other.Index != x.Index && !n.st.cls.Shareable(other.Type())
		}) {
			return false // two results may lead to the same
		}
		return n.constructs(call, x.Index) && n.onlyHere(v)
	}
	return false
}

// constructs reports whether result k of call is new memory that nothing else refers to but what it is given, which is
// made here.
func (n *nameWalk) constructs(call *ssa.Call, k int) bool {
	callee := call.Call.StaticCallee()
	if callee == nil || slices.ContainsFunc(call.Call.Args, func(a ssa.Value) bool { return !n.madeFor(a) }) {
		return false
	}
	if obj := ssaFuncObj(callee); obj != nil && obj.Pkg() != nil && isStdPath(obj.Pkg().Path()) {
		return !n.st.returnsGlobal(callee, k)
	}
	return n.st.summary(callee).isFreshResult(k)
}

// onlyHere reports whether v, new memory, gets no other name in the function that makes it, and holds only what is made
// for it.
func (n *nameWalk) onlyHere(v ssa.Value) bool {
	w := n.st.walkOf(v.Parent(), true)
	w.self = n.g
	w.mark(v, useShared)
	return w.run()&(effectKeep|effectStart|effectReturns) == 0 && n.storesMade(w, nil)
}
