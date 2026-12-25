package ownership

import (
	"cmp"
	"fmt"
	"go/constant"
	"go/token"
	"go/types"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// SAFE009: memory annotated //gosree:guarded_by is read or written only while its mutex is held, a
// //gosree:holds helper is called only with its mutex held, and nothing non-shareable read from guarded
// memory leaves the lock (returned, sent, stored elsewhere, handed to a goroutine or to a callee that
// may keep it).
//
// "Held" is a forward must-analysis per function over the set of locked guard paths. A guard path is
// a root SSA value plus field and load steps, so "the same mutex" means the same path from the same
// value: an alias reached another way is a different path, which over-reports, never under-reports.
// Lock and RLock add a path, Unlock and RUnlock remove it, a successful TryLock adds it on its branch,
// a deferred Unlock changes nothing until return. A call may release a lock: a function of this
// package that unlocks one of its parameters' mutexes (summarised), or any function of another
// package or dynamic call that receives the mutex or an object containing it. A closure called in
// place starts with its caller's locks; any other function starts with none, plus its //gosree:holds.

type guardPath struct {
	root  ssa.Value
	steps string
}

type lockMode uint8

const (
	lockRead lockMode = 1 + iota
	lockWrite
)

// lockset is the set of held guards; nil stands for "not reached yet" (the top of the lattice).
type lockset map[guardPath]lockMode

func (s lockset) clone() lockset {
	out := make(lockset, len(s))
	for k, v := range s {
		out[k] = v
	}
	return out
}

// meet intersects two locksets, keeping the weaker mode.
func meet(a, b lockset) lockset {
	if a == nil {
		return b.clone()
	}
	out := lockset{}
	for k, m := range a {
		if n, ok := b[k]; ok {
			out[k] = min(m, n)
		}
	}
	return out
}

func sameLockset(a, b lockset) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// pathOf returns the guard path of v: a root value with the field and load steps that reach v. A
// load is a step only through a variable cell assigned once before it; any other load breaks the
// path, because what it reads may change.
//
// The walk has no step limit and needs none: each step goes to an operand of the value, or from a
// load to the value a store that dominates the load put there, and both are defined strictly
// earlier, so no value comes round twice. With a limit (it was 32) a lock reached through a longer
// path was not seen to be taken, and the guarded access under it was reported.
func pathOf(v ssa.Value) (guardPath, bool) {
	var steps []string
	for {
		switch x := v.(type) {
		case *ssa.FieldAddr:
			steps = append(steps, "."+strconv.Itoa(x.Field))
			v = x.X
		case *ssa.Field:
			steps = append(steps, "."+strconv.Itoa(x.Field))
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		case *ssa.UnOp:
			if x.Op != token.MUL || !stableLoad(x) {
				return guardPath{}, false
			}
			if sv := uncapturedSingleStore(x); sv != nil {
				v = sv
				continue
			}
			steps = append(steps, "*")
			v = x.X
		default:
			slices.Reverse(steps)
			return guardPath{v, strings.Join(steps, "")}, true
		}
	}
}

// cellModifiedBefore reports whether the local cell may be written by any instruction other than
// initStore on a path that can reach load. This catches pointer redirects through &p passed to a
// helper (redirect(&p, b)), stored in another pointer (pp := &p), or captured by a mutating closure,
// while keeping loads before the redirect valid.
func cellModifiedBefore(cell *ssa.Alloc, initStore *ssa.Store, load *ssa.UnOp) bool {
	var cellUsesCache *cellUses
	getUses := func() cellUses {
		if cellUsesCache == nil {
			u := usesOfCell(cell)
			cellUsesCache = &u
		}
		return *cellUsesCache
	}
	hasOtherWrite := func() bool {
		u := getUses()
		if u.open {
			return true
		}
		for _, st := range u.stores {
			if st != initStore {
				return true
			}
		}
		return false
	}
	for _, r := range *cell.Referrers() {
		switch r := r.(type) {
		case *ssa.DebugRef, *ssa.BinOp:
			continue
		case *ssa.UnOp:
			if r.Op == token.MUL {
				continue
			}
			if hasOtherWrite() {
				return true
			}
		case *ssa.Store:
			if r.Addr == cell {
				if r == initStore {
					continue
				}
				if ssautil.ReachableAfter(r)(load) {
					return true
				}
				continue
			}
			// Address of cell stored elsewhere (e.g. pp := &p).
			if hasOtherWrite() && ssautil.ReachableAfter(r)(load) {
				return true
			}
		case *ssa.MakeClosure:
			for j, b := range r.Bindings {
				if b == cell && freeVarWritten(r.Fn.(*ssa.Function).FreeVars[j]) {
					if ssautil.ReachableAfter(r)(load) {
						return true
					}
				}
			}
		case ssa.CallInstruction:
			if hasOtherWrite() && ssautil.ReachableAfter(r)(load) {
				return true
			}
		default:
			if hasOtherWrite() {
				return true
			}
		}
	}
	return false
}

func uncapturedSingleStore(load *ssa.UnOp) ssa.Value {
	cell, ok := load.X.(*ssa.Alloc)
	if !ok {
		return nil
	}
	var store *ssa.Store
	for _, r := range *cell.Referrers() {
		switch r := r.(type) {
		case *ssa.MakeClosure:
			return nil
		case *ssa.Store:
			if r.Addr == cell {
				if store != nil {
					return nil
				}
				store = r
			}
		}
	}
	if store != nil && store.Block() != nil && ssautil.Dominates(store, load) && !cellModifiedBefore(cell, store, load) {
		return store.Val
	}
	return nil
}

// stableLoad reports whether a load reads a variable cell that holds one value for the whole time
// the load can see it: a captured variable the closure never assigns, or a local cell stored once
// before the load with no intervening write/redirect, or a struct pointer field not reassigned in
// this function.
func stableLoad(load *ssa.UnOp) bool {
	switch cell := load.X.(type) {
	case *ssa.FreeVar:
		u := usesOfAddress(cell)
		return !u.open && len(u.stores) == 0
	case *ssa.Alloc:
		var store *ssa.Store
		for _, r := range *cell.Referrers() {
			switch r := r.(type) {
			case *ssa.Store:
				if r.Addr == cell {
					if store != nil {
						return false
					}
					store = r
				}
			case *ssa.MakeClosure:
				// A closure that assigns the variable makes it change under us.
				for j, b := range r.Bindings {
					if b == cell && freeVarWritten(r.Fn.(*ssa.Function).FreeVars[j]) {
						return false
					}
				}
			}
		}
		if store != nil && (store.Block() == nil || !ssautil.Dominates(store, load)) {
			return false
		}
		return !cellModifiedBefore(cell, store, load)
	case *ssa.FieldAddr:
		fn := load.Parent()
		if fn == nil {
			return false
		}
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				if s, ok := ins.(*ssa.Store); ok {
					if fa, ok := s.Addr.(*ssa.FieldAddr); ok && fa.Field == cell.Field && types.Identical(fa.X.Type(), cell.X.Type()) {
						return false
					}
				}
			}
		}
		return true
	}
	return false
}

// slot is guarded memory: the field or package variable an access reaches, and the guard path of
// its mutex at that access (unknown when the base has no path).
type slot struct {
	v      *types.Var
	mu     *types.Var
	muPath guardPath
	known  bool
	base   guardPath // the guarded object's path; root only for package variables
}

func (s slot) name() string {
	switch {
	case s.v.IsField():
		return "field " + s.v.Name()
	case s.v.Parent() == s.v.Pkg().Scope():
		return "package variable " + s.v.Name()
	}
	return "local variable " + s.v.Name()
}

// guardedAt reports whether v itself names guarded memory: a field address or field of a guarded
// field, a guarded package variable, or the cell of a guarded local.
func (st *state) guardedAt(v ssa.Value) (slot, bool) {
	switch x := v.(type) {
	case *ssa.FieldAddr:
		s, ok := derefStruct(x.X.Type())
		if !ok {
			return slot{}, false
		}
		return st.fieldSlot(s, x.Field, x.X)
	case *ssa.Field:
		s, ok := x.X.Type().Underlying().(*types.Struct)
		if !ok {
			return slot{}, false
		}
		return st.fieldSlot(s, x.Field, x.X)
	case *ssa.Global:
		gv, ok := x.Object().(*types.Var)
		if !ok {
			return slot{}, false
		}
		mu := st.ix.Guarded[gv]
		if mu == nil {
			return slot{}, false
		}
		out := slot{v: gv, mu: mu, base: guardPath{root: x}}
		if mg, ok := st.ssa.Pkg.Members[mu.Name()].(*ssa.Global); ok {
			out.muPath, out.known = guardPath{root: mg}, true
		}
		return out, true
	case *ssa.Alloc, *ssa.FreeVar:
		return st.localSlot(x)
	}
	return slot{}, false
}

func (st *state) fieldSlot(s *types.Struct, i int, base ssa.Value) (slot, bool) {
	f := s.Field(i).Origin()
	mu := st.ix.Guarded[f]
	if mu == nil {
		return slot{}, false
	}
	out := slot{v: f, mu: mu}
	j := -1
	for k := range s.NumFields() {
		if s.Field(k).Origin() == mu {
			j = k
		}
	}
	if bp, ok := pathOf(base); ok && j >= 0 {
		out.base = bp
		out.muPath = guardPath{bp.root, bp.steps + "." + strconv.Itoa(j)}
		out.known = true
	}
	return out, true
}

func derefStruct(t types.Type) (*types.Struct, bool) {
	p, ok := t.Underlying().(*types.Pointer)
	if !ok {
		return nil, false
	}
	s, ok := p.Elem().Underlying().(*types.Struct)
	return s, ok
}

// slotOf follows v back through derivations, loads, phis, and linked call results to a guarded
// memory slot it was read from or points into.
func (st *state) slotOf(v ssa.Value) (slot, bool) {
	slots := st.slotsOf(v)
	if len(slots) == 0 {
		return slot{}, false
	}
	return slots[0], true
}

// slotsOf returns every guarded memory slot that v may derive from, tracing through derivations,
// loads, ssa.Phi merges, ssa.Call results (via FuncFact/summary Links), and local alloc stores.
func (st *state) slotsOf(v ssa.Value) []slot {
	var out []slot
	seen := map[ssa.Value]bool{}
	seenSlot := map[slot]bool{}
	addSlot := func(s slot) {
		if !seenSlot[s] {
			seenSlot[s] = true
			out = append(out, s)
		}
	}
	var walk func(cur ssa.Value)
	callResult := func(call *ssa.Call, resIdx int) {
		cc := call.Common()
		if b, ok := cc.Value.(*ssa.Builtin); ok {
			if (b.Name() == "append" || b.Name() == "ssa:wrapnilchk") && len(cc.Args) > 0 {
				walk(cc.Args[0])
			}
			return
		}
		callee := cc.StaticCallee()
		if callee == nil || cc.IsInvoke() {
			return
		}
		sum := st.summary(callee)
		if sum == nil {
			return
		}
		nArgs := len(cc.Args)
		for _, l := range sum.links {
			if l.B == nArgs+resIdx && l.DepthB == 0 && l.A < nArgs {
				walk(cc.Args[l.A])
			}
		}
	}
	walk = func(cur ssa.Value) {
		if cur == nil || seen[cur] {
			return
		}
		seen[cur] = true
		if s, ok := st.guardedAt(cur); ok {
			addSlot(s)
			return
		}
		switch x := cur.(type) {
		case *ssa.FieldAddr:
			walk(x.X)
		case *ssa.IndexAddr:
			walk(x.X)
		case *ssa.Field:
			walk(x.X)
		case *ssa.Index:
			walk(x.X)
		case *ssa.Lookup:
			walk(x.X)
		case *ssa.Extract:
			if call, ok := x.Tuple.(*ssa.Call); ok {
				callResult(call, x.Index)
				return
			}
			walk(x.Tuple)
		case *ssa.Slice:
			walk(x.X)
		case *ssa.SliceToArrayPointer:
			walk(x.X)
		case *ssa.ChangeType:
			walk(x.X)
		case *ssa.Convert:
			walk(x.X)
		case *ssa.MultiConvert:
			walk(x.X)
		case *ssa.MakeInterface:
			walk(x.X)
		case *ssa.ChangeInterface:
			walk(x.X)
		case *ssa.TypeAssert:
			walk(x.X)
		case *ssa.Phi:
			for _, e := range x.Edges {
				walk(e)
			}
		case *ssa.Call:
			if x.Call.Signature().Results().Len() == 1 {
				callResult(x, 0)
			}
		case *ssa.UnOp:
			if x.Op != token.MUL {
				return
			}
			if a, ok := x.X.(*ssa.Alloc); ok && a.Referrers() != nil {
				if _, isLocalGuard := st.localGuards[a]; !isLocalGuard {
					for _, ref := range *a.Referrers() {
						if store, ok := ref.(*ssa.Store); ok && store.Addr == a {
							walk(store.Val)
						}
					}
				}
			}
			walk(x.X)
		}
	}
	walk(v)
	return out
}

// guardedFieldsOf returns guarded slots for every guarded field inside the struct value or
// pointer-to-struct value v (including nested value struct fields).
func (st *state) guardedFieldsOf(v ssa.Value) []slot {
	if v == nil {
		return nil
	}
	// If v is the result of a struct dereference *p, use p as the base so muPath matches p.mu.
	base := v
	if u, ok := v.(*ssa.UnOp); ok && u.Op == token.MUL {
		if _, isStructPtr := derefStruct(u.X.Type()); isStructPtr {
			base = u.X
		}
	}
	var rootStruct *types.Struct
	if s, ok := derefStruct(base.Type()); ok {
		rootStruct = s
	} else if s, ok := base.Type().Underlying().(*types.Struct); ok {
		rootStruct = s
	} else {
		return nil
	}
	bp, bpOK := pathOf(base)
	var out []slot
	seenTypes := map[*types.Struct]bool{}
	var collect func(s *types.Struct, prefix string)
	collect = func(s *types.Struct, prefix string) {
		if seenTypes[s] {
			return
		}
		seenTypes[s] = true
		for i := range s.NumFields() {
			f := s.Field(i).Origin()
			if mu := st.ix.Guarded[f]; mu != nil {
				sl := slot{v: f, mu: mu}
				if bpOK {
					j := -1
					for k := range s.NumFields() {
						if s.Field(k).Origin() == mu {
							j = k
							break
						}
					}
					if j >= 0 {
						sl.base = guardPath{bp.root, bp.steps + prefix}
						sl.muPath = guardPath{bp.root, bp.steps + prefix + "." + strconv.Itoa(j)}
						sl.known = true
					}
				}
				out = append(out, sl)
			}
			if sub, ok := s.Field(i).Type().Underlying().(*types.Struct); ok {
				collect(sub, prefix+"."+strconv.Itoa(i))
			}
		}
	}
	collect(rootStruct, "")
	return out
}

type lockOpKind uint8

const (
	opLock lockOpKind = 1 + iota
	opRLock
	opUnlock
	opTryLock
	opTryRLock
)

var lockOps = map[string]lockOpKind{
	"(*sync.Mutex).Lock":       opLock,
	"(*sync.Mutex).Unlock":     opUnlock,
	"(*sync.Mutex).TryLock":    opTryLock,
	"(*sync.RWMutex).Lock":     opLock,
	"(*sync.RWMutex).Unlock":   opUnlock,
	"(*sync.RWMutex).TryLock":  opTryLock,
	"(*sync.RWMutex).RLock":    opRLock,
	"(*sync.RWMutex).RUnlock":  opUnlock,
	"(*sync.RWMutex).TryRLock": opTryRLock,
}

// lockOp returns the mutex operation a call is and the mutex it is on: a call of a mutex method,
// or of a value that can be nothing but one bound to its mutex (f := mu.Unlock; f()). A call that
// may be one among other things is not one here: lockTargetOp answers for each thing it may be.
func lockOp(cc *ssa.CallCommon) (lockOpKind, ssa.Value) {
	if targets, all := lockCallTargetsAll(cc); all && len(targets) == 1 {
		return lockTargetOp(targets[0])
	}
	return 0, nil
}

// lockTarget is one function a call may run, with what it runs on: the call's arguments, and for
// a method value (s.m used as a value) the method as declared, with its receiver ahead of them.
type lockTarget struct {
	fn   *ssa.Function
	mc   *ssa.MakeClosure // the closure, for what it captures; nil for a function or a method value
	args []ssa.Value
	// entered: callTarget.entered, for a target that was read out of a variable.
	entered map[*ssa.Function][]*ssa.Call
}

// lockTargetOp returns the mutex operation a target is and the mutex it is on.
func lockTargetOp(t lockTarget) (lockOpKind, ssa.Value) {
	if len(t.args) == 0 {
		return 0, nil
	}
	obj, ok := t.fn.Object().(*types.Func)
	if !ok {
		return 0, nil
	}
	return lockOps[obj.FullName()], t.args[0]
}

// methodValue returns the method and the receiver a target is when it is a method value: the
// method as declared, which is what the summaries are kept for. An interface's method has none.
func methodValue(t callTarget) (*ssa.Function, ssa.Value) {
	if t.mc == nil || len(t.mc.Bindings) != 1 || !isBoundMethodWrapper(t.fn) {
		return nil, nil
	}
	method := methodBehind(t.fn)
	if method == nil {
		return nil, nil
	}
	// The receiver as the method takes it: a promoted method's receiver is a field of what the
	// value was made from, and no path from the one is a path from the other.
	if recv := method.Signature.Recv(); recv == nil || !types.Identical(recv.Type(), t.mc.Bindings[0].Type()) {
		return nil, nil
	}
	return method, t.mc.Bindings[0]
}

