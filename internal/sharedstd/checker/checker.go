// Package checker has the function of golang.org/x/tools/go/analysis/checker that tests here use, on
// top of package sharedstd.
package checker

import (
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"

	"github.com/bharathvbcr/gosree/internal/sharedstd"
)

// Analyze is sharedstd.Analyze.
func Analyze(analyzers []*analysis.Analyzer, pkgs []*packages.Package, opts *checker.Options) (*sharedstd.Graph, error) {
	return sharedstd.Analyze(analyzers, pkgs, opts)
}
