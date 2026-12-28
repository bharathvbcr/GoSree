package ownership

import (
	"encoding/binary"
	"errors"
	"fmt"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// Functions of another package that hand an argument to a function they are given, Apply(start, p), or to a method
// of an interface they are given, Put(starter, p).
//
// If start moves p, so does the call (forwarded.go). But a function that starts a goroutine with p does not always move
// it: if p has a mutex or a channel in it, or the goroutine one that a caller could wait on, or if it only reads. This
// file adds what is certain then. If start uses p on a goroutine, and the caller uses the same memory of p after the
// call, the two race (SAFE003). A use is a load or a store, and one of the two is a store. Handing p on, or using a part
// of it that the goroutine leaves alone, is none. If p is a closure that start calls on a goroutine, what it does with
// the variables that it captures counts instead. Where the move has been reported nothing is said a second time.
//
// Two conditions that exclude each other, or a wait that is not seen, would make such a report wrong. So only
// what is executed for certain counts, and only if nothing on the way may wait (straight): in Apply, in start, on
// the goroutine up to its use. In Apply and start a branch is followed whose other side panics or returns an error. In
// the caller nothing that may wait is passed on the way from the call to its use either, and one branch at most of which
// it is not known that it is taken (usesAfter).

// handover is a CallForwardRule that is Sure: the function, if it returns no error, has handed argument arg, or the
// address of what is at path from it (pathFrom), to argument slot of the function that is its argument target, or of the
// method of that argument, whose receiver is its argument 0 (a CallForwardRule does not count it), and that one has
// returned no error either.
type handover struct {
	target, slot, arg int
	method, path      string
	// abroad: the call is in another package.
	abroad bool
}

// startedUse is what a goroutine that a function has started, if it returns no error, does with argument arg.
type startedUse struct {
	arg int
	touch
	// waited: the function may have waited first, for what was started before.
	waited bool
}

func appendStarted(buf []byte, uses []startedUse) []byte {
	buf = binary.AppendUvarint(buf, uint64(len(uses)))
	for _, u := range uses {
		write := uint64(0)
		if u.write {
			write = 1
		}
		if u.waited {
			write |= 2
		}
		buf = binary.AppendUvarint(binary.AppendUvarint(buf, uint64(u.arg)), write)
		buf = appendStringBytes(buf, u.path)
	}
	return buf
}

func readStarted(data []byte) (uses []startedUse, rest []byte, err error) {
	r := &effectReader{data: data}
	for range r.number(uint64(len(data) / 3)) {
		arg, how := r.number(1<<20), r.number(3)
		uses = append(uses, startedUse{arg, touch{write: how&1 != 0, path: r.text()}, how&2 != 0})
	}
	if r.bad {
		return nil, nil, errors.New("corrupt FuncFact started uses")
	}
	return uses, r.data, nil
}

// asRule returns h as the fact of a function has it.
func (h handover) asRule() CallForwardRule {
	r := CallForwardRule{TargetParam: h.target, MethodName: h.method, Slot: h.slot, ArgParam: h.arg, Path: h.path}
	if h.method != "" {
		r.Slot--
	}
	return r
}

// importedFact returns the fact of fn, a function of another package that has one, or nil.
func (st *state) importedFact(fn *ssa.Function) *FuncFact {
	obj, ok := fn.Object().(*types.Func)
	if !ok || isBoundMethodWrapper(fn) || isMethodThunk(fn) || obj.Pkg() == nil || obj.Pkg() == st.pass.Pkg || st.pass.ImportObjectFact == nil {
		return nil
	}
	var f FuncFact
	if !st.pass.ImportObjectFact(obj.Origin(), &f) || f.Unknown {
		return nil
	}
	return &f
}

// straight calls visit for the instructions that are executed for certain from number i of block b on: up to a
// branch for which side returns nil, or a block that is reached in another way too, as a loop is. It returns the
// return it gets to, or nil if it does not or if visit returned false.
func straight(b *ssa.BasicBlock, i int, side func(*ssa.If) *ssa.BasicBlock, visit func(ssa.Instruction) bool) *ssa.Return {
	for {
		for _, ins := range b.Instrs[i:] {
			if !visit(ins) {
				return nil
			}
		}
		var next *ssa.BasicBlock
		switch last := b.Instrs[len(b.Instrs)-1].(type) {
		case *ssa.Return:
			return last
		case *ssa.Jump:
			next = b.Succs[0]
		case *ssa.If:
			next = side(last)
		}
		if next == nil || len(next.Preds) != 1 {
			return nil
		}
		b, i = next, 0
	}
}

// appendNew appends those of from that are not in to.
func appendNew[T comparable](to, from []T) []T {
	for _, x := range from {
		if !slices.Contains(to, x) {
			to = append(to, x)
		}
	}
	return to
}

const (
	// handoverLimit is how much one function may hand over. Of one that hands over more nothing is known: what is left
	// out could be a call that waits.
	handoverLimit = 256
	// touchLimit is how many uses of one value are kept for a function. Others are left out, so that no race with them
	// is seen.
	touchLimit = 1024
)

// addTouches is appendNew up to touchLimit.
func addTouches(to, from []touch) []touch {
	if to = appendNew(to, from); len(to) > touchLimit {
		to = to[:touchLimit]
	}
	return to
}

func noSide(*ssa.If) *ssa.BasicBlock { return nil }

// nilSide returns what branch compares with nil, and the blocks for where it is nil and where it is not.
func nilSide(branch *ssa.If) (v ssa.Value, isNil, notNil *ssa.BasicBlock) {
	cmp, ok := branch.Cond.(*ssa.BinOp)
	if !ok {
		return nil, nil, nil
	}
	for _, v := range []ssa.Value{cmp.X, cmp.Y} {
		if _, c := v.(*ssa.Const); !c && isNilCheck(cmp, v) {
			if succs := branch.Block().Succs; cmp.Op == token.EQL {
				return v, succs[0], succs[1]
			} else {
				return v, succs[1], succs[0]
			}
		}
	}
	return nil, nil, nil
}

// surely calls visit for the calls and go statements that fn has done when it returns no error, if that is known
// and none of them, but those for which visit returns true, may wait. ok is false otherwise, and then what visit
// was told does not hold. Unless late, what may wait before the first of those does not count, but waited says so. A call that visit returns true for and that returns an error has not returned one if fn
// does not. Unless late, nothing is known either if fn may still fail after such a call or go statement for a reason of
// its own: it may do that always.
func (st *state) surely(fn *ssa.Function, late bool, visit func(ssa.CallInstruction) bool) (ok, waited bool) {
	if len(fn.Blocks) == 0 {
		return false, false
	}
	var errs []ssa.Value // of calls that visit returned true for, not looked at yet
	visited := false
	side := func(branch *ssa.If) *ssa.BasicBlock {
		v, isNil, notNil := nilSide(branch)
		for k, b := range branch.Block().Succs {
			end := b.Instrs[len(b.Instrs)-1]
			ret, returns := end.(*ssa.Return)
			_, fails := end.(*ssa.Panic)
			if returns && len(ret.Results) > 0 {
				last := ret.Results[len(ret.Results)-1]
				fails = isErrorType(last.Type()) && (isError(last) || newError(last) || v != nil && last == v && b == notNil)
			}
			if !fails {
				continue
			}
			other := branch.Block().Succs[1-k]
			if visited && !late && (other != isNil || !slices.Contains(errs, v)) {
				return nil
			}
			if other == isNil {
				errs = slices.DeleteFunc(errs, func(e ssa.Value) bool { return e == v })
			}
			return other
		}
		return nil
	}
	ret := straight(fn.Blocks[0], 0, side, func(ins ssa.Instruction) bool {
		if c, ok := ins.(ssa.CallInstruction); ok && visit(c) {
			visited = true
			if call, ok := ins.(*ssa.Call); ok {
				if err, has := errorOf(call); has {
					errs = append(errs, err) // nil if it is dropped
				}
			}
			return true
		}
		// What is started later cannot be waited for.
		if !st.mayWait(ins) {
			return true
		}
		waited = true
		return !late && !visited
	})
	if ret == nil {
		return false, waited
	}
	if n := len(ret.Results); n > 0 && mayBeError(fn.Signature.Results().At(n-1).Type()) {
		last := ret.Results[n-1]
		if none, ok := last.(*ssa.Const); !ok || !none.IsNil() {
			// Another error than that of the call may never be nil.
			return len(errs) == 1 && last == errs[0], waited
		}
	}
	return len(errs) == 0, waited
}

// handovers returns what fn, a canonicalBodyFn, hands over.
func (st *state) handovers(fn *ssa.Function) []handover {
	if fn == nil {
		return nil
	}
	if hs, known := st.handoverCache[fn]; known {
		return hs
	}
	if st.handoverCache == nil {
		st.handoverCache = map[*ssa.Function][]handover{}
	}
	st.handoverCache[fn] = nil // of a function that calls itself nothing is known
	var out []handover
	if len(fn.Blocks) == 0 {
		if f := st.importedFact(fn); f != nil {
			for _, r := range f.CallForwards {
				if !r.Sure {
					continue
				}
				h := handover{target: r.TargetParam, slot: r.Slot, arg: r.ArgParam, method: r.MethodName, path: r.Path, abroad: true}
				if h.method != "" {
					h.slot++
				}
				out = append(out, h)
			}
		}
		st.handoverCache[fn] = out
		return out
	}
	if !slices.ContainsFunc(fn.Params, func(p *ssa.Parameter) bool {
		_, f := p.Type().Underlying().(*types.Signature)
		return f || types.IsInterface(p.Type())
	}) {
		return nil
	}
	param := func(v ssa.Value) int {
		return slices.IndexFunc(fn.Params, func(p *ssa.Parameter) bool { return ssa.Value(p) == st.valueOf(v) })
	}
	// of returns h with the parameter that v is, or is the address of a part of, as what is handed over.
	of := func(v ssa.Value, h handover) handover {
		root, path := st.rootAndPath(v)
		h.arg, h.path = param(root), path+h.path
		if st.cls.Shareable(v.Type()) {
			h.arg = -1
		}
		return h
	}
	if sure, _ := st.surely(fn, true, func(c ssa.CallInstruction) bool {
		call, ok := c.(*ssa.Call)
		if !ok {
			return false
		}
		args := call.Call.Args
		var hs []handover
		if target := param(call.Call.Value); call.Call.IsInvoke() {
			for i, a := range args {
				if m := call.Call.Method; m.Exported() {
					hs = append(hs, of(a, handover{target: target, slot: i + 1, method: m.Name()}))
				}
			}
		} else if target >= 0 {
			for slot, a := range args {
				hs = append(hs, of(a, handover{target: target, slot: slot}))
			}
		} else {
			for _, h := range st.handovers(canonicalBodyFn(call.Call.StaticCallee())) {
				if h.target < len(args) && h.arg < len(args) {
					h.target = param(args[h.target])
					hs = append(hs, of(args[h.arg], h))
				}
			}
		}
		hs = slices.DeleteFunc(hs, func(h handover) bool {
			return h.target < 0 || h.arg < 0 || st.cls.Shareable(fn.Params[h.arg].Type())
		})
		out = appendNew(out, hs)
		return len(hs) > 0 && len(out) <= handoverLimit
	}); !sure || slices.ContainsFunc(out, func(h handover) bool { return h.target != out[0].target || h.method != out[0].method }) {
		// One of two functions may wait for what the other starts, as in Run(start, stop, v), and so may one
		// of two methods.
		out = nil
	}
	st.handoverCache[fn] = out
	return out
}

// valueOf returns what v is a copy of: a variable that is set once holds what it is set to.
func (st *state) valueOf(v ssa.Value) ssa.Value {
	for {
		switch x := v.(type) {
		case *ssa.ChangeType:
			v = x.X
			continue
		case *ssa.UnOp:
			if x.Op == token.MUL {
				if set := st.setOnce(st.boundValue(x.X)); set != nil {
					v = set
					continue
				}
			}
		}
		return st.boundOnce(v)
	}
}

// boundOnce is boundValue for a captured value; a variable that is captured is a cell, and stays one.
func (st *state) boundOnce(v ssa.Value) ssa.Value {
	if b := st.boundValue(v); b != v {
		if _, cell := b.(*ssa.Alloc); !cell {
			return b
		}
	}
	return v
}

// errorOf returns the last result of call if it is an error that is looked at, and whether there is one at all.
// A result of a type parameter may be one.
func errorOf(call *ssa.Call) (err ssa.Value, has bool) {
	res := call.Call.Signature().Results()
	if n := res.Len(); n == 0 || !mayBeError(res.At(n-1).Type()) {
		return nil, false
	} else if n > 1 {
		return extractOfResult(call, n-1), true
	}
	return call, true
}

func mayBeError(t types.Type) bool {
	_, param := types.Unalias(t).(*types.TypeParam)
	return param || isErrorType(t)
}

func isErrorType(t types.Type) bool { return types.Identical(t, types.Universe.Lookup("error").Type()) }

// newError reports whether v is made by errors.New or fmt.Errorf.
func newError(v ssa.Value) bool {
	call, ok := v.(*ssa.Call)
	if !ok || call.Call.StaticCallee() == nil {
		return false
	}
	obj, ok := call.Call.StaticCallee().Object().(*types.Func)
	return ok && slices.Contains([]string{"errors.New", "fmt.Errorf"}, obj.FullName())
}

// touch is a load or a store of a part of what a pointer or a map leads to: the field, or the element of an
// array, at path.
type touch struct {
	path  string
	write bool
}

// called is what a goroutine does with a function that it calls.
var called = touch{path: "()"}

func (a touch) conflicts(b touch) bool {
	return (a.write || b.write) && (a.path == b.path || len(a.path) < len(b.path) && b.path[:len(a.path)] == a.path || len(b.path) < len(a.path) && a.path[:len(b.path)] == b.path)
}

// accessAt returns what ins loads or stores of the memory at v itself, not further on.
func (st *state) accessAt(ins ssa.Instruction, v ssa.Value) (touch, bool) {
	switch ins := ins.(type) {
	case *ssa.UnOp:
		// A range over an array loads it for nothing.
		if path, ok := st.pathFrom(ins.X, v); ok && ins.Op == token.MUL && loads(ins) {
			return touch{path, false}, true
		}
	case *ssa.Store:
		if path, ok := st.pathFrom(ins.Addr, v); ok && !storesItself(ins) {
			return touch{path, true}, true
		}
	case *ssa.MapUpdate:
		if st.valueOf(ins.Map) == v {
			return touch{"", true}, true
		}
	case *ssa.Lookup:
		if st.valueOf(ins.X) == v {
			return touch{"", false}, true
		}
	case *ssa.Range:
		if st.valueOf(ins.X) == v {
			return touch{"", false}, true
		}
	case *ssa.Call:
		b, ok := ins.Call.Value.(*ssa.Builtin)
		if !ok || len(ins.Call.Args) == 0 || st.valueOf(ins.Call.Args[0]) != v {
			break
		}
		if _, isMap := v.Type().Underlying().(*types.Map); isMap && slices.Contains([]string{"len", "delete", "clear"}, b.Name()) {
			return touch{"", b.Name() != "len"}, true
		}
	}
	return touch{}, false
}

// storesItself reports whether ins stores a variable in itself, as "return r" is where r is the named result. No
// code is made for that.
func storesItself(ins ssa.Instruction) bool {
	store, ok := ins.(*ssa.Store)
	if !ok {
		return false
	}
	load, ok := store.Val.(*ssa.UnOp)
	return ok && load.Op == token.MUL && load.X == store.Addr
}

// pathFrom returns how addr is reached from v by fields and constant indices.
func (st *state) pathFrom(addr, v ssa.Value) (path string, ok bool) {
	addr = st.valueOf(addr)
	if addr == v {
		return "", true
	}
	switch x := addr.(type) {
	case *ssa.FieldAddr:
		if path, ok = st.pathFrom(x.X, v); ok {
			path += fieldStep(x)
		}
	case *ssa.IndexAddr:
		if step := indexStep(x); step != "" {
			if path, ok = st.pathFrom(x.X, v); ok {
				path += step
			}
		}
	}
	return path, ok
}

// rootAndPath returns the value that v is reached from by fields and constant indices, and how: w and the path of J for
// &w.J. Any other value is its own root.
func (st *state) rootAndPath(v ssa.Value) (root ssa.Value, path string) {
	root = st.valueOf(v)
	for at := root; ; at = root {
		switch x := at.(type) {
		case *ssa.FieldAddr:
			root = st.valueOf(x.X)
		case *ssa.IndexAddr:
			if _, ok := x.Index.(*ssa.Const); ok {
				root = st.valueOf(x.X)
			}
		}
		if root == at {
			path, _ = st.pathFrom(v, root)
			return root, path
		}
	}
}

// below returns as, which are of the memory at path, as seen from where path starts.
func below(path string, as []touch) []touch {
	if path == "" {
		return as
	}
	out := make([]touch, len(as))
	for i, a := range as {
		out[i] = touch{path + a.path, a.write}
	}
	return out
}

type paramOf struct {
	fn *ssa.Function
	v  ssa.Value
}

// touches returns what ins does for certain with the memory at v: itself, in a function of this package that it
// calls, or on a goroutine that it starts.
func (st *state) touches(ins ssa.Instruction, v ssa.Value) []touch {
	if a, ok := st.accessAt(ins, v); ok {
		return []touch{a}
	}
	var cc *ssa.CallCommon
	switch ins := ins.(type) {
	case *ssa.Go:
		cc = &ins.Call
	case *ssa.Call:
		cc = &ins.Call
	default:
		return nil
	}
	f, args := cc.Value, cc.Args
	if cc.IsInvoke() {
		return nil
	}
	if fn := cc.StaticCallee(); fn != nil && startsNow(fn) && len(args) == 2 {
		f, args = args[1], nil
	}
	if st.valueOf(f) == v {
		return []touch{called}
	}
	var out []touch
	var fn *ssa.Function
	switch f := st.valueOf(f).(type) {
	case *ssa.Function:
		fn = f
	case *ssa.MakeClosure:
		fn = f.Fn.(*ssa.Function)
		if m := methodBehind(fn); m != nil && len(f.Bindings) == 1 {
			fn, args = m, append([]ssa.Value{f.Bindings[0]}, args...)
			break
		}
		out = slices.Clip(st.touchesIn(fn, v)) // which is kept there
		for k, b := range f.Bindings {
			if b == v { // a variable, which fn has another name for
				out = append(out, st.touchesIn(fn, fn.FreeVars[k])...)
			}
		}
	}
	if fn = canonicalBodyFn(fn); fn == nil {
		return out
	}
	for k, a := range args {
		if k >= len(fn.Params) {
			break
		}
		if path, ok := st.pathFrom(a, v); ok {
			out = append(out, below(path, st.touchesIn(fn, fn.Params[k]))...)
		}
	}
	return out
}

// touchesIn returns what a call of fn does for certain with the memory at v, a value that fn has.
func (st *state) touchesIn(fn *ssa.Function, v ssa.Value) (out []touch) {
	key := paramOf{fn, v}
	if as, known := st.touchCache[key]; known || len(fn.Blocks) == 0 {
		return as
	}
	if st.touchCache == nil {
		st.touchCache = map[paramOf][]touch{}
	}
	st.touchCache[key] = nil // of a function that calls itself nothing is known
	straight(fn.Blocks[0], 0, noSide, func(ins ssa.Instruction) bool {
		waits := st.mayWait(ins)
		if call, ok := ins.(*ssa.Call); !waits || ok && !call.Call.IsInvoke() && st.valueOf(call.Call.Value) == v {
			out = addTouches(out, st.touches(ins, v)) // v itself may wait, but it is called
		}
		return !waits
	})
	st.touchCache[key] = out
	return out
}

// startedWith returns what goroutines that fn has started when it returns no error do with its argument i, and whether fn
// may have waited before it started one.
func (st *state) startedWith(fn *ssa.Function, i int) (_ []touch, waited bool) {
	if fn == nil {
		return nil, false
	}
	if len(fn.Blocks) == 0 {
		var out []touch
		if f := st.importedFact(fn); f != nil {
			for _, u := range f.Started {
				if u.arg == i {
					out, waited = append(out, u.touch), waited || u.waited
				}
			}
		}
		return out, waited
	}
	if i >= len(fn.Params) {
		return nil, false
	}
	v := ssa.Value(fn.Params[i])
	key := paramOf{fn, v}
	if s, known := st.startedCache[key]; known {
		return s.does, s.waited
	}
	if st.startedCache == nil {
		st.startedCache = map[paramOf]startedBy{}
	}
	st.startedCache[key] = startedBy{} // of a function that calls itself nothing is known
	var out []touch
	sure, first := st.surely(fn, false, func(c ssa.CallInstruction) bool {
		callee := c.Common().StaticCallee()
		if _, started := c.(*ssa.Go); started || callee != nil && startsNow(callee) {
			out = addTouches(out, st.touches(c, v))
			return true
		}
		found := false
		if _, called := c.(*ssa.Call); called && callee != nil {
			for k, a := range c.Common().Args {
				if path, ok := st.pathFrom(a, v); ok {
					as, w := st.startedWith(canonicalBodyFn(callee), k)
					out, waited = addTouches(out, below(path, as)), waited || w
					found = found || len(as) > 0
				}
			}
		}
		return found
	})
	if waited = waited || first; !sure {
		out, waited = nil, false
	}
	st.startedCache[key] = startedBy{out, waited}
	return out, waited
}

type startedBy struct {
	does   []touch
	waited bool
}

// startedUses returns startedWith for every argument of fn.
func (st *state) startedUses(fn *ssa.Function) (uses []startedUse) {
	for i, p := range fn.Params {
		if !st.cls.Shareable(p.Type()) {
			as, waited := st.startedWith(fn, i)
			for _, a := range as {
				uses = append(uses, startedUse{i, a, waited})
			}
		}
	}
	return uses
}

// startsNow reports whether fn starts the function it is given on a goroutine. The Go of an errgroup.Group is
// left out: it may wait, for its limit.
func startsNow(fn *ssa.Function) bool {
	obj, ok := fn.Object().(*types.Func)
	return ok && obj.FullName() == "(*sync.WaitGroup).Go"
}

// handedTo is an argument that a call hands to a function which uses it on a goroutine, or what a closure that
// is such an argument, number arg, captures. For the address of a field, v is what the field is part of.
type handedTo struct {
	arg      int
	v        ssa.Value
	to       *ssa.Function
	does     []touch
	captured bool
	waited   bool // to may wait first
}

// handedOver returns what call, of a function of another package, hands over so when it returns no error. The
// function it is handed to is the only one that it may be.
func (st *state) handedOver(call *ssa.Call) []handedTo {
	callee := canonicalBodyFn(call.Call.StaticCallee())
	if callee == nil {
		return nil
	}
	if out, known := st.handedCache[call]; known {
		return out
	}
	var out []handedTo
	args := call.Call.Args
	for _, h := range st.handovers(callee) {
		if !h.abroad || h.target >= len(args) || h.arg >= len(args) || st.cls.Shareable(args[h.arg].Type()) {
			continue
		}
		to, slot := st.handedTarget(call, args[h.target], h)
		as, waited := st.startedWith(canonicalBodyFn(to), slot)
		if slices.Contains(as, called) {
			out = append(out, st.capturedUses(args, h.arg, to, waited)...)
		}
		if as = slices.DeleteFunc(slices.Clone(as), func(a touch) bool { return a == called }); len(as) > 0 {
			root, path := st.rootAndPath(args[h.arg])
			out = append(out, handedTo{arg: h.arg, v: root, to: to, does: below(path+h.path, as), waited: waited})
		}
	}
	if st.handedCache == nil {
		st.handedCache = map[*ssa.Call][]handedTo{}
	}
	st.handedCache[call] = out // asked again for every call before this one
	return out
}

// handedTarget returns the function that h is handed to at call, where the target is v, and which of its arguments
// it is there; nil if it is not known to be the only one.
func (st *state) handedTarget(call *ssa.Call, v ssa.Value, h handover) (*ssa.Function, int) {
	if h.method == "" {
		targets, all := st.calledFunctions(call.Parent(), v)
		if !all || len(targets) != 1 {
			return nil, 0
		}
		// A thunk ((*T).m) stays: its body says which part of its argument a promoted method is called on.
		if m := methodBehind(targets[0].fn); m != nil && isBoundMethodWrapper(targets[0].fn) {
			return m, h.slot + 1
		}
		return targets[0].fn, h.slot
	}
	t := v.Type()
	if types.IsInterface(t) {
		concretes, incomplete := st.ask().resolveInterfaceTypes(call.Parent(), v)
		if incomplete || len(concretes) != 1 || types.IsInterface(concretes[0]) {
			return nil, 0
		}
		t = concretes[0]
	}
	prog := call.Parent().Prog
	sel := prog.MethodSets.MethodSet(t).Lookup(nil, h.method)
	if sel == nil {
		return nil, 0
	}
	return prog.MethodValue(sel), h.slot
}

// capturedUses returns what a call of args[arg], if that is a closure made here, does for certain with each variable that it
// captures and with what such a variable holds, if it is set once.
func (st *state) capturedUses(args []ssa.Value, arg int, to *ssa.Function, waited bool) (out []handedTo) {
	mc, ok := st.valueOf(args[arg]).(*ssa.MakeClosure)
	if !ok {
		return nil
	}
	add := func(fn *ssa.Function, inside, outside ssa.Value) {
		if as := st.touchesIn(fn, inside); len(as) > 0 {
			root, path := st.rootAndPath(outside)
			out = append(out, handedTo{arg: arg, v: root, to: to, does: below(path, as), captured: true, waited: waited})
		}
	}
	fn := mc.Fn.(*ssa.Function)
	if m := canonicalBodyFn(methodBehind(fn)); m != nil && len(m.Params) > 0 { // p.work
		add(m, m.Params[0], st.valueOf(mc.Bindings[0]))
		return out
	}
	for i, b := range mc.Bindings {
		add(fn, fn.FreeVars[i], b)
		if set := st.setOnce(st.boundValue(b)); set != nil {
			add(fn, st.valueOf(set), st.valueOf(set))
		}
	}
	return out
}

// movedArg is an argument of a call.
type movedArg struct {
	call ssa.Instruction
	arg  int
}

// checkHandovers reports uses in fn of an argument after a function of another package has handed it to one that
// uses it on a goroutine.
func (st *state) checkHandovers(fn *ssa.Function) {
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		if call, ok := ins.(*ssa.Call); ok {
			for _, h := range st.handedOver(call) {
				if !st.movedAt[movedArg{call, h.arg}] {
					st.checkHandover(call, h)
				}
			}
		}
	})
}

