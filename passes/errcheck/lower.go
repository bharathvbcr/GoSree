package errcheck

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"sort"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/gusseterr"
)

type packageBuilder struct {
	pass       *analysis.Pass
	funcs      []*ssa.Function
	funcIdxMap map[*ssa.Function]uint32
	sites      []siteMeta
	// blankedCallSites maps (funcIdx, tupleSiteID) or slot use to the blanked assignment site.
	blankedBySite map[uint32]siteMeta
	// closurePlans caches the closure pair plan per closure; a nil plan means the closure is untracked.
	closurePlans map[*ssa.Function]*closurePlan
	// closureCalls caches the closure's one dominating call per closure; a nil entry means the
	// closure is untracked. closureFxs and closedNames belong to closureeffects.go.
	closureCalls map[*ssa.Function]*closureCall
	closureFxs   map[*ssa.Function]*closureFx
	closedNames  map[string]bool
	astInfos     map[*ssa.Function]*funcASTInfo
	// parentIndexes caches the per-parent facts the plans share; planWork counts the instructions,
	// blocks and referrers visited while building them (a deterministic cost measure for tests).
	parentIndexes     map[*ssa.Function]*parentIndex
	boxedErrSummaries map[*ssa.Function]boxedErrSummary
	planWork          uint64
}

type boxedErrSummary struct {
	hasBoxed     bool
	mayNil       bool
	concreteType types.Type
}

func newPackageBuilder(pass *analysis.Pass, funcs []*ssa.Function) *packageBuilder {
	idxMap := make(map[*ssa.Function]uint32, len(funcs))
	for i, fn := range funcs {
		idxMap[fn] = uint32(i)
	}
	b := &packageBuilder{
		pass:              pass,
		funcs:             funcs,
		funcIdxMap:        idxMap,
		sites:             []siteMeta{{pos: token.NoPos}}, // site 0 reserved
		blankedBySite:     make(map[uint32]siteMeta),
		closurePlans:      make(map[*ssa.Function]*closurePlan),
		closureCalls:      make(map[*ssa.Function]*closureCall),
		closureFxs:        make(map[*ssa.Function]*closureFx),
		astInfos:          make(map[*ssa.Function]*funcASTInfo),
		parentIndexes:     make(map[*ssa.Function]*parentIndex),
		boxedErrSummaries: make(map[*ssa.Function]boxedErrSummary),
	}
	return b
}

func (b *packageBuilder) addSite(pos token.Pos, detail, aux string) uint32 {
	id := uint32(len(b.sites))
	b.sites = append(b.sites, siteMeta{pos: pos, detail: detail, aux: aux})
	return id
}

func (b *packageBuilder) site(id uint32) siteMeta {
	if int(id) < len(b.sites) {
		return b.sites[id]
	}
	return siteMeta{}
}

func (b *packageBuilder) blankedCallSite(_ uint32, siteID uint32) (token.Pos, string, bool) {
	if sm, ok := b.blankedBySite[siteID]; ok {
		return sm.pos, sm.detail, true
	}
	return token.NoPos, "", false
}

func (b *packageBuilder) lowerAll() []gusseterr.FuncIR {
	b.computeBoxedErrSummaries()
	return b.lowerFuncs()
}

func (b *packageBuilder) lowerFuncs() []gusseterr.FuncIR {
	out := make([]gusseterr.FuncIR, len(b.funcs))
	for i, fn := range b.funcs {
		out[i] = b.lowerFunc(uint32(i), fn)
	}
	return out
}

// concreteErrPtrCallSlice returns the closed intra-package static call-graph slice of functions
// matching sigReturnsConcreteErrPtr reachable from roots. Only OpCallConcretePtr edges between
// these functions affect res.MayReturnNil in gusseterr.Solve.
func concreteErrPtrCallSlice(funcs, roots []*ssa.Function) []*ssa.Function {
	inPkg := make(map[*ssa.Function]bool, len(funcs))
	for _, fn := range funcs {
		inPkg[fn] = true
	}
	sliceFuncs := make([]*ssa.Function, 0, len(roots))
	seen := make(map[*ssa.Function]bool, len(roots))
	for _, fn := range roots {
		if fn != nil && inPkg[fn] && !seen[fn] {
			seen[fn] = true
			sliceFuncs = append(sliceFuncs, fn)
		}
	}
	for i := 0; i < len(sliceFuncs); i++ {
		fn := sliceFuncs[i]
		for _, blk := range fn.Blocks {
			for _, ins := range blk.Instrs {
				call, ok := ins.(*ssa.Call)
				if !ok || !sigReturnsConcreteErrPtr(call.Call.Signature()) {
					continue
				}
				callee := call.Call.StaticCallee()
				if callee != nil && inPkg[callee] && !seen[callee] {
					seen[callee] = true
					sliceFuncs = append(sliceFuncs, callee)
				}
			}
		}
	}
	return sliceFuncs
}

func sigReturnsNonErrInterface(sig *types.Signature) bool {
	if sig == nil || sig.Results() == nil || sig.Results().Len() != 1 {
		return false
	}
	t := sig.Results().At(0).Type()
	return types.IsInterface(t) && !implementsError(t)
}

// computeBoxedErrSummaries computes an intra-package fixpoint summary for functions returning a
// non-error interface (such as any), recording whether any reachable return can yield a boxed
// concrete error pointer (*T implementing error) and whether that pointer may be nil.
func (b *packageBuilder) computeBoxedErrSummaries() {
	var cands []*ssa.Function
	for _, fn := range b.funcs {
		if len(fn.Blocks) > 0 && sigReturnsNonErrInterface(fn.Signature) {
			cands = append(cands, fn)
		}
	}
	if len(cands) == 0 {
		return
	}
	for {
		changed := false
		for _, fn := range cands {
			next := b.summarizeBoxedErrFunc(fn)
			prev := b.boxedErrSummaries[fn]
			if next.hasBoxed != prev.hasBoxed || next.mayNil != prev.mayNil || (prev.concreteType == nil && next.concreteType != nil) {
				b.boxedErrSummaries[fn] = next
				changed = true
			}
		}
		if !changed {
			break
		}
	}
}

func (b *packageBuilder) boxedErrCallSummary(cc *ssa.CallCommon) (boxedErrSummary, bool) {
	if !sigReturnsNonErrInterface(cc.Signature()) {
		return boxedErrSummary{}, false
	}
	callee := cc.StaticCallee()
	if callee == nil {
		return boxedErrSummary{}, false
	}
	if _, inPkg := b.funcIdxMap[callee]; inPkg {
		sum := b.boxedErrSummaries[callee]
		return sum, sum.hasBoxed
	}
	if obj := callee.Object(); obj != nil {
		var fact FuncFact
		if b.pass.ImportObjectFact(obj, &fact) && fact.MayReturnBoxedNilConcrete {
			return boxedErrSummary{hasBoxed: true, mayNil: true, concreteType: errorType}, true
		}
	}
	return boxedErrSummary{}, false
}

func (b *packageBuilder) summarizeBoxedErrFunc(fn *ssa.Function) boxedErrSummary {
	localCells := make(map[*ssa.Alloc]bool)
	for _, blk := range fn.Blocks {
		for _, ins := range blk.Instrs {
			if alloc, ok := ins.(*ssa.Alloc); ok && isLocalCellAlloc(alloc) {
				localCells[alloc] = true
			}
		}
	}

	valInfo := make(map[ssa.Value]boxedErrSummary)
	mergeVal := func(v ssa.Value, s boxedErrSummary) bool {
		if !s.hasBoxed {
			return false
		}
		cur := valInfo[v]
		next := cur
		next.hasBoxed = true
		if s.mayNil {
			next.mayNil = true
		}
		if next.concreteType == nil && s.concreteType != nil {
			next.concreteType = s.concreteType
		}
		if next.hasBoxed != cur.hasBoxed || next.mayNil != cur.mayNil || next.concreteType != cur.concreteType {
			valInfo[v] = next
			return true
		}
		return false
	}

	for _, blk := range fn.Blocks {
		if blk == fn.Recover {
			continue
		}
		for _, ins := range blk.Instrs {
			switch x := ins.(type) {
			case *ssa.MakeInterface:
				if isConcreteErrPtr(x.X.Type()) && !(types.IsInterface(x.Type()) && implementsError(x.Type())) {
					mayNil := b.concretePtrMayNil(x.X, blk, localCells, make(map[ssa.Value]bool))
					mergeVal(x, boxedErrSummary{hasBoxed: true, mayNil: mayNil, concreteType: x.X.Type()})
				}
			case *ssa.Call:
				if sum, ok := b.boxedErrCallSummary(&x.Call); ok {
					mergeVal(x, sum)
				}
			}
		}
	}
	if len(valInfo) == 0 {
		return boxedErrSummary{}
	}

	for {
		changed := false
		for _, blk := range fn.Blocks {
			if blk == fn.Recover {
				continue
			}
			for _, ins := range blk.Instrs {
				switch x := ins.(type) {
				case *ssa.Phi:
					for _, edge := range x.Edges {
						if s, ok := valInfo[edge]; ok && mergeVal(x, s) {
							changed = true
						}
					}
				case *ssa.ChangeInterface:
					if s, ok := valInfo[x.X]; ok && mergeVal(x, s) {
						changed = true
					}
				case *ssa.ChangeType:
					if s, ok := valInfo[x.X]; ok && mergeVal(x, s) {
						changed = true
					}
				case *ssa.Store:
					if alloc, ok := x.Addr.(*ssa.Alloc); ok && localCells[alloc] {
						if s, ok := valInfo[x.Val]; ok && mergeVal(alloc, s) {
							changed = true
						}
					}
				case *ssa.UnOp:
					if x.Op == token.MUL {
						if alloc, ok := x.X.(*ssa.Alloc); ok && localCells[alloc] {
							if s, ok := valInfo[alloc]; ok && mergeVal(x, s) {
								changed = true
							}
						}
					}
				}
			}
		}
		if !changed {
			break
		}
	}

	var out boxedErrSummary
	for _, blk := range fn.Blocks {
		if blk == fn.Recover || len(blk.Instrs) == 0 {
			continue
		}
		ret, ok := blk.Instrs[len(blk.Instrs)-1].(*ssa.Return)
		if !ok || len(ret.Results) != 1 {
			continue
		}
		if s, ok := valInfo[ret.Results[0]]; ok && s.hasBoxed {
			out.hasBoxed = true
			if s.mayNil {
				out.mayNil = true
			}
			if out.concreteType == nil && s.concreteType != nil {
				out.concreteType = s.concreteType
			}
		}
	}
	return out
}

func (b *packageBuilder) concretePtrMayNil(v ssa.Value, atBlock *ssa.BasicBlock, localCells map[*ssa.Alloc]bool, seen map[ssa.Value]bool) bool {
	if v == nil || seen[v] {
		return true
	}
	seen[v] = true
	if blockDominatedByNonNilCheck(atBlock, v) {
		return false
	}
	switch x := v.(type) {
	case *ssa.Const:
		return x.IsNil()
	case *ssa.Alloc:
		if localCells[x] {
			return true
		}
		return false
	case *ssa.Phi:
		for i, edge := range x.Edges {
			edgeBlk := atBlock
			if x.Block() != nil && i < len(x.Block().Preds) {
				edgeBlk = x.Block().Preds[i]
			}
			if b.concretePtrMayNil(edge, edgeBlk, localCells, seen) {
				return true
			}
		}
		return false
	case *ssa.ChangeType:
		return b.concretePtrMayNil(x.X, atBlock, localCells, seen)
	case *ssa.Call:
		if callee := x.Call.StaticCallee(); callee != nil {
			if obj := callee.Object(); obj != nil {
				var fact FuncFact
				if b.pass.ImportObjectFact(obj, &fact) {
					return fact.MayReturnNilConcrete
				}
				if strings.HasPrefix(callee.Name(), "New") {
					return false
				}
				if obj.Pkg() != nil && isStdlibInfallibleConstructor(obj.Pkg().Path(), obj.Name()) {
					return false
				}
			}
		}
		return true
	}
	return true
}

func blockDominatedByNonNilCheck(blk *ssa.BasicBlock, target ssa.Value) bool {
	for cur := blk; cur != nil; cur = cur.Idom() {
		if len(cur.Preds) != 1 {
			continue
		}
		pred := cur.Preds[0]
		if len(pred.Instrs) == 0 || len(pred.Succs) != 2 {
			continue
		}
		ifIns, ok := pred.Instrs[len(pred.Instrs)-1].(*ssa.If)
		if !ok {
			continue
		}
		bin, ok := ifIns.Cond.(*ssa.BinOp)
		if !ok || (bin.Op != token.NEQ && bin.Op != token.EQL) {
			continue
		}
		var subj ssa.Value
		if c, ok := bin.Y.(*ssa.Const); ok && c.IsNil() {
			subj = bin.X
		} else if c, ok := bin.X.(*ssa.Const); ok && c.IsNil() {
			subj = bin.Y
		}
		if subj != target {
			continue
		}
		isTrueBranch := pred.Succs[0] == cur
		if (bin.Op == token.NEQ && isTrueBranch) || (bin.Op == token.EQL && !isTrueBranch) {
			return true
		}
	}
	return false
}

type funcLowerer struct {
	pkg             *packageBuilder
	funcIdx         uint32
	fn              *ssa.Function
	astInfo         *funcASTInfo
	usedBlankedVars map[*types.Var]bool

	valSlots        map[ssa.Value]uint32
	slotFlags       []uint8
	localCells      map[*ssa.Alloc]bool
	loadedCell      map[ssa.Value]*ssa.Alloc
	constInits      []gusseterr.OpIR
	mem2regErrSlots map[*types.Var]uint32
	mem2regErrOrder []*types.Var
	callErrVar      map[*ssa.Call]*types.Var
	errNames        map[token.Pos]string // call Lparen -> name of the error variable it is assigned to; built on first use
	valErrVars      map[ssa.Value][]*types.Var

	tuples           []gusseterr.TupleMeta
	callTupleID      map[*ssa.Call]uint32
	blankedCompSite  map[uint32]siteMeta // comp slot -> blanked call siteMeta
	boxedConcreteErr map[ssa.Value]types.Type
	ioReadErrVals    map[ssa.Value]bool
	companionVals    map[ssa.Value]bool
	pairDesc         map[ssa.Value]string // captured value cell -> description of the closure's fallible call

	lineIdx         *blockLineIndex
	consumedBlanked map[token.Pos]bool
	paths           *pathTracker
}

