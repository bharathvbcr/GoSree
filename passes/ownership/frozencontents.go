package ownership

import (
	"errors"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/types/typeutil"

	"github.com/bharathvbcr/gosree/internal/kinds"
	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// What readproof.go needs to know of the errors and the containers of a frozen value, which the alias graph does not
// have: whether their methods write, and whether somebody else has them too.

// ErrorsFact names the methods that may write their receiver, of the errors and contexts of a package and of all it
// imports. A method of an error is called with no type that says which it is, and the type need not be exported.
type ErrorsFact struct{ Methods []string }

// AFact marks ErrorsFact as an analysis fact.
func (*ErrorsFact) AFact() {}

func (f *ErrorsFact) String() string { return "errors written by " + strings.Join(f.Methods, ", ") }

// GobEncode writes the names, which have no space in them.
func (f *ErrorsFact) GobEncode() ([]byte, error) { return []byte(strings.Join(f.Methods, " ")), nil }

// GobDecode reads what GobEncode wrote.
func (f *ErrorsFact) GobDecode(data []byte) error {
	f.Methods = strings.Fields(string(data))
	if len(f.Methods) == 0 || strings.Join(f.Methods, " ") != string(data) {
		return errors.New("corrupt ErrorsFact")
	}
	return nil
}

// calledByStd are the methods of an error that the functions of a package (errorEffect) call.
var calledByStd = map[string][]string{
	"errors":   {"As", "Is", "Unwrap"},
	"fmt":      {"Error", "Format", "GoString"},
	"log":      {"Error", "Format", "GoString"},
	"log/slog": {"Error", "Format", "GoString", "LogValue", "MarshalJSON", "MarshalText"},
}

// errorMethodsWrite reports whether a method with one of the names, of an error or a context of this package or one it
// imports, directly or not, is not proved only to read its receiver. The standard library's only read.
func (st *state) errorMethodsWrite(names ...string) bool {
	if st.writingMethods == nil {
		st.findWritingMethods()
	}
	return slices.ContainsFunc(names, func(n string) bool { return st.writingMethods[n] })
}

// writesUnknownTo reports whether errorMethodsWrite holds for a method here that it does not hold for in p, an imported
// package: what was proved there of a function that calls it is not so here.
func (st *state) writesUnknownTo(p *types.Package) bool {
	st.errorMethodsWrite()
	if len(st.writingMethods) == 0 {
		return false
	}
	var f ErrorsFact
	st.pass.ImportPackageFact(p, &f)
	for m := range st.writingMethods {
		if !slices.Contains(f.Methods, m) {
			return true
		}
	}
	return false
}

func (st *state) findWritingMethods() {
	st.writingMethods = map[string]bool{}
	pkg := st.pass.Pkg
	if isStdPath(pkg.Path()) {
		return
	}
	for _, p := range pkg.Imports() {
		var f ErrorsFact
		if st.pass.ImportPackageFact(p, &f) {
			for _, m := range f.Methods {
				st.writingMethods[m] = true
			}
		}
	}
	var methods []*ssa.Function
	seen := map[*types.Func]bool{}
	for _, obj := range st.pass.TypesInfo.Defs {
		tn, ok := obj.(*types.TypeName)
		if !ok || tn.IsAlias() || types.IsInterface(tn.Type()) || !isErrorOrContext(tn.Type()) {
			continue
		}
		for _, sel := range typeutil.IntuitiveMethodSet(tn.Type(), nil) {
			m, ok := sel.Obj().(*types.Func)
			if !ok || seen[m.Origin()] || types.IsInterface(m.Signature().Recv().Type()) || m.Pkg() != nil && isStdPath(m.Pkg().Path()) {
				continue
			}
			seen[m.Origin()] = true
			asks := m.Signature().Params().Len() == 0 && m.Signature().Results().Len() > 0
			if !asks && !slices.Contains([]string{"As", "Format", "Is"}, m.Name()) {
				continue
			}
			if fn := st.ssa.Pkg.Prog.FuncValue(m.Origin()); fn != nil {
				methods = append(methods, fn)
			}
		}
	}
	// A method may call others of these on an error it holds. They are taken for reads until one is found to write.
	effects, stack := st.effects, st.effectStack
	for again := true; again; {
		again = false
		st.effects, st.effectStack = nil, nil
		for _, fn := range methods {
			if st.writingMethods[fn.Name()] || len(fn.Params) == 0 || st.leadsBy(fn.Params[0].Type(), useShared) == 0 {
				continue
			}
			if st.paramEffect(fn, 0, st.leadsBy(fn.Params[0].Type(), useShared))&(effectWrite|effectKeep|effectStart) != 0 {
				st.writingMethods[fn.Name()], again = true, true
			}
		}
	}
	st.effects, st.effectStack = effects, stack
}

// isErrorOrContext reports whether t or *t is an error or a context.Context.
func isErrorOrContext(t types.Type) bool {
	has := func(name string, results int) bool {
		obj, _, _ := types.LookupFieldOrMethod(t, true, nil, name)
		m, ok := obj.(*types.Func)
		return ok && m.Signature().Params().Len() == 0 && m.Signature().Results().Len() == results
	}
	if obj, _, _ := types.LookupFieldOrMethod(t, true, nil, "Error"); obj != nil && has("Error", 1) {
		return types.Identical(obj.(*types.Func).Signature().Results().At(0).Type(), types.Typ[types.String])
	}
	return has("Done", 1) && has("Err", 1) && has("Deadline", 2)
}

func (st *state) exportErrorsFact() {
	st.errorMethodsWrite()
	if len(st.writingMethods) > 0 {
		st.pass.ExportPackageFact(&ErrorsFact{Methods: slices.Sorted(maps.Keys(st.writingMethods))})
	}
}

// within reports whether v, or what v is the address of a part of, is memory of reg. The graph has no node for the
// address of a sync.Map.
func (g *graph) within(v ssa.Value, reg map[*node]bool) bool {
	for {
		if n := g.val(v); n != nil && reg[n.Find()] {
			return true
		}
		switch x := v.(type) {
		case *ssa.FieldAddr:
			v = x.X
		case *ssa.IndexAddr:
			v = x.X
		case *ssa.UnOp:
			v = x.X
		case *ssa.Field:
			v = x.X
		default:
			return false
		}
	}
}

// containerPuts are the methods of containers that put what they are given in their receiver, and do nothing else with it.
var containerPuts = map[string][]string{
	"sync.Map":             {"CompareAndSwap", "LoadOrStore", "Store", "Swap"},
	"sync.Pool":            {"Put"},
	atomicPkg + ".Pointer": {"CompareAndSwap", "Store", "Swap"},
	atomicPkg + ".Value":   {"CompareAndSwap", "Store", "Swap"},
}

// putsInContainer reports whether fn is one of containerPuts.
func putsInContainer(fn *ssa.Function) bool {
	obj := ssaFuncObj(fn)
	if obj == nil || obj.Signature().Recv() == nil {
		return false
	}
	recv, ok := types.Unalias(obj.Signature().Recv().Type()).(*types.Pointer)
	return ok && slices.Contains(containerPuts[kinds.QualifiedName(recv.Elem())], obj.Name())
}

// newContents finds out whether the errors, channels, sync.Maps and the like in some memory are new, so that nobody but
// g can have them. All that g puts there counts, also with a function that it calls: what is not known to be new is not.
type newContents struct {
	st       *state
	g        *graph
	frozenAt *frozenRegion // what is stored in a container after it is reported where it is then written

	// own has the parameters and captured variables of g.fn that lead to the memory. The others count as new, and those
	// of which something is put in the memory, or in a result, are collected in put for the caller to look at.
	own, put argSet

	nodes map[*node]bool // the memory
	// made are the values in it that g makes, or gets new from a function: where else they go is seen from there.
	made []ssa.Value
	vals map[ssa.Value]bool
	// putCalls and putLits have the arguments of a call, and what a literal captured, that a function puts in the memory
	// and nowhere else.
	putCalls map[*ssa.CallCommon]putArgs
	putLits  map[*ssa.MakeClosure]putArgs
	far      map[ssa.Instruction]bool // the calls that putFar found to put something in the memory
	any      bool                     // something was put in the memory that may be an error or a container
	prints   bool                     // put has a parameter that onlyPrinted holds for
}

// putArgs are arguments that a function puts in memory of others of its arguments, and whether it may write what they
// lead to. any is set if it puts an error or a container there, from wherever it comes, and prints if one of the arguments
// is only printed (onlyPrinted), which was not looked at.
type putArgs struct {
	argSet
	writes, any, prints bool
}

// effect returns what is done with an argument of p that paramEffect has e for, other than to put it there. asks is set if
// methods may be called on it that are not known to read.
func (p putArgs) effect(e memEffect, asks bool) memEffect {
	if p.prints && asks {
		return e
	}
	if e &= effectReturn | effectReturnOpaque; p.writes {
		e |= effectWrite
	}
	return e
}

// argSet is a set of parameters and captured variables of a function, as bits.
type argSet struct{ params, frees uint64 }

// argSetSize is how many of each fit in. Of a function with more nothing is known (askBody).
const argSetSize = 64

func (a argSet) empty() bool { return a == argSet{} }

// resultAlone reports whether nobody but the caller of c.g.fn has the errors and containers that r, a result of ret,
// leads to. reg is the memory of r, or nil if r is such a value itself.
func (c *newContents) resultAlone(ret *ssa.Return, r ssa.Value, reg map[*node]bool) bool {
	st, g := c.st, c.g
	if obj := ssaFuncObj(g.fn); reg != nil && st.isFrozenFuncObj(obj) && !st.cls.Shareable(r.Type()) {
		// Where else this memory comes from and goes to was checked (validateFrozenFuncs).
		if !c.regionNew(reg) {
			return false
		}
	} else if !c.valueNew(r) {
		return false
	}
	if !c.fillsNew() {
		return false
	}
	w := st.opaqueEffects(g, reg, c)
	var starts, writes bool
	for ins, e := range w.at {
		if e&effectKeep != 0 || e&effectStart != 0 && e&effectWrite != 0 {
			return false
		}
		_, lit := ins.(*ssa.MakeClosure)
		starts, writes = starts || e&effectStart != 0, writes || lit && e&effectWrite != 0
	}
	times := 0
	for _, other := range ret.Results {
		if other == r {
			times++
		}
		if (other != r || times > 1) && w.uses[other] != 0 {
			return false // the caller gets it twice, and does not see that
		}
	}
	return !starts || !writes
}

// regionNew reports whether all that is put in the memory of reg is new, as far as the graph does not have it. What a
// container or a called function puts there is for fillsNew.
func (c *newContents) regionNew(reg map[*node]bool) bool {
	g, st := c.g, c.st
	if c.nodes == nil {
		c.nodes = map[*node]bool{}
	}
	maps.Copy(c.nodes, reg)
	in := func(v ssa.Value) bool {
		n := g.val(v)
		return n != nil && reg[n.Find()]
	}
	known := func(v ssa.Value) bool {
		if in(v) || st.unseenBy(v.Type()) == 0 {
			return true
		}
		c.any = true
		return c.valueNew(v)
	}
	return c.each(func(ins ssa.Instruction) bool {
		switch x := ins.(type) {
		case *ssa.Store:
			return !g.within(x.Addr, reg) || known(x.Val)
		case *ssa.MapUpdate:
			return !in(x.Map) || known(x.Key) && known(x.Value)
		case *ssa.Extract:
			call, ok := x.Tuple.(*ssa.Call)
			return !ok || !in(x) || c.callNew(call, x.Index, x.Type())
		case *ssa.Call:
			b, ok := x.Call.Value.(*ssa.Builtin)
			if !ok {
				return !in(x) || c.callNew(x, 0, x.Type())
			}
			if name := b.Name(); (name == "append" || name == "copy") && in(x.Call.Args[0]) || name == "append" && in(x) {
				return known(x.Call.Args[1])
			}
		}
		return true
	})
}

// each reports whether f holds for all instructions of g.
func (c *newContents) each(f func(ssa.Instruction) bool) bool {
	ok := true
	for _, fn := range c.g.funcs() {
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) { ok = ok && f(ins) })
	}
	return ok
}

