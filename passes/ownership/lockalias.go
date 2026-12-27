package ownership

import (
	"go/token"
	"go/types"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// Which package mutexes stay held across a call of a builtin.
//
// A builtin runs no function, so it unlocks nothing. The walk (callStep) nevertheless forgets every
// package mutex at one, and that is what reports some accesses after an unlock it did not see: one
// through another name of the mutex (gmp.Unlock() with var gmp = &mu), on a goroutine, in a callback.
// Those reports are kept. A mutex is held across a builtin only if there can be no such unlock:
//
//   - it is an unexported variable of this package, or a field of one, or a mutex of the last paragraph;
//   - nothing is done with its address, or that of a struct it is in, but to call its own methods, so
//     no pointer to it exists that another name could hold; and nothing overwrites it;
//   - every Unlock of it is in a function that has locked it itself by then, on every path. Whoever
//     runs that function, it releases its own lock and never that of a caller or another goroutine;
//   - no test of a TryLock result comes after an Unlock of what that TryLock took. The walk takes the
//     lock at each such test (tryEdge), also where the result is old and the mutex is free again.
//
// Any doubt leaves a mutex out, and it is then forgotten at a builtin as before. That goes for all of
// them in a package that imports unsafe (which go:linkname and cgo need too) or has a function with no
// Go body.
//
// An exported variable can only be guarded by a mutex that importers can lock, and that one may have another
// name in any package. A mutex that guards nothing but exported variables is kept too, in the package that declares
// it and in its importers, if the package does not unlock any mutex that it does not name (unlocksUnnamed) and the
// other conditions hold there. In an importer the package that declares it must also not hide an unlock of it
// (hidesUnlock, GlobalVarFact.Loose). What a third package does with it is not seen.

// mutexUses is what the package does with its variables, as far as soleNamed asks.
type mutexUses struct {
	all   bool                     // nothing may be said of any variable of the package
	loose map[*ssa.Global][]string // the parts of a variable with a use not known to be harmless
	pkg   *ssa.Package
	ops   map[ssa.Instruction]muCall // the calls of a mutex method on a variable by its own name
	// unnamed: the package may unlock a mutex that it does not name.
	unnamed bool
	// private holds the mutexes that guard something other than exported package variables.
	private map[types.Object]bool
	// frees are the variables with a mutex that a function unlocks without having locked it, and lent those whose
	// address is used for more than to call a mutex or to initialise a package variable with (hidesUnlock).
	frees map[*ssa.Function][]*ssa.Global
	lent  map[*ssa.Global]bool
}

type muCall struct {
	path guardPath
	kind lockOpKind
}

// keptAcrossBuiltin returns the locks of s that a builtin cannot be followed by an unseen unlock of.
func (st *state) keptAcrossBuiltin(gs *guardState, s lockset) lockset {
	kept := lockset{}
	for p, m := range s {
		if g, ok := p.root.(*ssa.Global); ok && st.mutexUses(gs).soleNamed(g, p.steps) && !st.globalVarFact(g).Loose {
			kept[p] = m
		}
	}
	return kept
}

// forgetting returns the locks held before each instruction of fn by the walk that forgets every
// package mutex at a builtin, in fn and wherever it inherits locks from.
func (st *state) forgetting(gs *guardState, fn *ssa.Function) map[ssa.Instruction]lockset {
	defer func(forget bool, visiting map[*ssa.Function]bool) {
		gs.forget, gs.visiting = forget, visiting
	}(gs.forget, gs.visiting)
	gs.forget, gs.visiting = true, map[*ssa.Function]bool{}
	return st.locksOf(gs, fn)
}

// keeping returns the locks held before each instruction of fn by a walk in which no builtin of fn forgets any.
// The append that puts a value in a guarded slice forgets the mutex if the value leads to it, though that
// is held for as long as after a store into a guarded map.
func (st *state) keeping(gs *guardState, fn *ssa.Function) map[ssa.Instruction]lockset {
	if r, ok := gs.kept[fn]; ok {
		return r
	}
	r := st.flowBy(fn, st.entryLocks(gs, fn), func(s lockset, ins ssa.Instruction) {
		if c, ok := ins.(*ssa.Call); ok {
			if _, ok := c.Call.Value.(*ssa.Builtin); ok {
				return
			}
		}
		st.lockStep(gs, s, ins)
	})
	gs.kept[fn] = r
	return r
}

// exitLeaksForgetting is exitLeaks with every package mutex forgotten at a builtin, called or deferred.
// A function that never unlocks what it locked holds it at every return, which exitLeaks takes for a
// helper that locks for its caller, unless a builtin on the way to one return makes them differ. That
// is an accident, but what it finds is so: a mutex that is kept is unlocked by no other function.
func (st *state) exitLeaksForgetting(gs *guardState, fn *ssa.Function, before map[ssa.Instruction]lockset) []exitLeak {
	// What this walk holds at a return the other one does too, so with nothing kept there it finds
	// nothing. A deferred builtin counts wherever it is registered: it forgets at the return.
	builtin, kept := false, false
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		switch x := ins.(type) {
		case *ssa.Call, *ssa.Defer:
			if _, ok := x.(ssa.CallInstruction).Common().Value.(*ssa.Builtin); ok {
				builtin = true
			}
		case *ssa.Return:
			kept = kept || len(st.keptAcrossBuiltin(gs, before[ins])) > 0
		}
	})
	if !builtin || !kept {
		return nil
	}
	held := st.forgetting(gs, fn)
	gs.forget = true
	defer func() { gs.forget = false }()
	return st.exitLeaks(gs, fn, held)
}

