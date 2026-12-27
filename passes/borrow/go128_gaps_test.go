package borrow_test

import (
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"

	"github.com/bharathvbcr/gosree/passes/borrow"
)

func analyzeBorrowSource(t *testing.T, src string) map[int][]string {
	t.Helper()
	pkgs := loadBorrowTempModule(t, map[string]string{"p/p.go": src})
	g, err := checker.Analyze([]*analysis.Analyzer{borrow.Analyzer}, pkgs, nil)
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	byLine := map[int][]string{}
	for _, act := range g.Roots {
		for _, d := range act.Diagnostics {
			ln := act.Package.Fset.Position(d.Pos).Line
			byLine[ln] = append(byLine[ln], d.Message)
		}
	}
	return byLine
}

func TestSliceToArrayPointerAndMultiConvertBorrowStorage(t *testing.T) {
	src := `package p

import "github.com/bharathvbcr/gosree/cap"

var globalSlice []*int

// globalRoot through *ssa.SliceToArrayPointer
func EscapeViaSliceToArrayPtrGlobal(b cap.Mut[int]) {
	(*[1]*int)(globalSlice)[0] = b
}

// globalRoot through *ssa.MultiConvert (generic slice to array pointer with union constraint)
type MyIntPtrSlice []*int

func storeGeneric[S []*int | MyIntPtrSlice](s S, b cap.Mut[int]) {
	(*[1]*int)(s)[0] = b
}

func EscapeViaMultiConvertGlobal(b cap.Mut[int]) {
	storeGeneric(globalSlice, b)
}

// isDerivedFrom through *ssa.SliceToArrayPointer
type Holder struct{ p *int }

type MyHolderSlice []Holder

var globalHolder Holder

func EscapeDerivedSliceToArrayPtr(b cap.Mut[int]) {
	s := []Holder{{p: b}}
	arr := (*[1]Holder)(s)
	globalHolder = arr[0]
}

// isDerivedFrom through *ssa.MultiConvert
func firstElem[S []Holder | MyHolderSlice](s S) Holder {
	arr := (*[1]Holder)(s)
	return arr[0]
}

func EscapeDerivedMultiConvert(b cap.Mut[int]) {
	s := []Holder{{p: b}}
	globalHolder = firstElem(s)
}
`
	byLine := analyzeBorrowSource(t, src)
	if len(byLine[9]) == 0 || !strings.HasPrefix(byLine[9][0], "BORROW001:") {
		t.Errorf("line 9 (SliceToArrayPointer globalRoot): expected BORROW001, got %v", byLine)
	}
	if len(byLine[16]) == 0 || !strings.HasPrefix(byLine[16][0], "BORROW001:") {
		t.Errorf("line 16 (MultiConvert): expected BORROW001, got %v", byLine)
	}
	if len(byLine[31]) == 0 && len(byLine[33]) == 0 {
		t.Errorf("lines 31/33 (SliceToArrayPointer isDerivedFrom): expected BORROW001, got %v", byLine)
	}
	if len(byLine[43]) == 0 && len(byLine[44]) == 0 {
		t.Errorf("lines 43/44 (MultiConvert isDerivedFrom): expected BORROW001, got %v", byLine)
	}
}

func TestPromotedStructLiteralKeys(t *testing.T) {
	src := `package p

import "github.com/bharathvbcr/gosree/cap"

type Inner struct {
	A any
	P *int
}

type Outer struct {
	Inner
}

var globalOuter Outer

func BoxPromotedKey(b cap.Mut[int]) {
	o := Outer{A: b}
	_ = o
}

func EscapePromotedKey(b cap.Mut[int]) {
	globalOuter = Outer{P: b}
}
`
	byLine := analyzeBorrowSource(t, src)
	for _, tc := range []struct {
		line int
		desc string
	}{
		{17, "BoxPromotedKey"},
		{22, "EscapePromotedKey"},
	} {
		msgs := byLine[tc.line]
		if len(msgs) == 0 || !strings.HasPrefix(msgs[0], "BORROW001:") {
			t.Errorf("line %d (%s): expected BORROW001, got %v (all: %v)", tc.line, tc.desc, msgs, byLine)
		}
	}
}
