package borrow

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/buildssa"
	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/alias"
	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// Diagnostic Categories for Borrow Checking
const (
	ConflictingBorrow = "BORROW002"
	OwnerInvalidation = "BORROW003"
	DanglingReturn    = "BORROW004"
)

// Borrow represents an active or tracked second-class borrow.
type Borrow struct {
	ID         int
	Kind       annot.BorrowKind
	OwnerNode  *alias.Node[struct{}]
	OwnerName  string
	OwnerVar   *types.Var
	OwnerVal   ssa.Value
	Pos        token.Pos
	Line       int
	Site       ssa.Instruction
	Var        *types.Var
	Val        ssa.Value
	Uses       map[ssa.Instruction]bool
	targetVars []*types.Var
	isDeferred bool
}

type posEntry struct {
	pos token.Pos
	ins ssa.Instruction
}

type lineEntry struct {
	line int
	ins  ssa.Instruction
}

type instrIndex struct {
	posEntries   []posEntry
	lineEntries  []lineEntry
	firstByLine  map[int]ssa.Instruction
	lineOf       map[ssa.Instruction]int
	allocByPos   map[token.Pos]*ssa.Alloc
	callByPos    map[token.Pos]*ssa.Call
	returnInstrs []*ssa.Return
}

type aliasTarget struct {
	name string
	vr   *types.Var
}

type borrowASTIndex struct {
	assignTargets    map[*types.Var][]*types.Var
	varAnyLine       map[*types.Var]map[int]bool
	varNonLhsUseLine map[*types.Var]map[int]bool
	aliasByVar       map[*types.Var]aliasTarget
	aliasByName      map[string]aliasTarget
}

type borrowChecker struct {
	pass                  *analysis.Pass
	ix                    *annot.Index
	ssa                   *buildssa.SSA
	fn                    *ssa.Function
	graph                 *alias.Graph[struct{}]
	borrows               []*Borrow
	reports               map[reportKey]bool
	deferred              map[*types.Var]bool
	registeredBorrowExprs map[*ast.UnaryExpr]bool
	insIdx                *instrIndex
	astIdx                *borrowASTIndex
}

// CheckBorrows performs local SSA borrow checking and NLL conflict analysis for all functions in the package.
func CheckBorrows(pass *analysis.Pass, ix *annot.Index, ssaProg *buildssa.SSA) {
	for _, fn := range allPackageFuncs(ssaProg) {
		if len(fn.Blocks) == 0 {
			continue
		}
		bc := &borrowChecker{
			pass:                  pass,
			ix:                    ix,
			ssa:                   ssaProg,
			fn:                    fn,
			reports:               make(map[reportKey]bool),
			deferred:              make(map[*types.Var]bool),
			registeredBorrowExprs: make(map[*ast.UnaryExpr]bool),
		}
		bc.run()
	}
}

// enclosingFuncPos is the position of the nearest function around fn that has one, fn included: a
// synthetic function has none, its parent may. It is where locate reports a finding that has no
// position of its own.
func enclosingFuncPos(fn *ssa.Function) token.Pos {
	for f := fn; f != nil; f = f.Parent() {
		if p := f.Pos(); p.IsValid() {
			return p
		}
		if syn := f.Syntax(); syn != nil && syn.Pos().IsValid() {
			return syn.Pos()
		}
	}
	return token.NoPos
}

func (bc *borrowChecker) report(pos token.Pos, cat, msg string) {
	pos, msg, located := locate(bc.pass, pos, bc.fn, msg)
	if bc.ix.Mute(pos) {
		return
	}
	k := reportKey{pos: pos, cat: cat}
	if !located {
		k.msg = msg
	}
	if bc.reports[k] {
		return
	}
	bc.reports[k] = true
	bc.pass.Report(analysis.Diagnostic{
		Pos:      pos,
		Category: cat,
		Message:  cat + ": " + msg,
	})
}

func (bc *borrowChecker) run() {
	bc.graph = alias.NewBasic(bc.fn)
	bc.findBorrows()
	bc.checkConflictingBorrows()
	bc.checkOwnerMutation()
	bc.checkDanglingReturn()
	bc.checkLoopEscapes()
}

func (bc *borrowChecker) findBorrows() {
	// 1. Parameter Borrows
	for _, p := range bc.fn.Params {
		if vr, ok := p.Object().(*types.Var); ok {
			var kind annot.BorrowKind
			if bc.ix.IsMub(vr) {
				kind = annot.BorrowMut
			} else if bc.ix.IsRob(vr) {
				kind = annot.BorrowRob
			}
			if kind != annot.BorrowNone {
				var site ssa.Instruction
				if len(bc.fn.Blocks) > 0 && len(bc.fn.Blocks[0].Instrs) > 0 {
					site = bc.fn.Blocks[0].Instrs[0]
				}
				b := &Borrow{
					ID:        len(bc.borrows) + 1,
					Kind:      kind,
					OwnerNode: bc.graph.Val(p),
					OwnerName: vr.Name(),
					OwnerVar:  vr,
					OwnerVal:  p,
					Pos:       p.Pos(),
					Line:      bc.pass.Fset.Position(p.Pos()).Line,
					Site:      site,
					Var:       vr,
					Val:       p,
					Uses:      make(map[ssa.Instruction]bool),
				}
				bc.collectUses(b)
				bc.borrows = append(bc.borrows, b)
			}
		}
	}

	// 2. AST Local Assignments & Directives
	syntax := bc.fn.Syntax()
	if syntax == nil {
		return
	}

	// Track deferred variables
	ast.Inspect(syntax, func(n ast.Node) bool {
		if def, ok := n.(*ast.DeferStmt); ok {
			ast.Inspect(def.Call, func(sub ast.Node) bool {
				if id, ok := sub.(*ast.Ident); ok {
					if v, ok := bc.pass.TypesInfo.Uses[id].(*types.Var); ok {
						bc.deferred[v] = true
					}
				}
				return true
			})
		}
		return true
	})

	ast.Inspect(syntax, func(n ast.Node) bool {
		switch stmt := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range stmt.Lhs {
				lhsIdent, ok := ast.Unparen(lhs).(*ast.Ident)
				if !ok {
					continue
				}
				var rhs ast.Expr
				if i < len(stmt.Rhs) {
					rhs = stmt.Rhs[i]
				}
				bc.registerBorrowCandidate(stmt.Pos(), lhsIdent, rhs)
			}
		case *ast.DeclStmt:
			if gd, ok := stmt.Decl.(*ast.GenDecl); ok && gd.Tok == token.VAR {
				for _, spec := range gd.Specs {
					if vs, ok := spec.(*ast.ValueSpec); ok {
						for i, name := range vs.Names {
							var rhs ast.Expr
							if i < len(vs.Values) {
								rhs = vs.Values[i]
							}
							bc.registerBorrowCandidate(stmt.Pos(), name, rhs)
						}
					}
				}
			}
		case *ast.CallExpr:
			bc.registerInlineCallBorrows(stmt)
		}
		return true
	})
}

func (bc *borrowChecker) registerInlineCallBorrows(call *ast.CallExpr) {
	if call == nil {
		return
	}
	// If this CallExpr itself is cap.Borrow*(&x), skip here: we register it when visiting its parent CallExpr's Args.
	if bc.ix.BorrowAt(call.Pos()) != annot.BorrowNone {
		return
	}
	var sig *types.Signature
	if funType := bc.pass.TypesInfo.TypeOf(call.Fun); funType != nil {
		sig, _ = funType.Underlying().(*types.Signature)
	}
	site := bc.findInstructionAtOrAfter(call.Pos())
	seenBorrowVarsInCall := map[*types.Var]int{}
	for idx, arg := range call.Args {
		unwrapped := ast.Unparen(arg)
		var kind annot.BorrowKind
		if k := bc.ix.BorrowAt(arg.Pos()); k != annot.BorrowNone {
			kind = k
		} else if k := bc.ix.BorrowAt(unwrapped.Pos()); k != annot.BorrowNone {
			kind = k
		} else if ue, ok := unwrapped.(*ast.UnaryExpr); ok && ue.Op == token.AND {
			if k := bc.ix.BorrowAt(ue.OpPos); k != annot.BorrowNone {
				kind = k
			} else if sig != nil && sig.Params() != nil && idx < sig.Params().Len() {
				pVar := sig.Params().At(idx)
				if bc.ix.IsMub(pVar) {
					kind = annot.BorrowMut
				} else if bc.ix.IsRob(pVar) {
					kind = annot.BorrowRob
				}
			}
		} else if id, ok := unwrapped.(*ast.Ident); ok && sig != nil && sig.Params() != nil && idx < sig.Params().Len() {
			pVar := sig.Params().At(idx)
			isMubParam := bc.ix.IsMub(pVar)
			isRobParam := bc.ix.IsRob(pVar)
			if isMubParam || isRobParam {
				var idVar *types.Var
				if v, ok := bc.pass.TypesInfo.Uses[id].(*types.Var); ok {
					idVar = v
				} else if v, ok := bc.pass.TypesInfo.Defs[id].(*types.Var); ok {
					idVar = v
				}
				if idVar != nil {
					seenBorrowVarsInCall[idVar]++
					isExistingBorrowVar := false
					var existingKind annot.BorrowKind
					for _, prev := range bc.borrows {
						if prev.Var == idVar {
							isExistingBorrowVar = true
							existingKind = prev.Kind
							break
						}
					}
					if isMubParam {
						if !isExistingBorrowVar || existingKind == annot.BorrowRob || seenBorrowVarsInCall[idVar] > 1 {
							kind = annot.BorrowMut
						}
					} else if isRobParam {
						if !isExistingBorrowVar || (existingKind == annot.BorrowMut && seenBorrowVarsInCall[idVar] > 1) {
							kind = annot.BorrowRob
						}
					}
				}
			}
		}
		if kind == annot.BorrowNone {
			continue
		}
		ownerName, ownerVar, ownerVal := bc.resolveOwner(unwrapped)
		if argVal := bc.borrowArgSSAVal(unwrapped); argVal != nil {
			ownerVal = argVal
		} else if ownerVal == nil {
			if ssaCall := bc.ensureInstrIndex().callByPos[call.Lparen]; ssaCall != nil {
				argIdx := idx
				if !ssaCall.Call.IsInvoke() && ssaCall.Call.Signature().Recv() != nil {
					argIdx++
				}
				if argIdx < len(ssaCall.Call.Args) {
					ownerVal = ssaCall.Call.Args[argIdx]
				}
			}
		}
		var ownerNode *alias.Node[struct{}]
		if ownerVal != nil {
			ownerNode = bc.graph.Val(ownerVal)
		}
		pos := arg.Pos()
		line := bc.pass.Fset.Position(pos).Line
		b := &Borrow{
			ID:        len(bc.borrows) + 1,
			Kind:      kind,
			OwnerNode: ownerNode,
			OwnerName: ownerName,
			OwnerVar:  ownerVar,
			OwnerVal:  ownerVal,
			Pos:       pos,
			Line:      line,
			Site:      site,
			Uses:      map[ssa.Instruction]bool{},
		}
		if site != nil {
			b.Uses[site] = true
		}
		bc.markRegisteredBorrowExpr(arg)
		bc.borrows = append(bc.borrows, b)
	}
}

