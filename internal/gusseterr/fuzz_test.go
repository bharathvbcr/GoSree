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

var errSentinels = []struct {
	name string
	err  error
}{
	{"ErrWorkBudgetExceeded", gusseterr.ErrWorkBudgetExceeded},
	{"ErrDecodedBytesExceeded", gusseterr.ErrDecodedBytesExceeded},
	{"ErrCallgraphBudgetExceeded", gusseterr.ErrCallgraphBudgetExceeded},
	{"ErrIterationBudgetExceeded", gusseterr.ErrIterationBudgetExceeded},
	{"ErrResponseTooLarge", gusseterr.ErrResponseTooLarge},
	{"ErrLimitExceeded", gusseterr.ErrLimitExceeded},
}

func checkErrorParity(gotErr, oracleErr error) error {
	if (gotErr == nil) != (oracleErr == nil) {
		return fmt.Errorf("engines disagree on validity: engine err = %v, oracle err = %v", gotErr, oracleErr)
	}
	if gotErr == nil {
		return nil
	}
	for _, s := range errSentinels {
		gotIs := errors.Is(gotErr, s.err)
		oracleIs := errors.Is(oracleErr, s.err)
		if gotIs != oracleIs {
			return fmt.Errorf("sentinel %s parity mismatch (engine=%v, oracle=%v): engine err = %v, oracle err = %v",
				s.name, gotIs, oracleIs, gotErr, oracleErr)
		}
	}
	if gotErr.Error() != oracleErr.Error() {
		return fmt.Errorf("engines disagree on error text: engine=%q, oracle=%q", gotErr.Error(), oracleErr.Error())
	}
	return nil
}

func checkSolveParity(got []byte, err error, want []byte, oracleErr error, opensBefore, opensAfter int64) error {
	if opensAfter != opensBefore {
		return fmt.Errorf("shared handle was retired (engine panic?): opens %d -> %d", opensBefore, opensAfter)
	}
	if parityErr := checkErrorParity(err, oracleErr); parityErr != nil {
		return parityErr
	}
	if err == nil && !bytes.Equal(got, want) {
		return fmt.Errorf("engines disagree on response bytes (got %d bytes, want %d bytes)", len(got), len(want))
	}
	return nil
}

func assertErrorParity(t *testing.T, label string, gotErr, oracleErr error) {
	t.Helper()
	if err := checkErrorParity(gotErr, oracleErr); err != nil {
		t.Fatalf("%s: %v", label, err)
	}
}

// FuzzDecoders feeds arbitrary bytes to every decoder and engine. The property is that nothing
// panics or aborts: an invalid frame is an error matching identical sentinels across engines,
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
		// >4096 bytes to exercise the Gusset CallBuffer zero-copy path.
		buildRandomPackage(rand.New(rand.NewPCG(5, 6)), 40, 14),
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
		if gusseterr.Opens() != opens {
			t.Fatalf("shared handle was retired (engine panic?) on frame %x", data)
		}
		assertErrorParity(t, fmt.Sprintf("frame %x", data), err, oracleErr)
		if err == nil && !bytes.Equal(got, want) {
			t.Fatalf("engines disagree on %x", data)
		}
	})
}

type irReader struct {
	data []byte
	pos  int
}

func (r *irReader) u8() uint8 {
	if r.pos >= len(r.data) {
		return 0
	}
	b := r.data[r.pos]
	r.pos++
	return b
}

func (r *irReader) u32() uint32 {
	return uint32(r.u8()) | uint32(r.u8())<<8 | uint32(r.u8())<<16 | uint32(r.u8())<<24
}

func (r *irReader) intN(n int) int {
	if n <= 1 {
		return 0
	}
	return int(r.u8()) % n
}

