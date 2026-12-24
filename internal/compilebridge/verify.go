package compilebridge

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
)

// VerifyContracts implements Stage 3: verifies that every function body
// respects each recognized capability alias or compiler-verified directive
// contract BEFORE escape, ssa, prove, or -race passes may consume the flags.
//
// Fail-closed invariant:
//   - Only parameters with recognized capability or directive flags (`p.Flags != 0`)
//     in pure-Go function bodies are eligible for `p.Verified = true`.
//   - If ANY violation is detected for parameter `p`, a CompileError is
//     recorded and `p.Verified` remains `false`.
//   - Legacy bodyless `//go:noescape` assembly stubs are preserved without error
//     (and never set `Verified = true` or `FlagReadOnly`).
//   - Unverified or third-party aliases (`p.Flags == 0`) produce no errors and
//     never set `p.Verified = true`.
func VerifyContracts(fset *token.FileSet, irPkg *IRPackage, info *types.Info) []CompileError {
	return VerifyContractsWithExports(fset, irPkg, info, nil)
}

// VerifyContractsWithExports runs Stage 3 contract verification using both
// intra-package IR and verified capability summaries imported via export data.
func VerifyContractsWithExports(fset *token.FileSet, irPkg *IRPackage, info *types.Info, imports *ExportIndex) []CompileError {
	return verifyContractsWithAllExports(fset, irPkg, info, imports, nil)
}

func verifyContractsWithAllExports(fset *token.FileSet, irPkg *IRPackage, info *types.Info, imports *ExportIndex, dirExports *ExportTable) []CompileError {
	var allErrs []CompileError

	for _, fn := range irPkg.Funcs {
		// Emit any directive syntax/target errors collected during noder lowering.
		if len(fn.Directives.DirectiveErrors) > 0 {
			allErrs = append(allErrs, fn.Directives.DirectiveErrors...)
		}
		if fn.Decl == nil || fn.Decl.Body == nil {
			// Bodyless / external declarations cannot be verified locally;
			// leave Verified = false (fail-closed). Legacy //go:noescape stubs
			// are preserved without emitting verification errors.
			continue
		}
		fnErrs := verifyFunc(fset, irPkg, fn, info, imports, dirExports)
		allErrs = append(allErrs, fnErrs...)
	}

	return allErrs
}

func paramContractLabel(p *IRParam, flag CapFlags) (capKind CapKind, directive string, label string) {
	if p.Kind != CapNone {
		return p.Kind, "", p.Kind.String()
	}
	if p.Source == SourceABI {
		if flag == FlagReadOnly {
			return CapNone, "internal/abi.ReadOnly", "internal/abi.ReadOnly"
		}
		return CapNone, "internal/abi.NoEscape", "internal/abi.NoEscape"
	}
	if flag == FlagReadOnly {
		return CapNone, "//go:readonly", "//go:readonly"
	}
	return CapNone, "//go:noescape", "//go:noescape"
}

