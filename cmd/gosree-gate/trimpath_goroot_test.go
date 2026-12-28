package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func envWithoutGOROOT(base []string, extra ...string) []string {
	out := make([]string, 0, len(base)+len(extra))
	for _, kv := range base {
		if strings.HasPrefix(kv, "GOROOT=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, extra...)
}

func TestTrimpathUnsetGOROOT(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}

	tmpDir := t.TempDir()
	gateBin := filepath.Join(tmpDir, "gosree-gate")
	gosreeBin := filepath.Join(tmpDir, "gosree")

	// Build both binaries with -trimpath so runtime.GOROOT() returns "".
	for _, target := range []struct {
		out string
		pkg string
	}{
		{gosreeBin, "./cmd/gosree"},
		{gateBin, "./cmd/gosree-gate"},
	} {
		buildCmd := exec.Command("go", "build", "-trimpath", "-o", target.out, target.pkg)
		buildCmd.Dir = repoRoot
		if out, err := buildCmd.CombinedOutput(); err != nil {
			t.Fatalf("go build -trimpath %s failed: %v\n%s", target.pkg, err, string(out))
		}
	}

	compileTool := getGoCompileTool(t)

	// Prepare a clean package importing fmt.
	pkgDir := filepath.Join(tmpDir, "sample")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatalf("mkdir sample: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "go.mod"), []byte("module example.com/trimpathsample\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	srcFile := filepath.Join(pkgDir, "main.go")
	src := `package main

import "fmt"

func main() {
	fmt.Println("ok")
}
`
	if err := os.WriteFile(srcFile, []byte(src), 0o600); err != nil {
		t.Fatalf("write main.go: %v", err)
	}

	// Locate fmt's export archive once for both -I (direct compile) and -importcfg tests.
	listCmd := exec.Command("go", "list", "-export", "-f", "{{.Export}}", "fmt")
	listCmd.Dir = pkgDir
	fmtExportBytes, err := listCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list -export fmt failed: %v\n%s", err, string(fmtExportBytes))
	}
	fmtExport := strings.TrimSpace(string(fmtExportBytes))
	if fmtExport == "" {
		t.Fatalf("go list -export fmt returned empty path")
	}

	cacheDir := filepath.Join(tmpDir, "vetx-cache")

	t.Run("direct_compile_without_importcfg", func(t *testing.T) {
		incDir := filepath.Join(tmpDir, "inc")
		if err := os.MkdirAll(incDir, 0o755); err != nil {
			t.Fatalf("mkdir inc: %v", err)
		}
		fmtBytes, err := os.ReadFile(fmtExport)
		if err != nil {
			t.Fatalf("read fmt export: %v", err)
		}
		if err := os.WriteFile(filepath.Join(incDir, "fmt.a"), fmtBytes, 0o600); err != nil {
			t.Fatalf("write fmt.a: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()

		outObj := filepath.Join(tmpDir, "direct.a")
		cmd := exec.CommandContext(ctx, gateBin, compileTool, "-p", "main", "-I", incDir, "-complete", "-pack", "-o", outObj, srcFile)
		cmd.Dir = pkgDir
		cmd.Env = envWithoutGOROOT(os.Environ(),
			"GOSREE_BIN="+gosreeBin,
			"GOSREE_GATE_CACHE="+cacheDir,
		)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("direct compile under -trimpath with GOROOT unset failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
		}
		if _, err := os.Stat(outObj); err != nil {
			t.Fatalf("expected object file %s to be created: %v", outObj, err)
		}
	})

	t.Run("compile_with_importcfg", func(t *testing.T) {
		importCfgPath := filepath.Join(tmpDir, "importcfg")
		if err := os.WriteFile(importCfgPath, []byte("packagefile fmt="+fmtExport+"\n"), 0o600); err != nil {
			t.Fatalf("write importcfg: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()

		outObj := filepath.Join(tmpDir, "importcfg.a")
		cmd := exec.CommandContext(ctx, gateBin, compileTool, "-p", "main", "-complete", "-pack", "-importcfg", importCfgPath, "-o", outObj, srcFile)
		cmd.Dir = pkgDir
		cmd.Env = envWithoutGOROOT(os.Environ(),
			"GOSREE_BIN="+gosreeBin,
			"GOSREE_GATE_CACHE="+cacheDir,
		)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("-importcfg compile under -trimpath with GOROOT unset failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
		}
		if _, err := os.Stat(outObj); err != nil {
			t.Fatalf("expected object file %s to be created: %v", outObj, err)
		}
	})

	t.Run("go_build_toolexec", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()

		outBin := filepath.Join(tmpDir, "sample-bin")
		cmd := exec.CommandContext(ctx, "go", "build", "-toolexec="+gateBin, "-o", outBin, ".")
		cmd.Dir = pkgDir
		cmd.Env = envWithoutGOROOT(os.Environ(),
			"GOSREE_BIN="+gosreeBin,
			"GOSREE_GATE_CACHE="+cacheDir,
		)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("go build -toolexec under -trimpath with GOROOT unset failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
		}
		if _, err := os.Stat(outBin); err != nil {
			t.Fatalf("expected built binary %s to exist: %v", outBin, err)
		}
	})
}

func TestWithGOROOT(t *testing.T) {
	base := []string{"PATH=/usr/bin", "GOROOT=/old/root", "HOME=/tmp"}
	got := withGOROOT(base, "/new/root")
	var goroots []string
	for _, kv := range got {
		if strings.HasPrefix(kv, "GOROOT=") {
			goroots = append(goroots, kv)
		}
	}
	if len(goroots) != 1 || goroots[0] != "GOROOT=/new/root" {
		t.Fatalf("withGOROOT produced GOROOT entries %v, want [GOROOT=/new/root]", goroots)
	}

	unchanged := withGOROOT([]string{"PATH=/usr/bin"}, "")
	if len(unchanged) != 1 || unchanged[0] != "PATH=/usr/bin" {
		t.Fatalf("withGOROOT with empty goroot modified env: %v", unchanged)
	}
}
