package ownership

import (
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/kinds"
	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// The summary that a promise of an interface method (iface.go) is held against. In two ways the usual one does not
// do for that.
//
// It says too much: all that a function literal captures counts as one memory, since whoever has the literal has
// all of it. So
//
//	func (l *log) Info(e *Event) { defer func() { l.n += e.N }() }
//
// joins e to l, though nothing of e is put in l. That is needed where the literal is stored or returned. Where it
// is only run (onlyRun), its own graph says what it joins and keeps.
//
// And it says too little: what a function value hands out, as an iterator does, is not known to be memory that the
// value captured. In
//
//	func (l *log) Info(e *Event) { for p := range e.All() { l.parts[p.ID] = p } }
//
// p is not seen to be of e. Here, all a function value returns or passes to a function it is given is taken to
// lead to all it captured, and all that is passed to it likewise (givenOut).
//
// Smaller differences: what append copies element by element is not joined to the result (copiesElems), and what is
// put in an error is taken to be kept (hidden).

// What FuncFact.Strict says of an argument.
const (
	strictSame  = iota // what the other fields say
	strictClean        // not kept, and not joined to another argument or a result
	strictLeaks        // may be kept or shared
	strictLinks        // may be kept in another argument or returned, though Links does not say so
)

func (g *graph) summary(fn *ssa.Function) *summary {
	if g.strict {
		return g.st.strictSummary(fn)
	}
	return g.st.summary(fn)
}

// strictSummary returns the summary of fn as a promise needs it. It is of use for what fn keeps and joins only.
func (st *state) strictSummary(fn *ssa.Function) *summary {
	if o := fn.Origin(); o != nil {
		fn = o
	}
	base := st.summary(fn)
	if base.pessimistic {
		return base
	}
	if m := methodBehind(fn); m != nil {
		return wrapperSummary(fn, m, st.strictSummary(m))
	}
	if s, known := st.strictSums[fn]; known {
		return s
	}
	if st.strictSums == nil {
		st.strictSums = map[*ssa.Function]*summary{}
	}
	if len(fn.Blocks) == 0 {
		st.strictSums[fn] = base.withStrict()
		return st.strictSums[fn]
	}
	if !st.needsStrict(fn) {
		st.strictSums[fn] = base
		return base
	}
	first := st.strictRound == nil
	st.strictRound = append(st.strictRound, fn)
	compute := func(fn *ssa.Function) *summary {
		if g := st.strictGraph(fn); g != nil {
			return summarise(fn, g, st)
		}
		return st.summary(fn)
	}
	// Functions that call each other start from nothing kept, and are gone over until no more is found.
	st.strictSums[fn] = optimistic(fn, st)
	st.strictSums[fn] = compute(fn)
	if !first {
		return st.strictSums[fn]
	}
	for round, changed := 0, len(st.strictRound) > 1 || callsItself(fn) || len(st.assumedOf) > 0; changed; round++ {
		changed = false
		st.strictGraphs, st.literalEffects = nil, nil
		for i := 0; i < len(st.strictRound); i++ {
			f := st.strictRound[i]
			was := st.strictSums[f]
			is := mergePessimistic(was, compute(f))
			changed = changed || !sameSummary(was, is)
			st.strictSums[f] = is
		}
		for i := 0; i < len(st.assumedOf); i++ { // the effects too were taken to be none at first
			f := st.assumedOf[i]
			was := st.assumed[f]
			is := st.literalEffect(f).merge(was)
			changed = changed || !is.equal(was)
			st.assumed[f] = is
		}
		// What is found only grows, and there is only so much to find. Should it take very long, no literal
		// counts as only run.
		st.strictCut = st.strictCut || round > maxStrictRounds
	}
	st.strictRound, st.strictGraphs, st.literalEffects, st.assumed, st.assumedOf, st.strictCut = nil, nil, nil, nil, nil, false
	return st.strictSums[fn]
}

const maxStrictRounds = 50

// handsMemory reports whether cc returns anything that is not shareable.
func (st *state) handsMemory(cc *ssa.CallCommon) bool {
	for v := range cc.Signature().Results().Variables() {
		if !st.cls.Shareable(v.Type()) {
			return true
		}
	}
	return false
}

func callsItself(fn *ssa.Function) bool {
	found := false
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		if c, ok := ins.(ssa.CallInstruction); ok && c.Common().StaticCallee() != nil {
			found = found || canonicalBodyFn(c.Common().StaticCallee()) == canonicalBodyFn(fn)
		}
	})
	return found
}

