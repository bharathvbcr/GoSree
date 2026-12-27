package frozen

import (
	"frozencfg"
	"sync"
)

// 1. //gosree:ro exported fields and map/slice fields.
type ServiceConfig struct {
	Host   string            /*gosree:ro*/ // want Host:"frozen"
	Port   int               /*gosree:ro*/ // want Port:"frozen"
	Routes map[string]string /*gosree:ro*/ // want Routes:"frozen"
	Tags   []string          /*gosree:ro*/ // want Tags:"frozen"
}

//gosree:frozen
func NewServiceConfig() *ServiceConfig { // want NewServiceConfig:"ownership summary" NewServiceConfig:"frozen"
	c := &ServiceConfig{Host: "localhost", Port: 8080}
	c.Routes = map[string]string{"/": "home"}
	c.Routes["/api"] = "api"
	c.Tags = []string{"v1"}
	return c
}

func shareServiceConfig() {
	c := NewServiceConfig()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = c.Host
		_ = c.Routes["/"]
	}()
	go func() {
		defer wg.Done()
		_ = c.Port
		_ = c.Tags[0]
	}()
	wg.Wait()
}

// Writing to //gosree:ro fields or map/slice contents outside construction/pre-freeze is SAFE005.
func mutateServiceConfig(c *ServiceConfig) {
	c.Host = "evil"          // want `SAFE005:`
	c.Routes["/bad"] = "bad" // want `SAFE005:`
	c.Tags[0] = "mutated"    // want `SAFE005:`
}

// 2. Cross-package //gosree:frozen constructor via FrozenFact.
func useCrossPackageFrozen() {
	c := frozencfg.NewPlainConfig("example.com")
	go func() {
		_ = c.Host
		_ = c.Routes["/"]
	}()
	_ = c.Host
}

func mutateCrossPackageFrozen() {
	c := frozencfg.NewPlainConfig("example.com")
	c.Host = "mutated" // want `SAFE005: write to value returned by //gosree:frozen constructor NewPlainConfig`
}

func mutateCrossPackageFrozenInClosure() {
	c := frozencfg.NewPlainConfig("example.com")
	go func() {
		c.Host = "mutated" // want `SAFE005: write to value returned by //gosree:frozen constructor NewPlainConfig`
	}()
}

// 3. Local //gosree:frozen phase transition (init-then-freeze).
type LocalCfg struct {
	Name   string
	Values map[string]int
}

func localInitThenFreezeOK() {
	c := &LocalCfg{Name: "init"}
	c.Values = map[string]int{"k": 1}
	c.Values["k2"] = 2
	//gosree:frozen
	frozen := c
	go func() {
		_ = frozen.Name
		_ = frozen.Values["k"]
	}()
	go func() {
		_ = frozen.Values["k2"]
	}()
}

func localPostFreezeWriteRejected() {
	c := &LocalCfg{Name: "init"}
	//gosree:frozen
	frozen := c
	c.Name = "mutated" // want `SAFE005: write to //gosree:frozen variable frozen after freeze point`
	go func() {
		_ = frozen.Name
	}()
}

func localPostFreezeClosureWriteRejected() {
	c := &LocalCfg{Name: "init"}
	//gosree:frozen
	frozen := c
	go func() { // want `SAFE005: //gosree:frozen variable frozen is handed to a mutable transfer`
		frozen.Name = "race"
	}()
	_ = frozen.Name // want `SAFE003:`
}

// C1 guard: loop-spawn aliasing (cell allocated before loop, mutated across iterations).
func loopSpawnAliasingC1() {
	c := &LocalCfg{Name: "init"}
	for i := 0; i < 3; i++ {
		c.Name = "iter" // want `SAFE005: write to //gosree:frozen variable frozen after freeze point` `SAFE003:`
		//gosree:frozen
		frozen := c
		go func() {
			_ = frozen.Name
		}()
	}
}

// C2 guard: channel handoff of local //gosree:frozen value does NOT exempt channel sends from SAFE003.
func channelHandoffC2(ch chan *LocalCfg) {
	c := &LocalCfg{Name: "init"}
	//gosree:frozen // want `SAFE005: //gosree:frozen variable frozen cannot be checked`
	frozen := c
	ch <- frozen
	_ = frozen.Name // want `SAFE003:`
}

// 4. Bad //gosree:frozen constructor (returns foreign parameter or leaks mutable alias).
//
//gosree:frozen
func badFrozenCtorParam(p *LocalCfg) *LocalCfg { // want `SAFE005: //gosree:frozen constructor badFrozenCtorParam returns a value that may alias parameter p`
	return p
}

var leakedCfg *LocalCfg // want `SAFE006:`

//gosree:frozen
func badFrozenCtorLeak() *LocalCfg { // want `SAFE005: //gosree:frozen constructor badFrozenCtorLeak returns a value that may alias` `SAFE005: //gosree:frozen constructor badFrozenCtorLeak leaks a mutable alias`
	c := &LocalCfg{Name: "a"}
	leakedCfg = c
	return c
}

// 5. //gosree:frozen package globals.
//
//gosree:frozen
var frozenTable = map[string]int{"x": 10}

func init() {
	frozenTable["y"] = 20
}

func readFrozenGlobals() {
	go func() {
		_ = frozenTable["x"]
		_ = frozencfg.GlobalLookup["a"]
	}()
	_ = frozenTable["y"]
}

//gosree:frozen
var badFrozenGlobal = map[string]int{"x": 1} // want `SAFE006: package variable badFrozenGlobal is written outside init`

func writeBadFrozenGlobal() {
	badFrozenGlobal["z"] = 2
}

// Exported //gosree:frozen global that escapes mutably is rejected with SAFE006.
//
//gosree:frozen
var escapedFrozenGlobal = &LocalCfg{Name: "g"} // want `SAFE006: //gosree:frozen package variable escapedFrozenGlobal escapes mutably`

func leakFrozenGlobal() *LocalCfg {
	return escapedFrozenGlobal
}

// Writing to an imported //gosree:frozen global is rejected with SAFE006.
func writeImportedFrozenGlobal() {
	frozencfg.GlobalLookup["bad"] = 99 // want `SAFE006: write to //gosree:frozen package variable frozencfg.GlobalLookup`
}
