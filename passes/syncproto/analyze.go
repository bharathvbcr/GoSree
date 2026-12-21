package syncproto

import (
	"fmt"
	"go/constant"
	"go/token"
	"go/types"
	"sort"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/kinds"
)

// nonCopyableSyncTypes matches every pointer-override sync and sync/atomic type in
// internal/kinds/kinds.go:L22-L36.
var nonCopyableSyncTypes = map[string]bool{
	"sync.Mutex":          true,
	"sync.RWMutex":        true,
	"sync.WaitGroup":      true,
	"sync.Once":           true,
	"sync.Cond":           true,
	"sync.Map":            true,
	"sync.Pool":           true,
	"sync/atomic.Bool":    true,
	"sync/atomic.Int32":   true,
	"sync/atomic.Int64":   true,
	"sync/atomic.Uint32":  true,
	"sync/atomic.Uint64":  true,
	"sync/atomic.Uintptr": true,
	"sync/atomic.Pointer": true,
	"sync/atomic.Value":   true,
}

// nonCopyableTypeName returns the qualified name of t if t is (or directly contains by value)
// a non-copyable sync/atomic primitive, or "" otherwise.
func nonCopyableTypeName(t types.Type) string {
	return nonCopyableTypeNameRec(t, map[types.Type]bool{})
}

func nonCopyableTypeNameRec(t types.Type, seen map[types.Type]bool) string {
	if t == nil {
		return ""
	}
	t = types.Unalias(t)
	if seen[t] {
		return ""
	}
	seen[t] = true
	if name := kinds.QualifiedName(t); nonCopyableSyncTypes[name] {
		return name
	}
	switch u := t.Underlying().(type) {
	case *types.Struct:
		for f := range u.Fields() {
			if name := nonCopyableTypeNameRec(f.Type(), seen); name != "" {
				return name
			}
		}
	case *types.Array:
		return nonCopyableTypeNameRec(u.Elem(), seen)
	}
	return ""
}

// isWaitGroupPtr reports whether t is *sync.WaitGroup.
func isWaitGroupPtr(t types.Type) bool {
	p, ok := types.Unalias(t).Underlying().(*types.Pointer)
	if !ok {
		return false
	}
	return kinds.QualifiedName(p.Elem()) == "sync.WaitGroup"
}

// waitGroupMethod returns "Add", "Done", or "Wait" if call invokes that method on *sync.WaitGroup.
func waitGroupMethod(call *ssa.CallCommon) (method string, recv ssa.Value) {
	if call == nil || call.IsInvoke() {
		return "", nil
	}
	fn := call.StaticCallee()
	if fn == nil || len(call.Args) == 0 {
		return "", nil
	}
	obj, ok := fn.Object().(*types.Func)
	if !ok || obj == nil || obj.Pkg() == nil || obj.Pkg().Path() != "sync" {
		return "", nil
	}
	if !isWaitGroupPtr(call.Args[0].Type()) {
		return "", nil
	}
	switch obj.Name() {
	case "Add", "Done", "Wait":
		return obj.Name(), call.Args[0]
	}
	return "", nil
}

// isNegativeConst reports whether v is a negative integer constant.
func isNegativeConst(v ssa.Value) bool {
	c, ok := v.(*ssa.Const)
	if !ok || c.Value == nil || c.Value.Kind() != constant.Int {
		return false
	}
	n, ok := constant.Int64Val(c.Value)
	return ok && n < 0
}

// isBuiltinClose reports whether call is builtin close(ch) and returns ch.
func isBuiltinClose(call *ssa.CallCommon) (ssa.Value, bool) {
	if call == nil || call.IsInvoke() || len(call.Args) != 1 {
		return nil, false
	}
	b, ok := call.Value.(*ssa.Builtin)
	if !ok || b.Name() != "close" {
		return nil, false
	}
	return call.Args[0], true
}

// objKey identifies a canonical channel, sync primitive, or WaitGroup instance within a
// function's concurrency scope (root SSA value plus optional struct field index path).
type objKey struct {
	root ssa.Value
	path string
}

func (k objKey) valid() bool { return k.root != nil }

// resolveKey traces v to a canonical objKey, unwrapping FreeVar bindings (via bindings map),
// single-store local pointer cells, ChangeType, FieldAddr, and Phi nodes.
func resolveKey(v ssa.Value, bindings map[*ssa.FreeVar]ssa.Value) objKey {
	return resolveKeyRec(v, bindings, map[ssa.Value]bool{}, 0)
}

func resolveKeyRec(v ssa.Value, bindings map[*ssa.FreeVar]ssa.Value, seen map[ssa.Value]bool, depth int) objKey {
	if v == nil || depth > 24 || seen[v] {
		return objKey{}
	}
	seen[v] = true
	switch x := v.(type) {
	case *ssa.FreeVar:
		if bound, ok := bindings[x]; ok && bound != nil {
			return resolveKeyRec(bound, bindings, seen, depth+1)
		}
		return objKey{root: x}
	case *ssa.MakeChan, *ssa.Alloc, *ssa.Parameter, *ssa.Global:
		return objKey{root: x}
	case *ssa.ChangeType:
		return resolveKeyRec(x.X, bindings, seen, depth+1)
	case *ssa.FieldAddr:
		base := resolveKeyRec(x.X, bindings, seen, depth+1)
		if !base.valid() {
			return objKey{}
		}
		return objKey{root: base.root, path: fmt.Sprintf("%s.%d", base.path, x.Field)}
	case *ssa.UnOp:
		if x.Op == token.MUL {
			// If loading from a single-store local Alloc (e.g. captured chan variable),
			// follow to the stored value if it's a channel/pointer; otherwise keep the Alloc key.
			if alloc, ok := unwrapFreeVar(x.X, bindings).(*ssa.Alloc); ok {
				if stored := soleStoreVal(alloc); stored != nil {
					if _, isChan := x.Type().Underlying().(*types.Chan); isChan {
						return resolveKeyRec(stored, bindings, seen, depth+1)
					}
					if _, isPtr := x.Type().Underlying().(*types.Pointer); isPtr {
						return resolveKeyRec(stored, bindings, seen, depth+1)
					}
				}
				return objKey{root: alloc}
			}
			return resolveKeyRec(x.X, bindings, seen, depth+1)
		}
	case *ssa.Phi:
		var common objKey
		for _, edge := range x.Edges {
			k := resolveKeyRec(edge, bindings, seen, depth+1)
			if !k.valid() {
				continue
			}
			if !common.valid() {
				common = k
			} else if common != k {
				return objKey{}
			}
		}
		return common
	}
	return objKey{}
}

