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

// Functions of another package that hand an argument to a function they are given: Apply(start, p).
//
// Such a call counts as one that may keep p, whatever start is: that is all that its summary says, and what
// moves, ownership and results are judged by. This file adds one thing. If start is known to use p on a
// goroutine, and the caller uses the same memory of p after the call, with nothing between that may wait, the
// two race (SAFE003). A use is a load or a store here, in this package's functions that p is given to, or on a
// goroutine they start, and one of the two is a store. Handing p on, or using a part of it that the goroutine
// leaves alone, is none. Where any of this is not known nothing is said, as before.

// handover says that a function hands argument arg to argument slot of the function that is its argument
// target.
type handover struct {
	target, slot, arg int
	// called: target has been called when the function returns, if it returns no error or none that is not nil.
	// fails: it may return an error that is not nil, and then target may not have been called.
	// heard: if it returns no error, neither did target.
	called, fails, heard bool
	// abroad: the call is in another package. It is not part of the fact.
	abroad bool
}

const (
	handoverCalled = 1 << iota
	handoverFails
	handoverHeard
)

func appendHandovers(buf []byte, hs []handover) []byte {
	buf = binary.AppendUvarint(buf, uint64(len(hs)))
	for _, h := range hs {
		for _, n := range []int{h.target, h.slot, h.arg} {
			buf = binary.AppendUvarint(buf, uint64(n))
		}
		flags := byte(0)
		for i, set := range []bool{h.called, h.fails, h.heard} {
			if set {
				flags |= 1 << i
			}
		}
		buf = append(buf, flags)
	}
	return buf
}

func readHandovers(data []byte) ([]handover, []byte, error) {
	n, used := binary.Uvarint(data)
	if used <= 0 || n == 0 || n > uint64(len(data)-used)/4 {
		return nil, nil, errors.New("corrupt FuncFact handovers length")
	}
	data = data[used:]
	hs := make([]handover, n)
	for i := range hs {
		for _, to := range []*int{&hs[i].target, &hs[i].slot, &hs[i].arg} {
			v, used := binary.Uvarint(data)
			if used <= 0 || v > 1<<20 {
				return nil, nil, errors.New("corrupt FuncFact handover")
			}
			*to = int(v)
			data = data[used:]
		}
		if len(data) == 0 || data[0] >= handoverHeard<<1 || data[0]&(handoverCalled|handoverHeard) == 0 {
			return nil, nil, errors.New("corrupt FuncFact handover flags")
		}
		hs[i].called, hs[i].fails, hs[i].heard = data[0]&handoverCalled != 0, data[0]&handoverFails != 0, data[0]&handoverHeard != 0
		data = data[1:]
	}
	return hs, data, nil
}

// handovers returns what fn, a canonicalBodyFn, does so, with nothing after it that may wait.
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
		obj, ok := fn.Object().(*types.Func)
		if ok && !isBoundMethodWrapper(fn) && !isMethodThunk(fn) && obj.Pkg() != nil && obj.Pkg() != st.pass.Pkg && st.pass.ImportObjectFact != nil {
			var f FuncFact
			if st.pass.ImportObjectFact(obj.Origin(), &f) && !f.Unknown {
				for _, h := range f.Handovers {
					h.abroad = true
					out = append(out, h)
				}
			}
		}
		st.handoverCache[fn] = out
		return out
	}
	param := func(v ssa.Value) int {
		return slices.IndexFunc(fn.Params, func(p *ssa.Parameter) bool { return ssa.Value(p) == valueOf(v) })
	}
	add := func(call *ssa.Call, h handover) {
		if h.target < 0 || h.arg < 0 || st.cls.Shareable(fn.Params[h.arg].Type()) || st.waitsAfter(fn, call, h.target) {
			return
		}
		after, fails := st.returnsAfter(fn, call, h.fails)
		heard, _ := st.returnsAfter(fn, call, true)
		h.called, h.fails, h.heard = h.called && after, fails, h.heard && heard
		if (h.called || h.heard) && !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		call, ok := ins.(*ssa.Call)
		if !ok || call.Call.IsInvoke() {
			return
		}
		args := call.Call.Args
		if target := param(call.Call.Value); target >= 0 {
			for slot, a := range args {
				add(call, handover{target: target, slot: slot, arg: param(a), called: true, heard: true})
			}
			return
		}
		for _, h := range st.handovers(canonicalBodyFn(call.Call.StaticCallee())) {
			if h.target < len(args) && h.arg < len(args) {
				h.target, h.arg = param(args[h.target]), param(args[h.arg])
				add(call, h)
			}
		}
	})
	st.handoverCache[fn] = out
	return out
}

