package ownership

import (
	"go/types"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/spawners"
)

// A spawn site is where a function value starts running on another goroutine: a go statement, or a
// call to a function that runs its callback on another goroutine (time.AfterFunc, WaitGroup.Go, an
// HTTP handler registration, runtime.AddCleanup, runtime.SetFinalizer). Every rule that cares where
// goroutines start reads spawn sites, so a callback is a goroutine boundary everywhere a go
// statement is.
type spawnSite struct {
	ins ssa.Instruction // *ssa.Go or *ssa.Call
	// fn is the function (or, for a handler, the value) that runs on the other goroutine. For boxed
	// spawners such as runtime.SetFinalizer, fn is unwrapped past *ssa.MakeInterface/*ssa.ChangeType.
	fn ssa.Value
	// rawFn is the un-unwrapped callback argument at arg (same as fn for non-boxed spawners and go).
	rawFn ssa.Value
	// arg is the index of fn in the call's arguments, or -1 for a go statement.
	arg int
	// args are the arguments the parent itself passes to fn (go statements and multi-arg spawners).
	args []ssa.Value
	// argIndices are the SSA argument indices in the call corresponding to args (empty for go).
	argIndices []int
	// via names the spawning function, or is "" for a go statement.
	via string
	spawners.Spec
}

// spawnOf returns the spawn site ins is, if any.
func spawnOf(ins ssa.Instruction) (spawnSite, bool) {
	switch ins := ins.(type) {
	case *ssa.Go:
		return spawnSite{ins: ins, fn: ins.Call.Value, rawFn: ins.Call.Value, arg: -1, args: ins.Call.Args}, true
	case *ssa.Call:
		m, ok := spawners.MatchCall(ins.Common())
		if !ok {
			return spawnSite{}, false
		}
		return spawnSite{
			ins:        ins,
			fn:         m.Callback,
			rawFn:      m.RawCallback,
			arg:        m.Spec.CallbackArg,
			args:       m.Payloads,
			argIndices: m.PayloadIndices,
			via:        m.Name,
			Spec:       m.Spec,
		}, true
	}
	return spawnSite{}, false
}

// isSpawnedArg reports whether SSA argument index idx is transferred by this spawn site (either the
// callback argument or one of its payload arguments).
func (sp spawnSite) isSpawnedArg(idx int) bool {
	if idx == sp.arg {
		return true
	}
	for _, p := range sp.argIndices {
		if p == idx {
			return true
		}
	}
	return false
}

// isCallbackValue reports whether v is this spawn site's callback value (either raw or unwrapped).
func (sp spawnSite) isCallbackValue(v ssa.Value) bool {
	return v == sp.fn || (sp.rawFn != nil && v == sp.rawFn)
}

// receiver returns the value a method spawner was called on.
func (sp spawnSite) receiver() ssa.Value {
	if c, ok := sp.ins.(*ssa.Call); ok && sp.Wait != "" && len(c.Call.Args) > 0 {
		return c.Call.Args[0]
	}
	return nil
}

// what describes the move of v at this spawn site, for diagnostics.
func (sp spawnSite) what(v ssa.Value) string {
	_, closure := spawners.UnwrapBoxed(v).(*ssa.MakeClosure)
	switch {
	case sp.via == "":
		return "" // go statements keep their own wording (graph.goStmt)
	case sp.Handler:
		return "registered as a handler with " + sp.via
	case sp.Repeated && closure:
		return "captured by a handler registered with " + sp.via
	case sp.Repeated:
		return "registered as a handler with " + sp.via
	case closure:
		return "captured by a goroutine started by " + sp.via
	}
	return "started on a goroutine by " + sp.via
}

// whatArg describes the move of a payload argument at this spawn site, for diagnostics.
func (sp spawnSite) whatArg() string {
	return "passed to a goroutine started by " + sp.via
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
