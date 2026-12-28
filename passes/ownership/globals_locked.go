package ownership

import (
	"go/types"
	"maps"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// The elements of a map in a package variable, written under a lock.
//
// A map that only initialisation fills is often a table of objects that change:
//
//	var counters = map[string]*counter{"in": {}, "out": {}}
//
//	c := counters[k]
//	c.mu.Lock()
//	c.n++
//	c.mu.Unlock()
//
// or the same with one mutex, a package variable, for all of them. The map is not written, so there is nothing
// for //gosree:guarded_by on it to say, and the elements are not written at the same time. SAFE006 is not reported
// for such writes if one mutex is held at all of them, for writing, and also wherever this package reads or writes
// the same fields. A mutex of the element's own is the same one for all functions if it is the same field.
//
// Only fields of the element count. A map, slice or other object that a field leads to may be held by another element,
// which has another mutex, or by another variable, which is used without one.
//
// This is for elements only. A write to the memory of the variable itself is reported with a lock held too: the
// directive is what says that the lock is meant for it.

// elemWrite is a write at ins, in fn, to an element of a map: addr is what is written, or the argument of the call
// that writes it.
type elemWrite struct {
	g    *ssa.Global
	addr ssa.Value
	ins  ssa.Instruction
	fn   *ssa.Function
}

// elemLock is a mutex held at a write: the package variable g, or a field of it, or the field own of the object
// that is written.
type elemLock struct {
	g     *ssa.Global
	steps string
	own   *types.Var
}

// dropLockedElemWrites takes the writes out of globalWrites that need no report, for each variable all of them or none.
func (st *state) dropLockedElemWrites() {
	var order []*ssa.Global
	writes := map[*ssa.Global][]elemWrite{}
	for _, w := range st.elemWrites {
		if writes[w.g] == nil {
			order = append(order, w.g)
		}
		writes[w.g] = append(writes[w.g], w)
	}
	if len(order) == 0 || !st.hasLockOps(st.globalFns) {
		return
	}
	l := &elemLocks{
		st: st, gs: st.ensureGuardSummaries(st.globalFns), test: &quietFuncs{st: st},
		before: map[*ssa.Function]map[ssa.Instruction]lockset{},
	}
	locked := map[*ssa.Global]bool{}
	var dropped []elemWrite
	for _, g := range order {
		ws := writes[g]
		v, ok := g.Object().(*types.Var)
		if !ok || len(ws) != len(st.globalWrites[g]) || st.ix.Muted(v.Pos(), GlobalUse) || st.ix.IsFrozenVar(v) || !l.lockedAlike(ws) {
			continue
		}
		locked[g] = true
		dropped = append(dropped, ws...)
		delete(st.globalWrites, g)
	}
	// The walk ended at the first variable (writtenOrigins). p := m[k]; if p == nil { p = def }; p.n++ also writes def.
	for _, w := range dropped {
		rest, _ := st.originsUpTo(w.addr, deepWrite(w.ins), func(o ssautil.GlobalOrigin) bool { return !locked[o.Global] && st.openOrigin(o) })
		for _, o := range rest {
			switch {
			case locked[o.Global] || !st.openOrigin(o):
			case o.Global == nil || o.Global.Pkg != st.ssa.Pkg:
				st.foreignWrites = append(st.foreignWrites, foreignWrite{origin: o, ins: w.ins, fn: w.fn})
			default:
				if pos := posOf(w.ins, w.ins); !slices.Contains(st.globalWrites[o.Global], pos) {
					st.globalWrites[o.Global] = append(st.globalWrites[o.Global], pos)
				}
			}
		}
	}
}

// deepWrite reports whether the write ins may go to memory that is reached from its address by a pointer: a call does.
func deepWrite(ins ssa.Instruction) bool {
	_, ok := writeOf(ins)
	return !ok
}

type elemLocks struct {
	st     *state
	gs     *guardState
	test   *quietFuncs // for inTest
	uses   *memoryUses
	before map[*ssa.Function]map[ssa.Instruction]lockset // what a function locks itself
	sites  map[*ssa.Function][]callSite                  // the calls of a function, or nil for one that may be called elsewhere
	entry  map[*ssa.Function]lockset                     // entries
}

// memoryUses are the places in the package, but for initialisation and tests, where a field or a package variable is
// named, or a struct with the field is loaded as a whole.
type memoryUses struct {
	fields map[*types.Var][]ssa.Instruction
	handed []handedOver
}

// handedOver is a value that ins gives to code that is not seen: a function of another package, a function value or an
// interface.
type handedOver struct {
	v   ssa.Value
	ins ssa.Instruction
}

type callSite struct {
	fn  *ssa.Function
	ins *ssa.Call
	mc  *ssa.MakeClosure
	// handed says that ins does not call the function but hands it to one that calls it before it returns.
	handed bool
}

// lockedAlike reports whether one mutex is held at all of ws and wherever else the package uses what they write.
func (l *elemLocks) lockedAlike(ws []elemWrite) bool {
	var common []elemLock
	fields := map[*types.Var]bool{}
	for i, w := range ws {
		locks := l.locksAt(w)
		if i == 0 {
			common = locks
		} else {
			common = slices.DeleteFunc(common, func(k elemLock) bool { return !slices.Contains(locks, k) })
		}
		if len(common) == 0 {
			return false
		}
		f := writtenField(w)
		if f == nil {
			return false
		}
		fields[f] = true
	}
	return slices.ContainsFunc(common, func(k elemLock) bool { return l.fieldsHeld(k, fields) })
}

// locksAt lists the mutexes held for writing at w.
func (l *elemLocks) locksAt(w elemWrite) []elemLock {
	var out []elemLock
	around := structsAround(w.addr)
	for p, m := range l.heldAt(w.ins) {
		if m != lockWrite {
			continue
		}
		if g, isVar := p.root.(*ssa.Global); isVar {
			out = append(out, elemLock{g: g, steps: p.steps})
		} else if own := ownMutex(p, around); own != nil {
			out = append(out, elemLock{own: own})
		}
	}
	return out
}

func (l *elemLocks) holds(k elemLock, ins ssa.Instruction, around []guardPath) bool {
	held := l.heldAt(ins)
	if k.g != nil {
		return held[guardPath{k.g, k.steps}] != 0
	}
	for p := range held {
		if ownMutex(p, around) == k.own {
			return true
		}
	}
	return false
}

// structsAround returns the paths of the pointers to v and to the structs that the address v is in by value.
func structsAround(v ssa.Value) []guardPath {
	var out []guardPath
	for {
		if p, ok := pathOf(v); ok {
			out = append(out, p)
		}
		switch x := v.(type) {
		case *ssa.FieldAddr:
			v = x.X
		case *ssa.IndexAddr:
			if !isPointer(x.X.Type()) { // not an array
				return out
			}
			v = x.X
		default:
			return out
		}
	}
}

// ownMutex returns the mutex p if it is a field of one of the structs in around. Of c.a.mu, that is c.a: c.b may have a
// mutex of the same name.
func ownMutex(p guardPath, around []guardPath) *types.Var {
	i := strings.LastIndexByte(p.steps, '.')
	if i < 0 {
		return nil
	}
	in := guardPath{p.root, p.steps[:i]}
	if _, isVar := p.root.(*ssa.Global); isVar || !slices.Contains(around, in) {
		return nil
	}
	return fieldAt(p)
}

// fieldAt returns the field that the last step of p is.
func fieldAt(p guardPath) *types.Var {
	t := p.root.Type()
	var f *types.Var
	for steps := p.steps; steps != ""; {
		if ptr, ok := t.Underlying().(*types.Pointer); ok {
			t = ptr.Elem()
		}
		if steps[0] == '*' {
			steps, f = steps[1:], nil
			continue
		}
		s, ok := t.Underlying().(*types.Struct)
		if !ok {
			return nil
		}
		n := 0
		for steps = steps[1:]; steps != "" && steps[0] >= '0' && steps[0] <= '9'; steps = steps[1:] {
			n = n*10 + int(steps[0]-'0')
		}
		if n >= s.NumFields() {
			return nil
		}
		f = s.Field(n)
		t = f.Type()
	}
	if f == nil {
		return nil
	}
	return f.Origin()
}

// writtenField returns the field of a struct that w writes, or an element of an array in one, or nil if it is not one: a
// map or slice, also one that a field holds, may be held by anything else as well, and so may what a call writes.
func writtenField(w elemWrite) *types.Var {
	if deepWrite(w.ins) {
		return nil
	}
	for v := w.addr; ; {
		switch x := v.(type) {
		case *ssa.FieldAddr:
			return fieldVar(x)
		case *ssa.IndexAddr:
			if !isPointer(x.X.Type()) {
				return nil
			}
			v = x.X
		default:
			return nil
		}
	}
}

func fieldVar(x *ssa.FieldAddr) *types.Var {
	s, ok := derefStruct(x.X.Type())
	if !ok {
		return nil
	}
	return s.Field(x.Field).Origin()
}

// fieldsHeld reports whether k is held wherever the package uses one of the fields of an object that is not new
// in the function. A test mostly reads them when all it started is done, so tests are not looked at.
func (l *elemLocks) fieldsHeld(k elemLock, fields map[*types.Var]bool) bool {
	for f := range fields {
		for _, ins := range l.memoryUses().fields[f] {
			switch x := ins.(type) {
			case *ssa.FieldAddr:
				if !isNew(x.X, x) && !l.usesHeld(k, x, structsAround(x), map[ssa.Value]bool{}) {
					return false
				}
			case *ssa.UnOp:
				if !isNew(x.X, x) && !l.holds(k, x, structsAround(x.X)) {
					return false
				}
			}
		}
		for _, h := range l.memoryUses().handed {
			if hasField(h.v.Type(), f, map[types.Type]bool{}) && !isNew(h.v, h.ins) && !l.holds(k, h.ins, structsAround(h.v)) {
				return false
			}
		}
	}
	return true
}

// hasField reports whether a value of type t is, holds or leads to a struct with the field f.
func hasField(t types.Type, f *types.Var, seen map[types.Type]bool) bool {
	t = types.Unalias(t)
	if seen[t] {
		return false
	}
	seen[t] = true
	switch u := t.Underlying().(type) {
	case *types.Struct:
		for g := range u.Fields() {
			if g.Origin() == f || hasField(g.Type(), f, seen) {
				return true
			}
		}
	case *types.Map:
		return hasField(u.Key(), f, seen) || hasField(u.Elem(), f, seen)
	case interface{ Elem() types.Type }: // a pointer, slice, array or channel
		return hasField(u.Elem(), f, seen)
	}
	return false
}

func (l *elemLocks) memoryUses() *memoryUses {
	if l.uses != nil {
		return l.uses
	}
	u := &memoryUses{fields: map[*types.Var][]ssa.Instruction{}}
	l.uses = u
	for _, fn := range l.st.globalFns {
		if l.gs.initOnly[fn] || l.test.inTest(fn) {
			continue
		}
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			switch x := ins.(type) {
			case *ssa.FieldAddr:
				if f := fieldVar(x); f != nil {
					u.fields[f] = append(u.fields[f], x)
				}
			case *ssa.UnOp:
				for _, f := range fieldsIn(x.Type(), nil) {
					u.fields[f] = append(u.fields[f], x)
				}
			case *ssa.MakeInterface:
				u.handed = append(u.handed, handedOver{x.X, x})
			case ssa.CallInstruction:
				cc := x.Common()
				if _, ok := cc.Value.(*ssa.Builtin); ok {
					break
				}
				if callee := cc.StaticCallee(); callee == nil || len(callee.Blocks) == 0 {
					for _, a := range cc.Args {
						u.handed = append(u.handed, handedOver{a, x})
					}
				}
			}
		})
	}
	return u
}

