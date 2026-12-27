package ownership

import (
	"fmt"
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// What a helper of another package hands to a function that starts a goroutine with it has moved at the call of the
// helper (CallForwards): lib.Apply(start, p) is judged as start(p) is, and a later use of p is reported. Where the
// function that is given is one of this package, its body says more than that p moves. Six rules use it. Each says of a
// path, or of a use, that there is no race:
//
//   - The error: start(p) returned an error, and it does that only before it starts the goroutine, and the helper
//     returns an error only if start did (CallForwardRule.Fails). So the branch where the helper's is not nil is none.
//   - The condition: the call is made only if b holds, and b is a value that does not change. So the branch where it
//     does not hold is none.
//   - The wait: the goroutine is counted by a WaitGroup, and Wait is called on the same one.
//   - The part: the goroutine uses fields of p, and this is another one, or neither stores.
//   - The turn: p is the element at i of a loop over i, and this is the element of the next turn.
//   - The copy: p is only put in a local slice, and that is used after the wait.
//
// All other uses stay reported, though some of them are free of races for a reason that these rules do not know, such as
// two conditions that depend on each other.

// startOf is where a function starts a goroutine that uses its parameter.
type startOf struct {
	ins ssa.Instruction // the go statement, or the call of WaitGroup.Go
	fn  *ssa.Function   // what runs on the goroutine
	// groups are the WaitGroups whose Wait returns only after fn is through with the parameter, as the caller sees
	// them.
	groups []place
}

// forwardedMove is what is known of the goroutines that a helper's argument is moved to.
type forwardedMove struct {
	call   *ssa.Call
	starts []startOf
	// sites are where the functions that are given start them, or call what does.
	sites []ssa.Instruction
	// failsFirst: if the call returned an error, no goroutine was started.
	failsFirst bool
	// uses are the parts of the argument that the goroutines use, if usesKnown.
	uses      []touch
	usesKnown bool
}

// forwardedMove describes t, if it is made by a call of a helper of another package that hands argument t.index on to
// functions of which every one is known and has its body here, and does nothing else with it that would move it.
func (st *state) forwardedMove(g *graph, t transfer) *forwardedMove {
	call, ok := t.instr.(*ssa.Call)
	if !ok || !t.byHelper || t.index < 0 || call.Call.IsInvoke() {
		return nil
	}
	callee := canonicalBodyFn(call.Call.StaticCallee())
	if callee == nil || len(callee.Blocks) > 0 || st.summary(callee).transferKind(t.index) != transferNone {
		return nil
	}
	m := &forwardedMove{call: call, failsFirst: true, usesKnown: true}
	args := call.Call.Args
	for _, r := range st.importedCallForwards(callee) {
		if r.ArgParam != t.index {
			continue
		}
		if r.MethodName != "" || r.TargetParam >= len(args) || st.summary(callee).spawns(r.TargetParam) {
			return nil
		}
		targets, all := st.calledFunctions(g.fnAt(call), args[r.TargetParam])
		if !all {
			return nil
		}
		for _, to := range targets {
			fn, slot := to.fn, r.Slot
			var bound ssa.Value // the receiver of a method value
			if method := methodBehind(fn); method != nil {
				if isBoundMethodWrapper(fn) {
					if to.mc == nil || len(to.mc.Bindings) != 1 {
						return nil
					}
					bound, slot = to.mc.Bindings[0], slot+1
				}
				fn = method
			}
			fn = canonicalBodyFn(fn)
			if len(fn.Blocks) == 0 || slot >= len(fn.Params) || bound == nil && isMethodThunk(to.fn) && !types.Identical(fn.Params[0].Type(), to.fn.Params[0].Type()) {
				return nil // or a promoted method, that is called on a part of the argument
			}
			w := st.startsOf(fn, slot)
			if w == nil {
				return nil
			}
			for _, s := range w.starts {
				s.groups = mapPlaces(s.groups, fn, func(i int) ssa.Value {
					if i == 0 && bound != nil {
						return bound
					}
					return nil // an argument the helper makes up
				})
				m.starts = addStart(m.starts, s)
			}
			m.sites = append(m.sites, w.sites...)
			m.uses = appendNew(m.uses, w.uses)
			m.usesKnown = m.usesKnown && !w.lost
			// What a literal captured, or the receiver of a method value, may lead to the argument too.
			if to.mc != nil && slices.ContainsFunc(to.mc.Bindings, func(b ssa.Value) bool { return g.meets(b, t.v) }) {
				m.usesKnown = false
			}
			m.failsFirst = m.failsFirst && r.Fails && st.failsBeforeStart(fn, w.sites)
		}
	}
	if len(m.starts) == 0 {
		return nil
	}
	return m
}

// mapPlaces returns the places of fn as the function that calls it sees them, where arg says what fn is given. A place
// that the caller does not see is left out.
func mapPlaces(ps []place, fn *ssa.Function, arg func(int) ssa.Value) []place {
	var out []place
	for _, p := range ps {
		param, ok := p.root.(*ssa.Parameter)
		if !ok || param.Parent() != fn {
			out = append(out, p)
			continue
		}
		a := arg(slices.Index(fn.Params, param))
		if a == nil {
			continue
		}
		q := placeOf(a)
		if p.field != nil {
			if q.field != nil {
				continue
			}
			q.field = p.field
		}
		out = append(out, q)
	}
	return out
}

// startWalk finds the goroutines that a function starts with a parameter, and what they do with it.
type startWalk struct {
	st     *state
	starts []startOf
	sites  []ssa.Instruction // in the function itself: a start, or a call of what starts one
	uses   []touch
	lost   bool // the goroutines do something else with the parameter than uses says
}

// addStart adds s to starts. Of two calls that come to the same start only what holds for both is kept.
func addStart(starts []startOf, s startOf) []startOf {
	i := slices.IndexFunc(starts, func(o startOf) bool { return o.ins == s.ins })
	if i < 0 {
		return append(starts, s)
	}
	starts[i].groups = slices.DeleteFunc(slices.Clone(starts[i].groups), func(p place) bool { return !slices.Contains(s.groups, p) })
	return starts
}

// startsOf returns the goroutines that fn, which has a body, starts with its parameter slot, or nil if the parameter
// gets anywhere that is not followed.
func (st *state) startsOf(fn *ssa.Function, slot int) *startWalk {
	key := paramOf{fn, fn.Params[slot]}
	if w, known := st.startsCache[key]; known {
		return w
	}
	if st.startsCache == nil {
		st.startsCache = map[paramOf]*startWalk{}
	}
	st.startsCache[key] = nil // of a function that calls itself nothing is known
	if w := (&startWalk{st: st}); w.function(fn, slot) {
		st.startsCache[key] = w
	}
	return st.startsCache[key]
}

func (w *startWalk) function(fn *ssa.Function, slot int) bool {
	p := fn.Params[slot]
	g := w.st.graphOf(fn)
	n := g.val(p)
	if n == nil {
		return true
	}
	seen := map[ssa.Instruction]bool{}
	for c := range g.region(n) {
		for _, e := range c.Data {
			if e.kind != evEscape && e.kind != evTransfer || e.instr == nil || seen[e.instr] {
				continue
			}
			seen[e.instr] = true
			if e.kind == evEscape || e.instr.Parent() != fn || !w.start(g, fn, p, e.instr) {
				return false
			}
			w.sites = append(w.sites, e.instr)
		}
	}
	return true
}

// start looks at ins, which moves p or something joined with it.
func (w *startWalk) start(g *graph, fn *ssa.Function, p ssa.Value, ins ssa.Instruction) bool {
	c, ok := ins.(ssa.CallInstruction)
	if !ok {
		return false
	}
	if _, deferred := ins.(*ssa.Defer); deferred {
		return false
	}
	cc := c.Common()
	f, args := cc.Value, cc.Args
	var group []place
	_, started := ins.(*ssa.Go)
	if callee := cc.StaticCallee(); callee != nil && !started {
		if startsNow(callee) && len(args) == 2 {
			started, group, f, args = true, []place{placeOf(args[0])}, args[1], nil
		}
	}
	if !started {
		callee := canonicalBodyFn(cc.StaticCallee())
		if callee == nil || len(callee.Blocks) == 0 || cc.StaticCallee().Synthetic != "" {
			return false
		}
		found := false
		for i, a := range args {
			if i >= len(callee.Params) || valueOf(a) != p {
				if g.val(a) != nil && w.st.summary(callee).transferKind(i) != transferNone {
					return false
				}
				continue
			}
			in := w.st.startsOf(callee, i)
			if in == nil {
				return false
			}
			for _, s := range in.starts {
				s.groups = mapPlaces(s.groups, callee, func(i int) ssa.Value { return args[i] })
				w.starts = addStart(w.starts, s)
				found = true
			}
			w.uses, w.lost = appendNew(w.uses, in.uses), w.lost || in.lost
		}
		return found
	}
	body, mc := calledNow(f)
	if body == nil || len(body.Blocks) == 0 {
		return false
	}
	s := startOf{ins: ins, fn: body, groups: append(group, w.st.doneIn(fn, ins, body, mc)...)}
	w.starts = addStart(w.starts, s)
	ps := &partWalk{st: w.st, visited: map[visit]bool{}}
	if mc != nil {
		for i, b := range mc.Bindings {
			if !ps.captured(body.FreeVars[i], b, p) && g.meets(b, p) {
				ps.lost = true
			}
		}
	}
	for i, a := range args {
		if valueOf(a) == p && i < len(body.Params) {
			ps.pointer(body.Params[i], "")
		} else if g.meets(a, p) {
			ps.lost = true
		}
	}
	w.uses = appendNew(w.uses, ps.uses)
	w.lost = w.lost || ps.lost
	return true
}

// meets reports whether what v leads to and what w leads to is joined.
func (g *graph) meets(v, w ssa.Value) bool {
	a, b := g.val(v), g.val(w)
	if a == nil || b == nil {
		return false
	}
	of := g.region(b)
	for c := range g.region(a) {
		if of[c] {
			return true
		}
	}
	return false
}

// calledNow returns the function that f is, and the literal that makes it, if it captures something.
func calledNow(f ssa.Value) (*ssa.Function, *ssa.MakeClosure) {
	switch f := valueOf(f).(type) {
	case *ssa.Function:
		return canonicalBodyFn(f), nil
	case *ssa.MakeClosure:
		if fn := f.Fn.(*ssa.Function); !isBoundMethodWrapper(fn) {
			return fn, f
		}
	}
	return nil, nil
}

// doneIn returns the WaitGroups on which body, that ins in fn starts on a goroutine, calls Done when it is through with
// all it was given, and that count it: in a field that is always used so (wgFieldOK), or by an Add just before ins, which
// is the only start in fn.
func (st *state) doneIn(fn *ssa.Function, ins ssa.Instruction, body *ssa.Function, mc *ssa.MakeClosure) []place {
	dones := map[place][]ssa.Instruction{}
	var order []place
	ssautil.ForEachInstr(body, func(done ssa.Instruction) {
		c, ok := done.(ssa.CallInstruction)
		if !ok || c.Common().StaticCallee() == nil {
			return
		}
		if obj, ok := c.Common().StaticCallee().Object().(*types.Func); ok && obj.FullName() == "(*sync.WaitGroup).Done" {
			p := placeOf(c.Common().Args[0])
			if (p.field == nil || !st.wgFieldOK(p.field)) && !countedAt(fn, ins, p) {
				return
			}
			if dones[p] == nil {
				order = append(order, p)
			}
			dones[p] = append(dones[p], done)
		}
	})
	if len(order) == 0 {
		return nil
	}
	g := st.graphOf(body)
	region := map[*node]bool{}
	add := func(v ssa.Value) {
		if n := g.val(v); n != nil {
			for c := range g.region(n) {
				region[c] = true
			}
		}
	}
	for _, p := range body.Params {
		add(p)
	}
	if mc != nil {
		for i, v := range body.FreeVars {
			if !isGroup(placeOf(mc.Bindings[i]).root.Type()) {
				add(v)
			}
		}
	}
	for c := range region {
		if slices.ContainsFunc(c.Data, func(e event) bool { return e.kind == evEscape || e.kind == evTransfer }) {
			return nil // it is handed on: Done does not say that all are through with it
		}
	}
	accesses, defers, ok := g.accessesTo(region)
	if !ok {
		return nil
	}
	accesses = slices.DeleteFunc(accesses, func(ins ssa.Instruction) bool { return onlyGroups(ins) })
	defers = slices.DeleteFunc(defers, func(d *ssa.Defer) bool { return onlyGroups(d) })
	return slices.DeleteFunc(order, func(p place) bool { return !releasedClean(dones[p], accesses, defers) })
}

// countedAt reports whether fn adds one to the WaitGroup at p before each time that it comes to start, the only
// goroutine that it starts.
func countedAt(fn *ssa.Function, start ssa.Instruction, p place) bool {
	starts, adds := 0, 0
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		if _, ok := ins.(*ssa.Go); ok {
			starts++
		}
		c, ok := ins.(*ssa.Call)
		if !ok || c.Call.StaticCallee() == nil {
			return
		}
		if obj, ok := c.Call.StaticCallee().Object().(*types.Func); !ok || obj.FullName() != "(*sync.WaitGroup).Add" {
			return
		}
		by, ok := c.Call.Args[1].(*ssa.Const)
		if placeOf(c.Call.Args[0]) != p {
			return
		}
		again := ssautil.ReachableAfter(start)
		if ok && by.Int64() == 1 && ssautil.Dominates(ins, start) && again(start) == again(ins) {
			adds++
		} else {
			adds = -2 // something else is done with the count
		}
	})
	return starts == 1 && adds == 1
}