func (st *state) checkHandover(call *ssa.Call, h handedTo) {
	_, has := errorOf(call)
	same := st.loadsOfSame(call, h.v)
	st.transferMuted, st.transferAt = false, call.Pos()
	st.usesAfter(call, !has, func(ins ssa.Instruction, done bool) (on, stop bool) {
		if v, ok := ins.(ssa.Value); ok && (v == h.v || same.from[v]) {
			return false, false // in the next turn of a loop this is another value
		}
		var as []touch
		if next, ok := ins.(*ssa.Call); ok {
			for _, o := range st.handedOver(next) {
				if _, fails := errorOf(next); o.v == h.v && !fails && !o.waited {
					as = append(as, o.does...)
				}
			}
		}
		waits := st.mayWait(ins)
		if !waits {
			as = append(as, st.touches(ins, h.v)...)
			for _, v := range same.loads {
				as = append(as, st.touches(ins, v)...)
			}
		}
		if done && slices.ContainsFunc(as, func(a touch) bool { return slices.ContainsFunc(h.does, a.conflicts) }) {
			how := "passed to %s, which uses it on a goroutine"
			if h.captured {
				how = "captured by a function passed to %s, which calls it on a goroutine"
			}
			st.report(posOf(ins, call), UseAfter, describe(h.v)+" is used after it was "+fmt.Sprintf(how, calleeName(h.to))+st.at(call.Pos()))
			return false, true
		}
		return !waits, false
	})
	st.transferMuted, st.transferAt = false, token.NoPos
}

