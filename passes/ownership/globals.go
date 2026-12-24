package ownership

import (
	"fmt"
	"go/token"
	"go/types"
	"slices"
	"sort"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/spawners"
	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// globalOrigin identifies the package variable (or imported getter returning one) that a value
// traces back to.
type globalOrigin struct {
	global *ssa.Global
	callee *types.Func
}

type foreignGlobalWrite struct {
	pos    token.Pos
	global *ssa.Global
	callee *types.Func
}

func (fw foreignGlobalWrite) label() string {
	if fw.global != nil {
		if fw.global.Pkg != nil && fw.global.Pkg.Pkg != nil {
			return fw.global.Pkg.Pkg.Name() + "." + fw.global.Name()
		}
		return fw.global.Name()
	}
	if fw.callee != nil {
		return fw.callee.FullName()
	}
	return ""
}

func (st *state) foreignGlobalFact(g *ssa.Global) GlobalVarFact {
	if g == nil || g.Pkg == st.ssa.Pkg {
		return GlobalVarFact{}
	}
	gv, ok := g.Object().(*types.Var)
	if !ok {
		return GlobalVarFact{}
	}
	var f GlobalVarFact
	st.pass.ImportObjectFact(gv, &f)
	return f
}

func (st *state) pkgLeaksMutableGlobals(pkg *types.Package) bool {
	if pkg == nil || pkg == st.pass.Pkg {
		return false
	}
	var f GlobalPkgFact
	return st.pass.ImportPackageFact(pkg, &f) && f.LeaksMutableGlobals
}

func (st *state) hasForeignGuardedGlobal(fns []*ssa.Function) bool {
	var opBuf [8]*ssa.Value
	for _, fn := range fns {
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				for _, op := range ins.Operands(opBuf[:0]) {
					if op == nil {
						continue
					}
					if g, ok := (*op).(*ssa.Global); ok && g.Pkg != st.ssa.Pkg {
						if st.foreignGlobalFact(g).Guarded {
							return true
						}
					}
				}
			}
		}
	}
	return false
}

// globalResultsOf computes per-result global-origin flags for an exported function so importers can
// detect writes through returned package variables.
func (st *state) globalResultsOf(fn *ssa.Function) []bool {
	if len(fn.Blocks) == 0 || fn.Signature == nil || fn.Signature.Results() == nil {
		return nil
	}
	// Package reflect constructs reflect.Value with internal read-only sentinels (zeroVal)
	// rather than returning mutable package state.
	if st.pass.Pkg != nil && st.pass.Pkg.Path() == "reflect" {
		return nil
	}
	nRes := fn.Signature.Results().Len()
	if nRes == 0 {
		return nil
	}
	var out []bool
	any := false
	for _, b := range fn.Blocks {
		ret, ok := b.Instrs[len(b.Instrs)-1].(*ssa.Return)
		if !ok {
			continue
		}
		for k, r := range ret.Results {
			if k >= nRes || r == nil || st.cls.Shareable(r.Type()) {
				continue
			}
			if _, guarded := st.slotOf(r); guarded {
				continue
			}
			w := globalWalk{st: st, seen: map[ssa.Value]bool{}}
			orig, ok := w.root(r)
			if !ok {
				continue
			}
			if orig.global != nil {
				if st.cls.Shareable(orig.global.Type()) {
					continue
				}
				if orig.global.Pkg == st.ssa.Pkg {
					if st.ix.Suppressed(orig.global.Pos(), GlobalUse) {
						continue
					}
					if gv, ok := orig.global.Object().(*types.Var); ok && (st.ix.Guarded[gv] != nil || st.ix.Suppressed(gv.Pos(), GlobalUse)) {
						continue
					}
				} else {
					vf := st.foreignGlobalFact(orig.global)
					if vf.Guarded || vf.Unsafe {
						continue
					}
				}
			}
			if out == nil {
				out = make([]bool, nRes)
			}
			out[k] = true
			any = true
		}
	}
	if !any {
		return nil
	}
	return out
}