// fillsNew reports whether all that is sent on a channel of the memory, stored in a container of it, or handed to a
// function together with some of it, is new, unless the function is proved not to put it there.
func (c *newContents) fillsNew() bool {
	for n := -1; n != len(c.made); { // more of the memory may be found on the way
		n = len(c.made)
		ok := c.each(func(ins ssa.Instruction) bool {
			switch x := ins.(type) {
			case *ssa.Send:
				return c.putNew(ins, x.Chan, x.X)
			case *ssa.Select:
				return !slices.ContainsFunc(x.States, func(s *ssa.SelectState) bool { return s.Send != nil && !c.putNew(ins, s.Chan, s.Send) })
			case *ssa.MakeClosure:
				return c.g.inlinedMCs[ins] || c.literalNew(x)
			case ssa.CallInstruction:
				return c.g.inlineSites[ins] != nil || c.argsNew(x)
			}
			return true
		})
		if !ok {
			return false
		}
	}
	return true
}

// putNew reports whether ins, which puts vals in the container dst, puts something new there, or dst is another one.
func (c *newContents) putNew(ins ssa.Instruction, dst ssa.Value, vals ...ssa.Value) bool {
	if c.frozenAt != nil && c.frozenAt.isAfter(c.g, ins) || !c.owns(dst) {
		return true
	}
	c.any = true
	c.valueNew(dst) // it is followed too, if that is known to be all there is
	return !slices.ContainsFunc(vals, func(v ssa.Value) bool { return !c.valueNew(v) })
}

