package ownership

import (
	"go/token"
	"slices"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// Writes to a package variable under a package mutex that a helper locks:
//
//	func locked(f func()) { mu.Lock(); defer mu.Unlock(); f() }     locked(st.Inc)
//	func lock() func()    { mu.Lock(); return mu.Unlock }           defer lock()(); f := st.Inc; f()
//
// underLock does not credit these: the first is a method value that is made before the mutex is locked, and what a
// function of the package holds at its return is known for the mutexes of its parameters only. Here they are, and more
// is asked: such a write is left out only if all of the package uses the variable under the same mutex, the memory has no
// other name (oneName), and the function that takes the lock is seen to release it itself (unlocksItself).

// heldByHelper returns the package mutexes that are locked for writing where ins runs, or where it is called if ins makes
// a function that is only called in place or by helpers.
func (st *state) heldByHelper(ins ssa.Instruction) []guardPath {
	switch x := ins.(type) {
	case *ssa.Defer, *ssa.Go:
		return nil
	case *ssa.MakeClosure:
		return st.heldForCalls(x, *x.Referrers())
	}
	fn := ins.Parent()
	return slices.DeleteFunc(packageLocks(st.locksWithHelpers(fn)[ins]), func(p guardPath) bool { return !st.unlocksItself(fn, p) })
}

// heldForCalls is heldByHelper for the function value f, which the instructions refs use.
func (st *state) heldForCalls(f ssa.Value, refs []ssa.Instruction) (out []guardPath) {
	first := true
	for _, r := range refs {
		if _, dbg := r.(*ssa.DebugRef); dbg {
			continue
		}
		c, ok := r.(*ssa.Call)
		if !ok {
			return nil
		}
		var here []guardPath
		if c.Call.Value == f && !slices.Contains(c.Call.Args, f) {
			here = st.heldByHelper(c)
		} else if at, ok := st.syncCallEntryLocks(st.ensureGuardSummaries(st.globalFns), c.Parent(), c, f); ok {
			here = slices.DeleteFunc(packageLocks(at), func(p guardPath) bool {
				if _, before := st.locksWithHelpers(c.Parent())[c][p]; before {
					return !st.unlocksItself(c.Parent(), p)
				}
				callee := c.Call.StaticCallee()
				return callee == nil || !st.locksHere(callee, p) || !st.unlocksItself(callee, p)
			})
		}
		if first {
			out, first = here, false
		} else {
			out = slices.DeleteFunc(out, func(p guardPath) bool { return !slices.Contains(here, p) })
		}
	}
	return out
}

// heldForLiteral is heldForCalls for a literal that captures nothing, which its parent uses without making it.
func (st *state) heldForLiteral(lit *ssa.Function) []guardPath {
	if lit.Parent() == nil || len(lit.FreeVars) > 0 {
		return nil
	}
	var refs []ssa.Instruction
	var opBuf [8]*ssa.Value
	ssautil.ForEachInstr(lit.Parent(), func(ins ssa.Instruction) {
		if slices.ContainsFunc(ins.Operands(opBuf[:0]), func(op *ssa.Value) bool { return *op == ssa.Value(lit) }) {
			refs = append(refs, ins)
		}
	})
	return st.heldForCalls(lit, refs)
}

func packageLocks(s lockset) (out []guardPath) {
	for p, mode := range s {
		if _, ok := p.root.(*ssa.Global); ok && mode >= lockWrite {
			out = append(out, p)
		}
	}
	return out
}

// locksWithHelpers is locksOf with the package mutexes that the functions of the package that fn calls return with.
func (st *state) locksWithHelpers(fn *ssa.Function) map[ssa.Instruction]lockset {
	if r, ok := st.helperLocks[fn]; ok {
		return r
	}
	gs := st.ensureGuardSummaries(st.globalFns)
	if st.helperLocks == nil {
		st.helperLocks = map[*ssa.Function]map[ssa.Instruction]lockset{}
	}
	st.helperLocks[fn] = nil // a function that calls itself takes no lock by that
	taken := map[ssa.Instruction]lockset{}
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		if c, ok := ins.(*ssa.Call); ok {
			if callee := c.Call.StaticCallee(); callee != nil && callee.Pkg == st.ssa.Pkg && len(callee.Blocks) > 0 {
				if held := st.returnsLocked(gs, callee); len(held) > 0 {
					taken[ins] = held
				}
			}
		}
	})
	r := st.locksOf(gs, fn)
	if len(taken) > 0 {
		if st.takenLocks == nil {
			st.takenLocks = map[*ssa.Function]map[ssa.Instruction]lockset{}
		}
		st.takenLocks[fn] = taken
		r = st.flowBy(fn, st.entryLocks(gs, fn), func(s lockset, ins ssa.Instruction) {
			st.lockStep(gs, s, ins)
			for p, mode := range taken[ins] {
				s[p] = max(s[p], mode)
			}
		})
	}
	st.helperLocks[fn] = r
	return r
}

