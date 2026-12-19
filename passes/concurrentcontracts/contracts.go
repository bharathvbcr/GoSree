// Package concurrentcontracts checks standard-library concurrent container
// contracts without requiring source annotations.
//
// It enforces two high-confidence rules across 17 standard-library functions
// and methods on sync/atomic.Pointer[T], sync/atomic.Value, sync.Map,
// sync.Pool, and context.WithValue:
//
//  1. Use-after-publish / use-after-put: mutating a non-shareable value after
//     publishing it via Store, Swap, CompareAndSwap, LoadOrStore, or
//     context.WithValue, or using a value after returning it to sync.Pool.Put.
//  2. Writes through shared read-only loads: unguarded writes through values
//     loaded from Pointer.Load/Swap, Value.Load/Swap, or Map.Load/LoadAndDelete/
//     LoadOrStore/Swap. (*sync.Pool).Get is treated as returning a fresh owned
//     value.
//
// Analysis is restricted to direct calls and local/direct-call patterns so
// opaque interface calls, dynamic calls, and long-lived dependency structs do
// not produce false positives.
package concurrentcontracts

import (
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/buildssa"
	"golang.org/x/tools/go/ssa"
)

// Analyzer reports concurrent-container contract violations on
// sync/atomic.Pointer[T], sync/atomic.Value, sync.Map, sync.Pool, and
// context.WithValue.
var Analyzer = &analysis.Analyzer{
	Name:     "concurrentcontracts",
	Doc:      "check for mutations after publishing to concurrent containers and writes through shared read-only loads",
	Run:      run,
	Requires: []*analysis.Analyzer{buildssa.Analyzer},
}

// capContract specifies the publish/load contract of a standard-library
// concurrent container or context boundary.
type capContract struct {
	// publishArgs lists SSA argument indices (receiver is 0) whose non-shareable
	// payload is published or put into the concurrent container.
	publishArgs []int
	// what describes the publication in diagnostics.
	what string
	// freshResult says result 0 transfers a fresh owned value to the caller
	// (e.g. (*sync.Pool).Get).
	freshResult bool
	// sharedReadOnlyLoad says result 0 yields shared read-only memory
	// (e.g. (*sync/atomic.Pointer[T]).Load, (*sync/atomic.Value).Load, (*sync.Map).Load).
	sharedReadOnlyLoad bool
	// poolPut says the value is returned to a sync.Pool, so any post-put use
	// (read or write) before redefinition races with another goroutine's Get.
	poolPut bool
	// isCAS marks CompareAndSwap calls whose false branch did not publish.
	isCAS bool
	// isLoadOrStore marks LoadOrStore calls whose loaded==true branch did not publish.
	isLoadOrStore bool
	// displayName is the human-readable function/method name in diagnostics.
	displayName string
}

