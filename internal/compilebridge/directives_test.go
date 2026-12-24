package compilebridge

import (
	"bytes"
	"go/types"
	"reflect"
	"strings"
	"testing"
)

func TestPureGoNoEscapeAndReadOnlyDirectives(t *testing.T) {
	src := `package sample

type Record struct {
	Key   int
	Value int
}

func sideEffect() {}

//go:noescape
//go:readonly
func SumSlice(s []int, r *Record) int {
	total := r.Key + s[0]
	sideEffect()
	total += r.Key + s[0]
	for i := 0; i < len(s); i++ {
		total += r.Value
	}
	return total
}

//go:noescape
//go:readonly src
func CopyInto(dst *Record, src *Record) {
	dst.Key = src.Key
	dst.Value = src.Value
}

func Caller() int {
	a := Record{Key: 3, Value: 7}
	b := Record{}
	CopyInto(&b, &a)
	return SumSlice([]int{1, 2, 3}, &b)
}
`
	res, err := CompilePackage("sample", map[string]string{"sample.go": src}, DefaultConfig())
	if err != nil {
		t.Fatalf("CompilePackage failed: %v", err)
	}
	if res.HasErrors() {
		t.Fatalf("unexpected contract errors: %v", res.Errors)
	}

	sumFn := res.IR.FuncBySym["SumSlice"]
	if sumFn == nil {
		t.Fatalf("missing IRFunc SumSlice")
	}
	for _, p := range sumFn.Params {
		if !p.Verified || !p.Flags.Has(FlagNoEscape) || !p.Flags.Has(FlagReadOnly) {
			t.Errorf("SumSlice.%s: got verified=%v flags=%v, want verified=true NoEscape|ReadOnly", p.Name, p.Verified, p.Flags)
		}
		if p.Escapes {
			t.Errorf("SumSlice.%s: expected Escapes=false", p.Name)
		}
	}

	copyFn := res.IR.FuncBySym["CopyInto"]
	if copyFn == nil {
		t.Fatalf("missing IRFunc CopyInto")
	}
	// dst has FlagNoEscape (not FlagReadOnly); src has FlagNoEscape|FlagReadOnly.
	if copyFn.Params[0].Flags.Has(FlagReadOnly) || !copyFn.Params[0].Flags.Has(FlagNoEscape) || !copyFn.Params[0].Verified {
		t.Errorf("CopyInto.dst: got verified=%v flags=%v", copyFn.Params[0].Verified, copyFn.Params[0].Flags)
	}
	if !copyFn.Params[1].Flags.Has(FlagReadOnly) || !copyFn.Params[1].Flags.Has(FlagNoEscape) || !copyFn.Params[1].Verified {
		t.Errorf("CopyInto.src: got verified=%v flags=%v", copyFn.Params[1].Verified, copyFn.Params[1].Flags)
	}

	// Verify all 4 backend consumers ran on verified bits:
	// 1. escape: 4 verified noescape params, 3 caller &local stack retentions (&b, &a, &b).
	if res.Escape.NoEscapeParams != 4 {
		t.Errorf("Escape.NoEscapeParams = %d, want 4", res.Escape.NoEscapeParams)
	}
	if res.Escape.StackAllocsRetained != 3 {
		t.Errorf("Escape.StackAllocsRetained = %d, want 3", res.Escape.StackAllocsRetained)
	}
	// 2. ssa/cse: redundant loads eliminated + loop-invariant load hoisted.
	if res.SSA.ReadOnlyParams != 3 || res.SSA.LoadsEliminated < 2 || res.SSA.LoadsHoisted < 1 {
		t.Errorf("unexpected SSA stats: %+v", res.SSA)
	}
	// 3. ssa/prove: redundant bounds check on s[0] and nil check on r eliminated.
	if res.Prove.BoundsChecksEliminated < 1 || res.Prove.NilChecksEliminated < 1 {
		t.Errorf("expected ssa/prove check eliminations, got %+v", res.Prove)
	}
	// 4. -race: write checks elided for 3 verified read-only params + redundant read checks elided.
	if res.Race.WriteChecksElided != 3 || res.Race.ReadChecksElided < 2 {
		t.Errorf("expected -race check elisions, got %+v", res.Race)
	}
}

