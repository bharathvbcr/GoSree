package ownership_test

import (
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

func TestForwardedCallbackClosure(t *testing.T) {
	t.Parallel()
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"cb/cb.go": `package cb

import "sync"

type Job struct{ ID int }

type raftState struct {
	state         int
	routinesGroup sync.WaitGroup
}

// Clean wrapper callback spawner: only captures shareable WaitGroup + spawning callback f.
func (r *raftState) goFunc(f func()) {
	r.routinesGroup.Add(1)
	go func() {
		defer r.routinesGroup.Done()
		f()
	}()
}

// Caller passing a closure that captures a post-call-used variable still triggers SAFE003.
func callerRace(r *raftState) {
	j := &Job{ID: 1}
	r.goFunc(func() { j.ID = 2 })
	j.ID = 3 // want "SAFE003"
}

// Clean caller passing a uniquely owned capture triggers no diagnostics.
func callerClean(r *raftState) {
	j := &Job{ID: 1}
	r.goFunc(func() { j.ID = 2 })
}

// Wrapper closure that ALSO captures a non-callback borrowed parameter must still report SAFE002.
func (r *raftState) goFuncWithBorrowed(f func(), extra *Job) {
	r.routinesGroup.Add(1)
	go func() { // want "SAFE002"
		defer r.routinesGroup.Done()
		_ = extra.ID
		f()
	}()
}

// Wrapper closure that accesses a non-shareable field of receiver must still report SAFE002.
func (r *raftState) goFuncWithReceiverField(f func()) {
	r.routinesGroup.Add(1)
	go func() { // want "SAFE002"
		defer r.routinesGroup.Done()
		_ = r.state
		f()
	}()
}

var sharedJob = &Job{ID: 1} // want "SAFE006"

func mutateSharedJob() {
	sharedJob = &Job{ID: 2}
}

// Wrapper closure that ALSO captures a variable aliasing a package global must still report SAFE002.
func (r *raftState) goFuncWithGlobal(f func()) {
	j := sharedJob
	r.routinesGroup.Add(1)
	go func() { // want "SAFE002" "SAFE004"
		defer r.routinesGroup.Done()
		j.ID = 3
		f()
	}()
}

// Wrapper closure that captures a local owned variable used after go must still report SAFE003.
func (r *raftState) goFuncWithLocalRace(f func()) {
	local := &Job{ID: 1}
	r.routinesGroup.Add(1)
	go func() {
		defer r.routinesGroup.Done()
		local.ID = 2
		f()
	}()
	local.ID = 3 // want "SAFE003"
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	analysistest.Run(t, dir, ownership.Analyzer, "cb")
}

func TestInferInternalIsoHelpers(t *testing.T) {
	t.Parallel()
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"helpers/helpers.go": `package helpers

import "sync"

type Job struct{ ID int }

type serverID struct{ Name string }

type leadershipTransferReq struct {
	id *serverID
}

type Raft struct {
	transferCh chan *leadershipTransferReq
}

// Unexported method helper whose callers all pass uniquely owned last-use values clears SAFE002.
func (r *Raft) initiateLeadershipTransfer(id *serverID) {
	req := &leadershipTransferReq{id: id}
	r.transferCh <- req
}

func callerCleanTransfer(r *Raft) {
	id := &serverID{Name: "node-1"}
	r.initiateLeadershipTransfer(id)
}

func callerLoopFresh(r *Raft) {
	for range 3 {
		id := &serverID{Name: "node"}
		r.initiateLeadershipTransfer(id)
	}
}

// Unexported helper where one caller retains an alias / uses after call must NOT be promoted:
// both caller (SAFE003) and helper (SAFE002) stay flagged.
func sendJobRacy(ch chan *Job, j *Job) {
	ch <- j // want "SAFE002"
}

func callerRacy(ch chan *Job) {
	j := &Job{ID: 1}
	sendJobRacy(ch, j)
	j.ID = 2 // want "SAFE003"
}

func callerCleanOnRacyHelper(ch chan *Job) {
	j := &Job{ID: 1}
	sendJobRacy(ch, j)
}

// Unexported helper called in a loop with a loop-outer variable must NOT be promoted.
func sendJobLoopOuter(ch chan *Job, j *Job) {
	ch <- j // want "SAFE002"
}

func callerLoopOuter(ch chan *Job) {
	j := &Job{ID: 1}
	for range 3 {
		sendJobLoopOuter(ch, j) // want "SAFE003"
	}
}

// Unexported helper called with aliased arguments helper(ch, j, j) must NOT be promoted.
func sendJobPair(ch chan *Job, a, b *Job) {
	ch <- a // want "SAFE002"
	_ = b.ID
}

func callerAliasedArgs(ch chan *Job) {
	j := &Job{ID: 1}
	sendJobPair(ch, j, j)
}

// Unexported helper whose own body uses the promoted parameter after sending still gets SAFE003.
func sendJobSelfRace(ch chan *Job, j *Job) {
	ch <- j
	j.ID = 99 // want "SAFE003"
}

func callerForSelfRace(ch chan *Job) {
	j := &Job{ID: 1}
	sendJobSelfRace(ch, j)
}

// Unexported sync.Pool.Put helper called with uniquely owned last-use values clears SAFE002.
func putPooled(p *sync.Pool, j *Job) {
	p.Put(j)
}

func callerPutPooled(p *sync.Pool) {
	j := p.Get().(*Job)
	j.ID = 42
	putPooled(p, j)
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	analysistest.Run(t, dir, ownership.Analyzer, "helpers")
}

func TestInferInternalIsoClosures(t *testing.T) {
	t.Parallel()
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"closures/closures.go": `package closures

import "sync"

type Job struct{ ID int }

// Local non-escaping closure capturing uniquely owned value and deferred once clears SAFE002.
func localDeferredPoolPut(p *sync.Pool) {
	j := p.Get().(*Job)
	cleanup := func() {
		p.Put(j)
	}
	defer cleanup()
	j.ID = 1
}

// Local closure called twice must NOT promote its free variable: SAFE002 stays active.
func localClosureCalledTwice(p *sync.Pool) {
	j := p.Get().(*Job)
	cleanup := func() {
		p.Put(j) // want "SAFE002"
	}
	cleanup()
	cleanup() // want "SAFE003"
}

// Local closure called synchronously with post-call use is inlined and reports SAFE003.
func localClosureUseAfterCall(p *sync.Pool) {
	j := p.Get().(*Job)
	cleanup := func() {
		p.Put(j)
	}
	cleanup()
	j.ID = 2 // want "SAFE003"
}

// Returned cleanup closure pattern (mirrors chi/middleware/compress.go selectEncoder):
// unexported helper returns (pooled, cleanup) and every in-package caller defers cleanup once
// without escaping pooled.
type compressor struct {
	pool *sync.Pool
}

func (c *compressor) selectEncoder() (*Job, func()) {
	pooled := c.pool.Get().(*Job)
	cleanup := func() {
		c.pool.Put(pooled)
	}
	return pooled, cleanup
}

func (c *compressor) handle() {
	enc, cleanup := c.selectEncoder()
	defer cleanup()
	enc.ID = 7
}

// Returned cleanup closure where caller uses value after synchronous cleanup must NOT be promoted.
type badCompressor struct {
	pool *sync.Pool
}

func (c *badCompressor) selectEncoderBad() (*Job, func()) {
	pooled := c.pool.Get().(*Job)
	cleanup := func() {
		c.pool.Put(pooled) // want "SAFE002"
	}
	return pooled, cleanup
}

func (c *badCompressor) handleBad() {
	enc, cleanup := c.selectEncoderBad()
	cleanup()
	enc.ID = 8
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	analysistest.Run(t, dir, ownership.Analyzer, "closures")
}

func TestInferInternalIsoExclusions(t *testing.T) {
	t.Parallel()
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"excl/excl.go": `package excl

type Job struct{ ID int }

// 1. Exported function must NEVER be promoted even if all in-package callers are clean.
func ExportedSend(ch chan *Job, j *Job) { // want ExportedSend:"ownership summary"
	ch <- j // want "SAFE002"
}

func callExported(ch chan *Job) {
	ExportedSend(ch, &Job{ID: 1})
}

// 2. Unexported method implementing a local interface must NEVER be promoted.
type sender interface {
	send(ch chan *Job, j *Job)
}

type impl struct{}

func (*impl) send(ch chan *Job, j *Job) {
	ch <- j // want "SAFE002"
}

func callImpl(ch chan *Job) {
	var s sender = &impl{}
	s.send(ch, &Job{ID: 1})
	(&impl{}).send(ch, &Job{ID: 2})
}

// 3. Function stored in a package global must NEVER be promoted.
var globalSender = sendViaGlobal

func sendViaGlobal(ch chan *Job, j *Job) {
	ch <- j // want "SAFE002"
}

func callGlobal(ch chan *Job) {
	sendViaGlobal(ch, &Job{ID: 1})
	globalSender(ch, &Job{ID: 2})
}

// 4. Function escaping as a dynamic callback argument must NEVER be promoted.
func runDynamic(fn func(chan *Job, *Job), ch chan *Job) {
	fn(ch, &Job{ID: 1})
}

func sendViaDynamic(ch chan *Job, j *Job) {
	ch <- j // want "SAFE002"
}

func callDynamic(ch chan *Job) {
	sendViaDynamic(ch, &Job{ID: 1})
	runDynamic(sendViaDynamic, ch)
}

// 5. Function with zero in-package callers must NEVER be promoted.
func unusedHelper(ch chan *Job, j *Job) {
	ch <- j // want "SAFE002"
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	analysistest.Run(t, dir, ownership.Analyzer, "excl")
}
