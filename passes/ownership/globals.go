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

// checkGlobals reports SAFE006 at the declaration of every package variable of this package that is
// written outside initialisation and is not //gosree:guarded_by. A package variable is accessed in
// place by whatever goroutine touches it, so a write after initialisation is shared mutable state
// whatever its type; sync and atomic types are written through method calls, which are not writes
// here. The writes are attached as related positions, so a reader (or the race-corpus scorer) can
// see which code makes the variable mutable. A //gosree:unsafe on the declaration accepts it.
//
// A write to a variable of another package is reported where it is written, unless it runs before
// anything else can (globals_foreign.go): the package that declares it sees no write.
//
// Initialisation is init, package variable initialisers, and init-only helpers: functions every
// caller of which is initialisation and whose value is never taken.
func (st *state) collectGlobalMutations(fns []*ssa.Function) {
	initOnly := st.initFuncs(fns)
	once := &onceWrites{writers: map[*ssa.Global]map[*ssa.Function]bool{}, others: map[*ssa.Global]bool{}, initOnly: initOnly}
	once.owner, once.onceOf = st.onceInitOwners(fns, initOnly)
	writes := map[*ssa.Global][]token.Pos{}
	writeSites := map[*ssa.Global][]globalWriteSite{}
	onceWritePos := map[*ssa.Global][]token.Pos{}
	mutated := map[*ssa.Global]bool{}
	var foreign []foreignWrite
	st.elemWrites = nil
	recordElem := func(origin ssautil.GlobalOrigin, addr ssa.Value, ins ssa.Instruction, fn *ssa.Function) {
		if origin.Elem && once.owner[fn] == nil {
			st.elemWrites = append(st.elemWrites, elemWrite{g: origin.Global, addr: addr, ins: ins, fn: fn})
		}
	}
	recordWriteSite := func(g *ssa.Global, pos token.Pos, fn *ssa.Function, ins ssa.Instruction, addr ssa.Value, callee *ssa.Function, argIdx int) {
		if root := once.owner[fn]; root != nil {
			if once.writers[g] == nil {
				once.writers[g] = map[*ssa.Function]bool{}
			}
			once.writers[g][root] = true
			onceWritePos[g] = append(onceWritePos[g], pos)
			return
		}
		once.others[g] = true
		writes[g] = append(writes[g], pos)
		writeSites[g] = append(writeSites[g], globalWriteSite{
			g:      g,
			ins:    ins,
			fn:     fn,
			addr:   addr,
			callee: callee,
			argIdx: argIdx,
		})
	}
	for _, fn := range fns {
		if initOnly[fn] {
			continue
		}
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			if w, ok := writeOf(ins); ok {
				addr := w.addr
				origins := st.writtenOrigins(addr, false)
				if len(origins) == 0 {
					return
				}
				_, guarded := st.slotOf(addr)
				for _, origin := range origins {
					own := origin.Global != nil && origin.Global.Pkg == st.ssa.Pkg
					if !own && st.isFrozenGlobal(origin.Global) && (!w.grows || growsInPlace(addr)) {
						// Its package was told that nothing writes it, so when this runs does not matter.
						st.report(posOf(ins, ins), GlobalUse, fmt.Sprintf(
							"write to //gosree:frozen package variable %s.%s", origin.Global.Pkg.Pkg.Name(), origin.Global.Name()))
						continue
					}
					if own {
						mutated[origin.Global] = true
					}
					if w.grows && !growsInPlace(addr) {
						continue // append changes a package variable only through the store of its result
					}
					if guarded {
						continue // SAFE009 checks guarded variables and fields at every access
					}
					if !own {
						foreign = append(foreign, foreignWrite{origin: origin, ins: ins, fn: fn})
						continue
					}
					recordElem(origin, addr, ins, fn)
					recordWriteSite(origin.Global, posOf(ins, ins), fn, ins, addr, nil, -1)
				}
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
				targets, _, complete, _ := st.interfaceCallTargets(fn, cc)
				imf := st.interfaceMethodContract(cc.Value.Type(), cc.Method.Name())
				recvWrites := !complete || len(targets) == 0 || slices.ContainsFunc(targets, func(t *ssa.Function) bool { return st.summary(t).writes(0) })
				if recvWrites {
					for _, g := range st.globalMutArgs(cc.Value) {
						mutated[g] = true
						recordWriteSite(g, posOf(ins, ins), fn, ins, nil, nil, -1)
					}
				}
				for i, v := range cc.Args {
					if !st.invokeWritesArg(cc, i, targets, complete, imf) {
						continue
					}
					for _, g := range st.globalMutArgs(v) {
						mutated[g] = true
						recordWriteSite(g, posOf(ins, ins), fn, ins, nil, nil, i)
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
					for _, g := range st.globalMutArgs(v) {
						mutated[g] = true
						recordWriteSite(g, posOf(ins, ins), fn, ins, nil, nil, i)
					}
				}
				return
			}
			if callee.Pkg == st.ssa.Pkg && initOnly[callee] {
				return
			}
			if callee.Pkg == st.ssa.Pkg && once.owner[fn] != nil && once.owner[callee] == once.owner[fn] {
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
				args := st.globalMutArgs(a)
				for _, g := range args {
					mutated[g] = true
					recordWriteSite(g, posOf(ins, ins), fn, ins, nil, callee, i)
				}
				if slices.ContainsFunc(args, func(g *ssa.Global) bool { return st.openOrigin(ssautil.GlobalOrigin{Global: g}) }) {
					continue
				}
				for _, origin := range st.storedArg(a, callee, i) {
					if g := origin.Global; g == nil || g.Pkg != st.ssa.Pkg {
						foreign = append(foreign, foreignWrite{origin: origin, ins: ins, fn: fn})
					} else if !slices.Contains(args, g) {
						mutated[g] = true
						recordElem(origin, a, ins, fn)
						recordWriteSite(g, posOf(ins, ins), fn, ins, nil, callee, i)
					}
				}
			}
		})
	}
	for g, positions := range onceWritePos {
		if once.root(g) == nil {
			writes[g] = append(writes[g], positions...)
		}
	}
	// In non-main packages, an unexported non-shareable package variable whose backing
	// state escapes across an exported boundary (returned from an exported function/method,
	// stored into an exported package variable or exported function parameter, or sent on a
	// channel) can be mutated concurrently by external callers and is not init-only immutable.
	if st.ssa.Pkg != nil && (st.ssa.Pkg.Pkg == nil || st.ssa.Pkg.Pkg.Name() != "main") {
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
						if g, ok := st.globalMutArg(r); ok {
							mutated[g] = true
						}
					}
				case *ssa.Store:
					g, ok := st.globalMutArg(x.Val)
					if !ok {
						return
					}
					if dstG, ok := st.globalRoot(x.Addr); ok && dstG.Pkg == st.ssa.Pkg && token.IsExported(dstG.Name()) {
						mutated[g] = true
						return
					}
					if exportedFn && rootsAtParam(x.Addr, fn) {
						mutated[g] = true
					}
				case *ssa.MapUpdate:
					g, ok := st.globalMutArg(x.Value)
					if !ok {
						return
					}
					if dstG, ok := st.globalRoot(x.Map); ok && dstG.Pkg == st.ssa.Pkg && token.IsExported(dstG.Name()) {
						mutated[g] = true
						return
					}
					if exportedFn && rootsAtParam(x.Map, fn) {
						mutated[g] = true
					}
				case *ssa.Send:
					if g, ok := st.globalMutArg(x.X); ok {
						mutated[g] = true
					}
				}
			})
		}
	}
	st.globalWrites = writes
	st.globalWriteSites = writeSites
	st.foreignWrites = foreign
	st.mutatedGlobals = mutated
	st.globalFns = fns
}

