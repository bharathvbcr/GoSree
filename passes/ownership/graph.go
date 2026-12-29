package ownership

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"
	"sync"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/alias"
	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/internal/kinds"
	"github.com/bharathvbcr/gosree/internal/spawners"
	"github.com/bharathvbcr/gosree/internal/ssautil"
	"github.com/bharathvbcr/gosree/internal/stdlib"
)

// The alias analysis is per-function Steensgaard unification: every pointer-bearing SSA value has a
// class, derivations (field and index addresses, slicing, conversions, phis) join their operand's
// class, a load yields a member of the base class's pointee, and a store joins the stored value into
// the address's pointee. It is flow-insensitive and field-insensitive on purpose: coarse aliasing
// over-reports, it never under-reports. Only the move kill in check.go is flow-sensitive.

type eventKind uint8

const (
	// evForeign: a value of unknown provenance (parameter, package variable, call result) joins the class.
	evForeign eventKind = iota
	// evEscape: the class flows somewhere that outlives the call or is visible to other code.
	evEscape
	// evReturn: the class is returned.
	evReturn
	// evTransfer: the class is moved to another goroutine or to an owned parameter.
	evTransfer
	// evWrite: memory is written through a value of the class (writeOf), here or in a callee. It is
	// not a leak; summaries read it along the forward pointee chain only (pointsTo).
	evWrite
	// evRead: memory is read through a value of the class (accessesOf), here or in a callee.
	evRead
	// evReflectStruct: a value of the class is inspected via reflection (e.g. reflect.ValueOf, fmt).
	evReflectStruct
	// evRelease: a mutex reachable from a value of the class may be unlocked here or in a callee.
	evRelease
)

type event struct {
	kind   eventKind
	instr  ssa.Instruction // nil for parameters and free variables
	pos    token.Pos
	desc   string
	param  int         // index of the parameter (or -1); the parameter's own foreign event is not a leak of itself
	free   int         // index of the free variable (or -1)
	global *ssa.Global // set when the event originates from a package variable
	// byContract is 1 + the index of the parameter whose contract at a call of this function
	// accounts for this event, or 0. Two kinds of event are accounted for: a publish of the
	// parameter that the index records for the function (directPublish, or a callForwards rule
	// that resolves to a publisher), and the call of a callable or receiver parameter that is
	// handed the parameter, which is what a callForwards rule stands for. A caller that finds the
	// argument published treats these as the publish and every other event as something else the
	// function does with the argument (summary.leaksBesidesContract).
	byContract int
}

func (e event) accountedTo(param int) bool { return e.byContract == param+1 }

type node = alias.Node[[]event]

type transfer struct {
	instr        ssa.Instruction
	caseBlock    *ssa.BasicBlock
	v            ssa.Value
	pos          token.Pos
	what         string
	opPos        token.Pos
	index        int
	freezesToImm bool
	// held: v is the address of a variable, and what is transferred is the variable's value: a
	// closure that captured the variable publishes it (transferHeld). The variable and its
	// value are one region, so the checks read v's as for any transfer.
	held   bool
	heldMC *ssa.MakeClosure
	// guardedStore: v is a non-shareable value stored into //gosree:guarded_by memory
	// (guardedSlot). checkTransfer checks post-store uses (SAFE003) that execute without
	// holding guardedSlot's mutex, skipping exempt stores (guardExempt) and SAFE002/SAFE004.
	guardedStore bool
	guardedSlot  slot
	// byHelper: v is started or given to a goroutine by a function of the program (transferSpawn, transferMove),
	// which may do so more than once, or with something else that shares its memory (checkSharedStart).
	byHelper bool
	// appended: v is an argument of the append whose result is stored.
	appended bool
	// kept: context.WithValue stores the value in a context that stays with this goroutine
	// (keptInContext). If this function owns the value, it may go on using it (checkKept).
	kept bool
	// lent: v is a reader that Start lends to a goroutine as the Stdin of a command (lentStdin). All that is
	// checked is that no method of v is called meanwhile (SAFE003): it has no evTransfer, and is not a
	// move for other rules.
	lent *lentReader
}

const (
	// maxInlineDepth bounds how deep literals called in one place and range-over-func bodies are inlined into
	// one another.
	maxInlineDepth = 16
	// maxInlineBlocks bounds how many blocks are inlined into one function in all.
	maxInlineBlocks = 512
)

// inlineSite records a virtually inlined closure call (the one call of a literal, or a range-over-func yield
// closure) within an enclosing function's graph.
type inlineSite struct {
	call        *ssa.Call
	mc          *ssa.MakeClosure
	callee      *ssa.Function
	isRange     bool
	jumpTargets map[int64]*ssa.BasicBlock // range-over-func jump code -> parent dispatch target
	onStop      map[ssa.Value]bool        // see usedOnStop; nil until asked
}

// iterates reports whether the site is a range over the iterator v: the call uses it, though the loop body is
// inlined.
func (s *inlineSite) iterates(v ssa.Value) bool { return s.isRange && s.call.Call.Value == v }

type graph struct {
	localReaches map[*ssa.Function]*cfgReach // see localReach
	// leftOut are pairs of classes that a call of an interface method joins, which the graph leaves apart (leaveOut).
	leftOut [][2]*node
	// strict: the graph is for strictSummary.
	strict     bool
	st         *state
	fn         *ssa.Function
	alias      *alias.Graph[[]event]
	transfers  []transfer
	keptAt     map[ssa.Instruction]bool // the instructions of the transfers that are kept
	final      map[ssa.Value]bool
	ownedFree  bool
	rev        map[*node][]*node
	defers     []*ssa.Defer
	idx        map[ssa.Instruction]int
	regions    map[*node]map[*node]bool
	regionVals map[*node][]ssa.Value
	classVals  map[*node][]ssa.Value
	reach      *cfgReach
	regStack   []*node
	astIdx     *funcASTIndex
	// cutCalls are the calls whose callees could not all be found while they pass an argument one
	// of them could publish (applyCallContract). checkTransfers reports them (TransferCut).
	cutCalls []ssa.Instruction
	// bfsSteps tracks cumulative CFG block visits across useAfterForGraph walks for fn.
	bfsSteps int
	// closureSkip records closure bindings that access only read-only Shareable fields (and have
	// no conflicting post-capture parent write) and are therefore omitted from the closure region.
	closureSkip map[*ssa.MakeClosure]map[int]bool
	// closureProj records non-escaping field-path projections for closure bindings so checkUseAfter
	// and computeJoins can operate at projected place granularity.
	closureProj map[*ssa.MakeClosure]map[int]freeVarProjection
	// releaseParams / releaseFree / releasesGlobal track mutex unlocks reachable from parameters,
	// free variables, or package globals even when the mutex or struct type is shareable.
	releaseParams  []bool
	releaseFree    []bool
	releasesGlobal bool
	// fieldSpawns are struct-field stores that register concurrent callbacks/handlers (e.g.
	// http.Server.Handler, http.Server.ConnState, sync.Pool.New, httptrace.ClientTrace hooks).
	fieldSpawns []spawnSite
	// Virtual inlining state for literals called in one place and range-over-func bodies.
	inlineSites        map[ssa.Instruction]*inlineSite
	inlineCallee       map[*ssa.Function]*inlineSite
	inlinedMCs         map[ssa.Instruction]bool
	skippedMCs         map[*ssa.MakeClosure]bool
	inlinedBindings    map[*ssa.FreeVar]ssa.Value
	inlinedArgs        map[*ssa.Parameter]ssa.Value
	inlinedFuncs       []*ssa.Function
	inlineActive       map[*ssa.Function]bool
	inlineDepth        int
	inlineBlocks       int
	inlineReturnResult ssa.Value
	inlineIsRange      bool
}

func (g *graph) hasInlined() bool { return g != nil && len(g.inlineSites) > 0 }

// fnAt is the function whose body holds ins: g's own, or one inlined into it.
func (g *graph) fnAt(ins ssa.Instruction) *ssa.Function {
	if ins != nil && ins.Parent() != nil {
		return ins.Parent()
	}
	return g.fn
}

// funcs returns g's function and those inlined into it.
func (g *graph) funcs() []*ssa.Function {
	return append([]*ssa.Function{g.fn}, g.inlinedFuncs...)
}

// siteIn returns the instruction of fn that runs ins: ins itself, or the call of the inlined literal that
// ins is in, however deep. nil if ins is in no literal that fn calls.
func (g *graph) siteIn(fn *ssa.Function, ins ssa.Instruction) ssa.Instruction {
	for ins != nil && ins.Parent() != fn {
		site := g.inlineCallee[ins.Parent()]
		if site == nil {
			return nil
		}
		ins = site.call
	}
	return ins
}

// samePath reports whether two guard paths, one of a literal inlined into g's function or of that function and
// one of another, lead to the same mutex.
func (g *graph) samePath(a, b guardPath) bool {
	return g.outerPath(a) == g.outerPath(b)
}

// outerPath gives p as the outermost function has it. A literal that captured a variable starts at the
// variable; the function may start at the only value that was ever put in it.
func (g *graph) outerPath(p guardPath) guardPath {
	for {
		switch x := p.root.(type) {
		case *ssa.FreeVar:
			if b, ok := g.inlinedBindings[x]; ok {
				p.root = b
				continue
			}
		case *ssa.Parameter:
			if a, ok := g.inlinedArgs[x]; ok {
				outer, ok := pathOf(a)
				if !ok {
					return p
				}
				p = guardPath{outer.root, outer.steps + p.steps}
				continue
			}
		case *ssa.Alloc:
			steps, loaded := strings.CutPrefix(p.steps, "*")
			if u := usesOfCell(x); loaded && !u.open && len(u.stores) == 1 && u.stores[0].Addr == x {
				if outer, ok := pathOf(u.stores[0].Val); ok {
					p = guardPath{outer.root, outer.steps + steps}
					continue
				}
			}
		}
		return p
	}
}

// usePos is where the use u after the transfer t is reported. What a literal does that was put in a variable, and
// called after t, is reported at the call: the literal may be written above t.
func (g *graph) usePos(u use, t transfer) token.Pos {
	pos := u.pos
	for site := g.inlineCallee[u.at.Parent()]; site != nil; site = g.inlineCallee[site.call.Parent()] {
		if g.siteIn(site.callee, t.instr) != nil {
			break
		}
		lit := site.callee.Syntax()
		if !site.isRange && lit != nil && site.call.Pos() != lit.End() { // not func() { ... }()
			pos = site.call.Pos()
		}
	}
	return pos
}

// deferredTo returns the function at whose return d runs. The body of a range over a function defers to the
// function the loop is in.
func (g *graph) deferredTo(d *ssa.Defer) *ssa.Function {
	fn := d.Parent()
	for site := g.inlineCallee[fn]; site != nil && site.isRange; site = g.inlineCallee[fn] {
		fn = site.call.Parent()
	}
	return fn
}

// defOf returns the instruction that makes w. For what an inlined literal captured or was passed that is where
// the function around it made it: each time round a loop that is a new value.
func (g *graph) defOf(w ssa.Value) ssa.Instruction {
	for {
		var outer ssa.Value
		switch x := w.(type) {
		case *ssa.FreeVar:
			outer = g.inlinedBindings[x]
		case *ssa.Parameter:
			outer = g.inlinedArgs[x]
		}
		if outer == nil {
			def, _ := w.(ssa.Instruction)
			return def
		}
		w = outer
	}
}

func (st *state) buildGraph(fn *ssa.Function) *graph { return st.buildGraphOf(fn, false) }

// buildGraphOf builds the graph of fn. For strict, see strictSummary.
func (st *state) buildGraphOf(fn *ssa.Function, strict bool) *graph {
	g := &graph{
		strict:        strict,
		st:            st,
		fn:            fn,
		idx:           map[ssa.Instruction]int{},
		regions:       map[*node]map[*node]bool{},
		regionVals:    map[*node][]ssa.Value{},
		releaseParams: make([]bool, len(fn.Params)),
		releaseFree:   make([]bool, len(fn.FreeVars)),
	}
	g.alias = alias.New[[]event](alias.Hooks[[]event]{
		Filter: func(v ssa.Value) bool {
			if _, guarded := g.st.localGuards[v]; guarded {
				// A guarded local's cell is shared by design; SAFE009 checks its accesses.
				return false
			}
			if g.final[v] {
				return false
			}
			switch v := v.(type) {
			case *ssa.Const, *ssa.Function, *ssa.Builtin:
				return false
			case *ssa.Global:
				return true
			case *ssa.Alloc:
				return !g.st.cls.Shareable(v.Type())
			case *ssa.UnOp:
				if v.Op == token.MUL && g.final[v.X] {
					// Loading from a final shareable cell yields a proven-shareable value.
					return false
				}
				return !isProvenShareable(g.st, v)
			default:
				return !isProvenShareable(g.st, v)
			}
		},
		OnNewNode: func(v ssa.Value, n *node) {
			if gv, ok := v.(*ssa.Global); ok {
				d := "package variable " + gv.Name()
				n.Data = append(n.Data,
					event{kind: evForeign, pos: gv.Pos(), desc: d, param: -1, free: -1, global: gv},
					event{kind: evEscape, pos: gv.Pos(), desc: "stored in " + d, param: -1, free: -1, global: gv})
			}
		},
		OnUnion: func(dst, src *node) {
			dst.Data = append(dst.Data, src.Data...)
			src.Data = nil
		},
		OnNilSource: func(ins ssa.Instruction, dst *node, src ssa.Value) {
			switch ins.(type) {
			case *ssa.FieldAddr, *ssa.Field:
				g.add(dst, ev(evForeign, ins, "a field of shared value "+src.Type().String()))
			case *ssa.IndexAddr, *ssa.Index:
				g.add(dst, ev(evForeign, ins, "an element of shared value "+src.Type().String()))
			case *ssa.ChangeInterface:
				g.add(dst, ev(evForeign, ins, "conversion of a shared interface value"))
			case *ssa.TypeAssert:
				g.add(dst, ev(evForeign, ins, "type assertion on a value of shared type "+src.Type().String()))
			case *ssa.UnOp:
				g.add(dst, ev(evForeign, ins, "load through a shared pointer of type "+src.Type().String()))
			}
		},
		OnNilDest: func(ins ssa.Instruction, val *node, _ ssa.Value) {
			switch ins.(type) {
			case *ssa.Store:
				g.add(val, ev(evEscape, ins, "stored through a shared pointer"))
			case *ssa.MapUpdate:
				g.add(val, ev(evEscape, ins, "stored in a shared map"))
			}
		},
	})
	for _, b := range fn.Blocks {
		for i, ins := range b.Instrs {
			g.idx[ins] = i
			if d, ok := ins.(*ssa.Defer); ok {
				g.defers = append(g.defers, d)
			}
		}
	}
	g.final = finalCells(st, fn)
	g.ownedFree = closureIsGoroutineBody(fn)
	for i, p := range fn.Params {
		n := g.val(p)
		if n == nil || st.isIsoParam(p) {
			continue
		}
		n.Data = append(n.Data, event{kind: evForeign, pos: p.Pos(), desc: "parameter " + p.Name(), param: i, free: -1})
	}
	for i, fv := range fn.FreeVars {
		n := g.val(fv)
		if n == nil || g.ownedFree {
			continue
		}
		n.Data = append(n.Data, event{kind: evForeign, pos: fv.Pos(), desc: "captured variable " + fv.Name(), param: -1, free: i})
	}
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			g.instr(ins)
		}
	}
	return g
}

// localReach returns the reachability of the blocks of fn, a literal inlined into g's function, within one call.
func (g *graph) localReach(fn *ssa.Function) *cfgReach {
	if r := g.localReaches[fn]; r != nil {
		return r
	}
	if g.localReaches == nil {
		g.localReaches = map[*ssa.Function]*cfgReach{}
	}
	r := buildCFGReach(fn)
	g.localReaches[fn] = r
	return r
}

func (g *graph) ensureReach() *cfgReach {
	if g == nil || g.fn == nil {
		return nil
	}
	if g.reach == nil {
		if g.hasInlined() {
			g.reach = buildVirtualCFGReach(g)
		} else {
			g.reach = buildCFGReach(g.fn)
		}
	}
	return g.reach
}

func (g *graph) ensureClassVals() map[*node][]ssa.Value {
	if g.classVals != nil {
		return g.classVals
	}
	nodes := g.alias.Nodes()
	cv := make(map[*node][]ssa.Value, len(nodes)/2+1)
	for v, n := range nodes {
		if n == nil {
			continue
		}
		switch v.(type) {
		case *ssa.Global, *ssa.Const, *ssa.Function:
			continue
		}
		r := n.Find()
		cv[r] = append(cv[r], v)
	}
	g.classVals = cv
	return cv
}

func (g *graph) idxOf(ins ssa.Instruction) int {
	if g != nil {
		if i, ok := g.idx[ins]; ok {
			return i
		}
	}
	return ssautil.IndexIn(ins)
}

func (g *graph) dominates(a, b ssa.Instruction) bool {
	for a.Parent() != b.Parent() && g.hasInlined() {
		if in := g.siteIn(a.Parent(), b); in != nil {
			// b runs during the call in; what that call itself yields does not exist yet.
			return a != in && g.dominates(a, in)
		}
		// b runs outside the literal that a is in: a has run before it if a runs on every way out of the literal
		// and the literal's call has. The body of a range over a function may not run at all.
		site := g.inlineCallee[a.Parent()]
		if site == nil || site.isRange {
			return false
		}
		for _, blk := range site.callee.Blocks {
			if ret, ok := lastInstr(blk).(*ssa.Return); ok && !g.dominates(a, ret) {
				return false
			}
		}
		a = site.call
		if a == b {
			return false
		}
	}
	if a.Block() == b.Block() {
		return g.idxOf(a) < g.idxOf(b)
	}
	return a.Block().Dominates(b.Block())
}

func (g *graph) val(v ssa.Value) *node { return g.alias.Val(v) }

// valAt returns what is depth pointers below v.
func (g *graph) valAt(v ssa.Value, depth int) *node {
	n := g.val(v)
	for ; n != nil && depth > 0; depth-- {
		n = g.pointee(n)
	}
	return n
}

func (g *graph) union(a, b *node) { g.alias.Union(a, b) }

func (g *graph) pointee(n *node) *node { return g.alias.Pointee(n) }

func (g *graph) join(v, x ssa.Value) { g.alias.Join(v, x) }

func (g *graph) add(n *node, e event) {
	if n == nil {
		return
	}
	n = n.Find()
	n.Data = append(n.Data, e)
}

func ev(kind eventKind, ins ssa.Instruction, desc string) event {
	var pos token.Pos
	if ins != nil {
		pos = ins.Pos()
	}
	return event{kind: kind, instr: ins, pos: pos, desc: desc, param: -1, free: -1}
}

