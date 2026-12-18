package synccheck

import (
	"fmt"
	"go/constant"
	"go/token"
	"go/types"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/ssa"
)

type lockMode uint8

const (
	lockNone lockMode = iota
	lockRead
	lockWrite
)

type lockOpKind uint8

const (
	opNone lockOpKind = iota
	opLock
	opRLock
	opUnlock
	opRUnlock
	opTryLock
	opTryRLock
)

var lockOps = map[string]lockOpKind{
	"(*sync.Mutex).Lock":       opLock,
	"(*sync.Mutex).Unlock":     opUnlock,
	"(*sync.Mutex).TryLock":    opTryLock,
	"(*sync.RWMutex).Lock":     opLock,
	"(*sync.RWMutex).Unlock":   opUnlock,
	"(*sync.RWMutex).TryLock":  opTryLock,
	"(*sync.RWMutex).RLock":    opRLock,
	"(*sync.RWMutex).RUnlock":  opRUnlock,
	"(*sync.RWMutex).TryRLock": opTryRLock,
}

type lockPath struct {
	root  ssa.Value
	steps string
}

type lockState struct {
	mustHeld       map[lockPath]lockMode
	mayHeld        map[lockPath]lockMode
	mustDeferred   map[lockPath]lockMode
	mayDeferred    map[lockPath]lockMode
	unresolvedLock bool
}

func newLockState() *lockState {
	return &lockState{
		mustHeld:     map[lockPath]lockMode{},
		mayHeld:      map[lockPath]lockMode{},
		mustDeferred: map[lockPath]lockMode{},
		mayDeferred:  map[lockPath]lockMode{},
	}
}

func (s *lockState) clone() *lockState {
	out := &lockState{
		mustHeld:       make(map[lockPath]lockMode, len(s.mustHeld)),
		mayHeld:        make(map[lockPath]lockMode, len(s.mayHeld)),
		mustDeferred:   make(map[lockPath]lockMode, len(s.mustDeferred)),
		mayDeferred:    make(map[lockPath]lockMode, len(s.mayDeferred)),
		unresolvedLock: s.unresolvedLock,
	}
	for k, v := range s.mustHeld {
		out.mustHeld[k] = v
	}
	for k, v := range s.mayHeld {
		out.mayHeld[k] = v
	}
	for k, v := range s.mustDeferred {
		out.mustDeferred[k] = v
	}
	for k, v := range s.mayDeferred {
		out.mayDeferred[k] = v
	}
	return out
}

func joinLockState(a, b *lockState) *lockState {
	if a == nil {
		return b.clone()
	}
	if b == nil {
		return a.clone()
	}
	out := newLockState()
	for k, m := range a.mustHeld {
		if n, ok := b.mustHeld[k]; ok {
			out.mustHeld[k] = min(m, n)
		}
	}
	for k, m := range a.mayHeld {
		out.mayHeld[k] = m
	}
	for k, m := range b.mayHeld {
		out.mayHeld[k] = max(out.mayHeld[k], m)
	}
	for k, m := range a.mustDeferred {
		if n, ok := b.mustDeferred[k]; ok {
			out.mustDeferred[k] = min(m, n)
		}
	}
	for k, m := range a.mayDeferred {
		out.mayDeferred[k] = m
	}
	for k, m := range b.mayDeferred {
		out.mayDeferred[k] = max(out.mayDeferred[k], m)
	}
	out.unresolvedLock = a.unresolvedLock || b.unresolvedLock
	return out
}

func sameLockMap(a, b map[lockPath]lockMode) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func sameLockState(a, b *lockState) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	if a == nil {
		return true
	}
	return a.unresolvedLock == b.unresolvedLock &&
		sameLockMap(a.mustHeld, b.mustHeld) &&
		sameLockMap(a.mayHeld, b.mayHeld) &&
		sameLockMap(a.mustDeferred, b.mustDeferred) &&
		sameLockMap(a.mayDeferred, b.mayDeferred)
}

type helperEffect struct {
	param  int
	free   int
	global *ssa.Global
	steps  string
	mode   lockMode
}

type funcLockSummary struct {
	releases     []helperEffect // unlocks on any path
	mustReleases []helperEffect // unlocks on every return path (for defer closures)
	acquires     []helperEffect // uniformly acquires on every return path
}