func unwrapFreeVar(v ssa.Value, bindings map[*ssa.FreeVar]ssa.Value) ssa.Value {
	for range 12 {
		fv, ok := v.(*ssa.FreeVar)
		if !ok {
			return v
		}
		b, ok := bindings[fv]
		if !ok || b == nil {
			return v
		}
		v = b
	}
	return v
}

// soleStoreVal returns the stored value if alloc has exactly one *ssa.Store in its Referrers.
func soleStoreVal(alloc *ssa.Alloc) ssa.Value {
	refs := alloc.Referrers()
	if refs == nil {
		return nil
	}
	var val ssa.Value
	count := 0
	for _, r := range *refs {
		if st, ok := r.(*ssa.Store); ok && st.Addr == alloc {
			val = st.Val
			count++
		}
	}
	if count == 1 {
		return val
	}
	return nil
}

// traceToParamOrFree traces v inside fn to a parameter index (>=0) or free-var index (>=0).
func traceToParamOrFree(fn *ssa.Function, v ssa.Value) (paramIdx, freeIdx int) {
	k := resolveKey(v, nil)
	if !k.valid() || k.path != "" {
		return -1, -1
	}
	if p, ok := k.root.(*ssa.Parameter); ok {
		for i, fp := range fn.Params {
			if fp == p {
				return i, -1
			}
		}
	}
	if fv, ok := k.root.(*ssa.FreeVar); ok {
		for i, ffv := range fn.FreeVars {
			if ffv == fv {
				return -1, i
			}
		}
	}
	return -1, -1
}

// computeSummaries computes intra-package parameter and free-variable effects to a bounded fixpoint.
func (st *state) computeSummaries() {
	steps := 0
	addEff := func(fn *ssa.Function, v ssa.Value, eff ParamEffect) bool {
		if eff == 0 {
			return false
		}
		pi, fi := traceToParamOrFree(fn, v)
		if pi >= 0 {
			old := st.paramEff[fn][pi]
			if old|eff != old {
				st.paramEff[fn][pi] = old | eff
				return true
			}
		} else if fi >= 0 {
			old := st.freeEff[fn][fi]
			if old|eff != old {
				st.freeEff[fn][fi] = old | eff
				return true
			}
		}
		return false
	}

	// Pass 1: direct intra-procedural effects.
	for _, fn := range st.allFuncs {
		for _, blk := range fn.Blocks {
			for _, ins := range blk.Instrs {
				switch ins := ins.(type) {
				case *ssa.Send:
					addEff(fn, ins.Chan, EffChanSend)
				case *ssa.Select:
					for _, s := range ins.States {
						if s.Dir == types.SendOnly {
							addEff(fn, s.Chan, EffChanSend)
						}
					}
				case *ssa.Store:
					if ptr, ok := types.Unalias(ins.Addr.Type()).Underlying().(*types.Pointer); ok {
						if nonCopyableTypeName(ptr.Elem()) != "" {
							addEff(fn, ins.Addr, EffSyncWrite)
						}
					}
				case *ssa.UnOp:
					if ins.Op == token.MUL {
						if nonCopyableTypeName(ins.Type()) != "" {
							addEff(fn, ins.X, EffSyncWrite)
						}
					}
				case *ssa.Call:
					st.directCallEffect(fn, &ins.Call, addEff)
				case *ssa.Defer:
					st.directCallEffect(fn, &ins.Call, addEff)
				case *ssa.Go:
					st.directCallEffect(fn, &ins.Call, addEff)
					for _, arg := range ins.Call.Args {
						addEff(fn, arg, EffSpawnsParam)
					}
					if mc, ok := ins.Call.Value.(*ssa.MakeClosure); ok {
						for _, b := range mc.Bindings {
							addEff(fn, b, EffSpawnsParam)
						}
					}
				}
			}
		}
	}

	// Pass 2: bounded fixpoint propagation across calls, defers, and goroutines.
	for iter := 0; iter < maxFixpointIters && steps < maxFixpointSteps; iter++ {
		changed := false
		for _, fn := range st.allFuncs {
			for _, blk := range fn.Blocks {
				for _, ins := range blk.Instrs {
					steps++
					if steps >= maxFixpointSteps {
						return
					}
					var call *ssa.CallCommon
					isGo := false
					switch ins := ins.(type) {
					case *ssa.Call:
						call = &ins.Call
					case *ssa.Defer:
						call = &ins.Call
					case *ssa.Go:
						call = &ins.Call
						isGo = true
					default:
						continue
					}
					if call.IsInvoke() {
						continue
					}
					// Closure call / go: propagate both Params and FreeVars.
					if mc, ok := call.Value.(*ssa.MakeClosure); ok {
						if cfn, ok := mc.Fn.(*ssa.Function); ok {
							if pe := st.calleeParamEffects(cfn); len(pe) > 0 {
								for i, arg := range call.Args {
									if i < len(pe) && pe[i] != 0 {
										e := pe[i]
										if isGo {
											e |= EffSpawnsParam
										}
										if addEff(fn, arg, e) {
											changed = true
										}
									}
								}
							}
							if fe := st.freeEff[cfn]; len(fe) > 0 {
								for i, b := range mc.Bindings {
									if i < len(fe) && fe[i] != 0 {
										e := fe[i]
										if isGo {
											e |= EffSpawnsParam
										}
										if addEff(fn, b, e) {
											changed = true
										}
									}
								}
							}
						}
						continue
					}
					// Static callee.
					if callee := call.StaticCallee(); callee != nil {
						if pe := st.calleeParamEffects(callee); len(pe) > 0 {
							for i, arg := range call.Args {
								if i < len(pe) && pe[i] != 0 {
									e := pe[i]
									if isGo {
										e |= EffSpawnsParam
									}
									if addEff(fn, arg, e) {
										changed = true
									}
								}
							}
						}
					}
				}
			}
		}
		if !changed {
			break
		}
	}
}

func (st *state) directCallEffect(fn *ssa.Function, call *ssa.CallCommon, addEff func(*ssa.Function, ssa.Value, ParamEffect) bool) {
	if ch, ok := isBuiltinClose(call); ok {
		addEff(fn, ch, EffChanClose)
		return
	}
	if m, recv := waitGroupMethod(call); m != "" {
		switch m {
		case "Add":
			if len(call.Args) >= 2 {
				if isNegativeConst(call.Args[1]) {
					addEff(fn, recv, EffWGDone)
				} else {
					addEff(fn, recv, EffWGAdd)
				}
			}
		case "Done":
			addEff(fn, recv, EffWGDone)
		case "Wait":
			addEff(fn, recv, EffWGWait)
		}
	}
}

// --- Per-function concurrency scope analysis ---

type chanOpKind int

const (
	chanOpSend chanOpKind = iota + 1
	chanOpClose
)

