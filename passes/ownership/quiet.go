package ownership

import (
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/kinds"
	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// The code that runs while the program, or the test, has started no goroutine of its own: the start of
// main and the functions called from there only, and a test up to its first go statement or Parallel.
//
// It is about goroutines this package starts. One that a function of another package starts for itself is
// not seen, so a write after such a call counts as quiet. That is meant: main calls signal.Notify, and a
// test httptest.NewServer, before they set a variable of another package.
//
// Tests are given more. The testing package runs one test at a time unless it calls Parallel, a write in
// a test is mostly undone by a defer or a Cleanup, and tables of functions are common. So in a test file
//   - a function runs on the test's goroutine unless it is seen to be started on another one,
//   - a deferred function and one given to Cleanup count as run where they are handed over,
//   - and what a subtest starts is not carried over to what follows it. For one that a helper of the package gives
//     to t.Run it is, where a goroutine it starts may use the variable (leftRunning).

// quietFuncs are the functions that only run while nothing else does, each up to its own first start.
type quietFuncs struct {
	st     *state
	quiet  map[*ssa.Function]bool
	starts map[*ssa.Function]bool // the function may start a goroutine, itself or through one it calls
	// carried: a call of a helper (waitedFor) counts as a start.
	carried bool
	helped  []*ssa.Function // the subtests that helpers run, and the helpers
	waited  map[waitedParam]waitedRuns
}

// waitedParam is an argument of a function that waitedFor was asked about, and waitedRuns the answer.
type waitedParam struct {
	fn *ssa.Function
	i  int
}

type waitedRuns struct {
	runs []useSite
	ok   bool
}

// at reports whether ins, in fn, runs before this package has started anything.
func (q *quietFuncs) at(fn *ssa.Function, ins ssa.Instruction) bool {
	return q.quiet[fn] && !q.startedBefore(fn, ins)
}

// useSite is a place where a function is called or handed to something that calls it.
type useSite struct {
	fn  *ssa.Function
	ins ssa.Instruction
	// helper: the function called there runs it at one of within, or hands it on there (waitedFor), and that is what
	// makes the use harmless.
	helper bool
	within []useSite
	// handsOn: ins gives the function to a helper, whose own uses are in the same list.
	handsOn bool
}

// startsWhat reports whether the one that makes the use u has started what the function used starts. A subtest
// is waited for.
func (q *quietFuncs) startsWhat(u useSite) bool {
	switch {
	case u.handsOn:
		return false
	case u.helper:
		return q.carried || slices.ContainsFunc(u.within, q.startsWhat)
	}
	return !isTestingCall(u.ins, "Run")
}

// funcUse is what an instruction does with a function value among its operands.
type funcUse uint8

const (
	useRuns    funcUse = iota // runs it before going on, or at the return of the function (defer)
	useStarts                 // may run it on another goroutine
	useUnknown                // keeps it, or hands it to something unknown
)

func (st *state) quietFuncs(fns []*ssa.Function, carried bool) *quietFuncs {
	q := &quietFuncs{st: st, quiet: map[*ssa.Function]bool{}, starts: map[*ssa.Function]bool{}, carried: carried,
		waited: map[waitedParam]waitedRuns{}}
	sites := map[*ssa.Function][]useSite{}
	started := map[*ssa.Function]bool{}
	unknown := map[*ssa.Function]bool{}
	initOnly := st.initFuncs(fns)
	var opBuf [8]*ssa.Value
	for _, fn := range fns {
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			if q.startsItself(fn, ins) {
				q.starts[fn] = true
			}
			switch ins.(type) {
			case *ssa.MakeClosure, *ssa.ChangeType, *ssa.DebugRef:
				return // the value is followed to its uses
			}
			for _, op := range ins.Operands(opBuf[:0]) {
				f := funcOf(*op)
				if f == nil {
					continue
				}
				switch q.use(ins, *op) {
				case useRuns:
					sites[f] = append(sites[f], useSite{fn: fn, ins: ins})
				case useStarts:
					if runs, ok := q.waitedFor(ins, *op); ok {
						sites[f] = append(sites[f], useSite{fn: fn, ins: ins, helper: true, within: runs})
						q.helped = append(q.helped, f, ins.(*ssa.Call).Call.StaticCallee())
						continue
					}
					started[f] = true
				default:
					unknown[f] = true
				}
			}
		})
	}
	// What a function starts, its callers start.
	for changed := true; changed; {
		changed = false
		for f, uses := range sites {
			if !q.starts[f] {
				continue
			}
			for _, u := range uses {
				if !q.starts[u.fn] && q.startsWhat(u) {
					q.starts[u.fn] = true
					changed = true
				}
			}
		}
	}
	// Start from every function that may be quiet and take out those with a use that is not, until
	// nothing changes: functions that call each other are then quiet together or not at all.
	for _, fn := range fns {
		switch {
		case initOnly[fn], fn.Name() == "main" && fn.Parent() == nil && fn.Signature.Recv() == nil && fn.Pkg.Pkg.Name() == "main":
			q.quiet[fn] = true
		case started[fn]:
		case q.inTest(fn):
			q.quiet[fn] = !servesHTTP(fn)
		default:
			q.quiet[fn] = !unknown[fn] && len(sites[fn]) > 0
		}
	}
	for changed := true; changed; {
		changed = false
		for fn, uses := range sites {
			if !q.quiet[fn] {
				continue
			}
			for _, u := range uses {
				if !q.at(u.fn, u.ins) || slices.ContainsFunc(u.within, func(r useSite) bool { return q.startedBefore(r.fn, r.ins) }) {
					q.quiet[fn] = false
					changed = true
					break
				}
			}
		}
	}
	return q
}

