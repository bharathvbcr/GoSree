// Package forkjoin checks structured fork-join synchronization for locally
// spawned goroutines without requiring source annotations.
//
// Supported join patterns:
//   - go func() with channel send, select send, or close/defer close release,
//     joined by parent receive (<-c, _, _ = <-c, or for range c).
//   - Balanced local sync.WaitGroup (Add/Done/Wait, including defer wg.Done()).
//   - (*sync.WaitGroup).Go and (*golang.org/x/sync/errgroup.Group).Go/TryGo
//     joined by Wait on the same receiver (including in loops).
//   - time.AfterFunc and context.AfterFunc joined by Stop() returning true (or
//     channel release inside the callback).
//
// Analysis is restricted to high-confidence local spawn sites and locally
// allocated variables/arguments. It stays silent on opaque interface calls,
// dynamic calls, HTTP handlers, and long-lived dependency structs.
package forkjoin

import (
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/buildssa"
	"golang.org/x/tools/go/ssa"
)

// Analyzer reports pre-join accesses to local state moved into a locally
// spawned goroutine or callback.
var Analyzer = &analysis.Analyzer{
	Name:     "forkjoin",
	Doc:      "check for pre-join accesses to local state captured by or passed to locally spawned goroutines",
	Run:      run,
	Requires: []*analysis.Analyzer{buildssa.Analyzer},
}

// pointerShareable lists standard-library named types whose pointer (*T) is
// safe for concurrent use by multiple goroutines.
var pointerShareable = map[string]bool{
	"sync.Mutex":          true,
	"sync.RWMutex":        true,
	"sync.WaitGroup":      true,
	"sync.Once":           true,
	"sync.Cond":           true,
	"sync.Map":            true,
	"sync.Pool":           true,
	"sync/atomic.Bool":    true,
	"sync/atomic.Int32":   true,
	"sync/atomic.Int64":   true,
	"sync/atomic.Uint32":  true,
	"sync/atomic.Uint64":  true,
	"sync/atomic.Uintptr": true,
	"sync/atomic.Pointer": true,
	"sync/atomic.Value":   true,
	"testing.T":           true,
	"testing.B":           true,
	"testing.F":           true,
	"time.Location":       true,
	"regexp.Regexp":       true,
	"log.Logger":          true,
	"log/slog.Logger":     true,
}

var valueShareable = map[string]bool{
	"testing.TB":         true,
	"context.Context":    true,
	"context.CancelFunc": true,
	"error":              true,
	"time.Time":          true,
	"reflect.Type":       true,
	"net.Listener":       true,
}

type shareableClassifier struct {
	memo map[types.Type]bool
}

func newShareableClassifier() *shareableClassifier {
	return &shareableClassifier{memo: make(map[types.Type]bool)}
}

func qualifiedTypeName(t types.Type) string {
	n, ok := types.Unalias(t).(*types.Named)
	if !ok {
		return ""
	}
	obj := n.Origin().Obj()
	if obj.Pkg() == nil {
		return obj.Name()
	}
	return obj.Pkg().Path() + "." + obj.Name()
}

func (c *shareableClassifier) shareable(t types.Type) bool {
	if t == nil {
		return true
	}
	if v, ok := c.memo[t]; ok {
		return v
	}
	c.memo[t] = false
	v := c.compute(t)
	c.memo[t] = v
	return v
}

func (c *shareableClassifier) compute(t types.Type) bool {
	t = types.Unalias(t)
	if name := qualifiedTypeName(t); name != "" && valueShareable[name] {
		return true
	}
	switch u := t.Underlying().(type) {
	case *types.Basic:
		return u.Kind() != types.UnsafePointer
	case *types.Pointer:
		elem := types.Unalias(u.Elem())
		return pointerShareable[qualifiedTypeName(elem)]
	case *types.Chan:
		return true
	case *types.Struct:
		for i := range u.NumFields() {
			if !c.shareable(u.Field(i).Type()) {
				return false
			}
		}
		return true
	case *types.Array:
		return c.shareable(u.Elem())
	case *types.Tuple:
		for i := range u.Len() {
			if !c.shareable(u.At(i).Type()) {
				return false
			}
		}
		return true
	}
	return false
}

