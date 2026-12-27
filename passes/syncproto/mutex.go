package syncproto

import (
	"fmt"
	"go/token"
	"go/types"
	"maps"
	"slices"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/kinds"
)

// SYNC004 reports a lock or unlock of a sync.Mutex or sync.RWMutex only where its state is certain:
//
//   - a Lock of a mutex that this function holds on every path here (a self-deadlock), when nothing in
//     between, and nobody but the function that locked it, ever unlocks that field or variable;
//   - two Locks in a row, and then two Unlocks, whoever else unlocks it;
//   - an Unlock of a mutex that this function unlocked on every path here, or made and never locked;
//   - an Unlock in a function that is never entered with the mutex locked: the mutex is an unexported
//     field or variable whose every Lock in the package is over before the locking function returns or
//     calls code that is not known.
//
// Everything else is left alone. An Unlock alone in a function is usually one half of a pair (an
// exported Unlock method, a release function, a transaction's Commit), and the other half is elsewhere.
//
// Two notions of "the same mutex" are used. A lockKey is one mutex for certain; facts that must hold
// are kept by key. A lockClass is every mutex that a field, variable or local names; facts that may
// hold are kept by class.

// lockKey is one mutex: the fields path away from the value root.
type lockKey struct {
	root ssa.Value
	path string
}

// lockClass is a field or package variable (*types.Var), a local (*ssa.Alloc), or anyLock.
type lockClass any

// anyLock is the class of a mutex reached through a pointer of unknown origin.
type anyLock struct{}

type classSet map[lockClass]bool

// has reports whether a mutex of class c may be one of s.
func (s classSet) has(c lockClass) bool {
	return s[c] || s[anyLock{}] || c == (anyLock{}) && len(s) > 0
}

func (s classSet) addAll(o classSet) (changed bool) {
	for c := range o {
		if !s[c] {
			s[c], changed = true, true
		}
	}
	return changed
}

// mutexCall is the method of sync.Mutex or sync.RWMutex that call calls and its receiver.
func mutexCall(call *ssa.CallCommon) (method string, recv ssa.Value, rw bool) {
	fn := call.StaticCallee()
	if fn == nil || len(call.Args) == 0 || !isMutexPtr(call.Args[0].Type()) {
		return "", nil, false
	}
	obj, ok := fn.Object().(*types.Func)
	if !ok || obj.Pkg() == nil || obj.Pkg().Path() != "sync" {
		return "", nil, false
	}
	switch obj.Name() {
	case "Lock", "Unlock", "RLock", "RUnlock", "TryLock", "TryRLock":
		p := types.Unalias(call.Args[0].Type()).Underlying().(*types.Pointer)
		return obj.Name(), call.Args[0], kinds.QualifiedName(p.Elem()) == "sync.RWMutex"
	}
	return "", nil, false
}

func isMutexPtr(t types.Type) bool {
	p, ok := types.Unalias(t).Underlying().(*types.Pointer)
	if !ok {
		return false
	}
	name := kinds.QualifiedName(p.Elem())
	return name == "sync.Mutex" || name == "sync.RWMutex"
}

// mutexFunc is what one function may do to locks, itself or through the functions it calls.
type mutexFunc struct {
	locks, unlocks classSet
	// frees are the classes it may unlock without having locked them: its caller's locks.
	frees classSet
	// unknown means it may run code that is not known, which may do anything.
	unknown bool
	// enteredHolding are the classes that may be locked when it is called.
	enteredHolding classSet
	callers        []*ssa.Function
	direct         bool // locks or unlocks a mutex itself
}

type mutexChecker struct {
	st    *state
	funcs map[*ssa.Function]*mutexFunc
	order []*ssa.Function
	// madeBy is the MakeClosure of each function literal that has just one.
	madeBy map[*ssa.Function]*ssa.MakeClosure
	stable map[ssa.Value]ssa.Value
	class  map[lockKey]lockClass
	// defers are the defer statements of each function, by block and then by place in it, and deferAt
	// is the place of each in that list.
	defers  map[*ssa.Function][]*ssa.Defer
	deferAt map[*ssa.Defer]int
	freed   classSet // the classes that some function unlocks without having locked them
	// panics is whether it matters what is locked when a function panics: some function unlocks a
	// field or package variable that it has not locked.
	panics bool
	// recovers is whether this package calls recover. Only then is a nil pointer taken for a way out.
	recovers bool
	// handedOff are the classes that a goroutine or a function value may unlock for another function.
	handedOff classSet
	// leftLocked are the classes that may be locked while code runs that did not lock them and is not
	// known to be called with them locked.
	leftLocked classSet
}

