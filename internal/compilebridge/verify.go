package compilebridge

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
)

// VerifyContracts implements Stage 3: verifies that every function body
// respects each recognized capability alias contract BEFORE escape or ssa
// passes may consume the parameter's capability flags.
//
// Fail-closed invariant:
//   - Only recognized parameters (`p.Kind != CapNone`) are eligible for
//     `p.Verified = true`.
//   - If ANY violation is detected for parameter `p`, a CompileError is
//     recorded and `p.Verified` remains `false`.
//   - Unverified or third-party aliases (`p.Kind == CapNone`) produce no
//     errors and never set `p.Verified = true`.
func VerifyContracts(fset *token.FileSet, irPkg *IRPackage, info *types.Info) []CompileError {
	return VerifyContractsWithExports(fset, irPkg, info, nil)
}

// VerifyContractsWithExports runs Stage 3 contract verification using both
// intra-package IR and verified capability summaries imported via export data.
func VerifyContractsWithExports(fset *token.FileSet, irPkg *IRPackage, info *types.Info, imports *ExportIndex) []CompileError {
	var allErrs []CompileError

	for _, fn := range irPkg.Funcs {
		if fn.Decl == nil || fn.Decl.Body == nil {
			// Bodyless / external declarations cannot be verified locally;
			// leave Verified = false (fail-closed).
			continue
		}
		fnErrs := verifyFunc(fset, irPkg, fn, info, imports)
		allErrs = append(allErrs, fnErrs...)
	}

	return allErrs
}

