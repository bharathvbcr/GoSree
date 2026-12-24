package compilebridge

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
)

// IRPackage is the prototype noder-lowered compiler IR for a Go package.
type IRPackage struct {
	Funcs     []*IRFunc
	FuncByObj map[*types.Func]*IRFunc
	FuncBySym map[string]*IRFunc
}

// IRFunc represents a lowered function declaration with parameter capability
// and directive metadata preserved from go/types and AST doc comments.
type IRFunc struct {
	Name       string
	Obj        *types.Func
	Decl       *ast.FuncDecl
	Recv       *IRParam
	Params     []*IRParam
	ParamByV   map[*types.Var]*IRParam
	Directives FuncDirectives
	ExternStub bool // true for bodyless //go:noescape assembly stubs
	Loads      []IRLoad
	Checks     []IRCheck
	RaceOps    []IRRaceOp
	CallSites  []IRCallSite
}

// IRParam mirrors cmd/compile/internal/ir.Name for a function parameter with
// capability/directive metadata threaded from go/types through noder.
type IRParam struct {
	Name       string
	Var        *types.Var
	AliasInfo  ParamAliasInfo
	Kind       CapKind
	Flags      CapFlags
	Source     DirectiveSource
	IsRecv     bool
	Verified   bool // set to true ONLY by VerifyContracts when the body respects the contract
	Escapes    bool // computed by RunEscapePass (true by default until proven non-escaping)
	Optimized  bool // true if escape, ssa, prove, or race consumed Verified flags
	Type       types.Type
	Underlying types.Type
}

// IRLoad records a memory load rooted at a parameter (e.g. `*p`, `p.X`, `s[i]`),
// used by RunSSAPass for read-only redundant load elimination and loop hoisting.
type IRLoad struct {
	Pos        token.Pos
	Param      *IRParam
	FieldPath  string // "" for *p, "X" for p.X, "A.B" for p.A.B, "[i]" for s[i]
	LoopDepth  int
	AfterWrite bool // true if an intervening call or write occurred since a prior load
	Eliminated bool
	Hoisted    bool
}

// CheckKind distinguishes nil-pointer checks from slice bounds checks in ssa/prove.
type CheckKind uint8

const (
	CheckNil CheckKind = iota
	CheckBounds
)

// IRCheck records a runtime nil or bounds check rooted at a parameter, used by
// RunProvePass to model ssa/prove check elimination on verified read-only params.
type IRCheck struct {
	Pos        token.Pos
	Kind       CheckKind
	Param      *IRParam
	Key        string // e.g. "" for nil check on p, index ident for s[i]
	AfterWrite bool
	Eliminated bool
}

// IRRaceOp records a memory read or write rooted at a parameter that would be
// instrumented with runtime.raceread / runtime.racewrite under -race.
type IRRaceOp struct {
	Pos        token.Pos
	Param      *IRParam
	Key        string
	IsWrite    bool
	AfterWrite bool
	Elided     bool
}

// IRCallSite records a call passing a local stack address (`&local`) to a
// callee parameter, used by RunEscapePass to measure avoided heap promotions.
type IRCallSite struct {
	Pos                token.Pos
	CalleeName         string
	CalleeObj          *types.Func
	ArgIndex           int
	PassesLocalAddr    bool
	ArgRetainedOnStack bool
}