type chanOp struct {
	key   objKey
	kind  chanOpKind
	gorID int // 0 = parent, 1..N = child goroutine index
	pos   token.Pos
	ins   ssa.Instruction // instruction in goroutine's entry func (or parent)
	desc  string
}

type syncWriteOp struct {
	key      objKey
	typeName string
	gorID    int
	pos      token.Pos
	ins      ssa.Instruction
	isCopy   bool // true for by-value copy (MUL), false for overwrite (Store)
}

type wgOpKind int

const (
	wgOpAdd wgOpKind = iota + 1
	wgOpDone
	wgOpWait
)

type wgOp struct {
	key   objKey
	kind  wgOpKind
	gorID int
	pos   token.Pos
	ins   ssa.Instruction
}

type goroutineInfo struct {
	id       int
	goIns    *ssa.Go
	fn       *ssa.Function
	bindings map[*ssa.FreeVar]ssa.Value
	inLoop   bool
	// chSigs records channels signaled (sent or closed) inside this goroutine,
	// along with the instruction inside fn (for ordering against wg.Add).
	chSigs []chanSig
}

type chanSig struct {
	key objKey
	ins ssa.Instruction // instruction in child fn (or nil if via helper)
}

func (st *state) checkAll() {
	for _, fn := range st.allFuncs {
		if len(fn.Blocks) == 0 {
			continue
		}
		st.checkFunction(fn)
	}
}

func (st *state) checkFunction(parent *ssa.Function) {
	// Check non-copyable sync/atomic types passed by value as receivers or parameters (SYNC002),
	// even when the function spawns no goroutines.
	st.checkValueParams(parent)

	// Quick scan: does parent spawn any goroutines?
	var spawns []*ssa.Go
	for _, blk := range parent.Blocks {
		for _, ins := range blk.Instrs {
			if g, ok := ins.(*ssa.Go); ok {
				spawns = append(spawns, g)
			}
		}
	}
	if len(spawns) == 0 {
		// Single-goroutine functions can still misuse a local WaitGroup via Done/negative Add without Add.
		if st.hasWaitGroupActivity(parent, map[*ssa.Function]bool{}) {
			gors := []*goroutineInfo{{id: 0, fn: parent}}
			var chanOps []chanOp
			var syncWrites []syncWriteOp
			var wgOps []wgOp
			noopShared := func(objKey, int) {}
			st.collectOps(parent, 0, nil, nil, map[*ssa.Function]bool{}, &chanOps, &syncWrites, &wgOps, nil, nil, noopShared)
			st.checkWaitGroups(parent, gors, wgOps, nil)
		}
		return
	}

	gors := make([]*goroutineInfo, 0, len(spawns)+1)
	gors = append(gors, &goroutineInfo{id: 0, fn: parent})

	for idx, g := range spawns {
		gi := &goroutineInfo{
			id:     idx + 1,
			goIns:  g,
			inLoop: reachableAfter(g)(g),
		}
		if mc, ok := g.Call.Value.(*ssa.MakeClosure); ok {
			if cfn, ok := mc.Fn.(*ssa.Function); ok {
				gi.fn = cfn
				gi.bindings = make(map[*ssa.FreeVar]ssa.Value, len(mc.Bindings))
				for i, b := range mc.Bindings {
					if i < len(cfn.FreeVars) {
						gi.bindings[cfn.FreeVars[i]] = b
					}
				}
			}
		} else if callee := g.Call.StaticCallee(); callee != nil {
			gi.fn = callee
		}
		gors = append(gors, gi)
	}

	var chanOps []chanOp
	var syncWrites []syncWriteOp
	var wgOps []wgOp

	// sharedObjs tracks objKeys that are shared with at least one spawned goroutine,
	// mapping objKey -> list of goroutine IDs that touch/capture/receive it.
	sharedObjs := map[objKey]map[int]bool{}
	markShared := func(k objKey, gorID int) {
		if !k.valid() {
			return
		}
		if sharedObjs[k] == nil {
			sharedObjs[k] = map[int]bool{}
		}
		sharedObjs[k][gorID] = true
	}

	// Mark objects captured or passed to each spawned goroutine, and check by-value sync copies at go site.
	for _, gi := range gors[1:] {
		if mc, ok := gi.goIns.Call.Value.(*ssa.MakeClosure); ok {
			for _, b := range mc.Bindings {
				markShared(resolveKey(b, nil), gi.id)
			}
		}
		for _, arg := range gi.goIns.Call.Args {
			markShared(resolveKey(arg, nil), gi.id)
			// Check if a non-copyable sync/atomic value is passed by value directly to `go f(mu)`.
			if name := nonCopyableTypeName(arg.Type()); name != "" {
				st.report(gi.goIns.Pos(), CategoryCopy,
					fmt.Sprintf("non-copyable %s passed by value to goroutine", name))
			}
		}
	}

	// Collect parent operations (gorID = 0).
	parentRecvs := map[objKey][]ssa.Instruction{}
	st.collectOps(parent, 0, nil, nil, map[*ssa.Function]bool{}, &chanOps, &syncWrites, &wgOps, nil, parentRecvs, markShared)

	// Collect operations for each spawned goroutine.
	for _, gi := range gors[1:] {
		if gi.fn == nil {
			continue
		}
		if len(gi.fn.Blocks) > 0 && gi.bindings != nil {
			// Closure in same package: walk its body with parent bindings.
			st.collectOps(gi.fn, gi.id, gi.bindings, nil, map[*ssa.Function]bool{}, &chanOps, &syncWrites, &wgOps, &gi.chSigs, nil, markShared)
		} else {
			// Named function / method / cross-package function: apply summary effects to go args.
			if pe := st.calleeParamEffects(gi.fn); len(pe) > 0 {
				for i, arg := range gi.goIns.Call.Args {
					if i >= len(pe) || pe[i] == 0 {
						continue
					}
					k := resolveKey(arg, nil)
					if !k.valid() {
						continue
					}
					markShared(k, gi.id)
					if pe[i]&EffChanSend != 0 {
						chanOps = append(chanOps, chanOp{key: k, kind: chanOpSend, gorID: gi.id, pos: gi.goIns.Pos(), ins: gi.goIns, desc: "concurrent channel send via " + gi.fn.Name()})
						gi.chSigs = append(gi.chSigs, chanSig{key: k, ins: nil})
					}
					if pe[i]&EffChanClose != 0 {
						chanOps = append(chanOps, chanOp{key: k, kind: chanOpClose, gorID: gi.id, pos: gi.goIns.Pos(), ins: gi.goIns, desc: "concurrent channel close via " + gi.fn.Name()})
						gi.chSigs = append(gi.chSigs, chanSig{key: k, ins: nil})
					}
					if pe[i]&EffSyncWrite != 0 {
						name := ""
						if p, ok := types.Unalias(arg.Type()).Underlying().(*types.Pointer); ok {
							name = nonCopyableTypeName(p.Elem())
						}
						if name == "" {
							name = nonCopyableTypeName(arg.Type())
						}
						if name != "" {
							syncWrites = append(syncWrites, syncWriteOp{key: k, typeName: name, gorID: gi.id, pos: gi.goIns.Pos(), ins: gi.goIns})
						}
					}
					if pe[i]&EffWGAdd != 0 {
						wgOps = append(wgOps, wgOp{key: k, kind: wgOpAdd, gorID: gi.id, pos: gi.goIns.Pos(), ins: gi.goIns})
					}
					if pe[i]&EffWGDone != 0 {
						wgOps = append(wgOps, wgOp{key: k, kind: wgOpDone, gorID: gi.id, pos: gi.goIns.Pos(), ins: gi.goIns})
					}
					if pe[i]&EffWGWait != 0 {
						wgOps = append(wgOps, wgOp{key: k, kind: wgOpWait, gorID: gi.id, pos: gi.goIns.Pos(), ins: gi.goIns})
					}
				}
			}
			// If it's an in-package named function with a body, also map its params to go args and collect direct ops for Globals/etc.
			if len(gi.fn.Blocks) > 0 {
				argMap := make(map[*ssa.Parameter]ssa.Value, len(gi.fn.Params))
				for i, p := range gi.fn.Params {
					if i < len(gi.goIns.Call.Args) {
						argMap[p] = gi.goIns.Call.Args[i]
					}
				}
				st.collectOps(gi.fn, gi.id, nil, argMap, map[*ssa.Function]bool{}, &chanOps, &syncWrites, &wgOps, &gi.chSigs, nil, markShared)
			}
		}
	}

	// Check 1: Channel lifecycle (SYNC001)
	st.checkChannels(parent, gors, chanOps, wgOps, parentRecvs)

	// Check 2: Non-copyable sync/atomic primitive overwrite or copy (SYNC002)
	st.checkSyncWrites(parent, gors, syncWrites, sharedObjs)

	// Check 3: WaitGroup Add vs Wait ordering (SYNC003)
	st.checkWaitGroups(parent, gors, wgOps, parentRecvs)
}

