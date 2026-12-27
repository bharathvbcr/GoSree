package ownership

import (
	"go/token"
	"go/types"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// Where in a value there is memory of the parameters of the function that made it. The graph does not tell the fields
// of a struct apart, nor what was in one before it was set anew. This does, and answers only where it sees every store:
// what it does not see through holds nothing.

// HeldPlace says that a value, a result of a function, holds memory of parameters at Path: "*" is what a pointer, map
// or slice leads to, ".2" a field, and "[]" the elements. "*.2" is field 2 of the struct a pointer leads to.
type HeldPlace struct {
	Result int
	Path   string
	// From are the parameters, as bits. While a function is looked at it may be 0: what is there was not decided yet, as
	// v.Tags is in v.Tags = append(v.Tags, t), or it is nil.
	From uint64
}

// startsWith reports whether the place path is prefix, or in it or behind it.
func startsWith(path, prefix string) bool {
	rest, ok := strings.CutPrefix(path, prefix)
	return ok && (rest == "" || strings.ContainsAny(rest[:1], ".[*"))
}

// maxHeldSteps bounds the work for one function, and maxHeldPlaces what is said of one value.
const (
	maxHeldSteps  = 4000
	maxHeldPlaces = 32
)

// heldPlaces returns where the results of fn, called with parameters that nothing else writes, hold memory of them on
// every way through fn. It returns nil if fn may give each caller something else: it writes a parameter, or claims
// something by an atomic operation.
func (st *state) heldPlaces(fn *ssa.Function) []HeldPlace {
	fn = fillBody(fn)
	if out, ok := st.held[fn]; ok {
		return out
	}
	if len(fn.Blocks) == 0 {
		var f FuncFact
		if obj := ssaFuncObj(fn); obj != nil && obj.Pkg() != nil && obj.Pkg() != st.pass.Pkg && st.pass.ImportObjectFact(obj, &f) {
			return f.Held
		}
		return nil
	}
	if st.held == nil {
		st.held = map[*ssa.Function][]HeldPlace{}
	}
	st.held[fn] = nil // for a function that calls itself
	if fn.Parent() != nil || st.mayClaim(fn, map[*ssa.Function]bool{}) {
		return nil
	}
	w := &heldWalk{st: st, active: map[ssa.Value]bool{}}
	var out []HeldPlace
	for k := range fn.Signature.Results().Len() {
		held, _ := w.inResult(st.graphOf(fn), fn, k)
		for _, h := range held {
			if h.Result = k; h.From != 0 {
				out = append(out, h)
			}
		}
	}
	if w.steps > maxHeldSteps {
		return nil
	}
	st.held[fn] = out
	return out
}

// mayClaim reports whether fn, or a function that it calls, is not seen to give each caller the same: it changes something
// by sync/atomic, tries a lock, or gives memory to a function that is not in sight and may do so.
func (st *state) mayClaim(fn *ssa.Function, seen map[*ssa.Function]bool) bool {
	if seen[fn] {
		return false
	}
	seen[fn] = true
	found := false
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		if mc, ok := ins.(*ssa.MakeClosure); ok {
			found = found || st.mayClaim(mc.Fn.(*ssa.Function), seen)
		}
		call, ok := ins.(ssa.CallInstruction)
		if !ok || found {
			return
		}
		cc := call.Common()
		callee := cc.StaticCallee()
		if _, builtin := cc.Value.(*ssa.Builtin); builtin || rangeOverFuncClosure(cc) != nil && callee == nil {
			return
		}
		if callee == nil && fn.Parent() != nil && len(fn.Params) == 1 && cc.Value == fn.Params[0] {
			return // fn is an iterator, and this is the body of the loop
		}
		if callee == nil {
			targets, _, complete, _ := st.interfaceCallTargets(fn, cc)
			found = !complete || slices.ContainsFunc(targets, func(m *ssa.Function) bool { return st.mayClaim(m, seen) })
			return
		}
		body := fillBody(callee)
		if len(body.Blocks) > 0 {
			found = st.mayClaim(body, seen)
			return
		}
		pkg := ""
		if obj := ssaFuncObj(callee); obj != nil && obj.Pkg() != nil {
			pkg = obj.Pkg().Path()
		}
		switch {
		case pkg == "sync/atomic":
			found = !strings.HasPrefix(callee.Name(), "Load")
		case pkg == "sync":
			found = strings.HasPrefix(callee.Name(), "Try")
		case pkg == "slices" || pkg == "maps" || ordersNothing[pkg]:
		default:
			found = len(st.heldPlaces(callee)) == 0 &&
				slices.ContainsFunc(cc.Args, func(a ssa.Value) bool { return !st.cls.Shareable(a.Type()) })
		}
	})
	return found
}

// heldWalk answers where values hold memory of the parameters of the function they are in.
type heldWalk struct {
	st     *state
	active map[ssa.Value]bool
	steps  int
	// captured: what a variable that the function captured leads to counts as memory of parameter 0, and that of a
	// parameter does not. It is for a literal that is run on several goroutines.
	captured func(fv *ssa.FreeVar) bool
}