// checkGlobals reports SAFE006 at the declaration of every package variable of this package that is
// written outside initialisation and is not //gosree:guarded_by, and at the write site for writes
// to foreign package variables or values returned by imported getters. A package variable is
// accessed in place by whatever goroutine touches it, so a write after initialisation is shared
// mutable state whatever its type; sync and atomic types are written through method calls, which
// are not writes here. The writes are attached as related positions, so a reader (or the
// race-corpus scorer) can see which code makes the variable mutable. A //gosree:unsafe on the
// declaration accepts it.
//
// Initialisation is init, package variable initialisers, and init-only helpers: functions every
// caller of which is initialisation and whose value is never taken.
func (st *state) collectGlobalMutations(fns []*ssa.Function) {
	initOnly := st.initFuncs(fns)
	onceOwner, onceGlobalOf := st.onceInitOwners(fns, initOnly)
	writes := map[*ssa.Global][]token.Pos{}
	var foreignWrites []foreignGlobalWrite
	onceWritePos := map[*ssa.Global][]token.Pos{}
	onceWriters := map[*ssa.Global]map[*ssa.Function]bool{}
	nonOnceWrite := map[*ssa.Global]bool{}
	mutated := map[*ssa.Global]bool{}
	recordWrite := func(orig globalOrigin, addr ssa.Value, pos token.Pos, fn *ssa.Function) {
		if orig.global != nil && orig.global.Pkg == st.ssa.Pkg {
			mutated[orig.global] = true
			if _, guarded := st.slotOf(addr); guarded {
				return // SAFE009 checks guarded variables and fields at every access
			}
			if root := onceOwner[fn]; root != nil {
				if onceWriters[orig.global] == nil {
					onceWriters[orig.global] = map[*ssa.Function]bool{}
				}
				onceWriters[orig.global][root] = true
				onceWritePos[orig.global] = append(onceWritePos[orig.global], pos)
				return
			}
			nonOnceWrite[orig.global] = true
			writes[orig.global] = append(writes[orig.global], pos)
			return
		}
		if _, guarded := st.slotOf(addr); guarded {
			return // SAFE009 checks guarded variables and fields at every access
		}
		if orig.global != nil {
			vf := st.foreignGlobalFact(orig.global)
			if vf.Guarded || vf.Unsafe {
				return
			}
			foreignWrites = append(foreignWrites, foreignGlobalWrite{pos: pos, global: orig.global})
			return
		}
		if orig.callee != nil {
			foreignWrites = append(foreignWrites, foreignGlobalWrite{pos: pos, callee: orig.callee})
		}
	}
	for _, fn := range fns {
		if initOnly[fn] {
			continue
		}
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			if w, ok := writeOf(ins); ok {
				addr := w.addr
				orig, ok := st.globalRootOrigin(addr)
				if !ok {
					return
				}
				recordWrite(orig, addr, posOf(ins, ins), fn)
				return
			}
			c, ok := ins.(ssa.CallInstruction)
			if !ok {
				return
			}
			cc := c.Common()
			if _, isBuiltin := cc.Value.(*ssa.Builtin); isBuiltin {
				return
			}
			if cc.IsInvoke() {
				for _, v := range append([]ssa.Value{cc.Value}, cc.Args...) {
					if orig, ok := st.globalMutArgOrigin(v); ok {
						recordWrite(orig, v, posOf(ins, ins), fn)
					}
				}
				return
			}
			callee := cc.StaticCallee()
			if callee == nil {
				// The call of a function value is the call of its targets when they are all known
				// (calledFunctions): an argument is written if one of them writes it. Otherwise
				// whatever is called may write every argument.
				targets, all := st.calledFunctions(fn, cc.Value)
				for i, v := range cc.Args {
					if all && !slices.ContainsFunc(targets, func(t calledFunc) bool { return st.summary(t.fn).writes(i) }) {
						continue
					}
					if orig, ok := st.globalMutArgOrigin(v); ok {
						recordWrite(orig, v, posOf(ins, ins), fn)
					}
				}
				return
			}
			if callee.Pkg == st.ssa.Pkg && initOnly[callee] {
				return
			}
			if callee.Pkg == st.ssa.Pkg && onceOwner[fn] != nil && onceOwner[callee] == onceOwner[fn] {
				return
			}
			if callee.Pkg != nil && callee.Pkg.Pkg != nil && callee.Pkg.Pkg.Path() == "testing" && callee.Name() == "MainStart" {
				return
			}
			sum := st.summary(callee)
			for i, a := range cc.Args {
				if !sum.writes(i) {
					continue
				}
				if orig, ok := st.globalMutArgOrigin(a); ok {
					recordWrite(orig, a, posOf(ins, ins), fn)
				}
			}
		})
	}
	for g, positions := range onceWritePos {
		exempt := false
		if !nonOnceWrite[g] && len(onceWriters[g]) == 1 {
			for root := range onceWriters[g] {
				if og := onceGlobalOf[root]; og != nil && !nonOnceWrite[og] && len(writes[og]) == 0 {
					exempt = true
				}
			}
		}
		if !exempt {
			writes[g] = append(writes[g], positions...)
		}
	}
	// In non-main packages, an unexported non-shareable package variable whose backing
	// state escapes across an exported boundary (returned from an exported function/method,
	// stored into an exported package variable or exported function parameter, or sent on a
	// channel) can be mutated concurrently by external callers and is not init-only immutable.
	leaksMutable := false
	if st.ssa.Pkg != nil && (st.ssa.Pkg.Pkg == nil || st.ssa.Pkg.Pkg.Name() != "main") {
		markEscape := func(orig globalOrigin, exportedBoundary bool) {
			if orig.global != nil && orig.global.Pkg == st.ssa.Pkg {
				mutated[orig.global] = true
				if exportedBoundary {
					leaksMutable = true
				}
			}
		}
		for _, mem := range st.ssa.Pkg.Members {
			g, ok := mem.(*ssa.Global)
			if !ok || !token.IsExported(g.Name()) || st.cls.Shareable(g.Type()) {
				continue
			}
			gv, ok := g.Object().(*types.Var)
			if !ok || st.ix.Guarded[gv] != nil || st.ix.Suppressed(g.Pos(), GlobalUse) || st.ix.Suppressed(gv.Pos(), GlobalUse) {
				continue
			}
			leaksMutable = true
			break
		}
		scanFns := fns
		if pkgInit := st.ssa.Pkg.Func("init"); pkgInit != nil {
			scanFns = append(append([]*ssa.Function(nil), fns...), pkgInit)
		}
		for _, fn := range scanFns {
			exportedFn := fn.Parent() == nil && token.IsExported(fn.Name())
			ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
				switch x := ins.(type) {
				case *ssa.Return:
					if !exportedFn {
						return
					}
					for _, r := range x.Results {
						if orig, ok := st.globalMutArgOrigin(r); ok {
							markEscape(orig, true)
						}
					}
				case *ssa.Store:
					orig, ok := st.globalMutArgOrigin(x.Val)
					if !ok {
						return
					}
					if dstG, ok := st.globalRoot(x.Addr); ok && dstG.Pkg == st.ssa.Pkg && token.IsExported(dstG.Name()) {
						markEscape(orig, true)
						return
					}
					if exportedFn && rootsAtParam(x.Addr, fn) {
						markEscape(orig, true)
					}
				case *ssa.MapUpdate:
					orig, ok := st.globalMutArgOrigin(x.Value)
					if !ok {
						return
					}
					if dstG, ok := st.globalRoot(x.Map); ok && dstG.Pkg == st.ssa.Pkg && token.IsExported(dstG.Name()) {
						markEscape(orig, true)
						return
					}
					if exportedFn && rootsAtParam(x.Map, fn) {
						markEscape(orig, true)
					}
				case *ssa.Send:
					if orig, ok := st.globalMutArgOrigin(x.X); ok {
						exportedChan := exportedFn
						if !exportedChan {
							if dstG, ok := st.globalRoot(x.Chan); ok && dstG.Pkg == st.ssa.Pkg && token.IsExported(dstG.Name()) {
								exportedChan = true
							}
						}
						markEscape(orig, exportedChan)
					}
				}
			})
		}
	}
	st.globalWrites = writes
	st.foreignGlobalWrites = foreignWrites
	st.mutatedGlobals = mutated
	st.leaksMutableGlobals = leaksMutable
	st.globalFns = fns
}

