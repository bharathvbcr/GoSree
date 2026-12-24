package compilebridge

import (
	"bytes"
	"go/types"
	"strings"
	"testing"
)

const crossPkgLibPath = "example.com/caplib"

const crossPkgLibSource = `package caplib

import "github.com/bharathvbcr/gosree/cap"

type Config struct {
	Limit int
	Bias  int
}

func sideEffect() {}

//go:noinline
func SumWithRef(cfg cap.Ref[Config], n int) int {
	total := cfg.Limit
	sideEffect()
	total += cfg.Limit
	for i := 0; i < n; i++ {
		total += cfg.Bias
	}
	return total
}

//go:noinline
func UpdateMut(cfg cap.Mut[Config]) {
	cfg.Bias++
}

//go:noinline
func ReadImm(cfg cap.Imm[Config]) int {
	a := cfg.Limit
	sideEffect()
	return a + cfg.Limit
}

//go:noinline
func PlainMutate(cfg *Config) {
	cfg.Limit = 0
}
`

func TestCrossPackageExportDataRoundTrip(t *testing.T) {
	// Step 1: Compile library package and serialize verified export data.
	libRes, err := CompilePackage(crossPkgLibPath, map[string]string{"lib.go": crossPkgLibSource}, DefaultConfig())
	if err != nil {
		t.Fatalf("CompilePackage(lib) failed: %v", err)
	}
	if libRes.HasErrors() {
		t.Fatalf("unexpected lib errors: %v", libRes.Errors)
	}
	if len(libRes.ExportData) == 0 {
		t.Fatalf("expected non-empty ExportData for verified library package")
	}

	// Deterministic encoding check.
	reEncoded := EncodeExportData(crossPkgLibPath, libRes.IR)
	if !bytes.Equal(libRes.ExportData, reEncoded) {
		t.Fatalf("EncodeExportData is not deterministic")
	}

	// Decode and inspect exported summaries.
	decoded, err := DecodeExportData(libRes.ExportData)
	if err != nil {
		t.Fatalf("DecodeExportData failed: %v", err)
	}
	if decoded.PkgPath != crossPkgLibPath || decoded.Version != ExportDataVersion {
		t.Fatalf("unexpected decoded header: %+v", decoded)
	}
	// PlainMutate must NOT appear in verified export data.
	for _, fn := range decoded.Funcs {
		if fn.Name == "PlainMutate" {
			t.Fatalf("plain *T function PlainMutate must not be exported in capability summaries")
		}
	}

	// Verify library-side SSA optimizations on verified Ref and Imm parameters.
	if libRes.SSA.ReadOnlyParams != 2 {
		t.Fatalf("lib SSA.ReadOnlyParams = %d, want 2 (SumWithRef, ReadImm)", libRes.SSA.ReadOnlyParams)
	}
	if libRes.SSA.LoadsEliminated < 2 {
		t.Fatalf("lib SSA.LoadsEliminated = %d, want >= 2", libRes.SSA.LoadsEliminated)
	}
	if libRes.SSA.LoadsHoisted < 1 {
		t.Fatalf("lib SSA.LoadsHoisted = %d, want >= 1", libRes.SSA.LoadsHoisted)
	}

	// Step 2: Compile caller package importing ONLY lib's *types.Package and
	// serialized ExportData bytes, passing plain *Config (&c) with no source
	// erasure or wrapper changes.
	callerSrc := `package caller

import "example.com/caplib"

func RunPlainCallers() int {
	c := caplib.Config{Limit: 10, Bias: 3}
	caplib.UpdateMut(&c)
	return caplib.SumWithRef(&c, 5)
}

func RunPlainEscape() {
	c := caplib.Config{Limit: 1, Bias: 2}
	caplib.PlainMutate(&c)
	_ = caplib.ReadImm(&c)
}
`
	callerCfg := DefaultConfig()
	callerCfg.ImportedPackages = map[string]*types.Package{
		crossPkgLibPath: libRes.Pkg,
	}
	callerCfg.ImportedExports = map[string][]byte{
		crossPkgLibPath: libRes.ExportData,
	}

	callerRes, err := CompilePackage("example.com/caller", map[string]string{"caller.go": callerSrc}, callerCfg)
	if err != nil {
		t.Fatalf("CompilePackage(caller) failed: %v", err)
	}
	if callerRes.HasErrors() {
		t.Fatalf("unexpected caller errors: %v", callerRes.Errors)
	}

	// RunPlainCallers passes &c to UpdateMut (FlagNoEscape) and SumWithRef
	// (FlagNoEscape) -> 2 stack allocations retained across package boundary.
	// RunPlainEscape passes &c to PlainMutate (no capability) and ReadImm
	// (FlagReadOnly|FlagDeepImm, NOT FlagNoEscape) -> 0 stack allocations retained.
	if callerRes.Escape.StackAllocsRetained != 2 {
		t.Fatalf("caller Escape.StackAllocsRetained = %d, want 2", callerRes.Escape.StackAllocsRetained)
	}
}

