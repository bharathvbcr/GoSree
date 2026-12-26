package ownership

import (
	"fmt"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// SAFE008: a callback that may run concurrently with itself (a repeated spawner such as an HTTP
// handler) must not write memory it shares with its other invocations: what it captured, or its
// receiver. Two requests running the handler at once race on that write, and the code that registered
// the handler cannot see it, so the transfer rules do not catch it.
//
// The check starts from the handler body's shared roots and follows them through derivations and
// loads to any write (writeOf) into them. It follows the roots into static calls of this package and
// into closures the body calls directly. At a static call into another package (or to a function
// with no body) it reads the callee's summary instead: passing shared memory to a parameter the
// callee may write is a write. At an interface method call or a dynamic call it cannot see the callee,
// so passing shared, non-shareable memory to one is reported as a possible write. A value a static
// call returns is followed back to the call's arguments: through the callee's returns where its body
// is here, through the links of its summary where it is not (rootWalk). It stops at spawn
// sites (the transfer rules own a goroutine the handler starts). It runs inside the registration's
// transfer check, and each finding points back at the registration. A //gosree:unsafe(SAFE008)
// mutes a finding only when it covers the position the finding is reported at (#109), so a hatch on
// the registration mutes what is reported inside that statement and nothing reported elsewhere.

// The check is bounded in two places, and says so when it reaches either bound: a handler it could
// not check to the end is reported (HandlerWriteCut), never passed as clean. They are variables so a
// test can lower them.
var (
	// handlerStepLimit is how many function bodies one handler's check scans. A body is scanned
	// again only when memory newly found to be shared reaches it.
	handlerStepLimit = 10000
	// rootWalkBudget is how many values one walk back from a value to shared memory visits. The
	// largest walk in the standard library and the reference service visits 110.
	rootWalkBudget = 4096
)

// A frame is a function the check follows the shared memory into. A function go/ssa synthesises (a
// bound-method or instantiation wrapper) has instructions with no source position, so it is followed
// once per call that enters it from source, and a finding in it is reported at that call (site). A
// function with source is one frame however it is reached.
type frame struct {
	fn   *ssa.Function
	site token.Pos
}

// at is where a finding at ins, an instruction of fr.fn, is reported: the instruction's own position,
// else the call that led into this synthesised function, else last (the registration the check
// started from). Never no position: a finding nobody can locate cannot be fixed or hatched, and every
// such finding in a package would be taken for one (reportRelated keys on the position).
func (fr frame) at(ins ssa.Instruction, last token.Pos) token.Pos {
	if p := posOf(ins, ins); p.IsValid() {
		return p
	}
	if fr.site.IsValid() {
		return fr.site
	}
	return last
}

// into is the frame for following a call at ins, an instruction of fr.fn, into callee.
func (fr frame) into(callee *ssa.Function, ins ssa.Instruction, last token.Pos) frame {
	if callee.Synthetic == "" {
		return frame{fn: callee}
	}
	return frame{fn: callee, site: fr.at(ins, last)}
}

// sharedSeed records a root value in a handler frame together with the minimum pointee depth at
// which it becomes shared and the description of the originating handler root.
type sharedSeed struct {
	depth int
	desc  string
}

// sharedClassMap computes the set of equivalence classes in g that are shared in fn, mapping each
// reachable class to the description of the originating handler root. Seeds are visited in a
// deterministic order so diagnostic descriptions are reproducible across runs.
func (g *graph) sharedClassMap(fn *ssa.Function, seeds map[ssa.Value]sharedSeed) map[*node]string {
	classes := map[*node]string{}
	seen := make(map[ssa.Value]bool, len(seeds))
	seedOne := func(v ssa.Value, s sharedSeed) {
		seen[v] = true
		start := nodeAtDepth(g.val(v), s.depth)
		if start == nil {
			return
		}
		for _, c := range g.pointsTo(start) {
			if _, ok := classes[c]; !ok {
				classes[c] = s.desc
			}
		}
	}
	for _, p := range fn.Params {
		if s, ok := seeds[p]; ok {
			seedOne(p, s)
		}
	}
	for _, fv := range fn.FreeVars {
		if s, ok := seeds[fv]; ok {
			seedOne(fv, s)
		}
	}
	if len(seen) < len(seeds) {
		var rest []ssa.Value
		for v := range seeds {
			if !seen[v] {
				rest = append(rest, v)
			}
		}
		slices.SortFunc(rest, func(a, b ssa.Value) int {
			if c := strings.Compare(a.Name(), b.Name()); c != 0 {
				return c
			}
			return strings.Compare(seeds[a].desc, seeds[b].desc)
		})
		for _, v := range rest {
			seedOne(v, seeds[v])
		}
	}
	return classes
}

// localFreshField reports whether v is a direct derivation from loading a single field of a local,
// non-escaping struct *ssa.Alloc where every store to that field stores a freshly allocated value.
// Because Steensgaard unification merges sibling pointer fields of a struct into one pointee class,
// this avoids false positives on a fresh wrapper struct holding both a shared pointer field and a
// fresh pointer field (e.g., &pairBox{shared: h.l, fresh: &loop{}}; b.fresh.runs++), while staying
// conservative whenever the wrapper escapes, is aliased, or is dereferenced further.
func localFreshField(v ssa.Value) bool {
	cur := v
	for {
		switch x := cur.(type) {
		case *ssa.FieldAddr:
			cur = x.X
		case *ssa.IndexAddr:
			cur = x.X
		case *ssa.Field:
			cur = x.X
		case *ssa.Index:
			cur = x.X
		case *ssa.Slice:
			cur = x.X
		case *ssa.ChangeType:
			cur = x.X
		case *ssa.Convert:
			cur = x.X
		case *ssa.MultiConvert:
			cur = x.X
		case *ssa.MakeInterface:
			cur = x.X
		case *ssa.ChangeInterface:
			cur = x.X
		case *ssa.TypeAssert:
			cur = x.X
		case *ssa.UnOp:
			if x.Op != token.MUL {
				return false
			}
			fa, ok := x.X.(*ssa.FieldAddr)
			if !ok {
				return false
			}
			a, ok := fa.X.(*ssa.Alloc)
			if !ok || a.Referrers() == nil {
				return false
			}
			targetField := fa.Field
			stored := false
			for _, ref := range *a.Referrers() {
				if _, isDbg := ref.(*ssa.DebugRef); isDbg {
					continue
				}
				fref, ok := ref.(*ssa.FieldAddr)
				if !ok || fref.X != a || fref.Referrers() == nil {
					return false
				}
				for _, r2 := range *fref.Referrers() {
					switch u := r2.(type) {
					case *ssa.DebugRef:
						continue
					case *ssa.Store:
						if u.Addr != fref {
							return false
						}
						if fref.Field == targetField {
							switch u.Val.(type) {
							case *ssa.Alloc, *ssa.MakeSlice, *ssa.MakeMap:
								stored = true
							default:
								return false
							}
						}
					case *ssa.UnOp:
						if u.Op != token.MUL || u.X != fref {
							return false
						}
					default:
						return false
					}
				}
			}
			return stored
		default:
			return false
		}
	}
}

// checkHandlerWrites reports SAFE008 for the handler registered at sp.
func (st *state) checkHandlerWrites(sp spawnSite, regPos token.Pos) {
	shared := map[frame]map[ssa.Value]sharedSeed{}
	// A frame waits in the queue once however many values are added to it meanwhile: queueing it
	// per value scanned a function with a hundred shared parameters a hundred times.
	var queue []frame
	queued := map[frame]bool{}
	for _, h := range handlerRoots(st.ssa.Pkg.Prog, sp) {
		if start := (frame{fn: h.fn}); len(h.roots) > 0 {
			seeds := make(map[ssa.Value]sharedSeed, len(h.roots))
			for v, desc := range h.roots {
				seeds[v] = sharedSeed{depth: 0, desc: desc}
			}
			shared[start] = seeds
			queue = append(queue, start)
			queued[start] = true
		}
	}
	if len(queue) == 0 {
		return
	}
	add := func(fr frame, v ssa.Value, depth int, desc string) {
		if shared[fr] == nil {
			shared[fr] = map[ssa.Value]sharedSeed{}
		}
		if cur, ok := shared[fr][v]; ok && cur.depth <= depth {
			return
		}
		shared[fr][v] = sharedSeed{depth: depth, desc: desc}
		if !queued[fr] {
			queued[fr] = true
			queue = append(queue, fr)
		}
	}
	// One finding per source line: `t = append(t, x)` is an append into t and a store back to it.
	type line struct {
		file string
		line int
	}
	reported := map[line]bool{}
	once := func(pos token.Pos) bool {
		p := st.pass.Fset.Position(pos)
		if reported[line{p.Filename, p.Line}] {
			return false
		}
		reported[line{p.Filename, p.Line}] = true
		return true
	}
	steps := 0
	for ; len(queue) > 0 && steps < handlerStepLimit; steps++ {
		cur := queue[0]
		queue = queue[1:]
		queued[cur] = false
		fn, seeds := cur.fn, shared[cur]
		g := st.graphOf(fn)
		sharedClasses := g.sharedClassMap(fn, seeds)
		sharedDesc := func(v ssa.Value) (string, bool) {
			if localFreshField(v) {
				return "", false
			}
			if n := g.val(v); n != nil {
				desc, ok := sharedClasses[n]
				return desc, ok
			}
			return "", false
		}
		sharedDepth := func(v ssa.Value) (int, string, bool) {
			n := g.val(v)
			if n == nil {
				return 0, "", false
			}
			for depth, c := range g.pointsTo(n) {
				if desc, ok := sharedClasses[c]; ok {
					return depth, desc, true
				}
			}
			return 0, "", false
		}
		at := func(ins ssa.Instruction) token.Pos { return cur.at(ins, regPos) }
		into := func(callee *ssa.Function, ins ssa.Instruction) frame { return cur.into(callee, ins, regPos) }
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			if _, ok := spawnOf(ins); ok {
				return
			}
			wrote := false
			for _, acc := range accessesOf(ins) {
				if acc.kind != accessWrite {
					continue
				}
				wrote = true
				if _, guarded := st.slotOf(acc.addr); guarded {
					return // SAFE009 checks guarded memory at every access
				}
				if desc, ok := sharedDesc(acc.addr); ok && once(at(ins)) {
					st.report(at(ins), HandlerWrite, fmt.Sprintf(
						"%s is written here by a handler registered with %s%s, which shares it with every concurrent request",
						desc, sp.via, st.at(regPos)))
				}
			}
			if wrote {
				return
			}
			c, ok := ins.(ssa.CallInstruction)
			if !ok {
				return
			}
			cc := c.Common()
			if _, isBuiltin := cc.Value.(*ssa.Builtin); isBuiltin {
				// The builtins that write what they are handed are writes (writeOf). The others
				// read it: len of a map every request shares writes nothing. A deferred or
				// started one is not read by writeOf and stays as it was.
				if _, isCall := ins.(*ssa.Call); isCall {
					return
				}
			}
			if cc.IsInvoke() {
				for _, v := range append([]ssa.Value{cc.Value}, cc.Args...) {
					if _, guarded := st.slotOf(v); guarded {
						continue
					}
					if desc, ok := sharedDesc(v); ok && !st.cls.Shareable(v.Type()) && once(at(ins)) {
						st.report(at(ins), HandlerWrite, fmt.Sprintf(
							"%s is passed to interface method %s, which may write it, by a handler registered with %s%s, which shares it with every concurrent request",
							desc, cc.Method.Name(), sp.via, st.at(regPos)))
						return
					}
				}
				return
			}
			// Every function the call may run is followed. Where the called value may also be
			// something that could not be resolved to a function (rest), that something may
			// write what the call hands it, and what it is itself: a function read from shared
			// memory may be a closure over that memory. What a known target captures is its own
			// and is followed with it.
			targets, rest := callTargets(cc.Value)
			if len(rest) > 0 {
				// What is left is asked of the walk that follows a value through parameters,
				// fields, package variables and results (calledFunctions). Where it finds every
				// function the value may be, those are the targets and nothing is left: each is
				// followed or read from its summary below, like a function called by name. A
				// closure among them was made somewhere else, and what it captured is not a
				// value of this function: when the called value is itself read from shared
				// memory, a closure that writes what it captured may be writing that memory, and
				// the call stays reported.
				if known, all := st.calledFunctions(fn, cc.Value); all && !st.sharedClosureWrites(known, rest, sharedDesc) {
					targets, rest = targets[:0], nil
					for _, k := range known {
						t := callTarget{fn: k.fn}
						if k.mc != nil && k.mc.Parent() == fn {
							t.mc = k.mc // made here: what it captured are values of this function
						}
						targets = append(targets, t)
					}
				}
			}
			if len(rest) > 0 {
				handed := append(append([]ssa.Value(nil), cc.Args...), rest...)
				for _, v := range handed {
					if _, guarded := st.slotOf(v); guarded {
						continue
					}
					if desc, ok := sharedDesc(v); ok && !st.cls.Shareable(v.Type()) && once(at(ins)) {
						st.report(at(ins), HandlerWrite, fmt.Sprintf(
							"%s is passed to a dynamic function call, which may write it, by a handler registered with %s%s, which shares it with every concurrent request",
							desc, sp.via, st.at(regPos)))
						return
					}
				}
			}
			if len(targets) == 0 {
				return
			}
			// A closure handed on as an argument may be called by the callee: every closure the
			// argument may be is followed with what it captures.
			for _, a := range cc.Args {
				for _, mc := range closureCandidates(a) {
					if argFn, ok := mc.Fn.(*ssa.Function); ok && len(argFn.Blocks) > 0 && st.followable(argFn) {
						for j, b := range mc.Bindings {
							if depth, desc, ok := sharedDepth(b); ok && j < len(argFn.FreeVars) {
								add(into(argFn, ins), argFn.FreeVars[j], depth, desc)
							}
						}
					}
				}
			}
			for _, t := range targets {
				callee := t.fn
				if len(callee.Blocks) == 0 || !st.followable(callee) {
					st.checkCalleeWrites(at(ins), cc, callee, sharedDesc, sp, regPos, once)
					continue
				}
				for i, a := range cc.Args {
					if i >= len(callee.Params) {
						break
					}
					if depth, desc, ok := sharedDepth(a); ok {
						add(into(callee, ins), callee.Params[i], depth, desc)
					}
				}
				if t.mc == nil {
					continue
				}
				for j, b := range t.mc.Bindings {
					if depth, desc, ok := sharedDepth(b); ok && j < len(callee.FreeVars) {
						add(into(callee, ins), callee.FreeVars[j], depth, desc)
					}
				}
			}
		})
	}
	if len(queue) > 0 {
		st.report(regPos, HandlerWriteCut, fmt.Sprintf(
			"the write check of the handler registered with %s stopped after scanning %d function bodies with shared memory still to follow, so a write to memory the handler shares with every concurrent request may be unreported",
			sp.via, steps))
	}
}