// globalEscapes reports whether g's memory leaves by a route that is not a freeze (see
// findEscapedGlobals). The set is worked out the first time it is asked for. Only the init-only
// exemption asks, and only for a publish that freezes, so a package with no such publish never
// builds it, and one that has such a publish always does, however the publishing call is reached.
func (st *state) globalEscapes(g *ssa.Global) bool {
	if st.escapedGlobals == nil {
		st.escapedGlobals = st.findEscapedGlobals()
	}
	return st.escapedGlobals[g]
}

// findEscapedGlobals lists every package variable whose backing memory leaves the
// function that reads it by a route that is not a freeze: returned (from any function, since a
// caller can hand the result on), retained by a callee, captured by a closure that retains it,
// or stored where other code can reach it. The alias graph already records these as escape and
// return events on the class of the variable's value and on every class that holds or is held by
// it, so a table copied into a heap struct or a returned closure is found as well as the table
// itself. Publishing into an atomic container is a transfer event and does not count: it is the
// freeze the exemption exists for. A variable whose memory escapes this way can be written by
// code gosree does not see, so it is not init-only and fails closed.
func (st *state) findEscapedGlobals() map[*ssa.Global]bool {
	escaped := map[*ssa.Global]bool{}
	scan := st.globalFns
	if pkgInit := st.ssa.Pkg.Func("init"); pkgInit != nil {
		scan = append(append([]*ssa.Function(nil), scan...), pkgInit)
	}
	for _, fn := range scan {
		if len(fn.Blocks) == 0 {
			continue
		}
		g := st.graphOf(fn)
		for v, n := range g.nodes {
			glob, ok := v.(*ssa.Global)
			if !ok || n == nil || glob.Pkg != st.ssa.Pkg || st.mutatedGlobals[glob] || escaped[glob] {
				continue
			}
			region := g.region(n)
		scan:
			for c := range region {
				for _, e := range c.events {
					// An event tied to a variable is the variable's own seed (it is "stored in"
					// itself), not something done with its memory.
					if e.global == nil && (e.kind == evEscape || e.kind == evReturn) && !g.formatsOnly(e, region) {
						escaped[glob] = true
						break scan
					}
				}
			}
		}
	}
	return escaped
}

// formatCallees are the calls that render their operands and keep none of them: the fmt and log
// printing families. The one thing they run on an operand is a method fmt looks for.
var formatCallees = func() map[string]bool {
	m := map[string]bool{}
	for _, base := range []string{"Print", "Println", "Printf"} {
		for _, pre := range []string{"fmt.", "log.", "(*log.Logger)."} {
			m[pre+base] = true
		}
	}
	for _, base := range []string{"Fatal", "Fatalf", "Fatalln", "Panic", "Panicf", "Panicln"} {
		m["log."+base] = true
		m["(*log.Logger)."+base] = true
	}
	for _, base := range []string{"Sprint", "Sprintf", "Sprintln", "Fprint", "Fprintf", "Fprintln", "Errorf", "Append", "Appendf", "Appendln"} {
		m["fmt."+base] = true
	}
	return m
}()

// calledByFormat names the methods fmt calls on an operand (Stringer, error, Formatter, GoStringer)
// or on a writer (Write).
var calledByFormat = map[string]bool{"String": true, "Error": true, "Format": true, "GoString": true, "Write": true}

// formatsOnly reports whether e is the escape of a call to a printing function that cannot leak
// anything in region: every operand whose class is in region has a type with no method the call
// would run. An operand the call's arguments do not spell out (a spread slice, an interface value)
// fails closed. fmt.Errorf keeps a %w operand, but only an error value, which has an Error method.
func (g *graph) formatsOnly(e event, region map[*node]bool) bool {
	call, ok := e.instr.(ssa.CallInstruction)
	if !ok {
		return false
	}
	callee := call.Common().StaticCallee()
	if callee == nil || !formatCallees[calleeFullName(callee)] {
		return false
	}
	relevant := func(v ssa.Value) bool {
		n, ok := g.nodes[v]
		return ok && n != nil && region[n.find()]
	}
	for _, a := range call.Common().Args {
		for _, op := range formatOperands(a, e.instr) {
			if relevant(op) && typeCallsFormatMethod(op.Type(), map[types.Type]bool{}) {
				return false
			}
		}
	}
	return true
}

func calleeFullName(fn *ssa.Function) string {
	if o, ok := fn.Object().(*types.Func); ok {
		return o.FullName()
	}
	return ""
}

// formatOperands lists the values the printing call receives for argument a: the elements of a
// ...any slice built in place, a boxed value's own value, or a itself. A slice is built in place
// when its array is written only through the array's own element addresses and the slice goes
// nowhere but to this call. A slice that is indexed, sliced again or handed to anything else can
// be given an element this does not see, so it is returned as it is, for the caller to judge by
// its type.
func formatOperands(a ssa.Value, call ssa.Instruction) []ssa.Value {
	if mi, ok := a.(*ssa.MakeInterface); ok {
		return []ssa.Value{mi.X}
	}
	sl, ok := a.(*ssa.Slice)
	if !ok {
		return []ssa.Value{a}
	}
	alloc, ok := sl.X.(*ssa.Alloc)
	if !ok || alloc.Referrers() == nil {
		return []ssa.Value{a}
	}
	var ops []ssa.Value
	for _, r := range *alloc.Referrers() {
		switch r := r.(type) {
		case *ssa.Slice:
			if r != sl || r.Referrers() == nil {
				return []ssa.Value{a, ssa.Value(alloc)}
			}
			for _, u := range *r.Referrers() {
				if u != call {
					return []ssa.Value{a, ssa.Value(alloc)}
				}
			}
		case *ssa.IndexAddr:
			if r.Referrers() == nil {
				continue
			}
			for _, u := range *r.Referrers() {
				st, ok := u.(*ssa.Store)
				if !ok || st.Addr != ssa.Value(r) {
					return []ssa.Value{a, ssa.Value(alloc)}
				}
				ops = append(ops, formatOperands(st.Val, call)...)
			}
		default:
			return []ssa.Value{a, ssa.Value(alloc)}
		}
	}
	return ops
}

