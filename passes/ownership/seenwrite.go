package ownership

import (
	"fmt"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/kinds"
	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// Writes that a handler or goroutine is seen to make to memory it shares, where no other rule looks: by way of a local
// variable, a method value, a function literal or an iterator of the package.
//
//	inc := counter.Inc; inc()
//
// A report rests on what is found here alone, so each step from the shared variable to the write has to be in sight:
// loads, fields, elements, and what functions of this package return and are given. What is not understood is no write:
// the result of a function of another package, memory that was made on the way, a value that may also be another one, an
// unknown function, and all that is done where a lock may be held (mayBeLocked).

const (
	// seenBodyLimit is how many function bodies one search for a write goes into, each once for the same arguments.
	seenBodyLimit = 5000
	// seenStepLimit is how many values one walk back from a written address visits, and seenTotalLimit how many all of
	// those of one search do.
	seenStepLimit  = 2000
	seenTotalLimit = 1 << 20
	// seenFuncDepth is how many function literals that captured another one are told apart.
	seenFuncDepth = 4
	// seenLoads is how many loads are told apart: that many stand for any number from there on.
	seenLoads = 3
	// seenResultDepth is how many calls whose results are asked for lie in one another.
	seenResultDepth = 8
)

// A seenValue is what is known of an argument or a captured variable.
type seenValue struct {
	at     string // the name of the shared memory that it points to, or ""
	behind string // of that which is loaded through it: a local variable may hold a shared pointer
	deep   string // of that which is loaded through what is loaded, or further away
	fn     *seenFunc
	dyn    types.Type // what it holds, for an interface
}

// seenFunc is a function value.
type seenFunc struct {
	fn    *ssa.Function
	free  []seenValue
	depth int // of literals that captured literals
}

func (f *seenFunc) key() string {
	if f == nil {
		return ""
	}
	return fmt.Sprintf("%p", f.fn) + keyOf(f.free)
}

func keyOf(values []seenValue) string {
	var b strings.Builder
	for _, v := range values {
		if v.dyn != nil {
			fmt.Fprintf(&b, "(%s|%s|%s|%s|%s)", v.at, v.behind, v.deep, v.fn.key(), v.dyn)
		} else {
			fmt.Fprintf(&b, "(%s|%s|%s|%s)", v.at, v.behind, v.deep, v.fn.key())
		}
	}
	return b.String()
}

// seenFrame is a function with what it is given.
type seenFrame struct {
	fn           *ssa.Function
	params, free []seenValue
	key          string
	making       map[*ssa.MakeClosure]bool // literals that funcAt is at
	shared       map[ssa.Value]string      // values of fn that lead to shared memory besides
}

func newSeenFrame(fn *ssa.Function, params, free []seenValue) *seenFrame {
	return &seenFrame{fn: fn, params: params, free: free, key: fmt.Sprintf("%p", fn) + keyOf(params) + "/" + keyOf(free)}
}

func pick(values []seenValue, i int) seenValue {
	if i < 0 || i >= len(values) {
		return seenValue{}
	}
	return values[i]
}

// seenSearch is a search for a write.
type seenSearch struct {
	st     *state
	been   map[string]bool       // frames that walk went into
	busy   map[string]bool       // frames whose results are asked for
	frames map[string]*seenFrame // all, by their key
	// reached and values have the answers of reach and value. A question that leads to itself has none there.
	reached map[reachKey]string
	values  map[valueKey]seenValue
	steps   int    // of all calls of reach
	only    string // of seenWrite
	*accessSearch
}

// accessSearch makes a search one for all accesses to some memory that are made each time, under a lock or not, and not for
// the first write that is not under one. What is done on a condition or in a loop does not count, nor what another package
// does: a sort of sorted elements writes none.
//
// The name of the memory then ends in the way that leads there from what root knows, one step after the other: "*;" for a
// load, ".2;" for a field, "[];" for an element or "[x];" for one with a constant index. "?;" at the end stands for any
// further steps, where they are not known.
type accessSearch struct {
	root func(v ssa.Value) (path string, ok bool) // how the memory is named where v, in any function, points to it
	each func(seenAccess)
	// under says that the walk is in a call that is made where a lock may be held, and underRead the same of one that
	// is enough for a read.
	under, underRead bool
}

type seenAccess struct {
	ins    ssa.Instruction
	path   string // of what is accessed: see accessSearch
	write  bool
	locked bool // it may be made under a lock, for a read also one that is only for reading
}

type reachKey struct {
	f     *seenFrame
	v     ssa.Value
	loads int
}

type valueKey struct {
	f     *seenFrame
	v     ssa.Value
	depth int
}

func (st *state) newSearch() *seenSearch {
	return &seenSearch{st: st, been: map[string]bool{}, busy: map[string]bool{}, frames: map[string]*seenFrame{}}
}

// globalWrittenBy returns the name of a package variable that fn is seen to write, itself or by what it calls, in a way
// that SAFE006 does not report, or "". A variable that a directive answers for is left out.
func (st *state) globalWrittenBy(fn *ssa.Function) string {
	return remember(&st.writtenGlobal, fn, func() string { return st.seenWrite(st.startFrame(fn), "") })
}

// writesSeenFree reports whether the function literal fn is seen to write memory that captured variable j leads to.
func (st *state) writesSeenFree(fn *ssa.Function, j int) bool {
	return remember(&st.writtenFree, freeKey{fn, j}, func() bool {
		return st.seenWrite(newSeenFrame(fn, nil, givenShared(len(fn.FreeVars), j)), givenMemory) != ""
	})
}

type freeKey struct {
	fn *ssa.Function
	j  int
}

// writesSeenParam is writesSeenFree for a parameter.
func (st *state) writesSeenParam(fn *ssa.Function, i int) bool {
	return st.seenWrite(newSeenFrame(fn, givenShared(len(fn.Params), i), nil), givenMemory) != ""
}

// writesSeenThrough is writesSeenFree for what values of fn lead to.
func (st *state) writesSeenThrough(fn *ssa.Function, values []ssa.Value) bool {
	f := newSeenFrame(fn, nil, nil)
	f.shared = map[ssa.Value]string{}
	for _, v := range values {
		f.shared[v] = givenMemory
	}
	return st.seenWrite(f, givenMemory) != ""
}

// givenMemory is the name of the memory that a question of a parameter or a captured variable is about, not a package
// variable.
const givenMemory = "the memory"

func givenShared(n, i int) []seenValue {
	values := make([]seenValue, max(n, i+1))
	values[i] = seenValue{at: givenMemory, behind: givenMemory, deep: givenMemory}
	return values
}

// startFrame is fn with what it captured in the one place where it is made, as far as the function around it shows that.
func (st *state) startFrame(fn *ssa.Function) *seenFrame {
	if st.contracts != nil {
		if made := st.contracts.closuresOf[canonicalBodyFn(fn)]; len(made) == 1 {
			s := st.newSearch()
			if f := s.funcAt(newSeenFrame(made[0].Parent(), nil, nil), made[0], 0); f != nil {
				return s.enter(f, nil)
			}
		}
	}
	return newSeenFrame(fn, nil, nil)
}

// seenWrite returns the name of the shared memory that f is seen to write, or "". Only the memory named only counts, if
// that is not "".
func (st *state) seenWrite(f *seenFrame, only string) string {
	s := st.newSearch()
	s.only = only
	name := s.walk(f)
	if name == "" && len(s.been) < seenBodyLimit && s.steps < seenTotalLimit {
		if st.seenClean == nil {
			st.seenClean = map[string]bool{}
		}
		for k := range s.been { // nor does any of these
			st.seenClean[only+k] = true
		}
	}
	return name
}

// walk looks for a write in f and in what it calls.
func (s *seenSearch) walk(f *seenFrame) (found string) {
	if f == nil || len(f.fn.Blocks) == 0 || !s.st.followable(f.fn) || len(s.been) >= seenBodyLimit {
		return ""
	}
	if s.accessSearch != nil {
		key := f.key
		if s.under {
			key += "locked"
		} else if s.underRead {
			key += "read"
		}
		if s.been[key] {
			return ""
		}
		s.been[key] = true
	} else if f.shared == nil {
		if s.been[f.key] || s.st.seenClean[s.only+f.key] {
			return ""
		}
		s.been[f.key] = true
	}
	ssautil.ForEachInstr(f.fn, func(ins ssa.Instruction) {
		if found != "" || s.accessSearch != nil && !isUnconditional(ins) {
			return
		}
		switch x := ins.(type) {
		case *ssa.Store:
			found = s.write(f, x, x.Addr)
		case *ssa.MapUpdate:
			found = s.write(f, x, x.Map)
		case ssa.CallInstruction:
			found = s.call(f, x)
		case *ssa.UnOp:
			if x.Op == token.MUL {
				s.read(f, x, x.X)
			}
		case *ssa.Lookup:
			s.read(f, x, x.X)
		case *ssa.Range:
			s.read(f, x, x.X)
		}
	})
	return found
}

// isUnconditional reports whether ins runs whenever its function does and returns, or if that does not return, before its
// first branch.
func isUnconditional(ins ssa.Instruction) bool {
	b := ins.Block()
	returns := false
	for _, end := range b.Parent().Blocks {
		if _, ok := lastInstr(end).(*ssa.Return); ok && end != b.Parent().Recover {
			if !b.Dominates(end) {
				return false
			}
			returns = true
		}
	}
	at := b.Parent().Blocks[0]
	for n := 0; !returns && at != b; n++ {
		if len(at.Succs) != 1 || n > len(b.Parent().Blocks) {
			return false
		}
		at = at.Succs[0]
	}
	return true
}

// counts reports whether a write to the shared memory of that name is looked for.
func (s *seenSearch) counts(name string) bool { return name != "" && (s.only == "" || name == s.only) }

// write returns the name of the shared memory that ins writes at addr.
func (s *seenSearch) write(f *seenFrame, ins ssa.Instruction, addr ssa.Value) string {
	name := s.reach(f, addr, 0)
	if !s.counts(name) || s.st.acceptedWrite(ins) || s.accessSearch == nil && s.st.mayBeLocked(ins) {
		return ""
	}
	if _, guarded := s.st.slotOf(addr); guarded { // SAFE009 checks every access to it
		return ""
	}
	if s.accessSearch != nil {
		s.each(seenAccess{ins, name, true, s.under || s.st.mayBeLocked(ins)})
		return ""
	}
	return name
}

// read tells an accessSearch that asks for it of a read.
func (s *seenSearch) read(f *seenFrame, ins ssa.Instruction, addr ssa.Value) {
	if s.accessSearch == nil {
		return
	}
	if name := s.reach(f, addr, 0); s.counts(name) {
		s.each(seenAccess{ins, name, false, s.underRead || s.st.mayBeReadLocked(ins)})
	}
}

func (s *seenSearch) call(f *seenFrame, ins ssa.CallInstruction) string {
	cc := ins.Common()
	if b, ok := cc.Value.(*ssa.Builtin); ok {
		switch b.Name() {
		case "copy", "delete", "clear":
			return s.write(f, ins, cc.Args[0])
		}
		return ""
	}
	callee := s.callee(f, cc)
	if callee == nil {
		return ""
	}
	if s.accessSearch == nil {
		if s.st.mayBeLocked(ins) {
			return ""
		}
	} else {
		defer func(was, wasRead bool) { s.under, s.underRead = was, wasRead }(s.under, s.underRead)
		s.under = s.under || s.st.mayBeLocked(ins)
		s.underRead = s.underRead || s.under || s.st.mayBeReadLocked(ins)
	}
	to := s.enter(callee, s.args(f, cc))
	if len(to.fn.Blocks) > 0 && s.st.followable(to.fn) {
		return s.walk(to)
	}
	if s.accessSearch != nil {
		return "" // it is not known whether it writes each time
	}
	return s.foreign(f, ins, to)
}

// foreign is call for a function of another package. It writes what its summary says, and one of the standard library
// runs the literals that it is given.
func (s *seenSearch) foreign(f *seenFrame, ins ssa.CallInstruction, to *seenFrame) string {
	fn := to.fn
	if used := "used by " + calleeName(fn); s.counts(used) && s.st.writesOwnGlobal(fn) {
		return used
	}
	obj := ssaFuncObj(fn)
	if obj == nil || obj.Pkg() == nil {
		return ""
	}
	args := ins.Common().Args
	if ins.Common().IsInvoke() || len(args) != len(to.params) {
		args = nil // a method value, whose receiver is not among them
	}
	sum := s.st.summary(fn)
	for i, v := range to.params {
		if !s.counts(v.at) || !sum.writes(i) || runsArg(fn, i) || s.st.acceptedWrite(ins) {
			continue
		}
		t := paramType(obj, i)
		if t != nil && slices.ContainsFunc(resultTypes(fn), func(r types.Type) bool { return types.Identical(r, t) }) {
			continue // slices.Clone, and what else appends to a copy: that is a write in the summary
		}
		if args != nil {
			if t = args[i].Type(); isInterface(t) {
				if types.Identical(t.Underlying(), emptyInterface) && !fillsAny(obj.Name()) {
					continue
				}
				t = v.dyn
			}
			if _, guarded := s.st.slotOf(args[i]); guarded {
				continue
			}
		}
		if t != nil && !s.st.cls.Shareable(t) && isPlainData(t, map[types.Type]bool{}) && !synchronises(t, map[types.Type]bool{}) {
			return v.at
		}
	}
	if path := obj.Pkg().Path(); isStdPath(path) && path != "sync" || obj.FullName() == "(*sync.Map).Range" {
		for _, v := range to.params {
			if v.fn != nil {
				if found := s.walk(s.enter(v.fn, nil)); found != "" {
					return found
				}
			}
		}
	}
	return ""
}

// isPlainData reports whether a value of type t leads to nothing but data of which a summary can tell who writes it:
// no *http.Client, and no interface, function or channel in a field. What has a mutex or a Once in it is for the caller
// to leave out (synchronises), as a *strings.Replacer.
func isPlainData(t types.Type, seen map[types.Type]bool) bool {
	t = types.Unalias(t)
	if seen[t] {
		return true
	}
	seen[t] = true
	if n, ok := t.(*types.Named); ok && n.Obj().Pkg() != nil && isStdPath(n.Obj().Pkg().Path()) {
		root, _, _ := strings.Cut(n.Obj().Pkg().Path(), "/")
		_, isMap := t.Underlying().(*types.Map)
		return isMap || isNamedIn(n, "time", "Time") || slices.Contains(plainPackages, root) || n.Obj().Pkg().Path() == "net/url"
	}
	switch u := t.Underlying().(type) {
	case *types.Basic:
		return true
	case *types.Pointer:
		return isPlainData(u.Elem(), seen)
	case *types.Slice:
		return isPlainData(u.Elem(), seen)
	case *types.Array:
		return isPlainData(u.Elem(), seen)
	case *types.Map:
		return isPlainData(u.Key(), seen) && isPlainData(u.Elem(), seen)
	case *types.Struct:
		for f := range u.Fields() {
			if !isPlainData(f.Type(), seen) {
				return false
			}
		}
		return true
	}
	return false
}

// plainPackages are the packages of the standard library, with those below them, whose types leave locking to who uses
// them.
var plainPackages = []string{"bufio", "bytes", "container", "encoding", "hash", "math", "strings"}

var emptyInterface = types.NewInterfaceType(nil, nil)

// fillsAny reports whether a function of this name is for writing what it is given as an any. Of others the summary may
// only say so because it does not see what reflection or a method does with it: (*json.Encoder).Encode.
func fillsAny(name string) bool {
	return strings.HasPrefix(name, "Unmarshal") || strings.HasPrefix(name, "Decode") || strings.Contains(strings.ToLower(name), "scan")
}

// paramType returns the type of parameter i of fn, where a receiver is the first one.
func paramType(fn *types.Func, i int) types.Type {
	sig := fn.Signature()
	if sig.Recv() != nil {
		if i == 0 {
			return sig.Recv().Type()
		}
		i--
	}
	if i >= sig.Params().Len() {
		return nil
	}
	return sig.Params().At(i).Type()
}

// callee returns the function that cc calls, or nil if it is not known.
func (s *seenSearch) callee(f *seenFrame, cc *ssa.CallCommon) *seenFunc {
	if !cc.IsInvoke() {
		if fn, ok := cc.Value.(*ssa.Function); ok {
			return &seenFunc{fn: fn}
		}
		return s.funcAt(f, cc.Value, 0)
	}
	t := s.held(f, cc.Value)
	if t == nil {
		return nil
	}
	if m := s.st.methodOf(t, cc.Method.Pkg(), cc.Method.Name()); m != nil {
		return &seenFunc{fn: m}
	}
	return nil
}

// args returns what is known of the arguments of cc, the receiver of an interface method first.
func (s *seenSearch) args(f *seenFrame, cc *ssa.CallCommon) (out []seenValue) {
	if cc.IsInvoke() {
		out = append(out, s.value(f, cc.Value, 0))
	}
	for _, a := range cc.Args {
		out = append(out, s.value(f, a, 0))
	}
	return out
}

// value returns what is known of v. depth is that of the literal which captures it, if one does.
func (s *seenSearch) value(f *seenFrame, v ssa.Value, depth int) seenValue {
	return remember(&s.values, valueKey{f, v, depth}, func() seenValue { return s.findValue(f, v, depth) })
}

func (s *seenSearch) findValue(f *seenFrame, v ssa.Value, depth int) seenValue {
	out := s.pointsAt(f, v, 0)
	t := v.Type()
	if p := pointee(t); p != nil {
		t = p // a variable that was captured
	}
	switch {
	case isFunc(t):
		out.fn = s.funcAt(f, v, depth)
	case isInterface(t):
		out.dyn = s.held(f, v)
	}
	return out
}

// pointsAt returns what the pointers lead to that are loaded so many times through v.
func (s *seenSearch) pointsAt(f *seenFrame, v ssa.Value, loads int) seenValue {
	return seenValue{at: s.reach(f, v, loads), behind: s.reach(f, v, loads+1), deep: s.reach(f, v, loads+2)}
}

// enter returns the frame of a call of f with args. For the wrapper of a method that is the one of the method.
func (s *seenSearch) enter(f *seenFunc, args []seenValue) *seenFrame {
	if m := methodBehind(f.fn); m != nil {
		return s.one(newSeenFrame(m, slices.Concat(f.free, args), nil))
	}
	return s.one(newSeenFrame(canonicalBodyFn(f.fn), args, f.free))
}

// one returns the first frame that is the same as f.
func (s *seenSearch) one(f *seenFrame) *seenFrame {
	if first := s.frames[f.key]; first != nil {
		return first
	}
	s.frames[f.key] = f
	return f
}

// onlyValue returns the one value that the local variable cell ever holds, if all that is done with it besides is to load
// it, or parts of it, here or in a literal. Else it returns nil.
func onlyValue(cell *ssa.Alloc) ssa.Value {
	var read func(v ssa.Value, whole bool) bool
	read = func(v ssa.Value, whole bool) bool {
		for _, r := range *v.Referrers() {
			switch x := r.(type) {
			case *ssa.DebugRef, *ssa.UnOp:
			case *ssa.Store:
				if x.Addr != v || !whole {
					return false
				}
			case *ssa.FieldAddr:
				if !read(x, false) {
					return false
				}
			case *ssa.MakeClosure:
				for j, b := range x.Bindings {
					if b == v && (!whole || !read(x.Fn.(*ssa.Function).FreeVars[j], true)) {
						return false
					}
				}
			default:
				return false
			}
		}
		return true
	}
	if val := soleStored(cell); val != nil && read(cell, true) {
		return val
	}
	return nil
}

// reach returns the name of the shared memory that v points to, or with loads that which is loaded through it so many
// times. It is "" unless v is seen to lead to such memory whatever way it got its value.
func (s *seenSearch) reach(f *seenFrame, v ssa.Value, loads int) string {
	return remember(&s.reached, reachKey{f, v, loads}, func() string { return s.findReach(f, v, loads) })
}

func (s *seenSearch) findReach(f *seenFrame, v ssa.Value, loads int) (name string) {
	type step struct {
		v     ssa.Value
		loads int
	}
	seen := map[step]bool{}
	todo := []step{{v, loads}}
	// ways has, for an accessSearch, how what is asked about is reached from what each of todo points to.
	ways := []string{strings.Repeat(wayLoad, loads)}
	for len(todo) > 0 {
		at, way := todo[len(todo)-1], ways[len(todo)-1]
		todo, ways = todo[:len(todo)-1], ways[:len(todo)-1]
		if at.loads = min(at.loads, seenLoads); seen[at] {
			continue
		}
		s.steps++
		if seen[at] = true; len(seen) > seenStepLimit || s.steps > seenTotalLimit {
			return ""
		}
		next := func(v ssa.Value, more int) {
			todo = append(todo, step{v, at.loads + more})
			ways = append(ways, s.wayFrom(v, at.v, way))
		}
		leaf := ""
		if s.accessSearch != nil {
			if path, ok := s.root(at.v); ok {
				name = samePart(name, givenMemory+path+way)
				continue
			}
			if copiesStruct(at.v) {
				return ""
			}
		}
		if f.shared != nil {
			if leaf = f.shared[at.v]; leaf != "" {
				name = leaf
				continue
			}
		}
		if at.loads == 0 && kinds.QualifiedName(at.v.Type()) == "context.Context" {
			return ""
		}
		given := func(v seenValue) string {
			if s.accessSearch != nil {
				return v.after(way, at.loads)
			}
			switch at.loads {
			case 0:
				return v.at
			case 1:
				return v.behind
			}
			return v.deep
		}
		switch x := at.v.(type) {
		case *ssa.Const:
			if x.IsNil() {
				continue // nothing is written through it
			}
		case *ssa.Global:
			if global, ok := s.st.unseenGlobal(x); ok {
				leaf = global
			}
		case *ssa.Parameter:
			leaf = given(pick(f.params, slices.Index(f.fn.Params, x)))
		case *ssa.FreeVar:
			leaf = given(pick(f.free, slices.Index(f.fn.FreeVars, x)))
		case *ssa.Alloc:
			if at.loads > 0 {
				if val := onlyValue(x); val != nil {
					next(val, -1)
					continue
				}
			}
		case *ssa.FieldAddr:
			next(x.X, 0)
			continue
		case *ssa.IndexAddr:
			next(x.X, 0)
			continue
		case *ssa.Slice:
			next(x.X, 0)
			continue
		case *ssa.SliceToArrayPointer:
			next(x.X, 0)
			continue
		case *ssa.ChangeType:
			next(x.X, 0)
			continue
		case *ssa.ChangeInterface:
			next(x.X, 0)
			continue
		case *ssa.MakeInterface:
			next(x.X, 0)
			continue
		case *ssa.TypeAssert:
			next(x.X, 0)
			continue
		case *ssa.Field: // a value that leads to shared memory does so by each pointer in it
			next(x.X, 0)
			continue
		case *ssa.Index:
			next(x.X, 0)
			continue
		case *ssa.Lookup:
			next(x.X, 1)
			continue
		case *ssa.UnOp:
			if x.Op == token.MUL {
				next(x.X, 1)
				continue
			}
		case *ssa.Phi:
			for _, e := range x.Edges {
				next(e, 0)
			}
			continue
		case *ssa.Extract:
			switch t := x.Tuple.(type) {
			case *ssa.Lookup:
				next(t.X, 1)
				continue
			case *ssa.TypeAssert:
				next(t.X, 0)
				continue
			case *ssa.Next:
				if r, ok := t.Iter.(*ssa.Range); ok {
					next(r.X, 1)
					continue
				}
			case *ssa.Call:
				leaf = s.result(f, t, x.Index, at.loads, way)
			}
		case *ssa.Call:
			if b, ok := x.Call.Value.(*ssa.Builtin); ok && b.Name() == "ssa:wrapnilchk" {
				next(x.Call.Args[0], 0)
				continue
			}
			leaf = s.result(f, x, 0, at.loads, way)
		}
		if leaf == "" {
			return ""
		}
		if s.accessSearch != nil {
			leaf = samePart(name, leaf)
		}
		name = leaf
	}
	return name
}

// The steps of a path: see accessSearch.
const (
	wayLoad    = "*;"
	wayUnknown = "?;"
)

// wayFrom returns how what is reached from v by way is reached from x, which v is made of.
func (s *seenSearch) wayFrom(x, v ssa.Value, way string) string {
	if s.accessSearch == nil {
		return ""
	}
	elem := func(index ssa.Value) string {
		if c, ok := index.(*ssa.Const); ok && c.Value != nil {
			return fmt.Sprintf("[%x];", c.Value.ExactString())
		}
		return "[];"
	}
	// A value is loaded from where it lies, but a struct or an array is that place itself.
	load := func(t types.Type) string {
		if composite(t) {
			return ""
		}
		return wayLoad
	}
	switch v := v.(type) {
	case *ssa.Alloc: // x is what is loaded from it
		if rest, ok := strings.CutPrefix(way, wayLoad); ok {
			return rest
		}
		return wayUnknown
	case *ssa.FieldAddr:
		return fmt.Sprintf(".%d;", v.Field) + way
	case *ssa.IndexAddr:
		return elem(v.Index) + way
	case *ssa.Field:
		return fmt.Sprintf(".%d;", v.Field) + load(v.Type()) + way
	case *ssa.Index:
		return elem(v.Index) + load(v.Type()) + way
	case *ssa.Lookup:
		return elem(v.Index) + load(pointedElem(x.Type())) + way
	case *ssa.UnOp:
		return load(v.Type()) + way
	case *ssa.Extract:
		if t, ok := v.Tuple.(*ssa.TypeAssert); ok && t.X == x {
			return way
		}
		return "[];" + load(pointedElem(x.Type())) + way
	case *ssa.Slice:
		if low, ok := v.Low.(*ssa.Const); v.Low != nil && !(ok && low.Int64() == 0) {
			if _, rest, ok := strings.Cut(way, ";"); ok && way[0] == '[' { // of another index
				return "[];" + rest
			}
		}
	}
	return way
}

// pointedElem returns the type of the elements of a map or slice of type t.
func pointedElem(t types.Type) types.Type {
	if e, ok := t.Underlying().(interface{ Elem() types.Type }); ok {
		return e.Elem()
	}
	return t
}

// copiesStruct reports whether the memory in v is found through a copy of a struct: in a variable, a result or an interface
// that holds one.
func copiesStruct(v ssa.Value) bool {
	switch x := v.(type) {
	case *ssa.Alloc:
		return composite(pointee(x.Type()))
	case *ssa.Call, *ssa.Extract, *ssa.Parameter, *ssa.TypeAssert:
		return composite(x.Type())
	case *ssa.MakeInterface:
		return composite(x.X.Type())
	}
	return false
}

// after returns the name of what is reached by way, which has so many loads in it, from where the pointer v leads to.
func (v seenValue) after(way string, loads int) string {
	known := []string{v.at, v.behind, v.deep}
	last := known[min(loads, len(known)-1)]
	if last == "" {
		return ""
	}
	for _, from := range known {
		if from != "" {
			return joined(from, way)
		}
		rest, ok := strings.CutPrefix(way, wayLoad)
		if !ok {
			break
		}
		way = rest
	}
	return joined(last, wayUnknown)
}

// joined returns the path from with the steps of way after it.
func joined(from, way string) string {
	if strings.HasSuffix(from, wayUnknown) {
		return from
	}
	return from + way
}

// samePart returns the name for memory that may have either name: what they begin with, if they are not the same.
func samePart(a, b string) string {
	if a == "" || a == b {
		return b
	}
	n := 0
	for i := 0; i < len(a) && i < len(b) && a[i] == b[i]; i++ {
		if a[i] == ';' {
			n = i + 1
		}
	}
	if n == 0 {
		return givenMemory + wayUnknown
	}
	return joined(a[:n], wayUnknown)
}

// result is reach for result i of a call of a function of this package.
func (s *seenSearch) result(f *seenFrame, call *ssa.Call, i, loads int, way string) (name string) {
	s.returns(f, call, func(in *seenFrame, r *ssa.Return) bool {
		if i >= len(r.Results) {
			name = ""
			return false
		}
		if c, ok := r.Results[i].(*ssa.Const); ok && c.IsNil() {
			return true
		}
		if s.accessSearch == nil {
			name = s.reach(in, r.Results[i], loads)
			return name != ""
		}
		one := s.pointsAt(in, r.Results[i], 0).after(way, loads)
		if one != "" {
			one = samePart(name, one)
		}
		name = one
		return name != ""
	})
	return name
}

// returns calls visit for the return statements of the function of this package that call calls, until it returns false.
func (s *seenSearch) returns(f *seenFrame, call *ssa.Call, visit func(*seenFrame, *ssa.Return) bool) {
	if _, ok := call.Call.Value.(*ssa.Builtin); ok || f.fn != call.Parent() {
		return
	}
	callee := s.callee(f, &call.Call)
	if callee == nil {
		return
	}
	in := s.enter(callee, s.args(f, &call.Call))
	if len(in.fn.Blocks) == 0 || !s.st.followable(in.fn) || s.busy[in.key] || len(s.busy) >= seenResultDepth {
		return
	}
	s.busy[in.key] = true
	defer delete(s.busy, in.key)
	for _, b := range in.fn.Blocks {
		if r, ok := lastInstr(b).(*ssa.Return); ok && !visit(in, r) {
			return
		}
	}
}

// funcAt returns the function that v is, or that is in the variable v points to, or nil if it is not known.
func (s *seenSearch) funcAt(f *seenFrame, v ssa.Value, depth int) (out *seenFunc) {
	for n := 0; n < seenStepLimit; n++ { // a variable may be set from itself
		switch x := v.(type) {
		case *ssa.Function:
			return &seenFunc{fn: x}
		case *ssa.ChangeType:
			v = x.X
			continue
		case *ssa.UnOp:
			if x.Op == token.MUL {
				v = x.X
				continue
			}
		case *ssa.Alloc:
			if val := onlyValue(x); val != nil {
				v = val
				continue
			}
		case *ssa.Parameter:
			return pick(f.params, slices.Index(f.fn.Params, x)).fn
		case *ssa.FreeVar:
			return pick(f.free, slices.Index(f.fn.FreeVars, x)).fn
		case *ssa.MakeClosure:
			if f.making[x] || depth >= seenFuncDepth {
				return nil
			}
			if f.making == nil {
				f.making = map[*ssa.MakeClosure]bool{}
			}
			f.making[x] = true
			defer delete(f.making, x)
			out = &seenFunc{fn: x.Fn.(*ssa.Function), depth: depth}
			for _, b := range x.Bindings {
				val := s.value(f, b, depth+1)
				if val.fn != nil && val.fn.depth+1 >= seenFuncDepth {
					val.fn = nil
				} else if val.fn != nil {
					out.depth = max(out.depth, val.fn.depth+1)
				}
				out.free = append(out.free, val)
			}
			return out
		case *ssa.Call:
			// A function that returns one literal.
			returns := 0
			s.returns(f, x, func(in *seenFrame, r *ssa.Return) bool {
				if returns++; len(r.Results) == 1 {
					out = s.funcAt(in, r.Results[0], depth)
				}
				return returns < 2
			})
			if returns == 1 {
				return out
			}
		}
		return nil
	}
	return nil
}

// held returns the type of what the interface value v holds, or what the variable that v points to does, or nil if it is
// not known.
func (s *seenSearch) held(f *seenFrame, v ssa.Value) types.Type {
	for n := 0; n < seenStepLimit; n++ {
		switch x := v.(type) {
		case *ssa.MakeInterface:
			return x.X.Type()
		case *ssa.ChangeInterface:
			v = x.X
			continue
		case *ssa.UnOp:
			if x.Op == token.MUL {
				v = x.X
				continue
			}
		case *ssa.Alloc:
			if val := onlyValue(x); val != nil {
				v = val
				continue
			}
		case *ssa.Parameter:
			return pick(f.params, slices.Index(f.fn.Params, x)).dyn
		case *ssa.FreeVar:
			return pick(f.free, slices.Index(f.fn.FreeVars, x)).dyn
		}
		return nil
	}
	return nil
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

// mayBeLocked reports whether something that keeps other goroutines out may be held where ins runs: a mutex, or whatever
// a method called Lock or Acquire, a channel or an atomic exchange stands for, on some way to ins through its function.
func (st *state) mayBeLocked(ins ssa.Instruction) bool { return st.mayBeHeld(ins, false) }

// mayBeReadLocked is mayBeLocked for a read, for which a lock for reading is enough.
func (st *state) mayBeReadLocked(ins ssa.Instruction) bool { return st.mayBeHeld(ins, true) }

func (st *state) mayBeHeld(ins ssa.Instruction, read bool) bool {
	if _, ok := ins.(*ssa.Go); ok {
		return false
	}
	if st.underLock(ins, read) {
		return true
	}
	b := ins.Block()
	known := &st.lockedBefore
	if read {
		known = &st.readBefore
	}
	held := remember(known, b.Parent(), func() map[*ssa.BasicBlock]bool { return st.lockedAtBlocks(b.Parent(), read) })[b]
	for _, i := range b.Instrs[:slices.Index(b.Instrs, ins)] {
		held = st.stepFor(i, read).after(held)
	}
	return held
}

// stepFor is holdStep, and with read set also for locks that are only for reading.
func (st *state) stepFor(ins ssa.Instruction, read bool) lockStep {
	if c, ok := ins.(*ssa.Call); ok && read {
		name := ""
		if c.Call.IsInvoke() {
			name = c.Call.Method.Name()
		} else if callee := canonicalBodyFn(c.Call.StaticCallee()); callee != nil {
			name = callee.Name()
		}
		switch name {
		case "RLock", "TryRLock":
			return stepLock
		case "RUnlock":
			return stepUnlock
		}
	}
	return st.holdStep(ins)
}

// lockedAtBlocks returns the blocks of fn at whose start a lock may be held.
func (st *state) lockedAtBlocks(fn *ssa.Function, read bool) map[*ssa.BasicBlock]bool {
	locked := map[*ssa.BasicBlock]bool{}
	seen := map[*ssa.BasicBlock]bool{fn.Blocks[0]: true}
	todo := []*ssa.BasicBlock{fn.Blocks[0]}
	for len(todo) > 0 {
		b := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		held := locked[b]
		for _, i := range b.Instrs {
			held = st.stepFor(i, read).after(held)
		}
		for _, next := range b.Succs {
			if !seen[next] || held && !locked[next] {
				seen[next] = true
				locked[next] = locked[next] || held
				todo = append(todo, next)
			}
		}
	}
	return locked
}

type lockStep int

const (
	stepNone lockStep = iota
	stepLock
	stepUnlock
)

func (s lockStep) after(held bool) bool {
	return s == stepLock || held && s != stepUnlock
}

// holdStep returns what ins does to the locks that are held after it.
func (st *state) holdStep(ins ssa.Instruction) lockStep {
	switch x := ins.(type) {
	case *ssa.Send, *ssa.Select:
		return stepLock
	case *ssa.UnOp:
		if x.Op == token.ARROW {
			return stepLock
		}
	case *ssa.Call:
		return st.holdStepOf(x.Common(), x)
	}
	return stepNone
}

// holdStepOf is holdStep for the call cc, whose result is result, or nil if that is dropped.
func (st *state) holdStepOf(cc *ssa.CallCommon, result *ssa.Call) lockStep {
	name := ""
	if cc.IsInvoke() {
		name = cc.Method.Name()
	} else if callee := canonicalBodyFn(cc.StaticCallee()); callee != nil {
		if callee.Pkg == st.ssa.Pkg && len(callee.Blocks) > 0 {
			if step := st.locksFor(callee); step != stepNone {
				return step
			}
		}
		name = callee.Name()
		if obj := ssaFuncObj(callee); obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == atomicPkg {
			// if n.Add(1) == 1 { ... }
			if !strings.HasPrefix(name, "Load") && !strings.HasPrefix(name, "Store") && result != nil && len(*result.Referrers()) > 0 {
				return stepLock
			}
			return stepNone
		}
	} else if by, ok := memoryIn(cc.Value).(*ssa.Call); ok && st.holdStep(by) == stepLock {
		return stepUnlock // un := lock(); un()
	}
	switch strings.TrimSuffix(name, "Context") {
	case "Lock", "TryLock", "Acquire", "TryAcquire":
		return stepLock
	case "Unlock", "Release":
		return stepUnlock
	}
	return stepNone
}

// locksFor is holdStep for a call of fn, a function of this package: a lock that it takes and does not release, or for
// whose release it returns something, is held by its caller.
func (st *state) locksFor(fn *ssa.Function) lockStep {
	return remember(&st.lockSteps, fn, func() lockStep {
		locks, unlocks, sends, receives := false, false, false, false
		var visit func(fn *ssa.Function)
		visit = func(fn *ssa.Function) {
			ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
				switch x := ins.(type) {
				case *ssa.Send:
					sends = true
					return
				case *ssa.Select:
					sending := slices.ContainsFunc(x.States, func(s *ssa.SelectState) bool { return s.Dir == types.SendOnly })
					sends, receives = sends || sending, receives || !sending
					return
				case *ssa.UnOp:
					receives = receives || x.Op == token.ARROW
					return
				}
				c, ok := ins.(ssa.CallInstruction)
				if !ok {
					return
				}
				switch st.holdStepOf(c.Common(), c.Value()) {
				case stepLock:
					locks = true
				case stepUnlock:
					unlocks = true
				}
			})
			for _, lit := range fn.AnonFuncs {
				visit(lit)
			}
		}
		visit(fn)
		locks = locks || sends != receives
		switch {
		case locks && (!unlocks || slices.ContainsFunc(resultTypes(fn), handsLock)):
			return stepLock
		case unlocks && !locks:
			return stepUnlock
		}
		return stepNone
	})
}

