package gusseterr_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"

	"github.com/bharathvbcr/gosree/internal/gusseterr"
)

func TestSelfTestAndPanicFirewall(t *testing.T) {
	ctx := context.Background()
	if !gusseterr.NativeActive() {
		t.Skip("native Rust Gusset engine inactive (not Linux/macOS, or !cgo)")
	}
	if err := gusseterr.SelfTest(ctx); err != nil {
		t.Fatalf("SelfTest failed: %v", err)
	}
	var logBuf bytes.Buffer
	_, err := gusseterr.DrainLogs(&logBuf)
	if err != nil {
		t.Fatalf("DrainLogs failed: %v", err)
	}
	if gusseterr.Opens() < 1 {
		t.Fatalf("expected shared handle Opens >= 1, got %d", gusseterr.Opens())
	}
	if alloc := gusseterr.RustAllocatedBytes(); alloc == 0 {
		t.Fatalf("expected Counting<System> global allocator to report live Rust heap bytes > 0, got 0")
	}
}

func TestMalformedFramesFailClosedWithoutPoisoning(t *testing.T) {
	ctx := context.Background()
	badFrames := []struct {
		name  string
		frame []byte
		want  string
	}{
		{"nil", nil, "truncated GSE1 frame"},
		{"empty", []byte{}, "truncated GSE1 frame"},
		{"1_byte", []byte("G"), "truncated GSE1 frame"},
		{"2_bytes", []byte("GS"), "truncated GSE1 frame"},
		{"3_bytes", []byte("GSE"), "truncated GSE1 frame"},
		{"3_bytes_bad", []byte("BAD"), "truncated GSE1 frame"},
		{"4_bytes_bad_magic", []byte("BAD!"), "invalid GSE1 frame magic"},
		{"5_bytes_bad_magic", []byte("BAD!1"), "invalid GSE1 frame magic"},
		{"6_bytes_bad_magic", []byte("BAD!12"), "invalid GSE1 frame magic"},
		{"7_bytes_bad_magic", []byte("BAD!123"), "invalid GSE1 frame magic"},
		{"4_bytes_valid_magic", []byte("GSE1"), "truncated GSE1 frame"},
		{"5_bytes_valid_magic", []byte("GSE1\x01"), "truncated GSE1 frame"},
		{"6_bytes_valid_magic", []byte("GSE1\x01\x02"), "truncated GSE1 frame"},
		{"7_bytes_valid_magic", []byte("GSE1\x01\x02\x03"), "truncated GSE1 frame"},
		{"oversized_num_funcs", []byte("GSE1\xff\xff\xff\x7f"), ""},
		{"trailing_bytes", []byte("GSE1\x00\x00\x00\x00trailing"), "GSE1 frame has 8 trailing bytes"},
	}
	for _, bf := range badFrames {
		_, err := gusseterr.SolveFrame(ctx, bf.frame)
		if err == nil {
			t.Fatalf("bad frame %s unexpectedly succeeded", bf.name)
		}
		_, oErr := gusseterr.SolveFrameOracle(ctx, bf.frame)
		if oErr == nil {
			t.Fatalf("oracle bad frame %s unexpectedly succeeded", bf.name)
		}
		if err.Error() != oErr.Error() {
			t.Fatalf("bad frame %s error mismatch: engine=%q oracle=%q", bf.name, err.Error(), oErr.Error())
		}
		if bf.want != "" && err.Error() != bf.want {
			t.Fatalf("bad frame %s error = %q, want %q", bf.name, err.Error(), bf.want)
		}
	}
	// Shared handle must remain healthy after rejecting malformed payloads.
	if err := gusseterr.Check(ctx); err != nil {
		t.Fatalf("Check after malformed frames failed: %v", err)
	}
}

