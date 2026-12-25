package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
	wantOut, err := exec.Command(compileTool, "-V=full").CombinedOutput()
	if err != nil {
		t.Fatalf("failed to run compile -V=full: %v", err)
	}

	stdout, stderr, code := runGate(t, nil, "", compileTool, "-V=full")
	if code != 0 {
		t.Fatalf("expected exit 0 for compile -V=full, got %d\nstderr: %s", code, stderr)
	}
	wantTrim := strings.TrimSpace(string(wantOut))
	gotTrim := strings.TrimSpace(stdout)
	if !strings.HasPrefix(gotTrim, wantTrim+" gosree-gate=") && !strings.Contains(wantTrim, "devel") {
		t.Errorf("expected salted compile version output starting with %q, got %q", wantTrim+" gosree-gate=", gotTrim)
	}
	if gotTrim == wantTrim {
		t.Errorf("expected compile -V=full output to be salted, but got unchanged %q", gotTrim)
	}

	// Non-compile tools (e.g. asm, link) must have their -V=full passed through unchanged.
	asmOut, err := exec.Command("go", "tool", "-n", "asm").CombinedOutput()
	if err != nil {
		t.Fatalf("failed to locate go tool asm: %v", err)
	}
	asmTool := strings.TrimSpace(string(asmOut))
	wantAsm, err := exec.Command(asmTool, "-V=full").CombinedOutput()
	if err != nil {
		t.Fatalf("failed to run asm -V=full: %v", err)
	}
	gotAsm, stderr, code := runGate(t, nil, "", asmTool, "-V=full")
	if code != 0 {
		t.Fatalf("expected exit 0 for asm -V=full, got %d\nstderr: %s", code, stderr)
	}
	if gotAsm != string(wantAsm) {
		t.Errorf("non-compile asm -V=full should pass through unchanged:\ngot:  %q\nwant: %q", gotAsm, string(wantAsm))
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
	goroot := resolveGOROOT()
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
	goroot := resolveGOROOT()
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

	stdCA := func(files []string) compileArgs {
		ca := parseCompileArgs([]string{"-std", "-p", "fmt"})
		ca.goFiles = files
		return ca
	}
	nonStdCA := func(files []string) compileArgs {
		ca := parseCompileArgs([]string{"-p", "fmt"})
		ca.goFiles = files
		return ca
	}
	cacheDir := t.TempDir()
	const fp = "test-fp"

	// Case 1: Empty goFiles returns false
	if isStandardLibrary(stdCA(nil), cacheDir, fp) {
		t.Error("expected isStandardLibrary to return false for empty goFiles")
	}

	// Case 2: Genuine stdlib file without -std returns false
	if isStandardLibrary(nonStdCA([]string{stdFile}), cacheDir, fp) {
		t.Error("expected isStandardLibrary to return false when -std is absent")
	}

	// Case 3: Genuine stdlib file with -std returns true
	if !isStandardLibrary(stdCA([]string{stdFile}), cacheDir, fp) {
		t.Error("expected isStandardLibrary to return true for genuine stdlib file with -std")
	}

	// Case 4: User file outside GOROOT with -std returns false
	if isStandardLibrary(stdCA([]string{userFile}), cacheDir, fp) {
		t.Error("expected isStandardLibrary to return false for user file outside GOROOT with -std")
	}

	// Case 5: Symlink in user directory pointing to stdlib file with -std returns false
	if isStandardLibrary(stdCA([]string{symlinkFile}), cacheDir, fp) {
		t.Error("expected isStandardLibrary to return false for symlink outside GOROOT with -std")
	}

	// Case 6: Mixed files (genuine stdlib file + user file) with -std returns false
	if isStandardLibrary(stdCA([]string{stdFile, userFile}), cacheDir, fp) {
		t.Error("expected isStandardLibrary to return false for mixed stdlib and user files")
	}

	// Case 7: Mixed files (genuine stdlib file + symlink) with -std returns false
	if isStandardLibrary(stdCA([]string{stdFile, symlinkFile}), cacheDir, fp) {
		t.Error("expected isStandardLibrary to return false for mixed stdlib and symlink files")
	}

	// Case 8: Mixed files (user file + symlink) with -std returns false
	if isStandardLibrary(stdCA([]string{userFile, symlinkFile}), cacheDir, fp) {
		t.Error("expected isStandardLibrary to return false for mixed user file and symlink")
	}
}

// TestGateSymlinkMixedFileStdlibEvasionHalt verifies that a compilation unit combining
// user code with a symlink to a stdlib file and -std is halted before object emission.
func TestGateSymlinkMixedFileStdlibEvasionHalt(t *testing.T) {
	goroot := resolveGOROOT()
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

// TestGateAdversarialFlagValueDashV verifies that a value-taking compiler flag whose
// value is "-V" (such as -D -V or -trimpath -V), or -V combined with positional .go
// inputs, never bypasses static analysis.
func TestGateAdversarialFlagValueDashV(t *testing.T) {
	compileTool := getGoCompileTool(t)
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("failed to resolve repo root: %v", err)
	}
	vulnSource := filepath.Join(repoRoot, "passes", "unsafeban", "testdata", "src", "u", "u.go")

	cases := []struct {
		name string
		args func(outObj string) []string
	}{
		{
			name: "flag_D_value_dash_V",
			args: func(outObj string) []string {
				return []string{compileTool, "-D", "-V", "-o", outObj, "-p", "u", vulnSource}
			},
		},
		{
			name: "flag_trimpath_value_dash_V",
			args: func(outObj string) []string {
				return []string{compileTool, "-trimpath", "-V", "-o", outObj, "-p", "u", vulnSource}
			},
		},
		{
			name: "flag_V_with_go_file_positional",
			args: func(outObj string) []string {
				return []string{compileTool, "-V", "-o", outObj, "-p", "u", vulnSource}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			outObj := filepath.Join(tmpDir, "_pkg_.a")
			_, stderr, code := runGate(t, nil, repoRoot, tc.args(outObj)...)
			if code != 3 {
				t.Fatalf("gate breached (%s): expected exit code 3, got %d\nstderr: %s", tc.name, code, stderr)
			}
			if !strings.Contains(stderr, "SAFE001") {
				t.Errorf("expected SAFE001 diagnostic on stderr, got:\n%s", stderr)
			}
			if _, err := os.Stat(outObj); !os.IsNotExist(err) {
				t.Errorf("gate breached (%s): object file %s was created!", tc.name, outObj)
			}
		})
	}
}

