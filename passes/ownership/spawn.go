package ownership

import (
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/kinds"
	"github.com/bharathvbcr/gosree/internal/spawners"
	"github.com/bharathvbcr/gosree/internal/ssautil"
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
	// syncParam is the argument index of the sync object (e.g. receiver 0 for WaitGroup.Go, or
	// parameter 0 for SafeGoWG(wg, fn)), or -1 when Wait == "".
	syncParam int
	// syncFieldPath is an optional bounded field path on syncParam (e.g. ".routinesGroup" for
	// (r *Raft).goFunc(fn)), or "" when syncParam itself is the sync object.
	syncFieldPath string
}

// spawnOf returns the spawn site ins is, if any, using standard library entries from internal/spawners.
// Prefer (st *state).spawnOf when state is available so summary-driven wrappers, interface invokes,
// and dynamic function variables are resolved.
func spawnOf(ins ssa.Instruction) (spawnSite, bool) {
	switch ins := ins.(type) {
	case *ssa.Go:
		return spawnSite{ins: ins, fn: ins.Call.Value, rawFn: ins.Call.Value, arg: -1, args: ins.Call.Args, syncParam: -1}, true
	case *ssa.Call:
		m, ok := spawners.MatchCall(ins.Common())
		if !ok {
			return spawnSite{}, false
		}
		if m.Name == "time.AfterFunc" && timerCanRestart(ins) {
			m.Spec.Repeated = true
		}
		syncParam := -1
		if m.Spec.Wait != "" {
			syncParam = 0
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
			syncParam:  syncParam,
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

func spawnSiteFromSpec(callIns *ssa.Call, name string, spec spawners.Spec, argOffset int) (spawnSite, bool) {
	cc := callIns.Common()
	argIdx := spec.CallbackArg - argOffset
	if argIdx < 0 || argIdx >= len(cc.Args) {
		return spawnSite{}, false
	}
	rawCB := cc.Args[argIdx]
	if spec.SkipNil && spawners.IsNil(rawCB) {
		return spawnSite{}, false
	}
	cb := rawCB
	if spec.Boxed {
		cb = spawners.UnwrapBoxed(rawCB)
	}
	spec.CallbackArg = argIdx
	var payloads []ssa.Value
	var payloadIndices []int
	for _, p := range spec.PayloadArgs {
		pIdx := p - argOffset
		if pIdx >= 0 && pIdx < len(cc.Args) {
			payloads = append(payloads, cc.Args[pIdx])
			payloadIndices = append(payloadIndices, pIdx)
		}
	}
	syncParam := -1
	if spec.Wait != "" && argOffset == 0 {
		syncParam = 0
	}
	return spawnSite{
		ins:        callIns,
		fn:         cb,
		rawFn:      rawCB,
		arg:        argIdx,
		args:       payloads,
		argIndices: payloadIndices,
		via:        name,
		Spec:       spec,
		syncParam:  syncParam,
	}, true
}

// spawnOf returns the spawn site ins is in fn, resolving standard library spawners, summary-driven
// polymorphic wrapper SpawnEffects, interface invokes, and dynamic function variables.
func (st *state) spawnOf(fn *ssa.Function, ins ssa.Instruction) (spawnSite, bool) {
	if sp, ok := spawnOf(ins); ok {
		return sp, true
	}
	callIns, ok := ins.(*ssa.Call)
	if !ok || st == nil {
		return spawnSite{}, false
	}
	cc := callIns.Common()
	if cc.IsInvoke() {
		if fn != nil {
			_, spHits, _, _ := st.interfaceCallTargets(fn, cc)
			if len(spHits) > 0 {
				h := spHits[0]
				if site, ok := spawnSiteFromSpec(callIns, h.name, h.sp, 1); ok {
					return site, true
				}
			}
		}
		return spawnSite{}, false
	}
	if callee := cc.StaticCallee(); callee != nil {
		if orig := callee.Origin(); orig != nil {
			callee = orig
		}
		var name string
		if obj, hasObj := callee.Object().(*types.Func); hasObj {
			name = obj.Origin().FullName()
		}
		sum := st.summary(callee)
		for _, se := range sum.spawnEffects {
			if se.CallbackParam < 0 || se.CallbackParam >= len(cc.Args) {
				continue
			}
			via := name
			if via == "" {
				via = calleeName(callee)
			}
			spec := spawners.Spec{
				CallbackArg: se.CallbackParam,
				Repeated:    se.Repeated,
				Wait:        se.WaitMethod,
			}
			if se.Handler {
				spec.HandlerMethod = "ServeHTTP"
			}
			syncParam := se.SyncParam
			syncFieldPath := se.SyncFieldPath
			if fb, ok := spawners.Lookup(name); ok && fb.CallbackArg == se.CallbackParam {
				spec.Repeated = spec.Repeated || fb.Repeated
				if fb.HandlerMethod != "" {
					spec.HandlerMethod = fb.HandlerMethod
				}
				if spec.Wait == "" && !spec.Repeated && fb.Wait != "" {
					spec.Wait = fb.Wait
					syncParam = 0
					syncFieldPath = ""
				}
			}
			if spec.Wait == "" {
				syncParam = -1
			}
			cb := cc.Args[se.CallbackParam]
			return spawnSite{
				ins:           callIns,
				fn:            cb,
				rawFn:         cb,
				arg:           se.CallbackParam,
				via:           via,
				Spec:          spec,
				syncParam:     syncParam,
				syncFieldPath: syncFieldPath,
			}, true
		}
		return spawnSite{}, false
	}
	if fn != nil {
		if targets, all := st.calledFunctions(fn, cc.Value); all {
			for _, t := range targets {
				if obj, ok := t.fn.Object().(*types.Func); ok {
					if name, spec, ok := spawners.LookupFunc(obj); ok {
						if site, ok := spawnSiteFromSpec(callIns, name, spec, 0); ok {
							return site, true
						}
					}
				}
			}
		}
		if gf, _ := st.globalFuncFact(cc.Value); gf != nil {
			for _, name := range gf.SpawnerNames {
				if spec, ok := spawners.Lookup(name); ok {
					if site, ok := spawnSiteFromSpec(callIns, name, spec, 0); ok {
						return site, true
					}
				}
			}
		}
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
	walkCell := func(cell ssa.Value) {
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
				ins:   st,
				fn:    st.Val,
				rawFn: st.Val,
				arg:   -1,
				via:   "net/http.Server.Handler",
				Spec:  spawners.Spec{Repeated: true, HandlerMethod: "ServeHTTP"},
			}, true
		case "ConnState":
			return spawnSite{
				ins:   st,
				fn:    st.Val,
				rawFn: st.Val,
				arg:   -1,
				via:   "net/http.Server.ConnState",
				Spec:  spawners.Spec{Repeated: true},
			}, true
		}
	case "sync.Pool":
		if fname == "New" {
			return spawnSite{
				ins:   st,
				fn:    st.Val,
				rawFn: st.Val,
				arg:   -1,
				via:   "sync.Pool.New",
				Spec:  spawners.Spec{Repeated: true},
			}, true
		}
	case "net/http/httptrace.ClientTrace":
		if _, isSig := field.Type().Underlying().(*types.Signature); isSig {
			return spawnSite{
				ins:   st,
				fn:    st.Val,
				rawFn: st.Val,
				arg:   -1,
				via:   "net/http/httptrace.ClientTrace." + fname,
				Spec:  spawners.Spec{Repeated: true},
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

type execStream struct {
	field string
	val   ssa.Value
}

// execCmdStreams returns the values stored into the given fields (Stdin, Stdout, Stderr) of cmd that
// goroutines which Start launches read or write. An *os.File goes to the child itself.
func execCmdStreams(cmd ssa.Value, fields ...string) []execStream {
	var out []execStream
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
			if !slices.Contains(fields, fname) {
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
				if ci, ok := val.(*ssa.ChangeInterface); ok {
					val = ci.X
				}
				if mi, ok := val.(*ssa.MakeInterface); ok {
					val = mi.X
				}
				if isOSFilePtr(val.Type()) || isParallelStream(val.Type()) {
					continue
				}
				out = append(out, execStream{field: fname, val: val})
			}
		}
	}
	walk(cmd)
	return out
}

// lentReader is a reader that Start lends to a goroutine as the Stdin of a command.
type lentReader struct {
	v ssa.Value
	// started begins the code that runs only if Start succeeded; nil if its error is ignored.
	started *ssa.BasicBlock
}

// lentStdin returns the reader that start lends, if a use of it before Wait is certain to be a race: it is one
// of the standard library's that keep a position and have no lock, nothing but this function has the
// command, so no one else can wait for it, and it is plain where Start succeeded.
func lentStdin(start *ssa.Call) *lentReader {
	cmd := start.Call.Args[0]
	if _, ok := cmd.(*ssa.UnOp); ok {
		return nil // read from a variable or a field that something else may have too
	}
	in := execCmdStreams(cmd, "Stdin")
	if len(in) != 1 || !isPlainReader(in[0].val.Type()) || cmd.Referrers() == nil {
		return nil
	}
	for _, r := range *cmd.Referrers() {
		switch r := r.(type) {
		case *ssa.DebugRef:
		case *ssa.FieldAddr:
			if asksForNil(r) {
				return nil // cmd.Process == nil tells whether Start failed too
			}
		case *ssa.Call:
			f := r.Call.StaticCallee()
			if f == nil || f.Signature.Recv() == nil || r.Call.Args[0] != cmd {
				return nil
			}
		default:
			return nil
		}
	}
	started, ok := startedAt(start)
	if !ok {
		return nil
	}
	return &lentReader{v: in[0].val, started: started}
}

// asksForNil reports whether a value read from f is compared with nil.
func asksForNil(f *ssa.FieldAddr) bool {
	for _, r := range *f.Referrers() {
		if v, ok := r.(*ssa.UnOp); ok && slices.ContainsFunc(*v.Referrers(), func(r ssa.Instruction) bool {
			cmp, ok := r.(*ssa.BinOp)
			return ok && isNilComparison(cmp, v)
		}) {
			return true
		}
	}
	return false
}

// startedAt returns the block that begins the code which runs only if start succeeded, and nil if its error
// is ignored. It reports false unless the error is compared with nil once, for a branch, and otherwise only
// used where Start failed: any other use may be a second test.
func startedAt(start *ssa.Call) (*ssa.BasicBlock, bool) {
	var uses []ssa.Instruction
	var test *ssa.If
	var ok, failed *ssa.BasicBlock
	for _, r := range *start.Referrers() {
		if _, debug := r.(*ssa.DebugRef); debug {
			continue
		}
		cmp, isCmp := r.(*ssa.BinOp)
		if test != nil || !isCmp || !isNilComparison(cmp, start) || len(*cmp.Referrers()) != 1 {
			uses = append(uses, r)
			continue
		}
		if test, isCmp = (*cmp.Referrers())[0].(*ssa.If); !isCmp {
			return nil, false
		}
		failed, ok = test.Block().Succs[0], test.Block().Succs[1]
		if cmp.Op == token.EQL {
			failed, ok = ok, failed
		}
	}
	if test == nil {
		return nil, len(uses) == 0
	}
	for _, u := range uses {
		if len(failed.Preds) != 1 || !failed.Dominates(u.Block()) {
			return nil, false
		}
	}
	return ok, len(ok.Preds) == 1
}

// calledBy reports whether ins calls a method of the reader that a read at the same time is a race with, where
// Start succeeded. A deferred call runs later, no read changes the Size, and what is Buffered is changed only if
// something was read ahead before Start.
func (l *lentReader) calledBy(ins ssa.Instruction) bool {
	c, ok := ins.(*ssa.Call)
	if !ok || (l.started != nil && !l.started.Dominates(c.Block())) {
		return false
	}
	f := c.Call.StaticCallee()
	return f != nil && f.Signature.Recv() != nil && c.Call.Args[0] == l.v && f.Name() != "Size" && f.Name() != "Buffered"
}

func isPlainReader(t types.Type) bool {
	p, ok := types.Unalias(t).(*types.Pointer)
	if !ok {
		return false
	}
	switch kinds.QualifiedName(p.Elem()) {
	case "bytes.Buffer", "bytes.Reader", "strings.Reader", "bufio.Reader":
		return true
	}
	return false
}

// isParallelStream reports whether t is a stream that is documented as safe to use from several goroutines
// at once: an end of an io.Pipe or a network connection.
func isParallelStream(t types.Type) bool {
	t = types.Unalias(t)
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	switch kinds.QualifiedName(t) {
	case "io.PipeReader", "io.PipeWriter", "net.Conn", "net.TCPConn", "net.UnixConn", "crypto/tls.Conn":
		return true
	}
	return false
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
	if c, ok := sp.ins.(*ssa.Call); ok && sp.Wait != "" && sp.syncParam >= 0 && sp.syncParam < len(c.Call.Args) {
		return c.Call.Args[sp.syncParam]
	}
	return nil
}

// what describes the move of v at this spawn site, for diagnostics.
func (sp spawnSite) what(v ssa.Value) string {
	_, closure := spawners.UnwrapBoxed(v).(*ssa.MakeClosure)
	switch {
	case sp.via == "":
		return "" // go statements keep their own wording (graph.goStmt)
	case sp.HandlerMethod != "":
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

// soleSpawn returns the spawn site that starts mc when that is mc's only use. With once set it also
// requires the site to be outside any loop, so each run of the parent starts exactly one instance.
func (st *state) soleSpawn(mc *ssa.MakeClosure, once bool) ssa.Instruction {
	return soleSpawnWithState(st, mc, once)
}

func soleSpawn(mc *ssa.MakeClosure, once bool) ssa.Instruction {
	return soleSpawnWithState(nil, mc, once)
}

func soleSpawnWithState(st *state, mc *ssa.MakeClosure, once bool) ssa.Instruction {
	var start ssa.Instruction
	for _, r := range *mc.Referrers() {
		if _, dbg := r.(*ssa.DebugRef); dbg {
			continue
		}
		sp, ok := spawnOfWithState(st, r, mc)
		if !ok || start != nil || sp.fn != mc || usedAsArg(r, mc, sp.arg) {
			return nil
		}
		start = r
	}
	if start == nil || (once && ssautil.ReachableAfter(start)(start)) {
		return nil
	}
	return start
}

// spawnOfWithState extends spawnOf to also recognise summary-driven SpawnEffects and static calls
// to functions whose summary marks the callback parameter as spawned (FuncFact.Spawns), such as
// (*raftState).goFunc.
func spawnOfWithState(st *state, ins ssa.Instruction, target ssa.Value) (spawnSite, bool) {
	if st != nil {
		if sp, ok := st.spawnOf(ins.Parent(), ins); ok {
			return sp, true
		}
	} else if sp, ok := spawnOf(ins); ok {
		return sp, true
	}
	if st == nil {
		return spawnSite{}, false
	}
	c, ok := ins.(*ssa.Call)
	if !ok {
		return spawnSite{}, false
	}
	cc := c.Common()
	if cc.IsInvoke() {
		return spawnSite{}, false
	}
	callee := cc.StaticCallee()
	if callee == nil {
		return spawnSite{}, false
	}
	sum := st.summary(callee)
	for i, a := range cc.Args {
		if (target == nil || a == target) && sum.spawns(i) {
			return spawnSite{ins: ins, fn: a, rawFn: a, arg: i, via: calleeName(callee), syncParam: -1}, true
		}
	}
	return spawnSite{}, false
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
