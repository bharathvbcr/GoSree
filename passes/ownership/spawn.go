package ownership

import (
	"go/token"
	"go/types"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/kinds"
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
	// handlerMethod: when non-empty, the argument is a handler interface value (e.g. http.Handler,
	// slog.Handler, expvar.Var) whose named method runs on other goroutines.
	handlerMethod string
	// wait is the receiver method that returns only after every callback started on the same
	// receiver has returned, or "".
	wait string
	// syncParam is the argument index of the sync object (e.g. receiver 0 for WaitGroup.Go, or
	// parameter 0 for SafeGoWG(wg, fn)), or -1 when wait == "".
	syncParam int
	// syncFieldPath is an optional bounded field path on syncParam (e.g. ".routinesGroup" for
	// (r *Raft).goFunc(fn)), or "" when syncParam itself is the sync object.
	syncFieldPath string
}

// spawners lists the functions known to run a callback on another goroutine, by types.Func
// FullName. A function that runs its callback before returning (sync.Once.Do, testing.T.Run without
// Parallel, slices.SortFunc) is not listed: it is an ordinary call. Listing is an assumption about
// the callee, like the type overrides in internal/kinds.
var spawners = map[string]spawner{
	"time.AfterFunc":                            {arg: 1},
	"context.AfterFunc":                         {arg: 1},
	"runtime.AddCleanup":                        {arg: 1},
	"(*sync.WaitGroup).Go":                      {arg: 1, wait: "(*sync.WaitGroup).Wait"},
	"(*golang.org/x/sync/errgroup.Group).Go":    {arg: 1, wait: "(*golang.org/x/sync/errgroup.Group).Wait"},
	"(*golang.org/x/sync/errgroup.Group).TryGo": {arg: 1, wait: "(*golang.org/x/sync/errgroup.Group).Wait"},
	"(*testing.B).RunParallel":                  {arg: 1, repeated: true},
	"net/http.HandleFunc":                       {arg: 1, repeated: true},
	"(*net/http.ServeMux).HandleFunc":           {arg: 2, repeated: true},
	"net/http.Handle":                           {arg: 1, repeated: true, handlerMethod: "ServeHTTP"},
	"(*net/http.ServeMux).Handle":               {arg: 2, repeated: true, handlerMethod: "ServeHTTP"},
	"expvar.Publish":                            {arg: 1, repeated: true, handlerMethod: "String"},
	"log/slog.New":                              {arg: 0, repeated: true, handlerMethod: "Handle"},
}

// spawnerForObj returns the spawners table entry for obj, if any.
func spawnerForObj(obj *types.Func) (spawner, string, bool) {
	if obj == nil {
		return spawner{}, "", false
	}
	name := obj.Origin().FullName()
	sp, ok := spawners[name]
	if !ok {
		return spawner{}, "", false
	}
	return sp, name, true
}

// spawnOf returns the spawn site ins is, if any, using standard library fallback entries only.
// Prefer (st *state).spawnOf when state is available so summary-driven wrappers, interface invokes,
// and dynamic function variables are resolved.
func spawnOf(ins ssa.Instruction) (spawnSite, bool) {
	return (*state)(nil).spawnOf(nil, ins)
}

