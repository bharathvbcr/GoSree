package errcheck

import (
	"fmt"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/gusseterr"
)

// maxTrackedPaths caps the number of distinct multi-step access paths tracked per function
// (DESIGN_ERR005_PATHS.md section 7). Any path beyond the cap stays tip-keyed (rootSlot).
const maxTrackedPaths = 32

type pathStepKind uint8

const (
	stepField pathStepKind = iota
	stepDeref
)

type pathStep struct {
	kind       pathStepKind
	structType types.Type // for stepField: dereferenced struct type
	fieldIdx   int        // for stepField: field index
}

func (s pathStep) key() string {
	if s.kind == stepDeref {
		return "*"
	}
	return fmt.Sprintf(".%d:%s", s.fieldIdx, types.TypeString(s.structType, nil))
}

func stepsKey(steps []pathStep) string {
	if len(steps) == 0 {
		return ""
	}
	var b strings.Builder
	for _, s := range steps {
		b.WriteString(s.key())
	}
	return b.String()
}

func stepsEqual(a, b []pathStep) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].kind != b[i].kind || a[i].fieldIdx != b[i].fieldIdx {
			return false
		}
		if a[i].kind == stepField && !types.Identical(a[i].structType, b[i].structType) {
			return false
		}
	}
	return true
}

func isProperPrefix(prefix, full []pathStep) bool {
	if len(prefix) >= len(full) {
		return false
	}
	return stepsEqual(prefix, full[:len(prefix)])
}

func derefType(t types.Type) types.Type {
	if t == nil {
		return nil
	}
	if p, ok := t.Underlying().(*types.Pointer); ok {
		return p.Elem()
	}
	return t
}

// boundWriteReceiver returns the receiver of a bound method value (`wr := w.Write`)
// when the wrapped method is write-mutating and the receiver type has a Close method.
func boundWriteReceiver(mc *ssa.MakeClosure) (ssa.Value, bool) {
	if mc == nil || len(mc.Bindings) != 1 {
		return nil, false
	}
	fn, ok := mc.Fn.(*ssa.Function)
	if !ok || !strings.HasPrefix(fn.Synthetic, "bound method wrapper") {
		return nil, false
	}
	name := strings.TrimSuffix(fn.Name(), "$bound")
	switch name {
	case "Write", "WriteString", "WriteByte", "WriteRune", "WriteAt", "ReadFrom", "Flush", "Sync":
		recv := mc.Bindings[0]
		for recv != nil {
			switch u := recv.(type) {
			case *ssa.ChangeInterface:
				recv = u.X
			case *ssa.MakeInterface:
				recv = u.X
			case *ssa.ChangeType:
				recv = u.X
			default:
				goto done
			}
		}
	done:
		if recv == nil || recv.Type() == nil {
			return nil, false
		}
		obj, _, _ := types.LookupFieldOrMethod(recv.Type(), true, nil, "Close")
		if _, hasClose := obj.(*types.Func); hasClose {
			return recv, true
		}
	}
	return nil, false
}

// flattenValuePath flattens a loaded SSA value (FieldAddr/Field/UnOp MUL chains) into
// (root, steps). A load of a FreeVar or local variable cell itself has 0 steps and returns
// the cell as the root. Indexing/map lookups return ok=false (out of scope in v1).
func flattenValuePath(v ssa.Value, localCells map[*ssa.Alloc]bool) (ssa.Value, []pathStep, bool) {
	if v == nil {
		return nil, nil, false
	}
	switch x := v.(type) {
	case *ssa.UnOp:
		if x.Op != token.MUL {
			return x, nil, true
		}
		if alloc, ok := x.X.(*ssa.Alloc); ok && localCells[alloc] {
			return alloc, nil, true
		}
		if fv, ok := x.X.(*ssa.FreeVar); ok {
			return fv, nil, true
		}
		if fa, ok := x.X.(*ssa.FieldAddr); ok {
			return flattenAddrPath(fa, localCells)
		}
		if _, isIdx := x.X.(*ssa.IndexAddr); isIdx {
			return nil, nil, false
		}
		r, st, ok := flattenValuePath(x.X, localCells)
		if !ok {
			return nil, nil, false
		}
		return r, append(st, pathStep{kind: stepDeref}), true
	case *ssa.Field:
		r, st, ok := flattenValuePath(x.X, localCells)
		if !ok {
			return nil, nil, false
		}
		return r, append(st, pathStep{kind: stepField, structType: x.X.Type(), fieldIdx: x.Field}), true
	case *ssa.IndexAddr, *ssa.Lookup, *ssa.Index:
		return nil, nil, false
	default:
		return v, nil, true
	}
}

