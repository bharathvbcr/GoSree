package scope

import (
	"go/types"
	"sync"
	"testing"
)

func TestScopeDefaultAndTransitions(t *testing.T) {
	pkgA := types.NewPackage("example.com/a", "a")
	pkgB := types.NewPackage("example.com/b", "b")

	// Default: full diagnostic mode for all packages.
	if SummaryOnly(pkgA) || SummaryOnly(pkgB) || SummaryOnly(nil) {
		t.Fatalf("default SummaryOnly should be false")
	}

	// SetSummaryOnlyAll puts all packages into summary-only mode.
	restoreAll := SetSummaryOnlyAll()
	if !SummaryOnly(pkgA) || !SummaryOnly(pkgB) {
		t.Fatalf("SetSummaryOnlyAll should return true for all packages")
	}
	restoreAll()
	if SummaryOnly(pkgA) || SummaryOnly(pkgB) {
		t.Fatalf("restoreAll should revert to default false")
	}

	// SetTargetPackages enables full mode for root packages and summary-only for others.
	restorePkgs := SetTargetPackages([]*types.Package{pkgA})
	if SummaryOnly(pkgA) {
		t.Fatalf("target package pkgA should not be summary-only")
	}
	if !SummaryOnly(pkgB) {
		t.Fatalf("non-target package pkgB should be summary-only")
	}

	// Nested SetTargetPaths overrides and restores cleanly.
	restorePaths := SetTargetPaths(map[string]bool{"example.com/b": true})
	if !SummaryOnly(pkgA) {
		t.Fatalf("pkgA should be summary-only under SetTargetPaths(b)")
	}
	if SummaryOnly(pkgB) {
		t.Fatalf("pkgB should not be summary-only under SetTargetPaths(b)")
	}
	restorePaths()

	if SummaryOnly(pkgA) || !SummaryOnly(pkgB) {
		t.Fatalf("restoring nested scope should reinstate SetTargetPackages(pkgA)")
	}
	restorePkgs()

	if SummaryOnly(pkgA) || SummaryOnly(pkgB) {
		t.Fatalf("final restore should revert to default false")
	}
}

func TestScopeConcurrentReads(t *testing.T) {
	pkgA := types.NewPackage("example.com/a", "a")
	pkgB := types.NewPackage("example.com/b", "b")
	defer SetTargetPackages([]*types.Package{pkgA})()

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 500 {
				if SummaryOnly(pkgA) {
					t.Errorf("pkgA unexpectedly summary-only")
				}
				if !SummaryOnly(pkgB) {
					t.Errorf("pkgB unexpectedly full mode")
				}
			}
		}()
	}
	wg.Wait()
}
