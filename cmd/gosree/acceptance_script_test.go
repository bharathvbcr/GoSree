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

// TestAcceptanceScriptFailsAllSkippedTier verifies that when a requested tier skips every test
// (zero passed tests) while other tiers pass, run_acceptance_tests.sh reports FAILED and exits non-zero.
func TestAcceptanceScriptFailsAllSkippedTier(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "tests", "run_acceptance_tests.sh"))
	if err != nil {
		t.Fatal(err)
	}
	fakeBin := t.TempDir()
	fakeGo := filepath.Join(fakeBin, "go")
	fakeGoScript := `#!/usr/bin/env bash
if [[ "${1:-}" == "version" ]]; then
  echo "go version go1.27.5 linux/amd64"
  exit 0
fi
cat <<'EOF'
=== RUN   TestTier1_Fake
--- PASS: TestTier1_Fake (0.00s)
=== RUN   TestTier2_Fake
--- SKIP: TestTier2_Fake (0.00s)
=== RUN   TestTier3_Fake
--- PASS: TestTier3_Fake (0.00s)
=== RUN   TestTier4_Fake
--- PASS: TestTier4_Fake (0.00s)
PASS
ok  	github.com/bharathvbcr/gosree/tests/e2e	0.01s
EOF
exit 0
`
	if err := os.WriteFile(fakeGo, []byte(fakeGoScript), 0o755); err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(), "PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	cmd := exec.Command(bash, script, "--tier", "all")
	cmd.Env = env
	outBytes, err := cmd.CombinedOutput()
	out := string(outBytes)
	if err == nil {
		t.Fatalf("expected non-zero exit when tier 2 skipped all tests; got exit 0:\n%s", out)
	}
	if strings.Contains(out, "\nPASSED") || !strings.Contains(out, "FAILED") || !strings.Contains(out, "had zero passed tests") {
		t.Errorf("expected FAILED with zero passed tests message, got:\n%s", out)
	}

	jsonCmd := exec.Command(bash, script, "--tier", "all", "--json")
	jsonCmd.Env = env
	jsonOut, err := jsonCmd.Output()
	if err == nil {
		t.Fatalf("expected non-zero exit in --json mode when tier 2 skipped all tests; got exit 0:\n%s", string(jsonOut))
	}
	var doc struct{ Status string }
	if jerr := json.Unmarshal(jsonOut, &doc); jerr != nil || doc.Status != "FAILED" {
		t.Errorf("expected JSON status FAILED (err=%v), got: %q", jerr, string(jsonOut))
	}
}
