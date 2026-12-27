package ownership

import (
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/types/typeutil"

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
//   - and what a subtest starts is not carried over to what follows it.
//
// A program with subcommands calls them through a function value: a field of a type of its own, or a table. In
// package main such a function counts as called wherever the package calls a function value of its type (keptFuncs).

// quietFuncs are the functions that only run while nothing else does, each up to its own first start.
type quietFuncs struct {
	st     *state
	quiet  map[*ssa.Function]bool
	starts map[*ssa.Function]bool // the function may start a goroutine, itself or through one it calls
}

// at reports whether ins, in fn, runs before this package has started anything.
func (q *quietFuncs) at(fn *ssa.Function, ins ssa.Instruction) bool {
	return q.quiet[fn] && !q.startedBefore(fn, ins)
}

// useSite is a place where a function is called or handed to something that calls it.
type useSite struct {
	fn  *ssa.Function
	ins ssa.Instruction
}

// funcUse is what an instruction does with a function value among its operands.
type funcUse uint8

const (
	useRuns    funcUse = iota // runs it before going on, or at the return of the function (defer)
	useStarts                 // may run it on another goroutine
	useUnknown                // keeps it, or hands it to something unknown
)

func (st *state) quietFuncs(fns []*ssa.Function) *quietFuncs {
	q := &quietFuncs{st: st, quiet: map[*ssa.Function]bool{}, starts: map[*ssa.Function]bool{}}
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
					sites[f] = append(sites[f], useSite{fn, ins})
				case useStarts:
					started[f] = true
				default:
					unknown[f] = true
				}
			}
		})
	}
	for f, uses := range st.keptFuncs(fns) {
		delete(unknown, f)
		sites[f] = append(sites[f], uses...)
	}
	// What a function starts, its callers start. A subtest is waited for.
	for changed := true; changed; {
		changed = false
		for f, uses := range sites {
			if !q.starts[f] {
				continue
			}
			for _, u := range uses {
				if !q.starts[u.fn] && !isTestingCall(u.ins, "Run") {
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
				if !q.at(u.fn, u.ins) {
					q.quiet[fn] = false
					changed = true
					break
				}
			}
		}
	}
	return q
}

// keptFuncs returns, for the functions of package main that are only called or kept in memory of types
// of this package, the calls that may be of them: all calls of a function value of that type. There are none if such
// a value may leave the package or be started on a goroutine.
func (st *state) keptFuncs(fns []*ssa.Function) map[*ssa.Function][]useSite {
	if st.ssa.Pkg.Pkg.Name() != "main" {
		return nil
	}
	type kind struct {
		calls []useSite
		away  bool
	}
	kept := map[*ssa.Function]*kind{}
	away := map[*ssa.Function]bool{}
	var kinds typeutil.Map // of *kind, by signature
	kindOf := func(v ssa.Value) *kind {
		sig, ok := v.Type().Underlying().(*types.Signature)
		if !ok {
			return nil
		}
		k, _ := kinds.At(sig).(*kind)
		if k == nil {
			k = &kind{}
			kinds.Set(sig, k)
		}
		return k
	}
	scan := fns
	if init := st.ssa.Pkg.Func("init"); init != nil {
		scan = append(slices.Clone(fns), init) // var commands = []command{{"serve", serve}}
	}
	var opBuf [8]*ssa.Value
	for _, fn := range scan {
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			for _, op := range ins.Operands(opBuf[:0]) {
				if *op == nil {
					continue
				}
				v := *op
				k := kindOf(v)
				if k == nil {
					continue
				}
				f := funcOf(v)
				if _, isConst := v.(*ssa.Const); isConst {
					continue
				}
				switch x := ins.(type) {
				case *ssa.DebugRef, *ssa.MakeClosure, *ssa.ChangeType, *ssa.Phi, *ssa.BinOp, *ssa.Return:
					continue
				case *ssa.Store:
					if x.Val == v && st.keepsOwn(x.Addr) {
						if f != nil {
							kept[f] = k
						}
						continue
					}
				case *ssa.MapUpdate:
					if x.Value == v && st.keepsOwn(x.Map) {
						if f != nil {
							kept[f] = k
						}
						continue
					}
				case *ssa.Call, *ssa.Defer:
					cc := x.(ssa.CallInstruction).Common()
					if !cc.IsInvoke() && cc.Value == v && !usedAsArg(ins, v, -1) {
						if f == nil {
							k.calls = append(k.calls, useSite{fn, ins})
						}
						continue
					}
					if callee := cc.StaticCallee(); callee != nil && callee.Pkg == st.ssa.Pkg && len(callee.Blocks) > 0 {
						if f != nil {
							kept[f] = k
						}
						continue // as a parameter it is followed like any value of the type
					}
				}
				if f != nil {
					away[f] = true
				} else {
					k.away = true
				}
			}
		})
	}
	out := map[*ssa.Function][]useSite{}
	for f, k := range kept {
		if !k.away && !away[f] && len(k.calls) > 0 {
			out[f] = k.calls
		}
	}
	return out
}

// keepsOwn reports whether addr, or the map addr, is memory that only this package looks into: a variable, or a part
// of a type declared here.
func (st *state) keepsOwn(addr ssa.Value) bool {
	for {
		switch x := addr.(type) {
		case *ssa.Alloc, *ssa.FreeVar, *ssa.MakeMap:
			return true
		case *ssa.Global:
			return x.Pkg == st.ssa.Pkg
		case *ssa.FieldAddr:
			ptr, ok := x.X.Type().Underlying().(*types.Pointer)
			if !ok {
				return false
			}
			n, ok := types.Unalias(ptr.Elem()).(*types.Named)
			return ok && n.Obj().Pkg() == st.pass.Pkg
		case *ssa.IndexAddr:
			addr = x.X
		case *ssa.UnOp:
			addr = x.X
		default:
			return false
		}
	}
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
	return ok && !sp.Repeated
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
			return true
		}
	}
	return false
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