// written records that ins writes through v. Guarded memory is left out: SAFE009 checks every access
// to it, and a write under its mutex is not a race.
func (g *graph) written(ins ssa.Instruction, v ssa.Value, desc string) {
	if _, guarded := g.st.slotOf(v); guarded {
		return
	}
	g.add(g.val(v), ev(evWrite, ins, desc))
}

// read records that ins reads through v.
func (g *graph) read(ins ssa.Instruction, v ssa.Value, desc string) {
	g.add(g.val(v), ev(evRead, ins, desc))
}

// reflectStruct records that ins inspects fields of v (and any values carried inside a variadic or
// literal slice argument) via reflection.
func (g *graph) reflectStruct(ins ssa.Instruction, v ssa.Value, desc string) {
	for _, u := range argValues(v) {
		if n := g.val(u); n != nil {
			g.add(n, ev(evReflectStruct, ins, desc))
		}
	}
	if n := g.val(v); n != nil {
		g.add(n, ev(evReflectStruct, ins, desc))
	}
}

// released records that ins may unlock a mutex reachable from v. Because mutexes (and //gosree:imm
// structs containing them) are shareable and have no Steensgaard node of their own, this walks v
// back through derivations, loads, container indexing, phis, and local alloc stores to mark the
// originating parameters, free variables, and globals directly as well as recording evRelease on any
// non-shareable alias nodes along the way.
func (g *graph) released(ins ssa.Instruction, v ssa.Value, desc string) {
	seen := map[ssa.Value]bool{}
	var walk func(cur ssa.Value)
	walk = func(cur ssa.Value) {
		if cur == nil || seen[cur] {
			return
		}
		seen[cur] = true
		if n := g.val(cur); n != nil {
			g.add(n, ev(evRelease, ins, desc))
		}
		switch x := cur.(type) {
		case *ssa.Parameter:
			if a, ok := g.inlinedArgs[x]; ok {
				walk(a)
				return
			}
			if i := slices.Index(g.fn.Params, x); i >= 0 && i < len(g.releaseParams) {
				g.releaseParams[i] = true
			}
		case *ssa.FreeVar:
			if b, ok := g.inlinedBindings[x]; ok {
				walk(b)
				return
			}
			if j := slices.Index(g.fn.FreeVars, x); j >= 0 && j < len(g.releaseFree) {
				g.releaseFree[j] = true
			}
		case *ssa.Global:
			g.releasesGlobal = true
		case *ssa.FieldAddr:
			walk(x.X)
		case *ssa.Field:
			walk(x.X)
		case *ssa.IndexAddr:
			walk(x.X)
		case *ssa.Index:
			walk(x.X)
		case *ssa.Lookup:
			walk(x.X)
		case *ssa.Slice:
			walk(x.X)
		case *ssa.ChangeType:
			walk(x.X)
		case *ssa.MakeInterface:
			walk(x.X)
		case *ssa.ChangeInterface:
			walk(x.X)
		case *ssa.TypeAssert:
			walk(x.X)
		case *ssa.Extract:
			walk(x.Tuple)
		case *ssa.Phi:
			for _, e := range x.Edges {
				walk(e)
			}
		case *ssa.UnOp:
			if x.Op == token.MUL {
				if a, ok := x.X.(*ssa.Alloc); ok && a.Referrers() != nil {
					for _, ref := range *a.Referrers() {
						if st, ok := ref.(*ssa.Store); ok && st.Addr == a {
							walk(st.Val)
						}
					}
				}
				walk(x.X)
			}
		}
	}
	walk(v)
}

// writtenCaptures records a write through every value closure v captured: a function value whose
// body runs where gosree cannot see it may write all of them.
func (g *graph) writtenCaptures(ins ssa.Instruction, v ssa.Value, desc string) {
	if mc, ok := spawners.UnwrapBoxed(v).(*ssa.MakeClosure); ok {
		for j, b := range mc.Bindings {
			if g.closureBindingSkipped(mc, j) {
				continue
			}
			g.written(ins, b, desc)
		}
	}
}

func (g *graph) closureBindingSkipped(mc *ssa.MakeClosure, idx int) bool {
	return g.closureSkip != nil && g.closureSkip[mc][idx]
}

func (g *graph) closureBindingProj(mc *ssa.MakeClosure, idx int) (freeVarProjection, bool) {
	if g.closureProj == nil {
		return freeVarProjection{}, false
	}
	p, ok := g.closureProj[mc][idx]
	return p, ok
}

func (g *graph) bindClosureCaptures(mc *ssa.MakeClosure, c *node) {
	fn, _ := mc.Fn.(*ssa.Function)
	run := g.onlyRun(mc)
	if run != nil {
		// What it joins of the variables it captures is joined wherever it runs.
		for _, l := range run.joins {
			if a, b := l.A-len(fn.Params), l.B-len(fn.Params); a >= 0 && b >= 0 {
				g.union(g.valAt(mc.Bindings[a], l.DepthA), g.valAt(mc.Bindings[b], l.DepthB))
			}
		}
	}
	for j, b := range mc.Bindings {
		bn := g.val(b)
		if bn == nil || c == nil {
			continue
		}
		if fn != nil && j < len(fn.FreeVars) {
			proj := extractFreeVarPlaces(g.st.cls, fn.FreeVars[j])
			if g.canSkipShareableCapture(mc, b, proj) {
				if g.closureSkip == nil {
					g.closureSkip = map[*ssa.MakeClosure]map[int]bool{}
				}
				if g.closureSkip[mc] == nil {
					g.closureSkip[mc] = map[int]bool{}
				}
				g.closureSkip[mc][j] = true
				continue
			}
			if proj.isFieldProjected() {
				if g.closureProj == nil {
					g.closureProj = map[*ssa.MakeClosure]map[int]freeVarProjection{}
				}
				if g.closureProj[mc] == nil {
					g.closureProj[mc] = map[int]freeVarProjection{}
				}
				g.closureProj[mc][j] = proj
			}
		}
		if run == nil {
			g.union(g.pointee(c), bn)
		}
	}
}

func (g *graph) instr(ins ssa.Instruction) {
	if g.strict {
		if x := g.st.hidden(ins); x != nil {
			g.add(g.val(x), ev(evEscape, ins, "put in an interface value that is taken to be shareable"))
		}
	}
	for _, acc := range accessesOf(ins) {
		switch acc.kind {
		case accessWrite:
			g.written(ins, acc.addr, "written here")
		case accessRead:
			g.read(ins, acc.addr, "read here")
		}
	}
	if _, isMC := ins.(*ssa.MakeClosure); !isMC {
		g.alias.Instr(ins)
	}
	switch ins := ins.(type) {
	case *ssa.MakeClosure:
		if g.inlinedMCs[ins] || g.willInlineMakeClosure(ins) {
			return
		}
		g.recordMakeClosure(ins)
	case *ssa.UnOp:
		if ins.Op == token.ARROW {
			// A received value was moved to this goroutine by its sender: it is owned here.
			g.val(ins)
		}
	case *ssa.Store:
		if sp, ok := fieldSpawnOf(ins); ok {
			g.fieldSpawns = append(g.fieldSpawns, sp)
		}
		g.guardedStoreTransfer(ins, ins.Addr, ins.Val)
	case *ssa.MapUpdate:
		g.guardedStoreTransfer(ins, ins.Map, ins.Key)
		g.guardedStoreTransfer(ins, ins.Map, ins.Value)
	case *ssa.Send:
		g.transferWithOp(ins, ins.X, ins.Pos(), 0, "sent on a channel")
	case *ssa.Select:
		for i, s := range ins.States {
			if s.Dir == types.SendOnly && s.Send != nil {
				cb := selectCaseBlock(ins, i)
				g.transferWithCase(ins, cb, s.Send, s.Pos, i, "sent on a channel in select")
			}
		}
		g.val(ins)
	case *ssa.Return:
		if g.inlineDepth > 0 {
			if !g.inlineIsRange && g.inlineReturnResult != nil {
				if len(ins.Results) == 1 {
					g.join(g.inlineReturnResult, ins.Results[0])
				} else if len(ins.Results) > 1 && g.inlineReturnResult.Referrers() != nil {
					for _, r := range *g.inlineReturnResult.Referrers() {
						if ext, ok := r.(*ssa.Extract); ok && ext.Tuple == g.inlineReturnResult && ext.Index >= 0 && ext.Index < len(ins.Results) {
							g.join(ext, ins.Results[ext.Index])
						}
					}
				}
			}
			return
		}
		for _, r := range ins.Results {
			g.add(g.val(r), ev(evReturn, ins, "returned"))
		}
	case *ssa.Panic:
		g.add(g.val(ins.X), ev(evEscape, ins, "passed to panic"))
	case *ssa.Go:
		g.goStmt(ins)
	case *ssa.Call:
		g.call(ins, ins.Common(), ins)
	case *ssa.Defer:
		g.call(ins, ins.Common(), nil)
	}
}

// guardedStoreTransfer records a guarded-publication transfer when val (a non-shareable,
// non-constant value) is stored into a //gosree:guarded_by destination slot. Same-mutex moves
// (src.muPath == dst.muPath) are skipped. Exemption checks (guardExempt) run in checkTransfers
// once the function graph and guard summaries are available.
func (g *graph) guardedStoreTransfer(ins ssa.Instruction, dstAddr, val ssa.Value) {
	if val == nil {
		return
	}
	if _, isConst := val.(*ssa.Const); isConst || g.st.cls.Shareable(val.Type()) {
		return
	}
	if g.val(val) == nil {
		return
	}
	dst, ok := g.st.slotOf(dstAddr)
	if !ok {
		return
	}
	inSlot := func(v ssa.Value) bool {
		src, ok := g.st.slotOf(v)
		return ok && src.known && dst.known && src.muPath == dst.muPath
	}
	moved := func(v ssa.Value, how string, appended bool) {
		g.transfers = append(g.transfers, transfer{
			instr:        ins,
			v:            v,
			pos:          posOf(ins, ins),
			what:         fmt.Sprintf("%s %s (guarded by %s)", how, dst.name(), dst.guardName()),
			index:        -1,
			guardedStore: true,
			guardedSlot:  dst,
			appended:     appended,
		})
	}
	if !inSlot(val) {
		moved(val, "stored into", false)
		return
	}
	// What was in the slot stays there, but list = append(list, j) puts j in it.
	for _, v := range appendedTo(val) {
		if _, isConst := v.(*ssa.Const); !isConst && !g.st.cls.Shareable(v.Type()) && g.val(v) != nil && !inSlot(v) {
			moved(v, "appended to", true)
		}
	}
}

// appendFed returns the append that takes the element at addr as one of its arguments written out, or nil.
func appendFed(addr ssa.Value) *ssa.Call {
	at, ok := addr.(*ssa.IndexAddr)
	if !ok {
		return nil
	}
	array, ok := at.X.(*ssa.Alloc)
	if !ok || array.Comment != "varargs" {
		return nil
	}
	for _, r := range *array.Referrers() {
		if list, ok := r.(*ssa.Slice); ok {
			for _, r := range *list.Referrers() {
				if c, ok := r.(*ssa.Call); ok && len(c.Call.Args) == 2 && c.Call.Args[1] == list {
					if b, ok := c.Call.Value.(*ssa.Builtin); ok && b.Name() == "append" {
						return c
					}
				}
			}
		}
	}
	return nil
}

// goesInto reports whether the result of append c is stored into memory guarded by mu, itself or through further
// appends to it, and nothing else is done with it but to measure it.
func (st *state) goesInto(c *ssa.Call, mu guardPath) bool {
	in := func(addr ssa.Value) bool {
		s, ok := st.slotOf(addr)
		return ok && s.known && s.muPath == mu
	}
	stored := false
	for _, r := range *c.Referrers() {
		switch r := r.(type) {
		case *ssa.DebugRef:
		case *ssa.Store:
			if r.Val != c || !in(r.Addr) {
				return false
			}
			stored = true
		case *ssa.MapUpdate:
			if r.Value != c || !in(r.Map) {
				return false
			}
			stored = true
		case *ssa.Call:
			b, ok := r.Call.Value.(*ssa.Builtin)
			if !ok {
				return false
			}
			switch b.Name() {
			case "len", "cap":
			case "append":
				if len(r.Call.Args) != 2 || r.Call.Args[0] != c || r.Call.Args[1] == c || !st.goesInto(r, mu) {
					return false
				}
				stored = true
			default:
				return false
			}
		default:
			return false
		}
	}
	return stored
}

// appendedTo returns the values that are written out as arguments of the append that made v, and of the appends
// that made what it appends to: j and k in append(append(s, j), k). A struct or an array is copied into the slice,
// and may be changed after that: it is left out.
func appendedTo(v ssa.Value) []ssa.Value {
	var out []ssa.Value
	for {
		c, ok := v.(*ssa.Call)
		if !ok {
			return out
		}
		if b, ok := c.Call.Value.(*ssa.Builtin); !ok || b.Name() != "append" || len(c.Call.Args) != 2 {
			return out
		}
		v = c.Call.Args[0]
		list, ok := c.Call.Args[1].(*ssa.Slice)
		if !ok {
			continue
		}
		array, ok := list.X.(*ssa.Alloc)
		if !ok || array.Comment != "varargs" {
			continue // append(s, more...)
		}
		for _, r := range *array.Referrers() {
			at, ok := r.(*ssa.IndexAddr)
			if !ok {
				continue
			}
			for _, r := range *at.Referrers() {
				st, ok := r.(*ssa.Store)
				if !ok || st.Addr != at {
					continue
				}
				switch st.Val.Type().Underlying().(type) {
				case *types.Struct, *types.Array:
				default:
					out = append(out, st.Val)
				}
			}
		}
	}
}

func (g *graph) transferWithCase(ins ssa.Instruction, cb *ssa.BasicBlock, v ssa.Value, opPos token.Pos, index int, what string) {
	g.transferFull(ins, cb, v, opPos, index, what, false, 0)
}

func (g *graph) transfer(ins ssa.Instruction, v ssa.Value, what string) {
	g.transferFull(ins, nil, v, token.NoPos, -1, what, false, 0)
}

func (g *graph) transferWithOp(ins ssa.Instruction, v ssa.Value, opPos token.Pos, index int, what string) {
	g.transferFull(ins, nil, v, opPos, index, what, false, 0)
}

// transferPublish records that a call contract publishes v. When v is one of this function's
// parameters and the index holds that the function publishes it, the event is accounted to that
// parameter (event.byContract).
func (g *graph) transferPublish(ins ssa.Instruction, v ssa.Value, index int, what string, freezesToImm bool) {
	g.transferFull(ins, nil, v, token.NoPos, index, what, freezesToImm, g.publishedParam(v))
}

func (g *graph) resolveInlinedBinding(v ssa.Value) ssa.Value {
	seen := map[ssa.Value]bool{}
	for v != nil && !seen[v] {
		seen[v] = true
		switch x := v.(type) {
		case *ssa.UnOp:
			if x.Op == token.MUL {
				v = x.X
				continue
			}
		case *ssa.ChangeType:
			v = x.X
			continue
		case *ssa.MakeInterface:
			v = x.X
			continue
		case *ssa.Convert:
			v = x.X
			continue
		case *ssa.FreeVar:
			b, ok := g.inlinedBindings[x]
			if !ok {
				return nil
			}
			for !seen[b] {
				seen[b] = true
				fv, isFV := b.(*ssa.FreeVar)
				if !isFV {
					return b
				}
				next, ok := g.inlinedBindings[fv]
				if !ok {
					return b
				}
				b = next
			}
			return b
		}
		return nil
	}
	return nil
}

// publishedParam is 1 + the index of the parameter v comes from, when the index records that this
// function publishes that parameter, by itself or through a forward; 0 otherwise.
func (g *graph) publishedParam(v ssa.Value) int {
	ci := g.st.contracts
	if ci == nil {
		return 0
	}
	body := canonicalBodyFn(g.fn)
	p := paramFlowIndex(v, body)
	if p < 0 && len(g.inlinedBindings) > 0 {
		if root := g.resolveInlinedBinding(v); root != nil {
			if alloc, ok := root.(*ssa.Alloc); ok {
				return g.publishedHeld(alloc)
			}
			p = paramFlowIndex(root, body)
		}
	}
	if p < 0 {
		return 0
	}
	if slices.ContainsFunc(ci.directPublish[body], func(s pubArgSpec) bool { return s.argIdx == p }) ||
		slices.ContainsFunc(ci.callForwards[body], func(r callForwardRule) bool { return r.ArgParam == p }) {
		return p + 1
	}
	return 0
}

// forwardedEscape is the escape of a, the argument in slot slot of the dynamic call cc. When the
// call is a forward, that is, its target and a both come from this function's parameters and the
// index holds the callForwards rule for it, the event is accounted to the parameter a comes from:
// what such a call does with a is decided at each call of this function, by that rule.
func (g *graph) forwardedEscape(ins ssa.Instruction, cc *ssa.CallCommon, slot int, a ssa.Value, desc string) event {
	e := ev(evEscape, ins, desc)
	ci := g.st.contracts
	if ci == nil {
		return e
	}
	body := canonicalBodyFn(g.fn)
	target, ok := retForwardOf(cc, body)
	if !ok {
		return e
	}
	if p := paramFlowIndex(a, body); p >= 0 && slices.Contains(ci.callForwards[body], callForwardRule{TargetParam: target.targetParam, MethodName: target.methodName, Slot: slot, ArgParam: p}) {
		e.byContract = p + 1
	}
	return e
}

// handedOn is 1 + the index of the parameter a comes from when everything callee does with its
// parameter i is a forward that this call hands on to this function's own parameters: every
// callForwards rule of callee for parameter i has its target supplied by one of this function's
// parameters, and the index holds the rule that results for this function. 0 otherwise.
func (g *graph) handedOn(cc *ssa.CallCommon, callee *ssa.Function, i int, a ssa.Value) int {
	ci := g.st.contracts
	if ci == nil {
		return 0
	}
	body := canonicalBodyFn(g.fn)
	p := paramFlowIndex(a, body)
	if p < 0 {
		return 0
	}
	rules := 0
	for _, cf := range g.st.callForwardsOf(callee) {
		if cf.ArgParam != i {
			continue
		}
		rules++
		if cf.TargetParam >= len(cc.Args) {
			return 0
		}
		outer := paramFlowIndex(cc.Args[cf.TargetParam], body)
		if outer < 0 || !slices.Contains(ci.callForwards[body], callForwardRule{TargetParam: outer, MethodName: cf.MethodName, Slot: cf.Slot, ArgParam: p}) {
			return 0
		}
	}
	if rules == 0 {
		return 0
	}
	return p + 1
}