// inResult is of for result k of fn, a function or a literal in g.
func (w *heldWalk) inResult(g *graph, fn *ssa.Function, k int) ([]HeldPlace, bool) {
	var vals []ssa.Value
	for _, b := range fn.Blocks {
		if ret, ok := lastInstr(b).(*ssa.Return); ok && k < len(ret.Results) {
			vals = append(vals, ret.Results[k])
		}
	}
	return w.each(g, vals)
}

// each returns the places that all of vals hold. nothing is for values that are nil, or that are being asked for.
func (w *heldWalk) each(g *graph, vals []ssa.Value) (out []HeldPlace, nothing bool) {
	nothing = true
	for _, v := range vals {
		held, none := w.of(g, v)
		if none {
			continue
		}
		if nothing {
			out, nothing = held, false
		} else {
			out = inBoth(out, held)
		}
	}
	return out, nothing
}

// inBoth returns the places that are in a and in b, or behind one of the other.
func inBoth(a, b []HeldPlace) []HeldPlace {
	var out []HeldPlace
	for _, p := range a {
		for _, q := range b {
			var at string
			switch {
			case p.Path == q.Path || startsWith(p.Path, q.Path+"*"):
				at = p.Path
			case startsWith(q.Path, p.Path+"*"):
				at = q.Path
			default:
				continue
			}
			out = append(out, HeldPlace{Path: at, From: p.From | q.From})
		}
	}
	return out
}

// all returns the places in a value of type t, all of whose memory is that of the parameters from.
func (w *heldWalk) all(t types.Type, from uint64) []HeldPlace {
	var out []HeldPlace
	var add func(t types.Type, path string)
	add = func(t types.Type, path string) {
		if len(out) >= maxHeldPlaces || w.st.cls.Shareable(t) {
			return
		}
		switch u := t.Underlying().(type) {
		case *types.Struct:
			for i := range u.NumFields() {
				add(u.Field(i).Type(), path+"."+strconv.Itoa(i))
			}
		case *types.Array:
			add(u.Elem(), path+"[]")
		case *types.Pointer, *types.Map, *types.Slice, *types.Interface:
			out = append(out, HeldPlace{Path: path, From: from})
		}
	}
	add(t, "")
	return out
}

// behind returns the places of held, those of one value, that are at path in it, for the value there of type t.
func (w *heldWalk) behind(held []HeldPlace, path string, t types.Type) []HeldPlace {
	var out []HeldPlace
	for _, h := range held {
		if startsWith(h.Path, path) {
			out = append(out, HeldPlace{Path: h.Path[len(path):], From: h.From})
		} else if startsWith(path, h.Path+"*") {
			return w.all(t, h.From)
		}
	}
	return out
}

func under(prefix string, held []HeldPlace) []HeldPlace {
	out := slices.Clone(held)
	for i := range out {
		out[i].Path = prefix + out[i].Path
	}
	return out
}

// whole returns the parameters whose memory held says a value is, if it is that and not only holds some.
func whole(held []HeldPlace) (from uint64, ok bool) {
	for _, h := range held {
		if h.Path == "" && h.From != 0 {
			return h.From, true
		}
	}
	return 0, false
}

