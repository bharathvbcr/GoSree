package ownership_test

import (
	"fmt"
	"strings"
	"testing"
)

// The functions here run a function of the package that calls them on several goroutines, or on one, by way of what they
// left behind, an error, or a value that is the same for all. None that asks anything is followed.
//
// All cases of this file were run with the race detector: those with a report race, and those without do not, but for the
// ones marked missed or asBefore.
func TestFilledResultRunByState(t *testing.T) {
	var lib, uses strings.Builder
	lib.WriteString("package lib\n\nimport (\n\t\"context\"\n\t\"errors\"\n\t\"log\"\n\t\"sync\"\n)\n\n")
	for i, c := range []struct{ helper, run, want string }{
		{"", `for i := range n { _ = i; if i == 0 { go f() } }`, asBefore},
		{"", `for i := range n { _ = i; wg.Go(func() { if i == 0 { f() } }) }`, asBefore},
		{"", `ran := false; for i := range n { _ = i; if !ran { ran = true; go f() } }`, asBefore},
		{"", `ran := false; for i := range n { _ = i; if ran { continue }; ran = true; go f() }`, asBefore},
		{"", `ran := false; for i := range n { _ = i; if ran { println("again") }; ran = true; go f() }`, "SAFE004"},
		{"", `for i := range n { _ = i; if i > 0 { go f() } }`, "SAFE004"},
		{"", `for i := range n { _ = i; if i != 0 { go f() } }`, "SAFE004"},
		{"", `for i := range n { _ = i; wg.Add(1); go func() { defer wg.Done(); defer func() { if r := recover(); r != nil { log.Println(r) } }(); f() }() }`, "SAFE004"},
		{"", `for i := range n { _ = i; wg.Add(1); go func(g func()) { defer wg.Done(); g() }(f) }`, "SAFE004"},
		{"", `for i := range n { _ = i; wg.Add(1); go func(g func()) { defer wg.Done(); if i == 0 { g() } }(f) }`, ""},
		{"", `var mu sync.Mutex; for i := range n { _ = i; wg.Add(1); go func(g func()) { defer wg.Done(); mu.Lock(); defer mu.Unlock(); g() }(f) }`, ""},
		{"", `for i := range n { _ = i; d := make(chan bool); go func(g func()) { g(); close(d) }(f); <-d }`, ""},
		{`func after(prev, next chan bool, f func()) { <-prev; f(); close(next) }`, `prev := make(chan bool); close(prev); for i := range n { _ = i; next := make(chan bool); go after(prev, next, f); prev = next }; <-prev`, ""},
		{"", `var mu sync.Mutex; for i := range n { _ = i; mu.Lock(); go func() { defer mu.Unlock(); f() }() }; mu.Lock(); mu.Unlock()`, ""},
		{`func lkh(mu *sync.Mutex, f func()) { mu.Lock(); go func() { defer mu.Unlock(); f() }() }`, `var mu sync.Mutex; for i := range n { _ = i; lkh(&mu, f) }; mu.Lock(); mu.Unlock()`, ""},
		{`func litf(on bool, wg *sync.WaitGroup, f func()) { wg.Add(1); go func(g func()) { defer wg.Done(); if on { g() } }(f) }`, `for i := range n { _ = i; litf(i == 0, &wg, f) }`, ""},
		{`func work(wg *sync.WaitGroup, name string, f func()) { defer wg.Done(); if name == "" { println("x") }; f() }`, `for i := range n { _ = i; wg.Add(1); go work(&wg, "a", f) }`, "SAFE004"},
		{`func hs1(sem chan bool, wg *sync.WaitGroup, f func()) { wg.Add(1); sem <- true; go func() { defer wg.Done(); defer func() { <-sem }(); f() }() }`, `sem := make(chan bool, 1); for i := range n { _ = i; hs1(sem, &wg, f) }`, ""},
		{`func hs2(sem chan bool, wg *sync.WaitGroup, f func()) { wg.Add(1); go func() { defer wg.Done(); sem <- true; defer func() { <-sem }(); f() }() }`, `sem := make(chan bool, 1); for i := range n { _ = i; hs2(sem, &wg, f) }`, ""},
		{`func hm(mu *sync.Mutex, wg *sync.WaitGroup, f func()) { wg.Add(1); go func() { defer wg.Done(); mu.Lock(); defer mu.Unlock(); f() }() }`, `var mu sync.Mutex; for i := range n { _ = i; hm(&mu, &wg, f) }`, ""},
		{`func hj(wg *sync.WaitGroup, f func()) { wg.Add(1); go func() { defer wg.Done(); f() }(); wg.Wait() }`, `for i := range n { _ = i; hj(&wg, f) }`, ""},
		{`func hmr(mu *sync.Mutex, f func()) { mu.Lock(); defer mu.Unlock(); f() }
func hmr2(mu *sync.Mutex, wg *sync.WaitGroup, f func()) { wg.Go(func() { hmr(mu, f) }) }`, `var mu sync.Mutex; for i := range n { _ = i; hmr2(&mu, &wg, f) }`, ""},
		{`func hi(wg *sync.WaitGroup, i int, f func()) { wg.Add(1); go func() { defer wg.Done(); when(i == 0, f) }() }
func when(on bool, f func()) { if on { f() } }`, `for i := range n { _ = i; hi(&wg, i, f) }`, ""},
		{`func hil(wg *sync.WaitGroup, i int, f func()) { wg.Go(func() { on := false; if i == 0 { on = true }; when(on, f) }) }`, `for i := range n { _ = i; hil(&wg, i, f) }`, ""},
		{`func hia(wg *sync.WaitGroup, i int, f func()) { wg.Add(1); go func() { defer wg.Done(); println(i); when(true, f) }() }`, `for i := range n { _ = i; hia(&wg, i, f) }`, missed},
		{`func hl(wg *sync.WaitGroup, f func()) { wg.Add(1); go func() { defer wg.Done(); defer func() { if r := recover(); r != nil { log.Printf("%v", r) } }(); f() }() }`, `for i := range n { _ = i; hl(&wg, f) }`, "SAFE004"},
		{`func hg(wg *sync.WaitGroup, f func()) { defer wg.Done(); f() }
func hg2(wg *sync.WaitGroup, f func()) { wg.Add(1); go hg(wg, f) }`, `for i := range n { _ = i; hg2(&wg, f) }`, "SAFE004"},
		{`func hc(ctx context.Context, f func()) error { if err := ctx.Err(); err != nil { return err }; f(); return nil }`, `ctx := context.Background(); for i := range n { _ = i; wg.Go(func() { _ = hc(ctx, f) }) }`, missed},
		{"", `ctx, cancel := context.WithCancel(context.Background()); defer cancel(); for i := range n { _ = i; if ctx.Err() != nil { break }; wg.Go(f) }`, missed},
		{`func ifn(on bool, f func()) { if on { f() } }`, `for i := range n { _ = i; wg.Go(func() { ifn(n*2 > 1, f) }) }`, missed},
		{"", `for i := range n { _ = i; wg.Go(func() { ifn(n > 1, f) }) }`, missed},
		{"", `for i := range n { _ = i; wg.Go(func() { ifn(i*n == 0, f) }) }`, ""},
		{"", `for i := range n { _ = i; wg.Go(func() { ifn(i < 1, f) }) }`, ""},
		{"", `k := 0; for i := range n { _ = i; k++; on := k == 1; wg.Go(func() { ifn(on, f) }) }`, ""},
		{`type pn struct{ m map[string]int }
func (p *pn) run(f func()) { if p.m != nil { return }; p.m = map[string]int{}; go f() }`, `p := &pn{}; for i := range n { _ = i; p.run(f) }`, ""},
		{`type pc struct{ n int }
func (p *pc) run(f func()) { p.n++; if p.n > 1 { return }; go f() }`, `p := &pc{}; for i := range n { _ = i; p.run(f) }`, ""},
		{`type pe struct{ on bool }
func (p *pe) claim() bool { was := p.on; p.on = true; return !was }
func (p *pe) run(f func()) { if p.claim() { go f() } }`, `p := &pe{}; for i := range n { _ = i; p.run(f) }`, ""},
		{`type po struct{ on bool }
func (p *po) run(f func()) { if p.on { return }; go f() }`, `p := &po{}; for i := range n { _ = i; p.run(f); p.on = true }`, ""},
		{`func (p *po) stop() { p.on = true }`, `p := &po{}; for i := range n { _ = i; p.run(f); p.stop() }`, ""},
		{`func ps(q *[]int, f func()) { if len(*q) == 0 { return }; *q = (*q)[1:]; go f() }`, `q := []int{1}; for i := range n { _ = i; ps(&q, f) }`, ""},
		{`type pl struct{ on bool }
func (p *pl) run(f func()) { func() { if p.on { return }; p.on = true; go f() }() }`, `p := &pl{}; for i := range n { _ = i; p.run(f) }`, ""},
		{`type ct struct{ n int; closed bool }
func (p *ct) run(f func()) { if p.closed { return }; p.n++; go f() }`, `p := &ct{}; for i := range n { _ = i; p.run(f) }`, missed},
		{`func (p *ct) inc() { p.n++ }
func (p *ct) run2(f func()) { p.inc(); if p.closed { return }; go f() }`, `p := &ct{}; for i := range n { _ = i; p.run2(f) }`, missed},
		{`type lz struct{ names map[string]int }
func (p *lz) run(f func()) { if p.names == nil { p.names = map[string]int{} }; p.names["x"]++; go f() }`, `p := &lz{}; for i := range n { _ = i; p.run(f) }`, missed},
		{`type bo struct{ n int }
func (b *bo) next() bool { b.n++; return b.n < 3 }
func retry(f func()) { var b bo; for b.next() { f() } }`, `for i := range n { _ = i; wg.Go(func() { retry(f) }) }`, missed},
		{`type oc struct{ on bool; size int }
func (c *oc) run(f func()) { if c.on { f() } }`, `c := &oc{on: true}; if n > 3 { c.size = n }; for i := range n { _ = i; wg.Go(func() { c.run(f) }) }`, missed},
		{`var verbose bool
func ba(f func()) { if verbose { println("x"); f(); return }; f() }`, `for i := range n { _ = i; wg.Go(func() { ba(f) }) }`, missed},
		{`var left = 1
func gr(f func()) { if left == 0 { return }; left--; go f() }`, `for i := range n { _ = i; gr(f) }`, ""},
		{`func one(i int) error { if i == 0 { return nil }; return errors.New("x") }
func iferr(i int, f func()) { if err := one(i); err != nil { return }; f() }`, `for i := range n { _ = i; wg.Go(func() { iferr(i, f) }) }`, ""},
		{`func onerr(err error, f func()) { if err != nil { return }; f() }`, `for i := range n { _ = i; wg.Go(func() { onerr(one(i), f) }) }`, ""},
		{`func some(i int) error { if i < 0 { return errors.New("x") }; return nil }
func ifsome(i int, f func()) { if err := some(i); err != nil { return }; f() }`, `for i := range n { _ = i; wg.Go(func() { ifsome(i, f) }) }`, missed},
		{"", `for i := range n { _ = i; wg.Go(func() { onerr(nil, f) }) }`, missed},
		{`func ifcfg(c *int, f func()) { if c == nil { return }; f() }`, `one := new(int); for i := range n { _ = i; var c *int; if i == 0 { c = one }; wg.Go(func() { ifcfg(c, f) }) }`, ""},
		{"", `one := new(int); for i := range n { _ = i; wg.Go(func() { ifcfg(one, f) }) }`, missed},
	} {
		if c.want != "" {
			c.want = fmt.Sprintf(" // want %q", c.want)
		}
		fmt.Fprintf(&lib, "%s\nfunc Run%d(n int, f func()) { var wg sync.WaitGroup; _ = &wg; %s; wg.Wait() }\n", c.helper, i, c.run)
		fmt.Fprintf(&uses, "func f%d() { s := lib.New(); lib.Run%d(4, func() { s.View().Labels[\"a\"]++ }) }%s\n", i, i, c.want)
	}
	runFiles(t, map[string]string{
		"lib/lib.go":  filledRunLib,
		"lib/more.go": lib.String(),
		"a/a.go":      "package a\n\nimport \"lib\"\n\n" + uses.String(),
	}, "a")
}