func (st *state) checkMutexes() {
	m := &mutexChecker{
		st: st, funcs: map[*ssa.Function]*mutexFunc{}, madeBy: map[*ssa.Function]*ssa.MakeClosure{},
		stable: map[ssa.Value]ssa.Value{}, class: map[lockKey]lockClass{}, defers: map[*ssa.Function][]*ssa.Defer{}, deferAt: map[*ssa.Defer]int{}, freed: classSet{},
		handedOff: classSet{}, leftLocked: classSet{},
	}
	var add func(fn *ssa.Function)
	add = func(fn *ssa.Function) {
		if m.funcs[fn] != nil {
			return
		}
		m.funcs[fn] = &mutexFunc{locks: classSet{}, unlocks: classSet{}, frees: classSet{}, enteredHolding: classSet{}}
		m.order = append(m.order, fn)
		for _, a := range fn.AnonFuncs {
			add(a)
		}
	}
	for _, fn := range st.allFuncs {
		add(fn)
	}
	// Function literals in package variables.
	if init := st.ssaProg.Pkg.Func("init"); init != nil {
		add(init)
	}
	m.collectClosures()
	if !m.summarise() {
		return // no mutex in this package
	}
	flows := map[*ssa.Function]map[*ssa.BasicBlock]*lockState{}
	m.settle(func(fn *ssa.Function) bool {
		if !m.relevant(fn) {
			return false
		}
		freed := classSet{}
		flows[fn] = m.flow(fn, func(ev lockEvent) {
			if ev.kind == evFree {
				freed[ev.class] = true
			}
		})
		return m.funcs[fn].frees.addAll(freed)
	})
	for _, f := range m.funcs {
		m.freed.addAll(f.frees)
	}
	for c := range m.freed {
		if _, ok := c.(*types.Var); ok {
			m.panics = true
		}
	}
	m.findHandOffs()
	m.findHeldEntries(flows)
	for _, fn := range m.order {
		if in := flows[fn]; in != nil && m.funcs[fn].direct {
			m.replay(fn, in, func(ev lockEvent) { m.report(fn, ev) })
		}
	}
}

// relevant reports whether fn does anything to a lock.
func (m *mutexChecker) relevant(fn *ssa.Function) bool {
	f := m.funcs[fn]
	return len(fn.Blocks) > 0 && (f.direct || len(f.unlocks) > 0)
}

func (m *mutexChecker) collectClosures() {
	twice := map[*ssa.Function]bool{}
	for _, fn := range m.order {
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				if call := callOf(ins); call != nil {
					if b, ok := call.Value.(*ssa.Builtin); ok && b.Name() == "recover" {
						m.recovers = true
					}
				}
				if d, ok := ins.(*ssa.Defer); ok {
					m.deferAt[d] = len(m.defers[fn])
					m.defers[fn] = append(m.defers[fn], d)
				}
				if mc, ok := ins.(*ssa.MakeClosure); ok {
					f := mc.Fn.(*ssa.Function)
					if m.madeBy[f] != nil {
						twice[f] = true
					}
					m.madeBy[f] = mc
				}
			}
		}
	}
	for f := range twice {
		delete(m.madeBy, f)
	}
}

// settle runs step on every function, and again on the callers of each one it changes.
func (m *mutexChecker) settle(step func(*ssa.Function) bool) {
	work := slices.Clone(m.order)
	queued := map[*ssa.Function]bool{}
	for _, fn := range work {
		queued[fn] = true
	}
	for len(work) > 0 {
		fn := work[0]
		work = work[1:]
		queued[fn] = false
		if step(fn) {
			for _, c := range m.funcs[fn].callers {
				if !queued[c] {
					queued[c] = true
					work = append(work, c)
				}
			}
		}
	}
}

// callee is the function of this package that call calls, if it is known.
func (m *mutexChecker) callee(call *ssa.CallCommon) *mutexFunc {
	fn := call.StaticCallee()
	if fn == nil {
		return nil
	}
	if o := fn.Origin(); o != nil {
		fn = o
	}
	return m.funcs[fn]
}

// quietPackages wait for nothing, and run other code only if they are handed it (handsCode).
var quietPackages = map[string]bool{
	"bytes": true, "errors": true, "math": true, "math/bits": true, "math/rand": true,
	"math/rand/v2": true, "strconv": true, "strings": true, "unicode": true, "unicode/utf8": true,
}

// runsUnknown reports whether call, which is no call of m.funcs, may run code that is not known, or
// wait for another goroutine. A method value is not known: its receiver is not among the arguments.
func runsUnknown(call *ssa.CallCommon) bool {
	if _, ok := call.Value.(*ssa.Builtin); ok {
		return false
	}
	fn := call.StaticCallee()
	if fn == nil || fn.Pkg == nil && fn.Origin() == nil {
		return true // a value, or a wrapper
	}
	obj, ok := fn.Object().(*types.Func)
	return !ok || obj.Pkg() == nil || !quietPackages[obj.Pkg().Path()] || handsCode(obj.Signature())
}

// handsCode reports whether a function of a quiet package may be passed code to run: a function, or a
// value with methods, as errors.Is calls Is. A *rand.Rand has its Source.
func handsCode(sig *types.Signature) bool {
	carries := func(t types.Type) bool {
		for {
			switch u := t.Underlying().(type) {
			case *types.Slice:
				t = u.Elem()
				continue
			case *types.Basic:
				return false
			case *types.Array:
				t = u.Elem()
				continue
			}
			return true
		}
	}
	if r := sig.Recv(); r != nil {
		switch kinds.QualifiedName(derefType(r.Type())) {
		case "strings.Builder", "bytes.Buffer":
		default:
			return true
		}
	}
	for v := range sig.Params().Variables() {
		if carries(v.Type()) {
			return true
		}
	}
	return false
}

