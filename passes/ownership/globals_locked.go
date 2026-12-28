package ownership

import (
	"cmp"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// The elements of a map in a package variable, written under a lock.
//
//	var counters = map[string]*counter{"in": {}, "out": {}}
//
//	c := counters[k]
//	c.mu.Lock()
//	c.n++
//	c.mu.Unlock()
//
// or the same with one mutex, a package variable, for all of them. The map is not written, so //gosree:guarded_by has
// nothing to say on it, and no two writes happen at the same time. SAFE006 is not reported for such a map if that is
// proven for its element type T, a struct, from every function of the package:
//
//   - The elements are composite literals (&T{}) in the initialisers of package variables, and only there anything is put
//     in a map of *T. A value of type T, *T, map[K]*T or a pointer to one of these is otherwise only used as allowed lists.
//     So no element gets into an interface, another package, a goroutine, a closure or any other variable, none is
//     copied or overwritten whole, and all that touches one is a field access x.f in this package.
//   - Each such access loads or stores a field of a basic type, and the same mutex, x.mu or the variable, was locked
//     before it in the same function, on every way, and not unlocked since (held).
//     For a load, RLock is enough.
//   - That mutex is only used by direct calls of Lock, RLock and their unlocks, and whoever unlocks it has locked it
//     (heldByUnlocks).
//
// This is a list of what is allowed. A use that is not on it, harmless or not, ends the rule for all maps of *T.

// elemLock is a mutex: the package variable g, or a field of the element type t.
type elemLock struct {
	g     *ssa.Global
	t     *types.TypeName
	field int
}

// elemUse is an instruction that uses element v, or a mutex in it. v is nil for a mutex that is a package variable.
type elemUse struct {
	v    ssa.Value
	ins  ssa.Instruction
	read bool // a lock for reading is enough, or it is an RUnlock
}

// elemUses is what the package does with the elements of type T.
type elemUses struct {
	other    bool // something that is not allowed
	accesses []elemUse
}

type lockUses struct {
	other   bool // something but Lock, RLock and their unlocks
	unlocks []elemUse
}

type lockedElems struct {
	pkg    *ssa.Package
	types  map[*types.TypeName]*elemUses
	locks  map[elemLock]*lockUses
	taken  map[*ssa.Function][]elemLock
	budget int // how many more instructions held may look at
}

// lockedElemsBudget is about as much as reading a package of a million lines once.
const lockedElemsBudget = 10_000_000

// dropLockedElemWrites takes the variables out of globalWrites that need no report.
func (st *state) dropLockedElemWrites() {
	elems := map[*ssa.Global]*types.TypeName{}
	l := &lockedElems{
		pkg: st.ssa.Pkg, types: map[*types.TypeName]*elemUses{}, locks: map[elemLock]*lockUses{},
		taken: map[*ssa.Function][]elemLock{}, budget: lockedElemsBudget,
	}
	for g := range st.globalWrites {
		m, ok := g.Type().(*types.Pointer).Elem().Underlying().(*types.Map)
		if !ok || st.ix.Muted(g.Pos(), GlobalUse) {
			continue
		}
		if !leadsNowhere(m.Key()) {
			continue // for p := range m { p.n++ } writes a key
		}
		if ptr, ok := types.Unalias(m.Elem()).(*types.Pointer); ok {
			if n, ok := types.Unalias(ptr.Elem()).(*types.Named); ok && n.TypeArgs().Len() == 0 {
				elems[g] = n.Obj()
				l.types[n.Obj()] = &elemUses{}
			}
		}
	}
	if len(elems) == 0 || !st.hasLockOps(st.globalFns) {
		return
	}
	for _, m := range l.pkg.Members {
		if g, ok := m.(*ssa.Global); ok && ast.IsExported(g.Name()) {
			if t := l.elem(g.Type()); t != nil {
				t.other = true
			}
		}
	}
	for _, fn := range st.globalFns {
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) { l.collect(ins, false) })
	}
	if pkgInit := l.pkg.Func("init"); pkgInit != nil {
		ssautil.ForEachInstr(pkgInit, func(ins ssa.Instruction) { l.collect(ins, true) })
	}
	locked := map[*types.TypeName]bool{}
	// In a fixed order, since the budget is for all of them.
	for _, tn := range slices.SortedFunc(maps.Keys(l.types), func(a, b *types.TypeName) int { return cmp.Compare(a.Pos(), b.Pos()) }) {
		locked[tn] = l.lockedAlike(tn)
	}
	for g, tn := range elems {
		if locked[tn] {
			delete(st.globalWrites, g)
		}
	}
}

