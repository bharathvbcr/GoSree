package ownership

import (
	"cmp"
	"go/token"
	"go/types"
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
	effectWrite  memEffect = 1 << iota // it may be written
	effectKeep                         // it may be put where it can be found later, other than in a result
	effectStart                        // it may be given to a goroutine
	effectReturn                       // a result may lead to it

	effectAll = effectWrite | effectKeep | effectStart | effectReturn

	// effectReturnHolder: a result may be new memory that leads to it, as useHolder has it. It is told from
	// effectReturn only where effectKey.seen.
	effectReturnHolder memEffect = 1 << 4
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

	// provenOwnLock: all that the function is seen to write of what the argument leads to, it writes under a lock. It
	// is said only of an argument that brings a lock, which is no function literal, so the bit is free.
	provenOwnLock = provenRunNoStart

	// writesGlobal is of the byte behind those of the arguments, which is there only if this holds: the function may
	// write a package variable of its package (globalWrittenBy).
	writesGlobal = 1
)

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
}

// paramEffect returns what a call of fn may do with memory that argument i leads to.
func (st *state) paramEffect(fn *ssa.Function, i int, use memUse) memEffect {
	return st.effectOf(effectKey{fn: canonicalBodyFn(fn), i: i, use: use.strongest()})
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
	w := &effectWalk{st: st, fn: fn, seen: true, uses: map[ssa.Value]memUse{}}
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
	if st.effectOpen == depth {
		st.effectOpen = math.MaxInt
	}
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
			to := effectKey{fn: canonicalBodyFn(m), i: k.i, use: k.use, seen: k.seen}
			if isBoundMethodWrapper(fn) {
				if to.i++; k.free {
					to.i, to.use = 0, useShared
				}
			}
			return st.effectOf(to)
		}
		if k.free {
			return effectAll
		}
		e := st.importedEffect(fn, k.i, k.use)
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
	w := &effectWalk{st: st, fn: fn, seen: k.seen, uses: map[ssa.Value]memUse{}}
	switch {
	case k.free && k.i < len(fn.FreeVars):
		w.mark(fn.FreeVars[k.i], k.use)
	case !k.free && k.i < len(fn.Params):
		w.mark(fn.Params[k.i], k.use)
	default:
		return effectAll
	}
	return w.run()
}

// run follows what is marked to every use.
func (w *effectWalk) run() memEffect {
	for len(w.todo) > 0 && w.found != effectAll {
		v := w.todo[len(w.todo)-1]
		w.todo = w.todo[:len(w.todo)-1]
		refs := v.Referrers()
		if refs == nil {
			return effectAll
		}
		for _, ref := range *refs {
			w.step(ref)
		}
	}
	return w.found
}

// step is instr, but for writes under a lock where w.seen.
func (w *effectWalk) step(ins ssa.Instruction) {
	before := w.found
	w.instr(ins)
	if w.seen && w.found&^before&effectWrite != 0 && w.st.underLock(ins) {
		w.found &^= effectWrite
	}
}

// underLock reports whether a mutex that more than this call of the function may have is locked for writing where ins
// runs. What a deferred call or a goroutine does it does later, and a literal does it where it is called.
func (st *state) underLock(ins ssa.Instruction) bool {
	if st.guardSums == nil && !st.hasLockOps(st.globalFns) {
		return false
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
		if s.writes(i) && !isStdPath(st.pass.Pkg.Path()) && synchronises(p.Type(), map[types.Type]bool{}) &&
			st.effectOf(effectKey{fn: canonicalBodyFn(fn), i: i, use: useShared, seen: true})&effectWrite == 0 {
			out[i] |= provenOwnLock
		}
		if _, isFunc := p.Type().Underlying().(*types.Signature); isFunc {
			out[i] |= bits(st.paramEffect(fn, i, useClosure)) * provenRunNoWrite
		}
	}
	if !isStdPath(st.pass.Pkg.Path()) && st.globalWrittenBy(fn) != "" {
		return append(out, writesGlobal)
	}
	if !slices.ContainsFunc(out, func(b byte) bool { return b != 0 }) {
		return nil
	}
	return out
}