// onlyGroups reports whether ins is a method call of a WaitGroup, or finds one.
func onlyGroups(ins ssa.Instruction) bool {
	switch ins := ins.(type) {
	case ssa.CallInstruction:
		return isGroupMethod(ins.Common().StaticCallee())
	case *ssa.FieldAddr:
		return isGroup(ins.Type())
	}
	return false
}

// partWalk collects what is done with the memory at a pointer.
type partWalk struct {
	st      *state
	uses    []touch
	lost    bool
	visited map[visit]bool
}

type visit struct {
	v    ssa.Value
	path string
}

// captured looks at free, which is what a literal sees of b, if that is the pointer p or a variable that holds it.
func (w *partWalk) captured(free, b, p ssa.Value) bool {
	if valueOf(b) == p {
		w.pointer(free, "")
		return true
	}
	if set := setOnce(boundValue(b)); set != nil && valueOf(set) == p {
		w.variable(free)
		return true
	}
	return false
}

// variable looks at cell, a variable that is set once, to the pointer.
func (w *partWalk) variable(cell ssa.Value) {
	if w.visited[visit{cell, ""}] {
		return
	}
	w.visited[visit{cell, ""}] = true
	for _, r := range *cell.Referrers() {
		switch r := r.(type) {
		case *ssa.DebugRef:
		case *ssa.UnOp:
			w.pointer(r, "")
		case *ssa.MakeClosure:
			w.variable(r.Fn.(*ssa.Function).FreeVars[slices.Index(r.Bindings, cell)])
		case *ssa.Store:
			if r.Val == cell {
				w.lost = true
			}
		default:
			w.lost = true
		}
	}
}

