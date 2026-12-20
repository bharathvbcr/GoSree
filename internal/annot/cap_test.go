package annot_test

import (
	"go/types"
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/internal/annot"
)

const canonicalCapSrc = `package cap

type Mut[T any] = *T
type Ref[T any] = *T
type Mub[T any] = *T
type Rob[T any] = *T
type Iso[T any] = *T
type Imm[T any] = *T

func Move[T any](x T) T { return x }
func BorrowMut[T any](x *T) Mut[T] { return x }
func Borrow[T any](x *T) Ref[T] { return x }
func BorrowRef[T any](x *T) Ref[T] { return x }
func BorrowMub[T any](x *T) Mub[T] { return x }
func BorrowRob[T any](x *T) Rob[T] { return x }
`

const fakeCapSrc = `package cap

type Mut[T any] = *T
type Ref[T any] = *T
type Iso[T any] = *T
type Imm[T any] = *T

func Move[T any](x T) T { return x }
func BorrowMut[T any](x *T) Mut[T] { return x }
func Borrow[T any](x *T) Ref[T] { return x }
`

func TestCanonicalCapAliasResolution(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"github.com/bharathvbcr/gosree/cap/cap.go": canonicalCapSrc,
		"example.com/fake/cap/cap.go":              fakeCapSrc,
		"captest/captest.go": `package captest

import (
	"github.com/bharathvbcr/gosree/cap"
	fakecap "example.com/fake/cap"
)

type Job struct{ ID int }

// Nested user aliases of canonical cap.* types.
type OwnedL1[T any] = cap.Iso[T]
type OwnedJob = OwnedL1[Job]
type MutL1[T any] = cap.Mut[T]
type MutInt = MutL1[int]
type RefL1[T any] = cap.Ref[T]
type RefInt = RefL1[int]
type ImmL1[T any] = cap.Imm[T]
type ImmJob = ImmL1[Job]

// Colliding user symbols in this package must never be treated as cap markers.
type Mut[T any] = *T
type Ref[T any] = *T
type Iso[T any] = *T
type Imm[T any] = *T

// Interface method parameters (named and unnamed).
type Worker interface {
	Mutate(ifaceMut MutInt, ifaceRef RefInt)
	Consume(ifaceIso OwnedJob, ifaceImm ImmJob)
	Unnamed(cap.Mut[int], cap.Iso[Job], cap.Imm[Job])
}

func nestedAliases(pIso OwnedJob, pMut MutInt, pRef RefInt, pImm ImmJob) {
	_, _, _, _ = pIso, pMut, pRef, pImm
}

func conversions() {
	x := 1
	convMut := cap.Mut[int](&x)
	convRef := cap.Ref[int](&x)
	convNestedMut := MutInt(&x)
	j := &Job{}
	convImm := cap.Imm[Job](j)
	var varImm cap.Imm[Job] = j
	var varNestedImm ImmJob = j
	_, _, _, _, _, _ = convMut, convRef, convNestedMut, convImm, varImm, varNestedImm
}

func collidingSymbols(userMut Mut[int], userRef Ref[int], userIso Iso[Job], userImm Imm[Job],
	fakeMut fakecap.Mut[int], fakeRef fakecap.Ref[int], fakeIso fakecap.Iso[Job], fakeImm fakecap.Imm[Job]) {
	x := 1
	fakeBorrow := fakecap.BorrowMut(&x)
	fakeConv := fakecap.Mut[int](&x)
	localConv := Mut[int](&x)
	_, _, _, _, _, _, _, _, _, _, _ = userMut, userRef, userIso, userImm, fakeMut, fakeRef, fakeIso, fakeImm, fakeBorrow, fakeConv, localConv
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	results := analysistest.Run(t, dir, annot.Analyzer, "captest")
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	ix := results[0].Result.(*annot.Index)

	names := func(m map[*types.Var]bool) map[string]bool {
		out := map[string]bool{}
		for v := range m {
			if v.Name() != "" {
				out[v.Name()] = true
			}
		}
		return out
	}

	mub := names(ix.MubVars)
	rob := names(ix.RobVars)
	iso := names(ix.IsoVars)
	imm := names(ix.ImmVars)

	for _, want := range []string{"pMut", "ifaceMut", "convMut", "convNestedMut"} {
		if !mub[want] {
			t.Errorf("MubVars missing %q (got %v)", want, mub)
		}
	}
	for _, want := range []string{"pRef", "ifaceRef", "convRef"} {
		if !rob[want] {
			t.Errorf("RobVars missing %q (got %v)", want, rob)
		}
	}
	for _, want := range []string{"pIso", "ifaceIso"} {
		if !iso[want] {
			t.Errorf("IsoVars missing %q (got %v)", want, iso)
		}
	}
	for _, want := range []string{"pImm", "ifaceImm", "convImm", "varImm", "varNestedImm"} {
		if !imm[want] {
			t.Errorf("ImmVars missing %q (got %v)", want, imm)
		}
	}

	// Verify unnamed interface method parameters were also recorded (3 unnamed params: Mut, Iso, Imm).
	unnamedMub, unnamedIso, unnamedImm := 0, 0, 0
	for v := range ix.MubVars {
		if v.Name() == "" {
			unnamedMub++
		}
	}
	for v := range ix.IsoVars {
		if v.Name() == "" {
			unnamedIso++
		}
	}
	for v := range ix.ImmVars {
		if v.Name() == "" {
			unnamedImm++
		}
	}
	if unnamedMub != 1 || unnamedIso != 1 || unnamedImm != 1 {
		t.Errorf("unnamed interface params: got mub=%d iso=%d imm=%d, want 1,1,1", unnamedMub, unnamedIso, unnamedImm)
	}

	// Verify colliding user symbols and fake .../cap symbols are NEVER matched.
	for _, forbid := range []string{"userMut", "fakeMut", "fakeBorrow", "fakeConv", "localConv"} {
		if mub[forbid] {
			t.Errorf("MubVars unexpectedly matched colliding symbol %q", forbid)
		}
	}
	for _, forbid := range []string{"userRef", "fakeRef"} {
		if rob[forbid] {
			t.Errorf("RobVars unexpectedly matched colliding symbol %q", forbid)
		}
	}
	for _, forbid := range []string{"userIso", "fakeIso"} {
		if iso[forbid] {
			t.Errorf("IsoVars unexpectedly matched colliding symbol %q", forbid)
		}
	}
	for _, forbid := range []string{"userImm", "fakeImm"} {
		if imm[forbid] {
			t.Errorf("ImmVars unexpectedly matched colliding symbol %q", forbid)
		}
	}
}
