package wholeprog

import (
	"fmt"
	"go/token"
	"go/types"
	"strconv"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/kinds"
)

// wpLockMode mirrors lockRead / lockWrite for whole-program mutex verification.
type wpLockMode uint8

const (
	wpLockNone wpLockMode = iota
	wpLockRead
	wpLockWrite
)

type wpGuardPath struct {
	root  ssa.Value
	steps string
}

type wpLockset map[wpGuardPath]wpLockMode

func (s wpLockset) clone() wpLockset {
	out := make(wpLockset, len(s))
	for k, v := range s {
		out[k] = v
	}
	return out
}

func wpMeet(a, b wpLockset) wpLockset {
	if a == nil {
		return b.clone()
	}
	out := wpLockset{}
	for k, m := range a {
		if n, ok := b[k]; ok {
			out[k] = min(m, n)
		}
	}
	return out
}

func wpSameLockset(a, b wpLockset) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// concurrentCtx represents a distinct concurrent execution context.
// Context ID -1 represents a multi-goroutine context (repeated HTTP handler, goroutine in a loop,
// or function reached from multiple distinct goroutines).
// Positive IDs represent a unique singleton goroutine spawned once before/during main.
const multiGoroutineCtx = -1

// analyzePhases performs whole-program phase separation (init vs concurrent), mutex-guard
// verification across concurrent functions, startup-frozen inference, and goroutine-confined
// inference.
func (wp *Program) analyzePhases() {
	if wp.BudgetCut || wp.CallGraph == nil {
		return
	}

	// 1. Identify concurrent dispatch sites and partition functions into InitPhase vs Concurrent.
	//    Track for each concurrent function which execution contexts can reach it.
	fnCtxs := map[*ssa.Function]map[int]bool{}
	addCtx := func(fn *ssa.Function, ctx int) bool {
		if fn == nil {
			return false
		}
		m := fnCtxs[fn]
		if m == nil {
			m = map[int]bool{}
			fnCtxs[fn] = m
		}
		if m[multiGoroutineCtx] {
			return false
		}
		if ctx == multiGoroutineCtx {
			if !m[multiGoroutineCtx] {
				m[multiGoroutineCtx] = true
				return true
			}
			return false
		}
		if m[ctx] {
			return false
		}
		m[ctx] = true
		return true
	}

	nextSingletonCtx := 1
	mainPostSpawnCtx := nextSingletonCtx
	nextSingletonCtx++

	// Track which blocks in entry points (main / init) are post-dispatch (concurrent).
	postDispatchBlocks := map[*ssa.Function]map[*ssa.BasicBlock]bool{}
	// Track which instructions in entry points are post-dispatch.
	postDispatchInstr := map[ssa.Instruction]bool{}

	// First pass: find all spawn / handler-registration sites in reachable functions.
	type spawnSeed struct {
		fn  *ssa.Function
		ctx int
	}
	var seeds []spawnSeed

	for fn := range wp.Reachable {
		if fn == nil || len(fn.Blocks) == 0 {
			continue
		}
		isEntry := wp.isEntryFunc(fn)
		inLoop := computeLoopBlocks(fn)

		for _, b := range fn.Blocks {
			for idx, ins := range b.Instrs {
				switch x := ins.(type) {
				case *ssa.Go:
					ctx := multiGoroutineCtx
					if isEntry && !inLoop[b] {
						ctx = nextSingletonCtx
						nextSingletonCtx++
					}
					for _, target := range wp.calleesOfSite(x) {
						seeds = append(seeds, spawnSeed{fn: target, ctx: ctx})
					}
					if isEntry {
						wp.markPostDispatch(fn, b, idx+1, postDispatchBlocks, postDispatchInstr)
					}
				case *ssa.Call:
					callee := x.Call.StaticCallee()
					if callee == nil {
						continue
					}
					kind := spawnerKind(callee)
					if kind == spawnNone {
						continue
					}
					if kind == spawnRepeated {
						// Repeated handler registration: handler body runs concurrently with itself.
						for _, hfn := range wp.handlerFuncsOfCall(x) {
							seeds = append(seeds, spawnSeed{fn: hfn, ctx: multiGoroutineCtx})
						}
					} else if kind == spawnServe {
						// Server dispatch (ListenAndServe / Serve): everything after in main is concurrent.
						if isEntry {
							wp.markPostDispatch(fn, b, idx+1, postDispatchBlocks, postDispatchInstr)
						}
					} else if kind == spawnOnce {
						ctx := multiGoroutineCtx
						if isEntry && !inLoop[b] {
							ctx = nextSingletonCtx
							nextSingletonCtx++
						}
						for _, hfn := range wp.handlerFuncsOfCall(x) {
							seeds = append(seeds, spawnSeed{fn: hfn, ctx: ctx})
						}
						if isEntry {
							wp.markPostDispatch(fn, b, idx+1, postDispatchBlocks, postDispatchInstr)
						}
					}
				}
			}
		}
	}

	// Any call made from a post-dispatch instruction in main/init runs in mainPostSpawnCtx.
	for fn, blks := range postDispatchBlocks {
		for b := range blks {
			for _, ins := range b.Instrs {
				if !postDispatchInstr[ins] {
					continue
				}
				if ci, ok := ins.(ssa.CallInstruction); ok {
					for _, target := range wp.calleesOfSite(ci) {
						seeds = append(seeds, spawnSeed{fn: target, ctx: mainPostSpawnCtx})
					}
				}
			}
		}
		_ = fn
	}

	// Propagate concurrent execution contexts through the VTA call graph.
	var work []spawnSeed
	for _, s := range seeds {
		if addCtx(s.fn, s.ctx) {
			work = append(work, s)
		}
	}
	for len(work) > 0 {
		cur := work[0]
		work = work[1:]
		wp.ConcurrentFuncs[cur.fn] = true
		node := wp.CallGraph.Nodes[cur.fn]
		if node == nil {
			continue
		}
		for _, edge := range node.Out {
			if edge.Callee == nil || edge.Callee.Func == nil {
				continue
			}
			nextCtx := cur.ctx
			if edge.Site != nil {
				if _, isGo := edge.Site.(*ssa.Go); isGo {
					nextCtx = multiGoroutineCtx
				}
			}
			if addCtx(edge.Callee.Func, nextCtx) {
				work = append(work, spawnSeed{fn: edge.Callee.Func, ctx: nextCtx})
			}
		}
	}

	for fn := range wp.Reachable {
		if !wp.ConcurrentFuncs[fn] {
			wp.InitPhaseFuncs[fn] = true
		}
	}

	// 2. Compute forward must-locksets for all concurrent-phase in-module functions.
	for fn := range wp.ConcurrentFuncs {
		if wp.IsInModule(fn) && len(fn.Blocks) > 0 {
			wp.locksets[fn] = computeWPLockset(fn)
		}
	}
	for fn := range postDispatchBlocks {
		if wp.IsInModule(fn) && len(fn.Blocks) > 0 {
			if _, ok := wp.locksets[fn]; !ok {
				wp.locksets[fn] = computeWPLockset(fn)
			}
		}
	}

	// 3. Scan all concurrent-phase accesses (reads and writes) to struct fields and globals.
	//    Track:
	//    - fieldConcurrentWrite[f]: field f is written in concurrent phase without a verified mutex
	//    - fieldLockedWrite[f]: map of mutex field -> bool when written under that mutex
	//    - fieldUnlockedAccess[f]: true if read or written in concurrent phase without holding a sibling mutex
	//    - fieldAccessCtxs[f]: set of execution contexts accessing field f in concurrent phase
	//    - globalConcurrentWrite[g]: package global written in concurrent phase
	fieldConcurrentWrite := map[*types.Var]bool{}
	fieldConcurrentAccess := map[*types.Var]bool{}
	fieldAccessCtxs := map[*types.Var]map[int]bool{}
	fieldGuardCandidate := map[*types.Var]*types.Var{}
	fieldGuardDisqualified := map[*types.Var]bool{}
	globalConcurrentWrite := map[*types.Var]bool{}

	recordFieldAccess := func(fn *ssa.Function, ins ssa.Instruction, f *types.Var, structPtr ssa.Value, isWrite bool, ctxs map[int]bool) {
		if f == nil {
			return
		}
		orig := f.Origin()
		fieldConcurrentAccess[orig] = true
		if fieldAccessCtxs[orig] == nil {
			fieldAccessCtxs[orig] = map[int]bool{}
		}
		for c := range ctxs {
			fieldAccessCtxs[orig][c] = true
		}

		// Check if a sibling mutex on structPtr is held in appropriate mode.
		heldMu := wp.heldSiblingMutex(fn, ins, structPtr, isWrite)
		if heldMu == nil {
			fieldGuardDisqualified[orig] = true
			if isWrite {
				fieldConcurrentWrite[orig] = true
			}
		} else {
			if prev, ok := fieldGuardCandidate[orig]; ok && prev != heldMu {
				fieldGuardDisqualified[orig] = true
				if isWrite {
					fieldConcurrentWrite[orig] = true
				}
			} else {
				fieldGuardCandidate[orig] = heldMu
			}
		}
	}

	scanConcurrentInstr := func(fn *ssa.Function, ins ssa.Instruction, ctxs map[int]bool) {
		// Check writes.
		if wAddr, ok := wpWriteAddr(ins); ok {
			if f, base := wpFieldOfAddr(wAddr); f != nil {
				recordFieldAccess(fn, ins, f, base, true, ctxs)
			} else if g := wpGlobalOfAddr(wAddr); g != nil {
				if v, ok := g.Object().(*types.Var); ok && v != nil {
					globalConcurrentWrite[v.Origin()] = true
				}
			}
			return
		}
		// Check reads of struct fields (Load from FieldAddr or Lookup on map loaded from FieldAddr).
		switch x := ins.(type) {
		case *ssa.UnOp:
			if x.Op == token.MUL {
				if f, base := wpFieldOfAddr(x.X); f != nil {
					recordFieldAccess(fn, ins, f, base, false, ctxs)
				}
			}
		case *ssa.Lookup:
			if f, base := wpFieldOfAddr(x.X); f != nil {
				recordFieldAccess(fn, ins, f, base, false, ctxs)
			}
		case *ssa.Field:
			if st, ok := x.X.Type().Underlying().(*types.Struct); ok && x.Field < st.NumFields() {
				recordFieldAccess(fn, ins, st.Field(x.Field), x.X, false, ctxs)
			}
		}
	}

	for fn := range wp.ConcurrentFuncs {
		if !wp.IsInModule(fn) || len(fn.Blocks) == 0 {
			continue
		}
		ctxs := fnCtxs[fn]
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				scanConcurrentInstr(fn, ins, ctxs)
			}
		}
	}
	mainCtxSet := map[int]bool{mainPostSpawnCtx: true}
	for fn, blks := range postDispatchBlocks {
		if !wp.IsInModule(fn) || len(fn.Blocks) == 0 {
			continue
		}
		for b := range blks {
			for _, ins := range b.Instrs {
				if postDispatchInstr[ins] {
					scanConcurrentInstr(fn, ins, mainCtxSet)
				}
			}
		}
	}

	// 4. Finalize MutexSyncedFields: unexported struct fields accessed concurrently ONLY under
	//    one consistent sibling mutex.
	for f, mu := range fieldGuardCandidate {
		if mu != nil && !fieldGuardDisqualified[f] && !f.Exported() {
			wp.MutexSyncedFields[f] = mu
		}
	}

	// 5. Finalize StartupFrozenGlobals: module globals not written in concurrent phase.
	for _, sp := range wp.Prog.AllPackages() {
		if sp == nil || sp.Pkg == nil || !wp.ModulePkgs[sp.Pkg.Path()] {
			continue
		}
		for _, m := range sp.Members {
			if g, ok := m.(*ssa.Global); ok {
				if v, ok := g.Object().(*types.Var); ok && v != nil {
					if !globalConcurrentWrite[v.Origin()] {
						wp.StartupFrozenGlobals[v.Origin()] = true
					}
				}
			}
		}
	}

	// 6. Finalize StartupFrozenFields and GoroutineConfinedFields for all named struct types in module.
	var moduleTypes []*types.TypeName
	seenTypes := map[*types.TypeName]bool{}
	for _, sp := range wp.Prog.AllPackages() {
		if sp == nil || sp.Pkg == nil || !wp.ModulePkgs[sp.Pkg.Path()] {
			continue
		}
		scope := sp.Pkg.Scope()
		for _, name := range scope.Names() {
			if tn, ok := scope.Lookup(name).(*types.TypeName); ok && tn != nil && !seenTypes[tn] {
				if _, isStruct := tn.Type().Underlying().(*types.Struct); isStruct {
					seenTypes[tn] = true
					moduleTypes = append(moduleTypes, tn)
				}
			}
		}
	}

	for _, tn := range moduleTypes {
		st, ok := tn.Type().Underlying().(*types.Struct)
		if !ok {
			continue
		}
		for i := 0; i < st.NumFields(); i++ {
			f := st.Field(i).Origin()
			if !fieldConcurrentWrite[f] && wp.MutexSyncedFields[f] == nil {
				wp.StartupFrozenFields[f] = true
			}
			// Check goroutine confinement: all concurrent accesses come from at most one singleton ctx.
			ctxs := fieldAccessCtxs[f]
			if len(ctxs) == 1 && !ctxs[multiGoroutineCtx] && !ctxs[mainPostSpawnCtx] {
				wp.GoroutineConfinedFields[f] = true
			}
		}
	}

	// 7. Compute StartupFrozenTypes and GoroutineConfinedTypes to a fixpoint:
	//    A named struct type T is safe to share (startup-frozen / goroutine-confined) if EVERY
	//    field of T is:
	//      - already shareable (via kinds.Classifier, including previously inferred safe types), OR
	//      - verified mutex-synchronized, OR
	//      - startup-frozen (never written in concurrent phase) and its element/pointee type is safe, OR
	//      - goroutine-confined (accessed by at most one singleton goroutine).
	for changed := true; changed; {
		changed = false
		cls := kinds.NewClassifier(func(tn *types.TypeName) bool {
			return wp.StartupFrozenTypes[tn] || wp.GoroutineConfinedTypes[tn]
		})
		for _, tn := range moduleTypes {
			if wp.StartupFrozenTypes[tn] || wp.GoroutineConfinedTypes[tn] {
				continue
			}
			st, ok := tn.Type().Underlying().(*types.Struct)
			if !ok {
				continue
			}
			allSafe := true
			hasConfinedField := false
			for i := 0; i < st.NumFields(); i++ {
				f := st.Field(i).Origin()
				if wp.MutexSyncedFields[f] != nil {
					continue
				}
				if wp.GoroutineConfinedFields[f] {
					hasConfinedField = true
					continue
				}
				if cls.Shareable(f.Type()) {
					if !fieldConcurrentWrite[f] {
						continue
					}
					allSafe = false
					break
				}
				if wp.StartupFrozenFields[f] && wp.fieldTypeSafeWhenFrozen(f.Type(), cls, map[types.Type]bool{}) {
					continue
				}
				allSafe = false
				break
			}
			if allSafe {
				if hasConfinedField {
					wp.GoroutineConfinedTypes[tn] = true
				} else {
					wp.StartupFrozenTypes[tn] = true
				}
				changed = true
			}
		}
	}
}