// typeCallsFormatMethod reports whether a value of type t, or anything it holds, has a method a
// printing call runs. An interface, or a type parameter, may hold any type, so it does.
func typeCallsFormatMethod(t types.Type, seen map[types.Type]bool) bool {
	if seen[t] {
		return false
	}
	seen[t] = true
	if _, isTP := t.(*types.TypeParam); isTP {
		return true
	}
	for _, base := range []types.Type{t, types.NewPointer(t)} {
		ms := types.NewMethodSet(base)
		for i := range ms.Len() {
			if calledByFormat[ms.At(i).Obj().Name()] {
				return true
			}
		}
	}
	switch u := t.Underlying().(type) {
	case *types.Interface:
		return true
	case *types.Pointer:
		return typeCallsFormatMethod(u.Elem(), seen)
	case *types.Slice:
		return typeCallsFormatMethod(u.Elem(), seen)
	case *types.Array:
		return typeCallsFormatMethod(u.Elem(), seen)
	case *types.Chan:
		return typeCallsFormatMethod(u.Elem(), seen)
	case *types.Map:
		return typeCallsFormatMethod(u.Key(), seen) || typeCallsFormatMethod(u.Elem(), seen)
	case *types.Struct:
		for f := range u.Fields() {
			if typeCallsFormatMethod(f.Type(), seen) {
				return true
			}
		}
	}
	return false
}

// rootsAtParam reports whether v is one of fn's parameters or memory reached from one. Each step
// goes to an operand, defined strictly earlier, so the walk runs to the end; it used to give up
// after 16 steps.
func rootsAtParam(v ssa.Value, fn *ssa.Function) bool {
	for {
		for _, p := range fn.Params {
			if v == p {
				return true
			}
		}
		switch x := v.(type) {
		case *ssa.UnOp:
			if x.Op != token.MUL {
				return false
			}
			v = x.X
		case *ssa.FieldAddr:
			v = x.X
		case *ssa.IndexAddr:
			v = x.X
		case *ssa.Slice:
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		case *ssa.Convert:
			v = x.X
		default:
			return false
		}
	}
}

func (st *state) checkGlobals() {
	writes := st.globalWrites
	globals := make([]*ssa.Global, 0, len(writes))
	for g := range writes {
		globals = append(globals, g)
	}
	// Source order, not the order of token.Pos (comparePos): the message names the first write.
	sort.Slice(globals, func(i, j int) bool { return st.comparePos(globals[i].Pos(), globals[j].Pos()) < 0 })
	for _, g := range globals {
		ws := writes[g]
		sort.Slice(ws, func(i, j int) bool { return st.comparePos(ws[i], ws[j]) < 0 })
		related := make([]analysis.RelatedInformation, 0, len(ws))
		for _, w := range ws {
			related = append(related, analysis.RelatedInformation{Pos: w, Message: "written here"})
		}
		st.reportRelated(g.Pos(), GlobalUse, fmt.Sprintf(
			"package variable %s is written outside init%s; guard it with //gosree:guarded_by or write it only during initialisation",
			g.Name(), st.at(ws[0])), related)
	}
	fws := append([]foreignGlobalWrite(nil), st.foreignGlobalWrites...)
	sort.Slice(fws, func(i, j int) bool {
		if c := st.comparePos(fws[i].pos, fws[j].pos); c != 0 {
			return c < 0
		}
		return fws[i].label() < fws[j].label()
	})
	type foreignLineKey struct {
		file  string
		line  int
		label string
	}
	seenForeign := map[foreignLineKey]bool{}
	for _, fw := range fws {
		if fw.pos.IsValid() {
			p := st.pass.Fset.Position(fw.pos)
			k := foreignLineKey{file: p.Filename, line: p.Line, label: fw.label()}
			if seenForeign[k] {
				continue
			}
			seenForeign[k] = true
		}
		if fw.global != nil {
			st.report(fw.pos, GlobalUse, fmt.Sprintf(
				"package variable %s is written outside init; guard it with //gosree:guarded_by or write it only during initialisation",
				fw.label()))
		} else if fw.callee != nil {
			name := fw.callee.Name()
			if fw.callee.Pkg() != nil {
				name = fw.callee.Pkg().Name() + "." + name
			}
			st.report(fw.pos, GlobalUse, fmt.Sprintf(
				"package variable returned by %s is written outside init; guard it with //gosree:guarded_by or write it only during initialisation",
				name))
		}
	}
}

// checkInitClosures inspects initOnly functions (including init and package initialisers) for
// stores of closures into package variables. When the target package variable is reachable from
// concurrent execution or exported boundaries, each stored closure's captured free variables are
// checked as shared roots via checkHandlerWrites (SAFE008).
func (st *state) checkInitClosures(fns []*ssa.Function) {
	initOnly := st.initFuncs(fns)
	var initFns []*ssa.Function
	for _, fn := range fns {
		if initOnly[fn] && len(fn.Blocks) > 0 {
			initFns = append(initFns, fn)
		}
	}
	if pkgInit := st.ssa.Pkg.Func("init"); pkgInit != nil && len(pkgInit.Blocks) > 0 {
		if !slices.Contains(initFns, pkgInit) {
			initFns = append(initFns, pkgInit)
		}
	}
	type initClosureStore struct {
		ins ssa.Instruction
		g   *ssa.Global
		val ssa.Value
	}
	var stores []initClosureStore
	addStore := func(ins ssa.Instruction, addr, val ssa.Value) {
		if val == nil {
			return
		}
		g, ok := st.globalRoot(addr)
		if !ok || g.Pkg != st.ssa.Pkg {
			return
		}
		addValue := func(v ssa.Value) {
			if _, isSig := v.Type().Underlying().(*types.Signature); isSig {
				if _, isFn := v.(*ssa.Function); !isFn {
					if _, isConst := v.(*ssa.Const); !isConst {
						stores = append(stores, initClosureStore{ins: ins, g: g, val: v})
					}
				}
			}
		}
		targets, rest := callTargets(val)
		inSight := false
		for _, t := range targets {
			if t.mc == nil {
				continue
			}
			inSight = true
			if len(t.mc.Bindings) > 0 {
				stores = append(stores, initClosureStore{ins: ins, g: g, val: t.mc})
			}
		}
		if !inSight {
			addValue(val)
			return
		}
		// What else the stored value may be is checked as a value, as one with no closure in
		// sight is.
		for _, r := range rest {
			addValue(r)
		}
	}
	for _, fn := range initFns {
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			switch x := ins.(type) {
			case *ssa.Store:
				addStore(ins, x.Addr, x.Val)
			case *ssa.MapUpdate:
				addStore(ins, x.Map, x.Value)
			}
		})
	}
	if len(stores) == 0 {
		return
	}
	concGlobals := st.concurrentGlobals(fns)
	for _, s := range stores {
		if !concGlobals[s.g] {
			continue
		}
		regPos := posOf(s.ins, s.ins)
		sp := spawnSite{
			ins:  s.ins,
			fn:   s.val,
			via:  "package variable " + s.g.Name(),
			Spec: spawners.Spec{Repeated: true},
		}
		st.transferMuted, st.transferAt = false, regPos
		st.checkHandlerWrites(sp, regPos)
		st.transferMuted, st.transferAt = false, token.NoPos
	}
}

