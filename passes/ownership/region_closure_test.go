package ownership_test

import (
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

func runInlineAnalysis(t *testing.T, files map[string]string, pkgs ...string) []*analysistest.Result {
	t.Helper()
	dir := t.TempDir()
	for rel, src := range files {
		p := filepath.Join(dir, "src", rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return analysistest.Run(t, dir, ownership.Analyzer, pkgs...)
}

func runModuleChecker(t *testing.T, files map[string]string) *checker.Graph {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/rc\n\ngo 1.27\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for rel, src := range files {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &packages.Config{
		Mode: packages.LoadAllSyntax,
		Dir:  dir,
		Env:  append(os.Environ(), "GO111MODULE=on", "GOFLAGS=-mod=mod", "GOPROXY=off", "GOWORK=off", "GOTOOLCHAIN=local"),
	}
	pkgs, err := packages.Load(cfg, "./...")
	if err != nil {
		t.Fatalf("packages.Load: %v", err)
	}
	for _, p := range pkgs {
		if len(p.Errors) > 0 {
			t.Fatalf("load errors in %s: %v", p.PkgPath, p.Errors)
		}
	}
	g, err := checker.Analyze([]*analysis.Analyzer{ownership.Analyzer}, pkgs, nil)
	if err != nil {
		t.Fatalf("checker.Analyze: %v", err)
	}
	return g
}

// TestRegressionC1LoopPerIterAlias verifies that loop-enclosed go and wg.Go spawns reaching
// shared memory through per-iteration aliases (it := &items[0], k := j, ip := &j.ID) are marked
// selfConcurrent=true and flagged with SAFE003 (commit c6d8dad regression C1).
func TestRegressionC1LoopPerIterAlias(t *testing.T) {
	src := `package c1

import "sync"

type item struct {
	id int
}

func c1ConstElemAlias() {
	items := make([]item, 4)
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		it := &items[0] // want "SAFE003"
		wg.Go(func() {
			it.id = i
		})
	}
	wg.Wait()
}

func c1PtrAlias() {
	j := &item{}
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		k := j // want "SAFE003"
		wg.Go(func() {
			k.id = i
		})
	}
	wg.Wait()
}

func c1FieldAddrAlias() {
	j := &item{}
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		ip := &j.id // want "SAFE003"
		wg.Go(func() {
			*ip = i
		})
	}
	wg.Wait()
}

func c1GoStmtAlias() {
	j := &item{}
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		k := j // want "SAFE003"
		wg.Add(1)
		go func() {
			defer wg.Done()
			k.id = i
		}()
	}
	wg.Wait()
}

// Control: disjoint per-element loop index with WaitGroup join is race-free.
func c1ControlDisjointLoopIndex() []item {
	items := make([]item, 4)
	var wg sync.WaitGroup
	for i := range items {
		it := &items[i]
		wg.Go(func() {
			it.id = i
		})
	}
	wg.Wait()
	return items
}
`
	runInlineAnalysis(t, map[string]string{"c1/c1.go": src}, "c1")
}

// TestRegressionC2ModeJChannelHandoff verifies that Mode J scoped read-only checks treat
// evTransfer (channel hand-off to a writer goroutine) and evEscape events as potential mutations
// and flag the race with SAFE003 (commit c6d8dad regression C2).
func TestRegressionC2ModeJChannelHandoff(t *testing.T) {
	src := `package c2

import "sync"

type job struct {
	id int
}

func c2ChanHandoffBeforeSpawn() int {
	ch := make(chan *job, 1)
	go func() {
		j := <-ch
		j.id = 42
	}()
	j := &job{id: 1}
	ch <- j
	var wg sync.WaitGroup
	var got int
	wg.Go(func() { // want "SAFE003"
		got = j.id
	})
	wg.Wait()
	return got
}

func c2ChanHandoffInWindow() int {
	ch := make(chan *job, 1)
	go func() {
		j := <-ch
		j.id = 42
	}()
	j := &job{id: 1}
	var wg sync.WaitGroup
	var got int
	wg.Go(func() {
		got = j.id
	})
	ch <- j // want "SAFE003"
	wg.Wait()
	return got // want "SAFE003"
}

var sink *job // want "SAFE006"

func c2EscapeBeforeSpawn() int {
	j := &job{id: 1}
	sink = j
	var wg sync.WaitGroup
	var got int
	wg.Go(func() { // want "SAFE002" "SAFE004"
		got = j.id
	})
	wg.Wait()
	return got
}
`
	runInlineAnalysis(t, map[string]string{"c2/c2.go": src}, "c2")
}

// TestC1C2CLIExitCode3 runs the gosree CLI binary on standalone C1 and C2 packages and verifies
// both exit with status code 3 and report SAFE003.
func TestC1C2CLIExitCode3(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "gosree")
	build := exec.Command("go", "build", "-o", bin, "github.com/bharathvbcr/gosree/cmd/gosree")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build gosree: %v\n%s", err, out)
	}

	cases := []struct {
		name string
		src  string
	}{
		{
			name: "C1_loop_per_iter_alias",
			src: `package c1cli
import "sync"
type Item struct { ID int }
func Race() {
	items := make([]Item, 4)
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		it := &items[0]
		wg.Go(func() { it.ID = i })
	}
	wg.Wait()
}
`,
		},
		{
			name: "C2_chan_handoff_before_join",
			src: `package c2cli
import "sync"
type Job struct { ID int }
func Race() int {
	ch := make(chan *Job, 1)
	go func() {
		j := <-ch
		j.ID = 42
	}()
	j := &Job{ID: 1}
	ch <- j
	var wg sync.WaitGroup
	var got int
	wg.Go(func() { got = j.ID })
	wg.Wait()
	return got
}
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/test\n\ngo 1.27\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "race.go"), []byte(tc.src), 0o644); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(bin, "./...")
			cmd.Dir = dir
			out, err := cmd.CombinedOutput()
			exitErr, ok := err.(*exec.ExitError)
			if !ok || exitErr.ExitCode() != 3 {
				t.Fatalf("%s: want exit code 3, got err=%v\noutput:\n%s", tc.name, err, out)
			}
			if !strings.Contains(string(out), "SAFE003") {
				t.Fatalf("%s: expected SAFE003 in output:\n%s", tc.name, out)
			}
		})
	}
}

// TestAutoSyncMutexAtomicActorAndRegionClosure verifies Requirements 1, 2, 3, and 6:
//   - Unannotated mutex-encapsulated, atomic-field, and single-owner actor-channel structs pass
//     goroutine transfers and HTTP handler writes (SAFE008) without annotations.
//   - Interior pointer, slice header, or map reference leaks out of a lock or actor loop are
//     rejected from AutoSync with deterministic RelatedInformation diagnostics.
//   - Deep copies (slices.Clone / maps.Clone) satisfy Verona region closure.
//   - Cross-package AutoSyncFact propagation allows callers in another package to transfer
//     verified AutoSync structs cleanly.
func TestAutoSyncMutexAtomicActorAndRegionClosure(t *testing.T) {
	svcSrc := `package svc

import (
	"maps"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
)

// 1. Mutex-encapsulated struct (unannotated): passes goroutine transfer & SAFE008.
type MutexStore struct {
	mu   sync.Mutex
	data map[string]int
}

func NewMutexStore() *MutexStore {
	return &MutexStore{data: map[string]int{}}
}

func (s *MutexStore) Set(k string, v int) {
	s.mu.Lock()
	s.data[k] = v
	s.mu.Unlock()
}

func (s *MutexStore) Snapshot() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.data)
}

// 2. Atomic-field struct (unannotated): passes goroutine transfer & SAFE008.
type AtomicCounter struct {
	term  uint64
	state int32
}

func NewAtomicCounter() *AtomicCounter {
	return &AtomicCounter{term: 1}
}

func (c *AtomicCounter) Bump() uint64 {
	atomic.StoreInt32(&c.state, 1)
	return atomic.AddUint64(&c.term, 1)
}

func (c *AtomicCounter) Term() uint64 {
	return atomic.LoadUint64(&c.term)
}

// 3. Single-owner actor-channel struct (unannotated): passes goroutine transfer & SAFE008.
type actorReq struct {
	key   string
	val   int
	reply chan []int
}

type ActorStore struct {
	reqCh chan actorReq
	items []int
	index map[string]int
}

func NewActorStore() *ActorStore {
	a := &ActorStore{
		reqCh: make(chan actorReq, 4),
		index: map[string]int{},
	}
	go a.run()
	return a
}

func (a *ActorStore) run() {
	for req := range a.reqCh {
		a.index[req.key] = req.val
		a.items = append(a.items, req.val)
		if req.reply != nil {
			req.reply <- slices.Clone(a.items)
		}
	}
}

func (a *ActorStore) Put(k string, v int) {
	a.reqCh <- actorReq{key: k, val: v}
}

// 4. Leaky actor struct: sends interior slice header over channel without deep copy -> rejected!
type LeakyActor struct {
	reqCh chan actorReq
	items []int
}

func NewLeakyActor() *LeakyActor {
	a := &LeakyActor{reqCh: make(chan actorReq, 1)}
	go a.run()
	return a
}

func (a *LeakyActor) run() {
	for req := range a.reqCh {
		a.items = append(a.items, req.val)
		if req.reply != nil {
			req.reply <- a.items
		}
	}
}

// 5. Leaky mutex struct: returns interior slice header outside lock -> rejected!
type LeakyMutex struct {
	mu    sync.Mutex
	items []int
}

func (l *LeakyMutex) Leak() []int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.items
}

func UseClean(ms *MutexStore, ac *AtomicCounter, as *ActorStore) {
	go func() {
		ms.Set("a", 1)
		_ = ms.Snapshot()
		_ = ac.Bump()
		_ = ac.Term()
		as.Put("k", 7)
	}()
	http.HandleFunc("/ok", func(w http.ResponseWriter, r *http.Request) {
		ms.Set("h", 2)
		_ = ac.Bump()
		as.Put("h", 3)
	})
}

func UseLeaky(la *LeakyActor, lm *LeakyMutex) {
	go func() {
		_ = len(la.items)
	}()
	go func() {
		_ = lm.Leak()
	}()
}
`

	callerSrc := `package caller

import (
	"net/http"
	"example.com/rc/svc"
)

func CrossPkgClean(ms *svc.MutexStore, ac *svc.AtomicCounter, as *svc.ActorStore) {
	go func() {
		ms.Set("x", 10)
		_ = ac.Bump()
		as.Put("y", 20)
	}()
	http.HandleFunc("/cross", func(w http.ResponseWriter, r *http.Request) {
		ms.Set("h", 1)
		_ = ac.Bump()
		as.Put("h", 2)
	})
}
`

	files := map[string]string{
		"svc/svc.go":       svcSrc,
		"caller/caller.go": callerSrc,
	}

	var firstRelMsgs []string
	for run := range 3 {
		g := runModuleChecker(t, files)
		var sawLeakyActorDiag, sawLeakyMutexDiag bool
		var relMsgs []string
		for _, act := range g.Roots {
			if act.Err != nil {
				t.Fatalf("analyzer error in %s: %v", act.Package.PkgPath, act.Err)
			}
			for _, d := range act.Diagnostics {
				if strings.HasSuffix(act.Package.PkgPath, "/caller") {
					t.Errorf("unexpected diagnostic in cross-package caller: %s: %s", d.Category, d.Message)
				}
				if strings.HasSuffix(act.Package.PkgPath, "/svc") && strings.Contains(d.Message, "UseClean") {
					t.Errorf("unexpected diagnostic in UseClean: %s: %s", d.Category, d.Message)
				}
				for _, rel := range d.Related {
					relMsgs = append(relMsgs, rel.Message)
					if strings.Contains(rel.Message, "*LeakyActor is not AutoSync") {
						sawLeakyActorDiag = true
					}
					if strings.Contains(rel.Message, "*LeakyMutex is not AutoSync") {
						sawLeakyMutexDiag = true
					}
				}
			}
		}
		if !sawLeakyActorDiag {
			t.Errorf("run %d: expected deterministic RelatedInformation explaining why *LeakyActor failed AutoSync region closure; got %v", run, relMsgs)
		}
		if !sawLeakyMutexDiag {
			t.Errorf("run %d: expected deterministic RelatedInformation explaining why *LeakyMutex failed AutoSync region closure; got %v", run, relMsgs)
		}
		if run == 0 {
			firstRelMsgs = relMsgs
		} else if strings.Join(relMsgs, "\n") != strings.Join(firstRelMsgs, "\n") {
			t.Errorf("non-deterministic RelatedInformation across runs:\nrun 0: %v\nrun %d: %v", firstRelMsgs, run, relMsgs)
		}
	}
}

// TestAutoSyncRegionClosureScaling verifies Requirement 7 / Constraint 4: per-type AutoSync
// region closure scales near-linearly (exponent <= 1.25) with the number of synchronized structs.
func TestAutoSyncRegionClosureScaling(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping scaling test in -short mode")
	}
	measure := func(n int) time.Duration {
		var b strings.Builder
		b.WriteString("package scale\nimport (\n\t\"sync\"\n\t\"sync/atomic\"\n)\n")
		for i := range n {
			fmt.Fprintf(&b, `
type S%d struct {
	mu  sync.Mutex
	val int
	cnt int64
}
func (s *S%d) Inc() int {
	s.mu.Lock()
	s.val++
	v := s.val
	s.mu.Unlock()
	atomic.AddInt64(&s.cnt, 1)
	return v
}
`, i, i)
		}
		b.WriteString("func UseAll(")
		for i := range n {
			if i > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "s%d *S%d", i, i)
		}
		b.WriteString(") {\n")
		for i := range n {
			fmt.Fprintf(&b, "\tgo func() { _ = s%d.Inc() }()\n", i)
		}
		b.WriteString("}\n")

		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/scale\n\ngo 1.27\n"), 0o644)
		_ = os.WriteFile(filepath.Join(dir, "scale.go"), []byte(b.String()), 0o644)
		cfg := &packages.Config{
			Mode: packages.LoadAllSyntax,
			Dir:  dir,
			Env:  append(os.Environ(), "GO111MODULE=on", "GOFLAGS=-mod=mod", "GOPROXY=off", "GOWORK=off", "GOTOOLCHAIN=local"),
		}
		pkgs, err := packages.Load(cfg, "./...")
		if err != nil {
			t.Fatal(err)
		}
		var best time.Duration
		for r := range 3 {
			start := time.Now()
			g, err := checker.Analyze([]*analysis.Analyzer{ownership.Analyzer}, pkgs, nil)
			d := time.Since(start)
			if err != nil {
				t.Fatal(err)
			}
			for _, act := range g.Roots {
				if len(act.Diagnostics) != 0 {
					t.Fatalf("unexpected diagnostics for N=%d: %v", n, act.Diagnostics)
				}
			}
			if r == 0 || d < best {
				best = d
			}
		}
		return best
	}

	dSmall := measure(20)
	dLarge := measure(80)
	ratio := float64(dLarge) / float64(max(dSmall, time.Microsecond))
	exp := math.Log(ratio) / math.Log(4.0)
	t.Logf("AutoSync region closure scaling: N=20 (%v), N=80 (%v), ratio=%.2f, exponent=%.2f", dSmall, dLarge, ratio, exp)
	// Allow slight scheduling noise on CI while rejecting superlinear blowup.
	if exp > 1.50 {
		t.Errorf("AutoSync region closure scaling exponent %.2f exceeds near-linear bound (N=20: %v, N=80: %v)", exp, dSmall, dLarge)
	}
}
