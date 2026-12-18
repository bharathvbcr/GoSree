package ownership

import (
	"encoding/binary"
	"reflect"
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

func TestFuncFactReadsAndReleasesRoundTrip(t *testing.T) {
	cases := []*FuncFact{
		{},
		{
			Reads: []bool{true, false, true},
		},
		{
			Releases: []releaseFact{
				{Param: 0, Steps: ".0", Prefix: false},
				{Param: 1, Steps: "", Prefix: true},
			},
		},
		{
			Fresh:       true,
			Leaks:       []bool{false, true},
			Iso:         []bool{true, false},
			Spawns:      []bool{false, false},
			FreshResult: []bool{true},
			Writes:      []bool{false, true},
			Reads:       []bool{true, true},
			Links:       []Link{{A: 0, DepthA: 0, B: 2, DepthB: 0}},
			Acquires:    []acquire{{Param: 0, Free: -1, Steps: ".0", Mode: lockRead}},
			Releases:    []releaseFact{{Param: 1, Steps: ".mu", Prefix: true}},
		},
	}
	for i, want := range cases {
		raw, err := want.GobEncode()
		if err != nil {
			t.Fatalf("case %d GobEncode: %v", i, err)
		}
		got := &FuncFact{}
		if err := got.GobDecode(raw); err != nil {
			t.Fatalf("case %d GobDecode: %v", i, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("case %d round trip mismatch:\n got %+v\nwant %+v", i, got, want)
		}
	}

	// Backward compatibility: legacy payload with flags=0 (no Reads/Releases section).
	legacy := []byte{0, 0, 0, 0, 0, 0, 0, 0}
	gotLegacy := &FuncFact{}
	if err := gotLegacy.GobDecode(legacy); err != nil {
		t.Fatalf("legacy decode failed: %v", err)
	}
	if gotLegacy.Reads != nil || gotLegacy.Releases != nil {
		t.Fatalf("expected nil Reads/Releases for legacy payload, got %+v", gotLegacy)
	}

	// Corrupt Releases payloads must be rejected without panicking.
	baseWithRelFlag := []byte{1 << 3, 0, 0, 0, 0, 0, 0, 0}
	corruptCases := map[string][]byte{
		"releases count past data":    append(append([]byte{}, baseWithRelFlag...), 0x80, 0x80, 0x40),
		"release truncated param":     append(append([]byte{}, baseWithRelFlag...), 1, 0x80),
		"release steps past end":      append(append([]byte{}, baseWithRelFlag...), 1, 0, 5, 'a', 'b', 0),
		"release missing prefix byte": append(append([]byte{}, baseWithRelFlag...), 1, 0, 1, 'a'),
		"reads flag truncated":        []byte{1 << 2, 0, 0, 0, 0, 0, 0, 0, 17, 0xff},
	}
	for name, data := range corruptCases {
		t.Run(name, func(t *testing.T) {
			if err := (&FuncFact{}).GobDecode(data); err == nil {
				t.Fatalf("GobDecode accepted corrupt payload %v", data)
			}
		})
	}
	// Ensure uvarint overflow for releases count is rejected.
	overflow := append(append([]byte{}, baseWithRelFlag...), binary.AppendUvarint(nil, 1<<63)...)
	if err := (&FuncFact{}).GobDecode(overflow); err == nil {
		t.Fatal("GobDecode accepted 2^63 releases count")
	}
}

func TestCrossPackageReadsReleasesAndCellInvalidation(t *testing.T) {
	files := map[string]string{
		"lib/lib.go": `package lib

import "sync"

func ReadInt(p *int) int { return *p }

func WriteInt(p *int) { *p = 42 }

func NoopInt(p *int) { _ = p }

func UnlockAll(ms []*sync.Mutex) {
	for _, m := range ms {
		m.Unlock()
	}
}

func ReadPtr[T any](pp **T) *T { return *pp }

func Redirect[T any](pp **T, to *T) { *pp = to }
`,
		"caller/caller.go": `package caller

import (
	"bytes"
	"sync"

	"lib"
)

type Box struct {
	rw  sync.RWMutex
	n   int          //gosree:guarded_by rw
	buf bytes.Buffer //gosree:guarded_by rw
	mu  sync.Mutex
	val int //gosree:guarded_by mu
}

// Read-only cross-package helper and stdlib method under RLock are accepted.
func (b *Box) readUnderRLock() (int, int) {
	b.rw.RLock()
	defer b.rw.RUnlock()
	return lib.ReadInt(&b.n), b.buf.Len()
}

// Mutating cross-package helper under RLock is rejected.
func (b *Box) writeUnderRLock() {
	b.rw.RLock()
	defer b.rw.RUnlock()
	lib.WriteInt(&b.n) // want ` + "`SAFE009: field n is guarded by rw but is written here without holding it`" + `
}

// Mutating stdlib method under RLock is rejected.
func (b *Box) bufWriteUnderRLock() {
	b.rw.RLock()
	defer b.rw.RUnlock()
	b.buf.WriteString("hi") // want ` + "`SAFE009: field buf is guarded by rw but is written here without holding it`" + `
}

// Read-only cross-package helper without lock is rejected.
func (b *Box) readUnlocked() int {
	return lib.ReadInt(&b.n) // want ` + "`SAFE009: field n is guarded by rw but is read here without holding it`" + `
}

// Cross-package container release drops b.mu.
func (b *Box) crossPkgUnlockAll() {
	b.mu.Lock()
	lib.UnlockAll([]*sync.Mutex{&b.mu})
	b.val++ // want ` + "`SAFE009: field val is guarded by mu but is written here without holding it`" + `
}

// Cross-package read-only pointer helper preserves lock rooted at local cell p.
func cellReadOnlyPreservesLock(a *Box) {
	p := a
	p.mu.Lock()
	_ = lib.ReadPtr(&p)
	p.val++
	p.mu.Unlock()
}

// Cross-package redirect(&p, b) invalidates lock rooted at local cell p.
func cellRedirectInvalidatesLock(a, b *Box) {
	p := a
	p.mu.Lock()
	lib.Redirect(&p, b)
	p.val++ // want ` + "`SAFE009: field val is guarded by mu but is written here without holding it`" + `
	a.mu.Unlock()
}
`,
	}
	dir, cleanup, err := analysistest.WriteFiles(files)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "caller")
}

func TestInterfaceHoldsConcreteLockedVsAbstract(t *testing.T) {
	files := map[string]string{
		"ifaceholds/ifaceholds.go": `package ifaceholds

import "sync"

type S struct {
	mu sync.Mutex
	n  int //gosree:guarded_by mu
}

//gosree:holds mu
func (s *S) bumpLocked() { s.n++ }

type bumper interface{ bumpLocked() }

var _ bumper = (*S)(nil)

func abstractCall(b bumper) {
	b.bumpLocked() // want ` + "`SAFE009: bumpLocked requires mu to be held`" + `
}

func concreteLocked(s *S) {
	s.mu.Lock()
	var b bumper = s
	b.bumpLocked()
	s.mu.Unlock()
}
`,
	}
	dir, cleanup, err := analysistest.WriteFiles(files)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "ifaceholds")
}
