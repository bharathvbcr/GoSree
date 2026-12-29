package ownership

import (
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// A function that several goroutines run at the same time does the same in each, but for its parameters. picked finds
// what may be something else in each run of a function: the values made of the parameters, of a package variable or of
// what a run writes, and the blocks that not every run comes to. No guess is made about which way a branch goes. What is
// left is done by all the goroutines, to the same memory.
//
// Memory that a run writes is told apart by its type. That a call only reads what is shared is not asked: if it reads
// what another run writes, the two race on that already.

// maxPickedSteps bounds the instructions and blocks that one search reads. Past it every run is taken to do something else.
const maxPickedSteps = 100000

// maxPickedSearches bounds how often one function is searched in a package, each time with other parameters that differ.
// Past it every run is taken to do something else.
const maxPickedSearches = 32

type picked struct {
	st   *state
	g    *graph
	made map[ssa.Value]bool // results that are new for each run, and hold the same in all

	vals   map[ssa.Value]bool
	chosen map[*ssa.If]bool
	// maybe are the blocks that not every run comes to, or not equally often, and decided those of them that a run may
	// never come to. In a block of joins, the runs may come from different sides.
	maybe, decided, joins map[*ssa.BasicBlock]bool
	cells                 map[*ssa.Alloc]bool // variables that nothing else leads to
	memory                []memory
	maps                  []types.Type        // whose entries differ
	behindTypes           map[types.Type]bool // rememberBehind was asked for a pointer to it
	anyMemory             bool
	all                   bool
	recovers              bool // a run that panics may end alone

	changed bool
	steps   int
	cellOf  map[ssa.Value]*ssa.Alloc // caches cell, by source
}

// newPicked returns what differs between runs of g's function, if the parameters by do, and with other all memory. With
// recovers something around the function may recover from a panic in it.
func (st *state) newPicked(g *graph, by []rune, made map[ssa.Value]bool, other, recovers bool) *picked {
	p := &picked{
		st: st, g: g, made: made, anyMemory: other, recovers: recovers || slices.ContainsFunc(g.funcs(), recoversIn),
		vals: map[ssa.Value]bool{}, chosen: map[*ssa.If]bool{}, cells: map[*ssa.Alloc]bool{}, behindTypes: map[types.Type]bool{},
		maybe: map[*ssa.BasicBlock]bool{}, decided: map[*ssa.BasicBlock]bool{}, joins: map[*ssa.BasicBlock]bool{},
	}
	for _, i := range by {
		p.vals[g.fn.Params[i]] = true
	}
	for p.changed = true; p.changed && !p.all; {
		p.changed = false
		for _, fn := range g.funcs() {
			p.enter(fn)
			ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
				if p.steps++; p.steps > maxPickedSteps {
					p.all = true
				}
				if !p.all {
					p.visit(ins)
				}
			})
		}
	}
	return p
}

// add puts k in m.
func add[K comparable](p *picked, m map[K]bool, k K) {
	if !m[k] {
		m[k], p.changed = true, true
	}
}

// enter takes over what is known of the call of a literal that is part of the function.
func (p *picked) enter(fn *ssa.Function) {
	site := p.g.inlineCallee[fn]
	if site == nil {
		return
	}
	if site.isRange {
		p.all = true // how often an iterator calls the body of the loop is not looked at
		return
	}
	for _, b := range fn.Blocks {
		if p.maybe[site.call.Block()] {
			add(p, p.maybe, b)
		}
		if p.decided[site.call.Block()] {
			add(p, p.decided, b)
		}
	}
	for _, fv := range fn.FreeVars {
		if p.vals[p.g.inlinedBindings[fv]] {
			add(p, p.vals, ssa.Value(fv))
		}
	}
	for _, x := range fn.Params {
		if p.vals[p.g.inlinedArgs[x]] {
			add(p, p.vals, ssa.Value(x))
		}
	}
}

