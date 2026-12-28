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
// The other case is a call that gives back a new argument, and a package variable only for a nil one. Only a
// write to the argument itself is left out, not one to what its fields lead to.

// Private is what is known of functions without a body here and of calls. A nil function knows nothing.
type Private struct {
	// Field says that the field of result k of fn, a struct, holds memory that fn made for it.
	Field func(fn *ssa.Function, k, field int) bool
	// GivenBack are the parameters of fn that result k is where they are not nil (ReturnsUnlessNil).
	GivenBack func(fn *ssa.Function, k int) []int
	// Address says what call may do with the memory that argument i leads to: write to it, and keep it for later.
	Address func(call *ssa.CallCommon, i int) (writes, keeps bool)
	// Known holds the answers found so far, which must not change any more: no question may come before the summaries
	// that Address reads are done. It may be nil.
	Known map[PrivateAsk]bool
}

// PrivateAsk is a question with an answer in Private.Known: whether a load of a struct or of its field, or a result of
// a function, has new memory in the field, after depth calls and copies. Without the answers, every store to a struct is
// followed again for each copy of it, and so on to maxPrivateDepth, which takes minutes for structs sorted by swaps.
type PrivateAsk struct {
	of                   any // *ssa.UnOp or *ssa.Function
	result, field, depth int
}

// known returns the answer to q, which ask finds if it is new. Every step of the walk goes to a greater depth, so q cannot
// come up again while ask runs.
func (p *Private) known(q PrivateAsk, ask func() bool) bool {
	if ok, found := p.Known[q]; found {
		return ok
	}
	ok := ask()
	if p.Known != nil {
		p.Known[q] = ok
	}
	return ok
}

// maxPrivateDepth is how many calls and copies are followed from a field to where it was given its value.
const maxPrivateDepth = 8

// field reports whether what field f of the struct v holds is new memory.
func (p *Private) field(v ssa.Value, f int, deep bool) bool {
	s, ok := v.Type().Underlying().(*types.Struct)
	return ok && (!deep || flat(s.Field(f).Type())) && p.fieldOf(v, f, 0)
}

// fieldAt is field for the local struct cell that load reads the field of.
func (p *Private) fieldAt(cell *ssa.Alloc, f int, load *ssa.UnOp, deep bool) bool {
	return (!deep || flat(load.Type())) && p.replaced(cell, f, load, 0)
}

// ResultField reports whether the field f of result k of fn holds new memory at every return.
func (p *Private) ResultField(fn *ssa.Function, k, f int) bool { return p.resultField(fn, k, f, 0) }

func (p *Private) resultField(fn *ssa.Function, k, f, depth int) bool {
	return p.known(PrivateAsk{fn, k, f, depth}, func() bool {
		return everyReturn(fn, k, func(v ssa.Value, _ *ssa.BasicBlock) bool { return p.fieldOf(v, f, depth) })
	})
}

