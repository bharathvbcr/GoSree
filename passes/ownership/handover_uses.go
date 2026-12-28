package ownership

import (
	"go/constant"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// How checkHandover goes from a call to the uses after it. All that is asked for each call is linear in the size of the
// function; what only depends on the function is kept (flowOf).

// sameLoads are loads of what a value was loaded from, and the values that the address of that is made of.
type sameLoads struct {
	loads []ssa.Value
	from  map[ssa.Value]bool
}

// placeOf is what a load reads: what is at path from root.
type placeOf struct {
	root ssa.Value
	path string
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
	flow := st.handoverFlowOf(call.Parent())
	what := placeOf{root, path}
	if places := flow.placesOf(st); places.count[what] < 2 {
		return out
	}
	// clean are the blocks that are reached with nothing set, and set are those that are reached after something was:
	// what is in both does not count.
	n := len(flow.fn.Blocks)
	clean, set := make([]bool, n), make([]bool, n)
	var cleanTodo, setTodo []*ssa.BasicBlock
	var loads []*ssa.UnOp
	scan := func(b *ssa.BasicBlock, from int) {
		for _, ins := range b.Instrs[from:] {
			if ins != ssa.Instruction(call) && st.maySet(ins, v.Type()) {
				setTodo = append(setTodo, b.Succs...)
				return
			}
			if l, ok := ins.(*ssa.UnOp); ok && l != load && flow.places.of[l] == what {
				loads = append(loads, l)
			}
		}
		cleanTodo = append(cleanTodo, b.Succs...)
	}
	scan(call.Block(), ssautil.IndexIn(call)+1)
	for len(cleanTodo) > 0 {
		b := cleanTodo[len(cleanTodo)-1]
		cleanTodo = cleanTodo[:len(cleanTodo)-1]
		if !clean[b.Index] {
			clean[b.Index] = true
			scan(b, 0)
		}
	}
	for len(setTodo) > 0 {
		b := setTodo[len(setTodo)-1]
		setTodo = setTodo[:len(setTodo)-1]
		if !set[b.Index] {
			set[b.Index] = true
			setTodo = append(setTodo, b.Succs...)
		}
	}
	for _, l := range loads {
		if !set[l.Block().Index] {
			out.loads = append(out.loads, l)
		}
	}
	if len(out.loads) > 0 {
		out.from = map[ssa.Value]bool{root: true}
	}
	return out
}

// maySet reports whether ins may set a variable of type t that others know of.
func (st *state) maySet(ins ssa.Instruction, t types.Type) bool {
	switch x := ins.(type) {
	case *ssa.Store:
		switch x.Val.Type().Underlying().(type) {
		case *types.Struct, *types.Array: // it may have such a field
			return true
		}
		return types.Identical(x.Val.Type(), t)
	case *ssa.Call:
		return !st.setsNothing(&x.Call)
	case *ssa.RunDefers:
		return true
	}
	return false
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

// handoverFlow is what usesAfter and conditionOn know of a function.
type handoverFlow struct {
	fn    *ssa.Function
	loops []*flowLoop
	// in are the loops that a block is in, by its index.
	in     [][]*flowLoop
	places *loadPlaces
	conds  map[*ssa.BasicBlock]*condition
}

// flowLoop is a loop: the blocks from where its head is reached again.
type flowLoop struct {
	head         *ssa.BasicBlock
	blocks       []bool
	asked, waits bool
}

func (st *state) handoverFlowOf(fn *ssa.Function) *handoverFlow {
	if f := st.handoverFlows[fn]; f != nil {
		return f
	}
	f := &handoverFlow{fn: fn, in: make([][]*flowLoop, len(fn.Blocks)), conds: map[*ssa.BasicBlock]*condition{}}
	for _, head := range fn.Blocks {
		var back []*ssa.BasicBlock
		for _, p := range head.Preds {
			if head.Dominates(p) {
				back = append(back, p)
			}
		}
		if len(back) == 0 {
			continue
		}
		l := &flowLoop{head: head, blocks: blocksTo(fn, back, head)}
		l.blocks[head.Index] = true
		f.loops = append(f.loops, l)
		for i, in := range l.blocks {
			if in {
				f.in[i] = append(f.in[i], l)
			}
		}
	}
	if st.handoverFlows == nil {
		st.handoverFlows = map[*ssa.Function]*handoverFlow{}
	}
	st.handoverFlows[fn] = f
	return f
}

// loadPlaces says what the loads of a function read, and how many read the same.
type loadPlaces struct {
	of    map[*ssa.UnOp]placeOf
	count map[placeOf]int
}

func (f *handoverFlow) placesOf(st *state) *loadPlaces {
	if f.places == nil {
		f.places = &loadPlaces{map[*ssa.UnOp]placeOf{}, map[placeOf]int{}}
		ssautil.ForEachInstr(f.fn, func(ins ssa.Instruction) {
			if l, ok := ins.(*ssa.UnOp); ok && l.Op == token.MUL {
				if root, path := st.rootAndPath(l.X); path != "" {
					at := placeOf{root, path}
					f.places.of[l] = at
					f.places.count[at]++
				}
			}
		})
	}
	return f.places
}

// mayWaitIn reports whether something in l may wait.
func (st *state) mayWaitIn(f *handoverFlow, l *flowLoop) bool {
	if !l.asked {
		l.asked = true
		l.waits = slices.ContainsFunc(f.fn.Blocks, func(b *ssa.BasicBlock) bool {
			return l.blocks[b.Index] && slices.ContainsFunc(b.Instrs, st.mayWait)
		})
	}
	return l.waits
}

// mayWaitBeside reports whether something in l other than call may wait.
func (st *state) mayWaitBeside(f *handoverFlow, l *flowLoop, call *ssa.Call) bool {
	return slices.ContainsFunc(f.fn.Blocks, func(b *ssa.BasicBlock) bool {
		return l.blocks[b.Index] && slices.ContainsFunc(b.Instrs, func(ins ssa.Instruction) bool { return ins != call && st.mayWait(ins) })
	})
}

// skips reports whether a turn of l may go on to the next without at. One that returns or panics before at does not.
func (f *handoverFlow) skips(l *flowLoop, at *ssa.BasicBlock) bool {
	out := func(b *ssa.BasicBlock) bool { return b == at || !l.blocks[b.Index] }
	for i, in := range blocksFrom(f.fn, []*ssa.BasicBlock{l.head}, out) {
		if b := f.fn.Blocks[i]; in && !out(b) && slices.Contains(b.Succs, l.head) {
			return true
		}
	}
	return false
}

// waitsBetween reports whether the way from b to next leaves a loop that may wait for what call, which is not in it, has
// started, or goes past one: for _, p := range pools { p.Wait() }.
func (st *state) waitsBetween(f *handoverFlow, b, next *ssa.BasicBlock, call *ssa.BasicBlock) bool {
	for _, l := range f.in[b.Index] {
		if !l.blocks[next.Index] && !l.blocks[call.Index] && st.mayWaitIn(f, l) {
			return true
		}
	}
	if len(b.Succs) == 2 && b.Succs[0].Comment == "rangeint.body" && next == b.Succs[1] {
		// A range over an int is a test and then a loop that is executed at least once.
		for _, l := range f.in[b.Succs[0].Index] {
			if l.head == b.Succs[0] && !l.blocks[call.Index] && st.mayWaitIn(f, l) {
				return true
			}
		}
	}
	return false
}

// usesAfter calls visit for the instructions that may be executed after call, up to those for which on is false, and
// until stop is. arg is the argument that call hands over. done says that call has returned no error, which it is at the start if there is none.
//
// Each way there takes one branch at most of which it is not known that it is taken: of two, one may exclude the other,
// as in if b { p.Wait() }; if b { j.N++ }. If the call itself is made under a condition there is no other branch, since
// that may depend on it (conditionOn). The branch on the error of the call is known, and only where that is nil is
// looked at. If where it is not nil goes on to the same place, as in if err == nil { sent = true }, what comes later may
// depend on it, and there is no other branch either.
//
// A loop that may wait is taken to do so (waitsBetween), also one around the call that does not make it in every turn, and so is what is only done if there is something to wait for
// (onlyIfThere).
func (st *state) usesAfter(call *ssa.Call, arg int, done bool, visit func(ins ssa.Instruction, done bool) (on, stop bool)) {
	type at struct {
		b             *ssa.BasicBlock
		done, decided bool
		// until is a branch, and the way ends where its sides meet.
		until *ssa.BasicBlock
	}
	err, _ := errorOf(call)
	flow := st.handoverFlowOf(call.Parent())
	cond := flow.conditionOn(call.Block())
	seen := map[at]bool{}
	todo := []at{{b: call.Block(), done: done, decided: cond.here}}
	from := ssautil.IndexIn(call) + 1
	meet := map[*ssa.BasicBlock][]bool{}
	var turnAsked, turnWaits bool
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
			if v, isNil, notNil := nilSide(branch); err != nil && v == err {
				w.done, to = true, []*ssa.BasicBlock{isNil}
				w.decided = w.decided || flow.meetAfter(call.Block(), w.b, isNil, notNil)
			} else if c, ok := branch.Cond.(*ssa.Const); ok {
				to = to[boolSide(constTrue(c)):][:1]
			} else if w.decided {
				continue
			} else {
				w.decided = true
				if !flow.leavesLoopOf(call.Block(), w.b) && st.onlyIfThere(branch.Cond, call, arg) {
					w.until = w.b
					if meet[w.b] == nil {
						meet[w.b] = st.waitUntil(flow, w.b)
					}
				}
			}
		}
		for _, b := range slices.Backward(to) {
			if l := cond.turn; l != nil && l.blocks[w.b.Index] && !l.blocks[b.Index] && (w.b == l.head || w.b.Comment == "rangeint.loop") {
				if !turnAsked {
					turnAsked, turnWaits = true, flow.skips(l, call.Block()) && st.mayWaitBeside(flow, l, call)
				}
				if turnWaits {
					continue // it was handed over in one turn, and waited for in another
				}
			}
			if w.until != nil && meet[w.until][b.Index] || st.waitsBetween(flow, w.b, b, call.Block()) {
				continue
			}
			if l := cond.turn; l != nil && b == l.head && !strings.HasSuffix(b.Comment, ".loop") || l != nil && w.b == l.head && l.blocks[b.Index] {
				continue // not another turn
			}
			if n := (at{b, w.done, w.decided, w.until}); !seen[n] {
				seen[n] = true
				todo = append(todo, n)
			}
		}
	}
}

