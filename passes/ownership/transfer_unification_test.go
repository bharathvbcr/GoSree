package ownership

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
)

func TestFuncFactGobRoundTripAndLegacy(t *testing.T) {
	t.Run("roundtrip with Moves and CallForwards", func(t *testing.T) {
		orig := FuncFact{
			Leaks:          []bool{false, true},
			Iso:            []bool{false, false},
			Spawns:         []bool{false, true},
			Crosses:        []bool{false, true},
			Moves:          []bool{false, true},
			Fresh:          true,
			FreshResult:    []bool{true},
			Writes:         []bool{false, true},
			Reads:          []bool{true, true},
			ReflectsStruct: []bool{false, false},
			Releases:       []bool{false, false},
			ReleasesGlobal: false,
			Links:          []Link{{A: 0, DepthA: 0, B: 1, DepthB: 1}},
			Acquires:       []acquire{{Param: 0, Free: -1, Steps: "mu", Mode: lockMode(1)}},
			CallForwards: []CallForwardRule{
				{TargetParam: 0, MethodName: "", Slot: 0, ArgParam: 1},
				{TargetParam: 0, MethodName: "Take", Slot: 1, ArgParam: 2},
			},
		}
		raw, err := orig.GobEncode()
		if err != nil {
			t.Fatalf("GobEncode: %v", err)
		}
		var got FuncFact
		if err := got.GobDecode(raw); err != nil {
			t.Fatalf("GobDecode: %v", err)
		}
		if !slices.Equal(got.CallForwards, orig.CallForwards) {
			t.Fatalf("CallForwards mismatch:\n got: %+v\nwant: %+v", got.CallForwards, orig.CallForwards)
		}
		if !slices.Equal(got.Leaks, orig.Leaks) || !slices.Equal(got.Spawns, orig.Spawns) || !slices.Equal(got.Crosses, orig.Crosses) || !slices.Equal(got.Moves, orig.Moves) {
			t.Fatalf("transfer/leak flags mismatch: got=%+v orig=%+v", got, orig)
		}
	})

	t.Run("legacy v1 and v2 payloads without CallForwards bit", func(t *testing.T) {
		// v2 payload (hasV2=true, hasV3=false)
		v2 := FuncFact{
			Leaks:   []bool{true},
			Iso:     []bool{true},
			Spawns:  []bool{false},
			Crosses: []bool{true},
			Writes:  []bool{true},
			Reads:   []bool{true},
		}
		rawV2, err := v2.GobEncode()
		if err != nil {
			t.Fatalf("GobEncode v2: %v", err)
		}
		if rawV2[0]&(1<<7) != 0 {
			t.Fatalf("expected the Moves bit unset, got %#x", rawV2[0])
		}
		var decV2 FuncFact
		// Pre-populate CallForwards to ensure GobDecode clears it for legacy payloads.
		decV2.CallForwards = []CallForwardRule{{TargetParam: 9, Slot: 9, ArgParam: 9}}
		if err := decV2.GobDecode(rawV2); err != nil {
			t.Fatalf("GobDecode v2: %v", err)
		}
		if decV2.CallForwards != nil {
			t.Fatalf("expected nil CallForwards for v2 payload, got %+v", decV2.CallForwards)
		}
		if !slices.Equal(decV2.Iso, v2.Iso) || !slices.Equal(decV2.Crosses, v2.Crosses) {
			t.Fatalf("v2 fields mismatch: got=%+v want=%+v", decV2, v2)
		}

		// v1 payload (hasV2=false, hasV3=false)
		v1 := FuncFact{
			Leaks:  []bool{true},
			Iso:    []bool{false},
			Spawns: []bool{true},
			Writes: []bool{true},
		}
		rawV1, err := v1.GobEncode()
		if err != nil {
			t.Fatalf("GobEncode v1: %v", err)
		}
		if rawV1[0]&((1<<3)|(1<<7)) != 0 {
			t.Fatalf("expected the v2 and Moves bits unset for v1 payload, got %#x", rawV1[0])
		}
		var decV1 FuncFact
		if err := decV1.GobDecode(rawV1); err != nil {
			t.Fatalf("GobDecode v1: %v", err)
		}
		if decV1.CallForwards != nil || decV1.Crosses != nil {
			t.Fatalf("expected nil v2/v3 fields for v1 payload, got %+v", decV1)
		}
		if !slices.Equal(decV1.Spawns, v1.Spawns) {
			t.Fatalf("v1 Spawns mismatch: got=%v want=%v", decV1.Spawns, v1.Spawns)
		}
	})

	// What the encoder wrote before there was a CallForwards field.
	t.Run("payloads written before CallForwards", func(t *testing.T) {
		for payload, want := range map[string]FuncFact{
			"\x80\x02\x03\x00\x00\x00\x00\x00\x00\x02\x02": {
				Leaks: []bool{true, true}, Moves: []bool{false, true},
			},
			"\xc8\x02\x03\x00\x00\x00\x00\x00\x00\x00\x00\x00\x02\x01\x00\x01w\x02\x02\x16\x01\x01\x00\x02wg\x01\x01\x00\x02\x00\x03": {
				Leaks: []bool{true, true}, Crosses: []bool{true, false}, Moves: []bool{false, true}, FutureWait: "w",
				Starts: []startEffect{{callback: 1, sync: 0, field: "wg"}}, Waits: []waitEffect{{sync: 1}},
				Strict: []byte{strictSame, strictLinks},
			},
		} {
			got := FuncFact{CallForwards: []CallForwardRule{{Slot: 9}}}
			if err := got.GobDecode([]byte(payload)); err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("decoded %+v (%v), want %+v", got, err, want)
			}
			if raw, err := want.GobEncode(); err != nil || string(raw) != payload {
				t.Errorf("encoded %q (%v), want %q", raw, err, payload)
			}
		}
	})

	// A cut payload is refused, or is one without the second flags byte.
	t.Run("cut payloads", func(t *testing.T) {
		raw, err := (&FuncFact{Leaks: []bool{true, true}, CallForwards: []CallForwardRule{{TargetParam: 1, MethodName: "Run", Slot: 300, ArgParam: 2}}}).GobEncode()
		if err != nil {
			t.Fatal(err)
		}
		for n := range raw {
			var f FuncFact
			if err := f.GobDecode(raw[:n]); err == nil && (f.CallForwards != nil || raw[n] != factForwards) {
				t.Errorf("the first %d of %d bytes decode to %+v", n, len(raw), f)
			}
		}
	})
}

