package moves

// ---- Select edge-specific receive joins ----

// Use inside the matching select receive case is joined; sibling branch returns.
func selectEdgeJoinClean(other <-chan struct{}) int {
	x := 0
	_ = x
	c := make(chan struct{})
	go func() {
		x = 1
		close(c)
	}()
	select {
	case <-c:
		x = 2
		return x
	case <-other:
		return 0
	}
}

// Use after select is clean when the non-joining sibling branch returns.
func selectEdgeJoinPostClean(other <-chan struct{}) int {
	x := 0
	_ = x
	c := make(chan struct{})
	go func() {
		x = 1
		close(c)
	}()
	select {
	case <-c:
	case <-other:
		return 0
	}
	x = 2
	return x
}

// Use on the sibling select branch is NOT joined and must remain flagged.
func selectEdgeJoinSiblingFlagged(other <-chan struct{}) int {
	x := 0
	_ = x
	c := make(chan struct{})
	go func() {
		x = 1
		close(c)
	}()
	select {
	case <-c:
		return x
	case <-other:
		x = 2 // want `SAFE003: variable x is used after it was captured by a goroutine.*not one that joins`
		return x
	}
}

// Use on the default branch is NOT joined and must remain flagged.
func selectEdgeJoinDefaultFlagged() int {
	x := 0
	_ = x
	c := make(chan struct{})
	go func() {
		x = 1
		close(c)
	}()
	select {
	case <-c:
		return x
	default:
		x = 2 // want `SAFE003: variable x is used after it was captured by a goroutine.*not one that joins`
		return x
	}
}

// Blocking select with a dead unbuffered send sibling (zero receivers anywhere) joins post-select.
func selectDeadUnbufferedSiblingClean() int {
	x := 0
	_ = x
	c := make(chan bool)
	dead := make(chan bool)
	go func() {
		x = 1
		select {
		case c <- true:
		case dead <- true:
		}
	}()
	select {
	case <-c:
	case dead <- true:
	}
	x = 2
	return x
}

// Buffered send sibling can complete immediately and must NOT be treated as dead.
func selectBufferedSiblingFlagged() int {
	x := 0
	_ = x
	c := make(chan bool)
	buf := make(chan bool, 1)
	go func() {
		x = 1
		select {
		case c <- true:
		case buf <- true:
		}
	}()
	select {
	case <-c:
	case buf <- true:
	}
	x = 2 // want `SAFE003: variable x is used after it was captured by a goroutine.*not one that joins`
	return x
}

// ---- Loop-local channel identity ----

// Channel allocated fresh inside the loop body joins each iteration before the next spawn.
func loopLocalChanClean() int {
	x := 0
	for range 3 {
		c := make(chan struct{})
		go func() {
			x++
			close(c)
		}()
		<-c
	}
	return x
}

// Channel allocated outside the loop cannot distinguish iterations and must remain flagged.
func loopOuterChanFlagged() int {
	x := 0
	c := make(chan struct{}, 3)
	for range 3 {
		go func() { // want `SAFE003: variable x is used after it was captured by a goroutine`
			x++
			c <- struct{}{}
		}()
		<-c
	}
	return x
}

// Loop-local channel whose select does not join on every back-edge path must remain flagged.
func loopLocalChanUnjoinedBackEdge(other <-chan struct{}) int {
	x := 0
	for range 3 {
		c := make(chan struct{})
		go func() { // want `SAFE003: variable x is used after it was captured by a goroutine`
			x++
			close(c)
		}()
		select {
		case <-c:
		case <-other:
		}
	}
	return x
}

// ---- Sequential turn-taking on one channel ----

// Two goroutines reusing one channel in strict sequential turns separated by <-c.
func sequentialTurnsClean() int {
	x := 0
	c := make(chan int, 1)
	go func() {
		x = 1
		c <- 1
	}()
	<-c
	go func() {
		x = 2
		c <- 1
	}()
	<-c
	return x
}

// Prior turn calling close(c) leaves c permanently closed, so the second <-c does not join.
func sequentialTurnsCloseFlagged() int {
	x := 0
	c := make(chan int, 1)
	go func() {
		x = 1
		close(c)
	}()
	<-c
	go func() { // want `SAFE003: variable x is used after it was captured by a goroutine.*not one that joins`
		x = 2
		c <- 1
	}()
	<-c
	return x // want `SAFE003: variable x is used after it was captured by a goroutine.*not one that joins`
}