// pointer looks at v, the address of the part at path, or a map.
func (w *partWalk) pointer(v ssa.Value, path string) {
	if w.visited[visit{v, path}] {
		return
	}
	w.visited[visit{v, path}] = true
	add := func(write bool) { w.uses = appendNew(w.uses, []touch{{path, write}}) }
	for _, r := range *v.Referrers() {
		if neverRuns(r.Block()) {
			continue
		}
		switch r := r.(type) {
		case *ssa.DebugRef, *ssa.BinOp:
			continue
		case *ssa.ChangeType:
			w.pointer(r, path)
			continue
		case *ssa.FieldAddr:
			w.pointer(r, path+fieldStep(r))
			continue
		case *ssa.IndexAddr:
			if _, array := v.Type().Underlying().(*types.Pointer); r.X == v && array {
				w.pointer(r, path+indexStep(r))
				continue
			}
		case *ssa.UnOp:
			if unusedLoad(r) {
				continue
			}
			if w.st.cls.Shareable(r.Type()) {
				add(false)
				continue
			}
		case *ssa.Store:
			if r.Val != v {
				if !storesItself(r) {
					add(true)
				}
				continue
			}
			if cell, ok := r.Addr.(*ssa.Alloc); ok && setOnce(cell) == v {
				if path == "" {
					w.variable(cell)
					continue
				}
			}
		case *ssa.MapUpdate:
			if r.Map == v && w.st.cls.Shareable(r.Key.Type()) && w.st.cls.Shareable(r.Value.Type()) {
				add(true)
				continue
			}
		case *ssa.Lookup:
			if m, ok := v.Type().Underlying().(*types.Map); ok && r.X == v && w.st.cls.Shareable(m.Elem()) {
				add(false)
				continue
			}
		case ssa.CallInstruction:
			callee := canonicalBodyFn(r.Common().StaticCallee())
			if callee != nil && len(callee.Blocks) > 0 && r.Common().StaticCallee().Synthetic == "" && r.Common().Value != v {
				for i, a := range r.Common().Args {
					if a == v && i < len(callee.Params) {
						inner := &partWalk{st: w.st, visited: w.visited}
						inner.pointer(callee.Params[i], path)
						w.uses, w.lost = appendNew(w.uses, inner.uses), w.lost || inner.lost
					}
				}
				continue
			}
		case *ssa.MakeClosure:
			if i := slices.Index(r.Bindings, v); i >= 0 {
				w.pointer(r.Fn.(*ssa.Function).FreeVars[i], path)
				continue
			}
		}
		w.lost = true
		return
	}
}