func resultTypes(fn *ssa.Function) (out []types.Type) {
	for r := range fn.Signature.Results().Variables() {
		out = append(out, r.Type())
	}
	return out
}

// handsLock reports whether a value of type t can be a way to release a lock.
func handsLock(t types.Type) bool {
	return isFunc(t) || types.IsInterface(t) && types.NewMethodSet(t).Lookup(nil, "Unlock") != nil
}

// underLock reports whether a mutex that more than this call of the function may have is locked for writing where ins
// runs, or with read set at all. What a deferred call or a goroutine does it does later.
func (st *state) underLock(ins ssa.Instruction, read bool) bool {
	if st.guardSums == nil {
		if st.noLockOps = st.noLockOps || !st.hasLockOps(st.globalFns); st.noLockOps {
			return false
		}
	}
	switch ins.(type) {
	case *ssa.Defer, *ssa.Go:
		return false
	}
	for p, mode := range st.locksOf(st.ensureGuardSummaries(st.globalFns), ins.Parent())[ins] {
		if _, own := p.root.(*ssa.Alloc); !own && (read || mode >= lockWrite) {
			return true
		}
	}
	return false
}

// writesNothing reports whether every function that the parameter p may be is known, and none can write what it captured
// or uses a package variable that could be written.
func (st *state) writesNothing(p *ssa.Parameter) bool {
	targets, all := st.passedFunctions(p, map[*ssa.Parameter]bool{})
	return all && !slices.ContainsFunc(targets, func(t calledFunc) bool {
		if t.mc != nil {
			for j := range t.mc.Bindings {
				if st.freeEffect(t.fn, j, useShared)&effectWrite != 0 {
					return true
				}
			}
		}
		return st.usesGlobal(t.fn, map[*ssa.Function]bool{})
	})
}

