package ownership

import (
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// A write to shared memory that is made in the function given to a sync.Once (once.go), or under a mutex that a helper
// locks (helperlock.go), is not counted as one of the handler or goroutine that gets there. It counts again where the
// package visibly uses the same variable or field in another way: without the mutex, or not after the Once. What is
// not understood is no such use.

// writtenPlace is what such a write writes: fields, or a package variable itself.
type writtenPlace struct {
	fields map[*types.Var]writeKind
	global *ssa.Global
	kind   writeKind // for global
}

type writeKind int

const (
	contentWritten writeKind = iota + 1 // what the variable refers to is: tab["a"] = 1
	assigned
)

// add notes a write of this kind to what v leads to, by the last field on the way there.
func (p *writtenPlace) add(v ssa.Value, kind writeKind) {
	for kind != 0 {
		switch x := v.(type) {
		case *ssa.FieldAddr:
			if p.fields == nil {
				p.fields = map[*types.Var]writeKind{}
			}
			f := fieldVar(x.X.Type(), x.Field)
			p.fields[f] = max(p.fields[f], kind)
			return
		case *ssa.Global:
			p.global, p.kind = x, max(p.kind, kind)
			return
		case *ssa.UnOp:
			v, kind = x.X, contentWritten
		case *ssa.IndexAddr:
			v = x.X
		case *ssa.Slice:
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		case *ssa.MakeInterface:
			v = x.X
		default:
			return
		}
	}
}

// fieldVar returns field i of the struct type t, or of what t points to. Conversions keep it.
func fieldVar(t types.Type, i int) *types.Var {
	return structIn(t).Field(i).Origin()
}

// structIn returns the struct that t is or points to, or nil.
func structIn(t types.Type) *types.Struct {
	if p := pointee(t); p != nil {
		t = p
	}
	s, _ := t.Underlying().(*types.Struct)
	return s
}

// writes finds a writtenPlace.
type writes struct {
	st   *state
	p    writtenPlace
	seen map[ssa.Value]bool
	// in has the fields that lead to a field of p.
	in map[*types.Var]map[*types.Var]bool
}

func (st *state) newWrites() *writes {
	return &writes{st: st, seen: map[ssa.Value]bool{}, in: map[*types.Var]map[*types.Var]bool{}}
}

// place returns what was found. What is assigned stands for all that is written in it afterwards.
func (w *writes) place() *writtenPlace {
	if w.p.kind == assigned {
		w.p.fields = nil
	}
	for f, by := range w.in {
		only := true
		for outer := range by {
			only = only && outer != nil && w.p.fields[outer] == assigned
		}
		if only {
			delete(w.p.fields, f)
		}
	}
	return &w.p
}

// by adds the fields that are written by way of v, which refs use and the field outer leads to, and returns what is done
// with v itself.
func (w *writes) by(v ssa.Value, refs []ssa.Instruction, outer *types.Var) (kind writeKind) {
	if w.seen[v] {
		return 0
	}
	w.seen[v] = true
	by := func(v ssa.Value) writeKind { return w.by(v, *v.Referrers(), outer) }
	for _, r := range refs {
		switch x := r.(type) {
		case *ssa.UnOp:
			if x.Op == token.MUL && by(x) != 0 {
				kind = max(kind, contentWritten)
			}
		case *ssa.FieldAddr:
			f := fieldVar(x.X.Type(), x.Field)
			if k := w.by(x, *x.Referrers(), f); k != 0 {
				w.p.add(x, k)
				if w.in[f] == nil {
					w.in[f] = map[*types.Var]bool{}
				}
				w.in[f][outer] = true
			}
		case *ssa.IndexAddr:
			kind = max(kind, by(x))
		case *ssa.Slice, *ssa.ChangeType, *ssa.Phi, *ssa.MakeInterface:
			kind = max(kind, by(x.(ssa.Value)))
		case *ssa.Store:
			if x.Addr == v {
				kind = assigned
			}
		case *ssa.MapUpdate:
			if x.Map == v {
				kind = max(kind, contentWritten)
			}
		case *ssa.MakeClosure:
			lit := x.Fn.(*ssa.Function)
			for j, b := range x.Bindings {
				if b == v {
					kind = max(kind, by(lit.FreeVars[j]))
				}
			}
		case ssa.CallInstruction:
			for i, a := range x.Common().Args {
				if a == v {
					kind = max(kind, w.byCall(x, i, outer))
				}
			}
		}
	}
	return kind
}

// byCall is by for argument i of a call.
func (w *writes) byCall(c ssa.CallInstruction, i int, outer *types.Var) writeKind {
	if b, ok := c.Common().Value.(*ssa.Builtin); ok {
		if i == 0 && slices.Contains([]string{"copy", "delete", "clear"}, b.Name()) {
			return contentWritten
		}
		return 0
	}
	callee := c.Common().StaticCallee()
	if _, do := isDo(c); do || callee == nil {
		return 0
	}
	if body := canonicalBodyFn(callee); len(body.Blocks) > 0 && i < len(body.Params) {
		return w.by(body.Params[i], *body.Params[i].Referrers(), outer)
	}
	if e := w.st.argEffect(callee, i, useShared, true, nil); e&effectWrite != 0 {
		return assigned
	}
	return 0
}

// captured adds what the literal that mc makes writes of the variables that it captured and that ask says yes to.
func (w *writes) captured(mc *ssa.MakeClosure, ask func(ssa.Value) bool) {
	lit := mc.Fn.(*ssa.Function)
	for j, b := range mc.Bindings {
		if ask(b) {
			w.p.add(b, w.by(lit.FreeVars[j], *lit.FreeVars[j].Referrers(), nil))
		}
	}
}

// remember returns the answer of find to the question k, from m if it was asked before. A question that leads to itself
// has no answer there.
func remember[K comparable, V any](m *map[K]V, k K, find func() V) V {
	v, known := (*m)[k]
	if !known {
		if *m == nil {
			*m = map[K]V{}
		}
		(*m)[k] = v
		v = find()
		(*m)[k] = v
	}
	return v
}

// placeUses has the uses of the package variables and of the fields of structs in this package.
type placeUses struct {
	globals map[*ssa.Global][]ssa.Instruction
	fields  map[*types.Var][]ssa.Value // *ssa.FieldAddr and *ssa.Field
}

func (st *state) usesOfPlaces() *placeUses {
	if st.places != nil {
		return st.places
	}
	st.places = &placeUses{map[*ssa.Global][]ssa.Instruction{}, map[*types.Var][]ssa.Value{}}
	var opBuf [8]*ssa.Value
	for _, fn := range st.globalFns {
		if st.once.initOnly[fn] {
			continue
		}
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			field := func(x, of ssa.Value, i int) {
				f := fieldVar(of.Type(), i)
				st.places.fields[f] = append(st.places.fields[f], x)
			}
			switch x := ins.(type) {
			case *ssa.DebugRef:
				return
			case *ssa.FieldAddr:
				field(x, x.X, x.Field)
			case *ssa.Field:
				field(x, x.X, x.Field)
			}
			for _, op := range ins.Operands(opBuf[:0]) {
				g, ok := (*op).(*ssa.Global)
				if !ok {
					continue
				}
				if at := st.places.globals[g]; len(at) == 0 || at[len(at)-1] != ins {
					st.places.globals[g] = append(at, ins)
				}
			}
		})
	}
	return st.places
}

