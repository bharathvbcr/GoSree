package ownership

import (
	"go/types"
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
)

const errgroupStub = `package errgroup

type Group struct{ err error }

func (g *Group) Go(f func() error) { g.err = f() }
func (g *Group) Wait() error       { return g.err }
`

// TestSAFE004MutuallyExclusiveBranch verifies that evEscape on an early-return branch that cannot
// reach the transfer along the CFG does not trigger SAFE004, while a prior escape on a path that
// reaches the transfer still triggers SAFE004.
func TestSAFE004MutuallyExclusiveBranch(t *testing.T) {
	const src = `package p

type req struct{ n int }

var sink *req // want "SAFE006"

func record(r *req) { sink = r }

func earlyReturnClean(fail bool) {
	r := &req{n: 1}
	if fail {
		record(r)
		return
	}
	go func() { r.n = 2 }()
}

func reachingBranchEscapes(fail bool) {
	r := &req{n: 1}
	if fail {
		record(r)
	}
	go func() { r.n = 2 }() // want "SAFE004"
}
`
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"p/p.go": src,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "p")
}

// TestSAFE004SameCallSelfEscape verifies that same-instruction evEscape events emitted on a
// same-package transferMove call are suppressed in straight-line code (when !reach.after(e.instr)),
// while loop-carried same-instruction escapes (where reach.after(e.instr) is true) are retained.
func TestSAFE004SameCallSelfEscape(t *testing.T) {
	const src = `package p

type listener struct{ n int }

type server struct {
	l *listener
}

var kept *server // want "SAFE006"

// startServer retains its receiver s (evEscape on s) and moves l to an unjoined goroutine
// (transferMove on l). Calling s.startServer(s.l) emits both evEscape and transferMove on the
// same call instruction.
func (s *server) startServer(l *listener) {
	kept = s
	go func() { l.n = 1 }() // want "SAFE002"
}

func straightLineNoSelfEscape() {
	l := &listener{}
	s := &server{l: l}
	s.startServer(s.l)
}

func inlinedClosureInLoopRetainsEscape() {
	l := &listener{}
	s := &server{l: l}
	for range 2 {
		func() {
			s.startServer(s.l) // want "SAFE004" "SAFE003"
		}()
	}
}
`
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"p/p.go": src,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "p")
}

// TestAtomicScalarVsPointerSummaries verifies that scalar sync/atomic operations do not leak
// their pointer arguments (eliminating spurious SAFE004), while pointer operations (LoadPointer,
// StorePointer, SwapPointer, CompareAndSwapPointer) remain conservative and still fire SAFE004.
func TestAtomicScalarVsPointerSummaries(t *testing.T) {
	const src = `package p

import (
	"sync/atomic"
	"unsafe"
)

type state struct {
	term  uint64
	count int64
	flags uint32
	mask  int32
	addr  uintptr
	ptr   unsafe.Pointer
	au    atomic.Uint64
	other int
}

func (s *state) getTerm() uint64 { return atomic.LoadUint64(&s.term) }

func scalarOpsNoLeak() {
	s := &state{}
	_ = s.getTerm()
	_ = atomic.AddInt64(&s.count, 1)
	atomic.StoreUint32(&s.flags, 2)
	_ = atomic.SwapInt32(&s.mask, 3)
	_ = atomic.CompareAndSwapUint64(&s.term, 0, 1)
	_ = atomic.AndUint32(&s.flags, 1)
	_ = atomic.OrInt32(&s.mask, 1)
	_ = atomic.LoadUintptr(&s.addr)
	_ = s.au.Load()
	go func() { s.other = 1 }()
}

func loadPointerStaysConservative() {
	s := &state{}
	_ = atomic.LoadPointer(&s.ptr)
	go func() { s.other = 1 }() // want "SAFE004"
}

func storePointerStaysConservative(v unsafe.Pointer) {
	s := &state{}
	atomic.StorePointer(&s.ptr, v)
	go func() { s.other = 1 }() // want "SAFE004"
}

func swapPointerStaysConservative(v unsafe.Pointer) {
	s := &state{}
	_ = atomic.SwapPointer(&s.ptr, v)
	go func() { s.other = 1 }() // want "SAFE004"
}

func casPointerStaysConservative(old, nw unsafe.Pointer) {
	s := &state{}
	_ = atomic.CompareAndSwapPointer(&s.ptr, old, nw)
	go func() { s.other = 1 }() // want "SAFE004"
}
`
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"p/p.go": src,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "p")
}