// sameLoads are loads of what a value was loaded from, and the values that the address of that is made of.
type sameLoads struct {
	loads []ssa.Value
	from  map[ssa.Value]bool
}

// loadsOfSame returns the loads after call that find v again: v is loaded from a field or an element with a constant
// index, as in lib.Put(p, s.j); s.j.N++, and nothing between the call and the load may set that.
func (st *state) loadsOfSame(call *ssa.Call, v ssa.Value) (out sameLoads) {
	load, ok := v.(*ssa.UnOp)
	if !ok || load.Op != token.MUL {
		return out
	}
	root, path := st.rootAndPath(load.X)
	if path == "" {
		return out
	}
	after := ssautil.ReachableAfter(call)
	var changes []ssa.Instruction
	var loads []*ssa.UnOp
	ssautil.ForEachInstr(call.Parent(), func(ins ssa.Instruction) {
		if ins == ssa.Instruction(call) || !after(ins) {
			return
		}
		switch x := ins.(type) {
		case *ssa.UnOp:
			if x != load && x.Op == token.MUL {
				if r, p := st.rootAndPath(x.X); r == root && p == path {
					loads = append(loads, x)
				}
			}
		case *ssa.Store:
			set := types.Identical(x.Val.Type(), v.Type())
			switch x.Val.Type().Underlying().(type) {
			case *types.Struct, *types.Array: // it may have such a field
				set = true
			}
			if set {
				changes = append(changes, ins)
			}
		case ssa.CallInstruction:
			if _, started := ins.(*ssa.Go); !started && !st.setsNothing(x.Common()) {
				changes = append(changes, ins)
			}
		}
	})
	for _, l := range loads {
		if !slices.ContainsFunc(changes, func(c ssa.Instruction) bool { return ssautil.ReachableAfter(c)(l) }) {
			out.loads = append(out.loads, l)
		}
	}
	if len(out.loads) > 0 {
		out.from = map[ssa.Value]bool{root: true}
	}
	return out
}

