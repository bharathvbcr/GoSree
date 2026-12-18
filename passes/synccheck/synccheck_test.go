package synccheck_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/internal/annot/stale"
	"github.com/bharathvbcr/gosree/passes/ownership"
	"github.com/bharathvbcr/gosree/passes/synccheck"
)

func writeFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for rel, content := range files {
		p := filepath.Join(dir, "src", filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestMixedAtomic(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"atom/atom.go": `package atom

import "sync/atomic"

var counter int64
var cleanCounter int64 = 1

func init() {
	// Plain writes during init are allowed.
	counter = 10
	cleanCounter = 20
}

func Inc() {
	atomic.AddInt64(&counter, 1)
	atomic.AddInt64(&cleanCounter, 1)
}

func CleanRead() int64 {
	return atomic.LoadInt64(&cleanCounter)
}

func BadRead() int64 {
	return counter // want "SYNC001: plain read of package variable counter"
}

func BadWrite() {
	counter = 0 // want "SYNC001: plain write to package variable counter"
}

type Metrics struct {
	hits  int64
	clean int64
}

func NewMetrics(n int64) *Metrics {
	// Composite literal initialization is allowed.
	return &Metrics{hits: n, clean: n}
}

func (m *Metrics) Add() {
	atomic.AddInt64(&m.hits, 1)
	atomic.AddInt64(&m.clean, 1)
}

func (m *Metrics) CleanHits() int64 {
	return atomic.LoadInt64(&m.clean)
}

func (m *Metrics) BadReadField() int64 {
	return m.hits // want "SYNC001: plain read of field hits"
}

func (m *Metrics) BadWriteField() {
	m.hits = 0 // want "SYNC001: plain write to field hits"
}
`,
	})
	analysistest.Run(t, dir, synccheck.Analyzer, "atom")
}

func TestCrossPackageAtomicFacts(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"pkga/a.go": `package pkga

import "sync/atomic"

var GlobalCount int64 // want GlobalCount:"atomic"

type Counter struct {
	Hits int64 // want Hits:"atomic"
}

func BumpGlobal() {
	atomic.AddInt64(&GlobalCount, 1)
}

func (c *Counter) Bump() {
	atomic.AddInt64(&c.Hits, 1)
}
`,
		"pkgb/b.go": `package pkgb

import (
	"sync/atomic"

	"pkga"
)

func ReadClean(c *pkga.Counter) (int64, int64) {
	return atomic.LoadInt64(&pkga.GlobalCount), atomic.LoadInt64(&c.Hits)
}

func ReadFieldPlain(c *pkga.Counter) int64 {
	return c.Hits // want "SYNC001: plain read of field Hits"
}

func ReadGlobalPlain() int64 {
	return pkga.GlobalCount // want "SYNC001: plain read of package variable GlobalCount"
}
`,
	})
	analysistest.Run(t, dir, synccheck.Analyzer, "pkga", "pkgb")
}

