package ownership_test

import (
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

// TestContextUses: context.WithValue moves the value it stores unless every use of the context is known
// to stay with this goroutine. Every function here that has a race in it is reported,
// except joined.
//
// unseen, callees and callbacks lead the context to a goroutine in some roundabout way; kept is mostly
// contexts that stay. In owned the value is shared before it is stored, or goes to another goroutine on
// some other way through the function, and in rounds the functions loop. ordinary has middlewares
// that go on using the value after the handler returned. The reports in h5, k9 and l6 are false alarms,
// as they are for any stored value.
func TestContextUses(t *testing.T) {
	t.Parallel()
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"ordinary/ordinary.go": `package ordinary // want package:"errors written by Error"

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"
)

type key struct{}
type stats struct {
	Start time.Time
	Tags  map[string]string
	Steps []string
}

func Capture(next http.Handler, out io.Writer) http.Handler { // want Capture:"ownership summary"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := &bytes.Buffer{}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), key{}, buf)))
		buf.WriteString("end")
		fmt.Fprintln(out, buf.String())
	})
}

func Stats(next http.Handler, out io.Writer) http.Handler { // want Stats:"ownership summary"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st := &stats{Start: time.Now(), Tags: map[string]string{}}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), key{}, st)))
		st.Tags["path"] = r.URL.Path
		st.Steps = append(st.Steps, "end")
		fmt.Fprintln(out, time.Since(st.Start), strings.Join(st.Steps, ","))
	})
}

func Session(next http.Handler, out io.Writer) http.Handler { // want Session:"ownership summary"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sess := map[string][]string{}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), key{}, sess)))
		delete(sess, "flash")
		var names []string
		for k, v := range sess {
			sort.Strings(v)
			names = append(names, k)
		}
		slices.Sort(names)
		fmt.Fprintln(out, len(sess), names)
	})
}

type tErr struct{ t *stats }

func (e *tErr) Error() string { e.t.Steps = nil; return "" } // want Error:"ownership summary"

func use(c context.Context) { c.Value(key{}).(*stats).Steps = nil }
func show(e error)          { _ = e.Error() }

// A known miss: an error is taken as safe to share, so what is in it is not followed.
func joined() {
	st := &stats{}
	c := context.WithValue(context.Background(), key{}, st)
	e := errors.Join(&tErr{st})
	go show(e)
	use(c)
}
`,
		"rounds/rounds.go": `package rounds

import (
	"context"
	"net/http"
)

type T struct {
	N     int
	Async bool
}
type K struct{}
type queue struct{}

func (q *queue) next() *T { return &T{} }

func use(ctx context.Context) { ctx.Value(K{}).(*T).N++ }
func work(t *T)               { t.N++ }
func try(t *T) error          { t.N++; return nil }

func t1(ctx context.Context, q *queue, ch chan *T) {
	for j := q.next(); j != nil; j = q.next() {
		if j.Async {
			ch <- j
			continue
		}
		use(context.WithValue(ctx, K{}, j))
	}
}
func t2(ctx context.Context, in, ch chan *T) {
	j, ok := <-in
	for ok {
		if j.Async {
			ch <- j
		} else {
			use(context.WithValue(ctx, K{}, j))
		}
		j, ok = <-in
	}
}
func t3(w http.ResponseWriter, r *http.Request, next http.Handler, ch chan *T) {
	b := &T{}
	for i := range 9 {
		if i%2 == 0 {
			ch <- b
		} else {
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), K{}, b)))
		}
		b = &T{}
	}
}
func t4(ctx context.Context) {
	var seg *T
	c := ctx
	for i := range 3 {
		if seg != nil {
			go work(seg)
			use(c)
		}
		seg = &T{N: i}
		c = context.WithValue(ctx, K{}, seg) // want "SAFE003"
		use(c)
	}
}
func t5(ctx context.Context, ch chan *T) {
	var prev *T
	var pc context.Context
	for i := range 3 {
		t := &T{N: i}
		c := context.WithValue(ctx, K{}, t) // want "SAFE003"
		use(c)
		if prev != nil { // want "SAFE003"
			ch <- prev // want "SAFE003"
			use(pc)
		}
		prev, pc = t, c
	}
}
func t6(ctx context.Context) {
	var seg *T
	for i := range 3 {
		if seg != nil {
			go work(seg)
			use(ctx)
		}
		seg = &T{N: i}
		ctx = context.WithValue(ctx, K{}, seg) // want "SAFE003"
		use(ctx)
	}
}
func t7(ctx context.Context, ch chan *T) {
	t := &T{}
	if err := try(t); err != nil {
		ch <- t
		return
	}
	use(context.WithValue(ctx, K{}, t))
	t.N++
}
func t8(ctx context.Context) {
	for i := range 3 {
		t := &T{N: i}
		use(context.WithValue(ctx, K{}, t))
		t.N++
		go work(&T{})
	}
}
`,
		"owned/owned.go": `package owned

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

type T struct{ N int }
type K struct{}

func use(ctx context.Context) { ctx.Value(K{}).(*T).N++ }
func work(t *T)               { t.N++ }
func newT() *T                { return &T{} }

func n1(w http.ResponseWriter, r *http.Request, next http.Handler) {
	j := &T{}
	if r.Header.Get("Async") != "" {
		go work(j)
		w.WriteHeader(202)
		return
	}
	next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), K{}, j)))
	j.N++
}
func n2(ctx context.Context, ch chan *T, c bool) {
	t := &T{}
	if c {
		ch <- t
	} else {
		use(context.WithValue(ctx, K{}, t))
	}
}
func n3(ctx context.Context, ch chan *T, k int) {
	t := newT()
	switch k {
	case 0:
		ch <- t
	default:
		use(context.WithValue(ctx, K{}, t))
		t.N++
	}
}
func n4(ctx context.Context, ch chan *T) {
	t := &T{}
	select {
	case ch <- t:
	default:
		use(context.WithValue(ctx, K{}, t))
	}
}
func n5(ctx context.Context, p *atomic.Pointer[T], c bool) {
	t := &T{}
	if c {
		p.Store(t)
		return
	}
	use(context.WithValue(ctx, K{}, t))
}
func n6(ctx context.Context, ch chan *T) {
	for i := range 9 {
		t := &T{}
		if i > 3 {
			ch <- t
			continue
		}
		use(context.WithValue(ctx, K{}, t))
		t.N++
	}
}
func n7(ctx context.Context, ch chan *T) {
	t := &T{}
	for i := range 9 {
		if i > 3 {
			ch <- t // want "SAFE003"
			continue
		}
		use(context.WithValue(ctx, K{}, t))
	}
}
func n8(ctx context.Context, c bool) {
	n := 0
	f := func() { n++ }
	if c {
		go f()
		return
	}
	ctx = context.WithValue(ctx, K{}, f)
	_ = ctx.Err()
}
func n9(ctx context.Context, ch chan *T) {
	t := &T{}
	use(context.WithValue(ctx, K{}, t))
	defer func() { ch <- t }() // want "SAFE003" "SAFE002"
}
func o1(ctx context.Context) {
	t := &T{}
	defer func() { go work(t) }() // want "SAFE002" "SAFE003"
	use(context.WithValue(ctx, K{}, t)) // want "SAFE004"
}

//gosree:iso t
func o2(ctx context.Context, ch chan *T, t *T, c bool) {
	if c {
		ch <- t
		return
	}
	use(context.WithValue(ctx, K{}, t))
}

var sink *T // want "SAFE006"

func o3(ctx context.Context) {
	t := &T{}
	c := context.WithValue(ctx, K{}, t) // want "SAFE002" "SAFE004"
	sink = t // want "SAFE003"
	use(c)
}

type hold struct{ t *T }

func o4(ctx context.Context, ch chan *hold) {
	t := &T{}
	c := context.WithValue(ctx, K{}, t)
	ch <- &hold{t} // want "SAFE003"
	use(c)
}

type S struct {
	cur atomic.Pointer[T]
	mu  sync.Mutex
	m   map[string]*T
	sm  sync.Map
	st  *T
}

func hit(ctx context.Context) {
	if st, ok := ctx.Value(K{}).(*T); ok {
		st.N++
	}
}
func (s *S) r1(ctx context.Context) { st := s.cur.Load(); hit(context.WithValue(ctx, K{}, st)) } // want "SAFE002"
func (s *S) r2(w http.ResponseWriter, r *http.Request, next http.Handler) {
	s.mu.Lock()
	st := s.m["a"]
	s.mu.Unlock()
	next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), K{}, st))) // want "SAFE002"
}
func (s *S) r3(ctx context.Context) { v, _ := s.sm.Load("a"); hit(context.WithValue(ctx, K{}, v)) } // want "SAFE002"
func r4(mux *http.ServeMux) {
	st := &T{}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		hit(context.WithValue(r.Context(), K{}, st)) // want "SAFE002"
	})
}
func r5(next http.Handler) http.Handler {
	st := &T{}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), K{}, st))) // want "SAFE002"
	})
}
func (s *S) r6(w http.ResponseWriter, r *http.Request, next http.Handler) {
	next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), K{}, s.st))) // want "SAFE002"
}
func bad(w http.ResponseWriter, r *http.Request) { go hit(r.Context()) } // want "SAFE002"

var routes = map[string]http.HandlerFunc{"a": bad}
var root http.Handler = http.HandlerFunc(bad) // want "SAFE006"

func q1(w http.ResponseWriter, r *http.Request) {
	t := &T{}
	routes[r.URL.Path](w, r.WithContext(context.WithValue(r.Context(), K{}, t)))
	t.N++ // want "SAFE003"
}
func q2(w http.ResponseWriter, r *http.Request) {
	t := &T{}
	root.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), K{}, t)))
	t.N++ // want "SAFE003"
}
func q3(next http.Handler) http.Handler {
	h := http.TimeoutHandler(next, time.Second, "")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t := &T{}
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), K{}, t)))
		t.N++ // want "SAFE003"
	})
}

type mw struct{ next http.Handler }

func (m *mw) ServeHTTP(w http.ResponseWriter, r *http.Request) { // want ServeHTTP:"ownership summary"
	t := &T{}
	m.next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), K{}, t)))
	t.N++
}
`,
		"unseen/unseen.go": `package unseen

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
	mk := func() context.Context { return context.WithValue(bg, K{}, t) }
	go use(mk())
	t.N = 1 // want "SAFE003"
}
func a3b() {
	t := &T{}
	var ctx context.Context
	set := func(c context.Context) { ctx = c }
	set(context.WithValue(bg, K{}, t))
	go use(ctx)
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
		return context.WithValue(c, K{}, t) // want "SAFE002"
	}
	return rec(c, t, n-1) // want "SAFE002"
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
	func() { ch <- context.WithValue(bg, K{}, t) }()
	t.N = 1 // want "SAFE003"
}
func a6f() { t := &T{}; c := context.WithValue(bg, K{}, t); f := func() { go use(c) }; f(); t.N = 1 } // want "SAFE003"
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
`,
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
	t.N = 2 // want "SAFE003"
	return err
}

type iface interface{ start(context.Context) }
type impl struct{}

func (*impl) start(c context.Context) { go use(c) } // want "SAFE002"

var global iface = &impl{} // want "SAFE006"

func h6()        { t := &T{}; global.start(context.WithValue(bg, K{}, t)); t.N = 1 } // want "SAFE003"
func mkI() iface { return &impl{} }
func h7()        { t := &T{}; mkI().start(context.WithValue(bg, K{}, t)); t.N = 1 } // want "SAFE003"
func h8(i iface) { t := &T{}; i.start(context.WithValue(bg, K{}, t)); t.N = 1 } // want "SAFE003"
`,
		"kept/kept.go": `package kept

import (
	"context"
	"fmt"
	"net/http"
	"time"
)

type T struct {
	N int
	c context.Context
	f func()
	p *int
}
type K struct{}

var bg = context.Background()
var sink any // want "SAFE006"

func use(c context.Context) { c.Value(K{}).(*T).N++ }
func k1()                   { t := &T{}; c := context.WithValue(bg, K{}, t); use(c); go func() { t.N++ }(); use(c) } // want "SAFE003"
func k2(ch chan *T)         { t := &T{}; c := context.WithValue(bg, K{}, t); use(c); ch <- t; use(c) } // want "SAFE003"
func k3() {
	t := &T{}
	c := context.WithValue(bg, K{}, t)
	use(c)
	t.N++
	use(c)
	t.N++
}
func k4(ch chan *T) { t := &T{}; c := context.WithValue(bg, K{}, t); use(c); t.N++; ch <- t } // want "SAFE003"
func k5() {
	n := 0
	t := &T{p: &n}
	c := context.WithValue(bg, K{}, t)
	q := c.Value(K{}).(*T).p
	go func() { *q = 1 }() // want "SAFE002"
	n = 2 // want "SAFE003"
}
func k6() {
	n := 0
	f := func() { go func() { n++ }() } // want "SAFE002"
	c := context.WithValue(bg, K{}, f) // want "SAFE004"
	c.Value(K{}).(func())()
	n = 2 // want "SAFE003"
}
func k7() {
	n := 0
	t := &T{f: func() { go func() { n++ }() }} // want "SAFE002"
	c := context.WithValue(bg, K{}, t) // want "SAFE004"
	c.Value(K{}).(*T).f()
	n = 2 // want "SAFE003"
}
func k8() { t := &T{}; c := context.WithValue(bg, K{}, t); t.c = c; go use(t.c); t.N = 1 } // want "SAFE003" "SAFE003"
func k9() { t := &T{}; c := context.WithValue(bg, K{}, t); fmt.Sprint(c); t.N = 1 } // want "SAFE003"
func l1() { t := &T{}; c := context.WithValue(bg, K{}, t); sink = c.Value(K{}); t.N = 1 } // want "SAFE003"
func l2() {
	t := &T{}
	c := context.WithValue(bg, K{}, t)
	c2, cancel := context.WithTimeout(c, time.Second)
	defer cancel()
	use(c2)
	t.N = 1
}
func read(c context.Context) any { return c.Value(K{}) }
func l3() {
	t := &T{}
	c := context.WithValue(bg, K{}, t)
	go func(x any) { x.(*T).N++ }(read(c)) // want "SAFE002"
	t.N = 1 // want "SAFE003"
}
func l4(w http.ResponseWriter, r *http.Request, next http.Handler) {
	t := &T{}
	r2 := r.WithContext(context.WithValue(r.Context(), K{}, t))
	next.ServeHTTP(w, r2)
	go use(r2.Context()) // want "SAFE002" "SAFE004"
	t.N = 1 // want "SAFE003"
}
func l5(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
	t := &T{}
	*r = *r.WithContext(context.WithValue(r.Context(), K{}, t))
	next(w, r)
	t.N = 1 // want "SAFE003"
}
func put(c context.Context, t *T) { d := context.WithValue(c, K{}, t); use(d) } // want "SAFE002"
func l6()                         { t := &T{}; put(bg, t); t.N = 1 } // want "SAFE003"
func l7()                         { t := &T{}; go put(bg, t); t.N = 1 } // want "SAFE002" "SAFE004" "SAFE003"
func l8() {
	t := &T{}
	for range 3 {
		use(context.WithValue(bg, K{}, t))
	}
	t.N = 1
}
func l9() { t := &T{}; c := context.WithValue(bg, K{}, t); defer use(c); t.N = 1 }
func m1() { t := &T{}; c := context.WithValue(bg, K{}, t); defer func() { go use(c) }(); t.N = 1 } // want "SAFE002" "SAFE003"
func m2() { t := &T{}; c := context.WithValue(bg, K{}, t); func() { c = bg; use(c) }(); t.N = 1 }
func m3() {
	t := &T{}
	var c context.Context
	f := func() { go use(c) }
	c = context.WithValue(bg, K{}, t)
	f()
	t.N = 1 // want "SAFE003"
}
func m4(p **context.Context) { t := &T{}; c := context.WithValue(bg, K{}, t); *p = &c; t.N = 1 } // want "SAFE003"
func m5() {
	t := &T{}
	c := context.WithValue(bg, K{}, t)
	a := [1]context.Context{c}
	b := a
	go func() { use(b[0]) }()
	t.N = 1 // want "SAFE003"
}
func m6() {
	t := &T{}
	defer func() { go recover().(context.Context).Done(); t.N = 1 }() // want "SAFE002" "SAFE003"
	panic(context.WithValue(bg, K{}, t))
}
func m7() {
	t := &T{}
	var c context.Context
	func() { c = context.WithValue(bg, K{}, t) }()
	go use(c)
	t.N = 1 // want "SAFE003"
}
func m8() {
	t := &T{}
	h := struct {
		T *T
		c context.Context
	}{t, nil}
	h.c = context.WithValue(bg, K{}, h.T) // want "SAFE003"
	g := h
	go use(g.c)
	t.N = 1 // want "SAFE003"
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "unseen", "callees", "callbacks", "kept", "owned", "rounds", "ordinary")
}

