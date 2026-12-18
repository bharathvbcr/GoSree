package ownership

import (
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/ssa"
)

// freezeInfo holds the O(V + E) construction-phase freeze analysis results for one SSA function:
// Pony-style implicit recover regions combined with Polonius-style exit-liveness over the SSA CFG.
type freezeInfo struct {
	g *graph
	// numRegions is the number of distinct Steensgaard regions participating in transfers.
	numRegions int
	// words is ceil(numRegions / 64), the number of uint64 words per bitvector.
	words int
	// transferRegion maps each transfer index in g.transfers to its region ID (0..numRegions-1),
	// or -1 if the transfer value has no Steensgaard node.
	transferRegion []int
	// disqualified has bit r set when region r cannot be promoted from iso to frozen val
	// (e.g. foreign mutable provenance, mutable escape, mutable return, reflection, unsafe.Pointer).
	disqualified []uint64
	// readOnlyTransfer[i] is true when g.transfers[i] is a proven read-only concurrent consumer.
	readOnlyTransfer []bool
	// regionHasMutableTransfer has bit r set if any transfer touching region r is not read-only.
	regionHasMutableTransfer []uint64
	// liveWriteOut[b.Index] is the bitvector of regions with a real write reachable strictly after
	// block b (backward Polonius exit-liveness over the SSA CFG).
	liveWriteOut [][]uint64
	// blockWrites[b.Index] lists the real write instructions in block b and the region mask each writes.
	blockWrites [][]instrRegionMask
	// deferWrites[d] is the bitmask of regions written or mutably escaped by deferred call d.
	deferWrites map[*ssa.Defer][]uint64
}

type instrRegionMask struct {
	ins  ssa.Instruction
	idx  int
	mask []uint64
}

func newBitvec(words int) []uint64 {
	return make([]uint64, words)
}

func setBit(bv []uint64, bit int) {
	bv[bit>>6] |= 1 << (uint(bit) & 63)
}

func hasBit(bv []uint64, bit int) bool {
	return (bv[bit>>6] & (1 << (uint(bit) & 63))) != 0
}

func orBitvec(dst, src []uint64) bool {
	changed := false
	for i := range dst {
		next := dst[i] | src[i]
		if next != dst[i] {
			dst[i] = next
			changed = true
		}
	}
	return changed
}

// freezeInfoFor returns the cached construction-phase freeze analysis for g, computing it once
// per function in O(V + E) time using bitvector dataflow.
func (st *state) freezeInfoFor(g *graph) *freezeInfo {
	if g == nil || g.fn == nil || len(g.transfers) == 0 {
		return nil
	}
	if st.freezeCache == nil {
		st.freezeCache = map[*ssa.Function]*freezeInfo{}
	}
	if fi, ok := st.freezeCache[g.fn]; ok {
		return fi
	}
	fi := st.computeFreezeInfo(g)
	st.freezeCache[g.fn] = fi
	return fi
}