// setsNothing reports whether a call sets no memory that is not its own: one of a function of the standard library that
// does not wait (mayWait), or of a built-in function other than copy, append and clear.
func (st *state) setsNothing(cc *ssa.CallCommon) bool {
	if b, ok := cc.Value.(*ssa.Builtin); ok {
		return !slices.Contains([]string{"copy", "append", "clear"}, b.Name())
	}
	fn := canonicalBodyFn(cc.StaticCallee())
	if fn == nil || len(fn.Blocks) > 0 || fn.Pkg == nil {
		return false
	}
	return printsOnly(fn) || slices.Contains([]string{"errors", "fmt", "math", "strconv", "strings", "sync", "time"}, fn.Pkg.Pkg.Path())
}

// usesAfter calls visit for the instructions that may be executed after call, up to those for which on is false, and
// until stop is. done says that call has returned no error, which it is at the start if there is none.
//
// Each way there takes one branch at most of which it is not known that it is taken: of two, one may exclude the other,
// as in if b { p.Wait() }; if b { j.N++ }. The branch on the error of the call is known, and only where that is nil is
// looked at. If the call itself is made under a condition there is no other branch, since that may depend on it
// (conditionOn).
func (st *state) usesAfter(call *ssa.Call, done bool, visit func(ins ssa.Instruction, done bool) (on, stop bool)) {
	type at struct {
		b             *ssa.BasicBlock
		done, decided bool
	}
	err, _ := errorOf(call)
	decided, last := conditionOn(call)
	seen := map[at]bool{}
	todo := []at{{call.Block(), done, decided}}
	from := ssautil.IndexIn(call) + 1
next:
	for len(todo) > 0 {
		w := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		for _, ins := range w.b.Instrs[from:] {
			on, stop := visit(ins, w.done)
			if stop {
				return
			}
			if !on {
				from = 0
				continue next
			}
		}
		from = 0
		to := w.b.Succs
		if branch, ok := lastInstr(w.b).(*ssa.If); ok {
			if v, isNil, _ := nilSide(branch); err != nil && v == err {
				w.done, to = true, []*ssa.BasicBlock{isNil}
			} else if c, ok := branch.Cond.(*ssa.Const); ok {
				to = to[boolSide(constTrue(c)):][:1]
			} else if w.decided || slices.Contains(last, w.b) || err != nil && tellsOf(branch.Cond, err, map[ssa.Value]bool{}) {
				continue
			} else {
				w.decided = true
			}
		}
		for _, b := range slices.Backward(to) {
			if n := (at{b, w.done, w.decided}); !seen[n] {
				seen[n] = true
				todo = append(todo, n)
			}
		}
	}
}