// argsNew is fillsNew for a call.
func (c *newContents) argsNew(ins ssa.CallInstruction) bool {
	st, cc := c.st, ins.Common()
	callee := cc.StaticCallee()
	if putsInContainer(callee) {
		return c.putNew(ins, cc.Args[0], cc.Args[1:]...)
	}
	if isErrorsAs(callee) {
		return c.putNew(ins, cc.Args[1], cc.Args[0])
	}
	own := c.ownArgs(cc)
	if _, prints := errorEffect(callee); prints || own.empty() || cc.IsInvoke() {
		return true // a method of an interface may do anything with what it is given (effectWalk.call)
	}
	targets := []calledFunc{{fn: callee}}
	if callee == nil {
		targets, _ = st.calledFunctions(ins.Parent(), cc.Value) // and so may an unknown function
	}
	after := c.frozenAt != nil && c.frozenAt.isAfter(c.g, ins)
	for _, t := range targets {
		var put putArgs
		known := true
		if bodyBehind(t.fn) != nil {
			if put, known = st.putsNew(t.fn, own); !known && !after {
				return false
			}
		} else {
			put = c.putFar(ins, t.fn, own)
		}
		for i, a := range cc.Args {
			// The graph has what is no error or container, and it is reported where it is written after the freeze.
			if (put.params&^own.params)>>i&1 != 0 && (!after || st.cls.Shareable(a.Type())) && !c.valueNew(a) {
				return false
			}
		}
		if callee == nil {
			if put.frees != 0 || put.any && !c.ownNew(cc, own) {
				return false // what the literal captured is not looked at
			}
			continue
		}
		if mc, ok := cc.Value.(*ssa.MakeClosure); ok && !c.bindingsNew(mc, put.argSet) {
			return false
		}
		if !known || !put.any {
			continue
		}
		if !c.ownNew(cc, own) {
			return after
		}
		if c.putCalls == nil {
			c.putCalls = map[*ssa.CallCommon]putArgs{}
		}
		c.putCalls[cc] = put
	}
	return true
}

// putFar returns the arguments that the call ins of fn, which has no body here, may put in others. It is not known to
// keep them elsewhere, too.
func (c *newContents) putFar(ins ssa.CallInstruction, fn *ssa.Function, own argSet) (put putArgs) {
	for i, a := range ins.Common().Args {
		use := c.st.leadsBy(a.Type(), useShared)
		if own.params>>i&1 == 0 && use != 0 && c.st.paramEffect(fn, i, use)&(effectKeep|effectStart) != 0 {
			put.params |= 1 << i
			put.any, put.writes = true, true
		}
	}
	if put.any {
		if c.far == nil {
			c.far = map[ssa.Instruction]bool{}
		}
		c.far[ins] = true
	}
	return put
}

// ownNew reports whether the arguments own of cc are new, or of the memory. Then what is put into one of them is
// followed there.
func (c *newContents) ownNew(cc *ssa.CallCommon, own argSet) bool {
	for i, a := range cc.Args {
		if own.params>>i&1 != 0 && !c.valueNew(a) {
			return false
		}
	}
	mc, ok := cc.Value.(*ssa.MakeClosure)
	return !ok || c.bindingsNew(mc, own)
}

func (c *newContents) bindingsNew(mc *ssa.MakeClosure, put argSet) bool {
	for j, b := range mc.Bindings {
		if put.frees>>j&1 != 0 && !c.valueNew(b) {
			return false
		}
	}
	return true
}

// literalNew is fillsNew for a literal that is not looked at in place. What it is given counts as new only where it is
// called here and nowhere else (argsNew).
func (c *newContents) literalNew(mc *ssa.MakeClosure) bool {
	if c.frozenAt != nil && c.frozenAt.isAfter(c.g, mc) {
		return true
	}
	own := c.ownBindings(mc)
	fn := mc.Fn.(*ssa.Function)
	if own.empty() || bodyBehind(fn) == nil {
		return true
	}
	put, ok := c.st.putsNew(fn, own)
	if !ok || !c.bindingsNew(mc, put.argSet) || put.any && !c.bindingsNew(mc, own) {
		return false
	}
	if c.putLits == nil {
		c.putLits = map[*ssa.MakeClosure]putArgs{}
	}
	c.putLits[mc] = put
	return put.params == 0 || !slices.ContainsFunc(*mc.Referrers(), func(ref ssa.Instruction) bool {
		call, ok := ref.(ssa.CallInstruction)
		_, debug := ref.(*ssa.DebugRef)
		return !debug && (!ok || call.Common().Value != mc || slices.Contains(call.Common().Args, ssa.Value(mc)))
	})
}

// ownArgs returns the arguments of the call cc that lead to errors or containers of the memory.
func (c *newContents) ownArgs(cc *ssa.CallCommon) argSet {
	var own argSet
	if mc, ok := cc.Value.(*ssa.MakeClosure); ok {
		own = c.ownBindings(mc)
	}
	for i, a := range cc.Args {
		t := a.Type()
		if mi, ok := a.(*ssa.MakeInterface); ok {
			t = mi.X.Type()
		}
		if c.st.unseenBy(t) != 0 && c.owns(a) {
			own.params |= 1 << i
		}
	}
	return own
}