func (st *state) computeFreezeInfo(g *graph) *freezeInfo {
	fn := g.fn
	nBlocks := len(fn.Blocks)
	if nBlocks == 0 || len(g.transfers) == 0 {
		return nil
	}

	// 1. Assign compact region IDs to each distinct Steensgaard region root used in g.transfers.
	rootToID := map[*node]int{}
	transferRegion := make([]int, len(g.transfers))
	var regionRoots []*node
	var regionNodes []map[*node]bool

	for i, t := range g.transfers {
		n := g.val(t.v)
		if n == nil {
			transferRegion[i] = -1
			continue
		}
		root := n.find()
		id, ok := rootToID[root]
		if !ok {
			id = len(regionRoots)
			rootToID[root] = id
			regionRoots = append(regionRoots, root)
			regionNodes = append(regionNodes, g.region(root))
		}
		transferRegion[i] = id
	}

	numRegions := len(regionRoots)
	if numRegions == 0 {
		return nil
	}
	words := (numRegions + 63) / 64

	fi := &freezeInfo{
		g:                        g,
		numRegions:               numRegions,
		words:                    words,
		transferRegion:           transferRegion,
		disqualified:             newBitvec(words),
		readOnlyTransfer:         make([]bool, len(g.transfers)),
		regionHasMutableTransfer: newBitvec(words),
		liveWriteOut:             make([][]uint64, nBlocks),
		blockWrites:              make([][]instrRegionMask, nBlocks),
	}

	// Map every canonical *node in any transfer region to its region bitmask.
	nodeMask := map[*node][]uint64{}
	for r, reg := range regionNodes {
		for c := range reg {
			m := nodeMask[c]
			if m == nil {
				m = newBitvec(words)
				nodeMask[c] = m
			}
			setBit(m, r)
		}
	}

	// 2. Classify each transfer as a proven read-only consumer or potentially mutable.
	// Also record which transfer instructions have every transfer proven read-only so we do not
	// mistake goStmt/call's synthetic evWrite on the transfer instruction itself for a real write
	// across overlapping regions (e.g. go worker(cfg) followed by go func() { _ = cfg.Host }()).
	instrAllReadOnly := map[ssa.Instruction]bool{}
	for i, t := range g.transfers {
		r := transferRegion[i]
		if r < 0 {
			continue
		}
		ro := st.isReadOnlyConsumer(g, t, regionNodes[r])
		fi.readOnlyTransfer[i] = ro
		if ro {
			if _, seen := instrAllReadOnly[t.instr]; !seen {
				instrAllReadOnly[t.instr] = true
			}
		} else {
			instrAllReadOnly[t.instr] = false
			setBit(fi.regionHasMutableTransfer, r)
		}
	}

	// 3. Single O(V) pass over fn's instructions to detect hard disqualifiers:
	//    - unsafe.Pointer conversions or values
	//    - reflect.Value.Set* / UnsafeAddr / UnsafePointer / NewAt
	var opBuf [8]*ssa.Value
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			if isReflectMutation(ins) {
				// Dynamic reflection can alias and mutate any local allocation through reflect.Value;
				// conservatively disqualify every region in this function.
				for r := range numRegions {
					setBit(fi.disqualified, r)
				}
				continue
			}
			if isUnsafePointerOp(ins) {
				if v, ok := ins.(ssa.Value); ok {
					if vn := g.val(v); vn != nil {
						if m := nodeMask[vn.find()]; m != nil {
							orBitvec(fi.disqualified, m)
						}
					}
				}
				for _, op := range ins.Operands(opBuf[:0]) {
					if op == nil || *op == nil {
						continue
					}
					if on := g.val(*op); on != nil {
						if m := nodeMask[on.find()]; m != nil {
							orBitvec(fi.disqualified, m)
						}
					}
				}
			}
		}
	}

	// 4. Inspect events of each region to collect disqualifiers (foreign mutable provenance,
	//    mutable escapes, mutable returns) and per-block real write sets.
	genWrite := make([][]uint64, nBlocks)
	for i := range genWrite {
		genWrite[i] = newBitvec(words)
		fi.liveWriteOut[i] = newBitvec(words)
	}
	// Map (block, instr) -> write bitmask for deduplicating writes per instruction.
	instrWriteMask := map[ssa.Instruction][]uint64{}

	for r, reg := range regionNodes {
		for c := range reg {
			for _, e := range c.events {
				switch e.kind {
				case evForeign:
					if e.frozen {
						continue
					}
					if e.global != nil && st.isInitOnlyImmutableGlobal(e.global) {
						continue
					}
					// Foreign mutable provenance disqualifies freeze promotion.
					setBit(fi.disqualified, r)
				case evEscape:
					if e.global != nil && st.isInitOnlyImmutableGlobal(e.global) {
						continue
					}
					if g.formatsOnly(e, reg) {
						continue
					}
					setBit(fi.disqualified, r)
				case evReturn:
					// A value returned to a caller while concurrently shared can be mutated by the
					// caller; disqualify freeze promotion conservatively.
					setBit(fi.disqualified, r)
				case evWrite:
					if e.instr == nil {
						setBit(fi.disqualified, r)
						continue
					}
					// Ignore synthetic evWrite added by goStmt/call on a proven read-only transfer.
					if instrAllReadOnly[e.instr] {
						continue
					}
					if d, isDefer := e.instr.(*ssa.Defer); isDefer {
						if fi.deferWrites == nil {
							fi.deferWrites = map[*ssa.Defer][]uint64{}
						}
						dm := fi.deferWrites[d]
						if dm == nil {
							dm = newBitvec(words)
							fi.deferWrites[d] = dm
						}
						setBit(dm, r)
						continue
					}
					b := e.instr.Block()
					if b == nil || b.Index < 0 || b.Index >= nBlocks {
						setBit(fi.disqualified, r)
						continue
					}
					setBit(genWrite[b.Index], r)
					wm := instrWriteMask[e.instr]
					if wm == nil {
						wm = newBitvec(words)
						instrWriteMask[e.instr] = wm
					}
					setBit(wm, r)
				}
			}
		}
	}

	// Build sorted per-block write lists in O(V).
	for _, b := range fn.Blocks {
		bi := b.Index
		if bi < 0 || bi >= nBlocks {
			continue
		}
		for idx, ins := range b.Instrs {
			if wm := instrWriteMask[ins]; wm != nil {
				fi.blockWrites[bi] = append(fi.blockWrites[bi], instrRegionMask{ins: ins, idx: idx, mask: wm})
			}
		}
	}

	// 5. O(V + E) Polonius-style backward bitvector exit-liveness over fn.Blocks:
	//    liveWriteOut[b] = union_{s in b.Succs} liveWriteIn[s]
	//    liveWriteIn[b]  = genWrite[b] | liveWriteOut[b]
	liveWriteIn := make([][]uint64, nBlocks)
	for i := range liveWriteIn {
		liveWriteIn[i] = newBitvec(words)
		copy(liveWriteIn[i], genWrite[i])
	}
	inQueue := make([]bool, nBlocks)
	queue := make([]int, 0, nBlocks)
	// Seed worklist in reverse block order (roughly post-order for fast convergence).
	for i := nBlocks - 1; i >= 0; i-- {
		inQueue[i] = true
		queue = append(queue, i)
	}
	for head := 0; head < len(queue); head++ {
		bi := queue[head]
		inQueue[bi] = false
		b := fn.Blocks[bi]
		changed := false
		for _, succ := range b.Succs {
			si := succ.Index
			if si < 0 || si >= nBlocks {
				continue
			}
			if orBitvec(fi.liveWriteOut[bi], liveWriteIn[si]) {
				changed = true
			}
		}
		if changed {
			if orBitvec(liveWriteIn[bi], fi.liveWriteOut[bi]) {
				for _, pred := range b.Preds {
					pi := pred.Index
					if pi >= 0 && pi < nBlocks && !inQueue[pi] {
						inQueue[pi] = true
						queue = append(queue, pi)
					}
				}
			}
		}
	}

	return fi
}