func (st *state) collectOps(
	fn *ssa.Function,
	gorID int,
	bindings map[*ssa.FreeVar]ssa.Value,
	paramMap map[*ssa.Parameter]ssa.Value,
	visited map[*ssa.Function]bool,
	chanOps *[]chanOp,
	syncWrites *[]syncWriteOp,
	wgOps *[]wgOp,
	chSigs *[]chanSig,
	parentRecvs map[objKey][]ssa.Instruction,
	markShared func(objKey, int),
) {
	if fn == nil || len(fn.Blocks) == 0 || visited[fn] {
		return
	}
	visited[fn] = true
	defer delete(visited, fn)

	resolve := func(v ssa.Value) objKey {
		k := resolveKey(v, bindings)
		if !k.valid() {
			return k
		}
		if p, ok := k.root.(*ssa.Parameter); ok && paramMap != nil {
			if arg, ok := paramMap[p]; ok {
				ak := resolveKey(arg, nil)
				if ak.valid() {
					return objKey{root: ak.root, path: ak.path + k.path}
				}
			}
		}
		return k
	}

	for _, blk := range fn.Blocks {
		for _, ins := range blk.Instrs {
			switch ins := ins.(type) {
			case *ssa.Send:
				k := resolve(ins.Chan)
				if k.valid() {
					markShared(k, gorID)
					*chanOps = append(*chanOps, chanOp{
						key: k, kind: chanOpSend, gorID: gorID, pos: ins.Pos(), ins: ins,
						desc: "channel send",
					})
					if chSigs != nil {
						*chSigs = append(*chSigs, chanSig{key: k, ins: ins})
					}
				}
				// Check sending a non-copyable sync value over a channel.
				if name := nonCopyableTypeName(ins.X.Type()); name != "" {
					st.report(ins.Pos(), CategoryCopy,
						fmt.Sprintf("non-copyable %s sent by value over channel", name))
				}

			case *ssa.Select:
				for _, s := range ins.States {
					k := resolve(s.Chan)
					if !k.valid() {
						continue
					}
					markShared(k, gorID)
					if s.Dir == types.SendOnly {
						*chanOps = append(*chanOps, chanOp{
							key: k, kind: chanOpSend, gorID: gorID, pos: s.Pos, ins: ins,
							desc: "channel send in select",
						})
						if chSigs != nil {
							*chSigs = append(*chSigs, chanSig{key: k, ins: ins})
						}
					} else if s.Dir == types.RecvOnly && parentRecvs != nil {
						parentRecvs[k] = append(parentRecvs[k], ins)
					}
				}

			case *ssa.UnOp:
				if ins.Op == token.ARROW && parentRecvs != nil {
					k := resolve(ins.X)
					if k.valid() {
						parentRecvs[k] = append(parentRecvs[k], ins)
					}
				}
				if ins.Op == token.MUL {
					if name := nonCopyableTypeName(ins.Type()); name != "" {
						k := resolve(ins.X)
						if k.valid() {
							markShared(k, gorID)
							*syncWrites = append(*syncWrites, syncWriteOp{
								key: k, typeName: name, gorID: gorID, pos: ins.Pos(), ins: ins, isCopy: true,
							})
						}
					}
				}

			case *ssa.Store:
				if ptr, ok := types.Unalias(ins.Addr.Type()).Underlying().(*types.Pointer); ok {
					if name := nonCopyableTypeName(ptr.Elem()); name != "" {
						k := resolve(ins.Addr)
						if k.valid() {
							markShared(k, gorID)
							*syncWrites = append(*syncWrites, syncWriteOp{
								key: k, typeName: name, gorID: gorID, pos: ins.Pos(), ins: ins, isCopy: false,
							})
						}
					}
				}

			case *ssa.Call:
				st.collectCallOps(ins, &ins.Call, gorID, bindings, paramMap, visited, resolve, chanOps, syncWrites, wgOps, chSigs, parentRecvs, markShared)

			case *ssa.Defer:
				st.collectCallOps(ins, &ins.Call, gorID, bindings, paramMap, visited, resolve, chanOps, syncWrites, wgOps, chSigs, parentRecvs, markShared)
			}
		}
	}
}