func (c *newContents) ownBindings(mc *ssa.MakeClosure) argSet {
	var own argSet
	for j, b := range mc.Bindings {
		if c.st.unseenBy(b.Type()) != 0 && c.owns(b) {
			own.frees |= 1 << j
		}
	}
	return own
}

// owns reports whether v may lead to the memory, or into it.
func (c *newContents) owns(v ssa.Value) bool { return c.ownsBut(v, map[ssa.Value]bool{}) }

func (c *newContents) ownsBut(v ssa.Value, seen map[ssa.Value]bool) bool {
	if seen[v] || c.st.leadsBy(v.Type(), useShared) == 0 {
		return false
	}
	seen[v] = true
	if n := c.g.val(v); n != nil && c.nodes[n.Find()] || slices.Contains(c.made, v) {
		return true
	}
	owns := func(v ssa.Value) bool { return c.ownsBut(v, seen) }
	switch x := v.(type) {
	case *ssa.Global, *ssa.Const, *ssa.Function, *ssa.Builtin:
		return false
	case *ssa.Alloc, *ssa.MakeChan, *ssa.MakeMap, *ssa.MakeSlice:
		// Another function that stores some of the memory in x keeps it (opaqueEffects), or the graph joins the two.
		if n := c.g.val(v); n != nil {
			for m := range c.g.region(n) {
				if c.nodes[m] {
					return true
				}
			}
		}
		vals := storedHere(v)
		if a, ok := v.(*ssa.Alloc); ok {
			for _, s := range c.st.usesOfLocal(a).stores {
				vals = append(vals, s.val)
			}
		}
		return slices.ContainsFunc(vals, owns)
	case *ssa.Parameter:
		if a, ok := c.g.inlinedArgs[x]; ok {
			return owns(a)
		}
		return x.Parent() != c.g.fn || c.own.params>>slices.Index(c.g.fn.Params, x)&1 != 0
	case *ssa.FreeVar:
		if b, ok := c.g.inlinedBindings[x]; ok {
			return owns(b)
		}
		return x.Parent() != c.g.fn || c.own.frees>>slices.Index(c.g.fn.FreeVars, x)&1 != 0
	}
	var ops [8]*ssa.Value
	return slices.ContainsFunc(v.(ssa.Instruction).Operands(ops[:0]), func(op *ssa.Value) bool { return *op != nil && owns(*op) })
}

// storedHere returns what is stored in, or sent on, what v points to or is, by this name of it.
func storedHere(v ssa.Value) (vals []ssa.Value) {
	seen := map[ssa.Value]bool{}
	var look func(ssa.Value)
	look = func(v ssa.Value) {
		if seen[v] {
			return
		}
		seen[v] = true
		for _, ref := range *v.Referrers() {
			switch x := ref.(type) {
			case *ssa.FieldAddr, *ssa.IndexAddr, *ssa.Slice, *ssa.ChangeType, *ssa.Phi:
				look(x.(ssa.Value))
			case *ssa.Store:
				vals = append(vals, x.Val)
			case *ssa.MapUpdate:
				vals = append(vals, x.Key, x.Value)
			case *ssa.Send:
				vals = append(vals, x.X)
			case *ssa.Select:
				for _, s := range x.States {
					if s.Send != nil {
						vals = append(vals, s.Send)
					}
				}
			case *ssa.Call:
				if b, ok := x.Call.Value.(*ssa.Builtin); ok && b.Name() == "append" {
					look(x)
					vals = append(vals, x.Call.Args[1])
				}
			}
		}
	}
	look(v)
	return vals
}

// storedInTable returns what is stored in a, the array behind a slice that is written out and only read, and whether that is
// all. What is in the slice is loaded by its elements, and nothing else is done with it.
func storedInTable(a *ssa.Alloc) (vals []ssa.Value, ok bool) {
	var look func(ssa.Value) bool
	look = func(v ssa.Value) bool {
		return !slices.ContainsFunc(*v.Referrers(), func(ref ssa.Instruction) bool {
			switch x := ref.(type) {
			case *ssa.DebugRef, *ssa.UnOp:
				return false
			case *ssa.FieldAddr, *ssa.IndexAddr, *ssa.Slice:
				return !look(x.(ssa.Value))
			case *ssa.Store:
				vals = append(vals, x.Val)
				return x.Val == v
			case *ssa.Call:
				b, ok := x.Call.Value.(*ssa.Builtin)
				return !ok || b.Name() != "len"
			}
			return true
		})
	}
	ok = look(a)
	return vals, ok
}

func isGlobal(v ssa.Value) bool {
	_, ok := v.(*ssa.Global)
	return ok
}

// rootOf returns the value that v is a part of, or is read from.
func rootOf(v ssa.Value) ssa.Value {
	for from := partOf(v); from != nil; from = partOf(v) {
		v = from
	}
	return v
}

// partOf returns the value that v is a part of, is read from, or is another type of, or nil.
func partOf(v ssa.Value) ssa.Value {
	switch x := v.(type) {
	case *ssa.FieldAddr:
		return x.X
	case *ssa.IndexAddr:
		return x.X
	case *ssa.UnOp:
		return x.X
	case *ssa.Field:
		return x.X
	case *ssa.Index:
		return x.X
	case *ssa.Lookup:
		return x.X
	case *ssa.Slice:
		return x.X
	case *ssa.TypeAssert:
		return x.X
	case *ssa.ChangeType:
		return x.X
	case *ssa.ChangeInterface:
		return x.X
	case *ssa.MakeInterface:
		return x.X
	case *ssa.Extract:
		switch t := x.Tuple.(type) {
		case *ssa.Call, *ssa.Select:
			return nil
		case *ssa.Next:
			return t.Iter.(*ssa.Range).X
		}
		return x.Tuple
	}
	return nil
}

// holds reports whether v is, or leads into, the memory, all of which is followed. Other than owns it does not guess.
func (c *newContents) holds(v ssa.Value) bool {
	for ; v != nil; v = partOf(v) {
		if n := c.g.val(v); n != nil && c.nodes[n.Find()] || slices.Contains(c.made, v) {
			return true
		}
		if p, ok := v.(*ssa.Parameter); ok && c.g.inlinedArgs[p] != nil {
			return c.holds(c.g.inlinedArgs[p])
		}
		if fv, ok := v.(*ssa.FreeVar); ok && c.g.inlinedBindings[fv] != nil {
			return c.holds(c.g.inlinedBindings[fv])
		}
	}
	return false
}

