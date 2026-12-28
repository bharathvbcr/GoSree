package ownership

import (
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// Harm to what the function of a sync.Once stores.
//
// A write in that function is in order with every use after a Do, as long as those only read. So the write is only
// reported if two accesses after a Do are seen that race: a write and another access to the same memory, not both under a
// lock, one of them in a handler and the other in a handler or in a goroutine that nothing waits for. A write in a handler
// that is under no lock races with itself. When any other function runs is not known: a setter may be called before the
// server starts.
//
// The same memory is what is reached by the same steps (accessSearch) from the field or variable that the Do writes, in a
// receiver, an argument or a result that is followed from call to call. It may also be reached from another field of the
// same struct, a package variable or a local variable, if the Do puts the very same value there or takes it from there.
// The struct that has the field must be seen to be one that requests share (sharedOwner): in a method that is also called
// for a struct which a request made for itself, nothing is taken for harm.
//
// Nothing is matched by the type or the name of a field, and memory that is found through a copy of a struct, in an
// element of another map or slice, or by a callback does not count: docs/RULES.md says what is missed so.

type harmKey struct {
	f    *types.Var
	cell *ssa.Alloc
	rel  onceRel
}

// onceHarm reports whether harm is seen to the memory at v, or to what it leads to, which the function of a Do of the Once
// that rel names writes. It is part of the field f or the local variable cell, one of the two, whose address is at, or of
// the memory that this leads to.
func (st *state) onceHarm(f *types.Var, cell *ssa.Alloc, rel onceRel, v, at ssa.Value) bool {
	harmed := remember(&st.onceHarms, harmKey{f, cell, rel}, func() []string {
		h := &harmSearch{st: st, x: st.onceIndex(), f: f, cell: cell, rel: rel, inDo: map[*ssa.Function]bool{}}
		return h.seen()
	})
	written := wayBetween(at, v)
	return slices.ContainsFunc(harmed, func(path string) bool { return samePlace(path, written) || goesOn(written, path) })
}

// wayBetween returns the steps from the address at to v, which is reached from it as eachField does.
func wayBetween(at, v ssa.Value) (way string) {
	s := &seenSearch{accessSearch: &accessSearch{}}
	for v != at {
		var from ssa.Value
		switch x := v.(type) {
		case *ssa.FieldAddr:
			from = x.X
		case *ssa.IndexAddr:
			from = x.X
		case *ssa.Slice:
			from = x.X
		case *ssa.ChangeType:
			from = x.X
		case *ssa.UnOp:
			from = x.X
		default: // another name of the local variable
			return way
		}
		way = s.wayFrom(from, v, way)
		v = from
	}
	return way
}

// goesOn reports whether the path to goes on from the place at path from.
func goesOn(from, to string) bool {
	for from != "" {
		x, restFrom, _ := strings.Cut(from, ";")
		y, restTo, _ := strings.Cut(to, ";")
		if x != y && (x != "[]" || !strings.HasPrefix(y, "[")) && (y != "[]" || !strings.HasPrefix(x, "[")) {
			return false
		}
		from, to = restFrom, restTo
	}
	return true
}

type harmSearch struct {
	st   *state
	x    *onceIndex
	f    *types.Var
	cell *ssa.Alloc
	rel  onceRel
	// inDo has the functions that use the memory and run only in a Do of the Once.
	inDo map[*ssa.Function]bool
	// The memory is also reached from these: other fields of the same struct, package variables and local variables.
	fields  []*types.Var
	globals []*ssa.Global
	cells   []*ssa.Alloc
}

// harmAccess is an access to the memory after a Do.
type harmAccess struct {
	owner                  string // the struct that has the field: see sharedOwner
	path                   string // from the field or variable
	write, locked, handler bool
	own                    bool // by a local variable: what it holds may not be what the Do stored
}

// seen returns the paths of the memory that is harmed.
func (h *harmSearch) seen() []string {
	var starts []*ssa.Function
	for _, v := range h.uses() {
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
	for _, v := range h.uses() {
		if h.inDo[functionOf(v)] {
			h.sameValue(v)
		}
	}
	for _, f := range h.fields {
		for _, ins := range h.x.fields[f] {
			starts = append(starts, ins.Parent())
		}
	}
	for _, c := range h.cells {
		for _, v := range namesOf(c) {
			starts = append(starts, functionOf(v))
		}
	}
	if len(h.globals) > 0 {
		starts = append(starts, h.st.fns...)
	}
	return harmful(h.accesses(h.x.withCallers(starts)))
}

// uses returns the addresses of the field, or the names of the variable.
func (h *harmSearch) uses() (out []ssa.Value) {
	if h.f == nil {
		return namesOf(h.cell)
	}
	for _, ins := range h.x.fields[h.f] {
		out = append(out, ins.(*ssa.FieldAddr))
	}
	return out
}

// harmful returns the paths of the memory where two of these accesses race.
func harmful(all map[harmAccess]bool) (paths []string) {
	for w := range all {
		if !w.write {
			continue
		}
		if w.handler && !w.locked && !w.own {
			paths = append(paths, w.path)
		}
		for a := range all {
			if (w.handler || a.handler) && !(w.locked && a.locked) && !(w.own && a.own) && sameOwner(w.owner, a.owner) && samePlace(w.path, a.path) {
				paths = append(paths, longer(w.path, a.path))
			}
		}
	}
	return paths
}

// longer returns the longer one of two paths of samePlace, which leads to a part of the other.
func longer(a, b string) string {
	if strings.Count(a, ";") < strings.Count(b, ";") {
		return b
	}
	return a
}

// samePlace reports whether the paths a and b lead to the same memory, or one to a part of the other.
func samePlace(a, b string) bool {
	for a != "" && b != "" {
		x, restA, _ := strings.Cut(a, ";")
		y, restB, _ := strings.Cut(b, ";")
		if x == "?" || y == "?" || x != y && x != "[]" && y != "[]" {
			return false
		}
		a, b = restA, restB
	}
	return !strings.ContainsAny(a+b, "*?")
}

// sameValue looks for other places that have the value which a function of the Do stores at v.
func (h *harmSearch) sameValue(v ssa.Value) {
	for _, ref := range *v.Referrers() {
		s, ok := ref.(*ssa.Store)
		if !ok || s.Addr != v || !mayReferenceMemory(s.Val.Type()) || composite(s.Val.Type()) {
			continue
		}
		val, cells := storedValue(s.Val)
		if c, ok := val.(*ssa.Const); ok && c.IsNil() {
			continue
		}
		for _, c := range cells {
			if !h.inDo[c.Parent()] && c != h.cell {
				h.cells = append(h.cells, c)
			}
		}
		if load, ok := val.(*ssa.UnOp); ok && load.Op == token.MUL {
			h.alsoAt(load.X, v)
		}
		var fns []*ssa.Function
		for fn := range h.inDo {
			fns = append(fns, fn)
			fns = append(fns, fn.AnonFuncs...)
		}
		for _, fn := range fns {
			ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
				if other, ok := ins.(*ssa.Store); ok && other != s {
					if o, _ := storedValue(other.Val); o == val {
						h.alsoAt(other.Addr, v)
					}
				}
			})
		}
	}
}

