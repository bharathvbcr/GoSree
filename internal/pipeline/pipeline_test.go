package pipeline_test

import (
	"testing"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/internal/annot/stale"
	"github.com/bharathvbcr/gosree/internal/pipeline"
	"github.com/bharathvbcr/gosree/passes/borrow"
	"github.com/bharathvbcr/gosree/passes/errcheck"
	"github.com/bharathvbcr/gosree/passes/ownership"
	"github.com/bharathvbcr/gosree/passes/syncproto"
	"github.com/bharathvbcr/gosree/passes/unsafeban"
	gussetanalyzers "github.com/bharathvbcr/gusset/tools/gussetvet/analyzers"
)

func TestExitCodes(t *testing.T) {
	if pipeline.ExitClean != 0 {
		t.Errorf("ExitClean = %d, want 0", pipeline.ExitClean)
	}
	if pipeline.ExitFailed != 1 {
		t.Errorf("ExitFailed = %d, want 1", pipeline.ExitFailed)
	}
	if pipeline.ExitUsage != 2 {
		t.Errorf("ExitUsage = %d, want 2", pipeline.ExitUsage)
	}
	if pipeline.ExitFindings != 3 {
		t.Errorf("ExitFindings = %d, want 3", pipeline.ExitFindings)
	}
}

func TestAnalyzersOrderAndIsolation(t *testing.T) {
	want := []string{
		annot.Analyzer.Name,
		unsafeban.Analyzer.Name,
		ownership.Analyzer.Name,
		borrow.Analyzer.Name,
		errcheck.Analyzer.Name,
		syncproto.Analyzer.Name,
		stale.Analyzer.Name,
	}
	for _, a := range gussetanalyzers.GateAnalyzers() {
		want = append(want, a.Name)
	}
	got := pipeline.Analyzers()
	if len(got) != len(want) {
		t.Fatalf("len(Analyzers()) = %d, want %d", len(got), len(want))
	}
	for i, a := range got {
		if a.Name != want[i] {
			t.Errorf("Analyzers()[%d].Name = %q, want %q", i, a.Name, want[i])
		}
	}

	// Mutating the returned slice must not affect subsequent calls.
	got[0] = nil
	again := pipeline.Analyzers()
	if again[0] != annot.Analyzer {
		t.Errorf("mutating returned slice affected subsequent Analyzers() call")
	}
}
