//go:build unix && cgo

package gusseterr

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/bharathvbcr/gusset"
)

func TestShardLayoutBounds(t *testing.T) {
	for _, procs := range []int{-4, 0, 1, 2, 3, 4, 7, 8, 16, 17, 32, 64, 1024, 2048} {
		shards, base, extra := shardLayout(procs)
		wantTotal := max(1, min(procs, gusset.MaxPoolSize))
		if shards < 1 || shards > maxShards {
			t.Fatalf("procs=%d: shards=%d out of [1, %d]", procs, shards, maxShards)
		}
		total := 0
		for i := range shards {
			ps := base
			if i < extra {
				ps++
			}
			if ps < 1 {
				t.Fatalf("procs=%d: shard %d has poolSize=%d < 1", procs, i, ps)
			}
			total += ps
		}
		if total != wantTotal {
			t.Fatalf("procs=%d: total workers=%d, want %d (shards=%d base=%d extra=%d)",
				procs, total, wantTotal, shards, base, extra)
		}
	}
}

func TestSolveZeroCopyParityAndAllocs(t *testing.T) {
	ctx := context.Background()
	rng := rand.New(rand.NewPCG(42, 99))

	// Build both an inline (<=4 KiB) and a zero-copy (>4 KiB) package.
	small := makeBenchPackage(rng, 4, 6)
	large := makeBenchPackage(rng, 60, 18)

	smallSize, err := packageWireSize(small, MaxFrameBytes)
	if err != nil {
		t.Fatalf("packageWireSize(small): %v", err)
	}
	if smallSize > maxInlineFrame {
		t.Fatalf("expected small package <= %d B, got %d B", maxInlineFrame, smallSize)
	}

	largeSize, err := packageWireSize(large, MaxFrameBytes)
	if err != nil {
		t.Fatalf("packageWireSize(large): %v", err)
	}
	if largeSize <= maxInlineFrame {
		t.Fatalf("expected large package > %d B, got %d B", maxInlineFrame, largeSize)
	}

	for _, tc := range []struct {
		name string
		pkg  []FuncIR
	}{
		{"inline", small},
		{"zero_copy", large},
	} {
		got, err := Solve(ctx, tc.pkg)
		if err != nil {
			t.Fatalf("%s Solve: %v", tc.name, err)
		}
		want, err := SolveOracle(ctx, tc.pkg)
		if err != nil {
			t.Fatalf("%s SolveOracle: %v", tc.name, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s parity mismatch:\ngot:  %+v\nwant: %+v", tc.name, got, want)
		}
	}

	// Verify Solve on a >4 KiB package avoids allocating the full request frame on the Go heap.
	// Warm up shards first.
	if _, err := Solve(ctx, large); err != nil {
		t.Fatalf("warmup Solve: %v", err)
	}
	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := Solve(ctx, large); err != nil {
				b.Fatalf("Solve: %v", err)
			}
		}
	})
	// A full-frame copy would allocate at least largeSize bytes per op in Go heap.
	// Zero-copy should only allocate PackageResult slices + tiny Gusset control structs.
	if res.AllocedBytesPerOp() >= int64(largeSize) {
		t.Fatalf("zero-copy Solve allocated %d B/op for a %d B frame (expected < %d B/op)",
			res.AllocedBytesPerOp(), largeSize, largeSize)
	}
}

