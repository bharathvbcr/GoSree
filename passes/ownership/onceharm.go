package ownership

import (
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// Harm to what the function of a sync.Once stores.
//
// A write in that function is in order with every use after a Do, as long as those only read. No list of what only reads
// is ever complete, so nothing is asked of a use that is not understood: copy, fmt.Println, a getter, the method of an
// interface. The write is reported if one of these is seen:
//
//   - The memory is written after a Do, in any function of the package: directly, through a variable, a result or an
//     argument that is followed (seenSearch), or by a function of another package whose fact says so.
//   - It was put somewhere else too, or came from there: another field, a package variable. And the package writes
//     memory of its type that it finds there.
//   - The function around the Do goes on writing it, a literal that writes it is kept, or the Do itself writes it after
//     it was sent on a channel.
//
// A write that may be under a lock counts if a read of the same kind of memory after a Do is seen that is under none.
// What main and init do, and functions that only they call, may be done before anything else runs, and does not count;
// nor does what a function of a main package does that nothing calls, or a constructor with a struct that it still has for
// itself.

// harmStepLimit is how many values one look for where memory was put or came from goes through.
const harmStepLimit = 20000

type harmKey struct {
	f    *types.Var
	cell *ssa.Alloc
	rel  onceRel
}

// onceHarm reports whether harm is seen to the field f or the local variable cell, one of the two, and to the memory it
// leads to, which the function of a Do of the Once that rel names writes.
func (st *state) onceHarm(f *types.Var, cell *ssa.Alloc, rel onceRel) bool {
	return remember(&st.onceHarms, harmKey{f, cell, rel}, func() bool {
		h := &harmSearch{st: st, x: st.onceIndex(), f: f, cell: cell, rel: rel, inDo: map[*ssa.Function]bool{}}
		return h.seen()
	})
}

type harmSearch struct {
	st   *state
	x    *onceIndex
	f    *types.Var
	cell *ssa.Alloc
	rel  onceRel
	// inDo has the functions that use the memory and run only in a Do of the Once.
	inDo map[*ssa.Function]bool
	// pooled is accessSearch.pooled.
	pooled bool
}

func (h *harmSearch) seen() bool {
	var uses []ssa.Value // the addresses of the field, or the names of the variable
	if h.f != nil {
		for _, ins := range h.x.fields[h.f] {
			uses = append(uses, ins.(*ssa.FieldAddr))
		}
	} else {
		uses = namesOf(h.cell)
	}
	var starts []*ssa.Function
	for _, v := range uses {
		fn := functionOf(v)
		base := guardPath{root: h.cell}
		if fa, ok := v.(*ssa.FieldAddr); ok {
			base, _ = h.x.outer(fa.X)
		}
		if h.x.onlyInOnce(fn, base, h.rel, map[atPath]bool{}) {
			h.inDo[fn] = true
		}
		starts = append(starts, fn)
	}
	if h.written(starts, func(v ssa.Value) bool { return h.isMemory(v) }, nil, starts) {
		return true
	}
	flow := &memoryFlow{h: h, bits: map[ssa.Value]flowBits{}, callers: map[*ssa.Function][]ssa.CallInstruction{}, traced: map[traceKey]bool{}}
	return flow.given(uses) && flow.harmful(starts)
}

// namesOf returns cell and what it is called in the literals that capture it.
func namesOf(cell *ssa.Alloc) []ssa.Value {
	out := []ssa.Value{cell}
	for i := 0; i < len(out); i++ {
		for _, ref := range *out[i].Referrers() {
			if mc, ok := ref.(*ssa.MakeClosure); ok {
				for j, b := range mc.Bindings {
					if b == out[i] {
						out = append(out, mc.Fn.(*ssa.Function).FreeVars[j])
					}
				}
			}
		}
	}
	return out
}

// isMemory reports whether v is the address of the field or variable that is asked about.
func (h *harmSearch) isMemory(v ssa.Value) bool {
	switch v := v.(type) {
	case *ssa.FieldAddr:
		return h.f != nil && isField(v, h.f) && !h.x.private(v.X, v)
	case *ssa.Alloc:
		return v == h.cell
	case *ssa.FreeVar:
		return h.cell != nil && cellOfFreeVar(v) == h.cell
	}
	return false
}

func isField(fa *ssa.FieldAddr, f *types.Var) bool {
	s, ok := derefStruct(fa.X.Type())
	return ok && s.Field(fa.Field).Origin() == f
}

// written reports whether the package is seen to write the memory that root finds, other than in a Do. uses are the
// functions that have it. Only memory of the types in of counts, if that is not nil. readers are the functions that
// have the memory after a Do, for a write under a lock: such a read harms if it may be of what is written, not of another
// field or map.
func (h *harmSearch) written(uses []*ssa.Function, root func(ssa.Value) bool, of *memoryTypes, readers []*ssa.Function) bool {
	starts := h.x.withCallers(uses)
	found := false
	var locked []accessedAt
	h.accesses(starts, root, false, func(a seenAccess) {
		if of != nil && !of.hasAny(writtenTypes(a.addr)) || h.beforeUse(a.ins) {
			return
		}
		if a.locked {
			locked = append(locked, placeOf(a.addr))
		} else {
			found = true
		}
	})
	if found || len(locked) == 0 {
		return found
	}
	h.accesses(h.x.withCallers(readers), h.isMemory, true, func(a seenAccess) {
		found = found || !a.locked && !a.write && !h.beforeUse(a.ins) &&
			slices.ContainsFunc(locked, func(w accessedAt) bool { return h.x.mayMeet(placeOf(a.addr), w) })
	})
	return found
}

// beforeUse reports whether ins, in the function that has the variable, runs before a literal captures it.
func (h *harmSearch) beforeUse(ins ssa.Instruction) bool {
	return h.cell != nil && ins.Parent() == h.cell.Parent() && !slices.ContainsFunc(*h.cell.Referrers(), func(ref ssa.Instruction) bool {
		mc, ok := ref.(*ssa.MakeClosure)
		return ok && ssautil.ReachableAfter(mc)(ins)
	})
}

// accesses calls each for the accesses to the memory that root finds, in starts and what they call, other than in a Do.
func (h *harmSearch) accesses(starts []*ssa.Function, root func(ssa.Value) bool, reads bool, each func(seenAccess)) {
	s := h.st.newSearch()
	s.accessSearch = &accessSearch{root: root, reads: reads, pooled: h.pooled, each: func(a seenAccess) {
		if !h.skipped(a.ins.Parent()) {
			each(a)
		}
	}}
	for _, fn := range starts {
		if h.skipped(fn) {
			continue
		}
		f := newSeenFrame(fn, nil, nil)
		if h.st.contracts != nil {
			if made := h.st.contracts.closuresOf[canonicalBodyFn(fn)]; len(made) == 1 {
				if lit := s.funcAt(newSeenFrame(made[0].Parent(), nil, nil), made[0], 0); lit != nil {
					f = s.enter(lit, nil)
				}
			}
		}
		s.under = h.x.calledLocked(h.st, fn, false, map[*ssa.Function]bool{})
		s.underRead = s.under || h.x.calledLocked(h.st, fn, true, map[*ssa.Function]bool{})
		s.walk(f)
	}
}

// skipped reports whether what fn does does not count: it runs in a Do, or before all else.
func (h *harmSearch) skipped(fn *ssa.Function) bool {
	for f := fn; f != nil; f = f.Parent() {
		if h.inDo[f] || h.x.inAnyDo(f, map[*ssa.Function]bool{}) {
			return true
		}
	}
	return h.x.inSetup(fn, map[*ssa.Function]bool{}) || h.x.unused(fn, map[*ssa.Function]bool{})
}

// unused reports whether fn never runs: it is a function or method of a main package that is not exported and that nothing,
// or only such functions, use. In other packages it may be there for a test, or for later.
func (x *onceIndex) unused(fn *ssa.Function, seen map[*ssa.Function]bool) bool {
	if seen[fn] {
		return true // the uses that led here decide
	}
	seen[fn] = true
	for fn.Parent() != nil {
		fn = fn.Parent()
	}
	if fn.Pkg == nil || fn.Pkg.Pkg.Name() != "main" || fn.Synthetic != "" || fn.Name() == "_" || token.IsExported(fn.Name()) || x.invoked[fn.Name()] || fn.Name() == "main" || isInitName(fn.Name()) {
		return false
	}
	return !slices.ContainsFunc(x.uses[fn], func(u fnUse) bool { return !x.unused(u.ins.Parent(), seen) })
}

// withCallers returns fns and, for each that may hand memory on in a result, the functions of the package that call it.
func (x *onceIndex) withCallers(fns []*ssa.Function) []*ssa.Function {
	var out []*ssa.Function
	seen := map[*ssa.Function]bool{}
	todo := slices.Clone(fns)
	for len(todo) > 0 {
		fn := todo[0]
		if todo = todo[1:]; fn == nil || seen[fn] {
			continue
		}
		seen[fn] = true
		out = append(out, fn)
		if mayReferenceMemory(fn.Signature.Results()) || slices.ContainsFunc(resultTypes(fn), mayReferenceMemory) {
			for _, u := range x.uses[fn] {
				todo = append(todo, u.ins.Parent())
			}
		}
	}
	return out
}

// onlyBy reports whether every use of fn is one that by says yes to, and there is one.
func (x *onceIndex) onlyBy(fn *ssa.Function, by func(fnUse) bool) bool {
	uses := x.usesOf(fn)
	return len(uses) > 0 && !slices.ContainsFunc(uses, func(u fnUse) bool { return !by(u) })
}

// inAnyDo reports whether fn runs only in functions given to the Do of a Once, whichever that is.
func (x *onceIndex) inAnyDo(fn *ssa.Function, seen map[*ssa.Function]bool) bool {
	if seen[fn] {
		return true
	}
	seen[fn] = true
	return x.onlyBy(fn, func(u fnUse) bool { return u.kind == useDo || u.kind == useCall && x.inAnyDo(u.ins.Parent(), seen) })
}

// inSetup reports whether fn is main or an init function, or only called by those.
func (x *onceIndex) inSetup(fn *ssa.Function, seen map[*ssa.Function]bool) bool {
	if seen[fn] {
		return true
	}
	seen[fn] = true
	if fn.Parent() == nil && fn.Signature.Recv() == nil && fn.Pkg != nil &&
		(fn.Name() == "init" || fn.Synthetic == "" && fn.Pkg.Func("init") != nil && isInitName(fn.Name()) || fn.Name() == "main" && fn.Pkg.Pkg.Name() == "main") {
		return true
	}
	return x.onlyBy(fn, func(u fnUse) bool { return u.kind == useCall && x.inSetup(u.ins.Parent(), seen) })
}

// isInitName reports whether name is that of a declared init function: init#1.
func isInitName(name string) bool { return len(name) > 5 && name[:5] == "init#" }

// calledLocked reports whether fn may be called where a lock is held, with read set also one that is only for reading.
func (x *onceIndex) calledLocked(st *state, fn *ssa.Function, read bool, seen map[*ssa.Function]bool) bool {
	if seen[fn] {
		return false
	}
	seen[fn] = true
	return slices.ContainsFunc(x.uses[fn], func(u fnUse) bool {
		return u.kind == useCall && (st.mayBeHeld(u.ins, read) || x.calledLocked(st, u.ins.Parent(), read, seen))
	})
}

// private reports whether the struct that base points to is still in the hands of who made it where ins is.
func (x *onceIndex) private(base ssa.Value, ins ssa.Instruction) bool {
	return x.privateAt(base, ins, map[*ssa.Parameter]bool{}, func(*ssa.Call) bool { return true })
}

// privateAt is private, where isNew says of a call whether it returns a struct that nothing else has.
func (x *onceIndex) privateAt(base ssa.Value, ins ssa.Instruction, seen map[*ssa.Parameter]bool, isNew func(*ssa.Call) bool) bool {
	p, ok := outerPath(base)
	if !ok || p.steps != "" {
		return false
	}
	if functionOf(p.root) != ins.Parent() {
		return false // captured
	}
	switch root := p.root.(type) {
	case *ssa.Parameter:
		if seen[root] {
			return true
		}
		seen[root] = true
		fn := root.Parent()
		i := slices.Index(fn.Params, root)
		return x.onlyBy(fn, func(u fnUse) bool {
			return u.kind == useCall && i < len(u.args) && x.privateAt(u.args[i], u.ins, seen, isNew)
		})
	case *ssa.Alloc, *ssa.Call:
		if c, ok := root.(*ssa.Call); ok && !isNew(c) {
			return false
		}
		return !slices.ContainsFunc(*root.Referrers(), func(ref ssa.Instruction) bool {
			switch r := ref.(type) {
			case *ssa.DebugRef, *ssa.UnOp, *ssa.FieldAddr, *ssa.IndexAddr, *ssa.BinOp, *ssa.Return:
				return false
			case *ssa.Store:
				if r.Val != root {
					return false
				}
			case *ssa.Call:
				if r.Call.StaticCallee() != nil && !r.Call.IsInvoke() && !slices.ContainsFunc(r.Call.Args, func(a ssa.Value) bool { return isFunc(a.Type()) }) {
					callee := canonicalBodyFn(r.Call.StaticCallee())
					if callee.Pkg == root.Parent().Pkg && len(callee.Blocks) > 0 {
						return false // it is taken not to start anything
					}
				}
			}
			return ref != ins && ssautil.ReachableAfter(ref)(ins)
		})
	}
	return false
}

// memoryTypes are the types of the variables, arrays and maps that some memory consists of.
type memoryTypes struct {
	all []types.Type
}

func (m *memoryTypes) has(t types.Type) bool {
	t = unnamed(t)
	return slices.ContainsFunc(m.all, func(u types.Type) bool { return types.Identical(t, u) })
}

func (m *memoryTypes) hasAny(ts []types.Type) bool { return slices.ContainsFunc(ts, m.has) }

// unnamed returns the type that stands for t: an array counts as the slice of it, and a slice or map by any name as one.
func unnamed(t types.Type) types.Type {
	switch u := t.Underlying().(type) {
	case *types.Slice:
		return types.NewSlice(u.Elem())
	case *types.Array:
		return types.NewSlice(u.Elem())
	case *types.Map:
		return u
	}
	return t
}

// leadsTo adds the memory that a value of type t leads to.
func (m *memoryTypes) leadsTo(t types.Type) {
	switch u := t.Underlying().(type) {
	case *types.Pointer:
		m.add(u.Elem())
	case *types.Slice, *types.Map:
		m.add(t)
	case *types.Struct:
		for f := range u.Fields() {
			m.leadsTo(f.Type())
		}
	case *types.Array:
		m.leadsTo(u.Elem())
	}
}

// add adds a variable, array or map of type t, and what that leads to.
func (m *memoryTypes) add(t types.Type) {
	if m.has(t) {
		return
	}
	m.all = append(m.all, unnamed(t))
	switch u := t.Underlying().(type) {
	case *types.Pointer:
		m.add(u.Elem())
	case *types.Slice:
		m.add(u.Elem())
	case *types.Array:
		m.add(u.Elem())
	case *types.Map:
		m.add(u.Key())
		m.add(u.Elem())
	case *types.Struct:
		for f := range u.Fields() {
			m.add(f.Type())
		}
	}
}

// writtenTypes returns the types of what is accessed at addr: for a field the struct, and those around it.
func writtenTypes(addr ssa.Value) (out []types.Type) {
	for first := true; ; first = false {
		switch x := addr.(type) {
		case *ssa.FieldAddr:
			out = append(out, pointee(x.X.Type()))
			addr = x.X
			continue
		case *ssa.IndexAddr:
			return append(out, types.NewSlice(elemType(x.X.Type())))
		}
		if t := addr.Type(); first {
			switch t.Underlying().(type) {
			case *types.Pointer:
				out = append(out, pointee(t))
			case *types.Slice:
				out = append(out, types.NewSlice(elemType(t)))
			default:
				out = append(out, t)
			}
		}
		return out
	}
}

type flowBits uint8

const (
	flowMemory flowBits = 1 << iota // the value leads to the memory: what it is given to and what is put in it count
	flowOrigin                      // where the value came from counts
	flowHolder                      // it leads to new memory that the value was put in: only where that goes counts
)

// memoryFlow follows what the function of a Do stores, back to where it came from and on to where else it is put.
type memoryFlow struct {
	h       *harmSearch
	bits    map[ssa.Value]flowBits
	todo    []flowStep
	callers map[*ssa.Function][]ssa.CallInstruction // the calls by which functions were gone into
	traced  map[traceKey]bool
	places  []flowPlace
	sent    []ssa.Instruction
	kept    []*ssa.Function // literals that have the memory and were put somewhere
}

type flowStep struct {
	v   ssa.Value
	bit flowBits
}

type traceKey struct {
	v   ssa.Value
	put bool
}

// flowPlace is a field or a package variable that has some of the memory too. t is the type of what came from there, or
// nil if something was put there.
type flowPlace struct {
	f *types.Var
	g *ssa.Global
	t types.Type
}

func (m *memoryFlow) add(v ssa.Value, bits flowBits) {
	if v == nil {
		return
	}
	if _, tuple := v.Type().(*types.Tuple); !tuple && (m.h.st.cls.Shareable(v.Type()) || !mayReferenceMemory(v.Type())) {
		return
	}
	for _, b := range []flowBits{flowMemory, flowOrigin, flowHolder} {
		if bits&b != 0 && m.bits[v]&b == 0 {
			m.bits[v] |= b
			m.todo = append(m.todo, flowStep{v, b})
		}
	}
}

// given follows the values that the functions of the Do put in the field or variable, and reports whether it came to
// an end.
func (m *memoryFlow) given(uses []ssa.Value) bool {
	for _, v := range uses {
		if !m.h.inDo[functionOf(v)] {
			continue
		}
		for _, ref := range *v.Referrers() {
			switch r := ref.(type) {
			case *ssa.Store:
				if r.Addr == v {
					m.add(r.Val, flowMemory|flowOrigin)
				}
			case *ssa.UnOp:
				m.add(r, flowMemory)
			case *ssa.FieldAddr:
				m.add(r, flowMemory)
			case *ssa.IndexAddr:
				m.add(r, flowMemory)
			}
		}
	}
	for n := 0; len(m.todo) > 0; n++ {
		if n > harmStepLimit {
			return false
		}
		at := m.todo[len(m.todo)-1]
		m.todo = m.todo[:len(m.todo)-1]
		if at.bit == flowOrigin {
			m.back(at.v)
		} else {
			m.on(at.v, at.bit)
		}
	}
	return true
}

// back looks at what v is, or is a part of.
func (m *memoryFlow) back(v ssa.Value) {
	const both = flowMemory | flowOrigin
	switch x := v.(type) {
	case *ssa.Alloc:
		m.add(v, flowMemory)
	case *ssa.MakeMap, *ssa.MakeSlice:
		m.add(v, flowMemory)
	case *ssa.Phi:
		for _, e := range x.Edges {
			m.add(e, both)
		}
	case *ssa.Slice:
		m.add(x.X, both)
	case *ssa.ChangeType:
		m.add(x.X, both)
	case *ssa.ChangeInterface:
		m.add(x.X, both)
	case *ssa.MakeInterface:
		m.add(x.X, both)
	case *ssa.TypeAssert:
		m.add(x.X, both)
	case *ssa.SliceToArrayPointer:
		m.add(x.X, both)
	case *ssa.Parameter: // the argument of the calls that led here
		fn := x.Parent()
		for _, c := range m.callers[fn] {
			if i := slices.Index(fn.Params, x); i < len(c.Common().Args) {
				m.add(c.Common().Args[i], both)
			}
		}
	case *ssa.Call:
		m.add(v, flowMemory)
		if isAppend(x) {
			m.add(x.Call.Args[0], both)
			m.copiedElems(x.Call.Args[1])
		}
	case *ssa.Extract:
		if _, ok := x.Tuple.(*ssa.Call); ok {
			m.add(v, flowMemory)
			return
		}
		m.trace(v, x.Type(), false)
	case *ssa.UnOp, *ssa.Lookup, *ssa.Index, *ssa.Field, *ssa.FieldAddr, *ssa.IndexAddr:
		m.trace(v, x.Type(), false)
	}
}

// copiedElems follows what the elements of list lead to, which are copied.
func (m *memoryFlow) copiedElems(list ssa.Value) {
	s, ok := list.Type().Underlying().(*types.Slice)
	if !ok || !mayReferenceMemory(s.Elem()) || m.h.st.cls.Shareable(s.Elem()) {
		return
	}
	switch base := list.(type) {
	case *ssa.Slice:
		if _, made := base.X.(*ssa.Alloc); made {
			m.add(base.X, flowMemory)
			return
		}
	case *ssa.MakeSlice, *ssa.Call:
		m.add(base, flowMemory)
		return
	}
	m.trace(list, s.Elem(), false)
}

// trace finds the fields and package variables that v is in or was loaded from: the nearest ones. t is the type of what
// is asked about; with put set, that was put there.
func (m *memoryFlow) trace(v ssa.Value, t types.Type, put bool) {
	key := traceKey{v, put}
	if v == nil || m.traced[key] {
		return
	}
	m.traced[key] = true
	place := flowPlace{t: t}
	if put {
		place.t = nil
	}
	switch x := v.(type) {
	case *ssa.FieldAddr:
		if s, ok := derefStruct(x.X.Type()); ok {
			if a, made := x.X.(*ssa.Alloc); made && a.Parent() == x.Parent() {
				m.madeHere(a, x, put)
				return
			}
			if roots, own := m.newRoots(x.X); own {
				for _, v := range roots {
					if put {
						m.add(v, flowHolder)
					}
				}
				return
			}
			place.f = s.Field(x.Field).Origin()
			if place.f != m.h.f && !slices.Contains(m.places, place) {
				m.places = append(m.places, place)
			}
		}
	case *ssa.Global:
		if place.g = x; !slices.Contains(m.places, place) {
			m.places = append(m.places, place)
		}
	case *ssa.Alloc:
		m.madeHere(x, nil, put)
	case *ssa.FreeVar:
		if cell := cellOfFreeVar(x); cell != nil {
			m.madeHere(cell, nil, put)
		}
	case *ssa.MakeMap, *ssa.MakeSlice:
		if put {
			m.add(v, flowHolder)
		}
	case *ssa.IndexAddr:
		m.trace(x.X, t, put)
	case *ssa.Slice:
		m.trace(x.X, t, put)
	case *ssa.ChangeType:
		m.trace(x.X, t, put)
	case *ssa.ChangeInterface:
		m.trace(x.X, t, put)
	case *ssa.MakeInterface:
		m.trace(x.X, t, put)
	case *ssa.TypeAssert:
		m.trace(x.X, t, put)
	case *ssa.Field:
		m.trace(x.X, t, put)
	case *ssa.Index:
		m.trace(x.X, t, put)
	case *ssa.Lookup:
		m.trace(x.X, t, put)
	case *ssa.UnOp:
		if x.Op == token.MUL {
			m.trace(x.X, t, put)
		}
	case *ssa.Extract:
		switch from := x.Tuple.(type) {
		case *ssa.Lookup:
			m.trace(from.X, t, put)
		case *ssa.TypeAssert:
			m.trace(from.X, t, put)
		case *ssa.Next:
			if r, ok := from.Iter.(*ssa.Range); ok {
				m.trace(r.X, t, put)
			}
		}
	case *ssa.Phi:
		for _, e := range x.Edges {
			m.trace(e, t, put)
		}
	case *ssa.Call:
		if isAppend(x) {
			m.trace(x.Call.Args[0], t, put)
		}
	case *ssa.Parameter:
		fn := x.Parent()
		for _, c := range m.callers[fn] {
			if i := slices.Index(fn.Params, x); i < len(c.Common().Args) {
				m.trace(c.Common().Args[i], t, put)
			}
		}
	}
}

// newRoots returns the values that v is reached from, and whether all are new memory: made here or by a call.
func (m *memoryFlow) newRoots(v ssa.Value) (roots []ssa.Value, own bool) {
	seen := map[ssa.Value]bool{}
	todo := []ssa.Value{v}
	for len(todo) > 0 {
		v := todo[len(todo)-1]
		if todo = todo[:len(todo)-1]; seen[v] {
			continue
		}
		seen[v] = true
		switch x := v.(type) {
		case *ssa.FieldAddr:
			todo = append(todo, x.X)
		case *ssa.IndexAddr:
			todo = append(todo, x.X)
		case *ssa.Slice:
			todo = append(todo, x.X)
		case *ssa.Lookup:
			todo = append(todo, x.X)
		case *ssa.Phi:
			todo = append(todo, x.Edges...)
		case *ssa.Const, *ssa.MakeMap, *ssa.MakeSlice:
			roots = append(roots, v)
		case *ssa.UnOp:
			cell := cellAt(x.X)
			if cell == nil {
				todo = append(todo, x.X)
				continue
			}
			for _, name := range namesOf(cell) {
				for _, ref := range *name.Referrers() {
					if s, ok := ref.(*ssa.Store); ok && s.Addr == name {
						todo = append(todo, s.Val)
					}
				}
			}
		case *ssa.Alloc:
			roots = append(roots, v)
		case *ssa.Call:
			if callee := canonicalBodyFn(x.Call.StaticCallee()); callee != nil && len(callee.Blocks) > 0 && !m.returnsNew(callee, 0) {
				return nil, false
			}
			roots = append(roots, v)
		case *ssa.Extract:
			switch from := x.Tuple.(type) {
			case *ssa.Call:
				if callee := canonicalBodyFn(from.Call.StaticCallee()); callee != nil && len(callee.Blocks) > 0 && !m.returnsNew(callee, x.Index) {
					return nil, false
				}
				roots = append(roots, v)
			case *ssa.Lookup:
				todo = append(todo, from.X)
			default:
				return nil, false
			}
		case *ssa.Parameter:
			i := slices.Index(x.Parent().Params, x)
			calls := m.callers[x.Parent()]
			if len(calls) == 0 {
				return nil, false
			}
			for _, c := range calls {
				todo = append(todo, c.Common().Args[i])
			}
		default:
			return nil, false
		}
	}
	return roots, true
}

// returnsNew reports whether result k of fn, a function of this package, is not memory of an argument or a variable.
func (m *memoryFlow) returnsNew(fn *ssa.Function, k int) bool {
	sum := m.h.st.summary(fn)
	return sum.isFreshResult(k) && !slices.ContainsFunc(sum.links, func(l Link) bool { return l.B == len(fn.Params)+k })
}

// madeHere is trace for the variable a of this function, or its field at part if that is not nil.
func (m *memoryFlow) madeHere(a *ssa.Alloc, part *ssa.FieldAddr, put bool) {
	if put {
		m.add(a, flowHolder)
	}
	for _, name := range namesOf(a) {
		for _, ref := range *name.Referrers() {
			switch r := ref.(type) {
			case *ssa.Store:
				if r.Addr != name || part != nil {
					continue
				}
				if put {
					m.trace(r.Val, r.Val.Type(), true)
				} else {
					m.add(r.Val, flowMemory|flowOrigin)
				}
			case *ssa.FieldAddr:
				if put || part == nil || r.Field != part.Field {
					continue
				}
				for _, ref := range *r.Referrers() {
					if s, ok := ref.(*ssa.Store); ok && s.Addr == ssa.Value(r) {
						m.add(s.Val, flowMemory|flowOrigin)
					}
				}
			}
		}
	}
}

// on goes through the uses of v.
func (m *memoryFlow) on(v ssa.Value, bit flowBits) {
	names := []ssa.Value{v}
	if cell, ok := v.(*ssa.Alloc); ok {
		names = namesOf(cell)
	}
	for _, name := range names {
		if name.Referrers() == nil {
			continue
		}
		for _, ref := range *name.Referrers() {
			m.use(ref, name, bit)
		}
	}
}

func (m *memoryFlow) use(ref ssa.Instruction, v ssa.Value, bit flowBits) {
	const both = flowMemory | flowOrigin
	memory := bit == flowMemory
	switch r := ref.(type) {
	case *ssa.Slice, *ssa.Phi, *ssa.ChangeType, *ssa.ChangeInterface, *ssa.MakeInterface, *ssa.TypeAssert, *ssa.SliceToArrayPointer:
		m.add(r.(ssa.Value), bit)
	case *ssa.FieldAddr, *ssa.IndexAddr, *ssa.Field, *ssa.Index, *ssa.Range, *ssa.Next, *ssa.Extract:
		if memory {
			m.add(r.(ssa.Value), bit)
			if n, ok := r.(*ssa.Range); ok {
				for _, next := range *n.Referrers() {
					if next, ok := next.(*ssa.Next); ok {
						m.add(next, bit)
					}
				}
			}
		}
	case *ssa.UnOp:
		if r.Op == token.MUL && (memory || composite(r.Type()) || isCell(v)) {
			m.add(r, bit)
		}
	case *ssa.Lookup:
		if memory && r.X == v {
			m.add(r, bit)
		}
	case *ssa.Send:
		if r.X == v {
			m.sent = append(m.sent, r)
			m.put(r.Chan)
		}
	case *ssa.Store:
		if r.Addr == v {
			if memory {
				m.add(r.Val, both)
			}
			return
		}
		m.put(r.Addr)
		if cell := cellAt(r.Addr); cell != nil {
			m.add(cell, bit)
		}
	case *ssa.MapUpdate:
		if r.Map == v {
			if memory {
				m.add(r.Key, both)
				m.add(r.Value, both)
			}
			return
		}
		m.put(r.Map)
	case *ssa.MakeClosure:
		if _, cell := v.(*ssa.Alloc); !cell {
			for i, b := range r.Bindings {
				if b == v {
					m.add(r.Fn.(*ssa.Function).FreeVars[i], bit)
				}
			}
		}
		if memory && m.keeps(r) {
			m.kept = append(m.kept, r.Fn.(*ssa.Function))
		}
	case *ssa.Return:
		for _, c := range m.callers[r.Parent()] {
			call, ok := c.(*ssa.Call)
			if !ok {
				continue
			}
			if len(r.Results) == 1 {
				m.add(call, bit)
				continue
			}
			for _, ref := range *call.Referrers() {
				if e, ok := ref.(*ssa.Extract); ok && r.Results[e.Index] == v {
					m.add(e, bit)
				}
			}
		}
	case ssa.CallInstruction:
		m.call(r, v, bit)
	}
}

// isCell reports whether v is a variable that holds a value that leads to memory.
func isCell(v ssa.Value) bool { return cellAt(v) != nil }

func cellAt(v ssa.Value) *ssa.Alloc {
	cell, ok := v.(*ssa.Alloc)
	if fv, free := v.(*ssa.FreeVar); free {
		cell = cellOfFreeVar(fv)
		ok = cell != nil
	}
	if ok && !composite(pointee(cell.Type())) {
		return cell
	}
	return nil
}

// put notes that something was put in the memory at addr, or in the map.
func (m *memoryFlow) put(addr ssa.Value) { m.trace(addr, nil, true) }

func (m *memoryFlow) call(ins ssa.CallInstruction, v ssa.Value, bit flowBits) {
	cc := ins.Common()
	result, _ := ins.(*ssa.Call)
	memory := bit == flowMemory
	if b, ok := cc.Value.(*ssa.Builtin); ok {
		switch b.Name() {
		case "append":
			if result == nil {
				return
			}
			if cc.Args[0] == v {
				m.add(result, bit)
				if memory {
					m.copiedElems(cc.Args[1])
				}
			} else if elem := elemType(v.Type()); mayReferenceMemory(elem) && !m.h.st.cls.Shareable(elem) {
				m.add(result, flowHolder)
			}
		case "copy":
			m.copied(cc.Args[0], cc.Args[1], v, bit)
		}
		return
	}
	callee := canonicalBodyFn(cc.StaticCallee())
	if callee == nil {
		return
	}
	if len(callee.Blocks) == 0 || !m.h.st.followable(callee) {
		if obj := ssaFuncObj(callee); obj != nil && obj.FullName() == "maps.Copy" {
			m.copied(cc.Args[0], cc.Args[1], v, bit)
		} else if obj != nil && obj.Pkg() != nil && slices.Contains([]string{"sync", atomicPkg}, obj.Pkg().Path()) && len(cc.Args) > 1 && cc.Args[0] != v {
			m.put(cc.Args[0]) // (*sync.Map).Store, (*atomic.Pointer[T]).Store
		}
		return
	}
	if !slices.Contains(m.callers[callee], ins) {
		m.callers[callee] = append(m.callers[callee], ins)
	}
	for i, a := range cc.Args {
		if a == v && i < len(callee.Params) {
			m.add(callee.Params[i], bit)
		}
	}
}

// copied follows the elements of src, a slice or a map, that are copied to dst. v is one of the two.
func (m *memoryFlow) copied(dst, src, v ssa.Value, bit flowBits) {
	elem := elemType(src.Type())
	if t, ok := src.Type().Underlying().(*types.Map); ok {
		elem = t.Elem()
	}
	if !mayReferenceMemory(elem) || m.h.st.cls.Shareable(elem) {
		return
	}
	if v == dst && bit == flowMemory {
		if _, isMap := src.Type().Underlying().(*types.Map); isMap {
			m.trace(src, elem, false)
		} else {
			m.copiedElems(src)
		}
	}
	if v == src {
		m.put(dst)
	}
}

// keeps reports whether the literal or method value mc is put in a field or a package variable, other than one of the
// memory itself, by this function or one that it is given to.
func (m *memoryFlow) keeps(mc *ssa.MakeClosure) bool {
	k := &memoryFlow{h: m.h, bits: map[ssa.Value]flowBits{}, callers: map[*ssa.Function][]ssa.CallInstruction{}, traced: map[traceKey]bool{}}
	k.add(mc, flowHolder)
	for n := 0; len(k.todo) > 0 && n < harmStepLimit; n++ {
		at := k.todo[len(k.todo)-1]
		k.todo = k.todo[:len(k.todo)-1]
		k.on(at.v, at.bit)
	}
	own := m.h.types()
	return slices.ContainsFunc(k.places, func(p flowPlace) bool {
		return p.g != nil || !slices.ContainsFunc(own.all, func(t types.Type) bool { return hasField(t, p.f) })
	})
}

func hasField(t types.Type, f *types.Var) bool {
	s, ok := t.Underlying().(*types.Struct)
	if !ok {
		return false
	}
	for g := range s.Fields() {
		if g.Origin() == f {
			return true
		}
	}
	return false
}

// types returns the types of the memory that the field or variable leads to.
func (h *harmSearch) types() *memoryTypes {
	m := &memoryTypes{}
	if h.f != nil {
		m.leadsTo(h.f.Type())
	} else {
		m.leadsTo(pointee(h.cell.Type()))
	}
	return m
}

// harmful reports whether the memory is seen to be written by who has it besides. readers are as for written.
func (m *memoryFlow) harmful(readers []*ssa.Function) bool {
	h := m.h
	for _, s := range m.sent {
		after := ssautil.ReachableAfter(s)
		for v, bits := range m.bits {
			if bits&flowMemory == 0 || v.Referrers() == nil {
				continue
			}
			for _, ref := range *v.Referrers() {
				if ref.Parent() == s.Parent() && after(ref) && writesAt(ref, v) {
					return true
				}
			}
		}
	}
	for _, fn := range m.kept {
		if !h.skippedKept(fn) && m.writes(fn, nil) {
			return true
		}
	}
	for fn := range h.inDo {
		if around := fn.Parent(); around != nil && !h.skipped(around) {
			var dos []ssa.Instruction
			for _, u := range h.x.uses[fn] {
				if u.kind == useDo && u.ins.Parent() == around {
					dos = append(dos, u.ins)
				}
			}
			if m.writes(around, dos) {
				return true
			}
		}
	}
	all := h.types()
	for _, p := range m.places {
		of := all
		if p.t != nil {
			of = &memoryTypes{}
			of.leadsTo(p.t)
		}
		var uses []*ssa.Function
		root := func(v ssa.Value) bool { return p.g != nil && v == ssa.Value(p.g) }
		if p.g != nil {
			uses = h.st.fns
		} else {
			for _, ins := range h.x.fields[p.f] {
				uses = append(uses, ins.Parent())
			}
			root = func(v ssa.Value) bool {
				fa, ok := v.(*ssa.FieldAddr)
				return ok && isField(fa, p.f) && !h.x.private(fa.X, fa)
			}
		}
		h.pooled = p.t == nil
		found := h.written(uses, root, of, readers)
		if h.pooled = false; found {
			return true
		}
	}
	return false
}

// skippedKept reports whether the literal fn only runs before all else.
func (h *harmSearch) skippedKept(fn *ssa.Function) bool {
	return h.x.inSetup(fn, map[*ssa.Function]bool{})
}

// writesAt reports whether ins writes the memory at v itself.
func writesAt(ins ssa.Instruction, v ssa.Value) bool {
	switch i := ins.(type) {
	case *ssa.Store:
		return i.Addr == v && !isCell(v)
	case *ssa.MapUpdate:
		return i.Map == v
	}
	return false
}

// writes reports whether fn is seen to write the memory, under no lock. With after set, only what may run after one of
// these instructions of fn counts.
func (m *memoryFlow) writes(fn *ssa.Function, after []ssa.Instruction) bool {
	if method := methodBehind(fn); method != nil {
		return m.h.st.writesSeenParam(canonicalBodyFn(method), 0)
	}
	found := false
	s := m.h.st.newSearch()
	s.accessSearch = &accessSearch{
		root: func(v ssa.Value) bool { return m.bits[v]&flowMemory != 0 && !isCell(v) && functionOf(v) == fn },
		each: func(a seenAccess) {
			found = found || !a.locked && !m.h.inDo[a.ins.Parent()] &&
				(after == nil || a.ins.Parent() != fn || slices.ContainsFunc(after, func(ins ssa.Instruction) bool { return ssautil.ReachableAfter(ins)(a.ins) }))
		},
	}
	s.walk(newSeenFrame(canonicalBodyFn(fn), nil, nil))
	return found
}

func isAppend(c *ssa.Call) bool {
	b, ok := c.Call.Value.(*ssa.Builtin)
	return ok && b.Name() == "append"
}
