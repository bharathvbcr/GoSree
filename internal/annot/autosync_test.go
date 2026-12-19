package annot_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/internal/annot"
)

func TestAutoSyncDirectives(t *testing.T) {
	results := analysistest.Run(t, analysistest.TestData(), annot.Analyzer, "as")
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	ix := results[0].Result.(*annot.Index)
	// Valid and Dup (first directive) are recorded; WithArgs, NotAType, and near-misses are not.
	if got := len(ix.AutoSyncTypes); got != 2 {
		t.Errorf("AutoSyncTypes: got %d, want 2 (Valid and Dup)", got)
	}
}