// sharedClosureWrites reports whether a called value that leads back to shared memory (one of
// rest does) may be a closure that writes something it captured: such a closure, stored in the
// memory every request shares, may have captured that memory where it was made.
func (st *state) sharedClosureWrites(known []calledFunc, rest []ssa.Value, sharedDesc func(ssa.Value) (string, bool)) bool {
	fromShared := slices.ContainsFunc(rest, func(v ssa.Value) bool {
		_, ok := sharedDesc(v)
		return ok
	})
	if !fromShared {
		return false
	}
	for _, k := range known {
		if k.mc == nil {
			continue
		}
		sum := st.summary(k.fn)
		for j := range k.mc.Bindings {
			if sum.writesFree(j) {
				return true
			}
		}
	}
	return false
}

// checkCalleeWrites reports SAFE008 at a call the write check does not follow into (a function of
// another package, or one with no body): an argument that leads back to shared memory is written when
// the callee's summary says it may write that parameter. Shareable arguments (a mutex, an atomic, an
// imm value) are exempt: their methods synchronise or never write. pos is where the call is
// reported, which is not the call's own position when it sits in a synthesised function.
func (st *state) checkCalleeWrites(pos token.Pos, cc *ssa.CallCommon, callee *ssa.Function, sharedDesc func(ssa.Value) (string, bool), sp spawnSite, regPos token.Pos, once func(token.Pos) bool) {
	sum := st.summary(callee)
	for i, a := range cc.Args {
		desc, ok := sharedDesc(a)
		if !ok || !sum.writes(i) || st.cls.Shareable(a.Type()) || !once(pos) {
			continue
		}
		st.report(pos, HandlerWrite, fmt.Sprintf(
			"%s is passed to %s, which may write it%s, by a handler registered with %s%s, which shares it with every concurrent request",
			desc, calleeName(callee), sum.unavailable(), sp.via, st.at(regPos)))
		return
	}
}