func (g *graph) transferFull(ins ssa.Instruction, cb *ssa.BasicBlock, v ssa.Value, opPos token.Pos, index int, what string, freezesToImm bool, byContract int) {
	g.transfers = append(g.transfers, transfer{
		instr:        ins,
		caseBlock:    cb,
		v:            v,
		pos:          ins.Pos(),
		what:         what,
		opPos:        opPos,
		index:        index,
		freezesToImm: freezesToImm,
	})
	e := ev(evTransfer, ins, what)
	e.byContract = byContract
	g.add(g.val(v), e)
}

// transferHeld records that ins publishes the value of the variable at cell: a closure called at
// ins captured the variable and publishes it. cell is the variable's address as this function
// has it, its own or one it captured itself.
func (g *graph) transferHeld(ins ssa.Instruction, cell ssa.Value, what string, freezesToImm bool) {
	g.transferHeldFrom(ins, cell, what, freezesToImm, nil)
}

func (g *graph) transferHeldFrom(ins ssa.Instruction, cell ssa.Value, what string, freezesToImm bool, mc *ssa.MakeClosure) {
	cn := g.val(cell)
	if cn == nil {
		return
	}
	g.transfers = append(g.transfers, transfer{
		instr:        ins,
		v:            cell,
		pos:          ins.Pos(),
		what:         what,
		index:        -1,
		freezesToImm: freezesToImm,
		held:         true,
		heldMC:       mc,
	})
	e := ev(evTransfer, ins, what)
	e.byContract = g.publishedHeld(cell)
	g.add(g.pointee(cn), e)
}

// publishedHeld is 1 + the index of a parameter that the variable at cell may hold and that the
// index records this function to publish, or 0. What a closure's publish of the variable does to
// the parameter is then accounted to the parameter's contract (event.byContract), as it is where
// the parameter itself is published.
func (g *graph) publishedHeld(cell ssa.Value) int {
	alloc, ok := cell.(*ssa.Alloc)
	if !ok || g.st.contracts == nil {
		return 0
	}
	body := canonicalBodyFn(g.fn)
	for _, p := range parametersHeld(alloc, body) {
		if slices.ContainsFunc(g.st.contracts.directPublish[body], func(s pubArgSpec) bool { return s.argIdx == p }) {
			return p + 1
		}
	}
	return 0
}

func selectCaseBlock(sel *ssa.Select, stateIdx int) *ssa.BasicBlock {
	var extract *ssa.Extract
	for _, r := range *sel.Referrers() {
		if ext, ok := r.(*ssa.Extract); ok && ext.Index == 0 {
			extract = ext
			break
		}
	}
	if extract == nil {
		return nil
	}
	for _, r := range *extract.Referrers() {
		bin, ok := r.(*ssa.BinOp)
		if !ok || bin.Op != token.EQL {
			continue
		}
		c, ok := bin.Y.(*ssa.Const)
		if !ok || c.IsNil() || c.Int64() != int64(stateIdx) {
			c, ok = bin.X.(*ssa.Const)
			if !ok || c.IsNil() || c.Int64() != int64(stateIdx) {
				continue
			}
		}
		for _, ir := range *bin.Referrers() {
			if ifIns, ok := ir.(*ssa.If); ok {
				b := ifIns.Block()
				if len(b.Succs) > 0 {
					return b.Succs[0]
				}
			}
		}
	}
	return nil
}

// callTarget is one function a called value may be. mc is the closure that carries its captures,
// nil for a function that has none.
type callTarget struct {
	fn *ssa.Function
	mc *ssa.MakeClosure
	// entered: for a target read out of a variable, the calls by which the variable's address
	// reached each function it was passed to (cellUses.entered). A target stored there was made
	// there, and runs on that function's values (lockset.go, valuesHere).
	entered map[*ssa.Function][]*ssa.Call
}

// cellUses is how a piece of local memory is used: a local variable that lives in memory, a
// struct made with &T{}, or a field of one. It has several names. A variable is an Alloc in the
// function that declares it and a free variable in each closure that captures it. Where its
// address is passed to a function of this package it is that function's parameter, and what that
// function returns of it is the call's result. Where two pointers meet on a branch it is the phi,
// and where its address is kept in a pointer variable it is each load of that variable. Whoever
// asks what the memory may hold has to read the stores through all of them. Reading the Alloc's
// alone takes it at what its own function stores to it.
type cellUses struct {
	// stores are the stores to the memory, through any of its names.
	stores []*ssa.Store
	// loads are the reads of the whole of it.
	loads []*ssa.UnOp
	// fields, elems and slices are the addresses taken of a part of it: a field of a struct, an
	// element of an array, a slice of an array. What is written through them is written to that
	// part, and what becomes of each is for whoever asks about that part to read (usesOfAddress
	// again, on the part's address).
	fields []*ssa.FieldAddr
	elems  []*ssa.IndexAddr
	slices []*ssa.Slice
	// open says an address of the whole of it goes somewhere that is not read here: into a
	// package variable, a field, a slice, a map, a channel or an interface, out of the function
	// that made it, to a function that has no body in sight or is not known, or it has more
	// names than cellViewLimit. Something that is not in stores may then write the memory.
	open bool
	// cut says the walk stopped before it read every name (cellViewLimit, cellWalkBudget). It
	// is open as well, and more: what writes the memory may be anything in sight, a closure over
	// any of this function's values among them, not only something the address was handed to.
	cut bool
	// entered are the calls by which an address of the memory reached each function it was
	// passed to. A store such a function makes is made in a call that one of them made.
	entered map[*ssa.Function][]*ssa.Call
}

// cellViewLimit is how many names of one piece of memory usesOfAddress reads. Past it the memory
// is taken as open.
const cellViewLimit = 64

// cellWalkBudget is how many names usesOfAddress reads in all, in its own walk and in the walks of
// the pointer variables the address is kept in (keptIn), each of which starts with sets of its own.
// Layers of pointer variables that each hold the addresses of several below made those walks
// exponential in the layers. Past it the memory is taken as open.
const cellWalkBudget = 16 * cellViewLimit

// usesOfCell reads every use of the local variable alloc.
func usesOfCell(alloc *ssa.Alloc) cellUses {
	return usesOfAddress(alloc)
}

// usesOfAddress reads every use of the memory at addr (an Alloc, or the address of a field of
// one) through every name it is given in this package.
//
// A call is followed into the callee when the callee is one function with a body: a function or
// a method called by name, a closure called where it is made, a method value. Any other call
// leaves the memory open.
func usesOfAddress(addr ssa.Value) cellUses {
	used := 0
	w := &addressWalk{
		seen:     map[ssa.Value]bool{addr: true},
		entered:  map[*ssa.Function][]*ssa.Call{},
		captured: map[*ssa.Function]bool{},
		reads:    map[*ssa.Function]bool{},
		returns:  map[*ssa.Function][]int{},
		kept:     map[*ssa.Alloc]bool{},
		holding:  map[*ssa.Alloc]bool{},
		used:     &used,
	}
	if alloc, ok := addr.(*ssa.Alloc); ok {
		w.holding[alloc] = true
	}
	w.readName(addr, addr.Referrers())
	w.u.entered = w.entered
	return w.u
}

type addressWalk struct {
	u    cellUses
	seen map[ssa.Value]bool
	// entered are the calls through which the address reached each function. A function that
	// returns the address returns it to the calls it was entered by, unless it has the address
	// some other way as well: as a free variable (captured), or by reading a pointer variable
	// that holds it (reads). Such a function can hand it to any call of it, and those are not
	// all read.
	entered  map[*ssa.Function][]*ssa.Call
	captured map[*ssa.Function]bool
	reads    map[*ssa.Function]bool
	returns  map[*ssa.Function][]int
	// kept are the pointer variables the address was found stored in, each read once. holding are
	// the variables whose uses are being read, here and in the walks that asked for this one: a
	// variable reached again while it is being read is a cycle, and the memory is open.
	kept    map[*ssa.Alloc]bool
	holding map[*ssa.Alloc]bool
	// used counts the names read, shared with the walks this one asks for (cellWalkBudget).
	used *int
}

// anotherName reads one more name of the same memory, once.
func (w *addressWalk) anotherName(v ssa.Value, refs *[]ssa.Instruction) {
	if w.seen[v] {
		return
	}
	if len(w.seen) >= cellViewLimit || !w.spend() {
		w.u.open, w.u.cut = true, true
		return
	}
	w.seen[v] = true
	w.readName(v, refs)
}

// spend counts one more name read, or says that cellWalkBudget is reached.
func (w *addressWalk) spend() bool {
	if *w.used >= cellWalkBudget {
		return false
	}
	*w.used++
	return true
}

// handsBack says that fn was taken to return the address only to the calls it was entered by
// (handedBack), which holds only while fn has the address no other way. Learning later that it
// has, by capturing it or by reading a pointer variable that holds it, gives the answer handedBack
// would have given had that been known first: the memory is open. Without this the answer
// depended on the order of the statements.
func (w *addressWalk) handsBack(fn *ssa.Function) bool {
	return len(w.returns[fn]) > 0
}

// readName reads the uses of one name of the memory.
func (w *addressWalk) readName(addr ssa.Value, refs *[]ssa.Instruction) {
	if refs == nil {
		w.u.open = true
		return
	}
	for _, ref := range *refs {
		switch r := ref.(type) {
		case *ssa.Store:
			if r.Addr == addr {
				w.u.stores = append(w.u.stores, r)
				continue
			}
			w.keptIn(r.Addr)
		case *ssa.UnOp:
			w.u.loads = append(w.u.loads, r)
		case *ssa.DebugRef, *ssa.BinOp:
			// A comparison of the address reads nothing through it.
		case *ssa.FieldAddr:
			w.u.fields = append(w.u.fields, r)
		case *ssa.IndexAddr:
			w.u.elems = append(w.u.elems, r)
		case *ssa.Slice:
			w.u.slices = append(w.u.slices, r)
		case *ssa.Phi:
			w.anotherName(r, r.Referrers())
		case *ssa.ChangeType:
			w.anotherName(r, r.Referrers())
		case *ssa.MakeClosure:
			fn, ok := r.Fn.(*ssa.Function)
			if !ok {
				w.u.open = true
				continue
			}
			for j, b := range r.Bindings {
				if b == addr && j < len(fn.FreeVars) {
					w.captured[fn] = true
					if w.handsBack(fn) {
						w.u.open = true
					}
					w.anotherName(fn.FreeVars[j], fn.FreeVars[j].Referrers())
				}
			}
		case ssa.CallInstruction:
			w.passedTo(addr, r)
		case *ssa.Return:
			w.handedBack(addr, r)
		default:
			w.u.open = true // converted, sent, put in an interface: something else may write it
		}
	}
}

// passedTo follows the address into the one function a call runs.
func (w *addressWalk) passedTo(addr ssa.Value, ins ssa.CallInstruction) {
	cc := ins.Common()
	var body *ssa.Function
	if !cc.IsInvoke() {
		body = canonicalBodyFn(cc.StaticCallee())
	}
	if body == nil || len(body.Blocks) == 0 {
		w.u.open = true // handed to something whose body is not in sight
		return
	}
	if !slices.Contains(cc.Args, addr) {
		w.u.open = true // used by the call in some other way than as an argument
		return
	}
	if call, ok := ins.(*ssa.Call); ok && !slices.Contains(w.entered[body], call) {
		w.entered[body] = append(w.entered[body], call)
		for _, idx := range w.returns[body] {
			w.resultOf(call, idx)
		}
	}
	for i, a := range cc.Args {
		if a != addr {
			continue
		}
		if i >= len(body.Params) {
			w.u.open = true
			continue
		}
		w.anotherName(body.Params[i], body.Params[i].Referrers())
	}
}

// handedBack takes an address a function returns back to the calls it was entered by. The function
// that made the memory, a closure that captures it and a function that reads it out of a pointer
// variable return it to callers that are not read.
func (w *addressWalk) handedBack(addr ssa.Value, ret *ssa.Return) {
	fn := canonicalBodyFn(ret.Parent())
	if fn == nil || w.captured[fn] || w.reads[fn] || len(w.entered[fn]) == 0 {
		w.u.open = true
		return
	}
	for idx, res := range ret.Results {
		if res != addr || slices.Contains(w.returns[fn], idx) {
			continue
		}
		w.returns[fn] = append(w.returns[fn], idx)
		for _, call := range w.entered[fn] {
			w.resultOf(call, idx)
		}
	}
}

// resultOf reads result idx of a call as one more name of the memory.
func (w *addressWalk) resultOf(call *ssa.Call, idx int) {
	if call.Call.Signature().Results().Len() == 1 {
		w.anotherName(call, call.Referrers())
		return
	}
	if call.Referrers() == nil {
		w.u.open = true
		return
	}
	for _, ref := range *call.Referrers() {
		if ext, ok := ref.(*ssa.Extract); ok && ext.Index == idx {
			w.anotherName(ext, ext.Referrers())
		}
	}
}

// keptIn reads an address stored in a pointer variable: each load of that variable is one more
// name of the memory, as long as nothing out of sight reads the variable. Stored anywhere else,
// the memory is open.
func (w *addressWalk) keptIn(holder ssa.Value) {
	var cell *ssa.Alloc
	switch h := holder.(type) {
	case *ssa.Alloc:
		cell = h
	case *ssa.FreeVar:
		cell = cellOfFreeVar(h)
	}
	if cell == nil {
		w.u.open = true
		return
	}
	if w.kept[cell] {
		return
	}
	w.kept[cell] = true
	if w.holding[cell] {
		w.u.open = true // a variable that is being read holds, through others, its own address
		return
	}
	if !w.spend() {
		w.u.open, w.u.cut = true, true
		return
	}
	hw := &addressWalk{
		seen:     map[ssa.Value]bool{cell: true},
		entered:  map[*ssa.Function][]*ssa.Call{},
		captured: map[*ssa.Function]bool{},
		reads:    map[*ssa.Function]bool{},
		returns:  map[*ssa.Function][]int{},
		kept:     map[*ssa.Alloc]bool{},
		holding:  w.holding,
		used:     w.used,
	}
	w.holding[cell] = true
	hw.readName(cell, cell.Referrers())
	delete(w.holding, cell)
	w.u.cut = w.u.cut || hw.u.cut
	if hw.u.open || len(hw.u.fields)+len(hw.u.elems)+len(hw.u.slices) > 0 {
		w.u.open = true // the variable is read by something that is not in sight
		return
	}
	for _, load := range hw.u.loads {
		fn := canonicalBodyFn(load.Parent())
		w.reads[fn] = true
		if w.handsBack(fn) {
			w.u.open = true
		}
	}
	for _, load := range hw.u.loads {
		w.anotherName(load, load.Referrers())
	}
}

// cellOfFreeVar is the local variable a closure's free variable stands for: what the closure, or
// the closure around it, was made with.
func cellOfFreeVar(fv *ssa.FreeVar) *ssa.Alloc {
	for {
		fn := fv.Parent()
		if fn == nil || fn.Parent() == nil {
			return nil
		}
		idx := slices.Index(fn.FreeVars, fv)
		var bound ssa.Value
		ssautil.ForEachInstr(fn.Parent(), func(ins ssa.Instruction) {
			if mc, ok := ins.(*ssa.MakeClosure); ok && mc.Fn == ssa.Value(fn) && idx >= 0 && idx < len(mc.Bindings) {
				bound = mc.Bindings[idx]
			}
		})
		switch b := bound.(type) {
		case *ssa.Alloc:
			return b
		case *ssa.FreeVar:
			fv = b
		default:
			return nil
		}
	}
}

// callTargets lists the functions v may be when it is called: v itself, and what reaches it
// through conversions, phi edges and the stores to a local cell, in this function and in the
// closures that capture the cell. rest is what it could not resolve to a function: a value of
// another kind on some path (a parameter, a field, a call's result), or the load of a cell that
// can be written by something other than the stores seen (usesOfCell: its address goes somewhere
// that is not read). The targets are all v may be when rest is empty. The stores to a cell are
// taken together, whatever their order, and they include the stores a closure that captures the
// cell makes and the stores a function makes that is passed its address. A cell that is called
// holds a function, so no address of a part of it is ever taken.
//
// What a caller takes from the list depends on what it asks. A fact that holds if any target does
// it (releases a lock, publishes, writes) can be taken from each target. A fact that must hold
// whichever target runs (a lock is held afterwards) needs every target to have it and rest to be
// empty. What the call hands over is handed to whatever is in rest as well. restCut says when
// that is not enough: a value in rest may then be a closure over anything in sight.
func callTargets(v ssa.Value) (targets []callTarget, rest []ssa.Value) {
	seen := map[ssa.Value]bool{}
	inRest := map[ssa.Value]bool{}
	unresolved := func(v ssa.Value) {
		if !inRest[v] {
			inRest[v] = true
			rest = append(rest, v)
		}
	}
	// entered is what the variables on the way to the value being walked say of the calls
	// their addresses went in by.
	var entered map[*ssa.Function][]*ssa.Call
	var walk func(v ssa.Value)
	walk = func(v ssa.Value) {
		if v == nil || seen[v] {
			return
		}
		seen[v] = true
		switch val := v.(type) {
		case *ssa.Function:
			targets = append(targets, callTarget{fn: val, entered: entered})
		case *ssa.MakeClosure:
			fn, ok := val.Fn.(*ssa.Function)
			if !ok {
				unresolved(v)
				return
			}
			targets = append(targets, callTarget{fn: fn, mc: val, entered: entered})
		case *ssa.ChangeType:
			walk(val.X)
		case *ssa.Phi:
			if len(val.Edges) == 0 {
				unresolved(v)
			}
			for _, edge := range val.Edges {
				walk(edge)
			}
		case *ssa.UnOp:
			alloc, ok := val.X.(*ssa.Alloc)
			if !ok || val.Op != token.MUL || alloc.Referrers() == nil {
				unresolved(v)
				return
			}
			uses := usesOfCell(alloc)
			if uses.open || len(uses.stores) == 0 {
				unresolved(v)
			}
			outer := entered
			if len(uses.entered) > 0 {
				entered = maps.Clone(uses.entered)
				for fn, calls := range outer {
					entered[fn] = append(slices.Clone(calls), entered[fn]...)
				}
			}
			for _, st := range uses.stores {
				walk(st.Val)
			}
			entered = outer
		default:
			unresolved(v)
		}
	}
	walk(v)
	return targets, rest
}

// restCut says whether a value callTargets could not resolve is the load of a local variable whose
// walk stopped before it read every name (cellUses.cut). What was stored there may then be any
// closure made in sight, over any value of the function, and not only something that runs on
// what the call hands it. A value of rest that is not such a load is taken, by every caller, to
// run only on what the call hands it; that is not always so (a closure stored through an address
// handed out, or through a load of a load), and those cases are tracked as open gaps.
func restCut(rest []ssa.Value) bool {
	for _, v := range rest {
		load, ok := v.(*ssa.UnOp)
		if !ok || load.Op != token.MUL {
			continue
		}
		if alloc, ok := load.X.(*ssa.Alloc); ok && alloc.Referrers() != nil && usesOfCell(alloc).cut {
			return true
		}
	}
	return false
}

