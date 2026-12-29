package ownership

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/kinds"
	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// cfgSeg is a contiguous slice [from, to) of instructions within a basic block in a virtual CFG
// that splices virtually inlined closures into their enclosing function's CFG.
type cfgSeg struct {
	b       *ssa.BasicBlock
	from    int
	to      int
	site    *inlineSite // non-nil when b.Instrs[to-1] is an inlined call
	retSite *inlineSite // non-nil when b ends with a *ssa.Return of an inlined callee
}

// cfgReach stores precomputed per-block (or per-segment, when closures are virtually inlined)
// CFG reachability bitsets for one function.
// Row i (rows[i*words : (i+1)*words]) has bit j set iff node j is reachable from node i
// along one or more CFG edges.
type cfgReach struct {
	nBlocks int
	words   int
	rows    []uint64
	// Virtual CFG fields (nil when no closures were inlined into the graph).
	segs      []cfgSeg
	blockSegs map[*ssa.BasicBlock][]int
	segSuccs  [][]int
}

func (r *cfgReach) isVirtual() bool { return r != nil && len(r.segs) > 0 }

func (r *cfgReach) reachesSeg(fromSeg, toSeg int) bool {
	if r == nil || fromSeg < 0 || fromSeg >= r.nBlocks || toSeg < 0 || toSeg >= r.nBlocks {
		return false
	}
	return (r.rows[fromSeg*r.words+toSeg/64] & (uint64(1) << uint(toSeg%64))) != 0
}

func (r *cfgReach) segOfInstr(g *graph, ins ssa.Instruction) int {
	if r == nil || ins == nil {
		return -1
	}
	ids := r.blockSegs[ins.Block()]
	if len(ids) == 0 {
		return -1
	}
	if len(ids) == 1 {
		return ids[0]
	}
	idx := g.idxOf(ins)
	for _, id := range ids {
		seg := r.segs[id]
		if idx >= seg.from && idx < seg.to {
			return id
		}
	}
	return ids[len(ids)-1]
}