func (b *packageBuilder) lowerFunc(funcIdx uint32, fn *ssa.Function) gusseterr.FuncIR {
	var flags uint8
	if sigReturnsErrorLast(fn.Signature) {
		flags |= gusseterr.FuncReturnsError
	}
	if sigReturnsConcreteErrPtr(fn.Signature) {
		flags |= gusseterr.FuncReturnsConcreteErrPtr
	}

	if len(fn.Blocks) == 0 {
		return gusseterr.FuncIR{Flags: flags}
	}

	astInfo := b.takeASTInfo(fn)
	_, usedVars := scanBlankDiscardedAndUsedVars(b.pass, fn.Syntax())

	fl := &funcLowerer{
		pkg:              b,
		funcIdx:          funcIdx,
		fn:               fn,
		astInfo:          astInfo,
		usedBlankedVars:  usedVars,
		valSlots:         make(map[ssa.Value]uint32),
		localCells:       make(map[*ssa.Alloc]bool),
		loadedCell:       make(map[ssa.Value]*ssa.Alloc),
		mem2regErrSlots:  make(map[*types.Var]uint32),
		callErrVar:       make(map[*ssa.Call]*types.Var),
		valErrVars:       make(map[ssa.Value][]*types.Var),
		callTupleID:      make(map[*ssa.Call]uint32),
		blankedCompSite:  make(map[uint32]siteMeta),
		boxedConcreteErr: make(map[ssa.Value]types.Type),
		ioReadErrVals:    make(map[ssa.Value]bool),
		companionVals:    make(map[ssa.Value]bool),
		pairDesc:         make(map[ssa.Value]string),

		consumedBlanked: make(map[token.Pos]bool),
	}

	return fl.build(flags)
}

func scanBlankDiscardedAndUsedVars(pass *analysis.Pass, syntax ast.Node) (map[*types.Var]bool, map[*types.Var]bool) {
	discarded := make(map[*types.Var]bool)
	nonBlankUses := make(map[*types.Var]int)
	if syntax == nil {
		return discarded, nil
	}
	blankRHSIdents := make(map[*ast.Ident]bool)
	lhsAssignIdents := make(map[*ast.Ident]bool)
	walkNoNestedClosures(syntax, func(n ast.Node) {
		as, ok := n.(*ast.AssignStmt)
		if !ok {
			return
		}
		if as.Tok == token.ASSIGN || as.Tok == token.DEFINE {
			for _, lhs := range as.Lhs {
				if id, ok := ast.Unparen(lhs).(*ast.Ident); ok {
					lhsAssignIdents[id] = true
				}
			}
		}
		if as.Tok == token.ASSIGN {
			for i, lhs := range as.Lhs {
				if isBlankIdent(lhs) && i < len(as.Rhs) {
					if id, ok := ast.Unparen(as.Rhs[i]).(*ast.Ident); ok {
						blankRHSIdents[id] = true
						if v, ok := pass.TypesInfo.Uses[id].(*types.Var); ok {
							discarded[v] = true
						}
					}
				}
			}
		}
	})
	walkNoNestedClosures(syntax, func(n ast.Node) {
		if id, ok := n.(*ast.Ident); ok && !blankRHSIdents[id] && !lhsAssignIdents[id] {
			if v, ok := pass.TypesInfo.Uses[id].(*types.Var); ok {
				nonBlankUses[v]++
			}
		}
	})
	used := make(map[*types.Var]bool, len(nonBlankUses))
	for v, count := range nonBlankUses {
		if count > 0 {
			used[v] = true
		}
	}
	return discarded, used
}

func (fl *funcLowerer) allocSlot(sf uint8) uint32 {
	id := uint32(len(fl.slotFlags))
	fl.slotFlags = append(fl.slotFlags, sf)
	return id
}

func slotFlagsForType(t types.Type) uint8 {
	if t == nil {
		return 0
	}
	if isErrorInterface(t) || implementsError(t) {
		return gusseterr.SlotIsError
	}
	return 0
}

func (fl *funcLowerer) slot(v ssa.Value) uint32 {
	if v == nil {
		return gusseterr.NoneU32
	}
	if id, ok := fl.valSlots[v]; ok {
		return id
	}
	var sf uint8
	if alloc, isAlloc := v.(*ssa.Alloc); isAlloc && fl.localCells[alloc] {
		if ptr, ok := alloc.Type().Underlying().(*types.Pointer); ok {
			sf = slotFlagsForType(ptr.Elem())
		}
	} else {
		sf = slotFlagsForType(v.Type())
	}
	if _, isParam := v.(*ssa.Parameter); isParam {
		sf |= gusseterr.SlotInitMayNilParam
	}
	id := fl.allocSlot(sf)
	fl.valSlots[v] = id

	// Materialize nil/non-nil constant state in entry block 0 so Phi operands and
	// MakeInterface(Const) see exact nilness.
	if c, isConst := v.(*ssa.Const); isConst {
		nh := gusseterr.AssignNilNonNil
		if c.IsNil() {
			nh = gusseterr.AssignNilMustNil
		}
		fl.constInits = append(fl.constInits, gusseterr.OpIR{
			Kind:    gusseterr.OpAssignSlot,
			SiteID:  0,
			SlotA:   id,
			SlotB:   gusseterr.NoneU32,
			NilHint: nh,
		})
	}
	return id
}

func (fl *funcLowerer) rootSlot(v ssa.Value) uint32 {
	if v == nil {
		return gusseterr.NoneU32
	}
	if cell, ok := fl.loadedCell[v]; ok {
		return fl.slot(cell)
	}
	return fl.slot(v)
}

// resourceSlot is the slot that tracks whether a closable resource has been written. Beyond
// rootSlot's unification of loads from a local cell, every load through the same captured variable
// (a pointer-typed *ssa.FreeVar) shares the FreeVar's slot, so a write through one load and a Close
// through another meet on one slot. Only the monotone written flag uses it: a captured variable can
// be reassigned by other code between loads, so nilness refinements must not flow across loads and
// stay on rootSlot.
func (fl *funcLowerer) resourceSlot(v ssa.Value) uint32 {
	if fl.paths != nil {
		if s, ok := fl.paths.slotForValue(v); ok {
			return s
		}
	}
	if load, ok := v.(*ssa.UnOp); ok && load.Op == token.MUL {
		if fv, ok := load.X.(*ssa.FreeVar); ok {
			return fl.slot(fv)
		}
	}
	return fl.rootSlot(v)
}

func (fl *funcLowerer) mem2regErrSlot(v *types.Var) uint32 {
	if s, ok := fl.mem2regErrSlots[v]; ok {
		return s
	}
	s := fl.allocSlot(gusseterr.SlotIsError)
	fl.mem2regErrSlots[v] = s
	fl.mem2regErrOrder = append(fl.mem2regErrOrder, v)
	return s
}

func (fl *funcLowerer) addValErrVar(val ssa.Value, v *types.Var) bool {
	if val == nil || v == nil {
		return false
	}
	existing := fl.valErrVars[val]
	for _, cur := range existing {
		if cur == v {
			return false
		}
	}
	fl.valErrVars[val] = append(existing, v)
	return true
}

func (fl *funcLowerer) emitObserveErr(ops *[]gusseterr.OpIR, val ssa.Value) {
	if val == nil {
		return
	}
	if isErrorInterface(val.Type()) {
		*ops = append(*ops, gusseterr.OpIR{
			Kind:   gusseterr.OpObserveErr,
			SiteID: 0,
			SlotA:  fl.rootSlot(val),
		})
	}
	fl.emitObserveErrVarsOnly(ops, val)
}

// emitObserveConcreteErrPtr records that a concrete error pointer (a `*T` implementing error) was
// dereferenced or had a field read. Reading the pointee inspects the error, so a prior `p != nil`
// check is not an ignored error: nilerr must not fire on a later `return nil`.
func (fl *funcLowerer) emitObserveConcreteErrPtr(ops *[]gusseterr.OpIR, val ssa.Value) {
	if val == nil || !isConcreteErrPtr(val.Type()) {
		return
	}
	// A pointer loaded from a variable cell (a captured variable lives in one) is a copy of the
	// cell's slot, and the nil-check refinement can sit on either; observe both.
	root := fl.rootSlot(val)
	*ops = append(*ops, gusseterr.OpIR{Kind: gusseterr.OpObserveErr, SiteID: 0, SlotA: root})
	if own := fl.slot(val); own != root {
		*ops = append(*ops, gusseterr.OpIR{Kind: gusseterr.OpObserveErr, SiteID: 0, SlotA: own})
	}
}

func (fl *funcLowerer) emitObserveErrVarsOnly(ops *[]gusseterr.OpIR, val ssa.Value) {
	for _, v := range fl.valErrVars[val] {
		if vs, ok := fl.mem2regErrSlots[v]; ok {
			*ops = append(*ops, gusseterr.OpIR{
				Kind:   gusseterr.OpObserveErr,
				SiteID: 0,
				SlotA:  vs,
			})
		}
	}
}

func (fl *funcLowerer) propagateBlankedMeta(dst, src ssa.Value) {
	if srcSlot, ok := fl.valSlots[src]; ok {
		if sm, ok := fl.blankedCompSite[srcSlot]; ok {
			fl.blankedCompSite[fl.slot(dst)] = sm
		}
	}
}

func (fl *funcLowerer) seedErrVarOrigins() {
	if fl.fn.Syntax() == nil {
		return
	}
	for _, b := range fl.fn.Blocks {
		if b == fl.fn.Recover {
			continue
		}
		for _, ins := range b.Instrs {
			call, ok := ins.(*ssa.Call)
			if !ok {
				continue
			}
			sig := call.Call.Signature()
			if !sigReturnsErrorLast(sig) {
				continue
			}
			pos := call.Call.Pos()
			v := fl.assignedErrVarNotDiscarded(pos)
			if v == nil {
				continue
			}
			var errVal ssa.Value
			if sig.Results().Len() == 1 {
				errVal = call
			} else if call.Referrers() != nil {
				lastIdx := sig.Results().Len() - 1
				for _, ref := range *call.Referrers() {
					if ext, ok := ref.(*ssa.Extract); ok && ext.Index == lastIdx {
						errVal = ext
						break
					}
				}
			}
			if fl.valStoredInLocalCell(errVal) {
				continue
			}
			_ = fl.mem2regErrSlot(v)
			fl.callErrVar[call] = v
			if errVal != nil {
				fl.addValErrVar(errVal, v)
			}
		}
	}

	// Propagate mem2reg error variable provenance through SSA Phi and wrapper nodes.
	for {
		changed := false
		for _, b := range fl.fn.Blocks {
			if b == fl.fn.Recover {
				continue
			}
			for _, ins := range b.Instrs {
				switch x := ins.(type) {
				case *ssa.Phi:
					for _, edge := range x.Edges {
						for _, v := range fl.valErrVars[edge] {
							if fl.addValErrVar(x, v) {
								changed = true
							}
						}
					}
				case *ssa.ChangeInterface:
					for _, v := range fl.valErrVars[x.X] {
						if fl.addValErrVar(x, v) {
							changed = true
						}
					}
				case *ssa.MakeInterface:
					for _, v := range fl.valErrVars[x.X] {
						if fl.addValErrVar(x, v) {
							changed = true
						}
					}
				case *ssa.ChangeType:
					for _, v := range fl.valErrVars[x.X] {
						if fl.addValErrVar(x, v) {
							changed = true
						}
					}
				case *ssa.Convert:
					for _, v := range fl.valErrVars[x.X] {
						if fl.addValErrVar(x, v) {
							changed = true
						}
					}
				}
			}
		}
		if !changed {
			break
		}
	}
}

func (fl *funcLowerer) seedBoxedConcreteErr() {
	for _, b := range fl.fn.Blocks {
		if b == fl.fn.Recover {
			continue
		}
		for _, ins := range b.Instrs {
			switch x := ins.(type) {
			case *ssa.MakeInterface:
				if isConcreteErrPtr(x.X.Type()) && !(types.IsInterface(x.Type()) && implementsError(x.Type())) {
					fl.boxedConcreteErr[x] = x.X.Type()
				}
			case *ssa.Call:
				if sum, ok := fl.pkg.boxedErrCallSummary(&x.Call); ok {
					ct := sum.concreteType
					if ct == nil {
						ct = errorType
					}
					fl.boxedConcreteErr[x] = ct
				}
			}
		}
	}
	if len(fl.boxedConcreteErr) == 0 {
		return
	}
	for {
		changed := false
		for _, b := range fl.fn.Blocks {
			if b == fl.fn.Recover {
				continue
			}
			for _, ins := range b.Instrs {
				switch x := ins.(type) {
				case *ssa.Phi:
					if fl.boxedConcreteErr[x] == nil {
						for _, edge := range x.Edges {
							if ct := fl.boxedConcreteErr[edge]; ct != nil {
								fl.boxedConcreteErr[x] = ct
								changed = true
								break
							}
						}
					}
				case *ssa.ChangeInterface:
					if fl.boxedConcreteErr[x] == nil {
						if ct := fl.boxedConcreteErr[x.X]; ct != nil {
							fl.boxedConcreteErr[x] = ct
							changed = true
						}
					}
				case *ssa.ChangeType:
					if fl.boxedConcreteErr[x] == nil {
						if ct := fl.boxedConcreteErr[x.X]; ct != nil {
							fl.boxedConcreteErr[x] = ct
							changed = true
						}
					}
				case *ssa.Store:
					if alloc, ok := x.Addr.(*ssa.Alloc); ok && fl.localCells[alloc] && fl.boxedConcreteErr[alloc] == nil {
						if ct := fl.boxedConcreteErr[x.Val]; ct != nil {
							fl.boxedConcreteErr[alloc] = ct
							changed = true
						}
					}
				case *ssa.UnOp:
					if x.Op == token.MUL && fl.boxedConcreteErr[x] == nil {
						if alloc, ok := x.X.(*ssa.Alloc); ok && fl.localCells[alloc] {
							if ct := fl.boxedConcreteErr[alloc]; ct != nil {
								fl.boxedConcreteErr[x] = ct
								changed = true
							}
						}
					}
				}
			}
		}
		if !changed {
			break
		}
	}
}