// closureCandidates lists every closure v may be: the closures among callTargets. It is for a
// caller that asks what any one of them may do; what else v may be is callTargets' second answer.
func closureCandidates(v ssa.Value) []*ssa.MakeClosure {
	var out []*ssa.MakeClosure
	targets, _ := callTargets(v)
	for _, t := range targets {
		if t.mc != nil {
			out = append(out, t.mc)
		}
	}
	return out
}

// closureRetains records what a closure's body retains of its captures (its summary's freeLeaks) as
// escapes at the closure's creation, unless every use of the closure is one whose call site already
// accounts for the body: a static call or defer of the closure itself (call applies freeLeaks there),
// or a transfer to another goroutine, where the closure owns its captures and may move them on. A
// closure passed to any other function may be called from there, through a function value whose
// summary cannot say what the closure keeps, so the retention is charged where the closure is made.
//
// A bound method value's body is the method: its receiver is retained if the method leaks it, and
// always for an interface method, whose implementation gosree cannot see.
func (g *graph) closureRetains(mc *ssa.MakeClosure) {
	if g.closureUsedOnlyAtCallSites(mc, mc) {
		return
	}
	fn, _ := mc.Fn.(*ssa.Function)
	leaks := func(j int) bool { return true }
	if fn != nil {
		if strings.HasPrefix(fn.Synthetic, "bound method wrapper") {
			if methodBehind(fn) != nil {
				leaks = g.summary(fn).freeLeaks
			}
		} else {
			s := g.summary(fn)
			leaks = s.freeLeaks
		}
	}
	if run := g.onlyRun(mc); run != nil {
		leaks = func(j int) bool { return run.keepsFree[j] }
	}
	for j, b := range mc.Bindings {
		if g.closureBindingSkipped(mc, j) {
			continue
		}
		if bn := g.val(b); bn != nil && leaks(j) {
			g.add(bn, ev(evEscape, mc, "captured by a closure that may retain or share it"))
		}
	}
}

// closureUsedOnlyAtCallSites reports whether every use of v (a closure, or a conversion of one) is a
// static call or defer of mc itself, a go statement, or an argument a spawner runs on another
// goroutine or an owned parameter takes. Conversions are followed to their uses however many there
// are (a conversion's result is a new value, so none comes round twice); past the fifth the answer
// used to be no, which charged a closure started with go as if it had been stored.
func (g *graph) closureUsedOnlyAtCallSites(mc *ssa.MakeClosure, v ssa.Value) bool {
	refs := v.Referrers()
	if refs == nil {
		return false
	}
	for _, r := range *refs {
		switch r := r.(type) {
		case *ssa.ChangeType:
			if !g.closureUsedOnlyAtCallSites(mc, r) {
				return false
			}
		case *ssa.MakeInterface:
			if !g.closureUsedOnlyAtCallSites(mc, r) {
				return false
			}
		case *ssa.Go:
			// The function a go statement starts, or an argument passed to it: a transfer either way.
		case *ssa.Return:
			// A returned closure reaches the caller through the result, which the summary links to
			// the captures; charging an escape as well would make every closure factory
			// (http.StripPrefix, sync.OnceFunc) leak its arguments and return a value that is not
			// fresh. What the body keeps when the caller later calls it through a function value is
			// not charged anywhere: the hole this function closes for arguments stays open for
			// results.
		case ssa.CallInstruction:
			cc := r.Common()
			if cc.Value == v && v == mc {
				continue
			}
			if rangeOverFuncClosure(cc) == mc && g.isSyncRangeOverFuncIter(r.Parent(), cc.Value) {
				continue
			}
			if sp, ok := g.st.spawnOf(g.fnAt(r), r); ok && sp.isCallbackValue(v) {
				continue
			}
			if !g.isIsoArg(r, cc, v) && !g.isSyncCallArg(r, cc, v) {
				return false
			}
		case *ssa.DebugRef:
		default:
			return false
		}
	}
	return true
}

// isSyncCallArg reports whether every argument position where v is passed to ins is a SyncCall
// parameter of the callee (static or all known dynamic targets).
func (g *graph) isSyncCallArg(ins ssa.Instruction, cc *ssa.CallCommon, v ssa.Value) bool {
	if cc.IsInvoke() || cc.Value == v {
		return false
	}
	if _, isSpawn := g.st.spawnOf(g.fnAt(ins), ins); isSpawn {
		return false
	}
	found := false
	for _, a := range cc.Args {
		if a == v {
			found = true
			break
		}
	}
	if !found {
		return false
	}
	if fn := cc.StaticCallee(); fn != nil {
		sum := g.st.summary(fn)
		for i, a := range cc.Args {
			if a == v && !sum.syncCalls(i) {
				return false
			}
		}
		return true
	}
	targets, all := g.st.calledFunctions(g.fnAt(ins), cc.Value)
	if !all || len(targets) == 0 {
		return false
	}
	for _, t := range targets {
		sum := g.st.summary(t.fn)
		for i, a := range cc.Args {
			if a == v && !sum.syncCalls(i) {
				return false
			}
		}
	}
	return true
}

func unwrapClosureArg(v ssa.Value) *ssa.MakeClosure {
	for {
		switch x := v.(type) {
		case *ssa.MakeClosure:
			return x
		case *ssa.ChangeType:
			v = x.X
		default:
			return nil
		}
	}
}

// applySyncClosure applies a closure's own freeLeaks, writesFree, readsFree, reflectsStructFree,
// releasesFree, releasesGlobal, and (for non-deferred calls) freePublish contracts at the
// synchronous call site ins where it is passed to a SyncCall parameter, instead of charging
// evEscape at MakeClosure or pessimistic dynamic-call writes.
func (g *graph) applySyncClosure(ins ssa.Instruction, mc *ssa.MakeClosure) {
	fn, _ := mc.Fn.(*ssa.Function)
	var sum *summary
	if fn != nil {
		if !strings.HasPrefix(fn.Synthetic, "bound method wrapper") || methodBehind(fn) != nil {
			sum = g.summary(fn)
		}
	}
	if sum == nil {
		sum = pessimistic
	}
	var publishes []pubArgSpec
	if fn != nil && g.st.contracts != nil {
		publishes = g.st.contracts.freePublish[canonicalBodyFn(fn)]
	}
	run := g.onlyRun(mc)
	_, deferred := ins.(*ssa.Defer)
	for j, b := range mc.Bindings {
		published := false
		for _, spec := range publishes {
			if spec.argIdx == j && !deferred {
				g.transferHeld(ins, b, spec.what, spec.freezesToImm)
				published = true
			}
		}
		if run.keeps(sum, j) && !published {
			e := ev(evEscape, ins, "captured by a closure that may retain or share it")
			if slices.ContainsFunc(publishes, func(s pubArgSpec) bool { return s.argIdx == j }) {
				e.byContract = g.publishedHeld(b)
			}
			g.add(g.val(b), e)
		}
		if sum.writesFree(j) {
			g.written(ins, b, "captured by a closure that may write it")
		}
		if sum.readsFree(j) {
			g.read(ins, b, "captured by a closure that may read it")
		}
		if sum.reflectsStructFree(j) {
			g.reflectStruct(ins, b, "captured by a closure that may reflect on it")
		}
		if sum.releasesFree(j) {
			g.released(ins, b, "captured by a closure that may unlock it")
		}
	}
	if sum.releasesGlobal {
		g.releasesGlobal = true
	}
}

// isIsoArg reports whether v is passed to a //gosree:iso parameter of the callee (static,
// interface invoke, or dynamic function variable), which owns it.
func (g *graph) isIsoArg(ins ssa.Instruction, cc *ssa.CallCommon, v ssa.Value) bool {
	if cc.IsInvoke() {
		if imf := g.st.interfaceMethodContract(cc.Value.Type(), cc.Method.Name()); imf != nil {
			for i, a := range cc.Args {
				if a == v && i < len(imf.Iso) && imf.Iso[i] {
					return true
				}
			}
		}
		targets, _, _, _ := g.st.interfaceCallTargets(g.fnAt(ins), cc)
		for _, mFn := range targets {
			sum := g.st.summary(mFn)
			for i, a := range cc.Args {
				if a == v && sum.isIso(i+1) {
					return true
				}
			}
		}
		return false
	}
	fn := cc.StaticCallee()
	if fn == nil {
		if targets, all := g.st.calledFunctions(g.fnAt(ins), cc.Value); all {
			for _, t := range targets {
				sum := g.st.summary(t.fn)
				for i, a := range cc.Args {
					if a == v && sum.isIso(i) {
						return true
					}
				}
			}
			return false
		}
		if gf, _ := g.st.globalFuncFact(cc.Value); gf != nil {
			for i, a := range cc.Args {
				if a == v && i < len(gf.Summary.Iso) && gf.Summary.Iso[i] {
					return true
				}
			}
		}
		return false
	}
	sum := g.st.summary(fn)
	for i, a := range cc.Args {
		if a == v && sum.isIso(i) {
			return true
		}
	}
	return false
}

func (g *graph) goStmt(ins *ssa.Go) {
	cc := ins.Common()
	switch v := cc.Value.(type) {
	case *ssa.Function, *ssa.Builtin:
	case *ssa.MakeClosure:
		g.transferWithOp(ins, v, token.NoPos, -1, "captured by a goroutine")
	default:
		// One closure stands for all the value may be: a phi or a cell joins what it may hold
		// into one class, and the transfer is of the class (TestGoOfVariableThatMayBeTwoClosures).
		if cands := closureCandidates(v); len(cands) > 0 {
			g.transferWithOp(ins, cands[0], token.NoPos, -1, "captured by a goroutine")
		} else {
			what := "started as a goroutine"
			if cc.IsInvoke() {
				what = "receiver of a method started as a goroutine"
			}
			g.transferWithOp(ins, v, token.NoPos, -1, what)
		}
	}
	for i, a := range cc.Args {
		g.transferWithOp(ins, a, token.NoPos, i, "passed to a goroutine")
		g.written(ins, a, "passed to a goroutine, which may write it")
	}
	g.writtenCaptures(ins, cc.Value, "captured by a goroutine, which may write it")
}

// transferByHelper is transferWithOp for what a function of the program starts or gives to a goroutine.
func (g *graph) transferByHelper(ins ssa.Instruction, v ssa.Value, index int, what string) {
	before := len(g.transfers)
	g.transferWithOp(ins, v, token.NoPos, index, what)
	for i := before; i < len(g.transfers); i++ {
		g.transfers[i].byHelper = true
	}
}

type callArgEffect struct {
	published      bool
	rc             resolvedCallContract
	pubEscapeMsg   string
	summaryKind    transferKind
	summaryName    string
	summarySlot    int
	leaks          bool
	escapeMsg      string
	handedOnFn     *ssa.Function
	leaksExtra     bool
	checkForwarded bool
	forwardMsg     string
}

func (g *graph) emitTransferEffect(ins ssa.Instruction, argIdx int, a ssa.Value, kind transferKind, slot int, targetName string, viaHelper string) {
	switch kind {
	case transferIso:
		what := fmt.Sprintf("passed to owned parameter %d of %s", slot, targetName)
		if viaHelper != "" {
			what += " via " + viaHelper
		}
		g.transferWithOp(ins, a, token.NoPos, argIdx, what)
		g.writtenCaptures(ins, a, "captured by a closure passed to "+targetName+", which may write it")
	case transferSpawn:
		var what string
		if _, closure := a.(*ssa.MakeClosure); closure {
			what = "captured by a goroutine started by " + targetName
		} else if _, isSig := a.Type().Underlying().(*types.Signature); isSig {
			what = "started on a goroutine by " + targetName
		} else {
			what = "transferred to a goroutine by " + targetName
		}
		if viaHelper != "" {
			what += " via " + viaHelper
		}
		g.transferByHelper(ins, a, argIdx, what)
		g.writtenCaptures(ins, a, "captured by a callback started by "+targetName+", which may write it")
	case transferMove:
		what := "passed to " + targetName + ", which passes it to a goroutine"
		if viaHelper != "" {
			what += " via " + viaHelper
		}
		g.transferByHelper(ins, a, argIdx, what)
		g.writtenCaptures(ins, a, "captured by a closure passed to "+targetName+", which may write it")
	}
}

// applyCallEffects applies unified publish, forwarded transfer, summary transfer, and escape
// effects for one call argument across direct, generic, interface, dynamic, and GlobalFact calls.
func (g *graph) applyCallEffects(ins ssa.Instruction, cc *ssa.CallCommon, argIdx int, a ssa.Value, an *node, viaHelper string, eff callArgEffect) {
	if eff.published {
		if eff.rc.alsoEscapes(argIdx) {
			g.add(an, ev(evEscape, ins, eff.pubEscapeMsg))
		}
		return
	}
	if tr, ok := eff.rc.transferArg(argIdx); ok && tr.kind.emitsTransfer() {
		g.emitTransferEffect(ins, argIdx, a, tr.kind, tr.slot, tr.targetName, viaHelper)
		return
	}
	if eff.checkForwarded {
		// A forward: the called value and the argument are both parameters of this function, and the
		// index holds the rule for it. What the call does with the argument is decided at each call
		// of this function, by that rule, and not here: a helper that hands its parameter to
		// whatever it is given does not itself move or keep it. An interface method is not asked
		// this: what the interface promises about it holds in the helper too.
		if e := g.forwardedEscape(ins, cc, argIdx, a, eff.forwardMsg); e.byContract != 0 {
			g.add(an, e)
			return
		}
	}
	if eff.summaryKind.emitsTransfer() {
		g.emitTransferEffect(ins, argIdx, a, eff.summaryKind, eff.summarySlot, eff.summaryName, "")
		return
	}
	if eff.leaks {
		if eff.handedOnFn != nil {
			e := ev(evEscape, ins, eff.escapeMsg)
			if !eff.leaksExtra {
				e.byContract = g.handedOn(cc, eff.handedOnFn, argIdx, a)
			}
			g.add(an, e)
		} else {
			g.add(an, g.forwardedEscape(ins, cc, argIdx, a, eff.escapeMsg))
		}
	}
}

func (g *graph) applyCallContract(ins ssa.Instruction, cc *ssa.CallCommon) (map[int]bool, resolvedCallContract, bool) {
	rc, ok, cut := g.st.resolveCallContractCut(g.fnAt(ins), cc)
	if cut && g.couldPublish(cc, rc) {
		g.cutCalls = append(g.cutCalls, ins)
	}
	if !ok {
		return nil, resolvedCallContract{}, false
	}
	var published map[int]bool
	if len(rc.publishArgs) > 0 {
		published = make(map[int]bool, len(rc.publishArgs))
		for _, spec := range rc.publishArgs {
			idx := spec.argIdx
			if idx < 0 || idx >= len(cc.Args) || spec.delegatedToCallers {
				continue
			}
			published[idx] = true
			payload := unwrapPublishedArg(cc.Args[idx])
			if payload == nil {
				continue
			}
			if _, isConst := payload.(*ssa.Const); isConst || g.st.cls.Shareable(payload.Type()) {
				continue
			}
			g.transferPublish(ins, payload, idx, spec.what, spec.freezesToImm)
			if g.st.keptInContext(g.fnAt(ins), ins) {
				g.transfers[len(g.transfers)-1].kept = true
				if g.keptAt == nil {
					g.keptAt = map[ssa.Instruction]bool{}
				}
				g.keptAt[ins] = true
			}
			g.writtenCaptures(ins, payload, "captured by a closure "+spec.what+", which may write it")
		}
	}
	return published, rc, true
}

// couldPublish reports whether cc passes an argument that a callee could publish and that rc, the
// contract of the callees found, does not already publish: a value that is not a constant and not
// of a type that is safe to share. A call of an interface method can publish only if a method that
// could stand behind it does (capMethodFor).
func (g *graph) couldPublish(cc *ssa.CallCommon, rc resolvedCallContract) bool {
	if cc.IsInvoke() && !g.st.capMethodFor(cc.Value.Type(), cc.Method.Name()).publishes {
		return false
	}
	for i, a := range cc.Args {
		if slices.ContainsFunc(rc.publishArgs, func(s pubArgSpec) bool { return s.argIdx == i && !s.delegatedToCallers }) {
			continue
		}
		payload := unwrapPublishedArg(a)
		if payload == nil {
			continue
		}
		if _, isConst := payload.(*ssa.Const); isConst || g.st.cls.Shareable(payload.Type()) {
			continue
		}
		return true
	}
	return false
}