// fieldsIn appends the fields of a struct or array of structs of type t, and of the structs in it by value, to out.
func fieldsIn(t types.Type, out []*types.Var) []*types.Var {
	switch u := t.Underlying().(type) {
	case *types.Struct:
		for f := range u.Fields() {
			out = fieldsIn(f.Type(), append(out, f.Origin()))
		}
	case *types.Array:
		out = fieldsIn(u.Elem(), out)
	}
	return out
}

// isNew reports whether v is the address of a local variable, or of a part of it, that was not given away before at.
func isNew(v ssa.Value, at ssa.Instruction) bool {
	for {
		switch x := v.(type) {
		case *ssa.Alloc:
			return !slices.ContainsFunc(*x.Referrers(), func(ref ssa.Instruction) bool {
				switch r := ref.(type) {
				case *ssa.DebugRef, *ssa.UnOp, *ssa.FieldAddr, *ssa.IndexAddr:
					return false
				case *ssa.Store:
					if r.Addr == x {
						return false
					}
				}
				return ssautil.ReachableAfter(ref)(at)
			})
		case *ssa.FieldAddr:
			v = x.X
		default:
			return false
		}
	}
}

// usesHeld reports whether k is held at every use of v, an address or memory of an element, and of what is read
// through it, and v goes nowhere where that is not seen.
func (l *elemLocks) usesHeld(k elemLock, v ssa.Value, around []guardPath, seen map[ssa.Value]bool) bool {
	if seen[v] {
		return true
	}
	seen[v] = true
	if v.Referrers() == nil {
		return false
	}
	for _, ref := range *v.Referrers() {
		if !l.useHeld(k, v, ref, around, seen) {
			return false
		}
	}
	return true
}

