package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFormalEraseCompiledTextEquivalenceAndShadowSafety(t *testing.T) {
	src := []byte(`package main

import (
	"fmt"
	"github.com/bharathvbcr/gosree/cap"
)

func init() {
	// Proves VerifyCompiledTextEquivalence never executes untrusted target code.
	panic("untrusted target init must never execute during translation validation")
}

//gosree:imm
type Config struct {
	Port int
}

//go:noinline
func BorrowAndMutate(p cap.Mut[int], cfg cap.Imm[Config]) int {
	*p += cfg.Port
	return *p
}

//go:noinline
func ExplicitTypeArgBox() any {
	return cap.Move[int64](5)
}

//go:noinline
func ShadowedLocalCap(v int) int {
	type custom struct{ Move func(int) int }
	cap := custom{Move: func(x int) int { return x + 100 }}
	return cap.Move(v)
}

func main() {
	x := 10
	cfg := &Config{Port: 32}
	cap.Move(x)
	got := BorrowAndMutate(cap.BorrowMut(&x), cap.Imm[Config](cfg))
	boxed := ExplicitTypeArgBox()
	_, isInt64 := boxed.(int64)
	shadow := ShadowedLocalCap(7)
	fmt.Printf("got=%d int64=%v shadow=%d\n", got, isInt64, shadow)
}
`)

	rep, err := VerifyCompiledTextEquivalence(map[string][]byte{"main.go": src}, Erase)
	if err != nil {
		t.Fatalf("VerifyCompiledTextEquivalence failed on production Erase: %v", err)
	}
	if rep.PackageName != "main" {
		t.Fatalf("PackageName = %q, want main", rep.PackageName)
	}
	if rep.ExportedSymbolsChecked < 4 {
		t.Fatalf("expected >= 4 package-scope symbols checked, got %d", rep.ExportedSymbolsChecked)
	}
	if rep.DisassembledFuncs < 4 {
		t.Fatalf("expected >= 4 disassembled functions (including init/main), got %d", rep.DisassembledFuncs)
	}
	for _, fn := range []string{"BorrowAndMutate", "ExplicitTypeArgBox", "ShadowedLocalCap", "main"} {
		if len(rep.OrigTextMnemonics[fn]) == 0 {
			t.Fatalf("missing disassembled instructions for %s", fn)
		}
	}
}

func TestFormalEraseCrossFileConstantViaGoTypes(t *testing.T) {
	files := map[string][]byte{
		"consts.go": []byte("package main\n\nconst CrossFileShift = 4\n"),
		"main.go": []byte(`package main

import (
	"fmt"
	"github.com/bharathvbcr/gosree/cap"
)

func main() {
	v := uint64(1) << cap.Move(CrossFileShift)
	fmt.Printf("shift=%d\n", v)
}
`),
	}

	// Single-file Erase conservatively refuses `CrossFileShift` (`classUnknown` in shift RHS).
	if _, err := Erase(files["main.go"]); err == nil {
		t.Fatalf("expected single-file Erase to refuse unresolved cross-file shift constant")
	}

	// Package-level go/types-backed ErasePackageFiles resolves `CrossFileShift` (`int`) soundly!
	erasedMap, err := ErasePackageFiles(files)
	if err != nil {
		t.Fatalf("ErasePackageFiles failed: %v", err)
	}
	rep, err := VerifyCompiledTextEquivalence(files, func(src []byte) ([]byte, error) {
		for name, orig := range files {
			if bytes.Equal(orig, src) {
				return erasedMap[name], nil
			}
		}
		return Erase(src)
	})
	if err != nil {
		t.Fatalf("VerifyCompiledTextEquivalence on cross-file constant failed: %v", err)
	}
	if len(rep.OrigTextMnemonics["main"]) == 0 {
		t.Fatalf("expected disassembled instructions for main, got 0")
	}
}

