package ownership_test

import (
	"strings"
	"testing"
)

// lateHead is what each package of TestLateUseAcrossBuiltin starts with, after aliasHead.
var lateHead = strings.Replace(aliasHead, `"sync"`, "\"maps\"\n\t\"sync\"\n\t\"sync/atomic\"", 1) + `
var _ = atomic.AddInt64
var _ = maps.Keys[map[string]int]

//gosree:guarded_by mu
var m = map[string]int{}

//gosree:guarded_by mu
var lists = map[string][]int{}

//gosree:guarded_by mu
var hook = func() {}

func write(p []int)       { p[0] = 1 }
func put(p map[string]int) { p["a"] = 1 }
func ignore(p []int)      {}
func num(int)             {}
func first(ps ...[]int)   { ps[0][0] = 1 }

type box struct{ p []int }

func (b *box) fill()        { b.p[0] = 1 }
func newBox(p []int) *box { return &box{p} }
func same(p []int) []int  { return p }
func (b *box) set(p []int) { b.p = p }
func store(b *box, p []int) { b.p = p }

type putter interface{ Put(map[string]int) }

`

// TestLateUseAcrossBuiltin: a deferred call that uses guarded memory and is registered before the
// Unlock runs after it. What reported such a line was the walk forgetting the lock at a builtin, and it
// is still reported where the mutex is now kept. The other uses under the lock are not.
func TestLateUseAcrossBuiltin(t *testing.T) {
	runGuardCases(t, withHead(lateHead, map[string]string{
		"delete":              "func f(k string) {\n\tmu.Lock()\n\tnums = append(nums, len(k))\n\tdefer delete(m, k) // REPORT\n\tmu.Unlock()\n}",
		"clear":               "func f() { mu.Lock(); println(); defer clear(m); mu.Unlock() } // REPORT",
		"copy to":             "func f(k []int) { mu.Lock(); println(); defer copy(nums, k); mu.Unlock() } // REPORT",
		"copy from":           "func f(k []int) { mu.Lock(); println(); defer copy(k, nums); mu.Unlock() } // REPORT",
		"function":            "func f() { mu.Lock(); println(); defer write(nums); mu.Unlock() } // REPORT",
		"map to a function":   "func f(k string) {\n\tmu.Lock()\n\tm[k] = len(k)\n\tdefer put(m) // REPORT\n\tmu.Unlock()\n}",
		"other package":       "func f() { mu.Lock(); println(); defer slices.Sort(nums); mu.Unlock() } // REPORT",
		"interface":           "func f(p putter) { mu.Lock(); println(); defer p.Put(m); mu.Unlock() } // REPORT",
		"unknown function":    "func f(g func([]int)) { mu.Lock(); println(); defer g(nums); mu.Unlock() } // REPORT",
		"literal":             "func f() { mu.Lock(); println(); defer func(p []int) { p[0] = 1 }(nums); mu.Unlock() } // REPORT",
		"local":               "func f() {\n\tmu.Lock()\n\tprintln()\n\tx := nums // REPORT\n\tdefer write(x)\n\tmu.Unlock()\n}",
		"element":             "func f(k string) { mu.Lock(); println(); defer write(lists[k]); mu.Unlock() } // REPORT",
		"element, ok":         "func f(k string) {\n\tmu.Lock()\n\tprintln()\n\tif v, ok := lists[k]; ok { // REPORT\n\t\tdefer write(v)\n\t}\n\tmu.Unlock()\n}",
		"range":               "func f() {\n\tmu.Lock()\n\tprintln()\n\tfor _, v := range lists { // REPORT\n\t\tdefer write(v)\n\t}\n\tmu.Unlock()\n}",
		"slice of it":         "func f() { mu.Lock(); println(); defer write(nums[1:]); mu.Unlock() } // REPORT",
		"variadic":            "func f() { mu.Lock(); println(); defer first(nums); mu.Unlock() } // REPORT",
		"in a struct":         "func f() { mu.Lock(); println(); defer (&box{nums}).fill(); mu.Unlock() } // REPORT",
		"in a made struct":    "func f() { mu.Lock(); println(); defer newBox(nums).fill(); mu.Unlock() } // REPORT",
		"result":              "func f() { mu.Lock(); println(); defer write(same(nums)); mu.Unlock() } // REPORT",
		"appended":            "func f() { mu.Lock(); println(); defer write(append(nums, 1)); mu.Unlock() } // REPORT",
		"in a captured map":   "func f() { mu.Lock(); println(); x := map[int][]int{1: nums}; defer func() { x[1][0] = 1 }(); mu.Unlock() } // REPORT",
		"captured, goroutine": "func f() { mu.Lock(); println(); x := map[int][]int{1: nums}; go func() { x[1][0] = 1 }(); mu.Unlock() } // REPORT",
		"captured, later":     "func f() { mu.Lock(); println(); x := map[int][]int{1: nums}; g := func() { x[1][0] = 1 }; mu.Unlock(); g() } // REPORT",
		"captured, converted": "type fn func()\nvar later fn\nfunc f() { mu.Lock(); println(); x := map[int][]int{1: nums}; later = fn(func() { x[1][0] = 1 }); mu.Unlock() } // REPORT",
		"captured, spawned":   "func f() { mu.Lock(); println(); x := map[int][]int{1: nums}; func() { go func() { x[1][0] = 1 }() }(); mu.Unlock() } // REPORT",
		"captured, stored":    "var later func()\nfunc f() { mu.Lock(); println(); x := map[int][]int{1: nums}; later = func() { x[1][0] = 1 }; mu.Unlock() } // REPORT",
		"copy of slices":      "//gosree:guarded_by mu\nvar grid [][]int\nfunc f() { mu.Lock(); println(); defer first(slices.Clone(grid)...); mu.Unlock() } // REPORT",
		"on a branch":         "func f(c bool) {\n\tmu.Lock()\n\tprintln()\n\tif c {\n\t\tdefer write(nums) // REPORT\n\t}\n\tmu.Unlock()\n}",
		"unlock on a branch":  "func f(c bool) {\n\tmu.Lock()\n\tprintln()\n\tdefer write(nums) // REPORT\n\tif c {\n\t\tmu.Unlock()\n\t\treturn\n\t}\n\tmu.Unlock()\n}",
		"unlock deferred":     "func f() { mu.Lock(); println(); defer write(nums); defer mu.Unlock() } // REPORT",
		"try":                 "func f() { if mu.TryLock() { println(); defer write(nums); mu.Unlock() } } // REPORT",
		"range func":          "func seq(y func(int) bool) { y(1) }\nfunc f() { mu.Lock(); println(); for range seq { defer write(nums) }; mu.Unlock() } // REPORT",
		"go builtin":          "func f(k string) { mu.Lock(); println(); go delete(m, k); mu.Unlock() } // REPORT",
		"go in closure":       "func f(k string) { mu.Lock(); println(); func() { go delete(m, k) }(); mu.Unlock() } // REPORT",
		"iterator":            "func f() {\n\tmu.Lock()\n\tprintln()\n\tit := slices.Values(nums) // REPORT\n\tmu.Unlock()\n\tfor range it {\n\t}\n}",
		"atomic":              "//gosree:guarded_by mu\nvar n int64\nfunc f() { mu.Lock(); println(); defer atomic.AddInt64(&n, 1); mu.Unlock() } // REPORT",
		"read lock":           "func f() { rw.RLock(); println(); defer slices.Max(append(seen, 0)); defer first(seen); rw.RUnlock() } // REPORT",

		// The deferred call is written after the Unlock.
		"after the unlock":         "func f() {\n\tmu.Lock()\n\tprintln()\n\tx := nums // REPORT\n\tmu.Unlock()\n\tdefer write(x)\n}",
		"after the unlock, delete": "func f(k string) {\n\tmu.Lock()\n\tprintln()\n\tx := m // REPORT\n\tmu.Unlock()\n\tdefer delete(x, k)\n}",
		"after the unlock, locked": "func f() {\n\tmu.Lock()\n\tprintln()\n\tx := nums // REPORT\n\tmu.Unlock()\n\tdefer write(x)\n\tmu.Lock()\n\tdefer mu.Unlock()\n}",

		// What it uses was filled by another call.
		"set by a method":        "func f() {\n\tb := &box{}\n\tmu.Lock()\n\tprintln()\n\tb.set(nums) // REPORT\n\tdefer b.fill()\n\tmu.Unlock()\n}",
		"set by a function":      "func f(b *box) {\n\tmu.Lock()\n\tprintln()\n\tstore(b, nums) // REPORT\n\tdefer b.fill()\n\tmu.Unlock()\n}",
		"set by hand":            "func f(b *box) {\n\tmu.Lock()\n\tprintln()\n\tb.p = nums // REPORT\n\tdefer b.fill()\n\tmu.Unlock()\n}",
		"set in a copy":          "func f(x [][]int) {\n\tmu.Lock()\n\tprintln()\n\ty := slices.Clone(x)\n\tstore2(y, nums) // REPORT\n\tdefer write(y[0])\n\tmu.Unlock()\n}\nfunc store2(d [][]int, p []int) { d[0] = p }",
		"set by copy":            "func f(d [][]int) {\n\tmu.Lock()\n\tprintln()\n\tx := nums // REPORT\n\tcopy(d, [][]int{x}) // REPORT\n\tdefer write(d[0])\n\tmu.Unlock()\n}",
		"set by another package": "func f(d map[string][]int) {\n\tmu.Lock()\n\tprintln()\n\tmaps.Copy(d, lists) // REPORT\n\tdefer write(d[\"a\"])\n\tmu.Unlock()\n}",
		"set by an unknown":      "func f(b *box, g func(*box, []int)) {\n\tmu.Lock()\n\tprintln()\n\tg(b, nums) // REPORT\n\tdefer b.fill()\n\tmu.Unlock()\n}",
		"set after the capture":  "func f(k string) {\n\td := map[string][]int{}\n\tmu.Lock()\n\tprintln()\n\td[k] = lists[k] // REPORT\n\tdefer func() { write(d[k]) }()\n\tmu.Unlock()\n}",
		"set in an element":      "func f(k string, d map[string]*box) {\n\tmu.Lock()\n\tprintln()\n\td[k].set(nums) // REPORT\n\tdefer d[k].fill()\n\tmu.Unlock()\n}",
		"set in a literal":       "func f(b *box) {\n\tmu.Lock()\n\tprintln()\n\tfunc() { b.set(nums) }() // REPORT\n\tdefer b.fill()\n\tmu.Unlock()\n}",
		"element in a literal":   "func f(k string) {\n\td := map[string][]int{}\n\tmu.Lock()\n\tprintln()\n\tfunc() { d[k] = lists[k] }() // REPORT\n\tdefer write(d[k])\n\tmu.Unlock()\n}",
		"result of a literal":    "func f() {\n\tmu.Lock()\n\tprintln()\n\tx := map[int][]int{1: nums} // REPORT\n\tdefer write(func() []int { return x[1] }())\n\tmu.Unlock()\n}",

		// The deferred call runs under the lock.
		"held at the return":     "func f(k string) { mu.Lock(); defer mu.Unlock(); println(); defer delete(m, k); defer write(nums); defer clear(m) }",
		"locked again":           "func f() { mu.Lock(); println(); mu.Unlock(); mu.Lock(); defer mu.Unlock(); println(); defer write(nums) }",
		"captured, held":         "func f() { mu.Lock(); defer mu.Unlock(); println(); x := map[int][]int{1: nums}; defer func() { x[1][0] = 1 }() }",
		"captured, called":       "func f() { mu.Lock(); println(); x := map[int][]int{1: nums}; func() { x[1][0] = 1 }(); mu.Unlock() }",
		"captured, run at once":  "func run(g func()) { g() }\nfunc f() { mu.Lock(); println(); x := map[int][]int{1: nums}; run(func() { x[1][0] = 1 }); mu.Unlock() }",
		"iterated under it":      "func f() { mu.Lock(); println(); for range slices.Values(nums) { }; mu.Unlock() }",
		"atomic, held":           "//gosree:guarded_by mu\nvar n int64\nfunc f() { mu.Lock(); defer mu.Unlock(); println(); defer atomic.AddInt64(&n, 1) }",
		"closure returns before": "func f(x int) { mu.Lock(); println(); func() { println(x); defer write(nums) }(); mu.Unlock() }",

		// It uses no guarded memory: what it is given was copied under the lock.
		"values":       "func f(k string) { mu.Lock(); println(); defer num(len(nums)); defer num(nums[0]); defer num(m[k]); mu.Unlock() }",
		"unused":       "func f() { mu.Lock(); println(); defer ignore(nums); mu.Unlock() }",
		"copy":         "func f() { mu.Lock(); println(); defer write(append([]int(nil), nums...)); defer write(slices.Clone(nums)); mu.Unlock() }",
		"function var": "func f() { mu.Lock(); println(); defer hook(); g := hook; mu.Unlock(); g() }",
		"other memory": "func f(ch chan int, x []int) { mu.Lock(); nums = append(nums, 1); defer close(ch); defer write(x); go write(x[1:1:1]); mu.Unlock() }",

		"other call":   "func (b *box) add(n int) { b.p[0] += n }\nfunc f(b *box) { mu.Lock(); nums = append(nums, 1); b.add(nums[0]); defer b.fill(); mu.Unlock() }",
		"literal, int": "func f(n int) { mu.Lock(); println(); x := func() int { return nums[n] }(); defer num(x); mu.Unlock() }",
		"counts":       "func f(k string) {\n\td := map[string]int{}\n\tmu.Lock()\n\tprintln()\n\td[k] = m[k]\n\tfunc() { d[k] += len(lists[k]); println(); d[k] += nums[0] }()\n\tdefer func() { d[k]++ }()\n\tmu.Unlock()\n}",

		// The rest of such a function is judged as usual.
		"the rest": "func f(k string) {\n\tmu.Lock()\n\tnums = append(nums, 1)\n\tm[k] = len(nums)\n\tdefer delete(m, k) // REPORT\n\tnums = append(nums, 2)\n\tmu.Unlock()\n}",
	}), nil)
}