// effectWalk follows memory through one function, from the value it comes in by.
type effectWalk struct {
	st    *state
	fn    *ssa.Function
	seen  bool // effectKey.seen
	uses  map[ssa.Value]memUse
	todo  []ssa.Value
	found memEffect
	// opaque are the values of an interface type that counts as shareable, such as error, which were loaded from
	// the memory. They matter only where one is asserted to be of a type that can be written.
	opaque map[ssa.Value]bool
	// table: the memory is a package variable that holds functions, all of which are known (tableFuncs). What one of
	// them writes is no write to the table. runsTable says that one is called.
	table     bool
	runsTable bool
}

// fromTable reports whether v is a function read from the table that w follows.
func (w *effectWalk) fromTable(v ssa.Value) bool {
	_, isFunc := v.Type().Underlying().(*types.Signature)
	return w.table && isFunc && w.uses[v] != 0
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
	}
	switch {
	case !w.st.cls.Shareable(v.Type()) || holdsUnseen(v.Type(), map[types.Type]bool{}):
		w.mark(v, useShared)
	case types.IsInterface(v.Type()):
		w.markOpaque(v)
	}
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

// effect is effectOf for what w asks, use with memory that parameter or captured variable i of fn leads to.
func (w *effectWalk) effect(fn *ssa.Function, i int, free bool, use memUse) memEffect {
	return w.st.effectOf(effectKey{canonicalBodyFn(fn), i, free, use.strongest(), w.seen})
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
		if w.uses[x.Val] != 0 {
			w.putIn(x.Addr)
		}
	case *ssa.MapUpdate:
		w.write(x.Map)
		if w.uses[x.Key]|w.uses[x.Value] != 0 {
			w.putIn(x.Map)
		}
	case *ssa.Return:
		if !w.seen {
			w.found |= effectReturn
			return
		}
		for _, r := range x.Results {
			switch w.uses[r] {
			case 0:
			case useHolder:
				w.found |= effectReturnHolder
			default:
				w.found |= effectReturn
			}
		}
	case *ssa.MakeClosure:
		w.closure(x)
	case *ssa.Call:
		switch e := w.call(x.Common(), x); {
		case e&effectReturn != 0:
			w.loaded(x, useShared)
		case e&effectReturnHolder != 0:
			w.holds(x)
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
		w.found = effectAll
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
			e |= w.effect(fn, j, true, use)
		}
	}
	w.found |= e &^ (effectReturn | effectReturnHolder)
	if e&(effectReturn|effectReturnHolder) != 0 {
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
		w.found |= e &^ (effectReturn | effectReturnHolder)
		return e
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
	} else if w.uses[cc.Value]&^useClosure != 0 {
		e = effectAll // a method of an interface value, or a function value, that leads to the memory
	}
	for i, a := range cc.Args {
		use := w.uses[a]
		switch {
		case use == 0 || w.st.locksOnly(callee, a):
		case w.seen && w.st.cls.Shareable(a.Type()):
			e |= w.unseenEffect(callee, i, a, use)
		case cc.IsInvoke() || callee == nil:
			e = effectAll
		case i == 0 && callee.Signature.Recv() != nil && w.fromTable(a) && len(callee.Blocks) == 0:
			w.runsTable = true // http.HandlerFunc.ServeHTTP
		case w.seen && i > 0 && isSyncMethod(callee):
			w.putIn(cc.Args[0]) // m.Store(k, v): it may be loaded from there
			e |= effectReturn
		default:
			e |= w.effect(callee, i, false, use)
		}
	}
	w.found |= e &^ (effectReturn | effectReturnHolder)
	return e
}

// unseenEffect is effect where w.seen, for argument a of a type that is safe to share: all that counts is what is done
// with the values that it keeps. What sync.Pool hands out has one user at a time.
func (w *effectWalk) unseenEffect(callee *ssa.Function, i int, a ssa.Value, use memUse) memEffect {
	if callee == nil || !holdsUnseen(a.Type(), map[types.Type]bool{}) {
		return 0
	}
	if isSyncMethod(callee) {
		if i == 0 && ssaFuncObj(callee).FullName() != "(*sync.Pool).Get" {
			return effectReturn
		}
		return 0
	}
	if len(canonicalBodyFn(callee).Blocks) == 0 {
		return 0
	}
	return w.effect(callee, i, false, use)
}