func (bc *borrowChecker) markRegisteredBorrowExpr(expr ast.Expr) {
	if expr == nil {
		return
	}
	ast.Inspect(expr, func(n ast.Node) bool {
		if _, isLit := n.(*ast.FuncLit); isLit {
			return false
		}
		if ue, ok := n.(*ast.UnaryExpr); ok && ue.Op == token.AND {
			bc.registeredBorrowExprs[ue] = true
		}
		return true
	})
}

func (bc *borrowChecker) registerBorrowCandidate(stmtPos token.Pos, lhsIdent *ast.Ident, rhs ast.Expr) {
	if lhsIdent == nil || rhs == nil {
		return
	}
	v, _ := bc.pass.TypesInfo.Defs[lhsIdent].(*types.Var)
	if v == nil {
		v, _ = bc.pass.TypesInfo.Uses[lhsIdent].(*types.Var)
	}
	if v == nil {
		return
	}

	// Determine borrow kind strictly from annot.Index
	var kind annot.BorrowKind
	if bc.ix.IsMub(v) {
		kind = annot.BorrowMut
	} else if bc.ix.IsRob(v) {
		kind = annot.BorrowRob
	} else if k := bc.ix.BorrowAt(stmtPos); k != annot.BorrowNone {
		kind = k
	} else if k := bc.ix.BorrowAt(lhsIdent.Pos()); k != annot.BorrowNone {
		kind = k
	} else if rhs != nil {
		if k := bc.ix.BorrowAt(rhs.Pos()); k != annot.BorrowNone {
			kind = k
		} else {
			unwrapped := ast.Unparen(rhs)
			if ue, ok := unwrapped.(*ast.UnaryExpr); ok && bc.ix.BorrowAt(ue.OpPos) != annot.BorrowNone {
				kind = bc.ix.BorrowAt(ue.OpPos)
			}
			if call, ok := unwrapped.(*ast.CallExpr); ok && bc.ix.BorrowAt(call.Pos()) != annot.BorrowNone {
				kind = bc.ix.BorrowAt(call.Pos())
			}
		}
	}

	if kind == annot.BorrowNone {
		return
	}

	// Determine owner
	ownerName := "x"
	var ownerVar *types.Var
	var ownerVal ssa.Value
	if rhs != nil {
		ownerName, ownerVar, ownerVal = bc.resolveOwner(rhs)
		if argVal := bc.borrowArgSSAVal(rhs); argVal != nil {
			ownerVal = argVal
		}
	}

	var ownerNode *alias.Node[struct{}]
	if ownerVal != nil {
		ownerNode = bc.graph.Val(ownerVal)
	}
	if ownerNode == nil {
		for _, l := range bc.fn.Locals {
			if l.Comment == ownerName {
				ownerVal = l
				ownerNode = bc.graph.Val(l)
				break
			}
		}
	}

	pos := lhsIdent.Pos()
	line := bc.pass.Fset.Position(pos).Line
	site := bc.findInstructionAtOrAfter(pos)

	b := &Borrow{
		ID:        len(bc.borrows) + 1,
		Kind:      kind,
		OwnerNode: ownerNode,
		OwnerName: ownerName,
		OwnerVar:  ownerVar,
		OwnerVal:  ownerVal,
		Pos:       pos,
		Line:      line,
		Site:      site,
		Var:       v,
		Uses:      make(map[ssa.Instruction]bool),
	}
	bc.markRegisteredBorrowExpr(rhs)
	bc.collectUses(b)
	bc.borrows = append(bc.borrows, b)
}

func (bc *borrowChecker) resolveOwner(rhs ast.Expr) (string, *types.Var, ssa.Value) {
	switch e := rhs.(type) {
	case *ast.ParenExpr:
		return bc.resolveOwner(e.X)
	case *ast.StarExpr:
		return bc.resolveOwner(e.X)
	case *ast.SliceExpr:
		return bc.resolveOwner(e.X)
	case *ast.CompositeLit:
		return fmt.Sprintf("<lit@%d>", e.Pos()), nil, nil
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			return bc.resolveOwner(e.X)
		}
	case *ast.CallExpr:
		if len(e.Args) > 0 {
			return bc.resolveOwner(e.Args[0])
		}
	case *ast.Ident:
		name := e.Name
		var vr *types.Var
		if v, ok := bc.pass.TypesInfo.Uses[e].(*types.Var); ok {
			vr = v
		} else if v, ok := bc.pass.TypesInfo.Defs[e].(*types.Var); ok {
			vr = v
		}

		for _, prev := range bc.borrows {
			if prev.Var != nil {
				if vr != nil {
					if prev.Var == vr {
						return prev.OwnerName, prev.OwnerVar, prev.OwnerVal
					}
				} else if prev.Var.Name() == name {
					return prev.OwnerName, prev.OwnerVar, prev.OwnerVal
				}
			}
		}
		// Trace earlier pointer alias, sub-slice, or type-assertion assignments in AST across multiple hops:
		// e.g. p := &x; q := p; in := &o.In; t := s[1:]; p := i.(*Pair)
		if bc.fn.Syntax() != nil {
			astIdx := bc.ensureBorrowASTIndex()
			for range 8 {
				var orig aliasTarget
				var ok bool
				if vr != nil {
					orig, ok = astIdx.aliasByVar[vr]
				}
				if !ok {
					orig, ok = astIdx.aliasByName[name]
				}
				if !ok || orig.name == "" || (orig.name == name && orig.vr == vr) {
					break
				}
				name = orig.name
				if orig.vr != nil {
					vr = orig.vr
				}
			}
		}
		// 1. If variable identity is known, prefer address-taken allocation in basic blocks
		if vr != nil {
			if alloc := bc.ensureInstrIndex().allocByPos[vr.Pos()]; alloc != nil {
				return name, vr, alloc
			}
			for _, l := range bc.fn.Locals {
				if l.Pos() == vr.Pos() {
					return name, vr, l
				}
			}
			for _, p := range bc.fn.Params {
				if p.Pos() == vr.Pos() || (p.Object() != nil && p.Object() == vr) {
					return name, vr, p
				}
			}
		}

		// 2. Fallback to lexical name matching only when vr is nil
		for _, b := range bc.fn.Blocks {
			for _, ins := range b.Instrs {
				if alloc, ok := ins.(*ssa.Alloc); ok && alloc.Comment == name {
					return name, vr, alloc
				}
			}
		}
		for _, l := range bc.fn.Locals {
			if l.Comment == name {
				return name, vr, l
			}
		}
		for _, p := range bc.fn.Params {
			if p.Name() == name {
				return name, vr, p
			}
		}
		return name, vr, nil
	case *ast.SelectorExpr:
		return bc.resolveOwner(e.X)
	case *ast.IndexExpr:
		return bc.resolveOwner(e.X)
	}
	return "x", nil, nil
}

func (bc *borrowChecker) borrowArgSSAVal(expr ast.Expr) ssa.Value {
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	if !ok || bc.ix.BorrowAt(call.Pos()) == annot.BorrowNone {
		return nil
	}
	idx := bc.ensureInstrIndex()
	ssaCall := idx.callByPos[call.Lparen]
	if ssaCall == nil {
		ssaCall = idx.callByPos[call.Pos()]
	}
	if ssaCall != nil && len(ssaCall.Call.Args) > 0 {
		return ssaCall.Call.Args[0]
	}
	return nil
}

func (bc *borrowChecker) ensureInstrIndex() *instrIndex {
	if bc.insIdx != nil {
		return bc.insIdx
	}
	idx := &instrIndex{
		firstByLine: make(map[int]ssa.Instruction),
		lineOf:      make(map[ssa.Instruction]int),
		allocByPos:  make(map[token.Pos]*ssa.Alloc),
		callByPos:   make(map[token.Pos]*ssa.Call),
	}
	seenPos := make(map[token.Pos]bool)
	for _, b := range bc.fn.Blocks {
		for _, ins := range b.Instrs {
			insPos := ins.Pos()
			if insPos.IsValid() && !seenPos[insPos] {
				seenPos[insPos] = true
				idx.posEntries = append(idx.posEntries, posEntry{pos: insPos, ins: ins})
			}
			insLine := bc.pass.Fset.Position(insPos).Line
			idx.lineOf[ins] = insLine
			if _, ok := idx.firstByLine[insLine]; !ok {
				idx.firstByLine[insLine] = ins
				idx.lineEntries = append(idx.lineEntries, lineEntry{line: insLine, ins: ins})
			}
			if alloc, ok := ins.(*ssa.Alloc); ok {
				if _, exists := idx.allocByPos[insPos]; !exists {
					idx.allocByPos[insPos] = alloc
				}
			}
			if call, ok := ins.(*ssa.Call); ok && insPos.IsValid() {
				if _, exists := idx.callByPos[insPos]; !exists {
					idx.callByPos[insPos] = call
				}
			}
			if ret, ok := ins.(*ssa.Return); ok {
				idx.returnInstrs = append(idx.returnInstrs, ret)
			}
		}
	}
	slices.SortFunc(idx.posEntries, func(a, b posEntry) int {
		return cmp.Compare(a.pos, b.pos)
	})
	slices.SortFunc(idx.lineEntries, func(a, b lineEntry) int {
		return cmp.Compare(a.line, b.line)
	})
	bc.insIdx = idx
	return idx
}