// valueOf returns what v is a copy of: a variable that is set once holds what it is set to.
func valueOf(v ssa.Value) ssa.Value {
	for {
		switch x := v.(type) {
		case *ssa.ChangeType:
			v = x.X
			continue
		case *ssa.UnOp:
			if x.Op == token.MUL {
				if set := setOnce(boundValue(x.X)); set != nil {
					v = set
					continue
				}
			}
		}
		return boundOnce(v)
	}
}

// boundOnce is boundValue for a captured value; a variable that is captured is a cell, and stays one.
func boundOnce(v ssa.Value) ssa.Value {
	if b := boundValue(v); b != v {
		if _, cell := b.(*ssa.Alloc); !cell {
			return b
		}
	}
	return v
}

// errorOf returns the last result of call if it is an error that is looked at, and whether there is one at all.
func errorOf(call *ssa.Call) (err ssa.Value, has bool) {
	res := call.Call.Signature().Results()
	if n := res.Len(); n == 0 || !isErrorType(res.At(n-1).Type()) {
		return nil, false
	} else if n > 1 {
		return extractOfResult(call, n-1), true
	}
	return call, true
}

func isErrorType(t types.Type) bool { return types.Identical(t, types.Universe.Lookup("error").Type()) }

// whereNil returns the blocks that are reached only where comparisons found v nil, or not nil.
func whereNil(v ssa.Value, isNil bool) []*ssa.BasicBlock {
	var out []*ssa.BasicBlock
	if v == nil || v.Referrers() == nil { // a constant has none
		return nil
	}
	for _, r := range *v.Referrers() {
		cmp, ok := r.(*ssa.BinOp)
		if !ok || !isNilCheck(cmp, v) {
			continue
		}
		for _, r := range *cmp.Referrers() {
			if iff, ok := r.(*ssa.If); ok {
				b := iff.Block().Succs[0]
				if (cmp.Op == token.EQL) != isNil {
					b = iff.Block().Succs[1]
				}
				if len(b.Preds) == 1 {
					out = append(out, b)
				}
			}
		}
	}
	return out
}

func under(blocks []*ssa.BasicBlock, b *ssa.BasicBlock) bool {
	return slices.ContainsFunc(blocks, func(a *ssa.BasicBlock) bool { return a.Dominates(b) })
}

// returnsAfter reports whether call, in fn, has been done when fn returns, but for returns of an error that is
// not nil, and whether there are any of those. If onlyNil, it counts as done only where its error was nil.
func (st *state) returnsAfter(fn *ssa.Function, call ssa.Instruction, onlyNil bool) (after, fails bool) {
	var err ssa.Value
	has := false
	if c, ok := call.(*ssa.Call); ok {
		err, has = errorOf(c)
	}
	good := whereNil(err, true)
	// mayBeErr: v is the error of call, or a variable that holds it unless call was never reached.
	var mayBeErr func(v ssa.Value, seen map[ssa.Value]bool) (all, some bool)
	mayBeErr = func(v ssa.Value, seen map[ssa.Value]bool) (bool, bool) {
		if err != nil && v == err {
			return true, true
		}
		if c, ok := v.(*ssa.Const); ok {
			return c.IsNil(), false
		}
		phi, ok := v.(*ssa.Phi)
		if !ok || seen[v] {
			return ok, false
		}
		seen[v] = true
		some := false
		for _, e := range phi.Edges {
			all, has := mayBeErr(e, seen)
			if !all {
				return false, false
			}
			some = some || has
		}
		return true, some
	}
	for _, b := range fn.Blocks {
		ret, ok := b.Instrs[len(b.Instrs)-1].(*ssa.Return)
		if !ok || b == fn.Recover {
			continue
		}
		if ssautil.Dominates(call, ret) && (!onlyNil || !has || under(good, b)) {
			continue
		}
		if len(ret.Results) == 0 {
			return false, false
		}
		last := ret.Results[len(ret.Results)-1]
		if !isErrorType(last.Type()) {
			return false, false
		}
		all, some := mayBeErr(last, map[ssa.Value]bool{})
		if !(all && some) && !isError(last) && !newError(last) && !under(whereNil(last, false), b) {
			return false, false
		}
		fails = true
	}
	return true, fails
}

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

func (a touch) conflicts(b touch) bool {
	return (a.write || b.write) && (a.path == b.path || len(a.path) < len(b.path) && b.path[:len(a.path)] == a.path || len(b.path) < len(a.path) && a.path[:len(b.path)] == b.path)
}

