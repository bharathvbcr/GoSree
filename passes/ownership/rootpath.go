package ownership

import (
	"fmt"
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/types/typeutil"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// The walk back from an access to the memory it reaches (rootWalk) carries the access path: the
// steps from the value the walk is at to the memory accessed. A new struct that holds shared memory
// in one field is itself new, and so are its other fields:
//
//	st := &state{srv: h.srv, seen: map[string]bool{}}
//	st.seen["a"] = true // the request's own map
//	st.srv.name = "x"   // shared
//
// Both accesses start at the same new struct. Their paths differ in the field, so the first ends at
// the new map and the second goes on into h.srv.

type stepKind byte

const (
	stepFieldAddr stepKind = 'F' // the address of a field of what a pointer points to
	stepElemAddr  stepKind = 'E' // the address of an element of an array or slice
	stepField     stepKind = 'f' // a field of a struct value
	stepElem      stepKind = 'e' // an element of an array value
	stepLoad      stepKind = '*' // the value at an address
	stepMapValue  stepKind = 'M' // a value in a map
	stepMapKey    stepKind = 'K' // a key of a map
	stepSome      stepKind = '?' // a load of some value of type t in it: a callee's summary does not say from where
)

// accessPath is a list of steps, first step first. Lists share their tails: a walk only prepends.
//
// A path keeps its first rootWalkLoads loads and rootWalkSteps steps, and what comes after them is
// dropped, so a walk round a loop over a linked structure, or through a recursive function, meets
// finitely many paths. A shared root is found whatever the path is, unless only a part of it is shared
// (sharedPart) and the path was cut before it says which. A path cut short ends early inside new memory,
// which is then taken for all that was accessed: more than rootWalkLoads new containers inside each
// other hide the shared memory in the innermost.
type accessPath struct {
	kind  stepKind
	field int
	t     types.Type // the value a loading step yields
	next  *accessPath
	loads int
	steps int
	id    pathID // see pathIDs.of; 0 when not numbered yet
}

// pathID stands for an access path in the keys of what a rootWalk keeps. The empty path is 0.
type pathID int

// pathIDs numbers the paths of one rootWalk. Two paths have the same number when they take the same
// steps and load values of the same types. The types count: a callee's summary does not say which
// field a link goes through, so where a step of kind stepSome leads depends on its type.
type pathIDs struct {
	paths map[pathStep]pathID
	types typeutil.Map
	known map[types.Type]int // types by identity of the object, to hash each once
}

type pathStep struct {
	kind  stepKind
	field int
	t     int // the number of the type, 0 when it is not known
	next  pathID
}

func (ids *pathIDs) of(p *accessPath) pathID {
	if p == nil {
		return 0
	}
	if p.id == 0 {
		s := pathStep{p.kind, p.field, ids.typeID(p.t), ids.of(p.next)}
		id, ok := ids.paths[s]
		if !ok {
			id = pathID(len(ids.paths) + 1)
			ids.paths[s] = id
		}
		p.id = id
	}
	return p.id
}

func (ids *pathIDs) typeID(t types.Type) int {
	if t == nil {
		return 0
	}
	id, ok := ids.known[t]
	if !ok {
		if id, ok = ids.types.At(t).(int); !ok {
			id = ids.types.Len() + 1
			ids.types.Set(t, id)
		}
		ids.known[t] = id
	}
	return id
}

func (p *accessPath) loadCount() int {
	if p == nil {
		return 0
	}
	return p.loads
}

func (p *accessPath) is(k stepKind) bool { return p != nil && p.kind == k }

func (k stepKind) loading() bool {
	return k == stepLoad || k == stepMapValue || k == stepMapKey || k == stepSome
}

// before returns the path that takes step k first and then p.
func (p *accessPath) before(k stepKind, field int, t types.Type) *accessPath {
	loads, steps := rootWalkLoads, rootWalkSteps-1
	if k.loading() {
		loads--
	}
	p = p.first(loads, steps)
	n := &accessPath{kind: k, field: field, t: t, next: p, loads: p.loadCount(), steps: 1}
	if p != nil {
		n.steps += p.steps
	}
	if k.loading() {
		n.loads++
	}
	return n
}

// first returns the start of p, up to the given numbers of loads and steps.
func (p *accessPath) first(loads, steps int) *accessPath {
	if p == nil || (p.loads <= loads && p.steps <= steps) {
		return p
	}
	if steps == 0 || (p.kind.loading() && loads == 0) {
		return nil
	}
	if p.kind.loading() {
		loads--
	}
	return p.next.first(loads, steps-1).before(p.kind, p.field, p.t)
}

// beforeLoad returns the path from an address to what p reaches in the value of type t loaded from
// it. Selecting a field of a loaded struct is loading that field, so the selections go first.
func (p *accessPath) beforeLoad(t types.Type) *accessPath {
	var sel []*accessPath
	switch t.Underlying().(type) {
	case *types.Struct, *types.Array:
		for p.is(stepField) || p.is(stepElem) {
			sel = append(sel, p)
			p = p.next
		}
	}
	p = p.before(stepLoad, 0, t)
	for _, s := range slices.Backward(sel) {
		if s.kind == stepField {
			p = p.before(stepFieldAddr, s.field, nil)
		} else {
			p = p.before(stepElemAddr, 0, nil)
		}
	}
	return p
}

// splitAddr returns the leading address steps of p and what follows them.
func (p *accessPath) splitAddr() (addr []*accessPath, rest *accessPath) {
	for p.is(stepFieldAddr) || p.is(stepElemAddr) {
		addr = append(addr, p)
		p = p.next
	}
	return addr, p
}

// afterLoads drops the first n loads of p, and what comes before them. t is the value the last of
// them yields, and ok is false when p has fewer.
func (p *accessPath) afterLoads(n int) (rest *accessPath, t types.Type, ok bool) {
	for ; n > 0; n-- {
		for p != nil && !p.kind.loading() {
			p = p.next
		}
		if p == nil {
			return nil, nil, false
		}
		t, p = p.t, p.next
	}
	return p, t, true
}

// selected drops the fields and elements that p first selects of a value of type t, and returns the type
// of what they lead to: nil when that is still made of parts, and p does not say which.
func (p *accessPath) selected(t types.Type) (rest *accessPath, part types.Type) {
	for ; p.is(stepField) || p.is(stepElem); p = p.next {
		switch u := t.Underlying().(type) {
		case *types.Struct:
			t = u.Field(p.field).Type()
		case *types.Array:
			t = u.Elem()
		}
	}
	if composite(t) {
		t = nil
	}
	return p, t
}

// paramPath is a parameter that memory asked about in a function leads back to, and the path from it.
// The free variables of a closure are counted on after its parameters.
type paramPath struct {
	param int
	path  *accessPath
}

type pathVisit struct {
	v    ssa.Value
	path pathID
	by   ssa.Instruction
}

// pathWalk is one walk. at is asked about every value visited; done ends the walk there and stop
// ends all of it.
type pathWalk struct {
	w      *rootWalk
	at     func(v ssa.Value, p *accessPath) (done, stop bool)
	been   *walked
	clear  *walked        // what earlier walks with the same at found nothing behind; may be nil
	visits int            // the values this walk added to been
	below  []*resultQuery // the questions it asked
	cut    bool           // it stopped on rootWalkBudget or rootSolveBudget
	halted bool           // at said stop
}

// walked is where walks in one function have been, and the questions they asked. In a clear one the
// values say whether a walk was cut on the way.
type walked struct {
	seen  map[pathVisit]bool
	asked map[askedAt]bool
}

func newWalked() *walked {
	return &walked{map[pathVisit]bool{}, map[askedAt]bool{}}
}

// askedAt is a question and the call or closure it was asked at. What a walk does with an answer
// depends on these two alone, so it asks once.
type askedAt struct {
	key  resultKey
	site ssa.Instruction
}

func (w *rootWalk) newWalk(at func(v ssa.Value, p *accessPath) (done, stop bool)) *pathWalk {
	return &pathWalk{w: w, at: at, been: newWalked()}
}

// visit records that the walk is at k and reports whether it goes on from there.
func (pw *pathWalk) visit(k pathVisit) bool {
	if pw.been.seen[k] {
		return false
	}
	if pw.clear != nil {
		if cut, ok := pw.clear.seen[k]; ok {
			pw.cut = pw.cut || cut
			return false
		}
	}
	if !pw.step() {
		return false
	}
	if pw.visits >= rootWalkBudget {
		pw.cut = true
		return false
	}
	pw.visits++
	pw.been.seen[k] = true
	return true
}

// asks is visit for a question.
func (pw *pathWalk) asks(a askedAt) bool {
	if pw.halted || pw.been.asked[a] {
		return false
	}
	if pw.clear != nil {
		if cut, ok := pw.clear.asked[a]; ok {
			pw.cut = pw.cut || cut
			return false
		}
	}
	pw.been.asked[a] = true
	return true
}

// step counts one step of the walk that was begun last and reports whether it may go on.
func (pw *pathWalk) step() bool {
	pw.w.steps++
	pw.w.total++
	if pw.w.steps > rootSolveBudget {
		pw.cut, pw.w.spent = true, true
		return false
	}
	return true
}

// walk goes on from v. by is the instruction the walk read the memory v leads to with, nil when it
// is not known: what was overwritten before by runs is not what it read (overwritten).
func (pw *pathWalk) walk(v ssa.Value, p *accessPath, by ssa.Instruction) (stop bool) {
	for {
		if v == nil {
			return false
		}
		done, stop := pw.at(v, p)
		if done || stop {
			return stop
		}
		if !pw.visit(pathVisit{v, pw.w.ids.of(p), by}) {
			return false
		}
		if !derived(v) {
			if pw.through(v, p, by) {
				return true
			}
			// What a new object held where p reads does not count once it was replaced. The object
			// itself may still be shared.
			if want, rest := p.splitAddr(); len(want) > 0 && rest.is(stepLoad) && replaced(v, v, want, by) {
				p = p.first(0, len(want))
			}
		}
		if p.is(stepSome) && composite(v.Type()) {
			// A struct is not memory itself: the load is from what one of its fields points to.
			for _, part := range valueParts(v.Type()) {
				if pw.walk(v, part.then(p), by) {
					return true
				}
			}
			return false
		}
		switch x := v.(type) {
		case *ssa.FieldAddr:
			v, p = x.X, p.before(stepFieldAddr, x.Field, nil)
		case *ssa.IndexAddr:
			v, p = x.X, p.before(stepElemAddr, 0, nil)
		case *ssa.Field:
			v, p = x.X, p.before(stepField, x.Field, nil)
		case *ssa.Index:
			v, p = x.X, p.before(stepElem, 0, nil)
		case *ssa.Lookup:
			v, p = x.X, p.before(stepMapValue, 0, mapElem(x.X.Type()))
		case *ssa.Extract:
			switch t := x.Tuple.(type) {
			case *ssa.Call:
				return pw.callResult(t, x.Index, p)
			case *ssa.Next:
				r, ok := t.Iter.(*ssa.Range)
				if !ok || t.IsString {
					return false
				}
				kind := stepMapKey
				if x.Index == 2 {
					kind = stepMapValue
				}
				v, p = r.X, p.before(kind, 0, x.Type())
			default:
				v = x.Tuple
			}
		case *ssa.Slice:
			v = x.X
		case *ssa.SliceToArrayPointer:
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		case *ssa.Convert:
			if convertCopies(x.X.Type(), x.Type()) {
				return false
			}
			v = x.X
		case *ssa.MultiConvert:
			if convertCopies(x.X.Type(), x.Type()) {
				return false
			}
			v = x.X
		case *ssa.MakeInterface:
			v = x.X
		case *ssa.ChangeInterface:
			v = x.X
		case *ssa.TypeAssert:
			v = x.X
		case *ssa.UnOp:
			if x.Op != token.MUL {
				return false
			}
			v, p, by = x.X, p.beforeLoad(x.Type()), x
		case *ssa.Call:
			if b, ok := x.Call.Value.(*ssa.Builtin); ok {
				return pw.builtin(b.Name(), x.Call.Args, p, by)
			}
			if x.Call.Signature().Results().Len() != 1 {
				return false // a tuple is not memory; its elements are reached through Extract
			}
			return pw.callResult(x, 0, p)
		case *ssa.Phi:
			for _, e := range x.Edges {
				if pw.walk(e, p, by) {
					return true
				}
			}
			return false
		default:
			return false
		}
	}
}

// convertCopies reports whether a conversion makes new memory: one between a string and a slice of bytes or
// runes does. Where a type parameter may be both, or neither, the memory may be the same.
func convertCopies(from, to types.Type) bool {
	return isStringType(from) && isSliceType(to) || isSliceType(from) && isStringType(to)
}

func isStringType(t types.Type) bool {
	return everyTerm(t, func(t types.Type) bool {
		b, ok := t.(*types.Basic)
		return ok && b.Info()&types.IsString != 0
	})
}

func isSliceType(t types.Type) bool {
	return everyTerm(t, func(t types.Type) bool {
		_, ok := t.(*types.Slice)
		return ok
	})
}

// everyTerm reports whether is holds for the underlying type of t, and for a type parameter for that of
// each type in its constraint.
func everyTerm(t types.Type, is func(types.Type) bool) bool {
	tp, ok := types.Unalias(t).(*types.TypeParam)
	if !ok {
		return is(t.Underlying())
	}
	return constrained(tp.Constraint(), is)
}

// constrained reports whether some part of constraint t that every type must meet has only types is holds
// for.
func constrained(t types.Type, is func(types.Type) bool) bool {
	switch u := t.Underlying().(type) {
	case *types.Interface:
		for e := range u.EmbeddedTypes() {
			if constrained(e, is) {
				return true
			}
		}
		return false
	case *types.Union:
		for term := range u.Terms() {
			if !constrained(term.Type(), is) {
				return false
			}
		}
		return u.Len() > 0
	}
	return is(t.Underlying())
}

// derived reports whether v only names a place in the memory of its operand: a store through it is
// found from the operand.
func derived(v ssa.Value) bool {
	switch v.(type) {
	case *ssa.FieldAddr, *ssa.IndexAddr, *ssa.Slice, *ssa.Field, *ssa.Index:
		return true
	}
	return false
}

// through goes on into what this function, or one it hands v to, puts in the memory v leads to,
// where p reads.
func (pw *pathWalk) through(v ssa.Value, p *accessPath, by ssa.Instruction) bool {
	if p.loadCount() == 0 {
		return false
	}
	switch v.Type().Underlying().(type) {
	case *types.Map:
		return pw.inMap(v, p, by)
	case *types.Pointer, *types.Slice:
		return pw.stored(v, v, nil, p, by)
	}
	return false
}

func mapElem(t types.Type) types.Type {
	if m, ok := t.Underlying().(*types.Map); ok {
		return m.Elem()
	}
	return nil
}

// stored goes on into the values stored where p reads in the memory mem points to. base is an
// address in that memory and under the steps that lead to it. A path with no load is about the
// memory itself.
func (pw *pathWalk) stored(mem, base ssa.Value, under []*accessPath, p *accessPath, by ssa.Instruction) bool {
	want, rest := p.splitAddr()
	some := len(want) == 0 && rest.is(stepSome)
	if base.Referrers() == nil || (!rest.is(stepLoad) && !some) || !pw.step() {
		return false
	}
	for _, ref := range *base.Referrers() {
		switch r := ref.(type) {
		case *ssa.Store:
			if r.Addr != base {
				continue
			}
			if some {
				if pw.walkSome(r.Val, rest, r) {
					return true
				}
				continue
			}
			if q, ok := inStored(under, want, rest.next); ok && !overwritten(r, mem, under, want, by) && pw.walk(r.Val, q, r) {
				return true
			}
		case *ssa.UnOp:
			// A pointer or map read from there and written through: r.byName[k] = v.
			if r.Op != token.MUL {
				continue
			}
			q := rest.next
			if !some {
				var ok bool
				if q, ok = inStored(under, want, q); !ok {
					continue
				}
			}
			if pw.through(r, q, by) {
				return true
			}
		case *ssa.MakeClosure:
			if q, ok := pw.under(under, want, p, some); ok && pw.closureStores(r, base, q) {
				return true
			}
		case *ssa.FieldAddr:
			if r.X == base && (some || onWay(under, want, stepFieldAddr, r.Field)) && pw.stored(mem, r, append(slices.Clip(under), &accessPath{kind: stepFieldAddr, field: r.Field}), p, by) {
				return true
			}
		case *ssa.IndexAddr:
			if r.X == base && (some || onWay(under, want, stepElemAddr, 0)) && pw.stored(mem, r, append(slices.Clip(under), &accessPath{kind: stepElemAddr}), p, by) {
				return true
			}
		case *ssa.Call:
			q, ok := pw.under(under, want, p, some)
			if !ok {
				continue
			}
			// copy(base, src) puts the elements of src in base.
			if b, ok := r.Call.Value.(*ssa.Builtin); ok {
				if b.Name() == "copy" && r.Call.Args[0] == base && r.Call.Args[1] != base && pw.walk(r.Call.Args[1], q, r) {
					return true
				}
				continue
			}
			if pw.calleeStores(r, base, q) {
				return true
			}
		case *ssa.Slice:
			if r.X == base && pw.stored(mem, r, under, p, by) {
				return true
			}
		}
	}
	return false
}

// onWay reports whether the address step that follows under on the way want is the one given: what is
// stored at another is not what a read at want reads.
func onWay(under, want []*accessPath, kind stepKind, field int) bool {
	return len(under) < len(want) && want[len(under)].kind == kind && want[len(under)].field == field
}

// under returns the path from an address at steps at to what p, which starts with the address steps
// want, reads. ok is false when p does not go through that address.
func (pw *pathWalk) under(at, want []*accessPath, p *accessPath, some bool) (q *accessPath, ok bool) {
	if some {
		return p, true
	}
	if _, ok := inStored(at, want, nil); !ok {
		return nil, false
	}
	for range at {
		p = p.next
	}
	return p, true
}

// walkSome goes on from val, or from the pointers and the like in it when it is a struct or an array,
// for a path whose first step loads some value of type some.t.
func (pw *pathWalk) walkSome(val ssa.Value, some *accessPath, by ssa.Instruction) bool {
	if some.t != nil && sameMemoryType(val.Type(), some.t) && !(composite(val.Type()) && types.IsInterface(some.t)) {
		return pw.walk(val, some.next, by)
	}
	for _, part := range valueParts(val.Type()) {
		if !sameMemoryType(part.t, some.t) {
			continue
		}
		if pw.walk(val, part.then(some.next), by) {
			return true
		}
	}
	return false
}

// calleeStores goes on into what the function called at call, whose body is here, stores where p
// reads in the memory its argument base points to.
func (pw *pathWalk) calleeStores(call *ssa.Call, base ssa.Value, p *accessPath) bool {
	callee := call.Call.StaticCallee()
	if callee == nil || len(callee.Blocks) == 0 {
		return false
	}
	for i, a := range call.Call.Args {
		if a == base && i < len(callee.Params) && pw.ask(callee, callee.Params[i], 0, p, call, func(r paramPath) bool {
			return pw.walk(passedAt(call, callee, r.param), r.path, call)
		}) {
			return true
		}
	}
	return false
}

// closureStores is calleeStores for the memory of a variable that closure mc captures. A value the
// closure takes from a parameter is looked up where this function calls it.
func (pw *pathWalk) closureStores(mc *ssa.MakeClosure, base ssa.Value, p *accessPath) bool {
	fn := mc.Fn.(*ssa.Function)
	for i, b := range mc.Bindings {
		if b == base && i < len(fn.FreeVars) && pw.ask(fn, fn.FreeVars[i], 0, p, mc, func(r paramPath) bool {
			if j := r.param - len(fn.Params); j >= 0 {
				return pw.walk(mc.Bindings[j], r.path, nil)
			}
			for _, ref := range *mc.Referrers() {
				if call, ok := ref.(*ssa.Call); ok && call.Call.Value == mc && pw.walk(passedAt(call, fn, r.param), r.path, call) {
					return true
				}
			}
			return false
		}) {
			return true
		}
	}
	return false
}

// passedAt returns what call gives callee for parameter i, or for the captured variables after them.
func passedAt(call *ssa.Call, callee *ssa.Function, i int) ssa.Value {
	if i < len(callee.Params) {
		if i < len(call.Call.Args) {
			return call.Call.Args[i]
		}
		return nil
	}
	if mc, ok := call.Call.Value.(*ssa.MakeClosure); ok {
		return mc.Bindings[i-len(callee.Params)]
	}
	return nil
}

// inStored returns the path from a value stored at address steps at to what a read at address steps
// want, followed by rest, reaches. ok is false when the store is to other memory.
func inStored(at, want []*accessPath, rest *accessPath) (p *accessPath, ok bool) {
	if len(at) > len(want) {
		return nil, false
	}
	for i, s := range at {
		if s.kind != want[i].kind || s.field != want[i].field {
			return nil, false
		}
	}
	p = rest
	for _, s := range slices.Backward(want[len(at):]) {
		if s.kind == stepFieldAddr {
			p = p.before(stepField, s.field, nil)
		} else {
			p = p.before(stepElem, 0, nil)
		}
	}
	return p, true
}

// overwritten reports whether what s stored in mem, at steps at, was replaced at steps want before by
// read it: a copy whose field is then given a value of its own, as a clone does.
//
//	d := *c
//	d.tags = slices.Clone(c.tags)
//
// Only a later store of the same block to exactly want counts, when by comes after it, or one that is made
// unless there is nothing to replace (replacedUnlessNil).
func overwritten(s *ssa.Store, mem ssa.Value, at, want []*accessPath, by ssa.Instruction) bool {
	if len(at) >= len(want) {
		return false
	}
	if replacedAfter(s, mem, want, by) {
		return true
	}
	var src ssa.Value
	if load, ok := s.Val.(*ssa.UnOp); ok && load.Op == token.MUL {
		src = load.X
	}
	return replacedUnlessNil(s, mem, want, src, want[len(at):], by)
}

// replacedUnlessNil reports whether what was put at steps want of mem at made is nil or replaced when by runs:
//
//	d := *c
//	if c.TLS != nil {
//		t := *c.TLS
//		d.TLS = &t
//	}
//
// src is what mem was copied from, and from are the steps in it to the same value. It may be nil.
func replacedUnlessNil(made ssa.Instruction, mem ssa.Value, want []*accessPath, src ssa.Value, from []*accessPath, by ssa.Instruction) bool {
	if by == nil || by.Parent() != made.Parent() {
		return false
	}
	for _, b := range made.Parent().Blocks {
		branch, ok := lastInstr(b).(*ssa.If)
		if !ok || b == by.Block() || !b.Dominates(by.Block()) {
			continue
		}
		cond, ok := branch.Cond.(*ssa.BinOp)
		if !ok {
			continue
		}
		load, ok := cond.X.(*ssa.UnOp)
		if !ok || load.Op != token.MUL || !isNilCheck(cond, load) || !ssautil.Dominates(made, load) {
			continue
		}
		if !addressedBy(load.X, mem, want) && (src == nil || !addressedBy(load.X, src, from) || changedBetween(made, load, src, mem)) {
			continue
		}
		set := b.Succs[0]
		if cond.Op == token.EQL {
			set = b.Succs[1]
		}
		if len(set.Preds) != 1 {
			continue
		}
		for _, ins := range set.Instrs {
			if ins == by {
				break
			}
			if later, ok := ins.(*ssa.Store); ok && addressedBy(later.Addr, mem, want) {
				return true
			}
		}
	}
	return false
}

// changedBetween reports whether the memory src points to may change after made and before load: a call gets
// src or may run code of this package, or a store is to the field load reads, of another object than mem.
func changedBetween(made, load ssa.Instruction, src, mem ssa.Value) bool {
	read, _ := load.(*ssa.UnOp).X.(*ssa.FieldAddr)
	changed := false
	ssautil.ForEachInstr(made.Parent(), func(ins ssa.Instruction) {
		switch ins := ins.(type) {
		case *ssa.Store:
			if fa, ok := ins.Addr.(*ssa.FieldAddr); ok && read != nil {
				changed = changed || fa.X != mem && fa.Field == read.Field && types.Identical(fa.X.Type(), read.X.Type())
			} else {
				changed = changed || ins.Addr == src
			}
		case ssa.CallInstruction:
			if usedAsArg(ins, src, -1) || mayRunPackage(ins, made.Parent().Pkg) {
				changed = changed || ssautil.ReachableAfter(made)(ins) && ssautil.ReachableAfter(ins)(load)
			}
		}
	})
	return changed
}

// mayRunPackage reports whether a call may run a function of pkg: it is not to a function of another package
// that is known, or it gives that one a function or an interface value.
func mayRunPackage(c ssa.CallInstruction, pkg *ssa.Package) bool {
	if _, ok := c.Common().Value.(*ssa.Builtin); ok {
		return false
	}
	callee := c.Common().StaticCallee()
	if callee == nil {
		return true
	}
	if o := callee.Origin(); o != nil {
		callee = o
	}
	return callee.Pkg == nil || callee.Pkg == pkg || slices.ContainsFunc(c.Common().Args, func(a ssa.Value) bool {
		switch a.Type().Underlying().(type) {
		case *types.Signature, *types.Interface:
			return true
		}
		return false
	})
}

// replaced is overwritten for what the memory mem points to held when v was made.
func replaced(v, mem ssa.Value, want []*accessPath, by ssa.Instruction) bool {
	made, ok := v.(ssa.Instruction)
	return ok && (replacedAfter(made, mem, want, by) || replacedUnlessNil(made, mem, want, nil, nil, by))
}

func replacedAfter(made ssa.Instruction, mem ssa.Value, want []*accessPath, by ssa.Instruction) bool {
	if by == nil || by.Parent() != made.Parent() {
		return false
	}
	block := made.Block()
	after := false
	for _, ins := range block.Instrs {
		if ins == by {
			return false
		}
		if ins == made {
			after = true
			continue
		}
		later, ok := ins.(*ssa.Store)
		if !after || !ok || !addressedBy(later.Addr, mem, want) {
			continue
		}
		return by.Block() == block || block.Dominates(by.Block())
	}
	return false
}

// addressedBy reports whether addr is the address of the field of mem that steps lead to. An element
// step does not say which element, so a path with one never matches.
func addressedBy(addr, mem ssa.Value, steps []*accessPath) bool {
	for _, s := range slices.Backward(steps) {
		fa, ok := addr.(*ssa.FieldAddr)
		if !ok || s.kind != stepFieldAddr || fa.Field != s.field {
			return false
		}
		addr = fa.X
	}
	return addr == mem
}

// inMap goes on into the keys and values put in map m, where p reads.
func (pw *pathWalk) inMap(m ssa.Value, p *accessPath, by ssa.Instruction) bool {
	if p == nil || m.Referrers() == nil {
		return false
	}
	for _, ref := range *m.Referrers() {
		if call, ok := ref.(*ssa.Call); ok && pw.calleeStores(call, m, p) {
			return true
		}
		mu, ok := ref.(*ssa.MapUpdate)
		if !ok || mu.Map != m {
			continue
		}
		var hit bool
		switch p.kind {
		case stepMapValue:
			hit = pw.walk(mu.Value, p.next, by)
		case stepMapKey:
			hit = pw.walk(mu.Key, p.next, by)
		case stepSome:
			hit = pw.walkSome(mu.Value, p, by) || pw.walkSome(mu.Key, p, by)
		}
		if hit {
			return true
		}
	}
	return false
}

func (pw *pathWalk) builtin(name string, args []ssa.Value, p *accessPath, by ssa.Instruction) bool {
	if len(args) == 0 {
		return false
	}
	switch name {
	case "ssa:wrapnilchk":
		return pw.walk(args[0], p, by)
	case "append":
		if pw.walk(args[0], p, by) {
			return true
		}
		// The appended elements are copied: the result shares what they point to, not the slice.
		if _, rest := p.splitAddr(); rest != nil {
			for _, a := range args[1:] {
				if pw.walk(a, p, by) {
					return true
				}
			}
		}
	}
	return false
}

// callResult goes on from result k of call into the arguments the callee returns memory of. With the
// callee's body it asks for them (ask). Without it (a function of another package) it reads the links of
// the callee's summary, when the walk has summaries. A link says how many loads into the result and
// into the argument their memory is one, not through which fields, so a link inside the result is
// followed only when a value of the loaded type can be found that deep in the argument, and in one
// place that deep in the result: of two *Conn fields the link does not say which is the argument's.
func (pw *pathWalk) callResult(call *ssa.Call, k int, p *accessPath) bool {
	callee := call.Call.StaticCallee()
	if callee == nil {
		return false
	}
	args := call.Call.Args
	if len(callee.Blocks) > 0 {
		return pw.ask(callee, nil, k, p, call, func(r paramPath) bool {
			return pw.walk(passedAt(call, callee, r.param), r.path, call)
		})
	}
	if pw.w.sums == nil {
		return false
	}
	sum := pw.w.sums(callee)
	if sum == nil {
		return false
	}
	for _, l := range sum.links {
		// Positions index the arguments, then the results, and A is the smaller: a link between an
		// argument and a result has the argument at A.
		if l.B != len(args)+k || l.A >= len(args) {
			continue
		}
		result, arg := call.Call.Signature().Results().At(k).Type(), args[l.A]
		rest, t, ok := p.afterLoads(l.DepthB)
		if !ok {
			continue
		}
		if l.DepthB == 0 {
			if l.DepthA == 0 && composite(result) && types.Identical(result, arg.Type()) {
				// A struct handed in and out by value is taken for a copy of itself, field by field.
				if pw.walk(arg, p, call) {
					return true
				}
				continue
			}
			rest, t = p.selected(result)
		} else if !typeAtDepth(arg.Type(), l.DepthA, t) || ambiguousAtDepth(result, l.DepthB, t) {
			continue
		}
		for d := range l.DepthA {
			if d == 0 {
				rest = rest.before(stepSome, 0, t)
			} else {
				rest = rest.before(stepSome, 0, nil)
			}
		}
		if l.DepthA > 0 || !composite(arg.Type()) {
			if pw.walk(arg, rest, call) {
				return true
			}
			continue
		}
		// A struct handed over by value: the link is about what its fields point to.
		for _, part := range valueParts(arg.Type()) {
			if sameMemoryType(part.t, t) && pw.walk(arg, part.then(rest), call) {
				return true
			}
		}
	}
	return false
}

// sameMemoryType reports whether a value of type a can be the same pointer, map or slice as one of
// type b. An interface can hold any, and nil stands for a type that is not known.
func sameMemoryType(a, b types.Type) bool {
	return a == nil || b == nil || types.IsInterface(a) || types.IsInterface(b) || types.Identical(a.Underlying(), b.Underlying())
}

// typeAtDepth reports whether depth loads from a value of type t can yield a value of type want.
func typeAtDepth(t types.Type, depth int, want types.Type) bool {
	return slices.ContainsFunc(typesAtDepth(t, depth), func(t types.Type) bool { return sameMemoryType(t, want) })
}

// ambiguousAtDepth reports whether depth loads from a value of type t can yield a value of type want in
// more than one way.
func ambiguousAtDepth(t types.Type, depth int, want types.Type) bool {
	n := 0
	for _, t := range typesAtDepth(t, depth) {
		if want != nil && types.Identical(t, want) {
			n++
		}
	}
	return n > 1
}

func typesAtDepth(t types.Type, depth int) []types.Type {
	level := []types.Type{t}
	for range depth {
		var next []types.Type
		for _, t := range level {
			next = append(next, loadedTypes(t)...)
		}
		level = next
	}
	return level
}

// loadedTypes are the types of the values one load from t can yield: what a pointer, slice or map
// holds, with the fields and elements of a struct or array it holds by value.
func loadedTypes(t types.Type) []types.Type {
	var out []types.Type
	var hold func(t types.Type)
	hold = func(t types.Type) {
		out = append(out, t)
		switch u := t.Underlying().(type) {
		case *types.Struct:
			for f := range u.Fields() {
				hold(f.Type())
			}
		case *types.Array:
			hold(u.Elem())
		}
	}
	switch u := t.Underlying().(type) {
	case *types.Pointer:
		hold(u.Elem())
	case *types.Slice:
		hold(u.Elem())
	case *types.Map:
		hold(u.Elem())
		hold(u.Key())
	case *types.Interface:
		out = append(out, t)
	}
	return out
}

// ask goes on into fn: from its result k, or when place is set from the memory that place, a parameter
// or captured variable of fn, points to. use goes on from an answer in the calling function, at site.
func (pw *pathWalk) ask(fn *ssa.Function, place ssa.Value, k int, p *accessPath, site ssa.Instruction, use func(paramPath) (stop bool)) (stop bool) {
	at := askedAt{resultKey{fn, place, k, pw.w.ids.of(p)}, site}
	if !pw.asks(at) || !pw.step() { // a question is not begun with no steps left: it would stay cut
		return pw.halted
	}
	hand := func(r paramPath) {
		if !pw.halted && pw.step() && use(r) {
			pw.halted = true
		}
	}
	q := pw.w.resultPaths(at.key, p, hand)
	pw.below = append(pw.below, q)
	return pw.halted
}

// resultKey names a question: result k of fn, or what fn stores in the memory of place, and the path.
type resultKey struct {
	fn    *ssa.Function
	place ssa.Value
	k     int
	path  pathID
}

// resultQuery is one question of resultPaths and its answers so far.
type resultQuery struct {
	walk    *pathWalk
	answers []paramPath
	have    map[pathVisit]bool
	waiting []func(paramPath)
	done    bool // the answers are all there are, unless cut
	cut     bool // a walk its answers rest on was cut
}

// resultPaths gives use the parameters of fn that path p into its result k leads back to, with the
// path that is left from each, by following every return of its body. A result that only contains a
// parameter's memory (a new wrapper around it) leads back to it where p goes through the wrapper.
// With a place it does so from what fn stores there instead of from a result.
//
// Each question is walked once. A question asked by the walk of another is given the answers there
// are and then each later one as it is found, so a recursive call gets the answers its own function
// finds after it, and f(x, y) that returns f(y, x) finds both. A walk that is not itself part of a
// question gets its answers when they are all there: it may start further walks from one.
func (w *rootWalk) resultPaths(key resultKey, p *accessPath, use func(paramPath)) *resultQuery {
	q, known := w.results[key]
	if !known {
		q = &resultQuery{have: map[pathVisit]bool{}}
		w.results[key] = q
		w.open = append(w.open, q)
	}
	if w.solving && !q.done {
		q.waiting = append(q.waiting, use)
	}
	if !known {
		outermost := !w.solving
		w.solving = true
		w.solve(q, key, p)
		if outermost {
			w.solving = false
			w.close()
		} else {
			return q // use was waiting
		}
	}
	for _, r := range slices.Clone(q.answers) {
		use(r)
	}
	return q
}

// solve walks question q.
func (w *rootWalk) solve(q *resultQuery, key resultKey, p *accessPath) {
	fn := key.fn
	q.walk = w.newWalk(func(v ssa.Value, p *accessPath) (done, stop bool) {
		i := -1
		switch v := v.(type) {
		case *ssa.Parameter:
			i = slices.Index(fn.Params, v)
		case *ssa.FreeVar:
			if i = slices.Index(fn.FreeVars, v); i >= 0 {
				i += len(fn.Params)
			}
		default:
			return false, false
		}
		visit := pathVisit{v, w.ids.of(p), nil}
		if i >= 0 && !q.have[visit] {
			q.have[visit] = true
			r := paramPath{i, p}
			q.answers = append(q.answers, r)
			for _, use := range slices.Clone(q.waiting) {
				use(r)
			}
		}
		return true, false
	})
	if key.place != nil {
		q.walk.through(key.place, p, nil)
		return
	}
	for _, b := range fn.Blocks {
		if ret, ok := lastInstr(b).(*ssa.Return); ok && key.k < len(ret.Results) {
			q.walk.walk(ret.Results[key.k], p, ret)
		}
	}
}

// close ends the questions that were answered together. A walk that was cut leaves the answers of
// every question that asked for its own, directly or through others, incomplete.
func (w *rootWalk) close() {
	var cut []*resultQuery
	for _, q := range w.open {
		q.done, q.have, q.waiting = true, nil, nil
		if w.spent || q.walk.cutBelow() {
			q.cut = true
			cut = append(cut, q)
		}
	}
	if len(cut) > 0 && len(cut) < len(w.open) {
		askers := map[*resultQuery][]*resultQuery{}
		for _, q := range w.open {
			for _, b := range q.walk.below {
				askers[b] = append(askers[b], q)
			}
		}
		for len(cut) > 0 {
			q := cut[len(cut)-1]
			cut = cut[:len(cut)-1]
			for _, a := range askers[q] {
				if !a.cut {
					a.cut = true
					cut = append(cut, a)
				}
			}
		}
	}
	for _, q := range w.open {
		q.walk = nil
	}
	w.open = nil
}

// cutBelow reports whether pw, or a walk that found answers it asked for, was cut.
func (pw *pathWalk) cutBelow() bool {
	return pw.cut || slices.ContainsFunc(pw.below, func(q *resultQuery) bool { return q.cut })
}

// begin is called before each walk that is not part of another: rootSolveBudget is for what the walk
// and everything it goes into take together.
func (w *rootWalk) begin() { w.steps, w.spent = 0, false }

// rootWalkLimits says, for a report, what a walk that was cut ran into.
func rootWalkLimits() string {
	return fmt.Sprintf("more than %d values lead to it, or finding them takes more than %d steps", rootWalkBudget, rootSolveBudget)
}

// each asks at about every value that path p from v leads back to, until at says to stop.
func (w *rootWalk) each(v ssa.Value, p *accessPath, at func(v ssa.Value, p *accessPath) (done, stop bool)) {
	w.begin()
	pw := w.newWalk(at)
	if !pw.walk(v, p, nil) && pw.cutBelow() {
		w.cut = true
	}
}

// under reports whether p begins with the steps of start, and returns what comes after them.
func (p *accessPath) under(start *accessPath) (rest *accessPath, ok bool) {
	for ; start != nil; start, p = start.next, p.next {
		if p == nil || p.kind != start.kind || p.field != start.field {
			return nil, false
		}
	}
	return p, true
}

// valueParts returns the paths to the pointers, maps, slices and interfaces that a value of type t
// is made of, each with its type: the value itself, or for a struct or array the ones in it.
func valueParts(t types.Type) []valuePart {
	switch u := t.Underlying().(type) {
	case *types.Struct:
		var out []valuePart
		for i := range u.NumFields() {
			for _, part := range valueParts(u.Field(i).Type()) {
				out = append(out, valuePart{part.path.before(stepField, i, nil), part.t})
			}
		}
		return out
	case *types.Array:
		var out []valuePart
		for _, part := range valueParts(u.Elem()) {
			out = append(out, valuePart{part.path.before(stepElem, 0, nil), part.t})
		}
		return out
	case *types.Basic:
		if u.Kind() != types.UnsafePointer {
			return nil
		}
	}
	return []valuePart{{nil, t}}
}

type valuePart struct {
	path *accessPath
	t    types.Type
}

// then returns the path that selects the part and goes on with p.
func (part valuePart) then(p *accessPath) *accessPath {
	var sel []*accessPath
	for s := part.path; s != nil; s = s.next {
		sel = append(sel, s)
	}
	for _, s := range slices.Backward(sel) {
		p = p.before(s.kind, s.field, nil)
	}
	return p
}

// composite reports whether a value of type t is made of parts (valueParts).
func composite(t types.Type) bool {
	switch t.Underlying().(type) {
	case *types.Struct, *types.Array:
		return true
	}
	return false
}
