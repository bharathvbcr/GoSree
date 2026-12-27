package ownership

import (
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// Package variables that a sync.Once fills:
//
//	func get() *T { once.Do(func() { st = &T{} }); return st }
//
// SAFE006 does not report such a variable (root). A handler that calls get does not write it either, whatever the
// function given to Do does with it, and nor does it write a field that a method fills under a Once:
//
//	func (l *lazy) get() *T { l.once.Do(func() { l.t = &T{} }); return l.t }
//
// unless the package is seen to use what is filled before the Once, or to write it elsewhere (excuse.go).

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

// onceFill is a function that is given to (*sync.Once).Do.
type onceFill struct {
	fn    *ssa.Function
	calls []*ssa.Call          // of Do
	early map[*ssa.Global]bool // otherwiseUsed; for nil, of the memory that fn captured
}

// isDo reports whether ins is a call of (*sync.Once).Do.
func isDo(ins ssa.Instruction) (*ssa.Call, bool) {
	c, ok := ins.(*ssa.Call)
	if !ok {
		return nil, false
	}
	callee := c.Call.StaticCallee()
	return c, callee != nil && calleeFullName(callee) == "(*sync.Once).Do"
}

// onceVar returns the field or package variable that has the Once of a call of Do, or nil.
func onceVar(do *ssa.Call) *types.Var {
	v := do.Call.Args[0]
	if load, ok := v.(*ssa.UnOp); ok {
		v = load.X
	}
	switch x := v.(type) {
	case *ssa.FieldAddr:
		return fieldVar(x.X.Type(), x.Field)
	case *ssa.Global:
		f, _ := x.Object().(*types.Var)
		return f
	}
	return nil
}

// givenTo returns the function that a call of Do is given: the method, for a method value.
func givenTo(do *ssa.Call) *ssa.Function {
	fn := funcOf(do.Call.Args[1])
	if m := methodBehind(fn); m != nil {
		return m
	}
	return canonicalBodyFn(fn)
}

// fillOf returns what fn is given to: a Once that others can have too. It is nil if fn is also run in another way.
func (st *state) fillOf(fn *ssa.Function) *onceFill {
	if st.onceFills == nil {
		st.onceFills = map[*ssa.Function]*onceFill{}
		for _, in := range st.globalFns {
			ssautil.ForEachInstr(in, func(ins ssa.Instruction) {
				do, ok := isDo(ins)
				if !ok {
					return
				}
				given := givenTo(do)
				if _, own := rootOf(do.Call.Args[0]).(*ssa.Alloc); own || given == nil {
					return
				}
				f := st.onceFills[given]
				if f == nil {
					f = &onceFill{fn: given}
					st.onceFills[given] = f
				}
				f.calls = append(f.calls, do)
			})
		}
	}
	return st.onceFills[fn]
}

// ranBy returns the fill that fn is, or is only run by.
func (st *state) ranBy(fn *ssa.Function) *onceFill {
	return remember(&st.onceRuns, fn, func() *onceFill {
		var by []*onceFill
		if f := st.fillOf(fn); f != nil {
			by = append(by, f)
		}
		from := func(ins ssa.Instruction) {
			_, isGo := ins.(*ssa.Go)
			if _, spawns := st.spawnOf(ins.Parent(), ins); spawns || isGo {
				by = append(by, nil)
			} else {
				by = append(by, st.ranBy(ins.Parent()))
			}
		}
		if fn.Parent() == nil {
			for _, site := range st.contracts.callSitesOf[fn] {
				if !st.once.initOnly[site.caller] && !isBoundMethodWrapper(site.caller) {
					from(site.ins)
				}
			}
		} else if by == nil {
			for _, u := range st.makersOf(fn) {
				from(u.ins)
			}
		}
		if len(by) == 0 || slices.ContainsFunc(by, func(f *onceFill) bool { return f != by[0] }) {
			return nil
		}
		return by[0]
	})
}

// filledOnce reports whether fn writes the package variable g only as the function of a sync.Once.
func (st *state) filledOnce(g *ssa.Global, fn *ssa.Function) bool {
	if st.once == nil || st.contracts == nil || g.Pkg != st.ssa.Pkg {
		return false
	}
	f := st.ranBy(canonicalBodyFn(fn))
	return f != nil && !st.otherwiseUsed(f, g, func(w *writes) {
		at := slices.DeleteFunc(slices.Clone(st.usesOfPlaces().globals[g]), func(ins ssa.Instruction) bool { return st.ranBy(ins.Parent()) != f })
		w.p.add(g, w.by(g, at, nil))
	})
}

// fillsOnce reports whether ins makes a literal or method value that is only given to a sync.Once, and that is no write
// of what it captured.
func (st *state) fillsOnce(ins ssa.Instruction) bool {
	mc, ok := ins.(*ssa.MakeClosure)
	if !ok || st.once == nil || st.contracts == nil {
		return false
	}
	var f *onceFill
	for _, u := range usesOf(mc) {
		do, ok := isDo(u.ins)
		if !ok {
			return false
		}
		if f = st.fillOf(givenTo(do)); f == nil {
			return false
		}
	}
	return f != nil && !st.otherwiseUsed(f, nil, func(w *writes) { w.captured(mc, func(ssa.Value) bool { return true }) })
}

// otherwiseUsed reports whether the package is seen to use what f writes before the Once, or to write it elsewhere. global
// is the package variable that leads to it, or nil. find finds what that is.
func (st *state) otherwiseUsed(f *onceFill, global *ssa.Global, find func(*writes)) bool {
	once := onceVar(f.calls[0])
	o := &otherUse{st: st, global: global, by: once, within: f.fn}
	o.fine = func(ins ssa.Instruction, root ssa.Value) bool { return st.afterOnce(ins, root, f, once) }
	o.handed = func(ins ssa.Instruction, _ ssa.Value) bool {
		do, ok := isDo(ins)
		return ok && givenTo(do) == f.fn
	}
	return remember(&f.early, global, func() bool {
		w := st.newWrites()
		find(w)
		p := w.place()
		return st.assignedAgain(once) || o.of(p) || o.writes(p)
	})
}

// usesFilled reports whether ins only calls a method or function that a getter returned which waits for a sync.Once, or
// passes that to a function of another package: l.get().Execute(w, nil). What such a call does is not known.
func (w *effectWalk) usesFilled(ins ssa.Instruction) bool {
	c, ok := ins.(ssa.CallInstruction)
	if !ok {
		return false
	}
	return !slices.ContainsFunc(append([]ssa.Value{c.Common().Value}, c.Common().Args...), func(v ssa.Value) bool {
		get, ok := rootOf(v).(*ssa.Call)
		return w.uses[v] != 0 && !(ok && w.st.waitsForOnce(get.Call.StaticCallee(), nil))
	})
}

type onceWait struct {
	fn   *ssa.Function
	once *types.Var
}

// waitsForOnce reports whether fn, or a function of the package that it calls, waits for the Once in the field or package
// variable once, or if that is nil calls any Do.
func (st *state) waitsForOnce(fn *ssa.Function, once *types.Var) bool {
	if fn = canonicalBodyFn(fn); fn == nil || fn.Pkg != st.ssa.Pkg {
		return false
	}
	return remember(&st.onceWaits, onceWait{fn, once}, func() (waits bool) {
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			do, isDo := isDo(ins)
			waits = waits || isDo && (once == nil || onceVar(do) == once) || !isDo && st.waitsBefore(ins, once)
		})
		return waits
	})
}

