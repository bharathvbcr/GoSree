package ownership

import (
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// Promises of interface methods (SAFE011).
//
// //gosree:noescape on a method of a declared interface type says that no method behind it keeps an argument. A call through that type relies on it (promisedAt), so a value may get into the type only
// where the promise is seen to hold (checkPromises): from a concrete type whose methods keep it, or from an
// interface type that makes the same promise. Not seen are a value put there by reflection or package
// unsafe, and one that generic code asserts to a type parameter that is the interface.

// IfaceEffectFact is the promise of an interface method, for other packages.
type IfaceEffectFact struct{ annot.IfaceEffect }

// AFact marks IfaceEffectFact as an analysis fact.
func (*IfaceEffectFact) AFact() {}

func (*IfaceEffectFact) String() string { return "interface promise" }

// GobEncode writes the list.
func (f *IfaceEffectFact) GobEncode() ([]byte, error) {
	return appendBoolBits(nil, f.NoEscape), nil
}

// GobDecode reads what GobEncode wrote, and nothing more.
func (f *IfaceEffectFact) GobDecode(data []byte) error {
	var err error
	if f.NoEscape, data, err = readBoolBits(data); err != nil {
		return err
	}
	if len(data) != 0 {
		return errors.New("corrupt IfaceEffectFact")
	}
	return nil
}

func (st *state) exportIfaceEffects() {
	for m, eff := range st.ix.IfaceEffects {
		st.pass.ExportObjectFact(m, &IfaceEffectFact{*eff})
	}
}

// promise returns what method m promises when it is called through type t, or nil. Only a declared interface
// type makes promises: a type parameter stands for the types it is given, which are not converted, and an
// interface type written out is the same type with and without them. The type makes those of the methods it
// declares and of the interfaces it embeds. type J I has the methods of I but not their promises: export
// data gives J methods of its own, so another package would not know of them.
func (st *state) promise(t types.Type, m *types.Func) *annot.IfaceEffect {
	if named, ok := types.Unalias(t).(*types.Named); !ok || !types.IsInterface(named) || !declares(named, m) {
		return nil
	}
	m = m.Origin()
	if m.Pkg() == nil || m.Pkg() == st.pass.Pkg {
		return st.ix.IfaceEffects[m]
	}
	eff, known := st.ifaceEffects[m]
	if !known {
		var f IfaceEffectFact
		if st.pass.ImportObjectFact(m, &f) {
			eff = &f.IfaceEffect
		}
		if st.ifaceEffects == nil {
			st.ifaceEffects = map[*types.Func]*annot.IfaceEffect{}
		}
		st.ifaceEffects[m] = eff
	}
	return eff
}

// declares reports whether interface type t, or one it embeds, is the type that declares m.
func declares(t *types.Named, m *types.Func) bool {
	recv := m.Signature().Recv()
	if recv == nil {
		return false
	}
	if of, ok := types.Unalias(recv.Type()).(*types.Named); ok && of.Origin() == t.Origin() {
		return true
	}
	return embeds(t.Underlying().(*types.Interface), m)
}

func embeds(iface *types.Interface, m *types.Func) bool {
	for t := range iface.EmbeddedTypes() {
		switch t := types.Unalias(t).(type) {
		case *types.Named:
			if types.IsInterface(t) && declares(t, m) {
				return true
			}
		case *types.Interface:
			if embeds(t, m) {
				return true
			}
		}
	}
	return false
}

// promisedAt returns the summary that stands for every method behind the interface call cc: what the method
// promises (promise), and the worst for the rest. Only its leaks are of use.
func (st *state) promisedAt(cc *ssa.CallCommon) *summary {
	eff := st.promise(cc.Value.Type(), cc.Method)
	if eff == nil {
		return pessimistic
	}
	s := &summary{leakParam: make([]bool, len(eff.NoEscape))}
	for i := range s.leakParam {
		s.leakParam[i] = !eff.NoEscape[i]
	}
	return s
}

// checkPromises reports each place in fn where a value gets into an interface type without its methods being
// seen to keep the promises of that type.
func (st *state) checkPromises(fn *ssa.Function) {
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		switch x := ins.(type) {
		case *ssa.MakeInterface:
			if onlyCompared(x) {
				return
			}
			st.checkPromisesOf(x, x.X.Type(), x.Type())
		case *ssa.ChangeInterface:
			st.checkPromisesOf(x, x.X.Type(), x.Type())
		case *ssa.TypeAssert:
			st.checkPromisesOf(x, x.X.Type(), x.AssertedType)
		case *ssa.ChangeType:
			from, to := x.X.Type(), x.Type()
			p, ok1 := from.Underlying().(*types.Pointer)
			q, ok2 := to.Underlying().(*types.Pointer)
			if ok1 && ok2 && types.IsInterface(p.Elem()) {
				// (*I)(p): two types for one interface variable, which is read and written as both.
				st.checkPromisesOf(x, p.Elem(), q.Elem())
				st.checkPromisesOf(x, q.Elem(), p.Elem())
			} else if types.IsInterface(from) {
				st.checkPromisesOf(x, from, to)
			}
		}
	})
}

