package ownership_test

import (
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

func TestMarkerSoundness(t *testing.T) {
	t.Parallel()
	analysistest.Run(t, analysistest.TestData(), ownership.Analyzer, "marker_ownership")
}
