package main

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
)

func TestParseDisassembledPackageTextNormalizesShiftedX86BranchesAndRelocatedCalls(t *testing.T) {
	origDump := `
TEXT main.ShadowedLocalCap(SB) /tmp/orig/main.go
  main.go:42		0x75a0		493b6610		CMPQ SP, 0x10(R14)
  main.go:42		0x75a4		7634			JBE 0x75da
  main.go:42		0x75a6		55			PUSHQ BP
  main.go:42		0x75a7		4889e5			MOVQ SP, BP
  main.go:42		0x75aa		4883ec08		SUBQ $0x8, SP
  main.go:43		0x75ae		90			NOPL
  main.go:43		0x75af		eb05			JMP 0x75b6
  main.go:43		0x75b1		0f0b			UDF
  main.go:43		0x75b3		0000			WORD $0x0
  main.go:44		0x75b6		488d0500000000		LEAQ 0(IP), AX		[3:7]R_PCREL:main..stmp_12
  main.go:44		0x75bd		74f7			JE 0x75b6
  main.go:44		0x75bf		7619			JBE 0x75da		[0:0]R_USEIFACE:type:int
  main.go:45		0x75c1		ffd1			CALL CX			[0:0]R_CALLIND
  main.go:45		0x75c3		e800000000		CALL 0x75c8		[1:5]R_CALL:fmt.Fprintf
  main.go:45		0x75c8		4883c408		ADDQ $0x8, SP
  main.go:45		0x75cc		5d			POPQ BP
  main.go:45		0x75cd		c3			RET
  main.go:42		0x75da		4889442408		MOVQ AX, 0x8(SP)
  main.go:42		0x75df		e800000000		CALL 0x75e4		[1:5]R_CALL:runtime.morestack_noctxt
  main.go:42		0x75e4		488b442408		MOVQ 0x8(SP), AX
  main.go:42		0x75e9		e9b2ffffff		JMP main.ShadowedLocalCap(SB)
`

	// Same function shifted by -0x2a24 bytes (e.g. 0x75a0 -> 0x4b7c), with a different ..stmp counter.
	erasedDump := `
TEXT main.ShadowedLocalCap(SB) /tmp/erased/main.go
  main.go:42		0x4b7c		493b6610		CMPQ SP, 0x10(R14)
  main.go:42		0x4b80		7634			JBE 0x4bb6
  main.go:42		0x4b82		55			PUSHQ BP
  main.go:42		0x4b83		4889e5			MOVQ SP, BP
  main.go:42		0x4b86		4883ec08		SUBQ $0x8, SP
  main.go:43		0x4b8a		90			NOPL
  main.go:43		0x4b8b		eb05			JMP 0x4b92
  main.go:44		0x4b92		488d0500000000		LEAQ 0(IP), AX		[3:7]R_PCREL:main..stmp_3
  main.go:44		0x4b99		74f7			JE 0x4b92
  main.go:44		0x4b9b		7619			JBE 0x4bb6		[0:0]R_USEIFACE:type:int
  main.go:45		0x4b9d		ffd1			CALL CX			[0:0]R_CALLIND
  main.go:45		0x4b9f		e800000000		CALL 0x4ba4		[1:5]R_CALL:fmt.Fprintf
  main.go:45		0x4ba4		4883c408		ADDQ $0x8, SP
  main.go:45		0x4ba8		5d			POPQ BP
  main.go:45		0x4ba9		c3			RET
  main.go:42		0x4bb6		4889442408		MOVQ AX, 0x8(SP)
  main.go:42		0x4bbb		e800000000		CALL 0x4bc0		[1:5]R_CALL:runtime.morestack_noctxt
  main.go:42		0x4bc0		488b442408		MOVQ 0x8(SP), AX
  main.go:42		0x4bc5		e9b2ffffff		JMP main.ShadowedLocalCap(SB)
`

	origFuncs, err := parseDisassembledPackageText(origDump, "main.", false, false)
	if err != nil {
		t.Fatalf("parseDisassembledPackageText(orig) failed: %v", err)
	}
	erasedFuncs, err := parseDisassembledPackageText(erasedDump, "main.", true, true)
	if err != nil {
		t.Fatalf("parseDisassembledPackageText(erased) failed: %v", err)
	}

	origOps := origFuncs["ShadowedLocalCap"]
	erasedOps := erasedFuncs["ShadowedLocalCap"]
	if !reflect.DeepEqual(origOps, erasedOps) {
		t.Fatalf("shifted x86_64 functions did not normalize equally:\norig:   %v\nerased: %v", origOps, erasedOps)
	}

	wantOps := []string{
		"CMPQ SP, 0x10(R14)",
		"JBE PC+0x36",
		"PUSHQ BP",
		"MOVQ SP, BP",
		"SUBQ $0x8, SP",
		"JMP PC+0x7",
		"LEAQ 0(IP), AX [3:7]R_PCREL:main..stmp",
		"JE PC-0x7",
		"JBE PC+0x1b [0:0]R_USEIFACE:type:int",
		"CALL CX [0:0]R_CALLIND",
		"CALL <reloc> [1:5]R_CALL:fmt.Fprintf",
		"ADDQ $0x8, SP",
		"POPQ BP",
		"RET",
		"MOVQ AX, 0x8(SP)",
		"CALL <reloc> [1:5]R_CALL:runtime.morestack_noctxt",
		"MOVQ 0x8(SP), AX",
		"JMP main.ShadowedLocalCap(SB)",
	}
	if !reflect.DeepEqual(origOps, wantOps) {
		t.Fatalf("unexpected normalized instructions:\ngot:  %v\nwant: %v", origOps, wantOps)
	}
}