// flattenAddrPath flattens a store/FieldAddr address into (root, steps).
func flattenAddrPath(addr ssa.Value, localCells map[*ssa.Alloc]bool) (ssa.Value, []pathStep, bool) {
	if addr == nil {
		return nil, nil, false
	}
	switch x := addr.(type) {
	case *ssa.FieldAddr:
		r, st, ok := flattenAddrPath(x.X, localCells)
		if !ok {
			return nil, nil, false
		}
		return r, append(st, pathStep{kind: stepField, structType: derefType(x.X.Type()), fieldIdx: x.Field}), true
	case *ssa.UnOp:
		if x.Op != token.MUL {
			return nil, nil, false
		}
		if alloc, ok := x.X.(*ssa.Alloc); ok && localCells[alloc] {
			return alloc, nil, true
		}
		if fv, ok := x.X.(*ssa.FreeVar); ok {
			return fv, nil, true
		}
		if _, isIdx := x.X.(*ssa.IndexAddr); isIdx {
			return nil, nil, false
		}
		r, st, ok := flattenValuePath(x.X, localCells)
		if !ok {
			return nil, nil, false
		}
		return r, append(st, pathStep{kind: stepDeref}), true
	case *ssa.IndexAddr, *ssa.Lookup, *ssa.Index:
		return nil, nil, false
	default:
		return addr, nil, true
	}
}

// privateRoot reports whether root is a non-escaping local *ssa.Alloc (DESIGN_ERR005_PATHS.md 3.4).
func privateRoot(root ssa.Value) bool {
	alloc, ok := root.(*ssa.Alloc)
	if !ok {
		return false
	}
	return privateAddr(alloc, make(map[ssa.Value]bool))
}

