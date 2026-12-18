package gates_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// buildTestLTOArchive compiles a minimal C object with an exported global symbol,
// embeds a fake .llvmbc LTO section, and packs it into archivePath.
func buildTestLTOArchive(t *testing.T, archivePath string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("ELF .llvmbc archive fixture test runs on Linux")
	}
	cc, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("cc not available")
	}
	ar, err := exec.LookPath("ar")
	if err != nil {
		t.Skip("ar not available")
	}
	objcopy, err := exec.LookPath("objcopy")
	if err != nil {
		t.Skip("objcopy not available")
	}

	work := t.TempDir()
	srcC := filepath.Join(work, "probe.c")
	objO := filepath.Join(work, "probe.o")
	bc := filepath.Join(work, "fake.bc")

	if err := os.WriteFile(srcC, []byte("int gosree_stage_probe(void) { return 42; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bc, []byte("BC\xc0\xdeFAKE_LTO_BITCODE"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(cc, "-c", "-o", objO, srcC).CombinedOutput(); err != nil {
		t.Fatalf("cc -c failed: %v\n%s", err, out)
	}
	if out, err := exec.Command(objcopy, "--add-section", ".llvmbc="+bc, objO).CombinedOutput(); err != nil {
		t.Fatalf("objcopy --add-section failed: %v\n%s", err, out)
	}
	if out, err := exec.Command(ar, "rcs", archivePath, objO).CombinedOutput(); err != nil {
		t.Fatalf("ar rcs failed: %v\n%s", err, out)
	}
}

func TestStageGussetDashPrefixedPath(t *testing.T) {
	repoRoot := getRepoRoot(t)
	work := t.TempDir()

	// Create a dash-prefixed source archive and run stage-gusset.sh from work so
	// the positional argument literally starts with '-'.
	dashSrc := filepath.Join(work, "-dash-libgusset.a")
	dst := filepath.Join(work, "out", "libgusset.a")
	buildTestLTOArchive(t, dashSrc)

	script := filepath.Join(repoRoot, "scripts", "stage-gusset.sh")
	cmd := exec.Command("bash", script, "--", "-dash-libgusset.a", dst)
	cmd.Dir = work
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("stage-gusset.sh failed on dash-prefixed path: %v\n%s", err, out)
	}
	if _, err := os.Stat(dst); err != nil {
		t.Fatalf("expected staged archive at %s: %v", dst, err)
	}
}

func TestStageGussetFailsClosedOnUnverifiedLTOStrip(t *testing.T) {
	repoRoot := getRepoRoot(t)
	script := filepath.Join(repoRoot, "scripts", "stage-gusset.sh")

	t.Run("noop_objcopy_leaves_llvmbc_and_does_not_overwrite_target", func(t *testing.T) {
		work := t.TempDir()
		src := filepath.Join(work, "in.a")
		dst := filepath.Join(work, "out", "libgusset.a")
		buildTestLTOArchive(t, src)

		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		sentinel := []byte("EXISTING-GOOD-ARCHIVE")
		if err := os.WriteFile(dst, sentinel, 0o644); err != nil {
			t.Fatal(err)
		}

		// No-op objcopy shim: exits 0 without removing .llvmbc.
		fakeObjcopy := filepath.Join(work, "fake-objcopy")
		if err := os.WriteFile(fakeObjcopy, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		cmd := exec.Command("bash", script, "--", src, dst)
		cmd.Dir = repoRoot
		cmd.Env = append(os.Environ(), "OBJCOPY="+fakeObjcopy)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected stage-gusset.sh to fail when .llvmbc remains, got exit 0:\n%s", out)
		}
		got, readErr := os.ReadFile(dst)
		if readErr != nil {
			t.Fatalf("failed reading target archive after failed strip: %v", readErr)
		}
		if !bytes.Equal(got, sentinel) {
			t.Fatalf("target archive was overwritten on failed verification: got %q, want %q", got, sentinel)
		}
	})

	t.Run("corrupting_objcopy_drops_global_symbol_and_does_not_overwrite_target", func(t *testing.T) {
		realObjcopy, err := exec.LookPath("objcopy")
		if err != nil {
			t.Skip("objcopy not available")
		}
		work := t.TempDir()
		src := filepath.Join(work, "in.a")
		dst := filepath.Join(work, "out", "libgusset.a")
		buildTestLTOArchive(t, src)

		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		sentinel := []byte("EXISTING-GOOD-ARCHIVE")
		if err := os.WriteFile(dst, sentinel, 0o644); err != nil {
			t.Fatal(err)
		}

		// Objcopy shim that removes .llvmbc as requested AND corrupts the archive by
		// localizing the defined global symbol gosree_stage_probe.
		corruptObjcopy := filepath.Join(work, "corrupt-objcopy")
		shim := "#!/bin/sh\n" +
			"if [ \"$1\" = \"--version\" ]; then exec " + realObjcopy + " --version; fi\n" +
			"exec " + realObjcopy + " -L gosree_stage_probe \"$@\"\n"
		if err := os.WriteFile(corruptObjcopy, []byte(shim), 0o755); err != nil {
			t.Fatal(err)
		}

		cmd := exec.Command("bash", script, "--", src, dst)
		cmd.Dir = repoRoot
		cmd.Env = append(os.Environ(), "OBJCOPY="+corruptObjcopy)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected stage-gusset.sh to fail when global symbol disappears, got exit 0:\n%s", out)
		}
		got, readErr := os.ReadFile(dst)
		if readErr != nil {
			t.Fatalf("failed reading target archive after failed strip: %v", readErr)
		}
		if !bytes.Equal(got, sentinel) {
			t.Fatalf("target archive was overwritten when global symbol disappeared: got %q, want %q", got, sentinel)
		}
	})
}