func (st *state) collectCallOps(
	ins ssa.Instruction,
	call *ssa.CallCommon,
	gorID int,
	bindings map[*ssa.FreeVar]ssa.Value,
	paramMap map[*ssa.Parameter]ssa.Value,
	visited map[*ssa.Function]bool,
	resolve func(ssa.Value) objKey,
	chanOps *[]chanOp,
	syncWrites *[]syncWriteOp,
	wgOps *[]wgOp,
	chSigs *[]chanSig,
	parentRecvs map[objKey][]ssa.Instruction,
	markShared func(objKey, int),
) {
	if ch, ok := isBuiltinClose(call); ok {
		k := resolve(ch)
		if k.valid() {
			markShared(k, gorID)
			*chanOps = append(*chanOps, chanOp{
				key: k, kind: chanOpClose, gorID: gorID, pos: ins.Pos(), ins: ins,
				desc: "channel close",
			})
			if chSigs != nil {
				*chSigs = append(*chSigs, chanSig{key: k, ins: ins})
			}
		}
		return
	}

	// Any call passing a pointer to a non-copyable sync/atomic primitive (e.g. mu.Lock(),
	// a.Load(), once.Do(...)) uses that primitive in gorID, so mark it shared.
	for _, arg := range call.Args {
		if ptr, ok := types.Unalias(arg.Type()).Underlying().(*types.Pointer); ok {
			if nonCopyableTypeName(ptr.Elem()) != "" {
				markShared(resolve(arg), gorID)
			}
		}
	}

	if m, recv := waitGroupMethod(call); m != "" {
		k := resolve(recv)
		if k.valid() {
			markShared(k, gorID)
			switch m {
			case "Add":
				if len(call.Args) >= 2 {
					if isNegativeConst(call.Args[1]) {
						*wgOps = append(*wgOps, wgOp{key: k, kind: wgOpDone, gorID: gorID, pos: ins.Pos(), ins: ins})
					} else {
						*wgOps = append(*wgOps, wgOp{key: k, kind: wgOpAdd, gorID: gorID, pos: ins.Pos(), ins: ins})
					}
				}
			case "Done":
				*wgOps = append(*wgOps, wgOp{key: k, kind: wgOpDone, gorID: gorID, pos: ins.Pos(), ins: ins})
			case "Wait":
				*wgOps = append(*wgOps, wgOp{key: k, kind: wgOpWait, gorID: gorID, pos: ins.Pos(), ins: ins})
			}
		}
		return
	}

	if call.IsInvoke() {
		return
	}

	// Direct or deferred closure call in the same goroutine: inline its operations.
	if mc, ok := call.Value.(*ssa.MakeClosure); ok {
		if cfn, ok := mc.Fn.(*ssa.Function); ok && len(cfn.Blocks) > 0 {
			subBindings := make(map[*ssa.FreeVar]ssa.Value, len(mc.Bindings))
			for i, b := range mc.Bindings {
				if i < len(cfn.FreeVars) {
					subBindings[cfn.FreeVars[i]] = unwrapFreeVar(b, bindings)
				}
			}
			st.collectOps(cfn, gorID, subBindings, nil, visited, chanOps, syncWrites, wgOps, chSigs, parentRecvs, markShared)
		}
		return
	}

	// Static callee: apply FuncFact summary effects to arguments.
	callee := call.StaticCallee()
	if callee == nil {
		return
	}
	pe := st.calleeParamEffects(callee)
	for i, arg := range call.Args {
		if i >= len(pe) || pe[i] == 0 {
			continue
		}
		k := resolve(arg)
		if !k.valid() {
			continue
		}
		markShared(k, gorID)
		if pe[i]&EffChanSend != 0 {
			*chanOps = append(*chanOps, chanOp{
				key: k, kind: chanOpSend, gorID: gorID, pos: ins.Pos(), ins: ins,
				desc: "channel send via " + callee.Name(),
			})
			if chSigs != nil {
				*chSigs = append(*chSigs, chanSig{key: k, ins: ins})
			}
		}
		if pe[i]&EffChanClose != 0 {
			*chanOps = append(*chanOps, chanOp{
				key: k, kind: chanOpClose, gorID: gorID, pos: ins.Pos(), ins: ins,
				desc: "channel close via " + callee.Name(),
			})
			if chSigs != nil {
				*chSigs = append(*chSigs, chanSig{key: k, ins: ins})
			}
		}
		if pe[i]&EffSyncWrite != 0 {
			name := ""
			if p, ok := types.Unalias(arg.Type()).Underlying().(*types.Pointer); ok {
				name = nonCopyableTypeName(p.Elem())
			}
			if name == "" {
				name = nonCopyableTypeName(arg.Type())
			}
			if name != "" {
				*syncWrites = append(*syncWrites, syncWriteOp{
					key: k, typeName: name, gorID: gorID, pos: ins.Pos(), ins: ins,
				})
			}
		}
		if pe[i]&EffWGAdd != 0 {
			*wgOps = append(*wgOps, wgOp{key: k, kind: wgOpAdd, gorID: gorID, pos: ins.Pos(), ins: ins})
		}
		if pe[i]&EffWGDone != 0 {
			*wgOps = append(*wgOps, wgOp{key: k, kind: wgOpDone, gorID: gorID, pos: ins.Pos(), ins: ins})
		}
		if pe[i]&EffWGWait != 0 {
			*wgOps = append(*wgOps, wgOp{key: k, kind: wgOpWait, gorID: gorID, pos: ins.Pos(), ins: ins})
		}
	}
}

// --- Checker 1: Channel lifecycle (SYNC001) ---

