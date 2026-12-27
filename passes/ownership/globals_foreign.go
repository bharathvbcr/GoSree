package ownership

import (
	"fmt"
	"go/token"
	"go/types"
	"slices"
	"sort"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// SAFE006 for the package variables of other packages. The package that declares a variable is
// analysed without the ones that import it, so a write from an importer is seen in the importer only
// and is reported there, where it is written.
//
// The importer knows less than the owner, so it reports less. A write is a store, a map update or a
// builtin that writes, through the variable itself or through what an imported function returns of
// one (FuncFact.GlobalResult), or a call that hands the variable to a function known to write it.
// What an interface method, an unknown function or the standard library does with a variable of
// another package is not guessed at (storedArg).
//
// A program that sets http.DefaultClient.Timeout or flag.Usage at the start of main, or in a test,
// writes it before anything can read it at the same time. Such writes are not reported (quiet.go).

// foreignWrite is a write to a variable of another package: ins, in fn.
type foreignWrite struct {
	origin ssautil.GlobalOrigin
	ins    ssa.Instruction
	fn     *ssa.Function
	addr   ssa.Value // what is written, or the argument of the call that writes it
}

// name is the variable as the importer writes it, or the function that returned it.
func (w foreignWrite) name() string {
	if g := w.origin.Global; g != nil {
		return g.Pkg.Pkg.Name() + "." + g.Name()
	}
	f := w.origin.Getter
	if recv := f.Signature.Recv(); recv != nil {
		return "returned by " + types.TypeString(recv.Type(), (*types.Package).Name) + "." + f.Name()
	}
	return "returned by " + f.Pkg.Pkg.Name() + "." + f.Name()
}

func (st *state) checkForeignWrites() {
	if len(st.foreignWrites) == 0 {
		return
	}
	quiet := st.quietFuncs(st.globalFns)
	type finding struct {
		pos  token.Pos
		name string
	}
	var found []finding
	for _, w := range st.foreignWrites {
		if g := w.origin.Global; g != nil {
			if f := st.globalVarFact(g); f.Guarded || f.Unsafe {
				continue
			}
		}
		if quiet.at(w.fn, w.ins) {
			continue
		}
		if pos := posOf(w.ins, w.ins); pos.IsValid() {
			found = append(found, finding{pos, w.name()})
		}
	}
	sort.Slice(found, func(i, j int) bool {
		if c := st.comparePos(found[i].pos, found[j].pos); c != 0 {
			return c < 0
		}
		return found[i].name < found[j].name
	})
	// One statement may write a variable more than once.
	type line struct {
		file, name string
		line       int
	}
	seen := map[line]bool{}
	for _, f := range found {
		p := st.pass.Fset.PositionFor(f.pos, false)
		k := line{p.Filename, f.name, p.Line}
		if seen[k] {
			continue
		}
		seen[k] = true
		st.report(f.pos, GlobalUse, fmt.Sprintf(
			"package variable %s is written outside init; guard it with //gosree:guarded_by or write it only during initialisation",
			f.name))
	}
}

// growsInPlace reports whether an append to v writes elements that a longer slice still shows: v is
// s[:n] or s[i:n], which has room for what is appended wherever s is longer. An append to a whole
// slice writes only past its length.
func growsInPlace(v ssa.Value) bool {
	s, ok := v.(*ssa.Slice)
	return ok && s.High != nil && s.Max == nil
}

// storedArg returns the package variables (writtenOrigins) that argument v leads to, where callee stores to its parameter i.
// It is asked where globalMutArgs found none, or only some whose writes a directive accepts: for a variable of another package, and for one of this
// package behind a map lookup or one of several results. The summary's "may write" (summary.writes) is too
// much to go by there: it takes all that a parameter is ever joined with for one memory. So this answers
// only for a store that was seen (storesTo), and not for
//   - the variables of the standard library, which are handed around freely (os.Stdout, rand.Reader,
//     http.DefaultClient) and are safe to use so. A plain write to one is still seen;
//   - memory that brings its own lock or atomics: the callee may well take it.
func (st *state) storedArg(v ssa.Value, callee *ssa.Function, i int, use ssa.Instruction) []ssautil.GlobalOrigin {
	if v == nil || st.cls.Shareable(v.Type()) || !at(st.storesTo(callee), i) {
		return nil
	}
	if u := unwrapPublishedArg(v); u != nil && st.cls.Shareable(u.Type()) {
		return nil
	}
	if _, guarded := st.slotOf(v); guarded || synchronises(v.Type(), map[types.Type]bool{}) {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(st.writtenOrigins(v, use)), func(origin ssautil.GlobalOrigin) bool {
		t := v.Type()
		var pkg *ssa.Package
		if g := origin.Global; g != nil {
			pkg, t = g.Pkg, g.Type()
		} else {
			pkg = origin.Getter.Pkg
		}
		return pkg == nil || pkg != st.ssa.Pkg && isStdPath(pkg.Pkg.Path()) || st.cls.Shareable(t) ||
			synchronises(t, map[types.Type]bool{})
	})
}

func at(xs []bool, i int) bool { return i >= 0 && i < len(xs) && xs[i] }

// storesTo is FuncFact.Stores of fn: the parameters that a store in fn, or in a function it calls, goes to
// or to memory reached from by fields, elements and pointers. A recursive call adds nothing that is not
// found without it, except where the parameters change places.
func (st *state) storesTo(fn *ssa.Function) []bool {
	if o := fn.Origin(); o != nil {
		fn = o
	}
	if s, ok := st.stores[fn]; ok {
		return s
	}
	if st.stores == nil {
		st.stores = map[*ssa.Function][]bool{}
	}
	if len(fn.Blocks) == 0 {
		var f FuncFact
		if obj, ok := fn.Object().(*types.Func); ok && obj.Pkg() != nil && obj.Pkg() != st.pass.Pkg {
			st.pass.ImportObjectFact(obj.Origin(), &f)
		}
		st.stores[fn] = f.Stores
		return f.Stores
	}
	out := make([]bool, len(fn.Params))
	st.stores[fn] = out
	mark := func(addr ssa.Value) {
		if i := reachedParam(addr, fn); i >= 0 {
			if _, guarded := st.slotOf(addr); !guarded {
				out[i] = true
			}
		}
	}
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		if w, ok := writeOf(ins); ok {
			if !w.grows || growsInPlace(w.addr) {
				mark(w.addr)
			}
			return
		}
		c, ok := ins.(ssa.CallInstruction)
		if !ok || c.Common().IsInvoke() {
			return
		}
		callee := c.Common().StaticCallee()
		if callee == nil {
			return
		}
		for i, s := range st.storesTo(callee) {
			if s && i < len(c.Common().Args) {
				mark(c.Common().Args[i])
			}
		}
	})
	return out
}

