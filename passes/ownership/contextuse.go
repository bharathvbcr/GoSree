package ownership

import (
	"fmt"
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"
)

// context.WithValue moves the value it stores, as any store into a concurrent container does: whoever
// has the context can hand it to another goroutine. contextUses finds the calls for which that is known
// not to happen, because every use of the context, and of what is read from it, is in the function that
// makes it or in functions of this package that it is passed to, and none of them stores it, returns it,
// starts a goroutine with it or passes it to code that is not known (keptInContext).
//
// Only the move is waived. The value still has to be owned where it is stored, since the context of
// each request may hold one that all of them share. An owner may go on using it, until it hands the
// value itself to someone else while the context may still lead to it (checkKept).
//
// One thing is taken on trust: an http.Handler that is not known is done with the request when it
// returns. docs/RULES.md says so (SAFE003).

// contextUseBudget is how many uses of one context are looked at. Past it the value moves.
const contextUseBudget = 2000

type contextUses struct {
	st       *state
	seen     map[ssa.Value]bool
	steps    int
	retFn    *ssa.Function
	returned map[int]bool
}

// keptInContext reports whether ins, in fn, is a call of context.WithValue (or a helper with a
// context-return summary for argIdx) whose derived context or request does not move the value.
func (st *state) keptInContext(fn *ssa.Function, ins ssa.Instruction, argIdx int) bool {
	c, ok := ins.(*ssa.Call)
	if !ok {
		return false
	}
	resIndices := st.contextReturnResultsForCall(c, argIdx)
	if len(resIndices) == 0 {
		return false
	}
	u := &contextUses{st: st, seen: map[ssa.Value]bool{}}
	return u.callResultsStay(c, fn, resIndices)
}

// helperContextReturn analyses ins inside fn in helper-analysis mode: every non-return use of the
// derived context or request must stay on one goroutine, and *ssa.Return of fn may return a derived
// context.Context or *http.Request. It returns the sorted result indices receiving the derived
// context/request and ok=true if all uses stayed on one goroutine.
func (st *state) helperContextReturn(fn *ssa.Function, c *ssa.Call, argIdx int) ([]int, bool) {
	resIndices := st.contextReturnResultsForCall(c, argIdx)
	if len(resIndices) == 0 {
		return nil, false
	}
	u := &contextUses{st: st, seen: map[ssa.Value]bool{}, retFn: fn}
	if !u.callResultsStay(c, fn, resIndices) {
		return nil, false
	}
	if len(u.returned) == 0 {
		return nil, true
	}
	out := make([]int, 0, len(u.returned))
	for idx := range u.returned {
		out = append(out, idx)
	}
	slices.Sort(out)
	return out, true
}

// contextReturnResultsForCall returns the result indices of c that carry a derived context/request
// storing argument argIdx, or nil if c is not context.WithValue or a context-return helper.
func (st *state) contextReturnResultsForCall(c *ssa.Call, argIdx int) []int {
	if c == nil || c.Call.IsInvoke() {
		return nil
	}
	callee := c.Call.StaticCallee()
	if callee == nil {
		return nil
	}
	if contextFunc(callee) == "WithValue" {
		if argIdx == 2 {
			return []int{0}
		}
		return nil
	}
	paramIdx := argIdx
	if isBoundMethodWrapper(callee) {
		paramIdx++
	}
	pairs := st.contextReturnOf(callee)
	if len(pairs) == 0 {
		return nil
	}
	var out []int
	for _, p := range pairs {
		if p.A == paramIdx && !slices.Contains(out, p.B) {
			out = append(out, p.B)
		}
	}
	return out
}

func (u *contextUses) callResultsStay(c *ssa.Call, fn *ssa.Function, resIndices []int) bool {
	if len(resIndices) == 0 {
		return false
	}
	nRes := c.Call.Signature().Results().Len()
	if nRes == 0 {
		return false
	}
	if nRes == 1 {
		for _, idx := range resIndices {
			if idx != 0 {
				return false
			}
		}
		return u.stays(c, fn)
	}
	if c.Referrers() == nil {
		return true
	}
	want := map[int]bool{}
	for _, idx := range resIndices {
		if idx < 0 || idx >= nRes {
			return false
		}
		want[idx] = true
	}
	for _, r := range *c.Referrers() {
		ext, ok := r.(*ssa.Extract)
		if !ok {
			return false
		}
		if want[ext.Index] && !u.stays(ext, fn) {
			return false
		}
	}
	return true
}

