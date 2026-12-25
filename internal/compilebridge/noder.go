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
	Name             string
	Obj              *types.Func
	Decl             *ast.FuncDecl
	Recv             *IRParam
	Params           []*IRParam
	ParamByV         map[*types.Var]*IRParam
	Directives       FuncDirectives
	ExternStub       bool // true for bodyless //go:noescape assembly stubs
	HasGoto          bool // true if body contains labels or goto (disables lexical dominance)
	ReassignedParams map[*IRParam]bool
	ScopeParents     []int // lexical dominance tree: ScopeParents[0] == -1, isolated closures have -1
	Loads            []IRLoad
	Checks           []IRCheck
	RaceOps          []IRRaceOp
	CallSites        []IRCallSite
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
// used by RunSSAPass for sound redundant load elimination and loop hoisting.
type IRLoad struct {
	Pos            token.Pos
	Param          *IRParam
	FieldPath      string // "" for *p, "X" for p.X, "A.B" for p.A.B, "[i]" for s[i]
	ScopeID        int
	EffectEpoch    int
	LoopDepth      int
	LoopHasEffect  bool // true if enclosing loop contains any memory write or non-pure call
	IndexInvariant bool // true if non-index, constant index, or unmodified local var index
	LoopInvariant  bool // true if IndexInvariant and index var (if any) is defined outside the loop
	IsSliceIndex   bool
	AfterWrite     bool
	Eliminated     bool
	Hoisted        bool
}

// CheckKind distinguishes nil-pointer checks from slice bounds checks in ssa/prove.
type CheckKind uint8

const (
	CheckNil CheckKind = iota
	CheckBounds
)

// IRCheck records a runtime nil or bounds check rooted at a parameter, used by
// RunProvePass to model sound ssa/prove check elimination on verified read-only params.
type IRCheck struct {
	Pos            token.Pos
	Kind           CheckKind
	Param          *IRParam
	Key            string // e.g. "" for nil check on p, index key for s[k]
	ScopeID        int
	LoopDepth      int
	IndexInvariant bool // true for CheckNil, constant index, or unmodified local var index
	AfterWrite     bool
	Eliminated     bool
}