// elem returns the element type that t is T, *T, map[K]*T or a pointer to one of these for, or nil.
func (l *lockedElems) elem(t types.Type) *elemUses {
	for range 4 {
		t = types.Unalias(t)
		if n, ok := t.(*types.Named); ok && l.types[n.Obj()] != nil {
			return l.types[n.Obj()]
		}
		switch u := t.Underlying().(type) {
		case *types.Pointer:
			t = u.Elem()
		case *types.Map:
			t = u.Elem()
		default:
			return nil
		}
	}
	return nil
}

func (l *lockedElems) usesOf(k elemLock) *lockUses {
	if l.locks[k] == nil {
		l.locks[k] = &lockUses{}
	}
	return l.locks[k]
}

// collect records what ins does with elements and mutexes. inInit says that it is in the initialiser of a variable.
func (l *lockedElems) collect(ins ssa.Instruction, inInit bool) {
	k, v, op, read := l.lockCall(ins)
	switch op {
	case token.ADD:
		l.taken[ins.Parent()] = append(l.taken[ins.Parent()], k)
	case token.SUB:
		l.usesOf(k).unlocks = append(l.usesOf(k).unlocks, elemUse{v, ins, read})
	}
	check := func(v ssa.Value) {
		if g, ok := v.(*ssa.Global); ok && op == 0 && isMutex(g.Type().(*types.Pointer).Elem()) {
			l.usesOf(elemLock{g: g}).other = true
		}
		if t := l.elem(v.Type()); t != nil && !l.allowed(ins, inInit) {
			t.other = true
		}
	}
	var opBuf [8]*ssa.Value
	for _, o := range ins.Operands(opBuf[:0]) {
		if *o != nil {
			check(*o)
		}
	}
	if v, ok := ins.(ssa.Value); ok {
		check(v)
	}
	if x, ok := ins.(*ssa.FieldAddr); ok {
		if t := l.elem(x.X.Type()); t != nil {
			l.field(t, x, inInit)
		}
	}
}

// allowed lists the instructions that a value of T, *T, map[K]*T or a pointer to one of these may be in.
func (l *lockedElems) allowed(ins ssa.Instruction, inInit bool) bool {
	switch x := ins.(type) {
	case *ssa.DebugRef, *ssa.Phi, *ssa.BinOp, *ssa.Lookup, *ssa.Range, *ssa.Next, *ssa.Extract, *ssa.FieldAddr:
		return true // it only computes a pointer; field looks at what is done with a FieldAddr
	case *ssa.UnOp:
		return x.Op == token.MUL && l.isMapVar(x.X)
	case *ssa.Call:
		if b, ok := x.Call.Value.(*ssa.Builtin); ok {
			return b.Name() == "len"
		}
		callee := x.Call.StaticCallee()
		return callee != nil && callee.Pkg == l.pkg && callee.Synthetic == "" && callee.Origin() == nil && len(callee.Blocks) > 0
	case *ssa.Alloc, *ssa.MakeMap:
		return inInit
	case *ssa.MapUpdate:
		_, isLiteral := x.Value.(*ssa.Alloc) // and not a part of something else, which may be used as a whole
		return inInit && isLiteral
	case *ssa.Store:
		return inInit && l.isMapVar(x.Addr)
	}
	return false
}

// isMapVar reports whether v is the address of a package variable of this package that is a map.
func (l *lockedElems) isMapVar(v ssa.Value) bool {
	g, ok := v.(*ssa.Global)
	if !ok || g.Pkg != l.pkg {
		return false
	}
	_, isMap := g.Type().(*types.Pointer).Elem().Underlying().(*types.Map)
	return isMap
}

// field records what is done with x, a field of an element of type t.
func (l *lockedElems) field(t *elemUses, x *ssa.FieldAddr, inInit bool) {
	s, ok := derefStruct(x.X.Type())
	if !ok {
		t.other = true
		return
	}
	_, isNew := x.X.(*ssa.Alloc)
	ft := s.Field(x.Field).Type()
	for _, ref := range *x.Referrers() {
		if _, ok := ref.(*ssa.DebugRef); ok {
			continue
		}
		load, isLoad := ref.(*ssa.UnOp)
		store, isStore := ref.(*ssa.Store)
		_, _, op, _ := l.lockCall(ref)
		switch {
		case inInit && isNew && isStore && store.Addr == x: // a composite literal
		case op != 0:
		case leadsNowhere(ft) && (isLoad && load.Op == token.MUL || isStore && store.Addr == x):
			t.accesses = append(t.accesses, elemUse{x.X, ref, isLoad})
		default:
			t.other = true // also for a mutex: TryLock, or its address in a variable
		}
	}
}

// leadsNowhere reports whether a value of type t is a copy that no memory is reached from.
func leadsNowhere(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Kind() != types.UnsafePointer
}

