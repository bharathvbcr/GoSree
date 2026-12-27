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
// This is for elements only. A write to the memory of the variable itself is reported with a lock held too: the
// directive is what says that the lock is meant for it.

// elemWrite is a write at ins, in fn, to an element of a map: addr is what is written, or the argument of the call
// that writes it.
type elemWrite struct {
	origin ssautil.GlobalOrigin
	addr   ssa.Value
	ins    ssa.Instruction
	fn     *ssa.Function
}

// elemLock is a mutex held at a write: the package variable g, or a field of it, or the field own of the object
// that is written.
type elemLock struct {
	g     *ssa.Global
	steps string
	own   *types.Var
}

// dropLockedElemWrites takes the writes out of globalWrites and foreignWrites that need no report, for each variable
// all of them or none.
func (st *state) dropLockedElemWrites() {
	own, foreign := &writeGroups{}, &writeGroups{}
	for _, w := range st.elemWrites {
		own.add(w)
	}
	if slices.ContainsFunc(st.foreignWrites, foreignWrite.ofElem) {
		quiet := st.quietFuncs(st.globalFns)
		st.foreignWrites = slices.DeleteFunc(st.foreignWrites, func(w foreignWrite) bool { return quiet.at(w.fn, w.ins) })
		for _, w := range st.foreignWrites {
			if w.ofElem() {
				foreign.add(elemWrite{w.origin, w.addr, w.ins, w.fn})
			}
		}
	}
	if len(own.order)+len(foreign.order) == 0 || !st.hasLockOps(st.globalFns) {
		return
	}
	l := &elemLocks{
		st: st, gs: st.ensureGuardSummaries(st.globalFns), test: &quietFuncs{st: st},
		fns: map[*ssa.Function]*lockedFunc{}, entry: map[*ssa.Function]lockset{}, inside: map[*ssa.Function]bool{},
	}
	locked := map[ssautil.GlobalOrigin]bool{}
	var dropped []elemWrite
	for _, o := range own.order {
		g, ws := o.Global, own.writes[o]
		v, ok := g.Object().(*types.Var)
		if !ok || len(ws) != len(st.globalWrites[g]) || st.ix.Muted(v.Pos(), GlobalUse) || st.ix.IsFrozenVar(v) || !l.lockedAlike(ws) {
			continue
		}
		locked[o] = true
		dropped = append(dropped, ws...)
		delete(st.globalWrites, g)
	}
	for _, o := range foreign.order {
		if ws := foreign.writes[o]; l.lockedAlike(ws) {
			locked[o] = true
			dropped = append(dropped, ws...)
		}
	}
	st.foreignWrites = slices.DeleteFunc(st.foreignWrites, func(w foreignWrite) bool { return locked[w.origin] })
	// The walk ended at the first variable (writtenOrigins). p := m[k]; if p == nil { p = def }; p.n++ also writes def.
	for _, w := range dropped {
		rest, _ := st.originsUpTo(w.addr, w.ins, func(o ssautil.GlobalOrigin) bool { return !locked[o] && st.openOrigin(o) })
		for _, o := range rest {
			switch {
			case locked[o] || !st.openOrigin(o):
			case o.Global == nil || o.Global.Pkg != st.ssa.Pkg:
				st.foreignWrites = append(st.foreignWrites, foreignWrite{origin: o, ins: w.ins, fn: w.fn, addr: w.addr})
			default:
				if pos := posOf(w.ins, w.ins); !slices.Contains(st.globalWrites[o.Global], pos) {
					st.globalWrites[o.Global] = append(st.globalWrites[o.Global], pos)
				}
			}
		}
	}
}

// writeGroups are writes by what they are to, in the order of the first of each.
type writeGroups struct {
	order  []ssautil.GlobalOrigin
	writes map[ssautil.GlobalOrigin][]elemWrite
}

func (g *writeGroups) add(w elemWrite) {
	if g.writes == nil {
		g.writes = map[ssautil.GlobalOrigin][]elemWrite{}
	}
	if g.writes[w.origin] == nil {
		g.order = append(g.order, w.origin)
	}
	g.writes[w.origin] = append(g.writes[w.origin], w)
}

// ofElem reports whether w may be a write to an element of a map. What a function of another package returns may be one.
func (w foreignWrite) ofElem() bool { return w.origin.Elem || w.origin.Getter != nil }

type elemLocks struct {
	st     *state
	gs     *guardState
	test   *quietFuncs // for inTest
	uses   *memoryUses
	fns    map[*ssa.Function]*lockedFunc
	sites  map[*ssa.Function][]callSite // the calls of a function, or nil for one that may be called elsewhere
	entry  map[*ssa.Function]lockset
	inside map[*ssa.Function]bool
}

// lockedFunc is what one function locks.
type lockedFunc struct {
	before   map[ssa.Instruction]lockset
	deferred map[guardPath]*ssa.Defer // the only operation on the mutex, a deferred Unlock or RUnlock
}

