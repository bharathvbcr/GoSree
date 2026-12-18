package errcheck

import (
	"fmt"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/gusseterr"
)

// maxTrackedPaths caps the number of distinct multi-step access paths tracked per function.
// Paths beyond the cap remain untracked and fall back to tip keying (rootSlot).
const maxTrackedPaths = 32

type stepKind uint8

const (
	stepDeref stepKind = iota + 1
	stepField
)

type pathStep struct {
	kind       stepKind
	structName string
	fieldIdx   int
}

type fieldKey struct {
	structName string
	fieldIdx   int
}

func stepsKeyOf(steps []pathStep) string {
	var sb strings.Builder
	for _, s := range steps {
		if s.kind == stepDeref {
			sb.WriteByte('*')
		} else {
			fmt.Fprintf(&sb, ".%s#%d", s.structName, s.fieldIdx)
		}
	}
	return sb.String()
}

func stepsEqual(a, b []pathStep) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func stepsIsProperPrefix(prefix, full []pathStep) bool {
	if len(prefix) >= len(full) {
		return false
	}
	for i := range prefix {
		if prefix[i] != full[i] {
			return false
		}
	}
	return true
}

func derefStructTypeName(t types.Type) (string, *types.Struct) {
	if t == nil {
		return "", nil
	}
	t = types.Unalias(t)
	if ptr, ok := t.Underlying().(*types.Pointer); ok {
		elem := types.Unalias(ptr.Elem())
		if st, ok := elem.Underlying().(*types.Struct); ok {
			return types.TypeString(elem, nil), st
		}
	}
	return "", nil
}

func structTypeName(t types.Type) (string, *types.Struct) {
	if t == nil {
		return "", nil
	}
	t = types.Unalias(t)
	if st, ok := t.Underlying().(*types.Struct); ok {
		return types.TypeString(t, nil), st
	}
	return "", nil
}

// flattenValue flattens an SSA value into (root, steps, ok).
// Variable cell loads (localCells Alloc or FreeVar) unwrap to (cell, nil, true).
// Multi-step dereference and struct-field chains yield len(steps) >= 1.
func flattenValue(v ssa.Value, localCells map[*ssa.Alloc]bool) (ssa.Value, []pathStep, bool) {
	return flattenValueDepth(v, localCells, 0)
}

func flattenValueDepth(v ssa.Value, localCells map[*ssa.Alloc]bool, depth int) (ssa.Value, []pathStep, bool) {
	if v == nil || depth > 32 {
		return nil, nil, false
	}
	switch x := v.(type) {
	case *ssa.UnOp:
		if x.Op == token.MUL {
			if alloc, ok := x.X.(*ssa.Alloc); ok && localCells[alloc] {
				return alloc, nil, true
			}
			if fv, ok := x.X.(*ssa.FreeVar); ok {
				return fv, nil, true
			}
			return flattenLocDepth(x.X, localCells, depth+1)
		}
		return v, nil, true
	case *ssa.Field:
		stName, _ := structTypeName(x.X.Type())
		if stName == "" {
			return nil, nil, false
		}
		if _, isField := x.X.(*ssa.Field); isField {
			root, steps, ok := flattenValueDepth(x.X, localCells, depth+1)
			if !ok {
				return nil, nil, false
			}
			return root, append(steps, pathStep{kind: stepField, structName: stName, fieldIdx: x.Field}), true
		}
		// Value projection of an immutable SSA struct value: root is x.X itself.
		return x.X, []pathStep{{kind: stepField, structName: stName, fieldIdx: x.Field}}, true
	case *ssa.IndexAddr, *ssa.Lookup, *ssa.Index:
		return nil, nil, false
	default:
		return v, nil, true
	}
}

// flattenLoc flattens the address of a memory location into (root, steps, ok) for the location *addr.
func flattenLoc(addr ssa.Value, localCells map[*ssa.Alloc]bool) (ssa.Value, []pathStep, bool) {
	return flattenLocDepth(addr, localCells, 0)
}

