package ownership

import (
	"fmt"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// AutoSyncFact records the verified AutoSync capability and field-projected synchronization
// metadata of a named type declared in a package, exported as a go/analysis object fact on its
// *types.TypeName so cross-package callers perform O(1) lookups without re-analyzing imported code.
type AutoSyncFact struct {
	PtrAutoSync     bool
	ValAutoSync     bool
	GenericAutoSync bool
	FirewallFields  []bool
	FrozenFields    []bool
}

func (*AutoSyncFact) AFact() {}

func (f *AutoSyncFact) String() string {
	return "autosync"
}

// autoSyncFailReason records a deterministic explanation of why a candidate struct with
// synchronization evidence (mutex, atomic, actor channel, or //gosree:guarded_by) failed
// Verona-style cown region closure / AutoSync verification.
type autoSyncFailReason struct {
	typeName string
	field    string
	pos      token.Pos
	why      string
}

func (r autoSyncFailReason) format() string {
	if r.field != "" {
		return fmt.Sprintf("*%s is not AutoSync: field %s %s", r.typeName, r.field, r.why)
	}
	return fmt.Sprintf("*%s is not AutoSync: %s", r.typeName, r.why)
}

const (
	// autoSyncWorkBudget bounds the dependency-worklist iterations in inferAutoSyncTypes.
	// Exceeding the budget conservatively fails (AutoSync=false) all remaining dirty candidates.
	autoSyncWorkBudget = 4096
	// actorHelperBudget bounds the number of private helper methods collected for one actor struct.
	// Exceeding the budget conservatively rejects actor confinement for that struct.
	actorHelperBudget = 32
)

// isAtomicBasicFieldType reports whether t is a scalar type supported by sync/atomic functions.
func isAtomicBasicFieldType(t types.Type) bool {
	b, ok := types.Unalias(t).Underlying().(*types.Basic)
	if !ok {
		return false
	}
	switch b.Kind() {
	case types.Int32, types.Int64, types.Uint32, types.Uint64, types.Uintptr:
		return true
	}
	return false
}

// isSyncAtomicOp reports whether call is a sync/atomic operation on addr as its first argument.
func isSyncAtomicOp(call *ssa.Call, addr ssa.Value) bool {
	if call == nil || call.Call.IsInvoke() || len(call.Call.Args) == 0 || call.Call.Args[0] != addr {
		return false
	}
	callee := call.Call.StaticCallee()
	if callee == nil || callee.Pkg == nil || callee.Pkg.Pkg == nil || callee.Pkg.Pkg.Path() != "sync/atomic" {
		return false
	}
	name := callee.Name()
	for _, prefix := range []string{"Load", "Store", "Add", "Swap", "CompareAndSwap", "And", "Or"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// inferAutoAtomicFields proves unexported scalar struct fields whose post-construction accesses
// occur exclusively through sync/atomic operations on &s.field without taking or escaping the
// field address anywhere else. Runs in O(sites) over pre-indexed faByField.
func (st *state) inferAutoAtomicFields(
	cands []*types.Named,
	faByField map[*types.Var][]faSite,
	isMain bool,
) {
	st.autoAtomicFields = map[*types.Var]bool{}
	for _, named := range cands {
		s, ok := named.Underlying().(*types.Struct)
		if !ok {
			continue
		}
		tn := named.Origin().Obj()
		unexposedType := !tn.Exported() && !st.typeExposedOutsidePkg(named)
		for i := range s.NumFields() {
			sf := s.Field(i)
			f := sf.Origin()
			if !isAtomicBasicFieldType(sf.Type()) {
				continue
			}
			if !isMain && !unexposedType && (sf.Exported() || sf.Embedded()) {
				continue
			}
			sites := faByField[f]
			if len(sites) == 0 {
				continue
			}
			sawAtomic := false
			allValid := true
			for _, site := range sites {
				if st.autoPrePub(site.fn, site.fa, site.fa.X) {
					continue
				}
				refs := site.fa.Referrers()
				if refs == nil {
					continue
				}
				for _, r := range *refs {
					if _, dbg := r.(*ssa.DebugRef); dbg {
						continue
					}
					if call, isCall := r.(*ssa.Call); isCall && isSyncAtomicOp(call, site.fa) {
						sawAtomic = true
						continue
					}
					allValid = false
					break
				}
				if !allValid {
					break
				}
			}
			if sawAtomic && allValid {
				st.autoAtomicFields[f] = true
			}
		}
	}
}

// structHasChanField reports whether s directly contains a channel field (actor-channel evidence).
func structHasChanField(s *types.Struct) bool {
	if s == nil {
		return false
	}
	for i := range s.NumFields() {
		if _, ok := s.Field(i).Type().Underlying().(*types.Chan); ok {
			return true
		}
	}
	return false
}

// inferAutoActorFields proves Verona-style single-owner actor-channel confinement for structs
// that own a channel and spawn a single owner goroutine loop per fresh instance in a constructor.
// Every post-construction access to an actor-confined field must occur inside the owner loop (or
// private helper methods called exclusively by it), and no non-shareable interior pointer, slice
// header, or map reference may escape the actor loop without a deep copy or proven immutability.
func (st *state) inferAutoActorFields(
	cands []*types.Named,
	scanFns []*ssa.Function,
	faByField map[*types.Var][]faSite,
	fvalByField map[*types.Var][]fvalSite,
	isMain bool,
) {
	st.autoActorFields = map[*types.Var]bool{}
	st.actorCandidateTypes = map[*types.TypeName]bool{}

	// Map candidate struct *types.TypeName -> list of structs that have a channel field.
	chanCands := map[*types.TypeName]*types.Named{}
	for _, named := range cands {
		s, ok := named.Underlying().(*types.Struct)
		if !ok || !structHasChanField(s) {
			continue
		}
		chanCands[named.Origin().Obj()] = named
	}
	if len(chanCands) == 0 {
		return
	}

	// Single linear pass over scanFns to collect call/spawn sites of unexported methods on chanCands
	// and fresh-constructor goroutine spawns.
	type spawnInfo struct {
		parent  *ssa.Function
		goIns   *ssa.Go
		recvVal ssa.Value
		inLoop  bool
	}
	methodSpawns := map[*ssa.Function][]spawnInfo{}
	methodDirectCalls := map[*ssa.Function][]*ssa.Function{}
	ctorClosures := map[*types.TypeName][]*ssa.Function{}

	for _, fn := range scanFns {
		if len(fn.Blocks) == 0 {
			continue
		}
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			switch x := ins.(type) {
			case *ssa.Go:
				if x.Call.IsInvoke() {
					return
				}
				if callee := x.Call.StaticCallee(); callee != nil && len(x.Call.Args) > 0 {
					if named, _ := derefNamedStruct(x.Call.Args[0].Type()); named != nil {
						tn := named.Origin().Obj()
						if chanCands[tn] != nil && callee.Object() != nil && !callee.Object().Exported() {
							methodSpawns[callee] = append(methodSpawns[callee], spawnInfo{
								parent:  fn,
								goIns:   x,
								recvVal: x.Call.Args[0],
								inLoop:  ssautil.ReachableAfter(x)(x),
							})
						}
					}
				} else if mc, isMC := x.Call.Value.(*ssa.MakeClosure); isMC {
					if childFn, ok := mc.Fn.(*ssa.Function); ok && len(childFn.Blocks) > 0 && !ssautil.ReachableAfter(x)(x) {
						for _, b := range mc.Bindings {
							if named, _ := derefNamedStruct(b.Type()); named != nil {
								tn := named.Origin().Obj()
								if chanCands[tn] != nil && st.autoPrePub(fn, x, b) {
									ctorClosures[tn] = append(ctorClosures[tn], childFn)
								}
							}
						}
					}
				}
			case *ssa.Call:
				if x.Call.IsInvoke() {
					return
				}
				if callee := x.Call.StaticCallee(); callee != nil && callee.Object() != nil && !callee.Object().Exported() {
					if len(x.Call.Args) > 0 {
						if named, _ := derefNamedStruct(x.Call.Args[0].Type()); named != nil {
							if chanCands[named.Origin().Obj()] != nil {
								methodDirectCalls[callee] = append(methodDirectCalls[callee], fn)
							}
						}
					}
				}
			}
		})
	}

	// For each candidate struct with a channel field, identify a unique single-owner actor loop.
	for tn, named := range chanCands {
		s := named.Underlying().(*types.Struct)
		var ownerFns []*ssa.Function

		// Case 1: unexported method spawned once on a fresh instance in a constructor.
		for mFn, spawns := range methodSpawns {
			if mFn.Signature == nil || mFn.Signature.Recv() == nil {
				continue
			}
			rNamed, _ := derefNamedStruct(mFn.Signature.Recv().Type())
			if rNamed == nil || rNamed.Origin().Obj() != tn {
				continue
			}
			if st.firstClassFuncs[mFn] {
				continue
			}
			// Must only be spawned in constructors on a fresh pre-publication instance, never in a loop.
			validOwner := len(spawns) > 0
			for _, sp := range spawns {
				if sp.inLoop || !st.autoPrePub(sp.parent, sp.goIns, sp.recvVal) {
					validOwner = false
					break
				}
			}
			// Must not be directly called from outside itself.
			for _, caller := range methodDirectCalls[mFn] {
				if caller != mFn {
					validOwner = false
					break
				}
			}
			if validOwner {
				ownerFns = append(ownerFns, mFn)
			}
		}
		// Case 2: single constructor-spawned closure over a fresh instance.
		if len(ownerFns) == 0 && len(ctorClosures[tn]) == 1 {
			ownerFns = append(ownerFns, ctorClosures[tn][0])
		}
		// Require exactly one actor owner function for single-owner soundness.
		if len(ownerFns) != 1 {
			continue
		}
		ownerFn := ownerFns[0]
		st.actorCandidateTypes[tn] = true

		// Collect private helper methods called exclusively by ownerFn (and other helpers), bounded.
		ownerSet := map[*ssa.Function]bool{ownerFn: true}
		budgetExceeded := false
		for changed := true; changed; {
			changed = false
			for mFn, callers := range methodDirectCalls {
				if ownerSet[mFn] || st.firstClassFuncs[mFn] || len(methodSpawns[mFn]) > 0 {
					continue
				}
				if mFn.Signature == nil || mFn.Signature.Recv() == nil {
					continue
				}
				rNamed, _ := derefNamedStruct(mFn.Signature.Recv().Type())
				if rNamed == nil || rNamed.Origin().Obj() != tn {
					continue
				}
				if len(callers) == 0 {
					continue
				}
				allInOwner := true
				for _, c := range callers {
					if !ownerSet[c] && c != mFn {
						allInOwner = false
						break
					}
				}
				if allInOwner {
					if len(ownerSet) >= actorHelperBudget {
						budgetExceeded = true
						break
					}
					ownerSet[mFn] = true
					changed = true
				}
			}
			if budgetExceeded {
				break
			}
		}
		if budgetExceeded {
			st.recordAutoSyncFailure(tn, "", tn.Pos(), "actor helper analysis budget exceeded")
			continue
		}

		// Ensure no function in ownerSet spawns a child goroutine that could race on receiver fields.
		ownerSpawnsChild := false
		for ofn := range ownerSet {
			ssautil.ForEachInstr(ofn, func(ins ssa.Instruction) {
				if _, isGo := ins.(*ssa.Go); isGo {
					ownerSpawnsChild = true
				} else if _, isSp := spawnOf(ins); isSp {
					ownerSpawnsChild = true
				}
			})
			if ownerSpawnsChild {
				break
			}
		}
		if ownerSpawnsChild {
			st.recordAutoSyncFailure(tn, "", ownerFn.Pos(), "actor loop spawns concurrent goroutines")
			continue
		}

		// Verify each unexported mutable field of tn for actor confinement + Verona region closure.
		unexposedType := !tn.Exported() && !st.typeExposedOutsidePkg(named)
		for i := range s.NumFields() {
			sf := s.Field(i)
			f := sf.Origin()
			if st.autoGuarded[f] != nil || st.ix.Guarded[f] != nil || st.autoAtomicFields[f] || isSyncPrimitiveValueType(sf.Type()) {
				continue
			}
			if !isMain && !unexposedType && (sf.Exported() || sf.Embedded()) {
				continue
			}
			sites := faByField[f]
			fvSites := fvalByField[f]
			if len(sites) == 0 && len(fvSites) == 0 {
				continue
			}
			if len(fvSites) > 0 {
				// Value-copy field reads outside pointer receiver break confinement.
				continue
			}
			confined := true
			var failPos token.Pos
			var failWhy string
			for _, site := range sites {
				if st.autoPrePub(site.fn, site.fa, site.fa.X) {
					continue
				}
				if !ownerSet[site.fn] {
					confined = false
					failPos = site.fa.Pos()
					failWhy = "is accessed outside single-owner actor loop"
					break
				}
				// Verify Verona cown region closure: no non-shareable interior pointer, slice,
				// or map value may escape the actor loop without a deep copy or immutability.
				if !st.verifyActorFieldAddrClosure(site.fn, site.fa, f) {
					confined = false
					failPos = site.fa.Pos()
					failWhy = "leaks non-shareable interior value from actor loop without deep copy"
					break
				}
			}
			if confined {
				st.autoActorFields[f] = true
			} else if failWhy != "" {
				st.recordAutoSyncFailure(tn, sf.Name(), failPos, failWhy)
			}
		}
	}
}

// verifyActorFieldAddrClosure checks that an address of an actor-confined field and any
// non-shareable value loaded from it never escapes the actor loop (channel send, return,
// store to external memory, or call to an escaping callee) without a deep copy or shareability.
func (st *state) verifyActorFieldAddrClosure(fn *ssa.Function, fa *ssa.FieldAddr, selfField *types.Var) bool {
	if fa.Referrers() == nil {
		return true
	}
	allowTP := false
	for _, r := range *fa.Referrers() {
		if _, dbg := r.(*ssa.DebugRef); dbg {
			continue
		}
		switch x := r.(type) {
		case *ssa.Store:
			if x.Addr == fa {
				// Storing into the actor-confined field: ensure stored interior value is owned/shareable
				// or freshly constructed so no external alias can mutate it concurrently.
				if !st.cls.Shareable(x.Val.Type()) && !st.isAutoSyncType(x.Val.Type()) {
					ok, _ := st.isOwnedInteriorVal(x.Val, selfField, nil, false, allowTP, map[ssa.Value]bool{})
					if !ok {
						return false
					}
				}
				continue
			}
			// Storing the field's address elsewhere leaks an interior pointer!
			return false
		case *ssa.UnOp:
			if x.Op == token.MUL && x.X == fa {
				if st.cls.Shareable(x.Type()) || st.isAutoSyncType(x.Type()) {
					continue
				}
				var sawAnyFunc, sawCancelOnly bool
				prePub := func(ssa.Instruction) bool { return false }
				held := func(ssa.Instruction, lockMode) bool { return true }
				if !st.verifyLoadedValueUses(fn, x, prePub, held, selfField, nil, false, allowTP, &sawAnyFunc, &sawCancelOnly, map[ssa.Value]bool{}) {
					return false
				}
				continue
			}
			return false
		case *ssa.FieldAddr:
			if !st.verifyActorFieldAddrClosure(fn, x, selfField) {
				return false
			}
		case *ssa.IndexAddr:
			if !st.verifyActorInteriorAddr(fn, x, selfField) {
				return false
			}
		default:
			// Any other use of &s.field (return, send, call arg, etc.) leaks an interior pointer.
			return false
		}
	}
	return true
}

func (st *state) verifyActorInteriorAddr(fn *ssa.Function, addr ssa.Value, selfField *types.Var) bool {
	if addr.Referrers() == nil {
		return true
	}
	for _, r := range *addr.Referrers() {
		if _, dbg := r.(*ssa.DebugRef); dbg {
			continue
		}
		switch x := r.(type) {
		case *ssa.Store:
			if x.Addr == addr {
				if !st.cls.Shareable(x.Val.Type()) && !st.isAutoSyncType(x.Val.Type()) {
					ok, _ := st.isOwnedInteriorVal(x.Val, selfField, nil, false, false, map[ssa.Value]bool{})
					if !ok {
						return false
					}
				}
				continue
			}
			return false
		case *ssa.UnOp:
			if x.Op == token.MUL && x.X == addr {
				if st.cls.Shareable(x.Type()) || st.isAutoSyncType(x.Type()) {
					continue
				}
				var sawAnyFunc, sawCancelOnly bool
				prePub := func(ssa.Instruction) bool { return false }
				held := func(ssa.Instruction, lockMode) bool { return true }
				if !st.verifyLoadedValueUses(fn, x, prePub, held, selfField, nil, false, false, &sawAnyFunc, &sawCancelOnly, map[ssa.Value]bool{}) {
					return false
				}
				continue
			}
			return false
		default:
			return false
		}
	}
	return true
}

// recordAutoSyncFailure records the first deterministic failure reason for a candidate struct tn.
func (st *state) recordAutoSyncFailure(tn *types.TypeName, field string, pos token.Pos, why string) {
	if tn == nil || why == "" {
		return
	}
	if st.autoSyncFailures == nil {
		st.autoSyncFailures = map[*types.TypeName]autoSyncFailReason{}
	}
	if _, exists := st.autoSyncFailures[tn]; exists {
		return
	}
	if !pos.IsValid() {
		pos = tn.Pos()
	}
	st.autoSyncFailures[tn] = autoSyncFailReason{
		typeName: tn.Name(),
		field:    field,
		pos:      pos,
		why:      why,
	}
}

// autoSyncFailureRelatedForVal checks v (and, if v is a *ssa.MakeClosure, its captured bindings)
// for any local candidate struct that failed AutoSync region closure and returns deterministic
// RelatedInformation sorted by position.
func (st *state) autoSyncFailureRelatedForVal(v ssa.Value) []analysis.RelatedInformation {
	if st == nil || len(st.autoSyncFailures) == 0 || v == nil {
		return nil
	}
	v = unwrapTransferVal(v)
	if v == nil {
		return nil
	}
	if rel := st.autoSyncFailureRelated(v.Type()); len(rel) > 0 {
		return rel
	}
	mc, ok := v.(*ssa.MakeClosure)
	if !ok {
		return nil
	}
	seen := map[token.Pos]bool{}
	var out []analysis.RelatedInformation
	for _, b := range mc.Bindings {
		for _, r := range st.autoSyncFailureRelated(b.Type()) {
			if !seen[r.Pos] {
				seen[r.Pos] = true
				out = append(out, r)
			}
		}
	}
	slices.SortFunc(out, func(a, b analysis.RelatedInformation) int {
		if a.Pos != b.Pos {
			if a.Pos < b.Pos {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Message, b.Message)
	})
	return out
}

// autoSyncFailureRelated returns deterministic RelatedInformation explaining why the named struct
// type behind t (if it is a local candidate struct with sync/actor evidence) failed AutoSync region
// closure, or nil if t is not such a candidate.
func (st *state) autoSyncFailureRelated(t types.Type) []analysis.RelatedInformation {
	if st == nil || len(st.autoSyncFailures) == 0 || t == nil {
		return nil
	}
	cur := types.Unalias(t)
	for {
		p, ok := cur.(*types.Pointer)
		if !ok {
			break
		}
		cur = types.Unalias(p.Elem())
	}
	named, ok := cur.(*types.Named)
	if !ok || named.Origin().Obj() == nil {
		return nil
	}
	tn := named.Origin().Obj()
	if st.autoSyncTypes[tn] || st.valueAutoSyncTypes[tn] || st.genericAutoSyncTypes[tn] {
		return nil
	}
	reason, ok := st.autoSyncFailures[tn]
	if !ok || !reason.pos.IsValid() {
		return nil
	}
	return []analysis.RelatedInformation{{
		Pos:     reason.pos,
		Message: reason.format(),
	}}
}

// exportedAPITypes returns the set of local exported *types.TypeName referenced by the package's
// exported API (exported methods, exported package-level functions, or exported package variables).
func (st *state) exportedAPITypes() map[*types.TypeName]bool {
	used := map[*types.TypeName]bool{}
	seen := map[types.Type]bool{}
	var mark func(t types.Type)
	mark = func(t types.Type) {
		if t == nil || seen[t] {
			return
		}
		seen[t] = true
		t = types.Unalias(t)
		switch u := t.(type) {
		case *types.Named:
			tn := u.Origin().Obj()
			if tn != nil && tn.Exported() && tn.Pkg() == st.pass.Pkg {
				used[tn] = true
			}
			for i := range u.TypeArgs().Len() {
				mark(u.TypeArgs().At(i))
			}
		case *types.Pointer:
			mark(u.Elem())
		case *types.Slice:
			mark(u.Elem())
		case *types.Array:
			mark(u.Elem())
		case *types.Chan:
			mark(u.Elem())
		case *types.Map:
			mark(u.Key())
			mark(u.Elem())
		case *types.Signature:
			if u.Recv() != nil {
				mark(u.Recv().Type())
			}
			for i := range u.Params().Len() {
				mark(u.Params().At(i).Type())
			}
			for i := range u.Results().Len() {
				mark(u.Results().At(i).Type())
			}
		}
	}
	scope := st.pass.Pkg.Scope()
	for _, name := range scope.Names() {
		obj := scope.Lookup(name)
		if obj == nil || !obj.Exported() {
			continue
		}
		switch o := obj.(type) {
		case *types.Func:
			mark(o.Type())
		case *types.Var:
			mark(o.Type())
		case *types.TypeName:
			if named, ok := types.Unalias(o.Type()).(*types.Named); ok {
				for i := range named.NumMethods() {
					if m := named.Method(i); m.Exported() {
						used[named.Origin().Obj()] = true
						mark(m.Type())
					}
				}
			}
		}
	}
	return used
}

// exportAutoSyncFacts exports AutoSyncFact on every exported named type in the package that is
// exposed in the package's exported API and verified AutoSync or has field-projected firewall/frozen fields.
func (st *state) exportAutoSyncFacts() {
	if st.pass == nil || st.contracts == nil {
		return
	}
	apiTypes := st.exportedAPITypes()
	if len(apiTypes) == 0 {
		return
	}
	exported := map[*types.TypeName]bool{}
	for _, named := range st.contracts.localAllNamedTypes {
		tn := named.Origin().Obj()
		if tn == nil || !tn.Exported() || tn.Pkg() != st.pass.Pkg || exported[tn] || !apiTypes[tn] {
			continue
		}
		if st.imm[tn] {
			continue
		}
		ptrOK := st.autoSyncTypes[tn]
		valOK := st.valueAutoSyncTypes[tn]
		genOK := st.genericAutoSyncTypes[tn]
		s, isStruct := named.Origin().Underlying().(*types.Struct)
		needsValFact := valOK && (!isStruct || !structAllScalarValue(s, map[types.Type]bool{}))
		if !ptrOK && !genOK && !needsValFact {
			continue
		}
		var fw, fr []bool
		if isStruct && s.NumFields() > 0 && named.Origin().TypeParams() == nil {
			fw = make([]bool, s.NumFields())
			fr = make([]bool, s.NumFields())
			for fi := range s.NumFields() {
				sf := s.Field(fi)
				fv := sf.Origin()
				fw[fi] = st.firewallFields[fv]
				fr[fi] = !sf.Exported() && st.frozenFields[fv]
			}
			if !anyTrue(fw) {
				fw = nil
			}
			if !anyTrue(fr) {
				fr = nil
			}
		}
		exported[tn] = true
		st.pass.ExportObjectFact(tn, &AutoSyncFact{
			PtrAutoSync:     ptrOK,
			ValAutoSync:     valOK,
			GenericAutoSync: genOK,
			FirewallFields:  fw,
			FrozenFields:    fr,
		})
	}
	// Also export AutoSyncFact for exported named interfaces proven AutoSync.
	for tn, ok := range st.valueAutoSyncTypes {
		if !ok || !tn.Exported() || tn.Pkg() != st.pass.Pkg || exported[tn] || !apiTypes[tn] || st.imm[tn] {
			continue
		}
		if _, isIface := tn.Type().Underlying().(*types.Interface); !isIface {
			continue
		}
		exported[tn] = true
		st.pass.ExportObjectFact(tn, &AutoSyncFact{ValAutoSync: true})
	}
}

// structAllScalarValue reports whether s consists solely of basic/array-of-basic/struct-of-basic
// value fields, which isAutoSyncType already recognizes structurally without an AutoSyncFact.
func structAllScalarValue(s *types.Struct, seen map[types.Type]bool) bool {
	if s == nil {
		return true
	}
	for i := range s.NumFields() {
		if !isTrivialScalarValueType(s.Field(i).Type(), seen) {
			return false
		}
	}
	return true
}

func isTrivialScalarValueType(t types.Type, seen map[types.Type]bool) bool {
	if t == nil {
		return false
	}
	t = types.Unalias(t)
	if seen[t] {
		return true
	}
	switch u := t.Underlying().(type) {
	case *types.Basic:
		return true
	case *types.Array:
		return u.Len() == 0 || isTrivialScalarValueType(u.Elem(), seen)
	case *types.Struct:
		seen[t] = true
		return structAllScalarValue(u, seen)
	default:
		return false
	}
}

// collectFieldTypeDeps records every local candidate *types.TypeName referenced by type t so the
// AutoSync worklist can invalidate only direct dependents in O(Types + Edges).
func collectFieldTypeDeps(t types.Type, pkg *types.Package, seen map[types.Type]bool, out map[*types.TypeName]bool) {
	if t == nil || seen[t] {
		return
	}
	seen[t] = true
	t = types.Unalias(t)
	if n, ok := t.(*types.Named); ok {
		tn := n.Origin().Obj()
		if tn != nil && tn.Pkg() == pkg {
			out[tn] = true
		}
		if n.TypeArgs() != nil {
			for i := range n.TypeArgs().Len() {
				collectFieldTypeDeps(n.TypeArgs().At(i), pkg, seen, out)
			}
		}
		return
	}
	switch u := t.Underlying().(type) {
	case *types.Pointer:
		collectFieldTypeDeps(u.Elem(), pkg, seen, out)
	case *types.Slice:
		collectFieldTypeDeps(u.Elem(), pkg, seen, out)
	case *types.Array:
		collectFieldTypeDeps(u.Elem(), pkg, seen, out)
	case *types.Map:
		collectFieldTypeDeps(u.Key(), pkg, seen, out)
		collectFieldTypeDeps(u.Elem(), pkg, seen, out)
	case *types.Struct:
		for i := range u.NumFields() {
			collectFieldTypeDeps(u.Field(i).Type(), pkg, seen, out)
		}
	}
}

// sharedLock reports whether a and b both hold at least one common guardPath in any mode
// (including RLock + RLock for concurrent readers under the same sync.RWMutex).
func sharedLock(a, b lockset) bool {
	for p := range a {
		if _, ok := b[p]; ok {
			return true
		}
	}
	return false
}

// sortTypeNamesDeterministic sorts a slice of *types.Named deterministically by name.
func sortNamedDeterministic(xs []*types.Named) {
	slices.SortFunc(xs, func(a, b *types.Named) int {
		return strings.Compare(a.Origin().Obj().Name(), b.Origin().Obj().Name())
	})
}

// childHasSyncSignal reports whether fn contains a channel send, channel close, or WaitGroup.Done
// call signaling completion to its parent.
func childHasSyncSignal(fn *ssa.Function) bool {
	if fn == nil || len(fn.Blocks) == 0 {
		return false
	}
	found := false
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		if found {
			return
		}
		switch x := ins.(type) {
		case *ssa.Send:
			found = true
		case *ssa.Call:
			if b, ok := x.Call.Value.(*ssa.Builtin); ok && b.Name() == "close" {
				found = true
			} else if callee := x.Call.StaticCallee(); callee != nil && calleeName(callee) == "(*sync.WaitGroup).Done" {
				found = true
			}
		case *ssa.Defer:
			if callee := x.Call.StaticCallee(); callee != nil && calleeName(callee) == "(*sync.WaitGroup).Done" {
				found = true
			}
		}
	})
	return found
}

