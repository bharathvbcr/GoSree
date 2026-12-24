package ownership

import (
	"go/token"
	"go/types"
	"slices"
	"strconv"

	"golang.org/x/tools/go/ssa"
)

// The walk back from an access to the memory it reaches (rootWalk) carries the access path: the
// steps from the value the walk is at to the memory accessed. A new struct that holds shared memory
// in one field is itself new, and so are its other fields:
//
//	st := &state{srv: h.srv, seen: map[string]bool{}}
//	st.seen["a"] = true // the request's own map
//	st.srv.name = "x"   // shared
//
// Both accesses start at the same new struct. Their paths differ in the field, so the first ends at
// the new map and the second goes on into h.srv.

type stepKind byte

const (
	stepFieldAddr stepKind = 'F' // the address of a field of what a pointer points to
	stepElemAddr  stepKind = 'E' // the address of an element of an array or slice
	stepField     stepKind = 'f' // a field of a struct value
	stepElem      stepKind = 'e' // an element of an array value
	stepLoad      stepKind = '*' // the value at an address
	stepMapValue  stepKind = 'M' // a value in a map
	stepMapKey    stepKind = 'K' // a key of a map
	stepSome      stepKind = '?' // a load of some value of type t in it: a callee's summary does not say from where
)

// accessPath is a list of steps, first step first. Lists share their tails: a walk only prepends.
//
// A path keeps its first rootWalkLoads loads and rootWalkSteps steps, and what comes after them is
// dropped, so a walk round a loop over a linked structure, or through a recursive function, meets
// finitely many paths. A shared root is found whatever the path is. A path cut short ends early
// inside new memory, which is then taken for all that was accessed: more than rootWalkLoads new
// containers inside each other hide the shared memory in the innermost.
type accessPath struct {
	kind  stepKind
	field int
	t     types.Type // the value a loading step yields
	next  *accessPath
	loads int
	steps int
	key   string
}

func (p *accessPath) keyOf() string {
	if p == nil {
		return ""
	}
	return p.key
}

func (p *accessPath) loadCount() int {
	if p == nil {
		return 0
	}
	return p.loads
}

func (p *accessPath) is(k stepKind) bool { return p != nil && p.kind == k }

func (k stepKind) loading() bool {
	return k == stepLoad || k == stepMapValue || k == stepMapKey || k == stepSome
}

// before returns the path that takes step k first and then p.
func (p *accessPath) before(k stepKind, field int, t types.Type) *accessPath {
	loads, steps := rootWalkLoads, rootWalkSteps-1
	if k.loading() {
		loads--
	}
	p = p.first(loads, steps)
	n := &accessPath{kind: k, field: field, t: t, next: p, loads: p.loadCount(), steps: 1}
	if p != nil {
		n.steps += p.steps
	}
	n.key = string(rune(k))
	if k.loading() {
		n.loads++
	}
	if k == stepFieldAddr || k == stepField {
		n.key += strconv.Itoa(field)
	}
	n.key += p.keyOf()
	return n
}

// first returns the start of p, up to the given numbers of loads and steps.
func (p *accessPath) first(loads, steps int) *accessPath {
	if p == nil || (p.loads <= loads && p.steps <= steps) {
		return p
	}
	if steps == 0 || (p.kind.loading() && loads == 0) {
		return nil
	}
	if p.kind.loading() {
		loads--
	}
	return p.next.first(loads, steps-1).before(p.kind, p.field, p.t)
}

// beforeLoad returns the path from an address to what p reaches in the value of type t loaded from
// it. Selecting a field of a loaded struct is loading that field, so the selections go first.
func (p *accessPath) beforeLoad(t types.Type) *accessPath {
	var sel []*accessPath
	switch t.Underlying().(type) {
	case *types.Struct, *types.Array:
		for p.is(stepField) || p.is(stepElem) {
			sel = append(sel, p)
			p = p.next
		}
	}
	p = p.before(stepLoad, 0, t)
	for _, s := range slices.Backward(sel) {
		if s.kind == stepField {
			p = p.before(stepFieldAddr, s.field, nil)
		} else {
			p = p.before(stepElemAddr, 0, nil)
		}
	}
	return p
}

// splitAddr returns the leading address steps of p and what follows them.
func (p *accessPath) splitAddr() (addr []*accessPath, rest *accessPath) {
	for p.is(stepFieldAddr) || p.is(stepElemAddr) {
		addr = append(addr, p)
		p = p.next
	}
	return addr, p
}

