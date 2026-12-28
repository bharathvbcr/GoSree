package ownership_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/packages"

	"github.com/bharathvbcr/gosree/internal/sharedstd"
	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

const quietLib = `package lib

import (
	"io"
	"net/http"
	"sync"
	"time"
)

var (
	Endpoint = "https://api"
	Now      = time.Now
	Timeout  = time.Second
)

type Registry struct {
	mu sync.Mutex
	m  map[string]int
}

func (r *Registry) Add(k string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.m[k]++
}

var Default = &Registry{m: map[string]int{}}

type Client struct {
	HC   *http.Client
	Base string
	reg  *Registry
	w    io.Writer
}

func (c *Client) Do(s string) (*http.Response, error) {
	c.reg.Add(s)
	io.WriteString(c.w, s)
	return c.HC.Get(c.Base + s)
}

var DefaultClient = &Client{HC: http.DefaultClient, reg: Default, w: io.Discard}

type Logger interface{ Print(...any) }

type nop struct{}

func (nop) Print(...any) {}

var Log Logger = nop{}

type Options struct {
	Name string
	Tags []string
}

var std = Options{Tags: []string{"a"}}

func Defaults() Options           { return std }
func DefaultPtr() *Options        { o := std; return &o }
func Shared() *Options            { return &std }
func NewWith(o *Options) *Options { return o }
func Tags() []string              { return append([]string(nil), std.Tags...) }

var pool = sync.Pool{New: func() any { return new(Options) }}

func Get() *Options { return pool.Get().(*Options) }

func Spawn(f func()) { go f() }
`

// TestForeignWrites checks the SAFE006 findings in each file of quietFiles, all in one module with lib,
// against its lines marked "// want". The standard library is loaded and analysed for it, once.
func TestForeignWrites(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name, text string) {
		t.Helper()
		f := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module probe.example\n\ngo 1.27\n")
	write("lib/lib.go", quietLib)
	for name, src := range quietFiles {
		write(name, src)
	}
	pkgs, err := sharedstd.Load(&packages.Config{
		Mode:  packages.LoadAllSyntax,
		Dir:   dir,
		Tests: true,
		Env:   append(os.Environ(), "GOWORK=off", "GOPROXY=off", "GOFLAGS=-mod=mod"),
	}, "./...")
	if err != nil {
		t.Fatal(err)
	}
	if packages.PrintErrors(pkgs) > 0 {
		t.Fatal("the programs do not compile")
	}
	res, err := sharedstd.Analyze([]*analysis.Analyzer{ownership.Analyzer}, pkgs, nil)
	if err != nil {
		t.Fatal(err)
	}
	type line struct {
		file string
		line int
	}
	got := map[line]string{}
	for _, act := range res.Roots {
		if act.Err != nil {
			t.Fatal(act.Err)
		}
		for _, d := range act.Diagnostics {
			if p := act.Package.Fset.Position(d.Pos); strings.HasPrefix(d.Message, "SAFE006") {
				got[line{p.Filename, p.Line}] = d.Message
			}
		}
	}
	for name, src := range quietFiles {
		for i, text := range strings.Split(src, "\n") {
			_, want, wanted := strings.Cut(text, "// want ")
			msg, reported := got[line{filepath.Join(dir, name), i + 1}]
			switch {
			case wanted && !reported:
				t.Errorf("%s:%d: no SAFE006 for %s", name, i+1, strings.TrimSpace(text))
			case reported && !wanted:
				t.Errorf("%s:%d: unexpected %s", name, i+1, msg)
			case wanted && !strings.HasPrefix(msg, want):
				t.Errorf("%s:%d: got %q, want %q", name, i+1, msg, want)
			}
		}
	}
}

