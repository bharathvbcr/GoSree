package compilebridge

import (
	"go/types"
	"strings"
	"testing"
)

func TestAliasPreservationAndExactTypeIdentity(t *testing.T) {
	src := `package sample

import "github.com/bharathvbcr/gosree/cap"

type Point struct {
	X, Y int
}

func UseAll(
	r cap.Ref[Point],
	m cap.Mut[Point],
	im cap.Imm[Point],
	is cap.Iso[Point],
	raw *Point,
) int {
	m.X = r.X + im.Y + is.X + raw.Y
	return m.X
}
`
	res, err := CompilePackage("sample", map[string]string{"sample.go": src}, DefaultConfig())
	if err != nil {
		t.Fatalf("CompilePackage failed: %v", err)
	}
	if res.HasErrors() {
		t.Fatalf("unexpected contract errors: %v", res.Errors)
	}

	fn := res.IR.FuncBySym["UseAll"]
	if fn == nil {
		t.Fatalf("missing IRFunc UseAll")
	}

	wantKinds := map[string]CapKind{
		"r":   CapRef,
		"m":   CapMut,
		"im":  CapImm,
		"is":  CapIso,
		"raw": CapNone,
	}
	for _, p := range fn.Params {
		want := wantKinds[p.Name]
		if p.Kind != want {
			t.Errorf("param %s: Kind = %v, want %v", p.Name, p.Kind, want)
		}
		// Exact Go type identity must hold for every recognized alias.
		if want != CapNone {
			if !p.AliasInfo.Recognized {
				t.Errorf("param %s: expected AliasInfo.Recognized = true", p.Name)
			}
			if !types.Identical(p.Var.Type(), p.Underlying) {
				t.Errorf("param %s: alias type %v is not identical to underlying %v", p.Name, p.Var.Type(), p.Underlying)
			}
			if !p.Verified {
				t.Errorf("param %s: expected Verified = true", p.Name)
			}
		} else if p.Verified {
			t.Errorf("param %s: plain *T must not be marked Verified", p.Name)
		}
	}
}

func TestThirdPartyAliasesTreatedAsPlainPointer(t *testing.T) {
	src := `package sample

type MyRef[T any] = *T
type MyImm[T any] = *T

type Box struct{ V int }

func ThirdParty(a MyRef[Box], b MyImm[Box]) int {
	a.V = 1
	b.V = 2
	return a.V + b.V
}
`
	res, err := CompilePackage("sample", map[string]string{"sample.go": src}, DefaultConfig())
	if err != nil {
		t.Fatalf("CompilePackage failed: %v", err)
	}
	if res.HasErrors() {
		t.Fatalf("third-party aliases must be treated as plain *T without contract errors, got: %v", res.Errors)
	}

	fn := res.IR.FuncBySym["ThirdParty"]
	for _, p := range fn.Params {
		if p.Kind != CapNone || p.Flags != 0 || p.Verified || p.Optimized || !p.Escapes {
			t.Errorf("third-party alias param %s should be treated as plain *T, got kind=%v flags=%v verified=%v optimized=%v escapes=%v",
				p.Name, p.Kind, p.Flags, p.Verified, p.Optimized, p.Escapes)
		}
	}
	if res.Escape.NoEscapeParams != 0 || res.SSA.ReadOnlyParams != 0 || res.SSA.LoadsEliminated != 0 {
		t.Fatalf("third-party aliases must not trigger optimizations: escape=%+v ssa=%+v", res.Escape, res.SSA)
	}
}