// spawner describes a structured one-shot callback spawner.
type spawner struct {
	arg  int
	wait string
}

var spawners = map[string]spawner{
	"time.AfterFunc":                            {arg: 1},
	"context.AfterFunc":                         {arg: 1},
	"(*sync.WaitGroup).Go":                      {arg: 1, wait: "(*sync.WaitGroup).Wait"},
	"(*golang.org/x/sync/errgroup.Group).Go":    {arg: 1, wait: "(*golang.org/x/sync/errgroup.Group).Wait"},
	"(*golang.org/x/sync/errgroup.Group).TryGo": {arg: 1, wait: "(*golang.org/x/sync/errgroup.Group).Wait"},
}

type spawnSite struct {
	ins  ssa.Instruction // *ssa.Go or *ssa.Call
	fn   ssa.Value
	arg  int
	args []ssa.Value
	via  string
	spawner
}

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
		name := obj.FullName()
		sp, ok := spawners[name]
		if !ok || sp.arg >= len(cc.Args) {
			return spawnSite{}, false
		}
		return spawnSite{ins: ins, fn: cc.Args[sp.arg], arg: sp.arg, via: name, spawner: sp}, true
	}
	return spawnSite{}, false
}

func (sp spawnSite) receiver() ssa.Value {
	if c, ok := sp.ins.(*ssa.Call); ok && sp.wait != "" && len(c.Call.Args) > 0 {
		return c.Call.Args[0]
	}
	return nil
}

func (sp spawnSite) closure() (*ssa.Function, *ssa.MakeClosure) {
	mc, ok := sp.fn.(*ssa.MakeClosure)
	if !ok || soleSpawn(mc, false) != sp.ins {
		return nil, nil
	}
	f, ok := mc.Fn.(*ssa.Function)
	if !ok {
		return nil, nil
	}
	return f, mc
}

// soleSpawn returns the spawn site that starts mc when that is mc's only use.
// With once set it also requires the site to be outside any loop.
func soleSpawn(mc *ssa.MakeClosure, once bool) ssa.Instruction {
	if mc.Referrers() == nil {
		return nil
	}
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

type checker struct {
	pass     *analysis.Pass
	cls      *shareableClassifier
	reported map[reportKey]bool
}

type reportKey struct {
	file string
	line int
}

func run(pass *analysis.Pass) (any, error) {
	ssaRes := pass.ResultOf[buildssa.Analyzer].(*buildssa.SSA)
	if ssaRes == nil || ssaRes.Pkg == nil {
		return nil, nil
	}
	c := &checker{
		pass:     pass,
		cls:      newShareableClassifier(),
		reported: make(map[reportKey]bool),
	}
	for _, fn := range ssaRes.SrcFuncs {
		if fn == nil || len(fn.Blocks) == 0 {
			continue
		}
		c.checkFunction(fn)
	}
	return nil, nil
}

func (c *checker) reportf(pos token.Pos, format string, args ...any) {
	if !pos.IsValid() {
		return
	}
	p := c.pass.Fset.Position(pos)
	k := reportKey{file: p.Filename, line: p.Line}
	if c.reported[k] {
		return
	}
	c.reported[k] = true
	c.pass.Reportf(pos, format, args...)
}

func (c *checker) lineOf(pos token.Pos) int {
	if !pos.IsValid() {
		return 0
	}
	return c.pass.Fset.Position(pos).Line
}

func (c *checker) checkFunction(fn *ssa.Function) {
	// Quick scan for any spawn sites in fn.
	var spawns []spawnSite
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			if sp, ok := spawnOf(ins); ok {
				spawns = append(spawns, sp)
			}
		}
	}
	if len(spawns) == 0 {
		return
	}

	finals := finalCells(c.cls, fn)
	held := heldMutexes(fn)

	for _, sp := range spawns {
		c.checkSpawn(fn, sp, finals, held)
	}
}