// afterLoads drops the first n loads of p, and what comes before them. t is the value the last of
// them yields, and ok is false when p has fewer.
func (p *accessPath) afterLoads(n int) (rest *accessPath, t types.Type, ok bool) {
	for ; n > 0; n-- {
		for p != nil && !p.kind.loading() {
			p = p.next
		}
		if p == nil {
			return nil, nil, false
		}
		t, p = p.t, p.next
	}
	return p, t, true
}

// paramPath is a parameter a function's result leads back to, and the path from it.
type paramPath struct {
	param int
	path  *accessPath
}

type pathVisit struct {
	v    ssa.Value
	path string
	by   ssa.Instruction
}

// pathWalk is one walk. at is asked about every value visited; done ends the walk there and stop
// ends all of it.
type pathWalk struct {
	w      *rootWalk
	at     func(v ssa.Value, p *accessPath) (done, stop bool)
	seen   map[pathVisit]bool
	asked  []*resultQuery // the callee results it went into
	cut    bool           // it stopped on rootWalkBudget
	halted bool           // at said stop
}

func (w *rootWalk) newWalk(at func(v ssa.Value, p *accessPath) (done, stop bool)) *pathWalk {
	return &pathWalk{w: w, at: at, seen: map[pathVisit]bool{}}
}

// walk goes on from v. by is the instruction the walk read the memory v leads to with, nil when it
// is not known: what was overwritten before by runs is not what it read (overwritten).
func (pw *pathWalk) walk(v ssa.Value, p *accessPath, by ssa.Instruction) (stop bool) {
	for {
		if v == nil {
			return false
		}
		done, stop := pw.at(v, p)
		if done || stop {
			return stop
		}
		k := pathVisit{v, p.keyOf(), by}
		if pw.seen[k] {
			return false
		}
		if len(pw.seen) >= rootWalkBudget {
			pw.cut = true
			return false
		}
		pw.seen[k] = true
		switch x := v.(type) {
		case *ssa.FieldAddr:
			v, p = x.X, p.before(stepFieldAddr, x.Field, nil)
		case *ssa.IndexAddr:
			v, p = x.X, p.before(stepElemAddr, 0, nil)
		case *ssa.Field:
			v, p = x.X, p.before(stepField, x.Field, nil)
		case *ssa.Index:
			v, p = x.X, p.before(stepElem, 0, nil)
		case *ssa.Lookup:
			v, p = x.X, p.before(stepMapValue, 0, mapElem(x.X.Type()))
		case *ssa.Extract:
			switch t := x.Tuple.(type) {
			case *ssa.Call:
				return pw.callResult(t, x.Index, p)
			case *ssa.Next:
				r, ok := t.Iter.(*ssa.Range)
				if !ok || t.IsString {
					return false
				}
				kind := stepMapKey
				if x.Index == 2 {
					kind = stepMapValue
				}
				v, p = r.X, p.before(kind, 0, x.Type())
			default:
				v = x.Tuple
			}
		case *ssa.Slice:
			v = x.X
		case *ssa.SliceToArrayPointer:
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		case *ssa.Convert:
			v = x.X
		case *ssa.MultiConvert:
			v = x.X
		case *ssa.MakeInterface:
			v = x.X
		case *ssa.ChangeInterface:
			v = x.X
		case *ssa.TypeAssert:
			v = x.X
		case *ssa.UnOp:
			if x.Op != token.MUL {
				return false
			}
			v, p, by = x.X, p.beforeLoad(x.Type()), x
		case *ssa.Alloc, *ssa.MakeSlice:
			return pw.stored(v, v, nil, p, by)
		case *ssa.MakeMap:
			return pw.inMap(x, p, by)
		case *ssa.Call:
			if b, ok := x.Call.Value.(*ssa.Builtin); ok {
				return pw.builtin(b.Name(), x.Call.Args, p, by)
			}
			if x.Call.Signature().Results().Len() != 1 {
				return false // a tuple is not memory; its elements are reached through Extract
			}
			return pw.callResult(x, 0, p)
		case *ssa.Phi:
			for _, e := range x.Edges {
				if pw.walk(e, p, by) {
					return true
				}
			}
			return false
		default:
			return false
		}
	}
}

func mapElem(t types.Type) types.Type {
	if m, ok := t.Underlying().(*types.Map); ok {
		return m.Elem()
	}
	return nil
}

