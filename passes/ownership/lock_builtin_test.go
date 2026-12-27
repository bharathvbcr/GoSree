package ownership_test

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"

	"github.com/bharathvbcr/gosree/internal/sharedstd/checker"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

// wantGuardLines checks that the lines of src marked REPORT, and no others, are among diags.
func wantGuardLines(t *testing.T, src string, diags []string) {
	t.Helper()
	var want, got []string
	for i, l := range strings.Split(src, "\n") {
		if strings.Contains(l, "// REPORT") {
			want = append(want, strconv.Itoa(i+1))
		}
	}
	for _, d := range diags {
		line, _, _ := strings.Cut(d, ":")
		got = append(got, line)
	}
	slices.Sort(want)
	slices.Sort(got)
	got = slices.Compact(got)
	if !slices.Equal(got, want) {
		t.Errorf("SAFE009 at lines %v, want %v:\n%s\n%s", got, want, strings.Join(diags, "\n"), src)
	}
}

// runGuardCases checks each source as a package of its own, all in one module with the packages of
// extra. A case name may hold any characters but "/".
func runGuardCases(t *testing.T, cases, extra map[string]string) {
	t.Helper()
	files := maps.Clone(extra)
	if files == nil {
		files = map[string]string{}
	}
	dir := map[string]string{}
	for i, name := range slices.Sorted(maps.Keys(cases)) {
		dir["testmod/c"+strconv.Itoa(i)] = name
		files["c"+strconv.Itoa(i)+"/p.go"] = cases[name]
	}
	g, err := checker.Analyze([]*analysis.Analyzer{ownership.Analyzer}, loadTempModule(t, "1.27", files), nil)
	if err != nil {
		t.Fatal(err)
	}
	diags := map[string][]string{}
	for _, act := range g.Roots {
		name, ok := dir[act.Package.PkgPath]
		if !ok {
			continue
		}
		delete(dir, act.Package.PkgPath)
		if act.Err != nil {
			t.Errorf("%s: %v", name, act.Err)
		}
		for _, d := range act.Diagnostics {
			if strings.Contains(d.Message, "SAFE009") {
				diags[name] = append(diags[name], fmt.Sprintf("%d: %s", act.Package.Fset.Position(d.Pos).Line, d.Message))
			}
		}
	}
	if len(dir) > 0 {
		t.Errorf("not analysed: %v", dir)
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) { wantGuardLines(t, src, diags[name]) })
	}
}