func (bc *borrowChecker) findInstructionAtOrAfter(pos token.Pos) ssa.Instruction {
	idx := bc.ensureInstrIndex()
	if i, _ := slices.BinarySearchFunc(idx.posEntries, pos, func(e posEntry, target token.Pos) int {
		return cmp.Compare(e.pos, target)
	}); i < len(idx.posEntries) {
		return idx.posEntries[i].ins
	}
	line := bc.pass.Fset.Position(pos).Line
	if ins := idx.firstByLine[line]; ins != nil {
		return ins
	}
	if i, _ := slices.BinarySearchFunc(idx.lineEntries, line+1, func(e lineEntry, target int) int {
		return cmp.Compare(e.line, target)
	}); i < len(idx.lineEntries) {
		return idx.lineEntries[i].ins
	}
	if len(bc.fn.Blocks) > 0 && len(bc.fn.Blocks[0].Instrs) > 0 {
		return bc.fn.Blocks[0].Instrs[0]
	}
	return nil
}

func (bc *borrowChecker) varOfIdent(id *ast.Ident) *types.Var {
	if id == nil {
		return nil
	}
	if tv, ok := bc.pass.TypesInfo.Uses[id].(*types.Var); ok {
		return tv
	}
	if tv, ok := bc.pass.TypesInfo.Defs[id].(*types.Var); ok {
		return tv
	}
	return nil
}

func (bc *borrowChecker) ensureBorrowASTIndex() *borrowASTIndex {
	if bc.astIdx != nil {
		return bc.astIdx
	}
	idx := &borrowASTIndex{
		assignTargets:    make(map[*types.Var][]*types.Var),
		varAnyLine:       make(map[*types.Var]map[int]bool),
		varNonLhsUseLine: make(map[*types.Var]map[int]bool),
		aliasByVar:       make(map[*types.Var]aliasTarget),
		aliasByName:      make(map[string]aliasTarget),
	}
	syntax := bc.fn.Syntax()
	if syntax == nil {
		bc.astIdx = idx
		return idx
	}

	extractAliasBase := func(rhsExpr ast.Expr) *ast.Ident {
		rhsVal := ast.Unparen(rhsExpr)
		if call, ok := rhsVal.(*ast.CallExpr); ok && len(call.Args) > 0 {
			rhsVal = ast.Unparen(call.Args[0])
		}
		switch rv := rhsVal.(type) {
		case *ast.UnaryExpr:
			if rv.Op == token.AND {
				return baseIdent(rv.X)
			}
		case *ast.Ident:
			if tv := bc.pass.TypesInfo.TypeOf(rv); tv != nil {
				if _, isPtr := tv.Underlying().(*types.Pointer); isPtr {
					return rv
				}
			}
		case *ast.SliceExpr:
			return baseIdent(rv.X)
		case *ast.TypeAssertExpr:
			return baseIdent(rv.X)
		}
		return nil
	}
	recordAlias := func(lhsId *ast.Ident, lhsVar *types.Var, rhs ast.Expr) {
		baseId := extractAliasBase(rhs)
		if baseId == nil {
			return
		}
		tgt := aliasTarget{name: baseId.Name, vr: bc.varOfIdent(baseId)}
		if lhsVar != nil {
			if _, exists := idx.aliasByVar[lhsVar]; !exists {
				idx.aliasByVar[lhsVar] = tgt
			}
		}
		if lhsId != nil {
			if _, exists := idx.aliasByName[lhsId.Name]; !exists {
				idx.aliasByName[lhsId.Name] = tgt
			}
		}
	}

	type addrCopy struct {
		lhs, rhs *types.Var
	}
	type rawAssign struct {
		lhsVar    *types.Var
		lhsPtrVar *types.Var // non-nil when lhs is *ptrVar
		rhs       ast.Expr
	}

	addrOfVar := map[*types.Var]map[*types.Var]bool{}
	addAddr := func(ptr, target *types.Var) bool {
		if ptr == nil || target == nil {
			return false
		}
		m := addrOfVar[ptr]
		if m == nil {
			m = map[*types.Var]bool{}
			addrOfVar[ptr] = m
		}
		if m[target] {
			return false
		}
		m[target] = true
		return true
	}

	var addrCopies []addrCopy
	var rawAssigns []rawAssign
	lhsAssignIdents := make(map[*ast.Ident]bool)

	recordAddrBind := func(lhsVar *types.Var, rhs ast.Expr) {
		if lhsVar == nil || rhs == nil {
			return
		}
		switch r := ast.Unparen(rhs).(type) {
		case *ast.UnaryExpr:
			if r.Op == token.AND {
				if id, ok := ast.Unparen(r.X).(*ast.Ident); ok {
					addAddr(lhsVar, bc.varOfIdent(id))
				}
			}
		case *ast.Ident:
			if rv := bc.varOfIdent(r); rv != nil {
				addrCopies = append(addrCopies, addrCopy{lhs: lhsVar, rhs: rv})
			}
		}
	}

	// Single AST pass to collect address-of bindings, assignment records, alias targets, and ident lines.
	ast.Inspect(syntax, func(n ast.Node) bool {
		switch stmt := n.(type) {
		case *ast.AssignStmt:
			if stmt.Tok == token.ASSIGN || stmt.Tok == token.DEFINE {
				for _, lhs := range stmt.Lhs {
					if id, ok := ast.Unparen(lhs).(*ast.Ident); ok {
						lhsAssignIdents[id] = true
					}
				}
			}
			for i, rhs := range stmt.Rhs {
				if i >= len(stmt.Lhs) {
					continue
				}
				switch lhs := ast.Unparen(stmt.Lhs[i]).(type) {
				case *ast.Ident:
					lhsVar := bc.varOfIdent(lhs)
					recordAlias(lhs, lhsVar, rhs)
					recordAddrBind(lhsVar, rhs)
					if lhsVar != nil {
						rawAssigns = append(rawAssigns, rawAssign{lhsVar: lhsVar, rhs: rhs})
					}
				case *ast.StarExpr:
					if ptrId, ok := ast.Unparen(lhs.X).(*ast.Ident); ok {
						if ptrVar := bc.varOfIdent(ptrId); ptrVar != nil {
							rawAssigns = append(rawAssigns, rawAssign{lhsPtrVar: ptrVar, rhs: rhs})
						}
					}
				}
			}
		case *ast.DeclStmt:
			if gd, ok := stmt.Decl.(*ast.GenDecl); ok && gd.Tok == token.VAR {
				for _, spec := range gd.Specs {
					if vs, ok := spec.(*ast.ValueSpec); ok {
						for i, val := range vs.Values {
							if i >= len(vs.Names) {
								continue
							}
							lhsVar := bc.varOfIdent(vs.Names[i])
							recordAlias(vs.Names[i], lhsVar, val)
							recordAddrBind(lhsVar, val)
							if lhsVar != nil {
								rawAssigns = append(rawAssigns, rawAssign{lhsVar: lhsVar, rhs: val})
							}
						}
					}
				}
			}
		case *ast.Ident:
			var v *types.Var
			isUse := false
			if tv, ok := bc.pass.TypesInfo.Uses[stmt].(*types.Var); ok {
				v = tv
				isUse = true
			} else if tv, ok := bc.pass.TypesInfo.Defs[stmt].(*types.Var); ok {
				v = tv
			}
			if v != nil {
				line := bc.pass.Fset.Position(stmt.Pos()).Line
				anyMap := idx.varAnyLine[v]
				if anyMap == nil {
					anyMap = make(map[int]bool)
					idx.varAnyLine[v] = anyMap
				}
				anyMap[line] = true
				if isUse && !lhsAssignIdents[stmt] {
					useMap := idx.varNonLhsUseLine[v]
					if useMap == nil {
						useMap = make(map[int]bool)
						idx.varNonLhsUseLine[v] = useMap
					}
					useMap[line] = true
				}
			}
		}
		return true
	})

	// Close addrOfVar over pointer-variable copies.
	for changed := true; changed; {
		changed = false
		for _, cp := range addrCopies {
			for tgt := range addrOfVar[cp.rhs] {
				if addAddr(cp.lhs, tgt) {
					changed = true
				}
			}
		}
	}

	// Build directed dependency edges: rhsVar -> lhsTarget(s).
	for _, ra := range rawAssigns {
		var targets []*types.Var
		if ra.lhsVar != nil {
			targets = []*types.Var{ra.lhsVar}
		} else if ra.lhsPtrVar != nil {
			for tgt := range addrOfVar[ra.lhsPtrVar] {
				targets = append(targets, tgt)
			}
		}
		if len(targets) == 0 {
			continue
		}
		ast.Inspect(ra.rhs, func(sub ast.Node) bool {
			if id, ok := sub.(*ast.Ident); ok {
				if rv := bc.varOfIdent(id); rv != nil {
					idx.assignTargets[rv] = append(idx.assignTargets[rv], targets...)
				}
			}
			return true
		})
	}

	bc.astIdx = idx
	return idx
}

func (bc *borrowChecker) borrowTargetVars(b *Borrow) map[*types.Var]bool {
	targetVars := map[*types.Var]bool{}
	if b == nil || b.Var == nil {
		return targetVars
	}
	targetVars[b.Var] = true
	idx := bc.ensureBorrowASTIndex()
	queue := []*types.Var{b.Var}
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		for _, nxt := range idx.assignTargets[cur] {
			if !targetVars[nxt] {
				targetVars[nxt] = true
				queue = append(queue, nxt)
			}
		}
	}
	return targetVars
}

