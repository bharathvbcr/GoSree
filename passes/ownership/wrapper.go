package ownership

import (
	"encoding/binary"
	"errors"
	"go/constant"
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/spawners"
	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// Functions that start a callback on a goroutine, and functions that wait for one.
//
//	func Safe(wg *sync.WaitGroup, f func()) { wg.Add(1); go func() { defer wg.Done(); f() }() }
//	func (s *Server) Go(f func())           { s.wg.Go(f) }
//	func (s *Server) Shutdown()             { s.wg.Wait() }
//
// A caller joins what it starts with one of them as it joins what it starts with WaitGroup.Go, if it is
// seen that Wait does not return before the callback has. What is needed for that depends on where the
// WaitGroup is:
//   - behind a parameter: every use of the parameter keeps the counter right (wgUses.balanced), and the
//     caller, which made the WaitGroup, sees every other use (syncObject);
//   - in an unexported field of the receiver or of another parameter: every use of the field in the package
//     that declares it keeps the counter right (wgFieldOK). No other package can name the field.
//
// An errgroup.Group counts for itself, so nothing is needed for a parameter of that type.
//
// All of this is read off the bodies, not from the summaries, so it can be asked while those are solved.

// startEffect says how a function starts its parameter callback on a goroutine.
type startEffect struct {
	callback int
	// repeated: the callback, which takes no arguments, may run at the same time as itself.
	repeated bool
	// sync is the parameter with the group whose Wait returns only after the callback has, or -1, and
	// field the field of it that is the group, or "" for the parameter itself.
	sync  int
	field string
}

// waitEffect says that a function returns only after Wait on parameter sync, or on field of it.
type waitEffect struct {
	sync  int
	field string
}

// wrapperEffects is what a function is known to start and to wait for.
type wrapperEffects struct {
	starts []startEffect
	waits  []waitEffect
}

func (w *wrapperEffects) start(callback int) (startEffect, bool) {
	if w != nil {
		for _, e := range w.starts {
			if e.callback == callback {
				return e, true
			}
		}
	}
	return startEffect{sync: -1}, false
}

func (w *wrapperEffects) waitsFor(i int, field string) bool {
	return w != nil && slices.Contains(w.waits, waitEffect{i, field})
}

// counts reports whether the function is known to leave the counter of the WaitGroup it is given as argument
// i as it found it, but for goroutines that still have to call Done.
func (w *wrapperEffects) counts(i int) bool {
	return w.waitsFor(i, "") || w != nil && slices.ContainsFunc(w.starts, func(e startEffect) bool { return e.sync == i && e.field == "" })
}

// wrapperOf returns the effects of fn, from its body or its fact, or nil.
func (st *state) wrapperOf(fn *ssa.Function) *wrapperEffects {
	if st == nil || fn == nil {
		return nil
	}
	fn = canonicalBodyFn(fn)
	if w, ok := st.wrappers[fn]; ok {
		return w
	}
	if st.wrappers == nil {
		st.wrappers = map[*ssa.Function]*wrapperEffects{}
	}
	st.wrappers[fn] = nil // while it is computed: a function that calls itself is not known to do either
	var w *wrapperEffects
	if len(fn.Blocks) > 0 {
		w = st.computeWrapper(fn)
	} else if obj, ok := fn.Object().(*types.Func); ok && st.pass != nil && st.pass.ImportObjectFact != nil {
		var f FuncFact
		if st.pass.ImportObjectFact(obj.Origin(), &f) && len(f.Starts)+len(f.Waits) > 0 {
			w = &wrapperEffects{f.Starts, f.Waits}
		}
	}
	st.wrappers[fn] = w
	return w
}

// place is where a value was found to come from: root itself, or the variable field of the struct that root
// points to.
type place struct {
	root  ssa.Value
	field *types.Var
}

// placeOf follows v back through variables that are set once, captures and at most one field selection.
func placeOf(v ssa.Value) place {
	var field *types.Var
	for {
		switch x := v.(type) {
		case *ssa.FieldAddr:
			if field != nil {
				return place{v, field}
			}
			field = x.X.Type().Underlying().(*types.Pointer).Elem().Underlying().(*types.Struct).Field(x.Field)
			v = x.X
		case *ssa.UnOp:
			if x.Op != token.MUL {
				return place{v, field}
			}
			set := setOnce(boundValue(x.X))
			if set == nil {
				return place{v, field}
			}
			v = set
		case *ssa.FreeVar:
			b := boundValue(x)
			if b == v {
				return place{v, field}
			}
			v = b
		default:
			return place{v, field}
		}
	}
}

// boundValue returns what a captured variable is bound to where its closure is made, or v.
func boundValue(v ssa.Value) ssa.Value {
	for {
		fv, ok := v.(*ssa.FreeVar)
		if !ok {
			return v
		}
		mc := makerOf(fv.Parent())
		if mc == nil {
			return v
		}
		v = mc.Bindings[slices.Index(fv.Parent().FreeVars, fv)]
	}
}

// makerOf returns the one instruction that makes closure fn, or nil.
func makerOf(fn *ssa.Function) *ssa.MakeClosure {
	if fn.Parent() == nil {
		return nil
	}
	var made *ssa.MakeClosure
	for _, b := range fn.Parent().Blocks {
		for _, ins := range b.Instrs {
			if mc, ok := ins.(*ssa.MakeClosure); ok && mc.Fn == fn {
				if made != nil {
					return nil
				}
				made = mc
			}
		}
	}
	return made
}

// setOnce returns the value of a local variable that is stored once, before anything else is done with it, and
// then only loaded, here or in closures; or nil.
func setOnce(cell ssa.Value) ssa.Value {
	a, ok := cell.(*ssa.Alloc)
	if !ok {
		return nil
	}
	var store *ssa.Store
	var loadedOnly func(v ssa.Value) bool
	loadedOnly = func(v ssa.Value) bool {
		for _, r := range *v.Referrers() {
			switch r := r.(type) {
			case *ssa.DebugRef:
			case *ssa.UnOp:
				if r.Op != token.MUL {
					return false
				}
			case *ssa.Store:
				if r.Addr != a || r.Val == a || store != nil {
					return false
				}
				store = r
			case *ssa.MakeClosure:
				for i, b := range r.Bindings {
					if b == v && !loadedOnly(r.Fn.(*ssa.Function).FreeVars[i]) {
						return false
					}
				}
			default:
				return false
			}
		}
		return true
	}
	if !loadedOnly(a) || store == nil {
		return nil
	}
	for _, r := range *a.Referrers() {
		if _, dbg := r.(*ssa.DebugRef); !dbg && r != store && !ssautil.Dominates(store, r) {
			return nil
		}
	}
	return store.Val
}

// family calls visit for every instruction of fn and of the function literals in it.
func family(fn *ssa.Function, visit func(*ssa.Function, ssa.Instruction)) {
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			visit(fn, ins)
		}
	}
	for _, anon := range fn.AnonFuncs {
		family(anon, visit)
	}
}