func (l *elemLocks) useHeld(k elemLock, v ssa.Value, ref ssa.Instruction, around []guardPath, seen map[ssa.Value]bool) bool {
	switch x := ref.(type) {
	case *ssa.DebugRef:
		return true
	case *ssa.FieldAddr, *ssa.IndexAddr, *ssa.Phi, *ssa.ChangeType, *ssa.Slice, *ssa.Extract:
		r := x.(ssa.Value) // computes an address, and reads nothing
		return leadsNowhere(r.Type()) || l.usesHeld(k, r, around, seen)
	case *ssa.UnOp, *ssa.Lookup, *ssa.Range, *ssa.Next, *ssa.Field, *ssa.Index:
		if !l.holds(k, ref, around) {
			return false
		}
		r := x.(ssa.Value)
		return leadsNowhere(r.Type()) || l.usesHeld(k, r, around, seen)
	case *ssa.BinOp:
		return true
	case *ssa.Store:
		return x.Addr == v && x.Val != v && l.holds(k, ref, around)
	case *ssa.MapUpdate:
		return x.Map == v && x.Value != v && l.holds(k, ref, around)
	case *ssa.Call:
		return l.holds(k, ref, around)
	}
	return false
}

// leadsNowhere reports whether a value of type t is a copy that no memory is reached from.
func leadsNowhere(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Kind() != types.UnsafePointer
}