func TestVerifiedEscapeAndSSAOptimizations(t *testing.T) {
	src := `package sample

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

func Caller() int {
	c := Config{Limit: 10, Bias: 3}
	UpdateMut(cap.BorrowMut(&c))
	return SumWithRef(cap.Borrow(&c), 5)
}
`
	res, err := CompilePackage("sample", map[string]string{"sample.go": src}, DefaultConfig())
	if err != nil {
		t.Fatalf("CompilePackage failed: %v", err)
	}
	if res.HasErrors() {
		t.Fatalf("unexpected contract errors: %v", res.Errors)
	}

	// Verify escape pass marked both Ref and Mut params non-escaping and retained
	// both caller-side stack allocations (&c).
	if res.Escape.NoEscapeParams != 2 {
		t.Fatalf("Escape.NoEscapeParams = %d, want 2", res.Escape.NoEscapeParams)
	}
	if res.Escape.StackAllocsRetained != 2 {
		t.Fatalf("Escape.StackAllocsRetained = %d, want 2", res.Escape.StackAllocsRetained)
	}

	// Verify SSA pass eliminated the redundant cfg.Limit load across sideEffect()
	// and hoisted cfg.Bias out of the loop.
	if res.SSA.ReadOnlyParams != 1 {
		t.Fatalf("SSA.ReadOnlyParams = %d, want 1", res.SSA.ReadOnlyParams)
	}
	if res.SSA.LoadsEliminated < 1 {
		t.Fatalf("SSA.LoadsEliminated = %d, want >= 1", res.SSA.LoadsEliminated)
	}
	if res.SSA.LoadsHoisted < 1 {
		t.Fatalf("SSA.LoadsHoisted = %d, want >= 1", res.SSA.LoadsHoisted)
	}
}

func TestContractViolationsProduceCompileErrorAndDisableOptimization(t *testing.T) {
	cases := []struct {
		name        string
		src         string
		wantSubstr  string
		violatedFn  string
		violatedArg string
	}{
		{
			name: "ref_direct_deref_write",
			src: `package bad
import "github.com/bharathvbcr/gosree/cap"
func WriteRef(p cap.Ref[int]) int {
	a := *p
	*p = 99
	return a + *p
}`,
			wantSubstr:  "cannot mutate read-only Ref parameter",
			violatedFn:  "WriteRef",
			violatedArg: "p",
		},
		{
			name: "ref_field_inc_write",
			src: `package bad
import "github.com/bharathvbcr/gosree/cap"
type S struct{ X int }
func IncRef(s cap.Ref[S]) int {
	s.X++
	return s.X
}`,
			wantSubstr:  "cannot mutate read-only Ref parameter",
			violatedFn:  "IncRef",
			violatedArg: "s",
		},
		{
			name: "ref_derived_alias_write",
			src: `package bad
import "github.com/bharathvbcr/gosree/cap"
type S struct{ X int }
func AliasWriteRef(s cap.Ref[S]) int {
	q := &s.X
	*q = 7
	return s.X + s.X
}`,
			wantSubstr:  "cannot mutate read-only Ref parameter",
			violatedFn:  "AliasWriteRef",
			violatedArg: "s",
		},
		{
			name: "ref_escapes_via_return",
			src: `package bad
import "github.com/bharathvbcr/gosree/cap"
func EscapeRef(p cap.Ref[int]) *int {
	return p
}`,
			wantSubstr:  "non-escaping Ref parameter cannot be returned",
			violatedFn:  "EscapeRef",
			violatedArg: "p",
		},
		{
			name: "ref_passed_to_mutable_callee",
			src: `package bad
import "github.com/bharathvbcr/gosree/cap"
func mutate(x *int) { *x = 1 }
func PassRefToMut(p cap.Ref[int]) int {
	v := *p
	mutate(p)
	return v + *p
}`,
			wantSubstr:  "cannot pass read-only Ref parameter to non-read-only callee mutate",
			violatedFn:  "PassRefToMut",
			violatedArg: "p",
		},
		{
			name: "imm_field_write",
			src: `package bad
import "github.com/bharathvbcr/gosree/cap"
type Cfg struct{ Port int }
func MutateImm(c cap.Imm[Cfg]) int {
	a := c.Port
	c.Port = 8080
	return a + c.Port
}`,
			wantSubstr:  "cannot mutate read-only Imm parameter",
			violatedFn:  "MutateImm",
			violatedArg: "c",
		},
		{
			name: "imm_passed_to_unverified_callee",
			src: `package bad
import "github.com/bharathvbcr/gosree/cap"
type Cfg struct{ Port int }
func tweak(c *Cfg) { c.Port = 0 }
func LeakImm(c cap.Imm[Cfg]) int {
	a := c.Port
	tweak(c)
	return a + c.Port
}`,
			wantSubstr:  "cannot pass read-only Imm parameter to non-read-only callee tweak",
			violatedFn:  "LeakImm",
			violatedArg: "c",
		},
		{
			name: "mut_escapes_to_global",
			src: `package bad
import "github.com/bharathvbcr/gosree/cap"
var sink *int
func EscapeMut(p cap.Mut[int]) {
	sink = p
}`,
			wantSubstr:  "non-escaping Mut parameter escapes to package global sink",
			violatedFn:  "EscapeMut",
			violatedArg: "p",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := CompilePackage("bad", map[string]string{"bad.go": tc.src}, DefaultConfig())
			if err != nil {
				t.Fatalf("CompilePackage returned unexpected fatal error: %v", err)
			}
			if !res.HasErrors() {
				t.Fatalf("expected compile-time contract violation error containing %q, got none", tc.wantSubstr)
			}

			found := false
			for _, ce := range res.Errors {
				if strings.Contains(ce.Error(), tc.wantSubstr) {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("errors %v did not contain %q", res.Errors, tc.wantSubstr)
			}

			// Soundness guardrail: violated parameter MUST NOT be verified or optimized.
			fn := res.IR.FuncBySym[tc.violatedFn]
			if fn == nil {
				t.Fatalf("missing IRFunc %s", tc.violatedFn)
			}
			for _, p := range fn.Params {
				if p.Name != tc.violatedArg {
					continue
				}
				if p.Verified {
					t.Errorf("violated param %s.%s must have Verified=false", tc.violatedFn, p.Name)
				}
				if p.Optimized {
					t.Errorf("violated param %s.%s must have Optimized=false", tc.violatedFn, p.Name)
				}
				if !p.Escapes {
					t.Errorf("violated param %s.%s must remain conservatively Escapes=true", tc.violatedFn, p.Name)
				}
			}
			if res.Escape.NoEscapeParams != 0 || res.Escape.StackAllocsRetained != 0 {
				t.Errorf("escape pass must not optimize violated package: %+v", res.Escape)
			}
			if res.SSA.ReadOnlyParams != 0 || res.SSA.LoadsEliminated != 0 || res.SSA.LoadsHoisted != 0 {
				t.Errorf("ssa pass must not optimize violated package: %+v", res.SSA)
			}
		})
	}
}