func TestPerShardPanicRetirementAndRecovery(t *testing.T) {
	ctx := context.Background()
	if err := Check(ctx); err != nil {
		t.Fatalf("Check: %v", err)
	}
	tbl := shardTable.Load()
	if tbl == nil || len(*tbl) == 0 {
		t.Fatalf("expected initialized shard table")
	}
	shards := *tbl
	opensBefore := Opens()

	// Record handles of all other shards before poisoning shard 0.
	otherHandles := make([]*gusset.Handle, len(shards))
	for i := 1; i < len(shards); i++ {
		otherHandles[i] = shards[i].handle.Load()
		if otherHandles[i] == nil {
			t.Fatalf("shard %d handle unexpectedly nil", i)
		}
	}

	// Poison shard 0 directly via opcodeSelfTestPanic and retire only shard 0.
	h0 := shards[0].handle.Load()
	if h0 == nil {
		t.Fatalf("shard 0 handle unexpectedly nil")
	}
	pctx := gusset.ContextWithOpcode(ctx, opcodeSelfTestPanic)
	if _, err := h0.Call(pctx, nil); !errors.Is(err, gusset.ErrPanic) {
		t.Fatalf("expected ErrPanic from opcodeSelfTestPanic, got %v", err)
	}
	shards[0].retire(h0)

	// Other shards must remain completely untouched.
	for i := 1; i < len(shards); i++ {
		if got := shards[i].handle.Load(); got != otherHandles[i] {
			t.Fatalf("shard %d handle changed when only shard 0 was retired", i)
		}
	}

	// Subsequent solves across all shards must succeed and reopen only shard 0.
	pkg := makeBenchPackage(rand.New(rand.NewPCG(7, 8)), 50, 16)
	for i := range len(shards) * 3 {
		if _, err := Solve(ctx, pkg); err != nil {
			t.Fatalf("Solve %d after shard 0 retirement failed: %v", i, err)
		}
	}
	if got := Opens(); got != opensBefore+1 {
		t.Fatalf("Opens() = %d, want %d (only shard 0 should have reopened)", got, opensBefore+1)
	}
	for i := 1; i < len(shards); i++ {
		if got := shards[i].handle.Load(); got != otherHandles[i] {
			t.Fatalf("shard %d handle unexpectedly replaced after recovery", i)
		}
	}
}

func TestConcurrentCloseWhileSolving(t *testing.T) {
	if os.Getenv("GOSREE_TEST_CONCURRENT_CLOSE") != "1" {
		exe, err := os.Executable()
		if err != nil {
			t.Fatalf("os.Executable: %v", err)
		}
		cmd := exec.Command(exe, "-test.run=^TestConcurrentCloseWhileSolving$", "-test.v")
		cmd.Env = append(os.Environ(), "GOSREE_TEST_CONCURRENT_CLOSE=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("subprocess TestConcurrentCloseWhileSolving failed: %v\n%s", err, out)
		}
		return
	}

	ctx := context.Background()
	pkg := makeBenchPackage(rand.New(rand.NewPCG(11, 22)), 50, 16)
	frame, err := EncodePackage(pkg)
	if err != nil {
		t.Fatalf("EncodePackage: %v", err)
	}
	if len(frame) <= maxInlineFrame {
		t.Fatalf("expected >%d B frame, got %d", maxInlineFrame, len(frame))
	}
	if _, err := Solve(ctx, pkg); err != nil {
		t.Fatalf("warmup Solve: %v", err)
	}

	const workers = 16
	var started atomic.Int32
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			started.Add(1)
			for i := range 200 {
				var err error
				if (id+i)%2 == 0 {
					_, err = Solve(ctx, pkg)
				} else {
					_, err = SolveFrame(ctx, frame)
				}
				if err != nil {
					if errors.Is(err, ErrClosed) || errors.Is(err, gusset.ErrClosed) {
						return
					}
					errCh <- fmt.Errorf("worker %d iter %d unexpected error: %w", id, i, err)
					return
				}
			}
		}(w)
	}

	for started.Load() < workers {
		// spin briefly until workers are active
	}
	if err := Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	if _, err := Solve(ctx, pkg); !errors.Is(err, ErrClosed) {
		t.Fatalf("post-Close Solve err = %v, want ErrClosed", err)
	}
	if _, err := SolveFrame(ctx, frame); !errors.Is(err, ErrClosed) {
		t.Fatalf("post-Close SolveFrame err = %v, want ErrClosed", err)
	}
}