func TestFlagBitmaskParity(t *testing.T) {
	ctx := context.Background()
	validPkg := []gusseterr.FuncIR{{
		Flags:     gusseterr.FuncFlagsMask,
		SlotFlags: []uint8{gusseterr.SlotFlagsMask},
		Tuples: []gusseterr.TupleMeta{{
			ErrSlot:    0,
			CallSiteID: 1,
			Flags:      gusseterr.TupleFlagsMask,
		}},
		Blocks: []gusseterr.BlockIR{{
			Term: gusseterr.Terminator{
				Kind:     gusseterr.TermReturn,
				SiteID:   2,
				RetSlot:  0,
				RetFlags: gusseterr.RetFlagsMask,
			},
		}},
	}}

	validFrame, err := gusseterr.EncodePackage(validPkg)
	if err != nil {
		t.Fatalf("EncodePackage(valid): %v", err)
	}
	got, err := gusseterr.SolveFrame(ctx, validFrame)
	if err != nil {
		t.Fatalf("SolveFrame(valid): %v", err)
	}
	want, err := gusseterr.SolveFrameOracle(ctx, validFrame)
	if err != nil {
		t.Fatalf("SolveFrameOracle(valid): %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("valid flag combination output mismatch: engine=%x oracle=%x", got, want)
	}

	type badCase struct {
		field string
		val   uint8
		pkg   []gusseterr.FuncIR
	}
	var cases []badCase
	for _, bad := range []uint8{1 << 3, 1 << 7, 0xff} {
		cases = append(cases,
			badCase{
				field: "func_flags",
				val:   bad,
				pkg: []gusseterr.FuncIR{{
					Flags:     bad,
					SlotFlags: []uint8{0},
					Blocks:    []gusseterr.BlockIR{{Term: gusseterr.Terminator{Kind: gusseterr.TermStop}}},
				}},
			},
			badCase{
				field: "slot_flags",
				val:   bad,
				pkg: []gusseterr.FuncIR{{
					SlotFlags: []uint8{bad},
					Blocks:    []gusseterr.BlockIR{{Term: gusseterr.Terminator{Kind: gusseterr.TermStop}}},
				}},
			},
		)
	}
	for _, bad := range []uint8{1 << 2, 1 << 7, 0xff} {
		cases = append(cases,
			badCase{
				field: "tuple_flags",
				val:   bad,
				pkg: []gusseterr.FuncIR{{
					SlotFlags: []uint8{0},
					Tuples:    []gusseterr.TupleMeta{{ErrSlot: 0, CallSiteID: 1, Flags: bad}},
					Blocks:    []gusseterr.BlockIR{{Term: gusseterr.Terminator{Kind: gusseterr.TermStop}}},
				}},
			},
			badCase{
				field: "ret_flags",
				val:   bad,
				pkg: []gusseterr.FuncIR{{
					SlotFlags: []uint8{0},
					Blocks: []gusseterr.BlockIR{{
						Term: gusseterr.Terminator{Kind: gusseterr.TermReturn, SiteID: 2, RetSlot: 0, RetFlags: bad},
					}},
				}},
			},
		)
	}

	for _, tc := range cases {
		frame, err := gusseterr.EncodePackage(tc.pkg)
		if err != nil {
			t.Fatalf("EncodePackage(%s=%d): %v", tc.field, tc.val, err)
		}
		wantMsg := fmt.Sprintf("invalid %s tag: %d", tc.field, tc.val)
		_, err = gusseterr.SolveFrame(ctx, frame)
		if err == nil {
			t.Fatalf("SolveFrame(%s=%d) unexpectedly succeeded", tc.field, tc.val)
		}
		_, oErr := gusseterr.SolveFrameOracle(ctx, frame)
		if oErr == nil {
			t.Fatalf("SolveFrameOracle(%s=%d) unexpectedly succeeded", tc.field, tc.val)
		}
		if err.Error() != wantMsg || oErr.Error() != wantMsg {
			t.Fatalf("%s=%d: engine=%q oracle=%q, want %q", tc.field, tc.val, err.Error(), oErr.Error(), wantMsg)
		}
	}
}

func TestCancelledContextPropagates(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	pkg := buildRandomPackage(rand.New(rand.NewPCG(7, 11)), 12, 10)
	if _, err := gusseterr.Solve(ctx, pkg); err == nil {
		t.Fatal("expected cancelled context to fail Solve")
	}
	if _, err := gusseterr.SolveOracle(ctx, pkg); err == nil {
		t.Fatal("expected cancelled context to fail SolveOracle")
	}
}

func TestDifferentialParityRandomizedCFGs(t *testing.T) {
	ctx := context.Background()
	rng := rand.New(rand.NewPCG(0x60ca_9001, 0x9052_ee42))

	sawSmall := false
	sawLargeBuffer := false

	for trial := range 250 {
		nFuncs := 1 + rng.IntN(16)
		nBlocks := 2 + rng.IntN(14)
		if trial%25 == 0 {
			// Force >4 KiB payload to exercise NewBuffer + CallBuffer path!
			nFuncs = 40
			nBlocks = 18
		}
		pkg := buildRandomPackage(rng, nFuncs, nBlocks)
		req, err := gusseterr.EncodePackage(pkg)
		if err != nil {
			t.Fatalf("trial %d EncodePackage: %v", trial, err)
		}
		if len(req) <= 4096 {
			sawSmall = true
		} else {
			sawLargeBuffer = true
		}

		gotBytes, err := gusseterr.SolveFrame(ctx, req)
		if err != nil {
			t.Fatalf("trial %d SolveFrame (%d bytes): %v", trial, len(req), err)
		}
		wantBytes, err := gusseterr.SolveFrameOracle(ctx, req)
		if err != nil {
			t.Fatalf("trial %d SolveFrameOracle (%d bytes): %v", trial, len(req), err)
		}
		if !bytes.Equal(gotBytes, wantBytes) {
			gotRes, _ := gusseterr.DecodeResult(gotBytes)
			wantRes, _ := gusseterr.DecodeResult(wantBytes)
			t.Fatalf("trial %d differential mismatch (frame=%d bytes):\nRust Gusset: %+v\nGo Oracle:   %+v",
				trial, len(req), gotRes, wantRes)
		}
	}
	if !sawSmall || !sawLargeBuffer {
		t.Fatalf("expected both <=4KiB (%v) and >4KiB (%v) frames to be exercised", sawSmall, sawLargeBuffer)
	}
}

func TestConcurrentGoroutineStress(t *testing.T) {
	ctx := context.Background()
	const workers = 32
	const iters = 15

	pkgs := make([][]gusseterr.FuncIR, workers)
	wants := make([][]byte, workers)
	for w := range workers {
		rng := rand.New(rand.NewPCG(uint64(100+w), uint64(900+w)))
		pkgs[w] = buildRandomPackage(rng, 18, 12)
		req, err := gusseterr.EncodePackage(pkgs[w])
		if err != nil {
			t.Fatal(err)
		}
		wb, err := gusseterr.SolveFrameOracle(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		wants[w] = wb
	}

	var wg sync.WaitGroup
	errCh := make(chan error, workers*iters)
	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			req, err := gusseterr.EncodePackage(pkgs[id])
			if err != nil {
				errCh <- err
				return
			}
			for range iters {
				got, err := gusseterr.SolveFrame(ctx, req)
				if err != nil {
					errCh <- err
					return
				}
				if !bytes.Equal(got, wants[id]) {
					t.Errorf("worker %d concurrent output diverged from oracle", id)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent SolveFrame error: %v", err)
	}
}

func buildRandomPackage(rng *rand.Rand, nFuncs, maxBlocks int) []gusseterr.FuncIR {
	funcs := make([]gusseterr.FuncIR, nFuncs)
	for fi := range nFuncs {
		nSlots := 4 + rng.IntN(8)
		slotFlags := make([]uint8, nSlots)
		for s := range nSlots {
			if s%2 == 0 {
				slotFlags[s] |= gusseterr.SlotIsError
			}
			if rng.IntN(5) == 0 {
				slotFlags[s] |= gusseterr.SlotInitWritable
			}
		}
		var flags uint8
		if rng.IntN(2) == 0 {
			flags |= gusseterr.FuncReturnsError
		}
		if rng.IntN(3) == 0 {
			flags |= gusseterr.FuncReturnsConcreteErrPtr
		}
		if rng.IntN(6) == 0 {
			flags |= gusseterr.FuncExternalMayNil
		}

		nTuples := 1 + rng.IntN(4)
		tuples := make([]gusseterr.TupleMeta, nTuples)
		for ti := range nTuples {
			es := uint32(rng.IntN(nSlots))
			var tf uint8
			if rng.IntN(4) == 0 {
				tf |= gusseterr.TupleErrBlanked
				es = gusseterr.NoneU32
			}
			if rng.IntN(4) == 0 {
				tf |= gusseterr.TupleIORead
			}
			tuples[ti] = gusseterr.TupleMeta{
				ErrSlot:    es,
				CallSiteID: uint32(1000*fi + ti),
				Flags:      tf,
			}
		}

		nb := 2 + rng.IntN(maxBlocks)
		if rng.IntN(8) == 0 {
			nb = 0 // bodyless function: summaries come from the flags alone
		}
		blocks := make([]gusseterr.BlockIR, nb)
		siteSeq := uint32(10_000 * (fi + 1))

		for bi := range nb {
			var phis []gusseterr.PhiIR
			if bi > 0 && rng.IntN(3) == 0 {
				p1 := uint32(rng.IntN(bi))
				p2 := uint32(rng.IntN(nb))
				phis = append(phis, gusseterr.PhiIR{
					DstSlot: uint32(rng.IntN(nSlots)),
					Incoming: []gusseterr.PhiEdge{
						{PredBB: p1, SrcSlot: uint32(rng.IntN(nSlots))},
						{PredBB: p2, SrcSlot: uint32(rng.IntN(nSlots))},
					},
				})
			}

			nOps := 1 + rng.IntN(6)
			ops := make([]gusseterr.OpIR, 0, nOps)
			for range nOps {
				siteSeq++
				sA := uint32(rng.IntN(nSlots))
				sB := uint32(rng.IntN(nSlots))
				switch rng.IntN(11) {
				case 0:
					ops = append(ops, gusseterr.OpIR{Kind: gusseterr.OpUnhandledErr, SiteID: siteSeq})
				case 1:
					tid := uint32(rng.IntN(nTuples))
					es := tuples[tid].ErrSlot
					cSlot := uint32((int(sA) + 1) % nSlots)
					ops = append(ops, gusseterr.OpIR{
						Kind:       gusseterr.OpBindTuple,
						SiteID:     siteSeq,
						TupleID:    tid,
						SlotA:      es,
						Companions: []uint32{cSlot},
					})
				case 2:
					ops = append(ops, gusseterr.OpIR{Kind: gusseterr.OpBindErr, SiteID: siteSeq, SlotA: sA})
				case 3:
					src := sB
					if rng.IntN(3) == 0 {
						src = gusseterr.NoneU32
					}
					ops = append(ops, gusseterr.OpIR{
						Kind:         gusseterr.OpAssignSlot,
						SiteID:       siteSeq,
						SlotA:        sA,
						SlotB:        src,
						NilHint:      uint8(rng.IntN(4)),
						WritableHint: uint8(rng.IntN(2)),
					})
				case 4:
					callee := uint32(rng.IntN(nFuncs))
					ops = append(ops, gusseterr.OpIR{
						Kind:   gusseterr.OpCallConcretePtr,
						SiteID: siteSeq,
						SlotA:  sA,
						SlotB:  callee,
					})
				case 5:
					ops = append(ops, gusseterr.OpIR{Kind: gusseterr.OpObserveErr, SiteID: siteSeq, SlotA: sA})
				case 6:
					ops = append(ops, gusseterr.OpIR{Kind: gusseterr.OpUseCompanion, SiteID: siteSeq, SlotA: sA})
				case 7:
					ops = append(ops, gusseterr.OpIR{Kind: gusseterr.OpShadowErr, SiteID: siteSeq, SlotA: sA, SlotB: sB})
				case 8:
					ops = append(ops, gusseterr.OpIR{Kind: gusseterr.OpBoxConcreteErr, SiteID: siteSeq, SlotA: sA})
				case 9:
					ops = append(ops, gusseterr.OpIR{Kind: gusseterr.OpMarkWritable, SiteID: siteSeq, SlotA: sA})
				case 10:
					ops = append(ops, gusseterr.OpIR{
						Kind:    gusseterr.OpUnhandledClose,
						SiteID:  siteSeq,
						SlotA:   sA,
						IsDefer: rng.IntN(2) == 0,
					})
				}
			}

			siteSeq++
			var term gusseterr.Terminator
			if bi == nb-1 {
				var rf uint8
				if rng.IntN(2) == 0 {
					rf |= gusseterr.RetLiteralNilErr
				}
				if rng.IntN(3) == 0 {
					rf |= gusseterr.RetConcreteLiteralNil
				}
				retSlot := uint32(rng.IntN(nSlots))
				if rng.IntN(4) == 0 {
					retSlot = gusseterr.NoneU32
				}
				term = gusseterr.Terminator{
					Kind:     gusseterr.TermReturn,
					SiteID:   siteSeq,
					RetSlot:  retSlot,
					RetFlags: rf,
				}
			} else {
				switch rng.IntN(4) {
				case 0:
					// Include occasional back-edges to stress cyclic loop convergence!
					target := uint32(bi + 1)
					if rng.IntN(5) == 0 {
						target = uint32(rng.IntN(nb))
					}
					term = gusseterr.Terminator{Kind: gusseterr.TermJump, Target: target}
				case 1, 2:
					tBB := uint32(bi + 1)
					fBB := uint32(rng.IntN(nb))
					ck := uint8(rng.IntN(4))
					cs := uint32(rng.IntN(nSlots))
					if ck == gusseterr.CondOpaque && rng.IntN(2) == 0 {
						cs = gusseterr.NoneU32
					}
					term = gusseterr.Terminator{
						Kind:     gusseterr.TermCond,
						Target:   tBB,
						FalseBB:  fBB,
						CondKind: ck,
						CondSlot: cs,
					}
				case 3:
					term = gusseterr.Terminator{Kind: gusseterr.TermStop}
				}
			}
			blocks[bi] = gusseterr.BlockIR{Phis: phis, Ops: ops, Term: term}
		}

		if nb >= 4 && rng.IntN(3) == 0 {
			stampErrPhiLoop(rng, blocks, nSlots, &siteSeq)
		}

		funcs[fi] = gusseterr.FuncIR{
			Flags:     flags,
			SlotFlags: slotFlags,
			Tuples:    tuples,
			Blocks:    blocks,
		}
	}
	return funcs
}

// stampErrPhiLoop rewrites blocks 0..3 into `e := init; for { e = call() }; box(e)`: block 1 is
// a loop header whose phi over an error-typed slot reads the pre-loop value from block 0 and
// the value produced in the body (block 2) only through the back edge, and block 3 boxes the
// phi. This is the shape the worklist must re-queue the header for when the back-edge state
// changes; both engines share the algorithm, so only a generated oracle-vs-engine run on this
// shape plus the fixtures in passes/errcheck can show it.
func stampErrPhiLoop(rng *rand.Rand, blocks []gusseterr.BlockIR, nSlots int, siteSeq *uint32) {
	pick := func() uint32 { return uint32(rng.IntN(nSlots)) }
	dst, pre, body := pick(), pick(), pick()
	callee := uint32(0)
	*siteSeq++
	blocks[0].Ops = append(blocks[0].Ops, gusseterr.OpIR{
		Kind: gusseterr.OpAssignSlot, SiteID: *siteSeq, SlotA: pre, SlotB: gusseterr.NoneU32, NilHint: gusseterr.AssignNilNonNil,
	})
	blocks[0].Term = gusseterr.Terminator{Kind: gusseterr.TermJump, Target: 1}
	blocks[1].Phis = []gusseterr.PhiIR{{DstSlot: dst, Incoming: []gusseterr.PhiEdge{
		{PredBB: 0, SrcSlot: pre}, {PredBB: 2, SrcSlot: body},
	}}}
	blocks[1].Term = gusseterr.Terminator{
		Kind: gusseterr.TermCond, Target: 2, FalseBB: 3, CondKind: gusseterr.CondOpaque, CondSlot: gusseterr.NoneU32,
	}
	*siteSeq++
	blocks[2].Ops = append(blocks[2].Ops, gusseterr.OpIR{
		Kind: gusseterr.OpCallConcretePtr, SiteID: *siteSeq, SlotA: body, SlotB: callee,
	})
	blocks[2].Term = gusseterr.Terminator{Kind: gusseterr.TermJump, Target: 1}
	*siteSeq++
	blocks[3].Ops = append(blocks[3].Ops, gusseterr.OpIR{
		Kind: gusseterr.OpBoxConcreteErr, SiteID: *siteSeq, SlotA: dst,
	})
}

func TestLatePhiActivationAndCyclicErrLinkOracleParity(t *testing.T) {
	ctx := context.Background()
	pkg := []gusseterr.FuncIR{
		// Function 0: Diamond CFG where bb0 -> bb2 runs before bb1 -> bb2 without
		// changing inStates[2], requiring edgeChanged to activate PhiIR incoming (1, 1).
		{
			SlotFlags: []uint8{0, 0, gusseterr.SlotIsError, 0},
			Tuples:    []gusseterr.TupleMeta{{ErrSlot: 2, CallSiteID: 10}},
			Blocks: []gusseterr.BlockIR{
				{
					Ops: []gusseterr.OpIR{
						{Kind: gusseterr.OpBindTuple, SiteID: 10, TupleID: 0, SlotA: 2, Companions: []uint32{1}},
						{Kind: gusseterr.OpObserveErr, SiteID: 11, SlotA: 2},
					},
					Term: gusseterr.Terminator{Kind: gusseterr.TermCond, Target: 2, FalseBB: 1, CondKind: gusseterr.CondOpaque, CondSlot: gusseterr.NoneU32},
				},
				{
					Term: gusseterr.Terminator{Kind: gusseterr.TermJump, Target: 2},
				},
				{
					Phis: []gusseterr.PhiIR{{DstSlot: 3, Incoming: []gusseterr.PhiEdge{{PredBB: 0, SrcSlot: 0}, {PredBB: 1, SrcSlot: 1}}}},
					Term: gusseterr.Terminator{Kind: gusseterr.TermJump, Target: 3},
				},
				{
					Ops:  []gusseterr.OpIR{{Kind: gusseterr.OpUseCompanion, SiteID: 77, SlotA: 3}},
					Term: gusseterr.Terminator{Kind: gusseterr.TermStop},
				},
			},
		},
		// Function 1: Cyclic back-edge invalidating ErrLink(Tuple(0)) -> ErrLink(None).
		{
			SlotFlags: []uint8{gusseterr.SlotIsError, 0, 0},
			Tuples:    []gusseterr.TupleMeta{{ErrSlot: 0, CallSiteID: 1}},
			Blocks: []gusseterr.BlockIR{
				{
					Ops:  []gusseterr.OpIR{{Kind: gusseterr.OpBindTuple, SiteID: 1, TupleID: 0, SlotA: 0, Companions: []uint32{1}}},
					Term: gusseterr.Terminator{Kind: gusseterr.TermJump, Target: 1},
				},
				{
					Term: gusseterr.Terminator{Kind: gusseterr.TermCond, Target: 2, FalseBB: 3, CondKind: gusseterr.CondIsNil, CondSlot: 0},
				},
				{
					Phis: []gusseterr.PhiIR{{DstSlot: 2, Incoming: []gusseterr.PhiEdge{{PredBB: 1, SrcSlot: 1}}}},
					Ops:  []gusseterr.OpIR{{Kind: gusseterr.OpAssignSlot, SiteID: 2, SlotA: 0, SlotB: gusseterr.NoneU32, NilHint: gusseterr.AssignNilMustNil}},
					Term: gusseterr.Terminator{Kind: gusseterr.TermCond, Target: 1, FalseBB: 4, CondKind: gusseterr.CondOpaque, CondSlot: gusseterr.NoneU32},
				},
				{
					Term: gusseterr.Terminator{Kind: gusseterr.TermStop},
				},
				{
					Ops:  []gusseterr.OpIR{{Kind: gusseterr.OpUseCompanion, SiteID: 99, SlotA: 2}},
					Term: gusseterr.Terminator{Kind: gusseterr.TermStop},
				},
			},
		},
	}

	req, err := gusseterr.EncodePackage(pkg)
	if err != nil {
		t.Fatalf("EncodePackage: %v", err)
	}
	wantBytes, err := gusseterr.SolveFrameOracle(ctx, req)
	if err != nil {
		t.Fatalf("SolveFrameOracle: %v", err)
	}
	wantRes, err := gusseterr.DecodeResult(wantBytes)
	if err != nil {
		t.Fatalf("DecodeResult: %v", err)
	}
	if len(wantRes.Findings) != 2 {
		t.Fatalf("expected both ERR002 findings (sites 77 and 99), got %+v", wantRes.Findings)
	}
	if gusseterr.NativeActive() {
		gotBytes, err := gusseterr.SolveFrame(ctx, req)
		if err != nil {
			t.Fatalf("SolveFrame: %v", err)
		}
		if !bytes.Equal(gotBytes, wantBytes) {
			gotRes, _ := gusseterr.DecodeResult(gotBytes)
			t.Fatalf("Rust vs Oracle mismatch:\nRust:   %+v\nOracle: %+v", gotRes, wantRes)
		}
	}
}

func TestPhiMonotonicityAndParityCompletePartialAndEntry(t *testing.T) {
	ctx := context.Background()

	pkg := []gusseterr.FuncIR{
		// Function 0: Complete diamond Phi (bb0 -> {bb2, bb1}, bb1 -> bb2 -> bb3).
		// s0 = NonNil, s1 = MustNil, s2 = Phi(bb0: s0, bb1: s1) -> MayNil -> ERR004_MAY_NIL.
		{
			Flags:     gusseterr.FuncReturnsConcreteErrPtr,
			SlotFlags: []uint8{0, 0, 0},
			Blocks: []gusseterr.BlockIR{
				{
					Ops: []gusseterr.OpIR{
						{Kind: gusseterr.OpAssignSlot, SiteID: 1, SlotA: 0, SlotB: gusseterr.NoneU32, NilHint: gusseterr.AssignNilNonNil},
						{Kind: gusseterr.OpAssignSlot, SiteID: 2, SlotA: 1, SlotB: gusseterr.NoneU32, NilHint: gusseterr.AssignNilMustNil},
					},
					Term: gusseterr.Terminator{Kind: gusseterr.TermCond, Target: 2, FalseBB: 1, CondKind: gusseterr.CondOpaque, CondSlot: gusseterr.NoneU32},
				},
				{
					Term: gusseterr.Terminator{Kind: gusseterr.TermJump, Target: 2},
				},
				{
					Phis: []gusseterr.PhiIR{{DstSlot: 2, Incoming: []gusseterr.PhiEdge{{PredBB: 0, SrcSlot: 0}, {PredBB: 1, SrcSlot: 1}}}},
					Term: gusseterr.Terminator{Kind: gusseterr.TermJump, Target: 3},
				},
				{
					Ops:  []gusseterr.OpIR{{Kind: gusseterr.OpBoxConcreteErr, SiteID: 10, SlotA: 2}},
					Term: gusseterr.Terminator{Kind: gusseterr.TermReturn, SiteID: 11, RetSlot: 2},
				},
			},
		},
		// Function 1: 4-block partial-Phi reproducer (bb0 -> {bb2, bb1}, bb1 -> bb2 -> bb3).
		// bb2 pops before bb1 under FIFO; Phi(bb1: s0) omits bb0. Pure-join Phi semantics
		// must converge to MustNil -> ERR004_MUST_NIL in both Rust and Go oracle.
		{
			SlotFlags: []uint8{0, 0},
			Blocks: []gusseterr.BlockIR{
				{
					Ops:  []gusseterr.OpIR{{Kind: gusseterr.OpAssignSlot, SiteID: 1, SlotA: 0, SlotB: gusseterr.NoneU32, NilHint: gusseterr.AssignNilMustNil}},
					Term: gusseterr.Terminator{Kind: gusseterr.TermCond, Target: 2, FalseBB: 1, CondKind: gusseterr.CondOpaque, CondSlot: gusseterr.NoneU32},
				},
				{
					Term: gusseterr.Terminator{Kind: gusseterr.TermJump, Target: 2},
				},
				{
					Phis: []gusseterr.PhiIR{{DstSlot: 1, Incoming: []gusseterr.PhiEdge{{PredBB: 1, SrcSlot: 0}}}},
					Term: gusseterr.Terminator{Kind: gusseterr.TermJump, Target: 3},
				},
				{
					Ops:  []gusseterr.OpIR{{Kind: gusseterr.OpBoxConcreteErr, SiteID: 20, SlotA: 1}},
					Term: gusseterr.Terminator{Kind: gusseterr.TermStop},
				},
			},
		},
		// Function 2: Entry-block Phi with back-edge (bb0 -> {bb1, bb2}, bb1 -> bb0).
		// bb0: s1 = Phi(bb1: s0); s0 = MustNil; bb2: BoxConcreteErr(s1) -> ERR004_MUST_NIL.
		{
			SlotFlags: []uint8{0, 0},
			Blocks: []gusseterr.BlockIR{
				{
					Phis: []gusseterr.PhiIR{{DstSlot: 1, Incoming: []gusseterr.PhiEdge{{PredBB: 1, SrcSlot: 0}}}},
					Ops:  []gusseterr.OpIR{{Kind: gusseterr.OpAssignSlot, SiteID: 1, SlotA: 0, SlotB: gusseterr.NoneU32, NilHint: gusseterr.AssignNilMustNil}},
					Term: gusseterr.Terminator{Kind: gusseterr.TermCond, Target: 1, FalseBB: 2, CondKind: gusseterr.CondOpaque, CondSlot: gusseterr.NoneU32},
				},
				{
					Term: gusseterr.Terminator{Kind: gusseterr.TermJump, Target: 0},
				},
				{
					Ops:  []gusseterr.OpIR{{Kind: gusseterr.OpBoxConcreteErr, SiteID: 30, SlotA: 1}},
					Term: gusseterr.Terminator{Kind: gusseterr.TermStop},
				},
			},
		},
	}

	req, err := gusseterr.EncodePackage(pkg)
	if err != nil {
		t.Fatalf("EncodePackage: %v", err)
	}
	wantBytes, err := gusseterr.SolveFrameOracle(ctx, req)
	if err != nil {
		t.Fatalf("SolveFrameOracle: %v", err)
	}
	wantRes, err := gusseterr.DecodeResult(wantBytes)
	if err != nil {
		t.Fatalf("DecodeResult: %v", err)
	}

	wantFindings := []gusseterr.Finding{
		{FuncIdx: 0, SiteID: 10, RuleCode: gusseterr.RuleERR004, SubKind: gusseterr.SubERR004MayNil},
		{FuncIdx: 1, SiteID: 20, RuleCode: gusseterr.RuleERR004, SubKind: gusseterr.SubERR004MustNil},
		{FuncIdx: 2, SiteID: 30, RuleCode: gusseterr.RuleERR004, SubKind: gusseterr.SubERR004MustNil},
	}
	if len(wantRes.Findings) != len(wantFindings) {
		t.Fatalf("oracle findings = %+v, want %+v", wantRes.Findings, wantFindings)
	}
	for i := range wantFindings {
		if wantRes.Findings[i] != wantFindings[i] {
			t.Fatalf("oracle finding[%d] = %+v, want %+v", i, wantRes.Findings[i], wantFindings[i])
		}
	}

	if gusseterr.NativeActive() {
		gotBytes, err := gusseterr.SolveFrame(ctx, req)
		if err != nil {
			t.Fatalf("SolveFrame: %v", err)
		}
		if !bytes.Equal(gotBytes, wantBytes) {
			gotRes, _ := gusseterr.DecodeResult(gotBytes)
			t.Fatalf("Rust vs Oracle Phi parity mismatch:\nRust:   %+v\nOracle: %+v", gotRes, wantRes)
		}
	}
}

func TestAcyclicDAGIterationBudgetParity(t *testing.T) {
	ctx := context.Background()

	// Construct a valid acyclic DAG with Flags=0, Tuples=nil, 500 slots, and 1,550 blocks
	// (500 spine blocks + 500 wave trigger blocks + 550 tail blocks).
	// Under FIFO worklist order, each of the 500 staggered waves marks a distinct slot
	// writable and propagates through all 550 tail blocks (500 + 500 + 500*550 = 276,000 steps),
	// exceeding MaxIterationsPerFunc (250,000). Both native Rust and the pure-Go oracle must
	// refuse with ErrIterationBudgetExceeded and identical error text.
	const (
		nWaves = 500
		nTail  = 550
		nSlots = nWaves
	)
	const (
		waveBase = nWaves
		tailBase = 2 * nWaves
		nBlocks  = tailBase + nTail // 1,550
	)

	blocks := make([]gusseterr.BlockIR, nBlocks)
	for k := range nWaves {
		if k+1 < nWaves {
			blocks[k] = gusseterr.BlockIR{
				Term: gusseterr.Terminator{
					Kind:     gusseterr.TermCond,
					Target:   uint32(waveBase + k),
					FalseBB:  uint32(k + 1),
					CondKind: gusseterr.CondOpaque,
					CondSlot: gusseterr.NoneU32,
				},
			}
		} else {
			blocks[k] = gusseterr.BlockIR{
				Term: gusseterr.Terminator{
					Kind:   gusseterr.TermJump,
					Target: uint32(waveBase + k),
				},
			}
		}

		blocks[waveBase+k] = gusseterr.BlockIR{
			Ops: []gusseterr.OpIR{{
				Kind:   gusseterr.OpMarkWritable,
				SiteID: uint32(k + 1),
				SlotA:  uint32(k),
			}},
			Term: gusseterr.Terminator{
				Kind:   gusseterr.TermJump,
				Target: uint32(tailBase),
			},
		}
	}
	for j := range nTail {
		if j+1 < nTail {
			blocks[tailBase+j] = gusseterr.BlockIR{
				Term: gusseterr.Terminator{
					Kind:   gusseterr.TermJump,
					Target: uint32(tailBase + j + 1),
				},
			}
		} else {
			blocks[tailBase+j] = gusseterr.BlockIR{
				Term: gusseterr.Terminator{
					Kind: gusseterr.TermStop,
				},
			}
		}
	}

	pkg := []gusseterr.FuncIR{{
		Flags:     0,
		SlotFlags: make([]uint8, nSlots),
		Tuples:    nil,
		Blocks:    blocks,
	}}

	req, err := gusseterr.EncodePackage(pkg)
	if err != nil {
		t.Fatalf("EncodePackage: %v", err)
	}

	_, gotErr := gusseterr.SolveFrame(ctx, req)
	_, oracleErr := gusseterr.SolveFrameOracle(ctx, req)

	if !errors.Is(gotErr, gusseterr.ErrIterationBudgetExceeded) {
		t.Fatalf("SolveFrame error = %v, want ErrIterationBudgetExceeded", gotErr)
	}
	if !errors.Is(oracleErr, gusseterr.ErrIterationBudgetExceeded) {
		t.Fatalf("SolveFrameOracle error = %v, want ErrIterationBudgetExceeded", oracleErr)
	}
	if gotErr.Error() != oracleErr.Error() {
		t.Fatalf("error text mismatch: engine=%q oracle=%q", gotErr.Error(), oracleErr.Error())
	}
}