func TestAssemblyStubNoEscapePreservedAndReadOnlyRejected(t *testing.T) {
	src := `package asmcompat

//go:noescape
func asmHash(p *byte, n int) uint64

func Caller() uint64 {
	var b byte = 42
	return asmHash(&b, 1)
}
`
	res, err := CompilePackage("asmcompat", map[string]string{"stub.go": src}, DefaultConfig())
	if err != nil {
		t.Fatalf("CompilePackage failed: %v", err)
	}
	if res.HasErrors() {
		t.Fatalf("bodyless //go:noescape assembly stub must remain valid, got errors: %v", res.Errors)
	}

	stubFn := res.IR.FuncBySym["asmHash"]
	if stubFn == nil || !stubFn.ExternStub {
		t.Fatalf("expected asmHash to be marked ExternStub=true")
	}
	if stubFn.Params[0].Verified {
		t.Errorf("assembly stub must not set Verified=true (unverified trust)")
	}
	if stubFn.Params[0].Escapes {
		t.Errorf("assembly stub //go:noescape param must have Escapes=false for caller compatibility")
	}
	if res.Escape.AssemblyStubParams != 1 || res.Escape.StackAllocsRetained != 1 {
		t.Errorf("expected assembly stub stack retention, got %+v", res.Escape)
	}

	// Contrast: //go:readonly on a bodyless declaration MUST be rejected (fail-closed).
	badStub := `package asmcompat

//go:readonly
func asmReadOnly(p *byte) int
`
	badRes, err := CompilePackage("asmcompat", map[string]string{"badstub.go": badStub}, DefaultConfig())
	if err != nil {
		t.Fatalf("CompilePackage failed: %v", err)
	}
	if !badRes.HasErrors() {
		t.Fatalf("expected compile error for //go:readonly on bodyless declaration, got none")
	}
	if !strings.Contains(badRes.Errors[0].Error(), "only permitted on pure-Go functions with bodies") {
		t.Errorf("unexpected error: %v", badRes.Errors[0])
	}
}

