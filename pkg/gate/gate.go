// Package gate implements a reusable, fail-closed Go compiler gate for
// `go build -toolexec`.
//
// It intercepts `compile` invocations before object files (.a / .o) are emitted,
// verifies standard library provenance without trusting user-authored //line
// directives, sanitizes GOFLAGS, and runs the configured go/analysis passes
// in-process with fail-closed error handling.
package gate

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"
)

// Exit codes for the compiler gate.
const (
	ExitClean    = 0 // clean analysis and underlying tool succeeded
	ExitFailed   = 1 // failed to start the underlying tool
	ExitUsage    = 2 // missing tool argument
	ExitFindings = 3 // safety findings detected or analysis halted fail-closed
)

// Config configures a compiler gate instance.
type Config struct {
	// Name is the binary name used in usage and diagnostic messages.
	Name string
	// Analyzers is the slice of analysis passes executed in-process on each
	// non-stdlib compilation unit.
	Analyzers []*analysis.Analyzer

	// Stdin, Stdout, and Stderr default to os.Stdin, os.Stdout, and os.Stderr.
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer

	// Goroot optionally overrides runtime.GOROOT() (primarily for testing).
	Goroot string
	// Env optionally overrides os.Environ() (primarily for testing).
	Env []string
}

func (c Config) name() string {
	if c.Name != "" {
		return c.Name
	}
	return "gate"
}

func (c Config) stdin() io.Reader {
	if c.Stdin != nil {
		return c.Stdin
	}
	return os.Stdin
}

func (c Config) stdout() io.Writer {
	if c.Stdout != nil {
		return c.Stdout
	}
	return os.Stdout
}

func (c Config) stderr() io.Writer {
	if c.Stderr != nil {
		return c.Stderr
	}
	return os.Stderr
}

func (c Config) goroot() string {
	if c.Goroot != "" {
		return c.Goroot
	}
	return runtime.GOROOT()
}

func (c Config) environ() []string {
	if c.Env != nil {
		return c.Env
	}
	return os.Environ()
}

// Run executes the gate for args (typically os.Args[1:]) and returns the process
// exit code.
func Run(cfg Config, args []string) int {
	if len(args) < 1 {
		fmt.Fprintf(cfg.stderr(), "Usage: %s <tool> [args...]\n", cfg.name())
		return ExitUsage
	}

	tool := args[0]
	toolArgs := args[1:]

	// 1. Only intercept compiler invocations; transparently pass through asm, link, cgo, etc.
	toolName := strings.TrimSuffix(filepath.Base(tool), ".exe")
	if toolName != "compile" {
		return execTool(cfg, tool, toolArgs)
	}

	// 2. Single-pass, flag-aware parse of compiler arguments.
	inv := ParseCompileArgs(toolArgs)

	// 3. Forward toolchain version queries (-V / -V=*) verbatim when no .go inputs exist.
	if inv.VersionQuery {
		return execTool(cfg, tool, toolArgs)
	}

	// 4. Forward compile invocations that have no positional .go files.
	if len(inv.GoFiles) == 0 {
		return execTool(cfg, tool, toolArgs)
	}

	// 5. Skip verified standard library compilation units.
	if IsStandardLibrary(inv, cfg.goroot()) {
		return execTool(cfg, tool, toolArgs)
	}

	// 6. Run unified fail-closed in-process analysis before invoking compile.
	if err := RunAnalysis(cfg, inv); err != nil {
		return ExitFindings
	}

	// 7. Clean analysis: execute the underlying compiler.
	return execTool(cfg, tool, toolArgs)
}