// fieldTypeSafeWhenFrozen reports whether a startup-frozen field of type t (never written in the
// concurrent phase) is safe to share across goroutines in closed-world mode.
func (wp *Program) fieldTypeSafeWhenFrozen(t types.Type, cls *kinds.Classifier, seen map[types.Type]bool) bool {
	if t == nil {
		return true
	}
	t = types.Unalias(t)
	if seen[t] {
		return true
	}
	seen[t] = true
	if cls.Shareable(t) {
		return true
	}
	if n, ok := t.(*types.Named); ok {
		tn := n.Origin().Obj()
		if wp.StartupFrozenTypes[tn] || wp.GoroutineConfinedTypes[tn] {
			return true
		}
	}
	switch u := t.Underlying().(type) {
	case *types.Pointer:
		return wp.fieldTypeSafeWhenFrozen(u.Elem(), cls, seen)
	case *types.Slice:
		return wp.fieldTypeSafeWhenFrozen(u.Elem(), cls, seen)
	case *types.Array:
		return wp.fieldTypeSafeWhenFrozen(u.Elem(), cls, seen)
	case *types.Map:
		return wp.fieldTypeSafeWhenFrozen(u.Key(), cls, seen) && wp.fieldTypeSafeWhenFrozen(u.Elem(), cls, seen)
	case *types.Interface:
		// In closed-world VTA mode, interface calls are checked individually by VTA at every call site!
		return !wp.HasPlugin
	case *types.Signature:
		// In closed-world VTA mode, function-value calls are checked individually by VTA at every call site!
		return !wp.HasPlugin
	case *types.Struct:
		for i := 0; i < u.NumFields(); i++ {
			f := u.Field(i).Origin()
			if wp.MutexSyncedFields[f] != nil || wp.GoroutineConfinedFields[f] {
				continue
			}
			if !wp.StartupFrozenFields[f] && !cls.Shareable(f.Type()) {
				return false
			}
			if !wp.fieldTypeSafeWhenFrozen(f.Type(), cls, seen) {
				return false
			}
		}
		return true
	}
	return false
}

