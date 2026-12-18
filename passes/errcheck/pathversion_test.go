package errcheck_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/errcheck"
)

func TestCrossPackageTypedNilAny(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), errcheck.Analyzer, "typednilany_callee", "typednilany_caller")
}

func TestPathVersionDeferInLoop(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), errcheck.Analyzer, "pathdeferloop")
}