// stored goes on into the values this function stores in new memory where p reads. base is an
// address in the new memory mem and under the steps that lead to it. A path with no load is about the
// new memory itself.
func (pw *pathWalk) stored(mem, base ssa.Value, under []*accessPath, p *accessPath, by ssa.Instruction) bool {
	want, rest := p.splitAddr()
	some := len(want) == 0 && rest.is(stepSome)
	if base.Referrers() == nil || (!rest.is(stepLoad) && !some) {
		return false
	}
	for _, ref := range *base.Referrers() {
		switch r := ref.(type) {
		case *ssa.Store:
			if r.Addr != base {
				continue
			}
			if some {
				if sameMemoryType(r.Val.Type(), rest.t) && pw.walk(r.Val, rest.next, r) {
					return true
				}
				continue
			}
			if q, ok := inStored(under, want, rest.next); ok && !overwritten(r, mem, under, want, by) && pw.walk(r.Val, q, r) {
				return true
			}
		case *ssa.FieldAddr:
			if r.X == base && pw.stored(mem, r, append(slices.Clip(under), &accessPath{kind: stepFieldAddr, field: r.Field}), p, by) {
				return true
			}
		case *ssa.IndexAddr:
			if r.X == base && pw.stored(mem, r, append(slices.Clip(under), &accessPath{kind: stepElemAddr}), p, by) {
				return true
			}
		case *ssa.Call:
			// copy(base, src) puts the elements of src in base.
			b, ok := r.Call.Value.(*ssa.Builtin)
			if !ok || b.Name() != "copy" || r.Call.Args[0] != base || r.Call.Args[1] == base {
				continue
			}
			q := p
			if !some {
				if _, ok := inStored(under, want, rest); !ok {
					continue
				}
				for range under {
					q = q.next
				}
			}
			if pw.walk(r.Call.Args[1], q, r) {
				return true
			}
		case *ssa.Slice:
			if r.X == base && pw.stored(mem, r, under, p, by) {
				return true
			}
		}
	}
	return false
}

// inStored returns the path from a value stored at address steps at to what a read at address steps
// want, followed by rest, reaches. ok is false when the store is to other memory.
func inStored(at, want []*accessPath, rest *accessPath) (p *accessPath, ok bool) {
	if len(at) > len(want) {
		return nil, false
	}
	for i, s := range at {
		if s.kind != want[i].kind || s.field != want[i].field {
			return nil, false
		}
	}
	p = rest
	for _, s := range slices.Backward(want[len(at):]) {
		if s.kind == stepFieldAddr {
			p = p.before(stepField, s.field, nil)
		} else {
			p = p.before(stepElem, 0, nil)
		}
	}
	return p, true
}

// overwritten reports whether what s stored in mem, at steps at, was replaced at steps want before by
// read it: a copy whose field is then given a value of its own, as a clone does.
//
//	d := *c
//	d.tags = slices.Clone(c.tags)
//
// Only a later store of the same block to exactly want counts, when by comes after it.
func overwritten(s *ssa.Store, mem ssa.Value, at, want []*accessPath, by ssa.Instruction) bool {
	if by == nil || by.Parent() != s.Parent() || len(at) >= len(want) {
		return false
	}
	block := s.Block()
	after := false
	for _, ins := range block.Instrs {
		if ins == by {
			return false
		}
		if ins == ssa.Instruction(s) {
			after = true
			continue
		}
		later, ok := ins.(*ssa.Store)
		if !after || !ok || !addressedBy(later.Addr, mem, want) {
			continue
		}
		return by.Block() == block || block.Dominates(by.Block())
	}
	return false
}

// addressedBy reports whether addr is the address of the field of mem that steps lead to. An element
// step does not say which element, so a path with one never matches.
func addressedBy(addr, mem ssa.Value, steps []*accessPath) bool {
	for _, s := range slices.Backward(steps) {
		fa, ok := addr.(*ssa.FieldAddr)
		if !ok || s.kind != stepFieldAddr || fa.Field != s.field {
			return false
		}
		addr = fa.X
	}
	return addr == mem
}

