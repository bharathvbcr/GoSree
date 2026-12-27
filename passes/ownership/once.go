package ownership

import "golang.org/x/tools/go/ssa"

// Package variables that a sync.Once fills:
//
//	func get() *T { once.Do(func() { st = &T{} }); return st }
//
// SAFE006 does not report such a variable (root).

// onceWrites is what collectGlobalMutations found of the writes under a sync.Once.
type onceWrites struct {
	// owner has, for each function that only runs under one package-level (*sync.Once).Do, the function given to
	// that, and onceOf has the package variable of its Once (onceInitOwners).
	owner  map[*ssa.Function]*ssa.Function
	onceOf map[*ssa.Function]*ssa.Global
	// writers has the functions given to Do that write a variable, and others the variables written elsewhere too.
	writers map[*ssa.Global]map[*ssa.Function]bool
	others  map[*ssa.Global]bool

	initOnly map[*ssa.Function]bool // initFuncs
}

// root returns the one function given to a (*sync.Once).Do under which all writes of g outside initialisation are
// made, or nil.
func (o *onceWrites) root(g *ssa.Global) *ssa.Function {
	seen := map[*ssa.Global]bool{}
	var of func(g *ssa.Global) *ssa.Function
	of = func(g *ssa.Global) *ssa.Function {
		seen[g] = true
		if o.others[g] || len(o.writers[g]) != 1 {
			return nil
		}
		for root := range o.writers[g] {
			// The Once itself must not be replaced.
			once := o.onceOf[root]
			if once == nil || o.others[once] || !seen[once] && len(o.writers[once]) > 0 && of(once) == nil {
				return nil
			}
			return root
		}
		return nil
	}
	return of(g)
}