func (st *state) checkChannels(parent *ssa.Function, gors []*goroutineInfo, ops []chanOp, wgOps []wgOp, parentRecvs map[objKey][]ssa.Instruction) {
	if len(ops) == 0 {
		return
	}
	byChan := map[objKey][]chanOp{}
	var keys []objKey
	for _, op := range ops {
		if _, exists := byChan[op.key]; !exists {
			keys = append(keys, op.key)
		}
		byChan[op.key] = append(byChan[op.key], op)
	}
	sort.SliceStable(keys, func(i, j int) bool {
		return keys[i].root.Pos() < keys[j].root.Pos()
	})

	for _, k := range keys {
		cops := byChan[k]
		for i := 0; i < len(cops); i++ {
			a := cops[i]
			if a.kind != chanOpClose {
				continue
			}
			for j := 0; j < len(cops); j++ {
				b := cops[j]
				if b.kind == chanOpClose && j <= i {
					// Avoid reporting (close1, close2) twice, except loop self-conflict below.
					if i == j {
						// Self-conflict only if goroutine is spawned in a loop and channel is outer.
						if a.gorID > 0 && gors[a.gorID].inLoop && isOuterAlloc(k.root, gors[a.gorID].goIns) {
							st.report(a.pos, CategoryChan,
								"concurrent double-close on channel across loop-spawned goroutines")
						}
					}
					continue
				}
				if a.gorID == b.gorID {
					// Same goroutine: conflict only if spawned in a loop sharing an outer channel.
					if a.gorID > 0 && gors[a.gorID].inLoop && isOuterAlloc(k.root, gors[a.gorID].goIns) {
						msg := "concurrent channel send and close across loop-spawned goroutines"
						if b.kind == chanOpClose {
							msg = "concurrent double-close on channel across loop-spawned goroutines"
						}
						st.report(a.pos, CategoryChan, msg, analysis.RelatedInformation{
							Pos:     b.pos,
							Message: fmt.Sprintf("conflicting %s here", b.desc),
						})
					}
					continue
				}

				// Different goroutines: check if ordered by spawn, channel join, or WaitGroup Done->Wait.
				if st.chanOpsOrdered(gors, a, b, wgOps, parentRecvs) {
					continue
				}

				var msg string
				if b.kind == chanOpClose {
					msg = "concurrent close on channel from multiple goroutines (possible double-close panic)"
				} else {
					msg = "concurrent channel close and send across goroutines (possible send on closed channel)"
				}
				st.report(a.pos, CategoryChan, msg, analysis.RelatedInformation{
					Pos:     b.pos,
					Message: fmt.Sprintf("conflicting %s here", b.desc),
				})
			}
		}
	}
}

// chanOpsOrdered reports whether a and b (in different goroutines) are provably ordered
// so they cannot execute concurrently.
func (st *state) chanOpsOrdered(gors []*goroutineInfo, a, b chanOp, wgOps []wgOp, parentRecvs map[objKey][]ssa.Instruction) bool {
	// WaitGroup Done->Wait barrier (e.g. fan-out workers with defer wg.Done(), closer with wg.Wait(); close(ch)).
	if hasWaitGroupBarrier(wgOps, a, b) || hasWaitGroupBarrier(wgOps, b, a) {
		return true
	}

	// Parent vs child:
	if a.gorID == 0 || b.gorID == 0 {
		parentOp, childOp := a, b
		if b.gorID == 0 {
			parentOp, childOp = b, a
		}
		gi := gors[childOp.gorID]
		// If parentOp cannot be reached after goIns, then parentOp strictly happens-before goIns.
		if parentOp.ins != nil && gi.goIns != nil && !reachableAfter(gi.goIns)(parentOp.ins) {
			return true
		}
		// If child signals a channel after childOp and parent receives on it before parentOp,
		// then childOp happens-before parentOp.
		if parentOp.ins != nil && gi.goIns != nil && hasChannelBarrier(gi, childOp.ins, parentOp.ins, parentRecvs) {
			return true
		}
		return false
	}

	// Child vs child: ordered if one child joins in parent before the other child is spawned.
	gA, gB := gors[a.gorID], gors[b.gorID]
	if gA.goIns != nil && gB.goIns != nil {
		if hasChannelBarrier(gA, a.ins, gB.goIns, parentRecvs) && !reachableAfter(gB.goIns)(gA.goIns) {
			return true
		}
		if hasChannelBarrier(gB, b.ins, gA.goIns, parentRecvs) && !reachableAfter(gA.goIns)(gB.goIns) {
			return true
		}
	}
	return false
}

// hasWaitGroupBarrier reports whether firstOp happens-before secondOp via a shared WaitGroup:
// firstOp's goroutine calls wg.Done() (via defer or after firstOp) and secondOp's goroutine
// calls wg.Wait() dominating secondOp, with no child wg.Add on that WaitGroup.
func hasWaitGroupBarrier(wgOps []wgOp, firstOp, secondOp chanOp) bool {
	if len(wgOps) == 0 || firstOp.gorID == secondOp.gorID {
		return false
	}
	for _, waitOp := range wgOps {
		if waitOp.kind != wgOpWait || waitOp.gorID != secondOp.gorID {
			continue
		}
		if waitOp.ins == nil || secondOp.ins == nil || !dominates(waitOp.ins, secondOp.ins) {
			continue
		}
		// Ensure no racy child Add on this WaitGroup.
		hasChildAdd := false
		for _, op := range wgOps {
			if op.key == waitOp.key && op.kind == wgOpAdd && op.gorID > 0 {
				hasChildAdd = true
				break
			}
		}
		if hasChildAdd {
			continue
		}
		// Check that firstOp's goroutine calls Done on waitOp.key via defer or after firstOp.
		for _, doneOp := range wgOps {
			if doneOp.key != waitOp.key || doneOp.kind != wgOpDone || doneOp.gorID != firstOp.gorID {
				continue
			}
			if _, isDefer := doneOp.ins.(*ssa.Defer); isDefer {
				return true
			}
			if firstOp.ins != nil && doneOp.ins != nil && reachableAfter(firstOp.ins)(doneOp.ins) && !reachableAfter(doneOp.ins)(firstOp.ins) {
				return true
			}
		}
	}
	return false
}

// --- Checker 2: Non-copyable sync/atomic primitive overwrite or copy (SYNC002) ---

func (st *state) checkSyncWrites(parent *ssa.Function, gors []*goroutineInfo, writes []syncWriteOp, sharedObjs map[objKey]map[int]bool) {
	if len(writes) == 0 {
		return
	}
	for _, w := range writes {
		sharers := sharedObjs[w.key]
		// A primitive is shared across goroutines if:
		// 1. It is touched/captured by at least one spawned goroutine AND either:
		//    - touched by >1 goroutine (e.g. parent + child, or child1 + child2), OR
		//    - touched by a loop-spawned goroutine and allocated outside the loop, OR
		//    - is a package Global or Parameter captured by a goroutine.
		isShared := false
		if len(sharers) >= 2 {
			isShared = true
		} else if len(sharers) == 1 {
			for gid := range sharers {
				if gid > 0 {
					if gors[gid].inLoop && isOuterAlloc(w.key.root, gors[gid].goIns) {
						isShared = true
					}
					if _, isGlobal := w.key.root.(*ssa.Global); isGlobal {
						isShared = true
					}
					if _, isParam := w.key.root.(*ssa.Parameter); isParam {
						isShared = true
					}
				}
			}
		}
		if !isShared {
			continue
		}

		// If the write/copy is in the parent (gorID == 0), allow initial setup strictly before
		// every goroutine spawn that shares this primitive.
		if w.gorID == 0 && w.ins != nil {
			afterAnySharer := false
			for gid := range sharers {
				if gid == 0 {
					continue
				}
				if gi := gors[gid]; gi.goIns != nil && reachableAfter(gi.goIns)(w.ins) {
					afterAnySharer = true
					break
				}
			}
			if !afterAnySharer {
				continue
			}
		}

		if w.isCopy {
			st.report(w.pos, CategoryCopy,
				fmt.Sprintf("by-value copy of shared non-copyable %s", w.typeName))
		} else {
			st.report(w.pos, CategoryCopy,
				fmt.Sprintf("overwrite of shared non-copyable %s", w.typeName))
		}
	}
}

