package ownership

import (
	"go/token"
	"go/types"
	"math/bits"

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
	sIdx := indexIn(s)
	seen := reachableBlockMask(start.Parent(), start.Succs)
	return func(t ssa.Instruction) bool {
		if blockInMask(seen, t.Block()) {
			return true
		}
		return t.Block() == start && indexIn(t) > sIdx
	}
}

// cfgReach precomputes reverse post-order and strict block reachability (1+ CFG edges)
// for a function using flat []uint64 bitsets.
type cfgReach struct {
	fn          *ssa.Function
	rpo         []*ssa.BasicBlock
	hasCycle    bool
	nBlocks     int
	blockWords  int
	reachStrict []uint64 // nBlocks * blockWords: bit j in row i iff block j is reachable from i via >=1 edges
}

func newCFGReach(fn *ssa.Function) *cfgReach {
	if fn == nil || len(fn.Blocks) == 0 {
		return &cfgReach{fn: fn}
	}
	n := len(fn.Blocks)
	words := (n + 63) / 64

	// Iterative DFS to compute post-order over all blocks (including fn.Recover and dead blocks)
	// and detect whether the CFG has any cycle.
	type frame struct {
		b  *ssa.BasicBlock
		si int
	}
	state := make([]uint8, n) // 0=unvisited, 1=on stack, 2=finished
	post := make([]*ssa.BasicBlock, 0, n)
	stack := make([]frame, 0, min(n, 32))
	hasCycle := false

	for _, root := range fn.Blocks {
		if root == nil || root.Index < 0 || root.Index >= n || state[root.Index] != 0 {
			continue
		}
		state[root.Index] = 1
		stack = append(stack, frame{b: root, si: len(root.Succs) - 1})
		for len(stack) > 0 {
			top := &stack[len(stack)-1]
			if top.si >= 0 {
				succ := top.b.Succs[top.si]
				top.si--
				if succ == nil || succ.Index < 0 || succ.Index >= n {
					continue
				}
				switch state[succ.Index] {
				case 0:
					state[succ.Index] = 1
					stack = append(stack, frame{b: succ, si: len(succ.Succs) - 1})
				case 1:
					hasCycle = true
				}
			} else {
				b := top.b
				stack = stack[:len(stack)-1]
				state[b.Index] = 2
				post = append(post, b)
			}
		}
	}

	rpo := make([]*ssa.BasicBlock, len(post))
	for i, b := range post {
		rpo[len(post)-1-i] = b
	}

	reachStrict := make([]uint64, n*words)
	for {
		changed := false
		for _, b := range post {
			bi := b.Index
			row := reachStrict[bi*words : (bi+1)*words]
			for _, succ := range b.Succs {
				if succ == nil || succ.Index < 0 || succ.Index >= n {
					continue
				}
				si := succ.Index
				wIdx, bit := si/64, uint64(1)<<(uint(si)&63)
				if row[wIdx]&bit == 0 {
					row[wIdx] |= bit
					changed = true
				}
				srow := reachStrict[si*words : (si+1)*words]
				for k := 0; k < words; k++ {
					nv := row[k] | srow[k]
					if nv != row[k] {
						row[k] = nv
						changed = true
					}
				}
			}
		}
		if !hasCycle || !changed {
			break
		}
	}

	return &cfgReach{
		fn:          fn,
		rpo:         rpo,
		hasCycle:    hasCycle,
		nBlocks:     n,
		blockWords:  words,
		reachStrict: reachStrict,
	}
}

func (cr *cfgReach) reachesStrict(from, to *ssa.BasicBlock) bool {
	if cr == nil || from == nil || to == nil {
		return false
	}
	fi, ti := from.Index, to.Index
	if fi < 0 || fi >= cr.nBlocks || ti < 0 || ti >= cr.nBlocks {
		return false
	}
	return (cr.reachStrict[fi*cr.blockWords+ti/64] & (uint64(1) << (uint(ti) & 63))) != 0
}

