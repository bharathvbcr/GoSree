package errcheck

import (
	"fmt"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/gusseterr"
)

const maxPathFlattenDepth = 16

type pathStep struct {
	isDeref    bool
	structType types.Type // non-nil when !isDeref
	fieldIdx   int
}

type accessPathKey struct {
	root ssa.Value
	sig  string
}

type trackedPath struct {
	id        uint32
	root      ssa.Value
	rootSlot  uint32
	steps     []pathStep
	private   bool
	finalType types.Type
	locTypes  []types.Type
}

func pathStepsSignature(steps []pathStep) string {
	var b strings.Builder
	for _, st := range steps {
		if st.isDeref {
			b.WriteByte('*')
		} else {
			fmt.Fprintf(&b, ".%s#%d", types.TypeString(st.structType, nil), st.fieldIdx)
		}
	}
	return b.String()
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

func isStructType(t types.Type) bool {
	if t == nil {
		return false
	}
	_, ok := t.Underlying().(*types.Struct)
	return ok
}

func isPrefixSteps(prefix, full []pathStep) bool {
	if len(prefix) > len(full) {
		return false
	}
	for i := range prefix {
		a, b := prefix[i], full[i]
		if a.isDeref != b.isDeref {
			return false
		}
		if !a.isDeref {
			if a.fieldIdx != b.fieldIdx || !types.Identical(a.structType, b.structType) {
				return false
			}
		}
	}
	return true
}

func (fl *funcLowerer) flattenVal(v ssa.Value, depth int) (ssa.Value, []pathStep, bool) {
	if v == nil || depth > maxPathFlattenDepth {
		return nil, nil, false
	}
	switch x := v.(type) {
	case *ssa.UnOp:
		if x.Op == token.MUL {
			if alloc, ok := x.X.(*ssa.Alloc); ok && fl.localCells[alloc] {
				return alloc, nil, true
			}
			if fv, ok := x.X.(*ssa.FreeVar); ok {
				return fv, nil, true
			}
			return fl.flattenAddr(x.X, depth+1)
		}
		return v, nil, true
	case *ssa.Field:
		r, steps, ok := fl.flattenVal(x.X, depth+1)
		if !ok {
			return nil, nil, false
		}
		steps = append(steps, pathStep{structType: x.X.Type(), fieldIdx: x.Field})
		return r, steps, true
	case *ssa.ChangeType:
		return fl.flattenVal(x.X, depth+1)
	case *ssa.Convert:
		return fl.flattenVal(x.X, depth+1)
	case *ssa.ChangeInterface:
		return fl.flattenVal(x.X, depth+1)
	case *ssa.IndexAddr, *ssa.Index, *ssa.Lookup:
		return nil, nil, false
	default:
		return v, nil, true
	}
}

func (fl *funcLowerer) flattenAddr(addr ssa.Value, depth int) (ssa.Value, []pathStep, bool) {
	if addr == nil || depth > maxPathFlattenDepth {
		return nil, nil, false
	}
	switch x := addr.(type) {
	case *ssa.FieldAddr:
		st := derefType(x.X.Type())
		switch base := x.X.(type) {
		case *ssa.FieldAddr:
			r, steps, ok := fl.flattenAddr(base, depth+1)
			if !ok {
				return nil, nil, false
			}
			return r, append(steps, pathStep{structType: st, fieldIdx: x.Field}), true
		case *ssa.Alloc:
			if !fl.localCells[base] {
				return base, []pathStep{{structType: st, fieldIdx: x.Field}}, true
			}
		case *ssa.FreeVar:
			return base, []pathStep{{structType: st, fieldIdx: x.Field}}, true
		}
		r, steps, ok := fl.flattenVal(x.X, depth+1)
		if !ok {
			return nil, nil, false
		}
		steps = append(steps, pathStep{isDeref: true}, pathStep{structType: st, fieldIdx: x.Field})
		return r, steps, true
	case *ssa.Alloc:
		if fl.localCells[x] {
			return x, nil, true
		}
		if isStructType(derefType(x.Type())) {
			return x, nil, true
		}
		return x, []pathStep{{isDeref: true}}, true
	case *ssa.FreeVar:
		return x, nil, true
	case *ssa.IndexAddr:
		return nil, nil, false
	default:
		r, steps, ok := fl.flattenVal(addr, depth+1)
		if !ok {
			return nil, nil, false
		}
		return r, append(steps, pathStep{isDeref: true}), true
	}
}

// isPrivateRoot reports whether root is a local Alloc whose address never escapes
// to any call, closure, return, store value, phi, interface box, or index address.
func isPrivateRoot(root ssa.Value) bool {
	alloc, ok := root.(*ssa.Alloc)
	if !ok {
		return false
	}
	visited := make(map[ssa.Value]bool)
	var check func(v ssa.Value) bool
	check = func(v ssa.Value) bool {
		if visited[v] {
			return true
		}
		visited[v] = true
		for _, ref := range liveReferrers(v) {
			switch r := ref.(type) {
			case *ssa.DebugRef:
			case *ssa.UnOp:
				if r.Op != token.MUL {
					return false
				}
			case *ssa.Field, *ssa.Index:
			case *ssa.Store:
				if r.Addr != v || r.Val == v {
					return false
				}
			case *ssa.FieldAddr:
				if r.X != v || !check(r) {
					return false
				}
			default:
				return false
			}
		}
		return true
	}
	return check(alloc)
}

func (fl *funcLowerer) registerTrackedPath(v ssa.Value) *trackedPath {
	if len(fl.paths) >= gusseterr.MaxPathsPerFunc {
		return nil
	}
	root, steps, ok := fl.flattenVal(v, 0)
	if !ok || len(steps) == 0 {
		return nil
	}
	return fl.registerTrackedPathParts(root, steps, v.Type())
}

func (fl *funcLowerer) registerTrackedPathParts(root ssa.Value, steps []pathStep, finalType types.Type) *trackedPath {
	if root == nil || len(steps) == 0 || len(fl.paths) >= gusseterr.MaxPathsPerFunc {
		return nil
	}
	key := accessPathKey{root: root, sig: pathStepsSignature(steps)}
	if existing, ok := fl.pathByKey[key]; ok {
		return existing
	}
	var locTypes []types.Type
	for _, st := range steps {
		if !st.isDeref && st.structType != nil {
			locTypes = append(locTypes, st.structType)
		}
	}
	if finalType != nil {
		locTypes = append(locTypes, finalType)
	}
	tp := &trackedPath{
		id:        uint32(len(fl.paths)),
		root:      root,
		rootSlot:  fl.slot(root),
		steps:     steps,
		private:   isPrivateRoot(root),
		finalType: finalType,
		locTypes:  locTypes,
	}
	fl.paths = append(fl.paths, tp)
	fl.pathByKey[key] = tp
	fl.pathRoots[root] = true
	return tp
}

// collectTrackedPaths pre-scans the function for resource operations whose receivers
// flatten to a field/deref path (at least one step). Functions with none emit zero
// PathEntries and zero OpKillPath ops.
func (fl *funcLowerer) collectTrackedPaths() {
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
						fl.registerTrackedPath(recv)
					}
				}
				if recv := fl.boundWriteReceiver(cc); recv != nil {
					fl.registerTrackedPath(recv)
				}
				if fx := fl.pkg.closureEffectsAt(x); fx != nil {
					mc := x.Call.Value.(*ssa.MakeClosure)
					for _, pw := range fx.pathWrites {
						if pw.fvIdx < len(mc.Bindings) {
							if root, baseSteps, ok := fl.flattenVal(mc.Bindings[pw.fvIdx], 0); ok {
								steps := make([]pathStep, 0, len(baseSteps)+len(pw.steps))
								steps = append(steps, baseSteps...)
								steps = append(steps, pw.steps...)
								fl.registerTrackedPathParts(root, steps, pw.finalType)
							}
						}
					}
					for _, pc := range fx.pathCloses {
						if pc.fvIdx < len(mc.Bindings) {
							if root, baseSteps, ok := fl.flattenVal(mc.Bindings[pc.fvIdx], 0); ok {
								steps := make([]pathStep, 0, len(baseSteps)+len(pc.steps))
								steps = append(steps, baseSteps...)
								steps = append(steps, pc.steps...)
								fl.registerTrackedPathParts(root, steps, pc.finalType)
							}
						}
					}
				}
			case *ssa.Defer:
				cc := &x.Call
				if recv := methodReceiverVal(cc); recv != nil && isCloseMethodCall(cc) {
					fl.registerTrackedPath(recv)
				}
			}
		}
	}
}

