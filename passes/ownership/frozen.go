package ownership

import (
	"fmt"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/annot"
)

// checkFrozenWrite reports SAFE005 when a //gosree:frozen map or slice field (or package variable)
// has its contents written after construction.
func (st *state) checkFrozenWrite(fn *ssa.Function, ins ssa.Instruction, addr ssa.Value) {
	if len(st.ix.Frozen) == 0 {
		return
	}
	// A direct store to the struct field itself (e.g. cfg.routes = m) is handled by checkImmStore;
	// here we check writes into the map or slice contents (MapUpdate, delete/clear/copy/append, or
	// Store through an IndexAddr of the slice).
	if s, ok := ins.(*ssa.Store); ok {
		if _, isField := s.Addr.(*ssa.FieldAddr); isField {
			return
		}
		if _, isGlobal := s.Addr.(*ssa.Global); isGlobal {
			return
		}
	}
	if fa, gl := st.traceFrozenOrigin(addr, map[ssa.Value]bool{}); fa != nil {
		f := fieldVarOf(fa)
		if a, ok := fa.X.(*ssa.Alloc); ok && !allocEscapesBefore(a, ins) {
			return
		}
		ownerName := "struct"
		if pt := pointee(fa.X.Type()); pt != nil {
			ownerName = typeName(pt)
		}
		st.report(posOf(ins, ins), Imm, fmt.Sprintf(
			"write to %sfrozen field %s of %s after construction; frozen collections may only be populated during construction",
			annot.Prefix, f.Name(), ownerName))
	} else if gl != nil {
		if isInitFunc(fn) {
			return
		}
		st.report(posOf(ins, ins), Imm, fmt.Sprintf(
			"write to %sfrozen package variable %s outside init",
			annot.Prefix, gl.Name()))
	}
}

// traceFrozenOrigin walks backward from a collection write target (map, slice, or slice element
// address) to see if it originates from a //gosree:frozen struct field or package variable.
func (st *state) traceFrozenOrigin(v ssa.Value, seen map[ssa.Value]bool) (*ssa.FieldAddr, *ssa.Global) {
	for v != nil && !seen[v] {
		seen[v] = true
		switch x := v.(type) {
		case *ssa.FieldAddr:
			if f := fieldVarOf(x); f != nil && st.ix.Frozen[f.Origin()].IsValid() {
				return x, nil
			}
			return nil, nil
		case *ssa.Global:
			if vr, ok := x.Object().(*types.Var); ok && st.ix.Frozen[vr.Origin()].IsValid() {
				return nil, x
			}
			return nil, nil
		case *ssa.IndexAddr:
			v = x.X
		case *ssa.Slice:
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		case *ssa.Convert:
			v = x.X
		case *ssa.UnOp:
			if x.Op != token.MUL {
				return nil, nil
			}
			if fa, ok := x.X.(*ssa.FieldAddr); ok {
				if f := fieldVarOf(fa); f != nil && st.ix.Frozen[f.Origin()].IsValid() {
					return fa, nil
				}
			}
			if gl, ok := x.X.(*ssa.Global); ok {
				if vr, ok := gl.Object().(*types.Var); ok && st.ix.Frozen[vr.Origin()].IsValid() {
					return nil, gl
				}
			}
			if alloc, ok := x.X.(*ssa.Alloc); ok && alloc.Referrers() != nil {
				for _, ref := range *alloc.Referrers() {
					if s, ok := ref.(*ssa.Store); ok && s.Addr == alloc {
						if fa, gl := st.traceFrozenOrigin(s.Val, seen); fa != nil || gl != nil {
							return fa, gl
						}
					}
				}
			}
			return nil, nil
		case *ssa.Phi:
			for _, e := range x.Edges {
				if fa, gl := st.traceFrozenOrigin(e, seen); fa != nil || gl != nil {
					return fa, gl
				}
			}
			return nil, nil
		default:
			return nil, nil
		}
	}
	return nil, nil
}

// checkFrozenAliasWrites reports SAFE005 when a local map or slice variable is mutated AFTER
// being stored into a //gosree:frozen field of a struct.
func (st *state) checkFrozenAliasWrites(fn *ssa.Function) {
	if len(st.ix.Frozen) == 0 || len(fn.Blocks) == 0 {
		return
	}
	type frozenStore struct {
		store *ssa.Store
		field *types.Var
		owner types.Type
		val   ssa.Value
	}
	var stores []frozenStore
	forEachInstr(fn, func(ins ssa.Instruction) {
		s, ok := ins.(*ssa.Store)
		if !ok {
			return
		}
		fa, ok := s.Addr.(*ssa.FieldAddr)
		if !ok {
			return
		}
		f := fieldVarOf(fa)
		if f == nil || !st.ix.Frozen[f.Origin()].IsValid() {
			return
		}
		stores = append(stores, frozenStore{
			store: s,
			field: f,
			owner: pointee(fa.X.Type()),
			val:   s.Val,
		})
	})
	if len(stores) == 0 {
		return
	}
	for _, fs := range stores {
		// Find all writes in fn that mutate fs.val (or a slice/index derived from it) and are
		// reachable in the CFG after fs.store.
		valRoot := unwrapAllocVal(fs.val)
		if valRoot == nil {
			continue
		}
		forEachInstr(fn, func(ins ssa.Instruction) {
			if ins == fs.store {
				return
			}
			w, ok := writeOf(ins)
			if !ok {
				return
			}
			if s, isStore := ins.(*ssa.Store); isStore {
				if _, isIdx := s.Addr.(*ssa.IndexAddr); !isIdx {
					return
				}
			}
			if !sameCollectionBase(w.addr, valRoot) {
				return
			}
			if instrReachableAfter(fs.store, ins) {
				ownerName := "struct"
				if fs.owner != nil {
					ownerName = typeName(fs.owner)
				}
				st.report(posOf(ins, ins), Imm, fmt.Sprintf(
					"write to collection after it was stored into %sfrozen field %s of %s",
					annot.Prefix, fs.field.Name(), ownerName))
			}
		})
	}
}

