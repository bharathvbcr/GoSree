package ownership

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/internal/kinds"
)

// validateImm decides which //gosree:imm annotations hold. An imm type must be a struct whose fields
// are all unexported (so only its own package can write them) and all shareable, except fields
// annotated //gosree:guarded_by, which may have any type: SAFE009 checks every access to them under the
// struct's own mutex. Validity is computed to a fixpoint because a field may point to another imm
// type of the same package.
func (st *state) validateImm() {
	st.imm = map[*types.TypeName]bool{}
	for tn := range st.ix.ImmTypes {
		st.imm[tn] = true
	}
	problems := map[*types.TypeName]string{}
	for changed := true; changed; {
		changed = false
		cls := kinds.NewClassifier(func(tn *types.TypeName) bool {
			if tn.Pkg() == st.pass.Pkg {
				return st.imm[tn]
			}
			var f ImmFact
			return st.pass.ImportObjectFact(tn, &f) && f.Imm
		})
		for _, tn := range slices.SortedFunc(maps.Keys(st.imm), func(a, b *types.TypeName) int {
			return cmp.Or(cmp.Compare(st.ix.ImmTypes[a], st.ix.ImmTypes[b]), strings.Compare(a.Name(), b.Name()))
		}) {
			if !st.imm[tn] {
				continue
			}
			if msg := immShapeProblem(tn, cls, st.ix.Guarded); msg != "" {
				st.imm[tn] = false
				problems[tn] = msg
				changed = true
			}
		}
	}
	for _, tn := range slices.SortedFunc(maps.Keys(st.imm), func(a, b *types.TypeName) int {
		return cmp.Or(cmp.Compare(st.ix.ImmTypes[a], st.ix.ImmTypes[b]), strings.Compare(a.Name(), b.Name()))
	}) {
		if !st.imm[tn] {
			continue
		}
		if msg := immPromotedExportedProblem(tn, st.ix.Guarded); msg != "" {
			problems[tn] = msg
		}
	}
	bad := slices.SortedFunc(maps.Keys(problems), func(a, b *types.TypeName) int {
		return cmp.Or(cmp.Compare(st.ix.ImmTypes[a], st.ix.ImmTypes[b]), strings.Compare(a.Name(), b.Name()))
	})
	for _, tn := range bad {
		prefix := annot.Prefix + "imm"
		st.report(st.ix.ImmTypes[tn], Imm, fmt.Sprintf("%s type %s is not immutable: %s", prefix, tn.Name(), problems[tn]))
	}
}

// immPromotedExportedProblem walks embedded structs recursively to detect exported fields promoted
// from unexported embedded structs (e.g. `type inner struct{ Port int }; type Config struct{ inner }`).
func immPromotedExportedProblem(tn *types.TypeName, guarded map[*types.Var]*types.Var) string {
	s, ok := tn.Type().Underlying().(*types.Struct)
	if !ok {
		return ""
	}
	return walkEmbeddedExported("", s, guarded, map[types.Type]bool{types.Unalias(tn.Type()): true})
}

func walkEmbeddedExported(prefix string, s *types.Struct, guarded map[*types.Var]*types.Var, seen map[types.Type]bool) string {
	for f := range s.Fields() {
		if guarded[f.Origin()] != nil {
			continue
		}
		if !f.Embedded() {
			continue
		}
		ft := types.Unalias(f.Type())
		if p, ok := ft.Underlying().(*types.Pointer); ok {
			ft = types.Unalias(p.Elem())
		}
		if seen[ft] {
			continue
		}
		es, ok := ft.Underlying().(*types.Struct)
		if !ok {
			continue
		}
		seen[ft] = true
		path := f.Name()
		if prefix != "" {
			path = prefix + "." + f.Name()
		}
		for ef := range es.Fields() {
			if ef.Exported() {
				return fmt.Sprintf("field %s.%s is exported, so other packages could write it", path, ef.Name())
			}
		}
		if prob := walkEmbeddedExported(path, es, guarded, seen); prob != "" {
			return prob
		}
	}
	return ""
}