func TestCrossPackageTransitiveVerification(t *testing.T) {
	libRes, err := CompilePackage(crossPkgLibPath, map[string]string{"lib.go": crossPkgLibSource}, DefaultConfig())
	if err != nil || libRes.HasErrors() {
		t.Fatalf("lib compile failed: err=%v errs=%v", err, libRes.Errors)
	}

	// Positive: forwarding cap.Ref[Config] to imported verified SumWithRef is sound.
	goodCaller := `package caller

import (
	"example.com/caplib"
	"github.com/bharathvbcr/gosree/cap"
)

func ForwardRef(cfg cap.Ref[caplib.Config]) int {
	return caplib.SumWithRef(cfg, 4)
}
`
	cfg := DefaultConfig()
	cfg.ImportedPackages = map[string]*types.Package{crossPkgLibPath: libRes.Pkg}
	cfg.ImportedExports = map[string][]byte{crossPkgLibPath: libRes.ExportData}

	goodRes, err := CompilePackage("example.com/caller", map[string]string{"good.go": goodCaller}, cfg)
	if err != nil {
		t.Fatalf("good caller compile failed: %v", err)
	}
	if goodRes.HasErrors() {
		t.Fatalf("expected valid cross-package forwarding, got errors: %v", goodRes.Errors)
	}
	fn := goodRes.IR.FuncBySym["ForwardRef"]
	if fn == nil || len(fn.Params) != 1 || !fn.Params[0].Verified {
		t.Fatalf("expected ForwardRef.cfg to be Verified=true")
	}

	// Negative: forwarding cap.Ref[Config] to imported plain PlainMutate must fail closed.
	badCaller := `package caller

import (
	"example.com/caplib"
	"github.com/bharathvbcr/gosree/cap"
)

func BadForwardRef(cfg cap.Ref[caplib.Config]) int {
	v := cfg.Limit
	caplib.PlainMutate(cfg)
	return v + cfg.Limit
}
`
	badRes, err := CompilePackage("example.com/caller", map[string]string{"bad.go": badCaller}, cfg)
	if err != nil {
		t.Fatalf("bad caller compile returned fatal error: %v", err)
	}
	if !badRes.HasErrors() {
		t.Fatalf("expected compile-time error when passing cap.Ref to non-read-only imported callee")
	}
	badFn := badRes.IR.FuncBySym["BadForwardRef"]
	if badFn.Params[0].Verified || badFn.Params[0].Optimized {
		t.Fatalf("violated cross-package forward must remain Verified=false, Optimized=false")
	}
	if badRes.SSA.LoadsEliminated != 0 || badRes.Escape.NoEscapeParams != 0 {
		t.Fatalf("violated caller must receive zero optimizations: escape=%+v ssa=%+v", badRes.Escape, badRes.SSA)
	}
}

func TestBodylessAndAssemblyFunctionsFailClosed(t *testing.T) {
	libSrc := `package asmlib

import "github.com/bharathvbcr/gosree/cap"

// ExternalAsm models an assembly or //go:linkname bodyless declaration.
func ExternalAsm(p cap.Ref[int]) int
`
	libRes, err := CompilePackage("example.com/asmlib", map[string]string{"asm.go": libSrc}, DefaultConfig())
	if err != nil {
		t.Fatalf("CompilePackage(asmlib) failed: %v", err)
	}
	if libRes.HasErrors() {
		t.Fatalf("bodyless declaration should fail closed without spurious error, got: %v", libRes.Errors)
	}
	fn := libRes.IR.FuncBySym["ExternalAsm"]
	if fn == nil || len(fn.Params) != 1 {
		t.Fatalf("missing IRFunc ExternalAsm")
	}
	if fn.Params[0].Verified || fn.Params[0].Optimized || !fn.Params[0].Escapes {
		t.Fatalf("bodyless function param must stay Verified=false, Optimized=false, Escapes=true; got %+v", fn.Params[0])
	}
	if len(libRes.ExportSummary.Funcs) != 0 {
		t.Fatalf("bodyless function must not export verified capability summaries, got: %+v", libRes.ExportSummary.Funcs)
	}

	// Caller calling bodyless ExternalAsm must NOT retain stack allocation.
	callerSrc := `package caller

import "example.com/asmlib"

func CallAsm() int {
	x := 42
	return asmlib.ExternalAsm(&x)
}
`
	cfg := DefaultConfig()
	cfg.ImportedPackages = map[string]*types.Package{"example.com/asmlib": libRes.Pkg}
	cfg.ImportedExports = map[string][]byte{"example.com/asmlib": libRes.ExportData}

	callerRes, err := CompilePackage("example.com/caller", map[string]string{"caller.go": callerSrc}, cfg)
	if err != nil {
		t.Fatalf("CompilePackage(caller) failed: %v", err)
	}
	if callerRes.Escape.StackAllocsRetained != 0 {
		t.Fatalf("bodyless imported function must not retain caller stack allocs, got %d", callerRes.Escape.StackAllocsRetained)
	}
}

