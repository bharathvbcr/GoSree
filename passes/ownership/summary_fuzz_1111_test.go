package ownership

import (
	"reflect"
	"testing"
)

// factPrefix is a FuncFact payload up to and including the empty links count: flags, five empty
// bool slices, and zero links.
var factPrefix = []byte{0, 0, 0, 0, 0, 0, 0}

func decodeFact(data []byte) (*FuncFact, error) {
	f := &FuncFact{}
	return f, f.GobDecode(data)
}

func decodeGlobalVarFact(data []byte) (*GlobalVarFact, error) {
	f := &GlobalVarFact{}
	return f, f.GobDecode(data)
}

// A corrupt fact must be rejected, never panic the analysis that imports it.
func TestFuncFactDecodeRejectsCorruptLengths(t *testing.T) {
	huge := []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01} // uvarint 2^64-1
	cases := map[string][]byte{
		// One acquire whose step string claims 2^64-1 bytes: int(sLen) is -1.
		"steps length wraps negative": append(append(append([]byte{}, factPrefix...), 1, 0, 0), huge...),
		// A step length one past what is left.
		"steps length past the end": append(append([]byte{}, factPrefix...), 1, 0, 0, 5, 'a', 'b', 'c', 'd', 0),
		// A million links claimed by a payload with none.
		"links count past the data": append([]byte{0, 0, 0, 0, 0, 0}, 0x80, 0x80, 0x40),
		// A million acquires claimed by a payload with none.
		"acquires count past the data": append(append([]byte{}, factPrefix...), 0x80, 0x80, 0x40),
		// Flags claim ChanReleases (bit 4), but payload ends right after acquires count 0.
		"truncated chanReleases": []byte{1 << 4, 0, 0, 0, 0, 0, 0, 0},
		// Flags claim FutureInit (bit 5) with length 5 but only 2 bytes left.
		"truncated futureInit": []byte{1 << 5, 0, 0, 0, 0, 0, 0, 0, 5, 'a', 'b'},
		// Flags claim FutureWait (bit 6) with huge length.
		"truncated futureWait": append([]byte{1 << 6, 0, 0, 0, 0, 0, 0, 0}, huge...),
		// A second flags byte with no field, with one not known, and bytes after the last field.
		"no second flags":      append(append([]byte{}, factPrefix...), 0, 0),
		"unknown field":        append(append([]byte{}, factPrefix...), 0, 1<<7),
		"bytes left over":      append(append([]byte{}, factPrefix...), 0, factStarts, 1, 0, 1, 0, 0),
		"no starts":            append(append([]byte{}, factPrefix...), 0, factStarts, 0),
		"starts count":         append(append([]byte{}, factPrefix...), 0, factStarts, 2, 0, 1, 0),
		"starts field cut":     append(append([]byte{}, factPrefix...), 0, factStarts, 1, 0, 1, 2, 'w'),
		"huge starts":          append(append(append([]byte{}, factPrefix...), 0, factStarts), huge...),
		"no waits":             append(append([]byte{}, factPrefix...), 0, factWaits, 0),
		"waits field cut":      append(append([]byte{}, factPrefix...), 0, factWaits, 1, 0, 2, 'w'),
		"huge waits":           append(append(append([]byte{}, factPrefix...), 0, factWaits), huge...),
		"left over waits":      append(append([]byte{}, factPrefix...), 0, factWaits, 1, 0, 0, 0),
		"no strict":            append(append([]byte{}, factPrefix...), 0, factStrict, 0),
		"strict value":         append(append([]byte{}, factPrefix...), 0, factStrict, 1, 4),
		"huge strict":          append(append(append([]byte{}, factPrefix...), 0, factStrict), huge...),
		"no forwards":          append(append([]byte{}, factPrefix...), 0, factForwards, 0, 0),
		"forwards count":       append(append([]byte{}, factPrefix...), 0, factForwards, 2, 0, 0, 0, 1),
		"forward cut":          append(append([]byte{}, factPrefix...), 0, factForwards, 1, 0, 2, 'G', 'o', 0),
		"forward path":         append(append([]byte{}, factPrefix...), 0, factForwards, 1, 0, 0, 5, 1, 9, 0),
		"forward no path":      append(append([]byte{}, factPrefix...), 0, factForwards, 1, 0, 0, 5, 1, 0, 0),
		"forward name":         append(append([]byte{}, factPrefix...), 0, factForwards, 1, 0, 9, 'G', 0, 1),
		"forward too big":      append(append([]byte{}, factPrefix...), 0, factForwards, 1, 0xff, 0xff, 0xff, 0x7f, 0, 0, 1),
		"huge forwards":        append(append(append([]byte{}, factPrefix...), 0, factForwards), huge...),
		"no started":           append(append([]byte{}, factPrefix...), 0, factForwards, 1, 1, 0, 0, 0),
		"started cut":          append(append([]byte{}, factPrefix...), 0, factForwards, 0, 1, 0, 1),
		"started write":        append(append([]byte{}, factPrefix...), 0, factForwards, 0, 1, 0, 4, 0),
		"started path":         append(append([]byte{}, factPrefix...), 0, factForwards, 0, 1, 0, 1, 9),
		"huge started":         append(append(append([]byte{}, factPrefix...), 0, factForwards, 0), huge...),
		"no held":              append(append([]byte{}, factPrefix...), 0, factProven, 1, 1, factHeld, 0),
		"held cut":             append(append([]byte{}, factPrefix...), 0, factProven, 1, 1, factHeld, 1, 0, 1, 2, '*'),
		"huge held":            append(append(append([]byte{}, factPrefix...), 0, factProven, 1, 1, factHeld), huge...),
		"held alone":           append(append([]byte{}, factPrefix...), 0, factStores, 1, 1, factHeld, 1, 0, 1, 1, '*'),
		"no results":           append(append([]byte{}, factPrefix...), 0, factGlobalResult, 0),
		"results cut":          append(append([]byte{}, factPrefix...), 0, factGlobalResult, 2),
		"no stores":            append(append([]byte{}, factPrefix...), 0, factStores, 0),
		"stores cut":           append(append([]byte{}, factPrefix...), 0, factStores, 2),
		"no proven":            append(append([]byte{}, factPrefix...), 0, factProven, 0),
		"proven cut":           append(append([]byte{}, factPrefix...), 0, factProven, 2, 1),
		"proven value":         append(append([]byte{}, factPrefix...), 0, factProven, 1, provenBits+1),
		"no pairs":             append(append([]byte{}, factPrefix...), 0, factTogether, 0),
		"pairs cut":            append(append([]byte{}, factPrefix...), 0, factTogether, 1, 0),
		"no apart pairs":       append(append([]byte{}, factPrefix...), 0, factTogether, 1, 0, 0),
		"left over result":     append(append([]byte{}, factPrefix...), 0, factGlobalResult, 1, 1, 0),
		"no last flags":        append(append([]byte{}, factPrefix...), 0, factGlobalResult, 1, 1, 0),
		"last flag":            append(append([]byte{}, factPrefix...), 0, factGlobalResult, 1, 1, factContextReturn<<1, 1, 0, 0),
		"last flags alone":     append(append([]byte{}, factPrefix...), 0, factStores, 1, 1, factOwnFields, 1, 0, 0),
		"no own fields":        append(append([]byte{}, factPrefix...), 0, factGlobalResult, 1, 1, factOwnFields, 0),
		"own fields cut":       append(append([]byte{}, factPrefix...), 0, factGlobalResult, 1, 1, factOwnFields, 1, 0),
		"own field huge":       append(append([]byte{}, factPrefix...), 0, factGlobalResult, 1, 1, factOwnFields, 1, 0, 0xff, 0xff, 0xff, 0x7f),
		"no if-nil pairs":      append(append([]byte{}, factPrefix...), 0, factGlobalResult, 1, 1, factGlobalIfNil, 0),
		"if-nil cut":           append(append([]byte{}, factPrefix...), 0, factGlobalResult, 1, 1, factGlobalIfNil, 2, 0, 0),
		"left over if-nil":     append(append([]byte{}, factPrefix...), 0, factGlobalResult, 1, 1, factGlobalIfNil, 1, 0, 0, 0),
		"no runs":              append(append([]byte{}, factPrefix...), 0, 0, factRuns, 0),
		"runs cut":             append(append([]byte{}, factPrefix...), 0, 0, factRuns, 2, 1),
		"varies alone":         append(append([]byte{}, factPrefix...), 0, 0, factVaries|factRuns, 1, 1),
		"no context return":    append(append([]byte{}, factPrefix...), 0, 0, factContextReturn, 0),
		"context return cut":   append(append([]byte{}, factPrefix...), 0, 0, factContextReturn, 1, 0),
		"context return huge":  append(append([]byte{}, factPrefix...), 0, 0, factContextReturn, 1, 0, 0xff, 0xff, 0xff, 0x7f),
		"left over ctx return": append(append([]byte{}, factPrefix...), 0, 0, factContextReturn, 1, 1, 0, 0),
		"flags cut":            append(append([]byte{}, factPrefix...), 0, 0),
		"empty":                {},
		"flags only":           {0},
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeFact(data); err == nil {
				t.Fatalf("GobDecode accepted corrupt payload %v", data)
			}
		})
	}
}