func derefType(t types.Type) types.Type {
	if p, ok := types.Unalias(t).(*types.Pointer); ok {
		return p.Elem()
	}
	return t
}

func callOf(ins ssa.Instruction) *ssa.CallCommon {
	if c, ok := ins.(ssa.CallInstruction); ok {
		return c.Common()
	}
	return nil
}

// summarise fills in what each function may lock, unlock and run, whatever the order. It reports
// whether any does.
func (m *mutexChecker) summarise() bool {
	any := false
	for _, fn := range m.order {
		f := m.funcs[fn]
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				if waits(ins) {
					f.unknown = true // other goroutines run meanwhile
				}
				call := callOf(ins)
				if call == nil {
					continue
				}
				if op, recv, _ := mutexCall(call); op != "" {
					any, f.direct = true, true
					if _, c := m.lockOf(recv); op == "Unlock" || op == "RUnlock" {
						f.unlocks[c] = true
					} else {
						f.locks[c] = true
					}
				} else if g := m.callee(call); g != nil {
					g.callers = append(g.callers, fn)
				} else if runsUnknown(call) {
					f.unknown = true
				}
			}
		}
	}
	if !any {
		return false
	}
	m.settle(func(fn *ssa.Function) bool {
		f, changed := m.funcs[fn], false
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				call := callOf(ins)
				if call == nil {
					continue
				}
				if g := m.callee(call); g != nil && g != f {
					changed = f.locks.addAll(g.locks) || changed
					changed = f.unlocks.addAll(g.unlocks) || changed
					if g.unknown && !f.unknown {
						f.unknown, changed = true, true
					}
				}
			}
		}
		// The first visit has to reach the callers even if this function calls nothing.
		return changed
	})
	return true
}

// lockOf is the mutex at addr and its class.
func (m *mutexChecker) lockOf(addr ssa.Value) (lockKey, lockClass) {
	k := m.keyOf(addr)
	c := m.classAt(addr)
	m.class[k] = c
	return k, c
}

func (m *mutexChecker) classAt(addr ssa.Value) lockClass {
	switch x := m.peel(addr).(type) {
	case *ssa.FieldAddr:
		if f := fieldOf(x); f != nil {
			return f
		}
	case *ssa.Global:
		if v, ok := x.Object().(*types.Var); ok {
			return v
		}
	case *ssa.Alloc:
		return x
	}
	return anyLock{}
}

func fieldOf(x *ssa.FieldAddr) *types.Var {
	p, ok := x.X.Type().Underlying().(*types.Pointer)
	if !ok {
		return nil
	}
	s, ok := p.Elem().Underlying().(*types.Struct)
	if !ok {
		return nil
	}
	return s.Field(x.Field).Origin()
}

func (m *mutexChecker) keyOf(v ssa.Value) lockKey {
	v = m.peel(v)
	if x, ok := v.(*ssa.FieldAddr); ok {
		k := m.keyOf(x.X)
		return lockKey{k.root, fmt.Sprintf("%s.%d", k.path, x.Field)}
	}
	return lockKey{root: v}
}

// peel follows v through conversions, captured variables and variables that are only ever set once.
func (m *mutexChecker) peel(v ssa.Value) ssa.Value {
	for {
		switch x := v.(type) {
		case *ssa.ChangeType:
			v = x.X
			continue
		case *ssa.FreeVar:
			if b := m.binding(x); b != nil {
				v = b
				continue
			}
		case *ssa.UnOp:
			if x.Op == token.MUL {
				if set := m.onlyValue(m.peel(x.X)); set != nil {
					v = set
					continue
				}
			}
		}
		return v
	}
}

// binding is what the function literal's captured variable x is where the literal is made.
func (m *mutexChecker) binding(x *ssa.FreeVar) ssa.Value {
	f := x.Parent()
	mc := m.madeBy[f]
	if mc == nil {
		return nil
	}
	if i := slices.Index(f.FreeVars, x); i >= 0 {
		return mc.Bindings[i]
	}
	return nil
}

