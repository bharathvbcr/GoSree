package forkjoin

import (
	"go/constant"
	"go/token"
	"go/types"

	"golang.org/x/tools/go/ssa"
)

func indexIn(ins ssa.Instruction) int {
	for i, x := range ins.Block().Instrs {
		if x == ins {
			return i
		}
	}
	return -1
}

// dominates reports whether a runs before b on every path to b.
func dominates(a, b ssa.Instruction) bool {
	if a.Block() == b.Block() {
		return indexIn(a) < indexIn(b)
	}
	return a.Block().Dominates(b.Block())
}

func reachableBlockMask(fn *ssa.Function, roots []*ssa.BasicBlock) []bool {
	if fn == nil {
		return nil
	}
	seen := make([]bool, len(fn.Blocks))
	var stackBuf [16]*ssa.BasicBlock
	stack := stackBuf[:0]
	for _, r := range roots {
		if r != nil && r.Index >= 0 && r.Index < len(seen) && !seen[r.Index] {
			seen[r.Index] = true
			stack = append(stack, r)
		}
	}
	for len(stack) > 0 {
		b := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, succ := range b.Succs {
			if succ.Index >= 0 && succ.Index < len(seen) && !seen[succ.Index] {
				seen[succ.Index] = true
				stack = append(stack, succ)
			}
		}
	}
	return seen
}

func blockInMask(seen []bool, b *ssa.BasicBlock) bool {
	return b != nil && b.Index >= 0 && b.Index < len(seen) && seen[b.Index]
}

// reachableAfter returns a predicate reporting whether an instruction can
// execute after s on some path (including later iterations of a loop containing s).
func reachableAfter(s ssa.Instruction) func(ssa.Instruction) bool {
	start := s.Block()
	sIdx := indexIn(s)
	seen := reachableBlockMask(start.Parent(), start.Succs)
	return func(t ssa.Instruction) bool {
		if blockInMask(seen, t.Block()) {
			return true
		}
		return t.Block() == start && indexIn(t) > sIdx
	}
}

// reachableWithoutKill reports whether target can execute after start along
// some CFG path that does not execute kill first.
func reachableWithoutKill(start, target, kill ssa.Instruction) bool {
	sb := start.Block()
	sIdx := indexIn(start)
	for i := sIdx + 1; i < len(sb.Instrs); i++ {
		ins := sb.Instrs[i]
		if ins == kill {
			return false
		}
		if ins == target {
			return true
		}
	}
	fn := sb.Parent()
	var visited []bool
	if fn != nil {
		visited = make([]bool, len(fn.Blocks))
	}
	var stackBuf [16]*ssa.BasicBlock
	stack := stackBuf[:0]
	for _, succ := range sb.Succs {
		if succ.Index >= 0 && succ.Index < len(visited) && !visited[succ.Index] {
			visited[succ.Index] = true
			stack = append(stack, succ)
		}
	}
	for len(stack) > 0 {
		b := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		killed := false
		for _, ins := range b.Instrs {
			if ins == kill {
				killed = true
				break
			}
			if ins == target {
				return true
			}
		}
		if killed {
			continue
		}
		for _, succ := range b.Succs {
			if succ.Index >= 0 && succ.Index < len(visited) && !visited[succ.Index] {
				visited[succ.Index] = true
				stack = append(stack, succ)
			}
		}
	}
	return false
}

func usesValue(ins ssa.Instruction, w ssa.Value) bool {
	var buf [8]*ssa.Value
	for _, op := range ins.Operands(buf[:0]) {
		if op != nil && *op == w {
			return true
		}
	}
	return false
}

// syncNames are calls after which another goroutine's earlier writes are visible.
var syncNames = map[string]bool{
	"(*sync.WaitGroup).Wait": true,
	"(*sync.Mutex).Lock":     true,
	"(*sync.RWMutex).Lock":   true,
	"(*sync.RWMutex).RLock":  true,
	"(*sync.Cond).Wait":      true,
}

func isSync(ins ssa.Instruction) bool {
	switch ins := ins.(type) {
	case *ssa.UnOp:
		return ins.Op == token.ARROW
	case *ssa.Select:
		return true
	case *ssa.Call:
		if fn := ins.Common().StaticCallee(); fn != nil {
			if obj, ok := fn.Object().(*types.Func); ok {
				return syncNames[obj.FullName()]
			}
		}
	}
	return false
}

type useSite struct {
	at     ssa.Instruction
	pos    token.Pos
	synced bool
}