// accessAt returns what ins loads or stores of the memory at v itself, not further on.
func accessAt(ins ssa.Instruction, v ssa.Value) (touch, bool) {
	switch ins := ins.(type) {
	case *ssa.UnOp:
		if path, ok := pathFrom(ins.X, v); ok && ins.Op == token.MUL {
			return touch{path, false}, true
		}
	case *ssa.Store:
		if path, ok := pathFrom(ins.Addr, v); ok {
			return touch{path, true}, true
		}
	case *ssa.MapUpdate:
		if valueOf(ins.Map) == v {
			return touch{"", true}, true
		}
	case *ssa.Lookup:
		if valueOf(ins.X) == v {
			return touch{"", false}, true
		}
	case *ssa.Range:
		if valueOf(ins.X) == v {
			return touch{"", false}, true
		}
	case *ssa.Call:
		b, ok := ins.Call.Value.(*ssa.Builtin)
		if !ok || len(ins.Call.Args) == 0 || valueOf(ins.Call.Args[0]) != v {
			break
		}
		if _, isMap := v.Type().Underlying().(*types.Map); isMap && slices.Contains([]string{"len", "delete", "clear"}, b.Name()) {
			return touch{"", b.Name() != "len"}, true
		}
	}
	return touch{}, false
}

// pathFrom returns how addr is reached from v by fields and constant indices.
func pathFrom(addr, v ssa.Value) (string, bool) {
	path := ""
	for {
		if valueOf(addr) == v {
			return path, true
		}
		switch x := addr.(type) {
		case *ssa.FieldAddr:
			path = fmt.Sprintf(".%d;%s", x.Field, path)
			addr = x.X
		case *ssa.IndexAddr:
			i, ok := x.Index.(*ssa.Const)
			if !ok {
				return "", false
			}
			path = fmt.Sprintf("[%d;%s", i.Int64(), path)
			addr = x.X
		default:
			return "", false
		}
	}
}

// What a function does with one of its parameters.
type paramOf struct {
	fn *ssa.Function
	i  int
}

// effects returns what ins does with the memory at v: itself, in a function of this package that it calls and
// that may not wait, or on a goroutine that it starts. open holds the functions that are being looked into.
func (st *state) effects(ins ssa.Instruction, v ssa.Value, open map[paramOf]bool) []touch {
	if a, ok := accessAt(ins, v); ok {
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
	if fn := cc.StaticCallee(); fn != nil && startsNow(fn) && len(cc.Args) == 2 {
		return st.effectsOf(cc.Args[1], nil, v, open)
	}
	return st.effectsOf(cc.Value, cc.Args, v, open)
}

// effectsOf is effects for a call of f with args.
func (st *state) effectsOf(f ssa.Value, args []ssa.Value, v ssa.Value, open map[paramOf]bool) []touch {
	var out []touch
	in := func(fn *ssa.Function, i int, v ssa.Value) {
		if key := (paramOf{fn, i}); len(fn.Blocks) > 0 && !open[key] {
			open[key] = true
			st.walkUses(fn.Blocks[0], 0, v, open, func(_ ssa.Instruction, as []touch) bool {
				out = append(out, as...)
				return true
			})
		}
	}
	var fn *ssa.Function
	switch f := valueOf(f).(type) {
	case *ssa.Function:
		fn = f
	case *ssa.MakeClosure:
		fn = f.Fn.(*ssa.Function)
		if m := methodBehind(fn); m != nil && len(f.Bindings) == 1 {
			fn, args = m, append([]ssa.Value{f.Bindings[0]}, args...)
			break
		}
		in(fn, -1, v)
	}
	if fn = canonicalBodyFn(fn); fn == nil {
		return out
	}
	for k, a := range args {
		if k < len(fn.Params) && valueOf(a) == v {
			in(fn, k, fn.Params[k])
		}
	}
	return out
}

// walkUses calls visit for each instruction from number i of block b on that does something with the memory at
// v, up to where something may wait and to where v gets a new value. It ends when visit returns false.
func (st *state) walkUses(b *ssa.BasicBlock, i int, v ssa.Value, open map[paramOf]bool, visit func(ssa.Instruction, []touch) bool) {
	fn := b.Parent()
	seen := map[*ssa.BasicBlock]bool{}
	var walk func(b *ssa.BasicBlock, i int) bool
	walk = func(b *ssa.BasicBlock, i int) bool {
		for _, ins := range b.Instrs[i:] {
			if def, ok := ins.(ssa.Value); ok && def == v {
				return true
			}
			if call, ok := ins.(*ssa.Call); ok {
				for _, m := range st.handedOver(call) {
					if m.v == v && !visit(ins, m.does.accesses) {
						return false
					}
				}
			}
			if st.mayWait(ins, fn, -1) {
				return true
			}
			if as := st.effects(ins, v, open); len(as) > 0 && !visit(ins, as) {
				return false
			}
		}
		for _, next := range b.Succs {
			if !seen[next] {
				seen[next] = true
				if !walk(next, 0) {
					return false
				}
			}
		}
		return true
	}
	walk(b, i)
}

// started is what a function does with an argument on a goroutine that it starts.
type started struct {
	accesses []touch
	// fails: the function may return an error that is not nil, and then it may not have started one.
	fails bool
}

// startedWith returns what a goroutine does with argument i of fn that fn has surely started when it returns no
// error, or nil. Nothing in fn after that may wait.
func (st *state) startedWith(fn *ssa.Function, i int) *started {
	key := paramOf{fn, i}
	if s, known := st.startedCache[key]; known {
		return s
	}
	if st.startedCache == nil {
		st.startedCache = map[paramOf]*started{}
	}
	st.startedCache[key] = nil // of a function that calls itself nothing is known
	if len(fn.Blocks) == 0 || i >= len(fn.Params) {
		return nil
	}
	v := ssa.Value(fn.Params[i])
	var out *started
	add := func(ins ssa.Instruction, as []touch, fails bool) {
		if len(as) == 0 || st.waitsAfter(fn, ins, -1) {
			return
		}
		if after, may := st.returnsAfter(fn, ins, fails); after {
			if out == nil {
				out = &started{}
			}
			out.accesses = append(out.accesses, as...)
			out.fails = out.fails || may
		}
	}
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		switch ins := ins.(type) {
		case *ssa.Go:
			add(ins, st.effects(ins, v, map[paramOf]bool{}), false)
		case *ssa.Call:
			callee := ins.Call.StaticCallee()
			if callee == nil {
				return
			}
			if startsNow(callee) {
				add(ins, st.effects(ins, v, map[paramOf]bool{}), false)
				return
			}
			for k, a := range ins.Call.Args {
				if valueOf(a) == v {
					if s := st.startedWith(canonicalBodyFn(callee), k); s != nil {
						add(ins, s.accesses, s.fails)
					}
				}
			}
		}
	})
	st.startedCache[key] = out
	return out
}

