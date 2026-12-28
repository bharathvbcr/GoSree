package ownership_test

import (
	"fmt"
	"testing"
)

// onceUse is a server whose fields are set up in a sync.Once by do, and used after it by later.
type onceUse struct{ fields, do, later string }

const onceTypes = `package p

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testmod/lib"
)

var (
	_ = bytes.TrimSpace
	_ = json.Marshal
	_ = fmt.Sprint
	_ = io.Discard
	_ = lib.New
	_ = slog.Info
	_ url.URL
	_ = reflect.ValueOf
	_ = slices.Clip[[]int]
	_ = strings.Join
)

type sub struct{ n int }

func (x *sub) inc() { x.n++ } // EITHER

type conf struct {
	n, N, k int
	sub     sub
	ar      [3]int
	ys      []int
	next    *conf
}

type writes struct{ n int }

func (x *writes) String() string { x.n++; return "" }

type reads struct{ n int }

func (x *reads) String() string { return fmt.Sprint(x.n) }

type marshals struct{ n int }

func (x *marshals) MarshalJSON() ([]byte, error) { x.n++; return []byte("1"), nil }

type holds struct{ W *writes }
type keeps struct{ w *writes }

func bump(p *int)          { *p++ } // EITHER
func get(p *int) int       { return *p }
func setN(v reflect.Value) { v.FieldByName("N").SetInt(4) } // EITHER
func sum(xs []int) (n int) {
	for _, x := range xs {
		n += x
	}
	return n
}

var mux = http.NewServeMux()
`

const onceLib = `package lib

import "strings"

type Client struct{ base *string }

type Req struct {
	c    *Client
	Path string
	vals map[string]string
}

func New(base string) *Client { return &Client{base: &base} }

func (c *Client) Req() *Req    { return &Req{c: c, vals: map[string]string{}} }
func (q *Req) Set(k, v string) { q.vals[k] = v }
func (q *Req) Send() string    { return strings.Join([]string{*q.c.base, q.Path}, "/") }

type Wrapped struct {
	In *int
	K  int
}

func Wrap(p *int) *Wrapped { return &Wrapped{In: p} }
`

// checkOnce checks for each program, in a package of its own, whether the write in the Do is reported. What is done with the
// memory after the Do is not looked at, so those of missed race and have no report there: known misses. Those of reported
// race too; they are reported since the struct is used as a whole. Those of clean do not race. For those of falsely it is a
// known false report. All four are in tests/stress/FINDINGS.md. A report of the later write itself is the matter of other tests.
func checkOnce(t *testing.T, reported, missed, clean, falsely []onceUse) {
	t.Helper()
	files := map[string]string{"lib/lib.go": onceLib}
	add := func(uses []onceUse, mark string) {
		for _, u := range uses {
			files[fmt.Sprintf("p%d/p.go", len(files))] = onceTypes + fmt.Sprintf(`
type server struct { once sync.Once; mu sync.Mutex; %s }

func (s *server) serve(w http.ResponseWriter, _ *http.Request) {
	s.once.Do(func() { %s })%s
	%s // EITHER
}

func _() { mux.HandleFunc("/", new(server).serve) }
`, u.fields, u.do, mark, u.later)
		}
	}
	add(reported, " // REPORT")
	add(missed, " // a race, known miss")
	add(clean, "")
	add(falsely, " // no race: known false report // REPORT")
	checkMarkedLines(t, files, "SAFE008")
}

