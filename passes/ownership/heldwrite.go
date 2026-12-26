package ownership

import (
	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// A function literal reaches a variable of the function around it through the address of the variable:
//
//	func (l Logger) Info(e *Event) { defer func() { e.N++ }() }
//
// So the write of the literal counts as one of the variable e (writtenCaptures, applySyncClosure), and not of
// the memory that parameter e leads to. Only the promises of an interface method (iface.go) ask whether there is
// such a write. It counts wherever the literal is run from, or if it is not run.

// heldWrites reports whether calling the function may write memory reachable from argument i through a variable
// that a function literal captured.
func (s *summary) heldWrites(i int) bool {
	return s.pessimistic || i < len(s.heldWriteParam) && s.heldWriteParam[i]
}

// heldWrites sets heldWriteParam and heldWriteFree of s, the summary of fn, from its graph.
func (st *state) heldWrites(fn *ssa.Function, g *graph, s *summary) {
	written := map[*node]bool{}
	add := func(n *node) {
		if n != nil {
			written[n.Find()] = true
		}
	}
	for _, a := range g.heldWritten {
		add(g.val(a))
	}
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		mc, ok := ins.(*ssa.MakeClosure)
		if !ok {
			return
		}
		lit := mc.Fn.(*ssa.Function)
		sum := st.summary(lit)
		for j, b := range mc.Bindings {
			if sum.pessimistic || j < len(sum.heldWriteFree) && sum.heldWriteFree[j] {
				n := g.val(b)
				if n != nil && isVariable(lit.FreeVars[j]) {
					n = g.pointee(n)
				}
				add(n)
			}
		}
	})
	isWritten := func(n *node, itself bool) bool {
		if n == nil {
			return false
		}
		for _, c := range g.pointsTo(n) {
			if written[c.Find()] {
				return true
			}
			if itself {
				for _, e := range c.Data {
					if e.kind == evWrite {
						return true
					}
				}
			}
		}
		return false
	}
	for i, p := range fn.Params {
		s.heldWriteParam[i] = isWritten(g.val(p), false)
	}
	for j, fv := range fn.FreeVars {
		n := g.val(fv)
		if n != nil && isVariable(fv) {
			n = g.pointee(n)
		}
		s.heldWriteFree[j] = isWritten(n, true)
	}
}

// isVariable reports whether fv stands for the address of a variable of the function around, as it does in
// a function literal. In the wrapper of a method value it is the receiver itself.
func isVariable(fv *ssa.FreeVar) bool { return fv.Parent().Parent() != nil }
