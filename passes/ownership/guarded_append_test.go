package ownership_test

import (
	"fmt"
	"strings"
	"testing"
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

		// What j is put in is not moved, though j leads back to it.
		{`j := &Job{Of: r}; r.mu.Lock(); r.byID[1] = j; r.mu.Unlock(); r.mu.Lock(); println(len(r.byID)); r.mu.Unlock()`, false},
		{`j := &Job{Of: r}; r.mu.Lock(); r.byID[1] = j; r.mu.Unlock(); j.ID = 1`, true},

		{`h := s.r; j := &Job{Of: h}; h.mu.Lock(); h.byID[1] = j; h.mu.Unlock(); use(h)`, false},
		{`h := s.r; j := &Job{Of: h}; h.mu.Lock(); h.list = append(h.list, j); h.mu.Unlock(); use(h)`, false},

		// What only leads to the owner is moved with j.
		{`j := &Job{S: s}; s.r.mu.Lock(); s.r.byID[1] = j; s.r.mu.Unlock(); s.n = 1`, true},
		{`j := &Job{S: s}; s.r.mu.Lock(); s.r.list = append(s.r.list, j); s.r.mu.Unlock(); s.n = 1`, true},
		{`j := &Job{S: s}; s.r.mu.Lock(); s.r.one = j; s.r.mu.Unlock(); s.n = 1`, true},
		{`h := s.r; j := &Job{S: s}; h.mu.Lock(); s.r.byID[1] = j; h.mu.Unlock(); s.n = 1`, true},
		{`s.r.mu.Lock(); s.r.anys[1] = s; s.r.mu.Unlock(); s.n = 1`, true},
		{`s.r.mu.Lock(); s.r.all = append(s.r.all, s); s.r.mu.Unlock(); s.n = 1`, true},
		{`s.r.mu.Lock(); s.r.set[s] = true; s.r.mu.Unlock(); s.n = 1`, true},
		{`r.mu.Lock(); r.anys[1] = r; r.mu.Unlock(); r.n = 1`, true},

		// Not seen: the slice js is another one, whose elements are now in r.list too.
		{`js := []*Job{{}}; r.mu.Lock(); r.list = append(r.list, js...); r.mu.Unlock(); js[0].ID = 1`, false},
	}
	for i, c := range cases {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			got := advDiagLines(t, `package p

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
	set  map[any]bool   //gosree:guarded_by mu
	n    int
}

var mu sync.Mutex
var list []*Job //gosree:guarded_by mu

func use(*R) {}

func f(r *R, s *S) {
	var own []*Job
	_ = own
	`+c.body+`
}
`, "")
			if c.want && !strings.Contains(strings.Join(got, "\n"), "SAFE003") || !c.want && len(got) != 0 {
				t.Errorf("%s\nwant SAFE003: %v, got %v", c.body, c.want, got)
			}
		})
	}
}