// wgUses is what a function and its function literals do with one WaitGroup.
type wgUses struct {
	fn    *ssa.Function
	adds  []*ssa.Call
	dones map[*ssa.Function][]ssa.Instruction
	waits []*ssa.Call
	// other: something else is done with it, so the counter may be anything.
	other bool
}

// usesOfWG collects the uses in fn of the values for which is holds, each a *sync.WaitGroup.
func (st *state) usesOfWG(fn *ssa.Function, is func(ssa.Value) bool) *wgUses {
	u := &wgUses{fn: fn, dones: map[*ssa.Function][]ssa.Instruction{}}
	family(fn, func(in *ssa.Function, ins ssa.Instruction) {
		for _, op := range ins.Operands(nil) {
			if *op == nil || !isWaitGroupPtr((*op).Type()) || !is(*op) {
				continue
			}
			switch ins := ins.(type) {
			case *ssa.DebugRef:
			case *ssa.MakeClosure: // the literal is looked at in its turn
				if makerOf(ins.Fn.(*ssa.Function)) != ins {
					u.other = true
				}
			case *ssa.Store:
				if ins.Val != *op || setOnce(ins.Addr) == nil {
					u.other = true
				}
			case ssa.CallInstruction:
				u.call(st, in, ins, *op)
			default:
				u.other = true
			}
		}
	})
	return u
}