// touches calls f for the instructions among refs, and among those that use what they make of v, that read or write v,
// the address of a variable, or with kind contentWritten only what is in the map, slice or variable it refers to.
func touches(v ssa.Value, refs []ssa.Instruction, kind writeKind, f func(ssa.Instruction)) {
	of := func(v ssa.Value, kind writeKind) { touches(v, *v.Referrers(), kind, f) }
	loaded := kind == 0 // v was read already
	for _, r := range refs {
		switch x := r.(type) {
		case *ssa.UnOp:
			if x.Op != token.MUL {
				continue
			}
			switch x.Type().Underlying().(type) {
			case *types.Map, *types.Slice, *types.Pointer, *types.Interface:
				if kind == assigned {
					f(x)
				}
				if !loaded {
					of(x, 0)
				}
			default:
				f(x)
			}
		case *ssa.FieldAddr:
			if !loaded {
				of(x, kind)
			}
		case *ssa.IndexAddr:
			of(x, assigned)
		case *ssa.Slice:
			of(x, kind)
		case *ssa.Store:
			if x.Addr == v {
				f(x)
			}
		case *ssa.MapUpdate, *ssa.Lookup, *ssa.Range:
			f(x)
		case ssa.CallInstruction:
			if _, isBuiltin := x.Common().Value.(*ssa.Builtin); isBuiltin || !loaded {
				f(x)
			}
		}
	}
}

