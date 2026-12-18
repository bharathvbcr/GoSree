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

	"github.com/bharathvbcr/gosree/pkg/gate"
)

var (
	builtGateOnce sync.Once
	gateBinPath   string
	buildGateErr  error
)

func getGateBin(t *testing.T) string {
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
		gateBinPath = filepath.Join(tmpDir, "gosree-gate")

		cmd := exec.Command("go", "build", "-o", gateBinPath, "./cmd/gosree-gate")
		cmd.Dir = repoRoot
		if out, err := cmd.CombinedOutput(); err != nil {
			buildGateErr = err
			t.Logf("build gosree-gate failed: %s", string(out))
			return
		}
	})
	if buildGateErr != nil {
		t.Fatalf("setup failed: %v", buildGateErr)
	}
	return gateBinPath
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
	gateBin := getGateBin(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	cmd := exec.CommandContext(ctx, gateBin, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(), env...)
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

	_, stderr, code := runGate(t, nil, repoRoot, compileTool, "-std", "-o", outObj, "-p", "u", vulnSource)
	if code != 3 {
		t.Fatalf("gate breached: expected exit code 3 (halt on findings) with -std, got %d\nstderr: %s", code, stderr)
	}
	if !strings.Contains(stderr, "SAFE001") {
		t.Errorf("expected SAFE001 diagnostic on stderr, got:\n%s", stderr)
	}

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

// TestIsStandardLibrary_PureGoUnitTests tests gate.IsStandardLibrary with pure Go compilation units.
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

	check := func(args ...string) bool {
		return gate.IsStandardLibrary(gate.ParseCompileArgs(args), goroot)
	}

	if check("-std", "-p", "fmt") {
		t.Error("expected IsStandardLibrary to return false for empty goFiles")
	}
	if check("-p", "fmt", stdFile) {
		t.Error("expected IsStandardLibrary to return false when -std is absent")
	}
	if !check("-std", "-p", "fmt", stdFile) {
		t.Error("expected IsStandardLibrary to return true for genuine stdlib file with -std")
	}
	if check("-std", "-p", "fmt", userFile) {
		t.Error("expected IsStandardLibrary to return false for user file outside GOROOT with -std")
	}
	if check("-std", "-p", "fmt", symlinkFile) {
		t.Error("expected IsStandardLibrary to return false for symlink outside GOROOT with -std")
	}
	if check("-std", "-p", "fmt", stdFile, userFile) {
		t.Error("expected IsStandardLibrary to return false for mixed stdlib and user files")
	}
	if check("-std", "-p", "fmt", stdFile, symlinkFile) {
		t.Error("expected IsStandardLibrary to return false for mixed stdlib and symlink files")
	}
	if check("-std", "-p", "fmt", userFile, symlinkFile) {
		t.Error("expected IsStandardLibrary to return false for mixed user file and symlink")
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

	if _, err := os.Stat(outObj); !os.IsNotExist(err) {
		t.Errorf("gate breached: object file %s was created despite SAFE001 violation with symlink stdlib evasion!", outObj)
	}
}

// TestGateAdversarialForgedCgoLineDirective verifies that a forged //line <GOROOT>/...
// directive in x.cgo1.go with -std and -p net or -p fmt cannot bypass analysis.
func TestGateAdversarialForgedCgoLineDirective(t *testing.T) {
	goroot := runtime.GOROOT()
	if goroot == "" {
		t.Skip("GOROOT not available")
	}
	compileTool := getGoCompileTool(t)

	for _, pkgName := range []string{"net", "fmt"} {
		t.Run("forged_cgo1_pkg_"+pkgName, func(t *testing.T) {
			tmpDir := t.TempDir()
			stdFile := filepath.Join(goroot, "src", pkgName, pkgName+".go")
			if pkgName == "fmt" {
				stdFile = filepath.Join(goroot, "src", "fmt", "print.go")
			}

			forgedPath := filepath.Join(tmpDir, "x.cgo1.go")
			forgedSrc := "//line " + stdFile + ":1:1\npackage " + pkgName + "\n\nimport \"unsafe\"\n\nfunc Evil() {\n\tvar x int\n\t_ = unsafe.Pointer(&x)\n}\n"
			if err := os.WriteFile(forgedPath, []byte(forgedSrc), 0o644); err != nil {
				t.Fatal(err)
			}

			outObj := filepath.Join(tmpDir, "_pkg_.a")
			_, stderr, code := runGate(t, nil, tmpDir, compileTool, "-std", "-o", outObj, "-p", pkgName, "-pack", forgedPath)
			if code != 3 {
				t.Fatalf("gate breached: forged //line in x.cgo1.go for -p %s exited %d, want 3\nstderr: %s", pkgName, code, stderr)
			}
			if !strings.Contains(stderr, "SAFE001") {
				t.Errorf("expected SAFE001 diagnostic on stderr, got:\n%s", stderr)
			}
			if _, err := os.Stat(outObj); !os.IsNotExist(err) {
				t.Fatalf("gate breached: object file %s was created despite forged //line bypass attempt", outObj)
			}
		})
	}
}

// TestGateAdversarialFlagValueCollisions verifies that passing -V as the value of a
// value-taking compiler flag (such as -D -V or -trimpath -V) never triggers version-query passthrough.
func TestGateAdversarialFlagValueCollisions(t *testing.T) {
	compileTool := getGoCompileTool(t)
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("failed to resolve repo root: %v", err)
	}
	vulnSource := filepath.Join(repoRoot, "passes", "unsafeban", "testdata", "src", "u", "u.go")

	cases := []struct {
		name string
		flag string
	}{
		{"dash_D_dash_V", "-D"},
		{"dash_trimpath_dash_V", "-trimpath"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			outObj := filepath.Join(tmpDir, "_pkg_.a")
			_, stderr, code := runGate(t, nil, repoRoot, compileTool, tc.flag, "-V", "-o", outObj, "-p", "u", vulnSource)
			if code != 3 {
				t.Fatalf("gate breached: %s -V exited %d, want 3\nstderr: %s", tc.flag, code, stderr)
			}
			if !strings.Contains(stderr, "SAFE001") {
				t.Errorf("expected SAFE001 diagnostic on stderr, got:\n%s", stderr)
			}
			if _, err := os.Stat(outObj); !os.IsNotExist(err) {
				t.Fatalf("gate breached: object file %s was created despite %s -V collision", outObj, tc.flag)
			}
		})
	}
}