// soleNamed reports whether the mutex steps into g is one the comment at the top of this file keeps.
// One behind a pointer the variable holds is not: the pointer may have been copied. (No such path is
// held today: stableLoad does not trust a load of a package variable.)
func (u *mutexUses) soleNamed(g *ssa.Global, steps string) bool {
	if u.all || strings.Contains(steps, "*") {
		return false
	}
	if g.Pkg != u.pkg || token.IsExported(g.Name()) {
		if steps != "" || u.unnamed || u.private[g.Object()] {
			return false
		}
	}
	for _, part := range u.loose[g] {
		if hasStepPrefix(steps, part) {
			return false
		}
	}
	return true
}

// mutexUses reads every function of the package, and the initialisers of its variables, once.
func (st *state) mutexUses(gs *guardState) *mutexUses {
	if gs.uses != nil {
		return gs.uses
	}
	u := &mutexUses{loose: map[*ssa.Global][]string{}, pkg: st.ssa.Pkg, ops: map[ssa.Instruction]muCall{}, private: map[types.Object]bool{},
		frees: map[*ssa.Function][]*ssa.Global{}, lent: map[*ssa.Global]bool{}}
	gs.uses = u
	for v, mu := range st.ix.Guarded {
		if !v.Exported() || v.Pkg() == nil || v.Parent() != v.Pkg().Scope() {
			u.private[mu] = true
		}
	}
	for _, f := range st.pass.Files {
		for _, imp := range f.Imports {
			if path, err := strconv.Unquote(imp.Path.Value); err != nil || path == "unsafe" || path == "C" {
				u.all = true
				return u
			}
		}
	}
	fns := sourceFuncs(st.ssa)
	varInit := st.ssa.Pkg.Func("init")
	if varInit != nil {
		fns = append(fns, varInit)
	}
	for _, fn := range fns {
		if len(fn.Blocks) == 0 {
			u.all = true
			return u
		}
		var rands [8]*ssa.Value
		hasUnlock := false
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			for _, op := range ins.Operands(rands[:0]) {
				if g, ok := (*op).(*ssa.Global); ok {
					u.use(ins, g, g, "", fn == varInit)
				}
			}
			if u.ops[ins].kind == opUnlock {
				hasUnlock = true
			}
			u.unnamed = u.unnamed || st.unlocksUnnamed(ins)
		})
		if hasUnlock {
			st.unlocksOwn(u, fn)
		}
	}
	return u
}