// alsoAt takes note that what is at the address v of the field or variable is at addr too.
func (h *harmSearch) alsoAt(addr, v ssa.Value) {
	switch addr := addr.(type) {
	case *ssa.Global:
		if addr.Pkg == h.st.ssa.Pkg && !slices.Contains(h.globals, addr) {
			h.globals = append(h.globals, addr)
		}
	case *ssa.FieldAddr:
		fa, ok := v.(*ssa.FieldAddr)
		if !ok {
			return
		}
		s, isStruct := derefStruct(addr.X.Type())
		p, ok := h.x.outer(addr.X)
		if q, same := h.x.outer(fa.X); isStruct && ok && same && p == q {
			if f := s.Field(addr.Field).Origin(); f != h.f && !slices.Contains(h.fields, f) {
				h.fields = append(h.fields, f)
			}
		}
	}
}

// storedValue returns what v is a copy of, and the variables, each set once, that it is loaded from.
func storedValue(v ssa.Value) (val ssa.Value, cells []*ssa.Alloc) {
	for {
		switch x := v.(type) {
		case *ssa.ChangeType:
			v = x.X
			continue
		case *ssa.UnOp:
			cell := cellAt(x.X)
			if x.Op != token.MUL || cell == nil || slices.Contains(cells, cell) {
				break
			}
			if val := soleStored(cell); val != nil {
				cells = append(cells, cell)
				v = val
				continue
			}
		}
		return v, cells
	}
}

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

// Another place that has the same value is named by one of these, for the place itself. What it leads to has the path that
// it has from the field or variable.
const (
	otherPlace = "=;"
	otherCell  = "=own;"
)