type lockChecker struct {
	st          *state
	summaries   map[*ssa.Function]*funcLockSummary
	closureMay  map[*ssa.Function]map[lockPath]lockMode
	closureMust map[*ssa.Function]map[lockPath]lockMode
	closureSeen map[*ssa.Function]bool
}

func (st *state) checkLocks(funcs []*ssa.Function) {
	lc := &lockChecker{
		st:          st,
		summaries:   map[*ssa.Function]*funcLockSummary{},
		closureMay:  map[*ssa.Function]map[lockPath]lockMode{},
		closureMust: map[*ssa.Function]map[lockPath]lockMode{},
		closureSeen: map[*ssa.Function]bool{},
	}

	// Pass 1: compute lightweight intra-package helper summaries (direct releases / uniform acquires).
	for _, fn := range funcs {
		lc.summaries[fn] = lc.summarizeFunc(fn)
	}

	// Pass 2: run CFG-precise lock typestate over every function (parents before closures).
	for _, fn := range funcs {
		lc.checkFunc(fn)
	}
}

// summarizeFunc computes a single-level summary of direct lock releases and uniform acquisitions
// for fn so callers and defer closures know about intra-package lock helpers.
func (lc *lockChecker) summarizeFunc(fn *ssa.Function) *funcLockSummary {
	sum := &funcLockSummary{}
	if len(fn.Blocks) == 0 {
		return sum
	}
	inStates := lc.runDataflow(fn, newLockState(), false)
	if len(inStates) == 0 {
		return sum
	}

	// Collect all direct unlocks on reachable blocks.
	relSeen := map[helperEffect]bool{}
	unlocked := map[lockPath]bool{}
	for _, b := range fn.Blocks {
		if b == fn.Recover || inStates[b] == nil {
			continue
		}
		for _, ins := range b.Instrs {
			ci, ok := ins.(ssa.CallInstruction)
			if !ok {
				continue
			}
			k, recv := lockOp(ci.Common())
			if k != opUnlock && k != opRUnlock {
				continue
			}
			p, ok := pathOf(recv)
			if !ok {
				continue
			}
			unlocked[p] = true
			mode := lockWrite
			if k == opRUnlock {
				mode = lockRead
			}
			if eff, ok := pathToEffect(fn, p, mode); ok && !relSeen[eff] {
				relSeen[eff] = true
				sum.releases = append(sum.releases, eff)
			}
		}
	}

	// Check uniform acquisitions and must-releases across all reachable normal returns.
	var retStates []*lockState
	var retUnlocked []map[lockPath]lockMode
	for _, b := range fn.Blocks {
		if b == fn.Recover || inStates[b] == nil {
			continue
		}
		cur := inStates[b].clone()
		pathUnlocks := map[lockPath]lockMode{}
		for _, ins := range b.Instrs {
			if ci, ok := ins.(ssa.CallInstruction); ok {
				if k, recv := lockOp(ci.Common()); k == opUnlock || k == opRUnlock {
					if p, ok := pathOf(recv); ok {
						mode := lockWrite
						if k == opRUnlock {
							mode = lockRead
						}
						pathUnlocks[p] = mode
					}
				}
			}
			if _, isRet := ins.(*ssa.Return); isRet {
				retStates = append(retStates, cur.clone())
				retUnlocked = append(retUnlocked, pathUnlocks)
				break
			}
			lc.step(cur, ins, false)
		}
	}

	if len(retStates) > 0 {
		// Uniform acquires: held in mustHeld on every return path, not deferred, not unlocked in fn.
		for p, mode := range retStates[0].mustHeld {
			if unlocked[p] || retStates[0].mustDeferred[p] != 0 {
				continue
			}
			allHold := true
			minMode := mode
			for _, rs := range retStates[1:] {
				m := rs.mustHeld[p]
				if m == 0 || rs.mustDeferred[p] != 0 {
					allHold = false
					break
				}
				minMode = min(minMode, m)
			}
			if allHold {
				if eff, ok := pathToEffect(fn, p, minMode); ok {
					sum.acquires = append(sum.acquires, eff)
				}
			}
		}

		// Simple must-releases for defer closures: unlocked on every return path (common case: single block).
		if len(retUnlocked) == 1 {
			for p, mode := range retUnlocked[0] {
				if eff, ok := pathToEffect(fn, p, mode); ok {
					sum.mustReleases = append(sum.mustReleases, eff)
				}
			}
		}
	}

	return sum
}

