//go:build !unix || !cgo

package gusseterr

import (
	"context"
	"io"
	"sync/atomic"
	"time"
)

var (
	crossings    atomic.Int64
	oracleSolves atomic.Int64
)

// NativeActive reports whether the in-process Rust Gusset engine is linked.
func NativeActive() bool { return false }

// MinNativeFrameBytes reports 0 on non-unix / non-cgo builds because every
// solve runs on the pure-Go fallback oracle.
func MinNativeFrameBytes() int { return 0 }

// Crossings reports the number of SolveFrame calls made.
func Crossings() int64 { return crossings.Load() }

// OracleSolves reports the number of Solve calls executed locally via the
// pure-Go reference oracle.
func OracleSolves() int64 { return oracleSolves.Load() }

// Opens reports 0 when running on the pure-Go fallback.
func Opens() int64 { return 0 }

// SolveFrame runs the bit-exact pure-Go reference oracle when cgo or unix is unavailable.
func SolveFrame(ctx context.Context, frame []byte) ([]byte, error) {
	crossings.Add(1)
	return SolveFrameOracle(ctx, frame)
}

// SolveWithStats encodes funcs, solves the frame with the pure-Go reference
// oracle, and returns the decoded result along with dispatch statistics.
func SolveWithStats(ctx context.Context, funcs []FuncIR) (PackageResult, SolveStats, error) {
	req, err := EncodePackage(funcs)
	if err != nil {
		return PackageResult{}, SolveStats{}, err
	}
	oracleSolves.Add(1)
	resp, err := SolveFrame(ctx, req)
	if err != nil {
		return PackageResult{}, SolveStats{FrameBytes: len(req), UsedNativeFFI: false}, err
	}
	res, err := DecodeResult(resp)
	return res, SolveStats{FrameBytes: len(req), UsedNativeFFI: false}, err
}

// Solve encodes funcs, solves the frame with the pure-Go reference oracle, and decodes the
// response: the same encode, validate and decode path as the native engine, so every limit in
// wire.go holds on this build too rather than only with cgo.
func Solve(ctx context.Context, funcs []FuncIR) (PackageResult, error) {
	res, _, err := SolveWithStats(ctx, funcs)
	return res, err
}

// Check verifies the pure-Go fallback solver.
func Check(ctx context.Context) error {
	_, err := SolveOracle(ctx, nil)
	return err
}

// SelfTest runs Check on non-unix / non-cgo builds.
func SelfTest(ctx context.Context) error {
	return Check(ctx)
}

// DrainLogs is a no-op when the Rust runtime is not linked.
func DrainLogs(_ io.Writer) (int, error) { return 0, nil }

// RustAllocatedBytes reports 0 when the Rust runtime is not linked.
func RustAllocatedBytes() uint64 { return 0 }

// Close is a no-op on fallback builds.
func Close() error { return nil }

// Shutdown is a no-op on fallback builds.
func Shutdown(_ time.Duration) error { return nil }