// of returns where v holds memory of the parameters of g's function, or of what w.captured says. nothing is as for
// each. The value that a pointer leads to is behind a "*".
func (w *heldWalk) of(g *graph, v ssa.Value) (held []HeldPlace, nothing bool) {
	if v == nil {
		return nil, false
	}
	if c, ok := v.(*ssa.Const); ok {
		return nil, c.IsNil()
	}
	if w.active[v] {
		return nil, true
	}
	if w.steps++; w.steps > maxHeldSteps {
		return nil, false
	}
	w.active[v] = true
	defer delete(w.active, v)
	only := func(held []HeldPlace) ([]HeldPlace, bool) { return held, false }
	part := func(x ssa.Value, path string) ([]HeldPlace, bool) {
		held, nothing := w.of(g, x)
		held = w.behind(held, path, v.Type())
		undecided := len(held) > 0 && !slices.ContainsFunc(held, func(h HeldPlace) bool { return h.Path != "" || h.From != 0 })
		return held, nothing || undecided
	}
	// at is part for the memory at path behind x, which v points to.
	at := func(x ssa.Value, path string) ([]HeldPlace, bool) {
		held, nothing := w.of(g, x)
		if from, ok := whole(held); ok {
			return only([]HeldPlace{{Path: "", From: from}})
		}
		return under("*", w.behind(held, "*"+path, pointedTo(v.Type()))), nothing
	}
	switch x := v.(type) {
	case *ssa.Parameter:
		if x.Parent() == g.fn {
			i := slices.Index(g.fn.Params, x)
			if w.captured != nil || i >= 64 {
				return nil, false
			}
			return only(w.all(x.Type(), 1<<i))
		}
		if a := g.inlinedArgs[x]; a != nil {
			return w.of(g, a)
		}
		if site := g.inlineCallee[x.Parent()]; site != nil && site.isRange {
			return only(w.yielded(g, site.call.Call.Value, slices.Index(x.Parent().Params, x), x.Type()))
		}
	case *ssa.FreeVar:
		if x.Parent() == g.fn && w.captured != nil {
			if w.captured(x) {
				return only([]HeldPlace{{Path: "", From: 1}})
			}
			return nil, false
		}
		return w.each(g, bindingsOf(x))
	case *ssa.Alloc:
		return only(under("*", w.stored(g, x)))
	case *ssa.MakeMap, *ssa.MakeSlice:
		return only(under("*", w.stored(g, x)))
	case *ssa.UnOp:
		if x.Op == token.MUL {
			return part(x.X, "*")
		}
	case *ssa.FieldAddr:
		return at(x.X, "."+strconv.Itoa(x.Field))
	case *ssa.IndexAddr:
		if w.sameForAll(g, x.Index, nil) {
			return at(x.X, "[]")
		}
	case *ssa.Slice:
		return w.of(g, x.X)
	case *ssa.Phi:
		return w.each(g, x.Edges)
	case *ssa.ChangeType:
		return w.of(g, x.X)
	case *ssa.ChangeInterface:
		return w.of(g, x.X)
	case *ssa.MakeInterface:
		if _, isStruct := x.X.Type().Underlying().(*types.Struct); !isStruct {
			return w.of(g, x.X)
		}
	case *ssa.TypeAssert:
		if !x.CommaOk {
			return w.of(g, x.X)
		}
	case *ssa.Field:
		return part(x.X, "."+strconv.Itoa(x.Field))
	case *ssa.Lookup:
		if !x.CommaOk && w.sameForAll(g, x.Index, nil) {
			return part(x.X, "*[]")
		}
	case *ssa.Call:
		return w.result(g, x, 0)
	case *ssa.Extract:
		switch t := x.Tuple.(type) {
		case *ssa.Call:
			return w.result(g, t, x.Index)
		case *ssa.TypeAssert:
			if x.Index == 0 {
				return w.of(g, t.X)
			}
		case *ssa.Lookup:
			if x.Index == 0 && w.sameForAll(g, t.Index, nil) {
				return part(t.X, "*[]")
			}
		case *ssa.Next:
			if r, ok := t.Iter.(*ssa.Range); ok && x.Index == 2 {
				return part(r.X, "*[]")
			}
		}
	}
	return nil, false
}

// copiesElements are functions whose result is new, and has the elements of the argument.
var copiesElements = map[string]bool{
	"slices.Clone": true, "slices.Collect": true, "slices.Sorted": true, "slices.SortedFunc": true,
	"slices.SortedStableFunc": true, "maps.Clone": true, "maps.Collect": true,
}

// result is of for result k of call.
func (w *heldWalk) result(g *graph, call *ssa.Call, k int) ([]HeldPlace, bool) {
	if site := g.inlineSites[call]; site != nil {
		return w.inResult(g, site.callee, k)
	}
	held, nothing := w.returnedBy(g, call, k)
	if len(held) == 0 {
		return held, nothing
	}
	// What is put there after the call.
	for _, v := range resultsOf(call, k) {
		if _, isStruct := v.Type().Underlying().(*types.Struct); isStruct {
			continue // what is stored is stored in a variable
		}
		stores, ok := w.stores(g, v, "*", map[ssa.Value]bool{}, nil)
		if !ok {
			return nil, false
		}
		held = slices.DeleteFunc(slices.Clone(held), func(h HeldPlace) bool { return setElsewhere(stores, h.Path) })
	}
	return held, nothing
}

// returnedBy is result as it is when call, which is not of a literal that is called in place, returns.
func (w *heldWalk) returnedBy(g *graph, call *ssa.Call, k int) ([]HeldPlace, bool) {
	st := w.st
	args := call.Call.Args
	if b, ok := call.Call.Value.(*ssa.Builtin); ok {
		if b.Name() != "append" {
			return nil, false
		}
		// The elements are those of both. The slice may be a new one.
		var out []HeldPlace
		nothing := true
		for _, a := range args {
			held, none := w.of(g, a)
			if none {
				continue
			}
			held = under("*[]", w.behind(held, "*[]", pointedTo(call.Type())))
			if nothing {
				out, nothing = held, false
			} else {
				out = inBoth(out, held)
			}
		}
		return out, nothing
	}
	if call.Call.IsInvoke() {
		targets, _, complete, _ := st.interfaceCallTargets(call.Parent(), &call.Call)
		if !complete || len(targets) != 1 {
			return nil, false
		}
		return w.fromCallee(g, targets[0], k, append([]ssa.Value{call.Call.Value}, args...)), false
	}
	callee := call.Call.StaticCallee()
	if callee == nil {
		return nil, false
	}
	if obj := ssaFuncObj(callee); obj != nil && copiesElements[obj.FullName()] {
		elem := pointedTo(call.Type())
		if seq, ok := args[0].Type().Underlying().(*types.Signature); ok {
			yield := seq.Params().At(0).Type().Underlying().(*types.Signature)
			return under("*[]", w.yielded(g, args[0], yield.Params().Len()-1, elem)), false
		}
		held, nothing := w.of(g, args[0])
		return under("*[]", w.behind(held, "*[]", elem)), nothing
	}
	return w.fromCallee(g, callee, k, args), false
}

