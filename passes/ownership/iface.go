package ownership

import (
	"cmp"
	"fmt"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/internal/kinds"
)

// ifaceSummary returns the ownership summary for calling an interface method in O(1) time.
// It checks the curated function summary registry first, then local/imported //gosree:readonly and
// //gosree:noescape interface-method effect facts, and falls back to pessimistic for unannotated
// interface methods.
func (st *state) ifaceSummary(method *types.Func) *summary {
	if method == nil {
		return pessimistic
	}
	orig := method.Origin()
	if orig.Pkg() != st.pass.Pkg {
		if o, ok := kinds.FuncOverrideFor(orig.FullName()); ok {
			return &summary{leakParam: o.Leaks, writeParam: o.Writes, fresh: o.Fresh}
		}
	}
	eff, ok := st.ix.IfaceEffectFor(orig)
	if !ok {
		return pessimistic
	}
	n := max(len(eff.NoEscape), len(eff.ReadOnly))
	leaks := make([]bool, n)
	writes := make([]bool, n)
	for i := range n {
		leaks[i] = i >= len(eff.NoEscape) || !eff.NoEscape[i]
		writes[i] = i >= len(eff.ReadOnly) || !eff.ReadOnly[i]
	}
	return &summary{
		leakParam:  leaks,
		writeParam: writes,
		fresh:      false,
	}
}

type annotatedIface struct {
	iface   *types.Interface
	name    string
	methods []*types.Func
}

type ifaceCheckKey struct {
	ifaceMethod *types.Func
	implFunc    *types.Func
}

// checkIfaceConformance verifies that every concrete type in this package (or converted to an
// annotated interface in this package) that implements an annotated interface satisfies every
// //gosree:noescape and //gosree:readonly bound declared on its methods. Violations are reported
// as SAFE011.
func (st *state) checkIfaceConformance(fns []*ssa.Function) {
	allEffs := st.ix.AllIfaceEffects()
	if len(allEffs) == 0 {
		return
	}

	// Group annotated methods by their enclosing *types.Interface.
	byIface := map[*types.Interface]*annotatedIface{}
	sortedMethods := slices.SortedFunc(maps.Keys(allEffs), func(a, b *types.Func) int {
		return strings.Compare(a.FullName(), b.FullName())
	})
	for _, m := range sortedMethods {
		recv := m.Signature().Recv()
		if recv == nil {
			continue
		}
		rt := recv.Type()
		if named, ok := types.Unalias(rt).(*types.Named); ok && named.TypeParams().Len() > 0 {
			// Uninstantiated generic interfaces are checked at concrete MakeInterface sites.
			continue
		}
		iface, ok := rt.Underlying().(*types.Interface)
		if !ok {
			continue
		}
		ai := byIface[iface]
		if ai == nil {
			ai = &annotatedIface{iface: iface, name: rt.String()}
			byIface[iface] = ai
		}
		ai.methods = append(ai.methods, m)
	}
	if len(byIface) == 0 {
		return
	}
	ifaces := slices.SortedFunc(maps.Values(byIface), func(a, b *annotatedIface) int {
		return strings.Compare(a.name, b.name)
	})

	// Build a fast lookup from *types.Func to *ssa.Function for this package's concrete methods.
	ssaByObj := make(map[*types.Func]*ssa.Function, len(fns))
	for _, fn := range fns {
		if obj, ok := fn.Object().(*types.Func); ok && fn.Synthetic == "" {
			ssaByObj[obj.Origin()] = fn
		}
	}

	checked := map[ifaceCheckKey]bool{}

	// 1. Check every concrete defined type declared in this package (package-level and local).
	var concreteTypes []*types.TypeName
	seenTN := map[*types.TypeName]bool{}
	for _, obj := range st.pass.TypesInfo.Defs {
		tn, ok := obj.(*types.TypeName)
		if !ok || tn == nil || tn.IsAlias() || tn.Pkg() != st.pass.Pkg || seenTN[tn] {
			continue
		}
		seenTN[tn] = true
		named, ok := tn.Type().(*types.Named)
		if !ok || named.TypeParams().Len() > 0 {
			continue
		}
		if _, isIface := named.Underlying().(*types.Interface); isIface {
			continue
		}
		concreteTypes = append(concreteTypes, tn)
	}
	slices.SortFunc(concreteTypes, func(a, b *types.TypeName) int {
		return cmp.Or(cmp.Compare(a.Pos(), b.Pos()), strings.Compare(a.Name(), b.Name()))
	})

	for _, tn := range concreteTypes {
		valType := tn.Type()
		ptrType := types.NewPointer(valType)
		for _, ai := range ifaces {
			if types.Implements(valType, ai.iface) {
				st.checkTypeAgainstIface(valType, tn.Pos(), ai, allEffs, ssaByObj, checked)
			}
			if types.Implements(ptrType, ai.iface) {
				st.checkTypeAgainstIface(ptrType, tn.Pos(), ai, allEffs, ssaByObj, checked)
			}
		}
	}

	// 2. Also check explicit interface conversions (MakeInterface) in this package's functions,
	// catching anonymous structs, instantiated generic types, or external concrete types converted
	// to an annotated interface here.
	for _, fn := range fns {
		for _, blk := range fn.Blocks {
			for _, ins := range blk.Instrs {
				mi, ok := ins.(*ssa.MakeInterface)
				if !ok {
					continue
				}
				targetIface, ok := mi.Type().Underlying().(*types.Interface)
				if !ok {
					continue
				}
				concrete := mi.X.Type()
				if types.IsInterface(concrete) {
					continue
				}
				for i := range targetIface.NumMethods() {
					m := targetIface.Method(i).Origin()
					eff, has := allEffs[m]
					if !has {
						continue
					}
					sel := types.NewMethodSet(concrete).Lookup(m.Pkg(), m.Name())
					if sel == nil {
						continue
					}
					implFunc, ok := sel.Obj().(*types.Func)
					if !ok {
						continue
					}
					st.checkMethodConformance(concrete, mi.Pos(), mi.Type().String(), m, eff, implFunc, ssaByObj, checked)
				}
			}
		}
	}
}

