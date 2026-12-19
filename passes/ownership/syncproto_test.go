package ownership_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

func TestSyncProtocol(t *testing.T) {
	results := analysistest.Run(t, analysistest.TestData(), ownership.Analyzer, "syncproto")
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	if got := results[0].Result.(*ownership.Stats).Suppressed; got != 1 {
		t.Errorf("Stats.Suppressed = %d, want 1", got)
	}
}
