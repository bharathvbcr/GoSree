package ownership_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"

	"github.com/bharathvbcr/gosree/internal/sharedstd/checker"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

// A value appended to a guarded slice is in it, as one stored in a guarded map or field is.
func TestAppendToAGuardedSlice(t *testing.T) {
	cases := []struct {
		body string
		want bool // SAFE003
	}{
		{`j := &Job{}; r.mu.Lock(); r.list = append(r.list, j); r.mu.Unlock(); j.ID = 1`, true},
		{`j := &Job{}; mu.Lock(); list = append(list, j); mu.Unlock(); j.ID = 1`, true},
		{`j, k := &Job{}, &Job{}; r.mu.Lock(); r.list = append(r.list, j, k); r.mu.Unlock(); k.ID = 1`, true},
		{`j := &Job{}; r.mu.Lock(); r.list = append(append(r.list, j), &Job{}); r.mu.Unlock(); j.ID = 1`, true},
		{`j := &Job{}; r.mu.Lock(); r.m[1] = append(r.m[1], j); r.mu.Unlock(); j.ID = 1`, true},
		{`j := &Job{}; r.mu.Lock(); l := append(r.list, j); r.list = l; r.mu.Unlock(); j.ID = 1`, true},
		{`j := &Job{}; r.mu.Lock(); r.list = append(r.list, &Job{Next: j}); r.mu.Unlock(); j.ID = 1`, true},
		{`n := 0; r.mu.Lock(); r.fs = append(r.fs, func() { n++ }); r.mu.Unlock(); n++`, true},
		{`j := &Job{}; for range 3 { r.mu.Lock(); r.list = append(r.list, j); r.mu.Unlock(); j.ID++ }`, true},

		{`r.mu.Lock(); r.list = append(r.list, &Job{}); r.mu.Unlock()`, false},
		{`j := &Job{}; r.mu.Lock(); defer r.mu.Unlock(); r.list = append(r.list, j); j.ID = 1`, false},
		{`j := &Job{}; r.mu.Lock(); r.list = append(r.list, j); r.mu.Unlock(); r.mu.Lock(); j.ID = 1; r.mu.Unlock()`, false},
		{`j := &Job{}; r.mu.Lock(); r.list = append(r.list, j); r.mu.Unlock(); j = &Job{}; j.ID = 1`, false},
		{`for i := range 3 { j := &Job{ID: i}; r.mu.Lock(); r.list = append(r.list, j); r.mu.Unlock() }`, false},
		{`j := Job{}; r.mu.Lock(); r.vals = append(r.vals, j); r.mu.Unlock(); j.ID = 1`, false}, // a copy
		{`r.mu.Lock(); r.list = append(r.list[:0], r.list[1:]...); r.mu.Unlock()`, false},
		{`r = &R{}; j := &Job{}; r.list = append(r.list, j); j.ID = 1; use(r)`, false},

		// In two places under the one lock.
		{`j := &Job{}; r.mu.Lock(); r.list = append(r.list, j); r.run = append(r.run, j); r.mu.Unlock()`, false},
		{`j := &Job{}; r.mu.Lock(); r.list = append(r.list, j); r.m[j.ID] = append(r.m[j.ID], j); r.mu.Unlock()`, false},
		{`j := &Job{}; r.mu.Lock(); r.one = j; r.list = append(r.list, j); r.mu.Unlock()`, false},
		{`j := &Job{}; r.mu.Lock(); for range 3 { r.list = append(r.list, j) }; r.mu.Unlock()`, false},
		{`j := &Job{}; r.mu.Lock(); r.list = append(r.list, j); r.run = append(r.run, j); r.mu.Unlock(); j.ID = 1`, true},
		{`j := &Job{}; r.mu.Lock(); r.list = append(r.list, j); own = append(own, j); r.mu.Unlock(); own[0].ID = 1`, true},

		// Up to the Unlock j may be used, wherever the mutex is reached from.
		{`s.r.mu.Lock(); s.r.all = append(s.r.all, s); s.r.mu.Unlock()`, false},
		{`s.r.mu.Lock(); s.r.all = append(s.r.all, s); s.n = 1; s.r.mu.Unlock()`, false},
		{`s.r.mu.Lock(); s.r.all = append(s.r.all, s); if s.n > 0 { s.r.mu.Unlock(); return }; s.n = 1; s.r.mu.Unlock()`, false},
		{`s.r.mu.Lock(); defer s.r.mu.Unlock(); s.r.all = append(s.r.all, s); s.n = 1`, false},
		{`s.r.mu.Lock(); s.r.all = append(s.r.all, s); go use(s.r); s.r.mu.Unlock()`, true},
		{`s.r.mu.Lock(); s.r.all = append(s.r.all, s); s.r.mu.Unlock(); s.n = 1`, true},
		{`s.r.mu.Lock(); s.r.anys[1] = s; s.r.mu.Unlock()`, false},
		{`s.r.mu.Lock(); s.r.anys[1] = s; s.r.mu.Unlock(); s.n = 1`, true},

		{`a, b := s.r, r; a.mu.Lock(); a.all = append(a.all, s); a.unlock(); s.n = 1; b.mu.Lock(); b.mu.Unlock()`, true},

		// Not into the guarded memory again.
		{`j := &Job{}; r.mu.Lock(); r.byID[1] = j; own = append(r.list, j); r.mu.Unlock(); own[0].ID = 1`, true},
		{`j := &Job{}; r.mu.Lock(); r.byID[1] = j; l := append(r.list, j); r.list = l; r.mu.Unlock(); l[0].ID = 1`, true},

		// All that j leads to is moved with it.
		{`j := &Job{S: s}; s.r.mu.Lock(); s.r.byID[1] = j; s.r.mu.Unlock(); s.n = 1`, true},
		{`j := &Job{S: s}; s.r.mu.Lock(); s.r.list = append(s.r.list, j); s.r.mu.Unlock(); s.n = 1`, true},
		{`r.mu.Lock(); r.fm[1] = r.set1; r.mu.Unlock(); r.n = 1`, true},
		{`r.mu.Lock(); r.fn = r.set1; r.mu.Unlock(); r.n = 1`, true},
		{`r.mu.Lock(); r.fs = append(r.fs, r.set1); r.mu.Unlock(); r.n = 1`, true},

		// Not seen: the slice js is another one, whose elements are now in r.list too.
		{`js := []*Job{{}}; r.mu.Lock(); r.list = append(r.list, js...); r.mu.Unlock(); js[0].ID = 1`, false},
	}
	// One package for each case, all loaded at once.
	files := map[string]string{}
	for i, c := range cases {
		files[fmt.Sprintf("p%d/p.go", i)] = `package p

import "sync"

type Job struct {
	ID   int
	Next *Job
	Of   *R
	S    *S
}

type S struct {
	r *R
	n int
}

type R struct {
	mu   sync.Mutex
	list []*Job         //gosree:guarded_by mu
	m    map[int][]*Job //gosree:guarded_by mu
	vals []Job          //gosree:guarded_by mu
	run  []*Job         //gosree:guarded_by mu
	one  *Job           //gosree:guarded_by mu
	byID map[int]*Job   //gosree:guarded_by mu
	fs   []func()       //gosree:guarded_by mu
	anys map[int]any    //gosree:guarded_by mu
	all  []any          //gosree:guarded_by mu
	fm   map[int]func() //gosree:guarded_by mu
	fn   func()         //gosree:guarded_by mu
	n    int
}

func (r *R) set1() { println(r.n) }

func (r *R) unlock() { r.mu.Unlock() }

var mu sync.Mutex
var list []*Job //gosree:guarded_by mu

func use(*R) {}

func f(r *R, s *S) {
	var own []*Job
	_ = own
	` + c.body + `
}
`
	}
	g, err := checker.Analyze([]*analysis.Analyzer{ownership.Analyzer}, loadTempModule(t, "1.27", files), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	for _, act := range g.Roots {
		if act.Err != nil {
			t.Fatal(act.Err)
		}
		for _, d := range act.Diagnostics {
			got[act.Package.PkgPath] = append(got[act.Package.PkgPath], d.Message)
		}
	}
	if len(g.Roots) != len(cases) {
		t.Fatalf("analysed %d packages, want %d", len(g.Roots), len(cases))
	}
	for i, c := range cases {
		got := got[fmt.Sprintf("testmod/p%d", i)]
		if strings.Contains(c.body, "append(s.r.all, s)") {
			// The append makes the lockset forget s.r.mu, so SAFE009 is reported at it too.
			got = slices.DeleteFunc(got, func(d string) bool { return strings.Contains(d, "SAFE009") })
		}
		if c.want && !strings.Contains(strings.Join(got, "\n"), "SAFE003") || !c.want && len(got) != 0 {
			t.Errorf("%d: %s\nwant SAFE003: %v, got %v", i, c.body, c.want, got)
		}
	}
}

// Where the caller holds the lock it is held to the end.
func TestAppendToAGuardedSliceHeldByCaller(t *testing.T) {
	got := advDiagLines(t, `package p

import "sync"

type C struct {
	h *H
	n int
}

type H struct {
	mu   sync.Mutex
	list []*C //gosree:guarded_by mu
	next int
}

//gosree:holds mu
func (h *H) add(c *C) {
	c.h = h
	h.list = append(h.list, c)
	h.next++
	c.n++
}

//gosree:holds mu
func (h *H) again(c *C) {
	h.list = append(h.list, c)
	h.mu.Unlock()
	c.n++
	h.mu.Lock()
}

//gosree:holds mu
func (h *H) make() *C {
	c := &C{h: h}
	h.list = append(h.list, c)
	return c
}
`, "")
	// The others are SAFE009 where the append makes the lockset forget h.mu, and SAFE007 at the Unlock.
	got = slices.DeleteFunc(got, func(d string) bool { return !strings.Contains(d, "SAFE003") })
	if len(got) != 2 || !strings.HasPrefix(got[0], "28: ") || !strings.HasPrefix(got[1], "36: ") {
		t.Errorf("want SAFE003 at 28 and 36, got %v", got)
	}
}