func (u *wgUses) call(st *state, in *ssa.Function, ins ssa.CallInstruction, wg ssa.Value) {
	cc := ins.Common()
	callee := cc.StaticCallee()
	arg := slices.Index(cc.Args, wg)
	if callee == nil || arg < 0 || slices.Contains(cc.Args[arg+1:], wg) {
		u.other = true
		return
	}
	call, plain := ins.(*ssa.Call)
	_, started := ins.(*ssa.Go)
	name := ""
	if obj, ok := callee.Object().(*types.Func); ok {
		name = obj.FullName()
	}
	switch {
	case name == "(*sync.WaitGroup).Add" && plain && in == u.fn:
		u.adds = append(u.adds, call)
	case name == "(*sync.WaitGroup).Done" && in != u.fn:
		u.dones[in] = append(u.dones[in], ins)
	case name == "(*sync.WaitGroup).Wait":
		if plain && in == u.fn {
			u.waits = append(u.waits, call)
		}
	case name == "(*sync.WaitGroup).Go" && !started:
	case started:
		u.other = true
	default:
		w := st.wrapperOf(callee)
		if !w.counts(arg) {
			u.other = true
		} else if plain && in == u.fn && w.waitsFor(arg, "") {
			u.waits = append(u.waits, call)
		}
	}
}

// balanced reports whether each Done is one that an Add before it, by the same call of the function, was for:
// each Done is in a goroutine that is started once, and the Adds, which all come first, add up to the number
// of these goroutines. Then Wait on the group waits for each of them.
func (u *wgUses) balanced() bool {
	if u.other {
		return false
	}
	var starts []ssa.Instruction
	for in, dones := range u.dones {
		mc := makerOf(in)
		if in.Parent() != u.fn || mc == nil {
			return false
		}
		start := soleSpawn(mc, true)
		if start == nil {
			return false
		}
		if sp, _ := spawnOf(start); sp.Repeated {
			return false
		}
		for _, d := range dones {
			after := ssautil.ReachableAfter(d)
			if slices.ContainsFunc(dones, after) {
				return false
			}
		}
		starts = append(starts, start)
	}
	sum := int64(0)
	for _, a := range u.adds {
		c, ok := a.Call.Args[1].(*ssa.Const)
		if !ok || c.Value == nil || c.Value.Kind() != constant.Int || c.Int64() <= 0 || ssautil.ReachableAfter(a)(a) {
			return false
		}
		for _, s := range starts {
			if !ssautil.Dominates(a, s) {
				return false
			}
		}
		sum += c.Int64()
	}
	return sum == int64(len(starts))
}

// wgFieldOK reports whether field, an unexported WaitGroup of a struct, has the
// right count whatever is called: nothing in the package copies or sets the struct as a whole, and each
// function keeps the counter right by itself.
func (st *state) wgFieldOK(field *types.Var) bool {
	if ok, known := st.wgFields[field]; known {
		return ok
	}
	if st.wgFields == nil {
		st.wgFields = map[*types.Var]bool{}
	}
	st.wgFields[field] = false // while it is computed
	if field.Pkg() != st.pass.Pkg {
		// The package that declares it found the count right. This one can only set the whole struct.
		st.wgFields[field] = !slices.ContainsFunc(sourceFuncs(st.ssa), func(fn *ssa.Function) bool { return setsWhole(fn, field) })
		return st.wgFields[field]
	}
	if field.Exported() || field.Origin() != field || !isWaitGroupPtr(types.NewPointer(field.Type())) {
		return false
	}
	for _, fn := range sourceFuncs(st.ssa) {
		if fn.Parent() != nil && fn.Parent() != st.ssa.Pkg.Func("init") {
			continue
		}
		if setsWhole(fn, field) {
			return false
		}
		roots := map[ssa.Value]bool{}
		u := st.usesOfWG(fn, func(v ssa.Value) bool {
			p := placeOf(v)
			if p.field != field {
				return false
			}
			roots[p.root] = true
			return true
		})
		if !u.balanced() || (len(u.adds) > 0 && len(roots) != 1) {
			return false
		}
	}
	st.wgFields[field] = true
	return true
}