// useAfter finds a use of w that can execute after s without w being redefined
// first or passing through a verified join point. It prefers a path with no
// synchronization between s and the use; if every use is preceded by an
// unverified synchronization point, the returned useSite has synced set.
func useAfter(s ssa.Instruction, w ssa.Value, joins map[ssa.Instruction]bool) (useSite, bool) {
	def, _ := w.(ssa.Instruction)
	fn := s.Parent()
	startBlock := s.Block()
	if def != nil && def.Block() != nil && fn != nil && startBlock != fn.Recover {
		if def != s && !dominates(def, s) {
			return useSite{}, false
		}
	}

	var found *useSite
	var visited []uint8
	if fn != nil {
		visited = make([]uint8, len(fn.Blocks))
	}
	markVisited := func(b *ssa.BasicBlock, synced bool) bool {
		bit := uint8(1)
		if synced {
			bit = 2
		}
		if b.Index >= 0 && b.Index < len(visited) {
			if visited[b.Index]&bit != 0 {
				return false
			}
			visited[b.Index] |= bit
			return true
		}
		return false
	}

	type item struct {
		b      *ssa.BasicBlock
		from   int
		synced bool
	}
	queue := []item{{b: startBlock, from: indexIn(s) + 1, synced: false}}

	for len(queue) > 0 {
		it := queue[0]
		queue = queue[1:]
		synced := it.synced
		killed := false

		for i := it.from; i < len(it.b.Instrs); i++ {
			ins := it.b.Instrs[i]
			if ins == def {
				killed = true
				break
			}
			if _, isPhi := ins.(*ssa.Phi); !isPhi {
				if _, dbg := ins.(*ssa.DebugRef); !dbg && usesValue(ins, w) {
					u := useSite{at: ins, pos: posOf(ins, s), synced: synced}
					if !synced {
						return u, true
					}
					if found == nil {
						found = &u
					}
					killed = true
					break
				}
			}
			if joins[ins] {
				if _, isIf := ins.(*ssa.If); !isIf {
					killed = true
					break
				}
			}
			if isSync(ins) {
				synced = true
			}
		}
		if killed {
			continue
		}
		last := it.b.Instrs[len(it.b.Instrs)-1]
		for si, succ := range it.b.Succs {
			if iff, ok := last.(*ssa.If); ok && joins[iff] {
				_, negated := unwrapBoolCond(iff.Cond)
				if (si == 0) != negated {
					continue
				}
			}
			for pi, pred := range succ.Preds {
				if pred != it.b {
					continue
				}
				for _, ins := range succ.Instrs {
					phi, ok := ins.(*ssa.Phi)
					if !ok {
						break
					}
					if phi.Edges[pi] == w {
						u := useSite{at: phi, pos: posOf(last, s), synced: synced}
						if !synced {
							return u, true
						}
						if found == nil {
							found = &u
						}
					}
				}
			}
			if markVisited(succ, synced) {
				queue = append(queue, item{b: succ, from: 0, synced: synced})
			}
		}
	}
	if found != nil {
		return *found, true
	}
	return useSite{}, false
}