func (cr *cfgReach) afterTransfer(g *graph, t transfer) func(ssa.Instruction) bool {
	if t.caseBlock != nil {
		cb := t.caseBlock
		return func(target ssa.Instruction) bool {
			tb := target.Block()
			return tb == cb || cr.reachesStrict(cb, tb)
		}
	}
	start := t.instr.Block()
	sIdx := g.idxOf(t.instr)
	return func(target ssa.Instruction) bool {
		tb := target.Block()
		if cr.reachesStrict(start, tb) {
			return true
		}
		return tb == start && g.idxOf(target) > sIdx
	}
}

func defDominatesTransfer(g *graph, t transfer, w ssa.Value) bool {
	def, _ := w.(ssa.Instruction)
	if def == nil || def.Block() == nil || g == nil || g.fn == nil {
		return true
	}
	startBlock := t.instr.Block()
	if t.caseBlock != nil {
		startBlock = t.caseBlock
	}
	if startBlock == g.fn.Recover {
		return true
	}
	if t.caseBlock != nil {
		return def.Block() != t.caseBlock && def.Block().Dominates(t.caseBlock)
	}
	return def == t.instr || g.dominates(def, t.instr)
}

type transferUse struct {
	w ssa.Value
	u use
}

type transferDataflow struct {
	reach *cfgReach
	uses  [][]transferUse
}

type transferValKey struct {
	ti int
	w  ssa.Value
}

