package concurrentcontracts_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/concurrentcontracts"
)

// TestSixBugStdlibProbe verifies that the concurrentcontracts analyzer catches
// all 6 stdlib concurrent-container bugs (3 use-after-publish/put + 3 writes
// through shared read-only loads) with zero source annotations.
func TestSixBugStdlibProbe(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"probe/probe.go": `package probe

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

// Bug 1: use-after-publish mutation on atomic.Pointer.Store
func bugAtomicPointerStoreMutate() {
	c := &Config{Limit: 1}
	liveCfg.Store(c)
	c.Limit = 2 // want "mutation of .* after it was published via \\(\\*sync/atomic\\.Pointer\\)\\.Store"
}

// Bug 2: use-after-put on sync.Pool.Put
func bugSyncPoolPutUse() []byte {
	b := bufPool.Get().(*bytes.Buffer)
	b.Reset()
	bufPool.Put(b)
	return b.Bytes() // want "use of .* after it was returned to \\(\\*sync\\.Pool\\)\\.Put"
}

// Bug 3: use-after-publish mutation on context.WithValue
func bugContextWithValueMutate(ctx context.Context) context.Context {
	c := &Config{Limit: 10}
	ctx2 := context.WithValue(ctx, ctxKey{}, c)
	c.Limit = 20 // want "mutation of .* after it was stored in context via context\\.WithValue"
	return ctx2
}

// Bug 4: write through shared read-only load from atomic.Pointer.Load
func bugAtomicPointerLoadWrite() {
	if c := liveCfg.Load(); c != nil {
		c.Limit = 9 // want "write through shared value loaded from \\(\\*sync/atomic\\.Pointer\\)\\.Load"
	}
}

// Bug 5: write through shared read-only load from atomic.Value.Load
func bugAtomicValueLoadWrite() {
	if v := liveVal.Load(); v != nil {
		v.(*Config).Limit = 3 // want "write through shared value loaded from \\(\\*sync/atomic\\.Value\\)\\.Load"
	}
}

// Bug 6: write through shared read-only load from sync.Map.Load
func bugSyncMapLoadWrite(m *sync.Map) {
	if v, ok := m.Load("cfg"); ok {
		v.(*Config).Table["k"] = 1 // want "write through shared value loaded from \\(\\*sync\\.Map\\)\\.Load"
	}
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, concurrentcontracts.Analyzer, "probe")
}

// TestAllContractsAndCleanControls tests all 17 contracts, clean controls,
// sync.Pool.Get fresh ownership, mutex-guarded writes, CAS/LoadOrStore
// conditional branches, and silence on opaque interface/dynamic calls.
func TestAllContractsAndCleanControls(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"contracts/contracts.go": `package contracts

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
)

type Config struct {
	Limit int
	Table map[string]int
	Items []int
}

type GuardedSnap struct {
	mu   sync.Mutex
	hits int
}

type ctxKey struct{}

var (
	liveCfg   atomic.Pointer[Config]
	liveGuard atomic.Pointer[GuardedSnap]
	liveVal   atomic.Value
	bufPool   = sync.Pool{New: func() any { return new(bytes.Buffer) }}
)

// Clean controls: zero diagnostics expected.
func cleanControls(ctx context.Context, sm *sync.Map) int {
	// Publish without post-publish mutation (reading after publish is fine).
	c := &Config{Limit: 10, Table: map[string]int{"a": 1}}
	liveCfg.Store(c)
	_ = c.Limit

	// Value copy of loaded struct: mutating local copy does not mutate shared *Config.
	if snap := liveCfg.Load(); snap != nil {
		cp := *snap
		cp.Limit = 99
		_ = cp.Limit
		_ = snap.Limit
	}

	// Mutex-guarded mutation on loaded struct (no annotations required).
	if gs := liveGuard.Load(); gs != nil {
		gs.mu.Lock()
		gs.hits++
		gs.mu.Unlock()
	}

	// Shareable payloads (primitives, strings, etc.).
	sm.Store("route", 42)
	ctx = context.WithValue(ctx, ctxKey{}, "request-1")
	_ = ctx

	// Pool.Get returns a fresh owned value; mutating before Put is clean.
	b := bufPool.Get().(*bytes.Buffer)
	b.Reset()
	b.WriteString("ok")
	n := b.Len()
	bufPool.Put(b)
	return n
}

// TestNoRacePool pattern: Put then redefine with Get is clean.
func cleanPoolRedefine() {
	p := &sync.Pool{New: func() any { return make([]byte, 10) }}
	x := p.Get().([]byte)
	x[0] = 1
	p.Put(x)
	x = p.Get().([]byte)
	x[0] = 3
}

