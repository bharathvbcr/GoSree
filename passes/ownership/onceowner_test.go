package ownership_test

import (
	"os"
	"strings"
	"testing"
)

// TestOnceBehindAGetter: a getter for what a Do stored, used for several values or by a method that nothing calls, a handler that
// writes what it returns, and ways of ordering such writes that no rule knows. The checker has to finish and to report what it
// says of the lines. The programs r_... race: that is reported at the write in the handler or at the package variable, and the
// write in the Do is a known miss. The programs c_... do not race: what is reported there is a known false report, and none is
// in the Do.
func TestOnceBehindAGetter(t *testing.T) {
	data, err := os.ReadFile("testdata/once_getters.txt")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, part := range strings.Split(string(data), "\n-- ")[1:] {
		name, src, _ := strings.Cut(part, " --\n")
		files[name] = src
	}
	if len(files) != 18 {
		t.Fatalf("%d files", len(files))
	}
	checkMarkedLines(t, files, "SAFE")
}

// TestOnceOwnValueOfRequest: a type that loads itself with a sync.Once, used for a value that requests share and for one that
// each request makes for itself. The last four race: what the handler writes is reported, and the write in the Do is a known
// miss. In two, the values are two shared ones, and only one is written.
func TestOnceOwnValueOfRequest(t *testing.T) {
	checkMarkedLines(t, map[string]string{
		"setup/main.go": `package main

import (
	"net/http"
	"sync"
)

type table struct {
	once sync.Once
	mu   sync.Mutex
	m    map[string]string
}

func (t *table) load()               { t.m = map[string]string{"lang": "en"} }
func (t *table) get(k string) string { t.once.Do(t.load); return t.m[k] }
func (t *table) set(k, v string)     { t.once.Do(t.load); t.m[k] = v }
func (t *table) lset(k, v string)    { t.once.Do(t.load); t.mu.Lock(); t.m[k] = v; t.mu.Unlock() }


type server struct{ defaults, users *table }

func newServer() *server { s := &server{defaults: &table{}}; s.defaults.set("theme", "dark"); return s }

func (s *server) serve(w http.ResponseWriter, r *http.Request) {
	own := &table{}
	own.set("user", r.URL.Path)
	println(s.defaults.get("lang"))
}

func main() { http.HandleFunc("/", newServer().serve) }
`,
		"field/main.go": `package main

import (
	"net/http"
	"sync"
)

type table struct {
	once sync.Once
	mu   sync.Mutex
	m    map[string]string
}

func (t *table) load()               { t.m = map[string]string{"lang": "en"} }
func (t *table) get(k string) string { t.once.Do(t.load); return t.m[k] }
func (t *table) set(k, v string)     { t.once.Do(t.load); t.m[k] = v }
func (t *table) lset(k, v string)    { t.once.Do(t.load); t.mu.Lock(); t.m[k] = v; t.mu.Unlock() }

type session struct{ t *table }

type server struct{ defaults, users *table }

func newServer() *server { return &server{defaults: &table{}} }

func (s *server) serve(w http.ResponseWriter, r *http.Request) {
	ss := &session{t: &table{}}
	ss.t.set("user", r.URL.Path)
	println(s.defaults.get("lang"))
}

func main() { http.HandleFunc("/", newServer().serve) }
`,
		"wrapped/main.go": `package main

import (
	"net/http"
	"sync"
)

type table struct {
	once sync.Once
	mu   sync.Mutex
	m    map[string]string
}

func (t *table) load()               { t.m = map[string]string{"lang": "en"} }
func (t *table) get(k string) string { t.once.Do(t.load); return t.m[k] }
func (t *table) set(k, v string)     { t.once.Do(t.load); t.m[k] = v }
func (t *table) lset(k, v string)    { t.once.Do(t.load); t.mu.Lock(); t.m[k] = v; t.mu.Unlock() }

type recorder struct {
	http.ResponseWriter
	vars table
}

type server struct{ defaults, users *table }

func newServer() *server { return &server{defaults: &table{}} }

func (s *server) serve(w http.ResponseWriter, r *http.Request) {
	rec := &recorder{ResponseWriter: w}
	rec.vars.set("status", "200")
	println(s.defaults.get("lang"))
}

func main() { http.HandleFunc("/", newServer().serve) }
`,
		"anon/main.go": `package main

import (
	"net/http"
	"sync"
)

type table struct {
	once sync.Once
	mu   sync.Mutex
	m    map[string]string
}

func (t *table) load()               { t.m = map[string]string{"lang": "en"} }
func (t *table) get(k string) string { t.once.Do(t.load); return t.m[k] }
func (t *table) set(k, v string)     { t.once.Do(t.load); t.m[k] = v }
func (t *table) lset(k, v string)    { t.once.Do(t.load); t.mu.Lock(); t.m[k] = v; t.mu.Unlock() }


type server struct{ defaults, users *table }

func newServer() *server { return &server{defaults: &table{}} }

func (s *server) serve(w http.ResponseWriter, r *http.Request) {
	own := struct{ t *table }{&table{}}
	own.t.set("user", r.URL.Path)
	println(s.defaults.get("lang"))
}

func main() { http.HandleFunc("/", newServer().serve) }
`,
		"slice/main.go": `package main

import (
	"net/http"
	"sync"
)

type table struct {
	once sync.Once
	mu   sync.Mutex
	m    map[string]string
}

func (t *table) load()               { t.m = map[string]string{"lang": "en"} }
func (t *table) get(k string) string { t.once.Do(t.load); return t.m[k] }
func (t *table) set(k, v string)     { t.once.Do(t.load); t.m[k] = v }
func (t *table) lset(k, v string)    { t.once.Do(t.load); t.mu.Lock(); t.m[k] = v; t.mu.Unlock() }


type server struct{ defaults, users *table }

func newServer() *server { return &server{defaults: &table{}} }

func (s *server) serve(w http.ResponseWriter, r *http.Request) {
	own := []*table{{}, {}}
	own[0].set("user", "x")
	println(s.defaults.get("lang"))
}

func main() { http.HandleFunc("/", newServer().serve) }
`,
		"deferred/main.go": `package main

import (
	"net/http"
	"sync"
)

type table struct {
	once sync.Once
	mu   sync.Mutex
	m    map[string]string
}

func (t *table) load()               { t.m = map[string]string{"lang": "en"} }
func (t *table) get(k string) string { t.once.Do(t.load); return t.m[k] }
func (t *table) set(k, v string)     { t.once.Do(t.load); t.m[k] = v }
func (t *table) lset(k, v string)    { t.once.Do(t.load); t.mu.Lock(); t.m[k] = v; t.mu.Unlock() }


type server struct{ defaults, users *table }

func newServer() *server { return &server{defaults: &table{}} }

func (s *server) serve(w http.ResponseWriter, r *http.Request) {
	own := &table{}
	defer func() { _ = own.get("user") }()
	own.set("user", "x")
	println(s.defaults.get("lang"))
}

func main() { http.HandleFunc("/", newServer().serve) }
`,
		"direct/main.go": `package main

import (
	"net/http"
	"sync"
)

type table struct {
	once sync.Once
	mu   sync.Mutex
	m    map[string]string
}

func (t *table) load()               { t.m = map[string]string{"lang": "en"} }
func (t *table) get(k string) string { t.once.Do(t.load); return t.m[k] }
func (t *table) set(k, v string)     { t.once.Do(t.load); t.m[k] = v }
func (t *table) lset(k, v string)    { t.once.Do(t.load); t.mu.Lock(); t.m[k] = v; t.mu.Unlock() }


type server struct{ defaults, users *table }

func newServer() *server { return &server{defaults: &table{}} }

func (s *server) serve(w http.ResponseWriter, r *http.Request) {
	own := &table{}
	own.once.Do(own.load)
	own.m["a"] = "b"
	println(s.defaults.get("lang"))
}

func main() { http.HandleFunc("/", newServer().serve) }
`,
		"value/main.go": `package main

import (
	"net/http"
	"sync"
)

type table struct {
	once sync.Once
	mu   sync.Mutex
	m    map[string]string
}

func (t *table) load()               { t.m = map[string]string{"lang": "en"} }
func (t *table) get(k string) string { t.once.Do(t.load); return t.m[k] }
func (t *table) set(k, v string)     { t.once.Do(t.load); t.m[k] = v }
func (t *table) lset(k, v string)    { t.once.Do(t.load); t.mu.Lock(); t.m[k] = v; t.mu.Unlock() }


type server struct{ defaults, users *table }

func newServer() *server { return &server{defaults: &table{}} }

func (s *server) serve(w http.ResponseWriter, r *http.Request) {
	own := &table{}
	f := own.set
	f("a", "b")
	println(s.defaults.get("lang"))
}

func main() { http.HandleFunc("/", newServer().serve) }
`,
		"iface/main.go": `package main

import (
	"net/http"
	"sync"
)

type table struct {
	once sync.Once
	mu   sync.Mutex
	m    map[string]string
}

func (t *table) load()               { t.m = map[string]string{"lang": "en"} }
func (t *table) get(k string) string { t.once.Do(t.load); return t.m[k] }
func (t *table) set(k, v string)     { t.once.Do(t.load); t.m[k] = v }
func (t *table) lset(k, v string)    { t.once.Do(t.load); t.mu.Lock(); t.m[k] = v; t.mu.Unlock() }

type setter interface{ set(k, v string) }

type server struct{ defaults, users *table }

func newServer() *server { return &server{defaults: &table{}} }

func (s *server) serve(w http.ResponseWriter, r *http.Request) {
	var own setter = &table{}
	own.set("a", "b")
	println(s.defaults.get("lang"))
}

func main() { http.HandleFunc("/", newServer().serve) }
`,
		"cond/main.go": `package main

import (
	"net/http"
	"sync"
)

type table struct {
	once sync.Once
	mu   sync.Mutex
	m    map[string]string
}

func (t *table) load()               { t.m = map[string]string{"lang": "en"} }
func (t *table) get(k string) string { t.once.Do(t.load); return t.m[k] }
func (t *table) set(k, v string)     { t.once.Do(t.load); t.m[k] = v }
func (t *table) lset(k, v string)    { t.once.Do(t.load); t.mu.Lock(); t.m[k] = v; t.mu.Unlock() }

func fill(r *http.Request) { t := &table{}; t.set("u", r.URL.Path) }

type server struct{ defaults, users *table }

func newServer() *server { return &server{defaults: &table{}} }

func (s *server) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "x" {
		fill(r)
	}
	println(s.defaults.get("lang"))
}

func main() { http.HandleFunc("/", newServer().serve) }
`,
		"made/main.go": `package main

import (
	"net/http"
	"sync"
)

type table struct {
	once sync.Once
	mu   sync.Mutex
	m    map[string]string
}

func (t *table) load()               { t.m = map[string]string{"lang": "en"} }
func (t *table) get(k string) string { t.once.Do(t.load); return t.m[k] }
func (t *table) set(k, v string)     { t.once.Do(t.load); t.m[k] = v }
func (t *table) lset(k, v string)    { t.once.Do(t.load); t.mu.Lock(); t.m[k] = v; t.mu.Unlock() }

func newTable() *table { t := &table{}; t.set("a", "b"); return t }

type server struct{ defaults, users *table }

func newServer() *server { return &server{defaults: newTable()} }

func (s *server) serve(w http.ResponseWriter, r *http.Request) {
	newTable().set("u", r.URL.Path)
	println(s.defaults.get("lang"))
}

func main() { http.HandleFunc("/", newServer().serve) }
`,
		"chain/main.go": `package main

import (
	"net/http"
	"sync"
)

type table struct {
	once sync.Once
	mu   sync.Mutex
	m    map[string]string
}

func (t *table) load()               { t.m = map[string]string{"lang": "en"} }
func (t *table) get(k string) string { t.once.Do(t.load); return t.m[k] }
func (t *table) set(k, v string)     { t.once.Do(t.load); t.m[k] = v }
func (t *table) lset(k, v string)    { t.once.Do(t.load); t.mu.Lock(); t.m[k] = v; t.mu.Unlock() }

func (t *table) with(k, v string) *table { t.set(k, v); return t }

type server struct{ defaults, users *table }

func newServer() *server { return &server{defaults: &table{}} }

func (s *server) serve(w http.ResponseWriter, r *http.Request) {
	(&table{}).with("user", r.URL.Path).with("b", "c")
	println(s.defaults.get("lang"))
}

func main() { http.HandleFunc("/", newServer().serve) }
`,
		"two/main.go": `package main

import (
	"net/http"
	"sync"
)

type table struct {
	once sync.Once
	mu   sync.Mutex
	m    map[string]string
}

func (t *table) load()               { t.m = map[string]string{"lang": "en"} }
func (t *table) get(k string) string { t.once.Do(t.load); return t.m[k] }
func (t *table) set(k, v string)     { t.once.Do(t.load); t.m[k] = v }
func (t *table) lset(k, v string)    { t.once.Do(t.load); t.mu.Lock(); t.m[k] = v; t.mu.Unlock() } // REPORT


type server struct{ defaults, users *table }

func newServer() *server { return &server{defaults: &table{}, users: &table{}} }

func (s *server) serve(w http.ResponseWriter, r *http.Request) {
	s.users.lset("a", "b")
	println(s.defaults.get("lang"))
}

func main() { http.HandleFunc("/", newServer().serve) }
`,
		"nested/main.go": `package main

import (
	"net/http"
	"sync"
)

type node struct{ kids map[string]*node }

type tree struct {
	once sync.Once
	root *node
}

func (t *tree) load()             { t.root = &node{kids: map[string]*node{}} }
func (t *tree) add(k string)      { t.once.Do(t.load); t.root.kids[k] = &node{} }
func (t *tree) has(k string) bool { t.once.Do(t.load); return t.root.kids[k] != nil }

type server struct{ known tree }

func newServer() *server { s := &server{}; s.known.add("a"); return s }

func (s *server) serve(w http.ResponseWriter, r *http.Request) {
	var seen tree
	seen.add(r.URL.Path)
	println(seen.has("a"), s.known.has("a"))
}

func main() { http.HandleFunc("/", newServer().serve) }
`,
		"shared/main.go": `package main

import (
	"net/http"
	"sync"
)

type table struct {
	once sync.Once
	mu   sync.Mutex
	m    map[string]string
}

func (t *table) load()               { t.m = map[string]string{"lang": "en"} } // known miss
func (t *table) get(k string) string { t.once.Do(t.load); return t.m[k] }
func (t *table) set(k, v string)     { t.once.Do(t.load); t.m[k] = v } // REPORT
func (t *table) lset(k, v string)    { t.once.Do(t.load); t.mu.Lock(); t.m[k] = v; t.mu.Unlock() }


type server struct{ defaults, users *table }

func newServer() *server { return &server{defaults: &table{}} }

func (s *server) serve(w http.ResponseWriter, r *http.Request) {
	s.defaults.set("user", r.URL.Path)
	println(s.defaults.get("lang"))
}

func main() { http.HandleFunc("/", newServer().serve) }
`,
		"half/main.go": `package main

import (
	"net/http"
	"sync"
)

type table struct {
	once sync.Once
	mu   sync.Mutex
	m    map[string]string
}

func (t *table) load()               { t.m = map[string]string{"lang": "en"} } // known miss
func (t *table) get(k string) string { t.once.Do(t.load); return t.m[k] }
func (t *table) set(k, v string)     { t.once.Do(t.load); t.m[k] = v }
func (t *table) lset(k, v string)    { t.once.Do(t.load); t.mu.Lock(); t.m[k] = v; t.mu.Unlock() } // REPORT


type server struct{ defaults, users *table }

func newServer() *server { return &server{defaults: &table{}} }

func (s *server) serve(w http.ResponseWriter, r *http.Request) {
	s.defaults.lset("user", r.URL.Path)
	println(s.defaults.get("lang"))
}

func main() { http.HandleFunc("/", newServer().serve) }
`,
		"captured/main.go": `package main

import (
	"net/http"
	"sync"
)

type table struct {
	once sync.Once
	mu   sync.Mutex
	m    map[string]string
}

func (t *table) load()               { t.m = map[string]string{"lang": "en"} } // known miss
func (t *table) get(k string) string { t.once.Do(t.load); return t.m[k] }
func (t *table) set(k, v string)     { t.once.Do(t.load); t.m[k] = v } // REPORT
func (t *table) lset(k, v string)    { t.once.Do(t.load); t.mu.Lock(); t.m[k] = v; t.mu.Unlock() }

func with(t *table) http.HandlerFunc { return func(w http.ResponseWriter, r *http.Request) { t.set("a", "b") } }

func main() { http.HandleFunc("/", with(&table{})) }
`,
		"both/main.go": `package main

import (
	"net/http"
	"sync"
)

type table struct {
	once sync.Once
	mu   sync.Mutex
	m    map[string]string
}

func (t *table) load()               { t.m = map[string]string{"lang": "en"} }
func (t *table) get(k string) string { t.once.Do(t.load); return t.m[k] }
func (t *table) set(k, v string)     { t.once.Do(t.load); t.m[k] = v } // REPORT
func (t *table) lset(k, v string)    { t.once.Do(t.load); t.mu.Lock(); t.m[k] = v; t.mu.Unlock() }


type server struct{ defaults, users *table }

func newServer() *server { return &server{defaults: &table{}} }

func (s *server) serve(w http.ResponseWriter, r *http.Request) {
	s.defaults.set("user", r.URL.Path)
	own := &table{}
	own.set("user", r.URL.Path)
	println(s.defaults.get("lang"))
}

func main() { http.HandleFunc("/", newServer().serve) }
`,
	}, "SAFE008")
}