// TestLateUseWithoutBuiltin: with no builtin before it, a late use is not seen, as before, nor is a read
// after the Unlock through another variable. These are limits, not wanted answers (snapshot is now caught
// via dereference-depth tracking through MakeMap).
func TestLateUseWithoutBuiltin(t *testing.T) {
	runGuardCases(t, withHead(lateHead, map[string]string{
		"delete":   "func f(k string) { mu.Lock(); defer delete(m, k); mu.Unlock() }",
		"function": "func f() { mu.Lock(); defer write(nums); mu.Unlock() }",
		"read":     "func f() { mu.Lock(); println(); x := nums; mu.Unlock(); for range x { } }",
		"snapshot": "func f() { mu.Lock(); snap := make(map[string][]int, len(lists)); for k, v := range lists { snap[k] = v }; mu.Unlock(); for _, v := range snap { v[0]++ } } // REPORT",
		"field":    "type S struct {\n\tmu sync.Mutex\n\t//gosree:guarded_by mu\n\tl []int\n}\nfunc f(s *S) { s.mu.Lock(); println(); defer write(s.l); s.mu.Unlock() }",
	}), nil)
}

// TestLateUseOfStored: memory moved into a guarded variable may still be used under its lock. A
// deferred use that runs after the Unlock is not one.
func TestLateUseOfStored(t *testing.T) {
	src := lateHead + `
func after(x map[string]int, k string) {
	mu.Lock()
	m = x
	println()
	defer delete(x, k) // REPORT
	mu.Unlock()
}

func held(x map[string]int, k string) {
	mu.Lock()
	defer mu.Unlock()
	m = x
	println()
	defer delete(x, k)
}
`
	wantGuardLines(t, src, advDiagLines(t, src, "SAFE003"))
}