// onlyIfThere reports whether cond asks if there is something that can be waited for: whether something is nil that is no
// error, such as the pool or a channel that call returned, whether an argument of call has another method,
// whether one other than arg is in the map that it was found in, or whether the slice or map that one is an element of is empty.
func (st *state) onlyIfThere(cond ssa.Value, call *ssa.Call, arg int) bool {
	from := func(v ssa.Value) ssa.Value {
		for {
			switch x := v.(type) {
			case *ssa.MakeInterface:
				v = x.X
			case *ssa.ChangeInterface:
				v = x.X
			case *ssa.TypeAssert:
				v = x.X
			case *ssa.Extract:
				v = x.Tuple
			default:
				return st.valueOf(v)
			}
		}
	}
	others := slices.Delete(slices.Clone(call.Call.Args), arg, arg+1)
	in := func(args []ssa.Value, v ssa.Value) bool {
		v = from(v)
		return slices.ContainsFunc(args, func(a ssa.Value) bool {
			a = from(a)
			if a == v {
				return true
			}
			if x, ok := a.(*ssa.Lookup); ok { // m["a"]
				if y, ok := v.(*ssa.Lookup); ok && st.valueOf(x.X) == st.valueOf(y.X) && sameKey(x.Index, y.Index) {
					return true
				}
			}
			if x, ok := a.(*ssa.UnOp); ok && x.Op == token.MUL { // s.p
				if y, ok := v.(*ssa.UnOp); ok && y.Op == token.MUL {
					root, path := st.rootAndPath(x.X)
					if other, at := st.rootAndPath(y.X); path != "" && root == other && path == at {
						return true
					}
				}
			}
			if l, ok := a.(*ssa.UnOp); ok && l.Op == token.MUL {
				a = l.X
			}
			switch x := a.(type) {
			case *ssa.IndexAddr:
				return st.valueOf(x.X) == v
			case *ssa.Lookup:
				return st.valueOf(x.X) == v
			}
			return false
		})
	}
	same := func(v ssa.Value) bool { return in(others, v) }
	switch x := cond.(type) {
	case *ssa.Extract:
		switch t := x.Tuple.(type) { // not what a call returns next to the pool
		case *ssa.TypeAssert:
			return same(t) || types.IsInterface(t.AssertedType) && in(call.Call.Args, t) // the job may have a Wait
		case *ssa.Lookup:
			return same(t)
		}
	case *ssa.BinOp:
		for _, v := range []ssa.Value{x.X, x.Y} {
			if isNilCheck(x, v) && (same(v) || neverNil(st.valueOf(v)) || !mayBeError(v.Type())) {
				return true
			}
			if c, ok := v.(*ssa.Call); ok {
				if b, ok := c.Call.Value.(*ssa.Builtin); ok && b.Name() == "len" && in(call.Call.Args, c.Call.Args[0]) {
					return true
				}
			}
		}
	}
	return false
}

