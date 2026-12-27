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

// Two kinds of writes to shared memory in a handler are safe without a directive, and SAFE008 leaves
// them out:
//
//   - What a function given to (*sync.Once).Do writes. It runs once, and every Do of that Once returns
//     after it. So there is no race on a field or variable that only it writes and that everything else
//     reads after a Do of the same Once (onceWrite).
//   - What a function literal writes under a mutex, when every access in the package holds that mutex, so
//     that SAFE009 would find nothing if the field had a //gosree:guarded_by (lockedWrite). A write under a
//     lock that is not in a literal is still reported.
//
// Both ask about every use of the field in the package, so the field must not be exported. A write to
// memory that the field only points to counts when each value stored in the field is new memory that
// nothing else holds.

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
	fixed   []guardPath // the package and local variables whose Do is called
	reset   bool        // a sync.Once is written

	onceFields map[onceField]bool
	onceCells  map[onceCell]bool
	guards     map[fieldGuard]bool
	fresh      map[*types.Var]bool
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

// structUse is an instruction that reads or writes a whole struct at addr, or puts a pointer to it in an
// interface without methods, for reflection.
type structUse struct {
	ins  ssa.Instruction
	addr ssa.Value
	t    types.Type
}

func (st *state) onceIndex() *onceIndex {
	if st.onces != nil {
		return st.onces
	}
	x := &onceIndex{
		uses:       map[*ssa.Function][]fnUse{},
		invoked:    map[string]bool{},
		fields:     map[*types.Var][]ssa.Instruction{},
		onceFields: map[onceField]bool{},
		onceCells:  map[onceCell]bool{},
		paths:      map[ssa.Value]outerAt{},
		calls:      map[*ssa.Function][]*ssa.Call{},
		guards:     map[fieldGuard]bool{},
		fresh:      map[*types.Var]bool{},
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
			x.add(ins)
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

func (x *onceIndex) add(ins ssa.Instruction) {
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
			x.structs = append(x.structs, structUse{i, i.X, i.Type()})
		}
	case *ssa.Store:
		if isSyncOnce(i.Val.Type()) {
			x.reset = true
		}
		if composite(i.Val.Type()) {
			x.structs = append(x.structs, structUse{i, i.Addr, i.Val.Type()})
		}
	case *ssa.MakeInterface:
		if p, ok := i.X.Type().Underlying().(*types.Pointer); ok && composite(p.Elem()) && i.Type().Underlying().(*types.Interface).NumMethods() == 0 {
			x.structs = append(x.structs, structUse{i, i.X, p.Elem()})
		}
	case ssa.CallInstruction:
		if cc := i.Common(); cc.IsInvoke() {
			x.invoked[cc.Method.Name()] = true
		} else if once, _, ok := onceDo(i); ok {
			if p, ok := onceVariable(once); ok && !slices.Contains(x.fixed, p) {
				x.fixed = append(x.fixed, p)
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
		if fn, ok := (*op).(*ssa.Function); ok {
			x.uses[fn] = append(x.uses[fn], useAt(ins, fn, nil))
		}
	}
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

func isSyncOnce(t types.Type) bool {
	named, ok := types.Unalias(t).(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "sync" && named.Obj().Name() == "Once"
}

// onceVariable returns the path of a Once that is a package or local variable, or a field of one.
func onceVariable(once ssa.Value) (guardPath, bool) {
	p, ok := outerPath(once)
	if !ok || strings.Contains(p.steps, "*") {
		return guardPath{}, false
	}
	switch root := p.root.(type) {
	case *ssa.Global:
		return p, true
	case *ssa.Alloc:
		return p, root.Comment != "complit"
	}
	return guardPath{}, false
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
	if x.reset {
		return false
	}
	return st.eachField(v, func(fa *ssa.FieldAddr, f *types.Var, loads int) bool {
		s, _ := derefStruct(fa.X.Type())
		base, ok := x.outer(fa.X)
		if !ok {
			return false
		}
		var rels []onceRel
		for i := range s.NumFields() {
			t := s.Field(i).Type()
			step := "." + strconv.Itoa(i)
			if isSyncOnce(t) {
				rels = append(rels, onceRel{suffix: step})
			} else if p, ok := t.Underlying().(*types.Pointer); ok && isSyncOnce(p.Elem()) {
				rels = append(rels, onceRel{suffix: step + "*"})
			}
		}
		for _, p := range x.fixed {
			if _, ok := p.root.(*ssa.Global); ok {
				rels = append(rels, onceRel{fixed: p})
			}
		}
		for _, rel := range rels {
			if x.onlyInOnce(fn, base, rel, map[atPath]bool{}) && x.onceField(onceField{f, rel}, fa.X.Type()) && (loads == 0 || x.storesNew(f, fa.X.Type())) {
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
			if x.onlyInOnce(fn, base, rel, map[atPath]bool{}) && x.onceCell(onceCell{cell, rel}) && (loads == 0 || cellStoresNew(cell)) {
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

// onceField reports whether every use of the field comes after a Do of the Once, or is in it. owner is a
// pointer to the struct that has it.
func (x *onceIndex) onceField(k onceField, owner types.Type) bool {
	if ok, known := x.onceFields[k]; known {
		return ok
	}
	ok := !slices.ContainsFunc(x.fields[k.f], func(ins ssa.Instruction) bool {
		fa := ins.(*ssa.FieldAddr)
		if unpublished(fa, fa.X) {
			return false
		}
		base, ok := x.outer(fa.X)
		return !ok || !x.afterOnce(fa, fa.Parent(), base, k.rel, false, map[atPath]bool{})
	}) && !x.usedWhole(owner)
	x.onceFields[k] = ok
	return ok
}

// usedWhole reports whether the package copies, overwrites or reflects on the struct that owner points to,
// other than when it makes one.
func (x *onceIndex) usedWhole(owner types.Type) bool {
	p, ok := owner.Underlying().(*types.Pointer)
	return !ok || slices.ContainsFunc(x.structs, func(u structUse) bool {
		return holdsStruct(u.t, p.Elem()) && !unpublished(u.ins, u.addr)
	})
}

// holdsStruct reports whether a value of type t has one of type part in it.
func holdsStruct(t, part types.Type) bool {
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
			if holdsStruct(f.Type(), part) {
				return true
			}
		}
	case *types.Array:
		return holdsStruct(u.Elem(), part)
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
	if fa, ok := ins.(*ssa.FieldAddr); ok {
		// The address itself must not be kept.
		for _, ref := range *fa.Referrers() {
			switch r := ref.(type) {
			case *ssa.DebugRef:
			case *ssa.Store:
				if r.Addr != fa || !unpublished(r, made) {
					return false
				}
			case *ssa.UnOp:
				if !unpublished(r, made) {
					return false
				}
			default:
				return false
			}
		}
	}
	for _, ref := range *made.Referrers() {
		switch r := ref.(type) {
		case *ssa.DebugRef, *ssa.FieldAddr, *ssa.UnOp:
			continue
		case *ssa.Store:
			if r.Addr == made {
				continue
			}
		}
		if ref != ins && ssautil.ReachableAfter(ref)(ins) {
			return false
		}
	}
	return true
}

// onceCell is onceField for a local variable: what the function that has it does before a literal captures
// it is safe as well.
func (x *onceIndex) onceCell(k onceCell) bool {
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
			case *ssa.Store:
				if r.Addr != name {
					return false // another name for it
				}
			case *ssa.UnOp:
			default:
				if !x.afterOnce(ref, ref.Parent(), base, k.rel, false, map[atPath]bool{}) {
					return false
				}
				continue
			}
			if name == ssa.Value(k.cell) && !slices.ContainsFunc(makes, func(mc *ssa.MakeClosure) bool { return ssautil.ReachableAfter(mc)(ref) }) {
				continue
			}
			if !x.afterOnce(ref, ref.Parent(), base, k.rel, false, map[atPath]bool{}) {
				return false
			}
		}
		return true
	}
	ok := safe(k.cell)
	if once, isLocal := k.rel.fixed.root.(*ssa.Alloc); isLocal && ok {
		ok = !slices.ContainsFunc(*once.Referrers(), func(ref ssa.Instruction) bool {
			s, isStore := ref.(*ssa.Store)
			return isStore && s.Addr == once
		})
	}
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
		a, ok := x.X.(*ssa.Alloc)
		if !ok || slices.ContainsFunc(*a.Referrers(), func(ref ssa.Instruction) bool {
			switch ref.(type) {
			case *ssa.IndexAddr, *ssa.DebugRef:
				return false
			}
			return ref != x
		}) {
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
	for _, ref := range *v.Referrers() {
		switch r := ref.(type) {
		case *ssa.DebugRef, *ssa.Lookup, *ssa.FieldAddr, *ssa.IndexAddr:
			continue
		case *ssa.MapUpdate:
			if r.Map == v && r.Value != v && r.Key != v {
				continue
			}
		case *ssa.Store:
			if r == store || r.Addr == v && r.Val != v {
				continue
			}
		}
		return false
	}
	return true
}

// lockTrial is set while checkGuardedFunc looks at a field as if it had a //gosree:guarded_by: its
// findings are not reported, only that there is one.
type lockTrial struct {
	fieldGuard
	failed bool
}

// trialLeaves reports whether ins uses the field in a way that SAFE009 leaves alone and that may race with
// a locked write: it converts a slice of it without the lock, or gives it away.
func (st *state) trialLeaves(ins ssa.Instruction, held func(slot) bool) bool {
	given := func(vs ...ssa.Value) bool {
		return slices.ContainsFunc(vs, func(v ssa.Value) bool {
			_, ok := st.slotOf(v)
			return ok && mayReferenceMemory(v.Type())
		})
	}
	switch i := ins.(type) {
	case *ssa.Convert, *ssa.MultiConvert:
		x := *ins.Operands(nil)[0]
		s, ok := st.slotOf(x)
		return ok && mayReferenceMemory(x.Type()) && !held(s)
	case *ssa.MapUpdate:
		return given(i.Key, i.Value)
	case *ssa.Select:
		for _, c := range i.States {
			if c.Send != nil && given(c.Send) {
				return true
			}
		}
	case *ssa.Defer:
		return given(i.Call.Args...)
	}
	return false
}

// lockedWrite reports whether ins, in the literal fn, writes the memory v points to under a mutex that
// every access to that memory holds.
func (st *state) lockedWrite(fn *ssa.Function, ins ssa.Instruction, v ssa.Value) bool {
	if fn.Parent() == nil {
		return false
	}
	if st.guardSums == nil && !st.hasLockOps(st.fns) {
		return false
	}
	gs := st.ensureGuardSummaries(st.fns)
	held := st.locksOf(gs, fn)[ins]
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
			if st.alwaysLocked(gs, fieldGuard{f, steps}) && (loads == 0 || st.onceIndex().storesNew(f, fa.X.Type())) {
				return true
			}
		}
		return false
	}, nil)
}

// alwaysLocked reports whether SAFE009 finds nothing when the mutex guards the field.
func (st *state) alwaysLocked(gs *guardState, g fieldGuard) bool {
	x := st.onceIndex()
	if ok, known := x.guards[g]; known {
		return ok
	}
	trial := &lockTrial{fieldGuard: g}
	asked := map[*ssa.Function]bool{}
	ask := func(fn *ssa.Function) {
		if asked[fn] || trial.failed {
			return
		}
		asked[fn] = true
		st.trial = trial
		st.checkGuardedFunc(gs, fn)
		st.trial = nil
	}
	for _, ins := range x.fields[g.f] {
		ask(ins.Parent())
	}
	for _, u := range x.structs {
		if hasField(u.t, g.f) {
			ask(u.ins.Parent())
		}
	}
	x.guards[g] = !trial.failed
	return !trial.failed
}

// hasField reports whether a value of type t has field f in it.
func hasField(t types.Type, f *types.Var) bool {
	switch u := t.Underlying().(type) {
	case *types.Struct:
		for g := range u.Fields() {
			if g.Origin() == f || hasField(g.Type(), f) {
				return true
			}
		}
	case *types.Array:
		return hasField(u.Elem(), f)
	}
	return false
}