func makeBenchPackage(rng *rand.Rand, nFuncs, maxBlocks int) []FuncIR {
	funcs := make([]FuncIR, nFuncs)
	for fi := range nFuncs {
		nSlots := 4 + rng.IntN(8)
		slotFlags := make([]uint8, nSlots)
		for s := range nSlots {
			if s%2 == 0 {
				slotFlags[s] |= SlotIsError
			}
			if rng.IntN(5) == 0 {
				slotFlags[s] |= SlotInitWritable
			}
		}
		var flags uint8
		if rng.IntN(2) == 0 {
			flags |= FuncReturnsError
		}
		if rng.IntN(3) == 0 {
			flags |= FuncReturnsConcreteErrPtr
		}
		if rng.IntN(6) == 0 {
			flags |= FuncExternalMayNil
		}

		nTuples := 1 + rng.IntN(4)
		tuples := make([]TupleMeta, nTuples)
		for ti := range nTuples {
			es := uint32(rng.IntN(nSlots))
			var tf uint8
			if rng.IntN(4) == 0 {
				tf |= TupleErrBlanked
				es = NoneU32
			}
			if rng.IntN(4) == 0 {
				tf |= TupleIORead
			}
			tuples[ti] = TupleMeta{
				ErrSlot:    es,
				CallSiteID: uint32(1000*fi + ti),
				Flags:      tf,
			}
		}

		nb := 2 + rng.IntN(maxBlocks)
		if rng.IntN(8) == 0 {
			nb = 0
		}
		blocks := make([]BlockIR, nb)
		siteSeq := uint32(10_000 * (fi + 1))

		for bi := range nb {
			var phis []PhiIR
			if bi > 0 && rng.IntN(3) == 0 {
				p1 := uint32(rng.IntN(bi))
				p2 := uint32(rng.IntN(nb))
				phis = append(phis, PhiIR{
					DstSlot: uint32(rng.IntN(nSlots)),
					Incoming: []PhiEdge{
						{PredBB: p1, SrcSlot: uint32(rng.IntN(nSlots))},
						{PredBB: p2, SrcSlot: uint32(rng.IntN(nSlots))},
					},
				})
			}

			nOps := 1 + rng.IntN(6)
			ops := make([]OpIR, 0, nOps)
			for range nOps {
				siteSeq++
				sA := uint32(rng.IntN(nSlots))
				sB := uint32(rng.IntN(nSlots))
				switch rng.IntN(11) {
				case 0:
					ops = append(ops, OpIR{Kind: OpUnhandledErr, SiteID: siteSeq})
				case 1:
					tid := uint32(rng.IntN(nTuples))
					es := tuples[tid].ErrSlot
					cSlot := uint32((int(sA) + 1) % nSlots)
					ops = append(ops, OpIR{
						Kind:       OpBindTuple,
						SiteID:     siteSeq,
						TupleID:    tid,
						SlotA:      es,
						Companions: []uint32{cSlot},
					})
				case 2:
					ops = append(ops, OpIR{Kind: OpBindErr, SiteID: siteSeq, SlotA: sA})
				case 3:
					src := sB
					if rng.IntN(3) == 0 {
						src = NoneU32
					}
					ops = append(ops, OpIR{
						Kind:         OpAssignSlot,
						SiteID:       siteSeq,
						SlotA:        sA,
						SlotB:        src,
						NilHint:      uint8(rng.IntN(4)),
						WritableHint: uint8(rng.IntN(2)),
					})
				case 4:
					callee := uint32(rng.IntN(nFuncs))
					ops = append(ops, OpIR{
						Kind:   OpCallConcretePtr,
						SiteID: siteSeq,
						SlotA:  sA,
						SlotB:  callee,
					})
				case 5:
					ops = append(ops, OpIR{Kind: OpObserveErr, SiteID: siteSeq, SlotA: sA})
				case 6:
					ops = append(ops, OpIR{Kind: OpUseCompanion, SiteID: siteSeq, SlotA: sA})
				case 7:
					ops = append(ops, OpIR{Kind: OpShadowErr, SiteID: siteSeq, SlotA: sA, SlotB: sB})
				case 8:
					ops = append(ops, OpIR{Kind: OpBoxConcreteErr, SiteID: siteSeq, SlotA: sA})
				case 9:
					ops = append(ops, OpIR{Kind: OpMarkWritable, SiteID: siteSeq, SlotA: sA})
				case 10:
					ops = append(ops, OpIR{
						Kind:    OpUnhandledClose,
						SiteID:  siteSeq,
						SlotA:   sA,
						IsDefer: rng.IntN(2) == 0,
					})
				}
			}

			siteSeq++
			var term Terminator
			if bi == nb-1 {
				var rf uint8
				if rng.IntN(2) == 0 {
					rf |= RetLiteralNilErr
				}
				if rng.IntN(3) == 0 {
					rf |= RetConcreteLiteralNil
				}
				retSlot := uint32(rng.IntN(nSlots))
				if rng.IntN(4) == 0 {
					retSlot = NoneU32
				}
				term = Terminator{
					Kind:     TermReturn,
					SiteID:   siteSeq,
					RetSlot:  retSlot,
					RetFlags: rf,
				}
			} else {
				switch rng.IntN(4) {
				case 0:
					target := uint32(bi + 1)
					if rng.IntN(5) == 0 {
						target = uint32(rng.IntN(nb))
					}
					term = Terminator{Kind: TermJump, Target: target}
				case 1, 2:
					tBB := uint32(bi + 1)
					fBB := uint32(rng.IntN(nb))
					ck := uint8(rng.IntN(4))
					cs := uint32(rng.IntN(nSlots))
					if ck == CondOpaque && rng.IntN(2) == 0 {
						cs = NoneU32
					}
					term = Terminator{
						Kind:     TermCond,
						Target:   tBB,
						FalseBB:  fBB,
						CondKind: ck,
						CondSlot: cs,
					}
				case 3:
					term = Terminator{Kind: TermStop}
				}
			}
			blocks[bi] = BlockIR{Phis: phis, Ops: ops, Term: term}
		}
		funcs[fi] = FuncIR{
			Flags:     flags,
			SlotFlags: slotFlags,
			Tuples:    tuples,
			Blocks:    blocks,
		}
	}
	return funcs
}