func storeMayAliasPath(sSteps []pathStep, valType types.Type, p *trackedPath) bool {
	if len(sSteps) > 0 {
		last := sSteps[len(sSteps)-1]
		if !last.isDeref && last.structType != nil {
			for _, st := range p.steps {
				if !st.isDeref && st.fieldIdx == last.fieldIdx && types.Identical(st.structType, last.structType) {
					return true
				}
			}
		}
	}
	if valType != nil {
		for _, lt := range p.locTypes {
			if types.Identical(valType, lt) {
				return true
			}
		}
	}
	return false
}

func (fl *funcLowerer) storeKillsPath(st *ssa.Store, p *trackedPath) bool {
	sRoot, sSteps, ok := fl.flattenAddr(st.Addr, 0)
	if ok {
		if sRoot == p.root {
			if isPrefixSteps(sSteps, p.steps) {
				return true
			}
			// Different sibling field on the same root (e.g. h.n++ vs h.w) does not alias
			// unless the stored value type or field matches via aliasing.
			if p.private {
				return false
			}
			return storeMayAliasPath(sSteps, st.Val.Type(), p)
		}
		if p.private {
			return false
		}
		if isPrivateRoot(sRoot) {
			return false
		}
		return storeMayAliasPath(sSteps, st.Val.Type(), p)
	}
	if p.private {
		return false
	}
	return storeMayAliasPath(nil, st.Val.Type(), p)
}

