package borrow_test

import (
	"fmt"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"
	"golang.org/x/tools/go/analysis/checker"

	"github.com/bharathvbcr/gosree/passes/borrow"
)

func TestEngineUnifiedPlaceAndNLL(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"p/p.go": `package p

type Pair struct {
	A int
	B int
}

type Outer struct {
	In Pair
	C  int
}

type HasPtr struct {
	P *int
	V int
}

var globalIntPtr *int

// 1. Scoped BORROW004: idiomatic Go constructors and local pointer returns are clean.
func idiomaticConstructor() *Pair {
	p := Pair{A: 1, B: 2}
	return &p
}

func idiomaticScalarReturn() *int {
	x := 42
	return &x
}

func idiomaticFieldReturn() *int {
	p := Pair{A: 1, B: 2}
	return &p.A
}

// Explicit second-class borrow returned from function is still flagged as BORROW004.
func explicitBorrowReturn() *int {
	x := 42
	return &x /*gosree:rob*/ // want "BORROW004"
}

func explicitBorrowVarReturn() *int {
	x := 42
	b := &x //gosree:rob
	return b // want "BORROW001" "BORROW004"
}

// 2. Place-based disjoint struct field borrows.
func disjointStructFields() {
	var s Pair
	a := &s.A //gosree:mut
	b := &s.B //gosree:mut
	*a = 1
	*b = 2
}

func disjointNestedFields() {
	var o Outer
	a := &o.In.A //gosree:mut
	b := &o.In.B //gosree:mut
	c := &o.C    //gosree:mut
	*a = 1
	*b = 2
	*c = 3
}

func wholeAndFieldConflict() {
	var s Pair
	w := &s   //gosree:mut
	a := &s.A //gosree:mut // want "BORROW002"
	w.B = 1
	*a = 2
}

func nestedPrefixConflict() {
	var o Outer
	in := &o.In   //gosree:mut
	a := &o.In.A  //gosree:mut // want "BORROW002"
	in.B = 1
	*a = 2
}

func sameFieldConflict() {
	var s Pair
	a1 := &s.A //gosree:mut
	a2 := &s.A //gosree:mut // want "BORROW002"
	*a1 = 1
	*a2 = 2
}

func arrayElementsStillConflict() {
	var arr [2]int
	a := &arr[0] //gosree:mut
	b := &arr[1] //gosree:mut // want "BORROW002"
	*a = 1
	*b = 2
}

// 3. SSA def-use & CFG liveness: rebinding borrow variable ends prior loan.
func rebindBorrowEndsLoan() {
	x := 1
	y := 2
	b := &x //gosree:mut
	*b = 10
	b = &y
	*b = 20
	b2 := &x //gosree:mut
	*b2 = 30
}

// 4. CFG loop-carried liveness: loop-local reborrow passes; loop-carried escape fails.
func loopLocalReborrow(n int) {
	x := 0
	var b *int
	for i := 0; i < n; i++ {
		b = &x //gosree:mut
		*b = i
	}
}

func loopCarriedEscape(n int) {
	x := 0
	b := &x //gosree:mut
	var outer *int
	for i := 0; i < n; i++ {
		outer = b // want "BORROW002"
	}
	_ = outer
}

// 5. Post-borrow storage of owner address is allowed after borrow expiry.
func storeOwnerAfterBorrowExpires() {
	x := 10
	b := &x //gosree:mut
	*b = 20
	globalIntPtr = &x
}

func storeBorrowItselfRejected() {
	x := 10
	b := &x //gosree:mut
	globalIntPtr = b // want "BORROW001"
	*b = 20
}

// 6. Value-copy channel sends under rob vs mut vs aliasing types.
func valueCopyChannelSendUnderRob(chInt chan int, chPair chan Pair) {
	x := 42
	r := &x //gosree:rob
	chInt <- x
	_ = *r

	p := Pair{A: 1, B: 2}
	rp := &p //gosree:rob
	chPair <- p
	_ = rp.A
}

func valueCopyChannelSendUnderMut(chInt chan int) {
	x := 42
	m := &x //gosree:mut
	chInt <- x // want "BORROW003"
	*m = 43
}

func aliasingChannelSendUnderRob(chSlice chan []int, chPtr chan HasPtr) {
	s := []int{1, 2, 3}
	rs := &s[0] //gosree:rob
	chSlice <- s // want "BORROW003"
	_ = *rs

	v := 1
	h := HasPtr{P: &v, V: 2}
	rh := &h.V //gosree:rob
	chPtr <- h // want "BORROW003"
	_ = *rh
}

// 7. Scoped BORROW002 hatch suppression: unsafe on b1 does NOT mute b2.
func hatchOnFirstDoesNotMuteSecond() {
	x := 1
	//gosree:unsafe deliberate
	b1 := &x //gosree:mut
	b2 := &x //gosree:mut // want "BORROW002"
	*b1 = 2
	*b2 = 3
}

func hatchOnSecondMutesSecond() {
	x := 1
	b1 := &x //gosree:mut
	//gosree:unsafe deliberate
	b2 := &x //gosree:mut
	*b1 = 2
	*b2 = 3
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, borrow.Analyzer, "p")
}

// TestEngineDeepAliasChainAndCyclicPhi verifies Requirement 8: alias chains deeper than
// 64 hops and cyclic SSA phi graphs terminate cleanly via visited sets and still detect
// conflicts without silent truncation.
func TestEngineDeepAliasChainAndCyclicPhi(t *testing.T) {
	const hops = 80
	var sb strings.Builder
	sb.WriteString("package p\n\n")
	sb.WriteString("var globalSink *int\n\n")

	// 1. 80-hop pointer alias chain for BORROW002 detection.
	sb.WriteString("func deepAliasBorrowConflict() {\n")
	sb.WriteString("\tx := 0\n")
	sb.WriteString("\tp0 := &x\n")
	for i := 1; i <= hops; i++ {
		fmt.Fprintf(&sb, "\tp%d := p%d\n", i, i-1)
	}
	fmt.Fprintf(&sb, "\tb1 := p%d //gosree:mut\n", hops)
	sb.WriteString("\tb2 := &x //gosree:mut\n")
	sb.WriteString("\t*b1 = 1\n")
	sb.WriteString("\t*b2 = 2\n")
	sb.WriteString("}\n\n")

	// 2. 80-hop borrow derivation chain for BORROW001 storage detection.
	sb.WriteString("func deepBorrowStorageChain() {\n")
	sb.WriteString("\tx := 0\n")
	sb.WriteString("\tb0 := &x //gosree:mut\n")
	for i := 1; i <= hops; i++ {
		fmt.Fprintf(&sb, "\tb%d := b%d\n", i, i-1)
	}
	fmt.Fprintf(&sb, "\tglobalSink = b%d\n", hops)
	sb.WriteString("\t*b0 = 1\n")
	sb.WriteString("}\n\n")

	// 3. Cyclic SSA phi graph terminates cleanly and still detects BORROW002.
	sb.WriteString("func cyclicPhiAliasConflict(cond bool) {\n")
	sb.WriteString("\tx := 0\n")
	sb.WriteString("\tp := &x\n")
	sb.WriteString("\tq := p\n")
	sb.WriteString("\tfor cond {\n")
	sb.WriteString("\t\ttmp := p\n")
	sb.WriteString("\t\tp = q\n")
	sb.WriteString("\t\tq = tmp\n")
	sb.WriteString("\t\tcond = false\n")
	sb.WriteString("\t}\n")
	sb.WriteString("\tb1 := p //gosree:mut\n")
	sb.WriteString("\tb2 := &x //gosree:mut\n")
	sb.WriteString("\t*b1 = 1\n")
	sb.WriteString("\t*b2 = 2\n")
	sb.WriteString("}\n")

	pkgs := loadBorrowTempModule(t, map[string]string{"p/p.go": sb.String()})
	g, err := checker.Analyze([]*analysis.Analyzer{borrow.Analyzer}, pkgs, nil)
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}

	var borrow001, borrow002 int
	for _, act := range g.Roots {
		for _, d := range act.Diagnostics {
			t.Logf("%s: %s", act.Package.Fset.Position(d.Pos), d.Message)
			if strings.HasPrefix(d.Message, "BORROW001:") {
				borrow001++
			}
			if strings.HasPrefix(d.Message, "BORROW002:") {
				borrow002++
			}
		}
	}
	if borrow002 != 2 {
		t.Errorf("expected 2 BORROW002 diagnostics (80-hop alias chain + cyclic phi), got %d", borrow002)
	}
	if borrow001 < 1 {
		t.Errorf("expected at least 1 BORROW001 diagnostic (80-hop borrow storage chain), got %d", borrow001)
	}
}