// fromCallee is of for result k of callee, called with args.
func (w *heldWalk) fromCallee(g *graph, callee *ssa.Function, k int, args []ssa.Value) []HeldPlace {
	for i := range args {
		if w.st.summary(callee).writes(i) {
			return nil
		}
	}
	return w.given(g, w.st.heldPlaces(callee), k, args)
}

// given returns the places of held, those of a callee, that are in result k when it is called with args: only where each
// argument they come from is memory of g's parameters itself, and where nothing else that is passed may be another one for
// each caller.
func (w *heldWalk) given(g *graph, held []HeldPlace, k int, args []ssa.Value) []HeldPlace {
	if !slices.ContainsFunc(held, func(h HeldPlace) bool { return h.Result == k }) || !w.sameArgs(g, args) {
		return nil
	}
	var out []HeldPlace
	for _, h := range held {
		if h.Result != k {
			continue
		}
		var from uint64
		all := true
		for i, a := range args {
			if i < 64 && h.From&(1<<i) != 0 {
				argHeld, _ := w.of(g, a)
				f, ok := whole(argHeld)
				from, all = from|f, all && ok
			}
		}
		if all {
			out = append(out, HeldPlace{Path: h.Path, From: from})
		}
	}
	return out
}

// sameArgs reports whether what is passed by args to choose a part of others, a number, a string or a function, is the
// same for all callers.
func (w *heldWalk) sameArgs(g *graph, args []ssa.Value) bool {
	return !slices.ContainsFunc(args, func(a ssa.Value) bool {
		if _, plain := a.(*ssa.Function); plain || !isFunc(a.Type()) && !w.st.cls.Shareable(a.Type()) {
			return false
		}
		held, _ := w.of(g, a)
		_, ok := whole(held)
		return !ok && !w.sameForAll(g, a, nil)
	})
}

// yielded is of for argument i, of type t, of what the iterator seq calls: one of package slices or maps, or one that a
// function of this package makes of its parameters.
func (w *heldWalk) yielded(g *graph, seq ssa.Value, i int, t types.Type) []HeldPlace {
	call, ok := seq.(*ssa.Call)
	if !ok || call.Call.StaticCallee() == nil {
		return nil
	}
	callee := call.Call.StaticCallee()
	args := call.Call.Args
	if obj := ssaFuncObj(callee); obj != nil {
		value := -1
		switch obj.FullName() {
		case "slices.Values", "maps.Values":
			value = 0
		case "slices.All", "slices.Backward", "maps.All":
			value = 1
		}
		if value >= 0 {
			if i != value {
				return nil
			}
			held, _ := w.of(g, args[0])
			return w.behind(held, "*[]", t)
		}
	}
	fn := fillBody(callee)
	if len(fn.Blocks) != 1 || w.captured != nil || w.active[seq] {
		return nil
	}
	ret, ok := lastInstr(fn.Blocks[0]).(*ssa.Return)
	if !ok || len(ret.Results) != 1 {
		return nil
	}
	if to, ok := ret.Results[0].(*ssa.ChangeType); ok {
		ret = &ssa.Return{Results: []ssa.Value{to.X}}
	}
	mc, ok := ret.Results[0].(*ssa.MakeClosure)
	if !ok {
		return nil
	}
	body := mc.Fn.(*ssa.Function)
	var vals []ssa.Value
	ssautil.ForEachInstr(body, func(ins ssa.Instruction) {
		if c, ok := ins.(*ssa.Call); ok && len(body.Params) == 1 && c.Call.Value == body.Params[0] && i < len(c.Call.Args) {
			vals = append(vals, c.Call.Args[i])
		}
	})
	w.active[seq] = true
	defer delete(w.active, seq)
	held, _ := w.each(w.st.graphOf(fn), vals)
	return w.given(g, held, 0, args)
}

