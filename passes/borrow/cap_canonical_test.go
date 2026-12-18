package borrow_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/borrow"
)

const canonicalCapPkg = `package cap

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

func TestCanonicalCapNoFalsePositives(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"example.com/other/other.go": `package other

type Ref struct {
	ID int
}
`,
		"example.com/other/cap/cap.go": `package cap

type Mut[T any] = *T
type Ref[T any] = *T

func BorrowMut[T any](x *T) *T { return x }
func Move[T any](x T) T        { return x }
`,
		"casea/casea.go": `package casea

import (
	"example.com/other"
	fakecap "example.com/other/cap"
)

type Ref struct {
	Name string
}

type Holder struct {
	Local  Ref
	Remote other.Ref
	Fake   fakecap.Mut[int]
}

var GlobalRef Ref
var GlobalFake fakecap.Ref[int]

func Move[T any](x T) T { return x }

func Use(r Ref) Ref {
	x := 1
	p := fakecap.BorrowMut(&x)
	x = 2
	_ = p
	_ = Move(r)
	_ = fakecap.Move(&x)
	return r
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	analysistest.Run(t, dir, borrow.Analyzer, "casea")
}

func TestCanonicalCapAliasedAndDotImports(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"github.com/bharathvbcr/gosree/cap/cap.go": canonicalCapPkg,
		"aliased/aliased.go": `package aliased

import c "github.com/bharathvbcr/gosree/cap"

type Bad struct {
	f c.Mut[int] // want "BORROW001: struct field 'f' cannot have second-class borrow type"
}

var g c.Ref[int] // want "BORROW001: package variable 'g' cannot store second-class borrow"

func MoveWhileBorrowed() {
	x := 1
	b := c.BorrowMut(&x)
	_ = c.Move(x) // want "BORROW003: cannot move 'x' because it is borrowed"
	_ = *b
}
`,
		"dotimp/dotimp.go": `package dotimp

import . "github.com/bharathvbcr/gosree/cap"

type Bad struct {
	f Mut[int] // want "BORROW001: struct field 'f' cannot have second-class borrow type"
}

var g Ref[int] // want "BORROW001: package variable 'g' cannot store second-class borrow"

func MoveWhileBorrowed() {
	x := 1
	b := BorrowMut(&x)
	_ = Move(x) // want "BORROW003: cannot move 'x' because it is borrowed"
	_ = *b
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	analysistest.Run(t, dir, borrow.Analyzer, "aliased", "dotimp")
}