func (wp *Program) getLockset(fn *ssa.Function) map[ssa.Instruction]wpLockset {
	wp.mu.Lock()
	ls, ok := wp.locksets[fn]
	wp.mu.Unlock()
	if ok {
		return ls
	}
	computed := computeWPLockset(fn)
	wp.mu.Lock()
	if existing, ok := wp.locksets[fn]; ok {
		wp.mu.Unlock()
		return existing
	}
	wp.locksets[fn] = computed
	wp.mu.Unlock()
	return computed
}

func (wp *Program) setWriteCache(key writeCacheKey, res WriteFinding) WriteFinding {
	wp.mu.Lock()
	wp.writeCache[key] = res
	wp.mu.Unlock()
	return res
}

// CheckTargetWrites checks whether concrete target fn (in wp.Prog) and its VTA-reachable callees
// perform any unguarded write to memory reachable from parameter paramIdx (or any free variable
// when paramIdx < 0).
func (wp *Program) CheckTargetWrites(fn *ssa.Function, paramIdx int) WriteFinding {
	if wp == nil || fn == nil {
		return WriteFinding{Written: true, Reason: "unresolved target"}
	}
	fn = wp.FuncInProg(fn)
	if fn == nil {
		return WriteFinding{Written: true, Reason: "target not found in whole-program SSA"}
	}
	if wp.BudgetCut {
		return WriteFinding{Cut: true, Written: true, Reason: wp.CutReason}
	}
	key := writeCacheKey{fn: fn, param: paramIdx}
	wp.mu.Lock()
	cached, ok := wp.writeCache[key]
	wp.mu.Unlock()
	if ok {
		return cached
	}

	// Bounded BFS over (callee, paramIdx) pairs following derivations and VTA call edges.
	type workItem struct {
		fn    *ssa.Function
		param int
	}
	visited := map[workItem]bool{ {fn: fn, param: paramIdx}: true }
	queue := []workItem{{fn: fn, param: paramIdx}}
	steps := 0

	for len(queue) > 0 {
		if steps >= wp.Config.MaxWalkSteps {
			return wp.setWriteCache(key, WriteFinding{
				Cut:     true,
				Written: true,
				Reason:  fmt.Sprintf("whole-program write check exceeded step budget (%d)", wp.Config.MaxWalkSteps),
			})
		}
		steps++
		cur := queue[0]
		queue = queue[1:]

		if len(cur.fn.Blocks) == 0 {
			if isUnmodeledAssembly(cur.fn) {
				return wp.setWriteCache(key, WriteFinding{Written: true, WriteFn: cur.fn, WritePos: cur.fn.Pos(), Reason: "unmodeled assembly function " + cur.fn.String()})
			}
			continue // modeled atomic/intrinsic
		}
		if cur.param >= len(cur.fn.Params) {
			continue
		}
		if cur.param < 0 && len(cur.fn.FreeVars) == 0 {
			continue
		}

		// Compute field-sensitive reachable values from cur.fn.Params[cur.param] (or FreeVars when param < 0).
		tainted := wpParamDerivedValues(cur.fn, cur.param)

		// Ensure lockset is computed for cur.fn.
		_ = wp.getLockset(cur.fn)

		for _, b := range cur.fn.Blocks {
			for _, ins := range b.Instrs {
				if wAddr, ok := wpWriteAddr(ins); ok {
					if !tainted[wAddr] {
						continue
					}
					// Check if this write is protected by a verified mutex lock!
					if wp.IsVerifiedLockedWrite(cur.fn, ins, wAddr) {
						continue
					}
					return wp.setWriteCache(key, WriteFinding{
						Written:  true,
						WriteFn:  cur.fn,
						WritePos: ins.Pos(),
						Reason:   fmt.Sprintf("unguarded write in %s", cur.fn.String()),
					})
				}
				ci, ok := ins.(ssa.CallInstruction)
				if !ok {
					continue
				}
				cc := ci.Common()
				if _, isBuiltin := cc.Value.(*ssa.Builtin); isBuiltin {
					continue
				}
				// Check if any tainted value is passed to this call.
				var taintedIndices []int
				if cc.IsInvoke() {
					if tainted[cc.Value] {
						taintedIndices = append(taintedIndices, 0)
					}
					for i, a := range cc.Args {
						if tainted[a] {
							taintedIndices = append(taintedIndices, i+1)
						}
					}
				} else {
					for i, a := range cc.Args {
						if tainted[a] {
							taintedIndices = append(taintedIndices, i)
						}
					}
				}
				if len(taintedIndices) == 0 {
					continue
				}

				// Resolve callees.
				var callees []*ssa.Function
				if static := cc.StaticCallee(); static != nil {
					if isModeledSyncPrimitive(static) {
						continue
					}
					if isReflectionFunc(static) || isPluginFunc(static) {
						return wp.setWriteCache(key, WriteFinding{Written: true, WriteFn: cur.fn, WritePos: ins.Pos(), Reason: "reaches reflection/plugin " + static.String()})
					}
					callees = []*ssa.Function{static}
				} else {
					cres := wp.ResolveCall(ci)
					if cres.Cut {
						return wp.setWriteCache(key, WriteFinding{Cut: true, Written: true, Reason: cres.Reason})
					}
					if !cres.Closed {
						return wp.setWriteCache(key, WriteFinding{Written: true, WriteFn: cur.fn, WritePos: ins.Pos(), Reason: cres.Reason})
					}
					callees = cres.Targets
				}

				for _, callee := range callees {
					for _, idx := range taintedIndices {
						next := workItem{fn: callee, param: idx}
						if !visited[next] {
							visited[next] = true
							queue = append(queue, next)
						}
					}
				}
			}
		}
	}

	return wp.setWriteCache(key, WriteFinding{Written: false})
}