func pathToEffect(fn *ssa.Function, p lockPath, mode lockMode) (helperEffect, bool) {
	switch r := p.root.(type) {
	case *ssa.Parameter:
		for i, param := range fn.Params {
			if param == r {
				return helperEffect{param: i, free: -1, steps: p.steps, mode: mode}, true
			}
		}
	case *ssa.FreeVar:
		for i, fv := range fn.FreeVars {
			if fv == r {
				return helperEffect{param: -1, free: i, steps: p.steps, mode: mode}, true
			}
		}
	case *ssa.Global:
		return helperEffect{param: -1, free: -1, global: r, steps: p.steps, mode: mode}, true
	}
	return helperEffect{}, false
}

func effectToPath(eff helperEffect, args []ssa.Value, bindings []ssa.Value) (lockPath, bool) {
	var base ssa.Value
	switch {
	case eff.global != nil:
		return lockPath{root: eff.global, steps: eff.steps}, true
	case eff.param >= 0 && eff.param < len(args):
		base = args[eff.param]
	case eff.free >= 0 && eff.free < len(bindings):
		base = bindings[eff.free]
	default:
		return lockPath{}, false
	}
	bp, ok := pathOf(base)
	if !ok {
		return lockPath{}, false
	}
	return lockPath{root: bp.root, steps: bp.steps + eff.steps}, true
}