func immNestedProblem(fieldPath string, fieldType, curType, rootNamed types.Type, cls *kinds.Classifier, seen map[types.Type]bool) string {
	cur := types.Unalias(curType)
	if seen[cur] {
		return ""
	}
	if _, isNamed := cur.(*types.Named); isNamed && cur != rootNamed {
		return ""
	}
	seen[cur] = true
	switch u := cur.Underlying().(type) {
	case *types.Chan:
		if !cls.Shareable(u.Elem()) {
			return fmt.Sprintf("field %s has type %s", fieldPath, fieldType)
		}
		if prob := immNestedProblem(fieldPath, fieldType, u.Elem(), rootNamed, cls, seen); prob != "" {
			return prob
		}
	case *types.Array:
		if prob := immNestedProblem(fieldPath, fieldType, u.Elem(), rootNamed, cls, seen); prob != "" {
			return prob
		}
	case *types.Struct:
		for sf := range u.Fields() {
			subPath := fieldPath + "." + sf.Name()
			if sf.Exported() {
				return fmt.Sprintf("field %s is exported, so other packages could write it", subPath)
			}
			if prob := immNestedProblem(subPath, sf.Type(), sf.Type(), rootNamed, cls, seen); prob != "" {
				return prob
			}
		}
	}
	return ""
}

func immShapeProblem(tn *types.TypeName, cls *kinds.Classifier, guarded map[*types.Var]*types.Var) string {
	if _, isNamed := tn.Type().(*types.Named); !isNamed {
		return "it must be a defined struct type"
	}
	s, ok := tn.Type().Underlying().(*types.Struct)
	if !ok {
		return "it must be a struct type"
	}
	for f := range s.Fields() {
		if f.Exported() {
			return fmt.Sprintf("field %s is exported, so other packages could write it", f.Name())
		}
		if guarded[f.Origin()] != nil {
			continue
		}
		if prob := immNestedProblem(f.Name(), f.Type(), f.Type(), tn.Type(), cls, map[types.Type]bool{}); prob != "" {
			return prob
		}
		if !cls.Shareable(f.Type()) {
			return fmt.Sprintf("field %s has type %s, which can hold shared mutable memory (imm fields may be pointer-free values, strings, pointers to imm types, or shared-by-design types)", f.Name(), f.Type())
		}
	}
	return ""
}

func (st *state) isImmNamed(t types.Type) bool {
	n, ok := types.Unalias(t).(*types.Named)
	if !ok {
		return false
	}
	tn := n.Origin().Obj()
	if tn.Pkg() == st.pass.Pkg {
		return st.imm[tn]
	}
	var f ImmFact
	return st.pass.ImportObjectFact(tn, &f) && f.Imm
}

func pointee(t types.Type) types.Type {
	if p, ok := t.Underlying().(*types.Pointer); ok {
		return p.Elem()
	}
	return nil
}

// checkImmStores reports SAFE005 for writes into frozen (//gosree:imm) regions outside their
// composite literal using the unified frozen Steensgaard alias graph, for taking the address of
// an imm variable, and for mutable borrows targeting fields of immutable types.
func (st *state) checkImmStores(fn *ssa.Function) {
	fg := st.buildFrozenGraph(fn)
	st.checkFrozenWrites(fg)
	forEachInstr(fn, func(ins ssa.Instruction) {
		if a, ok := ins.(*ssa.Alloc); ok {
			st.checkImmAddr(a)
		}
	})
	st.checkImmBorrows(fn)
}