// place is accessSearch.root.
func (h *harmSearch) place(v ssa.Value) (path string, ok bool) {
	switch v := v.(type) {
	case *ssa.FieldAddr:
		if h.f == nil && len(h.fields) == 0 {
			return "", false
		}
		s, ok := derefStruct(v.X.Type())
		if !ok {
			return "", false
		}
		f := s.Field(v.Field).Origin()
		other := slices.Contains(h.fields, f)
		if !other && (h.f == nil || f != h.f) {
			return "", false
		}
		h.x.concurrent(h.st)
		owner := h.x.sharedOwner(v.X)
		if owner == "" {
			return "", false
		}
		if other {
			return owner + otherPlace, true
		}
		return owner, true
	case *ssa.Global:
		return otherPlace, slices.Contains(h.globals, v)
	case *ssa.Alloc:
		return h.cellPlace(v)
	case *ssa.FreeVar:
		if h.cell != nil || len(h.cells) > 0 {
			return h.cellPlace(cellOfFreeVar(v))
		}
	}
	return "", false
}

func (h *harmSearch) cellPlace(cell *ssa.Alloc) (path string, ok bool) {
	if cell != nil && cell == h.cell {
		return "", true
	}
	return otherCell, cell != nil && slices.Contains(h.cells, cell)
}

// beforeUse reports whether ins, in the function that has the variable cell, runs before a literal captures it.
func beforeUse(cell *ssa.Alloc, ins ssa.Instruction) bool {
	return cell != nil && ins.Parent() == cell.Parent() && !slices.ContainsFunc(*cell.Referrers(), func(ref ssa.Instruction) bool {
		mc, ok := ref.(*ssa.MakeClosure)
		return ok && ssautil.ReachableAfter(mc)(ins)
	})
}

// accesses returns the accesses to the memory, in starts and what they call, other than in a Do.
func (h *harmSearch) accesses(starts []*ssa.Function) map[harmAccess]bool {
	out := map[harmAccess]bool{}
	handlers, started := h.x.concurrent(h.st)
	handler := false
	s := h.st.newSearch()
	s.accessSearch = &accessSearch{root: h.place, each: func(a seenAccess) {
		if h.inOnce(a.ins.Parent()) || beforeUse(h.cell, a.ins) {
			return
		}
		at := harmAccess{path: strings.TrimPrefix(a.path, givenMemory), write: a.write, locked: a.locked, handler: handler}
		if strings.HasPrefix(at.path, ownerStep) {
			at.owner, at.path, _ = strings.Cut(at.path, ";")
		}
		if rest, other := strings.CutPrefix(at.path, otherPlace); other {
			at.path = rest
		} else if at.path, at.own = strings.CutPrefix(at.path, otherCell); !at.own {
			out[at] = true
			return
		}
		if at.own && slices.ContainsFunc(h.cells, func(c *ssa.Alloc) bool { return beforeUse(c, a.ins) }) {
			return
		}
		if strings.HasPrefix(at.path, wayLoad) { // else it is the other place itself
			out[at] = true
		}
	}}
	// A function is only gone into once with the same arguments. What a handler reaches is to be seen as that.
	isHandler := func(fn *ssa.Function) bool { return handlers[canonicalBodyFn(fn)] }
	starts = slices.Concat(slices.DeleteFunc(slices.Clone(starts), func(fn *ssa.Function) bool { return !isHandler(fn) }), slices.DeleteFunc(slices.Clone(starts), isHandler))
	for _, fn := range starts {
		if !isHandler(fn) && !started[canonicalBodyFn(fn)] || h.inOnce(fn) {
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
		handler = isHandler(fn)
		s.under = h.x.calledLocked(h.st, fn, false, map[*ssa.Function]bool{})
		s.underRead = s.under || h.x.calledLocked(h.st, fn, true, map[*ssa.Function]bool{})
		s.walk(f)
	}
	return out
}

// concurrent returns the functions that run in a handler which this package registers, and those that run in a goroutine
// that it starts and does not wait for: each with what it calls each time.
func (x *onceIndex) concurrent(st *state) (handlers, started map[*ssa.Function]bool) {
	if x.handlers != nil {
		return x.handlers, x.started
	}
	x.handlers, x.started, x.roots = map[*ssa.Function]bool{}, map[*ssa.Function]bool{}, map[*ssa.Function]bool{}
	for _, fn := range st.fns {
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			sp, ok := st.spawnOf(fn, ins)
			if !ok {
				return
			}
			if sp.Repeated {
				bodies, _ := st.handlerRoots(sp)
				for _, b := range bodies {
					x.roots[canonicalBodyFn(b.fn)] = true
					callsEach(b.fn, x.handlers)
				}
				return
			}
			if f := funcOf(sp.fn); f != nil && sp.Wait == "" && !isAwaited(ins, canonicalBodyFn(f)) {
				callsEach(f, x.started)
			}
		})
	}
	x.perRequest = x.mayRun(st, x.roots)
	return x.handlers, x.started
}

