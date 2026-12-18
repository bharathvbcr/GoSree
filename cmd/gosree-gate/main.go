// Command gosree-gate is a compiler gate interceptor for Go builds (go build -toolexec="gosree-gate").
//
// It intercepts compilation tool invocations before object files (.a / .o) are emitted.
// If the tool being executed is compile on user source files, GoSree static analysis passes
// (annot, unsafeban, ownership, borrow, errcheck) are executed in-process against the
// compilation unit. If safety findings or errors are detected, diagnostics are written to
// stderr and the process exits with status 3, aborting the build pipeline before object
// files can be generated.
//
// For non-compile tools (asm, link, cgo, buildid), version queries (-V, -V=full), verified
// standard library packages, or clean compilation units, it transparently delegates
// execution to the underlying tool.
package main

import (
	"os"

	"golang.org/x/tools/go/analysis"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/passes/borrow"
	"github.com/bharathvbcr/gosree/passes/errcheck"
	"github.com/bharathvbcr/gosree/passes/ownership"
	"github.com/bharathvbcr/gosree/passes/unsafeban"
	"github.com/bharathvbcr/gosree/pkg/gate"
)

func main() {
	cfg := gate.Config{
		Name: "gosree-gate",
		Analyzers: []*analysis.Analyzer{
			annot.Analyzer,
			unsafeban.Analyzer,
			ownership.Analyzer,
			borrow.Analyzer,
			errcheck.Analyzer,
		},
	}
	os.Exit(gate.Run(cfg, os.Args[1:]))
}