// LowerToIR implements Stage 2 (noder): lowers AST + go/types into IR while
// preserving recognized capability alias and //go: directive metadata on IRParam nodes.
func LowerToIR(
	fset *token.FileSet,
	files []*ast.File,
	info *types.Info,
	aliasTable map[*types.Var]ParamAliasInfo,
) *IRPackage {
	pkg := &IRPackage{
		FuncByObj: make(map[*types.Func]*IRFunc),
		FuncBySym: make(map[string]*IRFunc),
	}

	makeParam := func(name string, v *types.Var, isRecv bool) *IRParam {
		ai := aliasTable[v]
		var typ, underlying types.Type
		if v != nil {
			typ = v.Type()
			underlying = types.Unalias(v.Type())
		}
		if ai.UnderlyingType != nil {
			underlying = ai.UnderlyingType
		}
		return &IRParam{
			Name:       name,
			Var:        v,
			AliasInfo:  ai,
			Kind:       ai.Kind,
			Flags:      ai.Flags,
			Source:     ai.Source,
			IsRecv:     isRecv,
			Verified:   false, // fail-closed until Stage 3 verifies the body
			Escapes:    true,  // conservative default until Stage 4 escape analysis
			Type:       typ,
			Underlying: underlying,
		}
	}

	for _, file := range files {
		for _, decl := range file.Decls {
			fnDecl, ok := decl.(*ast.FuncDecl)
			if !ok || fnDecl.Name == nil {
				continue
			}

			fnObj, _ := info.Defs[fnDecl.Name].(*types.Func)
			dirs := ParseFuncDirectives(fset, fnDecl)
			irFn := &IRFunc{
				Name:       fnDecl.Name.Name,
				Obj:        fnObj,
				Decl:       fnDecl,
				ParamByV:   make(map[*types.Var]*IRParam),
				Directives: dirs,
			}

			// Lower method receiver if present.
			if fnDecl.Recv != nil {
				for _, field := range fnDecl.Recv.List {
					if len(field.Names) == 0 {
						if tv, ok := info.Types[field.Type]; ok && tv.Type != nil {
							irFn.Recv = &IRParam{
								Name:       "_",
								IsRecv:     true,
								Escapes:    true,
								Type:       tv.Type,
								Underlying: types.Unalias(tv.Type),
							}
						}
						continue
					}
					for _, id := range field.Names {
						v, ok := info.Defs[id].(*types.Var)
						if !ok || v == nil {
							continue
						}
						p := makeParam(id.Name, v, true)
						irFn.Recv = p
						irFn.ParamByV[v] = p
					}
				}
			}

			// Lower regular parameters.
			if fnDecl.Type != nil && fnDecl.Type.Params != nil {
				for _, field := range fnDecl.Type.Params.List {
					if len(field.Names) == 0 {
						if tv, ok := info.Types[field.Type]; ok && tv.Type != nil {
							p := &IRParam{
								Name:       "_",
								Escapes:    true,
								Type:       tv.Type,
								Underlying: types.Unalias(tv.Type),
							}
							irFn.Params = append(irFn.Params, p)
						}
						continue
					}
					for _, id := range field.Names {
						v, ok := info.Defs[id].(*types.Var)
						if !ok || v == nil {
							continue
						}
						p := makeParam(id.Name, v, false)
						irFn.Params = append(irFn.Params, p)
						irFn.ParamByV[v] = p
					}
				}
			}

			applyFuncDirectives(fset, irFn)

			if fnDecl.Body != nil {
				lowerBodyOps(irFn, fnDecl.Body, info)
			}

			pkg.Funcs = append(pkg.Funcs, irFn)
			if fnObj != nil {
				pkg.FuncByObj[fnObj] = irFn
			}
			pkg.FuncBySym[irFn.Name] = irFn
		}
	}

	return pkg
}