func posOf(ins ssa.Instruction, fallback ssa.Instruction) token.Pos {
	if p := ins.Pos(); p.IsValid() {
		return p
	}
	if b := ins.Block(); b != nil {
		idx := indexIn(ins)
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

// unwrapBoolCond strips boolean negations, single-store local loads, and == / !=
// bool constant comparisons from a branch condition.
func unwrapBoolCond(cond ssa.Value) (ssa.Value, bool) {
	negated := false
	for {
		switch x := cond.(type) {
		case *ssa.UnOp:
			if x.Op == token.NOT {
				negated = !negated
				cond = x.X
				continue
			}
			if x.Op == token.MUL {
				if sv := uncapturedSingleStore(x); sv != nil {
					cond = sv
					continue
				}
			}
		case *ssa.BinOp:
			if x.Op == token.EQL || x.Op == token.NEQ {
				if c, ok := x.Y.(*ssa.Const); ok && c.Value != nil && c.Type().Underlying() == types.Typ[types.Bool] {
					val := constant.BoolVal(c.Value)
					if (x.Op == token.EQL && !val) || (x.Op == token.NEQ && val) {
						negated = !negated
					}
					cond = x.X
					continue
				}
				if c, ok := x.X.(*ssa.Const); ok && c.Value != nil && c.Type().Underlying() == types.Typ[types.Bool] {
					val := constant.BoolVal(c.Value)
					if (x.Op == token.EQL && !val) || (x.Op == token.NEQ && val) {
						negated = !negated
					}
					cond = x.Y
					continue
				}
			}
		}
		break
	}
	return cond, negated
}

func uncapturedSingleStore(load *ssa.UnOp) ssa.Value {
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

// finalCells returns the captured variable cells (heap Allocs, and Phis
// selecting exclusively among such heap Allocs) that hold a shareable value and
// are never written on the same cell instance after a closure captures them.
func finalCells(cls *shareableClassifier, fn *ssa.Function) map[ssa.Value]bool {
	out := map[ssa.Value]bool{}
	cand := map[ssa.Value]bool{}
	var phis []*ssa.Phi
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			switch x := ins.(type) {
			case *ssa.Alloc:
				if !x.Heap {
					continue
				}
				if ptr, ok := x.Type().Underlying().(*types.Pointer); ok && cls.shareable(ptr.Elem()) {
					cand[x] = true
				}
			case *ssa.Phi:
				if ptr, ok := x.Type().Underlying().(*types.Pointer); ok && len(x.Edges) > 0 && cls.shareable(ptr.Elem()) {
					cand[x] = true
					phis = append(phis, x)
				}
			}
		}
	}
	if len(cand) == 0 {
		return out
	}
	for changed := true; changed; {
		changed = false
		for _, phi := range phis {
			if !cand[phi] {
				continue
			}
			for _, e := range phi.Edges {
				if !cand[e] {
					delete(cand, phi)
					changed = true
					break
				}
			}
		}
	}

	adj := map[ssa.Value][]ssa.Value{}
	var members []ssa.Value
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			v, ok := ins.(ssa.Value)
			if !ok || !cand[v] {
				continue
			}
			members = append(members, v)
			if phi, isPhi := v.(*ssa.Phi); isPhi {
				for _, e := range phi.Edges {
					adj[phi] = append(adj[phi], e)
					adj[e] = append(adj[e], phi)
				}
			}
		}
	}

	seen := map[ssa.Value]bool{}
	for _, root := range members {
		if seen[root] {
			continue
		}
		comp := []ssa.Value{root}
		inComp := map[ssa.Value]bool{root: true}
		seen[root] = true
		for head := 0; head < len(comp); head++ {
			cur := comp[head]
			for _, nb := range adj[cur] {
				if !seen[nb] {
					seen[nb] = true
					inComp[nb] = true
					comp = append(comp, nb)
				}
			}
		}
		if cellGroupIsFinal(comp, inComp) {
			for _, v := range comp {
				out[v] = true
			}
		}
	}
	return out
}

func cellGroupIsFinal(comp []ssa.Value, inComp map[ssa.Value]bool) bool {
	var captures []*ssa.MakeClosure
	var stores []*ssa.Store
	for _, v := range comp {
		refs := v.Referrers()
		if refs == nil {
			return false
		}
		for _, r := range *refs {
			switch r := r.(type) {
			case *ssa.MakeClosure:
				captures = append(captures, r)
				for j, bnd := range r.Bindings {
					if bnd == v && freeVarWritten(r.Fn.(*ssa.Function).FreeVars[j]) {
						return false
					}
				}
			case *ssa.Store:
				if r.Addr != v {
					return false
				}
				stores = append(stores, r)
			case *ssa.UnOp:
				if r.Op != token.MUL {
					return false
				}
			case *ssa.Phi:
				if !inComp[r] {
					return false
				}
			case *ssa.DebugRef:
			default:
				return false
			}
		}
	}
	if len(captures) == 0 {
		return false
	}
	for _, mc := range captures {
		var after func(ssa.Instruction) bool
		for _, s := range stores {
			if alloc, isAlloc := s.Addr.(*ssa.Alloc); isAlloc {
				if reachableWithoutKill(mc, s, alloc) {
					return false
				}
			} else {
				if after == nil {
					after = reachableAfter(mc)
				}
				if after(s) {
					return false
				}
			}
		}
	}
	return true
}

func freeVarWritten(fv *ssa.FreeVar) bool {
	if fv.Referrers() == nil {
		return false
	}
	for _, r := range *fv.Referrers() {
		switch r := r.(type) {
		case *ssa.UnOp:
			if r.Op != token.MUL {
				return true
			}
		case *ssa.MakeClosure:
			for j, bnd := range r.Bindings {
				if bnd == fv && freeVarWritten(r.Fn.(*ssa.Function).FreeVars[j]) {
					return true
				}
			}
		case *ssa.DebugRef:
		default:
			return true
		}
	}
	return false
}