var quietFiles = map[string]string{
	// Programs set up the variables of other packages at the start of main, and use what other packages
	// share. None of it is reported.
	"prog/main.go": `package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"probe.example/lib"
	"log"
	"net/http"
	"os"
	"os/signal"
	"time"
)

func usage() { fmt.Fprintln(os.Stderr, "usage"); flag.PrintDefaults() }

func setup() {
	http.DefaultTransport.(*http.Transport).MaxIdleConns = 9
	lib.Endpoint = "x"
	lib.Default.Add("setup")
}

func work(ctx context.Context) error {
	b := make([]byte, 8)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		return err
	}
	binary.BigEndian.PutUint64(b, 3)
	_ = base64.StdEncoding.EncodeToString(b)
	if _, err := http.DefaultClient.Do(nil); errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: %w", err, io.ErrUnexpectedEOF)
	}
	lib.DefaultClient.Do("a")
	lib.Default.Add("a")
	lib.Log.Print("x")
	o := lib.Defaults()
	o.Name = "n"
	p := lib.DefaultPtr()
	p.Name = "n"
	q := lib.Get()
	q.Name = "n"
	t := lib.Tags()
	t[0] = "z"
	n := lib.NewWith(&lib.Options{})
	n.Name = "q"
	args := append(os.Args[1:], "b")
	fmt.Fprintf(os.Stdout, "%v %v", args, time.Now().In(time.UTC))
	fmt.Fscan(os.Stdin, &b)
	http.DefaultServeMux.HandleFunc("/x", func(w http.ResponseWriter, r *http.Request) {})
	return ctx.Err()
}

func main() {
	flag.Usage = usage
	flag.CommandLine.SetOutput(os.Stderr)
	flag.Parse()
	os.Args = append(os.Args[:1], flag.Args()...)
	log.SetOutput(os.Stderr)
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {})
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	http.DefaultClient.Timeout = 5 * time.Second
	setup()
	if err := work(ctx); err != nil {
		os.Exit(1)
	}
}
`,

	// What main starts ends the quiet: in a loop, through a function, through a callback, and for a deferred
	// call wherever it is.
	"late/main.go": `package main

import (
	"probe.example/lib"
	"net/http"
)

func start() { go http.ListenAndServe(":0", nil) }
func early() { lib.Endpoint = "ok" }
func both()  { lib.Endpoint = "bad" } // want SAFE006: package variable lib.Endpoint is written outside init
func never() { lib.Endpoint = "bad" } // want SAFE006

func again(n int) {
	lib.Timeout = 1 // want SAFE006
	if n > 0 {
		go start()
		again(n - 1)
	}
}

type cmd struct{ Run func() }

func main() {
	early()
	both()
	c := cmd{Run: func() { lib.Timeout = 2 }} // want SAFE006
	c.Run()
	for i := 0; i < 2; i++ {
		lib.Timeout = 1 // want SAFE006
		start()
	}
	lib.Endpoint = "bad" // want SAFE006
	both()
	again(1)
	defer func() { lib.Timeout = 3 }() // want SAFE006
	go func() { lib.Timeout = 4 }() // want SAFE006
}
`,
	"spawned/main.go": `package main

import "probe.example/lib"

func main() {
	lib.Timeout = 1
	lib.Spawn(func() { lib.Timeout = 2 }) // want SAFE006
	lib.Timeout = 3 // want SAFE006
}
`,

	// A function of a library may be called at any time.
	"use/use.go": `package use

import (
	"probe.example/lib"
	"net/http"
	"time"
)

func init() { http.DefaultClient.Timeout = time.Second }

func SetTimeout(d time.Duration) { http.DefaultClient.Timeout = d } // want SAFE006: package variable http.DefaultClient
func SetEndpoint(s string)       { lib.Endpoint = s }               // want SAFE006: package variable lib.Endpoint
func Rename()                    { lib.Shared().Name = "x" }        // want SAFE006: package variable returned by lib.Shared

func Serve() {
	http.HandleFunc("/s", func(w http.ResponseWriter, r *http.Request) { lib.Timeout = 1 }) // want SAFE006
}
`,

	"tst/a_test.go": `package tst

import (
	"probe.example/lib"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

func TestMain(m *testing.M) { lib.Endpoint = "t"; os.Exit(m.Run()) }

func swap(t *testing.T, f func() time.Time) {
	old := lib.Now
	lib.Now = f
	t.Cleanup(func() { lib.Now = old })
}

func with(s string) func() { o := lib.Endpoint; lib.Endpoint = s; return func() { lib.Endpoint = o } }

func TestOrdinary(t *testing.T) {
	old := lib.Now
	defer func() { lib.Now = old }()
	lib.Now = func() time.Time { return time.Time{} }
	swap(t, time.Now)
	defer with("b")()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	lib.Endpoint = srv.URL
	os.Args = []string{"x"}
	stdout := os.Stdout
	os.Stdout = os.Stderr
	defer func() { os.Stdout = stdout }()
	for _, tc := range []struct{ setup func() }{{func() { lib.Timeout = 3 }}} {
		t.Run("x", func(t *testing.T) { tc.setup(); lib.Timeout = 1; go func() {}() })
		lib.Timeout = 2
	}
}

func shared() { lib.Timeout = 12 } // want SAFE006

func TestParallel(t *testing.T) {
	lib.Timeout = 9
	t.Parallel()
	lib.Timeout = 10 // want SAFE006
	t.Run("sub", func(t *testing.T) { lib.Timeout = 11 }) // want SAFE006
	shared()
}

func TestStarts(t *testing.T) {
	go func() { lib.Timeout = 13 }() // want SAFE006
	lib.Timeout = 14 // want SAFE006
	httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { lib.Timeout = 15 })) // want SAFE006
}

func BenchmarkX(b *testing.B) {
	b.RunParallel(func(pb *testing.PB) { lib.Timeout = 16 }) // want SAFE006
}
`,

	// A helper that only gives its function to t.Run runs it as t.Run does.
	"tsub/a_test.go": `package tsub

import (
	"os"
	"testing"
)

func set(t *testing.T) { os.Args = nil }

func after(t *testing.T) { os.Args = nil } // want SAFE006

func inPar(t *testing.T) { os.Args = nil } // want SAFE006

func each(t *testing.T, f func(*testing.T)) { t.Run("x", f) }

func eachIn(t *testing.T, n int, f func(*testing.T, int)) {
	for i := range n {
		t.Run("x", func(t *testing.T) { f(t, i) })
	}
}

func via(t *testing.T, f func(*testing.T)) { each(t, f) }

func direct(t *testing.T, f func(*testing.T)) { f(t) }

func eachPar(t *testing.T, f func(*testing.T)) {
	t.Run("x", func(t *testing.T) { t.Parallel(); f(t) })
}

func eachAfter(t *testing.T, f func(*testing.T)) {
	go func() {}()
	t.Run("x", f)
}

func eachBoth(t *testing.T, f func(*testing.T)) {
	go f(t)
	t.Run("x", f)
}

func TestVia(t *testing.T) {
	each(t, set)
	via(t, func(t *testing.T) { os.Args = nil; go func() {}() })
	os.Args = nil
	eachIn(t, 2, func(t *testing.T, i int) { os.Args = nil })
	os.Args = nil
}

func TestAfter(t *testing.T) { eachAfter(t, after) }

func TestPar(t *testing.T) { eachPar(t, inPar) }

func TestBoth(t *testing.T) { eachBoth(t, func(t *testing.T) { os.Args = nil }) } // want SAFE006

func TestLate(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T) { os.Args = nil }) // want SAFE006
}

func TestDirect(t *testing.T) {
	direct(t, func(t *testing.T) { go func() {}() })
	os.Args = nil // want SAFE006
}
`,

	// What runs beside the subtest may also be started on the way to t.Run, or left by an earlier subtest.
	"tway/a_test.go": `package tway

import (
	"os"
	"testing"
)

type s struct{}

func reads() { println(len(os.Args)) }

func each(t *testing.T, f func(*testing.T)) { t.Run("x", f) }

func (s) each(t *testing.T, f func(*testing.T)) { go reads(); each(t, f) }

func viaPar(t *testing.T, f func(*testing.T)) { t.Parallel(); each(t, f) }

func viaGo(t *testing.T, f func(*testing.T)) { go reads(); each(t, f) }

func bg() { go reads() }

func viaBg(t *testing.T, f func(*testing.T)) { bg(); each(t, f) }

func deep(t *testing.T, f func(*testing.T)) { viaGo(t, f) }

func loop(t *testing.T, f func(*testing.T)) {
	for range 2 {
		each(t, f)
		go reads()
	}
}

func viaAfter(t *testing.T, f func(*testing.T)) { each(t, f); go reads() }

func TestA(t *testing.T) { viaPar(t, func(t *testing.T) { os.Args = nil }) } // want SAFE006
func TestB(t *testing.T) { viaGo(t, func(t *testing.T) { os.Args = nil }) } // want SAFE006
func TestC(t *testing.T) { viaBg(t, func(t *testing.T) { os.Args = nil }) } // want SAFE006
func TestD(t *testing.T) { deep(t, func(t *testing.T) { os.Args = nil }) } // want SAFE006
func TestE(t *testing.T) { s{}.each(t, func(t *testing.T) { os.Args = nil }) } // want SAFE006
func TestF(t *testing.T) { loop(t, func(t *testing.T) { os.Args = nil }) } // want SAFE006
func TestG(t *testing.T) { viaAfter(t, func(t *testing.T) { os.Args = nil }) }

func TestLeft(t *testing.T) {
	each(t, func(t *testing.T) { go reads() })
	os.Args = nil // want SAFE006
}
`,
}

