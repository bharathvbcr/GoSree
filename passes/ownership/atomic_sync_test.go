package ownership_test

import (
	"slices"
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

func TestAtomicSyncUnified(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), ownership.Analyzer, "atomicsync")
}

func TestAtomicCrossPackage(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), ownership.Analyzer, "atomiclib", "atomicuser")
}

func TestFuncFactGobAtomicWritesAndBackwardCompat(t *testing.T) {
	orig := &ownership.FuncFact{
		Leaks:        []bool{true, false},
		Writes:       []bool{false, false},
		Reads:        []bool{true, false},
		AtomicWrites: []bool{true, false},
	}
	raw, err := orig.GobEncode()
	if err != nil {
		t.Fatalf("GobEncode: %v", err)
	}
	var dec ownership.FuncFact
	if err := dec.GobDecode(raw); err != nil {
		t.Fatalf("GobDecode: %v", err)
	}
	if !slices.Equal(dec.AtomicWrites, orig.AtomicWrites) {
		t.Fatalf("AtomicWrites mismatch: got %v, want %v", dec.AtomicWrites, orig.AtomicWrites)
	}
	if !slices.Equal(dec.Reads, orig.Reads) {
		t.Fatalf("Reads mismatch: got %v, want %v", dec.Reads, orig.Reads)
	}

	// Backward compatibility: clear bit 7 (hasAtomicWrites) and strip trailing AtomicWrites bytes.
	legacy := append([]byte(nil), raw[:len(raw)-2]...)
	legacy[0] &^= 1 << 7
	var legacyDec ownership.FuncFact
	if err := legacyDec.GobDecode(legacy); err != nil {
		t.Fatalf("GobDecode legacy payload: %v", err)
	}
	if len(legacyDec.AtomicWrites) != 0 {
		t.Fatalf("legacy AtomicWrites expected empty, got %v", legacyDec.AtomicWrites)
	}
}
