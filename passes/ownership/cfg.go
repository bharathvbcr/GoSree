package ownership

import (
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// cfgReach stores precomputed per-block CFG reachability bitsets for one function.
// Row i (rows[i*words : (i+1)*words]) has bit j set iff block j is reachable from block i
// along one or more CFG edges (i.e. starting from block i's successors).
type cfgReach struct {
	nBlocks int
	words   int
	rows    []uint64
}

func buildCFGReach(fn *ssa.Function) *cfgReach {
	if fn == nil || len(fn.Blocks) == 0 {
		return nil
	}
	n := len(fn.Blocks)
	words := (n + 63) / 64
	rows := make([]uint64, n*words)

	// Compute post-order (reverse of reverse post-order) covering all blocks, including any
	// unreachable or recover blocks.
	postOrder := make([]*ssa.BasicBlock, 0, n)
	visited := make([]bool, n)
	type frame struct {
		b    *ssa.BasicBlock
		next int
	}
	stack := make([]frame, 0, min(n, 64))
	visit := func(root *ssa.BasicBlock) {
		if root == nil || root.Index < 0 || root.Index >= n || visited[root.Index] {
			return
		}
		visited[root.Index] = true
		stack = append(stack, frame{b: root, next: 0})
		for len(stack) > 0 {
			top := &stack[len(stack)-1]
			if top.next < len(top.b.Succs) {
				succ := top.b.Succs[top.next]
				top.next++
				if succ != nil && succ.Index >= 0 && succ.Index < n && !visited[succ.Index] {
					visited[succ.Index] = true
					stack = append(stack, frame{b: succ, next: 0})
				}
				continue
			}
			postOrder = append(postOrder, top.b)
			stack = stack[:len(stack)-1]
		}
	}
	visit(fn.Blocks[0])
	for _, b := range fn.Blocks {
		visit(b)
	}

	// Backward fixpoint in post-order: converges in 1 pass on DAGs and in at most
	// (loop nesting depth + 1) passes on cyclic CFGs.
	for changed := true; changed; {
		changed = false
		for _, b := range postOrder {
			bi := b.Index
			if bi < 0 || bi >= n || len(b.Succs) == 0 {
				continue
			}
			bOff := bi * words
			for _, succ := range b.Succs {
				if succ == nil || succ.Index < 0 || succ.Index >= n {
					continue
				}
				si := succ.Index
				wIdx := bOff + si/64
				bit := uint64(1) << uint(si%64)
				if rows[wIdx]&bit == 0 {
					rows[wIdx] |= bit
					changed = true
				}
				sOff := si * words
				for w := range words {
					old := rows[bOff+w]
					nw := old | rows[sOff+w]
					if nw != old {
						rows[bOff+w] = nw
						changed = true
					}
				}
			}
		}
	}
	return &cfgReach{nBlocks: n, words: words, rows: rows}
}

func (r *cfgReach) reaches(from, to *ssa.BasicBlock) bool {
	if r == nil || from == nil || to == nil {
		return false
	}
	fi, ti := from.Index, to.Index
	if fi < 0 || fi >= r.nBlocks || ti < 0 || ti >= r.nBlocks {
		return false
	}
	return (r.rows[fi*r.words+ti/64] & (uint64(1) << uint(ti%64))) != 0
}

// transferReach answers O(1) reachability queries after a transfer using precomputed CFG bitsets.
type transferReach struct {
	cfg       *cfgReach
	start     *ssa.BasicBlock
	caseBlock *ssa.BasicBlock
	sIdx      int
	g         *graph
}

func reachForTransfer(g *graph, t transfer) transferReach {
	if t.caseBlock != nil {
		var cfg *cfgReach
		if g != nil && g.fn == t.caseBlock.Parent() {
			cfg = g.ensureReach()
		} else {
			cfg = buildCFGReach(t.caseBlock.Parent())
		}
		return transferReach{cfg: cfg, caseBlock: t.caseBlock, g: g}
	}
	start := t.instr.Block()
	var cfg *cfgReach
	if g != nil && g.fn == start.Parent() {
		cfg = g.ensureReach()
	} else {
		cfg = buildCFGReach(start.Parent())
	}
	return transferReach{cfg: cfg, start: start, sIdx: g.idxOf(t.instr), g: g}
}

func (tr transferReach) blockReachable(b *ssa.BasicBlock) bool {
	if b == nil {
		return false
	}
	if tr.caseBlock != nil {
		return b == tr.caseBlock || tr.cfg.reaches(tr.caseBlock, b)
	}
	return tr.cfg.reaches(tr.start, b)
}

func (tr transferReach) after(target ssa.Instruction) bool {
	if target == nil {
		return false
	}
	if tr.caseBlock != nil {
		return tr.blockReachable(target.Block())
	}
	if tr.blockReachable(target.Block()) {
		return true
	}
	return target.Block() == tr.start && tr.g.idxOf(target) > tr.sIdx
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

// reachableAfter returns a predicate reporting whether an instruction can execute after s on some
// path (including later iterations of a loop that contains s).
func reachableAfter(s ssa.Instruction) func(ssa.Instruction) bool {
	start := s.Block()
	sIdx := ssautil.IndexIn(s)
	seen := reachableBlockMask(start.Parent(), start.Succs)
	return func(t ssa.Instruction) bool {
		if blockInMask(seen, t.Block()) {
			return true
		}
		return t.Block() == start && ssautil.IndexIn(t) > sIdx
	}
}

func usesValueWithBuf(ins ssa.Instruction, w ssa.Value, buf []*ssa.Value) bool {
	for _, op := range ins.Operands(buf[:0]) {
		if op != nil && *op == w {
			return true
		}
	}
	return false
}

func usesValue(ins ssa.Instruction, w ssa.Value) bool {
	var buf [8]*ssa.Value
	return usesValueWithBuf(ins, w, buf[:0])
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

type use struct {
	at     ssa.Instruction
	pos    token.Pos
	synced bool
}

type useAfterItem struct {
	b      *ssa.BasicBlock
	from   int
	synced bool
}

// useAfterScratch is a reusable generation-stamped worklist (modeled on cmd/compile's walkgen)
// that eliminates per-walk visited-slice and BFS-queue allocations in useAfterForGraph.
type useAfterScratch struct {
	gen   [][2]uint32
	cur   uint32
	queue []useAfterItem
	opBuf []*ssa.Value
}

func (sc *useAfterScratch) reset(nBlocks int) {
	if len(sc.gen) < nBlocks {
		sc.gen = make([][2]uint32, nBlocks)
		sc.cur = 0
	}
	sc.cur++
	if sc.cur == 0 {
		clear(sc.gen)
		sc.cur = 1
	}
	sc.queue = sc.queue[:0]
	if sc.opBuf == nil {
		sc.opBuf = make([]*ssa.Value, 0, 16)
	}
}

func (sc *useAfterScratch) markVisited(b *ssa.BasicBlock, synced bool, fallback *map[*ssa.BasicBlock]uint8) bool {
	slot := 0
	if synced {
		slot = 1
	}
	if b.Index >= 0 && b.Index < len(sc.gen) {
		if sc.gen[b.Index][slot] == sc.cur {
			return false
		}
		sc.gen[b.Index][slot] = sc.cur
		return true
	}
	bit := uint8(1)
	if synced {
		bit = 2
	}
	if *fallback == nil {
		*fallback = map[*ssa.BasicBlock]uint8{}
	}
	if (*fallback)[b]&bit != 0 {
		return false
	}
	(*fallback)[b] |= bit
	return true
}

// useAfter finds a use of w that can execute after s without w being redefined first. It prefers a
// path with no synchronisation (channel receive, select, WaitGroup.Wait, Lock) between s and the use;
// if every such use is preceded by synchronisation, the returned use has synced set. A join (see
// forkjoin.go) hands the moved memory back, so paths stop there like at a redefinition.
func useAfter(s ssa.Instruction, cb *ssa.BasicBlock, w ssa.Value, joins joinSet) (use, bool) {
	return useAfterForGraph(nil, s, cb, w, joins, nil, nil, nil, nil)
}

// tier1MayHaveUseAfter is the fast location-insensitive Tier 1 filter for checkUseAfter.
// It uses SSA dominance, w.Referrers(), and precomputed CFG reachability bitsets to rule out
// values that cannot possibly have a post-transfer use (including phi-node incoming edges).
// It is strictly conservative: returning false guarantees no post-transfer use exists; returning
// true delegates to Tier 2 (useAfterForGraph) for exact location-sensitive verification.
func tier1MayHaveUseAfter(g *graph, s ssa.Instruction, cb *ssa.BasicBlock, w ssa.Value, reach transferReach) bool {
	def, _ := w.(ssa.Instruction)
	fn := s.Parent()
	startBlock := s.Block()
	if cb != nil {
		startBlock = cb
	}
	// By SSA dominance, every use of an instruction w is dominated by def; if def has not yet
	// executed on all paths reaching the search start, any forward path to a use must hit def first.
	if def != nil && def.Block() != nil && fn != nil && startBlock != fn.Recover {
		if cb != nil {
			if def.Block() == cb || !def.Block().Dominates(cb) {
				return false
			}
		} else if def != s && !g.dominates(def, s) {
			return false
		}
	}
	refs := w.Referrers()
	if refs == nil {
		return true
	}
	if len(*refs) == 0 {
		return false
	}
	sBlock := s.Block()
	sIdx := reach.sIdx
	for _, ref := range *refs {
		if _, dbg := ref.(*ssa.DebugRef); dbg {
			continue
		}
		if phi, ok := ref.(*ssa.Phi); ok {
			preds := phi.Block().Preds
			for pi, edge := range phi.Edges {
				if edge != w || pi >= len(preds) {
					continue
				}
				pred := preds[pi]
				if cb != nil {
					if reach.blockReachable(pred) {
						return true
					}
				} else if pred == sBlock || reach.blockReachable(pred) {
					return true
				}
			}
			continue
		}
		rb := ref.Block()
		if cb != nil {
			if reach.blockReachable(rb) {
				return true
			}
		} else if reach.blockReachable(rb) || (rb == sBlock && g.idxOf(ref) > sIdx) {
			return true
		}
	}
	return false
}

func useAfterForGraph(g *graph, s ssa.Instruction, cb *ssa.BasicBlock, w ssa.Value, joins joinSet, reach *transferReach, sc *useAfterScratch, skipUse func(ssa.Instruction, ssa.Value) bool, ignoreUse func(ssa.Instruction) bool) (use, bool) {
	def, _ := w.(ssa.Instruction)
	fn := s.Parent()
	startBlock := s.Block()
	if cb != nil {
		startBlock = cb
	}
	if reach != nil {
		if !tier1MayHaveUseAfter(g, s, cb, w, *reach) {
			return use{}, false
		}
	} else {
		// By SSA dominance, every use of an instruction w is dominated by def; if def has not yet
		// executed on all paths reaching the search start, any forward path to a use must hit def first.
		if def != nil && def.Block() != nil && fn != nil && startBlock != fn.Recover {
			if cb != nil {
				if def.Block() == cb || !def.Block().Dominates(cb) {
					return use{}, false
				}
			} else if def != s && !g.dominates(def, s) {
				return use{}, false
			}
		}
	}

	if sc == nil {
		sc = &useAfterScratch{}
	}
	nBlocks := 0
	if fn != nil {
		nBlocks = len(fn.Blocks)
	}
	sc.reset(nBlocks)

	var found *use
	var visitedFallback map[*ssa.BasicBlock]uint8

	if cb != nil {
		sc.queue = append(sc.queue, useAfterItem{cb, 0, false})
	} else {
		sc.queue = append(sc.queue, useAfterItem{s.Block(), g.idxOf(s) + 1, false})
	}
	for head := 0; head < len(sc.queue); head++ {
		it := sc.queue[head]
		synced := it.synced
		killed := false
		for i := it.from; i < len(it.b.Instrs); i++ {
			ins := it.b.Instrs[i]
			if ins == def {
				killed = true
				break
			}
			if joins.instrs[ins] {
				if _, isIf := ins.(*ssa.If); !isIf {
					killed = true
					break
				}
			}
			if _, isPhi := ins.(*ssa.Phi); !isPhi {
				if _, dbg := ins.(*ssa.DebugRef); !dbg && !joins.skipInstrs[ins] && (joins.afterBarrier == nil || joins.afterBarrier(ins)) && usesValueWithBuf(ins, w, sc.opBuf) {
					if skipUse != nil && skipUse(ins, w) {
						continue
					}
					if ignoreUse != nil && ignoreUse(ins) {
						goto afterUseCheck
					}
					pos := posOfWithGraph(g, ins, s)
					if mc, ok := ins.(*ssa.MakeClosure); ok && !mc.Pos().IsValid() {
						if p := closureFreeVarUsePos(mc, w, nil); p.IsValid() {
							pos = p
						}
					}
					u := use{at: ins, pos: pos, synced: synced}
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
		afterUseCheck:
			if isSync(ins) {
				synced = true
			}
		}
		if killed {
			continue
		}
		for si, succ := range it.b.Succs {
			if iff, ok := lastInstr(it.b).(*ssa.If); ok && joins.instrs[iff] {
				_, negated := unwrapBoolCond(iff.Cond)
				if (si == 0) != negated {
					continue
				}
			}
			if joins.edges[cfgEdge{from: it.b, to: succ}] {
				continue
			}
			// A phi in the successor reads w on the edge from this block.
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
						u := use{at: phi, pos: posOfWithGraph(g, lastInstr(it.b), s), synced: synced}
						if !synced {
							return u, true
						}
						if found == nil {
							found = &u
						}
					}
				}
			}
			if sc.markVisited(succ, synced, &visitedFallback) {
				sc.queue = append(sc.queue, useAfterItem{succ, 0, synced})
			}
		}
	}
	if found != nil {
		return *found, true
	}
	return use{}, false
}

func lastInstr(b *ssa.BasicBlock) ssa.Instruction { return b.Instrs[len(b.Instrs)-1] }

func posOfWithGraph(g *graph, ins ssa.Instruction, fallback ssa.Instruction) token.Pos {
	if p := ins.Pos(); p.IsValid() {
		return p
	}
	if b := ins.Block(); b != nil {
		for _, x := range b.Instrs[g.idxOf(ins)+1:] {
			if p := x.Pos(); p.IsValid() {
				return p
			}
		}
	}
	return fallback.Pos()
}

// posOf finds a source position for ins: its own, else the next positioned instruction in its block,
// else fallback's.
func posOf(ins ssa.Instruction, fallback ssa.Instruction) token.Pos {
	return posOfWithGraph(nil, ins, fallback)
}

// closureFreeVarUsePos resolves the source position of a post-transfer use that landed on a NoPos
// synthetic MakeClosure (such as a Go 1.23 range-over-func yield closure) to the first positioned
// instruction in the closure body that uses the captured FreeVar corresponding to w.
func closureFreeVarUsePos(mc *ssa.MakeClosure, w ssa.Value, seen map[*ssa.Function]bool) token.Pos {
	fn, ok := mc.Fn.(*ssa.Function)
	if !ok || fn == nil || fn.Synthetic == "" {
		return token.NoPos
	}
	if seen[fn] {
		return token.NoPos
	}
	if seen == nil {
		seen = map[*ssa.Function]bool{fn: true}
	} else {
		seen[fn] = true
	}
	var fvs []*ssa.FreeVar
	for j, b := range mc.Bindings {
		if b == w && j < len(fn.FreeVars) {
			fvs = append(fvs, fn.FreeVars[j])
		}
	}
	if len(fvs) == 0 {
		return token.NoPos
	}
	var opBuf [8]*ssa.Value
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			if _, dbg := ins.(*ssa.DebugRef); dbg {
				continue
			}
			for _, fv := range fvs {
				if !usesValueWithBuf(ins, fv, opBuf[:0]) {
					continue
				}
				if p := ins.Pos(); p.IsValid() {
					return p
				}
				if innerMC, ok := ins.(*ssa.MakeClosure); ok {
					if p := closureFreeVarUsePos(innerMC, fv, seen); p.IsValid() {
						return p
					}
				}
				if p := posOf(ins, ins); p.IsValid() {
					return p
				}
			}
		}
	}
	return token.NoPos
}

