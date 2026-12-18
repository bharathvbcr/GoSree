package borrow

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// Place models a borrow target as a root allocation/variable plus a struct field projection chain.
// For example, &o.In.A has root `o` and Fields `["In", "A"]`, while &o has Fields `nil`.
// Array/slice indexing truncates field granularity so distinct elements like &arr[0] and &arr[1]
// still conflict (matching Rust's slice/array borrow model).
type Place struct {
	RootVar  *types.Var
	RootVal  ssa.Value
	RootNode *node
	RootName string
	Fields   []string
}

// sameRoot reports whether p1 and p2 refer to the same root allocation or variable.
func (p1 Place) sameRoot(p2 Place) bool {
	if p1.RootVar != nil && p2.RootVar != nil {
		return p1.RootVar == p2.RootVar
	}
	if p1.RootNode != nil && p2.RootNode != nil && p1.RootNode.find() == p2.RootNode.find() {
		return true
	}
	if p1.RootVal != nil && p2.RootVal != nil && p1.RootVal == p2.RootVal {
		return true
	}
	if p1.RootName != "" && p1.RootName == p2.RootName {
		return true
	}
	return false
}

// placesConflict reports whether two places overlap: they share the same root and
// one field projection chain is a prefix of the other (including whole-struct empty chains).
// Disjoint struct fields such as s.A and s.B do not conflict.
func placesConflict(p1, p2 Place) bool {
	if !p1.sameRoot(p2) {
		return false
	}
	n := min(len(p1.Fields), len(p2.Fields))
	for i := range n {
		if p1.Fields[i] != p2.Fields[i] {
			return false
		}
	}
	return true
}

// extractExprPlacePath peels selector/index/slice/paren/star wrappers from expr and returns the
// root identifier and field projection chain (empty if an index/slice projection was crossed).
func extractExprPlacePath(expr ast.Expr) (*ast.Ident, []string) {
	var revFields []string
	indexed := false
	cur := expr
	for {
		switch e := cur.(type) {
		case *ast.ParenExpr:
			cur = e.X
		case *ast.StarExpr:
			cur = e.X
		case *ast.SelectorExpr:
			if !indexed {
				revFields = append(revFields, e.Sel.Name)
			}
			cur = e.X
		case *ast.IndexExpr:
			// Array/slice indexing collapses sub-field granularity so &arr[0] and &arr[1] conflict.
			indexed = true
			revFields = nil
			cur = e.X
		case *ast.SliceExpr:
			indexed = true
			revFields = nil
			cur = e.X
		case *ast.Ident:
			slices.Reverse(revFields)
			return e, revFields
		default:
			return nil, nil
		}
	}
}

// resolveOwnerPlace resolves an AST borrow expression into a Place (root allocation + field chain).
// Alias chains (p := &x; q := p; in := &o.In; t := s[1:]; p := i.(*Pair)) are followed to
// completion using visited-set cycle detection without any hardcoded hop cap.
func (bc *borrowChecker) resolveOwnerPlace(rhs ast.Expr) Place {
	return bc.resolveOwnerPlaceWithFields(rhs, nil)
}

