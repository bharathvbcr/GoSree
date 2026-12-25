package borrow_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/borrow"
)

// TestSliceToArrayPointerAndMultiConvertBorrowEscape: a slice converted to an array pointer, or a
// value converted in a generic function, is still the borrow, unless the conversion copies.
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

type holder struct{ p *[2]int }

//gosree:mub b
func EscapeSliceToArrayPtrField(h *holder, b []int) {
	p := (*[2]int)(b)
	h.p = p // want "BORROW001"
}

//gosree:mub b
func EscapeSliceToArrayPtrSend(ch chan *[2]int, b []int) {
	p := (*[2]int)(b)
	ch <- p // want "BORROW001"
}

// Converting to an array copies the elements.
//
//gosree:mub b
func CopySliceToArray(b []int) [2]int {
	return [2]int(b)
}

//gosree:mub b
func ReadThroughArrayPtr(b []int) int {
	p := (*[2]int)(b)
	return p[0] + len(p)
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

// Converting a string copies its bytes, whichever type it is converted to.
//
//gosree:mub b
func CopyString[S string | []byte](b string, ch chan S) S {
	ch <- S(b)
	return S(b)
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, borrow.Analyzer, "conv")
}