func TestParseDisassembledPackageTextRejectsAlteredBranchOffset(t *testing.T) {
	baseDump := `
TEXT main.Branchy(SB) /tmp/a/main.go
  main.go:10		0x1000		4885c0			TESTQ AX, AX
  main.go:10		0x1003		7410			JE 0x1015
  main.go:11		0x1005		b801000000		MOVL $0x1, AX
  main.go:11		0x100a		c3			RET
  main.go:13		0x1015		b802000000		MOVL $0x2, AX
  main.go:13		0x101a		c3			RET
`
	// Altered branch target by +0x2 (0x1015 -> 0x1017).
	mutatedDump := `
TEXT main.Branchy(SB) /tmp/b/main.go
  main.go:10		0x2000		4885c0			TESTQ AX, AX
  main.go:10		0x2003		7412			JE 0x2017
  main.go:11		0x2005		b801000000		MOVL $0x1, AX
  main.go:11		0x200a		c3			RET
  main.go:13		0x2015		b802000000		MOVL $0x2, AX
  main.go:13		0x201a		c3			RET
`

	baseFuncs, err := parseDisassembledPackageText(baseDump, "main.", false, false)
	if err != nil {
		t.Fatalf("parseDisassembledPackageText(base) failed: %v", err)
	}
	mutatedFuncs, err := parseDisassembledPackageText(mutatedDump, "main.", false, false)
	if err != nil {
		t.Fatalf("parseDisassembledPackageText(mutated) failed: %v", err)
	}

	if reflect.DeepEqual(baseFuncs["Branchy"], mutatedFuncs["Branchy"]) {
		t.Fatalf("expected altered branch offset to differ, but both normalized to %v", baseFuncs["Branchy"])
	}
	if baseFuncs["Branchy"][1] != "JE PC+0x12" {
		t.Fatalf("base JE normalized to %q, want %q", baseFuncs["Branchy"][1], "JE PC+0x12")
	}
	if mutatedFuncs["Branchy"][1] != "JE PC+0x14" {
		t.Fatalf("mutated JE normalized to %q, want %q", mutatedFuncs["Branchy"][1], "JE PC+0x14")
	}
}