func (pw *pathWalk) inMap(m *ssa.MakeMap, p *accessPath, by ssa.Instruction) bool {
	if p == nil || m.Referrers() == nil {
		return false
	}
	for _, ref := range *m.Referrers() {
		mu, ok := ref.(*ssa.MapUpdate)
		if !ok || mu.Map != m {
			continue
		}
		if p.kind == stepMapValue || (p.kind == stepSome && sameMemoryType(mu.Value.Type(), p.t)) {
			if pw.walk(mu.Value, p.next, by) {
				return true
			}
		}
		if p.kind == stepMapKey || (p.kind == stepSome && sameMemoryType(mu.Key.Type(), p.t)) {
			if pw.walk(mu.Key, p.next, by) {
				return true
			}
		}
	}
	return false
}

func (pw *pathWalk) builtin(name string, args []ssa.Value, p *accessPath, by ssa.Instruction) bool {
	if len(args) == 0 {
		return false
	}
	switch name {
	case "ssa:wrapnilchk":
		return pw.walk(args[0], p, by)
	case "append":
		if pw.walk(args[0], p, by) {
			return true
		}
		// The appended elements are copied: the result shares what they point to, not the slice.
		if _, rest := p.splitAddr(); rest != nil {
			for _, a := range args[1:] {
				if pw.walk(a, p, by) {
					return true
				}
			}
		}
	}
	return false
}

// callResult goes on from result k of call into the arguments the callee returns memory of. With the
// callee's body it asks resultPaths. Without it (a function of another package) it reads the links of
// the callee's summary, when the walk has summaries. A link says how many loads into the result and
// into the argument their memory is one, not through which fields, so a link inside the result is
// followed only when a value of the loaded type can be found that deep in the argument.
func (pw *pathWalk) callResult(call *ssa.Call, k int, p *accessPath) bool {
	callee := call.Call.StaticCallee()
	if callee == nil {
		return false
	}
	args := call.Call.Args
	if len(callee.Blocks) > 0 {
		pw.asked = append(pw.asked, pw.w.resultPaths(callee, k, p, func(r paramPath) {
			if !pw.halted && r.param < len(args) && pw.walk(args[r.param], r.path, call) {
				pw.halted = true
			}
		}))
		return pw.halted
	}
	if pw.w.sums == nil {
		return false
	}
	sum := pw.w.sums(callee)
	if sum == nil {
		return false
	}
	for _, l := range sum.links {
		// Positions index the arguments, then the results, and A is the smaller: a link between an
		// argument and a result has the argument at A.
		if l.B != len(args)+k || l.A >= len(args) {
			continue
		}
		rest, t, ok := p.afterLoads(l.DepthB)
		if !ok {
			continue
		}
		if l.DepthB == 0 {
			t = call.Call.Signature().Results().At(k).Type()
		}
		arg := args[l.A]
		if l.DepthB > 0 && !typeAtDepth(arg.Type(), l.DepthA, t) {
			continue
		}
		for d := range l.DepthA {
			if d == 0 {
				rest = rest.before(stepSome, 0, t)
			} else {
				rest = rest.before(stepSome, 0, nil)
			}
		}
		if pw.walk(arg, rest, call) {
			return true
		}
	}
	return false
}

// sameMemoryType reports whether a value of type a can be the same pointer, map or slice as one of
// type b. An interface can hold any, and nil stands for a type that is not known.
func sameMemoryType(a, b types.Type) bool {
	return a == nil || b == nil || types.IsInterface(a) || types.IsInterface(b) || types.Identical(a.Underlying(), b.Underlying())
}

// typeAtDepth reports whether depth loads from a value of type t can yield a value of type want.
func typeAtDepth(t types.Type, depth int, want types.Type) bool {
	level := []types.Type{t}
	for range depth {
		var next []types.Type
		for _, t := range level {
			next = append(next, loadedTypes(t)...)
		}
		level = next
	}
	return slices.ContainsFunc(level, func(t types.Type) bool { return sameMemoryType(t, want) })
}

// loadedTypes are the types of the values one load from t can yield: what a pointer, slice or map
// holds, with the fields and elements of a struct or array it holds by value.
func loadedTypes(t types.Type) []types.Type {
	var out []types.Type
	var hold func(t types.Type)
	hold = func(t types.Type) {
		out = append(out, t)
		switch u := t.Underlying().(type) {
		case *types.Struct:
			for f := range u.Fields() {
				hold(f.Type())
			}
		case *types.Array:
			hold(u.Elem())
		}
	}
	switch u := t.Underlying().(type) {
	case *types.Pointer:
		hold(u.Elem())
	case *types.Slice:
		hold(u.Elem())
	case *types.Map:
		hold(u.Elem())
		hold(u.Key())
	case *types.Interface:
		out = append(out, t)
	}
	return out
}

