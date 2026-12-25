package compilebridge

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"sort"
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
	invalidated := make(map[*IRParam]bool)
	var allErrs []CompileError

	// Run verification to a fixed point so an intra-package caller cannot be
	// marked Verified=true when a callee parameter it relies on fails verification.
	for iter := 0; iter < 16; iter++ {
		allErrs = nil
		newlyInvalidated := false

		for _, fn := range irPkg.Funcs {
			if len(fn.Directives.DirectiveErrors) > 0 {
				allErrs = append(allErrs, fn.Directives.DirectiveErrors...)
			}
			if fn.Decl == nil || fn.Decl.Body == nil {
				continue
			}
			// Reset Verified before each pass so invalidated callees propagate.
			if fn.Recv != nil {
				fn.Recv.Verified = false
			}
			for _, p := range fn.Params {
				p.Verified = false
			}

			fnErrs := verifyFuncWithInvalidated(fset, irPkg, fn, info, imports, dirExports, invalidated)
			allErrs = append(allErrs, fnErrs...)

			if fn.Recv != nil && fn.Recv.Flags != 0 && !fn.Recv.Verified && !invalidated[fn.Recv] {
				invalidated[fn.Recv] = true
				newlyInvalidated = true
			}
			for _, p := range fn.Params {
				if p.Flags != 0 && !p.Verified && !invalidated[p] {
					invalidated[p] = true
					newlyInvalidated = true
				}
			}
		}

		if !newlyInvalidated {
			break
		}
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
	return verifyFuncWithInvalidated(fset, irPkg, fn, info, imports, dirExports, nil)
}