func (fl *funcLowerer) callIsPathKillExempt(x *ssa.Call) bool {
	cc := &x.Call
	if _, isBuiltin := cc.Value.(*ssa.Builtin); isBuiltin {
		return true
	}
	if isWriteMutatingMethod(cc) || isCloseMethodCall(cc) {
		return true
	}
	if fl.boundWriteReceiver(cc) != nil {
		return true
	}
	if fl.pkg.closureEffectsAt(x) != nil {
		return true
	}
	return false
}

func (fl *funcLowerer) callKillsPath(x *ssa.Call, p *trackedPath) bool {
	if p.private {
		return false
	}
	if fl.callIsPathKillExempt(x) {
		// For a tracked closure call, check if the closure body kills this path.
		if fx := fl.pkg.closureEffectsAt(x); fx != nil {
			mc := x.Call.Value.(*ssa.MakeClosure)
			for _, pk := range fx.pathKills {
				if pk.fvIdx < len(mc.Bindings) {
					if root, baseSteps, ok := fl.flattenVal(mc.Bindings[pk.fvIdx], 0); ok && root == p.root {
						steps := make([]pathStep, 0, len(baseSteps)+len(pk.steps))
						steps = append(steps, baseSteps...)
						steps = append(steps, pk.steps...)
						if isPrefixSteps(steps, p.steps) {
							return true
						}
					}
				}
			}
			for _, ui := range fx.unstable {
				if ui < len(mc.Bindings) {
					if root, _, ok := fl.flattenVal(mc.Bindings[ui], 0); ok && root == p.root {
						return true
					}
				}
			}
		}
		return false
	}
	return true
}

func (fl *funcLowerer) instrKillsPath(ins ssa.Instruction, p *trackedPath) bool {
	switch x := ins.(type) {
	case *ssa.Store:
		return fl.storeKillsPath(x, p)
	case *ssa.Call:
		return fl.callKillsPath(x, p)
	case *ssa.Go, *ssa.Send, *ssa.Select:
		return !p.private
	case *ssa.UnOp:
		if x.Op == token.ARROW {
			return !p.private
		}
	}
	if v, ok := ins.(ssa.Value); ok && v == p.root {
		return true
	}
	return false
}

func (fl *funcLowerer) emitPathKillsForStore(st *ssa.Store, ops *[]gusseterr.OpIR) {
	if len(fl.paths) == 0 {
		return
	}
	for _, p := range fl.paths {
		if fl.storeKillsPath(st, p) {
			*ops = append(*ops, gusseterr.OpIR{
				Kind:  gusseterr.OpKillPath,
				SlotA: p.id,
				SlotB: gusseterr.NoneU32,
			})
		}
	}
}

func (fl *funcLowerer) emitPathKillsForCall(x *ssa.Call, ops *[]gusseterr.OpIR) {
	if len(fl.paths) == 0 {
		return
	}
	for _, p := range fl.paths {
		if fl.callKillsPath(x, p) {
			*ops = append(*ops, gusseterr.OpIR{
				Kind:  gusseterr.OpKillPath,
				SlotA: p.id,
				SlotB: gusseterr.NoneU32,
			})
		}
	}
}

func (fl *funcLowerer) emitPathKillsForShared(ops *[]gusseterr.OpIR) {
	if len(fl.paths) == 0 {
		return
	}
	for _, p := range fl.paths {
		if !p.private {
			*ops = append(*ops, gusseterr.OpIR{
				Kind:  gusseterr.OpKillPath,
				SlotA: p.id,
				SlotB: gusseterr.NoneU32,
			})
		}
	}
}

func (fl *funcLowerer) emitPathKillsForRootDef(v ssa.Value, ops *[]gusseterr.OpIR) {
	if len(fl.paths) == 0 || !fl.pathRoots[v] {
		return
	}
	*ops = append(*ops, gusseterr.OpIR{
		Kind:  gusseterr.OpKillPath,
		SlotA: gusseterr.NoneU32,
		SlotB: fl.slot(v),
	})
}