func runWithGoroutines(b *testing.B, g int, fn func() error) {
	b.Helper()
	if g == 1 {
		for b.Loop() {
			if err := fn(); err != nil {
				b.Fatal(err)
			}
		}
		return
	}
	var rem atomic.Int64
	rem.Store(int64(b.N))
	var firstErr atomic.Pointer[error]
	var wg sync.WaitGroup
	wg.Add(g)
	b.ResetTimer()
	for range g {
		go func() {
			defer wg.Done()
			for rem.Add(-1) >= 0 {
				if err := fn(); err != nil {
					firstErr.CompareAndSwap(nil, &err)
					return
				}
			}
		}()
	}
	wg.Wait()
	b.StopTimer()
	if ep := firstErr.Load(); ep != nil {
		b.Fatal(*ep)
	}
}

func BenchmarkParallelContention(b *testing.B) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		nFuncs int
		blocks int
	}{
		{"MediumPkg_50Funcs", 50, 16},
		{"LargePkg_200Funcs", 200, 20},
	} {
		rng := rand.New(rand.NewPCG(42, 99))
		pkg := makeBenchPackage(rng, tc.nFuncs, tc.blocks)
		req, err := EncodePackage(pkg)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := SolveFrame(ctx, req); err != nil {
			b.Fatal(err)
		}

		for _, g := range []int{1, 4, 16, 64} {
			b.Run(fmt.Sprintf("%s/GoOracle/G%d", tc.name, g), func(b *testing.B) {
				b.ReportAllocs()
				b.SetBytes(int64(len(req)))
				runWithGoroutines(b, g, func() error {
					out, err := SolveFrameOracle(ctx, req)
					if err != nil || len(out) == 0 {
						return fmt.Errorf("oracle failed: %v", err)
					}
					return nil
				})
			})
			b.Run(fmt.Sprintf("%s/RustGusset/G%d", tc.name, g), func(b *testing.B) {
				b.ReportAllocs()
				b.SetBytes(int64(len(req)))
				runWithGoroutines(b, g, func() error {
					out, err := SolveFrame(ctx, req)
					if err != nil || len(out) == 0 {
						return fmt.Errorf("gusset failed: %v", err)
					}
					return nil
				})
				b.ReportMetric(float64(RustAllocatedBytes()), "rust-live-B")
			})
			b.Run(fmt.Sprintf("%s/RustGussetSolve/G%d", tc.name, g), func(b *testing.B) {
				b.ReportAllocs()
				b.SetBytes(int64(len(req)))
				runWithGoroutines(b, g, func() error {
					_, err := Solve(ctx, pkg)
					return err
				})
				b.ReportMetric(float64(RustAllocatedBytes()), "rust-live-B")
			})
		}
	}
}