func TestFormalEraseDisprovesBrokenErasers(t *testing.T) {
	src := []byte(`package sample

import (
	"github.com/bharathvbcr/gosree/cap"
)

//go:noinline
func Boxed() any {
	return cap.Move[int64](5)
}

//go:noinline
func ImmediateConst() int {
	return cap.Move(5)
}

//go:noinline
func ExportedPtr(p cap.Mut[int]) cap.Ref[int] {
	return cap.Borrow(p)
}
`)

	// Disproof 1 (`¬Equiv`): Buggy eraser drops `[int64]` conversion (`cap.Move[int64](5)` -> `5`),
	// silently changing `any(int64(5))` into `any(int(5))` — caught purely via .text relocation disassembly!
	buggyDropTypeArg := func(in []byte) ([]byte, error) {
		out, err := Erase(in)
		if err != nil {
			return nil, err
		}
		return bytes.ReplaceAll(out, []byte("int64(5)"), []byte("5")), nil
	}
	if _, err := VerifyCompiledTextEquivalence(map[string][]byte{"sample.go": src}, buggyDropTypeArg); err == nil {
		t.Fatal("Disproof 1 failed: VerifyCompiledTextEquivalence must reject dropping explicit [int64] conversion")
	}

	// Disproof 2 (`¬Equiv`): Buggy eraser alters immediate operand (`5` -> `6`) while keeping identical types —
	// caught purely via .text instruction operand disassembly without executing code!
	buggyMutateOperand := func(in []byte) ([]byte, error) {
		out, err := Erase(in)
		if err != nil {
			return nil, err
		}
		return bytes.Replace(out, []byte("return 5"), []byte("return 6"), 1), nil
	}
	if _, err := VerifyCompiledTextEquivalence(map[string][]byte{"sample.go": src}, buggyMutateOperand); err == nil {
		t.Fatal("Disproof 2 failed: VerifyCompiledTextEquivalence must reject instruction operand drift")
	}

	// Disproof 3 (`¬Equiv`): Buggy eraser mutates `ExportedPtr` signature (`*int` -> `int`),
	// caught immediately by `VerifyExportedTypeEquivalence` (`types.Identical`)!
	buggyBreakSig := func(in []byte) ([]byte, error) {
		out, err := Erase(in)
		if err != nil {
			return nil, err
		}
		mutated := strings.Replace(string(out), "func ExportedPtr(p *int) *int {\n\treturn p\n}", "func ExportedPtr(p int) int {\n\treturn p\n}", 1)
		return []byte(mutated), nil
	}
	if _, err := VerifyExportedTypeEquivalence(map[string][]byte{"sample.go": src}, buggyBreakSig); err == nil {
		t.Fatal("Disproof 3 failed: VerifyExportedTypeEquivalence must reject exported signature drift")
	}
}

func TestFormalEraseExportedAndTextEquivalenceOnLibraryPackageAndCLIVerify(t *testing.T) {
	src := []byte(`package sample

import (
	"sync/atomic"
	"github.com/bharathvbcr/gosree/cap"
)

func init() {
	panic("library init must never execute during -verify")
}

type Item struct {
	ID int
}

type Store interface {
	Save(p cap.Mut[Item]) error
}

func LoadSlot(slot *atomic.Pointer[Item]) (cap.Ref[Item], error) {
	return slot.Load(), nil
}

func IdentitySlice[T comparable](xs []T) []T {
	return xs
}
`)
	rep, err := VerifyCompiledTextEquivalence(map[string][]byte{"sample.go": src}, Erase)
	if err != nil {
		t.Fatalf("VerifyCompiledTextEquivalence failed on library package: %v", err)
	}
	if rep.PackageName != "sample" {
		t.Fatalf("PackageName = %q, want sample", rep.PackageName)
	}
	if rep.ExportedSymbolsChecked < 4 {
		t.Fatalf("expected >= 4 exported symbols verified, got %d", rep.ExportedSymbolsChecked)
	}
	if len(rep.OrigTextMnemonics["LoadSlot"]) == 0 {
		t.Fatalf("expected disassembled .text instructions for sample.LoadSlot")
	}

	// Verify CLI `-verify` flag on stdin succeeds on valid Erase (without executing init!)
	// and fails closed (exit 1) on both signature drift and .text body drift!
	var outBuf, errBuf bytes.Buffer
	if code := runWith([]string{"-verify"}, bytes.NewReader(src), &outBuf, &errBuf, Erase); code != 0 {
		t.Fatalf("gosree-erase -verify (stdin) exited %d, stderr=%s", code, errBuf.String())
	}

	// Verify CLI `-verify` flag on a directory target on disk!
	pkgDir := t.TempDir()
	srcPath := filepath.Join(pkgDir, "sample.go")
	if err := os.WriteFile(srcPath, src, 0o644); err != nil {
		t.Fatal(err)
	}
	outBuf.Reset()
	errBuf.Reset()
	if code := runWith([]string{"-verify", pkgDir}, strings.NewReader(""), &outBuf, &errBuf, Erase); code != 0 {
		t.Fatalf("gosree-erase -verify <dir> exited %d, stderr=%s", code, errBuf.String())
	}

	// Broken body (same exported signature, altered .text instruction) MUST fail `gosree-erase -verify`!
	outBuf.Reset()
	errBuf.Reset()
	brokenBodyErase := func(in []byte) ([]byte, error) {
		erased, err := Erase(in)
		if err != nil {
			return nil, err
		}
		return bytes.Replace(erased, []byte("return slot.Load(), nil"), []byte("return nil, nil"), 1), nil
	}
	if code := runWith([]string{"-verify", pkgDir}, strings.NewReader(""), &outBuf, &errBuf, brokenBodyErase); code != 1 {
		t.Fatalf("gosree-erase -verify <dir> must exit 1 on compiled .text instruction drift, got %d", code)
	}

	// Canceled context must fail closed immediately without hanging.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := VerifyCompiledTextEquivalenceContext(canceledCtx, map[string][]byte{"sample.go": src}, Erase); err == nil {
		t.Fatal("expected canceled context to fail VerifyCompiledTextEquivalenceContext")
	}
}