func (fl *funcLowerer) seedIOReadErrVals() {
	for _, b := range fl.fn.Blocks {
		if b == fl.fn.Recover {
			continue
		}
		for _, ins := range b.Instrs {
			call, ok := ins.(*ssa.Call)
			if !ok || !isIOReaderRead(&call.Call) || call.Referrers() == nil {
				continue
			}
			for _, ref := range *call.Referrers() {
				if ext, ok := ref.(*ssa.Extract); ok && ext.Index == 1 {
					fl.ioReadErrVals[ext] = true
				}
			}
		}
	}
	if len(fl.ioReadErrVals) == 0 {
		return
	}
	for {
		changed := false
		for _, b := range fl.fn.Blocks {
			if b == fl.fn.Recover {
				continue
			}
			for _, ins := range b.Instrs {
				switch x := ins.(type) {
				case *ssa.Phi:
					if !fl.ioReadErrVals[x] {
						for _, edge := range x.Edges {
							if fl.ioReadErrVals[edge] {
								fl.ioReadErrVals[x] = true
								changed = true
								break
							}
						}
					}
				case *ssa.Store:
					if alloc, ok := x.Addr.(*ssa.Alloc); ok && fl.localCells[alloc] && !fl.ioReadErrVals[alloc] {
						if fl.ioReadErrVals[x.Val] {
							fl.ioReadErrVals[alloc] = true
							changed = true
						}
					}
				case *ssa.UnOp:
					if x.Op == token.MUL && !fl.ioReadErrVals[x] {
						if alloc, ok := x.X.(*ssa.Alloc); ok && fl.localCells[alloc] && fl.ioReadErrVals[alloc] {
							fl.ioReadErrVals[x] = true
							changed = true
						}
					}
				}
			}
		}
		if !changed {
			break
		}
	}
}

func (fl *funcLowerer) seedCompanionVals() {
	for _, b := range fl.fn.Blocks {
		if b == fl.fn.Recover {
			continue
		}
		for _, ins := range b.Instrs {
			call, ok := ins.(*ssa.Call)
			if !ok || call.Referrers() == nil {
				continue
			}
			sig := call.Call.Signature()
			if !sigReturnsErrorLast(sig) || sig.Results().Len() < 2 {
				continue
			}
			lastIdx := sig.Results().Len() - 1
			for _, ref := range *call.Referrers() {
				if ext, ok := ref.(*ssa.Extract); ok && ext.Index < lastIdx {
					fl.companionVals[ext] = true
				}
			}
		}
	}
	if len(fl.companionVals) == 0 {
		return
	}
	for {
		changed := false
		for _, b := range fl.fn.Blocks {
			if b == fl.fn.Recover {
				continue
			}
			for _, ins := range b.Instrs {
				switch x := ins.(type) {
				case *ssa.Phi:
					if !fl.companionVals[x] {
						for _, edge := range x.Edges {
							if fl.companionVals[edge] {
								fl.companionVals[x] = true
								changed = true
								break
							}
						}
					}
				case *ssa.Store:
					if alloc, ok := x.Addr.(*ssa.Alloc); ok && fl.localCells[alloc] && !fl.companionVals[alloc] {
						if fl.companionVals[x.Val] {
							fl.companionVals[alloc] = true
							changed = true
						}
					}
				case *ssa.UnOp:
					if x.Op == token.MUL && !fl.companionVals[x] {
						if alloc, ok := x.X.(*ssa.Alloc); ok && fl.localCells[alloc] && fl.companionVals[alloc] {
							fl.companionVals[x] = true
							changed = true
						}
					}
				case *ssa.ChangeType:
					if !fl.companionVals[x] && fl.companionVals[x.X] {
						fl.companionVals[x] = true
						changed = true
					}
				case *ssa.Convert:
					if !fl.companionVals[x] && fl.companionVals[x.X] {
						fl.companionVals[x] = true
						changed = true
					}
				case *ssa.ChangeInterface:
					if !fl.companionVals[x] && fl.companionVals[x.X] {
						fl.companionVals[x] = true
						changed = true
					}
				case *ssa.MakeInterface:
					if !fl.companionVals[x] && fl.companionVals[x.X] {
						fl.companionVals[x] = true
						changed = true
					}
				}
			}
		}
		if !changed {
			break
		}
	}
}

// closurePlan describes a closure that assigns the (value, error) results of one fallible call to
// captured variables, so the pair leaves the closure together and its obligation moves to the
// enclosing function: the closure's store of the value is not a use, and the enclosing function
// binds the captured cells as a fallible tuple at the one call that runs the closure.
type closurePlan struct {
	call       *ssa.Call        // the fallible call inside the closure
	parentCall *ssa.Call        // the enclosing function's single call of the closure
	mc         *ssa.MakeClosure // the closure value that call runs
	errIdx     int              // free-variable index that receives the error
	valIdx     []int            // free-variable indexes that receive value components
	valStores  map[*ssa.Store]bool
}

// closurePlanFor returns the plan for closure fn, or nil when the pair cannot be tracked soundly.
// Nil is the fail-closed answer: the closure's store of the value stays a use and is reported.
// The result is cached per closure.
func (b *packageBuilder) closurePlanFor(fn *ssa.Function) *closurePlan {
	if p, ok := b.closurePlans[fn]; ok {
		return p
	}
	p := b.buildClosurePlan(fn)
	b.closurePlans[fn] = p
	return p
}

// closurePlanAt returns the plan for the closure that call runs, when call is the one place the
// enclosing function runs it.
func (b *packageBuilder) closurePlanAt(call *ssa.Call) *closurePlan {
	mc, ok := call.Call.Value.(*ssa.MakeClosure)
	if !ok || call.Call.IsInvoke() {
		return nil
	}
	fn, ok := mc.Fn.(*ssa.Function)
	if !ok {
		return nil
	}
	if p := b.closurePlanFor(fn); p != nil && p.parentCall == call {
		return p
	}
	return nil
}

// parentIndex is what every closure of one enclosing function needs to know about it, computed in
// one pass so that a plan costs the size of its closure, not of the parent.
type parentIndex struct {
	closures map[*ssa.Function]*ssa.MakeClosure // nil value: the closure is built at more than one site
	// retDom is the nearest block that dominates every return block, or nil when there is none. A
	// call runs on every path to a return exactly when its block dominates retDom.
	retDom *ssa.BasicBlock
	// namedResults holds the names of the parent's named results: their cells are read by the
	// return itself (a bare return, and the deferred and recovered paths), not by a visible load.
	namedResults map[string]bool
}

func (b *packageBuilder) parentIndexFor(parent *ssa.Function) *parentIndex {
	if ix, ok := b.parentIndexes[parent]; ok {
		return ix
	}
	ix := &parentIndex{closures: make(map[*ssa.Function]*ssa.MakeClosure), namedResults: make(map[string]bool)}
	if res := parent.Signature.Results(); res != nil {
		for i := range res.Len() {
			if name := res.At(i).Name(); name != "" && name != "_" {
				ix.namedResults[name] = true
			}
		}
	}
	var retDom *ssa.BasicBlock
	seenRet := false
	for _, blk := range parent.Blocks {
		b.planWork += uint64(len(blk.Instrs)) + 1
		if len(blk.Instrs) == 0 {
			continue
		}
		for _, ins := range blk.Instrs {
			if m, ok := ins.(*ssa.MakeClosure); ok {
				if fn, ok := m.Fn.(*ssa.Function); ok {
					if _, dup := ix.closures[fn]; dup {
						ix.closures[fn] = nil
					} else {
						ix.closures[fn] = m
					}
				}
			}
		}
		if _, isRet := blk.Instrs[len(blk.Instrs)-1].(*ssa.Return); !isRet {
			continue
		}
		// The Recover block is entered only by a recovered panic and returns the result cells
		// (go/ssa createRecoverBlock), which no plan tracks (namedResults). It has no dominator, so
		// counting it would make every function with a defer lack a return dominator.
		if blk == parent.Recover {
			continue
		}
		if !seenRet {
			seenRet, retDom = true, blk
			continue
		}
		for retDom != nil && !retDom.Dominates(blk) {
			b.planWork++
			retDom = retDom.Idom()
		}
	}
	ix.retDom = retDom
	b.parentIndexes[parent] = ix
	return ix
}

// closureCall is the one place an enclosing function runs a closure: the single MakeClosure that
// builds it and the single call of the value.
//
// The call runs on every path to a return when its block dominates the returns. A call on one
// branch leaves the cells at their previous values on the other, and the join of the two cannot
// carry the tuple. The Recover block is not counted (parentIndexFor).
type closureCall struct {
	mc        *ssa.MakeClosure
	call      *ssa.Call
	dominates bool
}

// closureCallFor returns the closureCall of closure fn, or nil when the enclosing function does not
// run it at exactly one dominating call (it is built at several sites, called more than once or
// not at all, called on one branch only, or the value goes anywhere but that call: stored, passed,
// deferred, started as a goroutine or returned). Nil is the fail-closed answer. The result is
// cached per closure.
func (b *packageBuilder) closureCallFor(fn *ssa.Function) *closureCall {
	if cc, ok := b.closureCalls[fn]; ok {
		return cc
	}
	cc := b.findClosureCall(fn)
	b.closureCalls[fn] = cc
	return cc
}

func (b *packageBuilder) findClosureCall(fn *ssa.Function) *closureCall {
	parent := fn.Parent()
	if parent == nil || len(fn.FreeVars) == 0 || len(fn.Blocks) == 0 {
		return nil
	}
	pix := b.parentIndexFor(parent)

	// The enclosing function runs the closure at exactly one call, in a block it lowers, and the
	// closure value goes nowhere else (not stored, passed, deferred or started as a goroutine).
	mc := pix.closures[fn]
	if mc == nil {
		return nil
	}
	var parentCall *ssa.Call
	for _, ref := range liveReferrers(mc) {
		b.planWork++
		call, ok := ref.(*ssa.Call)
		if !ok || call.Call.Value != mc || call.Block() == parent.Recover || parentCall != nil {
			return nil
		}
		for _, arg := range call.Call.Args {
			if arg == mc {
				return nil
			}
		}
		parentCall = call
	}
	if parentCall == nil {
		return nil
	}
	return &closureCall{
		mc:        mc,
		call:      parentCall,
		dominates: pix.retDom != nil && parentCall.Block().Dominates(pix.retDom),
	}
}

func (b *packageBuilder) buildClosurePlan(fn *ssa.Function) *closurePlan {
	cc := b.closureCallFor(fn)
	if cc == nil || !cc.dominates {
		return nil
	}
	mc, parentCall := cc.mc, cc.call
	pix := b.parentIndexFor(fn.Parent())

	// Collect the value components the closure stores to captured variables together with the
	// error of the same call, in the same block.
	plan := &closurePlan{mc: mc, parentCall: parentCall, errIdx: -1, valStores: make(map[*ssa.Store]bool)}
	for _, blk := range fn.Blocks {
		if blk == fn.Recover {
			continue
		}
		for _, ins := range blk.Instrs {
			b.planWork++
			st, ok := ins.(*ssa.Store)
			if !ok {
				continue
			}
			valFV, ok := st.Addr.(*ssa.FreeVar)
			if !ok {
				continue
			}
			ext, ok := st.Val.(*ssa.Extract)
			if !ok {
				continue
			}
			call, ok := ext.Tuple.(*ssa.Call)
			if !ok {
				continue
			}
			sig := call.Call.Signature()
			last := sig.Results().Len() - 1
			if !sigReturnsErrorLast(sig) || last < 1 || ext.Index >= last {
				continue
			}
			errFV := errStoredInBlock(call, last, st.Block())
			if errFV == nil {
				continue
			}
			if plan.call != nil && plan.call != call {
				return nil
			}
			plan.call = call
			plan.valIdx = append(plan.valIdx, freeVarIndex(fn, valFV))
			plan.errIdx = freeVarIndex(fn, errFV)
			plan.valStores[st] = true
		}
	}
	if plan.call == nil || plan.errIdx < 0 {
		return nil
	}

	// A named result is read by the parent's return, which checks only a literal nil or blanked
	// error: a pair that ends up in a returned cell is left to the closure-store report.
	// Each captured variable the pair lands in is written once by the closure and touched only
	// through plain loads and stores, in the closure and in the enclosing function, and no other
	// closure captures it: nothing else can change it between the call and the check. The closure
	// does not read a value cell back: a load from a captured variable is not tied to the call's
	// tuple, so a use of it inside the closure would go unchecked. Keeping such a closure untracked
	// leaves its store of the value reported.
	seen := map[int]bool{}
	for _, idx := range append([]int{plan.errIdx}, plan.valIdx...) {
		if idx < 0 || seen[idx] || idx >= len(mc.Bindings) {
			return nil
		}
		seen[idx] = true
		if !singlyStoredFreeVar(fn.FreeVars[idx], idx == plan.errIdx) {
			return nil
		}
		alloc, ok := mc.Bindings[idx].(*ssa.Alloc)
		if !ok || !isLocalCellAlloc(alloc) || pix.namedResults[alloc.Comment] || !capturedOnlyBy(alloc, mc) {
			return nil
		}
	}
	return plan
}

func liveReferrers(v ssa.Value) []ssa.Instruction {
	if v.Referrers() == nil {
		return nil
	}
	var out []ssa.Instruction
	for _, ref := range *v.Referrers() {
		if _, dbg := ref.(*ssa.DebugRef); !dbg {
			out = append(out, ref)
		}
	}
	return out
}

func freeVarIndex(fn *ssa.Function, fv *ssa.FreeVar) int {
	for i, f := range fn.FreeVars {
		if f == fv {
			return i
		}
	}
	return -1
}

// errStoredInBlock returns the captured variable that the error result of call is stored to in blk.
func errStoredInBlock(call *ssa.Call, last int, blk *ssa.BasicBlock) *ssa.FreeVar {
	for _, ref := range liveReferrers(call) {
		ext, ok := ref.(*ssa.Extract)
		if !ok || ext.Index != last {
			continue
		}
		for _, r := range liveReferrers(ext) {
			if st, ok := r.(*ssa.Store); ok && st.Val == ext && st.Block() == blk {
				if fv, ok := st.Addr.(*ssa.FreeVar); ok {
					return fv
				}
			}
		}
	}
	return nil
}

// singlyStoredFreeVar reports whether the closure stores to fv exactly once and otherwise only
// loads it, or does not load it at all when loadsAllowed is false.
func singlyStoredFreeVar(fv *ssa.FreeVar, loadsAllowed bool) bool {
	stores := 0
	for _, ref := range liveReferrers(fv) {
		switch r := ref.(type) {
		case *ssa.Store:
			if r.Addr != fv || r.Val == ssa.Value(fv) {
				return false
			}
			stores++
		case *ssa.UnOp:
			if r.Op != token.MUL || !loadsAllowed {
				return false
			}
		default:
			return false
		}
	}
	return stores == 1
}

