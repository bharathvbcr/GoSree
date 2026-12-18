package ownership

import (
	"errors"
	"fmt"
	"go/token"
	"go/types"
	"sort"

	"golang.org/x/tools/go/ssa"
)

// ConcurrentFact marks an exported interface type, interface method, named function type,
// or function-typed struct field whose //gosree:concurrent contract passed verification.
type ConcurrentFact struct{ Concurrent bool }

// AFact marks ConcurrentFact as an analysis fact.
func (*ConcurrentFact) AFact() {}

func (f *ConcurrentFact) String() string { return "concurrent" }

func (f *ConcurrentFact) GobEncode() ([]byte, error) {
	if f.Concurrent {
		return []byte{1}, nil
	}
	return []byte{0}, nil
}

func (f *ConcurrentFact) GobDecode(data []byte) error {
	if len(data) != 1 {
		return errors.New("invalid ConcurrentFact payload")
	}
	f.Concurrent = data[0] != 0
	return nil
}

// initConcurrent optimistically enables all locally annotated //gosree:concurrent declarations
// before summaries are computed; verifyConcurrentContracts then checks every implementation and
// assignment and revokes any contract that fails verification.
func (st *state) initConcurrent() {
	st.concurrentIfaces = make(map[*types.TypeName]bool, len(st.ix.ConcurrentIfaces))
	for tn := range st.ix.ConcurrentIfaces {
		st.concurrentIfaces[tn] = true
	}
	st.concurrentMethods = make(map[*types.Func]bool, len(st.ix.ConcurrentMethods))
	for m := range st.ix.ConcurrentMethods {
		st.concurrentMethods[m.Origin()] = true
	}
	st.concurrentFields = make(map[*types.Var]bool, len(st.ix.ConcurrentFuncFields))
	for f := range st.ix.ConcurrentFuncFields {
		st.concurrentFields[f.Origin()] = true
	}
	st.concurrentFuncs = make(map[*types.TypeName]bool, len(st.ix.ConcurrentFuncTypes))
	for tn := range st.ix.ConcurrentFuncTypes {
		st.concurrentFuncs[tn] = true
	}
}

func (st *state) hasLocalConcurrentAnnotations() bool {
	return len(st.ix.ConcurrentIfaces) > 0 ||
		len(st.ix.ConcurrentMethods) > 0 ||
		len(st.ix.ConcurrentFuncFields) > 0 ||
		len(st.ix.ConcurrentFuncTypes) > 0
}

// isConcurrentTypeName reports whether a named interface or function type has a verified
// //gosree:concurrent contract (local or imported).
func (st *state) isConcurrentTypeName(tn *types.TypeName) bool {
	if tn == nil {
		return false
	}
	if tn.Pkg() == st.pass.Pkg {
		return st.concurrentIfaces[tn] || st.concurrentFuncs[tn]
	}
	var f ConcurrentFact
	return st.pass.ImportObjectFact(tn, &f) && f.Concurrent
}

func (st *state) isConcurrentIface(t types.Type) bool {
	n, ok := types.Unalias(t).(*types.Named)
	if !ok {
		return false
	}
	if _, isIface := n.Underlying().(*types.Interface); !isIface {
		return false
	}
	return st.isConcurrentTypeName(n.Origin().Obj())
}

func (st *state) isConcurrentMethodFunc(m *types.Func) bool {
	if m == nil {
		return false
	}
	orig := m.Origin()
	if orig.Pkg() == st.pass.Pkg {
		return st.concurrentMethods[orig]
	}
	var f ConcurrentFact
	return st.pass.ImportObjectFact(orig, &f) && f.Concurrent
}

// isConcurrentMethod reports whether an interface invoke call cc satisfies a verified
// //gosree:concurrent contract, either on the invoked method itself or on the receiver interface.
func (st *state) isConcurrentMethod(cc *ssa.CallCommon) bool {
	if cc == nil || !cc.IsInvoke() {
		return false
	}
	if st.isConcurrentMethodFunc(cc.Method) {
		return true
	}
	return cc.Value != nil && st.isConcurrentIface(cc.Value.Type())
}

