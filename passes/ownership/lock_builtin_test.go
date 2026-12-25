package ownership_test

import (
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestLockHeldAcrossBuiltin: a builtin was taken for a call of something unknown, which may unlock
// any package mutex, so in nums = append(nums, x) the store of the result was reported as made
// without the lock taken on the line above. A builtin runs no function. What append and copy are
// given may still be unlocked later under a name that has no path, so those locks are given up as
// before. The lines marked REPORT, and no others, have a SAFE009.
func TestLockHeldAcrossBuiltin(t *testing.T) {
	const src = `package p

import "sync"

var (
	mu    sync.Mutex
	other sync.Mutex
	rw    sync.RWMutex
	//gosree:guarded_by mu
	nums []int
	//gosree:guarded_by mu
	total int
	//gosree:guarded_by mu
	byName = map[string]int{}
	//gosree:guarded_by rw
	seen []int
)

type S struct {
	mu sync.Mutex
	//gosree:guarded_by mu
	n int
	//gosree:guarded_by mu
	list []int
}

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

func appendInClosure(x int) {
	func() {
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

func lockThenAppend(x int) {
	mu.Lock()
	nums = append(nums, x)
}

func callsLockThenAppend(x int) {
	lockThenAppend(x)
	mu.Unlock()
}

func fieldAppend(s *S, x int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.list = append(s.list, x)
	s.n = len(s.list)
}

func deleteKey(set map[*S]bool, s *S) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(set, s)
	s.n++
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

func appendOneBranch(c bool, x int) {
	if c {
		mu.Lock()
	}
	nums = append(nums, x) // REPORT
	if c {
		mu.Unlock()
	}
}

func unlockIt() int { mu.Unlock(); return 1 }

func appendArgUnlocks() {
	mu.Lock()
	nums = append(nums, unlockIt()) // REPORT
}

func appendArgUnknown(f func() int) {
	mu.Lock()
	defer mu.Unlock()
	nums = append(nums, f()) // REPORT
}

func fieldAppendAfterUnlock(s *S, x int) {
	s.mu.Lock()
	s.list = append(s.list, x)
	s.mu.Unlock()
	s.list = append(s.list, x) // REPORT
}

// What append or copy stores unlocks the mutex under a name that has no path.

func appendedPackageUnlock(fs []func()) {
	mu.Lock()
	fs = append(fs, mu.Unlock)
	fs[len(fs)-1]()
	total = 1 // REPORT
}

func appendedMutex(ms []*sync.Mutex) {
	mu.Lock()
	ms = append(ms, &mu)
	ms[len(ms)-1].Unlock()
	total = 1 // REPORT
}

func appendedOwner(s *S, ss []*S) {
	s.mu.Lock()
	ss = append(ss, s)
	ss[len(ss)-1].mu.Unlock()
	s.n = 1 // REPORT
}

func copiedMutex(ms []*sync.Mutex) {
	mu.Lock()
	copy(ms, []*sync.Mutex{&mu})
	ms[0].Unlock()
	total = 1 // REPORT
}
`
	var want []string
	for i, l := range strings.Split(src, "\n") {
		if strings.Contains(l, "// REPORT") {
			want = append(want, strconv.Itoa(i+1))
		}
	}
	diags := advDiagLines(t, src, "SAFE009")
	var got []string
	for _, d := range diags {
		line, _, _ := strings.Cut(d, ":")
		got = append(got, line)
	}
	slices.Sort(want)
	slices.Sort(got)
	got = slices.Compact(got)
	if !slices.Equal(got, want) {
		t.Errorf("SAFE009 at lines %v, want %v:\n%s", got, want, strings.Join(diags, "\n"))
	}
}