func fieldStep(x *ssa.FieldAddr) string { return fmt.Sprintf(".%d;", x.Field) }

// indexStep is the step to an element of an array, or "" if it may be any.
func indexStep(x *ssa.IndexAddr) string {
	if i, ok := x.Index.(*ssa.Const); ok {
		return fmt.Sprintf("[%d;", i.Int64())
	}
	return ""
}

// unusedLoad reports whether what load loads is not looked at: no code is made for that.
func unusedLoad(load *ssa.UnOp) bool {
	return !slices.ContainsFunc(*load.Referrers(), func(r ssa.Instruction) bool {
		_, dbg := r.(*ssa.DebugRef)
		return !dbg && !storesItself(r)
	})
}

// neverRuns reports whether b is behind a branch on a constant that never goes there.
func neverRuns(b *ssa.BasicBlock) bool {
	for ; b != nil && b.Idom() != nil; b = b.Idom() {
		d := b.Idom()
		if br, ok := lastInstr(d).(*ssa.If); ok && len(b.Preds) == 1 {
			if c, ok := br.Cond.(*ssa.Const); ok && d.Succs[0] != d.Succs[1] && b == d.Succs[boolSide(!constTrue(c))] {
				return true
			}
		}
	}
	return false
}

func constTrue(c *ssa.Const) bool { return c.Value != nil && c.Value.String() == "true" }

// boolSide is which successor of an If is taken where its condition holds, or does not.
func boolSide(holds bool) int {
	if holds {
		return 0
	}
	return 1
}

// pathRoot returns the variable or pointer that v is a part of by fields and constant indices.
func pathRoot(v ssa.Value) ssa.Value {
	for {
		v = valueOf(v)
		switch x := v.(type) {
		case *ssa.FieldAddr:
			v = x.X
		case *ssa.IndexAddr:
			if _, array := x.X.Type().Underlying().(*types.Pointer); indexStep(x) == "" || !array {
				return v
			}
			v = x.X
		default:
			return v
		}
	}
}

// failsBeforeStart reports whether fn returns no error once it has come to one of sites, which start a goroutine, but
// for one that a site itself returns and that says that it has started none.
func (st *state) failsBeforeStart(fn *ssa.Function, sites []ssa.Instruction) bool {
	for _, s := range sites {
		call, ok := s.(*ssa.Call)
		if ok && !startsNow(call.Call.StaticCallee()) {
			// The function called may return an error after the start.
			if err, has := errorOf(call); has {
				callee := canonicalBodyFn(call.Call.StaticCallee())
				for i := range callee.Params {
					if st.summary(callee).transferKind(i) != transferNone {
						if w := st.startsOf(callee, i); w == nil || !st.failsBeforeStart(callee, w.sites) {
							return false
						}
					}
				}
				if !errorsAreOf(fn, call, err, sites) {
					return false
				}
				continue
			}
		}
		if !errorsAreOf(fn, s, nil, sites) {
			return false
		}
	}
	return true
}

// errorsAreOf reports whether every error that fn returns after ins is err, that ins has returned, or made where err is
// known not to be nil. If err is nil there must be no error. None of others may come after ins, but where err is not nil.
func errorsAreOf(fn *ssa.Function, ins ssa.Instruction, err ssa.Value, others []ssa.Instruction) bool {
	res := fn.Signature.Results()
	type at struct {
		b    *ssa.BasicBlock
		none bool // err is nil
	}
	seen := map[at]bool{}
	fine := true
	var scan func(b *ssa.BasicBlock, from int, none bool)
	scan = func(b *ssa.BasicBlock, from int, none bool) {
		for _, x := range b.Instrs[from:] {
			if slices.Contains(others, x) {
				fine = false
				return
			}
			ret, ok := x.(*ssa.Return)
			if !ok {
				continue
			}
			for i, v := range ret.Results {
				if mayBeError(res.At(i).Type()) && !isErrOrNil(v, err, none) {
					fine = false
				}
			}
		}
		for i, next := range b.Succs {
			then := none
			if br, ok := lastInstr(b).(*ssa.If); ok && err != nil && b.Succs[0] != b.Succs[1] {
				if v, isNil, _ := nilSide(br); v == err {
					if next != isNil {
						continue // it failed
					}
					then = true
				}
			}
			if k := (at{next, then}); fine && !seen[k] {
				seen[k] = true
				scan(b.Succs[i], 0, then)
			}
		}
	}
	scan(ins.Block(), ssautil.IndexIn(ins)+1, err == nil)
	return fine
}