// concurrentGlobals returns the package variables of st.ssa.Pkg that are reachable from concurrent
// execution (goroutines, spawner callbacks) or exported boundaries in non-main packages.
func (st *state) concurrentGlobals(fns []*ssa.Function) map[*ssa.Global]bool {
	out := map[*ssa.Global]bool{}
	nonMain := st.ssa.Pkg != nil && st.ssa.Pkg.Pkg != nil && st.ssa.Pkg.Pkg.Name() != "main"
	if nonMain {
		for _, m := range st.ssa.Pkg.Members {
			if g, ok := m.(*ssa.Global); ok && token.IsExported(g.Name()) {
				out[g] = true
			}
		}
	}
	inPkg := make(map[*ssa.Function]bool, len(fns))
	for _, fn := range fns {
		inPkg[fn] = true
	}
	conc := map[*ssa.Function]bool{}
	var queue []*ssa.Function
	enqueue := func(fn *ssa.Function) {
		if fn != nil && inPkg[fn] && len(fn.Blocks) > 0 && !conc[fn] {
			conc[fn] = true
			queue = append(queue, fn)
		}
	}
	enqueueVal := func(caller *ssa.Function, v ssa.Value) {
		if v == nil {
			return
		}
		if _, isSig := v.Type().Underlying().(*types.Signature); !isSig {
			return
		}
		if f, ok := v.(*ssa.Function); ok {
			enqueue(f)
			return
		}
		for _, mc := range closureCandidates(v) {
			if f, ok := mc.Fn.(*ssa.Function); ok {
				enqueue(f)
			}
		}
		if known, all := st.calledFunctions(caller, v); all {
			for _, k := range known {
				enqueue(k.fn)
			}
		}
	}
	for _, fn := range fns {
		if len(fn.Blocks) == 0 {
			continue
		}
		if nonMain {
			if obj, ok := fn.Object().(*types.Func); ok && obj.Exported() {
				enqueue(fn)
			}
		}
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			switch x := ins.(type) {
			case *ssa.Go:
				cc := x.Common()
				enqueueVal(fn, cc.Value)
				if g, ok := st.globalRoot(cc.Value); ok && g.Pkg == st.ssa.Pkg {
					out[g] = true
				}
				for _, a := range cc.Args {
					enqueueVal(fn, a)
				}
			case *ssa.Send:
				enqueueVal(fn, x.X)
			case *ssa.Select:
				for _, s := range x.States {
					if s.Dir == types.SendOnly && s.Send != nil {
						enqueueVal(fn, s.Send)
					}
				}
			}
			if sp, ok := st.spawnOf(fn, ins); ok {
				if sf := spawnedFunc(st.ssa.Pkg.Prog, sp.fn, sp.HandlerMethod); sf != nil {
					enqueue(sf)
				}
				enqueueVal(fn, sp.fn)
				if g, ok := st.globalRoot(sp.fn); ok && g.Pkg == st.ssa.Pkg {
					out[g] = true
				}
			}
		})
	}
	var opBuf [8]*ssa.Value
	for head := 0; head < len(queue); head++ {
		fn := queue[head]
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			for _, op := range ins.Operands(opBuf[:0]) {
				if op == nil || *op == nil {
					continue
				}
				if g, ok := (*op).(*ssa.Global); ok && g.Pkg == st.ssa.Pkg {
					out[g] = true
				}
			}
			if c, ok := ins.(ssa.CallInstruction); ok {
				cc := c.Common()
				if !cc.IsInvoke() {
					enqueue(cc.StaticCallee())
					enqueueVal(fn, cc.Value)
				}
				for _, a := range cc.Args {
					enqueueVal(fn, a)
				}
			}
		})
	}
	return out
}

// isInitOnlyImmutableGlobal reports whether g is a package variable of this package proven to be
// written only during package initialisation and unreachable for external mutation.
func (st *state) isInitOnlyImmutableGlobal(g *ssa.Global) bool {
	if g == nil || st.ssa == nil || g.Pkg != st.ssa.Pkg {
		return false
	}
	if st.mutatedGlobals[g] || len(st.globalWrites[g]) > 0 {
		return false
	}
	if _, guarded := st.slotOf(g); guarded {
		return false
	}
	if token.IsExported(g.Name()) && (g.Pkg.Pkg == nil || g.Pkg.Pkg.Name() != "main") {
		return false
	}
	// Asked last: it is the one question here that costs.
	return !st.globalEscapes(g)
}

