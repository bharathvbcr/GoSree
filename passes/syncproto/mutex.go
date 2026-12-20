package syncproto

import (
	"fmt"
	"go/constant"
	"go/token"
	"go/types"
	"sort"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/kinds"
)

type mutexOpKind uint8

const (
	mtxNone mutexOpKind = iota
	mtxLock
	mtxRLock
	mtxTryLock
	mtxTryRLock
	mtxUnlock
	mtxRUnlock
)

// lockMode is a bitmask of held lock modes for a mutex objKey.
type lockMode uint8

const (
	lockBitRead  lockMode = 1 << 0
	lockBitWrite lockMode = 1 << 1
)

// lockTarget identifies a mutex relative to a function's interface (parameter, closure free
// variable, or package global) plus an optional struct field index path.
type lockTarget struct {
	paramIdx int // >= 0 if parameter-rooted, else -1
	freeIdx  int // >= 0 if closure FreeVar-rooted, else -1
	global   *ssa.Global
	path     string
}

func (t lockTarget) valid() bool {
	return t.paramIdx >= 0 || t.freeIdx >= 0 || t.global != nil
}

// mutexFuncSummary summarizes the interprocedural lock effects of a function.
type mutexFuncSummary struct {
	// mustAcq / mayAcq: locks held at function exit (after deferred calls run).
	mustAcq map[lockTarget]lockMode
	mayAcq  map[lockTarget]lockMode
	// mustRel / mayRel: locks released by this function (not held at exit).
	mustRel map[lockTarget]lockMode
	mayRel  map[lockTarget]lockMode
}

func newMutexFuncSummary() *mutexFuncSummary {
	return &mutexFuncSummary{
		mustAcq: map[lockTarget]lockMode{},
		mayAcq:  map[lockTarget]lockMode{},
		mustRel: map[lockTarget]lockMode{},
		mayRel:  map[lockTarget]lockMode{},
	}
}

func (s *mutexFuncSummary) equal(o *mutexFuncSummary) bool {
	return lockTargetMapEqual(s.mustAcq, o.mustAcq) &&
		lockTargetMapEqual(s.mayAcq, o.mayAcq) &&
		lockTargetMapEqual(s.mustRel, o.mustRel) &&
		lockTargetMapEqual(s.mayRel, o.mayRel)
}

