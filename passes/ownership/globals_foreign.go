package ownership

import (
	"fmt"
	"go/token"
	"go/types"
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
// another package is not guessed at (foreignMutArg).
//
// A program that sets http.DefaultClient.Timeout or flag.Usage at the start of main, or in a test,
// writes it before anything can read it at the same time. Such writes are not reported (quiet.go).

// foreignWrite is a write to a variable of another package: ins, in fn.
type foreignWrite struct {
	origin ssautil.GlobalOrigin
	ins    ssa.Instruction
	fn     *ssa.Function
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

// foreignMutArg returns the variable of another package that argument v leads to, where the callee,
// whose summary is sum, writes v. It answers only for what the summary has seen:
//   - a callee without one is assumed to write all its arguments, and is left out;
//   - so are the variables of the standard library, which are handed around freely (os.Stdout,
//     rand.Reader, http.DefaultClient) and are safe to use so. A plain write to one is still seen;
//   - and memory that brings its own lock or atomics: the callee may well take it.
func (st *state) foreignMutArg(v ssa.Value, sum *summary) (ssautil.GlobalOrigin, bool) {
	if v == nil || sum.pessimistic || st.cls.Shareable(v.Type()) {
		return ssautil.GlobalOrigin{}, false
	}
	if u := unwrapPublishedArg(v); u != nil && st.cls.Shareable(u.Type()) {
		return ssautil.GlobalOrigin{}, false
	}
	if _, guarded := st.slotOf(v); guarded {
		return ssautil.GlobalOrigin{}, false
	}
	origin, ok := st.globalOrigin(v)
	if !ok {
		return ssautil.GlobalOrigin{}, false
	}
	t := v.Type()
	var pkg *ssa.Package
	if g := origin.Global; g != nil {
		pkg, t = g.Pkg, g.Type()
	} else {
		pkg = origin.Getter.Pkg
	}
	if pkg == nil || pkg == st.ssa.Pkg || isStdPath(pkg.Pkg.Path()) || st.cls.Shareable(t) {
		return ssautil.GlobalOrigin{}, false
	}
	if synchronises(t, map[types.Type]bool{}) || synchronises(v.Type(), map[types.Type]bool{}) {
		return ssautil.GlobalOrigin{}, false
	}
	return origin, true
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
	if o := fn.Origin(); o != nil {
		fn = o
	}
	obj, ok := fn.Object().(*types.Func)
	if !ok || obj.Pkg() == nil || obj.Pkg() == st.pass.Pkg || fn.Pkg == nil {
		return false
	}
	var f FuncFact
	return st.pass.ImportObjectFact(obj.Origin(), &f) && k < len(f.GlobalResult) && f.GlobalResult[k]
}

// globalResults is FuncFact.GlobalResult of fn, or nil if no result is memory of a package variable.
func (st *state) globalResults(fn *ssa.Function) []bool {
	var out []bool
	for _, b := range fn.Blocks {
		if len(b.Instrs) == 0 {
			continue
		}
		ret, ok := b.Instrs[len(b.Instrs)-1].(*ssa.Return)
		if !ok {
			continue
		}
		for k, r := range ret.Results {
			if (k < len(out) && out[k]) || !st.returnsOpenGlobal(r) {
				continue
			}
			if out == nil {
				out = make([]bool, len(ret.Results))
			}
			out[k] = true
		}
	}
	return out
}

// returnsOpenGlobal reports whether v is memory of a package variable that is not guarded and whose
// writes no //gosree:unsafe accepts.
func (st *state) returnsOpenGlobal(v ssa.Value) bool {
	if st.cls.Shareable(v.Type()) {
		return false
	}
	if _, guarded := st.slotOf(v); guarded {
		return false
	}
	// Not globalOrigin: a walk that is cut here is one of a return, not of a write.
	o, ok, _ := ssautil.GlobalOriginOf(v, globalWalkBudget, st.returnsGlobal)
	if !ok || o.Global == nil {
		return ok
	}
	if o.Global.Pkg != st.ssa.Pkg {
		f := st.globalVarFact(o.Global)
		return !f.Guarded && !f.Unsafe
	}
	gv, ok := o.Global.Object().(*types.Var)
	return ok && st.ix.Guarded[gv] == nil && !st.ix.Mute(gv.Pos(), GlobalUse)
}
