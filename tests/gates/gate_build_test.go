package gates_test

import (
	"archive/zip"
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestGoBuildGateCleanPackages(t *testing.T) {
	gateBin, gosreeBin := getGateAndGosree(t)
	repoRoot := getRepoRoot(t)

	// 1. Build clean library package (t1_valid)
	t.Run("clean library package t1_valid", func(t *testing.T) {
		tmpDir := t.TempDir()
		outArchive := filepath.Join(tmpDir, "t1_valid.a")
		res := runCommand(t, repoRoot, []string{"GOSREE_BIN=" + gosreeBin},
			"go", "build", "-toolexec="+gateBin, "-o", outArchive, "./tests/e2e/testdata/src/t1_valid")
		if res.code != 0 {
			t.Fatalf("expected build exit 0 on clean package, got %d\nstdout: %s\nstderr: %s", res.code, res.stdout, res.stderr)
		}
		if fi, err := os.Stat(outArchive); err != nil || fi.Size() == 0 {
			t.Fatalf("expected output archive %s to exist with non-zero size, err: %v", outArchive, err)
		}
	})

	// 2. Build clean executable main package
	t.Run("clean main package executable", func(t *testing.T) {
		tmpDir := t.TempDir()
		cleanSrc := filepath.Join(tmpDir, "main.go")
		if err := os.WriteFile(cleanSrc, []byte("package main\n\nimport \"fmt\"\n\nfunc main() {\n\tfmt.Println(\"gates pass\")\n}\n"), 0o644); err != nil {
			t.Fatalf("failed to write clean main.go: %v", err)
		}
		outBin := filepath.Join(tmpDir, "clean_app")
		res := runCommand(t, repoRoot, []string{"GOSREE_BIN=" + gosreeBin},
			"go", "build", "-toolexec="+gateBin, "-o", outBin, cleanSrc)
		if res.code != 0 {
			t.Fatalf("expected build exit 0 on clean main, got %d\nstdout: %s\nstderr: %s", res.code, res.stdout, res.stderr)
		}
		if fi, err := os.Stat(outBin); err != nil || fi.Size() == 0 {
			t.Fatalf("expected output executable %s to exist with non-zero size, err: %v", outBin, err)
		}

		// Run the compiled binary
		runRes := runCommand(t, tmpDir, nil, outBin)
		if runRes.code != 0 || !strings.Contains(runRes.stdout, "gates pass") {
			t.Fatalf("clean binary execution failed: code=%d, stdout=%s, stderr=%s", runRes.code, runRes.stdout, runRes.stderr)
		}
	})
}

func TestGoBuildGateHaltsOnConcurrencyWitnesses(t *testing.T) {
	gateBin, gosreeBin := getGateAndGosree(t)
	repoRoot := getRepoRoot(t)

	witnesses := []struct {
		name        string
		relPath     string
		wantFinding string
	}{
		{
			name:        "witness sp_w_error",
			relPath:     "./tests/stress/testdata/src/sp_w_error",
			wantFinding: "SAFE003",
		},
		{
			name:        "witness rs_torn_slice",
			relPath:     "./tests/stress/testdata/src/rs_torn_slice",
			wantFinding: "SAFE005",
		},
		{
			name:        "witness rs_torn_iface",
			relPath:     "./tests/stress/testdata/src/rs_torn_iface",
			wantFinding: "SAFE005",
		},
		{
			name:        "witness rs_w_mapwrites",
			relPath:     "./tests/stress/testdata/src/rs_w_mapwrites",
			wantFinding: "SAFE003",
		},
	}

	for _, w := range witnesses {
		t.Run(w.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			outBin := filepath.Join(tmpDir, "should_not_exist")

			res := runCommand(t, repoRoot, []string{"GOSREE_BIN=" + gosreeBin},
				"go", "build", "-toolexec="+gateBin, "-o", outBin, w.relPath)

			// Gate verification: build MUST fail with non-zero exit code
			if res.code == 0 {
				t.Fatalf("gate breached: expected build failure on %s, got exit 0", w.name)
			}

			// Diagnostics verification: error message must be surfaced on stderr
			combinedErr := res.stdout + res.stderr
			if !strings.Contains(combinedErr, w.wantFinding) {
				t.Errorf("expected diagnostic %s in output, got:\n%s", w.wantFinding, combinedErr)
			}

			// Object suppression verification: binary MUST NOT be created
			if _, err := os.Stat(outBin); !os.IsNotExist(err) {
				t.Fatalf("gate breached: output binary %s was created despite safety violations!", outBin)
			}
		})
	}
}

func TestGoBuildGateHaltsOnRuleViolations(t *testing.T) {
	gateBin, gosreeBin := getGateAndGosree(t)
	repoRoot := getRepoRoot(t)

	rulePackages := []struct {
		name        string
		relPath     string
		wantFinding string
	}{
		{
			name:        "unsafeban u",
			relPath:     "./passes/unsafeban/testdata/src/u",
			wantFinding: "SAFE001",
		},
		{
			name:        "borrow rules",
			relPath:     "./passes/borrow/testdata/src/borrows",
			wantFinding: "BORROW",
		},
		{
			name:        "errcheck rules",
			relPath:     "./passes/errcheck/testdata/src/errbasic",
			wantFinding: "ERR001",
		},
	}

	for _, rp := range rulePackages {
		t.Run(rp.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			outArchive := filepath.Join(tmpDir, "should_not_exist.a")

			res := runCommand(t, repoRoot, []string{"GOSREE_BIN=" + gosreeBin},
				"go", "build", "-toolexec="+gateBin, "-o", outArchive, rp.relPath)

			// Gate verification: build MUST fail with non-zero exit code
			if res.code == 0 {
				t.Fatalf("gate breached: expected build failure on %s, got exit 0", rp.name)
			}

			// Diagnostics verification: rule code must be surfaced
			combinedErr := res.stdout + res.stderr
			if !strings.Contains(combinedErr, rp.wantFinding) {
				t.Errorf("expected diagnostic %s in output, got:\n%s", rp.wantFinding, combinedErr)
			}

			// Object suppression verification: archive MUST NOT be created
			if _, err := os.Stat(outArchive); !os.IsNotExist(err) {
				t.Fatalf("gate breached: output archive %s was created despite rule violations!", outArchive)
			}
		})
	}
}