func (bc *borrowChecker) collectUses(b *Borrow) {
	syntax := bc.fn.Syntax()
	if syntax == nil || b.Var == nil {
		return
	}
	targetVars := bc.borrowTargetVars(b)
	b.targetVars = make([]*types.Var, 0, len(targetVars))
	for v := range targetVars {
		b.targetVars = append(b.targetVars, v)
	}
	b.isDeferred = bc.deferred[b.Var]
}

func (bc *borrowChecker) borrowUsedAt(b *Borrow, ins ssa.Instruction) bool {
	if b.Uses[ins] {
		return true
	}
	if b.isDeferred {
		if _, ok := ins.(*ssa.Return); ok {
			return true
		}
	}
	if len(b.targetVars) == 0 {
		return false
	}
	astIdx := bc.ensureBorrowASTIndex()
	insLine := bc.ensureInstrIndex().lineOf[ins]
	for _, v := range b.targetVars {
		if insLine >= b.Line && astIdx.varAnyLine[v][insLine] {
			return true
		}
		if astIdx.varNonLhsUseLine[v][insLine] {
			return true
		}
	}
	return false
}

// borrowRecreatedAtSite reports whether re-entering b.Site's block along a back-edge
// re-executes b's borrow creation before b.Site. When `b := &x` emits no SSA instruction on
// its own line, findInstructionAtOrAfter slides b.Site forward; if it slid across a `for`,
// `range`, or label header, re-entering that loop/label does NOT recreate b.
func (bc *borrowChecker) borrowRecreatedAtSite(b *Borrow) bool {
	if b == nil || b.Site == nil {
		return false
	}
	sitePos := b.Site.Pos()
	if _, isPhi := b.Site.(*ssa.Phi); isPhi && b.Site.Block() != nil {
		for _, ins := range b.Site.Block().Instrs {
			if _, ok := ins.(*ssa.Phi); !ok && ins.Pos().IsValid() {
				sitePos = ins.Pos()
				break
			}
		}
	}
	syntax := bc.fn.Syntax()
	if syntax == nil || !b.Pos.IsValid() || !sitePos.IsValid() {
		return false
	}
	crossedHeader := false
	ast.Inspect(syntax, func(n ast.Node) bool {
		if crossedHeader || n == nil {
			return false
		}
		if n != syntax {
			if _, isLit := n.(*ast.FuncLit); isLit {
				return false
			}
		}
		switch s := n.(type) {
		case *ast.ForStmt:
			if b.Pos < s.Pos() && s.Pos() <= sitePos {
				crossedHeader = true
				return false
			}
		case *ast.RangeStmt:
			if b.Pos < s.Pos() && s.Pos() <= sitePos {
				crossedHeader = true
				return false
			}
		case *ast.LabeledStmt:
			if b.Pos < s.Pos() && s.Pos() <= sitePos {
				crossedHeader = true
				return false
			}
		}
		return true
	})
	return !crossedHeader
}

// isBorrowActiveAt reports whether borrow b is active at (sitePos, t).
func (bc *borrowChecker) isBorrowActiveAt(b *Borrow, sitePos token.Pos, t ssa.Instruction) bool {
	if b == nil || t == nil || b.Site == nil {
		return false
	}
	if !bc.isReachable(b.Site, t) {
		return false
	}

	recreated := bc.borrowRecreatedAtSite(b)
	startBlock := t.Block()
	tIdx := ssautil.IndexIn(t)

	// Check remaining instructions in startBlock (stopping if b is recreated before any use;
	// when sitePos < b.Pos and t slid forward onto b.Site, b is recreated before b.Site executes).
	for i := tIdx; i < len(startBlock.Instrs); i++ {
		ins := startBlock.Instrs[i]
		if (i > tIdx || (sitePos.IsValid() && sitePos < b.Pos)) && ins == b.Site && recreated {
			return false
		}
		if bc.borrowUsedAt(b, ins) {
			return true
		}
	}

	// BFS across successor basic blocks (including cyclic paths back into startBlock).
	visited := map[*ssa.BasicBlock]bool{}
	queue := append([]*ssa.BasicBlock(nil), startBlock.Succs...)
	for len(queue) > 0 {
		blk := queue[0]
		queue = queue[1:]
		if visited[blk] {
			continue
		}
		visited[blk] = true

		killed := false
		for _, ins := range blk.Instrs {
			if ins == b.Site && recreated {
				killed = true
				break
			}
			if bc.borrowUsedAt(b, ins) {
				return true
			}
			if ins == t {
				killed = true
				break
			}
		}
		if !killed {
			queue = append(queue, blk.Succs...)
		}
	}

	return false
}

func (bc *borrowChecker) isReachable(from, to ssa.Instruction) bool {
	if from == nil || to == nil || from.Block() == nil || to.Block() == nil {
		return false
	}
	if from.Block() == to.Block() && ssautil.IndexIn(to) >= ssautil.IndexIn(from) {
		return true
	}
	visited := map[*ssa.BasicBlock]bool{}
	queue := append([]*ssa.BasicBlock(nil), from.Block().Succs...)
	for len(queue) > 0 {
		blk := queue[0]
		queue = queue[1:]
		if blk == to.Block() {
			return true
		}
		if visited[blk] {
			continue
		}
		visited[blk] = true
		queue = append(queue, blk.Succs...)
	}
	return false
}

func (bc *borrowChecker) mayExecuteAfterBorrow(brw *Borrow, sitePos token.Pos, ins ssa.Instruction) bool {
	if brw == nil {
		return false
	}
	if sitePos > brw.Pos {
		return true
	}
	if sitePos == brw.Pos || brw.Site == nil || ins == nil || brw.Site.Block() == nil || ins.Block() == nil {
		return false
	}
	visited := map[*ssa.BasicBlock]bool{}
	queue := append([]*ssa.BasicBlock(nil), brw.Site.Block().Succs...)
	for len(queue) > 0 {
		blk := queue[0]
		queue = queue[1:]
		if blk == ins.Block() {
			return true
		}
		if visited[blk] {
			continue
		}
		visited[blk] = true
		queue = append(queue, blk.Succs...)
	}
	return false
}

// Pass A: Conflicting Borrow Check (BORROW002)
func (bc *borrowChecker) checkConflictingBorrows() {
	if len(bc.borrows) < 2 {
		return
	}
	byOwnerVar := make(map[*types.Var][]int, len(bc.borrows))
	byOwnerNode := make(map[*alias.Node[struct{}]][]int, len(bc.borrows))
	var noOwnerVar []int
	for idx, b := range bc.borrows {
		if b.OwnerVar != nil {
			byOwnerVar[b.OwnerVar] = append(byOwnerVar[b.OwnerVar], idx)
		} else {
			noOwnerVar = append(noOwnerVar, idx)
		}
		if b.OwnerNode != nil {
			root := b.OwnerNode.Find()
			byOwnerNode[root] = append(byOwnerNode[root], idx)
		}
	}
	seenPair := map[[2]int]bool{}
	checkPair := func(i, j int) {
		if i == j {
			return
		}
		pair := [2]int{min(i, j), max(i, j)}
		if seenPair[pair] {
			return
		}
		b2 := bc.borrows[i]
		b1 := bc.borrows[j]
		if !bc.mayExecuteAfterBorrow(b1, b2.Pos, b2.Site) {
			return
		}

		// Check if both borrows target the same owner
		sameOwner := false
		if b1.OwnerVar != nil && b2.OwnerVar != nil && b1.OwnerVar == b2.OwnerVar {
			sameOwner = true
		} else if !isDistinctBorrowRoot(b1, b2) &&
			b1.OwnerNode != nil && b2.OwnerNode != nil && b1.OwnerNode.Find() == b2.OwnerNode.Find() {
			sameOwner = true
		} else if b1.OwnerVal != nil && b2.OwnerVal != nil && b1.OwnerVal == b2.OwnerVal {
			sameOwner = true
		} else if (b1.OwnerVar == nil || b2.OwnerVar == nil) && b1.OwnerName != "" && b1.OwnerName == b2.OwnerName {
			sameOwner = true
		}

		if !sameOwner {
			return
		}

		// Check if b1 is active at b2's creation site
		if !bc.isBorrowActiveAt(b1, b2.Pos, b2.Site) {
			return
		}
		seenPair[pair] = true

		// Conflict rules:
		var msg string
		switch {
		case b1.Kind == annot.BorrowMut && b2.Kind == annot.BorrowMut:
			msg = fmt.Sprintf("cannot borrow '%s' as mutable more than once at a time: already borrowed as mutable at line %d",
				b2.OwnerName, b1.Line)
		case b1.Kind == annot.BorrowRob && b2.Kind == annot.BorrowMut:
			msg = fmt.Sprintf("cannot borrow '%s' as mutable because it is also borrowed as read-only at line %d",
				b2.OwnerName, b1.Line)
		case b1.Kind == annot.BorrowMut && b2.Kind == annot.BorrowRob:
			msg = fmt.Sprintf("cannot borrow '%s' as read-only because it is also borrowed as mutable at line %d",
				b2.OwnerName, b1.Line)
		default:
			return
		}
		// An escape hatch on either borrow site mutes the conflict. Both are asked through Mute, so
		// each hatch that covers a site is recorded as used and is not reported as stale.
		if m1, m2 := bc.ix.Mute(b1.Pos), bc.ix.Mute(b2.Pos); m1 || m2 {
			return
		}
		bc.report(b2.Pos, ConflictingBorrow, msg)
	}
	for i, b2 := range bc.borrows {
		if b2.OwnerVar != nil {
			for _, j := range byOwnerVar[b2.OwnerVar] {
				checkPair(i, j)
			}
			if b2.OwnerNode != nil {
				for _, j := range byOwnerNode[b2.OwnerNode.Find()] {
					checkPair(i, j)
				}
			}
			for _, j := range noOwnerVar {
				checkPair(i, j)
			}
		} else {
			for j := range bc.borrows {
				checkPair(i, j)
			}
		}
	}
}

