package ownership

import (
	"go/token"
	"go/types"
	"maps"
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
	effectWrite        memEffect = 1 << iota // it may be written
	effectKeep                               // it may be put where it can be found later, other than in a result
	effectStart                              // it may be given to a goroutine
	effectReturn                             // a result may lead to it
	effectReturnOpaque                       // a result may lead to it as useOpaque does

	effectAll = effectWrite | effectKeep | effectStart | effectReturn | effectReturnOpaque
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
	// useOpaque: the value leads to the memory only through values of an interface type that counts as shareable,
	// such as error: it is one, it holds some, or it is a function literal that returns some, and what the literal
	// does itself has been counted. Nothing can be written through such a value before it is asserted to be of a type
	// that is no interface. A write to what holds it is none to the memory.
	useOpaque
)

// strongest returns the one use that says the most of u.
func (u memUse) strongest() memUse {
	switch {
	case u == useClosure|useOpaque:
		return useOpaque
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

	// The bytes after those of all arguments say the same of each as useOpaque has it, by the first three bits. In
	// them, and in the byte of an argument that is no function, the next two are about the results: they lead to it at
	// most as useOpaque does, and not at all. argFills is there for memory of another argument instead of a result
	// (fillsArgument).
	provenOpaque   = provenRunNoWrite
	provenNoReturn = provenRunNoKeep

	// writesGlobal is of the one byte behind all of these, which is there only if this holds: the function is seen to
	// write a package variable of its package (globalWrittenBy).
	writesGlobal = 1
)

// provenResults are the bits about results for the effect e.
func provenResults(e memEffect) byte {
	switch {
	case e&effectReturn != 0:
		return 0
	case e&effectReturnOpaque != 0:
		return provenOpaque
	}
	return provenOpaque | provenNoReturn
}

type effectKey struct {
	fn   *ssa.Function
	i    int // index of a parameter, or of a free variable
	free bool
	use  memUse
}

// paramEffect returns what a call of fn may do with memory that argument i leads to.
func (st *state) paramEffect(fn *ssa.Function, i int, use memUse) memEffect {
	use = use.strongest()
	if use == useOpaque {
		if e, ok := errorEffect(fn); ok {
			if st.errorMethodsWrite(calledByStd[ssaFuncObj(fn).Pkg().Path()]...) {
				return effectAll
			}
			return e
		}
	}
	if obj := ssaFuncObj(fn); obj != nil && obj.FullName() == "errors.Join" {
		return effectReturnOpaque // it copies the errors from the slice
	}
	e := st.effectOf(effectKey{fn: canonicalBodyFn(fn), i: i, use: use})
	if e != effectAll && st.leadsBy(fn.Signature.Results(), useShared) == 0 {
		// The body of a generic function returns a T, which may lead anywhere. The string of slices.Max(names) does not.
		e &^= effectReturn | effectReturnOpaque
	}
	return e
}

// errorEffect returns what fn may do with an error, or with a value that holds some, if fn is an exported function of a
// package that only prints, compares and wraps them. It calls their methods: see errorMethodsWrite.
// errors.As stores the error in its other argument (effectWalk.call).
func errorEffect(fn *ssa.Function) (memEffect, bool) {
	obj := ssaFuncObj(fn)
	if obj == nil || obj.Pkg() == nil || !obj.Exported() {
		return 0, false
	}
	switch obj.Pkg().Path() {
	case "fmt", "log", "log/slog":
		return effectReturnOpaque, true
	case "errors":
		switch obj.Name() {
		case "As":
			return 0, false
		case "AsType":
			return effectReturn, true
		}
		return effectReturnOpaque, true
	}
	return 0, false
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
			case k.free && k.use == useOpaque:
				return st.paramEffect(m, 0, useOpaque)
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
	w := &effectWalk{st: st, uses: map[ssa.Value]memUse{}, in: map[*ssa.Function]*ssa.MakeClosure{fn: nil}}
	switch {
	case k.free && k.i < len(fn.FreeVars):
		w.mark(fn.FreeVars[k.i], k.use)
	case !k.free && k.i < len(fn.Params):
		w.mark(fn.Params[k.i], k.use)
	default:
		return effectAll
	}
	w.run()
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
		var e memEffect
		if !o.Fresh {
			e = effectReturn // else the results are new memory, and it does not keep the argument in them
		}
		if o.Writes[i] {
			e |= effectWrite
		}
		return e
	}
	n := kinds.Params(obj)
	var f FuncFact
	if !st.pass.ImportObjectFact(obj, &f) || f.Unknown || i >= min(n, len(f.Proven)) {
		return effectAll
	}
	p, e := f.Proven[i], effectReturn
	switch {
	case use == useClosure:
		p /= provenRunNoWrite // argFills is then of no meaning
	case use == useOpaque && n+i < len(f.Proven):
		p = f.Proven[n+i]
	case use == useOpaque:
		p = 0
	}
	// An imported function has no Params: the type is that of the declaration, which proven went by.
	if use == useOpaque || use != useClosure && !isFunc(paramType(obj, i)) {
		switch {
		case p&provenNoReturn != 0:
			e = 0
		case p&provenOpaque != 0:
			e = effectReturnOpaque
		}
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
	n := len(fn.Params)
	out := make([]byte, 2*n)
	for i, p := range fn.Params {
		if st.leadsBy(p.Type(), useOpaque) != 0 {
			if e := st.paramEffect(fn, i, useOpaque); e != effectAll {
				out[n+i] = bits(e) | provenResults(e)
			}
		}
		if st.cls.Shareable(p.Type()) {
			continue
		}
		if !s.leaks(i) && st.fillsResult(fn, i) {
			out[i] = argFills
		}
		if !s.leaks(i) && st.fillsArgument(fn, i) {
			out[n+i] |= argFills
		}
		if !s.writes(i) || !s.leaks(i) { // else both are seen, and there is nothing to prove
			e := st.paramEffect(fn, i, useShared)
			if out[i] |= bits(e); out[i] != 0 && !isFunc(p.Type()) {
				out[i] |= provenResults(e)
			}
		}
		if isFunc(p.Type()) {
			out[i] |= bits(st.paramEffect(fn, i, useClosure)) * provenRunNoWrite
		}
	}
	if !isStdPath(st.pass.Pkg.Path()) && st.globalWrittenBy(fn) != "" {
		return append(out, writesGlobal)
	}
	some := func(b byte) bool { return b != 0 }
	if !slices.ContainsFunc(out[n:], some) {
		out = out[:n]
	}
	if !slices.ContainsFunc(out, some) {
		return nil
	}
	return out
}

func isFunc(t types.Type) bool {
	_, ok := t.Underlying().(*types.Signature)
	return ok
}

// effectWalk follows memory through one function, from the value it comes in by.
type effectWalk struct {
	st    *state
	uses  map[ssa.Value]memUse
	todo  []ssa.Value
	found memEffect
	// in has the function that is asked about, and the literals in it that were gone into (enter), with where they
	// are made. What another function returns, which made a variable or channel that is followed, is not a result.
	in map[*ssa.Function]*ssa.MakeClosure
	// g is set for a walk through a whole function with the literals it has in place (opaqueEffects), and at then has
	// what was found, for each instruction.
	g  *graph
	at map[ssa.Instruction]memEffect
	// into has the values that intoKnown said yes to, for each holder. That stays so.
	into map[memUse]map[ssa.Value]bool
	// lists has the answers of loadedLocal, by their first element, that this call of putIn has gone through. All loads
	// of one variable have the same.
	lists map[*ssa.Value]bool
}

// run follows the marked values to the end.
func (w *effectWalk) run() {
	for len(w.todo) > 0 && (w.found != effectAll || w.g != nil) {
		v := w.todo[len(w.todo)-1]
		w.todo = w.todo[:len(w.todo)-1]
		refs := v.Referrers()
		if refs == nil {
			if w.found = effectAll; w.g != nil {
				w.at[nil] = effectAll
			}
			return
		}
		for _, ref := range *refs {
			if w.g == nil {
				w.instr(ref)
				continue
			}
			w.found = 0
			w.instr(ref)
			if w.found != 0 {
				w.at[ref] |= w.found
			}
		}
	}
}

func (w *effectWalk) mark(v ssa.Value, use memUse) {
	was := w.uses[v]
	if use |= was; use&^useClosure == useOpaque || use&^useClosure == useShared {
		use &^= useClosure // the others say more
	}
	if use == was {
		return
	}
	w.uses[v] = use
	w.todo = append(w.todo, v)
}

// loaded marks v, which was read from memory or handed back by a call, unless nothing of its type can be written.
func (w *effectWalk) loaded(v ssa.Value, use memUse) {
	w.mark(v, w.st.leadsBy(v.Type(), use))
}

// leadsBy returns what a value of type t, read from what use leads to, has to do with the memory.
func (st *state) leadsBy(t types.Type, use memUse) memUse {
	if use == 0 {
		return 0
	}
	k := leadKey{t, use == useOpaque}
	u, ok := st.leads[k]
	if !ok {
		shareable := st.cls.Shareable(t)
		switch {
		case !k.opaque && (!shareable || st.holdsUnseen(t, map[types.Type]bool{})):
			u = useShared
		case st.holdsInterface(t, shareable, map[types.Type]bool{}):
			u = useOpaque
		}
		if st.leads == nil {
			st.leads = map[leadKey]memUse{}
		}
		st.leads[k] = u
	}
	return u
}

// leadKey is a question to leadsBy: whether what is read from is useOpaque makes the only difference.
type leadKey struct {
	t      types.Type
	opaque bool
}

// holdsInterface reports whether a value of type t can hold, or point to, a value of an interface type or a function.
// If shareable is set, t counts as shareable, and then only an interface type that does too is one, and what a type
// of the standard library does not export is not looked at: nobody else gets there. A channel is not followed.
func (st *state) holdsInterface(t types.Type, shareable bool, seen map[types.Type]bool) bool {
	t = types.Unalias(t)
	if seen[t] {
		return false
	}
	seen[t] = true
	if _, ok := t.(*types.TypeParam); ok {
		return !shareable || st.cls.Shareable(t)
	}
	holds := func(t types.Type) bool { return st.holdsInterface(t, shareable, seen) }
	switch u := t.Underlying().(type) {
	case *types.Interface:
		return !shareable || st.cls.Shareable(t)
	case *types.Signature:
		return !shareable
	case *types.Pointer:
		return holds(u.Elem())
	case *types.Slice:
		return holds(u.Elem())
	case *types.Array:
		return holds(u.Elem())
	case *types.Map:
		return holds(u.Key()) || holds(u.Elem())
	case *types.Struct:
		for f := range u.Fields() {
			if shareable && !f.Exported() && f.Pkg() != nil && isStdPath(f.Pkg().Path()) {
				continue
			}
			if holds(f.Type()) {
				return true
			}
		}
	case *types.Tuple:
		for v := range u.Variables() {
			if holds(v.Type()) {
				return true
			}
		}
	}
	return false
}

// holdsUnseen reports whether t holds, or points to, a type of sync or sync/atomic that is safe to share and keeps
// values that need not be. Another type of the standard library that has one keeps it to itself.
func (st *state) holdsUnseen(t types.Type, seen map[types.Type]bool) bool {
	t = types.Unalias(t)
	if seen[t] {
		return false
	}
	seen[t] = true
	switch kinds.QualifiedName(t) {
	case "sync.Map", "sync.Pool", atomicPkg + ".Pointer", atomicPkg + ".Value":
		return true
	}
	if n, ok := t.(*types.Named); ok && n.Obj().Pkg() != nil && isStdPath(n.Obj().Pkg().Path()) {
		return false
	}
	holds := func(t types.Type) bool { return st.holdsUnseen(t, seen) }
	switch u := t.Underlying().(type) {
	case *types.Pointer:
		return holds(u.Elem())
	case *types.Slice:
		return holds(u.Elem())
	case *types.Array:
		return holds(u.Elem())
	case *types.Map:
		return holds(u.Key()) || holds(u.Elem())
	case *types.Struct:
		for f := range u.Fields() {
			if holds(f.Type()) {
				return true
			}
		}
	case *types.Tuple:
		for v := range u.Variables() {
			if holds(v.Type()) {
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
		if !printedOnly(x) || !w.st.printsPlainly(x.X.Type(), map[types.Type]bool{}) { // else it is only read
			w.mark(x, w.uses[x.X])
		}
	case *ssa.TypeAssert:
		use := w.uses[x.X]
		if use&useOpaque != 0 && !isInterface(x.AssertedType) {
			w.loaded(x, useShared)
			use &^= useOpaque
		}
		w.mark(x, use)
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
	case *ssa.MultiConvert:
		// string(s), where the type of s is a parameter, is a copy.
		if b, ok := x.Type().Underlying().(*types.Basic); !ok || b.Info()&types.IsString == 0 {
			w.found = effectAll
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
		if use := w.uses[x.Val]; use != 0 {
			w.putIn(x.Addr, use)
		}
	case *ssa.MapUpdate:
		w.write(x.Map)
		if use := w.uses[x.Key] | w.uses[x.Value]; use != 0 {
			w.putIn(x.Map, use)
		}
	case *ssa.Return:
		if site := w.site(x.Parent()); site != nil {
			for _, r := range x.Results {
				w.loaded(site.call, w.uses[r])
			}
			return
		}
		mc, inside := w.in[x.Parent()]
		for _, r := range x.Results {
			use := w.uses[r]
			if mc != nil {
				w.mark(mc, w.st.leadsBy(r.Type(), use)) // its calls lead to it
				continue
			}
			if !inside && w.g == nil && use != 0 {
				w.found |= effectKeep
			}
			switch use {
			case 0:
			case useOpaque:
				w.found |= effectReturnOpaque
			default:
				w.found |= effectReturn
			}
		}
	case *ssa.MakeClosure:
		if w.g != nil && w.g.inlinedMCs[x] {
			for j, b := range x.Bindings {
				w.mark(x.Fn.(*ssa.Function).FreeVars[j], w.uses[b])
			}
			return
		}
		w.closure(x)
	case *ssa.Call:
		if w.g != nil {
			if site := w.g.inlineSites[x]; site != nil {
				w.inlined(site)
				return
			}
		}
		e := w.call(x.Common(), x)
		if e&effectReturn != 0 {
			w.loaded(x, useShared)
		}
		if e&effectReturnOpaque != 0 {
			w.loaded(x, useOpaque)
		}
	case *ssa.Defer:
		w.call(x.Common(), nil)
	case *ssa.Go:
		w.call(x.Common(), nil)
		w.found |= effectStart
	case *ssa.Send:
		if use := w.uses[x.X]; use != 0 && !w.sent(x.Chan, holderOf(use), map[ssa.Value]bool{}) {
			w.found = effectAll
		}
	default: // a panic, and whatever is not known here
		w.found = effectAll
	}
}

// inlined goes into a literal that is called in place. Of the iterator of a range over a function only what it does by
// itself counts.
func (w *effectWalk) inlined(site *inlineSite) {
	cc := *site.call.Common()
	if site.isRange {
		if m, _ := mapRange(&cc); m != nil && w.uses[m] != 0 {
			for _, p := range site.callee.Params {
				w.loaded(p, useShared)
			}
			return
		}
		cc.Args = nil
		w.call(&cc, nil)
		return
	}
	for i, a := range cc.Args {
		if i < len(site.callee.Params) {
			w.mark(site.callee.Params[i], w.uses[a])
		}
	}
}

// site returns where the literal fn is called in the function that is walked as a whole, or nil. The body of a range over
// a function is not one: what it returns is for the iterator.
func (w *effectWalk) site(fn *ssa.Function) *inlineSite {
	if w.g == nil {
		return nil
	}
	if s := w.g.inlineCallee[fn]; s != nil && !s.isRange {
		return s
	}
	return nil
}

// printedOnly reports whether x is only an argument of functions of package fmt that print it.
func printedOnly(x *ssa.MakeInterface) bool {
	refs := func(v ssa.Value, ok func(ssa.Instruction) bool) bool {
		return !slices.ContainsFunc(*v.Referrers(), func(r ssa.Instruction) bool {
			_, debug := r.(*ssa.DebugRef)
			return !debug && !ok(r)
		})
	}
	printed := func(r ssa.Instruction) bool {
		call, ok := r.(ssa.CallInstruction)
		if !ok {
			return false
		}
		if _, starts := r.(*ssa.Go); starts {
			return false
		}
		obj := ssaFuncObj(call.Common().StaticCallee())
		return obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == "fmt" && strings.Contains(obj.Name(), "rint")
	}
	return refs(x, func(r ssa.Instruction) bool {
		store, ok := r.(*ssa.Store)
		if !ok {
			return false
		}
		elem, ok := store.Addr.(*ssa.IndexAddr)
		if !ok {
			return false
		}
		args, ok := elem.X.(*ssa.Alloc)
		return ok && args.Comment == "varargs" && refs(args, func(r ssa.Instruction) bool {
			if s, ok := r.(*ssa.Slice); ok {
				return refs(s, printed)
			}
			_, ok := r.(*ssa.IndexAddr)
			return ok
		})
	})
}

// printsPlainly reports whether package fmt only reads a value of type t to print it: neither the type nor what it leads
// to has a lock, or a method that fmt may call and that is not seen to only read.
func (st *state) printsPlainly(t types.Type, seen map[types.Type]bool) bool {
	t = types.Unalias(t)
	if seen[t] {
		return true
	}
	seen[t] = true
	if n, ok := t.(*types.Named); ok {
		if p := n.Obj().Pkg(); p != nil && (p.Path() == "sync" || p.Path() == atomicPkg) {
			return false
		}
	}
	if isNamedIn(t, "time", "Time") {
		return true
	}
	if isInterface(t) || !st.readsItself(t) {
		return false
	}
	switch u := t.Underlying().(type) {
	case *types.Basic:
		return true
	case *types.Pointer:
		return st.printsPlainly(u.Elem(), seen)
	case *types.Slice:
		return st.printsPlainly(u.Elem(), seen)
	case *types.Array:
		return st.printsPlainly(u.Elem(), seen)
	case *types.Map:
		return st.printsPlainly(u.Key(), seen) && st.printsPlainly(u.Elem(), seen)
	case *types.Struct:
		for f := range u.Fields() {
			if !st.printsPlainly(f.Type(), seen) {
				return false
			}
		}
		return true
	}
	return false // a type parameter, a function or a channel
}

// opaqueEffects returns what each instruction of g may do with the errors, and other values that useOpaque is of, and
// with the sync.Maps and the like (holdsUnseen), that are read from the memory of reg. The graph takes such a value for
// one that leads to no memory.
func (st *state) opaqueEffects(g *graph, reg map[*node]bool) map[ssa.Instruction]memEffect {
	in := func(v ssa.Value) bool {
		n := g.val(v)
		return n != nil && reg[n.Find()]
	}
	w := &effectWalk{st: st, uses: map[ssa.Value]memUse{}, g: g, at: map[ssa.Instruction]memEffect{}}
	leads := func(t types.Type) memUse {
		if st.cls.Shareable(t) {
			return st.leadsBy(t, useShared)
		}
		return st.leadsBy(t, useOpaque)
	}
	// read marks v, which was read from the memory, if it is one of those values or, being none of reg, holds some.
	read := func(v ssa.Value) {
		if !in(v) {
			w.mark(v, leads(v.Type()))
		}
	}
	// Each kind of instruction with a value is here, but for those whose value does not come from an operand (BinOp,
	// Alloc, MakeChan, MakeMap, MakeSlice), MultiConvert, which makes new memory of strings and slices, MakeClosure
	// (closureEffect), Phi, whose operands have its type, Range and Next, which Extract looks through, and a receive,
	// also by Select: a channel is not followed.
	from := func(v ssa.Value, of ssa.Value) {
		if in(of) {
			read(v)
		}
	}
	for _, fn := range g.funcs() {
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			switch x := ins.(type) {
			case *ssa.UnOp:
				if x.Op == token.MUL {
					from(x, x.X)
				}
			case *ssa.Field:
				from(x, x.X)
			case *ssa.FieldAddr:
				from(x, x.X)
			case *ssa.Index:
				from(x, x.X)
			case *ssa.IndexAddr:
				from(x, x.X)
			case *ssa.Lookup:
				from(x, x.X)
			case *ssa.Slice:
				from(x, x.X)
			case *ssa.SliceToArrayPointer:
				from(x, x.X)
			case *ssa.Convert:
				from(x, x.X)
			case *ssa.ChangeType:
				from(x, x.X)
			case *ssa.ChangeInterface:
				from(x, x.X)
			case *ssa.MakeInterface:
				// Followed also if it is of reg: a phi or a variable that joins it with others is not, where the type
				// is one that counts as shareable, such as error.
				if in(x.X) && st.cls.Shareable(x.Type()) {
					w.mark(x, leads(x.Type()))
				} else {
					from(x, x.X)
				}
			case *ssa.TypeAssert:
				from(x, x.X)
			case *ssa.Extract:
				if in(x.Tuple) {
					read(x)
				} else if next, ok := x.Tuple.(*ssa.Next); ok {
					if r, ok := next.Iter.(*ssa.Range); ok && in(r.X) {
						read(x)
					}
				}
			case *ssa.Call:
				if b, ok := x.Call.Value.(*ssa.Builtin); ok {
					if b.Name() == "copy" && in(x.Call.Args[1]) && !in(x.Call.Args[0]) {
						if use := leads(elemType(x.Call.Args[1].Type())); use != 0 {
							w.found = 0
							if w.putIn(x.Call.Args[0], use); w.found != 0 {
								w.at[x] |= w.found
							}
						}
					}
					return
				}
				_, value := x.Call.Value.(*ssa.Call)
				value = value && !in(x) && !st.cls.Shareable(x.Type())
				if leads(x.Type()) == 0 && !value {
					return
				}
				if e := st.callEffect(g, fn, x.Common(), reg); e&(effectReturn|effectReturnOpaque) != 0 {
					read(x)
					if value && e&effectReturn != 0 {
						w.mark(x, useShared) // the graph does not join what comes out of a function that another one returned
					}
				}
			}
		})
	}
	w.run()
	return w.at
}

// write takes note of a write to what addr points to, a map or a variable.
func (w *effectWalk) write(addr ssa.Value) {
	if w.uses[addr]&^(useHolder|useOpaque) == 0 {
		return
	}
	if _, guarded := w.st.slotOf(addr); !guarded { // SAFE009 checks every access to guarded memory
		w.found |= effectWrite
	}
}

// putIn takes note that a value that use is of is stored in what dst leads to. That is known not to be keeping it only
// where dst is new memory of this function, all of whose uses are then followed too, or where dst is what the
// function was given.
func (w *effectWalk) putIn(dst ssa.Value, use memUse) {
	holder, seen := holderOf(use), map[ssa.Value]bool{}
	w.lists = map[*ssa.Value]bool{}
	if !w.intoKnown(dst, holder, seen) {
		w.found |= effectKeep
		return
	}
	if w.into == nil {
		w.into = map[memUse]map[ssa.Value]bool{}
	}
	if w.into[holder] == nil {
		w.into[holder] = seen
		return
	}
	maps.Copy(w.into[holder], seen)
}

// holderOf returns what new memory has to do with the memory asked about once a value that use is of is in it.
func holderOf(use memUse) memUse {
	if use == useOpaque {
		return useOpaque
	}
	return useHolder
}

// intoKnown marks the memory that dst leads to as holder, which holderOf returned, and reports whether that is all
// of it.
func (w *effectWalk) intoKnown(dst ssa.Value, holder memUse, seen map[ssa.Value]bool) bool {
	if seen[dst] || w.into[holder][dst] {
		return true
	}
	seen[dst] = true
	switch x := dst.(type) {
	case *ssa.Alloc, *ssa.MakeMap, *ssa.MakeSlice:
		w.mark(dst, holder)
		return true
	case *ssa.Const:
		return x.IsNil()
	case *ssa.Parameter, *ssa.FreeVar:
		if w.site(dst.Parent()) != nil {
			if p, ok := dst.(*ssa.Parameter); ok && w.g.inlinedArgs[p] != nil {
				return w.intoKnown(w.g.inlinedArgs[p], holder, seen)
			}
			if fv, ok := dst.(*ssa.FreeVar); ok && w.g.inlinedBindings[fv] != nil {
				return w.intoKnown(w.g.inlinedBindings[fv], holder, seen)
			}
		}
		if fv, ok := dst.(*ssa.FreeVar); ok && w.in[fv.Parent()] != nil {
			return w.intoKnown(w.in[fv.Parent()].Bindings[slices.Index(fv.Parent().FreeVars, fv)], holder, seen)
		}
		return w.uses[dst]&(useShared|useHolder|holder) != 0
	case *ssa.FieldAddr:
		return w.intoKnown(x.X, holder, seen)
	case *ssa.IndexAddr:
		return w.intoKnown(x.X, holder, seen)
	case *ssa.Slice:
		return hasNoCapacity(x) || w.intoKnown(x.X, holder, seen)
	case *ssa.MakeInterface:
		return w.intoKnown(x.X, holder, seen)
	case *ssa.ChangeType:
		return w.intoKnown(x.X, holder, seen)
	case *ssa.Phi:
		for _, e := range x.Edges {
			if !w.intoKnown(e, holder, seen) {
				return false
			}
		}
		return true
	case *ssa.UnOp:
		vals, ok := w.st.loadedLocal(nil, x)
		if ok && len(vals) > 0 {
			if w.lists[&vals[0]] {
				return true
			}
			w.lists[&vals[0]] = true
		}
		return ok && !slices.ContainsFunc(vals, func(v ssa.Value) bool { return !w.intoKnown(v, holder, seen) })
	case *ssa.Call:
		if b, ok := x.Call.Value.(*ssa.Builtin); ok && b.Name() == "append" {
			w.mark(x, holder)
			return w.intoKnown(x.Call.Args[0], holder, seen)
		}
	}
	return false
}

// sent marks what is received from ch, to which a value was sent that holder is of once it is received, and reports
// whether that is all that can be: ch is made here, and is not handed on.
func (w *effectWalk) sent(ch ssa.Value, holder memUse, seen map[ssa.Value]bool) bool {
	if seen[ch] {
		return true
	}
	seen[ch] = true
	sent := func(ch ssa.Value) bool { return w.sent(ch, holder, seen) }
	switch x := ch.(type) {
	case *ssa.MakeChan:
		vals, ok := w.st.receivedFrom(x)
		for _, v := range vals {
			w.loaded(v, holder)
		}
		return ok
	case *ssa.Const:
		return x.IsNil()
	case *ssa.ChangeType:
		return sent(x.X)
	case *ssa.Phi:
		return !slices.ContainsFunc(x.Edges, func(v ssa.Value) bool { return !sent(v) })
	case *ssa.UnOp:
		vals, ok := w.st.loadedLocal(w.g, x)
		return ok && !slices.ContainsFunc(vals, func(v ssa.Value) bool { return !sent(v) })
	}
	return false
}

// enter goes on in the literal mc, which is made in one of the functions that are walked: what it stores in their
// variables is followed there. It reports whether it could.
func (w *effectWalk) enter(mc *ssa.MakeClosure) bool {
	fn, ok := mc.Fn.(*ssa.Function)
	if !ok || w.g != nil || len(fn.Blocks) == 0 || fn.Parent() != mc.Parent() {
		return false
	}
	if _, ok := w.in[fn.Parent()]; !ok {
		return false
	}
	w.in[fn] = mc
	for j, b := range mc.Bindings {
		w.mark(fn.FreeVars[j], w.uses[b])
	}
	return true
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
	if w.enter(mc) {
		w.mark(mc, useClosure) // and what its returns lead to
		switch use := w.uses[mc].strongest(); use {
		case useClosure:
			return 0
		case useOpaque:
			return effectReturnOpaque
		}
		return effectReturn
	}
	var e memEffect
	for j, b := range mc.Bindings {
		if use := w.uses[b]; use != 0 {
			e |= w.st.freeEffect(fn, j, use)
		}
	}
	w.found |= e &^ (effectReturn | effectReturnOpaque)
	switch {
	case e&effectReturn != 0:
		w.mark(mc, useShared)
	case e&effectReturnOpaque != 0:
		w.mark(mc, useOpaque)
	default:
		w.mark(mc, useClosure)
	}
	return e
}

// call counts what the call cc, with the result result, does, and returns it.
func (w *effectWalk) call(cc *ssa.CallCommon, result ssa.Value) memEffect {
	var e memEffect
	if b, ok := cc.Value.(*ssa.Builtin); ok {
		e = w.builtin(b, cc.Args, result)
		w.found |= e &^ (effectReturn | effectReturnOpaque)
		return e
	}
	if cc.IsInvoke() && kinds.QualifiedName(cc.Value.Type()) == "reflect.Type" {
		return effectReturnOpaque // only package reflect makes types, and nobody can write them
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
	} else if use := w.uses[cc.Value]; use&^(useClosure|useOpaque) != 0 {
		e = effectAll // a method of an interface value, or a function value, that leads to the memory
	} else if use&useOpaque != 0 {
		if e = effectReturnOpaque; cc.IsInvoke() && (!onlyAsks(cc) || w.st.errorMethodsWrite(cc.Method.Name())) {
			e = effectAll
		}
	}
	if len(cc.Args) > 1 && w.uses[cc.Args[0]] == useOpaque && isErrorsAs(callee) {
		if w.st.errorMethodsWrite(calledByStd["errors"]...) {
			w.found = effectAll
			return effectAll
		}
		// The error is stored in the variable of the caller that the other argument points to.
		use := useShared
		if b, ok := cc.Args[1].(*ssa.MakeInterface); ok {
			if p, ok := b.X.Type().Underlying().(*types.Pointer); ok && isInterface(p.Elem()) {
				use = useOpaque
			}
		}
		w.putIn(cc.Args[1], use)
		return e
	}
	for i, a := range cc.Args {
		use := w.uses[a]
		switch {
		case use == 0 || w.st.locksOnly(callee, a):
		case i == 0 && result != nil && len(*result.Referrers()) == 0 && putsInContainer(callee):
			// It is no write to the value, and what Swap and LoadOrStore hand back is not used.
		case i == 0 && loadsAtomically(callee):
			e |= effectReturn
		case cc.IsInvoke() || callee == nil:
			e = effectAll
		default:
			if mc, ok := cc.Value.(*ssa.MakeClosure); ok && w.enter(mc) {
				w.mark(callee.Params[i], use)
				w.mark(mc, useClosure)
				continue
			}
			e |= w.st.paramEffect(callee, i, use)
		}
	}
	w.found |= e &^ (effectReturn | effectReturnOpaque)
	return e
}

// onlyAsks reports whether the interface method that cc calls takes nothing and returns something, as Error, Unwrap
// and Timeout do. Such a method is a read unless errorMethodsWrite holds for it.
func onlyAsks(cc *ssa.CallCommon) bool {
	sig := cc.Signature()
	return sig.Params().Len() == 0 && sig.Results().Len() > 0
}

// isInterface reports whether t is an interface type, and not a type parameter, which may stand for any other.
func isInterface(t types.Type) bool {
	_, param := types.Unalias(t).(*types.TypeParam)
	return !param && types.IsInterface(t)
}

func isErrorsAs(fn *ssa.Function) bool {
	obj := ssaFuncObj(fn)
	return obj != nil && obj.FullName() == "errors.As"
}

// loadsAtomically reports whether fn is a method that only hands back what its receiver, which is safe to share,
// keeps.
func loadsAtomically(fn *ssa.Function) bool {
	obj := ssaFuncObj(fn)
	if obj == nil {
		return false
	}
	switch obj.FullName() {
	case "(*sync.Map).Load", "(*" + atomicPkg + ".Pointer[T]).Load", "(*" + atomicPkg + ".Value).Load":
		return true
	}
	return false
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
	// It returns a bool.
	return (st.paramEffect(fn, 0, useShared) | st.paramEffect(fn, 1, useShared)) &^ (effectReturn | effectReturnOpaque)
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
		if use := w.st.leadsBy(elemType(args[1].Type()), w.uses[args[1]]); use != 0 {
			w.putIn(args[0], use)
			if result != nil && b.Name() == "append" {
				w.mark(result, holderOf(use))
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
		use := st.leadsBy(a.Type(), useShared)
		if use == 0 {
			use = useShared
		}
		if mc := unwrapClosureArg(a); mc != nil {
			c := st.closureEffect(g, mc, reg)
			if e |= c; c&effectReturnOpaque != 0 {
				use = useOpaque
			} else {
				use = useClosure
			}
			if c&effectReturn != 0 {
				use = useShared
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

// readsItself reports whether every method that package fmt may call of a value of type t only reads what the value
// leads to, as time.Duration.String does.
func (st *state) readsItself(t types.Type) bool {
	methods := types.NewMethodSet(t)
	return !slices.ContainsFunc([]string{"Error", "Format", "GoString", "String"}, func(name string) bool {
		if methods.Lookup(nil, name) == nil {
			return false
		}
		if !mayReferenceMemory(t) {
			return false // a number: the method has a copy
		}
		m := st.methodOf(t, st.pass.Pkg, name)
		return m == nil || st.paramEffect(m, 0, useShared)&(effectWrite|effectKeep|effectStart) != 0
	})
}
