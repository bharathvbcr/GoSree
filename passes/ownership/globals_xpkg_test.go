package ownership_test

import (
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

func TestGlobalCrossPackageWrites(t *testing.T) {
	files := map[string]string{
		"foreign/foreign.go": `package foreign

type Config struct {
	Limit int
	Hosts []string
}

func (c *Config) Bump() { c.Limit++ }

func Mutate(c *Config) { c.Limit++ }

type Item struct{ N int }

var (
	Limit   = 10
	Primes  = []int{2, 3, 5}
	Table   = map[string]int{"a": 1}
	Default = &Config{Limit: 5, Hosts: []string{"a"}}
	Items   = map[string]*Item{"k": {N: 1}}
	Slice   = make([]int, 0, 8)
)

func Read() int { return Limit }
`,
		"importer/importer.go": `package importer

import (
	"fmt"
	"foreign"
	"io"
	"os"
)

func writeScalar() {
	foreign.Limit = 20 // want "SAFE006: package variable foreign\\.Limit is written outside init"
}

func writeSliceElem() {
	foreign.Primes[0] = 4 // want "SAFE006: package variable foreign\\.Primes is written outside init"
}

func writeMapEntry() {
	foreign.Table["b"] = 2 // want "SAFE006: package variable foreign\\.Table is written outside init"
}

func writePointeeField() {
	foreign.Default.Limit = 0 // want "SAFE006: package variable foreign\\.Default is written outside init"
}

func appendPointeeSlice() {
	foreign.Default.Hosts = append(foreign.Default.Hosts, "b") // want "SAFE006: package variable foreign\\.Default is written outside init"
}

func appendInPlaceForeign() {
	_ = append(foreign.Slice, 1) // unstored append does not emit SAFE006 (documented in writeOf)
}

func mutateViaMethod() {
	foreign.Default.Bump() // want "SAFE006: package variable foreign\\.Default is written outside init"
}

func mutateViaFunc() {
	foreign.Mutate(foreign.Default) // want "SAFE006: package variable foreign\\.Default is written outside init"
}

func mutateMapLookupPointee() {
	foreign.Items["k"].N = 2 // want "SAFE006: package variable foreign\\.Items is written outside init"
}

func mutateMapLookupCommaOk() {
	if it, ok := foreign.Items["k"]; ok {
		it.N = 3 // want "SAFE006: package variable foreign\\.Items is written outside init"
	}
}

func readOnly() int {
	return foreign.Read() + foreign.Primes[0] + foreign.Table["a"] + foreign.Default.Limit
}

func benignStdlibHandles() {
	_, _ = fmt.Fprintln(os.Stdout, "ok")
	_, _ = fmt.Fprintf(io.Discard, "ok")
}

func reassignStdlibHandles() {
	os.Stdout = nil  // want "SAFE006: package variable os\\.Stdout is written outside init"
	io.Discard = nil // want "SAFE006: package variable io\\.Discard is written outside init"
}
`,
	}
	dir, cleanup, err := analysistest.WriteFiles(files)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	results := analysistest.Run(t, dir, ownership.Analyzer, "importer")
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	r := results[0]
	for _, d := range r.Action.Diagnostics {
		if !d.Pos.IsValid() {
			t.Errorf("diagnostic has invalid position: %s", d.Message)
			continue
		}
		inPass := false
		for _, f := range r.Action.Package.Syntax {
			if d.Pos >= f.FileStart && d.Pos <= f.FileEnd {
				inPass = true
				break
			}
		}
		if !inPass {
			t.Errorf("diagnostic position %s is outside pass.Files: %s", r.Action.Package.Fset.Position(d.Pos), d.Message)
		}
	}
}

func TestGlobalAppendGetterAndMapLookup(t *testing.T) {
	files := map[string]string{
		"localglob/localglob.go": `package localglob

type Item struct{ N int }

var inPlace = make([]int, 0, 8)

func appendInPlaceNoStore() {
	_ = append(inPlace, 1)
}

var appendedAndStored = make([]int, 0, 8) // want "SAFE006: package variable appendedAndStored is written outside init"

func appendAndStore() {
	appendedAndStored = append(appendedAndStored, 1)
}

var itemA = &Item{N: 1} // want "SAFE006: package variable itemA is written outside init"

func getItem() (*Item, bool) {
	return itemA, true
}

func mutateViaMultiReturnGetter() {
	it, ok := getItem()
	if ok {
		it.N = 2
	}
}

var items = map[string]*Item{"a": {N: 1}} // want "SAFE006: package variable items is written outside init"

func mutateMapLookup() {
	items["a"].N = 3
}

var itemsCommaOk = map[string]*Item{"a": {N: 1}} // want "SAFE006: package variable itemsCommaOk is written outside init"

func mutateMapLookupCommaOk() {
	if it, ok := itemsCommaOk["a"]; ok {
		it.N = 4
	}
}

var itemsViaGetter = map[string]*Item{"a": {N: 1}} // want "SAFE006: package variable itemsViaGetter is written outside init"

func lookupFrom(m map[string]*Item, k string) (*Item, bool) {
	v, ok := m[k]
	return v, ok
}

func mutateMapViaParamGetter() {
	if it, ok := lookupFrom(itemsViaGetter, "a"); ok {
		it.N = 5
	}
}

var readOnlyItem = &Item{N: 1}

func getSecondNonGlobal() (*Item, *Item) {
	return readOnlyItem, &Item{N: 2}
}

func mutateNonGlobalResultIndex() {
	_, fresh := getSecondNonGlobal()
	fresh.N = 9
}
`,
	}
	dir, cleanup, err := analysistest.WriteFiles(files)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	analysistest.Run(t, dir, ownership.Analyzer, "localglob")
}
