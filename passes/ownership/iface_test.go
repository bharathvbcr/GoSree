package ownership_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

// TestIfaceEffectConformanceAndCalls tests //gosree:readonly and //gosree:noescape across
// package boundaries: exported IfaceEffectFact lookup in graph.call, SAFE011 conformance checking
// on concrete implementations (including Link-based escapes), pessimistic fallback for unannotated
// interfaces, and curated stdlib summary registry lookups.
func TestIfaceEffectConformanceAndCalls(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), ownership.Analyzer,
		"ifaceeffect/contract",
		"ifaceeffect/impl",
		"ifaceeffect/caller",
	)
}
