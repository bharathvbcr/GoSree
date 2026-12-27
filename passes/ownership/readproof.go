package ownership

import (
	"cmp"
	"go/token"
	"go/types"
	"maps"
	"math"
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

	// effectReturnHolder: a result may be new memory that leads to it, as useHolder has it. It is told from
	// effectReturn only where effectKey.seen, and is no part of effectAll.
	effectReturnHolder memEffect = 1 << 5

	effectReturns = effectReturn | effectReturnOpaque | effectReturnHolder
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

	// provenOwnLock: all that the function is seen to write of what the argument leads to, it writes under a lock. It
	// is said only of an argument that brings a lock, which is no function literal, so the bit is free.
	provenOwnLock = provenRunNoStart

	// The bytes after those of all arguments say the same of each as useOpaque has it, by the first three bits. In
	// them, and in the byte of an argument that is no function, the next two are about the results: they lead to it at
	// most as useOpaque does, and not at all. argFills is there for memory of another argument instead of a result
	// (fillsArgument).
	provenOpaque   = provenRunNoWrite
	provenNoReturn = provenRunNoKeep

	// writesGlobal is of the one byte behind all of these, which is there only if this holds: the function may write a
	// package variable of its package (globalWrittenBy).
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
	// seen asks for less than a proof. Code of another package that is called by name does what its summary
	// says, and what hands memory on without writing it, as a send does, is no write. What a function value
	// or a method of an interface does that is not known still counts as done.
	//
	// It is the question of a report that is to be dropped only where the code in sight has no write: a
	// summary alone does not have one that a returned function or an iterator makes. A write made while a lock is held
	// (underLock) is left out.
	seen bool
	// dyn is the type of what the parameter, of an interface type, holds. It is nil if that is not known, or not seen.
	dyn types.Type
}

// paramEffect returns what a call of fn may do with memory that argument i leads to.
func (st *state) paramEffect(fn *ssa.Function, i int, use memUse) memEffect {
	return st.argEffect(fn, i, use, false, nil)
}

// argEffect is paramEffect, or what effectKey.seen asks for instead.
func (st *state) argEffect(fn *ssa.Function, i int, use memUse, seen bool, dyn types.Type) memEffect {
	use = use.strongest()
	if use == useOpaque {
		if e, ok := errorEffect(fn); ok {
			return e
		}
	}
	if obj := ssaFuncObj(fn); obj != nil && obj.FullName() == "errors.Join" {
		return effectReturnOpaque // it copies the errors from the slice
	}
	return st.effectOf(effectKey{fn: canonicalBodyFn(fn), i: i, use: use, seen: seen, dyn: dyn})
}

// errorEffect returns what fn may do with an error, or with a value that holds some, if fn is an exported function of a
// package that only prints, compares and wraps them. It calls their methods, which are taken to be reads.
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

// mayWriteFree reports whether the function literal fn may write memory that captured variable j leads to, as
// effectKey.seen has it.
func (st *state) mayWriteFree(fn *ssa.Function, j int) bool {
	return st.summary(fn).writesFree(j) ||
		st.effectOf(effectKey{fn: canonicalBodyFn(fn), i: j, free: true, use: useShared, seen: true})&effectWrite != 0
}

// mayWriteParam is mayWriteFree for a parameter of fn.
func (st *state) mayWriteParam(fn *ssa.Function, i int) bool {
	return st.summary(fn).writes(i) ||
		st.effectOf(effectKey{fn: canonicalBodyFn(fn), i: i, use: useShared, seen: true})&effectWrite != 0
}

// mayWriteThrough is mayWriteFree for what values of fn lead to, from where they are used.
func (st *state) mayWriteThrough(fn *ssa.Function, values []ssa.Value) bool {
	w := st.walkOf(fn, true)
	for _, v := range values {
		w.mark(v, useShared)
	}
	return w.run()&effectWrite != 0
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
	if i := slices.Index(st.effectStack, k); i >= 0 {
		if k.seen {
			// Nothing that is not found without the call, and k is still being answered. The answers on the way
			// from k to here are not complete, and are kept for this one question (effectsNow): what is missing
			// in them counts for k.
			st.effectOpen = min(st.effectOpen, i)
			return effectReturn
		}
		return effectAll
	}
	if e, ok := st.effectsNow[k]; ok {
		return e
	}
	depth := len(st.effectStack)
	if depth == 0 {
		st.effectOpen, st.effectsNow = math.MaxInt, map[effectKey]memEffect{}
	}
	st.effectStack = append(st.effectStack, k)
	e := st.bodyEffect(k)
	st.effectStack = st.effectStack[:depth]
	if k.seen && st.effectOpen < depth {
		st.effectsNow[k] = e
		return e
	}
	if st.effects == nil {
		st.effects = map[effectKey]memEffect{}
	}
	if st.effectOpen == depth {
		// The answers in effectsNow took effectReturn for each question that was open. Where that is also the most
		// that any of them came to, they are complete: none of these functions does more by way of another. Else they
		// are asked again when they are needed.
		complete := e&^effectReturn == 0
		for _, now := range st.effectsNow {
			complete = complete && now&^effectReturn == 0
		}
		if complete {
			maps.Copy(st.effects, st.effectsNow)
		}
		st.effectOpen, st.effectsNow = math.MaxInt, map[effectKey]memEffect{}
	}
	st.effects[k] = e
	return e
}