// mayRun returns the functions from, and all that they may run: what they call or only mention, and every method that has
// the name of one which is called through an interface.
func (x *onceIndex) mayRun(st *state, from map[*ssa.Function]bool) map[*ssa.Function]bool {
	out, names := map[*ssa.Function]bool{}, map[string]bool{}
	var todo []*ssa.Function
	add := func(fn *ssa.Function) {
		if fn = canonicalBodyFn(fn); fn != nil && !out[fn] {
			out[fn] = true
			todo = append(todo, fn)
		}
	}
	for fn := range from {
		add(fn)
	}
	for len(todo) > 0 {
		fn := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			for _, op := range ins.Operands(nil) {
				if f, ok := (*op).(*ssa.Function); ok {
					add(f)
				}
			}
			if c, ok := ins.(ssa.CallInstruction); ok && c.Common().IsInvoke() && !names[c.Common().Method.Name()] {
				names[c.Common().Method.Name()] = true
				for _, f := range st.fns {
					if f.Signature.Recv() != nil && names[f.Name()] {
						add(f)
					}
				}
			}
		})
	}
	return out
}

// callsEach adds fn, and the functions that it calls each time, to out.
func callsEach(fn *ssa.Function, out map[*ssa.Function]bool) {
	todo := []*ssa.Function{fn}
	for len(todo) > 0 {
		fn := canonicalBodyFn(todo[len(todo)-1])
		if todo = todo[:len(todo)-1]; fn == nil || out[fn] {
			continue
		}
		out[fn] = true
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			if c, ok := ins.(ssa.CallInstruction); ok && isUnconditional(ins) {
				todo = append(todo, c.Common().StaticCallee())
			}
		})
	}
}

// isAwaited reports whether something may wait for the goroutine that runs fn from ins on: fn sends, closes a channel or calls
// a Done, or the function of ins receives or calls a Wait after it.
func isAwaited(ins ssa.Instruction, fn *ssa.Function) bool {
	tells := func(ssa.Instruction) bool { return true }
	return hasInstr(fn, func(i ssa.Instruction) bool {
		_, sends := i.(*ssa.Send)
		return sends || isCallOf(i, "close") || isCallOf(i, "Done") && i.(ssa.CallInstruction).Common().Signature().Results().Len() == 0
	}, tells) || hasInstr(ins.Parent(), func(i ssa.Instruction) bool {
		if op, ok := i.(*ssa.UnOp); ok {
			return op.Op == token.ARROW
		}
		_, selects := i.(*ssa.Select)
		return selects || isCallOf(i, "Wait")
	}, func(i ssa.Instruction) bool {
		_, deferred := i.(*ssa.Defer)
		return deferred || ssautil.ReachableAfter(ins)(i)
	})
}

// hasInstr reports whether fn, or a literal in it, has an instruction that is and counts.
func hasInstr(fn *ssa.Function, is, counts func(ssa.Instruction) bool) (found bool) {
	ssautil.ForEachInstr(fn, func(i ssa.Instruction) { found = found || is(i) && counts(i) })
	return found || slices.ContainsFunc(fn.AnonFuncs, func(lit *ssa.Function) bool {
		return hasInstr(lit, is, func(ssa.Instruction) bool { return true })
	})
}

// isCallOf reports whether ins calls a function, method or builtin that has one of these names.
func isCallOf(ins ssa.Instruction, names ...string) bool {
	c, ok := ins.(ssa.CallInstruction)
	if !ok {
		return false
	}
	name := ""
	switch f := c.Common().Value.(type) {
	case *ssa.Builtin:
		name = f.Name()
	case *ssa.Function:
		name = f.Name()
	}
	if c.Common().IsInvoke() {
		name = c.Common().Method.Name()
	}
	return slices.Contains(names, name)
}

// inOnce reports whether fn runs in a Do.
func (h *harmSearch) inOnce(fn *ssa.Function) bool {
	for f := fn; f != nil; f = f.Parent() {
		if h.inDo[f] || h.x.inAnyDo(f, map[*ssa.Function]bool{}) {
			return true
		}
	}
	return false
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
	uses := x.uses[fn]
	if !inMain(fn) || x.invoked[fn.Name()] {
		uses = x.usesOf(fn)
	}
	return len(uses) > 0 && !slices.ContainsFunc(uses, func(u fnUse) bool { return !by(u) })
}

// inMain reports whether fn is in a main package, where nothing outside calls a function because its name is exported.
func inMain(fn *ssa.Function) bool { return fn.Pkg != nil && fn.Pkg.Pkg.Name() == "main" }

