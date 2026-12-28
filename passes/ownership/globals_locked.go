package ownership

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// The elements of a map or slice that a package variable leads to, written under a lock.
//
//	var counters = map[string]*counter{"in": {name: "in"}, "out": {name: "out"}}
//
//	c := counters[k]
//	c.mu.Lock()
//	c.n++
//	c.mu.Unlock()
//
// or the same with one mutex, a package variable, for all of them. The map is not written, so //gosree:guarded_by has
// nothing to say on it, and no two writes happen at the same time. SAFE006 is not reported for such a variable if each write
// is seen to be one to a field of a struct type T of this package, and this holds for every field of T that is written:
//
//   - One mutex is held wherever the package reads or writes that field: a field of the same T, or an unexported package
//     variable. It was locked before in the same function, on every way, and not unlocked since (held), or every call of
//     the function is one where it is held (callersHold). For a read, RLock is enough.
//   - The mutex is only used by direct calls of Lock, RLock and their unlocks, and whoever unlocks it has locked it
//     (heldByUnlocks).
//   - The address of the field is not kept, and a map or slice in it is new memory that nothing else gets.
//
// The question is asked of the type and not of the elements, so it does not matter where a *T goes in this package: who
// has one can only use its fields. Reading or writing a whole T, or giving one to reflection (fmt.Println(c)), is a use
// of all fields. What is not understood ends the rule for T.
//
// These uses need no lock: of a T that nobody else has yet, of a field that nothing writes later, in initialisation where
// that starts no goroutine, and reads of a test itself, which come when what it started is done.

// elemLock is a mutex: the package variable g, or the one at steps of the struct type t.
type elemLock struct {
	g     *ssa.Global
	t     *elemUses
	steps string
}

// lockedAt is an operation on the mutex k. v points to the struct that has it.
type lockedAt struct {
	k elemLock
	v ssa.Value
}

// elemUse is an instruction that uses the struct at v, or a mutex in it. v is nil if it is not known which struct.
type elemUse struct {
	v     ssa.Value
	ins   ssa.Instruction
	read  bool // a lock for reading is enough, or it is an RUnlock
	field int  // or allFields
}

const allFields = -1

// elemUses is what the package does with one struct type.
type elemUses struct {
	t        types.Type
	other    bool // something that is not understood
	copied   bool // a T is loaded or stored as a whole
	exposed  bool // other packages may get one
	accesses []elemUse
	fields   map[int]*heldMemory
	proven   *bool
}

// heldMemory is what is done with the map, the slice or the variable that a field leads to.
type heldMemory struct {
	leaves   bool // it goes where its uses are not followed
	written  bool
	deep     bool // what it leads to in turn is written
	gets     bool // the field is given new memory somewhere
	getsElse bool // or memory that may be something else's
}

type lockUses struct {
	other   bool // something but Lock, RLock and their unlocks
	unlocks []elemUse
}

type lockedElems struct {
	st     *state
	x      *onceIndex
	pkg    *ssa.Package
	named  map[*types.TypeName]*elemUses
	others []*elemUses // of struct types without a name
	locks  map[elemLock]*lockUses
	taken  []elemLock
	setup  map[*ssa.Function]bool // init-only functions, whose uses do not count
	tests  *quietFuncs            // for inTest
	boxed  map[*types.TypeName]bool
	called map[*ssa.Function]bool // by package fmt and the like
	grown  []types.Type           // the types of maps that are changed after initialisation
	reset  map[*ssa.Global]bool   // the variables that are set after it
	known  map[ssa.Instruction][]*elemUses
	seen   map[usedArg]bool // arguments whose use by a call is among the accesses
	asked  map[callersKey]bool
	budget int // how many more instructions held may look at
}

type usedArg struct {
	ins ssa.Instruction
	v   ssa.Value
}

// lockedElemsBudget is about as much as reading a package of a million lines once.
const lockedElemsBudget = 10_000_000

// dropLockedElemWrites takes the variables out of globalWrites that need no report.
func (st *state) dropLockedElemWrites() {
	var elems []*ssa.Global
	l := &lockedElems{
		st: st, pkg: st.ssa.Pkg, named: map[*types.TypeName]*elemUses{}, locks: map[elemLock]*lockUses{},
		tests: &quietFuncs{st: st}, boxed: map[*types.TypeName]bool{}, called: map[*ssa.Function]bool{},
		reset: map[*ssa.Global]bool{}, known: map[ssa.Instruction][]*elemUses{}, seen: map[usedArg]bool{},
		asked: map[callersKey]bool{}, budget: lockedElemsBudget,
	}
	for g := range st.globalWrites {
		if st.ix.Muted(g.Pos(), GlobalUse) {
			continue
		}
		l.reached(g.Type(), func(t types.Type) { l.track(t) })
		elems = append(elems, g)
	}
	if len(l.named)+len(l.others) == 0 || !st.hasLockOps(st.globalFns) {
		return
	}
	l.x = st.onceIndex()
	l.collectAll()
	// In a fixed order, since the budget is for all of them.
	slices.SortFunc(elems, func(a, b *ssa.Global) int { return st.comparePos(a.Pos(), b.Pos()) })
	for _, g := range elems {
		if !slices.ContainsFunc(st.globalWriteIns[g], func(ins ssa.Instruction) bool { return !l.lockedWrite(ins) }) {
			delete(st.globalWrites, g)
		}
	}
}

