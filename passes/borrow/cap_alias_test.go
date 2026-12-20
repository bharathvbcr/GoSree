package borrow_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/borrow"
)

const canonicalCapForBorrow = `package cap

type Mut[T any] = *T
type Ref[T any] = *T
type Mub[T any] = *T
type Rob[T any] = *T
type Iso[T any] = *T
type Imm[T any] = *T

func Move[T any](x T) T { return x }
func BorrowMut[T any](x *T) Mut[T] { return x }
func Borrow[T any](x *T) Ref[T] { return x }
`

const fakeCapForBorrow = `package cap

type Mut[T any] = *T
type Ref[T any] = *T

func Move[T any](x T) T { return x }
func BorrowMut[T any](x *T) Mut[T] { return x }
`

func TestCanonicalCapAliasAndCollisionRegression(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"github.com/bharathvbcr/gosree/cap/cap.go": canonicalCapForBorrow,
		"example.com/fake/cap/cap.go":              fakeCapForBorrow,
		"capreg/capreg.go": `package capreg

import (
	"github.com/bharathvbcr/gosree/cap"
	fakecap "example.com/fake/cap"
)

// Colliding user types named Mut and Ref must NOT trigger BORROW001.
type Mut[T any] *T
type Ref[T any] *T

type SafeUserStruct struct {
	a Mut[int]
	b Ref[int]
	c fakecap.Mut[int]
	d fakecap.Ref[int]
}

var (
	SafeGlobalMut     Mut[int]
	SafeGlobalRef     Ref[int]
	SafeGlobalFakeMut fakecap.Mut[int]
)

// Nested aliases of canonical cap.Mut / cap.Ref MUST trigger BORROW001 in structs and globals.
type MyMutL1[T any] = cap.Mut[T]
type MyMutInt = MyMutL1[int]
type MyRefL1[T any] = cap.Ref[T]
type MyRefInt = MyRefL1[int]

type BadAliasedStruct struct {
	m MyMutInt // want "BORROW001: struct field 'm' cannot have second-class borrow type"
	r MyRefInt // want "BORROW001: struct field 'r' cannot have second-class borrow type"
}

var (
	BadGlobalMut MyMutInt // want "BORROW001: package variable 'BadGlobalMut' cannot store second-class borrow"
	BadGlobalRef MyRefInt // want "BORROW001: package variable 'BadGlobalRef' cannot store second-class borrow"
)

// cap.Mut[int](&x) and nested alias MyMutInt(&x) conversions MUST be enforced as mutable borrows.
func TestConversionsEnforced() {
	x := 1
	b1 := cap.Mut[int](&x)
	b2 := MyMutInt(&x) // want "BORROW002: cannot borrow 'x' as mutable more than once at a time"
	*b1 = 2
	*b2 = 3
}

func TestConversionOwnerInvalidation() {
	x := 1
	b := cap.Mut[int](&x)
	x = 2 // want "BORROW003: cannot assign to 'x' because it is borrowed"
	*b = 3
}

// Fake .../cap.Move must NOT be treated as cap.Move, whereas canonical cap.Move MUST.
func TestFakeVsCanonicalMove() {
	x := 1
	b := cap.BorrowMut(&x)
	_ = fakecap.Move(x)
	*b = 2

	y := 1
	by := cap.BorrowMut(&y)
	_ = cap.Move(y) // want "BORROW003: cannot move 'y' because it is borrowed"
	*by = 2
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	analysistest.Run(t, dir, borrow.Analyzer, "capreg")
}
