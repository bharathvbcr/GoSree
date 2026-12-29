package ownership

import (
	"go/constant"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/kinds"
)

// The second question about a //gosree:frozen constructor, asked where returnsAlone gives up: whether anybody else can have
// what it returns, though that went through a variable of the constructor that others fill, as in
//
//	p := &parser{}
//	p.run()
//	return &T{Err: p.err}
//
// It has nothing to do with the alias graph. Each value that leads to memory (leadsBy) of the constructor, and of every
// function that a call of it may run, has a place. What is stored in a variable, sent, returned or handed over is at the same
// place from then on as where it gets to, whenever that is done and whoever does it (join). One place is for all that others
// have: package variables, what the constructor was given, what is panicked, what a goroutine gets, and whatever gets to
// code that is not seen or comes from there. If what is returned does not lead to that place, nobody else has it.
//
// So there is no order, and nothing is asked about one function alone: a helper that keeps one error of two may keep both.
// Each step may only join too much. An instruction that has no step, or a value that has no place on one side only, joins what
// it has with the outside place.
//
// The functions of the standard library that have a step of their own are listed by name (library, container). Each step says
// what the source of the function does. A method that such a function calls has its body gone through, for every type that the
// value may be of; where those are not all known, others have what the method is given. For all other functions with no body
// here only the facts count.
type aloneProof struct {
	st      *state
	outside *spot
	vals    map[ssa.Value]*spot
	results map[resultOf]*spot
	recvs   map[*types.Func]*spot // the addresses of embedded fields that these methods are called on
	invoked map[invocation]bool   // the calls that invoke has gone through in this round
	printed map[printed]bool      // what prints has gone through in this round
	fns     []*ssa.Function       // whose bodies are gone through
	seen    map[*ssa.Function]bool
	changed bool // since the last round
	settled bool // one round has changed nothing, so all is there that is found: see invoke
	steps   int
	over    bool // there were too many
}

// invocation is a call of a method of the interface value at n. The arguments and the places of the results are those of one
// call of invoke by an instruction, handed on from there, so the lists are told apart by where they are. They are nil if there
// is nothing in them.
type invocation struct {
	n            *spot
	pkg          *types.Package
	name         string
	args         *aloneArg
	outs         **spot
	nargs, nouts int
}

type resultOf struct {
	fn *ssa.Function
	i  int
}

// spot is one or more values, or variables, that may be the same or lead to the same.
type spot struct {
	is *spot // the place that this one was joined with
	// parts are the places that this one leads to: of a struct the fields by their index, and else by a part constant. A part
	// that is not there was never set nor read.
	parts map[int]*spot
	// whole is set for a place that is all of its parts, too.
	whole bool
	// types are those of the values that were put in an interface value of this place. libs is set if there may also be one
	// that errors.New, errors.Join or fmt.Errorf made. Unless this is the outside place there are no others.
	types inOrder[types.Type]
	libs  bool
	fns   inOrder[*ssa.Function] // the functions that a function value of this place may be
}

// inOrder is a set that keeps the order in which things were put in, so that a proof takes the same steps each time.
type inOrder[T comparable] struct {
	list []T
	has  map[T]bool
}

// add puts x in, and reports whether it was not there.
func (s *inOrder[T]) add(x T) bool {
	if s.has[x] {
		return false
	}
	if s.has == nil {
		s.has = map[T]bool{}
	}
	s.has[x], s.list = true, append(s.list, x)
	return true
}

const (
	partVar      = -1 - iota // what a pointer points to, the array of a slice, and what a map or a channel has
	partKey                  // of a map
	partElem                 // of an array, a map or a channel, and of a container of package sync or sync/atomic
	partDyn                  // what is in an interface value
	partCaptured             // the first variable that a literal captured. The next ones follow
)

// maxAloneSteps is how many operands, calls, types and places are gone through for one constructor, and maxAloneStepsAll for
// all of a package. Past that nothing is proved.
const (
	maxAloneSteps    = 600_000
	maxAloneStepsAll = 1_800_000
)

// provedAlone answers the second question for the constructor fn. errs says whether it holds for the errors, and other values of
// an interface type, that fn returns beside the value, too.
func (st *state) provedAlone(fn *ssa.Function) (alone, errs bool) {
	p := &aloneProof{
		st: st, outside: &spot{whole: true},
		vals: map[ssa.Value]*spot{}, results: map[resultOf]*spot{}, recvs: map[*types.Func]*spot{}, seen: map[*ssa.Function]bool{},
	}
	p.enter(fn)
	for _, a := range fn.Params {
		p.leave(p.val(a))
	}
	// What a function value or an interface value may be is found on the way, so all is done again until nothing changes.
	var ops []*ssa.Value
	for p.changed = true; p.changed || !p.settled; {
		p.settled = p.settled || !p.changed
		p.changed, p.invoked, p.printed = false, map[invocation]bool{}, map[printed]bool{}
		for i := 0; i < len(p.fns); i++ {
			for _, b := range p.fns[i].Blocks {
				for _, ins := range b.Instrs {
					ops = ins.Operands(ops[:0])
					if !p.spend(1 + len(ops)) {
						return false, false
					}
					p.instr(ins)
				}
			}
		}
	}
	alone, errs = p.leavesAlone(fn)
	return alone && !p.over, errs
}

// spend counts n steps, and reports whether there may be another one.
func (p *aloneProof) spend(n int) bool {
	p.steps += n
	p.st.aloneSteps += n
	p.over = p.over || p.steps > maxAloneSteps || p.st.aloneSteps > maxAloneStepsAll
	return !p.over
}

