package ownership

import (
	"go/token"
	"go/types"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/kinds"
)

// Sync protocol checks (SAFE010):
//
// Channels, *sync.Mutex / *sync.RWMutex, and *sync.WaitGroup are shareable by assumption in
// internal/kinds so normal concurrent use does not trigger SAFE002/SAFE003 noise. This pass checks
// three targeted protocol invariants intra-procedurally over a parent function and its directly
// captured closures:
//
//  1. Concurrent channel send vs close: a builtin close(c) racing with a send (c <- v or a
//     SendOnly select case) on the same local channel without a proven happens-before barrier.
//     Concurrent close with receive (<-c), len(c), and cap(c) remains allowed.
//  2. Shared mutex overwrite: a store overwriting a local sync.Mutex or sync.RWMutex cell that is
//     shared with a spawned goroutine (either inside a spawned goroutine or in the parent after
//     spawning a goroutine that uses it). Initial setup stores before spawn and unshared local
//     mutexes remain allowed.
//  3. Unsafe WaitGroup.Add in a spawned goroutine: a positive (or non-constant) (*sync.WaitGroup).Add
//     call inside a spawned goroutine when the parent or another concurrent goroutine calls
//     (*sync.WaitGroup).Wait on the same WaitGroup without a proven synchronization barrier ordering
//     Add before Wait (such as a channel handshake where the child sends after Add and the parent
//     receives before Wait).

func (st *state) checkSyncProtocol(fn *ssa.Function) {
	// Skip checking inside closures that were already analyzed as part of their parent?
	// No: a closure can create its own local channels/mutexes/waitgroups and spawn child goroutines,
	// so checking every source function's own local allocations is both sound and complete.
	cellMakeChans := map[*ssa.MakeChan]bool{}
	var chanCells []*ssa.Alloc
	var makeChans []*ssa.MakeChan
	var mutexAllocs []*ssa.Alloc
	var wgAllocs []*ssa.Alloc

	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			switch x := ins.(type) {
			case *ssa.Alloc:
				switch {
				case isChanCell(x.Type()):
					chanCells = append(chanCells, x)
					if mk := singleChanCellInit(x); mk != nil {
						cellMakeChans[mk] = true
					}
				case isMutexPtr(x.Type()):
					mutexAllocs = append(mutexAllocs, x)
				case isWaitGroupPtr(x.Type()):
					wgAllocs = append(wgAllocs, x)
				}
			case *ssa.MakeChan:
				makeChans = append(makeChans, x)
			}
		}
	}

	for _, cell := range chanCells {
		if mk := singleChanCellInit(cell); mk != nil {
			st.checkChanCloseSend(fn, cell, mk)
		}
	}
	for _, mk := range makeChans {
		if !cellMakeChans[mk] {
			st.checkChanCloseSend(fn, nil, mk)
		}
	}
	for _, alloc := range mutexAllocs {
		st.checkMutexOverwrite(fn, alloc)
	}
	for _, alloc := range wgAllocs {
		st.checkWaitGroupAdd(fn, alloc)
	}
}

func isMutexPtr(t types.Type) bool {
	p, ok := t.(*types.Pointer)
	if !ok {
		return false
	}
	q := kinds.QualifiedName(types.Unalias(p.Elem()))
	return q == "sync.Mutex" || q == "sync.RWMutex"
}

func mutexTypeName(t types.Type) string {
	p, ok := t.(*types.Pointer)
	if !ok {
		return "sync.Mutex"
	}
	return kinds.QualifiedName(types.Unalias(p.Elem()))
}

// singleChanCellInit returns the unique *ssa.MakeChan stored into cell in its parent function,
// or nil if cell is stored zero or multiple times or with a non-MakeChan value.
func singleChanCellInit(cell *ssa.Alloc) *ssa.MakeChan {
	var mk *ssa.MakeChan
	refs := cell.Referrers()
	if refs == nil {
		return nil
	}
	for _, r := range *refs {
		s, ok := r.(*ssa.Store)
		if !ok || s.Addr != cell {
			continue
		}
		m, ok := s.Val.(*ssa.MakeChan)
		if !ok || mk != nil {
			return nil
		}
		mk = m
	}
	return mk
}

// closureSpawnInfo describes a spawned closure captured directly from parent fn.
type closureSpawnInfo struct {
	fn     *ssa.Function
	mc     *ssa.MakeClosure
	spawns []spawnSite
}

