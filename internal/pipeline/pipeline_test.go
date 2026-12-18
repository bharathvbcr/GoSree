package pipeline

import "testing"

func TestAnalyzers(t *testing.T) {
	got := Analyzers()
	wantNames := []string{"safeannot", "safeunsafe", "safeownership", "borrow", "safeerr"}
	if len(got) != len(wantNames) {
		t.Fatalf("len(Analyzers()) = %d, want %d", len(got), len(wantNames))
	}
	for i, want := range wantNames {
		if got[i] == nil {
			t.Fatalf("Analyzers()[%d] is nil", i)
		}
		if got[i].Name != want {
			t.Errorf("Analyzers()[%d].Name = %q, want %q", i, got[i].Name, want)
		}
	}
}

func TestExitCodes(t *testing.T) {
	if ExitClean != 0 || ExitFailed != 1 || ExitUsage != 2 || ExitFindings != 3 {
		t.Fatalf("unexpected exit codes: clean=%d failed=%d usage=%d findings=%d",
			ExitClean, ExitFailed, ExitUsage, ExitFindings)
	}
}