// sameForAll reports whether v, an index or a key, is made only of constants, of what is read from the parameters or
// from what w.captured says, and of what a loop counts. Else each caller may get another element.
func (w *heldWalk) sameForAll(g *graph, v ssa.Value, seen map[ssa.Value]bool) bool {
	if seen[v] {
		return true
	}
	if w.steps++; w.steps > maxHeldSteps {
		return false
	}
	if seen == nil {
		seen = map[ssa.Value]bool{}
	}
	seen[v] = true
	same := func(v ssa.Value) bool { return w.sameForAll(g, v, seen) }
	// shared reports whether v is memory that all callers have.
	shared := func(v ssa.Value) bool {
		held, _ := w.of(g, v)
		_, ok := whole(held)
		return ok
	}
	switch x := v.(type) {
	case *ssa.Const:
		return true
	case *ssa.Parameter:
		switch site := g.inlineCallee[x.Parent()]; {
		case x.Parent() == g.fn:
			return w.captured == nil
		case site == nil:
			return false
		case site.isRange:
			call, ok := site.call.Call.Value.(*ssa.Call)
			if !ok || call.Call.StaticCallee() == nil {
				return false
			}
			obj := ssaFuncObj(call.Call.StaticCallee())
			return obj != nil && obj.Pkg() != nil && (obj.Pkg().Path() == "slices" || obj.Pkg().Path() == "maps") &&
				len(call.Call.Args) == 1 && shared(call.Call.Args[0])
		}
		return g.inlinedArgs[x] != nil && same(g.inlinedArgs[x])
	case *ssa.Phi:
		return !slices.ContainsFunc(x.Edges, func(e ssa.Value) bool { return !same(e) })
	case *ssa.BinOp:
		return same(x.X) && same(x.Y)
	case *ssa.Convert:
		return same(x.X)
	case *ssa.ChangeType:
		return same(x.X)
	case *ssa.MakeInterface:
		return same(x.X)
	case *ssa.UnOp:
		if x.Op != token.MUL {
			return x.Op != token.ARROW && same(x.X)
		}
		if shared(x.X) {
			return true
		}
		vals, ok := w.st.loadedLocal(g, x)
		return ok && len(vals) > 0 && !slices.ContainsFunc(vals, func(v ssa.Value) bool { return !same(v) })
	case *ssa.Field:
		return same(x.X)
	case *ssa.Lookup:
		return shared(x.X) && same(x.Index)
	case *ssa.Extract:
		switch t := x.Tuple.(type) {
		case *ssa.Next:
			r, ok := t.Iter.(*ssa.Range)
			return ok && (shared(r.X) || same(r.X))
		case *ssa.Lookup:
			return shared(t.X) && same(t.Index)
		}
	case *ssa.Call:
		if b, ok := x.Call.Value.(*ssa.Builtin); ok && slices.Contains([]string{"len", "cap", "min", "max"}, b.Name()) {
			return !slices.ContainsFunc(x.Call.Args, func(a ssa.Value) bool { return !same(a) && !shared(a) })
		}
	}
	return false
}

// heldStore is a store to a place of some memory, and what is stored there holds.
type heldStore struct {
	path string
	held []HeldPlace
}

// stored returns where the memory that p, made in g's function, leads to holds memory of the parameters. A place that
// is stored to more than once holds it only if each store there puts it there: which is the last is not looked at.
func (w *heldWalk) stored(g *graph, p ssa.Value) []HeldPlace {
	stores, ok := w.stores(g, p, "", map[ssa.Value]bool{}, nil)
	if !ok {
		return nil
	}
	var out []HeldPlace
	for _, s := range stores {
		for _, h := range under(s.path, s.held) {
			if !setElsewhere(stores, h.Path) && len(out) < maxHeldPlaces && !slices.Contains(out, h) {
				out = append(out, h)
			}
		}
	}
	return out
}

// setElsewhere reports whether one of stores puts something at path that is not known to be memory of the parameters.
func setElsewhere(stores []heldStore, path string) bool {
	return slices.ContainsFunc(stores, func(o heldStore) bool {
		return startsWith(path, o.path) && !slices.ContainsFunc(o.held, func(q HeldPlace) bool { return startsWith(path, o.path+q.Path) })
	})
}

// stores returns all stores to what p leads to, whose place there is path, and whether that is all of them.
func (w *heldWalk) stores(g *graph, p ssa.Value, path string, seen map[ssa.Value]bool, out []heldStore) ([]heldStore, bool) {
	if seen[p] {
		return out, true
	}
	seen[p] = true
	refs := p.Referrers()
	if refs == nil {
		return out, false
	}
	ok := true
	track := func(v ssa.Value, path string) {
		if ok {
			out, ok = w.stores(g, v, path, seen, out)
		}
	}
	put := func(path string, v ssa.Value) {
		held, nothing := w.of(g, v)
		// A field that is set to nil holds nothing. For a variable, nil is one of the values it may have.
		if _, isConst := v.(*ssa.Const); nothing && (!isConst || path == "") {
			held = []HeldPlace{{}}
		}
		out = append(out, heldStore{path, held})
	}
	for _, ref := range *refs {
		if w.steps++; w.steps > maxHeldSteps || !ok {
			return out, false
		}
		switch x := ref.(type) {
		case *ssa.DebugRef, *ssa.BinOp, *ssa.UnOp, *ssa.Lookup, *ssa.Range:
		case *ssa.FieldAddr:
			track(x, path+"."+strconv.Itoa(x.Field))
		case *ssa.IndexAddr:
			track(x, path+"[]")
		case *ssa.Slice:
			track(x, path)
		case *ssa.Phi:
			track(x, path)
		case *ssa.ChangeType:
			track(x, path)
		case *ssa.MakeInterface:
			track(x, path)
		case *ssa.MapUpdate:
			if x.Map == p {
				put(path+"[]", x.Value)
			}
			ok = ok && x.Value != p && x.Key != p // it can be found there
		case *ssa.Store:
			if x.Addr == p {
				put(path, x.Val)
			}
			if x.Val != p {
				continue
			}
			places, known := w.st.placesOf(nil, x.Addr)
			ok = ok && known
			for _, l := range places {
				uses := w.st.usesOfLocal(l.alloc)
				ok = ok && uses.known && !uses.kept
				for _, load := range uses.loads {
					if slices.Equal(load.path, l.path) {
						track(load.load, path)
					} else if overlap(load.path, l.path) {
						ok = false
					}
				}
			}
		case *ssa.MakeClosure:
			for j, b := range x.Bindings {
				if b == p {
					track(x.Fn.(*ssa.Function).FreeVars[j], path)
				}
			}
		case *ssa.Return:
			if x.Parent().Parent() == nil {
				continue
			}
			calls, known := callsOf(x.Parent())
			ok = ok && known
			for i, r := range x.Results {
				for _, c := range calls {
					if r == p {
						for _, v := range resultsOf(c, i) {
							track(v, path)
						}
					}
				}
			}
		case *ssa.Call:
			var more []heldStore
			more, ok = w.passed(g, x, p, path, seen)
			out = append(out, more...)
		default:
			return out, false
		}
	}
	return out, ok
}