func TestGlobalVarFactDecodeRoundTripAndCorrupt(t *testing.T) {
	valid := []*GlobalVarFact{
		{},
		{Guarded: true, GuardName: "Mu"},
		{Unsafe: true},
		{Guarded: true, Unsafe: true, GuardName: "mu"},
		{Reset: true},
		{Loose: true},
	}
	for _, want := range valid {
		raw, err := want.GobEncode()
		if err != nil {
			t.Fatalf("GobEncode(%+v): %v", want, err)
		}
		got, err := decodeGlobalVarFact(raw)
		if err != nil {
			t.Fatalf("GobDecode(%+v): %v", want, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("round trip mismatch: got %+v, want %+v", got, want)
		}
	}
	huge := []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01}
	corrupt := map[string][]byte{
		"nil":            nil,
		"empty":          {},
		"flags only":     {1},
		"truncated name": {1, 5, 'a', 'b'},
		"trailing byte":  {1, 0, 99},
		"unknown flag":   {16, 0},
		"huge length":    append([]byte{1}, huge...),
		"2^20 length":    {1, 0x80, 0x80, 0x40},
	}
	for name, data := range corrupt {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeGlobalVarFact(data); err == nil {
				t.Fatalf("GobDecode accepted corrupt GlobalVarFact payload %v", data)
			}
		})
	}
}