// withStrict returns s, the summary of a function of another package, with what its strict part says.
func (s *summary) withStrict() *summary {
	if len(s.strict) == 0 {
		return s
	}
	c := *s
	c.leakParam = slices.Clone(s.leakParam)
	clean := func(i int) bool { return i < len(s.strict) && s.strict[i] == strictClean }
	for i := range c.leakParam {
		if i < len(s.strict) && s.strict[i] != strictSame {
			c.leakParam[i] = s.strict[i] != strictClean // with strictLinks, a caller does not know to what it is joined
		}
	}
	c.links = slices.DeleteFunc(slices.Clone(s.links), func(l Link) bool { return l.A != l.B && (clean(l.A) || clean(l.B)) })
	return &c
}

// strictDiff returns FuncFact.Strict of fn, whose summary is s.
func (st *state) strictDiff(fn *ssa.Function, s *summary) []byte {
	strict := st.strictSummary(fn)
	if strict == s || strict.pessimistic {
		return nil
	}
	keeps := func(s *summary, i int) bool { return s.leaks(i) || s.spawns(i) || s.isIso(i) }
	// more: the strict one joins i to something that s does not say.
	more := func(i int) bool {
		return slices.ContainsFunc(strict.links, func(l Link) bool { return (l.A == i) != (l.B == i) && !slices.Contains(s.links, l) })
	}
	out := make([]byte, len(fn.Params))
	for i := range out {
		was, is := noEscapeViolation(s, i), noEscapeViolation(strict, i)
		switch {
		case was != "" && is == "":
			out[i] = strictClean
		case keeps(strict, i) && !keeps(s, i):
			out[i] = strictLeaks
		case !keeps(s, i) && (was == "" && is != "" || more(i)):
			out[i] = strictLinks
		}
	}
	if !slices.ContainsFunc(out, func(b byte) bool { return b != strictSame }) {
		return nil
	}
	return out
}

// needsStrict reports whether the strict summary of fn may differ from the other: whether fn, or a function it
// calls, does one of the things that they see differently.
func (st *state) needsStrict(fn *ssa.Function) bool {
	if st.strictNeeds == nil {
		st.strictNeeds = map[*ssa.Function]bool{}
	}
	seen := map[*ssa.Function]bool{}
	var walk func(fn *ssa.Function) bool
	walk = func(fn *ssa.Function) bool {
		if o := fn.Origin(); o != nil {
			fn = o
		}
		if needs, known := st.strictNeeds[fn]; known || seen[fn] {
			return needs
		}
		seen[fn] = true
		if len(fn.Blocks) == 0 {
			return len(st.summary(fn).strict) > 0
		}
		needs := false
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			if needs {
				return
			}
			if _, ok := ins.(*ssa.MakeClosure); ok || st.hidden(ins) != nil {
				needs = true
				return
			}
			c, ok := ins.(ssa.CallInstruction)
			if !ok {
				return
			}
			cc := c.Common()
			if cc.IsInvoke() { // a new result of known methods is not taken as new otherwise
				targets, _, _, _ := st.interfaceCallTargets(fn, cc)
				needs = len(targets) > 0 && st.handsMemory(cc) || slices.ContainsFunc(targets, walk)
				return
			}
			callee := cc.StaticCallee()
			b, builtin := cc.Value.(*ssa.Builtin)
			if builtin && copiesElems(st.cls, b, cc.Args) {
				needs = true
				return
			}
			needs = slices.ContainsFunc(cc.Args, func(a ssa.Value) bool { return st.handsOut(a.Type(), 0) }) ||
				callee == nil && !builtin && st.handsOut(cc.Value.Type(), 0) || callee != nil && walk(callee)
		})
		if needs {
			st.strictNeeds[fn] = true
		}
		return needs
	}
	if walk(fn) {
		return true
	}
	for f := range seen { // none that fn calls does so either
		st.strictNeeds[f] = false
	}
	return false
}

