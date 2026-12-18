// Command gosree-gate is a compiler gate interceptor for Go builds (go build -toolexec="gosree-gate").
//
// It runs as a thin -toolexec shim backed by an auto-started local analysis daemon
// (`gosree-gate --daemon`). For `compile -V=full` queries, it salts stdout with a deterministic
// gate fingerprint (gate binary + daemon binary + active policy) so ungated GOCACHE artifacts
// cannot bypass verification. For non-stdlib `compile` steps, it sends the package metadata,
// `-importcfg`, and source files over a per-cache-key Unix domain socket to the local daemon,
// which caches imported `go/types` packages from `.a` archives via `gcexportdata`, shares
// `go/analysis` facts in memory (and persists them to disk for incremental rebuilds), and runs
// all five GoSree analyzers (`annot`, `unsafeban`, `ownership`, `borrow`, `errcheck`) in-process.
//
// Exit codes:
//   - 0: clean analysis and underlying tool succeeded
//   - 1: underlying tool failed to execute
//   - 2: usage error
//   - 3: safety findings detected or analysis/daemon/policy failure (fail-closed)
package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	exitClean    = 0
	exitFailed   = 1
	exitUsage    = 2
	exitFindings = 3
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "Usage: gosree-gate <tool> [args...]")
		os.Exit(exitUsage)
	}

	// Hidden daemon subcommand auto-started by the shim.
	if os.Args[1] == "--daemon" {
		os.Exit(runDaemonCommand(os.Args[2:]))
	}

	tool := os.Args[1]
	args := os.Args[2:]
	toolName := strings.TrimSuffix(filepath.Base(tool), ".exe")

	// 1. Version queries: salt `compile` version queries so gated builds have distinct ActionIDs;
	// pass non-compile tool version queries through verbatim.
	if isVersionQuery(args) {
		if toolName == "compile" {
			execSaltedCompileVersion(tool, args)
		}
		execTool(tool, args)
	}

	// 2. Only intercept compiler tool invocations; transparently pass through asm, link, cgo, etc.
	if toolName != "compile" {
		execTool(tool, args)
	}

	// 3. Parse compile arguments.
	ca := parseCompileArgs(args)
	if len(ca.goFiles) == 0 {
		execTool(tool, args)
	}

	// 4. Skip genuine standard library compilation units (pure Go and hardened cgo check).
	if isStandardLibrary(args, ca.goFiles) {
		execTool(tool, args)
	}

	// 5. Load active third-party policy and compute deterministic gate fingerprint.
	workDir, _ := os.Getwd()
	policy, err := LoadPolicy(workDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gosree-gate: invalid policy configuration: %v\n", err)
		os.Exit(exitFindings)
	}

	mode := policy.ModeFor(ca.pkgPath)
	if mode == PolicySkip {
		execTool(tool, args)
	}

	selfBin, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "gosree-gate: locate executable: %v\n", err)
		os.Exit(exitFindings)
	}
	daemonBin, err := resolveDaemonBin(selfBin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gosree-gate: %v\n", err)
		os.Exit(exitFindings)
	}
	fp, err := computeGateFingerprint(selfBin, daemonBin, policy)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gosree-gate: compute fingerprint: %v\n", err)
		os.Exit(exitFindings)
	}
	paths, err := computeDaemonPaths(fp)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gosree-gate: prepare daemon paths: %v\n", err)
		os.Exit(exitFindings)
	}

	// Resolve source files and importcfg to absolute paths since the daemon runs detached.
	absGoFiles := make([]string, len(ca.goFiles))
	for i, f := range ca.goFiles {
		if abs, err := filepath.Abs(f); err == nil {
			absGoFiles[i] = abs
		} else {
			absGoFiles[i] = f
		}
	}
	importCfgPath := ca.importCfg
	if importCfgPath != "" {
		if abs, err := filepath.Abs(importCfgPath); err == nil {
			importCfgPath = abs
		}
	}

	req := AnalyzeRequest{
		PkgPath:    ca.pkgPath,
		Lang:       ca.lang,
		ActionID:   extractActionID(ca.buildID),
		ImportCfg:  importCfgPath,
		GoFiles:    absGoFiles,
		WorkDir:    workDir,
		PolicyMode: mode,
	}

	// 6. Send analysis request to the local daemon (fail-closed on any IPC/daemon error).
	resp, err := sendAnalyzeRequest(daemonBin, paths, fp, req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gosree-gate: analysis daemon error: %v\n", err)
		os.Exit(exitFindings)
	}
	for _, d := range resp.Diagnostics {
		fmt.Fprintln(os.Stderr, d)
	}
	if resp.Error != "" {
		fmt.Fprintln(os.Stderr, resp.Error)
	}
	if !resp.OK || resp.ExitCode != exitClean {
		os.Exit(exitFindings)
	}

	// 7. Clean analysis (or facts-only mode): transparently execute the underlying compiler.
	execTool(tool, args)
}