// frozenNodes returns every class in g reachable along forward pointee chains (pointsTo) from any
// evFrozen event, mapped to its deterministic imm type (or nil when imported via FuncFact without
// a local type name).
func (g *graph) frozenNodes() map[*node]types.Type {
	out := map[*node]types.Type{}
	if g == nil || !g.frozen {
		return out
	}
	// Collect unique root nodes in deterministic order: params, freevars, then instructions.
	seenRoots := map[*node]bool{}
	visit := func(v ssa.Value) {
		n := g.nodes[v]
		if n == nil {
			return
		}
		r := n.find()
		if seenRoots[r] {
			return
		}
		seenRoots[r] = true
		var found bool
		var immT types.Type
		for _, e := range r.events {
			if e.kind == evFrozen {
				found = true
				if immT == nil && e.immType != nil {
					immT = e.immType
				}
			}
		}
		if !found {
			return
		}
		for _, c := range g.pointsTo(r) {
			if cur, ok := out[c]; !ok || (cur == nil && immT != nil) {
				out[c] = immT
			}
		}
	}
	for _, p := range g.fn.Params {
		visit(p)
	}
	for _, fv := range g.fn.FreeVars {
		visit(fv)
	}
	for _, b := range g.fn.Blocks {
		for _, ins := range b.Instrs {
			if v, ok := ins.(ssa.Value); ok {
				visit(v)
			}
		}
	}
	return out
}

// immInValueType returns the first imm type a value of type t holds by value (t itself, an array
// element, or a field that is not guarded), or nil. The answer depends on the type alone, so it is
// kept for the pass: the search used to start again at every store and to stop after 16 types,
// which made any struct with more field types than that look free of imm values.
func (st *state) immInValueType(t types.Type) types.Type {
	if t == nil {
		return nil
	}
	if it, ok := st.immIn[t]; ok {
		return it
	}
	if st.immIn == nil {
		st.immIn = map[types.Type]types.Type{}
	}
	// A value cannot hold itself, so a type met again while it is being searched (only possible in
	// code that does not type-check) adds nothing.
	st.immIn[t] = nil
	var it types.Type
	if st.isImmNamed(t) {
		it = t
	} else {
		switch u := t.Underlying().(type) {
		case *types.Array:
			it = st.immInValueType(u.Elem())
		case *types.Struct:
			for i := 0; i < u.NumFields() && it == nil; i++ {
				if f := u.Field(i); st.ix.Guarded[f.Origin()] == nil {
					it = st.immInValueType(f.Type())
				}
			}
		}
	}
	st.immIn[t] = it
	return it
}

// checkFrozenWrites emits SAFE005 for every non-complit evWrite in fg that targets a frozen region.
func (st *state) checkFrozenWrites(fg *graph) {
	frozenMap := fg.frozenNodes()
	if len(frozenMap) == 0 {
		return
	}
	type writeItem struct {
		node *node
		ev   event
	}
	var writes []writeItem
	seenRoots := map[*node]bool{}
	collect := func(v ssa.Value) {
		n := fg.nodes[v]
		if n == nil {
			return
		}
		r := n.find()
		if seenRoots[r] {
			return
		}
		seenRoots[r] = true
		for _, e := range r.events {
			if e.kind == evWrite {
				writes = append(writes, writeItem{node: r, ev: e})
			}
		}
	}
	for _, p := range fg.fn.Params {
		collect(p)
	}
	for _, fv := range fg.fn.FreeVars {
		collect(fv)
	}
	for _, b := range fg.fn.Blocks {
		for _, ins := range b.Instrs {
			if v, ok := ins.(ssa.Value); ok {
				collect(v)
			}
		}
	}
	slices.SortStableFunc(writes, func(a, b writeItem) int {
		return cmp.Or(st.comparePos(a.ev.pos, b.ev.pos), strings.Compare(a.ev.desc, b.ev.desc))
	})
	frozenSet := make(map[*node]bool, len(frozenMap))
	for c := range frozenMap {
		frozenSet[c] = true
	}
	for _, w := range writes {
		e := w.ev
		var (
			immType  types.Type
			isFrozen bool
		)
		if !e.callWrite {
			immType, isFrozen = frozenMap[w.node.find()]
		} else {
			if fg.formatsOnly(e, frozenSet) {
				continue
			}
			for _, c := range fg.pointsTo(w.node.find()) {
				if it, ok := frozenMap[c]; ok {
					immType, isFrozen = it, true
					break
				}
			}
		}
		if !isFrozen {
			continue
		}
		if st.isComplitInitWrite(e.instr, e.writeAddr) {
			continue
		}
		if !e.callWrite {
			if store, ok := e.instr.(*ssa.Store); ok {
				if a, ok := store.Addr.(*ssa.Alloc); ok && a.Comment != "complit" && a.Comment != "new" {
					if !fg.allocEscapedBefore(a, store) {
						continue
					}
				}
			}
		}
		pos := e.pos
		if !pos.IsValid() && e.writeAddr != nil {
			pos = e.writeAddr.Pos()
		}
		if !e.callWrite {
			if store, ok := e.instr.(*ssa.Store); ok {
				if pt := pointee(store.Addr.Type()); pt != nil && st.immInValueType(pt) != nil {
					st.report(pos, Imm, fmt.Sprintf("store through a *%s overwrites an immutable value", typeName(pt)))
					continue
				}
			}
		}
		if fa, ok := e.writeAddr.(*ssa.FieldAddr); ok {
			if pt := pointee(fa.X.Type()); pt != nil && st.isImmNamed(pt) {
				immType = pt
			}
		}
		name := "immutable memory"
		if immType != nil {
			name = typeName(immType)
		}
		prefix := annot.Prefix + "imm"
		st.report(pos, Imm, fmt.Sprintf("write to a field of %s, which is %s; imm values are only written by their composite literal", name, prefix))
	}
}