func TestLockLifecycleAndDeferOrdering(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"locks/locks.go": `package locks

import "sync"

type Account struct {
	mu      sync.Mutex
	rw      sync.RWMutex
	balance int
}

// Early return leak: mu is unlocked on the main path, leaked on early return.
func (a *Account) LeakEarlyReturn(n int) bool {
	a.mu.Lock()
	if a.balance < n {
		return false // want "SYNC002: mutex a.mu acquired locally is still held at return"
	}
	a.balance -= n
	a.mu.Unlock()
	return true
}

// Defer registered AFTER early return must still flag the early return.
func (a *Account) DeferAfterEarlyReturn(n int) bool {
	a.mu.Lock()
	if a.balance < n {
		return false // want "SYNC002: mutex a.mu acquired locally is still held at return"
	}
	defer a.mu.Unlock()
	a.balance -= n
	return true
}

// Dominating defer BEFORE early return must pass cleanly.
func (a *Account) DominatingDefer(n int) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.balance < n {
		return false
	}
	a.balance -= n
	return true
}

// Deferred closure unlocking mu must pass cleanly.
func (a *Account) DeferClosure(n int) bool {
	a.mu.Lock()
	defer func() {
		a.mu.Unlock()
	}()
	if a.balance < n {
		return false
	}
	a.balance -= n
	return true
}

// Uniform lock-acquiring helper must pass cleanly.
func (a *Account) AcquireHelper() {
	a.mu.Lock()
}

// TryLock branch handling: unlock only on success path.
func (a *Account) TryWithdraw(n int) bool {
	if !a.mu.TryLock() {
		return false
	}
	defer a.mu.Unlock()
	if a.balance < n {
		return false
	}
	a.balance -= n
	return true
}

// Double lock (self-deadlock).
func (a *Account) DoubleLock() {
	a.mu.Lock()
	a.mu.Lock() // want "SYNC003: double lock of a.mu"
	a.mu.Unlock()
}

// RLock then Lock (self-deadlock).
func (a *Account) RLockThenLock() {
	a.rw.RLock()
	a.rw.Lock() // want "SYNC003: double lock of a.rw"
	a.rw.Unlock()
}

// Unlock of unlocked mutex without //gosree:holds.
func (a *Account) InvalidUnlock() {
	a.mu.Unlock() // want "SYNC003: unlock of a.mu which is not held"
}

// Unlock covered by //gosree:holds is allowed.
//gosree:holds mu
func (a *Account) UnlockWithHolds() {
	a.mu.Unlock()
}

// Mismatched Unlock on RLock.
func (a *Account) MismatchedUnlock() {
	a.rw.RLock()
	a.rw.Unlock() // want "SYNC003: Unlock called on a.rw which is only read-locked"
}
`,
	})
	analysistest.Run(t, dir, synccheck.Analyzer, "locks")
}

func TestWrappedVetChecks(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"vetchecks/vetchecks.go": `package vetchecks

import (
	"context"
	"sync"
	"time"
)

type Guarded struct {
	mu sync.Mutex
	n  int
}

func (g Guarded) Get() int { // want "SYNC004: Get passes lock by value"
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.n
}

func WaitByVal(wg sync.WaitGroup) { // want "SYNC004: WaitByVal passes lock by value"
	wg.Wait()
}

func DropCancel(parent context.Context) context.Context {
	ctx, _ := context.WithTimeout(parent, time.Second) // want "SYNC005: .*cancel function"
	return ctx
}
`,
	})
	analysistest.Run(t, dir, synccheck.Analyzer, "vetchecks")
}