// setsWhole reports whether fn may copy or overwrite a struct with field in it, other than to fill a new
// variable.
func setsWhole(fn *ssa.Function, field *types.Var) bool {
	found := false
	has := func(t types.Type) bool { return holdsField(t, field) }
	family(fn, func(_ *ssa.Function, ins ssa.Instruction) {
		switch ins := ins.(type) {
		case *ssa.UnOp:
			found = found || ins.Op == token.MUL && has(ins.Type())
		case *ssa.Store:
			if !has(ins.Val.Type()) {
				return
			}
			a, ok := ins.Addr.(*ssa.Alloc)
			if !ok {
				found = true
				return
			}
			for _, r := range *a.Referrers() {
				if _, dbg := r.(*ssa.DebugRef); !dbg && r != ins && !ssautil.Dominates(ins, r) {
					found = true
				}
			}
		}
	})
	return found
}

// holdsField reports whether a value of type t has field in it, not behind a pointer.
func holdsField(t types.Type, field *types.Var) bool {
	switch t := t.Underlying().(type) {
	case *types.Struct:
		for f := range t.Fields() {
			if f == field || holdsField(f.Type(), field) {
				return true
			}
		}
	case *types.Array:
		return holdsField(t.Elem(), field)
	}
	return false
}

// startSite is a place in a function where a callback it is given gets to run on another goroutine.
type startSite struct {
	ins      ssa.Instruction
	repeated bool
	// in is the function literal started, which makes calls of the callback; nil if the callback itself is
	// started.
	in    *ssa.Function
	calls []ssa.Instruction
	// group is what waits for the goroutine, if its start says so.
	group place
}

func (st *state) computeWrapper(fn *ssa.Function) *wrapperEffects {
	w := &wrapperEffects{}
	param := func(v ssa.Value) int {
		p, ok := v.(*ssa.Parameter)
		if !ok {
			return -1
		}
		return slices.Index(fn.Params, p)
	}
	// group returns the parameter and field that p is, if the counter of that group can be relied on.
	group := func(p place) (int, string, bool) {
		i := param(p.root)
		if i < 0 {
			return -1, "", false
		}
		if p.field != nil {
			return i, p.field.Name(), st.wgFieldOK(p.field)
		}
		if isErrgroupPtr(p.root.Type()) {
			return i, "", true
		}
		return i, "", isWaitGroupPtr(p.root.Type()) &&
			st.usesOfWG(fn, func(v ssa.Value) bool { return placeOf(v) == p }).balanced()
	}

	for i, p := range fn.Params {
		sig, ok := p.Type().Underlying().(*types.Signature)
		if !ok {
			continue
		}
		sites, all := st.startSites(fn, p)
		if len(sites) == 0 {
			continue
		}
		e := startEffect{callback: i, sync: -1}
		e.repeated = sig.Params().Len() == 0 && runsWithItself(fn, sites)
		if all && !e.repeated {
			for k, s := range sites {
				j, field, ok := -1, "", false
				if s.group.root != nil {
					j, field, ok = group(s.group)
				} else if s.in != nil {
					j, field, ok = st.doneAfter(s, group)
				}
				if !ok || (k > 0 && (j != e.sync || field != e.field)) {
					e.sync, e.field = -1, ""
					break
				}
				e.sync, e.field = j, field
			}
		}
		if e.repeated || e.sync >= 0 {
			w.starts = append(w.starts, e)
		}
	}

	if !mayRecover(fn) {
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				c, ok := ins.(ssa.CallInstruction)
				if _, started := ins.(*ssa.Go); !ok || started || !beforeEveryReturn(fn, ins) {
					continue
				}
				for _, p := range st.waitedBy(c) {
					if i, field, ok := group(p); ok && !w.waitsFor(i, field) {
						w.waits = append(w.waits, waitEffect{i, field})
					}
				}
			}
		}
	}
	if len(w.starts)+len(w.waits) == 0 {
		return nil
	}
	return w
}