func (bc *borrowChecker) resolveOwnerPlaceWithFields(rhs ast.Expr, suffixFields []string) Place {
	switch e := rhs.(type) {
	case *ast.ParenExpr:
		return bc.resolveOwnerPlaceWithFields(e.X, suffixFields)
	case *ast.StarExpr:
		return bc.resolveOwnerPlaceWithFields(e.X, suffixFields)
	case *ast.SliceExpr:
		// Reslicing loses element-level field granularity.
		return bc.resolveOwnerPlaceWithFields(e.X, nil)
	case *ast.CompositeLit:
		return Place{
			RootName: fmt.Sprintf("<lit@%d>", e.Pos()),
			Fields:   slices.Clone(suffixFields),
		}
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			return bc.resolveOwnerPlaceWithFields(e.X, suffixFields)
		}
	case *ast.CallExpr:
		if len(e.Args) > 0 {
			return bc.resolveOwnerPlaceWithFields(e.Args[0], suffixFields)
		}
	case *ast.SelectorExpr:
		nextFields := make([]string, 0, len(suffixFields)+1)
		nextFields = append(nextFields, e.Sel.Name)
		nextFields = append(nextFields, suffixFields...)
		return bc.resolveOwnerPlaceWithFields(e.X, nextFields)
	case *ast.IndexExpr:
		// Array/slice element indexing collapses field granularity.
		return bc.resolveOwnerPlaceWithFields(e.X, nil)
	case *ast.Ident:
		name := e.Name
		vr := bc.varOfIdent(e)
		fields := slices.Clone(suffixFields)

		// If this ident refers to a previously registered borrow variable, reuse its place
		// and append any additional field projections.
		for _, prev := range bc.borrows {
			if prev.Var != nil {
				match := false
				if vr != nil {
					match = (prev.Var == vr)
				} else if prev.Var.Name() == name {
					match = true
				}
				if match {
					combined := make([]string, 0, len(prev.Place.Fields)+len(fields))
					combined = append(combined, prev.Place.Fields...)
					combined = append(combined, fields...)
					p := prev.Place
					p.Fields = combined
					return p
				}
			}
		}

		// Follow pointer alias, sub-slice, or type-assertion assignments in AST with visited-set
		// cycle detection (no silent hop cap).
		if syntax := bc.fn.Syntax(); syntax != nil {
			type aliasStep struct {
				baseId       *ast.Ident
				prefixFields []string
				dropFields   bool
			}
			extractAliasStep := func(rhsExpr ast.Expr) *aliasStep {
				rhsVal := unparen(rhsExpr)
				if call, ok := rhsVal.(*ast.CallExpr); ok && len(call.Args) > 0 {
					rhsVal = unparen(call.Args[0])
				}
				switch rv := rhsVal.(type) {
				case *ast.UnaryExpr:
					if rv.Op == token.AND {
						baseId, pref := extractExprPlacePath(rv.X)
						if baseId != nil {
							return &aliasStep{baseId: baseId, prefixFields: pref, dropFields: isIndexedExpr(rv.X)}
						}
					}
				case *ast.Ident:
					if tv := bc.pass.TypesInfo.TypeOf(rv); tv != nil {
						if _, isPtr := tv.Underlying().(*types.Pointer); isPtr {
							return &aliasStep{baseId: rv}
						}
					}
				case *ast.SliceExpr:
					if baseId := rootIdent(rv.X); baseId != nil {
						return &aliasStep{baseId: baseId, dropFields: true}
					}
				case *ast.TypeAssertExpr:
					if baseId := rootIdent(rv.X); baseId != nil {
						return &aliasStep{baseId: baseId}
					}
				}
				return nil
			}

			visitedVar := map[*types.Var]bool{}
			visitedName := map[string]bool{}
			for {
				if vr != nil {
					if visitedVar[vr] {
						break
					}
					visitedVar[vr] = true
				} else {
					if visitedName[name] {
						break
					}
					visitedName[name] = true
				}

				var step *aliasStep
				ast.Inspect(syntax, func(n ast.Node) bool {
					if step != nil {
						return false
					}
					switch st := n.(type) {
					case *ast.AssignStmt:
						for idx, lhs := range st.Lhs {
							id, ok := unparen(lhs).(*ast.Ident)
							if !ok {
								continue
							}
							idVar := bc.varOfIdent(id)
							isTarget := false
							if vr != nil && idVar != nil {
								isTarget = (vr == idVar)
							} else if id.Name == name {
								isTarget = true
							}
							if isTarget && idx < len(st.Rhs) {
								if s := extractAliasStep(st.Rhs[idx]); s != nil {
									step = s
									return false
								}
							}
						}
					case *ast.DeclStmt:
						if gd, ok := st.Decl.(*ast.GenDecl); ok && gd.Tok == token.VAR {
							for _, spec := range gd.Specs {
								vs, ok := spec.(*ast.ValueSpec)
								if !ok {
									continue
								}
								for idx, nameId := range vs.Names {
									idVar := bc.varOfIdent(nameId)
									isTarget := false
									if vr != nil && idVar != nil {
										isTarget = (vr == idVar)
									} else if nameId.Name == name {
										isTarget = true
									}
									if isTarget && idx < len(vs.Values) {
										if s := extractAliasStep(vs.Values[idx]); s != nil {
											step = s
											return false
										}
									}
								}
							}
						}
					}
					return true
				})
				if step == nil || step.baseId == nil {
					break
				}
				origName := step.baseId.Name
				origVar := bc.varOfIdent(step.baseId)
				if origName == "" || (origName == name && origVar == vr) {
					break
				}
				if step.dropFields {
					fields = nil
				} else if len(step.prefixFields) > 0 {
					combined := make([]string, 0, len(step.prefixFields)+len(fields))
					combined = append(combined, step.prefixFields...)
					combined = append(combined, fields...)
					fields = combined
				}
				name = origName
				if origVar != nil {
					vr = origVar
				} else {
					vr = nil
				}
			}
		}

		rootVal := bc.findRootSSAVal(name, vr)
		var rootNode *node
		if rootVal != nil {
			rootNode = bc.graph.val(rootVal)
		}
		return Place{
			RootVar:  vr,
			RootVal:  rootVal,
			RootNode: rootNode,
			RootName: name,
			Fields:   fields,
		}
	}
	return Place{RootName: "x"}
}