func TestHigherOrderForwardingAndCleanupSpawners(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"ho/ho.go": `package ho

import "runtime"

type Job struct{ ID int }

//gosree:iso j
func take(j *Job) { go func() { j.ID++ }() }

func readOnly(j *Job) { _ = j.ID }

var sink []*Job // want "SAFE006"

func leakOnly(j *Job) { sink = append(sink, j) }

func apply(f func(*Job), j *Job) { f(j) }

func applyG[T any](f func(T), v T) { f(v) }

func apply2(f func(*Job), j *Job) { apply(f, j) }

func viaApply() {
	j := &Job{}
	apply(take, j)
	j.ID = 1 // want "SAFE003"
}

func viaApplyG() {
	j := &Job{}
	applyG(take, j)
	j.ID = 1 // want "SAFE003"
}

func viaApply2() {
	j := &Job{}
	apply2(take, j)
	j.ID = 1 // want "SAFE003"
}

func viaApplyReadOnly() {
	j := &Job{}
	apply(readOnly, j)
	j.ID = 1
}

func viaApplyLeakOnly() {
	j := &Job{}
	apply(leakOnly, j)
	j.ID = 1
}

func attachCleanup(j *Job) {
	k := new([64]byte)
	runtime.AddCleanup(k, func(int) { j.ID = 2 }, 0) // want "SAFE002"
}

func callerCleanup() {
	j := &Job{}
	attachCleanup(j)
	j.ID = 1 // want "SAFE003"
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "ho")
}

func TestCrossPackageHigherOrderForwarding(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"hohelper/helper.go": `package hohelper

type Job struct{ ID int }

func Apply(f func(*Job), j *Job) { f(j) } // want Apply:"ownership summary"

func ApplyG[T any](f func(T), v T) { f(v) } // want ApplyG:"ownership summary"
`,
		"hocaller/caller.go": `package hocaller

import "hohelper"

//gosree:iso j
func take(j *hohelper.Job) { go func() { j.ID++ }() }

func spawnUnannotated(j *hohelper.Job) { go func() { j.ID++ }() } // want "SAFE002"

func readOnly(j *hohelper.Job) { _ = j.ID }

func localWrap(f func(*hohelper.Job), j *hohelper.Job) { hohelper.Apply(f, j) }

func viaImportedApply() {
	j := &hohelper.Job{}
	hohelper.Apply(take, j)
	j.ID = 1 // want "SAFE003"
}

func viaImportedApplyG() {
	j := &hohelper.Job{}
	hohelper.ApplyG(take, j)
	j.ID = 1 // want "SAFE003"
}

func viaImportedApplySpawn() {
	j := &hohelper.Job{}
	hohelper.Apply(spawnUnannotated, j)
	j.ID = 1 // want "SAFE003"
}

func viaLocalWrapImportedApply() {
	j := &hohelper.Job{}
	localWrap(take, j)
	j.ID = 1 // want "SAFE003"
}

func viaImportedApplyReadOnly() {
	j := &hohelper.Job{}
	hohelper.Apply(readOnly, j)
	j.ID = 1
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "hohelper", "hocaller")
}