type movedVar struct {
	parentVal ssa.Value
	childVal  ssa.Value
}

func (c *checker) checkSpawn(
	parent *ssa.Function,
	sp spawnSite,
	finals map[ssa.Value]bool,
	held map[ssa.Instruction]bool,
) {
	f, mc := sp.closure()
	if f == nil || len(f.Blocks) == 0 {
		return
	}

	// Collect locally allocated captured variables and passed arguments.
	// Stay silent on parameters, receivers, globals, and shareable types so we
	// do not inherit IMM_BLOCKED false positives on long-lived dependency structs.
	var moved []movedVar
	for j, b := range mc.Bindings {
		if j >= len(f.FreeVars) {
			break
		}
		if !c.isLocalMutableVar(b, finals) {
			continue
		}
		moved = append(moved, movedVar{parentVal: b, childVal: f.FreeVars[j]})
	}
	for i, a := range sp.args {
		if i >= len(f.Params) {
			break
		}
		if !c.isLocalMutableVar(a, finals) {
			continue
		}
		moved = append(moved, movedVar{parentVal: a, childVal: f.Params[i]})
	}
	if len(moved) == 0 {
		return
	}

	if funcUsesAtomic(f) {
		// Lock-free sync/atomic synchronization is outside structured fork-join.
		return
	}

	joins := c.computeJoins(parent, sp, f, mc, moved)
	childLocks := funcUsesMutex(f)

	for _, mv := range moved {
		cWrites := childWritesValue(f, mv.childVal)
		pAliases := collectLocalValues(mv.parentVal)

		for _, w := range pAliases {
			u, ok := useAfter(sp.ins, w, joins)
			if !ok {
				continue
			}
			// If the parent holds a mutex at the access and the child also uses
			// a mutex, suppress to avoid false positives on lock-guarded state.
			if childLocks && held[u.at] {
				continue
			}
			// Require at least one side to write (concurrent reads are not a race).
			if !cWrites && !isParentWrite(u.at, pAliases) {
				continue
			}
			spawnLine := c.lineOf(sp.ins.Pos())
			if u.synced {
				c.reportf(u.pos, "access to %s after synchronization that does not join goroutine spawned at line %d",
					describeValue(mv.parentVal), spawnLine)
			} else {
				c.reportf(u.pos, "access to %s before goroutine spawned at line %d joins",
					describeValue(mv.parentVal), spawnLine)
			}
			break
		}

		// Also check deferred calls registered before the spawn that touch mv.parentVal.
		c.checkDeferredUses(parent, sp, mv, pAliases, cWrites)
	}
}

func (c *checker) checkDeferredUses(
	parent *ssa.Function,
	sp spawnSite,
	mv movedVar,
	pAliases []ssa.Value,
	cWrites bool,
) {
	after := reachableAfter(sp.ins)
	aliasSet := make(map[ssa.Value]bool, len(pAliases))
	for _, a := range pAliases {
		aliasSet[a] = true
	}
	for _, b := range parent.Blocks {
		for _, ins := range b.Instrs {
			d, ok := ins.(*ssa.Defer)
			if !ok || after(d) {
				continue
			}
			var buf [8]*ssa.Value
			for _, op := range d.Operands(buf[:0]) {
				if op != nil && *op != nil && aliasSet[*op] {
					if cWrites || isParentWrite(d, pAliases) {
						c.reportf(posOf(d, sp.ins), "deferred call uses %s after goroutine spawned at line %d",
							describeValue(mv.parentVal), c.lineOf(sp.ins.Pos()))
					}
					break
				}
			}
		}
	}
}