// capContracts defines the 17 standard-library concurrent-container rules.
var capContracts = map[string]capContract{
	"(*sync/atomic.Pointer[T]).Store": {
		publishArgs: []int{1},
		what:        "published via (*sync/atomic.Pointer).Store",
		displayName: "(*sync/atomic.Pointer).Store",
	},
	"(*sync/atomic.Pointer[T]).Swap": {
		publishArgs:        []int{1},
		what:               "published via (*sync/atomic.Pointer).Swap",
		sharedReadOnlyLoad: true,
		displayName:        "(*sync/atomic.Pointer).Swap",
	},
	"(*sync/atomic.Pointer[T]).CompareAndSwap": {
		publishArgs: []int{2},
		what:        "published via (*sync/atomic.Pointer).CompareAndSwap",
		isCAS:       true,
		displayName: "(*sync/atomic.Pointer).CompareAndSwap",
	},
	"(*sync/atomic.Pointer[T]).Load": {
		sharedReadOnlyLoad: true,
		displayName:        "(*sync/atomic.Pointer).Load",
	},
	"(*sync/atomic.Value).Store": {
		publishArgs: []int{1},
		what:        "published via (*sync/atomic.Value).Store",
		displayName: "(*sync/atomic.Value).Store",
	},
	"(*sync/atomic.Value).Swap": {
		publishArgs:        []int{1},
		what:               "published via (*sync/atomic.Value).Swap",
		sharedReadOnlyLoad: true,
		displayName:        "(*sync/atomic.Value).Swap",
	},
	"(*sync/atomic.Value).CompareAndSwap": {
		publishArgs: []int{2},
		what:        "published via (*sync/atomic.Value).CompareAndSwap",
		isCAS:       true,
		displayName: "(*sync/atomic.Value).CompareAndSwap",
	},
	"(*sync/atomic.Value).Load": {
		sharedReadOnlyLoad: true,
		displayName:        "(*sync/atomic.Value).Load",
	},
	"(*sync.Map).Store": {
		publishArgs: []int{1, 2},
		what:        "published via (*sync.Map).Store",
		displayName: "(*sync.Map).Store",
	},
	"(*sync.Map).Load": {
		sharedReadOnlyLoad: true,
		displayName:        "(*sync.Map).Load",
	},
	"(*sync.Map).LoadAndDelete": {
		sharedReadOnlyLoad: true,
		displayName:        "(*sync.Map).LoadAndDelete",
	},
	"(*sync.Map).LoadOrStore": {
		publishArgs:        []int{1, 2},
		what:               "published via (*sync.Map).LoadOrStore",
		sharedReadOnlyLoad: true,
		isLoadOrStore:      true,
		displayName:        "(*sync.Map).LoadOrStore",
	},
	"(*sync.Map).Swap": {
		publishArgs:        []int{1, 2},
		what:               "published via (*sync.Map).Swap",
		sharedReadOnlyLoad: true,
		displayName:        "(*sync.Map).Swap",
	},
	"(*sync.Map).CompareAndSwap": {
		publishArgs: []int{3},
		what:        "published via (*sync.Map).CompareAndSwap",
		isCAS:       true,
		displayName: "(*sync.Map).CompareAndSwap",
	},
	"(*sync.Pool).Put": {
		publishArgs: []int{1},
		what:        "returned to (*sync.Pool).Put",
		poolPut:     true,
		displayName: "(*sync.Pool).Put",
	},
	"(*sync.Pool).Get": {
		freshResult: true,
		displayName: "(*sync.Pool).Get",
	},
	"context.WithValue": {
		publishArgs: []int{1, 2},
		what:        "stored in context via context.WithValue",
		displayName: "context.WithValue",
	},
}

type checker struct {
	pass     *analysis.Pass
	ssaPkg   *ssa.Package
	cls      *shareableClassifier
	reported map[reportKey]bool
	mutCache map[paramKey]bool
}

type reportKey struct {
	file string
	line int
}

type paramKey struct {
	fn  *ssa.Function
	idx int
}

