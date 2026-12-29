package ci_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestBenchCompare runs bench-compare.sh with benchmarks that only write down that they ran, and with a go command
// that answers for benchgate.
func TestBenchCompare(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	script, err := filepath.Abs("bench-compare.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name   string
		over   string // the calls of benchgate that find a regression; each comparison makes two
		broken bool   // a benchmark fails
		exit   int
		rounds int
		again  bool
	}{
		{name: "within the limit", rounds: 8},
		{name: "a slow spell", over: "1", rounds: 16, again: true},
		{name: "a slow spell in the Rust benchmarks", over: "2", rounds: 16, again: true},
		{name: "a regression", over: "1 3", exit: 1, rounds: 16, again: true},
		{name: "a regression in the Rust benchmarks", over: "2 4", exit: 1, rounds: 16, again: true},
		{name: "a benchmark that fails", broken: true, exit: 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			base, built, head := filepath.Join(dir, "base"), filepath.Join(dir, "built"), filepath.Join(dir, "head")
			bin, results := filepath.Join(dir, "bin"), filepath.Join(dir, "results")
			for _, root := range []string{base, head} {
				for _, pkg := range []string{"internal/gusseterr", "passes/errcheck", "cap"} {
					writeFile(t, filepath.Join(root, pkg, "x.go"), "package x\n")
				}
			}
			program := func(path, body string) {
				writeFile(t, path, "#!/usr/bin/env bash\n"+body+"\n")
				if err := os.Chmod(path, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for _, tag := range []string{"old", "new"} {
				for _, name := range []string{"gusseterr.test", "errcheck.test", "cap.test", "solver.bench"} {
					body := fmt.Sprintf("echo %s-%s; echo %s >> '%s/order-%s'", tag, name, tag, dir, name)
					if c.broken && tag == "new" && name == "cap.test" {
						body = "exit 3"
					}
					program(filepath.Join(built, tag+"-"+name), body)
				}
			}
			program(filepath.Join(bin, "benchstat"), "echo compared")
			program(filepath.Join(bin, "go"), fmt.Sprintf(
				"echo \"$@\" >> '%[1]s/gate'; n=$(wc -l < '%[1]s/gate'); case ' %[2]s ' in *\" $((n)) \"*) exit 1;; esac", dir, c.over))

			cmd := exec.Command(bash, script, base, built, results)
			cmd.Dir = head
			cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			if got := cmd.ProcessState.ExitCode(); got != c.exit {
				t.Fatalf("exit %d, want %d: %v\n%s", got, c.exit, err, out)
			}
			if got := strings.Contains(string(out), "Benchmarks measured again"); got != c.again {
				t.Errorf("measured again: %v, want %v\n%s", got, c.again, out)
			}
			if c.broken {
				return
			}
			order := strings.Fields(readFile(t, filepath.Join(dir, "order-solver.bench")))
			if len(order) != 2*c.rounds {
				t.Fatalf("%d runs, want %d", len(order), 2*c.rounds)
			}
			oldFirst := 0
			for i := 0; i < len(order); i += 2 {
				if order[i] == order[i+1] {
					t.Errorf("round %d measures only %s", i/2, order[i])
				}
				if order[i] == "old" {
					oldFirst++
				}
			}
			if oldFirst != c.rounds/2 {
				t.Errorf("the base goes first in %d of %d rounds, want half", oldFirst, c.rounds)
			}
			gate := strings.Split(strings.TrimSpace(readFile(t, filepath.Join(dir, "gate"))), "\n")
			if want := c.rounds / 4; len(gate) != want {
				t.Errorf("benchgate ran %d times, want %d", len(gate), want)
			}
			for i, args := range gate {
				if !strings.Contains(args, "-metric sec/op=10 ") {
					t.Errorf("run %d of benchgate has another limit: %s", i+1, args)
				}
				set := "first"
				if i >= 2 {
					set = "second"
				}
				if !strings.Contains(args, filepath.Join(results, set)+"/") {
					t.Errorf("run %d of benchgate does not read the %s measurement: %s", i+1, set, args)
				}
				switch {
				case strings.HasSuffix(args, "/delta.csv"):
					if !strings.Contains(args, "-metric allocs/op=10 ") {
						t.Errorf("run %d of benchgate (delta.csv) missing -metric allocs/op=10: %s", i+1, args)
					}
				case strings.HasSuffix(args, "/delta-rust.csv"):
					if strings.Contains(args, "allocs/op") {
						t.Errorf("run %d of benchgate (delta-rust.csv) must omit allocs/op: %s", i+1, args)
					}
				default:
					t.Errorf("run %d of benchgate reads unexpected csv: %s", i+1, args)
				}
			}
			if new := readFile(t, filepath.Join(results, "first", "new.txt")); strings.Contains(new, "old-") || strings.Count(new, "new-cap.test") != 8 {
				t.Errorf("the first measurement of this revision is wrong:\n%s", new)
			}
		})
	}
}

// parseAllocationGateCaps extracts -max Name=Limit entries from the
// "go run ./tools/ci/benchgate allocs" command in a CI workflow file.
func parseAllocationGateCaps(t *testing.T, workflow string) map[string]int {
	t.Helper()
	lines := strings.Split(workflow, "\n")
	start := -1
	for i, line := range lines {
		if strings.Contains(line, "benchgate allocs") {
			start = i
			break
		}
	}
	if start == -1 {
		t.Fatal("benchgate allocs invocation not found in workflow")
	}
	var cmdLines []string
	for i := start; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		cont := strings.HasSuffix(trimmed, `\`)
		cmdLines = append(cmdLines, strings.TrimSpace(strings.TrimSuffix(trimmed, `\`)))
		if !cont {
			break
		}
	}
	tokens := strings.Fields(strings.Join(cmdLines, " "))
	caps := make(map[string]int)
	for i := 0; i < len(tokens); i++ {
		if tokens[i] != "-max" {
			continue
		}
		if i+1 >= len(tokens) {
			t.Fatalf("dangling -max flag in benchgate allocs command: %v", tokens)
		}
		i++
		spec := tokens[i]
		eq := strings.LastIndex(spec, "=")
		if eq <= 0 || eq == len(spec)-1 {
			t.Fatalf("malformed -max spec %q in workflow", spec)
		}
		name := spec[:eq]
		limit, err := strconv.Atoi(spec[eq+1:])
		if err != nil {
			t.Fatalf("invalid -max limit in %q: %v", spec, err)
		}
		caps[name] = limit
	}
	return caps
}

func TestAllocationGateCapsInCIWorkflow(t *testing.T) {
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	wf := readFile(t, filepath.Join(repo, ".github/workflows/ci.yml"))
	caps := parseAllocationGateCaps(t, wf)

	// Tightened post-CallBytes ceilings for RustGusset benchmarks.
	wantCeilings := map[string]int{
		"SolveFrameFile/SolveFrame/RustGusset":                   2,
		"SolveFrameFile/EndToEndSolve/RustGusset":                10,
		"SolveFrameFile/ParallelSolveFrame/RustGusset":           2,
		"SolvePackageAB/TinyPkg_1Func/SolveFrame/RustGusset":     2,
		"SolvePackageAB/LargePkg_200Funcs/SolveFrame/RustGusset": 2,
		"SafeErrAnalyzer/LargePkg_200Funcs/SolveOnly/RustGusset": 6,
		"SafeErrRealCorpusAB/SolveOnly/RustGusset":               80,
	}
	for name, ceiling := range wantCeilings {
		got, ok := caps[name]
		if !ok {
			t.Errorf("Allocation gate missing -max cap for %s", name)
			continue
		}
		if got > ceiling {
			t.Errorf("Allocation gate cap for %s is %d, exceeds tightened ceiling %d", name, got, ceiling)
		}
	}
}
