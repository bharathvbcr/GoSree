package main_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestGosreeFixPruneStale verifies that `gosree fix --prune-stale ./...` removes whole stale
// directives (//gosree:unsafe and //gosree:trust) and unused rule tags inside multi-rule
// directives without altering active findings, while `gosree -fix ./...` stays rejected (exit 2).
func TestGosreeFixPruneStale(t *testing.T) {
	bin := getGosreeBin(t)
	tmpDir := t.TempDir()

	goMod := "module example.com/prunetest\n\ngo 1.27\n"
	if err := os.WriteFile(filepath.Join(tmpDir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}

	src := `package prunetest

type Job struct{ ID int }

func use(*Job) {}

func staleWholeDirective() int {
	//gosree:unsafe(SAFE001) dead hatch
	return 1
}

func staleInlineDirective() int {
	return 2 //gosree:unsafe(SAFE001) dead inline hatch
}

func staleTrustDirective() {
	//gosree:trust(j, iso) clean transfer needs no trust
	go use(&Job{})
}

func partialStaleRuleTag(ch chan *Job) {
	j := &Job{}
	ch <- j
	//gosree:unsafe(SAFE001,SAFE003,SAFE006) only SAFE003 is used
	j.ID = 1
}

func activeFindingUntouched(ch chan *Job) {
	j := &Job{}
	ch <- j
	j.ID = 99
}
`
	srcPath := filepath.Join(tmpDir, "p.go")
	if err := os.WriteFile(srcPath, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Normal `gosree -fix ./...` must remain rejected with exit code 2.
	cmdRefuse := exec.Command(bin, "-fix", "./...")
	cmdRefuse.Dir = tmpDir
	outRefuse, err := cmdRefuse.CombinedOutput()
	if err == nil {
		t.Fatalf("expected gosree -fix to fail with exit 2, got exit 0")
	}
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 2 {
		t.Fatalf("expected exit code 2 for gosree -fix, got %v\nOutput: %s", err, string(outRefuse))
	}

	// 2. `gosree fix ./...` without --prune-stale must be rejected with exit code 2.
	cmdNoFlag := exec.Command(bin, "fix", "./...")
	cmdNoFlag.Dir = tmpDir
	if out, err := cmdNoFlag.CombinedOutput(); err == nil {
		t.Fatalf("expected gosree fix without --prune-stale to fail, got exit 0")
	} else if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 2 {
		t.Fatalf("expected exit code 2 for gosree fix without --prune-stale, got %v\nOutput: %s", err, string(out))
	}

	// 3. Before pruning, `gosree ./...` reports SAFE007 stale findings AND the active SAFE003.
	cmdBefore := exec.Command(bin, "./...")
	cmdBefore.Dir = tmpDir
	outBefore, err := cmdBefore.CombinedOutput()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 3 {
		t.Fatalf("expected exit code 3 before pruning, got %v\nOutput: %s", err, string(outBefore))
	}
	if !strings.Contains(string(outBefore), "SAFE007: stale escape hatch") {
		t.Fatalf("expected SAFE007 stale escape hatch before pruning, got:\n%s", string(outBefore))
	}
	if !strings.Contains(string(outBefore), "SAFE003:") {
		t.Fatalf("expected active SAFE003 before pruning, got:\n%s", string(outBefore))
	}

	// 4. Run `gosree fix --prune-stale ./...`.
	cmdFix := exec.Command(bin, "fix", "--prune-stale", "./...")
	cmdFix.Dir = tmpDir
	outFix, err := cmdFix.CombinedOutput()
	if err != nil {
		t.Fatalf("gosree fix --prune-stale failed: %v\nOutput: %s", err, string(outFix))
	}

	gotBytes, err := os.ReadFile(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	got := string(gotBytes)
	if strings.Contains(got, "dead hatch") || strings.Contains(got, "dead inline hatch") || strings.Contains(got, "clean transfer needs no trust") {
		t.Errorf("stale whole directives were not removed:\n%s", got)
	}
	if !strings.Contains(got, "//gosree:unsafe(SAFE003) only SAFE003 is used") {
		t.Errorf("expected multi-rule hatch to be pruned to //gosree:unsafe(SAFE003), got:\n%s", got)
	}

	// 5. After pruning, `gosree ./...` reports ZERO SAFE007 findings, while active SAFE003 remains (exit 3).
	cmdAfter := exec.Command(bin, "./...")
	cmdAfter.Dir = tmpDir
	outAfter, err := cmdAfter.CombinedOutput()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 3 {
		t.Fatalf("expected exit code 3 after pruning (active SAFE003 remains), got %v\nOutput: %s", err, string(outAfter))
	}
	if strings.Contains(string(outAfter), "SAFE007") {
		t.Errorf("expected zero SAFE007 after pruning, got:\n%s", string(outAfter))
	}
	if !strings.Contains(string(outAfter), "SAFE003:") {
		t.Errorf("expected active SAFE003 to remain after pruning, got:\n%s", string(outAfter))
	}
}