// heldAt is what is held at ins: what its function locked (locksOf), and what the callers of that hold.
func (l *elemLocks) heldAt(ins ssa.Instruction) lockset {
	out := l.lockedBefore(ins.Parent())[ins].clone()
	for p, m := range l.entries()[ins.Parent()] {
		out[p] = max(out[p], m)
	}
	return out
}

// lockedBefore walks fn as state.locksOf does, but a package mutex that no function unlocks for another one (soleNamed)
// stays held across every call.
func (l *elemLocks) lockedBefore(fn *ssa.Function) map[ssa.Instruction]lockset {
	if b, ok := l.before[fn]; ok {
		return b
	}
	b := l.st.flowBy(fn, l.st.entryLocks(l.gs, fn), func(s lockset, ins ssa.Instruction) {
		kept := lockset{}
		if c, ok := ins.(ssa.CallInstruction); ok {
			if kind, _ := lockOp(c.Common()); kind == 0 {
				for p, m := range s {
					if l.keeps(p) {
						kept[p] = m
					}
				}
			}
		}
		l.st.lockStep(l.gs, s, ins)
		maps.Copy(s, kept)
	})
	l.before[fn] = b
	return b
}

func (l *elemLocks) keeps(p guardPath) bool {
	g, ok := p.root.(*ssa.Global)
	return ok && l.st.mutexUses(l.gs).soleNamed(g, p.steps)
}