func flattenLocDepth(addr ssa.Value, localCells map[*ssa.Alloc]bool, depth int) (ssa.Value, []pathStep, bool) {
	if addr == nil || depth > 32 {
		return nil, nil, false
	}
	switch x := addr.(type) {
	case *ssa.Alloc:
		if localCells[x] {
			return x, nil, true
		}
		return x, []pathStep{{kind: stepDeref}}, true
	case *ssa.FreeVar:
		return x, nil, true
	case *ssa.FieldAddr:
		stName, _ := derefStructTypeName(x.X.Type())
		if stName == "" {
			return nil, nil, false
		}
		if _, isFA := x.X.(*ssa.FieldAddr); isFA {
			root, steps, ok := flattenLocDepth(x.X, localCells, depth+1)
			if !ok {
				return nil, nil, false
			}
			return root, append(steps, pathStep{kind: stepField, structName: stName, fieldIdx: x.Field}), true
		}
		root, steps, ok := flattenValueDepth(x.X, localCells, depth+1)
		if !ok {
			return nil, nil, false
		}
		steps = append(steps, pathStep{kind: stepDeref}, pathStep{kind: stepField, structName: stName, fieldIdx: x.Field})
		return root, steps, true
	case *ssa.IndexAddr, *ssa.Lookup, *ssa.Index:
		return nil, nil, false
	default:
		root, steps, ok := flattenValueDepth(addr, localCells, depth+1)
		if !ok {
			return nil, nil, false
		}
		return root, append(steps, pathStep{kind: stepDeref}), true
	}
}

type pathID int

type trackedPath struct {
	id        pathID
	root      ssa.Value
	steps     []pathStep
	stepsKey  string
	private   bool
	immutable bool // true for pure value-Field chains (no deref)
	fieldKeys []fieldKey
	locTypes  []string
	entryVer  *pathVersion
}

type pathVersion struct {
	slot     uint32
	pending  bool
	poisoned bool
	alias    *pathVersion
	phi      *gusseterr.PhiIR
	phiBlock int
}

func (v *pathVersion) resolve() *pathVersion {
	for v != nil && v.alias != nil {
		v = v.alias
	}
	if v != nil && v.poisoned {
		return nil
	}
	return v
}

type pathEventKind uint8

const (
	evKill pathEventKind = iota + 1
	evKnownStore
	evRootReset
)

type pathEvent struct {
	path     pathID
	instrIdx int // -1 for block-entry Phi root definitions
	kind     pathEventKind
	ver      *pathVersion // nil for evKill
}

type pathLookupKey struct {
	root     ssa.Value
	stepsKey string
}

type pathTracker struct {
	fl    *funcLowerer
	paths []*trackedPath
	byKey map[pathLookupKey]pathID

	// Indexes for O(paths hit) invalidation.
	byRoot      map[ssa.Value][]pathID
	byField     map[fieldKey][]pathID
	byLocType   map[string][]pathID
	sharedPaths []pathID

	events        [][]pathEvent // indexed by block.Index
	storeEventAt  map[*ssa.Store][]pathEvent
	rootResetAt   map[ssa.Instruction][]pathEvent
	phiResetAtBlk map[int][]pathEvent

	memo         []map[int]*pathVersion // [pathID][blockIdx]
	pendingPhis  []*pathVersion
	loadSlot     map[ssa.Value]uint32
	pathMutated  []bool // true if path has any store/kill event in the function
}

