package syncproto_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/internal/annot/stale"
	"github.com/bharathvbcr/gosree/passes/syncproto"
)

func TestSyncProtoCorpusRegressions(t *testing.T) {
	results := analysistest.Run(t, analysistest.TestData(), syncproto.Analyzer, "corpus")
	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(results))
	}
	sum, ok := results[0].Result.(*syncproto.Summary)
	if !ok || sum == nil {
		t.Fatalf("expected *syncproto.Summary result, got %T", results[0].Result)
	}
	if sum.ChanViolations < 3 || sum.SyncCopyViolations < 1 || sum.WaitGroupViolations < 1 {
		t.Fatalf("unexpected corpus summary counts: %+v", *sum)
	}
}

func TestSyncProtoExtended(t *testing.T) {
	results := analysistest.Run(t, analysistest.TestData(), syncproto.Analyzer, "extended")
	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(results))
	}
	sum, ok := results[0].Result.(*syncproto.Summary)
	if !ok || sum == nil {
		t.Fatalf("expected *syncproto.Summary result, got %T", results[0].Result)
	}
	if sum.Suppressed == 0 {
		t.Fatalf("expected at least one //gosree:unsafe suppression, got 0")
	}
}

func TestSyncProtoCrossPackageFacts(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), syncproto.Analyzer, "xpkg/helpers", "xpkg/caller")
}

func TestSyncProtoStaleSuppression(t *testing.T) {
	// Verify internal/annot/stale recognizes active //gosree:unsafe suppressions from syncproto.
	analysistest.Run(t, analysistest.TestData(), stale.Analyzer, "staleok")
}

func TestSyncProtoMutexWaitGroupAndSingleGoroutine(t *testing.T) {
	results := analysistest.Run(t, analysistest.TestData(), syncproto.Analyzer, "mutexwg")
	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(results))
	}
	sum, ok := results[0].Result.(*syncproto.Summary)
	if !ok || sum == nil {
		t.Fatalf("expected *syncproto.Summary result, got %T", results[0].Result)
	}
	if sum.MutexViolations < 9 || sum.WaitGroupViolations < 3 || sum.SyncCopyViolations < 2 || sum.Suppressed < 1 {
		t.Fatalf("unexpected mutexwg summary counts: %+v", *sum)
	}
}

// TestMutexOnlyWhenCertain: locks and unlocks whose other half is elsewhere, or depends on a condition,
// are not reported.
func TestMutexOnlyWhenCertain(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), syncproto.Analyzer, "mutexpairs", "mutexcalls", "mutexlib", "mutextree", "mutexdoubt")
}