func (st *state) bodyEffect(k effectKey) memEffect {
	fn := k.fn
	if len(fn.Blocks) == 0 {
		if m := methodBehind(fn); m != nil {
			i, use := k.i, k.use
			if isBoundMethodWrapper(fn) {
				if i++; k.free {
					i = 0
					if use != useOpaque {
						use = useShared
					}
				}
			}
			return st.argEffect(m, i, use, k.seen, k.dyn)
		}
		if k.free {
			return effectAll
		}
		e := st.importedEffect(fn, k.i, k.use)
		if k.seen && k.use == useOpaque {
			// Its summary says nothing about what it does with an error, and most functions only read it. Where some
			// of it is proved, the rest was seen.
			if not := effectWrite | effectKeep | effectStart; e&not == not {
				return effectReturnOpaque
			}
			return e
		}
		if k.seen && fn.Pkg != nil && fn.Pkg.Pkg.Path() != "reflect" {
			if k.use == useClosure || !runsArg(fn, k.i) && (!st.summary(fn).writes(k.i) || st.writesUnderLock(fn, k.i)) {
				e &^= effectWrite
			}
			if k.use != useClosure {
				e = e&^effectReturn | st.returnedEffect(fn, k.i)
			}
		}
		return e
	}
	w := st.walkOf(fn, k.seen)
	switch {
	case k.free && k.i < len(fn.FreeVars):
		w.mark(fn.FreeVars[k.i], k.use)
	case !k.free && k.i < len(fn.Params):
		w.markAs(fn.Params[k.i], k.use, k.dyn)
	default:
		return effectAll
	}
	return w.run()
}

// walkOf returns a walk through fn with nothing marked yet.
func (st *state) walkOf(fn *ssa.Function, seen bool) *effectWalk {
	return &effectWalk{st: st, fn: fn, seen: seen, uses: map[ssa.Value]memUse{}, in: map[*ssa.Function]*ssa.MakeClosure{fn: nil}}
}

// run follows the marked values to the end.
func (w *effectWalk) run() memEffect {
	for len(w.todo) > 0 && (w.found&effectAll != effectAll || w.g != nil) {
		v := w.todo[len(w.todo)-1]
		w.todo = w.todo[:len(w.todo)-1]
		refs := v.Referrers()
		if refs == nil {
			if w.found = effectAll; w.g != nil {
				w.at[nil] = effectAll
			}
			return effectAll
		}
		for _, ref := range *refs {
			if w.g == nil {
				w.step(ref)
				continue
			}
			w.found = 0
			w.instr(ref)
			if w.found != 0 {
				w.at[ref] |= w.found
			}
		}
	}
	return w.found
}

// step is instr, but for writes under a lock where w.seen.
func (w *effectWalk) step(ins ssa.Instruction) {
	before := w.found
	w.instr(ins)
	if !w.seen || w.found&^before&effectWrite == 0 {
		return
	}
	if w.st.underLock(ins) || w.st.acceptedWrite(ins) || w.st.fillsOnce(ins) {
		w.found &^= effectWrite
		return
	}
	if !w.global || w.st.noLockOps {
		return
	}
	held := w.st.heldByHelper(ins)
	if w.locks != nil {
		held = slices.DeleteFunc(held, func(p guardPath) bool { return !slices.Contains(w.locks, p) })
	}
	if len(held) > 0 {
		w.locks = held
		w.found &^= effectWrite
	}
}

// underLock reports whether a mutex that more than this call of the function may have is locked for writing where ins
// runs. What a deferred call or a goroutine does it does later, and a literal does it where it is called.
func (st *state) underLock(ins ssa.Instruction) bool {
	if st.guardSums == nil {
		if st.noLockOps = st.noLockOps || !st.hasLockOps(st.globalFns); st.noLockOps {
			return false
		}
	}
	switch x := ins.(type) {
	case *ssa.Defer, *ssa.Go:
		return false
	case *ssa.MakeClosure:
		for _, r := range *x.Referrers() {
			if _, ok := r.(*ssa.DebugRef); ok {
				continue
			}
			if c, ok := r.(*ssa.Call); !ok || c.Call.Value != ssa.Value(x) || slices.Contains(c.Call.Args, ssa.Value(x)) || !st.underLock(c) {
				return false
			}
		}
		return true
	}
	for p, mode := range st.locksOf(st.ensureGuardSummaries(st.globalFns), ins.Parent())[ins] {
		if _, own := p.root.(*ssa.Alloc); !own && mode >= lockWrite {
			return true
		}
	}
	return false
}

// writesNothing reports whether every function that the parameter p may be is known, and none is seen to write what
// it captured or a package variable (effectKey.seen).
func (st *state) writesNothing(p *ssa.Parameter) bool {
	targets, all := st.passedFunctions(p, map[*ssa.Parameter]bool{})
	return all && !slices.ContainsFunc(targets, func(t calledFunc) bool {
		if t.mc != nil {
			for j := range t.mc.Bindings {
				if st.mayWriteFree(t.fn, j) {
					return true
				}
			}
		}
		return st.globalWrittenBy(t.fn) != ""
	})
}