// closureUses classifies how a MakeClosure in parent is invoked: spawned on another goroutine,
// or called synchronously / deferred in the current goroutine.
func closureUses(mc *ssa.MakeClosure) (spawns []spawnSite, syncCalls []ssa.Instruction) {
	refs := mc.Referrers()
	if refs == nil {
		return nil, nil
	}
	for _, r := range *refs {
		if _, dbg := r.(*ssa.DebugRef); dbg {
			continue
		}
		if sp, ok := spawnOf(r); ok && sp.fn == mc {
			spawns = append(spawns, sp)
			continue
		}
		switch c := r.(type) {
		case *ssa.Call:
			if !c.Call.IsInvoke() && c.Call.Value == mc {
				syncCalls = append(syncCalls, c)
			}
		case *ssa.Defer:
			if !c.Call.IsInvoke() && c.Call.Value == mc {
				syncCalls = append(syncCalls, c)
			}
		}
	}
	return spawns, syncCalls
}

// --- Check 1: Concurrent channel send vs close ---

type chanOp struct {
	ins          ssa.Instruction
	pos          token.Pos
	goroutine    *ssa.Function // parent fn or spawned closure
	parentAnchor ssa.Instruction
}

type chanOps struct {
	parent  *ssa.Function
	defIns  ssa.Instruction // MakeChan or Alloc defining this channel instance
	closes  []chanOp
	sends   []chanOp
	recvs   []chanOp
	spawns  map[*ssa.Function]*closureSpawnInfo
	visited map[ssa.Value]bool
}

func collectChanOps(parent *ssa.Function, cell *ssa.Alloc, mk *ssa.MakeChan) *chanOps {
	co := &chanOps{
		parent:  parent,
		defIns:  mk,
		spawns:  map[*ssa.Function]*closureSpawnInfo{},
		visited: map[ssa.Value]bool{},
	}
	if cell != nil {
		co.defIns = cell
		co.walkCell(parent, cell, parent, nil)
	} else {
		co.walkVal(parent, mk, parent, nil)
	}
	return co
}

func (co *chanOps) walkCell(curFn *ssa.Function, cell ssa.Value, goroutine *ssa.Function, parentAnchor ssa.Instruction) {
	if co.visited[cell] {
		return
	}
	co.visited[cell] = true
	refs := cell.Referrers()
	if refs == nil {
		return
	}
	for _, r := range *refs {
		switch r := r.(type) {
		case *ssa.DebugRef:
		case *ssa.Store:
			if r.Addr == cell {
				if mk, ok := r.Val.(*ssa.MakeChan); ok {
					co.walkVal(curFn, mk, goroutine, parentAnchor)
				}
			}
		case *ssa.UnOp:
			if r.Op == token.MUL {
				co.walkVal(curFn, r, goroutine, parentAnchor)
			}
		case *ssa.MakeClosure:
			cf, ok := r.Fn.(*ssa.Function)
			if !ok {
				continue
			}
			spawns, syncCalls := closureUses(r)
			for j, b := range r.Bindings {
				if b != cell {
					continue
				}
				if len(spawns) > 0 && curFn == co.parent {
					co.recordSpawn(cf, r, spawns)
					co.walkCell(cf, cf.FreeVars[j], cf, nil)
				} else if len(syncCalls) > 0 {
					anchor := parentAnchor
					if goroutine == co.parent && anchor == nil {
						anchor = syncCalls[0]
					}
					co.walkCell(cf, cf.FreeVars[j], goroutine, anchor)
				}
			}
		}
	}
}