// spawnOf returns the spawn site ins is in fn, resolving polymorphic wrapper SpawnEffects from
// callee summaries first, falling back to standard library overrides in spawners, and resolving
// interface invokes and dynamic function variables when fn and st are available.
func (st *state) spawnOf(fn *ssa.Function, ins ssa.Instruction) (spawnSite, bool) {
	switch ins := ins.(type) {
	case *ssa.Go:
		return spawnSite{ins: ins, fn: ins.Call.Value, arg: -1, args: ins.Call.Args, spawner: spawner{syncParam: -1}}, true
	case *ssa.Call:
		cc := ins.Common()
		if cc.IsInvoke() {
			if st != nil && fn != nil {
				_, spHits, _, _ := st.interfaceCallTargets(fn, cc)
				if len(spHits) > 0 {
					h := spHits[0]
					argIdx := h.sp.arg - 1
					if argIdx >= 0 && argIdx < len(cc.Args) {
						sp := h.sp
						sp.arg = argIdx
						if sp.wait == "" {
							sp.syncParam = -1
						}
						return spawnSite{ins: ins, fn: cc.Args[argIdx], arg: argIdx, via: h.name, spawner: sp}, true
					}
				}
			}
			return spawnSite{}, false
		}
		callee := cc.StaticCallee()
		if callee == nil {
			if st != nil && fn != nil {
				if targets, all := st.calledFunctions(fn, cc.Value); all {
					for _, t := range targets {
						if obj, ok := t.fn.Object().(*types.Func); ok {
							if sp, name, ok := spawnerForObj(obj); ok && sp.arg < len(cc.Args) {
								if sp.wait == "" {
									sp.syncParam = -1
								}
								return spawnSite{ins: ins, fn: cc.Args[sp.arg], arg: sp.arg, via: name, spawner: sp}, true
							}
						}
					}
				}
				if gf, _ := st.globalFuncFact(cc.Value); gf != nil {
					for _, name := range gf.SpawnerNames {
						if sp, ok := spawners[name]; ok && sp.arg < len(cc.Args) {
							if sp.wait == "" {
								sp.syncParam = -1
							}
							return spawnSite{ins: ins, fn: cc.Args[sp.arg], arg: sp.arg, via: name, spawner: sp}, true
						}
					}
				}
			}
			return spawnSite{}, false
		}
		if orig := callee.Origin(); orig != nil {
			callee = orig
		}
		var name string
		obj, hasObj := callee.Object().(*types.Func)
		if hasObj {
			name = obj.Origin().FullName()
		}
		// 1. Summary-driven polymorphic callback spawn effects.
		if st != nil {
			sum := st.summary(callee)
			for _, se := range sum.spawnEffects {
				if se.CallbackParam < 0 || se.CallbackParam >= len(cc.Args) {
					continue
				}
				via := name
				if via == "" {
					via = calleeName(callee)
				}
				sp := spawner{
					arg:           se.CallbackParam,
					repeated:      se.Repeated,
					wait:          se.WaitMethod,
					syncParam:     se.SyncParam,
					syncFieldPath: se.SyncFieldPath,
				}
				if se.Handler {
					sp.handlerMethod = "ServeHTTP"
				}
				// Preserve stdlib fallback overrides (e.g. handler/repeated/wait) when present.
				if fb, ok := spawners[name]; ok && fb.arg == se.CallbackParam {
					sp.repeated = sp.repeated || fb.repeated
					if fb.handlerMethod != "" {
						sp.handlerMethod = fb.handlerMethod
					}
					if sp.wait == "" && !sp.repeated && fb.wait != "" {
						sp.wait = fb.wait
						sp.syncParam = 0
						sp.syncFieldPath = ""
					}
				}
				if name == "time.AfterFunc" && timerCanRestart(ins) {
					sp.repeated = true
				}
				return spawnSite{ins: ins, fn: cc.Args[sp.arg], arg: sp.arg, via: via, spawner: sp}, true
			}
		}
		// 2. Standard library fallback table.
		if !hasObj {
			return spawnSite{}, false
		}
		sp, name, ok := spawnerForObj(obj)
		if !ok || sp.arg >= len(cc.Args) {
			return spawnSite{}, false
		}
		if sp.wait == "" {
			sp.syncParam = -1
		}
		if name == "time.AfterFunc" && timerCanRestart(ins) {
			sp.repeated = true
		}
		return spawnSite{ins: ins, fn: cc.Args[sp.arg], arg: sp.arg, via: name, spawner: sp}, true
	}
	return spawnSite{}, false
}

