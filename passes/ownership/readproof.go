package ownership

import (
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/kinds"
	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// What a function does at most with memory it is given: the question sharedFrozen asks before it lets a value be
// read here and on a goroutine at the same time.
//
// A summary does not answer it. summary.writes says that a write was seen, along the forward pointee chain, so a
// write through a container that holds the memory, or by a function value that was handed it, is not in it.
// That is right for a report and wrong for the reason not to give one. Here everything counts as done
// unless each instruction the memory gets to is known not to do it: an interface call, a call of a function value
// that came from elsewhere, a function with no body and no fact, and reflection are all of effectAll.

// memEffect is a set of what may be done with memory.
type memEffect uint8

const (
	effectWrite  memEffect = 1 << iota // it may be written
	effectKeep                         // it may be put where it can be found later, other than in a result
	effectStart                        // it may be given to a goroutine
	effectReturn                       // a result may lead to it

	effectAll = effectWrite | effectKeep | effectStart | effectReturn
)

// memUse says what a value has to do with the memory that is asked about.
type memUse uint8

const (
	// useShared: the value leads to the memory. All that is reached from it counts.
	useShared memUse = 1 << iota
	// useHolder: the value leads to a new variable, array or map of the function that is asked about, or of a
	// caller. The memory was put in there: a write to the holder itself is none to the memory.
	useHolder
	// useClosure: the value is a function literal that captured the memory, what it does with it has been
	// counted, and nothing it returns leads to it.
	useClosure
)

// strongest returns the one use that says the most of u.
func (u memUse) strongest() memUse {
	switch {
	case u&useShared != 0 || u&(u-1) != 0:
		return useShared
	default:
		return u
	}
}

// The bits of a byte of FuncFact.Proven. Each says that something is not done with the argument.
const (
	provenNoWrite = 1 << iota
	provenNoKeep
	provenNoStart
	// The same for an argument that is a function literal, as useClosure has it.
	provenRunNoWrite
	provenRunNoKeep
	provenRunNoStart
	// argFills is no such proof: a literal that the function calls where it is written puts memory of the argument
	// into a result (fillsResult).
	argFills

	provenBits = 1<<iota - 1
)

type effectKey struct {
	fn   *ssa.Function
	i    int // index of a parameter, or of a free variable
	free bool
	use  memUse
}

// paramEffect returns what a call of fn may do with memory that argument i leads to.
func (st *state) paramEffect(fn *ssa.Function, i int, use memUse) memEffect {
	return st.effectOf(effectKey{fn: canonicalBodyFn(fn), i: i, use: use.strongest()})
}

// freeEffect returns what a call of the literal fn may do with memory that captured variable j leads to.
func (st *state) freeEffect(fn *ssa.Function, j int, use memUse) memEffect {
	return st.effectOf(effectKey{fn: canonicalBodyFn(fn), i: j, free: true, use: use.strongest()})
}

func (st *state) effectOf(k effectKey) memEffect {
	if e, ok := st.effects[k]; ok {
		return e
	}
	if n := len(st.effectStack); n > 0 && st.effectStack[n-1] == k {
		// The function calls itself with the memory in the same place: that does nothing that is not found
		// without it.
		return effectReturn
	}
	if slices.Contains(st.effectStack, k) {
		return effectAll
	}
	st.effectStack = append(st.effectStack, k)
	e := st.bodyEffect(k)
	st.effectStack = st.effectStack[:len(st.effectStack)-1]
	if st.effects == nil {
		st.effects = map[effectKey]memEffect{}
	}
	st.effects[k] = e
	return e
}

func (st *state) bodyEffect(k effectKey) memEffect {
	fn := k.fn
	if len(fn.Blocks) == 0 {
		if m := methodBehind(fn); m != nil {
			switch {
			case !isBoundMethodWrapper(fn):
				return st.paramEffect(m, k.i, k.use)
			case k.free:
				return st.paramEffect(m, 0, useShared)
			}
			return st.paramEffect(m, k.i+1, k.use)
		}
		if k.free {
			return effectAll
		}
		return st.importedEffect(fn, k.i, k.use)
	}
	w := &effectWalk{st: st, uses: map[ssa.Value]memUse{}}
	switch {
	case k.free && k.i < len(fn.FreeVars):
		w.mark(fn.FreeVars[k.i], k.use)
	case !k.free && k.i < len(fn.Params):
		w.mark(fn.Params[k.i], k.use)
	default:
		return effectAll
	}
	for len(w.todo) > 0 && w.found != effectAll {
		v := w.todo[len(w.todo)-1]
		w.todo = w.todo[:len(w.todo)-1]
		refs := v.Referrers()
		if refs == nil {
			return effectAll
		}
		for _, ref := range *refs {
			w.instr(ref)
		}
	}
	return w.found
}

// importedEffect is paramEffect of a function with no body here.
func (st *state) importedEffect(fn *ssa.Function, i int, use memUse) memEffect {
	obj, ok := fn.Object().(*types.Func)
	if !ok || obj.Pkg() == nil || obj.Pkg() == st.pass.Pkg || fn.Synthetic != "" && !strings.HasPrefix(fn.Synthetic, "from type information") {
		return effectAll
	}
	obj = obj.Origin()
	if o, ok := kinds.FuncOverrideFor(obj.FullName()); ok {
		if use == useClosure || i >= len(o.Leaks) || i >= len(o.Writes) || o.Leaks[i] {
			return effectAll
		}
		if o.Writes[i] {
			return effectWrite | effectReturn
		}
		return effectReturn
	}
	var f FuncFact
	if !st.pass.ImportObjectFact(obj, &f) || f.Unknown || i >= len(f.Proven) {
		return effectAll
	}
	p, e := f.Proven[i], effectReturn
	if use == useClosure {
		p /= provenRunNoWrite // argFills is then of no meaning
	}
	if p&provenNoWrite == 0 {
		e |= effectWrite
	}
	if p&provenNoKeep == 0 {
		e |= effectKeep
	}
	if p&provenNoStart == 0 {
		e |= effectStart
	}
	return e
}

// proven is FuncFact.Proven of fn, whose summary is s.
func (st *state) proven(fn *ssa.Function, s *summary) []byte {
	bits := func(e memEffect) byte {
		var b byte
		if e&effectWrite == 0 {
			b |= provenNoWrite
		}
		if e&effectKeep == 0 {
			b |= provenNoKeep
		}
		if e&effectStart == 0 {
			b |= provenNoStart
		}
		return b
	}
	out := make([]byte, len(fn.Params))
	for i, p := range fn.Params {
		if st.cls.Shareable(p.Type()) {
			continue
		}
		if !s.leaks(i) && st.fillsResult(fn, i) {
			out[i] = argFills
		}
		if !s.writes(i) || !s.leaks(i) { // else both are seen, and there is nothing to prove
			out[i] |= bits(st.paramEffect(fn, i, useShared))
		}
		if _, isFunc := p.Type().Underlying().(*types.Signature); isFunc {
			out[i] |= bits(st.paramEffect(fn, i, useClosure)) * provenRunNoWrite
		}
	}
	if !slices.ContainsFunc(out, func(b byte) bool { return b != 0 }) {
		return nil
	}
	return out
}

// effectWalk follows memory through one function, from the value it comes in by.
type effectWalk struct {
	st    *state
	uses  map[ssa.Value]memUse
	todo  []ssa.Value
	found memEffect
	// opaque are the values of an interface type that counts as shareable, such as error, which were loaded from
	// the memory. They matter only where one is asserted to be of a type that can be written.
	opaque map[ssa.Value]bool
}

func (w *effectWalk) mark(v ssa.Value, use memUse) {
	if use == 0 || w.uses[v]&use == use {
		return
	}
	w.uses[v] |= use
	w.todo = append(w.todo, v)
}

// loaded marks v, which was read from memory or handed back by a call, unless nothing of its type can be written.
func (w *effectWalk) loaded(v ssa.Value, use memUse) {
	switch {
	case use == 0:
	case !w.st.cls.Shareable(v.Type()) || holdsUnseen(v.Type(), map[types.Type]bool{}):
		w.mark(v, useShared)
	case types.IsInterface(v.Type()):
		w.markOpaque(v)
	}
}

func (w *effectWalk) markOpaque(v ssa.Value) {
	if w.opaque[v] {
		return
	}
	if w.opaque == nil {
		w.opaque = map[ssa.Value]bool{}
	}
	w.opaque[v] = true
	for _, ref := range *v.Referrers() {
		switch x := ref.(type) {
		case *ssa.TypeAssert:
			if x.CommaOk {
				w.mark(x, useShared)
			} else {
				w.loaded(x, useShared)
			}
		case *ssa.Phi:
			w.markOpaque(x)
		}
	}
}

// holdsUnseen reports whether t holds, or points to, a type of sync or sync/atomic that is safe to share and keeps
// values that need not be.
func holdsUnseen(t types.Type, seen map[types.Type]bool) bool {
	t = types.Unalias(t)
	if seen[t] {
		return false
	}
	seen[t] = true
	switch kinds.QualifiedName(t) {
	case "sync.Map", "sync.Pool", atomicPkg + ".Pointer", atomicPkg + ".Value":
		return true
	}
	switch u := t.Underlying().(type) {
	case *types.Pointer:
		return holdsUnseen(u.Elem(), seen)
	case *types.Slice:
		return holdsUnseen(u.Elem(), seen)
	case *types.Array:
		return holdsUnseen(u.Elem(), seen)
	case *types.Map:
		return holdsUnseen(u.Elem(), seen)
	case *types.Struct:
		for f := range u.Fields() {
			if holdsUnseen(f.Type(), seen) {
				return true
			}
		}
	}
	return false
}

func (w *effectWalk) instr(ins ssa.Instruction) {
	switch x := ins.(type) {
	case *ssa.DebugRef, *ssa.If, *ssa.BinOp:
	case *ssa.FieldAddr:
		w.mark(x, w.uses[x.X])
	case *ssa.IndexAddr:
		w.mark(x, w.uses[x.X])
	case *ssa.Slice:
		w.mark(x, w.uses[x.X])
	case *ssa.SliceToArrayPointer:
		w.mark(x, w.uses[x.X])
	case *ssa.ChangeType:
		w.mark(x, w.uses[x.X])
	case *ssa.ChangeInterface:
		w.mark(x, w.uses[x.X])
	case *ssa.MakeInterface:
		w.mark(x, w.uses[x.X])
	case *ssa.TypeAssert:
		w.mark(x, w.uses[x.X])
	case *ssa.Phi:
		for _, e := range x.Edges {
			w.mark(x, w.uses[e])
		}
	case *ssa.Convert:
		if isUnsafeOrUintptr(x.Type()) || isUnsafeOrUintptr(x.X.Type()) {
			w.found = effectAll
			return
		}
		if !w.st.cls.Shareable(x.Type()) {
			w.mark(x, w.uses[x.X])
		}
	case *ssa.UnOp:
		if x.Op != token.MUL {
			w.found = effectAll
			return
		}
		w.loaded(x, w.uses[x.X])
	case *ssa.Field:
		w.loaded(x, w.uses[x.X])
	case *ssa.Index:
		w.loaded(x, w.uses[x.X])
	case *ssa.Lookup:
		w.loaded(x, w.uses[x.X])
	case *ssa.Range:
		w.mark(x, w.uses[x.X])
	case *ssa.Next:
		w.mark(x, w.uses[x.Iter])
	case *ssa.Extract:
		w.loaded(x, w.uses[x.Tuple])
	case *ssa.Store:
		w.write(x.Addr)
		if w.uses[x.Val] != 0 {
			w.putIn(x.Addr)
		}
	case *ssa.MapUpdate:
		w.write(x.Map)
		if w.uses[x.Key]|w.uses[x.Value] != 0 {
			w.putIn(x.Map)
		}
	case *ssa.Return:
		w.found |= effectReturn
	case *ssa.MakeClosure:
		w.closure(x)
	case *ssa.Call:
		if w.call(x.Common(), x)&effectReturn != 0 {
			w.loaded(x, useShared)
		}
	case *ssa.Defer:
		w.call(x.Common(), nil)
	case *ssa.Go:
		w.call(x.Common(), nil)
		w.found |= effectStart
	default: // a send, a panic, and whatever is not known here
		w.found = effectAll
	}
}

// write takes note of a write to what addr points to, a map or a variable.
func (w *effectWalk) write(addr ssa.Value) {
	if w.uses[addr]&^useHolder == 0 {
		return
	}
	if _, guarded := w.st.slotOf(addr); !guarded { // SAFE009 checks every access to guarded memory
		w.found |= effectWrite
	}
}

// putIn takes note that the memory is stored in what dst leads to. That is known not to be keeping it only
// where dst is new memory of this function, all of whose uses are then followed too, or where dst is what the
// function was given.
func (w *effectWalk) putIn(dst ssa.Value) {
	if !w.intoKnown(dst, map[ssa.Value]bool{}) {
		w.found |= effectKeep
	}
}

// intoKnown marks the memory that dst leads to as a holder, and reports whether that is all of it.
func (w *effectWalk) intoKnown(dst ssa.Value, seen map[ssa.Value]bool) bool {
	if seen[dst] {
		return true
	}
	seen[dst] = true
	switch x := dst.(type) {
	case *ssa.Alloc, *ssa.MakeMap, *ssa.MakeSlice:
		w.mark(dst, useHolder)
		return true
	case *ssa.Const:
		return x.IsNil()
	case *ssa.Parameter, *ssa.FreeVar:
		return w.uses[dst]&(useShared|useHolder) != 0
	case *ssa.FieldAddr:
		return w.intoKnown(x.X, seen)
	case *ssa.IndexAddr:
		return w.intoKnown(x.X, seen)
	case *ssa.Slice:
		return hasNoCapacity(x) || w.intoKnown(x.X, seen)
	case *ssa.ChangeType:
		return w.intoKnown(x.X, seen)
	case *ssa.Phi:
		for _, e := range x.Edges {
			if !w.intoKnown(e, seen) {
				return false
			}
		}
		return true
	case *ssa.Call:
		if b, ok := x.Call.Value.(*ssa.Builtin); ok && b.Name() == "append" {
			w.mark(x, useHolder)
			return w.intoKnown(x.Call.Args[0], seen)
		}
	}
	return false
}

// closure counts what the literal mc does with what it captured, whenever it runs.
func (w *effectWalk) closure(mc *ssa.MakeClosure) memEffect {
	fn, ok := mc.Fn.(*ssa.Function)
	if !ok {
		w.found = effectAll
		return effectAll
	}
	if onlyRangesMap(mc) {
		w.mark(mc, useClosure)
		return 0 // counted at the calls (mapRange)
	}
	var e memEffect
	for j, b := range mc.Bindings {
		if use := w.uses[b]; use != 0 {
			e |= w.st.freeEffect(fn, j, use)
		}
	}
	w.found |= e &^ effectReturn
	if e&effectReturn != 0 {
		w.mark(mc, useShared)
	} else {
		w.mark(mc, useClosure)
	}
	return e
}

// call counts what the call cc, with the result result, does, and returns it.
func (w *effectWalk) call(cc *ssa.CallCommon, result ssa.Value) memEffect {
	var e memEffect
	if b, ok := cc.Value.(*ssa.Builtin); ok {
		e = w.builtin(b, cc.Args, result)
		w.found |= e &^ effectReturn
		return e
	}
	callee := cc.StaticCallee()
	if m, f := mapRange(cc); m != nil && w.uses[m] != 0 {
		e = w.st.mapRangeEffect(f)
		w.found |= e
		// What the callback captured is counted where it is made.
		return e
	}
	if mc, ok := cc.Value.(*ssa.MakeClosure); ok && w.uses[mc] != 0 {
		e = w.closure(mc)
	} else if w.uses[cc.Value]&^useClosure != 0 {
		e = effectAll // a method of an interface value, or a function value, that leads to the memory
	}
	for i, a := range cc.Args {
		use := w.uses[a]
		switch {
		case use == 0 || w.st.locksOnly(callee, a):
		case cc.IsInvoke() || callee == nil:
			e = effectAll
		default:
			e |= w.st.paramEffect(callee, i, use)
		}
	}
	w.found |= e &^ effectReturn
	return e
}

// mapRange returns the map m and the callback f of m.Range(f), where m is a sync.Map, or nil. for k, v := range m.Range
// calls it too.
func mapRange(cc *ssa.CallCommon) (m, f ssa.Value) {
	isRange := func(fn *ssa.Function) bool {
		obj := ssaFuncObj(fn)
		return obj != nil && obj.FullName() == "(*sync.Map).Range"
	}
	switch v := cc.Value.(type) {
	case *ssa.Function:
		if len(cc.Args) == 2 && isRange(v) {
			return cc.Args[0], cc.Args[1]
		}
	case *ssa.MakeClosure:
		if fn := methodBehind(v.Fn.(*ssa.Function)); fn != nil && len(v.Bindings) == 1 && len(cc.Args) == 1 && isRange(fn) {
			return v.Bindings[0], cc.Args[0]
		}
	}
	return nil, nil
}

// onlyRangesMap reports whether mc is m.Range of a sync.Map, and all that is done with it is to call it.
func onlyRangesMap(mc *ssa.MakeClosure) bool {
	for _, ref := range *mc.Referrers() {
		switch x := ref.(type) {
		case *ssa.DebugRef:
		case ssa.CallInstruction:
			if m, _ := mapRange(x.Common()); m == nil || x.Common().Value != mc {
				return false
			}
		default:
			return false
		}
	}
	return len(*mc.Referrers()) > 0
}

// mapRangeEffect returns what the callback f of (*sync.Map).Range may do with the keys and values it is given, which
// are memory of the map.
func (st *state) mapRangeEffect(f ssa.Value) memEffect {
	if c, ok := f.(*ssa.ChangeType); ok {
		f = c.X
	}
	var fn *ssa.Function
	switch f := f.(type) {
	case *ssa.Function:
		fn = f
	case *ssa.MakeClosure:
		fn, _ = f.Fn.(*ssa.Function)
	}
	if fn == nil {
		return effectAll
	}
	return (st.paramEffect(fn, 0, useShared) | st.paramEffect(fn, 1, useShared)) &^ effectReturn // it returns a bool
}

// locksOnly reports whether callee is a method of sync or sync/atomic on a, a mutex or an atomic number: it
// synchronises, and hands back nothing that could be written.
func (st *state) locksOnly(callee *ssa.Function, a ssa.Value) bool {
	if callee == nil || !st.cls.Shareable(a.Type()) || callee.Signature.Recv() == nil || !st.cls.Shareable(callee.Signature.Results()) {
		return false
	}
	obj := ssaFuncObj(callee)
	return obj != nil && obj.Pkg() != nil && (obj.Pkg().Path() == "sync" || obj.Pkg().Path() == atomicPkg)
}

func (w *effectWalk) builtin(b *ssa.Builtin, args []ssa.Value, result ssa.Value) memEffect {
	switch b.Name() {
	case "len", "cap", "print", "println", "min", "max":
		return 0
	case "ssa:wrapnilchk":
		if result != nil {
			w.mark(result, w.uses[args[0]])
		}
		return 0
	case "append", "copy":
		// append may write what is behind the end of its first argument.
		grows := !hasNoCapacity(args[0])
		if grows {
			w.write(args[0])
		}
		if result != nil && b.Name() == "append" && grows {
			w.mark(result, w.uses[args[0]])
		}
		if w.uses[args[1]] != 0 && !w.st.cls.Shareable(elemType(args[1].Type())) {
			w.putIn(args[0])
			if result != nil && b.Name() == "append" {
				w.mark(result, useHolder)
			}
		}
		return 0
	case "delete", "clear":
		w.write(args[0])
		return 0
	}
	return effectAll
}

func isUnsafeOrUintptr(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && (b.Kind() == types.UnsafePointer || b.Kind() == types.Uintptr)
}

// callEffect returns what the call cc, in a function of g, may do with the memory of reg. What the literals in it
// do with what they captured is part of it.
func (st *state) callEffect(g *graph, fn *ssa.Function, cc *ssa.CallCommon, reg map[*node]bool) memEffect {
	in := func(v ssa.Value) bool {
		n := g.val(v)
		return n != nil && reg[n.Find()]
	}
	var e memEffect
	var targets []*ssa.Function
	known := false
	switch v := cc.Value.(type) {
	case *ssa.Builtin:
		return st.builtinEffect(v, cc.Args, in)
	case *ssa.Function:
		targets, known = []*ssa.Function{v}, true
	case *ssa.MakeClosure:
		e = st.closureEffect(g, v, reg)
		targets, known = []*ssa.Function{v.Fn.(*ssa.Function)}, true
	default:
		if cc.IsInvoke() {
			break
		}
		called, all := st.calledFunctions(fn, v)
		known = all && len(called) > 0
		for _, c := range called {
			targets = append(targets, c.fn)
			if c.mc != nil && in(v) {
				for j := range c.mc.Bindings {
					e |= st.freeEffect(c.fn, j, useShared)
				}
			}
		}
	}
	if !known {
		if in(cc.Value) || slices.ContainsFunc(cc.Args, in) {
			return effectAll
		}
		return 0
	}
	for i, a := range cc.Args {
		if !in(a) {
			continue
		}
		use := useShared
		if mc := unwrapClosureArg(a); mc != nil {
			c := st.closureEffect(g, mc, reg)
			if e |= c; c&effectReturn == 0 {
				use = useClosure
			}
		}
		for _, t := range targets {
			e |= st.paramEffect(t, i, use)
		}
	}
	return e
}

// builtinEffect returns what the builtin function b, called by itself or by a defer or go statement, may do with
// memory that in holds for.
func (st *state) builtinEffect(b *ssa.Builtin, args []ssa.Value, in func(ssa.Value) bool) memEffect {
	if !slices.ContainsFunc(args, in) {
		return 0
	}
	switch b.Name() {
	case "append", "len", "cap", "print", "println", "min", "max", "ssa:wrapnilchk":
		return effectReturn // the graph has the write of append, and what its result leads to
	case "clear", "copy", "delete":
		if in(args[0]) {
			return effectWrite | effectReturn
		}
		return effectReturn
	}
	return effectAll // panic, whose value recover hands on, and the functions of package unsafe
}

// closureEffect returns what the literal mc may do, whenever it runs, with what it captured of the memory of reg.
func (st *state) closureEffect(g *graph, mc *ssa.MakeClosure, reg map[*node]bool) memEffect {
	fn, ok := mc.Fn.(*ssa.Function)
	if !ok {
		return effectAll
	}
	var e memEffect
	for j, b := range mc.Bindings {
		if n := g.val(b); n != nil && reg[n.Find()] {
			e |= st.freeEffect(fn, j, useShared)
		}
	}
	return e
}

// effectInstrs returns the instructions of g whose effect on a frozen value the events of g do not prove: calls,
// but of an inlined literal, whose body is there itself, function literals, and conversions to unsafe pointers.
func (st *state) effectInstrs(g *graph) []ssa.Instruction {
	if l, ok := st.effectIns[g]; ok {
		return l
	}
	var out []ssa.Instruction
	for _, fn := range g.funcs() {
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			switch x := ins.(type) {
			case ssa.CallInstruction:
				if site := g.inlineSites[ins]; site == nil || site.isRange {
					out = append(out, ins)
				}
			case *ssa.MakeClosure:
				if !g.inlinedMCs[ins] {
					out = append(out, ins)
				}
			case *ssa.Convert:
				if isUnsafeOrUintptr(x.Type()) {
					out = append(out, ins)
				}
			}
		})
	}
	if st.effectIns == nil {
		st.effectIns = map[*graph][]ssa.Instruction{}
	}
	st.effectIns[g] = out
	return out
}

// instrEffect returns what ins, one of effectInstrs, may do with the memory of reg.
func (st *state) instrEffect(g *graph, ins ssa.Instruction, reg map[*node]bool) memEffect {
	switch x := ins.(type) {
	case ssa.CallInstruction:
		if site := g.inlineSites[ins]; site != nil {
			// A loop over a function. The loop body is there itself; the iterator is not.
			it := *x.Common()
			it.Args = nil
			return st.callEffect(g, g.fnAt(ins), &it, reg)
		}
		e := st.callEffect(g, g.fnAt(ins), x.Common(), reg)
		if _, isGo := ins.(*ssa.Go); isGo && e != 0 {
			e |= effectStart
			if b, ok := x.Common().Value.(*ssa.Builtin); ok && b.Name() == "copy" && !st.cls.Shareable(elemType(x.Common().Args[0].Type())) {
				e |= effectKeep // the graph does not join what this copy puts together
			}
		}
		return e
	case *ssa.MakeClosure:
		return st.closureEffect(g, x, reg)
	case *ssa.Convert:
		if n := g.val(x.X); n != nil && reg[n.Find()] {
			return effectAll
		}
	}
	return 0
}