// TestNeverUnlockedAcrossDeferredBuiltin is TestNeverUnlockedAcrossBuiltin for a builtin that is only
// deferred: it forgot the lock at the returns after it.
func TestNeverUnlockedAcrossDeferredBuiltin(t *testing.T) {
	src := aliasHead + `
//gosree:guarded_by mu
var n int

func deferredClose(c bool, ch chan int) int {
	mu.Lock()
	if c {
		defer close(ch)
		return 1
	}
	n++
	return 2 // REPORT
}

func deferredPrint(c bool) int {
	mu.Lock()
	n++
	if c {
		return 2 // REPORT
	}
	defer println("done")
	return 1
}

func deferredBeforeLock(c bool) int {
	if c {
		defer println("done")
		mu.Lock()
		return 1
	}
	mu.Lock()
	return 2 // REPORT
}

func deferredOnEveryPath(c bool) int {
	defer println("done")
	mu.Lock()
	if c {
		return 1
	}
	return 2
}

func balanced(c bool, ch chan int) int {
	mu.Lock()
	defer mu.Unlock()
	if c {
		defer close(ch)
		return 1
	}
	return 2
}

func balancedByHand(c bool, ch chan int) int {
	mu.Lock()
	if c {
		defer close(ch)
		mu.Unlock()
		return 1
	}
	mu.Unlock()
	return 2
}
`
	wantGuardLines(t, src, advDiagLines(t, src, "SAFE009"))
}

func withHead(head string, cases map[string]string) map[string]string {
	for name, src := range cases {
		cases[name] = head + src + "\n"
	}
	return cases
}