func (p *Private) fieldOf(v ssa.Value, f, depth int) bool {
	if depth > maxPrivateDepth {
		return false
	}
	k := 0
	if x, ok := v.(*ssa.Extract); ok {
		v, k = x.Tuple, x.Index
	}
	switch x := v.(type) {
	case *ssa.Const:
		return true // the zero value
	case *ssa.UnOp:
		cell, ok := x.X.(*ssa.Alloc)
		return ok && x.Op == token.MUL && p.replaced(cell, f, x, depth+1)
	case *ssa.Call:
		callee := x.Call.StaticCallee()
		if callee == nil {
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
	return p.known(PrivateAsk{load, 0, f, depth}, func() bool { return p.isReplaced(cell, f, load, depth) })
}

func (p *Private) isReplaced(cell *ssa.Alloc, f int, load *ssa.UnOp, depth int) bool {
	if _, ok := cell.Type().Underlying().(*types.Pointer).Elem().Underlying().(*types.Struct); !ok || cell.Referrers() == nil {
		return false
	}
	// What gives the field a value, and whether it is new memory.
	sets := map[ssa.Instruction]bool{}
	var given, loads []ssa.Instruction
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
				set(x, p.fieldOf(x.Val, f, depth+1))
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
							set(r, p.isNew(r.Val, cell, map[ssa.Value]bool{}, depth+1))
						}
					}
				}
			}
		}
	}
	// The new memory must not have been put elsewhere in between: tab[k] = c.Env; c.Env[k2] = v.
	for _, s := range given {
		after := ReachableAfter(s)
		for _, l := range loads {
			if l != ssa.Instruction(load) && after(l) && ReachableAfter(l)(load) && !p.keptIn(l.(ssa.Value), cell, map[ssa.Value]bool{}) {
				return false
			}
		}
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

// staysLocal reports whether field f of cell is only written by stores through its own address and by calls that are
// given the address and do not keep it. Those are given to writer.
func (p *Private) staysLocal(cell *ssa.Alloc, f int, writer func(*ssa.Call)) bool {
	var stays func(addr ssa.Value, whole, reads bool) bool
	// reads: only reading is allowed, as in a closure, which may run at any time.
	stays = func(addr ssa.Value, whole, reads bool) bool {
		if addr.Referrers() == nil {
			return false
		}
		for _, ref := range *addr.Referrers() {
			switch x := ref.(type) {
			case *ssa.UnOp, *ssa.DebugRef:
			case *ssa.Return:
				if reads {
					return false
				}
			case *ssa.Store:
				if x.Val == addr || reads {
					return false
				}
			case *ssa.FieldAddr:
				if (!whole || x.Field == f) && !stays(x, false, reads) {
					return false
				}
			case *ssa.IndexAddr:
				if !stays(x, false, reads) {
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
					if keeps || writes && reads {
						return false
					}
					if writes {
						writer(x)
					}
				}
			case *ssa.MakeClosure:
				for i, b := range x.Bindings {
					if b == addr && !stays(x.Fn.(*ssa.Function).FreeVars[i], whole, true) {
						return false
					}
				}
			default:
				return false
			}
		}
		return true
	}
	return stays(cell, true, false)
}

// isNew reports whether v is a map, slice or pointer to memory that was made for it: nil, make, a composite literal
// or another local variable, append to one of these, or a Clone of the standard library, also when a function here
// returns it. It is not if it is also put anywhere but in the struct cell.
func (p *Private) isNew(v ssa.Value, cell *ssa.Alloc, seen map[ssa.Value]bool, depth int) bool {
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
		return p.isNew(x.X, cell, seen, depth)
	case *ssa.Slice:
		return p.isNew(x.X, cell, seen, depth)
	case *ssa.Phi:
		return !slices.ContainsFunc(x.Edges, func(e ssa.Value) bool { return !p.isNew(e, cell, seen, depth) })
	case *ssa.Call:
		callee := x.Call.StaticCallee()
		switch {
		case isBuiltin(x, "append"):
			if !p.isNew(x.Call.Args[0], cell, seen, depth) {
				return false
			}
		case callee == nil:
			return false
		case isStdClone(callee):
		case callee.Signature.Results().Len() != 1:
			return false
		case !everyReturn(callee, 0, func(r ssa.Value, _ *ssa.BasicBlock) bool { return p.isNew(r, nil, seen, depth+1) }):
			return false
		}
	default:
		return false
	}
	return p.keptIn(v, cell, map[ssa.Value]bool{})
}

// keptIn reports whether v, new memory or a struct that holds it, is put nowhere but in fields of cell.
func (p *Private) keptIn(v ssa.Value, cell *ssa.Alloc, seen map[ssa.Value]bool) bool {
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
			if !p.keptIn(x.(ssa.Value), cell, seen) {
				return false
			}
		case *ssa.MapUpdate:
			if x.Key == v || x.Value == v {
				return false
			}
		case *ssa.Store:
			fa, ok := x.Addr.(*ssa.FieldAddr)
			if x.Val == v && !(ok && cell != nil && fa.X == cell) {
				return false
			}
		case *ssa.Call:
			callee := x.Call.StaticCallee()
			switch {
			case isBuiltin(x, "append"):
				if !p.keptIn(x, cell, seen) {
					return false
				}
			case callee == nil:
				if _, ok := x.Call.Value.(*ssa.Builtin); !ok {
					return false
				}
			case slices.Contains([]string{"maps", "slices", "sort"}, pkgPathOf(callee)): // maps.Copy(out, m)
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
	var given []int
	if len(callee.Blocks) == 0 && p.GivenBack != nil {
		given = p.GivenBack(callee, k)
	}
	for i, a := range call.Call.Args {
		if _, isNew := a.(*ssa.Alloc); !isNew {
			continue
		}
		if slices.Contains(given, i) || len(callee.Blocks) > 0 && ReturnsUnlessNil(callee, k, i) {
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
