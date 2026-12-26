package ownership

import (
	"go/types"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// Uses of guarded memory that run without the mutex although they are written under it.
//
//	mu.Lock()
//	println(len(k))
//	defer delete(m, k) // runs at the return, after the Unlock
//	mu.Unlock()
//
// The read of m is made under the lock, and the check of an access asks no more than that. What
// reported this line was the walk forgetting mu at the builtin. Where a mutex is now kept
// (lockalias.go), a read that such a use depends on is judged by the walk that still forgets
// (forgetting), so it is reported exactly where it was. A use of this kind with no builtin before it is
// reported neither way.

// lateUse is something that uses memory later than, or elsewhere from, where it is written: a deferred
// call, a goroutine, or a closure. without reports whether it may run when mu, held where it is
// written, is not.
type lateUse struct {
	without func(mu guardPath) bool
}

// usedLate reports whether what ins reads is used by something that may run without mu, which is held
// at ins, and the walk that forgets mu at a builtin does not hold it (in the mode need) there.
func (st *state) usedLate(gs *guardState, fn *ssa.Function, ins ssa.Instruction, mu guardPath, need lockMode) bool {
	if g, ok := mu.root.(*ssa.Global); !ok || !st.mutexUses(gs).soleNamed(g, mu.steps) {
		return false // not kept: the two walks are the same
	}
	uses, ok := gs.late[fn]
	if !ok {
		uses = st.lateUses(gs, fn)
		gs.late[fn] = uses
	}
	if len(uses[ins]) == 0 || st.forgetting(gs, fn)[ins][mu] >= need {
		return false
	}
	for _, u := range uses[ins] {
		if u.without(mu) {
			return true
		}
	}
	return false
}

// runsLate reports whether ins is a deferred call or a go statement that may run without mu, which is
// held at ins, and the walk that forgets mu at a builtin does not hold it there. It is usedLate for a
// check that looks at the use and not at what is read.
func (st *state) runsLate(gs *guardState, fn *ssa.Function, ins ssa.Instruction, mu guardPath) bool {
	if g, ok := mu.root.(*ssa.Global); !ok || !st.mutexUses(gs).soleNamed(g, mu.steps) {
		return false
	}
	switch x := ins.(type) {
	case *ssa.Go:
	case *ssa.Defer:
		if !st.unlockedAfter(gs, x, mu) {
			return false
		}
	default:
		return false
	}
	return st.forgetting(gs, fn)[ins][mu] == 0
}

// lateUses gives, for each instruction of fn that yields memory a late use touches, those uses.
func (st *state) lateUses(gs *guardState, fn *ssa.Function) map[ssa.Instruction][]lateUse {
	out := map[ssa.Instruction][]lateUse{}
	add := func(vs []ssa.Value, u lateUse) {
		if len(vs) > 0 {
			st.feeds(vs, func(ins ssa.Instruction) { out[ins] = append(out[ins], u) })
		}
	}
	// What a closure puts into memory it captured is there for the function around it to use later.
	for _, fv := range fn.FreeVars {
		add([]ssa.Value{fv}, lateUse{func(guardPath) bool { return true }})
	}
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		switch x := ins.(type) {
		case *ssa.Defer:
			add(st.touchedArgs(fn, x.Common()), lateUse{func(mu guardPath) bool { return st.unlockedAfter(gs, x, mu) }})
		case *ssa.Go:
			add(st.touchedArgs(fn, x.Common()), lateUse{func(guardPath) bool { return true }})
		case *ssa.Call:
			// A function made by another one over the memory: it := maps.Keys(m).
			if made := madeFunc(x.Common()); made != nil {
				add([]ssa.Value{made}, lateUse{func(mu guardPath) bool {
					_, held := st.locksOf(gs, fn)[x][mu]
					return !held
				}})
			}
		case *ssa.MakeClosure:
			body := x.Fn.(*ssa.Function)
			sum := st.summary(body)
			for j, b := range x.Bindings {
				if sum.writesFree(j) || sum.readsFree(j) || sum.reflectsStructFree(j) {
					add([]ssa.Value{b}, lateUse{func(mu guardPath) bool {
						return handsOn(body, j) || st.closureWithout(gs, fn, x, mu)
					}})
				}
			}
		}
	})
	return out
}

// unlockedAfter reports whether d may run without mu: because mu is not held where d is registered, or
// because an Unlock can come after that. A mutex that is kept is unlocked for this function only by
// itself, by name (unlocksOwn). A deferred Unlock registered after d runs before it.
func (st *state) unlockedAfter(gs *guardState, d *ssa.Defer, mu guardPath) bool {
	if d.DeferStack != nil {
		return true // the body of a range over a function: d runs when the function around it returns
	}
	if _, held := st.locksOf(gs, d.Parent())[d][mu]; !held {
		return true // after the Unlock: a Lock that follows is for another critical section
	}
	after := ssautil.ReachableAfter(d)
	found := false
	ssautil.ForEachInstr(d.Parent(), func(ins ssa.Instruction) {
		if c := st.mutexUses(gs).ops[ins]; c.kind == opUnlock && c.path == mu && after(ins) {
			found = true
		}
	})
	return found
}