// release is a mutex a function unlocks, as a path from a parameter, free variable, or global.
// When prefix is true, any held lock whose path starts with steps on the same root may be unlocked.
type release struct {
	param  int
	free   int
	global *ssa.Global
	steps  string
	prefix bool
}

// guardState holds the per-package results the lock analysis shares between functions.
type guardState struct {
	releases map[*ssa.Function][]release
	acquires map[*ssa.Function][]acquire
	before   map[*ssa.Function]map[ssa.Instruction]lockset
	initOnly map[*ssa.Function]bool
	visiting map[*ssa.Function]bool
}

// checkGuarded runs SAFE009 over the package's functions.
func (st *state) checkGuarded(fns []*ssa.Function) {
	if len(st.ix.Guarded) == 0 && len(st.ix.Holds) == 0 && len(st.ix.IfaceHolds) == 0 && !st.hasInterfaceHoldsInvoke(fns) {
		return
	}
	gs := st.ensureGuardSummaries(fns)
	for _, fn := range fns {
		if len(fn.Blocks) > 0 {
			st.locksOf(gs, fn)
		}
	}
	for _, fn := range fns {
		if len(fn.Blocks) > 0 {
			st.checkGuardedFunc(gs, fn)
		}
	}
}

func (st *state) hasInterfaceHoldsInvoke(fns []*ssa.Function) bool {
	found := false
	for _, fn := range fns {
		if found {
			return true
		}
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			if found {
				return
			}
			ci, ok := ins.(ssa.CallInstruction)
			if !ok || !ci.Common().IsInvoke() {
				return
			}
			cc := ci.Common()
			if imf := st.interfaceMethodContract(cc.Value.Type(), cc.Method.Name()); imf != nil && len(imf.Holds) > 0 {
				found = true
			}
		})
	}
	return found
}

func (st *state) hasLockOps(fns []*ssa.Function) bool {
	if len(st.ix.Holds) > 0 {
		return true
	}
	found := false
	for _, fn := range fns {
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			if found {
				return
			}
			c, ok := ins.(ssa.CallInstruction)
			if !ok {
				return
			}
			cc := c.Common()
			// Any function the call may run that takes a lock.
			for _, t := range lockCallTargets(cc) {
				if k, _ := lockTargetOp(t); k == opLock || k == opRLock || k == opTryLock || k == opTryRLock {
					found = true
					return
				}
				if t.fn.Pkg != st.ssa.Pkg && len(st.summary(t.fn).acquires) > 0 {
					found = true
					return
				}
			}
		})
		if found {
			return true
		}
	}
	return false
}

func stepCount(steps string) int {
	n := 0
	for i := 0; i < len(steps); i++ {
		if steps[i] == '.' || steps[i] == '*' {
			n++
		}
	}
	return n
}

func truncateSteps(steps string, maxSteps int) string {
	n := 0
	for i := 0; i < len(steps); i++ {
		if steps[i] == '.' || steps[i] == '*' {
			if n == maxSteps {
				return steps[:i]
			}
			n++
		}
	}
	return steps
}

func singleStoredParam(fn *ssa.Function, cell *ssa.Alloc) int {
	if fn == nil || cell == nil || cell.Parent() != fn {
		return -1
	}
	refs := cell.Referrers()
	if refs == nil {
		return -1
	}
	var store *ssa.Store
	for _, r := range *refs {
		switch r := r.(type) {
		case *ssa.Store:
			if r.Addr == cell {
				if store != nil {
					return -1
				}
				store = r
			}
		case *ssa.MakeClosure:
			for j, b := range r.Bindings {
				if b == cell && freeVarWritten(r.Fn.(*ssa.Function).FreeVars[j]) {
					return -1
				}
			}
		}
	}
	if store == nil {
		return -1
	}
	for i, p := range fn.Params {
		if store.Val == p {
			return i
		}
	}
	return -1
}

func hasStepPrefix(steps, prefix string) bool {
	if prefix == "" || steps == prefix {
		return true
	}
	if !strings.HasPrefix(steps, prefix) {
		return false
	}
	next := steps[len(prefix)]
	return next == '.' || next == '*'
}

// releaseSummaries computes, for each function of the package, the mutexes it may leave
// unlocked: Unlock or RUnlock (deferred or not) on a parameter, free-var, or global path,
// directly or through calls. Recursive path growth is soundly widened to a prefix after a
// bounded step depth so recursive tree/graph walkers terminate in linear time.
func (st *state) releaseSummaries(fns []*ssa.Function) map[*ssa.Function][]release {
	const (
		maxReleaseSteps  = 8
		maxReleasesPerFn = 32
	)
	out := map[*ssa.Function][]release{}
	seen := map[*ssa.Function]map[release]bool{}
	inPkg := make(map[*ssa.Function]bool, len(fns))
	for _, fn := range fns {
		inPkg[fn] = true
	}

	paramIndex := func(fn *ssa.Function, v ssa.Value) int {
		for i, p := range fn.Params {
			if p == v {
				return i
			}
		}
		return -1
	}
	toRelease := func(fn *ssa.Function, p guardPath, prefix bool) (release, bool) {
		if i := paramIndex(fn, p.root); i >= 0 {
			return release{param: i, free: -1, steps: p.steps, prefix: prefix}, true
		}
		if alloc, ok := p.root.(*ssa.Alloc); ok && strings.HasPrefix(p.steps, "*") {
			if i := singleStoredParam(fn, alloc); i >= 0 {
				return release{param: i, free: -1, steps: p.steps[1:], prefix: prefix}, true
			}
		}
		if fv, ok := p.root.(*ssa.FreeVar); ok {
			if i := slices.Index(fn.FreeVars, fv); i >= 0 {
				return release{param: -1, free: i, steps: p.steps, prefix: prefix}, true
			}
		}
		if g, ok := p.root.(*ssa.Global); ok {
			return release{param: -1, free: -1, global: g, steps: p.steps, prefix: prefix}, true
		}
		return release{}, false
	}
	metrics := &releaseMetrics{}
	if observeRelease != nil {
		defer func() { observeRelease(st.pass.Pkg, *metrics) }()
	}
	add := func(fn *ssa.Function, r release) bool {
		metrics.work++
		if stepCount(r.steps) > maxReleaseSteps {
			r.steps = truncateSteps(r.steps, maxReleaseSteps)
			r.prefix = true
			metrics.stepCaps++
		}
		if len(out[fn]) >= maxReleasesPerFn {
			r.steps = ""
			r.prefix = true
			metrics.countCaps++
		}
		s := seen[fn]
		if s == nil {
			s = map[release]bool{}
			seen[fn] = s
		}
		if s[r] {
			return false
		}
		for _, cur := range out[fn] {
			if cur.prefix && cur.param == r.param && cur.free == r.free && cur.global == r.global && hasStepPrefix(r.steps, cur.steps) {
				return false
			}
		}
		s[r] = true
		out[fn] = append(out[fn], r)
		return true
	}

	type callEdge struct {
		callee *ssa.Function
		args   []ssa.Value
		mc     *ssa.MakeClosure
	}
	edgesOf := make(map[*ssa.Function][]callEdge, len(fns))
	callers := make(map[*ssa.Function][]*ssa.Function, len(fns))
	inQueue := make(map[*ssa.Function]bool, len(fns))
	var queue []*ssa.Function
	enqueue := func(fn *ssa.Function) {
		if !inQueue[fn] && st.holdsOf(fn) == nil {
			inQueue[fn] = true
			queue = append(queue, fn)
		}
	}

	for _, fn := range fns {
		if st.holdsOf(fn) != nil {
			continue // a //gosree:holds function must not release (SAFE007 checks it)
		}
		callerSeen := map[*ssa.Function]bool{}
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			c, ok := ins.(ssa.CallInstruction)
			if !ok {
				return
			}
			cc := c.Common()
			if callsCutVariable(cc) {
				// A closure fn made over anything it can name may be what the call runs: fn may
				// leave unlocked whatever its parameters and free variables reach.
				for i := range fn.Params {
					add(fn, release{param: i, free: -1, prefix: true})
				}
				for i := range fn.FreeVars {
					add(fn, release{param: -1, free: i, prefix: true})
				}
			}
			// Every function the call may run: a release by any one of them is a release.
			for _, t := range lockCallTargets(cc) {
				if k, recv := lockTargetOp(t); k != 0 {
					if p, ok := pathOf(recv); ok && k == opUnlock {
						if rel, ok := toRelease(fn, p, false); ok {
							add(fn, rel)
						}
					}
					continue
				}
				callee := t.fn
				if !inPkg[callee] {
					continue
				}
				edgesOf[fn] = append(edgesOf[fn], callEdge{callee: callee, args: t.args, mc: t.mc})
				if !callerSeen[callee] {
					callerSeen[callee] = true
					callers[callee] = append(callers[callee], fn)
				}
			}
		})
	}

	propagate := func(fn *ssa.Function) bool {
		metrics.work++
		changed := false
		for _, e := range edgesOf[fn] {
			for _, r := range out[e.callee] {
				if r.global != nil {
					if add(fn, r) {
						changed = true
					}
					continue
				}
				var base ssa.Value
				switch {
				case r.param >= 0 && r.param < len(e.args):
					base = e.args[r.param]
				case r.free >= 0 && e.mc != nil && r.free < len(e.mc.Bindings):
					base = e.mc.Bindings[r.free]
				default:
					continue
				}
				if p, ok := pathOf(base); ok {
					if rel, ok := toRelease(fn, guardPath{p.root, p.steps + r.steps}, r.prefix); ok && add(fn, rel) {
						changed = true
					}
				}
			}
		}
		return changed
	}

	// Evaluate in bottom-up post-order first so arbitrarily deep non-recursive call DAGs
	// converge in a single pass, then run the monotone worklist to exact fixpoint on SCC cycles
	// (guaranteed finite because maxReleaseSteps and maxReleasesPerFn cap out[fn]).
	visited := make(map[*ssa.Function]bool, len(fns))
	postOrder := make([]*ssa.Function, 0, len(fns))
	var dfs func(fn *ssa.Function)
	dfs = func(fn *ssa.Function) {
		metrics.work++
		if visited[fn] {
			return
		}
		visited[fn] = true
		for _, e := range edgesOf[fn] {
			dfs(e.callee)
		}
		if st.holdsOf(fn) == nil {
			postOrder = append(postOrder, fn)
		}
	}
	for _, fn := range fns {
		dfs(fn)
	}
	for _, fn := range postOrder {
		propagate(fn)
		if len(out[fn]) > 0 {
			for _, caller := range callers[fn] {
				enqueue(caller)
			}
		}
	}

	for len(queue) > 0 {
		fn := queue[0]
		queue = queue[1:]
		delete(inQueue, fn)
		if propagate(fn) {
			for _, caller := range callers[fn] {
				enqueue(caller)
			}
		}
	}
	return out
}

// holdsOf returns the //gosree:holds mutexes of fn, or nil.
func (st *state) holdsOf(fn *ssa.Function) []*types.Var {
	obj, ok := fn.Object().(*types.Func)
	if !ok {
		return nil
	}
	return st.ix.Holds[obj.Origin()]
}

// holdsPaths maps fn's //gosree:holds mutexes to guard paths in fn (callee) or, given the call's
// arguments, in the caller.
func (st *state) holdsPaths(fn *ssa.Function, recv ssa.Value) []guardPath {
	var out []guardPath
	for _, mu := range st.holdsOf(fn) {
		if mu.IsField() {
			if recv == nil {
				out = append(out, guardPath{})
				continue
			}
			s, ok := derefStruct(recv.Type())
			if !ok {
				continue
			}
			bp, ok := pathOf(recv)
			if !ok {
				out = append(out, guardPath{}) // unknown: never held
				continue
			}
			for k := range s.NumFields() {
				if s.Field(k).Origin() == mu {
					out = append(out, guardPath{bp.root, bp.steps + "." + strconv.Itoa(k)})
				}
			}
			continue
		}
		if g, ok := st.ssa.Pkg.Members[mu.Name()].(*ssa.Global); ok {
			out = append(out, guardPath{root: g})
		}
	}
	return out
}

// holdsEntry is the lockset of fn's //gosree:holds mutexes.
func (st *state) holdsEntry(fn *ssa.Function) lockset {
	var recv ssa.Value
	if len(fn.Params) > 0 {
		recv = fn.Params[0]
	}
	entry := lockset{}
	for _, p := range st.holdsPaths(fn, recv) {
		entry[p] = lockWrite
	}
	return entry
}

// entryLocks is what fn may assume held on entry: its //gosree:holds mutexes, and for a closure called
// in place or passed only to SyncCall parameters, what its caller (and any same-package SyncCall
// callee) holds at every such call, minus any mutexes the callee may unlock.
func (st *state) entryLocks(gs *guardState, fn *ssa.Function) lockset {
	entry := st.holdsEntry(fn)
	parent := fn.Parent()
	if parent == nil || len(parent.Blocks) == 0 {
		return entry
	}
	var inherited lockset
	calls := 0
	for _, b := range parent.Blocks {
		for _, ins := range b.Instrs {
			mc, ok := ins.(*ssa.MakeClosure)
			if !ok || mc.Fn != fn {
				continue
			}
			seen := map[ssa.Value]bool{}
			var visit func(v ssa.Value) bool
			visit = func(v ssa.Value) bool {
				if seen[v] {
					return true
				}
				seen[v] = true
				refs := v.Referrers()
				if refs == nil {
					return false
				}
				for _, r := range *refs {
					if _, dbg := r.(*ssa.DebugRef); dbg {
						continue
					}
					if ct, ok := r.(*ssa.ChangeType); ok {
						if !visit(ct) {
							return false
						}
						continue
					}
					c, ok := r.(*ssa.Call)
					if !ok {
						return false // defer, go, store, return, etc.
					}
					if c.Call.Value == v && v == mc && !usedAsArg(c, v, -1) {
						calls++
						at := st.locksOf(gs, parent)[c]
						inherited = meet(inherited, translate(at, mc))
						continue
					}
					at, ok := st.syncCallEntryLocks(gs, parent, c, v)
					if !ok {
						return false
					}
					calls++
					inherited = meet(inherited, translate(at, mc))
				}
				return true
			}
			if !visit(mc) {
				return entry
			}
		}
	}
	if calls == 0 {
		return entry
	}
	for k, m := range inherited {
		entry[k] = max(entry[k], m)
	}
	return entry
}

// syncCallEntryLocks computes the locks held at the invocation of closure argument v passed to a
// SyncCall parameter of c in parent, or returns false if c is not a synchronous SyncCall of v.
func (st *state) syncCallEntryLocks(gs *guardState, parent *ssa.Function, c *ssa.Call, v ssa.Value) (lockset, bool) {
	cc := c.Common()
	if cc.IsInvoke() || cc.Value == v {
		return nil, false
	}
	if _, isSpawn := st.spawnOf(parent, c); isSpawn {
		return nil, false
	}
	var argIdxs []int
	for i, a := range cc.Args {
		if a == v {
			argIdxs = append(argIdxs, i)
		}
	}
	if len(argIdxs) == 0 {
		return nil, false
	}
	var targets []calledFunc
	if callee := cc.StaticCallee(); callee != nil {
		targets = []calledFunc{{fn: callee}}
	} else {
		var all bool
		targets, all = st.calledFunctions(parent, cc.Value)
		if !all || len(targets) == 0 {
			return nil, false
		}
	}
	for _, t := range targets {
		sum := st.summary(t.fn)
		for _, i := range argIdxs {
			if !sum.syncCalls(i) {
				return nil, false
			}
		}
	}
	at := st.locksOf(gs, parent)[c].clone()
	if at == nil {
		at = lockset{}
	}
	dropRelease := func(target guardPath, prefix bool) {
		if !prefix {
			delete(at, target)
			return
		}
		for k := range at {
			if k.root == target.root && hasStepPrefix(k.steps, target.steps) {
				delete(at, k)
			}
		}
	}
	var calleeHeld lockset
	haveCalleeHeld := false
	for _, t := range targets {
		if t.fn.Pkg == st.ssa.Pkg {
			for _, r := range gs.releases[t.fn] {
				if r.global != nil {
					dropRelease(guardPath{r.global, r.steps}, r.prefix)
					continue
				}
				var base ssa.Value
				switch {
				case r.param >= 0 && r.param < len(cc.Args):
					base = cc.Args[r.param]
				case r.free >= 0 && t.mc != nil && r.free < len(t.mc.Bindings):
					base = t.mc.Bindings[r.free]
				default:
					continue
				}
				if p, ok := pathOf(base); ok {
					dropRelease(guardPath{p.root, p.steps + r.steps}, r.prefix)
				} else {
					killFor(at, base)
				}
			}
			for _, i := range argIdxs {
				ch := st.calleeHeldAtSyncParam(gs, t.fn, i, cc.Args)
				if !haveCalleeHeld {
					calleeHeld = ch
					haveCalleeHeld = true
				} else {
					calleeHeld = meet(calleeHeld, ch)
				}
			}
		} else {
			for j, a := range cc.Args {
				if a != v && !slices.Contains(argIdxs, j) {
					killFor(at, a)
				}
			}
			calleeHeld = lockset{}
			haveCalleeHeld = true
		}
	}
	for k, m := range calleeHeld {
		at[k] = max(at[k], m)
	}
	return at, true
}