// FuzzFuncFactDecode: decoding arbitrary bytes never panics, and whatever decodes re-encodes to a
// payload that decodes to the same fact.
func FuzzFuncFactDecode(f *testing.F) {
	seeds := []*FuncFact{
		{},
		{Leaks: []bool{true, true}, CallForwards: []CallForwardRule{{TargetParam: 1, Slot: 2, Sure: true}, {MethodName: "Go", ArgParam: 1, Path: ".1;", Sure: true}}, Started: []startedUse{{1, touch{path: ".0;", write: true}, true}}},
		{Fresh: true, Unknown: true, Leaks: []bool{true, false, true}, Writes: []bool{true}, GlobalResult: []bool{false, true}, Stores: []bool{true}, Together: []ParamPair{{0, 0}, {0, 2}}, Apart: []ParamPair{{0, 1}}},
		{GlobalResult: []bool{true}, OwnFields: []ParamPair{{0, 1}, {0, 300}}},
		{GlobalResult: []bool{false, true}, GlobalIfNil: []ParamPair{{1, 0}}, OwnFields: []ParamPair{{1, 2}}, Proven: []byte{provenNoKeep}},
		{GlobalResult: []bool{true}, OwnFields: []ParamPair{{0, 1}}, GlobalIfNil: []ParamPair{{0, 2}}, Proven: []byte{1}, Held: []HeldPlace{{Path: "*", From: 1}}},
		{
			Leaks: []bool{true, false, false, true, false, false, false, false, true}, Iso: []bool{false, true},
			Spawns: []bool{false, false, true}, FreshResult: []bool{true, false}, Writes: []bool{true, false, true},
			Links:        []Link{{A: 0, DepthA: 1, B: 2, DepthB: 0}, {A: -1, DepthA: 3, B: 4, DepthB: 5}},
			Acquires:     []acquire{{Param: 0, Free: -1, Steps: ".mu", Mode: lockWrite}, {Param: -1, Free: 2, Mode: lockRead}},
			ChanReleases: []bool{false, true, false},
			FutureInit:   "errCh",
			FutureWait:   "ShutdownCh,errCh",
		},
		{Starts: []startEffect{{callback: 1, sync: 0, field: "wg"}, {callback: 200, sync: 3}}},
		{Leaks: []bool{true}, Waits: []waitEffect{{sync: 0, field: "wg"}, {sync: 1}}},
		{Moves: []bool{true}, CallForwards: []CallForwardRule{{TargetParam: 0, Slot: 1, ArgParam: 2, Sure: true}, {TargetParam: 2, MethodName: "Go", ArgParam: 1, Else: true}}, Starts: []startEffect{{callback: 1}}},
		{Leaks: []bool{true}, Runs: []byte{0, runsIt}},
		{Leaks: []bool{true}, Proven: []byte{1}, Held: []HeldPlace{{Path: "*.1", From: 1}, {Result: 1, From: 1 << 63}}},
		{Leaks: []bool{true}, Proven: []byte{1}, Held: []HeldPlace{{Path: "*.1", From: 1}}, Varies: true},
		{Leaks: []bool{false, true}, ContextReturn: []ParamPair{{1, 0}}},
		{Leaks: []bool{false, true}, Runs: []byte{0, runsIt}, ContextReturn: []ParamPair{{1, 0}, {1, 2}}},
	}
	for _, s := range seeds {
		raw, err := s.GobEncode()
		if err != nil {
			f.Fatal(err)
		}
		f.Add(raw)
	}
	f.Add(append(append(append([]byte{}, factPrefix...), 1, 0, 0), 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01))
	f.Fuzz(func(t *testing.T, data []byte) {
		first, err := decodeFact(data)
		if err != nil {
			return
		}
		raw, err := first.GobEncode()
		if err != nil {
			t.Fatalf("GobEncode of a decoded fact: %v", err)
		}
		second, err := decodeFact(raw)
		if err != nil {
			t.Fatalf("re-decoding an encoded fact: %v", err)
		}
		if !reflect.DeepEqual(first, second) {
			t.Fatalf("round trip changed the fact:\n first %+v\nsecond %+v", first, second)
		}
	})
}