// followable reports whether the write check follows a call into fn: a function of this package,
// or a synthetic wrapper (a bound or promoted method) whose own calls are checked the same way.
func (st *state) followable(fn *ssa.Function) bool {
	if fn.Pkg == st.ssa.Pkg {
		return true
	}
	return fn.Pkg == nil && fn.Synthetic != "" && !strings.HasPrefix(fn.Synthetic, "from type information")
}

// handlerBody is a function a repeated spawner may run and the values in it that every invocation
// shares, each with its description.
type handlerBody struct {
	fn    *ssa.Function
	roots map[ssa.Value]string
}

// handlerRoots returns the functions a repeated spawner may run, each with its shared roots.
// Handlers that do not resolve to a function body of this program give nothing. A factory is
// followed through every one of its returns, so an early `return nil` guard does not hide the
// handler it builds further down; a result that is not a function (nil, an error) adds nothing.
// A handler read from a map, a slice or a local variable is any of those stored there.
// Each value is looked at once, so the walk ends without a count: a constructor that leads back
// to a value already visited (one that only ever returns its own result) builds no handler.
func handlerRoots(prog *ssa.Program, sp spawnSite) []handlerBody {
	if !sp.Repeated {
		return nil
	}
	var out []handlerBody
	index := map[*ssa.Function]int{}
	add := func(fn *ssa.Function, roots map[ssa.Value]string) {
		if i, ok := index[fn]; ok {
			for v, d := range roots {
				if _, dup := out[i].roots[v]; !dup {
					out[i].roots[v] = d
				}
			}
			return
		}
		index[fn] = len(out)
		out = append(out, handlerBody{fn, roots})
	}
	seen := map[ssa.Value]bool{}
	var resolve func(v ssa.Value)
	var resolveMap func(m ssa.Value)
	resolveMap = func(m ssa.Value) {
		if m == nil || seen[m] {
			return
		}
		seen[m] = true
		switch mv := m.(type) {
		case *ssa.MakeMap:
			if mv.Referrers() != nil {
				for _, ref := range *mv.Referrers() {
					if mu, ok := ref.(*ssa.MapUpdate); ok && mu.Map == mv {
						resolve(mu.Value)
					}
				}
			}
		case *ssa.UnOp:
			if mv.Op == token.MUL {
				if alloc, ok := mv.X.(*ssa.Alloc); ok && !seen[alloc] && alloc.Referrers() != nil {
					seen[alloc] = true
					for _, ref := range *alloc.Referrers() {
						switch r := ref.(type) {
						case *ssa.Store:
							if r.Addr == alloc {
								resolveMap(r.Val)
							}
						case *ssa.UnOp:
							if r.Op == token.MUL && r.Referrers() != nil {
								for _, r2 := range *r.Referrers() {
									if mu, ok := r2.(*ssa.MapUpdate); ok && mu.Map == r {
										resolve(mu.Value)
									}
								}
							}
						}
					}
				}
			}
		case *ssa.Phi:
			for _, e := range mv.Edges {
				resolveMap(e)
			}
		}
	}
	// resolveReturns resolves result i of every return of callee, and reports whether there is one.
	resolveReturns := func(callee *ssa.Function, i int) bool {
		returned := false
		for _, b := range callee.Blocks {
			if ret, ok := lastInstr(b).(*ssa.Return); ok && i < len(ret.Results) {
				returned = true
				resolve(ret.Results[i])
			}
		}
		return returned
	}
	// resolveStores resolves what is stored at addr.
	resolveStores := func(addr ssa.Value, resolve func(ssa.Value)) {
		for _, ref := range *addr.Referrers() {
			if st, ok := ref.(*ssa.Store); ok && st.Addr == addr {
				resolve(st.Val)
			}
		}
	}
	// resolveElems resolves the elements stored into s: a slice, an array, or the address of either.
	var resolveElems func(s ssa.Value)
	resolveElems = func(s ssa.Value) {
		if s == nil || seen[s] {
			return
		}
		seen[s] = true
		if s.Referrers() != nil {
			for _, ref := range *s.Referrers() {
				if ia, ok := ref.(*ssa.IndexAddr); ok && ia.X == s {
					resolveStores(ia, resolve)
				}
			}
		}
		switch x := s.(type) {
		case *ssa.Slice:
			resolveElems(x.X)
		case *ssa.Phi:
			for _, e := range x.Edges {
				resolveElems(e)
			}
		case *ssa.UnOp:
			if cell, ok := x.X.(*ssa.Alloc); ok && x.Op == token.MUL {
				resolveElems(cell)
			}
		case *ssa.Alloc:
			resolveStores(x, resolveElems) // the whole array, or a slice kept in a variable
		case *ssa.Call:
			if b, ok := x.Call.Value.(*ssa.Builtin); ok && b.Name() == "append" {
				for _, a := range x.Call.Args {
					resolveElems(a)
				}
			}
		}
	}
	resolve = func(v ssa.Value) {
		if v == nil || seen[v] {
			return
		}
		seen[v] = true
		switch x := v.(type) {
		case *ssa.ChangeType:
			resolve(x.X)
		case *ssa.Phi:
			for _, e := range x.Edges {
				resolve(e)
			}
		case *ssa.Lookup:
			resolveMap(x.X)
		case *ssa.Extract:
			switch tup := x.Tuple.(type) {
			case *ssa.Next:
				if x.Index == 2 {
					if rng, ok := tup.Iter.(*ssa.Range); ok {
						resolveMap(rng.X)
					}
				}
			case *ssa.Lookup:
				if x.Index == 0 {
					resolveMap(tup.X)
				}
			case *ssa.Call:
				if callee := tup.Call.StaticCallee(); callee != nil {
					resolveReturns(callee, x.Index)
				}
			}
		case *ssa.Index:
			resolveElems(x.X)
		case *ssa.UnOp:
			if x.Op != token.MUL {
				return
			}
			switch addr := x.X.(type) {
			case *ssa.IndexAddr:
				resolveElems(addr.X)
			case *ssa.Alloc:
				resolveStores(addr, resolve)
			}
		case *ssa.Call:
			if callee := x.Call.StaticCallee(); callee != nil && resolveReturns(callee, 0) {
				return
			}
			for _, a := range x.Call.Args {
				if spawnedFunc(prog, a, sp.HandlerMethod) != nil {
					resolve(a)
					return
				}
			}
		case *ssa.MakeInterface:
			if fn := spawnedFunc(prog, x, sp.HandlerMethod); fn != nil {
				if _, isClosure := unwrapToClosure(x); !isClosure {
					// A handler value: ServeHTTP/Handle/String shares its receiver.
					if len(fn.Params) > 0 {
						add(fn, map[ssa.Value]string{fn.Params[0]: "receiver " + fn.Params[0].Name()})
					}
					return
				}
			}
			resolve(x.X)
		case *ssa.MakeClosure:
			fn := x.Fn.(*ssa.Function)
			roots := map[ssa.Value]string{}
			for _, fv := range fn.FreeVars {
				if strings.HasPrefix(fn.Synthetic, "bound method wrapper") {
					roots[fv] = "the method value's receiver"
				} else {
					roots[fv] = "captured variable " + fv.Name()
				}
			}
			add(fn, roots)
		}
	}
	resolve(sp.fn)
	return out
}