func TestAcceptanceRunnerRejectsAllSkippedTier(t *testing.T) {
	repoRoot := getRepoRoot(t)
	script := filepath.Join(repoRoot, "tests", "run_acceptance_tests.sh")

	makeGoShim := func(t *testing.T, testOutput string) string {
		t.Helper()
		dir := t.TempDir()
		goShim := filepath.Join(dir, "go")
		body := "#!/bin/sh\n" +
			"if [ \"$1\" = \"version\" ]; then echo 'go version go1.27.5 linux/amd64'; exit 0; fi\n" +
			"cat <<'EOF'\n" + testOutput + "EOF\n" +
			"exit 0\n"
		if err := os.WriteFile(goShim, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		return dir + string(os.PathListSeparator) + os.Getenv("PATH")
	}

	skippedTier2Output := strings.Join([]string{
		"=== RUN   TestTier1_Valid",
		"--- PASS: TestTier1_Valid (0.01s)",
		"=== RUN   TestTier2_Boundaries",
		"--- SKIP: TestTier2_Boundaries (0.00s)",
		"=== RUN   TestTier3_Combinations",
		"--- PASS: TestTier3_Combinations (0.01s)",
		"=== RUN   TestTier4_RealWorld",
		"--- PASS: TestTier4_RealWorld (0.01s)",
		"PASS",
		"ok  \tgithub.com/bharathvbcr/gosree/tests/e2e\t0.03s",
		"",
	}, "\n")

	t.Run("text_output_fails_on_skipped_only_tier", func(t *testing.T) {
		pathEnv := makeGoShim(t, skippedTier2Output)
		cmd := exec.Command("bash", script, "--tier", "all")
		cmd.Dir = repoRoot
		cmd.Env = append(os.Environ(), "PATH="+pathEnv)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected non-zero exit when tier 2 skipped all tests, got exit 0:\n%s", out)
		}
		text := string(out)
		if !strings.Contains(text, "FAILED") || !strings.Contains(text, "2") || !strings.Contains(text, "skipped") {
			t.Errorf("expected FAILED message naming skipped-only tier 2, got:\n%s", text)
		}
	})

	t.Run("json_output_is_strictly_valid_and_reports_skipped_only_tier", func(t *testing.T) {
		pathEnv := makeGoShim(t, skippedTier2Output)
		cmd := exec.Command("bash", script, "--tier", "all", "--json", "-v")
		cmd.Dir = repoRoot
		cmd.Env = append(os.Environ(), "PATH="+pathEnv)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		if err == nil {
			t.Fatalf("expected non-zero exit when tier 2 skipped all tests, got exit 0\nstdout:\n%s\nstderr:\n%s", stdout.String(), stderr.String())
		}

		var payload struct {
			Status           string `json:"status"`
			SkippedOnlyTiers []int  `json:"skipped_only_tiers"`
			Totals           struct {
				Passed  int `json:"tests_passed"`
				Failed  int `json:"tests_failed"`
				Skipped int `json:"tests_skipped"`
			} `json:"totals"`
		}
		if jsonErr := json.Unmarshal(stdout.Bytes(), &payload); jsonErr != nil {
			t.Fatalf("--json stdout is not valid JSON: %v\nstdout:\n%s\nstderr:\n%s", jsonErr, stdout.String(), stderr.String())
		}
		if payload.Status != "FAILED" {
			t.Errorf("status = %q, want FAILED", payload.Status)
		}
		if len(payload.SkippedOnlyTiers) != 1 || payload.SkippedOnlyTiers[0] != 2 {
			t.Errorf("skipped_only_tiers = %v, want [2]", payload.SkippedOnlyTiers)
		}
		if !strings.Contains(stderr.String(), "TestTier2_Boundaries") {
			t.Errorf("expected verbose go test output on stderr, got:\n%s", stderr.String())
		}
	})

	t.Run("all_tiers_passing_succeeds_with_valid_json", func(t *testing.T) {
		allPassOutput := strings.Join([]string{
			"=== RUN   TestTier1_Valid",
			"--- PASS: TestTier1_Valid (0.01s)",
			"=== RUN   TestTier2_Boundaries",
			"--- PASS: TestTier2_Boundaries (0.01s)",
			"=== RUN   TestTier3_Combinations",
			"--- PASS: TestTier3_Combinations (0.01s)",
			"=== RUN   TestTier4_RealWorld",
			"--- PASS: TestTier4_RealWorld (0.01s)",
			"PASS",
			"ok  \tgithub.com/bharathvbcr/gosree/tests/e2e\t0.04s",
			"",
		}, "\n")
		pathEnv := makeGoShim(t, allPassOutput)
		cmd := exec.Command("bash", script, "--tier", "all", "--json")
		cmd.Dir = repoRoot
		cmd.Env = append(os.Environ(), "PATH="+pathEnv)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("expected exit 0 when all tiers pass, got %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
		}
		var payload struct {
			Status           string `json:"status"`
			SkippedOnlyTiers []int  `json:"skipped_only_tiers"`
		}
		if jsonErr := json.Unmarshal(stdout.Bytes(), &payload); jsonErr != nil {
			t.Fatalf("--json stdout is not valid JSON: %v\nstdout:\n%s", jsonErr, stdout.String())
		}
		if payload.Status != "PASSED" || len(payload.SkippedOnlyTiers) != 0 {
			t.Errorf("got status=%q skipped_only_tiers=%v, want PASSED []", payload.Status, payload.SkippedOnlyTiers)
		}
	})
}
