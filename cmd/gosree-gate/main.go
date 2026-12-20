// Command gosree-gate is a compiler gate interceptor for Go builds (go build -toolexec="gosree-gate").
//
// It delegates to pkg/gate with GoSree's canonical analyzer pipeline (pipeline.Analyzers()).
// It salts `compile -V=full` with a deterministic gate fingerprint so gated builds never reuse
// ungated GOCACHE artifacts, verifies standard library provenance without trusting //line
// directives, and drives GoSree via go/analysis/unitchecker from `-importcfg` with a
// content-addressed sidecar `.vetx` fact cache.
//
// If safety findings or errors are detected, diagnostics are written to stderr and the process
// exits with status 3, aborting the build pipeline before object files can be generated.
//
// For non-compile tools (asm, link, cgo, buildid) and their version queries, verified standard
// library units, explicitly skipped modules, or clean compilation units, it transparently
// delegates execution to the underlying tool.
package main

import (
	"os"

	"github.com/bharathvbcr/gosree/internal/pipeline"
	"github.com/bharathvbcr/gosree/pkg/gate"
)

func main() {
	cfg := gate.Config{
		Name:            "gosree-gate",
		Analyzers:       pipeline.Analyzers(),
		ExternalBinEnv:  "GOSREE_BIN",
		ExternalBinName: "gosree",
	}
	os.Exit(gate.Run(cfg, os.Args[1:]))
}