// IsVerifiedLockedWrite reports whether a write to addr at ins inside fn is protected by a
// verified mutex lock (either the field is in MutexSyncedFields and its mutex is held in write
// mode, or a sibling mutex on the receiver struct is held in write mode and no unlocked access
// exists in concurrent functions).
func (wp *Program) IsVerifiedLockedWrite(fn *ssa.Function, ins ssa.Instruction, addr ssa.Value) bool {
	if wp == nil || fn == nil || ins == nil || addr == nil || wp.BudgetCut {
		return false
	}
	progFn := wp.FuncInProg(fn)
	if progFn == nil {
		return false
	}
	f, base := wpFieldOfAddr(addr)
	if f == nil {
		return false
	}
	mu := wp.MutexSyncedFields[f.Origin()]
	if mu == nil {
		return false
	}
	// If fn is in wp.Prog, verify the mutex is held right here at ins; if fn came from a
	// per-package buildssa.SSA, we already verified ALL concurrent accesses to f hold mu!
	if fn.Prog == wp.Prog {
		return wp.heldSiblingMutex(fn, ins, base, true) == mu
	}
	return true
}

// wpParamDerivedValues computes the set of SSA values in fn that point into memory reachable from
// fn.Params[paramIdx], using directed field-sensitive propagation so local allocations and
// by-value copies do not taint the parameter.
func wpParamDerivedValues(fn *ssa.Function, paramIdx int) map[ssa.Value]bool {
	tainted := map[ssa.Value]bool{}
	if paramIdx < 0 {
		for _, fv := range fn.FreeVars {
			tainted[fv] = true
		}
	} else if paramIdx < len(fn.Params) {
		tainted[fn.Params[paramIdx]] = true
	}
	// Track local Alloc cells that only receive tainted values via direct stores (e.g. var x = p.f).
	localCellTainted := map[*ssa.Alloc]bool{}
	for changed := true; changed; {
		changed = false
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				switch x := ins.(type) {
				case *ssa.FieldAddr:
					if tainted[x.X] && !tainted[x] {
						tainted[x] = true
						changed = true
					}
				case *ssa.IndexAddr:
					if tainted[x.X] && !tainted[x] {
						tainted[x] = true
						changed = true
					}
				case *ssa.Slice:
					if tainted[x.X] && !tainted[x] {
						tainted[x] = true
						changed = true
					}
				case *ssa.Field:
					if tainted[x.X] && !tainted[x] {
						tainted[x] = true
						changed = true
					}
				case *ssa.Index:
					if tainted[x.X] && !tainted[x] {
						tainted[x] = true
						changed = true
					}
				case *ssa.Lookup:
					if tainted[x.X] && !tainted[x] {
						tainted[x] = true
						changed = true
					}
				case *ssa.ChangeType:
					if tainted[x.X] && !tainted[x] {
						tainted[x] = true
						changed = true
					}
				case *ssa.Convert:
					if tainted[x.X] && !tainted[x] {
						tainted[x] = true
						changed = true
					}
				case *ssa.MakeInterface:
					if tainted[x.X] && !tainted[x] {
						tainted[x] = true
						changed = true
					}
				case *ssa.ChangeInterface:
					if tainted[x.X] && !tainted[x] {
						tainted[x] = true
						changed = true
					}
				case *ssa.TypeAssert:
					if tainted[x.X] && !tainted[x] {
						tainted[x] = true
						changed = true
					}
				case *ssa.Phi:
					if !tainted[x] {
						for _, e := range x.Edges {
							if tainted[e] {
								tainted[x] = true
								changed = true
								break
							}
						}
					}
				case *ssa.UnOp:
					if x.Op == token.MUL && !tainted[x] {
						if tainted[x.X] {
							// Loading a pointer/map/slice/interface from tainted memory is tainted;
							// loading a pure scalar value is not a writeable address.
							if wpIsReferenceType(x.Type()) {
								tainted[x] = true
								changed = true
							}
						} else if a, ok := x.X.(*ssa.Alloc); ok && localCellTainted[a] {
							tainted[x] = true
							changed = true
						}
					}
				case *ssa.Store:
					if a, ok := x.Addr.(*ssa.Alloc); ok && tainted[x.Val] && wpIsReferenceType(x.Val.Type()) {
						if !localCellTainted[a] {
							localCellTainted[a] = true
							changed = true
						}
					}
				}
			}
		}
	}
	return tainted
}