// reachedParam returns the parameter of fn that v is or is memory reached from, or -1. A parameter held in
// a cell of its own, because its address is taken, is not itself what a store to the cell writes.
func reachedParam(v ssa.Value, fn *ssa.Function) int {
	for {
		switch x := v.(type) {
		case *ssa.Parameter:
			for i, p := range fn.Params {
				if p == x {
					return i
				}
			}
			return -1
		case *ssa.UnOp:
			if x.Op != token.MUL {
				return -1
			}
			v = x.X
		case *ssa.FieldAddr:
			v = x.X
		case *ssa.IndexAddr:
			v = x.X
		case *ssa.Lookup:
			v = x.X
		case *ssa.Slice:
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		default:
			return -1
		}
	}
}

// stdRoots are the first elements of the standard library's import paths. A module path need not have a
// dot, so its absence does not tell.
var stdRoots = func() map[string]bool {
	m := map[string]bool{}
	for r := range strings.FieldsSeq(`archive arena bufio builtin bytes cmp compress container context crypto database
		debug embed encoding errors expvar flag fmt go hash html image index internal io iter log maps math mime
		net os path plugin reflect regexp runtime slices sort strconv strings structs sync syscall testing text
		time unicode unique unsafe uuid vendor weak`) {
		m[r] = true
	}
	return m
}()

