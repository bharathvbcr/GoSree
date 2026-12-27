package ownership_test

import (
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

func TestRangeOverFuncSoundness(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"p/p.go": `package p // want "SAFE003"

import (
	"bytes"
	"iter"
	"maps"
	"slices"
	"strings"
)

type Node struct{ Val int }

var savedYield func(int) bool // want "SAFE006"

// Repro 1: ordinary *ast.FuncLit callback inside a plain slice for-range loop must report SAFE004.
func CallbackInsidePlainRange(ch chan *Node, xs []int, register func(func(int) bool)) { // want CallbackInsidePlainRange:"ownership summary"
	n := &Node{Val: 1}
	for _, x := range xs {
		register(func(v int) bool {
			return n.Val == v+x
		})
	}
	ch <- n // want "SAFE004"
}

// Repro 2: unknown dynamic iter.Seq parameter must fail closed and report SAFE004.
func UnknownDynamicSeq(ch chan *Node, seq iter.Seq[int]) { // want UnknownDynamicSeq:"ownership summary"
	n := &Node{Val: 1}
	sum := 0
	for v := range seq {
		sum += v + n.Val
	}
	n.Val = sum
	ch <- n // want "SAFE004"
}

// Local iterator that spawns yield on a goroutine must not take the synchronous fast path.
func spawningIter(yield func(int) bool) {
	go yield(1)
}

func SpawningLocalIter(ch chan *Node) { // want SpawningLocalIter:"ownership summary"
	n := &Node{Val: 1}
	it := spawningIter
	for v := range it {
		_ = v + n.Val
	}
	ch <- n // want "SAFE003"
}

// Local iterator that retains yield in a global must not take the synchronous fast path.
func retainingIter(yield func(int) bool) {
	savedYield = yield
	yield(1)
}

func RetainingLocalIter(ch chan *Node) { // want RetainingLocalIter:"ownership summary"
	n := &Node{Val: 1}
	it := retainingIter
	for v := range it {
		_ = v + n.Val
	}
	ch <- n // want "SAFE004"
}

// Verified synchronous non-escaping local iterator produces zero false positives.
func syncLocalIter(yield func(int) bool) {
	for i := range 3 {
		if !yield(i) {
			return
		}
	}
}

func VerifiedLocalIterNoFP(ch chan *Node, cond bool) { // want VerifiedLocalIterNoFP:"ownership summary"
	n := &Node{Val: 1}
	sum := 0
	var it iter.Seq[int]
	if cond {
		it = syncLocalIter
	} else {
		it = func(yield func(int) bool) {
			yield(42)
		}
	}
	for v := range it {
		sum += v + n.Val
	}
	n.Val = sum
	ch <- n
}

// Verified stdlib iterators from slices, maps, strings, and bytes produce zero false positives.
func StdlibIteratorsNoFP(ch chan *Node, xs []int, m map[string]int, s string, b []byte) { // want StdlibIteratorsNoFP:"ownership summary"
	n := &Node{Val: 1}
	sum := 0
	for i, v := range slices.All(xs) {
		sum += i + v + n.Val
	}
	for i, v := range slices.Backward(xs) {
		sum += i + v + n.Val
	}
	for v := range slices.Values(xs) {
		sum += v + n.Val
	}
	for chunk := range slices.Chunk(xs, 2) {
		sum += len(chunk) + n.Val
	}
	for k, v := range maps.All(m) {
		sum += len(k) + v + n.Val
	}
	for k := range maps.Keys(m) {
		sum += len(k) + n.Val
	}
	for v := range maps.Values(m) {
		sum += v + n.Val
	}
	for line := range strings.Lines(s) {
		sum += len(line) + n.Val
	}
	for part := range strings.SplitSeq(s, ",") {
		sum += len(part) + n.Val
	}
	for part := range strings.SplitAfterSeq(s, ",") {
		sum += len(part) + n.Val
	}
	for field := range strings.FieldsSeq(s) {
		sum += len(field) + n.Val
	}
	for field := range strings.FieldsFuncSeq(s, func(r rune) bool { return r == ' ' }) {
		sum += len(field) + n.Val
	}
	for line := range bytes.Lines(b) {
		sum += len(line) + n.Val
	}
	for part := range bytes.SplitSeq(b, []byte(",")) {
		sum += len(part) + n.Val
	}
	for part := range bytes.SplitAfterSeq(b, []byte(",")) {
		sum += len(part) + n.Val
	}
	for field := range bytes.FieldsSeq(b) {
		sum += len(field) + n.Val
	}
	for field := range bytes.FieldsFuncSeq(b, func(r rune) bool { return r == ' ' }) {
		sum += len(field) + n.Val
	}
	n.Val = sum
	ch <- n
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "p")
}
