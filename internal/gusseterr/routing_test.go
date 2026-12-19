package gusseterr_test

import (
	"bytes"
	"context"
	"errors"
	"math/rand/v2"
	"os"
	"os/exec"
	"testing"

	"github.com/bharathvbcr/gosree/internal/gusseterr"
)

// makeFrameOfSize constructs a valid single-function package whose encoded GSE1
// frame is exactly targetBytes bytes (by sizing SlotFlags, which contributes
// 1 byte per slot on the wire).
func makeFrameOfSize(t *testing.T, targetBytes int) ([]gusseterr.FuncIR, []byte) {
	t.Helper()
	base := []gusseterr.FuncIR{
		{
			Flags:     gusseterr.FuncReturnsError,
			SlotFlags: []uint8{gusseterr.SlotIsError},
			Blocks: []gusseterr.BlockIR{
				{
					Ops:  []gusseterr.OpIR{{Kind: gusseterr.OpUnhandledErr, SiteID: 101}},
					Term: gusseterr.Terminator{Kind: gusseterr.TermReturn, SiteID: 102, RetSlot: gusseterr.NoneU32},
				},
			},
		},
	}
	baseReq, err := gusseterr.EncodePackage(base)
	if err != nil {
		t.Fatalf("EncodePackage(base): %v", err)
	}
	if targetBytes < len(baseReq) {
		t.Fatalf("targetBytes %d < base frame size %d", targetBytes, len(baseReq))
	}
	extraSlots := targetBytes - len(baseReq)
	slots := make([]uint8, 1+extraSlots)
	slots[0] = gusseterr.SlotIsError
	base[0].SlotFlags = slots
	req, err := gusseterr.EncodePackage(base)
	if err != nil {
		t.Fatalf("EncodePackage(sized): %v", err)
	}
	if len(req) != targetBytes {
		t.Fatalf("expected frame size %d, got %d", targetBytes, len(req))
	}
	return base, req
}

func TestSolveThresholdRoutingExactBoundary(t *testing.T) {
	if !gusseterr.NativeActive() {
		t.Skip("threshold routing applies only when native Rust Gusset engine is active")
	}
	ctx := context.Background()
	thresh := gusseterr.MinNativeFrameBytes()
	if thresh <= 0 {
		t.Fatalf("expected MinNativeFrameBytes() > 0 on native build, got %d", thresh)
	}

	// Below and exactly at threshold: must route to local pure-Go oracle without
	// incrementing Crossings, while still matching SolveFrame and SolveFrameOracle bit-for-bit.
	for _, size := range []int{256, thresh} {
		pkg, req := makeFrameOfSize(t, size)

		crossBefore := gusseterr.Crossings()
		oracleBefore := gusseterr.OracleSolves()

		gotRes, stats, err := gusseterr.SolveWithStats(ctx, pkg)
		if err != nil {
			t.Fatalf("SolveWithStats(size=%d): %v", size, err)
		}
		if stats.FrameBytes != size {
			t.Fatalf("size=%d: FrameBytes = %d, want %d", size, stats.FrameBytes, size)
		}
		if stats.UsedNativeFFI {
			t.Fatalf("size=%d (<= %d): expected UsedNativeFFI=false", size, thresh)
		}
		if gotCross := gusseterr.Crossings(); gotCross != crossBefore {
			t.Fatalf("size=%d (<= %d): Crossings incremented from %d to %d", size, thresh, crossBefore, gotCross)
		}
		if gotOracle := gusseterr.OracleSolves(); gotOracle != oracleBefore+1 {
			t.Fatalf("size=%d (<= %d): OracleSolves = %d, want %d", size, thresh, gotOracle, oracleBefore+1)
		}

		// Direct SolveFrame must still hit Rust and match bit-for-bit.
		nativeBytes, err := gusseterr.SolveFrame(ctx, req)
		if err != nil {
			t.Fatalf("SolveFrame(size=%d): %v", size, err)
		}
		oracleBytes, err := gusseterr.SolveFrameOracle(ctx, req)
		if err != nil {
			t.Fatalf("SolveFrameOracle(size=%d): %v", size, err)
		}
		if !bytes.Equal(nativeBytes, oracleBytes) {
			t.Fatalf("size=%d: SolveFrame vs SolveFrameOracle mismatch", size)
		}
		if !bytes.Equal(gusseterr.EncodeResult(gotRes), oracleBytes) {
			t.Fatalf("size=%d: Solve result differs from SolveFrameOracle", size)
		}
	}

	// Just above threshold and well above threshold: must cross FFI via SolveFrame
	// without incrementing OracleSolves, and match SolveFrameOracle bit-for-bit.
	for _, size := range []int{thresh + 1, thresh + 8192} {
		pkg, req := makeFrameOfSize(t, size)

		crossBefore := gusseterr.Crossings()
		oracleBefore := gusseterr.OracleSolves()

		gotRes, stats, err := gusseterr.SolveWithStats(ctx, pkg)
		if err != nil {
			t.Fatalf("SolveWithStats(size=%d): %v", size, err)
		}
		if stats.FrameBytes != size {
			t.Fatalf("size=%d: FrameBytes = %d, want %d", size, stats.FrameBytes, size)
		}
		if !stats.UsedNativeFFI {
			t.Fatalf("size=%d (> %d): expected UsedNativeFFI=true", size, thresh)
		}
		if gotCross := gusseterr.Crossings(); gotCross != crossBefore+1 {
			t.Fatalf("size=%d (> %d): Crossings = %d, want %d", size, thresh, gotCross, crossBefore+1)
		}
		if gotOracle := gusseterr.OracleSolves(); gotOracle != oracleBefore {
			t.Fatalf("size=%d (> %d): OracleSolves incremented from %d to %d", size, thresh, oracleBefore, gotOracle)
		}

		oracleBytes, err := gusseterr.SolveFrameOracle(ctx, req)
		if err != nil {
			t.Fatalf("SolveFrameOracle(size=%d): %v", size, err)
		}
		if !bytes.Equal(gusseterr.EncodeResult(gotRes), oracleBytes) {
			t.Fatalf("size=%d: Solve result differs from SolveFrameOracle", size)
		}
	}
}