// tellsOf reports whether cond may tell that a call has failed, whose error is err, other than by a test of err for nil: it is
// made of err, or of what is set only where such a test has found an error, as in
// if err != nil { failed = true }; if failed { ... }. What is on its sides may be done only after a failure.
func tellsOf(cond, err ssa.Value, seen map[ssa.Value]bool) bool {
	if cond == err {
		return true
	}
	ins, ok := cond.(ssa.Instruction)
	if !ok || seen[cond] {
		return false
	}
	seen[cond] = true
	if phi, ok := cond.(*ssa.Phi); ok {
		for _, ref := range *err.Referrers() {
			test, ok := ref.(*ssa.BinOp)
			if !ok {
				continue
			}
			for _, ref := range *test.Referrers() {
				branch, ok := ref.(*ssa.If)
				if !ok {
					continue
				}
				v, _, failed := nilSide(branch)
				if v == err && slices.ContainsFunc(phi.Block().Preds, func(b *ssa.BasicBlock) bool {
					return failed == phi.Block() && b == branch.Block() || len(failed.Preds) == 1 && failed.Dominates(b)
				}) {
					return true
				}
			}
		}
	}
	return slices.ContainsFunc(ins.Operands(nil), func(op *ssa.Value) bool { return *op != nil && tellsOf(*op, err, seen) })
}