// Pass B: Owner Invalidation Check (BORROW003)
func (bc *borrowChecker) checkOwnerMutation() {
	syntax := bc.fn.Syntax()
	if syntax == nil {
		return
	}

	// Map pre-existing pointer aliases (p := &x) to the owner variable they point to.
	ptrAliasOf := make(map[*types.Var]*types.Var)
	recordPtrAlias := func(lhsVar *types.Var, rhs ast.Expr) {
		if lhsVar == nil || rhs == nil {
			return
		}
		for _, brw := range bc.borrows {
			if brw.Var == lhsVar {
				return
			}
		}
		switch r := ast.Unparen(rhs).(type) {
		case *ast.UnaryExpr:
			if r.Op == token.AND {
				if id := baseIdent(r.X); id != nil {
					if ov, ok := bc.pass.TypesInfo.Uses[id].(*types.Var); ok && ov != nil {
						ptrAliasOf[lhsVar] = ov
					} else if ov, ok := bc.pass.TypesInfo.Defs[id].(*types.Var); ok && ov != nil {
						ptrAliasOf[lhsVar] = ov
					}
				}
			}
		case *ast.Ident:
			if pv, ok := bc.pass.TypesInfo.Uses[r].(*types.Var); ok && pv != nil {
				if ov := ptrAliasOf[pv]; ov != nil {
					ptrAliasOf[lhsVar] = ov
				}
			}
		}
	}
	ast.Inspect(syntax, func(n ast.Node) bool {
		switch stmt := n.(type) {
		case *ast.AssignStmt:
			for i, rhs := range stmt.Rhs {
				if i < len(stmt.Lhs) {
					if id, ok := ast.Unparen(stmt.Lhs[i]).(*ast.Ident); ok {
						var v *types.Var
						if tv, ok := bc.pass.TypesInfo.Defs[id].(*types.Var); ok {
							v = tv
						} else if tv, ok := bc.pass.TypesInfo.Uses[id].(*types.Var); ok {
							v = tv
						}
						recordPtrAlias(v, rhs)
					}
				}
			}
		case *ast.ValueSpec:
			for i, val := range stmt.Values {
				if i < len(stmt.Names) {
					if v, ok := bc.pass.TypesInfo.Defs[stmt.Names[i]].(*types.Var); ok {
						recordPtrAlias(v, val)
					}
				}
			}
		}
		return true
	})

	// Map local closure variables (mutator := func() { x = 99 } or h := hook{f: func() { x = 99 }}) to the variables they mutate.
	closureMutates := make(map[*types.Var][]*types.Var)
	extractMutatedVars := func(body ast.Node) []*types.Var {
		if body == nil {
			return nil
		}
		var out []*types.Var
		addMutVar := func(expr ast.Expr) {
			u := ast.Unparen(expr)
			_, isStar := u.(*ast.StarExpr)
			id := baseIdent(u)
			if id == nil && isStar {
				id = baseIdent(u.(*ast.StarExpr).X)
			}
			if id == nil {
				return
			}
			if mv, ok := bc.pass.TypesInfo.Uses[id].(*types.Var); ok && mv != nil {
				if isStar {
					if ptrAliasOf[mv] != nil {
						out = append(out, ptrAliasOf[mv])
					}
				} else {
					out = append(out, mv)
				}
			}
		}
		ast.Inspect(body, func(sub ast.Node) bool {
			switch st := sub.(type) {
			case *ast.AssignStmt:
				for _, l := range st.Lhs {
					addMutVar(l)
				}
			case *ast.IncDecStmt:
				addMutVar(st.X)
			case *ast.CallExpr:
				if funId, ok := ast.Unparen(st.Fun).(*ast.Ident); ok && len(st.Args) > 0 {
					switch funId.Name {
					case "clear", "copy", "delete", "append":
						addMutVar(st.Args[0])
					}
				}
			}
			return true
		})
		return out
	}
	recordClosureExpr := func(lhsVar *types.Var, rhs ast.Expr) {
		if lhsVar == nil || rhs == nil {
			return
		}
		ast.Inspect(rhs, func(sub ast.Node) bool {
			if fl, ok := sub.(*ast.FuncLit); ok && fl.Body != nil {
				closureMutates[lhsVar] = append(closureMutates[lhsVar], extractMutatedVars(fl.Body)...)
			}
			return true
		})
	}
	ast.Inspect(syntax, func(n ast.Node) bool {
		switch stmt := n.(type) {
		case *ast.AssignStmt:
			for i, rhs := range stmt.Rhs {
				if i < len(stmt.Lhs) {
					if id := baseIdent(stmt.Lhs[i]); id != nil {
						var v *types.Var
						if tv, ok := bc.pass.TypesInfo.Defs[id].(*types.Var); ok {
							v = tv
						} else if tv, ok := bc.pass.TypesInfo.Uses[id].(*types.Var); ok {
							v = tv
						}
						recordClosureExpr(v, rhs)
					}
				}
			}
		case *ast.ValueSpec:
			for i, val := range stmt.Values {
				if i < len(stmt.Names) {
					if v, ok := bc.pass.TypesInfo.Defs[stmt.Names[i]].(*types.Var); ok {
						recordClosureExpr(v, val)
					}
				}
			}
		}
		return true
	})

	// Track address-of expressions (&x) that are passed to read-only (rob) parameters
	robArgExprs := make(map[*ast.UnaryExpr]bool)
	ast.Inspect(syntax, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if funType := bc.pass.TypesInfo.TypeOf(call.Fun); funType != nil {
			if sig, ok := funType.Underlying().(*types.Signature); ok && sig.Params() != nil {
				for idx, arg := range call.Args {
					if idx < sig.Params().Len() {
						pVar := sig.Params().At(idx)
						if bc.ix.IsRob(pVar) {
							if ue, ok := ast.Unparen(arg).(*ast.UnaryExpr); ok && ue.Op == token.AND {
								robArgExprs[ue] = true
							}
						}
					}
				}
			}
		}
		return true
	})

	// Index borrows by variable/owner so AssignStmt does not scan all borrows on every assignment.
	borrowsByVar := make(map[*types.Var][]*Borrow, len(bc.borrows))
	borrowsByOwnerVar := make(map[*types.Var][]*Borrow, len(bc.borrows))
	borrowsByOwnerNameNoVar := make(map[string][]*Borrow)
	for _, brw := range bc.borrows {
		if brw.Var != nil {
			borrowsByVar[brw.Var] = append(borrowsByVar[brw.Var], brw)
		}
		if brw.OwnerVar != nil {
			borrowsByOwnerVar[brw.OwnerVar] = append(borrowsByOwnerVar[brw.OwnerVar], brw)
		} else if brw.OwnerName != "" {
			borrowsByOwnerNameNoVar[brw.OwnerName] = append(borrowsByOwnerNameNoVar[brw.OwnerName], brw)
		}
	}

	// 1. Direct Owner Assignment, IncDec, Builtin Mutation, Closure Call, Move, and Unannotated Address-Take in AST
	ast.Inspect(syntax, func(n ast.Node) bool {
		switch stmt := n.(type) {
		case *ast.AssignStmt:
			for _, lhs := range stmt.Lhs {
				id := baseIdent(lhs)
				_, isStar := ast.Unparen(lhs).(*ast.StarExpr)
				if id == nil && isStar {
					id = baseIdent(ast.Unparen(lhs).(*ast.StarExpr).X)
				}
				if id == nil {
					continue
				}
				var assignedVar *types.Var
				isDef := false
				if v, ok := bc.pass.TypesInfo.Defs[id].(*types.Var); ok {
					assignedVar = v
					isDef = true
				} else if v, ok := bc.pass.TypesInfo.Uses[id].(*types.Var); ok {
					assignedVar = v
				}
				name := id.Name
				var candidates []*Borrow
				if assignedVar != nil {
					candidates = append(candidates, borrowsByVar[assignedVar]...)
					if !isStar {
						candidates = append(candidates, borrowsByOwnerVar[assignedVar]...)
					} else if target := ptrAliasOf[assignedVar]; target != nil {
						candidates = append(candidates, borrowsByOwnerVar[target]...)
					}
				}
				if !isStar {
					candidates = append(candidates, borrowsByOwnerNameNoVar[name]...)
				}
				if len(candidates) == 0 {
					continue
				}
				ins := bc.findInstructionAtOrAfter(lhs.Pos())
				for _, brw := range candidates {
					if assignedVar != nil && brw.Var == assignedVar {
						if brw.Kind == annot.BorrowRob {
							_, isStar := ast.Unparen(lhs).(*ast.StarExpr)
							_, isSel := ast.Unparen(lhs).(*ast.SelectorExpr)
							_, isIdx := ast.Unparen(lhs).(*ast.IndexExpr)
							if (isStar || isSel || isIdx) && bc.mayExecuteAfterBorrow(brw, id.Pos(), ins) {
								bc.report(id.Pos(), OwnerInvalidation, fmt.Sprintf(
									"cannot assign through read-only borrow '%s' (borrowed at line %d)",
									id.Name, brw.Line))
							}
						}
						continue
					}
					isOwner := false
					_, isStar := ast.Unparen(lhs).(*ast.StarExpr)
					if brw.OwnerVar != nil && assignedVar != nil {
						if !isStar && brw.OwnerVar == assignedVar {
							if isDef {
								continue
							}
							isOwner = true
						} else if isStar && ptrAliasOf[assignedVar] == brw.OwnerVar && assignedVar.Pos() < brw.Pos {
							isOwner = true
						}
					} else if !isStar && brw.OwnerName == name {
						isOwner = true
					}
					if isOwner && bc.mayExecuteAfterBorrow(brw, id.Pos(), ins) && bc.isBorrowActiveAt(brw, id.Pos(), ins) {
						bc.report(id.Pos(), OwnerInvalidation, fmt.Sprintf(
							"cannot assign to '%s' because it is borrowed at line %d",
							brw.OwnerName, brw.Line))
					}
				}
			}
		case *ast.IncDecStmt:
			id := baseIdent(stmt.X)
			_, isStar := ast.Unparen(stmt.X).(*ast.StarExpr)
			_, isSel := ast.Unparen(stmt.X).(*ast.SelectorExpr)
			_, isIdx := ast.Unparen(stmt.X).(*ast.IndexExpr)
			if id == nil && isStar {
				id = baseIdent(ast.Unparen(stmt.X).(*ast.StarExpr).X)
			}
			if id == nil {
				break
			}
			var assignedVar *types.Var
			if v, ok := bc.pass.TypesInfo.Defs[id].(*types.Var); ok {
				assignedVar = v
			} else if v, ok := bc.pass.TypesInfo.Uses[id].(*types.Var); ok {
				assignedVar = v
			}
			name := id.Name
			ins := bc.findInstructionAtOrAfter(stmt.Pos())
			for _, brw := range bc.borrows {
				if assignedVar != nil && brw.Var == assignedVar {
					if brw.Kind == annot.BorrowRob && (isStar || isSel || isIdx) && bc.mayExecuteAfterBorrow(brw, id.Pos(), ins) {
						bc.report(id.Pos(), OwnerInvalidation, fmt.Sprintf(
							"cannot assign through read-only borrow '%s' (borrowed at line %d)",
							id.Name, brw.Line))
					}
					continue
				}
				isOwner := false
				if brw.OwnerVar != nil && assignedVar != nil {
					if !isStar && brw.OwnerVar == assignedVar {
						isOwner = true
					} else if isStar && ptrAliasOf[assignedVar] == brw.OwnerVar && assignedVar.Pos() < brw.Pos {
						isOwner = true
					}
				} else if !isStar && brw.OwnerName == name {
					isOwner = true
				}
				if isOwner && bc.mayExecuteAfterBorrow(brw, id.Pos(), ins) && bc.isBorrowActiveAt(brw, id.Pos(), ins) {
					bc.report(id.Pos(), OwnerInvalidation, fmt.Sprintf(
						"cannot assign to '%s' because it is borrowed at line %d",
						brw.OwnerName, brw.Line))
				}
			}
		case *ast.RangeStmt:
			if stmt.Tok == token.ASSIGN {
				for _, rExpr := range []ast.Expr{stmt.Key, stmt.Value} {
					if rExpr == nil {
						continue
					}
					id := baseIdent(rExpr)
					if id == nil {
						continue
					}
					var assignedVar *types.Var
					if v, ok := bc.pass.TypesInfo.Defs[id].(*types.Var); ok {
						assignedVar = v
					} else if v, ok := bc.pass.TypesInfo.Uses[id].(*types.Var); ok {
						assignedVar = v
					}
					ins := bc.findInstructionAtOrAfter(rExpr.Pos())
					for _, brw := range bc.borrows {
						if assignedVar != nil && brw.OwnerVar == assignedVar && bc.mayExecuteAfterBorrow(brw, id.Pos(), ins) && bc.isBorrowActiveAt(brw, id.Pos(), ins) {
							bc.report(id.Pos(), OwnerInvalidation, fmt.Sprintf(
								"cannot assign to '%s' because it is borrowed at line %d",
								brw.OwnerName, brw.Line))
						}
					}
				}
			}
		case *ast.CallExpr:
			ins := bc.findInstructionAtOrAfter(stmt.Pos())
			// A. Built-in slice/map mutation: clear(s), copy(s, src), delete(m, k), append(s[:1], v)
			if funId, ok := ast.Unparen(stmt.Fun).(*ast.Ident); ok {
				switch funId.Name {
				case "clear", "copy", "delete", "append":
					if len(stmt.Args) > 0 {
						// For append, skip if the first arg is not a slice expression (e.g. s = append(s, v) is handled by AssignStmt on s).
						if funId.Name == "append" {
							if _, isSliceExpr := ast.Unparen(stmt.Args[0]).(*ast.SliceExpr); !isSliceExpr {
								break
							}
						}
						if argId := baseIdent(stmt.Args[0]); argId != nil {
							var argVar *types.Var
							if v, ok := bc.pass.TypesInfo.Uses[argId].(*types.Var); ok {
								argVar = v
							} else if v, ok := bc.pass.TypesInfo.Defs[argId].(*types.Var); ok {
								argVar = v
							}
							for _, brw := range bc.borrows {
								isOwner := false
								if brw.OwnerVar != nil && argVar != nil {
									isOwner = (brw.OwnerVar == argVar)
								} else if brw.OwnerName == argId.Name {
									isOwner = true
								}
								if isOwner && bc.mayExecuteAfterBorrow(brw, stmt.Pos(), ins) && bc.isBorrowActiveAt(brw, stmt.Pos(), ins) {
									bc.report(stmt.Pos(), OwnerInvalidation, fmt.Sprintf(
										"cannot mutate '%s' via %s() because it is borrowed at line %d",
										brw.OwnerName, funId.Name, brw.Line))
								}
							}
						}
					}
				}
			}
			// B. Call to or passing of a pre-defined mutating closure: mutator(), h.f(), runIt(mutator)
			checkClosureVar := func(cId *ast.Ident) {
				if cId == nil {
					return
				}
				if cVar, ok := bc.pass.TypesInfo.Uses[cId].(*types.Var); ok && cVar != nil {
					if mutatedVars := closureMutates[cVar]; len(mutatedVars) > 0 {
						for _, mv := range mutatedVars {
							for _, brw := range bc.borrows {
								if brw.OwnerVar == mv && bc.mayExecuteAfterBorrow(brw, stmt.Pos(), ins) && bc.isBorrowActiveAt(brw, stmt.Pos(), ins) {
									bc.report(stmt.Pos(), OwnerInvalidation, fmt.Sprintf(
										"cannot assign to '%s' (via closure '%s') because it is borrowed at line %d",
										brw.OwnerName, cId.Name, brw.Line))
								}
							}
						}
					}
				}
			}
			checkClosureVar(baseIdent(stmt.Fun))
			for _, arg := range stmt.Args {
				if argId, ok := ast.Unparen(arg).(*ast.Ident); ok {
					checkClosureVar(argId)
				}
			}
			// B2. Passing borrowed owner to an //gosree:iso parameter or passing pre-existing pointer alias to a non-rob function
			if bc.ix.BorrowAt(stmt.Pos()) == annot.BorrowNone {
				if funType := bc.pass.TypesInfo.TypeOf(stmt.Fun); funType != nil {
					if sig, ok := funType.Underlying().(*types.Signature); ok && sig.Params() != nil {
						for idx, arg := range stmt.Args {
							if idx >= sig.Params().Len() {
								break
							}
							pVar := sig.Params().At(idx)
							argId := baseIdent(arg)
							if argId == nil {
								continue
							}
							var argVar *types.Var
							if v, ok := bc.pass.TypesInfo.Uses[argId].(*types.Var); ok {
								argVar = v
							} else if v, ok := bc.pass.TypesInfo.Defs[argId].(*types.Var); ok {
								argVar = v
							}
							if argVar == nil {
								continue
							}
							if bc.ix.IsIso(pVar) {
								for _, brw := range bc.borrows {
									if brw.Var == argVar {
										continue
									}
									if brw.OwnerVar == argVar && bc.mayExecuteAfterBorrow(brw, stmt.Pos(), ins) && bc.isBorrowActiveAt(brw, stmt.Pos(), ins) {
										bc.report(stmt.Pos(), OwnerInvalidation, fmt.Sprintf(
											"cannot move '%s' because it is borrowed at line %d",
											brw.OwnerName, brw.Line))
									}
								}
							} else if _, isIdent := ast.Unparen(arg).(*ast.Ident); isIdent && !bc.ix.IsRob(pVar) && !bc.ix.IsMub(pVar) {
								if ownerOfAlias := ptrAliasOf[argVar]; ownerOfAlias != nil {
									for _, brw := range bc.borrows {
										if brw.Var == argVar {
											continue
										}
										if brw.OwnerVar == ownerOfAlias && argVar.Pos() < brw.Pos && bc.mayExecuteAfterBorrow(brw, stmt.Pos(), ins) && bc.isBorrowActiveAt(brw, stmt.Pos(), ins) {
											bc.report(stmt.Pos(), OwnerInvalidation, fmt.Sprintf(
												"cannot borrow or take address of '%s' while it is borrowed at line %d",
												brw.OwnerName, brw.Line))
										}
									}
								}
								for _, brw := range bc.borrows {
									if brw.Var == argVar && brw.Kind == annot.BorrowRob && bc.mayExecuteAfterBorrow(brw, stmt.Pos(), ins) {
										if funId, ok := ast.Unparen(stmt.Fun).(*ast.Ident); ok {
											if fnObj, ok := bc.pass.TypesInfo.Uses[funId].(*types.Func); ok && bc.ssa != nil && bc.ssa.Pkg != nil && bc.ssa.Pkg.Prog != nil {
												if callee := bc.ssa.Pkg.Prog.FuncValue(fnObj); calleeMutatesParam(callee, idx) {
													bc.report(stmt.Pos(), OwnerInvalidation, fmt.Sprintf(
														"cannot assign through read-only borrow '%s' (borrowed at line %d)",
														argId.Name, brw.Line))
												}
											}
										}
									}
								}
							}
						}
					}
				}
			}
			// C. cap.Move(x) while x is borrowed
			if sel, ok := ast.Unparen(stmt.Fun).(*ast.SelectorExpr); ok && sel.Sel.Name == "Move" && len(stmt.Args) == 1 {
				if xId, ok := ast.Unparen(sel.X).(*ast.Ident); ok && xId.Name == "cap" {
					if argId := baseIdent(stmt.Args[0]); argId != nil {
						var argVar *types.Var
						if v, ok := bc.pass.TypesInfo.Uses[argId].(*types.Var); ok {
							argVar = v
						} else if v, ok := bc.pass.TypesInfo.Defs[argId].(*types.Var); ok {
							argVar = v
						}
						for _, brw := range bc.borrows {
							if argVar != nil && brw.Var == argVar {
								continue
							}
							isOwner := false
							if brw.OwnerVar != nil && argVar != nil {
								isOwner = (brw.OwnerVar == argVar)
							} else if brw.OwnerName == argId.Name {
								isOwner = true
							}
							if isOwner && bc.mayExecuteAfterBorrow(brw, stmt.Pos(), ins) && bc.isBorrowActiveAt(brw, stmt.Pos(), ins) {
								bc.report(stmt.Pos(), OwnerInvalidation, fmt.Sprintf(
									"cannot move '%s' because it is borrowed at line %d",
									brw.OwnerName, brw.Line))
							}
						}
					}
				}
			}
			// E. Implicit address-taking pointer-receiver method call on borrowed value owner: c.Inc()
			if sel, ok := ast.Unparen(stmt.Fun).(*ast.SelectorExpr); ok {
				if selection, ok := bc.pass.TypesInfo.Selections[sel]; ok && selection.Kind() == types.MethodVal {
					if fnObj, ok := selection.Obj().(*types.Func); ok && fnObj.Signature() != nil && fnObj.Signature().Recv() != nil {
						recvVar := fnObj.Signature().Recv()
						_, recvIsPtr := recvVar.Type().Underlying().(*types.Pointer)
						xType := bc.pass.TypesInfo.TypeOf(sel.X)
						_, xIsPtr := xType.Underlying().(*types.Pointer)
						if recvIsPtr && !xIsPtr && !bc.ix.IsRob(recvVar) {
							if recvId := baseIdent(sel.X); recvId != nil {
								var targetVar *types.Var
								if v, ok := bc.pass.TypesInfo.Uses[recvId].(*types.Var); ok {
									targetVar = v
								} else if v, ok := bc.pass.TypesInfo.Defs[recvId].(*types.Var); ok {
									targetVar = v
								}
								for _, brw := range bc.borrows {
									if targetVar != nil && brw.Var == targetVar {
										continue
									}
									isOwner := false
									if brw.OwnerVar != nil && targetVar != nil {
										isOwner = (brw.OwnerVar == targetVar)
									} else if brw.OwnerName == recvId.Name {
										isOwner = true
									}
									if isOwner && bc.mayExecuteAfterBorrow(brw, stmt.Pos(), ins) && bc.isBorrowActiveAt(brw, stmt.Pos(), ins) {
										bc.report(stmt.Pos(), OwnerInvalidation, fmt.Sprintf(
											"cannot call pointer-receiver method '%s' on '%s' while it is borrowed at line %d",
											sel.Sel.Name, brw.OwnerName, brw.Line))
									}
								}
							}
						}
					}
				}
			}
		case *ast.UnaryExpr:
			if stmt.Op == token.AND {
				// Skip if this &expr is itself an annotated or registered borrow site
				if bc.registeredBorrowExprs[stmt] || bc.ix.BorrowAt(stmt.Pos()) != annot.BorrowNone || bc.ix.BorrowAt(stmt.OpPos) != annot.BorrowNone {
					break
				}
				id := baseIdent(stmt.X)
				if id == nil {
					break
				}
				var targetVar *types.Var
				if v, ok := bc.pass.TypesInfo.Uses[id].(*types.Var); ok {
					targetVar = v
				} else if v, ok := bc.pass.TypesInfo.Defs[id].(*types.Var); ok {
					targetVar = v
				}
				ins := bc.findInstructionAtOrAfter(stmt.Pos())
				for _, brw := range bc.borrows {
					if targetVar != nil && brw.Var == targetVar {
						continue
					}
					if brw.Kind == annot.BorrowRob && robArgExprs[stmt] {
						continue
					}
					isOwner := false
					if brw.OwnerVar != nil && targetVar != nil {
						isOwner = (brw.OwnerVar == targetVar)
					} else if brw.OwnerName == id.Name {
						isOwner = true
					}
					if isOwner && bc.mayExecuteAfterBorrow(brw, stmt.Pos(), ins) && bc.isBorrowActiveAt(brw, stmt.Pos(), ins) {
						bc.report(stmt.Pos(), OwnerInvalidation, fmt.Sprintf(
							"cannot borrow or take address of '%s' while it is borrowed at line %d",
							brw.OwnerName, brw.Line))
					}
				}
			}
		}
		return true
	})

	// 2. Channel Send of Owner Allocation: ch <- x, ch <- pt.X, ch <- arr[0]
	for _, b := range bc.fn.Blocks {
		for _, ins := range b.Instrs {
			send, ok := ins.(*ssa.Send)
			if !ok {
				continue
			}
			// If what is being sent is a borrow variable, skip (handled as BORROW001 storage violation)
			line := bc.pass.Fset.Position(send.Pos()).Line
			isBorrowSend := false
			for _, brw := range bc.borrows {
				if brw.Val != nil && send.X == brw.Val {
					isBorrowSend = true
					break
				}
				if brw.Var != nil && syntax != nil {
					ast.Inspect(syntax, func(n ast.Node) bool {
						if snd, ok := n.(*ast.SendStmt); ok && bc.pass.Fset.Position(snd.Pos()).Line == line {
							if id := baseIdent(snd.Value); id != nil {
								if v, ok := bc.pass.TypesInfo.Uses[id].(*types.Var); ok && v == brw.Var {
									isBorrowSend = true
									return false
								}
								if v, ok := bc.pass.TypesInfo.Defs[id].(*types.Var); ok && v == brw.Var {
									isBorrowSend = true
									return false
								}
							}
						}
						return true
					})
				}
				if isBorrowSend {
					break
				}
			}
			if isBorrowSend {
				continue
			}
			for _, brw := range bc.borrows {
				isOwnerSend := false
				if brw.OwnerVal != nil && (send.X == brw.OwnerVal || bc.isValOf(send.X, brw.OwnerVal)) {
					isOwnerSend = true
				}
				if !isOwnerSend {
					if alloc := baseAlloc(send.X); alloc != nil {
						if brw.OwnerVal != nil {
							if alloc == brw.OwnerVal {
								isOwnerSend = true
							}
						} else if brw.OwnerVar == nil && alloc.Comment == brw.OwnerName {
							isOwnerSend = true
						}
					}
				}
				if !isOwnerSend && syntax != nil {
					ast.Inspect(syntax, func(n ast.Node) bool {
						if snd, ok := n.(*ast.SendStmt); ok && bc.pass.Fset.Position(snd.Pos()).Line == line {
							if id := baseIdent(snd.Value); id != nil {
								if brw.OwnerVar != nil {
									if v, ok := bc.pass.TypesInfo.Uses[id].(*types.Var); ok && v == brw.OwnerVar {
										isOwnerSend = true
										return false
									}
									if v, ok := bc.pass.TypesInfo.Defs[id].(*types.Var); ok && v == brw.OwnerVar {
										isOwnerSend = true
										return false
									}
								}
							}
						}
						return true
					})
				}
				if isOwnerSend && bc.mayExecuteAfterBorrow(brw, send.Pos(), ins) && bc.isBorrowActiveAt(brw, send.Pos(), ins) {
					bc.report(send.Pos(), OwnerInvalidation, fmt.Sprintf(
						"cannot move '%s' because it is borrowed at line %d",
						brw.OwnerName, brw.Line))
				}
			}
		}
	}
}