func wpIsReferenceType(t types.Type) bool {
	if t == nil {
		return false
	}
	switch u := t.Underlying().(type) {
	case *types.Pointer, *types.Slice, *types.Map, *types.Interface, *types.Signature, *types.Chan:
		return true
	case *types.Struct:
		for i := 0; i < u.NumFields(); i++ {
			if wpIsReferenceType(u.Field(i).Type()) {
				return true
			}
		}
	case *types.Array:
		return wpIsReferenceType(u.Elem())
	}
	return false
}

// --- Helper functions for phase separation & lockset ---

type wpSpawnKind uint8

const (
	spawnNone wpSpawnKind = iota
	spawnOnce
	spawnRepeated
	spawnServe
)

func spawnerKind(fn *ssa.Function) wpSpawnKind {
	if fn == nil || fn.Object() == nil {
		return spawnNone
	}
	full := fn.Object().(*types.Func).FullName()
	switch full {
	case "net/http.Handle", "net/http.HandleFunc",
		"(*net/http.ServeMux).Handle", "(*net/http.ServeMux).HandleFunc":
		return spawnRepeated
	case "net/http.ListenAndServe", "net/http.ListenAndServeTLS",
		"(*net/http.Server).ListenAndServe", "(*net/http.Server).ListenAndServeTLS",
		"(*net/http.Server).Serve", "(*net/http.Server).ServeTLS":
		return spawnServe
	case "time.AfterFunc", "context.AfterFunc",
		"(*sync.WaitGroup).Go",
		"(*golang.org/x/sync/errgroup.Group).Go", "(*golang.org/x/sync/errgroup.Group).TryGo":
		return spawnOnce
	}
	return spawnNone
}

