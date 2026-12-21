package gusseterr_test

import (
	"bytes"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func goListFiles(t *testing.T, goos, goarch, cgoEnabled string) (goFiles, cgoFiles []string) {
	t.Helper()
	cmd := exec.Command("go", "list", "-f", "{{.GoFiles}}\n{{.CgoFiles}}", ".")
	env := make([]string, 0, len(os.Environ())+3)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GOOS=") || strings.HasPrefix(kv, "GOARCH=") || strings.HasPrefix(kv, "CGO_ENABLED=") {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(env,
		"GOOS="+goos,
		"GOARCH="+goarch,
		"CGO_ENABLED="+cgoEnabled,
	)
	// Parse stdout only. go writes progress such as "go: downloading <module>" to stderr
	// whenever the module cache is cold, which is the normal state of a fresh runner.
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list (GOOS=%s GOARCH=%s CGO_ENABLED=%s) failed: %v\nstdout:\n%s\nstderr:\n%s", goos, goarch, cgoEnabled, err, out, stderr.Bytes())
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 2 {
		t.Fatalf("unexpected go list output for %s/%s: stdout %q, stderr %q", goos, goarch, string(out), stderr.String())
	}
	parseList := func(s string) []string {
		s = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(s), "["), "]"))
		if s == "" {
			return nil
		}
		return strings.Fields(s)
	}
	return parseList(lines[0]), parseList(lines[1])
}

func TestBuildTagsSelectPureGoOracleOnNonLinuxDarwinTargets(t *testing.T) {
	unsupported := []struct {
		goos   string
		goarch string
	}{
		{"freebsd", "amd64"},
		{"openbsd", "amd64"},
		{"netbsd", "amd64"},
		{"illumos", "amd64"},
		{"solaris", "amd64"},
		{"aix", "ppc64"},
		{"windows", "amd64"},
	}

	for _, tc := range unsupported {
		t.Run(tc.goos+"/"+tc.goarch+"/cgo=1", func(t *testing.T) {
			goFiles, cgoFiles := goListFiles(t, tc.goos, tc.goarch, "1")
			if !slices.Contains(goFiles, "engine_other.go") {
				t.Errorf("expected engine_other.go in GoFiles, got %v", goFiles)
			}
			if slices.Contains(goFiles, "engine_unix.go") || slices.Contains(cgoFiles, "engine_cgo.go") || len(cgoFiles) != 0 {
				t.Errorf("expected no native engine files on %s, got GoFiles=%v CgoFiles=%v", tc.goos, goFiles, cgoFiles)
			}
		})
	}

	for _, goos := range []string{"linux", "darwin"} {
		t.Run(goos+"/amd64/cgo=1", func(t *testing.T) {
			goFiles, cgoFiles := goListFiles(t, goos, "amd64", "1")
			if slices.Contains(goFiles, "engine_other.go") {
				t.Errorf("unexpected engine_other.go in GoFiles on %s with CGO_ENABLED=1: %v", goos, goFiles)
			}
			if !slices.Contains(goFiles, "engine_unix.go") {
				t.Errorf("expected engine_unix.go in GoFiles on %s with CGO_ENABLED=1, got %v", goos, goFiles)
			}
			if !slices.Contains(cgoFiles, "engine_cgo.go") {
				t.Errorf("expected engine_cgo.go in CgoFiles on %s with CGO_ENABLED=1, got %v", goos, cgoFiles)
			}
		})

		t.Run(goos+"/amd64/cgo=0", func(t *testing.T) {
			goFiles, cgoFiles := goListFiles(t, goos, "amd64", "0")
			if !slices.Contains(goFiles, "engine_other.go") {
				t.Errorf("expected engine_other.go in GoFiles on %s with CGO_ENABLED=0, got %v", goos, goFiles)
			}
			if len(cgoFiles) != 0 {
				t.Errorf("expected no CgoFiles on %s with CGO_ENABLED=0, got %v", goos, cgoFiles)
			}
		})
	}
}