// contextFunc is the name of fn if it is a function of package context.
func contextFunc(fn *ssa.Function) string {
	if fn == nil {
		return ""
	}
	obj, ok := fn.Object().(*types.Func)
	if !ok || obj.Pkg() == nil || obj.Pkg().Path() != "context" || obj.Signature().Recv() != nil {
		return ""
	}
	return obj.Name()
}

func isNamedIn(t types.Type, pkg, name string) bool {
	n, ok := types.Unalias(t).(*types.Named)
	return ok && n.Obj().Name() == name && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == pkg
}

func isContextType(t types.Type) bool { return isNamedIn(t, "context", "Context") }

func isRequestPtr(t types.Type) bool {
	p, ok := types.Unalias(t).(*types.Pointer)
	return ok && isNamedIn(p.Elem(), "net/http", "Request")
}

// stays reports whether v, a value of fn that leads to the context or to what is in it, goes nowhere
// that is not known.
func (u *contextUses) stays(v ssa.Value, fn *ssa.Function) bool {
	if u.seen[v] {
		return true
	}
	u.seen[v] = true
	if b, ok := v.Type().Underlying().(*types.Basic); ok && b.Kind() != types.UnsafePointer {
		return true
	}
	if v.Referrers() == nil {
		return false
	}
	for _, r := range *v.Referrers() {
		if u.steps++; u.steps > contextUseBudget || !u.use(v, r, fn) {
			return false
		}
	}
	return true
}

func (u *contextUses) use(v ssa.Value, r ssa.Instruction, fn *ssa.Function) bool {
	switch x := r.(type) {
	case *ssa.DebugRef, *ssa.BinOp:
		return true
	case *ssa.FieldAddr:
		// A request's context is in a field that only package net/http can name.
		return isRequestPtr(x.X.Type()) || u.stays(x, fn)
	case *ssa.Phi, *ssa.ChangeInterface, *ssa.ChangeType, *ssa.MakeInterface, *ssa.TypeAssert, *ssa.Extract,
		*ssa.Field, *ssa.Index, *ssa.IndexAddr, *ssa.Slice, *ssa.Lookup:
		return u.stays(r.(ssa.Value), fn)
	case *ssa.UnOp:
		return x.Op == token.MUL && u.stays(x, fn)
	case *ssa.Store:
		if x.Val != v {
			return true
		}
		// Into a variable, an array or a struct that this function made.
		addr := x.Addr
		for {
			if fa, ok := addr.(*ssa.FieldAddr); ok {
				addr = fa.X
			} else if ia, ok := addr.(*ssa.IndexAddr); ok {
				addr = ia.X
			} else {
				break
			}
		}
		a, ok := addr.(*ssa.Alloc)
		return ok && u.stays(a, fn)
	case *ssa.MakeClosure:
		f := x.Fn.(*ssa.Function)
		for i, b := range x.Bindings {
			if b == v && !u.stays(f.FreeVars[i], f) {
				return false
			}
		}
		return u.stays(x, fn)
	case *ssa.Call:
		return u.call(v, x, x, fn)
	case *ssa.Defer:
		return u.call(v, x, nil, fn)
	case *ssa.Return:
		if u.retFn == nil || fn != u.retFn || (!isContextType(v.Type()) && !isRequestPtr(v.Type())) {
			return false
		}
		matched := false
		for i, res := range x.Results {
			if res == v {
				if u.returned == nil {
					u.returned = map[int]bool{}
				}
				u.returned[i] = true
				matched = true
			}
		}
		return matched
	}
	return false
}