func (p *picked) visit(ins ssa.Instruction) {
	if p.recovers && p.panics(ins) {
		p.all = true // the runs that go on are not known
		return
	}
	differs := p.maybe[ins.Block()] || slices.ContainsFunc(ins.Operands(nil), func(op *ssa.Value) bool { return p.vals[*op] })
	switch x := ins.(type) {
	case *ssa.If:
		if p.vals[x.Cond] && !p.chosen[x] {
			add(p, p.chosen, x)
			p.branch(x.Block())
		}
	case *ssa.Return:
		if site := p.g.inlineCallee[x.Parent()]; site != nil && differs {
			add(p, p.vals, ssa.Value(site.call))
		}
	case *ssa.Store:
		p.writes(x.Addr, differs, func() { p.remember(memoryAt(x.Addr)) })
	case *ssa.MapUpdate:
		p.writes(x.Map, differs, func() { p.rememberMap(x.Map.Type()) })
	case *ssa.Phi:
		differs = differs || p.joins[x.Block()]
	case *ssa.UnOp:
		differs = differs || x.Op == token.MUL && p.readsOther(x.X)
	case *ssa.Lookup:
		differs = differs || p.entriesDiffer(x.X)
	case *ssa.Range:
		differs = differs || p.entriesDiffer(x.X)
	case *ssa.MakeClosure:
		differs = differs || slices.ContainsFunc(x.Bindings, p.leadsToOther)
	case ssa.CallInstruction:
		if p.g.inlineSites[ins] == nil {
			differs = p.call(x, differs)
		}
	}
	if v, ok := ins.(ssa.Value); ok && differs {
		add(p, p.vals, v)
	}
}

// branch marks what the branch at the end of b decides, where not all runs go the same way.
func (p *picked) branch(b *ssa.BasicBlock) {
	always := passedAlways(b)
	from := blocksAfter(b)
	p.steps += len(b.Parent().Blocks)
	for next := range from {
		if i := slices.Index(always, next); i > 0 {
			// Each run comes to next, but not all from the same side.
			sides := 0
			for _, pred := range next.Preds {
				if (pred == b || from[pred]) && (next.Dominates(b) || !next.Dominates(pred)) {
					sides++
				}
			}
			if sides > 1 {
				add(p, p.joins, next)
			}
			continue
		}
		add(p, p.maybe, next)
		if !next.Dominates(b) { // else it was there before
			add(p, p.decided, next)
		}
	}
}

// blocksAfter returns the blocks that may run after b.
func blocksAfter(b *ssa.BasicBlock) map[*ssa.BasicBlock]bool {
	seen := map[*ssa.BasicBlock]bool{}
	for next := slices.Clone(b.Succs); len(next) > 0; {
		s := next[len(next)-1]
		if next = next[:len(next)-1]; !seen[s] {
			seen[s] = true
			next = append(next, s.Succs...)
		}
	}
	return seen
}

// passedAlways returns b and the blocks that every way from there to an end of the function comes through, in that order.
// A panic is an end, and so is a loop that nothing leaves.
func passedAlways(b *ssa.BasicBlock) []*ssa.BasicBlock {
	leaves := map[*ssa.BasicBlock]bool{} // an end comes after it
	var next []*ssa.BasicBlock
	for _, x := range b.Parent().Blocks {
		if len(x.Succs) == 0 {
			next = append(next, x)
		}
	}
	for len(next) > 0 {
		x := next[len(next)-1]
		if next = next[:len(next)-1]; !leaves[x] {
			leaves[x] = true
			next = append(next, x.Preds...)
		}
	}
	isEnd := func(x *ssa.BasicBlock) bool { return len(x.Succs) == 0 || !leaves[x] }
	// One way to an end. Only what is on it can be on all.
	from := map[*ssa.BasicBlock]*ssa.BasicBlock{b: nil}
	end := b
	for queue := []*ssa.BasicBlock{b}; !isEnd(end); {
		end, queue = queue[0], queue[1:]
		for _, s := range end.Succs {
			if _, seen := from[s]; !seen {
				from[s] = end
				queue = append(queue, s)
			}
		}
	}
	var way []*ssa.BasicBlock
	for x := end; x != nil; x = from[x] {
		way = append(way, x)
	}
	slices.Reverse(way)
	at := map[*ssa.BasicBlock]int{}
	for i, x := range way {
		at[x] = i
	}
	// far is the last of way that is reached by a way round what comes before it.
	var always []*ssa.BasicBlock
	far := 0
	seen := map[*ssa.BasicBlock]bool{}
	for i, x := range way {
		if far <= i {
			always = append(always, x)
		}
		for next := slices.Clone(x.Succs); len(next) > 0; {
			s := next[len(next)-1]
			next = next[:len(next)-1]
			if k, on := at[s]; on {
				far = max(far, k)
			} else if !seen[s] {
				seen[s] = true
				if isEnd(s) {
					far = len(way)
				}
				next = append(next, s.Succs...)
			}
		}
	}
	return always
}