func (wp *Program) isEntryFunc(fn *ssa.Function) bool {
	for _, e := range wp.EntryPoints {
		if e == fn {
			return true
		}
	}
	return false
}

func (wp *Program) calleesOfSite(site ssa.CallInstruction) []*ssa.Function {
	if wp.CallGraph == nil || site == nil {
		return nil
	}
	parent := site.Parent()
	if parent == nil {
		return nil
	}
	node := wp.CallGraph.Nodes[parent]
	if node == nil {
		return nil
	}
	var out []*ssa.Function
	for _, edge := range node.Out {
		if edge.Site == site && edge.Callee != nil && edge.Callee.Func != nil {
			out = append(out, edge.Callee.Func)
		}
	}
	if len(out) == 0 {
		if static := site.Common().StaticCallee(); static != nil {
			out = append(out, static)
		}
	}
	return out
}

func (wp *Program) handlerFuncsOfCall(call *ssa.Call) []*ssa.Function {
	var out []*ssa.Function
	seen := map[*ssa.Function]bool{}
	var walk func(v ssa.Value, depth int)
	walk = func(v ssa.Value, depth int) {
		if v == nil || depth > 8 {
			return
		}
		switch x := v.(type) {
		case *ssa.Function:
			if !seen[x] {
				seen[x] = true
				out = append(out, x)
			}
		case *ssa.MakeClosure:
			if fn, ok := x.Fn.(*ssa.Function); ok && !seen[fn] {
				seen[fn] = true
				out = append(out, fn)
			}
		case *ssa.ChangeType:
			walk(x.X, depth+1)
		case *ssa.MakeInterface:
			// Check if concrete type implements http.Handler (ServeHTTP).
			ms := wp.Prog.MethodSets.MethodSet(x.X.Type())
			for i := 0; i < ms.Len(); i++ {
				sel := ms.At(i)
				if sel.Obj().Name() == "ServeHTTP" {
					if mfn := wp.Prog.MethodValue(sel); mfn != nil && !seen[mfn] {
						seen[mfn] = true
						out = append(out, mfn)
					}
				}
			}
			walk(x.X, depth+1)
		}
	}
	for _, a := range call.Call.Args {
		walk(a, 0)
	}
	return out
}