// TestLockHeldAcrossBuiltin: a builtin was taken for a call of something unknown, which may unlock
// any package mutex, so in nums = append(nums, x) the store of the result was reported as made
// without the lock taken on the line above. Each mutex here has one name and is unlocked only by a
// function that locked it.
func TestLockHeldAcrossBuiltin(t *testing.T) {
	const src = `package p

import "sync"

type lock struct{ sync.Mutex }

var (
	mu    sync.Mutex
	other = sync.Mutex{}
	rw    sync.RWMutex
	//gosree:guarded_by mu
	nums []int
	//gosree:guarded_by mu
	total int
	//gosree:guarded_by mu
	byName = map[string]int{}
	//gosree:guarded_by rw
	seen []int
	//gosree:guarded_by other
	rest []int

	st = struct {
		mu sync.Mutex
		//gosree:guarded_by mu
		list []int
		wg   sync.WaitGroup
	}{list: []int{1}}
	emb struct {
		lock
		//gosree:guarded_by lock
		list []int
	}
)

// The lock is held across the builtin.

func appendOne(x int) {
	mu.Lock()
	nums = append(nums, x)
	mu.Unlock()
}

func appendDeferred(x int) {
	mu.Lock()
	defer mu.Unlock()
	nums = append(nums, x)
	nums = append(nums, x, x)
}

func appendSpread(ys []int) {
	mu.Lock()
	defer mu.Unlock()
	nums = append(nums, ys...)
	nums = append([]int{1}, ys...)
}

func appendRW(x int) {
	rw.Lock()
	defer rw.Unlock()
	seen = append(seen, x)
}

func readRW() int {
	rw.RLock()
	defer rw.RUnlock()
	println(len(seen))
	return seen[0]
}

func appendInitialised(x int) {
	other.Lock()
	defer other.Unlock()
	rest = append(rest, x)
}

func appendField(x int) {
	st.wg.Add(1) // the address of another field
	defer st.wg.Done()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.list = append(st.list, x)
}

func appendInClosure(x int) {
	func() {
		mu.Lock()
		defer mu.Unlock()
		nums = append(nums, x)
	}()
}

func appendInCalledClosure(x int) {
	mu.Lock()
	func() {
		println(x)
		nums = append(nums, x)
	}()
	mu.Unlock()
}

func appendInGoroutine(x int) {
	go func() {
		mu.Lock()
		defer mu.Unlock()
		nums = append(nums, x)
	}()
}

//gosree:holds mu
func appendHolds(x int) {
	nums = append(nums, x)
	total++
}

func callHolds(x int) {
	mu.Lock()
	defer mu.Unlock()
	nums = append(nums, x)
	appendHolds(x)
}

func appendTry(x int) {
	if mu.TryLock() {
		defer mu.Unlock()
		nums = append(nums, x)
	}
}

func appendTryOrReturn(x int) {
	if !mu.TryLock() {
		return
	}
	nums = append(nums, x)
	mu.Unlock()
}

func appendTryOrLock(x int) {
	ok := mu.TryLock()
	if !ok {
		println("contended")
		mu.Lock()
	}
	nums = append(nums, x)
	mu.Unlock()
}

func appendTryTestedTwice(x int) {
	ok := mu.TryLock()
	if ok {
		nums = append(nums, x)
	}
	println(ok)
	if ok {
		nums = append(nums, x)
		mu.Unlock()
	}
}

func appendTryInLoop(x int) {
	for {
		ok := mu.TryLock()
		if ok {
			nums = append(nums, x)
		}
		if ok {
			nums = append(nums, x)
			mu.Unlock()
		}
	}
}

func appendTryAfterUnlock(x int) {
	mu.Lock()
	nums = append(nums, x)
	mu.Unlock()
	if mu.TryLock() {
		nums = append(nums, x)
		mu.Unlock()
	}
	if ok := mu.TryLock(); ok {
		nums = append(nums, x)
		mu.Unlock()
	}
}

func appendBranches(c bool, x int) {
	mu.Lock()
	nums = append(nums, x)
	if c {
		mu.Unlock()
		return
	}
	nums = append(nums, x)
	mu.Unlock()
	for range x {
		mu.Lock()
		nums = append(nums, x)
		mu.Unlock()
		println(x)
	}
}

func otherLocks(m *sync.Mutex, l sync.Locker, x int) {
	mu.Lock()
	defer mu.Unlock()
	m.Lock()
	nums = append(nums, x)
	m.Unlock()
	nums = append(nums, x)
}

func otherBuiltins(ys []int, ch chan int) {
	mu.Lock()
	defer mu.Unlock()
	total = len(ys)
	total = cap(ys)
	total = min(total, len(nums))
	copy(nums, ys)
	total++
	delete(byName, "a")
	total++
	clear(byName)
	total++
	close(ch)
	total++
}

// The lock is not held.

func appendUnlocked(x int) {
	nums = append(nums, x) // REPORT
}

func appendAfterUnlock(x int) {
	mu.Lock()
	nums = append(nums, x)
	mu.Unlock()
	nums = append(nums, x) // REPORT
}

func appendOtherLock(x int) {
	other.Lock()
	defer other.Unlock()
	nums = append(nums, x) // REPORT
}

func appendReadLock(x int) {
	rw.RLock()
	defer rw.RUnlock()
	seen = append(seen, x) // REPORT
}

func appendOnGoroutine(x int) {
	mu.Lock()
	defer mu.Unlock()
	println(x)
	go func() { nums = append(nums, x) }() // REPORT
}

func appendArgUnknown(f func() int) {
	mu.Lock()
	defer mu.Unlock()
	nums = append(nums, f()) // REPORT
}
`
	wantGuardLines(t, src, advDiagLines(t, src, "SAFE009"))
}

// aliasHead is what each package of TestLockForgottenAtBuiltin starts with.
const aliasHead = `package p

import (
	"slices"
	"sync"
	"time"
)

var _ = slices.Max[[]int]
var _ time.Time
var mu, other sync.Mutex
var rw sync.RWMutex

//gosree:guarded_by mu
var nums []int

//gosree:guarded_by rw
var seen []int
`