func computeTransferDataflow(st *state, g *graph) *transferDataflow {
	if g == nil || g.fn == nil || len(g.transfers) == 0 {
		return &transferDataflow{}
	}
	reach := newCFGReach(g.fn)
	nTransfers := len(g.transfers)
	df := &transferDataflow{
		reach: reach,
		uses:  make([][]transferUse, nTransfers),
	}
	nBlocks := reach.nBlocks
	if nBlocks == 0 {
		return df
	}

	tWords := (nTransfers + 63) / 64

	// Group transfers by their alias root node so g.region is walked once per distinct root.
	rootMasks := map[*node][]uint64{}
	var activeTransferCount int
	var recoverMask []uint64
	var freezesToImmMask []uint64

	// Per-instruction seeds (for transfers with caseBlock == nil) and join kill masks.
	instrSeeds := map[ssa.Instruction][]int{}
	blockHasSeeds := make([]bool, nBlocks)
	var instrJoinKill map[ssa.Instruction][]uint64
	var blockKill [][]uint64
	var ifJoinKill [][]uint64

	inUnsynced := make([]uint64, nBlocks*tWords)
	inSynced := make([]uint64, nBlocks*tWords)

	for ti, t := range g.transfers {
		n := g.val(t.v)
		if n == nil {
			continue
		}
		activeTransferCount++
		root := n.find()
		rm := rootMasks[root]
		if rm == nil {
			rm = make([]uint64, tWords)
			rootMasks[root] = rm
		}
		wIdx, bit := ti/64, uint64(1)<<(uint(ti)&63)
		rm[wIdx] |= bit

		if t.freezesToImm {
			if freezesToImmMask == nil {
				freezesToImmMask = make([]uint64, tWords)
			}
			freezesToImmMask[wIdx] |= bit
		}

		startBlock := t.instr.Block()
		if t.caseBlock != nil {
			startBlock = t.caseBlock
			if cb := t.caseBlock; cb.Index >= 0 && cb.Index < nBlocks {
				inUnsynced[cb.Index*tWords+wIdx] |= bit
			}
		} else if startBlock != nil && startBlock.Index >= 0 && startBlock.Index < nBlocks {
			instrSeeds[t.instr] = append(instrSeeds[t.instr], ti)
			blockHasSeeds[startBlock.Index] = true
		}

		if g.fn.Recover != nil && startBlock == g.fn.Recover {
			if recoverMask == nil {
				recoverMask = make([]uint64, tWords)
			}
			recoverMask[wIdx] |= bit
		}

		if joins := st.joins(g, t); len(joins) > 0 {
			for jIns := range joins {
				if iff, isIf := jIns.(*ssa.If); isIf {
					if jb := iff.Block(); jb != nil && jb.Index >= 0 && jb.Index < nBlocks {
						if ifJoinKill == nil {
							ifJoinKill = make([][]uint64, nBlocks)
						}
						km := ifJoinKill[jb.Index]
						if km == nil {
							km = make([]uint64, tWords)
							ifJoinKill[jb.Index] = km
						}
						km[wIdx] |= bit
					}
					continue
				}
				if instrJoinKill == nil {
					instrJoinKill = map[ssa.Instruction][]uint64{}
				}
				km := instrJoinKill[jIns]
				if km == nil {
					km = make([]uint64, tWords)
					instrJoinKill[jIns] = km
				}
				km[wIdx] |= bit
				if jb := jIns.Block(); jb != nil && jb.Index >= 0 && jb.Index < nBlocks {
					if blockKill == nil {
						blockKill = make([][]uint64, nBlocks)
					}
					bkm := blockKill[jb.Index]
					if bkm == nil {
						bkm = make([]uint64, tWords)
						blockKill[jb.Index] = bkm
					}
					bkm[wIdx] |= bit
				}
			}
		}
	}

	if activeTransferCount == 0 {
		return df
	}

	// Build nodeMask: for each union-find class c in any transfer's region, the bitmask of transfers
	// whose region contains c.
	nodeMask := map[*node][]uint64{}
	for root, rm := range rootMasks {
		reg := g.region(root)
		for c := range reg {
			nm := nodeMask[c]
			if nm == nil {
				nm = make([]uint64, tWords)
				nodeMask[c] = nm
			}
			for k := 0; k < tWords; k++ {
				nm[k] |= rm[k]
			}
		}
	}

	// Precompute per-block summary (hasSync, genUnsynced, genSynced) for the forward fixpoint.
	hasSync := make([]bool, nBlocks)
	genUnsynced := make([]uint64, nBlocks*tWords)
	genSynced := make([]uint64, nBlocks*tWords)

	for _, b := range reach.rpo {
		bi := b.Index
		seeded := blockHasSeeds[bi]
		gu := genUnsynced[bi*tWords : (bi+1)*tWords]
		gs := genSynced[bi*tWords : (bi+1)*tWords]
		for _, ins := range b.Instrs {
			if seeded && instrJoinKill != nil {
				if km := instrJoinKill[ins]; km != nil {
					for k := 0; k < tWords; k++ {
						gu[k] &^= km[k]
						gs[k] &^= km[k]
					}
				}
			}
			if isSync(ins) {
				hasSync[bi] = true
				if seeded {
					for k := 0; k < tWords; k++ {
						gs[k] |= gu[k]
						gu[k] = 0
					}
				}
			}
			if seeded {
				if seeds := instrSeeds[ins]; len(seeds) > 0 {
					for _, ti := range seeds {
						gu[ti/64] |= uint64(1) << (uint(ti) & 63)
					}
				}
			}
		}
	}

	// Forward bitset dataflow in reverse post-order until convergence.
	outU := make([]uint64, tWords)
	outS := make([]uint64, tWords)
	for {
		changed := false
		for _, b := range reach.rpo {
			bi := b.Index
			if len(b.Succs) == 0 {
				continue
			}
			inU := inUnsynced[bi*tWords : (bi+1)*tWords]
			inS := inSynced[bi*tWords : (bi+1)*tWords]
			gu := genUnsynced[bi*tWords : (bi+1)*tWords]
			gs := genSynced[bi*tWords : (bi+1)*tWords]
			var bkm []uint64
			if blockKill != nil {
				bkm = blockKill[bi]
			}
			anyOut := false
			if !hasSync[bi] {
				if bkm == nil {
					for k := 0; k < tWords; k++ {
						outU[k] = inU[k] | gu[k]
						outS[k] = inS[k] | gs[k]
						if (outU[k] | outS[k]) != 0 {
							anyOut = true
						}
					}
				} else {
					for k := 0; k < tWords; k++ {
						outU[k] = (inU[k] &^ bkm[k]) | gu[k]
						outS[k] = (inS[k] &^ bkm[k]) | gs[k]
						if (outU[k] | outS[k]) != 0 {
							anyOut = true
						}
					}
				}
			} else {
				if bkm == nil {
					for k := 0; k < tWords; k++ {
						outU[k] = gu[k]
						outS[k] = inU[k] | inS[k] | gs[k]
						if (outU[k] | outS[k]) != 0 {
							anyOut = true
						}
					}
				} else {
					for k := 0; k < tWords; k++ {
						outU[k] = gu[k]
						outS[k] = ((inU[k] | inS[k]) &^ bkm[k]) | gs[k]
						if (outU[k] | outS[k]) != 0 {
							anyOut = true
						}
					}
				}
			}
			if !anyOut {
				continue
			}

			var ifKill []uint64
			var ifNegated bool
			if ifJoinKill != nil && ifJoinKill[bi] != nil && len(b.Instrs) > 0 {
				if iff, ok := lastInstr(b).(*ssa.If); ok {
					ifKill = ifJoinKill[bi]
					_, ifNegated = unwrapBoolCond(iff.Cond)
				}
			}

			for si, succ := range b.Succs {
				if succ == nil || succ.Index < 0 || succ.Index >= nBlocks {
					continue
				}
				sInU := inUnsynced[succ.Index*tWords : (succ.Index+1)*tWords]
				sInS := inSynced[succ.Index*tWords : (succ.Index+1)*tWords]
				if ifKill != nil && (si == 0) != ifNegated {
					for k := 0; k < tWords; k++ {
						nu := sInU[k] | (outU[k] &^ ifKill[k])
						ns := sInS[k] | (outS[k] &^ ifKill[k])
						if nu != sInU[k] || ns != sInS[k] {
							sInU[k] = nu
							sInS[k] = ns
							changed = true
						}
					}
				} else {
					for k := 0; k < tWords; k++ {
						nu := sInU[k] | outU[k]
						ns := sInS[k] | outS[k]
						if nu != sInU[k] || ns != sInS[k] {
							sInU[k] = nu
							sInS[k] = ns
							changed = true
						}
					}
				}
			}
		}
		if !reach.hasCycle || !changed {
			break
		}
	}

	// Per-value bitsets tracking transfers for which an unsynced or synced use has been recorded
	// (or ruled out by dominance), slab-allocated to minimize allocations.
	type valDone struct {
		unsynced []uint64
		synced   []uint64
	}
	doneByVal := map[ssa.Value]valDone{}
	var slab []uint64
	allocDone := func(w ssa.Value) valDone {
		if d, ok := doneByVal[w]; ok {
			return d
		}
		need := 2 * tWords
		if len(slab) < need {
			chunk := max(need*16, 64)
			slab = make([]uint64, chunk)
		}
		d := valDone{
			unsynced: slab[:tWords],
			synced:   slab[tWords:need],
		}
		slab = slab[need:]
		doneByVal[w] = d
		return d
	}

	var syncedIdx map[transferValKey]int

	recordOperand := func(w ssa.Value, atInstr, posInstr ssa.Instruction, actU, actS []uint64) {
		if w == nil {
			return
		}
		switch w.(type) {
		case *ssa.Global, *ssa.Const, *ssa.Function:
			return
		}
		n := g.nodes[w]
		if n == nil {
			return
		}
		nm := nodeMask[n.find()]
		if nm == nil {
			return
		}
		d, hasDone := doneByVal[w]
		isInitOnly := freezesToImmMask != nil && st.directInitOnlyGlobal(w)

		for k := 0; k < tWords; k++ {
			mask := nm[k]
			if isInitOnly {
				mask &^= freezesToImmMask[k]
			}
			if mask == 0 {
				continue
			}
			var du, ds uint64
			if hasDone {
				du = d.unsynced[k]
				ds = d.synced[k]
			}
			candU := (actU[k] & mask) &^ du
			candS := (actS[k] & mask) &^ (du | ds | candU)
			if candU == 0 && candS == 0 {
				continue
			}
			if !hasDone {
				d = allocDone(w)
				hasDone = true
			}
			// Process unsynced candidates.
			for cw := candU; cw != 0; cw &= cw - 1 {
				bitIdx := bits.TrailingZeros64(cw)
				ti := k*64 + bitIdx
				bit := uint64(1) << uint(bitIdx)
				t := g.transfers[ti]
				if !defDominatesTransfer(g, t, w) {
					d.unsynced[k] |= bit
					d.synced[k] |= bit
					continue
				}
				def, _ := w.(ssa.Instruction)
				if reach.hasCycle || (def != nil && reach.afterTransfer(g, t)(def)) {
					// Cyclic CFG or loop redefinition: compute exact BFS-first def-free use.
					d.unsynced[k] |= bit
					d.synced[k] |= bit
					if u, found := useAfterForGraph(g, t.instr, t.caseBlock, w, st.joins(g, t), nil); found {
						df.uses[ti] = append(df.uses[ti], transferUse{w: w, u: u})
					}
					continue
				}
				u := use{at: atInstr, pos: posOfWithGraph(g, posInstr, t.instr), synced: false}
				if d.synced[k]&bit != 0 {
					if idx, ok := syncedIdx[transferValKey{ti, w}]; ok {
						df.uses[ti][idx].u = u
					}
				} else {
					df.uses[ti] = append(df.uses[ti], transferUse{w: w, u: u})
				}
				d.unsynced[k] |= bit
			}
			// Process synced candidates.
			for cw := candS; cw != 0; cw &= cw - 1 {
				bitIdx := bits.TrailingZeros64(cw)
				ti := k*64 + bitIdx
				bit := uint64(1) << uint(bitIdx)
				if d.unsynced[k]&bit != 0 || d.synced[k]&bit != 0 {
					continue
				}
				t := g.transfers[ti]
				if !defDominatesTransfer(g, t, w) {
					d.unsynced[k] |= bit
					d.synced[k] |= bit
					continue
				}
				def, _ := w.(ssa.Instruction)
				if reach.hasCycle || (def != nil && reach.afterTransfer(g, t)(def)) {
					// Cyclic CFG or loop redefinition: compute exact BFS-first def-free use.
					d.unsynced[k] |= bit
					d.synced[k] |= bit
					if u, found := useAfterForGraph(g, t.instr, t.caseBlock, w, st.joins(g, t), nil); found {
						df.uses[ti] = append(df.uses[ti], transferUse{w: w, u: u})
					}
					continue
				}
				u := use{at: atInstr, pos: posOfWithGraph(g, posInstr, t.instr), synced: true}
				if syncedIdx == nil {
					syncedIdx = map[transferValKey]int{}
				}
				syncedIdx[transferValKey{ti, w}] = len(df.uses[ti])
				df.uses[ti] = append(df.uses[ti], transferUse{w: w, u: u})
				d.synced[k] |= bit
			}
		}
	}

	curU := make([]uint64, tWords)
	curS := make([]uint64, tWords)
	var opBuf [8]*ssa.Value

	// Main single pass over blocks in RPO to collect all uses (including outgoing Phi edges).
	for _, b := range reach.rpo {
		bi := b.Index
		copy(curU, inUnsynced[bi*tWords:(bi+1)*tWords])
		copy(curS, inSynced[bi*tWords:(bi+1)*tWords])
		active := false
		for k := 0; k < tWords; k++ {
			if (curU[k] | curS[k]) != 0 {
				active = true
				break
			}
		}
		if !active && !blockHasSeeds[bi] {
			continue
		}
		for _, ins := range b.Instrs {
			if active {
				if _, isPhi := ins.(*ssa.Phi); !isPhi {
					if _, dbg := ins.(*ssa.DebugRef); !dbg {
						for _, op := range ins.Operands(opBuf[:0]) {
							if op != nil && *op != nil {
								recordOperand(*op, ins, ins, curU, curS)
							}
						}
					}
				}
				// On acyclic CFGs, any transfer already active when an instruction def executes
				// cannot be dominated by def (except transfers in fn.Recover). Pre-marking those
				// bits in doneByVal avoids O(T) dominance rejections at each use of def.
				if !reach.hasCycle {
					if v, ok := ins.(ssa.Value); ok {
						if n := g.nodes[v]; n != nil && nodeMask[n.find()] != nil {
							d := allocDone(v)
							if recoverMask == nil {
								for k := 0; k < tWords; k++ {
									m := curU[k] | curS[k]
									d.unsynced[k] |= m
									d.synced[k] |= m
								}
							} else {
								for k := 0; k < tWords; k++ {
									m := (curU[k] | curS[k]) &^ recoverMask[k]
									d.unsynced[k] |= m
									d.synced[k] |= m
								}
							}
						}
					}
				}
				if instrJoinKill != nil {
					if km := instrJoinKill[ins]; km != nil {
						for k := 0; k < tWords; k++ {
							curU[k] &^= km[k]
							curS[k] &^= km[k]
						}
					}
				}
				if isSync(ins) {
					for k := 0; k < tWords; k++ {
						curS[k] |= curU[k]
						curU[k] = 0
					}
				}
			}
			if blockHasSeeds[bi] {
				if seeds := instrSeeds[ins]; len(seeds) > 0 {
					for _, ti := range seeds {
						curU[ti/64] |= uint64(1) << (uint(ti) & 63)
					}
					active = true
				}
			}
		}

		if !active || len(b.Succs) == 0 || len(b.Instrs) == 0 {
			continue
		}

		// Check successor *ssa.Phi edges.
		term := lastInstr(b)
		var ifKill []uint64
		var ifNegated bool
		if ifJoinKill != nil && ifJoinKill[bi] != nil {
			if iff, ok := term.(*ssa.If); ok {
				ifKill = ifJoinKill[bi]
				_, ifNegated = unwrapBoolCond(iff.Cond)
			}
		}
		for si, succ := range b.Succs {
			if succ == nil || len(succ.Instrs) == 0 {
				continue
			}
			if _, ok := succ.Instrs[0].(*ssa.Phi); !ok {
				continue
			}
			edgeU, edgeS := curU, curS
			if ifKill != nil && (si == 0) != ifNegated {
				for k := 0; k < tWords; k++ {
					outU[k] = curU[k] &^ ifKill[k]
					outS[k] = curS[k] &^ ifKill[k]
				}
				edgeU, edgeS = outU, outS
			}
			for pi, pred := range succ.Preds {
				if pred != b {
					continue
				}
				for _, ins := range succ.Instrs {
					phi, ok := ins.(*ssa.Phi)
					if !ok {
						break
					}
					if pi < len(phi.Edges) && phi.Edges[pi] != nil {
						recordOperand(phi.Edges[pi], phi, term, edgeU, edgeS)
					}
				}
			}
		}
	}

	return df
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

type use struct {
	at     ssa.Instruction
	pos    token.Pos
	synced bool
}

// useAfter finds a use of w that can execute after s without w being redefined first. It prefers a
// path with no synchronisation (channel receive, select, WaitGroup.Wait, Lock) between s and the use;
// if every such use is preceded by synchronisation, the returned use has synced set. A join (see
// forkjoin.go) hands the moved memory back, so paths stop there like at a redefinition.
func useAfter(s ssa.Instruction, cb *ssa.BasicBlock, w ssa.Value, joins map[ssa.Instruction]bool) (use, bool) {
	return useAfterForGraph(nil, s, cb, w, joins, nil)
}

func hasReachableReferrer(g *graph, s ssa.Instruction, cb *ssa.BasicBlock, w ssa.Value, reachMask []bool) bool {
	refs := w.Referrers()
	if refs == nil {
		return true
	}
	if len(*refs) == 0 {
		return false
	}
	sBlock := s.Block()
	sIdx := g.idxOf(s)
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
					if blockInMask(reachMask, pred) {
						return true
					}
				} else if pred == sBlock || blockInMask(reachMask, pred) {
					return true
				}
			}
			continue
		}
		rb := ref.Block()
		if cb != nil {
			if blockInMask(reachMask, rb) {
				return true
			}
		} else if blockInMask(reachMask, rb) || (rb == sBlock && g.idxOf(ref) > sIdx) {
			return true
		}
	}
	return false
}

