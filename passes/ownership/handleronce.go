package ownership

import (
	"go/token"
	"go/types"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// Two kinds of writes to shared memory in a handler are left out of SAFE008 without a directive. Each rule
// accepts a short list of shapes that is easy to prove, and leaves the report in every other case.
//
//   - onceWrite: what the function given to (*sync.Once).Do writes. It runs once, and every Do of that Once
//     returns after it, so there is no race on a field or variable that only it writes and that everything
//     else only reads (see onlyRead), after a Do of the same Once. The Once is held by value, in a field, a
//     package variable or a local variable, and nothing but Do is called on it: a *sync.Once can be replaced,
//     and then its function runs again.
//   - lockedWrite: what a function literal writes to a field under a mutex of the same struct, when every use
//     of the field in the package holds that mutex and is direct (see direct). A map, slice or pointer that
//     is loaded from the field and goes anywhere else, if only to a call, may be used after the unlock.
//
// Both ask about every use of the field in the package, so the field must not be exported. A write to memory
// that the field only points to counts when each value stored in the field is new memory that nothing else
// holds (storesNew).

// onceRel says which Once a write goes with: the one at suffix of the struct that is written, or, when
// fixed has a root, one package variable or local variable.
type onceRel struct {
	suffix string
	fixed  guardPath
}

func (r onceRel) matches(once, base guardPath) bool {
	if r.fixed.root != nil {
		return once == r.fixed
	}
	return once.root == base.root && once.steps == base.steps+r.suffix
}

type fnUseKind uint8

const (
	useOther fnUseKind = iota // anything may call it from there on
	useDo                     // given to (*sync.Once).Do
	useCall                   // called or deferred there
	useGo                     // started there
	useMake                   // a literal made there, and called from somewhere
)

// fnUse is one use of a function in the package.
type fnUse struct {
	kind fnUseKind
	ins  ssa.Instruction
	mc   *ssa.MakeClosure // what it captures; may be nil
	args []ssa.Value      // of useCall and useGo
	once ssa.Value        // of useDo
}

type fieldGuard struct {
	f     *types.Var
	steps string // from the struct that has the field to the mutex
}

type onceField struct {
	f   *types.Var
	rel onceRel
}

type onceCell struct {
	cell *ssa.Alloc
	rel  onceRel
}

// onceIndex is what the package does with its fields and functions. It is built for the first write that
// asks.
type onceIndex struct {
	uses    map[*ssa.Function][]fnUse
	invoked map[string]bool // the methods called through an interface
	fields  map[*types.Var][]ssa.Instruction
	structs []structUse
	// unlocked is set when a mutex is overwritten, which leaves it unlocked for whoever comes next.
	unlocked bool
	fixed    []guardPath          // the package and local variables whose Do is called
	other    map[*ssa.Global]bool // the package variables of type sync.Once that something but a Do uses

	onceFields map[onceField]bool
	onceCells  map[onceCell]bool
	guards     map[fieldGuard]bool
	fresh      map[*types.Var]bool
	whole      map[types.Type]bool
	unseen     map[*ssa.Function]bool
	paths      map[ssa.Value]outerAt
	calls      map[*ssa.Function][]*ssa.Call
}

type outerAt struct {
	path guardPath
	ok   bool
}

// outer is outerPath, which one question about a Once asks of the same calls again and again.
func (x *onceIndex) outer(v ssa.Value) (guardPath, bool) {
	at, done := x.paths[v]
	if !done {
		at.path, at.ok = outerPath(v)
		x.paths[v] = at
	}
	return at.path, at.ok
}

func (x *onceIndex) callsIn(fn *ssa.Function) []*ssa.Call {
	calls, done := x.calls[fn]
	if !done {
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			if c, ok := ins.(*ssa.Call); ok {
				calls = append(calls, c)
			}
		})
		x.calls[fn] = calls
	}
	return calls
}

// structUse is an instruction that reads or writes a whole value of type t at addr, or in the slice addr, or
// gives it, or something that leads to it, to reflection.
type structUse struct {
	ins     ssa.Instruction
	addr    ssa.Value
	t       types.Type
	reflect bool
}

func (st *state) onceIndex() *onceIndex {
	if st.onces != nil {
		return st.onces
	}
	x := &onceIndex{
		other:      map[*ssa.Global]bool{},
		uses:       map[*ssa.Function][]fnUse{},
		invoked:    map[string]bool{},
		fields:     map[*types.Var][]ssa.Instruction{},
		onceFields: map[onceField]bool{},
		onceCells:  map[onceCell]bool{},
		paths:      map[ssa.Value]outerAt{},
		calls:      map[*ssa.Function][]*ssa.Call{},
		guards:     map[fieldGuard]bool{},
		fresh:      map[*types.Var]bool{},
		whole:      map[types.Type]bool{},
		unseen:     map[*ssa.Function]bool{},
	}
	st.onces = x
	queue := slices.Clone(st.fns)
	if pkgInit := st.ssa.Pkg.Func("init"); pkgInit != nil {
		queue = append(queue, pkgInit)
	}
	seen := map[*ssa.Function]bool{}
	for _, fn := range queue {
		seen[fn] = true
	}
	for len(queue) > 0 {
		fn := queue[0]
		queue = queue[1:]
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			x.add(st, ins)
			for _, op := range ins.Operands(nil) {
				// The wrappers of method values call the method.
				if f, ok := (*op).(*ssa.Function); ok && f.Synthetic != "" && f.Pkg == nil && !seen[f] {
					seen[f] = true
					queue = append(queue, f)
				}
			}
		})
	}
	return x
}

