package ownership_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

func TestCrossPackageGlobalMutations(t *testing.T) {
	files := map[string]string{
		"lib/lib.go": `package lib

import "sync"

type Config struct {
	Limit int
	Hosts []string
}

type Item struct {
	Val int
}

var Limit = 1
var Primes = []int{2, 3, 5, 7}
var Table = map[string]int{"a": 1}
var Items = map[string]*Item{"a": {Val: 1}}
var Default = &Config{Limit: 10, Hosts: []string{"a"}}

var hiddenCfg = &Config{Limit: 20}
var hiddenItems = map[string]*Item{"k": {Val: 2}}

func ReadLimit() int { return Limit }

func GetConfig() *Config { return hiddenCfg }

func GetPair() (int, *Config) { return 42, hiddenCfg }

func GetFreshAndGlobal() (*Config, *Config) { return &Config{Limit: 1}, hiddenCfg }

func LookupItem(k string) (*Item, bool) {
	v, ok := hiddenItems[k]
	return v, ok
}

var Mu sync.Mutex
var GuardedCount int //gosree:guarded_by Mu

var hiddenMu sync.Mutex
var HiddenGuarded int //gosree:guarded_by hiddenMu

//gosree:unsafe(SAFE006) intentional test seam
var UnsafeSeam int
`,
		"mid/mid.go": `package mid

import "lib"

func WrapConfig() *lib.Config { return lib.GetConfig() }
`,
		"consumer/consumer.go": `package consumer

import (
	"lib"
	"mid"
)

func directWrites() {
	lib.Limit = 2                                       // want "SAFE006: package variable lib\\.Limit is written outside init"
	lib.Primes[0] = 4                                   // want "SAFE006: package variable lib\\.Primes is written outside init"
	lib.Table["b"] = 3                                  // want "SAFE006: package variable lib\\.Table is written outside init"
	lib.Default.Limit = 0                               // want "SAFE006: package variable lib\\.Default is written outside init"
	lib.Default.Hosts = append(lib.Default.Hosts, "b")  // want "SAFE006: package variable lib\\.Default is written outside init"
}

func inPlaceAppend() {
	_ = append(lib.Primes[:1], 99) // want "SAFE006: package variable lib\\.Primes is written outside init"
}

func mapLookups() {
	p := lib.Items["a"]
	p.Val = 1 // want "SAFE006: package variable lib\\.Items is written outside init"

	q, ok := lib.Items["a"]
	if ok {
		q.Val = 2 // want "SAFE006: package variable lib\\.Items is written outside init"
	}
}

func importedGetters() {
	v := lib.ReadLimit()
	v = 99
	_ = v

	c := lib.GetConfig()
	c.Limit = 1 // want "SAFE006: package variable returned by lib\\.GetConfig is written outside init"

	_, c2 := lib.GetPair()
	c2.Limit = 2 // want "SAFE006: package variable returned by lib\\.GetPair is written outside init"

	fresh, shared := lib.GetFreshAndGlobal()
	fresh.Limit = 3
	shared.Limit = 4 // want "SAFE006: package variable returned by lib\\.GetFreshAndGlobal is written outside init"

	item, ok := lib.LookupItem("k")
	if ok {
		item.Val = 5 // want "SAFE006: package variable returned by lib\\.LookupItem is written outside init"
	}

	wrapped := mid.WrapConfig()
	wrapped.Limit = 6 // want "SAFE006: package variable returned by mid\\.WrapConfig is written outside init"
}

func guardedForeignGlobals() {
	lib.Mu.Lock()
	lib.GuardedCount++
	lib.Mu.Unlock()

	lib.GuardedCount++ // want "SAFE009: package variable GuardedCount is guarded by Mu but is written here without holding it"
	_ = lib.GuardedCount // want "SAFE009: package variable GuardedCount is guarded by Mu but is read here without holding it"

	lib.HiddenGuarded = 1 // want "SAFE009: package variable HiddenGuarded is guarded by hiddenMu but is written here without holding it"
}

func unsafeForeignGlobal() {
	lib.UnsafeSeam = 7
}
`,
	}
	dir, cleanup, err := analysistest.WriteFiles(files)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "consumer")
}

func TestSamePackageInPlaceAppendAndMapLookup(t *testing.T) {
	files := map[string]string{
		"local/local.go": `package local

type item struct{ v int }

var slice = []int{1, 2, 3} // want "SAFE006: package variable slice is written outside init"

var items = map[string]*item{"a": {v: 1}} // want "SAFE006: package variable items is written outside init"

func growInPlace() {
	_ = append(slice[:1], 9)
}

func mutateLookup() {
	p, ok := items["a"]
	if ok {
		p.v = 2
	}
}
`,
	}
	dir, cleanup, err := analysistest.WriteFiles(files)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "local")
}

func TestGlobalPkgFactExport(t *testing.T) {
	files := map[string]string{
		"leaky/leaky.go": `package leaky

var hidden = []int{1, 2, 3}

func Exported() []int { return hidden }
`,
		"clean/clean.go": `package clean

import "sync"

var Mu sync.Mutex
var Count int //gosree:guarded_by Mu

func Inc() {
	Mu.Lock()
	Count++
	Mu.Unlock()
}
`,
		"importer/importer.go": `package importer

import (
	"clean"
	"leaky"
)

func use() {
	_ = leaky.Exported()
	clean.Inc()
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
	got := map[string]bool{}
	for _, imp := range results[0].Pass.Pkg.Imports() {
		var f ownership.GlobalPkgFact
		if results[0].Pass.ImportPackageFact(imp, &f) {
			got[imp.Path()] = f.LeaksMutableGlobals
		}
	}
	if !got["leaky"] {
		t.Errorf("expected leaky package to export GlobalPkgFact{LeaksMutableGlobals: true}")
	}
	if got["clean"] {
		t.Errorf("expected clean package not to export GlobalPkgFact{LeaksMutableGlobals: true}")
	}
}
