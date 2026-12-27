package ownership

import (
	"errors"
	"go/types"
	"maps"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/types/typeutil"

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

// isContainerStore reports whether fn puts its last argument in its receiver, and does nothing else with it.
func isContainerStore(fn *ssa.Function) bool {
	obj := ssaFuncObj(fn)
	if obj == nil {
		return false
	}
	switch obj.FullName() {
	case "(*sync.Map).Store", "(*" + atomicPkg + ".Pointer[T]).Store", "(*" + atomicPkg + ".Value).Store":
		return true
	}
	return false
}

// newContents finds out whether the errors, channels, sync.Maps and the like that g puts in some memory are new, so that
// nobody but g can have them. made are those that g makes, or gets new from a function: where else they go is seen from
// there.
type newContents struct {
	st       *state
	g        *graph
	given    bool          // what comes from a parameter of g.fn counts as new
	frozenAt *frozenRegion // what is stored in a container after it is reported where it is then written
	made     []ssa.Value
	vals     map[ssa.Value]bool
	regs     map[*node]bool
}

// resultAlone reports whether nobody but the caller of g.fn has the errors and containers that r, a result of ret, leads
// to. reg is the memory of r, or nil if r is such a value itself. given is as for funcAlone.
func (st *state) resultAlone(g *graph, ret *ssa.Return, r ssa.Value, reg map[*node]bool, given bool) bool {
	in := &newContents{st: st, g: g, given: given}
	if obj := ssaFuncObj(g.fn); reg != nil && st.isFrozenFuncObj(obj) && !st.cls.Shareable(r.Type()) {
		// Where else this memory comes from and goes to was checked (validateFrozenFuncs).
		if !in.regionNew(reg) {
			return false
		}
	} else if !in.valueNew(r) {
		return false
	}
	w := st.opaqueEffects(g, reg, in.made)
	var starts, writes bool
	for ins, e := range w.at {
		if e&effectKeep != 0 || e&effectStart != 0 && e&effectWrite != 0 {
			return false
		}
		_, lit := ins.(*ssa.MakeClosure)
		starts, writes = starts || e&effectStart != 0, writes || lit && e&effectWrite != 0
	}
	for _, other := range ret.Results {
		if other != r && w.uses[other] != 0 {
			return false // the caller gets it twice, and does not see that
		}
	}
	return !starts || !writes
}

// regionNew reports whether all that is put in the memory of reg is new, as far as the graph does not have it.
func (c *newContents) regionNew(reg map[*node]bool) bool {
	g, st := c.g, c.st
	in := func(v ssa.Value) bool {
		n := g.val(v)
		return n != nil && reg[n.Find()]
	}
	known := func(v ssa.Value) bool { return in(v) || st.unseenBy(v.Type()) == 0 || c.valueNew(v) }
	ok := true
	for _, fn := range g.funcs() {
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			if !ok {
				return
			}
			switch x := ins.(type) {
			case *ssa.Store:
				ok = !g.within(x.Addr, reg) || known(x.Val)
			case *ssa.MapUpdate:
				ok = !in(x.Map) || known(x.Key) && known(x.Value)
			case *ssa.Extract:
				if call, isCall := x.Tuple.(*ssa.Call); isCall && in(x) {
					ok = c.callNew(call, x.Index, x.Type(), in)
				}
			case *ssa.Call:
				if b, isBuiltin := x.Call.Value.(*ssa.Builtin); isBuiltin {
					if name := b.Name(); (name == "append" || name == "copy") && in(x.Call.Args[0]) || name == "append" && in(x) {
						ok = known(x.Call.Args[1])
					}
					return
				}
				if isContainerStore(x.Call.StaticCallee()) {
					ok = !g.within(x.Call.Args[0], reg) || c.storedNew(x)
					return
				}
				if in(x) {
					ok = c.callNew(x, 0, x.Type(), in)
				}
				if callee := x.Call.StaticCallee(); ok && callee != nil && slices.ContainsFunc(x.Call.Args, in) {
					// It may put an argument in another one.
					for i, a := range x.Call.Args {
						if use := st.unseenBy(a.Type()); use != 0 && st.cls.Shareable(a.Type()) && !g.within(a, reg) && st.paramEffect(callee, i, use)&effectKeep != 0 {
							ok = ok && c.valueNew(a)
						}
					}
				}
			}
		})
	}
	return ok
}

// storedNew reports whether the call, which stores in a container, stores something new.
func (c *newContents) storedNew(call *ssa.Call) bool {
	if c.frozenAt != nil && c.frozenAt.isAfter(c.g, call) {
		return true
	}
	return !slices.ContainsFunc(call.Call.Args[1:], func(a ssa.Value) bool { return !c.valueNew(a) })
}

// callNew reports whether nobody else has the errors and containers that result i, of type t, of the call leads to. If the
// call is handed some of the memory that in is of, they are taken to come from there.
func (c *newContents) callNew(call *ssa.Call, i int, t types.Type, in func(ssa.Value) bool) bool {
	if c.st.unseenBy(t) == 0 || slices.ContainsFunc(call.Call.Args, in) {
		return true
	}
	callee := call.Call.StaticCallee()
	if c.st.funcAlone(callee, i, false) {
		return true
	}
	// What is left is one that has none but those that it was given.
	leads := func(t types.Type) memUse { return c.st.leadsBy(t, useShared) }
	if obj := ssaFuncObj(callee); obj != nil && obj.Pkg() != nil && isStdPath(obj.Pkg().Path()) {
		leads = c.st.unseenBy // it may wrap an error, but not other memory
	} else if !c.st.funcAlone(callee, i, true) {
		return false
	}
	return !slices.ContainsFunc(call.Call.Args, func(a ssa.Value) bool { return leads(a.Type()) != 0 && !c.valueNew(a) })
}

