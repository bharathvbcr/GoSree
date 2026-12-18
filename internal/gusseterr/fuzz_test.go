package gusseterr_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/bharathvbcr/gosree/internal/gusseterr"
)

var refusalSentinels = []struct {
	name string
	err  error
}{
	{"ErrLimitExceeded", gusseterr.ErrLimitExceeded},
	{"ErrWorkBudgetExceeded", gusseterr.ErrWorkBudgetExceeded},
	{"ErrDecodedBytesExceeded", gusseterr.ErrDecodedBytesExceeded},
	{"ErrCallgraphBudgetExceeded", gusseterr.ErrCallgraphBudgetExceeded},
	{"ErrIterationBudgetExceeded", gusseterr.ErrIterationBudgetExceeded},
	{"ErrResponseTooLarge", gusseterr.ErrResponseTooLarge},
}

func checkSolveParity(got []byte, err error, want []byte, oracleErr error, opensBefore, opensAfter int64) error {
	if opensAfter != opensBefore {
		return fmt.Errorf("shared handle was retired (engine panic?): opens %d -> %d", opensBefore, opensAfter)
	}
	if (err == nil) != (oracleErr == nil) {
		return fmt.Errorf("engines disagree on validity: engine err = %v, oracle err = %v", err, oracleErr)
	}
	if err != nil {
		for _, s := range refusalSentinels {
			gotMatch := errors.Is(err, s.err)
			wantMatch := errors.Is(oracleErr, s.err)
			if gotMatch != wantMatch {
				return fmt.Errorf("engines disagree on sentinel %s: engine=%v (%v), oracle=%v (%v)", s.name, gotMatch, err, wantMatch, oracleErr)
			}
		}
		if err.Error() != oracleErr.Error() {
			return fmt.Errorf("engines disagree on error text: engine=%q, oracle=%q", err.Error(), oracleErr.Error())
		}
		return nil
	}
	if !bytes.Equal(got, want) {
		return fmt.Errorf("engines disagree on response bytes (got %d bytes, want %d bytes)", len(got), len(want))
	}
	return nil
}

// FuzzDecoders feeds arbitrary bytes to every decoder and engine. The property is that nothing
// panics or aborts: an invalid frame produces the exact same refusal sentinel and error text,
// and when both engines accept a frame they return identical bytes. A Rust panic would retire
// the shared handle, which Opens() shows.
func FuzzDecoders(f *testing.F) {
	ctx := context.Background()
	f.Add([]byte(nil))
	f.Add([]byte("GSE1"))
	f.Add([]byte("GSR1"))
	f.Add([]byte("GSE1\x00\x00\x00\x00"))
	f.Add(headerOnlyFrame(4096, 0, 2049))
	f.Add(headerOnlyFrame(1, 1, 1))
	// Hostile counts with few bytes: the largest claimed counts at each level the decoded-size
	// bound charges (slots, tuples, blocks, phis, ops, phi arity, companions), and a claim of
	// every function the frame allows.
	f.Add(headerOnlyFrame(gusseterr.MaxSlots, gusseterr.MaxTuples, 8))
	f.Add(headerOnlyFrame(0, 0, gusseterr.MaxBlocks))
	f.Add(claimFrame(gusseterr.MaxPhisPerBlock, gusseterr.MaxOpsPerBlock))
	f.Add(claimFrame(0, gusseterr.MaxOpsPerBlock))
	f.Add(claimFrame(1, 0))
	f.Add(binary.LittleEndian.AppendUint32([]byte("GSE1"), gusseterr.MaxFuncs))
	f.Add(binary.LittleEndian.AppendUint32([]byte("GSE1"), gusseterr.MaxFuncs+1))
	for _, pkg := range [][]gusseterr.FuncIR{
		errPhiLoopPackage(),
		twoBranchTuplePackage(true),
		buildRandomPackage(rand.New(rand.NewPCG(1, 2)), 4, 6),
		buildRandomPackage(rand.New(rand.NewPCG(3, 4)), 8, 10),
	} {
		req, err := gusseterr.EncodePackage(pkg)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(req)
		if resp, err := gusseterr.SolveFrameOracle(ctx, req); err == nil {
			f.Add(resp)
		}
	}

	if err := gusseterr.Check(ctx); err != nil { // open the shared handle before counting opens
		f.Fatal(err)
	}
	opens := gusseterr.Opens()

	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = gusseterr.DecodeResult(data)
		_, decErr := gusseterr.DecodePackage(data)
		want, oracleErr := gusseterr.SolveFrameOracle(ctx, data)
		if decErr != nil && oracleErr == nil {
			t.Fatalf("SolveFrameOracle accepted a frame DecodePackage rejected: %v", decErr)
		}
		got, err := gusseterr.SolveFrame(ctx, data)
		if parityErr := checkSolveParity(got, err, want, oracleErr, opens, gusseterr.Opens()); parityErr != nil {
			t.Fatalf("frame %x: %v", data, parityErr)
		}
	})
}