// calleeHeldAtSyncParam returns the locks that same-package callee provably holds at every
// invocation of its SyncCall parameter paramIdx, translated to the caller's argument paths.
func (st *state) calleeHeldAtSyncParam(gs *guardState, callee *ssa.Function, paramIdx int, args []ssa.Value) lockset {
	if callee == nil || callee.Pkg != st.ssa.Pkg || len(callee.Blocks) == 0 || paramIdx < 0 || paramIdx >= len(callee.Params) {
		return lockset{}
	}
	p := callee.Params[paramIdx]
	before := st.locksOf(gs, callee)
	var held lockset
	calls := 0
	seen := map[ssa.Value]bool{}
	var visit func(v ssa.Value) bool
	visit = func(v ssa.Value) bool {
		if seen[v] {
			return true
		}
		seen[v] = true
		refs := v.Referrers()
		if refs == nil {
			return true
		}
		for _, r := range *refs {
			switch ins := r.(type) {
			case *ssa.DebugRef:
				continue
			case *ssa.BinOp:
				if isNilCheck(ins, v) {
					continue
				}
				return false
			case *ssa.ChangeType:
				if !visit(ins) {
					return false
				}
			case *ssa.Call:
				if ins.Call.IsInvoke() || ins.Call.Value != v || usedAsArg(ins, v, -1) {
					return false
				}
				at, reached := before[ins]
				if !reached {
					continue
				}
				calls++
				mapped := lockset{}
				for gp, m := range at {
					switch root := gp.root.(type) {
					case *ssa.Global:
						mapped[gp] = max(mapped[gp], m)
					case *ssa.Parameter:
						if k := slices.Index(callee.Params, root); k >= 0 && k < len(args) {
							if ap, ok := pathOf(args[k]); ok {
								k2 := guardPath{ap.root, ap.steps + gp.steps}
								mapped[k2] = max(mapped[k2], m)
							}
						}
					}
				}
				held = meet(held, mapped)
			default:
				return false
			}
		}
		return true
	}
	if !visit(p) || calls == 0 {
		return lockset{}
	}
	return held
}

// translate maps a caller's held guards into the closure mc builds: a guard rooted at a captured
// value is rooted at the matching free variable; package variables and uncaptured parent guards
// stay; the rest are mapped.
func translate(at lockset, mc *ssa.MakeClosure) lockset {
	out := lockset{}
	fn := mc.Fn.(*ssa.Function)
	for p, m := range at {
		if _, ok := p.root.(*ssa.Global); ok {
			out[p] = m
			continue
		}
		bound := false
		for j, b := range mc.Bindings {
			if b == p.root {
				out[guardPath{fn.FreeVars[j], p.steps}] = m
				bound = true
			}
		}
		if !bound {
			out[p] = m
		}
	}
	return out
}

// locksOf runs the must-hold analysis on fn and returns the held guards before each instruction.
func (st *state) locksOf(gs *guardState, fn *ssa.Function) map[ssa.Instruction]lockset {
	if r, ok := gs.before[fn]; ok {
		return r
	}
	if gs.visiting[fn] {
		return map[ssa.Instruction]lockset{}
	}
	gs.visiting[fn] = true
	defer delete(gs.visiting, fn)
	before := st.flow(gs, fn, st.entryLocks(gs, fn))
	gs.before[fn] = before
	return before
}

// flow runs the must-hold analysis on fn from the given entry locks and returns the held guards
// before each reachable instruction.
//
// The passes repeat until nothing changes, with no limit on their number. They end because a
// block's set, once it has one, is only ever replaced by its meet with another set, which can drop
// guards and weaken modes but never add: every change is one of finitely many. With a limit (it
// was 64) a block further than that from the entry kept no set, and what it accessed went unchecked.
func (st *state) flow(gs *guardState, fn *ssa.Function, entry lockset) map[ssa.Instruction]lockset {
	in := make([]lockset, len(fn.Blocks))
	in[0] = entry
	for changed := true; changed; {
		changed = false
		for _, b := range fn.Blocks {
			if in[b.Index] == nil {
				continue
			}
			out := in[b.Index].clone()
			for _, ins := range b.Instrs {
				st.lockStep(gs, out, ins)
			}
			for si, succ := range b.Succs {
				edge := tryEdge(out, b, si)
				next := meet(in[succ.Index], edge)
				if in[succ.Index] == nil {
					next = edge.clone()
				}
				if !sameLockset(next, in[succ.Index]) {
					in[succ.Index] = next
					changed = true
				}
			}
		}
	}
	before := map[ssa.Instruction]lockset{}
	for _, b := range fn.Blocks {
		if in[b.Index] == nil {
			continue
		}
		cur := in[b.Index].clone()
		for _, ins := range b.Instrs {
			before[ins] = cur.clone()
			st.lockStep(gs, cur, ins)
		}
	}
	return before
}

// acquire is a mutex a function returns holding, as a path from one of its parameters (Param >= 0)
// or free variables (Free >= 0).
type acquire struct {
	Param, Free int
	Steps       string
	Mode        lockMode
}

// acquireSummaries computes, for each function of the package, the parameter and captured mutexes it
// holds at every return, after its deferred calls have run: a helper that locks for its caller. It is
// a must property, so a function that locks on one path only acquires nothing. The summaries start
// empty and grow, so every intermediate answer under-approximates what a call acquires, which can
// only over-report.
func (st *state) acquireSummaries(gs *guardState, fns []*ssa.Function) map[*ssa.Function][]acquire {
	const maxAcquireRounds = 16
	gs.acquires = map[*ssa.Function][]acquire{}
	inPkg := make(map[*ssa.Function]bool, len(fns))
	for _, fn := range fns {
		inPkg[fn] = true
	}

	calleesOf := make(map[*ssa.Function][]*ssa.Function, len(fns))
	callers := make(map[*ssa.Function][]*ssa.Function, len(fns))
	directSeed := make(map[*ssa.Function]bool, len(fns))
	inQueue := make(map[*ssa.Function]bool, len(fns))
	var queue []*ssa.Function
	enqueue := func(fn *ssa.Function) {
		if len(fn.Blocks) > 0 && !inQueue[fn] {
			inQueue[fn] = true
			queue = append(queue, fn)
		}
	}

	for _, fn := range fns {
		if len(fn.Blocks) == 0 {
			continue
		}
		if st.holdsOf(fn) != nil {
			directSeed[fn] = true
		}
		callerSeen := map[*ssa.Function]bool{}
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			c, ok := ins.(ssa.CallInstruction)
			if !ok {
				return
			}
			cc := c.Common()
			// Every function the call may run. Whether what one of them takes is held after the
			// call is callStep's to say; here it only makes fn worth evaluating.
			for _, t := range lockCallTargets(cc) {
				if k, _ := lockTargetOp(t); k != 0 {
					if k != opUnlock {
						directSeed[fn] = true
					}
					continue
				}
				callee := t.fn
				if inPkg[callee] {
					if !callerSeen[callee] {
						callerSeen[callee] = true
						calleesOf[fn] = append(calleesOf[fn], callee)
						callers[callee] = append(callers[callee], fn)
					}
				} else if len(st.summary(callee).acquires) > 0 {
					directSeed[fn] = true
				}
			}
		})
	}

	// Evaluate in bottom-up post-order first so arbitrarily deep non-recursive lock-helper DAGs
	// converge in 1 pass, then run bounded worklist rounds for recursive SCC cycles.
	visited := make(map[*ssa.Function]bool, len(fns))
	needsEval := make(map[*ssa.Function]bool, len(fns))
	var postOrder []*ssa.Function
	var dfs func(fn *ssa.Function)
	dfs = func(fn *ssa.Function) {
		if visited[fn] {
			return
		}
		visited[fn] = true
		for _, c := range calleesOf[fn] {
			dfs(c)
			if needsEval[c] {
				needsEval[fn] = true
			}
		}
		if directSeed[fn] {
			needsEval[fn] = true
		}
		if len(fn.Blocks) > 0 {
			postOrder = append(postOrder, fn)
		}
	}
	for _, fn := range fns {
		dfs(fn)
	}
	for _, fn := range postOrder {
		if !needsEval[fn] && len(gs.acquires[fn]) == 0 {
			continue
		}
		next := st.acquiresOf(gs, fn)
		if !slices.Equal(next, gs.acquires[fn]) {
			gs.acquires[fn] = next
			for _, caller := range callers[fn] {
				needsEval[caller] = true
				enqueue(caller)
			}
		}
	}

	visits := map[*ssa.Function]int{}
	for len(queue) > 0 {
		fn := queue[0]
		queue = queue[1:]
		delete(inQueue, fn)
		if visits[fn] >= maxAcquireRounds {
			continue
		}
		visits[fn]++
		next := st.acquiresOf(gs, fn)
		if !slices.Equal(next, gs.acquires[fn]) {
			gs.acquires[fn] = next
			for _, caller := range callers[fn] {
				enqueue(caller)
			}
		}
	}
	return gs.acquires
}

// acquiresOf computes fn's acquires from the current summaries of its callees.
func (st *state) acquiresOf(gs *guardState, fn *ssa.Function) []acquire {
	entry := st.holdsEntry(fn)
	before := st.flow(gs, fn, entry.clone())
	var defers []*ssa.Defer
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		if d, ok := ins.(*ssa.Defer); ok {
			defers = append(defers, d)
		}
	})
	var held lockset
	returns := 0
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		ret, ok := ins.(*ssa.Return)
		if !ok {
			return
		}
		at, reached := before[ret]
		if !reached {
			return
		}
		returns++
		at = at.clone()
		// Deferred calls run at return, last first; one that may not have been registered on this
		// path can only release, so running it anyway under-approximates.
		for i := len(defers) - 1; i >= 0; i-- {
			st.callStep(gs, at, defers[i], defers[i].Common(), false)
		}
		held = meet(held, at)
	})
	if returns == 0 {
		return nil
	}
	var out []acquire
	for p, m := range held {
		if _, ok := entry[p]; ok {
			continue
		}
		a := acquire{Param: -1, Free: -1, Steps: p.steps, Mode: m}
		switch r := p.root.(type) {
		case *ssa.Parameter:
			a.Param = slices.Index(fn.Params, r)
		case *ssa.FreeVar:
			a.Free = slices.Index(fn.FreeVars, r)
		}
		if a.Param >= 0 || a.Free >= 0 {
			out = append(out, a)
		}
	}
	slices.SortFunc(out, func(x, y acquire) int {
		return cmp.Or(cmp.Compare(x.Param, y.Param), cmp.Compare(x.Free, y.Free), strings.Compare(x.Steps, y.Steps))
	})
	return out
}

// unwrapBoolCond strips boolean negations, single-store local loads, and == / != bool constant
// comparisons from a branch condition, returning the underlying SSA value and whether it is negated.
// Every step goes to a value defined strictly earlier (an operand, or what a dominating store put
// in the cell), so it runs to the end; stopping after 16 lost the TryLock behind a longer chain.
func unwrapBoolCond(cond ssa.Value) (ssa.Value, bool) {
	negated := false
	for {
		switch x := cond.(type) {
		case *ssa.UnOp:
			if x.Op == token.NOT {
				negated = !negated
				cond = x.X
				continue
			}
			if x.Op == token.MUL {
				if sv := uncapturedSingleStore(x); sv != nil {
					cond = sv
					continue
				}
			}
		case *ssa.BinOp:
			if x.Op == token.EQL || x.Op == token.NEQ {
				if c, ok := x.Y.(*ssa.Const); ok && c.Value != nil && c.Type().Underlying() == types.Typ[types.Bool] {
					val := constant.BoolVal(c.Value)
					if (x.Op == token.EQL && !val) || (x.Op == token.NEQ && val) {
						negated = !negated
					}
					cond = x.X
					continue
				}
				if c, ok := x.X.(*ssa.Const); ok && c.Value != nil && c.Type().Underlying() == types.Typ[types.Bool] {
					val := constant.BoolVal(c.Value)
					if (x.Op == token.EQL && !val) || (x.Op == token.NEQ && val) {
						negated = !negated
					}
					cond = x.Y
					continue
				}
			}
		}
		break
	}
	return cond, negated
}

// tryEdge adds the lock a TryLock took on the branch where it succeeded.
func tryEdge(out lockset, b *ssa.BasicBlock, succ int) lockset {
	iff, ok := b.Instrs[len(b.Instrs)-1].(*ssa.If)
	if !ok {
		return out
	}
	cond, negated := unwrapBoolCond(iff.Cond)
	c, ok := cond.(*ssa.Call)
	if !ok {
		return out
	}
	k, recv := lockOp(c.Common())
	if k != opTryLock && k != opTryRLock {
		return out
	}
	if (succ == 0) == negated {
		return out
	}
	p, ok := pathOf(recv)
	if !ok {
		return out
	}
	edge := out.clone()
	if k == opTryLock {
		edge[p] = lockWrite
	} else {
		edge[p] = max(edge[p], lockRead)
	}
	return edge
}

// lockStep applies one instruction to the held set.
func (st *state) lockStep(gs *guardState, s lockset, ins ssa.Instruction) {
	c, ok := ins.(ssa.CallInstruction)
	if !ok {
		return
	}
	if _, deferred := ins.(*ssa.Defer); deferred {
		return // a deferred call runs at return
	}
	st.callStep(gs, s, ins, c.Common(), true)
}

// lockCallTargetsAll lists the functions a call may run, each as declared (not an instance), and
// whether that is all of them. A call of an interface method has none here.
func lockCallTargetsAll(cc *ssa.CallCommon) ([]lockTarget, bool) {
	if cc.IsInvoke() {
		return nil, false
	}
	var found []callTarget
	all := true
	if callee := cc.StaticCallee(); callee != nil {
		mc, _ := cc.Value.(*ssa.MakeClosure)
		found = []callTarget{{fn: callee, mc: mc}}
	} else {
		var rest []ssa.Value
		found, rest = callTargets(cc.Value)
		all = len(rest) == 0
	}
	targets := make([]lockTarget, 0, len(found))
	for _, f := range found {
		t := lockTarget{fn: f.fn, mc: f.mc, args: cc.Args, entered: f.entered}
		if method, recv := methodValue(f); method != nil {
			t = lockTarget{fn: method, args: append([]ssa.Value{recv}, cc.Args...), entered: f.entered}
		}
		if o := t.fn.Origin(); o != nil {
			t.fn = o
		}
		targets = append(targets, t)
	}
	return targets, all
}

// callsCutVariable says whether a call is of a variable whose walk was cut short (restCut): the
// variable may then hold any closure made where it is in sight, over any value there, and the
// call may unlock anything those values reach. A call of a function by name, of an interface
// method, or of a variable whose walk read every name is not.
func callsCutVariable(cc *ssa.CallCommon) bool {
	if cc.IsInvoke() || cc.StaticCallee() != nil {
		return false
	}
	_, rest := callTargets(cc.Value)
	return restCut(rest)
}

// lockCallTargets is lockCallTargetsAll for a caller that asks what any one target may do.
func lockCallTargets(cc *ssa.CallCommon) []lockTarget {
	targets, _ := lockCallTargetsAll(cc)
	return targets
}