func (co *chanOps) walkVal(curFn *ssa.Function, v ssa.Value, goroutine *ssa.Function, parentAnchor ssa.Instruction) {
	if co.visited[v] {
		return
	}
	co.visited[v] = true
	refs := v.Referrers()
	if refs == nil {
		return
	}
	anchorFor := func(ins ssa.Instruction) ssa.Instruction {
		if goroutine != co.parent {
			return nil
		}
		if parentAnchor != nil {
			return parentAnchor
		}
		return ins
	}
	for _, r := range *refs {
		switch r := r.(type) {
		case *ssa.DebugRef:
		case *ssa.ChangeType:
			co.walkVal(curFn, r, goroutine, parentAnchor)
		case *ssa.MakeClosure:
			cf, ok := r.Fn.(*ssa.Function)
			if !ok {
				continue
			}
			spawns, syncCalls := closureUses(r)
			for j, b := range r.Bindings {
				if b != v {
					continue
				}
				if len(spawns) > 0 && curFn == co.parent {
					co.recordSpawn(cf, r, spawns)
					co.walkVal(cf, cf.FreeVars[j], cf, nil)
				} else if len(syncCalls) > 0 {
					anchor := parentAnchor
					if goroutine == co.parent && anchor == nil {
						anchor = syncCalls[0]
					}
					co.walkVal(cf, cf.FreeVars[j], goroutine, anchor)
				}
			}
		case *ssa.Send:
			if r.Chan == v {
				co.sends = append(co.sends, chanOp{
					ins:          r,
					pos:          posOf(r, r),
					goroutine:    goroutine,
					parentAnchor: anchorFor(r),
				})
			}
		case *ssa.UnOp:
			if r.Op == token.ARROW && r.X == v {
				co.recvs = append(co.recvs, chanOp{
					ins:          r,
					pos:          posOf(r, r),
					goroutine:    goroutine,
					parentAnchor: anchorFor(r),
				})
			}
		case *ssa.Select:
			for _, s := range r.States {
				if s.Chan != v {
					continue
				}
				if s.Dir == types.SendOnly {
					pos := s.Pos
					if !pos.IsValid() {
						pos = posOf(r, r)
					}
					co.sends = append(co.sends, chanOp{
						ins:          r,
						pos:          pos,
						goroutine:    goroutine,
						parentAnchor: anchorFor(r),
					})
				} else if s.Dir == types.RecvOnly {
					pos := s.Pos
					if !pos.IsValid() {
						pos = posOf(r, r)
					}
					co.recvs = append(co.recvs, chanOp{
						ins:          r,
						pos:          pos,
						goroutine:    goroutine,
						parentAnchor: anchorFor(r),
					})
				}
			}
		case *ssa.Call:
			if isBuiltinClose(r.Common(), v) {
				co.closes = append(co.closes, chanOp{
					ins:          r,
					pos:          posOf(r, r),
					goroutine:    goroutine,
					parentAnchor: anchorFor(r),
				})
			}
		case *ssa.Defer:
			if isBuiltinClose(r.Common(), v) {
				co.closes = append(co.closes, chanOp{
					ins:          r,
					pos:          posOf(r, r),
					goroutine:    goroutine,
					parentAnchor: anchorFor(r),
				})
			}
		}
	}
}

func (co *chanOps) recordSpawn(cf *ssa.Function, mc *ssa.MakeClosure, spawns []spawnSite) {
	info := co.spawns[cf]
	if info == nil {
		info = &closureSpawnInfo{fn: cf, mc: mc}
		co.spawns[cf] = info
	}
	info.spawns = append(info.spawns, spawns...)
}

func isBuiltinClose(cc *ssa.CallCommon, v ssa.Value) bool {
	if cc.IsInvoke() || len(cc.Args) != 1 || cc.Args[0] != v {
		return false
	}
	b, ok := cc.Value.(*ssa.Builtin)
	return ok && b.Name() == "close"
}

func (st *state) checkChanCloseSend(fn *ssa.Function, cell *ssa.Alloc, mk *ssa.MakeChan) {
	co := collectChanOps(fn, cell, mk)
	if len(co.closes) == 0 || len(co.sends) == 0 {
		return
	}

	// Precompute joins for spawned closures that send on this channel.
	senderJoins := map[*ssa.Function]map[ssa.Instruction]bool{}
	joinsOf := func(cf *ssa.Function) map[ssa.Instruction]bool {
		if j, ok := senderJoins[cf]; ok {
			return j
		}
		info := co.spawns[cf]
		if info == nil {
			senderJoins[cf] = nil
			return nil
		}
		var ops []ssa.Instruction
		var defers []*ssa.Defer
		for _, sd := range co.sends {
			if sd.goroutine == cf {
				ops = append(ops, sd.ins)
				if d, ok := sd.ins.(*ssa.Defer); ok {
					defers = append(defers, d)
				}
			}
		}
		j := syncJoinsForClosure(fn, info, ops, defers)
		senderJoins[cf] = j
		return j
	}

	for _, cl := range co.closes {
		for _, sd := range co.sends {
			if !chanOpsCanRace(fn, co, cl, sd, joinsOf) {
				continue
			}
			var rel []analysis.RelatedInformation
			if sd.pos.IsValid() {
				rel = []analysis.RelatedInformation{{Pos: sd.pos, Message: "concurrent send on the same channel"}}
			}
			st.reportRelated(cl.pos, SyncProtocol, "channel close may race with concurrent send on the same channel", rel)
			break
		}
	}
}