// unlocksUnnamed reports whether ins may unlock, or make a function that may, a mutex that is a package variable
// but is not named there. A field, an element and a local variable are no such mutex. A call of a function of
// another package is not one either: callStep asks its summary.
func (st *state) unlocksUnnamed(ins ssa.Instruction) bool {
	unlock := func(fn *ssa.Function) bool {
		obj, ok := fn.Object().(*types.Func)
		return ok && (lockOps[obj.FullName()].kind == opUnlock || obj.FullName() == "(sync.Locker).Unlock")
	}
	var called *ssa.Function
	if c, ok := ins.(ssa.CallInstruction); ok {
		cc := c.Common()
		if cc.IsInvoke() && (cc.Method.Name() == "Unlock" || cc.Method.Name() == "RUnlock") {
			return true
		}
		called = cc.StaticCallee()
		if called != nil && unlock(called) && len(cc.Args) > 0 && mayBeGlobal(cc.Args[0]) {
			return true
		}
		if _, isGo := ins.(*ssa.Go); isGo && called != nil && !unlock(called) {
			called = nil // it runs beside what follows, and callStep does not ask what it unlocks
		}
	}
	if mc, ok := ins.(*ssa.MakeClosure); ok {
		fn := mc.Fn.(*ssa.Function)
		if fn.Synthetic != "" && unlock(fn) {
			return mayBeGlobal(mc.Bindings[0])
		}
	}
	var rands [8]*ssa.Value
	for _, op := range ins.Operands(rands[:0]) {
		fn, ok := (*op).(*ssa.Function)
		if !ok || fn == called {
			continue
		}
		if unlock(fn) || fn.Pkg != nil && fn.Pkg != st.ssa.Pkg && !isStdPath(fn.Pkg.Pkg.Path()) && st.summary(fn).releasesGlobal {
			return true
		}
	}
	return false
}

// mayBeGlobal reports whether the address v may be that of a package variable that v does not name.
func mayBeGlobal(v ssa.Value) bool {
	switch v.(type) {
	case *ssa.Global, *ssa.FieldAddr, *ssa.IndexAddr, *ssa.Alloc, *ssa.FreeVar:
		return false
	}
	return true
}

// use records what ins does with v, the address of what is steps into g.
func (u *mutexUses) use(ins ssa.Instruction, g *ssa.Global, v ssa.Value, steps string, varInit bool) {
	switch x := ins.(type) {
	case *ssa.DebugRef:
		return
	case *ssa.UnOp:
		if x.Op == token.MUL {
			return // a copy of what is there
		}
	case *ssa.Store:
		// A variable's initialiser runs before anything that names the variable.
		if x.Val != v && varInit {
			return
		}
		if _, named := x.Addr.(*ssa.Global); named && varInit && x.Val == v {
			u.setLoose(g, steps)
			return
		}
	case *ssa.FieldAddr:
		steps += "." + strconv.Itoa(x.Field)
		for _, r := range *x.Referrers() {
			u.use(r, g, x, steps, varInit)
		}
		return
	case ssa.CallInstruction:
		if k := mutexMethod(x.Common(), v); k != 0 {
			u.ops[ins] = muCall{guardPath{g, steps}, k}
			switch x.(type) {
			case *ssa.Call:
				return
			case *ssa.Defer:
				if k == opUnlock {
					return
				}
			}
		}
	}
	u.setLoose(g, steps)
	u.lent[g] = true
}

// hidesUnlock reports whether the package may unlock the mutex g in a way that an importer cannot tell from its own
// calls: in a method or a function value, which can be called through an interface or a variable, or by an address
// that some value holds. An importer sees that it calls a function that unlocks g, or that it names a variable with
// the address.
func (u *mutexUses) hidesUnlock(fns []*ssa.Function, g *ssa.Global) bool {
	if u.all || u.lent[g] {
		return true
	}
	frees := map[*ssa.Function]bool{}
	for fn, gs := range u.frees {
		frees[fn] = slices.Contains(gs, g)
	}
	for changed := true; changed; {
		changed = false
		for _, fn := range fns {
			var rands [8]*ssa.Value
			ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
				for _, op := range ins.Operands(rands[:0]) {
					if f, ok := (*op).(*ssa.Function); ok && frees[f] && !frees[fn] {
						frees[fn], changed = true, true
					}
				}
			})
		}
	}
	for _, fn := range fns {
		if frees[fn] && (fn.Signature.Recv() != nil || fn.Parent() != nil) {
			return true
		}
		var rands [8]*ssa.Value
		value := false
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			c, isCall := ins.(ssa.CallInstruction)
			for _, op := range ins.Operands(rands[:0]) {
				if f, ok := (*op).(*ssa.Function); ok && frees[f] && !(isCall && op == &c.Common().Value) {
					value = true
				}
			}
		})
		if value {
			return true
		}
	}
	return false
}

