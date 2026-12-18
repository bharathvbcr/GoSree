package ownership_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

// TestLocksetHardening verifies all five SAFE009 miss families: guarded accesses (map lookup/range,
// copy source, whole-struct load/comparison), field-address/reflection calls and phi/call
// laundering, pointer-redirect stability, indirect unlocks (Cond.L, slices, interfaces, callbacks),
// and asymmetric early-return lock leaks, alongside negative controls.
func TestLocksetHardening(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), ownership.Analyzer, "locksetharden")
}