func TestViolatedContractNeverExported(t *testing.T) {
	badLibSrc := `package badlib

import "github.com/bharathvbcr/gosree/cap"

func BrokenRef(p cap.Ref[int]) int {
	*p = 123
	return *p
}
`
	libRes, err := CompilePackage("example.com/badlib", map[string]string{"bad.go": badLibSrc}, DefaultConfig())
	if err != nil {
		t.Fatalf("CompilePackage(badlib) fatal err: %v", err)
	}
	if !libRes.HasErrors() {
		t.Fatalf("expected contract error in badlib")
	}
	if len(libRes.ExportSummary.Funcs) != 0 {
		t.Fatalf("violated function must never appear in ExportSummary, got: %+v", libRes.ExportSummary.Funcs)
	}

	// Even if a downstream caller imports the export blob, zero optimizations apply.
	callerSrc := `package caller

import "example.com/badlib"

func CallBroken() int {
	x := 7
	return badlib.BrokenRef(&x)
}
`
	cfg := DefaultConfig()
	cfg.ImportedPackages = map[string]*types.Package{"example.com/badlib": libRes.Pkg}
	cfg.ImportedExports = map[string][]byte{"example.com/badlib": libRes.ExportData}

	callerRes, err := CompilePackage("example.com/caller", map[string]string{"caller.go": callerSrc}, cfg)
	if err != nil {
		t.Fatalf("CompilePackage(caller) failed: %v", err)
	}
	if callerRes.Escape.StackAllocsRetained != 0 {
		t.Fatalf("violated imported callee must yield 0 retained stack allocs, got %d", callerRes.Escape.StackAllocsRetained)
	}
}

func TestThirdPartyAliasCrossPackageIsolation(t *testing.T) {
	thirdPartyLib := `package thirdparty

type MyRef[T any] = *T

func ReadThirdParty(p MyRef[int]) int {
	return *p + *p
}
`
	libRes, err := CompilePackage("example.com/thirdparty", map[string]string{"tp.go": thirdPartyLib}, DefaultConfig())
	if err != nil || libRes.HasErrors() {
		t.Fatalf("thirdparty compile failed: err=%v errs=%v", err, libRes.Errors)
	}
	if len(libRes.ExportSummary.Funcs) != 0 {
		t.Fatalf("third-party aliases must export zero capability summaries, got: %+v", libRes.ExportSummary.Funcs)
	}

	callerSrc := `package caller

import "example.com/thirdparty"

func CallThirdParty() int {
	x := 5
	return thirdparty.ReadThirdParty(&x)
}
`
	cfg := DefaultConfig()
	cfg.ImportedPackages = map[string]*types.Package{"example.com/thirdparty": libRes.Pkg}
	cfg.ImportedExports = map[string][]byte{"example.com/thirdparty": libRes.ExportData}

	callerRes, err := CompilePackage("example.com/caller", map[string]string{"caller.go": callerSrc}, cfg)
	if err != nil || callerRes.HasErrors() {
		t.Fatalf("caller compile failed: err=%v errs=%v", err, callerRes.Errors)
	}
	if callerRes.Escape.StackAllocsRetained != 0 {
		t.Fatalf("third-party alias must not retain caller stack allocs, got %d", callerRes.Escape.StackAllocsRetained)
	}
}