func isIndexedExpr(expr ast.Expr) bool {
	for {
		switch e := expr.(type) {
		case *ast.ParenExpr:
			expr = e.X
		case *ast.StarExpr:
			expr = e.X
		case *ast.SelectorExpr:
			expr = e.X
		case *ast.IndexExpr, *ast.SliceExpr:
			return true
		default:
			return false
		}
	}
}

func (bc *borrowChecker) findRootSSAVal(name string, vr *types.Var) ssa.Value {
	// 1. If variable identity is known, prefer address-taken allocation in basic blocks
	if vr != nil {
		for _, b := range bc.fn.Blocks {
			for _, ins := range b.Instrs {
				if alloc, ok := ins.(*ssa.Alloc); ok && alloc.Pos() == vr.Pos() {
					return alloc
				}
			}
		}
		for _, l := range bc.fn.Locals {
			if l.Pos() == vr.Pos() {
				return l
			}
		}
		for _, p := range bc.fn.Params {
			if p.Pos() == vr.Pos() || (p.Object() != nil && p.Object() == vr) {
				return p
			}
		}
	}

	// 2. Fallback to lexical name matching only when vr is nil
	for _, b := range bc.fn.Blocks {
		for _, ins := range b.Instrs {
			if alloc, ok := ins.(*ssa.Alloc); ok && alloc.Comment == name {
				return alloc
			}
		}
	}
	for _, l := range bc.fn.Locals {
		if l.Comment == name {
			return l
		}
	}
	for _, p := range bc.fn.Params {
		if p.Name() == name {
			return p
		}
	}
	return nil
}

// resolveOwner is a compatibility wrapper returning the root components of resolveOwnerPlace.
func (bc *borrowChecker) resolveOwner(rhs ast.Expr) (string, *types.Var, ssa.Value) {
	p := bc.resolveOwnerPlace(rhs)
	return p.RootName, p.RootVar, p.RootVal
}