// copiesElems reports whether b, called with args, is an append of elements that lead to no memory.
func copiesElems(cls *kinds.Classifier, b *ssa.Builtin, args []ssa.Value) bool {
	return b.Name() == "append" && len(args) == 2 && cls.Shareable(elemType(args[0].Type()))
}

// hidden returns the value that ins puts in an error, or in another interface type taken to be shareable, though it
// leads to memory. What becomes of that is not followed. nil if ins is something else.
func (st *state) hidden(ins ssa.Instruction) ssa.Value {
	if m, ok := ins.(*ssa.MakeInterface); ok && st.cls.Shareable(m.Type()) && !st.cls.Shareable(m.X.Type()) {
		if new, ok := m.X.(*ssa.Alloc); ok {
			if t, ok := new.Type().Underlying().(*types.Pointer).Elem().Underlying().(*types.Struct); ok {
				held := false
				for f := range t.Fields() {
					held = held || !st.cls.Shareable(f.Type())
				}
				if !held {
					return nil // a new value that holds no memory of others
				}
			}
		}
		return m.X
	}
	return nil
}

// handsOut reports whether memory may get out of, or into, what a function value of type t captured by a call of
// it, or of one in a slice or array of type t. It says so where the type goes deeper than it looks.
func (st *state) handsOut(t types.Type, depth int) bool {
	switch u := t.Underlying().(type) {
	case *types.Slice:
		return depth > 3 || st.handsOut(u.Elem(), depth+1)
	case *types.Array:
		return depth > 3 || st.handsOut(u.Elem(), depth+1)
	case *types.Signature:
		if depth > 3 {
			return true
		}
		for _, tuple := range []*types.Tuple{u.Params(), u.Results()} {
			for v := range tuple.Variables() {
				if _, isFunc := v.Type().Underlying().(*types.Signature); isFunc {
					if st.handsOut(v.Type(), depth+1) {
						return true
					}
				} else if !st.cls.Shareable(v.Type()) {
					return true
				}
			}
		}
	}
	return false
}

// strictGraph returns the graph of fn for strictSummary, or nil if it is being built.
func (st *state) strictGraph(fn *ssa.Function) *graph {
	g, known := st.strictGraphs[fn]
	if !known {
		if st.strictGraphs == nil {
			st.strictGraphs = map[*ssa.Function]*graph{}
		}
		st.strictGraphs[fn] = nil
		g = st.buildGraphOf(fn, true)
		st.strictGraphs[fn] = g
	}
	return g
}

// literalEffect is what running a function literal does with the values it is given: its parameters, and its
// captured variables.
type literalEffect struct {
	keepsParam []bool // may be kept or shared
	keepsFree  []bool
	// joins are the pairs whose memory it joins, with the depths where they meet. A captured variable has the
	// number of parameters added.
	joins []Link
}

// keeps reports whether running the literal may keep captured variable j. sum is the literal's summary, which
// answers for one that is not known to be only run.
func (e *literalEffect) keeps(sum *summary, j int) bool {
	if e == nil {
		return sum.freeLeaks(j)
	}
	return e.keepsFree[j]
}

// merge returns what either says. nil stands for a literal whose effect is not known.
func (e *literalEffect) merge(o *literalEffect) *literalEffect {
	if e == nil || o == nil {
		return nil
	}
	return &literalEffect{orInto(e.keepsParam, o.keepsParam), orInto(e.keepsFree, o.keepsFree), mergeLinks(e.joins, o.joins)}
}

func (e *literalEffect) equal(o *literalEffect) bool {
	if e == nil || o == nil {
		return e == o
	}
	return slices.Equal(e.keepsParam, o.keepsParam) && slices.Equal(e.keepsFree, o.keepsFree) && slices.Equal(e.joins, o.joins)
}