// IRRaceOp records a memory read or write rooted at a parameter that would be
// instrumented with runtime.raceread / runtime.racewrite under -race.
type IRRaceOp struct {
	Pos            token.Pos
	Param          *IRParam
	Key            string
	ScopeID        int
	EffectEpoch    int
	IndexInvariant bool
	IsWrite        bool
	AfterWrite     bool
	Elided         bool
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
				Name:             fnDecl.Name.Name,
				Obj:              fnObj,
				Decl:             fnDecl,
				ParamByV:         make(map[*types.Var]*IRParam),
				Directives:       dirs,
				ReassignedParams: make(map[*IRParam]bool),
				ScopeParents:     []int{-1}, // scope 0 = function top-level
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
	modifiedVars := make(map[*types.Var]bool)
	varLoopDepth := make(map[*types.Var]int)

	// Pre-pass: detect goto/labels, parameter reassignment/address-taking,
	// and any modified or address-taken local variables.
	markVarModified := func(v *types.Var) {
		if v == nil {
			return
		}
		modifiedVars[v] = true
		if p, ok := irFn.ParamByV[v]; ok {
			irFn.ReassignedParams[p] = true
		}
	}

	ast.Inspect(body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.LabeledStmt:
			irFn.HasGoto = true
		case *ast.BranchStmt:
			if node.Tok == token.GOTO {
				irFn.HasGoto = true
			}
		case *ast.UnaryExpr:
			if node.Op == token.AND {
				if id, ok := ast.Unparen(node.X).(*ast.Ident); ok {
					if v, ok := info.Uses[id].(*types.Var); ok {
						markVarModified(v)
					}
				}
			}
		case *ast.AssignStmt:
			for _, lhs := range node.Lhs {
				if id, ok := ast.Unparen(lhs).(*ast.Ident); ok {
					if node.Tok != token.DEFINE {
						if v, ok := info.Uses[id].(*types.Var); ok {
							markVarModified(v)
						}
					} else if v, ok := info.Uses[id].(*types.Var); ok {
						// Reassigned existing variable in multi-var `:=`.
						markVarModified(v)
					}
				}
			}
		case *ast.IncDecStmt:
			if id, ok := ast.Unparen(node.X).(*ast.Ident); ok {
				if v, ok := info.Uses[id].(*types.Var); ok {
					markVarModified(v)
				}
			}
		case *ast.RangeStmt:
			if id, ok := ast.Unparen(node.Key).(*ast.Ident); ok {
				if v := lookupIdentVar(id, info); v != nil {
					markVarModified(v)
				}
			}
			if id, ok := ast.Unparen(node.Value).(*ast.Ident); ok {
				if v := lookupIdentVar(id, info); v != nil {
					markVarModified(v)
				}
			}
		}
		return true
	})

	// Record defining loop depth for local variables so loop-scoped locals
	// are never mistaken for loop-invariant indices.
	var recordDefDepth func(n ast.Node, depth int)
	recordDefDepth = func(n ast.Node, depth int) {
		if n == nil {
			return
		}
		switch node := n.(type) {
		case *ast.ForStmt:
			recordDefDepth(node.Init, depth+1)
			recordDefDepth(node.Cond, depth+1)
			recordDefDepth(node.Body, depth+1)
			recordDefDepth(node.Post, depth+1)
			return
		case *ast.RangeStmt:
			recordDefDepth(node.Key, depth+1)
			recordDefDepth(node.Value, depth+1)
			recordDefDepth(node.Body, depth+1)
			return
		case *ast.AssignStmt:
			if node.Tok == token.DEFINE {
				for _, lhs := range node.Lhs {
					if id, ok := ast.Unparen(lhs).(*ast.Ident); ok {
						if v, ok := info.Defs[id].(*types.Var); ok && v != nil {
							varLoopDepth[v] = depth
						}
					}
				}
			}
		case *ast.ValueSpec:
			for _, id := range node.Names {
				if v, ok := info.Defs[id].(*types.Var); ok && v != nil {
					varLoopDepth[v] = depth
				}
			}
		}
		ast.Inspect(n, func(child ast.Node) bool {
			if child == nil || child == n {
				return true
			}
			recordDefDepth(child, depth)
			return false
		})
	}
	recordDefDepth(body, 0)

	newScope := func(parent int) int {
		id := len(irFn.ScopeParents)
		irFn.ScopeParents = append(irFn.ScopeParents, parent)
		return id
	}

	effectEpoch := 0
	var walk func(n ast.Node, scopeID int, loopDepth int, loopHasEffect bool)
	walk = func(n ast.Node, scopeID int, loopDepth int, loopHasEffect bool) {
		if n == nil {
			return
		}
		switch node := n.(type) {
		case *ast.IfStmt:
			walk(node.Init, scopeID, loopDepth, loopHasEffect)
			walk(node.Cond, scopeID, loopDepth, loopHasEffect)
			thenScope := newScope(scopeID)
			walk(node.Body, thenScope, loopDepth, loopHasEffect)
			if node.Else != nil {
				elseScope := newScope(scopeID)
				walk(node.Else, elseScope, loopDepth, loopHasEffect)
			}
			return
		case *ast.SwitchStmt:
			walk(node.Init, scopeID, loopDepth, loopHasEffect)
			walk(node.Tag, scopeID, loopDepth, loopHasEffect)
			if node.Body != nil {
				for _, stmt := range node.Body.List {
					caseScope := newScope(scopeID)
					walk(stmt, caseScope, loopDepth, loopHasEffect)
				}
			}
			return
		case *ast.TypeSwitchStmt:
			walk(node.Init, scopeID, loopDepth, loopHasEffect)
			walk(node.Assign, scopeID, loopDepth, loopHasEffect)
			if node.Body != nil {
				for _, stmt := range node.Body.List {
					caseScope := newScope(scopeID)
					walk(stmt, caseScope, loopDepth, loopHasEffect)
				}
			}
			return
		case *ast.SelectStmt:
			if node.Body != nil {
				for _, stmt := range node.Body.List {
					commScope := newScope(scopeID)
					walk(stmt, commScope, loopDepth, loopHasEffect)
				}
			}
			return
		case *ast.FuncLit:
			// Closures execute in an isolated lexical scope; they neither inherit
			// nor leak dominance facts to/from the enclosing function body.
			closureScope := newScope(-1)
			walk(node.Body, closureScope, 0, true)
			return
		case *ast.ForStmt:
			walk(node.Init, scopeID, loopDepth, loopHasEffect)
			hasEff := loopHasEffect || subtreeHasEffect(node.Cond, info) || subtreeHasEffect(node.Body, info) || subtreeHasEffect(node.Post, info)
			if hasEff {
				effectEpoch++
			}
			loopScope := newScope(scopeID)
			walk(node.Cond, loopScope, loopDepth+1, hasEff)
			walk(node.Body, loopScope, loopDepth+1, hasEff)
			walk(node.Post, loopScope, loopDepth+1, hasEff)
			if hasEff {
				effectEpoch++
			}
			return
		case *ast.RangeStmt:
			walk(node.X, scopeID, loopDepth, loopHasEffect)
			hasEff := loopHasEffect || subtreeHasEffect(node.Body, info)
			if hasEff {
				effectEpoch++
			}
			loopScope := newScope(scopeID)
			walk(node.Body, loopScope, loopDepth+1, hasEff)
			if hasEff {
				effectEpoch++
			}
			return
		case *ast.AssignStmt:
			// Inspect RHS first (reads), then mark an intervening write effect.
			for _, rhs := range node.Rhs {
				walk(rhs, scopeID, loopDepth, loopHasEffect)
			}
			for _, lhs := range node.Lhs {
				if isMemWriteTarget(lhs) {
					if p, key, inv, ok := resolveParamAccessWithInv(lhs, irFn, info, modifiedVars); ok {
						irFn.RaceOps = append(irFn.RaceOps, IRRaceOp{
							Pos:            lhs.Pos(),
							Param:          p,
							Key:            key,
							ScopeID:        scopeID,
							EffectEpoch:    effectEpoch,
							IndexInvariant: inv,
							IsWrite:        true,
							AfterWrite:     effectEpoch > 0,
						})
					}
					effectEpoch++
				}
			}
			return
		case *ast.IncDecStmt:
			if p, key, inv, ok := resolveParamAccessWithInv(node.X, irFn, info, modifiedVars); ok {
				irFn.RaceOps = append(irFn.RaceOps, IRRaceOp{
					Pos:            node.Pos(),
					Param:          p,
					Key:            key,
					ScopeID:        scopeID,
					EffectEpoch:    effectEpoch,
					IndexInvariant: inv,
					IsWrite:        true,
					AfterWrite:     effectEpoch > 0,
				})
			}
			if isMemWriteTarget(node.X) {
				effectEpoch++
			}
			return
		case *ast.CallExpr:
			for i, arg := range node.Args {
				walk(arg, scopeID, loopDepth, loopHasEffect)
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
			if !isPureCallExpr(node, info) {
				effectEpoch++
			}
			return
		case *ast.StarExpr:
			if p, ok := resolveParamRoot(node.X, irFn, info); ok {
				irFn.Loads = append(irFn.Loads, IRLoad{
					Pos:            node.Pos(),
					Param:          p,
					FieldPath:      "",
					ScopeID:        scopeID,
					EffectEpoch:    effectEpoch,
					LoopDepth:      loopDepth,
					LoopHasEffect:  loopHasEffect,
					IndexInvariant: true,
					LoopInvariant:  true,
					AfterWrite:     effectEpoch > 0,
				})
				irFn.Checks = append(irFn.Checks, IRCheck{
					Pos:            node.Pos(),
					Kind:           CheckNil,
					Param:          p,
					Key:            "",
					ScopeID:        scopeID,
					LoopDepth:      loopDepth,
					IndexInvariant: true,
					AfterWrite:     effectEpoch > 0,
				})
				irFn.RaceOps = append(irFn.RaceOps, IRRaceOp{
					Pos:            node.Pos(),
					Param:          p,
					Key:            "*",
					ScopeID:        scopeID,
					EffectEpoch:    effectEpoch,
					IndexInvariant: true,
					IsWrite:        false,
					AfterWrite:     effectEpoch > 0,
				})
				return
			}
		case *ast.SelectorExpr:
			if p, path, ok := resolveParamFieldPath(node, irFn, info); ok {
				irFn.Loads = append(irFn.Loads, IRLoad{
					Pos:            node.Pos(),
					Param:          p,
					FieldPath:      path,
					ScopeID:        scopeID,
					EffectEpoch:    effectEpoch,
					LoopDepth:      loopDepth,
					LoopHasEffect:  loopHasEffect,
					IndexInvariant: true,
					LoopInvariant:  true,
					AfterWrite:     effectEpoch > 0,
				})
				if isPointerType(p.Type) {
					irFn.Checks = append(irFn.Checks, IRCheck{
						Pos:            node.Pos(),
						Kind:           CheckNil,
						Param:          p,
						Key:            "",
						ScopeID:        scopeID,
						LoopDepth:      loopDepth,
						IndexInvariant: true,
						AfterWrite:     effectEpoch > 0,
					})
				}
				irFn.RaceOps = append(irFn.RaceOps, IRRaceOp{
					Pos:            node.Pos(),
					Param:          p,
					Key:            path,
					ScopeID:        scopeID,
					EffectEpoch:    effectEpoch,
					IndexInvariant: true,
					IsWrite:        false,
					AfterWrite:     effectEpoch > 0,
				})
				return
			}
		case *ast.IndexExpr:
			if p, ok := resolveParamRoot(node.X, irFn, info); ok {
				idxKey, idxInv, idxLoopInv := indexKeyAndInvariance(node.Index, info, modifiedVars, varLoopDepth)
				irFn.Loads = append(irFn.Loads, IRLoad{
					Pos:            node.Pos(),
					Param:          p,
					FieldPath:      "[" + idxKey + "]",
					ScopeID:        scopeID,
					EffectEpoch:    effectEpoch,
					LoopDepth:      loopDepth,
					LoopHasEffect:  loopHasEffect,
					IndexInvariant: idxInv,
					LoopInvariant:  idxLoopInv,
					IsSliceIndex:   true,
					AfterWrite:     effectEpoch > 0,
				})
				irFn.Checks = append(irFn.Checks, IRCheck{
					Pos:            node.Pos(),
					Kind:           CheckBounds,
					Param:          p,
					Key:            idxKey,
					ScopeID:        scopeID,
					LoopDepth:      loopDepth,
					IndexInvariant: idxInv,
					AfterWrite:     effectEpoch > 0,
				})
				irFn.RaceOps = append(irFn.RaceOps, IRRaceOp{
					Pos:            node.Pos(),
					Param:          p,
					Key:            "[" + idxKey + "]",
					ScopeID:        scopeID,
					EffectEpoch:    effectEpoch,
					IndexInvariant: idxInv,
					IsWrite:        false,
					AfterWrite:     effectEpoch > 0,
				})
				walk(node.Index, scopeID, loopDepth, loopHasEffect)
				return
			}
		}

		ast.Inspect(n, func(child ast.Node) bool {
			if child == nil || child == n {
				return true
			}
			walk(child, scopeID, loopDepth, loopHasEffect)
			return false
		})
	}
	for _, stmt := range body.List {
		walk(stmt, 0, 0, false)
	}
}