func (g *graph) call(ins ssa.Instruction, cc *ssa.CallCommon, result ssa.Value) {
	if g.strict {
		g.givenOut(ins, cc, result)
	}
	if cc.IsInvoke() {
		published, rc, hasContract := g.applyCallContract(ins, cc)
		promised := g.st.promisedAt(cc)
		targets, spHits, complete, cut := g.st.interfaceCallTargets(g.fnAt(ins), cc)
		if cut && g.st.interfaceMethodMayTransfer(cc.Value.Type(), cc.Method.Name()) && g.hasNonShareableArg(cc) && !slices.Contains(g.cutCalls, ins) {
			g.cutCalls = append(g.cutCalls, ins)
		}
		imf := g.st.interfaceMethodContract(cc.Value.Type(), cc.Method.Name())
		sums := make([]*summary, len(targets))
		for k, mFn := range targets {
			sums[k] = g.summary(mFn)
		}
		// Check spawners table hits on resolved concrete receivers (e.g. (*sync.WaitGroup).Go).
		spawned := map[int]spawnerHit{}
		for _, h := range spHits {
			idx := h.sp.CallbackArg - 1
			if idx >= 0 && idx < len(cc.Args) {
				if _, exists := spawned[idx]; !exists {
					spawned[idx] = h
				}
			}
		}
		desc := "passed to interface method " + cc.Method.Name() + " (dynamic dispatch may retain it)"
		wdesc := "passed to interface method " + cc.Method.Name() + ", which may write it"
		recvLeaks := promised.leaks(0) && (!complete || len(sums) == 0 || slices.ContainsFunc(sums, func(s *summary) bool { return s.leaks(0) }))
		recvWrites := !complete || len(sums) == 0 || slices.ContainsFunc(sums, func(s *summary) bool { return s.writes(0) })
		if recvLeaks {
			g.add(g.val(cc.Value), ev(evEscape, ins, desc))
		}
		if recvWrites {
			g.written(ins, cc.Value, wdesc)
		}
		g.read(ins, cc.Value, "passed to interface method "+cc.Method.Name()+", which may read it")
		if cc.Method.Name() == "Unlock" || cc.Method.Name() == "RUnlock" {
			g.released(ins, cc.Value, "unlocked via interface method "+cc.Method.Name())
		}
		for i, a := range cc.Args {
			if h, isSp := spawned[i]; isSp {
				sp := h.sp
				sp.CallbackArg = i
				site := spawnSite{ins: ins, fn: a, rawFn: a, arg: i, via: h.name, Spec: sp}
				g.transfer(ins, a, site.what(a))
				g.writtenCaptures(ins, a, "captured by a callback started by "+h.name+", which may write it")
				continue
			}
			var sumKind transferKind
			var sumName string
			if imf != nil {
				if i < len(imf.Iso) && imf.Iso[i] {
					sumKind = transferIso
					sumName = cc.Method.Name()
				} else if i < len(imf.Spawns) && imf.Spawns[i] {
					sumKind = transferSpawn
					sumName = cc.Method.Name()
				}
			}
			for k, s := range sums {
				tk := s.transferKind(i + 1)
				if tk == transferMove && isStdlibFunc(targets[k]) {
					tk = transferCrosses
				}
				if transferRank(tk) > transferRank(sumKind) {
					sumKind = tk
					sumName = calleeName(targets[k])
				}
			}
			argLeaks := promised.leaks(i+1) && (!complete || len(sums) == 0 || slices.ContainsFunc(sums, func(s *summary) bool { return s.leaks(i + 1) }))
			if an := g.val(a); an != nil {
				g.applyCallEffects(ins, cc, i, a, an, cc.Method.Name(), callArgEffect{
					published:    published[i],
					rc:           rc,
					pubEscapeMsg: desc,
					summaryKind:  sumKind,
					summaryName:  sumName,
					summarySlot:  i,
					leaks:        argLeaks,
					escapeMsg:    desc,
				})
			}
			argWrites := !complete || len(sums) == 0 || slices.ContainsFunc(sums, func(s *summary) bool { return s.writes(i + 1) })
			if argWrites && (!hasContract || !rc.suppressWrite) {
				g.written(ins, a, wdesc)
			}
			g.read(ins, a, "passed to interface method "+cc.Method.Name()+", which may read it")
		}
		wantsResult := result != nil && (!hasContract || !rc.freshResult)
		inLiteral := g.inlineCallee[ins.Parent()] != nil
		if !g.strict && complete {
			for k, s := range sums {
				sums[k] = g.st.withoutCopies(targets[k], s)
			}
		}
		if !g.strict && !(inLiteral && complete) {
			// What the methods join is left out: sb would count as p after io.Writer(&sb).Write(p), which copies p.
			// In a literal that is called in place it is not, or what the literal does would go unseen.
			if complete {
				for _, s := range sums {
					g.leaveOut(append([]ssa.Value{cc.Value}, cc.Args...), cc.Signature().Results().Len(), s, result)
				}
			}
			if wantsResult {
				g.add(g.val(result), ev(evForeign, ins, "result of interface method "+cc.Method.Name()))
			}
			return
		}
		indirect := g.st.ifaceCallCache[cc].indirect
		for k, s := range sums {
			if !g.strict {
				s = g.withoutNil(ins, cc.Args, s)
			}
			g.linkInvoke(ins, cc, s, indirect[targets[k]], result, desc, func(pos int) bool {
				if pos == 0 || pos > len(cc.Args) {
					return pos == 0 && !promised.leaks(0)
				}
				_, isSpawned := spawned[pos-1]
				return isSpawned || !promised.leaks(pos) || published[pos-1] && !rc.alsoEscapes(pos-1)
			})
		}
		if !wantsResult {
			return
		}
		// One that is memory of the arguments is theirs: the links above have joined them, unless there is a
		// promise. For what a function keeps of its arguments it does not matter where a new result comes from.
		known := complete && len(spHits) == 0 && len(indirect) == 0 && !slices.ContainsFunc(sums, func(s *summary) bool { return s.pessimistic })
		for i := range len(cc.Args) + 1 {
			known = known && promised.leaks(i)
		}
		foreign := func(v ssa.Value, k int) {
			if !known || slices.ContainsFunc(sums, func(s *summary) bool { return !s.isFreshResult(k) }) {
				g.add(g.val(v), ev(evForeign, ins, "result of interface method "+cc.Method.Name()))
			}
		}
		if n := cc.Signature().Results().Len(); n > 1 {
			for k := range n {
				if x := extractOfResult(result, k); x != nil && !g.st.cls.Shareable(x.Type()) {
					foreign(x, k)
				}
			}
		} else {
			foreign(result, 0)
		}
		return
	}
	if b, ok := cc.Value.(*ssa.Builtin); ok {
		g.builtin(ins, b, cc.Args, result)
		return
	}
	// Lift verified-synchronous range-over-func handling before fn == nil so both static
	// iterators (e.g. seq) and verified dynamic iterators (e.g. slices.Values) are virtually
	// inlined or summarized, while unverified/spawning/retaining iterators fail closed below.
	// A strict graph takes a static iterator as any other static callee (see onlyRuns), if that applies the
	// loop body: the iterator may call it in a way that is not SyncCall, as from a literal of its own.
	if mc := rangeOverFuncClosure(cc); mc != nil && (!g.strict || cc.StaticCallee() == nil || !g.st.summary(cc.StaticCallee()).syncCalls(0)) && g.isSyncRangeOverFuncIter(ins.Parent(), cc.Value) {
		g.iteratorRuns(ins, cc)
		if callIns, ok := ins.(*ssa.Call); ok && g.tryInlineClosure(callIns, cc, result, mc, true) {
			return
		}
		g.recordSkipped(mc)
		if g.strict {
			targets, _ := g.st.calledFunctions(g.fnAt(ins), cc.Value)
			for _, t := range targets {
				if g.summary(t.fn).leaks(0) {
					g.add(g.val(mc), ev(evEscape, ins, "what the loop body gives to an iterator may be retained or shared"))
				}
			}
		}
		yieldSum := g.summary(mc.Fn.(*ssa.Function))
		run := g.onlyRun(mc)
		_, deferred := ins.(*ssa.Defer)
		for j, b := range mc.Bindings {
			transferred := false
			if !deferred && !g.strict && yieldSum.transfersFree(j) {
				g.transferHeld(ins, b, "transferred by a range-over-func loop body", false)
				transferred = true
			}
			if run.keeps(yieldSum, j) && !transferred {
				g.add(g.val(b), ev(evEscape, ins, "captured by a range-over-func loop body that may retain or share it"))
			}
			if yieldSum.writesFree(j) {
				g.written(ins, b, "captured by a range-over-func loop body that may write it")
			}
			if yieldSum.readsFree(j) {
				g.read(ins, b, "captured by a range-over-func loop body that may read it")
			}
			if yieldSum.reflectsStructFree(j) {
				g.reflectStruct(ins, b, "captured by a range-over-func loop body that may reflect on it")
			}
			if yieldSum.releasesFree(j) {
				g.released(ins, b, "captured by a range-over-func loop body that may unlock it")
			}
		}
		if yieldSum.releasesGlobal {
			g.releasesGlobal = true
		}
		return
	}
	if callIns, ok := ins.(*ssa.Call); ok {
		if mc, ok := cc.Value.(*ssa.MakeClosure); ok {
			if g.tryInlineClosure(callIns, cc, result, mc, false) {
				return
			}
			g.recordSkipped(mc)
		}
	}
	fn := cc.StaticCallee()
	if fn == nil {
		published, rc, hasContract := g.applyCallContract(ins, cc)
		if targets, all := g.st.calledFunctions(g.fnAt(ins), cc.Value); all {
			g.callOfKnown(ins, cc, result, targets, published, rc, hasContract)
			return
		}
		if gf, gv := g.st.globalFuncFact(cc.Value); gf != nil {
			g.callOfGlobalFact(ins, cc, result, gv, gf, published, rc, hasContract)
			return
		}
		for i, a := range cc.Args {
			tr, transferred := rc.transferArg(i)
			switch {
			case !published[i] && transferred:
				g.emitTransferEffect(ins, i, a, tr.kind, tr.slot, tr.targetName, "")
			case !published[i]:
				g.add(g.val(a), g.forwardedEscape(ins, cc, i, a, "passed to a dynamic function call"))
			case rc.alsoEscapes(i):
				// Published, and a callee does something else with it as well.
				g.add(g.val(a), ev(evEscape, ins, "passed to a dynamic function call"))
			}
			if !hasContract || !rc.suppressWrite {
				g.written(ins, a, "passed to a dynamic function call, which may write it")
			}
			g.read(ins, a, "passed to a dynamic function call, which may read it")
		}
		g.written(ins, cc.Value, "called dynamically; its captures may be written")
		if result != nil && (!hasContract || !rc.freshResult) {
			g.add(g.val(result), ev(evForeign, ins, "result of a dynamic function call"))
		}
		return
	}
	if isCapMove(fn) && len(cc.Args) > 0 {
		g.transferWithOp(ins, cc.Args[0], token.NoPos, 0, "moved by cap.Move")
		if result != nil {
			g.val(result)
		}
		return
	}
	if isCapBorrowHelper(fn) && len(cc.Args) > 0 {
		if result != nil {
			g.join(result, cc.Args[0])
		}
		return
	}
	// A callback (and any payload arguments) the callee runs on another goroutine moves there, like
	// a go statement's function and arguments. Those arguments are transfers and not also escapes
	// into the callee.
	var skipSpawned func(int) bool
	if sp, ok := spawnOf(ins); ok && sp.via != "" {
		skipSpawned = sp.isSpawnedArg
		g.transferWithOp(ins, sp.fn, token.NoPos, sp.arg, sp.what(sp.fn))
		g.writtenCaptures(ins, sp.fn, "captured by a callback started by "+sp.via+", which may write it")
		for i, a := range sp.args {
			g.transferWithOp(ins, a, token.NoPos, sp.argIndices[i], sp.whatArg())
			g.written(ins, a, "passed to a goroutine started by "+sp.via+", which may write it")
		}
	} else if callIns, ok := ins.(*ssa.Call); ok && isExecCmdStart(callIns) && len(cc.Args) > 0 {
		if in := lentStdin(callIns); in != nil {
			g.transfers = append(g.transfers, transfer{
				instr: ins, v: in.v, pos: ins.Pos(), index: -1, lent: in,
				what: "assigned to Stdin of os/exec.Cmd started by (*os/exec.Cmd).Start",
			})
		}
		if writers := execCmdStreams(cc.Args[0], "Stdout", "Stderr"); len(writers) > 0 {
			skipSpawned = func(idx int) bool { return idx == 0 }
			for _, w := range writers {
				g.transfer(ins, w.val, "assigned to "+w.field+" of os/exec.Cmd started by (*os/exec.Cmd).Start")
			}
		}
	}
	if k, recv := lockOp(cc); k == opUnlock {
		g.released(ins, recv, "unlocked here")
	}
	published, rc, hasContract := g.applyCallContract(ins, cc)
	sum := g.onlyRuns(cc, fn, g.summary(fn))
	name := calleeName(fn)
	note := sum.unavailable()
	if sum.releasesGlobal {
		g.releasesGlobal = true
	}
	g.link(cc, sum, result, skipSpawned, published, rc)
	g.linkLeftOut(ins, cc, sum, result, skipSpawned)
	var ranHere *literalEffect
	if mc, ok := cc.Value.(*ssa.MakeClosure); ok {
		ranHere = g.onlyRun(mc)
	}
	for i, a := range cc.Args {
		if (skipSpawned == nil || !skipSpawned(i)) && sum.releases(i) {
			g.released(ins, a, "passed to "+name+", which may unlock it")
		}
		an := g.val(a)
		if an == nil || (skipSpawned != nil && skipSpawned(i)) {
			continue
		}
		if g.st.summary(fn).syncCalls(i) { // as isSyncCallArg asks it; a strict summary may say less
			if mc := unwrapClosureArg(a); mc != nil {
				g.applySyncClosure(ins, mc)
				if g.strict && sum.leaks(i) {
					g.add(an, ev(evEscape, ins, "passed to "+name+", which may retain or share what it gets of it"))
				}
				continue
			}
		}
		sumKind := sum.transferKind(i)
		if sumKind == transferMove && (skipSpawned != nil || isStdlibFunc(fn) || (i == 0 && cc.Signature().Recv() != nil && sum.hasAnySpawn())) {
			sumKind = transferCrosses
		}
		leaks := sum.leaks(i)
		if ranHere != nil {
			leaks = ranHere.keepsParam[i]
		}
		g.applyCallEffects(ins, cc, i, a, an, name, callArgEffect{
			published:    published[i],
			rc:           rc,
			pubEscapeMsg: "passed to " + name + ", which publishes it and may also retain or share it" + note,
			summaryKind:  sumKind,
			summaryName:  name,
			summarySlot:  i,
			leaks:        leaks,
			escapeMsg:    "passed to " + name + ", which may retain or share it" + note,
			handedOnFn:   fn,
			leaksExtra:   sum.leaksBesidesContract(i),
		})
		if sum.writes(i) && (!hasContract || !rc.suppressWrite) {
			g.written(ins, a, "passed to "+name+", which may write it"+note)
		}
		if sum.reads(i) {
			g.read(ins, a, "passed to "+name+", which may read it"+note)
		}
		if sum.reflectsStruct(i) {
			g.reflectStruct(ins, a, "passed to "+name+", which may reflect on it")
		}
	}
	if mc, ok := cc.Value.(*ssa.MakeClosure); ok {
		g.calledCaptures(ins, mc, sum)
	}
	if result != nil {
		if cc.Signature().Results().Len() > 1 && result.Referrers() != nil {
			for _, r := range *result.Referrers() {
				if ext, ok := r.(*ssa.Extract); ok && ext.Tuple == result && !sum.isFreshResult(ext.Index) && !(ext.Index == 0 && hasContract && rc.freshResult) {
					g.add(g.val(ext), ev(evForeign, ins, "result of "+name+" (not known to return a fresh value)"+note))
				}
			}
		} else if !sum.fresh && (!hasContract || !rc.freshResult) {
			g.add(g.val(result), ev(evForeign, ins, "result of "+name+" (not known to return a fresh value)"+note))
		}
	}
}

// calledCaptures applies what closure mc, called at ins, does to what it captured. sum is the summary of its
// function. A method value captured its receiver.
func (g *graph) calledCaptures(ins ssa.Instruction, mc *ssa.MakeClosure, sum *summary) {
	// What the closure publishes of what it captured is published here, by this call, and the
	// publish stands for what the closure does with that variable (what else it does with
	// it is reported in the closure, where the publish is). A deferred closure runs when
	// the function returns, not here: it stays a closure that may keep its captures, and
	// what it publishes is still accounted to the parameter the variable holds.
	var publishes []pubArgSpec
	if g.st.contracts != nil {
		publishes = g.st.contracts.freePublish[canonicalBodyFn(mc.Fn.(*ssa.Function))]
	}
	run := g.onlyRun(mc)
	_, deferred := ins.(*ssa.Defer)
	// A literal past the bounds on inlining. One called in several places moves nothing here: it is checked by
	// itself, as one that does not own what it captured.
	_, called := ins.(*ssa.Call)
	once := called && g.soleCall(mc)
	for j, b := range mc.Bindings {
		published := false
		for _, spec := range publishes {
			if spec.argIdx == j && !deferred {
				g.transferHeld(ins, b, spec.what, spec.freezesToImm)
				published = true
			}
		}
		if !published && once && !g.strict && sum.transfersFree(j) {
			g.transferHeldFrom(ins, b, "transferred by a closure", false, mc)
			published = true
		}
		if run.keeps(sum, j) && !published {
			e := ev(evEscape, ins, "captured by a closure that may retain or share it")
			if slices.ContainsFunc(publishes, func(s pubArgSpec) bool { return s.argIdx == j }) {
				e.byContract = g.publishedHeld(b)
			}
			g.add(g.val(b), e)
		}
		if sum.writesFree(j) {
			g.written(ins, b, "captured by a closure that may write it")
		}
		if sum.readsFree(j) {
			g.read(ins, b, "captured by a closure that may read it")
		}
		if sum.reflectsStructFree(j) {
			g.reflectStruct(ins, b, "captured by a closure that may reflect on it")
		}
		if sum.releasesFree(j) {
			g.released(ins, b, "captured by a closure that may unlock it")
		}
	}
}

// calledFunc is one function a value that is called may be: a function, or a closure with the
// function it runs.
type calledFunc struct {
	fn *ssa.Function
	mc *ssa.MakeClosure
}

// calledFunctions returns the functions the value v, called in fn, may be, when the walk
// (trace.go) finds every one of them. all is false when v may also be something the walk did
// not reach (a parameter of a function whose callers are not all in sight, the result of a call
// with no body here, a walk cut at a limit) or something that is not a function.
//
// It is what makes a call through a value the call of its targets. What each target does with
// what it is handed is in its summary, as for a function called by name; a bound method's and a
// method expression's wrapper have a summary lined up with the call's arguments (wrapperSummary).
func (st *state) calledFunctions(fn *ssa.Function, v ssa.Value) (targets []calledFunc, all bool) {
	if st.contracts == nil {
		return nil, false
	}
	leaves, incomplete := st.ask().origins(fn, v)
	if incomplete || len(leaves) == 0 {
		return nil, false
	}
	for _, lf := range leaves {
		var t calledFunc
		switch x := lf.v.(type) {
		case *ssa.Function:
			t.fn = x
		case *ssa.MakeClosure:
			t.fn, _ = x.Fn.(*ssa.Function)
			t.mc = x
		}
		if t.fn == nil {
			return nil, false
		}
		if !slices.Contains(targets, t) {
			targets = append(targets, t)
		}
	}
	return targets, true
}