// onlyValue is the one value that the local variable cell ever holds, or nil. The variable's address
// may go nowhere but into function literals that only read it. It has to be set to a value that does
// not change (a parameter), or where it is declared: a variable declared outside a loop and set in it
// holds the value of an earlier round.
func (m *mutexChecker) onlyValue(cell ssa.Value) ssa.Value {
	alloc, ok := cell.(*ssa.Alloc)
	if !ok {
		return nil
	}
	if v, ok := m.stable[alloc]; ok {
		return v
	}
	m.stable[alloc] = nil
	var set ssa.Value
	seen := map[ssa.Value]bool{}
	var readOnly func(v ssa.Value) bool
	readOnly = func(v ssa.Value) bool {
		if seen[v] {
			return true
		}
		seen[v] = true
		for _, r := range *v.Referrers() {
			switch r := r.(type) {
			case *ssa.DebugRef, *ssa.UnOp:
			case *ssa.Store:
				if r.Addr != v || r.Val == v || set != nil || v != ssa.Value(alloc) {
					return false
				}
				set = r.Val
			case *ssa.MakeClosure:
				f := r.Fn.(*ssa.Function)
				for i, b := range r.Bindings {
					if b == v && !readOnly(f.FreeVars[i]) {
						return false
					}
				}
			default:
				return false
			}
		}
		return true
	}
	if !readOnly(alloc) || !setWhereDeclared(alloc, set) {
		return nil
	}
	m.stable[alloc] = set
	return set
}

// setWhereDeclared reports whether each instance of the variable alloc has the value set of its own
// round of any loop, whenever it is read.
func setWhereDeclared(alloc *ssa.Alloc, set ssa.Value) bool {
	if _, computed := set.(ssa.Instruction); !computed {
		return true
	}
	declared := false
	for _, ins := range alloc.Block().Instrs {
		switch x := ins.(type) {
		case *ssa.Alloc:
			declared = declared || x == alloc
		case *ssa.UnOp:
			if x.X == alloc {
				return false // read before it is set
			}
		case *ssa.MakeClosure:
			if slices.Contains(x.Bindings, ssa.Value(alloc)) {
				return false
			}
		case *ssa.Store:
			if x.Addr == alloc {
				return declared
			}
		}
	}
	return false
}

type deferred uint8

const (
	notDeferred deferred = iota
	mayBeDeferred
	isDeferred
)

type held struct {
	write bool
	read  int // how often, up to maxReads
}

const maxReads = 8

// lockState is what is known at one point of a function. The may field grows where paths meet and the
// others, which hold on every path, shrink.
type lockState struct {
	held map[lockKey]held // locked by this function, and nothing has unlocked it
	may  map[lockKey]held // may be locked by this function
	free map[lockKey]bool // write-unlocked, and nothing has locked it
	// fresh are mutexes, or variables with mutexes in them, that this function made and nothing has
	// locked.
	fresh map[ssa.Value]bool
	// locked are the classes of which this function has locked one and not unlocked one since.
	locked classSet
	// defers says of each of the function's defer statements (mutexChecker.defers) whether it will run.
	defers []deferred
	// stuck means that a Lock on some way here blocks forever, so what follows is not worth a report.
	stuck bool
	// relocked is where each mutex was locked while locked, the latest on every way here.
	relocked map[lockKey]token.Pos
}

func (s *lockState) clone() *lockState {
	return &lockState{
		held: maps.Clone(s.held), may: maps.Clone(s.may), free: maps.Clone(s.free),
		fresh: maps.Clone(s.fresh), locked: maps.Clone(s.locked), defers: slices.Clone(s.defers), stuck: s.stuck,
		relocked: maps.Clone(s.relocked),
	}
}

func (s *lockState) equal(o *lockState) bool {
	return maps.Equal(s.held, o.held) && maps.Equal(s.may, o.may) && maps.Equal(s.free, o.free) &&
		maps.Equal(s.fresh, o.fresh) && maps.Equal(s.locked, o.locked) && slices.Equal(s.defers, o.defers) && s.stuck == o.stuck &&
		maps.Equal(s.relocked, o.relocked)
}

// meet narrows s to what also holds in o.
func (s *lockState) meet(o *lockState) {
	s.stuck = s.stuck || o.stuck
	maps.DeleteFunc(s.relocked, func(k lockKey, p token.Pos) bool { return o.relocked[k] != p })
	for k, h := range s.held {
		g := o.held[k]
		h = held{h.write && g.write, min(h.read, g.read)}
		if h == (held{}) {
			delete(s.held, k)
		} else {
			s.held[k] = h
		}
	}
	for k, g := range o.may {
		h := s.may[k]
		s.may[k] = held{h.write || g.write, max(h.read, g.read)}
	}
	maps.DeleteFunc(s.free, func(k lockKey, _ bool) bool { return !o.free[k] })
	maps.DeleteFunc(s.fresh, func(v ssa.Value, _ bool) bool { return !o.fresh[v] })
	maps.DeleteFunc(s.locked, func(c lockClass, _ bool) bool { return !o.locked[c] })
	for i, d := range o.defers {
		if s.defers[i] != d {
			s.defers[i] = mayBeDeferred
		}
	}
}

type evKind int

const (
	evDoubleLock evKind = iota // class is locked again
	evUnheld                   // an unlock of a mutex that is not locked, for certain
	evFree                     // an unlock that this function has no lock for
	evCall                     // a call, or a deferred call that runs
	evReturn
	evPanic  // an instruction that may panic, with something locked
	evRelock // a Lock of what this function may have locked already
)