// servesHTTP reports whether fn has the parameters of an HTTP handler, which a test server runs on
// goroutines of its own.
func servesHTTP(fn *ssa.Function) bool {
	params := fn.Signature.Params()
	return params.Len() == 2 && kinds.QualifiedName(params.At(0).Type()) == "net/http.ResponseWriter"
}

// funcOf returns the function that v is, or is a closure of.
func funcOf(v ssa.Value) *ssa.Function {
	for {
		switch x := v.(type) {
		case *ssa.Function:
			return x
		case *ssa.MakeClosure:
			f, _ := x.Fn.(*ssa.Function)
			return f
		case *ssa.ChangeType:
			v = x.X
		default:
			return nil
		}
	}
}

// waitedFor returns where a function of this package that ins calls with v, a function, runs v, if all it does
// with it is to call it and to give it to the testing package to run:
//
//	func each(t *testing.T, f func(*testing.T)) { t.Run("x", f) }
//
// The places where such a function hands v on to another one are among runs, since what is started before them runs
// beside v too. ok is false if it may do something else with v, or if ins calls something else.
func (q *quietFuncs) waitedFor(ins ssa.Instruction, v ssa.Value) (runs []useSite, ok bool) {
	c, isCall := ins.(*ssa.Call)
	if !isCall || !usedAsArg(ins, v, -1) || !q.inTest(ins.Parent()) {
		return nil, false
	}
	// What a helper does with a parameter is the same for each test that calls it.
	if callee := c.Call.StaticCallee(); callee != nil {
		var at waitedParam
		n := 0
		for i, a := range c.Call.Args {
			if a == v {
				at, n = waitedParam{callee, i}, n+1
			}
		}
		if w, known := q.waited[at]; known && n == 1 {
			return w.runs, w.ok
		} else if n == 1 {
			defer func() { q.waited[at] = waitedRuns{runs, ok} }()
		}
	}
	seen := map[ssa.Value]bool{}
	// used follows v to where it is run. passed does for what a call passes v as.
	var used func(v ssa.Value) bool
	passed := func(c *ssa.Call, v ssa.Value) bool {
		callee := c.Call.StaticCallee()
		if callee == nil || callee.Pkg != q.st.ssa.Pkg || len(callee.Blocks) == 0 {
			return false
		}
		for i, a := range c.Call.Args {
			if a == v && (i >= len(callee.Params) || !used(callee.Params[i])) {
				return false
			}
		}
		return true
	}
	used = func(v ssa.Value) bool {
		if seen[v] {
			return true
		}
		seen[v] = true
		if v.Referrers() == nil {
			return false
		}
		for _, ref := range *v.Referrers() {
			switch x := ref.(type) {
			case *ssa.DebugRef:
			case *ssa.ChangeType:
				if !used(x) {
					return false
				}
			case *ssa.UnOp:
				if x.Op != token.MUL || !used(x) {
					return false
				}
			case *ssa.Store: // to the variable of a parameter that a literal captures
				if cell, ok := x.Addr.(*ssa.Alloc); x.Addr != v && (!ok || !used(cell)) {
					return false
				}
			case *ssa.MakeClosure:
				lit := x.Fn.(*ssa.Function)
				for j, b := range x.Bindings {
					if b == v && !used(lit.FreeVars[j]) {
						return false
					}
				}
				// The literal has to be run here too, for what it runs to be.
				if !used(x) {
					return false
				}
			case *ssa.Call:
				called := x.Call.Value == v && !x.Call.IsInvoke() && !usedAsArg(x, v, -1)
				if called || isTestingCall(x, "Run", "Cleanup", "Fuzz") {
					runs = append(runs, useSite{fn: x.Parent(), ins: x})
				} else if !passed(x, v) {
					return false
				} else {
					runs = append(runs, useSite{fn: x.Parent(), ins: x, handsOn: true})
				}
			case *ssa.Defer:
				if x.Call.Value != v || x.Call.IsInvoke() || usedAsArg(x, v, -1) {
					return false
				}
				runs = append(runs, useSite{fn: x.Parent(), ins: x})
			default:
				return false
			}
		}
		return true
	}
	if !passed(c, v) {
		return nil, false
	}
	return runs, true
}