// unwrapToClosure reports whether a boxed handler is a converted function value (http.HandlerFunc).
func unwrapToClosure(mi *ssa.MakeInterface) (ssa.Value, bool) {
	// A conversion's operand is defined before it, so a chain of them ends.
	v := mi.X
	for {
		ct, ok := v.(*ssa.ChangeType)
		if !ok {
			break
		}
		v = ct.X
	}
	switch v.(type) {
	case *ssa.MakeClosure, *ssa.Function:
		return v, true
	}
	return nil, false
}

// directCallee returns the function a call runs when it can be only one: the function itself, a
// closure built in place, or a variable that holds one function and nothing else (callTargets).
// The second result is the closure's bindings. A value that may be one of several functions has
// no direct callee: it used to answer with the first closure it found, and whoever asked took
// that one for all of them. The callers that can work with several ask for the targets.
func directCallee(v ssa.Value) (*ssa.Function, []ssa.Value) {
	switch x := v.(type) {
	case *ssa.Function:
		return x, nil
	case *ssa.MakeClosure:
		return x.Fn.(*ssa.Function), x.Bindings
	}
	if targets, rest := callTargets(v); len(rest) == 0 && len(targets) == 1 {
		if mc := targets[0].mc; mc != nil {
			return targets[0].fn, mc.Bindings
		}
		return targets[0].fn, nil
	}
	return nil, nil
}