// TestGateAdversarialDashPrefixedGoFile verifies that a dash-prefixed .go file after "--"
// is analyzed without flag injection and halts on safety violations, and that a flag value
// ending in .go (like -o foo.go) is not misclassified as a source input.
func TestGateAdversarialDashPrefixedGoFile(t *testing.T) {
	compileTool := getGoCompileTool(t)

	t.Run("dash_prefixed_evil_go_after_double_dash", func(t *testing.T) {
		tmpDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(tmpDir, "go.mod"), []byte("module dashtest\n\ngo 1.22\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		evilCode := `package main

import "unsafe"

func main() {
	var x int
	_ = unsafe.Pointer(&x)
}
`
		if err := os.WriteFile(filepath.Join(tmpDir, "-evil.go"), []byte(evilCode), 0o644); err != nil {
			t.Fatal(err)
		}
		outObj := filepath.Join(tmpDir, "_pkg_.a")

		_, stderr, code := runGate(t, nil, tmpDir, compileTool, "-o", outObj, "-p", "main", "--", "-evil.go")
		if code != 3 {
			t.Fatalf("gate breached: expected exit code 3 for -- -evil.go, got %d\nstderr: %s", code, stderr)
		}
		if strings.TrimSpace(stderr) == "" {
			t.Errorf("expected diagnostics on stderr for -- -evil.go, got empty stderr")
		}
		if strings.Contains(stderr, "flag provided but not defined") {
			t.Errorf("flag injection occurred for -- -evil.go:\n%s", stderr)
		}
		if _, err := os.Stat(outObj); !os.IsNotExist(err) {
			t.Errorf("gate breached: object file %s was created for -- -evil.go!", outObj)
		}
	})

	t.Run("parseCompileArgs_flag_values_and_double_dash", func(t *testing.T) {
		inv := parseCompileArgs([]string{"-D", "-V", "-o", "foo.go", "--", "-evil.go"})
		if inv.isVersionQuery() {
			t.Errorf("expected isVersionQuery() == false for -D -V")
		}
		if inv.outFile != "foo.go" {
			t.Errorf("outFile = %q, want %q", inv.outFile, "foo.go")
		}
		if len(inv.goFiles) != 1 || inv.goFiles[0] != "-evil.go" {
			t.Errorf("goFiles = %v, want [-evil.go]", inv.goFiles)
		}

		if isVersionQuery([]string{"-trimpath", "-V"}) {
			t.Errorf("expected isVersionQuery(-trimpath -V) == false")
		}
		if isVersionQuery([]string{"-V", "a.go"}) {
			t.Errorf("expected isVersionQuery(-V a.go) == false")
		}
		if !isVersionQuery([]string{"-V=full"}) {
			t.Errorf("expected isVersionQuery(-V=full) == true")
		}
	})

	t.Run("output_flag_ending_in_dot_go_not_source", func(t *testing.T) {
		tmpDir := t.TempDir()
		cleanFile := filepath.Join(tmpDir, "clean.go")
		if err := os.WriteFile(cleanFile, []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		// -o foo.go is an output path, NOT a source file. If misclassified as a source file,
		// gosree analysis would fail trying to load non-existent foo.go.
		outFile := filepath.Join(tmpDir, "foo.go")
		_, stderr, code := runGate(t, nil, tmpDir, compileTool, "-p", "main", "-complete", "-pack", "-o", outFile, cleanFile)
		if code != 0 {
			t.Fatalf("expected clean compile with -o foo.go to exit 0, got %d\nstderr: %s", code, stderr)
		}
		if fi, err := os.Stat(outFile); err != nil || fi.Size() == 0 {
			t.Errorf("expected output file %s to exist with non-zero size, err: %v", outFile, err)
		}
	})
}

// TestGateAdversarialForgedCgoLine verifies that a forged //line <GOROOT>/... comment in
// x.cgo1.go (alone or mixed with user .go files) under -std -p net does not bypass analysis.
func TestGateAdversarialForgedCgoLine(t *testing.T) {
	goroot := resolveGOROOT()
	if goroot == "" {
		t.Skip("GOROOT not available")
	}
	stdNetFile := filepath.Join(goroot, "src", "net", "net.go")
	if _, err := os.Stat(stdNetFile); err != nil {
		t.Skipf("stdlib file %s not found: %v", stdNetFile, err)
	}
	compileTool := getGoCompileTool(t)

	t.Run("forged_cgo1_alone", func(t *testing.T) {
		tmpDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(tmpDir, "go.mod"), []byte("module net\n\ngo 1.22\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		forged := "//line " + stdNetFile + ":1:1\npackage net\n\nimport \"unsafe\"\n\nfunc Bad() { var x int; _ = unsafe.Pointer(&x) }\n"
		forgedPath := filepath.Join(tmpDir, "x.cgo1.go")
		if err := os.WriteFile(forgedPath, []byte(forged), 0o644); err != nil {
			t.Fatal(err)
		}
		outObj := filepath.Join(tmpDir, "_pkg_.a")
		_, stderr, code := runGate(t, nil, tmpDir, compileTool, "-std", "-o", outObj, "-p", "net", forgedPath)
		if code != 3 {
			t.Fatalf("gate breached: forged x.cgo1.go bypassed gate with exit code %d\nstderr: %s", code, stderr)
		}
		if !strings.Contains(stderr, "SAFE001") {
			t.Errorf("expected SAFE001 diagnostic on stderr, got:\n%s", stderr)
		}
		if _, err := os.Stat(outObj); !os.IsNotExist(err) {
			t.Errorf("gate breached: object file %s was created!", outObj)
		}
	})

	t.Run("forged_cgo1_mixed_with_user_file", func(t *testing.T) {
		tmpDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(tmpDir, "go.mod"), []byte("module net\n\ngo 1.22\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		forged := "// Code generated by cmd/cgo; DO NOT EDIT.\n\n//line " + stdNetFile + ":1:1\npackage net\n"
		forgedPath := filepath.Join(tmpDir, "x.cgo1.go")
		if err := os.WriteFile(forgedPath, []byte(forged), 0o644); err != nil {
			t.Fatal(err)
		}
		userBad := "package net\n\nimport \"unsafe\"\n\nfunc Bad() { var x int; _ = unsafe.Pointer(&x) }\n"
		userBadPath := filepath.Join(tmpDir, "evil.go")
		if err := os.WriteFile(userBadPath, []byte(userBad), 0o644); err != nil {
			t.Fatal(err)
		}
		outObj := filepath.Join(tmpDir, "_pkg_.a")
		_, stderr, code := runGate(t, nil, tmpDir, compileTool, "-std", "-o", outObj, "-p", "net", forgedPath, userBadPath)
		if code != 3 {
			t.Fatalf("gate breached: forged x.cgo1.go + evil.go bypassed gate with exit code %d\nstderr: %s", code, stderr)
		}
		if !strings.Contains(stderr, "SAFE001") {
			t.Errorf("expected SAFE001 diagnostic on stderr, got:\n%s", stderr)
		}
		if _, err := os.Stat(outObj); !os.IsNotExist(err) {
			t.Errorf("gate breached: object file %s was created!", outObj)
		}
	})
}

func TestIsStandardImportPath_Hardened(t *testing.T) {
	valid := []string{"fmt", "net", "net/http", "os/user", "runtime/cgo", "crypto/internal/fips140"}
	for _, p := range valid {
		if !isStandardImportPath(p) {
			t.Errorf("expected isStandardImportPath(%q) == true, got false", p)
		}
	}

	invalid := []string{
		"",
		"/",
		"/net",
		"net/",
		"net//http",
		`net\http`,
		".",
		"..",
		"net/.",
		"net/..",
		"net/../os",
		"../src/net",
		"./net",
		"example.com/pkg",
		"foo.bar",
	}
	for _, p := range invalid {
		if isStandardImportPath(p) {
			t.Errorf("expected isStandardImportPath(%q) == false, got true", p)
		}
	}
}

func TestCleanEnv_GOFLAGSStripping(t *testing.T) {
	cases := []struct {
		name      string
		inGOFLAGS string
		want      string
		wantFound bool
	}{
		{
			name:      "single_token_equals",
			inGOFLAGS: "-toolexec=/path/to/gosree-gate",
			wantFound: false,
		},
		{
			name:      "double_dash_equals_with_other_flags",
			inGOFLAGS: "-tags=prod --toolexec=/path/to/gosree-gate -race",
			want:      "-tags=prod -race",
			wantFound: true,
		},
		{
			name:      "two_token_space_separated",
			inGOFLAGS: "-toolexec /path/to/gosree-gate",
			wantFound: false,
		},
		{
			name:      "two_token_double_dash_with_other_flags",
			inGOFLAGS: "-v --toolexec /path/to/gosree-gate -mod=readonly",
			want:      "-v -mod=readonly",
			wantFound: true,
		},
		{
			name:      "two_token_quoted_path_with_spaces",
			inGOFLAGS: `-tags=foo -toolexec "/path/with spaces/gosree-gate" -race`,
			want:      "-tags=foo -race",
			wantFound: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOFLAGS", tc.inGOFLAGS)
			env := cleanEnv()
			var got string
			found := false
			for _, e := range env {
				if strings.HasPrefix(e, "GOFLAGS=") {
					got = strings.TrimPrefix(e, "GOFLAGS=")
					found = true
				}
			}
			if found != tc.wantFound {
				t.Fatalf("GOFLAGS present=%v (value=%q), want present=%v (value=%q)", found, got, tc.wantFound, tc.want)
			}
			if found && got != tc.want {
				t.Errorf("GOFLAGS=%q, want %q", got, tc.want)
			}
		})
	}
}

func TestInProcessUnitchecker_FailClosed(t *testing.T) {
	compileTool := getGoCompileTool(t)

	t.Run("ill_typed_package_fails_closed", func(t *testing.T) {
		tmpDir := t.TempDir()
		badFile := filepath.Join(tmpDir, "bad.go")
		if err := os.WriteFile(badFile, []byte("package badpkg\n\nfunc F() int { return \"not an int\" }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		outObj := filepath.Join(tmpDir, "_pkg_.a")
		_, stderr, code := runGate(t, []string{"GOSREE_BIN=/nonexistent-gosree"}, tmpDir, compileTool, "-p", "badpkg", "-o", outObj, badFile)
		if code != 3 {
			t.Fatalf("expected exit 3 on ill-typed package in-process, got %d\nstderr: %s", code, stderr)
		}
		if _, err := os.Stat(outObj); !os.IsNotExist(err) {
			t.Errorf("expected no object file on ill-typed package")
		}
	})

	t.Run("nonexistent_file_fails_closed", func(t *testing.T) {
		tmpDir := t.TempDir()
		missing := filepath.Join(tmpDir, "does_not_exist.go")
		outObj := filepath.Join(tmpDir, "_pkg_.a")
		_, stderr, code := runGate(t, []string{"GOSREE_BIN=/nonexistent-gosree"}, tmpDir, compileTool, "-p", "main", "-o", outObj, missing)
		if code != 3 {
			t.Fatalf("expected exit 3 on missing file in-process, got %d\nstderr: %s", code, stderr)
		}
	})

	t.Run("strips_toolexec_from_GOFLAGS_in_process", func(t *testing.T) {
		tmpDir := t.TempDir()
		cleanFile := filepath.Join(tmpDir, "clean.go")
		if err := os.WriteFile(cleanFile, []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		outObj := filepath.Join(tmpDir, "_pkg_.a")
		env := []string{
			"GOSREE_BIN=/nonexistent-gosree",
			"GOFLAGS=-toolexec /nonexistent/gosree-gate-should-be-stripped",
		}
		_, stderr, code := runGate(t, env, tmpDir, compileTool, "-p", "main", "-complete", "-pack", "-o", outObj, cleanFile)
		if code != 0 {
			t.Fatalf("expected clean compile with stripped GOFLAGS in-process, got %d\nstderr: %s", code, stderr)
		}
	})
}

// TestGateHaltOnExcludedBuildTagFiles verifies that gosree-gate halts compilation with exit
// status 3 before object emission when sibling build-excluded files in the package directory
// contain unannotated SAFE001 violations.
func TestGateHaltOnExcludedBuildTagFiles(t *testing.T) {
	compileTool := getGoCompileTool(t)
	tmpDir := t.TempDir()

	files := map[string]string{
		"go.mod": "module example.com/gateexcluded\n\ngo 1.24\n",
		"visible.go": `package main

func main() {}
`,
		"hidden_ignore.go": `//go:build ignore

package main

import "unsafe"

func badIgnore(p *int) *float64 { return (*float64)(unsafe.Pointer(p)) }
`,
		"hidden_windows.go": `package main

import "unsafe"

func badWindows(p *int) *float64 { return (*float64)(unsafe.Pointer(p)) }
`,
		"hidden_tag.go": `//go:build gosree_off

package main

import "unsafe"

func badTag(p *int) *float64 { return (*float64)(unsafe.Pointer(p)) }
`,
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(tmpDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	visibleFile := filepath.Join(tmpDir, "visible.go")
	outObj := filepath.Join(tmpDir, "_pkg_.a")

	_, stderr, code := runGate(t, nil, tmpDir, compileTool, "-p", "main", "-complete", "-pack", "-o", outObj, visibleFile)
	if code != 3 {
		t.Fatalf("expected exit code 3 on excluded build-tag violations, got %d\nstderr: %s", code, stderr)
	}
	for _, want := range []string{"hidden_ignore.go", "hidden_windows.go", "hidden_tag.go", "SAFE001"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("expected %q in stderr, got:\n%s", want, stderr)
		}
	}
	if _, err := os.Stat(outObj); !os.IsNotExist(err) {
		t.Errorf("expected object file %s to NOT be created when excluded files fail SAFE001", outObj)
	}

	got, err := excludedSiblingFiles(compileArgs{pkgPath: "main", goFiles: []string{visibleFile}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Errorf("expected excludedSiblingFiles to find the 3 excluded files, got %v", got)
	}
}

// TestGateExcludedFailClosed: an excluded file the checker cannot read as Go halts the build.
func TestGateExcludedFailClosed(t *testing.T) {
	dir := t.TempDir()
	visible := filepath.Join(dir, "visible.go")
	writeFiles(t, dir, map[string]string{
		"visible.go":        "package main\n\nfunc main() {}\n",
		"hidden_windows.go": "package main\n\nfunc broken( {\n",
	})
	out := filepath.Join(t.TempDir(), "_pkg_.a")
	_, stderr, code := runGate(t, nil, dir, getGoCompileTool(t), "-p", "main", "-complete", "-pack", "-o", out, visible)
	if code != 3 || !strings.Contains(stderr, "was not checked") {
		t.Errorf("exit %d, want 3 and a report that hidden_windows.go was not checked\nstderr: %s", code, stderr)
	}
}

// TestExcludedSiblingFiles checks which neighbours of a compilation count as excluded: those a
// constraint can keep out, not the ones another unit of the same package compiles.
func TestExcludedSiblingFiles(t *testing.T) {
	dir, work := t.TempDir(), t.TempDir()
	writeFiles(t, dir, map[string]string{
		"a.go":              "package p\n",
		"b.go":              "package p\n",
		"nat.go":            "package p\n\nimport \"C\"\n",
		"tag.go":            "//go:build never\n\npackage p\n",
		"w_windows.go":      "package p\n",
		"late.go":           "package p\n\n//go:build never\n",
		"in_test.go":        "package p\n",
		"x_test.go":         "package p_test\n",
		"tag_plan9_test.go": "package p\n",
	})
	writeFiles(t, work, map[string]string{
		"nat.cgo1.go": "// Code generated by cmd/cgo; DO NOT EDIT.\n\n//line " + filepath.Join(dir, "nat.go") + ":1:1\npackage p\n",
	})
	in := func(names ...string) (out []string) {
		for _, n := range names {
			out = append(out, filepath.Join(dir, n))
		}
		return out
	}
	for _, tc := range []struct {
		name, pkgPath string
		files, want   []string
	}{
		{"package without cgo", "p", in("a.go", "b.go"), in("nat.go", "tag.go", "w_windows.go")},
		{"every file rewritten by cgo", "p", []string{filepath.Join(work, "nat.cgo1.go")}, in("tag.go", "w_windows.go")},
		{"internal test unit", "p", in("a.go", "b.go", "nat.go", "in_test.go"), in("tag.go", "tag_plan9_test.go", "w_windows.go")},
		{"external test unit", "p_test", in("x_test.go"), in("tag_plan9_test.go")},
	} {
		got, err := excludedSiblingFiles(compileArgs{pkgPath: tc.pkgPath, goFiles: tc.files})
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v, %v; want %v", tc.name, got, err, tc.want)
		}
	}
	if _, err := excludedSiblingFiles(compileArgs{pkgPath: "p", goFiles: []string{filepath.Join(dir, "gone", "a.go")}}); err == nil {
		t.Error("a directory that cannot be read must be an error")
	}
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSaltVersionOutput(t *testing.T) {
	t.Run("release_toolchain", func(t *testing.T) {
		got, err := saltVersionOutput("compile version go1.27.0\n", "abcdef0123456789")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := "compile version go1.27.0 gosree-gate=abcdef0123456789\n"
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("release_toolchain_with_experiments", func(t *testing.T) {
		got, err := saltVersionOutput("compile version go1.27.0 X:regabiwrappers\n", "deadbeef")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := "compile version go1.27.0 X:regabiwrappers gosree-gate=deadbeef\n"
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("devel_toolchain", func(t *testing.T) {
		raw := "compile version devel go1.28-abc1234 Tue Dec 1 00:00:00 2026 +0000 linux/amd64 buildID=aaa/bbb/ccc/origContent\n"
		got1, err := saltVersionOutput(raw, "fp1")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		got2, err := saltVersionOutput(raw, "fp2")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got1 == got2 {
			t.Errorf("expected distinct devel outputs for distinct fingerprints, both got %q", got1)
		}
		f := strings.Fields(got1)
		if len(f) < 3 || f[0] != "compile" || f[1] != "version" || !strings.Contains(f[2], "devel") {
			t.Fatalf("malformed devel output: %q", got1)
		}
		last := f[len(f)-1]
		if !strings.HasPrefix(last, "buildID=aaa/bbb/ccc/") {
			t.Errorf("expected preserved buildID prefix, got %q", last)
		}
		newContent := strings.TrimPrefix(last, "buildID=aaa/bbb/ccc/")
		if newContent == "" || newContent == "origContent" || strings.Contains(newContent, "/") {
			t.Errorf("unexpected folded contentID: %q", newContent)
		}
	})

	t.Run("devel_missing_buildid_errors", func(t *testing.T) {
		_, err := saltVersionOutput("compile version devel go1.28-abc1234\n", "fp1")
		if err == nil {
			t.Fatal("expected error for devel version missing buildID=")
		}
	})
}

func TestPolicyLoadAndMatching(t *testing.T) {
	t.Run("default_policy", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv(policyEnvVar, "")
		pol, err := loadPolicy(dir)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := pol.ModeFor("example.com/foo/bar"); got != ModeEnforce {
			t.Errorf("got %q, want %q", got, ModeEnforce)
		}
	})

	t.Run("workspace_discovery_and_longest_prefix", func(t *testing.T) {
		root := t.TempDir()
		sub := filepath.Join(root, "cmd", "app")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/app\n\ngo 1.27\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg := `{
  "default": "enforce",
  "rules": [
    {"prefix": "github.com/third/party", "mode": "facts-only"},
    {"prefix": "github.com/third/party/critical", "mode": "enforce"},
    {"prefix": "golang.org/x/sys", "mode": "skip"}
  ]
}`
		if err := os.WriteFile(filepath.Join(root, policyFileName), []byte(cfg), 0o644); err != nil {
			t.Fatal(err)
		}

		t.Setenv(policyEnvVar, "")
		pol, err := loadPolicy(sub)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		cases := []struct {
			pkg  string
			want PolicyMode
		}{
			{"example.com/app/internal", ModeEnforce},
			{"github.com/third/party", ModeFactsOnly},
			{"github.com/third/party/sub", ModeFactsOnly},
			{"github.com/third/party2", ModeEnforce}, // segment boundary
			{"github.com/third/party/critical", ModeEnforce},
			{"github.com/third/party/critical/sub", ModeEnforce},
			{"golang.org/x/sys/unix", ModeSkip},
		}
		for _, tc := range cases {
			if got := pol.ModeFor(tc.pkg); got != tc.want {
				t.Errorf("ModeFor(%q) = %q, want %q", tc.pkg, got, tc.want)
			}
		}
	})

	t.Run("fail_closed_invalid_policies", func(t *testing.T) {
		t.Setenv(policyEnvVar, filepath.Join(t.TempDir(), "does-not-exist.json"))
		if _, err := loadPolicy(""); err == nil {
			t.Error("expected error for missing GOSREE_GATE_POLICY file")
		}

		invalidInputs := []string{
			`{not json`,
			`{"unknownField": true}`,
			`{"default": "bogus"}`,
			`{"rules": [{"prefix": "", "mode": "skip"}]}`,
			`{"rules": [{"prefix": "a/b", "mode": "bogus"}]}`,
			`{"rules": [{"prefix": "a/b", "mode": "skip"}, {"prefix": "a/b/", "mode": "enforce"}]}`,
			`{"default": "enforce"} trailing`,
		}
		for i, raw := range invalidInputs {
			if _, err := parsePolicy([]byte(raw), "test"); err == nil {
				t.Errorf("case %d: expected error for invalid policy %q", i, raw)
			}
		}
	})
}

func TestIsStandardLibrary_CgoHardening(t *testing.T) {
	goroot := resolveGOROOT()
	if goroot == "" {
		t.Skip("GOROOT not available")
	}
	stdNetFile := filepath.Join(goroot, "src", "net", "net.go")
	if _, err := os.Stat(stdNetFile); err != nil {
		t.Skipf("stdlib file %s not found: %v", stdNetFile, err)
	}

	cacheDir := t.TempDir()
	workDir := t.TempDir()
	otherDir := t.TempDir()
	const fp = "fp-active"

	validCgo1 := filepath.Join(workDir, "cgo_unix.cgo1.go")
	validCgo1Src := "// Code generated by cmd/cgo; DO NOT EDIT.\n\n//line " + stdNetFile + ":1:1\npackage net\n//line :1\nvar _ = 1\n"
	if err := os.WriteFile(validCgo1, []byte(validCgo1Src), 0o644); err != nil {
		t.Fatal(err)
	}

	glueGoTypes := filepath.Join(workDir, "_cgo_gotypes.go")
	if err := os.WriteFile(glueGoTypes, []byte("package net\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	glueImport := filepath.Join(workDir, "_cgo_import.go")
	if err := os.WriteFile(glueImport, []byte("package net\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	unattestedGlue := filepath.Join(otherDir, "_cgo_gotypes.go")
	if err := os.WriteFile(unattestedGlue, []byte("package net\nvar unattested = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	userFile := filepath.Join(workDir, "evil.go")
	if err := os.WriteFile(userFile, []byte("package net\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	makeCA := func(pkg string, files ...string) compileArgs {
		return compileArgs{std: true, pkgPath: pkg, goFiles: files}
	}

	// Forged //line .cgo1.go WITHOUT cmd/cgo attestation MUST fail
	if isStandardLibrary(makeCA("net", stdNetFile, validCgo1, glueGoTypes, glueImport), cacheDir, fp) {
		t.Error("expected unattested .cgo1.go with forged //line to return false")
	}

	// Attest Pass 1 (primary cgo invocation with GOROOT/src/net input)
	pass1 := parseCgoArgs([]string{"-objdir", workDir, "-importpath", "net", "--", "-O2", stdNetFile})
	attestCgoOutputs(pass1, cacheDir, fp)

	// Attest Pass 2 (cgo -dynimport emitting _cgo_import.go)
	pass2 := parseCgoArgs([]string{"-dynpackage", "net", "-dynimport", filepath.Join(workDir, "_cgo_.o"), "-dynout", glueImport})
	attestCgoOutputs(pass2, cacheDir, fp)

	// Valid attested cgo stdlib compilation unit MUST pass
	if !isStandardLibrary(makeCA("net", stdNetFile, validCgo1, glueGoTypes, glueImport), cacheDir, fp) {
		t.Error("expected attested cgo stdlib unit to return true")
	}

	// Wrong fingerprint MUST fail
	if isStandardLibrary(makeCA("net", stdNetFile, validCgo1, glueGoTypes, glueImport), cacheDir, "fp-other") {
		t.Error("expected cgo attestation scoped to another fingerprint to return false")
	}

	// Wrong package path MUST fail
	if isStandardLibrary(makeCA("fmt", validCgo1), cacheDir, fp) {
		t.Error("expected cgo attestation scoped to net to fail for fmt")
	}

	// Mixed attested .cgo1.go + non-GOROOT regular .go file MUST fail
	if isStandardLibrary(makeCA("net", validCgo1, userFile), cacheDir, fp) {
		t.Error("expected mixed attested .cgo1.go + non-GOROOT .go file to return false")
	}

	// Unattested glue file alongside attested .cgo1.go MUST fail
	if isStandardLibrary(makeCA("net", validCgo1, unattestedGlue), cacheDir, fp) {
		t.Error("expected unattested glue file to return false")
	}

	// Tampering with attested .cgo1.go after attestation MUST fail (SHA-256 mismatch)
	if err := os.WriteFile(validCgo1, []byte(validCgo1Src+"// tampered\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if isStandardLibrary(makeCA("net", stdNetFile, validCgo1, glueGoTypes, glueImport), cacheDir, fp) {
		t.Error("expected tampered .cgo1.go to fail digest verification")
	}
}

func TestGateCgoMixedFileStdlibEvasionHalt(t *testing.T) {
	goroot := resolveGOROOT()
	if goroot == "" {
		t.Skip("GOROOT not available")
	}
	stdNetFile := filepath.Join(goroot, "src", "net", "net.go")
	if _, err := os.Stat(stdNetFile); err != nil {
		t.Skipf("stdlib file %s not found: %v", stdNetFile, err)
	}
	compileTool := getGoCompileTool(t)

	tmpDir := t.TempDir()
	validCgo1 := filepath.Join(tmpDir, "cgo_unix.cgo1.go")
	if err := os.WriteFile(validCgo1, []byte("//line "+stdNetFile+":1:1\npackage net\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	evilFile := filepath.Join(tmpDir, "evil.go")
	evilSrc := "package net\n\nimport \"unsafe\"\n\nfunc Bad(p *int) uintptr { return uintptr(unsafe.Pointer(p)) }\n"
	if err := os.WriteFile(evilFile, []byte(evilSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	outObj := filepath.Join(tmpDir, "_pkg_.a")
	_, stderr, code := runGate(t, nil, tmpDir, compileTool, "-std", "-p", "net", "-o", outObj, validCgo1, evilFile)
	if code != 3 {
		t.Fatalf("gate breached: expected exit 3 on mixed cgo stdlib evasion, got %d\nstderr: %s", code, stderr)
	}
	if !strings.Contains(stderr, "SAFE001") {
		t.Errorf("expected SAFE001 diagnostic, got:\n%s", stderr)
	}
	if _, err := os.Stat(outObj); !os.IsNotExist(err) {
		t.Errorf("gate breached: object file %s was emitted despite mixed cgo stdlib evasion!", outObj)
	}
}

func TestVetxCacheMissFailClosed(t *testing.T) {
	compileTool := getGoCompileTool(t)
	tmpDir := t.TempDir()
	emptyCache := filepath.Join(tmpDir, "empty-vetx-cache")

	// Compile a real dependency .a without going through gosree-gate so its .vetx is absent.
	depSrc := filepath.Join(tmpDir, "dep.go")
	if err := os.WriteFile(depSrc, []byte("package dep\n\nfunc Hello() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	depObj := filepath.Join(tmpDir, "dep.a")
	if out, err := exec.Command(compileTool, "-p", "example.com/mydep", "-complete", "-pack", "-o", depObj, depSrc).CombinedOutput(); err != nil {
		t.Fatalf("failed to compile dep.a: %v\n%s", err, string(out))
	}

	importCfg := filepath.Join(tmpDir, "importcfg")
	if err := os.WriteFile(importCfg, []byte("packagefile example.com/mydep="+depObj+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	appSrc := filepath.Join(tmpDir, "app.go")
	if err := os.WriteFile(appSrc, []byte("package main\n\nimport \"example.com/mydep\"\n\nfunc main() { _ = mydep.Hello() }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	appObj := filepath.Join(tmpDir, "app.a")

	_, stderr, code := runGate(t, []string{gateCacheEnvVar + "=" + emptyCache}, tmpDir,
		compileTool, "-p", "main", "-importcfg", importCfg, "-complete", "-pack", "-o", appObj, appSrc)
	if code != 3 {
		t.Fatalf("expected exit 3 on missing sidecar .vetx cache entry, got %d\nstderr: %s", code, stderr)
	}
	if !strings.Contains(stderr, "missing cached facts (.vetx)") || !strings.Contains(stderr, "go build -a") {
		t.Errorf("expected clear rebuild diagnostic on stderr, got:\n%s", stderr)
	}
	if _, err := os.Stat(appObj); !os.IsNotExist(err) {
		t.Errorf("expected app.a to NOT be created on missing .vetx cache entry")
	}
}

// TestGateHaltOnStaleAndBareHatch verifies that gosree-gate runs safestale and halts
// compilation on unused hatches, unused rule tags inside multi-rule hatches, and bare hatches.
func TestGateHaltOnStaleAndBareHatch(t *testing.T) {
	compileTool := getGoCompileTool(t)
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("failed to resolve repo root: %v", err)
	}

	cases := []struct {
		name     string
		code     string
		wantDiag []string
	}{
		{
			name: "unused_hatch",
			code: `package main

func main() {
	//gosree:unsafe(SAFE001) nothing unsafe here
	_ = 1
}
`,
			wantDiag: []string{"SAFE007: stale escape hatch:"},
		},
		{
			name: "partial_multi_rule_hatch",
			code: `package main

import "unsafe"

func main() {
	var x int
	//gosree:unsafe(SAFE001,SAFE003) only SAFE001 fires
	_ = unsafe.Pointer(&x)
}
`,
			wantDiag: []string{"SAFE007: stale escape hatch rule SAFE003"},
		},
		{
			name: "bare_hatch",
			code: `package main

import "unsafe"

func main() {
	var x int
	//gosree:unsafe bare hatch must not mute
	_ = unsafe.Pointer(&x)
}
`,
			wantDiag: []string{"SAFE007: //gosree:unsafe requires explicit rule tag(s)", "SAFE001:"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			srcFile := filepath.Join(tmpDir, "main.go")
			if err := os.WriteFile(srcFile, []byte(tc.code), 0o644); err != nil {
				t.Fatal(err)
			}
			outObj := filepath.Join(tmpDir, "_pkg_.a")
			_, stderr, code := runGate(t, nil, repoRoot, compileTool, "-o", outObj, "-p", "main", srcFile)
			if code != 3 {
				t.Fatalf("expected exit code 3, got %d\nstderr:\n%s", code, stderr)
			}
			for _, want := range tc.wantDiag {
				if !strings.Contains(stderr, want) {
					t.Errorf("expected %q in stderr, got:\n%s", want, stderr)
				}
			}
			if _, err := os.Stat(outObj); !os.IsNotExist(err) {
				t.Errorf("object file %s was created despite SAFE007/SAFE001 violation", outObj)
			}
		})
	}
}

func TestIsStdlibPackageHardening(t *testing.T) {
	goroot := resolveGOROOT()
	if goroot == "" {
		t.Skip("GOROOT not available")
	}
	cleanRoot := filepath.Clean(goroot)

	cases := []struct {
		pkg  string
		want bool
	}{
		{"fmt", true},
		{"net", true},
		{"runtime/cgo", true},
		{"archive/tar", true},
		{"archive", false},       // parent directory with no .go files
		{"container", false},     // parent directory with no .go files
		{"compress", false},      // parent directory with no .go files
		{"fmt/../net", false},    // path traversal
		{"../src/fmt", false},    // path traversal
		{"/fmt", false},          // leading slash
		{"example.com/p", false}, // third-party module path
		{"", false},
	}
	for _, tc := range cases {
		if got := isStdlibPackage(tc.pkg, cleanRoot); got != tc.want {
			t.Errorf("isStdlibPackage(%q) = %v, want %v", tc.pkg, got, tc.want)
		}
	}
}

func TestParseCompileArgsUnification(t *testing.T) {
	t.Run("flag_value_V_collisions", func(t *testing.T) {
		for _, flag := range []string{"-D", "-trimpath", "-coveragecfg", "-env", "-gendwarfinl", "-json", "-memprofilerate"} {
			ca := parseCompileArgs([]string{flag, "-V", "-p", "main", "-o", "out.a", "evil.go"})
			if ca.versionQuery {
				t.Errorf("%s -V: expected versionQuery=false, got true", flag)
			}
			if ca.pkgPath != "main" || ca.outFile != "out.a" || len(ca.goFiles) != 1 || ca.goFiles[0] != "evil.go" {
				t.Errorf("%s -V: unexpected parsed args: %+v", flag, ca)
			}
		}
	})

	t.Run("flag_value_std_and_p_collisions", func(t *testing.T) {
		caStd := parseCompileArgs([]string{"-D", "-std", "-p", "main", "evil.go"})
		if caStd.std {
			t.Errorf("-D -std: expected ca.std=false, got true")
		}
		if caStd.pkgPath != "main" {
			t.Errorf("-D -std: expected pkgPath=main, got %q", caStd.pkgPath)
		}

		caPkg := parseCompileArgs([]string{"-D", "-p", "net", "evil.go"})
		if caPkg.pkgPath != "" {
			t.Errorf("-D -p net: expected pkgPath=\"\", got %q", caPkg.pkgPath)
		}
	})

	t.Run("double_dash_normalization", func(t *testing.T) {
		ca := parseCompileArgs([]string{"--std", "--p", "net", "--o=out.a", "--V=full", "a.go"})
		if !ca.std || ca.pkgPath != "net" || ca.outFile != "out.a" || !ca.versionQuery {
			t.Errorf("double-dash normalization failed: %+v", ca)
		}
	})

	t.Run("end_of_flags_marker", func(t *testing.T) {
		ca := parseCompileArgs([]string{"-p", "main", "--", "-V", "-std", "-p", "net", "evil.go"})
		if ca.versionQuery || ca.std || ca.pkgPath != "main" {
			t.Errorf("flags after -- should not be parsed: %+v", ca)
		}
		if len(ca.goFiles) != 1 || ca.goFiles[0] != "evil.go" {
			t.Errorf("expected [evil.go], got %v", ca.goFiles)
		}
	})
}

func TestGateVersionFlagValueCollisionHalt(t *testing.T) {
	compileTool := getGoCompileTool(t)
	tmpDir := t.TempDir()
	evilFile := filepath.Join(tmpDir, "evil.go")
	evilSrc := "package main\n\nimport \"unsafe\"\n\nfunc main() {\n\tvar x int\n\t_ = unsafe.Pointer(&x)\n}\n"
	if err := os.WriteFile(evilFile, []byte(evilSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		args []string
	}{
		{"D_V", []string{"-D", "-V", "-p", "main"}},
		{"trimpath_V", []string{"-trimpath", "-V", "-p", "main"}},
		{"explicit_V_with_output_and_source", []string{"-V", "-p", "main"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			outObj := filepath.Join(tmpDir, tc.name+".a")
			fullArgs := append([]string{compileTool}, tc.args...)
			fullArgs = append(fullArgs, "-o", outObj, evilFile)
			_, stderr, code := runGate(t, nil, tmpDir, fullArgs...)
			if code != 3 {
				t.Fatalf("gate breached: expected exit code 3, got %d\nstderr:\n%s", code, stderr)
			}
			if !strings.Contains(stderr, "SAFE001") {
				t.Errorf("expected SAFE001 diagnostic, got:\n%s", stderr)
			}
			if _, err := os.Stat(outObj); !os.IsNotExist(err) {
				t.Errorf("gate breached: object file %s was created despite SAFE001 violation!", outObj)
			}
		})
	}
}

func TestCleanEnvGOFLAGS(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		wantVal string
		wantSet bool
	}{
		{
			name:    "space_separated_toolexec",
			in:      "-toolexec /path/to/gosree-gate -tags=foo",
			wantVal: "-tags=foo",
			wantSet: true,
		},
		{
			name:    "double_dash_space_separated_toolexec",
			in:      "--toolexec /path/to/gosree-gate -tags=foo",
			wantVal: "-tags=foo",
			wantSet: true,
		},
		{
			name:    "quoted_path_with_spaces",
			in:      `-toolexec "/path/with spaces/gosree-gate" -tags=foo`,
			wantVal: "-tags=foo",
			wantSet: true,
		},
		{
			name:    "equals_quoted_path_with_spaces",
			in:      `"-toolexec=/path/with spaces/gosree-gate" -tags=foo`,
			wantVal: "-tags=foo",
			wantSet: true,
		},
		{
			name:    "double_dash_equals_and_retained_quoted_token",
			in:      `--toolexec=/path/to/gosree-gate "-tags=foo bar"`,
			wantVal: `'-tags=foo bar'`,
			wantSet: true,
		},
		{
			name:    "only_toolexec_omits_goflags",
			in:      "-toolexec /path/to/gosree-gate",
			wantVal: "",
			wantSet: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOFLAGS", tc.in)
			env := cleanEnv()
			var got string
			var found bool
			for _, e := range env {
				if strings.HasPrefix(e, "GOFLAGS=") {
					got = strings.TrimPrefix(e, "GOFLAGS=")
					found = true
					break
				}
			}
			if found != tc.wantSet {
				t.Fatalf("GOFLAGS present=%v (val=%q), want present=%v", found, got, tc.wantSet)
			}
			if got != tc.wantVal {
				t.Errorf("GOFLAGS=%q, want %q", got, tc.wantVal)
			}
		})
	}
}
