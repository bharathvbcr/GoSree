package ownership_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

// TestContextCarriesValues: storing a value in a context moves nothing. Where the context crosses to
// another goroutine, by itself or in a closure, a struct or a request, made by these functions or by
// a helper, what it carries has moved; the context itself is still free to use.
//
// Two of the wanted reports are false alarms, as they are without this: join (use may keep what Value
// returned, so the join is not trusted) and fanoutHelper (a context that a helper returns is not known
// to be shareable).
func TestContextCarriesValues(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{"carried/carried.go": `package carried

import (
	"context"
	"net/http"
	"time"
)

type T struct{ N int }
type K struct{}
type K2 struct{}

func use(ctx context.Context)  { ctx.Value(K{}).(*T).N++ }
func work(ctx context.Context) { <-ctx.Done() }
func peek(ctx context.Context) error { return ctx.Err() }

func syncOK(ctx context.Context) { t := &T{}; c := context.WithValue(ctx, K{}, t); t.N = 1; use(c); t.N = 2 } 
func param(ctx context.Context)  { go work(ctx); _ = ctx.Err() }                                             // want "SAFE002" "SAFE003"
func goUse() { t := &T{}; c := context.WithValue(context.Background(), K{}, t); go use(c); t.N = 1 } // want "SAFE003"
func cancelled() { t := &T{}; c, cancel := context.WithCancel(context.WithValue(context.Background(), K{}, t)); defer cancel(); go use(c); t.N = 1 } // want "SAFE003"
func timeout() { t := &T{}; c, cancel := context.WithTimeout(context.WithValue(context.Background(), K{}, t), time.Second); defer cancel(); go func() { use(c) }(); t.N = 1 } // want "SAFE003"
func without() { t := &T{}; c := context.WithoutCancel(context.WithValue(context.Background(), K{}, t)); go use(c); t.N = 1 } // want "SAFE003"
func fanout() { ctx := context.WithValue(context.Background(), K{}, &T{N: 1}); go work(ctx); <-ctx.Done() } 
func fanout2() { ctx := context.WithValue(context.Background(), K{}, &T{N: 1}); go work(ctx); go work(ctx); _ = peek(ctx) } 
func fanout3(p context.Context) { ctx, cancel := context.WithCancel(context.WithValue(p, K{}, &T{N: 1})); go work(ctx); cancel(); <-ctx.Done() } 
func shareable(p context.Context) { ctx := context.WithValue(p, K{}, "x"); go work(ctx); <-ctx.Done() } 
func loop(n int) { ctx := context.Background(); for i := 0; i < n; i++ { ctx = context.WithValue(ctx, K{}, i) }; go work(ctx); <-ctx.Done() } 
func loopRace(n int) { t := &T{}; ctx := context.Background(); for i := 0; i < n; i++ { ctx = context.WithValue(ctx, K{}, t) }; go use(ctx); t.N = 1 } // want "SAFE003"
func chain() { t := &T{}; c := context.WithValue(context.Background(), K{}, t); c = context.WithValue(c, K2{}, "j"); go use(c); t.N = 1 } // want "SAFE003"
func with(ctx context.Context, t *T) context.Context { return context.WithValue(ctx, K{}, t) }
func helper() { t := &T{}; c := with(context.Background(), t); go use(c); t.N = 1 } // want "SAFE003"
func helperOK() { t := &T{}; c := with(context.Background(), t); use(c); t.N = 1 } 
func start(ctx context.Context) { go use(ctx) } // want "SAFE002"
func viaCallee() { t := &T{}; start(context.WithValue(context.Background(), K{}, t)); t.N = 1 } // want "SAFE003"
func send(ch chan context.Context) { t := &T{}; ch <- context.WithValue(context.Background(), K{}, t); t.N = 1 } // want "SAFE003"
func readBack() { t := &T{}; c := context.WithValue(context.Background(), K{}, t); go use(c); c.Value(K{}).(*T).N = 1 } // a known miss: what Value returns is not joined to t
func moved(ch chan *T) { t := &T{}; c := context.WithValue(context.Background(), K{}, t); ch <- t; use(c) } // want "SAFE003"
func unowned(t *T) { c := context.WithValue(context.Background(), K{}, t); go use(c) } // want "SAFE002"
func overwritten(ctx context.Context) { t := &T{}; ctx = context.WithValue(ctx, K{}, t); go func() { use(ctx) }(); t.N = 1 } // want "SAFE003"
func overwritten2(ch chan *T) { t := &T{}; ch <- t; t.N = 3; t = &T{}; func() { t.N++ }() } // want "SAFE003"
func req() { r := &http.Request{}; t := &T{}; r2 := r.WithContext(context.WithValue(r.Context(), K{}, t)); go func() { use(r2.Context()) }(); t.N = 1 } // want "SAFE003"
func mw(next http.Handler) http.Handler { return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t := &T{}; r2 := r.WithContext(context.WithValue(r.Context(), K{}, t)); next.ServeHTTP(w, r2); t.N++ }) } 
func phi(b bool) { t := &T{}; c := context.Background(); if b { c = context.WithValue(c, K{}, t) }; go use(c); t.N = 1 } // want "SAFE003"
type holder struct{ ctx context.Context }
func field() { t := &T{}; h := &holder{ctx: context.WithValue(context.Background(), K{}, t)}; go func() { use(h.ctx) }(); t.N = 1 } // want "SAFE003"
func before() { t := &T{}; t.N = 1; c := context.WithValue(context.Background(), K{}, t); go use(c) } 
func join() { t := &T{}; c := context.WithValue(context.Background(), K{}, t); d := make(chan struct{}); go func() { use(c); close(d) }(); <-d; t.N = 1 } // want "SAFE003"
func fn(n int) context.Context { ctx := context.Background(); for i := 0; i < n; i++ { ctx = with(ctx, &T{}) }; return ctx }
func fanoutHelper() { c := with(context.Background(), &T{}); go work(c); <-c.Done() } // want "SAFE003"
func ctxHelper(ctx context.Context) context.Context { return context.WithValue(ctx, K2{}, "id") }
func chainHelper() { t := &T{}; c := ctxHelper(context.WithValue(context.Background(), K{}, t)); go use(c); t.N = 1 } // want "SAFE003"
func cancelHelper() { t := &T{}; c, cancel := context.WithCancel(with(context.Background(), t)); defer cancel(); go use(c); t.N = 1 } // want "SAFE003"
func helperParent(p context.Context) { c := with(p, &T{}); go work(c) } 
func retained(p context.Context, f func(context.Context)) { c := context.WithValue(p, K{}, &T{}); f(c); go work(c) } 
func spawnT(t *T) { go use(context.WithValue(context.Background(), K{}, t)) } // want "SAFE002"
func viaSpawnT() { t := &T{}; spawnT(t); t.N = 1 } // want "SAFE003"
func timer() { t := &T{}; c := context.WithValue(context.Background(), K{}, t); time.AfterFunc(1, func() { use(c) }); t.N = 1 } // want "SAFE003"
func joinPlain() { t := &T{}; d := make(chan struct{}); go func() { t.N++; close(d) }(); <-d; t.N = 1 } 
func joinDone() { t := &T{}; c := context.WithValue(context.Background(), K{}, t); d := make(chan struct{}); go func() { <-c.Done(); close(d) }(); <-d; t.N = 1 } 
func reqOK(r *http.Request) { t := &T{}; r2 := r.WithContext(context.WithValue(r.Context(), K{}, t)); http.DefaultClient.Do(r2); t.N = 1 } 
type srv struct { ctx context.Context; n int }
func (s *srv) run() { use(s.ctx) }
func newSrv() { t := &T{}; s := &srv{}; s.ctx = context.WithValue(context.Background(), K{}, t); go s.run(); t.N = 1 } // want "SAFE003"
func multi(p context.Context, a, b *T) { c := context.WithValue(context.WithValue(p, K{}, &T{}), K2{}, &T{}); for i := 0; i < 3; i++ { go work(c) }; work(c) } 
func selfNest(n int) { c := context.Background(); for i := 0; i < n; i++ { c = context.WithValue(c, K{}, c) }; go work(c) } 
func borrowGo() {
	x := T{}
	b := &x //gosree:mut
	c := context.WithValue(context.Background(), K{}, b); go use(c) } // want "CAP003"
func borrowCl() {
	x := T{}
	b := &x //gosree:mut
	c := context.WithValue(context.Background(), K{}, b); go func() { use(c) }() } // want "CAP003"
func borrowSync() {
	x := T{}
	b := &x //gosree:mut
	c := context.WithValue(context.Background(), K{}, b); use(c) } 
func borrowCancel() {
	x := T{}
	b := &x //gosree:mut
	c, f := context.WithCancel(context.WithValue(context.Background(), K{}, b)); defer f(); go func() { use(c) }() } // a known miss
`})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "carried")
}