// buildPathTracker runs the pre-pass over fl.fn to collect tracked multi-step resource paths
// and record invalidation/version events per block. Returns nil if the function has no tracked
// resource paths (so lowering is byte-for-byte identical to tip).
func (fl *funcLowerer) buildPathTracker() *pathTracker {
	pt := &pathTracker{
		fl:            fl,
		byKey:         make(map[pathLookupKey]pathID),
		byRoot:        make(map[ssa.Value][]pathID),
		byField:       make(map[fieldKey][]pathID),
		byLocType:     make(map[string][]pathID),
		storeEventAt:  make(map[*ssa.Store][]pathEvent),
		rootResetAt:   make(map[ssa.Instruction][]pathEvent),
		phiResetAtBlk: make(map[int][]pathEvent),
		loadSlot:      make(map[ssa.Value]uint32),
	}

	// Pass 1: collect resource-operation receivers with len(steps) >= 1 (capped at K = 32).
	for _, b := range fl.fn.Blocks {
		if b == fl.fn.Recover {
			continue
		}
		for _, ins := range b.Instrs {
			switch x := ins.(type) {
			case *ssa.Call:
				cc := &x.Call
				if recv := methodReceiverVal(cc); recv != nil {
					if isWriteMutatingMethod(cc) || isCloseMethodCall(cc) {
						pt.registerValue(recv)
					}
				}
				if recv := boundWriteReceiver(cc); recv != nil {
					pt.registerValue(recv)
				}
				// Register paths referenced by tracked closures called or passed to range-over-func here.
				fl.registerClosureCallPaths(x, pt)
			case *ssa.Defer:
				cc := &x.Call
				if recv := methodReceiverVal(cc); recv != nil && isCloseMethodCall(cc) {
					pt.registerValue(recv)
				}
				fl.registerDeferredClosurePaths(x, pt)
			case *ssa.Return:
				fl.registerReturnedClosurePaths(x, pt)
			}
			if len(pt.paths) >= maxTrackedPaths {
				break
			}
		}
		if len(pt.paths) >= maxTrackedPaths {
			break
		}
	}

	if len(pt.paths) == 0 {
		return nil
	}

	nBlocks := len(fl.fn.Blocks)
	pt.events = make([][]pathEvent, nBlocks)
	pt.memo = make([]map[int]*pathVersion, len(pt.paths))
	pt.pathMutated = make([]bool, len(pt.paths))
	for i := range pt.paths {
		pt.memo[i] = make(map[int]*pathVersion)
	}

	// Pass 2: record events per block in instruction order.
	for _, b := range fl.fn.Blocks {
		if b == fl.fn.Recover {
			continue
		}
		bi := b.Index
		for instrIdx, ins := range b.Instrs {
			fl.pkg.planWork++
			switch x := ins.(type) {
			case *ssa.Phi:
				if pids := pt.byRoot[x]; len(pids) > 0 {
					for _, pid := range pids {
						fl.pkg.planWork++
						if pt.paths[pid].immutable {
							continue
						}
						ver := &pathVersion{slot: fl.allocSlot(0)}
						ev := pathEvent{path: pid, instrIdx: -1, kind: evRootReset, ver: ver}
						pt.events[bi] = append(pt.events[bi], ev)
						pt.phiResetAtBlk[bi] = append(pt.phiResetAtBlk[bi], ev)
					}
				}
			case *ssa.Alloc:
				if pids := pt.byRoot[x]; len(pids) > 0 {
					for _, pid := range pids {
						fl.pkg.planWork++
						if pt.paths[pid].immutable {
							continue
						}
						ver := &pathVersion{slot: fl.allocSlot(0)}
						ev := pathEvent{path: pid, instrIdx: instrIdx, kind: evRootReset, ver: ver}
						pt.events[bi] = append(pt.events[bi], ev)
						pt.rootResetAt[x] = append(pt.rootResetAt[x], ev)
					}
				}
			case *ssa.Store:
				pt.recordStoreEvents(bi, instrIdx, x)
			case *ssa.Call:
				pt.recordCallEvents(bi, instrIdx, x)
			case *ssa.Go:
				pt.killShared(bi, instrIdx)
			case *ssa.Send, *ssa.Select:
				pt.killShared(bi, instrIdx)
			case *ssa.UnOp:
				if x.Op == token.ARROW {
					pt.killShared(bi, instrIdx)
				}
			}
			// Any other non-Phi/non-Alloc value instruction that is a root (e.g. Call result or Extract in a loop).
			if val, ok := ins.(ssa.Value); ok {
				switch ins.(type) {
				case *ssa.Phi, *ssa.Alloc:
					// handled above
				default:
					if pids := pt.byRoot[val]; len(pids) > 0 {
						for _, pid := range pids {
							fl.pkg.planWork++
							if pt.paths[pid].immutable {
								continue
							}
							ver := &pathVersion{slot: fl.allocSlot(0)}
							ev := pathEvent{path: pid, instrIdx: instrIdx, kind: evRootReset, ver: ver}
							pt.events[bi] = append(pt.events[bi], ev)
							pt.rootResetAt[ins] = append(pt.rootResetAt[ins], ev)
						}
					}
				}
			}
		}
	}

	return pt
}