// locksHere reports whether fn itself has a call that locks p.
func (st *state) locksHere(fn *ssa.Function, p guardPath) bool {
	found := false
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		if c, ok := ins.(*ssa.Call); ok && !found {
			if k, recv := lockOp(c.Common()); k == opLock {
				at, known := pathOf(recv)
				found = known && at == p
			}
		}
	})
	return found
}

// unlocksItself reports whether fn, if it locks p or calls a helper that does, only unlocks it by a plain or deferred
// call of its own: of Unlock, or of the function that the helper returned. A lock that it hands on in another way may be
// released by whoever gets it.
func (st *state) unlocksItself(fn *ssa.Function, p guardPath) bool {
	k := underKey{fn, p}
	itself, known := st.under[k]
	if !known {
		itself = st.findUnlocks(fn, p)
		if st.under == nil {
			st.under = map[underKey]bool{}
		}
		st.under[k] = itself
	}
	return itself
}

// underKey is a question about the mutex p: to unlocksItself of a function, to alwaysUnder of a package variable.
type underKey struct {
	of ssa.Value
	p  guardPath
}

func (st *state) findUnlocks(fn *ssa.Function, p guardPath) bool {
	locks, unlocks, other := false, false, false
	var opBuf [8]*ssa.Value
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		var recv ssa.Value
		if c, ok := ins.(ssa.CallInstruction); ok {
			if _, isGo := ins.(*ssa.Go); !isGo {
				var k lockOpKind
				if k, recv = lockOp(c.Common()); recv != nil {
					if at, ok := pathOf(recv); ok && at == p {
						locks, unlocks = locks || k == opLock || k == opRLock, unlocks || k == opUnlock
					}
				}
			}
			if _, helper := st.takenLocks[fn][ins][p]; helper {
				locks = true
				call := ins.(*ssa.Call)
				if isFunc(call.Type()) {
					for _, r := range *call.Referrers() {
						switch r := r.(type) {
						case *ssa.DebugRef:
						case *ssa.Call:
							unlocks, other = true, other || r.Call.Value != ssa.Value(call)
						case *ssa.Defer:
							unlocks, other = true, other || r.Call.Value != ssa.Value(call)
						default:
							other = true
						}
					}
				}
			}
		}
		switch x := ins.(type) {
		case *ssa.DebugRef:
			return
		case *ssa.FieldAddr:
			if at, ok := pathOf(x); !ok || at != p {
				return // on the way to it
			}
		}
		for _, op := range ins.Operands(opBuf[:0]) {
			if *op == nil || *op == recv {
				continue
			}
			switch (*op).(type) {
			case *ssa.Global, *ssa.FieldAddr:
				at, ok := pathOf(*op)
				other = other || ok && at == p
			}
		}
	})
	return !locks || unlocks && !other
}

// returnsLocked returns the package mutexes that fn holds at each return, after its deferred calls.
func (st *state) returnsLocked(gs *guardState, fn *ssa.Function) lockset {
	before := st.locksWithHelpers(fn)
	var defers []*ssa.Defer
	var held lockset
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		if d, ok := ins.(*ssa.Defer); ok {
			defers = append(defers, d)
		}
	})
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		at, reached := before[ins]
		if _, ret := ins.(*ssa.Return); !ret || !reached {
			return
		}
		at = at.clone()
		for _, d := range slices.Backward(defers) {
			st.callStep(gs, at, d, d.Common(), false)
		}
		held = meet(held, at)
	})
	for p := range held {
		if _, ok := p.root.(*ssa.Global); !ok {
			delete(held, p)
		}
	}
	return held
}

