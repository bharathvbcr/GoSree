package ownership

import (
	"cmp"
	"fmt"
	"go/token"
	"go/types"
	"maps"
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

// The check is bounded in three places, and says so when it reaches any bound: a handler it could
// not check to the end is reported (HandlerWriteCut), never passed as clean. They are variables so a
// test can lower them.
var (
	// handlerStepLimit is how many function bodies one handler's check scans. A body is scanned
	// again only when memory newly found to be shared reaches it.
	handlerStepLimit = 10000
	// rootWalkBudget is how many values one walk back from a value to shared memory visits. The
	// largest walk in the standard library and the reference service visits 110.
	rootWalkBudget = 4096
	// rootSolveBudget is how many steps a walk back takes together with all it goes into: the
	// questions about the functions called on the way, and the calls that hand a parameter over. The
	// largest walk in the standard library takes some thousands, but recursive functions that hand a
	// struct of pointers on by value take millions: 15 for 120 functions and 16 fields. At the budget a
	// walk has taken some seconds.
	rootSolveBudget = 1 << 24
	// rootWalkLoads and rootWalkSteps are how much of an access path a walk back keeps (accessPath).
	rootWalkLoads = 3
	rootWalkSteps = 16
)

// observeWalk, when set (by tests only), receives the steps that the walks back for one handler took.
var observeWalk func(pkg *types.Package, steps int)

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

// heldAt is a value of frame fr that the call at site hands to a function: new memory that holds
// shared memory. What the function reaches through its parameter is looked up from the value.
type heldAt struct {
	fr   frame
	v    ssa.Value
	site ssa.Instruction
}

// frameParam is a parameter, or a captured variable, of a frame.
type frameParam struct {
	fr frame
	v  ssa.Value
}

// paramVisit is a parameter the search came to, and with which path.
type paramVisit struct {
	frameParam
	path pathID
}

// handlerMemory is what the check of one handler knows: per frame, the values that are shared, and
// the parameters that hold shared memory with the calls that hand them over.
type handlerMemory struct {
	walk   *rootWalk
	shared map[frame]map[ssa.Value]string
	held   map[frame]map[ssa.Value]map[heldAt]int
	// clear is where searches that found nothing have been, one for searches that end at guarded
	// memory and one for those that do not. Without it every access in a set of recursive functions
	// walks through all of the calls between them.
	clear [2]*searched
	// leads are the parameters a search found shared memory behind, one map for each kind of search
	// as in clear. What was found stays found.
	leads [2]map[paramVisit]bool
}

// searched is where the walks of a search have been, by frame, and the parameters they came to. In a
// clear one the values say whether a walk was cut on the way.
type searched struct {
	frames map[frame]*walked
	params map[paramVisit]bool
	paths  map[frameParam][]*accessPath // the paths of params
	calls  []newCall                    // calls recorded (hold) since, that a parameter in params was not followed to
}

// newCall is a call that hands param over, found after a search came to param.
type newCall struct {
	param frameParam
	from  heldAt
}

func newSearched() *searched {
	return &searched{frames: map[frame]*walked{}, params: map[paramVisit]bool{}, paths: map[frameParam][]*accessPath{}}
}

func (s *searched) came(k paramVisit, p *accessPath, cut bool) {
	if _, ok := s.params[k]; !ok {
		s.paths[k.frameParam] = append(s.paths[k.frameParam], p)
	}
	s.params[k] = cut
}

// merge adds where another search that found nothing has been.
func (s *searched) merge(ids *pathIDs, t *searched, cut bool) {
	for fr, been := range t.frames {
		all := s.frames[fr]
		if all == nil {
			all = newWalked()
			s.frames[fr] = all
		}
		for k := range been.seen {
			all.seen[k] = cut
		}
		for k := range been.asked {
			all.asked[k] = cut
		}
	}
	for at, paths := range t.paths {
		for _, p := range paths {
			s.came(paramVisit{at, ids.of(p)}, p, cut)
		}
	}
}

// nowShared is called when at has become shared: a search that came to it would find that now.
func (m *handlerMemory) nowShared(at frameParam) {
	for i, c := range m.clear {
		if c != nil && len(c.paths[at]) > 0 {
			m.clear[i] = nil
		}
	}
}

// nowHeld is called when from was found to hand at over.
func (m *handlerMemory) nowHeld(at frameParam, from heldAt) {
	for _, c := range m.clear {
		if c != nil {
			c.calls = append(c.calls, newCall{at, from})
		}
	}
}

// handlerSearch is one search of rootIn. The walks in one frame share where they have been, so the
// search follows each step once, and a recursive function ends it.
type handlerSearch struct {
	*handlerMemory
	ends  func(ssa.Value) bool // the walk does not go on from a value it says yes to; may be nil
	clear *searched
	been  *searched
	leads map[paramVisit]bool
	named bool // the description is asked for: go on to the memory itself, not only to a parameter in leads
	cut   bool
}

// search returns a new search. kind is 0 when ends is nil and 1 when it is not.
func (m *handlerMemory) search(kind int, ends func(ssa.Value) bool, named bool) *handlerSearch {
	m.walk.begin()
	if m.leads[kind] == nil {
		m.leads[kind] = map[paramVisit]bool{}
	}
	return &handlerSearch{handlerMemory: m, ends: ends, clear: m.clear[kind], been: newSearched(), leads: m.leads[kind], named: named}
}

// followNew brings clear up to date with the calls found since: they are followed from the paths their
// parameter was come to with. If one leads to shared memory, which of the other places lead there too
// is not known, and all of them are forgotten.
func (m *handlerMemory) followNew(kind int, ends func(ssa.Value) bool) {
	if m.clear[kind] == nil {
		m.clear[kind] = newSearched()
	}
	c := m.clear[kind]
	for len(c.calls) > 0 {
		n := c.calls[0]
		c.calls = c.calls[1:]
		for _, p := range slices.Clone(c.paths[n.param]) {
			s := m.search(kind, ends, false)
			if _, ok := s.rootIn(n.from.fr, n.from.v, p, n.from.site); ok || s.cut {
				m.clear[kind] = newSearched()
				return
			}
			c.merge(&m.walk.ids, s.been, false)
		}
	}
}

// rootIn follows path p into v, a value of frame fr, back to memory every request shares, and
// returns its description. A parameter that holds shared memory is followed to the calls that hand
// it over. The walk does not go on from a value ends, which may be nil, says yes to: guarded memory,
// for every ends it is called with. walk.cut is set when it found nothing and was cut.
func (m *handlerMemory) rootIn(fr frame, v ssa.Value, p *accessPath, by ssa.Instruction, ends func(ssa.Value) bool) (desc string, ok bool) {
	return m.find(fr, v, p, by, ends, true)
}

// leadsToRoot is rootIn without the description.
func (m *handlerMemory) leadsToRoot(fr frame, v ssa.Value, p *accessPath, by ssa.Instruction, ends func(ssa.Value) bool) bool {
	_, ok := m.find(fr, v, p, by, ends, false)
	return ok
}

func (m *handlerMemory) find(fr frame, v ssa.Value, p *accessPath, by ssa.Instruction, ends func(ssa.Value) bool, named bool) (desc string, ok bool) {
	kind := 0
	if ends != nil {
		kind = 1
	}
	m.followNew(kind, ends)
	s := m.search(kind, ends, named)
	if desc, ok = s.rootIn(fr, v, p, by); ok {
		return desc, true
	}
	s.clear.merge(&m.walk.ids, s.been, s.cut)
	m.walk.cut = m.walk.cut || s.cut
	return "", false
}

func (s *handlerSearch) rootIn(fr frame, v ssa.Value, p *accessPath, by ssa.Instruction) (desc string, ok bool) {
	been := s.been.frames[fr]
	if been == nil {
		been = newWalked()
		s.been.frames[fr] = been
	}
	pw := &pathWalk{w: s.walk, been: been, clear: s.clear.frames[fr], at: func(v ssa.Value, p *accessPath) (done, stop bool) {
		if s.ends != nil && s.ends(v) {
			return true, false
		}
		if d, ok := s.shared[fr][v]; ok {
			desc = d
			return true, true
		}
		switch v.(type) {
		case *ssa.Parameter, *ssa.FreeVar:
		default:
			return false, false // no call hands it over
		}
		visit := paramVisit{frameParam{fr, v}, s.walk.ids.of(p)}
		if cut, ok := s.clear.params[visit]; ok {
			s.cut = s.cut || cut
			return false, false
		}
		if _, ok := s.been.params[visit]; ok {
			return false, false
		}
		if !s.named && s.leads[visit] {
			return true, true
		}
		s.been.came(visit, p, false)
		// In source order, so that the same root is named on every run.
		for _, c := range slices.SortedFunc(maps.Keys(s.held[fr][v]), func(a, b heldAt) int {
			return cmp.Or(cmp.Compare(a.site.Pos(), b.site.Pos()), cmp.Compare(a.v.Name(), b.v.Name()), cmp.Compare(a.fr.site, b.fr.site))
		}) {
			if d, ok := s.rootIn(c.fr, c.v, p, c.site); ok {
				desc = d
				s.leads[visit] = true
				return true, true
			}
		}
		return false, false
	}}
	ok = pw.walk(v, p, by)
	if !ok && pw.cutBelow() {
		s.cut = true
	}
	return desc, ok
}

// holdsMemory reports whether a value of type t can lead to other memory.
func holdsMemory(t types.Type) bool {
	_, basic := t.Underlying().(*types.Basic)
	return !basic
}

// writeOutOfSight returns what the handler registered at sp is seen to write of the memory it shares although
// checkHandlerWrites found no write (seenwrite.go), as the end of a message, or "".
func (st *state) writeOutOfSight(sp spawnSite) string {
	bodies, _ := st.handlerRoots(sp)
	for _, h := range bodies {
		for v := range h.roots {
			if p, ok := v.(*ssa.Parameter); ok && st.writesSeenParam(h.fn, slices.Index(h.fn.Params, p)) {
				return ", which the handler may write"
			}
			if fv, ok := v.(*ssa.FreeVar); ok && st.writesSeenFree(h.fn, slices.Index(h.fn.FreeVars, fv)) {
				return ", which the handler may write"
			}
		}
	}
	for _, h := range bodies {
		if g := st.globalWrittenBy(h.fn); g != "" {
			return ", and the handler may write package variable " + g
		}
	}
	return ""
}

// unprovenWrite is writeOutOfSight where the handler shares a variable of the function around the literal that registers
// it. There a function that is not known, or a summary that says it writes, is enough.
func (st *state) unprovenWrite(sp spawnSite) string {
	bodies, all := st.handlerRoots(sp)
	if !all {
		return ", which the handler may write"
	}
	for _, h := range bodies {
		sum := st.summary(h.fn)
		for v := range h.roots {
			if p, ok := v.(*ssa.Parameter); ok && sum.writes(slices.Index(h.fn.Params, p)) {
				return ", which the handler may write"
			}
			if fv, ok := v.(*ssa.FreeVar); ok && sum.writesFree(slices.Index(h.fn.FreeVars, fv)) {
				return ", which the handler may write"
			}
		}
	}
	return st.writeOutOfSight(sp)
}

// checkHandlerWrites reports SAFE008 for the handler registered at sp.
func (st *state) checkHandlerWrites(sp spawnSite, regPos token.Pos) {
	walk := st.summaryWalk()
	before := walk.total
	shared := map[frame]map[ssa.Value]string{}
	held := map[frame]map[ssa.Value]map[heldAt]int{}
	mem := &handlerMemory{walk: walk, shared: shared, held: held}
	if observeWalk != nil {
		defer func() { observeWalk(st.pass.Pkg, walk.total-before) }()
	}
	// A frame waits in the queue once however many values are added to it meanwhile: queueing it
	// per value scanned a function with a hundred shared parameters a hundred times.
	var queue []frame
	queued := map[frame]bool{}
	bodies, _ := st.handlerRoots(sp)
	started := map[*ssa.Function]bool{}
	for _, h := range bodies {
		started[h.fn] = true
		if start := (frame{fn: h.fn}); len(h.roots) > 0 {
			shared[start] = h.roots
			queue = append(queue, start)
			queued[start] = true
		}
	}
	if len(queue) == 0 {
		return
	}
	add := func(fr frame, v ssa.Value, desc string) {
		if shared[fr] == nil {
			shared[fr] = map[ssa.Value]string{}
		}
		if _, ok := shared[fr][v]; ok {
			return
		}
		shared[fr][v] = desc
		mem.nowShared(frameParam{fr, v})
		if !queued[fr] {
			queued[fr] = true
			queue = append(queue, fr)
		}
	}
	know := func(fr frame) int { return len(shared[fr]) + len(held[fr]) }
	// hold records that param of fr is v at a call in from, and scans fr again when from knows more
	// than it did the last time.
	hold := func(fr frame, param ssa.Value, from heldAt) {
		if held[fr] == nil {
			held[fr] = map[ssa.Value]map[heldAt]int{}
		}
		if held[fr][param] == nil {
			held[fr][param] = map[heldAt]int{}
		}
		if was, ok := held[fr][param][from]; ok && was >= know(from.fr) {
			return
		}
		if _, ok := held[fr][param][from]; !ok {
			mem.nowHeld(frameParam{fr, param}, from)
		}
		held[fr][param][from] = know(from.fr)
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
		fn := cur.fn
		at := func(ins ssa.Instruction) token.Pos { return cur.at(ins, regPos) }
		// safe reports whether ins may write the shared memory v points to: see handleronce.go.
		safe := func(ins ssa.Instruction, v ssa.Value) bool {
			return !started[fn] && st.lockedWrite(fn, ins, v) || st.onceWrite(fn, v)
		}
		into := func(callee *ssa.Function, ins ssa.Instruction) frame { return cur.into(callee, ins, regPos) }
		// Guarded memory found inside new memory (a copy of a guarded list, say) is left to SAFE009.
		// Where v itself is guarded memory the caller has decided that already.
		guardEnds := func(v ssa.Value) func(ssa.Value) bool {
			if _, guarded := st.slotOf(v); guarded {
				return nil
			}
			return func(v ssa.Value) bool {
				_, guarded := st.guardedAt(v)
				return guarded
			}
		}
		root := func(v ssa.Value) (string, bool) {
			return mem.rootIn(cur, v, nil, nil, guardEnds(v))
		}
		// given is root for a value handed to a call: a struct handed over by value gives the callee
		// the shared memory its fields point to. Shareable memory is left out.
		given := func(v ssa.Value, ins ssa.Instruction) (string, bool) {
			for {
				if m, ok := v.(*ssa.MakeInterface); ok {
					v = m.X
				} else if c, ok := v.(*ssa.ChangeInterface); ok {
					v = c.X
				} else {
					break
				}
			}
			if st.cls.Shareable(v.Type()) {
				return "", false
			}
			ends := guardEnds(v)
			for _, part := range valueParts(v.Type()) {
				if st.cls.Shareable(part.t) {
					continue
				}
				if desc, ok := mem.rootIn(cur, v, part.path, ins, ends); ok {
					return desc, true
				}
			}
			return "", false
		}
		// pass hands v, an argument or a captured value at ins, to param of callee.
		pass := func(callee *ssa.Function, param, v ssa.Value, ins ssa.Instruction) {
			if desc, ok := root(v); ok {
				add(into(callee, ins), param, desc)
				return
			}
			if !holdsMemory(v.Type()) {
				return
			}
			// v is new memory. It may hold shared memory, so many loads into it.
			var inside *accessPath
			ends := guardEnds(v)
			for range rootWalkLoads {
				inside = inside.before(stepSome, 0, nil)
				if mem.leadsToRoot(cur, v, inside, ins, ends) {
					hold(into(callee, ins), param, heldAt{cur, v, ins})
					return
				}
			}
		}
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			// A walk back from a value this instruction uses that ran out of budget did not find
			// shared memory and did not rule it out: say so here, where it gave up.
			walk.cut = false
			defer func() {
				if walk.cut {
					st.report(at(ins), HandlerWriteCut, fmt.Sprintf(
						"where a value used here comes from could not be followed to the end (%s), so a write here to memory a handler shares with every concurrent request may be unreported",
						rootWalkLimits()))
				}
			}()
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
				if desc, ok := root(acc.addr); ok && !safe(ins, acc.addr) && once(at(ins)) {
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
					if desc, ok := given(v, ins); ok && !st.cls.Shareable(v.Type()) && once(at(ins)) {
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
				if known, all := st.calledFunctions(fn, cc.Value); all && !st.sharedClosureWrites(known, rest, root) {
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
					if desc, ok := given(v, ins); ok && !st.cls.Shareable(v.Type()) && once(at(ins)) {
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
							if j < len(argFn.FreeVars) {
								pass(argFn, argFn.FreeVars[j], b, ins)
							}
						}
					}
				}
			}
			for _, t := range targets {
				callee := t.fn
				if len(callee.Blocks) == 0 || !st.followable(callee) {
					sum := st.summary(callee)
					st.checkCalleeWrites(at(ins), cc, callee, func(v ssa.Value) (string, bool) {
						desc, ok := given(v, ins)
						// What the callee keeps it may write later.
						kept := false
						for i, a := range cc.Args {
							kept = kept || a == v && sum.leaks(i)
						}
						if ok && !kept && safe(ins, v) {
							return "", false
						}
						return desc, ok
					}, sp, regPos, once)
					continue
				}
				for i, a := range cc.Args {
					if i >= len(callee.Params) {
						break
					}
					pass(callee, callee.Params[i], a, ins)
				}
				if t.mc == nil {
					continue
				}
				for j, b := range t.mc.Bindings {
					if j < len(callee.FreeVars) {
						pass(callee, callee.FreeVars[j], b, ins)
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
func (st *state) sharedClosureWrites(known []calledFunc, rest []ssa.Value, root func(ssa.Value) (string, bool)) bool {
	fromShared := slices.ContainsFunc(rest, func(v ssa.Value) bool {
		_, ok := root(v)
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
func (st *state) checkCalleeWrites(pos token.Pos, cc *ssa.CallCommon, callee *ssa.Function, root func(ssa.Value) (string, bool), sp spawnSite, regPos token.Pos, once func(token.Pos) bool) {
	sum := st.summary(callee)
	for i, a := range cc.Args {
		desc, ok := root(a)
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
// Handlers that do not resolve to a function body of this program give nothing, and then all is false. A factory is
// followed through every one of its returns, so an early `return nil` guard does not hide the
// handler it builds further down; a result that is not a function (nil, an error) adds nothing.
// A handler read from a map, a slice or a local variable is any of those stored there, also where a function
// literal that captured the variable stores or reads it. One that a literal is passed is what its calls pass.
// Each value is looked at once, so the walk ends without a count: a constructor that leads back
// to a value already visited (one that only ever returns its own result) builds no handler.
func (st *state) handlerRoots(sp spawnSite) (out []handlerBody, all bool) {
	if !sp.Repeated {
		return nil, true
	}
	prog := st.ssa.Pkg.Prog
	all = true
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
	// cellAt returns the uses of the local variable at addr, or of the one a literal captured there.
	cellAt := func(addr ssa.Value) (cell *ssa.Alloc, uses cellUses) {
		switch x := addr.(type) {
		case *ssa.Alloc:
			cell = x
		case *ssa.FreeVar:
			cell = cellOfFreeVar(x)
		}
		if cell != nil && cell.Referrers() != nil {
			uses = usesOfCell(cell)
		}
		if uses.open || len(uses.stores) == 0 {
			all = false
		}
		return cell, uses
	}
	// resolvePassed resolves what the calls of a literal pass for its parameter p.
	resolvePassed := func(p *ssa.Parameter, resolve func(ssa.Value)) {
		fn := p.Parent()
		i := slices.Index(fn.Params, p)
		if fn.Parent() == nil || st.contracts == nil || i < 0 {
			all = false
			return
		}
		if len(st.contracts.callSitesOf[fn]) == 0 || st.contracts.openCallers[fn] && !onlyCalled(fn) {
			all = false
		}
		for _, site := range st.contracts.callSitesOf[fn] {
			if args := site.ins.Common().Args; i < len(args) {
				resolve(args[i])
			}
		}
	}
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
				if cell, uses := cellAt(mv.X); cell != nil && !seen[cell] {
					seen[cell] = true
					for _, st := range uses.stores {
						resolveMap(st.Val)
					}
					for _, load := range uses.loads {
						for _, ref := range *load.Referrers() {
							if mu, ok := ref.(*ssa.MapUpdate); ok && mu.Map == load {
								resolve(mu.Value)
							}
						}
					}
				}
			}
		case *ssa.Parameter:
			resolvePassed(mv, resolveMap)
		case *ssa.Phi:
			for _, e := range mv.Edges {
				resolveMap(e)
			}
		default:
			all = false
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
			if cell, uses := cellAt(x.X); cell != nil && x.Op == token.MUL {
				resolveElems(cell)
				for _, st := range uses.stores {
					resolveElems(st.Val)
				}
				for _, load := range uses.loads {
					resolveElems(load)
				}
			}
		case *ssa.Parameter:
			resolvePassed(x, resolveElems)
		case *ssa.Alloc:
			resolveStores(x, resolveElems) // the whole array, or a slice kept in a variable
		case *ssa.Call:
			if b, ok := x.Call.Value.(*ssa.Builtin); ok && b.Name() == "append" {
				for _, a := range x.Call.Args {
					resolveElems(a)
				}
			} else {
				all = false
			}
		case *ssa.Const:
		default:
			all = false
		}
	}
	resolve = func(v ssa.Value) {
		if v == nil || seen[v] {
			return
		}
		seen[v] = true
		switch x := v.(type) {
		case *ssa.Const:
		case *ssa.Function:
			add(x, map[ssa.Value]string{}) // it captured nothing, but may use package variables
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
				if callee := tup.Call.StaticCallee(); callee == nil || !resolveReturns(callee, x.Index) {
					all = false
				}
			default:
				all = false
			}
		case *ssa.Index:
			resolveElems(x.X)
		case *ssa.UnOp:
			if x.Op != token.MUL {
				all = false
				return
			}
			switch addr := x.X.(type) {
			case *ssa.IndexAddr:
				resolveElems(addr.X)
			case *ssa.Alloc, *ssa.FreeVar:
				_, uses := cellAt(addr)
				for _, st := range uses.stores {
					resolve(st.Val)
				}
			default:
				if vals, ok := st.heldAtInit(x); ok {
					all = all && len(vals) > 0
					for _, val := range vals {
						resolve(val)
					}
					return
				}
				// A field, say. What another value stands for is only taken from an answer that is complete.
				leaves, incomplete := st.ask().origins(x.Parent(), x)
				if incomplete || len(leaves) == 0 {
					all = false
					return
				}
				for _, lf := range leaves {
					resolve(lf.v)
				}
			}
		case *ssa.Parameter:
			resolvePassed(x, resolve)
		case *ssa.Call:
			if callee := x.Call.StaticCallee(); callee != nil && resolveReturns(callee, 0) {
				return
			}
			all = false // what else the callee puts in the handler is not known
			for _, a := range x.Call.Args {
				if spawnedFunc(prog, a, sp.HandlerMethod) != nil {
					resolve(a)
					return
				}
			}
			for _, a := range x.Call.Args {
				if holdsHandler(a, sp.HandlerMethod) {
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
		default:
			all = false
		}
	}
	resolve(sp.fn)
	return out, all
}

// onlyCalled reports whether each use of the function literal fn is a call of it by name, so that the calls in sight
// are all there are. openCallers says of any literal that captured something that it has others.
func onlyCalled(fn *ssa.Function) bool {
	for _, ref := range *fn.Referrers() {
		mc, ok := ref.(*ssa.MakeClosure)
		if !ok {
			return false
		}
		for _, use := range *mc.Referrers() {
			if _, dbg := use.(*ssa.DebugRef); dbg {
				continue
			}
			call, ok := use.(ssa.CallInstruction)
			if !ok || call.Common().Value != mc || slices.Contains(call.Common().Args, ssa.Value(mc)) {
				return false
			}
		}
	}
	return true
}

// holdsHandler reports whether v is a handler that spawnedFunc cannot name, because it is read from a variable: a
// function, converted to a handler or not, or an interface value with the handler's method.
func holdsHandler(v ssa.Value, handlerMethod string) bool {
	if mi, ok := v.(*ssa.MakeInterface); ok {
		v = mi.X
	}
	if _, isFunc := v.Type().Underlying().(*types.Signature); isFunc {
		return true
	}
	if iface, ok := v.Type().Underlying().(*types.Interface); ok && handlerMethod != "" {
		for m := range iface.Methods() {
			if m.Name() == handlerMethod {
				return true
			}
		}
	}
	return false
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

// isNonDereferencingUse reports whether ins references operand w without dereferencing any
// memory reachable through w. It is aligned with accessesOf so SAFE003, SAFE008, SAFE009, and
// graph summaries agree on which SSA instructions access memory:
//   - builtin len/cap on a slice or array value (reads only the local slice header or constant length;
//     maps and pointer-to-array values are excluded because len(m) reads hmap.count concurrently)
//   - *ssa.Slice when w is the base operand ins.X and every downstream use of the derived slice
//     header is itself non-dereferencing (index operands Low/High/Max are excluded)
//   - *ssa.MakeClosure when w is only a captured binding operand and the closure value itself has
//     no dereferencing, escaping, or invoking uses
//   - *ssa.UnOp(MUL) loading a slice header from a local *ssa.Alloc cell that is never written
//     concurrently (single dominating store in the same function, not re-executed without
//     re-allocating the cell, and not open) when every downstream use of the loaded slice header
//     is itself non-dereferencing
func isNonDereferencingUse(ins ssa.Instruction, w ssa.Value) bool {
	return isNonDereferencingUseSeen(ins, w, nil)
}

func isNonDereferencingUseSeen(ins ssa.Instruction, w ssa.Value, seen map[ssa.Value]bool) bool {
	if ins == nil || w == nil {
		return false
	}
	switch ins := ins.(type) {
	case *ssa.Call:
		b, ok := ins.Call.Value.(*ssa.Builtin)
		if !ok || len(ins.Call.Args) != 1 || ins.Call.Args[0] != w {
			return false
		}
		if b.Name() != "len" && b.Name() != "cap" {
			return false
		}
		if w.Type() == nil {
			return false
		}
		switch w.Type().Underlying().(type) {
		case *types.Slice, *types.Array:
			return true
		}
		return false
	case *ssa.Slice:
		if ins.X != w || ins.Low == w || ins.High == w || ins.Max == w {
			return false
		}
		return allNonDereferencingUses(ins, seen)
	case *ssa.MakeClosure:
		if ins.Fn == w || !slices.Contains(ins.Bindings, w) {
			return false
		}
		return allNonDereferencingUses(ins, seen)
	case *ssa.UnOp:
		if ins.Op != token.MUL || ins.X != w || ins.Type() == nil {
			return false
		}
		if _, isSlice := ins.Type().Underlying().(*types.Slice); !isSlice {
			return false
		}
		cell, ok := w.(*ssa.Alloc)
		if !ok {
			return false
		}
		if !allNonDereferencingUses(ins, seen) {
			return false
		}
		return isImmutableSliceCellLoad(cell, ins)
	}
	return false
}

// allNonDereferencingUses reports whether every referrer of v is a DebugRef or a
// non-dereferencing use of v.
func allNonDereferencingUses(v ssa.Value, seen map[ssa.Value]bool) bool {
	refs := v.Referrers()
	if refs == nil {
		return false
	}
	if len(*refs) == 0 {
		return true
	}
	if seen[v] {
		return true
	}
	if seen == nil {
		seen = map[ssa.Value]bool{}
	}
	seen[v] = true
	for _, r := range *refs {
		if _, dbg := r.(*ssa.DebugRef); dbg {
			continue
		}
		if !isNonDereferencingUseSeen(r, v, seen) {
			return false
		}
	}
	return true
}

// isImmutableSliceCellLoad reports whether cell is a local slice variable whose header cell is
// never modified concurrently with load (zero stores, or a single dominating store in the same
// function that cannot execute again after load without re-allocating cell).
func isImmutableSliceCellLoad(cell *ssa.Alloc, load *ssa.UnOp) bool {
	uses := usesOfCell(cell)
	if uses.open {
		return false
	}
	switch len(uses.stores) {
	case 0:
		return true
	case 1:
		st := uses.stores[0]
		if st.Parent() != cell.Parent() || st.Parent() != load.Parent() {
			return false
		}
		if !ssautil.Dominates(st, load) {
			return false
		}
		return !reachableWithoutKill(load, st, cell)
	default:
		return false
	}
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
// whose bodies are not here, and the answers about results of functions whose bodies are, by access
// path (rootpath.go). Keeping those makes a chain of getters cost one walk per function instead of
// one per path: without it a chain of N functions with two returns each is walked 2^N times when it
// leads nowhere.
type rootWalk struct {
	// sums returns a callee's summary; nil for a walk that reads none, where the result of a call
	// into another package ends the walk.
	sums    func(*ssa.Function) *summary
	results map[resultKey]*resultQuery
	ids     pathIDs
	// solving is set while a question about a result is being answered; open are the questions
	// first asked meanwhile.
	solving bool
	open    []*resultQuery
	// steps are those taken since begin, and spent is set when they reached rootSolveBudget.
	steps int
	spent bool
	// total are the steps taken by everything that was asked of this rootWalk.
	total int
	// cut is set when a walk stopped on a budget (rootWalkLimits) instead of at an answer: its
	// "no" then means "not found", not "not there". The caller clears it before the walks it asks
	// about and reads it after.
	cut bool
}

// newRootWalk returns a walk that reads callee summaries from sums; with nil it reads none, and the
// result of a call into another package ends the walk.
func newRootWalk(sums func(*ssa.Function) *summary) *rootWalk {
	return &rootWalk{
		sums:    sums,
		results: map[resultKey]*resultQuery{},
		ids:     pathIDs{paths: map[pathStep]pathID{}, known: map[types.Type]int{}},
	}
}