// leavesAlone looks at where the results of fn lead, once all is joined: what it returns as its result i is all at one place.
// Two results of one return must not lead to the same place, since the caller does not see that.
func (p *aloneProof) leavesAlone(fn *ssa.Function) (alone, errs bool) {
	errs = true
	results := fn.Signature.Results()
	returned, together := make([]bool, results.Len()), map[[2]int]bool{}
	for _, b := range fn.Blocks {
		ret, ok := lastInstr(b).(*ssa.Return)
		if !ok {
			continue
		}
		var here []int
		for i, r := range ret.Results {
			if p.val(r) == nil || isConst(r) {
				continue
			}
			for _, j := range here {
				together[[2]int{j, i}] = true
			}
			if here = append(here, i); !p.spend(len(here)) {
				return false, false
			}
			returned[i] = true
		}
	}
	by := map[*spot][]int{} // the results that lead there
	for i := range results.Len() {
		if !returned[i] {
			continue
		}
		t, n := results.At(i).Type(), p.result(fn, i)
		reg := map[*spot]bool{}
		for todo := []*spot{n}; len(todo) > 0; {
			n := todo[len(todo)-1]
			if todo = todo[:len(todo)-1]; reg[n] {
				continue
			}
			if reg[n] = true; !p.spend(1 + len(n.parts) + len(by[n])) {
				return false, false
			}
			for _, m := range n.parts {
				todo = append(todo, m.find())
			}
		}
		if reg[p.outside.find()] {
			if !p.st.cls.Shareable(t) {
				return false, false
			}
			errs = false
			delete(reg, p.outside.find())
		}
		if p.leadsBack(t, n) {
			return false, false
		}
		for n := range reg {
			for _, j := range by[n] {
				if together[[2]int{j, i}] {
					return false, false
				}
			}
			by[n] = append(by[n], i)
		}
	}
	return true, errs
}

// leadsBack reports whether the memory of the value of type t at n can be got at in two ways, one of which is what a function
// or a container in it has, or whether an interface value in it leads back to the value. So it is with an error that has a
// pointer to the value, or with one that is in a field and in a sync.Map. Who takes that out may write to it, and where the
// value is used it is not seen that this is the same. For two interface values it is.
func (p *aloneProof) leadsBack(t types.Type, n *spot) bool {
	own, closed := map[*spot]bool{}, map[*spot]bool{} // the memory of the value itself, and what it has of an interface type
	holders := map[*spot]bool{}                       // the functions and the containers
	const walking, without, with = 1, 2, 3            // whether there is a holder in what was seen
	seen := map[printed]int{}
	again, round := false, false // a holder is there twice, or there may be more than one at its place
	var walk func(t types.Type, n *spot, many bool) (holds bool)
	walk = func(t types.Type, n *spot, many bool) (holds bool) {
		if n == nil || !p.spend(1) {
			return false
		}
		n = n.find()
		if isInterface(t) {
			closed[n] = true
			return false
		}
		at := printed{t, n}
		if was := seen[at]; was != 0 {
			again, round = again || was == with, round || was == walking
			return was == with
		}
		u := coreOf(t)
		if _, record := u.(*types.Struct); u == nil || record && hasTypeParam(t) { // may have a container, or be one
			again = again || n.whole || len(n.parts)+len(n.types.list)+len(n.fns.list) > 0
			own[n] = true
			return false
		}
		seen[at] = walking
		defer func() {
			if seen[at] = without; holds {
				seen[at] = with
			}
		}()
		in := func(t types.Type, k int) {
			m := n
			if !n.whole {
				m = n.parts[k]
			}
			holds = walk(t, m, many) || holds
		}
		_, fn := u.(*types.Signature)
		if fn || containerPuts[kinds.QualifiedName(t)] != nil {
			if n.whole || len(n.parts) > 0 {
				again = again || many || n.whole || holders[n]
				holders[n] = true
				return true
			}
			return false
		}
		switch u := u.(type) {
		case *types.Pointer:
			in(u.Elem(), partVar)
		case *types.Slice:
			in(types.NewArray(u.Elem(), 0), partVar)
		case *types.Chan:
			in(types.NewArray(u.Elem(), 0), partVar)
		case *types.Map:
			many = true
			if m := n.part(partVar); !own[m] {
				own[m] = true
				if m.whole {
					return walk(u.Key(), m, many) || walk(u.Elem(), m, many)
				}
				keys := walk(u.Key(), m.parts[partKey], many)
				holds = walk(u.Elem(), m.parts[partElem], many) || keys
			}
		case *types.Struct:
			p.spend(u.NumFields())
			for i := range u.NumFields() {
				in(u.Field(i).Type(), i)
			}
		case *types.Array:
			many = true
			in(u.Elem(), partElem)
		}
		own[n] = true
		return holds
	}
	walk(t, n, false)
	if again || round && len(holders) > 0 {
		return true
	}
	reached := map[*spot]bool{}
	// from goes to all that the places of todo lead to. What another holder had led to is not to be there again.
	from := func(todo ...*spot) (back bool) {
		here := map[*spot]bool{}
		for len(todo) > 0 {
			n := todo[len(todo)-1]
			if todo = todo[:len(todo)-1]; here[n] {
				continue
			}
			if own[n] || reached[n] || !p.spend(1+len(n.parts)) {
				back = true
				continue
			}
			here[n] = true
			for k, m := range n.parts {
				m = m.find()
				back = back || k == partVar && closed[m]
				todo = append(todo, m)
			}
		}
		maps.Copy(reached, here)
		return back
	}
	back := false
	for n := range holders {
		back = from(n) || back
	}
	return from(slices.Collect(maps.Keys(closed))...) || back
}

func (n *spot) find() *spot {
	for n.is != nil {
		if n.is.is != nil {
			n.is = n.is.is
		}
		n = n.is
	}
	return n
}