func (c *checker) isLocalMutableVar(v ssa.Value, finals map[ssa.Value]bool) bool {
	if v == nil || finals[v] || c.cls.shareable(v.Type()) {
		return false
	}
	switch x := v.(type) {
	case *ssa.Alloc:
		// Skip WaitGroup/chan sync objects (sync objects are shareable or chan cells).
		if isWaitGroupPtr(x.Type()) || isChanCell(x.Type()) {
			return false
		}
		return true
	case *ssa.MakeSlice, *ssa.MakeMap:
		return true
	case *ssa.Phi:
		if len(x.Edges) == 0 {
			return false
		}
		for _, e := range x.Edges {
			if _, isAlloc := e.(*ssa.Alloc); !isAlloc {
				return false
			}
		}
		return true
	}
	return false
}

// collectLocalValues collects v and its direct local derivations (field/index
// addresses, slices, conversions, type assertions, phis) within the parent.
func collectLocalValues(root ssa.Value) []ssa.Value {
	seen := map[ssa.Value]bool{root: true}
	out := []ssa.Value{root}
	for head := 0; head < len(out); head++ {
		cur := out[head]
		refs := cur.Referrers()
		if refs == nil {
			continue
		}
		for _, r := range *refs {
			var next ssa.Value
			switch x := r.(type) {
			case *ssa.FieldAddr:
				if x.X == cur {
					next = x
				}
			case *ssa.IndexAddr:
				if x.X == cur {
					next = x
				}
			case *ssa.Slice:
				if x.X == cur {
					next = x
				}
			case *ssa.ChangeType:
				if x.X == cur {
					next = x
				}
			case *ssa.ChangeInterface:
				if x.X == cur {
					next = x
				}
			case *ssa.MakeInterface:
				if x.X == cur {
					next = x
				}
			}
			if next != nil && !seen[next] {
				seen[next] = true
				out = append(out, next)
			}
		}
	}
	return out
}

func isParentWrite(ins ssa.Instruction, pAliases []ssa.Value) bool {
	aliasSet := make(map[ssa.Value]bool, len(pAliases))
	for _, a := range pAliases {
		aliasSet[a] = true
	}
	switch x := ins.(type) {
	case *ssa.Store:
		return aliasSet[x.Addr]
	case *ssa.MapUpdate:
		return aliasSet[x.Map]
	case *ssa.Call:
		if b, ok := x.Call.Value.(*ssa.Builtin); ok && len(x.Call.Args) > 0 {
			switch b.Name() {
			case "delete", "clear", "copy", "append":
				return aliasSet[x.Call.Args[0]]
			}
		}
	case *ssa.MakeClosure:
		// Re-capturing in a loop (e.g. loopOfGoroutines) is handled when child writes.
		return false
	}
	return false
}

