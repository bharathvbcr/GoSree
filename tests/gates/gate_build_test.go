package gates_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGoBuildGateCleanPackages(t *testing.T) {
	gateBin, gosreeBin := getGateAndGosree(t)
	repoRoot := getRepoRoot(t)

	// 1. Build clean library package (t1_valid) without -a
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

	// 2. Build clean executable main package without -a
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

	// 5. Evasion attempt: mixed compilation unit with -std, stdlib .cgo1.go, and non-GOROOT .go
	t.Run("evasion_cgo_mixed_stdlib_halt", func(t *testing.T) {
		gorootOut, err := exec.Command("go", "env", "GOROOT").CombinedOutput()
		if err != nil {
			t.Fatalf("failed to get GOROOT: %v", err)
		}
		goroot := strings.TrimSpace(string(gorootOut))
		stdNetFile := filepath.Join(goroot, "src", "net", "net.go")
		if _, err := os.Stat(stdNetFile); err != nil {
			t.Skipf("stdlib file %s not found: %v", stdNetFile, err)
		}
		compileOut, err := exec.Command("go", "tool", "-n", "compile").CombinedOutput()
		if err != nil {
			t.Fatalf("failed to locate compile: %v", err)
		}
		compileTool := strings.TrimSpace(string(compileOut))

		tmpDir := t.TempDir()
		cgo1 := filepath.Join(tmpDir, "cgo_unix.cgo1.go")
		cgo1Body := "//line " + stdNetFile + ":1:1\npackage net\n\nfunc stdHelper() {}\n"
		if err := os.WriteFile(cgo1, []byte(cgo1Body), 0o644); err != nil {
			t.Fatal(err)
		}
		evil := filepath.Join(tmpDir, "evil.go")
		evilBody := "package net\n\nimport \"unsafe\"\n\nfunc Evil(x *int) unsafe.Pointer { return unsafe.Pointer(x) }\n"
		if err := os.WriteFile(evil, []byte(evilBody), 0o644); err != nil {
			t.Fatal(err)
		}
		outObj := filepath.Join(tmpDir, "_pkg_.a")
		res := runCommand(t, tmpDir, []string{"GOSREE_GATE_IDLE_TIMEOUT=1s"},
			gateBin, compileTool, "-std", "-p", "net", "-o", outObj, cgo1, evil)
		if res.code != 3 {
			t.Fatalf("gate breached: expected exit 3 on mixed cgo stdlib + user file, got %d\nstderr: %s", res.code, res.stderr)
		}
		if !strings.Contains(res.stderr, "SAFE001") {
			t.Errorf("expected SAFE001 diagnostic on stderr, got:\n%s", res.stderr)
		}
		if _, err := os.Stat(outObj); !os.IsNotExist(err) {
			t.Fatalf("gate breached: object file %s was emitted despite SAFE001 violation", outObj)
		}
	})
}

