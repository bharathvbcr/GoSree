//go:build unix && cgo

package gusseterr

import (
	"context"
	"runtime"
	"sync"
	"testing"

	"github.com/bharathvbcr/gusset"
)

func TestClampPoolSize(t *testing.T) {
	cases := []struct {
		in   int
		want int
	}{
		{-5, 1},
		{0, 1},
		{1, 1},
		{4, 4},
		{64, 64},
		{gusset.MaxPoolSize, gusset.MaxPoolSize},
		{gusset.MaxPoolSize + 1, gusset.MaxPoolSize},
		{gusset.MaxPoolSize * 4, gusset.MaxPoolSize},
	}
	for _, tc := range cases {
		if got := clampPoolSize(tc.in); got != tc.want {
			t.Errorf("clampPoolSize(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
	wantDesired := clampPoolSize(runtime.GOMAXPROCS(0))
	if got := desiredPoolSize(); got != wantDesired {
		t.Errorf("desiredPoolSize() = %d, want %d", got, wantDesired)
	}
}

func openTestManagedHandle(t *testing.T) *managedHandle {
	t.Helper()
	registerOnce.Do(func() { registerErr = register() })
	if registerErr != nil {
		t.Fatalf("register failed: %v", registerErr)
	}
	h, err := gusset.Open(gusset.WithPoolSize(1))
	if err != nil {
		t.Fatalf("gusset.Open failed: %v", err)
	}
	m := newManagedHandle(gussetHandleAdapter{h})
	t.Cleanup(func() { _ = m.close() })
	return m
}

func TestManagedHandleBufferPoolReuseAndCaps(t *testing.T) {
	m := openTestManagedHandle(t)

	// Exact-size reuse: acquiring, releasing, and re-acquiring the same size reuses the buffer.
	e1, err := m.acquireBuffer(8192)
	if err != nil {
		t.Fatalf("acquireBuffer(8192) failed: %v", err)
	}
	id1 := e1.buf.(*gusset.Buffer).ID()
	if id1 == 0 {
		t.Fatal("expected non-zero Rust buffer ID")
	}
	m.releaseBuffer(e1)

	// Mismatched size must NOT reuse the 8192-byte buffer.
	eOther, err := m.acquireBuffer(8193)
	if err != nil {
		t.Fatalf("acquireBuffer(8193) failed: %v", err)
	}
	if eOther.buf.(*gusset.Buffer).ID() == id1 {
		t.Fatal("mismatched size reused 8192-byte buffer")
	}
	m.releaseBuffer(eOther)

	// Re-acquiring 8192 must return the pooled buffer with id1.
	e2, err := m.acquireBuffer(8192)
	if err != nil {
		t.Fatalf("second acquireBuffer(8192) failed: %v", err)
	}
	if e2.buf.(*gusset.Buffer).ID() != id1 {
		t.Fatalf("expected pooled buffer ID %d, got %d", id1, e2.buf.(*gusset.Buffer).ID())
	}
	m.releaseBuffer(e2)

	// Oversized single buffer (> maxPooledBufBytes) is never retained.
	m.poolMu.Lock()
	countBefore, bytesBefore := m.poolCount, m.poolBytes
	m.poolMu.Unlock()

	eBig, err := m.acquireBuffer(maxPooledBufBytes + 64)
	if err != nil {
		t.Fatalf("acquireBuffer(oversized) failed: %v", err)
	}
	m.releaseBuffer(eBig)

	m.poolMu.Lock()
	if m.poolCount != countBefore || m.poolBytes != bytesBefore {
		m.poolMu.Unlock()
		t.Fatalf("oversized buffer was retained: count %d->%d, bytes %d->%d", countBefore, m.poolCount, bytesBefore, m.poolBytes)
	}
	m.poolMu.Unlock()

	// Exceeding maxPooledBuffers evicts oldest entries and keeps poolCount bounded.
	live := make([]*pooledBuf, 0, maxPooledBuffers+10)
	for range maxPooledBuffers + 10 {
		e, err := m.acquireBuffer(8192)
		if err != nil {
			t.Fatalf("acquireBuffer burst failed: %v", err)
		}
		live = append(live, e)
	}
	for _, e := range live {
		m.releaseBuffer(e)
	}
	m.poolMu.Lock()
	if m.poolCount > maxPooledBuffers || m.poolBytes > maxPooledBytes {
		t.Fatalf("pool exceeded caps: count=%d (max %d), bytes=%d (max %d)", m.poolCount, maxPooledBuffers, m.poolBytes, maxPooledBytes)
	}
	m.poolMu.Unlock()

	// Shifting to larger buffers evicts older entries to stay within maxPooledBytes.
	for range 6 {
		e, err := m.acquireBuffer(maxPooledBufBytes)
		if err != nil {
			t.Fatalf("acquireBuffer(maxPooledBufBytes) failed: %v", err)
		}
		m.releaseBuffer(e)
	}
	m.poolMu.Lock()
	if m.poolCount > maxPooledBuffers || m.poolBytes > maxPooledBytes {
		t.Fatalf("pool exceeded byte cap after size shift: count=%d (max %d), bytes=%d (max %d)", m.poolCount, maxPooledBuffers, m.poolBytes, maxPooledBytes)
	}
	if m.poolCount == 0 {
		t.Fatal("expected large buffers to be cached after eviction")
	}
	m.poolMu.Unlock()

	// Closing the managed handle drains and frees all pooled buffers.
	if err := m.close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}
	m.poolMu.Lock()
	if !m.poolDrained || m.poolCount != 0 || m.poolBytes != 0 || len(m.poolBuckets) != 0 {
		t.Fatalf("pool not cleanly drained on close: drained=%v count=%d bytes=%d buckets=%d", m.poolDrained, m.poolCount, m.poolBytes, len(m.poolBuckets))
	}
	m.poolMu.Unlock()
}

func TestManagedHandleBuffersNotSharedAcrossHandles(t *testing.T) {
	m1 := openTestManagedHandle(t)
	m2 := openTestManagedHandle(t)

	e1, err := m1.acquireBuffer(8192)
	if err != nil {
		t.Fatalf("m1.acquireBuffer failed: %v", err)
	}
	id1 := e1.buf.(*gusset.Buffer).ID()
	m1.releaseBuffer(e1)

	e2, err := m2.acquireBuffer(8192)
	if err != nil {
		t.Fatalf("m2.acquireBuffer failed: %v", err)
	}
	if e2.buf.(*gusset.Buffer).ID() == id1 {
		t.Fatal("m2 unexpectedly reused a buffer owned by m1")
	}
	m2.releaseBuffer(e2)

	// Closing m1 drains m1's pool without disturbing m2's pool.
	if err := m1.close(); err != nil {
		t.Fatalf("m1.close failed: %v", err)
	}
	m2.poolMu.Lock()
	m2Count := m2.poolCount
	m2.poolMu.Unlock()
	if m2Count != 1 {
		t.Fatalf("expected m2 pool count 1 after closing m1, got %d", m2Count)
	}
}

func TestManagedHandleStripedReadersOrderAgainstClose(t *testing.T) {
	const rounds = 8
	const goroutines = 32

	for range rounds {
		m := openTestManagedHandle(t)
		buf, err := m.NewBuffer(8192)
		if err != nil {
			t.Fatalf("NewBuffer failed: %v", err)
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		for g := range goroutines {
			wg.Add(1)
			go func(id byte) {
				defer wg.Done()
				<-start
				for range 64 {
					ok := m.withBuffer(buf, func(b []byte) bool {
						if len(b) == 0 {
							return false
						}
						// Read from the Rust-owned slice; must never race with h.Close().
						_ = b[0] ^ b[len(b)-1] ^ id
						return true
					})
					if !ok {
						return
					}
				}
			}(byte(g))
		}

		close(start)
		runtime.Gosched()
		if err := m.close(); err != nil {
			t.Fatalf("m.close failed: %v", err)
		}
		wg.Wait()
		_ = buf.Free()
	}
}

func TestConcurrentSolveFrameSteadyStateSingleHandle(t *testing.T) {
	ctx := context.Background()
	// Build a valid frame > maxInlineFrame (4096 B) so it exercises the pooled buffer path.
	funcs := make([]FuncIR, 100)
	for i := range funcs {
		funcs[i] = FuncIR{
			Flags:     FuncReturnsError,
			SlotFlags: []uint8{SlotIsError, 0, 0, 0},
			Blocks: []BlockIR{
				{
					Ops: []OpIR{
						{Kind: OpUnhandledErr, SiteID: uint32(i*4 + 1)},
						{Kind: OpBindErr, SiteID: uint32(i*4 + 2), SlotA: 0},
						{Kind: OpObserveErr, SiteID: uint32(i*4 + 3), SlotA: 0},
					},
					Term: Terminator{Kind: TermReturn, SiteID: uint32(i*4 + 4), RetSlot: NoneU32},
				},
			},
		}
	}
	req, err := EncodePackage(funcs)
	if err != nil {
		t.Fatalf("EncodePackage failed: %v", err)
	}
	if len(req) <= maxInlineFrame {
		t.Fatalf("test frame length %d must exceed maxInlineFrame (%d)", len(req), maxInlineFrame)
	}

	want, err := SolveFrame(ctx, req)
	if err != nil {
		t.Fatalf("warmup SolveFrame failed: %v", err)
	}
	opensBefore := Opens()

	const workers = 64
	const iters = 8
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range iters {
				got, err := SolveFrame(ctx, req)
				if err != nil {
					errCh <- err
					return
				}
				if len(got) != len(want) {
					errCh <- ErrClosed
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent SolveFrame error: %v", err)
	}

	if opensAfter := Opens(); opensAfter != opensBefore {
		t.Fatalf("Opens() changed during steady-state concurrent SolveFrame: %d -> %d", opensBefore, opensAfter)
	}
	if live := RustAllocatedBytes(); live > uint64(maxPooledBytes+2<<20) {
		t.Fatalf("RustAllocatedBytes() = %d exceeds bounded ceiling", live)
	}
}
