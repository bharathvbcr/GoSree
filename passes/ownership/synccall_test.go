package ownership

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
)

func TestFuncFactSyncCallRoundTrip(t *testing.T) {
	want := &FuncFact{
		Leaks:       []bool{false, false, true},
		Iso:         []bool{false, false, false},
		Spawns:      []bool{false, false, false},
		SyncCall:    []bool{false, true, false},
		Fresh:       true,
		FreshResult: []bool{true},
		Writes:      []bool{false, true, false},
		Links:       []Link{{A: 0, DepthA: 1, B: 2, DepthB: 0}},
		Acquires:    []acquire{{Param: 0, Free: -1, Steps: ".mu", Mode: lockWrite}},
	}
	raw1, err := want.GobEncode()
	if err != nil {
		t.Fatalf("GobEncode: %v", err)
	}
	raw2, err := want.GobEncode()
	if err != nil {
		t.Fatalf("second GobEncode: %v", err)
	}
	if !reflect.DeepEqual(raw1, raw2) {
		t.Fatalf("GobEncode is not deterministic: %x vs %x", raw1, raw2)
	}
	var got FuncFact
	if err := got.GobDecode(raw1); err != nil {
		t.Fatalf("GobDecode: %v", err)
	}
	if !reflect.DeepEqual(&got, want) {
		t.Fatalf("round-trip mismatch:\n got %+v\nwant %+v", &got, want)
	}
}