// isErrOrNil reports whether v is nil or err, which may be one of several values of a variable.
func isErrOrNil(v, err ssa.Value, none bool) bool {
	if c, ok := v.(*ssa.Const); ok {
		return c.IsNil()
	}
	if err != nil && v == err {
		return true
	}
	if phi, ok := v.(*ssa.Phi); ok {
		return !slices.ContainsFunc(phi.Edges, func(e ssa.Value) bool {
			_, again := e.(*ssa.Phi)
			return again || !isErrOrNil(e, err, none)
		})
	}
	return false
}

// failsWith reports whether fn, which hands argument r.ArgParam to r.TargetParam, returns an error only if that has
// returned one, which is then all that it was handed to.
func (st *state) failsWith(fn *ssa.Function, r CallForwardRule) (sure bool) {
	r.Sure, r.Fails = false, false
	key := forwardOf{fn, r}
	if known, ok := st.failsCache[key]; ok {
		return known
	}
	if st.failsCache == nil {
		st.failsCache = map[forwardOf]bool{}
	}
	st.failsCache[key] = false // while it is computed, for a function that calls itself
	defer func() { st.failsCache[key] = sure }()
	if len(fn.Blocks) == 0 || r.MethodName != "" || !slices.ContainsFunc(slices.Collect(results(fn)), mayBeError) {
		return false
	}
	is := func(v ssa.Value, i int) bool { return paramFlowIndex(v, fn) == i }
	var calls []ssa.Instruction
	sure = true
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		c, ok := ins.(ssa.CallInstruction)
		if !ok || c.Common().IsInvoke() {
			return
		}
		cc := c.Common()
		hands, fails := false, false
		if is(cc.Value, r.TargetParam) {
			hands, fails = r.Slot < len(cc.Args) && is(cc.Args[r.Slot], r.ArgParam), true
		} else if callee := cc.StaticCallee(); callee != nil {
			for _, in := range st.callForwardsOf(callee) {
				if in.TargetParam < len(cc.Args) && in.ArgParam < len(cc.Args) && in.Slot == r.Slot && in.MethodName == "" &&
					is(cc.Args[in.TargetParam], r.TargetParam) && is(cc.Args[in.ArgParam], r.ArgParam) {
					hands = true
					fails = in.Fails || st.failsWith(canonicalBodyFn(callee), in)
				}
			}
		}
		if hands {
			_, plain := ins.(*ssa.Call)
			sure = sure && plain && fails
			calls = append(calls, ins)
		}
	})
	if !sure || len(calls) == 0 {
		return false
	}
	return !slices.ContainsFunc(calls, func(c ssa.Instruction) bool {
		err, _ := errorOf(c.(*ssa.Call))
		return !errorsAreOf(fn, c, err, calls)
	})
}

type forwardOf struct {
	fn *ssa.Function
	r  CallForwardRule
}

// results are the types of what fn returns.
func results(fn *ssa.Function) func(func(types.Type) bool) {
	return func(yield func(types.Type) bool) {
		for v := range fn.Signature.Results().Variables() {
			if !yield(v.Type()) {
				return
			}
		}
	}
}

// known is a condition that holds, or not.
type known struct {
	cond  ssa.Value
	holds bool
}

// conditionOf returns the value that decides cond, and whether cond is its negation.
func conditionOf(cond ssa.Value) (ssa.Value, bool) {
	not := false
	for {
		cond = valueOf(cond)
		u, ok := cond.(*ssa.UnOp)
		if !ok || u.Op != token.NOT {
			return cond, not
		}
		cond, not = u.X, !not
	}
}

// conditionsAt returns the branches that were taken for ins to run.
func conditionsAt(ins ssa.Instruction) []known {
	var out []known
	for b := ins.Block(); b != nil && b.Idom() != nil; b = b.Idom() {
		d := b.Idom()
		br, ok := lastInstr(d).(*ssa.If)
		if !ok || len(b.Preds) != 1 || d.Succs[0] == d.Succs[1] {
			continue
		}
		cond, not := conditionOf(br.Cond)
		out = append(out, known{cond, (b == d.Succs[0]) != not})
	}
	return out
}