// usesGlobal reports whether fn, or a function of this package that it names, uses a package variable that can be written.
func (st *state) usesGlobal(fn *ssa.Function, seen map[*ssa.Function]bool) (uses bool) {
	if fn = canonicalBodyFn(fn); seen[fn] || !st.followable(fn) {
		return false
	}
	seen[fn] = true
	var opBuf [8]*ssa.Value
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		for _, op := range ins.Operands(opBuf[:0]) {
			switch x := (*op).(type) {
			case *ssa.Global:
				_, open := st.unseenGlobal(x)
				uses = uses || open
			case *ssa.Function:
				uses = uses || st.writesOwnGlobal(x) || st.usesGlobal(x, seen)
			}
		}
	})
	return uses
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

// writesOwnGlobal reports whether fn, a function of another package, is seen to write a package variable there with no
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

// unseenGlobal returns the name of the package variable g if it can be written with no report at the write.
func (st *state) unseenGlobal(g *ssa.Global) (name string, ok bool) {
	t := g.Type().(*types.Pointer).Elem()
	switch t.Underlying().(type) {
	case *types.Signature, *types.Interface:
		return "", false // what a function or a method of it writes is not the variable
	}
	if st.cls.Shareable(t) && !st.isPlainMemory(t) || locksItself(t) || st.isFrozenGlobal(g) {
		return "", false
	}
	if g.Pkg != st.ssa.Pkg {
		f, o := st.globalVarFact(g), ssautil.GlobalOrigin{Global: g}
		return foreignWrite{origin: o}.name(), !f.Guarded && !f.Unsafe && !isStdPath(g.Pkg.Pkg.Path()) && !st.foreignReported().origins[o]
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

// remember returns the answer of find to the question k, from m if it was asked before. A question that leads to itself
// has no answer there.
func remember[K comparable, V any](m *map[K]V, k K, find func() V) V {
	v, known := (*m)[k]
	if !known {
		if *m == nil {
			*m = map[K]V{}
		}
		(*m)[k] = v
		v = find()
		(*m)[k] = v
	}
	return v
}
