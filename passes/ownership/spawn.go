package ownership

import (
	"go/token"
	"go/types"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/kinds"
)

// A spawn site is where a function value starts running on another goroutine: a go statement, a
// call to a registered spawner (concurrency_contracts.go), or a store into a registered struct-field
// callback sink. Every rule that cares where goroutines start reads spawn sites, so a callback is a
// goroutine boundary everywhere a go statement is.
type spawnSite struct {
	ins ssa.Instruction // *ssa.Go, *ssa.Call, or *ssa.Store (struct-field sink)
	fn  ssa.Value       // the function (or, for an interface/handler, the value) that runs on the other goroutine
	// arg is the index of fn in the call's arguments, or -1 for a go statement, field sink, or
	// field-activating call.
	arg int
	// args are the arguments the parent itself passes to fn (go statements only).
	args []ssa.Value
	// via names the spawning function or struct field, or is "" for a go statement.
	via string
	// repeated: the callback may run many times, concurrently with itself (an HTTP handler,
	// sync.Pool.New, slog.Handler.Handle, etc.). It never owns captures and never hands anything back.
	repeated bool
	// ifaceMethod is the concurrent interface entry point method name (e.g. "ServeHTTP", "Handle",
	// "String"), or "" when fn is a plain function value.
	ifaceMethod string
	// join is the fork-join policy for this spawn site.
	join joinPolicy
	// waitMethod is the receiver method FullName that joins callbacks started on the same receiver.
	waitMethod string
	// stopMethod is the handle method FullName that stops the callback before it starts, or "".
	stopMethod string
	// invalidators are handle method FullNames (e.g. "(*time.Timer).Reset") that invalidate one-shot
	// and stop-if guarantees.
	invalidators []string
	// activatesFields is the qualified struct type name whose stored field sinks are activated by
	// this call (e.g. "os/exec.Cmd" for "(*os/exec.Cmd).Start").
	activatesFields string
	// handlerOnly indicates a constructor-style registration checked for SAFE008 without creating a
	// SAFE002/SAFE004 transfer.
	handlerOnly bool
}

// spawnOf returns the spawn site ins is, if any.
func spawnOf(ins ssa.Instruction) (spawnSite, bool) {
	switch ins := ins.(type) {
	case *ssa.Go:
		return spawnSite{ins: ins, fn: ins.Call.Value, arg: -1, args: ins.Call.Args}, true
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
		name := funcFullName(obj)
		c, ok := callSpawnContracts[name]
		if !ok {
			return spawnSite{}, false
		}
		if c.activatesFields != "" {
			if len(cc.Args) == 0 {
				return spawnSite{}, false
			}
			return spawnSite{
				ins:             ins,
				arg:             -1,
				via:             name,
				join:            c.join,
				waitMethod:      c.waitMethod,
				activatesFields: c.activatesFields,
			}, true
		}
		if c.arg < 0 || c.arg >= len(cc.Args) {
			return spawnSite{}, false
		}
		fnVal := cc.Args[c.arg]
		repeated := c.mult == multRepeated
		if c.mult == multConditional {
			if !callbackCallsMethod(fnVal, c.triggerMethod) {
				return spawnSite{}, false
			}
			repeated = true
		}
		return spawnSite{
			ins:          ins,
			fn:           fnVal,
			arg:          c.arg,
			via:          name,
			repeated:     repeated,
			ifaceMethod:  ifaceMethodFor(c.ifaceEntry),
			join:         c.join,
			waitMethod:   c.waitMethod,
			stopMethod:   c.stopMethod,
			invalidators: c.invalidators,
			handlerOnly:  c.handlerOnly,
		}, true
	}
	return spawnSite{}, false
}

// callbackCallsMethod reports whether fnVal resolves to a function or closure whose body directly
// calls methodFullName (used for conditional spawners such as (*testing.T).Run + (*testing.T).Parallel).
func callbackCallsMethod(fnVal ssa.Value, methodFullName string) bool {
	if methodFullName == "" {
		return false
	}
	for {
		ct, ok := fnVal.(*ssa.ChangeType)
		if !ok {
			break
		}
		fnVal = ct.X
	}
	var fn *ssa.Function
	switch x := fnVal.(type) {
	case *ssa.MakeClosure:
		fn, _ = x.Fn.(*ssa.Function)
	case *ssa.Function:
		fn = x
	}
	if fn == nil || len(fn.Blocks) == 0 {
		return false
	}
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			c, ok := ins.(*ssa.Call)
			if !ok || c.Call.IsInvoke() {
				continue
			}
			callee := c.Call.StaticCallee()
			if callee == nil {
				continue
			}
			if obj, ok := callee.Object().(*types.Func); ok && funcFullName(obj) == methodFullName {
				return true
			}
		}
	}
	return false
}

// isSpawnHandle reports whether v evaluates to the handle returned by spawnCall (either directly or
// via a load from a single-store local variable holding spawnCall).
func isSpawnHandle(v ssa.Value, spawnCall *ssa.Call) bool {
	if v == spawnCall {
		return true
	}
	if u, ok := v.(*ssa.UnOp); ok && u.Op == token.MUL {
		if sv := uncapturedSingleStore(u); sv == spawnCall {
			return true
		}
	}
	return false
}