// call reports whether v stays where it is known in the call ins, which has v as an argument, the
// receiver or the called function. result is the call's result, or nil for a deferred call.
func (u *contextUses) call(v ssa.Value, ins ssa.CallInstruction, result *ssa.Call, fn *ssa.Function) bool {
	cc := ins.Common()
	kept := func() bool { return result == nil || u.stays(result, fn) }
	if b, ok := cc.Value.(*ssa.Builtin); ok {
		return b.Name() == "len" || b.Name() == "cap"
	}
	if cc.IsInvoke() {
		if cc.Value == v {
			// The context's own methods: only Value leads to what is in it.
			return isContextType(v.Type()) && !passes(cc.Args, v) && (cc.Method.Name() != "Value" || kept())
		}
		return cc.Method.Name() == "ServeHTTP" && isNamedIn(cc.Value.Type(), "net/http", "Handler") &&
			u.handler(v, cc.Value, cc.Args, cc, fn)
	}
	callee := cc.StaticCallee()
	if callee == nil {
		return cc.Value != v && isNamedIn(cc.Value.Type(), "net/http", "HandlerFunc") && u.handler(v, cc.Value, cc.Args, cc, fn)
	}
	if body := u.body(callee); body != nil {
		// What the function returns is not followed (use): it returns nothing of the context's.
		return u.into(v, cc.Args, body, 0)
	}
	if isConcreteServeHTTP(callee) && len(cc.Args) == 3 && cc.Args[0] != v && cc.Args[2] == v {
		return u.handler(v, cc.Args[0], cc.Args[1:], cc, fn)
	}
	switch contextFunc(callee) {
	case "WithValue":
		return v == cc.Args[1] || kept()
	case "Cause":
		return true
	case "WithCancel", "WithCancelCause", "WithDeadline", "WithDeadlineCause", "WithTimeout", "WithTimeoutCause":
		if result == nil {
			return true
		}
		for _, r := range *result.Referrers() {
			if x, ok := r.(*ssa.Extract); ok && x.Index == 0 && !u.stays(x, fn) {
				return false
			}
		}
		return true
	case "WithoutCancel":
		return kept()
	}
	if obj, ok := callee.Object().(*types.Func); ok {
		switch obj.FullName() {
		case "(*net/http.Request).WithContext", "(*net/http.Request).Clone", "(*net/http.Request).Context":
			return kept()
		}
	}
	return false
}

func passes(args []ssa.Value, v ssa.Value) bool {
	for _, a := range args {
		if a == v {
			return true
		}
	}
	return false
}

// into follows v, where it is one of args, into body, whose parameters begin with skip others.
func (u *contextUses) into(v ssa.Value, args []ssa.Value, body *ssa.Function, skip int) bool {
	if len(body.Params) != len(args)+skip {
		return false
	}
	for i, a := range args {
		if a == v && !u.stays(body.Params[i+skip], body) {
			return false
		}
	}
	return true
}

// body is the function of this package that fn is, or nil.
func (u *contextUses) body(fn *ssa.Function) *ssa.Function {
	if o := fn.Origin(); o != nil {
		fn = o
	}
	top := fn
	for top.Parent() != nil {
		top = top.Parent()
	}
	if len(fn.Blocks) == 0 || top.Pkg == nil || top.Pkg.Pkg != u.st.pass.Pkg {
		return nil
	}
	return fn
}

// isConcreteServeHTTP reports whether callee is a concrete method matching
// ServeHTTP(http.ResponseWriter, *http.Request).
func isConcreteServeHTTP(callee *ssa.Function) bool {
	if callee == nil {
		return false
	}
	obj, ok := callee.Object().(*types.Func)
	if !ok || obj.Name() != "ServeHTTP" {
		return false
	}
	sig := obj.Signature()
	return sig.Recv() != nil &&
		sig.Results().Len() == 0 &&
		sig.Params().Len() == 2 &&
		isNamedIn(sig.Params().At(0).Type(), "net/http", "ResponseWriter") &&
		isRequestPtr(sig.Params().At(1).Type())
}

// handler reports whether the http.Handler, http.HandlerFunc, or concrete ServeHTTP receiver h
// called by cc is done with the request v when it returns. Those that it is known to be are
// followed. One that is not known is trusted, unless it comes from a variable, a map or a slice of
// this package, or is http.TimeoutHandler's, which leaves a goroutine running.
func (u *contextUses) handler(v ssa.Value, h ssa.Value, args []ssa.Value, cc *ssa.CallCommon, fn *ssa.Function) bool {
	if !isRequestPtr(v.Type()) || ownHandler(h, map[ssa.Value]bool{}) {
		return false
	}
	q := u.st.ask()
	leaves, _ := q.origins(fn, h)
	if q.cut {
		return false
	}
	for _, l := range leaves {
		if ownHandler(l.v, map[ssa.Value]bool{}) {
			return false
		}
		f, _ := l.v.(*ssa.Function)
		if mc, ok := l.v.(*ssa.MakeClosure); ok {
			f = mc.Fn.(*ssa.Function)
		}
		if f == nil {
			continue // boxed, or where the walk ended
		}
		if body := u.body(f); body == nil || !u.into(v, args, body, 0) {
			return false
		}
	}
	if !cc.IsInvoke() {
		return true
	}
	targets, spawns, complete, cut := u.st.interfaceCallTargets(fn, cc)
	if cut || len(spawns) > 0 || complete && len(targets) == 0 {
		return false
	}
	for _, t := range targets {
		if body := u.body(t); body == nil || !u.into(v, args, body, 1) {
			return false
		}
	}
	return true
}

