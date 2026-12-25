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

// TestGenericConversionCopies: a conversion that copies its operand for every type the type
// parameters allow gives a value that is not the borrow, wherever it is put.
func TestGenericConversionCopies(t *testing.T) {
	runBorrowSource(t, `package conv

type Num interface{ ~int | ~int32 | ~float64 }

type Hist struct {
	Last  float64
	All   []float64
	M     map[int]float64
	Name  string
	Pair  [2]*int
	Bytes [2]byte
}

var (
	last float64
	pair [2]*int
)

//gosree:mub b
func Global[T Num](b *T) { last = float64(*b) }

//gosree:mub b
func Field[T ~int | ~float64](h *Hist, b *T) { h.Last = float64(*b) }

//gosree:mub b
func Append[T Num](h *Hist, b *T) { h.All = append(h.All, float64(*b)) }

//gosree:mub b
func Map[T Num](h *Hist, b *T) { h.M[0] = float64(*b) }

//gosree:mub b
func Send[T Num](ch chan float64, b *T) { ch <- float64(*b) }

//gosree:mub b
func Box[T Num](b *T) any { return float64(*b) }

//gosree:mub b
func Spawn[T Num](b *T) {
	x := float64(*b)
	go func(f float64) { println(f) }(x)
}

//gosree:mub b
func ByValue[T Num](h *Hist, b T) { h.Last = float64(b) }

//gosree:rob b
func ReadOnly[T Num](h *Hist, b *T) { h.Last = float64(*b) }

// Every term converts the same way here, so the SSA has a Convert or a ChangeType.
//
//gosree:mub b
func OneKind[T ~int32 | ~int64](h *Hist, b *T) { h.Last = float64(*b) }

//gosree:mub b
func SameType[T ~float64](h *Hist, b *T) { h.Last = float64(*b) }

// The result is a type parameter too.
//
//gosree:mub b
func ToParam[T, U Num](ch chan U, b *T) U {
	ch <- U(*b)
	return U(*b)
}

//gosree:mub b
func FromPlain[U Num](b int, ch chan U) { ch <- U(b) }

//gosree:mub b
func NumberOrString[T ~int32 | ~int64, U ~int | ~string](ch chan U, b *T) { ch <- U(*b) }

// Either way round, a string's bytes are copied.
//
//gosree:mub b
func ToString[S ~string | ~[]byte](h *Hist, b S) { h.Name = string(b) }

//gosree:mub b
func ToStringParam[S ~[]byte | ~[]rune, U ~string](ch chan U, b S) { ch <- U(b) }

//gosree:mub b
func FromString[S ~string, U ~[]byte | ~[]rune](ch chan U, b S) { ch <- U(b) }

// The type set is the intersection of the two lines: no slice is left in it.
//
//gosree:mub b
func Intersection[S interface {
	~string | ~[]byte
	~string | ~int
}](ch chan S, b string) { ch <- S(b) }

type loose interface{ ~int | ~float64 }

//gosree:mub b
func Nested[T interface{ loose | ~uint8 }](h *Hist, b *T) { h.Last = float64(*b) }

// A slice converted to an array: the elements are copied, as in [2]T{b[0], b[1]}.
//
//gosree:mub b
func Array[T any](b []T) [2]T { return [2]T(b) }

//gosree:mub b
func ArrayByHand[T any](b []T) [2]T { return [2]T{b[0], b[1]} }

//gosree:mub b
func ArrayOfPointers(b []*int) [2]*int { return [2]*int(b) }

//gosree:mub b
func ArrayGlobal(b []*int) { pair = [2]*int(b) }

//gosree:mub b
func ArrayField(h *Hist, b []*int) { h.Pair = [2]*int(b) }

//gosree:mub b
func ArraySend[T any](ch chan [2]T, b []T) { ch <- [2]T(b) }

//gosree:mub b
func ArrayThroughPointer(b []*int) [2]*int {
	p := (*[2]*int)(b)
	return *p
}

//gosree:mub b
func ArrayThroughPhi(b, c []*int, first bool) [2]*int {
	p := (*[2]*int)(b)
	if first {
		p = (*[2]*int)(c)
	}
	return *p
}

//gosree:mub b
func ArrayParam[A [2]*int | [3]*int](ch chan A, b []*int) { ch <- A(b) }

//gosree:mub b
func ArrayOrEmpty[A [0]*int | [2]*int](ch chan A, b []*int) { ch <- A(b) }

//gosree:mub b
func ArrayOrSlice[S ~[]byte | ~[2]byte](h *Hist, b S) { h.Bytes = [2]byte(b) }
`)
}