// timerCanRestart reports whether the *time.Timer returned by a time.AfterFunc call may receive
// (*time.Timer).Reset or escape to another function where Reset could be called.
func timerCanRestart(call *ssa.Call) bool {
	seen := map[ssa.Value]bool{}
	var walkVal func(v ssa.Value) bool
	var walkCell func(cell ssa.Value) bool

	walkCell = func(cell ssa.Value) bool {
		if seen[cell] {
			return false
		}
		seen[cell] = true
		if cell.Referrers() == nil {
			return true
		}
		for _, r := range *cell.Referrers() {
			switch r := r.(type) {
			case *ssa.DebugRef:
			case *ssa.Store:
				if r.Addr != cell {
					return true
				}
			case *ssa.UnOp:
				if r.Op != token.MUL {
					return true
				}
				if walkVal(r) {
					return true
				}
			case *ssa.MakeClosure:
				cf, ok := r.Fn.(*ssa.Function)
				if !ok {
					return true
				}
				for j, b := range r.Bindings {
					if b == cell && j < len(cf.FreeVars) {
						if walkCell(cf.FreeVars[j]) {
							return true
						}
					}
				}
			default:
				return true
			}
		}
		return false
	}

	walkVal = func(v ssa.Value) bool {
		if seen[v] {
			return false
		}
		seen[v] = true
		if v.Referrers() == nil {
			return true
		}
		for _, r := range *v.Referrers() {
			switch r := r.(type) {
			case *ssa.DebugRef, *ssa.BinOp:
			case *ssa.Phi:
				if walkVal(r) {
					return true
				}
			case *ssa.Store:
				if r.Val != v {
					return true
				}
				alloc, ok := r.Addr.(*ssa.Alloc)
				if !ok {
					return true
				}
				if walkCell(alloc) {
					return true
				}
			case *ssa.MakeClosure:
				cf, ok := r.Fn.(*ssa.Function)
				if !ok {
					return true
				}
				for j, b := range r.Bindings {
					if b == v && j < len(cf.FreeVars) {
						if walkVal(cf.FreeVars[j]) {
							return true
						}
					}
				}
			case ssa.CallInstruction:
				cc := r.Common()
				if cc.IsInvoke() || len(cc.Args) != 1 || cc.Args[0] != v {
					return true
				}
				callee := cc.StaticCallee()
				if callee == nil {
					return true
				}
				obj, ok := callee.Object().(*types.Func)
				if !ok || obj.FullName() != "(*time.Timer).Stop" {
					return true
				}
			default:
				return true
			}
		}
		return false
	}

	return walkVal(call)
}

// timerResetCalls returns the (*time.Timer).Reset calls in call.Parent() invoked on the timer
// returned by call.
func timerResetCalls(call *ssa.Call) []*ssa.Call {
	fn := call.Parent()
	seen := map[ssa.Value]bool{}
	var resets []*ssa.Call
	var walkVal func(v ssa.Value)
	var walkCell func(cell ssa.Value)

	walkCell = func(cell ssa.Value) {
		if seen[cell] || cell.Referrers() == nil {
			return
		}
		seen[cell] = true
		for _, r := range *cell.Referrers() {
			if u, ok := r.(*ssa.UnOp); ok && u.Op == token.MUL {
				walkVal(u)
			}
		}
	}

	walkVal = func(v ssa.Value) {
		if seen[v] || v.Referrers() == nil {
			return
		}
		seen[v] = true
		for _, r := range *v.Referrers() {
			switch r := r.(type) {
			case *ssa.Phi:
				walkVal(r)
			case *ssa.Store:
				if r.Val == v {
					if alloc, ok := r.Addr.(*ssa.Alloc); ok {
						walkCell(alloc)
					}
				}
			case *ssa.Call:
				cc := r.Common()
				if r.Parent() == fn && !cc.IsInvoke() && len(cc.Args) >= 1 && cc.Args[0] == v {
					if callee := cc.StaticCallee(); callee != nil {
						if obj, ok := callee.Object().(*types.Func); ok && obj.FullName() == "(*time.Timer).Reset" {
							resets = append(resets, r)
						}
					}
				}
			}
		}
	}

	walkVal(call)
	return resets
}