// invalidatorCalls returns all calls in fn to any invalidating method of sp (such as
// (*time.Timer).Reset on a time.AfterFunc handle).
func invalidatorCalls(fn *ssa.Function, sp spawnSite) []*ssa.Call {
	if len(sp.invalidators) == 0 {
		return nil
	}
	spawnCall, ok := sp.ins.(*ssa.Call)
	if !ok {
		return nil
	}
	var out []*ssa.Call
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			c, ok := ins.(*ssa.Call)
			if !ok || c.Call.IsInvoke() || len(c.Call.Args) == 0 {
				continue
			}
			if !isSpawnHandle(c.Call.Args[0], spawnCall) {
				continue
			}
			callee := c.Call.StaticCallee()
			if callee == nil {
				continue
			}
			obj, ok := callee.Object().(*types.Func)
			if !ok {
				continue
			}
			name := funcFullName(obj)
			for _, inv := range sp.invalidators {
				if name == inv {
					out = append(out, c)
					break
				}
			}
		}
	}
	return out
}

// spawnInvalidated reports whether any invalidating method (e.g. (*time.Timer).Reset) is called on
// sp's returned handle in its parent function.
func spawnInvalidated(sp spawnSite) bool {
	if len(sp.invalidators) == 0 || sp.ins == nil || sp.ins.Parent() == nil {
		return false
	}
	return len(invalidatorCalls(sp.ins.Parent(), sp)) > 0
}

// receiver returns the value a method spawner was called on.
func (sp spawnSite) receiver() ssa.Value {
	if c, ok := sp.ins.(*ssa.Call); ok && (sp.waitMethod != "" || sp.activatesFields != "") && len(c.Call.Args) > 0 {
		return c.Call.Args[0]
	}
	return nil
}

// what describes the move of v at this spawn site, for diagnostics.
func (sp spawnSite) what(v ssa.Value) string {
	_, closure := v.(*ssa.MakeClosure)
	switch {
	case sp.via == "":
		return "" // go statements keep their own wording (graph.goStmt)
	case sp.activatesFields != "":
		return "handed to a goroutine started by " + sp.via
	case sp.ifaceMethod != "":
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

// spawnedFunc returns the function a spawned value runs: the closure or function started, or an
// interface value's registered concurrent entry-point method (such as ServeHTTP, Handle, String).
func spawnedFunc(prog *ssa.Program, v ssa.Value, ifaceMethod string) *ssa.Function {
	// Every turn moves to the operand of a conversion or a boxing, which is defined before it, so the
	// loop ends without a count.
	for {
		switch x := v.(type) {
		case *ssa.ChangeType:
			v = x.X
		case *ssa.MakeInterface:
			if ifaceMethod == "" {
				return nil
			}
			// http.HandlerFunc(f) / expvar.Func(f) box a converted function; any other concrete
			// implementation runs its registered interface method.
			if _, isFunc := x.X.Type().Underlying().(*types.Signature); isFunc {
				v = x.X
				continue
			}
			return ifaceMethodFunc(prog, x.X.Type(), ifaceMethod)
		case *ssa.MakeClosure:
			return x.Fn.(*ssa.Function)
		case *ssa.Function:
			return x
		default:
			return nil
		}
	}
}

func ifaceMethodFunc(prog *ssa.Program, t types.Type, method string) *ssa.Function {
	if method == "" {
		return nil
	}
	sel := prog.MethodSets.MethodSet(t).Lookup(nil, method)
	if sel == nil {
		return nil
	}
	return prog.MethodValue(sel)
}

// isOSFileValue reports whether v (possibly boxed in an interface) is an *os.File. For os/exec.Cmd,
// an *os.File Stdin/Stdout/Stderr is passed directly as a file descriptor without spawning a
// copying goroutine.
func isOSFileValue(v ssa.Value) bool {
	if mi, ok := v.(*ssa.MakeInterface); ok {
		v = mi.X
	}
	ptr, ok := v.Type().Underlying().(*types.Pointer)
	if !ok {
		return false
	}
	return kinds.QualifiedName(ptr.Elem()) == "os.File"
}

// activatedFieldValues returns the values stored into registered field sinks of recv (e.g.
// cmd.Stdin, cmd.Stdout, cmd.Stderr on *os/exec.Cmd) activated by sp.
func activatedFieldValues(sp spawnSite) []ssa.Value {
	if sp.activatesFields == "" {
		return nil
	}
	recv := sp.receiver()
	if recv == nil {
		return nil
	}
	contract, ok := fieldSinkByType[sp.activatesFields]
	if !ok {
		return nil
	}
	want := make(map[string]bool, len(contract.fields))
	for _, f := range contract.fields {
		want[f.field] = true
	}
	// Follow recv if it was loaded from a local variable cell holding the struct pointer.
	roots := []ssa.Value{recv}
	if u, ok := recv.(*ssa.UnOp); ok && u.Op == token.MUL {
		if sv := uncapturedSingleStore(u); sv != nil {
			roots = append(roots, sv)
		}
	}
	var out []ssa.Value
	seenVal := map[ssa.Value]bool{}
	for _, r := range roots {
		refs := r.Referrers()
		if refs == nil {
			continue
		}
		for _, ref := range *refs {
			fa, ok := ref.(*ssa.FieldAddr)
			if !ok || fa.X != r || fa.Referrers() == nil {
				continue
			}
			m, ok := lookupFieldSink(fa)
			if !ok || m.contract.qualifiedType() != sp.activatesFields || !want[m.sink.field] {
				continue
			}
			for _, fref := range *fa.Referrers() {
				st, ok := fref.(*ssa.Store)
				if !ok || st.Addr != fa {
					continue
				}
				if sp.activatesFields == "os/exec.Cmd" && isOSFileValue(st.Val) {
					continue
				}
				if !seenVal[st.Val] {
					seenVal[st.Val] = true
					out = append(out, st.Val)
				}
			}
		}
	}
	return out
}
