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
		"All":     "[true true true] [false false false]",
		"One":     "[false false false] [false false true]",
		"Both":    "[false true true false false] [false true false false false]",
		"Line":    "[false true] [false false]",
		"Unnamed": "[false false false] [true true true]",
		"Again":   "[false false false] [false true false]",
		"Generic": "[false false] [false true]",
		"Local":   "[false true] [false false]",
	}
	for m, eff := range results[0].Result.(*annot.Index).IfaceEffects {
		if got := fmt.Sprint(eff.NoEscape, eff.ReadOnly); got != want[m.Name()] {
			t.Errorf("%s promises %s, want %q", m.Name(), got, want[m.Name()])
		}
		delete(want, m.Name())
	}
	for name := range want {
		t.Errorf("%s promises nothing", name)
	}
}