// directInitOnlyGlobal reports whether v is a direct read/projection of an init-only immutable
// package variable (never passing through a local Alloc cell). Each step goes to an operand,
// defined strictly earlier, so the walk runs to the end; it used to give up after 32 steps.
func (st *state) directInitOnlyGlobal(v ssa.Value) bool {
	for {
		if v == nil {
			return false
		}
		switch x := v.(type) {
		case *ssa.Global:
			return st.isInitOnlyImmutableGlobal(x)
		case *ssa.UnOp:
			if x.Op != token.MUL {
				return false
			}
			v = x.X
		case *ssa.FieldAddr:
			v = x.X
		case *ssa.IndexAddr:
			v = x.X
		case *ssa.Field:
			v = x.X
		case *ssa.Index:
			v = x.X
		case *ssa.Slice:
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		case *ssa.Convert:
			v = x.X
		case *ssa.MakeInterface:
			v = x.X
		case *ssa.ChangeInterface:
			v = x.X
		case *ssa.TypeAssert:
			v = x.X
		default:
			return false
		}
	}
}

// initFuncs returns the functions that run only synchronously during initialisation: top-level init
// functions, the package initialiser, and functions/closures whose every caller is a synchronous
// call or defer from one of those and whose value is never spawned or stored.
func (st *state) initFuncs(fns []*ssa.Function) map[*ssa.Function]bool {
	out := map[*ssa.Function]bool{}
	for _, fn := range fns {
		if isInit(fn) {
			out[fn] = true
		}
	}
	scanFns := fns
	if pkgInit := st.ssa.Pkg.Func("init"); pkgInit != nil {
		out[pkgInit] = true
		scanFns = append(append([]*ssa.Function(nil), fns...), pkgInit)
	}
	callers := map[*ssa.Function][]*ssa.Function{}
	taken := map[*ssa.Function]bool{}
	var opBuf [8]*ssa.Value
	for _, fn := range scanFns {
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			var static *ssa.Function
			switch c := ins.(type) {
			case *ssa.Call, *ssa.Defer:
				cc := c.(ssa.CallInstruction).Common()
				if !cc.IsInvoke() {
					if f, ok := cc.Value.(*ssa.Function); ok {
						static = f
						callers[f] = append(callers[f], fn)
					}
				}
			case *ssa.MakeClosure:
				if mcFn, ok := c.Fn.(*ssa.Function); ok {
					if st.closureSyncOnly(fn, c) {
						static = mcFn
						callers[mcFn] = append(callers[mcFn], fn)
					} else {
						taken[mcFn] = true
					}
				}
			}
			for _, op := range ins.Operands(opBuf[:0]) {
				if op == nil {
					continue
				}
				if f, ok := (*op).(*ssa.Function); ok && f != static {
					taken[f] = true
				}
			}
		})
	}
	for changed := true; changed; {
		changed = false
		for _, fn := range fns {
			if out[fn] || taken[fn] || len(callers[fn]) == 0 || fn.Pkg != st.ssa.Pkg {
				continue
			}
			all := true
			for _, c := range callers[fn] {
				if !out[c] {
					all = false
					break
				}
			}
			if all {
				out[fn] = true
				changed = true
			}
		}
	}
	return out
}

// closureSyncOnly reports whether closure mc in fn is only ever invoked synchronously (directly,
// via defer, or passed to a SyncCall parameter).
func (st *state) closureSyncOnly(fn *ssa.Function, mc *ssa.MakeClosure) bool {
	seen := map[ssa.Value]bool{}
	uses := 0
	var check func(v ssa.Value) bool
	check = func(v ssa.Value) bool {
		if seen[v] {
			return true
		}
		seen[v] = true
		refs := v.Referrers()
		if refs == nil {
			return false
		}
		for _, ref := range *refs {
			switch rc := ref.(type) {
			case *ssa.DebugRef:
				continue
			case *ssa.ChangeType:
				if !check(rc) {
					return false
				}
			case *ssa.Call, *ssa.Defer:
				uses++
				cc := rc.(ssa.CallInstruction).Common()
				if cc.IsInvoke() {
					return false
				}
				if cc.Value == v && v == mc && !usedAsArg(rc, v, -1) {
					continue
				}
				if cc.Value == v {
					return false
				}
				if _, isSpawn := spawnOf(rc); isSpawn {
					return false
				}
				if callee := cc.StaticCallee(); callee != nil {
					sum := st.summary(callee)
					for i, arg := range cc.Args {
						if arg == v && !sum.syncCalls(i) {
							return false
						}
					}
					continue
				}
				targets, all := st.calledFunctions(fn, cc.Value)
				if !all || len(targets) == 0 {
					return false
				}
				for _, t := range targets {
					sum := st.summary(t.fn)
					for i, arg := range cc.Args {
						if arg == v && !sum.syncCalls(i) {
							return false
						}
					}
				}
			default:
				return false
			}
		}
		return true
	}
	return check(mc) && uses > 0
}

