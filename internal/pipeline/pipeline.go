// Package pipeline defines the canonical GoSree analyzer pipeline and CLI
// exit-code contract shared across GoSree command binaries.
package pipeline

import (
	"golang.org/x/tools/go/analysis"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/internal/annot/stale"
	"github.com/bharathvbcr/gosree/passes/borrow"
	"github.com/bharathvbcr/gosree/passes/errcheck"
	"github.com/bharathvbcr/gosree/passes/ownership"
	"github.com/bharathvbcr/gosree/passes/syncproto"
	"github.com/bharathvbcr/gosree/passes/unsafeban"
	gussetanalyzers "github.com/bharathvbcr/gusset/tools/gussetvet/analyzers"
)

// Exit codes shared by GoSree CLI binaries. multichecker and the standalone
// driver already use 0, 1, and 3; all four are defined here so the contract
// lives in one place.
const (
	ExitClean    = 0 // every package loaded, type-checked and analysed, and nothing was reported
	ExitFailed   = 1 // a package could not be loaded or type-checked, or an analyzer failed: no verdict
	ExitUsage    = 2 // a flag gosree does not accept, or one it refuses because it would change the verdict
	ExitFindings = 3 // every package was analysed and at least one finding was reported
)

// Analyzers returns the canonical ordered list of GoSree analysis passes.
func Analyzers() []*analysis.Analyzer {
	return []*analysis.Analyzer{
		annot.Analyzer,
		unsafeban.Analyzer,
		ownership.Analyzer,
		borrow.Analyzer,
		errcheck.Analyzer,
		syncproto.Analyzer,
		stale.Analyzer,
		gussetanalyzers.R4Analyzer,
		gussetanalyzers.R5Analyzer,
		gussetanalyzers.R6Analyzer,
	}
}
