package ownership_test

import (
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"

	"github.com/bharathvbcr/gosree/internal/sharedstd/checker"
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

// A conversion of a string copies its bytes, so writing the result writes neither the //gosree:imm
// value nor the package variable the string came from.
func TestStringMultiConvertIsACopy(t *testing.T) {
	src := `package p

//gosree:imm
type Imm struct {
	str string
}

var name = "abc"

func OfImm[S string | []byte](x *Imm) {
	b := []byte(S(x.str))
	b[0] = 1
}

func OfGlobal[S string | []byte]() {
	b := []byte(S(name))
	b[0] = 1
}

func copied[S string | []byte](s string) []byte { return []byte(S(s)) }

func ThroughParam() {
	b := copied[[]byte](name)
	b[0] = 1
}
`
	pkgs := loadTempModule(t, "1.27", map[string]string{"p/p.go": src})
	g, err := checker.Analyze([]*analysis.Analyzer{ownership.Analyzer}, pkgs, nil)
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	for _, act := range g.Roots {
		for _, d := range act.Diagnostics {
			t.Errorf("%s: %s", act.Package.Fset.Position(d.Pos), d.Message)
		}
	}
}

// Converting a slice to an array (not to an array pointer) copies the elements.
func TestSliceToArrayValueIsACopy(t *testing.T) {
	src := `package p

//gosree:imm
type Imm struct {
	data [4]int
}

func Direct(x *Imm) int {
	a := [2]int(x.data[:])
	a[0] = 1
	return a[0]
}
`
	pkgs := loadTempModule(t, "1.27", map[string]string{"p/p.go": src})
	g, err := checker.Analyze([]*analysis.Analyzer{ownership.Analyzer}, pkgs, nil)
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	for _, act := range g.Roots {
		for _, d := range act.Diagnostics {
			t.Errorf("%s: %s", act.Package.Fset.Position(d.Pos), d.Message)
		}
	}
}
