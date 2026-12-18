package ownership_test

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

func runSpecializePkg(t *testing.T, src string) []*analysistest.Result {
	t.Helper()
	dir := t.TempDir()
	pkgDir := filepath.Join(dir, "src", "specpkg")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "specpkg.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	return analysistest.Run(t, dir, ownership.Analyzer, "specpkg")
}

// TestSpecializeWrappers verifies same-package concurrency wrapper specialization (SafeGoWG,
// goFunc, nested k<=2 wrappers, channel-join wrappers, and closure capture ownership) as well as
// soundness guardrails (C1 loop alias, C2 channel hand-off, buggy Add/Done order, repeated/loop
// wrappers, and k>2 fallback).
func TestSpecializeWrappers(t *testing.T) {
	const src = `package specpkg

import "sync"

type Job struct {
	ID   int
	Data []byte
	Next *Job
}

// SafeGoWG: ScholarLM-style wrapper with Add(1), defer Done(), defer recover().
func safeGoWG(wg *sync.WaitGroup, fn func()) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer func() {
			_ = recover()
		}()
		fn()
	}()
}

// safeGoWGGo: wrapper forwarding to (*sync.WaitGroup).Go.
func safeGoWGGo(wg *sync.WaitGroup, fn func()) {
	wg.Go(func() {
		defer func() { _ = recover() }()
		fn()
	})
}

// 2-level nested wrapper (k = 2).
func outerSafeGo(wg *sync.WaitGroup, fn func()) {
	safeGoWG(wg, fn)
}

// 3-level nested wrapper (k = 3 > 2): must fall back to baseline.
func tooDeepSafeGo(wg *sync.WaitGroup, fn func()) {
	outerSafeGo(wg, fn)
}

// One-shot goroutine wrapper without WaitGroup.
func goRecover(fn func()) {
	go func() {
		defer func() { _ = recover() }()
		fn()
	}()
}

// HashiCorp Raft-style receiver wrapper with struct-field WaitGroup.
type raftLike struct {
	routinesGroup sync.WaitGroup
}

func (r *raftLike) goFunc(f func()) {
	r.routinesGroup.Add(1)
	go func() { // want "SAFE002: the closure is captured by a goroutine but is not owned here: it may alias parameter r"
		defer r.routinesGroup.Done()
		f()
	}()
}

func (r *raftLike) waitShutdown() {
	r.routinesGroup.Wait()
}

// Positive: safeGoWG + wg.Wait clears SAFE003-forkjoin.
func testSafeGoWGJoin() {
	var wg sync.WaitGroup
	j := &Job{}
	safeGoWG(&wg, func() {
		j.ID = 1
	})
	wg.Wait()
	j.ID = 2
}

// Positive: safeGoWGGo + wg.Wait clears SAFE003-forkjoin.
func testSafeGoWGGoJoin() {
	var wg sync.WaitGroup
	j := &Job{}
	safeGoWGGo(&wg, func() {
		j.ID = 1
	})
	wg.Wait()
	j.ID = 2
}

// Positive: k=2 nested wrapper + wg.Wait clears SAFE003-forkjoin.
func testOuterSafeGoJoin() {
	var wg sync.WaitGroup
	j := &Job{}
	outerSafeGo(&wg, func() {
		j.ID = 1
	})
	wg.Wait()
	j.ID = 2
}

// Negative (budget k>2): 3-level wrapper falls back to baseline SAFE003-forkjoin.
func testTooDeepSafeGoFallsBack() {
	var wg sync.WaitGroup
	j := &Job{}
	tooDeepSafeGo(&wg, func() {
		j.ID = 1
	})
	wg.Wait()
	j.ID = 2 // want "SAFE003: variable j is used after it was captured by a goroutine started by .*tooDeepSafeGo"
}

// Positive: Raft-style r.goFunc + r.routinesGroup.Wait clears SAFE003-forkjoin.
func (r *raftLike) testRaftGoFuncJoin() {
	j := &Job{}
	r.goFunc(func() {
		j.ID = 1
	})
	r.routinesGroup.Wait()
	j.ID = 2
}

// Positive: one-shot wrapper with local channel join clears SAFE003-forkjoin.
func testGoRecoverChanJoin() {
	done := make(chan struct{})
	j := &Job{}
	goRecover(func() {
		j.ID = 1
		close(done)
	})
	<-done
	j.ID = 2
}

// Positive: one-shot wrapper closure owns its captured variable (clears SAFE002 inside closure).
func testSafeGoWGOwnsCapture(out chan *Job) {
	var wg sync.WaitGroup
	j := &Job{}
	safeGoWG(&wg, func() { // want "SAFE004: the closure is captured by a goroutine started by specpkg.safeGoWG but also escapes"
		out <- j
	})
	wg.Wait()
}

// Soundness C1 guardrail: loop-iteration alias with safeGoWG MUST still report SAFE003.
func testC1LoopAliasStillFlagged() {
	var wg sync.WaitGroup
	items := make([]Job, 2)
	for i := range 2 {
		it := &items[0] // want "SAFE003: slice made here is used after it was captured by a goroutine started by .*safeGoWG"
		safeGoWG(&wg, func() {
			it.ID = i
		})
	}
	wg.Wait()
}

// Soundness C2 guardrail: channel hand-off inside safeGoWG followed by Wait MUST still report SAFE003-forkjoin.
func testC2ChannelHandoffStillFlagged(ch chan *Job) {
	var wg sync.WaitGroup
	j := &Job{}
	safeGoWG(&wg, func() { // want "SAFE004: the closure is captured by a goroutine started by specpkg.safeGoWG but also escapes"
		ch <- j
	})
	wg.Wait()
	j.ID = 2 // want "SAFE003: variable j is used after it was captured by a goroutine started by .*safeGoWG"
}

// Soundness: use before Wait MUST still report SAFE003.
func testUseBeforeWaitStillFlagged() {
	var wg sync.WaitGroup
	j := &Job{}
	safeGoWG(&wg, func() {
		j.ID = 1
	})
	j.ID = 2 // want "SAFE003: variable j is used after it was captured by a goroutine started by .*safeGoWG"
	wg.Wait()
}

// Soundness: Wait on a DIFFERENT WaitGroup MUST still report SAFE003-forkjoin.
func testOtherWaitGroupStillFlagged() {
	var wg, other sync.WaitGroup
	j := &Job{}
	safeGoWG(&wg, func() {
		j.ID = 1
	})
	other.Wait()
	j.ID = 2 // want "SAFE003: variable j is used after it was captured by a goroutine started by .*safeGoWG"
	wg.Wait()
}

// Soundness: buggy wrapper with Add(1) after go MUST NOT be treated as a barrier.
func badWrapperAddAfterGo(wg *sync.WaitGroup, fn func()) {
	go func() {
		defer wg.Done()
		fn()
	}()
	wg.Add(1)
}

func testBadWrapperAddAfterGo() {
	var wg sync.WaitGroup
	j := &Job{}
	badWrapperAddAfterGo(&wg, func() {
		j.ID = 1
	})
	wg.Wait()
	j.ID = 2 // want "SAFE003: variable j is used after it was captured by a goroutine started by .*badWrapperAddAfterGo"
}

// Soundness: buggy wrapper with Done() before fn() MUST NOT be treated as a barrier.
func badWrapperDoneBeforeCall(wg *sync.WaitGroup, fn func()) {
	wg.Add(1)
	go func() {
		wg.Done()
		fn()
	}()
}

func testBadWrapperDoneBeforeCall() {
	var wg sync.WaitGroup
	j := &Job{}
	badWrapperDoneBeforeCall(&wg, func() {
		j.ID = 1
	})
	wg.Wait()
	j.ID = 2 // want "SAFE003: variable j is used after it was captured by a goroutine started by .*badWrapperDoneBeforeCall"
}

// Soundness: wrapper spawning fn twice concurrently MUST NOT be treated as one-shot or barrier.
func spawnTwice(wg *sync.WaitGroup, fn func()) {
	wg.Add(2)
	go func() { defer wg.Done(); fn() }() // want "SAFE002: the closure is captured by a goroutine but is not owned here"
	go func() { defer wg.Done(); fn() }() // want "SAFE002: the closure is captured by a goroutine but is not owned here" "SAFE003: variable fn is used after it was captured by a goroutine"
}

func testSpawnTwiceStillFlagged(out chan *Job) {
	var wg sync.WaitGroup
	j := &Job{}
	spawnTwice(&wg, func() { // want "SAFE004: the closure is captured by a goroutine started by specpkg.spawnTwice but also escapes"
		out <- j // want "SAFE002: captured variable j is sent on a channel but is not owned here"
	})
	wg.Wait()
	j.ID = 2 // want "SAFE003: variable j is used after it was captured by a goroutine started by .*spawnTwice"
}

// Soundness: repeated/loop wrapper (WatchFileForUpdates-style) MUST NOT clear races.
func watchFileForUpdates(ch <-chan struct{}, onUpdate func()) {
	go func() { // want "SAFE002: the closure is captured by a goroutine but is not owned here"
		for range ch {
			onUpdate()
		}
	}()
}

func testWatchFileForUpdatesStillFlagged(events <-chan struct{}, out chan *Job) {
	j := &Job{}
	watchFileForUpdates(events, func() { // want "SAFE004: the closure is captured by a goroutine started by specpkg.watchFileForUpdates but also escapes"
		out <- j // want "SAFE002: captured variable j is sent on a channel but is not owned here"
	})
}
`
	runSpecializePkg(t, src)
}