func TestContextWithValueEscapeGating(t *testing.T) {
	t.Parallel()
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"ctxescape/ctxescape.go": `package ctxescape

import (
	"context"
	"net/http"
	"net/netip"
	"sync"
	"sync/atomic"
)

type ctxKey struct{ name string }

var (
	URLFormatCtxKey = &ctxKey{name: "URLFormat"}
	LogEntryCtxKey  = &ctxKey{name: "LogEntry"}
	ClientIPCtxKey  = &ctxKey{name: "ClientIP"}
)

type ReqState struct {
	Count int
}

type LogEntry interface {
	Write(status int)
}

type defaultLogEntry struct {
	hits int
}

func (e *defaultLogEntry) Write(status int) { e.hits += status } // want Write:"ownership summary"

// WithLogEntry mirrors chi's middleware helper.
func WithLogEntry(r *http.Request, entry LogEntry) *http.Request { // want WithLogEntry:"ownership summary"
	r = r.WithContext(context.WithValue(r.Context(), LogEntryCtxKey, entry))
	return r
}

// Synchronous middleware storing a mutable struct pointer with a pointer key is clean.
func SyncMiddlewareMutableState(next http.Handler) http.Handler { // want SyncMiddlewareMutableState:"ownership summary"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v := &ReqState{Count: 1}
		r2 := r.WithContext(context.WithValue(r.Context(), &ctxKey{name: "state"}, v))
		v.Count++
		next.ServeHTTP(w, r2)
	})
}

// Synchronous middleware storing a string or netip.Addr with package-level sentinel pointer keys is clean.
func SyncMiddlewareSentinelKeysAndNetip(next http.Handler, format string, ip netip.Addr) http.Handler { // want SyncMiddlewareSentinelKeysAndNetip:"ownership summary"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), URLFormatCtxKey, format)
		ctx = context.WithValue(ctx, ClientIPCtxKey, ip)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// Synchronous middleware using an interprocedural WithLogEntry wrapper is clean.
func SyncMiddlewareWithLogEntry(next http.Handler) http.Handler { // want SyncMiddlewareWithLogEntry:"ownership summary"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entry := &defaultLogEntry{}
		r2 := WithLogEntry(r, entry)
		next.ServeHTTP(w, r2)
		entry.Write(200)
	})
}

// Shareable values (including netip.Addr) carried across a goroutine via context.WithValue are clean.
func ConcurrentShareableNetipAndSentinelKey(ip netip.Addr) { // want ConcurrentShareableNetipAndSentinelKey:"ownership summary"
	ctx := context.WithValue(context.Background(), ClientIPCtxKey, ip)
	ctx = context.WithValue(ctx, URLFormatCtxKey, "json")
	go func() {
		<-ctx.Done()
	}()
}

// Concurrent goroutine capturing ctx from context.WithValue reports SAFE003 on post-spawn mutation.
func ConcurrentContextRace() { // want ConcurrentContextRace:"ownership summary"
	v := &ReqState{Count: 1}
	ctx := context.WithValue(context.Background(), &ctxKey{name: "state"}, v)
	go func() {
		ctx.Value(&ctxKey{name: "state"}).(*ReqState).Count++
	}()
	v.Count = 2 // want "SAFE003"
}

// Concurrent goroutine capturing r.WithContext(ctx) reports SAFE003 on post-spawn mutation.
func ConcurrentRequestWithContextRace() { // want ConcurrentRequestWithContextRace:"ownership summary"
	r := &http.Request{}
	v := &ReqState{Count: 1}
	ctx := context.WithValue(context.Background(), &ctxKey{name: "state"}, v)
	r2 := r.WithContext(ctx)
	go func() {
		r2.Context().Value(&ctxKey{name: "state"}).(*ReqState).Count++
	}()
	v.Count = 2 // want "SAFE003"
}

// Interprocedural WithLogEntry wrapper still reports SAFE003 if the returned request crosses a goroutine.
func ConcurrentWithLogEntryRace() { // want ConcurrentWithLogEntryRace:"ownership summary"
	r := &http.Request{}
	entry := &defaultLogEntry{}
	r2 := WithLogEntry(r, entry)
	go func() { // want "SAFE002" "SAFE004"
		<-r2.Context().Done()
	}()
	entry.hits++ // want "SAFE003"
}

// Chaining a shareable context.WithValue on top of a non-shareable context.WithValue preserves the alias link.
func ConcurrentChainedWithValueRace() { // want ConcurrentChainedWithValueRace:"ownership summary"
	v := &ReqState{Count: 1}
	ctx1 := context.WithValue(context.Background(), &ctxKey{name: "state"}, v)
	ctx2 := context.WithValue(ctx1, URLFormatCtxKey, "json")
	go func() {
		ctx2.Value(&ctxKey{name: "state"}).(*ReqState).Count++
	}()
	v.Count = 2 // want "SAFE003"
}

// Channel send, sync.WaitGroup.Go, sync.Map, and atomic.Value all check derived contexts.
func ConcurrentBoundariesCheckDerivedContext(ch chan context.Context, sm *sync.Map, av *atomic.Value, unowned *ReqState) { // want ConcurrentBoundariesCheckDerivedContext:"ownership summary"
	v1 := &ReqState{}
	ctx1 := context.WithValue(context.Background(), &ctxKey{name: "1"}, v1)
	ch <- ctx1
	v1.Count = 1 // want "SAFE003"

	v2 := &ReqState{}
	ctx2 := context.WithValue(context.Background(), &ctxKey{name: "2"}, v2)
	var wg sync.WaitGroup
	wg.Go(func() { _ = ctx2.Value(&ctxKey{name: "2"}) })
	v2.Count = 2 // want "SAFE003"
	wg.Wait()

	v3 := &ReqState{}
	ctx3 := context.WithValue(context.Background(), &ctxKey{name: "3"}, v3)
	sm.Store("ctx", ctx3)
	v3.Count = 3 // want "SAFE003"

	v4 := &ReqState{}
	ctx4 := context.WithValue(context.Background(), &ctxKey{name: "4"}, v4)
	av.Store(ctx4)
	v4.Count = 4 // want "SAFE003"

	ctxUnowned := context.WithValue(context.Background(), &ctxKey{name: "u"}, unowned) // want "SAFE002"
	go func() { _ = ctxUnowned.Value(&ctxKey{name: "u"}) }()

	x := 10
	b := &x //gosree:mut
	ctxBorrow := context.WithValue(context.Background(), &ctxKey{name: "b"}, b) // want "CAP003"
	go func() { _ = ctxBorrow.Value(&ctxKey{name: "b"}) }()
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "ctxescape")
}

func TestContextReturnAndConcreteServeHTTP(t *testing.T) {
	t.Parallel()
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"mw/mw.go": `package mw

import (
	"context"
	"net/http"
)

type ctxKey struct{ name string }

var (
	LogEntryCtxKey     = &ctxKey{name: "LogEntry"}
	RequestScopeCtxKey = &ctxKey{name: "RequestScope"}
)

type LogEntry interface {
	Write(status int)
}

type RequestScope struct {
	User string
}

// WithLogEntry mirrors chi/middleware/logger.go:L81-L84.
func WithLogEntry(r *http.Request, entry LogEntry) *http.Request { // want WithLogEntry:"ownership summary"
	r = r.WithContext(context.WithValue(r.Context(), LogEntryCtxKey, entry))
	return r
}

// AddRequestScope mirrors oauth2-proxy/pkg/apis/middleware/scope.go:L64-L67.
func AddRequestScope(req *http.Request, scope *RequestScope) *http.Request { // want AddRequestScope:"ownership summary"
	return req.WithContext(context.WithValue(req.Context(), RequestScopeCtxKey, scope))
}

// ChainedWithLogEntry tests multi-hop context-return propagation.
func ChainedWithLogEntry(r *http.Request, entry LogEntry) *http.Request { // want ChainedWithLogEntry:"ownership summary"
	return WithLogEntry(r, entry)
}

// WithValue mirrors chi/middleware/value.go:L12: captured val is shared across concurrent requests.
func WithValue(key, val any) func(http.Handler) http.Handler { // want WithValue:"ownership summary"
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r = r.WithContext(context.WithValue(r.Context(), key, val)) // want "SAFE002"
			next.ServeHTTP(w, r)
		})
	}
}