// waitedBy returns the groups that call c waits for.
func (st *state) waitedBy(c ssa.CallInstruction) []place {
	cc := c.Common()
	callee := cc.StaticCallee()
	if callee == nil || len(cc.Args) == 0 {
		return nil
	}
	if obj, ok := callee.Object().(*types.Func); ok {
		switch obj.FullName() {
		case "(*sync.WaitGroup).Wait", "(*golang.org/x/sync/errgroup.Group).Wait":
			return []place{placeOf(cc.Args[0])}
		}
	}
	w := st.wrapperOf(callee)
	if w == nil {
		return nil
	}
	var out []place
	for _, e := range w.waits {
		if p, ok := groupArg(cc, callee, e.sync, e.field); ok {
			out = append(out, p)
		}
	}
	return out
}

// groupArg returns the group that field, or "", of argument i of a call of callee is.
func groupArg(cc *ssa.CallCommon, callee *ssa.Function, i int, field string) (place, bool) {
	if i < 0 || i >= len(cc.Args) {
		return place{}, false
	}
	p := placeOf(cc.Args[i])
	if field == "" {
		return p, true
	}
	if p.field != nil {
		return place{}, false
	}
	ptr, ok := cc.Args[i].Type().Underlying().(*types.Pointer)
	if !ok {
		return place{}, false
	}
	s, ok := ptr.Elem().Underlying().(*types.Struct)
	if !ok {
		return place{}, false
	}
	for f := range s.Fields() {
		if f.Name() == field {
			p.field = f
			return p, true
		}
	}
	return place{}, false
}

// startSites returns where fn starts its parameter p on a goroutine, directly or by calling it there. all
// reports whether nothing else is done with p.
func (st *state) startSites(fn *ssa.Function, p *ssa.Parameter) (sites []startSite, all bool) {
	all = true
	byLiteral := map[*ssa.Function]int{}
	is := func(v ssa.Value) bool {
		_, ok := v.Type().Underlying().(*types.Signature)
		return ok && placeOf(v) == place{root: p}
	}
	family(fn, func(in *ssa.Function, ins ssa.Instruction) {
		for _, op := range ins.Operands(nil) {
			if *op == nil || !is(*op) {
				continue
			}
			switch x := ins.(type) {
			case *ssa.DebugRef, *ssa.BinOp:
				continue
			case *ssa.MakeClosure:
				all = all && makerOf(x.Fn.(*ssa.Function)) == x
				continue
			case *ssa.Store:
				all = all && x.Val == *op && setOnce(x.Addr) != nil
				continue
			case ssa.CallInstruction:
				if in == fn {
					if s, ok := st.startAt(ins, *op); ok {
						sites = append(sites, s)
						continue
					}
				} else if _, isGo := ins.(*ssa.Go); !isGo && x.Common().Value == *op && in.Parent() == fn {
					if i, ok := byLiteral[in]; ok {
						sites[i].calls = append(sites[i].calls, ins)
						continue
					}
					if mc := makerOf(in); mc != nil {
						if s, ok := st.soleStart(mc); ok {
							s.in, s.calls = in, []ssa.Instruction{ins}
							byLiteral[in] = len(sites)
							sites = append(sites, s)
							continue
						}
					}
				}
			}
			all = false
		}
	})
	return sites, all
}

// soleStart returns the start of mc on a goroutine, if that is all that is done with it.
func (st *state) soleStart(mc *ssa.MakeClosure) (startSite, bool) {
	var start ssa.Instruction
	for _, r := range *mc.Referrers() {
		if _, dbg := r.(*ssa.DebugRef); dbg {
			continue
		}
		if start != nil {
			return startSite{}, false
		}
		start = r
	}
	if start == nil {
		return startSite{}, false
	}
	return st.startAt(start, mc)
}