// TestGenericConversionAliases: a conversion that yields the operand's own memory for one of the
// types the type parameters allow is still the borrow.
func TestGenericConversionAliases(t *testing.T) {
	runBorrowSource(t, `package conv

import "unsafe"

type sink struct {
	bytes []byte
	ints  []int
	arr   *[2]int
	ptr   *int
	raw   unsafe.Pointer
	addr  uintptr
	pair  [2]*int
}

//gosree:mub b
func StringOrBytes[S ~string | ~[]byte](h *sink, b S) {
	h.bytes = []byte(b) // want "BORROW001"
}

//gosree:mub b
func BytesToParam[U ~string | ~[]byte](ch chan U, b []byte) {
	ch <- U(b) // want "BORROW001"
}

//gosree:mub b
func ParamToParam[S, U ~string | ~[]byte](ch chan U, b S) {
	ch <- U(b) // want "BORROW001"
}

//gosree:mub b
func SendBytes[S ~string | ~[]byte](ch chan []byte, b S) {
	ch <- []byte(b) // want "BORROW001"
}

//gosree:mub b
func SliceOrArrayPointer[S ~[]int | ~*[2]int](h *sink, b S) {
	h.arr = (*[2]int)(b) // want "BORROW001"
}

//gosree:mub b
func ToArrayOrPointer[A [2]int | *[2]int](ch chan A, b []int) {
	ch <- A(b) // want "BORROW001"
}

//gosree:mub b
func ToArrayPointers[A *[2]int | *[3]int](ch chan A, b []int) {
	ch <- A(b) // want "BORROW001"
}

//gosree:mub b
func ToEmptyOrPointer[A *[0]int | *[2]int](ch chan A, b []int) {
	ch <- A(b) // want "BORROW001"
}

type P *int
type Q *int

//gosree:mub b
func Pointers[T P | Q | *int](h *sink, b T) {
	h.ptr = (*int)(b) // want "BORROW001"
}

//gosree:mub b
func Slices[T ~[]int](h *sink, b T) {
	h.ints = []int(b) // want "BORROW001"
}

//gosree:mub b
func RawPointer[T ~*int | ~unsafe.Pointer](h *sink, b T) {
	h.raw = unsafe.Pointer(b) // want "BORROW001"
}

//gosree:mub b
func Address[T ~uintptr | ~unsafe.Pointer](h *sink, b T) {
	h.addr = uintptr(b) // want "BORROW001"
}

// An array value of pointers is the borrowed value itself, not elements copied out of a slice.
//
//gosree:mub b
func ArrayValue[T ~[2]*int | ~[]*int](h *sink, b T) {
	h.pair = [2]*int(b) // want "BORROW001"
}

//gosree:mub b
func ArrayBorrow(b *[2]*int) [2]*int {
	return *b // want "BORROW001"
}

type view struct{ s []*int }

// Taking elements out of a slice kept in a local struct is reported in every spelling.
//
//gosree:mub b
func HeldElement(b []*int) *int {
	v := view{s: b}
	return v.s[0] // want "BORROW001" "BORROW004"
}

//gosree:mub b
func HeldArray(b []*int) [2]*int {
	v := view{s: b}
	return [2]*int(v.s) // want "BORROW001"
}

//gosree:mub b
func HeldArrayParam[A [0]*int | [2]*int](ch chan A, b []*int) {
	v := view{s: b}
	ch <- A(v.s) // want "BORROW001"
}
`)
}

func runBorrowSource(t *testing.T, src string) {
	t.Helper()
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{"conv/conv.go": src})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, borrow.Analyzer, "conv")
}