func (st *state) checkTypeAgainstIface(concrete types.Type, fallbackPos token.Pos, ai *annotatedIface, allEffs map[*types.Func]annot.IfaceEffect, ssaByObj map[*types.Func]*ssa.Function, checked map[ifaceCheckKey]bool) {
	mset := types.NewMethodSet(concrete)
	for _, m := range ai.methods {
		eff := allEffs[m]
		sel := mset.Lookup(m.Pkg(), m.Name())
		if sel == nil {
			continue
		}
		implFunc, ok := sel.Obj().(*types.Func)
		if !ok {
			continue
		}
		st.checkMethodConformance(concrete, fallbackPos, ai.name, m, eff, implFunc, ssaByObj, checked)
	}
}

func (st *state) checkMethodConformance(concrete types.Type, fallbackPos token.Pos, ifaceName string, ifaceMethod *types.Func, eff annot.IfaceEffect, implFunc *types.Func, ssaByObj map[*types.Func]*ssa.Function, checked map[ifaceCheckKey]bool) {
	origImpl := implFunc.Origin()
	key := ifaceCheckKey{ifaceMethod: ifaceMethod.Origin(), implFunc: origImpl}
	if checked[key] {
		return
	}
	checked[key] = true

	sum := st.conformanceSummary(origImpl, ssaByObj)

	reportPos := fallbackPos
	if origImpl.Pkg() == st.pass.Pkg && origImpl.Pos().IsValid() {
		reportPos = origImpl.Pos()
	}
	var related []analysis.RelatedInformation
	if ifaceMethod.Pkg() == st.pass.Pkg && eff.Pos.IsValid() && eff.Pos != reportPos {
		related = []analysis.RelatedInformation{{
			Pos:     eff.Pos,
			Message: fmt.Sprintf("interface method %s.%s declares this effect contract", ifaceName, ifaceMethod.Name()),
		}}
	}

	n := max(len(eff.NoEscape), len(eff.ReadOnly))
	for i := range n {
		pName := implParamLabel(origImpl, i)
		if i < len(eff.NoEscape) && eff.NoEscape[i] {
			if reason := noEscapeViolation(sum, i); reason != "" {
				st.reportRelated(reportPos, IfaceEffect,
					fmt.Sprintf("method (%s).%s violates //gosree:noescape on %s.%s: %s %s",
						concrete, origImpl.Name(), ifaceName, ifaceMethod.Name(), pName, reason),
					related)
			}
		}
		if i < len(eff.ReadOnly) && eff.ReadOnly[i] {
			if sum.writes(i) {
				st.reportRelated(reportPos, IfaceEffect,
					fmt.Sprintf("method (%s).%s violates //gosree:readonly on %s.%s: %s may be written%s",
						concrete, origImpl.Name(), ifaceName, ifaceMethod.Name(), pName, sum.unavailable()),
					related)
			}
		}
	}
}

// conformanceSummary returns the converged summary for a concrete method implementation.
func (st *state) conformanceSummary(implFunc *types.Func, ssaByObj map[*types.Func]*ssa.Function) *summary {
	if implFunc.Pkg() == st.pass.Pkg {
		if fn, ok := ssaByObj[implFunc]; ok {
			return st.summary(fn)
		}
		return pessimistic
	}
	if o, ok := kinds.FuncOverrideFor(implFunc.FullName()); ok {
		return &summary{leakParam: o.Leaks, writeParam: o.Writes, fresh: o.Fresh}
	}
	var f FuncFact
	if !st.pass.ImportObjectFact(implFunc, &f) || f.Unknown {
		return pessimistic
	}
	return &summary{
		leakParam:   f.Leaks,
		isoParam:    f.Iso,
		spawnParam:  f.Spawns,
		writeParam:  f.Writes,
		fresh:       f.Fresh,
		freshResult: f.FreshResult,
		links:       f.Links,
		acquires:    f.Acquires,
	}
}

// noEscapeViolation reports why sum violates a //gosree:noescape promise on parameter i, or "" if
// it conforms. A parameter that leaks, is linked to another parameter or result (e.g. stored into
// the receiver or returned), is spawned, or is consumed as //gosree:iso violates noescape.
func noEscapeViolation(sum *summary, i int) string {
	if sum.pessimistic {
		return "may retain or share it (summary unavailable)"
	}
	if sum.leaks(i) {
		return "may escape or be retained"
	}
	if sum.spawns(i) {
		return "is started on another goroutine"
	}
	if sum.isIso(i) {
		return "is consumed as //gosree:iso"
	}
	for _, l := range sum.links {
		if l.A == i || l.B == i {
			return "may alias or be retained via another parameter or result"
		}
	}
	return ""
}

func implParamLabel(fn *types.Func, idx int) string {
	if idx == 0 {
		return "receiver"
	}
	params := fn.Signature().Params()
	pi := idx - 1
	if pi >= 0 && pi < params.Len() {
		if name := params.At(pi).Name(); name != "" {
			return fmt.Sprintf("parameter %q", name)
		}
	}
	return fmt.Sprintf("parameter %d", idx)
}