// part returns part k of n.
func (n *spot) part(k int) *spot {
	if n == nil {
		return nil
	}
	if n = n.find(); n.whole {
		return n
	}
	m := n.parts[k]
	if m == nil {
		if m = new(spot); n.parts == nil {
			n.parts = map[int]*spot{}
		}
		n.parts[k] = m
	}
	return m.find()
}

// join makes one place of a and b, and of each part that both have.
func (p *aloneProof) join(a, b *spot) {
	for todo := [][2]*spot{{a, b}}; len(todo) > 0; {
		a, b := todo[len(todo)-1][0].find(), todo[len(todo)-1][1].find()
		if todo = todo[:len(todo)-1]; a == b {
			continue
		}
		p.changed = true
		if len(a.parts)+len(a.types.list)+len(a.fns.list) < len(b.parts)+len(b.types.list)+len(b.fns.list) {
			a, b = b, a
		}
		b.is, a.libs, a.whole = a, a.libs || b.libs, a.whole || b.whole
		for _, t := range b.types.list {
			a.types.add(t)
		}
		for _, fn := range b.fns.list {
			a.fns.add(fn)
		}
		for _, k := range slices.Sorted(maps.Keys(b.parts)) {
			m := b.parts[k]
			switch was := a.parts[k]; {
			case was != nil:
				todo = append(todo, [2]*spot{was, m})
			case a.whole:
				todo = append(todo, [2]*spot{a, m})
			default:
				if a.parts == nil {
					a.parts = map[int]*spot{}
				}
				a.parts[k] = m
			}
		}
		if a.whole {
			for _, k := range slices.Sorted(maps.Keys(a.parts)) {
				todo = append(todo, [2]*spot{a, a.parts[k]})
			}
			a.parts = nil
		}
		b.parts, b.types, b.fns = nil, inOrder[types.Type]{}, inOrder[*ssa.Function]{}
	}
}

// flow notes that src gets to dst, by an instruction whose two sides are of one type or of types with the same memory. One of
// them has no place if its type leads to none that can be written, as leadsBy has it.
func (p *aloneProof) flow(dst, src *spot) {
	switch {
	case dst != nil && src != nil:
		p.join(dst, src)
	case dst != nil:
		p.leave(dst)
	default:
		p.leave(src)
	}
}

// leave notes that others have, or may have, what is at each of ns.
func (p *aloneProof) leave(ns ...*spot) {
	for _, n := range ns {
		if n != nil {
			p.join(p.outside, n)
		}
	}
}

// leads reports whether a value of type t has a place.
func (p *aloneProof) leads(t types.Type) bool { return p.st.leadsBy(t, useShared) != 0 }

// val returns the place of v, or nil if v leads to no memory that can be written.
func (p *aloneProof) val(v ssa.Value) *spot {
	if n := p.vals[v]; n != nil {
		return n.find()
	}
	if _, tuple := v.Type().(*types.Tuple); !tuple && !p.leads(v.Type()) {
		return nil
	}
	n := new(spot)
	switch x := v.(type) {
	case *ssa.Global:
		n = p.outside
	case *ssa.Function:
		n.fns.add(x)
	}
	p.vals[v] = n
	return n.find()
}

// set is flow for the values of an instruction. A constant, such as nil, has nothing.
func (p *aloneProof) set(dst *spot, src ssa.Value) {
	if _, none := src.(*ssa.Const); !none {
		p.flow(dst, p.val(src))
	}
}

// load notes that v is read from the place from.
func (p *aloneProof) load(v ssa.Value, from *spot) {
	if n := p.val(v); n != nil {
		p.flow(n, from)
	}
}

// enter has the body of fn gone through.
func (p *aloneProof) enter(fn *ssa.Function) {
	if !p.seen[fn] {
		p.seen[fn], p.changed = true, true
		p.fns = append(p.fns, fn)
	}
}

// looksInto returns the value whose parts ins has to do with, if it is only one, and whether these may also be the parts of what
// that points to.
func looksInto(ins ssa.Instruction) (v ssa.Value, deep bool) {
	switch x := ins.(type) {
	case *ssa.FieldAddr:
		return x.X, true
	case *ssa.IndexAddr:
		return x.X, true
	case *ssa.Slice:
		return x.X, true
	case *ssa.SliceToArrayPointer:
		return x.X, true
	case *ssa.Field:
		return x.X, false
	case *ssa.Index:
		return x.X, false
	case *ssa.Lookup:
		return x.X, false
	case *ssa.Range:
		return x.X, false
	case *ssa.UnOp:
		return x.X, false
	case *ssa.Store:
		return x.Addr, false
	case *ssa.MapUpdate:
		return x.Map, false
	case *ssa.Send:
		return x.Chan, false
	}
	return nil, false
}

// coreOf returns the underlying type of t, or for a type parameter that of all types that it may be, and nil if there is no such
// one. A string or a number has no parts, so it does not count beside another type, and the direction of a channel is nothing here.
func coreOf(t types.Type) types.Type {
	var core types.Type
	one := everyTerm(t, func(u types.Type) bool {
		plain := func(t types.Type) bool { b, ok := t.(*types.Basic); return ok && b.Kind() != types.UnsafePointer }
		if core == nil || plain(core) {
			core = u
			return true
		}
		a, _ := core.(*types.Chan)
		b, _ := u.(*types.Chan)
		return plain(u) || types.Identical(core, u) || a != nil && b != nil && types.Identical(a.Elem(), b.Elem())
	})
	if !one {
		return nil
	}
	return core
}

// oneShape reports whether it is known for t what parts a value of it has, and, if deep is set, what it points to.
func oneShape(t types.Type, deep bool) bool {
	u := coreOf(t)
	if ptr, ok := u.(*types.Pointer); ok && deep {
		return coreOf(ptr.Elem()) != nil
	}
	return u != nil
}