func chanOpsCanRace(fn *ssa.Function, co *chanOps, cl, sd chanOp, joinsOf func(*ssa.Function) map[ssa.Instruction]bool) bool {
	// Both in parent: sequential.
	if cl.goroutine == fn && sd.goroutine == fn {
		return false
	}
	// Both in the same spawned closure: only concurrent if multiple instances share the same channel.
	if cl.goroutine == sd.goroutine {
		info := co.spawns[cl.goroutine]
		if info == nil {
			return false
		}
		if len(info.spawns) > 1 {
			return true
		}
		return reachableWithoutKill(info.spawns[0].ins, info.spawns[0].ins, co.defIns)
	}
	// Close in spawned goroutine, send in parent.
	if cl.goroutine != fn && sd.goroutine == fn {
		info := co.spawns[cl.goroutine]
		if info == nil || sd.parentAnchor == nil {
			return false
		}
		// If the parent send happens strictly before the closer goroutine is spawned, it is safe.
		for _, sp := range info.spawns {
			if reachableWithoutKill(sp.ins, sd.parentAnchor, co.defIns) {
				return true
			}
		}
		return false
	}
	// Close in parent, send in spawned goroutine.
	if cl.goroutine == fn && sd.goroutine != fn {
		info := co.spawns[sd.goroutine]
		if info == nil || cl.parentAnchor == nil {
			return false
		}
		joins := joinsOf(sd.goroutine)
		for _, sp := range info.spawns {
			if reachableWithoutStop(sp.ins, cl.parentAnchor, co.defIns, joins) {
				return true
			}
		}
		return false
	}
	// Close in spawned goroutine cf1, send in different spawned goroutine cf2.
	clInfo := co.spawns[cl.goroutine]
	sdInfo := co.spawns[sd.goroutine]
	if clInfo == nil || sdInfo == nil {
		return false
	}
	// If the closer goroutine itself waits on a WaitGroup that the sender releases (classic
	// worker-pool idiom: `go func() { wg.Wait(); close(results) }()`), they are ordered.
	if closerWaitsForSender(fn, clInfo, sdInfo, cl, sd) {
		return false
	}
	// Ordered only if every spawn of closer is preceded by a proven join of sender.
	sdJoins := joinsOf(sd.goroutine)
	for _, spSend := range sdInfo.spawns {
		for _, spClose := range clInfo.spawns {
			// If closer can be spawned before sender is joined (or before sender is even spawned),
			// they can run concurrently.
			if len(sdJoins) == 0 {
				return true
			}
			if !reachableAfter(spSend.ins)(spClose.ins) {
				return true
			}
			if reachableWithoutStop(spSend.ins, spClose.ins, co.defIns, sdJoins) {
				return true
			}
		}
	}
	return false
}

// closerWaitsForSender reports whether the closer goroutine clInfo synchronizes with the sender
// goroutine sdInfo via a shared WaitGroup (sender calls Done after send, closer calls Wait before
// close, and closer is spawned after sender) or via a shared channel (sender sends/closes after
// send, closer receives before close).
func closerWaitsForSender(parent *ssa.Function, clInfo, sdInfo *closureSpawnInfo, cl, sd chanOp) bool {
	if clInfo.mc == nil || sdInfo.mc == nil {
		return false
	}
	// Build a set of bindings captured by sender.
	sdBindings := map[ssa.Value]int{}
	for j, b := range sdInfo.mc.Bindings {
		sdBindings[b] = j
	}
	var sdDefers []*ssa.Defer
	if d, ok := sd.ins.(*ssa.Defer); ok {
		sdDefers = []*ssa.Defer{d}
	}
	sdOps := []ssa.Instruction{sd.ins}
	clReach := reachableAfter(cl.ins)

	for i, b := range clInfo.mc.Bindings {
		sdIdx, shared := sdBindings[b]
		if !shared {
			continue
		}
		// Case 1: shared *sync.WaitGroup.
		if wgAlloc, ok := b.(*ssa.Alloc); ok && isWaitGroupPtr(wgAlloc.Type()) {
			// Check that closer is spawned after sender (so parent's wg.Add before sender runs first).
			allAfter := true
			for _, spSend := range sdInfo.spawns {
				for _, spClose := range clInfo.spawns {
					if !reachableAfter(spSend.ins)(spClose.ins) {
						allAfter = false
						break
					}
				}
			}
			if !allAfter {
				continue
			}
			dones := wgMethodCalls(sdInfo.fn.FreeVars[sdIdx], "(*sync.WaitGroup).Done")
			waits := wgMethodCalls(clInfo.fn.FreeVars[i], "(*sync.WaitGroup).Wait")
			if len(dones) == 0 || len(waits) == 0 {
				continue
			}
			if !releasedClean(dones, sdOps, sdDefers) {
				continue
			}
			for _, w := range waits {
				if reachableAfter(w)(cl.ins) && !clReach(w) {
					return true
				}
			}
		}
	}
	return false
}