func run(pass *analysis.Pass) (any, error) {
	ssaRes := pass.ResultOf[buildssa.Analyzer].(*buildssa.SSA)
	if ssaRes == nil || ssaRes.Pkg == nil {
		return nil, nil
	}
	c := &checker{
		pass:     pass,
		ssaPkg:   ssaRes.Pkg,
		cls:      newShareableClassifier(),
		reported: make(map[reportKey]bool),
		mutCache: make(map[paramKey]bool),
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
	held := heldMutexes(fn)
	c.checkPublishCalls(fn, held)
	c.checkSharedLoads(fn, held)
}

// matchContract matches a direct static call (or concrete bound method wrapper)
// against the 17 standard-library concurrent-container contracts. Opaque
// interface calls and dynamic calls return false.
func matchContract(cc *ssa.CallCommon) (capContract, bool) {
	if cc == nil || cc.IsInvoke() {
		return capContract{}, false
	}
	callee := cc.StaticCallee()
	if callee == nil {
		return capContract{}, false
	}
	bound := strings.HasPrefix(callee.Synthetic, "bound method wrapper")
	thunk := strings.HasPrefix(callee.Synthetic, "thunk") || strings.HasSuffix(callee.Name(), "$thunk")
	if o := callee.Origin(); o != nil {
		callee = o
	}
	obj, ok := callee.Object().(*types.Func)
	if !ok {
		return capContract{}, false
	}
	if (bound || thunk) && obj.Signature().Recv() != nil && types.IsInterface(obj.Signature().Recv().Type()) {
		return capContract{}, false
	}
	ct, ok := capContracts[obj.Origin().FullName()]
	if !ok {
		return capContract{}, false
	}
	if bound && len(ct.publishArgs) > 0 {
		shifted := make([]int, 0, len(ct.publishArgs))
		for _, idx := range ct.publishArgs {
			if idx >= 1 {
				shifted = append(shifted, idx-1)
			}
		}
		ct.publishArgs = shifted
	}
	return ct, true
}

func unwrapPublishedArg(v ssa.Value) ssa.Value {
	for {
		switch x := v.(type) {
		case *ssa.MakeInterface:
			v = x.X
		case *ssa.ChangeInterface:
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		default:
			return v
		}
	}
}

// checkPublishCalls checks for post-publish mutations (or any post-put use for
// sync.Pool.Put) on non-shareable values passed to direct concurrent-container
// publish calls.
func (c *checker) checkPublishCalls(fn *ssa.Function, held map[ssa.Instruction]bool) {
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			call, ok := ins.(ssa.CallInstruction)
			if !ok {
				continue
			}
			cc := call.Common()
			ct, ok := matchContract(cc)
			if !ok || len(ct.publishArgs) == 0 {
				continue
			}
			for _, argIdx := range ct.publishArgs {
				if argIdx < 0 || argIdx >= len(cc.Args) {
					continue
				}
				raw := unwrapPublishedArg(cc.Args[argIdx])
				if raw == nil || c.shouldSkipPublished(raw) {
					continue
				}
				c.checkPostPublish(fn, call, ct, raw, held)
			}
		}
	}
}

func (c *checker) shouldSkipPublished(v ssa.Value) bool {
	switch v.(type) {
	case *ssa.Const, *ssa.Function, *ssa.Builtin, *ssa.Global:
		return true
	}
	return c.cls.shareable(v.Type())
}

func (c *checker) checkPostPublish(
	fn *ssa.Function,
	pubCall ssa.CallInstruction,
	ct capContract,
	pubVal ssa.Value,
	held map[ssa.Instruction]bool,
) {
	// If pubVal was loaded from a local variable cell (e.g. a captured or
	// address-taken local), track the cell so subsequent loads from the same
	// cell are recognized until the cell is overwritten (e.g. x = pool.Get()).
	var cell *ssa.Alloc
	if load, ok := pubVal.(*ssa.UnOp); ok && load.Op == token.MUL {
		if a, ok := load.X.(*ssa.Alloc); ok {
			cell = a
		}
	}

	// Build local alias set rooted at pubVal (and cell, if present).
	aliases := c.collectLocalAliases(pubVal, cell)

	// Identify conditional branches where publication did NOT happen
	// (CompareAndSwap returning false, or LoadOrStore returning loaded==true).
	killEdge := c.findNonPublishEdge(fn, pubCall, ct)

	// Forward CFG search from pubCall to find post-publish mutations (or uses
	// for Pool.Put) before redefinition.
	pubDef, _ := pubVal.(ssa.Instruction)
	type workItem struct {
		b    *ssa.BasicBlock
		from int
	}
	visited := make([]bool, len(fn.Blocks))
	queue := []workItem{{b: pubCall.Block(), from: indexInBlock(pubCall) + 1}}

	for len(queue) > 0 {
		it := queue[0]
		queue = queue[1:]
		killed := false

		for i := it.from; i < len(it.b.Instrs); i++ {
			ins := it.b.Instrs[i]
			if _, dbg := ins.(*ssa.DebugRef); dbg {
				continue
			}
			// Redefinition of the SSA value itself kills the published instance
			// (e.g., loop iteration allocating a fresh object).
			if pubDef != nil && ins == pubDef {
				killed = true
				break
			}
			// Overwriting the local cell (e.g., x = pool.Get().([]byte)) kills
			// the published instance held in that cell.
			if cell != nil {
				if st, ok := ins.(*ssa.Store); ok && st.Addr == cell {
					killed = true
					break
				}
			}

			if ct.poolPut {
				if c.instrUsesAny(ins, aliases, cell) {
					pos := posOf(ins, pubCall)
					c.reportf(pos, "use of %s after it was %s (line %d)",
						describeValue(pubVal), ct.what, c.lineOf(pubCall.Pos()))
					killed = true
					break
				}
			} else {
				if !held[ins] && c.instrMutatesAny(ins, aliases) {
					pos := posOf(ins, pubCall)
					c.reportf(pos, "mutation of %s after it was %s (line %d)",
						describeValue(pubVal), ct.what, c.lineOf(pubCall.Pos()))
					killed = true
					break
				}
			}
		}
		if killed {
			continue
		}
		for _, succ := range it.b.Succs {
			if killEdge != nil && killEdge(it.b, succ) {
				continue
			}
			if succ.Index >= 0 && succ.Index < len(visited) && !visited[succ.Index] {
				visited[succ.Index] = true
				queue = append(queue, workItem{b: succ, from: 0})
			}
		}
	}

	// Check deferred calls registered before the publish call: they run on
	// function return, which is after publication.
	c.checkDeferredPostPublish(fn, pubCall, ct, pubVal, aliases, cell, held)
}

