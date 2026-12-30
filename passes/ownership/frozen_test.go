package ownership_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/packages"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/internal/sharedstd"
	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

func writeTestFile(dir, rel, content string) error {
	p := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(content), 0o644)
}

func TestFrozenAndReadOnly(t *testing.T) {
	results := analysistest.Run(t, analysistest.TestData(), ownership.Analyzer, "frozencfg", "frozen")
	var gotFrozen, gotRO int
	for _, r := range results {
		st := r.Result.(*ownership.Stats)
		gotFrozen += st.Frozen
		gotRO += st.ReadOnly
		if st.UnsafeScope != 0 {
			t.Errorf("pkg %s: UnsafeScope = %d, want 0 (frozen/ro are checked claims, not hatches)", r.Pass.Pkg.Name(), st.UnsafeScope)
		}
	}
	if gotFrozen < 10 {
		t.Errorf("total Stats.Frozen = %d, want >= 10", gotFrozen)
	}
	if gotRO != 8 {
		t.Errorf("total Stats.ReadOnly = %d, want 8 (4 in frozencfg + 4 in frozen)", gotRO)
	}
}

// TestFrozenHidesNoRace checks that a //gosree:frozen or //gosree:ro claim the verifier passes, or does
// not see broken, leaves the reports the code has without it.
func TestFrozenHidesNoRace(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), ownership.Analyzer, "frozenattack")
}

// TestFrozenSharingIsProved checks that the exemption of a frozen value does not rest on a summary that saw no
// write: there are writes that none sees.
func TestFrozenSharingIsProved(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), ownership.Analyzer, "frozenproof")
}

func TestFrozenSharedReads(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), ownership.Analyzer, "frozenclean")
}

func TestFrozenFactGobRoundTrip(t *testing.T) {
	for _, want := range []ownership.FrozenFact{{}, {Frozen: true}, {Frozen: true, Alone: true}, {Frozen: true, Alone: true, ErrsOpen: true}} {
		data, err := want.GobEncode()
		if err != nil {
			t.Fatalf("GobEncode(%v): %v", want, err)
		}
		var out ownership.FrozenFact
		if err := out.GobDecode(data); err != nil {
			t.Fatalf("GobDecode(%v): %v", want, err)
		}
		if out != want {
			t.Errorf("round-trip got %v, want %v", out, want)
		}
	}
	for _, bad := range [][]byte{nil, {}, {8}, {0, 1}, {1, 2, 3}} {
		if err := (&ownership.FrozenFact{}).GobDecode(bad); err == nil {
			t.Errorf("accepted invalid %d-byte FrozenFact payload", len(bad))
		}
	}
}

func TestFrozenScalingLinear(t *testing.T) {
	if testing.Short() {
		t.Skip("scaling check skipped in -short mode")
	}
	gen := func(n int) string {
		var b strings.Builder
		b.WriteString("package p\n\ntype Cfg struct { Host string; Routes map[string]int }\n\nfunc F() {\n")
		for i := range n {
			fmt.Fprintf(&b, "\tc%d := &Cfg{Host: \"h\"}\n\tc%d.Routes = map[string]int{\"a\": %d}\n\t//gosree:frozen\n\tf%d := c%d\n\tgo func() { _ = f%d.Routes[\"a\"] }()\n", i, i, i, i, i, i)
		}
		b.WriteString("}\n")
		return b.String()
	}
	measure := func(n int) time.Duration {
		dir := t.TempDir()
		write := func(name, content string) {
			t.Helper()
			if err := writeTestFile(dir, name, content); err != nil {
				t.Fatal(err)
			}
		}
		write("go.mod", "module frozenscale\n\ngo 1.27\n")
		write("p/p.go", gen(n))
		cfg := &packages.Config{Mode: packages.LoadAllSyntax, Dir: dir}
		pkgs, err := sharedstd.Load(cfg, "./...")
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		g, err := sharedstd.Analyze([]*analysis.Analyzer{annot.Analyzer, ownership.Analyzer}, pkgs, nil)
		if err != nil {
			t.Fatal(err)
		}
		d := time.Since(start)
		for _, act := range g.Roots {
			if act.Err != nil {
				t.Fatalf("analyzer error: %v", act.Err)
			}
			if len(act.Diagnostics) != 0 {
				t.Fatalf("unexpected diagnostics at N=%d: %v", n, act.Diagnostics)
			}
		}
		return d
	}
	d1 := measure(50)
	d2 := measure(200)
	t.Logf("frozen local scaling: N=50 -> %v, N=200 -> %v (ratio %.2f)", d1, d2, float64(d2)/float64(max(d1, time.Millisecond)))
}