// capturedOnlyBy reports whether mc is the only closure that captures the cell.
func capturedOnlyBy(alloc *ssa.Alloc, mc *ssa.MakeClosure) bool {
	for _, ref := range liveReferrers(alloc) {
		if m, ok := ref.(*ssa.MakeClosure); ok && m != mc {
			return false
		}
	}
	return true
}

// seedClosurePairs marks the captured cells that a tracked closure fills with value components as
// companions, so loads from them are fallible results tied to the tuple bound at the closure call.
func (fl *funcLowerer) seedClosurePairs() {
	for _, b := range fl.fn.Blocks {
		if b == fl.fn.Recover {
			continue
		}
		for _, ins := range b.Instrs {
			call, ok := ins.(*ssa.Call)
			if !ok {
				continue
			}
			if plan := fl.pkg.closurePlanAt(call); plan != nil {
				for _, idx := range plan.valIdx {
					fl.companionVals[plan.mc.Bindings[idx]] = true
					fl.pairDesc[plan.mc.Bindings[idx]] = "result of " + describeCallCommon(&plan.call.Call)
				}
			}
		}
	}
}

// bindClosurePair binds, right after the call that runs a tracked closure, the cells the closure
// filled as a fallible tuple: the error cell is the tuple's error and the value cells are its
// companions. The nil check of the error cell then proves the value cells, and every other path
// (a reassigned cell, an unchecked use) stays unproven.
func (fl *funcLowerer) bindClosurePair(call *ssa.Call, ops *[]gusseterr.OpIR) {
	plan := fl.pkg.closurePlanAt(call)
	if plan == nil {
		return
	}
	errSlot := fl.slot(plan.mc.Bindings[plan.errIdx])
	comps := make([]uint32, 0, len(plan.valIdx))
	for _, idx := range plan.valIdx {
		comps = append(comps, fl.slot(plan.mc.Bindings[idx]))
	}
	var tflags uint8
	if isIOReaderRead(&plan.call.Call) {
		tflags |= gusseterr.TupleIORead
	}
	siteID := fl.pkg.addSite(plan.call.Call.Pos(), describeCallCommon(&plan.call.Call), "")
	// The bind overwrites the error cell, so an unread earlier error is reported at this op: name the
	// variable there, as the no-closure twin's OpBindErr does, and keep the call on the tuple's site.
	bindSiteID := fl.pkg.addSite(plan.call.Call.Pos(), cellSiteName(plan.mc.Bindings[plan.errIdx]), "")
	tid := uint32(len(fl.tuples))
	fl.tuples = append(fl.tuples, gusseterr.TupleMeta{ErrSlot: errSlot, CallSiteID: siteID, Flags: tflags})
	*ops = append(*ops,
		gusseterr.OpIR{Kind: gusseterr.OpBindTuple, SiteID: bindSiteID, TupleID: tid, SlotA: errSlot, Companions: comps},
		// The closure already handled the error cell as an escaping error value, so the bind must
		// not leave it unread: without this, `err = nil` between the call and the check reports an
		// overwritten unchecked error, which the same sequence without a closure does not.
		gusseterr.OpIR{Kind: gusseterr.OpObserveErr, SiteID: 0, SlotA: errSlot},
	)
}

// closurePairStore reports whether st stores a value component of a fallible call into a captured
// variable as part of a pair that escapes the closure with its error. Like returning (v, err), that
// is not a use: the enclosing function binds the pair at the closure call and holds the check.
func (fl *funcLowerer) closurePairStore(st *ssa.Store) bool {
	if _, ok := st.Addr.(*ssa.FreeVar); !ok || !fl.companionVals[st.Val] {
		return false
	}
	plan := fl.pkg.closurePlanFor(fl.fn)
	return plan != nil && plan.valStores[st]
}

func isIOEOFValue(v ssa.Value) bool {
	if u, ok := v.(*ssa.UnOp); ok && u.Op == token.MUL {
		v = u.X
	}
	g, ok := v.(*ssa.Global)
	return ok && g.Pkg != nil && g.Pkg.Pkg != nil && g.Pkg.Pkg.Path() == "io" && g.Name() == "EOF"
}

func (fl *funcLowerer) valStoredInLocalCell(v ssa.Value) bool {
	if v == nil || v.Referrers() == nil {
		return false
	}
	for _, ref := range *v.Referrers() {
		if st, ok := ref.(*ssa.Store); ok && st.Val == v {
			if alloc, ok := st.Addr.(*ssa.Alloc); ok && fl.localCells[alloc] {
				return true
			}
		}
	}
	return false
}

