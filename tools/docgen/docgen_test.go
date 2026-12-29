package docgen

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/gosree/internal/pipeline"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolving repo root: %v", err)
	}
	return root
}

func TestCollectCanonicalFacts(t *testing.T) {
	facts, err := Collect(repoRoot(t))
	if err != nil {
		t.Fatalf("Collect failed: %v", err)
	}

	// The sizes are what the tool derives, so none is fixed here.
	if got, want := len(facts.Analyzers), len(pipeline.Analyzers()); got != want {
		t.Errorf("len(Analyzers) = %d, want %d (%v)", got, want, facts.Analyzers)
	}
	if !slices.Contains(facts.CapContracts, "(*sync.Map).Store") {
		t.Errorf("CapContracts lacks (*sync.Map).Store: %v", facts.CapContracts)
	}
	if !slices.ContainsFunc(facts.InternalPackages, func(p InternalPkg) bool { return p.Name == "pipeline" }) {
		t.Errorf("InternalPackages lacks pipeline: %v", facts.InternalPackages)
	}
	if got := len(facts.OpenScaleBugs); got != 0 {
		t.Errorf("len(OpenScaleBugs) = %d, want 0 (%v)", got, facts.OpenScaleBugs)
	}
	if facts.Lean.Toolchain == "" {
		t.Error("Lean.Toolchain is empty")
	}
	wantLeanMods := []string{"FeatherweightGoSree", "ErrSolveSoundness"}
	if !slices.Equal(facts.Lean.CheckedModules, wantLeanMods) {
		t.Errorf("Lean.CheckedModules = %v, want %v", facts.Lean.CheckedModules, wantLeanMods)
	}

	removed := []string{"context.Context", "context.CancelFunc", "net.Listener"}
	for _, o := range facts.Overrides {
		if slices.Contains(removed, o.Name) {
			t.Errorf("removed override %q still present in kinds.Overrides()", o.Name)
		}
	}

	if got, want := facts.NativeBuildTag, "(linux || darwin) && cgo"; got != want {
		t.Errorf("NativeBuildTag = %q, want %q", got, want)
	}
	wantCorpus := []string{"annot", "unsafeban", "ownership", "syncproto", "stale"}
	if !slices.Equal(facts.CorpusAnalyzers, wantCorpus) {
		t.Errorf("CorpusAnalyzers = %v, want %v", facts.CorpusAnalyzers, wantCorpus)
	}
	if len(facts.DirectiveVerbs) < 12 {
		t.Errorf("len(DirectiveVerbs) = %d, want >= 12 (%v)", len(facts.DirectiveVerbs), facts.DirectiveVerbs)
	}
	for _, wantVerb := range []string{"unsafe", "noescape", "frozen", "ro"} {
		if !slices.Contains(facts.DirectiveVerbs, wantVerb) {
			t.Errorf("DirectiveVerbs missing %q: %v", wantVerb, facts.DirectiveVerbs)
		}
	}
	for _, wantDoc := range []string{"COMPILE_BRIDGE.md", "PROPOSAL_CAP_EXPORT_BRIDGE.md", "assets/", "benchmarks/"} {
		if !slices.Contains(facts.DocsEntries, wantDoc) {
			t.Errorf("DocsEntries missing %q: %v", wantDoc, facts.DocsEntries)
		}
	}
	if !slices.IsSorted(facts.DocsEntries) {
		t.Errorf("DocsEntries is not sorted: %v", facts.DocsEntries)
	}
	for _, pkg := range facts.InternalPackages {
		if pkg.Name == "gusseterr" && !strings.Contains(pkg.Description, facts.NativeBuildTag) {
			t.Errorf("gusseterr description %q does not contain NativeBuildTag %q", pkg.Description, facts.NativeBuildTag)
		}
	}
}

func TestRenderBlockDeterministic(t *testing.T) {
	facts, err := Collect(repoRoot(t))
	if err != nil {
		t.Fatalf("Collect failed: %v", err)
	}

	for _, tf := range TargetFiles {
		for _, id := range tf.BlockIDs {
			first, err := RenderBlock(id, facts)
			if err != nil {
				t.Fatalf("RenderBlock(%q) failed: %v", id, err)
			}
			second, err := RenderBlock(id, facts)
			if err != nil {
				t.Fatalf("second RenderBlock(%q) failed: %v", id, err)
			}
			if first != second {
				t.Errorf("RenderBlock(%q) is non-deterministic", id)
			}
			if strings.Contains(first, "\r\n") {
				t.Errorf("RenderBlock(%q) contains CRLF", id)
			}
			if strings.Contains(first, "<!--") {
				t.Errorf("RenderBlock(%q) contains nested HTML comment", id)
			}
		}
	}
}

func TestSyncContentDetectsTamperingAndMissingMarkers(t *testing.T) {
	facts, err := Collect(repoRoot(t))
	if err != nil {
		t.Fatalf("Collect failed: %v", err)
	}

	const blockID = "stress-analyzers"
	want, err := RenderBlock(blockID, facts)
	if err != nil {
		t.Fatalf("RenderBlock(%q): %v", blockID, err)
	}
	cleanDoc := "# Header\n\n" + BeginMarker(blockID) + "\n" + want + "\n" + EndMarker(blockID) + "\n"

	updated, diffs, err := SyncContent("tests/stress/README.md", cleanDoc, []string{blockID}, facts)
	if err != nil {
		t.Fatalf("SyncContent clean failed: %v", err)
	}
	if len(diffs) != 0 {
		t.Fatalf("expected 0 diffs on clean doc, got %d: %v", len(diffs), diffs)
	}
	if updated != cleanDoc {
		t.Fatalf("clean doc was unexpectedly modified")
	}

	t.Run("tampered block body", func(t *testing.T) {
		tampered := strings.Replace(cleanDoc, want, "stale 5 analyzers", 1)
		repaired, diffs, err := SyncContent("tests/stress/README.md", tampered, []string{blockID}, facts)
		if err != nil {
			t.Fatalf("SyncContent tampered failed: %v", err)
		}
		if len(diffs) != 1 || diffs[0].Missing {
			t.Fatalf("expected 1 non-missing diff, got %+v", diffs)
		}
		if repaired != cleanDoc {
			t.Fatalf("SyncContent did not restore clean doc:\ngot:\n%s\nwant:\n%s", repaired, cleanDoc)
		}
	})

	t.Run("missing markers", func(t *testing.T) {
		_, diffs, err := SyncContent("tests/stress/README.md", "# Header\nno markers here\n", []string{blockID}, facts)
		if err != nil {
			t.Fatalf("SyncContent missing markers failed: %v", err)
		}
		if len(diffs) != 1 || !diffs[0].Missing {
			t.Fatalf("expected 1 missing-marker diff, got %+v", diffs)
		}
	})

	t.Run("unclosed begin marker", func(t *testing.T) {
		unclosed := "# Header\n" + BeginMarker(blockID) + "\n" + want + "\n"
		if _, _, err := SyncContent("tests/stress/README.md", unclosed, []string{blockID}, facts); err == nil {
			t.Fatal("expected error for unclosed begin marker")
		}
	})
}