// ---- Interprocedural ChanReleases helpers ----

func helperDeferClose(p *int, done chan struct{}) {
	defer close(done)
	*p = 42
}

func helperWriteAfterSend(p *int, done chan struct{}) {
	done <- struct{}{}
	*p = 42
}

// Helper that cleanly closes done on exit joins via select edge.
func helperChanReleaseClean(other <-chan struct{}) int {
	p := new(int)
	done := make(chan struct{})
	go func() {
		helperDeferClose(p, done)
	}()
	select {
	case <-done:
		return *p
	case <-other:
		return 0
	}
}

// Helper that mutates p after sending on done is NOT a clean release and must remain flagged.
func helperChanReleaseDirtyFlagged() int {
	p := new(int)
	done := make(chan struct{})
	go func() {
		helperWriteAfterSend(p, done)
	}()
	<-done
	return *p // want `SAFE003: variable p is used after it was captured by a goroutine.*not one that joins`
}

// ---- Request-reply future struct protocol ----

type futureInterface interface {
	Error() error
}

type baseFuture struct {
	err        error
	errCh      chan error
	shutdownCh chan struct{}
}

func (f *baseFuture) init() {
	f.errCh = make(chan error, 1)
}

func (f *baseFuture) Error() error { // want Error:"ownership summary"
	if f.err != nil {
		return f.err
	}
	select {
	case f.err = <-f.errCh:
	case <-f.shutdownCh:
	}
	return f.err
}

type resultFuture struct {
	baseFuture
	result int
}

// Sending a locally allocated future in select, waiting via Error(), and reading result is clean.
func futureWaitMethodClean(reqCh chan *resultFuture, shutdown <-chan struct{}) (int, error) {
	f := &resultFuture{}
	f.init()
	select {
	case reqCh <- f:
	case <-shutdown:
		return 0, nil
	}
	if err := f.Error(); err != nil {
		return 0, err
	}
	return f.result, nil
}

// Loop-local future waited directly on f.errCh in select is clean.
func futureDirectSelectLoopClean(reqCh chan *baseFuture, stop <-chan struct{}) error {
	for range 3 {
		f := &baseFuture{}
		f.init()
		reqCh <- f
		select {
		case err := <-f.errCh:
			if err != nil {
				return err
			}
		case <-stop:
			return nil
		}
	}
	return nil
}

// Returning a locally allocated future handle after sending it in select is clean.
func futureReturnHandleClean(reqCh chan *resultFuture, shutdown <-chan struct{}) futureInterface {
	f := &resultFuture{}
	f.init()
	select {
	case reqCh <- f:
		return f
	case <-shutdown:
		return nil
	}
}

// Mutating a future field BEFORE waiting via Error() must still be flagged as SAFE003.
func futurePreWaitMutationFlagged(reqCh chan *resultFuture) int {
	f := &resultFuture{}
	f.init()
	reqCh <- f
	f.result = 7 // want `SAFE003: composite literal is used after it was sent on a channel`
	_ = f.Error()
	return f.result
}

// Returning a plain non-future struct after sending it on a channel must still be flagged.
func nonFutureReturnFlagged(ch chan *Job) *Job {
	j := &Job{}
	ch <- j
	return j // want `SAFE003: composite literal is used after it was sent on a channel`
}

// ---- Start-barrier (pre-signal) and C2 soundness ----

// Unbuffered start-barrier: parent writes before <-c unblocks the goroutine.
func startBarrierUnbufferedClean() {
	v := 0
	_ = v
	c := make(chan int)
	go func() {
		c <- 0
		v = 2
	}()
	v = 1
	<-c
}

// Buffered channel does NOT block the goroutine before v = 2; must remain flagged.
func startBarrierBufferedFlagged() {
	v := 0
	_ = v
	c := make(chan int, 1)
	go func() {
		c <- 0
		v = 2
	}()
	v = 1 // want `SAFE003: variable v is used after it was captured by a goroutine`
	<-c
}

// C2 soundness regression guard (fp5.H4): post-send <-done must never excuse pre-join channel hand-off.
func c2PreJoinHandoffFlagged() {
	j := &Job{}
	ch := make(chan *Job, 1)
	go func() { x := <-ch; x.ID = 5 }()
	done := make(chan bool)
	go func() { _ = j.ID; done <- true }()
	ch <- j // want `SAFE003: variable j is used after it was captured by a goroutine`
	<-done
}