// TestFilledResultJobs: the function is given a job for each goroutine that has an interface, a function, a channel or a
// logger. What a method of it writes selects a part of the result only if the function can find it there. A test of the
// job or of an error made from it is always taken to select.
func TestFilledResultJobs(t *testing.T) {
	const jobs = `
type job struct { id int; name string; err error; a any; hook func(); set func(int); c chan int; l *log.Logger; w io.Writer; m map[string]int; next *job }
type key struct { id int }
type holder struct { k *key; a any }
func jobs() []*job { return []*job{{id: 0}, {id: 1}, {id: 2}, {id: 3}} }
func (j *job) runHook() { j.name += "x"; if j.hook != nil { j.hook() }; if j.set != nil { j.set(j.id) } }
func (j *job) run() { j.name += "x"; if k, ok := j.a.(*key); ok { k.id = j.id }; if h, ok := j.a.(*holder); ok { h.k.id = j.id; if q, ok := h.a.(*key); ok { q.id = j.id } } }
func (j *job) attach(k *key) { j.set = func(i int) { k.id = i } }
func (j *job) work() error { j.name += "x"; return j.err }
func (j *job) print() { if j.l != nil { j.l.Println(j.id) } }
func (j *job) write() { fmt.Fprint(j.w, j.id) }
func mk() (any, *key) { k := &key{}; return k, k }
func mkh() *holder { return &holder{k: &key{}} }
func anyKey() any { return &key{} }
func detach(j *job) { if v, ok := j.a.(*lib.View); ok { v.Labels = map[string]int{} } }
func bump(v *lib.View, j *job) { j.run(); v.Labels["a"]++ }
func bumpIf(v *lib.View, j *job, k *key) { j.run(); if k.id == 1 { v.Labels["a"]++ } }
func bumpBoth(v *lib.View, j *job, k *key) { j.run(); k.id++; v.Labels["a"] += k.id }
func bumpAt(v *lib.View, j *job) { j.run(); v.Items[j.id].N++ }
func only(i int) error { if i != 0 { return errors.New("skip") }; return nil }
func only2(i int) error { if err := only(i); err != nil { return fmt.Errorf("x: %w", err) }; return nil }
func pos(i int) (int, error) { if i > 0 { return 0, errors.New("skip") }; return i, nil }
func check(i int) error { if i > 100 { return errors.New("big") }; return nil }
func kind(i int) error { if i == 77 { return errors.New("bad") }; return nil }
func must(i int) { if i != 0 { panic("x") } }
func mustOk(i int) { if i < 0 { panic("x") } }
type enc struct { to any; n int }
func newEnc(k *key) *enc { return &enc{to: k} }
func (e *enc) put(j *job) { e.n++; if k, ok := e.to.(*key); ok { k.id = j.id } }
type boxed interface { put(j *job) }
func newBoxed(k *key) boxed { return &enc{to: k} }
func wrapAny(k *key) any { return k }
`
	var uses strings.Builder
	for i, c := range []struct{ body, want string }{
		{`j.run(); s.View().Labels["a"]++`, "SAFE004"},
		{`if err := j.work(); err != nil { fmt.Println(err); return }; s.View().Labels["a"]++`, missed},
		{`v := s.View(); j.run(); v.Tags[0] = j.name`, "SAFE004"},
		{`bump(s.View(), j)`, "SAFE004"},
		{`j.run(); for _, it := range s.View().Items { it.N++ }`, missed},
		{`j.err = j.work(); s.View().Labels["a"]++`, "SAFE004"},
		{`x := job{id: i, w: io.Discard}; x.run(); s.View().Labels["a"] = x.id`, "SAFE004"},
		{`k := &key{}; x := job{id: i, a: k}; x.run(); s.View().Labels["a"] = k.id`, "SAFE004"},
		{`n := 0; j.hook = func() { n++ }; j.run(); s.View().Labels["a"] = n`, "SAFE004"},
		{`if j == nil { return }; s.View().Labels["a"]++`, missed},
		{`if j != nil { s.View().Labels["a"]++ }`, missed},
		{`if j == nil { return }; j.run(); s.View().Labels["a"]++`, missed},
		{`bumpAt(s.View(), j)`, ""},
		{`j.run(); s.View().Items[j.id].N++`, ""},
		{`k := 0; j.hook = func() { k = i }; j.runHook(); s.View().Items[k].N++`, ""},
		{`k := 0; j.set = func(n int) { k = n }; j.runHook(); s.View().Items[k].N++`, ""},
		{`k := &key{}; j.a = k; j.run(); if k.id == 1 { s.View().Labels["a"]++ }`, ""},
		{`k := key{}; x := &job{id: i, a: &k}; x.run(); if k.id == 1 { s.View().Labels["a"]++ }`, ""},
		{`k := &key{}; h := &holder{k: k}; j.a = h; j.run(); if k.id == 1 { s.View().Labels["a"]++ }`, ""},
		{`k := &key{}; h := &holder{k: &key{}, a: k}; j.a = h; j.run(); if k.id == 1 { s.View().Labels["a"]++ }`, ""},
		{`a, k := mk(); j.a = a; j.run(); if k.id == 1 { s.View().Labels["a"]++ }`, ""},
		{`a := anyKey(); j.a = a; j.run(); if a.(*key).id == 1 { s.View().Labels["a"]++ }`, ""},
		{`a := anyKey(); j.a = a; j.run(); if k, ok := a.(*key); ok { if k.id == 1 { s.View().Labels["a"]++ } }`, ""},
		{`h := mkh(); j.a = h; j.run(); if h.k.id == 1 { s.View().Labels["a"]++ }`, ""},
		{`k := &key{}; j.attach(k); j.runHook(); if k.id == 1 { s.View().Labels["a"]++ }`, ""},
		{`k := &key{}; g := j.attach; g(k); j.runHook(); if k.id == 1 { s.View().Labels["a"]++ }`, ""},
		{`m := map[string]int{}; j.hook = func() { m["k"] = i }; j.runHook(); if m["k"] == 1 { s.View().Labels["a"]++ }`, ""},
		{`if err := only(i); err != nil { return }; s.View().Labels["a"]++`, ""},
		{`if err := only2(i); err != nil { return }; s.View().Labels["a"]++`, ""},
		{`_, err := pos(i); if err != nil { return }; s.View().Labels["a"]++`, ""},
		{`j.err = only(i); if j.err != nil { return }; s.View().Labels["a"]++`, ""},
		{`var err error; switch i { case 0: default: err = errors.New("x") }; if err != nil { return }; s.View().Labels["a"]++`, ""},
		{`var err error; defer func() { _ = err }(); err = only(i); if err != nil { return }; s.View().Labels["a"]++`, ""},
		{`var err error; defer func() { _ = err }(); if i > 50 { err = errors.New("x") }; if err != nil { return }; s.View().Labels["a"]++`, missed},
		{`defer func() { _ = recover() }(); must(i); s.View().Labels["a"]++`, ""},
		{`defer func() { _ = recover() }(); mustOk(i); s.View().Labels["a"]++`, missed},
		{`if err := check(i); err != nil { return }; s.View().Labels["a"]++`, missed},
		{`if err := kind(j.id); err != nil { return }; s.View().Labels["a"]++`, missed},
		{`var err error; switch i { case 0: err = check(i); case 1: err = kind(i) }; if err != nil { return }; s.View().Labels["a"]++`, missed},
		{`var err error; if i > 50 { err = errors.New("x") }; if err != nil { return }; s.View().Labels["a"]++`, missed},
		{`j.m = map[string]int{}; j.m["x"] = i; s.View().Labels["a"]++`, "SAFE004"},
		{`j.m = map[string]int{}; j.m["x"] = i; m := j.m; if m["x"] == 1 { s.View().Labels["a"]++ }`, ""},
		{`k := &key{}; e := newEnc(k); e.put(j); if k.id == 1 { s.View().Labels["a"]++ }`, ""},
		{`k := &key{}; e := newBoxed(k).(*enc); e.put(j); if k.id == 1 { s.View().Labels["a"]++ }`, ""},
		{`k := &key{}; e := &enc{to: k}; e.put(j); if k.id == 1 { s.View().Labels["a"]++ }`, ""},
		{`k := &key{}; e := enc{to: wrapAny(k)}; e.put(j); if k.id == 1 { s.View().Labels["a"]++ }`, ""},
		{`k := key{}; e := enc{}; e.to = &k; e.put(j); if k.id == 1 { s.View().Labels["a"]++ }`, ""},
		{`k := &key{}; e := enc{to: k}; g := e; g.put(j); if k.id == 1 { s.View().Labels["a"]++ }`, ""},
		{`k := &key{}; l := []any{k}; e := enc{to: l[0]}; e.put(j); if k.id == 1 { s.View().Labels["a"]++ }`, ""},
		{`k := &key{}; m := map[string]any{"k": k}; e := enc{to: m["k"]}; e.put(j); if k.id == 1 { s.View().Labels["a"]++ }`, ""},
		{`k := &key{}; e := newEnc(k); e.put(j); s.View().Labels["a"] = k.id`, "SAFE004"},
		{`var sb strings.Builder; fmt.Fprint(&sb, j.id); j.run(); s.View().Labels[sb.String()]++`, "SAFE004"},
		{`var sb strings.Builder; j.w = &sb; j.write(); if sb.String() == "1" { s.View().Labels["a"]++ }`, ""},
		{`k := &key{}; j.a = k; bumpIf(s.View(), j, k)`, ""},
		{`bumpBoth(s.View(), j, &key{id: 1})`, "SAFE004"},
		{`k := &key{}; q := k; j.a = q; j.run(); if k.id == 1 { s.View().Labels["a"]++ }`, ""},
		{`k := &key{}; j.next = &job{a: k}; j.next.id = i; j.next.run(); if k.id == 1 { s.View().Labels["a"]++ }`, ""},
		{`var ks [1]*key; ks[0] = &key{}; j.a = ks[0]; j.run(); if ks[0].id == 1 { s.View().Labels["a"]++ }`, ""},
	} {
		if c.want != "" {
			c.want = fmt.Sprintf(" // want %q", c.want)
		}
		fmt.Fprintf(&uses, "func f%d() { s := lib.New(); lib.ForEach(jobs(), func(i int, j *job) { %s }) }%s\n", i, c.body, c.want)
	}
	runFiles(t, map[string]string{
		"lib/lib.go":  filledRunLib,
		"lib/more.go": strings.Replace(filledRunMore, "package lib\n", "package lib\n\nimport \"sync\"\n", 1),
		"a/a.go":      "package a\n\nimport (\n\t\"errors\"\n\t\"fmt\"\n\t\"io\"\n\t\"lib\"\n\t\"log\"\n\t\"strings\"\n)\n" + jobs + uses.String(),
	}, "a")
}

