package annot_test

import (
	"go/token"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/internal/annot"
)

func TestScopedHatchesAndPerRuleStale(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"scoped/scoped.go": `package scoped

func unscoped() {
	//gosree:unsafe legacy pointer cast
	x := 1
	_ = x
}

func singleRule() {
	//gosree:unsafe(SAFE003) reviewed race
	y := 2
	_ = y
}

func multiRule() {
	//gosree:unsafe(SAFE002, SAFE003) reviewed both
	z := 3
	_ = z
}

func disjointSameStmt() {
	//gosree:unsafe(SAFE001) cast
	//gosree:unsafe(SAFE003) race
	w := 4
	_ = w
}

func malformed() {
	//gosree:unsafe(SAFE007) cannot mute malformed // want "SAFE007: //gosree:unsafe\\(SAFE007\\) cannot suppress SAFE007"
	a := 1
	//gosree:unsafe() empty // want "SAFE007: //gosree:unsafe\\(\\) needs at least one rule ID inside parentheses"
	b := 2
	//gosree:unsafe(FOO999) unknown // want "SAFE007: //gosree:unsafe\\(FOO999\\) names unknown rule \"FOO999\""
	c := 3
	//gosree:unsafe(SAFE003,SAFE003) dup // want "SAFE007: //gosree:unsafe\\(SAFE003,SAFE003\\) names rule \"SAFE003\" twice"
	d := 4
	//gosree:unsafe(SAFE003 missing paren // want "SAFE007: //gosree:unsafe\\(SAFE003 missing paren missing closing '\\)' in rule list"
	e := 5
	_, _, _, _, _ = a, b, c, d, e
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	results := analysistest.Run(t, dir, annot.Analyzer, "scoped")
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	pass := results[0].Pass
	ix := results[0].Result.(*annot.Index)

	// 5 valid hatches: unscoped, singleRule, multiRule, and 2 disjoint hatches on w := 4.
	if got := ix.UnsafeScopes(); got != 5 {
		t.Fatalf("UnsafeScopes = %d, want 5", got)
	}

	// Helper to locate the start position of a line in scoped.go.
	posAtLine := func(line int) token.Pos {
		tf := pass.Fset.File(pass.Files[0].Pos())
		return tf.LineStart(line) + 1
	}

	// Line 5: x := 1 (unscoped -> SAFE001 only)
	posX := posAtLine(5)
	if !ix.Suppressed(posX, "SAFE001") {
		t.Errorf("unscoped hatch should suppress SAFE001")
	}
	if ix.Suppressed(posX, "SAFE003") || ix.Suppressed(posX, "BORROW002") || ix.Suppressed(posX, "SAFE007") {
		t.Errorf("unscoped hatch must not suppress SAFE003, BORROW002, or SAFE007")
	}
	if !ix.Mute(posX, "SAFE001") {
		t.Errorf("unscoped hatch should mute SAFE001")
	}
	if ix.Mute(posX, "SAFE007") {
		t.Errorf("Mute(SAFE007) must always return false")
	}

	// Line 11: y := 2 (SAFE003 only; should also match SAFE003-forkjoin)
	posY := posAtLine(11)
	if ix.Suppressed(posY, "SAFE001") {
		t.Errorf("SAFE003 hatch must not suppress SAFE001")
	}
	if !ix.Mute(posY, "SAFE003-forkjoin") {
		t.Errorf("SAFE003 hatch should mute SAFE003-forkjoin")
	}

	// Line 17: z := 3 (SAFE002, SAFE003). Mute only SAFE002 -> hatch remains stale for SAFE003.
	posZ := posAtLine(17)
	if !ix.Mute(posZ, "SAFE002") {
		t.Errorf("multi-rule hatch should mute SAFE002")
	}
	if ix.StaleScopes() != 3 { // multiRule (SAFE003 unused) + 2 disjoint hatches
		t.Errorf("StaleScopes = %d, want 3 before muting SAFE003 on multiRule and disjoint hatches", ix.StaleScopes())
	}

	// Mute SAFE003 on multiRule -> multiRule is no longer stale.
	if !ix.Mute(posZ, "SAFE003") {
		t.Errorf("multi-rule hatch should mute SAFE003")
	}

	// Line 24: w := 4 (two disjoint hatches: SAFE001 and SAFE003).
	posW := posAtLine(24)
	if !ix.Mute(posW, "SAFE001") || !ix.Mute(posW, "SAFE003") {
		t.Errorf("disjoint hatches on same statement should mute both SAFE001 and SAFE003")
	}
	if got := ix.StaleScopes(); got != 0 {
		t.Errorf("StaleScopes = %d, want 0 after muting all rules", got)
	}
}

func TestPerRulePartialStaleMessage(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"partial/partial.go": `package partial

func f() {
	//gosree:unsafe(SAFE001,SAFE003) only SAFE001 fires
	x := 1
	_ = x
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	results := analysistest.Run(t, dir, annot.Analyzer, "partial")
	pass := results[0].Pass
	ix := results[0].Result.(*annot.Index)
	tf := pass.Fset.File(pass.Files[0].Pos())
	ix.Mute(tf.LineStart(5)+1, "SAFE001")

	var msgs []string
	pass.Report = func(d analysis.Diagnostic) {
		msgs = append(msgs, d.Message)
	}
	if got := len(ix.StaleHatches()); got != 1 {
		t.Fatalf("StaleHatches = %d, want 1", got)
	}
	ix.ReportStale(pass)
	if len(msgs) != 1 || !strings.Contains(msgs[0], "SAFE003") {
		t.Errorf("ReportStale messages = %q, want one mentioning unused SAFE003", msgs)
	}
}
