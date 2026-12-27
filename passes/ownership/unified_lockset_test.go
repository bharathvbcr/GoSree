package ownership_test

import (
	"reflect"
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

func TestFuncFactUnifiedGobRoundTrip(t *testing.T) {
	orig := &ownership.FuncFact{
		Leaks:          []bool{true, false, false, true, false, false, false, false, true},
		Iso:            []bool{false, true},
		Spawns:         []bool{false, false, true},
		Fresh:          true,
		FreshResult:    []bool{true, false},
		Writes:         []bool{true, false, true},
		Reads:          []bool{false, true, true, false, false, false, false, false, true},
		ReflectsStruct: []bool{false, false, true},
		Releases:       []bool{true, false, false, false, false, false, false, false, true},
		ReleasesGlobal: true,
		Links:          []ownership.Link{{A: 0, DepthA: 1, B: 2, DepthB: 0}},
		Unknown:        false,
	}
	raw, err := orig.GobEncode()
	if err != nil {
		t.Fatalf("GobEncode: %v", err)
	}
	var dec ownership.FuncFact
	if err := dec.GobDecode(raw); err != nil {
		t.Fatalf("GobDecode: %v", err)
	}
	if !reflect.DeepEqual(orig, &dec) {
		t.Fatalf("GobDecode mismatch:\n got: %+v\nwant: %+v", &dec, orig)
	}

	// Backward compatibility: v1 payload (bit 3 unset) decodes with empty v2 fields.
	v1 := []byte{
		0x01, // Fresh=true, Unknown=false, ReleasesGlobal=false, hasV2=false
		0, 0, 0, 0, 0,
		0, // 0 links
		0, // 0 acquires
	}
	var decV1 ownership.FuncFact
	if err := decV1.GobDecode(v1); err != nil {
		t.Fatalf("GobDecode v1: %v", err)
	}
	if !decV1.Fresh || decV1.ReleasesGlobal || len(decV1.Reads) != 0 || len(decV1.ReflectsStruct) != 0 || len(decV1.Releases) != 0 {
		t.Fatalf("unexpected v1 decode: %+v", decV1)
	}

	// Corrupt v2 payload (bit 3 set, truncated extended bool slices) must fail cleanly.
	corruptV2 := []byte{
		0x08, // hasV2=true
		0, 0, 0, 0, 0,
		0, // 0 links
		0, // 0 acquires
		0, // Reads (empty)
		// ReflectsStruct and Releases missing!
	}
	if err := (&ownership.FuncFact{}).GobDecode(corruptV2); err == nil {
		t.Fatalf("expected error decoding truncated v2 FuncFact payload")
	}
}

func TestUnifiedSinglePackageGuardChecks(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"p/p.go": `package p

import (
	"bytes"
	"fmt"
	"sync"
)

type S struct {
	mu   sync.RWMutex
	n    int64          //gosree:guarded_by mu
	m    map[string]int //gosree:guarded_by mu
	data []int          //gosree:guarded_by mu
	buf  bytes.Buffer   //gosree:guarded_by mu
	cond *sync.Cond
}

type Other struct {
	x int
}

func readInt(p *int64) int64 { return *p }
func writeInt(p *int64)      { *p = 1 }
func touchOther(o *Other)    { o.x++ }
func redirect(pp **S, to *S) { *pp = to }
func unlockAll(ss []*S) {
	for _, s := range ss {
		s.mu.Unlock()
	}
}

func newS() *S {
	s := &S{m: map[string]int{}}
	s.buf.WriteString("init") // constructor guardExempt preserved
	s.n = 42
	return s
}

func (s *S) readHelperChecks() int64 {
	s.mu.RLock()
	v := readInt(&s.n)
	s.mu.RUnlock()
	_ = v
	return readInt(&s.n) // want "SAFE009: field n is guarded by mu but is read here without holding it"
}

func (s *S) writeHelperChecks() {
	s.mu.RLock()
	writeInt(&s.n) // want "SAFE009: field n is guarded by mu but is written here without holding it"
	s.mu.RUnlock()

	s.mu.Lock()
	writeInt(&s.n)
	s.mu.Unlock()
}

func (s *S) bufferMethodChecks() int {
	s.mu.RLock()
	l := s.buf.Len()
	s.mu.RUnlock()
	s.buf.WriteString("bad") // want "SAFE009: field buf is guarded by mu but is written here without holding it"
	return l
}

func (s *S) flowSensitiveRedirect(a, b *S) {
	p := a
	p.mu.Lock()
	p.n = 1 // before redirect: p is still a
	redirect(&p, b)
	p.n = 2 // want "SAFE009: field n is guarded by mu but is written here without holding it"
	a.mu.Unlock()
}

func (s *S) unrelatedStructDoesNotDropLock(o *Other) {
	s.mu.Lock()
	touchOther(o)
	s.n = 1 // o cannot reach sync.RWMutex; s.mu remains held
	s.mu.Unlock()
}

func (s *S) indirectUnlockSlice() {
	s.mu.Lock()
	unlockAll([]*S{s})
	s.n = 1 // want "SAFE009: field n is guarded by mu but is written here without holding it"
}

func (s *S) indirectUnlockCond() {
	s.mu.Lock()
	s.cond.L.Unlock()
	s.n = 1 // want "SAFE009: field n is guarded by mu but is written here without holding it"
}

func (s *S) printUnlocked() {
	fmt.Println(s) // want "SAFE009: field n is guarded by mu" "SAFE009: field m is guarded by mu" "SAFE009: field data is guarded by mu" "SAFE009: field buf is guarded by mu"
}

// Symmetric lock-acquiring helper is NOT an asymmetric early-return leak.
func acquireHelper(s *S) {
	s.mu.Lock()
}

// Deferred unlock before early return is balanced.
func (s *S) balancedDefer(b bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b {
		return false
	}
	s.n++
	return true
}

// Asymmetric early return leaks s.mu.
func (s *S) asymmetricEarlyReturn(b bool) bool {
	s.mu.Lock()
	if b {
		return false // want "SAFE009: early return still holds s.mu while other return paths release it"
	}
	s.n++
	s.mu.Unlock()
	return true
}

// Defer registered after early return still leaks s.mu on the early path.
func (s *S) deferAfterEarlyReturn(b bool) bool {
	s.mu.Lock()
	if b {
		return false // want "SAFE009: early return still holds s.mu while other return paths release it"
	}
	defer s.mu.Unlock()
	s.n++
	return true
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "p")
}

func TestUnifiedCrossPackageGuardChecks(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"helper/helper.go": `package helper

import (
	"fmt"
	"sync"
)

var GlobalMu sync.Mutex

func ReadInt(p *int64) int64 { return *p } // want ReadInt:"ownership summary"
func WriteInt(p *int64)      { *p = 1 }    // want WriteInt:"ownership summary"
func FormatAny(v any) string { return fmt.Sprintf("%+v", v) } // want FormatAny:"ownership summary"
func IdSlice(xs []int) []int { return xs } // want IdSlice:"ownership summary"
func UnlockSlice(ms []*sync.RWMutex) { // want UnlockSlice:"ownership summary"
	for _, m := range ms {
		m.Unlock()
	}
}
func UnlockGlobal() { GlobalMu.Unlock() } // want UnlockGlobal:"ownership summary"
`,
		"caller/caller.go": `package caller

import (
	"helper"
	"sync"
)

type S struct {
	mu   sync.RWMutex
	n    int64 //gosree:guarded_by mu
	data []int //gosree:guarded_by mu
}

func (s *S) crossPkgReadWrite() int64 {
	s.mu.RLock()
	v := helper.ReadInt(&s.n)
	helper.WriteInt(&s.n) // want "SAFE009: field n is guarded by mu but is written here without holding it"
	s.mu.RUnlock()
	_ = helper.ReadInt(&s.n) // want "SAFE009: field n is guarded by mu but is read here without holding it"
	return v
}

func (s *S) crossPkgReflect() string {
	s.mu.RLock()
	ok := helper.FormatAny(s)
	s.mu.RUnlock()
	_ = ok
	return helper.FormatAny(s) // want "SAFE009: field n is guarded by mu" "SAFE009: field data is guarded by mu"
}

func (s *S) crossPkgIdLaunder() {
	s.mu.Lock()
	d := helper.IdSlice(s.data)
	s.mu.Unlock()
	d[0] = 1 // want "SAFE009: field data is guarded by mu but is written here without holding it"
}

func (s *S) crossPkgUnlockSlice() {
	s.mu.Lock()
	helper.UnlockSlice([]*sync.RWMutex{&s.mu})
	s.n = 1 // want "SAFE009: field n is guarded by mu but is written here without holding it"
}

var (
	gmu   sync.Mutex
	total int //gosree:guarded_by gmu
)

func crossPkgGlobalRelease() {
	gmu.Lock()
	helper.UnlockGlobal()
	total = 1 // want "SAFE009: package variable total is guarded by gmu but is written here without holding it"
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "helper", "caller")
}