// onceInitOwners identifies functions that run exclusively under a single package-level
// (*sync.Once).Do call: the Do callback itself (when used at no other site) and any same-package
// helper whose every non-init caller runs exclusively under that same Do callback.
func (st *state) onceInitOwners(fns []*ssa.Function, initOnly map[*ssa.Function]bool) (map[*ssa.Function]*ssa.Function, map[*ssa.Function]*ssa.Global) {
	scanFns := fns
	if pkgInit := st.ssa.Pkg.Func("init"); pkgInit != nil {
		scanFns = append(append([]*ssa.Function(nil), fns...), pkgInit)
	}
	callers := map[*ssa.Function][]*ssa.Function{}
	taken := map[*ssa.Function]bool{}
	onceCandidate := map[*ssa.Function]*ssa.Global{}
	var opBuf [8]*ssa.Value
	for _, fn := range scanFns {
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			var static *ssa.Function
			var onceArgFn *ssa.Function
			switch c := ins.(type) {
			case *ssa.Call:
				cc := c.Common()
				if !cc.IsInvoke() {
					callee := cc.StaticCallee()
					if callee != nil && calleeFullName(callee) == "(*sync.Once).Do" && len(cc.Args) == 2 {
						if og, ok := onceGlobalRoot(cc.Args[0]); ok && og.Pkg == st.ssa.Pkg {
							if f, ok := cc.Args[1].(*ssa.Function); ok && f.Pkg == st.ssa.Pkg {
								onceArgFn = f
								if _, dup := onceCandidate[f]; dup {
									taken[f] = true
								} else {
									onceCandidate[f] = og
								}
							}
						}
					}
					if f, ok := cc.Value.(*ssa.Function); ok {
						static = f
						callers[f] = append(callers[f], fn)
					}
				}
			case *ssa.Defer:
				cc := c.Common()
				if !cc.IsInvoke() {
					if f, ok := cc.Value.(*ssa.Function); ok {
						static = f
						callers[f] = append(callers[f], fn)
					}
				}
			case *ssa.MakeClosure:
				if mcFn, ok := c.Fn.(*ssa.Function); ok {
					if og, ok := st.onceDoClosureGlobal(c); ok && mcFn.Pkg == st.ssa.Pkg {
						static = mcFn
						if _, dup := onceCandidate[mcFn]; dup {
							taken[mcFn] = true
						} else {
							onceCandidate[mcFn] = og
						}
					} else if st.closureSyncOnly(fn, c) {
						static = mcFn
						callers[mcFn] = append(callers[mcFn], fn)
					} else {
						taken[mcFn] = true
					}
				}
			}
			for _, op := range ins.Operands(opBuf[:0]) {
				if op == nil {
					continue
				}
				if f, ok := (*op).(*ssa.Function); ok && f != static && f != onceArgFn {
					taken[f] = true
				}
			}
		})
	}
	onceOwner := map[*ssa.Function]*ssa.Function{}
	onceGlobalOf := map[*ssa.Function]*ssa.Global{}
	for fn, og := range onceCandidate {
		if initOnly[fn] || taken[fn] || len(callers[fn]) > 0 {
			continue
		}
		onceOwner[fn] = fn
		onceGlobalOf[fn] = og
	}
	for changed := true; changed; {
		changed = false
		for _, fn := range fns {
			if initOnly[fn] || onceOwner[fn] != nil || taken[fn] || len(callers[fn]) == 0 || fn.Pkg != st.ssa.Pkg {
				continue
			}
			var root *ssa.Function
			ok := true
			for _, c := range callers[fn] {
				if initOnly[c] {
					continue
				}
				r := onceOwner[c]
				if r == nil || (root != nil && root != r) {
					ok = false
					break
				}
				root = r
			}
			if ok && root != nil {
				onceOwner[fn] = root
				changed = true
			}
		}
	}
	return onceOwner, onceGlobalOf
}

func (st *state) onceDoClosureGlobal(mc *ssa.MakeClosure) (*ssa.Global, bool) {
	seen := map[ssa.Value]bool{}
	var found *ssa.Global
	matches := 0
	var check func(v ssa.Value) bool
	check = func(v ssa.Value) bool {
		if seen[v] {
			return true
		}
		seen[v] = true
		refs := v.Referrers()
		if refs == nil {
			return false
		}
		for _, ref := range *refs {
			switch r := ref.(type) {
			case *ssa.DebugRef:
				continue
			case *ssa.ChangeType:
				if !check(r) {
					return false
				}
			case *ssa.Call:
				cc := r.Common()
				if cc.IsInvoke() || cc.Value == v || len(cc.Args) != 2 || cc.Args[1] != v {
					return false
				}
				callee := cc.StaticCallee()
				if callee == nil || calleeFullName(callee) != "(*sync.Once).Do" {
					return false
				}
				og, ok := onceGlobalRoot(cc.Args[0])
				if !ok || og.Pkg != st.ssa.Pkg {
					return false
				}
				found = og
				matches++
			default:
				return false
			}
		}
		return true
	}
	if !check(mc) || matches != 1 {
		return nil, false
	}
	return found, true
}

func onceGlobalRoot(v ssa.Value) (*ssa.Global, bool) {
	seen := map[ssa.Value]bool{}
	for v != nil && !seen[v] {
		seen[v] = true
		switch x := v.(type) {
		case *ssa.Global:
			return x, true
		case *ssa.FieldAddr:
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		case *ssa.UnOp:
			if x.Op == token.MUL {
				if g, ok := x.X.(*ssa.Global); ok {
					return g, true
				}
			}
			return nil, false
		default:
			return nil, false
		}
	}
	return nil, false
}

func isInit(fn *ssa.Function) bool {
	if fn == nil || fn.Parent() != nil {
		return false
	}
	if fn.Name() == "init" && fn.Signature.Recv() == nil {
		return true
	}
	if len(fn.Name()) > 5 && fn.Name()[:5] == "init#" {
		return true
	}
	return false
}

func (st *state) globalMutArgOrigin(v ssa.Value) (globalOrigin, bool) {
	if v == nil || st.cls.Shareable(v.Type()) {
		return globalOrigin{}, false
	}
	if u := unwrapPublishedArg(v); u != nil && st.cls.Shareable(u.Type()) {
		return globalOrigin{}, false
	}
	if _, guarded := st.slotOf(v); guarded {
		return globalOrigin{}, false
	}
	orig, ok := st.globalRootOrigin(v)
	if !ok {
		return globalOrigin{}, false
	}
	if orig.global != nil {
		if st.cls.Shareable(orig.global.Type()) {
			return globalOrigin{}, false
		}
		if orig.global.Pkg != st.ssa.Pkg {
			if isConcurrentSafeStdlibGlobal(orig.global) {
				return globalOrigin{}, false
			}
			vf := st.foreignGlobalFact(orig.global)
			if vf.Guarded || vf.Unsafe {
				return globalOrigin{}, false
			}
		}
	}
	return orig, true
}

func isConcurrentSafeStdlibGlobal(g *ssa.Global) bool {
	if g == nil || g.Pkg == nil || g.Pkg.Pkg == nil {
		return false
	}
	switch g.Pkg.Pkg.Path() {
	case "os":
		return g.Name() == "Stdin" || g.Name() == "Stdout" || g.Name() == "Stderr"
	case "io":
		return g.Name() == "Discard"
	}
	return false
}

func (st *state) globalRoot(v ssa.Value) (*ssa.Global, bool) {
	orig, ok := st.globalRootOrigin(v)
	if !ok || orig.global == nil {
		return nil, false
	}
	return orig.global, true
}

