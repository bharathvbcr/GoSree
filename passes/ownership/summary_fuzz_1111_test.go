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
		"no second flags":    append(append([]byte{}, factPrefix...), 0, 0),
		"unknown field":      append(append([]byte{}, factPrefix...), 0, 1<<7),
		"bytes left over":    append(append([]byte{}, factPrefix...), 0, factCallForwards, 1, 0, 0, 1, 0),
		"no callForwards":    append(append([]byte{}, factPrefix...), 0, factCallForwards, 0),
		"callForwards count": append(append([]byte{}, factPrefix...), 0, factCallForwards, 2, 0, 0, 1),
		"huge callForwards":  append(append(append([]byte{}, factPrefix...), 0, factCallForwards), huge...),
		"callForwards cut":   append(append([]byte{}, factPrefix...), 0, factCallForwards, 1, 0, 0),
		"callForwards index": append(append(append([]byte{}, factPrefix...), 0, factCallForwards, 1, 0, 0), huge...),
		"no starts":          append(append([]byte{}, factPrefix...), 0, factStarts, 0),
		"starts count":       append(append([]byte{}, factPrefix...), 0, factStarts, 2, 0, 0, 1, 0),
		"starts repeated":    append(append([]byte{}, factPrefix...), 0, factStarts, 1, 0, 2, 1, 0),
		"starts field cut":   append(append([]byte{}, factPrefix...), 0, factStarts, 1, 0, 0, 1, 2, 'w'),
		"huge starts":        append(append(append([]byte{}, factPrefix...), 0, factStarts), huge...),
		"no waits":           append(append([]byte{}, factPrefix...), 0, factWaits, 0),
		"waits field cut":    append(append([]byte{}, factPrefix...), 0, factWaits, 1, 0, 2, 'w'),
		"huge waits":         append(append(append([]byte{}, factPrefix...), 0, factWaits), huge...),
		"left over waits":    append(append([]byte{}, factPrefix...), 0, factWaits, 1, 0, 0, 0),
		"no heldWrites":      append(append([]byte{}, factPrefix...), 0, factHeldWrites, 0),
		"huge heldWrites":    append(append(append([]byte{}, factPrefix...), 0, factHeldWrites), huge...),
		"empty":              {},
		"flags only":         {0},
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeFact(data); err == nil {
				t.Fatalf("GobDecode accepted corrupt payload %v", data)
			}
		})
	}
}

// FuzzFuncFactDecode: decoding arbitrary bytes never panics, and whatever decodes re-encodes to a
// payload that decodes to the same fact.
func FuzzFuncFactDecode(f *testing.F) {
	seeds := []*FuncFact{
		{},
		{Fresh: true, Unknown: true, Leaks: []bool{true, false, true}, Writes: []bool{true}},
		{
			Leaks: []bool{true, false, false, true, false, false, false, false, true}, Iso: []bool{false, true},
			Spawns: []bool{false, false, true}, FreshResult: []bool{true, false}, Writes: []bool{true, false, true},
			Links:        []Link{{A: 0, DepthA: 1, B: 2, DepthB: 0}, {A: -1, DepthA: 3, B: 4, DepthB: 5}},
			Acquires:     []acquire{{Param: 0, Free: -1, Steps: ".mu", Mode: lockWrite}, {Param: -1, Free: 2, Mode: lockRead}},
			ChanReleases: []bool{false, true, false},
			FutureInit:   "errCh",
			FutureWait:   "ShutdownCh,errCh",
		},
		{Moves: []bool{false, true}, CallForwards: []callForwardRule{{targetParam: 0, slot: 0, argParam: 1}, {targetParam: 3, slot: 200, argParam: 2}}},
		{CallForwards: []callForwardRule{{targetParam: 1, slot: 0, argParam: 0}}},
		{Starts: []startEffect{{callback: 1, sync: 0, field: "wg"}, {callback: 200, repeated: true, sync: -1}}},
		{Leaks: []bool{true}, CallForwards: []callForwardRule{{targetParam: 1, slot: 0, argParam: 0}}, Waits: []waitEffect{{sync: 0, field: "wg"}, {sync: 1}}},
		{Leaks: []bool{true}, CallForwards: []callForwardRule{{targetParam: 1, slot: 0, argParam: 0}}, HeldWrites: []bool{true}},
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
func TestFuncFactCallForwards(t *testing.T) {
	want := &FuncFact{
		Leaks: []bool{true, true}, Moves: []bool{false, true},
		CallForwards: []callForwardRule{{targetParam: 0, slot: 1, argParam: 1}, {targetParam: 300, slot: 0, argParam: 1}},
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
		if got, err := decodeFact(raw[:n]); err == nil && got.CallForwards != nil {
			t.Errorf("the first %d of %d bytes decode to %+v", n, len(raw), got)
		}
	}
}