// otherUse looks for a use that makes a write count.
type otherUse struct {
	st *state
	// global is the package variable that leads to the memory, or nil if that is not known.
	global *ssa.Global
	// fine reports whether ins, which uses memory that root leads to, or calls a function or makes a literal that does, is
	// no such use. handed is that for ins, which gives the literal v to another function.
	fine   func(ins ssa.Instruction, root ssa.Value) bool
	handed func(ins ssa.Instruction, v ssa.Value) bool
	// by is the field or package variable that has the mutex or the Once, or nil.
	by *types.Var
	// within, if it is not nil, is the function given to the Once.
	within *ssa.Function
	above  map[funcRoot]bool // the answers of calledSo
}

type funcRoot struct {
	fn   *ssa.Function
	root ssa.Value
}

// of reports whether there is one of p.
func (o *otherUse) of(p *writtenPlace) bool {
	found := false
	at := func(root ssa.Value) func(ssa.Instruction) {
		return func(ins ssa.Instruction) { found = found || o.visible(ins, root) }
	}
	uses := o.st.usesOfPlaces()
	for f, kind := range p.fields {
		for _, v := range uses.fields[f] {
			if found {
				return true
			}
			if x, ok := v.(*ssa.Field); ok {
				at(rootOf(x.X))(x)
			} else {
				touches(v, *v.Referrers(), kind, at(rootOf(v)))
			}
		}
	}
	if p.global != nil {
		touches(p.global, uses.globals[p.global], p.kind, at(p.global))
	}
	return found
}

// visible reports whether ins, which uses memory that root leads to, may run where that is not fine.
func (o *otherUse) visible(ins ssa.Instruction, root ssa.Value) bool {
	fn := ins.Parent()
	if o.st.beforeStart(ins) || o.st.madeHere(root) || o.fine(ins, root) {
		return false
	}
	if c, ok := root.(*ssa.Call); ok && o.global != nil {
		if g, found, _ := ssautil.GlobalOriginOf(c, globalWalkBudget, o.st.returnsGlobal, o.st.mayHold); found && g.Global != nil {
			root = g.Global
		}
	}
	if g, ok := root.(*ssa.Global); ok && o.global != nil && g != o.global {
		return false
	}
	if _, isGo := ins.(*ssa.Go); isGo && o.st.once.initOnly[fn] {
		return true // it goes on when the initialisation is over
	}
	return o.calledSo(fn, root)
}

// calledSo reports whether fn, which uses memory that root leads to, may be called where that is not fine.
func (o *otherUse) calledSo(fn *ssa.Function, root ssa.Value) bool {
	return fn != o.within && remember(&o.above, funcRoot{fn, root}, func() bool { return o.findCall(fn, root) })
}

func (o *otherUse) findCall(fn *ssa.Function, root ssa.Value) bool {
	param, isParam := root.(*ssa.Parameter)
	if makers := o.st.makersOf(fn); makers != nil {
		if isParam {
			return false // who calls it is not looked for
		}
		return slices.ContainsFunc(makers, func(m litUse) bool { return o.litUsed(fn, m, root) })
	}
	sites := 0
	for _, site := range o.st.contracts.callSitesOf[fn] {
		sites++
		at := root
		if isParam {
			i := slices.Index(fn.Params, param)
			if i >= len(site.ins.Common().Args) {
				continue
			}
			at = rootOf(site.ins.Common().Args[i])
		}
		if o.visible(site.ins, at) {
			return true
		}
	}
	if sites > 0 {
		return false
	}
	// Nobody waits or locks. A parameter may be other memory, but for a struct that has the mutex or Once itself.
	return !isParam || o.by != nil && hasField(param.Type(), o.by)
}

// hasField reports whether t is a struct, or a pointer to one, with the field f, or with one in an embedded struct.
func hasField(t types.Type, f *types.Var) bool {
	s := structIn(t)
	if s == nil {
		return false
	}
	for in := range s.Fields() {
		if in.Origin() == f || in.Embedded() && !isPointer(in.Type()) && hasField(in.Type(), f) {
			return true
		}
	}
	return false
}

