package ownership

import (
	"go/types"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/buildssa"
	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
)

func TestNonDereferencingUses(t *testing.T) {
	const src = `package p

type holder struct {
	x int
}

func (h *holder) Foo() { // want Foo:"ownership summary"
	h.x++
}

func (h holder) Bar() int { // want Bar:"ownership summary"
	return h.x
}

// --- Safe non-dereferencing post-transfer uses ---

func safeSliceLen() {
	ch := make(chan bool, 1)
	a := make([]int, 10)
	go func() {
		a[0] = 1
		ch <- true
	}()
	_ = len(a)
	<-ch
}

func safeSliceCap() {
	ch := make(chan bool, 1)
	a := make([]int, 10)
	go func() {
		a[0] = 1
		ch <- true
	}()
	_ = cap(a)
	<-ch
}

func safeSliceLenCap() {
	ch := make(chan bool, 1)
	a := make([]struct{}, 10)
	go func() {
		_ = len(a)
		ch <- true
	}()
	_ = cap(a)
	<-ch
}

func safeResliceUnused() {
	ch := make(chan bool, 1)
	a := make([]float64, 10)
	go func() {
		a[2] = 1.0
		ch <- true
	}()
	_ = a[5:10]
	<-ch
}

func safeResliceLenChained() {
	ch := make(chan bool, 1)
	a := make([]float64, 10)
	go func() {
		a[2] = 1.0
		ch <- true
	}()
	_ = len(a[5:10])
	<-ch
}

func safeRangeIndexOnly() {
	ch := make(chan bool, 1)
	s := make([]int, 10)
	go func() {
		s[3] = 3
		ch <- true
	}()
	for range s {
	}
	<-ch
}

func safeRangeIndexOnlyAppend() {
	ch := make(chan bool, 1)
	s := make([]int, 10)
	go func() {
		_ = append(s, 3)
		ch <- true
	}()
	for range s {
	}
	<-ch
}

func safeMethodValueUnused() {
	ch := make(chan bool, 1)
	i := holder{}
	go func() {
		i = holder{x: 1}
		ch <- true
	}()
	_ = i.Foo
	<-ch
}

func safeChannelTransferSliceMeta(ch chan []int) {
	a := make([]int, 10)
	ch <- a
	_ = len(a)
	_ = cap(a)
	_ = a[2:5]
	for range a {
	}
}

func safeChannelTransferInInlinedClosure(ch chan []int) {
	a := make([]int, 10)
	run := func(s []int) {
		ch <- s
		_ = len(s)
		_ = cap(s)
		_ = s[2:5]
	}
	run(a)
}

// --- Soundness counterparts that MUST still report SAFE003 ---

func raceMapLen() {
	ch := make(chan bool, 1)
	m := make(map[string]int)
	go func() {
		m["a"] = 1
		ch <- true
	}()
	_ = len(m) // want "SAFE003"
	<-ch
}

func raceMapLenDirect(ch chan map[string]int) {
	m := make(map[string]int)
	ch <- m
	_ = len(m) // want "SAFE003"
}

func raceResliceAndWrite() {
	ch := make(chan bool, 1)
	a := make([]int, 10)
	go func() {
		a[2] = 1
		ch <- true
	}()
	b := a[5:10] // want "SAFE003"
	b[0] = 2
	<-ch
}

func raceResliceAndWriteDirect(ch chan []int) {
	a := make([]int, 10)
	ch <- a
	b := a[5:10] // want "SAFE003"
	b[0] = 2
}

func raceResliceReassign() {
	ch := make(chan bool, 1)
	a := make([]float64, 10)
	go func() {
		a[2] = 1.0
		ch <- true
	}()
	a = a[5:10] // want "SAFE003"
	<-ch
}

func raceAppendLen() {
	ch := make(chan bool, 1)
	a := make([]int, 0, 10)
	go func() {
		a = append(a, 1)
		ch <- true
	}()
	_ = len(a) // want "SAFE003"
	<-ch
}

func raceAppendCap() {
	ch := make(chan bool, 1)
	a := make([]int, 0, 10)
	go func() {
		a = append(a, 1)
		ch <- true
	}()
	_ = cap(a) // want "SAFE003"
	<-ch
}

func raceRangeValue() {
	ch := make(chan bool, 1)
	s := make([]int, 10)
	go func() {
		s[3] = 3
		ch <- true
	}()
	for _, v := range s { // want "SAFE003"
		_ = v
	}
	<-ch
}

func raceRangeAppendReassign() {
	ch := make(chan bool, 1)
	s := make([]int, 10)
	go func() {
		s = append(s, 3)
		ch <- true
	}()
	for range s { // want "SAFE003"
	}
	<-ch
}

func raceLoopReassignSliceCell() {
	var a []int
	for range 2 {
		a = make([]int, 10)
		go func() {
			a[0] = 1
		}()
		_ = len(a) // want "SAFE003"
	}
}

func raceMethodValueCalled() {
	ch := make(chan bool, 1)
	i := holder{}
	go func() {
		i = holder{x: 1}
		ch <- true
	}()
	f := i.Foo // want "SAFE003"
	f()
	<-ch
}

func raceMethodValueEscaped(out chan func()) {
	ch := make(chan bool, 1)
	i := holder{}
	go func() {
		i = holder{x: 1}
		ch <- true
	}()
	f := i.Foo // want "SAFE003"
	out <- f
	<-ch
}

func raceValueReceiverMethodValue() {
	ch := make(chan bool, 1)
	i := holder{}
	go func() {
		i = holder{x: 1}
		ch <- true
	}()
	_ = i.Bar // want "SAFE003"
	<-ch
}
`
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"p/p.go": src,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "p")
}

