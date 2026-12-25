package ownership_test

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

// wantGuardLines checks that the lines of src marked REPORT have a SAFE009, and no others.
func wantGuardLines(t *testing.T, src string) {
	t.Helper()
	var want []string
	for i, l := range strings.Split(src, "\n") {
		if strings.Contains(l, "// REPORT") {
			want = append(want, strconv.Itoa(i+1))
		}
	}
	checkGuardLines(t, advDiagLines(t, src, "SAFE009"), want)
}

func checkGuardLines(t *testing.T, diags, want []string) {
	t.Helper()
	var got []string
	for _, d := range diags {
		line, _, _ := strings.Cut(d, ":")
		got = append(got, line)
	}
	for _, l := range want {
		if !slices.Contains(got, l) {
			t.Errorf("line %s has no SAFE009", l)
		}
	}
	for i, l := range got {
		if !slices.Contains(want, l) {
			t.Errorf("unwanted SAFE009 at line %s", diags[i])
		}
	}
}

// TestUnlockUnderAnotherName: an unlock through a second name of the held mutex (a pointer variable,
// an element, a getter, a helper) released nothing, so what followed was taken to be guarded.
func TestUnlockUnderAnotherName(t *testing.T) {
	wantGuardLines(t, `package p

import (
	"sync"
	"time"
	"unsafe"
)

type S struct {
	mu sync.Mutex
	//gosree:guarded_by mu
	n int
	//gosree:guarded_by mu
	kids []*S
}

func (s *S) unlock() { s.mu.Unlock() }

var (
	mu, other sync.Mutex
	//gosree:guarded_by mu
	nums []int
	//gosree:guarded_by mu
	total int
	gs    S
	gsp   = &gs
	gmp   = &mu
	gms   = []*sync.Mutex{&mu}
)

func get() *sync.Mutex { return &mu }
func un(m *sync.Mutex) { m.Unlock() }
func un2(m *sync.Mutex) { un(m) }
func unl(ms []*sync.Mutex) { un(ms[0]) }
func both() { other.Unlock(); gmp.Unlock() }
func swap(f func()) { gmp.Unlock(); f(); gmp.Lock() }

func m1() { mu.Lock(); un(gmp); nums = append(nums, 1) } // REPORT
func m2() { mu.Lock(); un2(get()); nums = append(nums, 1) } // REPORT
func m3() { mu.Lock(); unl(gms); nums = append(nums, 1) } // REPORT
func m4() { mu.Lock(); both(); nums = append(nums, 1) } // REPORT
func m5() { mu.Lock(); go func() { mu.Unlock() }(); nums = append(nums, 1) } // REPORT
func m6() { mu.Lock(); go func() { gmp.Unlock() }(); nums = append(nums, 1) } // REPORT
func m7() { mu.Lock(); go un(gmp); nums = append(nums, 1) } // REPORT
func m8() { gs.mu.Lock(); gsp.mu.Unlock(); println(len(nums2)); gs.n = 1 } // REPORT
func m9() { gs.mu.Lock(); gsp.unlock(); println(len(nums2)); gs.n = 1 } // REPORT
func m10(s *S) { ms := []*sync.Mutex{&s.mu}; s.mu.Lock(); ms[len(ms)-1].Unlock(); s.n = 1 } // REPORT
func m11(s *S) { ms := []*sync.Mutex{&s.mu}; s.mu.Lock(); for _, m := range ms { m.Unlock() }; s.n = 1 } // REPORT
func m12(s *S) { ss := []*S{s}; s.mu.Lock(); for _, q := range ss { q.mu.Unlock() }; s.n = 1 } // REPORT
func m13(s *S) { ss := []*S{s}; s.mu.Lock(); for _, q := range ss { q.unlock() }; s.n = 1 } // REPORT
func m14(s *S) { ms := []*sync.Mutex{&s.mu}; s.mu.Lock(); un(ms[len(ms)-1]); s.n = 1 } // REPORT
func m15(s, t *S, c bool) { p := &t.mu; if c { p = &s.mu }; s.mu.Lock(); p.Unlock(); println(p); s.n = 1 } // REPORT
func m16() { mu.Lock(); swap(func() { nums = append(nums, 1) }); mu.Unlock() } // REPORT
func m17() { mu.Lock(); time.AfterFunc(1, func() { mu.Unlock() }); nums = append(nums, 1) } // REPORT
func m18() { mu.Lock(); var o sync.Once; o.Do(func() { gmp.Unlock() }); nums = append(nums, 1) } // REPORT
func m19() { mu.Lock(); gmp.Lock(); gmp.Unlock(); gmp.Unlock(); nums = append(nums, 1) } // REPORT
func m20() { p := &other; gmq = p; mu.Lock(); gmq.Lock(); gmq = &mu; gmq.Unlock(); nums = append(nums, 1) } // REPORT
func reset() { gmq = &mu }
func m21() { gmq = &other; mu.Lock(); gmq.Lock(); reset(); gmq.Unlock(); nums = append(nums, 1) } // REPORT
func (s *S) swapG() { mu.Lock(); gmp.Unlock(); nums = append(nums, 1) } // REPORT
func m28(m *sync.Mutex, c bool) { mu.Lock(); if c { m.Lock() }; if !c { m.Unlock() }; nums = append(nums, 1) } // REPORT
func m29(m *sync.Mutex, c, d bool) { mu.Lock(); if c { m.Lock() }; if d { m.Unlock() }; nums = append(nums, 1) } // REPORT
func rec(n int) { if n > 0 { rec(n - 1); return }; gmp.Unlock() }
func m30() { mu.Lock(); rec(3); nums = append(nums, 1) } // REPORT
type Al sync.Mutex
var gal = (*Al)(&mu)
func m31() { mu.Lock(); (*sync.Mutex)(gal).Unlock(); nums = append(nums, 1) } // REPORT
func m22(c bool) { mu.Lock(); if c { gmp.Unlock() }; nums = append(nums, 1) } // REPORT
func m23() { mu.Lock(); defer func() { nums = append(nums, 1) }(); gmp.Unlock(); nums = append(nums, 2) } // REPORT
func m24() { var wg sync.WaitGroup; mu.Lock(); wg.Go(func() { mu.Unlock() }); nums = append(nums, 1) } // REPORT
var gmq *sync.Mutex
var nums2 []int
func m25(a *[1]*sync.Mutex) { a[0] = &mu; mu.Lock(); a[0].Unlock(); nums = append(nums, 1) } // REPORT
func m26(x any) { mu.Lock(); x.(*sync.Mutex).Unlock(); nums = append(nums, 1) } // REPORT
type G[T any] struct { mu sync.Mutex; v T
	//gosree:guarded_by mu
	n int
}
var gg G[int]
var ggp = &gg
func m27() { gg.mu.Lock(); ggp.mu.Unlock(); println(len(nums2)); gg.n = 1 } // REPORT

// The forms the review of the first fix found, each with a builtin and without one.

type L struct{ m *sync.Mutex }
type W struct{ *sync.Mutex }

var (
	gmm = map[string]*sync.Mutex{"a": &mu}
	gw  = W{&mu}
)

func c1(){ mu.Lock(); gms[0].Unlock(); nums=append(nums,1) } // REPORT
func c2(){ mu.Lock(); gms[0].Unlock(); total=1 } // REPORT
func c3(){ mu.Lock(); gmp.Unlock(); nums=append(nums,1) } // REPORT
func c4(){ mu.Lock(); gmp.Unlock(); total=1 } // REPORT
func c5(){ mu.Lock(); gmm["a"].Unlock(); nums=append(nums,1) } // REPORT
func c6(){ mu.Lock(); gmm["a"].Unlock(); total=1 } // REPORT
func c7(){ mu.Lock(); get().Unlock(); nums=append(nums,1) } // REPORT
func c8(){ mu.Lock(); get().Unlock(); total=1 } // REPORT
func c9(){ l:=L{&mu}; mu.Lock(); l.m.Unlock(); nums=append(nums,1) } // REPORT
func c10(){ l:=L{&mu}; mu.Lock(); l.m.Unlock(); total=1 } // REPORT
func c11(c bool){ p:=&other; if c {p=&mu}; mu.Lock(); p.Unlock(); nums=append(nums,1) } // REPORT
func c12(c bool){ p:=&other; if c {p=&mu}; mu.Lock(); p.Unlock(); total=1 } // REPORT
func c13(p *sync.Mutex){ mu.Lock(); p.Unlock(); nums=append(nums,1) } // REPORT
func c14(p *sync.Mutex){ mu.Lock(); p.Unlock(); total=1 } // REPORT
func c17(){ ms:=[]*sync.Mutex{&mu}; mu.Lock(); ms[0].Unlock(); nums=append(nums,1) } // REPORT
func c18(){ ms:=[]*sync.Mutex{&mu}; mu.Lock(); ms[0].Unlock(); total=1 } // REPORT
func c19(){ mu.Lock(); for _,m:=range []*sync.Mutex{&mu} { m.Unlock() }; nums=append(nums,1) } // REPORT
func c20(){ mu.Lock(); for _,m:=range []*sync.Mutex{&mu} { m.Unlock() }; total=1 } // REPORT
func c21(ms []*sync.Mutex){ ms=append(ms,&mu); mu.Lock(); ms[len(ms)-1].Unlock(); total=1 } // REPORT
func c22(){ ch:=make(chan *sync.Mutex,1); ch<-&mu; mu.Lock(); (<-ch).Unlock(); nums=append(nums,1) } // REPORT
func ha(ms []*sync.Mutex){ ms[0].Unlock() }
func c23(){ ms:=[]*sync.Mutex{&mu}; mu.Lock(); ha(ms); nums=append(nums,1) } // REPORT
func c24(){ mu.Lock(); ha(gms); nums=append(nums,1) } // REPORT
func hg(){ gms[0].Unlock() }
func c25(){ mu.Lock(); hg(); nums=append(nums,1) } // REPORT
func hg2(){ gmp.Unlock() }
func c26(){ mu.Lock(); hg2(); nums=append(nums,1) } // REPORT
func c27(){ mu.Lock(); hg2(); total=1 } // REPORT
func c28(){ mu.Lock(); p:=(*sync.Mutex)(unsafe.Pointer(&mu)); p.Unlock(); nums=append(nums,1) } // REPORT
func c29(){ mu.Lock(); p:=(*sync.Mutex)(unsafe.Add(unsafe.Pointer(&mu),0)); p.Unlock(); total=1 } // REPORT
func c30(){ mu.Lock(); p:=unsafe.Slice(&mu,1); p[0].Unlock(); total=1 } // REPORT
func c31(p *S){ p.mu.Lock(); q:=unsafe.Slice(p,1); q[0].mu.Unlock(); p.n=1 } // REPORT
func fv(xs ...*sync.Mutex){ for _,x:=range xs { x.Unlock() } }
func c35(){ mu.Lock(); fv(&mu); nums=append(nums,1) } // REPORT
func c36(){ mu.Lock(); c:=sync.NewCond(&mu); c.L.Unlock(); nums=append(nums,1) } // REPORT
func c37(){ w:=W{&mu}; mu.Lock(); w.Unlock(); nums=append(nums,1) } // REPORT
func c38(){ mu.Lock(); gw.Unlock(); nums=append(nums,1) } // REPORT
func c39(){ mu.Lock(); gw.Unlock(); total=1 } // REPORT
`)
}

