package borrow_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/borrow"
)

func TestRangeOverFuncBorrowSoundness(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"p/p.go": `package p

import (
	"bytes"
	"iter"
	"maps"
	"slices"
	"strings"
)

// Repro 3a: borrow-capturing yield closure passed to unknown dynamic iter.Seq must report BORROW001.
func BorrowEscapeUnknownDynamicSeq(seq iter.Seq[int]) {
	x := 1
	b := &x //gosree:mub
	for v := range seq { // want "BORROW001"
		*b += v
	}
}

// Repro 3b: static iterator that spawns go yield(1) must report BORROW001.
func spawningSeq(yield func(int) bool) {
	go yield(1)
}

func BorrowEscapeStaticSpawningSeq() {
	x := 1
	b := &x //gosree:mub
	for v := range spawningSeq { // want "BORROW001"
		*b += v
	}
}

// Static iterator that spawns yield inside a closure must also report BORROW001.
func spawningClosureSeq(yield func(int) bool) {
	go func() {
		yield(1)
	}()
}

func BorrowEscapeStaticSpawningClosureSeq() {
	x := 1
	b := &x //gosree:mub
	for v := range spawningClosureSeq { // want "BORROW001"
		*b += v
	}
}

// Repro 4: ranging over a local mutating closure while a borrow of the mutated variable is active must report BORROW003.
func MutatingRangeOverFuncConflict() {
	x := 1
	mutIter := func(yield func(int) bool) {
		x = 2
		yield(1)
	}
	b := &x //gosree:mub
	for v := range mutIter { // want "BORROW003"
		_ = v
	}
	_ = *b
}

func MutatingRangeOverFuncRobConflict() {
	x := 1
	mutIter := func(yield func(int) bool) {
		x = 2
		yield(1)
	}
	r := &x //gosree:rob
	for v := range mutIter { // want "BORROW003"
		_ = v
	}
	_ = *r
}

// Ranging over a local mutating closure after the borrow is no longer active must not report BORROW003.
func MutatingRangeOverFuncAfterBorrowEnd() {
	x := 1
	mutIter := func(yield func(int) bool) {
		x = 2
		yield(1)
	}
	b := &x //gosree:mub
	*b = 3
	for v := range mutIter {
		_ = v
	}
}

// Verified synchronous local iterator and stdlib iterators must produce zero false positives.
func syncSeq(yield func(int) bool) {
	yield(1)
}

func SyncIteratorsNoFP(xs []int, m map[string]int, s string, raw []byte) {
	x := 0
	b := &x //gosree:mub
	for v := range syncSeq {
		*b += v
	}
	for _, v := range slices.All(xs) {
		*b += v
	}
	for _, v := range maps.All(m) {
		*b += v
	}
	for k := range maps.Keys(m) {
		*b += len(k)
	}
	for line := range strings.Lines(s) {
		*b += len(line)
	}
	for line := range bytes.Lines(raw) {
		*b += len(line)
	}
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, borrow.Analyzer, "p")
}
