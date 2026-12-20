package errcheck

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/internal/gusseterr"
)

type silentT struct{}

func (silentT) Errorf(string, ...any) {}

func runPassOnSrc(t *testing.T, src string) (*Summary, []analysis.Diagnostic) {
	t.Helper()
	dir := t.TempDir()
	pkgDir := filepath.Join(dir, "src", "p")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "p.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	results := analysistest.Run(silentT{}, dir, Analyzer, "p")
	if len(results) != 1 {
		t.Fatalf("expected 1 analysis result, got %d", len(results))
	}
	return results[0].Result.(*Summary), results[0].Diagnostics
}

// TestNamedResultErrorLoopNoUnsitedFindings verifies that functions with named error results
// captured by a defer closure and read in a loop produce Summary.FindingsUnsited == 0, while
// genuine unchecked overwrites on named error results are still reported at their source site.
func TestNamedResultErrorLoopNoUnsitedFindings(t *testing.T) {
	const src = `package p

import "errors"

var errAgain = errors.New("again")

func step() (int, error) { return 0, nil }

func cleanNamedResultLoop() (written int, err error) {
	defer func() {
		if err != nil {
			_ = err.Error()
		}
	}()
	for i := 0; i < 3; i++ {
		var n int
		n, err = step()
		written += n
		switch err {
		case nil:
			if n == 0 {
				return written, nil
			}
		case errAgain:
			continue
		default:
			return written, err
		}
	}
	return written, err
}

func genuineNamedResultOverwrite() (err error) {
	defer func() {
		_ = err
	}()
	_, err = step()
	_, err = step()
	return err
}
`
	summary, diags := runPassOnSrc(t, src)
	if summary.FindingsUnsited != 0 {
		t.Fatalf("Summary.FindingsUnsited = %d, want 0", summary.FindingsUnsited)
	}
	var err003 int
	for _, d := range diags {
		if d.Category == LostOrShadowedErr {
			err003++
			if !d.Pos.IsValid() {
				t.Errorf("ERR003 finding has invalid Pos: %q", d.Message)
			}
		}
	}
	if err003 != 1 {
		t.Fatalf("got %d ERR003 diagnostics, want 1 (the genuine overwrite); diags=%v", err003, diags)
	}
}

// TestCrossPackageAnyBoxedConcreteErr verifies that FuncFact.MayReturnBoxedNilConcrete propagates
// across package boundaries: may-nil concrete error pointers boxed in `any` report ERR004 at
// `.(error)` while proven non-nil and nil-guarded helpers stay silent.
func TestCrossPackageAnyBoxedConcreteErr(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), Analyzer, "erranyboxlib", "erranyboxuse")
}

// TestPathCapKPlusOne verifies that tracked paths are capped at K = gusseterr.MaxPathsPerFunc (128):
// paths 0..K-1 are tracked and reported, while path K stays untracked (unreported).
func TestPathCapKPlusOne(t *testing.T) {
	const maxPaths = gusseterr.MaxPathsPerFunc
	n := maxPaths + 1
	var b strings.Builder
	b.WriteString("package p\n\nimport \"io\"\n\ntype H struct {\n")
	for i := range n {
		fmt.Fprintf(&b, "\tw%d io.WriteCloser\n", i)
	}
	b.WriteString("}\n\nfunc f(h *H) {\n")
	for i := range n {
		fmt.Fprintf(&b, "\t_, _ = h.w%d.Write(nil)\n", i)
		fmt.Fprintf(&b, "\th.w%d.Close()\n", i)
	}
	b.WriteString("}\n")

	summary, diags := runPassOnSrc(t, b.String())
	if summary.FindingsUnsited != 0 {
		t.Fatalf("Summary.FindingsUnsited = %d, want 0", summary.FindingsUnsited)
	}
	if len(diags) != maxPaths {
		t.Fatalf("got %d ERR005 diagnostics for %d paths, want %d (capped at K=%d)", len(diags), n, maxPaths, maxPaths)
	}
}

// TestPathVersioningLinearWork confirms linear lowering work under planWork:
// work(2n) <= 2.2 * work(n) for n >= 256.
func TestPathVersioningLinearWork(t *testing.T) {
	buildSrc := func(n int) string {
		var b strings.Builder
		b.WriteString("package big\n\nimport \"io\"\n\ntype H struct{ w io.WriteCloser }\n\nfunc open() io.WriteCloser { return nil }\n\nfunc Big(h *H) {\n")
		for i := range n {
			fmt.Fprintf(&b, "\th.w = open()\n\t_, _ = h.w.Write(nil)\n\tif %d > 0 { h.w.Close() }\n", i)
		}
		b.WriteString("}\n")
		return b.String()
	}
	w256 := planWorkOf(t, buildSrc(256))
	w512 := planWorkOf(t, buildSrc(512))
	t.Logf("n=256 planWork=%d, n=512 planWork=%d, ratio=%.2f", w256, w512, float64(w512)/float64(w256))
	if float64(w512) > 2.2*float64(w256) {
		t.Fatalf("non-linear path versioning work: w(512)=%d > 2.2 * w(256)=%d", w512, w256)
	}
}