func (lc *lockChecker) checkFunc(fn *ssa.Function) {
	if len(fn.Blocks) == 0 {
		return
	}

	entry := lc.entryState(fn)
	inStates := lc.runDataflow(fn, entry, true)
	if len(inStates) == 0 {
		return
	}

	// Collect per-function lock statistics for uniform-helper distinction and TryLock wrappers.
	unlockedAnywhere := map[lockPath]bool{}
	lockedDirectly := map[lockPath]bool{}
	lockedByTry := map[lockPath]bool{}
	returnsHolding := map[lockPath]int{}
	totalReturns := 0

	for _, b := range fn.Blocks {
		if b == fn.Recover || inStates[b] == nil {
			continue
		}
		cur := inStates[b].clone()
		for _, ins := range b.Instrs {
			if ci, ok := ins.(ssa.CallInstruction); ok {
				cc := ci.Common()
				if _, isDefer := ins.(*ssa.Defer); isDefer {
					if k, recv := lockOp(cc); k == opUnlock || k == opRUnlock {
						if p, ok := pathOf(recv); ok {
							unlockedAnywhere[p] = true
						}
					} else if mc, ok := cc.Value.(*ssa.MakeClosure); ok {
						if anon, ok := mc.Fn.(*ssa.Function); ok {
							if sum := lc.summaries[anon]; sum != nil {
								for _, eff := range sum.mustReleases {
									if p, ok := effectToPath(eff, cc.Args, mc.Bindings); ok {
										unlockedAnywhere[p] = true
									}
								}
							}
						}
					}
				} else if _, isCall := ins.(*ssa.Call); isCall {
					k, recv := lockOp(cc)
					switch k {
					case opLock, opRLock:
						if p, ok := pathOf(recv); ok {
							lockedDirectly[p] = true
						}
					case opTryLock, opTryRLock:
						if p, ok := pathOf(recv); ok {
							lockedByTry[p] = true
						}
					case opUnlock, opRUnlock:
						if p, ok := pathOf(recv); ok {
							unlockedAnywhere[p] = true
						}
					default:
						if callee := cc.StaticCallee(); callee != nil {
							if sum := lc.summaries[callee]; sum != nil {
								var bindings []ssa.Value
								if mc, ok := cc.Value.(*ssa.MakeClosure); ok {
									bindings = mc.Bindings
								}
								for _, eff := range sum.releases {
									if p, ok := effectToPath(eff, cc.Args, bindings); ok {
										unlockedAnywhere[p] = true
									}
								}
							}
						}
					}
				}
			}

			if _, isRet := ins.(*ssa.Return); isRet {
				totalReturns++
				for p, mode := range cur.mustHeld {
					if mode != 0 && cur.mustDeferred[p] == 0 {
						returnsHolding[p]++
					}
				}
				break
			}
			lc.step(cur, ins, true)
		}
	}

	// Second pass: emit diagnostics and propagate held locks into defer/in-place closures.
	for _, b := range fn.Blocks {
		if b == fn.Recover || inStates[b] == nil {
			continue
		}
		cur := inStates[b].clone()
		for _, ins := range b.Instrs {
			switch ins := ins.(type) {
			case *ssa.Defer:
				lc.propagateClosureState(ins.Common(), cur)
			case *ssa.Call:
				cc := ins.Common()
				lc.propagateClosureState(cc, cur)
				k, recv := lockOp(cc)
				if k != opNone {
					if p, ok := pathOf(recv); ok {
						switch k {
						case opLock, opRLock:
							if cur.mustHeld[p] != 0 {
								pos := instrPos(ins, recv)
								lc.st.report(pos, token.NoPos, LockMisuse,
									fmt.Sprintf("double lock of %s while already held (self-deadlock)", lockDisplayName(p)))
							}
						case opUnlock:
							if cur.mayHeld[p] == 0 {
								if !cur.unresolvedLock {
									pos := instrPos(ins, recv)
									lc.st.report(pos, token.NoPos, LockMisuse,
										fmt.Sprintf("unlock of %s which is not held (and not covered by //gosree:holds)", lockDisplayName(p)))
								}
							} else if cur.mayHeld[p] == lockRead {
								pos := instrPos(ins, recv)
								lc.st.report(pos, token.NoPos, LockMisuse,
									fmt.Sprintf("Unlock called on %s which is only read-locked; use RUnlock", lockDisplayName(p)))
							}
						case opRUnlock:
							if cur.mayHeld[p] == 0 {
								if !cur.unresolvedLock {
									pos := instrPos(ins, recv)
									lc.st.report(pos, token.NoPos, LockMisuse,
										fmt.Sprintf("RUnlock of %s which is not held (and not covered by //gosree:holds)", lockDisplayName(p)))
								}
							} else if cur.mustHeld[p] == lockWrite {
								pos := instrPos(ins, recv)
								lc.st.report(pos, token.NoPos, LockMisuse,
									fmt.Sprintf("RUnlock called on %s which is write-locked; use Unlock", lockDisplayName(p)))
							}
						}
					}
				}
			case *ssa.Return:
				pos := returnPos(ins, fn)
				for p, mode := range cur.mustHeld {
					if mode == 0 {
						continue
					}
					if entry.mustHeld[p] != 0 || entry.mayHeld[p] != 0 {
						continue
					}
					if cur.mustDeferred[p] != 0 {
						continue
					}
					// Distinguish uniform lock-acquiring helpers from unbalanced early-return leaks.
					if !unlockedAnywhere[p] && returnsHolding[p] == totalReturns && canEscapeToCaller(p) {
						continue
					}
					// Distinguish TryLock wrapper helpers (e.g. func TryAcquire() bool).
					if !unlockedAnywhere[p] && lockedByTry[p] && !lockedDirectly[p] && canEscapeToCaller(p) && returnsBool(fn) {
						continue
					}
					lc.st.report(pos, token.NoPos, LockLeak,
						fmt.Sprintf("mutex %s acquired locally is still held at return (missing Unlock or dominating defer Unlock)",
							lockDisplayName(p)))
				}
			}
			lc.step(cur, ins, true)
		}
	}
}

func (lc *lockChecker) entryState(fn *ssa.Function) *lockState {
	entry := newLockState()

	// Seed from //gosree:holds annotations.
	if obj, ok := fn.Object().(*types.Func); ok {
		mus := lc.st.ix.Holds[obj]
		if len(mus) == 0 {
			mus = lc.st.ix.Holds[obj.Origin()]
		}
		for _, mu := range mus {
			if p, ok := holdsLockPath(lc.st.ssa.Pkg, fn, mu); ok {
				entry.mustHeld[p] = lockWrite
				entry.mayHeld[p] = lockWrite
			}
		}
	}

	// Seed anonymous closures from parent defer / synchronous call sites.
	if fn.Parent() != nil && lc.closureSeen[fn] {
		for p, m := range lc.closureMay[fn] {
			entry.mayHeld[p] = max(entry.mayHeld[p], m)
		}
		for p, m := range lc.closureMust[fn] {
			entry.mustHeld[p] = max(entry.mustHeld[p], m)
		}
	}

	return entry
}