// ssaValCouldDeriveFrom reports whether candidate SSA value `useVal` could carry the value
// produced by `defVal` (directly, through Phis, or through pointer/conversion ops), using a
// visited set so cyclic SSA phi graphs always terminate cleanly.
func ssaValCouldDeriveFrom(useVal, defVal ssa.Value) bool {
	if useVal == nil || defVal == nil {
		return true
	}
	if useVal == defVal {
		return true
	}
	visited := map[ssa.Value]bool{}
	queue := []ssa.Value{useVal}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur == nil || visited[cur] {
			continue
		}
		visited[cur] = true
		if cur == defVal {
			return true
		}
		switch u := cur.(type) {
		case *ssa.Phi:
			queue = append(queue, u.Edges...)
		case *ssa.ChangeType:
			queue = append(queue, u.X)
		case *ssa.Convert:
			queue = append(queue, u.X)
		case *ssa.FieldAddr:
			queue = append(queue, u.X)
		case *ssa.IndexAddr:
			queue = append(queue, u.X)
		case *ssa.Slice:
			queue = append(queue, u.X)
		case *ssa.MakeInterface:
			queue = append(queue, u.X)
		case *ssa.TypeAssert:
			queue = append(queue, u.X)
		case *ssa.UnOp:
			if u.Op == token.MUL {
				// Load from an address-taken variable cell (e.g., *allocB):
				// check stores into u.X.
				if refs := u.X.Referrers(); refs != nil {
					for _, ref := range *refs {
						if st, ok := ref.(*ssa.Store); ok && st.Addr == u.X {
							queue = append(queue, st.Val)
						}
					}
				}
			}
		}
	}
	return false
}

// computeLiveness computes standard backward CFG liveness (liveIn / liveOut per basic block)
// for borrow b, respecting b.Uses and b.Kills.
func (bc *borrowChecker) computeLiveness(b *Borrow) {
	b.liveIn = make(map[*ssa.BasicBlock]bool, len(bc.fn.Blocks))
	b.liveOut = make(map[*ssa.BasicBlock]bool, len(bc.fn.Blocks))
	if b == nil || len(b.Uses) == 0 {
		return
	}
	recreated := bc.borrowRecreatedAtSite(b)
	changed := true
	for changed {
		changed = false
		for i := len(bc.fn.Blocks) - 1; i >= 0; i-- {
			blk := bc.fn.Blocks[i]
			out := false
			for _, succ := range blk.Succs {
				if b.liveIn[succ] {
					out = true
					break
				}
			}
			live := out
			for j := len(blk.Instrs) - 1; j >= 0; j-- {
				ins := blk.Instrs[j]
				if b.Uses[ins] {
					live = true
				}
				if b.Kills[ins] || (recreated && ins == b.Site) {
					live = false
				}
			}
			if out != b.liveOut[blk] || live != b.liveIn[blk] {
				b.liveOut[blk] = out
				b.liveIn[blk] = live
				changed = true
			}
		}
	}
}

// isOwnerBorrowedAt reports whether any tracked borrow of ownerAlloc is active at (pos, ins).
// Used by storage.go so owner allocations are not permanently tainted after borrow expiry.
func (bc *borrowChecker) isOwnerBorrowedAt(ownerAlloc ssa.Value, pos token.Pos, ins ssa.Instruction) bool {
	if bc == nil || ownerAlloc == nil || ins == nil {
		return false
	}
	for _, brw := range bc.borrows {
		if brw.OwnerVal != ownerAlloc {
			continue
		}
		if pos.IsValid() && !bc.mayExecuteAfterBorrow(brw, pos, ins) {
			continue
		}
		if bc.isBorrowActiveAt(brw, pos, ins) {
			return true
		}
	}
	return false
}

// typeMayAliasOwner reports whether a value of type t contains any reference, pointer,
// slice, map, channel, function, interface, or type-parameter that could alias or mutate
// backing storage when copied (e.g. sent on a channel). Pure value types (ints, floats,
// bools, strings, arrays/structs of pure value types) return false.
func typeMayAliasOwner(t types.Type) bool {
	return typeMayAliasOwnerSeen(t, map[types.Type]bool{})
}

func typeMayAliasOwnerSeen(t types.Type, seen map[types.Type]bool) bool {
	if t == nil {
		return true
	}
	if seen[t] {
		return false
	}
	seen[t] = true
	switch u := t.Underlying().(type) {
	case *types.Basic:
		return false
	case *types.Pointer, *types.Slice, *types.Map, *types.Chan, *types.Signature, *types.Interface, *types.TypeParam:
		return true
	case *types.Array:
		return typeMayAliasOwnerSeen(u.Elem(), seen)
	case *types.Struct:
		for i := 0; i < u.NumFields(); i++ {
			if typeMayAliasOwnerSeen(u.Field(i).Type(), seen) {
				return true
			}
		}
		return false
	default:
		return true
	}
}