func (p *aloneProof) instr(ins ssa.Instruction) {
	// The elements of a slice are not where those of an array are. If a type parameter may be both, others have all of it.
	if v, deep := looksInto(ins); v != nil && !oneShape(v.Type(), deep) {
		p.leaveAll(ins)
		return
	}
	switch x := ins.(type) {
	case *ssa.DebugRef, *ssa.If, *ssa.Jump, *ssa.BinOp, *ssa.RunDefers, *ssa.Alloc, *ssa.MakeMap, *ssa.MakeSlice, *ssa.MakeChan, *ssa.Range:
		return
	case *ssa.FieldAddr:
		if n := p.val(x); n != nil {
			p.flow(n.part(partVar), p.val(x.X).part(partVar).part(x.Field))
		}
		return
	case *ssa.Field:
		p.load(x, p.val(x.X).part(x.Field))
		return
	case *ssa.IndexAddr:
		if n := p.val(x); n != nil {
			p.flow(n.part(partVar), p.val(x.X).part(partVar).part(partElem))
		}
		return
	case *ssa.Index:
		p.load(x, p.val(x.X).part(partElem))
		return
	case *ssa.Slice:
		p.load(x, p.val(x.X)) // a pointer to an array has the same parts as a slice of it
		return
	case *ssa.SliceToArrayPointer:
		p.load(x, p.val(x.X))
		return
	case *ssa.Lookup:
		p.takenFrom(x, x.CommaOk, p.val(x.X).part(partVar).part(partElem))
		return
	case *ssa.UnOp:
		switch gl, global := x.X.(*ssa.Global); {
		case x.Op == token.ARROW:
			p.takenFrom(x, x.CommaOk, p.val(x.X).part(partVar).part(partElem))
		case global && p.st.plainError(gl, true):
			p.fromLibs(p.val(x)) // has nothing that can be written, so it does not matter that all have it
		default:
			p.load(x, p.val(x.X).part(partVar))
		}
		return
	case *ssa.Next:
		if m := p.val(x.Iter.(*ssa.Range).X); m != nil {
			m = m.part(partVar)
			p.join(p.val(x).part(1), m.part(partKey))
			p.join(p.val(x).part(2), m.part(partElem))
		}
		return
	case *ssa.Extract:
		p.load(x, p.val(x.Tuple).part(x.Index))
		return
	case *ssa.Store:
		if a := p.val(x.Addr); a != nil {
			p.put(a.part(partVar), x.Val)
		} else {
			p.leave(p.val(x.Val))
		}
		return
	case *ssa.MapUpdate:
		if m := p.val(x.Map).part(partVar); m != nil {
			p.put(m.part(partKey), x.Key)
			p.put(m.part(partElem), x.Value)
			return
		}
	case *ssa.Send:
		if c := p.val(x.Chan).part(partVar); c != nil {
			p.put(c.part(partElem), x.X)
			return
		}
	case *ssa.Select:
		recv := 2
		for _, s := range x.States {
			c := p.val(s.Chan).part(partVar)
			switch {
			case s.Dir == types.SendOnly && c == nil:
				p.leave(p.val(s.Send))
			case s.Dir == types.SendOnly:
				p.put(c.part(partElem), s.Send)
			default:
				if p.leads(x.Type().(*types.Tuple).At(recv).Type()) {
					p.flow(p.val(x).part(recv), c.part(partElem))
				}
				recv++
			}
		}
		return
	case *ssa.Phi:
		if n := p.val(x); n != nil {
			for _, e := range x.Edges {
				p.set(n, e)
			}
		}
		return
	case *ssa.ChangeType:
		// The method value x.M makes an interface value of an x of a type parameter so, if that has M and one core type.
		if oneShape(x.X.Type(), true) && oneShape(x.Type(), true) && isInterface(x.X.Type()) == isInterface(x.Type()) {
			p.set(p.val(x), x.X)
			return
		}
	case *ssa.ChangeInterface:
		if !hasTypeParam(x.X.Type()) {
			p.set(p.val(x), x.X)
			return
		}
	case *ssa.Convert:
		if p.copies(x, x.X) {
			return
		}
	case *ssa.MultiConvert:
		if p.copies(x, x.X) {
			return
		}
	case *ssa.MakeInterface:
		n := p.val(x)
		if t := x.X.Type(); n == nil || hasTypeParam(t) || isPointer(t) && hasTypeParam(pointee(t)) {
			break // which methods it has is not known here, also not of a *T
		}
		if n.types.add(x.X.Type()) {
			p.changed = true
		}
		p.put(n.part(partDyn), x.X)
		p.unwrap(x.X.Type(), n)
		return
	case *ssa.TypeAssert:
		_, param := types.Unalias(x.AssertedType).(*types.TypeParam)
		if p.leads(x.AssertedType) && !param {
			from := p.val(x.X)
			if !isInterface(x.AssertedType) {
				from = from.part(partDyn)
			}
			p.takenFrom(x, x.CommaOk, from)
			return
		}
		if !param && !isInterface(x.AssertedType) {
			return
		}
	case *ssa.MakeClosure:
		if n := p.val(x); n != nil {
			fn := x.Fn.(*ssa.Function)
			if n.fns.add(fn) {
				p.changed = true
			}
			for j, b := range x.Bindings {
				if v := p.val(b); v != nil {
					p.join(n.part(partCaptured-j), v)
					p.flow(p.val(canonicalBodyFn(fn).FreeVars[j]), v)
				}
			}
			return
		}
	case *ssa.Return:
		for i, r := range x.Results {
			if p.leads(r.Type()) {
				p.set(p.result(x.Parent(), i), r)
			}
		}
		return
	case *ssa.Call:
		p.call(&x.Call, x)
		return
	case *ssa.Defer:
		if x.DeferStack == nil {
			p.call(&x.Call, nil)
			return
		}
	}
	// Panic, Go, what is new in package ssa, and what was not understood above.
	p.leaveAll(ins)
}