func (q *quietFuncs) use(ins ssa.Instruction, v ssa.Value) funcUse {
	c, ok := ins.(ssa.CallInstruction)
	if !ok {
		return useUnknown
	}
	if _, isGo := ins.(*ssa.Go); isGo {
		return useStarts
	}
	cc := c.Common()
	if cc.IsInvoke() {
		return useUnknown
	}
	if cc.Value == v && !usedAsArg(ins, v, -1) {
		return useRuns
	}
	if isTestingCall(ins, "Run", "Cleanup", "Fuzz") {
		return useRuns
	}
	if _, isSpawn := q.st.spawnOf(ins.Parent(), ins); isSpawn {
		return useStarts
	}
	callee := cc.StaticCallee()
	if callee == nil {
		return useUnknown
	}
	sum := q.st.summary(callee)
	for i, a := range cc.Args {
		if a != v {
			continue
		}
		if sum.spawns(i) && !sum.pessimistic {
			return useStarts
		}
		if !sum.syncCalls(i) {
			return useUnknown
		}
	}
	return useRuns
}

// startsItself reports whether ins starts a goroutine that runs code of this package, or makes the
// test it is in run beside others. Registering an HTTP handler starts nothing yet.
func (q *quietFuncs) startsItself(fn *ssa.Function, ins ssa.Instruction) bool {
	switch ins.(type) {
	case *ssa.Go:
		return true
	case *ssa.Call:
	default:
		return false
	}
	if isTestingCall(ins, "Parallel") {
		return true
	}
	if isTestingCall(ins) {
		return false
	}
	if sp, ok := q.st.spawnOf(fn, ins); ok {
		return !sp.Repeated && !strings.HasPrefix(sp.via, "runtime.")
	}
	sp, ok := spawnOfWithState(q.st, ins, nil)
	if !ok || sp.Repeated {
		return false
	}
	_, waited := q.waitedFor(ins, sp.fn)
	return !waited || q.carried
}

// startedBefore reports whether an instruction that may run before ins, in fn, starts something. A
// deferred call runs after all of fn, except in a test (see above).
func (q *quietFuncs) startedBefore(fn *ssa.Function, ins ssa.Instruction) bool {
	if !q.starts[fn] {
		return false
	}
	if _, isDefer := ins.(*ssa.Defer); isDefer && !q.inTest(fn) {
		return true
	}
	first := ins.Block()
	seen := map[*ssa.BasicBlock]bool{}
	queue := []*ssa.BasicBlock{first}
	for _, i := range first.Instrs {
		if i == ins {
			break
		}
		if q.starter(fn, i) {
			return true
		}
	}
	for len(queue) > 0 {
		b := queue[0]
		queue = queue[1:]
		for _, p := range b.Preds {
			if seen[p] {
				continue
			}
			seen[p] = true
			queue = append(queue, p)
			for _, i := range p.Instrs {
				if q.starter(fn, i) {
					return true
				}
			}
		}
	}
	return false
}

// starter reports whether ins starts something, itself or by running a function of this package that
// does.
func (q *quietFuncs) starter(fn *ssa.Function, ins ssa.Instruction) bool {
	if q.startsItself(fn, ins) {
		return true
	}
	c, ok := ins.(*ssa.Call)
	if !ok || isTestingCall(ins, "Run") {
		return false
	}
	var opBuf [8]*ssa.Value
	for _, op := range c.Operands(opBuf[:0]) {
		if f := funcOf(*op); f != nil && q.starts[f] {
			runs, helper := q.waitedFor(ins, *op)
			if q.startsWhat(useSite{fn: fn, ins: ins, helper: helper, within: runs}) {
				return true
			}
		}
	}
	return false
}