// conditionOn looks at the branches before call from which it can be missed. here says that after one of them what is
// executed after the call can be reached without it: a condition later on may exclude the call. again are those from
// where that is reached only by the same branch: in another turn of a loop, whose state may exclude it, as in
// for { switch state { case 0: call; state = 1; case 1: ... } }.
//
// Not among them are the condition of a loop around the call, which only ends that, and a branch whose other side
// returns. Nor is here true where the two meet only at the head of a loop around both, as after a continue: that has a
// condition of its own, which counts as the one branch (usesAfter).
func conditionOn(call *ssa.Call) (here bool, again []*ssa.BasicBlock) {
	at := call.Block()
	after := blocksFrom(at.Succs, func(*ssa.BasicBlock) bool { return false })
	for d := at.Idom(); d != nil; d = d.Idom() {
		if branch, ok := lastInstr(d).(*ssa.If); !ok || d.Succs[0] == d.Succs[1] {
			continue
		} else if _, ok := branch.Cond.(*ssa.Const); ok || d.Succs[0].Comment == "rangeint.body" {
			continue
		}
		head := func(b *ssa.BasicBlock) bool { return b.Dominates(d) || b.Comment == "rangeint.loop" }
		direct := blocksFrom(at.Succs, head)
		for _, s := range d.Succs {
			if s == at {
				continue
			}
			missed := blocksFrom([]*ssa.BasicBlock{s}, func(b *ssa.BasicBlock) bool { return b == at })
			delete(missed, at)
			if strings.HasSuffix(d.Comment, ".loop") && strings.HasSuffix(s.Comment, ".done") && !missed[d] {
				continue
			}
			meet := false
			for b := range missed {
				here = here || direct[b] && !head(b)
				meet = meet || after[b]
			}
			if meet {
				again = append(again, d)
			}
		}
	}
	return here, again
}