// After the Do, a write under a lock and a read without it: a race if both are of the same memory. The write in the Do is not
// reported either way.
func TestOnceReadBesideALockedWrite(t *testing.T) {
	const newConf = `s.c = &conf{ys: make([]int, 2), next: &conf{}}`
	checkOnce(t, nil, []onceUse{
		{"c *conf", newConf, `s.mu.Lock(); s.c.n++; s.mu.Unlock(); println(s.c.n)`},
		{"c *conf", newConf, `s.mu.Lock(); bump(&s.c.n); s.mu.Unlock(); println(s.c.n)`},
		{"c *conf", newConf, `s.mu.Lock(); s.c.n++; s.mu.Unlock(); println(get(&s.c.n))`},
		{"c *conf", newConf, `s.mu.Lock(); *s.c = conf{}; s.mu.Unlock(); println(s.c.n)`},
		{"c *conf", newConf, `s.mu.Lock(); s.c.n++; s.mu.Unlock(); x := *s.c; println(x.k)`},
		{"c *conf", newConf, `s.mu.Lock(); s.c.sub.inc(); s.mu.Unlock(); println(s.c.sub.n)`},
		{"c *conf", newConf, `s.mu.Lock(); s.c.sub.n++; s.mu.Unlock(); y := s.c.sub; println(y.n)`},
		{"p *int", `s.p = new(int)`, `s.mu.Lock(); *s.p++; s.mu.Unlock(); println(*s.p)`},
		{"p, q *int", `s.p = new(int); s.q = s.p`, `s.mu.Lock(); *s.p++; s.mu.Unlock(); println(*s.q)`},
		{"xs []int", `s.xs = make([]int, 3)`, `s.mu.Lock(); ys := s.xs[1:]; ys[0]++; s.mu.Unlock(); println(s.xs[1])`},
		{"xs []conf", `s.xs = make([]conf, 3)`, `s.mu.Lock(); s.xs[1].n++; s.mu.Unlock(); p := &s.xs[1]; println(p.n)`},
		{"xs []conf", `s.xs = make([]conf, 3)`, `s.mu.Lock(); s.xs[1] = conf{}; s.mu.Unlock(); println(s.xs[1].n)`},
		{"a, b map[string]int", `s.a = map[string]int{}; s.b = s.a`, `s.mu.Lock(); s.a["x"]++; s.mu.Unlock(); println(s.b["x"])`},
		{"m map[string]*conf", `s.m = map[string]*conf{"a": {}}`, `s.mu.Lock(); s.m["a"].n++; s.mu.Unlock(); println(s.m["a"].n)`},
		{"c *conf", newConf, `s.mu.Lock(); s.c.ar[1]++; s.mu.Unlock(); println(s.c.ar[1])`},
		{"c *conf", newConf, `s.mu.Lock(); s.c.ys[0]++; s.mu.Unlock(); println(s.c.ys[0])`},
		{"c *conf", newConf, `s.mu.Lock(); s.c.ar[1]++; s.mu.Unlock(); println(sum(s.c.ar[:]))`},
		{"xs []int", `s.xs = make([]int, 3)`, `s.mu.Lock(); s.xs[0]++; s.mu.Unlock(); for _, x := range s.xs { println(x) }`},
		{"c *conf", newConf, `s.mu.Lock(); s.c.next.n++; s.mu.Unlock(); for c := s.c; c != nil; c = c.next { println(c.n) }`},
		{"c *conf; q *int", `s.c = &conf{}; s.q = &s.c.n`, `s.mu.Lock(); *s.q++; s.mu.Unlock(); println(s.c.n)`},
		{"xs, ys []int", `t := make([]int, 4); s.xs = t[:2]; s.ys = t[1:]`, `s.mu.Lock(); s.xs[1]++; s.mu.Unlock(); println(s.ys[0])`},
	}, []onceUse{
		{"c *conf", newConf, `s.mu.Lock(); s.c.ar[1]++; s.mu.Unlock(); println(s.c.ar[2])`},
		{"c *conf", newConf, `s.mu.Lock(); s.c.ys[0]++; s.mu.Unlock(); println(s.c.ys[1])`},
		{"c *conf", newConf, `s.mu.Lock(); s.c.n++; s.mu.Unlock(); println(s.c.k)`},
		{"c *conf", newConf, `s.mu.Lock(); bump(&s.c.n); s.mu.Unlock(); println(s.c.k)`},
		{"c *conf", newConf, `s.mu.Lock(); s.c.sub.n++; s.mu.Unlock(); println(s.c.ar[0])`},
		{"a, b map[string]int", `s.a = map[string]int{}; s.b = map[string]int{}`, `s.mu.Lock(); s.a["x"]++; s.mu.Unlock(); println(s.b["x"])`},
		{"m map[string]*conf", `s.m = map[string]*conf{"a": {}}`, `s.mu.Lock(); s.m["a"].n++; s.mu.Unlock(); println(s.m["a"].k)`},
	}, nil)
}

