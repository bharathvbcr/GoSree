package ownership_test

import (
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

func TestTraceImmAddrSliceToArrayPointerAndMultiConvert(t *testing.T) {
	src := `package p

//gosree:imm
type ImmArr struct {
	data [4]int
}

func MutateViaSliceToArrayPointer(x *ImmArr) {
	p := (*[2]int)(x.data[:])
	p[0] = 42
}

type MySlice []int

func writeThroughMultiConvert[S []int | MySlice](s S) {
	p := (*[2]int)(s)
	p[0] = 99
}

func CallMultiConvertSliceOnImm(x *ImmArr) {
	writeThroughMultiConvert(x.data[:])
}

type ImmPtrA *ImmArr
type ImmPtrB *ImmArr

func writeThroughMultiConvertPtr[P ImmPtrA | ImmPtrB](p P) {
	(*ImmArr)(p).data[0] = 7
}

func CallMultiConvertPtrOnImm(x *ImmArr) {
	writeThroughMultiConvertPtr(ImmPtrA(x))
}
`
	pkgs := loadTempModule(t, "1.27", map[string]string{"p/p.go": src})
	g, err := checker.Analyze([]*analysis.Analyzer{ownership.Analyzer}, pkgs, nil)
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
	hasSAFE005 := func(msgs []string) bool {
		for _, m := range msgs {
			if strings.HasPrefix(m, "SAFE005:") {
				return true
			}
		}
		return false
	}

	if !hasSAFE005(byLine[10]) {
		t.Errorf("line 10 (SliceToArrayPointer write to //gosree:imm): expected SAFE005, got %v", byLine)
	}
	if !hasSAFE005(byLine[17]) && !hasSAFE005(byLine[21]) {
		t.Errorf("lines 17/21 (MultiConvert slice-to-array-pointer write to //gosree:imm): expected SAFE005, got %v", byLine)
	}
	if !hasSAFE005(byLine[28]) && !hasSAFE005(byLine[32]) {
		t.Errorf("lines 28/32 (MultiConvert pointer write to //gosree:imm): expected SAFE005, got %v", byLine)
	}
}