func sameKey(a, b ssa.Value) bool {
	x, ok := a.(*ssa.Const)
	y, also := b.(*ssa.Const)
	return a == b || ok && also && x.Value != nil && y.Value != nil && constant.Compare(x.Value, token.EQL, y.Value)
}

// neverNil reports whether v is a function value or an address made here.
func neverNil(v ssa.Value) bool {
	switch v.(type) {
	case *ssa.MakeClosure, *ssa.Function, *ssa.FieldAddr, *ssa.IndexAddr, *ssa.Alloc:
		return true
	}
	return false
}

// waitUntil returns the blocks where the sides of the branch at the end of b have met, if one of them may wait before.
func (st *state) waitUntil(f *handoverFlow, b *ssa.BasicBlock) []bool {
	n := len(f.fn.Blocks)
	turn := func(x *ssa.BasicBlock) bool { return x == b || turnsAt(x, b) } // in another turn every block is reached
	one, other := blocksFrom(f.fn, b.Succs[:1], turn), blocksFrom(f.fn, b.Succs[1:], turn)
	both, waits := make([]bool, n), false
	for i, x := range f.fn.Blocks {
		both[i] = one[i] && other[i]
		waits = waits || one[i] != other[i] && slices.ContainsFunc(x.Instrs, st.mayWait)
	}
	if !waits {
		return make([]bool, n)
	}
	return both
}