// forwardedJoins returns what ends the move t: the error, the condition and the wait.
func (st *state) forwardedJoins(g *graph, t transfer) joinSet {
	var out joinSet
	m := st.forwardedMove(g, t)
	if m == nil {
		return out
	}
	fn := g.fnAt(m.call)
	conds := conditionsAt(m.call)
	if len(m.sites) == 1 {
		conds = append(conds, conditionsAt(m.sites[0])...)
	}
	after := ssautil.ReachableAfter(m.call)
	// A value set again before the use is another one.
	conds = slices.DeleteFunc(conds, func(k known) bool {
		if p, ok := k.cond.(*ssa.Parameter); ok {
			return p.Parent() != fn
		}
		ins, ok := k.cond.(ssa.Instruction)
		return !ok || ins.Parent() != fn || after(ins)
	})
	var errs []ssa.Value
	if m.failsFirst {
		res := m.call.Call.Signature().Results()
		for i := range res.Len() {
			if !isErrorType(res.At(i).Type()) {
				continue
			}
			if res.Len() == 1 {
				errs = append(errs, m.call)
				for _, e := range failedEdges(m.call) {
					out.addEdge(e)
				}
			} else if e := extractOfResult(m.call, i); e != nil {
				errs = append(errs, e)
			}
		}
	}
	for _, b := range fn.Blocks {
		br, ok := lastInstr(b).(*ssa.If)
		if !ok || b.Succs[0] == b.Succs[1] {
			continue
		}
		if v, _, notNil := nilSide(br); v != nil && slices.Contains(errs, v) {
			out.addEdge(cfgEdge{b, notNil})
		}
		cond, not := conditionOf(br.Cond)
		if c, ok := cond.(*ssa.Const); ok {
			out.addEdge(cfgEdge{b, b.Succs[boolSide(constTrue(c) == not)]})
		}
		// errors.Is(err, nil) is err == nil.
		if c, ok := cond.(*ssa.Call); ok && isErrorsIs(c.Call.StaticCallee()) && slices.Contains(errs, c.Call.Args[0]) {
			if of, ok := c.Call.Args[1].(*ssa.Const); ok && of.IsNil() {
				out.addEdge(cfgEdge{b, b.Succs[boolSide(not)]})
			}
		}
		for _, k := range conds {
			if k.cond == cond {
				out.addEdge(cfgEdge{b, b.Succs[boolSide(k.holds == not)]})
			}
		}
	}
	for _, w := range st.waitsForAll(g, t, m) {
		out.addInstr(w)
	}
	return out
}

func isErrorsIs(fn *ssa.Function) bool {
	if fn == nil {
		return false
	}
	obj, ok := fn.Object().(*types.Func)
	return ok && obj.FullName() == "errors.Is"
}

// waitsForAll returns the instructions of fn that return only after every goroutine of m is through.
func (st *state) waitsForAll(g *graph, t transfer, m *forwardedMove) []ssa.Instruction {
	fn := g.fnAt(m.call)
	var groups []place
	for i, s := range m.starts {
		if i == 0 {
			groups = slices.Clone(s.groups)
		}
		groups = slices.DeleteFunc(groups, func(p place) bool { return !slices.Contains(s.groups, p) })
	}
	// What is made in a loop is another one in the next round.
	groups = slices.DeleteFunc(groups, func(p place) bool {
		ins, ok := p.root.(ssa.Instruction)
		return ok && ssautil.ReachableAfter(ins)(ins)
	})
	if len(groups) == 0 {
		return nil
	}
	waits := func(c ssa.CallInstruction) bool {
		in := func(p place) bool { return slices.Contains(groups, p) }
		return slices.ContainsFunc(st.waitedBy(c), in) || slices.ContainsFunc(st.waitedIn(g, t, c), in)
	}
	var out, deferred, exits []ssa.Instruction
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			switch ins := ins.(type) {
			case *ssa.Call:
				if waits(ins) {
					out = append(out, ins)
				}
			case *ssa.Defer:
				lit, _ := calledNow(ins.Call.Value)
				if waits(ins) || lit != nil && len(lit.Blocks) == 1 && slices.ContainsFunc(lit.Blocks[0].Instrs, func(in ssa.Instruction) bool {
					c, ok := in.(*ssa.Call)
					return ok && waits(c)
				}) {
					deferred = append(deferred, ins)
				}
			case *ssa.RunDefers:
				exits = append(exits, ins)
			}
		}
	}
	for _, e := range exits {
		if slices.ContainsFunc(deferred, func(d ssa.Instruction) bool { return ssautil.Dominates(d, e) }) {
			out = append(out, e)
		}
	}
	return out
}

// waitedIn returns the WaitGroups that the function called at c, one of this package, waits for before it returns. It
// is nil if the function is given what t moves, which it may use before it waits.
func (st *state) waitedIn(g *graph, t transfer, c ssa.CallInstruction) []place {
	cc := c.Common()
	callee := canonicalBodyFn(cc.StaticCallee())
	if callee == nil || len(callee.Blocks) == 0 || len(callee.FreeVars) > 0 || mayRecover(callee) {
		return nil
	}
	if slices.ContainsFunc(cc.Args, func(a ssa.Value) bool { return g.meets(a, t.v) }) {
		return nil
	}
	var out []place
	ssautil.ForEachInstr(callee, func(ins ssa.Instruction) {
		w, ok := ins.(*ssa.Call)
		if !ok || w.Call.StaticCallee() == nil || len(w.Call.Args) != 1 {
			return
		}
		if obj, ok := w.Call.StaticCallee().Object().(*types.Func); ok && obj.FullName() == "(*sync.WaitGroup).Wait" && beforeEveryReturn(callee, w) {
			out = append(out, placeOf(w.Call.Args[0]))
		}
	})
	return mapPlaces(out, callee, func(i int) ssa.Value { return cc.Args[i] })
}

