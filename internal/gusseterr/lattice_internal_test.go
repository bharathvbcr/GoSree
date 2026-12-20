package gusseterr

import (
	"cmp"
	"context"
	"slices"
	"testing"
)

func maxChainHeight[T comparable](elems []T, join func(T, T) T) int {
	n := len(elems)
	memo := make([]int, n)
	for i := range memo {
		memo[i] = -1
	}
	var dfs func(i int) int
	dfs = func(i int) int {
		if memo[i] >= 0 {
			return memo[i]
		}
		best := 0
		for j := range n {
			if i != j && join(elems[i], elems[j]) == elems[j] {
				if cand := 1 + dfs(j); cand > best {
					best = cand
				}
			}
		}
		memo[i] = best
		return best
	}
	height := 0
	for i := range n {
		if h := dfs(i); h > height {
			height = h
		}
	}
	return height
}

func absStateLE(a, b *absState) bool {
	if !a.reachable {
		return true
	}
	if !b.reachable {
		return false
	}
	for i := range a.origin {
		if a.origin[i].join(b.origin[i]) != b.origin[i] {
			return false
		}
		if a.nilv[i].join(b.nilv[i]) != b.nilv[i] {
			return false
		}
		if a.errVar[i].join(b.errVar[i]) != b.errVar[i] {
			return false
		}
		if a.writable[i].join(b.writable[i]) != b.writable[i] {
			return false
		}
		if a.errLink[i].join(b.errLink[i]) != b.errLink[i] {
			return false
		}
	}
	for i := range a.pathWritable {
		if a.pathWritable[i].join(b.pathWritable[i]) != b.pathWritable[i] {
			return false
		}
	}
	return true
}

func absStateEqual(a, b *absState) bool {
	return a.reachable == b.reachable &&
		slices.Equal(a.origin, b.origin) &&
		slices.Equal(a.nilv, b.nilv) &&
		slices.Equal(a.errVar, b.errVar) &&
		slices.Equal(a.writable, b.writable) &&
		slices.Equal(a.errLink, b.errLink) &&
		slices.Equal(a.pathWritable, b.pathWritable)
}