// passed is stores for the call of a function that is given p.
func (w *heldWalk) passed(g *graph, call *ssa.Call, p ssa.Value, path string, seen map[ssa.Value]bool) ([]heldStore, bool) {
	args := call.Call.Args
	if b, ok := call.Call.Value.(*ssa.Builtin); ok {
		if b.Name() == "copy" && args[0] == p {
			return []heldStore{{path: path + "[]"}}, true
		}
		if b.Name() == "append" && args[0] == p {
			return w.stores(g, call, path, seen, nil) // it may be the same array
		}
		return nil, true
	}
	if mc, ok := call.Call.Value.(*ssa.MakeClosure); ok {
		var out []heldStore
		for i, a := range args {
			if a == p {
				more, ok := w.stores(g, mc.Fn.(*ssa.Function).Params[i], path, seen, nil)
				if out = append(out, more...); !ok {
					return nil, false
				}
			}
		}
		return out, true
	}
	var targets []*ssa.Function
	if call.Call.IsInvoke() {
		found, _, complete, _ := w.st.interfaceCallTargets(call.Parent(), &call.Call)
		if !complete {
			return nil, false
		}
		targets, args = found, append([]ssa.Value{call.Call.Value}, args...)
	} else if callee := call.Call.StaticCallee(); callee != nil {
		targets = []*ssa.Function{callee}
	}
	var out []heldStore
	for i, a := range args {
		if a != p {
			continue
		}
		for _, fn := range targets {
			if sum := w.st.summary(fn); !sum.writes(i) && !sum.leaks(i) {
				continue
			}
			fn = fillBody(fn)
			if i >= len(fn.Params) || len(fn.Blocks) == 0 || w.captured != nil || w.active[fn.Params[i]] {
				return nil, false
			}
			w.active[fn.Params[i]] = true
			inside, ok := w.stores(w.st.graphOf(fn), fn.Params[i], path, map[ssa.Value]bool{}, nil)
			delete(w.active, fn.Params[i])
			if !ok {
				return nil, false
			}
			for _, s := range inside {
				s.held = w.given(g, s.held, 0, args)
				out = append(out, s)
			}
		}
	}
	return out, len(targets) > 0
}

// heldWrite looks for a write to memory that a value has from elsewhere.
type heldWrite struct {
	st     *state
	g      *graph
	w      *heldWalk
	root   ssa.Value // the value
	place  string    // where in it
	active map[ssa.Value]bool
	// read is the instruction that last read what is at place, for the value that was asked about.
	read ssa.Instruction
}

// maxHeldPlace is how long a place may be that writesHeld follows into a call. Behind that nothing is said to be written.
const maxHeldPlace = 200

// heldAsk is a question of heldWrite.does: whether fn writes memory at place of its parameter i.
type heldAsk struct {
	fn    *ssa.Function
	i     int
	place string
}

// writesHeld reports whether the function of g, after ins, or from its start if ins is nil, writes memory that v leads to
// at one of places, before it puts something else there. places hold in v, as HeldPlace.Path. asked has the
// answers for the functions that it calls, each looked at once, and false for one that is being looked at.
func (st *state) writesHeld(g *graph, ins ssa.Instruction, v ssa.Value, places []string, captured func(*ssa.FreeVar) bool, asked map[heldAsk]bool) bool {
	w := &heldWalk{st: st, active: map[ssa.Value]bool{}, captured: captured}
	h := &heldWrite{st: st, g: g, w: w, root: v, active: map[ssa.Value]bool{}}
	// A literal that is run later, or several times, may put something else there.
	for _, fn := range g.funcs() {
		later := false
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			if mc, ok := ins.(*ssa.MakeClosure); ok && !g.inlinedMCs[mc] {
				later = later || slices.ContainsFunc(mc.Bindings, func(b ssa.Value) bool { _, ok := h.behind(b); return ok })
			}
		})
		if later {
			return false
		}
	}
	for _, h.place = range places {
		var writes, sets []ssa.Instruction
		for _, fn := range g.funcs() {
			ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
				h.read = nil
				switch h.does(ins, asked) {
				case writesThere:
					// Once it is read, it does not matter what is put there.
					if h.read != nil {
						ins = h.read
					}
					writes = append(writes, ins)
				case setsAnew:
					sets = append(sets, ins)
				}
			})
		}
		for _, write := range writes {
			if h.reaches(ins, write, sets) {
				return true
			}
		}
	}
	return false
}