// onlyCompared reports whether x is made to compare an interface with a concrete value.
func onlyCompared(x *ssa.MakeInterface) bool {
	compared := false
	for _, r := range *x.Referrers() {
		switch r.(type) {
		case *ssa.DebugRef:
		case *ssa.BinOp:
			compared = true
		default:
			return false
		}
	}
	return compared
}

func (st *state) checkPromisesOf(ins ssa.Instruction, from, to types.Type) {
	iface, ok := to.Underlying().(*types.Interface)
	if !ok || types.Identical(from, to) {
		return
	}
	for m := range iface.Methods() {
		want := st.promise(to, m)
		if want == nil {
			continue
		}
		have, impl := st.methodPromise(from, m)
		if have.pessimistic {
			st.brokenPromise(ins, to, from, m, impl, "but %s is not known to keep that promise")
			continue
		}
		for i := range want.NoEscape {
			if i > 0 && st.cls.Shareable(m.Signature().Params().At(i-1).Type()) {
				continue // of no use to a caller; T in a generic method, where it is int here, may be memory
			}
			if want.NoEscape[i] {
				if why := noEscapeViolation(have, i, have.apart); why != "" {
					st.brokenPromise(ins, to, from, m, impl, "but in %s "+argName(m, i)+" "+why)
				}
			}
		}
	}
}

// brokenPromise reports that the method of from for m may not keep its promise, with what is known of that.
func (st *state) brokenPromise(ins ssa.Instruction, to, from types.Type, m, impl *types.Func, why string) {
	qual := types.RelativeTo(st.pass.Pkg)
	source := types.TypeString(from, qual)
	if impl != nil {
		source = impl.FullName()
	}
	msg := fmt.Sprintf("a value of type %s becomes %s here, whose method %s is //gosree:noescape, %s",
		types.TypeString(from, qual), types.TypeString(to, qual), m.Name(), fmt.Sprintf(why, source))
	for _, pos := range st.convertedAt(ins, from, to) {
		st.report(pos, IfaceEffect, msg)
	}
}

// convertedAt returns where ins, a conversion from one type to another, is written. An assignment, a call or
// a return that converts gives the instruction no position. Then it is every place in the function where an
// expression of the first type is given to something of the second: the finding is the same for all of them.
func (st *state) convertedAt(ins ssa.Instruction, from, to types.Type) []token.Pos {
	if ins.Pos().IsValid() {
		return []token.Pos{ins.Pos()}
	}
	var at []ast.Expr
	given := func(e ast.Expr, x, t types.Type) {
		if x != nil && t != nil && types.Identical(x, from) && types.Identical(t, to) && !slices.Contains(at, e) {
			at = append(at, e)
		}
	}
	fn := ins.Parent()
	if syntax := fn.Syntax(); syntax != nil {
		// The body of a range over a function is a function of its own, but a return in it is one of the
		// function around it.
		around := fn
		for _, loop := around.Syntax().(*ast.RangeStmt); loop && around.Parent() != nil; _, loop = around.Syntax().(*ast.RangeStmt) {
			around = around.Parent()
		}
		st.givenIn(syntax, around.Signature.Results(), given)
	} else {
		for _, f := range st.pass.Files {
			for _, d := range f.Decls {
				if d, ok := d.(*ast.GenDecl); ok {
					st.givenIn(d, nil, given)
				}
			}
		}
	}
	// The value converted is often made in the expression: then it is that one.
	if made := madeAt(ins); made.IsValid() {
		for _, e := range at {
			if e.Pos() <= made && made < e.End() {
				return []token.Pos{e.Pos()}
			}
		}
	}
	if len(at) == 0 {
		return []token.Pos{posOf(ins, ins)}
	}
	out := make([]token.Pos, len(at))
	for i, e := range at {
		out[i] = e.Pos()
	}
	return out
}

// madeAt returns the position of the instruction that makes the value which conversion ins is of, or no
// position.
func madeAt(ins ssa.Instruction) token.Pos {
	v := *ins.Operands(nil)[0]
	if x, ok := v.(*ssa.Extract); ok {
		v = x.Tuple
	}
	if _, ok := v.(ssa.Instruction); !ok {
		return token.NoPos
	}
	return v.Pos()
}