// isFrozenTransfer reports whether transfer t (at index tIdx in g.transfers) is proven to promote
// its isolated construction-phase region to deeply frozen val (imm) with no live mutable aliases
// or writes surviving past publication.
func (st *state) isFrozenTransfer(g *graph, t transfer, tIdx int) bool {
	fi := st.freezeInfoFor(g)
	if fi == nil || tIdx < 0 || tIdx >= len(fi.transferRegion) {
		return false
	}
	r := fi.transferRegion[tIdx]
	if r < 0 {
		return false
	}
	if hasBit(fi.disqualified, r) {
		return false
	}
	if hasBit(fi.regionHasMutableTransfer, r) {
		return false
	}
	// Check deferred writes registered before or at the transfer.
	if len(fi.deferWrites) > 0 {
		for _, dm := range fi.deferWrites {
			if hasBit(dm, r) {
				return false
			}
		}
	}
	// Check Polonius exit-liveness: is any real write to region r reachable after t?
	if !fi.writeReachableAfter(t, r) {
		return true
	}
	// If a write is reachable after t, check if every such write is strictly behind a verified
	// fork-join for t (e.g. parent reads concurrently with goroutine, joins via <-ch or wg.Wait,
	// and only mutates after the join).
	joins := st.joins(g, t)
	if len(joins) == 0 {
		return false
	}
	return !fi.writeReachableBeforeJoin(t, r, joins)
}