// callOfKnown is a call through a function value whose targets are all known (calledFunctions).
// An argument is what the targets make of it, taken together: owned or started on a goroutine
// by one of them, it is transferred; kept by one, it escapes; written by one, it is written;
// and the memory any of them joins is joined. That is what a call by name does with its one
// callee's summary. A call whose targets are not all known treats every argument as kept and
// written (call).
//
// What a target that is a closure does with what it captured is not this call's to say: the
// captures are values of the function that made the closure, which charges what the closure
// keeps where it is made (closureRetains). The called value is written only if a target writes
// something it captured.
func (g *graph) callOfKnown(ins ssa.Instruction, cc *ssa.CallCommon, result ssa.Value, targets []calledFunc, published map[int]bool, rc resolvedCallContract, hasContract bool) {
	sums := make([]*summary, len(targets))
	spawned := map[int]spawnerHit{}
	ran := g.ranBy(cc)
	for k, t := range targets {
		sums[k] = g.summary(t.fn)
		if ran != nil && !sums[k].pessimistic {
			// What the literal keeps of what it is given, givenOut has applied.
			c := *sums[k]
			c.leakParam = slices.Clone(ran[t.mc].keepsParam)
			sums[k] = &c
		}
		if sums[k].releasesGlobal {
			g.releasesGlobal = true
		}
		g.link(cc, sums[k], result, nil, published, rc)
		g.linkLeftOut(ins, cc, sums[k], result, nil)
		if obj, ok := t.fn.Object().(*types.Func); ok {
			if name, sp, ok := spawners.LookupFunc(obj); ok && sp.CallbackArg < len(cc.Args) {
				if _, exists := spawned[sp.CallbackArg]; !exists {
					spawned[sp.CallbackArg] = spawnerHit{sp: sp, name: name}
				}
			}
		}
	}
	// which names the first target that does something with an argument, for the report.
	which := func(does func(*summary) bool) (string, bool) {
		for k, s := range sums {
			if !does(s) {
				continue
			}
			fn := targets[k].fn
			if m := methodBehind(fn); m != nil {
				fn = m
			}
			name := calleeName(fn) + s.unavailable()
			if len(targets) > 1 {
				name += fmt.Sprintf(" (one of %d functions the value called here may be)", len(targets))
			}
			return name, true
		}
		return "", false
	}
	for i, a := range cc.Args {
		an := g.val(a)
		if an == nil {
			continue
		}
		if h, isSp := spawned[i]; isSp {
			site := spawnSite{ins: ins, fn: a, rawFn: a, arg: i, via: h.name, Spec: h.sp}
			g.transfer(ins, a, site.what(a))
			g.writtenCaptures(ins, a, "captured by a callback started by "+h.name+", which may write it")
			continue
		}
		if !slices.ContainsFunc(targets, func(t calledFunc) bool { return !g.st.summary(t.fn).syncCalls(i) }) { // as isSyncCallArg
			if mc := unwrapClosureArg(a); mc != nil {
				g.applySyncClosure(ins, mc)
				if g.strict && slices.ContainsFunc(sums, func(s *summary) bool { return s.leaks(i) }) {
					g.add(an, ev(evEscape, ins, "passed to a dynamic function call, which may retain or share what it gets of it"))
				}
				continue
			}
		}
		var sumKind transferKind
		var sumName string
		allStdlib := allTargetsStdlib(targets)
		for k, s := range sums {
			tk := s.transferKind(i)
			if tk == transferMove && (allStdlib || (i == 0 && cc.Signature().Recv() != nil && s.hasAnySpawn())) {
				tk = transferCrosses
			}
			if transferRank(tk) > transferRank(sumKind) {
				sumKind = tk
				sumName = calleeName(targets[k].fn)
				if len(targets) > 1 {
					sumName += fmt.Sprintf(" (one of %d functions the value called here may be)", len(targets))
				}
			}
		}
		leakName, leaks := which(func(s *summary) bool { return s.leaks(i) })
		g.applyCallEffects(ins, cc, i, a, an, "", callArgEffect{
			published:      published[i],
			rc:             rc,
			pubEscapeMsg:   "passed to a dynamic function call",
			summaryKind:    sumKind,
			summaryName:    sumName,
			summarySlot:    i,
			leaks:          leaks,
			escapeMsg:      "passed to " + leakName + ", which may retain or share it",
			checkForwarded: true,
			forwardMsg:     "passed to a dynamic function call",
		})
		if name, ok := which(func(s *summary) bool { return s.writes(i) }); ok && (!hasContract || !rc.suppressWrite) {
			g.written(ins, a, "passed to "+name+", which may write it")
		}
		if name, ok := which(func(s *summary) bool { return s.reads(i) }); ok {
			g.read(ins, a, "passed to "+name+", which may read it")
		}
		if name, ok := which(func(s *summary) bool { return s.reflectsStruct(i) }); ok {
			g.reflectStruct(ins, a, "passed to "+name+", which may reflect on it")
		}
		if name, ok := which(func(s *summary) bool { return s.releases(i) }); ok {
			g.released(ins, a, "passed to "+name+", which may unlock it")
		}
	}
	_, deferred := ins.(*ssa.Defer)
	wroteCapture := false
	for k, t := range targets {
		if t.mc == nil {
			continue
		}
		for j, b := range t.mc.Bindings {
			if sums[k].writesFree(j) {
				wroteCapture = true
			}
			if !deferred && !g.strict && sums[k].transfersFree(j) && (t.mc.Parent() == g.fn || g.inlineCallee[t.mc.Parent()] != nil) {
				g.transferHeldFrom(ins, b, "transferred by a closure", false, t.mc)
			}
		}
	}
	if wroteCapture {
		g.written(ins, cc.Value, "called dynamically; its captures may be written")
	}
	// The result is fresh when every target's is: a fresh allocation, or memory of the arguments
	// it is linked to, which the links above have joined to it.
	if result == nil {
		return
	}
	fresh := func(k int) bool {
		return !slices.ContainsFunc(sums, func(s *summary) bool { return !s.isFreshResult(k) })
	}
	if cc.Signature().Results().Len() > 1 && result.Referrers() != nil {
		for _, r := range *result.Referrers() {
			if ext, ok := r.(*ssa.Extract); ok && ext.Tuple == result && !fresh(ext.Index) && !(ext.Index == 0 && hasContract && rc.freshResult) {
				g.add(g.val(ext), ev(evForeign, ins, "result of a dynamic function call"))
			}
		}
	} else if !fresh(0) && (!hasContract || !rc.freshResult) {
		g.add(g.val(result), ev(evForeign, ins, "result of a dynamic function call"))
	}
}

func (g *graph) recordMakeClosure(mc *ssa.MakeClosure) {
	c := g.val(mc)
	g.bindClosureCaptures(mc, c)
	g.closureRetains(mc)
}

// recordSkipped records mc if willInlineMakeClosure left it out and it is not inlined after all.
func (g *graph) recordSkipped(mc *ssa.MakeClosure) {
	if g.skippedMCs[mc] {
		delete(g.skippedMCs, mc)
		g.recordMakeClosure(mc)
	}
}

// iteratorRuns applies what the iterator of a range over a function, called at ins, does besides calling the
// loop body: to what it captured (its receiver, for t.each) and to the mutexes of package variables.
func (g *graph) iteratorRuns(ins ssa.Instruction, cc *ssa.CallCommon) {
	fn := cc.StaticCallee()
	if fn == nil {
		if targets, all := g.st.calledFunctions(g.fnAt(ins), cc.Value); all {
			for _, t := range targets {
				if g.summary(t.fn).releasesGlobal {
					g.releasesGlobal = true
				}
			}
		}
		g.written(ins, cc.Value, "called dynamically; its captures may be written")
		return
	}
	sum := g.summary(fn)
	if sum.releasesGlobal {
		g.releasesGlobal = true
	}
	if mc, ok := cc.Value.(*ssa.MakeClosure); ok {
		g.recordSkipped(mc)
		g.calledCaptures(ins, mc, sum)
		// A parameter that a literal captured is in a variable of its own, and a write of that is none of the parameter.
		for j, b := range mc.Bindings {
			if _, cell := b.(*ssa.Alloc); !cell {
				if _, cell = b.(*ssa.FreeVar); !cell {
					continue
				}
			}
			if j < len(sum.writeHeld) && sum.writeHeld[j] {
				g.add(g.valAt(b, 1), ev(evWrite, ins, "captured by a closure that may write it"))
			}
			if j < len(sum.readHeld) && sum.readHeld[j] {
				g.add(g.valAt(b, 1), ev(evRead, ins, "captured by a closure that may read it"))
			}
		}
	}
}

// usedOnStop reports whether the iterator of site may use v after the loop body has told it to stop: v is
// something it captured, or the iterator itself where what that captured is not made here. The body may have moved v
// before a break. (After a body that goes on, the next round uses v again.)
func (g *graph) usedOnStop(site *inlineSite, v ssa.Value) bool {
	if !site.isRange {
		return false
	}
	if site.onStop == nil {
		site.onStop = map[ssa.Value]bool{}
		cc := site.call.Common()
		if mc, ok := cc.Value.(*ssa.MakeClosure); ok {
			used, all := usesAfterStop(mc.Fn.(*ssa.Function))
			for j, b := range mc.Bindings {
				if all || used[j] {
					site.onStop[b] = true
				}
			}
		} else if targets, known := g.st.calledFunctions(g.fnAt(site.call), cc.Value); known {
			for _, t := range targets {
				if used, all := usesAfterStop(t.fn); len(t.fn.FreeVars) > 0 && (all || len(used) > 0) {
					site.onStop[cc.Value] = true
				}
			}
		}
	}
	return site.onStop[v]
}

// usesAfterStop returns the captured variables of iterator fn (0 is the receiver, for a method value) that it may
// use after a call of the loop body that returned false. all says that it may be any of them: something is called
// then, or what is used is not followed to one of them.
func usesAfterStop(fn *ssa.Function) (used map[int]bool, all bool) {
	var captured []ssa.Value
	for _, fv := range fn.FreeVars {
		captured = append(captured, fv)
	}
	if isBoundMethodWrapper(fn) {
		if fn = methodBehind(fn); fn == nil || len(fn.Params) < 2 {
			return nil, true
		}
		captured = []ssa.Value{fn.Params[0]}
	}
	if len(fn.Blocks) == 0 || len(fn.Params) == 0 {
		return nil, true
	}
	used = map[int]bool{}
	use := func(v ssa.Value) {
		for loaded := false; ; {
			if j := slices.Index(captured, v); j >= 0 {
				used[j] = true
				return
			}
			switch x := v.(type) {
			case *ssa.FieldAddr:
				v = x.X
			case *ssa.IndexAddr:
				v = x.X
			case *ssa.UnOp:
				v, loaded = x.X, true
			case *ssa.Global:
				return
			case *ssa.Alloc:
				if x.Heap || loaded {
					all = true
				}
				return
			default:
				all = true
				return
			}
		}
	}
	yield := ssa.Value(fn.Params[len(fn.Params)-1])
	seen := map[*ssa.BasicBlock]bool{}
	var walk func(b *ssa.BasicBlock, from int, stop ssa.Value)
	walk = func(b *ssa.BasicBlock, from int, stop ssa.Value) {
		for _, ins := range b.Instrs[from:] {
			switch ins := ins.(type) {
			case ssa.CallInstruction:
				if _, builtin := ins.Common().Value.(*ssa.Builtin); !builtin && ins.Common().Value != yield {
					all = true
				}
			case *ssa.RunDefers:
				all = true
			}
			for _, acc := range accessesOf(ins) {
				use(acc.addr)
			}
		}
		succs := b.Succs
		if iff, ok := lastInstr(b).(*ssa.If); ok && stop != nil {
			if cond, negated := unwrapBoolCond(iff.Cond); cond == stop {
				succs = succs[1:]
				if negated {
					succs = b.Succs[:1]
				}
			}
		}
		for _, succ := range succs {
			if !seen[succ] {
				seen[succ] = true
				walk(succ, 0, nil)
			}
		}
	}
	for _, ref := range *yield.Referrers() {
		switch ref := ref.(type) {
		case *ssa.DebugRef:
		case *ssa.Call:
			if ref.Call.Value != yield {
				return used, true // called by something else, which may use what it likes afterwards
			}
			walk(ref.Block(), slices.Index(ref.Block().Instrs, ssa.Instruction(ref))+1, ref)
		default:
			return used, true
		}
	}
	return used, all
}

// soleCall reports whether the one thing done with mc is to call it, in one place.
func (g *graph) soleCall(mc *ssa.MakeClosure) bool {
	calls := 0
	for _, r := range *mc.Referrers() {
		switch r := r.(type) {
		case *ssa.DebugRef:
		case *ssa.Call:
			if r.Call.Value != mc {
				return false
			}
			calls++
		default:
			return false
		}
	}
	return calls == 1
}

func (g *graph) willInlineMakeClosure(mc *ssa.MakeClosure) bool {
	if mc == nil {
		return false
	}
	refs := mc.Referrers()
	if refs == nil {
		return false
	}
	var call *ssa.Call
	for _, r := range *refs {
		if _, dbg := r.(*ssa.DebugRef); dbg {
			continue
		}
		c, ok := r.(*ssa.Call)
		if !ok || call != nil {
			return false
		}
		call = c
	}
	if call == nil {
		return false
	}
	cc := call.Common()
	if cc.IsInvoke() {
		return false
	}
	isRange := rangeOverFuncClosure(cc) == mc && g.isSyncRangeOverFuncIter(call.Parent(), cc.Value)
	if !isRange && cc.Value != mc {
		return false
	}
	if _, ok := g.canInlineClosure(call, mc, isRange); !ok {
		return false
	}
	if g.skippedMCs == nil {
		g.skippedMCs = map[*ssa.MakeClosure]bool{}
	}
	g.skippedMCs[mc] = true
	return true
}

func (g *graph) canInlineClosure(call *ssa.Call, mc *ssa.MakeClosure, isRange bool) (*ssa.Function, bool) {
	// A strict graph takes what a literal does from the literal's own graph (onlyRun).
	if call == nil || mc == nil || g.strict {
		return nil, false
	}
	callee, ok := mc.Fn.(*ssa.Function)
	if !ok || callee == nil || len(callee.Blocks) == 0 || callee.Parent() == nil {
		return nil, false
	}
	if isBoundMethodWrapper(callee) || isMethodThunk(callee) {
		return nil, false
	}
	if g.inlineDepth >= maxInlineDepth || g.inlineBlocks+len(callee.Blocks) > maxInlineBlocks {
		return nil, false
	}
	if g.inlineActive[callee] || g.inlineCallee[callee] != nil {
		return nil, false
	}
	refs := mc.Referrers()
	if refs == nil {
		return nil, false
	}
	seenCall := false
	for _, r := range *refs {
		if _, dbg := r.(*ssa.DebugRef); dbg {
			continue
		}
		if r != ssa.Instruction(call) {
			return nil, false
		}
		seenCall = true
	}
	if !seenCall {
		return nil, false
	}
	return callee, true
}

func (g *graph) tryInlineClosure(call *ssa.Call, cc *ssa.CallCommon, result ssa.Value, mc *ssa.MakeClosure, isRange bool) bool {
	callee, ok := g.canInlineClosure(call, mc, isRange)
	if !ok {
		return false
	}
	if g.inlineSites == nil {
		g.inlineSites = map[ssa.Instruction]*inlineSite{}
		g.inlineCallee = map[*ssa.Function]*inlineSite{}
		g.inlinedMCs = map[ssa.Instruction]bool{}
		g.inlinedBindings = map[*ssa.FreeVar]ssa.Value{}
		g.inlinedArgs = map[*ssa.Parameter]ssa.Value{}
		g.inlineActive = map[*ssa.Function]bool{}
	}
	site := &inlineSite{
		call:    call,
		mc:      mc,
		callee:  callee,
		isRange: isRange,
	}
	if isRange {
		site.jumpTargets = extractRangeFuncJumpTargets(g, call, mc, callee)
	}
	g.inlineSites[call] = site
	g.inlineCallee[callee] = site
	g.inlinedMCs[mc] = true
	g.inlinedFuncs = append(g.inlinedFuncs, callee)
	g.inlineBlocks += len(callee.Blocks)

	// Map each captured FreeVar directly to the enclosing function's binding node, bypassing
	// evForeign on captures while preserving any evForeign already on the parent's node.
	for j, fv := range callee.FreeVars {
		if j < len(mc.Bindings) {
			b := mc.Bindings[j]
			g.alias.Bind(fv, g.val(b))
			if g.final[b] {
				g.final[fv] = true
			}
			g.inlinedBindings[fv] = b
		}
	}
	if !isRange {
		for i, p := range callee.Params {
			if i < len(cc.Args) {
				g.alias.Bind(p, g.val(cc.Args[i]))
				g.inlinedArgs[p] = cc.Args[i]
			} else if n := g.val(p); n != nil && !g.st.isIsoParam(p) {
				n.Data = append(n.Data, event{kind: evForeign, pos: p.Pos(), desc: "parameter " + p.Name(), param: -1, free: -1})
			}
		}
	} else {
		// Yield parameters come from the iterator; they are foreign unless shareable.
		for _, p := range callee.Params {
			if n := g.val(p); n != nil {
				n.Data = append(n.Data, event{kind: evForeign, pos: p.Pos(), desc: "parameter " + p.Name(), param: -1, free: -1})
			}
		}
	}
	maps.Copy(g.final, finalCells(g.st, callee))
	for _, b := range callee.Blocks {
		for i, ins := range b.Instrs {
			g.idx[ins] = i
			if d, ok := ins.(*ssa.Defer); ok {
				g.defers = append(g.defers, d)
			}
		}
	}

	prevResult := g.inlineReturnResult
	prevIsRange := g.inlineIsRange
	g.inlineActive[callee] = true
	g.inlineDepth++
	g.inlineReturnResult = result
	g.inlineIsRange = isRange
	for _, b := range callee.Blocks {
		for _, ins := range b.Instrs {
			g.instr(ins)
		}
	}
	g.inlineReturnResult = prevResult
	g.inlineIsRange = prevIsRange
	g.inlineDepth--
	delete(g.inlineActive, callee)

	return true
}

// rangeFuncReturnExit extracts the yield return boolean and any jump-state constant written to
// jump$N (callee.FreeVars[0]) in a return block of a range-over-func yield closure.
func rangeFuncReturnExit(callee *ssa.Function, rb *ssa.BasicBlock) (retTrue bool, jumpCode int64, hasCode bool) {
	if rb == nil || len(rb.Instrs) == 0 {
		return false, 0, false
	}
	ret, ok := rb.Instrs[len(rb.Instrs)-1].(*ssa.Return)
	if !ok || len(ret.Results) == 0 {
		return false, 0, false
	}
	if c, ok := ret.Results[0].(*ssa.Const); ok && c.Value != nil && c.Value.Kind() == constant.Bool {
		retTrue = constant.BoolVal(c.Value)
	}
	if len(callee.FreeVars) == 0 || !strings.HasPrefix(callee.FreeVars[0].Name(), "jump$") {
		return retTrue, 0, false
	}
	jumpFV := callee.FreeVars[0]
	for i := len(rb.Instrs) - 2; i >= 0; i-- {
		st, ok := rb.Instrs[i].(*ssa.Store)
		if !ok || st.Addr != jumpFV {
			continue
		}
		if c, ok := st.Val.(*ssa.Const); ok && c.Value != nil && c.Value.Kind() == constant.Int {
			return retTrue, c.Int64(), true
		}
		break
	}
	return retTrue, 0, false
}