// setLoose records once that the part steps of g is not known to be used harmlessly.
func (u *mutexUses) setLoose(g *ssa.Global, steps string) {
	if !slices.Contains(u.loose[g], steps) {
		u.loose[g] = append(u.loose[g], steps)
	}
}

// mutexMethod returns the mutex operation cc is if it calls one by name on v.
func mutexMethod(cc *ssa.CallCommon, v ssa.Value) lockOpKind {
	callee := cc.StaticCallee()
	if callee == nil || len(cc.Args) != 1 || cc.Args[0] != v {
		return 0
	}
	obj, ok := callee.Object().(*types.Func)
	if !ok {
		return 0
	}
	return lockOps[obj.FullName()].kind
}

// unlocksOwn marks as loose each mutex that fn unlocks without having locked it itself on every path
// there, or tests an old TryLock result of (staleTry). A deferred Unlock counts from where it is registered: it must be the last Unlock from there
// on, and registered on every path to a return at which the mutex is still held, since that is what
// exitLeaks can tell of it.
func (st *state) unlocksOwn(u *mutexUses, fn *ssa.Function) {
	before := st.flowBy(fn, lockset{}, func(s lockset, ins ssa.Instruction) {
		if _, ok := ins.(*ssa.Call); !ok {
			return
		}
		switch c := u.ops[ins]; c.kind {
		case opLock:
			s[c.path] = lockWrite
		case opRLock:
			s[c.path] = lockRead
		case opUnlock:
			delete(s, c.path)
		}
	})
	holds := func(ins ssa.Instruction, p guardPath) bool {
		_, ok := before[ins][p]
		return ok
	}
	own := func(ins ssa.Instruction, p guardPath) bool {
		if !holds(ins, p) {
			return false
		}
		d, ok := ins.(*ssa.Defer)
		if !ok {
			return true
		}
		after := ssautil.ReachableAfter(d)
		sound := true
		ssautil.ForEachInstr(fn, func(other ssa.Instruction) {
			switch c := u.ops[other]; {
			case c.kind == opUnlock && c.path == p && after(other):
				sound = false
			default:
				if _, ret := other.(*ssa.Return); ret && after(other) && holds(other, p) && !ssautil.Dominates(d, other) {
					sound = false
				}
			}
		})
		return sound
	}
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		if c := u.ops[ins]; c.kind == opUnlock && !own(ins, c.path) {
			g := c.path.root.(*ssa.Global)
			u.setLoose(g, c.path.steps)
			u.frees[fn] = append(u.frees[fn], g)
		}
		if iff, ok := ins.(*ssa.If); ok {
			cond, _ := unwrapBoolCond(iff.Cond)
			if c, ok := cond.(*ssa.Call); ok && staleTry(u, iff, c) {
				p := u.ops[c].path
				g := p.root.(*ssa.Global)
				u.setLoose(g, p.steps)
			}
		}
	})
}

// staleTry reports whether iff, which tests the result of try, can run after an Unlock of the mutex
// with no new try in between. A deferred Unlock runs after every test. Whether the Unlock and the test
// can really both happen (they may be under opposite conditions) is not asked.
func staleTry(u *mutexUses, iff *ssa.If, try *ssa.Call) bool {
	t := u.ops[try]
	if t.kind != opTryLock && t.kind != opTryRLock {
		return false
	}
	seen := map[*ssa.BasicBlock]bool{}
	var work []*ssa.BasicBlock
	for _, b := range iff.Parent().Blocks {
		// Whether the end of b is reached after an Unlock in b with no try after it.
		freed := false
		for _, ins := range b.Instrs {
			if _, ok := ins.(*ssa.Call); !ok {
				continue
			}
			if c := u.ops[ins]; ins == ssa.Instruction(try) {
				freed = false
			} else if c.kind == opUnlock && c.path == t.path {
				freed = true
			}
		}
		if freed {
			seen[b] = true
			work = append(work, b)
		}
	}
	for len(work) > 0 {
		b := work[len(work)-1]
		work = work[:len(work)-1]
		if b == iff.Block() {
			return true
		}
		for _, succ := range b.Succs {
			if !seen[succ] && succ != try.Block() {
				seen[succ] = true
				work = append(work, succ)
			}
		}
	}
	return false
}