type lockEvent struct {
	kind  evKind
	class lockClass
	msg   string
	pos   token.Pos
	call  *ssa.CallCommon
	state *lockState
	// relocked, for evUnheld, is where this function locked the mutex twice, so that this second Unlock
	// is wrong if the second Lock ever returned.
	relocked token.Pos
	held     bool // for evUnheld: the function holds the mutex in the other mode
}

// flow is the state at the start of each block of fn that can be reached.
func (m *mutexChecker) flow(fn *ssa.Function, emit func(lockEvent)) map[*ssa.BasicBlock]*lockState {
	in := map[*ssa.BasicBlock]*lockState{fn.Blocks[0]: {
		held: map[lockKey]held{}, may: map[lockKey]held{}, free: map[lockKey]bool{},
		fresh: map[ssa.Value]bool{}, locked: classSet{}, defers: make([]deferred, len(m.defers[fn])),
		relocked: map[lockKey]token.Pos{},
	}}
	// Each pass can only narrow a state, or widen may, over the locks and defers that fn names, so
	// this ends.
	work := []*ssa.BasicBlock{fn.Blocks[0]}
	for len(work) > 0 {
		b := work[0]
		work = work[1:]
		out := in[b].clone()
		for _, ins := range b.Instrs {
			m.step(out, ins, func(lockEvent) {})
		}
		for i, succ := range b.Succs {
			next := m.edge(out, b, i)
			if old := in[succ]; old != nil {
				next.meet(old)
				if next.equal(old) {
					continue
				}
			}
			in[succ] = next
			if !slices.Contains(work, succ) {
				work = append(work, succ)
			}
		}
	}
	m.replay(fn, in, emit)
	return in
}

// replay emits the events of fn from the settled states.
func (m *mutexChecker) replay(fn *ssa.Function, in map[*ssa.BasicBlock]*lockState, emit func(lockEvent)) {
	for _, b := range fn.Blocks {
		if s := in[b]; s != nil {
			s = s.clone()
			for _, ins := range b.Instrs {
				m.step(s, ins, emit)
			}
		}
	}
}

// edge is the state on b's i-th way out: one side of `if mu.TryLock()` has the lock, the other not.
func (m *mutexChecker) edge(s *lockState, b *ssa.BasicBlock, i int) *lockState {
	s = s.clone()
	iff, ok := b.Instrs[len(b.Instrs)-1].(*ssa.If)
	if !ok {
		return s
	}
	cond, got := m.peel(iff.Cond), i == 0
	for {
		not, ok := cond.(*ssa.UnOp)
		if !ok || not.Op != token.NOT {
			break
		}
		cond, got = m.peel(not.X), !got
	}
	call, ok := cond.(*ssa.Call)
	if !ok {
		return s
	}
	op, recv, _ := mutexCall(call.Common())
	if (op == "TryLock" || op == "TryRLock") && !got {
		k, _ := m.lockOf(recv)
		dropLock(s.may, k, op == "TryLock")
	}
	return s
}

func dropLock(s map[lockKey]held, k lockKey, write bool) {
	h := s[k]
	if write {
		h.write = false
	} else {
		h.read = max(h.read-1, 0)
	}
	if h == (held{}) {
		delete(s, k)
	} else {
		s[k] = h
	}
}

func (m *mutexChecker) step(s *lockState, ins ssa.Instruction, emit func(lockEvent)) {
	// A value that is computed again, in a loop, is another one.
	if v, ok := ins.(ssa.Value); ok {
		same := func(k lockKey) bool { return k.root == v }
		maps.DeleteFunc(s.held, func(k lockKey, _ held) bool { return same(k) })
		maps.DeleteFunc(s.free, func(k lockKey, _ bool) bool { return same(k) })
		delete(s.fresh, v)
	}
	if m.panics && len(s.may) > 0 && m.mayPanic(s, ins) {
		emit(lockEvent{kind: evPanic, state: s})
	}
	if waits(ins) {
		// Meanwhile another goroutine may lock, or unlock for this one.
		clear(s.held)
		clear(s.free)
		clear(s.fresh)
	}
	switch x := ins.(type) {
	case *ssa.Alloc:
		if nonCopyableTypeName(x.Type().Underlying().(*types.Pointer).Elem()) != "" {
			s.fresh[x] = true
		}
	case *ssa.Store:
		if nonCopyableTypeName(x.Val.Type()) != "" {
			// A mutex is overwritten.
			clear(s.held)
			clear(s.free)
			clear(s.fresh)
		}
	case *ssa.Go:
		clear(s.free)
		clear(s.fresh)
	case *ssa.Call:
		m.call(s, x.Common(), x.Pos(), true, emit)
	case *ssa.Defer:
		s.defers[m.deferAt[x]] = isDeferred
	case *ssa.RunDefers:
		for i, d := range slices.Backward(m.defers[x.Parent()]) {
			if s.defers[i] != notDeferred {
				m.call(s, d.Common(), d.Pos(), s.defers[i] == isDeferred, emit)
			}
		}
	case *ssa.Return:
		emit(lockEvent{kind: evReturn, state: s})
	}
}

