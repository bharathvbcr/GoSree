// Package pipeline defines the GoSree analyzer pipeline and CLI exit-code
// contract shared by cmd/gosree and cmd/gosree-gate.
package pipeline

import (
	"golang.org/x/tools/go/analysis"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/passes/borrow"
	"github.com/bharathvbcr/gosree/passes/errcheck"
	"github.com/bharathvbcr/gosree/passes/ownership"
	"github.com/bharathvbcr/gosree/passes/unsafeban"
)

// Exit codes. multichecker and the standalone driver already use 0, 1 and 3;
// the others are listed so the contract is in one place.
const (
	ExitClean    = 0 // every package loaded, type-checked and analysed, and nothing was reported
	ExitFailed   = 1 // a package could not be loaded or type-checked, or an analyzer failed: no verdict
	ExitUsage    = 2 // a flag gosree does not accept, or one it refuses because it would change the verdict
	ExitFindings = 3 // every package was analysed and at least one finding was reported
)

// Analyzers returns the ordered list of GoSree analysis passes.
func Analyzers() []*analysis.Analyzer {
	return []*analysis.Analyzer{
		annot.Analyzer,
		unsafeban.Analyzer,
		ownership.Analyzer,
		borrow.Analyzer,
		errcheck.Analyzer,
	}
}