// passedFunctions returns the functions that the calls of a literal pass for its parameter p. all is false if there may
// be others.
func (st *state) passedFunctions(p *ssa.Parameter, seen map[*ssa.Parameter]bool) (targets []calledFunc, all bool) {
	fn := p.Parent()
	i := slices.Index(fn.Params, p)
	if seen[p] {
		return nil, true
	}
	seen[p] = true
	if fn.Parent() == nil || st.contracts == nil || i < 0 || st.contracts.openCallers[fn] && !onlyCalled(fn) {
		return nil, false
	}
	sites := st.contracts.callSitesOf[fn]
	for _, site := range sites {
		args := site.ins.Common().Args
		if i >= len(args) {
			return nil, false
		}
		v := args[i]
		if c, ok := v.(*ssa.ChangeType); ok {
			v = c.X
		}
		var here []calledFunc
		known := false
		if q, ok := v.(*ssa.Parameter); ok {
			here, known = st.passedFunctions(q, seen)
		} else {
			here, known = st.calledFunctions(site.ins.Parent(), v)
		}
		if !known {
			return nil, false
		}
		targets = append(targets, here...)
	}
	return targets, len(sites) > 0
}

// writesUnderLock reports whether fn, a function of another package, writes memory of argument i only under a lock.
func (st *state) writesUnderLock(fn *ssa.Function, i int) bool {
	obj := ssaFuncObj(fn)
	if obj == nil {
		return false
	}
	var f FuncFact
	return st.pass.ImportObjectFact(obj, &f) && i < len(f.Proven) && f.Proven[i]&provenOwnLock != 0
}

// returnedEffect returns how the results of fn, a function of another package, lead to memory of argument i, as its
// summary has it: bytes.Clone returns none of it, and (*url.URL).Parse a new URL that may lead to it. For a function
// that is returned it is not asked: what that does is not known.
func (st *state) returnedEffect(fn *ssa.Function, i int) memEffect {
	sum := st.summary(fn)
	results := fn.Signature.Results()
	for r := range results.Variables() {
		if _, isFunc := r.Type().Underlying().(*types.Signature); isFunc {
			return effectReturn
		}
	}
	if sum.pessimistic {
		return effectReturn
	}
	n := results.Len()
	params := fn.Signature.Params().Len()
	if fn.Signature.Recv() != nil {
		params++
	}
	var e memEffect
	for _, l := range sum.links {
		if l.A != i || l.B < params || l.B >= params+n {
			continue // a link has the lower position first
		}
		if l.DepthB == 0 {
			return effectReturn
		}
		e = effectReturnHolder
	}
	return e
}

// holdsFunc reports whether t is, or leads to, a type of functions.
func holdsFunc(t types.Type, seen map[types.Type]bool) bool {
	t = types.Unalias(t)
	if seen[t] {
		return false
	}
	seen[t] = true
	switch u := t.Underlying().(type) {
	case *types.Signature:
		return true
	case *types.Pointer:
		return holdsFunc(u.Elem(), seen)
	case *types.Slice:
		return holdsFunc(u.Elem(), seen)
	case *types.Array:
		return holdsFunc(u.Elem(), seen)
	case *types.Map:
		return holdsFunc(u.Key(), seen) || holdsFunc(u.Elem(), seen)
	case *types.Chan:
		return holdsFunc(u.Elem(), seen)
	case *types.Struct:
		for f := range u.Fields() {
			if holdsFunc(f.Type(), seen) {
				return true
			}
		}
	}
	return false
}

