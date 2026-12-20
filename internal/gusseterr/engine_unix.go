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
	"sync"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/gusset"
)

const (
	opcodeSolve         uint32 = 0
	opcodeSelfTestPanic uint32 = 0x7fff_0001
	maxInlineFrame = 4096
	// minNativeFrameBytes is the minimum encoded GSE1 frame size that Solve
	// dispatches across the Rust FFI boundary. Frames at or below this threshold
	// (16 KiB) are sized and validated in-memory without wire encoding and solved
	// directly via SolveOracle, avoiding both FFI round-trip and GSE1/GSR1
	// encode/decode overhead. Larger packages encode once and cross into Rust
	// over Gusset, retaining Rust's end-to-end speedup and ~10x lower Go heap
	// allocations. Threshold chosen from the end-to-end SolveOracle vs SolveNative
	// crossover in docs/benchmarks/solver-crossover-2026-12-18.txt (see DECISIONS.md).
	minNativeFrameBytes = 16384
	poolSize            = 4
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
}

var (
	registerOnce sync.Once
	registerErr  error

	engineMu     sync.Mutex
	current      atomic.Pointer[managedHandle]
	closed       atomic.Bool
	opens        atomic.Int64
	crossings    atomic.Int64
	oracleSolves atomic.Int64

	openHandle     = defaultOpenHandle
	shutdownGusset = gusset.Shutdown
)

var cGosreeGussetInit = func() int {
	return int(C.gosree_gusset_init())
}

func defaultOpenHandle() (engineHandle, error) {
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

// NativeActive reports whether the in-process Rust Gusset engine is linked.
func NativeActive() bool { return true }

// MinNativeFrameBytes reports the encoded GSE1 frame byte threshold above which
// Solve dispatches across the Rust FFI boundary. Frames with len(req) <=
// MinNativeFrameBytes() are solved locally by SolveFrameOracle.
func MinNativeFrameBytes() int { return minNativeFrameBytes }

// Crossings reports the total number of FFI crossings performed on the shared
// Rust Gusset handle (via SolveFrame, Check, or Solve on frames larger than
// MinNativeFrameBytes()). Local pure-Go oracle solves are counted separately
// by OracleSolves.
func Crossings() int64 { return crossings.Load() }

// OracleSolves reports the total number of Solve calls routed locally to the
// pure-Go reference oracle (frames with len(req) <= MinNativeFrameBytes()).
func OracleSolves() int64 { return oracleSolves.Load() }

// Opens reports the total number of shared handles opened in this process.
func Opens() int64 { return opens.Load() }

func sharedHandle() (*managedHandle, error) {
	if h := current.Load(); h != nil {
		return h, nil
	}
	engineMu.Lock()
	defer engineMu.Unlock()
	if closed.Load() {
		return nil, ErrClosed
	}
	if h := current.Load(); h != nil {
		return h, nil
	}
	registerOnce.Do(func() { registerErr = register() })
	if registerErr != nil {
		return nil, registerErr
	}
	raw, err := openHandle()
	if err != nil {
		return nil, err
	}
	h := &managedHandle{engineHandle: raw}
	opens.Add(1)
	current.Store(h)
	return h, nil
}

func retire(h *managedHandle) {
	if current.CompareAndSwap(h, nil) {
		go func() { _ = closeHandle(h) }()
	}
}

func closeHandle(h *managedHandle) error {
	h.bufferMem.Lock()
	defer h.bufferMem.Unlock()
	return h.Close()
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

// SolveWithStats routes packages whose GSE1 wire size is <= minNativeFrameBytes
// directly to the bit-exact pure-Go oracle (after zero-allocation sizing and
// in-memory validation, avoiding GSE1/GSR1 encode/decode overhead) and encodes
// larger packages into one batched GSE1 frame for Rust over Gusset via
// SolveFrame, returning the decoded result alongside dispatch statistics.
func SolveWithStats(ctx context.Context, funcs []FuncIR) (PackageResult, SolveStats, error) {
	if ctx == nil {
		return PackageResult{}, SolveStats{}, errors.New("gusseterr: nil context")
	}
	wireBytes, overThreshold, err := sizeAndValidateLocalPackage(funcs, minNativeFrameBytes)
	if err != nil {
		return PackageResult{}, SolveStats{}, err
	}
	if !overThreshold {
		frameBytes := int(wireBytes)
		if closed.Load() {
			return PackageResult{}, SolveStats{FrameBytes: frameBytes, UsedNativeFFI: false}, ErrClosed
		}
		oracleSolves.Add(1)
		res, err := SolveOracle(ctx, funcs)
		if err != nil {
			return PackageResult{}, SolveStats{FrameBytes: frameBytes, UsedNativeFFI: false}, err
		}
		if n := encodedResultLen(res); n > MaxResponseBytes {
			return PackageResult{}, SolveStats{FrameBytes: frameBytes, UsedNativeFFI: false},
				refuse(ErrResponseTooLarge, "output %d bytes exceeds maximum %d bytes", n, MaxResponseBytes)
		}
		return res, SolveStats{FrameBytes: frameBytes, UsedNativeFFI: false}, nil
	}
	req, err := EncodePackage(funcs)
	if err != nil {
		return PackageResult{}, SolveStats{}, err
	}
	resp, err := SolveFrame(ctx, req)
	if err != nil {
		return PackageResult{}, SolveStats{FrameBytes: len(req), UsedNativeFFI: true}, err
	}
	res, err := DecodeResult(resp)
	return res, SolveStats{FrameBytes: len(req), UsedNativeFFI: true}, err
}

// Solve encodes funcs into one batched GSE1 frame, routes tiny frames
// (len(req) <= minNativeFrameBytes) to the bit-exact pure-Go oracle and larger
// frames to Rust over Gusset in a single FFI crossing, and decodes the GSR1 response.
func Solve(ctx context.Context, funcs []FuncIR) (PackageResult, error) {
	res, _, err := SolveWithStats(ctx, funcs)
	return res, err
}

// Check verifies the linked libgusset.a umbrella answers a non-trivial CFG
// frame accurately without triggering any panic. It calls SolveFrame directly
// (bypassing Solve's tiny-frame oracle route) so Check and SelfTest always
// exercise the native Rust engine.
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
	req, err := EncodePackage(sample)
	if err != nil {
		return fmt.Errorf("gusseterr check encode: %w", err)
	}
	resp, err := SolveFrame(ctx, req)
	if err != nil {
		return fmt.Errorf("gusseterr check solve: %w", err)
	}
	got, err := DecodeResult(resp)
	if err != nil {
		return fmt.Errorf("gusseterr check decode: %w", err)
	}
	want, err := SolveOracle(ctx, sample)
	if err != nil {
		return fmt.Errorf("gusseterr check oracle: %w", err)
	}
	if len(got.Findings) != len(want.Findings) || len(got.Findings) == 0 || got.Findings[0] != want.Findings[0] {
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
	h := current.Swap(nil)
	if h == nil {
		return nil
	}
	return closeHandle(h)
}

// Shutdown drains Gusset process-wide within drain and closes the shared handle.
func Shutdown(drain time.Duration) error {
	engineMu.Lock()
	closed.Store(true)
	engineMu.Unlock()
	shutdownErr := shutdownGusset(drain)
	closeErr := Close()
	return errors.Join(shutdownErr, closeErr)
}