func (c *checker) checkDeferredPostPublish(
	fn *ssa.Function,
	pubCall ssa.CallInstruction,
	ct capContract,
	pubVal ssa.Value,
	aliases map[ssa.Value]bool,
	cell *ssa.Alloc,
	held map[ssa.Instruction]bool,
) {
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			d, ok := ins.(*ssa.Defer)
			if !ok {
				continue
			}
			// Only check defers that dominate or precede pubCall; defers after
			// pubCall are already visited by the forward CFG walk.
			if !dominates(d, pubCall) {
				continue
			}
			if ct.poolPut {
				if c.instrUsesAny(d, aliases, cell) {
					c.reportf(posOf(d, pubCall), "deferred call uses %s after it was %s (line %d)",
						describeValue(pubVal), ct.what, c.lineOf(pubCall.Pos()))
				}
			} else if !held[d] && c.instrMutatesAny(d, aliases) {
				c.reportf(posOf(d, pubCall), "deferred call mutates %s after it was %s (line %d)",
					describeValue(pubVal), ct.what, c.lineOf(pubCall.Pos()))
			}
		}
	}
}

// findNonPublishEdge returns a predicate matching CFG edges where a conditional
// publish (CompareAndSwap or LoadOrStore) definitely did not publish the value.
func (c *checker) findNonPublishEdge(fn *ssa.Function, pubCall ssa.CallInstruction, ct capContract) func(from, to *ssa.BasicBlock) bool {
	callVal, ok := pubCall.(*ssa.Call)
	if !ok || (!ct.isCAS && !ct.isLoadOrStore) {
		return nil
	}
	var targetBool ssa.Value
	killWhenTrue := false
	if ct.isCAS {
		// CompareAndSwap returns bool: false means NOT published.
		targetBool = callVal
		killWhenTrue = false
	} else if ct.isLoadOrStore {
		// LoadOrStore returns (actual any, loaded bool): loaded==true means NOT published.
		if callVal.Referrers() != nil {
			for _, ref := range *callVal.Referrers() {
				if ext, ok := ref.(*ssa.Extract); ok && ext.Tuple == callVal && ext.Index == 1 {
					targetBool = ext
					killWhenTrue = true
					break
				}
			}
		}
	}
	if targetBool == nil {
		return nil
	}
	return func(from, to *ssa.BasicBlock) bool {
		if len(from.Instrs) == 0 || len(from.Succs) != 2 {
			return false
		}
		iff, ok := from.Instrs[len(from.Instrs)-1].(*ssa.If)
		if !ok {
			return false
		}
		cond, negated := unwrapBoolCond(iff.Cond)
		if cond != targetBool {
			return false
		}
		trueSucc, falseSucc := from.Succs[0], from.Succs[1]
		if negated {
			trueSucc, falseSucc = falseSucc, trueSucc
		}
		if killWhenTrue {
			return to == trueSucc
		}
		return to == falseSucc
	}
}