func useAfterForGraph(g *graph, s ssa.Instruction, cb *ssa.BasicBlock, w ssa.Value, joins map[ssa.Instruction]bool, reachMask []bool) (use, bool) {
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
				return use{}, false
			}
		} else if def != s && !g.dominates(def, s) {
			return use{}, false
		}
	}
	if reachMask != nil && !hasReachableReferrer(g, s, cb, w, reachMask) {
		return use{}, false
	}

	var found *use
	var visited []uint8
	var visitedFallback map[*ssa.BasicBlock]uint8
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
		if visitedFallback == nil {
			visitedFallback = map[*ssa.BasicBlock]uint8{}
		}
		if visitedFallback[b]&bit != 0 {
			return false
		}
		visitedFallback[b] |= bit
		return true
	}

	type item struct {
		b      *ssa.BasicBlock
		from   int
		synced bool
	}
	var qBuf [16]item
	queue := qBuf[:0]
	if cb != nil {
		queue = append(queue, item{cb, 0, false})
	} else {
		queue = append(queue, item{s.Block(), g.idxOf(s) + 1, false})
	}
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
					u := use{at: ins, pos: posOfWithGraph(g, ins, s), synced: synced}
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
		for si, succ := range it.b.Succs {
			if iff, ok := lastInstr(it.b).(*ssa.If); ok && joins[iff] {
				_, negated := unwrapBoolCond(iff.Cond)
				if (si == 0) != negated {
					continue
				}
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
			if markVisited(succ, synced) {
				queue = append(queue, item{succ, 0, synced})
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

// reachableWithoutKill reports whether target can execute after start along some CFG path that
// does not execute kill first. When kill is a heap *ssa.Alloc, executing kill allocates a fresh
// cell, so subsequent stores to kill do not mutate the earlier cell instance.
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

// finalCells returns the captured variable cells (heap Allocs, and Phis selecting exclusively
// among such heap Allocs, such as Go 1.22+ 3-clause per-iteration loop cells) that hold a
// shareable value and are never written on the same cell instance after a closure captures them.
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
				if ptr, ok := x.Type().Underlying().(*types.Pointer); ok && st.cls.Shareable(ptr.Elem()) {
					cand[x] = true
				}
			case *ssa.Phi:
				if ptr, ok := x.Type().Underlying().(*types.Pointer); ok && len(x.Edges) > 0 && st.cls.Shareable(ptr.Elem()) {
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
				// The variable's address goes somewhere that may write through it.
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
				if !ok || sp.fn != mc || sp.repeated || usedAsArg(r, mc, sp.arg) {
					return false
				}
			}
		}
	}
	return seen
}