// TestUnlockOfAnotherMutex: code that locks and unlocks some other mutex keeps the package mutex it
// holds, although the address of each package mutex here is used as a value.
func TestUnlockOfAnotherMutex(t *testing.T) {
	wantGuardLines(t, `package p

import (
	"sync"
	"time"
)

type S struct {
	mu sync.Mutex
	//gosree:guarded_by mu
	n    int
	kids []*S
	next *S
}

func (s *S) inc() { s.mu.Lock(); s.n++; s.mu.Unlock() }
func (s *S) incd() { s.mu.Lock(); defer s.mu.Unlock(); s.n++ }
func (s *S) lock() { s.mu.Lock() }
func (s *S) unlock() { s.mu.Unlock() }

type T struct {
	mu sync.Mutex
	//gosree:guarded_by mu
	n int
}

var (
	mu, other sync.Mutex
	//gosree:guarded_by mu
	nums []int
	//gosree:guarded_by mu
	total int
	gs    S
	gsp   = &gs // every address below is used as a value
	gmp   = &mu
	opp   = &other
	list  []*sync.Mutex
	ts    []*T
	cond  = sync.NewCond(&mu)
)

func bal(m *sync.Mutex) { m.Lock(); m.Unlock() }
func lockFor(i int) *sync.Mutex { return list[i] }

func o1(c bool) { mu.Lock(); if c { other.Lock() }; if c { other.Unlock() }; nums = append(nums, 1); mu.Unlock() }
func o2(i int) { mu.Lock(); list[i].Lock(); list[i].Unlock(); nums = append(nums, 1); mu.Unlock() }
func o3() { mu.Lock(); for _, m := range list { m.Lock(); nums = append(nums, 1); m.Unlock() }; total++; mu.Unlock() }
func o4() { mu.Lock(); for i := range list { list[i].Lock(); total++; list[i].Unlock() }; total++; mu.Unlock() }
func o5(i int) { mu.Lock(); lockFor(i).Lock(); total++; lockFor(i).Unlock(); total++; mu.Unlock() }
func o6(i int) { mu.Lock(); ts[i].mu.Unlock(); nums = append(nums, 1); mu.Unlock() }
func o7() { gs.mu.Lock(); for _, k := range gs.kids { k.inc(); k.incd() }; gs.n++; gs.mu.Unlock() }
func o8(s *S) { s.mu.Lock(); for _, k := range s.kids { k.mu.Lock(); k.mu.Unlock(); k.inc() }; s.n++; s.mu.Unlock() }
func o9(m *sync.Mutex) { mu.Lock(); m.Lock(); total++; m.Unlock(); total++; mu.Unlock() }
func o10() { mu.Lock(); opp.Lock(); defer opp.Unlock(); nums = append(nums, 1); mu.Unlock() }
func o11() { mu.Lock(); bal(opp); nums = append(nums, 1); mu.Unlock() }
func o12() { mu.Lock(); for total == 0 { cond.Wait() }; nums = append(nums, 1); mu.Unlock() }
func o13() { mu.Lock(); go o1(true); go func() { mu.Lock(); total++; mu.Unlock() }(); nums = append(nums, 1); mu.Unlock() }
func o14() { mu.Lock(); if list[0].TryLock() { total++; list[0].Unlock() }; nums = append(nums, 1); mu.Unlock() }
func o16() { mu.Lock(); time.AfterFunc(1, func() { mu.Lock(); mu.Unlock() }); nums = append(nums, 1); mu.Unlock() }
func o17(s *S) { // hand over hand
	s.mu.Lock()
	for s.next != nil {
		next := s.next
		next.mu.Lock()
		s.mu.Unlock()
		next.n++
		s = next
	}
	s.mu.Unlock()
}
func o18(a, b *S, c bool) { a.mu.Lock(); if c { b.mu.Lock() }; if c { b.mu.Unlock() }; a.n++; a.mu.Unlock() }
func o19() { mu.Lock(); k := gs.kids[0]; k.lock(); total++; k.unlock(); nums = append(nums, 1); mu.Unlock() }
func o20() { gs.mu.Lock(); k := gs.kids[0]; k.lock(); gs.n++; k.unlock(); gs.n++; gs.mu.Unlock() }
func o21() { var l sync.Mutex; mu.Lock(); l.Unlock(); nums = append(nums, 1); mu.Unlock() }
func o22(s *S) { mu.Lock(); s.mu.Unlock(); nums = append(nums, 1); mu.Unlock() }
func o23() { var wg sync.WaitGroup; mu.Lock(); wg.Add(1); go func() { defer wg.Done(); other.Lock(); defer other.Unlock() }(); nums = append(nums, 1); mu.Unlock(); wg.Wait() }
func o24(m map[string]*sync.Mutex, k string) { mu.Lock(); m[k].Lock(); total++; m[k].Unlock(); total++; mu.Unlock() }
func o25(p *S) { mu.Lock(); gsp.mu.Lock(); gsp.mu.Unlock(); nums = append(nums, 1); mu.Unlock() }
func o26() { gmp.Lock(); defer gmp.Unlock(); other.Lock(); other.Unlock() }
func o29(m *sync.Mutex, c bool) { mu.Lock(); if c { m.Lock() }; total++; if c { m.Unlock() }; nums = append(nums, 1); mu.Unlock() }
func cbal(m *sync.Mutex, c bool) { if c { m.Lock() }; println(c); if c { m.Unlock() } }
func o30() { mu.Lock(); cbal(opp, true); nums = append(nums, 1); mu.Unlock() }
func o31(i int) { mu.Lock(); if m := list[i]; m.TryLock() { total++; m.Unlock() }; nums = append(nums, 1); mu.Unlock() }
func o27() { mu.Lock(); go gs.inc(); go gsp.incd(); nums = append(nums, 1); mu.Unlock() }
func o28() { mu.Lock(); if m := list[0]; m != nil { m.Lock(); defer m.Unlock(); total++ }; nums = append(nums, 1); mu.Unlock() }
`)
}