func TestParseDisassembledPackageTextPreservesImmediateMemoryArm64AndForbiddenChecks(t *testing.T) {
	arm64Dump := `
TEXT main.ArmFn(SB) /tmp/arm64/main.go
  main.go:10		0x1fa87		54000ae9		BLS 87(PC)
  main.go:11		0x1fa9b		94000000		CALL 0(PC)		[0:4]R_CALLARM64:runtime.makemap_small<1>
  main.go:12		0x1fb3b		34fffbc4		CBZW R4, -34(PC)
  main.go:13		0x1fb5f		17ffffd5		JMP -43(PC)
`
	armFuncs, err := parseDisassembledPackageText(arm64Dump, "main.", false, false)
	if err != nil {
		t.Fatalf("parseDisassembledPackageText(arm64) failed: %v", err)
	}
	wantArm := []string{
		"BLS 87(PC)",
		"CALL 0(PC) [0:4]R_CALLARM64:runtime.makemap_small<1>",
		"CBZW R4, -34(PC)",
		"JMP -43(PC)",
	}
	if !reflect.DeepEqual(armFuncs["ArmFn"], wantArm) {
		t.Fatalf("arm64 instructions were unexpectedly modified:\ngot:  %v\nwant: %v", armFuncs["ArmFn"], wantArm)
	}

	// Relocated JMP placeholder is normalized while callee symbol is preserved.
	relocJmpDump := `
TEXT main.TailCall(SB) /tmp/tail/main.go
  main.go:10		0x3000		e900000000		JMP 0x3005		[1:5]R_CALL:pkg.Target
`
	relocJmpFuncs, err := parseDisassembledPackageText(relocJmpDump, "main.", false, false)
	if err != nil {
		t.Fatalf("parseDisassembledPackageText(relocJmp) failed: %v", err)
	}
	wantTail := []string{"JMP <reloc> [1:5]R_CALL:pkg.Target"}
	if !reflect.DeepEqual(relocJmpFuncs["TailCall"], wantTail) {
		t.Fatalf("relocated JMP got %v, want %v", relocJmpFuncs["TailCall"], wantTail)
	}

	// Forbidden cap symbol check must still fail when forbidCapSymbols is true.
	forbiddenCapDump := `
TEXT github.com/bharathvbcr/gosree/cap.Move(SB) /tmp/cap/cap.go
  cap.go:10		0x1000		c3			RET
`
	if _, err := parseDisassembledPackageText(forbiddenCapDump, "main.", true, true); err == nil {
		t.Fatal("expected forbidCapSymbols=true to reject retained cap symbol")
	}
}

func TestFormalEraseDetectsIntraFunctionBranchTargetDrift(t *testing.T) {
	src := []byte(`package sample

import "github.com/bharathvbcr/gosree/cap"

//go:noinline
func Classify(x cap.Ref[int]) int {
	v := *x
	if v > 10 {
		return v + 1
	}
	if v < 0 {
		return -v
	}
	return 0
}
`)
	// Sanity check: valid erasure passes on linux/amd64.
	if _, err := VerifyCompiledTextEquivalence(map[string][]byte{"sample.go": src}, Erase); err != nil {
		t.Fatalf("VerifyCompiledTextEquivalence failed on valid branchy function: %v", err)
	}

	// Mutating branch condition/target (`v > 10` -> `v <= 10`) MUST trigger a compiled .text mismatch error.
	mutatedBranch := func(in []byte) ([]byte, error) {
		out, err := Erase(in)
		if err != nil {
			return nil, err
		}
		return bytes.Replace(out, []byte("if v > 10"), []byte("if v <= 10"), 1), nil
	}
	_, err := VerifyCompiledTextEquivalence(map[string][]byte{"sample.go": src}, mutatedBranch)
	if err == nil {
		t.Fatal("expected VerifyCompiledTextEquivalence to reject mutated branch target/condition")
	}
	if !strings.Contains(err.Error(), "compiled .text instruction mismatch") {
		t.Fatalf("expected compiled .text instruction mismatch error, got: %v", err)
	}
}
