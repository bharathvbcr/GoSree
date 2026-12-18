package main_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildMatrixDXBuildTag(t *testing.T) {
	pkg := "./" + filepath.Join("tests", "stress", "testdata", "src", "dx_buildtag")

	// Text mode
	_, stderr, code := runGosree(t, pkg)
	if code != 3 {
		t.Fatalf("expected exit code 3 on dx_buildtag, got %d\nstderr: %s", code, stderr)
	}
	for _, wantFile := range []string{"visible.go", "generated.go", "hidden_windows.go", "hidden_tag.go", "hidden_ignore.go"} {
		if !strings.Contains(stderr, wantFile) {
			t.Errorf("expected SAFE001 finding in %s, stderr:\n%s", wantFile, stderr)
		}
	}

	// JSON mode
	stdout, stderr, code := runGosree(t, "-json", pkg)
	if code != 3 {
		t.Fatalf("expected exit code 3 on dx_buildtag -json, got %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	for _, wantFile := range []string{"hidden_windows.go", "hidden_tag.go", "hidden_ignore.go"} {
		if !strings.Contains(stdout, wantFile) {
			t.Errorf("expected SAFE001 finding in %s in JSON output, stdout:\n%s", wantFile, stdout)
		}
	}
}

func TestStaleHatchExits3(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "go.mod"), []byte("module example.com/staletest\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	src := `package staletest

func clean() int {
	//gosree:unsafe unused hatch should report SAFE007
	return 42
}
`
	if err := os.WriteFile(filepath.Join(tmpDir, "stale.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	bin := getExitGosreeBin(t)
	cmd := exec.Command(bin, ".")
	cmd.Dir = tmpDir
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf
	err := cmd.Run()
	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			t.Fatalf("failed to run gosree: %v", err)
		}
	}
	stderr := stderrBuf.String()
	if code != 3 {
		t.Fatalf("expected exit code 3 on stale hatch, got %d\nstderr: %s", code, stderr)
	}
	if !strings.Contains(stderr, "SAFE007") {
		t.Errorf("expected SAFE007 diagnostic on stderr, got:\n%s", stderr)
	}
}