func (wp *Program) markPostDispatch(fn *ssa.Function, startBlk *ssa.BasicBlock, startIdx int, blks map[*ssa.Function]map[*ssa.BasicBlock]bool, instrs map[ssa.Instruction]bool) {
	if blks[fn] == nil {
		blks[fn] = map[*ssa.BasicBlock]bool{}
	}
	blks[fn][startBlk] = true
	for i := startIdx; i < len(startBlk.Instrs); i++ {
		instrs[startBlk.Instrs[i]] = true
	}
	// BFS all successor blocks of startBlk.
	q := append([]*ssa.BasicBlock(nil), startBlk.Succs...)
	visited := map[*ssa.BasicBlock]bool{}
	for len(q) > 0 {
		b := q[0]
		q = q[1:]
		if visited[b] {
			continue
		}
		visited[b] = true
		blks[fn][b] = true
		for _, ins := range b.Instrs {
			instrs[ins] = true
		}
		q = append(q, b.Succs...)
	}
}

func computeLoopBlocks(fn *ssa.Function) map[*ssa.BasicBlock]bool {
	inLoop := map[*ssa.BasicBlock]bool{}
	for _, b := range fn.Blocks {
		for _, succ := range b.Succs {
			if succ.Dominates(b) {
				// Back-edge b -> succ: mark all blocks in natural loop.
				inLoop[succ] = true
				inLoop[b] = true
				stack := []*ssa.BasicBlock{b}
				for len(stack) > 0 {
					cur := stack[len(stack)-1]
					stack = stack[:len(stack)-1]
					for _, pred := range cur.Preds {
						if !inLoop[pred] {
							inLoop[pred] = true
							stack = append(stack, pred)
						}
					}
				}
			}
		}
	}
	return inLoop
}

func wpWriteAddr(ins ssa.Instruction) (ssa.Value, bool) {
	switch x := ins.(type) {
	case *ssa.Store:
		return x.Addr, true
	case *ssa.MapUpdate:
		return x.Map, true
	case *ssa.Call:
		if b, ok := x.Call.Value.(*ssa.Builtin); ok && len(x.Call.Args) > 0 {
			switch b.Name() {
			case "delete", "clear", "copy", "append":
				return x.Call.Args[0], true
			}
		}
	}
	return nil, false
}

// wpFieldOfAddr traces addr back through IndexAddr/Slice/UnOp(*)/ChangeType to a FieldAddr,
// returning the struct field *types.Var and the base struct pointer ssa.Value.
func wpFieldOfAddr(v ssa.Value) (*types.Var, ssa.Value) {
	for depth := 0; v != nil && depth < 16; depth++ {
		switch x := v.(type) {
		case *ssa.FieldAddr:
			if pt, ok := x.X.Type().Underlying().(*types.Pointer); ok {
				if st, ok := pt.Elem().Underlying().(*types.Struct); ok && x.Field < st.NumFields() {
					return st.Field(x.Field), x.X
				}
			}
			return nil, nil
		case *ssa.IndexAddr:
			v = x.X
		case *ssa.Slice:
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		case *ssa.Convert:
			v = x.X
		case *ssa.UnOp:
			if x.Op == token.MUL {
				v = x.X
			} else {
				return nil, nil
			}
		default:
			return nil, nil
		}
	}
	return nil, nil
}