// heldMutexes returns instructions in fn where a sync.Mutex or sync.RWMutex
// lock (Lock or RLock) is definitely held.
func heldMutexes(fn *ssa.Function) map[ssa.Instruction]bool {
	if fn == nil || len(fn.Blocks) == 0 {
		return nil
	}
	hasLock := false
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			if isAnyLockAcquire(ins) {
				hasLock = true
				break
			}
		}
		if hasLock {
			break
		}
	}
	if !hasLock {
		return nil
	}

	n := len(fn.Blocks)
	in := make([]bool, n)
	out := make([]bool, n)
	visited := make([]bool, n)
	visited[0] = true

	changed := true
	for changed {
		changed = false
		for _, b := range fn.Blocks {
			idx := b.Index
			if idx > 0 {
				if len(b.Preds) == 0 {
					continue
				}
				allPreds := true
				anyVisited := false
				for _, pred := range b.Preds {
					if !visited[pred.Index] {
						continue
					}
					anyVisited = true
					if !out[pred.Index] {
						allPreds = false
						break
					}
				}
				if !anyVisited {
					continue
				}
				if !visited[idx] || in[idx] != allPreds {
					in[idx] = allPreds
					visited[idx] = true
					changed = true
				}
			}
			cur := in[idx]
			for _, ins := range b.Instrs {
				if isAnyLockAcquire(ins) {
					cur = true
				} else if isAnyLockRelease(ins) {
					cur = false
				}
			}
			if out[idx] != cur {
				out[idx] = cur
				changed = true
			}
		}
	}

	held := make(map[ssa.Instruction]bool)
	for _, b := range fn.Blocks {
		if !visited[b.Index] {
			continue
		}
		cur := in[b.Index]
		for _, ins := range b.Instrs {
			if cur {
				held[ins] = true
			}
			if isAnyLockAcquire(ins) {
				cur = true
			} else if isAnyLockRelease(ins) {
				cur = false
			}
		}
	}
	return held
}

func funcUsesMutex(fn *ssa.Function) bool {
	if fn == nil {
		return false
	}
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			if isAnyLockAcquire(ins) {
				return true
			}
		}
	}
	return false
}

func funcUsesAtomic(fn *ssa.Function) bool {
	if fn == nil {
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
			if obj, ok := callee.Object().(*types.Func); ok && obj.Pkg() != nil && obj.Pkg().Path() == "sync/atomic" {
				return true
			}
		}
	}
	return false
}

// selectRecvIfs returns the *ssa.If instructions that branch on sel selecting
// case index stateIdx (i.e. `Extract(sel, 0) == stateIdx`). On the true branch
// of each returned *ssa.If, the receive on sel.States[stateIdx].Chan succeeded.
func selectRecvIfs(sel *ssa.Select, stateIdx int) []*ssa.If {
	if sel.Referrers() == nil {
		return nil
	}
	var out []*ssa.If
	for _, ref := range *sel.Referrers() {
		ext, ok := ref.(*ssa.Extract)
		if !ok || ext.Tuple != sel || ext.Index != 0 || ext.Referrers() == nil {
			continue
		}
		for _, eref := range *ext.Referrers() {
			bin, ok := eref.(*ssa.BinOp)
			if !ok || bin.Op != token.EQL || bin.Referrers() == nil {
				continue
			}
			matched := false
			if c, ok := bin.Y.(*ssa.Const); ok && c.Value != nil && c.Int64() == int64(stateIdx) && bin.X == ext {
				matched = true
			} else if c, ok := bin.X.(*ssa.Const); ok && c.Value != nil && c.Int64() == int64(stateIdx) && bin.Y == ext {
				matched = true
			}
			if !matched {
				continue
			}
			for _, bref := range *bin.Referrers() {
				if iff, ok := bref.(*ssa.If); ok && iff.Cond == bin {
					out = append(out, iff)
				}
			}
		}
	}
	return out
}

func isAnyLockAcquire(ins ssa.Instruction) bool {
	c, ok := ins.(*ssa.Call)
	if !ok || c.Call.IsInvoke() {
		return false
	}
	callee := c.Call.StaticCallee()
	if callee == nil {
		return false
	}
	obj, ok := callee.Object().(*types.Func)
	if !ok {
		return false
	}
	switch obj.FullName() {
	case "(*sync.Mutex).Lock", "(*sync.RWMutex).Lock", "(*sync.RWMutex).RLock",
		"(*sync.Mutex).TryLock", "(*sync.RWMutex).TryLock", "(*sync.RWMutex).TryRLock":
		return true
	}
	return false
}

func isAnyLockRelease(ins ssa.Instruction) bool {
	c, ok := ins.(*ssa.Call)
	if !ok || c.Call.IsInvoke() {
		return false
	}
	callee := c.Call.StaticCallee()
	if callee == nil {
		return false
	}
	obj, ok := callee.Object().(*types.Func)
	if !ok {
		return false
	}
	switch obj.FullName() {
	case "(*sync.Mutex).Unlock", "(*sync.RWMutex).Unlock", "(*sync.RWMutex).RUnlock":
		return true
	}
	return false
}