func isVersionQuery(args []string) bool {
	for _, a := range args {
		if a == "-V=full" || a == "-V" || strings.HasPrefix(a, "-V=") {
			return true
		}
	}
	return false
}

func execSaltedCompileVersion(tool string, args []string) {
	workDir, _ := os.Getwd()
	policy, err := LoadPolicy(workDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gosree-gate: invalid policy configuration: %v\n", err)
		os.Exit(exitFindings)
	}
	selfBin, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "gosree-gate: locate executable: %v\n", err)
		os.Exit(exitFindings)
	}
	daemonBin, err := resolveDaemonBin(selfBin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gosree-gate: %v\n", err)
		os.Exit(exitFindings)
	}
	fp, err := computeGateFingerprint(selfBin, daemonBin, policy)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gosree-gate: compute fingerprint: %v\n", err)
		os.Exit(exitFindings)
	}

	cmd := exec.Command(tool, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if stderr.Len() > 0 {
			os.Stderr.Write(stderr.Bytes())
		}
		if ee, ok := err.(*exec.ExitError); ok {
			os.Exit(ee.ExitCode())
		}
		fmt.Fprintf(os.Stderr, "gosree-gate: failed to execute %s: %v\n", tool, err)
		os.Exit(exitFailed)
	}
	if stderr.Len() > 0 {
		os.Stderr.Write(stderr.Bytes())
	}
	salted := saltVersionOutput(stdout.String(), fp)
	os.Stdout.WriteString(salted)
	os.Exit(exitClean)
}

type compileArgs struct {
	pkgPath   string
	lang      string
	importCfg string
	buildID   string
	goFiles   []string
}

// compileValueFlags lists Go `compile` flags that consume the following argument as their value.
var compileValueFlags = map[string]bool{
	"-D": true, "-I": true, "-o": true, "-p": true, "-trimpath": true,
	"-buildid": true, "-goversion": true, "-lang": true, "-importcfg": true,
	"-embedcfg": true, "-linkobj": true, "-symabis": true, "-asmhdr": true,
	"-cpuprofile": true, "-memprofile": true, "-traceprofile": true,
	"-blockprofile": true, "-mutexprofile": true, "-bench": true,
	"-pgoprofile": true, "-d": true, "-c": true, "-gcflags": true,
	"-installsuffix": true, "-dwarf": true, "-spectre": true,
}

func parseCompileArgs(args []string) compileArgs {
	var ca compileArgs
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			for _, rest := range args[i+1:] {
				if strings.HasSuffix(rest, ".go") {
					ca.goFiles = append(ca.goFiles, rest)
				}
			}
			break
		}
		if strings.HasPrefix(a, "-") {
			// Handle -flag=value form.
			if k, v, hasEq := strings.Cut(a, "="); hasEq {
				switch k {
				case "-p":
					ca.pkgPath = v
				case "-lang":
					ca.lang = v
				case "-importcfg":
					ca.importCfg = v
				case "-buildid":
					ca.buildID = v
				}
				continue
			}
			// Handle -flag value form.
			if compileValueFlags[a] && i+1 < len(args) {
				v := args[i+1]
				switch a {
				case "-p":
					ca.pkgPath = v
				case "-lang":
					ca.lang = v
				case "-importcfg":
					ca.importCfg = v
				case "-buildid":
					ca.buildID = v
				}
				i++
			}
			continue
		}
		if strings.HasSuffix(a, ".go") {
			ca.goFiles = append(ca.goFiles, a)
		}
	}
	return ca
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

func execTool(tool string, args []string) {
	cmd := exec.Command(tool, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			os.Exit(ee.ExitCode())
		}
		fmt.Fprintf(os.Stderr, "gosree-gate: failed to execute %s: %v\n", tool, err)
		os.Exit(exitFailed)
	}
	os.Exit(exitClean)
}