func TestOracleSemilatticeLawsHeightAndMonotonicity(t *testing.T) {
	origins := []originVal{
		{kind: originBot},
		{kind: originSafe},
		{kind: originSingle, tuple: 0},
		{kind: originSingle, tuple: 1},
		{kind: originSingle, tuple: 2},
		{kind: originUncheckedMix},
		{kind: originBlanked},
	}
	for _, a := range origins {
		if (originVal{kind: originBot}).join(a) != a || a.join(originVal{kind: originBot}) != a {
			t.Fatalf("origin Bot identity failed on %+v", a)
		}
		if a.join(a) != a {
			t.Fatalf("origin idempotence failed on %+v", a)
		}
		for _, b := range origins {
			if a.join(b) != b.join(a) {
				t.Fatalf("origin commutativity failed on %+v, %+v", a, b)
			}
			for _, c := range origins {
				if a.join(b).join(c) != a.join(b.join(c)) {
					t.Fatalf("origin associativity failed on %+v, %+v, %+v", a, b, c)
				}
			}
		}
	}
	if (originVal{kind: originSafe}).join(originVal{kind: originSingle, tuple: 0}) != (originVal{kind: originSingle, tuple: 0}) {
		t.Fatalf("Safe join Single(0) must be Single(0)")
	}
	if (originVal{kind: originSingle, tuple: 0}).join(originVal{kind: originSingle, tuple: 1}) != (originVal{kind: originUncheckedMix}) {
		t.Fatalf("Single(0) join Single(1) must be UncheckedMix")
	}
	originH := maxChainHeight(origins, originVal.join)
	if originH != 4 {
		t.Fatalf("origin height = %d, want 4", originH)
	}

	nils := []nilKind{nilBot, nilMustNil, nilNonNilChecked, nilNonNil, nilMayNil}
	nilH := maxChainHeight(nils, nilKind.join)
	if nilH != 3 {
		t.Fatalf("nilKind height = %d, want 3", nilH)
	}

	errVars := []errVarVal{{kind: errVarBot}, {kind: errVarClean}, {kind: errVarUnread}}
	errVarH := maxChainHeight(errVars, errVarVal.join)
	if errVarH != 2 {
		t.Fatalf("errVarVal height = %d, want 2", errVarH)
	}

	writables := []writableKind{writableBot, writableReadOnly, writableWritable}
	writableH := maxChainHeight(writables, writableKind.join)
	if writableH != 2 {
		t.Fatalf("writableKind height = %d, want 2", writableH)
	}

	links := []errLinkVal{
		{kind: errLinkBot},
		{kind: errLinkTuple, tuple: 0},
		{kind: errLinkTuple, tuple: 1},
		{kind: errLinkNone},
	}
	linkH := maxChainHeight(links, errLinkVal.join)
	if linkH != 2 {
		t.Fatalf("errLinkVal height = %d, want 2", linkH)
	}

	if total := originH + nilH + errVarH + writableH + linkH; total != 13 {
		t.Fatalf("total per-slot height = %d, want 13", total)
	}

	dummyFn := &FuncIR{
		SlotFlags: []uint8{SlotIsError, 0},
		Tuples: []TupleMeta{
			{ErrSlot: 0, CallSiteID: 1, Flags: 0},
			{ErrSlot: 0, CallSiteID: 2, Flags: TupleIORead},
			{ErrSlot: 0, CallSiteID: 3, Flags: TupleErrBlanked},
		},
	}

	terms := []Terminator{
		{Kind: TermJump, Target: 0},
		{Kind: TermCond, Target: 0, FalseBB: 1, CondKind: CondIsNil, CondSlot: 0},
		{Kind: TermCond, Target: 0, FalseBB: 1, CondKind: CondNotNil, CondSlot: 0},
		{Kind: TermCond, Target: 0, FalseBB: 1, CondKind: CondGtZero, CondSlot: 1},
		{Kind: TermCond, Target: 0, FalseBB: 1, CondKind: CondOpaque, CondSlot: NoneU32},
		{Kind: TermReturn, SiteID: 1, RetSlot: 0},
		{Kind: TermStop},
	}
	for _, term := range terms {
		blk := &BlockIR{Term: term}
		for _, l1 := range links {
			for _, l2 := range links {
				if l1.join(l2) != l2 {
					continue
				}
				for _, o1 := range origins {
					for _, o2 := range origins {
						if o1.join(o2) != o2 {
							continue
						}
						s1 := absState{
							reachable: true,
							origin:    []originVal{o1, o1},
							nilv:      []nilKind{nilBot, nilBot},
							errVar:    []errVarVal{{kind: errVarBot}, {kind: errVarBot}},
							writable:  []writableKind{writableBot, writableBot},
							errLink:   []errLinkVal{l1, l1},
						}
						s2 := absState{
							reachable: true,
							origin:    []originVal{o2, o2},
							nilv:      []nilKind{nilMayNil, nilMayNil},
							errVar:    []errVarVal{{kind: errVarUnread}, {kind: errVarUnread}},
							writable:  []writableKind{writableWritable, writableWritable},
							errLink:   []errLinkVal{l2, l2},
						}
						e1 := outgoingEdgesOracle(blk, &s1, dummyFn)
						e2 := outgoingEdgesOracle(blk, &s2, dummyFn)
						if len(e1) != len(e2) {
							t.Fatalf("edge count mismatch for term %+v", term)
						}
						for k := range e1 {
							if !absStateLE(&e1[k].state, &e2[k].state) {
								t.Fatalf("outgoingEdgesOracle non-monotone on term %+v edge %d link %+v<=%+v origin %+v<=%+v",
									term, k, l1, l2, o1, o2)
							}
						}
					}
				}
			}
		}
	}
}

type testXorShift64 struct{ state uint64 }

func (r *testXorShift64) next() uint64 {
	x := r.state
	x ^= x << 13
	x ^= x >> 7
	x ^= x << 17
	r.state = x
	return x
}

func (r *testXorShift64) intn(n int) int {
	return int(r.next() % uint64(n))
}