func (pt *pathTracker) registerValue(v ssa.Value) {
	if len(pt.paths) >= maxTrackedPaths {
		return
	}
	root, steps, ok := flattenValue(v, pt.fl.localCells)
	if !ok || len(steps) == 0 {
		return
	}
	pt.registerPath(root, steps, v.Type())
}

func (pt *pathTracker) registerPath(root ssa.Value, steps []pathStep, finalType types.Type) pathID {
	if root == nil || len(steps) == 0 {
		return -1
	}
	sk := stepsKeyOf(steps)
	k := pathLookupKey{root: root, stepsKey: sk}
	if pid, ok := pt.byKey[k]; ok {
		return pid
	}
	if len(pt.paths) >= maxTrackedPaths {
		return -1
	}
	immutable := steps[0].kind == stepField
	priv := !immutable && pt.fl.isPrivateRoot(root)
	pid := pathID(len(pt.paths))
	tp := &trackedPath{
		id:        pid,
		root:      root,
		steps:     append([]pathStep(nil), steps...),
		stepsKey:  sk,
		private:   priv,
		immutable: immutable,
	}

	// Collect fieldKeys and locTypes along the path for alias-store invalidation.
	seenField := make(map[fieldKey]bool)
	seenType := make(map[string]bool)
	addType := func(t types.Type) {
		if t == nil {
			return
		}
		ts := types.TypeString(types.Unalias(t), nil)
		if !seenType[ts] {
			seenType[ts] = true
			tp.locTypes = append(tp.locTypes, ts)
		}
	}
	for _, s := range steps {
		if s.kind == stepField {
			fk := fieldKey{structName: s.structName, fieldIdx: s.fieldIdx}
			if !seenField[fk] {
				seenField[fk] = true
				tp.fieldKeys = append(tp.fieldKeys, fk)
			}
			if !seenType[s.structName] {
				seenType[s.structName] = true
				tp.locTypes = append(tp.locTypes, s.structName)
			}
		}
	}
	addType(finalType)

	pt.paths = append(pt.paths, tp)
	pt.byKey[k] = pid
	pt.byRoot[root] = append(pt.byRoot[root], pid)
	if !priv && !immutable {
		pt.sharedPaths = append(pt.sharedPaths, pid)
		for _, fk := range tp.fieldKeys {
			pt.byField[fk] = append(pt.byField[fk], pid)
		}
		for _, lt := range tp.locTypes {
			pt.byLocType[lt] = append(pt.byLocType[lt], pid)
		}
	}
	return pid
}

func (pt *pathTracker) lookupPath(root ssa.Value, steps []pathStep) (pathID, bool) {
	if root == nil || len(steps) == 0 {
		return -1, false
	}
	pid, ok := pt.byKey[pathLookupKey{root: root, stepsKey: stepsKeyOf(steps)}]
	return pid, ok
}

func (pt *pathTracker) killShared(bi, instrIdx int) {
	for _, pid := range pt.sharedPaths {
		pt.fl.pkg.planWork++
		pt.events[bi] = append(pt.events[bi], pathEvent{path: pid, instrIdx: instrIdx, kind: evKill})
		pt.pathMutated[pid] = true
	}
}

