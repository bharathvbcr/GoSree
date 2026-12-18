package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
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
	wantOut, err := exec.Command(compileTool, "-V=full").CombinedOutput()
	if err != nil {
		t.Fatalf("failed to run compile -V=full: %v", err)
	}

	stdout, stderr, code := runGate(t, nil, "", compileTool, "-V=full")
	if code != 0 {
		t.Fatalf("expected exit 0 for compile -V=full, got %d\nstderr: %s", code, stderr)
	}
	if stdout != string(wantOut) {
		t.Errorf("version output mismatch:\ngot:  %q\nwant: %q", stdout, string(wantOut))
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

func getGoTool(t *testing.T, name string) string {
	t.Helper()
	out, err := exec.Command("go", "tool", "-n", name).CombinedOutput()
	if err != nil {
		t.Fatalf("failed to locate go tool %s: %v\noutput: %s", name, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestGateCgoVersionAndPassthrough(t *testing.T) {
	cgoTool := getGoTool(t, "cgo")
	wantOut, err := exec.Command(cgoTool, "-V=full").CombinedOutput()
	if err != nil {
		t.Fatalf("failed to run cgo -V=full: %v", err)
	}

	stdout, stderr, code := runGate(t, nil, "", cgoTool, "-V=full")
	if code != 0 {
		t.Fatalf("expected exit 0 for cgo -V=full, got %d\nstderr: %s", code, stderr)
	}
	if stdout != string(wantOut) {
		t.Errorf("cgo version output mismatch:\ngot:  %q\nwant: %q", stdout, string(wantOut))
	}

	// Pass-2 cgo (-dynimport) must pass through untouched.
	if err := checkCgoInvocation([]string{"-dynpackage", "gusseterr", "-dynimport", "/tmp/_cgo_.o", "-dynout", "/tmp/_cgo_import.go"}); err != nil {
		t.Errorf("expected -dynimport passthrough, got err: %v", err)
	}

	// Stdlib cgo files under GOROOT must pass through untouched.
	goroot := runtime.GOROOT()
	if goroot != "" {
		stdCgo := filepath.Join(goroot, "src", "runtime", "cgo", "cgo.go")
		if _, err := os.Stat(stdCgo); err == nil {
			if err := checkCgoInvocation([]string{"-importpath", "runtime/cgo", "--", stdCgo}); err != nil {
				t.Errorf("expected stdlib cgo passthrough, got err: %v", err)
			}
		}
	}

	// User package without exports.txt must pass through untouched.
	tmpDir := t.TempDir()
	noExportsFile := filepath.Join(tmpDir, "plain.go")
	if err := os.WriteFile(noExportsFile, []byte("package plain\n\n/*\nint foo(void);\n*/\nimport \"C\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := checkCgoInvocation([]string{"--", noExportsFile}); err != nil {
		t.Errorf("expected package without exports.txt to pass through, got err: %v", err)
	}
}

func TestGateCgoCleanInternalGusseterr(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("failed to resolve repo root: %v", err)
	}
	engineUnix := filepath.Join(repoRoot, "internal", "gusseterr", "engine_unix.go")
	if err := checkCgoInvocation([]string{"-importpath", "github.com/bharathvbcr/gosree/internal/gusseterr", "--", engineUnix}); err != nil {
		t.Fatalf("expected clean internal/gusseterr to pass cgo gate, got: %v", err)
	}
}

func setupTempFFIModule(t *testing.T, exportsTxt, shimGo, extraGo string) (string, string) {
	t.Helper()
	modRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(modRoot, "go.mod"), []byte("module example.com/ffitest\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pkgDir := filepath.Join(modRoot, "ffi")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "exports.txt"), []byte(exportsTxt), 0o644); err != nil {
		t.Fatal(err)
	}
	shimPath := filepath.Join(pkgDir, "shim.go")
	if err := os.WriteFile(shimPath, []byte(shimGo), 0o644); err != nil {
		t.Fatal(err)
	}
	if extraGo != "" {
		if err := os.WriteFile(filepath.Join(modRoot, "extra.go"), []byte(extraGo), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return modRoot, shimPath
}

func TestGateCgoRejectsFFIViolations(t *testing.T) {
	cgoTool := getGoTool(t, "cgo")

	cases := []struct {
		name       string
		exportsTxt string
		shimGo     string
		extraGo    string
		wantSubstr string
	}{
		{
			name:       "missing_noescape",
			exportsTxt: "demo_init\n",
			shimGo: `package ffi

/*
#include <stdint.h>
#cgo nocallback demo_init
int32_t demo_init(void);
*/
import "C"

func Init() int32 { return int32(C.demo_init()) }
`,
			wantSubstr: "#cgo noescape demo_init",
		},
		{
			name:       "missing_nocallback",
			exportsTxt: "demo_init\n",
			shimGo: `package ffi

/*
#include <stdint.h>
#cgo noescape demo_init
int32_t demo_init(void);
*/
import "C"

func Init() int32 { return int32(C.demo_init()) }
`,
			wantSubstr: "#cgo nocallback demo_init",
		},
		{
			name:       "export_callback",
			exportsTxt: "demo_init\n",
			shimGo: `package ffi

/*
#include <stdint.h>
#cgo noescape demo_init
#cgo nocallback demo_init
int32_t demo_init(void);
*/
import "C"

func Init() int32 { return int32(C.demo_init()) }
`,
			extraGo: `package ffitest

//export badCallback
func badCallback() {}
`,
			wantSubstr: "//export",
		},
		{
			name:       "c_free_violation",
			exportsTxt: "demo_init\n",
			shimGo: `package ffi

/*
#include <stdint.h>
#include <stdlib.h>
#cgo noescape demo_init
#cgo nocallback demo_init
int32_t demo_init(void);
*/
import "C"

func Init() int32 {
	C.free(nil)
	return int32(C.demo_init())
}
`,
			wantSubstr: "R4: C.free",
		},
		{
			name:       "missing_wrapper_r1",
			exportsTxt: "demo_init\ndemo_unused\n",
			shimGo: `package ffi

/*
#include <stdint.h>
#cgo noescape demo_init
#cgo nocallback demo_init
int32_t demo_init(void);
*/
import "C"

func Init() int32 { return int32(C.demo_init()) }
`,
			wantSubstr: "R1: export demo_unused has no Go wrapper",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			modRoot, shimPath := setupTempFFIModule(t, tc.exportsTxt, tc.shimGo, tc.extraGo)
			outDir := filepath.Join(modRoot, "obj")
			if err := os.MkdirAll(outDir, 0o755); err != nil {
				t.Fatal(err)
			}
			_, stderr, code := runGate(t, nil, filepath.Dir(shimPath), cgoTool, "-objdir", outDir, "--", shimPath)
			if code != 3 {
				t.Fatalf("expected exit code 3 for %s, got %d\nstderr:\n%s", tc.name, code, stderr)
			}
			if !strings.Contains(stderr, tc.wantSubstr) {
				t.Errorf("expected stderr to contain %q, got:\n%s", tc.wantSubstr, stderr)
			}
		})
	}
}

func TestGateLinkVersionAndPassthrough(t *testing.T) {
	linkTool := getGoTool(t, "link")
	wantOut, err := exec.Command(linkTool, "-V=full").CombinedOutput()
	if err != nil {
		t.Fatalf("failed to run link -V=full: %v", err)
	}

	stdout, stderr, code := runGate(t, nil, "", linkTool, "-V=full")
	if code != 0 {
		t.Fatalf("expected exit 0 for link -V=full, got %d\nstderr: %s", code, stderr)
	}
	if stdout != string(wantOut) {
		t.Errorf("link version output mismatch:\ngot:  %q\nwant: %q", stdout, string(wantOut))
	}

	// Unrelated link invocation without rust/target/gusset must pass through.
	if err := checkLinkInvocation([]string{"-o", "/tmp/unrelated", "-L", "/usr/lib", "/tmp/_pkg_.a"}); err != nil {
		t.Errorf("expected unrelated link invocation to pass through, got: %v", err)
	}
}

func writeArchiveHashFile(t *testing.T, path, hash string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	content := fmt.Sprintf("package gusseterr\n\nconst ArchiveHash = %q\n", hash)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestGateLinkRejectsStaleLTOAndMissingSymbol(t *testing.T) {
	linkTool := getGoTool(t, "link")
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("failed to resolve repo root: %v", err)
	}
	stagedArchive := filepath.Join(repoRoot, "rust", "target", "gusset", "libgusset.a")
	stagedData, err := os.ReadFile(stagedArchive)
	if err != nil {
		t.Skipf("staged archive %s not present (run cargo build --release && scripts/stage-gusset.sh): %v", stagedArchive, err)
	}
	stagedSum := sha256.Sum256(stagedData)
	stagedHash := hex.EncodeToString(stagedSum[:])

	// Positive check: real staged archive passes checkLinkInvocation.
	if err := checkLinkInvocation([]string{"-L", filepath.Dir(stagedArchive)}); err != nil {
		t.Fatalf("expected real staged archive to pass link check, got: %v", err)
	}

	makeFakeRepo := func(t *testing.T, archiveBytes []byte, hashValue, exportsTxt string) (string, string) {
		t.Helper()
		root := t.TempDir()
		gussetDir := filepath.Join(root, "rust", "target", "gusset")
		if err := os.MkdirAll(gussetDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(gussetDir, "libgusset.a"), archiveBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		writeArchiveHashFile(t, filepath.Join(root, "internal", "gusseterr", "zz_archive_hash.go"), hashValue)
		if err := os.WriteFile(filepath.Join(root, "internal", "gusseterr", "exports.txt"), []byte(exportsTxt), 0o644); err != nil {
			t.Fatal(err)
		}
		return root, gussetDir
	}

	t.Run("sha256_mismatch", func(t *testing.T) {
		_, gussetDir := makeFakeRepo(t, stagedData, strings.Repeat("0", 64), "gosree_gusset_init\n")
		_, stderr, code := runGate(t, nil, "", linkTool, "-L", gussetDir, "-o", filepath.Join(gussetDir, "out"))
		if code != 3 {
			t.Fatalf("expected exit code 3 on SHA-256 mismatch, got %d\nstderr:\n%s", code, stderr)
		}
		if !strings.Contains(stderr, "SHA-256 mismatch") {
			t.Errorf("expected SHA-256 mismatch diagnostic, got:\n%s", stderr)
		}
	})

	t.Run("missing_exported_symbol", func(t *testing.T) {
		_, gussetDir := makeFakeRepo(t, stagedData, stagedHash, "gosree_gusset_init\ngosree_nonexistent_export\n")
		_, stderr, code := runGate(t, nil, "", linkTool, "-L", gussetDir, "-o", filepath.Join(gussetDir, "out"))
		if code != 3 {
			t.Fatalf("expected exit code 3 on missing symbol, got %d\nstderr:\n%s", code, stderr)
		}
		if !strings.Contains(stderr, "missing exported symbol") {
			t.Errorf("expected missing exported symbol diagnostic, got:\n%s", stderr)
		}
	})

	t.Run("importcfg_detection", func(t *testing.T) {
		root, gussetDir := makeFakeRepo(t, stagedData, strings.Repeat("f", 64), "gosree_gusset_init\n")
		fakePkgArchive := filepath.Join(root, "_pkg_.a")
		payload := fmt.Sprintf(`[["cgo_ldflag","-L%s"]]`, gussetDir)
		if err := os.WriteFile(fakePkgArchive, []byte(payload), 0o644); err != nil {
			t.Fatal(err)
		}
		importCfg := filepath.Join(root, "importcfg.link")
		cfgLine := fmt.Sprintf("packagefile github.com/bharathvbcr/gosree/internal/gusseterr=%s\n", fakePkgArchive)
		if err := os.WriteFile(importCfg, []byte(cfgLine), 0o644); err != nil {
			t.Fatal(err)
		}
		_, stderr, code := runGate(t, nil, "", linkTool, "-importcfg", importCfg, "-o", filepath.Join(root, "out"))
		if code != 3 {
			t.Fatalf("expected exit code 3 via -importcfg on hash mismatch, got %d\nstderr:\n%s", code, stderr)
		}
		if !strings.Contains(stderr, "SHA-256 mismatch") {
			t.Errorf("expected SHA-256 mismatch diagnostic via -importcfg, got:\n%s", stderr)
		}
	})

	t.Run("lto_section_rejected", func(t *testing.T) {
		unstrippedArchive := filepath.Join(repoRoot, "rust", "target", "release", "libgusset.a")
		unstrippedData, err := os.ReadFile(unstrippedArchive)
		if err != nil {
			t.Skipf("unstripped archive %s not present: %v", unstrippedArchive, err)
		}
		sum := sha256.Sum256(unstrippedData)
		_, gussetDir := makeFakeRepo(t, unstrippedData, hex.EncodeToString(sum[:]), "gosree_gusset_init\n")
		_, stderr, code := runGate(t, nil, "", linkTool, "-L", gussetDir, "-o", filepath.Join(gussetDir, "out"))
		if code != 3 {
			t.Fatalf("expected exit code 3 on archive with LTO sections, got %d\nstderr:\n%s", code, stderr)
		}
		if !strings.Contains(stderr, ".llvmbc") && !strings.Contains(stderr, "disallowed LTO section") {
			t.Errorf("expected LTO section diagnostic, got:\n%s", stderr)
		}
	})
}