// TestUnlockExportedMutex: an exported package mutex may have a second name made by an importer. One
// that is not exported and whose address is never used as a value has none.
func TestUnlockExportedMutex(t *testing.T) {
	wantGuardLines(t, `package p

import "sync"

var (
	Mu   sync.Mutex // an importer may take its address and hand it back
	mine sync.Mutex // its address is never used as a value
	St   struct {
		mu sync.Mutex
		//gosree:guarded_by mu
		n int
	}
	//gosree:guarded_by Mu
	a int
	//gosree:guarded_by mine
	b int
	//gosree:guarded_by mine
	bs []int
)

func exported(p *sync.Mutex)      { Mu.Lock(); p.Unlock(); a = 1 } // REPORT
func exportedOther(p *sync.Mutex) { Mu.Lock(); p.Lock(); p.Unlock(); a = 1; Mu.Unlock() }
func inExported(p *sync.Mutex)    { St.mu.Lock(); p.Unlock(); St.n = 1 } // REPORT
func unexported(p *sync.Mutex)    { mine.Lock(); p.Unlock(); b = 1; bs = append(bs, 1); mine.Unlock() }
func unexportedAny(l sync.Locker) { mine.Lock(); l.Unlock(); b = 1 } // REPORT
`)
}

// TestUnlockByAnUnresolvedCall: a helper or a goroutine whose own call cannot be resolved (a hook, a
// method of an interface) may run any function of the package that is used as such a value.
func TestUnlockByAnUnresolvedCall(t *testing.T) {
	wantGuardLines(t, `package p

import "sync"

type S struct {
	mu sync.Mutex
	//gosree:guarded_by mu
	n int
	f func()
}
type I interface{ Do() }
type A struct{ m *sync.Mutex }

func (a A) Do() { a.m.Unlock() }

type Z struct{}

func (Z) Do() { mu.Unlock() }

var (
	mu    sync.Mutex
	plain sync.Mutex
	//gosree:guarded_by mu
	nums []int
	//gosree:guarded_by plain
	ps   []int
	gmp  = &mu
	hook = mu.Unlock
	h2   func() = func() { gmp.Unlock() }
	h3   func() = un
	loc  sync.Locker = &mu
	do   I = A{&mu}
	dz   I = Z{}
	hs   = &S{f: mu.Unlock}
	logf func(string)
)

func un() { mu.Unlock() }
func w1() { hook() }
func w2() { h2() }
func w3() { h3() }
func w4() { loc.Unlock() }
func w5(l sync.Locker) { l.Unlock() }
func w6() { do.Do() }
func w7(i I) { i.Do() }
func w8(f func()) { f() }
func w9(s *S) { s.f() }
func w10() { dz.Do() }
func w11() { w1() }
func lg() { logf("x") }

func b1() { mu.Lock(); w1(); nums = append(nums, 1) } // REPORT
func b2() { mu.Lock(); w2(); nums = append(nums, 1) } // REPORT
func b3() { mu.Lock(); w3(); nums = append(nums, 1) } // REPORT
func b4() { mu.Lock(); w4(); nums = append(nums, 1) } // REPORT
func b5() { mu.Lock(); w5(&mu); nums = append(nums, 1) } // REPORT
func b6() { mu.Lock(); w6(); nums = append(nums, 1) } // REPORT
func b7() { mu.Lock(); w7(A{gmp}); nums = append(nums, 1) } // REPORT
func b8() { mu.Lock(); w8(gmp.Unlock); nums = append(nums, 1) } // REPORT
func b9() { mu.Lock(); w9(hs); nums = append(nums, 1) } // REPORT
func b10() { mu.Lock(); w10(); nums = append(nums, 1) } // REPORT
func b11() { mu.Lock(); w11(); nums = append(nums, 1) } // REPORT
func b12() { mu.Lock(); w5(loc); nums = append(nums, 1) } // REPORT
func b13() { mu.Lock(); go hook(); nums = append(nums, 1) } // REPORT
func b14() { mu.Lock(); go loc.Unlock(); nums = append(nums, 1) } // REPORT
func b15() { mu.Lock(); go do.Do(); nums = append(nums, 1) } // REPORT
func b16() { mu.Lock(); w8(un); nums = append(nums, 1) } // REPORT
func b17() { mu.Lock(); w7(Z{}); nums = append(nums, 1) } // REPORT
func b18() { mu.Lock(); go w1(); nums = append(nums, 1) } // REPORT
func b19() { mu.Lock(); w8(hook); nums = append(nums, 1) } // REPORT
func b20(s *S) { s.mu.Lock(); w9(hs); s.n++; s.mu.Unlock() }
func b21() { plain.Lock(); w1(); lg(); w6(); go lg(); ps = append(ps, 1); plain.Unlock() }
`)
}