// childRegion collects all SSA values in f reachable from the moved roots,
// including values captured by nested closures created inside f.
func childRegion(f *ssa.Function, roots []ssa.Value) (vals map[ssa.Value]bool, escapes bool) {
	vals = make(map[ssa.Value]bool)
	var queue []ssa.Value
	add := func(v ssa.Value) {
		if v != nil && !vals[v] {
			vals[v] = true
			queue = append(queue, v)
		}
	}
	for _, r := range roots {
		add(r)
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		refs := cur.Referrers()
		if refs == nil {
			continue
		}
		for _, r := range *refs {
			switch x := r.(type) {
			case *ssa.DebugRef:
			case *ssa.FieldAddr:
				if x.X == cur {
					add(x)
				}
			case *ssa.IndexAddr:
				if x.X == cur {
					add(x)
				}
			case *ssa.Slice:
				if x.X == cur {
					add(x)
				}
			case *ssa.ChangeType:
				if x.X == cur {
					add(x)
				}
			case *ssa.ChangeInterface:
				if x.X == cur {
					add(x)
				}
			case *ssa.MakeInterface:
				if x.X == cur {
					add(x)
				}
			case *ssa.UnOp:
				if x.Op == token.MUL && x.X == cur {
					// If it's a pointer/slice/map/interface load, keep tracking it.
					if !isBasicValue(x.Type()) {
						add(x)
					}
				}
			case *ssa.Phi:
				add(x)
			case *ssa.MakeClosure:
				// A nested closure capturing the moved value keeps a reference to it.
				add(x)
			case *ssa.Go:
				// Moving it on to another goroutine means someone else still holds it.
				escapes = true
			case *ssa.Send:
				if x.X == cur {
					escapes = true
				}
			case *ssa.Store:
				// Storing the moved value into a global or external struct escapes it.
				if x.Val == cur {
					if _, isGlobal := x.Addr.(*ssa.Global); isGlobal {
						escapes = true
					}
				}
			case *ssa.Call:
				// Spawning a callback with it (e.g. time.AfterFunc) moves it on.
				if _, isSpawn := spawnOf(x); isSpawn {
					escapes = true
				}
			}
		}
	}
	return vals, escapes
}

func isBasicValue(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Kind() != types.UnsafePointer
}

func childWritesValue(f *ssa.Function, root ssa.Value) bool {
	vals, escapes := childRegion(f, []ssa.Value{root})
	if escapes {
		return true
	}
	for _, b := range f.Blocks {
		for _, ins := range b.Instrs {
			switch x := ins.(type) {
			case *ssa.Store:
				if vals[x.Addr] {
					return true
				}
			case *ssa.MapUpdate:
				if vals[x.Map] {
					return true
				}
			case *ssa.Call:
				if b, ok := x.Call.Value.(*ssa.Builtin); ok && len(x.Call.Args) > 0 {
					switch b.Name() {
					case "delete", "clear", "copy", "append":
						if vals[x.Call.Args[0]] {
							return true
						}
					}
					continue
				}
				// Check if a nested closure capturing the variable is called and writes it.
				if mc, ok := x.Call.Value.(*ssa.MakeClosure); ok && vals[mc] {
					if nested, ok := mc.Fn.(*ssa.Function); ok {
						for j, bnd := range mc.Bindings {
							if vals[bnd] && j < len(nested.FreeVars) && childWritesValue(nested, nested.FreeVars[j]) {
								return true
							}
						}
					}
				}
			case *ssa.Defer:
				if mc, ok := x.Call.Value.(*ssa.MakeClosure); ok && vals[mc] {
					if nested, ok := mc.Fn.(*ssa.Function); ok {
						for j, bnd := range mc.Bindings {
							if vals[bnd] && j < len(nested.FreeVars) && childWritesValue(nested, nested.FreeVars[j]) {
								return true
							}
						}
					}
				}
			}
		}
	}
	return false
}