// callNew reports whether nobody else has the errors and containers that result i, of type t, of the call leads to.
func (c *newContents) callNew(call *ssa.Call, i int, t types.Type) bool {
	if c.st.unseenBy(t) == 0 || c.stdError(&call.Call, i) {
		return true
	}
	callee := call.Call.StaticCallee()
	obj := ssaFuncObj(callee)
	if obj == nil && bodyBehind(callee) == nil {
		return false
	}
	var own argSet
	for i, a := range call.Call.Args {
		if c.holds(a) {
			own.params |= 1 << i
		}
	}
	given := func(put argSet, leads func(types.Type) memUse) bool {
		for i, a := range call.Call.Args {
			if put.params>>i&1 != 0 && leads(a.Type()) != 0 && !c.valueNew(a) {
				return false
			}
		}
		mc, ok := call.Call.Value.(*ssa.MakeClosure)
		return !ok || c.bindingsNew(mc, put)
	}
	all := argSet{^uint64(0), ^uint64(0)}
	shared := func(t types.Type) memUse { return c.st.leadsBy(t, useShared) }
	switch {
	case obj != nil && !c.st.cls.Shareable(t) && c.st.isFrozenAlone(obj):
		return true // also for one of this package that only provedAlone holds for
	case bodyBehind(callee) != nil:
		put, ok := c.st.funcAlone(callee, i, own)
		return ok && given(put, shared)
	case c.st.isFrozenAlone(obj):
		return !c.st.frozenFact(obj).ErrsOpen
	case obj.Pkg() != nil && isStdPath(obj.Pkg().Path()):
		return given(all, c.st.unseenBy) // it may wrap an error, but not other memory
	}
	return !own.empty() && given(all, shared) // taken to come from the memory
}

// stdError reports whether result i of the call is an error that a function or method of the standard library returned.
// It is new, unless the call was handed an error, or a context by package context. A reader, a driver or a callback of
// the program may return an error that others have, which is not seen.
func (c *newContents) stdError(cc *ssa.CallCommon, i int) bool {
	obj := cc.Method
	if !cc.IsInvoke() {
		if obj = ssaFuncObj(cc.StaticCallee()); obj == nil {
			return false
		}
	}
	if obj.Pkg() == nil || !isStdPath(obj.Pkg().Path()) || isStdPath(c.st.pass.Pkg.Path()) {
		return false
	}
	switch obj.Pkg().Path() {
	case "errors", "fmt", "log", "log/slog":
		return false // they wrap what is in an argument of type any
	case "context":
		if !cc.IsInvoke() {
			return false
		}
	}
	errType := types.Universe.Lookup("error").Type()
	if !types.Identical(obj.Origin().Signature().Results().At(i).Type(), errType) {
		return false
	}
	isError := func(t types.Type) bool {
		if s, ok := t.Underlying().(*types.Slice); ok {
			t = s.Elem()
		}
		return types.Implements(t, errType.Underlying().(*types.Interface))
	}
	return !(cc.IsInvoke() && isError(cc.Value.Type())) && !slices.ContainsFunc(cc.Args, func(a ssa.Value) bool {
		if mi, ok := a.(*ssa.MakeInterface); ok {
			a = mi.X
		}
		return isError(a.Type())
	})
}

// valueNew reports whether v, and all it leads to, is new.
func (c *newContents) valueNew(v ssa.Value) bool {
	g := c.g
	if done, ok := c.vals[v]; ok {
		return done
	}
	if c.vals == nil {
		c.vals = map[ssa.Value]bool{}
	}
	if c.nodes == nil {
		c.nodes = map[*node]bool{}
	}
	if c.holds(v) {
		return true
	}
	c.vals[v] = true // a value that leads to itself adds nothing
	ok := c.isNew(v)
	if n := g.val(v); ok && n != nil && !c.copiesLocal(v) {
		reg := g.region(n)
		for m := range reg {
			for _, e := range m.Data {
				switch {
				case e.kind != evForeign && e.kind != evEscape:
				case e.kind == evForeign && e.param >= 0:
					c.takes(argSet{params: 1 << e.param})
				case e.kind == evForeign && e.free >= 0:
					c.takes(argSet{frees: 1 << e.free})
				case e.kind == evForeign && e.global != nil && c.st.plainError(e.global, false):
				case e.kind == evEscape && (wraps(e.instr) || c.far[e.instr] || c.handsToPrint(e.instr, reg)):
				default:
					ok = false
				}
			}
		}
		ok = ok && c.regionNew(reg)
	}
	c.vals[v] = ok
	return ok
}

// copiesLocal reports whether v is a sync.Pool or the like, read as a whole from a local variable of which all stores are
// known, such as that of the literal in &T{pool: sync.Pool{New: f}}. isNew has looked at what was stored. The graph takes
// what is in such a type for shared, wherever it is.
func (c *newContents) copiesLocal(v ssa.Value) bool {
	x, ok := v.(*ssa.UnOp)
	if !ok || !c.st.cls.Shareable(x.X.Type()) {
		return false
	}
	if _, local := rootOf(x).(*ssa.Alloc); !local {
		return false
	}
	_, ok = c.st.loadedLocal(c.g, x)
	return ok
}

// takes notes that something of the arguments a of g.fn is put in the memory.
func (c *newContents) takes(a argSet) {
	c.put.params |= a.params &^ c.own.params
	c.put.frees |= a.frees &^ c.own.frees
}