func verifyFunc(fset *token.FileSet, irPkg *IRPackage, fn *IRFunc, info *types.Info, imports *ExportIndex, dirExports *ExportTable) []CompileError {
	// Map local variables derived from an annotated parameter back to that param
	// (e.g. `q := p`, `q := &p.X`, `sub := s[1:]`, `r = q`) so indirect writes
	// or escapes are caught across arbitrary local alias chains.
	derived := make(map[*types.Var]*IRParam)
	allParams := make([]*IRParam, 0, len(fn.Params)+1)
	if fn.Recv != nil {
		allParams = append(allParams, fn.Recv)
	}
	allParams = append(allParams, fn.Params...)

	for _, p := range allParams {
		if p.Flags != 0 && p.Var != nil {
			derived[p.Var] = p
		}
	}

	if len(derived) == 0 {
		return nil
	}

	violated := make(map[*IRParam]bool)
	var errs []CompileError
	report := func(pos token.Pos, p *IRParam, flag CapFlags, msg string) {
		violated[p] = true
		capK, dir, _ := paramContractLabel(p, flag)
		errs = append(errs, CompileError{
			Pos:       fset.Position(pos),
			Func:      fn.Name,
			Param:     p.Name,
			Cap:       capK,
			Directive: dir,
			Message:   msg,
		})
	}

	// rootParam returns the annotated IRParam that expr derives from (if any).
	var rootParam func(expr ast.Expr) *IRParam
	rootParam = func(expr ast.Expr) *IRParam {
		if expr == nil {
			return nil
		}
		expr = ast.Unparen(expr)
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
		case *ast.TypeAssertExpr:
			return rootParam(e.X)
		case *ast.UnaryExpr:
			if e.Op == token.AND {
				return rootParam(e.X)
			}
		case *ast.CallExpr:
			// Unwrap identity cap helpers (cap.Move(p), cap.Borrow(p), etc.),
			// type conversions (*T)(p), or append(s, ...).
			if len(e.Args) == 1 {
				if tv, ok := info.Types[e.Fun]; ok && tv.IsType() {
					return rootParam(e.Args[0])
				}
				if sel, ok := ast.Unparen(e.Fun).(*ast.SelectorExpr); ok {
					if obj, ok := info.Uses[sel.Sel]; ok && obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == DefaultCapPkgPath {
						return rootParam(e.Args[0])
					}
				}
			}
			if id, ok := ast.Unparen(e.Fun).(*ast.Ident); ok {
				if b, ok := info.Uses[id].(*types.Builtin); ok && b.Name() == "append" && len(e.Args) >= 1 {
					return rootParam(e.Args[0])
				}
			}
		}
		return nil
	}

	// Bounded fixpoint over local variable bindings and range loops so multi-hop
	// transitive aliases (`a := p; b := &a.X; c := b`) are always captured.
	for iter := 0; iter < 8; iter++ {
		changed := false
		ast.Inspect(fn.Decl.Body, func(n ast.Node) bool {
			switch stmt := n.(type) {
			case *ast.AssignStmt:
				for i := 0; i < len(stmt.Lhs) && i < len(stmt.Rhs); i++ {
					if p := rootParam(stmt.Rhs[i]); p != nil {
						if id, ok := ast.Unparen(stmt.Lhs[i]).(*ast.Ident); ok {
							if v, ok := info.Defs[id].(*types.Var); ok && v != nil {
								if derived[v] == nil {
									derived[v] = p
									changed = true
								}
							} else if v, ok := info.Uses[id].(*types.Var); ok && v != nil && !isPackageGlobal(v) {
								if derived[v] == nil {
									derived[v] = p
									changed = true
								}
							}
						}
					}
				}
			case *ast.ValueSpec:
				for i := 0; i < len(stmt.Names) && i < len(stmt.Values); i++ {
					if p := rootParam(stmt.Values[i]); p != nil {
						if v, ok := info.Defs[stmt.Names[i]].(*types.Var); ok && v != nil {
							if derived[v] == nil {
								derived[v] = p
								changed = true
							}
						}
					}
				}
			case *ast.RangeStmt:
				if p := rootParam(stmt.X); p != nil && stmt.Value != nil {
					if id, ok := ast.Unparen(stmt.Value).(*ast.Ident); ok {
						if v, ok := info.Defs[id].(*types.Var); ok && v != nil && isPointerBearingType(v.Type()) {
							if derived[v] == nil {
								derived[v] = p
								changed = true
							}
						}
					}
				}
			}
			return true
		})
		if !changed {
			break
		}
	}

	// Helper: check if a FuncLit captures any FlagNoEscape parameter.
	checkClosureCapture := func(lit *ast.FuncLit, reason string) {
		if lit == nil || lit.Body == nil {
			return
		}
		ast.Inspect(lit.Body, func(inner ast.Node) bool {
			if id, ok := inner.(*ast.Ident); ok {
				if v, ok := info.Uses[id].(*types.Var); ok {
					if p, ok := derived[v]; ok && p.Flags.Has(FlagNoEscape) {
						_, _, lbl := paramContractLabel(p, FlagNoEscape)
						report(id.Pos(), p, FlagNoEscape, fmt.Sprintf("non-escaping %s parameter %s", lbl, reason))
					}
				}
			}
			return true
		})
	}

	// Check every statement/expression in the function body for contract violations.
	ast.Inspect(fn.Decl.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.AssignStmt:
			// 1. Check writes through read-only parameters (`Ref`, `Imm`, `//go:readonly`, `internal/abi.ReadOnly`).
			for _, lhs := range node.Lhs {
				if isIndirectWrite(lhs) {
					if p := rootParam(lhs); p != nil && p.Flags.Has(FlagReadOnly) {
						_, _, lbl := paramContractLabel(p, FlagReadOnly)
						report(lhs.Pos(), p, FlagReadOnly, fmt.Sprintf("cannot mutate read-only %s parameter", lbl))
					}
				}
				// 2. Check storing a non-escaping parameter into a package global
				// or through a pointer/field/index/map.
				if id, ok := ast.Unparen(lhs).(*ast.Ident); ok {
					if v, ok := info.Uses[id].(*types.Var); ok && isPackageGlobal(v) {
						for _, rhs := range node.Rhs {
							if lit, ok := ast.Unparen(rhs).(*ast.FuncLit); ok {
								checkClosureCapture(lit, fmt.Sprintf("escapes via closure stored in global %s", v.Name()))
							}
							if p := rootParam(rhs); p != nil && p.Flags.Has(FlagNoEscape) && isPointerBearingExpr(rhs, info) {
								_, _, lbl := paramContractLabel(p, FlagNoEscape)
								report(rhs.Pos(), p, FlagNoEscape, fmt.Sprintf("non-escaping %s parameter escapes to package global %s", lbl, v.Name()))
							}
						}
					}
				} else if isIndirectWrite(lhs) {
					for _, rhs := range node.Rhs {
						if lit, ok := ast.Unparen(rhs).(*ast.FuncLit); ok {
							checkClosureCapture(lit, "escapes via closure stored in heap/memory")
						}
						if p := rootParam(rhs); p != nil && p.Flags.Has(FlagNoEscape) {
							if isPointerBearingExpr(rhs, info) {
								_, _, lbl := paramContractLabel(p, FlagNoEscape)
								report(rhs.Pos(), p, FlagNoEscape, fmt.Sprintf("non-escaping %s parameter escapes via heap/memory store", lbl))
							}
						}
					}
				}
			}

		case *ast.IncDecStmt:
			if isIndirectWrite(node.X) {
				if p := rootParam(node.X); p != nil && p.Flags.Has(FlagReadOnly) {
					_, _, lbl := paramContractLabel(p, FlagReadOnly)
					report(node.Pos(), p, FlagReadOnly, fmt.Sprintf("cannot mutate read-only %s parameter with %s", lbl, node.Tok))
				}
			}

		case *ast.ReturnStmt:
			for _, res := range node.Results {
				if lit, ok := ast.Unparen(res).(*ast.FuncLit); ok {
					checkClosureCapture(lit, "cannot escape via returned closure")
				}
				if p := rootParam(res); p != nil && p.Flags.Has(FlagNoEscape) && isPointerBearingExpr(res, info) {
					_, _, lbl := paramContractLabel(p, FlagNoEscape)
					report(res.Pos(), p, FlagNoEscape, fmt.Sprintf("non-escaping %s parameter cannot be returned", lbl))
				}
			}

		case *ast.SendStmt:
			if lit, ok := ast.Unparen(node.Value).(*ast.FuncLit); ok {
				checkClosureCapture(lit, "cannot escape via closure sent on channel")
			}
			if p := rootParam(node.Value); p != nil && p.Flags.Has(FlagNoEscape) && isPointerBearingExpr(node.Value, info) {
				_, _, lbl := paramContractLabel(p, FlagNoEscape)
				report(node.Value.Pos(), p, FlagNoEscape, fmt.Sprintf("non-escaping %s parameter cannot be sent on channel", lbl))
			}

		case *ast.GoStmt:
			// Check arguments passed directly to `go f(p)` or captured by `go func() { ... p ... }()`.
			for _, arg := range node.Call.Args {
				if p := rootParam(arg); p != nil && p.Flags.Has(FlagNoEscape) && isPointerBearingExpr(arg, info) {
					_, _, lbl := paramContractLabel(p, FlagNoEscape)
					report(arg.Pos(), p, FlagNoEscape, fmt.Sprintf("non-escaping %s parameter cannot cross goroutine boundary", lbl))
				}
			}
			if lit, ok := ast.Unparen(node.Call.Fun).(*ast.FuncLit); ok {
				checkClosureCapture(lit, "cannot be captured by goroutine closure")
			}

		case *ast.CallExpr:
			// Skip type conversions (`*T(x)`, `[]byte(s)`, etc.).
			if tv, ok := info.Types[node.Fun]; ok && tv.IsType() {
				break
			}
			// Skip identity cap helpers (`cap.Borrow(p)`, etc.).
			if sel, ok := ast.Unparen(node.Fun).(*ast.SelectorExpr); ok {
				if obj, ok := info.Uses[sel.Sel]; ok && obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == DefaultCapPkgPath {
					break
				}
			}
			// Handle Go builtins precisely:
			//   - len, cap: pure reads, never mutate or escape.
			//   - copy(dst, src): mutates dst; does not mutate or escape src.
			//   - clear(x), delete(m, k): mutates x/m; does not escape.
			//   - append(s, elems...): may mutate s's backing array; elems may escape into s.
			if id, ok := ast.Unparen(node.Fun).(*ast.Ident); ok {
				if b, ok := info.Uses[id].(*types.Builtin); ok {
					switch b.Name() {
					case "len", "cap", "min", "max", "complex", "real", "imag":
						return true
					case "copy":
						if len(node.Args) >= 1 {
							if p := rootParam(node.Args[0]); p != nil && p.Flags.Has(FlagReadOnly) {
								_, _, lbl := paramContractLabel(p, FlagReadOnly)
								report(node.Args[0].Pos(), p, FlagReadOnly, fmt.Sprintf("cannot mutate read-only %s parameter via copy", lbl))
							}
						}
						return true
					case "clear", "delete":
						if len(node.Args) >= 1 {
							if p := rootParam(node.Args[0]); p != nil && p.Flags.Has(FlagReadOnly) {
								_, _, lbl := paramContractLabel(p, FlagReadOnly)
								report(node.Args[0].Pos(), p, FlagReadOnly, fmt.Sprintf("cannot mutate read-only %s parameter via %s", lbl, b.Name()))
							}
						}
						return true
					case "append":
						if len(node.Args) >= 1 {
							if p := rootParam(node.Args[0]); p != nil && p.Flags.Has(FlagReadOnly) {
								_, _, lbl := paramContractLabel(p, FlagReadOnly)
								report(node.Args[0].Pos(), p, FlagReadOnly, fmt.Sprintf("cannot mutate read-only %s parameter via append", lbl))
							}
						}
						for _, elem := range node.Args[1:] {
							if p := rootParam(elem); p != nil && p.Flags.Has(FlagNoEscape) && isPointerBearingExpr(elem, info) {
								_, _, lbl := paramContractLabel(p, FlagNoEscape)
								report(elem.Pos(), p, FlagNoEscape, fmt.Sprintf("non-escaping %s parameter escapes via append", lbl))
							}
						}
						return true
					case "panic":
						for _, arg := range node.Args {
							if p := rootParam(arg); p != nil && p.Flags.Has(FlagNoEscape) && isPointerBearingExpr(arg, info) {
								_, _, lbl := paramContractLabel(p, FlagNoEscape)
								report(arg.Pos(), p, FlagNoEscape, fmt.Sprintf("non-escaping %s parameter escapes via panic", lbl))
							}
						}
						return true
					case "close":
						return true
					}
				}
			}

			calleeObj, calleeName := resolveCallTarget(node.Fun, info)
			isOpaque := isOpaqueCall(node.Fun, calleeObj, info)
			calleeIR := irPkg.FuncByObj[calleeObj]
			var exportedSum ExportedFuncSummary
			hasExported := false
			if calleeIR == nil && dirExports != nil && calleeObj != nil {
				exportedSum, hasExported = dirExports.LookupFunc(calleeObj)
			}

			// If this is a method call `recv.Method(...)`, also check the receiver!
			if sel, ok := ast.Unparen(node.Fun).(*ast.SelectorExpr); ok {
				if selection, ok := info.Selections[sel]; ok && selection.Kind() == types.MethodVal {
					if p := rootParam(sel.X); p != nil && isPointerBearingExpr(sel.X, info) {
						recvRO, recvNE := calleeRecvGuarantees(calleeIR, exportedSum, hasExported, isOpaque)
						if p.Flags.Has(FlagReadOnly) && !recvRO {
							_, _, lbl := paramContractLabel(p, FlagReadOnly)
							if isOpaque {
								report(sel.Pos(), p, FlagReadOnly, fmt.Sprintf("cannot pass read-only %s parameter to opaque interface/dynamic call %s", lbl, calleeName))
							} else {
								report(sel.Pos(), p, FlagReadOnly, fmt.Sprintf("cannot pass read-only %s parameter to non-read-only callee %s", lbl, calleeName))
							}
						}
						if p.Flags.Has(FlagNoEscape) && !recvNE {
							_, _, lbl := paramContractLabel(p, FlagNoEscape)
							if isOpaque {
								report(sel.Pos(), p, FlagNoEscape, fmt.Sprintf("non-escaping %s parameter passed to opaque interface/dynamic call %s", lbl, calleeName))
							} else {
								report(sel.Pos(), p, FlagNoEscape, fmt.Sprintf("non-escaping %s parameter passed to potentially escaping callee %s", lbl, calleeName))
							}
						}
					}
				}
			}

			for i, arg := range node.Args {
				if lit, ok := ast.Unparen(arg).(*ast.FuncLit); ok {
					// Passing a closure capturing a non-escaping param to an unverified/opaque callee escapes it.
					_, argNE := calleeArgGuarantees(calleeIR, exportedSum, hasExported, imports, calleeObj, isOpaque, i)
					if !argNE {
						checkClosureCapture(lit, fmt.Sprintf("escapes via closure passed to %s", calleeName))
					}
				}
				p := rootParam(arg)
				if p == nil || !isPointerBearingExpr(arg, info) {
					continue
				}
				argRO, argNE := calleeArgGuarantees(calleeIR, exportedSum, hasExported, imports, calleeObj, isOpaque, i)
				if p.Flags.Has(FlagReadOnly) && !argRO {
					_, _, lbl := paramContractLabel(p, FlagReadOnly)
					if isOpaque {
						report(arg.Pos(), p, FlagReadOnly, fmt.Sprintf("cannot pass read-only %s parameter to opaque interface/dynamic call %s", lbl, calleeName))
					} else {
						report(arg.Pos(), p, FlagReadOnly, fmt.Sprintf("cannot pass read-only %s parameter to non-read-only callee %s", lbl, calleeName))
					}
				}
				if p.Flags.Has(FlagNoEscape) && !argNE {
					_, _, lbl := paramContractLabel(p, FlagNoEscape)
					if isOpaque {
						report(arg.Pos(), p, FlagNoEscape, fmt.Sprintf("non-escaping %s parameter passed to opaque interface/dynamic call %s", lbl, calleeName))
					} else {
						report(arg.Pos(), p, FlagNoEscape, fmt.Sprintf("non-escaping %s parameter passed to potentially escaping callee %s", lbl, calleeName))
					}
				}
			}
		}
		return true
	})

	// Mark only annotated, violation-free parameters as Verified.
	for _, p := range allParams {
		if p.Flags != 0 && !violated[p] {
			p.Verified = true
		}
	}

	return errs
}

