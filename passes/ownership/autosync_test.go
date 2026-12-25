package ownership_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

func TestAutoSync(t *testing.T) {
	results := analysistest.Run(t, analysistest.TestData(), ownership.Analyzer, "autosync")
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	// 8 valid autosync types: ValidServer, RWMutexCache, EmbeddedMutexCounter,
	// FieldProjected, AtomicMetrics, ChannelActor, NestedOuter, safeProbeCounterparts.
	if got := results[0].Result.(*ownership.Stats).AutoSync; got != 8 {
		t.Errorf("Stats.AutoSync = %d, want 8", got)
	}
}

func TestAutoSyncCrossPackage(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), ownership.Analyzer, "autosync_user")
}

func TestAutoSyncFactDecodeLengths(t *testing.T) {
	for _, data := range [][]byte{nil, {}, {1, 1}, make([]byte, 1<<8)} {
		if err := (&ownership.AutoSyncFact{}).GobDecode(data); err == nil {
			t.Errorf("accepted a %d-byte AutoSyncFact payload", len(data))
		}
	}
	for _, want := range []bool{false, true} {
		raw, err := (&ownership.AutoSyncFact{AutoSync: want}).GobEncode()
		if err != nil {
			t.Fatalf("GobEncode(%v): %v", want, err)
		}
		var got ownership.AutoSyncFact
		if err := got.GobDecode(raw); err != nil {
			t.Fatalf("GobDecode(%v): %v", want, err)
		}
		if got.AutoSync != want {
			t.Errorf("round-trip AutoSyncFact = %v, want %v", got.AutoSync, want)
		}
	}
}