// memoryUses are the places in the package, but for initialisation and tests, where a field or a package variable is
// named, or a struct with the field is loaded as a whole.
type memoryUses struct {
	fields  map[*types.Var][]ssa.Instruction
	globals map[*ssa.Global][]ssa.Instruction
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
		fields[f] = true
	}
	return slices.ContainsFunc(common, func(k elemLock) bool {
		if fields[nil] && (k.own != nil || !l.elemsHeld(k, ws[0].origin.Global)) {
			return false
		}
		return l.fieldsHeld(k, fields)
	})
}

// locksAt lists the mutexes held for writing at w.
func (l *elemLocks) locksAt(w elemWrite) []elemLock {
	var out []elemLock
	objs := objectsOf(w.addr)
	for p, m := range l.heldAt(w.ins) {
		if m != lockWrite {
			continue
		}
		if g, ok := p.root.(*ssa.Global); ok {
			if w.origin.Getter == nil {
				out = append(out, elemLock{g: g, steps: p.steps})
			}
		} else if own := ownMutex(p, objs); own != nil {
			out = append(out, elemLock{own: own})
		}
	}
	return out
}

func (l *elemLocks) holds(k elemLock, ins ssa.Instruction, objs []guardPath) bool {
	held := l.heldAt(ins)
	if k.g != nil {
		return held[guardPath{k.g, k.steps}] != 0
	}
	for p := range held {
		if ownMutex(p, objs) == k.own {
			return true
		}
	}
	return false
}

// objectsOf returns the paths of the objects that v is in, up to where it came out of a map or a call.
func objectsOf(v ssa.Value) []guardPath {
	var out []guardPath
	for {
		if p, ok := pathOf(v); ok {
			out = append(out, p)
			v = p.root
		}
		switch x := v.(type) {
		case *ssa.FieldAddr:
			v = x.X
		case *ssa.IndexAddr:
			v = x.X
		case *ssa.UnOp:
			v = x.X
		case *ssa.Slice:
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		default:
			return out
		}
	}
}

// ownMutex returns the mutex p if it is a field of an object that one of objs is in.
func ownMutex(p guardPath, objs []guardPath) *types.Var {
	object := p.steps[:strings.LastIndexByte(p.steps, '*')+1]
	switch root := p.root.(type) {
	case *ssa.Global:
		return nil
	case *ssa.Alloc, *ssa.FreeVar:
		// The root is a variable here, which has to hold a pointer to the object.
		if t, ok := root.Type().Underlying().(*types.Pointer); !ok || object == "" || !isPointer(t.Elem()) {
			return nil
		}
	}
	for _, o := range objs {
		if o.root == p.root && strings.HasPrefix(o.steps, object) {
			return fieldAt(p)
		}
	}
	return nil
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

// writtenField returns the field of the element that w writes, or writes memory of, or nil if it is not one.
func writtenField(w elemWrite) *types.Var {
	if _, ok := writeOf(w.ins); !ok {
		return nil // a call that writes its argument
	}
	for v := w.addr; ; {
		switch x := v.(type) {
		case *ssa.FieldAddr:
			return fieldVar(x)
		case *ssa.IndexAddr:
			v = x.X
		case *ssa.UnOp:
			v = x.X
		case *ssa.Slice:
			v = x.X
		case *ssa.ChangeType:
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
				if !isNew(x.X) && !l.usesHeld(k, x, objectsOf(x), map[ssa.Value]bool{}) {
					return false
				}
			case *ssa.UnOp:
				if !isNew(x.X) && !l.holds(k, x, objectsOf(x)) {
					return false
				}
			}
		}
	}
	return true
}

// elemsHeld reports whether k is held wherever the package uses g and what is reached from it.
func (l *elemLocks) elemsHeld(k elemLock, g *ssa.Global) bool {
	if g == nil {
		return false
	}
	for _, ins := range l.memoryUses().globals[g] {
		if !l.useHeld(k, g, ins, nil, map[ssa.Value]bool{}) {
			return false
		}
	}
	return true
}

func (l *elemLocks) memoryUses() *memoryUses {
	if l.uses != nil {
		return l.uses
	}
	u := &memoryUses{fields: map[*types.Var][]ssa.Instruction{}, globals: map[*ssa.Global][]ssa.Instruction{}}
	l.uses = u
	var opBuf [8]*ssa.Value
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
				if s, ok := x.Type().Underlying().(*types.Struct); ok {
					for f := range s.Fields() {
						u.fields[f.Origin()] = append(u.fields[f.Origin()], x)
					}
				}
			}
			for _, op := range ins.Operands(opBuf[:0]) {
				if g, ok := (*op).(*ssa.Global); ok {
					u.globals[g] = append(u.globals[g], ins)
				}
			}
		})
	}
	return u
}

func isNew(v ssa.Value) bool {
	for {
		switch x := v.(type) {
		case *ssa.Alloc:
			return true
		case *ssa.FieldAddr:
			v = x.X
		default:
			return false
		}
	}
}

// usesHeld reports whether k is held at every use of v, an address or memory of an element, and of what is read
// through it, and v goes nowhere where that is not seen.
func (l *elemLocks) usesHeld(k elemLock, v ssa.Value, objs []guardPath, seen map[ssa.Value]bool) bool {
	if seen[v] {
		return true
	}
	seen[v] = true
	if v.Referrers() == nil {
		return false
	}
	for _, ref := range *v.Referrers() {
		if !l.useHeld(k, v, ref, objs, seen) {
			return false
		}
	}
	return true
}