func (pt *pathTracker) killPath(bi, instrIdx int, pid pathID) {
	pt.fl.pkg.planWork++
	pt.events[bi] = append(pt.events[bi], pathEvent{path: pid, instrIdx: instrIdx, kind: evKill})
	pt.pathMutated[pid] = true
}

func (pt *pathTracker) recordStoreEvents(bi, instrIdx int, st *ssa.Store) {
	storeRoot, storeSteps, ok := flattenLoc(st.Addr, pt.fl.localCells)
	// Same-root exact or prefix matches.
	if ok {
		storePriv := pt.fl.isPrivateRoot(storeRoot)
		isParamCellInit := bi == 0 && len(storeSteps) == 0
		if isParamCellInit {
			alloc, isAlloc := st.Addr.(*ssa.Alloc)
			_, isParam := st.Val.(*ssa.Parameter)
			isParamCellInit = isAlloc && pt.fl.localCells[alloc] && isParam
		}
		for _, pid := range pt.byRoot[storeRoot] {
			pt.fl.pkg.planWork++
			tp := pt.paths[pid]
			if tp.immutable {
				continue
			}
			if stepsEqual(storeSteps, tp.steps) {
				ver := &pathVersion{slot: pt.fl.allocSlot(0)}
				ev := pathEvent{path: pid, instrIdx: instrIdx, kind: evKnownStore, ver: ver}
				pt.events[bi] = append(pt.events[bi], ev)
				pt.storeEventAt[st] = append(pt.storeEventAt[st], ev)
				pt.pathMutated[pid] = true
			} else if stepsIsProperPrefix(storeSteps, tp.steps) {
				if isParamCellInit {
					// Initial parameter-to-cell copy in entry block: starts a fresh known version
					// rather than poisoning the path to UNKNOWN for the rest of the function.
					ver := &pathVersion{slot: pt.fl.allocSlot(0)}
					ev := pathEvent{path: pid, instrIdx: instrIdx, kind: evRootReset, ver: ver}
					pt.events[bi] = append(pt.events[bi], ev)
					pt.rootResetAt[st] = append(pt.rootResetAt[st], ev)
				} else {
					pt.killPath(bi, instrIdx, pid)
				}
			}
		}
		if storePriv {
			// A store to a private root never aliases any other root.
			return
		}
		// Shared root store: check alias kills on OTHER shared paths.
		killed := make(map[pathID]bool)
		if len(storeSteps) > 0 {
			last := storeSteps[len(storeSteps)-1]
			if last.kind == stepField {
				fk := fieldKey{structName: last.structName, fieldIdx: last.fieldIdx}
				for _, pid := range pt.byField[fk] {
					if pt.paths[pid].root != storeRoot && !killed[pid] {
						killed[pid] = true
						pt.killPath(bi, instrIdx, pid)
					}
				}
			}
		}
		valType := types.TypeString(types.Unalias(st.Val.Type()), nil)
		for _, pid := range pt.byLocType[valType] {
			if pt.paths[pid].root != storeRoot && !killed[pid] {
				killed[pid] = true
				pt.killPath(bi, instrIdx, pid)
			}
		}
		return
	}

	// Unflattenable address (e.g. IndexAddr, call result): may alias any shared path matching field or type.
	killed := make(map[pathID]bool)
	if fa, isFA := st.Addr.(*ssa.FieldAddr); isFA {
		if stName, _ := derefStructTypeName(fa.X.Type()); stName != "" {
			fk := fieldKey{structName: stName, fieldIdx: fa.Field}
			for _, pid := range pt.byField[fk] {
				if !killed[pid] {
					killed[pid] = true
					pt.killPath(bi, instrIdx, pid)
				}
			}
		}
	}
	valType := types.TypeString(types.Unalias(st.Val.Type()), nil)
	for _, pid := range pt.byLocType[valType] {
		if !killed[pid] {
			killed[pid] = true
			pt.killPath(bi, instrIdx, pid)
		}
	}
}