// ownHandler reports whether the handler v comes from a package variable, a map, a slice or
// http.TimeoutHandler.
func ownHandler(v ssa.Value, seen map[ssa.Value]bool) bool {
	if seen[v] {
		return false
	}
	seen[v] = true
	switch x := v.(type) {
	case *ssa.Global, *ssa.Lookup, *ssa.Index, *ssa.IndexAddr, *ssa.Next:
		return true
	case *ssa.Call:
		f := x.Call.StaticCallee()
		if f == nil {
			return false
		}
		obj, ok := f.Object().(*types.Func)
		return ok && obj.FullName() == "net/http.TimeoutHandler"
	case *ssa.Extract:
		return ownHandler(x.Tuple, seen)
	case *ssa.ChangeType:
		return ownHandler(x.X, seen)
	case *ssa.ChangeInterface:
		return ownHandler(x.X, seen)
	case *ssa.MakeInterface:
		return ownHandler(x.X, seen)
	case *ssa.TypeAssert:
		return ownHandler(x.X, seen)
	case *ssa.FieldAddr:
		return ownHandler(x.X, seen)
	case *ssa.Field:
		return ownHandler(x.X, seen)
	case *ssa.UnOp:
		return ownHandler(x.X, seen)
	case *ssa.Phi:
		return slices.ContainsFunc(x.Edges, func(e ssa.Value) bool { return ownHandler(e, seen) })
	case *ssa.FreeVar:
		f := x.Parent()
		i := slices.Index(f.FreeVars, x)
		if f.Referrers() == nil {
			return false
		}
		for _, r := range *f.Referrers() {
			if mc, ok := r.(*ssa.MakeClosure); ok && mc.Fn == f && ownHandler(mc.Bindings[i], seen) {
				return true
			}
		}
	case *ssa.Alloc:
		for _, r := range *x.Referrers() {
			if s, ok := r.(*ssa.Store); ok && s.Addr == x && ownHandler(s.Val, seen) {
				return true
			}
		}
	}
	return false
}

// checkKept checks a value that context.WithValue stores in a context that stays with this goroutine.
// Uses of the value after that are fine, but not one that lets another goroutine have it, since what
// has the context may read or write the value at the same time.
func (st *state) checkKept(g *graph, t transfer, reg map[*node]bool) {
	leaves := map[ssa.Instruction]event{}
	hasGlobalEscape := false
	for c := range reg {
		for _, e := range c.Data {
			if (e.kind == evEscape || e.kind == evTransfer) && e.instr != nil && !g.keptAt[e.instr] {
				if old, ok := leaves[e.instr]; !ok || e.desc < old.desc {
					leaves[e.instr] = e
				}
			} else if e.kind == evEscape && e.instr == nil && e.global != nil {
				hasGlobalEscape = true
			}
		}
	}
	if hasGlobalEscape {
		classVals := g.ensureClassVals()
		for c := range reg {
			for _, v := range classVals[c] {
				if v.Referrers() == nil {
					continue
				}
				for _, r := range *v.Referrers() {
					s, ok := r.(*ssa.Store)
					if !ok || s.Val != v {
						continue
					}
					if gv := globalOfAddr(s.Addr); gv != nil {
						e := ev(evEscape, s, "stored in package variable "+gv.Name())
						if old, ok := leaves[s]; !ok || e.desc < old.desc {
							leaves[s] = e
						}
					}
				}
			}
		}
	}
	if len(leaves) == 0 {
		return
	}
	made := g.madeAgainAt(t.instr, reg)
	after := g.reached(t.instr, made)
	for ins, e := range leaves {
		d, deferred := ins.(*ssa.Defer)
		if deferred && e.kind == evEscape && st.isSyncDeferredClosure(d) {
			continue
		}
		if after(ins) || deferred && g.reached(ins, made)(t.instr) {
			st.report(posOfWithGraph(g, ins, t.instr), UseAfter, fmt.Sprintf("%s is used after it was %s%s: it is %s while the context may still lead to it",
				describe(t.v), t.what, st.at(t.pos), e.desc))
		}
	}
}