// TestLockForgottenAtBuiltin: a report of an access after an unlock that the walk does not see comes
// from forgetting the lock at the builtin, so one is still made wherever there may be such an unlock.
// Each case is a package of its own, since one use of a mutex that is not simple counts for all of it.
func TestLockForgottenAtBuiltin(t *testing.T) {
	const mine = "func f() { mu.Lock(); nums = append(nums, 1); mu.Unlock() }"
	cases := map[string]string{
		// A second name.
		"pointer variable":  "var gmp = &mu\nfunc f() { mu.Lock(); gmp.Unlock(); nums = append(nums, 1) } // REPORT",
		"set in init":       "var gmp *sync.Mutex\nfunc init() { gmp = &mu }\nfunc f() { mu.Lock(); gmp.Unlock(); nums = append(nums, 1) } // REPORT",
		"set in a method":   "var gmp *sync.Mutex\ntype T int\nfunc (T) set() { gmp = &mu }\nfunc f() { mu.Lock(); gmp.Unlock(); nums = append(nums, 1) } // REPORT",
		"set in a literal":  "var gmp *sync.Mutex\nvar set = func() { gmp = &mu }\nfunc f() { mu.Lock(); gmp.Unlock(); nums = append(nums, 1) } // REPORT",
		"local":             "func f() { p := &mu; ps := []*sync.Mutex{p}; mu.Lock(); ps[0].Unlock(); nums = append(nums, 1) } // REPORT",
		"getter":            "func get() *sync.Mutex { return &mu }\nfunc f() { mu.Lock(); get().Unlock(); nums = append(nums, 1) } // REPORT",
		"phi":               "func f(c bool) { p := &other; if c { p = &mu }; mu.Lock(); p.Unlock(); nums = append(nums, 1) } // REPORT",
		"converted":         "type M sync.Mutex\nvar gal = (*M)(&mu)\nfunc f() { mu.Lock(); (*sync.Mutex)(gal).Unlock(); nums = append(nums, 1) } // REPORT",
		"locker":            "var l sync.Locker = &mu\nfunc f() { mu.Lock(); l.Unlock(); nums = append(nums, 1) } // REPORT",
		"rlocker":           "var l = rw.RLocker()\nfunc rel(l sync.Locker) { l.Unlock() }\nfunc f() { rw.RLock(); rel(l); println(len(nums2)); _ = seen[0] } // REPORT\nvar nums2 []int",
		"appended":          "func f(ms []*sync.Mutex) { mu.Lock(); ms = append(ms, &mu); ms[len(ms)-1].Unlock(); nums = nil } // REPORT",
		"copied":            "func f(ms []*sync.Mutex) { mu.Lock(); copy(ms, []*sync.Mutex{&mu}); ms[0].Unlock(); nums = nil } // REPORT",
		"earlier lock over": "var gmp = &mu\nfunc f(c bool) { if c { gmp.Lock(); gmp.Unlock() }; mu.Lock(); if c { gmp.Unlock() }; nums = append(nums, 1) } // REPORT",

		// Its Unlock, or a function that makes it, as a value.
		"method value":          "var u = mu.Unlock\nfunc f() { mu.Lock(); u(); nums = append(nums, 1) } // REPORT",
		"appended method value": "func f(fs []func()) { mu.Lock(); fs = append(fs, mu.Unlock); fs[len(fs)-1](); nums = nil } // REPORT",
		"named function":        "func un() { mu.Unlock() }\nvar u = un\nfunc call(f func()) { f() }\nfunc f() { mu.Lock(); call(u); nums = append(nums, 1) } // REPORT",
		"argument":              "func un() int { mu.Unlock(); return 1 }\nfunc f() { mu.Lock(); nums = append(nums, un()) } // REPORT",
		"interface method":      "type Z struct{}\nfunc (Z) Do() { mu.Unlock() }\nvar z interface{ Do() } = Z{}\nfunc do() { z.Do() }\nfunc f() { mu.Lock(); do(); nums = append(nums, 1) } // REPORT",
		"goroutine":             "func f() { mu.Lock(); go func() { mu.Unlock() }(); nums = append(nums, 1) } // REPORT",
		"go unlock":             "func f() { mu.Lock(); go mu.Unlock(); nums = append(nums, 1) } // REPORT",
		"deferred in goroutine": "func f() { mu.Lock(); go func() { defer mu.Unlock() }(); nums = append(nums, 1) } // REPORT",
		"another package":       "func f() { mu.Lock(); time.AfterFunc(1, func() { mu.Unlock() }); nums = append(nums, 1) } // REPORT",
		"waitgroup":             "func f(wg *sync.WaitGroup) { mu.Lock(); wg.Go(func() { mu.Unlock() }); nums = append(nums, 1) } // REPORT",
		"range func":            "func seq(y func(int) bool) { y(1) }\nfunc f() { mu.Lock(); for range seq { mu.Unlock() }; nums = append(nums, 1) } // REPORT",

		// Unlocks of a function that may not have locked it.
		"only on a branch":  "func un(c bool) { if c { mu.Lock() }; mu.Unlock() }\nfunc f() { mu.Lock(); go un(false); nums = append(nums, 1) } // REPORT",
		"second unlock":     "func un() { mu.Lock(); mu.Unlock(); mu.Unlock() }\nfunc f() { mu.Lock(); go un(); nums = append(nums, 1) } // REPORT",
		"second deferred":   "func un() { mu.Lock(); defer mu.Unlock(); mu.Unlock() }\nfunc f() { mu.Lock(); go un(); nums = append(nums, 1) } // REPORT",
		"two deferred":      "func un() { mu.Lock(); defer mu.Unlock(); defer mu.Unlock() }\nfunc f() { mu.Lock(); go un(); nums = append(nums, 1) } // REPORT",
		"deferred in range": "func seq(y func(int) bool) { y(1); y(2) }\nfunc un() { for range seq { mu.Lock(); defer mu.Unlock(); mu.Unlock() } }\nfunc f() { mu.Lock(); go un(); nums = append(nums, 1) } // REPORT",
		"go second unlock":  "func un() { mu.Lock(); go mu.Unlock(); mu.Unlock() }\nfunc f() { mu.Lock(); go un(); nums = append(nums, 1) } // REPORT",
		"failed try":        "func un() { mu.TryLock(); mu.Unlock() }\nfunc f() { mu.Lock(); go un(); nums = append(nums, 1) } // REPORT",
		"swapped":           "func swap() { mu.Unlock(); println(); mu.Lock() }\nfunc f() { mu.Lock(); go swap(); nums = append(nums, 1) } // REPORT",
		"overwritten":       "func f() { mu.Lock(); mu = sync.Mutex{}; nums = append(nums, 1) } // REPORT",

		// The walk takes the lock at each test of a TryLock result, an old one too.
		"old try":             "func f() { ok := mu.TryLock(); if ok { mu.Unlock() }; if ok { nums = append(nums, 1) } } // REPORT",
		"old try, len":        "func f() { ok := mu.TryLock(); if ok { mu.Unlock() }; if ok { println(); nums = nil } } // REPORT",
		"old try, negated":    "func f() { busy := !mu.TryLock(); if busy { return }; mu.Unlock(); if !busy { nums = append(nums, 1) } } // REPORT",
		"old try, compared":   "func f() { ok := mu.TryLock(); if ok { mu.Unlock() }; if ok == true { nums = append(nums, 1) } } // REPORT",
		"old try in a loop":   "func f() { ok := mu.TryLock(); for range 2 { if ok { nums = append(nums, 1); mu.Unlock() } } } // REPORT",
		"old try, tried anew": "func f() { ok := mu.TryLock(); if ok { mu.Unlock() }; if mu.TryLock() { mu.Unlock() }; if ok { nums = append(nums, 1) } } // REPORT",
		"old try, read":       "func f() { ok := rw.TryRLock(); if ok { rw.RUnlock() }; if ok { println(); _ = seen[0] } } // REPORT",
		"old try in closure":  "func f() { func() { ok := mu.TryLock(); if ok { mu.Unlock() }; if ok { nums = append(nums, 1) } }() } // REPORT",
		"old try, one block":  "func f() { ok := mu.TryLock(); if !ok { mu.Lock() }; mu.Unlock(); if ok { nums = append(nums, 1) } } // REPORT",
		"old try unlocks":     "func un() { ok := mu.TryLock(); if ok { mu.Unlock() }; if ok { mu.Unlock() } }\nfunc f() { mu.Lock(); go un(); nums = append(nums, 1) } // REPORT",
		"old try, field": "var st struct {\n\tmu sync.Mutex\n\t//gosree:guarded_by mu\n\tl []int\n}\n" +
			"func f() { ok := st.mu.TryLock(); if ok { st.mu.Unlock() }; if ok { st.l = append(st.l, 1) } } // REPORT",

		// Generic code: here and in another package.
		"generic locker":   "var gmp = &mu\nfunc rel[L sync.Locker](l L) { l.Unlock() }\nfunc f() { mu.Lock(); rel(gmp); nums = append(nums, 1) } // REPORT",
		"generic call":     "var gmp = &mu\nfunc do[F ~func()](f F) { f() }\nfunc f() { mu.Lock(); do(gmp.Unlock); nums = append(nums, 1) } // REPORT",
		"generic apply":    "var gmp = &mu\nfunc apply[T any](p *T, f func(*T)) { f(p) }\nfunc f() { mu.Lock(); apply(gmp, func(m *sync.Mutex) { m.Unlock() }); nums = append(nums, 1) } // REPORT",
		"generic callback": "var all = []*sync.Mutex{&mu}\nfunc f() { mu.Lock(); slices.ContainsFunc(all, func(m *sync.Mutex) bool { m.Unlock(); return false }); nums = append(nums, 1) } // REPORT",
		"generic body":     "func un[T any](T) { mu.Unlock() }\nfunc f() { mu.Lock(); go un(1); nums = append(nums, 1) } // REPORT",

		// A mutex in a struct.
		"field": "type S struct {\n\tmu sync.Mutex\n\t//gosree:guarded_by mu\n\tl []int\n}\nvar gs S\nvar gsp = &gs\n" +
			"func f() { gs.mu.Lock(); gsp.mu.Unlock(); gs.l = append(gs.l, 1) } // REPORT",
		"field by method": "type S struct {\n\tmu sync.Mutex\n\t//gosree:guarded_by mu\n\tl []int\n}\nfunc (s *S) un() { s.mu.Unlock() }\nvar gs S\n" +
			"func f() { gs.mu.Lock(); go gs.un(); gs.l = append(gs.l, 1) } // REPORT",
		"struct pointer": "type S struct {\n\tmu sync.Mutex\n\t//gosree:guarded_by mu\n\tl []int\n}\nvar gp = &S{}\n" +
			"func f() { p := gp; gp.mu.Lock(); p.mu.Unlock(); gp.l = append(gp.l, 1) } // REPORT",
		"struct overwritten": "var st struct {\n\tmu sync.Mutex\n\t//gosree:guarded_by mu\n\tl []int\n}\n" +
			"func f() { st.mu.Lock(); st = struct {\n\tmu sync.Mutex\n\t//gosree:guarded_by mu\n\tl []int\n}{}; st.l = append(st.l, 1) } // REPORT",

		// What importers and unsafe code may do is not seen here.
		"exported":        "var Mu sync.Mutex\n//gosree:guarded_by Mu\nvar xs []int\nfunc F(p *sync.Mutex) { Mu.Lock(); p.Unlock(); xs = append(xs, 1) } // REPORT",
		"exported struct": "var St struct {\n\tmu sync.Mutex\n\t//gosree:guarded_by mu\n\tl []int\n}\nfunc F(p *sync.Mutex) { St.mu.Lock(); p.Unlock(); St.l = append(St.l, 1) } // REPORT",
		"no Go body":      "func unlockMu()\nfunc F() { mu.Lock(); go unlockMu(); nums = append(nums, 1) } // REPORT",

		// None of it holds for another mutex of the package, or for uses that are simple.
		"of another mutex":   "var gmp = &other\nfunc un() { other.Unlock() }\nvar u = un\n" + mine,
		"old try of another": "func un() { ok := other.TryLock(); if ok { other.Unlock() }; if ok { println() } }\n" + mine,
		"of an element":      "type T struct{ mu sync.Mutex }\nvar ts []*T\nfunc f(i int) { mu.Lock(); defer mu.Unlock(); ts[i].mu.Lock(); nums = append(nums, 1); ts[i].mu.Unlock(); nums = append(nums, 1) }",
		"cleanup elsewhere": "func call(f func()) { f() }\nvar hook = other.Unlock\n" +
			"func f() { mu.Lock(); defer mu.Unlock(); func() { println() }(); nums = append(nums, 1) }",
	}
	for name, src := range cases {
		cases[name] = aliasHead + src + "\n"
	}
	cases["unsafe"] = strings.Replace(aliasHead, `"time"`, "\"time\"\n\t\"unsafe\"", 1) +
		"var pair struct {\n\ta int\n\tmu sync.Mutex\n\t//gosree:guarded_by mu\n\tl []int\n}\n" +
		"func f() { p := &pair.a; pair.mu.Lock(); (*sync.Mutex)(unsafe.Add(unsafe.Pointer(p), 8)).Unlock(); pair.l = append(pair.l, 1) } // REPORT\n"
	runGuardCases(t, cases, nil)
}

