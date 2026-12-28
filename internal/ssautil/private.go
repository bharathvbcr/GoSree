package ssautil

import (
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// Memory that a walk back to a package variable leads to, and that is not the variable's.
//
//	c := def
//	c.Env = maps.Clone(c.Env)
//	c.Env[k] = v
//
// writes the clone. This is accepted only where every way to the write replaced the field with memory that is seen
// to be new. A clone is new only at its first level: c.Peers = maps.Clone(c.Peers); c.Peers[k].n++ writes the
// element that def.Peers holds as well. So a question about anything deeper (walkState.deep) has the answer no,
// unless the type of the field has nothing deeper.
//
// The new memory must also not be held by anything else when it is written. So neither the struct nor the field may be
// put anywhere before that (published), and a struct that is a copy of another local one (d := c) is not looked into:
// c.Env is the map that d.Env is.

// Private is what is known of functions without a body here and of calls. A nil function knows nothing.
type Private struct {
	// Field says that the field of result k of fn, a struct, holds memory that fn made for it.
	Field func(fn *ssa.Function, k, field int) bool
	// Address says what call may do with the memory that argument i leads to: write to it, and keep it for later.
	Address func(call *ssa.CallCommon, i int) (writes, keeps bool)
	// GivenBack says that result k of fn is parameter i where that is not nil (ReturnsUnlessNil), and that fn puts what
	// it is given for that parameter nowhere else.
	GivenBack func(fn *ssa.Function, k, i int) bool
	// Known holds what was found for a load of a field of a local struct. It may be nil.
	Known map[*ssa.UnOp]bool
}

// maxPrivateDepth is how many calls and copies are followed from a field to where it was given its value.
const maxPrivateDepth = 8

// maxPrivateUses is how many uses of a struct and its field are compared with each other. With more, nothing is private.
const maxPrivateUses = 100

// field reports whether what field f of the struct v holds is new memory.
func (p *Private) field(v ssa.Value, f int, deep bool) bool {
	s, ok := v.Type().Underlying().(*types.Struct)
	return ok && (!deep || flat(s.Field(f).Type())) && p.fieldOf(v, f, nil, 0)
}

// fieldAt is field for the local struct cell that load reads the field of.
func (p *Private) fieldAt(cell *ssa.Alloc, f int, load *ssa.UnOp, deep bool) bool {
	return (!deep || flat(load.Type())) && p.replaced(cell, f, load, 0)
}

// ResultField reports whether the field f of result k of fn holds new memory at every return.
func (p *Private) ResultField(fn *ssa.Function, k, f int) bool { return p.resultField(fn, k, f, 0) }

func (p *Private) resultField(fn *ssa.Function, k, f, depth int) bool {
	rs := fn.Signature.Results()
	for i := range rs.Len() {
		if t := rs.At(i).Type(); i != k && !isPlain(t) && !types.Identical(t, types.Universe.Lookup("error").Type()) {
			return false // it may be or hold the same memory: return c, c
		}
	}
	return everyReturn(fn, k, func(v ssa.Value, _ *ssa.BasicBlock) bool { return p.fieldOf(v, f, nil, depth) })
}

// fieldOf is field for a struct that is put nowhere but in cell.
func (p *Private) fieldOf(v ssa.Value, f int, cell *ssa.Alloc, depth int) bool {
	if depth > maxPrivateDepth {
		return false
	}
	k, whole := 0, v
	if x, ok := v.(*ssa.Extract); ok {
		v, k = x.Tuple, x.Index
	}
	switch x := v.(type) {
	case *ssa.Const:
		return true // the zero value
	case *ssa.UnOp:
		from, ok := x.X.(*ssa.Alloc)
		return ok && cell == nil && x.Op == token.MUL && p.replaced(from, f, x, depth+1)
	case *ssa.Call:
		callee := x.Call.StaticCallee()
		if callee == nil || !p.keptIn(whole, cell, f, map[ssa.Value]bool{}) {
			return false
		}
		if len(callee.Blocks) == 0 {
			return p.Field != nil && p.Field(callee, k, f)
		}
		return p.resultField(callee, k, f, depth+1)
	}
	return false
}

// replaced reports whether field f of cell was given new memory on every way to load, and not changed after.
func (p *Private) replaced(cell *ssa.Alloc, f int, load *ssa.UnOp, depth int) bool {
	if known, ok := p.Known[load]; ok && depth == 0 {
		return known
	}
	ok := p.isReplaced(cell, f, load, depth)
	if depth == 0 && p.Known != nil {
		p.Known[load] = ok
	}
	return ok
}

func (p *Private) isReplaced(cell *ssa.Alloc, f int, load *ssa.UnOp, depth int) bool {
	if _, ok := cell.Type().Underlying().(*types.Pointer).Elem().Underlying().(*types.Struct); !ok || cell.Referrers() == nil {
		return false
	}
	uses := 0
	for _, ref := range *cell.Referrers() {
		if fa, ok := ref.(*ssa.FieldAddr); !ok || fa.Field == f {
			uses++
		}
	}
	if uses > maxPrivateUses {
		return false
	}
	// What gives the field a value, and whether it is new memory.
	sets := map[ssa.Instruction]bool{}
	var given []ssa.Instruction
	var loads []ssa.Value
	set := func(ins ssa.Instruction, isNew bool) {
		sets[ins] = isNew
		if isNew {
			given = append(given, ins)
		}
	}
	for _, ref := range *cell.Referrers() {
		switch x := ref.(type) {
		case *ssa.Store:
			if x.Addr == cell {
				set(x, p.fieldOf(x.Val, f, cell, depth+1))
			}
		case *ssa.UnOp:
			loads = append(loads, x)
		case *ssa.FieldAddr:
			if x.Field == f && x.Referrers() != nil {
				for _, r := range *x.Referrers() {
					switch r := r.(type) {
					case *ssa.UnOp:
						loads = append(loads, r)
					case *ssa.Store:
						if r.Addr == x {
							set(r, p.isNew(r.Val, cell, f, map[ssa.Value]bool{}, depth+1))
						}
					}
				}
			}
		}
	}
	if slices.ContainsFunc(loads, func(l ssa.Value) bool { return p.published(l, given, load, cell, f) }) {
		return false
	}
	if len(given) == 0 || !p.staysLocal(cell, f, func(c *ssa.Call) { sets[c] = false }) {
		return false
	}
	sets[cell] = true // it is zero there
	seen := map[*ssa.BasicBlock]bool{}
	var from func(b *ssa.BasicBlock, end int) bool
	from = func(b *ssa.BasicBlock, end int) bool {
		for i := end - 1; i >= 0; i-- {
			if isNew, ok := sets[b.Instrs[i]]; ok {
				return isNew
			}
		}
		for _, pred := range b.Preds {
			if !seen[pred] {
				seen[pred] = true
				if !from(pred, len(pred.Instrs)) {
					return false
				}
			}
		}
		return true
	}
	return from(load.Block(), IndexIn(load))
}

// published reports whether l, the struct cell or its field f, is put elsewhere after one of given, and what load has
// is used after that: tab[k] = c.Env; c.Env[k2] = v, or m := c.Env; tab[k] = c.Env; m[k2] = v.
func (p *Private) published(l ssa.Value, given []ssa.Instruction, load *ssa.UnOp, cell *ssa.Alloc, f int) bool {
	at := l.(ssa.Instruction)
	if p.keptIn(l, cell, f, map[ssa.Value]bool{}) ||
		!slices.ContainsFunc(given, func(s ssa.Instruction) bool { return ReachableAfter(s)(at) }) {
		return false
	}
	if l == ssa.Value(load) {
		return true
	}
	after := ReachableAfter(at)
	seen := map[ssa.Value]bool{}
	var used func(v ssa.Value) bool
	used = func(v ssa.Value) bool {
		if seen[v] || v.Referrers() == nil {
			return false
		}
		seen[v] = true
		return slices.ContainsFunc(*v.Referrers(), func(r ssa.Instruction) bool {
			d, ok := r.(ssa.Value)
			return after(r) || ok && used(d)
		})
	}
	return used(load)
}

// staysLocal reports whether field f of cell is only written by stores through its own address and by calls that are
// given the address and do not keep it. Those that may write are given to writer.
func (p *Private) staysLocal(cell *ssa.Alloc, f int, writer func(*ssa.Call)) bool {
	var stays func(addr ssa.Value, whole bool) bool
	stays = func(addr ssa.Value, whole bool) bool {
		if addr.Referrers() == nil {
			return false
		}
		for _, ref := range *addr.Referrers() {
			switch x := ref.(type) {
			case *ssa.UnOp, *ssa.DebugRef, *ssa.Return:
			case *ssa.Store:
				if x.Val == addr {
					return false
				}
			case *ssa.FieldAddr:
				if (!whole || x.Field == f) && !stays(x, false) {
					return false
				}
			case *ssa.IndexAddr:
				if !stays(x, false) {
					return false
				}
			case *ssa.Call:
				if p.Address == nil {
					return false
				}
				for i, a := range x.Call.Args {
					if a != addr {
						continue
					}
					writes, keeps := p.Address(&x.Call, i)
					if keeps {
						return false
					}
					if writes {
						writer(x)
					}
				}
			default: // also a closure, which may run at any time
				return false
			}
		}
		return true
	}
	return stays(cell, true)
}

// isNew reports whether v is a map, slice or pointer to memory that was made for it: nil, make, a composite literal
// or another local variable, append to one of these, or a Clone of the standard library, also when a function here
// returns it. It is not if it is also put anywhere but in field f of the struct cell.
func (p *Private) isNew(v ssa.Value, cell *ssa.Alloc, f int, seen map[ssa.Value]bool, depth int) bool {
	if seen[v] {
		return true
	}
	if depth > maxPrivateDepth {
		return false
	}
	seen[v] = true
	switch x := v.(type) {
	case *ssa.Const:
		return x.IsNil()
	case *ssa.MakeMap, *ssa.MakeSlice, *ssa.Alloc:
	case *ssa.ChangeType:
		return p.isNew(x.X, cell, f, seen, depth)
	case *ssa.Slice:
		return p.isNew(x.X, cell, f, seen, depth)
	case *ssa.Phi:
		return !slices.ContainsFunc(x.Edges, func(e ssa.Value) bool { return !p.isNew(e, cell, f, seen, depth) })
	case *ssa.Call:
		callee := x.Call.StaticCallee()
		switch {
		case isBuiltin(x, "append"):
			if !p.isNew(x.Call.Args[0], cell, f, seen, depth) {
				return false
			}
		case callee == nil:
			return false
		case isStdClone(callee):
		case callee.Signature.Results().Len() != 1:
			return false
		case !everyReturn(callee, 0, func(r ssa.Value, _ *ssa.BasicBlock) bool { return p.isNew(r, nil, 0, seen, depth+1) }):
			return false
		}
	default:
		return false
	}
	return p.keptIn(v, cell, f, map[ssa.Value]bool{})
}

// keptIn reports whether v, new memory or a struct that holds it in field f, is put nowhere but in cell or its field f.
func (p *Private) keptIn(v ssa.Value, cell *ssa.Alloc, f int, seen map[ssa.Value]bool) bool {
	if seen[v] {
		return true
	}
	seen[v] = true
	if v.Referrers() == nil {
		return false
	}
	for _, ref := range *v.Referrers() {
		switch x := ref.(type) {
		case *ssa.DebugRef, *ssa.BinOp, *ssa.Return, *ssa.UnOp, *ssa.Lookup, *ssa.Range:
		case *ssa.Phi, *ssa.ChangeType, *ssa.Slice, *ssa.FieldAddr, *ssa.IndexAddr:
			if !p.keptIn(x.(ssa.Value), cell, f, seen) {
				return false
			}
		case *ssa.Field:
			if x.Field == f && !p.keptIn(x, cell, f, seen) {
				return false
			}
		case *ssa.MapUpdate:
			if x.Key == v || x.Value == v {
				return false
			}
		case *ssa.Store:
			fa, ok := x.Addr.(*ssa.FieldAddr)
			if x.Val == v && (cell == nil || x.Addr != cell && !(ok && fa.X == cell && fa.Field == f)) {
				return false
			}
		case *ssa.Call:
			callee := x.Call.StaticCallee()
			switch {
			case isBuiltin(x, "append"):
				if !p.keptIn(x, cell, f, seen) {
					return false
				}
			case callee == nil:
				if _, ok := x.Call.Value.(*ssa.Builtin); !ok {
					return false
				}
			case slices.Contains([]string{"maps", "slices", "sort"}, pkgPathOf(callee)): // maps.Copy(out, m)
				// slices.Clip(v) gives v back, slices.Chunk(v, n) parts of it, and maps.Keys(v) reads it later.
				if t := x.Type(); !isStdClone(callee) && !allPlain(t) && (!flat(t) && !yieldsPlain(t) || !p.keptIn(x, cell, f, seen)) {
					return false
				}
			case p.Address == nil:
				return false
			default:
				for i, a := range x.Call.Args {
					if a != v {
						continue
					}
					if _, keeps := p.Address(&x.Call, i); keeps {
						return false
					}
				}
			}
		default:
			return false
		}
	}
	return true
}

func isBuiltin(c *ssa.Call, name string) bool {
	b, ok := c.Call.Value.(*ssa.Builtin)
	return ok && b.Name() == name
}

// pkgPathOf returns the path of the package that declares fn, or "" if it has none.
func pkgPathOf(fn *ssa.Function) string {
	if o := fn.Origin(); o != nil {
		fn = o
	}
	if obj := fn.Object(); obj != nil && obj.Pkg() != nil {
		return obj.Pkg().Path()
	}
	return ""
}

// isStdClone reports whether fn is a function of the standard library that returns a new map, slice or struct with the
// contents of the one it is given.
func isStdClone(fn *ssa.Function) bool {
	if o := fn.Origin(); o != nil {
		fn = o
	}
	return fn.Name() == "Clone" && slices.Contains([]string{"maps", "slices", "bytes", "net/http", "crypto/tls"}, pkgPathOf(fn))
}

// flat reports whether nothing is reached by a pointer from the memory that a t leads to.
func flat(t types.Type) bool {
	switch u := t.Underlying().(type) {
	case *types.Basic:
		return isPlain(t)
	case *types.Map:
		return pointerFree(u.Key()) && pointerFree(u.Elem())
	case *types.Slice:
		return pointerFree(u.Elem())
	case *types.Pointer:
		return pointerFree(u.Elem())
	}
	return false
}

// allPlain reports whether t, the type of a call, leads to no memory.
func allPlain(t types.Type) bool {
	if results, ok := t.(*types.Tuple); ok {
		for r := range results.Variables() {
			if !isPlain(r.Type()) {
				return false
			}
		}
		return true
	}
	return isPlain(t)
}

// yieldsPlain reports whether t is an iterator over values that lead to no memory.
func yieldsPlain(t types.Type) bool {
	seq, ok := t.Underlying().(*types.Signature)
	if !ok || seq.Params().Len() != 1 {
		return false
	}
	yield, ok := seq.Params().At(0).Type().Underlying().(*types.Signature)
	if !ok {
		return false
	}
	for p := range yield.Params().Variables() {
		if !pointerFree(p.Type()) {
			return false
		}
	}
	return true
}

func pointerFree(t types.Type) bool {
	switch u := t.Underlying().(type) {
	case *types.Basic:
		return isPlain(t)
	case *types.Array:
		return pointerFree(u.Elem())
	case *types.Struct:
		for f := range u.Fields() {
			if !pointerFree(f.Type()) {
				return false
			}
		}
		return true
	}
	return false
}

// everyReturn reports whether ok holds for result k at every return of fn, which has at least one.
func everyReturn(fn *ssa.Function, k int, ok func(v ssa.Value, b *ssa.BasicBlock) bool) bool {
	some := false
	for _, b := range fn.Blocks {
		if len(b.Instrs) == 0 {
			continue
		}
		ret, isRet := b.Instrs[len(b.Instrs)-1].(*ssa.Return)
		if !isRet {
			continue
		}
		if k >= len(ret.Results) || !ok(ret.Results[k], b) {
			return false
		}
		some = true
	}
	return some
}

// givenBack returns the argument of call, a new value, that result k of callee is, or nil.
func (p *Private) givenBack(call *ssa.Call, callee *ssa.Function, k int) ssa.Value {
	for i, a := range call.Call.Args {
		if _, isNew := a.(*ssa.Alloc); isNew && p.GivenBack != nil && p.GivenBack(callee, k, i) {
			return a
		}
	}
	return nil
}

// ReturnsUnlessNil reports whether result k of fn is parameter i itself, or nil, wherever that is not nil.
func ReturnsUnlessNil(fn *ssa.Function, k, i int) bool {
	if i >= len(fn.Params) || !comparedWithNil(fn.Params[i]) {
		return false
	}
	p := fn.Params[i]
	seen := map[ssa.Value]bool{}
	var is func(v ssa.Value) bool
	is = func(v ssa.Value) bool {
		if v == p || seen[v] {
			return true
		}
		seen[v] = true
		switch x := v.(type) {
		case *ssa.Const:
			return x.IsNil()
		case *ssa.Phi:
			for j, e := range x.Edges {
				if !edgeNeedsNil(p, x.Block(), j) && !is(e) {
					return false
				}
			}
			return true
		}
		return false
	}
	return everyReturn(fn, k, func(v ssa.Value, b *ssa.BasicBlock) bool { return needsNil(p, b) || is(v) })
}

func comparedWithNil(p *ssa.Parameter) bool {
	if p.Referrers() == nil {
		return false
	}
	return slices.ContainsFunc(*p.Referrers(), func(r ssa.Instruction) bool {
		b, ok := r.(*ssa.BinOp)
		return ok && nilCompare(b, p)
	})
}

// nilCompare reports whether b is v == nil or v != nil.
func nilCompare(b *ssa.BinOp, v ssa.Value) bool {
	if b.Op != token.EQL && b.Op != token.NEQ {
		return false
	}
	other := b.Y
	if b.X != v {
		if b.Y != v {
			return false
		}
		other = b.X
	}
	c, ok := other.(*ssa.Const)
	return ok && c.IsNil()
}

// nilSucc returns which successor of b is taken where p is nil, or -1 if b does not branch on that.
func nilSucc(p *ssa.Parameter, b *ssa.BasicBlock) int {
	if len(b.Instrs) == 0 {
		return -1
	}
	iff, ok := b.Instrs[len(b.Instrs)-1].(*ssa.If)
	if !ok {
		return -1
	}
	c, ok := iff.Cond.(*ssa.BinOp)
	if !ok || !nilCompare(c, p) {
		return -1
	}
	if c.Op == token.EQL {
		return 0
	}
	return 1
}

// needsNil reports whether b runs only where p is nil.
func needsNil(p *ssa.Parameter, b *ssa.BasicBlock) bool {
	for d := b.Idom(); d != nil; d = d.Idom() {
		if i := nilSucc(p, d); i >= 0 {
			if t := d.Succs[i]; len(t.Preds) == 1 && t.Dominates(b) {
				return true
			}
		}
	}
	return false
}

// edgeNeedsNil is needsNil for the way into b from its predecessor i.
func edgeNeedsNil(p *ssa.Parameter, b *ssa.BasicBlock, i int) bool {
	pred := b.Preds[i]
	if n := nilSucc(p, pred); n >= 0 && pred.Succs[n] == b && pred.Succs[1-n] != b {
		return true
	}
	return needsNil(p, pred)
}