// TestSpecializeFactories verifies demand-driven k-CFA specialization for local factory helpers
// (Clone, getRPCHeader, functional options, k=2 chains, k>2 fallback, recursion fallback, and
// soundness against aliasing/leaking factories).
func TestSpecializeFactories(t *testing.T) {
	const src = `package specpkg

type Job struct {
	ID   int
	Data []byte
	Next *Job
}

type RPCHeader struct {
	ProtocolVersion int
	ID              []byte
	Addr            []byte
}

type Node struct {
	proto int
	id    []byte
	addr  []byte
}

// Local clone helper using append([]byte(nil), ...).
func (j *Job) clone() *Job {
	return &Job{
		ID:   j.ID,
		Data: append([]byte(nil), j.Data...),
	}
}

// Local getRPCHeader helper copying byte slices.
func (n *Node) getRPCHeader() *RPCHeader {
	return &RPCHeader{
		ProtocolVersion: n.proto,
		ID:              append([]byte(nil), n.id...),
		Addr:            append([]byte(nil), n.addr...),
	}
}

// Functional-option constructor (variadic options, exported so callers aren't all in sight).
func NewJobWithOpts(opts ...func(*Job)) *Job { // want NewJobWithOpts:"ownership summary"
	j := &Job{}
	for _, opt := range opts {
		if opt != nil {
			opt(j)
		}
	}
	return j
}

// Single-callback constructor (exported so baseline summary cannot see all callers).
func BuildJob(init func(*Job)) *Job { // want BuildJob:"ownership summary"
	j := &Job{}
	if init != nil {
		init(j)
	}
	return j
}

// 2-level factory chain (k = 2).
func BuildJobLevel2(init func(*Job)) *Job { // want BuildJobLevel2:"ownership summary"
	return BuildJob(init)
}

// 3-level factory chain (k = 3 > 2): must fall back to baseline.
func BuildJobLevel3(init func(*Job)) *Job { // want BuildJobLevel3:"ownership summary"
	return BuildJobLevel2(init)
}

// Recursive factory: must terminate and fall back to baseline.
func BuildJobRec(n int, init func(*Job)) *Job { // want BuildJobRec:"ownership summary"
	if n <= 0 {
		return BuildJob(init)
	}
	return BuildJobRec(n-1, init)
}

// Positive: clone clears SAFE002 when sending cloned object.
func testCloneFresh(ch chan *Job, src *Job) {
	cloned := src.clone()
	ch <- cloned
}

// Positive: getRPCHeader clears SAFE002.
func testGetRPCHeaderFresh(ch chan *RPCHeader, n *Node) {
	hdr := n.getRPCHeader()
	ch <- hdr
}

// Positive: functional options with concrete closures clear SAFE002.
func testNewJobWithOptsFresh(ch chan *Job) {
	j := NewJobWithOpts(
		func(x *Job) { x.ID = 42 },
		func(x *Job) { x.Data = make([]byte, 4) },
	)
	ch <- j
}

// Positive: nil callback clears SAFE002.
func testBuildJobNilCallback(ch chan *Job) {
	j := BuildJob(nil)
	ch <- j
}

// Positive: k=2 factory chain clears SAFE002.
func testBuildJobLevel2Fresh(ch chan *Job) {
	j := BuildJobLevel2(func(x *Job) { x.ID = 7 })
	ch <- j
}

// Negative (depth k>2): k=3 factory chain falls back to baseline SAFE002.
func testBuildJobLevel3FallsBack(ch chan *Job) {
	j := BuildJobLevel3(func(x *Job) { x.ID = 7 })
	ch <- j // want "SAFE002: the result of BuildJobLevel3 is sent on a channel but is not owned here"
}

// Negative (recursion): recursive factory falls back to baseline SAFE002 without hanging.
func testBuildJobRecFallsBack(ch chan *Job) {
	j := BuildJobRec(3, func(x *Job) { x.ID = 7 })
	ch <- j // want "SAFE002: the result of BuildJobRec is sent on a channel but is not owned here"
}

// Soundness: badClone that aliases src MUST still report SAFE002.
func badClone(src *Job) *Job {
	return src
}

func testBadCloneStillFlagged(ch chan *Job, src *Job) {
	c := badClone(src)
	ch <- c // want "SAFE002: the result of badClone is sent on a channel but is not owned here"
}

// Soundness: clone result mixed with foreign pointer in caller MUST still report SAFE002.
func testCloneMixedWithForeignStillFlagged(ch chan *Job, src, other *Job) {
	cloned := src.clone()
	cloned.Next = other
	ch <- cloned // want "SAFE002: the result of clone is sent on a channel but is not owned here"
}

// Soundness: option closure that injects foreign memory MUST still report SAFE002.
func testOptionInjectsForeignStillFlagged(ch chan *Job, shared []byte) {
	j := BuildJob(func(x *Job) { x.Data = shared })
	ch <- j // want "SAFE002: the result of BuildJob is sent on a channel but is not owned here"
}
`
	runSpecializePkg(t, src)
}

