package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runAcceptanceScript(t *testing.T, filter string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	if testing.Short() {
		t.Skip("runs the e2e tiers")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "tests", "run_acceptance_tests.sh"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bash, append([]string{script}, args...)...)
	cmd.Env = append(os.Environ(), "GOSREE_ACCEPTANCE_FILTER="+filter)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err = cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return out.String(), errb.String(), code
}

// TestAcceptanceScriptFailsAnEmptyTier: `--tier all` used to report PASSED when one tier ran no
// test, because only the total was checked.
func TestAcceptanceScriptFailsAnEmptyTier(t *testing.T) {
	stdout, _, code := runAcceptanceScript(t, "^TestTier[1-3]_", "--tier", "all")
	if code == 0 || strings.Contains(stdout, "\nPASSED") || !strings.Contains(stdout, "ran no tests") {
		t.Errorf("exit %d; want a failure naming the empty tier\n%s", code, stdout)
	}
	if _, _, code := runAcceptanceScript(t, "^NoSuchTest$", "--tier", "all"); code == 0 {
		t.Error("a filter that matches nothing passed")
	}
}

// TestAcceptanceScriptJSONIsPure: with --json -v, stdout is exactly the JSON document; the go test
// stream goes to stderr.
func TestAcceptanceScriptJSONIsPure(t *testing.T) {
	stdout, stderr, code := runAcceptanceScript(t, "^TestTier2_", "--tier", "2", "--json", "-v")
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	var doc struct{ Status string }
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil || doc.Status != "PASSED" {
		t.Errorf("stdout is not the JSON summary (%v): %q", err, stdout)
	}
	if !strings.Contains(stderr, "--- PASS: TestTier2_") {
		t.Errorf("the go test stream did not reach stderr: %q", stderr)
	}
}

// TestAcceptanceScriptFailsSkippedOnlyTier verifies that an all-skipped tier fails the run
// in both text and --json output even when go test exits 0 and other tiers pass.
func TestAcceptanceScriptFailsSkippedOnlyTier(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	script := os.Getenv("GOSREE_ACCEPTANCE_SCRIPT")
	if script == "" {
		script, err = filepath.Abs(filepath.Join("..", "..", "tests", "run_acceptance_tests.sh"))
		if err != nil {
			t.Fatal(err)
		}
	}

	fakeBinDir := t.TempDir()
	fakeGo := filepath.Join(fakeBinDir, "go")
	fakeGoSrc := `#!/usr/bin/env bash
if [[ "${1:-}" == "version" ]]; then
  echo "go version go1.27.0 linux/amd64"
  exit 0
fi
cat <<'EOF'
=== RUN   TestTier1_Valid
--- PASS: TestTier1_Valid (0.01s)
=== RUN   TestTier2_Boundaries
    boundaries_test.go:10: simulated skip
--- SKIP: TestTier2_Boundaries (0.00s)
=== RUN   TestTier3_Combinations
--- PASS: TestTier3_Combinations (0.01s)
=== RUN   TestTier4_Regression
--- PASS: TestTier4_Regression (0.01s)
PASS
ok  	github.com/bharathvbcr/gosree/tests/e2e	0.03s
EOF
exit 0
`
	if err := os.WriteFile(fakeGo, []byte(fakeGoSrc), 0o755); err != nil {
		t.Fatal(err)
	}

	runFake := func(args ...string) (string, string, int) {
		t.Helper()
		cmd := exec.Command(bash, append([]string{script}, args...)...)
		env := make([]string, 0, len(os.Environ())+1)
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "PATH=") {
				continue
			}
			env = append(env, kv)
		}
		env = append(env, "PATH="+fakeBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		cmd.Env = env
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		err := cmd.Run()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return out.String(), errb.String(), code
	}

	// Text mode must fail and name the skipped-only tier.
	stdout, stderr, code := runFake("--tier", "all")
	if code == 0 {
		t.Fatalf("text mode: exit 0 on skipped-only tier; want non-zero\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	if strings.Contains(stdout, "\nPASSED") {
		t.Errorf("text mode: reported PASSED on skipped-only tier:\n%s", stdout)
	}
	if !strings.Contains(stdout, "FAILED") || !strings.Contains(stdout, "skipped all tests") {
		t.Errorf("text mode: expected FAILED naming skipped-only tier:\n%s", stdout)
	}

	// JSON mode must fail, emit strictly valid JSON, set status=FAILED, and list skipped_only_tiers.
	jout, jerr, jcode := runFake("--tier", "all", "--json")
	if jcode == 0 {
		t.Fatalf("json mode: exit 0 on skipped-only tier; want non-zero\nstdout:\n%s\nstderr:\n%s", jout, jerr)
	}
	var doc struct {
		Status           string `json:"status"`
		SkippedOnlyTiers []int  `json:"skipped_only_tiers"`
	}
	if err := json.Unmarshal([]byte(jout), &doc); err != nil {
		t.Fatalf("json mode: stdout is not strictly valid JSON (%v):\n%s", err, jout)
	}
	if doc.Status != "FAILED" {
		t.Errorf("json mode: status = %q, want FAILED\n%s", doc.Status, jout)
	}
	if len(doc.SkippedOnlyTiers) != 1 || doc.SkippedOnlyTiers[0] != 2 {
		t.Errorf("json mode: skipped_only_tiers = %v, want [2]\n%s", doc.SkippedOnlyTiers, jout)
	}
}