// TestUnresolvedCallThatUnlocksNothingHeld: such a call keeps the lock when nothing it can run leaves
// it unlocked.
func TestUnresolvedCallThatUnlocksNothingHeld(t *testing.T) {
	wantGuardLines(t, `package p

import (
	"fmt"
	"sort"
	"sync"
)

type Logger interface{ Printf(string, ...any) }
type lockf struct{}

func (lockf) Printf(string, ...any) { lmu.Lock(); defer lmu.Unlock(); count++ }

type S struct {
	mu sync.Mutex
	//gosree:guarded_by mu
	n    int
	cb   func()
	log  Logger
	less func(a, b int) bool
}

var (
	mu, lmu sync.Mutex
	//gosree:guarded_by mu
	nums []int
	//gosree:guarded_by lmu
	count int
	lg    Logger = lockf{}
	loc   sync.Locker = &lmu
	gmp   = &mu
	_     sync.Locker = &mu
)

func balanced() { mu.Lock(); nums = nil; mu.Unlock() }
var hook = balanced
func say(s string) { lg.Printf("x %s", s) }
func (s *S) say() { s.log.Printf("x"); fmt.Println(s.cb) }
func with(l sync.Locker, f func()) { l.Lock(); defer l.Unlock(); f() }
func bal(l sync.Locker) { l.Lock(); println("x"); l.Unlock() }
func fire() { hook() }

func r2() { mu.Lock(); bal(loc); nums = append(nums, 1); mu.Unlock() }
func r4(xs []int, s *S) { mu.Lock(); srt(xs, s.less); nums = append(nums, 1); mu.Unlock() }
func srt(xs []int, less func(a, b int) bool) { sort.Slice(xs, func(i, j int) bool { return less(xs[i], xs[j]) }) }
func r5() { mu.Lock(); go fire(); nums = append(nums, 1); mu.Unlock() }
func r6(e error) { mu.Lock(); msg(e); nums = append(nums, 1); mu.Unlock() }
func msg(e error) string { return e.Error() }
func lockIt() func(int) { mu.Lock(); return func(int) { mu.Unlock() } }
`)
}