// blocksFrom returns the blocks that can be reached from those of from, and those, without going on from one for which end is true.
func blocksFrom(from []*ssa.BasicBlock, end func(*ssa.BasicBlock) bool) map[*ssa.BasicBlock]bool {
	seen := map[*ssa.BasicBlock]bool{}
	for todo := slices.Clone(from); len(todo) > 0; {
		b := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		if seen[b] {
			continue
		}
		seen[b] = true
		if !end(b) {
			todo = append(todo, b.Succs...)
		}
	}
	return seen
}

// mayWait reports whether ins may wait for a goroutine: a channel operation, a lock, an atomic operation, which
// may be what a wait is made of, or a call of something that may. A call through a value or an interface may, and
// so may a function of another package, unless it is one of waitFree and is given nothing that it could call and
// no channel.
func (st *state) mayWait(ins ssa.Instruction) bool {
	if isSync(ins) {
		return true
	}
	switch ins := ins.(type) {
	case *ssa.Send, *ssa.Select, *ssa.RunDefers: // a deferred call may, or recover
		return true
	case *ssa.Call, *ssa.Defer:
		cc := ins.(ssa.CallInstruction).Common()
		if _, ok := cc.Value.(*ssa.Builtin); ok {
			return false
		}
		callee := canonicalBodyFn(cc.StaticCallee())
		if callee == nil {
			return true
		}
		if len(callee.Blocks) > 0 {
			return st.bodyMayWait(callee, map[*ssa.Function]bool{})
		}
		obj, ok := callee.Object().(*types.Func)
		if !ok || obj.Pkg() == nil {
			return true
		}
		if printsOnly(callee) {
			return false
		}
		if obj.Pkg().Path() == "sync" {
			return !slices.Contains([]string{"Unlock", "RUnlock", "Add", "Done", "Go"}, obj.Name())
		}
		return !waitFree[obj.Pkg().Path()] || slices.ContainsFunc(cc.Args, func(a ssa.Value) bool {
			switch t := a.Type().Underlying().(type) {
			case *types.Chan, *types.Signature, *types.Interface:
				return true
			case *types.Slice:
				return types.IsInterface(t.Elem()) // fmt.Println(v) may call v.String
			}
			return false
		})
	}
	return false
}