func holdsLockPath(pkg *ssa.Package, fn *ssa.Function, mu *types.Var) (lockPath, bool) {
	if mu == nil {
		return lockPath{}, false
	}
	if !mu.IsField() {
		if pkg != nil {
			if g, ok := pkg.Members[mu.Name()].(*ssa.Global); ok {
				return lockPath{root: g}, true
			}
		}
		return lockPath{}, false
	}
	if len(fn.Params) == 0 {
		return lockPath{}, false
	}
	recv := fn.Params[0]
	s, ok := derefStruct(recv.Type())
	if !ok {
		return lockPath{}, false
	}
	target := mu.Origin()
	for i := range s.NumFields() {
		if s.Field(i).Origin() == target {
			return lockPath{root: recv, steps: "." + strconv.Itoa(i)}, true
		}
	}
	return lockPath{}, false
}

func (lc *lockChecker) propagateClosureState(cc *ssa.CallCommon, cur *lockState) {
	mc, ok := cc.Value.(*ssa.MakeClosure)
	if !ok {
		return
	}
	anon, ok := mc.Fn.(*ssa.Function)
	if !ok {
		return
	}
	mappedMay := map[lockPath]lockMode{}
	mappedMust := map[lockPath]lockMode{}

	mapInto := func(src map[lockPath]lockMode, dst map[lockPath]lockMode) {
		for p, mode := range src {
			if mode == 0 {
				continue
			}
			if _, isGlobal := p.root.(*ssa.Global); isGlobal {
				dst[p] = max(dst[p], mode)
				continue
			}
			for i, b := range mc.Bindings {
				if i >= len(anon.FreeVars) {
					break
				}
				if b == p.root {
					np := lockPath{root: anon.FreeVars[i], steps: p.steps}
					dst[np] = max(dst[np], mode)
				} else if bp, ok := pathOf(b); ok && bp.root == p.root && strings.HasPrefix(p.steps, bp.steps) {
					np := lockPath{root: anon.FreeVars[i], steps: p.steps[len(bp.steps):]}
					dst[np] = max(dst[np], mode)
				}
			}
		}
	}
	mapInto(cur.mayHeld, mappedMay)
	mapInto(cur.mustHeld, mappedMust)

	if !lc.closureSeen[anon] {
		lc.closureSeen[anon] = true
		lc.closureMay[anon] = mappedMay
		lc.closureMust[anon] = mappedMust
		return
	}
	for p, m := range mappedMay {
		lc.closureMay[anon][p] = max(lc.closureMay[anon][p], m)
	}
	for p, m := range lc.closureMust[anon] {
		if n, ok := mappedMust[p]; ok {
			lc.closureMust[anon][p] = min(m, n)
		} else {
			delete(lc.closureMust[anon], p)
		}
	}
}

func (lc *lockChecker) runDataflow(fn *ssa.Function, entry *lockState, useSummaries bool) map[*ssa.BasicBlock]*lockState {
	in := map[*ssa.BasicBlock]*lockState{
		fn.Blocks[0]: entry.clone(),
	}
	worklist := []*ssa.BasicBlock{fn.Blocks[0]}
	inQueue := map[*ssa.BasicBlock]bool{fn.Blocks[0]: true}

	for len(worklist) > 0 {
		b := worklist[0]
		worklist = worklist[1:]
		inQueue[b] = false

		cur := in[b].clone()
		for _, ins := range b.Instrs {
			lc.step(cur, ins, useSummaries)
		}

		for succIdx, succ := range b.Succs {
			if succ == fn.Recover {
				continue
			}
			edge := tryEdge(cur, b, succIdx)
			prev := in[succ]
			joined := joinLockState(prev, edge)
			if !sameLockState(prev, joined) {
				in[succ] = joined
				if !inQueue[succ] {
					worklist = append(worklist, succ)
					inQueue[succ] = true
				}
			}
		}
	}
	return in
}