const (
	writesThere = 1 + iota // memory at the place
	setsAnew               // the place itself
)

// does tells what ins does with the memory at h.place.
func (h *heldWrite) does(ins ssa.Instruction, asked map[heldAsk]bool) int {
	// A pointer on the way to the place that is put where it is not followed: what is stored through that is not seen.
	var kept ssa.Value
	switch x := ins.(type) {
	case *ssa.Store:
		kept = x.Val
	case *ssa.MapUpdate:
		kept = x.Value
	}
	if from, ok := h.leadsTo(kept); ok && startsWith(h.place, from) {
		if s, isStore := ins.(*ssa.Store); !isStore {
			return setsAnew
		} else if at, ok := h.behind(s.Addr); !ok || at+"*" != from {
			return setsAnew
		}
	}
	for _, acc := range accessesOf(ins) {
		if acc.kind != accessWrite || acc.grows {
			continue
		}
		at, ok := h.behind(acc.addr)
		if !ok {
			continue
		}
		if startsWith(at, h.place+"*") {
			if h.inVariable(acc.addr) {
				continue
			}
			if _, guarded := h.st.slotOf(acc.addr); guarded {
				continue
			}
			return writesThere
		}
		if s, isStore := ins.(*ssa.Store); isStore {
			if from, ok := h.value(s.Val); ok && from == at {
				continue // the value is put in its variable
			}
		} else {
			at += "[]"
		}
		if startsWith(h.place, at) {
			return setsAnew
		}
	}
	call, ok := ins.(*ssa.Call)
	if !ok || h.g.inlineSites[call] != nil {
		return 0
	}
	callee := call.Call.StaticCallee()
	if callee == nil {
		return 0
	}
	does := 0
	for i, a := range call.Call.Args {
		at, ok := h.behind(a)
		if !ok {
			continue
		}
		if sum := h.st.summary(callee); !sum.writes(i) {
			if sum.leaks(i) && startsWith(h.place, at) {
				does = setsAnew
			}
			continue
		}
		if startsWith(at, h.place+"*") {
			if h.inVariable(a) {
				continue
			}
			return writesThere
		}
		if !startsWith(h.place, at) {
			continue
		}
		does = setsAnew
		if fn := fillBody(callee); len(fn.Blocks) > 0 && i < len(fn.Params) {
			ask := heldAsk{fn, i, "*" + h.place[len(at):]}
			// A function that calls itself with a pointer to what it was given has a new place each time.
			if _, ok := asked[ask]; !ok && len(ask.place) <= maxHeldPlace {
				asked[ask] = false
				asked[ask] = h.st.writesHeld(h.st.graphOf(fn), nil, fn.Params[i], []string{ask.place}, func(*ssa.FreeVar) bool { return false }, asked)
			}
			if asked[ask] {
				return writesThere
			}
		}
	}
	return does
}

// inVariable reports whether addr points into a variable, which has a copy of what it was set to.
func (h *heldWrite) inVariable(addr ssa.Value) bool {
	switch x := addr.(type) {
	case *ssa.Alloc:
		return true
	case *ssa.FieldAddr:
		return h.inVariable(x.X)
	case *ssa.IndexAddr:
		return h.inVariable(x.X)
	case *ssa.FreeVar:
		b := h.g.inlinedBindings[x]
		return b != nil && h.inVariable(b)
	case *ssa.Parameter:
		a := h.g.inlinedArgs[x]
		return a != nil && h.inVariable(a)
	}
	return false
}

// leadsTo is behind for a value that need not be a pointer, a map or a slice.
func (h *heldWrite) leadsTo(v ssa.Value) (string, bool) {
	if v == nil || h.st.cls.Shareable(v.Type()) {
		return "", false
	}
	switch v.Type().Underlying().(type) {
	case *types.Pointer, *types.Map, *types.Slice, *types.Interface:
		return h.behind(v)
	}
	return "", false
}

// behind returns the place that v, a pointer, map or slice, leads to. ok is false if it is not known to be in h.root.
func (h *heldWrite) behind(v ssa.Value) (at string, ok bool) {
	if h.active[v] {
		return "", false
	}
	h.active[v] = true
	defer delete(h.active, v)
	switch x := v.(type) {
	case *ssa.FieldAddr:
		at, ok = h.behind(x.X)
		return at + "." + strconv.Itoa(x.Field), ok
	case *ssa.IndexAddr:
		if !h.w.sameForAll(h.g, x.Index, nil) {
			return "", false
		}
		at, ok = h.behind(x.X)
		return at + "[]", ok
	case *ssa.Alloc:
		var in ssa.Value // what is in the variable
		for _, s := range h.st.usesOfLocal(x).stores {
			if len(s.path) == 0 {
				if in != nil {
					return "", false
				}
				in = s.val
			}
		}
		if in == nil {
			return "", false
		}
		return h.value(in)
	case *ssa.FreeVar:
		if b := h.g.inlinedBindings[x]; b != nil {
			return h.behind(b)
		}
		return "", false
	}
	at, ok = h.value(v)
	return at + "*", ok
}