func (l *elemLocks) useHeld(k elemLock, v ssa.Value, ref ssa.Instruction, objs []guardPath, seen map[ssa.Value]bool) bool {
	switch x := ref.(type) {
	case *ssa.DebugRef:
		return true
	case *ssa.FieldAddr, *ssa.IndexAddr, *ssa.Phi, *ssa.ChangeType, *ssa.Slice, *ssa.Extract:
		r := x.(ssa.Value) // computes an address, and reads nothing
		return leadsNowhere(r.Type()) || l.usesHeld(k, r, objs, seen)
	case *ssa.UnOp, *ssa.Lookup, *ssa.Range, *ssa.Next, *ssa.Field, *ssa.Index:
		if !l.holds(k, ref, objs) {
			return false
		}
		r := x.(ssa.Value)
		return leadsNowhere(r.Type()) || l.usesHeld(k, r, objs, seen)
	case *ssa.BinOp:
		return true
	case *ssa.Store:
		return x.Addr == v && x.Val != v && l.holds(k, ref, objs)
	case *ssa.MapUpdate:
		return x.Map == v && x.Value != v && l.holds(k, ref, objs)
	case *ssa.Call:
		return l.holds(k, ref, objs)
	}
	return false
}

// leadsNowhere reports whether a value of type t is a copy that no memory is reached from.
func leadsNowhere(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Kind() != types.UnsafePointer
}

// heldAt is what is held at ins: what fn locked (locksOf), what its callers hold, and what a deferred call unlocks. An
// Unlock of a mutex that is not locked ends the program, so a function that got c locked from another one and starts
// with defer c.mu.Unlock() has it.
func (l *elemLocks) heldAt(ins ssa.Instruction) lockset {
	f := l.lockedFunc(ins.Parent())
	out := f.before[ins].clone()
	for p, m := range l.heldAtEntry(ins.Parent()) {
		out[p] = max(out[p], m)
	}
	for p, d := range f.deferred {
		if ssautil.Dominates(d, ins) {
			m := lockRead
			if callee := d.Call.StaticCallee(); callee != nil && callee.Name() == "Unlock" {
				m = lockWrite
			}
			out[p] = max(out[p], m)
		}
	}
	return out
}

// lockedFunc walks fn as state.locksOf does, but a package mutex that no function unlocks for another one (soleNamed)
// stays held across every call.
func (l *elemLocks) lockedFunc(fn *ssa.Function) *lockedFunc {
	if f, ok := l.fns[fn]; ok {
		return f
	}
	f := &lockedFunc{deferred: map[guardPath]*ssa.Defer{}}
	f.before = l.st.flowBy(fn, l.st.entryLocks(l.gs, fn), func(s lockset, ins ssa.Instruction) {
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
	ops := map[guardPath]int{}
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		c, ok := ins.(ssa.CallInstruction)
		if !ok {
			return
		}
		kind, recv := lockOp(c.Common())
		if kind == 0 {
			return
		}
		if p, ok := pathOf(recv); ok {
			ops[p]++
			if d, ok := ins.(*ssa.Defer); ok && kind == opUnlock {
				f.deferred[p] = d
			}
		}
	})
	maps.DeleteFunc(f.deferred, func(p guardPath, _ *ssa.Defer) bool { return ops[p] != 1 })
	l.fns[fn] = f
	return f
}

func (l *elemLocks) keeps(p guardPath) bool {
	g, ok := p.root.(*ssa.Global)
	return ok && l.st.mutexUses(l.gs).soleNamed(g, p.steps)
}

// heldAtEntry is what is held at every call of fn, if all of them are seen, and is not unlocked in fn.
func (l *elemLocks) heldAtEntry(fn *ssa.Function) lockset {
	if s, ok := l.entry[fn]; ok {
		return s
	}
	if l.sites == nil {
		l.findSites()
	}
	const deepest = 8
	sites := l.sites[fn]
	if len(sites) == 0 || len(l.inside) >= deepest {
		return lockset{}
	}
	l.inside[fn] = true
	defer delete(l.inside, fn)
	var held lockset
	for _, s := range sites {
		if l.inside[s.fn] {
			if s.fn == fn && len(l.inside) == 1 {
				continue // a call of itself holds what it was called with
			}
			return lockset{}
		}
		held = meet(held, l.passedOn(s, fn))
	}
	if held == nil {
		held = lockset{}
	}
	for p := range held {
		for _, r := range l.gs.releases[fn] {
			var root ssa.Value
			switch {
			case r.global != nil:
				root = r.global
			case r.param >= 0:
				root = fn.Params[r.param]
			case r.free >= 0:
				root = fn.FreeVars[r.free]
			}
			if root == p.root && (p.steps == r.steps || r.prefix && hasStepPrefix(p.steps, r.steps)) {
				delete(held, p)
			}
		}
	}
	if len(l.inside) == 1 {
		l.entry[fn] = held
	}
	return held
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