// structOf returns the struct type that t is, if it can be one that is asked about, and its name, if it has one.
func (l *lockedElems) structOf(t types.Type) (*types.Struct, *types.TypeName) {
	t = types.Unalias(t)
	s, ok := t.Underlying().(*types.Struct)
	if !ok {
		return nil, nil
	}
	n, ok := t.(*types.Named)
	if !ok {
		return s, nil
	}
	if n.Obj().Pkg() != l.pkg.Pkg || n.TypeArgs().Len() > 0 || n.TypeParams().Len() > 0 {
		return nil, nil
	}
	return s, n.Obj()
}

// track makes t one of the types that are asked about.
func (l *lockedElems) track(t types.Type) {
	s, name := l.structOf(t)
	if s == nil || l.usesOf(t) != nil {
		return
	}
	u := &elemUses{t: t, fields: map[int]*heldMemory{}}
	if name != nil {
		l.named[name] = u
	} else {
		l.others = append(l.others, u)
	}
}

// usesOf returns the uses of t, or nil if it is not asked about.
func (l *lockedElems) usesOf(t types.Type) *elemUses {
	if t == nil {
		return nil
	}
	s, name := l.structOf(t)
	switch {
	case s == nil:
		return nil
	case name != nil:
		return l.named[name]
	}
	for _, u := range l.others {
		if types.Identical(u.t, t) {
			return u
		}
	}
	return nil
}

// reached calls each for the struct types of this package that a value of type t holds or leads to.
func (l *lockedElems) reached(t types.Type, each func(types.Type)) {
	seen := map[types.Type]bool{}
	var walk func(t types.Type)
	walk = func(t types.Type) {
		t = types.Unalias(t)
		if seen[t] {
			return
		}
		seen[t] = true
		switch u := t.Underlying().(type) {
		case *types.Pointer:
			walk(u.Elem())
		case *types.Slice:
			walk(u.Elem())
		case *types.Array:
			walk(u.Elem())
		case *types.Chan:
			walk(u.Elem())
		case *types.Map:
			walk(u.Key())
			walk(u.Elem())
		case *types.Struct:
			if s, _ := l.structOf(t); s != nil {
				each(t)
				for f := range s.Fields() {
					walk(f.Type())
				}
			}
		}
	}
	walk(t)
}

func (l *lockedElems) reachedUses(t types.Type) (out []*elemUses) {
	l.reached(t, func(t types.Type) {
		if u := l.usesOf(t); u != nil {
			out = append(out, u)
		}
	})
	return out
}

// within returns the uses of the types of which a value of type t holds one, or is one.
func (l *lockedElems) within(t types.Type) (out []*elemUses) {
	if u := l.usesOf(t); u != nil {
		out = append(out, u)
	}
	switch u := t.Underlying().(type) {
	case *types.Array:
		out = append(out, l.within(u.Elem())...)
	case *types.Struct:
		for f := range u.Fields() {
			out = append(out, l.within(f.Type())...)
		}
	}
	return out
}

func (l *lockedElems) lock(k elemLock) *lockUses {
	if l.locks[k] == nil {
		l.locks[k] = &lockUses{}
	}
	return l.locks[k]
}

// collectAll records what the package does with the types and mutexes.
func (l *lockedElems) collectAll() {
	st := l.st
	fns := slices.Clone(st.globalFns)
	if pkgInit := l.pkg.Func("init"); pkgInit != nil && !slices.Contains(fns, pkgInit) {
		fns = append(fns, pkgInit)
	}
	setup := st.initFuncs(st.globalFns)
	if pkgInit := l.pkg.Func("init"); pkgInit != nil {
		setup[pkgInit] = true
	}
	starts := false
	for _, fn := range fns {
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			if setup[fn] {
				_, is := st.spawnOf(fn, ins)
				starts = starts || is
				return
			}
			switch x := ins.(type) {
			case *ssa.MapUpdate:
				if _, own := x.Map.(*ssa.MakeMap); !own {
					l.grown = append(l.grown, x.Map.Type())
				}
			case *ssa.Store:
				if g, ok := x.Addr.(*ssa.Global); ok {
					l.reset[g] = true
				}
			case ssa.CallInstruction:
				if b, ok := x.Common().Value.(*ssa.Builtin); ok && (b.Name() == "delete" || b.Name() == "clear") {
					l.grown = append(l.grown, x.Common().Args[0].Type())
				}
			}
		})
	}
	if !starts {
		l.setup = setup
	}
	isMain := l.pkg.Pkg.Name() == "main"
	for _, m := range l.pkg.Members {
		if g, ok := m.(*ssa.Global); ok {
			t := g.Type().(*types.Pointer).Elem()
			uses := l.within(t)
			if p, ok := t.Underlying().(*types.Pointer); ok {
				uses = append(uses, l.within(p.Elem())...)
			}
			for _, u := range uses {
				u.other = true // it is no element
			}
			if ast.IsExported(g.Name()) && !isMain {
				l.expose(t)
			}
		}
	}
	for _, fn := range fns {
		if fn.Parent() == nil && ast.IsExported(fn.Name()) && !isMain && !l.tests.inTest(fn) {
			for _, t := range resultTypes(fn) {
				l.expose(t)
			}
		}
		ssautil.ForEachInstr(fn, l.collect)
	}
}

func (l *lockedElems) expose(t types.Type) {
	for _, u := range l.reachedUses(t) {
		u.exposed = true
	}
}