// callStep applies a call to the held set. With take unset it only releases: a deferred call run at
// return is applied that way, since it may not have been registered on every path.
func (st *state) callStep(gs *guardState, s lockset, ins ssa.Instruction, cc *ssa.CallCommon, take bool) {
	if k, recv := lockOp(cc); k != 0 {
		p, ok := pathOf(recv)
		if !ok {
			return
		}
		switch {
		case k == opLock && take:
			s[p] = lockWrite
		case k == opRLock && take:
			s[p] = max(s[p], lockRead)
		case k == opUnlock:
			delete(s, p)
		}
		return
	}
	if callsCutVariable(cc) {
		// What the variable may hold includes a closure made here over any of this function's
		// values, and run here or as a goroutine it may unlock any of them: nothing is known to
		// be held after the call.
		clear(s)
		return
	}
	if _, isGo := ins.(*ssa.Go); isGo {
		// The goroutine may unlock what it is handed or captures.
		for _, a := range cc.Args {
			killFor(s, a)
		}
		for _, mc := range closureCandidates(cc.Value) {
			for _, b := range mc.Bindings {
				killFor(s, b)
			}
		}
		return
	}
	here := ins.Parent()
	// What the call may run. Each target gives its own releases, whatever the others are: a lock
	// one of them releases is released. A lock is held afterwards only if every one of them
	// returns holding it and the list is known to be all of them.
	targets, all := lockCallTargetsAll(cc)
	if len(targets) == 0 {
		// An interface method, or a called value nothing is known about: anything it receives
		// may be unlocked, and a package mutex may be unlocked by an opaque implementation/callback.
		if cc.IsInvoke() {
			st.killForRegion(here, s, cc.Value)
			if cc.Method.Name() == "Unlock" || cc.Method.Name() == "RUnlock" {
				killCondLocker(s, cc.Value)
			}
		}
		for _, a := range cc.Args {
			st.killForRegion(here, s, a)
		}
		killGlobals(s)
		return
	}
	dropRelease := func(target guardPath, prefix bool) {
		if !prefix {
			delete(s, target)
			return
		}
		for k := range s {
			if k.root == target.root && hasStepPrefix(k.steps, target.steps) {
				delete(s, k)
			}
		}
	}
	// What a target unlocks is named by the values it runs on: its arguments, its receiver, what
	// it captured. A target read out of a variable may have been made in another function, and
	// then those are that function's values. valuesHere brings them here. lost is set when one
	// could not be brought: the target then unlocks something that cannot be named, and nothing
	// is known to be held after the call.
	lost := false
	releaseAt := func(t lockTarget, base ssa.Value, steps string, prefix bool) {
		paths, gone := valuesHere(here, base, steps, t.entered)
		lost = lost || gone
		for _, p := range paths {
			dropRelease(p, prefix)
		}
	}
	// handedOver is killFor for a value a target runs on.
	handedOver := func(t lockTarget, v ssa.Value) {
		for _, u := range argValues(v) {
			releaseAt(t, u, "", true)
		}
	}
	// held is what every target returns holding, translated through what the target runs on, or
	// for a closure through its bindings (as translate does for entry locks).
	var held lockset
	for _, t := range targets {
		got := lockset{}
		k, recv := lockTargetOp(t)
		switch {
		case k != 0:
			// A mutex method bound to its mutex.
			if k == opUnlock {
				releaseAt(t, recv, "", false)
			} else if p, ok := pathOf(recv); ok {
				switch k {
				case opLock:
					got[p] = lockWrite
				case opRLock:
					got[p] = lockRead
				}
			}
		case t.fn.Pkg != st.ssa.Pkg:
			// A function of another package: anything it receives or captures may be unlocked,
			// and it takes what its summary says. If it invokes a same-package closure via a
			// SyncCall parameter, apply any releases performed by that closure too.
			sum := st.summary(t.fn)
			for i, a := range t.args {
				handedOver(t, a)
				if sum.releases(i) {
					st.killForRegion(here, s, a)
				}
				if sum.syncCalls(i) {
					if mc := unwrapClosureArg(a); mc != nil {
						if mcFn, ok := mc.Fn.(*ssa.Function); ok && mcFn.Pkg == st.ssa.Pkg {
							freeHandled := map[int]bool{}
							for _, r := range gs.releases[mcFn] {
								if r.global != nil {
									dropRelease(guardPath{r.global, r.steps}, r.prefix)
									continue
								}
								if r.free >= 0 && r.free < len(mc.Bindings) {
									freeHandled[r.free] = true
									releaseAt(t, mc.Bindings[r.free], r.steps, r.prefix)
								}
							}
							mcSum := st.summary(mcFn)
							for j, b := range mc.Bindings {
								if !freeHandled[j] && mcSum.releasesFree(j) {
									st.killForRegion(here, s, b)
								}
							}
							if mcSum.releasesGlobal {
								killGlobals(s)
							}
						}
					}
				}
			}
			if t.mc != nil {
				for j, b := range t.mc.Bindings {
					handedOver(t, b)
					if sum.releasesFree(j) {
						st.killForRegion(here, s, b)
					}
				}
			}
			if sum.releasesGlobal {
				killGlobals(s)
			}
			for _, a := range sum.acquires {
				if a.Param >= 0 && a.Param < len(t.args) {
					if p, ok := pathOf(t.args[a.Param]); ok {
						k := guardPath{p.root, p.steps + a.Steps}
						got[k] = max(got[k], a.Mode)
					}
				}
			}
		case st.holdsOf(t.fn) == nil:
			// A function of this package, by its summaries. A //gosree:holds function neither
			// releases nor takes: it leaves got empty.
			paramHandled := map[int]bool{}
			freeHandled := map[int]bool{}
			for _, r := range gs.releases[t.fn] {
				if r.global != nil {
					dropRelease(guardPath{r.global, r.steps}, r.prefix)
					continue
				}
				var base ssa.Value
				switch {
				case r.param >= 0 && r.param < len(t.args):
					paramHandled[r.param] = true
					base = t.args[r.param]
				case r.free >= 0 && t.mc != nil && r.free < len(t.mc.Bindings):
					freeHandled[r.free] = true
					base = t.mc.Bindings[r.free]
				default:
					continue
				}
				releaseAt(t, base, r.steps, r.prefix)
			}
			// Fallback to FuncFact/summary release bits for releases that gs.releases could not
			// express as a parameter guardPath (e.g. slice elements or sync.Cond.L).
			sum := st.summary(t.fn)
			for i, a := range t.args {
				if !paramHandled[i] && sum.releases(i) {
					st.killForRegion(here, s, a)
				}
			}
			if t.mc != nil {
				for j, b := range t.mc.Bindings {
					if !freeHandled[j] && sum.releasesFree(j) {
						st.killForRegion(here, s, b)
					}
				}
			}
			if sum.releasesGlobal && !slices.ContainsFunc(gs.releases[t.fn], func(r release) bool { return r.global != nil }) {
				killGlobals(s)
			}
			for _, a := range gs.acquires[t.fn] {
				var base ssa.Value
				switch {
				case a.Param >= 0 && a.Param < len(t.args):
					base = t.args[a.Param]
				case a.Free >= 0 && t.mc != nil && a.Free < len(t.mc.Bindings):
					base = t.mc.Bindings[a.Free]
				default:
					continue
				}
				if p, ok := pathOf(base); ok {
					k := guardPath{p.root, p.steps + a.Steps}
					got[k] = max(got[k], a.Mode)
				}
			}
		}
		if held == nil {
			held = got
			continue
		}
		for k, m := range held {
			if g, ok := got[k]; ok {
				held[k] = min(m, g)
			} else {
				delete(held, k)
			}
		}
	}
	if lost {
		clear(s)
		return
	}
	if !all {
		// Something this did not find may run as well: it may unlock what it is handed or a global
		// mutex, as a call that is not known may, and nothing the others take can be counted on.
		for _, a := range cc.Args {
			st.killForRegion(here, s, a)
		}
		killGlobals(s)
		return
	}
	if !take {
		return
	}
	for k, m := range held {
		s[k] = max(s[k], m)
	}
}

// valuesHere gives the guard paths, in the function here, of what is steps on from a value v that
// a call's target runs on, and whether v is lost: a value of another function that could not be
// brought here.
//
// A target made in here runs on here's values and v's own path is the answer. A target read out
// of a variable may have been stored by another function, and v is then a value of that
// function. It is brought here by its root:
//
//   - a parameter of a function the variable's address was passed to is the argument at each
//     call the address went in by (entered), which is a value of the function that makes the
//     call, brought here in turn;
//   - a variable of that function that holds one of its parameters and nothing else (the cell a
//     closure made there captured) is that parameter;
//   - a captured variable of a closure is what the closure was made with, in the function that
//     made it.
//
// Anything else is lost. A value of here with no path is not: that is as it was, and such a
// value is left out by whoever asks.
//
// Each path is brought once (seen). A helper that calls itself with the variable's address is
// entered by its own call too, where its parameter is its own parameter again: that adds nothing
// and is where the walk ends.
func valuesHere(here *ssa.Function, v ssa.Value, steps string, entered map[*ssa.Function][]*ssa.Call) (paths []guardPath, lost bool) {
	p, ok := pathOf(v)
	if !ok {
		from := functionOf(v)
		return nil, from != nil && from != here
	}
	return rootHere(here, guardPath{p.root, p.steps + steps}, entered, &rootSeen{paths: map[guardPath]bool{}, perRoot: map[ssa.Value]int{}})
}

// rootSeen is what one valuesHere walk has brought: each path once, and how many distinct paths
// it met for each root. A helper that calls itself on a field of its parameter is entered with a
// longer path every time, so no path repeats; past rootPathLimit paths for one root the value is
// lost (reported as unknown) instead of followed without end.
type rootSeen struct {
	paths   map[guardPath]bool
	perRoot map[ssa.Value]int
}

const rootPathLimit = 8

func rootHere(here *ssa.Function, p guardPath, entered map[*ssa.Function][]*ssa.Call, seen *rootSeen) (paths []guardPath, lost bool) {
	from := functionOf(p.root)
	if from == nil || from == here {
		return []guardPath{p}, false
	}
	if seen.paths[p] {
		return nil, false
	}
	if seen.perRoot[p.root] >= rootPathLimit {
		return nil, true
	}
	seen.paths[p] = true
	seen.perRoot[p.root]++
	bring := func(v ssa.Value, steps string) {
		vp, ok := pathOf(v)
		if !ok {
			lost = true
			return
		}
		sub, gone := rootHere(here, guardPath{vp.root, vp.steps + steps}, entered, seen)
		paths = append(paths, sub...)
		lost = lost || gone
	}
	switch root := p.root.(type) {
	case *ssa.Parameter:
		i := slices.Index(from.Params, root)
		calls := entered[canonicalBodyFn(from)]
		if i < 0 || len(calls) == 0 {
			return nil, true
		}
		for _, call := range calls {
			if i >= len(call.Call.Args) {
				return nil, true
			}
			bring(call.Call.Args[i], p.steps)
		}
		return paths, lost
	case *ssa.Alloc:
		if i := singleStoredParam(from, root); i >= 0 && strings.HasPrefix(p.steps, "*") {
			return rootHere(here, guardPath{from.Params[i], p.steps[1:]}, entered, seen)
		}
	case *ssa.FreeVar:
		j := slices.Index(from.FreeVars, root)
		made := false
		if parent := from.Parent(); parent != nil && j >= 0 {
			ssautil.ForEachInstr(parent, func(ins ssa.Instruction) {
				if mc, ok := ins.(*ssa.MakeClosure); ok && mc.Fn == ssa.Value(from) && j < len(mc.Bindings) {
					made = true
					bring(mc.Bindings[j], p.steps)
				}
			})
		}
		return paths, lost || !made
	}
	return nil, true
}

// functionOf is the function a value belongs to, or nil for one that belongs to none (a package
// variable, a function, a constant).
func functionOf(v ssa.Value) *ssa.Function {
	switch x := v.(type) {
	case *ssa.Parameter:
		return x.Parent()
	case *ssa.FreeVar:
		return x.Parent()
	case ssa.Instruction:
		return x.Parent()
	}
	return nil
}

// killFor drops every held guard inside the object v points to (or v itself, for &mu). It looks
// through interface boxing and into slices (variadic or literal) where elements may hold mutexes.
func killFor(s lockset, v ssa.Value) {
	for _, u := range argValues(v) {
		p, ok := pathOf(u)
		if !ok {
			continue
		}
		for k := range s {
			if k.root == p.root && hasStepPrefix(k.steps, p.steps) {
				delete(s, k)
			}
		}
	}
}

// killGlobals drops every held guard rooted at a package-level global variable.
func killGlobals(s lockset) {
	for k := range s {
		if _, ok := k.root.(*ssa.Global); ok {
			delete(s, k)
		}
	}
}

// killCondLocker drops held locks reachable from the base object(s) of a sync.Locker interface
// receiver (such as s.cond.L.Unlock()), including local sync.NewCond(&mu) origins.
func killCondLocker(s lockset, v ssa.Value) {
	seen := map[ssa.Value]bool{}
	var walk func(cur ssa.Value)
	walk = func(cur ssa.Value) {
		if cur == nil || seen[cur] {
			return
		}
		seen[cur] = true
		killFor(s, cur)
		switch x := cur.(type) {
		case *ssa.FieldAddr:
			walk(x.X)
		case *ssa.Field:
			walk(x.X)
		case *ssa.MakeInterface:
			walk(x.X)
		case *ssa.ChangeInterface:
			walk(x.X)
		case *ssa.ChangeType:
			walk(x.X)
		case *ssa.Phi:
			for _, e := range x.Edges {
				walk(e)
			}
		case *ssa.Call:
			if callee := x.Call.StaticCallee(); callee != nil && funcName(callee) == "sync.NewCond" && len(x.Call.Args) > 0 {
				walk(x.Call.Args[0])
			}
		case *ssa.UnOp:
			if x.Op == token.MUL {
				walk(x.X)
			}
		}
	}
	walk(v)
}

// killForRegion drops held guards reachable from arg via exact argValues paths and, when needed,
// via Steensgaard forward pointee regions scoped to aliases whose type can reach a mutex.
func (st *state) killForRegion(fn *ssa.Function, s lockset, arg ssa.Value) {
	killFor(s, arg)
	if fn == nil || len(s) == 0 || arg == nil {
		return
	}
	if !typeCanReachMutex(arg.Type()) {
		return
	}
	g := st.graphOf(fn)
	an := g.val(arg)
	if an == nil {
		return
	}
	fwd := map[*node]bool{}
	for _, c := range g.pointsTo(an) {
		fwd[c] = true
	}
	for k := range s {
		if kn := g.val(k.root); kn != nil && fwd[kn] {
			delete(s, k)
		}
	}
}

// typeCanReachMutex reports whether a value of type t can transitively reach a sync.Mutex,
// sync.RWMutex, sync.Locker, or an interface/any type that could box one.
func typeCanReachMutex(t types.Type) bool {
	seen := map[types.Type]bool{}
	var check func(cur types.Type) bool
	check = func(cur types.Type) bool {
		if cur == nil || seen[cur] {
			return false
		}
		seen[cur] = true
		if n, ok := cur.(*types.Named); ok {
			if obj := n.Obj(); obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == "sync" {
				switch obj.Name() {
				case "Mutex", "RWMutex", "Cond", "Locker":
					return true
				}
			}
		}
		switch u := cur.Underlying().(type) {
		case *types.Interface:
			return true
		case *types.Pointer:
			return check(u.Elem())
		case *types.Slice:
			return check(u.Elem())
		case *types.Array:
			return check(u.Elem())
		case *types.Map:
			return check(u.Key()) || check(u.Elem())
		case *types.Struct:
			for i := range u.NumFields() {
				if check(u.Field(i).Type()) {
					return true
				}
			}
		}
		return false
	}
	return check(t)
}

// argValues returns what an argument carries: v itself without interface conversions, or the values
// stored into a variadic/literal slice or append/phi container.
func argValues(v ssa.Value) []ssa.Value {
	var out []ssa.Value
	seen := map[ssa.Value]bool{}
	var walk func(cur ssa.Value)
	walk = func(cur ssa.Value) {
		if cur == nil || seen[cur] {
			return
		}
		seen[cur] = true
		switch x := cur.(type) {
		case *ssa.MakeInterface:
			walk(x.X)
			return
		case *ssa.ChangeInterface:
			walk(x.X)
			return
		case *ssa.ChangeType:
			walk(x.X)
			return
		case *ssa.Phi:
			for _, e := range x.Edges {
				walk(e)
			}
			return
		case *ssa.Call:
			if b, ok := x.Call.Value.(*ssa.Builtin); ok && b.Name() == "append" {
				out = append(out, cur)
				for _, a := range x.Call.Args {
					walk(a)
				}
				return
			}
		case *ssa.Slice:
			if a, ok := x.X.(*ssa.Alloc); ok && a.Referrers() != nil {
				foundElem := false
				for _, r := range *a.Referrers() {
					ia, ok := r.(*ssa.IndexAddr)
					if !ok || ia.Referrers() == nil {
						continue
					}
					for _, rr := range *ia.Referrers() {
						if st, ok := rr.(*ssa.Store); ok && st.Addr == ia {
							foundElem = true
							walk(st.Val)
						}
					}
				}
				if foundElem {
					if a.Comment != "varargs" {
						out = append(out, cur)
					}
					return
				}
			}
		}
		out = append(out, cur)
	}
	walk(v)
	return out
}

