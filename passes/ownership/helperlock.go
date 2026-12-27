package ownership

import (
	"go/types"
	"maps"
	"slices"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// Writes under a mutex that a helper locks:
//
//	func locked(f func()) { mu.Lock(); defer mu.Unlock(); f() }     locked(st.Inc)
//	func lock() func()    { mu.Lock(); return mu.Unlock }           defer lock()(); f := st.Inc; f()
//
// underLock does not credit these. They are excused (excuse.go) unless the package uses what they write without that
// mutex. A mutex is held after a call that locks it, by itself or in what it calls, until one that unlocks it on every
// path.

// mutexID is a mutex: the package variable, field or parameter that it is in, whatever struct has the field.
type mutexID = *types.Var

func mutexOf(v ssa.Value) mutexID {
	switch x := v.(type) {
	case *ssa.UnOp:
		return mutexOf(x.X)
	case *ssa.MakeInterface:
		return mutexOf(x.X)
	case *ssa.FieldAddr:
		return fieldVar(x.X.Type(), x.Field)
	case *ssa.Global:
		id, _ := x.Object().(*types.Var)
		return id
	case *ssa.Parameter:
		id, _ := x.Object().(*types.Var)
		return id
	}
	return nil
}

// heldModes says how mutexes are held. One that was unlocked has the mode released.
type heldModes map[mutexID]int

const released = -1

// join returns what is so in both h and o, where nil is all, in a new map.
func (h heldModes) join(o heldModes) heldModes {
	if h == nil {
		return maps.Clone(o)
	} else if o == nil {
		return h
	}
	out := heldModes{}
	for _, m := range []heldModes{h, o} {
		for id := range m {
			out[id] = min(h[id], o[id])
		}
	}
	return out
}

// call adds what the call cc does.
func (h heldModes) call(st *state, cc *ssa.CallCommon) {
	op, mu := lockOp(cc)
	if cc.IsInvoke() { // of a sync.Locker
		op, mu = map[string]lockOpKind{"Lock": opLock, "Unlock": opUnlock}[cc.Method.Name()], cc.Value
	}
	if op != 0 {
		if id := mutexOf(mu); id != nil {
			h[id] = map[lockOpKind]int{opUnlock: released, opRLock: int(lockRead), opTryRLock: int(lockRead)}[op]
			if h[id] == 0 {
				h[id] = int(lockWrite)
			}
			return
		}
	}
	if by, ok := cc.Value.(*ssa.Call); ok { // lock()() or locker().Unlock()
		for id := range st.lockedBy(by.Common()) {
			h[id] = released
		}
		return
	}
	maps.Copy(h, st.lockedBy(cc))
}

// lockedBy returns what the function of the package that cc calls has locked and unlocked when it returns.
func (st *state) lockedBy(cc *ssa.CallCommon) heldModes {
	fn := canonicalBodyFn(cc.StaticCallee())
	if fn == nil || fn.Pkg != st.ssa.Pkg {
		return nil
	}
	return remember(&st.lockEffects, fn, func() (out heldModes) {
		var defers []*ssa.Defer
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			switch x := ins.(type) {
			case *ssa.Defer:
				defers = append(defers, x)
			case *ssa.Return:
				at := st.heldIn(x)
				for _, d := range defers {
					at.call(st, d.Common())
				}
				out = out.join(at)
			}
		})
		return out
	}).forCall(fn, cc)
}

// forCall returns h, which is said of fn, with the arguments of the call cc for the parameters.
func (h heldModes) forCall(fn *ssa.Function, cc *ssa.CallCommon) heldModes {
	for i, p := range fn.Params {
		if mode := h[mutexOf(p)]; mode != 0 && i < len(cc.Args) {
			h = maps.Clone(h)
			delete(h, mutexOf(p))
			if id := mutexOf(cc.Args[i]); id != nil {
				h[id] = mode
			}
		}
	}
	return h
}

// heldIn returns the mutexes that the function of ins has locked, and unlocked, on every path to it.
func (st *state) heldIn(ins ssa.Instruction) heldModes {
	b := ins.Block()
	h := maps.Clone(st.heldAfter(b.Idom()))
	for _, i := range b.Instrs[:slices.Index(b.Instrs, ins)] {
		if c, ok := i.(*ssa.Call); ok {
			h.call(st, c.Common())
		}
	}
	return h
}

func (st *state) heldAfter(b *ssa.BasicBlock) heldModes {
	if b == nil {
		return heldModes{}
	}
	return remember(&st.blockLocks, b, func() heldModes { return st.heldIn(lastInstr(b)) })
}

