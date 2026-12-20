package ownership

import (
	"math"
	"slices"
	"testing"

	"golang.org/x/tools/go/ssa"
)

func makeSyntheticCFG(edges [][]int) *ssa.Function {
	n := len(edges)
	fn := &ssa.Function{}
	blocks := make([]*ssa.BasicBlock, n)
	for i := range n {
		blocks[i] = &ssa.BasicBlock{Index: i}
	}
	for i, succs := range edges {
		for _, s := range succs {
			blocks[i].Succs = append(blocks[i].Succs, blocks[s])
		}
	}
	fn.Blocks = blocks
	return fn
}

func TestCFGReachMatchesReachableBlockMask(t *testing.T) {
	cases := []struct {
		name  string
		edges [][]int
	}{
		{
			name: "diamond_dag",
			edges: [][]int{
				{1, 2}, // 0 -> 1, 2
				{3},    // 1 -> 3
				{3},    // 2 -> 3
				{4, 5}, // 3 -> 4, 5
				{6},    // 4 -> 6
				{6},    // 5 -> 6
				{},     // 6
			},
		},
		{
			name: "nested_loops_and_unreachable_recover",
			edges: [][]int{
				{1},    // 0 -> 1 (outer header)
				{2, 5}, // 1 -> 2 (inner header), 5 (exit)
				{3, 4}, // 2 -> 3 (inner body), 4 (outer latch)
				{2},    // 3 -> 2 (inner back-edge)
				{1},    // 4 -> 1 (outer back-edge)
				{},     // 5 (exit)
				{7},    // 6 (unreachable/recover) -> 7
				{6},    // 7 -> 6 (unreachable cycle)
			},
		},
		{
			name: "wide_multiword_dag",
			edges: func() [][]int {
				// >64 blocks to exercise multi-word bitset rows.
				const n = 75
				e := make([][]int, n)
				for i := range n - 1 {
					e[i] = []int{i + 1}
					if i+3 < n {
						e[i] = append(e[i], i+3)
					}
				}
				e[70] = append(e[70], 10) // back-edge across word boundary
				return e
			}(),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fn := makeSyntheticCFG(tc.edges)
			reach := buildCFGReach(fn)
			if reach == nil {
				t.Fatal("buildCFGReach returned nil")
			}
			for _, from := range fn.Blocks {
				mask := reachableBlockMask(fn, from.Succs)
				for _, to := range fn.Blocks {
					got := reach.reaches(from, to)
					want := blockInMask(mask, to)
					if got != want {
						t.Fatalf("reaches(%d, %d) = %v, want %v", from.Index, to.Index, got, want)
					}
				}
			}
		})
	}
}

func TestUseAfterScratchWraparound(t *testing.T) {
	sc := &useAfterScratch{}
	b0 := &ssa.BasicBlock{Index: 0}
	b1 := &ssa.BasicBlock{Index: 1}
	var fb map[*ssa.BasicBlock]uint8

	sc.reset(2)
	// Force cur near uint32 wraparound.
	sc.cur = math.MaxUint32 - 1

	// Generation MaxUint32: mark b0 (unsynced) and b1 (synced).
	sc.reset(2)
	if sc.cur != math.MaxUint32 {
		t.Fatalf("expected cur == MaxUint32, got %d", sc.cur)
	}
	if !sc.markVisited(b0, false, &fb) {
		t.Fatal("expected first visit of b0 unsynced to return true")
	}
	if sc.markVisited(b0, false, &fb) {
		t.Fatal("expected duplicate visit of b0 unsynced to return false")
	}
	if !sc.markVisited(b0, true, &fb) {
		t.Fatal("expected first visit of b0 synced to return true")
	}
	if !sc.markVisited(b1, true, &fb) {
		t.Fatal("expected first visit of b1 synced to return true")
	}

	// Next reset wraps cur from MaxUint32 -> 0 -> clears gen -> cur = 1.
	sc.reset(2)
	if sc.cur != 1 {
		t.Fatalf("expected cur == 1 after wraparound, got %d", sc.cur)
	}
	// Previously marked blocks must be fresh after wraparound reset.
	if !sc.markVisited(b0, false, &fb) {
		t.Fatal("b0 unsynced should be unvisited after wraparound")
	}
	if !sc.markVisited(b1, true, &fb) {
		t.Fatal("b1 synced should be unvisited after wraparound")
	}
	if sc.markVisited(b0, false, &fb) {
		t.Fatal("b0 unsynced duplicate visit after wraparound should return false")
	}
}

func TestSummaryReaderListDeterministicOrder(t *testing.T) {
	f0 := &ssa.Function{}
	f1 := &ssa.Function{}
	f2 := &ssa.Function{}
	f3 := &ssa.Function{}
	target := &ssa.Function{}

	st := &state{
		sums: map[*ssa.Function]*summary{
			target: {},
		},
		sumFnIdx: map[*ssa.Function]int{
			f0: 0,
			f1: 1,
			f2: 2,
			f3: 3,
		},
		sumReaders: map[*ssa.Function]*readerList{},
	}

	// Register readers out of fns order and with duplicates.
	for _, r := range []*ssa.Function{f3, f1, f3, f0, f2, f1} {
		st.sumFor = r
		st.summaryRead(target)
	}

	rl := st.sumReaders[target]
	if rl == nil {
		t.Fatal("expected readerList for target")
	}
	if !rl.sorted {
		slices.SortFunc(rl.entries, func(a, b readerEntry) int { return a.idx - b.idx })
		rl.sorted = true
	}

	want := []*ssa.Function{f0, f1, f2, f3}
	if len(rl.entries) != len(want) {
		t.Fatalf("got %d readers, want %d", len(rl.entries), len(want))
	}
	for i, w := range want {
		if rl.entries[i].fn != w || rl.entries[i].idx != i {
			t.Fatalf("entry[%d] = (%p, %d), want (%p, %d)", i, rl.entries[i].fn, rl.entries[i].idx, w, i)
		}
	}
}
