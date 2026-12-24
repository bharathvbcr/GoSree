package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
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
	goroot := gate.ResolveGOROOT()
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

	cacheDir := t.TempDir()
	const fp = "test-fp"
	check := func(args ...string) bool {
		return gate.IsStandardLibrary(gate.ParseCompileArgs(args), goroot, cacheDir, fp)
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
	goroot := gate.ResolveGOROOT()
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
	goroot := gate.ResolveGOROOT()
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

func TestSaltVersionOutput(t *testing.T) {
	t.Run("release_toolchain", func(t *testing.T) {
		got, err := gate.SaltVersionOutput("compile version go1.27.0\n", "abcdef0123456789")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := "compile version go1.27.0 gosree-gate=abcdef0123456789\n"
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("release_toolchain_with_experiments", func(t *testing.T) {
		got, err := gate.SaltVersionOutput("compile version go1.27.0 X:regabiwrappers\n", "deadbeef")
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
		got1, err := gate.SaltVersionOutput(raw, "fp1")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		got2, err := gate.SaltVersionOutput(raw, "fp2")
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
		_, err := gate.SaltVersionOutput("compile version devel go1.28-abc1234\n", "fp1")
		if err == nil {
			t.Fatal("expected error for devel version missing buildID=")
		}
	})
}

func TestPolicyLoadAndMatching(t *testing.T) {
	t.Run("default_policy", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv(gate.PolicyEnvVar, "")
		pol, err := gate.LoadPolicy(dir)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := pol.ModeFor("example.com/foo/bar"); got != gate.ModeEnforce {
			t.Errorf("got %q, want %q", got, gate.ModeEnforce)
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
		if err := os.WriteFile(filepath.Join(root, gate.PolicyFileName), []byte(cfg), 0o644); err != nil {
			t.Fatal(err)
		}

		t.Setenv(gate.PolicyEnvVar, "")
		pol, err := gate.LoadPolicy(sub)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		cases := []struct {
			pkg  string
			want gate.PolicyMode
		}{
			{"example.com/app/internal", gate.ModeEnforce},
			{"github.com/third/party", gate.ModeFactsOnly},
			{"github.com/third/party/sub", gate.ModeFactsOnly},
			{"github.com/third/party2", gate.ModeEnforce}, // segment boundary
			{"github.com/third/party/critical", gate.ModeEnforce},
			{"github.com/third/party/critical/sub", gate.ModeEnforce},
			{"golang.org/x/sys/unix", gate.ModeSkip},
		}
		for _, tc := range cases {
			if got := pol.ModeFor(tc.pkg); got != tc.want {
				t.Errorf("ModeFor(%q) = %q, want %q", tc.pkg, got, tc.want)
			}
		}
	})

	t.Run("fail_closed_invalid_policies", func(t *testing.T) {
		t.Setenv(gate.PolicyEnvVar, filepath.Join(t.TempDir(), "does-not-exist.json"))
		if _, err := gate.LoadPolicy(""); err == nil {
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
			if _, err := gate.ParsePolicy([]byte(raw), "test"); err == nil {
				t.Errorf("case %d: expected error for invalid policy %q", i, raw)
			}
		}
	})
}

func TestIsStandardLibrary_CgoHardening(t *testing.T) {
	goroot := gate.ResolveGOROOT()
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

	validCgo1 := filepath.Join(workDir, "net.cgo1.go")
	validCgo1Src := "// Code generated by cmd/cgo; DO NOT EDIT.\npackage net\nvar _ = 1\n"
	if err := os.WriteFile(validCgo1, []byte(validCgo1Src), 0o644); err != nil {
		t.Fatal(err)
	}

	glueGoTypes := filepath.Join(workDir, "_cgo_gotypes.go")
	if err := os.WriteFile(glueGoTypes, []byte("// Code generated by cmd/cgo; DO NOT EDIT.\npackage net\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	glueImport := filepath.Join(workDir, "_cgo_import.go")
	if err := os.WriteFile(glueImport, []byte("package net\n//go:cgo_import_dynamic free free \"libc.so.6\"\n"), 0o644); err != nil {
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

	makeInv := func(pkg string, files ...string) gate.CompileInvocation {
		return gate.CompileInvocation{HasStd: true, PkgPath: pkg, GoFiles: files}
	}

	// Forged //line .cgo1.go WITHOUT cmd/cgo attestation MUST fail
	if gate.IsStandardLibrary(makeInv("net", stdNetFile, validCgo1, glueGoTypes, glueImport), goroot, cacheDir, fp) {
		t.Error("expected unattested .cgo1.go with forged //line to return false")
	}

	// Attest Pass 1 (primary cgo invocation with GOROOT/src/net input)
	pass1 := gate.ParseCgoArgs([]string{"-objdir", workDir, "-importpath", "net", "--", "-O2", stdNetFile})
	gate.AttestCgoOutputs(pass1, goroot, cacheDir, fp)

	// Attest Pass 2 (cgo -dynimport emitting _cgo_import.go)
	pass2 := gate.ParseCgoArgs([]string{"-dynpackage", "net", "-dynimport", filepath.Join(workDir, "_cgo_.o"), "-dynout", glueImport})
	gate.AttestCgoOutputs(pass2, goroot, cacheDir, fp)

	// Valid attested cgo stdlib compilation unit MUST pass
	if !gate.IsStandardLibrary(makeInv("net", stdNetFile, validCgo1, glueGoTypes, glueImport), goroot, cacheDir, fp) {
		t.Error("expected attested cgo stdlib unit to return true")
	}

	// Wrong fingerprint MUST fail
	if gate.IsStandardLibrary(makeInv("net", stdNetFile, validCgo1, glueGoTypes, glueImport), goroot, cacheDir, "fp-other") {
		t.Error("expected cgo attestation scoped to another fingerprint to return false")
	}

	// Wrong package path MUST fail
	if gate.IsStandardLibrary(makeInv("fmt", validCgo1), goroot, cacheDir, fp) {
		t.Error("expected cgo attestation scoped to net to fail for fmt")
	}

	// Mixed attested .cgo1.go + non-GOROOT regular .go file MUST fail
	if gate.IsStandardLibrary(makeInv("net", validCgo1, userFile), goroot, cacheDir, fp) {
		t.Error("expected mixed attested .cgo1.go + non-GOROOT .go file to return false")
	}

	// Unattested glue file alongside attested .cgo1.go MUST fail
	if gate.IsStandardLibrary(makeInv("net", validCgo1, unattestedGlue), goroot, cacheDir, fp) {
		t.Error("expected unattested glue file to return false")
	}

	// Tampering with attested .cgo1.go after attestation MUST fail (SHA-256 mismatch)
	if err := os.WriteFile(validCgo1, []byte(validCgo1Src+"// tampered\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if gate.IsStandardLibrary(makeInv("net", stdNetFile, validCgo1, glueGoTypes, glueImport), goroot, cacheDir, fp) {
		t.Error("expected tampered .cgo1.go to fail digest verification")
	}
}

func TestGateCgoMixedFileStdlibEvasionHalt(t *testing.T) {
	goroot := gate.ResolveGOROOT()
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

	_, stderr, code := runGate(t, []string{gate.GateCacheEnvVar + "=" + emptyCache}, tmpDir,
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

func TestIsStdlibPackageHardening(t *testing.T) {
	goroot := gate.ResolveGOROOT()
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
		if got := gate.IsStdlibPackage(tc.pkg, cleanRoot); got != tc.want {
			t.Errorf("IsStdlibPackage(%q) = %v, want %v", tc.pkg, got, tc.want)
		}
	}
}

func TestParseCompileArgsUnification(t *testing.T) {
	t.Run("flag_value_V_collisions", func(t *testing.T) {
		for _, flag := range []string{"-D", "-trimpath", "-coveragecfg", "-env", "-gendwarfinl", "-json", "-memprofilerate"} {
			inv := gate.ParseCompileArgs([]string{flag, "-V", "-p", "main", "-o", "out.a", "evil.go"})
			if inv.VersionQuery {
				t.Errorf("%s -V: expected VersionQuery=false, got true", flag)
			}
			if inv.PkgPath != "main" || inv.OutputFile != "out.a" || len(inv.GoFiles) != 1 || inv.GoFiles[0] != "evil.go" {
				t.Errorf("%s -V: unexpected parsed args: %+v", flag, inv)
			}
		}
	})

	t.Run("flag_value_std_and_p_collisions", func(t *testing.T) {
		invStd := gate.ParseCompileArgs([]string{"-D", "-std", "-p", "main", "evil.go"})
		if invStd.HasStd {
			t.Errorf("-D -std: expected HasStd=false, got true")
		}
		if invStd.PkgPath != "main" {
			t.Errorf("-D -std: expected PkgPath=main, got %q", invStd.PkgPath)
		}

		invPkg := gate.ParseCompileArgs([]string{"-D", "-p", "net", "evil.go"})
		if invPkg.PkgPath != "" {
			t.Errorf("-D -p net: expected PkgPath=\"\", got %q", invPkg.PkgPath)
		}
	})

	t.Run("double_dash_normalization", func(t *testing.T) {
		inv := gate.ParseCompileArgs([]string{"--std", "--p", "net", "--o=out.a", "--V=full", "a.go"})
		if !inv.HasStd || inv.PkgPath != "net" || inv.OutputFile != "out.a" || inv.VersionQuery {
			t.Errorf("double-dash normalization failed: %+v", inv)
		}
		vInv := gate.ParseCompileArgs([]string{"--V=full"})
		if !vInv.VersionQuery {
			t.Errorf("expected --V=full without go files to set VersionQuery=true: %+v", vInv)
		}
	})

	t.Run("end_of_flags_marker", func(t *testing.T) {
		inv := gate.ParseCompileArgs([]string{"-p", "main", "--", "-V", "-std", "-p", "net", "evil.go"})
		if inv.VersionQuery || inv.HasStd || inv.PkgPath != "main" {
			t.Errorf("flags after -- should not be parsed: %+v", inv)
		}
		if len(inv.GoFiles) != 1 || inv.GoFiles[0] != "evil.go" {
			t.Errorf("expected [evil.go], got %v", inv.GoFiles)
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
// is cleanly stripped before package export resolution.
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
			env := gate.CleanEnv(os.Environ())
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
