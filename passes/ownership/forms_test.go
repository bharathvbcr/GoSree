package ownership_test

import (
	"os"
	"strings"
	"testing"
)

// TestFormsLockedAndOnce: whole programs for SAFE006 on elements under a lock and SAFE008 on what a sync.Once orders.
func TestFormsLockedAndOnce(t *testing.T) {
	data, err := os.ReadFile("testdata/forms_locked_and_once.txt")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, part := range strings.Split(string(data), "\n-- ")[1:] {
		name, src, _ := strings.Cut(part, " --\n")
		files[name] = src
	}
	if len(files) < 40 {
		t.Fatalf("%d files", len(files))
	}
	checkMarkedLines(t, files, "SAFE006", "SAFE008")
}

// TestOnceOnlyTheHarmedPart: a handler writes parts of what a Do stored. That races, and is only reported where the handler
// writes. The writes in the Do of the same parts are known misses, and the ones of other parts do not race.
func TestOnceOnlyTheHarmedPart(t *testing.T) {
	checkMarkedLines(t, map[string]string{"p/p.go": `package p

import (
	"net/http"
	"sync"
)

type conf struct {
	a, b int
	m, n map[string]int
}

type server struct {
	once sync.Once
	arr  [3]int
	v, w conf
	p    *conf
}

func (s *server) load() {
	s.arr[0] = 2
	s.v.a = 2
	s.v.m = map[string]int{}
	s.v.n = map[string]int{} // known miss
	s.w = conf{a: 1}         // known miss
	s.p = &conf{}            // known miss
	s.p.a = 2
	s.p.b = 2 // known miss
}

func (s *server) serve(http.ResponseWriter, *http.Request) {
	s.once.Do(s.load)
	s.arr[1] = 3   // REPORT
	s.v.b++        // REPORT
	s.v.n["x"] = 1 // REPORT
	s.w.b++        // REPORT
	s.p.b++        // REPORT
}

func register(m *http.ServeMux) { m.HandleFunc("/", (&server{}).serve) }
`}, "SAFE008")
}

// TestOnceInAnElement: that other elements of the same type are cleared or copied is no reason to report the write to this one.
func TestOnceInAnElement(t *testing.T) {
	checkMarkedLines(t, map[string]string{"p/p.go": `package p

import (
	"net/http"
	"sync"
)

type item struct {
	once sync.Once
	name string
}

type server struct{ items [2]item }

var spare = make([]item, 2)

func init() { clear(spare) }

func (s *server) serve(w http.ResponseWriter, _ *http.Request) {
	it := &s.items[1]
	it.once.Do(func() { it.name = "x" })
	w.Header().Set("name", it.name)
}

func register(m *http.ServeMux) { m.HandleFunc("/", (&server{}).serve) }
`}, "SAFE008")
}

// TestPrivateCopyInAClosure: a copy with a new map stays private when a closure uses it, or when what is given back by a
// function is also put in another value that only the caller has.
func TestPrivateCopyInAClosure(t *testing.T) {
	checkMarkedLines(t, map[string]string{"p/p.go": `package p

type Conf struct {
	Name string
	Env  map[string]string
	Tags []string
	P    *int
}

var Def = Conf{Name: "d", Env: map[string]string{}, Tags: []string{"a"}, P: new(int)}

func Read() {
	c := Def
	c.Env = map[string]string{}
	f := func() { println(c.Env["a"]) }
	c.Env["a"] = "1"
	f()
}

func Deferred() {
	c := Def
	c.Tags = append([]string(nil), c.Tags...)
	defer func() { println(len(c.Tags)) }()
	c.Tags[0] = "1"
}

func Pointer() {
	c := Def
	c.P = new(int)
	f := func() int { return *c.P }
	*c.P = 2
	println(f())
}

func Write() {
	c := Def
	c.Env = map[string]string{}
	f := func() { c.Env["b"] = "" }
	c.Env["a"] = "1"
	f()
}

type holder struct{ c *Conf }

func or(h *holder, c *Conf) *Conf {
	if c == nil {
		return &Def
	}
	h.c = c
	return c
}

func Held() {
	h := &holder{}
	or(h, &Conf{}).Name = "x"
}
`}, "SAFE006")
}