// accessKind classifies whether an SSA instruction reads or writes memory.
type accessKind uint8

const (
	accessRead accessKind = 1 + iota
	accessWrite
)

// access is one memory read or write performed directly by an SSA instruction.
type access struct {
	addr     ssa.Value
	kind     accessKind
	wholeObj bool // whole-struct load (*s) or struct comparison (*a == *b)
	grows    bool // append: writes backing array only when slice has room
	copied   bool // append: the elements are read, to be copied into the result
}

func isStructType(t types.Type) bool {
	if t == nil {
		return false
	}
	_, ok := t.Underlying().(*types.Struct)
	return ok
}

// accessesOf is the shared classifier used by SAFE008, SAFE009, and graph summaries to identify
// direct memory reads and writes: stores, loads, map lookups, map ranges, struct comparisons,
// whole-struct loads, and builtin delete/clear/copy/append accesses.
func accessesOf(ins ssa.Instruction) []access {
	switch ins := ins.(type) {
	case *ssa.Store:
		return []access{{addr: ins.Addr, kind: accessWrite}}
	case *ssa.MapUpdate:
		return []access{{addr: ins.Map, kind: accessWrite}}
	case *ssa.UnOp:
		if ins.Op == token.MUL {
			return []access{{addr: ins.X, kind: accessRead, wholeObj: isStructType(ins.Type())}}
		}
	case *ssa.BinOp:
		if (ins.Op == token.EQL || ins.Op == token.NEQ) && isStructType(ins.X.Type()) {
			return []access{
				{addr: ins.X, kind: accessRead, wholeObj: true},
				{addr: ins.Y, kind: accessRead, wholeObj: true},
			}
		}
	case *ssa.Lookup:
		if _, isMap := ins.X.Type().Underlying().(*types.Map); isMap {
			return []access{{addr: ins.X, kind: accessRead}}
		}
	case *ssa.Range:
		if _, isMap := ins.X.Type().Underlying().(*types.Map); isMap {
			return []access{{addr: ins.X, kind: accessRead}}
		}
	case *ssa.Call:
		if b, ok := ins.Call.Value.(*ssa.Builtin); ok && len(ins.Call.Args) > 0 {
			switch b.Name() {
			case "delete", "clear":
				return []access{{addr: ins.Call.Args[0], kind: accessWrite}}
			case "copy":
				if len(ins.Call.Args) > 1 {
					return []access{
						{addr: ins.Call.Args[0], kind: accessWrite},
						{addr: ins.Call.Args[1], kind: accessRead},
					}
				}
				return []access{{addr: ins.Call.Args[0], kind: accessWrite}}
			case "append":
				out := []access{{addr: ins.Call.Args[0], kind: accessWrite, grows: true}}
				if len(ins.Call.Args) > 1 {
					if _, ok := ins.Call.Args[1].Type().Underlying().(*types.Slice); ok {
						out = append(out, access{addr: ins.Call.Args[1], kind: accessRead, copied: true})
					}
				}
				return out
			}
		}
	}
	return nil
}

