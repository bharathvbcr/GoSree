package ownership

import (
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/kinds"
	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// Package variables that a sync.Once fills:
//
//	func get() *T { once.Do(func() { st = &T{} }); return st }
//
// SAFE006 does not report such a variable (root). Neither does a handler that calls get write it, and there one thing
// more is asked (filledOnce): that whoever uses the variable has waited for the Once. SAFE006 does not see a use
// that has not, and the report of the handler is the only one that such a race gets.

// onceWrites is what collectGlobalMutations found of the writes under a sync.Once.
type onceWrites struct {
	// owner has, for each function that only runs under one package-level (*sync.Once).Do, the function given to
	// that, and onceOf has the package variable of its Once (onceInitOwners).
	owner  map[*ssa.Function]*ssa.Function
	onceOf map[*ssa.Function]*ssa.Global
	// writers has the functions given to Do that write a variable, and others the variables written elsewhere too.
	writers map[*ssa.Global]map[*ssa.Function]bool
	others  map[*ssa.Global]bool

	initOnly map[*ssa.Function]bool // initFuncs
	waited   map[*ssa.Global]bool   // usedAfterOnce
}

// root returns the one function given to a (*sync.Once).Do under which all writes of g outside initialisation are
// made, or nil.
func (o *onceWrites) root(g *ssa.Global) *ssa.Function {
	seen := map[*ssa.Global]bool{}
	var of func(g *ssa.Global) *ssa.Function
	of = func(g *ssa.Global) *ssa.Function {
		seen[g] = true
		if o.others[g] || len(o.writers[g]) != 1 {
			return nil
		}
		for root := range o.writers[g] {
			// The Once itself must not be replaced.
			once := o.onceOf[root]
			if once == nil || o.others[once] || !seen[once] && len(o.writers[once]) > 0 && of(once) == nil {
				return nil
			}
			return root
		}
		return nil
	}
	return of(g)
}

// filledOnce reports whether fn writes g only as the function of a sync.Once that every use of g comes after.
func (st *state) filledOnce(g *ssa.Global, fn *ssa.Function) bool {
	if st.once == nil || st.once.owner[fn] == nil || st.once.owner[fn] != st.once.root(g) {
		return false
	}
	ok, known := st.once.waited[g]
	if !known {
		ok = st.usedAfterOnce(g, st.once.owner[fn])
		if st.once.waited == nil {
			st.once.waited = map[*ssa.Global]bool{}
		}
		st.once.waited[g] = ok
	}
	return ok
}

// usedAfterOnce reports whether each use of g outside initialisation and the function root comes after the call of Do
// that is given root, and none of them writes it in a way that SAFE006 does not see.
func (st *state) usedAfterOnce(g *ssa.Global, root *ssa.Function) bool {
	if token.IsExported(g.Name()) && g.Pkg.Pkg.Name() != "main" {
		return false
	}
	if !st.runsOnce(st.once.onceOf[root]) || !st.oneName(g, !st.fillsFurther(g, root)) {
		return false
	}
	calls := &onceCalls{st: st, root: root, does: map[*ssa.Function]bool{}, after: map[*ssa.Function]bool{}}
	for _, u := range st.usersOf(g) {
		if st.once.initOnly[u.fn] || st.once.owner[u.fn] == root {
			continue
		}
		w := st.walkOf(u.fn, true)
		w.uses[g] = useShared
		for _, ins := range u.at {
			if _, dbg := ins.(*ssa.DebugRef); dbg || isOnceField(ins) {
				continue
			}
			if !calls.before(ins) {
				return false
			}
			w.step(ins)
		}
		for _, v := range u.returned {
			w.mark(v, useShared)
		}
		if w.run()&effectWrite != 0 {
			return false
		}
	}
	return true
}

// fillsFurther reports whether the function root of a Once does more with g than to assign it: it may write what it has
// stored there, which others may know by another name.
func (st *state) fillsFurther(g *ssa.Global, root *ssa.Function) bool {
	for _, u := range st.usersOf(g) {
		if st.once.owner[u.fn] != root {
			continue
		}
		w := st.walkOf(u.fn, true)
		w.self, w.assigns = g, true
		w.uses[g] = useShared
		for _, ins := range u.at {
			w.step(ins)
		}
		if w.run()&effectWrite != 0 {
			return true
		}
	}
	return false
}

// runsOnce reports whether the Once in the package variable g, which is one, points to one or is a struct with one,
// is only used to call its methods. A function that gets its address may replace it, and then it runs again.
func (st *state) runsOnce(g *ssa.Global) bool {
	if token.IsExported(g.Name()) && g.Pkg.Pkg.Name() != "main" {
		return false
	}
	t := g.Type().(*types.Pointer).Elem()
	_, isStruct := t.Underlying().(*types.Struct)
	isStruct = isStruct && !isOnce(t)
	only := func(ins ssa.Instruction) bool {
		switch x := ins.(type) {
		case *ssa.DebugRef:
			return true
		case *ssa.FieldAddr:
			return isStruct && (!isOnce(deref(x.Type())) || onlyDoes(x))
		case *ssa.UnOp: // a pointer
			return isPointer(x.Type()) && isOnce(deref(x.Type())) && onlyDoes(x)
		case *ssa.Store: // one that initialises a pointer (onceWrites.others), with a Once of its own
			a, isNew := x.Val.(*ssa.Alloc)
			return isNew && !slices.ContainsFunc(*a.Referrers(), func(r ssa.Instruction) bool {
				_, dbg := r.(*ssa.DebugRef)
				return !dbg && r != ins
			})
		}
		return !isStruct && doesOnly(ins, g)
	}
	return !slices.ContainsFunc(st.usersOf(g), func(u globalUser) bool {
		return slices.ContainsFunc(u.at, func(ins ssa.Instruction) bool { return !only(ins) })
	})
}

func isOnce(t types.Type) bool { return kinds.QualifiedName(t) == "sync.Once" }

// onlyDoes reports whether v, the address of a Once, is only used to call its Do.
func onlyDoes(v ssa.Value) bool {
	return !slices.ContainsFunc(*v.Referrers(), func(r ssa.Instruction) bool { return !doesOnly(r, v) })
}

// doesOnly reports whether ins does no more with v, the address of a Once, than to call its Do.
func doesOnly(ins ssa.Instruction, v ssa.Value) bool {
	switch x := ins.(type) {
	case *ssa.DebugRef:
		return true
	case ssa.CallInstruction:
		callee := x.Common().StaticCallee()
		return callee != nil && calleeFullName(callee) == "(*sync.Once).Do" && x.Common().Args[0] == v
	}
	return false
}

// isOnceField reports whether ins only takes the address of a Once in a struct, to call its Do.
func isOnceField(ins ssa.Instruction) bool {
	f, ok := ins.(*ssa.FieldAddr)
	return ok && isOnce(deref(f.Type())) && onlyDoes(f)
}

// onceCalls finds what comes after the call of (*sync.Once).Do that is given root. The answers for a function that
// is still being asked about are no.
type onceCalls struct {
	st    *state
	root  *ssa.Function
	does  map[*ssa.Function]bool // the function has made the call at each return
	after map[*ssa.Function]bool // the function only runs after the call
}

// before reports whether the call was made whenever ins runs.
func (c *onceCalls) before(ins ssa.Instruction) bool {
	fn := ins.Parent()
	return dominatedBy(ins, c.makes) || c.ran(fn)
}

// dominatedBy reports whether ins comes after a call that makes holds for on every path through its function.
func dominatedBy(ins ssa.Instruction, makes func(*ssa.Call) bool) bool {
	for _, b := range ins.Parent().Blocks {
		if !b.Dominates(ins.Block()) {
			continue
		}
		for _, i := range b.Instrs {
			if i == ins {
				break
			}
			if call, ok := i.(*ssa.Call); ok && makes(call) {
				return true
			}
		}
	}
	return false
}

func (c *onceCalls) makes(call *ssa.Call) bool {
	callee := call.Call.StaticCallee()
	if callee == nil {
		return false
	}
	if calleeFullName(callee) == "(*sync.Once).Do" {
		return funcOf(call.Call.Args[1]) == c.root
	}
	if callee.Pkg != c.st.ssa.Pkg || len(callee.Blocks) == 0 {
		return false
	}
	does, known := c.does[callee]
	if !known {
		c.does[callee] = false
		does = true
		ssautil.ForEachInstr(callee, func(ins ssa.Instruction) {
			if _, ret := ins.(*ssa.Return); ret {
				does = does && dominatedBy(ins, c.makes)
			}
		})
		c.does[callee] = does
	}
	return does
}

// ran reports whether every place where fn is called, or made if it is a function literal, comes after the call.
func (c *onceCalls) ran(fn *ssa.Function) bool {
	after, known := c.after[fn]
	if known {
		return after
	}
	c.after[fn] = false
	if fn.Parent() != nil {
		after = !slices.ContainsFunc(*fn.Referrers(), func(ref ssa.Instruction) bool {
			_, dbg := ref.(*ssa.DebugRef)
			return !dbg && !c.before(ref)
		})
	} else if in := c.st.contracts; in != nil && !in.openCallers[fn] && len(in.callSitesOf[fn]) > 0 {
		after = !slices.ContainsFunc(in.callSitesOf[fn], func(site indexedCallSite) bool { return !c.before(site.ins) })
	}
	c.after[fn] = after
	return after
}

// The same for fields that a method fills under a sync.Once of the same struct:
//
//	func (l *lazy) get() *T { l.once.Do(func() { l.t = &T{} }); return l.t }

// fillsOnce reports whether ins makes a function literal that is only given to (*sync.Once).Do, for a Once that is a field
// of the struct that the literal captured, and that does nothing with the struct but to assign fields that are used
// after the Once everywhere else.
func (st *state) fillsOnce(ins ssa.Instruction) bool {
	mc, ok := ins.(*ssa.MakeClosure)
	if !ok {
		return false
	}
	fills, known := st.onceFills[mc]
	if !known {
		if st.onceFills == nil {
			st.onceFills = map[*ssa.MakeClosure]bool{}
		}
		fills = st.findOnceFill(mc)
		st.onceFills[mc] = fills
	}
	return fills
}

func (st *state) findOnceFill(mc *ssa.MakeClosure) bool {
	var do *ssa.Call
	for _, r := range *mc.Referrers() {
		if _, dbg := r.(*ssa.DebugRef); dbg {
			continue
		}
		c, ok := r.(*ssa.Call)
		if !ok || do != nil {
			return false
		}
		do = c
	}
	if do == nil {
		return false
	}
	once := onceField(do)
	lit := mc.Fn.(*ssa.Function)
	if once == nil || len(lit.AnonFuncs) > 0 {
		return false
	}
	base, ok := pathOf(once.X)
	named, isNamed := types.Unalias(deref(once.X.Type())).(*types.Named)
	if !ok || !isNamed || named.Obj().Pkg() != st.pass.Pkg || named.TypeArgs().Len()+named.TypeParams().Len() > 0 {
		return false
	}
	f := &onceFill{st: st, filled: map[int]bool{}}
	for j, b := range mc.Bindings {
		if b != base.root {
			if !st.cls.Shareable(deref(b.Type())) {
				return false
			}
			continue
		}
		f.of = lit.FreeVars[j]
		if !f.assignsOnly(lit.FreeVars[j], guardPath{lit.FreeVars[j], base.steps}) {
			return false
		}
	}
	filled := f.filled
	if !f.writesItsOwn() {
		return false
	}
	s := named.Underlying().(*types.Struct)
	for f := range filled {
		if s.Field(f).Exported() && st.pass.Pkg.Name() != "main" {
			return false
		}
	}
	return len(filled) > 0 && st.fieldsAfterOnce(named, filled, once.Field, lit)
}

func deref(t types.Type) types.Type {
	if p, ok := t.Underlying().(*types.Pointer); ok {
		return p.Elem()
	}
	return t
}

// onceField returns the field that holds the Once of a call of (*sync.Once).Do, or nil.
func onceField(call *ssa.Call) *ssa.FieldAddr {
	if callee := call.Call.StaticCallee(); callee == nil || calleeFullName(callee) != "(*sync.Once).Do" {
		return nil
	}
	f, _ := call.Call.Args[0].(*ssa.FieldAddr)
	return f
}

// onceFill is what a literal, given to Do, does with the struct that has the Once.
type onceFill struct {
	st     *state
	of     *ssa.FreeVar // which leads to the struct
	filled map[int]bool // the fields that it assigns
	stores []*ssa.Store // to them
	loads  []*ssa.UnOp  // of a field that leads to memory
}

// assignsOnly reports whether v, a captured variable or what is loaded from it on the way to the struct at base, is only
// used to assign fields of the struct, to read them, and to call functions of the package that do not write the struct
// or hand it on.
func (f *onceFill) assignsOnly(v ssa.Value, base guardPath) bool {
	here, ok := pathOf(v)
	if !ok {
		return false
	}
	for _, r := range *v.Referrers() {
		switch x := r.(type) {
		case *ssa.DebugRef:
		case *ssa.UnOp:
			if here == base || x.Op != token.MUL || !f.assignsOnly(x, base) {
				return false
			}
		case *ssa.Call:
			callee := x.Call.StaticCallee()
			if here != base || callee == nil || callee.Pkg != f.st.ssa.Pkg || len(callee.Blocks) == 0 || x.Call.Value == v {
				return false
			}
			for i, a := range x.Call.Args {
				if a == v && f.st.argEffect(callee, i, useShared, true, nil) != 0 {
					return false
				}
			}
		case *ssa.FieldAddr:
			if here != base {
				return false
			}
			for _, use := range *x.Referrers() {
				switch u := use.(type) {
				case *ssa.DebugRef:
				case *ssa.Store:
					if u.Addr != ssa.Value(x) {
						return false
					}
					f.filled[x.Field] = true
					f.stores = append(f.stores, u)
				case *ssa.UnOp:
					if !f.st.cls.Shareable(u.Type()) {
						f.loads = append(f.loads, u)
					}
				default:
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}

// writesItsOwn reports whether what the literal loads from a field again, to fill it further, is what it has stored
// there before, all of which is new and has no other name (nameWalk).
func (f *onceFill) writesItsOwn() bool {
	n := &nameWalk{st: f.st, g: f.of, made: map[ssa.Value]bool{}, given: map[ssa.Value]bool{}}
	for _, l := range f.loads {
		field, stored := l.X.(*ssa.FieldAddr).Field, false
		for _, s := range f.stores {
			if s.Addr.(*ssa.FieldAddr).Field != field {
				continue
			}
			if !n.madeFor(s.Val) {
				return false
			}
			stored = stored || s.Block() == l.Block() && slices.Index(l.Block().Instrs, ssa.Instruction(s)) < slices.Index(l.Block().Instrs, ssa.Instruction(l)) ||
				s.Block() != l.Block() && s.Block().Dominates(l.Block())
		}
		if !stored || !n.onlyHere(l) {
			return false
		}
	}
	return true
}

// fieldsAfterOnce reports whether the package, but for the literal lit, only assigns the fields of the struct type named
// in a new one, and else reads them after a call of Do for the Once in the field once of the same struct.
func (st *state) fieldsAfterOnce(named *types.Named, fields map[int]bool, once int, lit *ssa.Function) bool {
	does := map[frameParam]bool{}
	var after func(ins ssa.Instruction, base guardPath) bool
	// makes reports whether call is of Do for the struct at base, or of a function of the package that does it.
	makes := func(call *ssa.Call, base guardPath) bool {
		if f := onceField(call); f != nil {
			p, ok := structPath(f.X)
			return ok && f.Field == once && p == base && types.Identical(deref(f.X.Type()), named)
		}
		callee := call.Call.StaticCallee()
		if callee == nil || callee.Pkg != st.ssa.Pkg || len(callee.Blocks) == 0 || len(callee.Params) != len(call.Call.Args) {
			return false
		}
		for i, a := range call.Call.Args {
			if p, ok := structPath(a); !ok || p != base || !types.Identical(deref(a.Type()), named) {
				continue
			}
			k := frameParam{frame{fn: callee}, callee.Params[i]}
			done, known := does[k]
			if !known {
				does[k] = false
				done = true
				ssautil.ForEachInstr(callee, func(ins ssa.Instruction) {
					if _, ret := ins.(*ssa.Return); ret {
						done = done && after(ins, guardPath{root: callee.Params[i]})
					}
				})
				does[k] = done
			}
			if done {
				return true
			}
		}
		return false
	}
	after = func(ins ssa.Instruction, base guardPath) bool {
		return dominatedBy(ins, func(call *ssa.Call) bool { return makes(call, base) })
	}
	var returned funcQueue // what these functions return leads to the fields
	for _, fn := range st.globalFns {
		if fn == lit {
			continue
		}
		ok := true
		w := st.walkOf(fn, true)
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			switch x := ins.(type) {
			case *ssa.UnOp:
				ok = ok && (x.Op != token.MUL || !types.Identical(x.Type(), named))
			case *ssa.Store:
				_, fresh := x.Addr.(*ssa.Alloc)
				ok = ok && (fresh || !types.Identical(x.Val.Type(), named))
			case *ssa.Field:
				ok = ok && !types.Identical(x.X.Type(), named)
			case *ssa.ChangeType: // what has another type is not looked for
				ok = ok && !types.Identical(deref(x.X.Type()), named) && !types.Identical(deref(x.Type()), named)
			case *ssa.Convert:
				ok = ok && !types.Identical(deref(x.X.Type()), named) && !types.Identical(deref(x.Type()), named)
			case *ssa.FieldAddr:
				if !ok || !types.Identical(deref(x.X.Type()), named) {
					return
				}
				if x.Field == once { // a Once that is assigned runs again
					ok = !slices.ContainsFunc(*x.Referrers(), func(r ssa.Instruction) bool {
						_, dbg := r.(*ssa.DebugRef)
						do, isCall := r.(*ssa.Call)
						return !dbg && (!isCall || onceField(do) != x)
					})
				}
				if !fields[x.Field] {
					return
				}
				base, known := structPath(x.X)
				for _, r := range *x.Referrers() {
					switch u := r.(type) {
					case *ssa.DebugRef:
					case *ssa.Store:
						_, fresh := x.X.(*ssa.Alloc)
						ok = ok && fresh && u.Addr == ssa.Value(x)
					case *ssa.UnOp:
						ok = ok && known && after(u, base)
						w.mark(u, useShared)
					default:
						ok = false
					}
				}
			}
		})
		e := w.run()
		if !ok || e&effectWrite != 0 {
			return false
		}
		if e&effectReturns != 0 {
			returned.add(fn)
		}
	}
	for fn := returned.next(); fn != nil; fn = returned.next() {
		if fn.Parent() != nil || st.contracts == nil {
			return false // who calls it is not looked for
		}
		for _, site := range st.contracts.callSitesOf[fn] {
			call, ok := site.ins.(*ssa.Call)
			if !ok {
				continue
			}
			w := st.walkOf(call.Parent(), true)
			w.mark(call, useShared)
			e := w.run()
			if e&effectWrite != 0 {
				return false
			}
			if e&effectReturns != 0 {
				returned.add(call.Parent())
			}
		}
	}
	return true
}

// structPath is pathOf, where a parameter that a literal captured, and which is in a variable for that, is the
// parameter.
func structPath(v ssa.Value) (guardPath, bool) {
	p, ok := pathOf(v)
	cell, isCell := p.root.(*ssa.Alloc)
	if !ok || !isCell || !strings.HasPrefix(p.steps, "*") {
		return p, ok
	}
	for _, r := range *cell.Referrers() {
		if s, isStore := r.(*ssa.Store); isStore && s.Addr == ssa.Value(cell) {
			if param, isParam := s.Val.(*ssa.Parameter); isParam {
				return guardPath{param, p.steps[1:]}, true // pathOf goes through a variable only if it is stored to once
			}
		}
	}
	return p, true
}