// leaveAll notes that others have the operands of ins and what it makes.
func (p *aloneProof) leaveAll(ins ssa.Instruction) {
	var ops [8]*ssa.Value
	for _, op := range ins.Operands(ops[:0]) {
		if *op != nil {
			p.leave(p.val(*op))
		}
	}
	if v, ok := ins.(ssa.Value); ok {
		p.leave(p.val(v))
	}
}

// takenFrom notes that v, or its first part if commaOk is set, is read from the place from.
func (p *aloneProof) takenFrom(v ssa.Value, commaOk bool, from *spot) {
	if !commaOk {
		p.load(v, from)
	} else if p.leads(v.Type().(*types.Tuple).At(0).Type()) {
		p.flow(p.val(v).part(0), from)
	}
}

// put is set for a place of which v is only one of several kinds: v may lead to nothing.
func (p *aloneProof) put(dst *spot, v ssa.Value) {
	if n := p.val(v); n != nil {
		p.set(dst, v)
	}
}

func (p *aloneProof) result(fn *ssa.Function, i int) *spot {
	k := resultOf{fn, i}
	if p.results[k] == nil {
		p.results[k] = new(spot)
	}
	return p.results[k].find()
}

// copies reports whether the conversion v of from is one of a string or to one, which copies it, or of a number.
func (p *aloneProof) copies(v, from ssa.Value) bool {
	_, basic := coreOf(from.Type()).(*types.Basic)
	return (basic || p.val(v) == nil) && noUnsafePointer(from.Type()) && noUnsafePointer(v.Type())
}

// noUnsafePointer reports whether t is not unsafe.Pointer, nor a type parameter that may be.
func noUnsafePointer(t types.Type) bool {
	return everyTerm(t, func(t types.Type) bool {
		b, ok := t.(*types.Basic)
		return !ok || b.Kind() != types.UnsafePointer
	})
}

// hasTypeParam reports whether t is a type parameter. A value of it has the place of what the caller gave, and neither what types
// that can be nor whether it was an interface value already is known here, so others have what is made an interface value of one,
// and what is taken out of an interface value as one.
func hasTypeParam(t types.Type) bool {
	_, ok := types.Unalias(t).(*types.TypeParam)
	return ok
}

// aloneArg is an argument of a call: its place, or nil, its type, and what it is if that is known.
type aloneArg struct {
	at *spot
	t  types.Type
	v  ssa.Value
}

// call notes what the call cc does. res is its result, or nil if nothing gets it.
func (p *aloneProof) call(cc *ssa.CallCommon, res ssa.Value) {
	args := make([]aloneArg, len(cc.Args))
	for i, a := range cc.Args {
		if args[i] = (aloneArg{t: a.Type(), v: a}); !isConst(a) {
			args[i].at = p.val(a)
		}
	}
	outs := make([]*spot, cc.Signature().Results().Len())
	for i := range outs {
		switch t := cc.Signature().Results().At(i).Type(); {
		case res == nil || !p.leads(t):
		case len(outs) == 1:
			outs[i] = p.val(res)
		default:
			outs[i] = p.val(res).part(i)
		}
	}
	switch fn := cc.Value.(type) {
	case *ssa.Builtin:
		if res != nil {
			outs = []*spot{p.val(res)} // its signature may have none
		}
		p.builtin(fn.Name(), args, outs)
		return
	case *ssa.Function:
		p.callFn(fn, args, outs)
		return
	}
	switch n := p.val(cc.Value); {
	case !cc.IsInvoke():
		p.callValue(n, args, outs)
	case isInterface(cc.Value.Type()) && !hasTypeParam(cc.Value.Type()):
		p.invoke(n, cc.Method.Pkg(), cc.Method.Name(), args, outs)
	default:
		p.leave(n)
		p.unknown(args, outs)
	}
}

func isConst(v ssa.Value) bool {
	_, ok := v.(*ssa.Const)
	return ok
}

// unknown notes a call of which nothing is known.
func (p *aloneProof) unknown(args []aloneArg, outs []*spot) {
	for _, a := range args {
		p.leave(a.at)
	}
	p.leave(outs...)
}

// builtin is call for the function name of the language. One that is not known here has nothing to do with it, or is one of
// package unsafe.
func (p *aloneProof) builtin(name string, args []aloneArg, outs []*spot) {
	if name == "append" || name == "copy" {
		if len(args) != 2 || !oneShape(args[0].t, false) || !oneShape(args[1].t, false) {
			p.unknown(args, outs)
			return
		}
	}
	switch name {
	case "append":
		p.flowArg(outs[0], args[0].at)
		if from := args[1].at; from != nil && outs[0] != nil {
			p.join(outs[0].part(partVar).part(partElem), from.part(partVar).part(partElem))
		}
	case "copy":
		if dst, src := args[0].at, args[1].at; dst != nil && src != nil {
			p.join(dst.part(partVar).part(partElem), src.part(partVar).part(partElem))
		}
	case "ssa:wrapnilchk":
		p.flowArg(outs[0], args[0].at)
	case "len", "cap", "clear", "close", "delete", "print", "println", "min", "max", "real", "imag", "complex":
	default:
		p.unknown(args, outs)
	}
}

// flowArg is flow for an argument. If that has no place, then nothing can be written by it.
func (p *aloneProof) flowArg(dst, src *spot) {
	if src != nil {
		p.flow(dst, src)
	}
}

// callValue notes a call of the function value at n. All that it may be is there, since a function value that comes from
// elsewhere is at the outside place, and one that is put there later has all gone through again.
func (p *aloneProof) callValue(n *spot, args []aloneArg, outs []*spot) {
	if n == nil || n.find() == p.outside.find() {
		p.unknown(args, outs)
		return
	}
	if p.settled && len(n.find().fns.list) == 0 { // as in invoke
		p.leave(n)
		p.unknown(args, outs)
		return
	}
	for _, fn := range n.find().fns.list {
		if p.over {
			return
		}
		if isBoundMethodWrapper(fn) && len(fn.Blocks) == 0 {
			p.leave(n)
			p.unknown(args, outs)
			return
		}
		p.callFn(fn, args, outs)
	}
}