// startAt describes ins as the start of f, a function value it is given or runs, on a goroutine.
func (st *state) startAt(ins ssa.Instruction, f ssa.Value) (startSite, bool) {
	s := startSite{ins: ins}
	if sp, ok := spawnOf(ins); ok {
		if sp.fn != f || usedAsArg(ins, f, sp.arg) {
			return s, false
		}
		s.repeated = sp.Repeated
		if recv := sp.receiver(); recv != nil {
			s.group = placeOf(recv)
		}
		return s, true
	}
	c, ok := ins.(*ssa.Call)
	if !ok || c.Call.StaticCallee() == nil {
		return s, false
	}
	i := slices.Index(c.Call.Args, f)
	if i < 0 || usedAsArg(ins, f, i) {
		return s, false
	}
	callee := c.Call.StaticCallee()
	e, ok := st.wrapperOf(callee).start(i)
	if !ok {
		return s, false
	}
	s.repeated = e.repeated
	if e.sync >= 0 {
		s.group, _ = groupArg(&c.Call, callee, e.sync, e.field)
	}
	return s, true
}

// doneAfter returns the group whose Done the literal started at s calls when it is through with the callback.
func (st *state) doneAfter(s startSite, group func(place) (int, string, bool)) (int, string, bool) {
	dones := map[place][]ssa.Instruction{}
	var order []place
	for _, b := range s.in.Blocks {
		for _, ins := range b.Instrs {
			ci, ok := ins.(ssa.CallInstruction)
			if !ok || ci.Common().StaticCallee() == nil || len(ci.Common().Args) == 0 {
				continue
			}
			if obj, ok := ci.Common().StaticCallee().Object().(*types.Func); ok && obj.FullName() == "(*sync.WaitGroup).Done" {
				p := placeOf(ci.Common().Args[0])
				if len(dones[p]) == 0 {
					order = append(order, p)
				}
				dones[p] = append(dones[p], ins)
			}
		}
	}
	var defers []*ssa.Defer
	for _, c := range s.calls {
		if d, ok := c.(*ssa.Defer); ok {
			defers = append(defers, d)
		}
	}
	for _, p := range order {
		if releasedClean(dones[p], s.calls, defers) {
			if i, field, ok := group(p); ok {
				return i, field, true
			}
		}
	}
	return -1, "", false
}

// runsWithItself reports whether two goroutines that fn starts at sites may run the callback at the same time.
// Not where something in between may wait for the first, or where the goroutine itself waits for its turn.
func runsWithItself(fn *ssa.Function, sites []startSite) bool {
	waits := func(ins ssa.Instruction) bool {
		return mayWait(ins, ins.Parent(), -1, map[*ssa.Function]bool{ins.Parent(): true}) || isLock(ins)
	}
	free := sites[:0:0]
	for _, s := range sites {
		if s.in != nil {
			waiting := false
			for _, b := range s.in.Blocks {
				for _, ins := range b.Instrs {
					if waits(ins) && !slices.Contains(s.calls, ins) && slices.ContainsFunc(s.calls, ssautil.ReachableAfter(ins)) {
						waiting = true
					}
				}
			}
			if waiting {
				continue
			}
		}
		if s.repeated {
			return true
		}
		free = append(free, s)
	}
	for _, s := range free {
		seen := map[*ssa.BasicBlock]bool{}
		var from func(b *ssa.BasicBlock, i int) bool
		from = func(b *ssa.BasicBlock, i int) bool {
			for _, ins := range b.Instrs[i:] {
				if slices.ContainsFunc(free, func(o startSite) bool { return o.ins == ins }) {
					return true
				}
				if waits(ins) {
					return false
				}
			}
			for _, succ := range b.Succs {
				if !seen[succ] {
					seen[succ] = true
					if from(succ, 0) {
						return true
					}
				}
			}
			return false
		}
		if from(s.ins.Block(), slices.Index(s.ins.Block().Instrs, s.ins)+1) {
			return true
		}
	}
	return false
}