// TestUnsafeMuteAndStaleHatch verifies that wrapping a finding from each new check
// (SYNC001-SYNC005, including wrapped copylock and lostcancel) in //gosree:unsafe
// mutes the diagnostic without triggering a stale-hatch error (SAFE007) in stale.Analyzer,
// while an unused //gosree:unsafe hatch is still caught as stale.
func TestUnsafeMuteAndStaleHatch(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"mute/mute.go": `package mute

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

var cnt int64

func inc() { atomic.AddInt64(&cnt, 1) }

func mutedAtomic() int64 {
	//gosree:unsafe intentional relaxed read for telemetry
	return cnt
}

type Acc struct {
	mu  sync.Mutex
	bal int
}

func (a *Acc) mutedLeak(n int) bool {
	a.mu.Lock()
	if a.bal < n {
		//gosree:unsafe caller releases on false
		return false
	}
	a.bal -= n
	a.mu.Unlock()
	return true
}

func (a *Acc) mutedUnlock() {
	//gosree:unsafe caller holds lock via external invariant
	a.mu.Unlock()
}

//gosree:unsafe legacy value receiver
func (a Acc) mutedCopyLock() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.bal
}

func mutedLostCancel(parent context.Context) context.Context {
	//gosree:unsafe process lifetime context
	ctx, _ := context.WithTimeout(parent, time.Second)
	return ctx
}

func staleHatch() int {
	//gosree:unsafe nothing to mute here
	return 42
}
`,
	})

	cfg := &packages.Config{
		Mode: packages.LoadAllSyntax,
		Dir:  filepath.Join(dir, "src", "mute"),
		Env:  append(os.Environ(), "GOPATH="+dir, "GO111MODULE=off", "GOPROXY=off", "GOWORK=off"),
	}
	pkgs, err := packages.Load(cfg, "mute")
	if err != nil {
		t.Fatal(err)
	}
	if packages.PrintErrors(pkgs) > 0 {
		t.Fatal("failed to load mute package")
	}

	graph, err := checker.Analyze([]*analysis.Analyzer{synccheck.Analyzer, stale.Analyzer}, pkgs, nil)
	if err != nil {
		t.Fatal(err)
	}

	var syncDiags []analysis.Diagnostic
	var staleHatches []annot.Hatch
	for _, act := range graph.Roots {
		if act.Err != nil {
			t.Fatalf("analyzer %s failed: %v", act.Analyzer.Name, act.Err)
		}
		switch act.Analyzer {
		case synccheck.Analyzer:
			syncDiags = act.Diagnostics
		case stale.Analyzer:
			staleHatches = act.Result.([]annot.Hatch)
		}
	}

	if len(syncDiags) != 0 {
		for _, d := range syncDiags {
			t.Errorf("expected all synccheck findings to be muted, got: %s: %s", pkgs[0].Fset.Position(d.Pos), d.Message)
		}
	}

	if len(staleHatches) != 1 {
		var lines []string
		for _, h := range staleHatches {
			lines = append(lines, pkgs[0].Fset.Position(h.Pos).String())
		}
		t.Fatalf("expected exactly 1 stale hatch (staleHatch), got %d: %s", len(staleHatches), strings.Join(lines, ", "))
	}
	pos := pkgs[0].Fset.Position(staleHatches[0].Pos)
	if pos.Line < 50 {
		t.Errorf("expected stale hatch in staleHatch (line >= 50), got %s", pos)
	}
}

// TestValidAtomicNoOwnershipFP verifies that pure atomic counters pass both ownership and synccheck
// without triggering SAFE006, SAFE008, or SYNC001 false positives.
func TestValidAtomicNoOwnershipFP(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"pureatomic/pureatomic.go": `package pureatomic

import (
	"net/http"
	"sync/atomic"
)

var globalHits int64

type Handler struct {
	hits int64
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	atomic.AddInt64(&h.hits, 1)
	atomic.AddInt64(&globalHits, 1)
}

func (h *Handler) Total() int64 {
	return atomic.LoadInt64(&h.hits) + atomic.LoadInt64(&globalHits)
}
`,
	})
	cfg := &packages.Config{
		Mode: packages.LoadAllSyntax,
		Dir:  filepath.Join(dir, "src", "pureatomic"),
		Env:  append(os.Environ(), "GOPATH="+dir, "GO111MODULE=off", "GOPROXY=off", "GOWORK=off"),
	}
	pkgs, err := packages.Load(cfg, "pureatomic")
	if err != nil {
		t.Fatal(err)
	}
	if packages.PrintErrors(pkgs) > 0 {
		t.Fatal("failed to load pureatomic package")
	}

	graph, err := checker.Analyze([]*analysis.Analyzer{ownership.Analyzer, synccheck.Analyzer}, pkgs, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, act := range graph.Roots {
		if act.Err != nil {
			t.Fatalf("analyzer %s failed: %v", act.Analyzer.Name, act.Err)
		}
		for _, d := range act.Diagnostics {
			t.Errorf("unexpected diagnostic from %s at %s: %s",
				act.Analyzer.Name, pkgs[0].Fset.Position(d.Pos), d.Message)
		}
	}
}
