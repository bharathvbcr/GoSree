package borrow_test

import (
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"

	"github.com/bharathvbcr/gosree/passes/borrow"
)

func collectBorrow002Funcs(t *testing.T, src string) map[string]int {
	t.Helper()
	pkgs := loadBorrowTempModule(t, map[string]string{"p/p.go": src})
	g, err := checker.Analyze([]*analysis.Analyzer{borrow.Analyzer}, pkgs, nil)
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	// Map line -> enclosing function name.
	lines := strings.Split(src, "\n")
	funcAtLine := make([]string, len(lines)+1)
	curFunc := ""
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "func ") {
			rest := strings.TrimPrefix(trimmed, "func ")
			if idx := strings.IndexAny(rest, "(["); idx > 0 {
				curFunc = strings.TrimSpace(rest[:idx])
			}
		}
		funcAtLine[i+1] = curFunc
	}

	counts := map[string]int{}
	for _, act := range g.Roots {
		for _, d := range act.Diagnostics {
			if strings.HasPrefix(d.Message, "BORROW002:") {
				ln := act.Package.Fset.Position(d.Pos).Line
				fn := ""
				if ln >= 1 && ln < len(funcAtLine) {
					fn = funcAtLine[ln]
				}
				counts[fn]++
			}
		}
	}
	return counts
}

func TestAliasBorrow002ThroughNewSSACases(t *testing.T) {
	src := `package p

import "github.com/bharathvbcr/gosree/cap"

type Reader interface{ Read() }
type ReadWriter interface {
	Read()
	Write()
}
type Box struct{ V int }

func (*Box) Read()  {}
func (*Box) Write() {}

func conflictMakeInterfaceTypeAssert() {
	val := 42
	var iface any
	iface = &val
	p, _ := iface.(*int)
	b1 := cap.BorrowMut(&val)
	b2 := cap.BorrowRob(p)
	_, _ = *b1, *b2
}

func conflictChangeInterfaceTypeAssert() {
	val := Box{V: 1}
	var rw ReadWriter = &val
	var r Reader = rw
	p := r.(*Box)
	b1 := cap.BorrowMut(&val)
	b2 := cap.BorrowMut(p)
	_, _ = *b1, *b2
}

func conflictMapUpdateLookup() {
	val := 42
	m := make(map[int]*int)
	m[0] = &val
	p := m[0]
	b1 := cap.BorrowMut(&val)
	b2 := cap.BorrowMut(p)
	_, _ = *b1, *b2
}

func conflictMapRangeNextExtract() {
	val := 42
	m := make(map[int]*int)
	m[0] = &val
	for _, p := range m {
		b1 := cap.BorrowMut(&val)
		b2 := cap.BorrowRob(p)
		_, _ = *b1, *b2
	}
}

func cleanCapturedTogether(p *int) {
	val := 42
	cl := func() {
		_ = val
		_ = p
	}
	_ = cl
	b1 := cap.BorrowMut(&val)
	b2 := cap.BorrowMut(&p)
	_, _ = *b1, *b2
}

func conflictSliceToArrayPointer() {
	val := 42
	s := []*int{&val}
	ap := (*[1]*int)(s)
	p := ap[0]
	b1 := cap.BorrowMut(&val)
	b2 := cap.BorrowMut(p)
	_, _ = *b1, *b2
}

func conflictTwoNamesOnePointer() {
	val := 42
	p, q := &val, &val
	b1 := cap.BorrowMut(p)
	b2 := cap.BorrowMut(q)
	_, _ = *b1, *b2
}

type pair struct{ l, r *int }

func show(...any) {}

func cleanTwoFields(s *pair) {
	l, r := s.l, s.r
	b1 := cap.BorrowMut(l)
	b2 := cap.BorrowMut(r)
	*b1, *b2 = 1, 2
}

func cleanTwoInOneSlice() {
	l, r := new(int), new(int)
	_ = []*int{l, r}
	b1 := cap.BorrowMut(l)
	b2 := cap.BorrowMut(r)
	*b1, *b2 = 1, 2
}

func cleanTwoPassedTogether() {
	l, r := new(int), new(int)
	show(l, r)
	b1 := cap.BorrowMut(l)
	b2 := cap.BorrowMut(r)
	*b1, *b2 = 1, 2
}

func cleanTwoMapKeys(m map[string]*int) {
	l, r := m["l"], m["r"]
	b1 := cap.BorrowMut(l)
	b2 := cap.BorrowMut(r)
	*b1, *b2 = 1, 2
}

func cleanTwoLocalMapKeys() {
	x, y := 1, 2
	m := map[string]*int{"l": &x, "r": &y}
	l, r := m["l"], m["r"]
	b1 := cap.BorrowMut(l)
	b2 := cap.BorrowMut(r)
	*b1, *b2 = 1, 2
}

func cleanTwoCaptured() {
	l, r := new(int), new(int)
	func() { *l = *r }()
	b1 := cap.BorrowMut(l)
	b2 := cap.BorrowMut(r)
	*b1, *b2 = 1, 2
}

func cleanDisjointMapAndLocal() {
	a := 1
	b := 2
	m := make(map[int]*int)
	m[0] = &a
	p := m[0]
	b1 := cap.BorrowMut(&b)
	b2 := cap.BorrowMut(p)
	_, _ = *b1, *b2
}

func cleanSequentialInterfaceBorrows() {
	val := 42
	var iface any
	iface = &val
	p := iface.(*int)
	b1 := cap.BorrowMut(&val)
	_ = *b1
	b2 := cap.BorrowMut(p)
	_ = *b2
}
`
	counts := collectBorrow002Funcs(t, src)

	wantConflict := []string{
		"conflictMakeInterfaceTypeAssert",
		"conflictChangeInterfaceTypeAssert",
		"conflictMapUpdateLookup",
		"conflictMapRangeNextExtract",
		"conflictSliceToArrayPointer",
		"conflictTwoNamesOnePointer",
	}
	for _, fn := range wantConflict {
		if counts[fn] == 0 {
			t.Errorf("%s: expected BORROW002 diagnostic, got none", fn)
		}
	}

	wantClean := []string{
		"cleanCapturedTogether",
		"cleanTwoFields",
		"cleanTwoInOneSlice",
		"cleanTwoPassedTogether",
		"cleanTwoMapKeys",
		"cleanTwoLocalMapKeys",
		"cleanTwoCaptured",
		"cleanDisjointMapAndLocal",
		"cleanSequentialInterfaceBorrows",
	}
	for _, fn := range wantClean {
		if counts[fn] != 0 {
			t.Errorf("%s: expected 0 BORROW002 diagnostics, got %d", fn, counts[fn])
		}
	}
}