// literalEffect returns the effect of fn, or nil if it is not known. For a literal that calls itself, directly or
// through others, it is needed for its own graph: then it is what is found so far, which is nothing at first, and
// strictSummary goes over it all until no more is found.
func (st *state) literalEffect(fn *ssa.Function) *literalEffect {
	if e, known := st.literalEffects[fn]; known {
		return e
	}
	if st.strictCut || st.summary(fn).pessimistic {
		return nil
	}
	g := st.strictGraph(fn)
	if g == nil { // it is being built
		if e, asked := st.assumed[fn]; asked {
			return e
		}
		if st.assumed == nil {
			st.assumed = map[*ssa.Function]*literalEffect{}
		}
		e := &literalEffect{keepsParam: make([]bool, len(fn.Params)), keepsFree: make([]bool, len(fn.FreeVars))}
		st.assumed[fn] = e
		st.assumedOf = append(st.assumedOf, fn)
		return e
	}
	e := &literalEffect{}
	var nodes []*node
	keeps := func(n *node) bool {
		return n != nil && regionHas(g, n, func(e event) bool {
			switch e.kind {
			case evWrite, evRead, evReflectStruct, evRelease, evReturn:
				return false
			case evForeign:
				return e.param < 0 && e.free < 0
			}
			return true
		})
	}
	for _, p := range fn.Params {
		n := g.val(p)
		nodes = append(nodes, n)
		e.keepsParam = append(e.keepsParam, keeps(n))
	}
	for _, v := range fn.FreeVars {
		n := g.val(v)
		nodes = append(nodes, n)
		e.keepsFree = append(e.keepsFree, keeps(n))
	}
	for i, a := range nodes {
		for j, b := range nodes[:i] {
			if a != nil && b != nil {
				if d, d2, ok := g.meetDepth(a, b); ok {
					e.joins = append(e.joins, newLink(i, d, j, d2))
				}
			}
		}
	}
	e.joins = mergeLinks(nil, e.joins)
	if st.literalEffects == nil {
		st.literalEffects = map[*ssa.Function]*literalEffect{}
	}
	st.literalEffects[fn] = e
	return e
}

// onlyRun returns the effect of literal mc if g is strict and all that is done with mc is to call it, in a function
// it is given to that only calls it, as the body of a range over a function, or by way of a local variable, as a
// literal that calls itself is; and it returns no memory. Otherwise nil.
func (g *graph) onlyRun(mc *ssa.MakeClosure) *literalEffect {
	if !g.strict || !g.st.onlyCalled(mc, map[ssa.Value]bool{}) {
		return nil
	}
	return g.st.literalEffect(mc.Fn.(*ssa.Function))
}