// isSyncMethod reports whether fn is a method of a type of sync or sync/atomic that keeps values: a map, a pointer.
func isSyncMethod(fn *ssa.Function) bool {
	recv := fn.Signature.Recv()
	return recv != nil && holdsUnseen(recv.Type(), map[types.Type]bool{}) && kinds.QualifiedName(recv.Type().(*types.Pointer).Elem()) != ""
}

// callOf is call for a function value, where targets are all that it may be. Where the value leads to the memory, so
// may all that a literal among them captured.
func (w *effectWalk) callOf(cc *ssa.CallCommon, targets []calledFunc) memEffect {
	var e memEffect
	for _, t := range targets {
		if t.mc != nil && w.uses[cc.Value]&^useClosure != 0 {
			for j := range t.mc.Bindings {
				e |= w.effect(t.fn, j, true, useShared)
			}
		}
		for i, a := range cc.Args {
			if use := w.uses[a]; use != 0 && !w.st.cls.Shareable(a.Type()) {
				e |= w.effect(t.fn, i, false, use)
			}
		}
	}
	w.found |= e &^ (effectReturn | effectReturnHolder)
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
	return (w.effect(fn, 0, false, useShared) | w.effect(fn, 1, false, useShared)) &^ effectReturn // it returns a bool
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
					if name, ok := st.unseenGlobal(ssautil.GlobalOrigin{Global: x}); ok {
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
		var result ssa.Value
		switch x := ins.(type) {
		case *ssa.Call:
			result = x
		case *ssa.Extract:
			if _, ok := x.Tuple.(*ssa.Call); ok { // else it is taken from what is marked already
				result = x
			}
		}
		if result != nil && !st.cls.Shareable(result.Type()) {
			if o, ok, _ := ssautil.GlobalOriginOf(result, globalWalkBudget, st.returnsGlobal, st.mayHold); ok {
				if name, ok := st.unseenGlobal(o); ok {
					from[result] = name
				}
			}
		}
	})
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
		w := &effectWalk{st: st, fn: fn, seen: true, uses: map[ssa.Value]memUse{}}
		var held []*ssa.Function
		if g, ok := v.(*ssa.Global); ok {
			if holdsFunc(g.Type(), map[types.Type]bool{}) {
				held, w.table = st.tableFuncs(g)
			}
			w.uses[g] = useShared
			for _, ins := range uses[g] {
				w.step(ins)
			}
		} else {
			w.mark(v, useShared)
		}
		if w.run()&effectWrite != 0 {
			return globalUse{writes: from[v]}
		}
		if w.runsTable {
			out.runs = append(out.runs, held...)
		}
	}
	return out
}

// writesOwnGlobal reports whether fn, a function of another package, may write a package variable there with no
// report in that package.
func (st *state) writesOwnGlobal(fn *ssa.Function) bool {
	obj := ssaFuncObj(fn)
	if obj == nil || obj.Pkg() == nil || obj.Pkg() == st.pass.Pkg || isStdPath(obj.Pkg().Path()) {
		return false
	}
	n := fn.Signature.Params().Len()
	if fn.Signature.Recv() != nil {
		n++
	}
	var f FuncFact
	return st.pass.ImportObjectFact(obj, &f) && n < len(f.Proven) && f.Proven[n]&writesGlobal != 0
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
		return name, !isStdPath(o.Getter.Pkg.Pkg.Path()) && !slices.ContainsFunc(st.foreignWrites, func(w foreignWrite) bool { return w.origin == o })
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
		return name, !f.Guarded && !f.Unsafe && !isStdPath(g.Pkg.Pkg.Path()) &&
			!slices.ContainsFunc(st.foreignWrites, func(w foreignWrite) bool { return w.origin == o })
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