func privateAddr(v ssa.Value, seen map[ssa.Value]bool) bool {
	if seen[v] {
		return true
	}
	seen[v] = true
	if v.Referrers() == nil {
		return true
	}
	for _, ref := range *v.Referrers() {
		switch r := ref.(type) {
		case *ssa.DebugRef:
			continue
		case *ssa.UnOp:
			if r.Op != token.MUL || r.X != v {
				return false
			}
		case *ssa.Field:
			if r.X != v {
				return false
			}
		case *ssa.Index:
			if r.X != v {
				return false
			}
		case *ssa.Store:
			if r.Addr != v || r.Val == v {
				return false
			}
		case *ssa.FieldAddr:
			if r.X != v || !privateAddr(r, seen) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

type pathID int

type pathKey struct {
	root  ssa.Value
	steps string
}

type trackedPath struct {
	id        pathID
	root      ssa.Value
	steps     []pathStep
	stepsStr  string
	private   bool
	finalType types.Type
}

type pathVersion struct {
	slot uint32
	phi  *gusseterr.PhiIR
}

type pathEventKind uint8

const (
	evStoreKnown pathEventKind = iota
	evKillUnknown
	evRootReset
)

type pathEvent struct {
	instrIdx int // index in block.Instrs (-1 for phi root reset at block start)
	path     pathID
	kind     pathEventKind
	ver      *pathVersion // non-nil for evStoreKnown and evRootReset
	storeVal ssa.Value    // for evStoreKnown: the stored SSA value
}

// pathTracker implements per-store path versioning (DESIGN_ERR005_PATHS.md) for one function.
// When a function has no tracked paths, fl.paths is nil and lowering is byte-for-byte unchanged.
type pathTracker struct {
	fl      *funcLowerer
	paths   []trackedPath
	byKey   map[pathKey]pathID
	byRoot  map[ssa.Value][]pathID
	byField map[string][]pathID // stepField.key() -> tracked paths containing that field step
	byType  map[string][]pathID // type string -> tracked paths whose location types include that type

	blockEvents [][]pathEvent // indexed by block.Index
	// storeEvents maps a *ssa.Store instruction to the known-version events it creates.
	storeEvents map[*ssa.Store][]pathEvent
	// rootResets maps a root-defining instruction (or block index for Phi) to its reset events.
	instrResets map[ssa.Instruction][]pathEvent
	phiResets   map[int][]pathEvent

	entryVer  map[pathID]*pathVersion
	memo      []map[int]*pathVersion // memo[pathID][blockIndex] -> *pathVersion (nil = UNKNOWN)
	blockPhis map[int][]gusseterr.PhiIR
}

func (fl *funcLowerer) initPathTracker() {
	pt := &pathTracker{
		fl:          fl,
		byKey:       make(map[pathKey]pathID),
		byRoot:      make(map[ssa.Value][]pathID),
		byField:     make(map[string][]pathID),
		byType:      make(map[string][]pathID),
		storeEvents: make(map[*ssa.Store][]pathEvent),
		instrResets: make(map[ssa.Instruction][]pathEvent),
		phiResets:   make(map[int][]pathEvent),
		entryVer:    make(map[pathID]*pathVersion),
		blockPhis:   make(map[int][]gusseterr.PhiIR),
	}

	registerVal := func(v ssa.Value) {
		if len(pt.paths) >= maxTrackedPaths || v == nil {
			return
		}
		root, steps, ok := flattenValuePath(v, fl.localCells)
		if !ok || len(steps) == 0 {
			return
		}
		pt.register(root, steps, v.Type())
	}

	registerBinding := func(binding ssa.Value, steps []pathStep, finalType types.Type) {
		if len(pt.paths) >= maxTrackedPaths || binding == nil || len(steps) == 0 {
			return
		}
		root := binding
		if u, ok := binding.(*ssa.UnOp); ok && u.Op == token.MUL {
			if alloc, ok := u.X.(*ssa.Alloc); ok && fl.localCells[alloc] {
				root = alloc
			} else if fv, ok := u.X.(*ssa.FreeVar); ok {
				root = fv
			}
		}
		pt.register(root, steps, finalType)
	}

	// Pre-pass: collect paths used by resource operations in this function.
	for _, b := range fl.fn.Blocks {
		if b == fl.fn.Recover {
			continue
		}
		for _, ins := range b.Instrs {
			fl.pkg.planWork++
			switch x := ins.(type) {
			case *ssa.Call:
				cc := &x.Call
				if recv := methodReceiverVal(cc); recv != nil {
					if isWriteMutatingMethod(cc) || isCloseMethodCall(cc) {
						registerVal(recv)
					}
				}
				if mc, ok := cc.Value.(*ssa.MakeClosure); ok && !cc.IsInvoke() {
					if recv, ok := boundWriteReceiver(mc); ok {
						registerVal(recv)
					}
				}
				if fx := fl.pkg.closureEffectsAt(x); fx != nil {
					mc := x.Call.Value.(*ssa.MakeClosure)
					for _, w := range fx.writes {
						if len(w.steps) > 0 && w.idx < len(mc.Bindings) {
							registerBinding(mc.Bindings[w.idx], w.steps, w.finalType)
						}
					}
					for _, c := range fx.closes {
						if len(c.target.steps) > 0 && c.target.idx < len(mc.Bindings) {
							registerBinding(mc.Bindings[c.target.idx], c.target.steps, c.target.finalType)
						}
					}
					for _, c := range fx.deferCloses {
						if len(c.target.steps) > 0 && c.target.idx < len(mc.Bindings) {
							registerBinding(mc.Bindings[c.target.idx], c.target.steps, c.target.finalType)
						}
					}
				}
				for _, arg := range cc.Args {
					if mc, ok := arg.(*ssa.MakeClosure); ok {
						if fx := fl.pkg.rangeClosureEffects(mc); fx != nil {
							for _, w := range fx.writes {
								if len(w.steps) > 0 && w.idx < len(mc.Bindings) {
									registerBinding(mc.Bindings[w.idx], w.steps, w.finalType)
								}
							}
							for _, c := range fx.closes {
								if len(c.target.steps) > 0 && c.target.idx < len(mc.Bindings) {
									registerBinding(mc.Bindings[c.target.idx], c.target.steps, c.target.finalType)
								}
							}
							for _, c := range fx.deferCloses {
								if len(c.target.steps) > 0 && c.target.idx < len(mc.Bindings) {
									registerBinding(mc.Bindings[c.target.idx], c.target.steps, c.target.finalType)
								}
							}
						}
					}
				}
			case *ssa.Defer:
				cc := &x.Call
				if recv := methodReceiverVal(cc); recv != nil && isCloseMethodCall(cc) {
					registerVal(recv)
				}
				if fx := fl.pkg.deferredClosureEffectsAt(x); fx != nil {
					mc := x.Call.Value.(*ssa.MakeClosure)
					for _, c := range fx.closes {
						if len(c.target.steps) > 0 && c.target.idx < len(mc.Bindings) {
							registerBinding(mc.Bindings[c.target.idx], c.target.steps, c.target.finalType)
						}
					}
					for _, c := range fx.deferCloses {
						if len(c.target.steps) > 0 && c.target.idx < len(mc.Bindings) {
							registerBinding(mc.Bindings[c.target.idx], c.target.steps, c.target.finalType)
						}
					}
				}
			case *ssa.Return:
				for _, res := range x.Results {
					if mc, ok := res.(*ssa.MakeClosure); ok {
						if fx := fl.pkg.returnedClosureEffects(mc, x); fx != nil {
							for _, c := range fx.closes {
								if len(c.target.steps) > 0 && c.target.idx < len(mc.Bindings) {
									registerBinding(mc.Bindings[c.target.idx], c.target.steps, c.target.finalType)
								}
							}
							for _, c := range fx.deferCloses {
								if len(c.target.steps) > 0 && c.target.idx < len(mc.Bindings) {
									registerBinding(mc.Bindings[c.target.idx], c.target.steps, c.target.finalType)
								}
							}
						}
					}
				}
			}
		}
	}

	if len(pt.paths) == 0 {
		return
	}

	pt.memo = make([]map[int]*pathVersion, len(pt.paths))
	for i := range pt.memo {
		pt.memo[i] = make(map[int]*pathVersion)
	}
	pt.recordEvents()
	fl.paths = pt
}

func (pt *pathTracker) register(root ssa.Value, steps []pathStep, finalType types.Type) pathID {
	sk := stepsKey(steps)
	k := pathKey{root: root, steps: sk}
	if id, ok := pt.byKey[k]; ok {
		return id
	}
	if len(pt.paths) >= maxTrackedPaths {
		return -1
	}
	id := pathID(len(pt.paths))
	stepsCopy := append([]pathStep(nil), steps...)
	tp := trackedPath{
		id:        id,
		root:      root,
		steps:     stepsCopy,
		stepsStr:  sk,
		private:   privateRoot(root),
		finalType: finalType,
	}
	pt.paths = append(pt.paths, tp)
	pt.byKey[k] = id
	pt.byRoot[root] = append(pt.byRoot[root], id)

	seenField := make(map[string]bool)
	seenType := make(map[string]bool)
	addType := func(t types.Type) {
		if t == nil {
			return
		}
		ts := types.TypeString(t, nil)
		if !seenType[ts] {
			seenType[ts] = true
			pt.byType[ts] = append(pt.byType[ts], id)
		}
	}
	for _, s := range stepsCopy {
		if s.kind == stepField {
			fk := s.key()
			if !seenField[fk] {
				seenField[fk] = true
				pt.byField[fk] = append(pt.byField[fk], id)
			}
			addType(s.structType)
		}
	}
	addType(finalType)
	return id
}

func (pt *pathTracker) recordEvents() {
	fn := pt.fl.fn
	pt.blockEvents = make([][]pathEvent, len(fn.Blocks))

	killShared := func(bbIdx, instrIdx int) {
		for i := range pt.paths {
			if !pt.paths[i].private {
				pt.fl.pkg.planWork++
				pt.blockEvents[bbIdx] = append(pt.blockEvents[bbIdx], pathEvent{
					instrIdx: instrIdx,
					path:     pathID(i),
					kind:     evKillUnknown,
				})
			}
		}
	}

	for bbIdx, b := range fn.Blocks {
		if b == fn.Recover {
			continue
		}
		for instrIdx, ins := range b.Instrs {
			pt.fl.pkg.planWork++

			// 1. Root-definition reset: if this instruction defines the root of any tracked path
			// (e.g. a Phi `n = n.next` or an Alloc in a loop), reset those paths to a fresh version.
			if val, ok := ins.(ssa.Value); ok {
				if pids := pt.byRoot[val]; len(pids) > 0 {
					for _, pid := range pids {
						pt.fl.pkg.planWork++
						ver := &pathVersion{slot: pt.fl.allocSlot(0)}
						ev := pathEvent{
							instrIdx: instrIdx,
							path:     pid,
							kind:     evRootReset,
							ver:      ver,
						}
						if _, isPhi := ins.(*ssa.Phi); isPhi {
							ev.instrIdx = -1
							pt.phiResets[bbIdx] = append(pt.phiResets[bbIdx], ev)
						} else {
							pt.instrResets[ins] = append(pt.instrResets[ins], ev)
						}
						pt.blockEvents[bbIdx] = append(pt.blockEvents[bbIdx], ev)
					}
				}
			}

			// 2. Store / Call / Go / Channel events.
			switch x := ins.(type) {
			case *ssa.Store:
				pt.recordStoreEvent(bbIdx, instrIdx, x)
			case *ssa.Call:
				cc := &x.Call
				if isWriteMutatingMethod(cc) || isCloseMethodCall(cc) {
					continue
				}
				if _, isBuiltin := cc.Value.(*ssa.Builtin); isBuiltin {
					continue
				}
				if mc, ok := cc.Value.(*ssa.MakeClosure); ok && !cc.IsInvoke() {
					if _, isBoundWrite := boundWriteReceiver(mc); isBoundWrite {
						continue
					}
					if fx := pt.fl.pkg.closureEffectsAt(x); fx != nil {
						pt.recordClosureKills(bbIdx, instrIdx, mc, fx)
						continue
					}
				}
				killShared(bbIdx, instrIdx)
			case *ssa.Go, *ssa.Send, *ssa.Select:
				killShared(bbIdx, instrIdx)
			case *ssa.UnOp:
				if x.Op == token.ARROW {
					killShared(bbIdx, instrIdx)
				}
			}
		}
	}
}

func (pt *pathTracker) recordClosureKills(bbIdx, instrIdx int, mc *ssa.MakeClosure, fx *closureFx) {
	if fx.killsAllShared {
		for i := range pt.paths {
			if !pt.paths[i].private {
				pt.fl.pkg.planWork++
				pt.blockEvents[bbIdx] = append(pt.blockEvents[bbIdx], pathEvent{
					instrIdx: instrIdx,
					path:     pathID(i),
					kind:     evKillUnknown,
				})
			}
		}
		return
	}
	for _, u := range fx.unstable {
		if u.idx >= len(mc.Bindings) {
			continue
		}
		root := mc.Bindings[u.idx]
		if len(u.steps) == 0 {
			// Entire captured variable was modified/leaked -> kill all paths under this root.
			for _, pid := range pt.byRoot[root] {
				pt.fl.pkg.planWork++
				pt.blockEvents[bbIdx] = append(pt.blockEvents[bbIdx], pathEvent{
					instrIdx: instrIdx,
					path:     pid,
					kind:     evKillUnknown,
				})
			}
		} else {
			for _, pid := range pt.byRoot[root] {
				tp := pt.paths[pid]
				if stepsEqual(u.steps, tp.steps) || isProperPrefix(u.steps, tp.steps) {
					pt.fl.pkg.planWork++
					pt.blockEvents[bbIdx] = append(pt.blockEvents[bbIdx], pathEvent{
						instrIdx: instrIdx,
						path:     pid,
						kind:     evKillUnknown,
					})
				}
			}
		}
	}
}

func (pt *pathTracker) recordStoreEvent(bbIdx, instrIdx int, st *ssa.Store) {
	addrRoot, addrSteps, flattenable := flattenAddrPath(st.Addr, pt.fl.localCells)
	isDirectCellStore := false
	if alloc, ok := st.Addr.(*ssa.Alloc); ok && pt.fl.localCells[alloc] {
		isDirectCellStore = true
	} else if _, ok := st.Addr.(*ssa.FreeVar); ok {
		isDirectCellStore = true
	}

	killed := make(map[pathID]bool)
	if flattenable {
		// Same-root exact and prefix checks.
		for _, pid := range pt.byRoot[addrRoot] {
			tp := pt.paths[pid]
			exact := false
			if len(addrSteps) > 0 && stepsEqual(addrSteps, tp.steps) {
				exact = true
			} else if len(addrSteps) == 0 && !isDirectCellStore && len(tp.steps) == 1 && tp.steps[0].kind == stepDeref {
				// `*pw = val` where pw is a pointer (not the local cell/FreeVar itself).
				exact = true
			}
			if exact {
				pt.fl.pkg.planWork++
				ver := &pathVersion{slot: pt.fl.allocSlot(0)}
				ev := pathEvent{
					instrIdx: instrIdx,
					path:     pid,
					kind:     evStoreKnown,
					ver:      ver,
					storeVal: st.Val,
				}
				pt.blockEvents[bbIdx] = append(pt.blockEvents[bbIdx], ev)
				pt.storeEvents[st] = append(pt.storeEvents[st], ev)
				killed[pid] = true
			} else if isProperPrefix(addrSteps, tp.steps) {
				pt.fl.pkg.planWork++
				// Entry-block spill of a captured parameter into its local cell (`*alloc = param`)
				// initializes the cell rather than replacing a previously written holder.
				if bbIdx == 0 && isDirectCellStore {
					if _, isParam := st.Val.(*ssa.Parameter); isParam {
						ver := &pathVersion{slot: pt.fl.allocSlot(0)}
						ev := pathEvent{
							instrIdx: instrIdx,
							path:     pid,
							kind:     evRootReset,
							ver:      ver,
						}
						pt.blockEvents[bbIdx] = append(pt.blockEvents[bbIdx], ev)
						pt.instrResets[st] = append(pt.instrResets[st], ev)
						killed[pid] = true
						continue
					}
				}
				pt.blockEvents[bbIdx] = append(pt.blockEvents[bbIdx], pathEvent{
					instrIdx: instrIdx,
					path:     pid,
					kind:     evKillUnknown,
				})
				killed[pid] = true
			}
		}
		// A store to a private root never aliases any other root.
		if privateRoot(addrRoot) {
			return
		}
	}

	// Alias invalidation for different shared roots or unflattenable addresses.
	if flattenable && len(addrSteps) > 0 {
		last := addrSteps[len(addrSteps)-1]
		if last.kind == stepField {
			for _, pid := range pt.byField[last.key()] {
				if killed[pid] || pt.paths[pid].private {
					continue
				}
				if flattenable && pt.paths[pid].root == addrRoot {
					continue
				}
				pt.fl.pkg.planWork++
				killed[pid] = true
				pt.blockEvents[bbIdx] = append(pt.blockEvents[bbIdx], pathEvent{
					instrIdx: instrIdx,
					path:     pid,
					kind:     evKillUnknown,
				})
			}
		}
	}

	if st.Val != nil && st.Val.Type() != nil {
		vt := types.TypeString(st.Val.Type(), nil)
		for _, pid := range pt.byType[vt] {
			if killed[pid] || pt.paths[pid].private {
				continue
			}
			if flattenable && pt.paths[pid].root == addrRoot {
				continue
			}
			pt.fl.pkg.planWork++
			killed[pid] = true
			pt.blockEvents[bbIdx] = append(pt.blockEvents[bbIdx], pathEvent{
				instrIdx: instrIdx,
				path:     pid,
				kind:     evKillUnknown,
			})
		}
	}
}

// lookupBefore returns the version of pid immediately before instrIdx in block b, or nil (UNKNOWN).
func (pt *pathTracker) lookupBefore(pid pathID, b *ssa.BasicBlock, instrIdx int) *pathVersion {
	evs := pt.blockEvents[b.Index]
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].instrIdx < instrIdx && evs[i].path == pid {
			pt.fl.pkg.planWork++
			if evs[i].kind == evKillUnknown {
				return nil
			}
			return evs[i].ver
		}
	}
	return pt.entry(pid, b)
}

func (pt *pathTracker) end(pid pathID, b *ssa.BasicBlock) *pathVersion {
	evs := pt.blockEvents[b.Index]
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].path == pid {
			pt.fl.pkg.planWork++
			if evs[i].kind == evKillUnknown {
				return nil
			}
			return evs[i].ver
		}
	}
	return pt.entry(pid, b)
}