// TestFilledResultRunByLongValues: a condition whose parts are used twice each, and an error that is stored back in its own
// variable, take no time.
func TestFilledResultRunByLongValues(t *testing.T) {
	runFiles(t, map[string]string{
		"lib/lib.go": filledRunLib,
		"lib/more.go": `package lib

import "sync"

func when(on bool, f func()) { if on { f() } }
func RunLong(n int, f func()) {
	var wg sync.WaitGroup
	for range n {
		a := n + 1
` + strings.Repeat("\t\ta = a*a + a\n", 60) + `		on := a != 0
		wg.Go(func() { when(on, f) })
	}
	wg.Wait()
}
func RunBack(n int, f func(int)) { var wg sync.WaitGroup; for i := range n { wg.Go(func() { f(i) }) }; wg.Wait() }
`,
		"a/a.go": `package a

import "lib"

func long() { s := lib.New(); lib.RunLong(4, func() { s.View().Labels["a"]++ }) } // it races, and is not reported
func back(i int) (err error) { defer func() { _ = recover() }(); for range i { e := err; err = e }; return err }
func loop() { s := lib.New(); lib.RunBack(4, func(i int) { if err := back(i); err != nil { return }; s.View().Labels["a"]++ }) } // it races, and is not reported
`,
	}, "a")
}

// filledRunFor are helpers that run their argument on one goroutine only, though a loop calls them several times.
const filledRunFor = `package run

import (
	"context"
	"fmt"
	"lib"
	"log"
	"sync"
	"time"
)

func nap() { time.Sleep(5 * time.Millisecond) }
type host struct { off bool; pending map[string]bool; started bool; done chan struct{}; cancel context.CancelFunc; f func(); state int; flags [2]bool; in struct{ on bool }; flag *bool; todo []string; n int; seen map[string]struct{}; id int; leader int; next *host; stop func() }
func nh() *host { return &host{pending: map[string]bool{"a": true}, flag: new(bool), todo: []string{"a"}, seen: map[string]struct{}{}} }
func (h *host) take(f func()) { if !h.pending["a"] { return }; delete(h.pending, "a"); go f() }
func (h *host) take2(k string, f func()) { if _, ok := h.pending[k]; !ok { return }; delete(h.pending, k); go f() }
func (h *host) takeClear(f func()) { if len(h.pending) == 0 { return }; clear(h.pending); go f() }
func (h *host) forget() { delete(h.pending, "a") }
func (h *host) runP(f func()) { if !h.pending["a"] { return }; go f() }
func (h *host) sdefer(f func()) { defer func() { h.started = true }(); if !h.started { go f() } }
func (h *host) gate(f func()) { if h.off { return }; go f() }
func (h *host) mark() { h.off = true }
func (h *host) scopy(f func()) { if h.flags[0] { return }; copy(h.flags[:], []bool{true}); go f() }
func when(on bool, f func()) { if on { go f() } }
func unless(done map[string]bool, f func()) { if done["a"] { return }; go f() }
type opts struct { first bool; name string }
func start(o opts, f func()) { if o.first { go f() } }
var first = true
var sched = nh()
var reg = map[string]bool{}
func finish() { first = false }
func runG(o *opts, f func()) { if o.first { go f() } }
var gopts = opts{first: true}
func whenEq(a, b int, f func()) { if a == b { go f() } }
func bg(f func()) chan struct{} { d := make(chan struct{}); go func() { defer close(d); f() }(); return d }
func safe(f func()) { defer func() { if r := recover(); r != nil { fmt.Println(r) } }(); f() }
func RunTake(n int, f func()) { h := nh(); for range n { h.take(f) }; nap() }
func RunTakeclear(n int, f func()) { h := nh(); for range n { h.takeClear(f) }; nap() }
func RunSdefer(n int, f func()) { h := nh(); for range n { h.sdefer(f) }; nap() }
func RunScopy(n int, f func()) { h := nh(); for range n { h.scopy(f) }; nap() }
func RunTake2(n int, f func()) { h := nh(); for range n { h.take2("a", f) }; nap() }
func RunForget(n int, f func()) { h := nh(); for range n { h.runP(f); h.forget() }; nap() }
func RunForget2(n int, f func()) { h := nh(); for range n { h.runP(f); delete(h.pending, "a") }; nap() }
func RunForget3(n int, f func()) { h := nh(); for range n { h.runP(f); clear(h.pending) }; nap() }
func RunMarkF(n int, f func()) { h := nh(); mk := h.mark; for range n { h.gate(f); mk() }; nap() }
func RunLibTake(n int, f func()) { h := lib.NewHost(); for range n { h.Take(f) }; nap() }
func RunWhenG(n int, f func()) { first = true; for range n { when(first, f); first = false }; nap() }
func RunWhenG2(n int, f func()) { first = true; for range n { when(first, f); finish() }; nap() }
func RunWhenG3(n int, f func()) { sched.off = false; for range n { when(!sched.off, f); sched.off = true }; nap() }
func RunSchedG(n int, f func()) { sched.off = false; for range n { sched.gate(f); sched.off = true }; nap() }
func RunSchedG2(n int, f func()) { sched.off = false; for range n { sched.gate(f); sched.mark() }; nap() }
func RunGoptsG(n int, f func()) { gopts.first = true; for range n { runG(&gopts, f); gopts.first = false }; nap() }
func RunGoptsG2(n int, f func()) { gopts.first = true; for range n { start(gopts, f); gopts.first = false }; nap() }
func RunRegG2(n int, f func()) { clear(reg); for range n { unless(reg, f); reg["a"] = true }; nap() }
func RunOpts(n int, f func()) { o := opts{first: true}; for range n { start(o, f); o.first = false }; nap() }
func RunEqFld(n int, f func()) { h := nh(); for range n { whenEq(h.n, 0, f); h.n++ }; nap() }
func RunCond1(n int, f func()) { for i := range n { if i == n-1 { when(true, f) } }; nap() }
func RunCond2(n int, f func()) { for i := range n { if i%n == 0 { when(true, f) } }; nap() }
func RunCond3(n int, f func()) { ids := []int{7, 1, 2, 3}; for i := range n { if ids[i] == 7 { when(true, f) } }; nap() }
func RunCond5(n int, f func()) { for i := range n { when(true, f); if i >= 0 { break } }; nap() }
func RunCond6(n int, f func()) { ran := 0; for range n { if ran > 0 { continue }; ran++; when(true, f) }; nap() }
func RunCond7(n int, f func()) { h := nh(); for range n { if h.started { continue }; h.started = true; go safe(f) }; nap() }
func RunCond8(n int, f func()) { var got *int; for i := range n { if got != nil { continue }; got = &i; go safe(f) }; nap() }
func RunCond9(n int, f func()) { var name string; for range n { if name != "" { continue }; name = "x"; go safe(f) }; nap() }
func RunCondLit(n int, f func()) { var wg sync.WaitGroup; for i := range n { wg.Go(func() { if i == n-1 { safe(f) } }) }; nap() }
func RunCondLit2(n int, f func()) { var wg sync.WaitGroup; for i := range n { wg.Go(func() { if i != n-1 { return }; safe(f) }) }; nap() }
func RunCondLit3(n int, f func()) { var wg sync.WaitGroup; lead := 2; for i := range n { wg.Go(func() { if i == lead { safe(f) } }) }; nap() }
func RunCondLit4(n int, f func()) { var wg sync.WaitGroup; for i := range n { lead := i == 2; wg.Go(func() { if lead { safe(f) } }) }; nap() }
func RunCondLitS(n int, f func()) { var wg sync.WaitGroup; names := []string{"a", "b", "c", "d"}; for i := range n { wg.Go(func() { switch names[i] { case "a": safe(f) } }) }; nap() }
func RunBg2(n int, f func()) { var p chan struct{}; for range n { if p != nil { <-p }; p = bg(f) }; nap() }
func RunBg3(n int, f func()) { var ds []chan struct{}; for range n { for _, d := range ds { <-d }; ds = append(ds, bg(f)) }; nap() }
type Sched struct {
	pending map[string]bool
	wg      sync.WaitGroup
	log     *log.Logger
}
func (s *Sched) Start(name string, f func()) {
	if !s.pending[name] {
		return
	}
	delete(s.pending, name)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		f()
	}()
}
func RunNames(names []string, f func()) {
	s := &Sched{pending: map[string]bool{"a": true}}
	for range names {
		s.Start("a", f)
	}
	s.wg.Wait()
}
var warm bool
func goIf(wg *sync.WaitGroup, on bool, f func()) {
	if on {
		wg.Go(f)
	}
}
func RunRounds(n int, f func()) {
	var wg sync.WaitGroup
	for range n {
		goIf(&wg, !warm, f)
		warm = true
	}
	wg.Wait()
}
func recovered(f func()) {
	defer func() {
		if r := recover(); r != nil {
			log.Println(r)
		}
	}()
	f()
}
func RunLeader(n, leader int, f func()) {
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			if i == leader {
				recovered(f)
			}
		})
	}
	wg.Wait()
}
func RunLast(n int, f func()) {
	var wg sync.WaitGroup
	for i := range n {
		if i == n-1 {
			lib.SafeGo(&wg, f)
		}
	}
	wg.Wait()
}
func RunFound(xs []string, f func()) {
	var wg sync.WaitGroup
	found := ""
	for _, x := range xs {
		if found != "" {
			continue
		}
		found = x
		lib.SafeGo(&wg, f)
	}
	wg.Wait()
}
func RunChain(n int, f func()) {
	var prev chan struct{}
	for range n {
		if prev != nil {
			<-prev
		}
		prev = bg(f)
	}
	<-prev
}
func RunChainWG(n int, f func()) {
	var wg sync.WaitGroup
	for i := range n {
		if i > 0 {
			wg.Wait()
		}
		lib.SafeGo(&wg, f)
	}
	wg.Wait()
}
type Lazy struct {
	started bool
	wg      sync.WaitGroup
}
func (l *Lazy) Start(f func()) {
	defer func() { l.started = true }()
	if !l.started {
		l.wg.Go(f)
	}
}
func RunLazy(n int, f func()) {
	var l Lazy
	for range n {
		l.Start(f)
	}
	l.wg.Wait()
}
`