// pathIDAtUse returns the tracked PathID for receiver v at (useBB, useInsIdx), or NoneU32 if
// v does not flatten to a tracked path OR if a kill event for that path can execute between
// v's load/definition and this use (preventing stale alias false positives like staleAliasOldObject).
func (fl *funcLowerer) pathIDAtUse(v ssa.Value, useBB *ssa.BasicBlock, useInsIdx int) uint32 {
	if len(fl.paths) == 0 || v == nil {
		return gusseterr.NoneU32
	}
	root, steps, ok := fl.flattenVal(v, 0)
	if !ok || len(steps) == 0 {
		return gusseterr.NoneU32
	}
	tp, ok := fl.pathByKey[accessPathKey{root: root, sig: pathStepsSignature(steps)}]
	if !ok {
		return gusseterr.NoneU32
	}
	defIns, isIns := v.(ssa.Instruction)
	if !isIns || defIns.Block() == nil {
		return tp.id
	}
	defBB := defIns.Block()
	defIdx := -1
	for i, ins := range defBB.Instrs {
		if ins == defIns {
			defIdx = i
			break
		}
	}
	if defIdx < 0 {
		return tp.id
	}
	if defBB == useBB && defIdx <= useInsIdx {
		for k := defIdx + 1; k < useInsIdx; k++ {
			if fl.instrKillsPath(defBB.Instrs[k], tp) {
				return gusseterr.NoneU32
			}
		}
		return tp.id
	}
	// Cross-block: check tail of defBB, head of useBB, and any intermediate block on a path from defBB to useBB.
	for k := defIdx + 1; k < len(defBB.Instrs); k++ {
		if fl.instrKillsPath(defBB.Instrs[k], tp) {
			return gusseterr.NoneU32
		}
	}
	for k := 0; k < useInsIdx; k++ {
		if fl.instrKillsPath(useBB.Instrs[k], tp) {
			return gusseterr.NoneU32
		}
	}
	visited := make(map[*ssa.BasicBlock]bool)
	queue := make([]*ssa.BasicBlock, 0, len(useBB.Preds))
	for _, pred := range useBB.Preds {
		if pred != defBB && !visited[pred] {
			visited[pred] = true
			queue = append(queue, pred)
		}
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, ins := range cur.Instrs {
			if fl.instrKillsPath(ins, tp) {
				return gusseterr.NoneU32
			}
		}
		for _, pred := range cur.Preds {
			if pred != defBB && !visited[pred] {
				visited[pred] = true
				queue = append(queue, pred)
			}
		}
	}
	return tp.id
}

// boundWriteReceiver detects a call to a bound write-mutating method value (e.g. `wr := w.Write; wr(nil)`)
// and returns the bound receiver value, or nil otherwise.
func (fl *funcLowerer) boundWriteReceiver(cc *ssa.CallCommon) ssa.Value {
	if cc == nil || cc.IsInvoke() || cc.Value == nil {
		return nil
	}
	mc := resolveSingleMakeClosure(cc.Value, fl.localCells)
	if mc == nil || len(mc.Bindings) != 1 {
		return nil
	}
	fn, ok := mc.Fn.(*ssa.Function)
	if !ok || !strings.HasPrefix(fn.Synthetic, "bound method wrapper for ") {
		return nil
	}
	// Method name is the suffix before "$bound" in fn.Name().
	name := strings.TrimSuffix(fn.Name(), "$bound")
	if isWriteMutatingMethodName(name) {
		recv := mc.Bindings[0]
		for {
			switch r := recv.(type) {
			case *ssa.ChangeInterface:
				recv = r.X
			case *ssa.ChangeType:
				recv = r.X
			default:
				return recv
			}
		}
	}
	return nil
}

func resolveSingleMakeClosure(v ssa.Value, localCells map[*ssa.Alloc]bool) *ssa.MakeClosure {
	if mc, ok := v.(*ssa.MakeClosure); ok {
		return mc
	}
	if load, ok := v.(*ssa.UnOp); ok && load.Op == token.MUL {
		if alloc, ok := load.X.(*ssa.Alloc); ok && localCells[alloc] {
			var found *ssa.MakeClosure
			for _, ref := range liveReferrers(alloc) {
				st, ok := ref.(*ssa.Store)
				if !ok || st.Addr != alloc {
					continue
				}
				mc, ok := st.Val.(*ssa.MakeClosure)
				if !ok || found != nil {
					return nil
				}
				found = mc
			}
			return found
		}
	}
	return nil
}

func isWriteMutatingMethodName(name string) bool {
	switch name {
	case "Write", "WriteString", "WriteByte", "WriteRune", "WriteTo", "WriteAt", "Flush", "Sync":
		return true
	}
	return false
}