// source returns what the address or the value v is a part of, as far as that is in sight.
func (g *graph) source(v ssa.Value) ssa.Value {
	for {
		var next ssa.Value
		switch x := v.(type) {
		case *ssa.FieldAddr:
			next = x.X
		case *ssa.IndexAddr:
			next = x.X
		case *ssa.Slice:
			next = x.X
		case *ssa.ChangeType:
			next = x.X
		case *ssa.MakeInterface:
			next = x.X
		case *ssa.FreeVar:
			next = g.inlinedBindings[x]
		case *ssa.Parameter:
			next = g.inlinedArgs[x]
		}
		if next == nil {
			return v
		}
		v = next
	}
}

// cell returns the variable that addr is in, if nothing leads to that but the function and its literals.
func (p *picked) cell(addr ssa.Value) *ssa.Alloc {
	src := p.g.source(addr)
	return remember(&p.cellOf, src, func() *ssa.Alloc {
		a, _ := src.(*ssa.Alloc)
		if fv, captured := src.(*ssa.FreeVar); captured {
			a = cellOfFreeVar(fv)
		}
		if a == nil {
			return nil
		}
		if uses := p.st.usesOfLocal(a); !uses.known || uses.kept || uses.returned {
			return nil
		}
		return a
	})
}

// writes is for a write to what addr leads to: remember says that it differs. A run may write what it made itself, if
// each does the same.
func (p *picked) writes(addr ssa.Value, differs bool, remember func()) {
	src := p.g.source(addr)
	switch src.(type) {
	case *ssa.Alloc, *ssa.MakeSlice, *ssa.MakeMap:
		if !differs {
			return
		}
	}
	if p.made[src] && !differs {
		return
	}
	if a := p.cell(addr); a != nil {
		add(p, p.cells, a)
		return
	}
	remember()
}

func (p *picked) remember(m memory) {
	if !slices.ContainsFunc(p.memory, func(o memory) bool {
		return o.in == m.in && o.field == m.field && o.element == m.element && types.Identical(o.t, m.t)
	}) {
		p.memory, p.changed = append(p.memory, m), true
	}
}

// rememberBehind is remember for all memory that a value of type t may lead to.
func (p *picked) rememberBehind(t types.Type) {
	parts := []types.Type{t}
	if results, ok := t.(*types.Tuple); ok {
		parts = nil
		for v := range results.Variables() {
			parts = append(parts, v.Type())
		}
	}
	for _, t := range parts {
		if to, ok := t.Underlying().(*types.Pointer); ok {
			if p.behindTypes[to.Elem()] {
				continue
			}
			p.behindTypes[to.Elem()] = true
		}
		out, known := behind(t, true, nil, map[types.Type]bool{})
		if !known {
			if !p.anyMemory {
				p.anyMemory, p.changed = true, true
			}
			return
		}
		for _, m := range out {
			p.remember(m)
		}
	}
}

func (p *picked) rememberMap(t types.Type) {
	if !slices.ContainsFunc(p.maps, func(o types.Type) bool { return types.Identical(o.Underlying(), t.Underlying()) }) {
		p.maps, p.changed = append(p.maps, t), true
	}
}

// memoryAt returns what is known of the memory that addr points to.
func memoryAt(addr ssa.Value) memory {
	m := memory{t: pointedTo(addr.Type())}
	switch x := addr.(type) {
	case *ssa.FieldAddr:
		m.in, _ = pointedTo(x.X.Type()).Underlying().(*types.Struct)
		m.field = x.Field
	case *ssa.IndexAddr:
		_, m.element = x.X.Type().Underlying().(*types.Slice)
	}
	return m
}

