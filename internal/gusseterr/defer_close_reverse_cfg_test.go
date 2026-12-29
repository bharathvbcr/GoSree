package gusseterr_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/gosree/internal/gusseterr"
)

// buildSingleBlockDeferChain builds a valid function with chainLen blocks
// (0 -> 1 -> ... -> chainLen-1), where block 0 registers numDefers deferred
// Close() calls on slot 0 (not writable at registration) and block chainLen-1
// marks slot 0 writable and returns.
func buildSingleBlockDeferChain(numDefers, chainLen int) []gusseterr.FuncIR {
	blocks := make([]gusseterr.BlockIR, chainLen)
	ops0 := make([]gusseterr.OpIR, numDefers)
	for i := range numDefers {
		ops0[i] = gusseterr.OpIR{
			Kind:    gusseterr.OpUnhandledClose,
			SiteID:  uint32(i + 1),
			SlotA:   0,
			IsDefer: true,
		}
	}
	blocks[0] = gusseterr.BlockIR{
		Ops:  ops0,
		Term: gusseterr.Terminator{Kind: gusseterr.TermJump, Target: 1},
	}
	for i := 1; i < chainLen-1; i++ {
		blocks[i] = gusseterr.BlockIR{
			Term: gusseterr.Terminator{Kind: gusseterr.TermJump, Target: uint32(i + 1)},
		}
	}
	blocks[chainLen-1] = gusseterr.BlockIR{
		Ops: []gusseterr.OpIR{
			{Kind: gusseterr.OpMarkWritable, SiteID: uint32(numDefers + 1), SlotA: 0},
		},
		Term: gusseterr.Terminator{Kind: gusseterr.TermReturn, SiteID: uint32(numDefers + 2), RetSlot: gusseterr.NoneU32},
	}
	return []gusseterr.FuncIR{{
		SlotFlags: []uint8{0},
		Blocks:    blocks,
	}}
}

// buildMultiBlockDeferChain builds a valid function with chainLen blocks where
// every block 0..chainLen-2 registers a deferred Close() on slot 0 (not
// writable at registration) and block chainLen-1 marks slot 0 writable and
// returns.
func buildMultiBlockDeferChain(chainLen int) []gusseterr.FuncIR {
	blocks := make([]gusseterr.BlockIR, chainLen)
	for i := range chainLen - 1 {
		blocks[i] = gusseterr.BlockIR{
			Ops: []gusseterr.OpIR{
				{Kind: gusseterr.OpUnhandledClose, SiteID: uint32(i + 1), SlotA: 0, IsDefer: true},
			},
			Term: gusseterr.Terminator{Kind: gusseterr.TermJump, Target: uint32(i + 1)},
		}
	}
	blocks[chainLen-1] = gusseterr.BlockIR{
		Ops: []gusseterr.OpIR{
			{Kind: gusseterr.OpMarkWritable, SiteID: uint32(chainLen + 1), SlotA: 0},
		},
		Term: gusseterr.Terminator{Kind: gusseterr.TermReturn, SiteID: uint32(chainLen + 2), RetSlot: gusseterr.NoneU32},
	}
	return []gusseterr.FuncIR{{
		SlotFlags: []uint8{0},
		Blocks:    blocks,
	}}
}