// globalRootOrigin follows field, index, slice, lookup, extract, phi, local cell store, and getter
// call steps back to a package variable or an imported getter that returns one. The walk goes into
// the functions it meets calls to, so it has a budget (globalWalkBudget values). A walk that spends
// it has not shown that v is no package variable, and is reported (GlobalCut) where v is computed:
// with the budget of 64 values this had, it stopped thousands of times on one service and each time
// read as "not a package variable".
func (st *state) globalRootOrigin(v ssa.Value) (globalOrigin, bool) {
	w := globalWalk{st: st, seen: map[ssa.Value]bool{}}
	orig, ok := w.root(v)
	if !ok && w.cut {
		pos := v.Pos()
		if ins, isIns := v.(ssa.Instruction); isIns {
			pos = posOf(ins, ins)
		}
		st.report(pos, GlobalCut, fmt.Sprintf(
			"whether the value used here comes from a package variable could not be followed to the end (more than %d values lead to it), so writes and hand-overs of a package variable through it are not checked",
			globalWalkBudget))
	}
	return orig, ok
}

// globalWalkBudget is the number of values one walk back to a package variable may visit. It is a
// variable so a test can lower it.
var globalWalkBudget = ssautil.DefaultGlobalWalkBudget

// globalWalk is one walk back to a package variable: the values visited, and whether the walk ran
// out of budget before it was done.
type globalWalk struct {
	st   *state
	seen map[ssa.Value]bool
	cut  bool
}

func (w *globalWalk) root(v ssa.Value) (globalOrigin, bool) {
	seen := w.seen
	for {
		if v == nil || seen[v] {
			return globalOrigin{}, false
		}
		if len(seen) >= globalWalkBudget {
			w.cut = true
			return globalOrigin{}, false
		}
		seen[v] = true
		switch x := v.(type) {
		case *ssa.Global:
			return globalOrigin{global: x}, true
		case *ssa.FieldAddr:
			v = x.X
		case *ssa.IndexAddr:
			v = x.X
		case *ssa.Field:
			v = x.X
		case *ssa.Index:
			v = x.X
		case *ssa.Slice:
			v = x.X
		case *ssa.Lookup:
			if _, isMap := x.X.Type().Underlying().(*types.Map); !isMap {
				return globalOrigin{}, false
			}
			v = x.X
		case *ssa.Extract:
			switch tup := x.Tuple.(type) {
			case *ssa.Call:
				return w.callResult(tup, x.Index)
			case *ssa.Lookup:
				if x.Index != 0 {
					return globalOrigin{}, false
				}
				v = tup
			case *ssa.TypeAssert:
				if x.Index != 0 {
					return globalOrigin{}, false
				}
				v = tup
			default:
				return globalOrigin{}, false
			}
		case *ssa.ChangeType:
			v = x.X
		case *ssa.Convert:
			v = x.X
		case *ssa.MakeInterface:
			v = x.X
		case *ssa.ChangeInterface:
			v = x.X
		case *ssa.TypeAssert:
			v = x.X
		case *ssa.Phi:
			for _, e := range x.Edges {
				if orig, ok := w.root(e); ok {
					return orig, true
				}
			}
			return globalOrigin{}, false
		case *ssa.UnOp:
			if x.Op != token.MUL {
				return globalOrigin{}, false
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
						if orig, ok := w.root(st.Val); ok {
							return orig, true
						}
					}
					if fa, ok := ref.(*ssa.FieldAddr); ok && fa.Referrers() != nil {
						for _, r2 := range *fa.Referrers() {
							if st, ok := r2.(*ssa.Store); ok && st.Addr == fa {
								if orig, ok := w.root(st.Val); ok {
									return orig, true
								}
							}
						}
					}
					if ia, ok := ref.(*ssa.IndexAddr); ok && ia.Referrers() != nil {
						for _, r2 := range *ia.Referrers() {
							if st, ok := r2.(*ssa.Store); ok && st.Addr == ia {
								if orig, ok := w.root(st.Val); ok {
									return orig, true
								}
							}
						}
					}
				}
			}
			v = x.X
		case *ssa.Call:
			return w.callResult(x, 0)
		default:
			return globalOrigin{}, false
		}
	}
}

func (w *globalWalk) callResult(x *ssa.Call, resIdx int) (globalOrigin, bool) {
	callee := x.Call.StaticCallee()
	if callee == nil || resIdx < 0 {
		return globalOrigin{}, false
	}
	if callee.Pkg != nil && callee.Pkg.Pkg != nil && callee.Pkg.Pkg.Path() == "testing" && callee.Name() == "MainStart" {
		return globalOrigin{}, false
	}
	if len(callee.Blocks) == 0 {
		if w.st == nil {
			return globalOrigin{}, false
		}
		obj, ok := callee.Object().(*types.Func)
		if !ok {
			return globalOrigin{}, false
		}
		obj = obj.Origin()
		var f FuncFact
		if !w.st.pass.ImportObjectFact(obj, &f) {
			return globalOrigin{}, false
		}
		if resIdx < len(f.GlobalResult) && f.GlobalResult[resIdx] {
			return globalOrigin{callee: obj}, true
		}
		np := len(x.Call.Args)
		for _, l := range f.Links {
			if l.B == np+resIdx && l.A >= 0 && l.A < np {
				if orig, ok := w.root(x.Call.Args[l.A]); ok {
					return orig, true
				}
			}
		}
		return globalOrigin{}, false
	}
	for _, b := range callee.Blocks {
		for _, ins := range b.Instrs {
			if ret, ok := ins.(*ssa.Return); ok && resIdx < len(ret.Results) {
				if orig, ok := w.root(ret.Results[resIdx]); ok {
					return orig, true
				}
				if pi := paramRootIndex(ret.Results[resIdx], callee); pi >= 0 && pi < len(x.Call.Args) {
					if orig, ok := w.root(x.Call.Args[pi]); ok {
						return orig, true
					}
				}
			}
		}
	}
	return globalOrigin{}, false
}

// paramRootIndex is the index of the parameter of callee that v is, or is memory reached from, or
// -1.
func paramRootIndex(v ssa.Value, callee *ssa.Function) int {
	return ssautil.ParamRootIndex(v, callee)
}