// write is one instruction writing memory: what it writes through (a pointer, map or slice).
type write struct {
	addr ssa.Value
	// grows marks append: it writes the backing array of its first argument only when that slice has
	// room, and the new length is visible only through its result.
	grows bool
}

// writeOf is the one definition of "a write" that every rule shares: a store, a map update, and the
// builtins delete, clear, copy and append on their first argument. SAFE006 leaves out append (a
// package variable is only changed by storing the result back); SAFE008 and the summaries' writes
// bit count it, because it writes the shared backing array.
func writeOf(ins ssa.Instruction) (write, bool) {
	for _, acc := range accessesOf(ins) {
		if acc.kind == accessWrite {
			return write{addr: acc.addr, grows: acc.grows}, true
		}
	}
	return write{}, false
}

// rootWalk is what a walk back to shared memory reads besides the value: the summaries of callees
// whose bodies are not here, and a memo of which parameters each result of a function leads back
// to. The memo makes a chain of getters cost one walk per function instead of one per path: without
// it a chain of N functions with two returns each is walked 2^N times when it leads nowhere.
type rootWalk struct {
	// sums returns a callee's summary; nil for a walk that reads none, where the result of a call
	// into another package ends the walk.
	sums func(*ssa.Function) *summary
	// derive[fn, k] are the parameters result k of fn may be memory of.
	derive map[resultKey][]int
	// busy holds, for each result being computed, the parameters found for it so far: what a
	// recursive call to the function is taken to return until the computation settles.
	busy map[resultKey][]int
	// met are the busy results a walk read since the set was last cleared. A result computed from
	// another's unsettled answer is not kept.
	met map[resultKey]bool
	// cut is set when a walk stopped on its budget (rootWalkBudget) instead of at an answer: its
	// "no" then means "not found", not "not there". The caller clears it before the walks it asks
	// about and reads it after. cutResults are the memoised results a cut walk went into, so reading
	// one of them later sets cut again.
	cut        bool
	cutResults map[resultKey]bool
}