// TestFilledResultRunForOne: one of the goroutines writes, by an error, a test for nil, a leader or a state that the
// function or a helper asks. None of these races under the race detector.
func TestFilledResultRunForOne(t *testing.T) {
	runFiles(t, map[string]string{
		"lib/lib.go":  filledRunLib,
		"lib/more.go": filledRunOthers,
		"run/run.go":  filledRunFor,
		"a/a.go": `package a

import (
	"context"
	"errors"
	"fmt"
	"lib"
	"run"
	"strconv"
)

var errSkip = errors.New("skip")
var ErrNotLeader = errors.New("not leader")
type Node struct { ID int; Leader bool; Name string; Role int; Err error }
func nodes() []*Node { return []*Node{{ID: 0, Leader: true, Name: "main"}, {ID: 1, Name: "b", Role: 2}, {ID: 2, Name: "c", Role: 2}, {ID: 3, Name: "d", Role: 2}} }
type Cluster struct { leader int; s *lib.S; name string }
func (c *Cluster) mustLead(id int) error { if id != c.leader { return ErrNotLeader }; return nil }
func (c *Cluster) mustLeadF(id int) error { if id != c.leader { return fmt.Errorf("node %d: %w", id, ErrNotLeader) }; return nil }
func leaderOnly(n *Node) error { if !n.Leader { return ErrNotLeader }; return nil }
func (n *Node) check() error { if n.ID != 0 { return errSkip }; return nil }
func (n *Node) checkName() error { if n.Name != "main" { return errSkip }; return nil }
func onlyName(name string) error { if name != "main" { return errSkip }; return nil }
func onlyLast(i, n int) error { if i != n-1 { return errSkip }; return nil }
func only(i int) error { if i != 0 { return errSkip }; return nil }
func onlyRole(n *Node) error { if n.Role == 2 { return errSkip }; return nil }
func onlyMod(i int) error { if i%4 != 0 { return errSkip }; return nil }
func onlyMap(i int) error { if !own[i] { return errSkip }; return nil }
var own = map[int]bool{0: true}
type ID int
func onlyID(i ID) error { if i != 0 { return errSkip }; return nil }
func onlyStr(i int) error { n := strconv.Itoa(i); if n != "0" { return errSkip }; return nil }
func isLead(i int) bool { return i == 0 }
func onlyPred(i int) error { if !isLead(i) { return errSkip }; return nil }
func onlyJoin(i int) error { return errors.Join(only(i)) }
func onlyDefer(i int) (err error) { defer func() { if err != nil { err = fmt.Errorf("x: %w", err) } }(); return only(i) }
func parse(n *Node) (int, error) { if n.Name != "main" { return 0, errSkip }; return 1, nil }
func fErrLast() { s := lib.New(); lib.Each(4, func(i int) { if err := onlyLast(i, 4); err != nil { return }; s.View().Labels["a"]++ }) }
func fErrMod() { s := lib.New(); lib.Each(4, func(i int) { if err := onlyMod(i); err != nil { return }; s.View().Labels["a"]++ }) }
func fErrMapG() { s := lib.New(); lib.Each(4, func(i int) { if err := onlyMap(i); err != nil { return }; s.View().Labels["a"]++ }) }
func fErrId() { s := lib.New(); lib.Each(4, func(i int) { if err := onlyID(ID(i)); err != nil { return }; s.View().Labels["a"]++ }) }
func fErrStr() { s := lib.New(); lib.Each(4, func(i int) { if err := onlyStr(i); err != nil { return }; s.View().Labels["a"]++ }) }
func fErrPred() { s := lib.New(); lib.Each(4, func(i int) { if err := onlyPred(i); err != nil { return }; s.View().Labels["a"]++ }) }
func fErrJoin() { s := lib.New(); lib.Each(4, func(i int) { if err := onlyJoin(i); err != nil { return }; s.View().Labels["a"]++ }) }
func fErrDef() { s := lib.New(); lib.Each(4, func(i int) { if err := onlyDefer(i); err != nil { return }; s.View().Labels["a"]++ }) }
func fErrClosure() { s := lib.New(); lib.Each(4, func(i int) { chk := func() error { if i != 0 { return errSkip }; return nil }; if err := chk(); err != nil { return }; s.View().Labels["a"]++ }) }
func fNodeLeader() { s := lib.New(); lib.EachOf(nodes(), func(n *Node) { if err := leaderOnly(n); err != nil { return }; s.View().Labels["a"]++ }) }
func fNodeCheck() { s := lib.New(); lib.EachOf(nodes(), func(n *Node) { if err := n.check(); err != nil { return }; s.View().Labels["a"]++ }) }
func fNodeName() { s := lib.New(); lib.EachOf(nodes(), func(n *Node) { if err := n.checkName(); err != nil { return }; s.View().Labels["a"]++ }) }
func fNodeName2() { s := lib.New(); lib.EachOf(nodes(), func(n *Node) { if err := onlyName(n.Name); err != nil { return }; s.View().Labels["a"]++ }) }
func fNodeRole() { s := lib.New(); lib.EachOf(nodes(), func(n *Node) { if err := onlyRole(n); err != nil { return }; s.View().Labels["a"]++ }) }
func fNodeParse() { s := lib.New(); lib.EachOf(nodes(), func(n *Node) { x, err := parse(n); if err != nil { return }; s.View().Labels["a"] += x }) }
func fCluster1() { c := &Cluster{s: lib.New()}; lib.Each(4, func(id int) { if err := c.mustLead(id); err != nil { return }; c.s.View().Labels["a"]++ }) }
func fCluster2() { c := &Cluster{s: lib.New(), leader: 2}; _ = lib.EachErr(4, func(id int) error { if err := c.mustLeadF(id); err != nil { return err }; c.s.View().Labels["a"]++; return nil }) }
func fNodeErrF() { s := lib.New(); ns := nodes(); for _, n := range ns[1:] { n.Err = errSkip }; lib.EachOf(ns, func(n *Node) { if n.Err != nil { return }; s.View().Labels["a"]++ }) }
func fNilLead() { s := lib.New(); lib.EachOf([]*Node{nil, {ID: 1}, nil, nil}, func(lead *Node) { if lead == nil { return }; s.View().Labels["a"]++ }) }
func fNilHook() { s := lib.New(); lib.EachOf([]func(){nil, func() {}, nil, nil}, func(h func()) { if h != nil { s.View().Labels["a"]++ } }) }
func fNilErrP() { s := lib.New(); lib.EachOf([]error{nil, errSkip, errSkip, errSkip}, func(err error) { if err != nil { return }; s.View().Labels["a"]++ }) }
func fCtxCancelP() { s := lib.New(); var cs []context.Context; for i := range 4 { c, stop := context.WithCancel(context.Background()); defer stop(); if i > 0 { stop() }; cs = append(cs, c) }; lib.EachOf(cs, func(ctx context.Context) { if ctx.Err() != nil { return }; s.View().Labels["a"]++ }) }
func fCtxCancelE() { s := lib.New(); var cs []context.Context; for i := range 4 { c, stop := context.WithCancel(context.Background()); defer stop(); if i > 0 { stop() }; cs = append(cs, c) }; lib.EachOf(cs, func(ctx context.Context) { if err := ctx.Err(); err != nil { return }; s.View().Labels["a"]++ }) }
func fTake() { s := lib.New(); run.RunTake(4, func() { s.View().Labels["a"]++ }) }
func fTakeclear() { s := lib.New(); run.RunTakeclear(4, func() { s.View().Labels["a"]++ }) }
func fSdefer() { s := lib.New(); run.RunSdefer(4, func() { s.View().Labels["a"]++ }) }
func fScopy() { s := lib.New(); run.RunScopy(4, func() { s.View().Labels["a"]++ }) }
func fTake2() { s := lib.New(); run.RunTake2(4, func() { s.View().Labels["a"]++ }) }
func fForget() { s := lib.New(); run.RunForget(4, func() { s.View().Labels["a"]++ }) }
func fForget2() { s := lib.New(); run.RunForget2(4, func() { s.View().Labels["a"]++ }) }
func fForget3() { s := lib.New(); run.RunForget3(4, func() { s.View().Labels["a"]++ }) }
func fMarkF() { s := lib.New(); run.RunMarkF(4, func() { s.View().Labels["a"]++ }) }
func fLibTake() { s := lib.New(); run.RunLibTake(4, func() { s.View().Labels["a"]++ }) }
func fWhenG() { s := lib.New(); run.RunWhenG(4, func() { s.View().Labels["a"]++ }) }
func fWhenG2() { s := lib.New(); run.RunWhenG2(4, func() { s.View().Labels["a"]++ }) }
func fWhenG3() { s := lib.New(); run.RunWhenG3(4, func() { s.View().Labels["a"]++ }) }
func fSchedG() { s := lib.New(); run.RunSchedG(4, func() { s.View().Labels["a"]++ }) }
func fSchedG2() { s := lib.New(); run.RunSchedG2(4, func() { s.View().Labels["a"]++ }) }
func fGoptsG() { s := lib.New(); run.RunGoptsG(4, func() { s.View().Labels["a"]++ }) }
func fGoptsG2() { s := lib.New(); run.RunGoptsG2(4, func() { s.View().Labels["a"]++ }) }
func fRegG2() { s := lib.New(); run.RunRegG2(4, func() { s.View().Labels["a"]++ }) }
func fOpts() { s := lib.New(); run.RunOpts(4, func() { s.View().Labels["a"]++ }) }
func fEqFld() { s := lib.New(); run.RunEqFld(4, func() { s.View().Labels["a"]++ }) }
func fCond1() { s := lib.New(); run.RunCond1(4, func() { s.View().Labels["a"]++ }) }
func fCond2() { s := lib.New(); run.RunCond2(4, func() { s.View().Labels["a"]++ }) }
func fCond3() { s := lib.New(); run.RunCond3(4, func() { s.View().Labels["a"]++ }) }
func fCond5() { s := lib.New(); run.RunCond5(4, func() { s.View().Labels["a"]++ }) }
func fCond6() { s := lib.New(); run.RunCond6(4, func() { s.View().Labels["a"]++ }) }
func fCond7() { s := lib.New(); run.RunCond7(4, func() { s.View().Labels["a"]++ }) }
func fCond8() { s := lib.New(); run.RunCond8(4, func() { s.View().Labels["a"]++ }) }
func fCond9() { s := lib.New(); run.RunCond9(4, func() { s.View().Labels["a"]++ }) }
func fCondLit() { s := lib.New(); run.RunCondLit(4, func() { s.View().Labels["a"]++ }) }
func fCondLit2() { s := lib.New(); run.RunCondLit2(4, func() { s.View().Labels["a"]++ }) }
func fCondLit3() { s := lib.New(); run.RunCondLit3(4, func() { s.View().Labels["a"]++ }) }
func fCondLit4() { s := lib.New(); run.RunCondLit4(4, func() { s.View().Labels["a"]++ }) }
func fCondLitS() { s := lib.New(); run.RunCondLitS(4, func() { s.View().Labels["a"]++ }) }
func fBg2() { s := lib.New(); run.RunBg2(4, func() { s.View().Labels["a"]++ }) }
func fBg3() { s := lib.New(); run.RunBg3(4, func() { s.View().Labels["a"]++ }) }
func fNames() { s := lib.New(); run.RunNames([]string{"a", "b", "a"}, func() { s.View().Labels["a"]++ }) }
func fRounds() { s := lib.New(); run.RunRounds(4, func() { s.View().Labels["a"]++ }) }
func fLast() { s := lib.New(); run.RunLast(4, func() { s.View().Labels["a"]++ }) }
func fFound() { s := lib.New(); run.RunFound([]string{"a", "b", "a"}, func() { s.View().Labels["a"]++ }) }
func fChain() { s := lib.New(); run.RunChain(4, func() { s.View().Labels["a"]++ }) }
func fChainWG() { s := lib.New(); run.RunChainWG(4, func() { s.View().Labels["a"]++ }) }
func fLazy() { s := lib.New(); run.RunLazy(4, func() { s.View().Labels["a"]++ }) }
`}, "a")
}