// LeakyWithLogEntry also spawns a goroutine with entry, so it must NOT be treated as a clean context-return helper.
func LeakyWithLogEntry(r *http.Request, entry LogEntry) *http.Request { // want LeakyWithLogEntry:"ownership summary"
	go func() { entry.Write(500) }() // want "SAFE002"
	return r.WithContext(context.WithValue(r.Context(), LogEntryCtxKey, entry)) // want "SAFE002" "SAFE003"
}
`,
		"ext/ext.go": `package ext

import "net/http"

type ConcreteHandler struct{}

func NewConcreteHandler() *ConcreteHandler { return &ConcreteHandler{} } // want NewConcreteHandler:"ownership summary"

func (h *ConcreteHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {} // want ServeHTTP:"ownership summary"
`,
		"caller/caller.go": `package caller

import (
	"context"
	"net/http"
	"time"

	"ext"
	"mw"
)

type logEntry struct {
	hits int
}

func (e *logEntry) Write(status int) { e.hits += status } // want Write:"ownership summary"

// Cross-package synchronous middleware with deferred closure mirrors chi/middleware/logger.go:L44-L59.
func RequestLoggerCrossPkg(next http.Handler) http.Handler { // want RequestLoggerCrossPkg:"ownership summary"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entry := &logEntry{}
		defer func() {
			entry.Write(200)
		}()
		next.ServeHTTP(w, mw.WithLogEntry(r, entry))
	})
}