func TestDirectiveViolationsRejectedFailClosed(t *testing.T) {
	cases := []struct {
		name       string
		src        string
		wantSubstr string
	}{
		{
			name: "readonly_slice_elem_write",
			src: `package bad
//go:readonly
func WriteSlice(s []byte) {
	s[0] = 'x'
}`,
			wantSubstr: "cannot mutate read-only //go:readonly parameter",
		},
		{
			name: "readonly_copy_dst",
			src: `package bad
//go:readonly dst
func CopyToRO(dst, src []byte) {
	copy(dst, src)
}`,
			wantSubstr: "cannot mutate read-only //go:readonly parameter via copy",
		},
		{
			name: "readonly_clear_slice",
			src: `package bad
//go:readonly
func ClearRO(s []int) {
	clear(s)
}`,
			wantSubstr: "cannot mutate read-only //go:readonly parameter via clear",
		},
		{
			name: "readonly_delete_map",
			src: `package bad
//go:readonly
func DeleteRO(m map[string]int) {
	delete(m, "k")
}`,
			wantSubstr: "cannot mutate read-only //go:readonly parameter via delete",
		},
		{
			name: "readonly_append_slice",
			src: `package bad
//go:readonly
func AppendRO(s []int) int {
	s2 := append(s, 1)
	return len(s2)
}`,
			wantSubstr: "cannot mutate read-only //go:readonly parameter via append",
		},
		{
			name: "readonly_multihop_transitive_alias",
			src: `package bad
type Box struct{ V int }
//go:readonly
func TransitiveMut(b *Box) {
	a := b
	p := &a.V
	q := p
	*q = 9
}`,
			wantSubstr: "cannot mutate read-only //go:readonly parameter",
		},
		{
			name: "noescape_slice_returned",
			src: `package bad
//go:noescape
func LeakSlice(s []byte) []byte {
	return s[1:]
}`,
			wantSubstr: "non-escaping //go:noescape parameter cannot be returned",
		},
		{
			name: "noescape_goroutine_capture",
			src: `package bad
//go:noescape
func SpawnLeak(p *int) {
	go func() { _ = *p }()
}`,
			wantSubstr: "non-escaping //go:noescape parameter cannot be captured by goroutine closure",
		},
		{
			name: "noescape_returned_closure_capture",
			src: `package bad
//go:noescape
func ClosureLeak(p *int) func() int {
	return func() int { return *p }
}`,
			wantSubstr: "non-escaping //go:noescape parameter cannot escape via returned closure",
		},
		{
			name: "opaque_interface_call_rejected",
			src: `package bad
type Writer interface { Write([]byte) (int, error) }
//go:noescape
//go:readonly p
func OpaqueCall(w Writer, p []byte) {
	_, _ = w.Write(p)
}`,
			wantSubstr: "opaque interface/dynamic call Write",
		},
		{
			name: "dynamic_func_value_call_rejected",
			src: `package bad
//go:readonly p
func DynamicCall(fn func(*int), p *int) {
	fn(p)
}`,
			wantSubstr: "opaque interface/dynamic call fn",
		},
		{
			name: "unknown_readonly_param",
			src: `package bad
//go:readonly nonexistent
func BadParam(p *int) int { return *p }`,
			wantSubstr: `unknown parameter "nonexistent"`,
		},
		{
			name: "readonly_non_pointer_param",
			src: `package bad
//go:readonly n
func BadScalar(n int) int { return n + 1 }`,
			wantSubstr: `non-pointer-bearing type int`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := CompilePackage("bad", map[string]string{"bad.go": tc.src}, DefaultConfig())
			if err != nil {
				t.Fatalf("CompilePackage failed: %v", err)
			}
			if !res.HasErrors() {
				t.Fatalf("expected compile error containing %q, got none", tc.wantSubstr)
			}
			matched := false
			for _, e := range res.Errors {
				if strings.Contains(e.Error(), tc.wantSubstr) {
					matched = true
					break
				}
			}
			if !matched {
				t.Fatalf("errors %v did not contain %q", res.Errors, tc.wantSubstr)
			}
			// Fail-closed: no optimizations may fire on violated params.
			if res.Prove.BoundsChecksEliminated != 0 || res.Prove.NilChecksEliminated != 0 {
				t.Errorf("prove pass must not optimize violated package: %+v", res.Prove)
			}
			if res.Race.ReadChecksElided != 0 {
				t.Errorf("race pass must not elide reads on violated package: %+v", res.Race)
			}
		})
	}
}

func TestInternalABIMarkersExactTypeIdentity(t *testing.T) {
	src := `package abisample

import "internal/abi"

type Header struct {
	Len int
	Cap int
}

func Inspect(h abi.ReadOnlyNoEscape[Header], ro abi.ReadOnly[Header], ne abi.NoEscape[Header]) int {
	ne.Len = h.Len + ro.Cap
	return h.Len + h.Len
}

func Caller() int {
	h := Header{Len: 4, Cap: 8}
	// Ordinary *Header call-site syntax — zero syntax changes.
	var fn func(*Header, *Header, *Header) int = Inspect
	return fn(&h, &h, &h)
}
`
	res, err := CompilePackage("abisample", map[string]string{"abi_sample.go": src}, DefaultConfig())
	if err != nil {
		t.Fatalf("CompilePackage failed: %v", err)
	}
	if res.HasErrors() {
		t.Fatalf("unexpected errors: %v", res.Errors)
	}

	fn := res.IR.FuncBySym["Inspect"]
	if fn == nil {
		t.Fatalf("missing IRFunc Inspect")
	}
	for _, p := range fn.Params {
		if p.Source != SourceABI {
			t.Errorf("param %s: Source = %v, want SourceABI", p.Name, p.Source)
		}
		if !types.Identical(p.Var.Type(), p.Underlying) {
			t.Errorf("param %s: internal/abi marker must preserve exact *T type identity", p.Name)
		}
		if !p.Verified {
			t.Errorf("param %s: expected Verified=true", p.Name)
		}
	}

	// Verify runtime reflect.TypeOf equivalence for generic pointer aliases.
	type aliasReadOnly[T any] = *T
	var p1 *int
	var p2 aliasReadOnly[int]
	if reflect.TypeOf(p1) != reflect.TypeOf(p2) {
		t.Fatalf("reflect.TypeOf mismatch: %v vs %v", reflect.TypeOf(p1), reflect.TypeOf(p2))
	}
}

