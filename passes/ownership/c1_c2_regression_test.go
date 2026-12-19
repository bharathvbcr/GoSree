package ownership_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

// TestC1C2OwnershipRegression guards against the C1 and C2 soundness regressions that caused the
// revert of ownership v5 (commit c6d8dad), and ensures //gosree:autosync never bypasses SAFE003
// loop-alias or channel-escape analysis.
func TestC1C2OwnershipRegression(t *testing.T) {
	dir := t.TempDir()
	pkgDir := filepath.Join(dir, "src", "c1c2")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	src := `package c1c2

import "sync"

type item struct {
	ID int
}

//gosree:autosync
type safeHolder struct {
	mu sync.Mutex
	n  int
}

func (h *safeHolder) inc() {
	h.mu.Lock()
	h.n++
	h.mu.Unlock()
}

// C1: loop-spawned goroutine via per-iteration alias (go statement).
func c1LoopAliasGo() {
	items := make([]item, 4)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		it := &items[0] // want "SAFE003"
		wg.Add(1)
		go func() {
			defer wg.Done()
			it.ID++
		}()
	}
	wg.Wait()
}

// C1b: loop-spawned goroutine via per-iteration alias (wg.Go) alongside an autosync type.
func c1LoopAliasWGGo(h *safeHolder) {
	j := &item{}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		k := j // want "SAFE003"
		ip := &j.ID
		wg.Go(func() {
			h.inc()
			k.ID++
			*ip = i
		})
	}
	wg.Wait()
}

// C2: channel hand-off to a writer goroutine before join.
func c2ChanHandoffBeforeJoin(h *safeHolder) {
	data := &item{ID: 1}
	ch := make(chan *item, 1)
	done := make(chan struct{})
	go func() {
		x := <-ch
		x.ID = 2
		h.inc()
		close(done)
	}()
	ch <- data
	_ = data.ID // want "SAFE003"
	<-done
}
`
	if err := os.WriteFile(filepath.Join(pkgDir, "c1c2.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	analysistest.Run(t, dir, ownership.Analyzer, "c1c2")
}

// TestC1C2CLIExitCode3 verifies that the gosree CLI reports both C1 and C2 race probes with exit
// code 3.
func TestC1C2CLIExitCode3(t *testing.T) {
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "gosree")

	build := exec.Command("go", "build", "-o", bin, "github.com/bharathvbcr/gosree/cmd/gosree")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build cmd/gosree failed: %v\n%s", err, out)
	}

	probes := map[string]string{
		"c1": `package c1

import "sync"

type item struct{ ID int }

func ProbeC1() {
	items := make([]item, 4)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		it := &items[0]
		wg.Add(1)
		go func() {
			defer wg.Done()
			it.ID++
		}()
	}
	wg.Wait()
}
`,
		"c2": `package c2

type item struct{ ID int }

func ProbeC2() {
	data := &item{ID: 1}
	ch := make(chan *item, 1)
	done := make(chan struct{})
	go func() {
		x := <-ch
		x.ID = 2
		close(done)
	}()
	ch <- data
	_ = data.ID
	<-done
}
`,
	}

	for name, src := range probes {
		t.Run(name, func(t *testing.T) {
			modDir := filepath.Join(tmp, "mod_"+name)
			if err := os.MkdirAll(modDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/"+name+"\n\ngo 1.27\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(modDir, name+".go"), []byte(src), 0o644); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(bin, "./...")
			cmd.Dir = modDir
			out, err := cmd.CombinedOutput()
			exitErr, ok := err.(*exec.ExitError)
			if !ok {
				t.Fatalf("expected exit code 3 for %s, got err=%v\noutput:\n%s", name, err, out)
			}
			if exitErr.ExitCode() != 3 {
				t.Fatalf("expected exit code 3 for %s, got %d\noutput:\n%s", name, exitErr.ExitCode(), out)
			}
			if !strings.Contains(string(out), "SAFE003") {
				t.Fatalf("expected SAFE003 in output for %s, got:\n%s", name, out)
			}
		})
	}
}
