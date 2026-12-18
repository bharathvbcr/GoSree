package gates

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func stageGussetScriptPath(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("GOSREE_STAGE_GUSSET_SCRIPT"); p != "" {
		return p
	}
	p, err := filepath.Abs(filepath.Join("..", "..", "scripts", "stage-gusset.sh"))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// buildArchiveWithLTO builds a minimal ELF static archive containing two defined global symbols
// (gosree_test_sym_a, gosree_test_sym_b) and a synthetic .llvmbc LTO section.
func buildArchiveWithLTO(t *testing.T, dir, archiveName string) string {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("ELF archive synthesis test runs on Linux")
	}
	for _, bin := range []string{"cc", "ar", "objcopy", "readelf", "nm", "bash"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("required tool %q not on PATH", bin)
		}
	}

	cFile := filepath.Join(dir, "sample.c")
	oFile := filepath.Join(dir, "sample.o")
	bcFile := filepath.Join(dir, "fake.bc")
	aFile := filepath.Join(dir, archiveName)

	cSrc := "int gosree_test_sym_a(void) { return 1; }\nint gosree_test_sym_b(void) { return 2; }\n"
	if err := os.WriteFile(cFile, []byte(cSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bcFile, []byte("BC\xc0\xdeFAKEBITCODE"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("cc", "-c", "-o", oFile, cFile).CombinedOutput(); err != nil {
		t.Fatalf("cc -c failed: %v\n%s", err, out)
	}
	if out, err := exec.Command("objcopy", "--add-section", ".llvmbc="+bcFile, "--", oFile).CombinedOutput(); err != nil {
		t.Fatalf("objcopy --add-section failed: %v\n%s", err, out)
	}
	if out, err := exec.Command("ar", "rcs", aFile, oFile).CombinedOutput(); err != nil {
		t.Fatalf("ar rcs failed: %v\n%s", err, out)
	}
	return aFile
}

// setupStageSandbox copies stage-gusset.sh into a temporary repo root so ROOT/rust/target/gusset/libgusset.a
// is isolated from the real repository checkout.
func setupStageSandbox(t *testing.T) (sandboxRoot, scriptCopy, dstArchive string) {
	t.Helper()
	sandboxRoot = t.TempDir()
	scriptsDir := filepath.Join(sandboxRoot, "scripts")
	if err := os.MkdirAll(scriptsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(stageGussetScriptPath(t))
	if err != nil {
		t.Fatal(err)
	}
	scriptCopy = filepath.Join(scriptsDir, "stage-gusset.sh")
	if err := os.WriteFile(scriptCopy, data, 0o755); err != nil {
		t.Fatal(err)
	}
	dstDir := filepath.Join(sandboxRoot, "rust", "target", "gusset")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dstArchive = filepath.Join(dstDir, "libgusset.a")
	return sandboxRoot, scriptCopy, dstArchive
}

func runStageScript(t *testing.T, workDir, script string, extraEnv []string, args ...string) (string, string, int) {
	t.Helper()
	cmd := exec.Command("bash", append([]string{script}, args...)...)
	cmd.Dir = workDir
	cmd.Env = append(os.Environ(), extraEnv...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return out.String(), errb.String(), code
}

func TestStageGussetDashPrefixedPaths(t *testing.T) {
	sandbox, script, dst := setupStageSandbox(t)
	buildArchiveWithLTO(t, sandbox, "-dash-src.a")

	stdout, stderr, code := runStageScript(t, sandbox, script, nil, "-dash-src.a")
	if code != 0 {
		t.Fatalf("stage-gusset.sh failed on dash-prefixed source path (exit %d)\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if _, err := os.Stat(dst); err != nil {
		t.Fatalf("staged archive not created at %s: %v", dst, err)
	}
	secOut, err := exec.Command("readelf", "-S", "-W", "--", dst).CombinedOutput()
	if err != nil {
		t.Fatalf("readelf failed: %v\n%s", err, secOut)
	}
	if strings.Contains(string(secOut), ".llvmbc") {
		t.Fatalf("staged archive still contains .llvmbc:\n%s", secOut)
	}
}

func TestStageGussetRejectsUnstrippedLTOSections(t *testing.T) {
	sandbox, script, dst := setupStageSandbox(t)
	src := buildArchiveWithLTO(t, sandbox, "input.a")

	const sentinel = "SENTINEL_UNMODIFIED_ARCHIVE"
	if err := os.WriteFile(dst, []byte(sentinel), 0o644); err != nil {
		t.Fatal(err)
	}

	// Fake objcopy that succeeds without stripping .llvmbc.
	fakeObjcopy := filepath.Join(t.TempDir(), "fake-objcopy")
	fakeSrc := "#!/usr/bin/env bash\nif [[ \"${1:-}\" == \"--version\" ]]; then echo 'fake-objcopy 1.0'; exit 0; fi\nexit 0\n"
	if err := os.WriteFile(fakeObjcopy, []byte(fakeSrc), 0o755); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, code := runStageScript(t, sandbox, script, []string{"OBJCOPY=" + fakeObjcopy}, src)
	if code == 0 {
		t.Fatalf("stage-gusset.sh succeeded despite unstripped .llvmbc section\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	if !strings.Contains(stderr, ".llvmbc") {
		t.Errorf("expected stderr to report remaining .llvmbc section, got:\n%s", stderr)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != sentinel {
		t.Fatalf("destination archive was modified despite post-strip failure")
	}
}

func TestStageGussetRejectsLostGlobalSymbols(t *testing.T) {
	sandbox, script, dst := setupStageSandbox(t)
	src := buildArchiveWithLTO(t, sandbox, "input.a")

	const sentinel = "SENTINEL_UNMODIFIED_ARCHIVE"
	if err := os.WriteFile(dst, []byte(sentinel), 0o644); err != nil {
		t.Fatal(err)
	}

	realObjcopy, err := exec.LookPath("objcopy")
	if err != nil {
		t.Skip("no objcopy on PATH")
	}

	// Fake objcopy that removes LTO sections AND drops a defined global symbol.
	fakeObjcopy := filepath.Join(t.TempDir(), "strip-sym-objcopy")
	fakeSrc := "#!/usr/bin/env bash\n" +
		"if [[ \"${1:-}\" == \"--version\" ]]; then echo 'strip-sym-objcopy 1.0'; exit 0; fi\n" +
		"exec " + realObjcopy + " --strip-symbol=gosree_test_sym_b \"$@\"\n"
	if err := os.WriteFile(fakeObjcopy, []byte(fakeSrc), 0o755); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, code := runStageScript(t, sandbox, script, []string{"OBJCOPY=" + fakeObjcopy}, src)
	if code == 0 {
		t.Fatalf("stage-gusset.sh succeeded despite lost global symbol\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	if !strings.Contains(stderr, "defined global symbols changed") {
		t.Errorf("expected stderr to report changed global symbols, got:\n%s", stderr)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != sentinel {
		t.Fatalf("destination archive was modified despite symbol verification failure")
	}
}

func TestStageGussetFailsClosedWithoutVerificationTools(t *testing.T) {
	sandbox, script, dst := setupStageSandbox(t)
	src := buildArchiveWithLTO(t, sandbox, "input.a")

	const sentinel = "SENTINEL_UNMODIFIED_ARCHIVE"
	if err := os.WriteFile(dst, []byte(sentinel), 0o644); err != nil {
		t.Fatal(err)
	}

	_, stderr, code := runStageScript(t, sandbox, script, []string{"READELF=/nonexistent/readelf"}, src)
	if code == 0 {
		t.Fatalf("stage-gusset.sh succeeded with broken READELF")
	}
	if !strings.Contains(stderr, "READELF") {
		t.Errorf("expected stderr to mention READELF, got:\n%s", stderr)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != sentinel {
		t.Fatalf("destination archive was modified when READELF failed")
	}

	_, stderr, code = runStageScript(t, sandbox, script, []string{"NM=/nonexistent/nm"}, src)
	if code == 0 {
		t.Fatalf("stage-gusset.sh succeeded with broken NM")
	}
	if !strings.Contains(stderr, "NM") {
		t.Errorf("expected stderr to mention NM, got:\n%s", stderr)
	}
	got, err = os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != sentinel {
		t.Fatalf("destination archive was modified when NM failed")
	}
}