func isStdPath(path string) bool {
	root, _, _ := strings.Cut(path, "/")
	return stdRoots[root]
}

// synchronises reports whether memory of type t holds, or leads to, something of sync or sync/atomic.
func synchronises(t types.Type, seen map[types.Type]bool) bool {
	t = types.Unalias(t)
	if seen[t] {
		return false
	}
	seen[t] = true
	if n, ok := t.(*types.Named); ok {
		if p := n.Obj().Pkg(); p != nil && (p.Path() == "sync" || p.Path() == atomicPkg) {
			return true
		}
	}
	switch u := t.Underlying().(type) {
	case *types.Pointer:
		return synchronises(u.Elem(), seen)
	case *types.Slice:
		return synchronises(u.Elem(), seen)
	case *types.Array:
		return synchronises(u.Elem(), seen)
	case *types.Map:
		return synchronises(u.Elem(), seen)
	case *types.Struct:
		for f := range u.Fields() {
			if synchronises(f.Type(), seen) {
				return true
			}
		}
	}
	return false
}

// globalVarFact returns the directives on a variable of another package.
func (st *state) globalVarFact(g *ssa.Global) GlobalVarFact {
	var f GlobalVarFact
	if g.Pkg == st.ssa.Pkg {
		return f
	}
	if v, ok := g.Object().(*types.Var); ok {
		st.pass.ImportObjectFact(v, &f)
	}
	return f
}

// usesForeignGuarded reports whether fns name a variable of another package that is guarded, so that
// SAFE009 has something to check in a package without directives of its own.
func (st *state) usesForeignGuarded(fns []*ssa.Function) bool {
	asked := map[*ssa.Global]bool{}
	var opBuf [8]*ssa.Value
	for _, fn := range fns {
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				for _, op := range ins.Operands(opBuf[:0]) {
					g, ok := (*op).(*ssa.Global)
					if !ok || g.Pkg == st.ssa.Pkg || asked[g] {
						continue
					}
					asked[g] = true
					if st.globalVarFact(g).Guarded {
						return true
					}
				}
			}
		}
	}
	return false
}

// exportGlobalVarFacts exports the directives on this package's exported variables. An importer's write
// that a //gosree:unsafe accepts is not seen from here, so the hatch counts as used (safestale) by being
// exported.
func (st *state) exportGlobalVarFacts() {
	for _, m := range st.ssa.Pkg.Members {
		g, ok := m.(*ssa.Global)
		if !ok {
			continue
		}
		v, ok := g.Object().(*types.Var)
		if !ok || v.Pkg() != st.pass.Pkg || !v.Exported() {
			continue
		}
		f := GlobalVarFact{Unsafe: st.ix.Mute(v.Pos(), GlobalUse)}
		if mu := st.ix.Guarded[v]; mu != nil {
			f.Guarded, f.GuardName = true, mu.Name()
		}
		if f.Guarded || f.Unsafe {
			st.pass.ExportObjectFact(v, &f)
		}
	}
}

// returnsGlobal reports whether result k of fn, a function of another package, is memory of a
// package variable.
func (st *state) returnsGlobal(fn *ssa.Function, k int) bool {
	f := st.resultFact(fn)
	return f != nil && at(f.GlobalResult, k)
}

func (st *state) resultFact(fn *ssa.Function) *FuncFact {
	if o := fn.Origin(); o != nil {
		fn = o
	}
	obj, ok := fn.Object().(*types.Func)
	if !ok || obj.Pkg() == nil || obj.Pkg() == st.pass.Pkg || fn.Pkg == nil {
		return nil
	}
	var f FuncFact
	if !st.pass.ImportObjectFact(obj.Origin(), &f) {
		return nil
	}
	return &f
}