func (fl *funcLowerer) build(flags uint8) gusseterr.FuncIR {
	// Identify local variable storage cells (*ssa.Alloc written by Store or read by UnOp MUL,
	// as distinct from value allocations like `&MyErr{}` whose Alloc value itself is used as *MyErr).
	for _, b := range fl.fn.Blocks {
		for _, ins := range b.Instrs {
			alloc, ok := ins.(*ssa.Alloc)
			if !ok {
				continue
			}
			if isLocalCellAlloc(alloc) {
				fl.localCells[alloc] = true
			}
		}
	}

	for _, p := range fl.fn.Params {
		_ = fl.slot(p)
	}
	for _, fv := range fl.fn.FreeVars {
		_ = fl.slot(fv)
	}

	// Pre-register local variable cells and initialize zero-initialized *ConcreteErr cells to MustNil.
	var cellZeroInits []gusseterr.OpIR
	for _, b := range fl.fn.Blocks {
		for _, ins := range b.Instrs {
			alloc, ok := ins.(*ssa.Alloc)
			if !ok {
				continue
			}
			if fl.localCells[alloc] {
				if ptr, ok := alloc.Type().Underlying().(*types.Pointer); ok {
					if isConcreteErrPtr(ptr.Elem()) || isErrorInterface(ptr.Elem()) {
						s := fl.slot(alloc)
						cellZeroInits = append(cellZeroInits, gusseterr.OpIR{
							Kind:    gusseterr.OpAssignSlot,
							SiteID:  0,
							SlotA:   s,
							SlotB:   gusseterr.NoneU32,
							NilHint: gusseterr.AssignNilMustNil,
						})
					}
				}
			} else if isConcreteErrPtr(alloc.Type()) {
				// `&MyErr{...}` or `new(MyErr)` is a fresh non-nil concrete error pointer.
				s := fl.slot(alloc)
				cellZeroInits = append(cellZeroInits, gusseterr.OpIR{
					Kind:    gusseterr.OpAssignSlot,
					SiteID:  0,
					SlotA:   s,
					SlotB:   gusseterr.NoneU32,
					NilHint: gusseterr.AssignNilNonNil,
				})
			}
		}
	}

	fl.seedErrVarOrigins()
	fl.seedBoxedConcreteErr()
	fl.seedIOReadErrVals()
	fl.seedClosurePairs()
	fl.seedCompanionVals()
	fl.initPathTracker()

	nBlocks := len(fl.fn.Blocks)
	blocks := make([]gusseterr.BlockIR, nBlocks)
	deferRuns := blocksWhereDefersRun(fl.fn)

	// Map AST shadowed error positions to their best matching basic block.
	shadowBlocks := make(map[int][]shadowErrAST)
	for _, sh := range fl.astInfo.shadows {
		bb := fl.findBlockForPos(sh.pos)
		shadowBlocks[bb] = append(shadowBlocks[bb], sh)
	}

	consumedUnhandled := make(map[token.Pos]bool)
	consumedCloses := make(map[token.Pos]bool)

	for bbIdx, b := range fl.fn.Blocks {
		if b == fl.fn.Recover {
			blocks[bbIdx] = gusseterr.BlockIR{Term: gusseterr.Terminator{Kind: gusseterr.TermStop}}
			continue
		}

		var phis []gusseterr.PhiIR
		var ops []gusseterr.OpIR

		for _, sh := range shadowBlocks[bbIdx] {
			dummySlot := fl.allocSlot(gusseterr.SlotIsError)
			sid := fl.pkg.addSite(sh.pos, sh.name, "")
			ops = append(ops, gusseterr.OpIR{
				Kind:   gusseterr.OpShadowErr,
				SiteID: sid,
				SlotA:  dummySlot,
				SlotB:  dummySlot,
			})
		}

		if fl.paths != nil {
			for _, ev := range fl.paths.phiResets[bbIdx] {
				ops = append(ops, gusseterr.OpIR{
					Kind:    gusseterr.OpAssignSlot,
					SiteID:  0,
					SlotA:   ev.ver.slot,
					SlotB:   gusseterr.NoneU32,
					NilHint: gusseterr.AssignNilMayNil,
				})
			}
		}

		terminatedEarly := false
		for instrIdx, ins := range b.Instrs {
			switch x := ins.(type) {
			case *ssa.Phi:
				// Go SSA guarantees len(x.Edges) == len(b.Preds) on non-entry blocks (b.Index > 0).
				// Iterating b.Preds ensures every CFG predecessor is lowered in predecessor order.
				dst := fl.slot(x)
				inc := make([]gusseterr.PhiEdge, 0, len(b.Preds))
				for ei, pred := range b.Preds {
					if ei >= len(x.Edges) {
						break
					}
					edgeVal := x.Edges[ei]
					inc = append(inc, gusseterr.PhiEdge{
						PredBB:  uint32(pred.Index),
						SrcSlot: fl.slot(edgeVal),
					})
					fl.propagateBlankedMeta(x, edgeVal)
				}
				phis = append(phis, gusseterr.PhiIR{DstSlot: dst, Incoming: inc})

			case *ssa.Call:
				fl.lowerCall(x, &ops, consumedUnhandled, consumedCloses)
				fl.bindClosurePair(x, &ops)
				fl.replayClosureEffects(x, b, instrIdx, deferRuns[bbIdx], &ops)
				if noReturnKindOf(&x.Call) != callReturns {
					terminatedEarly = true
				}

			case *ssa.Defer:
				fl.lowerDefer(x, &ops, consumedUnhandled, consumedCloses, deferRuns[bbIdx])
				fl.replayDeferredClosureEffects(x, b, instrIdx, deferRuns[bbIdx], &ops)

			case *ssa.Go:
				fl.lowerGo(x, &ops, consumedUnhandled)

			case *ssa.Store:
				if alloc, ok := x.Addr.(*ssa.Alloc); ok && fl.localCells[alloc] {
					sid := fl.siteForVal(x.Pos(), cellSiteName(alloc))
					ops = append(ops, gusseterr.OpIR{
						Kind:    gusseterr.OpAssignSlot,
						SiteID:  sid,
						SlotA:   fl.slot(alloc),
						SlotB:   fl.slot(x.Val),
						NilHint: gusseterr.AssignNilCopy,
					})
					fl.propagateBlankedMeta(alloc, x.Val)
				} else {
					if fv, ok := x.Addr.(*ssa.FreeVar); ok {
						// Reassigning a captured variable replaces the resource that resourceSlot
						// tracks, so the FreeVar slot takes the stored value's written state. Only
						// loads through the FreeVar read this slot (via resourceSlot), so what a
						// copy-assign also carries (nilness, error-variable state) is never observed
						// here. An error-typed value is not a closable resource and its copy-assign
						// would move its error-variable state, so it resets the flag instead.
						src := gusseterr.NoneU32
						if slotFlagsForType(x.Val.Type())&gusseterr.SlotIsError == 0 {
							src = fl.resourceSlot(x.Val)
						}
						ops = append(ops, gusseterr.OpIR{
							Kind:    gusseterr.OpAssignSlot,
							SiteID:  0,
							SlotA:   fl.slot(fv),
							SlotB:   src,
							NilHint: gusseterr.AssignNilMayNil,
						})
					}
					if isErrorInterface(x.Val.Type()) || len(fl.valErrVars[x.Val]) > 0 {
						fl.emitObserveErr(&ops, x.Val)
					} else if !fl.closurePairStore(x) {
						fl.emitUseCompanion(&ops, x.Pos(), x.Val)
					}
					fl.emitUseCompanion(&ops, x.Pos(), x.Addr)
				}
				if fl.paths != nil {
					for _, ev := range fl.paths.storeEvents[x] {
						src := gusseterr.NoneU32
						if ev.storeVal != nil && slotFlagsForType(ev.storeVal.Type())&gusseterr.SlotIsError == 0 {
							src = fl.resourceSlot(ev.storeVal)
						}
						ops = append(ops, gusseterr.OpIR{
							Kind:    gusseterr.OpAssignSlot,
							SiteID:  0,
							SlotA:   ev.ver.slot,
							SlotB:   src,
							NilHint: gusseterr.AssignNilMayNil,
						})
					}
				}

			case *ssa.MapUpdate:
				fl.emitUseCompanion(&ops, x.Pos(), x.Map)
				fl.emitUseCompanion(&ops, x.Pos(), x.Key)
				if isErrorInterface(x.Value.Type()) || len(fl.valErrVars[x.Value]) > 0 {
					fl.emitObserveErr(&ops, x.Value)
				} else {
					fl.emitUseCompanion(&ops, x.Pos(), x.Value)
				}

			case *ssa.UnOp:
				if x.Op == token.MUL {
					if alloc, ok := x.X.(*ssa.Alloc); ok && fl.localCells[alloc] {
						fl.loadedCell[x] = alloc
						ops = append(ops, gusseterr.OpIR{
							Kind:    gusseterr.OpAssignSlot,
							SiteID:  0,
							SlotA:   fl.slot(x),
							SlotB:   fl.slot(alloc),
							NilHint: gusseterr.AssignNilCopy,
						})
						if isErrorInterface(x.Type()) {
							ops = append(ops, gusseterr.OpIR{
								Kind:   gusseterr.OpObserveErr,
								SiteID: 0,
								SlotA:  fl.slot(x),
							})
						}
						fl.propagateBlankedMeta(x, alloc)
					} else {
						fl.emitUseCompanion(&ops, x.Pos(), x.X)
						fl.emitObserveConcreteErrPtr(&ops, x.X)
					}
				} else if x.Op != token.NOT {
					fl.emitUseCompanion(&ops, x.Pos(), x.X)
				}

			case *ssa.FieldAddr:
				fl.emitUseCompanion(&ops, x.Pos(), x.X)
				fl.emitObserveConcreteErrPtr(&ops, x.X)
			case *ssa.Field:
				fl.emitUseCompanion(&ops, x.Pos(), x.X)
				fl.emitObserveConcreteErrPtr(&ops, x.X)
			case *ssa.IndexAddr:
				fl.emitUseCompanion(&ops, x.Pos(), x.X)
				fl.emitUseCompanion(&ops, x.Pos(), x.Index)
			case *ssa.Index:
				fl.emitUseCompanion(&ops, x.Pos(), x.X)
				fl.emitUseCompanion(&ops, x.Pos(), x.Index)
			case *ssa.Lookup:
				fl.emitUseCompanion(&ops, x.Pos(), x.X)
				fl.emitUseCompanion(&ops, x.Pos(), x.Index)
			case *ssa.Range:
				fl.emitUseCompanion(&ops, x.Pos(), x.X)
			case *ssa.MakeSlice:
				fl.emitUseCompanion(&ops, x.Pos(), x.Len)
				if x.Cap != nil {
					fl.emitUseCompanion(&ops, x.Pos(), x.Cap)
				}
			case *ssa.MakeChan:
				if x.Size != nil {
					fl.emitUseCompanion(&ops, x.Pos(), x.Size)
				}
			case *ssa.MakeMap:
				if x.Reserve != nil {
					fl.emitUseCompanion(&ops, x.Pos(), x.Reserve)
				}
			case *ssa.SliceToArrayPointer:
				fl.emitUseCompanion(&ops, x.Pos(), x.X)
			case *ssa.Slice:
				fl.emitUseCompanion(&ops, x.Pos(), x.X)
				if x.Low != nil {
					fl.emitUseCompanion(&ops, x.Pos(), x.Low)
				}
				if x.High != nil {
					fl.emitUseCompanion(&ops, x.Pos(), x.High)
				}
				if x.Max != nil {
					fl.emitUseCompanion(&ops, x.Pos(), x.Max)
				}
			case *ssa.Select:
				for _, st := range x.States {
					fl.emitUseCompanion(&ops, st.Pos, st.Chan)
					if st.Send != nil {
						if isErrorInterface(st.Send.Type()) || len(fl.valErrVars[st.Send]) > 0 {
							fl.emitObserveErr(&ops, st.Send)
						} else {
							fl.emitUseCompanion(&ops, st.Pos, st.Send)
						}
					}
				}
			case *ssa.Send:
				fl.emitUseCompanion(&ops, x.Pos(), x.Chan)
				if isErrorInterface(x.X.Type()) || len(fl.valErrVars[x.X]) > 0 {
					fl.emitObserveErr(&ops, x.X)
				} else {
					fl.emitUseCompanion(&ops, x.Pos(), x.X)
				}
			case *ssa.TypeAssert:
				if types.IsInterface(x.AssertedType) && implementsError(x.AssertedType) {
					if ct := fl.boxedConcreteErr[x.X]; ct != nil {
						pos := x.Pos()
						if !pos.IsValid() {
							pos = bestUserPosInBlock(b, fl.fn)
						}
						sid := fl.pkg.addSite(pos, types.TypeString(ct, types.RelativeTo(fl.pkg.pass.Pkg)), "")
						ops = append(ops, gusseterr.OpIR{
							Kind:   gusseterr.OpBoxConcreteErr,
							SiteID: sid,
							SlotA:  fl.slot(x.X),
						})
					}
				}
				if isErrorInterface(x.X.Type()) || len(fl.valErrVars[x.X]) > 0 {
					fl.emitObserveErr(&ops, x.X)
				} else {
					fl.emitUseCompanion(&ops, x.Pos(), x.X)
				}
			case *ssa.ChangeType:
				ops = append(ops, gusseterr.OpIR{
					Kind:    gusseterr.OpAssignSlot,
					SiteID:  0,
					SlotA:   fl.slot(x),
					SlotB:   fl.slot(x.X),
					NilHint: gusseterr.AssignNilCopy,
				})
				if isErrorInterface(x.Type()) || isErrorInterface(x.X.Type()) {
					ops = append(ops, gusseterr.OpIR{
						Kind:   gusseterr.OpObserveErr,
						SiteID: 0,
						SlotA:  fl.slot(x),
					})
				}
				fl.propagateBlankedMeta(x, x.X)
			case *ssa.Convert:
				if isBasicValueUse(x.X.Type()) {
					fl.emitUseCompanion(&ops, x.Pos(), x.X)
				}
				ops = append(ops, gusseterr.OpIR{
					Kind:    gusseterr.OpAssignSlot,
					SiteID:  0,
					SlotA:   fl.slot(x),
					SlotB:   fl.slot(x.X),
					NilHint: gusseterr.AssignNilCopy,
				})
				if isErrorInterface(x.Type()) || isErrorInterface(x.X.Type()) {
					ops = append(ops, gusseterr.OpIR{
						Kind:   gusseterr.OpObserveErr,
						SiteID: 0,
						SlotA:  fl.slot(x),
					})
				}
				fl.propagateBlankedMeta(x, x.X)
			case *ssa.ChangeInterface:
				if isErrorInterface(x.X.Type()) || len(fl.valErrVars[x.X]) > 0 {
					fl.emitObserveErr(&ops, x.X)
				}
				ops = append(ops, gusseterr.OpIR{
					Kind:    gusseterr.OpAssignSlot,
					SiteID:  0,
					SlotA:   fl.slot(x),
					SlotB:   fl.slot(x.X),
					NilHint: gusseterr.AssignNilCopy,
				})
				if isErrorInterface(x.Type()) || isErrorInterface(x.X.Type()) {
					ops = append(ops, gusseterr.OpIR{
						Kind:   gusseterr.OpObserveErr,
						SiteID: 0,
						SlotA:  fl.slot(x),
					})
				}
				fl.propagateBlankedMeta(x, x.X)
			case *ssa.MakeInterface:
				if types.IsInterface(x.Type()) && implementsError(x.Type()) && isConcreteErrPtr(x.X.Type()) {
					pos := x.Pos()
					if !pos.IsValid() {
						pos = bestUserPosInBlock(b, fl.fn)
					}
					sid := fl.pkg.addSite(pos, types.TypeString(x.X.Type(), types.RelativeTo(fl.pkg.pass.Pkg)), "")
					ops = append(ops, gusseterr.OpIR{
						Kind:   gusseterr.OpBoxConcreteErr,
						SiteID: sid,
						SlotA:  fl.slot(x.X),
					})
				} else if isErrorInterface(x.X.Type()) || len(fl.valErrVars[x.X]) > 0 {
					fl.emitObserveErr(&ops, x.X)
				}
				ops = append(ops, gusseterr.OpIR{
					Kind:    gusseterr.OpAssignSlot,
					SiteID:  0,
					SlotA:   fl.slot(x),
					SlotB:   fl.slot(x.X),
					NilHint: gusseterr.AssignNilCopy,
				})
				if isErrorInterface(x.Type()) || isErrorInterface(x.X.Type()) {
					ops = append(ops, gusseterr.OpIR{
						Kind:   gusseterr.OpObserveErr,
						SiteID: 0,
						SlotA:  fl.slot(x),
					})
				}
				fl.propagateBlankedMeta(x, x.X)
			case *ssa.BinOp:
				if !isGuardComparison(x) {
					fl.emitUseCompanion(&ops, x.Pos(), x.X)
					fl.emitUseCompanion(&ops, x.Pos(), x.Y)
				} else if isNonNilErrorSentinelCompare(x) {
					// `err == io.EOF` or `err != sql.ErrNoRows` inspects err!
					if isErrorInterface(x.X.Type()) || len(fl.valErrVars[x.X]) > 0 {
						fl.emitObserveErr(&ops, x.X)
					}
					if isErrorInterface(x.Y.Type()) || len(fl.valErrVars[x.Y]) > 0 {
						fl.emitObserveErr(&ops, x.Y)
					}
				}
			}
			if fl.paths != nil {
				for _, ev := range fl.paths.instrResets[ins] {
					ops = append(ops, gusseterr.OpIR{
						Kind:    gusseterr.OpAssignSlot,
						SiteID:  0,
						SlotA:   ev.ver.slot,
						SlotB:   gusseterr.NoneU32,
						NilHint: gusseterr.AssignNilMayNil,
					})
				}
			}
			if terminatedEarly {
				break
			}
		}

		var term gusseterr.Terminator
		if terminatedEarly || len(b.Instrs) == 0 {
			term = gusseterr.Terminator{Kind: gusseterr.TermStop}
		} else {
			term = fl.lowerTerminator(b, &ops)
		}

		blocks[bbIdx] = gusseterr.BlockIR{
			Phis: phis,
			Ops:  ops,
			Term: term,
		}
	}

	// Append demand-driven path-version phis after all blocks are lowered.
	if fl.paths != nil {
		for bi, pPhis := range fl.paths.blockPhis {
			if bi >= 0 && bi < len(blocks) {
				blocks[bi].Phis = append(blocks[bi].Phis, pPhis...)
			}
		}
	}

	// Prepend entry-block constant and zero-cell initializations AFTER all instructions
	// have registered any referenced *ssa.Const slots.
	if len(blocks) > 0 && (len(fl.constInits) > 0 || len(cellZeroInits) > 0) {
		prefix := make([]gusseterr.OpIR, 0, len(cellZeroInits)+len(fl.constInits)+len(blocks[0].Ops))
		prefix = append(prefix, cellZeroInits...)
		prefix = append(prefix, fl.constInits...)
		prefix = append(prefix, blocks[0].Ops...)
		blocks[0].Ops = prefix
	}

	return gusseterr.FuncIR{
		Flags:     flags,
		SlotFlags: fl.slotFlags,
		Tuples:    fl.tuples,
		Blocks:    blocks,
	}
}

