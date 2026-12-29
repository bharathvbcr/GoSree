// Package scope configures whether GoSree analyzers run in full diagnostic mode
// or summary-only dependency mode for a given package.
//
// By default (when no scope filter is configured), SummaryOnly returns false so
// analysistest suites and third-party go/analysis drivers run full diagnostics
// unchanged. Drivers such as cmd/gosree configure target-package scope for
// standalone runs or summary-only mode for go vet -vettool VetxOnly actions.
package scope

import (
	"go/types"
	"sync"
)

type filter struct {
	allSummaryOnly bool
	targetPkgs     map[*types.Package]bool
	targetPaths    map[string]bool
}

var (
	mu    sync.RWMutex
	stack []*filter //gosree:guarded_by mu
)

// SummaryOnly reports whether pkg should be analyzed in summary-only mode
// (exporting cross-package analysis facts while skipping diagnostics).
func SummaryOnly(pkg *types.Package) bool {
	mu.RLock()
	defer mu.RUnlock()
	if len(stack) == 0 {
		return false
	}
	f := stack[len(stack)-1]
	if f == nil {
		return false
	}
	if f.allSummaryOnly {
		return true
	}
	if pkg == nil {
		return false
	}
	if f.targetPkgs != nil {
		return !f.targetPkgs[pkg]
	}
	if f.targetPaths != nil {
		return !f.targetPaths[pkg.Path()]
	}
	return false
}

// SetSummaryOnlyAll puts all packages into summary-only mode (for example,
// unitchecker actions where cfg.VetxOnly is true) and returns a restore func.
func SetSummaryOnlyAll() func() {
	return pushFilter(&filter{allSummaryOnly: true})
}

// SetTargetPackages configures the exact set of root *types.Package instances
// that run in full diagnostic mode; all other packages run in summary-only mode.
// Returns a restore func that reinstates the previous scope.
func SetTargetPackages(pkgs []*types.Package) func() {
	if len(pkgs) == 0 {
		return func() {}
	}
	m := make(map[*types.Package]bool, len(pkgs))
	for _, p := range pkgs {
		if p != nil {
			m[p] = true
		}
	}
	if len(m) == 0 {
		return func() {}
	}
	return pushFilter(&filter{targetPkgs: m})
}

// SetTargetPaths configures the set of package import paths that run in full
// diagnostic mode; all other packages run in summary-only mode. Returns a
// restore func that reinstates the previous scope.
func SetTargetPaths(paths map[string]bool) func() {
	m := make(map[string]bool, len(paths))
	for p, ok := range paths {
		if ok {
			m[p] = true
		}
	}
	return pushFilter(&filter{targetPaths: m})
}

func pushFilter(next *filter) func() {
	mu.Lock()
	stack = append(stack, next)
	mu.Unlock()
	restored := false
	return func() {
		mu.Lock()
		if !restored && len(stack) > 0 {
			restored = true
			stack[len(stack)-1] = nil
			stack = stack[:len(stack)-1]
		}
		mu.Unlock()
	}
}
