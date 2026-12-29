package ci_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runSetupGusset(t *testing.T, env []string, args ...string) (string, error) {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	cmd := exec.Command(bash, append([]string{"setup-gusset.sh"}, args...)...)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func runGitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestCIWorkflowGussetIsolation verifies that no workflow under
// .github/workflows/*.yml contains legacy [ ! -L "$dest" ] symlink guards,
// Gusset-dependent workflows delegate workspace linking to
// tools/ci/setup-gusset.sh, ci.yml does not bind $RUNNER_TEMP/gusset during
// initial bench setup, and ci.yml prepares an isolated base Gusset checkout
// before building $BASE_SHA.
func TestCIWorkflowGussetIsolation(t *testing.T) {
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	workflows, err := filepath.Glob(filepath.Join(repo, ".github/workflows/*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(workflows) < 3 {
		t.Fatalf("expected at least 3 workflow files under .github/workflows/*.yml, got %d", len(workflows))
	}

	contents := make(map[string]string, len(workflows))
	for _, wfPath := range workflows {
		name := filepath.Base(wfPath)
		content := readFile(t, wfPath)
		contents[name] = content
		if strings.Contains(content, `[ ! -L "$dest" ]`) {
			t.Errorf(".github/workflows/%s still contains legacy [ ! -L \"$dest\" ] symlink guard", name)
		}
	}

	wantMinLinkCalls := map[string]int{
		"ci.yml":           5,
		"leading-edge.yml": 7,
		"nightly-fuzz.yml": 1,
	}
	for name, minCalls := range wantMinLinkCalls {
		content, ok := contents[name]
		if !ok {
			t.Errorf("expected workflow .github/workflows/%s to exist", name)
			continue
		}
		linkCalls := strings.Count(content, "tools/ci/setup-gusset.sh link-workspace")
		if linkCalls < minCalls {
			t.Errorf("expected at least %d calls to tools/ci/setup-gusset.sh link-workspace in %s, got %d", minCalls, name, linkCalls)
		}
	}

	ciYAML := contents["ci.yml"]
	if !strings.Contains(ciYAML, "tools/ci/setup-gusset.sh prepare-base") {
		t.Errorf(".github/workflows/ci.yml does not invoke tools/ci/setup-gusset.sh prepare-base in bench job")
	}

	if strings.Contains(ciYAML, `"$RUNNER_TEMP/gusset"`) {
		t.Errorf(".github/workflows/ci.yml should not directly link \"$RUNNER_TEMP/gusset\" in inline workflow steps")
	}
}

func TestSetupGussetLinkWorkspace(t *testing.T) {
	makeWorkspace := func(t *testing.T) (parentDir, workspace, gussetSrc, dest string) {
		t.Helper()
		parentDir = t.TempDir()
		workspace = filepath.Join(parentDir, "GoSree")
		gussetSrc = filepath.Join(workspace, "third_party", "gusset")
		dest = filepath.Join(parentDir, "gusset")
		writeFile(t, filepath.Join(gussetSrc, "go.mod"), "module github.com/bharathvbcr/gusset\n\ngo 1.27\n")
		writeFile(t, filepath.Join(gussetSrc, "crates", "gusset", "Cargo.toml"), "[package]\nname = \"gusset\"\nversion = \"0.1.0\"\n")
		return parentDir, workspace, gussetSrc, dest
	}

	t.Run("fresh_link", func(t *testing.T) {
		_, workspace, gussetSrc, dest := makeWorkspace(t)
		out, err := runSetupGusset(t, []string{"GITHUB_WORKSPACE=" + workspace}, "link-workspace")
		if err != nil {
			t.Fatalf("link-workspace failed: %v\n%s", err, out)
		}
		target, err := os.Readlink(dest)
		if err != nil {
			t.Fatalf("readlink %s: %v", dest, err)
		}
		if target != gussetSrc {
			t.Errorf("symlink target = %q, want %q", target, gussetSrc)
		}
	})

	t.Run("replaces_broken_symlink", func(t *testing.T) {
		_, workspace, gussetSrc, dest := makeWorkspace(t)
		if err := os.Symlink(filepath.Join(t.TempDir(), "does-not-exist"), dest); err != nil {
			t.Fatal(err)
		}
		out, err := runSetupGusset(t, []string{"GITHUB_WORKSPACE=" + workspace}, "link-workspace")
		if err != nil {
			t.Fatalf("link-workspace failed on broken symlink: %v\n%s", err, out)
		}
		target, err := os.Readlink(dest)
		if err != nil {
			t.Fatalf("readlink %s: %v", dest, err)
		}
		if target != gussetSrc {
			t.Errorf("symlink target = %q, want %q", target, gussetSrc)
		}
	})

	t.Run("replaces_misdirected_symlink", func(t *testing.T) {
		_, workspace, gussetSrc, dest := makeWorkspace(t)
		staleDir := t.TempDir()
		if err := os.Symlink(staleDir, dest); err != nil {
			t.Fatal(err)
		}
		out, err := runSetupGusset(t, []string{"GITHUB_WORKSPACE=" + workspace}, "link-workspace")
		if err != nil {
			t.Fatalf("link-workspace failed on misdirected symlink: %v\n%s", err, out)
		}
		target, err := os.Readlink(dest)
		if err != nil {
			t.Fatalf("readlink %s: %v", dest, err)
		}
		if target != gussetSrc {
			t.Errorf("symlink target = %q, want %q", target, gussetSrc)
		}
		// Ensure no nested symlink was created inside staleDir.
		if _, err := os.Lstat(filepath.Join(staleDir, "gusset")); !os.IsNotExist(err) {
			t.Errorf("unexpected nested symlink inside stale directory: %v", err)
		}
	})

	t.Run("fails_fast_on_real_directory", func(t *testing.T) {
		_, workspace, _, dest := makeWorkspace(t)
		if err := os.MkdirAll(dest, 0o755); err != nil {
			t.Fatal(err)
		}
		out, err := runSetupGusset(t, []string{"GITHUB_WORKSPACE=" + workspace}, "link-workspace")
		if err == nil {
			t.Fatalf("expected link-workspace to fail on existing real directory, got exit 0:\n%s", out)
		}
		if _, statErr := os.Lstat(filepath.Join(dest, "gusset")); !os.IsNotExist(statErr) {
			t.Errorf("unexpected nested symlink created inside real directory: %v", statErr)
		}
	})
}

func TestSetupGussetPrepareBase(t *testing.T) {
	// Build a local temporary Gusset git repository with two distinct commits.
	remoteDir := t.TempDir()
	runGit(t, remoteDir, "init", "-q")
	runGit(t, remoteDir, "config", "user.email", "test@example.com")
	runGit(t, remoteDir, "config", "user.name", "Test")
	runGit(t, remoteDir, "config", "uploadpack.allowAnySHA1InWant", "true")

	writeFile(t, filepath.Join(remoteDir, "go.mod"), "module github.com/bharathvbcr/gusset\n\ngo 1.27\n")
	writeFile(t, filepath.Join(remoteDir, "crates", "gusset", "Cargo.toml"), "[package]\nname = \"gusset\"\nversion = \"0.1.0\"\n")
	writeFile(t, filepath.Join(remoteDir, "MARKER.txt"), "base-commit\n")
	runGit(t, remoteDir, "add", "--", ".")
	runGit(t, remoteDir, "commit", "-q", "-m", "base gusset")
	baseCommit := runGitOut(t, remoteDir, "rev-parse", "HEAD")

	writeFile(t, filepath.Join(remoteDir, "MARKER.txt"), "head-commit\n")
	runGit(t, remoteDir, "add", "--", "MARKER.txt")
	runGit(t, remoteDir, "commit", "-q", "-m", "head gusset")
	headCommit := runGitOut(t, remoteDir, "rev-parse", "HEAD")

	if baseCommit == headCommit {
		t.Fatal("baseCommit and headCommit must differ")
	}

	setupFixture := func(t *testing.T, basePin, baseGoModShort string) (workspace, runnerTemp, baseDir string) {
		t.Helper()
		root := t.TempDir()
		workspace = filepath.Join(root, "work", "GoSree")
		runnerTemp = filepath.Join(root, "runner-temp")
		baseDir = filepath.Join(runnerTemp, "base")

		// Clone headCommit into workspace/third_party/gusset.
		headGusset := filepath.Join(workspace, "third_party", "gusset")
		if err := os.MkdirAll(filepath.Dir(headGusset), 0o755); err != nil {
			t.Fatal(err)
		}
		runGit(t, root, "clone", "-q", remoteDir, headGusset)
		runGit(t, headGusset, "checkout", "-q", "--detach", headCommit)

		// Create rust/gusset-engine directories in both HEAD and BASE so we can
		// verify relative ../../../gusset resolution directly.
		if err := os.MkdirAll(filepath.Join(workspace, "rust", "gusset-engine"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(baseDir, "rust", "gusset-engine"), 0o755); err != nil {
			t.Fatal(err)
		}

		writeFile(t, filepath.Join(workspace, "tools", "ci", "versions.env"), "GUSSET_PIN="+headCommit+"\n")
		writeFile(t, filepath.Join(workspace, "go.mod"),
			"module github.com/bharathvbcr/gosree\n\ngo 1.27\n\nrequire (\n\tgithub.com/bharathvbcr/gusset v0.0.4-0.20261218202433-"+headCommit[:12]+"\n)\n")

		writeFile(t, filepath.Join(baseDir, "tools", "ci", "versions.env"), "GUSSET_PIN="+basePin+"\n")
		writeFile(t, filepath.Join(baseDir, "go.mod"),
			"module github.com/bharathvbcr/gosree\n\ngo 1.27\n\nrequire (\n\tgithub.com/bharathvbcr/gusset v0.0.4-0.20261201000000-"+baseGoModShort+"\n)\n")

		return workspace, runnerTemp, baseDir
	}

	t.Run("different_pin_isolates_base_from_head", func(t *testing.T) {
		workspace, runnerTemp, baseDir := setupFixture(t, baseCommit, baseCommit[:12])
		env := []string{
			"GITHUB_WORKSPACE=" + workspace,
			"RUNNER_TEMP=" + runnerTemp,
			"GUSSET_REPO_URL=file://" + remoteDir,
		}

		if out, err := runSetupGusset(t, env, "link-workspace"); err != nil {
			t.Fatalf("link-workspace failed: %v\n%s", err, out)
		}
		if out, err := runSetupGusset(t, env, "prepare-base", baseDir, runnerTemp); err != nil {
			t.Fatalf("prepare-base failed: %v\n%s", err, out)
		}

		// HEAD's rust/gusset-engine resolves ../../../gusset to headCommit.
		headResolved := filepath.Join(workspace, "rust", "gusset-engine", "..", "..", "..", "gusset")
		if got := runGitOut(t, headResolved, "rev-parse", "HEAD"); got != headCommit {
			t.Errorf("HEAD ../../../gusset resolved to %s, want %s", got, headCommit)
		}
		if got := strings.TrimSpace(readFile(t, filepath.Join(headResolved, "MARKER.txt"))); got != "head-commit" {
			t.Errorf("HEAD MARKER.txt = %q, want %q", got, "head-commit")
		}

		// BASE's rust/gusset-engine resolves ../../../gusset to baseCommit in RUNNER_TEMP/base-gusset.
		baseResolved := filepath.Join(baseDir, "rust", "gusset-engine", "..", "..", "..", "gusset")
		if got := runGitOut(t, baseResolved, "rev-parse", "HEAD"); got != baseCommit {
			t.Errorf("BASE ../../../gusset resolved to %s, want %s", got, baseCommit)
		}
		if got := strings.TrimSpace(readFile(t, filepath.Join(baseResolved, "MARKER.txt"))); got != "base-commit" {
			t.Errorf("BASE MARKER.txt = %q, want %q", got, "base-commit")
		}

		linkTarget, err := os.Readlink(filepath.Join(runnerTemp, "gusset"))
		if err != nil {
			t.Fatalf("readlink runnerTemp/gusset: %v", err)
		}
		wantBaseGusset := filepath.Join(runnerTemp, "base-gusset")
		if linkTarget != wantBaseGusset {
			t.Errorf("RUNNER_TEMP/gusset target = %q, want %q", linkTarget, wantBaseGusset)
		}

		// Ensure no git credentials or extraheaders were persisted in base-gusset.
		gitConfig := readFile(t, filepath.Join(wantBaseGusset, ".git", "config"))
		for _, forbidden := range []string{"extraheader", "AUTHORIZATION", "credential"} {
			if strings.Contains(gitConfig, forbidden) {
				t.Errorf("base-gusset .git/config unexpectedly contains %q:\n%s", forbidden, gitConfig)
			}
		}
	})

	t.Run("same_pin_reuses_head_checkout_without_fetch", func(t *testing.T) {
		workspace, runnerTemp, baseDir := setupFixture(t, headCommit, headCommit[:12])
		// Pre-plant a broken symlink at RUNNER_TEMP/gusset to verify ln -sfn replaces it.
		if err := os.Symlink(filepath.Join(t.TempDir(), "missing"), filepath.Join(runnerTemp, "gusset")); err != nil {
			t.Fatal(err)
		}
		env := []string{
			"GITHUB_WORKSPACE=" + workspace,
			"RUNNER_TEMP=" + runnerTemp,
			// Unreachable URL: proves no network/git fetch is attempted when pins match.
			"GUSSET_REPO_URL=file:///nonexistent-gusset-remote-must-not-be-fetched",
		}

		if out, err := runSetupGusset(t, env, "prepare-base", baseDir, runnerTemp); err != nil {
			t.Fatalf("prepare-base failed on matching pins: %v\n%s", err, out)
		}

		linkTarget, err := os.Readlink(filepath.Join(runnerTemp, "gusset"))
		if err != nil {
			t.Fatalf("readlink runnerTemp/gusset: %v", err)
		}
		wantTarget := filepath.Join(workspace, "third_party", "gusset")
		if linkTarget != wantTarget {
			t.Errorf("RUNNER_TEMP/gusset target = %q, want %q", linkTarget, wantTarget)
		}
		if _, err := os.Lstat(filepath.Join(runnerTemp, "base-gusset")); !os.IsNotExist(err) {
			t.Errorf("expected no base-gusset directory when pins match, got err=%v", err)
		}
	})

	t.Run("rejects_invalid_base_pin", func(t *testing.T) {
		workspace, runnerTemp, baseDir := setupFixture(t, "not-a-40-hex-sha", baseCommit[:12])
		env := []string{
			"GITHUB_WORKSPACE=" + workspace,
			"RUNNER_TEMP=" + runnerTemp,
			"GUSSET_REPO_URL=file://" + remoteDir,
		}
		if out, err := runSetupGusset(t, env, "prepare-base", baseDir, runnerTemp); err == nil {
			t.Fatalf("expected invalid GUSSET_PIN to fail, got exit 0:\n%s", out)
		}
	})

	t.Run("rejects_base_gomod_mismatch", func(t *testing.T) {
		workspace, runnerTemp, baseDir := setupFixture(t, baseCommit, "deadbeef1234")
		env := []string{
			"GITHUB_WORKSPACE=" + workspace,
			"RUNNER_TEMP=" + runnerTemp,
			"GUSSET_REPO_URL=file://" + remoteDir,
		}
		if out, err := runSetupGusset(t, env, "prepare-base", baseDir, runnerTemp); err == nil {
			t.Fatalf("expected base go.mod mismatch to fail, got exit 0:\n%s", out)
		}
	})
}