// TestUnlockByAnotherPackage: the held mutex is handed, under a second name, to a function of another
// package that unlocks it.
func TestUnlockByAnotherPackage(t *testing.T) {
	const src = `package p

import (
	"sync"

	"testmod/lib"
)

var (
	mu  sync.Mutex
	gmp = &mu
	box = &lib.Box{M: &mu}
	ms  = []*sync.Mutex{&mu}
	reg lib.Reg
	//gosree:guarded_by mu
	nums []int
)

func a1() { mu.Lock(); lib.Un(gmp); nums = append(nums, 1) } // REPORT
func a2() { mu.Lock(); lib.UnBox(box); nums = append(nums, 1) } // REPORT
func a3() { mu.Lock(); lib.UnAll(ms); nums = append(nums, 1) } // REPORT
func a4() { mu.Lock(); lib.Run(func() { gmp.Unlock() }); nums = append(nums, 1) } // REPORT
func a5() { mu.Lock(); lib.Go(gmp.Unlock); nums = append(nums, 1) } // REPORT
func a6() { mu.Lock(); lib.UnL(gmp); nums = append(nums, 1) } // REPORT
func a7() { mu.Lock(); reg.Inc(); println(lib.Name(gmp)); nums = append(nums, 1); mu.Unlock() }
`
	pkgs := loadTempModule(t, "1.27", map[string]string{"p/p.go": src, "lib/l.go": `package lib

import "sync"

type Box struct{ M *sync.Mutex }

func Un(m *sync.Mutex)      { m.Unlock() }
func UnBox(b *Box)          { b.M.Unlock() }
func UnAll(ms []*sync.Mutex) { for _, m := range ms { m.Unlock() } }
func Run(f func())          { f() }
func Go(f func())           { go f() }

type Reg struct {
	mu sync.Mutex
	n  int
}

func (r *Reg) Inc()        { r.mu.Lock(); r.n++; r.mu.Unlock() }
func Name(m *sync.Mutex) bool { return m != nil }

func UnL(l sync.Locker) { l.Unlock() }
func With(l sync.Locker, f func()) { l.Lock(); defer l.Unlock(); f() }
`})
	g, err := checker.Analyze([]*analysis.Analyzer{ownership.Analyzer}, pkgs, nil)
	if err != nil {
		t.Fatal(err)
	}
	var diags, want []string
	for _, act := range g.Roots {
		for _, d := range act.Diagnostics {
			if strings.Contains(d.Message, "SAFE009") {
				diags = append(diags, fmt.Sprintf("%d: %s", act.Package.Fset.Position(d.Pos).Line, d.Message))
			}
		}
	}
	for i, l := range strings.Split(src, "\n") {
		if strings.Contains(l, "// REPORT") {
			want = append(want, strconv.Itoa(i+1))
		}
	}
	checkGuardLines(t, diags, want)
}

// TestUnlockPastTheLimits: a function with more unlocks of mutexes it does not hold than are kept is
// taken to unlock anything, and so is a walker that calls itself a field further on.
func TestUnlockPastTheLimits(t *testing.T) {
	var b strings.Builder
	b.WriteString(`package p

import "sync"

type S struct {
	mu   sync.Mutex
	next *S
	//gosree:guarded_by mu
	n int
}

var (
	mu  sync.Mutex
	gmp = &mu
	rws []*sync.RWMutex
	gs  S
	gsp = &gs
	//gosree:guarded_by mu
	total int
)

func walk(s *S) { if s != nil { walk(s.next); s.mu.Unlock() } }
func w() { gs.mu.Lock(); walk(gsp); gs.n = 1 } // REPORT
func m() { mu.Lock(); many(); total = 1 } // REPORT
func many() {
`)
	for i := range 80 {
		fmt.Fprintf(&b, "\trws[%d].Unlock()\n", i)
	}
	b.WriteString("\tgmp.Unlock()\n}\n")
	wantGuardLines(t, b.String())
}
