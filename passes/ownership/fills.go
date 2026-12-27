package ownership

import (
	"go/types"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// fillsResult reports whether a function literal that fn calls where it is written puts memory of parameter i into
// something that fn returns, as in
//
//	func (c *Config) View() *View { v := &View{}; func() { v.Labels = c.Labels }(); return v }
//
// or fn hands the parameter to a function that does. The literal is looked at in place, so the parameter counts as
// linked to the result, and not as kept. For guarded memory that is not enough: what is returned leads to it.
func (st *state) fillsResult(fn *ssa.Function, i int) bool {
	fn = canonicalBodyFn(fn)
	if len(fn.Blocks) == 0 {
		obj := ssaFuncObj(fn)
		if obj == nil || obj.Pkg() == nil || obj.Pkg() == st.pass.Pkg {
			return false
		}
		var f FuncFact
		return st.pass.ImportObjectFact(obj, &f) && i < len(f.Proven) && f.Proven[i]&argFills != 0
	}
	fills, ok := st.fills[fn]
	if !ok {
		if st.fills == nil {
			st.fills = map[*ssa.Function][]bool{}
		}
		st.fills[fn] = nil // a function that calls itself fills nothing that is not found without the call
		fills = st.filledResults(fn)
		st.fills[fn] = fills
	}
	return at(fills, i)
}

func (st *state) filledResults(fn *ssa.Function) []bool {
	if results := fn.Signature.Results(); results.Len() == 0 || st.cls.Shareable(results) {
		return nil
	}
	type put struct{ into, what ssa.Value }
	var puts []put
	g := st.graphOf(fn)
	for _, lit := range g.inlinedFuncs {
		if g.inlineCallee[lit].isRange {
			continue
		}
		ssautil.ForEachInstr(lit, func(ins ssa.Instruction) {
			switch x := ins.(type) {
			case *ssa.Store:
				puts = append(puts, put{x.Addr, x.Val})
			case *ssa.MapUpdate:
				puts = append(puts, put{x.Map, x.Key}, put{x.Map, x.Value})
			}
		})
	}
	for _, f := range g.funcs() {
		ssautil.ForEachInstr(f, func(ins ssa.Instruction) {
			call, ok := ins.(*ssa.Call)
			if !ok || call.Call.StaticCallee() == nil || g.inlineSites[ins] != nil {
				return
			}
			for i, a := range call.Call.Args {
				if !st.cls.Shareable(a.Type()) && st.fillsResult(call.Call.StaticCallee(), i) {
					puts = append(puts, put{call, a})
				}
			}
		})
	}
	if len(puts) == 0 {
		return nil
	}
	returned := map[*node]bool{}
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		if ret, ok := ins.(*ssa.Return); ok {
			for _, r := range ret.Results {
				if !st.cls.Shareable(r.Type()) {
					addReached(g.val(r), returned)
				}
			}
		}
	})
	out := make([]bool, len(fn.Params))
	for i, p := range fn.Params {
		if st.cls.Shareable(p.Type()) {
			continue
		}
		of := map[*node]bool{}
		addReached(g.val(p), of)
		for _, put := range puts {
			if st.cls.Shareable(put.what.Type()) || st.isCopy(put.what) {
				continue
			}
			into, what := g.val(put.into), g.val(put.what)
			if into != nil && what != nil && returned[into.Find()] && of[what.Find()] {
				out[i] = true
				break
			}
		}
	}
	return out
}

// isCopy reports whether v is a new slice or map with copies of elements that lead to no memory: slices.Clone(x), or
// append to a slice without room for more.
func (st *state) isCopy(v ssa.Value) bool {
	call, ok := v.(*ssa.Call)
	if !ok {
		return false
	}
	switch t := v.Type().Underlying().(type) {
	case *types.Slice:
		if !st.cls.Shareable(t.Elem()) {
			return false
		}
	case *types.Map:
		if !st.cls.Shareable(t.Key()) || !st.cls.Shareable(t.Elem()) {
			return false
		}
	default:
		return false
	}
	if b, ok := call.Call.Value.(*ssa.Builtin); ok {
		to := call.Call.Args[0]
		c, isConst := to.(*ssa.Const)
		return b.Name() == "append" && (isConst && c.IsNil() || hasNoCapacity(to))
	}
	obj := ssaFuncObj(call.Call.StaticCallee())
	if obj == nil {
		return false
	}
	switch obj.FullName() {
	case "slices.Clone", "maps.Clone", "bytes.Clone":
		return true
	}
	return false
}

// addReached adds n, and all that is reached from it by pointers, to out.
func addReached(n *node, out map[*node]bool) {
	for n != nil && !out[n.Find()] {
		n = n.Find()
		out[n] = true
		n = n.PointeeRoot()
	}
}