func TestImmAllowsSharingWhileEnforcingReadOnly(t *testing.T) {
	src := `package sample

import "github.com/bharathvbcr/gosree/cap"

type Config struct {
	Host string
	Port int
}

func ShareImm(c cap.Imm[Config]) (*Config, int) {
	p1 := c.Port
	p2 := c.Port
	return c, p1 + p2
}
`
	res, err := CompilePackage("sample", map[string]string{"sample.go": src}, DefaultConfig())
	if err != nil {
		t.Fatalf("CompilePackage failed: %v", err)
	}
	if res.HasErrors() {
		t.Fatalf("Imm[T] should allow sharing/returning without mutation, got errors: %v", res.Errors)
	}
	if res.SSA.ReadOnlyParams != 1 || res.SSA.LoadsEliminated != 1 {
		t.Fatalf("expected verified Imm[T] read-only load elimination, got %+v", res.SSA)
	}
	// Imm is shareable (not stack-confined), so Escape.NoEscapeParams stays 0.
	if res.Escape.NoEscapeParams != 0 {
		t.Fatalf("Imm[T] should not set FlagNoEscape, got %+v", res.Escape)
	}
}

func BenchmarkCompileBridgePipeline(b *testing.B) {
	src := `package bench

import "github.com/bharathvbcr/gosree/cap"

type Record struct {
	Key   int
	Value int
}

func ReadRecord(r cap.Ref[Record], n int) int {
	acc := r.Key
	for i := 0; i < n; i++ {
		acc += r.Value
	}
	return acc + r.Key
}

func Caller() int {
	rec := Record{Key: 7, Value: 11}
	return ReadRecord(cap.Borrow(&rec), 16)
}
`
	files := map[string]string{"bench.go": src}
	cfg := DefaultConfig()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := CompilePackage("bench", files, cfg)
		if err != nil || res.HasErrors() {
			b.Fatalf("unexpected error: %v %v", err, res.Errors)
		}
	}
}