// filledRunOthers are more functions of the package of filledRunLib, that start what they are given.
const filledRunOthers = `package lib

import (
	"errors"
	"fmt"
	"sync"
)

type Host struct{ pending map[string]bool }

func NewHost() *Host { return &Host{pending: map[string]bool{"a": true}} }
func (h *Host) Take(f func()) { if !h.pending["a"] { return }; delete(h.pending, "a"); go f() }
func Safe(f func()) { defer func() { if r := recover(); r != nil { fmt.Println(r) } }(); f() }
func SafeGo(wg *sync.WaitGroup, f func()) { wg.Add(1); go func() { defer wg.Done(); Safe(f) }() }
func EachOf[T any](xs []T, f func(T)) { var wg sync.WaitGroup; for _, x := range xs { wg.Add(1); go func(x T) { defer wg.Done(); f(x) }(x) }; wg.Wait() }
func EachErr(n int, f func(i int) error) error { errs := make([]error, n); var wg sync.WaitGroup; for i := range n { wg.Go(func() { errs[i] = f(i) }) }; wg.Wait(); return errors.Join(errs...) }
`

// TestFilledResultSameInEach: what differs between the goroutines by way of memory that each has for itself, and loops of
// one round. All were run with the race detector: those with a report race, and those without do not, but where it says so.
func TestFilledResultSameInEach(t *testing.T) {
	runFiles(t, map[string]string{"lib/lib.go": filledRunLib, "run/run.go": `package run

import "sync"

func Times(n int, f func(int)) { var wg sync.WaitGroup; for i := range n { wg.Add(1); go func() { defer wg.Done(); defer func() { _ = recover() }(); f(i) }() }; wg.Wait() }
func Plain(n int, f func(int)) { var wg sync.WaitGroup; for i := range n { wg.Go(func() { f(i) }) }; wg.Wait() }
func OnceL(f func(int)) { var wg sync.WaitGroup; for i := range 1 { wg.Go(func() { f(i) }) }; wg.Wait() }
func OnceF(f func(int)) { var wg sync.WaitGroup; for i := 3; i < 4; i++ { wg.Go(func() { f(i) }) }; wg.Wait() }
func OnceA(f func(int)) { var wg sync.WaitGroup; for i := range [1]int{} { wg.Go(func() { f(i) }) }; wg.Wait() }
func Flag(n int, f func(int)) { var wg sync.WaitGroup; on := true; for on { on = false; wg.Go(func() { f(n) }) }; wg.Wait() }
func Brk(n int, f func(int)) { var wg sync.WaitGroup; for i := range n { wg.Go(func() { f(i) }); if i == 0 { break } }; wg.Wait() }
func WaitIn(n int, f func(int)) { var wg sync.WaitGroup; for i := range n { wg.Go(func() { f(i) }); wg.Wait() } }
func Seq(n int, f func(int)) { for i := range n { f(i) } }
func StartThenWait(f func(int), i int) { var wg sync.WaitGroup; wg.Go(func() { f(i) }); wg.Wait() }
func ViaWait(n int, f func(int)) { for i := range n { StartThenWait(f, i) } }
func Inner(n int, f func(int)) { var wg sync.WaitGroup; for i := range n { for range 1 - min(i, 1) { wg.Go(func() { f(i) }) } }; wg.Wait() }
func Two(f func(int)) { var wg sync.WaitGroup; wg.Go(func() { f(1) }); wg.Go(func() { f(2) }); wg.Wait() }
func GoCall(f func(int)) { var wg sync.WaitGroup; wg.Go(func() { f(1) }); f(2); wg.Wait() }
func Four(f func(int)) { var wg sync.WaitGroup; for i := range 4 { wg.Go(func() { f(i) }) }; wg.Wait() }
func Nest(n int, f func(int)) { var wg sync.WaitGroup; for i := 0; i < n; i++ { for j := 0; j < n; j++ { wg.Go(func() { f(i * j) }) } }; wg.Wait() }
func Hdr(xs map[string]int, f func(int)) { var wg sync.WaitGroup; for _, x := range xs { wg.Go(func() { f(x) }) }; wg.Wait() }
`, "a/a.go": `package a

import (
	"fmt"
	"lib"
	"log"
	"run"
)

type opts struct{ i int }
type rec struct{ id int; v *lib.View; labels map[string]int }
type C struct{ parts []*lib.Item; one *lib.Item; on bool }
func newC() *C { return &C{parts: lib.Items(), one: &lib.Item{}, on: true} }
type W struct { It *lib.Item; N int }
func (c *C) getOf(o *opts) *W { w := &W{}; func() { w.It = c.parts[o.i] }(); return w }
func (c *C) getOne() *W { w := &W{}; func() { w.It = c.one }(); return w }
func (c *C) getBoth() *W { w := &W{}; func() { w.It = c.one; w.N = 1 }(); return w }
func (o *opts) set(i int) { o.i = i }
func bumpIf(w *W) { if w.N == 0 { return }; w.It.N++ }
func bump(w *W) { w.It.N++ }
func bumpN(w *W, n int) { w.It.N += n }
func (r *rec) wipe() { r.v.Labels = map[string]int{} }
func detach(w *W, i int) { if i > 0 { w.It = &lib.Item{} } }
func must(i int) { if i != 0 { panic("no") } }
func deepMust(i int) { fmt.Println(i); must(i) }
func fresh(p **lib.Item) { *p = &lib.Item{} }
func fOpt() { c := newC(); run.Times(4, func(i int) { o := &opts{i: i}; c.getOf(o).It.N++ }) }
func fOptSet() { c := newC(); run.Times(4, func(i int) { o := &opts{}; o.set(i); c.getOf(o).It.N++ }) }
func fOptVar() { c := newC(); run.Times(4, func(i int) { var o opts; o.i = i; c.getOf(&o).It.N++ }) }
func fFieldIf() { c := newC(); run.Times(4, func(i int) { w := c.getBoth(); if i != 0 { w.N = 0 }; bumpIf(w) }) }
func fFieldIfIn() { c := newC(); run.Times(4, func(i int) { w := c.getOne(); if i == 0 { w.N = 1 }; if w.N == 0 { return }; w.It.N++ }) }
func fFieldPtr() { c := newC(); run.Times(4, func(i int) { w := c.getOne(); p := &w.N; if i == 0 { *p = 1 }; bumpIf(w) }) }
func fWipe() { s := lib.New(); run.Times(4, func(i int) { v := s.View(); r := &rec{v: v}; if i > 0 { r.wipe() }; v.Labels["a"]++ }) }
func fDetach() { c := newC(); run.Times(4, func(i int) { w := c.getOne(); detach(w, i); bump(w) }) }
func fMust() { c := newC(); run.Times(4, func(i int) { must(i); c.getOne().It.N++ }) }
func fDeepMust() { c := newC(); run.Times(4, func(i int) { deepMust(i); c.getOne().It.N++ }) }
func fMustDefer() { c := newC(); run.Times(4, func(i int) { func() { defer must(i) }(); c.getOne().It.N++ }) }
func fFresh() { c := newC(); run.Times(4, func(i int) { w := c.getOne(); if i > 0 { fresh(&w.It) }; w.It.N++ }) }
func fFreshPhi() { c := newC(); run.Times(4, func(i int) { w := c.getOne(); var other *lib.Item; p := &w.It; if i == 0 { p = &other }; *p = &lib.Item{}; w.It.N++ }) }
func fOnce1() { c := newC(); run.Times(1, func(i int) { bumpN(c.getOne(), i) }) }
func fOnceL() { c := newC(); run.OnceL(func(i int) { bumpN(c.getOne(), i) }) }
func fOnceF() { c := newC(); run.OnceF(func(i int) { bumpN(c.getOne(), i) }) }
func fOnceA() { c := newC(); run.OnceA(func(i int) { bumpN(c.getOne(), i) }) }
func fFlag() { c := newC(); run.Flag(4, func(i int) { bumpN(c.getOne(), i) }) }
func fBrk() { c := newC(); run.Brk(4, func(i int) { bumpN(c.getOne(), i) }) }
func fWaitIn() { c := newC(); run.WaitIn(4, func(i int) { bumpN(c.getOne(), i) }) }
func fSeq() { c := newC(); go run.Seq(4, func(i int) { bumpN(c.getOne(), i) }) }
func fViaWait() { c := newC(); run.ViaWait(4, func(i int) { bumpN(c.getOne(), i) }) }
func fInner() { c := newC(); run.Inner(4, func(i int) { bumpN(c.getOne(), i) }) }
func fLoopSet() { c := newC(); run.Times(4, func(i int) { w := c.getOne(); for k := 0; k < i; k++ { w.It = &lib.Item{} }; w.It.N++ }) }
func fClosureK() { c := newC(); run.Times(4, func(i int) { k := func() bool { return i == 0 }; if k() || (i < 0 && k()) { c.getOne().It.N++ } }) }
func fSetCell() { c := newC(); run.Times(4, func(i int) { on := false; set := func() { on = i == 0 }; set(); set(); if on { c.getOne().It.N++ } }) }
func fSwap() { c := newC(); run.Times(4, func(i int) { a, b := c.getOne(), &W{It: &lib.Item{}}; if i > 0 { a, b = b, a }; bump(a); _ = b }) }
func fSwapIt() { c := newC(); run.Times(4, func(i int) { a, b := c.getOne(), &W{It: &lib.Item{}}; if i > 0 { a.It, b.It = b.It, a.It }; bump(a) }) }
func fArr() { c := newC(); run.Times(4, func(i int) { ws := [2]*W{c.getOne(), {It: &lib.Item{}}}; bump(ws[min(i, 1)]) }) }
func fArrSet() { c := newC(); run.Times(4, func(i int) { w := c.getOne(); ps := [2]**lib.Item{&w.It, new(*lib.Item)}; if i > 0 { *ps[0] = &lib.Item{} }; w.It.N++ }) }
func fCopy() { c := newC(); run.Times(4, func(i int) { w := *c.getOne(); if i > 0 { w = W{It: &lib.Item{}} }; w.It.N++ }) }
func fCopyInto() { c := newC(); run.Times(4, func(i int) { w := c.getOne(); if i > 0 { *w = W{It: &lib.Item{}} }; w.It.N++ }) }
func fItemsApp() { s := lib.New(); run.Times(4, func(i int) { v := s.View(); v.Items = append([]*lib.Item{}, v.Items[i:]...); if len(v.Items) > 0 { v.Items[0].N++ } }) }
func fCapParam() { c := newC(); run.Times(4, func(i int) { func(k int) { if k == 0 { c.getOne().It.N++ } }(i) }) }
func fShadow() { c := newC(); run.Times(4, func(i int) { on := map[bool]int{i == 0: 1}; for b := range on { if b { c.getOne().It.N++ } } }) }
func fStrIdx() { c := newC(); run.Times(4, func(i int) { s := "abcd"; if s[i] == 'a' { c.getOne().It.N++ } }) }

func fR1() { c := newC(); run.Times(4, func(i int) { bumpN(c.getOne(), i) }) } // it races, and is not reported
func fR1b() { c := newC(); run.Plain(4, func(i int) { bumpN(c.getOne(), i) }) } // want "SAFE004"
func fR2() { c := newC(); run.Times(4, func(i int) { w := c.getOne(); w.N = i; w.It.N += w.N }) } // want "SAFE004"
func fR3() { c := newC(); run.Times(4, func(i int) { o := &opts{}; o.set(i); w := c.getOne(); bumpN(w, o.i) }) } // it races, and is not reported
func fR3b() { c := newC(); run.Plain(4, func(i int) { o := &opts{}; o.set(i); w := c.getOne(); bumpN(w, o.i) }) } // want "SAFE004"
func fR4() { c := newC(); run.Times(4, func(i int) { if i == 3 { log.SetFlags(log.Flags()) }; bump(c.getOne()) }) } // it races, and is not reported
func fR5() { c := newC(); run.Times(4, func(i int) { if i == 3 { fmt.Println("x") }; bump(c.getOne()) }) } // it races, and is not reported
func fR5b() { c := newC(); run.Plain(4, func(i int) { if i == 3 { fmt.Println("x") }; bump(c.getOne()) }) } // want "SAFE004"
func fR6() { c := newC(); run.Two(func(i int) { c.getOne().It.N = i }) } // want "SAFE004"
func fR7() { c := newC(); run.GoCall(func(i int) { c.getOne().It.N = i }) } // want "SAFE004"
func fR8() { c := newC(); run.Four(func(i int) { c.getOne().It.N = i }) } // want "SAFE004"
func fR9() { c := newC(); run.Nest(3, func(i int) { c.getOne().It.N = i }) } // it races, and is not reported
func fR10() { c := newC(); run.Hdr(map[string]int{"a": 1, "b": 2}, func(i int) { c.getOne().It.N = i }) } // want "SAFE004"
`}, "a")
}

