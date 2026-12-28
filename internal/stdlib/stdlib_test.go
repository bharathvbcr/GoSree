package stdlib

import (
	"os"
	"path/filepath"
	"testing"
)

func TestGOROOTFromToolPath(t *testing.T) {
	validRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(validRoot, "src"), 0o755); err != nil {
		t.Fatalf("mkdir src: %v", err)
	}
	validTool := filepath.Join(validRoot, "pkg", "tool", "linux_amd64", "compile")
	if err := os.MkdirAll(filepath.Dir(validTool), 0o755); err != nil {
		t.Fatalf("mkdir tool dir: %v", err)
	}

	noSrcRoot := t.TempDir()
	noSrcTool := filepath.Join(noSrcRoot, "pkg", "tool", "linux_amd64", "compile")
	if err := os.MkdirAll(filepath.Dir(noSrcTool), 0o755); err != nil {
		t.Fatalf("mkdir noSrc tool dir: %v", err)
	}

	srcIsFileRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcIsFileRoot, "src"), []byte("not a dir"), 0o600); err != nil {
		t.Fatalf("write src file: %v", err)
	}
	srcIsFileTool := filepath.Join(srcIsFileRoot, "pkg", "tool", "darwin_arm64", "compile")

	cases := []struct {
		name     string
		toolPath string
		want     string
	}{
		{"valid_compile", validTool, filepath.Clean(validRoot)},
		{"valid_cgo_exe", filepath.Join(validRoot, "pkg", "tool", "windows_amd64", "cgo.exe"), filepath.Clean(validRoot)},
		{"missing_src_dir", noSrcTool, ""},
		{"src_is_file", srcIsFileTool, ""},
		{"wrong_layout", filepath.Join(validRoot, "bin", "compile"), ""},
		{"missing_underscore_arch", filepath.Join(validRoot, "pkg", "tool", "linux", "compile"), ""},
		{"empty", "", ""},
		{"whitespace", "   ", ""},
		{"plain_command", "echo", ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := GOROOTFromToolPath(tc.toolPath); got != tc.want {
				t.Errorf("GOROOTFromToolPath(%q) = %q, want %q", tc.toolPath, got, tc.want)
			}
		})
	}
}

func TestResolveGOROOTPrecedence(t *testing.T) {
	envRoot := t.TempDir()
	toolRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(toolRoot, "src"), 0o755); err != nil {
		t.Fatalf("mkdir toolRoot/src: %v", err)
	}
	toolPath := filepath.Join(toolRoot, "pkg", "tool", "linux_amd64", "compile")

	t.Run("env_wins_over_tool_path", func(t *testing.T) {
		t.Setenv("GOROOT", envRoot)
		if got := ResolveGOROOT(toolPath); got != filepath.Clean(envRoot) {
			t.Errorf("ResolveGOROOT = %q, want %q", got, filepath.Clean(envRoot))
		}
	})

	t.Run("tool_path_wins_without_spawning_go", func(t *testing.T) {
		t.Setenv("GOROOT", "")
		// Clear PATH to prove ResolveGOROOT does not spawn `go env GOROOT` when toolPath is valid.
		t.Setenv("PATH", "")
		if got := ResolveGOROOT(toolPath); got != filepath.Clean(toolRoot) {
			t.Errorf("ResolveGOROOT = %q, want %q", got, filepath.Clean(toolRoot))
		}
	})

	t.Run("fallback_to_go_env_when_unset", func(t *testing.T) {
		t.Setenv("GOROOT", "")
		got := ResolveGOROOT("")
		if got == "" || got == "." {
			t.Fatalf("ResolveGOROOT(\"\") = %q, want valid non-empty GOROOT", got)
		}
		if !IsPackage("fmt", got) {
			t.Errorf("IsPackage(\"fmt\", %q) = false, want true", got)
		}
	})
}

func TestIsPackage(t *testing.T) {
	fakeRoot := t.TempDir()
	// Create a valid package with a non-test .go file.
	if err := os.MkdirAll(filepath.Join(fakeRoot, "src", "fmt"), 0o755); err != nil {
		t.Fatalf("mkdir fmt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(fakeRoot, "src", "fmt", "print.go"), []byte("package fmt\n"), 0o600); err != nil {
		t.Fatalf("write print.go: %v", err)
	}
	// Create a directory with only a _test.go file (must be rejected).
	if err := os.MkdirAll(filepath.Join(fakeRoot, "src", "onlytest"), 0o755); err != nil {
		t.Fatalf("mkdir onlytest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(fakeRoot, "src", "onlytest", "x_test.go"), []byte("package onlytest\n"), 0o600); err != nil {
		t.Fatalf("write x_test.go: %v", err)
	}
	// Create a parent directory with no .go files.
	if err := os.MkdirAll(filepath.Join(fakeRoot, "src", "archive", "tar"), 0o755); err != nil {
		t.Fatalf("mkdir archive/tar: %v", err)
	}
	if err := os.WriteFile(filepath.Join(fakeRoot, "src", "archive", "tar", "tar.go"), []byte("package tar\n"), 0o600); err != nil {
		t.Fatalf("write tar.go: %v", err)
	}

	cases := []struct {
		pkg    string
		goroot string
		want   bool
	}{
		{"fmt", fakeRoot, true},
		{"archive/tar", fakeRoot, true},
		{"archive", fakeRoot, false},
		{"onlytest", fakeRoot, false},
		{"fmt", "", false},
		{"fmt", "   ", false},
		{"", fakeRoot, false},
		{"example.com/fmt", fakeRoot, false},
		{"fmt/../archive/tar", fakeRoot, false},
		{"./fmt", fakeRoot, false},
		{"../src/fmt", fakeRoot, false},
		{"/fmt", fakeRoot, false},
		{"fmt/", fakeRoot, false},
		{"archive//tar", fakeRoot, false},
	}

	for _, tc := range cases {
		if got := IsPackage(tc.pkg, tc.goroot); got != tc.want {
			t.Errorf("IsPackage(%q, %q) = %v, want %v", tc.pkg, tc.goroot, got, tc.want)
		}
	}
}
