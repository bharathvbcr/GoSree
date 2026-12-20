//go:build unix && cgo

package gusseterr

/*
#cgo noescape gosree_gusset_init
#cgo nocallback gosree_gusset_init
#cgo LDFLAGS: -L${SRCDIR}/../../rust/target/gusset
int gosree_gusset_init(void);
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/bharathvbcr/gusset"
)

const (
	opcodeSolve         uint32 = 0
	opcodeSelfTestPanic uint32 = 0x7fff_0001
	maxInlineFrame             = 4096

	readerStripeBits = 6
	readerStripes    = 1 << readerStripeBits // 64 cache-line-padded reader stripes

	maxPooledBuffers  = 64      // max retained reusable Rust input buffers per handle
	maxPooledBytes    = 4 << 20 // 4 MiB max total retained Rust input bytes per handle
	maxPooledBufBytes = 1 << 20 // 1 MiB max single pooled input buffer size
)

type engineBuffer interface {
	Bytes() []byte
	Free() error
}

type engineHandle interface {
	Call(ctx context.Context, payload []byte) ([]byte, error)
	NewBuffer(size int) (engineBuffer, error)
	CallBuffer(ctx context.Context, in engineBuffer) (engineBuffer, error)
	Close() error
}

type gussetHandleAdapter struct {
	*gusset.Handle
}

func (a gussetHandleAdapter) NewBuffer(size int) (engineBuffer, error) {
	b, err := a.Handle.NewBuffer(size)
	if err != nil {
		return nil, err
	}
	return b, nil
}

func (a gussetHandleAdapter) CallBuffer(ctx context.Context, in engineBuffer) (engineBuffer, error) {
	b, err := a.Handle.CallBuffer(ctx, in.(*gusset.Buffer))
	if err != nil {
		return nil, err
	}
	return b, nil
}

type paddedInt64 struct {
	v   atomic.Int64
	pad [56]byte
}

type pooledBuf struct {
	buf        engineBuffer
	size       int
	lruPrev    *pooledBuf
	lruNext    *pooledBuf
	bucketPrev *pooledBuf
	bucketNext *pooledBuf
}

// managedHandle owns one engineHandle together with its striped reader
// counters (ordering Buffer slice accesses against Handle.Close) and a bounded
// per-handle free list of reusable Rust input buffers.
type managedHandle struct {
	engineHandle
	closing   atomic.Bool
	closeOnce sync.Once
	closeErr  error

	// readers orders reads/writes of Rust-owned Buffer slices against Handle.Close
	// without bouncing a single cache line across concurrent goroutines.
	readers [readerStripes]paddedInt64

	// Bounded per-handle free list of reusable Rust input buffers (> maxInlineFrame).
	poolMu      sync.Mutex
	poolDrained bool
	poolBuckets map[int]*pooledBuf
	lruHead     *pooledBuf
	lruTail     *pooledBuf
	poolCount   int
	poolBytes   int
}

var (
	registerOnce sync.Once
	registerErr  error

	engineMu       sync.Mutex
	current        atomic.Pointer[managedHandle]
	closed         atomic.Bool
	opens          atomic.Int64
	crossings      atomic.Int64
	openHandle     = defaultOpenHandle
	shutdownGusset = gusset.Shutdown
)

func clampPoolSize(n int) int {
	if n < 1 {
		return 1
	}
	if n > gusset.MaxPoolSize {
		return gusset.MaxPoolSize
	}
	return n
}

func desiredPoolSize() int {
	return clampPoolSize(runtime.GOMAXPROCS(0))
}

func newManagedHandle(h engineHandle) *managedHandle {
	return &managedHandle{
		engineHandle: h,
		poolBuckets:  make(map[int]*pooledBuf),
	}
}

func stripeIndex(b engineBuffer) uint64 {
	var addr uint64
	if gb, ok := b.(*gusset.Buffer); ok {
		addr = uint64(uintptr(unsafe.Pointer(gb))) >> 6
	} else {
		words := *(*[2]uintptr)(unsafe.Pointer(&b))
		addr = uint64(words[1]) >> 6
	}
	return (addr * 0x9e3779b97f4a7c15) >> (64 - readerStripeBits)
}

func (m *managedHandle) withBuffer(b engineBuffer, fn func([]byte) bool) bool {
	if m.closing.Load() {
		return false
	}
	stripe := &m.readers[stripeIndex(b)].v
	stripe.Add(1)
	if m.closing.Load() {
		stripe.Add(-1)
		return false
	}
	defer stripe.Add(-1)
	return fn(b.Bytes())
}

func (m *managedHandle) drainReaders() {
	m.closing.Store(true)
	for i := range m.readers {
		for m.readers[i].v.Load() != 0 {
			runtime.Gosched()
		}
	}
}

func (m *managedHandle) unlinkLocked(e *pooledBuf) {
	if e.lruPrev != nil {
		e.lruPrev.lruNext = e.lruNext
	} else {
		m.lruHead = e.lruNext
	}
	if e.lruNext != nil {
		e.lruNext.lruPrev = e.lruPrev
	} else {
		m.lruTail = e.lruPrev
	}
	e.lruPrev = nil
	e.lruNext = nil

	if e.bucketPrev != nil {
		e.bucketPrev.bucketNext = e.bucketNext
	} else if e.bucketNext != nil {
		m.poolBuckets[e.size] = e.bucketNext
	} else {
		delete(m.poolBuckets, e.size)
	}
	if e.bucketNext != nil {
		e.bucketNext.bucketPrev = e.bucketPrev
	}
	e.bucketPrev = nil
	e.bucketNext = nil

	m.poolCount--
	m.poolBytes -= e.size
}

func (m *managedHandle) pushHeadLocked(e *pooledBuf) {
	e.lruPrev = nil
	e.lruNext = m.lruHead
	if m.lruHead != nil {
		m.lruHead.lruPrev = e
	} else {
		m.lruTail = e
	}
	m.lruHead = e

	if m.poolBuckets == nil {
		m.poolBuckets = make(map[int]*pooledBuf)
	}
	head := m.poolBuckets[e.size]
	e.bucketPrev = nil
	e.bucketNext = head
	if head != nil {
		head.bucketPrev = e
	}
	m.poolBuckets[e.size] = e

	m.poolCount++
	m.poolBytes += e.size
}

func (m *managedHandle) acquireBuffer(size int) (*pooledBuf, error) {
	if size > maxInlineFrame && size <= maxPooledBufBytes && !m.closing.Load() {
		m.poolMu.Lock()
		if !m.poolDrained {
			if e := m.poolBuckets[size]; e != nil {
				m.unlinkLocked(e)
				m.poolMu.Unlock()
				return e, nil
			}
		}
		m.poolMu.Unlock()
	}
	buf, err := m.NewBuffer(size)
	if err != nil {
		return nil, err
	}
	return &pooledBuf{buf: buf, size: size}, nil
}

func (m *managedHandle) releaseBuffer(entry *pooledBuf) {
	if entry == nil {
		return
	}
	if entry.size <= maxInlineFrame || entry.size > maxPooledBufBytes || m.closing.Load() {
		_ = entry.buf.Free()
		return
	}
	var evicted []engineBuffer
	m.poolMu.Lock()
	if m.poolDrained {
		m.poolMu.Unlock()
		_ = entry.buf.Free()
		return
	}
	for m.lruTail != nil && (m.poolCount >= maxPooledBuffers || m.poolBytes+entry.size > maxPooledBytes) {
		oldest := m.lruTail
		m.unlinkLocked(oldest)
		evicted = append(evicted, oldest.buf)
	}
	m.pushHeadLocked(entry)
	m.poolMu.Unlock()

	for _, b := range evicted {
		_ = b.Free()
	}
}

func (m *managedHandle) drainPool() {
	m.poolMu.Lock()
	m.poolDrained = true
	if m.poolCount == 0 {
		m.poolMu.Unlock()
		return
	}
	toFree := make([]engineBuffer, 0, m.poolCount)
	for e := m.lruHead; e != nil; {
		next := e.lruNext
		toFree = append(toFree, e.buf)
		e.lruPrev = nil
		e.lruNext = nil
		e.bucketPrev = nil
		e.bucketNext = nil
		e = next
	}
	m.lruHead = nil
	m.lruTail = nil
	clear(m.poolBuckets)
	m.poolCount = 0
	m.poolBytes = 0
	m.poolMu.Unlock()

	for _, b := range toFree {
		_ = b.Free()
	}
}

func (m *managedHandle) close() error {
	m.closeOnce.Do(func() {
		m.drainReaders()
		m.drainPool()
		m.closeErr = m.Close()
	})
	return m.closeErr
}

var cGosreeGussetInit = func() int {
	return int(C.gosree_gusset_init())
}

func defaultOpenHandle() (engineHandle, error) {
	h, err := gusset.Open(gusset.WithPoolSize(desiredPoolSize()))
	if err != nil {
		return nil, err
	}
	return gussetHandleAdapter{h}, nil
}

func register() error {
	n := cGosreeGussetInit()
	if n < 0 {
		return fmt.Errorf("gusseterr: engine initialization panicked (code %d)", n)
	}
	if n != 0 {
		return fmt.Errorf("gusseterr: %d engine opcodes failed to register", n)
	}
	return nil
}

// NativeActive reports whether the in-process Rust Gusset engine is linked.
func NativeActive() bool { return true }

// Crossings reports the total number of FFI crossings performed on the shared handle.
func Crossings() int64 { return crossings.Load() }

// Opens reports the total number of shared handles opened in this process.
func Opens() int64 { return opens.Load() }

func sharedHandle() (*managedHandle, error) {
	if m := current.Load(); m != nil {
		return m, nil
	}
	engineMu.Lock()
	defer engineMu.Unlock()
	if closed.Load() {
		return nil, ErrClosed
	}
	if m := current.Load(); m != nil {
		return m, nil
	}
	registerOnce.Do(func() { registerErr = register() })
	if registerErr != nil {
		return nil, registerErr
	}
	raw, err := openHandle()
	if err != nil {
		return nil, err
	}
	m := newManagedHandle(raw)
	opens.Add(1)
	current.Store(m)
	return m, nil
}

func retire(m *managedHandle) {
	if current.CompareAndSwap(m, nil) {
		go func() { _ = closeHandle(m) }()
	}
}

func closeHandle(m *managedHandle) error {
	return m.close()
}

func poisoned(err error) bool {
	return errors.Is(err, gusset.ErrPanic) || errors.Is(err, gusset.ErrPoisoned)
}

func withBuffer(m *managedHandle, b engineBuffer, fn func([]byte) bool) bool {
	return m.withBuffer(b, fn)
}

func roundTrip(ctx context.Context, m *managedHandle, frame []byte) ([]byte, error) {
	if len(frame) <= maxInlineFrame {
		return m.Call(ctx, frame)
	}
	in, err := m.acquireBuffer(len(frame))
	if err != nil {
		return nil, err
	}
	if !withBuffer(m, in.buf, func(dst []byte) bool {
		if len(dst) != len(frame) {
			return false
		}
		copy(dst, frame)
		return true
	}) {
		_ = in.buf.Free()
		return nil, fmt.Errorf("gusseterr: input buffer unavailable: %w", gusset.ErrClosed)
	}
	out, err := m.CallBuffer(ctx, in.buf)
	if err != nil {
		_ = in.buf.Free()
		return nil, err
	}
	m.releaseBuffer(in)
	defer out.Free()
	var result []byte
	if !withBuffer(m, out, func(src []byte) bool {
		if src == nil {
			return false
		}
		result = append([]byte(nil), src...)
		return true
	}) {
		return nil, fmt.Errorf("gusseterr: output buffer unavailable: %w", gusset.ErrClosed)
	}
	return result, nil
}

// SolveFrame sends a GSE1 request frame to the Rust Gusset engine and returns
// the GSR1 response frame, automatically retiring a poisoned handle and
// retrying once if a concurrent handle close raced the call.
func SolveFrame(ctx context.Context, frame []byte) ([]byte, error) {
	if ctx == nil {
		return nil, errors.New("gusseterr: nil context")
	}
	// Pin opcode 0 so no caller context carrying opcodeSelfTestPanic can reach the shared handle.
	sctx := gusset.ContextWithOpcode(ctx, opcodeSolve)
	for attempt := range 2 {
		h, err := sharedHandle()
		if err != nil {
			return nil, err
		}
		crossings.Add(1)
		out, err := roundTrip(sctx, h, frame)
		if err == nil {
			return out, nil
		}
		if poisoned(err) {
			retire(h)
			return nil, err
		}
		if attempt == 0 && errors.Is(err, gusset.ErrClosed) && !closed.Load() {
			continue
		}
		var ge *gusset.Error
		if errors.As(err, &ge) {
			if refusal := engineRefusal(ge.Msg, err); refusal != nil {
				return nil, refusal
			}
		}
		return nil, err
	}
	return nil, ErrClosed
}

// Solve encodes funcs into one batched GSE1 frame, solves the entire package in
// Rust over Gusset in a single FFI crossing, and decodes the GSR1 response.
func Solve(ctx context.Context, funcs []FuncIR) (PackageResult, error) {
	req, err := EncodePackage(funcs)
	if err != nil {
		return PackageResult{}, err
	}
	resp, err := SolveFrame(ctx, req)
	if err != nil {
		return PackageResult{}, err
	}
	return DecodeResult(resp)
}

// Check verifies the linked libgusset.a umbrella answers both empty and
// non-trivial CFG frames accurately without triggering any panic.
func Check(ctx context.Context) error {
	if ctx == nil {
		return errors.New("gusseterr: nil context")
	}
	sample := []FuncIR{
		{
			Flags:     FuncReturnsError,
			SlotFlags: []uint8{SlotIsError},
			Blocks: []BlockIR{
				{
					Ops:  []OpIR{{Kind: OpUnhandledErr, SiteID: 42}},
					Term: Terminator{Kind: TermReturn, SiteID: 43, RetSlot: NoneU32},
				},
			},
		},
	}
	got, err := Solve(ctx, sample)
	if err != nil {
		return fmt.Errorf("gusseterr check solve: %w", err)
	}
	want, err := SolveOracle(ctx, sample)
	if err != nil {
		return fmt.Errorf("gusseterr check oracle: %w", err)
	}
	if len(got.Findings) != len(want.Findings) || got.Findings[0] != want.Findings[0] {
		return fmt.Errorf("gusseterr check mismatch: got %+v, want %+v", got, want)
	}
	return nil
}

// SelfTest runs Check, induces a real Rust panic inside libgusset.a on a
// throwaway handle (proving ErrPanic -> ErrPoisoned containment), and verifies
// the shared handle still solves cleanly afterward.
func SelfTest(ctx context.Context) error {
	if err := Check(ctx); err != nil {
		return err
	}
	if _, err := sharedHandle(); err != nil {
		return err
	}
	h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithOpcode(opcodeSelfTestPanic))
	if err != nil {
		return fmt.Errorf("gusseterr self-test open: %w", err)
	}
	defer h.Close()
	if _, err := h.Call(ctx, nil); !errors.Is(err, gusset.ErrPanic) {
		return fmt.Errorf("gusseterr self-test panic returned %v, want ErrPanic", err)
	}
	if _, err := h.Call(ctx, nil); !errors.Is(err, gusset.ErrPoisoned) {
		return fmt.Errorf("gusseterr post-panic call returned %v, want ErrPoisoned", err)
	}
	return Check(ctx)
}

var drainGussetLogs = gusset.DrainLogs

// DrainLogs drains Gusset's internal Rust log ring into w.
func DrainLogs(w io.Writer) (int, error) {
	buf := make([]byte, 64<<10)
	total := 0
	for {
		n := drainGussetLogs(buf)
		if n <= 0 {
			return total, nil
		}
		if n > len(buf) {
			n = len(buf)
		}
		wrote, err := w.Write(buf[:n])
		total += wrote
		if err != nil {
			return total, err
		}
	}
}

// RustAllocatedBytes returns the current live heap bytes tracked by the
// Counting<System> global allocator inside libgusset.a.
func RustAllocatedBytes() uint64 {
	return gusset.Stats().LiveBytes
}

// Close closes the shared handle and rejects subsequent calls with ErrClosed.
func Close() error {
	engineMu.Lock()
	defer engineMu.Unlock()
	closed.Store(true)
	m := current.Swap(nil)
	if m == nil {
		return nil
	}
	return closeHandle(m)
}

// Shutdown drains Gusset process-wide within drain and closes the shared handle.
func Shutdown(drain time.Duration) error {
	engineMu.Lock()
	closed.Store(true)
	m := current.Swap(nil)
	engineMu.Unlock()
	if m != nil {
		m.drainReaders()
		m.drainPool()
	}
	shutdownErr := shutdownGusset(drain)
	var closeErr error
	if m != nil {
		closeErr = closeHandle(m)
	}
	return errors.Join(shutdownErr, closeErr)
}
