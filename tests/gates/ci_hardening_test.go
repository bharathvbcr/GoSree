package gates_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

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
