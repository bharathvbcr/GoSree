//go:build unix && cgo

package gusseterr

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

type fakeBuffer struct {
	mu    sync.Mutex
	data  []byte
	freed bool
}

func (b *fakeBuffer) CopyFrom(src []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.freed {
		return 0, gusset.ErrClosed
	}
	return copy(b.data, src), nil
}

func (b *fakeBuffer) WithBytes(fn func([]byte)) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.freed {
		return gusset.ErrClosed
	}
	fn(b.data)
	return nil
}

func (b *fakeBuffer) Free() error {
	b.mu.Lock()
	b.freed = true
	b.mu.Unlock()
	return nil
}

type fakeHandle struct {
	callFn       func(ctx context.Context, payload []byte) ([]byte, error)
	newBufferFn  func(size int) (engineBuffer, error)
	callBufferFn func(ctx context.Context, in engineBuffer) (engineBuffer, error)
	closeFn      func() error

	closeCalls atomic.Int32
}

func (h *fakeHandle) Call(ctx context.Context, payload []byte) ([]byte, error) {
	if h.callFn != nil {
		return h.callFn(ctx, payload)
	}
	return append([]byte(nil), payload...), nil
}

func (h *fakeHandle) NewBuffer(size int) (engineBuffer, error) {
	if h.newBufferFn != nil {
		return h.newBufferFn(size)
	}
	return &fakeBuffer{data: make([]byte, size)}, nil
}

func (h *fakeHandle) CallBuffer(ctx context.Context, in engineBuffer) (engineBuffer, error) {
	if h.callBufferFn != nil {
		return h.callBufferFn(ctx, in)
	}
	var copied []byte
	if err := in.WithBytes(func(src []byte) {
		copied = append([]byte(nil), src...)
	}); err != nil {
		return nil, err
	}
	return &fakeBuffer{data: copied}, nil
}

func (h *fakeHandle) Close() error {
	h.closeCalls.Add(1)
	if h.closeFn != nil {
		return h.closeFn()
	}
	return nil
}

func isolateEngineState(t *testing.T) {
	t.Helper()
	engineMu.Lock()
	prevCurrent := current.Swap(nil)
	prevClosed := closed.Swap(false)
	prevOpens := opens.Load()
	prevCrossings := crossings.Load()
	prevOpen := openHandle
	prevShutdown := shutdownGusset
	engineMu.Unlock()

	t.Cleanup(func() {
		engineMu.Lock()
		current.Store(prevCurrent)
		closed.Store(prevClosed)
		opens.Store(prevOpens)
		crossings.Store(prevCrossings)
		openHandle = prevOpen
		shutdownGusset = prevShutdown
		engineMu.Unlock()
	})
}

