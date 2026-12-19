package ci_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func initTempRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init", "-q")
	runGit(t, dir, "config", "user.email", "test@example.com")
	runGit(t, dir, "config", "user.name", "Test")
	for rel, content := range files {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit(t, dir, "add", "--", ".")
	return dir
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func shimPath(t *testing.T, scripts map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range scripts {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir + string(os.PathListSeparator) + os.Getenv("PATH")
}

func runLint(t *testing.T, repoDir string, extraEnv []string, steps ...string) (string, error) {
	t.Helper()
	script, err := filepath.Abs("lint.sh")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", append([]string{script}, steps...)...)
	cmd.Dir = repoDir
	env := append(os.Environ(), "LINT_ROOT="+repoDir)
	env = append(env, extraEnv...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestLintFailsClosedOnMissingAndMismatchedTools(t *testing.T) {
	repo := initTempRepo(t, map[string]string{
		"go.mod":  "module example.com/test\n\ngo 1.27\n",
		"main.go": "package main\n\nfunc main() {}\n",
	})

	// Empty PATH (aside from standard POSIX utilities and go) without staticcheck/govulncheck/cargo-deny:
	// Point GOPATH/GOBIN to an empty dir so lint.sh cannot find installed tools there either.
	emptyBin := t.TempDir()
	baseEnv := []string{
		"GOPATH=" + emptyBin,
		"GOBIN=" + emptyBin,
	}

	t.Run("missing_tools_fail_closed", func(t *testing.T) {
		// Provide shims that shadow any pre-installed binaries by using a restricted PATH
		// containing only sh, head, tr, go, etc., without staticcheck/govulncheck/cargo-deny.
		shimDir := t.TempDir()
		for _, bin := range []string{"go", "git", "head", "tr", "printf", "echo", "cat", "rm", "mktemp", "xargs", "grep", "sh", "dirname"} {
			if p, err := exec.LookPath(bin); err == nil {
				_ = os.Symlink(p, filepath.Join(shimDir, bin))
			}
		}
		env := append(baseEnv, "PATH="+shimDir)
		out, err := runLint(t, repo, env, "staticcheck", "govulncheck", "cargo-deny")
		if err == nil {
			t.Fatalf("expected missing tools to fail closed, got exit 0:\n%s", out)
		}
		for _, step := range []string{"staticcheck FAIL", "govulncheck FAIL", "cargo-deny FAIL"} {
			if !strings.Contains(out, step) {
				t.Errorf("expected %q in lint summary, got:\n%s", step, out)
			}
		}
	})

	t.Run("mismatched_tool_versions_fail_closed", func(t *testing.T) {
		p := shimPath(t, map[string]string{
			"staticcheck": `echo "staticcheck 2025.1 (0.6.0)"`,
			"govulncheck": `echo "Go: go1.27.0"; echo "Scanner: govulncheck@v1.0.0"`,
			"cargo-deny":  `echo "cargo-deny 0.14.0"`,
		})
		env := append(baseEnv, "PATH="+p)
		out, err := runLint(t, repo, env, "staticcheck", "govulncheck", "cargo-deny")
		if err == nil {
			t.Fatalf("expected version mismatch to fail closed, got exit 0:\n%s", out)
		}
		for _, step := range []string{"staticcheck FAIL", "govulncheck FAIL", "cargo-deny FAIL"} {
			if !strings.Contains(out, step) {
				t.Errorf("expected %q in lint summary, got:\n%s", step, out)
			}
		}
		if !strings.Contains(out, "is not the pinned") {
			t.Errorf("expected version mismatch message, got:\n%s", out)
		}
	})
}

func TestLintRunsAllStepsAfterFailureAndFailsOnLintSkip(t *testing.T) {
	repo := initTempRepo(t, map[string]string{
		"go.mod":  "module example.com/test\n\ngo 1.27\n",
		"main.go": "package main\nfunc main(){}\n", // unformatted -> gofmt FAIL
	})

	// gofmt fails, but forbidden-patterns must still execute and report PASS.
	out, err := runLint(t, repo, nil, "gofmt", "forbidden-patterns")
	if err == nil {
		t.Fatalf("expected unformatted file to fail lint, got exit 0:\n%s", out)
	}
	if !strings.Contains(out, "gofmt FAIL") || !strings.Contains(out, "forbidden-patterns PASS") {
		t.Errorf("expected gofmt FAIL and forbidden-patterns PASS in summary, got:\n%s", out)
	}

	// LINT_SKIP must report SKIPPED (explicit) and still exit non-zero.
	out, err = runLint(t, repo, []string{"LINT_SKIP=gofmt"}, "gofmt", "forbidden-patterns")
	if err == nil {
		t.Fatalf("expected LINT_SKIP run to exit non-zero, got exit 0:\n%s", out)
	}
	if !strings.Contains(out, "gofmt SKIPPED (explicit)") || !strings.Contains(out, "forbidden-patterns PASS") {
		t.Errorf("expected explicit skip and later step PASS, got:\n%s", out)
	}
}

func TestLintGofmtHandlesDashPrefixedFile(t *testing.T) {
	repo := initTempRepo(t, map[string]string{
		"go.mod":  "module example.com/test\n\ngo 1.27\n",
		"-bad.go": "package main\nfunc main(){}\n",
	})
	out, err := runLint(t, repo, nil, "gofmt")
	if err == nil || !strings.Contains(out, "-bad.go") {
		t.Fatalf("expected gofmt to flag -bad.go safely with --, got err=%v\n%s", err, out)
	}
}

func TestLintForbiddenPatterns(t *testing.T) {
	// Assemble forbidden tokens via concatenation so this test file itself does
	// not trigger the tracked-source forbidden-patterns audit.
	cases := []struct {
		name    string
		file    string
		content string
		wantHit bool
	}{
		{"linkname_directive", "a.go", "package a\n\n//go:" + "linkname foo runtime.foo\nfunc foo()\n", true},
		{"asm_cgocall_code", "a.go", "package a\n\nfunc f() { _ = " + "asm" + "cgocall }\n", true},
		{"asm_cgocall_comment", "a.go", "package a\n\n// " + "asm" + "cgocall is forbidden\nfunc f() {}\n", false},
		{"cgocheck_zero", "a.go", "package a\n\nconst s = \"cgocheck" + "=0\"\n", true},
		{"invalidptr_zero", "a.go", "package a\n\nconst s = \"invalidptr" + "=0\"\n", true},
		{"nolint_comment", "a.go", "package a\n\n//" + "nolint:staticcheck\nfunc f() {}\n", true},
		{"testdata_ignored", "pkg/testdata/a.go", "package a\n\n//go:" + "linkname foo runtime.foo\nfunc foo()\n", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := initTempRepo(t, map[string]string{tc.file: tc.content})
			out, err := runLint(t, repo, nil, "forbidden-patterns")
			if tc.wantHit && (err == nil || !strings.Contains(out, "forbidden-patterns FAIL")) {
				t.Fatalf("expected forbidden-patterns FAIL for %s, got err=%v\n%s", tc.name, err, out)
			}
			if !tc.wantHit && (err != nil || !strings.Contains(out, "forbidden-patterns PASS")) {
				t.Fatalf("expected forbidden-patterns PASS for %s, got err=%v\n%s", tc.name, err, out)
			}
		})
	}
}