// givenIn calls given for the expressions under root, except in function literals below it, that are assigned,
// passed, returned, sent, ranged over or put in a composite literal, with the type of what is given and of what
// it is given to. An expression with several values is given with each.
func (st *state) givenIn(root ast.Node, results *types.Tuple, given func(e ast.Expr, x, t types.Type)) {
	info := st.pass.TypesInfo
	list := func(es []ast.Expr, n int, to func(i int) types.Type) {
		if len(es) == 1 {
			if tuple, ok := info.TypeOf(es[0]).(*types.Tuple); ok {
				for i := range tuple.Len() {
					given(es[0], tuple.At(i).Type(), to(i))
				}
				return
			}
			if n == 2 { // v, ok := x.(T), and a receive and an index of a map
				given(es[0], info.TypeOf(es[0]), to(0))
				return
			}
		}
		for i, e := range es {
			given(e, info.TypeOf(e), to(i))
		}
	}
	ast.Inspect(root, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return n == root
		case *ast.AssignStmt:
			list(n.Rhs, len(n.Lhs), func(i int) types.Type { return info.TypeOf(n.Lhs[i]) })
		case *ast.ValueSpec:
			list(n.Values, len(n.Names), func(i int) types.Type { return info.TypeOf(n.Names[i]) })
		case *ast.ReturnStmt:
			if results != nil {
				list(n.Results, results.Len(), func(i int) types.Type { return results.At(i).Type() })
			}
		case *ast.RangeStmt:
			if n.Tok == token.ASSIGN {
				k, v := rangedOver(info.TypeOf(n.X))
				given(n.X, k, info.TypeOf(n.Key))
				if n.Value != nil {
					given(n.X, v, info.TypeOf(n.Value))
				}
			}
		case *ast.SendStmt:
			if ch, ok := info.TypeOf(n.Chan).Underlying().(*types.Chan); ok {
				given(n.Value, info.TypeOf(n.Value), ch.Elem())
			}
		case *ast.CallExpr:
			fun := info.TypeOf(n.Fun)
			if fun == nil {
				break
			}
			sig, ok := fun.Underlying().(*types.Signature)
			if !ok {
				break // a conversion, which has a position
			}
			list(n.Args, 1, func(i int) types.Type {
				last := sig.Params().Len() - 1
				if !sig.Variadic() || i < last || n.Ellipsis.IsValid() {
					return sig.Params().At(i).Type()
				}
				if s, ok := sig.Params().At(last).Type().(*types.Slice); ok {
					return s.Elem()
				}
				return nil
			})
		case *ast.CompositeLit:
			st.givenInLiteral(n, given)
		}
		return true
	})
}

func (st *state) givenInLiteral(lit *ast.CompositeLit, givenTo func(e ast.Expr, x, t types.Type)) {
	info := st.pass.TypesInfo
	given := func(e ast.Expr, t types.Type) { givenTo(e, info.TypeOf(e), t) }
	t := info.TypeOf(lit).Underlying()
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem().Underlying() // the &T left out in []*T{{...}}
	}
	for i, e := range lit.Elts {
		kv, keyed := e.(*ast.KeyValueExpr)
		if keyed {
			e = kv.Value
		}
		switch t := t.(type) {
		case *types.Struct:
			if !keyed {
				given(e, t.Field(i).Type())
			} else if f, ok := kv.Key.(*ast.Ident); ok {
				given(e, info.TypeOf(f))
			}
		case *types.Map:
			given(kv.Key, t.Key())
			given(e, t.Elem())
		case interface{ Elem() types.Type }: // array or slice
			given(e, t.Elem())
		}
	}
}

// rangedOver returns the types of the key and the value of a range over a value of type t, nil if there is none
// or it is no use to put it in an interface type with methods.
func rangedOver(t types.Type) (key, value types.Type) {
	switch t := t.Underlying().(type) {
	case *types.Map:
		return t.Key(), t.Elem()
	case *types.Chan:
		return t.Elem(), nil
	case *types.Pointer:
		if a, ok := t.Elem().Underlying().(*types.Array); ok {
			return nil, a.Elem()
		}
	case *types.Signature:
		if t.Params().Len() == 1 {
			if yield, ok := t.Params().At(0).Type().Underlying().(*types.Signature); ok {
				at := func(i int) types.Type {
					if i < yield.Params().Len() {
						return yield.Params().At(i).Type()
					}
					return nil
				}
				return at(0), at(1)
			}
		}
	case interface{ Elem() types.Type }: // array or slice
		return nil, t.Elem()
	}
	return nil, nil
}

// argName names argument i of a call of m.
func argName(m *types.Func, i int) string {
	if i == 0 {
		return "the receiver"
	}
	if name := m.Signature().Params().At(i - 1).Name(); name != "" && name != "_" {
		return "parameter " + name
	}
	return fmt.Sprintf("parameter %d", i)
}