// wgMethodCalls returns all *ssa.Call / *ssa.Defer instructions calling method fullName on v.
func wgMethodCalls(v ssa.Value, fullName string) []ssa.Instruction {
	refs := v.Referrers()
	if refs == nil {
		return nil
	}
	var out []ssa.Instruction
	for _, r := range *refs {
		var cc *ssa.CallCommon
		switch c := r.(type) {
		case *ssa.Call:
			cc = c.Common()
		case *ssa.Defer:
			cc = c.Common()
		default:
			continue
		}
		if cc.IsInvoke() || len(cc.Args) == 0 || cc.Args[0] != v {
			continue
		}
		callee := cc.StaticCallee()
		if callee == nil {
			continue
		}
		if obj, ok := callee.Object().(*types.Func); ok && obj.FullName() == fullName {
			out = append(out, r)
		}
	}
	return out
}

// --- Check 2: Overwriting a shared sync.Mutex / sync.RWMutex ---

type mutexOp struct {
	ins          ssa.Instruction
	pos          token.Pos
	goroutine    *ssa.Function
	parentAnchor ssa.Instruction
}

type mutexOps struct {
	parent  *ssa.Function
	alloc   *ssa.Alloc
	stores  []mutexOp
	uses    []mutexOp
	spawns  map[*ssa.Function]*closureSpawnInfo
	visited map[ssa.Value]bool
}

func (st *state) checkMutexOverwrite(fn *ssa.Function, alloc *ssa.Alloc) {
	mo := &mutexOps{
		parent:  fn,
		alloc:   alloc,
		spawns:  map[*ssa.Function]*closureSpawnInfo{},
		visited: map[ssa.Value]bool{},
	}
	mo.walk(fn, alloc, fn, nil)
	if len(mo.spawns) == 0 || len(mo.stores) == 0 {
		return
	}

	typeName := mutexTypeName(alloc.Type())

	for _, store := range mo.stores {
		if store.goroutine != fn {
			// Overwritten inside a spawned goroutine: flag if the mutex is shared with parent
			// (used after spawn) or with another spawned goroutine (or loop-spawned).
			if relPos, shared := mo.sharedWithOther(store.goroutine); shared {
				var rel []analysis.RelatedInformation
				if relPos.IsValid() {
					rel = []analysis.RelatedInformation{{Pos: relPos, Message: "concurrent use of the same " + typeName}}
				}
				st.reportRelated(store.pos, SyncProtocol, "overwriting shared "+typeName+" may race with concurrent use", rel)
			}
			continue
		}

		// Overwritten in parent: flag if reachable after spawning a goroutine that uses the mutex
		// without a proven join in between.
		if store.parentAnchor == nil {
			continue
		}
		for _, cf := range mo.spawnOrder() {
			info := mo.spawns[cf]
			var ops []ssa.Instruction
			var defers []*ssa.Defer
			for _, u := range mo.uses {
				if u.goroutine == cf {
					ops = append(ops, u.ins)
					if d, ok := u.ins.(*ssa.Defer); ok {
						defers = append(defers, d)
					}
				}
			}
			for _, s := range mo.stores {
				if s.goroutine == cf {
					ops = append(ops, s.ins)
				}
			}
			if len(ops) == 0 {
				continue
			}
			joins := syncJoinsForClosure(fn, info, ops, defers)
			reported := false
			for _, sp := range info.spawns {
				if reachableWithoutStop(sp.ins, store.parentAnchor, alloc, joins) {
					var rel []analysis.RelatedInformation
					if p := posOf(sp.ins, sp.ins); p.IsValid() {
						rel = []analysis.RelatedInformation{{Pos: p, Message: "goroutine sharing the same " + typeName + " started here"}}
					}
					st.reportRelated(store.pos, SyncProtocol, "overwriting shared "+typeName+" may race with concurrent use", rel)
					reported = true
					break
				}
			}
			if reported {
				break
			}
		}
	}
}

func (mo *mutexOps) spawnOrder() []*ssa.Function {
	var out []*ssa.Function
	seen := map[*ssa.Function]bool{}
	for _, b := range mo.parent.Blocks {
		for _, ins := range b.Instrs {
			mc, ok := ins.(*ssa.MakeClosure)
			if !ok {
				continue
			}
			cf, ok := mc.Fn.(*ssa.Function)
			if !ok || seen[cf] || mo.spawns[cf] == nil {
				continue
			}
			seen[cf] = true
			out = append(out, cf)
		}
	}
	return out
}