// checkGuardedFunc reports the SAFE009 findings of fn, one per line and guarded variable.
func (st *state) checkGuardedFunc(gs *guardState, fn *ssa.Function) {
	before := st.locksOf(gs, fn)
	type key struct {
		line int
		file string
		v    *types.Var
	}
	type finding struct {
		pos   token.Pos
		s     slot
		write bool
	}
	found := map[key]*finding{}
	var order []key
	note := func(ins ssa.Instruction, s slot, write bool) {
		pos := posOf(ins, ins)
		p := st.pass.Fset.Position(pos)
		k := key{p.Line, p.Filename, s.v}
		if f, ok := found[k]; ok {
			f.write = f.write || write
			return
		}
		found[k] = &finding{pos, s, write}
		order = append(order, k)
	}
	held := func(ins ssa.Instruction, s slot, need lockMode) bool {
		if !s.known {
			return false
		}
		return before[ins][s.muPath] >= need
	}
	holdsOwn := st.holdsPaths(fn, firstParam(fn))
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		if _, ok := before[ins]; !ok {
			return // unreachable
		}
		// Releasing a //gosree:holds mutex inside the helper breaks its contract.
		if ci, ok := ins.(ssa.CallInstruction); ok {
			cc := ci.Common()
			// Any function the call may run that unlocks it. One report for the call.
			unlocks := func(t lockTarget) (guardPath, bool) {
				if k, recv := lockTargetOp(t); k != 0 {
					if p, ok := pathOf(recv); ok && k == opUnlock && slices.Contains(holdsOwn, p) {
						return p, true
					}
					return guardPath{}, false
				}
				for _, rel := range gs.releases[t.fn] {
					var p guardPath
					var ok bool
					if rel.param >= 0 && rel.param < len(t.args) {
						p, ok = pathOf(t.args[rel.param])
						p.steps += rel.steps
					} else if rel.free >= 0 && t.mc != nil && rel.free < len(t.mc.Bindings) {
						p, ok = pathOf(t.mc.Bindings[rel.free])
						p.steps += rel.steps
					} else if rel.global != nil {
						p, ok = guardPath{root: rel.global, steps: rel.steps}, true
					}
					if !ok {
						continue
					}
					if !rel.prefix {
						if slices.Contains(holdsOwn, p) {
							return p, true
						}
						continue
					}
					for _, hp := range holdsOwn {
						if hp.root == p.root && hasStepPrefix(hp.steps, p.steps) {
							return hp, true
						}
					}
				}
				return guardPath{}, false
			}
			if len(holdsOwn) > 0 {
				for _, t := range lockCallTargets(cc) {
					if matched, hit := unlocks(t); hit {
						st.report(ci.Pos(), annot.CategoryMalformed, fmt.Sprintf(
							"%s is //gosree:holds %s but unlocks it here", fn.Name(), muName(st.holdsOf(fn), holdsOwn, matched)))
						break
					}
				}
			}
		}
		// Accesses via shared accessesOf classifier.
		for _, acc := range accessesOf(ins) {
			need := lockRead
			isWrite := acc.kind == accessWrite
			if isWrite {
				need = lockWrite
			}
			for _, s := range st.slotsOf(acc.addr) {
				if !st.guardExempt(gs, fn, ins, s) && !held(ins, s, need) {
					note(ins, s, isWrite)
				}
			}
			if acc.wholeObj {
				for _, s := range st.guardedFieldsOf(acc.addr) {
					if !st.guardExempt(gs, fn, ins, s) && !held(ins, s, lockRead) {
						note(ins, s, false)
					}
				}
			}
		}
		// Call-site guarded reads, writes, and struct reflection checks via FuncFact summaries.
		if ci, ok := ins.(ssa.CallInstruction); ok {
			_, isDefer := ins.(*ssa.Defer)
			_, isGo := ins.(*ssa.Go)
			cc := ci.Common()
			_, isBuiltin := cc.Value.(*ssa.Builtin)
			if !isDefer && !isBuiltin {
				if k, _ := lockOp(cc); k == 0 {
					checkArg := func(a ssa.Value, writes, reads, reflects bool) {
						if (writes || reads) && mayReferenceMemory(a.Type()) {
							need := lockRead
							if writes {
								need = lockWrite
							}
							for _, s := range st.slotsOf(a) {
								if !st.guardExempt(gs, fn, ins, s) && (isGo || !held(ins, s, need)) {
									note(ins, s, writes)
								}
							}
						}
						if reflects {
							for _, u := range argValues(a) {
								for _, s := range st.guardedFieldsOf(u) {
									if !st.guardExempt(gs, fn, ins, s) && (isGo || !held(ins, s, lockRead)) {
										note(ins, s, false)
									}
								}
								if mayReferenceMemory(u.Type()) {
									for _, s := range st.slotsOf(u) {
										if !st.guardExempt(gs, fn, ins, s) && (isGo || !held(ins, s, lockRead)) {
											note(ins, s, false)
										}
									}
								}
							}
						}
					}
					if !cc.IsInvoke() {
						if callee := cc.StaticCallee(); callee != nil && isAtomicPtrWriteCall(callee) {
							// A sync/atomic write to guarded memory is reported by checkAtomicDiscipline
							// (atomic.go), which names the atomic operation; reporting it here as well
							// would put a second, less precise SAFE009 at the same position.
						} else if callee != nil {
							sum := st.summary(callee)
							for i, a := range cc.Args {
								checkArg(a, sum.writes(i), sum.reads(i), sum.reflectsStruct(i))
							}
						} else if targets, all := st.calledFunctions(fn, cc.Value); all && len(targets) > 0 {
							for i, a := range cc.Args {
								var w, r, ref bool
								for _, t := range targets {
									sum := st.summary(t.fn)
									w = w || sum.writes(i)
									r = r || sum.reads(i)
									ref = ref || sum.reflectsStruct(i)
								}
								checkArg(a, w, r, ref)
							}
						} else {
							for _, a := range cc.Args {
								checkArg(a, true, true, false)
							}
						}
					} else {
						checkArg(cc.Value, true, true, false)
						for _, a := range cc.Args {
							checkArg(a, true, true, false)
						}
					}
				}
			}
		}
		// //gosree:holds helpers need their mutex held at the call.
		if ci, ok := ins.(ssa.CallInstruction); ok {
			cc := ci.Common()
			if cc.IsInvoke() {
				st.checkInterfaceHolds(gs, fn, ci, cc, before)
			} else if callee := cc.StaticCallee(); callee != nil && st.holdsOf(callee) != nil {
				var recv ssa.Value
				if len(cc.Args) > 0 {
					recv = cc.Args[0]
				}
				for i, p := range st.holdsPaths(callee, recv) {
					if !st.isHoldsPathHeld(gs, fn, ins, p, before) {
						mu := st.holdsOf(callee)[min(i, len(st.holdsOf(callee))-1)]
						st.report(ci.Pos(), GuardViolation, fmt.Sprintf(
							"%s requires %s to be held (//gosree:holds %s), but it is not held here",
							callee.Name(), mu.Name(), mu.Name()))
					}
				}
			}
		}
		st.checkLeaves(ins)
	})
	for _, k := range order {
		f := found[k]
		verb := "read"
		if f.write {
			verb = "written"
		}
		where := "the function"
		if fn.Parent() == nil {
			where = fn.Name()
		}
		st.report(f.pos, GuardViolation, fmt.Sprintf(
			"%s is guarded by %s but is %s here without holding it (lock %s, or mark %s //gosree:holds %s)",
			f.s.name(), f.s.mu.Name(), verb, f.s.mu.Name(), where, f.s.mu.Name()))
	}
	st.checkExitLockBalance(gs, fn, before)
}

// mayReferenceMemory reports whether a value of type t can point to or alias backing memory
// (pointers, slices, maps, interfaces, or structs/arrays containing them), as opposed to a
// copied scalar value (int, bool, string, etc.).
func mayReferenceMemory(t types.Type) bool {
	if t == nil {
		return false
	}
	seen := map[types.Type]bool{}
	var check func(cur types.Type) bool
	check = func(cur types.Type) bool {
		if cur == nil || seen[cur] {
			return false
		}
		seen[cur] = true
		switch u := cur.Underlying().(type) {
		case *types.Pointer, *types.Slice, *types.Map, *types.Interface, *types.Chan, *types.Signature:
			return true
		case *types.Array:
			return check(u.Elem())
		case *types.Struct:
			for i := range u.NumFields() {
				if check(u.Field(i).Type()) {
					return true
				}
			}
		}
		return false
	}
	return check(t)
}

// checkExitLockBalance compares post-defer locksets across all reachable ssa.Return instructions
// in fn and reports asymmetric early-return lock leaks (where one return path still holds a mutex
// acquired in fn while another return path releases it). Functions that return holding a mutex on
// every path (intentional lock-acquiring helpers) are accepted.
func (st *state) checkExitLockBalance(gs *guardState, fn *ssa.Function, before map[ssa.Instruction]lockset) {
	entry := st.entryLocks(gs, fn)
	var defers []*ssa.Defer
	var rets []*ssa.Return
	releasedInFn := map[guardPath]bool{}
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		switch x := ins.(type) {
		case *ssa.Defer:
			defers = append(defers, x)
		case *ssa.Return:
			if _, reach := before[x]; reach {
				rets = append(rets, x)
			}
		}
		if cur, reach := before[ins]; reach && len(cur) > 0 {
			if _, isDefer := ins.(*ssa.Defer); !isDefer {
				if _, isCall := ins.(ssa.CallInstruction); isCall {
					after := cur.clone()
					st.lockStep(gs, after, ins)
					for p := range cur {
						if _, still := after[p]; !still {
							releasedInFn[p] = true
						}
					}
				}
			}
		}
	})
	if len(rets) < 2 {
		return
	}
	post := make([]lockset, len(rets))
	anyHeld := map[guardPath]bool{}
	var allHeld lockset
	for i, ret := range rets {
		at := before[ret].clone()
		for j := len(defers) - 1; j >= 0; j-- {
			if ssautil.Dominates(defers[j], ret) {
				prev := at.clone()
				st.callStep(gs, at, defers[j], defers[j].Common(), false)
				for p := range prev {
					if _, still := at[p]; !still {
						releasedInFn[p] = true
					}
				}
			}
		}
		post[i] = at
		for p := range at {
			if _, inEntry := entry[p]; !inEntry {
				anyHeld[p] = true
			}
		}
		allHeld = meet(allHeld, at)
	}
	if len(anyHeld) == 0 {
		return
	}
	for i, ret := range rets {
		var leaked []guardPath
		for p := range post[i] {
			if _, inEntry := entry[p]; inEntry {
				continue
			}
			if _, onAll := allHeld[p]; onAll {
				continue
			}
			if !releasedInFn[p] {
				continue
			}
			leaked = append(leaked, p)
		}
		if len(leaked) == 0 {
			continue
		}
		slices.SortFunc(leaked, func(a, b guardPath) int {
			return cmp.Or(strings.Compare(guardPathLabel(a), guardPathLabel(b)), strings.Compare(a.steps, b.steps))
		})
		for _, p := range leaked {
			st.report(posOf(ret, ret), GuardViolation, fmt.Sprintf(
				"early return still holds %s while other return paths release it (unlock before returning or use defer)",
				guardPathLabel(p)))
		}
	}
}

func guardPathLabel(p guardPath) string {
	if p.root == nil {
		return "mutex"
	}
	name := p.root.Name()
	if g, ok := p.root.(*ssa.Global); ok {
		name = g.Name()
	}
	if p.steps == "" {
		return name
	}
	// Resolve field names along the path when possible for clear diagnostics.
	curType := p.root.Type()
	parts := []string{name}
	rest := p.steps
	for len(rest) > 0 {
		if rest[0] == '*' {
			if ptr, ok := curType.Underlying().(*types.Pointer); ok {
				curType = ptr.Elem()
			}
			rest = rest[1:]
			continue
		}
		if rest[0] == '.' {
			rest = rest[1:]
			end := 0
			for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
				end++
			}
			idx, err := strconv.Atoi(rest[:end])
			rest = rest[end:]
			if err == nil && curType != nil {
				var st *types.Struct
				if s, ok := derefStruct(curType); ok {
					st = s
				} else if s, ok := curType.Underlying().(*types.Struct); ok {
					st = s
				}
				if st != nil && idx >= 0 && idx < st.NumFields() {
					f := st.Field(idx)
					parts = append(parts, f.Name())
					curType = f.Type()
					continue
				}
			}
		}
		break
	}
	return strings.Join(parts, ".")
}

func firstParam(fn *ssa.Function) ssa.Value {
	if len(fn.Params) > 0 {
		return fn.Params[0]
	}
	return nil
}

func muName(mus []*types.Var, paths []guardPath, p guardPath) string {
	for i, q := range paths {
		if q == p && i < len(mus) {
			return mus[i].Name()
		}
	}
	return "its mutex"
}

// guardExempt reports accesses that need no lock: a guarded package variable during
// initialisation, a guarded local before anything can share it, and an object this function
// allocated that nothing else can see yet (a constructor filling it in before it is returned, stored
// or moved).
func (st *state) guardExempt(gs *guardState, fn *ssa.Function, ins ssa.Instruction, s slot) bool {
	if _, ok := s.base.root.(*ssa.Global); ok && !s.v.IsField() {
		return gs.initOnly[fn]
	}
	if lg, ok := st.localGuards[s.base.root]; ok && lg.v == s.v {
		// A guarded local needs no lock in its own function until a closure or pointer can share it.
		a, ok := s.base.root.(*ssa.Alloc)
		return ok && a.Parent() == fn && !sharedBefore(a, ins)
	}
	if !s.known {
		return false
	}
	root, ok := s.base.root.(*ssa.Alloc)
	if !ok || root.Parent() != fn {
		return false
	}
	// A store inside the object's own composite literal runs before anything can see the object.
	if root.Comment == "complit" {
		pos := ins.Pos()
		if store, ok := ins.(*ssa.Store); ok && !pos.IsValid() {
			pos = store.Addr.Pos()
		}
		if pos.IsValid() && st.inComplit(root, pos) {
			return true
		}
	}
	g := st.graphOf(fn)
	n := g.val(root)
	if n == nil {
		return false
	}
	cur := n
	for i := 0; i < len(s.base.steps); i++ {
		if s.base.steps[i] != '*' {
			continue
		}
		if cur.pointee == nil {
			return false
		}
		cur = cur.pointee.find()
		for _, e := range cur.events {
			if e.kind == evForeign {
				return false
			}
		}
	}
	for c := range g.region(cur) {
		for _, e := range c.events {
			switch e.kind {
			case evEscape, evTransfer, evReturn:
				if e.instr == nil || e.instr == ins || ssautil.ReachableAfter(e.instr)(ins) {
					return false
				}
			}
		}
	}
	return true
}

// checkLeaves reports non-shareable values read from guarded memory that leave the lock.
func (st *state) checkLeaves(ins ssa.Instruction) {
	leaves := func(v ssa.Value, how string) {
		if v == nil || st.cls.Shareable(v.Type()) {
			return
		}
		s, ok := st.slotOf(v)
		if !ok {
			return
		}
		st.report(posOf(ins, ins), GuardViolation, fmt.Sprintf(
			"%s is guarded by %s, but a value read from it leaves its lock here: %s",
			s.name(), s.mu.Name(), how))
	}
	switch x := ins.(type) {
	case *ssa.Return:
		for _, r := range x.Results {
			if u, ok := r.(*ssa.UnOp); ok && u.Op == token.MUL {
				if a, ok := u.X.(*ssa.Alloc); ok && !a.Heap && isResultSlot(a) {
					continue
				}
			}
			leaves(r, "returned")
		}
	case *ssa.Send:
		leaves(x.X, "sent on a channel")
	case *ssa.Store:
		src, ok := st.slotOf(x.Val)
		if !ok || st.cls.Shareable(x.Val.Type()) {
			return
		}
		if a, ok := x.Addr.(*ssa.Alloc); ok && !a.Heap {
			// With a defer, `return v` stores v into the result slot on that return's path and the
			// function returns a load of it: the store is the return. Any other local slot keeps the
			// value in this function.
			if isResultSlot(a) {
				leaves(x.Val, "returned")
			}
			return
		}
		if dst, ok := st.slotOf(x.Addr); ok && dst.known && src.known && dst.muPath == src.muPath {
			return // moved within memory the same mutex guards
		}
		leaves(x.Val, "stored outside the guarded object")
	case *ssa.Go:
		for _, a := range x.Call.Args {
			leaves(a, "passed to a goroutine")
		}
	case *ssa.Call:
		if sp, ok := spawnOf(x); ok && sp.via != "" {
			leaves(sp.fn, "passed to "+sp.via+", which runs it on another goroutine")
			for _, a := range sp.args {
				leaves(a, "passed to "+sp.via+", which runs it on another goroutine")
			}
		}
		callee := x.Call.StaticCallee()
		if callee == nil || x.Call.IsInvoke() {
			return
		}
		if _, ok := lockOps[funcName(callee)]; ok {
			return
		}
		if isAtomicPtrWriteCall(callee) {
			return
		}
		sum := st.summary(callee)
		for i, a := range x.Call.Args {
			if sum.leaks(i) {
				leaves(a, "passed to "+calleeName(callee)+", which may retain it")
			}
		}
	}
}

// isResultSlot reports whether a local slot only carries a function result: it is stored to, and
// every load of it is returned.
func isResultSlot(a *ssa.Alloc) bool {
	loads := 0
	for _, r := range *a.Referrers() {
		switch r := r.(type) {
		case *ssa.Store:
			if r.Addr != a {
				return false
			}
		case *ssa.UnOp:
			if r.Op != token.MUL {
				return false
			}
			for _, rr := range *r.Referrers() {
				switch rr.(type) {
				case *ssa.Return, *ssa.DebugRef:
				default:
					return false
				}
			}
			loads++
		case *ssa.DebugRef:
		default:
			return false
		}
	}
	return loads > 0
}

func funcName(fn *ssa.Function) string {
	if obj, ok := fn.Object().(*types.Func); ok {
		return obj.FullName()
	}
	return ""
}

// --- Verified //gosree:autosync with field-projected lock discipline ---

type asFieldRef struct {
	tn        *types.TypeName
	st        *types.Struct
	fieldIdx  int
	field     *types.Var
	base      ssa.Value
	basePath  guardPath
	baseKnown bool
}

type asAccess struct {
	pos     token.Pos
	held    map[int]lockMode // mutex field index -> held lockMode at access
	argType types.Type       // non-nil for call-writes gated on !cls.Shareable(argType)
}

type asLeak struct {
	pos     token.Pos
	valType types.Type
	how     string
}

type asAlias struct {
	pos     token.Pos
	valType types.Type
}

type asFieldInfo struct {
	reads       []asAccess
	writes      []asAccess
	leaks       []asLeak
	aliases     []asAlias
	hasAtomicOp bool
}

type asProblem struct {
	pos token.Pos
	msg string
}