// reachableWithoutKill reports whether target can execute after start along some CFG path that
// does not execute kill first. When kill is a heap *ssa.Alloc, executing kill allocates a fresh
// cell, so subsequent stores to kill do not mutate the earlier cell instance.
func reachableWithoutKill(start, target, kill ssa.Instruction) bool {
	sb := start.Block()
	sIdx := ssautil.IndexIn(start)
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

// isStructOrStructPtr reports whether elem is a struct or pointer to a struct.
func isStructOrStructPtr(elem types.Type) bool {
	switch u := elem.Underlying().(type) {
	case *types.Struct:
		return true
	case *types.Pointer:
		_, isStruct := u.Elem().Underlying().(*types.Struct)
		return isStruct
	}
	return false
}

// finalCells returns the captured variable cells (heap Allocs, and Phis selecting exclusively
// among such heap Allocs, such as Go 1.22+ 3-clause per-iteration loop cells) that hold a
// proven-shareable value (either statically shareable by type or populated exclusively by
// proven-shareable values such as stdlib context/net.Listen constructor results or //gosree:imm
// concrete implementations), a captureless function value, or a struct/pointer-to-struct whose
// post-capture accesses are provably read-only or field-disjoint, and are never written on the
// same cell instance after a closure captures them.
func finalCells(st *state, fn *ssa.Function) map[ssa.Value]bool {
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
				if _, ok := x.Type().Underlying().(*types.Pointer); ok {
					cand[x] = true
				}
			case *ssa.Phi:
				if _, ok := x.Type().Underlying().(*types.Pointer); ok && len(x.Edges) > 0 {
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
		if cellGroupIsFinal(st, comp, inComp) {
			for _, v := range comp {
				out[v] = true
			}
		}
	}
	return out
}

func isCapturelessFuncValue(v ssa.Value) bool {
	switch x := v.(type) {
	case *ssa.Function:
		return true
	case *ssa.MakeClosure:
		return len(x.Bindings) == 0
	case *ssa.ChangeType:
		return isCapturelessFuncValue(x.X)
	}
	return false
}

func cellGroupIsFinal(st *state, comp []ssa.Value, inComp map[ssa.Value]bool) bool {
	ptr, ok := comp[0].Type().Underlying().(*types.Pointer)
	if !ok {
		return false
	}
	if simpleCellGroupIsFinal(st, comp, inComp) {
		return true
	}
	elem := ptr.Elem()
	if _, isSig := elem.Underlying().(*types.Signature); isSig {
		return signatureCellGroupIsFinal(comp, inComp)
	}
	if isStructOrStructPtr(elem) {
		return structCellGroupIsFinal(st, comp, inComp)
	}
	return false
}

func signatureCellGroupIsFinal(comp []ssa.Value, inComp map[ssa.Value]bool) bool {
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
				if r.Addr != v || !isCapturelessFuncValue(r.Val) {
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
	if len(captures) == 0 || len(stores) == 0 {
		return false
	}
	return storesNotReachableAfterCaptures(captures, stores)
}

func simpleCellGroupIsFinal(st *state, comp []ssa.Value, inComp map[ssa.Value]bool) bool {
	var captures []*ssa.MakeClosure
	var stores []*ssa.Store
	allTypeShareable := true
	for _, v := range comp {
		if ptr, ok := v.Type().Underlying().(*types.Pointer); !ok || !st.cls.Shareable(ptr.Elem()) {
			allTypeShareable = false
		}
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
				// The variable's address goes somewhere that may write through it.
				return false
			}
		}
	}
	if len(captures) == 0 {
		return false
	}
	if !allTypeShareable {
		for _, s := range stores {
			if isProvenShareable(st, s.Val) {
				continue
			}
			// A non-shareable store (such as a parameter copied into its heap cell at entry)
			// does not taint the cell if a proven-shareable store overwrites the same cell on
			// every path to every capture.
			overwritten := true
			for _, mc := range captures {
				if storeReachesCapture(st, s, mc, inComp) {
					overwritten = false
					break
				}
			}
			if !overwritten {
				return false
			}
		}
	}
	return storesNotReachableAfterCaptures(captures, stores)
}

