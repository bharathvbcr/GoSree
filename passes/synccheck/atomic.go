package synccheck

import (
	"fmt"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/ssa"
)

// AtomicFact marks an exported package variable or struct field that is accessed via sync/atomic.
type AtomicFact struct{}

// AFact marks AtomicFact as a go/analysis fact.
func (*AtomicFact) AFact() {}

// String formats AtomicFact for analysistest and debugging.
func (*AtomicFact) String() string { return "atomic" }

const atomicPkgPath = "sync/atomic"

// checkAtomics collects all package variables and struct fields targeted by sync/atomic calls,
// exports cross-package facts for exported targets, and reports any non-init plain read or write.
func (st *state) checkAtomics(funcs []*ssa.Function) {
	localAtomic := map[*types.Var]bool{}

	// Pass 1: find all variables and struct fields targeted by sync/atomic operations.
	for _, fn := range funcs {
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				ci, ok := ins.(ssa.CallInstruction)
				if !ok {
					continue
				}
				cc := ci.Common()
				if !isAtomicFuncCall(cc) || len(cc.Args) == 0 {
					continue
				}
				if v := atomicTargetVar(cc.Args[0]); v != nil {
					v = v.Origin()
					localAtomic[v] = true
				}
			}
		}
	}

	// Export cross-package facts for exported variables and struct fields belonging to this package.
	for v := range localAtomic {
		if v.Pkg() == st.pass.Pkg && v.Exported() {
			st.pass.ExportObjectFact(v, &AtomicFact{})
		}
	}

	importedCache := map[*types.Var]bool{}
	isAtomic := func(v *types.Var) bool {
		if v == nil {
			return false
		}
		v = v.Origin()
		if localAtomic[v] {
			return true
		}
		if res, cached := importedCache[v]; cached {
			return res
		}
		res := false
		if v.Pkg() != nil && v.Pkg() != st.pass.Pkg {
			var f AtomicFact
			if st.pass.ImportObjectFact(v, &f) {
				res = true
			}
		}
		importedCache[v] = res
		return res
	}

	// Pass 2: report any non-init plain read or plain write to an atomically accessed variable/field.
	for _, fn := range funcs {
		if isInitFunc(fn) {
			continue
		}
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				switch ins := ins.(type) {
				case *ssa.Store:
					if isComplitFieldInit(ins) {
						continue
					}
					v := atomicTargetVar(ins.Addr)
					if isAtomic(v) {
						pos := instrPos(ins, ins.Addr)
						st.report(pos, token.NoPos, MixedAtomic,
							fmt.Sprintf("plain write to %s which is also accessed via sync/atomic; use sync/atomic consistently",
								formatVarName(v)))
					}
				case *ssa.UnOp:
					if ins.Op != token.MUL {
						continue
					}
					v := atomicTargetVar(ins.X)
					if isAtomic(v) {
						pos := instrPos(ins, ins.X)
						st.report(pos, token.NoPos, MixedAtomic,
							fmt.Sprintf("plain read of %s which is also accessed via sync/atomic; use sync/atomic consistently",
								formatVarName(v)))
					}
				case *ssa.Field:
					s, ok := ins.X.Type().Underlying().(*types.Struct)
					if !ok || ins.Field < 0 || ins.Field >= s.NumFields() {
						continue
					}
					v := s.Field(ins.Field).Origin()
					if isAtomic(v) {
						pos := instrPos(ins, ins.X)
						st.report(pos, token.NoPos, MixedAtomic,
							fmt.Sprintf("plain read of %s which is also accessed via sync/atomic; use sync/atomic consistently",
								formatVarName(v)))
					}
				}
			}
		}
	}
}

func isAtomicFuncCall(cc *ssa.CallCommon) bool {
	if cc == nil || cc.IsInvoke() {
		return false
	}
	callee := cc.StaticCallee()
	if callee == nil {
		return false
	}
	obj, ok := callee.Object().(*types.Func)
	if !ok || obj.Pkg() == nil || obj.Pkg().Path() != atomicPkgPath {
		return false
	}
	// Package-level sync/atomic functions (AddInt64, LoadInt64, StorePointer, etc.) take the target
	// address as their first argument.
	return obj.Signature().Recv() == nil
}

// atomicTargetVar resolves an address SSA value to the package variable or struct field it addresses.
func atomicTargetVar(v ssa.Value) *types.Var {
	seen := map[ssa.Value]bool{}
	for v != nil && !seen[v] {
		seen[v] = true
		switch x := v.(type) {
		case *ssa.Global:
			if gv, ok := x.Object().(*types.Var); ok {
				return gv
			}
			return nil
		case *ssa.FieldAddr:
			s, ok := derefStruct(x.X.Type())
			if !ok || x.Field < 0 || x.Field >= s.NumFields() {
				return nil
			}
			return s.Field(x.Field)
		case *ssa.ChangeType:
			v = x.X
		case *ssa.Convert:
			v = x.X
		case *ssa.UnOp:
			if x.Op == token.MUL {
				if sv := singleStoreValue(x); sv != nil {
					v = sv
					continue
				}
			}
			return nil
		default:
			return nil
		}
	}
	return nil
}

func derefStruct(t types.Type) (*types.Struct, bool) {
	if p, ok := t.Underlying().(*types.Pointer); ok {
		t = p.Elem()
	}
	s, ok := t.Underlying().(*types.Struct)
	return s, ok
}

// isInitFunc reports whether fn is the synthetic package init or a user-defined func init().
// Closures created inside init are NOT exempted because they may be spawned as goroutines.
func isInitFunc(fn *ssa.Function) bool {
	if fn == nil || fn.Parent() != nil {
		return false
	}
	if fn.Name() == "init" || strings.HasPrefix(fn.Name(), "init#") {
		return true
	}
	if obj, ok := fn.Object().(*types.Func); ok && obj.Name() == "init" {
		return true
	}
	return false
}

// isComplitFieldInit reports whether s is a struct composite literal field initialization
// (e.g., &Stats{hits: 1}), which executes before the newly allocated struct is shared.
func isComplitFieldInit(s *ssa.Store) bool {
	fa, ok := s.Addr.(*ssa.FieldAddr)
	if !ok {
		return false
	}
	alloc, ok := fa.X.(*ssa.Alloc)
	return ok && alloc.Comment == "complit"
}

func formatVarName(v *types.Var) string {
	if v == nil {
		return "variable"
	}
	if v.IsField() {
		return "field " + v.Name()
	}
	return "package variable " + v.Name()
}

func instrPos(ins ssa.Instruction, fallback ssa.Value) token.Pos {
	if ins.Pos().IsValid() {
		return ins.Pos()
	}
	if fallback != nil && fallback.Pos().IsValid() {
		return fallback.Pos()
	}
	return token.NoPos
}