// isSyncDeferredClosure reports whether d defers a closure literal that runs synchronously on the
// same goroutine without spawning goroutines, sending on channels, or performing non-kept transfers.
func (st *state) isSyncDeferredClosure(d *ssa.Defer) bool {
	if d == nil || d.Call.IsInvoke() {
		return false
	}
	var f *ssa.Function
	switch v := d.Call.Value.(type) {
	case *ssa.MakeClosure:
		f, _ = v.Fn.(*ssa.Function)
	case *ssa.Function:
		if v.Parent() != nil {
			f = v
		}
	}
	if f == nil || len(f.Blocks) == 0 {
		return false
	}
	for _, b := range f.Blocks {
		for _, ins := range b.Instrs {
			switch ins.(type) {
			case *ssa.Go, *ssa.Send:
				return false
			}
		}
	}
	sum := st.summary(f)
	if sum.pessimistic || sum.hasAnySpawn() {
		return false
	}
	for i := range sum.transferParam {
		if sum.transferKind(i) != transferNone {
			return false
		}
	}
	for j := range f.FreeVars {
		if sum.transfersFree(j) {
			return false
		}
	}
	fg := st.graphOf(f)
	for _, tr := range fg.transfers {
		if !tr.kept {
			return false
		}
	}
	return true
}

func globalOfAddr(addr ssa.Value) *ssa.Global {
	for {
		switch x := addr.(type) {
		case *ssa.Global:
			return x
		case *ssa.FieldAddr:
			addr = x.X
		case *ssa.IndexAddr:
			addr = x.X
		default:
			return nil
		}
	}
}

// goesRound reports whether a phi in a loop, one that merges the branches of an if in its body too, holds
// some of the memory reg. What is stored in one round may then be handed on in another, and its context
// may be in use still: such a value is judged as after any other store.
func (g *graph) goesRound(reg map[*node]bool) bool {
	classVals, cfg := g.ensureClassVals(), g.ensureReach()
	for c := range reg {
		for _, v := range classVals[c] {
			if phi, ok := v.(*ssa.Phi); ok && slices.ContainsFunc(phi.Block().Preds, func(p *ssa.BasicBlock) bool {
				return cfg.reaches(phi.Block(), p)
			}) {
				return true
			}
		}
	}
	return false
}

// madeAgainAt is an instruction that every way back to s passes and that makes all of the memory reg
// anew, or nil: the first of the values of reg, if s and all the others come after it.
func (g *graph) madeAgainAt(s ssa.Instruction, reg map[*node]bool) ssa.Instruction {
	var first ssa.Instruction
	var all []ssa.Instruction
	classVals := g.ensureClassVals()
	for c := range reg {
		for _, v := range classVals[c] {
			def, ok := v.(ssa.Instruction)
			if !ok {
				return nil
			}
			all = append(all, def)
			if def != s && g.dominates(def, s) && (first == nil || g.dominates(def, first)) {
				first = def
			}
		}
	}
	for _, def := range all {
		if first == nil || def != first && !g.dominates(first, def) {
			return nil
		}
	}
	return first
}

// reached tells which instructions control can get to from just after from without passing stop.
func (g *graph) reached(from, stop ssa.Instruction) func(ssa.Instruction) bool {
	got := map[ssa.Instruction]bool{}
	if g.hasInlined() {
		cfg := g.ensureReach()
		seen := map[int]bool{}
		var visit func(seg, at int)
		visit = func(seg, at int) {
			for _, ins := range cfg.segs[seg].b.Instrs[at:cfg.segs[seg].to] {
				got[ins] = true
				if ins == stop {
					return
				}
			}
			for _, s := range cfg.segSuccs[seg] {
				if !seen[s] {
					seen[s] = true
					visit(s, cfg.segs[s].from)
				}
			}
		}
		visit(cfg.segOfInstr(g, from), g.idxOf(from)+1)
		return func(ins ssa.Instruction) bool { return got[ins] }
	}
	seen := map[*ssa.BasicBlock]bool{}
	var work []*ssa.BasicBlock
	scan := func(b *ssa.BasicBlock, instrs []ssa.Instruction) {
		for _, ins := range instrs {
			got[ins] = true
			if ins == stop {
				return
			}
		}
		for _, s := range b.Succs {
			if !seen[s] {
				seen[s] = true
				work = append(work, s)
			}
		}
	}
	b := from.Block()
	scan(b, b.Instrs[slices.Index(b.Instrs, from)+1:])
	for len(work) > 0 {
		b, work = work[len(work)-1], work[:len(work)-1]
		scan(b, b.Instrs)
	}
	return func(ins ssa.Instruction) bool { return got[ins] }
}