func (pt *pathTracker) recordCallEvents(bi, instrIdx int, call *ssa.Call) {
	cc := &call.Call
	// Exempt builtins.
	if _, isBuiltin := cc.Value.(*ssa.Builtin); isBuiltin {
		return
	}
	// Exempt write-mutating methods, Close methods, and bound write-method calls.
	if isWriteMutatingMethod(cc) || isCloseMethodCall(cc) || boundWriteReceiver(cc) != nil {
		return
	}
	// Exempt tracked closure calls (they kill only what their body kills).
	if fx, mc := pt.fl.pkg.trackedClosureCallAt(call, pt.fl.fn); fx != nil && mc != nil {
		for _, up := range fx.unstable {
			if root, steps, ok := pt.fl.translateClosurePath(mc, up); ok {
				if len(steps) == 0 {
					// Closure mutated/leaked the root itself: kill all paths below that root.
					for _, pid := range pt.byRoot[root] {
						pt.killPath(bi, instrIdx, pid)
					}
				} else if pid, ok := pt.lookupPath(root, steps); ok {
					pt.killPath(bi, instrIdx, pid)
				}
			}
		}
		if fx.killsShared {
			pt.killShared(bi, instrIdx)
		}
		return
	}
	// Any other call kills all shared roots.
	pt.killShared(bi, instrIdx)
}

func (pt *pathTracker) rootEntry(pid pathID) *pathVersion {
	tp := pt.paths[pid]
	if tp.entryVer == nil {
		tp.entryVer = &pathVersion{slot: pt.fl.allocSlot(0)}
	}
	return tp.entryVer
}

// versionBefore returns the version of pid immediately before instrIdx in block b, or nil (UNKNOWN).
func (pt *pathTracker) versionBefore(pid pathID, b *ssa.BasicBlock, instrIdx int) *pathVersion {
	evs := pt.events[b.Index]
	for i := len(evs) - 1; i >= 0; i-- {
		pt.fl.pkg.planWork++
		ev := evs[i]
		if ev.instrIdx < instrIdx && ev.path == pid {
			return ev.ver.resolve()
		}
	}
	return pt.entry(pid, b).resolve()
}

// end returns the version of pid at the end of block b, or nil (UNKNOWN).
func (pt *pathTracker) end(pid pathID, b *ssa.BasicBlock) *pathVersion {
	evs := pt.events[b.Index]
	for i := len(evs) - 1; i >= 0; i-- {
		pt.fl.pkg.planWork++
		ev := evs[i]
		if ev.path == pid {
			return ev.ver.resolve()
		}
	}
	return pt.entry(pid, b).resolve()
}

// entry returns the version of pid at the entry of block b, building PhiIR on demand.
func (pt *pathTracker) entry(pid pathID, b *ssa.BasicBlock) *pathVersion {
	bi := b.Index
	if m, ok := pt.memo[pid][bi]; ok {
		return m.resolve()
	}
	pt.fl.pkg.planWork++
	switch len(b.Preds) {
	case 0:
		r := pt.rootEntry(pid)
		pt.memo[pid][bi] = r
		return r
	case 1:
		r := pt.end(pid, b.Preds[0])
		pt.memo[pid][bi] = r
		return r
	default:
		ph := &pathVersion{slot: pt.fl.allocSlot(0), pending: true, phiBlock: bi}
		pt.memo[pid][bi] = ph
		in := make([]*pathVersion, 0, len(b.Preds))
		for _, pr := range b.Preds {
			pt.fl.pkg.planWork++
			in = append(in, pt.end(pid, pr))
		}
		for _, v := range in {
			if v == nil || v.poisoned {
				ph.poisoned = true
				pt.memo[pid][bi] = nil
				return nil
			}
		}
		var sole *pathVersion
		allSame := true
		for _, v := range in {
			v = v.resolve()
			if v == nil {
				ph.poisoned = true
				pt.memo[pid][bi] = nil
				return nil
			}
			if v == ph {
				continue
			}
			if sole == nil {
				sole = v
			} else if sole != v {
				allSame = false
			}
		}
		if allSame && sole != nil {
			ph.alias = sole
			pt.memo[pid][bi] = sole
			return sole
		}
		edges := make([]gusseterr.PhiEdge, 0, len(b.Preds))
		for i, pr := range b.Preds {
			v := in[i].resolve()
			if v == nil {
				ph.poisoned = true
				pt.memo[pid][bi] = nil
				return nil
			}
			edges = append(edges, gusseterr.PhiEdge{
				PredBB:  uint32(pr.Index),
				SrcSlot: v.slot,
			})
		}
		ph.pending = false
		ph.phi = &gusseterr.PhiIR{
			DstSlot:  ph.slot,
			Incoming: edges,
		}
		pt.pendingPhis = append(pt.pendingPhis, ph)
		return ph
	}
}