// isComplitInitWrite reports whether ins writing through addr is part of a composite literal's own
// initialization.
func (st *state) isComplitInitWrite(ins ssa.Instruction, addr ssa.Value) bool {
	if addr == nil {
		return false
	}
	if a, ok := addr.(*ssa.Alloc); ok {
		return a.Comment == "complit" && st.inComplit(a, ins.Pos())
	}
	// Walk direct field/index/slice derivations back to a complit Alloc of an imm type.
	x := addr
	firstPos := token.NoPos
	seen := map[ssa.Value]bool{}
	for x != nil && !seen[x] {
		seen[x] = true
		switch a := x.(type) {
		case *ssa.FieldAddr:
			if !firstPos.IsValid() {
				firstPos = a.Pos()
			}
			x = a.X
		case *ssa.IndexAddr:
			if !firstPos.IsValid() {
				firstPos = a.Pos()
			}
			x = a.X
		case *ssa.Slice:
			if !firstPos.IsValid() {
				firstPos = a.Pos()
			}
			x = a.X
		case *ssa.ChangeType:
			x = a.X
		case *ssa.Convert:
			x = a.X
		case *ssa.Alloc:
			if a.Comment != "complit" {
				return false
			}
			pt := pointee(a.Type())
			if pt == nil || !st.isImmNamed(pt) {
				return false
			}
			pos := firstPos
			if !pos.IsValid() {
				pos = ins.Pos()
			}
			return st.inComplit(a, pos)
		default:
			return false
		}
	}
	return false
}

// allocEscapedBefore reports whether local variable alloc has been captured by a closure or had its
// address/element-address taken by an instruction that can reach store in the CFG.
func (g *graph) allocEscapedBefore(a *ssa.Alloc, store *ssa.Store) bool {
	if a.Referrers() == nil {
		return false
	}
	for _, r := range *a.Referrers() {
		switch r := r.(type) {
		case *ssa.Store:
			if r.Addr == a {
				continue
			}
			if g.canReach(r, store) {
				return true
			}
		case *ssa.UnOp:
			if r.Op == token.MUL {
				continue
			}
			if g.canReach(r, store) {
				return true
			}
		case *ssa.DebugRef:
			continue
		case *ssa.MakeClosure:
			if slices.Contains(r.Bindings, ssa.Value(a)) && g.canReach(r, store) {
				return true
			}
		case *ssa.FieldAddr:
			if !onlyReads(r) && g.canReach(r, store) {
				return true
			}
		default:
			if ins, ok := r.(ssa.Instruction); ok && g.canReach(ins, store) {
				return true
			}
		}
	}
	return false
}