func TestEngineLifecycle_RetiredCloseDoesNotBlockReplacementWithBuffer(t *testing.T) {
	isolateEngineState(t)

	closeStarted := make(chan struct{})
	releaseClose := make(chan struct{})
	closeDone := make(chan struct{})

	h1 := &fakeHandle{
		callFn: func(_ context.Context, _ []byte) ([]byte, error) {
			return nil, gusset.ErrPanic
		},
		closeFn: func() error {
			close(closeStarted)
			<-releaseClose
			close(closeDone)
			return nil
		},
	}
	h2 := &fakeHandle{}

	var openSeq atomic.Int32
	openHandle = func() (engineHandle, error) {
		switch openSeq.Add(1) {
		case 1:
			return h1, nil
		case 2:
			return h2, nil
		default:
			return nil, errors.New("unexpected open call")
		}
	}

	ctx := context.Background()
	if _, err := SolveFrame(ctx, []byte("small")); !errors.Is(err, gusset.ErrPanic) {
		t.Fatalf("first SolveFrame err = %v, want ErrPanic", err)
	}

	select {
	case <-closeStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("retired handle did not enter Close")
	}

	// Send a large frame (> maxInlineFrame) so roundTrip exercises CopyFrom/WithBytes
	// on the replacement handle while h1.Close() is still blocked.
	largeFrame := bytes.Repeat([]byte("A"), maxInlineFrame+128)
	done := make(chan struct{})
	var got []byte
	var solveErr error
	go func() {
		defer close(done)
		got, solveErr = SolveFrame(ctx, largeFrame)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		close(releaseClose)
		t.Fatal("replacement handle blocked in withBuffer while retired handle was closing")
	}

	if solveErr != nil {
		close(releaseClose)
		t.Fatalf("replacement SolveFrame err = %v, want nil", solveErr)
	}
	if !bytes.Equal(got, largeFrame) {
		close(releaseClose)
		t.Fatalf("replacement SolveFrame returned %d bytes, want %d matching bytes", len(got), len(largeFrame))
	}

	close(releaseClose)
	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("retired handle Close did not finish after release")
	}

	if err := Close(); err != nil {
		t.Fatalf("Close() err = %v", err)
	}
	if got := h1.closeCalls.Load(); got != 1 {
		t.Fatalf("h1 Close calls = %d, want 1", got)
	}
	if got := h2.closeCalls.Load(); got != 1 {
		t.Fatalf("h2 Close calls = %d, want 1", got)
	}
}