func (fl *funcLowerer) lowerCall(
	ins *ssa.Call,
	ops *[]gusseterr.OpIR,
	consumedUnhandled map[token.Pos]bool,
	consumedCloses map[token.Pos]bool,
) {
	cc := &ins.Call
	pos := cc.Pos()

	// Observe error arguments and mark companion uses on non-error arguments / receivers.
	fl.lowerCallOperands(cc, pos, ops)

	// Mark receiver Writable if this call mutates/flushes a closable stream/file.
	if recv := methodReceiverVal(cc); recv != nil && isWriteMutatingMethod(cc) {
		*ops = append(*ops, gusseterr.OpIR{
			Kind:   gusseterr.OpMarkWritable,
			SiteID: 0,
			SlotA:  fl.resourceSlot(recv),
		})
	} else if mc, ok := cc.Value.(*ssa.MakeClosure); ok && !cc.IsInvoke() {
		if recv, isBW := boundWriteReceiver(mc); isBW {
			*ops = append(*ops, gusseterr.OpIR{
				Kind:   gusseterr.OpMarkWritable,
				SiteID: 0,
				SlotA:  fl.resourceSlot(recv),
			})
		}
	}

	// 1. Check Close() error statement discard (ERR005).
	if cl, key, ok := fl.matchCloseSite(cc, pos, consumedCloses); ok {
		consumedCloses[key] = true
		if recv := methodReceiverVal(cc); recv != nil {
			sid := fl.pkg.addSite(cl.pos, cl.recvDesc, "")
			*ops = append(*ops, gusseterr.OpIR{
				Kind:    gusseterr.OpUnhandledClose,
				SiteID:  sid,
				SlotA:   fl.resourceSlot(recv),
				IsDefer: false,
			})
		}
		return
	}

	// 2. Check bare unhandled error-returning call statement (ERR001).
	if uh, key, ok := fl.matchUnhandledSite(cc, pos, consumedUnhandled); ok {
		consumedUnhandled[key] = true
		sid := fl.pkg.addSite(uh.pos, uh.desc, "")
		*ops = append(*ops, gusseterr.OpIR{
			Kind:   gusseterr.OpUnhandledErr,
			SiteID: sid,
		})
		return
	}

	sig := cc.Signature()
	if sig == nil || sig.Results() == nil || sig.Results().Len() == 0 {
		return
	}
	res := sig.Results()

	// 3. Single concrete error pointer return (`func() *MyErr`).
	if sigReturnsConcreteErrPtr(sig) {
		dst := fl.slot(ins)
		if callee := cc.StaticCallee(); callee != nil {
			if cIdx, inPkg := fl.pkg.funcIdxMap[callee]; inPkg {
				*ops = append(*ops, gusseterr.OpIR{
					Kind:   gusseterr.OpCallConcretePtr,
					SiteID: 0,
					SlotB:  cIdx,
					SlotA:  dst,
				})
				return
			}
			// Cross-package static callee: check exported FuncFact.
			if obj := callee.Object(); obj != nil {
				var fact FuncFact
				mayNil := true
				if fl.pkg.pass.ImportObjectFact(obj, &fact) {
					mayNil = fact.MayReturnNilConcrete
				} else if strings.HasPrefix(callee.Name(), "New") {
					mayNil = false
				} else if obj.Pkg() != nil && isStdlibInfallibleConstructor(obj.Pkg().Path(), obj.Name()) {
					mayNil = false
				}
				nh := gusseterr.AssignNilNonNil
				if mayNil {
					nh = gusseterr.AssignNilMayNil
				}
				*ops = append(*ops, gusseterr.OpIR{
					Kind:    gusseterr.OpAssignSlot,
					SiteID:  0,
					SlotA:   dst,
					SlotB:   gusseterr.NoneU32,
					NilHint: nh,
				})
				return
			}
		}
		// Dynamic closure/interface call returning *ConcreteErr: conservative MayNil.
		*ops = append(*ops, gusseterr.OpIR{
			Kind:    gusseterr.OpAssignSlot,
			SiteID:  0,
			SlotA:   dst,
			SlotB:   gusseterr.NoneU32,
			NilHint: gusseterr.AssignNilMayNil,
		})
		return
	}

	if !sigReturnsErrorLast(sig) {
		if sum, ok := fl.pkg.boxedErrCallSummary(cc); ok {
			nh := gusseterr.AssignNilNonNil
			if sum.mayNil {
				nh = gusseterr.AssignNilMayNil
			}
			*ops = append(*ops, gusseterr.OpIR{
				Kind:    gusseterr.OpAssignSlot,
				SiteID:  0,
				SlotA:   fl.slot(ins),
				SlotB:   gusseterr.NoneU32,
				NilHint: nh,
			})
		}
		// Still check if single non-error return is a writable resource wrapper (e.g. bufio.NewWriter).
		if isWritableResourceProducer(cc) {
			s := fl.slot(ins)
			*ops = append(*ops, gusseterr.OpIR{
				Kind:   gusseterr.OpMarkWritable,
				SiteID: 0,
				SlotA:  s,
			})
		}
		return
	}

	// 4. Single `error` return (`func() error`).
	if res.Len() == 1 {
		if isExplicitBlankAssignAt(fl.pkg.pass, fl.fn.Syntax(), pos) {
			return
		}
		if v, ok := fl.callErrVar[ins]; ok {
			varSid := fl.pkg.addSite(pos, v.Name(), "")
			*ops = append(*ops, gusseterr.OpIR{
				Kind:   gusseterr.OpBindErr,
				SiteID: varSid,
				SlotA:  fl.mem2regErrSlot(v),
			})
		}
		if countLiveReferrers(ins) == 0 {
			return
		}
		s := fl.slot(ins)
		sid := fl.pkg.addSite(pos, describeCallCommon(cc), "")
		*ops = append(*ops, gusseterr.OpIR{
			Kind:   gusseterr.OpBindErr,
			SiteID: sid,
			SlotA:  s,
		})
		return
	}

	// 5. Product tuple `(T_0, ..., T_{k-1}, error)` (`k >= 1`).
	lastIdx := res.Len() - 1
	var compSlots []uint32
	var errExtract *ssa.Extract
	for _, ref := range *ins.Referrers() {
		ext, ok := ref.(*ssa.Extract)
		if !ok {
			continue
		}
		if ext.Index == lastIdx {
			errExtract = ext
		} else if countLiveReferrers(ext) > 0 {
			compSlots = append(compSlots, fl.slot(ext))
		}
	}

	blankInfo, isBlankedAST := fl.matchBlankedTuple(pos)
	var tflags uint8
	errSlot := gusseterr.NoneU32
	var bindSiteID uint32
	callSitePos := pos
	callDesc := describeCallCommon(cc)
	if isBlankedAST {
		tflags |= gusseterr.TupleErrBlanked
		callSitePos = blankInfo.pos
		callDesc = blankInfo.callDesc
	} else if fl.astInfo.discarded[pos] {
		// Every result is blanked. go/ssa still emits the error Extract, and binding it to a slot
		// nothing reads would make the next trip round a loop report it as an overwritten error.
		tflags |= gusseterr.TupleErrBlanked
	} else {
		if v, ok := fl.callErrVar[ins]; ok {
			varSid := fl.pkg.addSite(pos, v.Name(), "")
			*ops = append(*ops, gusseterr.OpIR{
				Kind:   gusseterr.OpBindErr,
				SiteID: varSid,
				SlotA:  fl.mem2regErrSlot(v),
			})
		}
		if errExtract != nil {
			errSlot = fl.slot(errExtract)
		}
	}
	if isIOReaderRead(cc) {
		tflags |= gusseterr.TupleIORead
	}

	callSiteID := fl.pkg.addSite(callSitePos, callDesc, "")
	tid := uint32(len(fl.tuples))
	fl.tuples = append(fl.tuples, gusseterr.TupleMeta{
		ErrSlot:    errSlot,
		CallSiteID: callSiteID,
		Flags:      tflags,
	})
	fl.callTupleID[ins] = tid
	if name := fl.errVarNameAt(pos); name != "" && !isBlankedAST {
		bindSiteID = fl.pkg.addSite(pos, name, "")
	} else {
		bindSiteID = callSiteID
	}

	*ops = append(*ops, gusseterr.OpIR{
		Kind:       gusseterr.OpBindTuple,
		SiteID:     bindSiteID,
		TupleID:    tid,
		SlotA:      errSlot,
		Companions: compSlots,
	})

	if isBlankedAST {
		sm := siteMeta{pos: blankInfo.pos, detail: blankInfo.callDesc}
		for _, cs := range compSlots {
			fl.blankedCompSite[cs] = sm
		}
		// If companion was written directly to a field/global/index (not a local ident) or a used local,
		// ensure blanked tuple use is recorded with exact blanked call-site attribution.
		if len(compSlots) == 0 && fl.blankedAssignWritesNonLocalOrUsed(pos) {
			tmpSlot := fl.allocSlot(0)
			fl.blankedCompSite[tmpSlot] = sm
			*ops = append(*ops, gusseterr.OpIR{
				Kind:       gusseterr.OpBindTuple,
				SiteID:     callSiteID,
				TupleID:    tid,
				SlotA:      gusseterr.NoneU32,
				Companions: []uint32{tmpSlot},
			})
			fl.emitUseCompanionSlot(ops, blankInfo.pos, tmpSlot, blankInfo.callDesc)
		}
	}

	if isWritableResourceProducer(cc) && len(compSlots) > 0 {
		*ops = append(*ops, gusseterr.OpIR{
			Kind:   gusseterr.OpMarkWritable,
			SiteID: 0,
			SlotA:  compSlots[0],
		})
	}
}

func (fl *funcLowerer) lowerDefer(
	ins *ssa.Defer,
	ops *[]gusseterr.OpIR,
	consumedUnhandled map[token.Pos]bool,
	consumedCloses map[token.Pos]bool,
	deferRuns bool,
) {
	cc := &ins.Call
	pos := cc.Pos()
	fl.lowerCallOperands(cc, pos, ops)

	if cl, key, ok := fl.matchCloseSite(cc, pos, consumedCloses); ok {
		consumedCloses[key] = true
		// A defer whose every path ends in a process exit never runs its Close, so there is
		// nothing to resolve at an exit; the site is consumed all the same, so no other pass
		// reports it as a bare Close.
		if recv := methodReceiverVal(cc); recv != nil && deferRuns {
			sid := fl.pkg.addSite(cl.pos, cl.recvDesc, "")
			*ops = append(*ops, gusseterr.OpIR{
				Kind:    gusseterr.OpUnhandledClose,
				SiteID:  sid,
				SlotA:   fl.resourceSlot(recv),
				IsDefer: true,
			})
		}
		return
	}
	if uh, key, ok := fl.matchUnhandledSite(cc, pos, consumedUnhandled); ok {
		consumedUnhandled[key] = true
		sid := fl.pkg.addSite(uh.pos, uh.desc, "")
		*ops = append(*ops, gusseterr.OpIR{
			Kind:   gusseterr.OpUnhandledErr,
			SiteID: sid,
		})
	}
}

func (fl *funcLowerer) lowerGo(
	ins *ssa.Go,
	ops *[]gusseterr.OpIR,
	consumedUnhandled map[token.Pos]bool,
) {
	cc := &ins.Call
	pos := cc.Pos()
	fl.lowerCallOperands(cc, pos, ops)
	if uh, key, ok := fl.matchUnhandledSite(cc, pos, consumedUnhandled); ok {
		consumedUnhandled[key] = true
		sid := fl.pkg.addSite(uh.pos, uh.desc, "")
		*ops = append(*ops, gusseterr.OpIR{
			Kind:   gusseterr.OpUnhandledErr,
			SiteID: sid,
		})
	}
}

func (fl *funcLowerer) lowerCallOperands(cc *ssa.CallCommon, pos token.Pos, ops *[]gusseterr.OpIR) {
	if cc.IsInvoke() {
		if cc.Value != nil {
			if isErrorInterface(cc.Value.Type()) || len(fl.valErrVars[cc.Value]) > 0 {
				fl.emitObserveErr(ops, cc.Value)
			} else {
				fl.emitUseCompanion(ops, pos, cc.Value)
			}
		}
	}
	for _, arg := range cc.Args {
		if isErrorInterface(arg.Type()) || len(fl.valErrVars[arg]) > 0 {
			fl.emitObserveErr(ops, arg)
		} else {
			fl.emitUseCompanion(ops, pos, arg)
		}
	}
}

func (fl *funcLowerer) lowerTerminator(b *ssa.BasicBlock, ops *[]gusseterr.OpIR) gusseterr.Terminator {
	last := b.Instrs[len(b.Instrs)-1]
	switch t := last.(type) {
	case *ssa.Jump:
		if len(b.Succs) == 1 {
			return gusseterr.Terminator{Kind: gusseterr.TermJump, Target: uint32(b.Succs[0].Index)}
		}
		return gusseterr.Terminator{Kind: gusseterr.TermStop}

	case *ssa.If:
		if len(b.Succs) != 2 {
			return gusseterr.Terminator{Kind: gusseterr.TermStop}
		}
		trueBB := uint32(b.Succs[0].Index)
		falseBB := uint32(b.Succs[1].Index)
		ck, cSlot, subj, invert := fl.classifyCond(t.Cond)
		if subj != nil && (ck == gusseterr.CondIsNil || ck == gusseterr.CondNotNil) {
			fl.emitObserveErrVarsOnly(ops, subj)
		}
		if invert {
			trueBB, falseBB = falseBB, trueBB
		}
		return gusseterr.Terminator{
			Kind:     gusseterr.TermCond,
			Target:   trueBB,
			FalseBB:  falseBB,
			CondKind: ck,
			CondSlot: cSlot,
		}

	case *ssa.Return:
		if !t.Pos().IsValid() {
			// A function that falls off its end exits through an implicit return with no source
			// position. It is a real exit for deferred-close resolution, but it carries nothing for
			// the return checks (no results, so no nilerr or companion uses).
			// The synthetic yield function of a range-over-func loop falls off its end through
			// `return true`, which has a result but is the same kind of exit. Defers inside the
			// body are pushed onto the enclosing function's defer stack (ssa Defer.DeferStack)
			// and run when that function returns; the body's exits stand in for that point, which
			// sees every write made in the iteration.
			_, isYield := fl.fn.Syntax().(*ast.RangeStmt)
			if len(t.Results) == 0 || isYield {
				return gusseterr.Terminator{
					Kind:    gusseterr.TermReturn,
					SiteID:  fl.siteForVal(token.NoPos, "return"),
					RetSlot: gusseterr.NoneU32,
				}
			}
			return gusseterr.Terminator{Kind: gusseterr.TermStop}
		}
		returnsErr := sigReturnsErrorLast(fl.fn.Signature)
		returnsConcretePtr := sigReturnsConcreteErrPtr(fl.fn.Signature)

		var retFlags uint8
		retSlot := gusseterr.NoneU32

		if returnsErr && len(t.Results) > 0 {
			lastRes := t.Results[len(t.Results)-1]
			retSlot = fl.rootSlot(lastRes)
			isConstNil := false
			if c, ok := lastRes.(*ssa.Const); ok && c.IsNil() {
				isConstNil = true
				retFlags |= gusseterr.RetLiteralNilErr
				// If a named-result error variable was assigned by a call and never checked,
				// `return nil` overwrote it directly.
				for _, nv := range fl.mem2regErrOrder {
					if fl.isNamedResultVar(nv) {
						sid := fl.pkg.addSite(t.Pos(), nv.Name(), "")
						*ops = append(*ops, gusseterr.OpIR{
							Kind:   gusseterr.OpAssignSlot,
							SiteID: sid,
							SlotA:  fl.mem2regErrSlots[nv],
							SlotB:  gusseterr.NoneU32,
						})
					}
				}
			} else {
				fl.emitObserveErr(ops, lastRes)
			}
			// Companion values returned with `nil` error (or whose error was blanked) must be validated.
			for _, r := range t.Results[:len(t.Results)-1] {
				if isConstNil {
					fl.emitUseCompanion(ops, t.Pos(), r)
				} else if rSlot, ok := fl.valSlots[r]; ok {
					if _, isBlanked := fl.blankedCompSite[rSlot]; isBlanked {
						fl.emitUseCompanion(ops, t.Pos(), r)
					}
				}
			}
		} else if returnsConcretePtr && len(t.Results) == 1 {
			r0 := t.Results[0]
			if c, ok := r0.(*ssa.Const); ok && c.IsNil() {
				retFlags |= gusseterr.RetConcreteLiteralNil
			} else {
				retSlot = fl.rootSlot(r0)
			}
		} else {
			for _, r := range t.Results {
				if isErrorInterface(r.Type()) || len(fl.valErrVars[r]) > 0 {
					fl.emitObserveErr(ops, r)
				} else {
					fl.emitUseCompanion(ops, t.Pos(), r)
				}
			}
		}

		fl.replayReturnedClosureEffects(t, b, len(b.Instrs)-1, ops)

		sid := fl.pkg.addSite(t.Pos(), "return", "")
		return gusseterr.Terminator{
			Kind:     gusseterr.TermReturn,
			SiteID:   sid,
			RetSlot:  retSlot,
			RetFlags: retFlags,
		}

	case *ssa.Panic:
		if isErrorInterface(t.X.Type()) || len(fl.valErrVars[t.X]) > 0 {
			fl.emitObserveErr(ops, t.X)
		}
		return gusseterr.Terminator{Kind: gusseterr.TermStop}

	default:
		return gusseterr.Terminator{Kind: gusseterr.TermStop}
	}
}

func (fl *funcLowerer) classifyCond(cond ssa.Value) (uint8, uint32, ssa.Value, bool) {
	invert := false
	for {
		u, ok := cond.(*ssa.UnOp)
		if !ok || u.Op != token.NOT {
			break
		}
		invert = !invert
		cond = u.X
	}
	bin, ok := cond.(*ssa.BinOp)
	if !ok {
		if call, ok := cond.(*ssa.Call); ok {
			if callee := call.Call.StaticCallee(); callee != nil && callee.Pkg != nil && callee.Pkg.Pkg != nil &&
				callee.Pkg.Pkg.Path() == "errors" && callee.Name() == "Is" && len(call.Call.Args) == 2 {
				arg0, arg1 := call.Call.Args[0], call.Call.Args[1]
				if fl.ioReadErrVals[arg0] && isIOEOFValue(arg1) {
					return gusseterr.CondIsNil, fl.rootSlot(arg0), arg0, invert
				}
			}
		}
		return gusseterr.CondOpaque, gusseterr.NoneU32, nil, false
	}

	// Nil comparison (`x == nil` / `x != nil`) and io.EOF sentinel check on io.Reader.Read error.
	if bin.Op == token.EQL || bin.Op == token.NEQ {
		var subj ssa.Value
		if c, ok := bin.Y.(*ssa.Const); ok && c.IsNil() {
			subj = bin.X
		} else if c, ok := bin.X.(*ssa.Const); ok && c.IsNil() {
			subj = bin.Y
		} else if isIOEOFValue(bin.Y) && fl.ioReadErrVals[bin.X] {
			subj = bin.X
		} else if isIOEOFValue(bin.X) && fl.ioReadErrVals[bin.Y] {
			subj = bin.Y
		}
		if subj != nil {
			kind := gusseterr.CondIsNil
			if bin.Op == token.NEQ {
				kind = gusseterr.CondNotNil
			}
			return kind, fl.rootSlot(subj), subj, invert
		}
	}

	// Positive read count check: `n > 0`, `n >= 1`, `n != 0`, `0 < n`.
	if bin.Op == token.GTR || bin.Op == token.NEQ {
		if isIntConstVal(bin.Y, 0) {
			return gusseterr.CondGtZero, fl.rootSlot(bin.X), bin.X, invert
		}
	}
	if bin.Op == token.GEQ && isIntConstVal(bin.Y, 1) {
		return gusseterr.CondGtZero, fl.rootSlot(bin.X), bin.X, invert
	}
	if bin.Op == token.LSS && isIntConstVal(bin.X, 0) {
		return gusseterr.CondGtZero, fl.rootSlot(bin.Y), bin.Y, invert
	}

	return gusseterr.CondOpaque, gusseterr.NoneU32, nil, false
}