// returnsGlobalHere is returnsGlobal for one call, and for one field of the result (ssautil.OriginOptions.Returns).
func (st *state) returnsGlobalHere(fn *ssa.Function, k, field int, nonNil func(int) bool) (bool, []int) {
	f := st.resultFact(fn)
	if f == nil || !at(f.GlobalResult, k) {
		return false, nil
	}
	if field >= 0 && slices.Contains(f.OwnFields, ParamPair{k, field}) {
		return false, nil
	}
	var args []int
	for _, p := range f.GlobalIfNil {
		if p.A == k && nonNil(p.B) {
			args = append(args, p.B)
		}
	}
	return len(args) == 0, args
}

// globalResults is FuncFact.GlobalResult of fn, or nil if no result is memory of a package variable, with
// FuncFact.OwnFields and FuncFact.GlobalIfNil.
func (st *state) globalResults(fn *ssa.Function) (out []bool, own, ifNil []ParamPair) {
	var rets []*ssa.Return
	for _, b := range fn.Blocks {
		if len(b.Instrs) == 0 {
			continue
		}
		if ret, ok := b.Instrs[len(b.Instrs)-1].(*ssa.Return); ok {
			rets = append(rets, ret)
		}
	}
	any := func(k int, o ssautil.OriginOptions) bool {
		return slices.ContainsFunc(rets, func(ret *ssa.Return) bool {
			return k < len(ret.Results) && st.returnsOpenGlobal(ret.Results[k], ret, o)
		})
	}
	n := fn.Signature.Results().Len()
	for k := range n {
		if !any(k, ssautil.OriginOptions{}) {
			continue
		}
		if out == nil {
			out = make([]bool, n)
		}
		out[k] = true
		if s, ok := fn.Signature.Results().At(k).Type().Underlying().(*types.Struct); ok {
			for f := range s.NumFields() {
				if !st.cls.Shareable(s.Field(f).Type()) && !any(k, ssautil.OriginOptions{Field: f + 1}) {
					own = append(own, ParamPair{k, f})
				}
			}
		}
		for i, p := range fn.Params {
			if ssautil.ComparedWithNil(p) && !any(k, ssautil.OriginOptions{NonNil: []*ssa.Parameter{p}}) {
				ifNil = append(ifNil, ParamPair{k, i})
			}
		}
	}
	return out, own, ifNil
}

// returnsOpenGlobal reports whether v, a result of ret, is memory of a package variable that is not guarded and
// whose writes no //gosree:unsafe accepts, as far as o asks.
func (st *state) returnsOpenGlobal(v ssa.Value, ret *ssa.Return, o ssautil.OriginOptions) bool {
	if st.cls.Shareable(v.Type()) || types.Identical(v.Type(), types.Universe.Lookup("error").Type()) {
		return false // an error that is a package variable is a sentinel, which nobody writes to
	}
	if _, guarded := st.slotOf(v); guarded {
		return false
	}
	// Not writtenOrigins: a walk that is cut here is one of a return, not of a write.
	o.Budget, o.Returns, o.Taken, o.Stores, o.At = globalWalkBudget, st.returnsGlobalHere, st.takenOut, st.mayStoreTo, ret
	all, cut := ssautil.GlobalOriginsOf(v, o)
	if cut && (o.Field > 0 || o.NonNil != nil) {
		return true // it is asked for a proof that there is none
	}
	open := false
	for _, o := range all {
		if st.openOrigin(o) {
			open = true
		} else if o.Global.Pkg == st.ssa.Pkg {
			st.ix.Mute(o.Global.Pos(), GlobalUse) // it is what keeps the writes of other packages from being reported
		}
	}
	return open
}