func buildVirtualCFGReach(g *graph) *cfgReach {
	if g == nil || g.fn == nil || len(g.fn.Blocks) == 0 {
		return nil
	}
	funcs := make([]*ssa.Function, 0, 1+len(g.inlinedFuncs))
	funcs = append(funcs, g.fn)
	funcs = append(funcs, g.inlinedFuncs...)

	var segs []cfgSeg
	blockSegs := map[*ssa.BasicBlock][]int{}
	callSeg := map[ssa.Instruction]int{}

	for _, fn := range funcs {
		retSite := g.inlineCallee[fn]
		for _, b := range fn.Blocks {
			start := 0
			for i, ins := range b.Instrs {
				if site := g.inlineSites[ins]; site != nil {
					id := len(segs)
					segs = append(segs, cfgSeg{b: b, from: start, to: i + 1, site: site})
					blockSegs[b] = append(blockSegs[b], id)
					callSeg[ins] = id
					start = i + 1
				}
			}
			id := len(segs)
			seg := cfgSeg{b: b, from: start, to: len(b.Instrs)}
			if retSite != nil && len(b.Instrs) > 0 {
				if _, isRet := b.Instrs[len(b.Instrs)-1].(*ssa.Return); isRet {
					seg.retSite = retSite
				}
			}
			segs = append(segs, seg)
			blockSegs[b] = append(blockSegs[b], id)
		}
	}

	n := len(segs)
	segSuccs := make([][]int, n)
	addEdge := func(from, to int) {
		if from < 0 || from >= n || to < 0 || to >= n {
			return
		}
		for _, existing := range segSuccs[from] {
			if existing == to {
				return
			}
		}
		segSuccs[from] = append(segSuccs[from], to)
	}

	for id, seg := range segs {
		switch {
		case seg.site != nil:
			if entryIDs := blockSegs[seg.site.callee.Blocks[0]]; len(entryIDs) > 0 {
				addEdge(id, entryIDs[0])
			}
			if seg.site.isRange {
				if tgt := seg.site.jumpTargets[0]; tgt != nil {
					if tgtIDs := blockSegs[tgt]; len(tgtIDs) > 0 {
						addEdge(id, tgtIDs[0])
					}
				} else if id+1 < n && segs[id+1].b == seg.b {
					addEdge(id, id+1)
				}
			}
		case seg.retSite != nil:
			cSeg, hasCSeg := callSeg[seg.retSite.call]
			contSeg := -1
			if hasCSeg && cSeg+1 < n && segs[cSeg+1].b == segs[cSeg].b {
				contSeg = cSeg + 1
			}
			if !seg.retSite.isRange {
				if contSeg >= 0 {
					addEdge(id, contSeg)
				}
			} else {
				retTrue, jumpCode, hasCode := rangeFuncReturnExit(seg.retSite.callee, seg.b)
				if retTrue {
					if entryIDs := blockSegs[seg.retSite.callee.Blocks[0]]; len(entryIDs) > 0 {
						addEdge(id, entryIDs[0])
					}
				}
				if hasCode {
					if tgt := seg.retSite.jumpTargets[jumpCode]; tgt != nil {
						if tgtIDs := blockSegs[tgt]; len(tgtIDs) > 0 {
							addEdge(id, tgtIDs[0])
						}
					} else if contSeg >= 0 {
						addEdge(id, contSeg)
					}
				} else if len(seg.retSite.jumpTargets) > 0 {
					for _, tgt := range seg.retSite.jumpTargets {
						if tgtIDs := blockSegs[tgt]; len(tgtIDs) > 0 {
							addEdge(id, tgtIDs[0])
						}
					}
				} else if contSeg >= 0 {
					addEdge(id, contSeg)
				}
			}
		default:
			if _, ok := lastInstr(seg.b).(*ssa.Panic); ok {
				// The panic ends at the first call around it, of an inlined literal, that has a deferred call and so
				// may recover. The function around that call goes on after it.
				for fn := seg.b.Parent(); g.inlineCallee[fn] != nil; fn = g.inlineCallee[fn].call.Parent() {
					if fn.Recover != nil {
						addEdge(id, blockSegs[fn.Recover][0])
						break
					}
				}
			}
			for _, succ := range seg.b.Succs {
				if succIDs := blockSegs[succ]; len(succIDs) > 0 {
					addEdge(id, succIDs[0])
				}
			}
		}
	}

	words := (n + 63) / 64
	rows := make([]uint64, n*words)

	postOrder := make([]int, 0, n)
	visited := make([]bool, n)
	type frame struct {
		id   int
		next int
	}
	stack := make([]frame, 0, min(n, 64))
	visit := func(root int) {
		if root < 0 || root >= n || visited[root] {
			return
		}
		visited[root] = true
		stack = append(stack, frame{id: root, next: 0})
		for len(stack) > 0 {
			top := &stack[len(stack)-1]
			succs := segSuccs[top.id]
			if top.next < len(succs) {
				succ := succs[top.next]
				top.next++
				if !visited[succ] {
					visited[succ] = true
					stack = append(stack, frame{id: succ, next: 0})
				}
				continue
			}
			postOrder = append(postOrder, top.id)
			stack = stack[:len(stack)-1]
		}
	}
	for id := range n {
		visit(id)
	}

	for changed := true; changed; {
		changed = false
		for _, bi := range postOrder {
			succs := segSuccs[bi]
			if len(succs) == 0 {
				continue
			}
			bOff := bi * words
			for _, si := range succs {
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
	return &cfgReach{
		nBlocks:   n,
		words:     words,
		rows:      rows,
		segs:      segs,
		blockSegs: blockSegs,
		segSuccs:  segSuccs,
	}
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
	if r.isVirtual() {
		fIDs := r.blockSegs[from]
		tIDs := r.blockSegs[to]
		if len(fIDs) == 0 || len(tIDs) == 0 {
			return false
		}
		return r.reachesSeg(fIDs[len(fIDs)-1], tIDs[0])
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
	startSeg  int
	sIdx      int
	g         *graph
}

func reachForTransfer(g *graph, t transfer) transferReach {
	if g != nil && g.hasInlined() {
		cfg := g.ensureReach()
		if t.caseBlock != nil {
			seg := -1
			if ids := cfg.blockSegs[t.caseBlock]; len(ids) > 0 {
				seg = ids[0]
			}
			return transferReach{cfg: cfg, caseBlock: t.caseBlock, startSeg: seg, g: g}
		}
		return transferReach{
			cfg:      cfg,
			start:    t.instr.Block(),
			startSeg: cfg.segOfInstr(g, t.instr),
			sIdx:     g.idxOf(t.instr),
			g:        g,
		}
	}
	if t.caseBlock != nil {
		var cfg *cfgReach
		if g != nil && g.fn == t.caseBlock.Parent() {
			cfg = g.ensureReach()
		} else {
			cfg = buildCFGReach(t.caseBlock.Parent())
		}
		return transferReach{cfg: cfg, caseBlock: t.caseBlock, startSeg: -1, g: g}
	}
	start := t.instr.Block()
	var cfg *cfgReach
	if g != nil && g.fn == start.Parent() {
		cfg = g.ensureReach()
	} else {
		cfg = buildCFGReach(start.Parent())
	}
	return transferReach{cfg: cfg, start: start, startSeg: -1, sIdx: g.idxOf(t.instr), g: g}
}

func (tr transferReach) blockReachable(b *ssa.BasicBlock) bool {
	if b == nil {
		return false
	}
	if tr.cfg.isVirtual() {
		for _, sid := range tr.cfg.blockSegs[b] {
			if tr.caseBlock != nil && sid == tr.startSeg {
				return true
			}
			if tr.cfg.reachesSeg(tr.startSeg, sid) {
				return true
			}
		}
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
	if tr.cfg.isVirtual() {
		tSeg := tr.cfg.segOfInstr(tr.g, target)
		if tSeg < 0 {
			return false
		}
		if tr.caseBlock != nil {
			return tSeg == tr.startSeg || tr.cfg.reachesSeg(tr.startSeg, tSeg)
		}
		if tr.cfg.reachesSeg(tr.startSeg, tSeg) {
			return true
		}
		return tSeg == tr.startSeg && tr.g.idxOf(target) > tr.sIdx
	}
	if tr.caseBlock != nil {
		return tr.blockReachable(target.Block())
	}
	if tr.blockReachable(target.Block()) {
		return true
	}
	return target.Block() == tr.start && tr.g.idxOf(target) > tr.sIdx
}

// afterInCall reports whether target may run after t in the same run of the innermost inlined literal that both
// are in. A literal called in a loop makes what it moves anew in each round, so that target comes after t by way
// of the next call says nothing of the value that this call moved.
func (tr transferReach) afterInCall(t transfer, target ssa.Instruction) bool {
	g := tr.g
	if g == nil || t.instr == nil || !g.hasInlined() {
		return tr.after(target)
	}
	fn := target.Parent()
	for fn != g.fn && g.siteIn(fn, t.instr) == nil {
		site := g.inlineCallee[fn]
		if site == nil {
			return tr.after(target)
		}
		fn = site.call.Parent()
	}
	if fn == g.fn {
		return tr.after(target)
	}
	from, to := g.siteIn(fn, t.instr), g.siteIn(fn, target)
	in := transferReach{cfg: g.localReach(fn), start: from.Block(), startSeg: -1, sIdx: g.idxOf(from), g: g}
	if from == t.instr {
		in.caseBlock = t.caseBlock
	}
	return in.after(to)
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

func usesValueWithBuf(ins ssa.Instruction, w ssa.Value, buf []*ssa.Value) bool {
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

type use struct {
	at     ssa.Instruction
	pos    token.Pos
	synced bool
}

type useAfterItem struct {
	b      *ssa.BasicBlock
	seg    int
	from   int
	synced bool
	again  bool // the walk has come to the instruction again that it began after (joinSet.onceEdges)
}

// useAfterScratch is a reusable generation-stamped worklist (modeled on cmd/compile's walkgen)
// that eliminates per-walk visited-slice and BFS-queue allocations in useAfterForGraph.
type useAfterScratch struct {
	gen   [][4]uint32
	cur   uint32
	queue []useAfterItem
	opBuf []*ssa.Value
}

func (sc *useAfterScratch) reset(nBlocks int) {
	if len(sc.gen) < nBlocks {
		sc.gen = make([][4]uint32, nBlocks)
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

// slot numbers the states in which a walk may come to a block.
func (it useAfterItem) slot() int {
	slot := 0
	if it.synced {
		slot = 1
	}
	if it.again {
		slot += 2
	}
	return slot
}

func (sc *useAfterScratch) markVisitedIdx(idx, slot int) bool {
	if idx >= 0 && idx < len(sc.gen) {
		if sc.gen[idx][slot] == sc.cur {
			return false
		}
		sc.gen[idx][slot] = sc.cur
		return true
	}
	return false
}

func (sc *useAfterScratch) markVisited(b *ssa.BasicBlock, slot int, fallback *map[*ssa.BasicBlock]uint8) bool {
	if b.Index >= 0 && b.Index < len(sc.gen) {
		if sc.gen[b.Index][slot] == sc.cur {
			return false
		}
		sc.gen[b.Index][slot] = sc.cur
		return true
	}
	bit := uint8(1) << slot
	if *fallback == nil {
		*fallback = map[*ssa.BasicBlock]uint8{}
	}
	if (*fallback)[b]&bit != 0 {
		return false
	}
	(*fallback)[b] |= bit
	return true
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
	// Dominance is intra-function only, so skip this shortcut when def and startBlock belong to
	// different functions (e.g. parent vs virtually inlined closure).
	if def != nil && def.Block() != nil && fn != nil && def.Block().Parent() == startBlock.Parent() && startBlock != fn.Recover {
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
	if g != nil {
		for site := g.inlineCallee[fn]; site != nil; site = g.inlineCallee[site.call.Parent()] {
			if g.usedOnStop(site, w) {
				return true
			}
		}
	}
	sBlock := s.Block()
	sIdx := reach.sIdx
	for _, ref := range *refs {
		if _, dbg := ref.(*ssa.DebugRef); dbg {
			continue
		}
		if g != nil && (g.inlinedMCs[ref] || g.inlineSites[ref] != nil && !g.inlineSites[ref].iterates(w)) {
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
		if reach.cfg.isVirtual() {
			if reach.after(ref) {
				return true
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

// useAfterForGraph finds a use of w that can execute after s without w being redefined first. It
// prefers a path with no synchronisation (channel receive, select, WaitGroup.Wait, Lock) between s
// and the use; if every such use is preceded by synchronisation, the returned use has synced set. A
// join (see forkjoin.go) hands the moved memory back, so paths stop there like at a redefinition.
// The walk uses g's caches, the caller's filters and g's step budget. The last result says the budget
// ended the walk: uses other than the one returned, if any, may exist.
func useAfterForGraph(g *graph, s ssa.Instruction, cb *ssa.BasicBlock, w ssa.Value, joins joinSet, reach *transferReach, sc *useAfterScratch, skipUse func(ssa.Instruction, ssa.Value) bool, ignoreUse func(ssa.Instruction) bool) (use, bool, bool) {
	def, _ := w.(ssa.Instruction)
	fn := s.Parent()
	startBlock := s.Block()
	if cb != nil {
		startBlock = cb
	}
	if reach != nil {
		if !tier1MayHaveUseAfter(g, s, cb, w, *reach) {
			return use{}, false, false
		}
	} else {
		// By SSA dominance, every use of an instruction w is dominated by def; if def has not yet
		// executed on all paths reaching the search start, any forward path to a use must hit def first.
		if def != nil && def.Block() != nil && fn != nil && def.Block().Parent() == startBlock.Parent() && startBlock != fn.Recover {
			if cb != nil {
				if def.Block() == cb || !def.Block().Dominates(cb) {
					return use{}, false, false
				}
			} else if def != s && !g.dominates(def, s) {
				return use{}, false, false
			}
		}
	}

	if sc == nil {
		sc = &useAfterScratch{}
	}
	if g != nil && g.hasInlined() {
		return useAfterVirtual(g, s, cb, w, g.defOf(w), joins, sc, skipUse, ignoreUse)
	}
	nBlocks := 0
	if fn != nil {
		nBlocks = len(fn.Blocks)
	}
	sc.reset(nBlocks)

	var found *use
	var visitedFallback map[*ssa.BasicBlock]uint8

	if cb != nil {
		sc.queue = append(sc.queue, useAfterItem{b: cb, from: 0, synced: false})
	} else {
		sc.queue = append(sc.queue, useAfterItem{b: s.Block(), from: g.idxOf(s) + 1, synced: false})
	}
	for head := 0; head < len(sc.queue); head++ {
		if g != nil {
			if g.bfsSteps >= useAfterStepBudget {
				// A use already found behind a synchronisation is still a use.
				if found != nil {
					return *found, true, true
				}
				return use{}, false, true
			}
			g.bfsSteps++
		}
		it := sc.queue[head]
		killed := false
		for i := it.from; i < len(it.b.Instrs); i++ {
			ins := it.b.Instrs[i]
			if ins == def {
				killed = true
				break
			}
			it.again = it.again || ins == s && len(joins.onceEdges) > 0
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
					u := use{at: ins, pos: posOfWithGraph(g, ins, s), synced: it.synced}
					if !it.synced {
						return u, true, false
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
				it.synced = true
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
			if joins.closed(cfgEdge{from: it.b, to: succ}, it.again) {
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
						u := use{at: phi, pos: posOfWithGraph(g, lastInstr(it.b), s), synced: it.synced}
						if !it.synced {
							return u, true, false
						}
						if found == nil {
							found = &u
						}
					}
				}
			}
			if sc.markVisited(succ, it.slot(), &visitedFallback) {
				sc.queue = append(sc.queue, useAfterItem{b: succ, from: 0, synced: it.synced, again: it.again})
			}
		}
	}
	if found != nil {
		return *found, true, false
	}
	return use{}, false, false
}

func useAfterVirtual(g *graph, s ssa.Instruction, cb *ssa.BasicBlock, w ssa.Value, def ssa.Instruction, joins joinSet, sc *useAfterScratch, skipUse func(ssa.Instruction, ssa.Value) bool, ignoreUse func(ssa.Instruction) bool) (use, bool, bool) {
	cfg := g.ensureReach()
	if cfg == nil || !cfg.isVirtual() {
		return use{}, false, false
	}
	sc.reset(cfg.nBlocks)

	var startSeg, startFrom int
	if cb != nil {
		ids := cfg.blockSegs[cb]
		if len(ids) == 0 {
			return use{}, false, false
		}
		startSeg = ids[0]
		startFrom = 0
	} else {
		startSeg = cfg.segOfInstr(g, s)
		if startSeg < 0 {
			return use{}, false, false
		}
		startFrom = g.idxOf(s) + 1
	}

	var found *use
	sc.queue = append(sc.queue, useAfterItem{seg: startSeg, from: startFrom, synced: false})
	for head := 0; head < len(sc.queue); head++ {
		if g != nil {
			if g.bfsSteps >= useAfterStepBudget {
				// A use already found behind a synchronisation is still a use.
				if found != nil {
					return *found, true, true
				}
				return use{}, false, true
			}
			g.bfsSteps++
		}
		it := sc.queue[head]
		seg := cfg.segs[it.seg]
		killed := false
		for i := it.from; i < seg.to; i++ {
			ins := seg.b.Instrs[i]
			if ins == def {
				killed = true
				break
			}
			it.again = it.again || ins == s && len(joins.onceEdges) > 0
			if joins.instrs[ins] {
				if _, isIf := ins.(*ssa.If); !isIf {
					killed = true
					break
				}
			}
			if _, isPhi := ins.(*ssa.Phi); !isPhi {
				if _, dbg := ins.(*ssa.DebugRef); !dbg && !g.inlinedMCs[ins] && (g.inlineSites[ins] == nil || g.inlineSites[ins].iterates(w)) && !joins.skipInstrs[ins] && (joins.afterBarrier == nil || joins.afterBarrier(ins)) && usesValueWithBuf(ins, w, sc.opBuf) {
					if skipUse != nil && skipUse(ins, w) {
						continue
					}
					if ignoreUse != nil && ignoreUse(ins) {
						goto afterVirtualUseCheck
					}
					u := use{at: ins, pos: posOfWithGraph(g, ins, s), synced: it.synced}
					if !it.synced {
						return u, true, false
					}
					if found == nil {
						found = &u
					}
					killed = true
					break
				}
			}
		afterVirtualUseCheck:
			if isSync(ins) {
				it.synced = true
			}
		}
		if killed {
			continue
		}
		if seg.site == nil && seg.retSite == nil {
			if _, panics := lastInstr(seg.b).(*ssa.Panic); panics {
				for _, succSeg := range cfg.segSuccs[it.seg] {
					if sc.markVisitedIdx(succSeg, it.slot()) {
						sc.queue = append(sc.queue, useAfterItem{seg: succSeg, from: cfg.segs[succSeg].from, synced: it.synced, again: it.again})
					}
				}
				continue
			}
			for si, succ := range seg.b.Succs {
				if iff, ok := lastInstr(seg.b).(*ssa.If); ok && joins.instrs[iff] {
					_, negated := unwrapBoolCond(iff.Cond)
					if (si == 0) != negated {
						continue
					}
				}
				if joins.closed(cfgEdge{from: seg.b, to: succ}, it.again) {
					continue
				}
				for pi, pred := range succ.Preds {
					if pred != seg.b {
						continue
					}
					for _, ins := range succ.Instrs {
						phi, ok := ins.(*ssa.Phi)
						if !ok {
							break
						}
						if phi.Edges[pi] == w {
							u := use{at: phi, pos: posOfWithGraph(g, lastInstr(seg.b), s), synced: it.synced}
							if !it.synced {
								return u, true, false
							}
							if found == nil {
								found = &u
							}
						}
					}
				}
				if succIDs := cfg.blockSegs[succ]; len(succIDs) > 0 {
					succSeg := succIDs[0]
					if sc.markVisitedIdx(succSeg, it.slot()) {
						sc.queue = append(sc.queue, useAfterItem{seg: succSeg, from: cfg.segs[succSeg].from, synced: it.synced, again: it.again})
					}
				}
			}
			continue
		}
		if seg.retSite != nil && seg.retSite.isRange {
			if goesOn, _, _ := rangeFuncReturnExit(seg.retSite.callee, seg.b); !goesOn && g.usedOnStop(seg.retSite, w) {
				u := use{at: seg.retSite.call, pos: posOfWithGraph(g, seg.retSite.call, s), synced: it.synced}
				if !it.synced {
					return u, true, false
				}
				if found == nil {
					found = &u
				}
				continue
			}
		}
		for _, succSeg := range cfg.segSuccs[it.seg] {
			if seg.retSite != nil && seg.retSite.isRange {
				if p, isParam := w.(*ssa.Parameter); isParam && p.Parent() == seg.retSite.callee {
					if entryIDs := cfg.blockSegs[seg.retSite.callee.Blocks[0]]; len(entryIDs) > 0 && succSeg == entryIDs[0] {
						// A yield parameter is bound to a fresh argument on the next iteration.
						continue
					}
				}
			}
			if sc.markVisitedIdx(succSeg, it.slot()) {
				sc.queue = append(sc.queue, useAfterItem{seg: succSeg, from: cfg.segs[succSeg].from, synced: it.synced, again: it.again})
			}
		}
	}
	if found != nil {
		return *found, true, false
	}
	return use{}, false, false
}

func lastInstr(b *ssa.BasicBlock) ssa.Instruction { return b.Instrs[len(b.Instrs)-1] }

func posOfWithGraph(g *graph, ins ssa.Instruction, fallback ssa.Instruction) token.Pos {
	if p := ins.Pos(); p.IsValid() {
		return p
	}
	if g != nil && g.inlineSites[ins] != nil {
		if loop, ok := g.inlineSites[ins].callee.Syntax().(*ast.RangeStmt); ok {
			return loop.X.Pos() // the call of the iterator has no position
		}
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
	// Exclude local variables explicitly annotated //gosree:frozen so their alias
	// graph is built in full and validateFrozenLocals can enforce post-freeze
	// write/escape/alias checks rather than having finalCells bypass the graph.
	var frozenCells map[ssa.Value]bool
	var frozenNames map[string]bool
	if st != nil && st.ix != nil && len(st.ix.FrozenLocals) > 0 {
		if syn := fn.Syntax(); syn != nil {
			fnStart, fnEnd := syn.Pos(), syn.End()
			for v, pts := range st.ix.FrozenLocals {
				for _, fp := range pts {
					if fp.StmtPos >= fnStart && fp.StmtPos <= fnEnd {
						if frozenNames == nil {
							frozenNames = map[string]bool{}
						}
						frozenNames[v.Name()] = true
						break
					}
				}
			}
		}
		if len(frozenNames) > 0 {
			for _, b := range fn.Blocks {
				for _, ins := range b.Instrs {
					dr, ok := ins.(*ssa.DebugRef)
					if !ok || dr.X == nil {
						continue
					}
					if v, ok := dr.Object().(*types.Var); ok && len(st.ix.FrozenLocals[v]) > 0 {
						if frozenCells == nil {
							frozenCells = map[ssa.Value]bool{}
						}
						frozenCells[dr.X] = true
					}
				}
			}
		}
	}
	cand := map[ssa.Value]bool{}
	var phis []*ssa.Phi
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			switch x := ins.(type) {
			case *ssa.Alloc:
				if !x.Heap || frozenCells[x] || (x.Comment != "" && frozenNames[x.Comment]) {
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
	switch elem.Underlying().(type) {
	case *types.Array, *types.Slice:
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
					after = ssautil.ReachableAfter(mc)
				}
				if after(s) {
					return false
				}
			}
		}
	}
	return true
}

// handedOnInPlace reports whether v is captured by a literal that is called in place, or by the body of a range
// over a function, and there by a literal that is not. That one may be a goroutine, and what runs beside it in the
// literal around it, or in the next round of the loop, is no use of v in this function. If all that any of them
// do is read simple fields of v, that does no harm. inside says that v is what a literal called in place captured,
// and written that such a literal does more than read it.
func handedOnInPlace(cls *kinds.Classifier, v ssa.Value, inside, written bool) bool {
	for _, r := range *v.Referrers() {
		mc, ok := r.(*ssa.MakeClosure)
		if !ok {
			continue
		}
		for j, b := range mc.Bindings {
			if b != v {
				continue
			}
			fv := mc.Fn.(*ssa.Function).FreeVars[j]
			writes := written || !extractFreeVarPlaces(cls, fv).isAllReadOnlyShareableFields()
			if calledInPlace(mc) {
				if handedOnInPlace(cls, fv, true, writes) {
					return true
				}
			} else if inside && writes {
				return true
			}
		}
	}
	return false
}

// calledInPlace reports whether mc is called where it is made, or is the body of a range over a function.
func calledInPlace(mc *ssa.MakeClosure) bool {
	for _, r := range *mc.Referrers() {
		if c, ok := r.(*ssa.Call); ok && (c.Call.Value == mc || rangeOverFuncClosure(c.Common()) == mc) {
			return true
		}
	}
	return false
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
	// A capture by a literal that is called in place, or by a loop body, is not the last thing done with the
	// variable: what happens in there is.
	if slices.ContainsFunc(comp, func(v ssa.Value) bool { return handedOnInPlace(st.cls, v, false, false) }) {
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
	case *types.Slice:
		// Fresh single-definition slice cell (e.g., a := make([]T, N)).
		if len(u.wholeStores) != 1 {
			return false
		}
		pa, ok := exclusiveFreshFieldValue(u.wholeStores[0].Val, u.wholeStores[0], u.captures[0].mc)
		if !ok {
			return false
		}
		rootPointeeAlloc = pa
		if typeMayHoldPointer(et.Elem(), nil) {
			// If a builtin copy writes foreign pointers into the slice and any closure reads or
			// dereferences through a pointer element, conservatively reject.
			for _, acc := range u.accesses {
				if !acc.written {
					continue
				}
				c, isCall := acc.anchor.(*ssa.Call)
				if !isCall {
					continue
				}
				if bi, isBI := c.Call.Value.(*ssa.Builtin); isBI && bi.Name() == "copy" {
					for _, cap1 := range u.captures {
						for _, cp := range cap1.proj.places {
							if !cp.written {
								return false
							}
							for _, st := range cp.steps {
								if st.kind == stepPlaceDeref {
									return false
								}
							}
						}
					}
				}
			}
		}
	case *types.Array:
		if len(u.wholeStores) > 0 && typeMayHoldPointer(et.Elem(), nil) {
			return false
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
					if !acc.written || len(acc.steps) != 1 || acc.steps[0].kind != stepPlaceField || acc.steps[0].field != fIdx {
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
				after = ssautil.ReachableAfter(cap1.mc)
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
			if len(cp.steps) > 0 && cp.steps[0].kind == stepPlaceField {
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

	// For array and slice cells, only mark final when there is at least one post-capture parent
	// access or sibling capture; a write-only result slice with no post-capture parent use needs
	// no finalCells exemption and must remain visible to read-only sharing checks.
	switch elem.Underlying().(type) {
	case *types.Slice, *types.Array:
		hasPostCaptureOrSibling := len(u.captures) > 1
		if !hasPostCaptureOrSibling {
			cap0 := u.captures[0]
			for _, pa := range u.accesses {
				if pa.anchor == nil {
					continue
				}
				if alloc, isAlloc := cap0.binding.(*ssa.Alloc); isAlloc {
					if reachableWithoutKill(cap0.mc, pa.anchor, alloc) {
						hasPostCaptureOrSibling = true
						break
					}
				} else if ssautil.ReachableAfter(cap0.mc)(pa.anchor) {
					hasPostCaptureOrSibling = true
					break
				}
			}
		}
		if !hasPostCaptureOrSibling {
			return false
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