// Reads under RLock are in order with the writes under Lock. The one of other is made after the unlock.
func TestOnceReadUnderRLock(t *testing.T) {
	checkMarkedLines(t, map[string]string{"p/p.go": `package p

import ("net/http"; "sync")

type shard struct{ mu sync.RWMutex; m map[string]int }
type server struct{ once sync.Once; ok, bad *shard }

func (s *shard) get(k string) int { s.mu.RLock(); defer s.mu.RUnlock(); return s.m[k] }
func (s *shard) add(k string)     { s.mu.Lock(); defer s.mu.Unlock(); s.m[k]++ } // REPORT

type other struct{ mu sync.RWMutex; m map[string]int }

func (s *other) get(k string) int { s.mu.RLock(); s.mu.RUnlock(); return s.m[k] }
func (s *other) add(k string)     { s.mu.Lock(); defer s.mu.Unlock(); s.m[k]++ } // REPORT

type server2 struct{ once sync.Once; o *other }

func (s *server) serve(w http.ResponseWriter, _ *http.Request) {
	s.once.Do(func() { s.ok = &shard{m: map[string]int{}} })
	s.ok.add("a"); println(s.ok.get("a"))
}
func (s *server2) serve(w http.ResponseWriter, _ *http.Request) {
	s.once.Do(func() { s.o = &other{m: map[string]int{}} }) // a race in get, known miss
	s.o.add("a"); println(s.o.get("a"))
}
func _() { http.HandleFunc("/", new(server).serve); http.HandleFunc("/2", new(server2).serve) }
`}, "SAFE008")
}

// What a function of another package returns may lead to what it was given, and be written: a known miss in the Do.
func TestOnceMemoryBehindAResult(t *testing.T) {
	checkOnce(t, nil, []onceUse{
		{"b []byte", `s.b = []byte(" ab ")`, `x := bytes.TrimSpace(s.b); x[0] = 'x'`},
		{"b []byte", `s.b = []byte(" ab ")`, `x := bytes.Fields(s.b); x[0][0] = 'x'`},
		{"xs []int", `s.xs = make([]int, 3)`, `x := slices.Clip(s.xs); x[0]++`},
		{"c *conf", `s.c = &conf{}`, `x := lib.Wrap(&s.c.n); *x.In++`},
	}, []onceUse{
		{"b []byte", `s.b = []byte(" ab ")`, `x := bytes.Fields(s.b); x[0] = nil`},
		{"c *conf", `s.c = &conf{}`, `x := lib.Wrap(&s.c.n); x.K++`},
		{"c *lib.Client", `s.c = lib.New("a")`, `q := s.c.Req(); q.Path = "/a"; q.Set("a", "b"); println(q.Send())`},
		{"u *url.URL", `s.u, _ = url.Parse("http://a/b")`, `u := s.u.JoinPath("c"); u.RawQuery = "q"; println(u.String())`},
	}, nil)
}

// Each Get of a sync.Pool gives something else, unless it was put there from elsewhere: that is a known miss.
func TestOncePool(t *testing.T) {
	const use = `b := s.p.Get().(*bytes.Buffer); b.Reset(); b.WriteString("a"); s.p.Put(b)`
	checkOnce(t, nil, []onceUse{
		{"p sync.Pool; c *conf", `s.c = &conf{}; s.p.Put(s.c)`, `if x, _ := s.p.Get().(*conf); x != nil { x.n++; println(s.c.n) }`},
	}, []onceUse{
		{"p sync.Pool", `s.p.New = func() any { return new(bytes.Buffer) }`, use},
		{"p *sync.Pool", `s.p = &sync.Pool{New: func() any { return new(bytes.Buffer) }}`, use},
	}, nil)
}