func TestSolveRoutingRandomizedParity(t *testing.T) {
	ctx := context.Background()
	rng := rand.New(rand.NewPCG(42, 99))
	for _, tc := range []struct {
		nFuncs int
		blocks int
	}{
		{1, 4},
		{4, 8},
		{8, 10},
		{12, 10},
		{24, 14},
		{50, 16},
	} {
		pkg := buildRandomPackage(rng, tc.nFuncs, tc.blocks)
		req, err := gusseterr.EncodePackage(pkg)
		if err != nil {
			t.Fatalf("EncodePackage(%d funcs): %v", tc.nFuncs, err)
		}
		solveRes, stats, err := gusseterr.SolveWithStats(ctx, pkg)
		if err != nil {
			t.Fatalf("SolveWithStats(%d funcs): %v", tc.nFuncs, err)
		}
		frameBytes, err := gusseterr.SolveFrame(ctx, req)
		if err != nil {
			t.Fatalf("SolveFrame(%d funcs): %v", tc.nFuncs, err)
		}
		oracleBytes, err := gusseterr.SolveFrameOracle(ctx, req)
		if err != nil {
			t.Fatalf("SolveFrameOracle(%d funcs): %v", tc.nFuncs, err)
		}
		if !bytes.Equal(frameBytes, oracleBytes) {
			t.Fatalf("%d funcs: SolveFrame vs SolveFrameOracle mismatch", tc.nFuncs)
		}
		if !bytes.Equal(gusseterr.EncodeResult(solveRes), oracleBytes) {
			t.Fatalf("%d funcs: Solve vs SolveFrameOracle mismatch", tc.nFuncs)
		}
		if gusseterr.NativeActive() {
			wantNative := len(req) > gusseterr.MinNativeFrameBytes()
			if stats.UsedNativeFFI != wantNative {
				t.Fatalf("%d funcs (%d bytes): UsedNativeFFI=%v, want %v", tc.nFuncs, len(req), stats.UsedNativeFFI, wantNative)
			}
		}
	}
}

func TestCheckAlwaysCrossesFFI(t *testing.T) {
	if !gusseterr.NativeActive() {
		t.Skip("native Rust Gusset engine inactive (!unix or !cgo)")
	}
	ctx := context.Background()
	crossBefore := gusseterr.Crossings()
	oracleBefore := gusseterr.OracleSolves()
	if err := gusseterr.Check(ctx); err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if got := gusseterr.Crossings(); got != crossBefore+1 {
		t.Fatalf("Check must call SolveFrame directly: Crossings = %d, want %d", got, crossBefore+1)
	}
	if got := gusseterr.OracleSolves(); got != oracleBefore {
		t.Fatalf("Check must not route through local oracle: OracleSolves = %d, want %d", got, oracleBefore)
	}
}