func genRandomCyclicCFGOracle(rng *testXorShift64) FuncIR {
	nSlots := 3 + rng.intn(4)
	nTuples := 2 + rng.intn(3)
	nBlocks := 4 + rng.intn(6)

	slotFlags := make([]uint8, nSlots)
	slotFlags[0] = SlotIsError
	if rng.intn(2) == 0 {
		slotFlags[1] = SlotIsError
	}
	if rng.intn(2) == 0 {
		slotFlags[2] = SlotInitWritable
	}

	tuples := make([]TupleMeta, nTuples)
	for i := range nTuples {
		var flags uint8
		switch rng.intn(4) {
		case 0:
			flags = TupleErrBlanked
		case 1:
			flags = TupleIORead
		}
		tuples[i] = TupleMeta{
			ErrSlot:    uint32(i % 2),
			CallSiteID: uint32(100 + i),
			Flags:      flags,
		}
	}

	terms := make([]Terminator, nBlocks)
	preds := make([][]uint32, nBlocks)
	for bb := range nBlocks {
		if bb+1 == nBlocks {
			switch rng.intn(3) {
			case 0:
				terms[bb] = Terminator{Kind: TermStop}
			case 1:
				var rf uint8
				if rng.intn(2) == 0 {
					rf = RetLiteralNilErr
				}
				terms[bb] = Terminator{Kind: TermReturn, SiteID: uint32(900 + bb), RetSlot: uint32(rng.intn(nSlots)), RetFlags: rf}
			default:
				terms[bb] = Terminator{Kind: TermReturn, SiteID: uint32(900 + bb), RetSlot: NoneU32, RetFlags: RetConcreteLiteralNil}
			}
		} else if rng.intn(4) == 0 {
			target := uint32(rng.intn(nBlocks))
			preds[target] = append(preds[target], uint32(bb))
			terms[bb] = Terminator{Kind: TermJump, Target: target}
		} else {
			tbb := uint32(rng.intn(nBlocks))
			fbb := uint32(rng.intn(nBlocks))
			preds[tbb] = append(preds[tbb], uint32(bb))
			if fbb != tbb {
				preds[fbb] = append(preds[fbb], uint32(bb))
			}
			var ck uint8
			switch rng.intn(4) {
			case 0:
				ck = CondIsNil
			case 1:
				ck = CondNotNil
			case 2:
				ck = CondGtZero
			default:
				ck = CondOpaque
			}
			cs := NoneU32
			if ck != CondOpaque {
				cs = uint32(rng.intn(nSlots))
			}
			terms[bb] = Terminator{Kind: TermCond, Target: tbb, FalseBB: fbb, CondKind: ck, CondSlot: cs}
		}
	}

	blocks := make([]BlockIR, nBlocks)
	siteID := uint32(1)
	for bb := range nBlocks {
		var phis []PhiIR
		if bb > 0 && len(preds[bb]) >= 2 && rng.intn(2) == 0 {
			inc := make([]PhiEdge, len(preds[bb]))
			for i, p := range preds[bb] {
				inc[i] = PhiEdge{PredBB: p, SrcSlot: uint32(rng.intn(nSlots))}
			}
			phis = append(phis, PhiIR{DstSlot: uint32(rng.intn(nSlots)), Incoming: inc})
		}
		nOps := 1 + rng.intn(4)
		ops := make([]OpIR, nOps)
		for i := range nOps {
			siteID++
			switch rng.intn(10) {
			case 0:
				es := uint32(rng.intn(nSlots))
				if rng.intn(4) == 0 {
					es = NoneU32
				}
				ops[i] = OpIR{Kind: OpBindTuple, SiteID: siteID, TupleID: uint32(rng.intn(nTuples)), SlotA: es, Companions: []uint32{uint32(rng.intn(nSlots))}}
			case 1:
				ops[i] = OpIR{Kind: OpBindErr, SiteID: siteID, SlotA: uint32(rng.intn(nSlots))}
			case 2:
				src := uint32(rng.intn(nSlots))
				if rng.intn(2) == 0 {
					src = NoneU32
				}
				nh := uint8(rng.intn(4))
				ops[i] = OpIR{Kind: OpAssignSlot, SiteID: siteID, SlotA: uint32(rng.intn(nSlots)), SlotB: src, NilHint: nh, WritableHint: uint8(rng.intn(2))}
			case 3:
				ops[i] = OpIR{Kind: OpObserveErr, SiteID: siteID, SlotA: uint32(rng.intn(nSlots))}
			case 4:
				ops[i] = OpIR{Kind: OpUseCompanion, SiteID: siteID, SlotA: uint32(rng.intn(nSlots))}
			case 5:
				ops[i] = OpIR{Kind: OpBoxConcreteErr, SiteID: siteID, SlotA: uint32(rng.intn(nSlots))}
			case 6:
				ops[i] = OpIR{Kind: OpMarkWritable, SiteID: siteID, SlotA: uint32(rng.intn(nSlots)), PathID: NoneU32}
			case 7:
				ops[i] = OpIR{
					Kind:              OpUnhandledClose,
					SiteID:            siteID,
					SlotA:             uint32(rng.intn(nSlots)),
					IsDefer:           rng.intn(2) == 0,
					PathID:            NoneU32,
					DeferScopeFuncIdx: NoneU32,
					DeferScopeSlot:    NoneU32,
				}
			case 8:
				ops[i] = OpIR{Kind: OpShadowErr, SiteID: siteID, SlotA: uint32(rng.intn(nSlots)), SlotB: uint32(rng.intn(nSlots))}
			default:
				ops[i] = OpIR{Kind: OpUnhandledErr, SiteID: siteID}
			}
		}
		blocks[bb] = BlockIR{Phis: phis, Ops: ops, Term: terms[bb]}
	}

	return FuncIR{
		Flags:     FuncReturnsError | FuncReturnsConcreteErrPtr,
		SlotFlags: slotFlags,
		Tuples:    tuples,
		Blocks:    blocks,
	}
}