// startsNow reports whether fn is a method that starts the function it is given on a goroutine.
func startsNow(fn *ssa.Function) bool {
	obj, ok := fn.Object().(*types.Func)
	return ok && slices.Contains([]string{"(*sync.WaitGroup).Go", "(*golang.org/x/sync/errgroup.Group).Go"}, obj.FullName())
}

// handedTo is an argument that a call hands to a function which uses it on a goroutine.
type handedTo struct {
	v    ssa.Value
	to   *ssa.Function
	does *started
	// fails: the call may return an error that is not nil, and then the goroutine may not have been started.
	fails bool
}

// handedOver returns what call, of a function of another package, hands over so. The function it is handed to
// is the only one that it may be.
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
		targets, all := st.calledFunctions(call.Parent(), args[h.target])
		if !all || len(targets) != 1 {
			continue
		}
		to, slot := targets[0].fn, h.slot
		if m := methodBehind(to); m != nil {
			if isBoundMethodWrapper(to) {
				slot++
			}
			to = m
		}
		s := st.startedWith(canonicalBodyFn(to), slot)
		if s != nil && (s.fails && h.heard || !s.fails && h.called) {
			out = append(out, handedTo{valueOf(args[h.arg]), to, s, s.fails || h.fails})
		}
	}
	if st.handedCache == nil {
		st.handedCache = map[*ssa.Call][]handedTo{}
	}
	st.handedCache[call] = out
	return out
}

// checkHandovers reports uses in fn of an argument after a function of another package has handed it to one that
// uses it on a goroutine.
func (st *state) checkHandovers(fn *ssa.Function) {
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		if call, ok := ins.(*ssa.Call); ok {
			for _, m := range st.handedOver(call) {
				st.checkHandover(call, m)
			}
		}
	})
}