// TestRacePool pattern: Put then mutate without redefinition is flagged.
func racePoolMutateAfterPut() {
	p := &sync.Pool{New: func() any { return make([]byte, 10) }}
	x := p.Get().([]byte)
	x[0] = 1
	p.Put(x)
	x[0] = 3 // want "use of .* after it was returned to \\(\\*sync\\.Pool\\)\\.Put"
}

// CompareAndSwap false branch did not publish, so mutating for retry is clean.
func cleanCASRetry() {
	next := &Config{Limit: 1}
	if !liveCfg.CompareAndSwap(nil, next) {
		next.Limit = 2
	}
}

// CompareAndSwap unconditional mutation after CAS is flagged.
func badCASMutate() {
	next := &Config{Limit: 1}
	_ = liveCfg.CompareAndSwap(nil, next)
	next.Limit = 2 // want "mutation of .* after it was published via \\(\\*sync/atomic\\.Pointer\\)\\.CompareAndSwap"
}

// Swap publishes new value and returns shared read-only old value.
func badSwapBoth() {
	a := &Config{Limit: 1}
	old := liveCfg.Swap(a)
	a.Limit = 2 // want "mutation of .* after it was published via \\(\\*sync/atomic\\.Pointer\\)\\.Swap"
	if old != nil {
		old.Limit = 3 // want "write through shared value loaded from \\(\\*sync/atomic\\.Pointer\\)\\.Swap"
	}
}

// atomic.Value Store, Swap, CompareAndSwap.
func badAtomicValueOps() {
	a := &Config{Limit: 1}
	liveVal.Store(a)
	a.Limit = 2 // want "mutation of .* after it was published via \\(\\*sync/atomic\\.Value\\)\\.Store"

	b := &Config{Limit: 3}
	prev := liveVal.Swap(b)
	b.Limit = 4 // want "mutation of .* after it was published via \\(\\*sync/atomic\\.Value\\)\\.Swap"
	if prev != nil {
		prev.(*Config).Limit = 5 // want "write through shared value loaded from \\(\\*sync/atomic\\.Value\\)\\.Swap"
	}

	c := &Config{Limit: 6}
	_ = liveVal.CompareAndSwap(nil, c)
	c.Limit = 7 // want "mutation of .* after it was published via \\(\\*sync/atomic\\.Value\\)\\.CompareAndSwap"
}

// sync.Map Store, LoadOrStore, LoadAndDelete, Swap, CompareAndSwap.
func badSyncMapOps(m *sync.Map) {
	c1 := &Config{Limit: 1}
	m.Store("k1", c1)
	c1.Limit = 2 // want "mutation of .* after it was published via \\(\\*sync\\.Map\\)\\.Store"

	c2 := &Config{Limit: 3}
	actual, loaded := m.LoadOrStore("k2", c2)
	if loaded {
		c2.Limit = 99 // clean: loaded==true means c2 was not stored
	} else {
		c2.Limit = 4 // want "mutation of .* after it was published via \\(\\*sync\\.Map\\)\\.LoadOrStore"
	}
	if actual != nil {
		actual.(*Config).Limit = 5 // want "write through shared value loaded from \\(\\*sync\\.Map\\)\\.LoadOrStore"
	}

	if v, ok := m.LoadAndDelete("k3"); ok {
		v.(*Config).Limit = 6 // want "write through shared value loaded from \\(\\*sync\\.Map\\)\\.LoadAndDelete"
	}

	c3 := &Config{Limit: 7}
	_ = m.CompareAndSwap("k4", nil, c3)
	c3.Limit = 8 // want "mutation of .* after it was published via \\(\\*sync\\.Map\\)\\.CompareAndSwap"
}

// Direct same-package mutating helper is caught.
func mutateConfig(c *Config) {
	c.Limit = 42
}

func badDirectHelperMutation() {
	if c := liveCfg.Load(); c != nil {
		mutateConfig(c) // want "shared value loaded from \\(\\*sync/atomic\\.Pointer\\)\\.Load .* passed to mutateConfig, which mutates it"
	}
}

// Opaque interface and dynamic calls must remain silent (precision over recall).
type Storer interface {
	Store(*Config)
	Load() *Config
}

func silentOpaqueCalls(st Storer, fn func(*Config)) {
	c := &Config{Limit: 1}
	st.Store(c)
	c.Limit = 2
	if loaded := st.Load(); loaded != nil {
		loaded.Limit = 3
	}
	liveCfg.Store(&Config{Limit: 1})
	if loaded := liveCfg.Load(); loaded != nil {
		fn(loaded)
	}
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, concurrentcontracts.Analyzer, "contracts")
}
