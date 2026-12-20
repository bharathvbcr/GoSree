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

	"github.com/bharathvbcr/gusset"
)

const (
	opcodeSolve         uint32 = 0
	opcodeSelfTestPanic uint32 = 0x7fff_0001
	maxInlineFrame             = 4096
	maxShards                  = 16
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

type managedHandle struct {
	engineHandle
	// bufferMem orders reads/writes of Rust-owned Buffer slices against Handle.Close.
	bufferMem sync.RWMutex
	// Padding isolates per-handle locks onto separate CPU cache lines across shards.
	_ [64]byte
}

// handleShard owns one Gusset handle slot. Padding isolates adjacent shards
// onto separate CPU cache lines so concurrent readers on different shards do
// not false-share the atomic handle pointer or mutex.
type handleShard struct {
	mu       sync.Mutex
	handle   atomic.Pointer[managedHandle]
	poolSize int
	_        [64]byte
}

var (
	registerOnce sync.Once
	registerErr  error

	engineMu    sync.Mutex
	shardTable  atomic.Pointer[[]handleShard]
	shardCursor atomic.Uint64
	closed      atomic.Bool
	opens       atomic.Int64
	crossings   atomic.Int64

	openHandle     = defaultOpenHandle
	shutdownGusset = gusset.Shutdown
)

var cGosreeGussetInit = func() int {
	return int(C.gosree_gusset_init())
}

func defaultOpenHandle(poolSize int) (engineHandle, error) {
	h, err := gusset.Open(gusset.WithPoolSize(poolSize))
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

// shardLayout computes the shard count and per-shard worker distribution so
// total Rust worker threads equal clamp(procs, 1, gusset.MaxPoolSize).
func shardLayout(procs int) (shards, baseWorkers, extraWorkers int) {
	total := max(1, min(procs, gusset.MaxPoolSize))
	shards = min(total, maxShards)
	baseWorkers = total / shards
	extraWorkers = total % shards
	return shards, baseWorkers, extraWorkers
}

// NativeActive reports whether the in-process Rust Gusset engine is linked.
func NativeActive() bool { return true }

// Crossings reports the total number of FFI crossings performed on the shared handles.
func Crossings() int64 { return crossings.Load() }

// Opens reports the total number of shared handles opened in this process.
func Opens() int64 { return opens.Load() }

func ensureShards() ([]handleShard, error) {
	if tbl := shardTable.Load(); tbl != nil {
		return *tbl, nil
	}
	engineMu.Lock()
	defer engineMu.Unlock()
	if closed.Load() {
		return nil, ErrClosed
	}
	if tbl := shardTable.Load(); tbl != nil {
		return *tbl, nil
	}
	registerOnce.Do(func() { registerErr = register() })
	if registerErr != nil {
		return nil, registerErr
	}
	nShards, baseWorkers, extraWorkers := shardLayout(runtime.GOMAXPROCS(0))
	shards := make([]handleShard, nShards)
	for i := range nShards {
		ps := baseWorkers
		if i < extraWorkers {
			ps++
		}
		shards[i].poolSize = ps
		raw, err := openHandle(ps)
		if err != nil {
			for j := range i {
				_ = shards[j].close()
			}
			return nil, err
		}
		h := &managedHandle{engineHandle: raw}
		opens.Add(1)
		shards[i].handle.Store(h)
	}
	shardTable.Store(&shards)
	return shards, nil
}

func (s *handleShard) getHandle() (*managedHandle, error) {
	if h := s.handle.Load(); h != nil {
		return h, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if closed.Load() {
		return nil, ErrClosed
	}
	if h := s.handle.Load(); h != nil {
		return h, nil
	}
	raw, err := openHandle(s.poolSize)
	if err != nil {
		return nil, err
	}
	h := &managedHandle{engineHandle: raw}
	opens.Add(1)
	s.handle.Store(h)
	return h, nil
}

func pickShard() (*handleShard, *managedHandle, error) {
	shards, err := ensureShards()
	if err != nil {
		return nil, nil, err
	}
	idx := int((shardCursor.Add(1) - 1) % uint64(len(shards)))
	s := &shards[idx]
	h, err := s.getHandle()
	if err != nil {
		return nil, nil, err
	}
	return s, h, nil
}

func (s *handleShard) retire(h *managedHandle) {
	if s.handle.CompareAndSwap(h, nil) {
		go func() { _ = closeHandle(h) }()
	}
}

func closeHandle(h *managedHandle) error {
	h.bufferMem.Lock()
	defer h.bufferMem.Unlock()
	return h.Close()
}

func (s *handleShard) close() error {
	s.mu.Lock()
	h := s.handle.Swap(nil)
	s.mu.Unlock()
	if h == nil {
		return nil
	}
	return closeHandle(h)
}

func poisoned(err error) bool {
	return errors.Is(err, gusset.ErrPanic) || errors.Is(err, gusset.ErrPoisoned)
}

func withBuffer(h *managedHandle, b engineBuffer, fn func([]byte) bool) bool {
	h.bufferMem.RLock()
	defer h.bufferMem.RUnlock()
	return fn(b.Bytes())
}

func roundTrip(ctx context.Context, h *managedHandle, frame []byte) ([]byte, error) {
	if len(frame) <= maxInlineFrame {
		return h.Call(ctx, frame)
	}
	in, err := h.NewBuffer(len(frame))
	if err != nil {
		return nil, err
	}
	defer in.Free()
	if !withBuffer(h, in, func(dst []byte) bool {
		if len(dst) != len(frame) {
			return false
		}
		copy(dst, frame)
		return true
	}) {
		return nil, fmt.Errorf("gusseterr: input buffer unavailable: %w", gusset.ErrClosed)
	}
	out, err := h.CallBuffer(ctx, in)
	if err != nil {
		return nil, err
	}
	defer out.Free()
	var result []byte
	if !withBuffer(h, out, func(src []byte) bool {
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

func roundTripPackage(ctx context.Context, h *managedHandle, funcs []FuncIR, size int) (PackageResult, error) {
	in, err := h.NewBuffer(size)
	if err != nil {
		return PackageResult{}, err
	}
	defer in.Free()

	var encErr error
	if !withBuffer(h, in, func(dst []byte) bool {
		if len(dst) != size {
			return false
		}
		var n int
		n, encErr = encodePackageInto(dst, funcs, MaxFrameBytes)
		if encErr == nil && n != size {
			encErr = fmt.Errorf("gusseterr: encoded %d bytes, expected %d", n, size)
		}
		return true
	}) {
		return PackageResult{}, fmt.Errorf("gusseterr: input buffer unavailable: %w", gusset.ErrClosed)
	}
	if encErr != nil {
		return PackageResult{}, encErr
	}

	out, err := h.CallBuffer(ctx, in)
	if err != nil {
		return PackageResult{}, err
	}
	defer out.Free()

	var res PackageResult
	var decErr error
	if !withBuffer(h, out, func(src []byte) bool {
		if src == nil {
			return false
		}
		res, decErr = DecodeResult(src)
		return true
	}) {
		return PackageResult{}, fmt.Errorf("gusseterr: output buffer unavailable: %w", gusset.ErrClosed)
	}
	return res, decErr
}

// SolveFrame sends a GSE1 request frame to the Rust Gusset engine and returns
// the GSR1 response frame, automatically retiring a poisoned shard and
// retrying once if a concurrent handle close raced the call.
func SolveFrame(ctx context.Context, frame []byte) ([]byte, error) {
	if ctx == nil {
		return nil, errors.New("gusseterr: nil context")
	}
	// Pin opcode 0 so no caller context carrying opcodeSelfTestPanic can reach the shared handles.
	sctx := gusset.ContextWithOpcode(ctx, opcodeSolve)
	for attempt := range 2 {
		s, h, err := pickShard()
		if err != nil {
			return nil, err
		}
		crossings.Add(1)
		out, err := roundTrip(sctx, h, frame)
		if err == nil {
			return out, nil
		}
		if poisoned(err) {
			s.retire(h)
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
// Frames larger than maxInlineFrame encode directly into a Rust-owned buffer
// and decode directly from the Rust response buffer without intermediate copies.
func Solve(ctx context.Context, funcs []FuncIR) (PackageResult, error) {
	size, err := packageWireSize(funcs, MaxFrameBytes)
	if err != nil {
		return PackageResult{}, err
	}
	if size <= maxInlineFrame {
		buf := make([]byte, size)
		n, err := encodePackageInto(buf, funcs, MaxFrameBytes)
		if err != nil {
			return PackageResult{}, err
		}
		resp, err := SolveFrame(ctx, buf[:n])
		if err != nil {
			return PackageResult{}, err
		}
		return DecodeResult(resp)
	}
	if ctx == nil {
		return PackageResult{}, errors.New("gusseterr: nil context")
	}
	sctx := gusset.ContextWithOpcode(ctx, opcodeSolve)
	for attempt := range 2 {
		s, h, err := pickShard()
		if err != nil {
			return PackageResult{}, err
		}
		crossings.Add(1)
		res, err := roundTripPackage(sctx, h, funcs, size)
		if err == nil {
			return res, nil
		}
		if poisoned(err) {
			s.retire(h)
			return PackageResult{}, err
		}
		if attempt == 0 && errors.Is(err, gusset.ErrClosed) && !closed.Load() {
			continue
		}
		var ge *gusset.Error
		if errors.As(err, &ge) {
			if refusal := engineRefusal(ge.Msg, err); refusal != nil {
				return PackageResult{}, refusal
			}
		}
		return PackageResult{}, err
	}
	return PackageResult{}, ErrClosed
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
// the shared handles still solve cleanly afterward.
func SelfTest(ctx context.Context) error {
	if err := Check(ctx); err != nil {
		return err
	}
	if _, err := ensureShards(); err != nil {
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

// Close closes all shared shard handles and rejects subsequent calls with ErrClosed.
func Close() error {
	engineMu.Lock()
	closed.Store(true)
	tbl := shardTable.Swap(nil)
	engineMu.Unlock()
	if tbl == nil {
		return nil
	}
	var errs []error
	for i := range *tbl {
		if err := (*tbl)[i].close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Shutdown drains Gusset process-wide within drain and closes all shared handles.
func Shutdown(drain time.Duration) error {
	engineMu.Lock()
	closed.Store(true)
	engineMu.Unlock()
	shutdownErr := shutdownGusset(drain)
	closeErr := Close()
	return errors.Join(shutdownErr, closeErr)
}