// TestLockAtBuiltinAsBefore: where a mutex is not kept, correct code is still reported after a builtin,
// and what is not reported without one is not reported because of the check. These are limits, not
// wanted answers.
func TestLockAtBuiltinAsBefore(t *testing.T) {
	cases := map[string]string{
		"unlock helper":     "func un() { mu.Unlock() }\nfunc f() { mu.Lock(); defer un(); nums = append(nums, 1) } // REPORT",
		"unlock in closure": "func f() { mu.Lock(); defer func() { mu.Unlock() }(); nums = append(nums, 1) } // REPORT",
		"unlock as a value": "func acquire() func() { mu.Lock(); return mu.Unlock }\nfunc f() { mu.Lock(); nums = append(nums, 1); mu.Unlock() } // REPORT",
		"old try elsewhere": "func g() { ok := mu.TryLock(); if ok { mu.Unlock() }; if ok { println() } }\nfunc f() { mu.Lock(); nums = append(nums, 1); mu.Unlock() } // REPORT",
		"old try, no call":  "func f() { ok := mu.TryLock(); if ok { mu.Unlock() }; if ok { nums = nil } }",
		"no builtin":        "var gmp = &mu\nfunc f() { mu.Lock(); gmp.Unlock(); nums = nil }",
		"no builtin, value": "func call(f func()) { f() }\nfunc acquire() func() { mu.Lock(); return mu.Unlock }\nfunc f() { mu.Lock(); defer mu.Unlock(); call(func() { println() }); nums = nil }",
		"condition twice":   "var gmp = &mu\nfunc f(m *sync.Mutex) { mu.Lock(); if m != nil { m.Lock() }; nums = nil; if m != nil { m.Unlock() }; nums = nil; mu.Unlock() }",
	}
	for name, src := range cases {
		cases[name] = aliasHead + src + "\n"
	}
	runGuardCases(t, cases, nil)
}