func (mo *mutexOps) sharedWithOther(cf *ssa.Function) (token.Pos, bool) {
	info := mo.spawns[cf]
	if info == nil {
		return token.NoPos, false
	}
	// Parent uses the mutex after spawning cf.
	for _, u := range mo.uses {
		if u.goroutine == mo.parent && u.parentAnchor != nil {
			for _, sp := range info.spawns {
				if reachableWithoutKill(sp.ins, u.parentAnchor, mo.alloc) {
					return u.pos, true
				}
			}
		}
	}
	// Another spawned goroutine also uses or overwrites the mutex.
	for _, u := range mo.uses {
		if u.goroutine != mo.parent && u.goroutine != cf {
			return u.pos, true
		}
	}
	for _, s := range mo.stores {
		if s.goroutine != mo.parent && s.goroutine != cf {
			return s.pos, true
		}
	}
	// Same closure spawned multiple times on the same mutex cell.
	if len(info.spawns) > 1 {
		return posOf(info.spawns[1].ins, info.spawns[1].ins), true
	}
	if len(info.spawns) == 1 && reachableWithoutKill(info.spawns[0].ins, info.spawns[0].ins, mo.alloc) {
		return posOf(info.spawns[0].ins, info.spawns[0].ins), true
	}
	return token.NoPos, false
}

func (mo *mutexOps) walk(curFn *ssa.Function, v ssa.Value, goroutine *ssa.Function, parentAnchor ssa.Instruction) {
	if mo.visited[v] {
		return
	}
	mo.visited[v] = true
	refs := v.Referrers()
	if refs == nil {
		return
	}
	anchorFor := func(ins ssa.Instruction) ssa.Instruction {
		if goroutine != mo.parent {
			return nil
		}
		if parentAnchor != nil {
			return parentAnchor
		}
		return ins
	}
	for _, r := range *refs {
		switch r := r.(type) {
		case *ssa.DebugRef:
		case *ssa.Store:
			if r.Addr == v {
				mo.stores = append(mo.stores, mutexOp{
					ins:          r,
					pos:          posOf(r, r),
					goroutine:    goroutine,
					parentAnchor: anchorFor(r),
				})
			}
		case *ssa.MakeClosure:
			cf, ok := r.Fn.(*ssa.Function)
			if !ok {
				continue
			}
			spawns, syncCalls := closureUses(r)
			for j, b := range r.Bindings {
				if b != v {
					continue
				}
				if len(spawns) > 0 && curFn == mo.parent {
					info := mo.spawns[cf]
					if info == nil {
						info = &closureSpawnInfo{fn: cf, mc: r}
						mo.spawns[cf] = info
					}
					info.spawns = append(info.spawns, spawns...)
					mo.walk(cf, cf.FreeVars[j], cf, nil)
				} else if len(syncCalls) > 0 {
					anchor := parentAnchor
					if goroutine == mo.parent && anchor == nil {
						anchor = syncCalls[0]
					}
					mo.walk(cf, cf.FreeVars[j], goroutine, anchor)
				}
			}
		default:
			mo.uses = append(mo.uses, mutexOp{
				ins:          r,
				pos:          posOf(r, r),
				goroutine:    goroutine,
				parentAnchor: anchorFor(r),
			})
		}
	}
}

// --- Check 3: Unsafe WaitGroup.Add inside a spawned goroutine ---

type wgOp struct {
	ins          ssa.Instruction
	pos          token.Pos
	goroutine    *ssa.Function
	parentAnchor ssa.Instruction
}

type wgOps struct {
	parent  *ssa.Function
	alloc   *ssa.Alloc
	adds    []wgOp
	waits   []wgOp
	spawns  map[*ssa.Function]*closureSpawnInfo
	visited map[ssa.Value]bool
}

func (st *state) checkWaitGroupAdd(fn *ssa.Function, alloc *ssa.Alloc) {
	wo := &wgOps{
		parent:  fn,
		alloc:   alloc,
		spawns:  map[*ssa.Function]*closureSpawnInfo{},
		visited: map[ssa.Value]bool{},
	}
	wo.walk(fn, alloc, fn, nil)
	if len(wo.adds) == 0 || len(wo.waits) == 0 {
		return
	}

	for _, add := range wo.adds {
		if add.goroutine == fn {
			continue
		}
		info := wo.spawns[add.goroutine]
		if info == nil {
			continue
		}
		for _, wait := range wo.waits {
			if !wgAddWaitCanRace(fn, wo, info, add, wait) {
				continue
			}
			var rel []analysis.RelatedInformation
			if wait.pos.IsValid() {
				rel = []analysis.RelatedInformation{{Pos: wait.pos, Message: "concurrent WaitGroup.Wait call"}}
			}
			st.reportRelated(add.pos, SyncProtocol, "WaitGroup.Add called in a goroutine may race with Wait; call Add before starting the goroutine or synchronize before Wait", rel)
			break
		}
	}
}