// readsOther reports whether what is read at addr may differ.
func (p *picked) readsOther(addr ssa.Value) bool {
	if _, global := p.g.source(addr).(*ssa.Global); global {
		return true
	}
	if a := p.cell(addr); a != nil {
		return p.cells[a]
	}
	m := memoryAt(addr)
	return p.anyMemory || slices.ContainsFunc(p.memory, func(o memory) bool { return !m.apartFrom(o) })
}

func (p *picked) entriesDiffer(m ssa.Value) bool {
	_, isMap := m.Type().Underlying().(*types.Map)
	return isMap && (p.anyMemory || slices.ContainsFunc(p.maps, func(t types.Type) bool { return types.Identical(t.Underlying(), m.Type().Underlying()) }))
}

// writesMemory reports whether memory may differ that more than one variable of the function leads to.
func (p *picked) writesMemory() bool { return p.anyMemory || len(p.memory)+len(p.maps) > 0 }

// other reports whether v, or the variable that it points to, may differ.
func (p *picked) other(v ssa.Value) bool {
	switch v.(type) {
	case *ssa.Const, *ssa.Function, *ssa.Builtin:
		return false
	}
	return p.vals[v] || p.cells[p.cell(v)]
}

// leadsToOther reports whether v, or memory that it leads to, may differ.
func (p *picked) leadsToOther(v ssa.Value) bool {
	switch v.(type) {
	case *ssa.Const, *ssa.Function, *ssa.Builtin:
		return false
	}
	if _, global := p.g.source(v).(*ssa.Global); global {
		return true
	}
	return p.other(v) || p.writesMemory() && !p.st.cls.Shareable(v.Type())
}

// sizeDiffers reports whether ins is a copy, an append or a clear that may write no element in some of the runs, or not
// as many as in others.
func (p *picked) sizeDiffers(ins ssa.Instruction) bool {
	call, ok := ins.(ssa.CallInstruction)
	if !ok {
		return false
	}
	b, ok := call.Common().Value.(*ssa.Builtin)
	return ok && slices.Contains([]string{"copy", "append", "clear"}, b.Name()) &&
		slices.ContainsFunc(call.Common().Args, func(a ssa.Value) bool { return p.vals[a] })
}

// recoversIn reports whether fn defers a function that calls recover.
func recoversIn(fn *ssa.Function) bool {
	found := false
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		d, ok := ins.(*ssa.Defer)
		if !ok || d.Call.StaticCallee() == nil {
			return
		}
		ssautil.ForEachInstr(fillBody(d.Call.StaticCallee()), func(ins ssa.Instruction) {
			if call, ok := ins.(ssa.CallInstruction); ok {
				b, ok := call.Common().Value.(*ssa.Builtin)
				found = found || ok && b.Name() == "recover"
			}
		})
	})
	return found
}

// panics reports whether ins, which is no call, may panic in some of the runs: not each of them comes to it, or it is
// given what differs.
func (p *picked) panics(ins ssa.Instruction) bool {
	may := func(vs ...ssa.Value) bool {
		return slices.ContainsFunc(vs, func(v ssa.Value) bool {
			_, isConst := v.(*ssa.Const)
			return v != nil && !isConst && (p.vals[v] || p.maybe[ins.Block()])
		})
	}
	// deref is may for a pointer, a map or a slice that may be nil.
	deref := func(v ssa.Value) bool {
		switch p.g.source(v).(type) {
		case *ssa.Alloc, *ssa.Global, *ssa.MakeMap, *ssa.MakeSlice:
			return false
		}
		return may(v)
	}
	// compared is may for the key of a map, or what is compared, that may hold a slice, a map or a function.
	compared := func(v ssa.Value) bool { return types.IsInterface(v.Type()) && may(v) }
	switch x := ins.(type) {
	case *ssa.IndexAddr:
		return deref(x.X) || may(x.Index)
	case *ssa.Index:
		return may(x.X, x.Index)
	case *ssa.Lookup:
		_, isMap := x.X.Type().Underlying().(*types.Map)
		return !isMap && may(x.X, x.Index) || compared(x.Index)
	case *ssa.Slice:
		return (x.Low != nil || x.High != nil || x.Max != nil) && may(x.X, x.Low, x.High, x.Max) || deref(x.X)
	case *ssa.SliceToArrayPointer:
		return may(x.X)
	case *ssa.MakeSlice:
		return may(x.Len, x.Cap)
	case *ssa.FieldAddr:
		return deref(x.X)
	case *ssa.UnOp:
		return x.Op == token.MUL && deref(x.X)
	case *ssa.Store:
		return deref(x.Addr)
	case *ssa.MapUpdate:
		return deref(x.Map) || compared(x.Key)
	case *ssa.TypeAssert:
		return !x.CommaOk && may(x.X)
	case *ssa.BinOp:
		switch x.Op {
		case token.QUO, token.REM, token.SHL, token.SHR:
			return may(x.Y)
		case token.EQL, token.NEQ:
			_, isConst := x.Y.(*ssa.Const)
			return !isConst && (compared(x.X) || compared(x.Y))
		}
	}
	return false
}