// value returns the place in h.root that v is read from.
func (h *heldWrite) value(v ssa.Value) (at string, ok bool) {
	if v == h.root {
		return "", true
	}
	switch v.(type) {
	case *ssa.UnOp, *ssa.Lookup, *ssa.Extract:
		defer func() {
			if ok && at == h.place {
				h.read = v.(ssa.Instruction)
			}
		}()
	}
	in := func(x ssa.Value, path string) (string, bool) {
		at, ok := h.value(x)
		return at + path, ok
	}
	element := func(m, key ssa.Value) (string, bool) {
		if !h.w.sameForAll(h.g, key, nil) {
			return "", false
		}
		return in(m, "*[]")
	}
	switch x := v.(type) {
	case *ssa.UnOp:
		if x.Op == token.MUL {
			return h.behind(x.X)
		}
	case *ssa.Field:
		return in(x.X, "."+strconv.Itoa(x.Field))
	case *ssa.ChangeType:
		return h.value(x.X)
	case *ssa.ChangeInterface:
		return h.value(x.X)
	case *ssa.MakeInterface:
		return h.value(x.X)
	case *ssa.TypeAssert:
		if !x.CommaOk {
			return h.value(x.X)
		}
	case *ssa.Slice:
		if _, isSlice := x.X.Type().Underlying().(*types.Slice); isSlice {
			return h.value(x.X)
		}
	case *ssa.Parameter:
		if a := h.g.inlinedArgs[x]; a != nil {
			return h.value(a)
		}
	case *ssa.Phi:
		if h.active[x] {
			return "", false
		}
		h.active[x] = true
		defer delete(h.active, x)
		for i, e := range x.Edges {
			from, known := h.value(e)
			pred := x.Block().Preds[i]
			if !known || h.isNilOn(pred, slices.Index(pred.Succs, x.Block()), from) {
				continue
			}
			if ok && from != at {
				return "", false
			}
			at, ok = from, true
		}
		return at, ok
	case *ssa.Lookup:
		if !x.CommaOk {
			return element(x.X, x.Index)
		}
	case *ssa.Extract:
		switch t := x.Tuple.(type) {
		case *ssa.TypeAssert:
			if x.Index == 0 {
				return h.value(t.X)
			}
		case *ssa.Lookup:
			if x.Index == 0 {
				return element(t.X, t.Index)
			}
		case *ssa.Next:
			if r, ok := t.Iter.(*ssa.Range); ok && x.Index == 2 {
				return in(r.X, "*[]")
			}
		}
	}
	return "", false
}

// reaches reports whether write may run after from, or from the start if it is nil, without one of sets between, nor
// where what is on the way to h.place is seen to be nil.
func (h *heldWrite) reaches(from, write ssa.Instruction, sets []ssa.Instruction) bool {
	fn := h.g.fn
	if from != nil {
		// The innermost function that has both.
		for fn = from.Parent(); h.g.siteIn(fn, write) == nil; {
			site := h.g.inlineCallee[fn]
			if site == nil {
				return false
			}
			fn = site.call.Parent()
		}
	}
	stop := map[ssa.Instruction]bool{}
	for _, s := range sets {
		if at := h.g.siteIn(fn, s); at != nil {
			stop[at] = true
		}
	}
	start, target := h.g.siteIn(fn, from), h.g.siteIn(fn, write)
	if stop[start] {
		return false
	}
	seen := map[*ssa.BasicBlock]bool{}
	var walk func(b *ssa.BasicBlock, instrs []ssa.Instruction) bool
	walk = func(b *ssa.BasicBlock, instrs []ssa.Instruction) bool {
		for _, ins := range instrs {
			switch {
			case stop[ins]:
				return false
			case ins == target:
				return true
			}
		}
		for i, next := range b.Succs {
			if !seen[next] && !h.isNilOn(b, i, h.place) {
				if seen[next] = true; walk(next, next.Instrs) {
					return true
				}
			}
		}
		return false
	}
	if start == nil {
		return walk(fn.Blocks[0], fn.Blocks[0].Instrs)
	}
	b := start.Block()
	return walk(b, b.Instrs[slices.Index(b.Instrs, start)+1:])
}

// isNilOn reports whether b goes to its successor i only if what is at place, or on the way to it, is nil.
func (h *heldWrite) isNilOn(b *ssa.BasicBlock, i int, place string) bool {
	branch, ok := lastInstr(b).(*ssa.If)
	if !ok {
		return false
	}
	cmp, ok := branch.Cond.(*ssa.BinOp)
	if !ok || cmp.Op != token.EQL && cmp.Op != token.NEQ {
		return false
	}
	v := cmp.X
	if c, ok := cmp.Y.(*ssa.Const); !ok || !c.IsNil() {
		return false
	}
	at, ok := h.value(v)
	return ok && startsWith(place, at) && (cmp.Op == token.EQL) == (i == 0)
}

// pointedTo returns the type of what a value of type t leads to: what a pointer points to, or an element.
func pointedTo(t types.Type) types.Type {
	switch u := t.Underlying().(type) {
	case *types.Pointer:
		return u.Elem()
	case *types.Map:
		return u.Elem()
	}
	return elemType(t)
}