// validateAutoSync verifies every type explicitly annotated //gosree:autosync using field-projected
// lock discipline and interior non-escape checks over the existing forward must-analysis locksets.
// It does nothing when the package has no //gosree:autosync directives.
func (st *state) validateAutoSync(fns []*ssa.Function) {
	st.autoSync = map[*types.TypeName]bool{}
	if len(st.ix.AutoSyncTypes) == 0 {
		return
	}

	candidates := make([]*types.TypeName, 0, len(st.ix.AutoSyncTypes))
	for tn := range st.ix.AutoSyncTypes {
		candidates = append(candidates, tn)
	}
	slices.SortFunc(candidates, func(a, b *types.TypeName) int {
		return cmp.Or(cmp.Compare(st.ix.AutoSyncTypes[a], st.ix.AutoSyncTypes[b]), strings.Compare(a.Name(), b.Name()))
	})

	problems := map[*types.TypeName]asProblem{}
	mutexFields := map[*types.TypeName][]int{}
	structOf := map[*types.TypeName]*types.Struct{}
	active := 0

	for _, tn := range candidates {
		if _, isNamed := tn.Type().(*types.Named); !isNamed {
			problems[tn] = asProblem{
				pos: st.ix.AutoSyncTypes[tn],
				msg: fmt.Sprintf("//gosree:autosync type %s is invalid: it must be a defined struct type", tn.Name()),
			}
			continue
		}
		s, ok := tn.Type().Underlying().(*types.Struct)
		if !ok {
			problems[tn] = asProblem{
				pos: st.ix.AutoSyncTypes[tn],
				msg: fmt.Sprintf("//gosree:autosync type %s is invalid: it must be a struct type", tn.Name()),
			}
			continue
		}
		var exportedErr string
		var mus []int
		for i := range s.NumFields() {
			f := s.Field(i)
			if annot.IsSyncMutex(f.Type()) {
				mus = append(mus, i)
				continue
			}
			if f.Exported() {
				exportedErr = fmt.Sprintf("//gosree:autosync type %s is invalid: field %s is exported, so other packages could access it without synchronization", tn.Name(), f.Name())
				break
			}
		}
		if exportedErr != "" {
			problems[tn] = asProblem{pos: st.ix.AutoSyncTypes[tn], msg: exportedErr}
			continue
		}
		st.autoSync[tn] = true
		mutexFields[tn] = mus
		structOf[tn] = s
		active++
	}

	if active > 0 {
		gs := st.ensureGuardSummaries(fns)
		for _, fn := range fns {
			if len(fn.Blocks) > 0 {
				st.locksOf(gs, fn)
			}
		}

		type fieldKey struct {
			tn  *types.TypeName
			idx int
		}
		fields := map[fieldKey]*asFieldInfo{}
		getField := func(tn *types.TypeName, idx int) *asFieldInfo {
			k := fieldKey{tn, idx}
			fi := fields[k]
			if fi == nil {
				fi = &asFieldInfo{}
				fields[k] = fi
			}
			return fi
		}
		wholeWrites := map[*types.TypeName]token.Pos{}
		wholeReads := map[*types.TypeName]token.Pos{}

		heldModes := func(ls lockset, ref asFieldRef) map[int]lockMode {
			mus := mutexFields[ref.tn]
			if !ref.baseKnown || len(mus) == 0 {
				return nil
			}
			var out map[int]lockMode
			for _, j := range mus {
				mp := guardPath{ref.basePath.root, ref.basePath.steps + "." + strconv.Itoa(j)}
				if m := ls[mp]; m != 0 {
					if out == nil {
						out = map[int]lockMode{}
					}
					out[j] = m
				}
			}
			return out
		}

		recordWholeValueLeak := func(val ssa.Value, pos token.Pos, how string) {
			if val == nil {
				return
			}
			if tn := autoSyncNamedIn(val.Type(), st.autoSync); tn != nil {
				if s := structOf[tn]; s != nil {
					for i := range s.NumFields() {
						f := s.Field(i)
						if annot.IsSyncMutex(f.Type()) {
							continue
						}
						fi := getField(tn, i)
						fi.leaks = append(fi.leaks, asLeak{pos: pos, valType: f.Type(), how: how})
					}
				}
			}
		}

		checkCallLike := func(fn *ssa.Function, ins ssa.Instruction, cc *ssa.CallCommon, ls lockset) {
			if sp, ok := spawnOf(ins); ok && sp.via != "" {
				if ref, ok := st.autoSyncFieldOf(sp.fn, st.autoSync); ok {
					fi := getField(ref.tn, ref.fieldIdx)
					fi.leaks = append(fi.leaks, asLeak{pos: posOf(ins, ins), valType: sp.fn.Type(), how: "passed to " + sp.via + ", which runs it on another goroutine"})
				}
			}
			if b, isBuiltin := cc.Value.(*ssa.Builtin); isBuiltin {
				switch b.Name() {
				case "len", "cap":
					for _, a := range cc.Args {
						if ref, ok := st.autoSyncFieldOf(a, st.autoSync); ok && !st.autoSyncBaseExempt(gs, fn, ins, ref.base) {
							fi := getField(ref.tn, ref.fieldIdx)
							fi.reads = append(fi.reads, asAccess{pos: posOf(ins, ins), held: heldModes(ls, ref)})
						}
					}
				case "delete", "clear":
					if len(cc.Args) > 0 {
						if ref, ok := st.autoSyncFieldOf(cc.Args[0], st.autoSync); ok && !st.autoSyncBaseExempt(gs, fn, ins, ref.base) {
							fi := getField(ref.tn, ref.fieldIdx)
							fi.writes = append(fi.writes, asAccess{pos: posOf(ins, ins), held: heldModes(ls, ref)})
						}
					}
				case "copy":
					if len(cc.Args) > 0 {
						if ref, ok := st.autoSyncFieldOf(cc.Args[0], st.autoSync); ok {
							fi := getField(ref.tn, ref.fieldIdx)
							if !st.autoSyncBaseExempt(gs, fn, ins, ref.base) {
								fi.writes = append(fi.writes, asAccess{pos: posOf(ins, ins), held: heldModes(ls, ref)})
							}
							if len(cc.Args) > 1 {
								if et := sliceElemType(cc.Args[0].Type()); et != nil {
									st.collectAutoSyncIncomingSliceElems(cc.Args[1], et, ins, ref, map[ssa.Value]bool{}, func(t types.Type) {
										fi.aliases = append(fi.aliases, asAlias{pos: posOf(ins, ins), valType: t})
									})
								}
							}
						}
					}
					if len(cc.Args) > 1 {
						if ref, ok := st.autoSyncFieldOf(cc.Args[1], st.autoSync); ok {
							fi := getField(ref.tn, ref.fieldIdx)
							if !st.autoSyncBaseExempt(gs, fn, ins, ref.base) {
								fi.reads = append(fi.reads, asAccess{pos: posOf(ins, ins), held: heldModes(ls, ref)})
							}
							if et := sliceElemType(cc.Args[1].Type()); et != nil {
								sameField := false
								if dst, ok := st.autoSyncFieldOf(cc.Args[0], st.autoSync); ok && sameAutoSyncField(dst, ref) {
									sameField = true
								}
								if !sameField {
									fi.leaks = append(fi.leaks, asLeak{pos: posOf(ins, ins), valType: et, how: "copied out of the autosync struct"})
								}
							}
						}
					}
				case "append":
					if len(cc.Args) > 0 {
						if ref, ok := st.autoSyncFieldOf(cc.Args[0], st.autoSync); ok {
							fi := getField(ref.tn, ref.fieldIdx)
							if !st.autoSyncBaseExempt(gs, fn, ins, ref.base) {
								fi.writes = append(fi.writes, asAccess{pos: posOf(ins, ins), held: heldModes(ls, ref)})
							}
							if len(cc.Args) > 1 {
								if et := sliceElemType(cc.Args[0].Type()); et != nil {
									st.collectAutoSyncIncomingSliceElems(cc.Args[1], et, ins, ref, map[ssa.Value]bool{}, func(t types.Type) {
										fi.aliases = append(fi.aliases, asAlias{pos: posOf(ins, ins), valType: t})
									})
								}
							}
						}
					}
					if len(cc.Args) > 1 {
						if ref, ok := st.autoSyncFieldOf(cc.Args[1], st.autoSync); ok {
							fi := getField(ref.tn, ref.fieldIdx)
							if !st.autoSyncBaseExempt(gs, fn, ins, ref.base) {
								fi.reads = append(fi.reads, asAccess{pos: posOf(ins, ins), held: heldModes(ls, ref)})
							}
							if et := sliceElemType(cc.Args[1].Type()); et != nil {
								sameField := false
								if dst, ok := st.autoSyncFieldOf(cc.Args[0], st.autoSync); ok && sameAutoSyncField(dst, ref) {
									sameField = true
								}
								if !sameField {
									fi.leaks = append(fi.leaks, asLeak{pos: posOf(ins, ins), valType: et, how: "appended out of the autosync struct"})
								}
							}
						}
					}
				case "panic":
					for _, a := range cc.Args {
						if ref, ok := st.autoSyncFieldOf(a, st.autoSync); ok {
							fi := getField(ref.tn, ref.fieldIdx)
							if !st.autoSyncBaseExempt(gs, fn, ins, ref.base) {
								fi.reads = append(fi.reads, asAccess{pos: posOf(ins, ins), held: heldModes(ls, ref), argType: a.Type()})
							}
							fi.leaks = append(fi.leaks, asLeak{pos: posOf(ins, ins), valType: a.Type(), how: "passed to panic"})
						}
					}
				case "min", "max", "complex", "real", "imag", "print", "println":
					for _, a := range cc.Args {
						if ref, ok := st.autoSyncFieldOf(a, st.autoSync); ok && !st.autoSyncBaseExempt(gs, fn, ins, ref.base) {
							fi := getField(ref.tn, ref.fieldIdx)
							fi.reads = append(fi.reads, asAccess{pos: posOf(ins, ins), held: heldModes(ls, ref), argType: a.Type()})
						}
					}
				}
				return
			}
			if cc.IsInvoke() {
				args := append([]ssa.Value{cc.Value}, cc.Args...)
				for _, a := range args {
					if ref, ok := st.autoSyncFieldOf(a, st.autoSync); ok && !st.autoSyncBaseExempt(gs, fn, ins, ref.base) {
						fi := getField(ref.tn, ref.fieldIdx)
						fi.reads = append(fi.reads, asAccess{pos: posOf(ins, ins), held: heldModes(ls, ref), argType: a.Type()})
						fi.writes = append(fi.writes, asAccess{pos: posOf(ins, ins), held: heldModes(ls, ref), argType: a.Type()})
						fi.leaks = append(fi.leaks, asLeak{pos: posOf(ins, ins), valType: a.Type(), how: "passed to interface method " + cc.Method.Name()})
					}
				}
				return
			}
			callee := cc.StaticCallee()
			if callee == nil {
				// Calling a func field invokes a potentially stateful closure: require exclusive lock.
				if ref, ok := st.autoSyncFieldOf(cc.Value, st.autoSync); ok && !st.autoSyncBaseExempt(gs, fn, ins, ref.base) {
					fi := getField(ref.tn, ref.fieldIdx)
					fi.writes = append(fi.writes, asAccess{pos: posOf(ins, ins), held: heldModes(ls, ref), argType: cc.Value.Type()})
				}
				for _, a := range cc.Args {
					if ref, ok := st.autoSyncFieldOf(a, st.autoSync); ok && !st.autoSyncBaseExempt(gs, fn, ins, ref.base) {
						fi := getField(ref.tn, ref.fieldIdx)
						fi.reads = append(fi.reads, asAccess{pos: posOf(ins, ins), held: heldModes(ls, ref), argType: a.Type()})
						fi.writes = append(fi.writes, asAccess{pos: posOf(ins, ins), held: heldModes(ls, ref), argType: a.Type()})
						fi.leaks = append(fi.leaks, asLeak{pos: posOf(ins, ins), valType: a.Type(), how: "passed to a dynamic function call"})
					}
				}
				return
			}
			if _, ok := lockOps[funcName(callee)]; ok {
				return
			}
			if isAtomicCall(callee) {
				for _, a := range cc.Args {
					if ref, ok := st.autoSyncFieldOf(a, st.autoSync); ok && !st.autoSyncBaseExempt(gs, fn, ins, ref.base) {
						fi := getField(ref.tn, ref.fieldIdx)
						fi.hasAtomicOp = true
					}
				}
				return
			}
			for i, a := range cc.Args {
				ref, ok := st.autoSyncFieldOf(a, st.autoSync)
				if !ok || st.autoSyncBaseExempt(gs, fn, ins, ref.base) {
					continue
				}
				var mayWrite, mayLeak bool
				if callee.Pkg != st.ssa.Pkg {
					sum := st.summary(callee)
					mayWrite = sum.writes(i)
					mayLeak = sum.leaks(i)
				} else {
					mayWrite, mayLeak = localParamEffects(callee, i)
				}
				fi := getField(ref.tn, ref.fieldIdx)
				// Any call receiving a non-shareable field-derived argument may read its backing memory.
				fi.reads = append(fi.reads, asAccess{pos: posOf(ins, ins), held: heldModes(ls, ref), argType: a.Type()})
				if mayWrite {
					fi.writes = append(fi.writes, asAccess{pos: posOf(ins, ins), held: heldModes(ls, ref), argType: a.Type()})
				}
				if mayLeak {
					fi.leaks = append(fi.leaks, asLeak{pos: posOf(ins, ins), valType: a.Type(), how: "passed to " + calleeName(callee) + ", which may retain it"})
				}
			}
		}

		for _, fn := range fns {
			if len(fn.Blocks) == 0 {
				continue
			}
			before := st.locksOf(gs, fn)
			ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
				ls, reached := before[ins]
				if !reached {
					return
				}

				// Whole-struct overwrite of *T outside construction (and incoming alias check during construction).
				if store, ok := ins.(*ssa.Store); ok {
					if pt := pointee(store.Addr.Type()); pt != nil {
						if tn := autoSyncNamedIn(pt, st.autoSync); tn != nil {
							if !st.autoSyncBaseExempt(gs, fn, ins, store.Addr) {
								if _, exists := wholeWrites[tn]; !exists {
									wholeWrites[tn] = posOf(ins, ins)
								}
							} else if _, isZero := store.Val.(*ssa.Const); !isZero {
								if s := structOf[tn]; s != nil {
									for i := range s.NumFields() {
										f := s.Field(i)
										if annot.IsSyncMutex(f.Type()) {
											continue
										}
										fi := getField(tn, i)
										fi.aliases = append(fi.aliases, asAlias{pos: posOf(ins, ins), valType: f.Type()})
									}
								}
							}
						}
					}
				}

				// Direct writes to fields via Store or MapUpdate (builtin writes are handled in checkCallLike).
				switch x := ins.(type) {
				case *ssa.Store:
					if ref, ok := st.autoSyncFieldOf(x.Addr, st.autoSync); ok {
						fi := getField(ref.tn, ref.fieldIdx)
						if !st.autoSyncBaseExempt(gs, fn, ins, ref.base) {
							fi.writes = append(fi.writes, asAccess{
								pos:  posOf(ins, ins),
								held: heldModes(ls, ref),
							})
						}
						st.collectAutoSyncIncomingAliases(x.Val, ins, ref, map[ssa.Value]bool{}, func(t types.Type) {
							fi.aliases = append(fi.aliases, asAlias{pos: posOf(ins, ins), valType: t})
						})
					}
				case *ssa.MapUpdate:
					if ref, ok := st.autoSyncFieldOf(x.Map, st.autoSync); ok {
						fi := getField(ref.tn, ref.fieldIdx)
						if !st.autoSyncBaseExempt(gs, fn, ins, ref.base) {
							fi.writes = append(fi.writes, asAccess{
								pos:  posOf(ins, ins),
								held: heldModes(ls, ref),
							})
						}
						st.collectAutoSyncIncomingAliases(x.Key, ins, ref, map[ssa.Value]bool{}, func(t types.Type) {
							fi.aliases = append(fi.aliases, asAlias{pos: posOf(ins, ins), valType: t})
						})
						st.collectAutoSyncIncomingAliases(x.Value, ins, ref, map[ssa.Value]bool{}, func(t types.Type) {
							fi.aliases = append(fi.aliases, asAlias{pos: posOf(ins, ins), valType: t})
						})
					}
				}

				// Direct reads of fields (dereference, whole-struct copy, struct field extraction, map lookup, range, next, slice-to-string convert, struct compare).
				switch x := ins.(type) {
				case *ssa.UnOp:
					if x.Op == token.MUL {
						if pt := pointee(x.X.Type()); pt != nil {
							if tn := autoSyncNamedIn(pt, st.autoSync); tn != nil {
								if !st.autoSyncBaseExempt(gs, fn, ins, x.X) {
									if len(mutexFields[tn]) > 0 {
										if _, exists := wholeReads[tn]; !exists {
											wholeReads[tn] = posOf(ins, ins)
										}
									}
									if s := structOf[tn]; s != nil {
										bp, known := pathOf(x.X)
										for i := range s.NumFields() {
											f := s.Field(i)
											if annot.IsSyncMutex(f.Type()) {
												continue
											}
											ref := asFieldRef{
												tn: tn, st: s, fieldIdx: i, field: f,
												base: x.X, basePath: bp, baseKnown: known,
											}
											fi := getField(tn, i)
											fi.reads = append(fi.reads, asAccess{
												pos:  posOf(ins, ins),
												held: heldModes(ls, ref),
											})
										}
									}
								}
							}
						}
						if ref, ok := st.autoSyncFieldOf(x.X, st.autoSync); ok {
							if !st.autoSyncBaseExempt(gs, fn, ins, ref.base) {
								fi := getField(ref.tn, ref.fieldIdx)
								fi.reads = append(fi.reads, asAccess{
									pos:  posOf(ins, ins),
									held: heldModes(ls, ref),
								})
							}
						}
					}
				case *ssa.Field:
					if tn := autoSyncNamedIn(x.X.Type(), st.autoSync); tn != nil {
						if s := structOf[tn]; s != nil && x.Field < s.NumFields() {
							bp, known := pathOf(x.X)
							ref := asFieldRef{
								tn: tn, st: s, fieldIdx: x.Field, field: s.Field(x.Field),
								base: x.X, basePath: bp, baseKnown: known,
							}
							if !st.autoSyncBaseExempt(gs, fn, ins, ref.base) {
								fi := getField(ref.tn, ref.fieldIdx)
								fi.reads = append(fi.reads, asAccess{
									pos:  posOf(ins, ins),
									held: heldModes(ls, ref),
								})
							}
						}
					}
				case *ssa.Lookup:
					if ref, ok := st.autoSyncFieldOf(x.X, st.autoSync); ok {
						if !st.autoSyncBaseExempt(gs, fn, ins, ref.base) {
							fi := getField(ref.tn, ref.fieldIdx)
							fi.reads = append(fi.reads, asAccess{
								pos:  posOf(ins, ins),
								held: heldModes(ls, ref),
							})
						}
					}
				case *ssa.Range:
					if ref, ok := st.autoSyncFieldOf(x.X, st.autoSync); ok {
						if !st.autoSyncBaseExempt(gs, fn, ins, ref.base) {
							fi := getField(ref.tn, ref.fieldIdx)
							fi.reads = append(fi.reads, asAccess{
								pos:  posOf(ins, ins),
								held: heldModes(ls, ref),
							})
						}
					}
				case *ssa.Next:
					if rng, ok := x.Iter.(*ssa.Range); ok {
						if ref, ok := st.autoSyncFieldOf(rng.X, st.autoSync); ok {
							if !st.autoSyncBaseExempt(gs, fn, ins, ref.base) {
								fi := getField(ref.tn, ref.fieldIdx)
								fi.reads = append(fi.reads, asAccess{
									pos:  posOf(ins, rng),
									held: heldModes(ls, ref),
								})
							}
						}
					}
				case *ssa.Convert:
					if _, isSlice := x.X.Type().Underlying().(*types.Slice); isSlice {
						if ref, ok := st.autoSyncFieldOf(x.X, st.autoSync); ok {
							if !st.autoSyncBaseExempt(gs, fn, ins, ref.base) {
								fi := getField(ref.tn, ref.fieldIdx)
								fi.reads = append(fi.reads, asAccess{
									pos:  posOf(ins, ins),
									held: heldModes(ls, ref),
								})
							}
						}
					}
				case *ssa.BinOp:
					if x.Op == token.EQL || x.Op == token.NEQ {
						for _, op := range []ssa.Value{x.X, x.Y} {
							if tn := autoSyncNamedIn(op.Type(), st.autoSync); tn != nil {
								if s := structOf[tn]; s != nil {
									bp, known := pathOf(op)
									for i := range s.NumFields() {
										f := s.Field(i)
										if annot.IsSyncMutex(f.Type()) {
											continue
										}
										ref := asFieldRef{
											tn: tn, st: s, fieldIdx: i, field: f,
											base: op, basePath: bp, baseKnown: known,
										}
										if !st.autoSyncBaseExempt(gs, fn, ins, ref.base) {
											fi := getField(tn, i)
											fi.reads = append(fi.reads, asAccess{
												pos:  posOf(ins, ins),
												held: heldModes(ls, ref),
											})
										}
									}
								}
							}
						}
					}
				}

				// Interior leaks and call/defer-site read/write/retain effects.
				switch x := ins.(type) {
				case *ssa.Return:
					for _, r := range x.Results {
						if ref, ok := st.autoSyncFieldOf(r, st.autoSync); ok {
							fi := getField(ref.tn, ref.fieldIdx)
							fi.leaks = append(fi.leaks, asLeak{pos: posOf(ins, ins), valType: r.Type(), how: "returned"})
						}
						recordWholeValueLeak(r, posOf(ins, ins), "returned as part of a struct copy")
					}
				case *ssa.Send:
					if ref, ok := st.autoSyncFieldOf(x.X, st.autoSync); ok {
						fi := getField(ref.tn, ref.fieldIdx)
						fi.leaks = append(fi.leaks, asLeak{pos: posOf(ins, ins), valType: x.X.Type(), how: "sent on a channel"})
					}
					recordWholeValueLeak(x.X, posOf(ins, ins), "sent on a channel as part of a struct copy")
				case *ssa.Store:
					if ref, ok := st.autoSyncFieldOf(x.Val, st.autoSync); ok {
						if a, ok := x.Addr.(*ssa.Alloc); ok && !a.Heap {
							if isResultSlot(a) {
								fi := getField(ref.tn, ref.fieldIdx)
								fi.leaks = append(fi.leaks, asLeak{pos: posOf(ins, ins), valType: x.Val.Type(), how: "returned"})
							}
						} else if dst, ok := st.autoSyncFieldOf(x.Addr, st.autoSync); ok && sameAutoSyncField(dst, ref) {
							// Stored back into the same field of the same struct instance.
						} else {
							fi := getField(ref.tn, ref.fieldIdx)
							fi.leaks = append(fi.leaks, asLeak{pos: posOf(ins, ins), valType: x.Val.Type(), how: "stored outside the autosync struct"})
						}
					}
					if a, ok := x.Addr.(*ssa.Alloc); ok && !a.Heap {
						if isResultSlot(a) {
							recordWholeValueLeak(x.Val, posOf(ins, ins), "returned as part of a struct copy")
						}
					} else {
						recordWholeValueLeak(x.Val, posOf(ins, ins), "stored outside the autosync struct as part of a struct copy")
					}
				case *ssa.MapUpdate:
					for _, mv := range []ssa.Value{x.Key, x.Value} {
						if ref, ok := st.autoSyncFieldOf(mv, st.autoSync); ok {
							if dst, ok := st.autoSyncFieldOf(x.Map, st.autoSync); ok && sameAutoSyncField(dst, ref) {
								// Stored within the same field of the same struct instance.
							} else {
								fi := getField(ref.tn, ref.fieldIdx)
								fi.leaks = append(fi.leaks, asLeak{pos: posOf(ins, ins), valType: mv.Type(), how: "stored in a map outside the autosync struct"})
							}
						}
						recordWholeValueLeak(mv, posOf(ins, ins), "stored in a map as part of a struct copy")
					}
				case *ssa.Go:
					if ref, ok := st.autoSyncFieldOf(x.Call.Value, st.autoSync); ok {
						fi := getField(ref.tn, ref.fieldIdx)
						fi.leaks = append(fi.leaks, asLeak{pos: posOf(ins, ins), valType: x.Call.Value.Type(), how: "started in a goroutine"})
					}
					for _, a := range x.Call.Args {
						if ref, ok := st.autoSyncFieldOf(a, st.autoSync); ok {
							fi := getField(ref.tn, ref.fieldIdx)
							fi.leaks = append(fi.leaks, asLeak{pos: posOf(ins, ins), valType: a.Type(), how: "passed to a goroutine"})
						}
						recordWholeValueLeak(a, posOf(ins, ins), "passed to a goroutine as part of a struct copy")
					}
				case *ssa.MakeClosure:
					if !isClosureCalledInPlace(x) {
						for _, b := range x.Bindings {
							if ref, ok := st.autoSyncFieldOf(b, st.autoSync); ok {
								fi := getField(ref.tn, ref.fieldIdx)
								fi.leaks = append(fi.leaks, asLeak{pos: posOf(ins, ins), valType: b.Type(), how: "captured by a closure"})
							}
						}
					}
				case *ssa.Call:
					checkCallLike(fn, ins, x.Common(), ls)
				case *ssa.Defer:
					dls := st.deferLockset(gs, fn, x, before)
					checkCallLike(fn, ins, x.Common(), dls)
				}
			})
		}

		// Fixpoint evaluation: a candidate that fails is no longer shareable, which may invalidate
		// another candidate that returns a pointer to it or stores it.
		for changed := true; changed; {
			changed = false
			cls := st.newClassifier()
			for _, tn := range candidates {
				if !st.autoSync[tn] {
					continue
				}
				if pos, ok := wholeWrites[tn]; ok {
					st.autoSync[tn] = false
					problems[tn] = asProblem{
						pos: pos,
						msg: fmt.Sprintf("//gosree:autosync type %s is overwritten as a whole value outside construction", tn.Name()),
					}
					changed = true
					continue
				}
				if pos, ok := wholeReads[tn]; ok {
					st.autoSync[tn] = false
					problems[tn] = asProblem{
						pos: pos,
						msg: fmt.Sprintf("//gosree:autosync type %s is copied as a whole value outside construction", tn.Name()),
					}
					changed = true
					continue
				}
				s := structOf[tn]
				mus := mutexFields[tn]
				var fail *asProblem
				for i := range s.NumFields() {
					fi := fields[fieldKey{tn, i}]
					if fi == nil {
						continue
					}
					f := s.Field(i)
					// 1. Check incoming external aliases.
					for _, al := range fi.aliases {
						if !cls.Shareable(al.valType) {
							fail = &asProblem{
								pos: al.pos,
								msg: fmt.Sprintf("//gosree:autosync type %s stores potentially externally aliased non-shareable value into field %s", tn.Name(), f.Name()),
							}
							break
						}
					}
					if fail != nil {
						break
					}
					// 2. Check interior leaks.
					for _, lk := range fi.leaks {
						if !cls.Shareable(lk.valType) {
							fail = &asProblem{
								pos: lk.pos,
								msg: fmt.Sprintf("//gosree:autosync type %s leaks non-shareable interior value from field %s (%s)", tn.Name(), f.Name(), lk.how),
							}
							break
						}
					}
					if fail != nil {
						break
					}
					// 3. Filter effective reads and writes (ignoring call-args on shareable types).
					var effWrites []asAccess
					for _, w := range fi.writes {
						if w.argType != nil && cls.Shareable(w.argType) {
							continue
						}
						effWrites = append(effWrites, w)
					}
					var effReads []asAccess
					for _, r := range fi.reads {
						if r.argType != nil && cls.Shareable(r.argType) {
							continue
						}
						effReads = append(effReads, r)
					}
					// 4. Check mixing atomic and plain accesses on the same field.
					if fi.hasAtomicOp && (len(effWrites) > 0 || len(effReads) > 0) {
						pos := st.ix.AutoSyncTypes[tn]
						if len(effWrites) > 0 {
							pos = effWrites[0].pos
						} else {
							pos = effReads[0].pos
						}
						fail = &asProblem{
							pos: pos,
							msg: fmt.Sprintf("//gosree:autosync type %s mixes atomic and non-atomic accesses on field %s", tn.Name(), f.Name()),
						}
						break
					}
					if len(effWrites) == 0 {
						// Immutable after construction: reads require no mutex.
						continue
					}
					// 5. Mutable field: there must exist a single struct-owned mutex guarding every
					// write (lockWrite) and every read (>= lockRead).
					guardedBySome := false
					for _, muIdx := range mus {
						okMu := true
						for _, w := range effWrites {
							if w.held[muIdx] < lockWrite {
								okMu = false
								break
							}
						}
						if !okMu {
							continue
						}
						for _, r := range effReads {
							if r.held[muIdx] < lockRead {
								okMu = false
								break
							}
						}
						if okMu {
							guardedBySome = true
							break
						}
					}
					if !guardedBySome {
						if len(mus) == 0 {
							fail = &asProblem{
								pos: effWrites[0].pos,
								msg: fmt.Sprintf("//gosree:autosync type %s writes mutable field %s with no struct-owned mutex", tn.Name(), f.Name()),
							}
						} else {
							// Pick the first access not covered by the first mutex for a clear diagnostic position.
							badPos := effWrites[0].pos
							verb := "written"
							foundBad := false
							for _, w := range effWrites {
								if w.held[mus[0]] < lockWrite {
									badPos = w.pos
									verb = "written"
									foundBad = true
									break
								}
							}
							if !foundBad {
								for _, r := range effReads {
									if r.held[mus[0]] < lockRead {
										badPos = r.pos
										verb = "read"
										break
									}
								}
							}
							fail = &asProblem{
								pos: badPos,
								msg: fmt.Sprintf("//gosree:autosync type %s has mutable field %s %s without consistently holding a struct-owned mutex", tn.Name(), f.Name(), verb),
							}
						}
						break
					}
				}
				if fail != nil {
					st.autoSync[tn] = false
					problems[tn] = *fail
					changed = true
				}
			}
		}
	}

	for _, tn := range candidates {
		if prob, ok := problems[tn]; ok {
			st.report(prob.pos, GuardViolation, prob.msg)
		}
	}
}

