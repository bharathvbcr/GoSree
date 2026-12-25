package ownership

import (
	"cmp"
	"fmt"
	"go/token"
	"go/types"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/types/typeutil"

	"github.com/bharathvbcr/gosree/internal/spawners"
	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// Unlocks under another name. The held set names a mutex by its path. An unlock that names a mutex
// that is not in the set (gmp.Unlock() with var gmp = &mu, ms[i].Unlock(), get().Unlock()) may be
// of one that is, under a second name. Which held mutexes it can be is decided by where they are:
//
//   - by position: the mutex of a struct is only ever reached as that field of that struct type, a
//     mutex that is a variable of its own only through a plain pointer to a mutex, and no variable
//     is another variable;
//   - by address: a package mutex can have a second name only if its address, or that of a struct it
//     is in, is used as a value somewhere in the package (stored, passed, returned, boxed, a
//     method's receiver; methods and variable initialisers included). An exported variable counts
//     as used that way: an importer can take its address and hand it back, and is not seen here.
//     The same goes for a variable of another package.
//   - by what is around to be called, for an unlock behind a call that could not be resolved, in a
//     function this one calls or on another goroutine (hook(), l.Unlock(), cb.Done()): a function of
//     the package that unlocks the held mutex has to be used as a value of that signature, or be
//     that method of a type put in an interface;
//   - by region, for a mutex that is not a package variable: only what the unlocked pointer, or the
//     container it was read from, may point to.
//
// An unlock of a mutex this code locked itself is of that mutex and no other: were it also the held
// one, the second Lock would not have returned. So a mutex with no path is kept in the held set too,
// under the expression it was locked by (an opaque name), to be matched by its unlock.

// opaqueMark starts the steps of an opaque name. No guard path starts with it.
const opaqueMark = "?"

func (p guardPath) opaque() bool { return strings.HasPrefix(p.steps, opaqueMark) }

// lockName is the name the held set has for the mutex that is steps on from v: its path, or an
// opaque name.
func lockName(v ssa.Value, steps string) guardPath {
	if p, ok := pathOf(v); ok {
		return guardPath{p.root, p.steps + steps}
	}
	root, text := lockExpr(v, 0)
	return guardPath{root, opaqueMark + text + steps}
}

// lockNames is every name the held set may have for that mutex: lockName, and for a path from a value
// that can be computed again (lockFor(k), m[k]) the opaque name too, which the next computation has
// in common with it. The path is what a guard is looked up by.
func lockNames(v ssa.Value, steps string) []guardPath {
	name := lockName(v, steps)
	if name.opaque() {
		return []guardPath{name}
	}
	if root, text := lockExpr(name.root, 0); text != "" {
		return []guardPath{name, {root, opaqueMark + text + name.steps}}
	}
	return []guardPath{name}
}

// holds reports whether the mutex steps on from v is in the set by any of its names.
func (s lockset) holds(v ssa.Value, steps string) bool {
	return slices.ContainsFunc(lockNames(v, steps), func(p guardPath) bool { _, ok := s[p]; return ok })
}

// take adds the mutex steps on from v, by all its names.
func (s lockset) take(v ssa.Value, steps string, mode lockMode) {
	for _, p := range lockNames(v, steps) {
		s[p] = max(s[p], mode)
	}
}

// drop removes the mutex steps on from v, by all its names.
func (s lockset) drop(v ssa.Value, steps string) {
	for _, p := range lockNames(v, steps) {
		delete(s, p)
	}
}

// lockExpr writes out how v is computed. Two values written alike are taken to be the same mutex as
// long as nothing they load is stored to in between (forgetLoads): conns[i].mu.Unlock() is of what
// conns[i].mu.Lock() locked.
func lockExpr(v ssa.Value, depth int) (ssa.Value, string) {
	const maxDepth = 12 // a longer expression is only itself: its unlock is taken for one of another mutex
	if depth > maxDepth {
		return v, ""
	}
	sub := func(x ssa.Value) string {
		root, text := lockExpr(x, depth+1)
		if c, ok := root.(*ssa.Const); ok {
			return c.String() + text
		}
		return fmt.Sprintf("%p%s", root, text)
	}
	then := func(x ssa.Value, step string) (ssa.Value, string) {
		root, text := lockExpr(x, depth+1)
		return root, text + step
	}
	switch x := v.(type) {
	case *ssa.ChangeType:
		return lockExpr(x.X, depth+1)
	case *ssa.Convert:
		return then(x.X, "("+x.Type().String()+")")
	case *ssa.FieldAddr:
		return then(x.X, "."+strconv.Itoa(x.Field))
	case *ssa.Field:
		return then(x.X, "."+strconv.Itoa(x.Field))
	case *ssa.IndexAddr:
		return then(x.X, "["+sub(x.Index)+"]")
	case *ssa.Index:
		return then(x.X, "["+sub(x.Index)+"]")
	case *ssa.Lookup:
		return then(x.X, loadTag(x.X.Type())+"["+sub(x.Index)+"]")
	case *ssa.Extract:
		return then(x.Tuple, "#"+strconv.Itoa(x.Index))
	case *ssa.TypeAssert:
		return then(x.X, "("+x.AssertedType.String()+")")
	case *ssa.UnOp:
		switch x.Op {
		case token.MUL:
			return then(x.X, loadTag(x.X.Type()))
		case token.ARROW:
			return v, "" // each receive gives another value
		}
		return then(x.X, x.Op.String())
	case *ssa.BinOp:
		return then(x.X, x.Op.String()+sub(x.Y))
	case *ssa.Call:
		// lockFor(key).Lock() and lockFor(key).Unlock(): a getter gives the same mutex both times.
		if x.Call.IsInvoke() {
			return v, ""
		}
		switch f := x.Call.Value.(type) {
		case *ssa.Function, *ssa.Builtin:
			var b strings.Builder
			for _, a := range x.Call.Args {
				b.WriteString(sub(a) + ",")
			}
			if len(x.Call.Args) == 0 {
				return f, "()"
			}
			root, _ := lockExpr(x.Call.Args[0], depth+1)
			return root, f.Name() + "(" + b.String() + ")"
		}
	}
	return v, ""
}

// loadTag marks, in an opaque name, a load through an address (or from a map) of type t.
func loadTag(t types.Type) string { return "*<" + t.String() + ">" }

// forgetLoads drops the opaque names that load through type t, which has been stored through: the
// same expression may now be another mutex.
func forgetLoads(s lockset, t types.Type) {
	tag := ""
	for k := range s {
		if !k.opaque() {
			continue
		}
		if tag == "" {
			tag = loadTag(t)
		}
		if strings.Contains(k.steps, tag) {
			delete(s, k)
		}
	}
}

// forgetStored applies forgetLoads for what ins stores.
func forgetStored(s lockset, ins ssa.Instruction) {
	switch x := ins.(type) {
	case *ssa.Store:
		forgetLoads(s, x.Addr.Type())
	case *ssa.MapUpdate:
		forgetLoads(s, x.Map.Type())
	}
}

// forgetStoredBy applies forgetLoads for what fn stores, itself or in the functions of this package
// it calls.
func (st *state) forgetStoredBy(gs *guardState, s lockset, fn *ssa.Function) {
	hasOpaque := false
	for k := range s {
		hasOpaque = hasOpaque || k.opaque()
	}
	if !hasOpaque || fn.Pkg != st.ssa.Pkg {
		return
	}
	ts, ok := gs.stored[fn]
	if !ok {
		seen := map[*ssa.Function]bool{}
		var walk func(f *ssa.Function)
		walk = func(f *ssa.Function) {
			if f == nil || seen[f] || f.Pkg != st.ssa.Pkg {
				return
			}
			seen[f] = true
			ssautil.ForEachInstr(f, func(ins ssa.Instruction) {
				var t types.Type
				switch x := ins.(type) {
				case *ssa.Store:
					t = x.Addr.Type()
				case *ssa.MapUpdate:
					t = x.Map.Type()
				case ssa.CallInstruction:
					for _, c := range lockCallTargets(x.Common()) {
						walk(c.fn)
					}
				}
				if t != nil && !slices.ContainsFunc(ts, func(u types.Type) bool { return types.Identical(t, u) }) {
					ts = append(ts, t)
				}
			})
		}
		walk(fn)
		gs.stored[fn] = ts
	}
	for _, t := range ts {
		forgetLoads(s, t)
	}
}

// placeKind says what a place's fields are counted from.
type placeKind uint8

const (
	placeVar  placeKind = iota // a variable (package or local) or an allocation
	placeElem                  // an element of a slice or array
	placePtr                   // whatever a pointer points to
)

// place is where a mutex is: in fields, outermost first, of what base is.
type place struct {
	kind   placeKind
	base   ssa.Value // the variable, for placeVar
	of     types.Type
	fields []placeField
	known  bool
}

type placeField struct {
	in    types.Type
	index int
}

func derefType(t types.Type) (types.Type, bool) {
	if p, ok := types.Unalias(t).Underlying().(*types.Pointer); ok {
		return p.Elem(), true
	}
	return t, false
}

// placeOf gives the place of the mutex steps on from v.
func placeOf(v ssa.Value, steps string) place {
	root := v
	if p, ok := pathOf(v); ok {
		root, steps = p.root, p.steps+steps
	} else {
	peel:
		for {
			switch x := root.(type) {
			case *ssa.FieldAddr:
				steps = "." + strconv.Itoa(x.Field) + steps
				root = x.X
			case *ssa.ChangeType:
				root = x.X
			default:
				break peel
			}
		}
	}
	return placeAt(root, steps)
}

func placeAt(root ssa.Value, steps string) place {
	pl := place{kind: placePtr, base: root}
	switch root.(type) {
	case *ssa.Global, *ssa.Alloc, *ssa.FreeVar:
		pl.kind = placeVar
	case *ssa.IndexAddr:
		pl.kind = placeElem
	}
	t := root.Type()
	pl.of, _ = derefType(t)
	for steps != "" {
		end := 1 + strings.IndexAny(steps[1:]+"*", ".*")
		step := steps[:end]
		steps = steps[end:]
		elem, isPtr := derefType(t)
		if step == "*" {
			if !isPtr {
				return pl
			}
			t = elem
			pl.kind, pl.base, pl.fields = placePtr, nil, nil
			pl.of, _ = derefType(t)
			continue
		}
		i, err := strconv.Atoi(step[1:])
		str, ok := elem.Underlying().(*types.Struct)
		if err != nil || !ok || i >= str.NumFields() {
			return pl
		}
		if isPtr {
			pl.fields = append(pl.fields, placeField{elem, i})
			t = types.NewPointer(str.Field(i).Type())
		} else {
			// A field of a loaded struct: a pointer, if the path goes on.
			t = str.Field(i).Type()
			pl.kind, pl.base, pl.fields = placePtr, nil, nil
			pl.of, _ = derefType(t)
		}
	}
	pl.known = true
	return pl
}

// sameTypeDecl reports whether a and b are the same type, whatever the type arguments.
func sameTypeDecl(a, b types.Type) bool {
	if types.Identical(a, b) {
		return true
	}
	x, ok1 := types.Unalias(a).(*types.Named)
	y, ok2 := types.Unalias(b).(*types.Named)
	return ok1 && ok2 && x.Origin() == y.Origin()
}

// typeAfter is the type of the first n fields of the place, or of the place they start from.
func (p place) typeAfter(n int) types.Type {
	if n == 0 {
		return p.of
	}
	f := p.fields[n-1]
	return f.in.Underlying().(*types.Struct).Field(f.index).Type()
}

func (p place) stepsTo(n int) string {
	var b strings.Builder
	for _, f := range p.fields[:n] {
		b.WriteString("." + strconv.Itoa(f.index))
	}
	return b.String()
}

// mayAlias reports whether the mutex at place r, unlocked by a name that is not held, can be the
// held mutex k.
func (st *state) mayAlias(gs *guardState, r place, held guardPath) bool {
	k := placeAt(held.root, held.steps)
	if !r.known || !k.known {
		return true
	}
	g, _ := k.base.(*ssa.Global)
	if g != nil && st.addressUses(gs).loose[g] && r.kind != placeVar {
		return true // unsafe, or a pointer conversion: position and type say nothing
	}
	n, m := len(r.fields), len(k.fields)
	for n > 0 && m > 0 {
		a, b := r.fields[n-1], k.fields[m-1]
		if a.index != b.index || !sameTypeDecl(a.in, b.in) {
			return false
		}
		n, m = n-1, m-1
	}
	if !sameTypeDecl(r.typeAfter(n), k.typeAfter(m)) {
		return false
	}
	if r.kind != placePtr || n > 0 {
		// r is at the start of a variable, of an element, or inside what a pointer points to: k is
		// the same place only if it is reached by a pointer, or is that variable.
		return m == 0 && (k.kind == placePtr || k.kind == placeVar && n == 0 && k.base == r.base)
	}
	if g == nil {
		return true
	}
	return st.addressUses(gs).used(g, k.stepsTo(m))
}

// mayReach reports whether a function given a value of type t, and known to unlock something that
// value reaches, can unlock the held package mutex k by it.
func (st *state) mayReach(gs *guardState, arg ssa.Value, held guardPath) bool {
	k := placeAt(held.root, held.steps)
	for {
		if mi, ok := arg.(*ssa.MakeInterface); ok {
			arg = mi.X
			continue
		}
		break
	}
	if !k.known || types.IsInterface(arg.Type()) {
		return true
	}
	pointed := func(want types.Type) bool {
		seen := map[types.Type]bool{}
		var walk func(t types.Type) bool
		walk = func(t types.Type) bool {
			if seen[t] {
				return false
			}
			seen[t] = true
			switch u := t.Underlying().(type) {
			case *types.Pointer:
				return sameTypeDecl(u.Elem(), want) || walk(u.Elem())
			case *types.Slice:
				return walk(u.Elem())
			case *types.Array:
				return walk(u.Elem())
			case *types.Chan:
				return walk(u.Elem())
			case *types.Map:
				return walk(u.Key()) || walk(u.Elem())
			case *types.Struct:
				for f := range u.Fields() {
					if walk(f.Type()) {
						return true
					}
				}
			}
			return false
		}
		t := arg.Type()
		if placeOf(arg, "").kind != placePtr {
			t, _ = derefType(t) // the address of another variable
		}
		return walk(t)
	}
	g, _ := k.base.(*ssa.Global)
	for n := range len(k.fields) + 1 {
		if (g == nil || st.addressUses(gs).used(g, k.stepsTo(n))) && pointed(k.typeAfter(n)) {
			return true
		}
	}
	return false
}

// addressUses is which package variables, or fields of them, have their address used as a value.
type addressUses struct {
	at    map[*ssa.Global]map[string]bool
	loose map[*ssa.Global]bool // converted to unsafe.Pointer or another pointer type
	pkg   *ssa.Package
}

// used reports whether a pointer to the field steps of g may exist: its own address, or that of
// something it is in, is used as a value, or code not seen here may take it.
func (u *addressUses) used(g *ssa.Global, steps string) bool {
	if g.Pkg != u.pkg || token.IsExported(g.Name()) {
		return true
	}
	for p := range u.at[g] {
		if hasStepPrefix(steps, p) {
			return true
		}
	}
	return false
}

// addressUses reads every function of the package, and the initialisers of its variables, once.
func (st *state) addressUses(gs *guardState) *addressUses {
	if gs.addresses != nil {
		return gs.addresses
	}
	u := &addressUses{at: map[*ssa.Global]map[string]bool{}, loose: map[*ssa.Global]bool{}, pkg: st.ssa.Pkg}
	gs.addresses = u
	note := func(v ssa.Value, loose bool) {
		steps := ""
		for {
			switch x := v.(type) {
			case *ssa.FieldAddr:
				steps = "." + strconv.Itoa(x.Field) + steps
				v = x.X
				continue
			case *ssa.Global:
				if u.at[x] == nil {
					u.at[x] = map[string]bool{}
				}
				u.at[x][steps] = true
				if loose {
					u.loose[x] = true
				}
			}
			return
		}
	}
	scan := func(ins ssa.Instruction) {
		switch x := ins.(type) {
		case *ssa.DebugRef, *ssa.FieldAddr, *ssa.IndexAddr, *ssa.UnOp, *ssa.BinOp:
			return // reads through the address, goes on from it or compares it
		case *ssa.Store:
			note(x.Val, false)
			return
		case *ssa.Convert:
			note(x.X, true)
			return
		case *ssa.ChangeType:
			note(x.X, true)
			return
		case ssa.CallInstruction:
			cc := x.Common()
			_, builtin := cc.Value.(*ssa.Builtin)
			k, _ := lockOp(cc)
			for i, a := range cc.Args {
				if i > 0 || k == 0 {
					note(a, builtin)
				}
			}
			return
		}
		for _, op := range ins.Operands(nil) {
			if *op != nil {
				note(*op, false)
			}
		}
	}
	for _, fn := range gs.fns {
		ssautil.ForEachInstr(fn, scan)
	}
	if init := st.ssa.Pkg.Func("init"); init != nil {
		ssautil.ForEachInstr(init, scan)
	}
	return u
}

// unlockOther drops from s the held mutexes that an unlock of the one steps on from v may be of,
// when that one is not held. here is the function of s; v may be a value of a function it calls.
// With reach set, what is unlocked is not v itself but something v reaches.
func (st *state) unlockOther(gs *guardState, here *ssa.Function, s lockset, v ssa.Value, steps string, reach bool) {
	if len(s) == 0 {
		return
	}
	st.unlockPackageMutexes(gs, s, st.unlockedMayBe(gs, unlocked{v: v, steps: steps, reach: reach}))
	if reach || functionOf(v) != here {
		return
	}
	at := placeOf(v, steps)
	// A mutex that is not a package variable. A pointer with a path is a value that differs from
	// the held one's as far as this function shows (next.mu.Lock(); cur.mu.Unlock(), hand over
	// hand, has both in one region), unless it is itself a choice between pointers.
	from := v
	if _, ok := pathOf(v); ok {
		if _, phi := v.(*ssa.Phi); !phi || steps != "" {
			return
		}
	}
	for {
		fa, ok := from.(*ssa.FieldAddr)
		if !ok {
			break
		}
		from = fa.X
	}
	pointees := lockset{}
	for k, m := range s {
		if _, global := k.root.(*ssa.Global); !global && !k.opaque() && st.mayAlias(gs, at, k) {
			pointees[k] = m
		}
	}
	before := pointees.clone()
	seen := map[ssa.Value]bool{}
	var walk func(cur ssa.Value)
	walk = func(cur ssa.Value) {
		if len(pointees) == 0 {
			return
		}
		for _, u := range argValues(cur) {
			if seen[u] {
				continue
			}
			seen[u] = true
			st.killForRegion(here, pointees, u)
			switch x := u.(type) {
			case *ssa.IndexAddr:
				walk(x.X)
			case *ssa.Index:
				walk(x.X)
			case *ssa.Lookup:
				walk(x.X)
			case *ssa.Extract:
				walk(x.Tuple)
			case *ssa.TypeAssert:
				walk(x.X)
			case *ssa.UnOp:
				// What a container holds; not the struct the container is a field of.
				if _, field := x.X.(*ssa.FieldAddr); x.Op == token.MUL && !field {
					walk(x.X)
				}
			}
		}
	}
	walk(from)
	for k := range before {
		if _, still := pointees[k]; !still {
			delete(s, k)
		}
	}
}

// lockedAlike reports whether an unlock of v at ins, not known to be held there, follows a lock of the
// same name that ran on the same conditions: if c { v.Lock() } ... if c { v.Unlock() }.
func lockedAlike(ins ssa.Instruction, v ssa.Value) bool {
	type edge struct {
		cond ssa.Value
		then bool
	}
	// The branches taken on every way to a block, by the block that ends in each.
	branches := func(b *ssa.BasicBlock) map[*ssa.BasicBlock]edge {
		out := map[*ssa.BasicBlock]edge{}
		for ; b != nil; b = b.Idom() {
			if len(b.Preds) != 1 {
				continue
			}
			p := b.Preds[0]
			if iff, ok := p.Instrs[len(p.Instrs)-1].(*ssa.If); ok && p.Succs[0] != p.Succs[1] {
				out[p] = edge{iff.Cond, p.Succs[0] == b}
			}
		}
		return out
	}
	here := ins.Block()
	names := lockNames(v, "")
	var at map[*ssa.BasicBlock]edge
	for _, b := range ins.Parent().Blocks {
		for _, other := range b.Instrs {
			c, ok := other.(*ssa.Call)
			if !ok {
				continue
			}
			k, recv := lockOp(c.Common())
			if k != opLock && k != opRLock || !slices.ContainsFunc(lockNames(recv, ""), func(p guardPath) bool { return slices.Contains(names, p) }) {
				continue
			}
			if at == nil {
				at = branches(here)
			}
			alike := len(at) > 0 && ssautil.ReachableAfter(other)(ins)
			differs := false
			for from, e := range branches(b) {
				if _, same := at[from]; same && at[from] == e {
					continue
				}
				differs = true
				found := false
				for _, f := range at {
					found = found || f == e
				}
				alike = alike && found && from.Dominates(here)
			}
			if alike && differs {
				return true
			}
		}
	}
	return false
}

// unlocked is a mutex that is unlocked: steps on from v, or with reach set something v reaches. With
// call set it is whatever a call that could not be resolved unlocks, and with none of these any.
type unlocked struct {
	v     ssa.Value
	steps string
	reach bool // unlocked by a function of another package that is handed v
	call  dynCall
}

func (u unlocked) any() bool { return u.v == nil && u.call == dynCall{} }

// stray is an unlock a function makes of a mutex it does not hold itself, so of one its caller may
// hold. With param or free not negative, the value it is steps on from is what the caller passes or
// the closure captured, and v is nil.
type stray struct {
	param, free int
	unlocked
}

// on gives the unlock as one by target t, and whether t's call shows what it is of.
func (r stray) on(t lockTarget) (unlocked, bool) {
	u := r.unlocked
	switch {
	case r.param >= 0:
		if r.param >= len(t.args) {
			return u, false
		}
		u.v = t.args[r.param]
	case r.free >= 0:
		if t.mc == nil || r.free >= len(t.mc.Bindings) {
			return u, false
		}
		u.v = t.mc.Bindings[r.free]
	}
	return u, true
}

// dynCall is a call whose target is not known, by what any target of it has: a signature, by its
// number, or a method name. The zero dynCall is none.
type dynCall struct {
	sig    int
	method string
}

// valueFunc is a function that is used as a value, or a method of a type put in an interface, and so
// may be what a dynCall runs.
type valueFunc struct {
	lockTarget
	mutex types.Type // for a mutex's own method on a receiver that is not known: the mutex type
}

// valueFuncs is the functions of the package that calls not resolved may run.
type valueFuncs struct {
	sigs  typeutil.Map // signature to its number
	funcs map[dynCall][]valueFunc
	hot   map[dynCall]bool // the calls that may unlock something
}

func (f *valueFuncs) call(cc *ssa.CallCommon) dynCall {
	if cc.IsInvoke() {
		return dynCall{method: cc.Method.Name()}
	}
	return f.signature(cc.Value.Type())
}

func (f *valueFuncs) signature(t types.Type) dynCall {
	n, ok := f.sigs.At(t.Underlying()).(int)
	if !ok {
		n = f.sigs.Len() + 1
		f.sigs.Set(t.Underlying(), n)
	}
	return dynCall{sig: n}
}

// unlockType returns the mutex type a function is the Unlock or RUnlock of, or nil.
func unlockType(fn *ssa.Function) types.Type {
	obj, ok := fn.Object().(*types.Func)
	if !ok || lockOps[obj.FullName()].kind != opUnlock {
		return nil
	}
	t, _ := derefType(obj.Signature().Recv().Type())
	return t
}

// collectValueFuncs reads every function of the package, and the initialisers, for valueFuncs.
func (st *state) collectValueFuncs(gs *guardState) *valueFuncs {
	out := &valueFuncs{funcs: map[dynCall][]valueFunc{}, hot: map[dynCall]bool{}}
	add := func(d dynCall, f valueFunc) { out.funcs[d] = append(out.funcs[d], f) }
	noted := map[ssa.Value]bool{}
	value := func(v ssa.Value) {
		f := callTarget{}
		switch x := v.(type) {
		case *ssa.Function:
			f.fn = x
		case *ssa.MakeClosure:
			f.fn, f.mc = x.Fn.(*ssa.Function), x
		default:
			return
		}
		if noted[v] {
			return
		}
		noted[v] = true
		d := out.signature(v.Type())
		if method, recv := methodValue(f); method != nil {
			add(d, valueFunc{lockTarget: lockTarget{fn: canonicalBodyFn(method), args: []ssa.Value{recv}}})
			return
		}
		if method := methodBehind(f.fn); method != nil {
			f.fn = method
		}
		add(d, valueFunc{lockTarget{fn: canonicalBodyFn(f.fn), mc: f.mc}, unlockType(f.fn)})
	}
	boxed := typeutil.Map{}
	box := func(t types.Type) {
		if boxed.At(t) != nil {
			return
		}
		boxed.Set(t, true)
		ms := st.ssa.Pkg.Prog.MethodSets.MethodSet(t)
		for i := range ms.Len() {
			obj, ok := ms.At(i).Obj().(*types.Func)
			if !ok || types.IsInterface(obj.Signature().Recv().Type()) {
				continue
			}
			if fn := st.ssa.Pkg.Prog.FuncValue(obj.Origin()); fn != nil {
				add(dynCall{method: obj.Name()}, valueFunc{lockTarget{fn: fn}, unlockType(fn)})
			}
		}
	}
	scan := func(ins ssa.Instruction) {
		switch x := ins.(type) {
		case *ssa.DebugRef:
			return
		case *ssa.MakeClosure:
			return // its uses are read below
		case *ssa.MakeInterface:
			box(x.X.Type())
		}
		if c, ok := ins.(ssa.CallInstruction); ok {
			for _, a := range c.Common().Args {
				value(a)
			}
			return
		}
		for _, op := range ins.Operands(nil) {
			if *op != nil {
				value(*op)
			}
		}
	}
	for _, fn := range gs.fns {
		ssautil.ForEachInstr(fn, scan)
	}
	if init := st.ssa.Pkg.Func("init"); init != nil {
		ssautil.ForEachInstr(init, scan)
	}
	return out
}

// heat marks the calls that may run a function known by now to unlock something, and returns those
// not marked before.
func (gs *guardState) heat() []dynCall {
	var fresh []dynCall
	for d, funcs := range gs.values.funcs {
		if gs.values.hot[d] {
			continue
		}
		for _, f := range funcs {
			if unlockType(f.fn) != nil || len(gs.strays[f.fn]) > 0 {
				gs.values.hot[d] = true
				fresh = append(fresh, d)
				break
			}
		}
	}
	slices.SortFunc(fresh, func(a, b dynCall) int {
		return cmp.Or(cmp.Compare(a.sig, b.sig), strings.Compare(a.method, b.method))
	})
	return fresh
}

// unlockByCall drops from s the held package mutexes that a call d may unlock.
func (st *state) unlockByCall(gs *guardState, here *ssa.Function, s lockset, d dynCall, seen map[dynCall]bool) {
	if seen[d] {
		return
	}
	seen[d] = true
	for _, f := range gs.values.funcs[d] {
		if f.mutex != nil {
			st.unlockPackageMutexes(gs, s, func(k guardPath) bool {
				return st.mayAlias(gs, place{kind: placePtr, of: f.mutex, known: true}, k)
			})
			continue
		}
		if unlockType(f.fn) != nil {
			st.unlockOther(gs, here, s, f.args[0], "", false)
			continue
		}
		for _, r := range gs.strays[f.fn] {
			u, ok := r.on(f.lockTarget)
			switch {
			case !ok && r.param >= 0 && r.param < len(f.fn.Params):
				u.v = f.fn.Params[r.param]
			case !ok && r.free >= 0 && r.free < len(f.fn.FreeVars):
				u.v = f.fn.FreeVars[r.free]
			}
			switch {
			case u.call != dynCall{}:
				st.unlockByCall(gs, here, s, u.call, seen)
			case u.any():
				killGlobals(s)
			default:
				st.unlockPackageMutexes(gs, s, st.unlockedMayBe(gs, u))
			}
		}
	}
}

// unlockedMayBe returns the test whether u, which is not held by its own name, may be the held k.
func (st *state) unlockedMayBe(gs *guardState, u unlocked) func(k guardPath) bool {
	if u.reach {
		return func(k guardPath) bool { return st.mayReach(gs, u.v, k) }
	}
	at := placeOf(u.v, u.steps)
	return func(k guardPath) bool { return st.mayAlias(gs, at, k) }
}

// unlockPackageMutexes drops from s the held package mutexes that is answers yes for.
func (st *state) unlockPackageMutexes(gs *guardState, s lockset, is func(k guardPath) bool) {
	for k := range s {
		if _, ok := k.root.(*ssa.Global); ok && !k.opaque() && is(k) {
			delete(s, k)
		}
	}
}

// lockTargetsRun is lockCallTargets with the functions the call is handed that it runs, now or on
// another goroutine.
func (st *state) lockTargetsRun(here *ssa.Function, ins ssa.Instruction, cc *ssa.CallCommon) []lockTarget {
	targets := lockCallTargets(cc)
	if cc.IsInvoke() {
		return targets
	}
	handed := func(v ssa.Value) {
		f := callTarget{}
		switch x := spawners.UnwrapBoxed(v).(type) {
		case *ssa.Function:
			f.fn = x
		case *ssa.MakeClosure:
			f.fn, f.mc = x.Fn.(*ssa.Function), x
		default:
			return
		}
		t := lockTarget{fn: canonicalBodyFn(f.fn), mc: f.mc}
		if method, recv := methodValue(f); method != nil {
			t = lockTarget{fn: canonicalBodyFn(method), args: []ssa.Value{recv}}
		}
		targets = append(targets, t)
	}
	if _, isCall := ins.(*ssa.Call); !isCall {
		return targets
	}
	spawned := -1
	if sp, ok := st.spawnOf(here, ins); ok {
		spawned = sp.arg
	}
	for i, a := range cc.Args {
		if _, ok := a.Type().Underlying().(*types.Signature); !ok && i != spawned {
			continue
		}
		run := i == spawned
		if callee := cc.StaticCallee(); callee != nil && !run {
			sum := st.summary(callee)
			run = !sum.pessimistic && (sum.syncCalls(i) || sum.spawns(i))
		}
		if run {
			handed(a)
		}
	}
	return targets
}

// strayUnlocks calls visit for each unlock a call may make of a mutex that what it runs does not
// hold itself.
func (st *state) strayUnlocks(gs *guardState, here *ssa.Function, ins ssa.Instruction, cc *ssa.CallCommon, visit func(u unlocked)) {
	if _, builtin := cc.Value.(*ssa.Builtin); builtin {
		return
	}
	if _, all := lockCallTargetsAll(cc); !all {
		if d := gs.values.call(cc); gs.values.hot[d] {
			u := unlocked{call: d}
			if cc.IsInvoke() {
				u.v = cc.Value
			}
			visit(u)
		}
	}
	for _, t := range st.lockTargetsRun(here, ins, cc) {
		if k, recv := lockTargetOp(t); k != 0 {
			if k == opUnlock {
				visit(unlocked{v: recv})
			}
			continue
		}
		if t.fn.Pkg != st.ssa.Pkg {
			// sync's own functions give back what they release (Cond.Wait).
			if t.fn.Pkg != nil && t.fn.Pkg.Pkg.Path() == "sync" {
				continue
			}
			sum := st.summary(t.fn)
			for i, a := range t.args {
				if !sum.pessimistic && sum.releases(i) || isLocker(argType(t.fn, i)) {
					visit(unlocked{v: a, reach: true})
				}
			}
			continue
		}
		for _, r := range gs.strays[t.fn] {
			if u, ok := r.on(t); ok {
				visit(u)
			}
		}
	}
}

// argType is the type fn takes its argument i as, receiver first.
func argType(fn *ssa.Function, i int) types.Type {
	sig := fn.Signature
	if sig.Recv() != nil {
		if i == 0 {
			return sig.Recv().Type()
		}
		i--
	}
	if i >= sig.Params().Len() {
		return types.Typ[types.Invalid]
	}
	return sig.Params().At(i).Type()
}

// isLocker reports whether t is an interface with an Unlock method.
func isLocker(t types.Type) bool {
	i, ok := t.Underlying().(*types.Interface)
	if !ok {
		return false
	}
	for m := range i.Methods() {
		if m.Name() == "Unlock" {
			return true
		}
	}
	return false
}

// releaseStrays drops from s what the call's stray unlocks may be of.
func (st *state) releaseStrays(gs *guardState, here *ssa.Function, s lockset, ins ssa.Instruction, cc *ssa.CallCommon) {
	if len(s) == 0 {
		return
	}
	held := s.clone()
	st.strayUnlocks(gs, here, ins, cc, func(u unlocked) {
		switch {
		case u.call != dynCall{}:
			st.unlockByCall(gs, here, s, u.call, map[dynCall]bool{})
		case u.any():
			clear(s)
		case !u.reach && held.holds(u.v, u.steps):
			s.drop(u.v, u.steps)
		default:
			st.unlockOther(gs, here, s, u.v, u.steps, u.reach)
		}
	})
	for _, t := range lockCallTargets(cc) {
		st.forgetStoredBy(gs, s, t.fn)
	}
}

// straySummaries computes the stray unlocks of each function: its own, and those of the functions it
// calls that it does not hold the mutex for either. What a function holds here is what it locked
// itself; that a mutex may have been unlocked under another name is left out, which is what the
// strays are computed for. The rounds end because strays are only added, and at most maxStrays: a
// function with more is taken to unlock anything.
func (st *state) straySummaries(gs *guardState) {
	const (
		maxStrays     = 64
		maxStraySteps = 8
	)
	gs.strays = map[*ssa.Function][]stray{}
	gs.values = st.collectValueFuncs(gs)
	unknown := map[dynCall][]*ssa.Function{} // the functions that make each call that is not resolved
	calls := map[*ssa.Function][]ssa.CallInstruction{}
	callers := map[*ssa.Function][]*ssa.Function{}
	var queue []*ssa.Function
	queued := map[*ssa.Function]bool{}
	push := func(fn *ssa.Function) {
		if !queued[fn] {
			queued[fn] = true
			queue = append(queue, fn)
		}
	}
	for _, fn := range gs.fns {
		if len(fn.Blocks) == 0 || st.holdsOf(fn) != nil {
			continue // a //gosree:holds function must not release (SAFE007 checks it)
		}
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			c, ok := ins.(ssa.CallInstruction)
			if !ok {
				return
			}
			if _, builtin := c.Common().Value.(*ssa.Builtin); builtin {
				return
			}
			targets := st.lockTargetsRun(fn, ins, c.Common())
			if _, all := lockCallTargetsAll(c.Common()); !all {
				d := gs.values.call(c.Common())
				unknown[d] = append(unknown[d], fn)
			} else if len(targets) == 0 {
				return
			}
			calls[fn] = append(calls[fn], c)
			for _, t := range targets {
				callers[t.fn] = append(callers[t.fn], fn)
			}
		})
		if len(calls[fn]) > 0 {
			push(fn)
		}
	}
	befores := map[*ssa.Function]map[ssa.Instruction]lockset{}
	// held reports whether fn holds the mutex steps on from v at ins, or for a deferred call at
	// every return.
	held := func(fn *ssa.Function, ins ssa.Instruction, v ssa.Value, steps string) bool {
		before, ok := befores[fn]
		if !ok {
			before = st.flowBy(fn, st.holdsEntry(fn), func(s lockset, ins ssa.Instruction) { st.ownLockStep(gs, s, ins) })
			befores[fn] = before
		}
		at, reached := before[ins]
		if !reached || at.holds(v, steps) {
			return true
		}
		if _, deferred := ins.(*ssa.Defer); !deferred {
			return false
		}
		returns := false
		for _, b := range fn.Blocks {
			ret, ok := b.Instrs[len(b.Instrs)-1].(*ssa.Return)
			if !ok {
				continue
			}
			if at, reached := before[ret]; reached {
				returns = true
				if !at.holds(v, steps) {
					return false
				}
			}
		}
		return returns
	}
	for {
		if len(queue) == 0 {
			for _, d := range gs.heat() {
				for _, fn := range unknown[d] {
					push(fn)
				}
			}
			if len(queue) == 0 {
				return
			}
		}
		fn := queue[0]
		queue = queue[1:]
		delete(queued, fn)
		if slices.ContainsFunc(gs.strays[fn], func(r stray) bool { return r.param < 0 && r.free < 0 && r.any() }) {
			continue
		}
		changed := false
		for _, c := range calls[fn] {
			st.strayUnlocks(gs, fn, c, c.Common(), func(u unlocked) {
				if u.v != nil && !u.reach && (held(fn, c, u.v, u.steps) || u.steps == "" && lockedAlike(c, u.v)) {
					return
				}
				r := strayFrom(fn, u)
				if stepCount(r.steps) > maxStraySteps {
					// A walker that calls itself a field further on: anything from there.
					r.steps, r.reach = "", true
				}
				if slices.Contains(gs.strays[fn], r) {
					return
				}
				if len(gs.strays[fn]) >= maxStrays {
					r = stray{param: -1, free: -1} // anything
				}
				gs.strays[fn] = append(gs.strays[fn], r)
				changed = true
			})
		}
		if changed {
			for _, caller := range callers[fn] {
				if len(calls[caller]) > 0 {
					push(caller)
				}
			}
		}
	}
}