// panicsIn reports whether a call of callee that differs, in what it is given or in whether it is made, may panic in some
// of the runs.
func (p *picked) panicsIn(ins ssa.CallInstruction, callee *ssa.Function) bool {
	fn := fillBody(callee)
	if len(fn.Blocks) == 0 {
		return !knownSame(callee) || panicsOnSize[callee.Name()]
	}
	if fn.Parent() != nil || p.maybe[ins.Block()] {
		return true
	}
	var by []rune
	for i, a := range ins.Common().Args {
		if p.other(a) {
			by = append(by, rune(i))
		}
	}
	q := p.st.sureAsks().picksOf(p.st, heldAsk{fn: fn, i: -1, by: string(by), other: p.writesMemory(), recovers: true})
	return q == nil || q.all
}

// panicsOnSize are functions of the packages of ordersNothing that panic for some numbers.
var panicsOnSize = map[string]bool{
	"Repeat": true, "Grow": true, "Truncate": true, "FormatInt": true, "FormatUint": true, "AppendInt": true, "AppendUint": true,
	"Div": true, "Div32": true, "Div64": true, "Rem": true, "Rem32": true, "Rem64": true,
}

// call notes what a call, a defer or a go statement may write, and reports whether its result may differ.
func (p *picked) call(ins ssa.CallInstruction, differs bool) bool {
	cc := ins.Common()
	if b, ok := cc.Value.(*ssa.Builtin); ok {
		switch b.Name() {
		case "copy", "append", "clear", "delete":
			to := cc.Args[0]
			p.writes(to, differs, func() {
				if _, isMap := to.Type().Underlying().(*types.Map); isMap {
					p.rememberMap(to.Type())
				} else {
					p.remember(memory{t: elemType(to.Type()), element: true})
				}
			})
		}
		return differs || slices.ContainsFunc(cc.Args, p.entriesDiffer)
	}
	callee := cc.StaticCallee()
	if v, ok := ins.(ssa.Value); ok && p.made[v] {
		if !p.st.mayVary(callee) {
			return differs
		}
		// What it holds of others is the same. The rest may be another in each run.
		p.rememberBehind(v.Type())
		return true
	}
	differs = differs || p.leadsToOther(cc.Value) || slices.ContainsFunc(cc.Args, p.leadsToOther) || p.st.mayVary(callee)
	if differs && callee != nil && (p.st.mayPanic(callee) || p.recovers && p.panicsIn(ins, callee)) {
		p.all = true // which run goes on may depend on that
		return true
	}
	behindArg := func(a ssa.Value) {
		p.writes(a, differs, func() { p.rememberBehind(a.Type()) })
	}
	for k, a := range cc.Args {
		if !p.st.cls.Shareable(a.Type()) && p.st.mayWriteArg(callee, k) {
			behindArg(a)
		}
	}
	if mc, ok := cc.Value.(*ssa.MakeClosure); ok {
		for j, b := range mc.Bindings {
			if p.st.freeEffect(mc.Fn.(*ssa.Function), j, useShared)&effectWrite != 0 {
				behindArg(b)
			}
		}
	}
	return differs
}