type resultKey struct {
	fn *ssa.Function
	k  int
}

// newRootWalk returns a walk that reads callee summaries from sums; with nil it reads none, and the
// result of a call into another package ends the walk.
func newRootWalk(sums func(*ssa.Function) *summary) *rootWalk {
	return &rootWalk{sums: sums, derive: map[resultKey][]int{}, busy: map[resultKey][]int{}, met: map[resultKey]bool{}, cutResults: map[resultKey]bool{}}
}

// root follows v back through derivations, loads and call results to one of roots.
func (w *rootWalk) root(v ssa.Value, roots map[ssa.Value]string) (ssa.Value, bool) {
	return sharedRootSeen(v, roots, map[ssa.Value]bool{}, w)
}

// resultParams returns the parameters of fn that its result k may be memory of, by following every
// return of its body. A result that only contains a parameter's memory (a new wrapper around it) is
// not memory of it.
//
// A recursive function is solved as a fixpoint: while its result is being computed, a call to it
// returns the parameters found so far, and the returns are walked again until that set stops growing
// (it only grows, and has at most one entry per parameter). So f(x, y) that returns f(y, x) finds
// both. A result computed while another function's result was still unsettled is returned to that
// computation and not kept, since the other may yet grow.
func (w *rootWalk) resultParams(fn *ssa.Function, k int) []int {
	key := resultKey{fn, k}
	if out, ok := w.derive[key]; ok {
		if w.cutResults[key] {
			w.cut = true
		}
		return out
	}
	if out, ok := w.busy[key]; ok {
		w.met[key] = true
		return out
	}
	w.busy[key] = nil
	outer := w.met
	w.met = map[resultKey]bool{}
	// Whether this result's own walks were cut is kept with it (cutResults); the caller's flag is
	// put back, and set as well if they were.
	cutBefore := w.cut
	w.cut = false
	defer func() {
		if w.cut {
			w.cutResults[key] = true
		}
		w.cut = w.cut || cutBefore
	}()
	index := make(map[ssa.Value]int, len(fn.Params))
	for i, p := range fn.Params {
		index[p] = i
	}
	found := map[int]bool{}
	var out []int
	for {
		delete(w.met, key)
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				ret, ok := ins.(*ssa.Return)
				if !ok || k >= len(ret.Results) {
					continue
				}
				// A walk stops at the first parameter it reaches, and a Phi may reach several: walk
				// again without the ones found until none is left.
				params := make(map[ssa.Value]string, len(fn.Params))
				for _, p := range fn.Params {
					if !found[index[p]] {
						params[p] = ""
					}
				}
				for len(params) > 0 {
					p, ok := w.root(ret.Results[k], params)
					if !ok {
						break
					}
					found[index[p]] = true
					delete(params, p)
				}
			}
		}
		if len(found) == len(out) || !w.met[key] {
			break // nothing new, or nothing read the unsettled set: settled
		}
		out = out[:0:0]
		for i := range found {
			out = append(out, i)
		}
		slices.Sort(out)
		w.busy[key] = out
	}
	out = out[:0:0]
	for i := range found {
		out = append(out, i)
	}
	slices.Sort(out)
	delete(w.busy, key)
	delete(w.met, key)
	if len(w.met) == 0 {
		w.derive[key] = out
	}
	for other := range w.met {
		outer[other] = true
	}
	w.met = outer
	return out
}