// waits reports whether ins may wait for another goroutine at a channel.
func waits(ins ssa.Instruction) bool {
	switch x := ins.(type) {
	case *ssa.Select, *ssa.Send:
		return true
	case *ssa.UnOp:
		return x.Op == token.ARROW
	}
	return false
}

// mayPanic reports whether ins may end the function by a panic. Going through a pointer to what holds a
// mutex that is locked here does not: locking it went through the same pointer.
func (m *mutexChecker) mayPanic(s *lockState, ins ssa.Instruction) bool {
	deref := func(p ssa.Value) bool {
		if !m.recovers {
			return false
		}
		switch p.(type) {
		case *ssa.Alloc, *ssa.Global, *ssa.FieldAddr, *ssa.IndexAddr, *ssa.FreeVar:
			return false
		}
		root := m.keyOf(p).root
		for k := range s.may {
			if k.root == root {
				return false
			}
		}
		return true
	}
	switch x := ins.(type) {
	case *ssa.Panic, *ssa.IndexAddr, *ssa.Index, *ssa.Slice, *ssa.SliceToArrayPointer, *ssa.MapUpdate, *ssa.Send,
		*ssa.Select, *ssa.MakeSlice, *ssa.MakeChan:
		return true
	case *ssa.TypeAssert:
		return !x.CommaOk
	case *ssa.BinOp:
		b, basic := x.X.Type().Underlying().(*types.Basic)
		switch x.Op {
		case token.QUO, token.REM, token.SHL, token.SHR:
			_, constant := x.Y.(*ssa.Const)
			return !constant && (!basic || b.Info()&types.IsInteger != 0)
		case token.EQL, token.NEQ:
			return !basic && types.IsInterface(x.X.Type()) // of a type that is not comparable
		}
	case *ssa.Lookup:
		_, isMap := x.X.Type().Underlying().(*types.Map)
		return !isMap || types.IsInterface(x.Index.Type())
	case *ssa.FieldAddr:
		return deref(x.X)
	case *ssa.UnOp:
		return x.Op == token.MUL && deref(x.X)
	case *ssa.Store:
		return deref(x.Addr)
	case *ssa.Call:
		if op, _, _ := mutexCall(x.Common()); op != "" {
			return false
		}
		if b, ok := x.Call.Value.(*ssa.Builtin); ok {
			return b.Name() == "close" || b.Name() == "delete"
		}
		return true
	}
	return false
}

// leftByPanic is what may stay locked if the function panics in state s: what no deferred call that is
// sure to run unlocks.
func (m *mutexChecker) leftByPanic(fn *ssa.Function, s *lockState) classSet {
	left := classSet{}
	for k := range s.may {
		c := m.class[k]
		if m.leftLocked[c] || !m.freed[c] {
			continue
		}
		unlocks := func(d *ssa.Defer) bool {
			if op, recv, _ := mutexCall(d.Common()); op != "" {
				return (op == "Unlock" || op == "RUnlock") && m.keyOf(recv) == k
			}
			g := m.callee(d.Common())
			return g != nil && g.frees[c]
		}
		sure := false
		for i, d := range m.defers[fn] {
			if sure = s.defers[i] == isDeferred && unlocks(d); sure {
				break
			}
		}
		if !sure {
			left[c] = true
		}
	}
	return left
}

// call applies a call. sure is false for a deferred call that may not have been deferred.
func (m *mutexChecker) call(s *lockState, call *ssa.CallCommon, pos token.Pos, sure bool, emit func(lockEvent)) {
	op, recv, _ := mutexCall(call)
	if op == "" {
		m.otherCall(s, call, pos, emit)
		return
	}
	k, c := m.lockOf(recv)
	switch op {
	case "TryLock", "TryRLock", "Lock", "RLock":
		read := op == "RLock" || op == "TryRLock"
		h := s.held[k]
		if sure && (h.write || h.read > 0 && op == "Lock") && (op == "Lock" || op == "RLock") {
			state := "locked"
			if !h.write {
				state = "read-locked"
			}
			emit(lockEvent{kind: evDoubleLock, class: c, pos: pos, state: s, msg: fmt.Sprintf(
				"%s of a mutex that this function has already %s and not unlocked: it blocks forever", op, state)})
			s.stuck, s.relocked[k] = true, pos
		} else if s.may[k].write || s.may[k].read == maxReads {
			// To get past this, someone else has to have unlocked it.
			emit(lockEvent{kind: evRelock, class: c})
		}
		may := s.may[k]
		if read {
			may.read = min(may.read+1, maxReads)
			h.read = min(h.read+1, maxReads)
		} else {
			may.write, h.write = true, true
		}
		s.may[k] = may
		if sure && (op == "Lock" || op == "RLock") {
			s.held[k] = h
		}
		s.locked[c] = true
		m.forgetUnlocked(s, classSet{c: true})
	case "Unlock", "RUnlock":
		write := op == "Unlock"
		wrong := ""
		switch h := s.held[k]; {
		case s.fresh[k.root]:
			wrong = "that this function made and has not locked"
		case write && s.free[k]:
			wrong = "that is already unlocked"
		case !write && h.write:
			wrong = "that is locked for writing: it needs Unlock"
		case write && h.read > 0:
			wrong = "that is locked for reading: it needs RUnlock"
		}
		switch {
		case wrong != "" && sure:
			emit(lockEvent{kind: evUnheld, class: c, pos: pos, state: s, msg: op + " of a mutex " + wrong,
				relocked: s.relocked[k], held: s.held[k] != held{}})
			delete(s.relocked, k)
		case !s.locked[c]:
			emit(lockEvent{kind: evFree, class: c, pos: pos, msg: op, state: s})
		}
		other := s.held[k]
		if write {
			other.write = false
		} else {
			other.read = max(other.read-1, 0)
		}
		m.forgetLocked(s, classSet{c: true})
		if sure {
			dropLock(s.may, k, write)
		}
		if other != (held{}) {
			s.held[k] = other // still locked, in the other mode or for another read
		} else {
			delete(s.locked, c)
		}
		if sure && write {
			s.free[k] = true
		}
	}
}

