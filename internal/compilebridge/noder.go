package compilebridge

import (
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
// metadata preserved from go/types.
type IRFunc struct {
	Name      string
	Obj       *types.Func
	Decl      *ast.FuncDecl
	Params    []*IRParam
	ParamByV  map[*types.Var]*IRParam
	Loads     []IRLoad
	CallSites []IRCallSite
}

// IRParam mirrors cmd/compile/internal/ir.Name for a function parameter with
// capability metadata threaded from go/types through noder.
type IRParam struct {
	Name       string
	Var        *types.Var
	AliasInfo  ParamAliasInfo
	Kind       CapKind
	Flags      CapFlags
	Verified   bool // set to true ONLY by VerifyContracts when the body respects the contract
	Escapes    bool // computed by RunEscapePass (true by default until proven non-escaping)
	Optimized  bool // true if escape or ssa consumed Verified capability flags
	Underlying types.Type
}

// IRLoad records a memory load rooted at a parameter (e.g. `*p` or `p.X`),
// used by RunSSAPass for read-only redundant load elimination and loop hoisting.
type IRLoad struct {
	Pos        token.Pos
	Param      *IRParam
	FieldPath  string // "" for *p, "X" for p.X, "A.B" for p.A.B
	LoopDepth  int
	AfterWrite bool // true if an intervening call or write occurred since a prior load
	Eliminated bool
	Hoisted    bool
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
// preserving recognized capability alias metadata on IRParam nodes.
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

	for _, file := range files {
		for _, decl := range file.Decls {
			fnDecl, ok := decl.(*ast.FuncDecl)
			if !ok || fnDecl.Name == nil {
				continue
			}

			fnObj, _ := info.Defs[fnDecl.Name].(*types.Func)
			irFn := &IRFunc{
				Name:     fnDecl.Name.Name,
				Obj:      fnObj,
				Decl:     fnDecl,
				ParamByV: make(map[*types.Var]*IRParam),
			}

			if fnDecl.Type != nil && fnDecl.Type.Params != nil {
				for _, field := range fnDecl.Type.Params.List {
					for _, id := range field.Names {
						v, ok := info.Defs[id].(*types.Var)
						if !ok || v == nil {
							continue
						}
						ai := aliasTable[v]
						p := &IRParam{
							Name:       id.Name,
							Var:        v,
							AliasInfo:  ai,
							Kind:       ai.Kind,
							Flags:      ai.Flags,
							Verified:   false, // fail-closed until Stage 3 verifies the body
							Escapes:    true,  // conservative default until Stage 4 escape analysis
							Underlying: ai.UnderlyingType,
						}
						irFn.Params = append(irFn.Params, p)
						irFn.ParamByV[v] = p
					}
				}
			}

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
			// Do not record LHS targets as loads, but note any write effect.
			for _, lhs := range node.Lhs {
				if isMemWriteTarget(lhs) {
					seenInterveningEffect = true
				}
			}
			return
		case *ast.IncDecStmt:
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

func isMemWriteTarget(expr ast.Expr) bool {
	switch expr.(type) {
	case *ast.StarExpr, *ast.SelectorExpr, *ast.IndexExpr:
		return true
	default:
		return false
	}
}

func isLocalAddrExpr(expr ast.Expr, info *types.Info) bool {
	expr = unparenExpr(expr)
	// Also unwrap cap.Borrow(&x), cap.BorrowMut(&x), etc.
	if call, ok := expr.(*ast.CallExpr); ok && len(call.Args) == 1 {
		if sel, ok := unparenExpr(call.Fun).(*ast.SelectorExpr); ok {
			if obj, ok := info.Uses[sel.Sel]; ok && obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == DefaultCapPkgPath {
				expr = unparenExpr(call.Args[0])
			}
		}
	}
	unary, ok := expr.(*ast.UnaryExpr)
	if !ok || unary.Op != token.AND {
		return false
	}
	switch x := unparenExpr(unary.X).(type) {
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
	fun = unparenExpr(fun)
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
	id, ok := unparenExpr(expr).(*ast.Ident)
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
	if inner, ok := unparenExpr(sel.X).(*ast.SelectorExpr); ok {
		if p, prefix, ok := resolveParamFieldPath(inner, irFn, info); ok {
			return p, prefix + "." + sel.Sel.Name, true
		}
	}
	return nil, "", false
}

func unparenExpr(e ast.Expr) ast.Expr {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok {
			return e
		}
		e = p.X
	}
}
