package ownership

import (
	"go/token"
	"go/types"
	"math"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// naturalLoop represents a single-header natural loop in an SSA function.
type naturalLoop struct {
	header     *ssa.BasicBlock
	bodySucc   *ssa.BasicBlock // unique header successor inside the loop (if any)
	exitSucc   *ssa.BasicBlock // unique header successor outside the loop (if any)
	bodyBlocks map[*ssa.BasicBlock]bool
}

// countedLoop describes a natural loop with a strictly monotonic, non-wrapping induction variable.
type countedLoop struct {
	lp        *naturalLoop
	header    *ssa.BasicBlock
	bodySucc  *ssa.BasicBlock
	phi       *ssa.Phi
	stride    int64
	hasConst  bool
	constTrip int64
	tripVal   ssa.Value // symbolic trip count when init == 0, stride == 1, cond is phi < tripVal
}

// findNaturalLoops returns all natural loops in fn identified by dominator-tree backedges.
func findNaturalLoops(fn *ssa.Function) []*naturalLoop {
	if fn == nil || len(fn.Blocks) == 0 {
		return nil
	}
	byHeader := map[*ssa.BasicBlock][]*ssa.BasicBlock{}
	for _, b := range fn.Blocks {
		for _, succ := range b.Succs {
			if succ.Dominates(b) {
				byHeader[succ] = append(byHeader[succ], b)
			}
		}
	}
	if len(byHeader) == 0 {
		return nil
	}
	loops := make([]*naturalLoop, 0, len(byHeader))
	for hdr, latches := range byHeader {
		body := map[*ssa.BasicBlock]bool{hdr: true}
		stack := make([]*ssa.BasicBlock, 0, len(latches))
		for _, l := range latches {
			if !body[l] {
				body[l] = true
				stack = append(stack, l)
			}
		}
		for len(stack) > 0 {
			cur := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			for _, pred := range cur.Preds {
				if !body[pred] {
					body[pred] = true
					stack = append(stack, pred)
				}
			}
		}
		lp := &naturalLoop{
			header:     hdr,
			bodyBlocks: body,
		}
		if len(hdr.Succs) == 2 {
			in0, in1 := body[hdr.Succs[0]], body[hdr.Succs[1]]
			if in0 && !in1 {
				lp.bodySucc = hdr.Succs[0]
				lp.exitSucc = hdr.Succs[1]
			} else if in1 && !in0 {
				lp.bodySucc = hdr.Succs[1]
				lp.exitSucc = hdr.Succs[0]
			}
		}
		loops = append(loops, lp)
	}
	return loops
}

// innermostNaturalLoop returns the smallest natural loop in fn containing ins.
func innermostNaturalLoop(fn *ssa.Function, ins ssa.Instruction) *naturalLoop {
	if fn == nil || ins == nil || ins.Block() == nil {
		return nil
	}
	blk := ins.Block()
	var best *naturalLoop
	for _, lp := range findNaturalLoops(fn) {
		if !lp.bodyBlocks[blk] {
			continue
		}
		if best == nil || len(lp.bodyBlocks) < len(best.bodyBlocks) {
			best = lp
		}
	}
	return best
}

// innermostCountedLoop returns the counted-loop description for the innermost natural loop
// containing ins, or nil if ins is not in a provably monotonic, non-wrapping counted loop.
func innermostCountedLoop(fn *ssa.Function, ins ssa.Instruction) *countedLoop {
	lp := innermostNaturalLoop(fn, ins)
	if lp == nil {
		return nil
	}
	return analyzeCountedLoop(lp)
}

func intBounds(t types.Type) (minV, maxV int64, ok bool) {
	b, ok := t.Underlying().(*types.Basic)
	if !ok || (b.Info()&types.IsInteger) == 0 {
		return 0, 0, false
	}
	switch b.Kind() {
	case types.Int8:
		return math.MinInt8, math.MaxInt8, true
	case types.Int16:
		return math.MinInt16, math.MaxInt16, true
	case types.Int32, types.Int:
		// Use 32-bit bounds for int to be sound on both 32-bit and 64-bit targets.
		return math.MinInt32, math.MaxInt32, true
	case types.Int64:
		return math.MinInt64, math.MaxInt64, true
	case types.Uint8:
		return 0, math.MaxUint8, true
	case types.Uint16:
		return 0, math.MaxUint16, true
	case types.Uint32, types.Uint, types.Uintptr:
		return 0, math.MaxUint32, true
	case types.Uint64:
		return 0, math.MaxInt64, true
	}
	return 0, 0, false
}

func invertCmp(op token.Token) (token.Token, bool) {
	switch op {
	case token.LSS:
		return token.GEQ, true
	case token.LEQ:
		return token.GTR, true
	case token.GTR:
		return token.LEQ, true
	case token.GEQ:
		return token.LSS, true
	case token.EQL:
		return token.NEQ, true
	case token.NEQ:
		return token.EQL, true
	}
	return token.ILLEGAL, false
}

func swapCmp(op token.Token) (token.Token, bool) {
	switch op {
	case token.LSS:
		return token.GTR, true
	case token.LEQ:
		return token.GEQ, true
	case token.GTR:
		return token.LSS, true
	case token.GEQ:
		return token.LEQ, true
	case token.EQL, token.NEQ:
		return op, true
	}
	return token.ILLEGAL, false
}

func isLoopInvariant(v ssa.Value, lp *naturalLoop) bool {
	switch x := v.(type) {
	case *ssa.Const, *ssa.Parameter, *ssa.FreeVar, *ssa.Global:
		return true
	case ssa.Instruction:
		b := x.Block()
		return b != nil && !lp.bodyBlocks[b] && b.Dominates(lp.header)
	}
	return false
}

// analyzeCountedLoop checks whether lp has a strictly monotonic, non-wrapping induction variable
// controlling the header exit branch.
func analyzeCountedLoop(lp *naturalLoop) *countedLoop {
	if lp == nil || lp.bodySucc == nil || lp.exitSucc == nil {
		return nil
	}
	hdr := lp.header
	if len(hdr.Instrs) == 0 {
		return nil
	}
	iff, ok := hdr.Instrs[len(hdr.Instrs)-1].(*ssa.If)
	if !ok {
		return nil
	}
	cond, ok := iff.Cond.(*ssa.BinOp)
	if !ok {
		return nil
	}
	op := cond.Op
	enterOnTrue := hdr.Succs[0] == lp.bodySucc
	if !enterOnTrue {
		var invOK bool
		op, invOK = invertCmp(op)
		if !invOK {
			return nil
		}
	}
	var phi *ssa.Phi
	var bound ssa.Value
	var isCellPhi bool
	extractPhi := func(v ssa.Value) (*ssa.Phi, bool) {
		if p, ok := v.(*ssa.Phi); ok && p.Block() == hdr {
			return p, false
		}
		// Go 1.22+ captured 3-clause loop variable: *p where p is a *int Phi of per-iteration heap Allocs.
		if u, ok := v.(*ssa.UnOp); ok && u.Op == token.MUL {
			if p, ok := u.X.(*ssa.Phi); ok && p.Block() == hdr {
				return p, true
			}
		}
		return nil, false
	}
	if p, cell := extractPhi(cond.X); p != nil {
		phi = p
		isCellPhi = cell
		bound = cond.Y
	} else if p, cell := extractPhi(cond.Y); p != nil {
		var swOK bool
		op, swOK = swapCmp(op)
		if !swOK {
			return nil
		}
		phi = p
		isCellPhi = cell
		bound = cond.X
	} else {
		return nil
	}
	if len(phi.Edges) != 2 || len(hdr.Preds) != 2 {
		return nil
	}
	elemType := phi.Type()
	if isCellPhi {
		ptr, ok := elemType.Underlying().(*types.Pointer)
		if !ok {
			return nil
		}
		elemType = ptr.Elem()
	}
	minV, maxV, ok := intBounds(elemType)
	if !ok {
		return nil
	}
	var initVal, backVal ssa.Value
	for i, pred := range hdr.Preds {
		if lp.bodyBlocks[pred] {
			if backVal != nil {
				return nil
			}
			backVal = phi.Edges[i]
		} else {
			if initVal != nil {
				return nil
			}
			initVal = phi.Edges[i]
		}
	}
	if initVal == nil || backVal == nil {
		return nil
	}
	var isPhiVal func(ssa.Value) bool
	if isCellPhi {
		// Verify both edges are fresh *ssa.Alloc cells:
		// initAlloc stores initVal once; backAlloc (allocated in loop body) either stores
		// (*phi + stride) directly or copies *phi then increments *backAlloc + stride
		// (Go 1.22+ per-iteration loop variable lowering).
		initAlloc, ok1 := initVal.(*ssa.Alloc)
		backAlloc, ok2 := backVal.(*ssa.Alloc)
		if !ok1 || !ok2 || !lp.bodyBlocks[backAlloc.Block()] {
			return nil
		}
		initStored, ok1 := singleCellStoreVal(initAlloc)
		if !ok1 {
			return nil
		}
		// Ensure phi itself is never stored into (no reassignment in loop body).
		if cellHasStore(phi) {
			return nil
		}
		stepVal, stepBase, ok2 := backCellStepVal(backAlloc, phi)
		if !ok2 {
			return nil
		}
		initVal = initStored
		backVal = stepVal
		isPhiVal = func(v ssa.Value) bool {
			u, ok := v.(*ssa.UnOp)
			return ok && u.Op == token.MUL && u.X == stepBase
		}
	} else {
		isPhiVal = func(v ssa.Value) bool {
			return v == phi
		}
	}
	stepOp, ok := backVal.(*ssa.BinOp)
	if !ok {
		return nil
	}
	var stride int64
	switch stepOp.Op {
	case token.ADD:
		if isPhiVal(stepOp.X) {
			c, ok := constInt64(stepOp.Y)
			if !ok {
				return nil
			}
			stride = c
		} else if isPhiVal(stepOp.Y) {
			c, ok := constInt64(stepOp.X)
			if !ok {
				return nil
			}
			stride = c
		} else {
			return nil
		}
	case token.SUB:
		if !isPhiVal(stepOp.X) {
			return nil
		}
		c, ok := constInt64(stepOp.Y)
		if !ok {
			return nil
		}
		stride = -c
	default:
		return nil
	}
	if stride == 0 {
		return nil
	}
	if !isLoopInvariant(bound, lp) {
		return nil
	}

	initC, initConst := constInt64(initVal)
	boundC, boundConst := constInt64(bound)

	cl := &countedLoop{
		lp:       lp,
		header:   hdr,
		bodySucc: lp.bodySucc,
		phi:      phi,
		stride:   stride,
	}

	if initConst && boundConst {
		if stride > 0 {
			switch op {
			case token.LSS:
				if initC >= boundC {
					cl.hasConst = true
					cl.constTrip = 0
					return cl
				}
				if boundC-1 > maxV-stride {
					return nil
				}
				cl.hasConst = true
				cl.constTrip = (boundC - initC + stride - 1) / stride
				return cl
			case token.LEQ:
				if initC > boundC {
					cl.hasConst = true
					cl.constTrip = 0
					return cl
				}
				if boundC > maxV-stride {
					return nil
				}
				cl.hasConst = true
				cl.constTrip = (boundC-initC)/stride + 1
				return cl
			case token.NEQ:
				if stride != 1 || initC > boundC || boundC > maxV-1 {
					return nil
				}
				cl.hasConst = true
				cl.constTrip = boundC - initC
				return cl
			default:
				return nil
			}
		} else {
			negStride := -stride
			switch op {
			case token.GTR:
				if initC <= boundC {
					cl.hasConst = true
					cl.constTrip = 0
					return cl
				}
				if boundC+1 < minV+negStride {
					return nil
				}
				cl.hasConst = true
				cl.constTrip = (initC - boundC + negStride - 1) / negStride
				return cl
			case token.GEQ:
				if initC < boundC {
					cl.hasConst = true
					cl.constTrip = 0
					return cl
				}
				if boundC < minV+negStride {
					return nil
				}
				cl.hasConst = true
				cl.constTrip = (initC-boundC)/negStride + 1
				return cl
			case token.NEQ:
				if stride != -1 || initC < boundC || boundC < minV+1 {
					return nil
				}
				cl.hasConst = true
				cl.constTrip = initC - boundC
				return cl
			default:
				return nil
			}
		}
	}

	// Non-constant bound or init: require unit stride with strict inequality to guarantee no wrap.
	if stride == 1 && op == token.LSS {
		if initConst && initC == 0 {
			cl.tripVal = bound
		}
		return cl
	}
	if stride == -1 && op == token.GTR {
		return cl
	}
	return nil
}

// buildLoopIndexResolver returns a resolver mapping closure-local SSA index values to cl's
// monotonic induction variable when passed by value or captured via a fresh per-iteration cell.
func buildLoopIndexResolver(sp spawnSite, mc *ssa.MakeClosure, f *ssa.Function, cl *countedLoop) func(ssa.Value) (loopInduction, bool) {
	paramInd := map[*ssa.Parameter]bool{}
	for i, a := range sp.args {
		if i < len(f.Params) && a == cl.phi {
			paramInd[f.Params[i]] = true
		}
	}
	fvInd := map[*ssa.FreeVar]bool{}
	for j, b := range mc.Bindings {
		if j >= len(f.FreeVars) {
			continue
		}
		fv := f.FreeVars[j]
		if freeVarWritten(fv) {
			continue
		}
		// Go 1.22+ per-iteration cell-Phi captured directly by the closure.
		if b == cl.phi {
			fvInd[fv] = true
			continue
		}
		alloc, ok := b.(*ssa.Alloc)
		if !ok || !ssautil.Dominates(alloc, sp.ins) || reachableWithoutKill(sp.ins, sp.ins, alloc) {
			continue
		}
		if cellOnlyStoresVal(alloc, cl.phi) {
			fvInd[fv] = true
		}
	}
	if len(paramInd) == 0 && len(fvInd) == 0 {
		return nil
	}
	li := loopInduction{header: cl.header, phi: cl.phi}
	return func(v ssa.Value) (loopInduction, bool) {
		switch x := v.(type) {
		case *ssa.Parameter:
			if paramInd[x] {
				return li, true
			}
		case *ssa.UnOp:
			if x.Op == token.MUL {
				if fv, ok := x.X.(*ssa.FreeVar); ok && fvInd[fv] {
					return li, true
				}
			}
		}
		return loopInduction{}, false
	}
}

// backCellStepVal extracts the increment expression stored into backAlloc (the next-iteration
// cell of a Go 1.22+ captured loop variable). It returns (storedExpr, loadBase, ok), supporting:
//   - single store: *backAlloc = *phi + stride (loadBase = phi)
//   - Go 1.22+ two-store copy+inc: *backAlloc = *phi; *backAlloc = *backAlloc + stride (loadBase = backAlloc)
func backCellStepVal(backAlloc *ssa.Alloc, phi *ssa.Phi) (ssa.Value, ssa.Value, bool) {
	refs := backAlloc.Referrers()
	if refs == nil {
		return nil, nil, false
	}
	var stores []*ssa.Store
	for _, r := range *refs {
		if s, ok := r.(*ssa.Store); ok && s.Addr == backAlloc {
			stores = append(stores, s)
		}
	}
	if len(stores) == 1 {
		return stores[0].Val, phi, true
	}
	if len(stores) == 2 && stores[0].Block() == stores[1].Block() {
		s0, s1 := stores[0], stores[1]
		if ssautil.IndexIn(s0) > ssautil.IndexIn(s1) {
			s0, s1 = s1, s0
		}
		if u, ok := s0.Val.(*ssa.UnOp); ok && u.Op == token.MUL && u.X == phi {
			return s1.Val, backAlloc, true
		}
	}
	return nil, nil, false
}

func singleCellStoreVal(alloc *ssa.Alloc) (ssa.Value, bool) {
	refs := alloc.Referrers()
	if refs == nil {
		return nil, false
	}
	var val ssa.Value
	for _, r := range *refs {
		if s, ok := r.(*ssa.Store); ok && s.Addr == alloc {
			if val != nil {
				return nil, false
			}
			val = s.Val
		}
	}
	return val, val != nil
}

func cellHasStore(v ssa.Value) bool {
	refs := v.Referrers()
	if refs == nil {
		return true
	}
	for _, r := range *refs {
		if s, ok := r.(*ssa.Store); ok && s.Addr == v {
			return true
		}
	}
	return false
}

func cellOnlyStoresVal(alloc *ssa.Alloc, want ssa.Value) bool {
	refs := alloc.Referrers()
	if refs == nil {
		return false
	}
	stored := false
	for _, r := range *refs {
		if s, ok := r.(*ssa.Store); ok && s.Addr == alloc {
			if s.Val != want {
				return false
			}
			stored = true
		}
	}
	return stored
}

// isLocalArrayOrFreshSliceCell reports whether b is a local array cell (*[N]T) or a fresh
// single-definition slice cell (*[]T) so distinct indices refer to distinct memory elements.
func isLocalArrayOrFreshSliceCell(b ssa.Value) bool {
	alloc, ok := b.(*ssa.Alloc)
	if !ok {
		return false
	}
	ptr, ok := alloc.Type().Underlying().(*types.Pointer)
	if !ok {
		return false
	}
	switch ptr.Elem().Underlying().(type) {
	case *types.Array:
		return true
	case *types.Slice:
		return isFreshSingleDefSliceCell(alloc)
	}
	return false
}

// loopSpawnDisjoint reports whether spawning mc inside counted loop cl is safe across iterations:
// either cl has a constant trip count <= 1, or every written place in f has a proven per-iteration
// disjoint stepLoopIndex on cl (or is a fresh per-iteration allocation) and no other instruction
// in cl's body touches the moved memory.
func loopSpawnDisjoint(st *state, g *graph, sp spawnSite, mc *ssa.MakeClosure, f *ssa.Function, cl *countedLoop) bool {
	if cl == nil {
		return false
	}
	if cl.hasConst && cl.constTrip <= 1 {
		return true
	}
	loopIndexOf := buildLoopIndexResolver(sp, mc, f, cl)
	if loopIndexOf == nil {
		return false
	}

	movedNodes := map[*node]bool{}
	for j, b := range mc.Bindings {
		if g.val(b) == nil || g.closureBindingSkipped(mc, j) || isWaitGroupPtr(b.Type()) {
			continue
		}
		// A fresh per-iteration allocation or Go 1.22+ per-iteration induction cell-Phi
		// is disjoint across iterations by construction.
		if b == cl.phi {
			continue
		}
		if alloc, ok := b.(*ssa.Alloc); ok && ssautil.Dominates(alloc, sp.ins) && !reachableWithoutKill(sp.ins, sp.ins, alloc) {
			continue
		}
		if j >= len(f.FreeVars) {
			return false
		}
		proj := extractFreeVarPlacesWithLoop(st.cls, f.FreeVars[j], loopIndexOf)
		if proj.escaped || len(proj.places) == 0 {
			return false
		}
		hasWrite := false
		for _, pl := range proj.places {
			if pl.written {
				hasWrite = true
				break
			}
		}
		if hasWrite {
			if !isLocalArrayOrFreshSliceCell(b) {
				return false
			}
			// If any access to b writes, every access to b in f must be indexed by cl's
			// monotonic induction variable so no two iterations can overlap.
			for _, pl := range proj.places {
				if pl.headerOnly {
					continue
				}
				hasStep := false
				for _, step := range pl.steps {
					if step.kind == stepLoopIndex && step.loopHdr == cl.header && step.indVar == cl.phi {
						hasStep = true
						break
					}
				}
				if !hasStep {
					return false
				}
			}
		}
		if n := g.val(b); n != nil {
			for r := range g.region(n) {
				movedNodes[r.Find()] = true
			}
		}
	}
	for _, a := range sp.args {
		if g.val(a) == nil {
			continue
		}
		if alloc, ok := a.(*ssa.Alloc); ok && ssautil.Dominates(alloc, sp.ins) && !reachableWithoutKill(sp.ins, sp.ins, alloc) {
			continue
		}
		return false
	}
	return loopBodyOnlyTouchesAtSpawn(g, cl.lp, mc, sp.ins, movedNodes)
}

// loopBodyOnlyTouchesAtSpawn reports whether no instruction in lp.bodyBlocks other than mc and
// spawnIns touches any node in movedNodes.
func loopBodyOnlyTouchesAtSpawn(g *graph, lp *naturalLoop, mc *ssa.MakeClosure, spawnIns ssa.Instruction, movedNodes map[*node]bool) bool {
	if len(movedNodes) == 0 {
		return true
	}
	var opBuf [8]*ssa.Value
	for blk := range lp.bodyBlocks {
		for _, ins := range blk.Instrs {
			if ins == mc || ins == spawnIns {
				continue
			}
			if _, dbg := ins.(*ssa.DebugRef); dbg {
				continue
			}
			for _, op := range ins.Operands(opBuf[:0]) {
				if op == nil || *op == nil {
					continue
				}
				if n := g.val(*op); n != nil && movedNodes[n.Find()] {
					return false
				}
			}
		}
	}
	return true
}

// reachableWithoutKills reports whether target can execute after start along some CFG path
// that does not execute any instruction in kills first.
func reachableWithoutKills(start, target ssa.Instruction, kills []ssa.Instruction) bool {
	if len(kills) == 0 {
		return ssautil.ReachableAfter(start)(target)
	}
	killSet := make(map[ssa.Instruction]bool, len(kills))
	for _, k := range kills {
		killSet[k] = true
	}
	sb := start.Block()
	if sb == nil || sb.Parent() == nil {
		return true
	}
	sIdx := ssautil.IndexIn(start)
	if sIdx < 0 {
		return true
	}
	for i := sIdx + 1; i < len(sb.Instrs); i++ {
		ins := sb.Instrs[i]
		if ins == target {
			return true
		}
		if killSet[ins] {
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
			if ins == target {
				return true
			}
			if killSet[ins] {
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

// regionHasWrite reports whether any node in region has an evWrite event.
func regionHasWrite(region map[*node]bool) bool {
	for c := range region {
		for _, e := range c.Data {
			if e.kind == evWrite {
				return true
			}
		}
	}
	return false
}

// childWaitDominatesAccesses reports whether some wg.Wait() in waits dominates every access
// in waiterFn to memory shared with workerMC's non-skipped, non-WaitGroup bindings.
func childWaitDominatesAccesses(st *state, g *graph, waiterFn *ssa.Function, waiterMC, workerMC *ssa.MakeClosure, waits []ssa.Instruction) bool {
	if len(waits) == 0 || waiterFn == nil || waiterMC == nil || workerMC == nil {
		return false
	}
	workerBindings := map[ssa.Value]bool{}
	for j, b := range workerMC.Bindings {
		if g.val(b) != nil && !g.closureBindingSkipped(workerMC, j) && !isWaitGroupPtr(b.Type()) {
			workerBindings[b] = true
		}
	}
	var roots []ssa.Value
	for j, b := range waiterMC.Bindings {
		if workerBindings[b] && j < len(waiterFn.FreeVars) {
			roots = append(roots, waiterFn.FreeVars[j])
		}
	}
	if len(roots) == 0 {
		return false
	}
	wfg := st.graphOf(waiterFn)
	wRegion := map[*node]bool{}
	for _, r := range roots {
		if n := wfg.val(r); n != nil {
			for c := range wfg.region(n) {
				wRegion[c] = true
			}
		}
	}
	wAccesses, wDefers, ok := wfg.accessesTo(wRegion)
	if !ok || len(wDefers) > 0 {
		return false
	}
	for _, w := range waits {
		domAll := true
		for _, a := range wAccesses {
			if a == w || !ssautil.Dominates(w, a) {
				domAll = false
				break
			}
		}
		if domAll {
			return true
		}
	}
	return false
}
