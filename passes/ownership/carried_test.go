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