// buildStructuredPackageFromBytes deterministically turns arbitrary fuzzer bytes into a
// well-formed []gusseterr.FuncIR exercising structured CFGs, SSA phis, call-graph SCCs,
// all 11 OpIR kinds, and both <=4096-byte inline and >4096-byte CallBuffer frames.
func buildStructuredPackageFromBytes(data []byte) []gusseterr.FuncIR {
	r := &irReader{data: data}
	header := r.u8()
	// High bit selects a large package shape (>= 28 functions, >= 10 blocks) so the encoded
	// GSE1 frame crosses the 4096-byte maxInlineFrame threshold into h.CallBuffer.
	largeMode := header&0x80 != 0
	nFuncs := 1 + int(header&0x3f)
	if largeMode && nFuncs < 32 {
		nFuncs = 32 + (nFuncs % 24)
	}
	sccMode := r.u8() % 4 // 0: mixed, 1: ring SCC, 2: pairwise SCCs, 3: self+chain SCCs

	funcs := make([]gusseterr.FuncIR, nFuncs)
	for fi := range nFuncs {
		flags := r.u8() & (gusseterr.FuncReturnsError | gusseterr.FuncReturnsConcreteErrPtr | gusseterr.FuncExternalMayNil)
		nSlots := 2 + r.intN(10)
		if largeMode && nSlots < 6 {
			nSlots = 6 + (nSlots % 6)
		}
		slotFlags := make([]uint8, nSlots)
		for s := range nSlots {
			slotFlags[s] = r.u8() & (gusseterr.SlotIsError | gusseterr.SlotInitMayNilParam | gusseterr.SlotInitWritable)
		}

		nTuples := 1 + r.intN(4)
		tuples := make([]gusseterr.TupleMeta, nTuples)
		for ti := range nTuples {
			tf := r.u8() & (gusseterr.TupleErrBlanked | gusseterr.TupleIORead)
			es := uint32(r.intN(nSlots))
			if tf&gusseterr.TupleErrBlanked != 0 {
				es = gusseterr.NoneU32
			}
			tuples[ti] = gusseterr.TupleMeta{
				ErrSlot:    es,
				CallSiteID: uint32(1000*(fi+1) + ti),
				Flags:      tf,
			}
		}

		nb := 1 + r.intN(12)
		if largeMode && nb < 10 {
			nb = 10 + (nb % 6)
		}
		// Allow occasional bodyless external functions in non-large mode.
		if !largeMode && r.u8()%11 == 0 {
			nb = 0
		}

		blocks := make([]gusseterr.BlockIR, nb)
		siteSeq := uint32(10_000 * (fi + 1))

		for bi := range nb {
			var phis []gusseterr.PhiIR
			if bi > 0 {
				nPhis := r.intN(3)
				for range nPhis {
					arity := 1 + r.intN(3)
					incoming := make([]gusseterr.PhiEdge, arity)
					for k := range arity {
						var pred uint32
						if k == 0 {
							pred = uint32(r.intN(bi))
						} else {
							pred = uint32(r.intN(nb))
						}
						incoming[k] = gusseterr.PhiEdge{
							PredBB:  pred,
							SrcSlot: uint32(r.intN(nSlots)),
						}
					}
					phis = append(phis, gusseterr.PhiIR{
						DstSlot:  uint32(r.intN(nSlots)),
						Incoming: incoming,
					})
				}
			}

			nOps := 1 + r.intN(7)
			if largeMode && nOps < 4 {
				nOps = 4 + (nOps % 4)
			}
			ops := make([]gusseterr.OpIR, 0, nOps)
			for oi := range nOps {
				siteSeq++
				sA := uint32(r.intN(nSlots))
				sB := uint32(r.intN(nSlots))
				kind := uint8(1 + r.intN(11))
				// Inject structured SCC call edges on the first op of block 0 when requested.
				if bi == 0 && oi == 0 && sccMode != 0 {
					kind = gusseterr.OpCallConcretePtr
				}
				switch kind {
				case gusseterr.OpUnhandledErr:
					ops = append(ops, gusseterr.OpIR{Kind: gusseterr.OpUnhandledErr, SiteID: siteSeq})
				case gusseterr.OpBindTuple:
					tid := uint32(r.intN(nTuples))
					nComp := 1 + r.intN(3)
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
				case gusseterr.OpBindErr:
					ops = append(ops, gusseterr.OpIR{Kind: gusseterr.OpBindErr, SiteID: siteSeq, SlotA: sA})
				case gusseterr.OpAssignSlot:
					src := sB
					if r.u8()%4 == 0 {
						src = gusseterr.NoneU32
					}
					ops = append(ops, gusseterr.OpIR{
						Kind:         gusseterr.OpAssignSlot,
						SiteID:       siteSeq,
						SlotA:        sA,
						SlotB:        src,
						NilHint:      r.u8() % 4,
						WritableHint: r.u8() & 1,
					})
				case gusseterr.OpCallConcretePtr:
					var callee uint32
					switch sccMode {
					case 1: // Ring SCC: fi -> (fi+1)%nFuncs
						callee = uint32((fi + 1) % nFuncs)
					case 2: // Pairwise 2-cycles
						callee = uint32((fi ^ 1) % nFuncs)
					case 3: // Self-loops and forward/backward chains
						if oi%2 == 0 {
							callee = uint32(fi)
						} else {
							callee = uint32((fi + nFuncs - 1) % nFuncs)
						}
					default:
						callee = uint32(r.intN(nFuncs))
					}
					ops = append(ops, gusseterr.OpIR{
						Kind:   gusseterr.OpCallConcretePtr,
						SiteID: siteSeq,
						SlotA:  sA,
						SlotB:  callee,
					})
				case gusseterr.OpObserveErr:
					ops = append(ops, gusseterr.OpIR{Kind: gusseterr.OpObserveErr, SiteID: siteSeq, SlotA: sA})
				case gusseterr.OpUseCompanion:
					ops = append(ops, gusseterr.OpIR{Kind: gusseterr.OpUseCompanion, SiteID: siteSeq, SlotA: sA})
				case gusseterr.OpShadowErr:
					ops = append(ops, gusseterr.OpIR{Kind: gusseterr.OpShadowErr, SiteID: siteSeq, SlotA: sA, SlotB: sB})
				case gusseterr.OpBoxConcreteErr:
					ops = append(ops, gusseterr.OpIR{Kind: gusseterr.OpBoxConcreteErr, SiteID: siteSeq, SlotA: sA})
				case gusseterr.OpMarkWritable:
					ops = append(ops, gusseterr.OpIR{Kind: gusseterr.OpMarkWritable, SiteID: siteSeq, SlotA: sA})
				case gusseterr.OpUnhandledClose:
					ops = append(ops, gusseterr.OpIR{
						Kind:    gusseterr.OpUnhandledClose,
						SiteID:  siteSeq,
						SlotA:   sA,
						IsDefer: r.u8()&1 != 0,
					})
				}
			}

			siteSeq++
			var term gusseterr.Terminator
			switch r.u8() % 4 {
			case 0:
				term = gusseterr.Terminator{
					Kind:   gusseterr.TermJump,
					Target: uint32(r.intN(nb)),
				}
			case 1:
				condKind := r.u8() % 4
				condSlot := uint32(r.intN(nSlots))
				if condKind == gusseterr.CondOpaque {
					condSlot = gusseterr.NoneU32
				}
				term = gusseterr.Terminator{
					Kind:     gusseterr.TermCond,
					Target:   uint32(r.intN(nb)),
					FalseBB:  uint32(r.intN(nb)),
					CondKind: condKind,
					CondSlot: condSlot,
				}
			case 2:
				retSlot := uint32(r.intN(nSlots))
				if r.u8()%3 == 0 {
					retSlot = gusseterr.NoneU32
				}
				term = gusseterr.Terminator{
					Kind:     gusseterr.TermReturn,
					SiteID:   siteSeq,
					RetSlot:  retSlot,
					RetFlags: r.u8() & (gusseterr.RetLiteralNilErr | gusseterr.RetConcreteLiteralNil),
				}
			default:
				term = gusseterr.Terminator{Kind: gusseterr.TermStop}
			}

			blocks[bi] = gusseterr.BlockIR{
				Phis: phis,
				Ops:  ops,
				Term: term,
			}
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

// FuzzDifferentialStructuredIR builds structured multi-function CFG/SSA/SCC packages from fuzzer
// bytes—including >4096-byte frames that exercise Gusset's CallBuffer path—and verifies exact
// differential parity (response bytes and error sentinels) between the Rust engine and the
// pure-Go reference oracle.
func FuzzDifferentialStructuredIR(f *testing.F) {
	ctx := context.Background()
	f.Add([]byte(nil))
	f.Add([]byte{0x01, 0x00, 0x03, 0x04, 0x02, 0x05, 0x01, 0x02})
	f.Add([]byte{0x04, 0x01, 0x07, 0x03, 0x05, 0x02, 0x06, 0x04, 0x08, 0x09, 0x0a, 0x0b})
	f.Add([]byte{0x08, 0x02, 0x05, 0x06, 0x01, 0x04, 0x07, 0x03, 0x09, 0x02, 0x0b, 0x01})
	f.Add([]byte{0x0c, 0x03, 0x03, 0x07, 0x04, 0x05, 0x08, 0x06, 0x02, 0x09, 0x0a, 0x04})
	// Large-mode seeds (high bit set) that encode to >4096 bytes, exercising CallBuffer.
	largeSeedA := make([]byte, 128)
	largeSeedA[0] = 0x80 | 40
	largeSeedA[1] = 1 // ring SCC
	for i := 2; i < len(largeSeedA); i++ {
		largeSeedA[i] = byte(i*37 + 11)
	}
	f.Add(largeSeedA)

	largeSeedB := make([]byte, 128)
	largeSeedB[0] = 0x80 | 48
	largeSeedB[1] = 2 // pairwise SCCs
	for i := 2; i < len(largeSeedB); i++ {
		largeSeedB[i] = byte(i*53 + 7)
	}
	f.Add(largeSeedB)

	if err := gusseterr.Check(ctx); err != nil {
		f.Fatal(err)
	}
	opens := gusseterr.Opens()

	f.Fuzz(func(t *testing.T, data []byte) {
		pkg := buildStructuredPackageFromBytes(data)
		req, encErr := gusseterr.EncodePackage(pkg)
		if encErr != nil {
			t.Fatalf("structured IR builder produced unencodable package: %v", encErr)
		}
		want, oracleErr := gusseterr.SolveFrameOracle(ctx, req)
		got, err := gusseterr.SolveFrame(ctx, req)
		if gusseterr.Opens() != opens {
			t.Fatalf("shared handle was retired (engine panic?) on structured frame (%d bytes)", len(req))
		}
		assertErrorParity(t, fmt.Sprintf("structured frame (%d bytes)", len(req)), err, oracleErr)
		if err == nil {
			if !bytes.Equal(got, want) {
				gotRes, _ := gusseterr.DecodeResult(got)
				wantRes, _ := gusseterr.DecodeResult(want)
				t.Fatalf("structured differential mismatch (frame=%d bytes):\nRust Gusset: %+v\nGo Oracle:   %+v",
					len(req), gotRes, wantRes)
			}
			if _, decErr := gusseterr.DecodeResult(got); decErr != nil {
				t.Fatalf("DecodeResult failed on valid structured response (%d bytes): %v", len(got), decErr)
			}
		}
	})
}

func TestStructuredIRBuilderCoversCallBufferAndParity(t *testing.T) {
	ctx := context.Background()
	if err := gusseterr.Check(ctx); err != nil {
		t.Fatal(err)
	}
	opens := gusseterr.Opens()

	seed := make([]byte, 128)
	seed[0] = 0x80 | 40
	seed[1] = 1
	for i := 2; i < len(seed); i++ {
		seed[i] = byte(i*37 + 11)
	}
	pkg := buildStructuredPackageFromBytes(seed)
	req, err := gusseterr.EncodePackage(pkg)
	if err != nil {
		t.Fatalf("EncodePackage: %v", err)
	}
	if len(req) <= 4096 {
		t.Fatalf("expected large structured seed to exceed 4096-byte CallBuffer threshold, got %d bytes", len(req))
	}
	want, oracleErr := gusseterr.SolveFrameOracle(ctx, req)
	got, err := gusseterr.SolveFrame(ctx, req)
	if gusseterr.Opens() != opens {
		t.Fatal("shared handle was retired on structured CallBuffer frame")
	}
	assertErrorParity(t, "structured CallBuffer seed", err, oracleErr)
	if err == nil && !bytes.Equal(got, want) {
		t.Fatalf("engines disagree on structured CallBuffer seed (%d bytes)", len(req))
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
		assertErrorParity(t, fmt.Sprintf("frame %d (%x)", i, frame), err, oErr)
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
		assertErrorParity(t, name, err, oErr)
		if gusseterr.Opens() != opens {
			t.Fatalf("%s: shared handle was retired", name)
		}
	}
}