func (fl *funcLowerer) emitUseCompanion(ops *[]gusseterr.OpIR, pos token.Pos, v ssa.Value) {
	if v == nil || !fl.companionVals[v] {
		return
	}
	switch v.(type) {
	case *ssa.Const, *ssa.Global, *ssa.Function, *ssa.Builtin:
		return
	}
	if alloc, ok := v.(*ssa.Alloc); ok && fl.localCells[alloc] {
		return
	}
	if !pos.IsValid() && v.Pos().IsValid() {
		pos = v.Pos()
	}
	s := fl.slot(v)
	desc := describeSSAVal(v)
	if cell, ok := fl.loadedCell[v]; ok && fl.pairDesc[cell] != "" {
		desc = fl.pairDesc[cell]
	}
	fl.emitUseCompanionSlot(ops, pos, s, desc)
}

func (fl *funcLowerer) emitUseCompanionSlot(ops *[]gusseterr.OpIR, pos token.Pos, s uint32, desc string) {
	if !pos.IsValid() && fl.fn.Syntax() != nil {
		pos = fl.fn.Syntax().Pos()
	}
	sid := fl.pkg.addSite(pos, desc, "")
	if sm, ok := fl.blankedCompSite[s]; ok {
		fl.pkg.blankedBySite[sid] = sm
	}
	*ops = append(*ops, gusseterr.OpIR{
		Kind:   gusseterr.OpUseCompanion,
		SiteID: sid,
		SlotA:  s,
	})
}

func (fl *funcLowerer) siteForVal(pos token.Pos, desc string) uint32 {
	if !pos.IsValid() && fl.fn.Syntax() != nil {
		pos = fl.fn.Syntax().Pos()
	}
	return fl.pkg.addSite(pos, desc, "")
}

// sameLineMatch picks the AST entry for an SSA call whose position did not match an entry's
// Lparen exactly. Candidates are the unconsumed entries on the call's source line that accept the
// call; the nearest one wins and ties go to the lower position, so the choice never depends on
// map iteration order.
func sameLineMatch[V any](
	fset *token.FileSet,
	entries map[token.Pos]V,
	pos token.Pos,
	consumed map[token.Pos]bool,
	accepts func(V) bool,
) (V, token.Pos, bool) {
	var zero V
	line := fset.Position(pos).Line
	if line == 0 {
		return zero, token.NoPos, false
	}
	best, found := token.NoPos, false
	var bestDist token.Pos
	for k, v := range entries {
		if consumed[k] || fset.Position(k).Line != line || !accepts(v) {
			continue
		}
		dist := k - pos
		if dist < 0 {
			dist = -dist
		}
		if !found || dist < bestDist || (dist == bestDist && k < best) {
			best, bestDist, found = k, dist, true
		}
	}
	if !found {
		return zero, token.NoPos, false
	}
	return entries[best], best, true
}

func (fl *funcLowerer) matchUnhandledSite(cc *ssa.CallCommon, pos token.Pos, consumed map[token.Pos]bool) (unhandledCallAST, token.Pos, bool) {
	if uh, ok := fl.astInfo.unhandled[pos]; ok && !consumed[pos] {
		return uh, pos, true
	}
	// A call that returns no error cannot be the discarded error call of a shared line.
	if !sigHasErrorResult(cc.Signature()) {
		return unhandledCallAST{}, token.NoPos, false
	}
	return sameLineMatch(fl.pkg.pass.Fset, fl.astInfo.unhandled, pos, consumed, func(unhandledCallAST) bool { return true })
}

func (fl *funcLowerer) matchCloseSite(cc *ssa.CallCommon, pos token.Pos, consumed map[token.Pos]bool) (closeCallAST, token.Pos, bool) {
	if cl, ok := fl.astInfo.closes[pos]; ok && !consumed[pos] {
		return cl, pos, true
	}
	// Only a Close method call can be the discarded close of a shared line; the constructor in
	// `defer gzip.NewWriter(f).Close()` shares its line but is not the close.
	if !isCloseMethodCall(cc) {
		return closeCallAST{}, token.NoPos, false
	}
	return sameLineMatch(fl.pkg.pass.Fset, fl.astInfo.closes, pos, consumed, func(closeCallAST) bool { return true })
}

func (fl *funcLowerer) matchBlankedTuple(pos token.Pos) (blankedTupleAST, bool) {
	if bl, ok := fl.astInfo.blanked[pos]; ok {
		fl.consumedBlanked[pos] = true
		return bl, true
	}
	// Each blanked assignment belongs to one call: a second tuple call on the same line must not
	// inherit an entry another call already claimed.
	bl, key, ok := sameLineMatch(fl.pkg.pass.Fset, fl.astInfo.blanked, pos, fl.consumedBlanked, func(blankedTupleAST) bool { return true })
	if ok {
		fl.consumedBlanked[key] = true
	}
	return bl, ok
}

func sigHasErrorResult(sig *types.Signature) bool {
	if sig == nil || sig.Results() == nil {
		return false
	}
	for i := range sig.Results().Len() {
		if isErrorInterface(sig.Results().At(i).Type()) {
			return true
		}
	}
	return false
}

func isCloseMethodCall(cc *ssa.CallCommon) bool {
	if cc.IsInvoke() {
		return cc.Method != nil && cc.Method.Name() == "Close"
	}
	callee := cc.StaticCallee()
	return callee != nil && callee.Signature.Recv() != nil && callee.Name() == "Close"
}

func (fl *funcLowerer) blankedAssignWritesNonLocalOrUsed(callPos token.Pos) bool {
	if fl.fn.Syntax() == nil {
		return false
	}
	matched := false
	walkNoNestedClosures(fl.fn.Syntax(), func(n ast.Node) {
		if matched {
			return
		}
		as, ok := n.(*ast.AssignStmt)
		if !ok || len(as.Rhs) != 1 || len(as.Lhs) < 2 {
			return
		}
		call, ok := ast.Unparen(as.Rhs[0]).(*ast.CallExpr)
		if !ok || call.Lparen != callPos {
			return
		}
		for _, lhs := range as.Lhs[:len(as.Lhs)-1] {
			if isBlankIdent(lhs) {
				continue
			}
			id, isID := ast.Unparen(lhs).(*ast.Ident)
			if !isID {
				matched = true
				return
			}
			var v *types.Var
			if defV, ok := fl.pkg.pass.TypesInfo.Defs[id].(*types.Var); ok {
				v = defV
			} else if useV, ok := fl.pkg.pass.TypesInfo.Uses[id].(*types.Var); ok {
				v = useV
			}
			if v != nil && (v.Pkg() != nil && v.Parent() == v.Pkg().Scope() || fl.usedBlankedVars[v]) {
				matched = true
				return
			}
		}
	})
	return matched
}

func (fl *funcLowerer) isNamedResultVar(target *types.Var) bool {
	if target == nil || fl.fn.Signature == nil || fl.fn.Signature.Results() == nil {
		return false
	}
	res := fl.fn.Signature.Results()
	for i := range res.Len() {
		if res.At(i) == target {
			return true
		}
	}
	return false
}

func (fl *funcLowerer) assignedErrVarNotDiscarded(callPos token.Pos) *types.Var {
	if fl.fn.Syntax() == nil {
		return nil
	}
	var found *types.Var
	walkNoNestedClosures(fl.fn.Syntax(), func(n ast.Node) {
		if found != nil {
			return
		}
		switch blk := n.(type) {
		case *ast.BlockStmt:
			found = fl.findErrVarInStmtList(blk.List, callPos)
		case *ast.CaseClause:
			found = fl.findErrVarInStmtList(blk.Body, callPos)
		case *ast.CommClause:
			found = fl.findErrVarInStmtList(blk.Body, callPos)
		case *ast.IfStmt:
			if blk.Init != nil {
				if v := fl.extractLHSAssignedErrVar(blk.Init, callPos); v != nil {
					found = v
				}
			}
		case *ast.SwitchStmt:
			if blk.Init != nil {
				if v := fl.extractLHSAssignedErrVar(blk.Init, callPos); v != nil {
					found = v
				}
			}
		case *ast.ForStmt:
			if blk.Init != nil {
				if v := fl.extractLHSAssignedErrVar(blk.Init, callPos); v != nil {
					found = v
				}
			}
		}
	})
	return found
}

// errVarNameAt is the name of the error variable the call at pos (its Lparen) assigns its error to,
// or "" when the error goes to a blank, a field or nothing. It is for message text only: unlike
// callErrVar it ignores a later `_ = err`, so it never decides what is tracked.
func (fl *funcLowerer) errVarNameAt(pos token.Pos) string {
	if fl.errNames == nil {
		fl.errNames = make(map[token.Pos]string)
		if fl.fn.Syntax() != nil {
			note := func(stmt ast.Stmt, call ast.Expr) {
				if c, ok := ast.Unparen(call).(*ast.CallExpr); ok {
					if v := fl.extractLHSAssignedErrVar(stmt, c.Lparen); v != nil {
						fl.errNames[c.Lparen] = v.Name()
					}
				}
			}
			walkNoNestedClosures(fl.fn.Syntax(), func(n ast.Node) {
				switch s := n.(type) {
				case *ast.AssignStmt:
					if len(s.Rhs) == 1 {
						note(s, s.Rhs[0])
					}
				case *ast.DeclStmt:
					if gd, ok := s.Decl.(*ast.GenDecl); ok {
						for _, spec := range gd.Specs {
							if vs, ok := spec.(*ast.ValueSpec); ok && len(vs.Values) == 1 {
								note(s, vs.Values[0])
							}
						}
					}
				}
			})
		}
	}
	return fl.errNames[pos]
}

func (fl *funcLowerer) findErrVarInStmtList(stmts []ast.Stmt, callPos token.Pos) *types.Var {
	for i, s := range stmts {
		v := fl.extractLHSAssignedErrVar(s, callPos)
		if v == nil {
			continue
		}
		if fl.stmtListDiscardsWithBlank(stmts[i+1:], v) {
			return nil
		}
		return v
	}
	return nil
}

func (fl *funcLowerer) extractLHSAssignedErrVar(stmt ast.Stmt, callPos token.Pos) *types.Var {
	switch s := stmt.(type) {
	case *ast.AssignStmt:
		if len(s.Rhs) != 1 || len(s.Lhs) == 0 {
			return nil
		}
		call, ok := ast.Unparen(s.Rhs[0]).(*ast.CallExpr)
		if !ok || call.Lparen != callPos {
			return nil
		}
		errLHS := s.Lhs[len(s.Lhs)-1]
		if isBlankIdent(errLHS) {
			return nil
		}
		if id, ok := ast.Unparen(errLHS).(*ast.Ident); ok {
			var v *types.Var
			if dv, ok := fl.pkg.pass.TypesInfo.Defs[id].(*types.Var); ok {
				v = dv
			} else if uv, ok := fl.pkg.pass.TypesInfo.Uses[id].(*types.Var); ok {
				v = uv
			}
			if v != nil && isErrorInterface(v.Type()) && (v.Pkg() == nil || v.Parent() != v.Pkg().Scope()) {
				return v
			}
		}
	case *ast.DeclStmt:
		gd, ok := s.Decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.VAR {
			return nil
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok || len(vs.Values) != 1 || len(vs.Names) == 0 {
				continue
			}
			call, ok := ast.Unparen(vs.Values[0]).(*ast.CallExpr)
			if !ok || call.Lparen != callPos {
				continue
			}
			errID := vs.Names[len(vs.Names)-1]
			if errID.Name == "_" {
				return nil
			}
			if v, ok := fl.pkg.pass.TypesInfo.Defs[errID].(*types.Var); ok && isErrorInterface(v.Type()) {
				return v
			}
		}
	}
	return nil
}

func (fl *funcLowerer) stmtListDiscardsWithBlank(rest []ast.Stmt, target *types.Var) bool {
	for _, s := range rest {
		as, ok := s.(*ast.AssignStmt)
		if !ok {
			if _, isRet := s.(*ast.ReturnStmt); isRet {
				return false
			}
			continue
		}
		// Check `_ = err` before any reassignment to `err`.
		for i, lhs := range as.Lhs {
			if isBlankIdent(lhs) && i < len(as.Rhs) {
				if id, ok := ast.Unparen(as.Rhs[i]).(*ast.Ident); ok && fl.pkg.pass.TypesInfo.Uses[id] == target {
					return true
				}
			}
			if id, ok := ast.Unparen(lhs).(*ast.Ident); ok {
				if fl.pkg.pass.TypesInfo.Uses[id] == target || fl.pkg.pass.TypesInfo.Defs[id] == target {
					return false
				}
			}
		}
	}
	return false
}

// blockLineIndex maps each source line that carries an instruction to the first block (in block
// order) holding one, with the lines ascending. It is built once per function so that locating a
// block for a position is a binary search rather than a walk over every instruction.
type blockLineIndex struct {
	lines []int
	block []int
}

