package borrow_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/borrow"
)

const canonicalCapSrc = `package cap

type Mut[T any] = *T
type Ref[T any] = *T
type Mub[T any] = *T
type Rob[T any] = *T
type Iso[T any] = *T
type Imm[T any] = *T

func Move[T any](x T) T           { return x }
func BorrowMut[T any](x *T) Mut[T] { return x }
func Borrow[T any](x *T) Ref[T]    { return x }
func BorrowRef[T any](x *T) Ref[T] { return x }
func BorrowMub[T any](x *T) Mub[T] { return x }
func BorrowRob[T any](x *T) Rob[T] { return x }
`

const decoyCapSrc = `package cap

type Mut[T any] = *T
type Ref[T any] = *T

func BorrowMut[T any](x *T) Mut[T] { return x }
func Borrow[T any](x *T) Ref[T]    { return x }
`

func TestStrictCapMarkersAndConversions(t *testing.T) {
	files := map[string]string{
		"github.com/bharathvbcr/gosree/cap/cap.go": canonicalCapSrc,
		"example.com/fake/cap/cap.go":              decoyCapSrc,
		"p/p.go": `package p

import (
	"github.com/bharathvbcr/gosree/cap"
	fakecap "example.com/fake/cap"
)

// Unrelated local types named Mut and Ref must NOT trigger BORROW001.
type Mut[T any] struct{ V *T }
type Ref[T any] *T

type SafeHolder struct {
	localMut Mut[int]
	localRef Ref[int]
	fakeMut  fakecap.Mut[int]
	fakeRef  fakecap.Ref[int]
}

var (
	GlobalLocalMut Mut[int]
	GlobalLocalRef Ref[int]
	GlobalFakeMut  fakecap.Mut[int]
)

// Canonical cap.Mut and user alias of cap.Mut MUST trigger BORROW001.
type MyMut[T any] = cap.Mut[T]

type BadHolder struct {
	realMut  cap.Mut[int] // want "BORROW001: struct field 'realMut' cannot have second-class borrow type"
	aliasMut MyMut[int]   // want "BORROW001: struct field 'aliasMut' cannot have second-class borrow type"
}

var GlobalAliasMut MyMut[int] // want "BORROW001: package variable 'GlobalAliasMut' cannot store second-class borrow"

// cap.Mut[T](&x) and cap.Ref[T](&x) type conversions must enforce borrow rules.
func convMutOwnerWrite() {
	x := 1
	b := cap.Mut[int](&x)
	x = 2 // want "BORROW003: cannot assign to 'x' because it is borrowed"
	*b = 3
}

func convRefOwnerWrite() {
	x := 1
	b := cap.Ref[int](&x)
	x = 2 // want "BORROW003: cannot assign to 'x' because it is borrowed"
	_ = *b
}

func convConflict() {
	x := 1
	b1 := cap.Mut[int](&x)
	b2 := cap.Ref[int](&x) // want "BORROW002: cannot borrow 'x' as read-only because it is also borrowed as mutable"
	*b1 = 2
	_ = *b2
}

// Decoy fake/cap.BorrowMut and fake/cap.Mut must NOT trigger borrow diagnostics.
func decoyNoNoise() {
	x := 1
	b1 := fakecap.BorrowMut(&x)
	b2 := fakecap.Mut[int](&x)
	x = 2
	*b1 = 3
	*b2 = 4
}
`,
	}

	dir, cleanup, err := analysistest.WriteFiles(files)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	analysistest.Run(t, dir, borrow.Analyzer, "p")
}
