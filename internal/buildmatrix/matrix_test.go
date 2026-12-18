package buildmatrix_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/internal/annot/stale"
	"github.com/bharathvbcr/gosree/internal/buildmatrix"
	"github.com/bharathvbcr/gosree/passes/unsafeban"
)

func TestDiscoverDXBuildTag(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	plan, err := buildmatrix.Discover([]string{"./tests/stress/testdata/src/dx_buildtag"}, buildmatrix.DiscoverOptions{
		Dir:          repoRoot,
		HostGOOS:     "linux",
		HostGOARCH:   "amd64",
		IncludeTests: true,
	})
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}
	if !plan.NeedsMatrix() {
		t.Fatalf("expected NeedsMatrix=true")
	}

	var hasWin, hasTag bool
	for _, tgt := range plan.Targets {
		if tgt.GOOS == "windows" {
			hasWin = true
		}
		for _, tag := range tgt.Tags {
			if tag == "gosree_off" {
				hasTag = true
			}
		}
	}
	if !hasWin {
		t.Errorf("expected GOOS=windows target, got %v", plan.Targets)
	}
	if !hasTag {
		t.Errorf("expected -tags=gosree_off target, got %v", plan.Targets)
	}
	if len(plan.IgnoreFiles) != 1 || !strings.HasSuffix(plan.IgnoreFiles[0], "hidden_ignore.go") {
		t.Errorf("expected hidden_ignore.go in IgnoreFiles, got %v", plan.IgnoreFiles)
	}
}

func TestCombinatorialCap(t *testing.T) {
	tmpDir := t.TempDir()
	writeFile(t, filepath.Join(tmpDir, "go.mod"), "module example.com/captest\n\ngo 1.24\n")
	writeFile(t, filepath.Join(tmpDir, "base.go"), "package captest\nfunc Base() {}\n")
	for _, tag := range []string{"t1", "t2", "t3", "t4", "t5"} {
		writeFile(t, filepath.Join(tmpDir, tag+".go"), "//go:build "+tag+"\n\npackage captest\nfunc F_"+tag+"() {}\n")
	}

	plan, err := buildmatrix.Discover([]string{"."}, buildmatrix.DiscoverOptions{
		Dir:        tmpDir,
		HostGOOS:   "linux",
		HostGOARCH: "amd64",
		MaxConfigs: 3,
	})
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}
	if !plan.Capped {
		t.Fatalf("expected Capped=true when exceeding MaxConfigs=3")
	}
	if len(plan.Targets) != 3 {
		t.Errorf("len(Targets) = %d, want 3", len(plan.Targets))
	}
	if len(plan.CapWarnings) == 0 {
		t.Errorf("expected clear CapWarnings diagnostic when capped")
	}
}

func TestTargetLoadErrorAndExclusion(t *testing.T) {
	tmpDir := t.TempDir()
	writeFile(t, filepath.Join(tmpDir, "go.mod"), "module example.com/errtest\n\ngo 1.24\n")
	writeFile(t, filepath.Join(tmpDir, "base.go"), "package errtest\nfunc Base() int { return 1 }\n")
	writeFile(t, filepath.Join(tmpDir, "broken_windows.go"), "package errtest\nfunc Broken() int { return undefinedSymbol }\n")

	analyzers := []*analysis.Analyzer{annot.Analyzer, unsafeban.Analyzer, stale.Analyzer}

	// Without exclusion: must report error and exit 1 (do not silently skip).
	plan, err := buildmatrix.Discover([]string{"."}, buildmatrix.DiscoverOptions{
		Dir:        tmpDir,
		HostGOOS:   "linux",
		HostGOARCH: "amd64",
	})
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}
	var out, errBuf bytes.Buffer
	res := buildmatrix.Run([]string{"."}, analyzers, plan, buildmatrix.RunOptions{
		Dir:    tmpDir,
		Stdout: &out,
		Stderr: &errBuf,
	})
	if res.ExitCode != buildmatrix.ExitFailed {
		t.Errorf("expected ExitFailed (1) for broken windows target, got %d\nstderr: %s", res.ExitCode, errBuf.String())
	}

	// With explicit exclusion: windows target is skipped and linux target passes cleanly.
	planEx, err := buildmatrix.Discover([]string{"."}, buildmatrix.DiscoverOptions{
		Dir:            tmpDir,
		HostGOOS:       "linux",
		HostGOARCH:     "amd64",
		ExcludeTargets: []string{"windows"},
	})
	if err != nil {
		t.Fatalf("Discover with exclude failed: %v", err)
	}
	out.Reset()
	errBuf.Reset()
	resEx := buildmatrix.Run([]string{"."}, analyzers, planEx, buildmatrix.RunOptions{
		Dir:    tmpDir,
		Stdout: &out,
		Stderr: &errBuf,
	})
	if resEx.ExitCode != buildmatrix.ExitClean {
		t.Errorf("expected ExitClean (0) when broken windows target is excluded, got %d\nstderr: %s", resEx.ExitCode, errBuf.String())
	}
}

func TestUnbuildableIgnoreFileUnsafeFlagged(t *testing.T) {
	tmpDir := t.TempDir()
	writeFile(t, filepath.Join(tmpDir, "go.mod"), "module example.com/ign\n\ngo 1.24\n")
	writeFile(t, filepath.Join(tmpDir, "base.go"), "package ign\nfunc Base() int { return 1 }\n")
	// Unbuildable ignore file (references missing symbol AND uses unsafe.Pointer + syscall.Syscall).
	writeFile(t, filepath.Join(tmpDir, "script_ignore.go"), `//go:build ignore

package main

import (
	"syscall"
	"unsafe"
)

func main() {
	_ = missingHelper()
	var x int
	_ = unsafe.Pointer(&x)
	_, _, _ = syscall.Syscall(0, 0, 0, 0)
}
`)

	plan, err := buildmatrix.Discover([]string{"."}, buildmatrix.DiscoverOptions{
		Dir:        tmpDir,
		HostGOOS:   "linux",
		HostGOARCH: "amd64",
	})
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}
	var out, errBuf bytes.Buffer
	res := buildmatrix.Run([]string{"."}, []*analysis.Analyzer{annot.Analyzer, unsafeban.Analyzer}, plan, buildmatrix.RunOptions{
		Dir:    tmpDir,
		Stdout: &out,
		Stderr: &errBuf,
	})
	if res.ExitCode != buildmatrix.ExitFindings {
		t.Fatalf("expected ExitFindings (3), got %d\nstderr: %s", res.ExitCode, errBuf.String())
	}
	stderr := errBuf.String()
	if !strings.Contains(stderr, "unsafe.Pointer") || !strings.Contains(stderr, "syscall.Syscall") {
		t.Errorf("expected both unsafe.Pointer and syscall.Syscall SAFE001 findings in ignore file, got:\n%s", stderr)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