// leftRunning reports whether a goroutine that a subtest started may use the package variable o after the subtest,
// for the subtests that helpers of this package run. A goroutine that is not known to leave o alone counts.
func (q *quietFuncs) leftRunning(o ssautil.GlobalOrigin) bool {
	var of *types.Package
	if o.Global != nil {
		of = o.Global.Pkg.Pkg
	} else {
		of = o.Getter.Pkg.Pkg
	}
	var tests, left funcQueue
	for _, f := range q.helped {
		tests.add(f)
	}
	var opBuf [8]*ssa.Value
	for fn := tests.next(); fn != nil; fn = tests.next() {
		unknown := false
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			for _, op := range ins.Operands(opBuf[:0]) {
				if f := funcOf(*op); f != nil {
					tests.add(f)
				}
			}
			if !q.startsItself(fn, ins) || isTestingCall(ins, "Parallel") {
				return // the test that started a parallel subtest is over when that goes on
			}
			run, args := ssa.Value(nil), []ssa.Value(nil)
			if g, ok := ins.(*ssa.Go); ok {
				run, args = g.Call.Value, g.Call.Args
				unknown = unknown || g.Call.IsInvoke()
			} else if sp, ok := q.st.spawnOf(fn, ins); ok {
				run = sp.fn
			}
			f := funcOf(run)
			if mc, ok := run.(*ssa.MakeClosure); ok {
				args = append(slices.Clone(args), mc.Bindings...)
			}
			if f == nil || slices.ContainsFunc(args, q.mayLeadToGlobal) {
				unknown = true
				return
			}
			left.add(f)
		})
		if unknown {
			return true
		}
	}
	for fn := left.next(); fn != nil; fn = left.next() {
		if len(fn.Blocks) == 0 {
			if fn.Pkg == nil || fn.Pkg.Pkg == of || imports(fn.Pkg.Pkg, of, map[*types.Package]bool{}) {
				return true
			}
			continue
		}
		uses := false
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			for _, op := range ins.Operands(opBuf[:0]) {
				if g, ok := (*op).(*ssa.Global); ok && g == o.Global {
					uses = true
				} else if f := funcOf(*op); f != nil {
					left.add(f)
				}
			}
			if c, ok := ins.(ssa.CallInstruction); ok && funcOf(c.Common().Value) == nil {
				if _, isBuiltin := c.Common().Value.(*ssa.Builtin); !isBuiltin {
					uses = true
				}
			}
		})
		if uses {
			return true
		}
	}
	return false
}

// mayLeadToGlobal reports whether v, which a goroutine is given, may be memory of a package variable.
func (q *quietFuncs) mayLeadToGlobal(v ssa.Value) bool {
	t := v.Type()
	if a, ok := v.(*ssa.Alloc); ok { // a captured variable
		t = a.Type().(*types.Pointer).Elem()
	}
	if q.st.cls.Shareable(t) {
		return false
	}
	if p, ok := t.Underlying().(*types.Pointer); ok {
		t = p.Elem()
	}
	return !strings.HasPrefix(kinds.QualifiedName(t), "testing.")
}

// funcQueue hands out each function that is added once.
type funcQueue struct {
	seen map[*ssa.Function]bool
	todo []*ssa.Function
}

func (fq *funcQueue) add(fn *ssa.Function) {
	if fq.seen[fn] {
		return
	}
	if fq.seen == nil {
		fq.seen = map[*ssa.Function]bool{}
	}
	fq.seen[fn] = true
	fq.todo = append(fq.todo, fn)
}

func (fq *funcQueue) next() *ssa.Function {
	if len(fq.todo) == 0 {
		return nil
	}
	fn := fq.todo[len(fq.todo)-1]
	fq.todo = fq.todo[:len(fq.todo)-1]
	return fn
}

func (q *quietFuncs) inTest(fn *ssa.Function) bool {
	for fn.Parent() != nil {
		fn = fn.Parent()
	}
	return fn.Pos() != token.NoPos && strings.HasSuffix(q.st.pass.Fset.PositionFor(fn.Pos(), false).Filename, "_test.go")
}

// isTestingCall reports whether ins calls a method of the testing package with one of the names, or any
// function of it if there are none.
func isTestingCall(ins ssa.Instruction, names ...string) bool {
	c, ok := ins.(ssa.CallInstruction)
	if !ok {
		return false
	}
	var f *types.Func
	if cc := c.Common(); cc.IsInvoke() {
		f = cc.Method // testing.TB
	} else if callee := cc.StaticCallee(); callee != nil {
		f, _ = callee.Object().(*types.Func)
	}
	if f == nil || f.Pkg() == nil || f.Pkg().Path() != "testing" {
		return false
	}
	for _, n := range names {
		if f.Name() == n {
			return true
		}
	}
	return len(names) == 0
}
