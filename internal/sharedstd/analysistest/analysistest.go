// Package analysistest has the functions of golang.org/x/tools/go/analysis/analysistest that tests
// here use, on top of package sharedstd.
package analysistest

import (
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/internal/sharedstd"
)

// Run is sharedstd.Run.
func Run(t analysistest.Testing, dir string, a *analysis.Analyzer, patterns ...string) []*sharedstd.Result {
	if t, ok := t.(testing.TB); ok {
		t.Helper()
	}
	return sharedstd.Run(t, dir, a, patterns...)
}

// WriteFiles writes files under src in a new directory, for use as a GOPATH.
func WriteFiles(files map[string]string) (dir string, cleanup func(), err error) {
	return analysistest.WriteFiles(files)
}

// TestData returns the absolute path of the directory testdata.
func TestData() string { return analysistest.TestData() }