// closureWithout reports whether the closure mc of fn may run without mu: anything but a call made in
// place, or by a function that runs it at once, where mu is held.
func (st *state) closureWithout(gs *guardState, fn *ssa.Function, mc *ssa.MakeClosure, mu guardPath) bool {
	seen := map[ssa.Value]bool{}
	var visit func(v ssa.Value) bool
	visit = func(v ssa.Value) bool {
		if seen[v] {
			return false
		}
		seen[v] = true
		for _, r := range *v.Referrers() {
			switch r := r.(type) {
			case *ssa.DebugRef:
			case *ssa.ChangeType:
				if visit(r) {
					return true
				}
			case *ssa.Defer:
				if r.Call.Value != v || usedAsArg(r, v, -1) || st.unlockedAfter(gs, r, mu) {
					return true
				}
			case *ssa.Call:
				at := st.locksOf(gs, fn)[r]
				if r.Call.Value != v || usedAsArg(r, v, -1) {
					var ok bool
					if at, ok = st.syncCallEntryLocks(gs, fn, r, v); !ok {
						return true
					}
				}
				if _, held := at[mu]; !held {
					return true
				}
			default:
				return true
			}
		}
		return false
	}
	return visit(mc)
}

// handsOn reports whether a closure's body starts a goroutine, or makes a closure over its captured
// variable j: when it runs then says nothing of when that does.
func handsOn(body *ssa.Function, j int) bool {
	found := false
	ssautil.ForEachInstr(body, func(ins ssa.Instruction) {
		switch x := ins.(type) {
		case *ssa.Go:
			found = true
		case *ssa.MakeClosure:
			for _, b := range x.Bindings {
				found = found || b == body.FreeVars[j]
			}
		}
	})
	return found
}

// madeFunc returns the function value that cc calls if it is not known by name.
func madeFunc(cc *ssa.CallCommon) ssa.Value {
	switch cc.Value.(type) {
	case *ssa.Builtin, *ssa.Function, *ssa.MakeClosure:
		return nil
	}
	if cc.IsInvoke() {
		return nil
	}
	return cc.Value
}

// touchedArgs returns the arguments of a deferred call or a go statement whose memory it may read or
// write when it runs, and the function called if another one made it. A mutex method and a sync/atomic
// write are checked elsewhere.
func (st *state) touchedArgs(fn *ssa.Function, cc *ssa.CallCommon) []ssa.Value {
	if b, ok := cc.Value.(*ssa.Builtin); ok {
		switch b.Name() {
		case "delete", "clear":
			return cc.Args[:1]
		case "copy":
			return cc.Args
		}
		return nil // close, panic, print, println, recover: no memory that a variable guards
	}
	if k, _ := lockOp(cc); k != 0 {
		return nil
	}
	if cc.IsInvoke() {
		return append([]ssa.Value{cc.Value}, cc.Args...)
	}
	var sums []*summary
	if callee := cc.StaticCallee(); callee != nil {
		if isAtomicPtrWriteCall(callee) {
			return nil
		}
		sums = append(sums, st.summary(callee))
	} else {
		targets, all := st.calledFunctions(fn, cc.Value)
		if !all || len(targets) == 0 {
			return append([]ssa.Value{cc.Value}, cc.Args...)
		}
		for _, t := range targets {
			sums = append(sums, st.summary(t.fn))
		}
	}
	var out []ssa.Value
	if made := madeFunc(cc); made != nil {
		out = append(out, made)
	}
	for i, a := range cc.Args {
		for _, s := range sums {
			if s.writes(i) || s.reads(i) || s.reflectsStruct(i) {
				out = append(out, a)
				break
			}
		}
	}
	return out
}

