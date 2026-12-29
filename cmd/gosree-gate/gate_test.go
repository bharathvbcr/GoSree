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

func TestSaltCgoVersionOutput(t *testing.T) {
	dir := t.TempDir()
	salt := func(raw, fp, dir string) string {
		t.Helper()
		out, err := saltCgoVersionOutput(raw, fp, dir)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	const raw = "cgo version go1.28rc1\n"
	first := salt(raw, "fp1", dir)
	if !strings.HasPrefix(first, "cgo version go1.28rc1 gosree-gate=fp1-") {
		t.Errorf("unexpected salted output %q", first)
	}
	if again := salt(raw, "fp1", dir); again != first {
		t.Errorf("the output changed from %q to %q without a reason", first, again)
	}
	if salt(raw, "fp2", dir) == first {
		t.Error("another gate gets the same output")
	}
	if salt(raw, "fp1", t.TempDir()) == first {
		t.Error("a gate with another directory of attestations gets the same output")
	}
	if err := os.RemoveAll(filepath.Join(dir, "cgo-attest")); err != nil {
		t.Fatal(err)
	}
	if salt(raw, "fp1", dir) == first {
		t.Error("a gate that lost its attestations gets the same output")
	}
	if old := "cgo version go1.27.5\n"; salt(old, "fp1", dir) != old {
		t.Error("the output of a cgo whose files are not cached by themselves was salted")
	}
	devel := "cgo version devel go1.29-abc1234 Tue Dec 1 00:00:00 2026 +0000 buildID=a/b\n"
	if out := salt(devel, "fp1", dir); out == devel || !strings.Contains(out, "buildID=a/") {
		t.Errorf("unexpected salted output of a development version: %q", out)
	}

	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := saltCgoVersionOutput(raw, "fp1", file); err == nil {
		t.Errorf("no error without a directory for attestations, got %q", out)
	}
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

	// Go 1.28 writes _cgo_import.go to a directory of its own.
	writeImport := func(pkgName, src string) string {
		t.Helper()
		file := filepath.Join(t.TempDir(), "_cgo_import.go")
		if err := os.WriteFile(file, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		if pkgName != "" {
			attestCgoOutputs(parseCgoArgs([]string{"-dynpackage", pkgName, "-dynimport", "_cgo_.o", "-dynout", file}), cacheDir, fp)
		}
		return file
	}
	notDir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notDir, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := attestCgoOutputs(parseCgoArgs([]string{"-objdir", workDir, "-importpath", "net", "--", stdNetFile}), notDir, fp); err == nil {
		t.Error("no error for generated files that got no attestation")
	}

	split := writeImport("net", "package net\n\n//go:cgo_import_dynamic _ _ \"libc.so.6\"\n")
	if !isStandardLibrary(makeCA("net", stdNetFile, validCgo1, glueGoTypes, split), cacheDir, fp) {
		t.Error("expected a stdlib unit with _cgo_import.go in a directory of its own to return true")
	}
	// macOS's $TMPDIR goes through a symlink. A _cgo_import.go that is itself a symlink is not cgo's.
	linkDir := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(t.TempDir(), linkDir); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(linkDir, "_cgo_import.go")
	attestLinked := func() {
		attestCgoOutputs(parseCgoArgs([]string{"-dynpackage", "net", "-dynimport", "_cgo_.o", "-dynout", linked}), cacheDir, fp)
	}
	if err := os.Symlink(writeImport("", "package net\n\n//go:cgo_import_dynamic c\n"), linked); err != nil {
		t.Fatal(err)
	}
	attestLinked()
	if isStandardLibrary(makeCA("net", stdNetFile, validCgo1, glueGoTypes, linked), cacheDir, fp) {
		t.Error("expected a _cgo_import.go that is a symlink to a file elsewhere to return false")
	}
	if err := os.Remove(linked); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(linked, []byte("package net\n\n//go:cgo_import_dynamic d\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	attestLinked()
	if !isStandardLibrary(makeCA("net", stdNetFile, validCgo1, glueGoTypes, linked), cacheDir, fp) {
		t.Error("expected a stdlib unit with _cgo_import.go in a directory reached through a symlink to return true")
	}
	if isStandardLibrary(makeCA("net", stdNetFile, split), cacheDir, fp) {
		t.Error("expected _cgo_import.go without another cgo output of the package to return false")
	}
	if isStandardLibrary(makeCA("net", stdNetFile, validCgo1, split, userFile), cacheDir, fp) {
		t.Error("expected a user file next to an attested _cgo_import.go to return false")
	}
	if isStandardLibrary(makeCA("net", stdNetFile, validCgo1, glueGoTypes, split), cacheDir, "fp-other") {
		t.Error("expected a _cgo_import.go attested by another gate to return false")
	}
	for name, file := range map[string]string{
		"for another package name": writeImport("user", "package net\n\n//go:cgo_import_dynamic a\n"),
		"by nobody":                writeImport("", "package net\n\n//go:cgo_import_dynamic b\n"),
	} {
		if isStandardLibrary(makeCA("net", stdNetFile, validCgo1, glueGoTypes, file), cacheDir, fp) {
			t.Errorf("expected a _cgo_import.go attested %s to return false", name)
		}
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

	t.Run("sanitizers", func(t *testing.T) {
		ca := parseCompileArgs([]string{"-race", "-asan", "-msan=true", "-asan=false", "-D", "-std", "a.go"})
		if !ca.race || !ca.msan || ca.asan || ca.std || len(ca.goFiles) != 1 {
			t.Errorf("unexpected parsed args: %+v", ca)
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

// TestParseCompileArgsPositionals: the compiler stops reading flags at the first positional argument
// and compiles every argument from there on, whatever its name.
func TestParseCompileArgsPositionals(t *testing.T) {
	cases := []struct {
		name      string
		args      []string
		goFiles   []string
		notSource []string
	}{
		{"flag after a source file", []string{"-p", "main", "a.go", "-D", "evil.go"}, []string{"a.go", "evil.go"}, []string{"-D"}},
		{"-- after a source file", []string{"-p", "main", "a.go", "--", "b.go"}, []string{"a.go", "b.go"}, []string{"--"}},
		{"other suffix", []string{"-p", "main", "a.go", "evil.txt"}, []string{"a.go"}, []string{"evil.txt"}},
		{"other suffix first", []string{"-p", "main", "evil.txt", "-std", "a.go"}, []string{"a.go"}, []string{"evil.txt", "-std"}},
		{"other suffix after --", []string{"-p", "main", "--", "a.go", "evil.txt"}, []string{"a.go"}, []string{"evil.txt"}},
		{"dash and empty", []string{"-p", "main", "-", "", "a.go"}, []string{"a.go"}, []string{"-", ""}},
		{"response file", []string{"-p", "main", "@args.go", "a.go"}, []string{"a.go"}, []string{"@args.go"}},
		{"flag value response file", []string{"-trimpath", "@args1.txt"}, nil, []string{"@args1.txt"}},
		{"double-dash flag value response file", []string{"--trimpath", "@args1.txt"}, nil, []string{"@args1.txt"}},
		{"pkg flag value response file", []string{"-p", "@args.txt"}, nil, []string{"@args.txt"}},
		{"flag value response file with source", []string{"-trimpath", "@args2.txt", "clean.go"}, []string{"clean.go"}, []string{"@args2.txt"}},
		{"version query with flag value response file", []string{"-V", "-trimpath", "@args.txt"}, nil, []string{"@args.txt"}},
		{"inline equals @ literal", []string{"-p", "main", "-trimpath=@literal", "clean.go"}, []string{"clean.go"}, nil},
		{"only source files", []string{"-p", "main", "-pack", "./a.go", "/x/b.go"}, []string{"./a.go", "/x/b.go"}, nil},
		{"-- then only source files", []string{"-p", "main", "--", "-a.go", "b.go"}, []string{"-a.go", "b.go"}, nil},
		{"no source files", []string{"-V=full"}, nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ca := parseCompileArgs(tc.args)
			if !slices.Equal(ca.goFiles, tc.goFiles) || !slices.Equal(ca.notSource, tc.notSource) {
				t.Errorf("goFiles %q, notSource %q; want %q, %q", ca.goFiles, ca.notSource, tc.goFiles, tc.notSource)
			}
			if ca.std {
				t.Error("-std after a positional argument is a file name, not a flag")
			}
			if strings.HasPrefix(ca.pkgPath, "@") {
				t.Errorf("pkgPath should not capture response file token %q", ca.pkgPath)
			}
		})
	}
}

// TestCompileValueFlagsMatchToolchain compares compileValueFlags with the flags this toolchain's
// compiler lists. A value-taking flag missing from the table makes the gate read its value as the
// first source file, and one listed there by mistake hides a source file as its value.
func TestCompileValueFlagsMatchToolchain(t *testing.T) {
	out, _ := exec.Command(getGoCompileTool(t), "-h").CombinedOutput() // -h exits 2
	takesValue := toolFlags(string(out))
	if !takesValue["-o"] || !takesValue["-p"] || !takesValue["-importcfg"] {
		t.Fatalf("cannot read the flags in the output of compile -h:\n%s", out)
	}
	if v, listed := takesValue["-pack"]; !listed || v {
		t.Fatalf("compile -h should list -pack as a flag without a value:\n%s", out)
	}
	for name, value := range takesValue {
		if value && !compileValueFlags[name] {
			t.Errorf("the compiler's %s takes a value but is not in compileValueFlags", name)
		}
		if !value && compileValueFlags[name] {
			t.Errorf("compileValueFlags has %s, but the compiler's %s takes no value", name, name)
		}
	}
	// A flag only another Go version has stays in the table: this compiler rejects it anyway.
	for name := range compileValueFlags {
		if _, listed := takesValue[name]; !listed {
			t.Logf("%s is in compileValueFlags but not in this toolchain's compile -h", name)
		}
	}
}

// toolFlags reads the output of a tool's -h, as package flag prints it, and reports for each flag
// whether it takes a value. A flag with one is "  -name kind"; one without is "  -name" alone, or
// "  -n<tab>usage" when the name is one letter.
func toolFlags(help string) map[string]bool {
	flags := map[string]bool{}
	for line := range strings.Lines(help) {
		if !strings.HasPrefix(line, "  -") {
			continue
		}
		head, _, _ := strings.Cut(strings.TrimSpace(line), "\t")
		name, kind, _ := strings.Cut(head, " ")
		flags[name] = kind != ""
	}
	return flags
}

// TestGatePositionalWithoutGoSuffixHalt runs the gate on command lines the real compiler accepts and
// compiles an unsafe file from, although that file's name or place hides it from the analysis.
func TestGatePositionalWithoutGoSuffixHalt(t *testing.T) {
	compileTool := getGoCompileTool(t)
	dir := t.TempDir()
	clean := "package main\n\nfunc main() {}\n"
	evil := "package main\n\nimport \"unsafe\"\n\nfunc E(p *int) uintptr { return uintptr(unsafe.Pointer(p)) }\n"
	for name, src := range map[string]string{
		"a.go": clean, "evil.go": evil, "evil.txt": evil, "-D": "package main\n", "args": "evil.go", "args.go": "evil.go",
		"args_trimpath.txt": "foo\nevil.go\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name string
		args []string
	}{
		{"flag_name_after_source", []string{"a.go", "-D", "evil.go"}},
		{"other_suffix", []string{"a.go", "evil.txt"}},
		{"other_suffix_alone", []string{"evil.txt"}},
		{"other_suffix_after_dashes", []string{"--", "a.go", "evil.txt"}},
		{"other_suffix_alone_after_dashes", []string{"--", "evil.txt"}},
		{"response_file", []string{"a.go", "@args"}},
		{"response_file_go_suffix", []string{"a.go", "@args.go"}},
		{"flag_value_response_file_pure", []string{"-trimpath", "@args_trimpath.txt"}},
		{"flag_value_response_file_double_dash", []string{"--trimpath", "@args_trimpath.txt"}},
		{"flag_value_response_file_mixed", []string{"-trimpath", "@args_trimpath.txt", "a.go"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The compiler itself takes the command line: without the gate the unsafe code is built.
			// It is given an empty importcfg, which is enough for package unsafe.
			cfg := filepath.Join(dir, "importcfg")
			if err := os.WriteFile(cfg, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			args := func(out string) []string {
				return append([]string{"-p", "main", "-importcfg", cfg, "-o", out}, tc.args...)
			}
			direct := exec.Command(compileTool, args(filepath.Join(dir, tc.name+"_direct.a"))...)
			direct.Dir = dir
			if out, err := direct.CombinedOutput(); err != nil {
				t.Fatalf("the compiler rejects this command line, so the case tests nothing: %v\n%s", err, out)
			}

			outObj := filepath.Join(dir, tc.name+".a")
			_, stderr, code := runGate(t, nil, dir, append([]string{compileTool}, args(outObj)...)...)
			if code != 3 {
				t.Errorf("exit code %d, want 3\nstderr:\n%s", code, stderr)
			}
			if !strings.Contains(stderr, "source files must be named *.go") {
				t.Errorf("stderr does not name the refused argument:\n%s", stderr)
			}
			if _, err := os.Stat(outObj); !os.IsNotExist(err) {
				t.Errorf("the gate let the compiler write %s", outObj)
			}
		})
	}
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

// TestListExportsIgnoresTheModule: where the standard library's export data is does not depend on the
// module in the directory of the build, but does on GOFLAGS, with relative paths in it.
func TestListExportsIgnoresTheModule(t *testing.T) {
	out, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		t.Fatal(err)
	}
	goroot, dir := strings.TrimSpace(string(out)), t.TempDir()
	for name, body := range map[string]string{
		"go.mod":  "module example.com/m\n\ngo 1.999\n\nbogus\n",
		"go.work": "bogus\n",
		"alt.mod": "bogus\n",
		"ov.json": `{"Replace": {"new.go": "missing.go"}}`,
		"bad.txt": "bogus",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)
	t.Setenv("GOWORK", "")
	t.Setenv("GOTOOLCHAIN", "go1.999.0+auto")
	list := func(goflags string) (map[string]string, error) {
		t.Setenv("GOFLAGS", goflags)
		return listExports(goroot, compileArgs{}, []string{"errors", "internal/abi"})
	}
	for _, goflags := range []string{"", "-mod=mod", "-mod=vendor", "-modfile=alt.mod", "-mod=mod -modfile=alt.mod -modcacherw -overlay=ov.json -tags=extra"} {
		exports, err := list(goflags)
		if err != nil {
			t.Errorf("GOFLAGS=%q: %v", goflags, err)
		} else if exports["errors"] == "" || exports["internal/abi"] == "" {
			t.Errorf("GOFLAGS=%q: got only %v", goflags, exports)
		}
	}
	if _, err := list("-overlay=bad.txt"); err == nil {
		t.Error("the -overlay in GOFLAGS was not used")
	}
}