func sameAutoSyncField(a, b asFieldRef) bool {
	return a.tn == b.tn && a.fieldIdx == b.fieldIdx && a.baseKnown && b.baseKnown && a.basePath == b.basePath
}

func sliceElemType(t types.Type) types.Type {
	if sl, ok := t.Underlying().(*types.Slice); ok {
		return sl.Elem()
	}
	return nil
}

// deferLockset returns the lockset guaranteed to be held when deferred call d executes at function
// return, accounting for LIFO unlocks by later defers.
func (st *state) deferLockset(gs *guardState, fn *ssa.Function, d *ssa.Defer, before map[ssa.Instruction]lockset) lockset {
	var defers []*ssa.Defer
	var rets []*ssa.Return
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		switch x := ins.(type) {
		case *ssa.Defer:
			defers = append(defers, x)
		case *ssa.Return:
			if _, reach := before[x]; reach {
				rets = append(rets, x)
			}
		}
	})
	if len(rets) == 0 {
		return nil
	}
	var res lockset
	hasRes := false
	for _, ret := range rets {
		if !ssautil.ReachableAfter(d)(ret) {
			continue
		}
		at := before[ret].clone()
		for _, d2 := range defers {
			if d2 == d {
				continue
			}
			if ssautil.ReachableAfter(d)(d2) {
				sim := at.clone()
				st.callStep(gs, sim, d2, d2.Common(), false)
				for p := range at {
					if sim[p] < at[p] {
						if sim[p] == 0 {
							delete(at, p)
						} else {
							at[p] = sim[p]
						}
					}
				}
			}
		}
		if !hasRes {
			res = at
			hasRes = true
		} else {
			res = meet(res, at)
		}
	}
	return res
}

// collectAutoSyncIncomingAliases checks whether val is exclusively owned when stored into dstRef at
// instruction ins (so no external caller can hold a racing alias). Any potentially externally
// aliased value type is reported to onAlias, where the fixpoint loop filters out shareable types.
func (st *state) collectAutoSyncIncomingAliases(val ssa.Value, ins ssa.Instruction, dstRef asFieldRef, seen map[ssa.Value]bool, onAlias func(types.Type)) {
	if val == nil || seen[val] {
		return
	}
	seen[val] = true
	switch val.(type) {
	case *ssa.Const, *ssa.Function:
		return
	}
	if srcRef, ok := st.autoSyncFieldOf(val, st.autoSync); ok {
		if sameAutoSyncField(srcRef, dstRef) {
			return
		}
		onAlias(val.Type())
		return
	}
	switch x := val.(type) {
	case *ssa.MakeMap, *ssa.MakeSlice, *ssa.Alloc:
		if !st.autoSyncFreshOwned(x, ins, nil, dstRef, seen, onAlias) {
			onAlias(val.Type())
		}
	case *ssa.Slice:
		if !autoSyncOnlyUsedBy(x, ins) {
			onAlias(val.Type())
			return
		}
		switch base := x.X.(type) {
		case *ssa.Alloc, *ssa.MakeSlice:
			if !st.autoSyncFreshOwned(base, ins, x, dstRef, seen, onAlias) {
				onAlias(val.Type())
			}
		default:
			if srcRef, ok := st.autoSyncFieldOf(x.X, st.autoSync); ok && sameAutoSyncField(srcRef, dstRef) {
				return
			}
			onAlias(val.Type())
		}
	case *ssa.Call:
		if b, ok := x.Call.Value.(*ssa.Builtin); ok && b.Name() == "append" && len(x.Call.Args) >= 2 && autoSyncOnlyUsedBy(x, ins) {
			st.collectAutoSyncIncomingAliases(x.Call.Args[0], x, dstRef, seen, onAlias)
			if et := sliceElemType(x.Type()); et != nil {
				st.collectAutoSyncIncomingSliceElems(x.Call.Args[1], et, x, dstRef, seen, onAlias)
			}
			return
		}
		onAlias(val.Type())
	case *ssa.MakeClosure:
		if !autoSyncOnlyUsedBy(x, ins) {
			onAlias(val.Type())
			return
		}
		for _, b := range x.Bindings {
			if a, ok := b.(*ssa.Alloc); ok && a.Parent() == x.Parent() {
				if !st.autoSyncFreshOwned(a, ins, x, dstRef, seen, onAlias) {
					onAlias(val.Type())
					return
				}
			} else {
				st.collectAutoSyncIncomingAliases(b, ins, dstRef, seen, onAlias)
			}
		}
	case *ssa.UnOp:
		if x.Op == token.MUL {
			if a, ok := x.X.(*ssa.Alloc); ok && !a.Heap && a.Referrers() != nil {
				for _, r := range *a.Referrers() {
					if _, dbg := r.(*ssa.DebugRef); dbg {
						continue
					}
					if r == x || r == ins {
						continue
					}
					if store, ok := r.(*ssa.Store); ok && store.Addr == a && !ssautil.ReachableAfter(ins)(store) {
						st.collectAutoSyncIncomingAliases(store.Val, store, dstRef, seen, onAlias)
						continue
					}
					onAlias(val.Type())
					return
				}
				return
			}
		}
		onAlias(val.Type())
	case *ssa.ChangeType:
		if !autoSyncOnlyUsedBy(x, ins) {
			onAlias(val.Type())
			return
		}
		st.collectAutoSyncIncomingAliases(x.X, ins, dstRef, seen, onAlias)
	case *ssa.Convert:
		// Converting a string to []byte or []rune allocates a fresh slice copy.
		if basic, ok := x.X.Type().Underlying().(*types.Basic); ok && basic.Info()&types.IsString != 0 && autoSyncOnlyUsedBy(x, ins) {
			return
		}
		onAlias(val.Type())
	default:
		onAlias(val.Type())
	}
}

// collectAutoSyncIncomingSliceElems checks the elements of a slice value src being copied or
// appended into a slice field of dstRef.
func (st *state) collectAutoSyncIncomingSliceElems(src ssa.Value, elemType types.Type, ins ssa.Instruction, dstRef asFieldRef, seen map[ssa.Value]bool, onAlias func(types.Type)) {
	if src == nil {
		return
	}
	if _, isConst := src.(*ssa.Const); isConst {
		return
	}
	if sl, ok := src.(*ssa.Slice); ok {
		if a, ok := sl.X.(*ssa.Alloc); ok && autoSyncOnlyUsedBy(sl, ins) {
			if st.autoSyncFreshOwned(a, ins, sl, dstRef, seen, onAlias) {
				return
			}
		}
	}
	onAlias(elemType)
}

func autoSyncOnlyUsedBy(v ssa.Value, target ssa.Instruction) bool {
	refs := v.Referrers()
	if refs == nil {
		return true
	}
	for _, r := range *refs {
		if _, dbg := r.(*ssa.DebugRef); dbg {
			continue
		}
		if r != target {
			return false
		}
	}
	return true
}