// buildHeavyMultiSlotDeferPackage builds a valid package whose deferred-close
// reverse-CFG pass performs enough linear work across functions and active
// slots that a short deadline expires mid-solve, while keeping per-worker
// memory small (~10 MiB).
func buildHeavyMultiSlotDeferPackage(numFuncs, nBlocks, nSlots int) []gusseterr.FuncIR {
	funcs := make([]gusseterr.FuncIR, numFuncs)
	for f := range numFuncs {
		blocks := make([]gusseterr.BlockIR, nBlocks)
		ops0 := make([]gusseterr.OpIR, nSlots)
		markOps := make([]gusseterr.OpIR, nSlots)
		for s := range nSlots {
			ops0[s] = gusseterr.OpIR{
				Kind:    gusseterr.OpUnhandledClose,
				SiteID:  uint32(s + 1),
				SlotA:   uint32(s),
				IsDefer: true,
			}
			markOps[s] = gusseterr.OpIR{
				Kind:   gusseterr.OpMarkWritable,
				SiteID: uint32(nSlots + s + 1),
				SlotA:  uint32(s),
			}
		}
		blocks[0] = gusseterr.BlockIR{
			Ops:  ops0,
			Term: gusseterr.Terminator{Kind: gusseterr.TermJump, Target: 1},
		}
		for i := 1; i < nBlocks-1; i++ {
			blocks[i] = gusseterr.BlockIR{
				Term: gusseterr.Terminator{Kind: gusseterr.TermJump, Target: uint32(i + 1)},
			}
		}
		blocks[nBlocks-1] = gusseterr.BlockIR{
			Ops:  markOps,
			Term: gusseterr.Terminator{Kind: gusseterr.TermReturn, SiteID: uint32(2*nSlots + 1), RetSlot: gusseterr.NoneU32},
		}
		funcs[f] = gusseterr.FuncIR{
			SlotFlags: make([]uint8, nSlots),
			Blocks:    blocks,
		}
	}
	return funcs
}