// add records a use of the struct type t, unless it needs no lock.
func (l *lockedElems) add(t *elemUses, u elemUse) {
	l.known[u.ins] = append(l.known[u.ins], t)
	fn := u.ins.Parent()
	if l.setup[fn] || u.v != nil && l.isNew(u.v, u.ins) || u.read && l.tests.inTest(fn) && !l.started(fn) {
		return
	}
	t.accesses = append(t.accesses, u)
}

// started reports whether fn is a literal, or in one, that may run on another goroutine than the function around it.
func (l *lockedElems) started(fn *ssa.Function) bool {
	for ; fn.Parent() != nil; fn = fn.Parent() {
		if sites, ok := l.callsOf(fn); !ok || len(sites) == 0 {
			return true
		}
	}
	return false
}

// isNew reports whether the struct at v is still in the hands of who made it where ins is.
func (l *lockedElems) isNew(v ssa.Value, ins ssa.Instruction) bool {
	for {
		switch x := v.(type) {
		case *ssa.FieldAddr:
			v = x.X
			continue
		case *ssa.IndexAddr:
			if isPointer(x.X.Type()) {
				v = x.X
				continue
			}
		}
		break
	}
	return l.x.privateAt(v, ins, map[*ssa.Parameter]bool{}, func(c *ssa.Call) bool {
		callee := canonicalBodyFn(c.Call.StaticCallee())
		if callee == nil || c.Call.Signature().Results().Len() != 1 {
			return false
		}
		sum := l.st.summary(callee)
		return sum.isFreshResult(0) && !slices.ContainsFunc(sum.links, func(l Link) bool { return l.B == len(c.Call.Args) })
	})
}

// collect records what ins does.
func (l *lockedElems) collect(ins ssa.Instruction) {
	ats, op, read := l.lockCall(ins)
	for _, at := range ats {
		if op == token.ADD {
			if !slices.Contains(l.taken, at.k) {
				l.taken = append(l.taken, at.k)
			}
		} else {
			l.lock(at.k).unlocks = append(l.lock(at.k).unlocks, elemUse{v: at.v, ins: ins, read: read})
		}
	}
	if op == 0 {
		var opBuf [8]*ssa.Value
		for _, o := range ins.Operands(opBuf[:0]) {
			if g, ok := (*o).(*ssa.Global); ok && isMutex(g.Type().(*types.Pointer).Elem()) {
				if _, debug := ins.(*ssa.DebugRef); !debug {
					l.lock(elemLock{g: g}).other = true
				}
			}
		}
	}
	switch x := ins.(type) {
	case *ssa.FieldAddr:
		if t := l.usesOf(pointee(x.X.Type())); t != nil && !l.inStruct(x.X) {
			l.address(t, x.X, x.Field, x)
		}
	case *ssa.UnOp:
		if x.Op == token.MUL {
			l.whole(x, x.X, x.Type(), true)
		}
	case *ssa.Store:
		l.whole(x, x.Addr, x.Val.Type(), false)
	case *ssa.ChangeType:
		if p, ok := x.X.Type().Underlying().(*types.Pointer); ok {
			for _, t := range l.within(p.Elem()) { // another type names the same fields
				t.other = t.other || !types.Identical(pointee(x.Type()), p.Elem())
			}
		}
	case *ssa.Convert:
		if isUnsafeOrUintptr(x.Type()) {
			for _, t := range l.reachedUses(x.X.Type()) {
				t.other = true
			}
		}
	case *ssa.MakeInterface:
		l.box(x)
	case ssa.CallInstruction:
		l.foreign(x)
	}
}

// inStruct reports whether the address v is that of a part of a struct that is asked about.
func (l *lockedElems) inStruct(v ssa.Value) bool {
	for {
		switch x := v.(type) {
		case *ssa.FieldAddr:
			if l.usesOf(pointee(x.X.Type())) != nil {
				return true
			}
			v = x.X
		case *ssa.IndexAddr:
			if !isPointer(x.X.Type()) {
				return false
			}
			v = x.X
		default:
			return false
		}
	}
}

// whole records that ins loads or stores a value of type t at addr.
func (l *lockedElems) whole(ins ssa.Instruction, addr ssa.Value, t types.Type, read bool) {
	for _, u := range l.within(t) {
		var v ssa.Value
		if u == l.usesOf(t) {
			v = addr
		}
		if !l.isNew(addr, ins) {
			u.copied = true
		}
		l.add(u, elemUse{v: v, ins: ins, read: read, field: allFields})
		if v == nil && l.isNew(addr, ins) {
			u.accesses = slices.DeleteFunc(u.accesses, func(a elemUse) bool { return a.ins == ins })
		}
	}
}

// foreign records what the call ins of a function of another package, or of a generic one, does with a struct that it
// is given a typed pointer to.
func (l *lockedElems) foreign(ins ssa.CallInstruction) {
	cc := ins.Common()
	if b, ok := cc.Value.(*ssa.Builtin); ok {
		if b.Name() == "append" || b.Name() == "copy" {
			for i, a := range cc.Args {
				for _, t := range l.within(elemType(a.Type())) {
					l.add(t, elemUse{ins: ins, read: i > 0, field: allFields})
					t.copied = true
				}
			}
		}
		return
	}
	callee := cc.StaticCallee()
	if callee == nil || callee.Pkg == l.pkg && callee.Origin() == nil || callee.Synthetic != "" && callee.Origin() == nil && len(callee.Blocks) > 0 || onlyKeeps(callee) {
		return
	}
	for i, a := range cc.Args {
		var t types.Type
		switch u := a.Type().Underlying().(type) {
		case *types.Pointer:
			t = u.Elem()
		case *types.Slice:
			t = u.Elem()
		default:
			continue
		}
		for _, u := range l.within(t) {
			var v ssa.Value
			if u == l.usesOf(pointee(a.Type())) {
				v = a
			}
			l.add(u, elemUse{v: v, ins: ins, read: !l.st.summary(callee).writes(i), field: allFields})
			l.seen[usedArg{ins, a}] = true
		}
	}
}