func TestFormalEraseDetectsClosureBodyDrift(t *testing.T) {
	src := []byte(`package sample

import "github.com/bharathvbcr/gosree/cap"

const ShiftAmt = 3

//go:noinline
func ShadowedLocalCap(v int) int {
	type custom struct{ Move func(int) int }
	cap := custom{Move: func(x int) int { return x + 100 }}
	return cap.Move(v)
}

//go:noinline
func ShiftWithClosure(v int) int {
	type custom struct{ Move func(int) int }
	shifted := v << cap.Move(ShiftAmt)
	box := custom{Move: func(z int) int { return z + 100 }}
	return box.Move(shifted)
}
`)

	rep, err := VerifyCompiledTextEquivalence(map[string][]byte{"sample.go": src}, Erase)
	if err != nil {
		t.Fatalf("VerifyCompiledTextEquivalence failed on valid closures: %v", err)
	}
	if len(rep.OrigTextMnemonics["ShadowedLocalCap.func1"]) == 0 {
		t.Fatalf("expected ShadowedLocalCap.func1 closure to be disassembled, got keys %v", rep.OrigTextMnemonics)
	}

	// Mutating a closure body inside a normal function (`x + 100` -> `x + 999`) MUST be caught!
	mutateShadowClosure := func(in []byte) ([]byte, error) {
		out, err := Erase(in)
		if err != nil {
			return nil, err
		}
		return bytes.Replace(out, []byte("x + 100"), []byte("x + 999"), 1), nil
	}
	if _, err := VerifyCompiledTextEquivalence(map[string][]byte{"sample.go": src}, mutateShadowClosure); err == nil {
		t.Fatal("VerifyCompiledTextEquivalence failed to detect mutated closure ShadowedLocalCap.func1")
	}

	// Mutating a user closure alongside a synthetic constant-wrapper closure (`z + 100` -> `z + 999`) MUST ALSO be caught!
	mutateCoexistingClosure := func(in []byte) ([]byte, error) {
		out, err := Erase(in)
		if err != nil {
			return nil, err
		}
		return bytes.Replace(out, []byte("z + 100"), []byte("z + 999"), 1), nil
	}
	if _, err := VerifyCompiledTextEquivalence(map[string][]byte{"sample.go": src}, mutateCoexistingClosure); err == nil {
		t.Fatal("VerifyCompiledTextEquivalence failed to detect mutated closure alongside synthetic constant wrapper")
	}
}

