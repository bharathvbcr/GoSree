package syncproto

import (
	"go/token"

	"golang.org/x/tools/go/ssa"
)

// checkUnaddedWaitGroups reports each Done or Add(-n) on a local WaitGroup that nothing ever calls Add
// on: the counter goes negative, which panics. Every use of the WaitGroup has to be known, in this
// function, its function literals and the functions of this package that it is passed to.
func (st *state) checkUnaddedWaitGroups() {
	inPackage := map[*ssa.Function]bool{}
	for _, fn := range st.allFuncs {
		inPackage[fn] = true
	}
	for _, fn := range st.allFuncs {
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				if wg, ok := ins.(*ssa.Alloc); ok && isWaitGroupPtr(wg.Type()) {
					for _, pos := range donesWithoutAdd(wg, inPackage) {
						st.report(pos, CategoryWaitGroup,
							"sync.WaitGroup counter goes negative: Done or a negative Add, and nothing calls Add")
					}
				}
			}
		}
	}
}

// donesWithoutAdd is where wg's counter is lowered, or nothing if it may be raised or wg has a use that
// is not known.
func donesWithoutAdd(wg *ssa.Alloc, inPackage map[*ssa.Function]bool) []token.Pos {
	var dones []token.Pos
	seen := map[ssa.Value]bool{}
	// at is where wg was passed to the function that v is in, if it was.
	var known func(v ssa.Value, at token.Pos) bool
	known = func(v ssa.Value, at token.Pos) bool {
		if seen[v] {
			return true
		}
		seen[v] = true
		for _, r := range *v.Referrers() {
			if _, ok := r.(*ssa.DebugRef); ok {
				continue
			}
			if mc, ok := r.(*ssa.MakeClosure); ok {
				f := mc.Fn.(*ssa.Function)
				if !inPackage[f] {
					return false // a method value
				}
				for i, b := range mc.Bindings {
					if b == v && !known(f.FreeVars[i], at) {
						return false
					}
				}
				continue
			}
			c, ok := r.(ssa.CallInstruction)
			if !ok {
				return false
			}
			call, pos := c.Common(), at
			if !pos.IsValid() {
				pos = c.Pos()
			}
			switch m, _ := waitGroupMethod(call); {
			case m == "Wait":
				continue
			case m == "Done" || m == "Add" && isNegativeConst(call.Args[1]):
				if !at.IsValid() || always(c) {
					dones = append(dones, pos)
				}
				continue
			case m != "":
				return false
			}
			f := call.StaticCallee()
			if f == nil || !inPackage[f] {
				return false
			}
			n := len(dones)
			for i, a := range call.Args {
				if a == v && !known(f.Params[i], pos) {
					return false
				}
			}
			if at.IsValid() && !always(c) {
				dones = dones[:n]
			}
		}
		return true
	}
	if !known(wg, token.NoPos) {
		return nil
	}
	return dones
}

// always reports whether every call of ins's function that returns has run ins. A function that is
// passed the WaitGroup may lower the counter only for some of its arguments.
func always(ins ssa.Instruction) bool {
	if _, later := ins.(*ssa.Go); later {
		return false
	}
	for _, b := range ins.Parent().Blocks {
		if _, ok := b.Instrs[len(b.Instrs)-1].(*ssa.Return); ok && !ins.Block().Dominates(b) {
			return false
		}
	}
	return true
}