// TestFilledResultSureOnly: a helper that may start only one goroutine, a test of what a call returns that may be another
// each time, a copy that may be of nothing, and a panic in some of the goroutines that a recover ends. All cases were run
// with the race detector: those with a report race, and those without do not, but for the ones marked missed, and that the detector does not see
// a clear of a slice.
func TestFilledResultSureOnly(t *testing.T) {
	const lib = `package lib

import "sync"

type Pool struct{ N int }

var Dry = true

func (p Pool) Do(f func(int))      { Each(p.N, f) }
func (p Pool) Own(f func(int))     { var wg sync.WaitGroup; for i := range p.N { wg.Go(func() { f(i) }) }; wg.Wait() }
func Single(f func(int))           { Each(1, f) }
func None(f func(int))             { Each(0, f) }
func Via(n int, f func(int))       { Each(n, f) }
func Conv(n int64, f func(int))    { Each(int(n), f) }
func Half(n int, f func(int))      { Each(n/2, f) }
func More(n int, f func(int))      { Each(n+1, f) }
func Four(f func(int))             { Each(4, f) }
func From1(n int, f func(int))     { var wg sync.WaitGroup; for i := 1; i < n; i++ { wg.Go(func() { f(i) }) }; wg.Wait() }
func Chunks(n, k int, f func(int)) { var wg sync.WaitGroup; for i := 0; i < n; i += k { wg.Go(func() { f(i) }) }; wg.Wait() }
func Safe(n int, f func(int))      { var wg sync.WaitGroup; for i := range n { wg.Go(func() { defer func() { _ = recover() }(); f(i) }) }; wg.Wait() }
func call(f func(int), i int)      { defer func() { _ = recover() }(); f(i) }
func Safe2(n int, f func(int))     { var wg sync.WaitGroup; for i := range n { wg.Go(func() { call(f, i) }) }; wg.Wait() }
func Safe3(n int, f func(int))     { Safe2(n, f) }
func (s *S) Dry() *View            { v := s.View(); if Dry { v.Tags = nil }; return v }
func (s *S) Mode() *Mode           { m := &Mode{Dry: Dry}; func() { m.Labels = s.labels }(); return m }
func (s *S) Never() *Mode          { m := &Mode{}; func() { m.Labels = s.labels }(); return m }

type Mode struct { Labels map[string]int; Dry bool }

var left = 1

func Alone(f func(int))           { Each(1, f) }
func Alone2(f func(int))          { Alone(f) }
func InBack(f func(int))          { var wg sync.WaitGroup; wg.Go(func() { Each(1, f) }); wg.Wait() }
func Lit1(f func(string))         { var wg sync.WaitGroup; for _, x := range []string{"a"} { wg.Go(func() { f(x) }) }; wg.Wait() }
func Lit2(f func(string))         { var wg sync.WaitGroup; for _, x := range []string{"a", "b"} { wg.Go(func() { f(x) }) }; wg.Wait() }
func Map1(f func(string))         { var wg sync.WaitGroup; for x := range map[string]int{"a": 1} { wg.Go(func() { f(x) }) }; wg.Wait() }
func EachOf(xs []string, f func(string)) { var wg sync.WaitGroup; for _, x := range xs { wg.Go(func() { f(x) }) }; wg.Wait() }
func Claim() bool                 { left--; return left == 0 }
`
	const decls = `
type conf struct{ n int }
type node struct{ id int; name string }

var dry = true
var mode = conf{1}

func (c conf) run(f func(int))    { lib.Each(c.n, f) }
func (c *conf) isOne() bool       { return c.n == 1 }
func dryRun() bool                { return dry }
func dryRun2() (bool, error)      { return dryRun(), nil }
func loadConf() conf              { return mode }
func off() bool                   { return false }
func setDry(p *bool)              { *p = dry }
func fill(v *lib.View, xs []string)  { copy(v.Tags, xs) }
func fillAt(v *lib.View, i int)   { v.Labels["a"] = []int{1}[i] }
func fillN(v *lib.View, i int)    { v.Labels["a"] = i }
func payload(i int) []string      { if i == 1 { return []string{"x"} }; return nil }
func strict(i int)                { if i != 0 { panic("i") } }
func safeOne(i int)               { defer func() { _ = recover() }(); strict(i) }
`
	const w = `s.View().Labels["a"] = i`
	var uses strings.Builder
	for i, c := range []struct{ body, want string }{
		// How many goroutines there are.
		{`lib.Single(func(i int) { ` + w + ` })`, ""},
		{`lib.None(func(i int) { ` + w + ` })`, ""},
		{`lib.Alone(func(i int) { ` + w + ` })`, ""},
		{`lib.Alone2(func(i int) { ` + w + ` })`, ""},
		{`lib.InBack(func(i int) { ` + w + ` })`, ""},
		{`lib.Via(1, func(i int) { ` + w + ` })`, ""},
		{`lib.Conv(1, func(i int) { ` + w + ` })`, ""},
		{`lib.Half(2, func(i int) { ` + w + ` })`, ""},
		{`lib.From1(2, func(i int) { ` + w + ` })`, ""},
		{`lib.Chunks(4, 4, func(i int) { ` + w + ` })`, ""},
		{`conf{1}.run(func(i int) { ` + w + ` })`, ""},
		{`lib.Pool{1}.Do(func(i int) { ` + w + ` })`, ""},
		{`lib.Pool{1}.Own(func(i int) { ` + w + ` })`, ""},
		{`c := conf{1}; lib.Each(c.n, func(i int) { ` + w + ` })`, ""},
		{`lib.Each(mode.n, func(i int) { ` + w + ` })`, ""},
		{`n := 4; if dry { n = 1 }; lib.Each(n, func(i int) { ` + w + ` })`, ""},
		{`n := 4; func() { n = 1 }(); lib.Each(n, func(i int) { ` + w + ` })`, ""},
		{`lib.Each(len([]int{1}), func(i int) { ` + w + ` })`, ""},
		{`n := map[string]int{"a": 1}; if k, ok := n["a"]; ok { lib.Each(k, func(i int) { ` + w + ` }) }`, ""},
		{`lib.Each(min(4, 1), func(i int) { ` + w + ` })`, ""},
		{`lib.Lit1(func(x string) { s.View().Labels[x]++ })`, ""},
		{`lib.Map1(func(x string) { s.View().Labels[x]++ })`, ""},
		{`lib.EachOf([]string{"a"}, func(x string) { s.View().Labels[x]++ })`, ""},
		{`lib.Pool{4}.Do(func(i int) { ` + w + ` })`, missed},
		{`lib.Chunks(4, 1, func(i int) { ` + w + ` })`, missed},
		{`lib.Via(4, func(i int) { ` + w + ` })`, "SAFE004"},
		{`lib.Conv(4, func(i int) { ` + w + ` })`, "SAFE004"},
		{`lib.More(4, func(i int) { ` + w + ` })`, "SAFE004"},
		{`lib.Four(func(i int) { ` + w + ` })`, "SAFE004"},
		{`n := 4; lib.Each(n, func(i int) { ` + w + ` })`, "SAFE004"},
		{`n := 4; func() { println(n) }(); lib.Each(n, func(i int) { ` + w + ` })`, "SAFE004"},
		{`lib.Lit2(func(x string) { s.View().Labels["a"]++ })`, "SAFE004"},
		{`lib.EachOf([]string{"a", "b"}, func(x string) { s.View().Labels["a"]++ })`, "SAFE004"},
		{`xs := []string{"a", "b"}; lib.Each(len(xs), func(i int) { ` + w + ` })`, "SAFE004"},

		// What a call returns.
		{`lib.Each(4, func(i int) { if dryRun() { return }; ` + w + ` })`, ""},
		{`lib.Each(4, func(i int) { if d, _ := dryRun2(); d { return }; ` + w + ` })`, ""},
		{`lib.Each(4, func(i int) { if loadConf().n == 1 { return }; ` + w + ` })`, ""},
		{`lib.Each(4, func(i int) { if mode.isOne() { return }; ` + w + ` })`, ""},
		{`lib.Each(4, func(i int) { var d bool; setDry(&d); if d { return }; ` + w + ` })`, ""},
		{`lib.Safe2(4, func(int) { if dryRun() { return }; s.View().Labels["a"]++ })`, ""},
		{`lib.Safe(4, func(i int) { if mode.isOne() { panic("one") }; ` + w + ` })`, ""},
		{`lib.Each(4, func(i int) { t := time.Now(); if time.Since(t) > time.Hour { ` + w + ` } })`, ""},
		{`lib.Each(4, func(i int) { m := s.Mode(); if m.Dry { return }; m.Labels["a"] = i })`, ""},
		{`lib.Each(4, func(i int) { if lib.Claim() { ` + w + ` } })`, missed},
		{`lib.Each(4, func(i int) { if off() { return }; ` + w + ` })`, "SAFE004"},
		{`lib.Each(4, func(i int) { if dryRun() { println("dry") }; ` + w + ` })`, "SAFE004"},
		{`lib.Each(4, func(i int) { t := time.Now(); ` + w + `; _ = time.Since(t) })`, "SAFE004"},
		{`lib.Each(4, func(i int) { s.Mode().Labels["a"] = i })`, "SAFE004"},
		{`lib.Each(4, func(i int) { m := s.Never(); if m.Dry { return }; m.Labels["a"] = i })`, "SAFE004"},
		{`lib.Each(4, func(i int) { v := s.View(); if len(v.Items) < 2 { return }; v.Labels["a"] = i })`, "SAFE004"},

		// How much is copied.
		{`lib.Each(4, func(i int) { copy(s.View().Tags, payload(i)) })`, ""},
		{`src := []string{"a"}; lib.Each(2, func(i int) { copy(s.View().Tags, src[:i]) })`, ""},
		{`lib.Each(2, func(i int) { copy(s.View().Tags, make([]string, i)) })`, ""},
		{`lib.Each(4, func(i int) { fill(s.View(), payload(i)) })`, ""},
		{`lib.Each(2, func(i int) { clear(s.View().Tags[:i]) })`, ""},
		{`lib.Each(2, func(i int) { v := s.View(); its := make([]*lib.Item, 1); its[0] = &lib.Item{}; copy(its, v.Items[:i]); its[0].N++ })`, ""},
		{`src := []string{"a"}; lib.Each(4, func(i int) { copy(s.View().Tags, src); println(i) })`, "SAFE004"},
		{`src := []string{"a"}; lib.Each(4, func(i int) { fill(s.View(), src); println(i) })`, "SAFE004"},
		{`lib.Each(4, func(i int) { clear(s.View().Tags); println(i) })`, "SAFE004"},

		// A panic in all goroutines but one, under a recover in the function, in the helper, or in one that this calls.
		{`xs := []int{1}; lib.Each(4, func(i int) { defer func() { _ = recover() }(); x := xs[i]; s.View().Labels["a"] = x })`, ""},
		{`xs := []int{1}; lib.Safe(4, func(i int) { x := xs[i]; s.View().Labels["a"] = x })`, ""},
		{`xs := []int{1}; lib.Safe2(4, func(i int) { x := xs[i]; s.View().Labels["a"] = x })`, ""},
		{`xs := []int{1}; lib.Safe3(4, func(i int) { x := xs[i]; s.View().Labels["a"] = x })`, ""},
		{`ns := []*node{{}, nil, nil, nil}; lib.Each(4, func(i int) { n := ns[i]; defer func() { _ = recover() }(); s.View().Labels["a"] = n.id })`, ""},
		{`lib.Safe(4, func(i int) { var n *node; if i == 0 { n = &node{} }; n.id++; ` + w + ` })`, ""},
		{`lib.Safe(4, func(i int) { var a any = "x"; if i == 0 { a = 1 }; s.View().Labels["a"] = a.(int) })`, ""},
		{`lib.Safe(2, func(i int) { s.View().Labels["a"] = 1 / i })`, ""},
		{`lib.Safe(4, func(i int) { var m map[int]int; if i == 0 { m = map[int]int{} }; m[i] = 1; ` + w + ` })`, ""},
		{`lib.Safe(4, func(i int) { var k any = i; if i > 0 { k = []int{} }; m := map[any]int{}; m[k] = 1; ` + w + ` })`, ""},
		{`lib.Safe(4, func(i int) { x := []int{1}[i:1]; s.View().Labels["a"] = len(x) + cap(x[:0]) })`, missed},
		{`lib.Safe(4, func(i int) { fillAt(s.View(), i) })`, ""},
		{`lib.Safe(4, func(i int) { strict(i); ` + w + ` })`, ""},
		{`lib.Safe(4, func(i int) { x := strings.Repeat("x", 1-i); ` + w + `; println(x) })`, missed},
		{`lib.Safe(4, func(i int) { fillN(s.View(), i) })`, missed},
		{`lib.Each(4, func(i int) { safeOne(i); ` + w + ` })`, missed},
		{`lib.Safe(4, func(i int) { ` + w + ` })`, "SAFE004"},
		{`lib.Safe(4, func(i int) { v := s.View(); v.Tags[0] = strconv.Itoa(i); v.Labels["a"] = i * 2 })`, "SAFE004"},
		{`lib.Safe3(4, func(i int) { ` + w + ` })`, "SAFE004"},
		{`xs := []int{1, 2, 3, 4}; lib.Each(4, func(i int) { x := xs[i]; s.View().Labels["a"] = x })`, "SAFE004"},
		{`lib.Each(4, func(i int) { fillN(s.View(), i) })`, "SAFE004"},
	} {
		if c.want != "" {
			c.want = fmt.Sprintf(" // want %q", c.want)
		}
		fmt.Fprintf(&uses, "func f%d() { s := lib.New(); %s }%s\n", i, c.body, c.want)
	}
	runFiles(t, map[string]string{
		"lib/lib.go":  filledRunLib,
		"lib/more.go": lib,
		"a/a.go":      "package a\n\nimport (\n\t\"lib\"\n\t\"strconv\"\n\t\"strings\"\n\t\"time\"\n)\n" + decls + uses.String(),
	}, "a")
}