func (pt *pathTracker) entry(pid pathID, b *ssa.BasicBlock) *pathVersion {
	if m, ok := pt.memo[pid][b.Index]; ok {
		return m
	}
	pt.fl.pkg.planWork++
	switch len(b.Preds) {
	case 0:
		v := pt.rootEntry(pid)
		pt.memo[pid][b.Index] = v
		return v
	case 1:
		v := pt.end(pid, b.Preds[0])
		pt.memo[pid][b.Index] = v
		return v
	default:
		// Placeholder first so loop backedges see this version.
		ph := &pathVersion{slot: pt.fl.allocSlot(0)}
		pt.memo[pid][b.Index] = ph
		in := make([]*pathVersion, len(b.Preds))
		for i, pr := range b.Preds {
			pt.fl.pkg.planWork++
			in[i] = pt.end(pid, pr)
		}
		for _, v := range in {
			if v == nil {
				pt.memo[pid][b.Index] = nil
				return nil
			}
		}
		// Trivial phi removal: all non-self incoming versions identical.
		var unique *pathVersion
		trivial := true
		for _, v := range in {
			if v == ph {
				continue
			}
			if unique == nil {
				unique = v
			} else if unique != v {
				trivial = false
				break
			}
		}
		if trivial && unique != nil {
			pt.memo[pid][b.Index] = unique
			return unique
		}
		inc := make([]gusseterr.PhiEdge, len(b.Preds))
		for i, pr := range b.Preds {
			inc[i] = gusseterr.PhiEdge{
				PredBB:  uint32(pr.Index),
				SrcSlot: in[i].slot,
			}
		}
		phi := gusseterr.PhiIR{DstSlot: ph.slot, Incoming: inc}
		ph.phi = &phi
		pt.blockPhis[b.Index] = append(pt.blockPhis[b.Index], phi)
		return ph
	}
}