// What a helper of another package does with its callback, or with what it hands to a callback, is reported
// at the call only where nothing says that the goroutine is waited for, or where the race is certain
// (handover.go).
func TestImportedForwardThatMayBeJoined(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"fwh/h.go": `package fwh

import (
	"sync"
	"sync/atomic"
)

type Job struct{ N int }

type Goer interface{ Go(f func()) }

type Putter interface{ Put(j *Job) }

type Own struct{}

func (Own) Put(j *Job) { go func() { j.N++ }() } // want "SAFE002" Put:"ownership summary"

func Submit(g Goer, f func()) { g.Go(f) } // want Submit:"ownership summary"

func Run(start func(func()), f func()) { start(f) } // want Run:"ownership summary"

func Put(p Putter, j *Job) { p.Put(j) } // want Put:"ownership summary"

func Pool(p *sync.Pool, f func()) { p.Put(f) } // want Pool:"ownership summary"

func Store(p *atomic.Value, f func()) { p.Store(f) } // want Store:"ownership summary"
`,
		"fwc/c.go": `package fwc

import (
	"sync"
	"sync/atomic"

	"fwh"
)

type Job = fwh.Job

var group sync.WaitGroup

func start(f func()) { group.Go(f) }

type reader struct{}

func (reader) Put(j *Job) { _ = j.N } // want Put:"ownership summary"

func submit() { j := &Job{}; var wg sync.WaitGroup; fwh.Submit(&wg, func() { j.N++ }); wg.Wait(); j.N = 1 }

func run() { j := &Job{}; var wg sync.WaitGroup; fwh.Run(wg.Go, func() { j.N++ }); wg.Wait(); j.N = 1 }

func global() { j := &Job{}; fwh.Run(start, func() { j.N++ }); group.Wait(); j.N = 1 }

func done() {
	j, d := &Job{}, make(chan int)
	fwh.Run(func(f func()) { go f() }, func() { j.N++; close(d) })
	<-d
	j.N = 1
}

func unjoined() { j := &Job{}; fwh.Run(func(f func()) { go f() }, func() { j.N++ }); j.N = 1 } // want "SAFE003"

func read() { j := &Job{}; fwh.Put(reader{}, j); j.N = 1 }

func owned() { j := &Job{}; fwh.Put(fwh.Own{}, j); j.N = 1 } // want "SAFE003"

func pool(p *sync.Pool) { j := &Job{}; fwh.Pool(p, func() { j.N++ }); j.N = 1 } // want "SAFE003"

func store(p *atomic.Value) { j := &Job{}; fwh.Store(p, func() { j.N++ }); j.N = 1 } // want "SAFE003"
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "fwh", "fwc")
}

// A helper called through an exported variable does what it does when called by name, and an interface
// method that owns its argument owns it in a helper too.
func TestForwardThroughVariableAndOwningInterface(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"fwv/v.go": `package fwv

type Job struct{ N int }

type Taker interface { // want Taker:"interface contract"
	//gosree:iso j
	Take(j *Job)
}

//gosree:iso j
func take(j *Job) { go func() { j.N++ }() }

func apply(f func(*Job), j *Job) { f(j) }

var Apply = apply // want Apply:"init-only global func"

func throughVariable() { j := &Job{}; Apply(take, j); j.N = 1 } // want "SAFE003"

func UseAfter(t Taker, j *Job) { t.Take(j); j.N = 1 } // want "SAFE002" "SAFE003" UseAfter:"ownership summary"
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "fwv")
}

// A helper of another package that hands an argument to a parameter's method is followed, but where the trace
// of that parameter is cut the argument is only taken as kept: a report would be on every such call.
func TestImportedForwardCutIsQuiet(t *testing.T) {
	var many, cases strings.Builder
	for i := range 100 {
		fmt.Fprintf(&many, "type w%d struct{}\n\nfunc (w%d) Write(b *fwq.Buf) error { return nil } // want Write:\"ownership summary\"\n\n", i, i)
		fmt.Fprintf(&cases, "\tcase %d:\n\t\tw = w%d{}\n", i, i)
	}
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"fwq/q.go": `package fwq

type Buf struct{ N int }

type Writer interface{ Write(b *Buf) error }

func Send(w Writer, b *Buf) error { return w.Write(b) } // want Send:"ownership summary"
`,
		"fwp/p.go": `package fwp

import "fwq"

type keeper struct{ ch chan *fwq.Buf }

func (k keeper) Write(b *fwq.Buf) error { // want Write:"ownership summary"
	go func() { k.ch <- b }() // want "SAFE002"
	return nil
}

func send(k int) {
	var w fwq.Writer
	switch k {
` + cases.String() + `	default:
		w = keeper{make(chan *fwq.Buf)}
	}
	b := &fwq.Buf{}
	_ = fwq.Send(w, b)
}

` + many.String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "fwq", "fwp")
}

// A rule for an argument that is safe to share says nothing, and io.WriteString has one.
func TestForwardOfSharedValueIsNotExported(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"fws/s.go": `package fws

type W interface{ Write(n string, b []byte) }

func Both(w W, n string, b []byte) { w.Write(n, b) }
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	var got []CallForwardRule
	for _, r := range analysistest.Run(quiet{}, dir, Analyzer, "fws") {
		for obj, facts := range r.Facts {
			for _, f := range facts {
				if f, ok := f.(*FuncFact); ok && obj != nil && obj.Name() == "Both" {
					got = f.CallForwards
				}
			}
		}
	}
	if want := []CallForwardRule{{TargetParam: 0, MethodName: "Write", Slot: 1, ArgParam: 2, Sure: true}}; !slices.Equal(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

// quiet takes the complaints about facts that have no want comment.
type quiet struct{}

func (quiet) Errorf(string, ...any) {}