// forgetLocked drops what is known to be locked and may be one of cs.
func (m *mutexChecker) forgetLocked(s *lockState, cs classSet) {
	maps.DeleteFunc(s.held, func(k lockKey, _ held) bool { return cs.has(m.class[k]) })
}

// forgetUnlocked drops what is known to be unlocked and may be one of cs.
func (m *mutexChecker) forgetUnlocked(s *lockState, cs classSet) {
	if len(cs) > 0 {
		maps.DeleteFunc(s.free, func(k lockKey, _ bool) bool { return cs.has(m.class[k]) })
		clear(s.fresh)
	}
}

func (m *mutexChecker) otherCall(s *lockState, call *ssa.CallCommon, pos token.Pos, emit func(lockEvent)) {
	emit(lockEvent{kind: evCall, call: call, state: s})
	g := m.callee(call)
	if g == nil {
		if runsUnknown(call) {
			clear(s.held)
			clear(s.free)
			clear(s.fresh)
		}
		return
	}
	for c := range g.frees {
		if !s.locked[c] {
			emit(lockEvent{kind: evFree, class: c, pos: pos, state: s})
		}
	}
	m.forgetLocked(s, g.unlocks)
	if g.unknown {
		clear(s.held)
		clear(s.free)
		clear(s.fresh)
	}
	for c := range g.frees {
		delete(s.locked, c)
	}
	for c := range g.locks {
		if !g.frees[c] {
			s.locked[c] = true
		}
	}
	m.forgetUnlocked(s, g.locks)
}

// findHandOffs finds the locks that a goroutine, or a function value that may be called anywhere,
// unlocks for the function that locked them.
func (m *mutexChecker) findHandOffs() {
	taken := func(v ssa.Value) {
		fn, _ := v.(*ssa.Function)
		var bound []ssa.Value
		if mc, ok := v.(*ssa.MakeClosure); ok {
			fn, bound = mc.Fn.(*ssa.Function), mc.Bindings
		}
		if fn == nil {
			return
		}
		if f := m.funcs[fn]; f != nil {
			m.handedOff.addAll(f.frees)
			return
		}
		// A method value of a mutex, or of something of this package.
		for _, b := range bound {
			if isMutexPtr(b.Type()) {
				_, c := m.lockOf(b)
				m.handedOff[c] = true
			}
		}
		if obj, ok := fn.Object().(*types.Func); ok {
			if g := m.funcs[fn.Prog.FuncValue(obj.Origin())]; g != nil {
				m.handedOff.addAll(g.frees)
			}
		}
	}
	for _, fn := range m.order {
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				if _, ok := ins.(*ssa.DebugRef); ok {
					continue
				}
				call := callOf(ins)
				if mi, ok := ins.(*ssa.MakeInterface); ok {
					ms := fn.Prog.MethodSets.MethodSet(mi.X.Type())
					for sel := range ms.Methods() {
						if obj, ok := sel.Obj().(*types.Func); ok {
							if g := m.funcs[fn.Prog.FuncValue(obj.Origin())]; g != nil {
								m.handedOff.addAll(g.frees)
							}
						}
					}
				}
				if _, ok := ins.(*ssa.Go); ok {
					if op, recv, _ := mutexCall(call); op != "" {
						_, c := m.lockOf(recv)
						m.handedOff[c], m.leftLocked[c] = true, true
					} else if g := m.callee(call); g != nil {
						m.handedOff.addAll(g.frees)
					}
				}
				for _, op := range ins.Operands(nil) {
					if *op == nil {
						continue
					}
					if call == nil || op != &call.Value {
						taken(*op)
					}
					if !isMutexPtr((*op).Type()) {
						continue
					}
					switch x := ins.(type) {
					case *ssa.UnOp, *ssa.FieldAddr, *ssa.ChangeType:
						continue
					case *ssa.Store:
						if x.Addr == *op {
							continue
						}
					case *ssa.MakeClosure:
						if m.madeBy[x.Fn.(*ssa.Function)] != nil && m.funcs[x.Fn.(*ssa.Function)] != nil {
							continue // the literal's own uses are seen in it
						}
					}
					_, c := m.lockOf(*op)
					if call != nil {
						if op, recv, _ := mutexCall(call); op != "" && recv != nil {
							continue
						}
					}
					m.leftLocked[c], m.handedOff[c] = true, true
				}
			}
		}
	}
}

