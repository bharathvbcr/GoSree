// Command gosree-gate is a compiler gate interceptor for Go builds (go build -toolexec="gosree-gate").
//
// It salts `compile -V=full` with a deterministic gate fingerprint so gated builds never reuse
// ungated GOCACHE artifacts, and drives GoSree via go/analysis/unitchecker from `-importcfg`
// with a content-addressed sidecar `.vetx` fact cache.
//
// If safety findings or errors are detected, diagnostics are written to stderr and the process
// exits with status 3, aborting the build pipeline before object files can be generated.
//
// For non-compile tools (asm, link, cgo, buildid) and their version queries, genuine standard
// library units, explicitly skipped modules, or clean compilation units, it transparently
// delegates execution to the underlying tool.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/unitchecker"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/passes/borrow"
	"github.com/bharathvbcr/gosree/passes/errcheck"
	"github.com/bharathvbcr/gosree/passes/ownership"
	"github.com/bharathvbcr/gosree/passes/unsafeban"
)

const (
	exitClean    = 0
	exitFailed   = 1
	exitUsage    = 2
	exitFindings = 3
)

func gosreeAnalyzers() []*analysis.Analyzer {
	return []*analysis.Analyzer{
		annot.Analyzer,
		unsafeban.Analyzer,
		ownership.Analyzer,
		borrow.Analyzer,
		errcheck.Analyzer,
	}
}

func main() {
	// Internal in-process unitchecker entry point used when no external gosree binary is found.
	if os.Getenv(unitcheckerChildEnv) == "1" {
		analyzers := gosreeAnalyzers()
		if err := analysis.Validate(analyzers); err != nil {
			fmt.Fprintf(os.Stderr, "gosree-gate: invalid analyzers: %v\n", err)
			os.Exit(exitFailed)
		}
		if len(os.Args) != 2 {
			fmt.Fprintln(os.Stderr, "gosree-gate: internal unitchecker mode requires a single .cfg path")
			os.Exit(exitUsage)
		}
		unitchecker.Run(os.Args[1], analyzers)
		return
	}

	os.Exit(run(os.Args[1:]))
}

func run(rawArgs []string) int {
	if len(rawArgs) < 1 {
		fmt.Fprintln(os.Stderr, "Usage: gosree-gate <tool> [args...]")
		return exitUsage
	}

	tool := rawArgs[0]
	args := rawArgs[1:]

	// 1. Only intercept compiler tool invocations; transparently pass through asm, link, cgo, buildid, etc.
	//    (including their -V / -V=full version queries).
	toolName := strings.TrimSuffix(filepath.Base(tool), ".exe")
	if toolName != "compile" {
		return runTool(tool, args)
	}

	// 2. Load active policy and compute deterministic gate fingerprint (fail closed on policy error).
	pol, err := loadPolicy("")
	if err != nil {
		fmt.Fprintf(os.Stderr, "gosree-gate: %v\n", err)
		return exitFindings
	}
	selfBin, _ := os.Executable()
	gosreeBin := findGosreeBin()
	fingerprint, err := computeGateFingerprint(selfBin, gosreeBin, pol)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gosree-gate: %v\n", err)
		return exitFindings
	}

	// 3. Salt `compile -V` / `compile -V=full` so gated builds compute distinct GOCACHE ActionIDs.
	if isVersionQuery(args) {
		handleCompileVersionQuery(tool, args, fingerprint)
		return exitClean
	}

	// 4. Parse compiler arguments and extract Go source files.
	ca := parseCompileArgs(args)
	if len(ca.goFiles) == 0 {
		return runTool(tool, args)
	}

	// 5. Skip genuine standard library compilation units.
	if isStandardLibrary(args, ca.goFiles) {
		return runTool(tool, args)
	}

	// 6. Apply package policy (default: enforce).
	pkgPath := ca.pkgPath
	if pkgPath == "" {
		pkgPath = "main"
	}
	mode := pol.ModeFor(pkgPath)
	if mode == ModeSkip {
		return runTool(tool, args)
	}

	// 7. Execute GoSree via unitchecker with sidecar .vetx fact reuse.
	tmpDir, err := os.MkdirTemp("", "gosree-gate-unit-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "gosree-gate: failed to create temp dir: %v\n", err)
		return exitFindings
	}
	defer os.RemoveAll(tmpDir)

	cfgPath := filepath.Join(tmpDir, "unit.cfg")
	vetxOut := filepath.Join(tmpDir, "out.vetx")
	cacheDir := resolveCacheDir()
	vetxOnly := mode == ModeFactsOnly

	cfg, err := buildUnitcheckerConfig(ca, pol, fingerprint, cacheDir, vetxOut, vetxOnly)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gosree-gate: %v\n", err)
		return exitFindings
	}
	if err := writeUnitcheckerConfig(cfg, cfgPath); err != nil {
		fmt.Fprintf(os.Stderr, "gosree-gate: failed to write unitchecker config: %v\n", err)
		return exitFindings
	}

	if err := runUnitchecker(gosreeBin, cfgPath); err != nil {
		// Compilation halted: suppress object emission and abort the build.
		return exitFindings
	}

	// 8. Clean analysis (or facts-only export): execute the underlying compiler.
	code := runTool(tool, args)
	if code != exitClean {
		return code
	}

	// 9. Atomically commit exported .vetx facts to the sidecar cache.
	var archiveKey string
	if aid := actionIDPrefix(ca.buildID); aid != "" {
		archiveKey = "bid:" + aid
	} else if ca.outFile != "" {
		if k, err := readArchiveKey(ca.outFile); err == nil {
			archiveKey = k
		}
	}
	if archiveKey != "" {
		dst := vetxCachePath(cacheDir, fingerprint, pkgPath, archiveKey)
		if err := commitFileAtomic(vetxOut, dst); err != nil {
			fmt.Fprintf(os.Stderr, "gosree-gate: failed to cache facts for %s: %v\n", pkgPath, err)
			return exitFindings
		}
	}

	return exitClean
}

func isVersionQuery(args []string) bool {
	for _, a := range args {
		if a == "-V=full" || a == "-V" || strings.HasPrefix(a, "-V=") {
			return true
		}
	}
	return false
}

func findGosreeBin() string {
	if bin := os.Getenv("GOSREE_BIN"); bin != "" {
		if fi, err := os.Stat(bin); err == nil && !fi.IsDir() {
			return bin
		}
	}
	self, err := os.Executable()
	if err == nil {
		adj := filepath.Join(filepath.Dir(self), "gosree")
		if fi, err := os.Stat(adj); err == nil && !fi.IsDir() {
			return adj
		}
	}
	if p, err := exec.LookPath("gosree"); err == nil {
		return p
	}
	return ""
}

func cleanEnv() []string {
	var env []string
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "GOFLAGS=") {
			val := strings.TrimPrefix(e, "GOFLAGS=")
			var kept []string
			for _, f := range strings.Fields(val) {
				if !strings.HasPrefix(f, "-toolexec") {
					kept = append(kept, f)
				}
			}
			if len(kept) > 0 {
				env = append(env, "GOFLAGS="+strings.Join(kept, " "))
			}
		} else {
			env = append(env, e)
		}
	}
	return env
}

func runTool(tool string, args []string) int {
	cmd := exec.Command(tool, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode()
		}
		fmt.Fprintf(os.Stderr, "gosree-gate: failed to execute %s: %v\n", tool, err)
		return exitFailed
	}
	return exitClean
}