func TestExportDataRoundTripAndCrossPackageConsumption(t *testing.T) {
	// Upstream annotated library package (e.g. "example.com/hotlib").
	upstreamSrc := `package hotlib

type Packet struct {
	ID   int
	Size int
}

//go:noescape
//go:readonly
func Checksum(p *Packet) int {
	return p.ID + p.Size + p.ID
}

//go:noescape
func Reset(p *Packet) {
	p.Size = 0
}

// Unannotated helper should not appear in export data.
func Plain(x int) int { return x + 1 }
`
	upRes, err := CompilePackageWithPath("example.com/hotlib", map[string]string{"hotlib.go": upstreamSrc}, DefaultConfig())
	if err != nil {
		t.Fatalf("upstream CompilePackage failed: %v", err)
	}
	if upRes.HasErrors() {
		t.Fatalf("unexpected upstream errors: %v", upRes.Errors)
	}
	if len(upRes.ExportBytes) == 0 {
		t.Fatalf("expected non-empty compact export bytes")
	}

	// Verify compact encoding size and deterministic round-trip.
	decoded, err := DecodeDirectiveExportData(upRes.ExportBytes)
	if err != nil {
		t.Fatalf("DecodeDirectiveExportData failed: %v", err)
	}
	if len(decoded.BySymbol) != 2 {
		t.Fatalf("decoded %d functions, want 2 (Plain must be omitted)", len(decoded.BySymbol))
	}
	reEncoded, err := EncodeDirectiveExportData(upRes.IR, "example.com/hotlib")
	if err != nil || !bytes.Equal(upRes.ExportBytes, reEncoded) {
		t.Fatalf("export encoding is not deterministic")
	}

	// Downstream service package calling upstream with ordinary Go call-site syntax!
	downstreamSrc := `package service

import "example.com/hotlib"

//go:noescape
//go:readonly
func InspectPacket(p *hotlib.Packet) int {
	// Calls cross-package verified noescape+readonly hotlib.Checksum!
	return hotlib.Checksum(p) + p.ID
}

func HandleRequest() int {
	pkt := hotlib.Packet{ID: 7, Size: 64}
	hotlib.Reset(&pkt)
	return hotlib.Checksum(&pkt)
}
`
	downCfg := DefaultConfig()
	downCfg.DirectiveExports = decoded
	downCfg.ImportedPackages = map[string]*types.Package{
		"example.com/hotlib": upRes.Pkg,
	}

	downRes, err := CompilePackageWithPath("example.com/service", map[string]string{"service.go": downstreamSrc}, downCfg)
	if err != nil {
		t.Fatalf("downstream CompilePackage failed: %v", err)
	}
	if downRes.HasErrors() {
		t.Fatalf("downstream cross-package call to verified upstream should succeed, got errors: %v", downRes.Errors)
	}

	// Verify cross-package escape optimization retained both &pkt stack allocations!
	if downRes.Escape.CrossPkgAllocsRetained != 2 {
		t.Errorf("Escape.CrossPkgAllocsRetained = %d, want 2", downRes.Escape.CrossPkgAllocsRetained)
	}
	if downRes.Escape.StackAllocsRetained != 2 {
		t.Errorf("Escape.StackAllocsRetained = %d, want 2", downRes.Escape.StackAllocsRetained)
	}
	inspectFn := downRes.IR.FuncBySym["InspectPacket"]
	if inspectFn == nil || !inspectFn.Params[0].Verified {
		t.Errorf("InspectPacket.p should be Verified=true via cross-package export summary")
	}
}

func TestExportDataFailClosedOnCorruption(t *testing.T) {
	badInputs := [][]byte{
		nil,
		[]byte("BAD"),
		[]byte("XXXX\x01"),
		[]byte("GSVD\x99"),          // unsupported version
		[]byte("GSVD\x01\x05ab"),    // truncated string
		[]byte("GSVD\x01\x00\x01"),  // truncated func entry
		[]byte("GSVD\x01\x00\x00!"), // trailing garbage byte
	}
	for i, data := range badInputs {
		if _, err := DecodeDirectiveExportData(data); err == nil {
			t.Errorf("case %d (%q): expected DecodeDirectiveExportData error, got nil", i, string(data))
		}
	}
}