// waitsBefore is waitsForOnce for ins, which is no call of Do. With a Once, something else may wait for it too.
func (st *state) waitsBefore(ins ssa.Instruction, once *types.Var) bool {
	switch x := ins.(type) {
	case *ssa.UnOp:
		return x.Op == token.ARROW && once != nil
	case *ssa.Call:
		callee := x.Call.StaticCallee()
		if callee == nil || callee.Pkg == st.ssa.Pkg {
			return st.waitsForOnce(callee, once)
		}
		name := calleeFullName(callee)
		return once != nil && (name == "(*sync.WaitGroup).Wait" || strings.HasPrefix(name, "(*"+atomicPkg+".") && callee.Name() == "Load")
	}
	return false
}

// assignedAgain reports whether the Once in the field or package variable v is seen to be assigned, and then runs again.
func (st *state) assignedAgain(v *types.Var) bool {
	if v == nil {
		return false
	}
	uses := st.usesOfPlaces()
	for _, f := range uses.fields[v] {
		if fa, ok := f.(*ssa.FieldAddr); ok && !st.madeHere(rootOf(fa)) && st.newWrites().by(fa, *fa.Referrers(), nil) == assigned {
			return true
		}
	}
	g := st.ssa.Pkg.Var(v.Name())
	return g != nil && g.Object() == v && st.newWrites().by(g, uses.globals[g], nil) == assigned
}