// Every cut of a fact with all of its fields is refused, or is a fact without the last ones.
func TestFuncFactStartsAndWaits(t *testing.T) {
	want := &FuncFact{
		Leaks: []bool{true, true}, Moves: []bool{false, true},
		Starts: []startEffect{{callback: 1, sync: 0, field: "wg"}, {callback: 300, sync: 2}},
		Waits:  []waitEffect{{sync: 0, field: "wg"}},
	}
	raw, err := want.GobEncode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeFact(raw)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("decoded %+v (%v), want %+v", got, err, want)
	}
	for n := range raw {
		if got, err := decodeFact(raw[:n]); err == nil && (got.Starts != nil || got.Waits != nil) {
			t.Errorf("the first %d of %d bytes decode to %+v", n, len(raw), got)
		}
	}
}

func FuzzGlobalVarFactDecode(f *testing.F) {
	for _, s := range []*GlobalVarFact{{}, {Guarded: true, GuardName: "Mu"}, {Unsafe: true}, {Guarded: true, Unsafe: true, GuardName: "mu"}} {
		raw, err := s.GobEncode()
		if err != nil {
			f.Fatal(err)
		}
		f.Add(raw)
	}
	f.Add([]byte{1, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01})
	f.Fuzz(func(t *testing.T, data []byte) {
		first, err := decodeGlobalVarFact(data)
		if err != nil {
			return
		}
		raw, err := first.GobEncode()
		if err != nil {
			t.Fatalf("GobEncode of a decoded GlobalVarFact: %v", err)
		}
		second, err := decodeGlobalVarFact(raw)
		if err != nil {
			t.Fatalf("re-decoding an encoded GlobalVarFact: %v", err)
		}
		if !reflect.DeepEqual(first, second) {
			t.Fatalf("round trip changed GlobalVarFact:\n first %+v\nsecond %+v", first, second)
		}
	})
}

// A fact of before OwnFields and GlobalIfNil has nothing after what it says of the results, and one cut there reads the
// same. The result then counts as a package variable whole and for every argument, as it did.
func TestFuncFactWithoutLastFlags(t *testing.T) {
	want := &FuncFact{GlobalResult: []bool{true}, Stores: []bool{true}, OwnFields: []ParamPair{{0, 1}}, GlobalIfNil: []ParamPair{{0, 2}}}
	raw, err := want.GobEncode()
	if err != nil {
		t.Fatal(err)
	}
	accepted := 0
	for n := range raw {
		got := &FuncFact{OwnFields: []ParamPair{{5, 5}}, GlobalIfNil: []ParamPair{{5, 5}}}
		if got.GobDecode(raw[:n]) != nil {
			continue
		}
		accepted++
		if got.OwnFields != nil || got.GlobalIfNil != nil {
			t.Errorf("cut at %d: read OwnFields %v and GlobalIfNil %v", n, got.OwnFields, got.GlobalIfNil)
		}
	}
	if accepted != 2 { // before the second flags byte, and before the last
		t.Errorf("%d cuts were accepted, want 2", accepted)
	}
}