func (fl *funcLowerer) buildBlockLineIndex() *blockLineIndex {
	first := make(map[int]int)
	for bi, b := range fl.fn.Blocks {
		if b == fl.fn.Recover {
			continue
		}
		for _, ins := range b.Instrs {
			p := ins.Pos()
			if !p.IsValid() {
				continue
			}
			ln := fl.pkg.pass.Fset.Position(p).Line
			if _, seen := first[ln]; !seen {
				first[ln] = bi
			}
		}
	}
	idx := &blockLineIndex{lines: make([]int, 0, len(first))}
	for ln := range first {
		idx.lines = append(idx.lines, ln)
	}
	sort.Ints(idx.lines)
	idx.block = make([]int, len(idx.lines))
	for i, ln := range idx.lines {
		idx.block[i] = first[ln]
	}
	return idx
}

// findBlockForPos returns the block holding the instruction nearest to target's line; on equal
// distance the earlier block wins, and with no positioned instruction it is block 0.
func (fl *funcLowerer) findBlockForPos(target token.Pos) int {
	if fl.lineIdx == nil {
		fl.lineIdx = fl.buildBlockLineIndex()
	}
	idx := fl.lineIdx
	line := fl.pkg.pass.Fset.Position(target).Line
	i := sort.SearchInts(idx.lines, line)
	best, bestDist := 0, 1<<30
	consider := func(j int) {
		if j < 0 || j >= len(idx.lines) {
			return
		}
		d := idx.lines[j] - line
		if d < 0 {
			d = -d
		}
		if d < bestDist || (d == bestDist && idx.block[j] < best) {
			best, bestDist = idx.block[j], d
		}
	}
	consider(i - 1)
	consider(i)
	return best
}

func isLocalCellAlloc(alloc *ssa.Alloc) bool {
	if alloc.Referrers() == nil {
		return false
	}
	// A local variable cell has Store(Addr==alloc) or UnOp(MUL, alloc) as its primary uses,
	// whereas a composite literal `&MyErr{Field: "x"}` is passed to FieldAddr, MakeInterface, Return, etc.
	hasCellLoadOrStore := false
	for _, ref := range *alloc.Referrers() {
		switch r := ref.(type) {
		case *ssa.DebugRef:
			continue
		case *ssa.Store:
			if r.Addr == alloc {
				hasCellLoadOrStore = true
			} else {
				return false
			}
		case *ssa.UnOp:
			if r.Op == token.MUL && r.X == alloc {
				hasCellLoadOrStore = true
			}
		case *ssa.MakeClosure:
			// Closure-captured local variable cell!
			hasCellLoadOrStore = true
		default:
			return false
		}
	}
	return hasCellLoadOrStore
}

func countLiveReferrers(v ssa.Value) int {
	if v == nil || v.Referrers() == nil {
		return 0
	}
	n := 0
	for _, r := range *v.Referrers() {
		if _, dbg := r.(*ssa.DebugRef); dbg {
			continue
		}
		n++
	}
	return n
}

func isExplicitBlankAssignAt(pass *analysis.Pass, syntax ast.Node, callPos token.Pos) bool {
	if syntax == nil {
		return false
	}
	found := false
	callLine := pass.Fset.Position(callPos).Line
	walkNoNestedClosures(syntax, func(n ast.Node) {
		if found {
			return
		}
		as, ok := n.(*ast.AssignStmt)
		if !ok || len(as.Rhs) != 1 || len(as.Lhs) != 1 || !isBlankIdent(as.Lhs[0]) {
			return
		}
		if call, ok := ast.Unparen(as.Rhs[0]).(*ast.CallExpr); ok {
			if call.Lparen == callPos || pass.Fset.Position(call.Lparen).Line == callLine {
				found = true
			}
		}
	})
	return found
}

func methodReceiverVal(cc *ssa.CallCommon) ssa.Value {
	if cc.IsInvoke() {
		return cc.Value
	}
	if callee := cc.StaticCallee(); callee != nil && callee.Signature.Recv() != nil && len(cc.Args) > 0 {
		return cc.Args[0]
	}
	return nil
}

func isWriteMutatingMethod(cc *ssa.CallCommon) bool {
	var name string
	var recvType types.Type
	if cc.IsInvoke() && cc.Method != nil {
		name = cc.Method.Name()
		if cc.Value != nil {
			recvType = cc.Value.Type()
		}
	} else if callee := cc.StaticCallee(); callee != nil && callee.Signature.Recv() != nil {
		name = callee.Name()
		recvType = callee.Signature.Recv().Type()
	}
	if recvType == nil {
		return false
	}
	switch name {
	case "Write", "WriteString", "WriteByte", "WriteRune", "WriteAt", "ReadFrom", "Flush", "Sync":
		obj, _, _ := types.LookupFieldOrMethod(recvType, true, nil, "Close")
		_, hasClose := obj.(*types.Func)
		return hasClose
	}
	return false
}

func isWritableResourceProducer(cc *ssa.CallCommon) bool {
	callee := cc.StaticCallee()
	if callee == nil || callee.Pkg == nil || callee.Pkg.Pkg == nil {
		return false
	}
	pkgPath := callee.Pkg.Pkg.Path()
	name := callee.Name()

	switch pkgPath {
	case "os":
		switch name {
		case "Create", "CreateTemp":
			return true
		case "OpenFile":
			// os.OpenFile(name, flag, perm): O_RDONLY is 0; any non-zero write/create/append/trunc flag makes it writable!
			if len(cc.Args) >= 2 {
				if c, ok := cc.Args[1].(*ssa.Const); ok && c.Value != nil && c.Value.Kind() == constant.Int {
					if v, ok := constant.Int64Val(c.Value); ok {
						// O_WRONLY=1, O_RDWR=2, O_APPEND, O_CREATE, O_TRUNC: any non-zero flag except O_CLOEXEC-only
						return v != 0
					}
				}
				return true
			}
		}
	case "bufio":
		return name == "NewWriter" || name == "NewWriterSize"
	case "compress/gzip", "compress/zlib", "compress/flate":
		return strings.HasPrefix(name, "NewWriter")
	case "archive/zip", "archive/tar", "encoding/csv", "mime/multipart":
		return name == "NewWriter"
	}
	return false
}

func isIOReaderRead(cc *ssa.CallCommon) bool {
	var name string
	var sig *types.Signature
	if cc.IsInvoke() && cc.Method != nil {
		name = cc.Method.Name()
		sig, _ = cc.Method.Type().(*types.Signature)
	} else if callee := cc.StaticCallee(); callee != nil && callee.Signature.Recv() != nil {
		name = callee.Name()
		sig = callee.Signature
	}
	if name != "Read" || sig == nil || sig.Params().Len() != 1 || sig.Results().Len() != 2 {
		return false
	}
	sl, ok := sig.Params().At(0).Type().Underlying().(*types.Slice)
	if !ok {
		return false
	}
	basic, ok := sl.Elem().Underlying().(*types.Basic)
	return ok && basic.Kind() == types.Byte && isErrorInterface(sig.Results().At(1).Type())
}

// callEnds says how a call that never returns to its caller ends the goroutine, which decides
// whether the deferred calls of the functions on its stack run.
type callEnds uint8

const (
	// callReturns is any call that comes back.
	callReturns callEnds = iota
	// callExitsProcess ends the whole process: os.Exit and log.Fatal*, as functions or methods of
	// *log.Logger. No deferred call runs.
	callExitsProcess
	// callUnwinds leaves the function by unwinding its stack: runtime.Goexit, panic through
	// log.Panic*, and testing's Fatal, Fatalf and FailNow (which call runtime.Goexit). Deferred
	// calls run.
	callUnwinds
)

func noReturnKindOf(cc *ssa.CallCommon) callEnds {
	var pkgPath, typeName, fnName string
	if cc.IsInvoke() && cc.Method != nil {
		fnName = cc.Method.Name()
		if cc.Value != nil {
			typeName = types.TypeString(cc.Value.Type(), nil)
		}
	} else if callee := cc.StaticCallee(); callee != nil {
		fnName = callee.Name()
		if callee.Pkg != nil && callee.Pkg.Pkg != nil {
			pkgPath = callee.Pkg.Pkg.Path()
		}
		if callee.Signature.Recv() != nil {
			typeName = types.TypeString(callee.Signature.Recv().Type(), nil)
		}
	}
	if pkgPath == "os" && fnName == "Exit" {
		return callExitsProcess
	}
	if pkgPath == "log" && strings.HasPrefix(fnName, "Fatal") {
		return callExitsProcess
	}
	if pkgPath == "runtime" && fnName == "Goexit" {
		return callUnwinds
	}
	if pkgPath == "log" && strings.HasPrefix(fnName, "Panic") {
		return callUnwinds
	}
	if strings.Contains(typeName, "testing.") && (fnName == "Fatal" || fnName == "Fatalf" || fnName == "FailNow") {
		return callUnwinds
	}
	return callReturns
}

// blocksWhereDefersRun marks the blocks from which the deferred calls can run. It is false only
// where some path ends in a process exit and no path ends any other way, which is the card's
// ruling: deferred calls do not run after os.Exit or log.Fatal*, and do after a return, a panic or
// an unwinding call. A block that can only loop or wait forever has no exit either, so it keeps
// true (any call in it may panic); a loop that can also leave through an exit is judged by its
// exits, so spinning is not counted as a way to run the deferred calls.
func blocksWhereDefersRun(fn *ssa.Function) []bool {
	runs, _ := blocksWhereDefersRunWork(fn)
	return runs
}

// blocksWhereDefersRunWork computes the answer of blocksWhereDefersRun and the work it took, in
// blocks and edges visited, which tests bound. Two reverse reachability passes, each visiting a
// block once and an edge once: from the blocks whose first never-returning call unwinds or that
// end a path with no successor (a return, a panic), and from the blocks whose first never-returning
// call exits the process. A block that reaches the first set runs deferred calls; a block that
// reaches neither is a closed loop and runs them too; the rest reach only exits.
func blocksWhereDefersRunWork(fn *ssa.Function) ([]bool, uint64) {
	n := len(fn.Blocks)
	toEnd := make([]bool, n)
	toExit := make([]bool, n)
	exits := make([]bool, n)
	work := uint64(n)
	var endQueue, exitQueue []int
	for i, b := range fn.Blocks {
		kind := callReturns
		for _, ins := range b.Instrs {
			if call, ok := ins.(*ssa.Call); ok {
				if kind = noReturnKindOf(&call.Call); kind != callReturns {
					break
				}
			}
		}
		switch {
		case kind == callExitsProcess:
			exits[i], toExit[i] = true, true
			exitQueue = append(exitQueue, i)
		case kind == callUnwinds || len(b.Succs) == 0:
			toEnd[i] = true
			endQueue = append(endQueue, i)
		}
	}
	walk := func(queue []int, seen []bool) {
		for len(queue) > 0 {
			b := queue[len(queue)-1]
			queue = queue[:len(queue)-1]
			for _, p := range fn.Blocks[b].Preds {
				work++
				if !seen[p.Index] && !exits[p.Index] {
					seen[p.Index] = true
					queue = append(queue, p.Index)
				}
			}
		}
	}
	walk(endQueue, toEnd)
	walk(exitQueue, toExit)
	runs := make([]bool, n)
	for i := range runs {
		runs[i] = toEnd[i] || !toExit[i]
	}
	return runs, work
}

func isStdlibInfallibleConstructor(pkgPath, name string) bool {
	return pkgPath == "errors" && name == "New"
}

func isGuardComparison(bin *ssa.BinOp) bool {
	switch bin.Op {
	case token.EQL, token.NEQ, token.LSS, token.LEQ, token.GTR, token.GEQ:
		if c, ok := bin.X.(*ssa.Const); ok && (c.IsNil() || isIntConstVal(c, 0) || isIntConstVal(c, 1)) {
			return true
		}
		if c, ok := bin.Y.(*ssa.Const); ok && (c.IsNil() || isIntConstVal(c, 0) || isIntConstVal(c, 1)) {
			return true
		}
		if isErrorInterface(bin.X.Type()) || isErrorInterface(bin.Y.Type()) {
			return true
		}
	}
	return false
}

func isNonNilErrorSentinelCompare(bin *ssa.BinOp) bool {
	if bin.Op != token.EQL && bin.Op != token.NEQ {
		return false
	}
	if c, ok := bin.X.(*ssa.Const); ok && c.IsNil() {
		return false
	}
	if c, ok := bin.Y.(*ssa.Const); ok && c.IsNil() {
		return false
	}
	return isErrorInterface(bin.X.Type()) || isErrorInterface(bin.Y.Type())
}

func isIntConstVal(v ssa.Value, want int64) bool {
	c, ok := v.(*ssa.Const)
	if !ok || c.Value == nil || c.Value.Kind() != constant.Int {
		return false
	}
	got, exact := constant.Int64Val(c.Value)
	return exact && got == want
}

func isBasicValueUse(t types.Type) bool {
	if t == nil {
		return false
	}
	_, ok := t.Underlying().(*types.Basic)
	return ok
}

func bestUserPosInBlock(b *ssa.BasicBlock, fn *ssa.Function) token.Pos {
	for i := len(b.Instrs) - 1; i >= 0; i-- {
		if p := b.Instrs[i].Pos(); p.IsValid() {
			return p
		}
	}
	if fn.Syntax() != nil {
		return fn.Syntax().Pos()
	}
	return fn.Pos()
}

func describeCallCommon(cc *ssa.CallCommon) string {
	if cc.IsInvoke() && cc.Method != nil {
		return cc.Method.Name() + "()"
	}
	if callee := cc.StaticCallee(); callee != nil {
		if callee.Pkg != nil && callee.Pkg.Pkg != nil {
			return callee.Pkg.Pkg.Name() + "." + callee.Name() + "()"
		}
		return callee.Name() + "()"
	}
	return "call()"
}

// ssaValName is the source name of a variable cell or parameter, bare. The formatters in
// errcheck.go quote a name once; describeSSAVal quotes it for the messages that interpolate a
// description unquoted.
func ssaValName(v ssa.Value) (string, bool) {
	switch x := v.(type) {
	case *ssa.Alloc:
		return x.Comment, x.Comment != ""
	case *ssa.Parameter:
		return x.Name(), x.Name() != ""
	}
	return "", false
}

// cellSiteName is the detail of a site that stores into a variable cell: the bare variable name.
func cellSiteName(v ssa.Value) string {
	if name, ok := ssaValName(v); ok {
		return name
	}
	return "companion value"
}

func describeSSAVal(v ssa.Value) string {
	if x, ok := v.(*ssa.Extract); ok {
		if call, ok := x.Tuple.(*ssa.Call); ok {
			return "result of " + describeCallCommon(&call.Call)
		}
	}
	if name, ok := ssaValName(v); ok {
		return "'" + name + "'"
	}
	return "companion value"
}