func TestDeferCloseSingleBlockLongChainRegression(t *testing.T) {
	const (
		numDefers = 15_000
		chainLen  = 4_096
	)
	pkg := buildSingleBlockDeferChain(numDefers, chainLen)
	frame, err := gusseterr.EncodePackage(pkg)
	if err != nil {
		t.Fatalf("EncodePackage: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	engineResp, err := gusseterr.SolveFrame(ctx, frame)
	engineDur := time.Since(start)
	if err != nil {
		t.Fatalf("SolveFrame failed after %v: %v", engineDur, err)
	}
	if engineDur > 200*time.Millisecond {
		t.Fatalf("SolveFrame took %v (> 200ms budget)", engineDur)
	}

	start = time.Now()
	oracleResp, err := gusseterr.SolveFrameOracle(ctx, frame)
	oracleDur := time.Since(start)
	if err != nil {
		t.Fatalf("SolveFrameOracle failed after %v: %v", oracleDur, err)
	}
	if oracleDur > 200*time.Millisecond {
		t.Fatalf("SolveFrameOracle took %v (> 200ms budget)", oracleDur)
	}

	if !bytes.Equal(engineResp, oracleResp) {
		t.Fatalf("engine and oracle response frames differ (%d vs %d bytes)", len(engineResp), len(oracleResp))
	}

	res, err := gusseterr.DecodeResult(engineResp)
	if err != nil {
		t.Fatalf("DecodeResult: %v", err)
	}
	if len(res.Findings) != numDefers {
		t.Fatalf("got %d findings, want %d", len(res.Findings), numDefers)
	}
	for i, fd := range res.Findings {
		if fd.RuleCode != gusseterr.RuleERR005 || fd.SubKind != gusseterr.SubERR005DeferClose || fd.SiteID != uint32(i+1) {
			t.Fatalf("finding[%d] = %+v, want ERR005 defer-close site %d", i, fd, i+1)
		}
	}
	t.Logf("single-block defer chain (%d defers x %d blocks): engine=%v oracle=%v", numDefers, chainLen, engineDur, oracleDur)
}

func TestDeferCloseMultiBlockLinearRegression(t *testing.T) {
	const chainLen = 8_192
	pkg := buildMultiBlockDeferChain(chainLen)
	frame, err := gusseterr.EncodePackage(pkg)
	if err != nil {
		t.Fatalf("EncodePackage: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	engineResp, err := gusseterr.SolveFrame(ctx, frame)
	engineDur := time.Since(start)
	if err != nil {
		t.Fatalf("SolveFrame failed after %v: %v", engineDur, err)
	}
	if engineDur > 200*time.Millisecond {
		t.Fatalf("SolveFrame took %v (> 200ms budget)", engineDur)
	}

	start = time.Now()
	oracleResp, err := gusseterr.SolveFrameOracle(ctx, frame)
	oracleDur := time.Since(start)
	if err != nil {
		t.Fatalf("SolveFrameOracle failed after %v: %v", oracleDur, err)
	}
	if oracleDur > 200*time.Millisecond {
		t.Fatalf("SolveFrameOracle took %v (> 200ms budget)", oracleDur)
	}

	if !bytes.Equal(engineResp, oracleResp) {
		t.Fatalf("engine and oracle response frames differ (%d vs %d bytes)", len(engineResp), len(oracleResp))
	}

	res, err := gusseterr.DecodeResult(engineResp)
	if err != nil {
		t.Fatalf("DecodeResult: %v", err)
	}
	if len(res.Findings) != chainLen-1 {
		t.Fatalf("got %d findings, want %d", len(res.Findings), chainLen-1)
	}
	t.Logf("multi-block defer chain (%d blocks): engine=%v oracle=%v", chainLen, engineDur, oracleDur)
}

func TestDeferCloseOracleTimeoutReturnsDeadlineExceeded(t *testing.T) {
	// Single-function heavy frame: 1024 blocks x 2048 active slots = 2,097,152 cells
	// (~2M reverse-BFS node visits inside one solveFuncOracleWithOrder call).
	pkg := buildHeavyMultiSlotDeferPackage(1, 1024, 2048)
	frame, err := gusseterr.EncodePackage(pkg)
	if err != nil {
		t.Fatalf("EncodePackage: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err = gusseterr.SolveFrameOracle(ctx, frame)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("SolveFrameOracle returned err=%v after %v, want context.DeadlineExceeded", err, elapsed)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("SolveFrameOracle took %v to honor 5ms deadline", elapsed)
	}
}

func TestDeferCloseNativePoolNotStarvedAfterTimeouts(t *testing.T) {
	if !gusseterr.NativeActive() {
		t.Skip("native Rust Gusset engine inactive")
	}

	// Build a heavy valid package (8 functions x 2048 blocks x 512 active slots)
	// that keeps each worker busy enough to exceed a 5ms timeout, while keeping
	// per-worker memory modest (~114 MiB max? Use 2048 x 128 = ~28 MiB per worker,
	// 32 functions so total work is large but peak RAM stays low).
	heavyPkg := buildHeavyMultiSlotDeferPackage(32, 2048, 128)
	heavyFrame, err := gusseterr.EncodePackage(heavyPkg)
	if err != nil {
		t.Fatalf("EncodePackage(heavy): %v", err)
	}

	trivialPkg := []gusseterr.FuncIR{{
		Flags:     gusseterr.FuncReturnsError,
		SlotFlags: []uint8{gusseterr.SlotIsError},
		Blocks: []gusseterr.BlockIR{{
			Ops:  []gusseterr.OpIR{{Kind: gusseterr.OpUnhandledErr, SiteID: 1}},
			Term: gusseterr.Terminator{Kind: gusseterr.TermReturn, SiteID: 2, RetSlot: gusseterr.NoneU32},
		}},
	}}
	trivialFrame, err := gusseterr.EncodePackage(trivialPkg)
	if err != nil {
		t.Fatalf("EncodePackage(trivial): %v", err)
	}

	// Warm up shared handle before measuring.
	if _, err := gusseterr.SolveFrame(context.Background(), trivialFrame); err != nil {
		t.Fatalf("warmup SolveFrame: %v", err)
	}

	const workers = 4
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
			defer cancel()
			_, _ = gusseterr.SolveFrame(ctx, heavyFrame)
		}()
	}
	wg.Wait()

	// Immediately submit a trivial solve; all 4 workers must have exited promptly.
	start := time.Now()
	if _, err := gusseterr.SolveFrame(context.Background(), trivialFrame); err != nil {
		t.Fatalf("follow-up trivial SolveFrame failed: %v", err)
	}
	followUpDur := time.Since(start)
	if followUpDur > 300*time.Millisecond {
		t.Fatalf("follow-up trivial SolveFrame delayed by %v after 4 timed-out calls (worker pool starved)", followUpDur)
	}
	t.Logf("follow-up trivial SolveFrame completed in %v after 4 timed-out calls", followUpDur)
}

func TestDeferCloseReverseCFGParity(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name      string
		funcs     []gusseterr.FuncIR
		wantSites []uint32
	}{
		{
			name: "single_block_defer_before_mark_writable",
			funcs: []gusseterr.FuncIR{{
				SlotFlags: []uint8{0},
				Blocks: []gusseterr.BlockIR{{
					Ops: []gusseterr.OpIR{
						{Kind: gusseterr.OpUnhandledClose, SiteID: 10, SlotA: 0, IsDefer: true},
						{Kind: gusseterr.OpMarkWritable, SiteID: 11, SlotA: 0},
					},
					Term: gusseterr.Terminator{Kind: gusseterr.TermReturn, SiteID: 12, RetSlot: gusseterr.NoneU32},
				}},
			}},
			wantSites: []uint32{10},
		},
		{
			name: "all_writable_at_reg_fast_path",
			funcs: []gusseterr.FuncIR{{
				SlotFlags: []uint8{0, 0},
				Blocks: []gusseterr.BlockIR{{
					Ops: []gusseterr.OpIR{
						{Kind: gusseterr.OpMarkWritable, SiteID: 1, SlotA: 0},
						{Kind: gusseterr.OpMarkWritable, SiteID: 2, SlotA: 1},
						{Kind: gusseterr.OpUnhandledClose, SiteID: 10, SlotA: 0, IsDefer: true},
						{Kind: gusseterr.OpUnhandledClose, SiteID: 20, SlotA: 1, IsDefer: true},
					},
					// Even with TermStop (no return blocks), writable_at_reg emits ERR005.
					Term: gusseterr.Terminator{Kind: gusseterr.TermStop},
				}},
			}},
			wantSites: []uint32{10, 20},
		},
		{
			name: "no_return_blocks_skips_non_writable_defer",
			funcs: []gusseterr.FuncIR{{
				SlotFlags: []uint8{0},
				Blocks: []gusseterr.BlockIR{
					{
						Ops:  []gusseterr.OpIR{{Kind: gusseterr.OpUnhandledClose, SiteID: 10, SlotA: 0, IsDefer: true}},
						Term: gusseterr.Terminator{Kind: gusseterr.TermJump, Target: 1},
					},
					{
						Ops:  []gusseterr.OpIR{{Kind: gusseterr.OpMarkWritable, SiteID: 11, SlotA: 0}},
						Term: gusseterr.Terminator{Kind: gusseterr.TermStop},
					},
				},
			}},
			wantSites: nil,
		},
		{
			name: "multi_block_diamond_mixed_slots",
			funcs: []gusseterr.FuncIR{{
				// Slot 0: written on true branch -> ERR005 on block 0 & block 1, NOT block 2.
				// Slot 1: never written -> no ERR005 anywhere.
				// Slot 2: written at registration in block 2 -> ERR005 on block 2.
				SlotFlags: []uint8{0, 0, 0},
				Blocks: []gusseterr.BlockIR{
					{
						Ops: []gusseterr.OpIR{
							{Kind: gusseterr.OpUnhandledClose, SiteID: 100, SlotA: 0, IsDefer: true},
							{Kind: gusseterr.OpUnhandledClose, SiteID: 101, SlotA: 1, IsDefer: true},
						},
						Term: gusseterr.Terminator{Kind: gusseterr.TermCond, Target: 1, FalseBB: 2, CondKind: gusseterr.CondOpaque, CondSlot: gusseterr.NoneU32},
					},
					{
						Ops: []gusseterr.OpIR{
							{Kind: gusseterr.OpUnhandledClose, SiteID: 102, SlotA: 0, IsDefer: true},
							{Kind: gusseterr.OpMarkWritable, SiteID: 103, SlotA: 0},
						},
						Term: gusseterr.Terminator{Kind: gusseterr.TermReturn, SiteID: 104, RetSlot: gusseterr.NoneU32},
					},
					{
						Ops: []gusseterr.OpIR{
							{Kind: gusseterr.OpUnhandledClose, SiteID: 105, SlotA: 0, IsDefer: true},
							{Kind: gusseterr.OpMarkWritable, SiteID: 106, SlotA: 2},
							{Kind: gusseterr.OpUnhandledClose, SiteID: 107, SlotA: 2, IsDefer: true},
						},
						Term: gusseterr.Terminator{Kind: gusseterr.TermReturn, SiteID: 108, RetSlot: gusseterr.NoneU32},
					},
				},
			}},
			wantSites: []uint32{100, 102, 107},
		},
		{
			name: "cyclic_cfg_loop_with_exit_and_infinite_cycle",
			funcs: []gusseterr.FuncIR{{
				// Block 0 -> Cond(1, 3)
				// Loop 1 <-> 2 -> Return 4 (marks slot 0 writable in 4)
				// Infinite cycle 3 -> 3 (defer on slot 0 in 3 cannot reach Return 4)
				SlotFlags: []uint8{0},
				Blocks: []gusseterr.BlockIR{
					{
						Term: gusseterr.Terminator{Kind: gusseterr.TermCond, Target: 1, FalseBB: 3, CondKind: gusseterr.CondOpaque, CondSlot: gusseterr.NoneU32},
					},
					{
						Ops:  []gusseterr.OpIR{{Kind: gusseterr.OpUnhandledClose, SiteID: 200, SlotA: 0, IsDefer: true}},
						Term: gusseterr.Terminator{Kind: gusseterr.TermCond, Target: 2, FalseBB: 4, CondKind: gusseterr.CondOpaque, CondSlot: gusseterr.NoneU32},
					},
					{
						Ops:  []gusseterr.OpIR{{Kind: gusseterr.OpUnhandledClose, SiteID: 201, SlotA: 0, IsDefer: true}},
						Term: gusseterr.Terminator{Kind: gusseterr.TermJump, Target: 1},
					},
					{
						Ops:  []gusseterr.OpIR{{Kind: gusseterr.OpUnhandledClose, SiteID: 202, SlotA: 0, IsDefer: true}},
						Term: gusseterr.Terminator{Kind: gusseterr.TermJump, Target: 3},
					},
					{
						Ops:  []gusseterr.OpIR{{Kind: gusseterr.OpMarkWritable, SiteID: 203, SlotA: 0}},
						Term: gusseterr.Terminator{Kind: gusseterr.TermReturn, SiteID: 204, RetSlot: gusseterr.NoneU32},
					},
				},
			}},
			wantSites: []uint32{200, 201},
		},
		{
			name: "unreachable_return_block_does_not_seed_bfs",
			funcs: []gusseterr.FuncIR{{
				// Block 0 has a defer on slot 0 and jumps to Return 1 (not writable).
				// Block 2 is unreachable from entry, marks slot 0 writable, and returns.
				SlotFlags: []uint8{0},
				Blocks: []gusseterr.BlockIR{
					{
						Ops:  []gusseterr.OpIR{{Kind: gusseterr.OpUnhandledClose, SiteID: 300, SlotA: 0, IsDefer: true}},
						Term: gusseterr.Terminator{Kind: gusseterr.TermJump, Target: 1},
					},
					{
						Term: gusseterr.Terminator{Kind: gusseterr.TermReturn, SiteID: 301, RetSlot: gusseterr.NoneU32},
					},
					{
						Ops:  []gusseterr.OpIR{{Kind: gusseterr.OpMarkWritable, SiteID: 302, SlotA: 0}},
						Term: gusseterr.Terminator{Kind: gusseterr.TermReturn, SiteID: 303, RetSlot: gusseterr.NoneU32},
					},
				},
			}},
			wantSites: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			frame, err := gusseterr.EncodePackage(tc.funcs)
			if err != nil {
				t.Fatalf("EncodePackage: %v", err)
			}
			engineResp, err := gusseterr.SolveFrame(ctx, frame)
			if err != nil {
				t.Fatalf("SolveFrame: %v", err)
			}
			oracleResp, err := gusseterr.SolveFrameOracle(ctx, frame)
			if err != nil {
				t.Fatalf("SolveFrameOracle: %v", err)
			}
			if !bytes.Equal(engineResp, oracleResp) {
				t.Fatalf("engine and oracle response frames differ:\nengine=%x\noracle=%x", engineResp, oracleResp)
			}
			res, err := gusseterr.DecodeResult(engineResp)
			if err != nil {
				t.Fatalf("DecodeResult: %v", err)
			}
			var gotSites []uint32
			for _, fd := range res.Findings {
				if fd.RuleCode == gusseterr.RuleERR005 && fd.SubKind == gusseterr.SubERR005DeferClose {
					gotSites = append(gotSites, fd.SiteID)
				}
			}
			if !slices.Equal(gotSites, tc.wantSites) {
				t.Fatalf("ERR005 defer-close sites = %v, want %v", gotSites, tc.wantSites)
			}
		})
	}
}