// A copy of a field of borrowed memory is not the borrowed memory: the walk back to a package variable
// goes through more than the one that asks which parameter a function returns.
func TestResultReadFromABorrowIsNotABorrow(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{"b/b.go": `package b

type buf struct {
	n    int
	name string
}

func size(b *buf) int  { return b.n }
func boxed(b *buf) any { return b.name }

//gosree:rob b
func Send(ch chan int, any_ chan any, b *buf) { // want Send:"ownership summary"
	ch <- size(b)
	any_ <- boxed(b)
	n := size(b)
	go func() { _ = n }()
}
`})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "b")
}

// What the walk back to a package variable goes through more of must not find one that is not there.
func TestVariablesThatOnlyLookWritten(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"lib/lib.go": `package lib

import "errors"

type Rule struct {
	Name string
	Args []int
}

var rules = map[string]Rule{"a": {Args: []int{1}}}

func Lookup(k string) (Rule, bool) { r, ok := rules[k]; return r, ok }

var ErrGone = errors.New("gone")

type OpError struct{ Op string }

func (e *OpError) Error() string { return e.Op }

func Open(ok bool) error {
	if ok {
		return &OpError{}
	}
	return ErrGone
}

var Shared = &Rule{Args: []int{1}}

type Set struct {
	first *Rule
	all   []*Rule
}

func (s *Set) Add(r *Rule) { s.all = append(s.all, r) }

// Count keeps r with s, so what is done with the one may be done with the other. It stores to s only.
func Count(s *Set, r *Rule) int { s.first = r; s.Add(r); return len(r.Args) }

func Clear(r *Rule) { reset(r, 0) }

func reset(r *Rule, n int) { r.Args[n] = 0 }
`,
		"use/use.go": `package use

import (
	"errors"
	"lib"
)

type opError struct{ op string }

func (e *opError) Error() string { return e.op } // want Error:"ownership summary"

var errClosed = errors.New("closed")

func open(ok bool) error {
	if ok {
		return &opError{}
	}
	return errClosed
}

func sentinel() error {
	err := open(true)
	if e, ok := err.(*opError); ok {
		e.op = "x"
	}
	other := lib.Open(true)
	if e, ok := other.(*lib.OpError); ok {
		e.Op = "x"
	}
	return err
}

func first(args []int, s *lib.Set) int { return args[0] }

func readsAnElement(s *lib.Set) int {
	r, ok := lib.Lookup("a")
	if !ok {
		return 0
	}
	r.Name = "b"
	return first(r.Args, s)
}

func keeps() int { return lib.Count(&lib.Set{}, lib.Shared) }

func clears() { lib.Clear(lib.Shared) } // want "SAFE006: package variable lib.Shared is written outside init"

var names = map[string]string{"a": "b"}

func rename(m map[string]string, s string) string { return m[s] }

func stringsAreCopied() {
	r := &lib.Rule{Name: rename(names, "a")}
	c := *r
	c.Args[0] = 1
	type box struct{ r *lib.Rule }
	b := box{}
	b.r = &c
	b.r.Name = rename(names, b.r.Name)
}

type env struct {
	rule *lib.Rule
	own  *lib.Rule
}

func otherField() {
	e := &env{own: &lib.Rule{}}
	e.rule = lib.Shared
	e.own.Name = "x"
	e.rule.Name = "x" // want "SAFE006: package variable lib.Shared is written outside init"
}
`})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "use")
}