func (lc *lockChecker) step(cur *lockState, ins ssa.Instruction, useSummaries bool) {
	switch ins := ins.(type) {
	case *ssa.Defer:
		cc := ins.Common()
		if k, recv := lockOp(cc); k == opUnlock || k == opRUnlock {
			if p, ok := pathOf(recv); ok {
				mode := lockWrite
				if k == opRUnlock {
					mode = lockRead
				}
				cur.mustDeferred[p] = max(cur.mustDeferred[p], mode)
				cur.mayDeferred[p] = max(cur.mayDeferred[p], mode)
			}
			return
		}
		if useSummaries {
			if mc, ok := cc.Value.(*ssa.MakeClosure); ok {
				if anon, ok := mc.Fn.(*ssa.Function); ok {
					if sum := lc.summaries[anon]; sum != nil {
						for _, eff := range sum.mustReleases {
							if p, ok := effectToPath(eff, cc.Args, mc.Bindings); ok {
								cur.mustDeferred[p] = max(cur.mustDeferred[p], eff.mode)
								cur.mayDeferred[p] = max(cur.mayDeferred[p], eff.mode)
							}
						}
					}
				}
			}
		}

	case *ssa.Call:
		cc := ins.Common()
		if k, recv := lockOp(cc); k != opNone {
			if p, ok := pathOf(recv); ok {
				switch k {
				case opLock:
					cur.mustHeld[p] = lockWrite
					cur.mayHeld[p] = lockWrite
				case opRLock:
					cur.mustHeld[p] = max(cur.mustHeld[p], lockRead)
					cur.mayHeld[p] = max(cur.mayHeld[p], lockRead)
				case opUnlock, opRUnlock:
					delete(cur.mustHeld, p)
					delete(cur.mayHeld, p)
				}
			} else if k == opLock || k == opRLock {
				cur.unresolvedLock = true
			}
			return
		}
		if useSummaries {
			if callee := cc.StaticCallee(); callee != nil {
				if sum := lc.summaries[callee]; sum != nil {
					var bindings []ssa.Value
					if mc, ok := cc.Value.(*ssa.MakeClosure); ok {
						bindings = mc.Bindings
					}
					for _, eff := range sum.releases {
						if p, ok := effectToPath(eff, cc.Args, bindings); ok {
							delete(cur.mustHeld, p)
							delete(cur.mayHeld, p)
						}
					}
					for _, eff := range sum.acquires {
						if p, ok := effectToPath(eff, cc.Args, bindings); ok {
							cur.mustHeld[p] = max(cur.mustHeld[p], eff.mode)
							cur.mayHeld[p] = max(cur.mayHeld[p], eff.mode)
						}
					}
					return
				}
			}
		}
		// If a mutex address itself is passed directly to an unknown/external function (other than
		// sync.Cond.Wait which re-acquires), conservatively drop it from mustHeld.
		if !isCondWait(cc) {
			for _, arg := range cc.Args {
				if isMutexPtrType(arg.Type()) {
					if p, ok := pathOf(arg); ok {
						delete(cur.mustHeld, p)
					}
				}
			}
		}
	}
}

func isCondWait(cc *ssa.CallCommon) bool {
	if cc == nil || cc.IsInvoke() {
		return false
	}
	callee := cc.StaticCallee()
	if callee == nil {
		return false
	}
	obj, ok := callee.Object().(*types.Func)
	return ok && obj.FullName() == "(*sync.Cond).Wait"
}

func isMutexPtrType(t types.Type) bool {
	if ptr, ok := t.Underlying().(*types.Pointer); ok {
		if named, ok := ptr.Elem().(*types.Named); ok {
			obj := named.Obj()
			if obj.Pkg() != nil && obj.Pkg().Path() == "sync" && (obj.Name() == "Mutex" || obj.Name() == "RWMutex") {
				return true
			}
		}
	}
	if named, ok := t.(*types.Named); ok {
		obj := named.Obj()
		if obj.Pkg() != nil && obj.Pkg().Path() == "sync" && obj.Name() == "Locker" {
			return true
		}
	}
	return false
}

func unwrapBoolCond(v ssa.Value) (ssa.Value, bool) {
	negated := false
	for {
		switch x := v.(type) {
		case *ssa.UnOp:
			if x.Op == token.NOT {
				negated = !negated
				v = x.X
				continue
			}
		case *ssa.BinOp:
			if x.Op == token.EQL || x.Op == token.NEQ {
				if c, ok := x.Y.(*ssa.Const); ok && c.Value != nil && c.Value.Kind() == constant.Bool {
					if constant.BoolVal(c.Value) == (x.Op == token.NEQ) {
						negated = !negated
					}
					v = x.X
					continue
				}
				if c, ok := x.X.(*ssa.Const); ok && c.Value != nil && c.Value.Kind() == constant.Bool {
					if constant.BoolVal(c.Value) == (x.Op == token.NEQ) {
						negated = !negated
					}
					v = x.Y
					continue
				}
			}
		}
		break
	}
	return v, negated
}