func (pt *pathTracker) rootEntry(pid pathID) *pathVersion {
	if v, ok := pt.entryVer[pid]; ok {
		return v
	}
	v := &pathVersion{slot: pt.fl.allocSlot(0)}
	pt.entryVer[pid] = v
	return v
}

// slotForValue returns the versioned slot for a loaded value v if v flattens to a tracked path
// and its version at v's defining instruction is known; otherwise (0, false) for tip keying.
func (pt *pathTracker) slotForValue(v ssa.Value) (uint32, bool) {
	if pt == nil || v == nil {
		return 0, false
	}
	root, steps, ok := flattenValuePath(v, pt.fl.localCells)
	if !ok || len(steps) == 0 {
		return 0, false
	}
	pid, ok := pt.byKey[pathKey{root: root, steps: stepsKey(steps)}]
	if !ok {
		return 0, false
	}
	ins, ok := v.(ssa.Instruction)
	if !ok || ins.Block() == nil {
		return 0, false
	}
	blk := ins.Block()
	instrIdx := -1
	for i, bi := range blk.Instrs {
		if bi == ins {
			instrIdx = i
			break
		}
	}
	if instrIdx < 0 {
		return 0, false
	}
	ver := pt.lookupBefore(pid, blk, instrIdx)
	if ver == nil {
		return 0, false
	}
	return ver.slot, true
}

// slotForPathAt returns the versioned slot for (root, steps) immediately before instr in blk,
// or (0, false) if untracked or UNKNOWN.
func (pt *pathTracker) slotForPathAt(root ssa.Value, steps []pathStep, blk *ssa.BasicBlock, instrIdx int) (uint32, bool) {
	if pt == nil || root == nil || len(steps) == 0 || blk == nil {
		return 0, false
	}
	pid, ok := pt.byKey[pathKey{root: root, steps: stepsKey(steps)}]
	if !ok {
		return 0, false
	}
	ver := pt.lookupBefore(pid, blk, instrIdx)
	if ver == nil {
		return 0, false
	}
	return ver.slot, true
}