func (bc *borrowChecker) isValOf(v, owner ssa.Value) bool {
	if v == owner {
		return true
	}
	if un, ok := v.(*ssa.UnOp); ok && un.Op == token.MUL {
		return un.X == owner
	}
	return false
}

// Pass C: Dangling Local Stack Return Check (BORROW004)
func (bc *borrowChecker) checkDanglingReturn() {
	type pendingReturn struct {
		origin  *ssa.Alloc
		isField bool
	}
	reportedOrigins := map[*ssa.Alloc]bool{}
	var unpositioned []pendingReturn

	emit := func(pos token.Pos, origin *ssa.Alloc, isField bool) {
		if isField {
			bc.report(pos, DanglingReturn,
				"cannot return reference to local stack variable")
		} else {
			bc.report(pos, DanglingReturn, fmt.Sprintf(
				"cannot return reference to local stack variable '%s'",
				origin.Comment))
		}
	}

	for _, b := range bc.fn.Blocks {
		for _, ins := range b.Instrs {
			ret, ok := ins.(*ssa.Return)
			if !ok {
				continue
			}
			for _, r := range ret.Results {
				// Only pointer-typed return values can return a reference to stack memory
				if _, ok := r.Type().Underlying().(*types.Pointer); !ok {
					continue
				}
				origin := baseAlloc(r)
				if origin == nil || origin.Block().Parent() != bc.fn || !isStackVarAlloc(origin) {
					continue
				}
				_, isField := r.(*ssa.FieldAddr)
				if ret.Pos().IsValid() {
					reportedOrigins[origin] = true
					emit(ret.Pos(), origin, isField)
				} else {
					unpositioned = append(unpositioned, pendingReturn{origin: origin, isField: isField})
				}
			}
		}
	}

	for _, p := range unpositioned {
		if reportedOrigins[p.origin] {
			continue
		}
		reportedOrigins[p.origin] = true
		emit(bc.fallbackReturnPos(p.origin), p.origin, p.isField)
	}
}

