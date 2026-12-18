package errcheck

import (
	"fmt"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

func manyHoldersSrc(n int) string {
	var b strings.Builder
	b.WriteString("package scale\n\nimport \"io\"\n\ntype H struct{ w io.WriteCloser }\n\nfunc Big(")
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "h%d", i)
	}
	b.WriteString(" *H) {\n")
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "\t_, _ = h%d.w.Write(nil)\n\th%d.w.Close()\n", i, i)
	}
	b.WriteString("}\n")
	return b.String()
}

func manyStoresSrc(n int) string {
	var b strings.Builder
	b.WriteString("package scale\n\nimport \"io\"\n\ntype H struct{ w io.WriteCloser }\n\nfunc open() io.WriteCloser { return nil }\n\nfunc Big(h *H) {\n")
	for i := 0; i < n; i++ {
		b.WriteString("\th.w = open()\n")
	}
	b.WriteString("\t_, _ = h.w.Write(nil)\n\th.w.Close()\n}\n")
	return b.String()
}

func capKPlusOneSrc(k int) string {
	var b strings.Builder
	b.WriteString("package capcheck\n\nimport \"io\"\n\ntype H struct {\n")
	for i := 0; i < k+1; i++ {
		fmt.Fprintf(&b, "\tf%d io.WriteCloser\n", i)
	}
	b.WriteString("}\n\nfunc Big(h *H) {\n")
	for i := 0; i < k+1; i++ {
		fmt.Fprintf(&b, "\t_, _ = h.f%d.Write(nil)\n", i)
		if i < k {
			fmt.Fprintf(&b, "\th.f%d.Close() // want \"ERR005\"\n", i)
		} else {
			// Path K+1 exceeds maxTrackedPaths and falls back to tip keying (unreported).
			fmt.Fprintf(&b, "\th.f%d.Close()\n", i)
		}
	}
	b.WriteString("}\n")
	return b.String()
}

func TestPathVersionScaleCounters(t *testing.T) {
	t.Run("many-holders-linear", func(t *testing.T) {
		w1 := planWorkOf(t, manyHoldersSrc(256))
		w2 := planWorkOf(t, manyHoldersSrc(512))
		t.Logf("holders=256 work=%d, holders=512 work=%d", w1, w2)
		if float64(w2) > 2.2*float64(w1) {
			t.Fatalf("work grew super-linearly with holders: w(256)=%d, w(512)=%d", w1, w2)
		}
	})
	t.Run("many-stores-linear", func(t *testing.T) {
		w1 := planWorkOf(t, manyStoresSrc(256))
		w2 := planWorkOf(t, manyStoresSrc(512))
		t.Logf("stores=256 work=%d, stores=512 work=%d", w1, w2)
		if float64(w2) > 2.2*float64(w1) {
			t.Fatalf("work grew super-linearly with stores: w(256)=%d, w(512)=%d", w1, w2)
		}
	})
	t.Run("cap-K-plus-1-falls-back", func(t *testing.T) {
		dir, cleanup, err := analysistest.WriteFiles(map[string]string{
			"capcheck/a.go": capKPlusOneSrc(maxTrackedPaths),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		analysistest.Run(t, dir, Analyzer, "capcheck")
	})
}
