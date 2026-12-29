package ownership_test

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

// TestAtomicDiscipline checks SAFE010 (mixed sync/atomic and plain accesses) and SAFE009
// (unguarded sync/atomic writes on //gosree:guarded_by memory), including related positions and
// //gosree:unsafe suppression.
func TestAtomicDiscipline(t *testing.T) {
	t.Parallel()
	results := analysistest.Run(t, analysistest.TestData(), ownership.Analyzer, "atomicdisc")
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	r := results[0]
	fset := r.Action.Package.Fset

	// Verify that SAFE010 diagnostics carry the conflicting sync/atomic call as a related position.
	wantRelated := map[int]int{
		20:  16,  // readMixedReadGlobal -> atomic.AddInt64(&mixedReadGlobal, 1)
		30:  26,  // resetMixedWriteGlobal -> atomic.StoreInt64(&mixedWriteGlobal, v)
		72:  68,  // stats.read -> atomic.AddInt64(&s.hits, 1)
		76:  68,  // stats.reset -> atomic.AddInt64(&s.hits, 1)
		126: 124, // mixedLocalRead -> atomic.AddInt64(&count, 1)
		141: 138, // mixedNestedLocalWrite -> atomic.StoreInt64(&count, 2)
		213: 212, // mixWithHelper -> atomic.AddInt64(&helperWritten, 1)
	}
	checked := map[int]bool{}
	for _, d := range r.Action.Diagnostics {
		if d.Category != ownership.AtomicDiscipline {
			continue
		}
		line := fset.Position(d.Pos).Line
		wantLine, ok := wantRelated[line]
		if !ok {
			t.Errorf("unexpected SAFE010 at line %d: %s", line, d.Message)
			continue
		}
		checked[line] = true
		found := false
		for _, ri := range d.Related {
			if fset.Position(ri.Pos).Line == wantLine && strings.Contains(ri.Message, "sync/atomic.") {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("SAFE010 at line %d missing related position on line %d; got %+v", line, wantLine, d.Related)
		}
	}
	for line := range wantRelated {
		if !checked[line] {
			t.Errorf("expected SAFE010 at line %d was not emitted", line)
		}
	}

	// Verify the two //gosree:unsafe suppressions on suppressedGlobal were counted.
	stats := r.Result.(*ownership.Stats)
	if stats.Suppressed != 2 {
		t.Errorf("Stats.Suppressed = %d, want 2", stats.Suppressed)
	}
}

// TestAtomicSyncAndLocksetSAFE010 verifies pure-atomic local cells, atomic release-acquire
// spin-wait joins, exact-count N-goroutine last-arriver atomic barriers, lazy lockset-aware DCL
// plain-read exemptions, single-writer plain-read exemptions, and atomic-read + plain-write SAFE010.
func TestAtomicSyncAndLocksetSAFE010(t *testing.T) {
	t.Parallel()
	analysistest.Run(t, analysistest.TestData(), ownership.Analyzer, "atomicsync")
}