func isLock(ins ssa.Instruction) bool {
	c, ok := ins.(*ssa.Call)
	if !ok {
		return false
	}
	if c.Call.IsInvoke() {
		return c.Call.Method.Name() == "Lock"
	}
	callee := c.Call.StaticCallee()
	return callee != nil && callee.Name() == "Lock"
}

// takesTurns reports whether f, a callback, or a function it calls may take a lock, use a channel or a
// sync.Once. Two runs of f at the same time may then take turns, which the check of handlers does not see.
func (st *state) takesTurns(f ssa.Value) bool {
	seen := map[*ssa.Function]bool{}
	var in func(fn *ssa.Function) bool
	in = func(fn *ssa.Function) bool {
		fn = canonicalBodyFn(fn)
		if seen[fn] {
			return false
		}
		seen[fn] = true
		if len(fn.Blocks) == 0 {
			return !isStdlibFunc(fn)
		}
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				if isLock(ins) {
					return true
				}
				switch x := ins.(type) {
				case *ssa.Send, *ssa.Select:
					return true
				case *ssa.UnOp:
					if x.Op == token.ARROW {
						return true
					}
				}
				ci, ok := ins.(ssa.CallInstruction)
				if !ok {
					continue
				}
				if callee := ci.Common().StaticCallee(); callee != nil && callee.Pkg != nil && callee.Pkg.Pkg.Path() == "sync" && !isGroupMethod(callee) {
					return true
				}
				if _, builtin := ci.Common().Value.(*ssa.Builtin); builtin {
					continue
				}
				if callee := ci.Common().StaticCallee(); callee == nil || in(callee) {
					return true
				}
			}
		}
		return false
	}
	fn := spawnedFunc(st.ssa.Pkg.Prog, f, "")
	return fn == nil || in(fn)
}

// mayRecover reports whether fn defers something that may recover, so that fn may return from anywhere.
func mayRecover(fn *ssa.Function) bool {
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			if d, ok := ins.(*ssa.Defer); ok {
				if callee := d.Call.StaticCallee(); callee == nil || !isStdlibFunc(callee) {
					return true
				}
			}
		}
	}
	return false
}

func beforeEveryReturn(fn *ssa.Function, ins ssa.Instruction) bool {
	returns := false
	for _, b := range fn.Blocks {
		if len(b.Instrs) == 0 || b == fn.Recover {
			continue
		}
		if r, ok := lastInstr(b).(*ssa.Return); ok {
			if !ssautil.Dominates(ins, r) {
				return false
			}
			returns = true
		}
	}
	return returns
}

func isErrgroupPtr(t types.Type) bool {
	p, ok := types.Unalias(t).(*types.Pointer)
	if !ok {
		return false
	}
	n, ok := types.Unalias(p.Elem()).(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == "golang.org/x/sync/errgroup" && n.Obj().Name() == "Group"
}

// wrapperJoins returns the calls in fn that return only after the callback that sp starts through a function
// with effect e has returned.
func (st *state) wrapperJoins(fn *ssa.Function, sp spawnSite, e startEffect) []ssa.Instruction {
	start, ok := sp.ins.(*ssa.Call)
	if !ok || e.sync < 0 {
		return nil
	}
	group, ok := groupArg(&start.Call, start.Call.StaticCallee(), e.sync, e.field)
	if !ok {
		return nil
	}
	if group.field == nil && isWaitGroupPtr(group.root.Type()) {
		if so := syncObject(st, fn, group.root); so != nil {
			return so.acquires
		}
		return nil
	}
	if group.field != nil && !st.wgFieldOK(group.field) {
		return nil
	}
	// The root of a loop's round is another one in the next: Wait on that waits only for a start before it
	// in the same round.
	again := false
	if ins, ok := group.root.(ssa.Instruction); ok {
		again = ssautil.ReachableAfter(ins)(ins)
	}
	var out []ssa.Instruction
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			c, ok := ins.(*ssa.Call)
			if ok && slices.Contains(st.waitedBy(c), group) && (!again || ssautil.Dominates(start, c)) {
				out = append(out, c)
			}
		}
	}
	return out
}