// TestErrgroupWaitJoinMovesVsUseAfter verifies that:
//   - errgroup.Group.Wait satisfies returnsUnjoined in movesParams when the closure region has a
//     synchronous evEscape and no evTransfer;
//   - an evTransfer inside the closure still prevents errgroup.Wait from suppressing Moves;
//   - caller-side checkUseAfter still rejects evEscape in computeAllJoins and reports SAFE003.
func TestErrgroupWaitJoinMovesVsUseAfter(t *testing.T) {
	const src = `package p

import "golang.org/x/sync/errgroup"

type listener struct{ n int }

var kept *listener // want "SAFE006"

func serve(l *listener) error {
	kept = l
	return nil
}

// StartJoined spawns a closure that synchronously escapes l (no evTransfer) and joins via g.Wait().
// movesParams must recognize g.Wait() so listener is not marked Moves.
func StartJoined(l *listener) error { // want StartJoined:"ownership summary"
	var g errgroup.Group
	g.Go(func() error { // want "SAFE002"
		return serve(l)
	})
	return g.Wait()
}

func callStartJoined() {
	l := &listener{}
	_ = StartJoined(l)
	l.n = 2
}

// StartNestedTransfer spawns an unjoined goroutine inside the errgroup closure (evTransfer).
// g.Wait() does not join the inner goroutine, so Moves must still be set.
func StartNestedTransfer(l *listener) error { // want StartNestedTransfer:"ownership summary"
	var g errgroup.Group
	g.Go(func() error { // want "SAFE002"
		go func() { l.n = 1 }()
		return nil
	})
	return g.Wait()
}

func callStartNestedTransfer() {
	l := &listener{}
	_ = StartNestedTransfer(l)
	l.n = 2 // want "SAFE003"
}

// callerUseAfterStillStrict verifies that checkUseAfter still rejects evEscape in computeAllJoins
// even when g.Wait() dominates the subsequent use.
func callerUseAfterStillStrict() {
	l := &listener{}
	var g errgroup.Group
	g.Go(func() error {
		return serve(l)
	})
	_ = g.Wait()
	l.n = 2 // want "SAFE003"
}
`
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"golang.org/x/sync/errgroup/errgroup.go": errgroupStub,
		"p/p.go":                                 src,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	results := analysistest.Run(t, dir, Analyzer, "p")
	wantMoves := map[string]bool{
		"StartJoined":         false,
		"StartNestedTransfer": true,
	}
	seen := map[string]bool{}
	for _, r := range results {
		for obj, facts := range r.Facts {
			fn, ok := obj.(*types.Func)
			if !ok {
				continue
			}
			want, ok := wantMoves[fn.Name()]
			if !ok {
				continue
			}
			for _, f := range facts {
				if ff, ok := f.(*FuncFact); ok {
					seen[fn.Name()] = true
					got := len(ff.Moves) > 0 && ff.Moves[0]
					if got != want {
						t.Errorf("%s: Moves=%v, want Moves[0]=%v", fn.Name(), ff.Moves, want)
					}
				}
			}
		}
	}
	for name := range wantMoves {
		if !seen[name] {
			t.Errorf("missing FuncFact for %s", name)
		}
	}
}

// TestInterfaceCarriesSyncMoves verifies complete vs incomplete interface carriesSync resolution
// for Moves propagation:
//   - unexported helper with completely resolved sync-carrying concrete types skips Moves;
//   - unexported helper with a non-sync concrete type or mixed concrete types keeps Moves;
//   - exported helper with open callers keeps Moves, while a cross-package caller passing a
//     concrete sync-carrying implementation avoids transferMove, and a caller passing a non-sync
//     or unresolved interface still gets SAFE003.
func TestInterfaceCarriesSyncMoves(t *testing.T) {
	const lib = `package lib

import "sync"

type Service interface {
	Work()
}

type SyncSvc struct {
	mu sync.Mutex
	n  int
}

func (s *SyncSvc) Work() { s.mu.Lock(); s.n++; s.mu.Unlock() } // want Work:"ownership summary"

type PlainSvc struct {
	n int
}

func (p *PlainSvc) Work() { p.n++ } // want Work:"ownership summary"

// Unexported helper called only with *SyncSvc: complete resolution, all carry sync -> no Moves.
func startSynced(s Service) {
	go s.Work() // want "SAFE002"
}

func callStartSynced() {
	s := &SyncSvc{}
	startSynced(s)
	s.Work()
}

// Unexported helper called with both *SyncSvc and *PlainSvc: not all carry sync -> Moves stays true.
func startMixed(s Service) {
	go s.Work() // want "SAFE002"
}

func callStartMixed() {
	s := &SyncSvc{}
	startMixed(s)
	p := &PlainSvc{}
	startMixed(p)
	p.Work() // want "SAFE003"
}

// Exported helper: open callers -> incomplete resolution inside lib -> Moves stays true.
func StartExported(s Service) { // want StartExported:"ownership summary"
	go s.Work() // want "SAFE002"
}
`
	const caller = `package app

import "lib"

func callWithSyncConcrete() {
	s := &lib.SyncSvc{}
	lib.StartExported(s)
	s.Work()
}

func callWithPlainConcrete() {
	p := &lib.PlainSvc{}
	lib.StartExported(p)
	p.Work() // want "SAFE003"
}

func callWithUnresolvedIface(s lib.Service) {
	lib.StartExported(s) // want "SAFE002"
	s.Work()             // want "SAFE003"
}
`
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"lib/lib.go": lib,
		"app/app.go": caller,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "lib", "app")
}