func (wo *wgOps) walk(curFn *ssa.Function, v ssa.Value, goroutine *ssa.Function, parentAnchor ssa.Instruction) {
	if wo.visited[v] {
		return
	}
	wo.visited[v] = true
	refs := v.Referrers()
	if refs == nil {
		return
	}
	anchorFor := func(ins ssa.Instruction) ssa.Instruction {
		if goroutine != wo.parent {
			return nil
		}
		if parentAnchor != nil {
			return parentAnchor
		}
		return ins
	}
	for _, r := range *refs {
		switch r := r.(type) {
		case *ssa.DebugRef:
		case *ssa.MakeClosure:
			cf, ok := r.Fn.(*ssa.Function)
			if !ok {
				continue
			}
			spawns, syncCalls := closureUses(r)
			for j, b := range r.Bindings {
				if b != v {
					continue
				}
				if len(spawns) > 0 && curFn == wo.parent {
					info := wo.spawns[cf]
					if info == nil {
						info = &closureSpawnInfo{fn: cf, mc: r}
						wo.spawns[cf] = info
					}
					info.spawns = append(info.spawns, spawns...)
					wo.walk(cf, cf.FreeVars[j], cf, nil)
				} else if len(syncCalls) > 0 {
					anchor := parentAnchor
					if goroutine == wo.parent && anchor == nil {
						anchor = syncCalls[0]
					}
					wo.walk(cf, cf.FreeVars[j], goroutine, anchor)
				}
			}
		case *ssa.Call:
			wo.checkCall(r, r.Common(), v, goroutine, anchorFor(r))
		case *ssa.Defer:
			wo.checkCall(r, r.Common(), v, goroutine, anchorFor(r))
		}
	}
}

func (wo *wgOps) checkCall(ins ssa.Instruction, cc *ssa.CallCommon, v ssa.Value, goroutine *ssa.Function, anchor ssa.Instruction) {
	if cc.IsInvoke() || len(cc.Args) == 0 || cc.Args[0] != v {
		return
	}
	callee := cc.StaticCallee()
	if callee == nil {
		return
	}
	obj, ok := callee.Object().(*types.Func)
	if !ok {
		return
	}
	switch obj.FullName() {
	case "(*sync.WaitGroup).Add":
		// Negative/zero constant deltas (e.g. Add(-1)) act like Done() and may run concurrently with Wait().
		if len(cc.Args) >= 2 {
			if c, ok := cc.Args[1].(*ssa.Const); ok && c.Value != nil && c.Int64() <= 0 {
				return
			}
		}
		wo.adds = append(wo.adds, wgOp{
			ins:          ins,
			pos:          posOf(ins, ins),
			goroutine:    goroutine,
			parentAnchor: anchor,
		})
	case "(*sync.WaitGroup).Wait":
		wo.waits = append(wo.waits, wgOp{
			ins:          ins,
			pos:          posOf(ins, ins),
			goroutine:    goroutine,
			parentAnchor: anchor,
		})
	}
}

func wgAddWaitCanRace(parent *ssa.Function, wo *wgOps, addInfo *closureSpawnInfo, add, wait wgOp) bool {
	if wait.goroutine == add.goroutine {
		// Wait and Add in the same closure: only concurrent if spawned multiple times on the same WaitGroup.
		if len(addInfo.spawns) > 1 {
			return true
		}
		return reachableWithoutKill(addInfo.spawns[0].ins, addInfo.spawns[0].ins, wo.alloc)
	}
	if wait.goroutine == parent {
		if wait.parentAnchor == nil {
			return false
		}
		// If Wait happens strictly before the goroutine is spawned, it does not race with Add.
		reachableFromAnySpawn := false
		for _, sp := range addInfo.spawns {
			if reachableWithoutKill(sp.ins, wait.parentAnchor, wo.alloc) {
				reachableFromAnySpawn = true
				break
			}
		}
		if !reachableFromAnySpawn {
			return false
		}
		// Check for a channel handshake ordering add (in child) before wait (in parent).
		if hasChannelHandshakeBeforeWait(parent, addInfo, add.ins, wait.parentAnchor) {
			return false
		}
		return true
	}
	// Wait in another spawned goroutine: concurrent unless addInfo is joined before waitInfo spawns.
	waitInfo := wo.spawns[wait.goroutine]
	if waitInfo == nil {
		return false
	}
	return true
}