func (st *state) isConcurrentField(v *types.Var) bool {
	if v == nil {
		return false
	}
	orig := v.Origin()
	if orig.Pkg() == st.pass.Pkg {
		return st.concurrentFields[orig]
	}
	var f ConcurrentFact
	return st.pass.ImportObjectFact(orig, &f) && f.Concurrent
}

// isConcurrentFuncVal reports whether v is a function value with a verified //gosree:concurrent
// contract: either its type is a verified concurrent named function type, or it was loaded from
// a verified concurrent struct field.
func (st *state) isConcurrentFuncVal(v ssa.Value) bool {
	if v == nil {
		return false
	}
	if n, ok := types.Unalias(v.Type()).(*types.Named); ok {
		if _, isSig := n.Underlying().(*types.Signature); isSig && st.isConcurrentTypeName(n.Origin().Obj()) {
			return true
		}
	}
	seen := map[ssa.Value]bool{}
	cur := v
	for cur != nil && !seen[cur] {
		seen[cur] = true
		switch x := cur.(type) {
		case *ssa.UnOp:
			if x.Op != token.MUL {
				return false
			}
			if fa, ok := x.X.(*ssa.FieldAddr); ok {
				if f := fieldVarOf(fa); f != nil && st.isConcurrentField(f) {
					return true
				}
			}
			return false
		case *ssa.Field:
			if stType, ok := x.X.Type().Underlying().(*types.Struct); ok && x.Field >= 0 && x.Field < stType.NumFields() {
				if st.isConcurrentField(stType.Field(x.Field)) {
					return true
				}
			}
			return false
		case *ssa.ChangeType:
			cur = x.X
		default:
			return false
		}
	}
	return false
}

func fieldVarOf(fa *ssa.FieldAddr) *types.Var {
	if fa == nil || fa.X == nil {
		return nil
	}
	pt := pointee(fa.X.Type())
	if pt == nil {
		return nil
	}
	st, ok := pt.Underlying().(*types.Struct)
	if !ok || fa.Field < 0 || fa.Field >= st.NumFields() {
		return nil
	}
	return st.Field(fa.Field)
}

func (st *state) requiresConcurrentIface(tn *types.TypeName) bool {
	if tn == nil {
		return false
	}
	if tn.Pkg() == st.pass.Pkg {
		return st.ix.ConcurrentIfaces[tn].IsValid()
	}
	var f ConcurrentFact
	return st.pass.ImportObjectFact(tn, &f) && f.Concurrent
}

func (st *state) requiresConcurrentMethod(m *types.Func) bool {
	if m == nil {
		return false
	}
	orig := m.Origin()
	if orig.Pkg() == st.pass.Pkg {
		return st.ix.ConcurrentMethods[orig].IsValid()
	}
	var f ConcurrentFact
	return st.pass.ImportObjectFact(orig, &f) && f.Concurrent
}

func (st *state) requiresConcurrentField(v *types.Var) bool {
	if v == nil {
		return false
	}
	orig := v.Origin()
	if orig.Pkg() == st.pass.Pkg {
		return st.ix.ConcurrentFuncFields[orig].IsValid()
	}
	var f ConcurrentFact
	return st.pass.ImportObjectFact(orig, &f) && f.Concurrent
}

func (st *state) requiresConcurrentFuncType(tn *types.TypeName) bool {
	if tn == nil {
		return false
	}
	if tn.Pkg() == st.pass.Pkg {
		return st.ix.ConcurrentFuncTypes[tn].IsValid()
	}
	var f ConcurrentFact
	return st.pass.ImportObjectFact(tn, &f) && f.Concurrent
}

