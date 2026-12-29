package ownership

import (
	"fmt"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"sync"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// What a helper of another package hands to a function that starts a goroutine with it has moved at the call of the
// helper (CallForwards): lib.Apply(start, p) is judged as start(p) is, and a later use of p is reported. Where the
// function or the method that is given is one of this package, its body says more than that p moves. Six rules use it.
// Each says of a path, or of a use, that there is no race:
//
//   - The error: start(p) returned an error, and it does that only before it starts the goroutine, and the helper
//     returns an error only if start did (CallForwardRule.Fails). So the branch where the helper's is not nil is none.
//   - The condition: the call is made only if b holds, and b is a value that does not change. So the branch where it
//     does not hold is none.
//   - The wait: the goroutine is counted by a WaitGroup, and Wait is called on the same one.
//   - The part: the goroutine uses fields of p, and this is the memory of another one, or neither stores. A pointer in
//     that field is not followed: it may lead back to p.
//   - The turn: p is the element at i of a loop over i, and this is the element of the next turn, of a loop that is run
//     once before the wait.
//   - The copy: p is only put in a local slice, and that is used after the wait.
//
// The error, the condition and the turn speak of one call of the function that calls the helper. If p, or the slice,
// was there before that call, another call may find the goroutine running: then they say nothing (outlasts).
//
// All other uses stay reported, though some of them are free of races for a reason that these rules do not know, such as
// two conditions that depend on each other. Whatever is changed here must keep to that: if in doubt, report.
//
// Where the body is in a third package none of this can be asked, and a report of every use would be wrong more often
// than right. Such a move counts only as far as it is certain (unseenMove, handover.go).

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
		if r.TargetParam >= len(args) || st.summary(callee).spawns(r.TargetParam) {
			return nil
		}
		targets, all := st.forwardTargets(g, call, r)
		if !all {
			return nil
		}
		for _, to := range targets {
			fn, slot := to.fn, r.Slot
			bound := to.recv // the receiver of a method
			if bound != nil {
				slot++
			} else if method := methodBehind(fn); method != nil {
				if isBoundMethodWrapper(fn) {
					if to.mc == nil || len(to.mc.Bindings) != 1 {
						return nil
					}
					bound, slot = to.mc.Bindings[0], slot+1
				}
				fn = method
			}
			fn = canonicalBodyFn(fn)
			if fn == nil || len(fn.Blocks) == 0 || slot >= len(fn.Params) || bound == nil && isMethodThunk(to.fn) && !types.Identical(fn.Params[0].Type(), to.fn.Params[0].Type()) {
				return nil // or a promoted method, that is called on a part of the argument
			}
			w := st.startsOf(fn, slot)
			if w == nil {
				return nil
			}
			for _, s := range w.starts {
				s.groups = st.mapPlaces(s.groups, fn, func(i int) ssa.Value {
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
			for i, p := range fn.Params {
				// What else the helper gives it may be a part of the argument.
				if i != slot && (i > 0 || bound == nil) && !plainMemory(p.Type()) && len(*p.Referrers()) > 0 {
					m.usesKnown = false
				}
			}
			// What a literal captured, or the receiver of a method value, may lead to the argument too.
			if to.mc != nil && slices.ContainsFunc(to.mc.Bindings, func(b ssa.Value) bool { return g.meets(b, t.v) }) || to.recv != nil && g.meets(to.recv, t.v) {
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

// forwardTarget is a function that a helper calls with what it is given.
type forwardTarget struct {
	calledFunc
	recv ssa.Value // the receiver, if the helper is given a value and calls this method of it
	// elsewhere: its body is in another package, or it is a method of an embedded field, on whose groups nothing is
	// known.
	elsewhere bool
}

// forwardTargets returns the functions that r hands the argument to at call, which is in g. all is false if there may be
// others.
func (st *state) forwardTargets(g *graph, call *ssa.Call, r CallForwardRule) (out []forwardTarget, all bool) {
	v := call.Call.Args[r.TargetParam]
	if r.MethodName == "" {
		targets, all := st.calledFunctions(g.fnAt(call), v)
		for _, to := range targets {
			fn := to.fn
			if m := methodBehind(fn); m != nil {
				fn = m
			}
			out = append(out, forwardTarget{calledFunc: to, elsewhere: st.elsewhere(canonicalBodyFn(fn))})
		}
		return out, all
	}
	concretes, incomplete := []types.Type{v.Type()}, false
	if types.IsInterface(v.Type()) {
		concretes, incomplete = st.ask().resolveInterfaceTypes(call.Parent(), v)
	}
	recv := v
	if m, ok := v.(*ssa.MakeInterface); ok {
		recv = m.X
	}
	prog := call.Parent().Prog
	for _, t := range concretes {
		if types.IsInterface(t) {
			return out, false
		}
		sel := prog.MethodSets.MethodSet(t).Lookup(nil, r.MethodName)
		if sel == nil {
			return out, false
		}
		fn := prog.MethodValue(sel)
		out = append(out, forwardTarget{calledFunc: calledFunc{fn: fn}, recv: recv, elsewhere: sel.Obj().Pkg() != st.pass.Pkg || len(sel.Index()) > 1})
	}
	return out, !incomplete && len(out) > 0
}

// elsewhere reports whether fn is a function of another package.
func (st *state) elsewhere(fn *ssa.Function) bool {
	return fn != nil && fn.Object() != nil && fn.Object().Pkg() != nil && fn.Object().Pkg() != st.pass.Pkg
}

// unseenMove reports whether t is made only by a helper of another package that hands the argument to a function which
// has its body in another package too, or to a method and may wait for what that starts (CallForwardRule.Else). When that is
// through with the argument, and what it does with it, is not known here. A use after t is then no reason to report
// one: checkHandovers reports it if the race is certain.
func (st *state) unseenMove(g *graph, t transfer) bool {
	call, ok := t.instr.(*ssa.Call)
	if !ok || !t.byHelper || t.index < 0 || call.Call.IsInvoke() {
		return false
	}
	callee := canonicalBodyFn(call.Call.StaticCallee())
	if callee == nil || len(callee.Blocks) > 0 || st.summary(callee).transferKind(t.index) != transferNone {
		return false
	}
	for _, r := range st.importedCallForwards(callee) {
		if r.ArgParam != t.index || r.TargetParam >= len(call.Call.Args) {
			continue
		}
		if r.Else {
			return true
		}
		targets, _ := st.forwardTargets(g, call, r)
		if slices.ContainsFunc(targets, func(to forwardTarget) bool { return to.elsewhere }) {
			return true
		}
	}
	return false
}

// isSummaryMove reports whether t is a transferMove emitted from the static callee's Moves summary.
func (st *state) isSummaryMove(t transfer) bool {
	call, ok := t.instr.(*ssa.Call)
	if !ok || !t.byHelper || t.index < 0 || call.Call.IsInvoke() {
		return false
	}
	callee := canonicalBodyFn(call.Call.StaticCallee())
	return callee != nil && st.summary(callee).moves(t.index)
}

// doesElse is CallForwardRule.Else of r, a rule of fn that has a method. Whatever else fn does with the target counts, but a
// comparison, and so does a call of another function or method that it is given, unless that is of a context.
func (st *state) doesElse(fn *ssa.Function, r CallForwardRule) bool {
	r.Sure, r.Fails, r.Else, r.Path = false, false, false, ""
	open := map[ruleOf]bool{}
	found := st.doesElseIn(fn, r, open)
	if st.elseCache == nil {
		st.elseCache = map[ruleOf]bool{}
	}
	if found {
		st.elseCache[ruleOf{canonicalBodyFn(fn), r}] = true
	} else {
		for key := range open { // none that was opened does, or this one would
			st.elseCache[key] = false
		}
	}
	return found
}

type ruleOf struct {
	fn *ssa.Function
	r  CallForwardRule
}

func (st *state) doesElseIn(fn *ssa.Function, r CallForwardRule, open map[ruleOf]bool) bool {
	fn = canonicalBodyFn(fn)
	if fn == nil || len(fn.Blocks) > 0 && r.TargetParam >= len(fn.Params) { // one without a body has none
		return true
	}
	key := ruleOf{fn, r}
	if found, known := st.elseCache[key]; known {
		return found
	}
	if open[key] {
		return false // what else is in it is seen where it was opened
	}
	open[key] = true
	if len(fn.Blocks) == 0 {
		return !slices.ContainsFunc(st.importedCallForwards(fn), func(in CallForwardRule) bool {
			return !in.Else && in.TargetParam == r.TargetParam && in.ArgParam == r.ArgParam && in.Slot == r.Slot && in.MethodName == r.MethodName
		})
	}
	// other: v is something else that fn is given, which it could call.
	other := func(v ssa.Value) bool {
		i := paramFlowIndex(v, fn)
		if i < 0 || i == r.TargetParam || i == r.ArgParam || isContextType(v.Type()) {
			return false
		}
		_, f := v.Type().Underlying().(*types.Signature)
		return f || types.IsInterface(v.Type())
	}
	found := false
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		if found || waitsItself(ins) {
			found = true
			return
		}
		if c, ok := ins.(ssa.CallInstruction); ok {
			cc := c.Common()
			target := paramFlowIndex(cc.Value, fn) == r.TargetParam
			if target && !(cc.IsInvoke() && cc.Method.Name() == r.MethodName) || other(cc.Value) {
				found = true
				return
			}
			callee := canonicalBodyFn(cc.StaticCallee())
			if _, builtin := cc.Value.(*ssa.Builtin); callee == nil && !builtin && !cc.IsInvoke() && !fromContext(cc.Value) || callee != nil && waitsElsewhere(callee, cc.Args) {
				found = true // a function that is found in a field, say
				return
			}
			handed := target
			for k, a := range cc.Args {
				if _, builtin := cc.Value.(*ssa.Builtin); builtin || paramFlowIndex(a, fn) != r.TargetParam {
					found = found || !target && callee != nil && other(a)
					continue
				}
				handed = true
				arg := slices.IndexFunc(cc.Args, func(a ssa.Value) bool { return paramFlowIndex(a, fn) == r.ArgParam })
				in := r
				in.TargetParam, in.ArgParam = k, arg
				found = found || arg < 0 || callee == nil || st.doesElseIn(callee, in, open)
			}
			if !found && !handed && callee != nil {
				found = st.waitsInside(callee, map[*ssa.Function]bool{})
			}
			return
		}
		switch ins.(type) {
		case *ssa.BinOp, *ssa.DebugRef, *ssa.ChangeInterface, *ssa.ChangeType, *ssa.MakeInterface, *ssa.Phi:
			return
		}
		for _, op := range ins.Operands(nil) {
			found = found || *op != nil && paramFlowIndex(*op, fn) == r.TargetParam
		}
	})
	return found
}

// waitsItself reports whether ins receives from a channel, or waits for a group or a condition.
func waitsItself(ins ssa.Instruction) bool {
	switch ins := ins.(type) {
	case *ssa.Select:
		return true
	case *ssa.UnOp:
		return ins.Op == token.ARROW
	case ssa.CallInstruction:
		if cc := ins.Common(); cc.IsInvoke() {
			return cc.Method.Name() == "Wait"
		} else if callee := cc.StaticCallee(); callee != nil {
			return callee.Name() == "Wait"
		}
	}
	return false
}

// fromContext reports whether v is a function that package context has returned, such as a context.CancelFunc.
func fromContext(v ssa.Value) bool {
	if x, ok := v.(*ssa.Extract); ok {
		v = x.Tuple
	}
	call, ok := v.(*ssa.Call)
	if !ok {
		return false
	}
	fn := call.Call.StaticCallee()
	return fn != nil && fn.Pkg != nil && fn.Pkg.Pkg.Path() == "context"
}

// waitsElsewhere reports whether fn is a function of another package, other than sync, that is given something to wait for.
func waitsElsewhere(fn *ssa.Function, args []ssa.Value) bool {
	return len(fn.Blocks) == 0 && (fn.Pkg == nil || fn.Pkg.Pkg.Path() != "sync") && slices.ContainsFunc(args, func(a ssa.Value) bool {
		_, ch := a.Type().Underlying().(*types.Chan)
		p, ok := a.Type().Underlying().(*types.Pointer)
		return ch || ok && isSyncType(p.Elem(), "WaitGroup", "Cond")
	})
}

// waitsInside reports whether fn, or a function of this package that it calls, does what waitsItself says.
func (st *state) waitsInside(fn *ssa.Function, seen map[*ssa.Function]bool) (found bool) {
	if fn = canonicalBodyFn(fn); fn == nil || seen[fn] {
		return false
	}
	seen[fn] = true
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		found = found || waitsItself(ins)
		if c, ok := ins.(ssa.CallInstruction); ok && !found {
			found = st.waitsInside(c.Common().StaticCallee(), seen)
		}
	})
	return found
}

// mapPlaces returns the places of fn as the function that calls it sees them, where arg says what fn is given. A place
// that the caller does not see is left out.
func (st *state) mapPlaces(ps []place, fn *ssa.Function, arg func(int) ssa.Value) []place {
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
		q := st.placeOf(a)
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
			started, group, f, args = true, []place{w.st.placeOf(args[0])}, args[1], nil
		}
	}
	if !started {
		callee := canonicalBodyFn(cc.StaticCallee())
		if callee == nil || len(callee.Blocks) == 0 || cc.StaticCallee().Synthetic != "" {
			return false
		}
		found := false
		for i, a := range args {
			if i >= len(callee.Params) || w.st.valueOf(a) != p {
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
				s.groups = w.st.mapPlaces(s.groups, callee, func(i int) ssa.Value { return args[i] })
				w.starts = addStart(w.starts, s)
				found = true
			}
			w.uses, w.lost = appendNew(w.uses, in.uses), w.lost || in.lost
		}
		return found
	}
	body, mc := w.st.calledNow(f)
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
		if w.st.valueOf(a) == p && i < len(body.Params) {
			ps.pointer(body.Params[i], "")
		} else if g.meets(a, p) {
			ps.lost = true
		}
	}
	w.uses = appendNew(w.uses, ps.uses)
	w.lost = w.lost || ps.lost || w.st.findsMemory(body)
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
func (st *state) calledNow(f ssa.Value) (*ssa.Function, *ssa.MakeClosure) {
	switch f := st.valueOf(f).(type) {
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
			p := st.placeOf(c.Common().Args[0])
			if (p.field == nil || !st.wgFieldOK(p.field)) && !st.countedAt(fn, ins, p) {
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
			if !isGroup(st.placeOf(mc.Bindings[i]).root.Type()) {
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
func (st *state) countedAt(fn *ssa.Function, start ssa.Instruction, p place) bool {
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
		if st.placeOf(c.Call.Args[0]) != p {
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
	if w.st.valueOf(b) == p {
		w.pointer(free, "")
		return true
	}
	if set := w.st.setOnce(w.st.boundValue(b)); set != nil && w.st.valueOf(set) == p {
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
			if !loads(r) {
				continue
			}
			if plainMemory(r.Type()) || !followed(r) {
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
			if cell, ok := r.Addr.(*ssa.Alloc); ok && w.st.setOnce(cell) == v {
				if path == "" {
					w.variable(cell)
					continue
				}
			}
		case *ssa.MapUpdate:
			if r.Map == v && plainMemory(r.Key.Type()) && plainMemory(r.Value.Type()) {
				add(true)
				continue
			}
		case *ssa.Lookup:
			if m, ok := v.Type().Underlying().(*types.Map); ok && r.X == v && plainMemory(m.Elem()) {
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

// loads reports whether load reads memory. It does if the value is thrown away too, as in "_ = j.N". But no code is made
// for a variable that is stored in itself, nor for the array that a range goes over by its index alone.
func loads(load *ssa.UnOp) bool {
	itself := false
	for _, r := range *load.Referrers() {
		if _, dbg := r.(*ssa.DebugRef); dbg {
			continue
		}
		if !storesItself(r) {
			return true
		}
		itself = true
	}
	if itself {
		return false
	}
	if _, array := load.Type().Underlying().(*types.Array); !array {
		return true
	}
	rest := slices.DeleteFunc(slices.Clone(load.Block().Instrs[ssautil.IndexIn(load)+1:]), func(ins ssa.Instruction) bool {
		_, dbg := ins.(*ssa.DebugRef)
		return dbg
	})
	_, jump := rest[0].(*ssa.Jump)
	return !jump || load.Block().Succs[0].Comment != "rangeindex.loop"
}

// followed reports whether more is done with v, that was loaded, than to compare it with nil or to measure it.
func followed(v ssa.Value) bool {
	return slices.ContainsFunc(*v.Referrers(), func(r ssa.Instruction) bool {
		switch r := r.(type) {
		case *ssa.DebugRef:
			return false
		case *ssa.BinOp:
			return !isNilComparison(r, v)
		case *ssa.Call:
			b, ok := r.Call.Value.(*ssa.Builtin)
			_, isMap := v.Type().Underlying().(*types.Map)
			return !ok || isMap || b.Name() != "len" && b.Name() != "cap"
		}
		return true
	})
}

// plainMemory reports whether a value of type t leads to no other memory that could be written.
func plainMemory(t types.Type) bool {
	switch t := t.Underlying().(type) {
	case *types.Basic:
		return t.Kind() != types.UnsafePointer
	case *types.Array:
		return plainMemory(t.Elem())
	case *types.Struct:
		for f := range t.Fields() {
			if !plainMemory(f.Type()) {
				return false
			}
		}
		return true
	}
	return false
}

// findsMemory reports whether fn, or a function of this package that it may call, gets at memory that it was not given:
// by a pointer that it loads or receives, or that code which is not seen returns. That may be anything.
func (st *state) findsMemory(fn *ssa.Function) bool {
	if finds, known := st.findsCache[fn]; known {
		return finds
	}
	if st.findsCache == nil {
		st.findsCache = map[*ssa.Function]bool{}
	}
	all := []*ssa.Function{fn}
	seen := map[*ssa.Function]bool{fn: true}
	finds := false
	for i := 0; i < len(all) && !finds; i++ {
		ssautil.ForEachInstr(all[i], func(ins ssa.Instruction) {
			for _, op := range ins.Operands(nil) {
				if f, ok := (*op).(*ssa.Function); ok {
					if f = canonicalBodyFn(f); f != nil && len(f.Blocks) > 0 && !seen[f] {
						seen[f] = true
						all = append(all, f)
					}
				}
			}
			switch ins := ins.(type) {
			case *ssa.UnOp:
				finds = finds || (ins.Op == token.ARROW || ins.Op == token.MUL && !ofVariable(ins.X)) &&
					!plainMemory(ins.Type()) && !groupPointer(ins.Type()) && followed(ins)
			case *ssa.Select:
				finds = finds || slices.ContainsFunc(ins.States, func(s *ssa.SelectState) bool {
					return s.Dir == types.RecvOnly && !plainMemory(s.Chan.Type().Underlying().(*types.Chan).Elem())
				})
			case *ssa.Call:
				_, builtin := ins.Call.Value.(*ssa.Builtin)
				callee := canonicalBodyFn(ins.Call.StaticCallee())
				if !builtin && (callee == nil || len(callee.Blocks) == 0) {
					for v := range ins.Call.Signature().Results().Variables() {
						finds = finds || !plainMemory(v.Type())
					}
				}
			}
		})
	}
	st.findsCache[fn] = finds
	return finds
}

// ofVariable reports whether addr is a local variable, one that a literal captured, or a part of one.
func ofVariable(addr ssa.Value) bool {
	switch x := addr.(type) {
	case *ssa.Alloc, *ssa.FreeVar:
		return true
	case *ssa.FieldAddr:
		return ofVariable(x.X)
	case *ssa.IndexAddr:
		_, array := x.X.Type().Underlying().(*types.Pointer)
		return array && ofVariable(x.X)
	}
	return false
}

func groupPointer(t types.Type) bool {
	p, ok := t.Underlying().(*types.Pointer)
	return ok && isGroup(p.Elem())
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
func (st *state) pathRoot(v ssa.Value) ssa.Value {
	for {
		v = st.valueOf(v)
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
	if len(fn.Blocks) == 0 || !slices.ContainsFunc(slices.Collect(results(fn)), mayBeError) {
		return false
	}
	is := func(v ssa.Value, i int) bool { return paramFlowIndex(v, fn) == i }
	var calls []ssa.Instruction
	sure = true
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		c, ok := ins.(ssa.CallInstruction)
		if !ok {
			return
		}
		cc := c.Common()
		hands, fails := false, false
		if is(cc.Value, r.TargetParam) {
			if cc.IsInvoke() != (r.MethodName != "") || cc.IsInvoke() && cc.Method.Name() != r.MethodName {
				return
			}
			hands, fails = r.Slot < len(cc.Args) && is(cc.Args[r.Slot], r.ArgParam), true
		} else if callee := cc.StaticCallee(); callee != nil {
			for _, in := range st.callForwardsOf(callee) {
				if in.TargetParam < len(cc.Args) && in.ArgParam < len(cc.Args) && in.Slot == r.Slot && in.MethodName == r.MethodName &&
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
func (st *state) conditionOf(cond ssa.Value) (ssa.Value, bool) {
	not := false
	for {
		cond = st.valueOf(cond)
		u, ok := cond.(*ssa.UnOp)
		if !ok || u.Op != token.NOT {
			return cond, not
		}
		cond, not = u.X, !not
	}
}

// conditionsAt returns the branches that were taken for ins to run.
func (st *state) conditionsAt(ins ssa.Instruction) []known {
	var out []known
	for b := ins.Block(); b != nil && b.Idom() != nil; b = b.Idom() {
		d := b.Idom()
		br, ok := lastInstr(d).(*ssa.If)
		if !ok || len(b.Preds) != 1 || d.Succs[0] == d.Succs[1] {
			continue
		}
		cond, not := st.conditionOf(br.Cond)
		out = append(out, known{cond, (b == d.Succs[0]) != not})
	}
	return out
}

// forwardedJoins returns what ends the move t: the error, the condition and the wait. The error is that of the last call:
// in another turn of a loop it says nothing of the goroutines that were started before. The condition is not set again.
func (st *state) forwardedJoins(g *graph, t transfer) joinSet {
	var out joinSet
	m := st.forwardedMove(g, t)
	if m == nil {
		return out
	}
	fn := g.fnAt(m.call)
	flow := st.exitsOf(fn)
	for _, e := range flow.never {
		out.addEdge(e)
	}
	for _, w := range st.waitsForAll(g, t, m) {
		out.addInstr(w)
	}
	conds := st.conditionsAt(m.call)
	if len(m.sites) == 1 {
		conds = append(conds, st.conditionsAt(m.sites[0])...)
	}
	// A value set again before the use is another one.
	var after func(ssa.Instruction) bool
	conds = slices.DeleteFunc(conds, func(k known) bool {
		if len(flow.branches[k.cond]) == 0 {
			return true
		}
		if p, ok := k.cond.(*ssa.Parameter); ok {
			return p.Parent() != fn
		}
		ins, ok := k.cond.(ssa.Instruction)
		if !ok || ins.Parent() != fn {
			return true
		}
		if after == nil {
			after = ssautil.ReachableAfter(m.call)
		}
		return after(ins)
	})
	var failed, edges joinSet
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
					failed.addEdge(e)
				}
			} else if e := extractOfResult(m.call, i); e != nil {
				errs = append(errs, e)
			}
		}
	}
	for _, err := range errs {
		for _, br := range flow.branches[err] {
			b := br.Block()
			if v, _, notNil := nilSide(br); v == err {
				failed.addEdge(cfgEdge{b, notNil})
			}
			// errors.Is(err, nil) is err == nil.
			cond, not := st.conditionOf(br.Cond)
			if c, ok := cond.(*ssa.Call); ok && isErrorsIs(c.Call.StaticCallee()) && c.Call.Args[0] == err {
				if of, ok := c.Call.Args[1].(*ssa.Const); ok && of.IsNil() {
					failed.addEdge(cfgEdge{b, b.Succs[boolSide(not)]})
				}
			}
		}
	}
	for _, k := range conds {
		for _, br := range flow.branches[k.cond] {
			if cond, not := st.conditionOf(br.Cond); cond == k.cond {
				edges.addEdge(cfgEdge{br.Block(), br.Block().Succs[boolSide(k.holds == not)]})
			}
		}
	}
	if len(edges.edges)+len(failed.edges) == 0 {
		return out
	}
	both := joinSet{instrs: out.instrs, edges: edges.edges, onceEdges: failed.edges}
	for e := range out.edges {
		both.addEdge(e)
	}
	if st.outlasts(g, t, m, both) {
		return out
	}
	return both
}

// outlasts reports whether a goroutine of m may still run when the function that calls the helper is called once more,
// and may find the same memory then: that was there before the call, or a literal captured it, and there is a way out
// before a wait.
func (st *state) outlasts(g *graph, t transfer, m *forwardedMove, joins joinSet) bool {
	fn := g.fnAt(m.call)
	n := g.val(t.v)
	if n == nil {
		return true
	}
	reg := g.region(n)
	before := fn != g.fn || slices.ContainsFunc(fn.FreeVars, func(v *ssa.FreeVar) bool {
		c := g.val(v)
		return c != nil && reg[c]
	})
	for c := range reg {
		before = before || slices.ContainsFunc(c.Data, func(e event) bool {
			return (e.kind == evForeign || e.kind == evEscape) && e.instr != ssa.Instruction(m.call)
		})
	}
	if !before {
		return false
	}
	for ins := range reachedFrom(m.call, joins) {
		switch ins.(type) {
		case *ssa.Return, *ssa.Panic:
			return true
		}
	}
	return false
}

func isErrorsIs(fn *ssa.Function) bool {
	if fn == nil {
		return false
	}
	obj, ok := fn.Object().(*types.Func)
	return ok && obj.FullName() == "errors.Is"
}

// exitFlow is what the joins of every move in a function look at. It is collected once.
type exitFlow struct {
	// branches are the branches on a value: on whether it holds, or on whether it is nil.
	branches map[ssa.Value][]*ssa.If
	never    []cfgEdge // sides of branches on constants that are not taken
	waits    []waitAt
	deferred []waitAt // the same, by a defer statement
	exits    []ssa.Instruction
}

// waitAt is a call that waits for WaitGroups.
type waitAt struct {
	ins    ssa.Instruction // the call, or the defer statement that it is deferred by
	groups []place
	// inside are those that a function of this package waits for, which is given args.
	inside []place
	args   []ssa.Value
}

func (st *state) exitsOf(fn *ssa.Function) *exitFlow {
	if f, known := st.flowCache[fn]; known {
		return f
	}
	if st.flowCache == nil {
		st.flowCache = map[*ssa.Function]*exitFlow{}
	}
	f := &exitFlow{branches: map[ssa.Value][]*ssa.If{}}
	st.flowCache[fn] = f
	wait := func(to []waitAt, at ssa.Instruction, c ssa.CallInstruction) []waitAt {
		w := waitAt{ins: at, groups: st.waitedBy(c), inside: st.waitedIn(c), args: c.Common().Args}
		if len(w.groups)+len(w.inside) == 0 {
			return to
		}
		return append(to, w)
	}
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			switch ins := ins.(type) {
			case *ssa.Call:
				f.waits = wait(f.waits, ins, ins)
			case *ssa.Defer:
				f.deferred = wait(f.deferred, ins, ins)
				if lit, _ := st.calledNow(ins.Call.Value); lit != nil && len(lit.Blocks) == 1 {
					for _, in := range lit.Blocks[0].Instrs {
						if c, ok := in.(*ssa.Call); ok {
							f.deferred = wait(f.deferred, ins, c)
						}
					}
				}
			case *ssa.RunDefers:
				f.exits = append(f.exits, ins)
			case *ssa.If:
				if b.Succs[0] == b.Succs[1] {
					continue
				}
				cond, not := st.conditionOf(ins.Cond)
				of := []ssa.Value{cond}
				if v, _, _ := nilSide(ins); v != nil {
					of = appendNew(of, []ssa.Value{v})
				}
				switch c := cond.(type) {
				case *ssa.Const:
					f.never = append(f.never, cfgEdge{b, b.Succs[boolSide(constTrue(c) == not)]})
				case *ssa.Call:
					if isErrorsIs(c.Call.StaticCallee()) {
						of = appendNew(of, c.Call.Args[:1])
					}
				}
				for _, v := range of {
					f.branches[v] = append(f.branches[v], ins)
				}
			}
		}
	}
	return f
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
	waits := func(w waitAt) bool {
		in := func(p place) bool { return slices.Contains(groups, p) }
		// A function that is given what t moves may use it before it waits.
		return slices.ContainsFunc(w.groups, in) || slices.ContainsFunc(w.inside, in) &&
			!slices.ContainsFunc(w.args, func(a ssa.Value) bool { return g.meets(a, t.v) })
	}
	flow := st.exitsOf(fn)
	var out []ssa.Instruction
	for _, w := range flow.waits {
		if waits(w) {
			out = append(out, w.ins)
		}
	}
	for _, w := range flow.deferred {
		if waits(w) {
			for _, e := range flow.exits {
				if ssautil.Dominates(w.ins, e) {
					out = append(out, e)
				}
			}
		}
	}
	return out
}

// waitedIn returns the WaitGroups that the function called at c, one of this package, waits for before it returns.
func (st *state) waitedIn(c ssa.CallInstruction) []place {
	cc := c.Common()
	callee := canonicalBodyFn(cc.StaticCallee())
	if callee == nil || len(callee.Blocks) == 0 || len(callee.FreeVars) > 0 || mayRecover(callee) {
		return nil
	}
	var out []place
	ssautil.ForEachInstr(callee, func(ins ssa.Instruction) {
		w, ok := ins.(*ssa.Call)
		if !ok || w.Call.StaticCallee() == nil || len(w.Call.Args) != 1 {
			return
		}
		if obj, ok := w.Call.StaticCallee().Object().(*types.Func); ok && obj.FullName() == "(*sync.WaitGroup).Wait" && beforeEveryReturn(callee, w) {
			out = append(out, st.placeOf(w.Call.Args[0]))
		}
	})
	return st.mapPlaces(out, callee, func(i int) ssa.Value { return cc.Args[i] })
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
	q := &quietUses{st: st, known: m.usesKnown, v: st.valueOf(t.v), seen: map[ssa.Value]bool{}}
	q.root = st.pathRoot(q.v)
	prefix, ok := st.pathFrom(t.v, q.root)
	if !ok {
		return nil
	}
	for _, u := range uses {
		q.uses = append(q.uses, touch{prefix + u.path, u.write})
	}
	q.waits = len(joins.instrs) > 0
	q.joined = sync.OnceValue(func() map[ssa.Instruction]bool { return reachedFrom(m.call, joins) })
	turn := func(ssa.Instruction) bool { return false }
	if m.usesKnown {
		if find := st.anotherTurn(m.call, q.v, joins, q.joined); find != nil && !st.outlasts(g, t, m, joins) {
			// Nothing may be found by a pointer in the other element, which may lead to this one.
			own := func(v ssa.Value) bool {
				return (&quietUses{st: st, v: v, root: v, seen: map[ssa.Value]bool{}, call: m.call}).all(v)
			}
			turn = func(ins ssa.Instruction) bool {
				if !find(ins) {
					return false
				}
				at, slot := ins.(*ssa.IndexAddr)
				if _, loaded := q.v.(*ssa.UnOp); slot && loaded {
					return !slices.ContainsFunc(*at.Referrers(), func(r ssa.Instruction) bool {
						load, ok := r.(*ssa.UnOp)
						_, dbg := r.(*ssa.DebugRef)
						return !dbg && !(ok && own(load))
					})
				}
				if _, next := ins.(*ssa.Next); next {
					return own(q.v)
				}
				return own(ins.(ssa.Value))
			}
		}
	}
	return func(ins ssa.Instruction) bool {
		clear(q.seen)
		return turn(ins) || q.quiet(ins)
	}
}

type quietUses struct {
	st   *state
	v    ssa.Value // the argument
	root ssa.Value // what it is a part of
	uses []touch   // of the goroutines, from root
	// known: the goroutines reach nothing by the pointers that are in the memory at root.
	known bool
	// waits: there is a wait after the call, and joined returns what runs between the two.
	waits  bool
	joined func() map[ssa.Instruction]bool
	call   *ssa.Call // is quiet, if not nil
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
		return q.st.valueOf(ins) == q.root && q.all(ins)
	case *ssa.FieldAddr, *ssa.IndexAddr:
		v := ins.(ssa.Value)
		path, ok := q.st.pathFrom(v, q.root)
		if !ok {
			return false
		}
		return !q.conflicts(touch{path, true}) && plainMemory(v.Type().Underlying().(*types.Pointer).Elem()) || q.all(v)
	case *ssa.UnOp:
		if ins.Op != token.MUL {
			return false
		}
		if q.st.valueOf(ins) == q.root {
			return q.all(ins)
		}
		// A pointer that is found in another part may lead back to the argument.
		a, ok := q.st.accessAt(ins, q.root)
		return ok && !q.conflicts(a) && (plainMemory(ins.Type()) || !followed(ins)) || !loads(ins)
	case *ssa.Store:
		if q.st.valueOf(ins.Val) == q.v {
			if !q.waits {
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
		a, ok := q.st.accessAt(ins, q.root)
		_, constant := ins.Val.(*ssa.Const)
		return ok && !q.conflicts(a) && (constant || plainMemory(ins.Val.Type()))
	case *ssa.Slice:
		return q.known && q.waits && q.ofPointers(ins) && q.keptLocal(ins, nil)
	case *ssa.Call:
		if ins == q.call {
			return true
		}
		if b, ok := ins.Call.Value.(*ssa.Builtin); ok {
			_, slice := ins.Call.Args[0].Type().Underlying().(*types.Slice)
			if slice && (b.Name() == "len" || b.Name() == "cap") {
				return true
			}
			return b.Name() == "append" && q.known && q.waits && q.ofPointers(ins) && q.keptLocal(ins, nil)
		}
		callee := canonicalBodyFn(ins.Call.StaticCallee())
		if callee == nil || len(callee.Blocks) == 0 || ins.Call.StaticCallee().Synthetic != "" || len(callee.FreeVars) > 0 || q.st.findsMemory(callee) {
			return false
		}
		w := &partWalk{st: q.st, visited: map[visit]bool{}}
		for i, a := range ins.Call.Args {
			if plainMemory(a.Type()) {
				continue
			}
			path, ok := q.st.pathFrom(a, q.root)
			if !ok || i >= len(callee.Params) {
				return false
			}
			w.pointer(callee.Params[i], path)
		}
		return !w.lost && !slices.ContainsFunc(w.uses, q.conflicts) && !slices.ContainsFunc(slices.Collect(results(callee)), func(t types.Type) bool { return !plainMemory(t) })
	}
	return false
}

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
			if !q.joined()[r] || r == store {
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

// reachedFrom returns the instructions of the function of ins that can run after it before one of joins.
func reachedFrom(ins ssa.Instruction, joins joinSet) map[ssa.Instruction]bool {
	type at struct {
		b     *ssa.BasicBlock
		again bool // ins has run again
	}
	out := map[ssa.Instruction]bool{}
	seen := map[at]bool{}
	var scan func(from at, i int)
	scan = func(from at, i int) {
		for _, x := range from.b.Instrs[i:] {
			if joins.instrs[x] {
				return
			}
			out[x] = true
			from.again = from.again || x == ins && len(joins.onceEdges) > 0
		}
		for _, next := range from.b.Succs {
			if to := (at{next, from.again}); !seen[to] && !joins.closed(cfgEdge{from.b, next}, from.again) {
				seen[to] = true
				scan(to, 0)
			}
		}
	}
	scan(at{b: ins.Block()}, ssautil.IndexIn(ins)+1)
	return out
}

// anotherTurn returns which instructions find an element of the slice, array or map that v is an element of, but only in
// another turn of the loop over it, or nil if that is not known. Before a wait the loop must run only once, over one
// slice: joined returns what runs then. The elements of one slice are taken to be different, unless it is seen that one
// value was put in twice.
func (st *state) anotherTurn(call *ssa.Call, v ssa.Value, joins joinSet, joined func() map[ssa.Instruction]bool) func(ssa.Instruction) bool {
	if x, ok := v.(*ssa.Extract); ok {
		next, ok := x.Tuple.(*ssa.Next)
		if !ok || next.IsString {
			return nil
		}
		if begin, ok := next.Iter.(ssa.Instruction); !ok || joined()[begin] {
			return nil
		}
		return func(ins ssa.Instruction) bool { return ins == ssa.Instruction(next) || ins == ssa.Instruction(x) }
	}
	if load, ok := v.(*ssa.UnOp); ok && load.Op == token.MUL {
		v = load.X
	}
	at, ok := v.(*ssa.IndexAddr)
	if !ok || st.holdsTwice(at.X) {
		return nil
	}
	index, ok := at.Index.(ssa.Instruction)
	if !ok {
		return nil
	}
	begins := countsFrom(at.Index)
	if len(begins) == 0 || slices.ContainsFunc(begins, func(b *ssa.BasicBlock) bool { return joined()[lastInstr(b)] }) {
		return nil
	}
	of := st.valueOf(at.X)
	for {
		field, ok := of.(*ssa.FieldAddr)
		if !ok {
			break
		}
		of = st.valueOf(field.X)
	}
	if ins, ok := of.(ssa.Instruction); ok && joined()[ins] {
		return nil // it may be another slice in every turn
	}
	// Where the call has failed, or after a wait, the element of the same turn is free too.
	joins.instrs = maps.Clone(joins.instrs)
	joins.addInstr(index)
	sameTurn := reachedFrom(call, joins)
	return func(ins ssa.Instruction) bool {
		if sameTurn[ins] || ins.Parent() != call.Parent() {
			return false
		}
		if load, ok := ins.(*ssa.UnOp); ok && load.Op == token.MUL {
			from, ok := load.X.(*ssa.IndexAddr)
			return ok && st.valueOf(from.X) == st.valueOf(at.X) && from.Index == at.Index
		}
		find, ok := ins.(*ssa.IndexAddr)
		return ok && st.valueOf(find.X) == st.valueOf(at.X) && find.Index == at.Index
	}
}

// countsFrom returns the blocks from which the loop is entered whose variable i is, if i goes up or down by one in every
// turn and is too wide to come round to a number again.
func countsFrom(i ssa.Value) []*ssa.BasicBlock {
	if b, ok := i.Type().Underlying().(*types.Basic); !ok || !slices.Contains([]types.BasicKind{types.Int, types.Int64, types.Uint, types.Uint64, types.Uintptr}, b.Kind()) {
		return nil
	}
	step := func(v ssa.Value) (*ssa.Phi, token.Token) {
		b, ok := v.(*ssa.BinOp)
		if !ok || b.Op != token.ADD && b.Op != token.SUB {
			return nil, 0
		}
		if by, ok := b.Y.(*ssa.Const); !ok || by.Value == nil || by.Value.String() != "1" {
			return nil, 0
		}
		phi, _ := b.X.(*ssa.Phi)
		return phi, b.Op
	}
	phi, ok := i.(*ssa.Phi)
	if !ok {
		if phi, _ = step(i); phi == nil {
			return nil
		}
	}
	var begins []*ssa.BasicBlock
	var way token.Token
	for k, e := range phi.Edges {
		pred := phi.Block().Preds[k]
		if of, op := step(e); of == phi {
			if way != 0 && way != op {
				return nil
			}
			way = op
		} else if phi.Block().Dominates(pred) {
			return nil // it is set in the loop in another way
		} else {
			begins = append(begins, pred)
		}
	}
	if way == 0 {
		return nil
	}
	return begins
}

// holdsTwice reports whether s is made by a literal here that has one value twice.
func (st *state) holdsTwice(s ssa.Value) bool {
	slice, ok := st.valueOf(s).(*ssa.Slice)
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
					if v := st.valueOf(store.Val); slices.Contains(vals, v) {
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