// inferAutoGuardedAnonStructGlobals proves package-level anonymous structs that embed or contain
// a sync.Mutex / sync.RWMutex (e.g., `var state struct { sync.Mutex; cnt int }`) where every
// post-init access to every non-mutex field holds that internal mutex and leaks no interior values.
func (st *state) inferAutoGuardedAnonStructGlobals(gs *guardState, scanFns []*ssa.Function) {
	isMain := st.pass != nil && st.pass.Pkg != nil && st.pass.Pkg.Name() == "main"
	type anonCand struct {
		g     *ssa.Global
		gv    *types.Var
		s     *types.Struct
		muIdx int
		muFld *types.Var
	}
	var cands []anonCand
	for _, mem := range st.ssa.Pkg.Members {
		g, ok := mem.(*ssa.Global)
		if !ok || (token.IsExported(g.Name()) && !isMain) {
			continue
		}
		gv, ok := g.Object().(*types.Var)
		if !ok || st.ix.Guarded[gv] != nil || st.autoGuarded[gv] != nil {
			continue
		}
		ptr, ok := g.Type().Underlying().(*types.Pointer)
		if !ok {
			continue
		}
		// Only anonymous structs (named structs are handled by inferAutoGuardedFields).
		s, ok := types.Unalias(ptr.Elem()).(*types.Struct)
		if !ok || s.NumFields() < 2 {
			continue
		}
		muIdx := -1
		for i := range s.NumFields() {
			if isSyncMutexType(s.Field(i).Type()) {
				if muIdx >= 0 {
					muIdx = -2
					break
				}
				muIdx = i
			}
		}
		if muIdx < 0 {
			continue
		}
		cands = append(cands, anonCand{g: g, gv: gv, s: s, muIdx: muIdx, muFld: s.Field(muIdx)})
	}
	if len(cands) == 0 {
		return
	}
	candByGlobal := map[*ssa.Global]*anonCand{}
	for i := range cands {
		candByGlobal[cands[i].g] = &cands[i]
	}
	fnsByGlobal := map[*ssa.Global][]*ssa.Function{}
	for _, fn := range scanFns {
		if len(fn.Blocks) == 0 {
			continue
		}
		seenInFn := map[*ssa.Global]bool{}
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			var opBuf [8]*ssa.Value
			for _, op := range ins.Operands(opBuf[:0]) {
				if op == nil {
					continue
				}
				g, ok := (*op).(*ssa.Global)
				if ok && candByGlobal[g] != nil && !seenInFn[g] {
					seenInFn[g] = true
					fnsByGlobal[g] = append(fnsByGlobal[g], fn)
				}
			}
		})
	}

	for _, c := range cands {
		refFns := fnsByGlobal[c.g]
		if len(refFns) == 0 {
			continue
		}
		muPath := guardPath{root: c.g, steps: fmt.Sprintf(".%d", c.muIdx)}
		allSafe := true
		for _, fn := range refFns {
			if fn.Name() == "init" || strings.HasPrefix(fn.Name(), "init#") {
				continue
			}
			before := st.locksOf(gs, fn)
			muEmbedded := c.s.Field(c.muIdx).Embedded()
			rootPath := guardPath{root: c.g}
			held := func(ins ssa.Instruction, want lockMode) bool {
				at, reach := before[ins]
				if !reach {
					return true
				}
				return at[muPath] >= want || (muEmbedded && at[rootPath] >= want)
			}
			ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
				if !allSafe {
					return
				}
				switch x := ins.(type) {
				case *ssa.FieldAddr:
					if x.X != c.g {
						return
					}
					if x.Field == c.muIdx {
						// Ensure mutex field is only used for Lock/Unlock/RLock/RUnlock/TryLock.
						if x.Referrers() != nil {
							for _, r := range *x.Referrers() {
								if _, dbg := r.(*ssa.DebugRef); dbg {
									continue
								}
								switch rc := r.(type) {
								case *ssa.Call:
									if k, recv := lockOp(&rc.Call); k != 0 && recv == x {
										continue
									}
								case *ssa.Defer:
									if k, recv := lockOp(&rc.Call); k != 0 && recv == x {
										continue
									}
								}
								allSafe = false
								return
							}
						}
						return
					}
					// Non-mutex field: every load/store must hold muPath and not leak non-shareable values.
					if x.Referrers() != nil {
						for _, r := range *x.Referrers() {
							if _, dbg := r.(*ssa.DebugRef); dbg {
								continue
							}
							switch u := r.(type) {
							case *ssa.Store:
								if u.Addr != x || !held(u, lockWrite) || !st.cls.Shareable(u.Val.Type()) {
									allSafe = false
									return
								}
							case *ssa.UnOp:
								if u.Op != token.MUL || u.X != x || !held(u, lockRead) || !st.cls.Shareable(u.Type()) {
									allSafe = false
									return
								}
							default:
								allSafe = false
								return
							}
						}
					}
				case *ssa.Store:
					if x.Addr == c.g {
						allSafe = false
					}
				case *ssa.UnOp:
					if x.Op == token.MUL && x.X == c.g {
						allSafe = false
					}
				}
			})
			if !allSafe {
				break
			}
		}
		if allSafe {
			st.autoGuarded[c.gv] = c.muFld
			for i := range c.s.NumFields() {
				if i != c.muIdx {
					st.autoGuarded[c.s.Field(i)] = c.muFld
				}
			}
		}
	}
}