// verifyConcurrentContracts checks every concrete implementation of a //gosree:concurrent
// interface or interface method and every assignment to a //gosree:concurrent function-typed
// field or named function type. It reports SAFE008 for violations and returns true if any
// local contract was revoked.
func (st *state) verifyConcurrentContracts(fns []*ssa.Function) bool {
	changed := false
	type implCheckKey struct {
		impl *ssa.Function
		meth *types.Func
	}
	checkedImpls := map[implCheckKey]bool{}

	// 1. Collect all local interfaces that have a //gosree:concurrent contract on the interface
	// itself or on any of its methods.
	var localIfaces []*types.TypeName
	scope := st.pass.Pkg.Scope()
	names := scope.Names()
	sort.Strings(names)
	var localConcrete []*types.TypeName
	for _, name := range names {
		tn, ok := scope.Lookup(name).(*types.TypeName)
		if !ok || tn.IsAlias() {
			continue
		}
		if iface, isIface := tn.Type().Underlying().(*types.Interface); isIface {
			hasContract := st.ix.ConcurrentIfaces[tn].IsValid()
			if !hasContract {
				for i := 0; i < iface.NumMethods(); i++ {
					if st.ix.ConcurrentMethods[iface.Method(i).Origin()].IsValid() {
						hasContract = true
						break
					}
				}
			}
			if hasContract {
				localIfaces = append(localIfaces, tn)
			}
		} else {
			localConcrete = append(localConcrete, tn)
		}
	}

	checkImpl := func(concreteT types.Type, ifaceTN *types.TypeName, iface *types.Interface, sitePos token.Pos) {
		wholeIface := st.requiresConcurrentIface(ifaceTN)
		for i := 0; i < iface.NumMethods(); i++ {
			m := iface.Method(i)
			if !wholeIface && !st.requiresConcurrentMethod(m) {
				continue
			}
			implFn := st.ssa.Pkg.Prog.LookupMethod(concreteT, m.Pkg(), m.Name())
			key := implCheckKey{impl: implFn, meth: m.Origin()}
			if checkedImpls[key] {
				continue
			}
			checkedImpls[key] = true
			if !st.checkConcurrentImpl(implFn, m, ifaceTN.Name(), sitePos) {
				if ifaceTN.Pkg() == st.pass.Pkg {
					if st.concurrentMethods[m.Origin()] {
						st.concurrentMethods[m.Origin()] = false
						changed = true
					}
					if st.concurrentIfaces[ifaceTN] {
						st.concurrentIfaces[ifaceTN] = false
						changed = true
					}
				}
			}
		}
	}

	// Check every concrete type in this package against every local concurrent interface.
	for _, concreteTN := range localConcrete {
		valT := concreteTN.Type()
		ptrT := types.NewPointer(valT)
		for _, ifaceTN := range localIfaces {
			iface := ifaceTN.Type().Underlying().(*types.Interface)
			if types.Implements(valT, iface) {
				checkImpl(valT, ifaceTN, iface, token.NoPos)
			} else if types.Implements(ptrT, iface) {
				checkImpl(ptrT, ifaceTN, iface, token.NoPos)
			}
		}
	}

	// 2. Check every MakeInterface conversion in this package targeting a local or imported
	// concurrent interface, and every store/conversion to a concurrent func field or type.
	for _, fn := range fns {
		if len(fn.Blocks) == 0 {
			continue
		}
		forEachInstr(fn, func(ins ssa.Instruction) {
			switch ins := ins.(type) {
			case *ssa.MakeInterface:
				if c, ok := ins.X.(*ssa.Const); ok && c.IsNil() {
					return
				}
				if types.IsInterface(ins.X.Type()) {
					return
				}
				n, ok := types.Unalias(ins.Type()).(*types.Named)
				if !ok {
					return
				}
				ifaceTN := n.Origin().Obj()
				iface, ok := n.Underlying().(*types.Interface)
				if !ok {
					return
				}
				hasContract := st.requiresConcurrentIface(ifaceTN)
				if !hasContract {
					for i := 0; i < iface.NumMethods(); i++ {
						if st.requiresConcurrentMethod(iface.Method(i)) {
							hasContract = true
							break
						}
					}
				}
				if hasContract {
					checkImpl(ins.X.Type(), ifaceTN, iface, ins.Pos())
				}
			case *ssa.Store:
				fa, ok := ins.Addr.(*ssa.FieldAddr)
				if !ok {
					return
				}
				f := fieldVarOf(fa)
				if f == nil || !st.requiresConcurrentField(f) {
					return
				}
				if !st.checkConcurrentFuncAssign(fn, ins.Val, ins.Pos(), "field "+f.Name()) {
					if f.Pkg() == st.pass.Pkg && st.concurrentFields[f.Origin()] {
						st.concurrentFields[f.Origin()] = false
						changed = true
					}
				}
			case *ssa.ChangeType:
				n, ok := types.Unalias(ins.Type()).(*types.Named)
				if !ok {
					return
				}
				tn := n.Origin().Obj()
				if _, isSig := n.Underlying().(*types.Signature); !isSig || !st.requiresConcurrentFuncType(tn) {
					return
				}
				if !st.checkConcurrentFuncAssign(fn, ins.X, ins.Pos(), "type "+tn.Name()) {
					if tn.Pkg() == st.pass.Pkg && st.concurrentFuncs[tn] {
						st.concurrentFuncs[tn] = false
						changed = true
					}
				}
			}
		})
	}
	return changed
}