func (c *newContents) isNew(v ssa.Value) bool {
	st, g := c.st, c.g
	if st.leadsBy(v.Type(), useShared) == 0 {
		return true
	}
	allNew := func(vals []ssa.Value) bool {
		return !slices.ContainsFunc(vals, func(v ssa.Value) bool { return !c.valueNew(v) })
	}
	switch x := v.(type) {
	case *ssa.Const, *ssa.Function:
		return true
	case *ssa.Alloc:
		if x.Comment != "varargs" { // no name leads to that one, and what is in it is followed itself
			c.made = append(c.made, x)
		}
		return !slices.ContainsFunc(st.usesOfLocal(x).stores, func(s localStore) bool { return !c.valueNew(s.val) })
	case *ssa.MakeMap, *ssa.MakeSlice, *ssa.MakeChan:
		c.made = append(c.made, x)
		return true
	case *ssa.MakeClosure:
		c.made = append(c.made, x)
		return allNew(x.Bindings)
	case *ssa.MakeInterface:
		return c.valueNew(x.X)
	case *ssa.ChangeInterface:
		return c.valueNew(x.X)
	case *ssa.ChangeType:
		return c.valueNew(x.X)
	case *ssa.Phi:
		return allNew(x.Edges)
	case *ssa.Parameter:
		if a, ok := g.inlinedArgs[x]; ok {
			return c.valueNew(a)
		}
		if x.Parent() != g.fn {
			return false
		}
		if onlyPrinted(x) {
			c.prints = true // where the arguments are known it is seen what their methods do
		} else {
			c.made = append(c.made, x)
		}
		c.takes(argSet{params: 1 << slices.Index(g.fn.Params, x)})
		return true
	case *ssa.FreeVar:
		if b, ok := g.inlinedBindings[x]; ok {
			return c.valueNew(b)
		}
		if x.Parent() != g.fn {
			return false
		}
		c.made = append(c.made, x)
		c.takes(argSet{frees: 1 << slices.Index(g.fn.FreeVars, x)})
		return true
	case *ssa.Call:
		if b, ok := x.Call.Value.(*ssa.Builtin); ok {
			return b.Name() == "append" && allNew(x.Call.Args)
		}
		c.made = append(c.made, x)
		return c.callNew(x, 0, x.Type())
	case *ssa.Extract:
		if call, ok := x.Tuple.(*ssa.Call); ok {
			c.made = append(c.made, x)
			return c.callNew(call, x.Index, x.Type())
		}
	case *ssa.UnOp:
		if gl, ok := x.X.(*ssa.Global); ok {
			return st.plainError(gl, false)
		}
		if fv, ok := rootOf(x).(*ssa.FreeVar); !ok || fv.Parent() != g.fn {
			vals, ok := st.loadedLocal(g, x)
			a, local := rootOf(x).(*ssa.Alloc)
			if !ok && local {
				vals, ok = storedInTable(a)
			}
			if ok || local {
				return ok && allNew(vals)
			}
		}
	}
	// A part of something new is new.
	root := rootOf(v)
	return root != v && !isGlobal(root) && c.valueNew(root)
}

// wraps reports whether ins is a call like that of fmt.Errorf, whose result is all that has what it was given.
func wraps(ins ssa.Instruction) bool {
	call, ok := ins.(*ssa.Call)
	if !ok {
		return false
	}
	callee := call.Call.StaticCallee()
	if obj := ssaFuncObj(callee); obj != nil && obj.FullName() == "sync.NewCond" {
		return true
	}
	_, ok = errorEffect(callee)
	return ok
}

// onlyPrinted reports whether all that is done with p, the parameter xs of a function like errorf(f string, xs ...any), is to
// hand it to functions of package fmt that print it or make an error of it. They keep nothing, but call methods of what is in it.
func onlyPrinted(p *ssa.Parameter) bool {
	fn, v := p.Parent(), ssa.Value(p)
	if !fn.Signature.Variadic() || p != fn.Params[len(fn.Params)-1] || !isInterface(elemType(p.Type())) {
		return false
	}
	return !slices.ContainsFunc(*v.Referrers(), func(ref ssa.Instruction) bool {
		if _, debug := ref.(*ssa.DebugRef); debug {
			return false
		}
		call, ok := ref.(*ssa.Call)
		if !ok || slices.Index(call.Call.Args, v) != len(call.Call.Args)-1 {
			return true
		}
		if b, ok := call.Call.Value.(*ssa.Builtin); ok {
			return b.Name() != "len"
		}
		obj := ssaFuncObj(call.Call.StaticCallee())
		return obj == nil || obj.FullName() != "fmt.Errorf" && !isFmtPrint(obj)
	})
}

// handsToPrint reports whether ins is a call that gets the memory of reg only as the parameter xs that onlyPrinted holds for.
func (c *newContents) handsToPrint(ins ssa.Instruction, reg map[*node]bool) bool {
	call, ok := ins.(*ssa.Call)
	if !ok {
		return false
	}
	args, fn := call.Call.Args, bodyBehind(call.Call.StaticCallee())
	if fn == nil || len(args) == 0 || len(args) != len(fn.Params) || !onlyPrinted(fn.Params[len(args)-1]) {
		return false
	}
	return !slices.ContainsFunc(args[:len(args)-1], func(a ssa.Value) bool {
		n := c.g.val(a)
		return n != nil && reg[n.Find()]
	})
}

// aloneKey is a question to funcAlone, or to putsNew if result is -1.
type aloneKey struct {
	fn     *ssa.Function
	result int
	own    argSet
}

type aloneAnswer struct {
	put putArgs
	ok  bool
}

// bodyBehind returns the function whose body a call of fn runs, or nil if it has none here.
func bodyBehind(fn *ssa.Function) *ssa.Function {
	if fn = canonicalBodyFn(fn); fn != nil && len(fn.Blocks) == 0 {
		fn = canonicalBodyFn(methodBehind(fn))
	}
	if fn == nil || len(fn.Blocks) == 0 {
		return nil
	}
	return fn
}

// aloneRound is what askBody has found of the questions it is asked while it answers the first one. A function that calls
// itself is taken to do nothing that is not seen without that call. Where this turns out to be wrong all is asked again.
type aloneRound struct {
	answers map[aloneKey]aloneAnswer // put only grows, from one round to the next, and once it does not, ok only gets false
	open    map[aloneKey]bool        // the questions of this round. It is true until there is an answer
	used    map[aloneKey]bool        // was asked in this round while it was open
	// put, or ok, of an answer is not what it was when it was used.
	grew, fell bool
}

// So many rounds, and sets own of a function that is asked about, are enough for any code but that written to need more.
// What takes more is not known.
const (
	maxAloneRounds = 10
	maxAloneOwns   = 32
)