// invoke notes a call of the method of the interface value at n, whose types are those that were put there. As in callValue,
// there can be no others. Of one that errors.New, errors.Join or fmt.Errorf made only Error does nothing but to call the Error
// of what it wraps, which is at the same place.
//
// If no type with the method is found when all else is, the value is nil at each call, or it was made in a way that this proof
// does not see. It is not told which, so others have it then.
func (p *aloneProof) invoke(n *spot, pkg *types.Package, name string, args []aloneArg, outs []*spot) {
	if n == nil || n.find() == p.outside.find() {
		p.unknown(args, outs)
		return
	}
	if n.find().libs && name != "Error" {
		p.leave(n)
		p.unknown(args, outs)
		return
	}
	// A type that has a value of the interface type embedded hands the call on to that, which may be of that type again. So each
	// is gone through once in a round, or it would be once for each way there. There is another round if a place has changed.
	k := invocation{n: n.find(), pkg: pkg, name: name, nargs: len(args), nouts: len(outs)}
	if slices.ContainsFunc(args, func(a aloneArg) bool { return a.at != nil }) {
		k.args = &args[0]
	}
	if slices.ContainsFunc(outs, func(out *spot) bool { return out != nil }) {
		k.outs = &outs[0]
	}
	if p.invoked[k] {
		return
	}
	p.invoked[k] = true
	found := n.find().libs
	for _, t := range n.find().types.list {
		if p.over {
			return
		}
		found = p.method(t, n.part(partDyn), pkg, name, args, outs) || found
	}
	if !found && p.settled {
		p.leave(n)
		p.unknown(args, outs)
	}
}

// method notes a call of the method of a value of type t at recv, and reports whether t has one of that name.
func (p *aloneProof) method(t types.Type, recv *spot, pkg *types.Package, name string, args []aloneArg, outs []*spot) bool {
	if !p.spend(1) {
		return false
	}
	sel := p.st.ssa.Pkg.Prog.MethodSets.MethodSet(t).Lookup(pkg, name)
	if sel == nil {
		return false
	}
	at, way := recv, sel.Index()
	for _, f := range way[:len(way)-1] { // the field that has the method
		if ptr, ok := t.Underlying().(*types.Pointer); ok {
			t, at = ptr.Elem(), at.part(partVar)
		}
		s, ok := t.Underlying().(*types.Struct)
		if !ok {
			p.leave(recv)
			p.unknown(args, outs)
			return true
		}
		t, at = s.Field(f).Type(), at.part(f)
	}
	m := sel.Obj().(*types.Func)
	if isInterface(t) {
		p.invoke(at, pkg, name, args, outs)
		return true
	}
	_, ptr := t.Underlying().(*types.Pointer)
	switch _, wants := types.Unalias(m.Signature().Recv().Type()).(*types.Pointer); {
	case ptr && !wants:
		t, at = t.Underlying().(*types.Pointer).Elem(), at.part(partVar)
	case !ptr && wants: // the field is in memory
		if p.recvs[m] == nil {
			p.recvs[m] = new(spot)
		}
		if at != nil {
			p.join(p.recvs[m].part(partVar), at)
		}
		t, at = types.NewPointer(t), p.recvs[m].find()
	}
	if !p.leads(t) {
		at = nil
	}
	p.callFn(p.st.ssa.Pkg.Prog.FuncValue(m.Origin()), append([]aloneArg{{at: at, t: t}}, args...), outs)
	return true
}

// callFn notes a call of fn.
func (p *aloneProof) callFn(fn *ssa.Function, args []aloneArg, outs []*spot) {
	if !p.spend(1 + len(args) + len(outs)) {
		return
	}
	body := bodyBehind(fn)
	if fn == nil || body == nil {
		if fn == nil || !p.library(fn, args, outs) {
			p.unknown(args, outs)
		}
		return
	}
	if len(body.Params) != len(args) || body.Signature.Results().Len() < len(outs) {
		p.unknown(args, outs)
		return
	}
	p.enter(body)
	for i, a := range args {
		p.flowArg(p.val(body.Params[i]), a.at)
	}
	for i, out := range outs {
		if out != nil {
			p.flow(out, p.result(body, i))
		}
	}
}

// newByStd are packages of the standard library whose functions return memory that is new, or that of their arguments, if there
// is no interface value, function or container in it.
var newByStd = []string{
	"bufio", "bytes", "cmp", "encoding/base64", "encoding/hex", "fmt", "maps", "math/big", "path", "path/filepath", "regexp", "slices", "sort",
	"strconv", "strings", "text/tabwriter", "time", "unicode", "unicode/utf16", "unicode/utf8",
}

// printing are the functions that print their last argument, and take no pointer to it further than that.
var printing = map[string]bool{
	"fmt.Fprint": true, "fmt.Fprintf": true, "fmt.Fprintln": true, "fmt.Print": true, "fmt.Printf": true, "fmt.Println": true,
	"fmt.Sprint": true, "fmt.Sprintf": true, "fmt.Sprintln": true, "log.Print": true, "log.Printf": true, "log.Println": true,
	"(*log.Logger).Print": true, "(*log.Logger).Printf": true, "(*log.Logger).Println": true,
}

