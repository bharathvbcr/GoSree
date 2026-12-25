package annot

import (
	"go/ast"
	"go/types"
)

// IfaceEffect is what //gosree:noescape and //gosree:readonly on an interface method promise for every
// method that stands behind it. Index 0 is the receiver, and the parameters follow.
type IfaceEffect struct {
	// NoEscape[i]: the call does not keep, share or return memory of argument i.
	NoEscape []bool
	// ReadOnly[i]: the call does not write memory reachable from argument i.
	ReadOnly []bool
}

// applyIfaceEffect applies //gosree:noescape or //gosree:readonly. Without arguments it is about the receiver
// and every parameter, with arguments about the parameters named.
func (a *applier) applyIfaceEffect(lead, verb, args string, target ast.Node, ifaceOf map[*ast.Field]*ast.InterfaceType) {
	f, ok := target.(*ast.Field)
	if !ok || ifaceOf[f] == nil {
		a.malformed("%s%s must be on a method of an interface", lead, verb)
		return
	}
	ft, ok := f.Type.(*ast.FuncType)
	if !ok || len(f.Names) != 1 {
		a.malformed("%s%s must be on a method of an interface, not on an embedded interface or a union", lead, verb)
		return
	}
	fn, ok := a.pass.TypesInfo.Defs[f.Names[0]].(*types.Func)
	if !ok {
		return
	}
	// Two interface types written out are the same type whatever is written on their methods, so a value
	// gets from one to the other with no conversion that could be checked. A declared type is itself only.
	if recv := fn.Signature().Recv(); recv == nil || !isNamed(recv.Type()) {
		a.malformed("%s%s must be on a method of a declared interface type (type I interface{ ... })", lead, verb)
		return
	}
	n := 1 + fn.Signature().Params().Len()
	about := make([]bool, n)
	if args == "" {
		for i := range about {
			about[i] = true
		}
	} else {
		index := map[string]int{}
		next := 1
		for _, p := range ft.Params.List {
			for _, id := range p.Names {
				index[id.Name] = next
				next++
			}
			if len(p.Names) == 0 {
				next++
			}
		}
		for _, name := range splitNames(args) {
			i, ok := index[name]
			if !ok || name == "_" {
				a.malformed("%s%s names %q, which is not a parameter of %s", lead, verb, name, fn.Name())
				return
			}
			if about[i] {
				a.malformed("%s%s names %q twice", lead, verb, name)
				return
			}
			about[i] = true
		}
	}
	eff := a.ix.IfaceEffects[fn]
	if eff == nil {
		eff = &IfaceEffect{NoEscape: make([]bool, n), ReadOnly: make([]bool, n)}
	}
	promised := eff.ReadOnly
	if verb == "noescape" {
		promised = eff.NoEscape
	}
	for i := range about {
		if about[i] && promised[i] {
			a.malformed("%s%s repeats an earlier %s%s on %s", lead, verb, lead, verb, fn.Name())
			return
		}
	}
	for i := range about {
		promised[i] = promised[i] || about[i]
	}
	a.ix.IfaceEffects[fn] = eff
}

func isNamed(t types.Type) bool {
	_, ok := types.Unalias(t).(*types.Named)
	return ok
}