// onlyKeeps reports whether fn, of a container or of package atomic, does not look at what its arguments point to.
func onlyKeeps(fn *ssa.Function) bool {
	obj := ssaFuncObj(fn)
	if obj == nil || obj.Pkg() == nil {
		return false
	}
	path := obj.Pkg().Path()
	return path == "sync" || path == atomicPkg || strings.HasPrefix(path, "container/")
}

// box records what happens to a struct that is put in an interface. By one with methods only these are called. An any is
// for reflection, which may read all fields, or write them: json.Unmarshal(data, c).
func (l *lockedElems) box(x *ssa.MakeInterface) {
	uses := l.reachedUses(x.X.Type())
	if len(uses) == 0 {
		return
	}
	for _, t := range uses {
		if _, name := l.structOf(t.t); name != nil {
			l.boxed[name] = true
		}
	}
	if !types.Identical(x.Type().Underlying(), emptyInterface) {
		return
	}
	calls, ok := givenOnly(x)
	if !ok {
		for _, t := range uses {
			t.other = true
		}
		return
	}
	for _, c := range calls {
		callee := c.ins.Common().StaticCallee()
		if callee != nil && onlyKeeps(callee) {
			continue
		}
		obj := ssaFuncObj(callee)
		if callee != nil && l.st.followable(canonicalBodyFn(callee)) {
			if e := l.st.paramEffect(callee, c.arg, useShared); e&(effectKeep|effectStart|effectReturn) != 0 {
				for _, t := range uses {
					t.other = true
				}
				continue
			}
		}
		if obj != nil && obj.Pkg() != nil {
			// A String method is called instead of looking at the fields.
			if by := methodsCalledBy(obj); by != nil {
				method := false
				by.each(x.X.Type(), func(recv types.Type, name string, loads int) {
					if m := l.st.methodOf(recv, l.pkg.Pkg, name); m != nil {
						l.called[m] = true
						method = method || loads == 0
					}
				})
				if method {
					continue
				}
			}
		}
		for _, t := range uses {
			var v ssa.Value
			if t == l.usesOf(pointee(x.X.Type())) {
				v = x.X
			}
			l.add(t, elemUse{v: v, ins: c.ins, read: obj == nil || !fillsAny(obj.Name()), field: allFields})
		}
	}
}

// givenTo is a call that a value is an argument of.
type givenTo struct {
	ins *ssa.Call
	arg int
}

// givenOnly returns the calls that the interface x is an argument of, also as one of a ...any. ok is false if anything else
// is done with it.
func givenOnly(x *ssa.MakeInterface) (calls []givenTo, ok bool) {
	var visit func(v ssa.Value) bool
	visit = func(v ssa.Value) bool {
		for _, ref := range *v.Referrers() {
			switch r := ref.(type) {
			case *ssa.DebugRef, *ssa.Panic:
			case *ssa.Call:
				for i, a := range r.Call.Args {
					if a == v {
						calls = append(calls, givenTo{r, i})
					}
				}
			case *ssa.Store:
				elem, isElem := r.Addr.(*ssa.IndexAddr)
				if !isElem || r.Val != v {
					return false
				}
				args, isList := elem.X.(*ssa.Alloc)
				if !isList || args.Comment != "varargs" {
					return false
				}
				for _, use := range *args.Referrers() {
					if s, isSlice := use.(*ssa.Slice); isSlice && !visit(s) {
						return false
					}
				}
			default:
				return false
			}
		}
		return true
	}
	ok = visit(x)
	return calls, ok
}

// address records what is done with addr, field i, or a part of it, of the struct at v, of type t.
func (l *lockedElems) address(t *elemUses, v ssa.Value, i int, addr ssa.Value) {
	at := pointee(addr.Type())
	add := func(ins ssa.Instruction, read bool) { l.add(t, elemUse{v: v, ins: ins, read: read, field: i}) }
	for _, ref := range *addr.Referrers() {
		if ats, op, _ := l.lockCall(ref); op != 0 && len(ats) > 0 {
			continue
		}
		if isMutex(at) {
			if _, debug := ref.(*ssa.DebugRef); !debug {
				for _, at := range l.mutexesAt(addr) {
					l.lock(at.k).other = true // TryLock, or its address in a variable
				}
			}
			continue
		}
		switch r := ref.(type) {
		case *ssa.DebugRef:
		case *ssa.UnOp:
			add(r, true)
			l.contents(t, v, i, r, false)
		case *ssa.Store:
			if r.Val == addr {
				t.other = true
				continue
			}
			add(r, false)
			if holdsPlace(r.Val.Type()) {
				if _, isNil := r.Val.(*ssa.Const); isNil {
					continue
				}
				if h := l.held(t, i); newFor(r.Val, r) {
					h.gets = true
				} else {
					h.getsElse = true
				}
			}
		case *ssa.FieldAddr:
			l.address(t, v, i, r)
		case *ssa.IndexAddr:
			l.address(t, v, i, r)
		case *ssa.Call:
			callee := r.Call.StaticCallee()
			if callee == nil {
				t.other = true
				continue
			}
			for j, a := range r.Call.Args {
				if a != addr || l.st.cls.Shareable(addr.Type()) {
					continue // an atomic number, a WaitGroup
				}
				e := l.st.paramEffect(callee, j, useShared)
				if e&(effectKeep|effectStart|effectReturn) != 0 {
					t.other = true
				}
				add(r, e&effectWrite == 0)
				l.seen[usedArg{r, a}] = true
			}
		default:
			if !l.st.cls.Shareable(addr.Type()) {
				t.other = true
			}
		}
	}
}