// entries is, for each function of which all calls are seen, what is held at all of them and is not unlocked in it.
func (l *elemLocks) entries() map[*ssa.Function]lockset {
	if l.entry != nil {
		return l.entry
	}
	l.findSites()
	l.entry = map[*ssa.Function]lockset{}
	// A function without an entry yet has only callers without one, which may hold anything. Entries only shrink.
	for changed := true; changed; {
		changed = false
		for _, fn := range l.st.globalFns {
			var held lockset
			for _, s := range l.sites[fn] {
				if l.entry[s.fn] != nil || len(l.sites[s.fn]) == 0 {
					held = meet(held, l.passedOn(s, fn))
				}
			}
			if held == nil {
				continue
			}
			maps.DeleteFunc(held, func(p guardPath, _ lockMode) bool { return l.unlocks(fn, p) })
			if old := l.entry[fn]; old == nil || !sameLockset(old, held) {
				l.entry[fn] = held
				changed = true
			}
		}
	}
	return l.entry
}

// unlocks reports whether fn may unlock the mutex p that its caller holds.
func (l *elemLocks) unlocks(fn *ssa.Function, p guardPath) bool {
	return slices.ContainsFunc(l.gs.releases[fn], func(r release) bool {
		var root ssa.Value
		switch {
		case r.global != nil:
			root = r.global
		case r.param >= 0:
			root = fn.Params[r.param]
		case r.free >= 0:
			root = fn.FreeVars[r.free]
		}
		return root == p.root && (p.steps == r.steps || r.prefix && hasStepPrefix(p.steps, r.steps))
	})
}

// passedOn is what is held at the call s, as fn, which it calls, names it.
func (l *elemLocks) passedOn(s callSite, fn *ssa.Function) lockset {
	held := l.heldAt(s.ins)
	out := lockset{}
	if s.handed {
		// What the function that calls it may unlock first is not known to be held.
		for p, m := range held {
			if l.keeps(p) {
				out[p] = m
			}
		}
		return out
	}
	if s.mc != nil {
		for p, m := range translate(held, s.mc) {
			switch p.root.(type) {
			case *ssa.Global, *ssa.FreeVar:
				out[p] = m
			}
		}
		return out
	}
	for p, m := range held {
		if _, ok := p.root.(*ssa.Global); ok {
			out[p] = m
			continue
		}
		for i, a := range s.ins.Call.Args {
			if ap, ok := pathOf(a); ok && ap.root == p.root && i < len(fn.Params) && strings.HasPrefix(p.steps, ap.steps) {
				out[guardPath{fn.Params[i], p.steps[len(ap.steps):]}] = m
			}
		}
	}
	return out
}

// findSites lists the calls of the functions that are only called, in this package.
func (l *elemLocks) findSites() {
	l.sites = map[*ssa.Function][]callSite{}
	loose := map[*ssa.Function]bool{}
	invoked := map[string]bool{}
	var opBuf [8]*ssa.Value
	for _, fn := range l.st.globalFns {
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			if c, ok := ins.(ssa.CallInstruction); ok && c.Common().IsInvoke() {
				invoked[c.Common().Method.Name()] = true
			}
			call, isCall := ins.(*ssa.Call)
			if isCall && !call.Call.IsInvoke() {
				if callee := call.Call.StaticCallee(); callee != nil {
					mc, _ := call.Call.Value.(*ssa.MakeClosure)
					l.sites[callee] = append(l.sites[callee], callSite{fn: fn, ins: call, mc: mc})
				} else if _, ok := call.Call.Value.(*ssa.Builtin); !ok {
					if f, mc := closureOf(call.Call.Value); f != nil {
						l.sites[f] = append(l.sites[f], callSite{fn: fn, ins: call, mc: mc})
					}
				}
			}
			for _, op := range ins.Operands(opBuf[:0]) {
				if isCall && l.callsInPlace(call, *op) {
					l.sites[funcOf(*op)] = append(l.sites[funcOf(*op)], callSite{fn: fn, ins: call, handed: true})
					continue
				}
				switch f := (*op).(type) {
				case *ssa.Function:
					if _, ok := ins.(*ssa.MakeClosure); !ok && !(isCall && call.Call.Value == ssa.Value(f) && !usedAsArg(call, f, -1)) {
						loose[f] = true
					}
				case *ssa.MakeClosure:
					if !(isCall && call.Call.Value == ssa.Value(f) && !usedAsArg(call, f, -1)) && !onlyCalledVariable(ins, f) {
						loose[f.Fn.(*ssa.Function)] = true
					}
				}
			}
		})
	}
	for fn := range l.sites {
		obj, ok := fn.Object().(*types.Func)
		if loose[fn] || ok && (obj.Exported() || invoked[obj.Name()]) {
			delete(l.sites, fn)
		}
	}
}