func (pt *pathTracker) attachPhis(blocks []gusseterr.BlockIR) {
	for _, ph := range pt.pendingPhis {
		if ph.poisoned || ph.alias != nil || ph.phi == nil {
			continue
		}
		blocks[ph.phiBlock].Phis = append(blocks[ph.phiBlock].Phis, *ph.phi)
	}
}

func (fl *funcLowerer) isPrivateRoot(root ssa.Value) bool {
	alloc, ok := root.(*ssa.Alloc)
	if !ok {
		return false
	}
	visited := make(map[ssa.Value]bool)
	return fl.isPrivateAddr(alloc, visited)
}

func (fl *funcLowerer) isPrivateAddr(v ssa.Value, visited map[ssa.Value]bool) bool {
	if visited[v] {
		return true
	}
	visited[v] = true
	if v.Referrers() == nil {
		return true
	}
	for _, ref := range *v.Referrers() {
		fl.pkg.planWork++
		switch r := ref.(type) {
		case *ssa.DebugRef:
			continue
		case *ssa.UnOp:
			if r.Op != token.MUL || r.X != v {
				return false
			}
		case *ssa.Store:
			if r.Addr != v || r.Val == v {
				return false
			}
		case *ssa.FieldAddr:
			if r.X != v || !fl.isPrivateAddr(r, visited) {
				return false
			}
		case *ssa.Field, *ssa.Index:
			// Read-only value projections.
		default:
			return false
		}
	}
	return true
}

// boundWriteReceiver returns the receiver value when cc calls a synthetic bound method wrapper
// for a write-mutating method (e.g. `wr := w.Write; wr(nil)`).
func boundWriteReceiver(cc *ssa.CallCommon) ssa.Value {
	if cc.IsInvoke() {
		return nil
	}
	mc, ok := cc.Value.(*ssa.MakeClosure)
	if !ok || len(mc.Bindings) != 1 {
		return nil
	}
	fn, ok := mc.Fn.(*ssa.Function)
	if !ok || !strings.HasPrefix(fn.Synthetic, "bound method wrapper for ") {
		return nil
	}
	name := strings.TrimSuffix(fn.Name(), "$bound")
	if dot := strings.LastIndexByte(name, '.'); dot >= 0 {
		name = name[dot+1:]
	}
	switch name {
	case "Write", "WriteString", "WriteByte", "WriteRune", "WriteAt", "ReadFrom", "Flush", "Sync":
		recv := mc.Bindings[0]
		for {
			if ci, ok := recv.(*ssa.ChangeInterface); ok {
				recv = ci.X
				continue
			}
			if ct, ok := recv.(*ssa.ChangeType); ok {
				recv = ct.X
				continue
			}
			break
		}
		cObj, _, _ := types.LookupFieldOrMethod(recv.Type(), true, nil, "Close")
		if _, hasClose := cObj.(*types.Func); hasClose {
			return recv
		}
	}
	return nil
}