func storesNotReachableAfterCaptures(captures []*ssa.MakeClosure, stores []*ssa.Store) bool {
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

func structCellGroupIsFinal(st *state, comp []ssa.Value, inComp map[ssa.Value]bool) bool {
	ptr, ok := comp[0].Type().Underlying().(*types.Pointer)
	if !ok {
		return false
	}
	elem := ptr.Elem()
	u, ok := collectParentCellUses(st.cls, comp, inComp)
	if !ok || len(u.captures) == 0 {
		return false
	}

	// Verify exclusivity of any non-Shareable field values or pointer-to-struct pointees so
	// aliased pointers/slices across fields or loop iterations never enter finalCells.
	pointeeAllocs := map[int]*ssa.Alloc{}
	var rootPointeeAlloc *ssa.Alloc
	switch et := elem.Underlying().(type) {
	case *types.Pointer:
		// Cell holds a *Struct pointer (e.g., p := &Point{x: i} in a loop).
		if len(u.wholeStores) == 0 {
			return false
		}
		for _, ws := range u.wholeStores {
			pa, ok := exclusiveFreshFieldValue(ws.Val, ws, u.captures[0].mc)
			if !ok || pa == nil {
				return false
			}
			rootPointeeAlloc = pa
		}
	case *types.Struct:
		if !st.cls.Shareable(elem) {
			for _, ws := range u.wholeStores {
				if !exclusiveFreshStructStore(st.cls, ws, et, u.captures[0].mc, pointeeAllocs) {
					return false
				}
			}
			for fIdx := 0; fIdx < et.NumFields(); fIdx++ {
				if st.cls.Shareable(et.Field(fIdx).Type()) {
					continue
				}
				// Find all field-header stores to this non-Shareable field and verify each stores
				// an exclusive fresh value.
				for _, acc := range u.accesses {
					if !acc.written || len(acc.steps) != 1 || acc.steps[0].deref || acc.steps[0].field != fIdx {
						continue
					}
					stIns, ok := acc.anchor.(*ssa.Store)
					if !ok {
						// Slice element writes (e.g. s.b[5] = 5) have *ssa.UnOp anchor and do not
						// replace the slice header; they are checked for conflicts below.
						continue
					}
					pa, ok := exclusiveFreshFieldValue(stIns.Val, stIns, u.captures[0].mc)
					if !ok {
						return false
					}
					if pa != nil {
						pointeeAllocs[fIdx] = pa
					}
				}
			}
		}
	}

	// A store through the cell into its value's fields, or into what they point to, at any depth
	// and before or after the capture, must keep that memory the function's own: after
	// w := &wrapper{}; w.q = p (or w.in.q = p), a goroutine reading w.q.n reads p's memory.
	// Whole-cell stores are checked above.
	for _, acc := range u.accesses {
		if !acc.written || len(acc.steps) == 0 {
			continue
		}
		stIns, ok := acc.anchor.(*ssa.Store)
		if !ok {
			continue
		}
		if !storedValueKeepsOwnership(stIns.Val, stIns, u.captures[0].mc, 0) {
			return false
		}
	}

	// Check every capture against parent accesses, loop self-conflicts, and sibling captures.
	for i, cap1 := range u.captures {
		if len(cap1.proj.places) == 0 {
			return false
		}
		var after func(ssa.Instruction) bool
		reachAfter := func(target ssa.Instruction) bool {
			if target == nil {
				return true
			}
			if alloc, isAlloc := cap1.binding.(*ssa.Alloc); isAlloc {
				return reachableWithoutKill(cap1.mc, target, alloc)
			}
			if after == nil {
				after = reachableAfter(cap1.mc)
			}
			return after(target)
		}

		// 1. Check parent accesses reachable after cap1.mc.
		for _, pa := range u.accesses {
			conflict := false
			for _, cp := range cap1.proj.places {
				if placesConflict(cp, pa) {
					conflict = true
					break
				}
			}
			if conflict && reachAfter(pa.anchor) {
				return false
			}
		}

		// 2. Check loop self-conflict: if cap1 writes any place, cap1.mc must not reach itself
		// without re-allocating both the cell and (for deref writes) its pointee Alloc.
		for _, cp := range cap1.proj.places {
			if !cp.written {
				continue
			}
			if reachAfter(cap1.mc) {
				return false
			}
			if rootPointeeAlloc != nil && reachableWithoutKill(cap1.mc, cap1.mc, rootPointeeAlloc) {
				return false
			}
			if len(cp.steps) > 0 && !cp.steps[0].deref {
				if pa := pointeeAllocs[cp.steps[0].field]; pa != nil && reachableWithoutKill(cap1.mc, cap1.mc, pa) {
					return false
				}
			}
		}

		// 3. Check pairwise conflicts with every other capture on this cell group.
		for j := i + 1; j < len(u.captures); j++ {
			cap2 := u.captures[j]
			for _, cp1 := range cap1.proj.places {
				for _, cp2 := range cap2.proj.places {
					if placesConflict(cp1, cp2) {
						return false
					}
					if placePathsOverlap(cp1.steps, cp2.steps) {
						if cp1.leafVal == nil || !isSyncOrChanType(cp1.leafVal.Type()) {
							return false
						}
					}
				}
			}
		}
	}
	return true
}

// storeReachesCapture reports whether there is a CFG path from store s to capture mc that does not
// overwrite the cell with a proven-shareable store (or re-allocate the cell).
func storeReachesCapture(st *state, s *ssa.Store, mc *ssa.MakeClosure, inComp map[ssa.Value]bool) bool {
	sb := s.Block()
	if sb == nil || sb.Parent() == nil {
		return true
	}
	alloc, _ := s.Addr.(*ssa.Alloc)
	startIdx := ssautil.IndexIn(s)
	if startIdx < 0 {
		return true
	}
	for i := startIdx + 1; i < len(sb.Instrs); i++ {
		ins := sb.Instrs[i]
		if ins == ssa.Instruction(mc) {
			return true
		}
		if alloc != nil && ins == ssa.Instruction(alloc) {
			return false
		}
		if st2, ok := ins.(*ssa.Store); ok && inComp[st2.Addr] && isProvenShareable(st, st2.Val) {
			return false
		}
	}
	visited := make([]bool, len(sb.Parent().Blocks))
	stack := make([]*ssa.BasicBlock, 0, len(sb.Succs))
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
			if ins == ssa.Instruction(mc) {
				return true
			}
			if alloc != nil && ins == ssa.Instruction(alloc) {
				killed = true
				break
			}
			if st2, ok := ins.(*ssa.Store); ok && inComp[st2.Addr] && isProvenShareable(st, st2.Val) {
				killed = true
				break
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

func freeVarWritten(fv *ssa.FreeVar) bool {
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

// closureIsGoroutineBody reports whether fn is an anonymous function whose every closure value is
// started directly by a go statement or by a one-shot callback spawner (time.AfterFunc,
// WaitGroup.Go). Such a closure owns what it captured: the parent's transfer check proves the parent
// no longer touches it. A handler is never one: its invocations run concurrently with each other.
func closureIsGoroutineBody(fn *ssa.Function) bool {
	parent := fn.Parent()
	if parent == nil || len(fn.FreeVars) == 0 {
		return false
	}
	seen := false
	for _, b := range parent.Blocks {
		for _, ins := range b.Instrs {
			mc, ok := ins.(*ssa.MakeClosure)
			if !ok || mc.Fn != fn {
				continue
			}
			seen = true
			for _, r := range *mc.Referrers() {
				if _, dbg := r.(*ssa.DebugRef); dbg {
					continue
				}
				sp, ok := spawnOf(r)
				if !ok || sp.fn != mc || sp.Repeated || usedAsArg(r, mc, sp.arg) {
					return false
				}
			}
		}
	}
	return seen
}

// closureIsSameGoroutine reports whether fn is an anonymous function whose every closure value in
// its parent is invoked directly on the same goroutine (an IIFE, a direct call/defer of the
// MakeClosure, or a Go 1.23 range-over-func yield closure) and never escapes.
func closureIsSameGoroutine(st *state, fn *ssa.Function) bool {
	parent := fn.Parent()
	if parent == nil || len(fn.FreeVars) == 0 {
		return false
	}
	seen := false
	for _, b := range parent.Blocks {
		for _, ins := range b.Instrs {
			mc, ok := ins.(*ssa.MakeClosure)
			if !ok || mc.Fn != fn {
				continue
			}
			seen = true
			refs := mc.Referrers()
			if refs == nil || len(*refs) == 0 {
				return false
			}
			for _, r := range *refs {
				if _, dbg := r.(*ssa.DebugRef); dbg {
					continue
				}
				callIns, ok := r.(ssa.CallInstruction)
				if !ok {
					return false
				}
				if _, isGo := callIns.(*ssa.Go); isGo {
					return false
				}
				cc := callIns.Common()
				if cc.Value == mc {
					continue
				}
				if rangeOverFuncClosure(cc) == mc && st.isSyncRangeOverFuncIter(parent, cc.Value) {
					continue
				}
				return false
			}
		}
	}
	return seen
}

// freeVarOwnedInParent reports whether fn.FreeVars[freeIdx] of a same-goroutine closure traces
// exclusively to a locally allocated, locally owned variable cell in an enclosing function (never
// a non-owned parameter, global, or escaping cell).
func freeVarOwnedInParent(st *state, fn *ssa.Function, freeIdx int) bool {
	if fn == nil || freeIdx < 0 || freeIdx >= len(fn.FreeVars) {
		return false
	}
	parent := fn.Parent()
	if parent == nil {
		return false
	}
	seen := false
	for _, b := range parent.Blocks {
		for _, ins := range b.Instrs {
			mc, ok := ins.(*ssa.MakeClosure)
			if !ok || mc.Fn != fn {
				continue
			}
			if freeIdx >= len(mc.Bindings) {
				return false
			}
			seen = true
			switch bnd := mc.Bindings[freeIdx].(type) {
			case *ssa.FreeVar:
				if closureIsGoroutineBody(parent) {
					continue
				}
				if !closureIsSameGoroutine(st, parent) {
					return false
				}
				pIdx := slices.Index(parent.FreeVars, bnd)
				if pIdx < 0 || !freeVarOwnedInParent(st, parent, pIdx) {
					return false
				}
			case *ssa.Alloc:
				if !isLocalOwnedCell(bnd) {
					return false
				}
			default:
				return false
			}
		}
	}
	return seen
}

// isLocalOwnedCell reports whether a heap-allocated variable cell holds only freshly allocated
// local values and is never written with a parameter, global, or foreign value.
func isLocalOwnedCell(alloc *ssa.Alloc) bool {
	if alloc == nil || !alloc.Heap {
		return false
	}
	refs := alloc.Referrers()
	if refs == nil {
		return false
	}
	hasStore := false
	for _, r := range *refs {
		switch r := r.(type) {
		case *ssa.DebugRef:
		case *ssa.UnOp:
			if r.Op != token.MUL {
				return false
			}
		case *ssa.MakeClosure:
			fn, ok := r.Fn.(*ssa.Function)
			if !ok || fn == nil {
				return false
			}
			for j, b := range r.Bindings {
				if b == alloc && (j >= len(fn.FreeVars) || freeVarWritten(fn.FreeVars[j])) {
					return false
				}
			}
		case *ssa.Store:
			if r.Addr != alloc {
				return false
			}
			if !isFreshLocalValue(r.Val) {
				return false
			}
			hasStore = true
		default:
			return false
		}
	}
	return hasStore
}

func isFreshLocalValue(v ssa.Value) bool {
	switch x := v.(type) {
	case *ssa.Alloc, *ssa.MakeSlice, *ssa.MakeMap, *ssa.MakeChan:
		return true
	case *ssa.Const:
		return x.IsNil()
	}
	return false
}