// writes reports whether p, or what is in it, is written by a function that does not run in the Once.
func (o *otherUse) writes(p *writtenPlace) bool {
	st := o.st
	any := *o
	any.above, any.fine = nil, func(ssa.Instruction, ssa.Value) bool { return false }
	seen := map[*ssa.Function]bool{}
	var by func(fn *ssa.Function, mark func(*effectWalk)) bool
	by = func(fn *ssa.Function, mark func(*effectWalk)) bool {
		if st.once.initOnly[fn] || st.ranBy(fn) != nil {
			return false
		}
		w := st.walkOf(fn, true)
		mark(w)
		e := w.run()
		if e&effectWrite != 0 && e&notKnown != notKnown {
			return true
		}
		if e&effectReturns == 0 || seen[fn] {
			return false
		}
		seen[fn] = true
		return slices.ContainsFunc(st.contracts.callSitesOf[fn], func(site indexedCallSite) bool {
			c, ok := site.ins.(*ssa.Call)
			return ok && by(site.caller, func(w *effectWalk) { w.mark(c, useShared) })
		})
	}
	for f := range p.fields {
		for _, v := range st.usesOfPlaces().fields[f] {
			ins := v.(ssa.Instruction)
			if any.visible(ins, rootOf(v)) && by(ins.Parent(), func(w *effectWalk) { w.mark(v, useShared) }) {
				return true
			}
		}
	}
	return p.global != nil && slices.ContainsFunc(st.usesOfPlaces().globals[p.global], func(ins ssa.Instruction) bool {
		return !st.beforeStart(ins) && by(ins.Parent(), func(w *effectWalk) {
			w.uses[p.global] = useShared
			w.step(ins)
		})
	})
}

// afterOnce reports whether ins, which uses memory that root leads to, comes after a call that waits for f, given to the
// Once in once, or after something else that may, on every path through its function.
func (st *state) afterOnce(ins ssa.Instruction, root ssa.Value, f *onceFill, once *types.Var) bool {
	waits := func(before ssa.Instruction) bool {
		c, do := isDo(before)
		if !do {
			return st.waitsBefore(before, once)
		}
		by := rootOf(c.Call.Args[0])
		_, isGlobal := by.(*ssa.Global)
		return (givenTo(c) == f.fn || once != nil && onceVar(c) == once) && (by == root || isGlobal || !hasName(by) || !hasName(root))
	}
	for _, b := range ins.Parent().Blocks {
		if b == ins.Block() {
			if slices.ContainsFunc(b.Instrs[:slices.Index(b.Instrs, ins)], waits) {
				return true
			}
		} else if b.Dominates(ins.Block()) && slices.ContainsFunc(b.Instrs, waits) {
			return true
		}
	}
	return false
}

// hasName reports whether v is a variable that is not the same as another one, where both are known.
func hasName(v ssa.Value) bool {
	switch v.(type) {
	case *ssa.Global, *ssa.Parameter, *ssa.FreeVar:
		return true
	}
	return false
}