func isOpaqueCall(fun ast.Expr, calleeObj *types.Func, info *types.Info) bool {
	if calleeObj == nil {
		// Dynamic function value call (e.g., fn(p)).
		return true
	}
	// Interface method dispatch: receiver type is an interface.
	if sig, ok := calleeObj.Type().(*types.Signature); ok && sig.Recv() != nil {
		if _, isIface := types.Unalias(sig.Recv().Type()).Underlying().(*types.Interface); isIface {
			return true
		}
	}
	return false
}

func calleeArgGuarantees(calleeIR *IRFunc, exp ExportedFuncSummary, hasExp bool, imports *ExportIndex, calleeObj *types.Func, isOpaque bool, idx int) (readOnly, noEscape bool) {
	if isOpaque {
		// Guardrail: exclude opaque interface dispatch and dynamic calls (fail-closed).
		return false, false
	}
	if calleeIR != nil {
		if idx < len(calleeIR.Params) {
			f := calleeIR.Params[idx].Flags
			if calleeIR.ExternStub {
				return false, f.Has(FlagNoEscape)
			}
			return f.Has(FlagReadOnly), f.Has(FlagNoEscape)
		}
		return false, false
	}
	if hasExp && idx < len(exp.ParamFlags) {
		f := exp.ParamFlags[idx]
		if exp.IsAssemblyStub {
			return false, f.Has(FlagNoEscape)
		}
		return f.Has(FlagReadOnly), f.Has(FlagNoEscape)
	}
	if imports != nil && calleeObj != nil {
		if summary, ok := imports.LookupFuncParam(calleeObj, idx); ok && summary.Verified {
			return summary.Flags.Has(FlagReadOnly), summary.Flags.Has(FlagNoEscape)
		}
	}
	return false, false
}

func calleeRecvGuarantees(calleeIR *IRFunc, exp ExportedFuncSummary, hasExp bool, isOpaque bool) (readOnly, noEscape bool) {
	if isOpaque {
		return false, false
	}
	if calleeIR != nil && calleeIR.Recv != nil {
		f := calleeIR.Recv.Flags
		if calleeIR.ExternStub {
			return false, f.Has(FlagNoEscape)
		}
		return f.Has(FlagReadOnly), f.Has(FlagNoEscape)
	}
	if hasExp && exp.HasRecv {
		if exp.IsAssemblyStub {
			return false, exp.RecvFlags.Has(FlagNoEscape)
		}
		return exp.RecvFlags.Has(FlagReadOnly), exp.RecvFlags.Has(FlagNoEscape)
	}
	return false, false
}

func isIndirectWrite(expr ast.Expr) bool {
	expr = ast.Unparen(expr)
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

func isPointerBearingExpr(expr ast.Expr, info *types.Info) bool {
	if tv, ok := info.Types[expr]; ok && tv.Type != nil {
		return isPointerBearingType(tv.Type)
	}
	return false
}
