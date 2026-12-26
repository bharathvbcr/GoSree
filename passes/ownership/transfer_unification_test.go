package ownership

import (
	"encoding/binary"
	"slices"
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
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
		if raw[0]&(1<<7) == 0 {
			t.Fatalf("expected v3 flag bit (1<<7) to be set in header byte %#x", raw[0])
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
			t.Fatalf("expected v3 flag bit unset for empty CallForwards, got %#x", rawV2[0])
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
			t.Fatalf("expected v2 and v3 bits unset for v1 payload, got %#x", rawV1[0])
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

	t.Run("corrupt v3 CallForwards payloads never panic", func(t *testing.T) {
		// Header with v3 bit set, 5 empty bool slices, 0 links, 0 acquires.
		baseNoMoves := []byte{1 << 7, 0, 0, 0, 0, 0, 0, 0}
		// Header with v3 bit set, 5 empty bool slices, 0 links, 0 acquires, 0 moves.
		base := []byte{1 << 7, 0, 0, 0, 0, 0, 0, 0, 0}
		corruptCases := map[string][]byte{
			"empty v3 tail":           baseNoMoves,
			"huge count":              binary.AppendUvarint(slices.Clone(base), 1<<30),
			"count exceeds remaining": append(binary.AppendUvarint(slices.Clone(base), 2), 0, 0, 0, 0),
			"truncated rule":          append(binary.AppendUvarint(slices.Clone(base), 1), 0, 0, 0),
		}
		for name, payload := range corruptCases {
			t.Run(name, func(t *testing.T) {
				var f FuncFact
				if err := f.GobDecode(payload); err == nil {
					t.Errorf("expected error for corrupt v3 payload %q, got nil", name)
				}
			})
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
