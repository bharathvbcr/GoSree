package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	builtGateOnce sync.Once
	gateBinPath   string
	gosreeBinPath string
	buildGateErr  error
)

func getGateAndGosreeBins(t *testing.T) (string, string) {
	t.Helper()
	builtGateOnce.Do(func() {
		tmpDir, err := os.MkdirTemp("", "gosree-gate-test-*")
		if err != nil {
			buildGateErr = err
			return
		}
		repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
		if err != nil {
			buildGateErr = err
			return
		}
		gosreeBinPath = filepath.Join(tmpDir, "gosree")
		gateBinPath = filepath.Join(tmpDir, "gosree-gate")

		// Build gosree
		cmd1 := exec.Command("go", "build", "-o", gosreeBinPath, "./cmd/gosree")
		cmd1.Dir = repoRoot
		if out, err := cmd1.CombinedOutput(); err != nil {
			buildGateErr = err
			t.Logf("build gosree failed: %s", string(out))
			return
		}

		// Build gosree-gate
		cmd2 := exec.Command("go", "build", "-o", gateBinPath, "./cmd/gosree-gate")
		cmd2.Dir = repoRoot
		if out, err := cmd2.CombinedOutput(); err != nil {
			buildGateErr = err
			t.Logf("build gosree-gate failed: %s", string(out))
			return
		}
	})
	if buildGateErr != nil {
		t.Fatalf("setup failed: %v", buildGateErr)
	}
	return gateBinPath, gosreeBinPath
}