// canReach reports whether instruction to is reachable from instruction from in the function CFG.
func (g *graph) canReach(from, to ssa.Instruction) bool {
	if from == nil || to == nil || from.Block() == nil || to.Block() == nil {
		return false
	}
	if from.Block() == to.Block() && g.idxOf(from) < g.idxOf(to) {
		return true
	}
	seen := map[*ssa.BasicBlock]bool{}
	queue := append([]*ssa.BasicBlock(nil), from.Block().Succs...)
	for len(queue) > 0 {
		b := queue[0]
		queue = queue[1:]
		if b == to.Block() {
			return true
		}
		if seen[b] {
			continue
		}
		seen[b] = true
		queue = append(queue, b.Succs...)
	}
	return false
}

func (st *state) checkImmAddr(a *ssa.Alloc) {
	if a.Comment == "complit" {
		return
	}
	t := pointee(a.Type())
	if t == nil || !st.isImmNamed(t) {
		return
	}
	for _, r := range *a.Referrers() {
		switch r := r.(type) {
		case *ssa.Store:
			if r.Addr == a {
				continue
			}
		case *ssa.UnOp:
			if r.Op == token.MUL {
				continue
			}
		case *ssa.DebugRef, *ssa.MakeClosure:
			continue
		case *ssa.FieldAddr:
			if onlyReads(r) {
				continue
			}
		}
		prefix := annot.Prefix + "imm"
		st.report(posOf(r, r), Imm, fmt.Sprintf("taking the address of %s, a variable of %s type %s, exposes it to reassignment; construct shared imm values with &%s{...}",
			describe(a), prefix, typeName(t), typeName(t)))
		return
	}
}

func unparen(e ast.Expr) ast.Expr {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok {
			return e
		}
		e = p.X
	}
}

func (st *state) checkImmBorrows(fn *ssa.Function) {
	syntax := fn.Syntax()
	if syntax == nil {
		return
	}
	ast.Inspect(syntax, func(n ast.Node) bool {
		switch stmt := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range stmt.Lhs {
				id, ok := unparen(lhs).(*ast.Ident)
				if !ok {
					continue
				}
				vr, _ := st.pass.TypesInfo.Defs[id].(*types.Var)
				if vr == nil {
					vr, _ = st.pass.TypesInfo.Uses[id].(*types.Var)
				}
				isMutBorrow := (vr != nil && st.ix.IsMub(vr)) || st.ix.BorrowAt(stmt.Pos()) == annot.BorrowMut
				if !isMutBorrow {
					continue
				}
				if i < len(stmt.Rhs) {
					st.checkMutBorrowExpr(stmt.Pos(), stmt.Rhs[i])
				}
			}
		case *ast.ValueSpec:
			for i, name := range stmt.Names {
				vr, _ := st.pass.TypesInfo.Defs[name].(*types.Var)
				isMutBorrow := (vr != nil && st.ix.IsMub(vr)) || st.ix.BorrowAt(stmt.Pos()) == annot.BorrowMut
				if !isMutBorrow {
					continue
				}
				if i < len(stmt.Values) {
					st.checkMutBorrowExpr(stmt.Pos(), stmt.Values[i])
				}
			}
		case *ast.CallExpr:
			tv := st.pass.TypesInfo.TypeOf(stmt.Fun)
			if sig, ok := tv.(*types.Signature); ok {
				for i, arg := range stmt.Args {
					if i < sig.Params().Len() {
						param := sig.Params().At(i)
						if st.ix.IsMub(param) {
							st.checkMutBorrowExpr(arg.Pos(), arg)
						}
					}
				}
			}
		}
		return true
	})
}