// mayWriteArg reports whether a call of callee may write what argument k leads to: it is not proved that it does not.
func (st *state) mayWriteArg(callee *ssa.Function, k int) bool {
	if callee == nil {
		return true
	}
	if obj := ssaFuncObj(callee); obj != nil && obj.Pkg() != nil && ordersNothing[obj.Pkg().Path()] {
		if obj.Pkg().Path() == "fmt" {
			for _, prints := range []string{"Print", "Sprint", "Errorf", "Fprint"} {
				if strings.HasPrefix(obj.Name(), prints) {
					return prints == "Fprint" && k == 0 // the writer
				}
			}
		}
		return st.summary(callee).writes(k)
	}
	return st.paramEffect(callee, k, useShared)&effectWrite != 0
}

// mayPanic reports whether fn has a panic in it, or calls a function that has.
func (st *state) mayPanic(fn *ssa.Function) bool {
	return anywhere(&st.panics, fn, func(ins ssa.Instruction) bool {
		_, panics := ins.(*ssa.Panic)
		return panics
	}, func(*ssa.Function) bool { return false })
}

// mayVary reports whether fn may return something else at each call though it is given the same: it is not known to use
// no package variable, and to call only functions that use none.
func (st *state) mayVary(fn *ssa.Function) bool {
	if fn == nil {
		return true
	}
	return anywhere(&st.varies, fn, func(ins ssa.Instruction) bool {
		if slices.ContainsFunc(ins.Operands(nil), func(op *ssa.Value) bool { _, global := (*op).(*ssa.Global); return global }) {
			return true
		}
		switch x := ins.(type) {
		case *ssa.Select:
			return true
		case *ssa.UnOp:
			return x.Op == token.ARROW
		case ssa.CallInstruction:
			_, builtin := x.Common().Value.(*ssa.Builtin)
			return !builtin && x.Common().StaticCallee() == nil
		}
		return false
	}, func(fn *ssa.Function) bool {
		var f FuncFact
		if obj := ssaFuncObj(fn); obj != nil && obj.Pkg() != nil && obj.Pkg() != st.pass.Pkg && st.pass.ImportObjectFact(obj, &f) && len(f.Held) > 0 {
			return f.Varies
		}
		return !knownSame(fn)
	})
}

// knownSame reports whether fn, whose body is not in sight, is known to return the same whenever it is given the same.
func knownSame(fn *ssa.Function) bool {
	obj := ssaFuncObj(fn)
	if obj == nil || obj.Pkg() == nil {
		return false
	}
	switch pkg := obj.Pkg().Path(); pkg {
	case "sync":
		return slices.Contains([]string{"Lock", "Unlock", "RLock", "RUnlock"}, obj.Name())
	case "time":
		return !slices.Contains([]string{"Now", "Since", "Until", "After", "AfterFunc", "Tick", "NewTicker", "NewTimer"}, obj.Name())
	case "fmt":
		return !strings.HasPrefix(obj.Name(), "Scan")
	case "slices":
		return true
	default:
		return ordersNothing[pkg] || obj.FullName() == "maps.Clone" || obj.FullName() == "maps.Copy"
	}
}

// anywhere reports whether hit holds for an instruction of fn or of a function that it calls, or unseen for one of those
// whose body is not in sight. known has the answers.
func anywhere(known *map[*ssa.Function]bool, fn *ssa.Function, hit func(ssa.Instruction) bool, unseen func(*ssa.Function) bool) bool {
	if *known == nil {
		*known = map[*ssa.Function]bool{}
	}
	// Functions that call each other in a circle have one answer. open are those that wait for the first of their circle.
	var open []*ssa.Function
	at := map[*ssa.Function]int{}
	var in func(fn *ssa.Function) (found bool, first int) // the first in open that it leads to
	in = func(fn *ssa.Function) (bool, int) {
		fn = fillBody(fn)
		if found, ok := (*known)[fn]; ok {
			return found, len(open)
		}
		if i, ok := at[fn]; ok {
			return false, i
		}
		start := len(open)
		at[fn], open = start, append(open, fn)
		found, first := len(fn.Blocks) == 0 && unseen(fn), start
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			found = found || hit(ins)
			if call, ok := ins.(ssa.CallInstruction); ok && !found && call.Common().StaticCallee() != nil {
				hits, i := in(call.Common().StaticCallee())
				found, first = hits, min(first, i)
			}
		})
		if found || first == start {
			for _, fn := range open[start:] {
				(*known)[fn] = found
			}
			open = open[:start]
		}
		return found, first
	}
	found, _ := in(fn)
	return found
}