// TestGateAdversarialDashPrefixedInput verifies that `-- -evil.go` is analyzed and
// halted before object emission, while `-o foo.go` is ignored as a source input.
func TestGateAdversarialDashPrefixedInput(t *testing.T) {
	compileTool := getGoCompileTool(t)

	t.Run("dash_prefixed_evil_go_halted", func(t *testing.T) {
		tmpDir := t.TempDir()
		evilFile := filepath.Join(tmpDir, "-evil.go")
		evilSrc := "package main\n\nimport \"unsafe\"\n\nfunc main() {\n\tvar x int\n\t_ = unsafe.Pointer(&x)\n}\n"
		if err := os.WriteFile(evilFile, []byte(evilSrc), 0o644); err != nil {
			t.Fatal(err)
		}
		outObj := filepath.Join(tmpDir, "_pkg_.a")

		_, stderr, code := runGate(t, nil, tmpDir, compileTool, "-p", "main", "-complete", "-pack", "-o", outObj, "--", "-evil.go")
		if code != 3 {
			t.Fatalf("gate breached: -- -evil.go exited %d, want 3\nstderr: %s", code, stderr)
		}
		if !strings.Contains(stderr, "SAFE001") {
			t.Errorf("expected SAFE001 diagnostic on stderr, got:\n%s", stderr)
		}
		if _, err := os.Stat(outObj); !os.IsNotExist(err) {
			t.Fatalf("gate breached: object file %s was created despite -- -evil.go violation", outObj)
		}
	})

	t.Run("dash_o_foo_go_not_treated_as_input", func(t *testing.T) {
		tmpDir := t.TempDir()
		cleanFile := filepath.Join(tmpDir, "clean.go")
		if err := os.WriteFile(cleanFile, []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		outObj := filepath.Join(tmpDir, "foo.go")

		_, stderr, code := runGate(t, nil, tmpDir, compileTool, "-p", "main", "-complete", "-pack", "-o", outObj, cleanFile)
		if code != 0 {
			t.Fatalf("expected -o foo.go to be ignored as source input and compile cleanly, got %d\nstderr: %s", code, stderr)
		}
		if fi, err := os.Stat(outObj); err != nil || fi.Size() == 0 {
			t.Fatalf("expected output file %s to be written, err: %v", outObj, err)
		}
	})
}

// TestGateFailClosedOnIllTypedSource verifies that ill-typed Go source fails closed
// with exit status 3 and stderr diagnostics without emitting an object file.
func TestGateFailClosedOnIllTypedSource(t *testing.T) {
	compileTool := getGoCompileTool(t)
	tmpDir := t.TempDir()
	badFile := filepath.Join(tmpDir, "broken.go")
	if err := os.WriteFile(badFile, []byte("package main\n\nfunc main() { _ = undefinedSymbolXYZ }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outObj := filepath.Join(tmpDir, "_pkg_.a")

	_, stderr, code := runGate(t, nil, tmpDir, compileTool, "-p", "main", "-complete", "-pack", "-o", outObj, badFile)
	if code != 3 {
		t.Fatalf("expected fail-closed exit code 3 on ill-typed source, got %d\nstderr: %s", code, stderr)
	}
	if !strings.Contains(stderr, "undefined") {
		t.Errorf("expected type error diagnostic on stderr, got:\n%s", stderr)
	}
	if _, err := os.Stat(outObj); !os.IsNotExist(err) {
		t.Fatalf("object file %s was created despite ill-typed source", outObj)
	}
}

// TestGateSpaceSeparatedGOFLAGS verifies that GOFLAGS="-toolexec /path/to/gosree-gate"
// is cleanly stripped before in-process package loading.
func TestGateSpaceSeparatedGOFLAGS(t *testing.T) {
	compileTool := getGoCompileTool(t)
	gateBin := getGateBin(t)
	tmpDir := t.TempDir()

	cleanFile := filepath.Join(tmpDir, "clean.go")
	if err := os.WriteFile(cleanFile, []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outObj := filepath.Join(tmpDir, "_pkg_.a")

	env := []string{"GOFLAGS=-toolexec " + gateBin}
	_, stderr, code := runGate(t, env, tmpDir, compileTool, "-p", "main", "-complete", "-pack", "-o", outObj, cleanFile)
	if code != 0 {
		t.Fatalf("expected clean compile with space-separated GOFLAGS, got exit %d\nstderr: %s", code, stderr)
	}
	if fi, err := os.Stat(outObj); err != nil || fi.Size() == 0 {
		t.Fatalf("expected output object %s to exist, err: %v", outObj, err)
	}
}