func TestEngineLifecycle_WithBufferExcludesCloseOnSameHandle(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(1))
	if err != nil {
		t.Fatalf("gusset.Open() err = %v", err)
	}
	buf, err := h.NewBuffer(len("payload"))
	if err != nil {
		_ = h.Close()
		t.Fatalf("NewBuffer() err = %v", err)
	}
	defer buf.Free()
	if n, err := buf.CopyFrom([]byte("payload")); err != nil || n != len("payload") {
		_ = h.Close()
		t.Fatalf("CopyFrom() = (%d, %v), want (%d, nil)", n, err, len("payload"))
	}

	entered := make(chan struct{})
	releaseCopy := make(chan struct{})
	copyDone := make(chan error, 1)

	go func() {
		var got string
		err := buf.WithBytes(func(src []byte) {
			close(entered)
			<-releaseCopy
			got = string(src)
		})
		if err == nil && got != "payload" {
			err = errors.New("unexpected buffer contents: " + got)
		}
		copyDone <- err
	}()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("WithBytes did not enter callback")
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- h.Close()
	}()

	select {
	case err := <-closeDone:
		close(releaseCopy)
		t.Fatalf("h.Close() returned (%v) while WithBytes was still active", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(releaseCopy)
	if err := <-copyDone; err != nil {
		t.Fatalf("WithBytes err = %v, want nil", err)
	}

	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("h.Close() err = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("h.Close() did not return after WithBytes completed")
	}
}

func TestEngineLifecycle_ShutdownAlwaysClosesActiveHandleOnError(t *testing.T) {
	t.Run("shutdown error still closes handle", func(t *testing.T) {
		isolateEngineState(t)

		wantShutdownErr := errors.New("gusset shutdown timeout")
		h := &fakeHandle{}
		openHandle = func() (engineHandle, error) { return h, nil }
		shutdownGusset = func(time.Duration) error { return wantShutdownErr }

		if _, err := sharedHandle(); err != nil {
			t.Fatalf("sharedHandle() err = %v", err)
		}

		err := Shutdown(10 * time.Millisecond)
		if !errors.Is(err, wantShutdownErr) {
			t.Fatalf("Shutdown() err = %v, want %v", err, wantShutdownErr)
		}
		if got := h.closeCalls.Load(); got != 1 {
			t.Fatalf("handle Close calls = %d, want 1", got)
		}
		if current.Load() != nil {
			t.Fatal("current handle was not cleared on Shutdown error")
		}
		if _, err := SolveFrame(context.Background(), []byte("x")); !errors.Is(err, ErrClosed) {
			t.Fatalf("SolveFrame after Shutdown err = %v, want ErrClosed", err)
		}
	})

	t.Run("shutdown error and close error are joined", func(t *testing.T) {
		isolateEngineState(t)

		wantShutdownErr := errors.New("gusset shutdown failed")
		wantCloseErr := errors.New("handle close failed")
		h := &fakeHandle{
			closeFn: func() error { return wantCloseErr },
		}
		openHandle = func() (engineHandle, error) { return h, nil }
		shutdownGusset = func(time.Duration) error { return wantShutdownErr }

		if _, err := sharedHandle(); err != nil {
			t.Fatalf("sharedHandle() err = %v", err)
		}

		err := Shutdown(10 * time.Millisecond)
		if !errors.Is(err, wantShutdownErr) {
			t.Fatalf("Shutdown() err = %v, want errors.Is(_, %v)", err, wantShutdownErr)
		}
		if !errors.Is(err, wantCloseErr) {
			t.Fatalf("Shutdown() err = %v, want errors.Is(_, %v)", err, wantCloseErr)
		}
		if got := h.closeCalls.Load(); got != 1 {
			t.Fatalf("handle Close calls = %d, want 1", got)
		}
	})

	t.Run("shutdown success closes handle cleanly", func(t *testing.T) {
		isolateEngineState(t)

		h := &fakeHandle{}
		openHandle = func() (engineHandle, error) { return h, nil }
		shutdownGusset = func(time.Duration) error { return nil }

		if _, err := sharedHandle(); err != nil {
			t.Fatalf("sharedHandle() err = %v", err)
		}
		if err := Shutdown(10 * time.Millisecond); err != nil {
			t.Fatalf("Shutdown() err = %v, want nil", err)
		}
		if got := h.closeCalls.Load(); got != 1 {
			t.Fatalf("handle Close calls = %d, want 1", got)
		}
	})
}

func TestEngineLifecycle_ConcurrentRetireCloseShutdownClosesAtMostOnce(t *testing.T) {
	isolateEngineState(t)

	for iter := range 25 {
		engineMu.Lock()
		current.Store(nil)
		closed.Store(false)
		engineMu.Unlock()

		var (
			mu      sync.Mutex
			handles []*fakeHandle
			closeWG sync.WaitGroup
		)

		openHandle = func() (engineHandle, error) {
			h := &fakeHandle{}
			closeWG.Add(1)
			h.closeFn = func() error {
				defer closeWG.Done()
				time.Sleep(time.Millisecond)
				return nil
			}
			mu.Lock()
			handles = append(handles, h)
			mu.Unlock()
			return h, nil
		}
		shutdownGusset = func(time.Duration) error {
			if iter%2 == 0 {
				return errors.New("simulated shutdown error")
			}
			return nil
		}

		mh, err := sharedHandle()
		if err != nil {
			t.Fatalf("iter %d: sharedHandle() err = %v", iter, err)
		}

		largeFrame := bytes.Repeat([]byte("B"), maxInlineFrame+64)
		var wg sync.WaitGroup
		start := make(chan struct{})

		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, _ = SolveFrame(context.Background(), largeFrame)
			}()
		}
		for range 3 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				retire(mh)
			}()
		}
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_ = Close()
		}()
		go func() {
			defer wg.Done()
			<-start
			_ = Shutdown(5 * time.Millisecond)
		}()

		close(start)
		wg.Wait()

		// Ensure any final active handle is closed (no-op if Close/Shutdown already cleared it).
		_ = Close()

		done := make(chan struct{})
		go func() {
			closeWG.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("iter %d: timed out waiting for all opened handles to close", iter)
		}

		mu.Lock()
		for i, h := range handles {
			if got := h.closeCalls.Load(); got != 1 {
				t.Fatalf("iter %d handle %d: Close calls = %d, want 1", iter, i, got)
			}
		}
		mu.Unlock()
	}
}