func verifyFuncWithInvalidated(
	fset *token.FileSet,
	irPkg *IRPackage,
	fn *IRFunc,
	info *types.Info,
	imports *ExportIndex,
	dirExports *ExportTable,
	invalidated map[*IRParam]bool,
) []CompileError {
	// Map local variables derived from one or more annotated parameters back to
	// those parameters (e.g. `q := p`, `q := &p.X`, `b := B{P: p}`, `fn := func() { _ = *p }`,
	// `sub := s[1:]`, `r = q`) so indirect writes or escapes are caught across
	// arbitrary local alias chains, composite literals, and closure variables.
	derived := make(map[*types.Var]map[*IRParam]bool)
	paramOrder := make(map[*IRParam]int)
	allParams := make([]*IRParam, 0, len(fn.Params)+1)
	if fn.Recv != nil {
		allParams = append(allParams, fn.Recv)
	}
	allParams = append(allParams, fn.Params...)

	for idx, p := range allParams {
		paramOrder[p] = idx
		if p.Flags != 0 && p.Var != nil {
			derived[p.Var] = map[*IRParam]bool{p: true}
		}
	}

	if len(derived) == 0 {
		return nil
	}

	addDerived := func(v *types.Var, ps []*IRParam) bool {
		if v == nil || len(ps) == 0 {
			return false
		}
		set := derived[v]
		if set == nil {
			set = make(map[*IRParam]bool, len(ps))
			derived[v] = set
		}
		changed := false
		for _, p := range ps {
			if !set[p] {
				set[p] = true
				changed = true
			}
		}
		return changed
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

	// exprParams returns all annotated IRParams reachable from expr, including
	// through composite literals (`B{P: p}`, `&B{P: p}`, slices, arrays, maps),
	// closure captures (`func() { _ = *p }`), subslices, type conversions, and append.
	var collectExprParams func(expr ast.Expr, out map[*IRParam]bool)
	collectExprParams = func(expr ast.Expr, out map[*IRParam]bool) {
		if expr == nil {
			return
		}
		expr = ast.Unparen(expr)
		switch e := expr.(type) {
		case *ast.Ident:
			if v, ok := info.Uses[e].(*types.Var); ok && v != nil {
				for p := range derived[v] {
					out[p] = true
				}
			}
		case *ast.SelectorExpr:
			collectExprParams(e.X, out)
		case *ast.IndexExpr:
			collectExprParams(e.X, out)
		case *ast.SliceExpr:
			collectExprParams(e.X, out)
		case *ast.StarExpr:
			collectExprParams(e.X, out)
		case *ast.TypeAssertExpr:
			collectExprParams(e.X, out)
		case *ast.UnaryExpr:
			if e.Op == token.AND {
				collectExprParams(e.X, out)
			}
		case *ast.CompositeLit:
			for _, elt := range e.Elts {
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					if isPointerBearingExpr(kv.Key, info) {
						collectExprParams(kv.Key, out)
					}
					if isPointerBearingExpr(kv.Value, info) {
						collectExprParams(kv.Value, out)
					}
				} else if isPointerBearingExpr(elt, info) {
					collectExprParams(elt, out)
				}
			}
		case *ast.FuncLit:
			if e.Body != nil {
				ast.Inspect(e.Body, func(inner ast.Node) bool {
					if id, ok := inner.(*ast.Ident); ok {
						if v, ok := info.Uses[id].(*types.Var); ok && v != nil {
							for p := range derived[v] {
								out[p] = true
							}
						}
					}
					return true
				})
			}
		case *ast.CallExpr:
			if len(e.Args) == 1 {
				if tv, ok := info.Types[e.Fun]; ok && tv.IsType() {
					collectExprParams(e.Args[0], out)
					return
				}
				if sel, ok := ast.Unparen(e.Fun).(*ast.SelectorExpr); ok {
					if obj, ok := info.Uses[sel.Sel]; ok && obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == DefaultCapPkgPath {
						collectExprParams(e.Args[0], out)
						return
					}
				}
			}
			if id, ok := ast.Unparen(e.Fun).(*ast.Ident); ok {
				if b, ok := info.Uses[id].(*types.Builtin); ok && b.Name() == "append" {
					for _, arg := range e.Args {
						collectExprParams(arg, out)
					}
					return
				}
			}
		}
	}

	exprParams := func(expr ast.Expr) []*IRParam {
		found := make(map[*IRParam]bool)
		collectExprParams(expr, found)
		if len(found) == 0 {
			return nil
		}
		res := make([]*IRParam, 0, len(found))
		for p := range found {
			res = append(res, p)
		}
		sort.Slice(res, func(i, j int) bool {
			return paramOrder[res[i]] < paramOrder[res[j]]
		})
		return res
	}

	// mutatedParams returns all annotated IRParams whose reachable memory is
	// mutated by writing to lhs (e.g. `*p = v`, `p.X = v`, `b.P.X = v`, `*b.P = v`,
	// `s[i] = v`, `b.S[i] = v`, `m[k] = v`), while NOT treating writes to a local
	// value struct's own field (`b.P = nil` where `b` is a local value `B`) as a
	// mutation of `*p`.
	var mutatedParams func(lhs ast.Expr) []*IRParam
	mutatedParams = func(lhs ast.Expr) []*IRParam {
		if lhs == nil {
			return nil
		}
		lhs = ast.Unparen(lhs)
		switch e := lhs.(type) {
		case *ast.StarExpr:
			return exprParams(e.X)
		case *ast.IndexExpr:
			if tv, ok := info.Types[e.X]; ok && tv.Type != nil {
				switch types.Unalias(tv.Type).Underlying().(type) {
				case *types.Slice, *types.Map, *types.Pointer:
					return exprParams(e.X)
				}
			}
			return mutatedParams(e.X)
		case *ast.SelectorExpr:
			if tv, ok := info.Types[e.X]; ok && tv.Type != nil {
				if _, isPtr := types.Unalias(tv.Type).Underlying().(*types.Pointer); isPtr {
					return exprParams(e.X)
				}
			}
			return mutatedParams(e.X)
		}
		return nil
	}

	// Bounded fixpoint over local variable bindings, composite literals, local
	// field/element stores, closures, and range loops so multi-hop transitive
	// aliases (`b := B{P: p}; *b.P = 1`, `fn := func() { _ = *p }; go fn()`)
	// are always captured.
	for iter := 0; iter < 32; iter++ {
		changed := false
		ast.Inspect(fn.Decl.Body, func(n ast.Node) bool {
			switch stmt := n.(type) {
			case *ast.AssignStmt:
				for i := 0; i < len(stmt.Lhs) && i < len(stmt.Rhs); i++ {
					if !isPointerBearingExpr(stmt.Rhs[i], info) {
						continue
					}
					ps := exprParams(stmt.Rhs[i])
					if len(ps) == 0 {
						continue
					}
					if id, ok := ast.Unparen(stmt.Lhs[i]).(*ast.Ident); ok {
						if v, ok := info.Defs[id].(*types.Var); ok && v != nil {
							if addDerived(v, ps) {
								changed = true
							}
						} else if v, ok := info.Uses[id].(*types.Var); ok && v != nil && !isPackageGlobal(v) {
							if addDerived(v, ps) {
								changed = true
							}
						}
					} else if base := baseLocalVar(stmt.Lhs[i], info); base != nil {
						if addDerived(base, ps) {
							changed = true
						}
					}
				}
			case *ast.ValueSpec:
				for i := 0; i < len(stmt.Names) && i < len(stmt.Values); i++ {
					if !isPointerBearingExpr(stmt.Values[i], info) {
						continue
					}
					ps := exprParams(stmt.Values[i])
					if len(ps) == 0 {
						continue
					}
					if v, ok := info.Defs[stmt.Names[i]].(*types.Var); ok && v != nil {
						if addDerived(v, ps) {
							changed = true
						}
					}
				}
			case *ast.RangeStmt:
				ps := exprParams(stmt.X)
				if len(ps) == 0 {
					return true
				}
				if stmt.Key != nil {
					if id, ok := ast.Unparen(stmt.Key).(*ast.Ident); ok {
						if v := lookupLocalIdentVar(id, info); v != nil && isPointerBearingType(v.Type()) {
							if addDerived(v, ps) {
								changed = true
							}
						}
					}
				}
				if stmt.Value != nil {
					if id, ok := ast.Unparen(stmt.Value).(*ast.Ident); ok {
						if v := lookupLocalIdentVar(id, info); v != nil && isPointerBearingType(v.Type()) {
							if addDerived(v, ps) {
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

	// Collect named result variables so naked `return` statements are checked.
	var namedResults []*types.Var
	if fn.Decl.Type != nil && fn.Decl.Type.Results != nil {
		for _, field := range fn.Decl.Type.Results.List {
			for _, id := range field.Names {
				if v, ok := info.Defs[id].(*types.Var); ok && v != nil {
					namedResults = append(namedResults, v)
				}
			}
		}
	}

	// Check every statement/expression in the function body for contract violations.
	ast.Inspect(fn.Decl.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.AssignStmt:
			// 1. Check writes through read-only parameters (`Ref`, `Imm`, `//go:readonly`, `internal/abi.ReadOnly`).
			for _, lhs := range node.Lhs {
				for _, p := range mutatedParams(lhs) {
					if p.Flags.Has(FlagReadOnly) {
						_, _, lbl := paramContractLabel(p, FlagReadOnly)
						report(lhs.Pos(), p, FlagReadOnly, fmt.Sprintf("cannot mutate read-only %s parameter", lbl))
					}
				}
				// 2. Check storing a non-escaping parameter (including inside a
				// composite literal or closure variable) into a package global
				// or through a pointer/field/index/map.
				if id, ok := ast.Unparen(lhs).(*ast.Ident); ok {
					if v, ok := info.Uses[id].(*types.Var); ok && isPackageGlobal(v) {
						for _, rhs := range node.Rhs {
							for _, p := range exprParams(rhs) {
								if p.Flags.Has(FlagNoEscape) && isPointerBearingExpr(rhs, info) {
									_, _, lbl := paramContractLabel(p, FlagNoEscape)
									if _, isLit := ast.Unparen(rhs).(*ast.FuncLit); isLit {
										report(rhs.Pos(), p, FlagNoEscape, fmt.Sprintf("non-escaping %s parameter escapes via closure stored in global %s", lbl, v.Name()))
									} else {
										report(rhs.Pos(), p, FlagNoEscape, fmt.Sprintf("non-escaping %s parameter escapes to package global %s", lbl, v.Name()))
									}
								}
							}
						}
					}
				} else if isIndirectWrite(lhs) {
					for _, rhs := range node.Rhs {
						for _, p := range exprParams(rhs) {
							if p.Flags.Has(FlagNoEscape) && isPointerBearingExpr(rhs, info) {
								_, _, lbl := paramContractLabel(p, FlagNoEscape)
								if _, isLit := ast.Unparen(rhs).(*ast.FuncLit); isLit {
									report(rhs.Pos(), p, FlagNoEscape, fmt.Sprintf("non-escaping %s parameter escapes via closure stored in heap/memory", lbl))
								} else {
									report(rhs.Pos(), p, FlagNoEscape, fmt.Sprintf("non-escaping %s parameter escapes via heap/memory store", lbl))
								}
							}
						}
					}
				}
			}

		case *ast.IncDecStmt:
			for _, p := range mutatedParams(node.X) {
				if p.Flags.Has(FlagReadOnly) {
					_, _, lbl := paramContractLabel(p, FlagReadOnly)
					report(node.Pos(), p, FlagReadOnly, fmt.Sprintf("cannot mutate read-only %s parameter with %s", lbl, node.Tok))
				}
			}

		case *ast.ReturnStmt:
			if len(node.Results) == 0 {
				// Naked return: check named result variables.
				for _, rv := range namedResults {
					if !isPointerBearingType(rv.Type()) {
						continue
					}
					for p := range derived[rv] {
						if p.Flags.Has(FlagNoEscape) {
							_, _, lbl := paramContractLabel(p, FlagNoEscape)
							report(node.Pos(), p, FlagNoEscape, fmt.Sprintf("non-escaping %s parameter cannot be returned via named result %s", lbl, rv.Name()))
						}
					}
				}
			}
			for _, res := range node.Results {
				for _, p := range exprParams(res) {
					if p.Flags.Has(FlagNoEscape) && isPointerBearingExpr(res, info) {
						_, _, lbl := paramContractLabel(p, FlagNoEscape)
						if _, isLit := ast.Unparen(res).(*ast.FuncLit); isLit {
							report(res.Pos(), p, FlagNoEscape, fmt.Sprintf("non-escaping %s parameter cannot escape via returned closure", lbl))
						} else {
							report(res.Pos(), p, FlagNoEscape, fmt.Sprintf("non-escaping %s parameter cannot be returned", lbl))
						}
					}
				}
			}

		case *ast.SendStmt:
			for _, p := range exprParams(node.Value) {
				if p.Flags.Has(FlagNoEscape) && isPointerBearingExpr(node.Value, info) {
					_, _, lbl := paramContractLabel(p, FlagNoEscape)
					if _, isLit := ast.Unparen(node.Value).(*ast.FuncLit); isLit {
						report(node.Value.Pos(), p, FlagNoEscape, fmt.Sprintf("non-escaping %s parameter cannot escape via closure sent on channel", lbl))
					} else {
						report(node.Value.Pos(), p, FlagNoEscape, fmt.Sprintf("non-escaping %s parameter cannot be sent on channel", lbl))
					}
				}
			}

		case *ast.GoStmt:
			// Check arguments passed directly (or inside composite literals/closures) to `go f(...)`.
			for _, arg := range node.Call.Args {
				for _, p := range exprParams(arg) {
					if p.Flags.Has(FlagNoEscape) && isPointerBearingExpr(arg, info) {
						_, _, lbl := paramContractLabel(p, FlagNoEscape)
						report(arg.Pos(), p, FlagNoEscape, fmt.Sprintf("non-escaping %s parameter cannot cross goroutine boundary", lbl))
					}
				}
			}
			// Check the goroutine function expression itself: inline closure literal,
			// closure variable (`fn := func() { ... }; go fn()`), struct field closure,
			// or method value (`go p.Method()`).
			for _, p := range exprParams(node.Call.Fun) {
				if p.Flags.Has(FlagNoEscape) {
					_, _, lbl := paramContractLabel(p, FlagNoEscape)
					report(node.Call.Fun.Pos(), p, FlagNoEscape, fmt.Sprintf("non-escaping %s parameter cannot be captured by goroutine closure", lbl))
				}
			}

		case *ast.CallExpr:
			// Type conversions (`(*T)(x)`, `[]byte(s)`, `unsafe.Pointer(p)`).
			if tv, ok := info.Types[node.Fun]; ok && tv.IsType() {
				if b, isBasic := types.Unalias(tv.Type).Underlying().(*types.Basic); isBasic && b.Kind() == types.UnsafePointer && len(node.Args) == 1 {
					for _, p := range exprParams(node.Args[0]) {
						if p.Flags.Has(FlagReadOnly) {
							_, _, lbl := paramContractLabel(p, FlagReadOnly)
							report(node.Pos(), p, FlagReadOnly, fmt.Sprintf("cannot convert read-only %s parameter to unsafe.Pointer", lbl))
						}
						if p.Flags.Has(FlagNoEscape) {
							_, _, lbl := paramContractLabel(p, FlagNoEscape)
							report(node.Pos(), p, FlagNoEscape, fmt.Sprintf("cannot convert non-escaping %s parameter to unsafe.Pointer", lbl))
						}
					}
				}
				break
			}
			// Skip identity cap helpers (`cap.Borrow(p)`, etc.).
			if sel, ok := ast.Unparen(node.Fun).(*ast.SelectorExpr); ok {
				if obj, ok := info.Uses[sel.Sel]; ok && obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == DefaultCapPkgPath {
					break
				}
			}
			// Handle Go builtins precisely:
			//   - len, cap, min, max, complex, real, imag: pure reads, never mutate or escape.
			//   - copy(dst, src): mutates dst; escapes src elements if element type is pointer-bearing.
			//   - clear(x), delete(m, k): mutates x/m; does not escape.
			//   - append(s, elems...): may mutate s's backing array; elems may escape into s.
			if id, ok := ast.Unparen(node.Fun).(*ast.Ident); ok {
				if b, ok := info.Uses[id].(*types.Builtin); ok {
					switch b.Name() {
					case "len", "cap", "min", "max", "complex", "real", "imag":
						return true
					case "copy":
						if len(node.Args) >= 1 {
							for _, p := range exprParams(node.Args[0]) {
								if p.Flags.Has(FlagReadOnly) {
									_, _, lbl := paramContractLabel(p, FlagReadOnly)
									report(node.Args[0].Pos(), p, FlagReadOnly, fmt.Sprintf("cannot mutate read-only %s parameter via copy", lbl))
								}
							}
						}
						if len(node.Args) >= 2 && sliceElemIsPointerBearing(node.Args[1], info) {
							for _, p := range exprParams(node.Args[1]) {
								if p.Flags.Has(FlagNoEscape) {
									_, _, lbl := paramContractLabel(p, FlagNoEscape)
									report(node.Args[1].Pos(), p, FlagNoEscape, fmt.Sprintf("non-escaping %s parameter elements escape via copy", lbl))
								}
							}
						}
						return true
					case "clear", "delete":
						if len(node.Args) >= 1 {
							for _, p := range exprParams(node.Args[0]) {
								if p.Flags.Has(FlagReadOnly) {
									_, _, lbl := paramContractLabel(p, FlagReadOnly)
									report(node.Args[0].Pos(), p, FlagReadOnly, fmt.Sprintf("cannot mutate read-only %s parameter via %s", lbl, b.Name()))
								}
							}
						}
						return true
					case "append":
						if len(node.Args) >= 1 {
							for _, p := range exprParams(node.Args[0]) {
								if p.Flags.Has(FlagReadOnly) {
									_, _, lbl := paramContractLabel(p, FlagReadOnly)
									report(node.Args[0].Pos(), p, FlagReadOnly, fmt.Sprintf("cannot mutate read-only %s parameter via append", lbl))
								}
							}
						}
						for _, elem := range node.Args[1:] {
							for _, p := range exprParams(elem) {
								if p.Flags.Has(FlagNoEscape) && isPointerBearingExpr(elem, info) {
									_, _, lbl := paramContractLabel(p, FlagNoEscape)
									report(elem.Pos(), p, FlagNoEscape, fmt.Sprintf("non-escaping %s parameter escapes via append", lbl))
								}
							}
						}
						return true
					case "panic":
						for _, arg := range node.Args {
							for _, p := range exprParams(arg) {
								if p.Flags.Has(FlagNoEscape) && isPointerBearingExpr(arg, info) {
									_, _, lbl := paramContractLabel(p, FlagNoEscape)
									report(arg.Pos(), p, FlagNoEscape, fmt.Sprintf("non-escaping %s parameter escapes via panic", lbl))
								}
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
					if isPointerBearingExpr(sel.X, info) {
						recvRO, recvNE := calleeRecvGuarantees(calleeIR, exportedSum, hasExported, isOpaque, invalidated)
						for _, p := range exprParams(sel.X) {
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
			}

			for i, arg := range node.Args {
				if !isPointerBearingExpr(arg, info) {
					continue
				}
				ps := exprParams(arg)
				if len(ps) == 0 {
					continue
				}
				argRO, argNE := calleeArgGuarantees(calleeIR, exportedSum, hasExported, imports, calleeObj, isOpaque, i, invalidated)
				_, isFuncLit := ast.Unparen(arg).(*ast.FuncLit)
				for _, p := range ps {
					if isFuncLit {
						if p.Flags.Has(FlagNoEscape) && !argNE {
							_, _, lbl := paramContractLabel(p, FlagNoEscape)
							report(arg.Pos(), p, FlagNoEscape, fmt.Sprintf("non-escaping %s parameter escapes via closure passed to %s", lbl, calleeName))
						}
						continue
					}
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

func baseLocalVar(expr ast.Expr, info *types.Info) *types.Var {
	for expr != nil {
		expr = ast.Unparen(expr)
		switch e := expr.(type) {
		case *ast.Ident:
			return lookupLocalIdentVar(e, info)
		case *ast.SelectorExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.StarExpr:
			expr = e.X
		default:
			return nil
		}
	}
	return nil
}

func lookupLocalIdentVar(id *ast.Ident, info *types.Info) *types.Var {
	if id == nil {
		return nil
	}
	if v, ok := info.Defs[id].(*types.Var); ok && v != nil && !isPackageGlobal(v) {
		return v
	}
	if v, ok := info.Uses[id].(*types.Var); ok && v != nil && !isPackageGlobal(v) {
		return v
	}
	return nil
}

func sliceElemIsPointerBearing(expr ast.Expr, info *types.Info) bool {
	if tv, ok := info.Types[expr]; ok && tv.Type != nil {
		if sl, ok := types.Unalias(tv.Type).Underlying().(*types.Slice); ok {
			return isPointerBearingType(sl.Elem())
		}
	}
	return false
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

func calleeArgGuarantees(
	calleeIR *IRFunc,
	exp ExportedFuncSummary,
	hasExp bool,
	imports *ExportIndex,
	calleeObj *types.Func,
	isOpaque bool,
	idx int,
	invalidated map[*IRParam]bool,
) (readOnly, noEscape bool) {
	if isOpaque {
		// Guardrail: exclude opaque interface dispatch and dynamic calls (fail-closed).
		return false, false
	}
	if calleeIR != nil {
		if idx < len(calleeIR.Params) {
			param := calleeIR.Params[idx]
			if invalidated[param] {
				return false, false
			}
			f := param.Flags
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

func calleeRecvGuarantees(
	calleeIR *IRFunc,
	exp ExportedFuncSummary,
	hasExp bool,
	isOpaque bool,
	invalidated map[*IRParam]bool,
) (readOnly, noEscape bool) {
	if isOpaque {
		return false, false
	}
	if calleeIR != nil && calleeIR.Recv != nil {
		if invalidated[calleeIR.Recv] {
			return false, false
		}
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