// Cross-package chained helper is clean for synchronous callers.
func ChainedSyncCaller(next http.Handler) http.Handler { // want ChainedSyncCaller:"ownership summary"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entry := &logEntry{}
		r2 := mw.ChainedWithLogEntry(r, entry)
		next.ServeHTTP(w, r2)
		entry.Write(200)
	})
}

// Cross-package AddRequestScope helper is clean for synchronous callers.
func ScopeSyncCaller(next http.Handler) http.Handler { // want ScopeSyncCaller:"ownership summary"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scope := &mw.RequestScope{User: "alice"}
		r2 := mw.AddRequestScope(r, scope)
		next.ServeHTTP(w, r2)
		scope.User = "done"
	})
}

// Cross-package concurrent caller must still emit SAFE003 when the returned request crosses a goroutine.
func ConcurrentCrossPkgRace() { // want ConcurrentCrossPkgRace:"ownership summary"
	r := &http.Request{}
	entry := &logEntry{}
	r2 := mw.WithLogEntry(r, entry)
	go func() { // want "SAFE002" "SAFE004"
		<-r2.Context().Done()
	}()
	entry.hits++ // want "SAFE003"
}

// Deferred closure that spawns a goroutine must still emit SAFE003.
func DeferredSpawnInCheckKept(w http.ResponseWriter, r *http.Request, next http.Handler) { // want DeferredSpawnInCheckKept:"ownership summary"
	entry := &logEntry{}
	defer func() { go func() { entry.Write(200) }() }() // want "SAFE002" "SAFE003"
	next.ServeHTTP(w, mw.WithLogEntry(r, entry)) // want "SAFE004"
}