// TestContextLostToTheWalkMovesAtTheStore: where some use of a context is not accounted for, the value
// in it moves where context.WithValue stores it. In each function but a2 the goroutine races with the
// write to t.N.
func TestContextLostToTheWalkMovesAtTheStore(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{"unseen/unseen.go": `package unseen

import (
	"context"
	"net/http"
)

type T struct{ N int }
type K struct{}

var bg = context.Background()

func use(c context.Context) { c.Value(K{}).(*T).N++ }

func start(ctx context.Context) {
	c, cancel := context.WithCancel(ctx)
	go func() { defer cancel(); use(c) }()
}
func a1()                             { t := &T{}; start(context.WithValue(bg, K{}, t)); t.N = 1 } // want "SAFE003"
func startDirect(ctx context.Context) { go use(ctx) } // want "SAFE002"
func a1b()                            { t := &T{}; startDirect(context.WithValue(bg, K{}, t)); t.N = 1 } // want "SAFE003"

//gosree:iso s
func withSession(p context.Context, s *T) (context.Context, context.CancelFunc) {
	return context.WithCancel(context.WithValue(p, K{}, s))
}
func work(c context.Context) { use(c) }
func a2(p context.Context) {
	ctx, cancel := withSession(bg, &T{})
	defer cancel()
	go work(ctx)
}

func a3() {
	t := &T{}
	mk := func() context.Context { return context.WithValue(bg, K{}, t) } // want "SAFE002"
	go use(mk())
	t.N = 1 // want "SAFE003"
}
func a3b() {
	t := &T{}
	var ctx context.Context
	set := func(c context.Context) { ctx = c }
	set(context.WithValue(bg, K{}, t))
	go use(ctx) // want "SAFE004"
	t.N = 1 // want "SAFE003"
}
func a4() {
	t := &T{}
	var cs []context.Context
	cs = append(cs, context.WithValue(bg, K{}, t))
	go func() { use(cs[0]) }()
	t.N = 1 // want "SAFE003"
}
func a4b() {
	t := &T{}
	cs := make([]context.Context, 1)
	copy(cs, []context.Context{context.WithValue(bg, K{}, t)})
	go func() { use(cs[0]) }()
	t.N = 1 // want "SAFE003"
}
func a4c() {
	t := &T{}
	m := map[int]context.Context{0: context.WithValue(bg, K{}, t)}
	for _, c := range m {
		go use(c) // want "SAFE003"
	}
	t.N = 1 // want "SAFE003"
}
func rec(c context.Context, t *T, n int) context.Context {
	if n == 0 {
		return context.WithValue(c, K{}, t)
	}
	return rec(c, t, n-1)
}
func a4d() { t := &T{}; go use(rec(bg, t, 3)); t.N = 1 } // want "SAFE003"

type task struct{ ctx context.Context }

func spawnTask(x *task)        { go func() { use(x.ctx) }() } // want "SAFE002"
func a5()                      { t := &T{}; spawnTask(&task{context.WithValue(bg, K{}, t)}); t.N = 1 } // want "SAFE003"
func spawnReq(r *http.Request) { go func() { use(r.Context()) }() } // want "SAFE002"
func a5b() {
	t := &T{}
	r := &http.Request{}
	spawnReq(r.WithContext(context.WithValue(bg, K{}, t)))
	t.N = 1 // want "SAFE003"
}
func spawnAny(x any) { go func() { use(x.(context.Context)) }() } // want "SAFE002"
func a5c()           { t := &T{}; spawnAny(context.WithValue(bg, K{}, t)); t.N = 1 } // want "SAFE003"

func keep(p context.Context, t *T) { startDirect(context.WithValue(p, K{}, t)) } // want "SAFE002"
func a6()                          { t := &T{}; keep(bg, t); t.N = 1 } // want "SAFE003"
func a6b()                         { t := &T{}; f := keep; f(bg, t); t.N = 1 } // want "SAFE003"
var reg = map[string]context.Context{} // want "SAFE006"

func put(t *T) { reg["a"] = context.WithValue(bg, K{}, t) } // want "SAFE002"
func a6c()     { t := &T{}; put(t); t.N = 1 } // want "SAFE003"
type holder struct{ c context.Context }

func mk(t *T) *holder { return &holder{context.WithValue(bg, K{}, t)} } // want "SAFE002"
func a6d()            { t := &T{}; h := mk(t); go func() { use(h.c) }(); t.N = 1 } // want "SAFE003"
func a6e(ch chan context.Context) {
	t := &T{}
	func() { ch <- context.WithValue(bg, K{}, t) }() // want "SAFE002"
	t.N = 1 // want "SAFE003"
}
func a6f() { t := &T{}; c := context.WithValue(bg, K{}, t); f := func() { go use(c) }; f(); t.N = 1 } // want "SAFE002" "SAFE003"
func a6g() {
	t := &T{}
	c := context.WithValue(bg, K{}, t)
	x := c.Value(K{}).(*T)
	go func() { x.N++ }() // want "SAFE002"
	t.N = 1 // want "SAFE003"
}
func a6h(ch chan *http.Request) {
	t := &T{}
	r, _ := http.NewRequestWithContext(context.WithValue(bg, K{}, t), "", "", nil)
	ch <- r // want "SAFE002"
	t.N = 1 // want "SAFE003"
}
func a6i() { t := &T{}; f := context.WithValue; go use(f(bg, K{}, t)); t.N = 1 } // want "SAFE003"
`})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "unseen")
}

