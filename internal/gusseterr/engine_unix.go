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

// handleShard owns one Gusset handle and its per-shard buffer-lifetime lock.
// Padding isolates adjacent shards onto separate CPU cache lines so concurrent
// readers on different shards do not contend on a shared lock cache line.
type handleShard struct {
	mu        sync.Mutex
	handle    atomic.Pointer[gusset.Handle]
	poolSize  int
	bufferMem sync.RWMutex
	_         [64]byte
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
)

func register() error {
	if n := C.gosree_gusset_init(); n != 0 {
		return fmt.Errorf("gusseterr: %d engine opcodes failed to register", int(n))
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
		h, err := gusset.Open(gusset.WithPoolSize(ps))
		if err != nil {
			for j := range i {
				_ = shards[j].close()
			}
			return nil, err
		}
		opens.Add(1)
		shards[i].handle.Store(h)
	}
	shardTable.Store(&shards)
	return shards, nil
}

func (s *handleShard) getHandle() (*gusset.Handle, error) {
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
	h, err := gusset.Open(gusset.WithPoolSize(s.poolSize))
	if err != nil {
		return nil, err
	}
	opens.Add(1)
	s.handle.Store(h)
	return h, nil
}

func pickShard() (*handleShard, *gusset.Handle, error) {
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

func (s *handleShard) retire(h *gusset.Handle) {
	if s.handle.CompareAndSwap(h, nil) {
		go func() { _ = s.closeHandle(h) }()
	}
}

func (s *handleShard) closeHandle(h *gusset.Handle) error {
	s.bufferMem.Lock()
	defer s.bufferMem.Unlock()
	return h.Close()
}

func (s *handleShard) close() error {
	s.mu.Lock()
	h := s.handle.Swap(nil)
	s.mu.Unlock()
	if h == nil {
		return nil
	}
	return s.closeHandle(h)
}

func poisoned(err error) bool {
	return errors.Is(err, gusset.ErrPanic) || errors.Is(err, gusset.ErrPoisoned)
}

func (s *handleShard) withBuffer(b *gusset.Buffer, fn func([]byte) bool) bool {
	s.bufferMem.RLock()
	defer s.bufferMem.RUnlock()
	return fn(b.Bytes())
}

func roundTrip(ctx context.Context, s *handleShard, h *gusset.Handle, frame []byte) ([]byte, error) {
	if len(frame) <= maxInlineFrame {
		return h.Call(ctx, frame)
	}
	in, err := h.NewBuffer(len(frame))
	if err != nil {
		return nil, err
	}
	defer in.Free()
	if !s.withBuffer(in, func(dst []byte) bool {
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
	if !s.withBuffer(out, func(src []byte) bool {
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

func roundTripPackage(ctx context.Context, s *handleShard, h *gusset.Handle, funcs []FuncIR, size int) (PackageResult, error) {
	in, err := h.NewBuffer(size)
	if err != nil {
		return PackageResult{}, err
	}
	defer in.Free()

	var encErr error
	if !s.withBuffer(in, func(dst []byte) bool {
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
	if !s.withBuffer(out, func(src []byte) bool {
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
		out, err := roundTrip(sctx, s, h, frame)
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
		res, err := roundTripPackage(sctx, s, h, funcs, size)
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

// DrainLogs drains Gusset's internal Rust log ring into w.
func DrainLogs(w io.Writer) (int, error) {
	buf := make([]byte, 64<<10)
	total := 0
	for {
		n := gusset.DrainLogs(buf)
		if n == 0 {
			return total, nil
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
	if err := gusset.Shutdown(drain); err != nil {
		shardTable.Store(nil)
		return err
	}
	return Close()
}