func applyFuncDirectives(fset *token.FileSet, irFn *IRFunc) {
	dirs := &irFn.Directives
	hasBody := irFn.Decl != nil && irFn.Decl.Body != nil

	allParams := make([]*IRParam, 0, len(irFn.Params)+1)
	if irFn.Recv != nil {
		allParams = append(allParams, irFn.Recv)
	}
	allParams = append(allParams, irFn.Params...)

	if dirs.HasNoEscape {
		if !hasBody {
			// Preserve existing Go //go:noescape semantics on bodyless assembly stubs.
			irFn.ExternStub = true
			for _, p := range allParams {
				if isPointerBearingType(p.Type) {
					p.Flags |= FlagNoEscape
					if p.Source == SourceNone {
						p.Source = SourceAssemblyStub
					}
				}
			}
		} else {
			for _, p := range allParams {
				if isPointerBearingType(p.Type) {
					p.Flags |= FlagNoEscape
					if p.Source == SourceNone {
						p.Source = SourceDirective
					}
				}
			}
		}
	}

	if dirs.HasReadOnly {
		if !hasBody {
			// Fail-closed: //go:readonly requires a pure-Go function body so
			// cmd/compile can prove the contract without trusting unchecked stubs.
			dirs.DirectiveErrors = append(dirs.DirectiveErrors, CompileError{
				Pos:       fset.Position(dirs.ReadOnlyPos),
				Func:      irFn.Name,
				Directive: "//go:readonly",
				Message:   "//go:readonly is only permitted on pure-Go functions with bodies",
			})
			return
		}
		if dirs.ReadOnlyAll {
			for _, p := range allParams {
				if isPointerBearingType(p.Type) {
					p.Flags |= FlagReadOnly
					if p.Source == SourceNone {
						p.Source = SourceDirective
					}
				}
			}
		} else {
			byName := make(map[string]*IRParam, len(allParams))
			for _, p := range allParams {
				if p.Name != "" && p.Name != "_" {
					byName[p.Name] = p
				}
			}
			for _, name := range dirs.ReadOnlyParams {
				p, ok := byName[name]
				if !ok {
					dirs.DirectiveErrors = append(dirs.DirectiveErrors, CompileError{
						Pos:       fset.Position(dirs.ReadOnlyPos),
						Func:      irFn.Name,
						Param:     name,
						Directive: "//go:readonly",
						Message:   fmt.Sprintf("unknown parameter %q in //go:readonly directive", name),
					})
					continue
				}
				if !isPointerBearingType(p.Type) {
					dirs.DirectiveErrors = append(dirs.DirectiveErrors, CompileError{
						Pos:       fset.Position(dirs.ReadOnlyPos),
						Func:      irFn.Name,
						Param:     name,
						Directive: "//go:readonly",
						Message:   fmt.Sprintf("parameter %q has non-pointer-bearing type %v", name, p.Type),
					})
					continue
				}
				p.Flags |= FlagReadOnly
				if p.Source == SourceNone {
					p.Source = SourceDirective
				}
			}
		}
	}
}