// readOnlyIfaceArgs maps curated standard-library interface methods (by types.Func.FullName on
// Origin) to the 0-based argument indices (excluding receiver) that the interface contract
// guarantees are neither mutated nor retained.
var readOnlyIfaceArgs = map[string][]bool{
	"(context.Context).Value": {true}, // key is only compared for equality; never mutated or retained
	"(io.Writer).Write":       {true}, // io.Writer contract: must not retain or modify the slice data
}

// readOnlyIfaceArg reports whether argument argIdx (0-based, excluding receiver) of interface
// invoke cc is guaranteed read-only and non-retained by a curated stdlib interface contract.
func readOnlyIfaceArg(cc *ssa.CallCommon, argIdx int) bool {
	if cc == nil || !cc.IsInvoke() || cc.Method == nil || argIdx < 0 {
		return false
	}
	ro := readOnlyIfaceArgs[cc.Method.Origin().FullName()]
	return argIdx < len(ro) && ro[argIdx]
}

// invokeWritesArg reports whether interface invoke cc may write memory reachable from cc.Args[i].
func (st *state) invokeWritesArg(cc *ssa.CallCommon, i int, targets []*ssa.Function, complete bool, imf *InterfaceMethodFact) bool {
	if readOnlyIfaceArg(cc, i) {
		return false
	}
	if complete && len(targets) > 0 {
		return slices.ContainsFunc(targets, func(t *ssa.Function) bool { return st.summary(t).writes(i + 1) })
	}
	if len(targets) > 0 && slices.ContainsFunc(targets, func(t *ssa.Function) bool { return st.summary(t).writes(i + 1) }) {
		return true
	}
	if imf != nil && i < len(imf.Writes) {
		return imf.Writes[i]
	}
	return true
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
		for v, n := range g.alias.Nodes() {
			glob, ok := v.(*ssa.Global)
			if !ok || n == nil || glob.Pkg != st.ssa.Pkg || st.mutatedGlobals[glob] || escaped[glob] {
				continue
			}
			region := g.region(n)
		scan:
			for c := range region {
				for _, e := range c.Data {
					// An event tied to a variable is the variable's own seed (it is "stored in"
					// itself), not something done with its memory.
					if e.global == nil && (e.kind == evEscape || e.kind == evReturn) && !g.formatsOnly(e, region) && !g.readOnlyIfaceOnly(e, region) {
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
		n := g.alias.Lookup(v)
		return n != nil && region[n]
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

// readOnlyIfaceOnly reports whether e is an interface invoke escape where every operand in region
// is passed exclusively to a curated read-only non-retaining stdlib interface argument (such as
// context.Context.Value's key or io.Writer.Write's byte slice).
func (g *graph) readOnlyIfaceOnly(e event, region map[*node]bool) bool {
	call, ok := e.instr.(ssa.CallInstruction)
	if !ok {
		return false
	}
	cc := call.Common()
	if !cc.IsInvoke() {
		return false
	}
	relevant := func(v ssa.Value) bool {
		n := g.alias.Lookup(v)
		return n != nil && region[n]
	}
	if relevant(cc.Value) {
		return false
	}
	matched := false
	for i, a := range cc.Args {
		if !relevant(a) {
			continue
		}
		if !readOnlyIfaceArg(cc, i) {
			return false
		}
		matched = true
	}
	return matched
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
	st.dropLockedElemWrites()
	st.dropLockedGlobalWrites()
	writes := st.globalWrites
	globals := make([]*ssa.Global, 0, len(writes))
	for g := range writes {
		globals = append(globals, g)
	}
	// Source order, not the order of token.Pos (comparePos): the message names the first write.
	sort.Slice(globals, func(i, j int) bool { return st.comparePos(globals[i].Pos(), globals[j].Pos()) < 0 })
	for _, g := range globals {
		ws := writes[g]
		if st.ix.Muted(g.Pos(), GlobalUse) {
			ws = ws[:1] // nothing is shown of the finding, and many writes may count for each of many variables
		}
		sort.Slice(ws, func(i, j int) bool { return st.comparePos(ws[i], ws[j]) < 0 })
		related := make([]analysis.RelatedInformation, 0, len(ws))
		for _, w := range ws {
			related = append(related, analysis.RelatedInformation{Pos: w, Message: "written here"})
		}
		st.reportRelated(g.Pos(), GlobalUse, fmt.Sprintf(
			"package variable %s is written outside init%s; guard it with //gosree:guarded_by or write it only during initialisation",
			g.Name(), st.at(ws[0])), related)
	}
	st.checkForeignWrites()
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

// heldAtInit returns what load, the load of a package variable or of a field of one, may yield, if it is made
// during initialisation: what is stored there by then. In var origDial = dialFunc, origDial never holds what a
// function that runs later stores in dialFunc. ok is false for any other load.
func (st *state) heldAtInit(load *ssa.UnOp) (vals []ssa.Value, ok bool) {
	g, fields := globalField(load.X)
	if g == nil || g.Pkg != st.ssa.Pkg {
		return nil, false
	}
	stores := st.initStores()
	if !st.initRun[load.Parent()] {
		return nil, false
	}
	for _, s := range stores[g] {
		if slices.Equal(s.fields, fields) {
			vals = append(vals, s.val)
		}
	}
	return vals, true
}

// initStore is a store to a package variable, or to a field of it, during initialisation.
type initStore struct {
	fields []int // as globalField has them
	val    ssa.Value
}

// initStores returns the stores to package variables that are made during initialisation, in the order of the
// functions they are in. It sets initRun.
func (st *state) initStores() map[*ssa.Global][]initStore {
	if st.initRun != nil {
		return st.storedAtInit
	}
	fns := sourceFuncs(st.ssa)
	st.initRun, st.storedAtInit = st.initFuncs(fns), map[*ssa.Global][]initStore{}
	if pkgInit := st.ssa.Pkg.Func("init"); pkgInit != nil && !slices.Contains(fns, pkgInit) {
		fns = append([]*ssa.Function{pkgInit}, fns...)
	}
	for _, fn := range fns {
		if !st.initRun[fn] {
			continue
		}
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			if s, ok := ins.(*ssa.Store); ok {
				if g, fields := globalField(s.Addr); g != nil {
					st.storedAtInit[g] = append(st.storedAtInit[g], initStore{fields, s.Val})
				}
			}
		})
	}
	return st.storedAtInit
}

// globalField returns the package variable that addr is the address of, or of a field of, and the fields that lead
// there, last one first. It returns nil if addr is something else.
func globalField(addr ssa.Value) (g *ssa.Global, fields []int) {
	for {
		switch x := addr.(type) {
		case *ssa.Global:
			return x, fields
		case *ssa.FieldAddr:
			fields = append(fields, x.Field)
			addr = x.X
		default:
			return nil, nil
		}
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
	if st.isImmutableSentinelPointer(g) {
		return true
	}
	if token.IsExported(g.Name()) && (g.Pkg.Pkg == nil || g.Pkg.Pkg.Name() != "main") {
		return false
	}
	// Asked last: it is the one question here that costs.
	return !st.globalEscapes(g)
}

// isImmutableSentinelPointer reports whether g has type *T where T is an unexported struct
// declared in this package whose fields are all unexported and shareable (so no mutable sub-object
// exists to escape or be mutated externally) and whose exported methods never write their receiver.
func (st *state) isImmutableSentinelPointer(g *ssa.Global) bool {
	v, ok := g.Object().(*types.Var)
	if !ok || v == nil {
		return false
	}
	ptr, ok := types.Unalias(v.Type()).(*types.Pointer)
	if !ok {
		return false
	}
	named, ok := types.Unalias(ptr.Elem()).(*types.Named)
	if !ok || named.Obj() == nil || named.Obj().Pkg() != st.pass.Pkg || named.Obj().Exported() {
		return false
	}
	stct, ok := named.Underlying().(*types.Struct)
	if !ok {
		return false
	}
	for f := range stct.Fields() {
		if f.Exported() || !st.cls.Shareable(f.Type()) {
			return false
		}
	}
	if st.ssa != nil && st.ssa.Pkg != nil && st.ssa.Pkg.Prog != nil {
		ms := st.ssa.Pkg.Prog.MethodSets.MethodSet(ptr)
		for i := range ms.Len() {
			mObj, ok := ms.At(i).Obj().(*types.Func)
			if !ok || !mObj.Exported() {
				continue
			}
			mFn := st.ssa.Pkg.Prog.FuncValue(mObj.Origin())
			if mFn == nil || st.summary(mFn).writes(0) {
				return false
			}
		}
	}
	return true
}

// validateFrozenGlobals checks package variables annotated //gosree:frozen. A package variable
// qualifies only when collectGlobalMutations found no writes outside package initialisation and
// no mutable escape. Violations are reported as SAFE006 and the variable is not marked frozen.
func (st *state) validateFrozenGlobals() {
	if len(st.ix.FrozenVars) == 0 || st.ssa == nil || st.ssa.Pkg == nil {
		return
	}
	var globals []*ssa.Global
	for _, mem := range st.ssa.Pkg.Members {
		g, ok := mem.(*ssa.Global)
		if !ok {
			continue
		}
		v, ok := g.Object().(*types.Var)
		if !ok || !st.ix.IsFrozenVar(v) {
			continue
		}
		globals = append(globals, g)
	}
	if len(globals) == 0 {
		return
	}
	sort.Slice(globals, func(i, j int) bool { return st.comparePos(globals[i].Pos(), globals[j].Pos()) < 0 })
	if st.frozenGlobals == nil {
		st.frozenGlobals = map[*ssa.Global]bool{}
	}
	for _, g := range globals {
		if len(st.globalWrites[g]) > 0 {
			// checkGlobals reports SAFE006 with all write positions.
			continue
		}
		if st.mutatedGlobals[g] || st.globalEscapes(g) {
			st.report(g.Pos(), GlobalUse, fmt.Sprintf(
				"//gosree:frozen package variable %s escapes mutably and cannot be frozen", g.Name()))
			continue
		}
		st.frozenGlobals[g] = true
	}
}

// isFrozenGlobal reports whether g is a verified //gosree:frozen package variable (in this package
// or imported via FrozenFact from another package).
func (st *state) isFrozenGlobal(g *ssa.Global) bool {
	if g == nil {
		return false
	}
	if st.ssa != nil && g.Pkg == st.ssa.Pkg {
		return st.frozenGlobals[g]
	}
	if obj, ok := g.Object().(*types.Var); ok && obj != nil {
		var f FrozenFact
		return st.pass.ImportObjectFact(obj.Origin(), &f) && f.Frozen
	}
	return false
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

func (st *state) globalMutArg(v ssa.Value) (*ssa.Global, bool) {
	if gs := st.globalMutArgs(v); len(gs) > 0 {
		return gs[0], true
	}
	return nil, false
}

// globalMutArgs is globalMutArg, and also has the variables after the first whose writes a directive accepts
// (writtenOrigins).
func (st *state) globalMutArgs(v ssa.Value) []*ssa.Global {
	if v == nil || st.cls.Shareable(v.Type()) {
		return nil
	}
	if u := unwrapPublishedArg(v); u != nil && st.cls.Shareable(u.Type()) {
		return nil
	}
	if _, guarded := st.slotOf(v); guarded {
		return nil
	}
	counts := func(g *ssa.Global) bool { return g.Pkg == st.ssa.Pkg && !st.cls.Shareable(g.Type()) }
	all, cut := ssautil.GlobalRootsNoElems(v, ssautil.OriginOptions{
		Budget: globalWalkBudget, Deep: true, Private: st.privateMemory(),
		Last: func(o ssautil.GlobalOrigin) bool { return counts(o.Global) && st.openOrigin(o) },
	})
	if len(all) == 0 && cut {
		st.reportGlobalCut(v)
	}
	return slices.DeleteFunc(all, func(g *ssa.Global) bool { return !counts(g) })
}

// writtenOrigins returns the package variables that a write to addr counts for, or, if deep, one to memory reached from
// it. It may lead to more than one: pick returns over[k] or def. They are looked at up to the first whose writes are
// reported, which is enough to see the race. Those before it have a directive that accepts their writes, and need it.
func (st *state) writtenOrigins(addr ssa.Value, deep bool) []ssautil.GlobalOrigin {
	r := remember(&st.origins, writtenAt{addr, deep}, func() (r originsOf) {
		r.all, r.cut = st.originsUpTo(addr, deep, st.openOrigin)
		return r
	})
	if len(r.all) == 0 && r.cut {
		st.reportGlobalCut(addr)
	}
	return r.all
}

type writtenAt struct {
	addr ssa.Value
	deep bool
}

// originsOf is what a walk back to package variables found.
type originsOf struct {
	all []ssautil.GlobalOrigin
	cut bool
}

func (st *state) originsUpTo(addr ssa.Value, deep bool, last func(ssautil.GlobalOrigin) bool) ([]ssautil.GlobalOrigin, bool) {
	return ssautil.GlobalOriginsOf(addr, ssautil.OriginOptions{
		Budget: globalWalkBudget, Deep: deep, ReturnsGlobal: st.returnsGlobal, MayHold: st.mayHold, Private: st.privateMemory(), Last: last,
	})
}

// openOrigin reports whether no directive guards the package variable o or accepts writes to it.
func (st *state) openOrigin(o ssautil.GlobalOrigin) bool {
	g := o.Global
	if g == nil {
		return true
	}
	open, ok := st.openGlobals[g]
	if ok {
		return open
	}
	if g.Pkg != st.ssa.Pkg {
		f := st.globalVarFact(g)
		open = !f.Guarded && !f.Unsafe
	} else if v, ok := g.Object().(*types.Var); ok {
		open = st.ix.Guarded[v] == nil && !st.ix.Muted(v.Pos(), GlobalUse)
	}
	if st.openGlobals == nil {
		st.openGlobals = map[*ssa.Global]bool{}
	}
	st.openGlobals[g] = open
	return open
}

// globalRoot follows field, index, slice, phi, local cell store, and getter call steps back to a
// package variable. The walk goes into the functions it meets calls to, so it has a budget
// (globalWalkBudget values). A walk that spends it has not shown that v is no package variable, and
// is reported (GlobalCut) where v is computed: with the budget of 64 values this had, it stopped
// thousands of times on one service and each time read as "not a package variable".
func (st *state) globalRoot(v ssa.Value) (*ssa.Global, bool) {
	o, ok := st.globalOrigin(v)
	return o.Global, ok && o.Global != nil
}

// globalOrigin is globalRoot, and also ends at a function of another package that returns memory of
// a package variable there (FuncFact.GlobalResult).
func (st *state) globalOrigin(v ssa.Value) (ssautil.GlobalOrigin, bool) {
	// Not what writtenOrigins found: that leaves memory out that is known to be private.
	r := remember(&st.origin, v, func() (r originsOf) {
		g, ok, cut := ssautil.GlobalOriginOf(v, globalWalkBudget, st.returnsGlobal, st.mayHold)
		if ok {
			r.all = []ssautil.GlobalOrigin{g}
		}
		r.cut = cut
		return r
	})
	if len(r.all) > 0 {
		return r.all[0], true
	}
	if r.cut {
		st.reportGlobalCut(v)
	}
	return ssautil.GlobalOrigin{}, false
}

func (st *state) reportGlobalCut(v ssa.Value) {
	pos := v.Pos()
	if ins, isIns := v.(ssa.Instruction); isIns {
		pos = posOf(ins, ins)
	}
	st.report(pos, GlobalCut, fmt.Sprintf(
		"whether the value used here comes from a package variable could not be followed to the end (more than %d values lead to it), so writes and hand-overs of a package variable through it are not checked",
		globalWalkBudget))
}

// globalWalkBudget is the number of values one walk back to a package variable may visit. It is a
// variable so a test can lower it.
var globalWalkBudget = ssautil.DefaultGlobalWalkBudget

// paramRootIndex is the index of the parameter of callee that v is, or is memory reached from, or
// -1.
func paramRootIndex(v ssa.Value, callee *ssa.Function) int {
	return ssautil.ParamRootIndex(v, callee)
}
