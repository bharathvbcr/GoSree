package main_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func buildBin(t *testing.T, pkg, name string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), name)
	cmd := exec.Command("go", "build", "-o", bin, pkg)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go build %s failed: %v\n%s", pkg, err, out)
	}
	return bin
}

// TestVetToolSixBugProbeAndForkJoin verifies end-to-end `go vet -vettool`
// integration for both the combined multichecker (`cmd/gosree-vet`) and the
// standalone unitchecker binaries (`passes/concurrentcontracts/cmd/concurrentcontracts`
// and `passes/forkjoin/cmd/forkjoin`).
func TestVetToolSixBugProbeAndForkJoin(t *testing.T) {
	vetBin := buildBin(t, "github.com/bharathvbcr/gosree/cmd/gosree-vet", "gosree-vet")
	ccBin := buildBin(t, "github.com/bharathvbcr/gosree/passes/concurrentcontracts/cmd/concurrentcontracts", "concurrentcontracts")
	fjBin := buildBin(t, "github.com/bharathvbcr/gosree/passes/forkjoin/cmd/forkjoin", "forkjoin")

	modDir := t.TempDir()
	files := map[string]string{
		"go.mod": "module vetprobe\n\ngo 1.27\n",
		"probe.go": `package vetprobe

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
)

type Config struct {
	Limit int
	Table map[string]int
}

type ctxKey struct{}

var (
	liveCfg atomic.Pointer[Config]
	liveVal atomic.Value
	bufPool = sync.Pool{New: func() any { return new(bytes.Buffer) }}
)

func Bug1AtomicPtrStoreMutate() {
	c := &Config{Limit: 1}
	liveCfg.Store(c)
	c.Limit = 2
}

func Bug2PoolPutUse() []byte {
	b := bufPool.Get().(*bytes.Buffer)
	b.Reset()
	bufPool.Put(b)
	return b.Bytes()
}

func Bug3ContextWithValueMutate(ctx context.Context) context.Context {
	c := &Config{Limit: 10}
	ctx2 := context.WithValue(ctx, ctxKey{}, c)
	c.Limit = 20
	return ctx2
}

func Bug4AtomicPtrLoadWrite() {
	if c := liveCfg.Load(); c != nil {
		c.Limit = 9
	}
}

func Bug5AtomicValLoadWrite() {
	if v := liveVal.Load(); v != nil {
		v.(*Config).Limit = 3
	}
}

func Bug6SyncMapLoadWrite(m *sync.Map) {
	if v, ok := m.Load("cfg"); ok {
		v.(*Config).Table["k"] = 1
	}
}

func Bug7PreJoinAccess() int {
	x := 0
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		x = 1
		wg.Done()
	}()
	y := x
	wg.Wait()
	return y
}

func CleanStructuredJoin() int {
	x := 0
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		x = 1
		wg.Done()
	}()
	wg.Wait()
	return x
}
`,
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(modDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	runVet := func(bin string) string {
		cmd := exec.Command("go", "vet", "-vettool="+bin, "./...")
		cmd.Dir = modDir
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected diagnostics from %s, got clean exit 0", filepath.Base(bin))
		}
		return string(out)
	}

	// 1. Combined multichecker via go vet -vettool must catch all 7 bugs (6 contracts + 1 forkjoin).
	combinedOut := runVet(vetBin)
	expectedSubstrings := []string{
		"(*sync/atomic.Pointer).Store",
		"(*sync.Pool).Put",
		"context.WithValue",
		"(*sync/atomic.Pointer).Load",
		"(*sync/atomic.Value).Load",
		"(*sync.Map).Load",
		"before goroutine spawned at line",
	}
	for _, want := range expectedSubstrings {
		if !strings.Contains(combinedOut, want) {
			t.Errorf("gosree-vet output missing %q:\n%s", want, combinedOut)
		}
	}

	// 2. Standalone unitchecker binary for concurrentcontracts must catch all 6 container bugs.
	ccOut := runVet(ccBin)
	for _, want := range expectedSubstrings[:6] {
		if !strings.Contains(ccOut, want) {
			t.Errorf("concurrentcontracts unitchecker output missing %q:\n%s", want, ccOut)
		}
	}

	// 3. Standalone unitchecker binary for forkjoin must catch the pre-join bug.
	fjOut := runVet(fjBin)
	if !strings.Contains(fjOut, "before goroutine spawned at line") {
		t.Errorf("forkjoin unitchecker output missing pre-join diagnostic:\n%s", fjOut)
	}
}