func lockTargetMapEqual(a, b map[lockTarget]lockMode) bool {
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

// mutexMethod classifies a call to a sync.Mutex or sync.RWMutex method.
func mutexMethod(call *ssa.CallCommon) (op mutexOpKind, recv ssa.Value, isRW bool) {
	if call == nil || call.IsInvoke() || len(call.Args) == 0 {
		return mtxNone, nil, false
	}
	fn := call.StaticCallee()
	if fn == nil {
		return mtxNone, nil, false
	}
	obj, ok := fn.Object().(*types.Func)
	if !ok || obj == nil || obj.Pkg() == nil || obj.Pkg().Path() != "sync" {
		return mtxNone, nil, false
	}
	p, ok := types.Unalias(call.Args[0].Type()).Underlying().(*types.Pointer)
	if !ok {
		return mtxNone, nil, false
	}
	qname := kinds.QualifiedName(p.Elem())
	switch qname {
	case "sync.Mutex":
		switch obj.Name() {
		case "Lock":
			return mtxLock, call.Args[0], false
		case "TryLock":
			return mtxTryLock, call.Args[0], false
		case "Unlock":
			return mtxUnlock, call.Args[0], false
		}
	case "sync.RWMutex":
		switch obj.Name() {
		case "Lock":
			return mtxLock, call.Args[0], true
		case "TryLock":
			return mtxTryLock, call.Args[0], true
		case "Unlock":
			return mtxUnlock, call.Args[0], true
		case "RLock":
			return mtxRLock, call.Args[0], true
		case "TryRLock":
			return mtxTryRLock, call.Args[0], true
		case "RUnlock":
			return mtxRUnlock, call.Args[0], true
		}
	}
	return mtxNone, nil, false
}

// keyToTarget maps an objKey inside fn to a lockTarget if rooted at a param, freeVar, or global.
func keyToTarget(fn *ssa.Function, k objKey) lockTarget {
	if !k.valid() {
		return lockTarget{paramIdx: -1, freeIdx: -1}
	}
	switch r := k.root.(type) {
	case *ssa.Parameter:
		for i, p := range fn.Params {
			if p == r {
				return lockTarget{paramIdx: i, freeIdx: -1, path: k.path}
			}
		}
	case *ssa.FreeVar:
		for i, fv := range fn.FreeVars {
			if fv == r {
				return lockTarget{paramIdx: -1, freeIdx: i, path: k.path}
			}
		}
	case *ssa.Global:
		return lockTarget{paramIdx: -1, freeIdx: -1, global: r, path: k.path}
	}
	return lockTarget{paramIdx: -1, freeIdx: -1}
}

// targetToKey instantiates a callee's lockTarget at a call site in the caller.
func targetToKey(t lockTarget, args []ssa.Value, mc *ssa.MakeClosure) objKey {
	if !t.valid() {
		return objKey{}
	}
	if t.global != nil {
		return objKey{root: t.global, path: t.path}
	}
	if t.paramIdx >= 0 && t.paramIdx < len(args) {
		ak := resolveArgOrCell(args[t.paramIdx])
		if ak.valid() {
			return objKey{root: ak.root, path: ak.path + t.path}
		}
	}
	if t.freeIdx >= 0 && mc != nil && t.freeIdx < len(mc.Bindings) {
		bk := resolveArgOrCell(mc.Bindings[t.freeIdx])
		if bk.valid() {
			return objKey{root: bk.root, path: bk.path + t.path}
		}
	}
	return objKey{}
}

// resolveArgOrCell resolves v to an objKey, also following a single-store pointer Alloc cell
// (which SSA creates when a pointer parameter or local is captured by a closure).
func resolveArgOrCell(v ssa.Value) objKey {
	if alloc, ok := v.(*ssa.Alloc); ok {
		if stored := soleStoreVal(alloc); stored != nil {
			if _, isPtr := stored.Type().Underlying().(*types.Pointer); isPtr {
				if sk := resolveKey(stored, nil); sk.valid() {
					return sk
				}
			}
		}
	}
	return resolveKey(v, nil)
}

// callerKeyToCalleeTargets maps a held objKey in caller into matching lockTarget(s) of callee at a call site.
func callerKeyToCalleeTargets(k objKey, args []ssa.Value, mc *ssa.MakeClosure) []lockTarget {
	if !k.valid() {
		return nil
	}
	var out []lockTarget
	if g, ok := k.root.(*ssa.Global); ok {
		out = append(out, lockTarget{paramIdx: -1, freeIdx: -1, global: g, path: k.path})
	}
	for i, arg := range args {
		ak := resolveArgOrCell(arg)
		if ak.valid() && ak.root == k.root && hasFieldPathPrefix(k.path, ak.path) {
			out = append(out, lockTarget{paramIdx: i, freeIdx: -1, path: k.path[len(ak.path):]})
		}
	}
	if mc != nil {
		for i, b := range mc.Bindings {
			bk := resolveArgOrCell(b)
			if bk.valid() && bk.root == k.root && hasFieldPathPrefix(k.path, bk.path) {
				out = append(out, lockTarget{paramIdx: -1, freeIdx: i, path: k.path[len(bk.path):]})
			}
		}
	}
	return out
}

func hasFieldPathPrefix(full, prefix string) bool {
	if prefix == "" {
		return true
	}
	if full == prefix {
		return true
	}
	return len(full) > len(prefix) && full[:len(prefix)] == prefix && full[len(prefix)] == '.'
}

// blockLockState holds the forward dataflow state at a CFG point.
type blockLockState struct {
	mustHeld     map[objKey]lockMode
	mayHeld      map[objKey]lockMode
	mayReadDepth map[objKey]int
	mustRel      map[objKey]lockMode
	mayRel       map[objKey]lockMode
	mustDefers   []*ssa.Defer
	mayDefers    []*ssa.Defer
	doubleLocked map[objKey]bool
}

const maxReadLockDepth = 8

func newBlockLockState() *blockLockState {
	return &blockLockState{
		mustHeld:     map[objKey]lockMode{},
		mayHeld:      map[objKey]lockMode{},
		mayReadDepth: map[objKey]int{},
		mustRel:      map[objKey]lockMode{},
		mayRel:       map[objKey]lockMode{},
		doubleLocked: map[objKey]bool{},
	}
}

func (b *blockLockState) clone() *blockLockState {
	c := &blockLockState{
		mustHeld:     make(map[objKey]lockMode, len(b.mustHeld)),
		mayHeld:      make(map[objKey]lockMode, len(b.mayHeld)),
		mayReadDepth: make(map[objKey]int, len(b.mayReadDepth)),
		mustRel:      make(map[objKey]lockMode, len(b.mustRel)),
		mayRel:       make(map[objKey]lockMode, len(b.mayRel)),
		mustDefers:   append([]*ssa.Defer(nil), b.mustDefers...),
		mayDefers:    append([]*ssa.Defer(nil), b.mayDefers...),
		doubleLocked: make(map[objKey]bool, len(b.doubleLocked)),
	}
	for k, v := range b.mustHeld {
		c.mustHeld[k] = v
	}
	for k, v := range b.mayHeld {
		c.mayHeld[k] = v
	}
	for k, v := range b.mayReadDepth {
		c.mayReadDepth[k] = v
	}
	for k, v := range b.mustRel {
		c.mustRel[k] = v
	}
	for k, v := range b.mayRel {
		c.mayRel[k] = v
	}
	for k, v := range b.doubleLocked {
		c.doubleLocked[k] = v
	}
	return c
}

func (b *blockLockState) equal(o *blockLockState) bool {
	if !lockKeyMapEqual(b.mustHeld, o.mustHeld) ||
		!lockKeyMapEqual(b.mayHeld, o.mayHeld) ||
		len(b.mayReadDepth) != len(o.mayReadDepth) ||
		!lockKeyMapEqual(b.mustRel, o.mustRel) ||
		!lockKeyMapEqual(b.mayRel, o.mayRel) ||
		len(b.mustDefers) != len(o.mustDefers) ||
		len(b.mayDefers) != len(o.mayDefers) ||
		len(b.doubleLocked) != len(o.doubleLocked) {
		return false
	}
	for k, v := range b.mayReadDepth {
		if o.mayReadDepth[k] != v {
			return false
		}
	}
	for i := range b.mustDefers {
		if b.mustDefers[i] != o.mustDefers[i] {
			return false
		}
	}
	for i := range b.mayDefers {
		if b.mayDefers[i] != o.mayDefers[i] {
			return false
		}
	}
	for k, v := range b.doubleLocked {
		if o.doubleLocked[k] != v {
			return false
		}
	}
	return true
}

func lockKeyMapEqual(a, b map[objKey]lockMode) bool {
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

func joinLockStates(states []*blockLockState) *blockLockState {
	if len(states) == 0 {
		return newBlockLockState()
	}
	res := states[0].clone()
	for _, s := range states[1:] {
		// mustHeld: intersection (bitwise AND)
		for k, v := range res.mustHeld {
			m := v & s.mustHeld[k]
			if m == 0 {
				delete(res.mustHeld, k)
			} else {
				res.mustHeld[k] = m
			}
		}
		// mayHeld: union (bitwise OR)
		for k, v := range s.mayHeld {
			res.mayHeld[k] |= v
		}
		// mayReadDepth: max (bounded)
		for k, d := range s.mayReadDepth {
			if d > res.mayReadDepth[k] {
				res.mayReadDepth[k] = d
			}
		}
		// mustRel: intersection (bitwise AND)
		for k, v := range res.mustRel {
			m := v & s.mustRel[k]
			if m == 0 {
				delete(res.mustRel, k)
			} else {
				res.mustRel[k] = m
			}
		}
		// mayRel: union (bitwise OR)
		for k, v := range s.mayRel {
			res.mayRel[k] |= v
		}
		// mustDefers: intersection
		var nextMust []*ssa.Defer
		for _, d := range res.mustDefers {
			if containsDefer(s.mustDefers, d) {
				nextMust = append(nextMust, d)
			}
		}
		res.mustDefers = nextMust
		// mayDefers: union
		for _, d := range s.mayDefers {
			if !containsDefer(res.mayDefers, d) {
				res.mayDefers = append(res.mayDefers, d)
			}
		}
		// doubleLocked: union
		for k, v := range s.doubleLocked {
			if v {
				res.doubleLocked[k] = true
			}
		}
	}
	return res
}

func containsDefer(list []*ssa.Defer, target *ssa.Defer) bool {
	for _, d := range list {
		if d == target {
			return true
		}
	}
	return false
}

// unwrapBoolCond unwraps boolean negations, comparisons to bool constants, and single-store local bools.
func unwrapBoolCond(v ssa.Value) (cond ssa.Value, negated bool) {
	cond = v
	for range 12 {
		switch x := cond.(type) {
		case *ssa.UnOp:
			if x.Op == token.NOT {
				cond = x.X
				negated = !negated
				continue
			}
			if x.Op == token.MUL {
				if alloc, ok := x.X.(*ssa.Alloc); ok {
					if stored := soleStoreVal(alloc); stored != nil {
						cond = stored
						continue
					}
				}
			}
		case *ssa.BinOp:
			if x.Op == token.EQL || x.Op == token.NEQ {
				var other ssa.Value
				var bv bool
				if c, ok := x.Y.(*ssa.Const); ok && c.Value != nil && c.Value.Kind() == constant.Bool {
					other = x.X
					bv = constant.BoolVal(c.Value)
				} else if c, ok := x.X.(*ssa.Const); ok && c.Value != nil && c.Value.Kind() == constant.Bool {
					other = x.Y
					bv = constant.BoolVal(c.Value)
				}
				if other != nil {
					if (x.Op == token.EQL && !bv) || (x.Op == token.NEQ && bv) {
						negated = !negated
					}
					cond = other
					continue
				}
			}
		}
		break
	}
	return cond, negated
}

// tryLockUsedByIf reports whether the boolean result of call flows into an *ssa.If condition.
func tryLockUsedByIf(call *ssa.Call) bool {
	return valFlowsToIf(call, 0)
}

func valFlowsToIf(v ssa.Value, depth int) bool {
	if v == nil || depth > 6 {
		return false
	}
	refs := v.Referrers()
	if refs == nil {
		return false
	}
	for _, r := range *refs {
		switch x := r.(type) {
		case *ssa.If:
			if x.Cond == v {
				return true
			}
		case *ssa.UnOp:
			if x.Op == token.NOT && valFlowsToIf(x, depth+1) {
				return true
			}
		case *ssa.BinOp:
			if (x.Op == token.EQL || x.Op == token.NEQ) && valFlowsToIf(x, depth+1) {
				return true
			}
		case *ssa.Store:
			if x.Val == v {
				if alloc, ok := x.Addr.(*ssa.Alloc); ok && soleStoreVal(alloc) == v {
					if arefs := alloc.Referrers(); arefs != nil {
						for _, ar := range *arefs {
							if ld, ok := ar.(*ssa.UnOp); ok && ld.Op == token.MUL && valFlowsToIf(ld, depth+1) {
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

// applyTryEdge adds the lock acquired by TryLock/TryRLock on the branch where it succeeded.
func applyTryEdge(out *blockLockState, b *ssa.BasicBlock, succ int) *blockLockState {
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
	op, recv, _ := mutexMethod(&c.Call)
	if op != mtxTryLock && op != mtxTryRLock {
		return out
	}
	// succ == 0 is the true branch; succ == 1 is the false branch.
	if (succ == 0) == negated {
		return out
	}
	k := resolveKey(recv, nil)
	if !k.valid() {
		return out
	}
	edge := out.clone()
	if op == mtxTryLock {
		edge.mustHeld[k] |= lockBitWrite
		edge.mayHeld[k] |= lockBitWrite
	} else {
		edge.mustHeld[k] |= lockBitRead
		edge.mayHeld[k] |= lockBitRead
		incReadDepth(edge.mayReadDepth, k)
	}
	return edge
}

// seedHoldsEntry seeds entry lock state from //gosree:holds annotations on fn.
func (st *state) seedHoldsEntry(fn *ssa.Function, entry *blockLockState) {
	if st.ix == nil || fn == nil {
		return
	}
	obj, ok := fn.Object().(*types.Func)
	if !ok || obj == nil {
		return
	}
	mus := st.ix.Holds[obj.Origin()]
	if len(mus) == 0 {
		return
	}
	for _, muVar := range mus {
		k := st.holdsVarToKey(fn, muVar)
		if !k.valid() {
			continue
		}
		entry.mustHeld[k] |= lockBitWrite
		entry.mayHeld[k] |= lockBitWrite | lockBitRead
	}
}

func (st *state) holdsVarToKey(fn *ssa.Function, muVar *types.Var) objKey {
	if muVar == nil {
		return objKey{}
	}
	if muVar.IsField() {
		if fn.Signature.Recv() == nil || len(fn.Params) == 0 {
			return objKey{}
		}
		recv := fn.Params[0]
		t := types.Unalias(recv.Type())
		if p, ok := t.Underlying().(*types.Pointer); ok {
			t = types.Unalias(p.Elem())
		}
		if path, ok := findStructFieldPath(t, muVar, map[types.Type]bool{}); ok {
			return objKey{root: recv, path: path}
		}
		return objKey{}
	}
	if fn.Pkg != nil {
		for _, m := range fn.Pkg.Members {
			if g, ok := m.(*ssa.Global); ok && g.Object() == muVar {
				return objKey{root: g}
			}
		}
	}
	return objKey{}
}

func findStructFieldPath(t types.Type, target *types.Var, seen map[types.Type]bool) (string, bool) {
	t = types.Unalias(t)
	if seen[t] {
		return "", false
	}
	seen[t] = true
	st, ok := t.Underlying().(*types.Struct)
	if !ok {
		return "", false
	}
	for i := 0; i < st.NumFields(); i++ {
		f := st.Field(i)
		if f == target || f.Origin() == target {
			return fmt.Sprintf(".%d", i), true
		}
		if f.Embedded() {
			ft := types.Unalias(f.Type())
			if p, ok := ft.Underlying().(*types.Pointer); ok {
				ft = types.Unalias(p.Elem())
			}
			if sub, ok := findStructFieldPath(ft, target, seen); ok {
				return fmt.Sprintf(".%d%s", i, sub), true
			}
		}
	}
	return "", false
}

// computeMutexSummaries runs a bounded fixpoint to compute interprocedural mutex summaries
// and caller-held unlock-helper exemptions.
func (st *state) computeMutexSummaries() {
	for _, fn := range st.allFuncs {
		st.mutexSumm[fn] = newMutexFuncSummary()
	}

	// Phase 1: bottom-up fixpoint for acquire/release summaries.
	for iter := 0; iter < maxFixpointIters; iter++ {
		changed := false
		for _, fn := range st.allFuncs {
			if len(fn.Blocks) == 0 {
				continue
			}
			next := st.summarizeMutexFunc(fn)
			if !st.mutexSumm[fn].equal(next) {
				st.mutexSumm[fn] = next
				changed = true
			}
		}
		if !changed {
			break
		}
	}

	// Copy direct parameter mutex summaries into st.paramEff for FuncFact export.
	for _, fn := range st.allFuncs {
		summ := st.mutexSumm[fn]
		if summ == nil {
			continue
		}
		pe := st.paramEff[fn]
		for t, m := range summ.mustAcq {
			if t.paramIdx >= 0 && t.paramIdx < len(pe) && t.path == "" {
				if m&lockBitWrite != 0 {
					pe[t.paramIdx] |= EffMutexLock
				}
				if m&lockBitRead != 0 {
					pe[t.paramIdx] |= EffMutexRLock
				}
			}
		}
		for t, m := range summ.mayRel {
			if t.paramIdx >= 0 && t.paramIdx < len(pe) && t.path == "" {
				if m&lockBitWrite != 0 {
					pe[t.paramIdx] |= EffMutexUnlock
				}
				if m&lockBitRead != 0 {
					pe[t.paramIdx] |= EffMutexRUnlock
				}
			}
		}
	}

	// Phase 2: top-down propagation of callerMayHold for unlock-helper exemption.
	for iter := 0; iter < 8; iter++ {
		changed := false
		for _, fn := range st.allFuncs {
			if len(fn.Blocks) == 0 {
				continue
			}
			if st.propagateCallerHolds(fn) {
				changed = true
			}
		}
		if !changed {
			break
		}
	}
}

func (st *state) calleeMutexSummary(call *ssa.CallCommon) (*mutexFuncSummary, *ssa.MakeClosure) {
	if call == nil || call.IsInvoke() {
		return nil, nil
	}
	if mc, ok := call.Value.(*ssa.MakeClosure); ok {
		if cfn, ok := mc.Fn.(*ssa.Function); ok {
			return st.mutexSumm[cfn], mc
		}
		return nil, nil
	}
	callee := call.StaticCallee()
	if callee == nil {
		return nil, nil
	}
	if s, ok := st.mutexSumm[callee]; ok {
		return s, nil
	}
	// Cross-package FuncFact fallback.
	pe := st.calleeParamEffects(callee)
	if len(pe) == 0 {
		return nil, nil
	}
	s := newMutexFuncSummary()
	hasAny := false
	for i, eff := range pe {
		t := lockTarget{paramIdx: i, freeIdx: -1}
		if eff&EffMutexLock != 0 {
			s.mustAcq[t] |= lockBitWrite
			s.mayAcq[t] |= lockBitWrite
			hasAny = true
		}
		if eff&EffMutexRLock != 0 {
			s.mustAcq[t] |= lockBitRead
			s.mayAcq[t] |= lockBitRead
			hasAny = true
		}
		if eff&EffMutexUnlock != 0 {
			s.mayRel[t] |= lockBitWrite
			hasAny = true
		}
		if eff&EffMutexRUnlock != 0 {
			s.mayRel[t] |= lockBitRead
			hasAny = true
		}
	}
	if !hasAny {
		return nil, nil
	}
	return s, nil
}

// runMutexDataflow runs the forward lock-state fixpoint over fn's CFG.
// If seedCallerHolds is true, fn's callerMayHold entries are seeded into entry.mayHeld.
func (st *state) runMutexDataflow(fn *ssa.Function, seedCallerHolds bool) (inStates, outStates map[*ssa.BasicBlock]*blockLockState) {
	inStates = make(map[*ssa.BasicBlock]*blockLockState, len(fn.Blocks))
	outStates = make(map[*ssa.BasicBlock]*blockLockState, len(fn.Blocks))

	entry := newBlockLockState()
	st.seedHoldsEntry(fn, entry)
	if seedCallerHolds {
		for t, m := range st.callerMayHold[fn] {
			k := localTargetToKey(fn, t)
			if k.valid() {
				entry.mayHeld[k] |= m
			}
		}
	}

	// Worklist in RPO/block order.
	visited := make(map[*ssa.BasicBlock]bool, len(fn.Blocks))
	work := []*ssa.BasicBlock{fn.Blocks[0]}
	steps := 0
	const maxBlockSteps = 8192

	for len(work) > 0 && steps < maxBlockSteps {
		b := work[0]
		work = work[1:]
		steps++

		var in *blockLockState
		if b == fn.Blocks[0] {
			in = entry.clone()
		} else {
			var predOuts []*blockLockState
			for _, pred := range b.Preds {
				if !visited[pred] {
					continue
				}
				pout := outStates[pred]
				if pout == nil {
					continue
				}
				// Find successor edge index for TryLock refinement.
				edgeOut := pout
				for si, succ := range pred.Succs {
					if succ == b {
						edgeOut = applyTryEdge(pout, pred, si)
						break
					}
				}
				predOuts = append(predOuts, edgeOut)
			}
			if len(predOuts) == 0 {
				continue
			}
			in = joinLockStates(predOuts)
		}

		if visited[b] && inStates[b] != nil && inStates[b].equal(in) {
			continue
		}
		visited[b] = true
		inStates[b] = in

		cur := in.clone()
		for _, ins := range b.Instrs {
			st.stepMutexInstr(fn, cur, ins, false)
		}

		if outStates[b] == nil || !outStates[b].equal(cur) {
			outStates[b] = cur
			for _, succ := range b.Succs {
				work = append(work, succ)
			}
		}
	}
	return inStates, outStates
}

func localTargetToKey(fn *ssa.Function, t lockTarget) objKey {
	if !t.valid() {
		return objKey{}
	}
	if t.global != nil {
		return objKey{root: t.global, path: t.path}
	}
	if t.paramIdx >= 0 && t.paramIdx < len(fn.Params) {
		return objKey{root: fn.Params[t.paramIdx], path: t.path}
	}
	if t.freeIdx >= 0 && t.freeIdx < len(fn.FreeVars) {
		return objKey{root: fn.FreeVars[t.freeIdx], path: t.path}
	}
	return objKey{}
}

func (st *state) summarizeMutexFunc(fn *ssa.Function) *mutexFuncSummary {
	_, outStates := st.runMutexDataflow(fn, false)
	var retStates []*blockLockState
	for _, b := range fn.Blocks {
		if len(b.Instrs) == 0 {
			continue
		}
		if _, isRet := b.Instrs[len(b.Instrs)-1].(*ssa.Return); isRet {
			if out := outStates[b]; out != nil {
				retStates = append(retStates, out)
			}
		}
	}
	summ := newMutexFuncSummary()
	if len(retStates) == 0 {
		return summ
	}
	joined := joinLockStates(retStates)
	for k, m := range joined.mustHeld {
		if t := keyToTarget(fn, k); t.valid() {
			summ.mustAcq[t] |= m
		}
	}
	for k, m := range joined.mayHeld {
		if t := keyToTarget(fn, k); t.valid() {
			summ.mayAcq[t] |= m
		}
	}
	for k, m := range joined.mustRel {
		if t := keyToTarget(fn, k); t.valid() {
			// Only count as released if not re-acquired on exit.
			rem := m &^ joined.mayHeld[k]
			if rem != 0 {
				summ.mustRel[t] |= rem
			}
		}
	}
	for k, m := range joined.mayRel {
		if t := keyToTarget(fn, k); t.valid() {
			rem := m &^ joined.mustHeld[k]
			if rem != 0 {
				summ.mayRel[t] |= rem
			}
		}
	}
	return summ
}

func (st *state) propagateCallerHolds(fn *ssa.Function) bool {
	inStates, _ := st.runMutexDataflow(fn, true)
	changed := false

	recordCall := func(call *ssa.CallCommon, mayHeld map[objKey]lockMode) {
		if call == nil || len(mayHeld) == 0 {
			return
		}
		if call.IsInvoke() {
			// Interface call while holding a package global mutex: any in-package method
			// with the same name may be invoked as an unlock helper.
			mname := call.Method.Name()
			for k, mode := range mayHeld {
				g, ok := k.root.(*ssa.Global)
				if !ok || mode == 0 {
					continue
				}
				t := lockTarget{paramIdx: -1, freeIdx: -1, global: g, path: k.path}
				for _, cand := range st.allFuncs {
					if cand.Signature.Recv() != nil && cand.Name() == mname && len(cand.Blocks) > 0 {
						if st.callerMayHold[cand] == nil {
							st.callerMayHold[cand] = map[lockTarget]lockMode{}
						}
						if old := st.callerMayHold[cand][t]; old|mode != old {
							st.callerMayHold[cand][t] = old | mode
							changed = true
						}
					}
				}
			}
			return
		}
		var callee *ssa.Function
		var mc *ssa.MakeClosure
		if m, ok := call.Value.(*ssa.MakeClosure); ok {
			mc = m
			callee, _ = m.Fn.(*ssa.Function)
		} else {
			callee = call.StaticCallee()
		}
		if callee == nil || len(callee.Blocks) == 0 {
			return
		}
		if _, inPkg := st.mutexSumm[callee]; !inPkg {
			return
		}
		for k, mode := range mayHeld {
			if mode == 0 {
				continue
			}
			for _, t := range callerKeyToCalleeTargets(k, call.Args, mc) {
				if st.callerMayHold[callee] == nil {
					st.callerMayHold[callee] = map[lockTarget]lockMode{}
				}
				old := st.callerMayHold[callee][t]
				if old|mode != old {
					st.callerMayHold[callee][t] = old | mode
					changed = true
				}
			}
		}
	}

	for _, b := range fn.Blocks {
		in := inStates[b]
		if in == nil {
			continue
		}
		cur := in.clone()
		for _, ins := range b.Instrs {
			switch x := ins.(type) {
			case *ssa.Call:
				recordCall(&x.Call, cur.mayHeld)
			case *ssa.Go:
				recordCall(&x.Call, cur.mayHeld)
			case *ssa.Defer:
				recordCall(&x.Call, cur.mayHeld)
			case *ssa.RunDefers:
				for i := len(cur.mayDefers) - 1; i >= 0; i-- {
					recordCall(&cur.mayDefers[i].Call, cur.mayHeld)
				}
			}
			st.stepMutexInstr(fn, cur, ins, false)
		}
	}
	return changed
}

// checkMutexes runs the final SYNC004 diagnostic pass for fn.
func (st *state) checkMutexes(fn *ssa.Function) {
	if fn == nil || len(fn.Blocks) == 0 {
		return
	}
	inStates, _ := st.runMutexDataflow(fn, false)
	for _, b := range fn.Blocks {
		in := inStates[b]
		if in == nil {
			continue
		}
		cur := in.clone()
		for _, ins := range b.Instrs {
			st.stepMutexInstr(fn, cur, ins, true)
		}
	}
}

func (st *state) isCallerExemptUnlock(fn *ssa.Function, k objKey, needed lockMode) bool {
	t := keyToTarget(fn, k)
	if !t.valid() {
		return false
	}
	cm := st.callerMayHold[fn]
	if cm == nil {
		return false
	}
	return cm[t]&needed != 0
}

func (st *state) stepMutexInstr(fn *ssa.Function, cur *blockLockState, ins ssa.Instruction, emit bool) {
	switch x := ins.(type) {
	case *ssa.Defer:
		if !containsDefer(cur.mustDefers, x) {
			cur.mustDefers = append(cur.mustDefers, x)
		}
		if !containsDefer(cur.mayDefers, x) {
			cur.mayDefers = append(cur.mayDefers, x)
		}
		return

	case *ssa.RunDefers:
		// Execute deferred calls in LIFO order.
		var toClearMay []struct {
			k    objKey
			mode lockMode
		}
		for i := len(cur.mayDefers) - 1; i >= 0; i-- {
			def := cur.mayDefers[i]
			isMust := containsDefer(cur.mustDefers, def)
			if op, recv, isRW := mutexMethod(&def.Call); op != mtxNone {
				k := resolveKey(recv, nil)
				if !k.valid() {
					continue
				}
				switch op {
				case mtxUnlock:
					if emit && cur.mayHeld[k]&lockBitWrite == 0 && !cur.doubleLocked[k] && !st.isCallerExemptUnlock(fn, k, lockBitWrite) {
						st.report(def.Pos(), CategoryMutex,
							"deferred Unlock called on mutex without holding lock")
					}
					clearLockBit(cur.mustHeld, k, lockBitWrite)
					if isMust {
						clearLockBit(cur.mayHeld, k, lockBitWrite)
						cur.mustRel[k] |= lockBitWrite
					} else {
						toClearMay = append(toClearMay, struct {
							k    objKey
							mode lockMode
						}{k, lockBitWrite})
					}
					cur.mayRel[k] |= lockBitWrite
				case mtxRUnlock:
					if emit && cur.mayHeld[k]&lockBitRead == 0 && !cur.doubleLocked[k] && !st.isCallerExemptUnlock(fn, k, lockBitRead) {
						st.report(def.Pos(), CategoryMutex,
							"deferred RUnlock called on sync.RWMutex without holding read lock")
					}
					clearLockBit(cur.mustHeld, k, lockBitRead)
					if isMust {
						if decReadDepth(cur.mayReadDepth, k) {
							clearLockBit(cur.mayHeld, k, lockBitRead)
						}
						cur.mustRel[k] |= lockBitRead
					} else {
						toClearMay = append(toClearMay, struct {
							k    objKey
							mode lockMode
						}{k, lockBitRead})
					}
					cur.mayRel[k] |= lockBitRead
				case mtxLock:
					if emit && ((isRW && cur.mustHeld[k] != 0) || (!isRW && cur.mustHeld[k]&lockBitWrite != 0)) {
						st.report(def.Pos(), CategoryMutex,
							"deferred Lock called on mutex while lock is already held (self-deadlock)")
						cur.doubleLocked[k] = true
					}
					if isMust {
						cur.mustHeld[k] |= lockBitWrite
					}
					cur.mayHeld[k] |= lockBitWrite
				case mtxRLock:
					if emit && cur.mustHeld[k]&lockBitWrite != 0 {
						st.report(def.Pos(), CategoryMutex,
							"deferred RLock called on sync.RWMutex while write lock is already held (self-deadlock)")
						cur.doubleLocked[k] = true
					}
					if isMust {
						cur.mustHeld[k] |= lockBitRead
					}
					cur.mayHeld[k] |= lockBitRead
				}
				continue
			}
			// Deferred helper call or closure.
			if summ, mc := st.calleeMutexSummary(&def.Call); summ != nil {
				for t, m := range summ.mayRel {
					if k := targetToKey(t, def.Call.Args, mc); k.valid() {
						clearLockBit(cur.mustHeld, k, m)
						cur.mayRel[k] |= m
						if isMust && summ.mustRel[t]&m != 0 {
							clearLockBit(cur.mayHeld, k, m)
							cur.mustRel[k] |= m
						}
					}
				}
			}
		}
		for _, item := range toClearMay {
			clearLockBit(cur.mayHeld, item.k, item.mode)
		}
		cur.mustDefers = nil
		cur.mayDefers = nil
		return

	case *ssa.Call:
		st.stepMutexCall(fn, cur, x, &x.Call, emit)
		return
	}
}

func (st *state) stepMutexCall(fn *ssa.Function, cur *blockLockState, callIns *ssa.Call, call *ssa.CallCommon, emit bool) {
	if op, recv, isRW := mutexMethod(call); op != mtxNone {
		k := resolveKey(recv, nil)
		if !k.valid() {
			return
		}
		switch op {
		case mtxLock:
			if emit {
				if isRW && cur.mustHeld[k] != 0 {
					if cur.mustHeld[k]&lockBitWrite != 0 {
						st.report(callIns.Pos(), CategoryMutex,
							"double Lock on sync.RWMutex while write lock is already held (self-deadlock)")
					} else {
						st.report(callIns.Pos(), CategoryMutex,
							"Lock called on sync.RWMutex while read lock is already held (self-deadlock)")
					}
					cur.doubleLocked[k] = true
				} else if !isRW && cur.mustHeld[k]&lockBitWrite != 0 {
					st.report(callIns.Pos(), CategoryMutex,
						"double Lock on sync.Mutex while already held (self-deadlock)")
					cur.doubleLocked[k] = true
				}
			}
			cur.mustHeld[k] |= lockBitWrite
			cur.mayHeld[k] |= lockBitWrite
			addMultiStoreMayHeld(cur.mayHeld, k, lockBitWrite)
			clearLockBit(cur.mustRel, k, lockBitWrite)
		case mtxRLock:
			if emit && cur.mustHeld[k]&lockBitWrite != 0 {
				st.report(callIns.Pos(), CategoryMutex,
					"RLock called on sync.RWMutex while write lock is already held (self-deadlock)")
				cur.doubleLocked[k] = true
			}
			cur.mustHeld[k] |= lockBitRead
			cur.mayHeld[k] |= lockBitRead
			incReadDepth(cur.mayReadDepth, k)
			addMultiStoreMayHeld(cur.mayHeld, k, lockBitRead)
			clearLockBit(cur.mustRel, k, lockBitRead)
		case mtxTryLock:
			if !tryLockUsedByIf(callIns) {
				cur.mayHeld[k] |= lockBitWrite
			}
		case mtxTryRLock:
			if !tryLockUsedByIf(callIns) {
				cur.mayHeld[k] |= lockBitRead
				incReadDepth(cur.mayReadDepth, k)
			}
		case mtxUnlock:
			if emit && cur.mayHeld[k]&lockBitWrite == 0 && !cur.doubleLocked[k] && !st.isCallerExemptUnlock(fn, k, lockBitWrite) {
				st.report(callIns.Pos(), CategoryMutex,
					"Unlock called on mutex without holding lock")
			}
			clearLockBit(cur.mustHeld, k, lockBitWrite)
			clearLockBit(cur.mayHeld, k, lockBitWrite)
			cur.mustRel[k] |= lockBitWrite
			cur.mayRel[k] |= lockBitWrite
		case mtxRUnlock:
			if emit && cur.mayHeld[k]&lockBitRead == 0 && !cur.doubleLocked[k] && !st.isCallerExemptUnlock(fn, k, lockBitRead) {
				st.report(callIns.Pos(), CategoryMutex,
					"RUnlock called on sync.RWMutex without holding read lock")
			}
			clearLockBit(cur.mustHeld, k, lockBitRead)
			if decReadDepth(cur.mayReadDepth, k) {
				clearLockBit(cur.mayHeld, k, lockBitRead)
			}
			cur.mustRel[k] |= lockBitRead
			cur.mayRel[k] |= lockBitRead
		}
		return
	}

	// In-package or cross-package summarized callee (including closures).
	if summ, mc := st.calleeMutexSummary(call); summ != nil {
		// Releases first.
		for t, m := range summ.mayRel {
			if k := targetToKey(t, call.Args, mc); k.valid() {
				clearLockBit(cur.mustHeld, k, m)
				cur.mayRel[k] |= m
			}
		}
		for t, m := range summ.mustRel {
			if k := targetToKey(t, call.Args, mc); k.valid() {
				clearLockBit(cur.mayHeld, k, m)
				cur.mustRel[k] |= m
			}
		}
		// Acquisitions next.
		for t, m := range summ.mustAcq {
			if k := targetToKey(t, call.Args, mc); k.valid() {
				cur.mustHeld[k] |= m
				cur.mayHeld[k] |= m
				clearLockBit(cur.mustRel, k, m)
			}
		}
		for t, m := range summ.mayAcq {
			if k := targetToKey(t, call.Args, mc); k.valid() {
				cur.mayHeld[k] |= m
			}
		}
		return
	}

	// Unknown / interface / dynamic / external unsummarized call:
	// Conservatively drop affected mutexes from mustHeld (they might be unlocked by the callee),
	// while keeping mayHeld intact so subsequent Unlocks in the caller are not falsely flagged.
	if call.IsInvoke() || call.StaticCallee() == nil {
		// Dynamic or interface call may unlock globals or arguments.
		for k := range cur.mustHeld {
			if _, isGlobal := k.root.(*ssa.Global); isGlobal {
				delete(cur.mustHeld, k)
			}
		}
		if call.IsInvoke() {
			dropArgFromMustHeld(cur.mustHeld, call.Value)
		}
		for _, arg := range call.Args {
			dropArgFromMustHeld(cur.mustHeld, arg)
		}
		return
	}
	// Static external call without summary: drop arguments that alias held locks from mustHeld.
	for _, arg := range call.Args {
		dropArgFromMustHeld(cur.mustHeld, arg)
	}
}

func dropArgFromMustHeld(mustHeld map[objKey]lockMode, arg ssa.Value) {
	ak := resolveKey(arg, nil)
	if !ak.valid() {
		return
	}
	var toDelete []objKey
	for k := range mustHeld {
		if k.root == ak.root && hasFieldPathPrefix(k.path, ak.path) {
			toDelete = append(toDelete, k)
		}
	}
	for _, k := range toDelete {
		delete(mustHeld, k)
	}
}

func clearLockBit(m map[objKey]lockMode, k objKey, bit lockMode) {
	v := m[k] &^ bit
	if v == 0 {
		delete(m, k)
	} else {
		m[k] = v
	}
}

func incReadDepth(m map[objKey]int, k objKey) {
	if m[k] < maxReadLockDepth {
		m[k]++
	}
}

// decReadDepth decrements the read-lock depth for k and returns true if the depth reached 0.
func decReadDepth(m map[objKey]int, k objKey) bool {
	if m[k] > 1 {
		m[k]--
		return false
	}
	delete(m, k)
	return true
}

// addMultiStoreMayHeld propagates a may-held lock on a local pointer Alloc with multiple
// stores (e.g. p := a; p.mu.Lock(); *(&p) = b; a.mu.Unlock()) to the stored pointer targets
// so unlocking via the original alias does not trigger a false-positive unheld-unlock.
func addMultiStoreMayHeld(mayHeld map[objKey]lockMode, k objKey, mode lockMode) {
	alloc, ok := k.root.(*ssa.Alloc)
	if !ok {
		return
	}
	refs := alloc.Referrers()
	if refs == nil {
		return
	}
	for _, r := range *refs {
		if st, ok := r.(*ssa.Store); ok && st.Addr == alloc {
			if _, isPtr := st.Val.Type().Underlying().(*types.Pointer); isPtr {
				if sk := resolveKey(st.Val, nil); sk.valid() {
					mayHeld[objKey{root: sk.root, path: sk.path + k.path}] |= mode
				}
			}
		}
	}
}

// sortedKeys returns objKeys sorted deterministically by root Pos and path.
func sortedObjKeys(keys []objKey) {
	sort.SliceStable(keys, func(i, j int) bool {
		pi, pj := keys[i].root.Pos(), keys[j].root.Pos()
		if pi != pj {
			return pi < pj
		}
		return keys[i].path < keys[j].path
	})
}
