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
	"sort"
	"strings"
	"unicode"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/unitchecker"

	"github.com/bharathvbcr/gosree/internal/pipeline"
	"github.com/bharathvbcr/gosree/passes/unsafeban"
)

func main() {
	// Internal in-process unitchecker entry point used when no external gosree binary is found.
	if os.Getenv(unitcheckerChildEnv) == "1" {
		analyzers := pipeline.Analyzers()
		if err := analysis.Validate(analyzers); err != nil {
			fmt.Fprintf(os.Stderr, "gosree-gate: invalid analyzers: %v\n", err)
			os.Exit(pipeline.ExitFailed)
		}
		if len(os.Args) != 2 {
			fmt.Fprintln(os.Stderr, "gosree-gate: internal unitchecker mode requires a single .cfg path")
			os.Exit(pipeline.ExitUsage)
		}
		unitchecker.Run(os.Args[1], analyzers)
		return
	}

	os.Exit(run(os.Args[1:]))
}

func run(rawArgs []string) int {
	if len(rawArgs) < 1 {
		fmt.Fprintln(os.Stderr, "Usage: gosree-gate <tool> [args...]")
		return pipeline.ExitUsage
	}

	tool := rawArgs[0]
	args := rawArgs[1:]

	// 1. Intercept compile and cgo tool invocations; transparently pass through
	//    asm, link, buildid, etc. (including their -V / -V=full version queries).
	toolName := strings.TrimSuffix(filepath.Base(tool), ".exe")
	if toolName == "cgo" {
		ca := parseCgoArgs(args)
		code := runTool(tool, args)
		if code == pipeline.ExitClean && ca.isAttestationCandidate() {
			if fp := attestFingerprint(); fp != "" {
				attestCgoOutputs(ca, resolveAttestDir(), fp)
			}
		}
		return code
	}
	if toolName != "compile" {
		return runTool(tool, args)
	}

	// 2. Load active policy and compute deterministic gate fingerprint (fail closed on policy error).
	pol, err := loadPolicy("")
	if err != nil {
		fmt.Fprintf(os.Stderr, "gosree-gate: %v\n", err)
		return pipeline.ExitFindings
	}
	selfBin, _ := os.Executable()
	gosreeBin := findGosreeBin()
	fingerprint, err := computeGateFingerprint(selfBin, gosreeBin, pol)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gosree-gate: %v\n", err)
		return pipeline.ExitFindings
	}

	// 3. Parse compiler arguments before version-query dispatch so flag values like
	//    `-D -V` or `-trimpath -V` are never mistaken for version queries.
	ca := parseCompileArgs(args)

	// 4. Salt `compile -V` / `compile -V=full` only when no source files or output
	//    archive are specified, so gated builds compute distinct GOCACHE ActionIDs.
	if ca.versionQuery && len(ca.goFiles) == 0 && ca.outFile == "" {
		handleCompileVersionQuery(tool, args, fingerprint)
		return pipeline.ExitClean
	}

	if len(ca.goFiles) == 0 {
		return runTool(tool, args)
	}

	// 5. Skip genuine standard library compilation units.
	cacheDir := resolveCacheDir()
	if isStandardLibrary(ca, resolveAttestDir(), attestFingerprint()) {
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
		return pipeline.ExitFindings
	}
	defer os.RemoveAll(tmpDir)

	cfgPath := filepath.Join(tmpDir, "unit.cfg")
	vetxOut := filepath.Join(tmpDir, "out.vetx")
	vetxOnly := mode == ModeFactsOnly

	cfg, err := buildUnitcheckerConfig(ca, pol, fingerprint, cacheDir, vetxOut, vetxOnly)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gosree-gate: %v\n", err)
		return pipeline.ExitFindings
	}
	if err := writeUnitcheckerConfig(cfg, cfgPath); err != nil {
		fmt.Fprintf(os.Stderr, "gosree-gate: failed to write unitchecker config: %v\n", err)
		return pipeline.ExitFindings
	}

	unitErr := runUnitchecker(gosreeBin, cfgPath)
	excludedDiags := 0
	if !vetxOnly {
		excludedDiags = scanExcludedSiblingFiles(ca.goFiles)
	}
	if unitErr != nil || excludedDiags > 0 {
		// Compilation halted: suppress object emission and abort the build.
		return pipeline.ExitFindings
	}

	// 8. Clean analysis (or facts-only export): execute the underlying compiler.
	code := runTool(tool, args)
	if code != pipeline.ExitClean {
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
			return pipeline.ExitFindings
		}
	}

	return pipeline.ExitClean
}