// library notes a call of fn, which has no body here. It reports whether it is known what that does. For a function that is
// not listed by name the facts have to be right (paramEffect), which know nothing of an argument that an interface value or a
// function value can be reached by (unseenBy), so that others have such a one; and a result is new only out of newByStd.
func (p *aloneProof) library(fn *ssa.Function, args []aloneArg, outs []*spot) bool {
	st, obj := p.st, ssaFuncObj(fn)
	if obj == nil || obj.Pkg() == nil {
		return false
	}
	n := fn.Signature.Params().Len()
	if fn.Signature.Recv() != nil {
		n++
	}
	if n != len(args) {
		return false
	}
	out := func() *spot {
		if len(outs) > 0 {
			return outs[0]
		}
		return nil
	}()
	std := isStdPath(obj.Pkg().Path())
	switch name := obj.FullName(); {
	case name == "errors.New":
		p.fromLibs(out)
		return true
	case name == "errors.Join": // copies the errors to a new list
		p.wrapped(out, args[0].at)
		return true
	case name == "errors.Unwrap": // what the error wraps is at its place already
		p.flowArg(out, args[0].at)
		return true
	case name == "errors.Is": // calls Is of the error, and of all that it wraps, with the target. That is only compared else
		p.calls(args[0].at, "Is", args[1:])
		return true
	case name == "fmt.Errorf": // has the text, and the arguments of the verbs w
		p.prints(args[1].at)
		if onlyText(args[0].v) {
			p.fromLibs(out)
		} else {
			p.wrapped(out, args[1].at)
		}
		return true
	case printing[name]:
		last := len(args) - 1
		p.prints(args[last].at)
		p.unknown(args[:last], outs) // the writer gets the text, and what Write returns is the result
		return true
	case name == "(*sync.Once).Do", name == "sort.Slice", name == "sort.SliceStable":
		p.callBack(args[1]) // the elements of a slice are at one place, so their order is nothing
		return true
	case p.container(obj, args, outs):
		return true
	}
	// What a function value is given may be of the other arguments, and what it returns may get to them or to the result. The
	// same holds for an argument that is put somewhere, where another one is written.
	var returned []*spot
	keeps, writes := false, false
	for i, a := range args {
		if a.at == nil {
			continue
		}
		e := effectAll
		if std && isFunc(a.t) && st.paramEffect(fn, i, useClosure)&(effectKeep|effectStart) == 0 {
			p.callBack(a)
			sig := a.t.Underlying().(*types.Signature)
			keeps = keeps || p.leads(sig.Params()) || p.leads(sig.Results())
			writes = writes || keeps
			continue
		}
		if st.unseenBy(a.t) == 0 {
			e = st.paramEffect(fn, i, st.leadsBy(a.t, useShared))
		}
		keeps, writes = keeps || e&effectKeep != 0, writes || e&effectWrite != 0
		if e&(effectKeep|effectStart|effectAsk) != 0 || e&effectWrite != 0 && !std {
			p.leave(a.at)
		} else if e&(effectReturn|effectReturnOpaque) != 0 {
			returned = append(returned, a.at)
		}
	}
	mixed := keeps && writes
	for _, a := range args {
		if mixed && !isFunc(a.t) {
			p.leave(a.at)
		}
	}
	for i := range fn.Signature.Results().Len() {
		t := fn.Signature.Results().At(i).Type()
		if i >= len(outs) || outs[i] == nil {
			if isInterface(t) {
				p.leave(returned...)
			}
			continue
		}
		if !std || mixed || st.unseenBy(t) != 0 || !slices.Contains(newByStd, obj.Pkg().Path()) {
			p.leave(outs[i])
		}
		for _, n := range returned { // which part of it is not known
			if n = n.find(); !n.whole {
				p.join(n, &spot{whole: true})
			}
			p.join(outs[i], n)
		}
	}
	return true
}

// callBack notes that the standard library calls the function value a, and keeps it no longer than that. What it hands to a, and
// what it does with the results, is not known, so others have both. How often it calls a, and when, is nothing to this proof.
func (p *aloneProof) callBack(a aloneArg) {
	sig, ok := a.t.Underlying().(*types.Signature)
	if !ok {
		p.leave(a.at)
		return
	}
	outs := p.foreign(sig.Results())
	places := make([]*spot, len(outs))
	for i, out := range outs {
		places[i] = out.at
	}
	p.callValue(a.at, p.foreign(sig.Params()), places)
}

// foreign returns arguments of the types of ts that others have.
func (p *aloneProof) foreign(ts *types.Tuple) (args []aloneArg) {
	for v := range ts.Variables() {
		a := aloneArg{t: v.Type()}
		if p.leads(a.t) {
			a.at = p.outside
		}
		args = append(args, a)
	}
	return args
}

// inContainer are the methods of the types of containerPuts that hand their arguments to nobody but to who calls a method of the
// same container. They call no function but that of Range and, by Get, the field New of a sync.Pool.
var inContainer = strings.Fields("Clear CompareAndDelete CompareAndSwap Delete Get Load LoadAndDelete LoadOrStore Put Range Store Swap")

// container notes a call of one of inContainer, and reports whether obj is one. All that it is given is in the container then,
// and all that it returns may be anything of that.
func (p *aloneProof) container(obj *types.Func, args []aloneArg, outs []*spot) bool {
	recv := obj.Signature().Recv()
	if recv == nil || args[0].at == nil || !slices.Contains(inContainer, obj.Name()) {
		return false
	}
	t := pointee(recv.Type())
	if containerPuts[kinds.QualifiedName(t)] == nil {
		return false
	}
	c := args[0].at.part(partVar)
	in := c.part(partElem)
	for _, a := range args[1:] {
		if obj.Name() == "Range" {
			entry := aloneArg{at: in, t: types.Universe.Lookup("any").Type()}
			p.callValue(a.at, []aloneArg{entry, entry}, nil)
		} else if a.at != nil {
			p.join(in, a.at)
		}
	}
	if s, ok := t.Underlying().(*types.Struct); ok && obj.FullName() == "(*sync.Pool).Get" {
		for i := range s.NumFields() {
			if s.Field(i).Name() == "New" {
				p.callValue(c.part(i), nil, []*spot{in})
			}
		}
	}
	for _, out := range outs {
		if out != nil {
			p.join(in, out)
		}
	}
	return true
}

