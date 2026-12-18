package ownership

import (
	"go/types"

	"golang.org/x/tools/go/ssa"
)

// A spawn site is where a function value starts running on another goroutine: a go statement, or a
// call to a function that runs its callback on another goroutine (time.AfterFunc, WaitGroup.Go, an
// HTTP handler registration). Every rule that cares where goroutines start reads spawn sites, so a
// callback is a goroutine boundary everywhere a go statement is.
type spawnSite struct {
	ins ssa.Instruction // *ssa.Go or *ssa.Call
	fn  ssa.Value       // the function (or, for a handler, the value) that runs on the other goroutine
	// arg is the index of fn in the call's arguments, or -1 for a go statement.
	arg int
	// args are the arguments the parent itself passes to fn (go statements only).
	args []ssa.Value
	// via names the spawning function, or is "" for a go statement.
	via string
	spawner
}

// spawner describes a function that runs one of its arguments on another goroutine.
type spawner struct {
	// arg indexes the call's arguments; a static method call's receiver is argument 0.
	arg int
	// repeated: the callback may run many times, concurrently with itself (an HTTP handler). It
	// never owns what it captured and never hands anything back.
	repeated bool
	// handler: the argument is an http.Handler value rather than a function.
	handler bool
	// wait is the receiver method that returns only after every callback started on the same
	// receiver has returned, or "".
	wait string
}

// spawners lists the functions known to run a callback on another goroutine, by types.Func
// FullName. A function that runs its callback before returning (sync.Once.Do, testing.T.Run without
// Parallel, slices.SortFunc) is not listed: it is an ordinary call. Listing is an assumption about
// the callee, like the type overrides in internal/kinds.
var spawners = map[string]spawner{
	"time.AfterFunc":                            {arg: 1},
	"context.AfterFunc":                         {arg: 1},
	"runtime.AddCleanup":                        {arg: 1},
	"(*testing.B).RunParallel":                  {arg: 1, repeated: true},
	"(*sync.WaitGroup).Go":                      {arg: 1, wait: "(*sync.WaitGroup).Wait"},
	"(*golang.org/x/sync/errgroup.Group).Go":    {arg: 1, wait: "(*golang.org/x/sync/errgroup.Group).Wait"},
	"(*golang.org/x/sync/errgroup.Group).TryGo": {arg: 1, wait: "(*golang.org/x/sync/errgroup.Group).Wait"},
	"net/http.HandleFunc":                       {arg: 1, repeated: true},
	"(*net/http.ServeMux).HandleFunc":           {arg: 2, repeated: true},
	"net/http.Handle":                           {arg: 1, repeated: true, handler: true},
	"(*net/http.ServeMux).Handle":               {arg: 2, repeated: true, handler: true},
}

// isPoolNewStore reports whether st stores a non-constant callback into (*sync.Pool).New.
func isPoolNewStore(st *ssa.Store) bool {
	if _, isConst := st.Val.(*ssa.Const); isConst {
		return false
	}
	fa, ok := st.Addr.(*ssa.FieldAddr)
	if !ok {
		return false
	}
	ptr, ok := fa.X.Type().Underlying().(*types.Pointer)
	if !ok {
		return false
	}
	named, ok := ptr.Elem().(*types.Named)
	if !ok || named.Obj() == nil || named.Obj().Pkg() == nil {
		return false
	}
	if named.Obj().Pkg().Path() != "sync" || named.Obj().Name() != "Pool" {
		return false
	}
	str, ok := named.Underlying().(*types.Struct)
	if !ok || fa.Field < 0 || fa.Field >= str.NumFields() {
		return false
	}
	return str.Field(fa.Field).Name() == "New"
}

// isTimerResetCall reports whether ins is a call to (*time.Timer).Reset on a receiver.
func isTimerResetCall(ins ssa.Instruction) (ssa.Value, bool) {
	c, ok := ins.(*ssa.Call)
	if !ok || c.Call.IsInvoke() {
		return nil, false
	}
	callee := c.Call.StaticCallee()
	if callee == nil {
		return nil, false
	}
	obj, ok := callee.Object().(*types.Func)
	if !ok || obj.Origin().FullName() != "(*time.Timer).Reset" || len(c.Call.Args) == 0 {
		return nil, false
	}
	return c.Call.Args[0], true
}