func sortDedupFindings(fds []Finding) []Finding {
	out := slices.Clone(fds)
	slices.SortFunc(out, func(a, b Finding) int {
		if c := cmp.Compare(a.FuncIdx, b.FuncIdx); c != 0 {
			return c
		}
		if c := cmp.Compare(a.SiteID, b.SiteID); c != 0 {
			return c
		}
		if c := cmp.Compare(a.RuleCode, b.RuleCode); c != 0 {
			return c
		}
		return cmp.Compare(a.SubKind, b.SubKind)
	})
	return slices.Compact(out)
}

func TestOracleRandomizedCyclicCFGsWorklistOrderInvariant(t *testing.T) {
	ctx := context.Background()
	rng := &testXorShift64{state: 0x9E3779B97F4A7C15}
	type sched struct {
		name  string
		order worklistOrder
		seed  uint64
	}
	schedules := []sched{
		{"LIFO", worklistLIFO, 0},
		{"Shuffled(1)", worklistShuffled, 1},
		{"Shuffled(42)", worklistShuffled, 42},
		{"Shuffled(0xDEADBEEF)", worklistShuffled, 0xDEADBEEF},
	}

	for caseIdx := range 100 {
		fn := genRandomCyclicCFGOracle(rng)
		base, err := solveFuncOracleWithOrder(ctx, 0, &fn, nil, true, worklistFIFO, 0)
		if err != nil {
			t.Fatalf("case %d FIFO failed: %v", caseIdx, err)
		}
		baseFds := sortDedupFindings(base.findings)

		for _, sc := range schedules {
			got, err := solveFuncOracleWithOrder(ctx, 0, &fn, nil, true, sc.order, sc.seed)
			if err != nil {
				t.Fatalf("case %d %s failed: %v", caseIdx, sc.name, err)
			}
			if base.mayNil != got.mayNil {
				t.Fatalf("case %d %s mayNil diverged: %v vs %v", caseIdx, sc.name, base.mayNil, got.mayNil)
			}
			if !slices.Equal(baseFds, sortDedupFindings(got.findings)) {
				t.Fatalf("case %d %s findings diverged: %+v vs %+v", caseIdx, sc.name, baseFds, sortDedupFindings(got.findings))
			}
			for bb := range base.inStates {
				if !absStateEqual(&base.inStates[bb], &got.inStates[bb]) {
					t.Fatalf("case %d %s inStates[%d] diverged", caseIdx, sc.name, bb)
				}
				if !absStateEqual(&base.endStates[bb], &got.endStates[bb]) {
					t.Fatalf("case %d %s endStates[%d] diverged", caseIdx, sc.name, bb)
				}
				for e := range base.outEdges[bb] {
					if !absStateEqual(&base.outEdges[bb][e].state, &got.outEdges[bb][e].state) {
						t.Fatalf("case %d %s outEdges[%d][%d] diverged", caseIdx, sc.name, bb, e)
					}
				}
			}
		}
	}
}
