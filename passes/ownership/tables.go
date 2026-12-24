package ownership

import (
	"fmt"
	"go/types"
	"sort"

	"github.com/bharathvbcr/gosree/internal/kinds"
	"github.com/bharathvbcr/gosree/internal/spawners"
)

// The call tables name functions of other packages by types.Func.FullName: spawners (spawn.go), the
// mutex vocabulary (lockOps, lockset.go) and the function overrides (internal/kinds/funcs.go). They
// answer different questions and stay separate, but they are checked in one place, with one
// resolver: when gosree analyses the package a table entry belongs to, the entry must resolve to a
// function of it, or the analysis fails. A renamed function is an error, never an entry that
// silently stops matching.

// callTableNames returns every FullName the spawner and lock tables refer to, sorted.
func callTableNames() []string {
	var out []string
	for _, e := range spawners.Entries() {
		out = append(out, e.Name)
		if e.Spec.Wait != "" {
			out = append(out, e.Spec.Wait)
		}
	}
	for name := range lockOps {
		out = append(out, name)
	}
	out = append(out, kinds.SyncIterators()...)
	out = append(out, capContractNames()...)
	sort.Strings(out)
	return out
}

// checkCallTables checks the entries of every call table that belong to pkg.
func checkCallTables(pkg *types.Package) error {
	for _, name := range callTableNames() {
		if kinds.PackageOf(name) != pkg.Path() {
			continue
		}
		if _, err := kinds.Resolve(pkg, name); err != nil {
			return fmt.Errorf("call table: %w", err)
		}
	}
	if err := checkBodylessContracts(pkg, false); err != nil {
		return err
	}
	return kinds.CheckFuncOverrides(pkg, kinds.FuncOverrides())
}

// checkBodylessContracts checks every bodylessContract entry belonging to pkg via kinds.Resolve
// and verifies that its Leaks and Writes slices match kinds.Params(fn). When includeUnexported is
// false (packages loaded from export data only), unexported //go:linkname stubs are skipped.
func checkBodylessContracts(pkg *types.Package, includeUnexported bool) error {
	for _, name := range bodylessContractNames() {
		if kinds.PackageOf(name) != pkg.Path() {
			continue
		}
		if !includeUnexported {
			if dot := lastDot(name); dot >= 0 && dot+1 < len(name) && name[dot+1] >= 'a' && name[dot+1] <= 'z' {
				continue
			}
		}
		fn, err := kinds.Resolve(pkg, name)
		if err != nil {
			return fmt.Errorf("bodyless contract: %w", err)
		}
		c := bodylessContracts[name]
		if n := kinds.Params(fn); len(c.Leaks) != n || len(c.Writes) != n {
			return fmt.Errorf("bodyless contract %s: %d parameters, but %d Leaks and %d Writes flags", name, n, len(c.Leaks), len(c.Writes))
		}
	}
	return nil
}

func lastDot(s string) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '.' {
			return i
		}
	}
	return -1
}

// atomicPkg's functions are synchronised accesses: an atomic add or store through a pointer is not
// a write that races with another atomic access. Like lockOps for SAFE009, this defines vocabulary
// (what a synchronised write is) rather than vouching for a callee, so it is not counted toward the
// budget. The functions have no Go body, so without it their summaries would say they write every
// argument, and `atomic.AddInt64(&h.hits, 1)` in a handler would be SAFE008.
const atomicPkg = "sync/atomic"

// overrideBudget is the abandon criterion's cap on assumptions about code gosree does not check.
const overrideBudget = 100

// assumptions counts the entries that assert something about a type or function instead of
// checking it: type overrides, function overrides, spawners, and synchronous stdlib iterators.
// lockOps are not counted: they define what SAFE009 understands as locking, rather than vouch
// that a callee is safe.
func assumptions() int {
	return len(kinds.Overrides()) + len(kinds.FuncOverrides()) + spawners.Count() + len(kinds.SyncIterators())
}