// timerResetCalls returns all (*time.Timer).Reset calls reachable forward from the *time.Timer
// returned by a time.AfterFunc call af.
func timerResetCalls(af *ssa.Call) []*ssa.Call {
	if af == nil {
		return nil
	}
	var resets []*ssa.Call
	seenVal := map[ssa.Value]bool{}
	seenReset := map[*ssa.Call]bool{}
	queue := []ssa.Value{af}
	seenVal[af] = true
	enqueue := func(v ssa.Value) {
		if v != nil && !seenVal[v] {
			seenVal[v] = true
			queue = append(queue, v)
		}
	}
	for len(queue) > 0 {
		v := queue[0]
		queue = queue[1:]
		refs := v.Referrers()
		if refs == nil {
			continue
		}
		for _, r := range *refs {
			switch x := r.(type) {
			case *ssa.Call:
				if recv, ok := isTimerResetCall(x); ok && recv == v {
					if !seenReset[x] {
						seenReset[x] = true
						resets = append(resets, x)
					}
				}
			case *ssa.Phi:
				enqueue(x)
			case *ssa.ChangeType:
				enqueue(x)
			case *ssa.Store:
				if x.Val == v {
					if alloc, ok := x.Addr.(*ssa.Alloc); ok && alloc.Referrers() != nil {
						for _, ar := range *alloc.Referrers() {
							if ld, ok := ar.(*ssa.UnOp); ok {
								enqueue(ld)
							}
						}
					}
				}
			case *ssa.MakeClosure:
				fn, ok := x.Fn.(*ssa.Function)
				if !ok {
					continue
				}
				for i, b := range x.Bindings {
					if b == v && i < len(fn.FreeVars) {
						enqueue(fn.FreeVars[i])
					}
				}
			}
		}
	}
	return resets
}

// timerIsReset reports whether the *time.Timer returned by a time.AfterFunc call is ever passed to
// (*time.Timer).Reset.
func timerIsReset(af *ssa.Call) bool {
	return len(timerResetCalls(af)) > 0
}

// spawnOf returns the spawn site ins is, if any.
func spawnOf(ins ssa.Instruction) (spawnSite, bool) {
	switch ins := ins.(type) {
	case *ssa.Go:
		return spawnSite{ins: ins, fn: ins.Call.Value, arg: -1, args: ins.Call.Args}, true
	case *ssa.Store:
		if isPoolNewStore(ins) {
			return spawnSite{
				ins:     ins,
				fn:      ins.Val,
				arg:     -1,
				via:     "sync.Pool.New",
				spawner: spawner{arg: -1, repeated: true},
			}, true
		}
	case *ssa.Call:
		cc := ins.Common()
		if cc.IsInvoke() {
			return spawnSite{}, false
		}
		callee := cc.StaticCallee()
		if callee == nil {
			return spawnSite{}, false
		}
		obj, ok := callee.Object().(*types.Func)
		if !ok {
			return spawnSite{}, false
		}
		name := obj.Origin().FullName()
		sp, ok := spawners[name]
		if !ok || sp.arg >= len(cc.Args) {
			return spawnSite{}, false
		}
		if name == "time.AfterFunc" && timerIsReset(ins) {
			sp.repeated = true
		}
		return spawnSite{ins: ins, fn: cc.Args[sp.arg], arg: sp.arg, via: name, spawner: sp}, true
	}
	return spawnSite{}, false
}

// invokeTarget is a concrete method resolved for an interface call (cc.IsInvoke()).
type invokeTarget struct {
	fn       *ssa.Function
	obj      *types.Func
	fullName string
}