func lookupIdentVar(id *ast.Ident, info *types.Info) *types.Var {
	if id == nil {
		return nil
	}
	if v, ok := info.Defs[id].(*types.Var); ok && v != nil {
		return v
	}
	if v, ok := info.Uses[id].(*types.Var); ok && v != nil {
		return v
	}
	return nil
}

func isPureCallExpr(call *ast.CallExpr, info *types.Info) bool {
	if call == nil {
		return true
	}
	if tv, ok := info.Types[call.Fun]; ok && tv.IsType() {
		return true
	}
	if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok {
		if obj, ok := info.Uses[sel.Sel]; ok && obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == DefaultCapPkgPath {
			return true
		}
	}
	if id, ok := ast.Unparen(call.Fun).(*ast.Ident); ok {
		if b, ok := info.Uses[id].(*types.Builtin); ok {
			switch b.Name() {
			case "len", "cap", "min", "max", "complex", "real", "imag":
				return true
			}
		}
	}
	return false
}

func subtreeHasEffect(n ast.Node, info *types.Info) bool {
	if n == nil {
		return false
	}
	found := false
	ast.Inspect(n, func(node ast.Node) bool {
		if found || node == nil {
			return false
		}
		switch x := node.(type) {
		case *ast.AssignStmt:
			for _, lhs := range x.Lhs {
				if isMemWriteTarget(lhs) {
					found = true
					return false
				}
			}
		case *ast.IncDecStmt:
			if isMemWriteTarget(x.X) {
				found = true
				return false
			}
		case *ast.SendStmt, *ast.GoStmt:
			found = true
			return false
		case *ast.CallExpr:
			if !isPureCallExpr(x, info) {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func resolveParamAccessWithInv(
	expr ast.Expr,
	irFn *IRFunc,
	info *types.Info,
	modifiedVars map[*types.Var]bool,
) (*IRParam, string, bool, bool) {
	expr = ast.Unparen(expr)
	switch e := expr.(type) {
	case *ast.StarExpr:
		if p, ok := resolveParamRoot(e.X, irFn, info); ok {
			return p, "*", true, true
		}
	case *ast.SelectorExpr:
		if p, path, ok := resolveParamFieldPath(e, irFn, info); ok {
			return p, path, true, true
		}
	case *ast.IndexExpr:
		if p, ok := resolveParamRoot(e.X, irFn, info); ok {
			idxKey, inv, _ := indexKeyAndInvariance(e.Index, info, modifiedVars, nil)
			return p, "[" + idxKey + "]", inv, true
		}
	}
	return nil, "", false, false
}

func indexKeyAndInvariance(
	e ast.Expr,
	info *types.Info,
	modifiedVars map[*types.Var]bool,
	varLoopDepth map[*types.Var]int,
) (key string, invariant bool, loopInvariant bool) {
	switch x := ast.Unparen(e).(type) {
	case *ast.BasicLit:
		return x.Value, true, true
	case *ast.Ident:
		if c, ok := info.Uses[x].(*types.Const); ok && c != nil {
			return "const:" + c.Name(), true, true
		}
		if v, ok := info.Uses[x].(*types.Var); ok && v != nil {
			if !isPackageGlobal(v) && !modifiedVars[v] {
				loopInv := varLoopDepth == nil || varLoopDepth[v] == 0
				return v.Name(), true, loopInv
			}
			return v.Name(), false, false
		}
		return x.Name, false, false
	default:
		return "?", false, false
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