// attestFingerprint keys cgo attestations. It covers the gate binary only: cmd/go runs cgo in
// $GOROOT/src/<pkg> but compile in the user's directory, so a relative GOSREE_GATE_POLICY or
// GOSREE_BIN would give the two steps different keys. Neither setting affects what an attestation
// states, which is that this gate saw cgo generate the file from GOROOT sources.
func attestFingerprint() string {
	selfBin, err := os.Executable()
	if err != nil {
		return ""
	}
	fp, err := computeGateFingerprint(selfBin, "", defaultPolicy())
	if err != nil {
		return ""
	}
	return fp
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

func isSpaceByte(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

// splitQuoted splits s using cmd/go's internal/quoted rules: fields are separated
// by ASCII whitespace, and single- or double-quoted tokens are kept intact without
// unescaping.
func splitQuoted(s string) ([]string, error) {
	var f []string
	for len(s) > 0 {
		for len(s) > 0 && isSpaceByte(s[0]) {
			s = s[1:]
		}
		if len(s) == 0 {
			break
		}
		if s[0] == '"' || s[0] == '\'' {
			quote := s[0]
			s = s[1:]
			i := 0
			for i < len(s) && s[i] != quote {
				i++
			}
			if i >= len(s) {
				return nil, fmt.Errorf("unterminated %c string", quote)
			}
			f = append(f, s[:i])
			s = s[i+1:]
			continue
		}
		i := 0
		for i < len(s) && !isSpaceByte(s[i]) {
			i++
		}
		f = append(f, s[:i])
		s = s[i:]
	}
	return f, nil
}

// joinQuoted joins tokens into a string parseable by splitQuoted, quoting tokens
// that contain whitespace or quotes.
func joinQuoted(args []string) (string, error) {
	var buf []byte
	for i, arg := range args {
		if i > 0 {
			buf = append(buf, ' ')
		}
		var sawSpace, sawSingleQuote, sawDoubleQuote bool
		for _, c := range arg {
			switch {
			case c > unicode.MaxASCII:
				continue
			case isSpaceByte(byte(c)):
				sawSpace = true
			case c == '\'':
				sawSingleQuote = true
			case c == '"':
				sawDoubleQuote = true
			}
		}
		switch {
		case !sawSpace && !sawSingleQuote && !sawDoubleQuote:
			buf = append(buf, arg...)
		case !sawSingleQuote:
			buf = append(buf, '\'')
			buf = append(buf, arg...)
			buf = append(buf, '\'')
		case !sawDoubleQuote:
			buf = append(buf, '"')
			buf = append(buf, arg...)
			buf = append(buf, '"')
		default:
			return "", fmt.Errorf("argument %q contains both single and double quotes", arg)
		}
	}
	return string(buf), nil
}

func sanitizeGOFLAGS(val string) string {
	fields, err := splitQuoted(val)
	if err != nil {
		return ""
	}
	var kept []string
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		if f == "-toolexec" || f == "--toolexec" {
			i++ // drop the following value token too
			continue
		}
		if strings.HasPrefix(f, "-toolexec=") || strings.HasPrefix(f, "--toolexec=") {
			continue
		}
		kept = append(kept, f)
	}
	if len(kept) == 0 {
		return ""
	}
	joined, err := joinQuoted(kept)
	if err != nil {
		return strings.Join(kept, " ")
	}
	return joined
}

func cleanEnv() []string {
	var env []string
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "GOFLAGS=") {
			if sanitized := sanitizeGOFLAGS(strings.TrimPrefix(e, "GOFLAGS=")); sanitized != "" {
				env = append(env, "GOFLAGS="+sanitized)
			}
		} else {
			env = append(env, e)
		}
	}
	return env
}

// scanExcludedSiblingFiles scans build-excluded .go files (behind //go:build constraints,
// GOOS/GOARCH suffixes, or ignore tags) in the package directories of goFiles for SAFE001
// escape hatches, writing any diagnostics to stderr and returning the finding count.
func scanExcludedSiblingFiles(goFiles []string) int {
	byDir := make(map[string]map[string]bool)
	hasTest := make(map[string]bool)
	for _, f := range goFiles {
		abs, err := filepath.Abs(f)
		if err != nil {
			abs = f
		}
		dir := filepath.Dir(abs)
		if byDir[dir] == nil {
			byDir[dir] = make(map[string]bool)
		}
		byDir[dir][filepath.Base(abs)] = true
		if strings.HasSuffix(abs, "_test.go") {
			hasTest[dir] = true
		}
	}
	dirs := make([]string, 0, len(byDir))
	for d := range byDir {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)

	seen := make(map[string]bool)
	var diags int
	for _, dir := range dirs {
		excluded, err := unsafeban.DiscoverExcludedFiles(dir, byDir[dir], hasTest[dir])
		if err != nil {
			continue
		}
		for _, ef := range excluded {
			if seen[ef] {
				continue
			}
			seen[ef] = true
			findings, err := unsafeban.ScanExcludedFile(ef)
			if err != nil {
				continue
			}
			for _, f := range findings {
				diags++
				fmt.Fprintf(os.Stderr, "%s:%d:%d: %s\n", f.Filename, f.Line, f.Column, f.Message)
			}
		}
	}
	return diags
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
		return pipeline.ExitFailed
	}
	return pipeline.ExitClean
}