// forwardedUses returns which uses of what t has moved are none that can race: the part, the turn and the copy. It is
// nil if nothing is known of that.
func (st *state) forwardedUses(g *graph, t transfer, joins joinSet) func(ssa.Instruction) bool {
	m := st.forwardedMove(g, t)
	if m == nil {
		return nil
	}
	uses := m.uses
	if !m.usesKnown {
		uses = []touch{{"", true}}
	}
	q := &quietUses{st: st, known: m.usesKnown, v: valueOf(t.v), seen: map[ssa.Value]bool{}}
	q.root = pathRoot(q.v)
	for _, v := range []ssa.Value{q.v, q.root} {
		q.linked = q.linked || v.Referrers() == nil || slices.ContainsFunc(*v.Referrers(), func(r ssa.Instruction) bool {
			s, ok := r.(*ssa.Store)
			if !ok || s.Val != v {
				return false
			}
			_, local := s.Addr.(*ssa.Alloc)
			at, element := s.Addr.(*ssa.IndexAddr)
			return !local && !element || element && !isLocalArray(at.X)
		})
	}
	prefix, ok := pathFrom(t.v, q.root)
	if !ok {
		return nil
	}
	for _, u := range uses {
		q.uses = append(q.uses, touch{prefix + u.path, u.write})
	}
	if len(joins.instrs) > 0 {
		q.joined = reachedFrom(m.call, func(ins ssa.Instruction) bool { return joins.instrs[ins] }, joins.edges)
	}
	turn := anotherTurn(m.call, q.v)
	return func(ins ssa.Instruction) bool {
		clear(q.seen)
		return turn(ins) || q.quiet(ins)
	}
}

func isLocalArray(v ssa.Value) bool {
	_, ok := v.(*ssa.Alloc)
	return ok
}

type quietUses struct {
	st   *state
	v    ssa.Value // the argument
	root ssa.Value // what it is a part of
	uses []touch   // of the goroutines, from root
	// known: the goroutines reach nothing by the pointers that are in the memory at root.
	known bool
	// linked: the argument is stored in memory, so another part may lead back to it.
	linked bool
	// joined is what runs after the call and before a wait, or nil if there is none.
	joined map[ssa.Instruction]bool
	seen   map[ssa.Value]bool
}

func (q *quietUses) conflicts(a touch) bool { return slices.ContainsFunc(q.uses, a.conflicts) }

func (q *quietUses) all(v ssa.Value) bool {
	if q.seen[v] {
		return true
	}
	q.seen[v] = true
	return !slices.ContainsFunc(*v.Referrers(), func(r ssa.Instruction) bool { return !q.quiet(r) })
}

// quiet reports whether ins, and all that is done with an address that it finds, leaves alone what the goroutines use.
func (q *quietUses) quiet(ins ssa.Instruction) bool {
	switch ins := ins.(type) {
	case *ssa.DebugRef:
		return true
	case *ssa.BinOp:
		// Two pointers, or one and nil, are compared.
		return ins.Op == token.EQL || ins.Op == token.NEQ
	case *ssa.ChangeType:
		return valueOf(ins) == q.root && q.all(ins)
	case *ssa.FieldAddr, *ssa.IndexAddr:
		v := ins.(ssa.Value)
		path, ok := pathFrom(v, q.root)
		if !ok {
			return false
		}
		// What is found in another part leads to memory that the goroutines do not reach.
		part := v.Type().Underlying().(*types.Pointer).Elem()
		return !q.conflicts(touch{path, true}) && (q.known && !q.linked || q.st.cls.Shareable(part)) || q.all(v)
	case *ssa.UnOp:
		if ins.Op != token.MUL {
			return false
		}
		if valueOf(ins) == q.root {
			return q.all(ins)
		}
		a, ok := q.access(ins)
		return ok && !q.conflicts(a) && (unusedLoad(ins) || q.st.cls.Shareable(ins.Type())) || unusedLoad(ins)
	case *ssa.Store:
		if valueOf(ins.Val) == q.v {
			if q.joined == nil {
				return false
			}
			if to, ok := ins.Addr.(*ssa.IndexAddr); ok {
				array, ok := to.X.(*ssa.Alloc)
				return ok && q.keptLocal(array, ins)
			}
			local, ok := ins.Addr.(*ssa.Alloc)
			return ok && !local.Heap && q.keptLocal(local, ins)
		}
		if storesItself(ins) {
			return true
		}
		a, ok := q.access(ins)
		return ok && !q.conflicts(a) && q.st.cls.Shareable(ins.Val.Type())
	case *ssa.Slice:
		return q.known && q.joined != nil && q.ofPointers(ins) && q.keptLocal(ins, nil)
	case *ssa.Call:
		if b, ok := ins.Call.Value.(*ssa.Builtin); ok {
			_, slice := ins.Call.Args[0].Type().Underlying().(*types.Slice)
			if slice && (b.Name() == "len" || b.Name() == "cap") {
				return true
			}
			return b.Name() == "append" && q.known && q.joined != nil && q.ofPointers(ins) && q.keptLocal(ins, nil)
		}
		callee := canonicalBodyFn(ins.Call.StaticCallee())
		if callee == nil || len(callee.Blocks) == 0 || ins.Call.StaticCallee().Synthetic != "" || len(callee.FreeVars) > 0 {
			return false
		}
		w := &partWalk{st: q.st, visited: map[visit]bool{}}
		for i, a := range ins.Call.Args {
			if q.st.cls.Shareable(a.Type()) {
				continue
			}
			path, ok := pathFrom(a, q.root)
			if !ok || i >= len(callee.Params) {
				return false
			}
			w.pointer(callee.Params[i], path)
		}
		return !w.lost && !slices.ContainsFunc(w.uses, q.conflicts) && !slices.ContainsFunc(slices.Collect(results(callee)), func(t types.Type) bool { return !q.st.cls.Shareable(t) })
	}
	return false
}

func (q *quietUses) access(ins ssa.Instruction) (touch, bool) { return accessAt(ins, q.root) }

