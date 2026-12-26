package annot_test

import (
	"fmt"
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/internal/annot"
)

// TestIfacePromises checks which arguments each promise is about (0 is the receiver), and that a malformed one
// promises nothing.
func TestIfacePromises(t *testing.T) {
	results := analysistest.Run(t, analysistest.TestData(), annot.Analyzer, "promise")
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	want := map[string]string{
		"All":     "[true true true]",
		"One":     "[false false true]",
		"Both":    "[false true true false true]",
		"Line":    "[false true]",
		"Unnamed": "[true true true]",
		"Again":   "[false true false]",
		"Generic": "[false true]",
		"Local":   "[false true]",
	}
	for m, eff := range results[0].Result.(*annot.Index).IfaceEffects {
		if got := fmt.Sprint(eff.NoEscape); got != want[m.Name()] {
			t.Errorf("%s promises %s, want %q", m.Name(), got, want[m.Name()])
		}
		delete(want, m.Name())
	}
	for name := range want {
		t.Errorf("%s promises nothing", name)
	}
}
