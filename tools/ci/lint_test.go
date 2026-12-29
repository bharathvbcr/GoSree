// Package ci_test checks the lint pipeline script itself.
package ci_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// pinSites are the files lint.sh pin-parity reads, relative to the repository root.
var pinSites = []string{
	"go.mod",
	".github/workflows/ci.yml",
	".github/workflows/leading-edge.yml",
	".github/workflows/nightly-fuzz.yml",
	"README.md",
	"docs/ERROR_DISCIPLINE.md",
	"docs/TOOLING_AND_ERASURE.md",
}

// runLint runs lint.sh over root with extra environment entries.
func runLint(t *testing.T, root string, env []string, args ...string) (string, error) {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	cmd := exec.Command(sh, append([]string{"lint.sh"}, args...)...)
	cmd.Env = append(append(os.Environ(), "LINT_ROOT="+root, "LINT_SKIP="), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func gussetPin(t *testing.T) string {
	t.Helper()
	for line := range strings.Lines(readFile(t, "versions.env")) {
		if pin, ok := strings.CutPrefix(strings.TrimSpace(line), "GUSSET_PIN="); ok {
			return pin
		}
	}
	t.Fatal("versions.env has no GUSSET_PIN")
	return ""
}

// TestPinParity checks that every place naming the gusset commit agrees with versions.env, and that
// the step fails when any single one of them drifts.
func TestPinParity(t *testing.T) {
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	if out, err := runLint(t, repo, nil, "pin-parity"); err != nil {
		t.Fatalf("the repository's own pins disagree: %v\n%s", err, out)
	}
	pin := gussetPin(t)
	for _, drift := range pinSites {
		t.Run(drift, func(t *testing.T) {
			root := t.TempDir()
			for _, name := range pinSites {
				text := readFile(t, filepath.Join(repo, name))
				if name == drift {
					stale := strings.ReplaceAll(text, pin[:7], "0ab48ca")
					if stale == text {
						t.Fatalf("%s does not name %s", name, pin[:7])
					}
					text = stale
				}
				dst := filepath.Join(root, name)
				if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(dst, []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			out, err := runLint(t, root, nil, "pin-parity")
			if err == nil || !strings.Contains(out, "::error::pin-parity: "+drift) {
				t.Errorf("a stale pin in %s was not reported (err = %v):\n%s", drift, err, out)
			}
		})
	}
}

// TestInstallRefusesWrongChecksum gives the installer fake downloads whose contents do not match
// versions.env: nothing may be installed and the exit status must say so.
func TestInstallRefusesWrongChecksum(t *testing.T) {
	bin, root := t.TempDir(), t.TempDir()
	log := filepath.Join(root, "installed")
	for name, script := range map[string]string{
		"go": `#!/bin/sh
case "$1" in
mod) printf '{\n\t"Sum": "h1:bogus="\n}\n' ;;
install) echo "go $*" >>"$FAKE_LOG" ;;
esac
`,
		"cargo": "#!/bin/sh\necho \"cargo $*\" >>\"$FAKE_LOG\"\n",
		"curl": `#!/bin/sh
while [ $# -gt 0 ]; do
	[ "$1" = -o ] && echo bogus >"$2"
	shift
done
`,
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	out, err := runLint(t, root, []string{
		"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"FAKE_LOG=" + log,
		"LINT_INSTALL_DIR=" + filepath.Join(root, "tools"),
	}, "install")
	if err == nil {
		t.Errorf("install succeeded on mismatching checksums:\n%s", out)
	}
	if n := strings.Count(out, "not installed"); n != 3 {
		t.Errorf("got %d refusals, want 3:\n%s", n, out)
	}
	if b, err := os.ReadFile(log); err == nil {
		t.Errorf("an unverified tool was installed: %s", b)
	}
}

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
		if n := strings.Count(out, "is not installed"); n != 3 {
			t.Errorf("got %d missing-tool messages, want 3:\n%s", n, out)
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

func runInstallTool(t *testing.T, env []string, args ...string) (string, error) {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	cmd := exec.Command(sh, append([]string{"install-tool.sh"}, args...)...)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func versionsEnvMap(t *testing.T) map[string]string {
	t.Helper()
	m := make(map[string]string)
	for line := range strings.Lines(readFile(t, "versions.env")) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			m[k] = v
		}
	}
	return m
}

// TestInstallToolRefusesWrongChecksum verifies that install-tool.sh refuses
// benchstat, cargo-fuzz, and kani-verifier when downloaded checksums do not
// match tools/ci/versions.env, leaving nothing installed.
func TestInstallToolRefusesWrongChecksum(t *testing.T) {
	bin, root := t.TempDir(), t.TempDir()
	log := filepath.Join(root, "installed")
	for name, script := range map[string]string{
		"go": `#!/bin/sh
case "$1" in
mod) printf '{\n\t"Sum": "h1:bogus="\n}\n' ;;
install) echo "go $*" >>"$FAKE_LOG" ;;
esac
`,
		"cargo": "#!/bin/sh\necho \"cargo $*\" >>\"$FAKE_LOG\"\n",
		"curl": `#!/bin/sh
while [ $# -gt 0 ]; do
	[ "$1" = -o ] && echo bogus >"$2"
	shift
done
`,
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	out, err := runInstallTool(t, []string{
		"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"FAKE_LOG=" + log,
		"TOOL_INSTALL_DIR=" + filepath.Join(root, "tools"),
	}, "benchstat", "cargo-fuzz", "kani-verifier")
	if err == nil {
		t.Fatalf("install-tool.sh succeeded on mismatching checksums:\n%s", out)
	}
	if n := strings.Count(out, "not installed"); n != 3 {
		t.Errorf("got %d refusals, want 3:\n%s", n, out)
	}
	if b, err := os.ReadFile(log); err == nil {
		t.Errorf("an unverified tool was installed: %s", b)
	}
}

// TestInstallToolIsolatesIntoToolInstallDir verifies that install-tool.sh
// installs verified Go and Cargo tools into TOOL_INSTALL_DIR (via GOBIN and
// cargo --root) rather than persistent GOPATH/bin or ~/.cargo/bin, and rejects
// unknown tool names.
func TestInstallToolIsolatesIntoToolInstallDir(t *testing.T) {
	vers := versionsEnvMap(t)
	for _, key := range []string{
		"BENCHSTAT_VERSION", "BENCHSTAT_SUM",
		"CARGO_FUZZ_VERSION", "CARGO_FUZZ_SHA256",
		"KANI_VERSION", "KANI_SHA256",
	} {
		if vers[key] == "" {
			t.Fatalf("versions.env missing required key %s", key)
		}
	}

	bin, root := t.TempDir(), t.TempDir()
	installDir := filepath.Join(root, "runner-temp-tools")
	log := filepath.Join(root, "installed")
	for name, script := range map[string]string{
		"go": `#!/bin/sh
case "$1" in
mod) printf '{\n\t"Sum": "%s"\n}\n' "$WANT_BENCHSTAT_SUM" ;;
install) echo "GOBIN=$GOBIN go $*" >>"$FAKE_LOG" ;;
esac
`,
		"cargo": "#!/bin/sh\necho \"cargo $*\" >>\"$FAKE_LOG\"\n",
		"curl": `#!/bin/sh
out=""
url=""
while [ $# -gt 0 ]; do
	if [ "$1" = -o ]; then
		out="$2"
		shift 2
		continue
	fi
	url="$1"
	shift
done
printf '%s\n' "$url" >"$out"
`,
		"sha256sum": `#!/bin/sh
IFS= read -r url
case "$url" in
*cargo-fuzz*) printf '%s  -\n' "$WANT_CARGO_FUZZ_SHA256" ;;
*kani-verifier*) printf '%s  -\n' "$WANT_KANI_SHA256" ;;
*) printf '0000000000000000000000000000000000000000000000000000000000000000  -\n' ;;
esac
`,
		"tar": "#!/bin/sh\nexit 0\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	env := []string{
		"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"FAKE_LOG=" + log,
		"TOOL_INSTALL_DIR=" + installDir,
		"GOPATH=" + filepath.Join(root, "persistent-gopath"),
		"WANT_BENCHSTAT_SUM=" + vers["BENCHSTAT_SUM"],
		"WANT_CARGO_FUZZ_SHA256=" + vers["CARGO_FUZZ_SHA256"],
		"WANT_KANI_SHA256=" + vers["KANI_SHA256"],
	}
	out, err := runInstallTool(t, env, "benchstat", "cargo-fuzz", "kani-verifier")
	if err != nil {
		t.Fatalf("install-tool.sh failed on matching checksums: %v\n%s", err, out)
	}
	gotLog := readFile(t, log)
	wantBench := "GOBIN=" + filepath.Join(installDir, "bin") + " go install golang.org/x/perf/cmd/benchstat@" + vers["BENCHSTAT_VERSION"]
	if !strings.Contains(gotLog, wantBench) {
		t.Errorf("expected isolated benchstat install %q, got:\n%s", wantBench, gotLog)
	}
	wantRoot := "--locked --force --root " + installDir
	if n := strings.Count(gotLog, wantRoot); n != 2 {
		t.Errorf("expected 2 isolated cargo installs with %q, got %d:\n%s", wantRoot, n, gotLog)
	}

	if out, err := runInstallTool(t, env, "no-such-tool"); err == nil {
		t.Errorf("expected unknown tool to fail, got exit 0:\n%s", out)
	}
}

// TestWorkflowToolInstallDrift ensures CI workflows install benchstat,
// cargo-fuzz, and kani-verifier exclusively through tools/ci/install-tool.sh
// into RUNNER_TEMP with no unverified go install or cargo install calls.
func TestWorkflowToolInstallDrift(t *testing.T) {
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	workflows, err := filepath.Glob(filepath.Join(repo, ".github", "workflows", "*.yml"))
	if err != nil || len(workflows) == 0 {
		t.Fatalf("finding workflows: %v (found %d)", err, len(workflows))
	}
	for _, wfPath := range workflows {
		content := readFile(t, wfPath)
		rel, _ := filepath.Rel(repo, wfPath)
		for line := range strings.Lines(content) {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "#") {
				continue
			}
			for _, forbidden := range []string{
				"go install golang.org/x/perf/cmd/benchstat",
				"cargo install --locked --root \"$kani_root\" kani-verifier",
				"cargo install kani-verifier",
				"cargo install cargo-fuzz",
			} {
				if strings.Contains(trimmed, forbidden) {
					t.Errorf("%s contains unverified tool install %q: %s", rel, forbidden, trimmed)
				}
			}
		}
	}

	ciYML := readFile(t, filepath.Join(repo, ".github", "workflows", "ci.yml"))
	nightlyYML := readFile(t, filepath.Join(repo, ".github", "workflows", "nightly-fuzz.yml"))

	benchJob := extractJobBlock(t, ciYML, "bench")
	for _, want := range []string{
		"$RUNNER_TEMP/bench-tools",
		"TOOL_INSTALL_DIR=",
		"tools/ci/install-tool.sh benchstat",
		"GITHUB_PATH",
	} {
		if !strings.Contains(benchJob, want) {
			t.Errorf("ci.yml bench job missing %q:\n%s", want, benchJob)
		}
	}

	kaniJob := extractJobBlock(t, ciYML, "kani")
	for _, want := range []string{
		"$RUNNER_TEMP/kani",
		"TOOL_INSTALL_DIR=",
		"tools/ci/install-tool.sh kani-verifier kani-bundle",
		"cargo kani setup --use-local-bundle",
	} {
		if !strings.Contains(kaniJob, want) {
			t.Errorf("ci.yml kani job missing %q:\n%s", want, kaniJob)
		}
	}
	for line := range strings.Lines(kaniJob) {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.Contains(trimmed, "cargo kani setup") && !strings.Contains(trimmed, "--use-local-bundle") {
			t.Errorf("ci.yml kani job runs unverified cargo kani setup without --use-local-bundle: %s", trimmed)
		}
	}
	if strings.Contains(kaniJob, "KANI_VERSION:") {
		t.Errorf("ci.yml kani job duplicates KANI_VERSION instead of using tools/ci/versions.env")
	}

	lintJob := extractJobBlock(t, ciYML, "supply-chain-lint")
	if !strings.Contains(lintJob, "LINT_INSTALL_DIR=\"$lint_root\" sh tools/ci/lint.sh install") {
		t.Errorf("ci.yml supply-chain-lint job must keep LINT_INSTALL_DIR lint.sh install compatibility")
	}

	fuzzJob := extractJobBlock(t, nightlyYML, "cargo-fuzz")
	for _, want := range []string{
		"$RUNNER_TEMP/cargo-fuzz",
		"TOOL_INSTALL_DIR=",
		"tools/ci/install-tool.sh cargo-fuzz",
		"GITHUB_PATH",
	} {
		if !strings.Contains(fuzzJob, want) {
			t.Errorf("nightly-fuzz.yml cargo-fuzz job missing %q:\n%s", want, fuzzJob)
		}
	}
	if strings.Contains(nightlyYML, "CARGO_FUZZ_VERSION:") {
		t.Errorf("nightly-fuzz.yml duplicates CARGO_FUZZ_VERSION instead of using tools/ci/versions.env")
	}
}

// TestInstallToolKaniBundleChecksum verifies that install-tool.sh kani-bundle
// refuses a release tarball with a mismatching SHA-256, accepts a matching
// tarball into KANI_BUNDLE_OUT, and fails closed on non-Linux/x86_64 hosts.
func TestInstallToolKaniBundleChecksum(t *testing.T) {
	vers := versionsEnvMap(t)
	bundleURL := vers["KANI_BUNDLE_URL_LINUX_X86_64"]
	bundleSHA := vers["KANI_BUNDLE_SHA256_LINUX_X86_64"]
	if bundleURL == "" || bundleSHA == "" {
		t.Fatalf("versions.env missing KANI_BUNDLE_URL_LINUX_X86_64 (%q) or KANI_BUNDLE_SHA256_LINUX_X86_64 (%q)", bundleURL, bundleSHA)
	}

	t.Run("refuses_wrong_checksum", func(t *testing.T) {
		bin, root := t.TempDir(), t.TempDir()
		bundleOut := filepath.Join(root, "kani", "kani-bundle.tar.gz")
		for name, script := range map[string]string{
			"uname": "#!/bin/sh\ncase \"$1\" in -s) echo Linux ;; -m) echo x86_64 ;; esac\n",
			"curl": `#!/bin/sh
while [ $# -gt 0 ]; do
	[ "$1" = -o ] && echo bogus-bundle >"$2"
	shift
done
`,
		} {
			if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		out, err := runInstallTool(t, []string{
			"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
			"TOOL_INSTALL_DIR=" + filepath.Join(root, "kani"),
			"KANI_BUNDLE_OUT=" + bundleOut,
		}, "kani-bundle")
		if err == nil {
			t.Fatalf("install-tool.sh kani-bundle succeeded on wrong SHA-256:\n%s", out)
		}
		if !strings.Contains(out, "not installed") {
			t.Errorf("expected refusal message containing 'not installed', got:\n%s", out)
		}
		if _, err := os.Stat(bundleOut); err == nil {
			t.Errorf("unverified kani bundle was written to %s", bundleOut)
		}
	})

	t.Run("accepts_matching_checksum", func(t *testing.T) {
		bin, root := t.TempDir(), t.TempDir()
		bundleOut := filepath.Join(root, "kani", "kani-bundle.tar.gz")
		for name, script := range map[string]string{
			"uname": "#!/bin/sh\ncase \"$1\" in -s) echo Linux ;; -m) echo x86_64 ;; esac\n",
			"curl": `#!/bin/sh
out=""
url=""
while [ $# -gt 0 ]; do
	if [ "$1" = -o ]; then
		out="$2"
		shift 2
		continue
	fi
	url="$1"
	shift
done
printf '%s\n' "$url" >"$out"
`,
			"sha256sum": `#!/bin/sh
IFS= read -r url
if [ "$url" = "$WANT_BUNDLE_URL" ]; then
	printf '%s  -\n' "$WANT_BUNDLE_SHA256"
else
	printf '0000000000000000000000000000000000000000000000000000000000000000  -\n'
fi
`,
		} {
			if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		out, err := runInstallTool(t, []string{
			"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
			"TOOL_INSTALL_DIR=" + filepath.Join(root, "kani"),
			"KANI_BUNDLE_OUT=" + bundleOut,
			"WANT_BUNDLE_URL=" + bundleURL,
			"WANT_BUNDLE_SHA256=" + bundleSHA,
		}, "kani-bundle")
		if err != nil {
			t.Fatalf("install-tool.sh kani-bundle failed on matching SHA-256: %v\n%s", err, out)
		}
		got := strings.TrimSpace(readFile(t, bundleOut))
		if got != bundleURL {
			t.Errorf("bundle downloaded from %q, want %q", got, bundleURL)
		}
	})

	t.Run("refuses_unsupported_platform", func(t *testing.T) {
		bin, root := t.TempDir(), t.TempDir()
		bundleOut := filepath.Join(root, "kani", "kani-bundle.tar.gz")
		if err := os.WriteFile(filepath.Join(bin, "uname"), []byte("#!/bin/sh\ncase \"$1\" in -s) echo Darwin ;; -m) echo arm64 ;; esac\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		out, err := runInstallTool(t, []string{
			"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
			"TOOL_INSTALL_DIR=" + filepath.Join(root, "kani"),
			"KANI_BUNDLE_OUT=" + bundleOut,
		}, "kani-bundle")
		if err == nil || !strings.Contains(out, "not installed") {
			t.Fatalf("expected unsupported platform refusal, got err=%v\n%s", err, out)
		}
	})
}