type resultKey struct {
	fn   *ssa.Function
	k    int
	path string
}

// resultQuery is one question of resultPaths and its answers so far.
type resultQuery struct {
	walk    *pathWalk
	answers []paramPath
	have    map[pathVisit]bool
	waiting []func(paramPath)
	marked  bool // cutBelow has settled cutIn
	cutIn   bool
}

// resultPaths gives use the parameters of fn that path p into its result k leads back to, with the
// path that is left from each, by following every return of its body. A result that only contains a
// parameter's memory (a new wrapper around it) leads back to it where p goes through the wrapper.
//
// Each question is walked once. Whoever asks is given the answers there are and then each later one
// as it is found, so a recursive call gets the answers its own function finds after it, and f(x, y)
// that returns f(y, x) finds both. All of it happens before the outermost question returns.
func (w *rootWalk) resultPaths(fn *ssa.Function, k int, p *accessPath, use func(paramPath)) *resultQuery {
	key := resultKey{fn, k, p.keyOf()}
	q, known := w.results[key]
	if !known {
		q = &resultQuery{have: map[pathVisit]bool{}}
		w.results[key] = q
	}
	if known && !w.solving {
		for _, r := range q.answers {
			use(r)
		}
		return q
	}
	q.waiting = append(q.waiting, use)
	w.waited = append(w.waited, q)
	for _, r := range slices.Clone(q.answers) {
		use(r)
	}
	if known {
		return q
	}
	outermost := !w.solving
	w.solving = true
	q.walk = w.newWalk(func(v ssa.Value, p *accessPath) (done, stop bool) {
		param, ok := v.(*ssa.Parameter)
		if !ok {
			return false, false
		}
		visit := pathVisit{v, p.keyOf(), nil}
		if i := slices.Index(fn.Params, param); i >= 0 && !q.have[visit] {
			q.have[visit] = true
			r := paramPath{i, p}
			q.answers = append(q.answers, r)
			for _, use := range slices.Clone(q.waiting) {
				use(r)
			}
		}
		return true, false
	})
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			if ret, ok := ins.(*ssa.Return); ok && k < len(ret.Results) {
				q.walk.walk(ret.Results[k], p, ret)
			}
		}
	}
	if outermost {
		w.solving = false
		for _, q := range w.waited {
			q.waiting = nil
		}
		w.waited = nil
	}
	return q
}

// cutBelow reports whether pw, or a walk of a callee's result it went into, stopped on its budget.
func (pw *pathWalk) cutBelow() bool {
	if pw.cut {
		return true
	}
	for _, q := range pw.asked {
		if !q.marked {
			q.marked = true
			q.cutIn = q.walk.cutBelow()
		}
		if q.cutIn {
			return true
		}
	}
	return false
}

// root follows v back through derivations, loads and call results to one of roots.
func (w *rootWalk) root(v ssa.Value, roots map[ssa.Value]string) (ssa.Value, bool) {
	var found ssa.Value
	pw := w.newWalk(func(v ssa.Value, _ *accessPath) (done, stop bool) {
		if _, ok := roots[v]; ok {
			found = v
			return true, true
		}
		return false, false
	})
	ok := pw.walk(v, nil, nil)
	if !ok && pw.cutBelow() {
		w.cut = true
	}
	return found, ok
}

// valueParts returns the paths to the pointers, maps, slices and interfaces that a value of type t
// is made of, each with its type: the value itself, or for a struct or array the ones in it.
func valueParts(t types.Type) []valuePart {
	switch u := t.Underlying().(type) {
	case *types.Struct:
		var out []valuePart
		for i := range u.NumFields() {
			for _, part := range valueParts(u.Field(i).Type()) {
				out = append(out, valuePart{part.path.before(stepField, i, nil), part.t})
			}
		}
		return out
	case *types.Array:
		var out []valuePart
		for _, part := range valueParts(u.Elem()) {
			out = append(out, valuePart{part.path.before(stepElem, 0, nil), part.t})
		}
		return out
	case *types.Basic:
		if u.Kind() != types.UnsafePointer {
			return nil
		}
	}
	return []valuePart{{nil, t}}
}

type valuePart struct {
	path *accessPath
	t    types.Type
}
