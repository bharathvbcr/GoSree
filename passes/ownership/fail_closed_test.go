package ownership_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

func TestFailClosedOverrides(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"p/p.go": `package p

import "context"

type Job struct{ ID int }

//gosree:imm
type ErrHolder struct { // want "SAFE005: //gosree:imm type ErrHolder is not immutable"
	err error
}

func cancelFuncChannel(ch chan context.CancelFunc) {
	j := &Job{}
	ch <- func() { j.ID++ }
	j.ID = 1 // want "SAFE003"
}

func runCancel(f context.CancelFunc) { f() }

func cancelFuncGo() {
	n := 0
	go runCancel(context.CancelFunc(func() { n++ }))
	n = 5 // want "SAFE003"
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "p")
}

func TestImmEmbeddedNamedStructs(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"p/p.go": `package p

type deep struct{ Exported int }
type mid struct{ deep }

//gosree:imm
type BadMultiLevel struct { // want "SAFE005: //gosree:imm type BadMultiLevel is not immutable"
	mid
}

type privateOnly struct{ port int }

//gosree:imm
type GoodEmbedded struct { // want GoodEmbedded:"imm"
	privateOnly
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "p")
}

func TestImmExposedLocalOverwrite(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"p/p.go": `package p

//gosree:imm
type Config struct{ port int } // want Config:"imm"

func arrayElementExposed() {
	a := new([2]Config)
	shared := &a[0]
	go func() { _ = shared.port }()
	*a = [2]Config{} // want "SAFE005"
}

func closureCapturedLocal() {
	c := Config{port: 1}
	go func() { _ = c.port }()
	c = Config{port: 2} // want "SAFE005"
}

func unexposedLocalReassign() int {
	c := Config{port: 1}
	c = Config{port: 2}
	return c.port
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "p")
}

func TestCrossPackageGlobalWrites(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"sub/sub.go": `package sub

type Cfg struct{ Limit int }

var Count int
var Table = map[string]int{"a": 1}
var Default = &Cfg{Limit: 10}
`,
		"p/p.go": `package p

import "sub"

func mutate() {
	sub.Count = 1          // want "SAFE006"
	sub.Table["b"] = 2     // want "SAFE006"
	sub.Default.Limit = 99 // want "SAFE006"
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "sub", "p")
}

func TestWaitGroupGoForkJoin(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"p/p.go": `package p

import "sync"

type Job struct{ ID int }
type WG = sync.WaitGroup

func validWaitGroupGo() {
	var wg sync.WaitGroup
	j := &Job{}
	wg.Go(func() { j.ID = 2 })
	wg.Wait()
	j.ID = 1
}

func validAliasWaitGroupGo() {
	var wg WG
	j := &Job{}
	wg.Go(func() { j.ID = 2 })
	wg.Wait()
	j.ID = 1
}

func strayDone() {
	var wg sync.WaitGroup
	j := &Job{}
	wg.Go(func() { j.ID = 2 })
	wg.Done()
	wg.Wait()
	j.ID = 1 // want "SAFE003"
}

func negativeAdd() {
	var wg sync.WaitGroup
	j := &Job{}
	wg.Go(func() { j.ID = 2 })
	wg.Add(-1)
	wg.Wait()
	j.ID = 1 // want "SAFE003"
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "p")
}

func TestCrossPackageMovePropagationAndRecursion(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"spawner/spawner.go": `package spawner

type Job struct{ ID int }

// Spawn moves j to a goroutine without //gosree:iso.
func Spawn(j *Job) { // want Spawn:"ownership summary"
	go func() { j.ID++ }() // want "SAFE002"
}

// RecursiveA and RecursiveB form a recursive call cycle that spawns j.
func RecursiveA(n int, j *Job) { // want RecursiveA:"ownership summary"
	if n <= 0 {
		go func() { j.ID++ }() // want "SAFE002"
		return
	}
	RecursiveB(n-1, j) // want "SAFE002"
}

func RecursiveB(n int, j *Job) { // want RecursiveB:"ownership summary"
	RecursiveA(n-1, j) // want "SAFE002"
}
`,
		"caller/caller.go": `package caller

import "spawner"

func callSpawner() {
	j := &spawner.Job{}
	spawner.Spawn(j)
	j.ID = 1 // want "SAFE003"
}

func callRecursive() {
	j := &spawner.Job{}
	spawner.RecursiveA(3, j)
	j.ID = 1 // want "SAFE003"
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "spawner", "caller")
}

func TestGuardedStoreTransfersOwnership(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"p/p.go": `package p

import "sync"

type Job struct{ ID int }

var regMu sync.Mutex
var registry = map[string]*Job{} //gosree:guarded_by regMu

func publishMap() {
	j := &Job{}
	regMu.Lock()
	registry["a"] = j
	regMu.Unlock()
	j.ID = 1 // want "SAFE003"
}

type Hub struct {
	mu  sync.Mutex
	cur *Job //gosree:guarded_by mu
}

func publishField(h *Hub) {
	j := &Job{}
	h.mu.Lock()
	h.cur = j
	h.mu.Unlock()
	j.ID = 1 // want "SAFE003"
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "p")
}

func TestTestingMRunDoesNotMoveReceiver(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"p/p.go": `package p

import (
	"os"
	"testing"
)

func testMain(m *testing.M) {
	os.Exit(m.Run())
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "p")
}