// inAnyDo reports whether fn runs only in functions given to the Do of a Once, whichever that is.
func (x *onceIndex) inAnyDo(fn *ssa.Function, seen map[*ssa.Function]bool) bool {
	if seen[fn] {
		return true
	}
	seen[fn] = true
	return x.onlyBy(fn, func(u fnUse) bool { return u.kind == useDo || u.kind == useCall && x.inAnyDo(u.ins.Parent(), seen) })
}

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

// A path that starts at a field begins with a step that says which struct has the field: ownerStep, then the type and the
// path that the struct is reached by, and the value that this path starts from if it is known.
const (
	ownerStep     = "@"
	severalOwners = ownerStep + "*;"
)

// sharedOwner returns that step for the struct that base points to, if it is seen to be one that requests share, else "".
func (x *onceIndex) sharedOwner(base ssa.Value) string {
	p, ok := x.outer(base)
	if !ok {
		return ""
	}
	owner, ok := x.ownerAt(p, map[guardPath]bool{})
	if !ok {
		return ""
	}
	return owner
}

// ownerAt follows p to where it comes from, which has to be a package variable or a value that is made where no request runs.
// For a parameter that goes for each call in the package. The owner is "" if p leads back to what is in seen.
func (x *onceIndex) ownerAt(p guardPath, seen map[guardPath]bool) (owner string, ok bool) {
	if seen[p] {
		return "", true
	}
	seen[p] = true
	named := func(id string) (string, bool) {
		t := strings.ReplaceAll(types.TypeString(p.root.Type(), nil), ";", ",")
		return ownerStep + t + "|" + p.steps + "|" + id + ";", true
	}
	if g, ok := p.root.(*ssa.Global); ok {
		return named(g.Name())
	}
	fn := functionOf(p.root)
	if fn == nil || len(seen) > maxOnceCalls {
		return "", false
	}
	// from adds one value that the struct may be.
	from := func(v ssa.Value) bool {
		q, ok := x.outer(v)
		if !ok {
			return false
		}
		one, ok := x.ownerAt(guardPath{q.root, q.steps + p.steps}, seen)
		switch {
		case !ok:
			return false
		case owner == "" || one != "" && one != severalOwners && strings.HasSuffix(owner, "|;") && sameOwner(owner, one):
			owner = one
		case one != "" && !sameOwner(owner, one):
			owner = severalOwners
		}
		return true
	}
	switch root := p.root.(type) {
	case *ssa.Parameter:
		i := slices.Index(fn.Params, root)
		handler := x.roots[canonicalBodyFn(fn)]
		if handler && (i > 0 || fn.Signature.Recv() == nil) || !handler && x.invoked[fn.Name()] {
			return "", false
		}
		for _, u := range x.uses[fn] {
			switch {
			case u.kind == useDo || handler && u.kind != useCall && u.kind != useGo:
			case u.kind != useCall && u.kind != useGo || i >= len(u.args) || !from(u.args[i]):
				return "", false
			}
		}
		if owner == "" && handler {
			return named("")
		}
		if len(x.uses[fn]) > 0 {
			return owner, true
		} // else another package calls it
	case *ssa.FreeVar: // of the wrapper of a method value
		i := slices.Index(fn.FreeVars, root)
		for _, u := range x.uses[fn] {
			if u.kind != useDo && (u.mc == nil || !from(u.mc.Bindings[i])) {
				return "", false
			}
		}
		return owner, true
	case *ssa.Call:
		callee := canonicalBodyFn(root.Call.StaticCallee())
		if callee == nil || callee.Pkg != fn.Pkg || callee.Signature.Results().Len() != 1 {
			break
		}
		all := len(callee.Blocks) > 0
		for _, b := range callee.Blocks {
			if ret, ok := lastInstr(b).(*ssa.Return); ok {
				c, isConst := ret.Results[0].(*ssa.Const)
				all = all && (isConst && c.IsNil() || from(ret.Results[0]))
			}
		}
		if all && owner != "" {
			return owner, true
		}
	}
	if x.perRequest[canonicalBodyFn(fn)] {
		return "", false
	}
	return named(fn.String() + "." + p.root.Name())
}

// sameOwner reports whether two of these steps say the same struct, as far as that is known. A path without one starts at a
// variable.
func sameOwner(a, b string) bool {
	if a == "" || b == "" {
		return true
	}
	if a == severalOwners || b == severalOwners {
		return false
	}
	x, y := strings.Split(strings.TrimSuffix(a, ";"), "|"), strings.Split(strings.TrimSuffix(b, ";"), "|")
	return x[0] == y[0] && x[1] == y[1] && (x[1] != "" || x[2] == y[2] || x[2] == "" || y[2] == "")
}
