package annot_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/internal/annot"
)

func TestConcurrentFrozenConfinedAndScopedUnsafe(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"contracts/contracts.go": `package contracts

//gosree:concurrent
type SafeStore interface {
	Get(k string) int
	Set(k string, v int)
}

type MixedIface interface {
	//gosree:concurrent
	SafeMethod() int
	PlainMethod()
}

//gosree:concurrent
type SafeFn func(int) int

type Holder struct {
	//gosree:concurrent
	cb func(int) int

	//gosree:frozen
	lookup map[string]int

	//gosree:frozen
	items []string

	//gosree:confined
	actor chan *int
}

//gosree:frozen
var frozenTable = map[string]int{"a": 1}

// --- Malformed placement checks (SAFE007) ---

//gosree:concurrent // want "SAFE007: //gosree:concurrent on a type must be on an interface or function type"
type NotAnIface struct {
	x int
}

type BadFields struct {
	//gosree:concurrent // want "SAFE007: //gosree:concurrent on a struct field requires a function type"
	notFunc int

	//gosree:frozen // want "SAFE007: //gosree:frozen on exported ExportedMap"
	ExportedMap map[string]int

	//gosree:frozen // want "SAFE007: //gosree:frozen requires a map or slice type"
	notCollection int

	//gosree:confined // want "SAFE007: //gosree:confined on exported ExportedCh"
	ExportedCh chan int

	//gosree:confined // want "SAFE007: //gosree:confined requires a channel type"
	notChan int
}

//gosree:frozen // want "SAFE007: //gosree:frozen on exported ExportedTable"
var ExportedTable = map[string]int{}

//gosree:frozen // want "SAFE007: //gosree:frozen requires a map or slice type"
var notMapVar = 42

func scopedHatches() {
	//gosree:unsafe // want "SAFE007: //gosree:unsafe needs a rule code and a reason"
	_ = 1

	//gosree:unsafe NOTARULE reason here // want "SAFE007: //gosree:unsafe needs a rule code"
	_ = 2

	//gosree:unsafe SAFE008 // want "SAFE007: //gosree:unsafe SAFE008 needs a reason after the rule code"
	_ = 3

	// Stacking different rules on the same statement is allowed.
	//gosree:unsafe SAFE002 first rule
	//gosree:unsafe SAFE003 second rule
	_ = 4

	// Duplicate same rule on the same statement is rejected.
	//gosree:unsafe SAFE008 first
	//gosree:unsafe SAFE008 duplicate // want "SAFE007: //gosree:unsafe repeats a //gosree:unsafe that already covers exactly this code for SAFE008"
	_ = 5
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	results := analysistest.Run(t, dir, annot.Analyzer, "contracts")
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	idx := results[0].Result.(*annot.Index)
	if len(idx.ConcurrentIfaces) != 1 {
		t.Errorf("ConcurrentIfaces = %d, want 1", len(idx.ConcurrentIfaces))
	}
	if len(idx.ConcurrentMethods) != 3 {
		t.Errorf("ConcurrentMethods = %d, want 3 (SafeStore.Get, SafeStore.Set, MixedIface.SafeMethod)", len(idx.ConcurrentMethods))
	}
	if len(idx.ConcurrentFuncTypes) != 1 {
		t.Errorf("ConcurrentFuncTypes = %d, want 1", len(idx.ConcurrentFuncTypes))
	}
	if len(idx.ConcurrentFuncFields) != 1 {
		t.Errorf("ConcurrentFuncFields = %d, want 1", len(idx.ConcurrentFuncFields))
	}
	if len(idx.Frozen) != 3 {
		t.Errorf("Frozen = %d, want 3 (lookup, items, frozenTable)", len(idx.Frozen))
	}
	if len(idx.Confined) != 1 {
		t.Errorf("Confined = %d, want 1 (actor)", len(idx.Confined))
	}
}