// callResultRoot reports whether result k of call is memory of one of roots: the callee returns
// memory of an argument that leads back to a root. With the callee's body it asks resultParams.
// Without it (a function of another package) it reads the callee's summary, when the walk has
// summaries: a link that joins result k itself (depth 0) to an argument says the same thing. Both
// answer one question, so a getter is treated alike wherever it is declared and however many
// results it has.
func callResultRoot(call *ssa.Call, k int, roots map[ssa.Value]string, seen map[ssa.Value]bool, w *rootWalk) (ssa.Value, bool) {
	callee := call.Call.StaticCallee()
	if callee == nil {
		return nil, false
	}
	var from []int
	if len(callee.Blocks) > 0 {
		from = w.resultParams(callee, k)
	} else if w.sums != nil {
		if sum := w.sums(callee); sum != nil {
			nArgs := len(call.Call.Args)
			for _, l := range sum.links {
				// Positions index the arguments, then the results, and A is the smaller: a link
				// between an argument and a result has the argument at A.
				if l.B == nArgs+k && l.DepthB == 0 && l.A < nArgs {
					from = append(from, l.A)
				}
			}
		}
	}
	for _, i := range from {
		if i >= len(call.Call.Args) {
			continue
		}
		if r, ok := sharedRootSeen(call.Call.Args[i], roots, seen, w); ok {
			return r, true
		}
	}
	return nil, false
}

// sharedRootSeen is one walk: seen holds the values it has visited. Each turn of the loop visits a
// value not visited before, so the walk ends; rootWalkBudget bounds what one walk costs, and a walk
// that reaches it sets w.cut instead of answering no in silence.
func sharedRootSeen(v ssa.Value, roots map[ssa.Value]string, seen map[ssa.Value]bool, w *rootWalk) (ssa.Value, bool) {
	for {
		if _, ok := roots[v]; ok {
			return v, true
		}
		if v == nil || seen[v] {
			return nil, false
		}
		if len(seen) >= rootWalkBudget {
			w.cut = true
			return nil, false
		}
		seen[v] = true
		switch x := v.(type) {
		case *ssa.FieldAddr:
			v = x.X
		case *ssa.IndexAddr:
			v = x.X
		case *ssa.Field:
			v = x.X
		case *ssa.Index:
			v = x.X
		case *ssa.Lookup:
			v = x.X
		case *ssa.Extract:
			if call, ok := x.Tuple.(*ssa.Call); ok {
				return callResultRoot(call, x.Index, roots, seen, w)
			}
			v = x.Tuple
		case *ssa.Slice:
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		case *ssa.MakeInterface:
			v = x.X
		case *ssa.ChangeInterface:
			v = x.X
		case *ssa.TypeAssert:
			v = x.X
		case *ssa.UnOp:
			if x.Op != token.MUL {
				return nil, false
			}
			var alloc *ssa.Alloc
			if a, ok := x.X.(*ssa.Alloc); ok {
				alloc = a
			} else if fa, ok := x.X.(*ssa.FieldAddr); ok {
				alloc, _ = fa.X.(*ssa.Alloc)
			}
			if alloc != nil && alloc.Referrers() != nil {
				for _, ref := range *alloc.Referrers() {
					if st, ok := ref.(*ssa.Store); ok && st.Addr == alloc {
						if r, ok := sharedRootSeen(st.Val, roots, seen, w); ok {
							return r, true
						}
					}
					if fa, ok := ref.(*ssa.FieldAddr); ok && fa.Referrers() != nil {
						for _, r2 := range *fa.Referrers() {
							if st, ok := r2.(*ssa.Store); ok && st.Addr == fa {
								if r, ok := sharedRootSeen(st.Val, roots, seen, w); ok {
									return r, true
								}
							}
						}
					}
					if ia, ok := ref.(*ssa.IndexAddr); ok && ia.Referrers() != nil {
						for _, r2 := range *ia.Referrers() {
							if st, ok := r2.(*ssa.Store); ok && st.Addr == ia {
								if r, ok := sharedRootSeen(st.Val, roots, seen, w); ok {
									return r, true
								}
							}
						}
					}
				}
			}
			v = x.X
		case *ssa.Call:
			if x.Call.Signature().Results().Len() != 1 {
				return nil, false // a tuple is not memory; its elements are reached through Extract
			}
			return callResultRoot(x, 0, roots, seen, w)
		case *ssa.Phi:
			for _, e := range x.Edges {
				if r, ok := sharedRootSeen(e, roots, seen, w); ok {
					return r, true
				}
			}
			return nil, false
		default:
			return nil, false
		}
	}
}