// TestOldTryHoldsNothingAtReturn: a return after a second test of a TryLock result, with the mutex
// unlocked since, was said to still hold it once a builtin no longer dropped it.
func TestOldTryHoldsNothingAtReturn(t *testing.T) {
	cases := map[string]string{
		"len":     "func f(s []string) int { ok := mu.TryLock(); if ok { nums = nil; mu.Unlock() }; if ok { return len(s) }; return 0 }",
		"println": "func f() int { ok := mu.TryLock(); if ok { nums = nil; mu.Unlock() }; if ok { println(); return 1 }; return 0 }",
		"negated": "func f(s []string) int { ok := mu.TryLock(); if ok { nums = nil; mu.Unlock() }; if !ok { return 0 }; println(); if s == nil { return 1 }; return 2 }",
		"read":    "func f(s []string) int { ok := rw.TryRLock(); if ok { rw.RUnlock() }; if ok { return len(s) }; return 0 }",
		"loop":    "func f(s []string) int { ok := mu.TryLock(); for range s { if ok { println(); if len(s) > 3 { return 1 }; mu.Unlock() } }; return 0 }",
	}
	for name, src := range cases {
		cases[name] = aliasHead + src + "\n"
	}
	runGuardCases(t, cases, nil)
}

// TestLeakSeenAcrossBuiltin: the lock a builtin no longer drops is seen to be held at an early return.
func TestLeakSeenAcrossBuiltin(t *testing.T) {
	src := aliasHead + `
func leak(c bool) {
	mu.Lock()
	nums = append(nums, 1)
	if c {
		return // REPORT
	}
	mu.Unlock()
}

func deferredOnBothBranches(c, d bool) {
	other.Lock()
	if c {
		defer other.Unlock()
	} else {
		defer other.Unlock()
	}
	println(d)
	if d {
		return
	}
	println(c)
}

func deferredOrNot(c, d bool) {
	other.Lock()
	if d {
		other.Unlock()
		return
	}
	if c {
		defer other.Unlock()
	} else {
		defer other.Unlock()
	}
	println(d)
}
`
	wantGuardLines(t, src, advDiagLines(t, src, "SAFE009"))
}