func TestSolveAfterCloseReturnsErrClosed(t *testing.T) {
	if !gusseterr.NativeActive() {
		t.Skip("Close/ErrClosed semantics apply only when native Rust Gusset engine is active")
	}
	if os.Getenv("GUSSETERR_TEST_CLOSE_SUBPROCESS") == "1" {
		ctx := context.Background()
		thresh := gusseterr.MinNativeFrameBytes()
		tinyPkg, _ := makeFrameOfSize(t, 256)
		largePkg, _ := makeFrameOfSize(t, thresh+1024)

		// Verify both paths succeed before Close.
		if _, err := gusseterr.Solve(ctx, tinyPkg); err != nil {
			t.Fatalf("pre-close tiny Solve failed: %v", err)
		}
		if _, err := gusseterr.Solve(ctx, largePkg); err != nil {
			t.Fatalf("pre-close large Solve failed: %v", err)
		}

		if err := gusseterr.Close(); err != nil {
			t.Fatalf("Close failed: %v", err)
		}

		// After Close, BOTH tiny (oracle-routed) and large (FFI-routed) frames must return ErrClosed.
		if _, err := gusseterr.Solve(ctx, tinyPkg); !errors.Is(err, gusseterr.ErrClosed) {
			t.Fatalf("post-close tiny Solve error = %v, want ErrClosed", err)
		}
		if _, err := gusseterr.Solve(ctx, largePkg); !errors.Is(err, gusseterr.ErrClosed) {
			t.Fatalf("post-close large Solve error = %v, want ErrClosed", err)
		}
		return
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestSolveAfterCloseReturnsErrClosed$")
	cmd.Env = append(os.Environ(), "GUSSETERR_TEST_CLOSE_SUBPROCESS=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("subprocess TestSolveAfterCloseReturnsErrClosed failed: %v\n%s", err, out)
	}
}

func TestSolveLocalOracleValidationParity(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		pkg  []gusseterr.FuncIR
	}{
		{
			name: "out-of-bounds slot in op",
			pkg: []gusseterr.FuncIR{{
				SlotFlags: []uint8{gusseterr.SlotIsError},
				Blocks: []gusseterr.BlockIR{{
					Ops:  []gusseterr.OpIR{{Kind: gusseterr.OpBindErr, SlotA: 99}},
					Term: gusseterr.Terminator{Kind: gusseterr.TermStop},
				}},
			}},
		},
		{
			name: "out-of-bounds jump target",
			pkg: []gusseterr.FuncIR{{
				SlotFlags: []uint8{gusseterr.SlotIsError},
				Blocks: []gusseterr.BlockIR{{
					Term: gusseterr.Terminator{Kind: gusseterr.TermJump, Target: 5},
				}},
			}},
		},
		{
			name: "invalid terminator kind",
			pkg: []gusseterr.FuncIR{{
				SlotFlags: []uint8{gusseterr.SlotIsError},
				Blocks: []gusseterr.BlockIR{{
					Term: gusseterr.Terminator{Kind: 99},
				}},
			}},
		},
		{
			name: "invalid op kind",
			pkg: []gusseterr.FuncIR{{
				SlotFlags: []uint8{gusseterr.SlotIsError},
				Blocks: []gusseterr.BlockIR{{
					Ops:  []gusseterr.OpIR{{Kind: 99}},
					Term: gusseterr.Terminator{Kind: gusseterr.TermStop},
				}},
			}},
		},
		{
			name: "out-of-bounds callee index",
			pkg: []gusseterr.FuncIR{{
				SlotFlags: []uint8{gusseterr.SlotIsError},
				Blocks: []gusseterr.BlockIR{{
					Ops:  []gusseterr.OpIR{{Kind: gusseterr.OpCallConcretePtr, SlotA: 0, SlotB: 3}},
					Term: gusseterr.Terminator{Kind: gusseterr.TermStop},
				}},
			}},
		},
		{
			name: "invalid cond kind",
			pkg: []gusseterr.FuncIR{{
				SlotFlags: []uint8{gusseterr.SlotIsError},
				Blocks: []gusseterr.BlockIR{{
					Term: gusseterr.Terminator{Kind: gusseterr.TermCond, Target: 0, FalseBB: 0, CondKind: 99, CondSlot: 0},
				}},
			}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := gusseterr.Solve(ctx, tc.pkg); err == nil {
				t.Fatalf("Solve(%s) succeeded, want validation error", tc.name)
			}
		})
	}
}
