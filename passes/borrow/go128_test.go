package borrow_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/borrow"
)

func TestSliceToArrayPointerAndMultiConvertBorrowEscape(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"conv/conv.go": `package conv

var globalArr *[2]int

//gosree:mub b
func EscapeSliceToArrayPtrReturn(b []int) *[2]int {
	p := (*[2]int)(b)
	return p // want "BORROW001"
}

//gosree:mub b
func EscapeSliceToArrayPtrGlobal(b []int) {
	p := (*[2]int)(b)
	globalArr = p // want "BORROW001"
}

type PtrA *int
type PtrB *int

//gosree:mub b
func EscapeMultiConvertReturn[T PtrA | PtrB](b T) *int {
	p := (*int)(b)
	return p // want "BORROW001"
}

var globalPtr *int

//gosree:mub b
func EscapeMultiConvertGlobal[T PtrA | PtrB](b T) {
	p := (*int)(b)
	globalPtr = p // want "BORROW001"
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, borrow.Analyzer, "conv")
}

func TestPromotedStructLitKeys(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"litkeys/litkeys.go": `package litkeys

type Inner struct {
	Box any
	Ptr *int
}

type Outer struct {
	Inner
}

//gosree:mub b
func PromotedInterfaceBox(b *int) {
	_ = Outer{Box: b} // want "BORROW001"
}

//gosree:mub b
func PromotedFieldEscapeReturn(b *int) Outer {
	return Outer{Ptr: b} // want "BORROW001"
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, borrow.Analyzer, "litkeys")
}