// keptLocal reports whether v, a local variable, an array for a call or a slice made from one, which holds the argument,
// is only appended to, measured and copied before the wait. store puts the argument there.
func (q *quietUses) keptLocal(v ssa.Value, store ssa.Instruction) bool {
	seen := map[ssa.Value]bool{}
	var holds func(v ssa.Value) bool
	holds = func(v ssa.Value) bool {
		if seen[v] {
			return true
		}
		seen[v] = true
		return !slices.ContainsFunc(*v.Referrers(), func(r ssa.Instruction) bool {
			if !q.joined[r] || r == store {
				return false
			}
			switch r := r.(type) {
			case *ssa.DebugRef:
				return false
			case *ssa.Store:
				return r.Addr != v
			case *ssa.IndexAddr:
				return slices.ContainsFunc(*r.Referrers(), func(x ssa.Instruction) bool {
					s, ok := x.(*ssa.Store)
					return !ok || s.Addr != ssa.Value(r)
				})
			case *ssa.Slice:
				return !holds(r)
			case *ssa.Phi:
				return !holds(r)
			case *ssa.Call:
				b, ok := r.Call.Value.(*ssa.Builtin)
				return !ok || b.Name() != "len" && b.Name() != "cap" && (b.Name() != "append" || !holds(r))
			}
			return true
		})
	}
	return holds(v)
}

// ofPointers reports whether v is a slice of pointers as the argument is, but not what it points to.
func (q *quietUses) ofPointers(v ssa.Value) bool {
	s, ok := v.Type().Underlying().(*types.Slice)
	return ok && types.Identical(s.Elem(), q.v.Type())
}

// reachedFrom returns the instructions of the function of ins that can run after it before one for which stop holds,
// if edges are not taken.
func reachedFrom(ins ssa.Instruction, stop func(ssa.Instruction) bool, edges map[cfgEdge]bool) map[ssa.Instruction]bool {
	out := map[ssa.Instruction]bool{}
	seen := map[*ssa.BasicBlock]bool{}
	var scan func(b *ssa.BasicBlock, from int)
	scan = func(b *ssa.BasicBlock, from int) {
		for _, x := range b.Instrs[from:] {
			if stop(x) {
				return
			}
			out[x] = true
		}
		for _, next := range b.Succs {
			if !seen[next] && !edges[cfgEdge{b, next}] {
				seen[next] = true
				scan(next, 0)
			}
		}
	}
	scan(ins.Block(), ssautil.IndexIn(ins)+1)
	return out
}

// anotherTurn returns which instructions find an element of the slice, array or map that v is an element of, but only in
// another turn of the loop over it. The elements of one slice are taken to be different, unless it is seen that one
// value was put in twice.
func anotherTurn(call *ssa.Call, v ssa.Value) func(ssa.Instruction) bool {
	no := func(ssa.Instruction) bool { return false }
	if x, ok := v.(*ssa.Extract); ok {
		next, ok := x.Tuple.(*ssa.Next)
		if !ok || next.IsString {
			return no
		}
		return func(ins ssa.Instruction) bool { return ins == ssa.Instruction(next) || ins == ssa.Instruction(x) }
	}
	if load, ok := v.(*ssa.UnOp); ok && load.Op == token.MUL {
		v = load.X
	}
	at, ok := v.(*ssa.IndexAddr)
	if !ok {
		return no
	}
	index, ok := at.Index.(ssa.Instruction)
	if !ok || !otherEachTurn(at.Index) || holdsTwice(at.X) {
		return no
	}
	sameTurn := reachedFrom(call, func(ins ssa.Instruction) bool { return ins == index }, nil)
	return func(ins ssa.Instruction) bool {
		if sameTurn[ins] || ins.Parent() != call.Parent() {
			return false
		}
		if load, ok := ins.(*ssa.UnOp); ok && load.Op == token.MUL {
			from, ok := load.X.(*ssa.IndexAddr)
			return ok && valueOf(from.X) == valueOf(at.X) && from.Index == at.Index
		}
		find, ok := ins.(*ssa.IndexAddr)
		return ok && valueOf(find.X) == valueOf(at.X) && find.Index == at.Index
	}
}

// otherEachTurn reports whether i is the variable of a loop that is another number in every turn.
func otherEachTurn(i ssa.Value) bool {
	step := func(v ssa.Value) *ssa.Phi {
		b, ok := v.(*ssa.BinOp)
		if !ok || b.Op != token.ADD && b.Op != token.SUB {
			return nil
		}
		by, ok := b.Y.(*ssa.Const)
		if !ok || by.Int64() == 0 {
			return nil
		}
		phi, _ := b.X.(*ssa.Phi)
		return phi
	}
	phi, ok := i.(*ssa.Phi)
	if !ok {
		if phi = step(i); phi == nil {
			return false
		}
	}
	back := 0
	for k, e := range phi.Edges {
		if step(e) == phi {
			back++
		} else if phi.Block().Dominates(phi.Block().Preds[k]) {
			return false // it is set in the loop in another way
		}
	}
	return back > 0
}

// holdsTwice reports whether s is made by a literal here that has one value twice.
func holdsTwice(s ssa.Value) bool {
	slice, ok := valueOf(s).(*ssa.Slice)
	if !ok {
		return false
	}
	array, ok := slice.X.(*ssa.Alloc)
	if !ok {
		return false
	}
	var vals []ssa.Value
	for _, r := range *array.Referrers() {
		if at, ok := r.(*ssa.IndexAddr); ok {
			for _, r := range *at.Referrers() {
				if store, ok := r.(*ssa.Store); ok {
					if v := valueOf(store.Val); slices.Contains(vals, v) {
						return true
					} else {
						vals = append(vals, v)
					}
				}
			}
		}
	}
	return false
}
