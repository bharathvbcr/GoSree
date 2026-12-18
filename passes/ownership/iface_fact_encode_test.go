package ownership

import (
	"reflect"
	"testing"
)

func TestFuncFactGobEncodeDecodeWithHolds(t *testing.T) {
	orig := &FuncFact{
		Iso:         []bool{false, true},
		Spawns:      []bool{true, false},
		Holds:   []string{"mu", "inner.lk"},
		Unknown: true,
	}
	raw, err := orig.GobEncode()
	if err != nil {
		t.Fatalf("GobEncode: %v", err)
	}
	var got FuncFact
	if err := got.GobDecode(raw); err != nil {
		t.Fatalf("GobDecode: %v", err)
	}
	if !reflect.DeepEqual(orig, &got) {
		t.Fatalf("round-trip mismatch:\n got: %#v\nwant: %#v", &got, orig)
	}
}

func TestFuncFactGobEncodeDecodeBackwardCompatWithoutHolds(t *testing.T) {
	orig := &FuncFact{
		Iso:    []bool{false, true},
		Spawns: []bool{false, true},
	}
	raw, err := orig.GobEncode()
	if err != nil {
		t.Fatalf("GobEncode: %v", err)
	}
	// Flag bit 1<<2 must not be set when Holds is empty.
	if raw[0]&(1<<2) != 0 {
		t.Fatalf("expected holds flag bit 0 when Holds is empty, got flags 0x%02x", raw[0])
	}
	var got FuncFact
	if err := got.GobDecode(raw); err != nil {
		t.Fatalf("GobDecode: %v", err)
	}
	if len(got.Holds) != 0 {
		t.Fatalf("expected empty Holds, got %v", got.Holds)
	}
	if !reflect.DeepEqual(orig.Iso, got.Iso) || !reflect.DeepEqual(orig.Spawns, got.Spawns) {
		t.Fatalf("round-trip mismatch:\n got: %#v\nwant: %#v", &got, orig)
	}
}

func TestFuncFactGobDecodeCorruptHoldsRejected(t *testing.T) {
	// flags = 1<<2 (holds present), five empty bool slices, 0 links, 0 acquires.
	prefix := []byte{1 << 2, 0, 0, 0, 0, 0, 0, 0}
	cases := map[string][]byte{
		"truncated holds count":   prefix,
		"huge holds count":        append(append([]byte{}, prefix...), advUvarints(1<<60)...),
		"truncated hold name len": append(append([]byte{}, prefix...), advUvarints(1)...),
		"truncated hold name":     append(append([]byte{}, prefix...), advUvarints(1, 5)...),
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			var f FuncFact
			if err := f.GobDecode(data); err == nil {
				t.Fatalf("expected error decoding corrupt Holds payload %q", name)
			}
		})
	}
}