func (x *onceIndex) add(st *state, ins ssa.Instruction) {
	switch i := ins.(type) {
	case *ssa.DebugRef:
		return
	case *ssa.FieldAddr:
		if s, ok := derefStruct(i.X.Type()); ok {
			f := s.Field(i.Field).Origin()
			x.fields[f] = append(x.fields[f], i)
		}
	case *ssa.UnOp:
		if i.Op == token.MUL && composite(i.Type()) {
			x.structs = append(x.structs, structUse{ins: i, addr: i.X, t: i.Type()})
		}
	case *ssa.Store:
		if isSyncType(i.Val.Type(), "Mutex", "RWMutex") && !unpublished(i, i.Addr) {
			x.unlocked = true
		}
		if composite(i.Val.Type()) {
			x.structs = append(x.structs, structUse{ins: i, addr: i.Addr, t: i.Val.Type()})
		}
	case *ssa.ChangeType, *ssa.Convert:
		// Another type names the same fields differently.
		from := *ins.Operands(nil)[0]
		if p, ok := from.Type().Underlying().(*types.Pointer); ok && composite(p.Elem()) {
			x.structs = append(x.structs, structUse{ins: ins, addr: from, t: p.Elem()})
		}
	case *ssa.MakeInterface:
		if i.Type().Underlying().(*types.Interface).NumMethods() == 0 {
			x.structs = append(x.structs, structUse{i, i.X, i.X.Type(), true})
		}
	case *ssa.ChangeInterface:
		if i.Type().Underlying().(*types.Interface).NumMethods() == 0 {
			x.structs = append(x.structs, structUse{i, i.X, i.X.Type(), true})
		}
	case ssa.CallInstruction:
		cc := i.Common()
		if callee := cc.StaticCallee(); callee == nil || callee.Pkg != st.ssa.Pkg || callee.Origin() != nil {
			// append, copy, clear and slices.Clone copy or overwrite the elements of what they are given, and
			// so may any function that is not looked at here.
			for _, a := range cc.Args {
				if t := copiedElem(a.Type()); t != nil && composite(t) && !lenOrCap(cc) {
					x.structs = append(x.structs, structUse{ins: ins, addr: a, t: t})
				}
			}
		}
		if cc.IsInvoke() {
			x.invoked[cc.Method.Name()] = true
		} else if once, _, ok := onceDo(i); ok {
			if p, ok := onceVariable(once); ok && !slices.Contains(x.fixed, p) {
				x.fixed = append(x.fixed, p)
			}
		} else if callee := cc.StaticCallee(); callee != nil {
			sum := st.summary(callee)
			for i, a := range cc.Args {
				if sum.reflectsStruct(i) {
					x.structs = append(x.structs, structUse{ins, a, a.Type(), true})
				}
			}
		}
	}
	if mc, ok := ins.(*ssa.MakeClosure); ok {
		fn := mc.Fn.(*ssa.Function)
		for _, ref := range *mc.Referrers() {
			if _, dbg := ref.(*ssa.DebugRef); !dbg {
				x.uses[fn] = append(x.uses[fn], useAt(ref, mc, mc))
			}
		}
		return
	}
	for _, op := range ins.Operands(nil) {
		switch v := (*op).(type) {
		case *ssa.Function:
			x.uses[v] = append(x.uses[v], useAt(ins, v, nil))
		case *ssa.Global:
			if !onlyDo(ins, v) {
				x.other[v] = true
			}
		}
	}
}

// copiedElem returns the type of what a call that is given a t may copy as a whole: the elements of a slice or an
// array that t is or points to, or those of the slices in it (slices.Concat). It returns nil for other types.
func copiedElem(t types.Type) types.Type {
	if p, ok := t.Underlying().(*types.Pointer); ok {
		t = p.Elem()
		if a, ok := t.Underlying().(*types.Array); ok {
			return a.Elem()
		}
	}
	var elem types.Type
	for seen := map[types.Type]bool{}; !seen[t]; { // type list []list
		seen[t] = true
		s, ok := t.Underlying().(*types.Slice)
		if !ok {
			break
		}
		elem = s.Elem()
		t = elem
	}
	return elem
}

func lenOrCap(cc *ssa.CallCommon) bool {
	b, ok := cc.Value.(*ssa.Builtin)
	return ok && (b.Name() == "len" || b.Name() == "cap")
}

// useAt says what ins does with the function v, which mc made when it is not nil.
func useAt(ins ssa.Instruction, v ssa.Value, mc *ssa.MakeClosure) fnUse {
	other := fnUse{kind: useOther, ins: ins}
	if mc != nil {
		other = fnUse{kind: useMake, ins: mc, mc: mc}
	}
	c, ok := ins.(ssa.CallInstruction)
	if !ok {
		return other
	}
	cc := c.Common()
	if once, f, ok := onceDo(c); ok && f == v {
		return fnUse{kind: useDo, ins: ins, mc: mc, once: once}
	}
	if cc.IsInvoke() || cc.Value != v || slices.Contains(cc.Args, v) {
		return other
	}
	kind := useCall
	if _, ok := c.(*ssa.Go); ok {
		kind = useGo
	}
	return fnUse{kind: kind, ins: ins, mc: mc, args: cc.Args}
}

// onceDo returns the Once and the function of a call or defer of (*sync.Once).Do.
func onceDo(c ssa.CallInstruction) (once, f ssa.Value, ok bool) {
	if _, isGo := c.(*ssa.Go); isGo {
		return nil, nil, false
	}
	cc := c.Common()
	callee := cc.StaticCallee()
	if callee == nil || len(cc.Args) != 2 || calleeFullName(callee) != "(*sync.Once).Do" {
		return nil, nil, false
	}
	return cc.Args[0], cc.Args[1], true
}

func isSyncOnce(t types.Type) bool { return isSyncType(t, "Once") }