// askBody answers k for the function behind fn. What it says of the arguments is of those of fn.
func (st *state) askBody(k aloneKey, answer func(*newContents) (writes, ok bool)) (putArgs, bool) {
	bound := isBoundMethodWrapper(k.fn)
	if k.fn = bodyBehind(k.fn); k.fn == nil || max(len(k.fn.Params), len(k.fn.FreeVars)) > argSetSize {
		return putArgs{}, false
	}
	if bound = bound && !isBoundMethodWrapper(k.fn); bound { // the receiver is captured
		k.own = argSet{params: k.own.params<<1 | k.own.frees}
	}
	a, done := st.aloneFuncs[k]
	switch {
	case done:
	case st.aloneRound != nil:
		a = st.askInRound(k, answer)
	default:
		a = st.askFirst(k, answer)
	}
	if bound {
		a.put.argSet = argSet{params: a.put.params >> 1, frees: a.put.params & 1}
	}
	return a.put, a.ok
}

// askFirst is askBody for a question that no other one led to.
func (st *state) askFirst(k aloneKey, answer func(*newContents) (writes, ok bool)) aloneAnswer {
	if st.aloneFuncs == nil {
		st.aloneFuncs = map[aloneKey]aloneAnswer{}
	}
	r := &aloneRound{answers: map[aloneKey]aloneAnswer{}}
	st.aloneRound = r
	for n := 0; n == 0 || (r.grew || r.fell) && n < maxAloneRounds; n++ {
		if r.grew { // what is known to be put somewhere is not taken to be kept, so ok may have been too strict
			for q, a := range r.answers {
				a.ok = true
				r.answers[q] = a
			}
		}
		r.open, r.used, r.grew, r.fell = map[aloneKey]bool{}, map[aloneKey]bool{}, false, false
		st.askInRound(k, answer)
	}
	st.aloneRound = nil
	for q := range r.open { // one that only an earlier round asked rests on what that took for granted
		if r.grew || r.fell {
			r.answers[q] = aloneAnswer{}
		}
		st.aloneFuncs[q] = r.answers[q]
	}
	return st.aloneFuncs[k]
}

// askInRound is askBody for a question of st.aloneRound.
func (st *state) askInRound(k aloneKey, answer func(*newContents) (writes, ok bool)) aloneAnswer {
	r := st.aloneRound
	was, known := r.answers[k]
	if open, asked := r.open[k]; asked {
		if open {
			r.used[k] = true
		}
		return was
	}
	if !known {
		of := aloneKey{fn: k.fn, result: k.result}
		if st.aloneOwns[of] >= maxAloneOwns {
			return aloneAnswer{}
		}
		if st.aloneOwns == nil {
			st.aloneOwns = map[aloneKey]int{}
		}
		st.aloneOwns[of]++
		was = aloneAnswer{ok: true}
	}
	r.answers[k], r.open[k] = was, true
	c := &newContents{st: st, g: st.graphOf(k.fn), own: k.own}
	writes, ok := answer(c)
	a := aloneAnswer{ok: ok && was.ok, put: putArgs{
		argSet: argSet{params: c.put.params | was.put.params, frees: c.put.frees | was.put.frees},
		writes: writes || was.put.writes,
		any:    c.any || was.put.any,
		prints: c.prints || was.put.prints,
	}}
	r.answers[k], r.open[k] = a, false
	r.grew = r.grew || r.used[k] && a.put != was.put
	r.fell = r.fell || r.used[k] && a.ok != was.ok
	return a
}

// funcAlone reports whether nothing but its caller has the errors and containers that a result of fn leads to: the one
// with index result. Those that the arguments put lead to do not count, nor those of own.
func (st *state) funcAlone(fn *ssa.Function, result int, own argSet) (put argSet, ok bool) {
	p, ok := st.askBody(aloneKey{fn, result, own}, func(c *newContents) (bool, bool) { return false, st.returnsAlone(c, result) })
	return p.argSet, ok
}

// putsNew reports whether all that fn puts in the memory of the arguments own is new, and is not kept elsewhere. That of the
// arguments put is there too, and is not looked at. Those of own that the graph does not have are in put as well.
func (st *state) putsNew(fn *ssa.Function, own argSet) (put putArgs, ok bool) {
	return st.askBody(aloneKey{fn, -1, own}, func(c *newContents) (writes, ok bool) {
		reg := map[*node]bool{}
		add := func(v ssa.Value) {
			if n := c.g.val(v); n != nil {
				maps.Copy(reg, c.g.region(n))
			}
		}
		for i, p := range c.g.fn.Params {
			if c.own.params>>i&1 == 0 {
				continue
			}
			if add(p); c.g.val(p) == nil { // an error or a container: where it goes is seen from here
				c.made = append(c.made, p)
				c.put.params |= 1 << i
			}
			if onlyPrinted(p) {
				c.put.params |= 1 << i
				c.prints = true
			}
		}
		for j, fv := range c.g.fn.FreeVars {
			if c.own.frees>>j&1 != 0 {
				add(fv)
			}
		}
		if !c.regionNew(reg) || !c.fillsNew() {
			return false, false
		}
		if len(c.made) == 0 {
			return false, true
		}
		for _, e := range st.opaqueEffects(c.g, reg, c).at {
			if e&(effectKeep|effectStart) != 0 {
				return false, false
			}
			writes = writes || e&effectWrite != 0
		}
		return writes, true
	})
}

// plainError reports whether the package variable gl holds an error that only errors.New and fmt.Errorf made, of strings
// and the like and of other such errors, or one of the standard library: such an error has nothing that can be written.
// If strict is set then nothing is taken for granted: another package may set an exported variable, and a value that leads to
// no memory may have a method that returns, or keeps, what others have.
func (st *state) plainError(gl *ssa.Global, strict bool) bool {
	if gl.Pkg == nil || !isInterface(gl.Type().(*types.Pointer).Elem()) {
		return false
	}
	if strict && (token.IsExported(gl.Name()) || !types.Identical(gl.Type().(*types.Pointer).Elem(), types.Universe.Lookup("error").Type())) {
		return false
	}
	if !strict && isStdPath(gl.Pkg.Pkg.Path()) {
		return true
	}
	if gl.Pkg != st.ssa.Pkg {
		return false
	}
	k := plainErrorKey{gl, strict}
	if plain, ok := st.plainErrors[k]; ok {
		return plain
	}
	if st.plainErrors == nil {
		st.plainErrors = map[plainErrorKey]bool{}
	}
	st.plainErrors[k] = false // one that wraps itself
	found, plain := false, true
	for _, ins := range st.usesOfGlobal(gl) {
		switch x := ins.(type) {
		case *ssa.UnOp, *ssa.DebugRef:
		case *ssa.Store:
			found = true
			plain = plain && x.Addr == gl && st.plainValue(x.Val, strict)
		default:
			plain = false
		}
	}
	st.plainErrors[k] = found && plain
	return found && plain
}