// printsOnly reports whether fn is one of the functions that write a line of log, or print to the standard output. They take
// a lock, but not one that says that a goroutine is through, and what is printed is not expected to wait.
func printsOnly(fn *ssa.Function) bool {
	obj, ok := fn.Object().(*types.Func)
	if !ok || obj.Pkg() == nil {
		return false
	}
	switch obj.Pkg().Path() {
	case "fmt", "log":
		return strings.HasPrefix(obj.Name(), "Print")
	case "log/slog":
		return slices.Contains([]string{"Debug", "Info", "Warn", "Error"}, obj.Name())
	}
	return false
}

// waitFree are packages of the standard library whose functions do not wait for anything but what they are given.
var waitFree = map[string]bool{
	"bytes": true, "cmp": true, "errors": true, "fmt": true, "maps": true, "math": true, "math/bits": true, "math/rand": true,
	"math/rand/v2": true, "path": true, "path/filepath": true, "slices": true, "sort": true, "strconv": true, "strings": true,
	"time": true, "unicode": true, "unicode/utf8": true,
}

// bodyMayWait reports whether something in the body of fn may wait. open holds the functions that are being
// looked into, which call each other in a circle.
func (st *state) bodyMayWait(fn *ssa.Function, open map[*ssa.Function]bool) bool {
	if waits, known := st.waiting[fn]; known {
		return waits
	}
	if open[fn] {
		return false // what else is in it is seen where it was opened
	}
	outermost := len(open) == 0
	open[fn] = true
	waits := false
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		if waits {
			return
		}
		if c, ok := ins.(ssa.CallInstruction); ok {
			if _, started := ins.(*ssa.Go); started {
				return
			}
			if callee := canonicalBodyFn(c.Common().StaticCallee()); callee != nil && len(callee.Blocks) > 0 {
				waits = st.bodyMayWait(callee, open)
				return
			}
		}
		waits = st.mayWait(ins)
	})
	if st.waiting == nil {
		st.waiting = map[*ssa.Function]bool{}
	}
	if waits {
		st.waiting[fn] = true
	} else if outermost {
		// None that was opened waits, or this one would.
		for f := range open {
			st.waiting[f] = false
		}
	}
	return waits
}