// TestGoBuildGatePreventsUngatedCacheBypass verifies that running plain `go build ./...`
// followed by `go build -toolexec=gosree-gate ./...` WITHOUT `-a` still analyzes every
// user package and halts on safety findings.
func TestGoBuildGatePreventsUngatedCacheBypass(t *testing.T) {
	gateBin, _ := getGateAndGosree(t)
	tmpDir := t.TempDir()
	goCache := filepath.Join(tmpDir, "gocache")

	if err := os.WriteFile(filepath.Join(tmpDir, "go.mod"), []byte("module cachebypass\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	vulnCode := `package cachebypass

import "unsafe"

func Bad(x *int) unsafe.Pointer {
	return unsafe.Pointer(x)
}
`
	if err := os.WriteFile(filepath.Join(tmpDir, "bad.go"), []byte(vulnCode), 0o644); err != nil {
		t.Fatal(err)
	}

	env := []string{
		"GOCACHE=" + goCache,
		"GOSREE_GATE_IDLE_TIMEOUT=1s",
	}

	// 1. Plain ungated `go build ./...` succeeds and populates GOCACHE.
	plainRes := runCommand(t, tmpDir, env, "go", "build", "./...")
	if plainRes.code != 0 {
		t.Fatalf("expected plain go build to succeed, got %d\nstderr: %s", plainRes.code, plainRes.stderr)
	}

	// 2. Gated `go build -toolexec=... ./...` WITHOUT `-a` MUST NOT reuse the ungated cache.
	gatedRes := runCommand(t, tmpDir, env, "go", "build", "-toolexec="+gateBin, "./...")
	if gatedRes.code == 0 {
		t.Fatalf("CACHE BYPASS BREACH: gated build without -a succeeded using ungated GOCACHE!")
	}
	if !strings.Contains(gatedRes.stdout+gatedRes.stderr, "SAFE001") {
		t.Errorf("expected SAFE001 diagnostic from gated build without -a, got:\n%s\n%s", gatedRes.stdout, gatedRes.stderr)
	}
}

// TestGoBuildGateIncrementalRebuildAcrossDaemonRestart verifies that cross-package facts
// (ImmFact and FuncFact) computed during an initial build persist across daemon idle shutdown
// and are resolved accurately when an incremental build recompiles only a modified downstream package.
func TestGoBuildGateIncrementalRebuildAcrossDaemonRestart(t *testing.T) {
	gateBin, _ := getGateAndGosree(t)
	tmpDir := t.TempDir()
	goCache := filepath.Join(tmpDir, "gocache")

	if err := os.WriteFile(filepath.Join(tmpDir, "go.mod"), []byte("module incrtest\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	depDir := filepath.Join(tmpDir, "dep")
	appDir := filepath.Join(tmpDir, "app")
	if err := os.MkdirAll(depDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		t.Fatal(err)
	}

	depSrc := `package dep

//gosree:imm
type Config struct {
	name string
}

func (c *Config) Name() string {
	return c.name
}

//gosree:iso p
func Consume(p *int) {
	ch := make(chan *int, 1)
	ch <- p
}
`
	if err := os.WriteFile(filepath.Join(depDir, "dep.go"), []byte(depSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	appCleanSrc := `package app

import "incrtest/dep"

func UseClean(cfg *dep.Config) {
	done := make(chan string, 1)
	go func() {
		done <- cfg.Name()
	}()
	_ = <-done
}
`
	if err := os.WriteFile(filepath.Join(appDir, "app.go"), []byte(appCleanSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	env := []string{
		"GOCACHE=" + goCache,
		"GOSREE_GATE_IDLE_TIMEOUT=400ms",
	}

	// 1. Initial multi-package gated build without -a: compiles dep (persisting facts) and app.
	res1 := runCommand(t, tmpDir, env, "go", "build", "-toolexec="+gateBin, "./...")
	if res1.code != 0 {
		t.Fatalf("initial multi-package gated build failed: code=%d\nstdout: %s\nstderr: %s", res1.code, res1.stdout, res1.stderr)
	}

	// 2. Wait for the daemon to shut down after its 400ms idle timeout.
	time.Sleep(1200 * time.Millisecond)

	// 3. Edit ONLY app (dep remains cached in GOCACHE!) with another clean use of dep.Config.
	appClean2 := `package app

import "incrtest/dep"

func UseClean(cfg *dep.Config) {
	done := make(chan string, 1)
	go func() {
		done <- cfg.Name() + "!"
	}()
	_ = <-done
}
`
	if err := os.WriteFile(filepath.Join(appDir, "app.go"), []byte(appClean2), 0o644); err != nil {
		t.Fatal(err)
	}
	res2 := runCommand(t, tmpDir, env, "go", "build", "-toolexec="+gateBin, "./app")
	if res2.code != 0 {
		t.Fatalf("incremental rebuild after daemon restart failed (lost dep ImmFact?): code=%d\nstdout: %s\nstderr: %s", res2.code, res2.stdout, res2.stderr)
	}

	// 4. Edit app to violate dep.Consume's //gosree:iso contract (use-after-move SAFE003).
	appBad := `package app

import "incrtest/dep"

func UseBad() int {
	x := new(int)
	dep.Consume(x)
	return *x
}
`
	if err := os.WriteFile(filepath.Join(appDir, "app.go"), []byte(appBad), 0o644); err != nil {
		t.Fatal(err)
	}
	res3 := runCommand(t, tmpDir, env, "go", "build", "-toolexec="+gateBin, "./app")
	if res3.code == 0 {
		t.Fatalf("expected incremental rebuild to halt on SAFE003 using persisted dep FuncFact, got exit 0")
	}
	if !strings.Contains(res3.stdout+res3.stderr, "SAFE003") {
		t.Errorf("expected SAFE003 from persisted dep FuncFact, got:\n%s\n%s", res3.stdout, res3.stderr)
	}
}

// TestGoBuildGateThirdPartyPolicyModes verifies enforce (default), facts-only, and skip
// modes for third-party dependencies, including cross-package fact propagation in facts-only mode.
func TestGoBuildGateThirdPartyPolicyModes(t *testing.T) {
	gateBin, _ := getGateAndGosree(t)
	tmpDir := t.TempDir()
	goCache := filepath.Join(tmpDir, "gocache")

	if err := os.WriteFile(filepath.Join(tmpDir, "go.mod"), []byte("module example.com/firstparty\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tpDir := filepath.Join(tmpDir, "thirdparty", "lib")
	appDir := filepath.Join(tmpDir, "app")
	if err := os.MkdirAll(tpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Third-party package has a SAFE001 violation AND exports //gosree:iso Consume.
	tpSrc := `package lib

import "unsafe"

func RawAddr(x *int) unsafe.Pointer {
	return unsafe.Pointer(x)
}

//gosree:iso p
func Consume(p *int) {
	ch := make(chan *int, 1)
	ch <- p
}
`
	if err := os.WriteFile(filepath.Join(tpDir, "lib.go"), []byte(tpSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	appCleanSrc := `package app

import "example.com/firstparty/thirdparty/lib"

func Run() {
	x := new(int)
	lib.Consume(x)
}
`
	if err := os.WriteFile(filepath.Join(appDir, "app.go"), []byte(appCleanSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	baseEnv := []string{
		"GOCACHE=" + goCache,
		"GOSREE_GATE_IDLE_TIMEOUT=1s",
	}

	// 1. Default enforce mode halts on SAFE001 inside thirdparty/lib.
	resEnforce := runCommand(t, tmpDir, baseEnv, "go", "build", "-toolexec="+gateBin, "./app")
	if resEnforce.code == 0 {
		t.Fatalf("expected default enforce mode to halt on third-party SAFE001, got exit 0")
	}
	if !strings.Contains(resEnforce.stdout+resEnforce.stderr, "SAFE001") {
		t.Errorf("expected SAFE001 in enforce mode, got:\n%s\n%s", resEnforce.stdout, resEnforce.stderr)
	}

	// 2. facts-only mode allows thirdparty/lib to build cleanly.
	factsEnv := append(append([]string(nil), baseEnv...), "GOSREE_GATE_POLICY=example.com/firstparty/thirdparty/lib=facts-only")
	resFactsClean := runCommand(t, tmpDir, factsEnv, "go", "build", "-toolexec="+gateBin, "./app")
	if resFactsClean.code != 0 {
		t.Fatalf("expected facts-only mode to allow clean consumer, got %d\nstdout: %s\nstderr: %s", resFactsClean.code, resFactsClean.stdout, resFactsClean.stderr)
	}

	// 3. facts-only mode still supplies cross-package FuncFact (Iso) to catch SAFE003 in first-party app!
	appUseAfterMove := `package app

import "example.com/firstparty/thirdparty/lib"

func Run() int {
	x := new(int)
	lib.Consume(x)
	return *x
}
`
	if err := os.WriteFile(filepath.Join(appDir, "app.go"), []byte(appUseAfterMove), 0o644); err != nil {
		t.Fatal(err)
	}
	resFactsCatch := runCommand(t, tmpDir, factsEnv, "go", "build", "-toolexec="+gateBin, "./app")
	if resFactsCatch.code == 0 {
		t.Fatalf("expected facts-only dependency to still supply FuncFact and halt consumer with SAFE003, got exit 0")
	}
	if !strings.Contains(resFactsCatch.stdout+resFactsCatch.stderr, "SAFE003") {
		t.Errorf("expected SAFE003 in consumer under facts-only policy, got:\n%s\n%s", resFactsCatch.stdout, resFactsCatch.stderr)
	}

	// 4. skip mode skips thirdparty/lib completely (clean app builds).
	if err := os.WriteFile(filepath.Join(appDir, "app.go"), []byte(appCleanSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	skipEnv := append(append([]string(nil), baseEnv...), "GOSREE_GATE_POLICY=example.com/firstparty/thirdparty/lib=skip")
	resSkip := runCommand(t, tmpDir, skipEnv, "go", "build", "-toolexec="+gateBin, "./app")
	if resSkip.code != 0 {
		t.Fatalf("expected skip mode to build cleanly, got %d\nstdout: %s\nstderr: %s", resSkip.code, resSkip.stdout, resSkip.stderr)
	}
}