func (st *state) checkMutBorrowExpr(pos token.Pos, expr ast.Expr) {
	switch e := unparen(expr).(type) {
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			x := unparen(e.X)
			if sel, ok := x.(*ast.SelectorExpr); ok {
				if imm := st.enclosingImmType(sel.X); imm != nil {
					st.report(pos, Imm, fmt.Sprintf("cannot borrow field of immutable type %s as mutable", typeName(imm)))
				}
			} else if idx, ok := x.(*ast.IndexExpr); ok {
				if imm := st.enclosingImmType(idx.X); imm != nil {
					st.report(pos, Imm, fmt.Sprintf("cannot borrow field of immutable type %s as mutable", typeName(imm)))
				}
			} else {
				tv := st.pass.TypesInfo.TypeOf(x)
				if tv != nil {
					elem := pointee(tv)
					if elem == nil {
						elem = tv
					}
					if st.isImmNamed(elem) {
						st.report(pos, Imm, fmt.Sprintf("cannot borrow immutable type %s as mutable", typeName(elem)))
					}
				}
			}
		}
	case *ast.Ident, *ast.SelectorExpr:
		tv := st.pass.TypesInfo.TypeOf(e)
		if tv != nil {
			elem := pointee(tv)
			if elem == nil {
				elem = tv
			}
			if st.isImmNamed(elem) {
				st.report(pos, Imm, fmt.Sprintf("cannot borrow immutable type %s as mutable", typeName(elem)))
			}
		}
	case *ast.CallExpr:
		tv := st.pass.TypesInfo.TypeOf(e)
		if tv != nil {
			elem := pointee(tv)
			if elem == nil {
				elem = tv
			}
			if st.isImmNamed(elem) {
				st.report(pos, Imm, fmt.Sprintf("cannot borrow immutable type %s as mutable", typeName(elem)))
			}
		}
		for _, arg := range e.Args {
			st.checkMutBorrowExpr(pos, arg)
		}
	}
}

func (st *state) enclosingImmType(expr ast.Expr) types.Type {
	curr := expr
	for curr != nil {
		currExpr := unparen(curr)
		tv := st.pass.TypesInfo.TypeOf(currExpr)
		if tv != nil {
			elem := pointee(tv)
			if elem == nil {
				elem = tv
			}
			if st.isImmNamed(elem) {
				return elem
			}
		}
		switch c := currExpr.(type) {
		case *ast.SelectorExpr:
			curr = c.X
		case *ast.StarExpr:
			curr = c.X
		case *ast.IndexExpr:
			curr = c.X
		default:
			curr = nil
		}
	}
	return nil
}

func onlyReads(v ssa.Value) bool {
	for _, r := range *v.Referrers() {
		switch r := r.(type) {
		case *ssa.UnOp:
			if r.Op != token.MUL {
				return false
			}
		case *ssa.FieldAddr:
			if !onlyReads(r) {
				return false
			}
		case *ssa.DebugRef:
		default:
			return false
		}
	}
	return true
}

func typeName(t types.Type) string {
	if n, ok := types.Unalias(t).(*types.Named); ok {
		return n.Obj().Name()
	}
	return t.String()
}

// inComplit reports whether pos lies inside the composite literal that allocated a.
func (st *state) inComplit(a *ssa.Alloc, pos token.Pos) bool {
	if !pos.IsValid() {
		return false
	}
	lit := st.complitAt(a.Pos())
	return lit != nil && pos >= lit.Lbrace && pos <= lit.Rbrace
}

func (st *state) complitAt(lbrace token.Pos) *ast.CompositeLit {
	for _, f := range st.pass.Files {
		if lbrace < f.FileStart || lbrace > f.FileEnd {
			continue
		}
		var found *ast.CompositeLit
		ast.Inspect(f, func(n ast.Node) bool {
			if found != nil {
				return false
			}
			if cl, ok := n.(*ast.CompositeLit); ok && cl.Lbrace == lbrace {
				found = cl
				return false
			}
			return n == nil || (n.Pos() <= lbrace && lbrace <= n.End())
		})
		return found
	}
	return nil
}