// hasChannelHandshakeBeforeWait reports whether child closure addInfo signals parent through a
// captured channel after executing addIns, and parent receives from that channel after spawning
// addInfo and before executing waitIns.
func hasChannelHandshakeBeforeWait(parent *ssa.Function, addInfo *closureSpawnInfo, addIns, waitIns ssa.Instruction) bool {
	mc := addInfo.mc
	cf := addInfo.fn
	if mc == nil || cf == nil {
		return false
	}
	addReach := reachableAfter(addIns)
	waitReach := reachableAfter(waitIns)

	for _, b := range mc.Bindings {
		var co *chanOps
		switch b := b.(type) {
		case *ssa.MakeChan:
			co = collectChanOps(parent, nil, b)
		case *ssa.Alloc:
			if isChanCell(b.Type()) {
				if mk := singleChanCellInit(b); mk != nil {
					co = collectChanOps(parent, b, mk)
				}
			}
		}
		if co == nil {
			continue
		}
		// Child must send on or close this channel after addIns, with no path from the signal back to addIns.
		signaledAfterAdd := false
		for _, sd := range co.sends {
			if sd.goroutine == cf && addReach(sd.ins) && !reachableAfter(sd.ins)(addIns) {
				signaledAfterAdd = true
				break
			}
		}
		if !signaledAfterAdd {
			for _, cl := range co.closes {
				if cl.goroutine == cf && addReach(cl.ins) && !reachableAfter(cl.ins)(addIns) {
					signaledAfterAdd = true
					break
				}
			}
		}
		if !signaledAfterAdd {
			continue
		}
		// Parent must receive from this channel after every spawn of cf and before waitIns
		// (with no path from waitIns back to the receive).
		for _, rv := range co.recvs {
			if rv.goroutine != parent || rv.parentAnchor == nil {
				continue
			}
			if !reachableAfter(rv.parentAnchor)(waitIns) || waitReach(rv.parentAnchor) {
				continue
			}
			allAfterSpawn := true
			for _, sp := range addInfo.spawns {
				if !reachableAfter(sp.ins)(rv.parentAnchor) {
					allAfterSpawn = false
					break
				}
			}
			if allAfterSpawn {
				return true
			}
		}
	}
	return false
}

// --- Shared fork-join & CFG helpers ---

// syncJoinsForClosure returns parent instructions that provably join closure info after all ops
// in info.fn have completed. Reuses forkjoin.go's syncObject, waitCalls, soleSpawn, and releasedClean.
func syncJoinsForClosure(parent *ssa.Function, info *closureSpawnInfo, ops []ssa.Instruction, defers []*ssa.Defer) map[ssa.Instruction]bool {
	if info == nil || info.mc == nil || info.fn == nil {
		return nil
	}
	var out map[ssa.Instruction]bool
	addJoin := func(ins ssa.Instruction) {
		if out == nil {
			out = map[ssa.Instruction]bool{}
		}
		out[ins] = true
	}
	for _, sp := range info.spawns {
		if sp.repeated {
			return nil
		}
		if recv := sp.receiver(); recv != nil {
			for _, w := range waitCalls(parent, recv, sp.wait) {
				addJoin(w)
			}
		}
	}
	if soleSpawn(info.mc, true) == nil {
		return out
	}
	for _, b := range info.mc.Bindings {
		so := syncObject(parent, b)
		if so == nil {
			continue
		}
		rels := so.releases[info.fn]
		if len(rels) == 0 || !releasedClean(rels, ops, defers) {
			continue
		}
		if so.isChan && len(so.releases) != 1 {
			continue
		}
		for _, a := range so.acquires {
			addJoin(a)
		}
	}
	return out
}

// reachableWithoutStop reports whether target can execute after start along some CFG path that
// executes neither kill nor any instruction in stops first.
func reachableWithoutStop(start, target, kill ssa.Instruction, stops map[ssa.Instruction]bool) bool {
	if len(stops) == 0 {
		return reachableWithoutKill(start, target, kill)
	}
	sb := start.Block()
	sIdx := indexIn(start)
	for i := sIdx + 1; i < len(sb.Instrs); i++ {
		ins := sb.Instrs[i]
		if ins == kill || stops[ins] {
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
			if ins == kill || stops[ins] {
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