// checkConcurrentImpl verifies that concrete method implFn satisfies the //gosree:concurrent
// contract on interface method m: it must not perform any unguarded write to its receiver or
// parameters (writes to //gosree:guarded_by memory are already excluded from summaries and
// enforced by SAFE009).
func (st *state) checkConcurrentImpl(implFn *ssa.Function, m *types.Func, ifaceName string, sitePos token.Pos) bool {
	pos := sitePos
	if implFn != nil && implFn.Pkg == st.ssa.Pkg && implFn.Pos().IsValid() {
		pos = implFn.Pos()
	}
	if implFn == nil {
		st.report(pos, HandlerWrite, fmt.Sprintf(
			"cannot verify //gosree:concurrent contract on %s.%s: implementation method not found",
			ifaceName, m.Name()))
		return false
	}
	sum := st.summary(implFn)
	if sum.pessimistic {
		st.report(pos, HandlerWrite, fmt.Sprintf(
			"concrete method %s violates //gosree:concurrent contract on %s.%s: summary unavailable",
			calleeName(implFn), ifaceName, m.Name()))
		return false
	}
	for i := range implFn.Params {
		if sum.writes(i) {
			paramDesc := "parameter " + implFn.Params[i].Name()
			if i == 0 && implFn.Signature.Recv() != nil {
				paramDesc = "receiver " + implFn.Params[i].Name()
			}
			st.report(pos, HandlerWrite, fmt.Sprintf(
				"concrete method %s violates //gosree:concurrent contract on %s.%s: it may perform an unguarded write to %s (guard mutable state with //gosree:guarded_by)",
				calleeName(implFn), ifaceName, m.Name(), paramDesc))
			return false
		}
	}
	return true
}

// checkConcurrentFuncAssign verifies that function value val assigned to a //gosree:concurrent
// field or named function type performs no unguarded writes to its parameters or captures.
func (st *state) checkConcurrentFuncAssign(fn *ssa.Function, val ssa.Value, pos token.Pos, targetDesc string) bool {
	if val == nil {
		return true
	}
	if c, ok := val.(*ssa.Const); ok && c.IsNil() {
		return true
	}
	if st.isConcurrentFuncVal(val) {
		return true
	}
	targets, all := st.calledFunctions(fn, val)
	if !all || len(targets) == 0 {
		// Fall back to direct callTargets if calledFunctions could not resolve.
		ct, rest := callTargets(val)
		if len(rest) == 0 && len(ct) > 0 {
			for _, t := range ct {
				targets = append(targets, calledFunc{fn: t.fn, mc: t.mc})
			}
			all = true
		}
	}
	if !all || len(targets) == 0 {
		st.report(pos, HandlerWrite, fmt.Sprintf(
			"cannot verify //gosree:concurrent contract for value assigned to %s: target function is not statically known",
			targetDesc))
		return false
	}
	for _, t := range targets {
		sum := st.summary(t.fn)
		if sum.pessimistic {
			st.report(pos, HandlerWrite, fmt.Sprintf(
				"function %s assigned to //gosree:concurrent %s cannot be verified: summary unavailable",
				calleeName(t.fn), targetDesc))
			return false
		}
		for i := range t.fn.Params {
			if sum.writes(i) {
				st.report(pos, HandlerWrite, fmt.Sprintf(
					"function %s assigned to //gosree:concurrent %s may perform an unguarded write to parameter %s",
					calleeName(t.fn), targetDesc, t.fn.Params[i].Name()))
				return false
			}
		}
		if t.mc != nil {
			for j := range t.mc.Bindings {
				if sum.writesFree(j) {
					st.report(pos, HandlerWrite, fmt.Sprintf(
						"closure assigned to //gosree:concurrent %s may perform an unguarded write to captured variable",
						targetDesc))
					return false
				}
			}
		}
	}
	return true
}