func lowerBodyOps(irFn *IRFunc, body *ast.BlockStmt, info *types.Info) {
	seenInterveningEffect := false
	var walk func(n ast.Node, loopDepth int)
	walk = func(n ast.Node, loopDepth int) {
		if n == nil {
			return
		}
		switch node := n.(type) {
		case *ast.ForStmt:
			walk(node.Init, loopDepth)
			walk(node.Cond, loopDepth+1)
			walk(node.Body, loopDepth+1)
			walk(node.Post, loopDepth+1)
			return
		case *ast.RangeStmt:
			walk(node.X, loopDepth)
			walk(node.Body, loopDepth+1)
			return
		case *ast.AssignStmt:
			// Inspect RHS first (reads), then mark an intervening write effect.
			for _, rhs := range node.Rhs {
				walk(rhs, loopDepth)
			}
			// Record write race ops on LHS targets if rooted at a param.
			for _, lhs := range node.Lhs {
				if isMemWriteTarget(lhs) {
					if p, key, ok := resolveParamAccess(lhs, irFn, info); ok {
						irFn.RaceOps = append(irFn.RaceOps, IRRaceOp{
							Pos:        lhs.Pos(),
							Param:      p,
							Key:        key,
							IsWrite:    true,
							AfterWrite: seenInterveningEffect,
						})
					}
					seenInterveningEffect = true
				}
			}
			return
		case *ast.IncDecStmt:
			if p, key, ok := resolveParamAccess(node.X, irFn, info); ok {
				irFn.RaceOps = append(irFn.RaceOps, IRRaceOp{
					Pos:        node.Pos(),
					Param:      p,
					Key:        key,
					IsWrite:    true,
					AfterWrite: seenInterveningEffect,
				})
			}
			seenInterveningEffect = true
			return
		case *ast.CallExpr:
			for i, arg := range node.Args {
				walk(arg, loopDepth)
				if isLocalAddrExpr(arg, info) {
					calleeObj, calleeName := resolveCallTarget(node.Fun, info)
					irFn.CallSites = append(irFn.CallSites, IRCallSite{
						Pos:             arg.Pos(),
						CalleeName:      calleeName,
						CalleeObj:       calleeObj,
						ArgIndex:        i,
						PassesLocalAddr: true,
					})
				}
			}
			seenInterveningEffect = true
			return
		case *ast.StarExpr:
			if p, ok := resolveParamRoot(node.X, irFn, info); ok {
				irFn.Loads = append(irFn.Loads, IRLoad{
					Pos:        node.Pos(),
					Param:      p,
					FieldPath:  "",
					LoopDepth:  loopDepth,
					AfterWrite: seenInterveningEffect,
				})
				irFn.Checks = append(irFn.Checks, IRCheck{
					Pos:        node.Pos(),
					Kind:       CheckNil,
					Param:      p,
					Key:        "",
					AfterWrite: seenInterveningEffect,
				})
				irFn.RaceOps = append(irFn.RaceOps, IRRaceOp{
					Pos:        node.Pos(),
					Param:      p,
					Key:        "*",
					IsWrite:    false,
					AfterWrite: seenInterveningEffect,
				})
				return
			}
		case *ast.SelectorExpr:
			if p, path, ok := resolveParamFieldPath(node, irFn, info); ok {
				irFn.Loads = append(irFn.Loads, IRLoad{
					Pos:        node.Pos(),
					Param:      p,
					FieldPath:  path,
					LoopDepth:  loopDepth,
					AfterWrite: seenInterveningEffect,
				})
				if isPointerType(p.Type) {
					irFn.Checks = append(irFn.Checks, IRCheck{
						Pos:        node.Pos(),
						Kind:       CheckNil,
						Param:      p,
						Key:        "",
						AfterWrite: seenInterveningEffect,
					})
				}
				irFn.RaceOps = append(irFn.RaceOps, IRRaceOp{
					Pos:        node.Pos(),
					Param:      p,
					Key:        path,
					IsWrite:    false,
					AfterWrite: seenInterveningEffect,
				})
				return
			}
		case *ast.IndexExpr:
			if p, ok := resolveParamRoot(node.X, irFn, info); ok {
				idxKey := indexKeyString(node.Index)
				irFn.Loads = append(irFn.Loads, IRLoad{
					Pos:        node.Pos(),
					Param:      p,
					FieldPath:  "[" + idxKey + "]",
					LoopDepth:  loopDepth,
					AfterWrite: seenInterveningEffect,
				})
				irFn.Checks = append(irFn.Checks, IRCheck{
					Pos:        node.Pos(),
					Kind:       CheckBounds,
					Param:      p,
					Key:        idxKey,
					AfterWrite: seenInterveningEffect,
				})
				irFn.RaceOps = append(irFn.RaceOps, IRRaceOp{
					Pos:        node.Pos(),
					Param:      p,
					Key:        "[" + idxKey + "]",
					IsWrite:    false,
					AfterWrite: seenInterveningEffect,
				})
				walk(node.Index, loopDepth)
				return
			}
		}

		ast.Inspect(n, func(child ast.Node) bool {
			if child == nil || child == n {
				return true
			}
			walk(child, loopDepth)
			return false
		})
	}
	for _, stmt := range body.List {
		walk(stmt, 0)
	}
}