// pkgConcreteTypes returns package-visible concrete types (named types T and *T in package scope,
// method receivers in the package's source functions, and concrete types boxed into interfaces in
// the package), cached in deterministic order.
func (st *state) pkgConcreteTypes() []types.Type {
	if st.pkgTypesBuilt {
		return st.pkgTypes
	}
	st.pkgTypesBuilt = true
	var out []types.Type
	add := func(t types.Type) {
		if t == nil || types.IsInterface(t) {
			return
		}
		for _, ex := range out {
			if types.Identical(ex, t) {
				return
			}
		}
		out = append(out, t)
	}
	if st.pass != nil && st.pass.Pkg != nil {
		scope := st.pass.Pkg.Scope()
		for _, name := range scope.Names() {
			tn, ok := scope.Lookup(name).(*types.TypeName)
			if !ok || tn.IsAlias() {
				continue
			}
			t := tn.Type()
			if named, ok := t.(*types.Named); ok && named.TypeParams().Len() > 0 {
				continue
			}
			add(t)
			add(types.NewPointer(t))
		}
	}
	if st.ssa != nil {
		for _, fn := range st.ssa.SrcFuncs {
			if recv := fn.Signature.Recv(); recv != nil {
				add(recv.Type())
			}
			forEachInstr(fn, func(ins ssa.Instruction) {
				if mi, ok := ins.(*ssa.MakeInterface); ok {
					add(mi.X.Type())
				}
			})
		}
	}
	st.pkgTypes = out
	return out
}

// resolveInvokeTargets resolves the concrete methods an interface call cc in caller may dispatch
// to, using the bounded backward value tracer (trace.go). When the receiver is an open parameter or
// hits the trace limit, package-visible concrete implementations of the interface are also included.
func (st *state) resolveInvokeTargets(caller *ssa.Function, cc *ssa.CallCommon) []invokeTarget {
	if st == nil || !cc.IsInvoke() || st.ssa == nil || st.ssa.Pkg == nil || st.ssa.Pkg.Prog == nil {
		return nil
	}
	q := st.ask()
	concretes, incomplete := q.resolveInterfaceTypes(caller, cc.Value)
	if incomplete || q.cut || len(concretes) == 0 {
		if iface, ok := cc.Value.Type().Underlying().(*types.Interface); ok && iface.NumMethods() > 0 {
			for _, ct := range st.pkgConcreteTypes() {
				if !types.Implements(ct, iface) {
					continue
				}
				dup := false
				for _, ex := range concretes {
					if types.Identical(ex, ct) {
						dup = true
						break
					}
				}
				if !dup {
					concretes = append(concretes, ct)
				}
			}
		}
	}
	prog := st.ssa.Pkg.Prog
	var targets []invokeTarget
	seen := map[*types.Func]bool{}
	for _, ct := range concretes {
		sel := prog.MethodSets.MethodSet(ct).Lookup(cc.Method.Pkg(), cc.Method.Name())
		if sel == nil {
			continue
		}
		mObj, ok := sel.Obj().(*types.Func)
		if !ok {
			continue
		}
		orig := mObj.Origin()
		if seen[orig] {
			continue
		}
		seen[orig] = true
		fn := prog.FuncValue(orig)
		if fn == nil {
			fn = prog.MethodValue(sel)
		}
		targets = append(targets, invokeTarget{
			fn:       fn,
			obj:      orig,
			fullName: orig.FullName(),
		})
	}
	return targets
}

// spawnOf returns the spawn site ins is, including interface calls whose resolved concrete target
// is in the spawner catalog.
func (st *state) spawnOf(ins ssa.Instruction) (spawnSite, bool) {
	if sp, ok := spawnOf(ins); ok {
		return sp, true
	}
	c, ok := ins.(*ssa.Call)
	if !ok || !c.Call.IsInvoke() || st == nil {
		return spawnSite{}, false
	}
	cc := c.Common()
	for _, tgt := range st.resolveInvokeTargets(c.Parent(), cc) {
		sp, ok := spawners[tgt.fullName]
		if !ok || sp.arg < 1 {
			continue
		}
		argIdx := sp.arg - 1 // invoke Args omit the receiver
		if argIdx >= len(cc.Args) {
			continue
		}
		sp.arg = argIdx
		return spawnSite{ins: c, fn: cc.Args[argIdx], arg: argIdx, via: tgt.fullName, spawner: sp}, true
	}
	return spawnSite{}, false
}