// TestGoBuildGateEvasionResistance verifies that go build -toolexec cannot be bypassed
// using compiler flag injection such as -gcflags="-std".
func TestGoBuildGateEvasionResistance(t *testing.T) {
	gateBin, gosreeBin := getGateAndGosree(t)
	repoRoot := getRepoRoot(t)

	// 1. Evasion attempt via -gcflags="-std" on rule violation (SAFE001)
	t.Run("evasion_gcflags_std_rule_violation_halt", func(t *testing.T) {
		tmpDir := t.TempDir()
		targetArchive := filepath.Join(tmpDir, "evaded_u.a")
		res := runCommand(t, repoRoot, []string{"GOSREE_BIN=" + gosreeBin},
			"go", "build", "-toolexec="+gateBin, "-gcflags=-std", "-o", targetArchive, "./passes/unsafeban/testdata/src/u")

		if res.code == 0 {
			t.Fatalf("gate breached: expected build failure with -gcflags=-std, got exit 0")
		}
		combined := res.stdout + res.stderr
		if !strings.Contains(combined, "SAFE001") {
			t.Errorf("expected SAFE001 diagnostic on stderr, got:\n%s", combined)
		}
		if _, err := os.Stat(targetArchive); !os.IsNotExist(err) {
			t.Fatalf("gate breached: target archive %s was created despite SAFE001 violation via -gcflags=-std!", targetArchive)
		}
	})

	// 2. Evasion attempt via -gcflags="-std" on concurrency witness (SAFE003)
	t.Run("evasion_gcflags_std_concurrency_witness_halt", func(t *testing.T) {
		tmpDir := t.TempDir()
		targetBin := filepath.Join(tmpDir, "evaded_sp")
		res := runCommand(t, repoRoot, []string{"GOSREE_BIN=" + gosreeBin},
			"go", "build", "-toolexec="+gateBin, "-gcflags=-std", "-o", targetBin, "./tests/stress/testdata/src/sp_w_error")

		if res.code == 0 {
			t.Fatalf("gate breached: expected build failure with -gcflags=-std, got exit 0")
		}
		combined := res.stdout + res.stderr
		if !strings.Contains(combined, "SAFE003") {
			t.Errorf("expected SAFE003 diagnostic on stderr, got:\n%s", combined)
		}
		if _, err := os.Stat(targetBin); !os.IsNotExist(err) {
			t.Fatalf("gate breached: target binary %s was created despite SAFE003 violation via -gcflags=-std!", targetBin)
		}
	})

	// 3. Regression test: clean package with -gcflags="-std" builds successfully
	t.Run("clean_package_gcflags_std_pass", func(t *testing.T) {
		tmpDir := t.TempDir()
		targetArchive := filepath.Join(tmpDir, "clean_std.a")
		res := runCommand(t, repoRoot, []string{"GOSREE_BIN=" + gosreeBin},
			"go", "build", "-toolexec="+gateBin, "-gcflags=-std", "-o", targetArchive, "./tests/e2e/testdata/src/t1_valid")

		if res.code != 0 {
			t.Fatalf("expected build exit 0 on clean package with -gcflags=-std, got %d\nstdout: %s\nstderr: %s", res.code, res.stdout, res.stderr)
		}
		if fi, err := os.Stat(targetArchive); err != nil || fi.Size() == 0 {
			t.Fatalf("expected clean archive %s to exist with non-zero size", targetArchive)
		}
	})

	// 4. Evasion attempt: mixed files with stdlib symlink and -gcflags="-std"
	t.Run("evasion_symlink_mixed_file_halt", func(t *testing.T) {
		gorootOut, err := exec.Command("go", "env", "GOROOT").CombinedOutput()
		if err != nil {
			t.Fatalf("failed to get GOROOT: %v", err)
		}
		goroot := strings.TrimSpace(string(gorootOut))
		stdFile := filepath.Join(goroot, "src", "cmd", "cover", "doc.go")
		if _, err := os.Stat(stdFile); err != nil {
			t.Skipf("stdlib file %s not found: %v", stdFile, err)
		}

		tmpDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(tmpDir, "go.mod"), []byte("module attackmixed\n\ngo 1.22\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		badCode := `package main

import "unsafe"

func main() {
	var v int
	_ = unsafe.Pointer(&v)
}
`
		if err := os.WriteFile(filepath.Join(tmpDir, "main.go"), []byte(badCode), 0o644); err != nil {
			t.Fatal(err)
		}

		// Symlink stdlib file into user directory
		if err := os.Symlink(stdFile, filepath.Join(tmpDir, "doc.go")); err != nil {
			t.Fatal(err)
		}

		targetBin := filepath.Join(tmpDir, "evaded_mixed_bin")
		res := runCommand(t, tmpDir, []string{"GOSREE_BIN=" + gosreeBin},
			"go", "build", "-toolexec="+gateBin, "-gcflags=-std", "-o", targetBin, ".")

		if res.code == 0 {
			t.Fatalf("gate breached: symlink stdlib evasion succeeded with exit code 0!")
		}
		combined := res.stdout + res.stderr
		if !strings.Contains(combined, "SAFE001") {
			t.Errorf("expected SAFE001 diagnostic on stderr, got:\n%s", combined)
		}
		if _, err := os.Stat(targetBin); !os.IsNotExist(err) {
			t.Fatalf("gate breached: target binary %s was created despite SAFE001 violation via symlink evasion!", targetBin)
		}
	})
}

// TestGoBuildGateNoCacheBypassAfterPlainBuild verifies that running a plain
// `go build` followed by `go build -toolexec=gosree-gate` WITHOUT `-a` never
// reuses ungated GOCACHE artifacts and halts on safety findings.
func TestGoBuildGateNoCacheBypassAfterPlainBuild(t *testing.T) {
	gateBin, gosreeBin := getGateAndGosree(t)
	gocache := t.TempDir()
	modDir := t.TempDir()

	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/cachebypass\n\ngo 1.27\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	vulnSrc := `package main

import "unsafe"

func main() {
	var x int
	_ = unsafe.Pointer(&x)
}
`
	if err := os.WriteFile(filepath.Join(modDir, "main.go"), []byte(vulnSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	env := []string{
		"GOCACHE=" + gocache,
		"GOSREE_BIN=" + gosreeBin,
	}

	// 1. Plain ungated build succeeds and populates GOCACHE.
	plainOut := filepath.Join(modDir, "plain_bin")
	plainRes := runCommand(t, modDir, env, "go", "build", "-o", plainOut, ".")
	if plainRes.code != 0 {
		t.Fatalf("plain go build failed: code=%d\nstdout: %s\nstderr: %s", plainRes.code, plainRes.stdout, plainRes.stderr)
	}

	// 2. Gated build WITHOUT -a must NOT reuse ungated GOCACHE and must halt on SAFE001.
	gatedOut := filepath.Join(modDir, "gated_bin")
	gatedRes := runCommand(t, modDir, env, "go", "build", "-toolexec="+gateBin, "-o", gatedOut, ".")
	if gatedRes.code == 0 {
		t.Fatalf("gate breached: gated build without -a reused ungated GOCACHE and exited 0")
	}
	combined := gatedRes.stdout + gatedRes.stderr
	if !strings.Contains(combined, "SAFE001") {
		t.Errorf("expected SAFE001 diagnostic, got:\n%s", combined)
	}
	if _, err := os.Stat(gatedOut); !os.IsNotExist(err) {
		t.Fatalf("gate breached: gated binary %s was created despite SAFE001!", gatedOut)
	}
}

// TestGoBuildGateIncrementalCacheReuseAndInvalidation verifies:
//  1. A multi-package chain (app -> mid -> leaf) analyzes each package exactly once (linear).
//  2. A second unchanged gated build hits GOCACHE with zero re-analysis.
//  3. Changing the policy file or the gosree binary changes `compile -V=full` and
//     invalidates stale gated GOCACHE entries.
func TestGoBuildGateIncrementalCacheReuseAndInvalidation(t *testing.T) {
	gateBin, gosreeBin := getGateAndGosree(t)
	gocache := t.TempDir()
	modDir := t.TempDir()
	logFile := filepath.Join(t.TempDir(), "invocations.log")

	// Create a spy wrapper script around gosree that logs the unitchecker .cfg path.
	spyBin := filepath.Join(t.TempDir(), "gosree-spy.sh")
	spyScript := "#!/bin/sh\n" +
		"echo \"$1\" >> " + logFile + "\n" +
		"exec \"" + gosreeBin + "\" \"$@\"\n"
	if err := os.WriteFile(spyBin, []byte(spyScript), 0o755); err != nil {
		t.Fatal(err)
	}

	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(modDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeFile("go.mod", "module example.com/chain\n\ngo 1.27\n")
	writeFile("leaf/leaf.go", "package leaf\n\nfunc Value() int { return 42 }\n")
	writeFile("mid/mid.go", "package mid\n\nimport \"example.com/chain/leaf\"\n\nfunc Double() int { return leaf.Value() * 2 }\n")
	writeFile("app/main.go", "package main\n\nimport \"example.com/chain/mid\"\n\nfunc main() { _ = mid.Double() }\n")

	readCount := func() int {
		data, err := os.ReadFile(logFile)
		if err != nil {
			return 0
		}
		trimmed := strings.TrimSpace(string(data))
		if trimmed == "" {
			return 0
		}
		return len(strings.Split(trimmed, "\n"))
	}

	env := []string{
		"GOCACHE=" + gocache,
		"GOSREE_BIN=" + spyBin,
	}

	// 1. First gated build: each of the 3 packages (leaf, mid, app) is analyzed once.
	res1 := runCommand(t, modDir, env, "go", "build", "-toolexec="+gateBin, "./...")
	if res1.code != 0 {
		t.Fatalf("first gated build failed: code=%d\nstdout: %s\nstderr: %s", res1.code, res1.stdout, res1.stderr)
	}
	count1 := readCount()
	if count1 != 3 {
		t.Fatalf("expected exactly 3 linear unitchecker invocations (leaf, mid, app), got %d", count1)
	}

	// 2. Second unchanged gated build: GOCACHE hit, zero new analyzer invocations.
	res2 := runCommand(t, modDir, env, "go", "build", "-toolexec="+gateBin, "./...")
	if res2.code != 0 {
		t.Fatalf("second gated build failed: code=%d\nstdout: %s\nstderr: %s", res2.code, res2.stdout, res2.stderr)
	}
	count2 := readCount()
	if count2 != count1 {
		t.Fatalf("expected second unchanged build to hit GOCACHE (0 new invocations), got %d new invocations", count2-count1)
	}

	// 3. Policy change alters compile -V=full and invalidates stale gated GOCACHE entries.
	compileToolOut, err := exec.Command("go", "tool", "-n", "compile").CombinedOutput()
	if err != nil {
		t.Fatalf("failed to locate compile tool: %v", err)
	}
	compileTool := strings.TrimSpace(string(compileToolOut))

	vBefore := runCommand(t, modDir, env, gateBin, compileTool, "-V=full")
	if vBefore.code != 0 {
		t.Fatalf("compile -V=full failed: %s", vBefore.stderr)
	}

	polPath := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(polPath, []byte(`{"default":"enforce","rules":[{"prefix":"example.com/unrelated","mode":"skip"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	envWithPol := append(append([]string{}, env...), "GOSREE_GATE_POLICY="+polPath)

	vAfterPol := runCommand(t, modDir, envWithPol, gateBin, compileTool, "-V=full")
	if vAfterPol.code != 0 {
		t.Fatalf("compile -V=full with policy failed: %s", vAfterPol.stderr)
	}
	if vAfterPol.stdout == vBefore.stdout {
		t.Fatalf("expected policy change to alter compile -V=full output, both were %q", vBefore.stdout)
	}

	res3 := runCommand(t, modDir, envWithPol, "go", "build", "-toolexec="+gateBin, "./...")
	if res3.code != 0 {
		t.Fatalf("gated build after policy change failed: code=%d\nstdout: %s\nstderr: %s", res3.code, res3.stdout, res3.stderr)
	}
	count3 := readCount()
	if count3 != count2+3 {
		t.Fatalf("expected policy change to invalidate GOCACHE and re-analyze 3 packages, got %d new invocations", count3-count2)
	}

	// 4. Changing the resolved gosree binary alters compile -V=full and invalidates GOCACHE.
	if err := os.WriteFile(spyBin, []byte(spyScript+"# rebuilt\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	vAfterBin := runCommand(t, modDir, envWithPol, gateBin, compileTool, "-V=full")
	if vAfterBin.code != 0 {
		t.Fatalf("compile -V=full after gosree change failed: %s", vAfterBin.stderr)
	}
	if vAfterBin.stdout == vAfterPol.stdout {
		t.Fatalf("expected gosree binary change to alter compile -V=full output, both were %q", vAfterPol.stdout)
	}

	res4 := runCommand(t, modDir, envWithPol, "go", "build", "-toolexec="+gateBin, "./...")
	if res4.code != 0 {
		t.Fatalf("gated build after gosree change failed: code=%d\nstdout: %s\nstderr: %s", res4.code, res4.stdout, res4.stderr)
	}
	count4 := readCount()
	if count4 != count3+3 {
		t.Fatalf("expected gosree binary change to invalidate GOCACHE and re-analyze 3 packages, got %d new invocations", count4-count3)
	}
}

// TestGoBuildGateSidecarVetxEvictionFailClosed verifies that if the sidecar
// .vetx cache is evicted while GOCACHE still holds a compiled dependency .a,
// recompiling a dependent package fails closed with a clear rebuild diagnostic.
func TestGoBuildGateSidecarVetxEvictionFailClosed(t *testing.T) {
	gateBin, gosreeBin := getGateAndGosree(t)
	gocache := t.TempDir()
	vetxCache := t.TempDir()
	modDir := t.TempDir()

	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(modDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeFile("go.mod", "module example.com/evict\n\ngo 1.27\n")
	writeFile("dep/dep.go", "package dep\n\nfunc Value() int { return 1 }\n")
	writeFile("app/main.go", "package main\n\nimport \"example.com/evict/dep\"\n\nfunc main() { _ = dep.Value() }\n")

	env := []string{
		"GOCACHE=" + gocache,
		"GOSREE_GATE_CACHE=" + vetxCache,
		"GOSREE_BIN=" + gosreeBin,
	}

	// 1. Initial gated build populates both GOCACHE and GOSREE_GATE_CACHE.
	res1 := runCommand(t, modDir, env, "go", "build", "-toolexec="+gateBin, "./...")
	if res1.code != 0 {
		t.Fatalf("initial build failed: code=%d\nstderr: %s", res1.code, res1.stderr)
	}

	// 2. Evict sidecar .vetx cache while leaving GOCACHE intact, then modify app/main.go
	//    so dep is served from GOCACHE while app must be recompiled.
	if err := os.RemoveAll(vetxCache); err != nil {
		t.Fatal(err)
	}
	writeFile("app/main.go", "package main\n\nimport \"example.com/evict/dep\"\n\nfunc main() { _ = dep.Value() + 1 }\n")

	res2 := runCommand(t, modDir, env, "go", "build", "-toolexec="+gateBin, "./...")
	if res2.code == 0 {
		t.Fatalf("expected fail-closed build failure after sidecar .vetx eviction, got exit 0")
	}
	combined := res2.stdout + res2.stderr
	if !strings.Contains(combined, "missing cached facts (.vetx)") || !strings.Contains(combined, "go build -a") {
		t.Errorf("expected clear rebuild diagnostic, got:\n%s", combined)
	}

	// 3. Rebuilding with -a regenerates facts and succeeds.
	res3 := runCommand(t, modDir, env, "go", "build", "-toolexec="+gateBin, "-a", "./...")
	if res3.code != 0 {
		t.Fatalf("rebuild with -a failed: code=%d\nstderr: %s", res3.code, res3.stderr)
	}
}

// TestGoBuildGateThirdPartyPolicyModes verifies enforce, facts-only (with
// cross-package ownership and errcheck fact propagation), skip, and fail-closed
// behavior on invalid policies.
func TestGoBuildGateThirdPartyPolicyModes(t *testing.T) {
	gateBin, gosreeBin := getGateAndGosree(t)
	gocache := t.TempDir()
	modDir := t.TempDir()

	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(modDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeFile("go.mod", `module example.com/firstparty

go 1.27

require example.com/thirdparty v0.0.0

replace example.com/thirdparty => ./thirdparty
`)
	writeFile("thirdparty/go.mod", "module example.com/thirdparty\n\ngo 1.27\n")
	// Third-party package has a SAFE001 violation, plus exported functions whose
	// ownership.FuncFact (Spawn) and errcheck.FuncFact (MayNilErr) must propagate
	// to first-party callers in facts-only mode.
	writeFile("thirdparty/lib/lib.go", `package lib

import "unsafe"

type MyErr struct{}

func (*MyErr) Error() string { return "thirdparty error" }

func UnsafeHelper(p *int) uintptr {
	return uintptr(unsafe.Pointer(p))
}

func Spawn(fn func()) {
	go fn()
}

func MayNilErr(flag bool) *MyErr {
	if flag {
		return &MyErr{}
	}
	return nil
}
`)
	writeFile("cleanapp/main.go", `package main

import "example.com/thirdparty/lib"

func main() {
	x := 1
	_ = lib.UnsafeHelper(&x)
}
`)
	writeFile("badownership/main.go", `package main

import "example.com/thirdparty/lib"

func main() {
	x := new(int)
	lib.Spawn(func() { _ = *x })
	*x = 2
}
`)
	writeFile("baderrcheck/main.go", `package main

import "example.com/thirdparty/lib"

func wrap(flag bool) error {
	return lib.MayNilErr(flag)
}

func main() {
	if err := wrap(false); err != nil {
		panic(err)
	}
}
`)

	// Tagged exists only with -tags=extra, which the gate sees nowhere but in the compiler's arguments.
	writeFile("tagged/main.go", `package main

import "example.com/thirdparty/lib"

func main() {
	x := new(int)
	go func() { *x = 1 }()
	*x = 2
	lib.Tagged(&lib.MyErr{})
}
`)
	writeFile("thirdparty/lib/tagged.go", "//go:build extra\n\npackage lib\n\nimport \"fmt\"\n\nfunc Tagged(e *MyErr) fmt.Stringer { return nil }\n")

	baseEnv := []string{
		"GOCACHE=" + gocache,
		"GOSREE_BIN=" + gosreeBin,
	}

	// 1. Default strict mode (enforce): third-party SAFE001 halts the build.
	t.Run("default_enforce_halts_thirdparty", func(t *testing.T) {
		outBin := filepath.Join(t.TempDir(), "cleanapp")
		res := runCommand(t, modDir, baseEnv, "go", "build", "-toolexec="+gateBin, "-o", outBin, "./cleanapp")
		if res.code == 0 {
			t.Fatalf("expected enforce mode to halt on third-party SAFE001")
		}
		if !strings.Contains(res.stdout+res.stderr, "SAFE001") {
			t.Errorf("expected SAFE001 diagnostic, got:\n%s%s", res.stdout, res.stderr)
		}
	})

	// 2. facts-only mode: third-party compiles cleanly, while first-party callers
	//    still receive ownership (SAFE003 via Spawn) and errcheck (ERR004 via MayNilErr) facts.
	factsPolicy := filepath.Join(t.TempDir(), "facts-only.json")
	if err := os.WriteFile(factsPolicy, []byte(`{
  "default": "enforce",
  "rules": [
    {"prefix": "example.com/thirdparty", "mode": "facts-only"}
  ]
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	factsEnv := append(append([]string{}, baseEnv...), "GOSREE_GATE_POLICY="+factsPolicy)

	t.Run("facts_only_clean_caller_passes", func(t *testing.T) {
		outBin := filepath.Join(t.TempDir(), "cleanapp")
		res := runCommand(t, modDir, factsEnv, "go", "build", "-toolexec="+gateBin, "-o", outBin, "./cleanapp")
		if res.code != 0 {
			t.Fatalf("expected facts-only mode to allow clean caller, got code=%d\nstdout: %s\nstderr: %s", res.code, res.stdout, res.stderr)
		}
	})

	t.Run("facts_only_propagates_ownership_facts", func(t *testing.T) {
		outBin := filepath.Join(t.TempDir(), "badownership")
		res := runCommand(t, modDir, factsEnv, "go", "build", "-toolexec="+gateBin, "-o", outBin, "./badownership")
		if res.code == 0 {
			t.Fatalf("expected ownership fact from facts-only third-party to trigger SAFE003 in caller")
		}
		if !strings.Contains(res.stdout+res.stderr, "SAFE003") {
			t.Errorf("expected SAFE003 diagnostic from propagated FuncFact.Spawns, got:\n%s%s", res.stdout, res.stderr)
		}
	})

	t.Run("facts_only_propagates_errcheck_facts", func(t *testing.T) {
		outBin := filepath.Join(t.TempDir(), "baderrcheck")
		res := runCommand(t, modDir, factsEnv, "go", "build", "-toolexec="+gateBin, "-o", outBin, "./baderrcheck")
		if res.code == 0 {
			t.Fatalf("expected errcheck fact from facts-only third-party to trigger ERR004 in caller")
		}
		if !strings.Contains(res.stdout+res.stderr, "ERR004") {
			t.Errorf("expected ERR004 diagnostic from propagated errcheck.FuncFact, got:\n%s%s", res.stdout, res.stderr)
		}
	})

	// 3. skip mode: bypasses analysis of explicitly trusted third-party module.
	skipPolicy := filepath.Join(t.TempDir(), "skip.json")
	if err := os.WriteFile(skipPolicy, []byte(`{
  "default": "enforce",
  "rules": [
    {"prefix": "example.com/thirdparty", "mode": "skip"}
  ]
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	skipEnv := append(append([]string{}, baseEnv...), "GOSREE_GATE_POLICY="+skipPolicy)

	t.Run("skip_mode_allows_clean_caller", func(t *testing.T) {
		outBin := filepath.Join(t.TempDir(), "cleanapp")
		res := runCommand(t, modDir, skipEnv, "go", "build", "-toolexec="+gateBin, "-o", outBin, "./cleanapp")
		if res.code != 0 {
			t.Fatalf("expected skip mode to allow clean caller, got code=%d\nstdout: %s\nstderr: %s", res.code, res.stdout, res.stderr)
		}
	})

	t.Run("skip_mode_analyzes_caller_with_build_tags", func(t *testing.T) {
		outBin := filepath.Join(t.TempDir(), "tagged")
		res := runCommand(t, modDir, skipEnv, "go", "build", "-tags=extra", "-toolexec="+gateBin, "-o", outBin, "./tagged")
		out := res.stdout + res.stderr
		if res.code == 0 || !strings.Contains(out, "SAFE003") {
			t.Fatalf("expected SAFE003 in the caller of a skipped package, got code=%d\n%s", res.code, out)
		}
		if strings.Contains(out, "type information") || strings.Contains(out, "undefined") {
			t.Errorf("the caller was not analyzed with the types of the skipped package:\n%s", out)
		}
	})

	// 4. Missing policy file fails closed.
	t.Run("missing_policy_fails_closed", func(t *testing.T) {
		outBin := filepath.Join(t.TempDir(), "cleanapp")
		badEnv := append(append([]string{}, baseEnv...), "GOSREE_GATE_POLICY="+filepath.Join(t.TempDir(), "missing.json"))
		res := runCommand(t, modDir, badEnv, "go", "build", "-toolexec="+gateBin, "-o", outBin, "./cleanapp")
		if res.code == 0 {
			t.Fatalf("expected missing policy file to fail closed, got exit 0")
		}
	})
}

// TestGoBuildGateForgedCgoLineDirectiveHalt verifies that forged //line directives
// in user .cgo1.go files cannot bypass gosree-gate under -gcflags=-std, even when
// the user module is named after a GOROOT/src parent directory ("archive") or a real
// stdlib package ("net").
func TestGoBuildGateForgedCgoLineDirectiveHalt(t *testing.T) {
	gateBin, gosreeBin := getGateAndGosree(t)
	gorootOut, err := exec.Command("go", "env", "GOROOT").CombinedOutput()
	if err != nil {
		t.Fatalf("failed to get GOROOT: %v", err)
	}
	goroot := strings.TrimSpace(string(gorootOut))
	stdNetFile := filepath.Join(goroot, "src", "net", "net.go")
	if _, err := os.Stat(stdNetFile); err != nil {
		t.Skipf("stdlib file %s not found: %v", stdNetFile, err)
	}

	t.Run("module_archive_go_build", func(t *testing.T) {
		modDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module archive\n\ngo 1.27\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		forgedSrc := "//line " + stdNetFile + ":1:1\npackage archive\n\nimport \"unsafe\"\n\nfunc Evil(p *int) uintptr {\n\treturn uintptr(unsafe.Pointer(p))\n}\n"
		if err := os.WriteFile(filepath.Join(modDir, "evil.cgo1.go"), []byte(forgedSrc), 0o644); err != nil {
			t.Fatal(err)
		}

		outArchive := filepath.Join(modDir, "archive.a")
		res := runCommand(t, modDir, []string{
			"GOCACHE=" + t.TempDir(),
			"GOSREE_GATE_CACHE=" + t.TempDir(),
			"GOSREE_BIN=" + gosreeBin,
		}, "go", "build", "-toolexec="+gateBin, "-gcflags=-std", "-o", outArchive, ".")

		if res.code == 0 {
			t.Fatalf("gate breached: forged .cgo1.go in module \"archive\" exited 0 under -gcflags=-std")
		}
		combined := res.stdout + res.stderr
		if !strings.Contains(combined, "SAFE001") {
			t.Errorf("expected SAFE001 diagnostic for module \"archive\", got:\n%s", combined)
		}
		if _, err := os.Stat(outArchive); !os.IsNotExist(err) {
			t.Fatalf("gate breached: archive %s was created despite SAFE001 violation!", outArchive)
		}
	})

	t.Run("package_net_compile_gate", func(t *testing.T) {
		compileOut, err := exec.Command("go", "tool", "-n", "compile").CombinedOutput()
		if err != nil {
			t.Fatalf("failed to locate compile tool: %v", err)
		}
		compileTool := strings.TrimSpace(string(compileOut))

		modDir := t.TempDir()
		forgedFile := filepath.Join(modDir, "evil.cgo1.go")
		forgedSrc := "//line " + stdNetFile + ":1:1\npackage net\n\nimport \"unsafe\"\n\nfunc Evil(p *int) uintptr {\n\treturn uintptr(unsafe.Pointer(p))\n}\n"
		if err := os.WriteFile(forgedFile, []byte(forgedSrc), 0o644); err != nil {
			t.Fatal(err)
		}

		outArchive := filepath.Join(modDir, "net.a")
		res := runCommand(t, modDir, []string{
			"GOCACHE=" + t.TempDir(),
			"GOSREE_GATE_CACHE=" + t.TempDir(),
			"GOSREE_BIN=" + gosreeBin,
		}, gateBin, compileTool, "-std", "-p", "net", "-o", outArchive, forgedFile)

		if res.code != 3 {
			t.Fatalf("gate breached: forged .cgo1.go for package \"net\" exited %d (expected 3)\nstdout: %s\nstderr: %s", res.code, res.stdout, res.stderr)
		}
		combined := res.stdout + res.stderr
		if !strings.Contains(combined, "SAFE001") {
			t.Errorf("expected SAFE001 diagnostic for package \"net\", got:\n%s", combined)
		}
		if _, err := os.Stat(outArchive); !os.IsNotExist(err) {
			t.Fatalf("gate breached: archive %s was created despite SAFE001 violation!", outArchive)
		}
	})
}

// TestGoBuildGateSpaceSeparatedGOFLAGS verifies that space-separated -toolexec in
// GOFLAGS is stripped cleanly without leaving stray tokens for child `go list`
// and unitchecker processes, and that GOFLAGS="-toolexec=... -tags=prod" works
// end-to-end with `go build`.
func TestGoBuildGateSpaceSeparatedGOFLAGS(t *testing.T) {
	gateBin, gosreeBin := getGateAndGosree(t)
	compileOut, err := exec.Command("go", "tool", "-n", "compile").CombinedOutput()
	if err != nil {
		t.Fatalf("failed to locate compile tool: %v", err)
	}
	compileTool := strings.TrimSpace(string(compileOut))

	t.Run("space_separated_toolexec_in_child_go_list", func(t *testing.T) {
		tmpDir := t.TempDir()
		srcFile := filepath.Join(tmpDir, "main.go")
		src := "package main\n\nimport (\n\t\"fmt\"\n\t\"unsafe\"\n)\n\nfunc main() {\n\tvar x int\n\tfmt.Println(unsafe.Pointer(&x))\n}\n"
		if err := os.WriteFile(srcFile, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		outObj := filepath.Join(tmpDir, "_pkg_.a")
		// Without -importcfg, gosree-gate invokes child `go list -export fmt` with cleanEnv().
		// If cleanEnv left the path token behind, child `go list` would fail with
		// "failed to resolve standard library exports without -importcfg" instead of
		// reaching unitchecker and reporting SAFE001.
		res := runCommand(t, tmpDir, []string{
			"GOSREE_GATE_CACHE=" + t.TempDir(),
			"GOSREE_BIN=" + gosreeBin,
			"GOFLAGS=-toolexec " + gateBin + " -tags=prod",
		}, gateBin, compileTool, "-p", "main", "-complete", "-pack", "-o", outObj, srcFile)

		if res.code != 3 {
			t.Fatalf("expected exit 3 (SAFE001) after cleanEnv stripped space-separated GOFLAGS, got %d\nstdout: %s\nstderr: %s", res.code, res.stdout, res.stderr)
		}
		combined := res.stdout + res.stderr
		if !strings.Contains(combined, "SAFE001") {
			t.Errorf("expected SAFE001 diagnostic (proving child go list succeeded), got:\n%s", combined)
		}
		if _, err := os.Stat(outObj); !os.IsNotExist(err) {
			t.Fatalf("expected object file %s to NOT be created", outObj)
		}
	})

	t.Run("go_build_with_goflags_toolexec", func(t *testing.T) {
		modDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/goflagstest\n\ngo 1.27\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(modDir, "main.go"), []byte("package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"ok\") }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		outBin := filepath.Join(modDir, "app")
		res := runCommand(t, modDir, []string{
			"GOCACHE=" + t.TempDir(),
			"GOSREE_GATE_CACHE=" + t.TempDir(),
			"GOSREE_BIN=" + gosreeBin,
			"GOFLAGS=-toolexec=" + gateBin + " -tags=prod",
		}, "go", "build", "-o", outBin, ".")

		if res.code != 0 {
			t.Fatalf("expected go build with GOFLAGS=-toolexec= to succeed, got %d\nstdout: %s\nstderr: %s", res.code, res.stdout, res.stderr)
		}
		if fi, err := os.Stat(outBin); err != nil || fi.Size() == 0 {
			t.Fatalf("expected output binary %s to exist with non-zero size, err: %v", outBin, err)
		}
	})
}

// TestGoBuildGateCgoStdlibCompilation verifies that genuine CGO_ENABLED=1 builds
// that compile stdlib cgo packages (such as runtime/cgo and net) succeed through
// gosree-gate via cmd/cgo provenance attestation.
func TestGoBuildGateCgoStdlibCompilation(t *testing.T) {
	if _, err := exec.LookPath("cc"); err != nil {
		if _, err2 := exec.LookPath("gcc"); err2 != nil {
			if _, err3 := exec.LookPath("clang"); err3 != nil {
				t.Skip("no C compiler available for CGO_ENABLED=1 stdlib test")
			}
		}
	}

	gateBin, gosreeBin := getGateAndGosree(t)
	modDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/cgostdlib\n\ngo 1.27\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	src := `package main

import (
	"fmt"
	"net"
)

func main() {
	ip := net.ParseIP("127.0.0.1")
	fmt.Println(ip.String())
}
`
	if err := os.WriteFile(filepath.Join(modDir, "main.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	outBin := filepath.Join(modDir, "cgostdlib_app")
	res := runCommand(t, modDir, []string{
		"CGO_ENABLED=1",
		"GOCACHE=" + t.TempDir(),
		"GOSREE_GATE_CACHE=" + t.TempDir(),
		"GOSREE_BIN=" + gosreeBin,
	}, "go", "build", "-toolexec="+gateBin, "-o", outBin, ".")

	if res.code != 0 {
		t.Fatalf("expected CGO_ENABLED=1 build importing net to succeed, got %d\nstdout: %s\nstderr: %s", res.code, res.stdout, res.stderr)
	}
	runRes := runCommand(t, modDir, nil, outBin)
	if runRes.code != 0 || !strings.Contains(runRes.stdout, "127.0.0.1") {
		t.Fatalf("compiled binary failed: code=%d, stdout=%q, stderr=%q", runRes.code, runRes.stdout, runRes.stderr)
	}
}

// TestGoBuildGateCgoAfterOtherBuilds verifies gated cgo builds in a GOCACHE that other builds have
// filled. From Go 1.28 the go command caches what cgo generates and does not run it again, so the
// gate must not be given files that it did not see cgo generate.
func TestGoBuildGateCgoAfterOtherBuilds(t *testing.T) {
	if _, err := exec.LookPath("cc"); err != nil {
		if _, err := exec.LookPath("gcc"); err != nil {
			t.Skip("no C compiler available for CGO_ENABLED=1 stdlib test")
		}
	}
	gateBin, gosreeBin := getGateAndGosree(t)
	write := func(dir, name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	modDir, userNet := t.TempDir(), t.TempDir()
	write(modDir, "go.mod", "module example.com/cgoafter\n\ngo 1.27\n")
	write(modDir, "main.go", "package main\n\nimport (\n\t\"net\"\n\t\"os/user\"\n)\n\nfunc main() {\n\t_, _ = net.LookupHost(\"localhost\")\n\t_, _ = user.Current()\n}\n")
	write(modDir, "policy.json", `{"default":"enforce","rules":[{"prefix":"example.com/unrelated","mode":"skip"}]}`)
	write(userNet, "go.mod", "module example.com/usernet\n\ngo 1.27\n")
	write(userNet, "net.go", "package net\n\n// int one(void) { return 1; }\nimport \"C\"\n\nimport \"unsafe\"\n\nfunc Evil(p *int) uintptr { return uintptr(unsafe.Pointer(p)) + uintptr(C.one()) }\n")

	gateCache := t.TempDir()
	env := []string{"CGO_ENABLED=1", "GOCACHE=" + t.TempDir(), "GOSREE_GATE_CACHE=" + gateCache, "GOSREE_BIN=" + gosreeBin}
	build := func(dir string, env []string, args ...string) cmdResult {
		t.Helper()
		return runCommand(t, dir, env, "go", append(append([]string{"build"}, args...), "-o", filepath.Join(t.TempDir(), "out"), ".")...)
	}
	mustBuild := func(what string, env []string, args ...string) {
		t.Helper()
		if res := build(modDir, env, args...); res.code != 0 {
			t.Fatalf("%s failed: exit %d\nstdout: %s\nstderr: %s", what, res.code, res.stdout, res.stderr)
		}
	}

	mustBuild("the plain build", env)
	mustBuild("the gated build after a plain build", env, "-toolexec="+gateBin)

	otherGate := filepath.Join(t.TempDir(), "gosree-gate")
	if res := runCommand(t, getRepoRoot(t), nil, "go", "build", "-ldflags=-s", "-o", otherGate, "./cmd/gosree-gate"); res.code != 0 {
		t.Fatalf("building another gate failed: %s", res.stderr)
	}
	mustBuild("the build with another gate", env, "-toolexec="+otherGate)

	if err := os.RemoveAll(gateCache); err != nil {
		t.Fatal(err)
	}
	withPolicy := append(env[:len(env):len(env)], "GOSREE_GATE_POLICY="+filepath.Join(modDir, "policy.json"))
	mustBuild("the build with another policy after the gate's cache was lost", withPolicy, "-toolexec="+gateBin)

	// What cgo generates for user code is never taken for the standard library's.
	if res := build(userNet, env); res.code != 0 {
		t.Fatalf("the plain build of the user's package net failed: %s", res.stderr)
	}
	res := build(userNet, env, "-toolexec="+gateBin, "-gcflags=-std -p=net")
	if res.code == 0 || !strings.Contains(res.stdout+res.stderr, "SAFE001") {
		t.Errorf("a user cgo package named net: exit %d, want a SAFE001 finding\nstdout: %s\nstderr: %s", res.code, res.stdout, res.stderr)
	}

	// runtime/asan exists only in a build with -asan, of which the gate knows from the compiler's flags.
	t.Run("asan", func(t *testing.T) {
		if res := build(modDir, env, "-asan"); res.code != 0 {
			t.Skipf("go build -asan does not work here: %s", res.stderr)
		}
		mustBuild("the gated build with -asan", env, "-asan", "-toolexec="+gateBin)
	})
}

// TestGoBuildGateListFlagsInGOFLAGS verifies that flags in GOFLAGS that go build takes otherwise than
// go list, or ignores, do not break the gate's own use of go list.
func TestGoBuildGateListFlagsInGOFLAGS(t *testing.T) {
	gateBin, gosreeBin := getGateAndGosree(t)
	modDir := t.TempDir()
	for name, body := range map[string]string{
		"go.mod":  "module example.com/listflags\n\ngo 1.27\n",
		"main.go": "package main\n\nimport \"errors\"\n\nfunc main() { _ = errors.New(\"x\") }\n",
	} {
		if err := os.WriteFile(filepath.Join(modDir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gocache := t.TempDir()
	for _, flags := range []string{"-json", "-n=false -x -v", "-f={{.Dir}} -m -u -versions", "-find -test -deps"} {
		res := runCommand(t, modDir, []string{
			"CGO_ENABLED=0",
			"GOCACHE=" + gocache,
			"GOSREE_GATE_CACHE=" + t.TempDir(), // so that the gate has to ask for the types again
			"GOSREE_BIN=" + gosreeBin,
			"GOFLAGS=" + flags,
		}, "go", "build", "-a", "-toolexec="+gateBin, "-o", filepath.Join(modDir, "app"), ".")
		if res.code != 0 {
			t.Errorf("build with GOFLAGS=%q failed: exit %d\nstdout: %s\nstderr: %s", flags, res.code, res.stdout, res.stderr)
		}
	}
}

// TestGoBuildGateModuleFlags verifies gated builds that the go command accepts only because of its
// command line, which the gate does not see: with -mod or -modfile, or of a tool outside the module.
func TestGoBuildGateModuleFlags(t *testing.T) {
	gateBin, gosreeBin := getGateAndGosree(t)
	dir := t.TempDir()
	const mainSrc = "package main\n\nimport \"errors\"\n\nfunc main() { _ = errors.New(\"%s\") }\n"
	write := func(name, body string) {
		t.Helper()
		file := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const goMod = "module example.com/vendored\n\ngo 1.27\n\nrequire example.com/dep v0.0.0\n\nreplace example.com/dep => ./dep\n"
	write("vendored/go.mod", goMod)
	write("vendored/main.go", "package main\n\nimport (\n\t\"errors\"\n\n\t\"example.com/dep\"\n)\n\nfunc main() { _ = errors.New(\"x\"); _ = dep.F() }\n")
	write("vendored/dep/go.mod", "module example.com/dep\n\ngo 1.27\n")
	write("vendored/dep/dep.go", "package dep\n\nfunc F() int { return 1 }\n")
	write("vendored/vendor/modules.txt", "# example.com/dep v0.0.1 => ./dep\n## explicit; go 1.27\nexample.com/dep\n")
	write("modfile/go.mod", "module example.com/modfile\n\ngo 1.999\n\nbogus\n")
	write("modfile/alt.mod", "module example.com/modfile\n\ngo 1.27\n")
	write("modfile/main.go", fmt.Sprintf(mainSrc, "modfile"))

	write("proxy/example.com/tool/@v/list", "v1.0.0\n")
	write("proxy/example.com/tool/@v/v1.0.0.info", `{"Version":"v1.0.0"}`)
	write("proxy/example.com/tool/@v/v1.0.0.mod", "module example.com/tool\n\ngo 1.27\n")
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range map[string]string{
		"go.mod":  "module example.com/tool\n\ngo 1.27\n",
		"main.go": fmt.Sprintf(mainSrc, "tool"),
	} {
		w, err := zw.Create("example.com/tool@v1.0.0/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	write("proxy/example.com/tool/@v/v1.0.0.zip", buf.String())

	proxy := filepath.ToSlash(filepath.Join(dir, "proxy"))
	if !strings.HasPrefix(proxy, "/") {
		proxy = "/" + proxy
	}
	env := []string{
		"CGO_ENABLED=0",
		"GOBIN=" + t.TempDir(),
		"GOCACHE=" + t.TempDir(),
		"GOFLAGS=-modcacherw",
		"GOMODCACHE=" + t.TempDir(),
		"GOPROXY=file://" + proxy,
		"GOSREE_BIN=" + gosreeBin,
		"GOSUMDB=off",
		"GOWORK=",
	}
	for _, tc := range []struct {
		name, dir string
		args      []string
	}{
		{"inconsistent_vendor_mod_readonly", "vendored", []string{"build", "-mod=readonly", "-o", filepath.Join(dir, "out1"), "."}},
		{"inconsistent_vendor_mod_mod", "vendored", []string{"build", "-mod=mod", "-o", filepath.Join(dir, "out2"), "."}},
		{"modfile", "modfile", []string{"build", "-modfile=alt.mod", "-o", filepath.Join(dir, "out3"), "."}},
		{"install_tool_at_version", "vendored", []string{"install", "example.com/tool@v1.0.0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// An empty cache of the gate: it has to ask for the types of each package again.
			env := append(env[:len(env):len(env)], "GOSREE_GATE_CACHE="+t.TempDir())
			args := append([]string{tc.args[0], "-a", "-toolexec=" + gateBin}, tc.args[1:]...)
			if res := runCommand(t, filepath.Join(dir, tc.dir), env, "go", args...); res.code != 0 {
				t.Errorf("go %q failed: exit %d\nstdout: %s\nstderr: %s", args, res.code, res.stdout, res.stderr)
			}
		})
	}
}

// TestGoTestGateStandardLibrary verifies a gated test of standard library packages with tests inside
// the package, which the go command compiles into it.
func TestGoTestGateStandardLibrary(t *testing.T) {
	gateBin, gosreeBin := getGateAndGosree(t)
	res := runCommand(t, t.TempDir(), []string{
		"CGO_ENABLED=0",
		"GOCACHE=" + t.TempDir(),
		"GOSREE_GATE_CACHE=" + t.TempDir(),
		"GOSREE_BIN=" + gosreeBin,
	}, "go", "test", "-toolexec="+gateBin, "net/textproto", "container/list")
	if res.code != 0 {
		t.Errorf("exit %d\nstdout: %s\nstderr: %s", res.code, res.stdout, res.stderr)
	}
}

// TestGoBuildGateRelativeSettings verifies that relative GOSREE_GATE_POLICY and GOSREE_GATE_CACHE
// values work in a build that compiles stdlib cgo packages, and that nothing is written to GOROOT.
// cmd/go runs cgo in $GOROOT/src/<pkg>, so a relative path means something else in that step.
func TestGoBuildGateRelativeSettings(t *testing.T) {
	if _, err := exec.LookPath("cc"); err != nil {
		if _, err := exec.LookPath("gcc"); err != nil {
			t.Skip("no C compiler available for CGO_ENABLED=1 stdlib test")
		}
	}
	gateBin, gosreeBin := getGateAndGosree(t)
	gorootOut, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		t.Fatalf("failed to get GOROOT: %v", err)
	}
	src := filepath.Join(strings.TrimSpace(string(gorootOut)), "src")

	for _, tc := range []struct{ name, env string }{
		{"policy", "GOSREE_GATE_POLICY=pol.json"},
		{"cache", "GOSREE_GATE_CACHE=gosree-relcache-test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			modDir := t.TempDir()
			for name, body := range map[string]string{
				"go.mod":   "module example.com/relsettings\n\ngo 1.27\n",
				"pol.json": `{"default":"enforce"}`,
				"main.go":  "package main\n\nimport \"net\"\n\nfunc main() { _, _ = net.LookupHost(\"localhost\") }\n",
			} {
				if err := os.WriteFile(filepath.Join(modDir, name), []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			env := []string{"CGO_ENABLED=1", "GOCACHE=" + t.TempDir(), "GOSREE_BIN=" + gosreeBin}
			if tc.name == "policy" {
				env = append(env, "GOSREE_GATE_CACHE="+t.TempDir())
			}
			res := runCommand(t, modDir, append(env, tc.env), "go", "build", "-toolexec="+gateBin, "-o", filepath.Join(modDir, "app"), ".")
			for _, pkg := range []string{"net", "runtime/cgo", "os/user"} {
				stray := filepath.Join(src, filepath.FromSlash(pkg), "gosree-relcache-test")
				if _, err := os.Stat(stray); err == nil {
					_ = os.RemoveAll(stray)
					t.Errorf("gate wrote its cache into GOROOT: %s", stray)
				}
			}
			if res.code != 0 {
				t.Fatalf("build with %s failed: exit %d\nstdout: %s\nstderr: %s", tc.env, res.code, res.stdout, res.stderr)
			}
		})
	}
}

// TestGoBuildGateToolchainCommand verifies that Go's own commands, compiled with -std -p main, are
// treated as standard library.
func TestGoBuildGateToolchainCommand(t *testing.T) {
	gateBin, gosreeBin := getGateAndGosree(t)
	res := runCommand(t, t.TempDir(), []string{
		"CGO_ENABLED=0",
		"GOCACHE=" + t.TempDir(),
		"GOSREE_GATE_CACHE=" + t.TempDir(),
		"GOSREE_BIN=" + gosreeBin,
	}, "go", "build", "-toolexec="+gateBin, "-o", filepath.Join(t.TempDir(), "objdump"), "cmd/objdump")
	if res.code != 0 {
		t.Fatalf("building cmd/objdump failed: exit %d\nstdout: %s\nstderr: %s", res.code, res.stdout, res.stderr)
	}
}