// collectLocalAliases collects local SSA values directly derived from root
// (field addresses, index addresses, slices, conversions, type assertions, and
// reference-typed loads from derived addresses). It does not cross opaque calls.
func (c *checker) collectLocalAliases(root ssa.Value, cell *ssa.Alloc) map[ssa.Value]bool {
	aliases := map[ssa.Value]bool{root: true}
	queue := []ssa.Value{root}
	if cell != nil {
		aliases[cell] = true
		queue = append(queue, cell)
	}

	add := func(v ssa.Value) {
		if v == nil || aliases[v] {
			return
		}
		if c.cls.shareable(v.Type()) {
			return
		}
		aliases[v] = true
		queue = append(queue, v)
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
			case *ssa.TypeAssert:
				if x.X == cur {
					add(x)
				}
			case *ssa.Extract:
				if x.Tuple == cur && x.Index == 0 {
					if _, isTA := cur.(*ssa.TypeAssert); isTA {
						add(x)
					}
				}
			case *ssa.UnOp:
				if x.Op == token.MUL && x.X == cur {
					// Follow loads of reference types (pointer, map, slice,
					// non-shareable interface) or loads of the local cell itself.
					// Do NOT follow value-struct copies like `cp := *snap`.
					if cur == cell || c.cls.isReferenceType(x.Type()) {
						add(x)
					}
				}
			case *ssa.Phi:
				add(x)
			}
		}
	}
	return aliases
}

func (c *checker) instrUsesAny(ins ssa.Instruction, aliases map[ssa.Value]bool, cell *ssa.Alloc) bool {
	if _, isPhi := ins.(*ssa.Phi); isPhi {
		return false
	}
	// Storing a new value into the local cell is a redefinition, not a use.
	if st, ok := ins.(*ssa.Store); ok && cell != nil && st.Addr == cell {
		return false
	}
	// Pure address/conversion derivations are not themselves observable uses;
	// their consumers (loads, stores, calls, returns) are.
	switch ins.(type) {
	case *ssa.FieldAddr, *ssa.IndexAddr, *ssa.Slice, *ssa.ChangeType, *ssa.ChangeInterface, *ssa.MakeInterface:
		return false
	}
	// A nil check (e.g. `if b != nil`) is not an unsafe memory access.
	if bin, ok := ins.(*ssa.BinOp); ok && (bin.Op == token.EQL || bin.Op == token.NEQ) {
		if isNilConst(bin.X) || isNilConst(bin.Y) {
			return false
		}
	}
	var buf [8]*ssa.Value
	for _, op := range ins.Operands(buf[:0]) {
		if op != nil && *op != nil && aliases[*op] {
			return true
		}
	}
	return false
}

func isNilConst(v ssa.Value) bool {
	k, ok := v.(*ssa.Const)
	return ok && k.IsNil()
}

type writeSite struct {
	addr ssa.Value
}

func writeOf(ins ssa.Instruction) (writeSite, bool) {
	switch ins := ins.(type) {
	case *ssa.Store:
		return writeSite{addr: ins.Addr}, true
	case *ssa.MapUpdate:
		return writeSite{addr: ins.Map}, true
	case *ssa.Call:
		if b, ok := ins.Call.Value.(*ssa.Builtin); ok && len(ins.Call.Args) > 0 {
			switch b.Name() {
			case "delete", "clear", "copy", "append":
				return writeSite{addr: ins.Call.Args[0]}, true
			}
		}
	}
	return writeSite{}, false
}