// TestHeldAnswersInLoops: 24 tests in a row that move a pointer, or cut a list. Where it points to was looked for on every way
// through them. In a loop the answer for a value depends on where the question came from.
func TestHeldAnswersInLoops(t *testing.T) {
	const lib = `package lib

func (s *S) Never() *View { v := &View{}; func() { v.Labels, v.Items = s.labels, s.items }(); return v }
`
	var uses strings.Builder
	for i, c := range []struct{ start, end, move, body, want string }{
		{"", "", "it = it.next", `it.n++; v.Labels["a"] = i`, "SAFE004"},
		{"for range 3 {", "}", "it = it.next", `it.n++; v.Labels["a"] = i`, "SAFE004"},
		{"for it.n < 1 {", "it.n++ }", "it = it.next", `v.Labels["a"] = i`, "SAFE004"},
		{"for range 3 { for range 2 {", "} }", "xs = xs[min(1, len(xs)):]", `v.Labels["a"] = len(xs)`, "SAFE004"},
		{"", "", "xs = xs[min(1, len(xs)):]", `if len(xs) > 0 { xs[0].N = i }`, ""},
		{"for range 3 {", "}", "xs = xs[min(1, len(xs)):]", `if len(xs) > 0 { xs[0].N = i }`, ""},
		// Labels may be another map in each. It is the same in some of them.
		{"", "", "w = &own", `w.Labels = map[string]int{}; v.Labels["a"] = i`, missed},
		{"for range 3 {", "}", "w = &own", `w.Labels = map[string]int{}; v.Labels["a"] = i`, missed},
		{"for range 3 {", "}", "w, u = u, w", `w.Labels = map[string]int{}; v.Labels["a"] = i`, missed},
	} {
		if c.want != "" {
			c.want = fmt.Sprintf(" // want %q", c.want)
		}
		fmt.Fprintf(&uses, "func f%d() {\n\ts := lib.New()\n\tlib.Each(4, func(i int) {%s\n\t\tvar own lib.View\n\t\tv := s.Never()\n\t\tit, xs, w, u := ring(), v.Items, v, &own\n\t\t_, _, _, _ = it, xs, w, u\n\t\t%s\n", i, c.want, c.start)
		for k := range 24 {
			fmt.Fprintf(&uses, "\t\tif i > %d { %s }\n", k, c.move)
		}
		fmt.Fprintf(&uses, "\t\t%s\n\t\t%s\n\t})\n}\n", c.end, c.body)
	}
	runFiles(t, map[string]string{
		"lib/lib.go":  filledRunLib,
		"lib/more.go": lib,
		"a/a.go":      "package a\n\nimport \"lib\"\n\ntype node struct{ next *node; n int }\n\nfunc ring() *node { n := &node{}; n.next = n; return n }\n\n" + uses.String(),
	}, "a")
}