// autoSyncFreshOwned reports whether a freshly allocated container (MakeMap, MakeSlice, Alloc) is
// exclusively owned by target (optionally through wrapper instruction wrap), with no escaping
// aliases and no uses reachable after target. Any values stored into the container before target
// are checked recursively for external aliasing.
func (st *state) autoSyncFreshOwned(root ssa.Value, target ssa.Instruction, wrap ssa.Instruction, dstRef asFieldRef, seen map[ssa.Value]bool, onAlias func(types.Type)) bool {
	visited := map[ssa.Value]bool{}
	var walk func(cur ssa.Value) bool
	walk = func(cur ssa.Value) bool {
		if cur == nil || visited[cur] {
			return true
		}
		visited[cur] = true
		refs := cur.Referrers()
		if refs == nil {
			return true
		}
		for _, r := range *refs {
			if _, dbg := r.(*ssa.DebugRef); dbg {
				continue
			}
			if r == target || r == wrap {
				continue
			}
			switch x := r.(type) {
			case *ssa.FieldAddr:
				if !walk(x) {
					return false
				}
			case *ssa.IndexAddr:
				if !walk(x) {
					return false
				}
			case *ssa.Store:
				if x.Val == cur {
					return false
				}
				if x.Addr == cur {
					if ssautil.ReachableAfter(target)(x) {
						return false
					}
					st.collectAutoSyncIncomingAliases(x.Val, x, dstRef, seen, onAlias)
				}
			case *ssa.MapUpdate:
				if x.Map != cur {
					return false
				}
				if ssautil.ReachableAfter(target)(x) {
					return false
				}
				st.collectAutoSyncIncomingAliases(x.Key, x, dstRef, seen, onAlias)
				st.collectAutoSyncIncomingAliases(x.Value, x, dstRef, seen, onAlias)
			case *ssa.UnOp:
				if ssautil.ReachableAfter(target)(x) {
					return false
				}
			case *ssa.Lookup, *ssa.Range, *ssa.Index, *ssa.Field:
				if ssautil.ReachableAfter(target)(r) {
					return false
				}
			case *ssa.Call:
				b, isBuiltin := x.Call.Value.(*ssa.Builtin)
				if !isBuiltin {
					return false
				}
				switch b.Name() {
				case "len", "cap", "delete", "clear":
					if ssautil.ReachableAfter(target)(x) {
						return false
					}
				default:
					return false
				}
			default:
				return false
			}
		}
		return true
	}
	return walk(root)
}

func autoSyncNamedIn(t types.Type, set map[*types.TypeName]bool) *types.TypeName {
	n, ok := types.Unalias(t).(*types.Named)
	if !ok {
		return nil
	}
	tn := n.Origin().Obj()
	if set[tn] {
		return tn
	}
	return nil
}

func (st *state) autoSyncFieldOf(v ssa.Value, set map[*types.TypeName]bool) (asFieldRef, bool) {
	return st.autoSyncFieldOfSeen(v, set, nil)
}

func (st *state) autoSyncFieldOfSeen(v ssa.Value, set map[*types.TypeName]bool, seen map[ssa.Value]bool) (asFieldRef, bool) {
	for v != nil {
		if seen != nil {
			if seen[v] {
				return asFieldRef{}, false
			}
			seen[v] = true
		}
		switch x := v.(type) {
		case *ssa.FieldAddr:
			if pt := pointee(x.X.Type()); pt != nil {
				if tn := autoSyncNamedIn(pt, set); tn != nil {
					if s, ok := pt.Underlying().(*types.Struct); ok && x.Field < s.NumFields() {
						bp, known := pathOf(x.X)
						return asFieldRef{
							tn: tn, st: s, fieldIdx: x.Field, field: s.Field(x.Field),
							base: x.X, basePath: bp, baseKnown: known,
						}, true
					}
				}
			}
			v = x.X
		case *ssa.Field:
			if tn := autoSyncNamedIn(x.X.Type(), set); tn != nil {
				if s, ok := x.X.Type().Underlying().(*types.Struct); ok && x.Field < s.NumFields() {
					bp, known := pathOf(x.X)
					return asFieldRef{
						tn: tn, st: s, fieldIdx: x.Field, field: s.Field(x.Field),
						base: x.X, basePath: bp, baseKnown: known,
					}, true
				}
			}
			v = x.X
		case *ssa.IndexAddr:
			v = x.X
		case *ssa.Index:
			v = x.X
		case *ssa.Lookup:
			v = x.X
		case *ssa.Extract:
			v = x.Tuple
		case *ssa.Slice:
			v = x.X
		case *ssa.SliceToArrayPointer:
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		case *ssa.MakeInterface:
			v = x.X
		case *ssa.ChangeInterface:
			v = x.X
		case *ssa.TypeAssert:
			v = x.X
		case *ssa.Phi:
			if seen == nil {
				seen = map[ssa.Value]bool{v: true}
			}
			for _, e := range x.Edges {
				if ref, ok := st.autoSyncFieldOfSeen(e, set, seen); ok {
					return ref, true
				}
			}
			return asFieldRef{}, false
		case *ssa.UnOp:
			if x.Op != token.MUL {
				return asFieldRef{}, false
			}
			if a, ok := x.X.(*ssa.Alloc); ok && !a.Heap && a.Referrers() != nil {
				if seen == nil {
					seen = map[ssa.Value]bool{v: true}
				}
				for _, r := range *a.Referrers() {
					if store, ok := r.(*ssa.Store); ok && store.Addr == a {
						if ref, ok := st.autoSyncFieldOfSeen(store.Val, set, seen); ok {
							return ref, true
						}
					}
				}
				return asFieldRef{}, false
			}
			v = x.X
		case *ssa.Call:
			if b, ok := x.Call.Value.(*ssa.Builtin); ok && b.Name() == "append" && len(x.Call.Args) > 0 {
				v = x.Call.Args[0]
				continue
			}
			return asFieldRef{}, false
		default:
			return asFieldRef{}, false
		}
	}
	return asFieldRef{}, false
}

// isAutoSyncAccess reports whether v is derived from a field of a verified //gosree:autosync struct.
func (st *state) isAutoSyncAccess(v ssa.Value) bool {
	if len(st.autoSync) == 0 {
		return false
	}
	_, ok := st.autoSyncFieldOf(v, st.autoSync)
	return ok
}

func (st *state) autoSyncBaseExempt(gs *guardState, fn *ssa.Function, ins ssa.Instruction, base ssa.Value) bool {
	if a, ok := base.(*ssa.Alloc); ok && a.Parent() == fn {
		if a.Comment == "complit" {
			pos := ins.Pos()
			if store, ok := ins.(*ssa.Store); ok && !pos.IsValid() {
				pos = store.Addr.Pos()
			}
			if pos.IsValid() && st.inComplit(a, pos) {
				return true
			}
		}
		return allocNotPublishedBefore(a, ins)
	}
	if _, ok := base.(*ssa.Global); ok && gs.initOnly[fn] {
		return !hasSpawnBefore(fn, ins)
	}
	return false
}

func (st *state) isHoldsPathHeld(gs *guardState, fn *ssa.Function, ins ssa.Instruction, p guardPath, before map[ssa.Instruction]lockset) bool {
	switch ins.(type) {
	case *ssa.Call:
		return p.root != nil && before[ins][p] >= lockWrite
	case *ssa.Go:
		return false
	case *ssa.Defer:
		if p.root == nil {
			return false
		}
		isHeld := true
		hasRet := false
		seenThisDefer := false
		simSet := lockset{p: lockWrite}
		for _, b := range fn.Blocks {
			for _, bi := range b.Instrs {
				if bi == ins {
					seenThisDefer = true
					continue
				}
				if seenThisDefer {
					if d2, ok := bi.(*ssa.Defer); ok {
						st.callStep(gs, simSet, d2, d2.Common(), false)
						if simSet[p] < lockWrite {
							isHeld = false
						}
					}
				}
				if _, isRet := bi.(*ssa.Return); isRet {
					if _, reach := before[bi]; reach {
						hasRet = true
						if before[bi][p] < lockWrite {
							isHeld = false
						}
					}
				}
			}
		}
		return hasRet && isHeld
	}
	return false
}

func allocNotPublishedBefore(a *ssa.Alloc, ins ssa.Instruction) bool {
	refs := a.Referrers()
	if refs == nil {
		return true
	}
	for _, r := range *refs {
		var pub ssa.Instruction
		switch x := r.(type) {
		case *ssa.Return:
			pub = x
		case *ssa.Send:
			pub = x
		case *ssa.Go:
			pub = x
		case *ssa.MakeClosure:
			if !isClosureCalledInPlace(x) {
				pub = x
			}
		case *ssa.Store:
			if x.Val == a {
				pub = x
			}
		case *ssa.MapUpdate:
			pub = x
		case *ssa.Defer:
			pub = x
		case *ssa.Phi:
			pub = x
		case *ssa.Call:
			if _, isBuiltin := x.Call.Value.(*ssa.Builtin); !isBuiltin {
				callee := x.Call.StaticCallee()
				if callee == nil || (lockOps[funcName(callee)] == 0 && !isAtomicCall(callee)) {
					pub = x
				}
			}
		case *ssa.MakeInterface, *ssa.ChangeInterface, *ssa.ChangeType:
			pub = r
		}
		if pub != nil && (pub == ins || ssautil.ReachableAfter(pub)(ins)) {
			return false
		}
	}
	return true
}

func hasSpawnBefore(fn *ssa.Function, ins ssa.Instruction) bool {
	found := false
	ssautil.ForEachInstr(fn, func(cur ssa.Instruction) {
		if found {
			return
		}
		if _, isGo := cur.(*ssa.Go); isGo {
			if cur == ins || ssautil.ReachableAfter(cur)(ins) {
				found = true
			}
			return
		}
		if _, ok := spawnOf(cur); ok {
			if cur == ins || ssautil.ReachableAfter(cur)(ins) {
				found = true
			}
		}
	})
	return found
}

func isClosureCalledInPlace(mc *ssa.MakeClosure) bool {
	refs := mc.Referrers()
	if refs == nil {
		return false
	}
	calls := 0
	for _, r := range *refs {
		if _, dbg := r.(*ssa.DebugRef); dbg {
			continue
		}
		c, ok := r.(*ssa.Call)
		if !ok || c.Call.Value != mc || usedAsArg(c, mc, -1) {
			return false
		}
		calls++
	}
	return calls > 0
}

func isAtomicCall(callee *ssa.Function) bool {
	if callee == nil {
		return false
	}
	if o := callee.Origin(); o != nil {
		callee = o
	}
	return callee.Pkg != nil && callee.Pkg.Pkg != nil && callee.Pkg.Pkg.Path() == atomicPkg
}

func isBasicScalar(t types.Type) bool {
	if t == nil {
		return false
	}
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Kind() != types.UnsafePointer
}

// localParamEffects conservatively reports whether a same-package function may write or retain
// parameter paramIdx without requiring full inter-procedural summaries.
func localParamEffects(callee *ssa.Function, paramIdx int) (mayWrite, mayLeak bool) {
	if callee == nil || len(callee.Blocks) == 0 || paramIdx < 0 || paramIdx >= len(callee.Params) {
		return true, true
	}
	p := callee.Params[paramIdx]
	seen := map[ssa.Value]bool{}
	var walk func(v ssa.Value)
	walk = func(v ssa.Value) {
		if v == nil || seen[v] || isBasicScalar(v.Type()) || v.Referrers() == nil {
			return
		}
		seen[v] = true
		for _, r := range *v.Referrers() {
			if w, ok := writeOf(r); ok && w.addr == v {
				mayWrite = true
			}
			switch x := r.(type) {
			case *ssa.DebugRef, *ssa.BinOp:
			case *ssa.Lookup:
				walk(x)
			case *ssa.Range:
				walk(x)
			case *ssa.Next:
				walk(x)
			case *ssa.UnOp:
				if x.Op == token.MUL {
					walk(x)
				}
			case *ssa.FieldAddr:
				walk(x)
			case *ssa.IndexAddr:
				walk(x)
			case *ssa.Field:
				walk(x)
			case *ssa.Index:
				walk(x)
			case *ssa.Slice:
				walk(x)
			case *ssa.Extract:
				walk(x)
			case *ssa.ChangeType:
				walk(x)
			case *ssa.Convert:
				walk(x)
			case *ssa.Store:
				if x.Addr == v {
					mayWrite = true
				}
				if x.Val == v {
					if a, ok := x.Addr.(*ssa.Alloc); ok && !a.Heap && !isResultSlot(a) {
						walk(a)
					} else {
						mayLeak = true
					}
				}
			case *ssa.Return, *ssa.Send, *ssa.Go, *ssa.MakeClosure, *ssa.MakeInterface, *ssa.ChangeInterface:
				mayLeak = true
			case *ssa.Call:
				if b, ok := x.Call.Value.(*ssa.Builtin); ok {
					switch b.Name() {
					case "len", "cap":
					case "delete", "clear", "copy":
						mayWrite = true
					case "append":
						mayWrite = true
						walk(x)
					default:
						mayWrite = true
						mayLeak = true
					}
				} else {
					mayWrite = true
					mayLeak = true
				}
			default:
				mayWrite = true
				mayLeak = true
			}
		}
	}
	walk(p)
	return mayWrite, mayLeak
}

// autoSyncHintForValue returns a concise adoption hint when v (or a binding captured by closure v)
// is an unannotated named struct with an embedded sync.Mutex or sync.RWMutex.
func (st *state) autoSyncHintForValue(v ssa.Value) string {
	if v == nil {
		return ""
	}
	if h := st.autoSyncHint(v.Type()); h != "" {
		return h
	}
	if mc, ok := v.(*ssa.MakeClosure); ok {
		for _, b := range mc.Bindings {
			if b == nil {
				continue
			}
			if h := st.autoSyncHint(b.Type()); h != "" {
				return h
			}
		}
	}
	return ""
}

// autoSyncHint returns a concise adoption hint when t is (or points to) an unannotated named struct
// with an embedded sync.Mutex or sync.RWMutex.
func (st *state) autoSyncHint(t types.Type) string {
	if t == nil {
		return ""
	}
	t = types.Unalias(t)
	for {
		p, ok := t.(*types.Pointer)
		if !ok {
			break
		}
		t = types.Unalias(p.Elem())
	}
	n, ok := t.(*types.Named)
	if !ok {
		return ""
	}
	tn := n.Origin().Obj()
	if tn.Pkg() == st.pass.Pkg {
		if _, annotated := st.ix.AutoSyncTypes[tn]; annotated {
			return ""
		}
		if st.imm[tn] {
			return ""
		}
	} else if st.isAutoSyncNamed(n) || st.isImmNamed(n) {
		return ""
	}
	s, ok := n.Underlying().(*types.Struct)
	if !ok {
		return ""
	}
	for i := range s.NumFields() {
		f := s.Field(i)
		if f.Embedded() && annot.IsSyncMutex(f.Type()) {
			return fmt.Sprintf(" (consider annotating %s with //gosree:autosync)", tn.Name())
		}
	}
	return ""
}

// checkInterfaceHolds enforces //gosree:holds preconditions at an interface invoke, using bounded
// receiver tracing when concrete receivers are known and InterfaceFact when the receiver is opaque.
func (st *state) checkInterfaceHolds(gs *guardState, fn *ssa.Function, ci ssa.CallInstruction, cc *ssa.CallCommon, before map[ssa.Instruction]lockset) {
	if st.contracts == nil || st.ssa == nil || st.ssa.Pkg == nil || st.ssa.Pkg.Prog == nil {
		return
	}
	q := st.ask()
	leaves, incomplete := q.origins(fn, cc.Value)
	if q.cut {
		incomplete = true
	}
	checkedConcrete := false
	for _, lf := range leaves {
		mi, ok := lf.v.(*ssa.MakeInterface)
		if !ok || mi.X == nil {
			incomplete = true
			continue
		}
		sel := st.ssa.Pkg.Prog.MethodSets.MethodSet(mi.X.Type()).Lookup(cc.Method.Pkg(), cc.Method.Name())
		if sel == nil {
			continue
		}
		mObj, ok := sel.Obj().(*types.Func)
		if !ok {
			continue
		}
		mFn := st.ssa.Pkg.Prog.FuncValue(mObj.Origin())
		if mFn == nil || st.holdsOf(mFn) == nil {
			continue
		}
		checkedConcrete = true
		var concreteRecv ssa.Value
		if lf.fn == canonicalBodyFn(fn) {
			concreteRecv = mi.X
		}
		for i, p := range st.holdsPaths(mFn, concreteRecv) {
			if !st.isHoldsPathHeld(gs, fn, ci, p, before) {
				mu := st.holdsOf(mFn)[min(i, len(st.holdsOf(mFn))-1)]
				st.report(ci.Pos(), GuardViolation, fmt.Sprintf(
					"%s requires %s to be held (//gosree:holds %s), but it is not held here",
					mFn.Name(), mu.Name(), mu.Name()))
			}
		}
	}
	if !incomplete && checkedConcrete {
		return
	}
	if !incomplete && len(leaves) > 0 {
		return
	}
	imf := st.interfaceMethodContract(cc.Value.Type(), cc.Method.Name())
	if imf == nil || len(imf.Holds) == 0 {
		return
	}
	for _, muName := range imf.Holds {
		var p guardPath
		if g, ok := st.ssa.Pkg.Members[muName].(*ssa.Global); ok {
			p = guardPath{root: g}
		}
		if !st.isHoldsPathHeld(gs, fn, ci, p, before) {
			st.report(ci.Pos(), GuardViolation, fmt.Sprintf(
				"%s requires %s to be held (//gosree:holds %s), but it is not held here",
				cc.Method.Name(), muName, muName))
		}
	}
}