func (c *checker) instrMutatesAny(ins ssa.Instruction, aliases map[ssa.Value]bool) bool {
	if w, ok := writeOf(ins); ok {
		return aliases[w.addr]
	}
	// Direct static call to a same-package function/method that directly mutates
	// its parameter. Stay silent on opaque interface calls and dynamic calls.
	if call, ok := ins.(ssa.CallInstruction); ok {
		cc := call.Common()
		if !cc.IsInvoke() {
			if callee := cc.StaticCallee(); callee != nil && callee.Pkg == c.ssaPkg && len(callee.Blocks) > 0 {
				for i, arg := range cc.Args {
					if aliases[arg] && c.directMutatesParam(callee, i, 0) {
						return true
					}
				}
			}
		}
	}
	return false
}

// directMutatesParam reports whether a same-package function directly mutates
// memory reachable from parameter idx (bounded to direct calls; silent on
// opaque interface/dynamic calls and mutex-guarded writes).
func (c *checker) directMutatesParam(fn *ssa.Function, idx int, depth int) bool {
	if fn == nil || idx < 0 || idx >= len(fn.Params) || len(fn.Blocks) == 0 {
		return false
	}
	key := paramKey{fn: fn, idx: idx}
	if res, ok := c.mutCache[key]; ok {
		return res
	}
	if depth > 4 {
		return false
	}
	// Prevent infinite recursion on cyclic call graphs.
	c.mutCache[key] = false

	param := fn.Params[idx]
	if c.cls.shareable(param.Type()) || isSelfSynchronizing(param.Type()) {
		return false
	}
	aliases := c.collectLocalAliases(param, nil)
	held := heldMutexes(fn)

	mutates := false
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			if held[ins] {
				continue
			}
			if w, ok := writeOf(ins); ok && aliases[w.addr] {
				mutates = true
				break
			}
			if call, ok := ins.(ssa.CallInstruction); ok {
				cc := call.Common()
				if !cc.IsInvoke() {
					if callee := cc.StaticCallee(); callee != nil && callee.Pkg == c.ssaPkg && len(callee.Blocks) > 0 {
						for i, arg := range cc.Args {
							if aliases[arg] && c.directMutatesParam(callee, i, depth+1) {
								mutates = true
								break
							}
						}
					}
				}
			}
			if mutates {
				break
			}
		}
		if mutates {
			break
		}
	}
	c.mutCache[key] = mutates
	return mutates
}

// sharedOrigin records the stdlib Load/Swap/LoadOrStore/LoadAndDelete site
// from which a shared read-only value originated.
type sharedOrigin struct {
	name string
	pos  token.Pos
}