func runSyncCallAnalysis(t *testing.T, files map[string]string, pkgs ...string) {
	t.Helper()
	root := t.TempDir()
	for rel, src := range files {
		full := filepath.Join(root, "src", rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	analysistest.Run(t, root, Analyzer, pkgs...)
}

func TestSyncCallInferenceAndCrossPackageFacts(t *testing.T) {
	runSyncCallAnalysis(t, map[string]string{
		"hof/hof.go": `package hof

import "sync"

type Callback func()

// Direct synchronous invocation with nil check and ChangeType.
func Run(f Callback) { // want Run:"ownership summary"
	if f == nil {
		return
	}
	f()
}

// Interprocedural forwarding to another SyncCall parameter.
func RunForward(f func()) { // want RunForward:"ownership summary"
	Run(Callback(f))
}

// Recursive synchronous callback helper.
func Walk(n int, f func(int)) { // want Walk:"ownership summary"
	if n <= 0 {
		return
	}
	f(n)
	Walk(n-1, f)
}

// Escaping callbacks must NOT be SyncCall.
var stored func() // want "SAFE006"

func StoreGlobal(f func()) { // want StoreGlobal:"ownership summary"
	stored = f
}

type Box struct {
	Fn func()
}

func StoreField(b *Box, f func()) { // want StoreField:"ownership summary"
	b.Fn = f
}

func StoreSlice(f func()) []func() { // want StoreSlice:"ownership summary"
	return []func(){f}
}

func StoreMap(m map[string]func(), f func()) { // want StoreMap:"ownership summary"
	m["k"] = f
}

func ReturnFn(f func()) func() { // want ReturnFn:"ownership summary"
	return f
}

func SendChan(ch chan func(), f func()) { // want SendChan:"ownership summary"
	ch <- f
}

func SpawnFn(f func()) { // want SpawnFn:"ownership summary"
	go f()
}

// WithLock acquires mu before calling f synchronously.
func WithLock(mu *sync.Mutex, f func()) { // want WithLock:"ownership summary"
	mu.Lock()
	defer mu.Unlock()
	f()
}
`,
		"caller/caller.go": `package caller

import (
	"hof"
	"sync"
)

type Job struct{ ID int }

// Clean: closure captures owned j, passed to cross-package SyncCall hof.Run and hof.RunForward.
func syncCallClean(ch chan *Job) {
	j := &Job{}
	sum := 0
	hof.Run(func() { sum += j.ID })
	hof.RunForward(func() { sum += j.ID })
	hof.Walk(3, func(i int) { sum += j.ID + i })
	_ = sum
	ch <- j
}

// Clean: sync.Once.Do infers SyncCall from stdlib sync without any override entry.
func onceDoClean(ch chan *Job) {
	var once sync.Once
	j := &Job{}
	n := 0
	once.Do(func() { n = j.ID })
	_ = n
	ch <- j
}

// Escaping callback stored in global: SyncCall is false, so j escapes -> SAFE004.
func escapeGlobal(ch chan *Job) {
	j := &Job{}
	hof.StoreGlobal(func() { _ = j.ID })
	ch <- j // want "SAFE004"
}

// Escaping callback stored in struct field: SyncCall is false, so j links to parameter b -> SAFE002.
func escapeField(ch chan *Job, b *hof.Box) {
	j := &Job{}
	hof.StoreField(b, func() { _ = j.ID })
	ch <- j // want "SAFE002"
}

// Escaping callback stored in map: SyncCall is false, so j links to parameter m -> SAFE002.
func escapeMap(ch chan *Job, m map[string]func()) {
	j := &Job{}
	hof.StoreMap(m, func() { _ = j.ID })
	ch <- j // want "SAFE002"
}

// Spawning callback: Spawns[0]==true and SyncCall[0]==false -> goroutine boundary move (SAFE003).
func spawnCallback() {
	j := &Job{}
	hof.SpawnFn(func() { j.ID = 1 })
	j.ID = 2 // want "SAFE003"
}
`,
	}, "hof", "caller")
}

func TestSyncCallLockCarryAndWithLock(t *testing.T) {
	runSyncCallAnalysis(t, map[string]string{
		"lockcarry/lockcarry.go": `package lockcarry

import "sync"

type Engine struct {
	mu     sync.Mutex
	once   sync.Once
	cached int //gosree:guarded_by mu
}

func runSync(f func()) {
	f()
}

func withLock(mu *sync.Mutex, f func()) {
	mu.Lock()
	defer mu.Unlock()
	f()
}

func withUnlock(mu *sync.Mutex, f func()) {
	mu.Unlock()
	f()
	mu.Lock()
}

// Clean: caller holds e.mu, carries lock into sync.Once.Do closure.
func (e *Engine) initUnderLock() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.once.Do(func() {
		e.cached = 42
	})
	return e.cached
}

// Clean: caller holds e.mu, carries lock into same-package SyncCall helper.
func (e *Engine) readUnderSyncHelper() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	v := 0
	runSync(func() {
		v = e.cached
	})
	return v
}

// Clean: withLock acquires e.mu before calling closure synchronously.
func (e *Engine) updateViaWithLock() {
	withLock(&e.mu, func() {
		e.cached = 99
	})
}

// Unsafe: withUnlock releases e.mu before calling closure -> SAFE009 must fire.
func (e *Engine) badUnlockHelper() {
	e.mu.Lock()
	defer e.mu.Unlock()
	withUnlock(&e.mu, func() {
		e.cached = 7 // want "SAFE009"
	})
}

// Unsafe: closure passed to sync.Once.Do without holding e.mu -> SAFE009 must fire.
func (e *Engine) initWithoutLock() {
	e.once.Do(func() {
		e.cached = 1 // want "SAFE009"
	})
}

// Unsafe: closure unlocks e.mu inside sync.Once.Do, then caller accesses e.cached -> SAFE009.
func (e *Engine) unlockInsideOnce() {
	e.mu.Lock()
	e.once.Do(func() {
		e.mu.Unlock()
	})
	e.cached = 5 // want "SAFE009"
}
`,
	}, "lockcarry")
}

func TestSyncOnceGlobalInit(t *testing.T) {
	runSyncCallAnalysis(t, map[string]string{
		"onceinit/onceinit.go": `package onceinit

import "sync"

// Clean: package global written only inside a single package-level sync.Once.Do closure.
var (
	okOnce sync.Once
	okVal  int
)

func getOK() int {
	okOnce.Do(func() {
		okVal = 42
	})
	return okVal
}

// Clean: package global written via a helper called exclusively from a single sync.Once.Do.
var (
	helperOnce sync.Once
	helperVal  int
)

func initHelper() {
	helperVal = 7
}

func getHelper() int {
	helperOnce.Do(func() {
		initHelper()
	})
	return helperVal
}

// Unsafe: written both inside sync.Once.Do and outside it -> SAFE006 must fire (like TestNoRaceIOHttp).
var (
	bothOnce sync.Once
	bothVal  int // want "SAFE006"
)

func writeBoth() {
	bothOnce.Do(func() {
		bothVal = 1
	})
	bothVal = 2
}

// Unsafe: written inside two different sync.Once.Do closures -> SAFE006 must fire.
var (
	twoOnce1 sync.Once
	twoOnce2 sync.Once
	twoVal   int // want "SAFE006"
)

func writeTwo() {
	twoOnce1.Do(func() { twoVal = 1 })
	twoOnce2.Do(func() { twoVal = 2 })
}

// Unsafe: local sync.Once does not guard a package variable across calls -> SAFE006 must fire.
var localOnceVal int // want "SAFE006"

func writeWithLocalOnce() {
	var localOnce sync.Once
	localOnce.Do(func() {
		localOnceVal = 3
	})
}

// Unsafe: package-level sync.Once is overwritten outside init -> SAFE006 must fire.
var (
	resetOnce sync.Once // want "SAFE006"
	resetVal  int       // want "SAFE006"
)

func writeWithResetOnce() {
	resetOnce = sync.Once{}
	resetOnce.Do(func() {
		resetVal = 4
	})
}
`,
	}, "onceinit")
}

func TestSpawningIteratorNotSyncCall(t *testing.T) {
	runSyncCallAnalysis(t, map[string]string{
		"spawningiter/iter.go": `package spawningiter // want "SAFE003"

// Spawning iterator (mirrors runtime/race/testdata/rangefunc_test.go): Spawns[0]==true, SyncCall[0]==false.
func spawningSeq(yield func(int) bool) {
	done := make(chan bool, 2)
	go func() { // want "SAFE002"
		yield(1)
		done <- true
	}()
	go func() { // want "SAFE002" "SAFE003"
		yield(2)
		done <- true
	}()
	<-done
	<-done
}

// Synchronous iterator: SyncCall[0]==true, Spawns[0]==false.
func syncSeq(yield func(int) bool) {
	if !yield(1) {
		return
	}
	yield(2)
}

type Item struct{ V int }

func useSyncIter(ch chan *Item) {
	it := &Item{V: 1}
	sum := 0
	for v := range syncSeq {
		sum += it.V + v
	}
	_ = sum
	ch <- it
}

func useSpawningIter() {
	x := 0
	for v := range spawningSeq {
		x += v
	}
	_ = x // want "SAFE003"
}
`,
	}, "spawningiter")
}