// methodPromise returns what is known of the method that a value of type from has for m, as a summary, and that
// method if it is a concrete one.
func (st *state) methodPromise(from types.Type, m *types.Func) (*summary, *types.Func) {
	promised := func(t types.Type, m *types.Func) *summary {
		eff := st.promise(t, m)
		if eff == nil {
			return pessimistic
		}
		s := &summary{}
		for i := range eff.NoEscape {
			s.leakParam = append(s.leakParam, !eff.NoEscape[i])
		}
		return s
	}
	if _, ok := types.Unalias(from).(*types.TypeParam); ok {
		return pessimistic, nil
	}
	sel := types.NewMethodSet(from).Lookup(m.Pkg(), m.Name())
	if sel == nil {
		return pessimistic, nil // an assertion: from does not have the method
	}
	obj, ok := sel.Obj().(*types.Func)
	if !ok {
		return pessimistic, nil
	}
	if types.IsInterface(from) {
		return promised(from, obj), nil
	}
	if recv := obj.Signature().Recv(); recv != nil && types.IsInterface(recv.Type()) {
		// Promoted from an embedded interface.
		return promised(embeddedAt(from, sel.Index()), obj), obj
	}
	if fn := st.ssa.Pkg.Prog.FuncValue(obj.Origin()); fn != nil {
		s := st.summary(fn)
		if apart := st.keptApart(fn, s); apart != nil {
			c := *s
			c.apart = apart
			s = &c
		}
		return s, obj
	}
	return pessimistic, obj
}

// embeddedAt returns the type of the embedded field that the method at index, a types.Selection's, is
// promoted from.
func embeddedAt(t types.Type, index []int) types.Type {
	for _, i := range index[:len(index)-1] {
		if p, ok := t.Underlying().(*types.Pointer); ok {
			t = p.Elem()
		}
		t = t.Underlying().(*types.Struct).Field(i).Type()
	}
	return t
}

// noEscapeViolation says how a function with summary s, and with the arguments apart (keptApart), may let argument i
// go, or "".
func noEscapeViolation(s *summary, i int, apart []bool) string {
	switch {
	case s.leaks(i) || s.spawns(i) || s.isIso(i):
		return "may be kept or shared"
	case i < len(apart) && apart[i]:
	case slices.ContainsFunc(s.links, func(l Link) bool { return (l.A == i) != (l.B == i) }):
		return "may be kept in another argument or returned"
	}
	return ""
}

// What a function literal captures counts as one memory in the graph, since whoever has the literal has all of it:
//
//	func (l *log) Info(e *Event) { defer func() { l.n += e.N }() }
//
// links e to l here, though nothing of e is put in l. That is needed where the literal is stored or returned. Where
// it is only run, what its body keeps is in its own summary (freeLeaks). A promise asks for no more than that.

// keptApart returns the arguments of method fn, whose summary is s, that are linked to others by nothing but
// function literals that are only run. nil if there are none.
func (st *state) keptApart(fn *ssa.Function, s *summary) []bool {
	if fn.Signature.Recv() == nil || s.pessimistic || !slices.ContainsFunc(s.links, func(l Link) bool { return l.A != l.B }) {
		return nil
	}
	if len(fn.Blocks) == 0 {
		return s.apart
	}
	if a, known := st.apart[fn]; known {
		return a
	}
	if st.apart == nil {
		st.apart = map[*ssa.Function][]bool{}
	}
	st.apart[fn] = nil
	literals := false
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		_, ok := ins.(*ssa.MakeClosure)
		literals = literals || ok
	})
	if !literals {
		return nil
	}
	alone := summarise(fn, st.buildGraphOf(fn, true), st)
	out := make([]bool, len(fn.Params))
	for i := range out {
		out[i] = noEscapeViolation(s, i, nil) != "" && noEscapeViolation(alone, i, nil) == ""
	}
	if slices.Contains(out, true) {
		st.apart[fn] = out
	}
	return st.apart[fn]
}

// onlyRun reports whether all that is done with the literal mc is to call it in g's function, there or in a function
// it is given to that only calls it, and it gives nothing back.
func (g *graph) onlyRun(mc *ssa.MakeClosure) bool {
	for v := range mc.Fn.(*ssa.Function).Signature.Results().Variables() {
		if !g.st.cls.Shareable(v.Type()) {
			return false
		}
	}
	for _, r := range *mc.Referrers() {
		switch r := r.(type) {
		case *ssa.DebugRef:
		case *ssa.Call, *ssa.Defer:
			if cc := r.(ssa.CallInstruction).Common(); cc.Value != mc && !g.isSyncCallArg(r, cc, mc) {
				return false
			}
		default:
			return false
		}
	}
	return true
}