// TestContextPassedToCallees: a function that the caller passed in, or a method called through an
// interface, is taken to be done with the context when it returns. One from a variable, a field or a
// map is followed, and where it cannot be, the value moves at the store.
func TestContextPassedToCallees(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"callees/callees.go": `package callees

import (
	"context"
	"net/http"
	"sync"
)

type T struct{ N int }
type K struct{}

var bg = context.Background()

func use(c context.Context) { c.Value(K{}).(*T).N++ }

type runner interface{ run(context.Context) }
type spawner struct{}

func (spawner) run(c context.Context) { go use(c) } // want "SAFE002"
func f1()                             { t := &T{}; var r runner = spawner{}; r.run(context.WithValue(bg, K{}, t)); t.N = 1 } // want "SAFE003"
func f2() {
	t := &T{}
	f := func(c context.Context) { go use(c) } // want "SAFE002"
	f(context.WithValue(bg, K{}, t))
	t.N = 1 // want "SAFE003"
}

var hook = func(c context.Context) { go use(c) } // want "SAFE002"

func f3() { t := &T{}; hook(context.WithValue(bg, K{}, t)); t.N = 1 } // want "SAFE003"
func f4() {
	t := &T{}
	c := context.WithValue(bg, K{}, t)
	defer func() { t.N = 1 }() // want "SAFE003"
	go use(c)
}
func f5() {
	t := &T{}
	c := context.WithValue(bg, K{}, t)
	context.AfterFunc(c, func() { use(c) })
	t.N = 1 // want "SAFE003"
}
func f6() {
	t := &T{}
	var wg sync.WaitGroup
	c := context.WithValue(bg, K{}, t)
	wg.Go(func() { use(c) })
	t.N = 1 // want "SAFE003"
	wg.Wait()
}
func f7() {
	t := &T{}
	p := new(context.Context)
	*p = context.WithValue(bg, K{}, t)
	go func(q *context.Context) { use(*q) }(p)
	t.N = 1 // want "SAFE003"
}
func f8(r *http.Request) {
	t := &T{}
	*r = *r.WithContext(context.WithValue(bg, K{}, t))
	go func() { use(r.Context()) }() // want "SAFE002"
	t.N = 1 // want "SAFE003"
}
func each(c context.Context, f func(context.Context)) { f(c) }
func f9() {
	t := &T{}
	each(context.WithValue(bg, K{}, t), func(c context.Context) { go use(c) }) // want "SAFE002"
	t.N = 1 // want "SAFE003"
}
func gen[C context.Context](c C) { go use(c) } // want "SAFE002"
func g1()                        { t := &T{}; gen(context.WithValue(bg, K{}, t)); t.N = 1 } // want "SAFE003"

type my struct{ context.Context }

func g2() { t := &T{}; m := my{context.WithValue(bg, K{}, t)}; go use(m); t.N = 1 } // want "SAFE003"
func g3() { t := &T{}; m := &my{context.WithValue(bg, K{}, t)}; go use(m); t.N = 1 } // want "SAFE003"
func g4(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t := &T{}
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), K{}, t)))
		t.N = 2
	})
}
func g5(sel chan context.Context) {
	t := &T{}
	select {
	case sel <- context.WithValue(bg, K{}, t):
	default:
	}
	t.N = 1 // want "SAFE003"
}
func g6() { t := &T{}; c := context.WithValue(bg, K{}, t); defer func() { go use(c) }(); t.N = 1 } // want "SAFE002" "SAFE003"
`,
		"callbacks/callbacks.go": `package callbacks

import (
	"context"
	"net/http"
)

type T struct{ N int }
type K struct{}

var bg = context.Background()

func use(c context.Context) { c.Value(K{}).(*T).N++ }

type srv struct{ run func(context.Context) }

func h1() {
	t := &T{}
	s := srv{run: func(c context.Context) { go use(c) }} // want "SAFE002"
	s.run(context.WithValue(bg, K{}, t))
	t.N = 1 // want "SAFE003"
}
func newSrv() *srv { return &srv{run: func(c context.Context) { go use(c) }} } // want "SAFE002"
func h2()          { t := &T{}; s := newSrv(); s.run(context.WithValue(bg, K{}, t)); t.N = 1 } // want "SAFE003"

var table = map[string]func(context.Context){"a": func(c context.Context) { go use(c) }} // want "SAFE002"

func h3() { t := &T{}; table["a"](context.WithValue(bg, K{}, t)); t.N = 1 } // want "SAFE003"
func h4(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t := &T{}
		next(w, r.WithContext(context.WithValue(r.Context(), K{}, t)))
		t.N = 2
	}
}
func h5(f func(context.Context) error) error {
	t := &T{}
	err := f(context.WithValue(bg, K{}, t))
	t.N = 2
	return err
}

type iface interface{ start(context.Context) }
type impl struct{}

func (*impl) start(c context.Context) { go use(c) } // want "SAFE002"

var global iface = &impl{} // want "SAFE006"

func h6()        { t := &T{}; global.start(context.WithValue(bg, K{}, t)); t.N = 1 } // want "SAFE003"
func mkI() iface { return &impl{} }
func h7()        { t := &T{}; mkI().start(context.WithValue(bg, K{}, t)); t.N = 1 } // want "SAFE003"
func h8(i iface) { t := &T{}; i.start(context.WithValue(bg, K{}, t)); t.N = 1 }
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "callees", "callbacks")
}
