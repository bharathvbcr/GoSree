package ownership

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

func runOwnershipTestSrc(t *testing.T, files map[string]string) {
	t.Helper()
	dir := t.TempDir()
	pkgDir := filepath.Join(dir, "src", "p")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(pkgDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	analysistest.Run(t, dir, Analyzer, "p")
}

// TestPoloniusFieldDisjointTransfers verifies Tier 1 + Tier 2 field sensitivity:
//   - Sibling struct fields do not taint each other with evForeign or evEscape.
//   - Sending a rendezvous struct over a channel and waiting on <-req.respCh is clean.
//   - Concurrent writes to disjoint struct fields with a join are clean.
func TestPoloniusFieldDisjointTransfers(t *testing.T) {
	runOwnershipTestSrc(t, map[string]string{
		"a.go": `package p

type Data struct{ V int }

type Pair struct {
	A *Data
	B *Data
}

func siblingFieldForeign(foreign *Data, ch chan *Data) {
	p := &Pair{
		A: foreign,
		B: &Data{V: 1},
	}
	ch <- p.B
}

type Rendezvous struct {
	Payload *Data
	RespCh  chan error
}

func rendezvousSendWait(work chan *Rendezvous) error {
	r := &Rendezvous{
		Payload: &Data{V: 42},
		RespCh:  make(chan error, 1),
	}
	work <- r
	return <-r.RespCh
}

type Point struct{ X, Y int }

func disjointStructFields() {
	var pt Point
	done := make(chan struct{}, 1)
	go func() {
		pt.X = 1
		done <- struct{}{}
	}()
	pt.Y = 2
	<-done
}

type Nested struct {
	P1 *Point
	P2 *Point
}

func disjointPointerStructFields() {
	n := Nested{P1: &Point{}, P2: &Point{}}
	done := make(chan struct{}, 1)
	go func() {
		n.P1.X = 1
		done <- struct{}{}
	}()
	n.P1.Y = 2
	<-done
}
`,
	})
}

// TestPoloniusSliceWildcardCollapse verifies Requirement 3:
// Dynamic slice indices conservatively collapse to s[*] and report SAFE003, while distinct
// constant indices (a[0] vs a[1]) with a join are disjoint.
func TestPoloniusSliceWildcardCollapse(t *testing.T) {
	runOwnershipTestSrc(t, map[string]string{
		"a.go": `package p

func dynamicSliceCollapse(i, j int) {
	a := make([]int, 4)
	done := make(chan struct{}, 1)
	go func() {
		a[i] = 1
		done <- struct{}{}
	}()
	a[j] = 2 // want "SAFE003:"
	<-done
}

func constSliceDisjoint() {
	a := make([]int, 4)
	done := make(chan struct{}, 1)
	go func() {
		a[0] = 1
		done <- struct{}{}
	}()
	_ = a[1]
	<-done
}
`,
	})
}

// TestPoloniusDeadPreTransferBorrow verifies Requirement 4:
// Overwriting a local variable that earlier held a foreign pointer with a fresh allocation kills
// the dead foreign origin before the channel send.
func TestPoloniusDeadPreTransferBorrow(t *testing.T) {
	runOwnershipTestSrc(t, map[string]string{
		"a.go": `package p

type Box struct{ N int }

func overwriteBeforeSend(foreign *Box, ch chan *Box) {
	b := foreign
	_ = b.N
	b = &Box{N: 7}
	ch <- b
}
`,
	})
}

// TestPoloniusBudgetFallback verifies Requirement 7:
// When tier2WorklistBudget is exhausted, Tier 2 safely falls back to the conservative Tier 1 result.
func TestPoloniusBudgetFallback(t *testing.T) {
	prev := tier2WorklistBudget
	tier2WorklistBudget = 1
	defer func() { tier2WorklistBudget = prev }()

	runOwnershipTestSrc(t, map[string]string{
		"a.go": `package p

type Point struct{ X, Y int }

func fallbackOnBudgetOverflow() {
	var pt Point
	done := make(chan struct{}, 1)
	go func() {
		pt.X = 1
		done <- struct{}{}
	}()
	pt.Y = 2 // want "SAFE003:"
	<-done
}
`,
	})
}

// TestPoloniusC1LoopSpawnAliases verifies Requirement 5:
// Any goroutine spawned inside a loop or along a back-edge has selfConcurrent=true, preventing
// the C1 soundness regression from reverted commit a43c90a.
func TestPoloniusC1LoopSpawnAliases(t *testing.T) {
	runOwnershipTestSrc(t, map[string]string{
		"a.go": `package p

import "sync"

type Job struct{ ID int }

func c1LoopSameElem(n int) {
	items := make([]Job, n)
	var wg sync.WaitGroup
	for i := range items {
		it := &items[0] // want "SAFE003:"
		wg.Go(func() { it.ID = i })
	}
	wg.Wait()
}

func c1LoopAliasedSlice(n int) {
	items := make([]Job, n)
	var wg sync.WaitGroup
	for i := range items {
		it := &items[i/2] // want "SAFE003:"
		wg.Go(func() { it.ID = i })
	}
	wg.Wait()
}

func c1LoopOuterFieldPtr() {
	var wg sync.WaitGroup
	j := &Job{}
	for i := 0; i < 3; i++ {
		ip := &j.ID // want "SAFE003:"
		wg.Go(func() { *ip = i })
	}
	wg.Wait()
}

func c1LoopPlainGoAlias() {
	j := &Job{}
	for i := 0; i < 3; i++ {
		k := j // want "SAFE003:"
		go func() { k.ID = i }()
	}
}
`,
	})
}

// TestPoloniusC2ChannelHandoffEscape verifies Requirement 6:
// A channel hand-off (evTransfer) to a writer goroutine followed by a join is NEVER cleared as a
// scoped read-only fork-join, preventing the C2 soundness regression from reverted commit a43c90a.
func TestPoloniusC2ChannelHandoffEscape(t *testing.T) {
	runOwnershipTestSrc(t, map[string]string{
		"a.go": `package p

type Job struct{ ID int }

func c2ChannelHandoffWithJoin() {
	j := &Job{}
	ch := make(chan *Job, 1)
	go func() {
		x := <-ch
		x.ID = 5
	}()
	done := make(chan bool)
	go func() {
		_ = j.ID
		done <- true
	}()
	ch <- j // want "SAFE003:"
	<-done
}

func c2ReadOnlyThenChanSend(ch chan<- *Job) {
	j := &Job{}
	done := make(chan bool)
	go func() {
		_ = j.ID
		done <- true
	}()
	ch <- j // want "SAFE003:"
	<-done
}
`,
	})
}

// TestPoloniusHandlerWriteFieldDisjoint verifies SAFE008 field-sensitive refinement:
// Writing to a request-local field on a struct that also holds a shared pointer does not trigger
// SAFE008, while writing through the shared field is still reported.
func TestPoloniusHandlerWriteFieldDisjoint(t *testing.T) {
	runOwnershipTestSrc(t, map[string]string{
		"a.go": `package p

import "net/http"

type Shared struct{ Count int }
type Local struct{ V int }

type ReqCtx struct {
	shared *Shared
	local  *Local
}

func register(mux *http.ServeMux) {
	s1 := &Shared{}
	mux.HandleFunc("/ok", func(w http.ResponseWriter, r *http.Request) {
		ctx := &ReqCtx{
			shared: s1,
			local:  &Local{V: 1},
		}
		ctx.local.V = 2
		_ = ctx.shared.Count
	})
	s2 := &Shared{}
	mux.HandleFunc("/bad", func(w http.ResponseWriter, r *http.Request) {
		ctx := &ReqCtx{
			shared: s2,
			local:  &Local{V: 1},
		}
		ctx.shared.Count++ // want "SAFE008:"
	})
}
`,
	})
}

func TestPoloniusMutex(t *testing.T) {
	runOwnershipTestSrc(t, map[string]string{
		"a.go": `package p

import "sync"

func mutexProtected() {
	var mu sync.Mutex
	var x int16
	_ = x
	ch := make(chan bool, 2)
	go func() {
		mu.Lock()
		defer mu.Unlock()
		x = 1
		ch <- true
	}()
	go func() {
		mu.Lock()
		x = 2
		mu.Unlock()
		ch <- true
	}()
	<-ch
	<-ch
}
`,
	})
}