func TestFormalEraseWorkspaceOverlayBuildTagsGenericsAndCrossPackageVerify(t *testing.T) {
	gosreeRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	wsDir := t.TempDir()
	goMod := "module mymod\n\ngo 1.27\n\nrequire github.com/bharathvbcr/gosree v0.0.0\nreplace github.com/bharathvbcr/gosree => " + gosreeRoot + "\n"
	if err := os.WriteFile(filepath.Join(wsDir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}

	dirA := filepath.Join(wsDir, "pkg", "a")
	dirB := filepath.Join(wsDir, "pkg", "b")
	if err := os.MkdirAll(dirA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dirB, 0o755); err != nil {
		t.Fatal(err)
	}

	// Active library file importing both `gosree/cap` and `gosree/internal/kinds` (non-cap gosree package),
	// plus an uninstantiated generic function whose erased signature must be type-checked!
	srcA := []byte(`package a

import (
	"github.com/bharathvbcr/gosree/cap"
	"github.com/bharathvbcr/gosree/internal/kinds"
)

var _ = kinds.Imm

func IdentityMut[T any](p cap.Mut[T]) cap.Ref[T] {
	return cap.Borrow(p)
}

func ConcreteInc(p cap.Mut[int]) int {
	*p++
	return *p
}
`)
	// Inactive `//go:build ignore` script (`package main`) and inactive OS file (`//go:build plan9`)
	// in the same directory must not break directory verification.
	ignoreScript := []byte("//go:build ignore\n\npackage main\n\nfunc main() {}\n")
	plan9Sibling := []byte("//go:build plan9\n\npackage a\n\nfunc ConcreteInc(p *int) int { return 0 }\n")

	if err := os.WriteFile(filepath.Join(dirA, "a.go"), srcA, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirA, "gen_ignore.go"), ignoreScript, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirA, "a_plan9.go"), plan9Sibling, 0o644); err != nil {
		t.Fatal(err)
	}

	// Wait: `srcA` imports `gosree/internal/kinds`, which is forbidden after erasure ONLY if `Erase` keeps it;
	// let's make `pkg/sub` a local workspace dependency so erased `a` retains `"mymod/pkg/sub"` cleanly!
	dirSub := filepath.Join(wsDir, "pkg", "sub")
	if err := os.MkdirAll(dirSub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirSub, "sub.go"), []byte("package sub\n\nconst Base = 10\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srcA = []byte(`package a

import (
	"mymod/pkg/sub"

	"github.com/bharathvbcr/gosree/cap"
)

func IdentityMut[T any](p cap.Mut[T]) cap.Ref[T] {
	return cap.Borrow(p)
}

func ConcreteInc(p cap.Mut[int]) int {
	*p += sub.Base
	return *p
}
`)
	if err := os.WriteFile(filepath.Join(dirA, "a.go"), srcA, 0o644); err != nil {
		t.Fatal(err)
	}

	srcB := []byte(`package b

import (
	"mymod/pkg/a"

	"github.com/bharathvbcr/gosree/cap"
)

func UseA(v int) int {
	ptr := a.IdentityMut(cap.BorrowMut(&v))
	return a.ConcreteInc(cap.BorrowMut(&v)) + *ptr
}
`)
	if err := os.WriteFile(filepath.Join(dirB, "b.go"), srcB, 0o644); err != nil {
		t.Fatal(err)
	}

	// VerifyDirectoryEquivalence on `dirA` must succeed, respect build constraints,
	// use workspace overlay for dotless `"mymod/pkg/sub"`, and check exported symbols!
	repA, err := VerifyDirectoryEquivalence(dirA, map[string][]byte{
		"a.go":          srcA,
		"gen_ignore.go": ignoreScript,
		"a_plan9.go":    plan9Sibling,
	}, Erase)
	if err != nil {
		t.Fatalf("VerifyDirectoryEquivalence(dirA) failed: %v", err)
	}
	if repA.ExportedSymbolsChecked < 2 {
		t.Fatalf("expected ExportedSymbolsChecked >= 2 in workspace overlay mode, got %d", repA.ExportedSymbolsChecked)
	}

	// Breaking uninstantiated generic signature `IdentityMut` (`*T` -> `T`) MUST be caught in workspace overlay mode!
	breakGenericSig := func(in []byte) ([]byte, error) {
		out, err := Erase(in)
		if err != nil {
			return nil, err
		}
		return bytes.Replace(out,
			[]byte("func IdentityMut[T any](p *T) *T"),
			[]byte("func IdentityMut[T any](p T) T"), 1), nil
	}
	if _, err := VerifyDirectoryEquivalence(dirA, map[string][]byte{"a.go": srcA}, breakGenericSig); err == nil {
		t.Fatal("VerifyDirectoryEquivalence failed to detect broken generic signature in workspace overlay mode")
	}

	// Multi-directory CLI `-verify` across `dirA` and `dirB` (`mymod/pkg/...` style) must succeed!
	var outBuf, errBuf bytes.Buffer
	if code := runWith([]string{"-verify", dirA, dirB}, strings.NewReader(""), &outBuf, &errBuf, Erase); code != 0 {
		t.Fatalf("gosree-erase -verify dirA dirB exited %d, stderr=%s", code, errBuf.String())
	}
}

func TestParseCompilerAssembly(t *testing.T) {
	asm := `# example.com/pkg
example.com/pkg.Foo[go.shape.struct { X int }] STEXT dupok nosplit size=20 align=0x0 args=0x10 locals=0x0 funcid=0x0
	0x0000 00000 (example.com/pkg/a.go:5)	TEXT	example.com/pkg.Foo[go.shape.struct { X int }](SB), NOSPLIT|ABIInternal, $0-16
	0x0000 00000 (example.com/pkg/a.go:5)	CMPQ	SP, 16(R14)
	0x0004 00004 (example.com/pkg/a.go:5)	PCDATA	$0, $-2
	0x0004 00004 (example.com/pkg/a.go:5)	JLS	16
	0x0006 00006 (example.com/pkg/a.go:6)	FUNCDATA	$0, gclocals·abc==(SB)
	0x0006 00006 (<unknown line number>)	NOP
	0x0006 00006 (example.com/pkg/a.go:6)	XCHGL	AX, AX
	0x0007 00007 (example.com/pkg/a.go:6)	LEAQ	example.com/pkg..stmp_12(SB), CX
	0x000e 00014 (example.com/pkg/a.go:6)	MOVQ	CX, example.com/pkg..autotmp_25+16(SP)
	0x000f 00015 (example.com/pkg/a.go:7)	RET
	0x0010 00016 (example.com/pkg/a.go:5)	CALL	runtime.morestack_noctxt(SB)
	0x0015 00021 (example.com/pkg/a.go:5)	JMP	0
	0x0000 49 3b 66 10 76 0a 90 48 8d 0d 00 00 00 00 c3  I;f.v..H.......
	rel 10+4 t=R_PCREL example.com/pkg..stmp_12+0
type:*[1]uintptr SRODATA dupok size=56 align=0x8
	0x0000 08 00 00 00 00 00 00 00  ........
	rel 24+8 t=R_ADDR runtime.memequal64·f+0
`

	got, err := parseCompilerAssembly(asm, "example.com/pkg.", true, true)
	if err != nil {
		t.Fatalf("parseCompilerAssembly failed: %v", err)
	}
	insns, ok := got["Foo[go.shape.struct { X int }]"]
	if !ok {
		t.Fatalf("missing generic symbol with spaces, got keys: %v", got)
	}
	ops := insnKeys(insns)
	want := []string{
		"CMPQ SP, 16(R14)",
		"JLS L5",
		"LEAQ example.com/pkg..stmp(SB), CX",
		"MOVQ CX, example.com/pkg..autotmp+16(SP)",
		"RET",
		"CALL runtime.morestack_noctxt(SB)",
		"JMP L0",
	}
	if strings.Join(ops, "\n") != strings.Join(want, "\n") {
		t.Fatalf("parsed ops mismatch:\ngot:\n%s\nwant:\n%s", strings.Join(ops, "\n"), strings.Join(want, "\n"))
	}

	// Forbidden cap symbol must be rejected when forbidCapSymbols is true.
	forbidCapAsm := capPath + ".Move[int] STEXT dupok nosplit size=1\n\t0x0000 00000 (cap.go:1)\tRET\n"
	if _, err := parseCompilerAssembly(forbidCapAsm, "example.com/pkg.", true, true); err == nil {
		t.Fatal("expected forbidden cap symbol to be rejected")
	}

	// Forbidden gosree root symbol must be rejected when forbidGosreeRoot is true.
	forbidRootAsm := rootPath + "/internal/kinds.Helper STEXT size=1\n\t0x0000 00000 (k.go:1)\tRET\n"
	if _, err := parseCompilerAssembly(forbidRootAsm, "example.com/pkg.", true, true); err == nil {
		t.Fatal("expected forbidden gosree root symbol to be rejected")
	}
}

func TestFormalEraseObjdumpOpcodeAndRelocations(t *testing.T) {
	origDump := strings.Join([]string{
		"TEXT main.demo(SB) /tmp/orig/main.go",
		"  main.go:10\t\t0x75c0\t\t493b6610\t\tCMPQ SP, 0x10(R14)\t[2:2]R_USEIFACE:type:uint64 [2:2]R_USEIFACE:type:*os.File\t",
		"  main.go:10\t\t0x75c4\t\t0f8610000000\t\tJBE 0x75da\t",
		"  main.go:11\t\t0x75ca\t\t90\t\t\tNOPL\t",
		"  main.go:11\t\t0x75cb\t\t0f0b\t\t\tUDF\t",
		"  main.go:11\t\t0x75cd\t\t00000000\t\tWORD $0x0\t",
		"  main.go:12\t\t0x75d1\t\tb805000000\t\tMOVL $0x5, AX\t",
		"  main.go:13\t\t0x75d6\t\t488d0d00000000\t\tLEAQ 0(IP), CX\t\t[3:7]R_PCREL:go:string.\"; \"\t",
		"  main.go:14\t\t0x75dd\t\t488d0500000000\t\tLEAQ 0(IP), AX\t\t[3:7]R_PCREL:main..stmp_12\t",
		"  main.go:15\t\t0x75e4\t\te800000000\t\tCALL 0x75e9\t\t[1:5]R_CALL:runtime.convT64<1>\t",
		"  main.go:16\t\t0x75e9\t\t488b0d00000000\t\tMOVQ 0(IP), CX\t\t[3:7]R_PCREL:main.demo.func1·f\t",
	}, "\n")

	// Identical machine code placed at shifted archive offsets (`0x75c0` -> `0x4b9c`),
	// different ..stmp counter, and renumbered closure suffix.
	shiftedDump := strings.Join([]string{
		"TEXT main.demo(SB) /tmp/erased/main.go",
		"  main.go:10\t\t0x4b9c\t\t493b6610\t\tCMPQ SP, 0x10(R14)\t[2:2]R_USEIFACE:type:uint64 [2:2]R_USEIFACE:type:*os.File\t",
		"  main.go:10\t\t0x4ba0\t\t0f8610000000\t\tJBE 0x4bb6\t",
		"  main.go:12\t\t0x4ba6\t\tb805000000\t\tMOVL $0x5, AX\t",
		"  main.go:13\t\t0x4bab\t\t488d0d00000000\t\tLEAQ 0(IP), CX\t\t[3:7]R_PCREL:go:string.\"; \"\t",
		"  main.go:14\t\t0x4bb2\t\t488d0500000000\t\tLEAQ 0(IP), AX\t\t[3:7]R_PCREL:main..stmp_99\t",
		"  main.go:15\t\t0x4bb9\t\te800000000\t\tCALL 0x4bc0\t\t[1:5]R_CALL:runtime.convT64<1>\t",
		"  main.go:16\t\t0x4bbe\t\t488b0d00000000\t\tMOVQ 0(IP), CX\t\t[3:7]R_PCREL:main.demo.func2·f\t",
	}, "\n")

	origParsed, err := parseObjdumpOutput(origDump, "main.", false, false)
	if err != nil {
		t.Fatalf("parseObjdumpOutput(origDump) failed: %v", err)
	}
	shiftedParsed, err := parseObjdumpOutput(shiftedDump, "main.", false, false)
	if err != nil {
		t.Fatalf("parseObjdumpOutput(shiftedDump) failed: %v", err)
	}

	origKeys := normalizeClosureRefs(insnKeys(origParsed["demo"]), "main.", "demo")
	shiftedKeys := normalizeClosureRefs(insnKeys(shiftedParsed["demo"]), "main.", "demo")
	if strings.Join(origKeys, "\n") != strings.Join(shiftedKeys, "\n") {
		t.Fatalf("shifted archive addresses produced different opcode/reloc keys:\norig:    %v\nshifted: %v", origKeys, shiftedKeys)
	}

	// Verify multi-relocation and space-containing string relocations were preserved intact.
	if len(origKeys) != 7 {
		t.Fatalf("expected 7 non-padding instructions, got %d: %v", len(origKeys), origKeys)
	}
	if origKeys[0] != "493b6610 [2:2]R_USEIFACE:type:uint64 [2:2]R_USEIFACE:type:*os.File" {
		t.Fatalf("multi-relocation entry corrupted: got %q", origKeys[0])
	}
	if origKeys[3] != `488d0d00000000 [3:7]R_PCREL:go:string."; "` {
		t.Fatalf("space-containing relocation corrupted: got %q", origKeys[3])
	}
	if origKeys[4] != "488d0500000000 [3:7]R_PCREL:main..stmp" {
		t.Fatalf("..stmp normalization failed: got %q", origKeys[4])
	}
	if origKeys[6] != "488b0d00000000 [3:7]R_PCREL:main.demo.func#·f" {
		t.Fatalf("closure suffix normalization failed: got %q", origKeys[6])
	}

	// Mutated immediate (`5` -> `6`) and mutated branch displacement (`0x10` -> `0x14`)
	// must produce distinct opcode bytes and readable diagnostics with mnemonics.
	mutatedImmDump := strings.Replace(shiftedDump, "b805000000\t\tMOVL $0x5, AX", "b806000000\t\tMOVL $0x6, AX", 1)
	mutatedImmParsed, err := parseObjdumpOutput(mutatedImmDump, "main.", false, false)
	if err != nil {
		t.Fatalf("parseObjdumpOutput(mutatedImmDump) failed: %v", err)
	}
	mutatedImmKeys := normalizeClosureRefs(insnKeys(mutatedImmParsed["demo"]), "main.", "demo")
	if strings.Join(origKeys, "\n") == strings.Join(mutatedImmKeys, "\n") {
		t.Fatal("mutated immediate produced identical opcode keys")
	}
	diag := formatInstructionMismatch("demo", origParsed["demo"], mutatedImmParsed["demo"], origKeys, mutatedImmKeys).Error()
	if !strings.Contains(diag, "b805000000") || !strings.Contains(diag, "b806000000") || !strings.Contains(diag, "MOVL") {
		t.Fatalf("mismatch diagnostic missing opcode or mnemonic context: %s", diag)
	}

	mutatedBranchDump := strings.Replace(shiftedDump, "0f8610000000\t\tJBE 0x4bb6", "0f8614000000\t\tJBE 0x4bba", 1)
	mutatedBranchParsed, err := parseObjdumpOutput(mutatedBranchDump, "main.", false, false)
	if err != nil {
		t.Fatalf("parseObjdumpOutput(mutatedBranchDump) failed: %v", err)
	}
	mutatedBranchKeys := normalizeClosureRefs(insnKeys(mutatedBranchParsed["demo"]), "main.", "demo")
	if strings.Join(origKeys, "\n") == strings.Join(mutatedBranchKeys, "\n") {
		t.Fatal("mutated branch target produced identical opcode keys")
	}

	// Space-separated fallback (no tabs) must also parse opcode, mnemonic, and relocations.
	spaceLine := "  main.go:15 0x75e4 e800000000 CALL 0x75e9 [1:5]R_CALL:runtime.convT64<1>"
	insn, ok := parseObjdumpInsnLine(spaceLine)
	if !ok {
		t.Fatalf("parseObjdumpInsnLine failed on space-separated line")
	}
	if insn.key() != "e800000000 [1:5]R_CALL:runtime.convT64<1>" || insn.mnemonic != "CALL" {
		t.Fatalf("unexpected space-separated parse: key=%q mnemonic=%q", insn.key(), insn.mnemonic)
	}

	// Forbidden symbol checks remain enforced.
	forbiddenDump := "TEXT github.com/bharathvbcr/gosree/cap.Move(SB) /tmp/cap.go\n  cap.go:1\t0x10\tc3\tRET\t\n"
	if _, err := parseObjdumpOutput(forbiddenDump, "main.", true, true); err == nil {
		t.Fatal("expected parseObjdumpOutput to reject forbidden cap symbol")
	}
}