func TestGOEXPERIMENTDisabledTreatsAliasesAsPlainPointers(t *testing.T) {
	// Even a body that violates cap.Ref[int] compiles cleanly as plain *int
	// when GOEXPERIMENT=capbridge is disabled, with zero diagnostics, zero
	// export summaries, and zero capability optimizations.
	src := `package sample

import "github.com/bharathvbcr/gosree/cap"

func MutateWhenDisabled(p cap.Ref[int]) int {
	*p = 9
	return *p + *p
}

func Caller() int {
	x := 1
	return MutateWhenDisabled(&x)
}
`
	res, err := CompilePackage("sample", map[string]string{"sample.go": src}, DisabledConfig())
	if err != nil {
		t.Fatalf("CompilePackage(disabled) failed: %v", err)
	}
	if res.HasErrors() {
		t.Fatalf("disabled GOEXPERIMENT must emit zero contract errors, got: %v", res.Errors)
	}
	if res.ExportData != nil || res.ExportSummary != nil {
		t.Fatalf("disabled GOEXPERIMENT must emit nil export data")
	}
	if res.Escape.NoEscapeParams != 0 || res.Escape.StackAllocsRetained != 0 {
		t.Fatalf("disabled GOEXPERIMENT must apply zero escape optimizations: %+v", res.Escape)
	}
	if res.SSA.ReadOnlyParams != 0 || res.SSA.LoadsEliminated != 0 || res.SSA.LoadsHoisted != 0 {
		t.Fatalf("disabled GOEXPERIMENT must apply zero SSA optimizations: %+v", res.SSA)
	}
}

func TestDecodeExportDataFailsClosed(t *testing.T) {
	valid := encodePackageExportData(&PackageExportData{
		Version: ExportDataVersion,
		PkgPath: "example.com/p",
		Funcs: []FuncCapSummary{
			{
				Name: "F",
				Params: []ParamCapSummary{
					{ParamIndex: 0, Kind: CapRef, Flags: FlagReadOnly | FlagNoEscape, Verified: true},
				},
			},
		},
	})

	cases := []struct {
		name       string
		mutate     func([]byte) []byte
		wantSubstr string
	}{
		{
			name:       "truncated_header",
			mutate:     func(b []byte) []byte { return b[:3] },
			wantSubstr: "truncated",
		},
		{
			name: "bad_magic",
			mutate: func(b []byte) []byte {
				cp := append([]byte(nil), b...)
				cp[0] = 'X'
				return cp
			},
			wantSubstr: "invalid export data magic",
		},
		{
			name: "unsupported_version",
			mutate: func(b []byte) []byte {
				cp := append([]byte(nil), b...)
				cp[4] = 99
				return cp
			},
			wantSubstr: "unsupported export data version",
		},
		{
			name: "unverified_byte",
			mutate: func(b []byte) []byte {
				cp := append([]byte(nil), b...)
				cp[len(cp)-1] = 0
				return cp
			},
			wantSubstr: "non-verified summary byte",
		},
		{
			name: "unknown_flag_bit",
			mutate: func(b []byte) []byte {
				cp := append([]byte(nil), b...)
				cp[len(cp)-2] = 0x80
				return cp
			},
			wantSubstr: "invalid cap flags",
		},
		{
			name: "trailing_garbage",
			mutate: func(b []byte) []byte {
				return append(append([]byte(nil), b...), 0xff)
			},
			wantSubstr: "trailing",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodeExportData(tc.mutate(valid))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSubstr)
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("error %q did not contain %q", err.Error(), tc.wantSubstr)
			}
		})
	}
}

func BenchmarkCrossPackageExportBridge(b *testing.B) {
	libRes, err := CompilePackage(crossPkgLibPath, map[string]string{"lib.go": crossPkgLibSource}, DefaultConfig())
	if err != nil || libRes.HasErrors() {
		b.Fatalf("lib compile failed: %v %v", err, libRes.Errors)
	}
	callerSrc := `package caller

import "example.com/caplib"

func BenchCaller() int {
	c := caplib.Config{Limit: 10, Bias: 3}
	caplib.UpdateMut(&c)
	return caplib.SumWithRef(&c, 16)
}
`
	callerFiles := map[string]string{"caller.go": callerSrc}
	cfg := DefaultConfig()
	cfg.ImportedPackages = map[string]*types.Package{crossPkgLibPath: libRes.Pkg}
	cfg.ImportedExports = map[string][]byte{crossPkgLibPath: libRes.ExportData}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := CompilePackage("example.com/caller", callerFiles, cfg)
		if err != nil || res.HasErrors() || res.Escape.StackAllocsRetained != 2 {
			b.Fatalf("unexpected result: err=%v errs=%v escape=%+v", err, res.Errors, res.Escape)
		}
	}
}