func resolveParamAccess(expr ast.Expr, irFn *IRFunc, info *types.Info) (*IRParam, string, bool) {
	expr = ast.Unparen(expr)
	switch e := expr.(type) {
	case *ast.StarExpr:
		if p, ok := resolveParamRoot(e.X, irFn, info); ok {
			return p, "*", true
		}
	case *ast.SelectorExpr:
		return resolveParamFieldPath(e, irFn, info)
	case *ast.IndexExpr:
		if p, ok := resolveParamRoot(e.X, irFn, info); ok {
			return p, "[" + indexKeyString(e.Index) + "]", true
		}
	}
	return nil, "", false
}

func indexKeyString(e ast.Expr) string {
	switch x := ast.Unparen(e).(type) {
	case *ast.Ident:
		return x.Name
	case *ast.BasicLit:
		return x.Value
	default:
		return "?"
	}
}

func isPointerType(t types.Type) bool {
	if t == nil {
		return false
	}
	_, ok := types.Unalias(t).Underlying().(*types.Pointer)
	return ok
}

func isMemWriteTarget(expr ast.Expr) bool {
	switch expr.(type) {
	case *ast.StarExpr, *ast.SelectorExpr, *ast.IndexExpr:
		return true
	default:
		return false
	}
}

func isLocalAddrExpr(expr ast.Expr, info *types.Info) bool {
	expr = ast.Unparen(expr)
	// Also unwrap cap.Borrow(&x), cap.BorrowMut(&x), etc.
	if call, ok := expr.(*ast.CallExpr); ok && len(call.Args) == 1 {
		if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok {
			if obj, ok := info.Uses[sel.Sel]; ok && obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == DefaultCapPkgPath {
				expr = ast.Unparen(call.Args[0])
			}
		}
	}
	unary, ok := expr.(*ast.UnaryExpr)
	if !ok || unary.Op != token.AND {
		return false
	}
	switch x := ast.Unparen(unary.X).(type) {
	case *ast.CompositeLit:
		return true
	case *ast.Ident:
		if v, ok := info.Uses[x].(*types.Var); ok && v != nil && v.Parent() != nil && v.Pkg() != nil && v.Parent() != v.Pkg().Scope() {
			return true
		}
	}
	return false
}

func resolveCallTarget(fun ast.Expr, info *types.Info) (*types.Func, string) {
	fun = ast.Unparen(fun)
	switch f := fun.(type) {
	case *ast.IndexExpr:
		return resolveCallTarget(f.X, info)
	case *ast.IndexListExpr:
		return resolveCallTarget(f.X, info)
	case *ast.Ident:
		if fn, ok := info.Uses[f].(*types.Func); ok {
			return fn, fn.Name()
		}
		return nil, f.Name
	case *ast.SelectorExpr:
		if fn, ok := info.Uses[f.Sel].(*types.Func); ok {
			return fn, fn.Name()
		}
		return nil, f.Sel.Name
	}
	return nil, ""
}

func resolveParamRoot(expr ast.Expr, irFn *IRFunc, info *types.Info) (*IRParam, bool) {
	id, ok := ast.Unparen(expr).(*ast.Ident)
	if !ok {
		return nil, false
	}
	v, ok := info.Uses[id].(*types.Var)
	if !ok || v == nil {
		return nil, false
	}
	p, ok := irFn.ParamByV[v]
	return p, ok
}

func resolveParamFieldPath(sel *ast.SelectorExpr, irFn *IRFunc, info *types.Info) (*IRParam, string, bool) {
	if p, ok := resolveParamRoot(sel.X, irFn, info); ok {
		return p, sel.Sel.Name, true
	}
	if inner, ok := ast.Unparen(sel.X).(*ast.SelectorExpr); ok {
		if p, prefix, ok := resolveParamFieldPath(inner, irFn, info); ok {
			return p, prefix + "." + sel.Sel.Name, true
		}
	}
	return nil, "", false
}