func isSyncType(t types.Type, names ...string) bool {
	named, ok := types.Unalias(t).(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "sync" && slices.Contains(names, named.Obj().Name())
}

// onlyDo reports whether ins does nothing with the Once at v but call its Do.
func onlyDo(ins ssa.Instruction, v ssa.Value) bool {
	c, ok := ins.(ssa.CallInstruction)
	if !ok {
		return false
	}
	once, _, ok := onceDo(c)
	return ok && once == v
}

// onceVariable returns the package or local variable of type sync.Once that once is the address of.
func onceVariable(once ssa.Value) (guardPath, bool) {
	p, ok := outerPath(once)
	if !ok || p.steps != "" {
		return guardPath{}, false
	}
	switch root := p.root.(type) {
	case *ssa.Global:
		return p, !token.IsExported(root.Name())
	case *ssa.Alloc:
		return p, isSyncOnce(root.Type().Underlying().(*types.Pointer).Elem())
	}
	return guardPath{}, false
}

// doOnly reports whether the package does nothing with the Once that rel names but call its Do. owner is a
// pointer to the struct that has the field the question is about; it may be nil for a variable.
func (x *onceIndex) doOnly(rel onceRel, owner types.Type) bool {
	var named func(v ssa.Value) bool
	named = func(v ssa.Value) bool {
		return !slices.ContainsFunc(*v.Referrers(), func(ref ssa.Instruction) bool {
			switch r := ref.(type) {
			case *ssa.DebugRef:
				return false
			case *ssa.MakeClosure:
				for i, b := range r.Bindings {
					if b == v && !named(r.Fn.(*ssa.Function).FreeVars[i]) {
						return true
					}
				}
				return false
			}
			return !onlyDo(ref, v)
		})
	}
	switch root := rel.fixed.root.(type) {
	case *ssa.Global:
		return !x.other[root]
	case *ssa.Alloc:
		return named(root)
	}
	s, _ := derefStruct(owner)
	i, _ := strconv.Atoi(rel.suffix[1:])
	once := s.Field(i).Origin()
	return !once.Exported() && !slices.ContainsFunc(x.fields[once], func(ins ssa.Instruction) bool {
		return !named(ins.(*ssa.FieldAddr))
	})
}

// outerPath is pathOf, with a captured variable named by the variable itself, and a variable that is given
// one value by that value.
func outerPath(v ssa.Value) (guardPath, bool) {
	p, ok := pathOf(v)
	for ok {
		cell, _ := p.root.(*ssa.Alloc)
		if fv, isFree := p.root.(*ssa.FreeVar); isFree {
			cell = cellOfFreeVar(fv)
			if cell == nil {
				return p, true
			}
			p.root = cell
		}
		if cell == nil || !strings.HasPrefix(p.steps, "*") {
			return p, true
		}
		uses := usesOfCell(cell)
		if uses.open || len(uses.stores) != 1 || uses.stores[0].Addr != ssa.Value(cell) {
			return p, true
		}
		val, valOK := pathOf(uses.stores[0].Val)
		if !valOK {
			return p, true
		}
		p = guardPath{val.root, val.steps + p.steps[1:]}
	}
	return p, false
}

// atUse turns a path in fn into one in the function that uses fn at u.
func atUse(p guardPath, fn *ssa.Function, u fnUse) (guardPath, bool) {
	if functionOf(p.root) != fn {
		return p, true // of a function around fn, or a package variable
	}
	var from ssa.Value
	switch root := p.root.(type) {
	case *ssa.Parameter:
		if i := slices.Index(fn.Params, root); i >= 0 && i < len(u.args) {
			from = u.args[i]
		}
	case *ssa.FreeVar:
		if i := slices.Index(fn.FreeVars, root); i >= 0 && u.mc != nil && i < len(u.mc.Bindings) {
			from = u.mc.Bindings[i]
		}
	}
	if from == nil {
		return p, false
	}
	q, ok := outerPath(from)
	return guardPath{q.root, q.steps + p.steps}, ok
}

// usesOf returns every use of fn, or nil when others may call it.
func (x *onceIndex) usesOf(fn *ssa.Function) []fnUse {
	if fn.Parent() == nil && fn.Synthetic == "" && (token.IsExported(fn.Name()) || x.invoked[fn.Name()]) {
		return nil
	}
	return x.uses[fn]
}

type atPath struct {
	fn   *ssa.Function
	base guardPath
}

// onlyInOnce reports whether fn runs only in the Do of the Once that rel names for base.
func (x *onceIndex) onlyInOnce(fn *ssa.Function, base guardPath, rel onceRel, seen map[atPath]bool) bool {
	at := atPath{fn, base}
	if seen[at] {
		return true // the calls that led here decide
	}
	seen[at] = true
	uses := x.usesOf(fn)
	for _, u := range uses {
		p, ok := atUse(base, fn, u)
		if !ok {
			return false
		}
		switch u.kind {
		case useDo:
			if once, ok := x.outer(u.once); !ok || !rel.matches(once, p) {
				return false
			}
		case useCall:
			if len(seen) > maxOnceCalls || !x.onlyInOnce(u.ins.Parent(), p, rel, seen) {
				return false
			}
		default:
			return false
		}
	}
	return len(uses) > 0
}

// maxOnceCalls bounds how many functions one question about a Once goes through.
const maxOnceCalls = 200

// afterOnce reports whether ins, in fn, runs only after a Do of the Once returned, or in it. apart is set
// where a goroutine or a kept literal is between ins and the function that is asked about: that one may
// run beside the Do.
func (x *onceIndex) afterOnce(ins ssa.Instruction, fn *ssa.Function, base guardPath, rel onceRel, apart bool, seen map[atPath]bool) bool {
	for _, call := range x.callsIn(fn) {
		if ssautil.Dominates(call, ins) && x.does(call, base, rel, map[atPath]bool{}) {
			return true
		}
	}
	at := atPath{fn, base}
	if seen[at] {
		return true
	}
	seen[at] = true
	uses := x.usesOf(fn)
	for _, u := range uses {
		p, ok := atUse(base, fn, u)
		if !ok || u.kind == useOther || len(seen) > maxOnceCalls {
			return false
		}
		if u.kind == useDo && !apart {
			if once, ok := x.outer(u.once); ok && rel.matches(once, p) {
				continue
			}
		}
		if !x.afterOnce(u.ins, u.ins.Parent(), p, rel, apart || u.kind == useGo || u.kind == useMake, seen) {
			return false
		}
	}
	return len(uses) > 0
}

// does reports whether a Do of the Once has returned when call returns.
func (x *onceIndex) does(call *ssa.Call, base guardPath, rel onceRel, seen map[atPath]bool) bool {
	if once, _, ok := onceDo(call); ok {
		p, ok := x.outer(once)
		return ok && rel.matches(p, base)
	}
	callee := call.Call.StaticCallee()
	if callee == nil || len(callee.Blocks) == 0 || len(seen) > maxOnceCalls {
		return false
	}
	inner := []guardPath{base}
	if rel.fixed.root == nil {
		inner = nil
		for i, a := range call.Call.Args {
			if p, ok := x.outer(a); ok && i < len(callee.Params) && p.root == base.root && hasStepPrefix(base.steps, p.steps) {
				inner = append(inner, guardPath{callee.Params[i], base.steps[len(p.steps):]})
			}
		}
	}
	for _, p := range inner {
		at := atPath{callee, p}
		if seen[at] {
			continue
		}
		seen[at] = true
		var rets, dos []ssa.Instruction
		ssautil.ForEachInstr(callee, func(ins ssa.Instruction) {
			switch ins := ins.(type) {
			case *ssa.Return:
				rets = append(rets, ins)
			case *ssa.Call:
				if x.does(ins, p, rel, seen) {
					dos = append(dos, ins)
				}
			}
		})
		if len(rets) > 0 && !slices.ContainsFunc(rets, func(r ssa.Instruction) bool {
			return !slices.ContainsFunc(dos, func(d ssa.Instruction) bool { return ssautil.Dominates(d, r) })
		}) {
			return true
		}
	}
	return false
}

// onceWrite reports whether a write to the memory v points to, in fn, is one that a sync.Once orders
// before every other use of that memory.
func (st *state) onceWrite(fn *ssa.Function, v ssa.Value) bool {
	x := st.onceIndex()
	return st.eachField(v, func(fa *ssa.FieldAddr, f *types.Var, loads int) bool {
		s, _ := derefStruct(fa.X.Type())
		base, ok := x.outer(fa.X)
		if !ok {
			return false
		}
		var rels []onceRel
		for i := range s.NumFields() {
			if isSyncOnce(s.Field(i).Type()) {
				rels = append(rels, onceRel{suffix: "." + strconv.Itoa(i)})
			}
		}
		for _, p := range x.fixed {
			if _, ok := p.root.(*ssa.Global); ok {
				rels = append(rels, onceRel{fixed: p})
			}
		}
		for _, rel := range rels {
			if x.onlyInOnce(fn, base, rel, map[atPath]bool{}) && x.onceField(st, onceField{f, rel}, fa.X.Type()) && (loads == 0 || x.storesNew(f, fa.X.Type())) {
				return true
			}
		}
		return false
	}, func(cell *ssa.Alloc, loads int) bool {
		base := guardPath{root: cell}
		for _, p := range x.fixed {
			// Each variable must go with one Once: one made in a loop must not be written by the Onces of
			// several rounds.
			if once, ok := p.root.(*ssa.Alloc); ok {
				if once.Parent() != cell.Parent() || !once.Block().Dominates(cell.Block()) {
					continue
				}
			}
			rel := onceRel{fixed: p}
			if x.onlyInOnce(fn, base, rel, map[atPath]bool{}) && x.onceCell(st, onceCell{cell, rel}) && (loads == 0 || cellStoresNew(cell)) {
				return true
			}
		}
		return false
	})
}

// eachField asks field about each field whose memory v is in, and cell about the variable, with the
// number of loads between them, until one says yes. It stops after one load.
func (st *state) eachField(v ssa.Value, field func(fa *ssa.FieldAddr, f *types.Var, loads int) bool, cell func(cell *ssa.Alloc, loads int) bool) bool {
	loads := 0
	for {
		switch x := v.(type) {
		case *ssa.FieldAddr:
			if s, ok := derefStruct(x.X.Type()); ok {
				if f := s.Field(x.Field).Origin(); !f.Exported() && f.Pkg() == st.pass.Pkg && field(x, f, loads) {
					return true
				}
			}
			v = x.X
		case *ssa.IndexAddr:
			v = x.X
		case *ssa.Slice:
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		case *ssa.UnOp:
			if x.Op != token.MUL || loads == 1 {
				return false
			}
			loads++
			v = x.X
		case *ssa.Alloc:
			return cell != nil && cell(x, loads)
		case *ssa.FreeVar:
			a := cellOfFreeVar(x)
			return a != nil && cell != nil && cell(a, loads)
		default:
			return false
		}
	}
}

// onceField reports whether every use of the field only reads and comes after a Do of the Once, is in it and
// keeps nothing, or is made before anything else can see the struct. owner is a pointer to the struct that has it.
func (x *onceIndex) onceField(st *state, k onceField, owner types.Type) bool {
	if ok, known := x.onceFields[k]; known {
		return ok
	}
	ok := x.doOnly(k.rel, owner) && !x.usedWhole(owner) && !slices.ContainsFunc(x.fields[k.f], func(ins ssa.Instruction) bool {
		fa := ins.(*ssa.FieldAddr)
		if early(fa) {
			return false
		}
		base, ok := x.outer(fa.X)
		if !ok {
			return true
		}
		if x.onlyInOnce(fa.Parent(), base, k.rel, map[atPath]bool{}) {
			return !direct(fa, st.whileDone())
		}
		return !st.onlyRead(fa) || !x.afterOnce(fa, fa.Parent(), base, k.rel, false, map[atPath]bool{})
	})
	x.onceFields[k] = ok
	return ok
}

// onlyRead reports whether the memory at address v, and all memory that a value read from it leads to, is only
// read in this function and in what it calls, and is not kept or given to anyone who may write it later.
func (st *state) onlyRead(v ssa.Value) bool { return st.onlyReadIn(v, map[ssa.Value]bool{}) }

func (st *state) onlyReadIn(v ssa.Value, seen map[ssa.Value]bool) bool {
	if seen[v] {
		return true
	}
	seen[v] = true
	return !slices.ContainsFunc(*v.Referrers(), func(ref ssa.Instruction) bool { return !st.onlyReads(ref, v, seen) })
}

// onlyReads is onlyRead for one use of v, an address or a value read from one.
func (st *state) onlyReads(ref ssa.Instruction, v ssa.Value, seen map[ssa.Value]bool) bool {
	switch r := ref.(type) {
	case *ssa.DebugRef, *ssa.BinOp:
		return true
	case *ssa.FieldAddr, *ssa.IndexAddr, *ssa.Slice:
		return st.onlyReadIn(r.(ssa.Value), seen)
	case *ssa.UnOp, *ssa.Field, *ssa.Index, *ssa.Lookup, *ssa.Range, *ssa.Next, *ssa.Extract, *ssa.Phi,
		*ssa.ChangeType, *ssa.Convert, *ssa.ChangeInterface, *ssa.MakeInterface, *ssa.TypeAssert:
		// Nothing writes what a shareable value leads to: a string, an error, a *regexp.Regexp.
		val := r.(ssa.Value)
		return st.cls.Shareable(val.Type()) || st.onlyReadIn(val, seen)
	case *ssa.Call:
		if _, ok := r.Call.Value.(*ssa.Builtin); ok {
			return lenOrCap(&r.Call)
		}
		callee := r.Call.StaticCallee()
		if callee == nil {
			return false
		}
		sum := st.summary(callee)
		for i, a := range r.Call.Args {
			if a == v && !st.cls.Shareable(a.Type()) && (sum.writes(i) || sum.leaks(i) || st.linksArg(callee, sum, i) ||
				st.paramEffect(callee, i, useShared) != 0) { // also what a literal in it does
				return false
			}
		}
		return true
	}
	return false
}

// linksArg reports whether a call of fn, whose summary is s, may join argument i with another argument, or with a result that
// can lead to memory. The body of a generic function returns a T, which may; the string of slices.Max(names) does not.
func (st *state) linksArg(fn *ssa.Function, s *summary, i int) bool {
	params, results := fn.Signature.Params().Len(), fn.Signature.Results()
	if fn.Signature.Recv() != nil {
		params++
	}
	params = max(params, len(fn.Params)) // an imported function has no Params
	return slices.ContainsFunc(s.links, func(l Link) bool {
		if l.A != i && l.B != i {
			return false
		}
		r := l.A + l.B - i - params // the other end, as a result
		return r < 0 || r >= results.Len() || st.leadsBy(results.At(r).Type(), useShared) != 0
	})
}

// whileDone allows what direct asks about in the function of a Do: any access, an append to a slice that is
// stored back where it came from, and a call of a function that does not keep what it is given. A store of
// what is read from other memory (s.cur = s.defaults) is not allowed: it may be written there later.
func (st *state) whileDone() func(ssa.Instruction, bool) bool {
	return func(ins ssa.Instruction, call bool) bool {
		if !call {
			switch i := ins.(type) {
			case *ssa.UnOp:
				return i.Op != token.MUL || st.readStays(i, i.X)
			case *ssa.Lookup:
				return st.readStays(i, nil)
			case *ssa.Next:
				return st.readStays(i, nil)
			case *ssa.Store:
				return st.storesOwn(i, i.Val, i.Addr)
			case *ssa.MapUpdate:
				return st.storesOwn(i, i.Key, nil) && st.storesOwn(i, i.Value, nil)
			}
			return true
		}
		c, ok := ins.(*ssa.Call)
		if !ok {
			return false
		}
		if b, ok := c.Call.Value.(*ssa.Builtin); ok {
			refs := *c.Referrers()
			return b.Name() == "append" && !slices.ContainsFunc(refs, func(ref ssa.Instruction) bool {
				s, ok := ref.(*ssa.Store)
				_, dbg := ref.(*ssa.DebugRef)
				return !dbg && (!ok || !newFor(c, s))
			})
		}
		callee := c.Call.StaticCallee()
		if callee == nil {
			return false
		}
		sum := st.summary(callee)
		for i, a := range c.Call.Args {
			if mayReferenceMemory(a.Type()) && (sum.leaks(i) || st.linksArg(callee, sum, i)) {
				return false
			}
		}
		return true
	}
}

// maxNewSteps is how many values are followed from one store in a Do. With more, the memory is not taken for new.
const maxNewSteps = 1000

// newMemory follows a value that at, an instruction in the function of a Do, puts in the field or variable to. The value
// may only lead to memory that nothing else holds, so each use of it has to be one that is known to put it nowhere else.
type newMemory struct {
	st *state
	in *ssa.Function   // the function that has the store: what is made or used outside it may be used after the Do
	at ssa.Instruction // nil if a value is followed that was read from the memory
	to ssa.Value       // nil if at puts it in a map
	// from has the values whose origin is looked at, and used those whose uses are.
	from, used map[ssa.Value]bool
}

// storesOwn reports whether at puts only new memory, or what was there before, in the memory to.
func (st *state) storesOwn(at ssa.Instruction, v, to ssa.Value) bool {
	n := &newMemory{st, at.Parent(), at, to, map[ssa.Value]bool{}, map[ssa.Value]bool{}}
	return n.own(v)
}

// readStays reports whether v, which the function of a Do reads from the memory (at address from, if that is known),
// is put nowhere else.
func (st *state) readStays(v ssa.Value, from ssa.Value) bool {
	n := &newMemory{st, v.Parent(), nil, from, map[ssa.Value]bool{}, map[ssa.Value]bool{}}
	return n.leadsNowhere(v.Type()) || n.stays(v)
}

// within reports whether v belongs to the function that has the store, or to a literal in it.
func (n *newMemory) within(v ssa.Value) bool {
	for fn := v.Parent(); fn != nil; fn = fn.Parent() {
		if fn == n.in {
			return true
		}
	}
	return false
}

func (n *newMemory) leadsNowhere(t types.Type) bool {
	if _, results := t.(*types.Tuple); results {
		return false
	}
	return n.st.cls.Shareable(t) || !mayReferenceMemory(t)
}

// own reports whether v leads only to memory that is new and stays here: it is made here or the result of a call, and
// all that is put into it is like that too (&Cfg{table: s.tables[k]} is not). What is read from where it is stored is
// all right as well: s.list = append(s.list, x).
func (n *newMemory) own(v ssa.Value) bool {
	if n.from[v] || n.leadsNowhere(v.Type()) {
		return true
	}
	if len(n.from) > maxNewSteps {
		return false
	}
	n.from[v] = true
	switch x := v.(type) {
	case *ssa.Const, *ssa.Function, *ssa.MakeClosure:
		return true
	case *ssa.Alloc, *ssa.MakeMap, *ssa.MakeSlice:
		return n.stays(v)
	case *ssa.FreeVar:
		cell := cellOfFreeVar(x)
		return cell != nil && n.own(cell)
	case *ssa.Call:
		if isAppend(x) && !(n.own(x.Call.Args[0]) && (!n.st.leadsOn(x.Call.Args[1]) || n.own(x.Call.Args[1]))) {
			return false
		}
		return n.stays(x)
	case *ssa.Extract:
		switch from := x.Tuple.(type) {
		case *ssa.Call:
			return n.own(from)
		case *ssa.Lookup:
			return n.own(from.X)
		}
		return false
	case *ssa.Phi:
		return !slices.ContainsFunc(x.Edges, func(e ssa.Value) bool { return !n.own(e) })
	case *ssa.Slice:
		return n.own(x.X)
	case *ssa.Lookup:
		return n.own(x.X) // idx[k] = append(idx[k], v)
	case *ssa.ChangeType:
		return n.own(x.X)
	case *ssa.ChangeInterface:
		return n.own(x.X)
	case *ssa.MakeInterface:
		return n.own(x.X)
	case *ssa.Convert:
		from, ok := x.X.Type().Underlying().(*types.Basic) // []byte(s) is new
		return ok && from.Info()&types.IsString != 0 && n.stays(x)
	case *ssa.UnOp:
		if x.Op != token.MUL {
			return false
		}
		if n.isPlace(x.X) {
			return true
		}
		p, ok := n.st.onceIndex().outer(x.X)
		if !ok {
			return false
		}
		cell, local := p.root.(*ssa.Alloc)
		return local && n.own(cell)
	}
	return false
}

// isPlace reports whether addr is the address that the value is stored at.
func (n *newMemory) isPlace(addr ssa.Value) bool {
	if n.to == nil {
		return false
	}
	return samePlace(addr, n.to)
}

// samePlace reports whether two addresses are written the same way: s.cfg.names and s.cfg.names.
func samePlace(a, b ssa.Value) bool {
	x, y := a, b
	for x != y {
		switch u := x.(type) {
		case *ssa.FieldAddr:
			if v, ok := y.(*ssa.FieldAddr); ok && u.Field == v.Field {
				x, y = u.X, v.X
				continue
			}
		case *ssa.UnOp:
			if v, ok := y.(*ssa.UnOp); ok && u.Op == token.MUL && v.Op == token.MUL {
				x, y = u.X, v.X
				continue
			}
		}
		p, ok1 := pathOf(a)
		q, ok2 := pathOf(b)
		return ok1 && ok2 && p == q
	}
	return true
}

// stays reports whether no use of v, which leads to the new memory, may put it where something else sees it, and what
// is put into it is its own.
func (n *newMemory) stays(v ssa.Value) bool {
	if n.used[v] {
		return true
	}
	if v.Referrers() == nil || len(n.used) > maxNewSteps || !n.within(v) {
		return false
	}
	n.used[v] = true
	return !slices.ContainsFunc(*v.Referrers(), func(ref ssa.Instruction) bool { return ref != n.at && !n.staysIn(ref, v) })
}

func (n *newMemory) staysIn(ref ssa.Instruction, v ssa.Value) bool {
	switch r := ref.(type) {
	case *ssa.DebugRef, *ssa.BinOp, *ssa.If:
		return true
	case *ssa.FieldAddr, *ssa.IndexAddr, *ssa.Slice, *ssa.SliceToArrayPointer, *ssa.Range:
		return n.stays(r.(ssa.Value))
	case *ssa.UnOp, *ssa.Field, *ssa.Index, *ssa.Lookup, *ssa.Next, *ssa.Extract,
		*ssa.ChangeType, *ssa.Convert, *ssa.ChangeInterface, *ssa.MakeInterface, *ssa.TypeAssert:
		val := r.(ssa.Value)
		return n.leadsNowhere(val.Type()) || n.stays(val)
	case *ssa.Phi: // dst := s.all; if dst == nil { dst = m }: what is put in dst may go to s.all
		return n.own(r) && n.stays(r)
	case *ssa.Store:
		if r.Val != v {
			return n.own(r.Val)
		}
		return n.isPlace(r.Addr) || n.isInside(r.Addr)
	case *ssa.MapUpdate:
		if r.Key != v && r.Value != v {
			return n.own(r.Key) && n.own(r.Value)
		}
		return n.isInside(r.Map)
	case *ssa.MakeClosure:
		for i, b := range r.Bindings {
			if b == v && !n.stays(r.Fn.(*ssa.Function).FreeVars[i]) {
				return false
			}
		}
		// The literal or method value has the memory, so it may only be called here or given to what does not keep it.
		return !slices.ContainsFunc(*r.Referrers(), func(use ssa.Instruction) bool {
			switch u := use.(type) {
			case *ssa.DebugRef:
				return false
			case *ssa.Call:
				return !n.staysInCall(u, r)
			case *ssa.Defer:
				return !n.staysInCall(u, r)
			}
			return true
		})
	case *ssa.Call:
		return n.staysInCall(r, v)
	case *ssa.Defer:
		return n.staysInCall(r, v)
	}
	return false
}

// isInside reports whether the memory at addr is part of memory that is new too.
func (n *newMemory) isInside(addr ssa.Value) bool {
	for {
		if n.used[addr] {
			return true // it was followed as new memory
		}
		switch x := addr.(type) {
		case *ssa.FieldAddr:
			addr = x.X
			continue
		case *ssa.IndexAddr:
			addr = x.X
			continue
		case *ssa.Slice:
			addr = x.X
			continue
		case *ssa.Call:
			if !isAppend(x) && !n.isFresh(x, 0) { // s.registry().last = c
				return false
			}
		case *ssa.Extract:
			if call, ok := x.Tuple.(*ssa.Call); !ok || !n.isFresh(call, x.Index) {
				return false
			}
		}
		return n.own(addr)
	}
}

// onlyFills reports whether fn is a function of the standard library that is known to fill or sort what v leads to with
// memory that is new or was there, and to keep nothing of it.
func (n *newMemory) onlyFills(fn *ssa.Function, v ssa.Value) bool {
	if o := fn.Origin(); o != nil {
		fn = o
	}
	obj, ok := fn.Object().(*types.Func)
	if !ok || obj.Pkg() == nil {
		return false
	}
	switch obj.FullName() {
	case "encoding/json.Unmarshal", "(*encoding/json.Decoder).Decode",
		"sort.Slice", "sort.SliceStable", "sort.Sort", "sort.Stable", "sort.Strings", "sort.Ints",
		"slices.Sort", "slices.SortFunc", "slices.SortStableFunc", "slices.Reverse":
		return true
	case "maps.Copy": // the elements are still those of the other map
		m, ok := v.Type().Underlying().(*types.Map)
		return ok && n.leadsNowhere(m.Key()) && n.leadsNowhere(m.Elem())
	}
	return false
}

func (n *newMemory) isFresh(call *ssa.Call, k int) bool {
	callee := call.Call.StaticCallee()
	return callee != nil && n.st.summary(callee).isFreshResult(k)
}

// staysInCall reports whether the call does not keep v: s.registry.add(v) does.
func (n *newMemory) staysInCall(call ssa.CallInstruction, v ssa.Value) bool {
	cc := call.Common()
	if b, ok := cc.Value.(*ssa.Builtin); ok {
		switch b.Name() {
		case "append":
			c, ok := call.(*ssa.Call)
			if !ok {
				return false
			}
			if cc.Args[0] != v {
				return !n.st.leadsOn(v) || n.stays(c)
			}
			return (!n.st.leadsOn(cc.Args[1]) || n.own(cc.Args[1])) && n.stays(c)
		case "copy":
			if !n.st.leadsOn(cc.Args[1]) {
				return true
			}
			if cc.Args[0] != v {
				return n.isInside(cc.Args[0])
			}
			return n.own(cc.Args[1])
		case "len", "cap", "delete", "clear", "print", "println":
			return true
		}
		return false
	}
	callee := cc.StaticCallee()
	if callee == nil {
		return false
	}
	if cc.Value == v && !slices.Contains(cc.Args, v) { // a literal that is called in place
		return true
	}
	if n.onlyFills(callee, v) {
		return true
	}
	sum := n.st.summary(callee)
	for i, a := range cc.Args {
		if a == v && (sum.leaks(i) || n.st.linksArg(callee, sum, i)) {
			return false
		}
	}
	return true
}

// leadsOn reports whether the elements of v, a slice or string that is copied, may lead to memory themselves.
func (st *state) leadsOn(v ssa.Value) bool {
	s, ok := v.Type().Underlying().(*types.Slice)
	return ok && mayReferenceMemory(s.Elem()) && !st.cls.Shareable(s.Elem())
}

func isAppend(c *ssa.Call) bool {
	b, ok := c.Call.Value.(*ssa.Builtin)
	return ok && b.Name() == "append"
}

// direct reports whether the memory at address v, which is a field, is only used directly, and allow says yes
// to each use: a load, a store, taking the address of a part of it for one of these, and for a map,
// slice or pointer loaded from it, index, map update, delete, len, range and field access. The value of an
// element may go anywhere, since it is not part of the memory that is asked about. allow gets each
// instruction that reads or writes the memory, and with call set each other call that is given it.
func direct(v ssa.Value, allow func(ins ssa.Instruction, call bool) bool) bool {
	return directAt(v, 0, allow)
}

// directAt is direct for an address (loads is 0), a value loaded from it (1), and an address in the memory that
// value points to (2).
func directAt(v ssa.Value, loads int, allow func(ins ssa.Instruction, call bool) bool) bool {
	inner := func(v ssa.Value) bool { return directAt(v, min(loads*2, 2), allow) }
	return !slices.ContainsFunc(*v.Referrers(), func(ref ssa.Instruction) bool {
		return !directUse(ref, v, loads, inner, allow)
	})
}

func directUse(ref ssa.Instruction, v ssa.Value, loads int, inner func(ssa.Value) bool, allow func(ins ssa.Instruction, call bool) bool) bool {
	switch r := ref.(type) {
	case *ssa.DebugRef:
		return true
	case *ssa.FieldAddr:
		return inner(r)
	case *ssa.IndexAddr:
		return inner(r)
	case *ssa.UnOp:
		if r.Op != token.MUL || !allow(r, false) {
			return false
		}
		return loads > 0 || !mayReferenceMemory(r.Type()) || !composite(r.Type()) && directAt(r, 1, allow)
	case *ssa.Store:
		return r.Addr == v && r.Val != v && allow(r, false)
	case *ssa.Lookup:
		return r.X == v && r.Index != v && allow(r, false)
	case *ssa.MapUpdate:
		return r.Map == v && r.Key != v && r.Value != v && allow(r, false)
	case *ssa.Range:
		return allow(r, false) && !slices.ContainsFunc(*r.Referrers(), func(next ssa.Instruction) bool {
			_, dbg := next.(*ssa.DebugRef)
			return !dbg && !allow(next, false)
		})
	case *ssa.Call:
		if b, ok := r.Call.Value.(*ssa.Builtin); ok && (b.Name() == "len" || b.Name() == "delete") {
			return allow(r, false)
		}
		return allow(r, true)
	}
	return false
}

// early reports whether every use of the field address fa is direct and made before anything else can see the
// struct, which this function made.
func early(fa *ssa.FieldAddr) bool {
	return direct(fa, func(ins ssa.Instruction, call bool) bool { return !call && unpublished(ins, fa.X) })
}

// usedWhole reports whether the package copies, overwrites or reflects on the struct that owner points to,
// other than when it makes one.
func (x *onceIndex) usedWhole(owner types.Type) bool {
	p, ok := owner.Underlying().(*types.Pointer)
	if !ok {
		return true
	}
	if whole, known := x.whole[p.Elem()]; known {
		return whole
	}
	whole := slices.ContainsFunc(x.structs, func(u structUse) bool {
		if !holdsStruct(u.t, p.Elem(), u.reflect, map[types.Type]bool{}) {
			i, ok := u.t.Underlying().(*types.Interface)
			if !ok || i.NumMethods() == 0 || !types.Implements(p, i) {
				return false
			}
		}
		return !unpublished(u.ins, u.addr)
	})
	x.whole[p.Elem()] = whole
	return whole
}

// holdsStruct reports whether a value of type t has one of type part in it, or, with reflect, leads to one.
func holdsStruct(t, part types.Type, reflect bool, seen map[types.Type]bool) bool {
	if seen[t] {
		return false
	}
	seen[t] = true
	if types.Identical(t.Underlying(), part.Underlying()) {
		return true
	}
	if a, ok := types.Unalias(t).(*types.Named); ok {
		if b, ok := types.Unalias(part).(*types.Named); ok && a.Origin() == b.Origin() {
			return true
		}
	}
	switch u := t.Underlying().(type) {
	case *types.Struct:
		for f := range u.Fields() {
			if holdsStruct(f.Type(), part, reflect, seen) {
				return true
			}
		}
	case *types.Array:
		return holdsStruct(u.Elem(), part, reflect, seen)
	case *types.Pointer:
		return reflect && holdsStruct(u.Elem(), part, reflect, seen)
	case *types.Slice:
		return reflect && holdsStruct(u.Elem(), part, reflect, seen)
	case *types.Map:
		return reflect && (holdsStruct(u.Elem(), part, reflect, seen) || holdsStruct(u.Key(), part, reflect, seen))
	}
	return false
}

// unpublished reports whether ins, which uses memory at addr, runs before anything else can see it: it
// is in memory this function made, and nothing took hold of that before.
func unpublished(ins ssa.Instruction, addr ssa.Value) bool {
	for {
		if fa, ok := addr.(*ssa.FieldAddr); ok {
			addr = fa.X
			continue
		}
		break
	}
	made, ok := addr.(*ssa.Alloc)
	if !ok || made.Parent() != ins.Parent() {
		return false
	}
	var taken func(v ssa.Value) bool
	taken = func(v ssa.Value) bool {
		return slices.ContainsFunc(*v.Referrers(), func(ref ssa.Instruction) bool {
			switch r := ref.(type) {
			case *ssa.DebugRef, *ssa.UnOp:
				return false
			case *ssa.FieldAddr:
				return taken(r)
			case *ssa.IndexAddr:
				return taken(r)
			case *ssa.Store:
				if r.Val != v {
					return false
				}
			}
			return ref != ins && ssautil.ReachableAfter(ref)(ins)
		})
	}
	return !taken(made)
}

// onceCell is onceField for a local variable: what the function that has it does before a literal captures
// it is safe as well.
func (x *onceIndex) onceCell(st *state, k onceCell) bool {
	if ok, known := x.onceCells[k]; known {
		return ok
	}
	var makes []*ssa.MakeClosure
	for _, ref := range *k.cell.Referrers() {
		if mc, ok := ref.(*ssa.MakeClosure); ok {
			makes = append(makes, mc)
		}
	}
	base := guardPath{root: k.cell}
	var safe func(name ssa.Value) bool
	safe = func(name ssa.Value) bool {
		inOnce := x.onlyInOnce(functionOf(name), base, k.rel, map[atPath]bool{})
		for _, ref := range *name.Referrers() {
			switch r := ref.(type) {
			case *ssa.DebugRef:
				continue
			case *ssa.MakeClosure:
				for i, b := range r.Bindings {
					if b == name && !safe(r.Fn.(*ssa.Function).FreeVars[i]) {
						return false
					}
				}
				continue
			}
			allow := st.whileDone()
			inner := func(v ssa.Value) bool { return directAt(v, 0, allow) }
			switch {
			case inOnce:
				if !directUse(ref, name, 0, inner, allow) {
					return false
				}
			case name == ssa.Value(k.cell) && !slices.ContainsFunc(makes, func(mc *ssa.MakeClosure) bool { return ssautil.ReachableAfter(mc)(ref) }):
				// Before a literal has it only this function does, unless it gives it away.
				allow = func(_ ssa.Instruction, call bool) bool { return !call }
				if !directUse(ref, name, 0, inner, allow) {
					return false
				}
			case !st.onlyReads(ref, name, map[ssa.Value]bool{}) || !x.afterOnce(ref, ref.Parent(), base, k.rel, false, map[atPath]bool{}):
				return false
			}
		}
		return true
	}
	ok := x.doOnly(k.rel, nil) && safe(k.cell)
	x.onceCells[k] = ok
	return ok
}

// storesNew reports whether every value the package stores in field f is new memory that only the field
// holds. owner is a pointer to the struct that has it.
func (x *onceIndex) storesNew(f *types.Var, owner types.Type) bool {
	if ok, known := x.fresh[f]; known {
		return ok
	}
	ok := !slices.ContainsFunc(x.fields[f], func(ins ssa.Instruction) bool {
		return slices.ContainsFunc(*ins.(*ssa.FieldAddr).Referrers(), func(ref ssa.Instruction) bool {
			switch r := ref.(type) {
			case *ssa.DebugRef:
				return false
			case *ssa.UnOp:
				return r.Op != token.MUL
			case *ssa.Store:
				return r.Addr != ins.(*ssa.FieldAddr) || !newFor(r.Val, r)
			}
			return true
		})
	}) && !x.usedWhole(owner)
	x.fresh[f] = ok
	return ok
}

// cellStoresNew is storesNew for a local variable.
func cellStoresNew(cell *ssa.Alloc) bool {
	uses := usesOfCell(cell)
	return !uses.open && !slices.ContainsFunc(uses.stores, func(s *ssa.Store) bool { return !newFor(s.Val, s) })
}

// newFor reports whether v is nil, or new memory that nothing but the store holds, or what an append to
// what was stored at the same place returns.
func newFor(v ssa.Value, store *ssa.Store) bool {
	switch x := v.(type) {
	case *ssa.Const:
		return true
	case *ssa.MakeMap, *ssa.MakeSlice, *ssa.Alloc:
	case *ssa.Slice:
		if a, ok := x.X.(*ssa.Alloc); !ok || !onlyFilled(a, x, store) {
			return false
		}
	case *ssa.Call:
		if b, ok := x.Call.Value.(*ssa.Builtin); !ok || b.Name() != "append" {
			return false
		}
		old, ok := x.Call.Args[0].(*ssa.UnOp)
		if !ok || old.Op != token.MUL {
			return false
		}
		from, ok1 := pathOf(old.X)
		to, ok2 := pathOf(store.Addr)
		if !ok1 || !ok2 || from != to {
			return false
		}
	default:
		return false
	}
	return onlyFilled(v, store, store)
}

// onlyFilled reports whether made, new memory that ends up in store through its use as, has no other uses than
// direct ones before the store. What the function that made it does later is not in order with others.
func onlyFilled(made ssa.Value, as ssa.Instruction, store *ssa.Store) bool {
	at := made.(ssa.Instruction)
	before := func(ins ssa.Instruction, call bool) bool {
		return !call && (at.Block() == store.Block() && ssautil.Dominates(ins, store) || !ssautil.ReachableAfter(store)(ins))
	}
	return !slices.ContainsFunc(*made.Referrers(), func(ref ssa.Instruction) bool {
		if ref == as {
			return as == ssa.Instruction(store) && store.Addr == made
		}
		return !directUse(ref, made, 1, func(v ssa.Value) bool { return directAt(v, 2, before) }, before)
	})
}

// lockedWrite reports whether ins, in the literal fn, writes the memory v points to under a mutex that
// every use of that memory holds.
func (st *state) lockedWrite(fn *ssa.Function, ins ssa.Instruction, v ssa.Value) bool {
	if fn.Parent() == nil {
		return false
	}
	if st.guardSums == nil && !st.hasLockOps(st.fns) {
		return false
	}
	gs := st.ensureGuardSummaries(st.fns)
	held := st.locksIn(gs, fn)[ins]
	if len(held) == 0 {
		return false
	}
	return st.eachField(v, func(fa *ssa.FieldAddr, f *types.Var, loads int) bool {
		base, ok := pathOf(fa.X)
		if !ok {
			return false
		}
		for mu, mode := range held {
			if mode != lockWrite || mu.root != base.root || !hasStepPrefix(mu.steps, base.steps) {
				continue
			}
			steps := mu.steps[len(base.steps):]
			if steps == "" || strings.Contains(steps, "*") {
				continue
			}
			if st.directUnder(gs, fieldGuard{f, steps}, fa.X.Type()) && (loads == 0 || st.onceIndex().storesNew(f, fa.X.Type())) {
				return true
			}
		}
		return false
	}, nil)
}

// locksIn is locksOf, or nothing where a lock may be released unseen: in a function that calls a function value
// that is not known, and in a literal that is called under a lock by one that does, or that may be handed a way
// to unlock it.
func (st *state) locksIn(gs *guardState, fn *ssa.Function) map[ssa.Instruction]lockset {
	x := st.onceIndex()
	unseen, known := x.unseen[fn]
	if !known {
		unseen = st.losesLock(gs, fn)
		x.unseen[fn] = unseen
	}
	if unseen {
		return nil
	}
	return st.locksOf(gs, fn)
}

// losesLock reports whether locksIn has nothing to say about fn.
func (st *state) losesLock(gs *guardState, fn *ssa.Function) bool {
	if callsUnknown(fn, false) {
		return true
	}
	for f := fn; f.Parent() != nil && len(st.entryLocks(gs, f)) > 0; f = f.Parent() {
		if takesMemory(f) || unlocksUnseen(f.Parent(), map[*ssa.Function]bool{}) {
			return true
		}
	}
	return false
}

// callsUnknown reports whether fn calls a function value that is not known, which may be one that unlocks:
// unlock := s.lock(). With callback set, one that is a parameter of fn does not count.
func callsUnknown(fn *ssa.Function, callback bool) bool {
	unknown := false
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		c, ok := ins.(*ssa.Call)
		if !ok || c.Call.IsInvoke() || unknown {
			return
		}
		switch c.Call.Value.(type) {
		case *ssa.Builtin:
			return
		case *ssa.Parameter:
			if callback {
				return
			}
		}
		_, all := lockCallTargetsAll(&c.Call)
		unknown = !all
	})
	return unknown
}

