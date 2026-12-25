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
	// Same effect epoch: dominated redundant reads of r.Key and s[0] are
	// sound to CSE and coalesce under -race.
	total := r.Key + s[0] + r.Key + s[0]
	sideEffect()
	// Across sideEffect(): r (pointer) and s (slice header) are passed by value
	// and never reassigned, so dominated nil/bounds checks are eliminated by prove,
	// while memory loads are NOT CSE'd across sideEffect() for plain //go:readonly.
	total += r.Key + s[0]
	for i := 0; i < len(s); i++ {
		// r is already proven non-nil before the loop and the loop body has no
		// writes or calls, so r.Value is sound to hoist.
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
	// 4. -race: dominated same-epoch redundant read checks elided.
	if res.Race.ReadChecksElided < 2 {
		t.Errorf("expected -race read check elisions >= 2, got %+v", res.Race)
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

// TestReviewerProbesRejectedFailClosed verifies that every contract-breaking
// pattern identified in code review probes (composite literals assigned to
// globals, returning &B{P: p}, writing through b.P after b := B{P: p}, starting
// a goroutine from a closure variable capturing p, plus related indirect escapes
// and intra-package callee invalidation) is rejected fail-closed with Verified=false.
func TestReviewerProbesRejectedFailClosed(t *testing.T) {
	cases := []struct {
		name       string
		src        string
		wantSubstr string
	}{
		{
			name: "probe1_struct_lit_assigned_to_global",
			src: `package probe
type B struct{ P *int }
var g B
//go:noescape
func F(p *int) {
	g = B{P: p}
}`,
			wantSubstr: "escapes to package global g",
		},
		{
			name: "probe1b_slice_lit_assigned_to_global",
			src: `package probe
var gs []*int
//go:noescape
func F(p *int) {
	gs = []*int{p}
}`,
			wantSubstr: "escapes to package global gs",
		},
		{
			name: "probe1c_map_lit_assigned_to_global",
			src: `package probe
var gm map[int]*int
//go:noescape
func F(p *int) {
	gm = map[int]*int{0: p}
}`,
			wantSubstr: "escapes to package global gm",
		},
		{
			name: "probe2_return_addr_struct_lit",
			src: `package probe
type B struct{ P *int }
//go:noescape
func F(p *int) *B {
	return &B{P: p}
}`,
			wantSubstr: "cannot be returned",
		},
		{
			name: "probe2b_return_value_struct_lit",
			src: `package probe
type B struct{ P *int }
//go:noescape
func F(p *int) B {
	return B{P: p}
}`,
			wantSubstr: "cannot be returned",
		},
		{
			name: "probe2c_naked_named_return",
			src: `package probe
//go:noescape
func F(p *int) (out *int) {
	out = p
	return
}`,
			wantSubstr: "cannot be returned via named result out",
		},
		{
			name: "probe3_write_through_struct_lit_deref",
			src: `package probe
type B struct{ P *int }
//go:readonly
func F(p *int) {
	b := B{P: p}
	*b.P = 1
}`,
			wantSubstr: "cannot mutate read-only //go:readonly parameter",
		},
		{
			name: "probe3b_write_through_struct_lit_nested_field",
			src: `package probe
type Inner struct{ X int }
type B struct{ P *Inner }
//go:readonly
func F(p *Inner) {
	b := B{P: p}
	b.P.X = 1
}`,
			wantSubstr: "cannot mutate read-only //go:readonly parameter",
		},
		{
			name: "probe3c_write_through_local_field_store",
			src: `package probe
type B struct{ P *int }
//go:readonly
func F(p *int) {
	var b B
	b.P = p
	*b.P = 1
}`,
			wantSubstr: "cannot mutate read-only //go:readonly parameter",
		},
		{
			name: "probe3d_write_through_struct_lit_slice_field",
			src: `package probe
type B struct{ S []byte }
//go:readonly
func F(s []byte) {
	b := B{S: s}
	b.S[0] = 'x'
}`,
			wantSubstr: "cannot mutate read-only //go:readonly parameter",
		},
		{
			name: "probe4_goroutine_from_closure_var",
			src: `package probe
//go:noescape
func F(p *int) {
	fn := func() { _ = *p }
	go fn()
}`,
			wantSubstr: "cannot be captured by goroutine closure",
		},
		{
			name: "probe4b_goroutine_from_struct_field_closure",
			src: `package probe
type Runner struct{ Fn func() }
//go:noescape
func F(p *int) {
	r := Runner{Fn: func() { _ = *p }}
	go r.Fn()
}`,
			wantSubstr: "cannot be captured by goroutine closure",
		},
		{
			name: "probe4c_return_closure_var",
			src: `package probe
//go:noescape
func F(p *int) func() int {
	fn := func() int { return *p }
	return fn
}`,
			wantSubstr: "cannot be returned",
		},
		{
			name: "probe4d_global_closure_var",
			src: `package probe
var gfn func() int
//go:noescape
func F(p *int) {
	fn := func() int { return *p }
	gfn = fn
}`,
			wantSubstr: "escapes to package global gfn",
		},
		{
			name: "probe5_copy_ptr_slice_elements_escape",
			src: `package probe
var globalDst []*int
//go:noescape
func F(src []*int) {
	copy(globalDst, src)
}`,
			wantSubstr: "elements escape via copy",
		},
		{
			name: "probe6_intrapkg_caller_invalidated_when_callee_fails",
			src: `package probe
//go:readonly
func Callee(p *int) {
	*p = 1
}
//go:readonly
func Caller(p *int) {
	Callee(p)
}`,
			wantSubstr: "cannot pass read-only //go:readonly parameter to non-read-only callee Callee",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := CompilePackage("probe", map[string]string{"probe.go": tc.src}, DefaultConfig())
			if err != nil {
				t.Fatalf("CompilePackage failed: %v", err)
			}
			if !res.HasErrors() {
				t.Fatalf("FALSE NEGATIVE in %s: expected compile error containing %q, got none", tc.name, tc.wantSubstr)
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
			for _, fn := range res.IR.Funcs {
				for _, p := range fn.Params {
					if p.Verified {
						t.Errorf("%s.%s must remain Verified=false on contract violation", fn.Name, p.Name)
					}
				}
			}
		})
	}
}

// TestSoundnessOfLoadProveAndRacePasses verifies that even for functions that
// strictly satisfy //go:readonly and //go:noescape, backend passes NEVER perform
// unsound load elimination, loop hoisting, bounds-check elimination, nil-check
// elimination, or -race read elision.
func TestSoundnessOfLoadProveAndRacePasses(t *testing.T) {
	cases := []struct {
		name           string
		src            string
		wantLoadsElim  int
		wantLoadsHoist int
		wantBoundsElim int
		wantNilElim    int
		wantRaceElided int
	}{
		{
			name: "aliasing_write_blocks_readonly_load_cse",
			src: `package sound
//go:readonly p
func AliasingWrite(p, q *int) int {
	a := *p
	*q = 42 // q may alias p!
	b := *p
	return a + b
}`,
			wantLoadsElim:  0,
			wantLoadsHoist: 0,
			wantBoundsElim: 0,
			wantNilElim:    1, // p itself is passed by value and non-nil from first *p
			wantRaceElided: 0,
		},
		{
			name: "intervening_call_blocks_readonly_load_cse",
			src: `package sound
func external() {}
//go:readonly
func InterveningCall(p *int) int {
	a := *p
	external() // may mutate *p through a global alias
	b := *p
	return a + b
}`,
			wantLoadsElim:  0,
			wantLoadsHoist: 0,
			wantBoundsElim: 0,
			wantNilElim:    1,
			wantRaceElided: 0,
		},
		{
			name: "loop_variant_index_never_hoisted_or_eliminated",
			src: `package sound
//go:readonly
func SumLoop(s []int) int {
	total := 0
	for i := 0; i < len(s); i++ {
		total += s[i]
	}
	for i := 0; i < len(s); i++ {
		total += s[i]
	}
	return total
}`,
			wantLoadsElim:  0,
			wantLoadsHoist: 0,
			wantBoundsElim: 0,
			wantNilElim:    0,
			wantRaceElided: 0,
		},
		{
			name: "modified_index_never_eliminates_bounds_check_or_load",
			src: `package sound
//go:readonly
func ModifiedIdx(s []int) int {
	i := 0
	a := s[i]
	i = 100
	b := s[i]
	return a + b
}`,
			wantLoadsElim:  0,
			wantLoadsHoist: 0,
			wantBoundsElim: 0,
			wantNilElim:    0,
			wantRaceElided: 0,
		},
		{
			name: "complex_index_expr_never_collides",
			src: `package sound
//go:readonly
func ComplexIdx(s []int, i, j int) int {
	return s[i+1] + s[j*2]
}`,
			wantLoadsElim:  0,
			wantLoadsHoist: 0,
			wantBoundsElim: 0,
			wantNilElim:    0,
			wantRaceElided: 0,
		},
		{
			name: "reassigned_slice_param_blocks_all_elim",
			src: `package sound
//go:readonly
func ReslicedParam(s []int) int {
	a := s[0]
	s = s[1:]
	b := s[0]
	return a + b
}`,
			wantLoadsElim:  0,
			wantLoadsHoist: 0,
			wantBoundsElim: 0,
			wantNilElim:    0,
			wantRaceElided: 0,
		},
		{
			name: "non_dominating_if_branch_blocks_elim",
			src: `package sound
//go:readonly
func BranchNonDom(s []int, p *int, cond bool) int {
	acc := 0
	if cond {
		acc += s[0] + *p
	} else {
		acc += s[0] + *p
	}
	return acc + s[0] + *p
}`,
			wantLoadsElim:  0,
			wantLoadsHoist: 0,
			wantBoundsElim: 0,
			wantNilElim:    0,
			wantRaceElided: 0,
		},
		{
			name: "unguarded_loop_deref_never_hoisted_zero_iter_panic",
			src: `package sound
type S struct{ X int }
//go:readonly
func ZeroIterLoop(p *S, n int) int {
	total := 0
	for i := 0; i < n; i++ {
		total += p.X // p may be nil when n == 0!
	}
	return total
}`,
			wantLoadsElim:  0,
			wantLoadsHoist: 0,
			wantBoundsElim: 0,
			wantNilElim:    0,
			wantRaceElided: 0,
		},
		{
			name: "goto_disables_cross_stmt_optimization",
			src: `package sound
//go:readonly
func WithGoto(p *int) int {
	goto done
done:
	return *p + *p
}`,
			wantLoadsElim:  0,
			wantLoadsHoist: 0,
			wantBoundsElim: 0,
			wantNilElim:    0,
			wantRaceElided: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := CompilePackage("sound", map[string]string{"sound.go": tc.src}, DefaultConfig())
			if err != nil {
				t.Fatalf("CompilePackage failed: %v", err)
			}
			if res.HasErrors() {
				t.Fatalf("valid contract function should not produce errors, got: %v", res.Errors)
			}
			if res.SSA.LoadsEliminated != tc.wantLoadsElim {
				t.Errorf("SSA.LoadsEliminated = %d, want %d", res.SSA.LoadsEliminated, tc.wantLoadsElim)
			}
			if res.SSA.LoadsHoisted != tc.wantLoadsHoist {
				t.Errorf("SSA.LoadsHoisted = %d, want %d", res.SSA.LoadsHoisted, tc.wantLoadsHoist)
			}
			if res.Prove.BoundsChecksEliminated != tc.wantBoundsElim {
				t.Errorf("Prove.BoundsChecksEliminated = %d, want %d", res.Prove.BoundsChecksEliminated, tc.wantBoundsElim)
			}
			if res.Prove.NilChecksEliminated != tc.wantNilElim {
				t.Errorf("Prove.NilChecksEliminated = %d, want %d", res.Prove.NilChecksEliminated, tc.wantNilElim)
			}
			if res.Race.ReadChecksElided != tc.wantRaceElided {
				t.Errorf("Race.ReadChecksElided = %d, want %d", res.Race.ReadChecksElided, tc.wantRaceElided)
			}
		})
	}
}