// meetAfter reports whether what is executed from side on is also reached from other, not only by the call or by the head
// of a loop around both, which has a condition of its own.
func (f *handoverFlow) meetAfter(call, branch, side, other *ssa.BasicBlock) bool {
	head := func(b *ssa.BasicBlock) bool { return b == call || turnsAt(b, branch) }
	one, two := blocksFrom(f.fn, []*ssa.BasicBlock{side}, head), blocksFrom(f.fn, []*ssa.BasicBlock{other}, func(b *ssa.BasicBlock) bool { return b == call })
	for i, b := range f.fn.Blocks {
		if one[i] && two[i] && !head(b) {
			return true
		}
	}
	return false
}

// turnsAt reports whether b is executed before d in each turn of a loop around it, or is where a range over an int goes on
// to the next.
func turnsAt(b, d *ssa.BasicBlock) bool { return b.Dominates(d) || b.Comment == "rangeint.loop" }

// condition is what conditionOn knows of the branches before a block from which it can be missed.
type condition struct {
	// here: after one of them what is executed after the block can be reached without it, and a condition later on may
	// exclude the block. If so nothing else is said.
	here bool
	// turn is the innermost loop around the block and a branch from where that is reached only by the same branch: in
	// another turn of it, its state may exclude the block, as in
	// for { switch state { case 0: call; state = 1; case 1: ... } }.
	turn *flowLoop
}