func (bc *borrowChecker) fallbackReturnPos(origin *ssa.Alloc) token.Pos {
	for _, blk := range bc.fn.Blocks {
		for _, ins := range blk.Instrs {
			st, ok := ins.(*ssa.Store)
			if !ok || !st.Pos().IsValid() {
				continue
			}
			if baseAlloc(st.Val) == origin || (st.Addr == origin && st.Pos() != origin.Pos()) {
				return st.Pos()
			}
		}
	}
	if origin != nil && origin.Pos().IsValid() {
		return origin.Pos()
	}
	// No position of its own: report places it, and says in the message that it did (locate).
	return token.NoPos
}

func isStackVarAlloc(a *ssa.Alloc) bool {
	if a == nil {
		return false
	}
	c := a.Comment
	return c != "" && c != "complit" && c != "new" && c != "makeslice" && c != "slicelit"
}

func baseAlloc(v ssa.Value) *ssa.Alloc {
	return baseAllocSeen(v, map[ssa.Value]bool{})
}

func cloneValSet(m map[ssa.Value]bool) map[ssa.Value]bool {
	out := make(map[ssa.Value]bool, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func baseAllocSeen(v ssa.Value, seen map[ssa.Value]bool) *ssa.Alloc {
	for v != nil && !seen[v] && len(seen) < 64 {
		seen[v] = true
		switch u := v.(type) {
		case *ssa.Alloc:
			return u
		case *ssa.Phi:
			var fallback *ssa.Alloc
			for _, e := range u.Edges {
				if a := baseAllocSeen(e, seen); a != nil {
					if isStackVarAlloc(a) {
						return a
					}
					if fallback == nil {
						fallback = a
					}
				}
			}
			return fallback
		case *ssa.FieldAddr:
			v = u.X
		case *ssa.IndexAddr:
			v = u.X
		case *ssa.Slice:
			v = u.X
		case *ssa.ChangeType:
			v = u.X
		case *ssa.Convert:
			v = u.X
		case *ssa.MakeInterface:
			v = u.X
		case *ssa.Call:
			if callee := u.Call.StaticCallee(); callee != nil {
				if len(u.Call.Args) == 1 {
					switch callee.Name() {
					case "BorrowMut", "BorrowMub", "Borrow", "BorrowRef", "BorrowRob", "Move":
						v = u.Call.Args[0]
						continue
					}
				}
				if idx := calleeReturnedParamIndex(callee); idx >= 0 && idx < len(u.Call.Args) {
					v = u.Call.Args[idx]
					continue
				}
			}
			return nil
		case *ssa.UnOp:
			if u.Op == token.MUL {
				if refs := u.X.Referrers(); refs != nil {
					for _, ref := range *refs {
						if st, ok := ref.(*ssa.Store); ok && st.Addr == u.X {
							if a := baseAllocSeen(st.Val, seen); isStackVarAlloc(a) {
								return a
							}
						}
					}
				}
				if subBase := baseAllocSeen(u.X, cloneValSet(seen)); subBase != nil && subBase.Block() != nil && subBase.Block().Parent() != nil {
					fn := subBase.Block().Parent()
					for _, blk := range fn.Blocks {
						for _, ins := range blk.Instrs {
							st, ok := ins.(*ssa.Store)
							if !ok {
								continue
							}
							if sameSubAddr(st.Addr, u.X, subBase, seen) {
								if a := baseAllocSeen(st.Val, seen); isStackVarAlloc(a) {
									return a
								}
							}
						}
					}
				}
				v = u.X
			} else {
				return nil
			}
		default:
			return nil
		}
	}
	return nil
}

func sameSubAddr(a, b ssa.Value, base *ssa.Alloc, seen map[ssa.Value]bool) bool {
	if a == b {
		return true
	}
	switch x := a.(type) {
	case *ssa.FieldAddr:
		if y, ok := b.(*ssa.FieldAddr); ok && x.Field == y.Field {
			return baseAllocSeen(x.X, cloneValSet(seen)) == base
		}
	case *ssa.IndexAddr:
		if _, ok := b.(*ssa.IndexAddr); ok {
			return baseAllocSeen(x.X, cloneValSet(seen)) == base
		}
	}
	return false
}

func calleeReturnedParamIndex(callee *ssa.Function) int {
	if callee == nil || len(callee.Blocks) == 0 || len(callee.Params) == 0 {
		return -1
	}
	var pkg *types.Package
	if callee.Pkg != nil {
		pkg = callee.Pkg.Pkg
	} else if callee.Object() != nil {
		pkg = callee.Object().Pkg()
	}
	if pkg != nil && (pkg.Name() == "cap" || strings.HasSuffix(pkg.Path(), "/cap")) {
		return -1
	}
	if strings.Contains(callee.String(), "/cap.Borrow") || strings.HasPrefix(callee.String(), "cap.Borrow") {
		return -1
	}
	for _, b := range callee.Blocks {
		for _, ins := range b.Instrs {
			ret, ok := ins.(*ssa.Return)
			if !ok || len(ret.Results) != 1 {
				continue
			}
			cur := ret.Results[0]
			for range 16 {
				for i, p := range callee.Params {
					if cur == p {
						return i
					}
				}
				switch x := cur.(type) {
				case *ssa.FieldAddr:
					cur = x.X
				case *ssa.IndexAddr:
					cur = x.X
				case *ssa.Slice:
					cur = x.X
				case *ssa.ChangeType:
					cur = x.X
				case *ssa.Convert:
					cur = x.X
				default:
					cur = nil
				}
				if cur == nil {
					break
				}
			}
		}
	}
	return -1
}

func calleeMutatesParam(callee *ssa.Function, paramIdx int) bool {
	if callee == nil || paramIdx < 0 || paramIdx >= len(callee.Params) || len(callee.Blocks) == 0 {
		return false
	}
	p := callee.Params[paramIdx]
	for _, b := range callee.Blocks {
		for _, ins := range b.Instrs {
			st, ok := ins.(*ssa.Store)
			if !ok {
				continue
			}
			cur := st.Addr
			for range 16 {
				if cur == p {
					return true
				}
				switch x := cur.(type) {
				case *ssa.FieldAddr:
					cur = x.X
				case *ssa.IndexAddr:
					cur = x.X
				case *ssa.ChangeType:
					cur = x.X
				default:
					cur = nil
				}
				if cur == nil {
					break
				}
			}
		}
	}
	return false
}

// Pass D: Loop-Carried Borrow Escape Check (BORROW002)
func (bc *borrowChecker) checkLoopEscapes() {
	syntax := bc.fn.Syntax()
	if syntax == nil {
		return
	}

	ast.Inspect(syntax, func(n ast.Node) bool {
		var loopPos token.Pos
		var loopBody *ast.BlockStmt

		switch loop := n.(type) {
		case *ast.ForStmt:
			loopPos = loop.Pos()
			loopBody = loop.Body
		case *ast.RangeStmt:
			loopPos = loop.Pos()
			loopBody = loop.Body
		default:
			return true
		}

		if loopBody == nil {
			return true
		}

		ast.Inspect(loopBody, func(inner ast.Node) bool {
			assign, ok := inner.(*ast.AssignStmt)
			if !ok {
				return true
			}
			for i, lhs := range assign.Lhs {
				id := baseIdent(lhs)
				if id == nil {
					continue
				}
				v, _ := bc.pass.TypesInfo.Uses[id].(*types.Var)
				if v == nil {
					v, _ = bc.pass.TypesInfo.Defs[id].(*types.Var)
				}
				if v == nil {
					continue
				}
				// Check if v was defined before the loop statement
				if v.Pos() < loopPos {
					if i >= len(assign.Rhs) {
						continue
					}
					rhs := assign.Rhs[i]
					unwrapped := ast.Unparen(rhs)

					// Case 1: RHS is an identifier referencing an active mutable borrow (or alias thereof)
					if rhsId, ok := unwrapped.(*ast.Ident); ok {
						var rhsVar *types.Var
						if v, ok := bc.pass.TypesInfo.Uses[rhsId].(*types.Var); ok {
							rhsVar = v
						} else if v, ok := bc.pass.TypesInfo.Defs[rhsId].(*types.Var); ok {
							rhsVar = v
						}
						for _, brw := range bc.borrows {
							targetVars := bc.borrowTargetVars(brw)
							isBorrowVar := false
							if rhsVar != nil {
								isBorrowVar = targetVars[rhsVar]
							} else if brw.Var != nil && brw.Var.Name() == rhsId.Name {
								isBorrowVar = true
							}
							if brw.Kind == annot.BorrowMut && isBorrowVar {
								bc.report(assign.Pos(), ConflictingBorrow, fmt.Sprintf(
									"cannot borrow '%s' as mutable: loop-carried borrow escapes to outer scope",
									brw.OwnerName))
							}
						}
					}

					// Case 2: RHS is a direct borrow expression (&x /*gosree:mut*/ or cap.BorrowMut(&x))
					candExpr := unwrapped
					if call, ok := candExpr.(*ast.CallExpr); ok && len(call.Args) == 1 && bc.ix.BorrowAt(call.Pos()) != annot.BorrowNone {
						candExpr = ast.Unparen(call.Args[0])
					}
					if ue, ok := candExpr.(*ast.UnaryExpr); ok && ue.Op == token.AND {
						isMut := false
						if bc.ix.IsMub(v) {
							isMut = true
						} else if bc.ix.BorrowAt(assign.Pos()) == annot.BorrowMut {
							isMut = true
						} else if bc.ix.BorrowAt(rhs.Pos()) == annot.BorrowMut {
							isMut = true
						} else if bc.ix.BorrowAt(unwrapped.Pos()) == annot.BorrowMut {
							isMut = true
						} else if bc.ix.BorrowAt(ue.OpPos) == annot.BorrowMut {
							isMut = true
						} else {
							line := bc.pass.Fset.Position(assign.Pos()).Line
							for _, brw := range bc.borrows {
								if brw.Line == line && brw.Kind == annot.BorrowMut {
									isMut = true
									break
								}
							}
						}
						if isMut {
							ownerName, _, _ := bc.resolveOwner(rhs)
							bc.report(assign.Pos(), ConflictingBorrow, fmt.Sprintf(
								"cannot borrow '%s' as mutable: loop-carried borrow escapes to outer scope",
								ownerName))
						}
					}
				}
			}
			return true
		})
		return true
	})
}

func isDistinctBorrowRoot(b1, b2 *Borrow) bool {
	if b1.OwnerVar == nil || b2.OwnerVar == nil || b1.OwnerVar == b2.OwnerVar {
		return false
	}
	if isDistinctValueVar(b1.OwnerVar) && isDistinctValueVar(b2.OwnerVar) {
		return true
	}
	_, p1 := b1.OwnerVal.(*ssa.Parameter)
	_, p2 := b2.OwnerVal.(*ssa.Parameter)
	return p1 && p2
}

func isDistinctValueVar(v *types.Var) bool {
	if v == nil || v.Type() == nil {
		return false
	}
	switch v.Type().Underlying().(type) {
	case *types.Pointer, *types.Slice, *types.Map, *types.Interface, *types.Chan, *types.Signature:
		return false
	default:
		return true
	}
}

func baseIdent(expr ast.Expr) *ast.Ident {
	for {
		switch e := expr.(type) {
		case *ast.Ident:
			return e
		case *ast.SelectorExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.SliceExpr:
			expr = e.X
		case *ast.ParenExpr:
			expr = e.X
		default:
			return nil
		}
	}
}
