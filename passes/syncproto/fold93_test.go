package syncproto_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/syncproto"
)

// TestSyncProtoFolded93 runs the cases GoSree #93 wrote for its SAFE010 sync-protocol checks
// against this pass. fold93proto is #93's passes/ownership/testdata/src/syncproto and fold93add is
// the addInGoroutine case #93 marked in passes/ownership/testdata/src/moves/forkjoin.go. #93's
// SAFE010 wants are written as the SYNC rule this pass reports on the same line; the cases #93
// expects to stay quiet must stay quiet here too.
func TestSyncProtoFolded93(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), syncproto.Analyzer, "fold93proto", "fold93add")
}