// What fmt.Sscan, reflection, and the methods that package fmt and others call do is not looked at. But a handler that gives a
// part of its receiver to a function that uses reflection counts as one that uses the whole struct, whether it writes or not.
func TestOnceWrittenByReflection(t *testing.T) {
	const newConf = `s.c = &conf{}`
	checkOnce(t, []onceUse{
		{"c *conf", newConf, `_, _ = fmt.Sscan("3", &s.c.n)`},
		{"c *conf", newConf, `_, _ = fmt.Sscanf("3", "%d", &s.c.n)`},
		{"n int", `s.n = 1`, `_, _ = fmt.Fscan(strings.NewReader("3"), &s.n)`},
		{"c *conf", newConf, `reflect.ValueOf(s.c).Elem().Field(0).SetInt(3)`},
		{"c *conf", newConf, `v := reflect.Indirect(reflect.ValueOf(s.c)); setN(v)`},
		{"n int", `s.n = 1`, `reflect.ValueOf(&s.n).Elem().SetInt(3)`},
		{"xs []int", `s.xs = make([]int, 3)`, `reflect.ValueOf(s.xs).Index(0).SetInt(3)`},
		{"m map[string]int", `s.m = map[string]int{}`, `reflect.ValueOf(s.m).SetMapIndex(reflect.ValueOf("a"), reflect.ValueOf(1))`},
		{"x *writes", `s.x = &writes{}`, `fmt.Fprintln(w, s.x)`},
		{"xs []*writes", `s.xs = []*writes{{}}`, `fmt.Fprintln(w, s.xs)`},
		{"m map[string]*writes", `s.m = map[string]*writes{"a": {}}`, `_ = fmt.Sprintf("%v", s.m)`},
		{"x holds", `s.x = holds{W: &writes{}}`, `_ = fmt.Sprintf("%+v", s.x)`},
		{"x *marshals", `s.x = &marshals{}`, `_, _ = json.Marshal(s.x)`},
	}, []onceUse{
		{"x *writes", `s.x = &writes{}`, `slog.Info("a", "b", s.x)`},
	}, []onceUse{
		{"c *conf", newConf, `var n int; _, _ = fmt.Sscan("3", &n); println(s.c.n + n)`},
	}, []onceUse{
		{"c *conf", newConf, `println(reflect.ValueOf(s.c).Elem().NumField())`},
		{"x *reads", `s.x = &reads{}`, `fmt.Fprintln(w, s.x)`},
		{"x *writes", `s.x = &writes{}`, `_ = fmt.Sprintf("%p", s.x)`},
		{"x keeps", `s.x = keeps{w: &writes{}}`, `_ = fmt.Sprintf("%+v", s.x)`}, // not exported: no method is called
	})
}

// Printing what a frozen value holds calls the String methods of the elements.
func TestPrintedElementsOfFrozen(t *testing.T) {
	checkMarkedLines(t, map[string]string{"p/p.go": `package p

import ("fmt"; "io"; "strconv"; "time")

type mark struct{ n int }

func (m *mark) String() string { return strconv.Itoa(m.n) }

type count struct{ n int }

func (m *count) String() string { m.n++; return "" }

type rule struct {
	ds []time.Duration
	ts []time.Time
	ms []*mark
	cs []*count
}

//gosree:frozen
func parse() *rule { return &rule{ds: []time.Duration{1}, ms: []*mark{{1}}, cs: []*count{{1}}} }

func a(r *rule) { fmt.Fprintln(io.Discard, r.ds) }
func b(r *rule) { fmt.Fprintln(io.Discard, r.ms, r.ms[0]) }
func c(r *rule) { fmt.Fprintln(io.Discard, r.ts) }
func d(r *rule) { fmt.Fprintln(io.Discard, r.cs) }

func _() { r := parse(); go a(r); go a(r) }
func _() { r := parse(); go b(r); go b(r) }
func _() { r := parse(); go c(r); go c(r) }
func _() { r := parse(); go d(r); go d(r) } // REPORT
`}, "SAFE00")
}

// Nothing in the program calls tickAll. What tock does races.
func TestOnceHarmInUnusedFunction(t *testing.T) {
	checkMarkedLines(t, map[string]string{"p/p.go": `package main

import ("net/http"; "sync")

type item struct{ mu sync.Mutex; n int }

func (i *item) tick()  { i.more() }
func (i *item) more()  { i.mu.Lock(); i.n++; i.mu.Unlock() }
func (i *item) tock()  { i.mu.Lock(); i.n++; i.mu.Unlock() } // EITHER

type unused struct{ once sync.Once; it *item; all list }
type called struct{ once sync.Once; it *item }

type list struct{ mu sync.Mutex; items []*item }

func (l *list) add(i *item) { l.mu.Lock(); l.items = append(l.items, i); l.mu.Unlock() } // EITHER
func (l *list) tickAll()    { l.mu.Lock(); for _, i := range l.items { i.tick() }; l.mu.Unlock() }

func (s *unused) serve(w http.ResponseWriter, _ *http.Request) {
	s.once.Do(func() { i := &item{}; s.all.add(i); s.it = i })
	println(s.it.n)
}

func (s *called) serve(w http.ResponseWriter, _ *http.Request) {
	s.once.Do(func() { s.it = &item{} }) // a race with tock, known miss
	println(s.it.n)
	s.it.tock()
}

func main() { http.HandleFunc("/", new(unused).serve); http.HandleFunc("/2", new(called).serve) }
`}, "SAFE008")
}