// --- Checker 3: WaitGroup Add vs Wait ordering (SYNC003) ---

func (st *state) checkWaitGroups(parent *ssa.Function, gors []*goroutineInfo, ops []wgOp, parentRecvs map[objKey][]ssa.Instruction) {
	if len(ops) == 0 {
		return
	}
	byWG := map[objKey][]wgOp{}
	var keys []objKey
	for _, op := range ops {
		if _, exists := byWG[op.key]; !exists {
			keys = append(keys, op.key)
		}
		byWG[op.key] = append(byWG[op.key], op)
	}
	sort.SliceStable(keys, func(i, j int) bool {
		return keys[i].root.Pos() < keys[j].root.Pos()
	})

	for _, k := range keys {
		wops := byWG[k]
		var hasAdd bool
		var childAdds []wgOp
		var dones []wgOp
		var waits []wgOp
		for _, op := range wops {
			switch op.kind {
			case wgOpAdd:
				hasAdd = true
				if op.gorID > 0 {
					childAdds = append(childAdds, op)
				}
			case wgOpDone:
				dones = append(dones, op)
			case wgOpWait:
				waits = append(waits, op)
			}
		}
		if len(dones) > 0 && !hasAdd && st.isLocalNonEscapingWG(parent, gors, k) {
			sort.SliceStable(dones, func(i, j int) bool {
				return dones[i].pos < dones[j].pos
			})
			for _, doneOp := range dones {
				st.report(doneOp.pos, CategoryWaitGroup,
					"sync.WaitGroup.Done (or negative Add) called without a matching Add (negative WaitGroup counter panic)")
			}
		}
		if len(childAdds) == 0 || len(waits) == 0 {
			continue
		}

		for _, addOp := range childAdds {
			gi := gors[addOp.gorID]
			for _, waitOp := range waits {
				if waitOp.gorID == addOp.gorID {
					continue
				}
				if waitOp.gorID == 0 {
					// Wait in parent: check if Wait strictly precedes spawn (impossible to race
					// with a goroutine not yet started).
					if waitOp.ins != nil && gi.goIns != nil && !reachableAfter(gi.goIns)(waitOp.ins) {
						continue
					}
					// Check if a channel handshake orders child's Add before parent's Wait
					// (e.g., TestNoRaceWaitGroupConcurrentAdd).
					if waitOp.ins != nil && gi.goIns != nil && hasChannelBarrier(gi, addOp.ins, waitOp.ins, parentRecvs) {
						continue
					}
				}
				st.report(addOp.pos, CategoryWaitGroup,
					"sync.WaitGroup.Add called in child goroutine concurrently with Wait",
					analysis.RelatedInformation{
						Pos:     waitOp.pos,
						Message: "concurrent WaitGroup.Wait here",
					})
			}
		}
	}
}

// --- CFG & Synchronization Ordering Helpers ---

// hasChannelBarrier reports whether child goroutine gi signals (sends or closes) a channel
// after childOpIns, and the parent receives on that same channel after gi.goIns and before
// parentTargetIns (without parentTargetIns dominating the receive).
func hasChannelBarrier(gi *goroutineInfo, childOpIns, parentTargetIns ssa.Instruction, parentRecvs map[objKey][]ssa.Instruction) bool {
	if gi == nil || gi.goIns == nil || parentTargetIns == nil {
		return false
	}
	afterGo := reachableAfter(gi.goIns)
	for _, sig := range gi.chSigs {
		// In child: childOpIns must precede sig.ins (if both are in child's CFG).
		if childOpIns != nil && sig.ins != nil && childOpIns.Parent() == sig.ins.Parent() {
			if !reachableAfter(childOpIns)(sig.ins) {
				continue
			}
		}
		recvs := parentRecvs[sig.key]
		for _, recvIns := range recvs {
			if recvIns.Parent() != parentTargetIns.Parent() {
				continue
			}
			// Receive must be reachable after goIns, parentTargetIns must be reachable after
			// receive, and parentTargetIns must NOT dominate receive (which would mean receive
			// only happens after parentTargetIns, as in TestRaceWaitGroupWrongAdd).
			if afterGo(recvIns) && reachableAfter(recvIns)(parentTargetIns) && !dominates(parentTargetIns, recvIns) {
				return true
			}
		}
	}
	return false
}

// isOuterAlloc reports whether root (e.g. a MakeChan or Alloc) is allocated outside the loop
// containing goIns (i.e. root does not belong to a block reachable from goIns).
func isOuterAlloc(root ssa.Value, goIns *ssa.Go) bool {
	if root == nil || goIns == nil {
		return false
	}
	switch r := root.(type) {
	case *ssa.Global, *ssa.Parameter, *ssa.FreeVar:
		return true
	case ssa.Instruction:
		if r.Parent() != goIns.Parent() {
			return true
		}
		// If r cannot be reached after goIns, it was allocated before the loop.
		return !reachableAfter(goIns)(r)
	}
	return false
}

// dominates reports whether a runs before b on every path to b in the same function.
func dominates(a, b ssa.Instruction) bool {
	if a == nil || b == nil || a.Parent() != b.Parent() {
		return false
	}
	if a.Block() == b.Block() {
		return indexIn(a) < indexIn(b)
	}
	return a.Block().Dominates(b.Block())
}

func indexIn(ins ssa.Instruction) int {
	for i, x := range ins.Block().Instrs {
		if x == ins {
			return i
		}
	}
	return -1
}

// reachableAfter returns a predicate reporting whether target can execute strictly after start
// in the same function's CFG.
func reachableAfter(start ssa.Instruction) func(ssa.Instruction) bool {
	if start == nil || start.Block() == nil {
		return func(ssa.Instruction) bool { return false }
	}
	sb := start.Block()
	sIdx := indexIn(start)
	seen := map[*ssa.BasicBlock]bool{}
	var work []*ssa.BasicBlock
	for _, succ := range sb.Succs {
		if !seen[succ] {
			seen[succ] = true
			work = append(work, succ)
		}
	}
	for len(work) > 0 {
		b := work[len(work)-1]
		work = work[:len(work)-1]
		for _, succ := range b.Succs {
			if !seen[succ] {
				seen[succ] = true
				work = append(work, succ)
			}
		}
	}
	return func(target ssa.Instruction) bool {
		if target == nil || target.Block() == nil || target.Parent() != start.Parent() {
			return false
		}
		tb := target.Block()
		if seen[tb] {
			return true
		}
		if tb == sb {
			return indexIn(target) > sIdx
		}
		return false
	}
}