// checkSharedLoads checks for unguarded writes through values loaded from
// sharedReadOnlyLoad contracts.
func (c *checker) checkSharedLoads(fn *ssa.Function, held map[ssa.Instruction]bool) {
	origins := make(map[ssa.Value]sharedOrigin)
	var queue []ssa.Value

	seed := func(v ssa.Value, orig sharedOrigin) {
		if v == nil || c.cls.shareable(v.Type()) {
			return
		}
		if _, exists := origins[v]; exists {
			return
		}
		origins[v] = orig
		queue = append(queue, v)
	}

	// Step 1: Seed direct calls to sharedReadOnlyLoad contracts.
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			call, ok := ins.(*ssa.Call)
			if !ok {
				continue
			}
			ct, ok := matchContract(call.Common())
			if !ok || !ct.sharedReadOnlyLoad {
				continue
			}
			orig := sharedOrigin{name: ct.displayName, pos: call.Pos()}
			if _, isTuple := call.Type().(*types.Tuple); isTuple {
				if call.Referrers() != nil {
					for _, ref := range *call.Referrers() {
						if ext, ok := ref.(*ssa.Extract); ok && ext.Tuple == call && ext.Index == 0 {
							seed(ext, orig)
						}
					}
				}
			} else {
				seed(call, orig)
			}
		}
	}
	if len(queue) == 0 {
		return
	}

	// Step 2: Propagate locally through derivations and reference-typed loads.
	// Local value copies (e.g. `cp := *snap; cp.Limit = 99`) are NOT seeded.
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		orig := origins[cur]
		refs := cur.Referrers()
		if refs == nil {
			continue
		}
		for _, r := range *refs {
			switch x := r.(type) {
			case *ssa.FieldAddr:
				if x.X == cur {
					seed(x, orig)
				}
			case *ssa.IndexAddr:
				if x.X == cur {
					seed(x, orig)
				}
			case *ssa.Slice:
				if x.X == cur {
					seed(x, orig)
				}
			case *ssa.TypeAssert:
				if x.X == cur {
					seed(x, orig)
				}
			case *ssa.Extract:
				if x.Tuple == cur && x.Index == 0 {
					if _, isTA := cur.(*ssa.TypeAssert); isTA {
						seed(x, orig)
					}
				}
			case *ssa.ChangeInterface:
				if x.X == cur {
					seed(x, orig)
				}
			case *ssa.ChangeType:
				if x.X == cur {
					seed(x, orig)
				}
			case *ssa.Phi:
				seed(x, orig)
			case *ssa.UnOp:
				if x.Op == token.MUL && x.X == cur && c.cls.isReferenceType(x.Type()) {
					seed(x, orig)
				}
			case *ssa.Store:
				// If a shared reference value is stored into a local cell,
				// loads from that cell inherit the shared origin.
				if x.Val == cur {
					if cell, ok := x.Addr.(*ssa.Alloc); ok && c.cls.isReferenceType(cur.Type()) {
						if cell.Referrers() != nil {
							for _, cr := range *cell.Referrers() {
								if ld, ok := cr.(*ssa.UnOp); ok && ld.Op == token.MUL && ld.X == cell {
									seed(ld, orig)
								}
							}
						}
					}
				}
			}
		}
	}

	// Step 3: Report unguarded writes through any derived shared-load value.
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			if held[ins] {
				continue
			}
			if w, ok := writeOf(ins); ok {
				if orig, isShared := origins[w.addr]; isShared {
					c.reportf(posOf(ins, ins),
						"write through shared value loaded from %s (line %d)",
						orig.name, c.lineOf(orig.pos))
				}
				continue
			}
			// Direct static call to a same-package mutating helper.
			if call, ok := ins.(ssa.CallInstruction); ok {
				cc := call.Common()
				if !cc.IsInvoke() {
					if callee := cc.StaticCallee(); callee != nil && callee.Pkg == c.ssaPkg && len(callee.Blocks) > 0 {
						for i, arg := range cc.Args {
							if orig, isShared := origins[arg]; isShared && c.directMutatesParam(callee, i, 0) {
								c.reportf(posOf(ins, ins),
									"shared value loaded from %s (line %d) passed to %s, which mutates it",
									orig.name, c.lineOf(orig.pos), callee.Name())
								break
							}
						}
					}
				}
			}
		}
	}
}

func posOf(ins ssa.Instruction, fallback ssa.Instruction) token.Pos {
	if p := ins.Pos(); p.IsValid() {
		return p
	}
	if b := ins.Block(); b != nil {
		idx := indexInBlock(ins)
		if idx >= 0 {
			for _, x := range b.Instrs[idx+1:] {
				if p := x.Pos(); p.IsValid() {
					return p
				}
			}
		}
	}
	if fallback != nil {
		return fallback.Pos()
	}
	return token.NoPos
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
	case *ssa.Parameter:
		return "parameter " + x.Name()
	case *ssa.FreeVar:
		return "captured variable " + x.Name()
	case *ssa.UnOp:
		return describeValue(x.X)
	case *ssa.FieldAddr:
		return describeValue(x.X)
	case *ssa.IndexAddr:
		return describeValue(x.X)
	case *ssa.Slice:
		return describeValue(x.X)
	case *ssa.ChangeType:
		return describeValue(x.X)
	case *ssa.ChangeInterface:
		return describeValue(x.X)
	case *ssa.MakeInterface:
		return describeValue(x.X)
	case *ssa.TypeAssert:
		return describeValue(x.X)
	case *ssa.Extract:
		return describeValue(x.Tuple)
	case *ssa.MakeSlice:
		return "slice"
	case *ssa.MakeMap:
		return "map"
	case *ssa.Call:
		if fn := x.Call.StaticCallee(); fn != nil {
			return "value from " + fn.Name()
		}
		return "call result"
	default:
		return "value"
	}
}