// unlocksUnseen reports whether fn, or a function of the package that it hands a function value to, calls
// something that is not known besides its own callback, so what it holds when it calls that is not certain.
func unlocksUnseen(fn *ssa.Function, seen map[*ssa.Function]bool) bool {
	if seen[fn] {
		return false
	}
	seen[fn] = true
	unseen := callsUnknown(fn, true)
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		c, ok := ins.(*ssa.Call)
		if !ok || unseen {
			return
		}
		callee := c.Call.StaticCallee()
		if callee == nil || callee.Pkg != fn.Pkg || !slices.ContainsFunc(c.Call.Args, func(a ssa.Value) bool {
			_, isFunc := a.Type().Underlying().(*types.Signature)
			return isFunc
		}) {
			return
		}
		unseen = unlocksUnseen(callee, seen)
	})
	return unseen
}

// takesMemory reports whether fn has a parameter that may lead to other memory, such as a mutex or a function
// that unlocks one.
func takesMemory(fn *ssa.Function) bool {
	return slices.ContainsFunc(fn.Params, func(p *ssa.Parameter) bool { return mayReferenceMemory(p.Type()) })
}

// directUnder reports whether every use of the field in the package is direct and holds the mutex, or is made
// before anything else can see the struct. owner is a pointer to the struct that has the field.
func (st *state) directUnder(gs *guardState, g fieldGuard, owner types.Type) bool {
	x := st.onceIndex()
	if ok, known := x.guards[g]; known {
		return ok
	}
	ok := !x.unlocked && !x.usedWhole(owner) && !slices.ContainsFunc(x.fields[g.f], func(ins ssa.Instruction) bool {
		fa := ins.(*ssa.FieldAddr)
		if early(fa) {
			return false
		}
		base, ok := pathOf(fa.X)
		if !ok {
			return true
		}
		mu := guardPath{base.root, base.steps + g.steps}
		before := st.locksIn(gs, fa.Parent())
		return !direct(fa, func(ins ssa.Instruction, call bool) bool {
			need := lockRead
			switch i := ins.(type) {
			case *ssa.Store, *ssa.MapUpdate:
				need = lockWrite
			case *ssa.Call:
				if i.Call.Value.Name() == "delete" {
					need = lockWrite
				}
			}
			return !call && before[ins][mu] >= need
		})
	})
	x.guards[g] = ok
	return ok
}