func getGoCompileTool(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("go", "tool", "-n", "compile").CombinedOutput()
	if err != nil {
		t.Fatalf("failed to locate go tool compile: %v\noutput: %s", err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func runGate(t *testing.T, env []string, dir string, args ...string) (string, string, int) {
	t.Helper()
	gateBin, gosreeBin := getGateAndGosreeBins(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	cmd := exec.CommandContext(ctx, gateBin, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(), "GOSREE_BIN="+gosreeBin)
	cmd.Env = append(cmd.Env, env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			t.Fatalf("command failed to start: %v", err)
		}
	}
	return stdout.String(), stderr.String(), code
}

func TestGateNoArgs(t *testing.T) {
	_, stderr, code := runGate(t, nil, "")
	if code != 2 {
		t.Fatalf("expected exit code 2 on empty invocation, got %d", code)
	}
	if !strings.Contains(stderr, "Usage: gosree-gate") {
		t.Errorf("expected usage message on stderr, got: %s", stderr)
	}
}

func TestGatePassthroughNonCompile(t *testing.T) {
	stdout, stderr, code := runGate(t, nil, "", "echo", "passthrough test")
	if code != 0 {
		t.Fatalf("expected exit 0 for echo passthrough, got %d\nstderr: %s", code, stderr)
	}
	if !strings.Contains(stdout, "passthrough test") {
		t.Errorf("expected echo output on stdout, got: %s", stdout)
	}
}

func TestGatePassthroughCompilerVersion(t *testing.T) {
	compileTool := getGoCompileTool(t)
	// Query version directly from compiler
	wantRaw, err := exec.Command(compileTool, "-V=full").CombinedOutput()
	if err != nil {
		t.Fatalf("failed to run compile -V=full: %v", err)
	}

	stdout, stderr, code := runGate(t, nil, "", compileTool, "-V=full")
	if code != 0 {
		t.Fatalf("expected exit 0 for compile -V=full, got %d\nstderr: %s", code, stderr)
	}
	if stdout == string(wantRaw) {
		t.Fatalf("expected compile -V=full output to be salted, got verbatim %q", stdout)
	}
	if !strings.HasPrefix(stdout, strings.TrimSpace(string(wantRaw))) && !strings.Contains(stdout, "buildID=") {
		t.Errorf("salted version output has unexpected format:\ngot:  %q\nbase: %q", stdout, string(wantRaw))
	}

	// Policy changes must produce a different salted -V=full output.
	stdoutPolicy, stderrPolicy, codePolicy := runGate(t, []string{"GOSREE_GATE_POLICY=example.com/thirdparty=facts-only"}, "", compileTool, "-V=full")
	if codePolicy != 0 {
		t.Fatalf("expected exit 0 with policy env, got %d\nstderr: %s", codePolicy, stderrPolicy)
	}
	if stdoutPolicy == stdout {
		t.Errorf("expected compile -V=full salt to change when policy changes, both were %q", stdout)
	}
}

func TestSaltVersionOutput_ReleaseAndDevel(t *testing.T) {
	fp1 := "111122223333444455556666"
	fp2 := "aaaabbbbccccddddeeeeffff"

	// Release toolchain: appends gosree=<fp> token
	relIn := "compile version go1.27.0\n"
	relOut1 := saltVersionOutput(relIn, fp1)
	relOut2 := saltVersionOutput(relIn, fp2)
	if relOut1 != "compile version go1.27.0 gosree="+fp1+"\n" {
		t.Errorf("unexpected release salted output: %q", relOut1)
	}
	if relOut1 == relOut2 {
		t.Errorf("expected distinct release outputs for different fingerprints")
	}

	// Devel toolchain: folds salt into trailing buildID= content ID while preserving structure
	develIn := "compile version devel go1.27-abc123 X:regabi buildID=act1/mid2/origContent\n"
	develOut1 := saltVersionOutput(develIn, fp1)
	develOut2 := saltVersionOutput(develIn, fp2)
	fields := strings.Fields(develOut1)
	if len(fields) != 6 || fields[0] != "compile" || fields[1] != "version" || fields[2] != "devel" {
		t.Fatalf("unexpected devel fields: %q", develOut1)
	}
	if !strings.HasPrefix(fields[5], "buildID=act1/mid2/") {
		t.Errorf("expected devel buildID prefix preserved, got %q", fields[5])
	}
	if fields[5] == "buildID=act1/mid2/origContent" {
		t.Errorf("expected devel buildID content ID to be salted, got unchanged %q", fields[5])
	}
	if develOut1 == develOut2 {
		t.Errorf("expected distinct devel outputs for different fingerprints")
	}
	if !strings.HasSuffix(develOut1, "\n") {
		t.Errorf("expected trailing newline preserved, got %q", develOut1)
	}
}

func TestPolicyParsingAndMatching(t *testing.T) {
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, ".gosree-gate.json")
	cfgJSON := `{
		"default": "enforce",
		"rules": [
			{"prefix": "github.com/vendor", "mode": "facts-only"},
			{"prefix": "github.com/vendor/sub", "mode": "skip"}
		]
	}`
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv(envPolicyFile, "")
	t.Setenv(envPolicy, "")

	p, err := LoadPolicy(tmpDir)
	if err != nil {
		t.Fatalf("LoadPolicy failed: %v", err)
	}
	if got := p.ModeFor("example.com/app"); got != PolicyEnforce {
		t.Errorf("default mode = %q, want enforce", got)
	}
	if got := p.ModeFor("github.com/vendor/pkg"); got != PolicyFactsOnly {
		t.Errorf("vendor mode = %q, want facts-only", got)
	}
	if got := p.ModeFor("github.com/vendor/sub/leaf"); got != PolicySkip {
		t.Errorf("longest-prefix mode = %q, want skip", got)
	}
	// Prefix boundary check: github.com/vendor2 must not match github.com/vendor
	if got := p.ModeFor("github.com/vendor2/pkg"); got != PolicyEnforce {
		t.Errorf("non-matching prefix mode = %q, want enforce", got)
	}

	// Env var overrides file rule
	t.Setenv(envPolicy, "github.com/vendor/sub=enforce,golang.org/x/sys=skip")
	p2, err := LoadPolicy(tmpDir)
	if err != nil {
		t.Fatalf("LoadPolicy with env failed: %v", err)
	}
	if got := p2.ModeFor("github.com/vendor/sub/leaf"); got != PolicyEnforce {
		t.Errorf("env override mode = %q, want enforce", got)
	}
	if got := p2.ModeFor("golang.org/x/sys/unix"); got != PolicySkip {
		t.Errorf("env added rule mode = %q, want skip", got)
	}
	if p.Hash() == p2.Hash() {
		t.Errorf("expected policy hash to change after env override")
	}

	// Fail closed on invalid mode
	t.Setenv(envPolicy, "github.com/foo=bogus")
	if _, err := LoadPolicy(tmpDir); err == nil {
		t.Errorf("expected error on invalid policy mode")
	}
}

func TestIsStandardLibrary_CgoHardened(t *testing.T) {
	goroot := runtime.GOROOT()
	if goroot == "" {
		t.Skip("GOROOT not available")
	}
	netSrc := filepath.Join(goroot, "src", "net", "net.go")
	if _, err := os.Stat(netSrc); err != nil {
		t.Skipf("stdlib net/net.go not found: %v", err)
	}

	tmpDir := t.TempDir()
	stdCgo1 := filepath.Join(tmpDir, "cgo_unix.cgo1.go")
	stdCgo1Body := "//line " + netSrc + ":1:1\npackage net\n//line :1\n//line cgo-generated-wrappers:1\nfunc cgoHelper() {}\n"
	if err := os.WriteFile(stdCgo1, []byte(stdCgo1Body), 0o644); err != nil {
		t.Fatal(err)
	}
	gotypes := filepath.Join(tmpDir, "_cgo_gotypes.go")
	if err := os.WriteFile(gotypes, []byte("// Code generated by cmd/cgo; DO NOT EDIT.\npackage net\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	stdNetArgs := []string{"-std", "-p", "net"}

	// Case 1: Genuine cgo stdlib unit (GOROOT file + verified .cgo1.go + _cgo_gotypes.go in same dir)
	if !isStandardLibrary(stdNetArgs, []string{netSrc, stdCgo1, gotypes}) {
		t.Error("expected genuine cgo stdlib unit to be accepted")
	}

	// Case 2: Mixed unit with stdlib .cgo1.go + non-GOROOT .go file MUST be rejected
	evilFile := filepath.Join(tmpDir, "evil.go")
	if err := os.WriteFile(evilFile, []byte("package net\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if isStandardLibrary(stdNetArgs, []string{stdCgo1, gotypes, evilFile}) {
		t.Error("expected mixed cgo stdlib + non-GOROOT .go file to be rejected")
	}

	// Case 3: .cgo1.go with first //line in GOROOT and second //line outside GOROOT MUST be rejected
	mixedCgo1 := filepath.Join(tmpDir, "mixed.cgo1.go")
	mixedBody := "//line " + netSrc + ":1:1\npackage net\n//line " + evilFile + ":10:1\nfunc bad() {}\n"
	if err := os.WriteFile(mixedCgo1, []byte(mixedBody), 0o644); err != nil {
		t.Fatal(err)
	}
	if isStandardLibrary(stdNetArgs, []string{mixedCgo1, gotypes}) {
		t.Error("expected .cgo1.go with non-GOROOT second //line directive to be rejected")
	}

	// Case 4: .cgo1.go with only synthetic //line directives MUST be rejected
	synthOnly := filepath.Join(tmpDir, "synth.cgo1.go")
	if err := os.WriteFile(synthOnly, []byte("//line :1\npackage net\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if isStandardLibrary(stdNetArgs, []string{synthOnly, gotypes}) {
		t.Error("expected .cgo1.go with only synthetic //line directives to be rejected")
	}

	// Case 5: Standalone _cgo_gotypes.go without verified .cgo1.go MUST be rejected
	if isStandardLibrary(stdNetArgs, []string{gotypes}) {
		t.Error("expected standalone _cgo_gotypes.go without .cgo1.go to be rejected")
	}
}

func TestDaemonConcurrentRequestsAndIdleShutdown(t *testing.T) {
	gateBin, _ := getGateAndGosreeBins(t)
	tmpDir := t.TempDir()

	cleanFile := filepath.Join(tmpDir, "clean.go")
	if err := os.WriteFile(cleanFile, []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Use isolated GOCACHE and short idle timeout so we don't interfere with other tests.
	t.Setenv("GOCACHE", filepath.Join(tmpDir, "gocache"))
	t.Setenv(envIdleTimeout, "400ms")

	fp := "testfingerprint123456789"
	paths, err := computeDaemonPaths(fp)
	if err != nil {
		t.Fatalf("computeDaemonPaths failed: %v", err)
	}

	// Fire 12 concurrent requests against the same socket; all must succeed and share one daemon PID.
	const workers = 12
	pids := make([]int, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			resp, err := sendAnalyzeRequest(gateBin, paths, fp, AnalyzeRequest{
				PkgPath:    "main",
				GoFiles:    []string{cleanFile},
				WorkDir:    tmpDir,
				PolicyMode: PolicyEnforce,
			})
			if err != nil {
				errs[idx] = err
				return
			}
			if !resp.OK || resp.ExitCode != 0 {
				errs[idx] = os.ErrInvalid
				return
			}
			pids[idx] = resp.DaemonPID
		}(i)
	}
	wg.Wait()

	firstPID := pids[0]
	if firstPID == 0 {
		t.Fatalf("expected non-zero daemon PID, first err=%v", errs[0])
	}
	for i := range workers {
		if errs[i] != nil {
			t.Fatalf("worker %d failed: %v", i, errs[i])
		}
		if pids[i] != firstPID {
			t.Errorf("worker %d used daemon PID %d, want shared PID %d", i, pids[i], firstPID)
		}
	}

	// Verify socket permissions are 0600.
	if fi, err := os.Stat(paths.socketPath); err == nil {
		if perm := fi.Mode().Perm(); perm != 0o600 {
			t.Errorf("socket permissions = %#o, want 0600", perm)
		}
	}

	// Wait for idle timeout to shut down the daemon and remove its socket.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(paths.socketPath); os.IsNotExist(err) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if _, err := os.Stat(paths.socketPath); !os.IsNotExist(err) {
		t.Fatalf("expected socket %s to be removed after idle timeout", paths.socketPath)
	}

	// Subsequent request must cleanly auto-start a new daemon with a different PID.
	resp2, err := sendAnalyzeRequest(gateBin, paths, fp, AnalyzeRequest{
		PkgPath:    "main",
		GoFiles:    []string{cleanFile},
		WorkDir:    tmpDir,
		PolicyMode: PolicyEnforce,
	})
	if err != nil {
		t.Fatalf("post-idle request failed: %v", err)
	}
	if !resp2.OK || resp2.DaemonPID == 0 || resp2.DaemonPID == firstPID {
		t.Errorf("expected fresh daemon PID after idle shutdown; first=%d, second=%d, ok=%v", firstPID, resp2.DaemonPID, resp2.OK)
	}
}

func TestGateFailClosedWhenDaemonUnavailable(t *testing.T) {
	compileTool := getGoCompileTool(t)
	tmpDir := t.TempDir()
	cleanFile := filepath.Join(tmpDir, "clean.go")
	if err := os.WriteFile(cleanFile, []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outObj := filepath.Join(tmpDir, "_pkg_.a")
	_, stderr, code := runGate(t, []string{envDaemonBin + "=" + filepath.Join(tmpDir, "missing-daemon")}, tmpDir,
		compileTool, "-p", "main", "-o", outObj, cleanFile)
	if code != exitFindings {
		t.Fatalf("expected fail-closed exit 3 when daemon binary is missing, got %d\nstderr: %s", code, stderr)
	}
	if _, err := os.Stat(outObj); !os.IsNotExist(err) {
		t.Fatalf("expected no object file %s when daemon fails to start", outObj)
	}
}

func TestGatePassthroughStdlib(t *testing.T) {
	compileTool := getGoCompileTool(t)
	// Invocations with -std must not be intercepted by static analysis
	stdout, stderr, code := runGate(t, nil, "", compileTool, "-std", "-V=full")
	if code != 0 {
		t.Fatalf("expected exit 0 for -std compile passthrough, got %d\nstderr: %s\nstdout: %s", code, stderr, stdout)
	}
}

func TestGateInterceptHaltOnFindings(t *testing.T) {
	compileTool := getGoCompileTool(t)
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("failed to resolve repo root: %v", err)
	}

	tmpDir := t.TempDir()
	outObj := filepath.Join(tmpDir, "_pkg_.a")
	vulnSource := filepath.Join(repoRoot, "passes", "unsafeban", "testdata", "src", "u", "u.go")

	_, stderr, code := runGate(t, nil, repoRoot, compileTool, "-o", outObj, "-p", "u", vulnSource)
	if code != 3 {
		t.Fatalf("expected exit code 3 (halt on findings), got %d\nstderr: %s", code, stderr)
	}
	if !strings.Contains(stderr, "SAFE001") {
		t.Errorf("expected SAFE001 diagnostic on stderr, got:\n%s", stderr)
	}

	// Verify that the compiler was aborted BEFORE creating the object file
	if _, err := os.Stat(outObj); !os.IsNotExist(err) {
		t.Errorf("expected object file %s to NOT be created, but it exists", outObj)
	}
}

func TestGateCleanPackagePasses(t *testing.T) {
	compileTool := getGoCompileTool(t)
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("failed to resolve repo root: %v", err)
	}

	tmpDir := t.TempDir()
	cleanFile := filepath.Join(tmpDir, "clean.go")
	if err := os.WriteFile(cleanFile, []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatalf("failed to write clean file: %v", err)
	}

	outObj := filepath.Join(tmpDir, "_pkg_.a")
	_, stderr, code := runGate(t, nil, repoRoot, compileTool, "-p", "main", "-complete", "-pack", "-o", outObj, cleanFile)
	if code != 0 {
		t.Fatalf("expected clean package to compile and exit 0, got %d\nstderr: %s", code, stderr)
	}

	// Verify that the compiler ran and emitted the object file
	if fi, err := os.Stat(outObj); err != nil || fi.Size() == 0 {
		t.Errorf("expected object file %s to exist with non-zero size, err: %v", outObj, err)
	}
}

// TestGateEvasionStdFlagRejectedOnUserCode verifies that passing -std to the compiler
// tool invocation does not bypass static analysis when compiling user code.
func TestGateEvasionStdFlagRejectedOnUserCode(t *testing.T) {
	compileTool := getGoCompileTool(t)
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("failed to resolve repo root: %v", err)
	}

	tmpDir := t.TempDir()
	outObj := filepath.Join(tmpDir, "_pkg_.a")
	vulnSource := filepath.Join(repoRoot, "passes", "unsafeban", "testdata", "src", "u", "u.go")

	// Direct compiler invocation with -std on a user source file MUST NOT bypass analysis
	_, stderr, code := runGate(t, nil, repoRoot, compileTool, "-std", "-o", outObj, "-p", "u", vulnSource)
	if code != 3 {
		t.Fatalf("gate breached: expected exit code 3 (halt on findings) with -std, got %d\nstderr: %s", code, stderr)
	}
	if !strings.Contains(stderr, "SAFE001") {
		t.Errorf("expected SAFE001 diagnostic on stderr, got:\n%s", stderr)
	}

	// Verify that the compiler was aborted BEFORE creating the object file
	if _, err := os.Stat(outObj); !os.IsNotExist(err) {
		t.Errorf("gate breached: object file %s was created despite SAFE001 violation with -std!", outObj)
	}
}

// TestGateStdFlagCleanUserPackage verifies that passing -std to a clean user package
// does not cause a crash or false rejection.
func TestGateStdFlagCleanUserPackage(t *testing.T) {
	compileTool := getGoCompileTool(t)
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("failed to resolve repo root: %v", err)
	}

	tmpDir := t.TempDir()
	cleanFile := filepath.Join(tmpDir, "clean.go")
	if err := os.WriteFile(cleanFile, []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatalf("failed to write clean file: %v", err)
	}

	outObj := filepath.Join(tmpDir, "_pkg_.a")
	_, stderr, code := runGate(t, nil, repoRoot, compileTool, "-std", "-p", "main", "-complete", "-pack", "-o", outObj, cleanFile)
	if code != 0 {
		t.Fatalf("expected clean package to compile with -std and exit 0, got %d\nstderr: %s", code, stderr)
	}
	if fi, err := os.Stat(outObj); err != nil || fi.Size() == 0 {
		t.Errorf("expected object file %s to exist with non-zero size, err: %v", outObj, err)
	}
}

// TestFileOriginatesInDir_SymlinkOutsideDir verifies that a file or symlink
// residing outside a directory is never considered to originate within that directory,
// even if the symlink resolves to a target inside the directory.
func TestFileOriginatesInDir_SymlinkOutsideDir(t *testing.T) {
	goroot := runtime.GOROOT()
	if goroot == "" {
		t.Skip("GOROOT not available")
	}

	tmpDir := t.TempDir()

	// 1. Literal file outside GOROOT
	userFile := filepath.Join(tmpDir, "user.go")
	if err := os.WriteFile(userFile, []byte("package p\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if fileOriginatesInDir(userFile, goroot) {
		t.Errorf("fileOriginatesInDir returned true for user file outside GOROOT: %s", userFile)
	}

	// 2. Symlink in user directory pointing to a genuine stdlib file in GOROOT
	stdFile := filepath.Join(goroot, "src", "fmt", "print.go")
	if _, err := os.Stat(stdFile); err != nil {
		t.Skipf("stdlib file %s not found: %v", stdFile, err)
	}
	symlinkFile := filepath.Join(tmpDir, "symlink_print.go")
	if err := os.Symlink(stdFile, symlinkFile); err != nil {
		t.Fatal(err)
	}
	if fileOriginatesInDir(symlinkFile, goroot) {
		t.Errorf("fileOriginatesInDir returned true for symlink outside GOROOT: %s -> %s", symlinkFile, stdFile)
	}

	// 3. Genuine stdlib file inside GOROOT must return true
	if !fileOriginatesInDir(stdFile, goroot) {
		t.Errorf("fileOriginatesInDir returned false for genuine stdlib file in GOROOT: %s", stdFile)
	}
}

// TestIsStandardLibrary_PureGoUnitTests tests isStandardLibrary with pure Go compilation units.
func TestIsStandardLibrary_PureGoUnitTests(t *testing.T) {
	goroot := runtime.GOROOT()
	if goroot == "" {
		t.Skip("GOROOT not available")
	}

	tmpDir := t.TempDir()
	stdFile := filepath.Join(goroot, "src", "fmt", "print.go")
	if _, err := os.Stat(stdFile); err != nil {
		t.Skipf("stdlib file %s not found: %v", stdFile, err)
	}

	userFile := filepath.Join(tmpDir, "user.go")
	if err := os.WriteFile(userFile, []byte("package p\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	symlinkFile := filepath.Join(tmpDir, "print_symlink.go")
	if err := os.Symlink(stdFile, symlinkFile); err != nil {
		t.Fatal(err)
	}

	stdArgs := []string{"compile", "-std", "-p", "fmt"}
	nonStdArgs := []string{"compile", "-p", "fmt"}

	// Case 1: Empty goFiles returns false
	if isStandardLibrary(stdArgs, nil) {
		t.Error("expected isStandardLibrary to return false for empty goFiles")
	}

	// Case 2: Genuine stdlib file without -std returns false
	if isStandardLibrary(nonStdArgs, []string{stdFile}) {
		t.Error("expected isStandardLibrary to return false when -std is absent")
	}

	// Case 3: Genuine stdlib file with -std returns true
	if !isStandardLibrary(stdArgs, []string{stdFile}) {
		t.Error("expected isStandardLibrary to return true for genuine stdlib file with -std")
	}

	// Case 4: User file outside GOROOT with -std returns false
	if isStandardLibrary(stdArgs, []string{userFile}) {
		t.Error("expected isStandardLibrary to return false for user file outside GOROOT with -std")
	}

	// Case 5: Symlink in user directory pointing to stdlib file with -std returns false
	if isStandardLibrary(stdArgs, []string{symlinkFile}) {
		t.Error("expected isStandardLibrary to return false for symlink outside GOROOT with -std")
	}

	// Case 6: Mixed files (genuine stdlib file + user file) with -std returns false
	if isStandardLibrary(stdArgs, []string{stdFile, userFile}) {
		t.Error("expected isStandardLibrary to return false for mixed stdlib and user files")
	}

	// Case 7: Mixed files (genuine stdlib file + symlink) with -std returns false
	if isStandardLibrary(stdArgs, []string{stdFile, symlinkFile}) {
		t.Error("expected isStandardLibrary to return false for mixed stdlib and symlink files")
	}

	// Case 8: Mixed files (user file + symlink) with -std returns false
	if isStandardLibrary(stdArgs, []string{userFile, symlinkFile}) {
		t.Error("expected isStandardLibrary to return false for mixed user file and symlink")
	}
}

// TestGateSymlinkMixedFileStdlibEvasionHalt verifies that a compilation unit combining
// user code with a symlink to a stdlib file and -std is halted before object emission.
func TestGateSymlinkMixedFileStdlibEvasionHalt(t *testing.T) {
	goroot := runtime.GOROOT()
	if goroot == "" {
		t.Skip("GOROOT not available")
	}
	compileTool := getGoCompileTool(t)
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("failed to resolve repo root: %v", err)
	}

	tmpDir := t.TempDir()
	vulnSource := filepath.Join(tmpDir, "bad.go")
	vulnCode := `package main

import "unsafe"

func main() {
	var x int
	_ = unsafe.Pointer(&x)
}
`
	if err := os.WriteFile(vulnSource, []byte(vulnCode), 0o644); err != nil {
		t.Fatal(err)
	}

	// Symlink to a stdlib main package file
	docStdFile := filepath.Join(goroot, "src", "cmd", "cover", "doc.go")
	if _, err := os.Stat(docStdFile); err != nil {
		t.Skipf("stdlib file %s not found: %v", docStdFile, err)
	}
	symlinkFile := filepath.Join(tmpDir, "doc.go")
	if err := os.Symlink(docStdFile, symlinkFile); err != nil {
		t.Fatal(err)
	}

	outObj := filepath.Join(tmpDir, "_pkg_.a")
	_, stderr, code := runGate(t, nil, repoRoot, compileTool, "-std", "-o", outObj, "-p", "main", vulnSource, symlinkFile)
	if code != 3 {
		t.Fatalf("gate breached: expected exit code 3 (halt on findings), got %d\nstderr: %s", code, stderr)
	}
	if !strings.Contains(stderr, "SAFE001") {
		t.Errorf("expected SAFE001 diagnostic on stderr, got:\n%s", stderr)
	}

	// Verify that the compiler was aborted BEFORE creating the object file
	if _, err := os.Stat(outObj); !os.IsNotExist(err) {
		t.Errorf("gate breached: object file %s was created despite SAFE001 violation with symlink stdlib evasion!", outObj)
	}
}