// fieldSpawnOf recognizes struct-field stores that register concurrent callbacks or handlers:
// http.Server.Handler, http.Server.ConnState, sync.Pool.New, and httptrace.ClientTrace hooks.
func fieldSpawnOf(ins ssa.Instruction) (spawnSite, bool) {
	st, ok := ins.(*ssa.Store)
	if !ok {
		return spawnSite{}, false
	}
	if c, isConst := st.Val.(*ssa.Const); isConst && c.IsNil() {
		return spawnSite{}, false
	}
	fa, ok := st.Addr.(*ssa.FieldAddr)
	if !ok {
		return spawnSite{}, false
	}
	ptr, ok := fa.X.Type().Underlying().(*types.Pointer)
	if !ok {
		return spawnSite{}, false
	}
	elem := ptr.Elem()
	qname := kinds.QualifiedName(elem)
	if qname == "" {
		return spawnSite{}, false
	}
	stType, ok := elem.Underlying().(*types.Struct)
	if !ok || fa.Field < 0 || fa.Field >= stType.NumFields() {
		return spawnSite{}, false
	}
	field := stType.Field(fa.Field)
	fname := field.Name()
	switch qname {
	case "net/http.Server":
		switch fname {
		case "Handler":
			return spawnSite{
				ins:     st,
				fn:      st.Val,
				arg:     -1,
				via:     "net/http.Server.Handler",
				spawner: spawner{repeated: true, handlerMethod: "ServeHTTP"},
			}, true
		case "ConnState":
			return spawnSite{
				ins:     st,
				fn:      st.Val,
				arg:     -1,
				via:     "net/http.Server.ConnState",
				spawner: spawner{repeated: true},
			}, true
		}
	case "sync.Pool":
		if fname == "New" {
			return spawnSite{
				ins:     st,
				fn:      st.Val,
				arg:     -1,
				via:     "sync.Pool.New",
				spawner: spawner{repeated: true},
			}, true
		}
	case "net/http/httptrace.ClientTrace":
		if _, isSig := field.Type().Underlying().(*types.Signature); isSig {
			return spawnSite{
				ins:     st,
				fn:      st.Val,
				arg:     -1,
				via:     "net/http/httptrace.ClientTrace." + fname,
				spawner: spawner{repeated: true},
			}, true
		}
	}
	return spawnSite{}, false
}

// isExecCmdStart reports whether c is a static call to (*os/exec.Cmd).Start.
func isExecCmdStart(c *ssa.Call) bool {
	if c == nil || c.Call.IsInvoke() {
		return false
	}
	callee := c.Call.StaticCallee()
	if callee == nil {
		return false
	}
	obj, ok := callee.Object().(*types.Func)
	return ok && obj.FullName() == "(*os/exec.Cmd).Start"
}

type execWriter struct {
	field string
	val   ssa.Value
}

// execCmdWriters returns non-*os.File writers stored into the Stdout or Stderr fields of cmd.
func execCmdWriters(cmd ssa.Value) []execWriter {
	var out []execWriter
	seen := map[ssa.Value]bool{}
	var walk func(v ssa.Value)
	walk = func(v ssa.Value) {
		if v == nil || seen[v] {
			return
		}
		seen[v] = true
		if u, ok := v.(*ssa.UnOp); ok && u.Op == token.MUL {
			if alloc, ok := u.X.(*ssa.Alloc); ok && alloc.Referrers() != nil {
				for _, r := range *alloc.Referrers() {
					if st, ok := r.(*ssa.Store); ok && st.Addr == alloc {
						walk(st.Val)
					}
					if ld, ok := r.(*ssa.UnOp); ok && ld.Op == token.MUL {
						walk(ld)
					}
				}
			}
		}
		if v.Referrers() == nil {
			return
		}
		for _, r := range *v.Referrers() {
			fa, ok := r.(*ssa.FieldAddr)
			if !ok || fa.X != v {
				continue
			}
			ptr, ok := fa.X.Type().Underlying().(*types.Pointer)
			if !ok {
				continue
			}
			stType, ok := ptr.Elem().Underlying().(*types.Struct)
			if !ok || fa.Field < 0 || fa.Field >= stType.NumFields() {
				continue
			}
			fname := stType.Field(fa.Field).Name()
			if fname != "Stdout" && fname != "Stderr" {
				continue
			}
			if fa.Referrers() == nil {
				continue
			}
			for _, fr := range *fa.Referrers() {
				st, ok := fr.(*ssa.Store)
				if !ok || st.Addr != fa {
					continue
				}
				if c, isConst := st.Val.(*ssa.Const); isConst && c.IsNil() {
					continue
				}
				val := st.Val
				if mi, ok := val.(*ssa.MakeInterface); ok {
					val = mi.X
				}
				if isOSFilePtr(val.Type()) {
					continue
				}
				out = append(out, execWriter{field: fname, val: val})
			}
		}
	}
	walk(cmd)
	return out
}