// feeds calls visit on each instruction that yields memory reachable from one of vs. It follows what
// slotsOf does and also what the function put into that memory, itself or through a call. It does not
// follow a value that holds no reference, since that was copied, nor a function that was read from
// memory. The order of the instructions does not count.
func (st *state) feeds(vs []ssa.Value, visit func(ssa.Instruction)) {
	seen := map[ssa.Value]bool{}
	var walk func(v ssa.Value)
	filled := map[ssa.Value]bool{}
	// fill walks what is stored in memory reached through v.
	var fill func(v ssa.Value)
	fill = func(v ssa.Value) {
		if filled[v] || v.Referrers() == nil || !mayReferenceMemory(v.Type()) {
			return
		}
		filled[v] = true
		for _, r := range *v.Referrers() {
			switch r := r.(type) {
			case *ssa.Store:
				if r.Addr == v {
					walk(r.Val)
				}
			case *ssa.MapUpdate:
				if r.Map == v {
					walk(r.Key)
					walk(r.Value)
				}
			case *ssa.FieldAddr, *ssa.Field, *ssa.UnOp, *ssa.Phi, *ssa.Extract, *ssa.ChangeType,
				*ssa.MakeInterface, *ssa.ChangeInterface, *ssa.TypeAssert:
				fill(r.(ssa.Value))
			case *ssa.IndexAddr:
				if r.X == v {
					fill(r)
				}
			case *ssa.Lookup:
				if r.X == v {
					fill(r)
				}
			case *ssa.Slice:
				if r.X == v {
					fill(r)
				}
			case ssa.CallInstruction:
				for i, a := range callArgs(r.Common()) {
					if a == v {
						for _, w := range st.joined(r.Common(), i) {
							walk(w)
						}
					}
				}
			}
		}
	}
	result := func(call *ssa.Call, k int) {
		for _, a := range st.joined(call.Common(), len(callArgs(call.Common()))+k) {
			walk(a)
		}
	}
	walk = func(v ssa.Value) {
		if v == nil || seen[v] {
			return
		}
		seen[v] = true
		if !mayReferenceMemory(v.Type()) {
			return
		}
		if load, ok := v.(*ssa.UnOp); ok {
			_, isFunc := load.Type().Underlying().(*types.Signature)
			if _, local := load.X.(*ssa.Alloc); isFunc && !local {
				return
			}
		}
		if call, ok := v.(*ssa.Call); ok && copies(call.Common()) {
			fill(v)
			return
		}
		if ins, ok := v.(ssa.Instruction); ok {
			visit(ins)
		}
		fill(v)
		switch x := v.(type) {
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
		case *ssa.UnOp:
			walk(x.X)
		case *ssa.MakeClosure:
			for _, b := range x.Bindings {
				walk(b)
			}
		case *ssa.Phi:
			for _, e := range x.Edges {
				walk(e)
			}
		case *ssa.Call:
			result(x, 0)
		case *ssa.Extract:
			switch t := x.Tuple.(type) {
			case *ssa.Call:
				result(t, x.Index)
			case *ssa.Lookup:
				visit(t)
				walk(t.X)
			case *ssa.TypeAssert:
				walk(t.X)
			case *ssa.Next:
				if r, ok := t.Iter.(*ssa.Range); ok {
					visit(r)
					walk(r.X)
				}
			}
		}
	}
	for _, v := range vs {
		walk(v)
	}
}

// callArgs returns the values a call hands over, the receiver of an interface method first.
func callArgs(cc *ssa.CallCommon) []ssa.Value {
	if cc.IsInvoke() {
		return append([]ssa.Value{cc.Value}, cc.Args...)
	}
	return cc.Args
}

// joined returns the arguments whose memory the call cc may join with that at pos, which counts the
// arguments (callArgs) and then the results (Link). A callee that is not known may join them all.
func (st *state) joined(cc *ssa.CallCommon, pos int) []ssa.Value {
	args := callArgs(cc)
	if b, ok := cc.Value.(*ssa.Builtin); ok {
		// What append and copy copy from: only what its elements refer to is shared.
		switch from := len(args) - 1; {
		case b.Name() == "append" && pos == len(args):
			if from == 1 && !mayReferenceMemory(elemType(args[1].Type())) {
				return args[:1]
			}
			return args
		case b.Name() == "append" || b.Name() == "copy":
			if pos == 0 && mayReferenceMemory(elemType(args[from].Type())) {
				return args[from:]
			}
			return nil
		}
		if pos < len(args) {
			return nil
		}
		return args
	}
	callee := cc.StaticCallee()
	if callee == nil {
		return args
	}
	var out []ssa.Value
	if mc, ok := cc.Value.(*ssa.MakeClosure); ok {
		out = append(out, mc) // no link says what it does with what it captures
	}
	sum := st.summary(callee)
	if sum.pessimistic {
		return append(out, args...)
	}
	for _, l := range sum.links {
		switch {
		case l.B == pos && l.A < len(args):
			out = append(out, args[l.A])
		case l.A == pos && l.B < len(args):
			out = append(out, args[l.B])
		}
	}
	return out
}

// copies reports whether cc returns a copy that shares nothing with its argument. The summary of such a
// function says that the result may be the argument's memory.
func copies(cc *ssa.CallCommon) bool {
	callee := cc.StaticCallee()
	if callee == nil || len(cc.Args) != 1 {
		return false
	}
	if o := callee.Origin(); o != nil {
		callee = o
	}
	switch funcName(callee) {
	case "slices.Clone", "maps.Clone", "bytes.Clone":
		return !elemsShared(cc.Args[0].Type())
	}
	return false
}

// elemsShared reports whether a copy of a slice or map of type t still refers to memory of the first.
func elemsShared(t types.Type) bool {
	if m, ok := t.Underlying().(*types.Map); ok {
		return mayReferenceMemory(m.Key()) || mayReferenceMemory(m.Elem())
	}
	return mayReferenceMemory(elemType(t))
}