// heldAt returns the mutexes that are held where ins runs, and with callers, or in a literal, also those that are held
// wherever its function is called.
func (st *state) heldAt(ins ssa.Instruction, callers bool) heldModes {
	fn := ins.Parent()
	if _, isGo := ins.(*ssa.Go); isGo || st.noLockOps {
		return heldModes{}
	}
	h := st.heldIn(ins)
	if callers || fn.Parent() != nil {
		for id, mode := range st.heldByCallers(fn) {
			if h[id] == 0 {
				h[id] = mode
			}
		}
	}
	return h
}

func (st *state) heldByCallers(fn *ssa.Function) heldModes {
	return remember(&st.callersHold, fn, func() (out heldModes) {
		if uses := st.makersOf(fn); uses != nil {
			return st.heldForUses(uses, true)
		}
		for _, site := range st.contracts.callSitesOf[fn] {
			if _, isCall := site.ins.(*ssa.Call); !isCall {
				return heldModes{}
			}
			if !st.once.initOnly[site.caller] && site.caller != fn {
				out = out.join(st.heldAt(site.ins, true))
			}
		}
		return out
	})
}

// heldForUses returns the mutexes that are held wherever a function value is run by one of its uses.
func (st *state) heldForUses(uses []litUse, callers bool) (out heldModes) {
	for _, u := range uses {
		out = out.join(st.heldForUse(u.ins, u.v, callers))
	}
	return out
}

func (st *state) heldForUse(ins ssa.Instruction, v ssa.Value, callers bool) heldModes {
	c, ok := ins.(*ssa.Call)
	if !ok {
		return heldModes{}
	}
	i := slices.Index(c.Call.Args, v)
	if i < 0 {
		return st.heldAt(c, callers)
	}
	callee := canonicalBodyFn(c.Call.StaticCallee())
	if callee == nil || i >= len(callee.Params) {
		return heldModes{}
	}
	out := remember(&st.paramsHold, callee.Params[i], func() heldModes { return st.heldForUses(usesOf(callee.Params[i]), false) })
	out = maps.Clone(out.forCall(callee, &c.Call))
	maps.DeleteFunc(out, func(id mutexID, _ int) bool { // a mutex that no other call has
		return slices.ContainsFunc(c.Call.Args, func(a ssa.Value) bool { return st.madeHere(rootOf(a)) && hasField(a.Type(), id) })
	})
	return out
}

// excusedByLock reports whether ins, which writes memory that uses has, does so under a mutex that a helper locks, and
// the package is not seen to use that memory without it.
func (st *state) excusedByLock(ins ssa.Instruction, uses map[ssa.Value]memUse, global *ssa.Global) bool {
	if st.noLockOps || st.contracts == nil || st.once == nil {
		return false
	}
	var held heldModes
	w := st.newWrites()
	switch x := ins.(type) {
	case *ssa.Defer, *ssa.Go:
		return false
	case *ssa.MakeClosure:
		held = st.heldForUses(usesOf(x), global != nil)
		if len(held) > 0 {
			w.captured(x, func(b ssa.Value) bool { return uses[b] != 0 })
		}
	default:
		if held = st.heldAt(ins, global != nil); len(held) == 0 {
			return false
		}
		switch x := ins.(type) {
		case *ssa.Store:
			w.p.add(x.Addr, assigned)
		case *ssa.MapUpdate:
			w.p.add(x.Map, contentWritten)
		case ssa.CallInstruction:
			for i, a := range x.Common().Args {
				if uses[a] != 0 {
					w.p.add(a, w.byCall(x, i, nil))
				}
			}
		}
	}
	for id, mode := range held {
		if mode >= int(lockWrite) && !st.usedWithout(id, w.place(), global) {
			return true
		}
	}
	return false
}

// usedWithout reports whether the package is seen to use p without the mutex id.
func (st *state) usedWithout(id mutexID, p *writtenPlace, global *ssa.Global) bool {
	o := &otherUse{st: st, global: global, by: id}
	o.fine = func(ins ssa.Instruction, _ ssa.Value) bool {
		return st.heldAt(ins, false)[id] > 0
	}
	o.handed = func(ins ssa.Instruction, v ssa.Value) bool { return st.heldForUse(ins, v, true)[id] > 0 }
	ask := func(p *writtenPlace, of types.Object) bool {
		return remember(&st.without, useKey{id, of, global}, func() bool { return o.of(p) })
	}
	for f, kind := range p.fields {
		one := &writtenPlace{fields: map[*types.Var]writeKind{f: kind}}
		if (global == nil || st.usedWithout(id, one, nil)) && ask(one, f) { // of any variable, and of this one
			return true
		}
	}
	return p.global != nil && ask(&writtenPlace{global: p.global, kind: p.kind}, p.global.Object())
}

// useKey is a question to usedWithout: about the mutex id and the field or package variable of.
type useKey struct {
	id     mutexID
	of     types.Object
	global *ssa.Global
}