func verifyFunc(fset *token.FileSet, irPkg *IRPackage, fn *IRFunc, info *types.Info, imports *ExportIndex) []CompileError {
	// Map local variables derived from a capability parameter back to that param
	// (e.g. `q := p`, `q := &p.X`, `r = p`) so indirect writes or escapes are caught.
	derived := make(map[*types.Var]*IRParam)
	for _, p := range fn.Params {
		if p.Kind != CapNone && p.Var != nil {
			derived[p.Var] = p
		}
	}

	if len(derived) == 0 {
		return nil
	}

	violated := make(map[*IRParam]bool)
	var errs []CompileError
	report := func(pos token.Pos, p *IRParam, msg string) {
		violated[p] = true
		errs = append(errs, CompileError{
			Pos:     fset.Position(pos),
			Func:    fn.Name,
			Param:   p.Name,
			Cap:     p.Kind,
			Message: msg,
		})
	}

	// rootParam returns the capability IRParam that expr derives from (if any).
	var rootParam func(expr ast.Expr) *IRParam
	rootParam = func(expr ast.Expr) *IRParam {
		if expr == nil {
			return nil
		}
		expr = unparenExpr(expr)
		switch e := expr.(type) {
		case *ast.Ident:
			if v, ok := info.Uses[e].(*types.Var); ok && v != nil {
				return derived[v]
			}
		case *ast.SelectorExpr:
			return rootParam(e.X)
		case *ast.IndexExpr:
			return rootParam(e.X)
		case *ast.SliceExpr:
			return rootParam(e.X)
		case *ast.StarExpr:
			return rootParam(e.X)
		case *ast.UnaryExpr:
			if e.Op == token.AND {
				return rootParam(e.X)
			}
		case *ast.CallExpr:
			// Unwrap identity cap helpers (cap.Move(p), cap.Borrow(p), etc.)
			// or type conversions (*T)(p).
			if len(e.Args) == 1 {
				if tv, ok := info.Types[e.Fun]; ok && tv.IsType() {
					return rootParam(e.Args[0])
				}
				if sel, ok := unparenExpr(e.Fun).(*ast.SelectorExpr); ok {
					if obj, ok := info.Uses[sel.Sel]; ok && obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == DefaultCapPkgPath {
						return rootParam(e.Args[0])
					}
				}
			}
		}
		return nil
	}

	// Track local variable bindings that alias a capability parameter in a
	// pre-pass so order-independent assignments inside blocks are captured.
	ast.Inspect(fn.Decl.Body, func(n ast.Node) bool {
		switch stmt := n.(type) {
		case *ast.AssignStmt:
			for i := 0; i < len(stmt.Lhs) && i < len(stmt.Rhs); i++ {
				if p := rootParam(stmt.Rhs[i]); p != nil {
					if id, ok := unparenExpr(stmt.Lhs[i]).(*ast.Ident); ok {
						if v, ok := info.Defs[id].(*types.Var); ok && v != nil {
							derived[v] = p
						} else if v, ok := info.Uses[id].(*types.Var); ok && v != nil && !isPackageGlobal(v) {
							derived[v] = p
						}
					}
				}
			}
		case *ast.ValueSpec:
			for i := 0; i < len(stmt.Names) && i < len(stmt.Values); i++ {
				if p := rootParam(stmt.Values[i]); p != nil {
					if v, ok := info.Defs[stmt.Names[i]].(*types.Var); ok && v != nil {
						derived[v] = p
					}
				}
			}
		}
		return true
	})

	// Check every statement/expression in the function body for contract violations.
	ast.Inspect(fn.Decl.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.AssignStmt:
			// 1. Check writes through read-only parameters (`Ref`, `Imm`).
			for _, lhs := range node.Lhs {
				if isIndirectWrite(lhs) {
					if p := rootParam(lhs); p != nil && p.Flags.Has(FlagReadOnly) {
						report(lhs.Pos(), p, fmt.Sprintf("cannot mutate read-only %s parameter", p.Kind))
					}
				}
				// 2. Check storing a non-escaping parameter (`Ref`, `Mut`) into a
				// package global or through a pointer/field/index/map.
				if id, ok := unparenExpr(lhs).(*ast.Ident); ok {
					if v, ok := info.Uses[id].(*types.Var); ok && isPackageGlobal(v) {
						for _, rhs := range node.Rhs {
							if p := rootParam(rhs); p != nil && p.Flags.Has(FlagNoEscape) {
								report(rhs.Pos(), p, fmt.Sprintf("non-escaping %s parameter escapes to package global %s", p.Kind, v.Name()))
							}
						}
					}
				} else if isIndirectWrite(lhs) {
					for _, rhs := range node.Rhs {
						if p := rootParam(rhs); p != nil && p.Flags.Has(FlagNoEscape) {
							// Storing a pointer derived from p into memory escapes p.
							if isPointerTyped(rhs, info) {
								report(rhs.Pos(), p, fmt.Sprintf("non-escaping %s parameter escapes via heap/memory store", p.Kind))
							}
						}
					}
				}
			}

		case *ast.IncDecStmt:
			if isIndirectWrite(node.X) {
				if p := rootParam(node.X); p != nil && p.Flags.Has(FlagReadOnly) {
					report(node.Pos(), p, fmt.Sprintf("cannot mutate read-only %s parameter with %s", p.Kind, node.Tok))
				}
			}

		case *ast.ReturnStmt:
			for _, res := range node.Results {
				if p := rootParam(res); p != nil && p.Flags.Has(FlagNoEscape) && isPointerTyped(res, info) {
					report(res.Pos(), p, fmt.Sprintf("non-escaping %s parameter cannot be returned", p.Kind))
				}
			}

		case *ast.SendStmt:
			if p := rootParam(node.Value); p != nil && p.Flags.Has(FlagNoEscape) && isPointerTyped(node.Value, info) {
				report(node.Value.Pos(), p, fmt.Sprintf("non-escaping %s parameter cannot be sent on channel", p.Kind))
			}

		case *ast.GoStmt:
			// Check arguments passed directly to `go f(p)` or captured by `go func() { ... p ... }()`.
			for _, arg := range node.Call.Args {
				if p := rootParam(arg); p != nil && p.Flags.Has(FlagNoEscape) {
					report(arg.Pos(), p, fmt.Sprintf("non-escaping %s parameter cannot cross goroutine boundary", p.Kind))
				}
			}
			if lit, ok := unparenExpr(node.Call.Fun).(*ast.FuncLit); ok {
				ast.Inspect(lit.Body, func(inner ast.Node) bool {
					if id, ok := inner.(*ast.Ident); ok {
						if v, ok := info.Uses[id].(*types.Var); ok {
							if p, ok := derived[v]; ok && p.Flags.Has(FlagNoEscape) {
								report(id.Pos(), p, fmt.Sprintf("non-escaping %s parameter cannot be captured by goroutine closure", p.Kind))
							}
						}
					}
					return true
				})
			}

		case *ast.CallExpr:
			// Skip identity cap helpers and type conversions.
			if tv, ok := info.Types[node.Fun]; ok && tv.IsType() {
				break
			}
			if sel, ok := unparenExpr(node.Fun).(*ast.SelectorExpr); ok {
				if obj, ok := info.Uses[sel.Sel]; ok && obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == DefaultCapPkgPath {
					break
				}
			}
			calleeObj, calleeName := resolveCallTarget(node.Fun, info)
			calleeIR := irPkg.FuncByObj[calleeObj]
			for i, arg := range node.Args {
				p := rootParam(arg)
				if p == nil || !isPointerTyped(arg, info) {
					continue
				}
				var calleeFlags CapFlags
				if calleeIR != nil && i < len(calleeIR.Params) {
					calleeFlags = calleeIR.Params[i].Flags
				} else if summary, ok := imports.LookupFuncParam(calleeObj, i); ok && summary.Verified {
					calleeFlags = summary.Flags
				}
				if p.Flags.Has(FlagReadOnly) {
					// Passing a read-only pointer to a callee is only sound if the
					// callee's corresponding parameter is also a recognized read-only capability.
					if !calleeFlags.Has(FlagReadOnly) {
						report(arg.Pos(), p, fmt.Sprintf("cannot pass read-only %s parameter to non-read-only callee %s", p.Kind, calleeName))
					}
				}
				if p.Flags.Has(FlagNoEscape) {
					// Passing a non-escaping pointer to a callee is only sound if
					// the callee's corresponding parameter is also non-escaping.
					if !calleeFlags.Has(FlagNoEscape) {
						report(arg.Pos(), p, fmt.Sprintf("non-escaping %s parameter passed to potentially escaping callee %s", p.Kind, calleeName))
					}
				}
			}
		}
		return true
	})

	// Mark only recognized, violation-free parameters as Verified.
	for _, p := range fn.Params {
		if p.Kind != CapNone && !violated[p] {
			p.Verified = true
		}
	}

	return errs
}

func isIndirectWrite(expr ast.Expr) bool {
	expr = unparenExpr(expr)
	switch expr.(type) {
	case *ast.StarExpr, *ast.SelectorExpr, *ast.IndexExpr:
		return true
	default:
		return false
	}
}

func isPackageGlobal(v *types.Var) bool {
	if v == nil || v.Pkg() == nil {
		return false
	}
	return v.Parent() == v.Pkg().Scope()
}

func isPointerTyped(expr ast.Expr, info *types.Info) bool {
	if tv, ok := info.Types[expr]; ok && tv.Type != nil {
		_, isPtr := types.Unalias(tv.Type).(*types.Pointer)
		return isPtr
	}
	return false
}