func (l *lockedElems) held(t *elemUses, i int) *heldMemory {
	if t.fields[i] == nil {
		t.fields[i] = &heldMemory{}
	}
	return t.fields[i]
}

// holdsPlace reports whether a value of type t leads to memory whose uses the type does not tell: that of a slice, a map
// or a pointer to a number. Of a pointer to a struct the fields do.
func holdsPlace(t types.Type) bool {
	switch u := t.Underlying().(type) {
	case *types.Slice, *types.Map:
		return true
	case *types.Pointer:
		_, isStruct := u.Elem().Underlying().(*types.Struct)
		return !isStruct
	case *types.Struct:
		for f := range u.Fields() {
			if holdsPlace(f.Type()) {
				return true
			}
		}
	case *types.Array:
		return holdsPlace(u.Elem())
	}
	return false
}

// contents records what is done with val, a map, slice or pointer that was loaded from field i of the struct at v. deep
// says that it was loaded from one of these.
func (l *lockedElems) contents(t *elemUses, v ssa.Value, i int, val ssa.Value, deep bool) {
	if !holdsPlace(val.Type()) || l.st.cls.Shareable(val.Type()) {
		return
	}
	h := l.held(t, i)
	use := func(ins ssa.Instruction, read bool) {
		switch {
		case deep:
			h.deep = h.deep || !read
			return
		case !read:
			h.written = true
		}
		l.add(t, elemUse{v: v, ins: ins, read: read, field: i})
	}
	leaves := func() { h.leaves = h.leaves || !deep }
	var elem func(addr ssa.Value)
	elem = func(addr ssa.Value) {
		for _, ref := range *addr.Referrers() {
			switch r := ref.(type) {
			case *ssa.DebugRef:
			case *ssa.UnOp:
				use(r, true)
				l.contents(t, v, i, r, true)
			case *ssa.Store:
				if r.Addr == addr {
					use(r, false)
				} else {
					leaves()
				}
			case *ssa.FieldAddr:
				elem(r)
			case *ssa.IndexAddr:
				elem(r)
			default:
				leaves()
			}
		}
	}
	for _, ref := range *val.Referrers() {
		switch r := ref.(type) {
		case *ssa.DebugRef, *ssa.BinOp:
		case *ssa.UnOp:
			use(r, true)
			l.contents(t, v, i, r, true)
		case *ssa.IndexAddr:
			elem(r)
		case *ssa.Lookup:
			use(r, true)
			if r.CommaOk {
				for _, e := range *r.Referrers() {
					if e, ok := e.(*ssa.Extract); ok {
						l.contents(t, v, i, e, true)
					}
				}
			} else {
				l.contents(t, v, i, r, true)
			}
		case *ssa.Range:
			for _, next := range *r.Referrers() {
				if next, ok := next.(*ssa.Next); ok {
					use(next, true)
					for _, e := range *next.Referrers() {
						if e, ok := e.(*ssa.Extract); ok {
							l.contents(t, v, i, e, true)
						}
					}
				}
			}
		case *ssa.MapUpdate:
			if r.Map == val {
				use(r, false)
			} else {
				leaves()
			}
		case *ssa.Store:
			if r.Addr == val {
				use(r, false)
			} else if to, ok := r.Addr.(*ssa.FieldAddr); !ok || !newFor(r.Val, r) || to.Field != i {
				leaves()
			}
		case *ssa.Slice:
			l.contents(t, v, i, r, deep)
		case *ssa.ChangeType:
			l.contents(t, v, i, r, deep)
		case *ssa.MakeInterface:
			calls, ok := givenOnly(r)
			if !ok {
				leaves()
			}
			for _, c := range calls {
				use(c.ins, true)
			}
		case *ssa.Call:
			l.contentsGiven(t, v, i, val, r, deep, use, leaves)
		default:
			leaves()
		}
	}
}

// contentsGiven is contents for the call r that val is an argument of.
func (l *lockedElems) contentsGiven(t *elemUses, v ssa.Value, i int, val ssa.Value, r *ssa.Call, deep bool, use func(ssa.Instruction, bool), leaves func()) {
	if b, ok := r.Call.Value.(*ssa.Builtin); ok {
		switch b.Name() {
		case "len", "cap":
		case "append":
			if r.Call.Args[0] != val {
				use(r, true)
				return
			}
			use(r, false)
			l.contents(t, v, i, r, deep)
		case "copy", "delete", "clear":
			use(r, r.Call.Args[0] != val)
		default:
			use(r, true)
		}
		return
	}
	callee := r.Call.StaticCallee()
	for j, a := range r.Call.Args {
		if a != val {
			continue
		}
		e := effectAll
		if callee != nil {
			e = l.st.paramEffect(callee, j, useShared)
		}
		if e&(effectKeep|effectStart|effectReturn) != 0 {
			leaves()
		}
		use(r, e&effectWrite == 0)
		l.seen[usedArg{r, a}] = true
	}
}