// Deferred closure that sends on a channel must still emit SAFE003.
func DeferredSendInCheckKept(w http.ResponseWriter, r *http.Request, next http.Handler, ch chan *logEntry) { // want DeferredSendInCheckKept:"ownership summary"
	entry := &logEntry{}
	next.ServeHTTP(w, mw.WithLogEntry(r, entry))
	defer func() { ch <- entry }() // want "SAFE002" "SAFE003"
}

// Leaky helper must not be treated as kept by callers.
func CallerOfLeakyHelper(w http.ResponseWriter, r *http.Request, next http.Handler) { // want CallerOfLeakyHelper:"ownership summary"
	entry := &logEntry{}
	r2 := mw.LeakyWithLogEntry(r, entry)
	next.ServeHTTP(w, r2)
	entry.hits++ // want "SAFE003"
}

// Static concrete external ServeHTTP mirrors gotify-server/api/mcp.go:L56-L57.
type MCPAPI struct {
	handler *ext.ConcreteHandler
}

type appKey struct{}

type App struct {
	Name string
}

func (a *MCPAPI) HandleOwned(w http.ResponseWriter, r *http.Request) { // want HandleOwned:"ownership summary"
	app := &App{Name: "local"}
	req := r.WithContext(context.WithValue(r.Context(), appKey{}, app))
	a.handler.ServeHTTP(w, req)
	app.Name = "after"
}