// TestSpecializeBudgetCap verifies the strict cap of 8 specialized contexts per callee:
// calls 1..8 with distinct call-sites/contexts specialize and pass, while calls 9..10 hit the
// cap and fall back immediately to baseline SAFE002.
func TestSpecializeBudgetCap(t *testing.T) {
	const src = `package specpkg

type Job struct{ ID int }

// Exported so baseline summary cannot see all callers and returns fresh=false.
func MakeWithInit(init func(*Job)) *Job { // want MakeWithInit:"ownership summary"
	j := &Job{}
	if init != nil {
		init(j)
	}
	return j
}

func testBudgetCap(ch chan *Job) {
	ch <- MakeWithInit(func(j *Job) { j.ID = 1 })
	ch <- MakeWithInit(func(j *Job) { j.ID = 2 })
	ch <- MakeWithInit(func(j *Job) { j.ID = 3 })
	ch <- MakeWithInit(func(j *Job) { j.ID = 4 })
	ch <- MakeWithInit(func(j *Job) { j.ID = 5 })
	ch <- MakeWithInit(func(j *Job) { j.ID = 6 })
	ch <- MakeWithInit(func(j *Job) { j.ID = 7 })
	ch <- MakeWithInit(func(j *Job) { j.ID = 8 })
	ch <- MakeWithInit(func(j *Job) { j.ID = 9 })  // want "SAFE002: the result of MakeWithInit is sent on a channel but is not owned here"
	ch <- MakeWithInit(func(j *Job) { j.ID = 10 }) // want "SAFE002: the result of MakeWithInit is sent on a channel but is not owned here"
}
`
	runSpecializePkg(t, src)
}