// strayFrom writes an unlock in fn as one its callers can follow.
func strayFrom(fn *ssa.Function, u unlocked) stray {
	r := stray{param: -1, free: -1, unlocked: u}
	if u.v == nil || u.call != (dynCall{}) {
		r.v = nil
		return r
	}
	p, ok := pathOf(u.v)
	if !ok {
		return r
	}
	steps := p.steps + u.steps
	switch root := p.root.(type) {
	case *ssa.Parameter:
		if i := slices.Index(fn.Params, root); i >= 0 {
			r.param, r.v, r.steps = i, nil, steps
		}
	case *ssa.FreeVar:
		if i := slices.Index(fn.FreeVars, root); i >= 0 {
			r.free, r.v, r.steps = i, nil, steps
		}
	case *ssa.Alloc:
		if i := singleStoredParam(fn, root); i >= 0 && strings.HasPrefix(steps, "*") {
			r.param, r.v, r.steps = i, nil, steps[1:]
		}
	case *ssa.Global:
		r.v, r.steps = root, steps
	}
	return r
}

// ownLockStep applies one instruction to the mutexes a function has locked itself.
func (st *state) ownLockStep(gs *guardState, s lockset, ins ssa.Instruction) {
	forgetStored(s, ins)
	c, ok := ins.(*ssa.Call)
	if !ok {
		return
	}
	cc := c.Common()
	if k, recv := lockOp(cc); k != 0 {
		switch k {
		case opLock, opRLock:
			s.take(recv, "", lockWrite)
		case opUnlock:
			s.drop(recv, "")
		}
		return
	}
	if cc.IsInvoke() {
		// l.Lock() on a sync.Locker, for the l.Unlock() that goes with it.
		switch cc.Method.Name() {
		case "Lock", "RLock":
			s.take(cc.Value, "", lockWrite)
		case "Unlock", "RUnlock":
			s.drop(cc.Value, "")
		}
		return
	}
	targets, all := lockCallTargetsAll(cc)
	for _, t := range targets {
		for _, r := range gs.releases[t.fn] {
			on := stray{param: r.param, free: r.free}
			if r.global != nil {
				on.v = r.global
			}
			if u, ok := on.on(t); ok {
				s.drop(u.v, r.steps)
			}
		}
		st.forgetStoredBy(gs, s, t.fn)
	}
	if !all || len(targets) != 1 {
		return
	}
	t := targets[0]
	acquires := gs.acquires[t.fn]
	if t.fn.Pkg != st.ssa.Pkg {
		acquires = st.summary(t.fn).acquires
	}
	for _, a := range acquires {
		if u, ok := (stray{param: a.Param, free: a.Free}).on(t); ok {
			s.take(u.v, a.Steps, a.Mode)
		}
	}
}