// findHeldEntries finds the functions that are called with a mutex locked, and the mutexes that may
// be locked while a function runs that is not among those.
func (m *mutexChecker) findHeldEntries(flows map[*ssa.Function]map[*ssa.BasicBlock]*lockState) {
	var enter func(f *mutexFunc, fn *ssa.Function, cs classSet)
	enter = func(f *mutexFunc, fn *ssa.Function, cs classSet) {
		if !f.enteredHolding.addAll(cs) {
			return
		}
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				if call := callOf(ins); call != nil {
					if g := m.callee(call); g != nil {
						enter(g, originOf(call.StaticCallee()), cs)
					}
				}
			}
		}
	}
	twice, matched := map[token.Pos]lockClass{}, map[token.Pos]bool{}
	defer func() {
		for pos, c := range twice {
			if !matched[pos] {
				m.leftLocked[c] = true // it may be waiting for whoever unlocks it
			}
		}
	}()
	for _, fn := range m.order {
		in := flows[fn]
		if in == nil {
			continue
		}
		mayClasses := func(s *lockState) classSet {
			cs := classSet{}
			for k := range s.may {
				cs[m.class[k]] = true
			}
			return cs
		}
		m.replay(fn, in, func(ev lockEvent) {
			switch ev.kind {
			case evDoubleLock:
				twice[ev.pos] = ev.class
			case evUnheld:
				matched[ev.relocked] = true
			case evRelock:
				m.leftLocked[ev.class] = true
			case evPanic:
				// Whoever recovers may call a function that unlocks it.
				m.leftLocked.addAll(m.leftByPanic(fn, ev.state))
			case evReturn:
				m.leftLocked.addAll(mayClasses(ev.state))
			case evCall:
				cs := mayClasses(ev.state)
				if len(cs) == 0 {
					return
				}
				g := m.callee(ev.call)
				if g == nil && runsUnknown(ev.call) || g != nil && g.unknown {
					m.leftLocked.addAll(cs)
				}
				if g != nil {
					enter(g, originOf(ev.call.StaticCallee()), cs)
				}
			}
		})
		// A deferred call may run at any time, after a panic, and a goroutine at any time too.
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				switch ins.(type) {
				case *ssa.Defer, *ssa.Go:
					if g := m.callee(callOf(ins)); g != nil {
						enter(g, originOf(callOf(ins).StaticCallee()), m.funcs[fn].locks)
					}
				}
			}
		}
	}
}

func originOf(fn *ssa.Function) *ssa.Function {
	if o := fn.Origin(); o != nil {
		return o
	}
	return fn
}

func (m *mutexChecker) report(fn *ssa.Function, ev lockEvent) {
	switch ev.kind {
	case evDoubleLock:
		if m.ownsUnlock(ev.class) && !ev.state.stuck {
			m.st.report(ev.pos, CategoryMutex, ev.msg)
		}
	case evUnheld:
		switch {
		case ev.relocked.IsValid():
			if !m.ownsUnlock(ev.class) {
				m.st.report(ev.relocked, CategoryMutex, "Lock of a mutex that this function has already locked:"+
					" it blocks forever or, if another goroutine unlocks it, a second Unlock of it here fails")
			}
		case ev.state.stuck, ev.held && !m.ownsUnlock(ev.class):
		default:
			m.st.report(ev.pos, CategoryMutex, ev.msg)
		}
	case evFree:
		v, ok := ev.class.(*types.Var)
		if !ok || ev.msg == "" || v.Exported() || v.Embedded() || v.Pkg() != m.st.pass.Pkg || fn.Parent() != nil ||
			m.leftLocked[v] || m.funcs[fn].enteredHolding[v] || m.holds(fn) || len(ev.state.may) > 0 {
			return
		}
		m.st.report(ev.pos, CategoryMutex, fmt.Sprintf(
			"%s of %s, which is not locked here: every Lock of it in this package is unlocked before its function returns", ev.msg, v.Name()))
	}
}

// ownsUnlock reports whether a mutex of class c is only ever unlocked by the function that locked it.
func (m *mutexChecker) ownsUnlock(c lockClass) bool {
	if v, ok := c.(*types.Var); ok && (v.Exported() || v.Embedded() || v.Pkg() != m.st.pass.Pkg) {
		return false // another package may unlock it
	}
	return c != (anyLock{}) && !m.handedOff[c] && !m.freed[c]
}

// holds reports whether fn says that its caller has locked something.
func (m *mutexChecker) holds(fn *ssa.Function) bool {
	obj, ok := fn.Object().(*types.Func)
	return ok && m.st.ix != nil && len(m.st.ix.Holds[obj.Origin()]) > 0
}