// TestIsNonDereferencingUseBuiltinTypes directly verifies that builtin len/cap is only classified
// as non-dereferencing for slice and array values, never for maps or pointer-to-array values.
func TestIsNonDereferencingUseBuiltinTypes(t *testing.T) {
	const src = `package b
func f(s []int, m map[int]int) (int, int) { return len(s) + len(m), cap(s) }
`
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{"b/b.go": src})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	var lenB, capB *ssa.Builtin
	inspector := &analysis.Analyzer{
		Name:     "findbuiltins",
		Doc:      "finds len and cap builtins",
		Requires: []*analysis.Analyzer{buildssa.Analyzer},
		Run: func(pass *analysis.Pass) (any, error) {
			s := pass.ResultOf[buildssa.Analyzer].(*buildssa.SSA)
			for _, fn := range s.SrcFuncs {
				for _, b := range fn.Blocks {
					for _, ins := range b.Instrs {
						c, ok := ins.(*ssa.Call)
						if !ok {
							continue
						}
						if blt, ok := c.Call.Value.(*ssa.Builtin); ok {
							switch blt.Name() {
							case "len":
								lenB = blt
							case "cap":
								capB = blt
							}
						}
					}
				}
			}
			return nil, nil
		},
	}
	analysistest.Run(t, dir, inspector, "b")
	if lenB == nil || capB == nil {
		t.Fatalf("failed to locate builtins: len=%v cap=%v", lenB, capB)
	}

	intType := types.Typ[types.Int]
	cases := []struct {
		name string
		blt  *ssa.Builtin
		val  ssa.Value
		want bool
	}{
		{"len(slice)", lenB, ssa.NewConst(nil, types.NewSlice(intType)), true},
		{"cap(slice)", capB, ssa.NewConst(nil, types.NewSlice(intType)), true},
		{"len(array)", lenB, ssa.NewConst(nil, types.NewArray(intType, 4)), true},
		{"cap(array)", capB, ssa.NewConst(nil, types.NewArray(intType, 4)), true},
		{"len(ptr-to-array)", lenB, ssa.NewConst(nil, types.NewPointer(types.NewArray(intType, 4))), false},
		{"cap(ptr-to-array)", capB, ssa.NewConst(nil, types.NewPointer(types.NewArray(intType, 4))), false},
		{"len(map)", lenB, ssa.NewConst(nil, types.NewMap(intType, intType)), false},
	}
	for _, tc := range cases {
		call := &ssa.Call{
			Call: ssa.CallCommon{
				Value: tc.blt,
				Args:  []ssa.Value{tc.val},
			},
		}
		if got := isNonDereferencingUse(call, tc.val); got != tc.want {
			t.Errorf("%s: isNonDereferencingUse = %v, want %v", tc.name, got, tc.want)
		}
	}
}