// usesOfGlobal returns the instructions of this package that have the package variable gl, which is of an interface type.
func (st *state) usesOfGlobal(gl *ssa.Global) []ssa.Instruction {
	if st.globalUses == nil {
		st.globalUses = map[*ssa.Global][]ssa.Instruction{}
		for _, fn := range append(sourceFuncs(st.ssa), st.ssa.Pkg.Func("init")) {
			ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
				var ops [8]*ssa.Value
				for _, op := range ins.Operands(ops[:0]) {
					if gl, ok := (*op).(*ssa.Global); ok && isInterface(gl.Type().(*types.Pointer).Elem()) {
						st.globalUses[gl] = append(st.globalUses[gl], ins)
					}
				}
			})
		}
	}
	return st.globalUses[gl]
}

// plainErrorKey is a question to plainError.
type plainErrorKey struct {
	gl     *ssa.Global
	strict bool
}

// plainValue reports whether v is an error as plainError has it, or leads to no memory.
func (st *state) plainValue(v ssa.Value, strict bool) bool {
	switch x := v.(type) {
	case *ssa.Const:
		return true
	case *ssa.MakeInterface:
		return st.leadsBy(x.X.Type(), useShared) == 0 && (!strict || types.NewMethodSet(x.X.Type()).Len() == 0)
	case *ssa.ChangeInterface:
		return st.plainValue(x.X, strict)
	case *ssa.UnOp:
		gl, ok := x.X.(*ssa.Global)
		return ok && st.plainError(gl, strict)
	case *ssa.Slice:
		a, ok := x.X.(*ssa.Alloc)
		if !ok || a.Comment != "varargs" {
			return false
		}
		return !slices.ContainsFunc(storedHere(a), func(v ssa.Value) bool { return !st.plainValue(v, strict) })
	case *ssa.Call:
		obj := ssaFuncObj(x.Call.StaticCallee())
		if obj == nil || obj.FullName() != "errors.New" && obj.FullName() != "fmt.Errorf" {
			return false
		}
		return !slices.ContainsFunc(x.Call.Args, func(a ssa.Value) bool {
			return st.leadsBy(a.Type(), useShared) != 0 && !st.plainValue(a, strict)
		})
	}
	return false
}

// printEffect returns what is done with the value that x is made of, if package fmt prints x and nothing else is done
// with it. It reads the value, and may call the methods of its type and of what it leads to. ok is false if it is not
// known which those are.
func (st *state) printEffect(x *ssa.MakeInterface) (e memEffect, ok bool) {
	for _, ref := range *x.Referrers() {
		if _, debug := ref.(*ssa.DebugRef); !debug && !isPrinted(ref) {
			return 0, false
		}
	}
	ok = st.printsAs(x.X.Type(), &e, map[types.Type]bool{})
	return e, ok
}

// isPrinted reports whether ins stores a value in the arguments of a function of package fmt that prints it.
func isPrinted(ins ssa.Instruction) bool {
	store, ok := ins.(*ssa.Store)
	if !ok {
		return false
	}
	elem, ok := store.Addr.(*ssa.IndexAddr)
	if !ok {
		return false
	}
	args, ok := elem.X.(*ssa.Alloc)
	if !ok || args.Comment != "varargs" {
		return false
	}
	for _, ref := range *args.Referrers() {
		switch x := ref.(type) {
		case *ssa.IndexAddr, *ssa.DebugRef:
		case *ssa.Slice:
			for _, use := range *x.Referrers() {
				call, ok := use.(ssa.CallInstruction)
				if !ok {
					return false
				}
				obj := ssaFuncObj(call.Common().StaticCallee())
				if obj == nil || !isFmtPrint(obj) {
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}

// isFmtPrint reports whether obj is fmt.Println or another function like it.
func isFmtPrint(obj *types.Func) bool {
	return obj.Pkg() != nil && obj.Pkg().Path() == "fmt" && strings.Contains(obj.Name(), "rint")
}

// printsAs adds to e what the methods do that package fmt may call on a value of type t. It reports whether they are known.
func (st *state) printsAs(t types.Type, e *memEffect, seen map[types.Type]bool) bool {
	t = types.Unalias(t)
	if seen[t] {
		return true
	}
	seen[t] = true
	if n, ok := t.(*types.Named); ok && n.Obj().Pkg() != nil && (n.Obj().Pkg().Path() == "sync" || n.Obj().Pkg().Path() == atomicPkg) {
		return false // it is read without its lock
	}
	methods := types.NewMethodSet(t)
	for _, name := range []string{"Error", "Format", "GoString", "String"} {
		sel := methods.Lookup(nil, name)
		if sel == nil || types.IsInterface(t) {
			continue
		}
		m := sel.Obj().(*types.Func)
		if m.Pkg() != nil && isStdPath(m.Pkg().Path()) {
			continue
		}
		fn := st.ssa.Pkg.Prog.FuncValue(m.Origin())
		if fn == nil || len(fn.Params) == 0 {
			return false
		}
		if use := st.leadsBy(fn.Params[0].Type(), useShared); use != 0 {
			*e |= st.paramEffect(fn, 0, use) &^ (effectReturn | effectReturnOpaque)
		}
	}
	prints := func(t types.Type) bool { return st.printsAs(t, e, seen) }
	switch u := t.Underlying().(type) {
	case *types.Basic:
		return u.Kind() != types.UnsafePointer
	case *types.Chan, *types.Signature:
		return true // its address
	case *types.Pointer:
		return prints(u.Elem())
	case *types.Slice:
		return prints(u.Elem())
	case *types.Array:
		return prints(u.Elem())
	case *types.Map:
		return prints(u.Key()) && prints(u.Elem())
	case *types.Struct:
		for f := range u.Fields() {
			if !prints(f.Type()) {
				return false
			}
		}
		return true
	}
	return false // an interface or a type parameter
}