// litUsed is findCall for the use m of the literal, or of the wrapper of a method value, lit.
func (o *otherUse) litUsed(lit *ssa.Function, m litUse, root ssa.Value) bool {
	shared := false
	if free, ok := root.(*ssa.FreeVar); ok {
		mc, isClosure := m.v.(*ssa.MakeClosure)
		if !isClosure {
			return false
		}
		root = rootOf(mc.Bindings[slices.Index(lit.FreeVars, free)])
		shared = true
	}
	if g, ok := root.(*ssa.Global); ok && o.global != nil && g != o.global || o.handed(m.ins, m.v) {
		return false
	}
	if c, ok := m.ins.(ssa.CallInstruction); ok && c.Common().Value == m.v {
		return o.visible(m.ins, root)
	}
	if !shared && o.st.madeHere(root) || o.fine(m.ins, root) {
		return false
	}
	return o.st.once.initOnly[m.ins.Parent()] || o.calledSo(m.ins.Parent(), root) // the initialisation keeps it for later
}

// litUse is a use of v, a function literal or a method value.
type litUse struct {
	ins ssa.Instruction
	v   ssa.Value
}

// makersOf returns the uses of the literal or wrapper fn, or nil if it is another function.
func (st *state) makersOf(fn *ssa.Function) (out []litUse) {
	if fn.Parent() == nil && !isBoundMethodWrapper(fn) {
		return nil
	}
	out = []litUse{}
	if fn.Parent() != nil {
		out = usesOf(fn)
	}
	for _, mc := range st.contracts.closuresOf[fn] {
		out = append(out, usesOf(mc)...)
	}
	return out
}

// usesOf returns the uses of the function value v, but for that a literal is made with it. A parameter that a literal
// captured is in a variable.
func usesOf(v ssa.Value) (out []litUse) {
	seen := map[ssa.Value]bool{}
	var use func(v ssa.Value)
	use = func(v ssa.Value) {
		if seen[v] {
			return
		}
		seen[v] = true
		for _, r := range *v.Referrers() {
			switch x := r.(type) {
			case *ssa.DebugRef:
				continue
			case *ssa.ChangeType:
				use(x)
				continue
			case *ssa.MakeClosure:
				if x.Fn == v {
					continue
				}
			case *ssa.Store:
				if cell, ok := x.Addr.(*ssa.Alloc); ok && x.Val == v {
					for _, load := range loadsOf(cell) {
						use(load)
					}
					continue
				}
			}
			out = append(out, litUse{r, v})
		}
	}
	use(v)
	return out
}

// loadsOf returns the loads of a variable, also those in the literals that capture it.
func loadsOf(cell ssa.Value) (out []ssa.Value) {
	for _, r := range *cell.Referrers() {
		switch x := r.(type) {
		case *ssa.UnOp:
			out = append(out, x)
		case *ssa.MakeClosure:
			out = append(out, loadsOf(x.Fn.(*ssa.Function).FreeVars[slices.Index(x.Bindings, cell)])...)
		}
	}
	return out
}

// beforeStart reports whether ins runs during the initialisation of the package, or before it has started anything.
// What a goroutine does goes on.
func (st *state) beforeStart(ins ssa.Instruction) bool {
	if _, isGo := ins.(*ssa.Go); isGo {
		return false
	}
	if st.quietAll == nil {
		st.quietAll = st.quietFuncs(st.globalFns, false)
	}
	return st.once.initOnly[ins.Parent()] || st.quietAll.at(ins.Parent(), ins)
}

// rootOf returns the value that the memory of v is reached by: a parameter, a captured or package variable, new
// memory, or the value that something else gave.
func rootOf(v ssa.Value) ssa.Value {
	for range 9 { // p = p.next leads to itself
		v = memoryIn(v)
		switch x := v.(type) {
		case *ssa.MakeInterface:
			v = x.X
			continue
		case *ssa.TypeAssert:
			v = x.X
			continue
		case *ssa.Alloc: // a variable, maybe a parameter that a literal captured
			if from := soleStored(x); from != nil && isPointer(from.Type()) {
				v = from
				continue
			}
		}
		return v
	}
	return v
}

// madeHere reports whether v is new memory of the function that it is in.
func (st *state) madeHere(v ssa.Value) bool {
	k, t := 0, v.Type()
	if x, ok := v.(*ssa.Extract); ok {
		k, v = x.Index, x.Tuple
	}
	switch x := v.(type) {
	case *ssa.Alloc, *ssa.MakeMap, *ssa.MakeSlice, *ssa.Const:
		return true
	case *ssa.Call:
		callee := x.Call.StaticCallee()
		return callee != nil && st.summary(callee).isFreshResult(k) &&
			!slices.ContainsFunc(x.Call.Args, func(a ssa.Value) bool { // which it may be
				return !st.cls.Shareable(a.Type()) && types.Identical(a.Type(), t)
			})
	}
	return false
}