// onlyCalled is the question of onlyRun. What is in seen is being asked about: a literal that calls itself is only
// called if nothing else is done with it.
func (st *state) onlyCalled(mc *ssa.MakeClosure, seen map[ssa.Value]bool) bool {
	fn, ok := mc.Fn.(*ssa.Function)
	if !ok || len(fn.Blocks) == 0 || fn.Parent() == nil {
		return false
	}
	if seen[mc] {
		return true
	}
	seen[mc] = true
	for v := range fn.Signature.Results().Variables() {
		if !st.cls.Shareable(v.Type()) {
			return false
		}
	}
	in := &graph{st: st, fn: mc.Parent()}
	for _, r := range *mc.Referrers() {
		switch r := r.(type) {
		case *ssa.DebugRef:
		case *ssa.Call, *ssa.Defer:
			cc := r.(ssa.CallInstruction).Common()
			// The body of a range over a function panics if it is called after the loop.
			if cc.Value != mc && !in.isSyncCallArg(r, cc, mc) && !(rangeOverFuncClosure(cc) == mc && fn.Synthetic == "range-over-func yield") {
				return false
			}
		case *ssa.Store:
			if _, local := r.Addr.(*ssa.Alloc); !local || !st.heldToCall(r.Addr, seen) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// heldToCall reports whether all that is done with the variable at addr is to set it where it is declared and to call
// what is in it, there or in literals that are only called themselves.
func (st *state) heldToCall(addr ssa.Value, seen map[ssa.Value]bool) bool {
	if seen[addr] {
		return true
	}
	seen[addr] = true
	for _, r := range *addr.Referrers() {
		switch r := r.(type) {
		case *ssa.DebugRef:
		case *ssa.Store:
			if _, local := addr.(*ssa.Alloc); !local || r.Addr != addr {
				return false
			}
		case *ssa.UnOp:
			for _, use := range *r.Referrers() {
				switch use := use.(type) {
				case *ssa.DebugRef:
				case *ssa.BinOp:
					if !isNilCheck(use, r) {
						return false
					}
				case *ssa.Call, *ssa.Defer:
					cc := use.(ssa.CallInstruction).Common()
					if cc.Value != r || slices.Contains(cc.Args, ssa.Value(r)) {
						return false
					}
				default:
					return false
				}
			}
		case *ssa.MakeClosure:
			if !st.onlyCalled(r, seen) {
				return false
			}
			for j, b := range r.Bindings {
				if b == addr && !st.heldToCall(r.Fn.(*ssa.Function).FreeVars[j], seen) {
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}

// ranBy returns the literals that call cc of a function value runs, with their effects, if they are all that it may
// run and all are only run. Otherwise nil.
func (g *graph) ranBy(cc *ssa.CallCommon) map[*ssa.MakeClosure]*literalEffect {
	if !g.strict || cc.IsInvoke() || cc.StaticCallee() != nil {
		return nil
	}
	if _, load := cc.Value.(*ssa.UnOp); !load {
		return nil
	}
	targets, all := g.st.calledFunctions(g.fn, cc.Value)
	if !all {
		return nil
	}
	ran := map[*ssa.MakeClosure]*literalEffect{}
	for _, t := range targets {
		if t.mc == nil {
			return nil
		}
		e := g.onlyRun(t.mc)
		if e == nil {
			return nil
		}
		ran[t.mc] = e
	}
	return ran
}

// capturedAs returns the value of g's function that is captured variable j of mc, which may be made in another
// function around the same variables. known is false if there is none.
func (g *graph) capturedAs(mc *ssa.MakeClosure, j int) (v ssa.Value, known bool) {
	if mc.Parent() == g.fn {
		return mc.Bindings[j], true
	}
	cell := cellOfFreeVar(mc.Fn.(*ssa.Function).FreeVars[j])
	if cell == nil {
		return nil, false
	}
	if cell.Parent() == g.fn {
		return cell, true
	}
	for _, fv := range g.fn.FreeVars {
		if cellOfFreeVar(fv) == cell {
			return fv, true
		}
	}
	return nil, false
}

// onlyRuns returns sum, the summary of the callee of static call cc, without what it says of arguments that are
// functions which the callee only calls, and which take and return no memory. Generic code may be taken to hand
// out memory of such an argument: slices.Sorted returns what seq yields, which here is strings.
func (g *graph) onlyRuns(cc *ssa.CallCommon, callee *ssa.Function, sum *summary) *summary {
	if !g.strict {
		return sum
	}
	var out *summary
	for i, a := range cc.Args {
		if _, isFunc := a.Type().Underlying().(*types.Signature); !isFunc || g.st.handsOut(a.Type(), 0) || !g.st.summary(callee).syncCalls(i) {
			continue
		}
		if out == nil {
			c := *sum
			out = &c
			out.leakParam = slices.Clone(sum.leakParam)
			out.links = slices.Clone(sum.links)
		}
		if i < len(out.leakParam) {
			out.leakParam[i] = false
		}
		out.links = slices.DeleteFunc(out.links, func(l Link) bool { return l.A == i || l.B == i })
	}
	if out == nil {
		return sum
	}
	return out
}

// givenOut joins, for a call in a strict graph, what a function value that is called or passed hands out with what
// it may be handed to, and applies what the literals that are run by the call do.
func (g *graph) givenOut(ins ssa.Instruction, cc *ssa.CallCommon, result ssa.Value) {
	if cc.IsInvoke() {
		return // promisedAt says what becomes of the arguments
	}
	if _, builtin := cc.Value.(*ssa.Builtin); builtin {
		return
	}
	callee := cc.StaticCallee()
	// from are the function values whose captured memory may be handed out; others all that it, or an argument, may
	// be handed to.
	var from, others []ssa.Value
	called := g.ranBy(cc)
	if callee == nil && called == nil && g.st.handsOut(cc.Value.Type(), 0) {
		from = append(from, cc.Value)
	}
	ran := map[*ssa.MakeClosure]*literalEffect{}
	for _, a := range cc.Args {
		if mc := unwrapClosureArg(a); mc != nil {
			if e := g.onlyRun(mc); e != nil {
				ran[mc] = e
				continue
			}
		}
		if g.val(a) == nil {
			continue
		}
		// A function of this package has a strict summary, which says what it does with each argument.
		if g.st.handsOut(a.Type(), 0) && (callee == nil || len(callee.Blocks) == 0) {
			from = append(from, a)
		} else {
			others = append(others, a)
		}
	}
	for _, f := range from {
		out := g.valAt(f, 1)
		if out == nil {
			continue
		}
		for _, o := range others {
			g.union(out, g.valAt(o, 1))
		}
		for _, f2 := range from {
			g.union(out, g.valAt(f2, 1))
		}
		if result == nil {
			continue
		}
		if cc.Signature().Results().Len() > 1 {
			for i := range cc.Signature().Results().Len() {
				if x := extractOfResult(result, i); x != nil {
					g.union(g.val(x), out)
				}
			}
		} else {
			g.union(g.val(result), out)
		}
	}
	// What a literal is called with comes from the other arguments, or is what an iterator hands out.
	apply := func(mc *ssa.MakeClosure, e *literalEffect, params func(i int) []*node) {
		fn := mc.Fn.(*ssa.Function)
		keep := func(ns []*node) {
			for _, n := range ns {
				g.add(n, ev(evEscape, ins, "passed to a function literal that may retain or share it"))
			}
		}
		of := func(pos, depth int) (ns []*node, known bool) {
			if pos >= len(fn.Params) {
				v, known := g.capturedAs(mc, pos-len(fn.Params))
				if !known {
					return nil, false
				}
				return []*node{g.valAt(v, depth)}, true
			}
			ns = slices.Clone(params(pos))
			for i := range ns {
				for d := depth; d > 0 && ns[i] != nil; d-- {
					ns[i] = g.pointee(ns[i])
				}
			}
			return ns, true
		}
		for _, l := range e.joins {
			as, known1 := of(l.A, l.DepthA)
			bs, known2 := of(l.B, l.DepthB)
			if !known1 || !known2 {
				// Joined to a variable that is not one of this function. What two of them have to do with each
				// other is for the function that makes the literal.
				if l.A < len(fn.Params) {
					keep(as)
				}
				if l.B < len(fn.Params) {
					keep(bs)
				}
				continue
			}
			for _, a := range as {
				for _, b := range bs {
					g.union(a, b)
				}
			}
		}
		for i, keeps := range e.keepsParam {
			if keeps {
				keep(params(i))
			}
		}
	}
	for mc, e := range ran {
		apply(mc, e, func(int) []*node {
			// Or it is memory of the callee's own, which stands below the literal here. What the callee does with
			// that is what its summary says of the literal.
			ns := []*node{g.valAt(mc, 1)}
			for _, v := range append(slices.Clone(from), others...) {
				ns = append(ns, g.valAt(v, 1))
			}
			return ns
		})
	}
	if mc, ok := cc.Value.(*ssa.MakeClosure); ok {
		if e := g.onlyRun(mc); e != nil {
			apply(mc, e, func(i int) []*node { return []*node{g.val(cc.Args[i])} })
		}
	}
	for mc, e := range called {
		apply(mc, e, func(i int) []*node { return []*node{g.val(cc.Args[i])} })
	}
}