// valueNew reports whether v, and all it leads to, is new.
func (c *newContents) valueNew(v ssa.Value) bool {
	g := c.g
	if done, ok := c.vals[v]; ok {
		return done
	}
	if c.vals == nil {
		c.vals, c.regs = map[ssa.Value]bool{}, map[*node]bool{}
	}
	c.vals[v] = true // a value that leads to itself adds nothing
	ok := c.isNew(v)
	if n := g.val(v); ok && n != nil && !c.regs[n.Find()] {
		c.regs[n.Find()] = true
		reg := g.region(n)
		for m := range reg {
			for _, e := range m.Data {
				switch {
				case e.kind != evForeign && e.kind != evEscape:
				case c.given && e.kind == evForeign && e.param >= 0:
				case e.kind == evForeign && e.global != nil && c.st.plainError(e.global):
				case e.kind == evEscape && wraps(e.instr):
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
		for _, s := range st.usesOfLocal(x).stores {
			if !c.valueNew(s.val) {
				return false
			}
		}
		return c.storesNew(x)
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
	case *ssa.Slice:
		return c.valueNew(x.X)
	case *ssa.TypeAssert:
		return c.valueNew(x.X)
	case *ssa.Field:
		return c.valueNew(x.X)
	case *ssa.Phi:
		return allNew(x.Edges)
	case *ssa.Extract:
		if call, ok := x.Tuple.(*ssa.Call); ok {
			c.made = append(c.made, x)
			return c.callNew(call, x.Index, x.Type(), func(ssa.Value) bool { return false })
		}
		return false
	case *ssa.UnOp:
		if gl, ok := x.X.(*ssa.Global); ok {
			return st.plainError(gl)
		}
		vals, ok := st.loadedLocal(g, x)
		return ok && allNew(vals)
	case *ssa.Parameter:
		if a, ok := g.inlinedArgs[x]; ok {
			return c.valueNew(a)
		}
		return c.given && x.Parent() == g.fn
	case *ssa.FreeVar:
		b, ok := g.inlinedBindings[x]
		return ok && c.valueNew(b)
	case *ssa.Call:
		c.made = append(c.made, x)
		return c.callNew(x, 0, x.Type(), func(ssa.Value) bool { return false })
	}
	return false
}

// storesNew reports whether what is stored in the container x, if it is one, is new.
func (c *newContents) storesNew(x *ssa.Alloc) bool {
	for _, ref := range *x.Referrers() {
		if call, ok := ref.(*ssa.Call); ok && isContainerStore(call.Call.StaticCallee()) && call.Call.Args[0] == x && !c.storedNew(call) {
			return false
		}
	}
	return true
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

// aloneKey is a question to funcAlone.
type aloneKey struct {
	fn     *ssa.Function
	result int
	given  bool
}

// funcAlone reports whether nothing but its caller has the errors and containers that a result of fn leads to: the one
// with index result. If given is set, those that a caller hands to fn do not count.
func (st *state) funcAlone(fn *ssa.Function, result int, given bool) bool {
	obj := ssaFuncObj(fn)
	if obj == nil {
		return false
	}
	if obj.Pkg() != st.pass.Pkg {
		return !given && st.isFrozenAlone(obj)
	}
	k := aloneKey{canonicalBodyFn(fn), result, given}
	if alone, ok := st.aloneFuncs[k]; ok {
		return alone
	}
	if st.aloneFuncs == nil {
		st.aloneFuncs = map[aloneKey]bool{}
	}
	st.aloneFuncs[k] = false // one that calls itself is not known
	alone := len(k.fn.Blocks) > 0 && st.returnsAlone(st.graphOf(k.fn), result, given)
	st.aloneFuncs[k] = alone
	return alone
}

// plainError reports whether the package variable gl holds an error that only the standard library made: such an error
// has nothing that can be written.
func (st *state) plainError(gl *ssa.Global) bool {
	if gl.Pkg == nil || !isInterface(gl.Type().(*types.Pointer).Elem()) {
		return false
	}
	if isStdPath(gl.Pkg.Pkg.Path()) {
		return true
	}
	if gl.Pkg != st.ssa.Pkg {
		return false
	}
	found, plain := false, true
	fns := append(sourceFuncs(st.ssa), st.ssa.Pkg.Func("init"))
	for _, fn := range fns {
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			var ops [8]*ssa.Value
			for _, op := range ins.Operands(ops[:0]) {
				if *op != gl {
					continue
				}
				switch x := ins.(type) {
				case *ssa.UnOp, *ssa.DebugRef:
				case *ssa.Store:
					found = true
					call, ok := x.Val.(*ssa.Call)
					if !ok || x.Addr != gl {
						plain = false
						break
					}
					obj := ssaFuncObj(call.Call.StaticCallee())
					plain = plain && obj != nil && obj.FullName() == "errors.New"
				default:
					plain = false
				}
			}
		})
	}
	return found && plain
}
