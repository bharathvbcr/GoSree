package main_test

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func runGosreeInDir(t *testing.T, dir string, args ...string) (string, string, int) {
	t.Helper()
	bin := getExitGosreeBin(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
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

func TestExcludedBuildTagScanning(t *testing.T) {
	modDir := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.com/buildtagtest\n\ngo 1.24\n",
		"visible.go": `package buildtagtest

func Clean(x int) int { return x + 1 }
`,
		"hidden_ignore.go": `//go:build ignore

package buildtagtest

import "unsafe"

func punIgnore(p *int) *float64 { return (*float64)(unsafe.Pointer(p)) }
`,
		"hidden_windows.go": `package buildtagtest

import "syscall"

func punWindows(fd, addr uintptr) {
	_, _, _ = syscall.Syscall(0, fd, addr, 16)
}
`,
		"hidden_tag.go": `//go:build gosree_off

package buildtagtest

import "reflect"

func punTag(cases []reflect.SelectCase) {
	_, _, _ = reflect.Select(cases)
}
`,
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(modDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Text mode must flag all 3 excluded files and exit with status 3.
	stdout, stderr, code := runGosreeInDir(t, modDir, "./...")
	if code != 3 {
		t.Fatalf("text mode: expected exit code 3, got %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	for _, want := range []string{"hidden_ignore.go", "hidden_windows.go", "hidden_tag.go", "SAFE001"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("text mode: expected %q in stderr, got:\n%s", want, stderr)
		}
	}

	// 2. JSON mode must include all 3 excluded files and exit with status 3.
	stdout, stderr, code = runGosreeInDir(t, modDir, "-json", "./...")
	if code != 3 {
		t.Fatalf("json mode: expected exit code 3, got %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	var tree map[string]map[string]any
	if err := json.Unmarshal([]byte(stdout), &tree); err != nil {
		t.Fatalf("json mode: invalid json: %v\nstdout:\n%s", err, stdout)
	}
	for _, want := range []string{"hidden_ignore.go", "hidden_windows.go", "hidden_tag.go", "SAFE001"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("json mode: expected %q in stdout, got:\n%s", want, stdout)
		}
	}

	// 3. With -tags=gosree_off, hidden_tag.go is compiled and still caught alongside the other excluded files.
	stdout, stderr, code = runGosreeInDir(t, modDir, "-tags=gosree_off", "./...")
	if code != 3 {
		t.Fatalf("-tags=gosree_off: expected exit code 3, got %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	for _, want := range []string{"hidden_ignore.go", "hidden_windows.go", "hidden_tag.go", "SAFE001"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("-tags=gosree_off: expected %q in stderr, got:\n%s", want, stderr)
		}
	}
}

func TestExcludedBuildTagMutedClean(t *testing.T) {
	modDir := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.com/buildtagclean\n\ngo 1.24\n",
		"visible.go": `package buildtagclean

func Clean(x int) int { return x + 1 }
`,
		"hidden_windows.go": `package buildtagclean

import "unsafe"

//gosree:unsafe(SAFE001) reviewed windows interop
func punWindows(p *int) *float64 { return (*float64)(unsafe.Pointer(p)) }
`,
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(modDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Both text and -json modes must exit 0 when excluded files are properly annotated with //gosree:unsafe.
	stdout, stderr, code := runGosreeInDir(t, modDir, "./...")
	if code != 0 {
		t.Fatalf("text mode: expected exit code 0, got %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	stdout, stderr, code = runGosreeInDir(t, modDir, "-json", "./...")
	if code != 0 {
		t.Fatalf("json mode: expected exit code 0, got %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
}

// TestExcludedBuildTagFailsClosed: an excluded file that does not parse is a finding in every driver,
// and one in a dependency is not the caller's.
func TestExcludedBuildTagFailsClosed(t *testing.T) {
	modDir := t.TempDir()
	for name, content := range map[string]string{
		"go.mod":            "module example.com/broken\n\ngo 1.24\n",
		"visible.go":        "package broken\n",
		"hidden_windows.go": "package broken\n\nfunc broken( {\n",
		"user/user.go":      "package user\n\nimport _ \"example.com/broken\"\n",
	} {
		path := filepath.Join(modDir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"."}, {"-json", "."}} {
		stdout, stderr, code := runGosreeInDir(t, modDir, args...)
		if code != 3 || !strings.Contains(stdout+stderr, "was not checked") {
			t.Errorf("gosree %v: exit %d, want 3 and a report that the file was not checked\nstdout: %s\nstderr: %s", args, code, stdout, stderr)
		}
	}
	vet := exec.Command("go", "vet", "-vettool="+getExitGosreeBin(t), ".")
	vet.Dir = modDir
	if out, err := vet.CombinedOutput(); err == nil || !strings.Contains(string(out), "was not checked") {
		t.Errorf("go vet: %v, want a report that the file was not checked\n%s", err, out)
	}
	if stdout, stderr, code := runGosreeInDir(t, modDir, "./user"); code != 0 {
		t.Errorf("gosree ./user: exit %d, want 0\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
}

// TestExcludedBuildTagScope: naming a file checks that file alone, and -test=false leaves excluded
// test files out.
func TestExcludedBuildTagScope(t *testing.T) {
	modDir := t.TempDir()
	pun := "package scope\n\nimport \"unsafe\"\n\nfunc pun(p *int) *float64 { return (*float64)(unsafe.Pointer(p)) }\n"
	for name, content := range map[string]string{
		"go.mod":            "module example.com/scope\n\ngo 1.24\n",
		"visible.go":        "package scope\n",
		"x_windows_test.go": pun,
	} {
		if err := os.WriteFile(filepath.Join(modDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		args []string
		code int
	}{
		{[]string{"."}, 3},
		{[]string{"-test=false", "."}, 0},
		{[]string{"visible.go"}, 0},
	} {
		if stdout, stderr, code := runGosreeInDir(t, modDir, tc.args...); code != tc.code {
			t.Errorf("gosree %v: exit %d, want %d\nstdout: %s\nstderr: %s", tc.args, code, tc.code, stdout, stderr)
		}
	}
}
