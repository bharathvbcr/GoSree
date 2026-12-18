package main

import (
	"strings"
	"testing"
)

func TestNormalizeObjdumpInstruction(t *testing.T) {
	t.Run("shifted_branch_target_normalizes_identically", func(t *testing.T) {
		orig := strings.Fields("main.go:42 0x75a4 7634 JBE 0x75da")
		erased := strings.Fields("main.go:40 0x4b80 7634 JBE 0x4bb6")
		gotOrig := normalizeObjdumpInstruction(orig)
		gotErased := normalizeObjdumpInstruction(erased)
		if gotOrig != "JBE pc+0x36" {
			t.Fatalf("orig normalized = %q, want %q", gotOrig, "JBE pc+0x36")
		}
		if gotOrig != gotErased {
			t.Fatalf("shifted branch targets did not normalize identically: orig=%q erased=%q", gotOrig, gotErased)
		}
	})

	t.Run("backward_branch_target_preserves_negative_delta", func(t *testing.T) {
		orig := strings.Fields("loop.go:10 0x1040 ebde JMP 0x1020")
		erased := strings.Fields("loop.go:9 0x2040 ebde JMP 0x2020")
		gotOrig := normalizeObjdumpInstruction(orig)
		gotErased := normalizeObjdumpInstruction(erased)
		if gotOrig != "JMP pc-0x20" || gotOrig != gotErased {
			t.Fatalf("backward branch normalization mismatch: orig=%q erased=%q", gotOrig, gotErased)
		}
	})

	t.Run("changed_branch_displacement_is_not_masked", func(t *testing.T) {
		a := strings.Fields("main.go:42 0x75a4 7634 JBE 0x75da")
		b := strings.Fields("main.go:42 0x75a4 7640 JBE 0x75e6")
		if normalizeObjdumpInstruction(a) == normalizeObjdumpInstruction(b) {
			t.Fatalf("different branch displacements must not normalize to equal strings")
		}
	})

	t.Run("shifted_call_target_preserves_relocation", func(t *testing.T) {
		orig := strings.Fields("main.go:92 0x3c92 e800000000 CALL 0x3c97 [1:5]R_CALL:fmt.Fprintf")
		erased := strings.Fields("main.go:90 0x2fc7 e800000000 CALL 0x2fcc [1:5]R_CALL:fmt.Fprintf")
		gotOrig := normalizeObjdumpInstruction(orig)
		gotErased := normalizeObjdumpInstruction(erased)
		want := "CALL pc+0x5 [1:5]R_CALL:fmt.Fprintf"
		if gotOrig != want || gotErased != want {
			t.Fatalf("call normalization mismatch: orig=%q erased=%q want=%q", gotOrig, gotErased, want)
		}
	})

	t.Run("immediates_and_memory_offsets_are_preserved", func(t *testing.T) {
		imm1 := strings.Fields("main.go:91 0x3c54 b810000000 MOVL $0x10, AX")
		imm2 := strings.Fields("main.go:91 0x3c54 b820000000 MOVL $0x20, AX")
		if normalizeObjdumpInstruction(imm1) != "MOVL $0x10, AX" {
			t.Fatalf("immediate modified unexpectedly: %q", normalizeObjdumpInstruction(imm1))
		}
		if normalizeObjdumpInstruction(imm1) == normalizeObjdumpInstruction(imm2) {
			t.Fatalf("distinct immediates must not normalize identically")
		}

		mem := strings.Fields("main.go:42 0x75a0 493b6610 CMPQ SP, 0x10(R14)")
		if normalizeObjdumpInstruction(mem) != "CMPQ SP, 0x10(R14)" {
			t.Fatalf("memory offset modified unexpectedly: %q", normalizeObjdumpInstruction(mem))
		}
	})

	t.Run("stmp_counters_normalize_identically", func(t *testing.T) {
		a := strings.Fields("main.go:10 0x1000 488d0500000000 LEAQ 0(IP), AX [3:7]R_PCREL:main..stmp_12")
		b := strings.Fields("main.go:10 0x2000 488d0500000000 LEAQ 0(IP), AX [3:7]R_PCREL:main..stmp_99")
		if normalizeObjdumpInstruction(a) != normalizeObjdumpInstruction(b) {
			t.Fatalf("stmp counters did not normalize identically: %q vs %q", normalizeObjdumpInstruction(a), normalizeObjdumpInstruction(b))
		}
	})
}
