package ownership_test

import (
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

func TestAdversarialChallengerM2(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), ownership.Analyzer, "adversarial_m2")
}