// extractRangeFuncJumpTargets symbolically evaluates the parent's rangefunc.resume.* dispatch
// chain after a range-over-func call to map each yield jump code (0, 1, 2, ...) to its exact
// parent continuation block (e.g. normal loop done, break, goto, or early return).
func extractRangeFuncJumpTargets(g *graph, call *ssa.Call, mc *ssa.MakeClosure, callee *ssa.Function) map[int64]*ssa.BasicBlock {
	if call == nil || call.Block() == nil || len(mc.Bindings) == 0 {
		return nil
	}
	jumpVar := mc.Bindings[0]
	ptr, ok := jumpVar.Type().Underlying().(*types.Pointer)
	if !ok || ptr.Elem().Underlying() != types.Typ[types.Int] {
		return nil
	}
	cb := call.Block()
	callIdx := g.idxOf(call)
	var jumpLoad ssa.Value
	for i := callIdx + 1; i < len(cb.Instrs); i++ {
		if u, ok := cb.Instrs[i].(*ssa.UnOp); ok && u.Op == token.MUL && u.X == jumpVar {
			jumpLoad = u
			break
		}
	}
	if jumpLoad == nil {
		return nil
	}
	codes := map[int64]bool{0: true}
	for _, b := range callee.Blocks {
		if _, k, has := rangeFuncReturnExit(callee, b); has {
			codes[k] = true
		}
	}
	targets := make(map[int64]*ssa.BasicBlock, len(codes))
	for k := range codes {
		cur := cb
		seen := map[*ssa.BasicBlock]bool{}
		var target *ssa.BasicBlock
		for cur != nil && !seen[cur] && len(cur.Instrs) > 0 {
			seen[cur] = true
			switch term := cur.Instrs[len(cur.Instrs)-1].(type) {
			case *ssa.If:
				bin, ok := term.Cond.(*ssa.BinOp)
				if !ok || (bin.Op != token.EQL && bin.Op != token.NEQ) {
					target = cur
					goto done
				}
				var c *ssa.Const
				if bin.X == jumpLoad {
					c, _ = bin.Y.(*ssa.Const)
				} else if bin.Y == jumpLoad {
					c, _ = bin.X.(*ssa.Const)
				}
				if c == nil || c.Value == nil || c.Value.Kind() != constant.Int {
					target = cur
					goto done
				}
				cv := c.Int64()
				cond := k == cv
				if bin.Op == token.NEQ {
					cond = !cond
				}
				if cond {
					if len(cur.Succs) < 1 {
						goto done
					}
					next := cur.Succs[0]
					if cv == k && bin.Op == token.EQL {
						target = next
						goto done
					}
					cur = next
				} else {
					if len(cur.Succs) < 2 {
						goto done
					}
					cur = cur.Succs[1]
				}
			case *ssa.Jump:
				if strings.HasPrefix(cur.Comment, "rangefunc.resume") && len(cur.Succs) == 1 {
					target = cur.Succs[0]
					goto done
				}
				target = cur
				goto done
			default:
				target = cur
				goto done
			}
		}
	done:
		if target != nil {
			targets[k] = target
		}
	}
	if len(targets) == 0 {
		return nil
	}
	return targets
}

func rangeOverFuncClosure(cc *ssa.CallCommon) *ssa.MakeClosure {
	if len(cc.Args) != 1 {
		return nil
	}
	mc, ok := cc.Args[0].(*ssa.MakeClosure)
	if !ok {
		return nil
	}
	yieldFn, ok := mc.Fn.(*ssa.Function)
	if !ok || yieldFn == nil || yieldFn.Signature == nil {
		return nil
	}
	if yieldFn.Signature.Results().Len() != 1 || yieldFn.Signature.Results().At(0).Type().Underlying() != types.Typ[types.Bool] {
		return nil
	}
	if yieldFn.Signature.Params().Len() > 2 {
		return nil
	}
	if strings.HasPrefix(yieldFn.Synthetic, "range-over-func") || strings.Contains(yieldFn.Name(), "$range") {
		return mc
	}
	if _, isRange := yieldFn.Syntax().(*ast.RangeStmt); isRange {
		return mc
	}
	return nil
}

// isSyncRangeOverFuncIter reports whether v is a range-over-func iterator verified to invoke its
// yield callback synchronously without retaining or spawning it: either every resolved target
// function/closure neither leaks nor spawns parameter 0, or v originates exclusively from verified
// non-leaking standard library iterator constructors (kinds.IsSyncIterator).
func (g *graph) isSyncRangeOverFuncIter(ownerFn *ssa.Function, v ssa.Value) bool {
	if ownerFn == nil {
		ownerFn = g.fn
	}
	for {
		fv, ok := v.(*ssa.FreeVar)
		if !ok {
			break
		}
		b, mapped := g.inlinedBindings[fv]
		if !mapped {
			break
		}
		v = b
		if p := fv.Parent(); p != nil && p.Parent() != nil {
			ownerFn = p.Parent()
		}
	}
	if fn, ok := v.(*ssa.Function); ok {
		s := g.st.summary(fn)
		return !s.leaks(0) && !s.spawns(0) && !s.isIso(0)
	}
	if targets, all := g.st.calledFunctions(ownerFn, v); all && len(targets) > 0 {
		for _, t := range targets {
			s := g.st.summary(t.fn)
			if s.leaks(0) || s.spawns(0) || s.isIso(0) {
				return false
			}
		}
		return true
	}
	return isStdlibSyncIter(v)
}

func isStdlibSyncIter(v ssa.Value) bool {
	seen := map[ssa.Value]bool{}
	found := false
	var walk func(ssa.Value) bool
	walk = func(v ssa.Value) bool {
		if v == nil {
			return false
		}
		if seen[v] {
			return true
		}
		seen[v] = true
		switch x := v.(type) {
		case *ssa.Call:
			cc := x.Common()
			if cc.IsInvoke() {
				return false
			}
			callee := cc.StaticCallee()
			if callee == nil {
				return false
			}
			if kinds.IsSyncIterator(canonicalCalleeFullName(callee)) {
				found = true
				return true
			}
			return false
		case *ssa.ChangeType:
			return walk(x.X)
		case *ssa.Phi:
			if len(x.Edges) == 0 {
				return false
			}
			for _, e := range x.Edges {
				if !walk(e) {
					return false
				}
			}
			return true
		case *ssa.UnOp:
			alloc, ok := x.X.(*ssa.Alloc)
			if !ok || x.Op != token.MUL || alloc.Referrers() == nil {
				return false
			}
			uses := usesOfCell(alloc)
			if uses.open || len(uses.stores) == 0 {
				return false
			}
			for _, st := range uses.stores {
				if !walk(st.Val) {
					return false
				}
			}
			return true
		default:
			return false
		}
	}
	return walk(v) && found
}

func canonicalCalleeFullName(fn *ssa.Function) string {
	if fn == nil {
		return ""
	}
	if o := fn.Origin(); o != nil {
		fn = o
	}
	obj, ok := fn.Object().(*types.Func)
	if !ok || obj == nil {
		return ""
	}
	return obj.Origin().FullName()
}

func extractOfResult(result ssa.Value, idx int) ssa.Value {
	if result == nil || result.Referrers() == nil {
		return nil
	}
	for _, r := range *result.Referrers() {
		if ext, ok := r.(*ssa.Extract); ok && ext.Tuple == result && ext.Index == idx {
			return ext
		}
	}
	return nil
}

// link joins the memory of the arguments and the result that the callee links (summary.links): the
// callee stored one into another, or returns memory of one. Each link joins the classes at the depths
// where the callee's own graph joined them. A callback the callee runs on another goroutine (argument
// skip) is a transfer, not memory joined to the others: a spawner that keeps its callback (a ServeMux
// storing a handler) owns that link.
func (g *graph) link(cc *ssa.CallCommon, sum *summary, result ssa.Value, skip func(int) bool, published map[int]bool, rc resolvedCallContract) {
	g.linkArgs(cc.Args, cc.Signature().Results().Len(), sum, result, func(pos int) bool {
		return skip != nil && skip(pos) || pos < len(cc.Args) && published[pos] && !rc.alsoEscapes(pos)
	})
}

// linkArgs does what link does for a callee given args, of which it returns result with the given number of
// results.
func (g *graph) linkArgs(args []ssa.Value, results int, sum *summary, result ssa.Value, skip func(int) bool) {
	at := func(pos, depth int) *node {
		var v ssa.Value
		switch {
		case skip(pos) || pos >= len(args)+results || pos < len(args) && sum.spawns(pos):
			return nil
		case pos < len(args):
			v = args[pos]
		case results > 1:
			v = extractOfResult(result, pos-len(args))
		default:
			v = result
		}
		if v == nil {
			return nil
		}
		return g.valAt(v, depth)
	}
	for _, l := range sum.links {
		a, b := at(l.A, l.DepthA), at(l.B, l.DepthB)
		if a != nil && b != nil {
			g.union(a, b)
		}
	}
}

// linkLeftOut deals with what a callee with summary sum joins by calls of interface methods (summary.leftOut). A
// literal that is called in place joins it. Elsewhere it stays left out, and is handed on to the callers.
func (g *graph) linkLeftOut(ins ssa.Instruction, cc *ssa.CallCommon, sum *summary, result ssa.Value, skip func(int) bool) {
	if g.strict || len(sum.leftOut) == 0 {
		return
	}
	only := &summary{links: sum.leftOut, transferParam: sum.transferParam}
	if g.inlineCallee[ins.Parent()] == nil {
		g.leaveOut(cc.Args, cc.Signature().Results().Len(), only, result)
		return
	}
	g.linkArgs(cc.Args, cc.Signature().Results().Len(), only, result, func(pos int) bool { return skip != nil && skip(pos) })
}

// leaveOut takes note of what a callee given args would join (linkArgs), without joining it.
func (g *graph) leaveOut(args []ssa.Value, results int, sum *summary, result ssa.Value) {
	at := func(pos, depth int) *node {
		var v ssa.Value
		switch {
		case pos < len(args):
			v = args[pos]
		case pos >= len(args)+results || result == nil:
		case results > 1:
			v = extractOfResult(result, pos-len(args))
		default:
			v = result
		}
		if v == nil {
			return nil
		}
		return g.valAt(v, depth)
	}
	for _, l := range sum.links {
		if a, b := at(l.A, l.DepthA), at(l.B, l.DepthB); a != nil && b != nil && l.A != l.B {
			g.leftOut = append(g.leftOut, [2]*node{a, b})
		}
	}
}

// leftOutLinks returns what was left out (leaveOut) as links of the parameters and results of g's function.
func (g *graph) leftOutLinks() []Link {
	if len(g.leftOut) == 0 {
		return nil
	}
	type place struct{ pos, depth int }
	places := map[*node][]place{}
	add := func(pos int, v ssa.Value) {
		for d, n := range g.pointsTo(g.val(v)) {
			places[n.Find()] = append(places[n.Find()], place{pos, d})
		}
	}
	for i, p := range g.fn.Params {
		if g.val(p) != nil {
			add(i, p)
		}
	}
	for _, b := range g.fn.Blocks {
		if ret, ok := lastInstr(b).(*ssa.Return); ok {
			for k, r := range ret.Results {
				if g.val(r) != nil {
					add(len(g.fn.Params)+k, r)
				}
			}
		}
	}
	var out []Link
	for _, pair := range g.leftOut {
		for _, a := range places[pair[0].Find()] {
			for _, b := range places[pair[1].Find()] {
				if a.pos != b.pos {
					out = append(out, newLink(a.pos, a.depth, b.pos, b.depth))
				}
			}
		}
	}
	return mergeLinks(nil, out)
}

// withoutCopies returns s, the summary of fn, with all that fn joins, also by calls of interface methods, but for
// arguments of which it only copies the elements.
func (st *state) withoutCopies(fn *ssa.Function, s *summary) *summary {
	if s.pessimistic || len(s.links)+len(s.leftOut) == 0 {
		return s
	}
	c := *s
	c.links = slices.DeleteFunc(mergeLinks(s.links, s.leftOut), func(l Link) bool {
		return l.A != l.B && (st.onlyCopies(fn, l.A) || st.onlyCopies(fn, l.B))
	})
	c.leftOut = nil
	return &c
}

// withoutNil returns sum, the summary of a method that ins calls with args, without the links to what the fields of a new
// struct lead to that has none set. A method that stores a copy of the struct (c := *j; s.m[j.ID] = &c) shares only that.
func (g *graph) withoutNil(ins ssa.Instruction, args []ssa.Value, sum *summary) *summary {
	empty := func(pos, depth int) bool {
		return depth > 0 && pos > 0 && pos <= len(args) && !sum.writes(pos) && g.st.fieldsAllNil(args[pos-1], ins)
	}
	c := *sum
	c.links = slices.DeleteFunc(slices.Clone(sum.links), func(l Link) bool { return empty(l.A, l.DepthA) || empty(l.B, l.DepthB) })
	return &c
}

// fieldsAllNil reports whether v is a new struct whose fields that can lead to memory are all left nil: nothing is stored
// in them, and v goes nowhere but to at, the call it is asked for, and to other goroutines.
func (st *state) fieldsAllNil(v ssa.Value, at ssa.Instruction) bool {
	a, ok := v.(*ssa.Alloc)
	if !ok || !isStructType(pointedTo(a.Type())) {
		return false
	}
	return !slices.ContainsFunc(*a.Referrers(), func(ref ssa.Instruction) bool {
		switch x := ref.(type) {
		case *ssa.DebugRef, *ssa.Send:
			return false
		case *ssa.FieldAddr:
			return slices.ContainsFunc(*x.Referrers(), func(ref ssa.Instruction) bool {
				switch u := ref.(type) {
				case *ssa.DebugRef, *ssa.UnOp:
					return false
				case *ssa.Store:
					return u.Addr != x || !st.cls.Shareable(u.Val.Type())
				}
				return true
			})
		}
		return ref != at
	})
}

// onlyCopies reports whether parameter i of fn is a slice whose elements lead to no memory, and fn does no more with
// it than to read and copy them, as (*strings.Builder).Write does. The graph takes the copy for the slice.
func (st *state) onlyCopies(fn *ssa.Function, i int) bool {
	fn = fillBody(fn)
	if len(fn.Blocks) == 0 { // and no Params
		strict, k := st.summary(fn).strict, i
		if fn.Signature.Recv() != nil {
			k--
		}
		return i < len(strict) && strict[i] == strictClean && k >= 0 && k < fn.Signature.Params().Len() &&
			st.plainSlice(fn.Signature.Params().At(k).Type())
	}
	if i >= len(fn.Params) || !st.plainSlice(fn.Params[i].Type()) {
		return false
	}
	p := fn.Params[i]
	if copies, ok := st.copies[p]; ok {
		return copies
	}
	if st.copies == nil {
		st.copies = map[*ssa.Parameter]bool{}
	}
	st.copies[p] = false              // for a function that calls itself
	var copied func(v ssa.Value) bool // v is the slice, or a part of it
	copied = func(v ssa.Value) bool {
		return !slices.ContainsFunc(*v.Referrers(), func(ref ssa.Instruction) bool {
			switch ref := ref.(type) {
			case *ssa.DebugRef, *ssa.IndexAddr, *ssa.BinOp:
				return false
			case *ssa.Slice:
				return !copied(ref)
			case *ssa.Convert:
				return false // to a string
			case *ssa.Call:
				k := slices.Index(ref.Call.Args, v)
				if b, ok := ref.Call.Value.(*ssa.Builtin); ok {
					return b.Name() == "append" && k == 0
				}
				callee := ref.Call.StaticCallee()
				return callee == nil || k < 0 || slices.Contains(ref.Call.Args[k+1:], v) || !st.onlyCopies(callee, k)
			}
			return true
		})
	}
	st.copies[p] = copied(p)
	return st.copies[p]
}

// plainSlice reports whether t is a slice whose elements lead to no memory.
func (st *state) plainSlice(t types.Type) bool {
	_, ok := t.Underlying().(*types.Slice)
	return ok && st.plainElems(t)
}

// linkInvoke is link for the interface call cc of method target with summary sum. The receiver is argument 0.
// For an indirect target the depth of the receiver is not known, so what is joined to it escapes.
func (g *graph) linkInvoke(ins ssa.Instruction, cc *ssa.CallCommon, sum *summary, indirect bool, result ssa.Value, desc string, skip func(int) bool) {
	args := append([]ssa.Value{cc.Value}, cc.Args...)
	if indirect {
		direct := *sum
		direct.links = nil
		for _, l := range sum.links {
			if l.A != 0 || l.B == 0 {
				direct.links = append(direct.links, l)
				continue
			}
			if skip(0) || skip(l.B) {
				continue
			}
			g.add(g.val(cc.Value), ev(evEscape, ins, desc))
			if l.B < len(args) {
				g.add(g.val(args[l.B]), ev(evEscape, ins, desc))
			}
		}
		sum = &direct
	}
	g.linkArgs(args, cc.Signature().Results().Len(), sum, result, skip)
}

// meetDepth returns how many pointers below a and below b their pointee chains first meet, if they
// do. Two classes whose regions hold each other's events always meet: one reaches the other's
// memory, or a container of it.
func (g *graph) meetDepth(a, b *node) (int, int, bool) {
	at := map[*node]int{}
	for i, c := range g.pointsTo(a) {
		at[c] = i
	}
	for j, c := range g.pointsTo(b) {
		if i, ok := at[c]; ok {
			return i, j, true
		}
	}
	return 0, 0, false
}

func (g *graph) builtin(ins ssa.Instruction, b *ssa.Builtin, args []ssa.Value, result ssa.Value) {
	switch b.Name() {
	case "append":
		if result == nil {
			return
		}
		if copiesInto(args[0], elemType(result.Type())) {
			// The result has a new array, and nothing in it leads back to what was copied. That is
			// read (accessesOf).
			if !hasNoCapacity(args[0]) {
				g.join(result, args[0])
			}
			return
		}
		if g.strict && copiesElems(g.st.cls, b, args) {
			args = args[:1]
		}
		for _, a := range args {
			g.join(result, a)
		}
	case "copy":
		// copy moves elements; it only creates aliasing when the elements themselves hold pointers.
		if len(args) == 2 && !g.st.cls.Shareable(elemType(args[0].Type())) {
			dn, sn := g.val(args[0]), g.val(args[1])
			if dn != nil && sn != nil {
				g.union(g.pointee(dn), g.pointee(sn))
			}
		}
	case "recover":
		if result != nil {
			g.add(g.val(result), ev(evForeign, ins, "recovered panic value"))
		}
	case "ssa:wrapnilchk":
		if result != nil && len(args) > 0 {
			g.join(result, args[0])
		}
	}
}

// copiesInto reports whether append clones into dst: a new slice, or one cut to no capacity, whose elements
// of type elem hold no pointers.
func copiesInto(dst ssa.Value, elem types.Type) bool {
	if !noPointers(elem) {
		return false
	}
	switch x := dst.(type) {
	case *ssa.Const, *ssa.MakeSlice:
		return true
	case *ssa.Slice:
		_, literal := x.X.(*ssa.Alloc)
		return literal || hasNoCapacity(x)
	}
	return false
}

