package ownership_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

func TestImmSliceToArrayPointerAndMultiConvert(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"immconv/immconv.go": `package immconv

import "sync"

//gosree:imm
type ImmBox struct { // want ImmBox:"imm"
	v   int
	arr [2]int
}

type immPtrA *ImmBox
type immPtrB *ImmBox

func WriteImmViaSliceToArrayPtr(b *ImmBox) { // want WriteImmViaSliceToArrayPtr:"ownership summary"
	p := (*[2]int)(b.arr[:])
	p[0] = 1 // want "SAFE005"
}

func WriteImmViaMultiConvert[T immPtrA | immPtrB](p T) { // want WriteImmViaMultiConvert:"ownership summary"
	(*ImmBox)(p).v = 1 // want "SAFE005"
}

//gosree:imm
type GuardedImm struct { // want GuardedImm:"imm"
	mu sync.Mutex
	//gosree:guarded_by mu
	n int
}

func WriteGuardedImm(g *GuardedImm) { // want WriteGuardedImm:"ownership summary"
	g.mu.Lock()
	defer g.mu.Unlock()
	g.n = 42
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "immconv")
}