func (st *state) checkHandover(call *ssa.Call, m handedTo) {
	// Where the error of a call that may fail is looked at, only what is done where it is nil counts.
	var good []*ssa.BasicBlock
	looked := false
	if err, _ := errorOf(call); m.fails && err != nil {
		good = whereNil(err, true)
		looked = slices.ContainsFunc(*err.Referrers(), func(r ssa.Instruction) bool {
			switch r.(type) {
			case *ssa.DebugRef, *ssa.Return:
				return false
			}
			return true
		})
	}
	st.transferMuted, st.transferAt = false, call.Pos()
	st.walkUses(call.Block(), ssautil.IndexIn(call)+1, m.v, map[paramOf]bool{}, func(ins ssa.Instruction, as []touch) bool {
		if looked && !under(good, ins.Block()) ||
			!slices.ContainsFunc(as, func(a touch) bool { return slices.ContainsFunc(m.does.accesses, a.conflicts) }) {
			return true
		}
		st.report(posOf(ins, call), UseAfter, fmt.Sprintf("%s is used after it was passed to %s, which uses it on a goroutine%s", describe(m.v), calleeName(m.to), st.at(call.Pos())))
		return false
	})
	st.transferMuted, st.transferAt = false, token.NoPos
}

// waitsAfter reports whether something fn does after ins, or has deferred, may wait for a goroutine.
func (st *state) waitsAfter(fn *ssa.Function, ins ssa.Instruction, target int) bool {
	seen := map[*ssa.BasicBlock]bool{}
	var walk func(b *ssa.BasicBlock, i int) bool
	walk = func(b *ssa.BasicBlock, i int) bool {
		if slices.ContainsFunc(b.Instrs[i:], func(x ssa.Instruction) bool { return x != ins && st.mayWait(x, fn, target) }) {
			return true
		}
		return slices.ContainsFunc(b.Succs, func(next *ssa.BasicBlock) bool {
			if seen[next] {
				return false
			}
			seen[next] = true
			return walk(next, 0)
		})
	}
	if walk(ins.Block(), ssautil.IndexIn(ins)+1) {
		return true
	}
	deferred := false
	ssautil.ForEachInstr(fn, func(x ssa.Instruction) {
		if _, ok := x.(*ssa.Defer); ok {
			deferred = deferred || st.mayWait(x, fn, target)
		}
	})
	return deferred
}

// mayWait reports whether ins, an instruction of fn, may wait for a goroutine: a channel operation, a lock, an
// atomic load, or a call of something that may. A call through a value, other than fn's parameter target, may,
// and so may a function of another module, or of the standard library unless it is one of waitFree and is given
// nothing to call and no channel.
func (st *state) mayWait(ins ssa.Instruction, fn *ssa.Function, target int) bool {
	if isSync(ins) {
		return true
	}
	switch ins := ins.(type) {
	case *ssa.Send, *ssa.Select:
		return true
	case *ssa.Call, *ssa.Defer:
		cc := ins.(ssa.CallInstruction).Common()
		if _, ok := cc.Value.(*ssa.Builtin); ok {
			return false
		}
		callee := cc.StaticCallee()
		if callee == nil {
			return cc.IsInvoke() || target < 0 || valueOf(cc.Value) != fn.Params[target]
		}
		callee = canonicalBodyFn(callee)
		if len(callee.Blocks) > 0 {
			return st.bodyMayWait(callee, map[*ssa.Function]bool{})
		}
		obj, ok := callee.Object().(*types.Func)
		if !ok || obj.Pkg() == nil {
			return true
		}
		switch obj.Pkg().Path() {
		case "sync":
			return !slices.Contains([]string{"Unlock", "RUnlock", "Add", "Done", "Go"}, obj.Name())
		case "sync/atomic":
			return !strings.HasPrefix(obj.Name(), "Add") && !strings.HasPrefix(obj.Name(), "Store")
		}
		if slices.ContainsFunc(st.handovers(callee), func(h handover) bool {
			return h.abroad && target >= 0 && valueOf(cc.Args[h.target]) == fn.Params[target]
		}) {
			return false
		}
		return !waitFree[obj.Pkg().Path()] || slices.ContainsFunc(cc.Args, func(a ssa.Value) bool {
			switch t := a.Type().Underlying().(type) {
			case *types.Chan, *types.Signature:
				return true
			case *types.Interface:
				return t.NumMethods() > 0
			}
			return false
		})
	}
	return false
}

// waitFree are the packages of the standard library whose functions do not wait for anything but what they are
// given.
var waitFree = map[string]bool{
	"bytes": true, "cmp": true, "errors": true, "fmt": true, "maps": true, "math": true, "math/bits": true, "math/rand": true,
	"math/rand/v2": true, "path": true, "path/filepath": true, "slices": true, "sort": true, "strconv": true, "strings": true,
	"time": true, "unicode": true, "unicode/utf8": true, "log": true,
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
		waits = st.mayWait(ins, fn, -1)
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