// computeJoins returns the parent instructions that provably join the goroutine
// started at sp. Extracted from GoSree/passes/ownership/forkjoin.go.
func (c *checker) computeJoins(
	parent *ssa.Function,
	sp spawnSite,
	f *ssa.Function,
	mc *ssa.MakeClosure,
	moved []movedVar,
) map[ssa.Instruction]bool {
	roots := make([]ssa.Value, 0, len(moved))
	for _, mv := range moved {
		roots = append(roots, mv.childVal)
	}
	region, escapes := childRegion(f, roots)
	if escapes {
		// Moved on or kept elsewhere: someone still holds it after f's release.
		return nil
	}

	var accesses []ssa.Instruction
	var defers []*ssa.Defer
	for _, b := range f.Blocks {
		for _, ins := range b.Instrs {
			if _, dbg := ins.(*ssa.DebugRef); dbg {
				continue
			}
			var buf [8]*ssa.Value
			for _, op := range ins.Operands(buf[:0]) {
				if op != nil && *op != nil && region[*op] {
					accesses = append(accesses, ins)
					if d, ok := ins.(*ssa.Defer); ok {
						defers = append(defers, d)
					}
					break
				}
			}
		}
	}

	var out map[ssa.Instruction]bool
	join := func(ins ssa.Instruction) {
		if out == nil {
			out = map[ssa.Instruction]bool{}
		}
		out[ins] = true
	}

	// WaitGroup.Go / errgroup.Group.Go / TryGo join at Wait on the same receiver
	// (including when started in a loop).
	if recv := sp.receiver(); recv != nil {
		for _, w := range waitCalls(parent, recv, sp.wait) {
			join(w)
		}
	}

	// In a loop, a channel receive, WaitGroup.Done, or Stop does not say which
	// instance of f it synchronized with.
	if soleSpawn(mc, true) == nil {
		return out
	}

	// time.AfterFunc / context.AfterFunc join on the true branch of Stop().
	if callIns, ok := sp.ins.(*ssa.Call); ok && (sp.via == "time.AfterFunc" || sp.via == "context.AfterFunc") {
		for _, iff := range stopIfJoins(parent, callIns, sp.via) {
			join(iff)
		}
	}

	// Captured local channel or balanced sync.WaitGroup.
	for _, b := range mc.Bindings {
		so := syncObject(parent, b)
		if so == nil {
			continue
		}
		rels := so.releases[f]
		if len(rels) == 0 || !releasedClean(rels, accesses, defers) {
			continue
		}
		if so.isChan && len(so.releases) != 1 {
			continue
		}
		for _, a := range so.acquires {
			join(a)
		}
	}
	return out
}

// waitCalls returns the non-deferred calls to the wait method on recv in fn.
func waitCalls(fn *ssa.Function, recv ssa.Value, wait string) []ssa.Instruction {
	if recv.Referrers() == nil {
		return nil
	}
	var out []ssa.Instruction
	for _, r := range *recv.Referrers() {
		c, ok := r.(*ssa.Call)
		if !ok || c.Call.IsInvoke() || len(c.Call.Args) == 0 || c.Call.Args[0] != recv || c.Parent() != fn {
			continue
		}
		callee := c.Call.StaticCallee()
		if callee == nil {
			continue
		}
		if obj, ok := callee.Object().(*types.Func); ok && obj.FullName() == wait {
			out = append(out, c)
		}
	}
	return out
}