func unwrapAllocVal(v ssa.Value) ssa.Value {
	seen := map[ssa.Value]bool{}
	for v != nil && !seen[v] {
		seen[v] = true
		switch x := v.(type) {
		case *ssa.Slice:
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		case *ssa.UnOp:
			if x.Op == token.MUL {
				if alloc, ok := x.X.(*ssa.Alloc); ok {
					return alloc
				}
			}
			return x
		default:
			return x
		}
	}
	return v
}

func sameCollectionBase(addr, root ssa.Value) bool {
	seen := map[ssa.Value]bool{}
	cur := addr
	for cur != nil && !seen[cur] {
		if cur == root {
			return true
		}
		seen[cur] = true
		switch x := cur.(type) {
		case *ssa.IndexAddr:
			cur = x.X
		case *ssa.Slice:
			cur = x.X
		case *ssa.ChangeType:
			cur = x.X
		case *ssa.UnOp:
			if x.Op == token.MUL {
				if x.X == root {
					return true
				}
				if alloc, ok := x.X.(*ssa.Alloc); ok && alloc.Referrers() != nil {
					for _, ref := range *alloc.Referrers() {
						if s, ok := ref.(*ssa.Store); ok && s.Addr == alloc {
							if sameCollectionBase(s.Val, root) {
								return true
							}
						}
					}
				}
			}
			return false
		default:
			return false
		}
	}
	return false
}

// allocEscapesBefore reports whether a local allocation a may escape (be returned, sent on a
// channel, started on a goroutine, stored into non-local memory, or passed to a call) along a
// CFG path that can reach target.
func allocEscapesBefore(a *ssa.Alloc, target ssa.Instruction) bool {
	if a == nil || a.Referrers() == nil {
		return false
	}
	seen := map[ssa.Value]bool{}
	var check func(v ssa.Value) bool
	check = func(v ssa.Value) bool {
		if v == nil || seen[v] || v.Referrers() == nil {
			return false
		}
		seen[v] = true
		for _, ref := range *v.Referrers() {
			switch r := ref.(type) {
			case *ssa.FieldAddr, *ssa.IndexAddr, *ssa.Slice, *ssa.ChangeType, *ssa.Convert, *ssa.MakeInterface, *ssa.ChangeInterface:
				if check(r.(ssa.Value)) {
					return true
				}
			case *ssa.UnOp:
				if r.Op == token.MUL && check(r) {
					return true
				}
			case *ssa.Return, *ssa.Go, *ssa.Send, *ssa.Select, *ssa.Defer, *ssa.MakeClosure:
				if instrReachableAfter(r, target) {
					return true
				}
			case *ssa.Store:
				if r.Val == v {
					if dst, ok := r.Addr.(*ssa.Alloc); ok && dst != a {
						if check(dst) {
							return true
						}
					} else if r.Addr != a {
						if instrReachableAfter(r, target) {
							return true
						}
					}
				}
			case *ssa.MapUpdate:
				if r.Value == v || r.Key == v {
					if instrReachableAfter(r, target) {
						return true
					}
				}
			case *ssa.Call:
				if _, isBuiltin := r.Call.Value.(*ssa.Builtin); !isBuiltin {
					if instrReachableAfter(r, target) {
						return true
					}
				}
			}
		}
		return false
	}
	return check(a)
}

// instrReachableAfter reports whether dst can execute after src in the same function's CFG.
func instrReachableAfter(src, dst ssa.Instruction) bool {
	if src == nil || dst == nil || src.Block() == nil || dst.Block() == nil {
		return false
	}
	sb, db := src.Block(), dst.Block()
	if sb == db {
		si, di := -1, -1
		for i, ins := range sb.Instrs {
			if ins == src {
				si = i
			}
			if ins == dst {
				di = i
			}
		}
		if si >= 0 && di > si {
			return true
		}
	}
	visited := make([]bool, len(sb.Parent().Blocks))
	stack := append([]*ssa.BasicBlock(nil), sb.Succs...)
	for len(stack) > 0 {
		b := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if visited[b.Index] {
			continue
		}
		visited[b.Index] = true
		if b == db {
			return true
		}
		stack = append(stack, b.Succs...)
	}
	return false
}

func isInitFunc(fn *ssa.Function) bool {
	if fn == nil {
		return false
	}
	return fn.Name() == "init" || strings.HasPrefix(fn.Name(), "init#")
}