// TestNeverUnlockedAcrossBuiltin: a function that locks and never unlocks was reported only because a
// builtin before one of its returns forgot the lock. It still is.
func TestNeverUnlockedAcrossBuiltin(t *testing.T) {
	src := aliasHead + `
func neverUnlocked(c bool) int {
	mu.Lock()
	if c {
		return 0 // REPORT
	}
	return len(nums)
}

func neverUnlockedInOneBranch(c, d bool, s []int) int {
	if c {
		mu.Lock()
		if d {
			return 0 // REPORT
		}
		println()
	}
	return 1
}

func balanced(c bool, s []int) int {
	mu.Lock()
	defer mu.Unlock()
	if c {
		return 0
	}
	return len(s)
}

func balancedByHand(c bool, s []int) int {
	mu.Lock()
	n := len(nums)
	if c {
		mu.Unlock()
		return 0
	}
	n += len(s)
	mu.Unlock()
	return n
}
`
	wantGuardLines(t, src, advDiagLines(t, src, "SAFE009"))
}

// TestLockForgottenAtBuiltinOtherPackage: the mutex was given to another package, whose type or
// function unlocks it.
func TestLockForgottenAtBuiltinOtherPackage(t *testing.T) {
	const head = `package p

import (
	"sync"

	"testmod/lib"
)

var mu sync.Mutex

//gosree:guarded_by mu
var nums []int
`
	const lib = `package lib

import "sync"

type W struct{ m *sync.Mutex }

func Wrap(m *sync.Mutex) *W   { return &W{m} }
func (w *W) Lock()            { w.m.Lock() }
func (w *W) Unlock()          { w.m.Unlock() }
func (w *W) Close() error     { w.m.Unlock(); return nil }
func Un(m *sync.Mutex) func() { return func() { m.Unlock() } }
func Run(f func())            { f() }
func Go(f func())             { go f() }
`
	cases := map[string]string{
		"wrapper":       "var w = lib.Wrap(&mu)\nfunc f() { mu.Lock(); w.Unlock(); nums = append(nums, 1) } // REPORT",
		"closer":        "var c interface{ Close() error } = lib.Wrap(&mu)\nfunc shut(c interface{ Close() error }) { c.Close() }\nfunc f() { mu.Lock(); shut(c); nums = append(nums, 1) } // REPORT",
		"function":      "var u = lib.Un(&mu)\nfunc call(f func()) { f() }\nfunc f() { mu.Lock(); call(u); nums = append(nums, 1) } // REPORT",
		"locker":        "var l sync.Locker = lib.Wrap(&mu)\nfunc rel(l sync.Locker) { l.Unlock() }\nfunc f() { mu.Lock(); rel(l); nums = append(nums, 1) } // REPORT",
		"callback":      "func f() { mu.Lock(); lib.Go(func() { mu.Unlock() }); nums = append(nums, 1) } // REPORT",
		"other wrapped": "var other sync.Mutex\nvar w = lib.Wrap(&other)\nfunc f() { mu.Lock(); w.Unlock(); lib.Run(func() {}); mu.Unlock(); mu.Lock(); nums = append(nums, 1); mu.Unlock() }",
	}
	for name, body := range cases {
		cases[name] = head + body + "\n"
	}
	runGuardCases(t, cases, map[string]string{"lib/l.go": lib})
}

// TestFieldLockAtBuiltin: a mutex that is not in a package variable is given up at a builtin only if
// an argument reaches it.
func TestFieldLockAtBuiltin(t *testing.T) {
	const src = `package p

import "sync"

type S struct {
	mu sync.Mutex
	//gosree:guarded_by mu
	n int
	//gosree:guarded_by mu
	list []int
}

func fieldAppend(s *S, x int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.list = append(s.list, x)
	s.n = len(s.list)
}

func fieldAppendAfterUnlock(s *S, x int) {
	s.mu.Lock()
	s.list = append(s.list, x)
	s.mu.Unlock()
	s.list = append(s.list, x) // REPORT
}

func appendedOwner(s *S, ss []*S) {
	s.mu.Lock()
	ss = append(ss, s)
	ss[len(ss)-1].mu.Unlock()
	s.n = 1 // REPORT
}
`
	wantGuardLines(t, src, advDiagLines(t, src, "SAFE009"))
}