func isMutex(t types.Type) bool {
	n, ok := types.Unalias(t).(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == "sync" && (n.Obj().Name() == "Mutex" || n.Obj().Name() == "RWMutex")
}

// lockCall returns the mutex that ins locks (ADD) or unlocks (SUB), also in a defer, by a direct call of the method, the
// element that it is a field of, and whether that is for reading.
func (l *lockedElems) lockCall(ins ssa.Instruction) (k elemLock, v ssa.Value, op token.Token, read bool) {
	c, ok := ins.(ssa.CallInstruction)
	if !ok {
		return k, nil, 0, false
	}
	callee := c.Common().StaticCallee()
	if callee == nil || callee.Signature.Recv() == nil || len(c.Common().Args) != 1 {
		return k, nil, 0, false
	}
	recv, ok := callee.Signature.Recv().Type().(*types.Pointer)
	if !ok || !isMutex(recv.Elem()) {
		return k, nil, 0, false
	}
	_, isCall := ins.(*ssa.Call)
	_, isDefer := ins.(*ssa.Defer)
	name, read := strings.CutPrefix(callee.Name(), "R")
	switch {
	case name == "Lock" && isCall:
		op = token.ADD
	case name == "Unlock" && (isCall || isDefer):
		op = token.SUB
	default:
		return k, nil, 0, false
	}
	switch x := c.Common().Args[0].(type) {
	case *ssa.Global:
		return elemLock{g: x}, nil, op, read
	case *ssa.FieldAddr:
		if ptr, ok := x.X.Type().Underlying().(*types.Pointer); ok {
			if n, ok := types.Unalias(ptr.Elem()).(*types.Named); ok && l.types[n.Obj()] != nil {
				return elemLock{t: n.Obj(), field: x.Field}, x.X, op, read
			}
		}
	}
	return k, nil, 0, false
}

// lockedAlike reports whether one mutex is held at every access to an element of type tn.
func (l *lockedElems) lockedAlike(tn *types.TypeName) bool {
	t := l.types[tn]
	if t.other || len(t.accesses) == 0 {
		return false
	}
	return slices.ContainsFunc(l.taken[t.accesses[0].ins.Parent()], func(k elemLock) bool {
		if k.g != nil && (k.g.Pkg != l.pkg || ast.IsExported(k.g.Name())) || k.g == nil && k.t != tn {
			return false
		}
		return !slices.ContainsFunc(t.accesses, func(u elemUse) bool { return !l.held(k, u) }) && l.heldByUnlocks(k)
	})
}

// heldByUnlocks reports whether k is only locked and unlocked, and each Unlock is of a mutex that its function locked,
// so that no call unlocks it for its caller. A deferred Unlock has to be the only one: it runs when the function ends.
func (l *lockedElems) heldByUnlocks(k elemLock) bool {
	uses := l.usesOf(k)
	perFunc := map[*ssa.Function]int{}
	for _, u := range uses.unlocks {
		perFunc[u.ins.Parent()]++
	}
	return !uses.other && !slices.ContainsFunc(uses.unlocks, func(u elemUse) bool {
		_, isDefer := u.ins.(*ssa.Defer)
		return isDefer && perFunc[u.ins.Parent()] > 1 || !l.held(k, u)
	})
}

// held reports whether every way to u in its function has a Lock of k, for the element of u, with no Unlock of k for
// any element after it.
func (l *lockedElems) held(k elemLock, u elemUse) bool {
	var made ssa.Instruction // what computes u.v: before it, u.v was another element
	if k.g == nil {
		made, _ = u.v.(ssa.Instruction)
	}
	seen := map[*ssa.BasicBlock]bool{}
	var from func(b *ssa.BasicBlock, end int) bool
	from = func(b *ssa.BasicBlock, end int) bool {
		for i := end - 1; i >= 0; i-- {
			if l.budget--; l.budget < 0 {
				return false
			}
			ins := b.Instrs[i]
			if _, ok := ins.(*ssa.RunDefers); ok || ins == made {
				return false
			}
			at, v, op, read := l.lockCall(ins)
			if at != k {
				continue
			}
			if _, isDefer := ins.(*ssa.Defer); op == token.ADD && (k.g != nil || v == u.v) {
				return !read || u.read
			} else if op == token.SUB && !isDefer {
				return false
			}
		}
		if len(b.Preds) == 0 {
			return false
		}
		for _, p := range b.Preds {
			if !seen[p] {
				seen[p] = true
				if !from(p, len(p.Instrs)) {
					return false
				}
			}
		}
		return true
	}
	return from(u.ins.Block(), ssautil.IndexIn(u.ins))
}