// stopIfJoins returns the *ssa.If instructions in fn whose branch condition
// checks (*time.Timer).Stop (for time.AfterFunc) or stop() (for context.AfterFunc)
// on spawnCall.
func stopIfJoins(fn *ssa.Function, spawnCall *ssa.Call, via string) []*ssa.If {
	var out []*ssa.If
	isSpawnHandle := func(v ssa.Value) bool {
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
	isStopCall := func(v ssa.Value) bool {
		c, ok := v.(*ssa.Call)
		if !ok || c.Call.IsInvoke() || c.Parent() != fn {
			return false
		}
		switch via {
		case "time.AfterFunc":
			if len(c.Call.Args) != 1 || !isSpawnHandle(c.Call.Args[0]) {
				return false
			}
			callee := c.Call.StaticCallee()
			if callee == nil {
				return false
			}
			obj, ok := callee.Object().(*types.Func)
			return ok && obj.FullName() == "(*time.Timer).Stop"
		case "context.AfterFunc":
			return len(c.Call.Args) == 0 && isSpawnHandle(c.Call.Value)
		}
		return false
	}
	for _, b := range fn.Blocks {
		if len(b.Instrs) == 0 {
			continue
		}
		iff, ok := b.Instrs[len(b.Instrs)-1].(*ssa.If)
		if !ok {
			continue
		}
		cond, _ := unwrapBoolCond(iff.Cond)
		if isStopCall(cond) {
			out = append(out, iff)
		}
	}
	return out
}

// releasedClean reports whether no access to the moved memory can run after any
// release, accounting for deferred calls in LIFO order.
func releasedClean(rels, accesses []ssa.Instruction, defers []*ssa.Defer) bool {
	for _, r := range rels {
		if d, ok := r.(*ssa.Defer); ok {
			for _, d2 := range defers {
				if d2 == d || reachableAfter(d2)(d) {
					return false
				}
			}
			continue
		}
		if len(defers) > 0 {
			return false
		}
		after := reachableAfter(r)
		for _, a := range accesses {
			if after(a) {
				return false
			}
		}
	}
	return true
}

// syncObj records every operation on one local channel or WaitGroup made in parent.
type syncObj struct {
	isChan    bool
	acquires  []ssa.Instruction
	releases  map[*ssa.Function][]ssa.Instruction
	closures  map[*ssa.Function]*ssa.MakeClosure
	adds      []*ssa.Call
	cellStore *ssa.Store
}

func syncObject(parent *ssa.Function, o ssa.Value) *syncObj {
	so := &syncObj{
		releases: map[*ssa.Function][]ssa.Instruction{},
		closures: map[*ssa.Function]*ssa.MakeClosure{},
	}
	ok := false
	switch o := o.(type) {
	case *ssa.MakeChan:
		so.isChan = true
		ok = so.walk(parent, o, true)
	case *ssa.Alloc:
		switch {
		case isWaitGroupPtr(o.Type()):
			ok = so.walk(parent, o, true)
		case isChanCell(o.Type()):
			so.isChan = true
			ok = so.walkCell(parent, o, true)
		}
	}
	if !ok {
		return nil
	}
	if !so.isChan && !so.waitGroupOK() {
		return nil
	}
	return so
}

func isChanCell(t types.Type) bool {
	p, ok := t.(*types.Pointer)
	if !ok {
		return false
	}
	_, ok = p.Elem().Underlying().(*types.Chan)
	return ok
}

func isWaitGroupPtr(t types.Type) bool {
	p, ok := t.(*types.Pointer)
	if !ok {
		return false
	}
	n, ok := p.Elem().(*types.Named)
	if !ok {
		return false
	}
	obj := n.Obj()
	return obj.Pkg() != nil && obj.Pkg().Path() == "sync" && obj.Name() == "WaitGroup"
}

func (so *syncObj) walkCell(fn *ssa.Function, cell ssa.Value, inParent bool) bool {
	if cell.Referrers() == nil {
		return false
	}
	for _, r := range *cell.Referrers() {
		switch r := r.(type) {
		case *ssa.DebugRef:
		case *ssa.MakeClosure:
			if !inParent {
				return false
			}
			cf := r.Fn.(*ssa.Function)
			so.closures[cf] = r
			for j, b := range r.Bindings {
				if b == cell && !so.walkCell(cf, cf.FreeVars[j], false) {
					return false
				}
			}
		case *ssa.Store:
			mk, ok := r.Val.(*ssa.MakeChan)
			if !inParent || r.Addr != cell || !ok || so.cellStore != nil {
				return false
			}
			so.cellStore = r
			if !so.walk(fn, mk, inParent) {
				return false
			}
		case *ssa.UnOp:
			if r.Op != token.MUL || !so.walk(fn, r, inParent) {
				return false
			}
		default:
			return false
		}
	}
	return so.cellStore != nil
}

func (so *syncObj) walk(fn *ssa.Function, v ssa.Value, inParent bool) bool {
	if v.Referrers() == nil {
		return false
	}
	for _, r := range *v.Referrers() {
		switch r := r.(type) {
		case *ssa.DebugRef:
		case *ssa.Store:
			if r != so.cellStore || r.Val != v {
				return false
			}
		case *ssa.MakeClosure:
			if !inParent {
				return false
			}
			cf := r.Fn.(*ssa.Function)
			so.closures[cf] = r
			for j, b := range r.Bindings {
				if b == v && !so.walk(cf, cf.FreeVars[j], false) {
					return false
				}
			}
		case *ssa.UnOp:
			if !so.isChan || r.Op != token.ARROW {
				return false
			}
			if inParent {
				so.acquires = append(so.acquires, r)
			}
		case *ssa.Send:
			if !so.isChan || r.X == v {
				return false
			}
			so.releases[fn] = append(so.releases[fn], r)
		case *ssa.Select:
			if !so.isChan {
				return false
			}
			for stateIdx, s := range r.States {
				if s.Send == v {
					return false
				}
				if s.Chan == v && s.Dir == types.SendOnly {
					so.releases[fn] = append(so.releases[fn], r)
				}
				if inParent && s.Chan == v && s.Dir == types.RecvOnly {
					for _, iff := range selectRecvIfs(r, stateIdx) {
						so.acquires = append(so.acquires, iff)
					}
				}
			}
		case *ssa.Call:
			if !so.call(fn, r, r.Common(), v, inParent, false) {
				return false
			}
		case *ssa.Defer:
			if !so.call(fn, r, r.Common(), v, inParent, true) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func (so *syncObj) call(fn *ssa.Function, ins ssa.Instruction, cc *ssa.CallCommon, v ssa.Value, inParent, deferred bool) bool {
	if cc.IsInvoke() || cc.Value == v {
		return false
	}
	if b, ok := cc.Value.(*ssa.Builtin); ok {
		if !so.isChan {
			return false
		}
		switch b.Name() {
		case "len", "cap":
			return true
		case "close":
			so.releases[fn] = append(so.releases[fn], ins)
			return true
		}
		return false
	}
	callee := cc.StaticCallee()
	if so.isChan || callee == nil || len(cc.Args) == 0 || cc.Args[0] != v || slices.Contains(cc.Args[1:], v) {
		return false
	}
	obj, ok := callee.Object().(*types.Func)
	if !ok {
		return false
	}
	switch obj.FullName() {
	case "(*sync.WaitGroup).Add":
		c, isCall := ins.(*ssa.Call)
		if !inParent || !isCall {
			return false
		}
		so.adds = append(so.adds, c)
	case "(*sync.WaitGroup).Done":
		if inParent {
			return false
		}
		so.releases[fn] = append(so.releases[fn], ins)
	case "(*sync.WaitGroup).Wait":
		if inParent && !deferred {
			so.acquires = append(so.acquires, ins)
		}
	default:
		return false
	}
	return true
}

func (so *syncObj) waitGroupOK() bool {
	var starts []ssa.Instruction
	for cf, rels := range so.releases {
		mc := so.closures[cf]
		if mc == nil {
			return false
		}
		start := soleSpawn(mc, true)
		if start == nil {
			return false
		}
		for _, a := range rels {
			after := reachableAfter(a)
			for _, b := range rels {
				if after(b) {
					return false
				}
			}
		}
		starts = append(starts, start)
	}
	var sum int64
	for _, a := range so.adds {
		c, ok := a.Call.Args[1].(*ssa.Const)
		if !ok || c.Value == nil {
			return false
		}
		k := c.Int64()
		if k <= 0 || reachableAfter(a)(a) {
			return false
		}
		for _, s := range starts {
			if !dominates(a, s) {
				return false
			}
		}
		sum += k
	}
	return sum == int64(len(starts))
}

func describeValue(v ssa.Value) string {
	switch x := v.(type) {
	case *ssa.Alloc:
		switch x.Comment {
		case "complit":
			return "composite literal"
		case "makeslice":
			return "slice"
		case "slicelit":
			return "slice literal"
		case "new":
			return "allocated value"
		case "":
			return "value"
		default:
			return "variable " + x.Comment
		}
	case *ssa.MakeSlice:
		return "slice"
	case *ssa.MakeMap:
		return "map"
	default:
		return "value"
	}
}