// conditionOn looks at the branches before at from which it can be missed.
//
// Not among them are the condition of a loop around at, which only ends that, and a branch whose other side returns. Nor
// is here true where the two meet only at the head of a loop around both, as after a continue: that has a condition of
// its own, which counts as the one branch (usesAfter).
func (f *handoverFlow) conditionOn(at *ssa.BasicBlock) *condition {
	if c := f.conds[at]; c != nil {
		return c
	}
	c := &condition{}
	f.conds[at] = c
	after := blocksFrom(f.fn, at.Succs, nil)
	missedAfter := blocksTo(f.fn, f.listed(after), at)
	// direct are the blocks from where one is reached that is executed after at without another turn of a loop around at
	// and the first such branch. A turn takes a branch of its own, so for the branches further up that is enough too.
	var direct []bool
	for d := at.Idom(); d != nil; d = d.Idom() {
		branch, ok := lastInstr(d).(*ssa.If)
		if !ok || d.Succs[0] == d.Succs[1] || d.Succs[0].Comment == "rangeint.body" {
			continue
		}
		if _, ok := branch.Cond.(*ssa.Const); ok {
			continue
		}
		missed := func(in []bool) bool {
			return slices.ContainsFunc(d.Succs, func(s *ssa.BasicBlock) bool {
				return s != at && in[s.Index] && !f.endsLoop(d, s, at)
			})
		}
		if !missed(missedAfter) {
			continue
		}
		if direct == nil {
			reached := blocksFrom(f.fn, at.Succs, func(b *ssa.BasicBlock) bool { return turnsAt(b, d) })
			for i, b := range f.fn.Blocks {
				reached[i] = reached[i] && !turnsAt(b, d)
			}
			direct = blocksTo(f.fn, f.listed(reached), at)
		}
		if missed(direct) {
			c.here = true
			return c
		}
		for _, l := range f.in[at.Index] {
			if l.blocks[d.Index] && (c.turn == nil || c.turn.blocks[l.head.Index]) {
				c.turn = l
			}
		}
	}
	return c
}

// endsLoop reports whether d is the condition of a loop around at, and s is where that has ended.
func (f *handoverFlow) endsLoop(d, s, at *ssa.BasicBlock) bool {
	return strings.HasSuffix(d.Comment, ".loop") && strings.HasSuffix(s.Comment, ".done") && slices.ContainsFunc(f.in[at.Index], func(l *flowLoop) bool {
		return l.head == d && !l.blocks[s.Index]
	})
}

// leavesLoopOf reports whether a loop around at may end at the branch b.
func (f *handoverFlow) leavesLoopOf(at, b *ssa.BasicBlock) bool {
	return slices.ContainsFunc(f.in[b.Index], func(l *flowLoop) bool {
		return l.blocks[at.Index] && !(l.blocks[b.Succs[0].Index] && l.blocks[b.Succs[1].Index])
	})
}

func (f *handoverFlow) listed(in []bool) (out []*ssa.BasicBlock) {
	for i, b := range f.fn.Blocks {
		if in[i] {
			out = append(out, b)
		}
	}
	return out
}

// blocksFrom returns the blocks of fn that can be reached from those of from, and those, without going on from one for
// which end is true.
func blocksFrom(fn *ssa.Function, from []*ssa.BasicBlock, end func(*ssa.BasicBlock) bool) []bool {
	seen := make([]bool, len(fn.Blocks))
	for todo := slices.Clone(from); len(todo) > 0; {
		b := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		if seen[b.Index] {
			continue
		}
		seen[b.Index] = true
		if end == nil || !end(b) {
			todo = append(todo, b.Succs...)
		}
	}
	return seen
}

// blocksTo returns the blocks of fn from where one of to can be reached without without, and those.
func blocksTo(fn *ssa.Function, to []*ssa.BasicBlock, without *ssa.BasicBlock) []bool {
	seen := make([]bool, len(fn.Blocks))
	for todo := slices.Clone(to); len(todo) > 0; {
		b := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		if b == without || seen[b.Index] {
			continue
		}
		seen[b.Index] = true
		todo = append(todo, b.Preds...)
	}
	return seen
}