// RunAnalysis loads the compilation unit's Go files in-process with a sanitized
// environment and runs cfg.Analyzers, failing closed on any load error, empty
// package result, analyzer error, or diagnostic finding.
func RunAnalysis(cfg Config, inv CompileInvocation) error {
	if len(inv.GoFiles) == 0 {
		err := errors.New("no Go files to analyze")
		fmt.Fprintf(cfg.stderr(), "%s: %v\n", cfg.name(), err)
		return err
	}

	absFiles := make([]string, 0, len(inv.GoFiles))
	for _, f := range inv.GoFiles {
		abs, err := filepath.Abs(f)
		if err != nil {
			fmt.Fprintf(cfg.stderr(), "%s: failed to resolve path %q: %v\n", cfg.name(), f, err)
			return err
		}
		absFiles = append(absFiles, abs)
	}

	loadFiles, overlay, err := prepareLoadFiles(absFiles)
	if err != nil {
		fmt.Fprintf(cfg.stderr(), "%s: failed to prepare source files: %v\n", cfg.name(), err)
		return err
	}

	dir := selectLoadDir(absFiles, inv.OutputFile)
	pkgCfg := &packages.Config{
		Mode:    packages.LoadAllSyntax,
		Dir:     dir,
		Env:     CleanEnv(cfg.environ()),
		Overlay: overlay,
	}

	pkgs, err := packages.Load(pkgCfg, loadFiles...)
	if err != nil {
		fmt.Fprintf(cfg.stderr(), "%s: failed to load package: %v\n", cfg.name(), err)
		return err
	}
	if len(pkgs) == 0 {
		err := errors.New("no packages loaded")
		fmt.Fprintf(cfg.stderr(), "%s: %v\n", cfg.name(), err)
		return err
	}

	// Fail closed on any package load or type-checking error.
	var loadErrs int
	packages.Visit(pkgs, func(pkg *packages.Package) bool {
		for _, e := range pkg.Errors {
			loadErrs++
			fmt.Fprintf(cfg.stderr(), "%s: %v\n", cfg.name(), e)
		}
		return true
	}, nil)
	if loadErrs > 0 {
		return fmt.Errorf("package load reported %d error(s)", loadErrs)
	}

	graph, err := checker.Analyze(cfg.Analyzers, pkgs, nil)
	if err != nil {
		fmt.Fprintf(cfg.stderr(), "%s: analysis failed: %v\n", cfg.name(), err)
		return err
	}

	var diags int
	for _, act := range graph.Roots {
		if act.Err != nil {
			fmt.Fprintf(cfg.stderr(), "%s: %s error: %v\n", cfg.name(), act.Analyzer.Name, act.Err)
			return act.Err
		}
		for _, d := range act.Diagnostics {
			diags++
			pos := act.Package.Fset.Position(d.Pos)
			fmt.Fprintf(cfg.stderr(), "%s: %s\n", pos, d.Message)
		}
	}
	if diags > 0 {
		return errors.New("safety findings detected")
	}
	return nil
}

// maxSourceBytes caps reading a dash-prefixed source file for overlay mapping.
const maxSourceBytes = 32 * 1024 * 1024

// prepareLoadFiles maps any dash-prefixed .go filename (e.g. from `compile -- -evil.go`)
// to an in-memory overlay with a non-dash basename in the same directory so go/packages
// can load and analyze it rather than rejecting the leading '-'.
func prepareLoadFiles(absFiles []string) ([]string, map[string][]byte, error) {
	loadFiles := make([]string, len(absFiles))
	var overlay map[string][]byte
	for i, f := range absFiles {
		base := filepath.Base(f)
		if strings.HasPrefix(base, "-") {
			data, truncated, err := readBounded(f, maxSourceBytes)
			if err != nil {
				return nil, nil, err
			}
			if truncated {
				return nil, nil, fmt.Errorf("source file %q exceeds %d byte analysis limit", f, maxSourceBytes)
			}
			if overlay == nil {
				overlay = make(map[string][]byte)
			}
			safeName := fmt.Sprintf("gate_dash_%d_%s", i, strings.TrimLeft(base, "-"))
			safePath := filepath.Join(filepath.Dir(f), safeName)
			overlay[safePath] = data
			loadFiles[i] = safePath
		} else {
			loadFiles[i] = f
		}
	}
	return loadFiles, overlay, nil
}

// selectLoadDir picks the working directory for packages.Load. When a compilation
// unit mixes user source files with generated cgo files in the -o work directory,
// it prefers a user source file's directory so go.mod resolution succeeds.
func selectLoadDir(absFiles []string, outputFile string) string {
	var workDir string
	if outputFile != "" {
		if absOut, err := filepath.Abs(outputFile); err == nil {
			workDir = filepath.Dir(absOut)
		}
	}
	if workDir != "" {
		for _, f := range absFiles {
			if filepath.Dir(f) != workDir {
				return filepath.Dir(f)
			}
		}
	}
	return filepath.Dir(absFiles[0])
}

func execTool(cfg Config, tool string, args []string) int {
	cmd := exec.Command(tool, args...)
	cmd.Stdin = cfg.stdin()
	cmd.Stdout = cfg.stdout()
	cmd.Stderr = cfg.stderr()
	if err := cmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode()
		}
		fmt.Fprintf(cfg.stderr(), "%s: failed to execute %s: %v\n", cfg.name(), tool, err)
		return ExitFailed
	}
	return ExitClean
}