// receiver returns the value a method spawner was called on.
func (sp spawnSite) receiver() ssa.Value {
	if c, ok := sp.ins.(*ssa.Call); ok && sp.wait != "" {
		if c.Call.IsInvoke() {
			return c.Call.Value
		}
		if len(c.Call.Args) > 0 {
			return c.Call.Args[0]
		}
	}
	return nil
}

// what describes the move of v at this spawn site, for diagnostics.
func (sp spawnSite) what(v ssa.Value) string {
	_, closure := v.(*ssa.MakeClosure)
	switch {
	case sp.via == "":
		return "" // go statements keep their own wording (graph.goStmt)
	case sp.handler:
		return "registered as a handler with " + sp.via
	case sp.repeated && closure:
		return "captured by a handler registered with " + sp.via
	case sp.repeated:
		return "registered as a handler with " + sp.via
	case closure:
		return "captured by a goroutine started by " + sp.via
	}
	return "started on a goroutine by " + sp.via
}

// closure returns the function literal this site starts and its closure value, when the closure is
// used by this site alone (as the function to run, not as an argument too).
func (sp spawnSite) closure() (*ssa.Function, *ssa.MakeClosure) {
	mc, ok := sp.fn.(*ssa.MakeClosure)
	if !ok || soleSpawn(mc, false) != sp.ins {
		return nil, nil
	}
	return mc.Fn.(*ssa.Function), mc
}

// soleSpawn returns the spawn site that starts mc when that is mc's only use. With once set it also
// requires the site to be outside any loop, so each run of the parent starts exactly one instance.
func soleSpawn(mc *ssa.MakeClosure, once bool) ssa.Instruction {
	var start ssa.Instruction
	for _, r := range *mc.Referrers() {
		if _, dbg := r.(*ssa.DebugRef); dbg {
			continue
		}
		sp, ok := spawnOf(r)
		if !ok || start != nil || sp.fn != mc || usedAsArg(r, mc, sp.arg) {
			return nil
		}
		start = r
	}
	if start == nil || (once && reachableAfter(start)(start)) {
		return nil
	}
	return start
}

// usedAsArg reports whether v is passed to ins in any argument position other than skip.
func usedAsArg(ins ssa.Instruction, v ssa.Value, skip int) bool {
	c, ok := ins.(ssa.CallInstruction)
	if !ok {
		return false
	}
	for i, a := range c.Common().Args {
		if i != skip && a == v {
			return true
		}
	}
	return false
}

// spawnedFunc returns the function a spawned value runs: the closure or function started, or a
// handler value's ServeHTTP method.
func spawnedFunc(prog *ssa.Program, v ssa.Value, handler bool) *ssa.Function {
	// Every turn moves to the operand of a conversion or a boxing, which is defined before it, so the
	// loop ends without a count.
	for {
		switch x := v.(type) {
		case *ssa.ChangeType:
			v = x.X
		case *ssa.MakeInterface:
			if !handler {
				return nil
			}
			// http.HandlerFunc(f) boxes a converted function; any other handler runs its ServeHTTP.
			if _, isFunc := x.X.Type().Underlying().(*types.Signature); isFunc {
				v = x.X
				continue
			}
			return serveHTTP(prog, x.X.Type())
		case *ssa.MakeClosure:
			return x.Fn.(*ssa.Function)
		case *ssa.Function:
			return x
		default:
			return nil
		}
	}
}

func serveHTTP(prog *ssa.Program, t types.Type) *ssa.Function {
	sel := prog.MethodSets.MethodSet(t).Lookup(nil, "ServeHTTP")
	if sel == nil {
		return nil
	}
	return prog.MethodValue(sel)
}