func wpGlobalOfAddr(v ssa.Value) *ssa.Global {
	for depth := 0; v != nil && depth < 16; depth++ {
		switch x := v.(type) {
		case *ssa.Global:
			return x
		case *ssa.FieldAddr:
			v = x.X
		case *ssa.IndexAddr:
			v = x.X
		case *ssa.Slice:
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		case *ssa.UnOp:
			if x.Op == token.MUL {
				v = x.X
			} else {
				return nil
			}
		default:
			return nil
		}
	}
	return nil
}

func wpPathOf(v ssa.Value) (wpGuardPath, bool) {
	var steps []string
	for depth := 0; v != nil && depth < 16; depth++ {
		switch x := v.(type) {
		case *ssa.FieldAddr:
			steps = append(steps, "."+strconv.Itoa(x.Field))
			v = x.X
		case *ssa.Field:
			steps = append(steps, "."+strconv.Itoa(x.Field))
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		default:
			// Reverse steps.
			for i, j := 0, len(steps)-1; i < j; i, j = i+1, j-1 {
				steps[i], steps[j] = steps[j], steps[i]
			}
			return wpGuardPath{root: v, steps: strings.Join(steps, "")}, true
		}
	}
	return wpGuardPath{}, false
}

// computeWPLockset computes a fast intra-procedural forward must-lockset for fn.
func computeWPLockset(fn *ssa.Function) map[ssa.Instruction]wpLockset {
	in := make(map[*ssa.BasicBlock]wpLockset, len(fn.Blocks))
	out := make(map[*ssa.BasicBlock]wpLockset, len(fn.Blocks))
	in[fn.Blocks[0]] = wpLockset{}

	for changed := true; changed; {
		changed = false
		for _, b := range fn.Blocks {
			if b != fn.Blocks[0] {
				var merged wpLockset
				for _, pred := range b.Preds {
					if po := out[pred]; po != nil {
						merged = wpMeet(merged, po)
					}
				}
				if merged == nil {
					continue
				}
				in[b] = merged
			}
			cur := in[b].clone()
			for _, ins := range b.Instrs {
				if call, ok := ins.(*ssa.Call); ok {
					applyWPLockCall(call, cur)
				}
			}
			if !wpSameLockset(out[b], cur) {
				out[b] = cur
				changed = true
			}
		}
	}

	before := make(map[ssa.Instruction]wpLockset)
	for _, b := range fn.Blocks {
		if in[b] == nil {
			continue
		}
		cur := in[b].clone()
		for _, ins := range b.Instrs {
			before[ins] = cur.clone()
			if call, ok := ins.(*ssa.Call); ok {
				applyWPLockCall(call, cur)
			}
		}
	}
	return before
}

func applyWPLockCall(call *ssa.Call, cur wpLockset) {
	callee := call.Call.StaticCallee()
	if callee == nil || callee.Object() == nil || len(call.Call.Args) == 0 {
		return
	}
	full := callee.Object().(*types.Func).FullName()
	p, ok := wpPathOf(call.Call.Args[0])
	if !ok {
		return
	}
	switch full {
	case "(*sync.Mutex).Lock", "(*sync.RWMutex).Lock":
		cur[p] = wpLockWrite
	case "(*sync.RWMutex).RLock":
		if cur[p] < wpLockRead {
			cur[p] = wpLockRead
		}
	case "(*sync.Mutex).Unlock", "(*sync.RWMutex).Unlock", "(*sync.RWMutex).RUnlock":
		delete(cur, p)
	}
}

// heldSiblingMutex returns the sibling mutex *types.Var on structPtr that is held at ins in fn
// (in write mode if isWrite, or read/write mode if !isWrite), or nil if none.
func (wp *Program) heldSiblingMutex(fn *ssa.Function, ins ssa.Instruction, structPtr ssa.Value, isWrite bool) *types.Var {
	if structPtr == nil {
		return nil
	}
	lsMap := wp.getLockset(fn)
	if lsMap == nil {
		return nil
	}
	ls := lsMap[ins]
	if len(ls) == 0 {
		return nil
	}
	basePath, ok := wpPathOf(structPtr)
	if !ok {
		return nil
	}
	pt, ok := structPtr.Type().Underlying().(*types.Pointer)
	if !ok {
		return nil
	}
	st, ok := pt.Elem().Underlying().(*types.Struct)
	if !ok {
		return nil
	}
	need := wpLockRead
	if isWrite {
		need = wpLockWrite
	}
	for i := 0; i < st.NumFields(); i++ {
		sf := st.Field(i)
		if !isMutexType(sf.Type()) {
			continue
		}
		muPath := wpGuardPath{root: basePath.root, steps: basePath.steps + "." + strconv.Itoa(i)}
		if ls[muPath] >= need {
			return sf.Origin()
		}
	}
	return nil
}

func isMutexType(t types.Type) bool {
	if t == nil {
		return false
	}
	n, ok := types.Unalias(t).(*types.Named)
	if !ok || n.Obj() == nil || n.Obj().Pkg() == nil {
		return false
	}
	if n.Obj().Pkg().Path() != "sync" {
		return false
	}
	name := n.Obj().Name()
	return name == "Mutex" || name == "RWMutex"
}