func tryEdge(out *lockState, b *ssa.BasicBlock, succ int) *lockState {
	if len(b.Instrs) == 0 {
		return out
	}
	iff, ok := b.Instrs[len(b.Instrs)-1].(*ssa.If)
	if !ok {
		return out
	}
	cond, negated := unwrapBoolCond(iff.Cond)
	c, ok := cond.(*ssa.Call)
	if !ok {
		return out
	}
	k, recv := lockOp(c.Common())
	if k != opTryLock && k != opTryRLock {
		return out
	}
	if (succ == 0) == negated {
		return out
	}
	p, ok := pathOf(recv)
	if !ok {
		return out
	}
	edge := out.clone()
	if k == opTryLock {
		edge.mustHeld[p] = lockWrite
		edge.mayHeld[p] = lockWrite
	} else {
		edge.mustHeld[p] = max(edge.mustHeld[p], lockRead)
		edge.mayHeld[p] = max(edge.mayHeld[p], lockRead)
	}
	return edge
}

func lockOp(cc *ssa.CallCommon) (lockOpKind, ssa.Value) {
	if cc == nil || cc.IsInvoke() {
		return opNone, nil
	}
	if callee := cc.StaticCallee(); callee != nil {
		if len(cc.Args) >= 1 {
			if obj, ok := callee.Object().(*types.Func); ok {
				if k := lockOps[obj.FullName()]; k != opNone {
					return k, cc.Args[0]
				}
			}
		}
	}
	// Handle bound method values like u := mu.Unlock; defer u().
	if mc, ok := cc.Value.(*ssa.MakeClosure); ok && len(mc.Bindings) == 1 {
		if wrapper, ok := mc.Fn.(*ssa.Function); ok && strings.HasPrefix(wrapper.Synthetic, "bound method wrapper for ") {
			if name, found := strings.CutPrefix(wrapper.Synthetic, "bound method wrapper for "); found {
				if k := lockOps[name]; k != opNone {
					return k, mc.Bindings[0]
				}
			}
		}
	}
	return opNone, nil
}

func pathOf(v ssa.Value) (lockPath, bool) {
	var steps []string
	seen := map[ssa.Value]bool{}
	for v != nil && !seen[v] {
		seen[v] = true
		switch x := v.(type) {
		case *ssa.FieldAddr:
			steps = append(steps, "."+strconv.Itoa(x.Field))
			v = x.X
		case *ssa.Field:
			steps = append(steps, "."+strconv.Itoa(x.Field))
			v = x.X
		case *ssa.IndexAddr:
			steps = append(steps, "["+indexKey(x.Index)+"]")
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		case *ssa.UnOp:
			if x.Op != token.MUL || !stableLoad(x) {
				return lockPath{}, false
			}
			if sv := singleStoreValue(x); sv != nil {
				v = sv
				continue
			}
			steps = append(steps, "*")
			v = x.X
		default:
			slices.Reverse(steps)
			return lockPath{root: v, steps: strings.Join(steps, "")}, true
		}
	}
	return lockPath{}, false
}

func singleStoreValue(load *ssa.UnOp) ssa.Value {
	cell, ok := load.X.(*ssa.Alloc)
	if !ok || cell.Referrers() == nil {
		return nil
	}
	var store *ssa.Store
	for _, r := range *cell.Referrers() {
		switch r := r.(type) {
		case *ssa.MakeClosure:
			return nil
		case *ssa.Store:
			if r.Addr == cell {
				if store != nil {
					return nil
				}
				store = r
			}
		}
	}
	if store != nil && store.Block() != nil && dominates(store, load) {
		return store.Val
	}
	return nil
}

func stableLoad(load *ssa.UnOp) bool {
	switch cell := load.X.(type) {
	case *ssa.FreeVar:
		if cell.Referrers() == nil {
			return true
		}
		for _, r := range *cell.Referrers() {
			if s, ok := r.(*ssa.Store); ok && s.Addr == cell {
				return false
			}
		}
		return true
	case *ssa.Alloc:
		if cell.Referrers() == nil {
			return true
		}
		var store *ssa.Store
		for _, r := range *cell.Referrers() {
			switch r := r.(type) {
			case *ssa.Store:
				if r.Addr == cell {
					if store != nil {
						return false
					}
					store = r
				}
			case *ssa.MakeClosure:
				for j, b := range r.Bindings {
					if b == cell {
						if fn, ok := r.Fn.(*ssa.Function); ok && j < len(fn.FreeVars) && freeVarWritten(fn.FreeVars[j]) {
							return false
						}
					}
				}
			}
		}
		return store == nil || (store.Block() != nil && dominates(store, load))
	case *ssa.FieldAddr:
		fn := load.Parent()
		if fn == nil {
			return false
		}
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				if s, ok := ins.(*ssa.Store); ok {
					if fa, ok := s.Addr.(*ssa.FieldAddr); ok && fa.Field == cell.Field && types.Identical(fa.X.Type(), cell.X.Type()) {
						return false
					}
				}
			}
		}
		return true
	}
	return false
}