// TestHeldAnswersInNestedLoops: in loops in each other the answers for a list were not used again, so with 18 of them the
// search was given up, and a race was not reported that was before.
func TestHeldAnswersInNestedLoops(t *testing.T) {
	const n = 60
	each := func(f func(k int) string) string { // for each k of n
		var b strings.Builder
		for k := range n {
			b.WriteString(f(k) + "\n")
		}
		return b.String()
	}
	list := func(k int) string { return fmt.Sprintf("xs%d", k%n) }
	lists := each(func(k int) string { return fmt.Sprintf("%s := v.Items[%d:]; _ = %[1]s", list(k), k%2) })
	ends := func(end string) string { return strings.Repeat(end+"\n", n) }
	var uses strings.Builder
	for i, body := range []string{
		"xs := v.Items\n" + each(func(k int) string { return fmt.Sprintf("for len(xs) > %d { if i > %[1]d { xs = xs[1:] }", k) }) +
			"xs = xs[1:]\n" + ends("if i > 3 { n++ } }") + "xs[1:][0] = nil",
		// A test for nil on the way: it may be known not to be nil there.
		"xs, w := v.Items, v\n" + each(func(k int) string { return fmt.Sprintf("for w != nil { if i > %d { xs = w.Items }", k) }) +
			"xs = xs[1:]\n" + ends("if xs == nil { w = v } }") + "xs[1:][0] = nil",
		lists + each(func(k int) string {
			return fmt.Sprintf("for len(%s) > 2 { if i > %d { %[1]s, %[3]s = %[3]s, %[1]s }", list(k), k, list(k+1))
		}) + "xs0 = xs3[1:]\n" + ends("}") + "xs0[1:][0] = nil",
		lists + each(func(k int) string {
			return fmt.Sprintf("if n > %d { for n < 9 { n++; %s = %s[1:]; if n > 3 { %s = %[2]s }", k, list(k), list(k+1), list(k+2))
		}) + ends("} }") + "xs0[1:][0] = nil",
		lists + "for n < 9 { n++; switch n {\n" + each(func(k int) string {
			return fmt.Sprintf("case %d: %s, %s = %s, %s", k, list(k), list(3*k+1), list(k+1), list(5*k+2))
		}) + "} }\nxs0[1:][0] = nil",
	} {
		fmt.Fprintf(&uses, "func f%d() {\n\ts := lib.New()\n\tlib.Run(4, func() { // want \"SAFE004\"\n\t\tv, i, n := s.View(), 1, 0\n\t\t_, _ = i, n\n%s\n\t})\n}\n", i, body)
	}
	runFiles(t, map[string]string{
		"lib/lib.go": filledRunLib,
		"a/a.go":     "package a\n\nimport \"lib\"\n\n" + uses.String(),
	}, "a")
}