// irReader consumes fuzzer bytes directly while available (preserving localized coverage-guided
// mutations) and falls back to a deterministic xorshift64* stream seeded from the input once
// exhausted so compact seeds can still expand into rich >4096-byte structured packages.
type irReader struct {
	data  []byte
	pos   int
	state uint64
}

func newIRReader(data []byte) *irReader {
	s := uint64(0x9e3779b97f4a7c15) ^ uint64(len(data))<<32
	for _, b := range data {
		s ^= uint64(b)
		s *= 0x100000001b3
	}
	if s == 0 {
		s = 0xdeadbeefcafebabe
	}
	return &irReader{data: data, state: s}
}

func (r *irReader) u8() uint8 {
	if r.pos < len(r.data) {
		b := r.data[r.pos]
		r.pos++
		return b
	}
	x := r.state
	x ^= x >> 12
	x ^= x << 25
	x ^= x >> 27
	r.state = x
	return uint8((x * 0x2545f4914f6cdd1d) >> 56)
}

func (r *irReader) intN(n int) int {
	if n <= 1 {
		return 0
	}
	if n <= 256 {
		return int(r.u8()) % n
	}
	v := uint16(r.u8()) | uint16(r.u8())<<8
	return int(v) % n
}

// buildStructuredPackage maps arbitrary fuzzer bytes into a valid []FuncIR package with
// multi-function call graphs, SCC cycles, SSA phis, and payloads that can exceed 4096 bytes
// while strictly respecting wire.go limits and safe per-worker memory caps.
func buildStructuredPackage(data []byte) []gusseterr.FuncIR {
	const (
		fuzzMaxFuncs      = 48
		fuzzMaxSlots      = 32
		fuzzMaxTuples     = 8
		fuzzMaxBlocks     = 24
		fuzzMaxPhis       = 4
		fuzzMaxPhiArity   = 4
		fuzzMaxOps        = 12
		fuzzMaxCompanions = 4
	)

	maxFuncs := min(fuzzMaxFuncs, gusseterr.MaxFuncs)
	maxSlots := min(fuzzMaxSlots, gusseterr.MaxSlots)
	maxTuples := min(fuzzMaxTuples, gusseterr.MaxTuples)
	maxBlocks := min(fuzzMaxBlocks, gusseterr.MaxBlocks)
	maxPhis := min(fuzzMaxPhis, gusseterr.MaxPhisPerBlock)
	maxPhiArity := min(fuzzMaxPhiArity, gusseterr.MaxPhiArity)
	maxOps := min(fuzzMaxOps, gusseterr.MaxOpsPerBlock)
	maxCompanions := min(fuzzMaxCompanions, gusseterr.MaxCompanions)

	r := newIRReader(data)
	mode := r.u8()
	largeFrame := (mode & 0x01) != 0
	forceSCC := (mode & 0x02) != 0
	forceLoopPhi := (mode & 0x04) != 0

	var nFuncs int
	var minBlocks int
	if largeFrame {
		nFuncs = min(24+r.intN(maxFuncs-23), maxFuncs)
		minBlocks = 8
	} else {
		nFuncs = min(1+r.intN(12), maxFuncs)
		minBlocks = 2
	}
	if forceSCC && nFuncs < 2 {
		nFuncs = 2
	}
	cycleLen := min(nFuncs, 2+int((mode>>3)&0x03))

	funcs := make([]gusseterr.FuncIR, nFuncs)
	for fi := range nFuncs {
		nSlots := min(2+r.intN(maxSlots-1), maxSlots)
		slotFlags := make([]uint8, nSlots)
		for s := range nSlots {
			b := r.u8()
			if b&0x01 != 0 {
				slotFlags[s] |= gusseterr.SlotIsError
			}
			if b&0x02 != 0 {
				slotFlags[s] |= gusseterr.SlotInitMayNilParam
			}
			if b&0x04 != 0 {
				slotFlags[s] |= gusseterr.SlotInitWritable
			}
		}

		var flags uint8
		fb := r.u8()
		if fb&0x01 != 0 {
			flags |= gusseterr.FuncReturnsError
		}
		if fb&0x02 != 0 || (forceSCC && fi < cycleLen) {
			flags |= gusseterr.FuncReturnsConcreteErrPtr
		}
		if fb&0x04 != 0 {
			flags |= gusseterr.FuncExternalMayNil
		}

		nTuples := min(1+r.intN(maxTuples), maxTuples)
		tuples := make([]gusseterr.TupleMeta, nTuples)
		for ti := range nTuples {
			tf := uint8(0)
			es := uint32(r.intN(nSlots))
			tb := r.u8()
			if tb&0x01 != 0 {
				tf |= gusseterr.TupleErrBlanked
				es = gusseterr.NoneU32
			}
			if tb&0x02 != 0 {
				tf |= gusseterr.TupleIORead
			}
			tuples[ti] = gusseterr.TupleMeta{
				ErrSlot:    es,
				CallSiteID: uint32(1000*fi + ti + 1),
				Flags:      tf,
			}
		}

		nb := min(minBlocks+r.intN(maxBlocks-minBlocks+1), maxBlocks)
		if !largeFrame && !(forceSCC && fi < cycleLen) && r.intN(10) == 0 {
			nb = 0 // bodyless function: summary from flags alone
		}
		if uint64(nb)*uint64(nSlots) > gusseterr.MaxStateCells {
			nb = int(gusseterr.MaxStateCells / uint64(max(nSlots, 1)))
		}

		blocks := make([]gusseterr.BlockIR, nb)
		siteSeq := uint32(100_000 * (fi + 1))

		for bi := range nb {
			var phis []gusseterr.PhiIR
			if bi > 0 && r.intN(3) == 0 {
				nPhis := 1 + r.intN(maxPhis)
				phis = make([]gusseterr.PhiIR, 0, nPhis)
				for range nPhis {
					arity := 1 + r.intN(maxPhiArity)
					inc := make([]gusseterr.PhiEdge, arity)
					for ei := range arity {
						pred := uint32(r.intN(nb))
						if ei == 0 {
							pred = uint32(r.intN(bi))
						}
						inc[ei] = gusseterr.PhiEdge{
							PredBB:  pred,
							SrcSlot: uint32(r.intN(nSlots)),
						}
					}
					phis = append(phis, gusseterr.PhiIR{
						DstSlot:  uint32(r.intN(nSlots)),
						Incoming: inc,
					})
				}
			}

			nOps := 1 + r.intN(maxOps)
			if largeFrame && nOps < 4 {
				nOps = 4
			}
			ops := make([]gusseterr.OpIR, 0, nOps)
			for range nOps {
				siteSeq++
				sA := uint32(r.intN(nSlots))
				sB := uint32(r.intN(nSlots))
				switch r.intN(11) {
				case 0:
					ops = append(ops, gusseterr.OpIR{Kind: gusseterr.OpUnhandledErr, SiteID: siteSeq})
				case 1:
					tid := uint32(r.intN(nTuples))
					nComp := 1 + r.intN(maxCompanions)
					comps := make([]uint32, nComp)
					for ci := range nComp {
						comps[ci] = uint32(r.intN(nSlots))
					}
					ops = append(ops, gusseterr.OpIR{
						Kind:       gusseterr.OpBindTuple,
						SiteID:     siteSeq,
						TupleID:    tid,
						SlotA:      tuples[tid].ErrSlot,
						Companions: comps,
					})
				case 2:
					ops = append(ops, gusseterr.OpIR{Kind: gusseterr.OpBindErr, SiteID: siteSeq, SlotA: sA})
				case 3:
					src := sB
					if r.intN(3) == 0 {
						src = gusseterr.NoneU32
					}
					ops = append(ops, gusseterr.OpIR{
						Kind:         gusseterr.OpAssignSlot,
						SiteID:       siteSeq,
						SlotA:        sA,
						SlotB:        src,
						NilHint:      uint8(r.intN(4)),
						WritableHint: uint8(r.intN(2)),
					})
				case 4:
					callee := uint32(r.intN(nFuncs))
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
						IsDefer: r.intN(2) == 0,
					})
				}
			}

			siteSeq++
			var term gusseterr.Terminator
			if bi == nb-1 {
				var rf uint8
				rb := r.u8()
				if rb&0x01 != 0 {
					rf |= gusseterr.RetLiteralNilErr
				}
				if rb&0x02 != 0 {
					rf |= gusseterr.RetConcreteLiteralNil
				}
				retSlot := uint32(r.intN(nSlots))
				if rb&0x04 != 0 {
					retSlot = gusseterr.NoneU32
				}
				term = gusseterr.Terminator{
					Kind:     gusseterr.TermReturn,
					SiteID:   siteSeq,
					RetSlot:  retSlot,
					RetFlags: rf,
				}
			} else {
				switch r.intN(4) {
				case 0:
					target := uint32(bi + 1)
					if r.intN(4) == 0 {
						target = uint32(r.intN(nb))
					}
					term = gusseterr.Terminator{Kind: gusseterr.TermJump, Target: target}
				case 1, 2:
					tBB := uint32(bi + 1)
					fBB := uint32(r.intN(nb))
					ck := uint8(r.intN(4))
					cs := uint32(r.intN(nSlots))
					if ck == gusseterr.CondOpaque && r.intN(2) == 0 {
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

		// Wire an explicit interprocedural SCC cycle across functions 0..cycleLen-1.
		if forceSCC && fi < cycleLen && nb >= 1 {
			nextFunc := uint32((fi + 1) % cycleLen)
			callSlot := uint32(r.intN(nSlots))
			siteSeq++
			if len(blocks[0].Ops) < maxOps {
				blocks[0].Ops = append(blocks[0].Ops, gusseterr.OpIR{
					Kind:   gusseterr.OpCallConcretePtr,
					SiteID: siteSeq,
					SlotA:  callSlot,
					SlotB:  nextFunc,
				})
			}
			if nb >= 2 {
				siteSeq++
				blocks[nb-1].Term = gusseterr.Terminator{
					Kind:     gusseterr.TermReturn,
					SiteID:   siteSeq,
					RetSlot:  callSlot,
					RetFlags: uint8(r.intN(4)),
				}
			}
		}

		// Wire an explicit loop-header SSA phi with a back-edge (blocks 0 -> 1 <-> 2, 1 -> 3).
		if forceLoopPhi && nb >= 4 {
			dst := uint32(r.intN(nSlots))
			pre := uint32(r.intN(nSlots))
			body := uint32(r.intN(nSlots))
			callee := uint32(r.intN(nFuncs))
			siteSeq++
			blocks[0].Ops = append(blocks[0].Ops[:min(len(blocks[0].Ops), maxOps-1)], gusseterr.OpIR{
				Kind:    gusseterr.OpAssignSlot,
				SiteID:  siteSeq,
				SlotA:   pre,
				SlotB:   gusseterr.NoneU32,
				NilHint: gusseterr.AssignNilNonNil,
			})
			blocks[0].Term = gusseterr.Terminator{Kind: gusseterr.TermJump, Target: 1}
			blocks[1].Phis = []gusseterr.PhiIR{{
				DstSlot: dst,
				Incoming: []gusseterr.PhiEdge{
					{PredBB: 0, SrcSlot: pre},
					{PredBB: 2, SrcSlot: body},
				},
			}}
			blocks[1].Term = gusseterr.Terminator{
				Kind:     gusseterr.TermCond,
				Target:   2,
				FalseBB:  3,
				CondKind: gusseterr.CondOpaque,
				CondSlot: gusseterr.NoneU32,
			}
			siteSeq++
			blocks[2].Ops = append(blocks[2].Ops[:min(len(blocks[2].Ops), maxOps-1)], gusseterr.OpIR{
				Kind:   gusseterr.OpCallConcretePtr,
				SiteID: siteSeq,
				SlotA:  body,
				SlotB:  callee,
			})
			blocks[2].Term = gusseterr.Terminator{Kind: gusseterr.TermJump, Target: 1}
			siteSeq++
			blocks[3].Ops = append(blocks[3].Ops[:min(len(blocks[3].Ops), maxOps-1)], gusseterr.OpIR{
				Kind:   gusseterr.OpBoxConcreteErr,
				SiteID: siteSeq,
				SlotA:  dst,
			})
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

// FuzzDifferentialStructuredIR maps fuzzer bytes into valid []FuncIR packages with
// multi-function call graphs, SCC cycles, SSA phis, and payloads exceeding 4096 bytes
// (exercising roundTrip's CallBuffer path) and asserts exact Rust-vs-Go parity.
func FuzzDifferentialStructuredIR(f *testing.F) {
	ctx := context.Background()
	// Mode bit 0: large frame (>4096 B), bit 1: SCC cycle, bit 2: loop SSA phi.
	f.Add([]byte{0x00, 1, 2, 3, 4, 5, 6, 7})
	f.Add([]byte{0x02, 4, 5, 6, 7, 8, 9, 10, 11})                   // SCC cycle
	f.Add([]byte{0x04, 3, 7, 11, 13, 17, 19, 23})                   // Loop SSA phi
	f.Add([]byte{0x06, 2, 3, 5, 7, 11, 13, 17, 19, 23, 29})         // SCC cycle + loop phi
	f.Add([]byte{0x01, 9, 8, 7, 6, 5, 4, 3, 2, 1})                  // Large frame (>4096 B)
	f.Add([]byte{0x07, 12, 34, 56, 78, 90, 123, 234, 45, 67, 89})   // Large frame + SCC + loop phi
	f.Add([]byte{0x1f, 0xff, 0x55, 0xaa, 0x13, 0x37, 0x42, 0x99})   // Large 4-func SCC + loop phi

	if err := gusseterr.Check(ctx); err != nil { // open the shared handle before counting opens
		f.Fatal(err)
	}
	opens := gusseterr.Opens()

	f.Fuzz(func(t *testing.T, data []byte) {
		pkg := buildStructuredPackage(data)
		req, err := gusseterr.EncodePackage(pkg)
		if err != nil {
			t.Fatalf("buildStructuredPackage produced unencodable IR: %v", err)
		}
		want, oracleErr := gusseterr.SolveFrameOracle(ctx, req)
		got, err := gusseterr.SolveFrame(ctx, req)
		if parityErr := checkSolveParity(got, err, want, oracleErr, opens, gusseterr.Opens()); parityErr != nil {
			t.Fatalf("structured IR (%d funcs, %d bytes): %v", len(pkg), len(req), parityErr)
		}
	})
}

func TestStructuredIRGeneratorProducesLargeFramesAndCycles(t *testing.T) {
	ctx := context.Background()
	if err := gusseterr.Check(ctx); err != nil {
		t.Fatal(err)
	}
	opens := gusseterr.Opens()

	sawSmall := false
	sawLarge := false
	for _, seed := range [][]byte{
		{0x00, 0, 0, 0, 0, 0, 0, 0},
		{0x06, 2, 3, 5, 7, 11, 13, 17, 19},
		{0x07, 12, 34, 56, 78, 90, 123, 234},
		{0x1f, 0xff, 0x55, 0xaa, 0x13, 0x37, 0x42, 0x99},
	} {
		pkg := buildStructuredPackage(seed)
		if len(pkg) > gusseterr.MaxFuncs {
			t.Fatalf("len(pkg)=%d exceeds MaxFuncs=%d", len(pkg), gusseterr.MaxFuncs)
		}
		for fi, fn := range pkg {
			if len(fn.SlotFlags) > gusseterr.MaxSlots {
				t.Fatalf("func %d slots=%d exceeds MaxSlots=%d", fi, len(fn.SlotFlags), gusseterr.MaxSlots)
			}
			if len(fn.Blocks) > gusseterr.MaxBlocks {
				t.Fatalf("func %d blocks=%d exceeds MaxBlocks=%d", fi, len(fn.Blocks), gusseterr.MaxBlocks)
			}
			if uint64(len(fn.Blocks))*uint64(len(fn.SlotFlags)) > gusseterr.MaxStateCells {
				t.Fatalf("func %d state cells=%d exceeds MaxStateCells=%d", fi, uint64(len(fn.Blocks))*uint64(len(fn.SlotFlags)), gusseterr.MaxStateCells)
			}
		}
		req, err := gusseterr.EncodePackage(pkg)
		if err != nil {
			t.Fatalf("seed %x EncodePackage: %v", seed, err)
		}
		if len(req) <= 4096 {
			sawSmall = true
		} else {
			sawLarge = true
		}
		want, oracleErr := gusseterr.SolveFrameOracle(ctx, req)
		got, err := gusseterr.SolveFrame(ctx, req)
		if parityErr := checkSolveParity(got, err, want, oracleErr, opens, gusseterr.Opens()); parityErr != nil {
			t.Fatalf("seed %x (%d bytes): %v", seed, len(req), parityErr)
		}
	}
	if !sawSmall || !sawLarge {
		t.Fatalf("expected both <=4096 B (%v) and >4096 B (%v) structured frames", sawSmall, sawLarge)
	}
}

func TestCheckSolveParityDetectsDivergence(t *testing.T) {
	if err := checkSolveParity([]byte("GSR1ok"), nil, []byte("GSR1ok"), nil, 1, 1); err != nil {
		t.Fatalf("identical success reported mismatch: %v", err)
	}
	if err := checkSolveParity([]byte("GSR1a"), nil, []byte("GSR1b"), nil, 1, 1); err == nil {
		t.Fatal("expected response byte divergence to fail")
	}
	if err := checkSolveParity([]byte("GSR1ok"), nil, []byte("GSR1ok"), nil, 1, 2); err == nil {
		t.Fatal("expected Opens() drift to fail")
	}
	eLimit := fmt.Errorf("GSE1 limit exceeded: num_funcs: %w", gusseterr.ErrLimitExceeded)
	eWork := fmt.Errorf("GSE1 limit exceeded: num_funcs: %w", gusseterr.ErrWorkBudgetExceeded)
	if err := checkSolveParity(nil, eLimit, nil, eWork, 1, 1); err == nil {
		t.Fatal("expected sentinel divergence to fail")
	}
	eMsgA := fmt.Errorf("limit msg A: %w", gusseterr.ErrLimitExceeded)
	eMsgB := fmt.Errorf("limit msg B: %w", gusseterr.ErrLimitExceeded)
	if err := checkSolveParity(nil, eMsgA, nil, eMsgB, 1, 1); err == nil {
		t.Fatal("expected error text divergence to fail")
	}
	if err := checkSolveParity(nil, eLimit, nil, eLimit, 1, 1); err != nil {
		t.Fatalf("identical sentinel and message reported mismatch: %v", err)
	}
}

// TestDecodersRejectRandomFramesWithoutPanicking is the bounded, always-on form of the fuzz
// target: random noise, noise behind valid magics, and byte mutations of valid frames.
func TestDecodersRejectRandomFramesWithoutPanicking(t *testing.T) {
	ctx := context.Background()
	rng := rand.New(rand.NewPCG(0xf00d, 0xbeef))
	valid, err := gusseterr.EncodePackage(buildRandomPackage(rng, 6, 8))
	if err != nil {
		t.Fatal(err)
	}
	if err := gusseterr.Check(ctx); err != nil {
		t.Fatal(err)
	}
	opens := gusseterr.Opens()
	accepted := 0
	const trials = 3000
	for i := range trials {
		var frame []byte
		switch i % 3 {
		case 0:
			frame = make([]byte, rng.IntN(200))
			for j := range frame {
				frame[j] = byte(rng.IntN(256))
			}
		case 1:
			frame = []byte("GSE1")
			for range rng.IntN(200) {
				frame = append(frame, byte(rng.IntN(256)))
			}
		default:
			frame = bytes.Clone(valid)
			for range 1 + rng.IntN(4) {
				frame[rng.IntN(len(frame))] = byte(rng.IntN(256))
			}
		}
		_, _ = gusseterr.DecodeResult(frame)
		want, oErr := gusseterr.SolveFrameOracle(ctx, frame)
		got, err := gusseterr.SolveFrame(ctx, frame)
		if (err == nil) != (oErr == nil) {
			t.Fatalf("frame %d (%x): engine err = %v, oracle err = %v", i, frame, err, oErr)
		}
		if err == nil {
			accepted++
			if !bytes.Equal(got, want) {
				t.Fatalf("frame %d (%x): engines disagree", i, frame)
			}
		}
		if gusseterr.Opens() != opens {
			t.Fatalf("frame %d (%x): shared handle was retired", i, frame)
		}
	}
	if accepted == trials {
		t.Fatal("every random frame was accepted; the decoders are not validating")
	}
}

// claimFrame is a one-function, one-block frame that claims nPhis phis and nOps ops and carries
// none of them.
func claimFrame(nPhis, nOps uint32) []byte {
	f := headerOnlyFrame(0, 0, 1)
	f = append(f, gusseterr.TermStop)
	f = binary.LittleEndian.AppendUint32(f, nPhis)
	if nPhis == 0 {
		f = binary.LittleEndian.AppendUint32(f, nOps)
	}
	return f
}

// TestHostileClaimFramesAgreeAcrossEngines: frames that claim the largest counts with almost no
// bytes are refused by both engines (never accepted by one and not the other), without
// retiring the shared handle.
func TestHostileClaimFramesAgreeAcrossEngines(t *testing.T) {
	ctx := context.Background()
	if err := gusseterr.Check(ctx); err != nil {
		t.Fatal(err)
	}
	opens := gusseterr.Opens()
	for name, frame := range map[string][]byte{
		"max slots and tuples":  headerOnlyFrame(gusseterr.MaxSlots, gusseterr.MaxTuples, 8),
		"max blocks":            headerOnlyFrame(0, 0, gusseterr.MaxBlocks),
		"max phis":              claimFrame(gusseterr.MaxPhisPerBlock, 0),
		"max ops":               claimFrame(0, gusseterr.MaxOpsPerBlock),
		"max funcs":             binary.LittleEndian.AppendUint32([]byte("GSE1"), gusseterr.MaxFuncs),
		"one func over the max": binary.LittleEndian.AppendUint32([]byte("GSE1"), gusseterr.MaxFuncs+1),
	} {
		_, oErr := gusseterr.SolveFrameOracle(ctx, frame)
		_, err := gusseterr.SolveFrame(ctx, frame)
		if oErr == nil || err == nil {
			t.Fatalf("%s: engine err = %v, oracle err = %v, want both to refuse", name, err, oErr)
		}
		if gusseterr.Opens() != opens {
			t.Fatalf("%s: shared handle was retired", name)
		}
	}
}