// hasNoCapacity reports whether s is cut to no capacity, as in s[:0:0]: append never writes to its array.
func hasNoCapacity(s ssa.Value) bool {
	x, ok := s.(*ssa.Slice)
	if !ok {
		return false
	}
	c, ok := x.Max.(*ssa.Const)
	return ok && c.Int64() == 0
}

// noPointers reports whether a value of type t holds nothing that points elsewhere.
func noPointers(t types.Type) bool {
	switch u := t.Underlying().(type) {
	case *types.Basic:
		return u.Info()&(types.IsBoolean|types.IsNumeric) != 0
	case *types.Array:
		return noPointers(u.Elem())
	case *types.Struct:
		for f := range u.Fields() {
			if !noPointers(f.Type()) {
				return false
			}
		}
		return true
	}
	return false
}

func elemType(t types.Type) types.Type {
	switch u := t.Underlying().(type) {
	case *types.Slice:
		return u.Elem()
	case *types.Pointer:
		if a, ok := u.Elem().Underlying().(*types.Array); ok {
			return a.Elem()
		}
	case *types.Array:
		return u.Elem()
	}
	return t
}

func calleeName(fn *ssa.Function) string {
	if fn.Parent() != nil {
		return "a closure in " + fn.Parent().Name()
	}
	return fn.String()
}

// pointsTo returns n's class and every class reachable from it through pointees: the memory a value
// of n can reach, and so write. It is region without the containers: because Steensgaard unification
// joins a stored pointer with the cell it is stored into, region would count a struct or variadic
// slice holding a pointer to p as part of p, and writing that container is not writing p.
func (g *graph) pointsTo(n *node) []*node {
	return g.appendPointsTo(nil, n)
}

func (g *graph) appendPointsTo(dst []*node, n *node) []*node {
	start := len(dst)
	var seen map[*node]bool
	for c := n.Find(); c != nil; {
		if seen != nil {
			if seen[c] {
				break
			}
			seen[c] = true
		} else {
			dup := false
			for i := start; i < len(dst); i++ {
				if dst[i] == c {
					dup = true
					break
				}
			}
			if dup {
				break
			}
			if len(dst)-start >= 8 {
				seen = make(map[*node]bool, 16)
				for i := start; i < len(dst); i++ {
					seen[dst[i]] = true
				}
				seen[c] = true
			}
		}
		dst = append(dst, c)
		p := c.PointeeRoot()
		if p == nil {
			break
		}
		c = p
	}
	return dst
}

// region returns every class reachable from n through pointees, plus every class that can reach one
// of those (a container holding a pointer into the region).
func (g *graph) region(n *node) map[*node]bool {
	n = n.Find()
	if g.regions != nil {
		if cached, ok := g.regions[n]; ok {
			return cached
		}
	}
	g.buildRev()
	out := map[*node]bool{}
	stack := g.appendPointsTo(g.regStack[:0], n)
	for len(stack) > 0 {
		c := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if out[c] {
			continue
		}
		out[c] = true
		stack = append(stack, g.rev[c]...)
	}
	g.regStack = stack[:0]
	if g.regions != nil {
		g.regions[n] = out
	}
	return out
}

func (g *graph) buildRev() {
	if g.rev != nil {
		return
	}
	g.rev = map[*node][]*node{}
	seen := map[*node]bool{}
	for _, n := range g.alias.Nodes() {
		if n == nil {
			continue
		}
		// Walk the whole pointee chain: intermediate classes need not belong to any SSA value.
		for r := n.Find(); !seen[r]; {
			seen[r] = true
			p := r.PointeeRoot()
			if p == nil {
				break
			}
			g.rev[p] = append(g.rev[p], r)
			r = p
		}
	}
}

func ssaFuncObj(fn *ssa.Function) *types.Func {
	if fn == nil {
		return nil
	}
	if o := fn.Origin(); o != nil {
		fn = o
	}
	obj, _ := fn.Object().(*types.Func)
	return obj
}

func isCapMove(fn *ssa.Function) bool {
	return annot.IsCapMoveFunc(ssaFuncObj(fn))
}

func isCapBorrowHelper(fn *ssa.Function) bool {
	_, ok := annot.IsCapBorrowFunc(ssaFuncObj(fn))
	return ok
}

func capBorrowHelperKind(fn *ssa.Function) (annot.BorrowKind, bool) {
	return annot.IsCapBorrowFunc(ssaFuncObj(fn))
}

type spawnerHit struct {
	sp   spawners.Spec
	name string
}

type ifaceCallRes struct {
	targets  []*ssa.Function
	spHits   []spawnerHit
	complete bool
	cut      bool
	// indirect are the targets that may be handed something reached from the value in the interface, and not
	// that value: a method of an embedded field, or one of T for a *T.
	indirect map[*ssa.Function]bool
}

// interfaceCallTargets resolves concrete receiver methods for an interface invoke cc in fn using
// bounded receiver tracing (resolveInterfaceTypes). Results are memoized per CallCommon.
func (st *state) interfaceCallTargets(fn *ssa.Function, cc *ssa.CallCommon) (targets []*ssa.Function, spHits []spawnerHit, complete bool, cut bool) {
	if st == nil || st.contracts == nil || st.ssa == nil || st.ssa.Pkg == nil || st.ssa.Pkg.Prog == nil || !cc.IsInvoke() {
		return nil, nil, false, false
	}
	if st.ifaceCallCache != nil {
		if res, ok := st.ifaceCallCache[cc]; ok {
			return res.targets, res.spHits, res.complete, res.cut
		}
	}
	q := st.ask()
	concretes, incomplete := q.resolveInterfaceTypes(fn, cc.Value)
	cut = q.cut
	allFound := !incomplete && len(concretes) > 0
	indirect := map[*ssa.Function]bool{}
	for _, ct := range concretes {
		sel := st.ssa.Pkg.Prog.MethodSets.MethodSet(ct).Lookup(cc.Method.Pkg(), cc.Method.Name())
		if sel == nil {
			allFound = false
			continue
		}
		mObj, ok := sel.Obj().(*types.Func)
		if !ok {
			allFound = false
			continue
		}
		origObj := mObj.Origin()
		if name, sp, ok := spawners.LookupFunc(origObj); ok {
			if !slices.ContainsFunc(spHits, func(h spawnerHit) bool { return h.name == name }) {
				spHits = append(spHits, spawnerHit{sp: sp, name: name})
			}
		}
		if mFn := st.ssa.Pkg.Prog.FuncValue(origObj); mFn != nil {
			if !slices.Contains(targets, mFn) {
				targets = append(targets, mFn)
			}
			if recv := mObj.Signature().Recv(); recv == nil || len(sel.Index()) != 1 || isPointer(recv.Type()) != isPointer(ct) {
				indirect[mFn] = true
			}
		} else {
			allFound = false
		}
	}
	if st.ifaceCallCache == nil {
		st.ifaceCallCache = map[*ssa.CallCommon]ifaceCallRes{}
	}
	st.ifaceCallCache[cc] = ifaceCallRes{targets: targets, spHits: spHits, complete: allFound, cut: cut, indirect: indirect}
	return targets, spHits, allFound, cut
}

func isPointer(t types.Type) bool {
	_, ok := t.Underlying().(*types.Pointer)
	return ok
}

// checkInterfaceConformance checks that concrete types boxed into an interface from another package
// do not silently require //gosree:iso or //gosree:holds preconditions that the interface contract
// does not declare.
func (st *state) checkInterfaceConformance(fn *ssa.Function) {
	if st == nil || st.pass == nil || st.ssa == nil || st.ssa.Pkg == nil || st.ssa.Pkg.Prog == nil {
		return
	}
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		mi, ok := ins.(*ssa.MakeInterface)
		if !ok || mi.X == nil {
			return
		}
		named, ok := types.Unalias(mi.Type()).(*types.Named)
		if !ok || named.Obj() == nil || named.Obj().Pkg() == st.pass.Pkg {
			return
		}
		iface, ok := named.Underlying().(*types.Interface)
		if !ok || iface.NumMethods() == 0 {
			return
		}
		ct := mi.X.Type()
		mset := st.ssa.Pkg.Prog.MethodSets.MethodSet(ct)
		for i := range iface.NumMethods() {
			im := iface.Method(i)
			sel := mset.Lookup(im.Pkg(), im.Name())
			if sel == nil {
				continue
			}
			mObj, ok := sel.Obj().(*types.Func)
			if !ok {
				continue
			}
			mFn := st.ssa.Pkg.Prog.FuncValue(mObj.Origin())
			if mFn == nil {
				continue
			}
			imf := st.interfaceMethodContract(mi.Type(), im.Name())
			sum := st.summary(mFn)
			for p := 1; p < len(sum.transferParam); p++ {
				if sum.isIso(p) && (imf == nil || p-1 >= len(imf.Iso) || !imf.Iso[p-1]) {
					st.report(posOf(mi, mi), annot.CategoryMalformed, fmt.Sprintf(
						"concrete method %s has //gosree:iso parameter %d, which is not declared on interface %s.%s",
						calleeName(mFn), p-1, named.Obj().Name(), im.Name()))
				}
			}
			for _, mu := range st.holdsOf(mFn) {
				if imf == nil || !slices.Contains(imf.Holds, mu.Name()) {
					st.report(posOf(mi, mi), annot.CategoryMalformed, fmt.Sprintf(
						"concrete method %s requires //gosree:holds %s, which is not declared on interface %s.%s",
						calleeName(mFn), mu.Name(), named.Obj().Name(), im.Name()))
				}
			}
		}
	})
}

// interfaceContractFor returns the InterfaceFact for a named interface type, from local contracts
// or imported analysis facts.
func (st *state) interfaceContractFor(t types.Type) *InterfaceFact {
	if st == nil || t == nil {
		return nil
	}
	named, ok := types.Unalias(t).(*types.Named)
	if !ok {
		return nil
	}
	tn := named.Obj()
	if tn == nil {
		return nil
	}
	if st.ifaceContracts != nil {
		if f, ok := st.ifaceContracts[tn]; ok {
			return f
		}
	}
	if st.pass == nil || tn.Pkg() == st.pass.Pkg {
		if st.sumFor != nil && st.pass != nil && tn.Pkg() == st.pass.Pkg {
			if st.localIfaceReaders == nil {
				st.localIfaceReaders = map[*types.TypeName]map[*ssa.Function]bool{}
			}
			readers := st.localIfaceReaders[tn]
			if readers == nil {
				readers = map[*ssa.Function]bool{}
				st.localIfaceReaders[tn] = readers
			}
			readers[st.sumFor] = true
		}
		return nil
	}
	var f InterfaceFact
	if !st.pass.ImportObjectFact(tn, &f) {
		if st.ifaceContracts != nil {
			st.ifaceContracts[tn] = nil
		}
		return nil
	}
	if st.ifaceContracts == nil {
		st.ifaceContracts = map[*types.TypeName]*InterfaceFact{}
	}
	st.ifaceContracts[tn] = &f
	return &f
}

// interfaceMethodContract returns the contract for methodName on interface type recvType, if any.
func (st *state) interfaceMethodContract(recvType types.Type, methodName string) *InterfaceMethodFact {
	f := st.interfaceContractFor(recvType)
	if f == nil {
		return nil
	}
	for i := range f.Methods {
		if f.Methods[i].Name == methodName {
			return &f.Methods[i]
		}
	}
	return nil
}

// interfaceMethodMayTransfer reports whether calling methodName on recvType could transfer or spawn
// an argument (via an interface contract, a spawners table entry, or a local concrete method).
func (st *state) interfaceMethodMayTransfer(recvType types.Type, methodName string) bool {
	if imf := st.interfaceMethodContract(recvType, methodName); imf != nil {
		if slices.Contains(imf.Iso, true) || slices.Contains(imf.Spawns, true) {
			return true
		}
	}
	for _, e := range spawners.Entries() {
		if strings.HasSuffix(e.Name, "."+methodName) {
			return true
		}
	}
	if st.contracts != nil {
		var want *types.Signature
		if recvType != nil {
			if iface, ok := recvType.Underlying().(*types.Interface); ok {
				for i := range iface.NumMethods() {
					if im := iface.Method(i); im.Name() == methodName {
						want, _ = im.Type().(*types.Signature)
					}
				}
			}
		}
		for _, mFn := range st.contracts.methodsNamed[methodName] {
			if want != nil && !sameSignature(mFn.Signature, want, mFn.TypeParams().Len() > 0 || mFn.Signature.RecvTypeParams().Len() > 0) {
				continue
			}
			sum := st.summary(mFn)
			if sum.hasAnyTransfer() {
				return true
			}
		}
	}
	return false
}

func (g *graph) hasNonShareableArg(cc *ssa.CallCommon) bool {
	for _, a := range cc.Args {
		payload := unwrapPublishedArg(a)
		if payload == nil {
			continue
		}
		if _, isConst := payload.(*ssa.Const); isConst || g.st.cls.Shareable(payload.Type()) {
			continue
		}
		return true
	}
	return false
}

// globalFuncFact returns the imported GlobalFact for v when v is a load from an init-only
// package-level function variable that is neither written nor address-taken in this package.
func (st *state) globalFuncFact(v ssa.Value) (*GlobalFact, *ssa.Global) {
	if st == nil || st.pass == nil || v == nil {
		return nil, nil
	}
	u, ok := v.(*ssa.UnOp)
	if !ok || u.Op != token.MUL {
		return nil, nil
	}
	g, ok := u.X.(*ssa.Global)
	if !ok || g.Pkg == st.ssa.Pkg {
		return nil, nil
	}
	if st.contracts != nil && (st.contracts.globalAddrTaken[g] || len(st.contracts.globalStores[g]) > 0) {
		return nil, nil
	}
	obj, ok := g.Object().(*types.Var)
	if !ok || obj == nil {
		return nil, nil
	}
	if st.globalFacts != nil {
		if f, cached := st.globalFacts[obj]; cached {
			return f, g
		}
	}
	var f GlobalFact
	if !st.pass.ImportObjectFact(obj, &f) || !f.InitOnly {
		if st.globalFacts != nil {
			st.globalFacts[obj] = nil
		}
		return nil, nil
	}
	if st.globalFacts == nil {
		st.globalFacts = map[*types.Var]*GlobalFact{}
	}
	st.globalFacts[obj] = &f
	return &f, g
}

// callOfGlobalFact applies an imported GlobalFact at a dynamic call through an init-only
// package-level function variable (e.g. sub.SubmitFn(j)).
func (g *graph) callOfGlobalFact(ins ssa.Instruction, cc *ssa.CallCommon, result ssa.Value, gv *ssa.Global, gf *GlobalFact, published map[int]bool, rc resolvedCallContract, hasContract bool) {
	sum := &summary{
		leakParam:     gf.Summary.Leaks,
		transferParam: transferKindsFromFact(gf.Summary),
		writeParam:    gf.Summary.Writes,
		fresh:         gf.Summary.Fresh,
		freshResult:   gf.Summary.FreshResult,
		links:         gf.Summary.Links,
		pessimistic:   gf.Summary.Unknown,
	}
	name := gv.Name()
	if gv.Pkg != nil && gv.Pkg.Pkg != nil {
		name = gv.Pkg.Pkg.Name() + "." + gv.Name()
	}
	spawned := map[int]spawnerHit{}
	for _, spName := range gf.SpawnerNames {
		if sp, ok := spawners.Lookup(spName); ok && sp.CallbackArg < len(cc.Args) {
			if _, exists := spawned[sp.CallbackArg]; !exists {
				spawned[sp.CallbackArg] = spawnerHit{sp: sp, name: spName}
			}
		}
	}
	g.link(cc, sum, result, nil, nil, resolvedCallContract{})
	for i, a := range cc.Args {
		an := g.val(a)
		if an == nil {
			continue
		}
		if h, isSp := spawned[i]; isSp {
			site := spawnSite{ins: ins, fn: a, rawFn: a, arg: i, via: h.name, Spec: h.sp}
			g.transfer(ins, a, site.what(a))
			g.writtenCaptures(ins, a, "captured by a callback started by "+h.name+", which may write it")
			continue
		}
		sumKind := sum.transferKind(i)
		if sumKind == transferMove && gv.Pkg != nil && gv.Pkg.Pkg != nil && isStdlibPkgPath(gv.Pkg.Pkg.Path()) {
			sumKind = transferCrosses
		}
		g.applyCallEffects(ins, cc, i, a, an, name, callArgEffect{
			published:    published[i],
			rc:           rc,
			pubEscapeMsg: "passed to " + name,
			summaryKind:  sumKind,
			summaryName:  name,
			summarySlot:  i,
			leaks:        sum.leaks(i),
			escapeMsg:    "passed to " + name + ", which may retain or share it",
		})
		if sum.writes(i) && (!hasContract || !rc.suppressWrite) {
			g.written(ins, a, "passed to "+name+", which may write it")
		}
	}
	if result != nil {
		if cc.Signature().Results().Len() > 1 && result.Referrers() != nil {
			for _, r := range *result.Referrers() {
				if ext, ok := r.(*ssa.Extract); ok && ext.Tuple == result && !sum.isFreshResult(ext.Index) && !(ext.Index == 0 && hasContract && rc.freshResult) {
					g.add(g.val(ext), ev(evForeign, ins, "result of "+name))
				}
			}
		} else if !sum.fresh && (!hasContract || !rc.freshResult) {
			g.add(g.val(result), ev(evForeign, ins, "result of "+name))
		}
	}
}

var stdlibPkgCache sync.Map

// isStdlibPkgPath reports whether pkgPath resolves to a package under GOROOT/src.
func isStdlibPkgPath(pkgPath string) bool {
	if pkgPath == "" {
		return false
	}
	if v, ok := stdlibPkgCache.Load(pkgPath); ok {
		return v.(bool)
	}
	isStd := stdlib.IsPackage(pkgPath, stdlib.ResolveGOROOT(""))
	stdlibPkgCache.Store(pkgPath, isStd)
	return isStd
}

func isStdlibFunc(fn *ssa.Function) bool {
	if fn == nil {
		return false
	}
	if m := methodBehind(fn); m != nil {
		fn = m
	}
	if orig := fn.Origin(); orig != nil {
		fn = orig
	}
	if fn.Pkg != nil && fn.Pkg.Pkg != nil {
		return isStdlibPkgPath(fn.Pkg.Pkg.Path())
	}
	if obj, ok := fn.Object().(*types.Func); ok && obj.Pkg() != nil {
		return isStdlibPkgPath(obj.Pkg().Path())
	}
	return false
}

func allTargetsStdlib(targets []calledFunc) bool {
	if len(targets) == 0 {
		return false
	}
	for _, t := range targets {
		if !isStdlibFunc(t.fn) {
			return false
		}
	}
	return true
}