func isMutex(t types.Type) bool {
	n, ok := types.Unalias(t).(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == "sync" && (n.Obj().Name() == "Mutex" || n.Obj().Name() == "RWMutex")
}

// lockCall returns the mutex that ins locks (ADD) or unlocks (SUB), also in a defer, by a direct call of the method, once
// for each struct it is in, and whether that is for reading. op is 0 for anything else.
func (l *lockedElems) lockCall(ins ssa.Instruction) (ats []lockedAt, op token.Token, read bool) {
	c, ok := ins.(ssa.CallInstruction)
	if !ok {
		return nil, 0, false
	}
	callee := c.Common().StaticCallee()
	if callee == nil || callee.Signature.Recv() == nil || len(c.Common().Args) != 1 {
		return nil, 0, false
	}
	recv, ok := callee.Signature.Recv().Type().(*types.Pointer)
	if !ok || !isMutex(recv.Elem()) {
		return nil, 0, false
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
		return nil, 0, false
	}
	return l.mutexesAt(c.Common().Args[0]), op, read
}

// mutexesAt returns the names of the mutex at addr.
func (l *lockedElems) mutexesAt(addr ssa.Value) (ats []lockedAt) {
	if g, ok := addr.(*ssa.Global); ok {
		return []lockedAt{{k: elemLock{g: g}}}
	}
	steps := ""
	for {
		x, ok := addr.(*ssa.FieldAddr)
		if !ok {
			return ats
		}
		steps, addr = "."+strconv.Itoa(x.Field)+steps, x.X
		if t := l.usesOf(pointee(addr.Type())); t != nil {
			ats = append(ats, lockedAt{elemLock{t: t, steps: steps}, addr})
		}
	}
}

// lockedWrite reports whether ins, which writes an element, is one of the writes that need no report.
func (l *lockedElems) lockedWrite(ins ssa.Instruction) bool {
	need := l.known[ins]
	if c, ok := ins.(ssa.CallInstruction); ok {
		cc := c.Common()
		callee := cc.StaticCallee()
		if _, builtin := cc.Value.(*ssa.Builtin); !builtin {
			if callee != nil && (callee.Pkg != l.pkg || callee.Origin() != nil) && len(need) == 0 {
				return false
			}
			if cc.IsInvoke() && len(l.reachedUses(cc.Value.Type())) == 0 && slices.ContainsFunc(cc.Args, func(a ssa.Value) bool { return isInterface(a.Type()) }) {
				return false
			}
			for i, a := range cc.Args {
				if l.seen[usedArg{ins, a}] || !mayReferenceMemory(a.Type()) || isFunc(a.Type()) || callee != nil && !l.st.summary(callee).writes(i) {
					continue
				}
				switch u := a.Type().Underlying().(type) {
				case *types.Pointer:
					if l.usesOf(u.Elem()) == nil {
						return false
					}
				case *types.Map:
					if l.grows(u) {
						return false
					}
				default:
					if len(need) == 0 {
						return false
					}
					continue
				}
				need = append(need, l.reachedUses(a.Type())...)
			}
		}
	}
	return len(need) > 0 && !slices.ContainsFunc(need, func(t *elemUses) bool { return !l.lockedAlike(t) })
}

func (l *lockedElems) grows(t types.Type) bool {
	return slices.ContainsFunc(l.grown, func(u types.Type) bool { return types.Identical(u.Underlying(), t.Underlying()) })
}

// lockedAlike reports whether for each field of t that is written one mutex is held at every use of it.
func (l *lockedElems) lockedAlike(t *elemUses) bool {
	if t.proven == nil {
		ok := l.provenLocked(t)
		t.proven = &ok
	}
	return *t.proven
}

func (l *lockedElems) provenLocked(t *elemUses) bool {
	if t.other {
		return false
	}
	s := t.t.Underlying().(*types.Struct)
	for i := range s.NumFields() {
		written := func(u elemUse) bool { return !u.read && (u.field == i || u.field == allFields) }
		if isMutex(s.Field(i).Type()) || !slices.ContainsFunc(t.accesses, written) {
			continue // it is as it was made
		}
		if t.exposed && s.Field(i).Exported() {
			return false
		}
		if h := t.fields[i]; h != nil && holdsPlace(s.Field(i).Type()) {
			if h.deep || h.leaves || h.written && (t.copied || h.getsElse || !h.gets) {
				return false
			}
		}
		if !slices.ContainsFunc(l.taken, func(k elemLock) bool { return l.guards(k, t, i) }) {
			return false
		}
	}
	return true
}

// guards reports whether k is held at every use of field i of t.
func (l *lockedElems) guards(k elemLock, t *elemUses, i int) bool {
	if k.g != nil && (k.g.Pkg != l.pkg || ast.IsExported(k.g.Name()) && l.pkg.Pkg.Name() != "main") || k.g == nil && k.t != t {
		return false
	}
	for _, u := range t.accesses {
		if u.field != i && u.field != allFields {
			continue
		}
		if k.g == nil && (u.v == nil || u.field == allFields && !u.read) { // the mutex itself is overwritten
			return false
		}
		if !l.isHeld(k, u, false) {
			return false
		}
	}
	return l.heldByUnlocks(k)
}

// heldByUnlocks reports whether k is only locked and unlocked, and each Unlock is of a mutex that its function locked,
// so that no call unlocks it for its caller. A deferred Unlock has to be the only one on its way through the function,
// since it runs when that ends. One in a literal that is only deferred counts as deferred itself.
func (l *lockedElems) heldByUnlocks(k elemLock) bool {
	uses := l.lock(k)
	if uses.other {
		return false
	}
	type unlock struct {
		elemUse
		deferred bool
	}
	var all []unlock
	for _, u := range uses.unlocks {
		_, deferred := u.ins.(*ssa.Defer)
		if fn := u.ins.Parent(); !deferred && fn.Parent() != nil {
			if d := onlyDeferred(l.x.uses[fn]); d != nil {
				u.ins, deferred = d, true
			}
		}
		all = append(all, unlock{u, deferred})
	}
	for i, u := range all {
		if !l.isHeld(k, u.elemUse, true) {
			return false
		}
		if !u.deferred {
			continue
		}
		after := ssautil.ReachableAfter(u.ins)
		for j, v := range all {
			if i != j && u.ins.Parent() == v.ins.Parent() && (u.ins == v.ins || after(v.ins) || ssautil.ReachableAfter(v.ins)(u.ins)) {
				return false
			}
		}
	}
	return true
}

// onlyDeferred returns the defer that is the only use of a literal, or nil.
func onlyDeferred(uses []fnUse) ssa.Instruction {
	if len(uses) != 1 || uses[0].kind != useCall {
		return nil
	}
	d, ok := uses[0].ins.(*ssa.Defer)
	if !ok {
		return nil
	}
	return d
}

// elemID says which struct a value points to: the one at path, or the element of the map in the package variable m that
// has the key at key, or key itself if that is a constant.
type elemID struct {
	path guardPath
	m    *ssa.Global
	key  guardPath
	is   string
}

// idOf returns the name of the struct at v, and what computes it: before that instruction the name was another one's.
func (l *lockedElems) idOf(v ssa.Value) (elemID, ssa.Instruction) {
	p, ok := outerPath(v)
	if !ok {
		p = guardPath{root: v}
	}
	made, _ := p.root.(ssa.Instruction)
	look, ok := p.root.(*ssa.Lookup)
	if e, isPart := p.root.(*ssa.Extract); isPart && e.Index == 0 {
		look, ok = e.Tuple.(*ssa.Lookup)
	}
	if !ok {
		return elemID{path: p}, made
	}
	from, ok := look.X.(*ssa.UnOp)
	if !ok || from.Op != token.MUL {
		return elemID{path: p}, made
	}
	g, ok := from.X.(*ssa.Global)
	if !ok || l.reset[g] || l.grows(look.X.Type()) {
		return elemID{path: p}, made
	}
	id := elemID{path: guardPath{steps: p.steps}, m: g}
	if l.keyOf(&id, look.Index) {
		made, _ = id.key.root.(ssa.Instruction)
		return id, made
	}
	return elemID{path: p}, made
}

// keyOf sets the key of id to v.
func (l *lockedElems) keyOf(id *elemID, v ssa.Value) bool {
	if c, ok := v.(*ssa.Const); ok && c.Value != nil && c.Value.Kind() != constant.Unknown {
		id.key, id.is = guardPath{}, c.Value.ExactString()
		return true
	}
	p, ok := outerPath(v)
	id.key = p
	return ok
}

// atCall turns id, in fn, into the name of the same struct where fn is called with args.
func (l *lockedElems) atCall(id elemID, fn *ssa.Function, args []ssa.Value) (elemID, ssa.Instruction, bool) {
	arg := func(root ssa.Value) (ssa.Value, bool) {
		if functionOf(root) != fn {
			return nil, true
		}
		p, ok := root.(*ssa.Parameter)
		if i := slices.Index(fn.Params, p); ok && i < len(args) {
			return args[i], true
		}
		return nil, false
	}
	if id.m != nil {
		if id.is != "" {
			return id, nil, true
		}
		a, ok := arg(id.key.root)
		if ok && a != nil {
			steps := id.key.steps
			if ok = l.keyOf(&id, a); ok && steps != "" {
				ok = id.is == ""
				id.key.steps += steps
			}
		}
		made, _ := id.key.root.(ssa.Instruction)
		return id, made, ok
	}
	a, ok := arg(id.path.root)
	if ok && a != nil {
		at, made := l.idOf(a)
		at.path.steps += id.path.steps
		return at, made, true
	}
	made, _ := id.path.root.(ssa.Instruction)
	return id, made, ok
}

// isHeld reports whether every way to u in its function has a Lock of k, for the struct of u, with no Unlock of k for any
// struct after it. Unless here is set, the function may also be one that is only called where k is held.
func (l *lockedElems) isHeld(k elemLock, u elemUse, here bool) bool {
	var id elemID
	var made ssa.Instruction
	if k.g == nil {
		id, made = l.idOf(u.v)
	}
	return l.heldAt(k, id, made, u.ins, u.read, here)
}

func (l *lockedElems) heldAt(k elemLock, id elemID, made, ins ssa.Instruction, read, here bool) bool {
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
			ats, op, reading := l.lockCall(ins)
			for _, at := range ats {
				if at.k != k {
					continue
				}
				if _, isDefer := ins.(*ssa.Defer); op == token.SUB && !isDefer {
					return false
				}
				if op == token.ADD {
					same := k.g != nil
					if !same {
						other, _ := l.idOf(at.v)
						same = other == id
					}
					if same {
						return !reading || read
					}
				}
			}
		}
		if len(b.Preds) == 0 {
			return !here && b.Index == 0 && l.callersHold(k, id, b.Parent(), read)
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
	return from(ins.Block(), ssautil.IndexIn(ins))
}

type callersKey struct {
	k    elemLock
	id   elemID
	fn   *ssa.Function
	read bool
}

// callersHold reports whether k is held, for the struct id, at every call of fn.
func (l *lockedElems) callersHold(k elemLock, id elemID, fn *ssa.Function, read bool) bool {
	key := callersKey{k, id, fn, read}
	if l.asked[key] {
		return true // the calls that led here decide
	}
	l.asked[key] = true
	defer delete(l.asked, key)
	sites, ok := l.callsOf(fn)
	if !ok || len(sites) == 0 {
		return false
	}
	at := func(s elemCall) bool {
		if k.g != nil {
			return l.heldAt(k, id, nil, s.ins, read, false)
		}
		here, made, ok := l.atCall(id, fn, s.args)
		return ok && l.heldAt(k, here, made, s.ins, read, false)
	}
	return !slices.ContainsFunc(sites, func(s elemCall) bool {
		if at(s) {
			return false
		}
		// Not held where the literal is handed over, but where it is called there.
		return len(s.inner) == 0 || slices.ContainsFunc(s.inner, func(s elemCall) bool { return !at(s) })
	})
}

// elemCall is a call of a function with args, or one that is handed the function and calls it, at inner if that is known,
// before it returns.
type elemCall struct {
	ins   *ssa.Call
	args  []ssa.Value
	inner []elemCall
}

// callsOf returns the calls of fn, a function of this package. ok is false if there may be others, or one that runs beside
// or after the function it is in.
func (l *lockedElems) callsOf(fn *ssa.Function) (out []elemCall, ok bool) {
	if l.called[fn] {
		return nil, false
	}
	if fn.Parent() == nil && fn.Synthetic == "" {
		if l.x.invoked[fn.Name()] || ast.IsExported(fn.Name()) && (l.pkg.Pkg.Name() != "main" || l.hasBoxed(fn)) {
			return nil, false
		}
	}
	made := map[*ssa.MakeClosure]bool{}
	for _, u := range l.x.uses[fn] {
		var sites []elemCall
		if u.mc == nil {
			sites, ok = l.usedAt(fn, u.ins)
		} else {
			if made[u.mc] {
				continue
			}
			made[u.mc] = true
			sites, ok = l.usesAt(u.mc)
		}
		if !ok {
			return nil, false
		}
		out = append(out, sites...)
	}
	return out, true
}

// hasBoxed reports whether fn is a method of a type that is put in interfaces, by which others may call it.
func (l *lockedElems) hasBoxed(fn *ssa.Function) bool {
	recv := fn.Signature.Recv()
	if recv == nil {
		return false
	}
	t := recv.Type()
	if p := pointee(t); p != nil {
		t = p
	}
	n, ok := types.Unalias(t).(*types.Named)
	return !ok || l.boxed[n.Obj()]
}

// usesAt is callsOf for the function value v.
func (l *lockedElems) usesAt(v ssa.Value) (out []elemCall, ok bool) {
	for _, ref := range *v.Referrers() {
		sites, ok := l.usedAt(v, ref)
		if !ok {
			return nil, false
		}
		out = append(out, sites...)
	}
	return out, true
}

// usedAt returns the calls of v that its use in ins leads to.
func (l *lockedElems) usedAt(v ssa.Value, ins ssa.Instruction) (out []elemCall, ok bool) {
	switch r := ins.(type) {
	case *ssa.DebugRef:
		return nil, true
	case *ssa.ChangeType:
		return l.usesAt(r)
	case *ssa.Call:
		if r.Call.Value == v {
			return []elemCall{{ins: r, args: r.Call.Args}}, !slices.Contains(r.Call.Args, v)
		}
		callee := r.Call.StaticCallee()
		if callee == nil {
			return nil, false
		}
		s := elemCall{ins: r}
		for i, a := range r.Call.Args {
			if a != v {
				continue
			}
			if !l.st.summary(callee).syncCalls(i) {
				return nil, false
			}
			if callee.Pkg == l.pkg && i < len(callee.Params) {
				for _, ref := range *callee.Params[i].Referrers() {
					if c, ok := ref.(*ssa.Call); ok && c.Call.Value == callee.Params[i] {
						s.inner = append(s.inner, elemCall{ins: c, args: c.Call.Args})
					} else if _, debug := ref.(*ssa.DebugRef); !debug {
						return []elemCall{{ins: r}}, true
					}
				}
			}
		}
		return []elemCall{s}, true
	case *ssa.Store: // var visit func(string); visit = func(k string) { ... visit(d) ... }
		cell, isCell := r.Addr.(*ssa.Alloc)
		if !isCell || r.Val != v || soleStored(cell) != v {
			return nil, false
		}
		for _, name := range namesOf(cell) {
			for _, ref := range *name.Referrers() {
				switch x := ref.(type) {
				case *ssa.DebugRef, *ssa.MakeClosure, *ssa.Store:
				case *ssa.UnOp:
					sites, ok := l.usesAt(x)
					if !ok {
						return nil, false
					}
					out = append(out, sites...)
				default:
					return nil, false
				}
			}
		}
		return out, true
	}
	return nil, false
}