// checkValueParams reports SYNC002 when a non-synthetic function or method accepts a non-copyable
// sync or sync/atomic type (or a struct/array containing one) by value as a receiver or parameter.
func (st *state) checkValueParams(fn *ssa.Function) {
	if fn == nil || fn.Synthetic != "" {
		return
	}
	// If fn is an anonymous closure that is only spawned via a `go` statement, checkFunction
	// already reports SYNC002 at the `go` site for any non-copyable value argument passed to it.
	if isOnlyGoSpawnedClosure(fn) {
		return
	}
	hasRecv := fn.Signature.Recv() != nil
	for i, p := range fn.Params {
		name := nonCopyableTypeName(p.Type())
		if name == "" {
			continue
		}
		pos := p.Pos()
		if !pos.IsValid() {
			pos = fn.Pos()
		}
		if i == 0 && hasRecv {
			st.report(pos, CategoryCopy,
				fmt.Sprintf("non-copyable %s copied by value in method receiver", name))
		} else {
			st.report(pos, CategoryCopy,
				fmt.Sprintf("non-copyable %s passed by value as parameter", name))
		}
	}
}

func isOnlyGoSpawnedClosure(fn *ssa.Function) bool {
	parent := fn.Parent()
	if parent == nil || len(parent.Blocks) == 0 {
		return false
	}
	sawGo := false
	for _, blk := range parent.Blocks {
		for _, ins := range blk.Instrs {
			switch x := ins.(type) {
			case *ssa.Go:
				if x.Call.Value == fn {
					sawGo = true
				}
			case *ssa.Call:
				if x.Call.Value == fn {
					return false
				}
				for _, arg := range x.Call.Args {
					if arg == fn {
						return false
					}
				}
			case *ssa.Defer:
				if x.Call.Value == fn {
					return false
				}
			case *ssa.MakeClosure:
				if x.Fn != fn {
					continue
				}
				refs := x.Referrers()
				if refs == nil {
					return false
				}
				for _, r := range *refs {
					if _, isDbg := r.(*ssa.DebugRef); isDbg {
						continue
					}
					g, ok := r.(*ssa.Go)
					if !ok || g.Call.Value != x {
						return false
					}
					sawGo = true
				}
			}
		}
	}
	return sawGo
}

// hasWaitGroupActivity reports whether fn (or any closure it calls directly) performs
// any sync.WaitGroup operation directly or via a summarized callee.
func (st *state) hasWaitGroupActivity(fn *ssa.Function, seen map[*ssa.Function]bool) bool {
	if fn == nil || len(fn.Blocks) == 0 || seen[fn] {
		return false
	}
	seen[fn] = true
	for _, blk := range fn.Blocks {
		for _, ins := range blk.Instrs {
			ci, ok := ins.(ssa.CallInstruction)
			if !ok {
				continue
			}
			cc := ci.Common()
			if m, _ := waitGroupMethod(cc); m != "" {
				return true
			}
			if !cc.IsInvoke() {
				if callee := cc.StaticCallee(); callee != nil {
					for _, e := range st.calleeParamEffects(callee) {
						if e&(EffWGAdd|EffWGDone|EffWGWait) != 0 {
							return true
						}
					}
				}
				if mc, ok := cc.Value.(*ssa.MakeClosure); ok {
					if cfn, ok := mc.Fn.(*ssa.Function); ok && st.hasWaitGroupActivity(cfn, seen) {
						return true
					}
				}
			}
		}
	}
	return false
}

// isLocalNonEscapingWG reports whether k identifies a sync.WaitGroup allocated locally in parent
// that does not escape to any opaque callee, global, heap store, or unanalyzed closure.
func (st *state) isLocalNonEscapingWG(parent *ssa.Function, gors []*goroutineInfo, k objKey) bool {
	alloc, ok := k.root.(*ssa.Alloc)
	if !ok || alloc.Parent() != parent {
		return false
	}
	spawnedGo := make(map[*ssa.Go]bool, len(gors))
	for _, gi := range gors {
		if gi.goIns != nil {
			spawnedGo[gi.goIns] = true
		}
	}
	visited := map[ssa.Value]bool{}
	var nonEscaping func(v ssa.Value) bool
	nonEscaping = func(v ssa.Value) bool {
		if v == nil || visited[v] {
			return true
		}
		visited[v] = true
		refs := v.Referrers()
		if refs == nil {
			return true
		}
		for _, r := range *refs {
			switch ins := r.(type) {
			case *ssa.DebugRef:
				continue
			case *ssa.ChangeType:
				if !nonEscaping(ins) {
					return false
				}
			case *ssa.FieldAddr:
				// Only follow FieldAddr when the WaitGroup is a struct field (k.path != "").
				if k.path == "" {
					return false
				}
				if !nonEscaping(ins) {
					return false
				}
			case *ssa.MakeClosure:
				cfn, ok := ins.Fn.(*ssa.Function)
				if !ok || len(cfn.Blocks) == 0 {
					return false
				}
				// Ensure the closure itself only flows to analyzed go/direct-call sites.
				mcRefs := ins.Referrers()
				if mcRefs == nil {
					return false
				}
				for _, mr := range *mcRefs {
					switch mri := mr.(type) {
					case *ssa.DebugRef:
						continue
					case *ssa.Go:
						if !spawnedGo[mri] || mri.Call.Value != ins {
							return false
						}
					case *ssa.Call:
						if mri.Call.Value != ins {
							return false
						}
					case *ssa.Defer:
						if mri.Call.Value != ins {
							return false
						}
					default:
						return false
					}
				}
				for i, b := range ins.Bindings {
					if b == v {
						if i >= len(cfn.FreeVars) || !nonEscaping(cfn.FreeVars[i]) {
							return false
						}
					}
				}
			case ssa.CallInstruction:
				cc := ins.Common()
				if m, recv := waitGroupMethod(cc); m != "" && recv == v {
					continue
				}
				if cc.IsInvoke() {
					return false
				}
				callee := cc.StaticCallee()
				if callee == nil || len(callee.Blocks) == 0 || callee.Pkg != st.ssaProg.Pkg {
					return false
				}
				for i, arg := range cc.Args {
					if arg == v {
						if i >= len(callee.Params) || !nonEscaping(callee.Params[i]) {
							return false
						}
					}
				}
			default:
				// For a struct Alloc (k.path != ""), stores to sibling fields don't escape the WaitGroup,
				// but any direct store/return/interface/send of the WaitGroup pointer itself escapes.
				return false
			}
		}
		return true
	}
	return nonEscaping(alloc)
}