// writeReachableAfter checks in O(writes in block) + O(1) bitvector lookup whether any real write
// to region r can execute after transfer t.
func (fi *freezeInfo) writeReachableAfter(t transfer, r int) bool {
	if t.caseBlock != nil {
		bi := t.caseBlock.Index
		if bi < 0 || bi >= len(fi.liveWriteOut) {
			return true
		}
		for _, w := range fi.blockWrites[bi] {
			if hasBit(w.mask, r) {
				return true
			}
		}
		return hasBit(fi.liveWriteOut[bi], r)
	}
	b := t.instr.Block()
	if b == nil || b.Index < 0 || b.Index >= len(fi.liveWriteOut) {
		return true
	}
	bi := b.Index
	tIdx := fi.g.idxOf(t.instr)
	for _, w := range fi.blockWrites[bi] {
		if w.idx > tIdx && hasBit(w.mask, r) {
			return true
		}
	}
	return hasBit(fi.liveWriteOut[bi], r)
}

// writeReachableBeforeJoin reports whether any real write to region r is reachable after transfer t
// along a CFG path that does not first pass through a verified fork-join instruction in joins.
func (fi *freezeInfo) writeReachableBeforeJoin(t transfer, r int, joins map[ssa.Instruction]bool) bool {
	fn := fi.g.fn
	nBlocks := len(fn.Blocks)
	visited := make([]bool, nBlocks)
	type item struct {
		b    *ssa.BasicBlock
		from int
	}
	var qBuf [16]item
	queue := qBuf[:0]
	if t.caseBlock != nil {
		queue = append(queue, item{t.caseBlock, 0})
	} else {
		queue = append(queue, item{t.instr.Block(), fi.g.idxOf(t.instr) + 1})
	}
	for len(queue) > 0 {
		it := queue[0]
		queue = queue[1:]
		bi := it.b.Index
		// Check writes and joins in order within it.b starting from it.from.
		wPos := 0
		bw := fi.blockWrites[bi]
		for wPos < len(bw) && bw[wPos].idx < it.from {
			wPos++
		}
		killed := false
		for i := it.from; i < len(it.b.Instrs); i++ {
			ins := it.b.Instrs[i]
			if wPos < len(bw) && bw[wPos].idx == i {
				if hasBit(bw[wPos].mask, r) {
					return true
				}
				wPos++
			}
			if joins[ins] {
				if _, isIf := ins.(*ssa.If); !isIf {
					killed = true
					break
				}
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
			siIdx := succ.Index
			if siIdx >= 0 && siIdx < nBlocks && !visited[siIdx] {
				visited[siIdx] = true
				queue = append(queue, item{succ, 0})
			}
		}
	}
	return false
}

// isReadOnlyConsumer reports whether transfer t is a proven read-only concurrent consumer of
// memory in region reg. Channel sends, //gosree:iso moves, cap.Move, sync.Pool.Put, and any
// goroutine or handler that may write or leak reg return false (preserving C1 and C2 soundness).
func (st *state) isReadOnlyConsumer(g *graph, t transfer, reg map[*node]bool) bool {
	// C2 guardrail: channel sends may hand a mutable reference to a writer goroutine.
	switch t.instr.(type) {
	case *ssa.Send, *ssa.Select:
		return false
	}
	// Explicit moves (cap.Move, //gosree:iso) or non-freezing containers (sync.Pool, sync.Map, context.WithValue).
	if t.what == "moved by cap.Move" || strings.HasPrefix(t.what, "passed to owned parameter ") || isCapContractTransferWhat(t.what) {
		return false
	}

	// Goroutine spawn: go f(args...) or go func(){...}()
	if goIns, ok := t.instr.(*ssa.Go); ok {
		cc := goIns.Common()
		if cc.IsInvoke() {
			return false
		}
		switch t.what {
		case "captured by a goroutine":
			if mc, ok := t.v.(*ssa.MakeClosure); ok {
				return st.closureReadsOnly(g, mc, reg)
			}
			targets, rest := callTargets(cc.Value)
			if len(rest) > 0 || len(targets) == 0 {
				return false
			}
			for _, tgt := range targets {
				if tgt.mc == nil || !st.closureReadsOnly(g, tgt.mc, reg) {
					return false
				}
			}
			return true
		case "passed to a goroutine":
			callee := cc.StaticCallee()
			if callee == nil || len(callee.Blocks) == 0 {
				return false
			}
			sum := st.summary(callee)
			if sum.pessimistic {
				return false
			}
			if t.index < 0 || t.index >= len(callee.Params) {
				return false
			}
			if sum.writes(t.index) || sum.leaks(t.index) || sum.isIso(t.index) {
				return false
			}
			return true
		default:
			return false
		}
	}

	// Callback spawners (http.HandleFunc, http.Handle, time.AfterFunc, wg.Go, errgroup.Go, etc.)
	if sp, ok := spawnOf(t.instr); ok && sp.fn == t.v {
		if mc, ok := t.v.(*ssa.MakeClosure); ok {
			return st.closureReadsOnly(g, mc, reg)
		}
		if sp.repeated {
			// Repeated handler registration (e.g. http.Handle("/", srv) where srv implements http.Handler).
			roots := handlerRoots(st.ssa.Pkg.Prog, sp)
			if len(roots) == 0 {
				return false
			}
			for _, h := range roots {
				if h.fn == nil || len(h.fn.Blocks) == 0 {
					return false
				}
				sum := st.summary(h.fn)
				if sum.pessimistic {
					return false
				}
				for rootVal := range h.roots {
					switch rv := rootVal.(type) {
					case *ssa.Parameter:
						idx := -1
						for i, p := range h.fn.Params {
							if p == rv {
								idx = i
								break
							}
						}
						if idx < 0 || sum.writes(idx) || sum.leaks(idx) {
							return false
						}
					case *ssa.FreeVar:
						idx := -1
						for j, fv := range h.fn.FreeVars {
							if fv == rv {
								idx = j
								break
							}
						}
						if idx < 0 || sum.writesFree(idx) || sum.freeLeaks(idx) {
							return false
						}
					default:
						return false
					}
				}
			}
			return true
		}
		// One-shot callback spawner passed a function value / closure variable.
		targets, rest := callTargets(t.v)
		if len(rest) > 0 || len(targets) == 0 {
			return false
		}
		for _, tgt := range targets {
			if tgt.mc == nil || !st.closureReadsOnly(g, tgt.mc, reg) {
				return false
			}
		}
		return true
	}

	return false
}

// closureReadsOnly reports whether closure mc only reads every captured variable belonging to reg
// (never writes it, never leaks or moves it mutably).
func (st *state) closureReadsOnly(g *graph, mc *ssa.MakeClosure, reg map[*node]bool) bool {
	childFn, ok := mc.Fn.(*ssa.Function)
	if !ok || childFn == nil {
		return false
	}
	sum := st.summary(childFn)
	if sum.pessimistic {
		return false
	}
	// If this is a bound method wrapper, check that the underlying method has a body or valid summary.
	if isBoundMethodWrapper(childFn) {
		if m := methodBehind(childFn); m == nil {
			return false
		}
	} else if len(childFn.Blocks) == 0 {
		return false
	}
	for j, b := range mc.Bindings {
		bn := g.val(b)
		if bn == nil || !reg[bn.find()] {
			continue
		}
		if sum.writesFree(j) || sum.freeLeaks(j) {
			return false
		}
	}
	return true
}

// isUnsafePointerOp reports whether ins performs an unsafe.Pointer conversion or calls into unsafe.
func isUnsafePointerOp(ins ssa.Instruction) bool {
	// go/ssa uses types.Typ[types.UnsafePointer] internally for map/string *ssa.Range iterators.
	switch ins.(type) {
	case *ssa.Range, *ssa.Next:
		return false
	}
	if v, ok := ins.(ssa.Value); ok && v.Type() != nil {
		if b, ok := types.Unalias(v.Type()).Underlying().(*types.Basic); ok && b.Kind() == types.UnsafePointer {
			return true
		}
	}
	switch x := ins.(type) {
	case *ssa.Convert:
		if x.X != nil && x.X.Type() != nil {
			if b, ok := types.Unalias(x.X.Type()).Underlying().(*types.Basic); ok && b.Kind() == types.UnsafePointer {
				return true
			}
		}
	case ssa.CallInstruction:
		cc := x.Common()
		if callee := cc.StaticCallee(); callee != nil {
			if obj, ok := callee.Object().(*types.Func); ok && obj.Pkg() != nil && obj.Pkg().Path() == "unsafe" {
				return true
			}
		}
	}
	return false
}

// isReflectMutation reports whether ins calls a dynamic reflect mutation method
// (reflect.Value.Set*, UnsafeAddr, UnsafePointer, NewAt).
func isReflectMutation(ins ssa.Instruction) bool {
	c, ok := ins.(ssa.CallInstruction)
	if !ok {
		return false
	}
	callee := c.Common().StaticCallee()
	if callee == nil {
		return false
	}
	obj, ok := callee.Object().(*types.Func)
	if !ok || obj.Pkg() == nil || obj.Pkg().Path() != "reflect" {
		return false
	}
	name := obj.Name()
	return strings.HasPrefix(name, "Set") || name == "UnsafeAddr" || name == "UnsafePointer" || name == "NewAt"
}

// computeFrozenResults computes summary.frozenResult for functions in this package after
// summaries and global mutations are known, so exported constructors and getters returning
// deeply frozen val graphs preserve val capability across package boundaries.
func (st *state) computeFrozenResults(fns []*ssa.Function) {
	isMain := st.ssa != nil && st.ssa.Pkg != nil && st.ssa.Pkg.Pkg != nil && st.ssa.Pkg.Pkg.Name() == "main"
	for _, fn := range fns {
		if len(fn.Blocks) == 0 || fn.Signature == nil || fn.Signature.Results() == nil {
			continue
		}
		s := st.sums[fn]
		if s == nil || s.pessimistic {
			continue
		}
		nRes := fn.Signature.Results().Len()
		if nRes == 0 {
			continue
		}
		exported := fn.Parent() == nil && token.IsExported(fn.Name()) && !isMain
		var rets []*ssa.Return
		for _, b := range fn.Blocks {
			if len(b.Instrs) == 0 {
				continue
			}
			if ret, ok := b.Instrs[len(b.Instrs)-1].(*ssa.Return); ok {
				rets = append(rets, ret)
			}
		}
		if len(rets) == 0 {
			continue
		}
		var frozenRes []bool
		for k := range nRes {
			resType := fn.Signature.Results().At(k).Type()
			if st.cls.Shareable(resType) {
				continue
			}
			if exported && !st.isExternallyImmutableType(resType, map[types.Type]bool{}) {
				continue
			}
			allFrozen := true
			for _, ret := range rets {
				if k >= len(ret.Results) || !st.returnValIsFrozen(fn, ret.Results[k], k, s) {
					allFrozen = false
					break
				}
			}
			if allFrozen {
				if frozenRes == nil {
					frozenRes = make([]bool, nRes)
				}
				frozenRes[k] = true
			}
		}
		if frozenRes != nil {
			s.frozenResult = frozenRes
		}
	}
}

func (st *state) returnValIsFrozen(fn *ssa.Function, v ssa.Value, k int, s *summary) bool {
	if v == nil {
		return false
	}
	if _, isConst := v.(*ssa.Const); isConst {
		return true
	}
	if st.directInitOnlyGlobal(v) {
		return true
	}
	if c, ok := v.(*ssa.Call); ok && !c.Common().IsInvoke() {
		if callee := c.Common().StaticCallee(); callee != nil {
			if st.summary(callee).isFrozenResult(0) {
				return true
			}
		}
	}
	if ext, ok := v.(*ssa.Extract); ok {
		if c, ok := ext.Tuple.(*ssa.Call); ok && !c.Common().IsInvoke() {
			if callee := c.Common().StaticCallee(); callee != nil {
				if st.summary(callee).isFrozenResult(ext.Index) {
					return true
				}
			}
		}
	}
	// A fresh constructor result whose type cannot be mutated by external callers is frozen val.
	if s.isFreshResult(k) && st.isExternallyImmutableType(v.Type(), map[types.Type]bool{}) {
		return true
	}
	return false
}

// returnEventExternallyImmutable reports whether an evReturn event only returns values whose
// types cannot be mutated by external callers.
func (st *state) returnEventExternallyImmutable(e event) bool {
	ret, ok := e.instr.(*ssa.Return)
	if !ok || len(ret.Results) == 0 {
		return false
	}
	for _, r := range ret.Results {
		if r == nil || st.cls.Shareable(r.Type()) {
			continue
		}
		if !st.isExternallyImmutableType(r.Type(), map[types.Type]bool{}) {
			return false
		}
	}
	return true
}

// isExternallyImmutableType reports whether a value of type t cannot be mutated by code outside
// this package (all fields unexported and no exported mutating methods on named types in this
// package, or already Shareable).
func (st *state) isExternallyImmutableType(t types.Type, seen map[types.Type]bool) bool {
	if t == nil {
		return false
	}
	t = types.Unalias(t)
	if seen[t] {
		return true
	}
	seen[t] = true
	if st.cls.Shareable(t) {
		return true
	}
	switch u := t.Underlying().(type) {
	case *types.Pointer:
		elem := types.Unalias(u.Elem())
		named, ok := elem.(*types.Named)
		if !ok {
			return false
		}
		tn := named.Origin().Obj()
		if tn.Pkg() != st.pass.Pkg {
			var ff FreezeFact
			return st.pass.ImportObjectFact(tn, &ff) && ff.Frozen
		}
		return st.namedStructUnexportedReadOnly(named, seen)
	case *types.Struct:
		if named, ok := t.(*types.Named); ok {
			tn := named.Origin().Obj()
			if tn.Pkg() != st.pass.Pkg {
				var ff FreezeFact
				return st.pass.ImportObjectFact(tn, &ff) && ff.Frozen
			}
			return st.namedStructUnexportedReadOnly(named, seen)
		}
		return false
	}
	return false
}

// namedStructUnexportedReadOnly reports whether a named struct defined in this package has only
// unexported fields and no exported method that writes its receiver.
func (st *state) namedStructUnexportedReadOnly(named *types.Named, seen map[types.Type]bool) bool {
	s, ok := named.Underlying().(*types.Struct)
	if !ok {
		return false
	}
	for f := range s.Fields() {
		if f.Exported() {
			return false
		}
	}
	// Check every exported method on *named / named: none may write the receiver.
	for i := range named.NumMethods() {
		m := named.Method(i)
		if !m.Exported() {
			continue
		}
		if st.ssa == nil || st.ssa.Pkg == nil || st.ssa.Pkg.Prog == nil {
			return false
		}
		fn := st.ssa.Pkg.Prog.FuncValue(m)
		if fn == nil {
			return false
		}
		sum := st.summary(fn)
		if sum.pessimistic || sum.writes(0) {
			return false
		}
	}
	return true
}