// runsArg reports whether argument i of fn is a function, or a list of functions, which fn may call.
func runsArg(fn *ssa.Function, i int) bool {
	// A function of another package has no Params.
	if recv := fn.Signature.Recv(); recv != nil {
		if i--; i < 0 {
			_, isFunc := recv.Type().Underlying().(*types.Signature)
			return isFunc
		}
	}
	if i >= fn.Signature.Params().Len() {
		return true
	}
	t := fn.Signature.Params().At(i).Type().Underlying()
	if s, ok := t.(*types.Slice); ok {
		t = s.Elem().Underlying()
	}
	_, isFunc := t.(*types.Signature)
	return isFunc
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
	n := obj.Signature().Params().Len()
	if obj.Signature().Recv() != nil {
		n++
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
	if use == useOpaque || use != useClosure && i < len(fn.Params) && !isFunc(fn.Params[i].Type()) {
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
		if s.writes(i) && !isStdPath(st.pass.Pkg.Path()) && synchronises(p.Type(), map[types.Type]bool{}) &&
			st.effectOf(effectKey{fn: canonicalBodyFn(fn), i: i, use: useShared, seen: true})&effectWrite == 0 {
			out[i] |= provenOwnLock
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
	fn    *ssa.Function
	seen  bool // effectKey.seen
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
	// table: the memory is a package variable that holds functions, all of which are known (tableFuncs). What one of
	// them writes is no write to the table. runsTable says that one is called.
	table     bool
	runsTable bool
	// global: the memory is that of one package variable of this package. locks are then the mutexes that a helper holds
	// at each write that was left out for that, which is right only if alwaysUnder.
	global bool
	locks  []guardPath
	// dyn has the type of what an interface value that leads to the memory holds, where that is known (markAs).
	dyn map[ssa.Value]types.Type
	// self, if it is not nil, is a variable. To store the memory in what that leads to is not to keep it. With
	// assigns, to assign the variable or a field of it is no write.
	self    ssa.Value
	assigns bool
	// into has the values that intoKnown said yes to, for each holder. That stays so.
	into map[memUse]map[ssa.Value]bool
	// lists has the answers of loadedLocal, by their first element, that this call of putIn has gone through. All loads
	// of one variable have the same.
	lists map[*ssa.Value]bool
}

// fromTable reports whether v is a function read from the table that w follows.
func (w *effectWalk) fromTable(v ssa.Value) bool {
	return w.table && isFunc(v.Type()) && w.uses[v] != 0
}

func (w *effectWalk) mark(v ssa.Value, use memUse) { w.markAs(v, use, nil) }

// markAs is mark for an interface value that holds memory of the type as. Where it may hold more than one type, or as is
// nil, none is known.
func (w *effectWalk) markAs(v ssa.Value, use memUse, as types.Type) {
	if use == 0 {
		return
	}
	was := w.uses[v]
	if was == 0 && as != nil && w.seen && isInterface(v.Type()) {
		if w.dyn == nil {
			w.dyn = map[ssa.Value]types.Type{}
		}
		w.dyn[v] = w.st.oneType(as)
	} else if t := w.dyn[v]; t != nil && (as == nil || !types.Identical(t, as)) {
		delete(w.dyn, v)
		w.todo = append(w.todo, v)
	}
	if use |= was; use&^useClosure == useOpaque || use&^useClosure == useShared {
		use &^= useClosure // the others say more
	}
	if use == was {
		return
	}
	w.uses[v] = use
	w.todo = append(w.todo, v)
}

// oneType returns the same value for all that are identical to t: each *T of the source is another.
func (st *state) oneType(t types.Type) types.Type {
	if first, ok := st.types.At(t).(types.Type); ok {
		return first
	}
	st.types.Set(t, t)
	return t
}

// method returns the method that cc calls on an interface value that leads to the memory, if the type of what the value
// holds is known, and nothing else that cc passes leads to the memory.
func (w *effectWalk) method(cc *ssa.CallCommon) *ssa.Function {
	if !cc.IsInvoke() || w.dyn[cc.Value] == nil || slices.ContainsFunc(cc.Args, func(a ssa.Value) bool { return w.uses[a] != 0 }) {
		return nil
	}
	return w.st.methodOf(w.dyn[cc.Value], cc.Method.Pkg(), cc.Method.Name())
}

// methodOf returns the method of t with this name, also where it is that of an embedded field, or nil if that field is
// an interface.
func (st *state) methodOf(t types.Type, pkg *types.Package, name string) *ssa.Function {
	sel := st.ssa.Pkg.Prog.MethodSets.MethodSet(t).Lookup(pkg, name)
	if sel == nil {
		return nil
	}
	m, ok := sel.Obj().(*types.Func)
	if !ok {
		return nil
	}
	return st.ssa.Pkg.Prog.FuncValue(m.Origin())
}

// printed reports whether args, the last argument of the call result of callee, is a list of operands that callee prints
// (formatCallees) by methods that are here to be seen and do not write, keep or start anything with them.
func (w *effectWalk) printed(callee *ssa.Function, args, result ssa.Value) bool {
	call, ok := result.(ssa.Instruction)
	if !ok || callee == nil || !callee.Signature.Variadic() || !formatCallees[calleeFullName(callee)] || calleeFullName(callee) == "fmt.Errorf" {
		return false
	}
	for _, op := range formatOperands(args, call) {
		if op == args {
			return false // not all operands are known
		}
		if _, local := memoryIn(op).(*ssa.Alloc); !local && w.uses[op] == 0 {
			continue // a local variable may hold the memory without a use of its own (putIn)
		}
		t, parts := op.Type(), []types.Type(nil)
		switch u := t.Underlying().(type) {
		case *types.Pointer:
			parts = []types.Type{u.Elem()}
			if s, ok := u.Elem().Underlying().(*types.Struct); ok {
				parts = nil
				for f := range s.Fields() {
					parts = append(parts, f.Type())
				}
			}
		case *types.Struct:
			for f := range u.Fields() {
				parts = append(parts, f.Type())
			}
		case *types.Slice:
			parts = []types.Type{u.Elem()}
		case *types.Map:
			parts = []types.Type{u.Key(), u.Elem()}
		case *types.Basic:
			if w.uses[op] != 0 {
				return false
			}
		default:
			return false
		}
		if slices.ContainsFunc(parts, func(t types.Type) bool { return typeCallsFormatMethod(t, map[types.Type]bool{}) }) {
			return false
		}
		for name := range calledByFormat {
			if name == "Write" || w.st.ssa.Pkg.Prog.MethodSets.MethodSet(t).Lookup(nil, name) == nil {
				continue
			}
			m := w.st.methodOf(t, nil, name)
			if m == nil {
				return false
			}
			if e := w.effect(m, 0, false, useShared) &^ effectReturns; e != 0 {
				w.found |= e & effectWrite // package log does not tell of it
				return false
			}
		}
	}
	return true
}

// loaded marks v, which was read from memory or handed back by a call, unless nothing of its type can be written.
func (w *effectWalk) loaded(v ssa.Value, use memUse) {
	if use == 0 {
		return
	}
	if w.seen {
		if x, ok := v.(*ssa.Extract); ok && use == useHolder {
			if _, isCall := x.Tuple.(*ssa.Call); isCall { // one of the results
				w.holds(x)
				return
			}
		}
		if kinds.QualifiedName(v.Type()) == "context.Context" {
			return // it cannot be changed
		}
		if c, ok := v.(*ssa.Call); ok && isNewBytesReader(c) {
			return // it only reads the bytes, and what it writes is its own place in them
		}
		if _, guarded := w.st.slotOf(v); guarded {
			return // SAFE009 checks what is done with it
		}
		if use != useOpaque && w.st.holdsUnseen(v.Type(), true, map[types.Type]bool{}) {
			w.mark(v, useShared)
			return
		}
	}
	w.mark(v, w.st.leadsBy(v.Type(), use))
}

// holds marks v, a result of a call that is new memory which leads to the memory.
func (w *effectWalk) holds(v ssa.Value) {
	if c, ok := v.(*ssa.Call); ok && isNewBytesReader(c) {
		return
	}
	if !w.st.cls.Shareable(v.Type()) {
		w.mark(v, useHolder)
	}
}

func isNewBytesReader(c *ssa.Call) bool {
	obj := ssaFuncObj(c.Call.StaticCallee())
	return obj != nil && obj.FullName() == "bytes.NewReader"
}

// effect is argEffect, or that for a captured variable, for what w asks.
func (w *effectWalk) effect(fn *ssa.Function, i int, free bool, use memUse) memEffect {
	if free {
		return w.st.effectOf(effectKey{fn: canonicalBodyFn(fn), i: i, free: true, use: use.strongest(), seen: w.seen})
	}
	return w.st.argEffect(fn, i, use, w.seen, nil)
}

// argument is effect for the argument a of a call of fn, its parameter i.
func (w *effectWalk) argument(fn *ssa.Function, i int, a ssa.Value) memEffect {
	return w.st.argEffect(fn, i, w.uses[a], w.seen, w.dyn[a])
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
		case !k.opaque && (!shareable || st.holdsUnseen(t, false, map[types.Type]bool{})):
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
// values that need not be. Another type of the standard library that has one keeps it to itself, and counts only
// where std is set: a method of it may still return what it was given, as (*log.Logger).Writer does.
func (st *state) holdsUnseen(t types.Type, std bool, seen map[types.Type]bool) bool {
	t = types.Unalias(t)
	if seen[t] {
		return false
	}
	seen[t] = true
	if keepsUnseen(t) {
		return true
	}
	if n, ok := t.(*types.Named); ok && !std && n.Obj().Pkg() != nil && isStdPath(n.Obj().Pkg().Path()) {
		return false
	}
	holds := func(t types.Type) bool { return st.holdsUnseen(t, std, seen) }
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

// keepsUnseen reports whether t is one of the types that holdsUnseen looks for.
func keepsUnseen(t types.Type) bool {
	switch kinds.QualifiedName(t) {
	case "sync.Map", "sync.Pool", atomicPkg + ".Pointer", atomicPkg + ".Value":
		return true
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
		w.markAs(x, w.uses[x.X], w.dyn[x.X])
	case *ssa.MakeInterface:
		w.markAs(x, w.uses[x.X], x.X.Type())
	case *ssa.TypeAssert:
		use := w.uses[x.X]
		if use&useOpaque != 0 && !isInterface(x.AssertedType) {
			w.loaded(x, useShared)
			use &^= useOpaque
		}
		w.mark(x, use)
	case *ssa.Phi:
		for _, e := range x.Edges {
			w.markAs(x, w.uses[e], w.dyn[e])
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
		if x.Op == token.ARROW && w.seen {
			return // what is received was given away by whoever sent it
		}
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
			case useHolder:
				if w.seen {
					w.found |= effectReturnHolder
				} else {
					w.found |= effectReturn
				}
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
		switch {
		case e&effectReturn != 0:
			w.loaded(x, useShared)
		case e&effectReturnHolder != 0:
			w.holds(x)
		}
		if e&effectReturnOpaque != 0 {
			w.loaded(x, useOpaque)
		}
	case *ssa.Defer:
		w.call(x.Common(), nil)
	case *ssa.Go:
		w.call(x.Common(), nil)
		w.found |= effectStart
	case *ssa.Send, *ssa.Panic, *ssa.Select:
		if w.seen {
			w.found |= effectKeep | effectStart
			return
		}
		s, ok := x.(*ssa.Send)
		if !ok {
			w.found = effectAll
			return
		}
		if use := w.uses[s.X]; use != 0 && !w.sent(s.Chan, holderOf(use), map[ssa.Value]bool{}) {
			w.found = effectAll
		}
	case *ssa.MultiConvert:
		if w.seen {
			w.loaded(x, w.uses[x.X])
			return
		}
		w.found = effectAll
	default: // whatever is not known here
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
				if leads(x.Type()) != 0 && st.callEffect(g, fn, x.Common(), reg)&(effectReturn|effectReturnOpaque) != 0 {
					read(x)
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
	if w.assigns {
		if p, ok := pathOf(addr); ok && p.root == w.self && !strings.Contains(p.steps, "*") {
			return
		}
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
	if w.self != nil && memoryIn(dst) == w.self {
		return true
	}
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
// variables is followed there. It reports whether it could. Where w.seen it is left to effect, which leaves out what is
// written under a lock that the caller of the literal holds.
func (w *effectWalk) enter(mc *ssa.MakeClosure) bool {
	fn, ok := mc.Fn.(*ssa.Function)
	if !ok || w.g != nil || w.seen || len(fn.Blocks) == 0 || fn.Parent() != mc.Parent() {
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
			e |= w.effect(fn, j, true, use)
		}
	}
	w.found |= e &^ effectReturns
	switch {
	case e&(effectReturn|effectReturnHolder) != 0:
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
		w.found |= e &^ effectReturns
		return e
	}
	if cc.IsInvoke() && kinds.QualifiedName(cc.Value.Type()) == "reflect.Type" {
		return effectReturnOpaque // only package reflect makes types, and nobody can write them
	}
	callee := cc.StaticCallee()
	if m, f := mapRange(cc); m != nil && w.uses[m] != 0 {
		e = w.mapRangeEffect(f)
		w.found |= e
		// What the callback captured is counted where it is made.
		return e
	}
	if callee == nil && w.seen && !cc.IsInvoke() {
		if targets, all := w.st.calledFunctions(w.fn, cc.Value); all {
			return w.callOf(cc, targets)
		}
	}
	if mc, ok := cc.Value.(*ssa.MakeClosure); ok && w.uses[mc] != 0 {
		e = w.closure(mc)
	} else if w.fromTable(cc.Value) {
		w.runsTable = true
	} else if m := w.method(cc); m != nil {
		e = w.effect(m, 0, false, useShared)
		w.found |= e &^ effectReturns
		return e
	} else if use := w.uses[cc.Value]; use&^(useClosure|useOpaque) != 0 {
		e = effectAll // a method of an interface value, or a function value, that leads to the memory
	} else if use&useOpaque != 0 {
		if e = effectReturnOpaque; cc.IsInvoke() && !onlyAsks(cc) && !w.seen {
			e = effectAll
		}
	}
	if len(cc.Args) > 1 && w.uses[cc.Args[0]] == useOpaque && isErrorsAs(callee) {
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
		case i == 0 && loadsAtomically(callee):
			e |= effectReturn
		case w.seen && i == len(cc.Args)-1 && w.printed(callee, a, result):
		case w.seen && i > 0 && isSyncMethod(callee) && w.st.leadsBy(a.Type(), use) != 0:
			w.putIn(cc.Args[0], use) // m.Store(k, v): it may be loaded from there
			e |= effectReturn
		case w.seen && w.st.leadsBy(a.Type(), use) == useOpaque:
			e |= w.opaqueArg(callee, i)
		case w.seen && w.st.cls.Shareable(a.Type()):
			e |= w.unseenEffect(callee, i, a, use)
		case cc.IsInvoke() || callee == nil:
			e = effectAll
		case i == 0 && callee.Signature.Recv() != nil && w.fromTable(a) && len(callee.Blocks) == 0:
			w.runsTable = true // http.HandlerFunc.ServeHTTP
		default:
			if mc, ok := cc.Value.(*ssa.MakeClosure); ok && w.enter(mc) {
				w.mark(callee.Params[i], use)
				w.mark(mc, useClosure)
				continue
			}
			here := w.argument(callee, i, a)
			if here&effectKeep != 0 && w.self != nil && !w.st.summary(callee).leaks(i) &&
				slices.ContainsFunc(cc.Args, func(b ssa.Value) bool { return b != a && memoryIn(b) == w.self }) {
				here &^= effectKeep // it is put in what another argument leads to
			}
			e |= here
		}
	}
	w.found |= e &^ effectReturns
	return e
}

// opaqueArg is effect where w.seen, for argument i, which leads to the memory as useOpaque has it. Only a function whose
// body is here is seen to write through it.
func (w *effectWalk) opaqueArg(callee *ssa.Function, i int) memEffect {
	if callee == nil {
		return effectReturnOpaque
	}
	return w.effect(callee, i, false, useOpaque)
}

// unseenEffect is effect where w.seen, for argument a of a type that is safe to share: all that counts is what is done
// with the values that it keeps. What sync.Pool hands out has one user at a time.
func (w *effectWalk) unseenEffect(callee *ssa.Function, i int, a ssa.Value, use memUse) memEffect {
	if callee == nil || !w.st.holdsUnseen(a.Type(), true, map[types.Type]bool{}) {
		return 0
	}
	if len(canonicalBodyFn(callee).Blocks) != 0 {
		return w.effect(callee, i, false, use)
	}
	if obj := ssaFuncObj(callee); i == 0 && callee.Signature.Recv() != nil && obj != nil && obj.FullName() != "(*sync.Pool).Get" {
		return effectReturn
	}
	return 0
}

// isSyncMethod reports whether fn is a method of a type of sync or sync/atomic that keeps values: a map, a pointer.
func isSyncMethod(fn *ssa.Function) bool {
	if fn == nil || fn.Signature.Recv() == nil {
		return false
	}
	p, ok := fn.Signature.Recv().Type().(*types.Pointer)
	return ok && keepsUnseen(p.Elem())
}

// callOf is call for a function value, where targets are all that it may be. Where the value leads to the memory, so
// may all that a literal among them captured.
func (w *effectWalk) callOf(cc *ssa.CallCommon, targets []calledFunc) memEffect {
	var e memEffect
	for _, t := range targets {
		switch use := w.uses[cc.Value]; {
		case t.mc != nil && use&^(useClosure|useOpaque) != 0:
			for j := range t.mc.Bindings {
				e |= w.effect(t.fn, j, true, useShared)
			}
		case use&useOpaque != 0:
			e |= effectReturnOpaque // what it does besides was counted where it is made
		}
		for i, a := range cc.Args {
			switch use := w.uses[a]; {
			case use == 0:
			case w.st.leadsBy(a.Type(), use) == useOpaque:
				e |= w.opaqueArg(t.fn, i)
			case !w.st.cls.Shareable(a.Type()):
				e |= w.argument(t.fn, i, a)
			}
		}
	}
	w.found |= e &^ effectReturns
	return e
}

// onlyAsks reports whether the interface method that cc calls takes nothing and returns something, as Error, Unwrap
// and Timeout do. Such a method is taken to be a read.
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
func (w *effectWalk) mapRangeEffect(f ssa.Value) memEffect {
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
	return (w.effect(fn, 0, false, useShared) | w.effect(fn, 1, false, useShared)) &^ effectReturns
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
	case "close":
		if w.seen {
			return 0
		}
	}
	return effectAll
}

func isUnsafeOrUintptr(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && (b.Kind() == types.UnsafePointer || b.Kind() == types.Uintptr)
}

// globalWrittenBy returns the name of a package variable that fn, or a function of this package it runs, may write in a
// way that SAFE006 does not see, as effectKey.seen has it: through a variable that a literal captured, a method value, an
// iterator. It returns "" if there is none. A variable that SAFE006 reports, or that a directive answers for, is
// left out.
func (st *state) globalWrittenBy(fn *ssa.Function) string {
	if name, ok := st.writtenGlobal[fn]; ok {
		return name
	}
	if st.writtenGlobal == nil {
		st.writtenGlobal = map[*ssa.Function]string{}
	}
	found := ""
	seen := map[*ssa.Function]bool{}
	var visit func(fn *ssa.Function)
	visit = func(fn *ssa.Function) {
		if fn = canonicalBodyFn(fn); fn == nil || seen[fn] || found != "" || len(fn.Blocks) == 0 || !st.followable(fn) {
			return
		}
		seen[fn] = true
		name, known := st.writtenGlobal[fn]
		if known {
			found = name
			return
		}
		here := st.globalUse(fn)
		if found = here.writes; found != "" {
			return
		}
		for _, f := range here.runs {
			visit(f)
		}
		if found != "" {
			st.writtenGlobal[fn] = found
		}
	}
	visit(fn)
	if found == "" {
		for f := range seen { // nor does any of these
			st.writtenGlobal[f] = ""
		}
	}
	st.writtenGlobal[fn] = found
	return found
}

// globalUse is what one function does with package variables, for globalWrittenBy.
type globalUse struct {
	writes string          // the name of one that it writes
	runs   []*ssa.Function // the functions it may run
}

func (st *state) globalUse(fn *ssa.Function) globalUse {
	if u, ok := st.globalUses[fn]; ok {
		return u
	}
	if st.globalUses == nil {
		st.globalUses = map[*ssa.Function]globalUse{}
	}
	u := st.usesGlobals(fn)
	st.globalUses[fn] = u
	return u
}

func (st *state) usesGlobals(fn *ssa.Function) (out globalUse) {
	from := map[ssa.Value]string{}
	uses := map[*ssa.Global][]ssa.Instruction{} // which have no list of them
	var opBuf [8]*ssa.Value
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		for _, op := range ins.Operands(opBuf[:0]) {
			switch x := (*op).(type) {
			case *ssa.Global:
				if at := uses[x]; len(at) > 0 && at[len(at)-1] == ins {
					continue
				} else if len(at) == 0 {
					if name, ok := st.unseenGlobal(ssautil.GlobalOrigin{Global: x}); ok && !st.filledOnce(x, fn) {
						from[x] = name
					}
					if _, isFunc := x.Type().(*types.Pointer).Elem().Underlying().(*types.Signature); isFunc {
						held, _ := st.tableFuncs(x)
						out.runs = append(out.runs, held...)
					}
				}
				uses[x] = append(uses[x], ins)
			case *ssa.Function:
				if out.runs = append(out.runs, x); out.writes == "" && st.writesOwnGlobal(x) {
					out.writes = "used by " + calleeName(x)
				}
			}
		}
		if c, ok := ins.(ssa.CallInstruction); ok && c.Common().IsInvoke() {
			targets, _, _, _ := st.interfaceCallTargets(fn, c.Common())
			out.runs = append(out.runs, targets...)
		}
	})
	for _, r := range st.globalsReturned(fn) {
		if name, ok := st.unseenGlobal(r.origin); ok {
			from[r.v] = name
		}
	}
	if out.writes != "" {
		return out
	}
	var values []ssa.Value
	for v := range from {
		values = append(values, v)
	}
	slices.SortFunc(values, func(a, b ssa.Value) int {
		return cmp.Or(cmp.Compare(from[a], from[b]), cmp.Compare(a.Name(), b.Name()))
	})
	for _, v := range values {
		w := st.walkOf(fn, true)
		var held []*ssa.Function
		if g, ok := v.(*ssa.Global); ok {
			if holdsFunc(g.Type(), map[types.Type]bool{}) {
				held, w.table = st.tableFuncs(g)
			}
			w.uses[g], w.global = useShared, g.Pkg == st.ssa.Pkg
			for _, ins := range uses[g] {
				w.step(ins)
			}
		} else {
			w.mark(v, useShared)
		}
		if w.run()&effectWrite != 0 || w.locks != nil && !st.alwaysUnder(v.(*ssa.Global), w.locks) {
			return globalUse{writes: from[v]}
		}
		if w.runsTable {
			out.runs = append(out.runs, held...)
		}
	}
	return out
}

// returnedGlobal is a value of a function that a call returned, or one of the results of a call, and the package
// variable that it is memory of.
type returnedGlobal struct {
	v      ssa.Value
	origin ssautil.GlobalOrigin
}

// globalsReturned returns the memory of package variables that the calls in fn return.
func (st *state) globalsReturned(fn *ssa.Function) []returnedGlobal {
	if r, ok := st.returnedGlobals[fn]; ok {
		return r
	}
	var out []returnedGlobal
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		var result ssa.Value
		switch x := ins.(type) {
		case *ssa.Call:
			result = x
		case *ssa.Extract:
			if _, ok := x.Tuple.(*ssa.Call); ok { // else it is taken from memory that is followed already
				result = x
			}
		}
		if result == nil || st.cls.Shareable(result.Type()) {
			return
		}
		if o, ok, _ := ssautil.GlobalOriginOf(result, globalWalkBudget, st.returnsGlobal, st.mayHold); ok {
			out = append(out, returnedGlobal{result, o})
		}
	})
	if st.returnedGlobals == nil {
		st.returnedGlobals = map[*ssa.Function][]returnedGlobal{}
	}
	st.returnedGlobals[fn] = out
	return out
}

// writesOwnGlobal reports whether fn, a function of another package, may write a package variable there with no
// report in that package.
func (st *state) writesOwnGlobal(fn *ssa.Function) bool {
	obj := ssaFuncObj(fn)
	if obj == nil || obj.Pkg() == nil || obj.Pkg() == st.pass.Pkg || isStdPath(obj.Pkg().Path()) {
		return false
	}
	// Not the signature of fn, which has no receiver where it is a method value.
	n := obj.Signature().Params().Len()
	if obj.Signature().Recv() != nil {
		n++
	}
	var f FuncFact
	return st.pass.ImportObjectFact(obj.Origin(), &f) && len(f.Proven) == 2*n+1 && f.Proven[2*n]&writesGlobal != 0
}

// tableFuncs returns the functions that the initialisation of this package puts in the package variable g, as in
//
//	var ops = map[string]func(int) int{"double": double}
//
// all is false if g may hold others.
func (st *state) tableFuncs(g *ssa.Global) (fns []*ssa.Function, all bool) {
	if t, ok := st.tables[g]; ok {
		return t.fns, t.all
	}
	if st.tables == nil {
		st.tables = map[*ssa.Global]funcTable{}
	}
	if g.Pkg == st.ssa.Pkg {
		fns, all = st.findTableFuncs(g)
	}
	st.tables[g] = funcTable{fns, all}
	return fns, all
}

type funcTable struct {
	fns []*ssa.Function
	all bool
}

func (st *state) findTableFuncs(g *ssa.Global) (fns []*ssa.Function, all bool) {
	all = !st.mutatedGlobals[g] && !token.IsExported(g.Name())
	in := map[ssa.Value]bool{g: true} // what is part of g
	var todo []ssa.Value
	hold := func(v ssa.Value) {
		if !holdsFunc(v.Type(), map[types.Type]bool{}) {
			return
		}
		if c, ok := v.(*ssa.Const); ok && c.Value == nil {
			return
		}
		if f := funcOf(v); f != nil {
			fns = append(fns, f)
			return
		}
		switch root := memoryIn(v); root.(type) {
		case *ssa.Alloc, *ssa.MakeMap, *ssa.MakeSlice:
			if !in[root] {
				in[root] = true
				todo = append(todo, root)
			}
		default:
			all = false
		}
	}
	for _, s := range st.initStores()[g] {
		hold(s.val)
	}
	for len(todo) > 0 {
		c := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		ssautil.ForEachInstr(c.Parent(), func(ins ssa.Instruction) {
			switch x := ins.(type) {
			case *ssa.Store:
				if memoryIn(x.Addr) == c {
					hold(x.Val)
				}
			case *ssa.MapUpdate:
				if memoryIn(x.Map) == c {
					hold(x.Value)
				}
			}
		})
	}
	return fns, all
}

// memoryIn returns the variable, map or slice that v is, is a part of or was loaded from.
func memoryIn(v ssa.Value) ssa.Value {
	for {
		switch x := v.(type) {
		case *ssa.FieldAddr:
			v = x.X
		case *ssa.IndexAddr:
			v = x.X
		case *ssa.Slice:
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		case *ssa.UnOp:
			if x.Op != token.MUL {
				return v
			}
			v = x.X
		default:
			return v
		}
	}
}

// unseenGlobal returns the name of the package variable o if it can be written with no report at the write.
func (st *state) unseenGlobal(o ssautil.GlobalOrigin) (name string, ok bool) {
	name = foreignWrite{origin: o}.name()
	g := o.Global
	if g == nil {
		return name, !isStdPath(o.Getter.Pkg.Pkg.Path()) && !st.foreignReported().origins[o]
	}
	t := g.Type().(*types.Pointer).Elem()
	switch t.Underlying().(type) {
	case *types.Signature, *types.Interface:
		return "", false // what a function or a method of it writes is not the variable
	}
	if st.cls.Shareable(t) && !st.isPlainMemory(t) || locksItself(t) || st.isFrozenGlobal(g) {
		return "", false
	}
	if g.Pkg != st.ssa.Pkg {
		f := st.globalVarFact(g)
		return name, !f.Guarded && !f.Unsafe && !isStdPath(g.Pkg.Pkg.Path()) && !st.foreignReported().origins[o]
	}
	v, isVar := g.Object().(*types.Var)
	return g.Name(), isVar && st.ix.Guarded[v] == nil && !st.ix.Muted(v.Pos(), GlobalUse) && len(st.globalWrites[g]) == 0
}

// isPlainMemory reports whether t, a type that is safe to share, is so only as a value: a variable of it, a number
// or a struct of numbers, can still be written by way of its address. Where it has a mutex, underLock tells.
func (st *state) isPlainMemory(t types.Type) bool {
	switch t.Underlying().(type) {
	case *types.Basic, *types.Struct, *types.Array:
		return !st.cls.Shareable(types.NewPointer(t))
	}
	return false
}

// locksItself reports whether t is, or points to, a type of the standard library that brings its own lock.
func locksItself(t types.Type) bool {
	if p, ok := types.Unalias(t).(*types.Pointer); ok {
		t = p.Elem()
	}
	n, ok := types.Unalias(t).(*types.Named)
	return ok && n.Obj().Pkg() != nil && isStdPath(n.Obj().Pkg().Path()) && synchronises(t, map[types.Type]bool{})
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