// isGroupMethod reports whether fn is a method of sync.WaitGroup or errgroup.Group.
func isGroupMethod(fn *ssa.Function) bool {
	if fn == nil || fn.Signature.Recv() == nil { // a function without a body has no Params
		return false
	}
	recv := fn.Signature.Recv().Type()
	return isWaitGroupPtr(recv) || isErrgroupPtr(recv)
}

// wrapperSite returns the start, through a function that is known to start it, of f at ins.
func (st *state) wrapperSite(ins ssa.Instruction, f ssa.Value) (spawnSite, startEffect, bool) {
	c, ok := ins.(*ssa.Call)
	if !ok || c.Call.StaticCallee() == nil {
		return spawnSite{}, startEffect{}, false
	}
	i := slices.Index(c.Call.Args, f)
	e, ok := st.wrapperOf(c.Call.StaticCallee()).start(i)
	if !ok {
		return spawnSite{}, startEffect{}, false
	}
	return spawnSite{
		ins: ins, fn: f, rawFn: f, arg: i, via: calleeName(c.Call.StaticCallee()),
		again: e.repeated, Spec: spawners.Spec{CallbackArg: i, Repeated: e.repeated},
	}, e, true
}

func appendStarts(buf []byte, starts []startEffect) []byte {
	buf = binary.AppendUvarint(buf, uint64(len(starts)))
	for _, e := range starts {
		buf = binary.AppendUvarint(buf, uint64(e.callback))
		again := uint64(0)
		if e.repeated {
			again = 1
		}
		buf = binary.AppendUvarint(buf, again)
		buf = binary.AppendUvarint(buf, uint64(e.sync+1))
		buf = appendText(buf, e.field)
	}
	return buf
}

func appendWaits(buf []byte, waits []waitEffect) []byte {
	buf = binary.AppendUvarint(buf, uint64(len(waits)))
	for _, e := range waits {
		buf = appendText(binary.AppendUvarint(buf, uint64(e.sync)), e.field)
	}
	return buf
}

func appendText(buf []byte, s string) []byte {
	return append(binary.AppendUvarint(buf, uint64(len(s))), s...)
}

// effectReader reads what appendStarts and appendWaits wrote.
type effectReader struct {
	data []byte
	bad  bool
}

func (r *effectReader) number(limit uint64) int {
	v, n := binary.Uvarint(r.data)
	if n <= 0 || v > limit {
		r.bad, r.data = true, nil
		return 0
	}
	r.data = r.data[n:]
	return int(v)
}

func (r *effectReader) text() string {
	n := r.number(uint64(len(r.data)))
	if n > len(r.data) {
		r.bad = true
		return ""
	}
	s := string(r.data[:n])
	r.data = r.data[n:]
	return s
}

func readStarts(data []byte) ([]startEffect, []byte, error) {
	r := &effectReader{data: data}
	out := make([]startEffect, r.number(uint64(len(data)/4)))
	for i := range out {
		out[i] = startEffect{callback: r.number(1 << 20), repeated: r.number(1) == 1, sync: r.number(1<<20) - 1, field: r.text()}
	}
	if r.bad || len(out) == 0 {
		return nil, nil, errors.New("corrupt FuncFact starts")
	}
	return out, r.data, nil
}

func readWaits(data []byte) ([]waitEffect, []byte, error) {
	r := &effectReader{data: data}
	out := make([]waitEffect, r.number(uint64(len(data)/2)))
	for i := range out {
		out[i] = waitEffect{sync: r.number(1 << 20), field: r.text()}
	}
	if r.bad || len(out) == 0 {
		return nil, nil, errors.New("corrupt FuncFact waits")
	}
	return out, r.data, nil
}