// callsInPlace reports whether v is a function that call is given and only calls before it returns: the body of a
// range over a function, or an argument for a parameter that is called and not kept.
func (l *elemLocks) callsInPlace(call *ssa.Call, v ssa.Value) bool {
	f := funcOf(v)
	if f == nil || call.Call.IsInvoke() || call.Call.Value == v {
		return false
	}
	if f.Synthetic == "range-over-func yield" {
		return true
	}
	callee := call.Call.StaticCallee()
	if callee == nil {
		return false
	}
	if _, isSpawn := l.st.spawnOf(call.Parent(), call); isSpawn {
		return false
	}
	sum := l.st.summary(callee)
	for i, a := range call.Call.Args {
		if a == v && !sum.syncCalls(i) {
			return false
		}
	}
	return true
}

// closureOf returns the closure that v is read from the variable of.
func closureOf(v ssa.Value) (*ssa.Function, *ssa.MakeClosure) {
	load, ok := v.(*ssa.UnOp)
	if !ok {
		return nil, nil
	}
	switch cell := load.X.(type) {
	case *ssa.Alloc:
		for _, r := range *cell.Referrers() {
			if s, ok := r.(*ssa.Store); ok && s.Addr == cell {
				if mc, ok := s.Val.(*ssa.MakeClosure); ok && onlyCalledVariable(s, mc) {
					return mc.Fn.(*ssa.Function), mc
				}
			}
		}
	}
	return nil, nil
}

// onlyCalledVariable reports whether ins gives the closure mc to a local variable that holds nothing else and is
// only called, in the function around it and in mc itself:
//
//	var visit func(k string)
//	visit = func(k string) { ... visit(d) ... }
func onlyCalledVariable(ins ssa.Instruction, mc *ssa.MakeClosure) bool {
	s, ok := ins.(*ssa.Store)
	if !ok || s.Val != ssa.Value(mc) {
		return false
	}
	cell, ok := s.Addr.(*ssa.Alloc)
	if !ok {
		return false
	}
	onlyCalled := func(ref ssa.Instruction) bool {
		load, ok := ref.(*ssa.UnOp)
		if !ok || load.Referrers() == nil {
			return false
		}
		for _, r := range *load.Referrers() {
			c, ok := r.(*ssa.Call)
			if !ok || c.Call.Value != ssa.Value(load) || usedAsArg(c, load, -1) {
				return false
			}
		}
		return true
	}
	for _, ref := range *cell.Referrers() {
		switch x := ref.(type) {
		case *ssa.DebugRef:
		case *ssa.Store:
			if x != s {
				return false
			}
		case *ssa.MakeClosure:
			if x != mc {
				return false
			}
			for i, b := range mc.Bindings {
				if b != ssa.Value(cell) {
					continue
				}
				for _, r := range *mc.Fn.(*ssa.Function).FreeVars[i].Referrers() {
					if _, ok := r.(*ssa.DebugRef); !ok && !onlyCalled(r) {
						return false
					}
				}
			}
		default:
			if !onlyCalled(ref) {
				return false
			}
		}
	}
	return true
}
