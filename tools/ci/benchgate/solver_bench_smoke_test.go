package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Clean(filepath.Join(wd, "..", "..", ".."))
	if _, err := os.Stat(filepath.Join(root, "rust", "Cargo.toml")); err != nil {
		t.Fatalf("could not locate repository root from %s: %v", wd, err)
	}
	return root
}

func TestRustSolverBenchCLISmoke(t *testing.T) {
	root := repoRoot(t)

	// Verify the documented command in solver.rs includes --bench solver.
	solverSrc, err := os.ReadFile(filepath.Join(root, "rust", "gosree-errsolve", "benches", "solver.rs"))
	if err != nil {
		t.Fatal(err)
	}
	const wantDocCmd = "cargo bench --manifest-path rust/Cargo.toml --locked -p gosree-errsolve --bench solver -- --rounds 10"
	if !strings.Contains(string(solverSrc), wantDocCmd) {
		t.Errorf("rust/gosree-errsolve/benches/solver.rs does not document %q", wantDocCmd)
	}

	if _, err := exec.LookPath("cargo"); err != nil {
		t.Skip("cargo not on PATH")
	}
	gussetManifest := filepath.Join(root, "..", "gusset", "crates", "gusset", "Cargo.toml")
	if _, err := os.Stat(gussetManifest); err != nil {
		t.Skipf("sibling gusset checkout not present at %s", gussetManifest)
	}

	expectedArms := []string{
		"BenchmarkSolver/hubChain\t",
		"BenchmarkSolver/hubChainClosed\t",
		"BenchmarkSolver/hubLadder\t",
		"BenchmarkSolver/scatteredTwoChainPackage\t",
		"BenchmarkSolver/syntheticMixedCFG\t",
	}

	invocations := []struct {
		name string
		args []string
	}{
		{
			name: "documented_with_bench_solver",
			args: []string{"bench", "--manifest-path", "rust/Cargo.toml", "--locked", "-p", "gosree-errsolve", "--bench", "solver", "--", "--rounds", "6", "--iters", "1"},
		},
		{
			name: "package_without_bench_flag",
			args: []string{"bench", "--manifest-path", "rust/Cargo.toml", "--locked", "-p", "gosree-errsolve", "--", "--rounds", "6", "--iters", "1"},
		},
	}

	for _, tc := range invocations {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("cargo", tc.args...)
			cmd.Dir = root
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("cargo %s failed: %v\nstderr:\n%s\nstdout:\n%s",
					strings.Join(tc.args, " "), err, stderr.String(), stdout.String())
			}
			out := stdout.String()
			for _, arm := range expectedArms {
				if !strings.Contains(out, arm) {
					t.Errorf("missing %q in cargo bench stdout:\n%s", strings.TrimSpace(arm), out)
				}
			}
		})
	}
}