// alwaysUnder reports whether one of locks is held wherever this package uses the memory of its package variable g
// after the initialisation.
func (st *state) alwaysUnder(g *ssa.Global, locks []guardPath) bool {
	if g.Pkg != st.ssa.Pkg || token.IsExported(g.Name()) && g.Pkg.Pkg.Name() != "main" {
		return false
	}
	return slices.ContainsFunc(locks, func(p guardPath) bool {
		k := underKey{g, p}
		under, known := st.under[k]
		if !known {
			under = st.allUnder(g, p) && st.oneName(g, false)
			if st.under == nil {
				st.under = map[underKey]bool{}
			}
			st.under[k] = under
		}
		return under
	})
}

// allUnder is alwaysUnder for one mutex, where g may have another name.
func (st *state) allUnder(g *ssa.Global, p guardPath) bool {
	return !slices.ContainsFunc(st.usersOf(g), func(u globalUser) bool {
		return !st.once.initOnly[u.fn] && slices.ContainsFunc(u.at, func(ins ssa.Instruction) bool {
			return !st.usedUnder(ins, g, p, map[ssa.Value]bool{})
		})
	})
}

// usedUnder reports whether p is held where ins uses v, which is the package variable g or leads to memory in it, and
// where all is used that ins makes of it. What a call or a store puts out of sight is not used under p.
func (st *state) usedUnder(ins ssa.Instruction, v ssa.Value, p guardPath, seen map[ssa.Value]bool) bool {
	all := func(of ssa.Value) bool {
		if seen[of] {
			return true
		}
		seen[of] = true
		return !slices.ContainsFunc(*of.Referrers(), func(r ssa.Instruction) bool { return !st.usedUnder(r, of, p, seen) })
	}
	noOther := func(e memEffect) bool { return e&^effectWrite == 0 }
	g, isVar := v.(*ssa.Global)
	if isVar && isPointer(deref(g.Type())) {
		// Not the variable is written but what it points to: any function may load it.
		load, ok := ins.(*ssa.UnOp)
		return ok && load.Op == token.MUL && all(load)
	}
	switch x := ins.(type) {
	case *ssa.DebugRef, *ssa.BinOp:
		return true
	case *ssa.FieldAddr:
		return all(x)
	case *ssa.IndexAddr:
		return x.X == v && all(x)
	case *ssa.MakeClosure:
		for j, b := range x.Bindings {
			if b == v && !noOther(st.effectOf(effectKey{fn: canonicalBodyFn(x.Fn.(*ssa.Function)), i: j, free: true, use: useShared})) {
				return false
			}
		}
		return slices.Contains(st.heldByHelper(x), p)
	}
	fn := ins.Parent()
	if _, held := st.locksWithHelpers(fn)[ins][p]; (!held || !st.unlocksItself(fn, p)) && !slices.Contains(st.heldForLiteral(fn), p) {
		return false
	}
	switch x := ins.(type) {
	case *ssa.Store:
		return x.Val != v
	case *ssa.MapUpdate:
		return x.Key != v && x.Value != v
	case *ssa.Call:
		callee := x.Call.StaticCallee()
		if b, ok := x.Call.Value.(*ssa.Builtin); ok {
			return b.Name() != "append"
		}
		if callee == nil {
			return false
		}
		for i, a := range x.Call.Args {
			if a == v && !noOther(st.paramEffect(callee, i, useShared)) {
				return false
			}
		}
		return x.Call.Value != v
	case *ssa.UnOp, *ssa.Lookup, *ssa.Field, *ssa.Index, *ssa.Range, *ssa.Next, *ssa.Extract, *ssa.Slice, *ssa.Phi, *ssa.ChangeType:
		made := x.(ssa.Value)
		return st.cls.Shareable(made.Type()) || all(made)
	}
	return false
}