// fromLibs notes that the value of an interface type at n may be an error that errors.New, errors.Join or fmt.Errorf made. Those
// are not written once they are made.
func (p *aloneProof) fromLibs(n *spot) {
	if n != nil && !n.find().libs {
		n.find().libs, p.changed = true, true
	}
}

// wrapped notes that the error at n has the errors of list in it. It is taken to be any of them.
func (p *aloneProof) wrapped(n, list *spot) {
	if p.fromLibs(n); n != nil && list != nil {
		p.join(n, list.part(partVar).part(partElem))
	}
}

// unwrap notes that whoever has the interface value at n, in which a value of type t was put, may get what its method Unwrap
// returns: that is at the same place from then on.
func (p *aloneProof) unwrap(t types.Type, n *spot) {
	sig := p.asked(t, "Unwrap", 0)
	if sig == nil || sig.Results().Len() != 1 {
		return
	}
	res := sig.Results().At(0).Type()
	core := coreOf(res) // is nil for a type parameter that may be an error, or a list of errors
	list, ok := core.(*types.Slice)
	if ok || core == nil || isInterface(res) {
		p.method(t, n.part(partDyn), nil, "Unwrap", nil, []*spot{n})
	}
	if core == nil || ok && p.leads(list.Elem()) {
		p.join(n, n.part(partVar).part(partElem))
	}
}

// asked returns the signature of the exported method of type t with that name, or nil if it has none with so many parameters.
func (p *aloneProof) asked(t types.Type, name string, params int) *types.Signature {
	sel := p.st.ssa.Pkg.Prog.MethodSets.MethodSet(t).Lookup(nil, name)
	if sel == nil {
		return nil
	}
	if sig := sel.Type().(*types.Signature); sig.Params().Len() == params {
		return sig
	}
	return nil
}

// noTypes reports whether no type was found for the interface value at n when all else was. As in invoke, others have it then.
func (p *aloneProof) noTypes(n *spot) bool {
	return p.settled && !n.find().libs && len(n.find().types.list) == 0
}

// calls notes that the standard library calls the method of the value at n if it has one of that name with so many parameters,
// and uses nothing that it returns. The errors that errors.New, errors.Join and fmt.Errorf make have only Error and Unwrap.
func (p *aloneProof) calls(n *spot, name string, args []aloneArg) {
	if n == nil {
		return
	}
	if n.find() == p.outside.find() {
		p.unknown(args, nil)
		return
	}
	if p.noTypes(n) {
		p.leave(n)
		p.unknown(args, nil)
		return
	}
	for _, t := range n.find().types.list {
		if p.spend(1) && p.asked(t, name, len(args)) != nil {
			p.method(t, n.part(partDyn), nil, name, args, nil)
		}
	}
}

// prints notes that package fmt prints the values of list. It keeps and writes none of them, and calls no methods but Error,
// Format, GoString and String of them and of what is in them. What others have may be of any type, but such a method of it gets
// nothing that is not theirs.
func (p *aloneProof) prints(list *spot) {
	seen := p.printed
	var show func(t types.Type, at *spot)
	show = func(t types.Type, at *spot) {
		if at == nil || at.find() == p.outside.find() || seen[printed{t, at.find()}] || !p.spend(1) {
			return
		}
		seen[printed{t, at.find()}] = true
		if hasTypeParam(t) {
			p.leave(at)
			return
		}
		if isInterface(t) {
			if p.noTypes(at) {
				p.leave(at)
			}
			for _, t := range at.find().types.list {
				show(t, at.part(partDyn))
			}
			return
		}
		for _, name := range []string{"Error", "GoString", "String"} {
			if p.asked(t, name, 0) != nil {
				p.method(t, at, nil, name, nil, nil)
			}
		}
		if sig := p.asked(t, "Format", 2); sig != nil {
			p.method(t, at, nil, "Format", p.foreign(sig.Params()), nil)
		}
		in := func(t types.Type, ks ...int) {
			at := at.find()
			for _, k := range ks {
				if at.whole {
					break
				}
				if at = at.parts[k]; at == nil {
					return // nothing was put there
				}
				at = at.find()
			}
			show(t, at)
		}
		switch u := t.Underlying().(type) {
		case *types.Pointer:
			in(u.Elem(), partVar)
		case *types.Slice:
			in(u.Elem(), partVar, partElem)
		case *types.Array:
			in(u.Elem(), partElem)
		case *types.Map:
			in(u.Key(), partVar, partKey)
			in(u.Elem(), partVar, partElem)
		case *types.Struct:
			p.spend(u.NumFields())
			for i := range u.NumFields() {
				in(u.Field(i).Type(), i)
			}
		}
	}
	if list != nil {
		show(types.Universe.Lookup("any").Type(), list.part(partVar).part(partElem))
	}
}

type printed struct {
	t  types.Type
	at *spot
}

// onlyText reports whether what fmt.Errorf makes with the format f has only the text of what it is given, and nothing of it
// is wrapped: f is known and has no verb w.
func onlyText(f ssa.Value) bool {
	c, ok := f.(*ssa.Const)
	if !ok || c.Value == nil {
		return false
	}
	for rest := constant.StringVal(c.Value); ; {
		_, verb, more := strings.Cut(rest, "%")
		if !more {
			return true
		}
		if rest = strings.TrimLeft(verb, "+-# 0123456789.[]*"); strings.HasPrefix(rest, "w") {
			return false
		}
		if rest != "" {
			rest = rest[1:] // %%
		}
	}
}