func isOSFilePtr(t types.Type) bool {
	p, ok := types.Unalias(t).(*types.Pointer)
	if !ok {
		return false
	}
	return kinds.QualifiedName(p.Elem()) == "os.File"
}

// receiver returns the sync value a spawner was called on (either the receiver for WaitGroup.Go
// or the sync parameter for a wrapper such as SafeGoWG(wg, fn)).
func (sp spawnSite) receiver() ssa.Value {
	if c, ok := sp.ins.(*ssa.Call); ok && sp.wait != "" && sp.syncParam >= 0 && sp.syncParam < len(c.Call.Args) {
		return c.Call.Args[sp.syncParam]
	}
	return nil
}

// what describes the move of v at this spawn site, for diagnostics.
func (sp spawnSite) what(v ssa.Value) string {
	_, closure := v.(*ssa.MakeClosure)
	switch {
	case sp.via == "":
		return "" // go statements keep their own wording (graph.goStmt)
	case sp.handlerMethod != "":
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
func (sp spawnSite) closure(st *state) (*ssa.Function, *ssa.MakeClosure) {
	mc, ok := sp.fn.(*ssa.MakeClosure)
	if !ok || st.soleSpawn(mc, false) != sp.ins {
		return nil, nil
	}
	return mc.Fn.(*ssa.Function), mc
}

// soleSpawn returns the spawn site that starts mc when that is mc's only use. With once set it also
// requires the site to be outside any loop, so each run of the parent starts exactly one instance.
func (st *state) soleSpawn(mc *ssa.MakeClosure, once bool) ssa.Instruction {
	var start ssa.Instruction
	for _, r := range *mc.Referrers() {
		if _, dbg := r.(*ssa.DebugRef); dbg {
			continue
		}
		sp, ok := st.spawnOf(mc.Parent(), r)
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
// handler value's named method (e.g. ServeHTTP, Handle, String).
func spawnedFunc(prog *ssa.Program, v ssa.Value, handlerMethod string) *ssa.Function {
	// Every turn moves to the operand of a conversion or a boxing, which is defined before it, so the
	// loop ends without a count.
	for {
		switch x := v.(type) {
		case *ssa.ChangeType:
			v = x.X
		case *ssa.MakeInterface:
			if handlerMethod == "" {
				return nil
			}
			// http.HandlerFunc(f) or expvar.Func(f) boxes a converted function; any other handler
			// runs its named interface method.
			if _, isFunc := x.X.Type().Underlying().(*types.Signature); isFunc {
				v = x.X
				continue
			}
			return methodOf(prog, x.X.Type(), handlerMethod)
		case *ssa.MakeClosure:
			return x.Fn.(*ssa.Function)
		case *ssa.Function:
			return x
		default:
			return nil
		}
	}
}

func methodOf(prog *ssa.Program, t types.Type, name string) *ssa.Function {
	sel := prog.MethodSets.MethodSet(t).Lookup(nil, name)
	if sel == nil {
		return nil
	}
	return prog.MethodValue(sel)
}