func freeVarWritten(fv *ssa.FreeVar) bool {
	if fv == nil || fv.Referrers() == nil {
		return false
	}
	for _, r := range *fv.Referrers() {
		if s, ok := r.(*ssa.Store); ok && s.Addr == fv {
			return true
		}
	}
	return false
}

func dominates(a, b ssa.Instruction) bool {
	if a.Block() == nil || b.Block() == nil {
		return false
	}
	if a.Block() == b.Block() {
		for _, ins := range a.Block().Instrs {
			if ins == a {
				return true
			}
			if ins == b {
				return false
			}
		}
		return false
	}
	return a.Block().Dominates(b.Block())
}

func canEscapeToCaller(p lockPath) bool {
	switch p.root.(type) {
	case *ssa.Parameter, *ssa.Global, *ssa.FreeVar:
		return true
	case *ssa.Alloc:
		// A heap-allocated local struct returned to the caller can escape.
		alloc := p.root.(*ssa.Alloc)
		return alloc.Heap
	default:
		return false
	}
}

func returnsBool(fn *ssa.Function) bool {
	if fn.Signature == nil {
		return false
	}
	res := fn.Signature.Results()
	for i := range res.Len() {
		if basic, ok := res.At(i).Type().Underlying().(*types.Basic); ok && basic.Kind() == types.Bool {
			return true
		}
	}
	return false
}

func returnPos(ret *ssa.Return, fn *ssa.Function) token.Pos {
	if ret.Pos().IsValid() {
		return ret.Pos()
	}
	if syn := fn.Syntax(); syn != nil {
		if syn.End().IsValid() {
			return syn.End() - 1
		}
		if syn.Pos().IsValid() {
			return syn.Pos()
		}
	}
	if fn.Pos().IsValid() {
		return fn.Pos()
	}
	return token.NoPos
}

func indexKey(v ssa.Value) string {
	if c, ok := v.(*ssa.Const); ok && c.Value != nil {
		return "c:" + c.Value.ExactString()
	}
	return v.Name()
}

func lockDisplayName(p lockPath) string {
	if p.root == nil {
		return "mutex"
	}
	name := p.root.Name()
	if g, ok := p.root.(*ssa.Global); ok && g.Object() != nil {
		name = g.Object().Name()
	} else if a, ok := p.root.(*ssa.Alloc); ok && a.Comment != "" {
		name = a.Comment
	}
	if p.steps == "" {
		return name
	}
	t := p.root.Type()
	var b strings.Builder
	b.WriteString(name)
	rest := p.steps
	for len(rest) > 0 {
		if rest[0] == '*' {
			if ptr, ok := t.Underlying().(*types.Pointer); ok {
				t = ptr.Elem()
			}
			rest = rest[1:]
			continue
		}
		if rest[0] == '[' {
			end := strings.IndexByte(rest, ']')
			if end < 0 {
				break
			}
			b.WriteString("[...]")
			if ptr, ok := t.Underlying().(*types.Pointer); ok {
				t = ptr.Elem()
			}
			switch elem := t.Underlying().(type) {
			case *types.Slice:
				t = elem.Elem()
			case *types.Array:
				t = elem.Elem()
			}
			rest = rest[end+1:]
			continue
		}
		if rest[0] == '.' {
			rest = rest[1:]
			end := 0
			for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
				end++
			}
			idx, err := strconv.Atoi(rest[:end])
			rest = rest[end:]
			if err == nil {
				if s, ok := derefStruct(t); ok && idx >= 0 && idx < s.NumFields() {
					f := s.Field(idx)
					b.WriteByte('.')
					b.WriteString(f.Name())
					t = f.Type()
					continue
				}
			}
		}
		break
	}
	return b.String()
}