// Foreign app passed to concrete ServeHTTP emits SAFE002 but no cascading SAFE003 on single-goroutine uses.
func (a *MCPAPI) HandleForeignNoCascade(w http.ResponseWriter, r *http.Request, app *App) { // want HandleForeignNoCascade:"ownership summary"
	req := r.WithContext(context.WithValue(r.Context(), appKey{}, app)) // want "SAFE002"
	a.handler.ServeHTTP(w, req)
	app.Name = "after"
}

// Foreign-tainted kept context still flags concurrent post-store transfers.
func ForeignKeptConcurrentTransfer(w http.ResponseWriter, r *http.Request, next http.Handler, app *App, ch chan *App) { // want ForeignKeptConcurrentTransfer:"ownership summary"
	req := r.WithContext(context.WithValue(r.Context(), appKey{}, app)) // want "SAFE002"
	next.ServeHTTP(w, req)
	ch <- app // want "SAFE002" "SAFE003"
}

// Handler safety exclusions for static concrete ServeHTTP: global, slice, map, and TimeoutHandler.
var globalConcrete = ext.NewConcreteHandler()

func GlobalConcreteHandlerFails(w http.ResponseWriter, r *http.Request) { // want GlobalConcreteHandlerFails:"ownership summary"
	app := &App{Name: "g"}
	req := r.WithContext(context.WithValue(r.Context(), appKey{}, app))
	globalConcrete.ServeHTTP(w, req)
	app.Name = "after" // want "SAFE003"
}

func SliceConcreteHandlerFails(w http.ResponseWriter, r *http.Request, hs []*ext.ConcreteHandler) { // want SliceConcreteHandlerFails:"ownership summary"
	app := &App{Name: "s"}
	req := r.WithContext(context.WithValue(r.Context(), appKey{}, app))
	hs[0].ServeHTTP(w, req)
	app.Name = "after" // want "SAFE003"
}

func MapConcreteHandlerFails(w http.ResponseWriter, r *http.Request, hm map[string]*ext.ConcreteHandler) { // want MapConcreteHandlerFails:"ownership summary"
	app := &App{Name: "m"}
	req := r.WithContext(context.WithValue(r.Context(), appKey{}, app))
	hm["k"].ServeHTTP(w, req)
	app.Name = "after" // want "SAFE003"
}

func TimeoutHandlerFails(w http.ResponseWriter, r *http.Request, h http.Handler) { // want TimeoutHandlerFails:"ownership summary"
	app := &App{Name: "t"}
	req := r.WithContext(context.WithValue(r.Context(), appKey{}, app))
	http.TimeoutHandler(h, time.Second, "timeout").ServeHTTP(w, req)
	app.Name = "after" // want "SAFE003"
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "mw", "ext", "caller")
}

