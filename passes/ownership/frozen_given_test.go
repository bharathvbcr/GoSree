package ownership_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

// givenLib has constructors that put an error in a container or channel of what they make, by every way there is.
const givenLib = `type E struct{ N int }

func (*E) Error() string { return "" }

type T struct {
	Name string
	m    sync.Map
	c    chan error
	p    atomic.Pointer[E]
	v    atomic.Value
	pool sync.Pool
	ms   []*sync.Map
	err  error
	x    *E
}

func num(v any) int {
	if e, ok := v.(*E); ok { return e.N }
	return 0
}

func held(m *sync.Map) (n int) {
	for _, v := range m.Range { n += num(v) }
	return n
}

func (t *T) Read() (n int) {
	n = held(&t.m)
	for _, v := range t.m.Range { if m, ok := v.(*sync.Map); ok { n += held(m) } }
	for _, m := range t.ms { n += held(m) }
	if m, ok := t.err.(*many); ok { n += num(m.errs[0]) }
	if p := t.p.Load(); p != nil { n += p.N }
	if t.x != nil { n += t.x.N }
	n += num(t.v.Load()) + num(t.err)
	select { case e := <-t.c: n += num(e); default: }
	return n
}

func Inc(e error) { e.(*E).N++ }

type many struct{ errs []error }

func (*many) Error() string     { return "" }
func (m *many) add(e error)     { m.errs = append(m.errs, e) }

type builder struct{ t *T }

func (b *builder) add(e error) { b.t.m.Store("a", e) }

type adder interface{ add(e error) }

func (t *T) add(e error)          { t.m.Store("a", e) }
func (t *T) addE(e *E)            { t.m.Store("a", e) }
func (t *T) set(e *E)             { t.p.Store(e) }
func (t *T) push(e error)         { select { case t.c <- e: default: } }
func (t *T) later(e error)        { defer t.add(e) }
func (t *T) with(e error) *T      { t.c <- e; return t }
func (t *T) items() *sync.Map     { return &t.m }
func (t *T) down(n int, e error)  { if n > 0 { t.down(n-1, e); return }; t.c <- e }
func (t *T) all(l map[string]error) { for _, e := range l { t.c <- e } }
func (t *T) global()              { t.c <- Def }
func (t *T) keep(e *E)            { Last = e; t.m.Store("a", e) }
func put(m *sync.Map, e error)    { m.Store("a", e) }
func putAny[V any](m *sync.Map, v V) { m.Store("a", v) }
func send(c chan<- error, e error) { c <- e }
func putIn(m map[string]*sync.Map, e error) { m["a"].Store("a", e) }
func fill(a adder, e error)       { a.add(e) }
func do(f func(error), e error)   { f(e) }
func with(e error) func(*T)       { return func(t *T) { t.add(e) } }

var Last error // want "SAFE006"
var Def error = &E{}

func made() *T { return &T{c: make(chan error, 9), ms: []*sync.Map{{}}} }

`

// givenCases are the bodies of constructors that are given e.
var givenCases = []string{
	`t.c <- e`,
	`select { case t.c <- e: default: }`,
	`c := t.c; c <- e`,
	`var c chan<- error = t.c; c <- e`,
	`send(t.c, e)`,
	`t.push(e)`,
	`cc := make(chan chan error, 1); cc <- t.c; c := <-cc; c <- e`,
	`put(&t.m, e)`,
	`putAny(&t.m, e)`,
	`m := &t.m; put(m, e)`,
	`putIn(map[string]*sync.Map{"a": &t.m}, e)`,
	`put(t.ms[0], e)`,
	`t.items().Store("a", e)`,
	`t.add(e)`,
	`t.addE(e.(*E))`,
	`t.set(e.(*E))`,
	`t.later(e)`,
	`t.with(e).with(io.EOF)`,
	`t.down(2, e)`,
	`t.all(map[string]error{"a": e})`,
	`defer t.add(e)`,
	`(*T).add(t, e)`,
	`f := t.add; f(e)`,
	`do(t.add, e)`,
	`fill(t, e)`,
	`with(e)(t)`,
	`b := &builder{t}; b.add(e)`,
	`m := &many{}; m.add(e); t.err = m`,
	`x := &t.m; func() { x.Store("a", e) }()`,
	`f := func(e error) { t.c <- e }; f(e); f(io.EOF)`,
	`f := func(k string) { t.m.Store(k, e) }; f("a"); f("b")`,
	`var g sync.WaitGroup; g.Go(func() { t.m.Store("a", e) }); g.Wait()`,
	`t.m.Store("a", 1); t.m.CompareAndSwap("a", 1, e)`,
	`t.p.CompareAndSwap(nil, e.(*E))`,
	`t.p.Swap(e.(*E))`,
	`t.v.CompareAndSwap(nil, e)`,
	`t.m.LoadOrStore("a", e)`,
	`t.pool.Put(e); if x, ok := t.pool.Get().(error); ok { t.err = x }`,
	`m := &sync.Map{}; t.m.Store("a", m); put(m, e)`,
	`errors.As(e, &t.x)`,
	`c := make(chan error, 1); c <- e; t.err = <-c`,
}

// TestFrozenGivenThrough: a constructor that puts what it was given in a container of its own. The race detector convicts
// each program.
func TestFrozenGivenThrough(t *testing.T) {
	lib := givenLib
	var racy []frozenPair
	for i, body := range givenCases {
		lib += fmt.Sprintf("//gosree:frozen\nfunc New%d(e error) *T { t := made(); %s; return t }\n\n", i, body)
		use := `lib.Inc(e); _ = s.Name`
		if strings.HasSuffix(body, "c <- e") || strings.HasPrefix(body, "select") || strings.Contains(body, "; c <- e; ") {
			// New sends e itself, so e has moved as well.
			use += ` // want "SAFE003: composite literal is used" "SAFE003: variable s is used"`
		}
		racy = append(racy, frozenPair{fmt.Sprintf(`e := &lib.E{}; s := lib.New%d(e)`, i), `_ = s.Read()`, use})
	}
	// What the constructor takes from elsewhere, or leaves elsewhere too.
	for i, c := range [][2]string{
		{`t.global()`, `lib.Inc(lib.Def)`},
		{`t.c <- Def`, `lib.Inc(lib.Def)`},
		{`t.keep(&E{})`, `lib.Inc(lib.Last)`},
		{`e := &E{}; t.add(e); Last = e`, `lib.Inc(lib.Last)`},
		{`e := &E{}; t.c <- e; Last = e`, `lib.Inc(lib.Last)`},
	} {
		lib += fmt.Sprintf("//gosree:frozen\nfunc Other%d() *T { t := made(); %s; return t }\n\n", i, c[0])
		racy = append(racy, frozenPair{fmt.Sprintf(`s := lib.Other%d()`, i), `_ = s.Read()`, c[1] + `; _ = s.Name`})
	}
	lib += "//gosree:frozen\nfunc Two() (*T, error) { t, e := made(), &E{}; t.add(e); return t, e }\n\n"
	racy = append(racy, frozenPair{`s, e := lib.Two()`, `_ = s.Read()`, `lib.Inc(e); _ = s.Name`})
	imports := "\t\"errors\"\n\t\"io\"\n\t\"sync/atomic\"\n"
	runGiven(t, "package lib\n\nimport (\n\t\"sync\"\n"+imports+")\n\n"+lib, frozenPairs("main", "\t\"lib\"\n", "", racy, nil))

	// The same where the value is frozen where it is used.
	var here []frozenPair
	for _, body := range givenCases {
		if strings.Contains(body, "defer ") || strings.Contains(body, "errors.As") {
			continue // the first runs after the use, the second is SAFE005 here
		}
		here = append(here, frozenPair{"var e error = &E{}; t := made(); " + body + "\n\t//gosree:frozen\n\ts := t", `_ = s.Read()`, "Inc(e)\n\t_ = s.Name"})
	}
	runGiven(t, "package lib\n", frozenPairs("main", "\t\"io\"\n\t\"sync/atomic\"\n", givenLib, here, nil))
}

// TestFrozenFilledWithNew: what the constructor makes itself may go into its containers by a helper.
func TestFrozenFilledWithNew(t *testing.T) {
	lib := givenLib + `type walker struct{ t *T; n int }

func (w *walker) walk() { w.t.m.Store("b", &E{N: w.n}) }

func (t *T) load(r io.Reader) {
	b := bufio.NewScanner(r)
	for b.Scan() { t.m.Store(b.Text(), &E{N: len(b.Text())}) }
	t.err = b.Err()
}
func (t *T) copies(l map[string]*E) { for k, e := range l { t.m.Store(k, &E{N: e.N}) } }
func (t *T) has(e error) bool       { return errors.Is(t.err, e) }
func (t *T) named(n string) *T      { t.m.Store(n, &E{}); return t }

`
	var clean []frozenPair
	for i, body := range []string{
		`t.add(&E{}); t.addE(&E{}); t.set(&E{}); t.push(&E{}); put(&t.m, errors.New("a"))`,
		`t.c <- &E{}; t.c <- io.EOF; c := t.c; c <- errors.New("a")`,
		`f := func(k string, e *E) { t.m.Store(k, e) }; f("a", &E{}); f("b", &E{})`,
		`t.p.CompareAndSwap(nil, &E{}); t.p.Swap(&E{}); t.m.LoadOrStore("a", &E{})`,
		`m := &many{}; m.add(&E{}); m.add(io.EOF); t.err = m`,
		`b := &builder{t}; b.add(&E{}); k := &walker{t, 1}; k.walk()`,
		`t.named("a").named("b")`,
		`t.load(r)`,
		`t.copies(l)`,
		`t.err = io.EOF; if t.has(e) { t.Name = "a" }`,
		`if _, err := os.Open("/none"); err != nil { t.push(fmt.Errorf("a: %w", err)) }`,
		`fmt.Fprintf(w, "%s", t.Name)`,
	} {
		lib += fmt.Sprintf("//gosree:frozen\nfunc New%d(r io.Reader, w io.Writer, e error, l map[string]*E) *T { t := made(); %s; return t }\n\n", i, body)
		clean = append(clean, frozenPair{fmt.Sprintf(`s := lib.New%d(strings.NewReader("a"), io.Discard, io.EOF, map[string]*lib.E{"a": {}})`, i), `_ = s.Read()`, `_ = s.Name; _ = s.Read()`})
	}
	runGiven(t, "package lib\n\nimport (\n\t\"bufio\"\n\t\"errors\"\n\t\"fmt\"\n\t\"io\"\n\t\"os\"\n\t\"sync\"\n\t\"sync/atomic\"\n)\n\n"+lib,
		frozenPairs("main", "\t\"io\"\n\t\"lib\"\n\t\"strings\"\n", "", nil, clean))
}

// TestFrozenStoredAfter: an atomic exchange of what a frozen value holds is no write to the value, and what it hands back is
// memory of it. The first list races if the goroutine gets the old value, which the race detector does not see in every run.
func TestFrozenStoredAfter(t *testing.T) {
	lib := givenLib + `//gosree:frozen
func New() *T { t := made(); t.p.Store(&E{}); t.m.Store("a", &E{}); return t }

`
	const read = `_ = s.Read()`
	runGiven(t, "package lib\n", frozenPairs("main", "\t\"errors\"\n\t\"sync/atomic\"\n\t\"io\"\n", lib+"var _, _ = errors.New, io.EOF\n\n", []frozenPair{
		{`s := New()`, read, `old := s.p.Swap(&E{}); old.N++; _ = s.Name // want "SAFE003" "SAFE005"`},
		{`s := New()`, read, `old, _ := s.m.LoadOrStore("a", &E{}); old.(*E).N++; _ = s.Name // want "SAFE003" "SAFE005"`},
	}, []frozenPair{
		{`s := New()`, read, `s.p.Swap(nil); _ = s.Name`},
		{`s := New()`, read, `s.m.LoadOrStore("b", 1); s.m.Swap("b", 2); _ = s.Name`},
	}))
}

// TestFrozenStdErrors: an error that the standard library returned is new, whatever the call was given, unless that is
// an error itself.
func TestFrozenStdErrors(t *testing.T) {
	lib := `type E struct{ N int }

func (*E) Error() string { return "" }

type S struct { N int; Err error; Errs []error }

func (s *S) Read() int { if e, ok := s.Err.(*E); ok { return e.N }; return s.N }
func Inc(e error)      { e.(*E).N++ }

var ErrBad = fmt.Errorf("bad: %w", io.EOF)

`
	var racy, clean []frozenPair
	for i, body := range []string{
		`s.Err = cmp.Or(e, io.EOF)`,
		`s.Err = slices.MinFunc([]error{e}, func(a, b error) int { return 0 })`,
		`s.Err = os.NewSyscallError("a", e).(*os.SyscallError).Err`,
		`s.Err = (&url.Error{Err: e}).Unwrap()`,
		`s.Err = errors.Unwrap(fmt.Errorf("a: %w", e))`,
		`c, stop := context.WithCancelCause(context.Background()); stop(e); s.Err = context.Cause(c)`,
	} {
		lib += fmt.Sprintf("//gosree:frozen\nfunc Bad%d(e error) *S { s := &S{}; %s; return s }\n\n", i, body)
		racy = append(racy, frozenPair{fmt.Sprintf(`e := &lib.E{}; s := lib.Bad%d(e)`, i), `_ = s.Read()`, `lib.Inc(e); _ = s.N`})
	}
	for i, body := range []string{
		`f, err := os.Open(p); if err != nil { return &S{Err: err} }; defer f.Close(); b := bufio.NewScanner(f); for b.Scan() { s.N++ }; s.Err = b.Err()`,
		`b, err := io.ReadAll(r); s.N, s.Err = len(b), err`,
		`_, s.Err = bufio.NewReader(r).ReadString('a')`,
		`_, s.Err = io.Copy(w, r)`,
		`var b [1]byte; s.N, s.Err = r.Read(b[:])`,
		`var n int; s.Err = json.Unmarshal([]byte(p), &n); s.N = n`,
		`var n int; s.Err = json.NewDecoder(r).Decode(&n); s.N = n`,
		`_, s.Err = json.Marshal(v)`,
		`_, s.Err = exec.Command(p).Output()`,
		`n := 0; s.Err = filepath.WalkDir(p, func(string, fs.DirEntry, error) error { n++; return nil }); s.N = n`,
		`_, s.Err = h.Get(p)`,
		`b := bufio.NewScanner(r); for b.Scan() { s.N++ }; if err := b.Err(); err != nil { s.Errs = append(s.Errs, fmt.Errorf("a: %w", err)) }`,
		`if db == nil { return s }; rows, err := db.QueryContext(c, p); if err != nil { s.Err = err; return s }; defer rows.Close(); for rows.Next() { var n int; if s.Err = rows.Scan(&n); s.Err != nil { return s } }; s.Err = rows.Err()`,
		`s.Err = c.Err()`,
		`s.Err = ErrBad`,
	} {
		lib += fmt.Sprintf("//gosree:frozen\nfunc Good%d(p string, r io.Reader, w io.Writer, v any, c context.Context, db *sql.DB, h *http.Client) *S { s := &S{}; %s; return s }\n\n", i, body)
		clean = append(clean, frozenPair{fmt.Sprintf(`s := lib.Good%d("/none", strings.NewReader("a"), io.Discard, 1, context.Background(), nil, http.DefaultClient)`, i), `_ = s.N`, `_ = s.Err == nil`})
	}
	var imports string
	for _, p := range strings.Fields("bufio cmp context database/sql encoding/json errors fmt io io/fs net/http net/url os os/exec path/filepath slices") {
		imports += "\t\"" + p + "\"\n"
	}
	runGiven(t, "package lib\n\nimport (\n"+imports+")\n\n"+lib,
		frozenPairs("main", "\t\"context\"\n\t\"io\"\n\t\"lib\"\n\t\"net/http\"\n\t\"strings\"\n", "", racy, clean))
}

// TestFrozenErrorPrints: an Error method that prints a part of the error. The race detector convicts each program of the
// first list.
func TestFrozenErrorPrints(t *testing.T) {
	run := func(racy bool, decl, field, value, verb string) {
		t.Helper()
		lib := "package lib\n\nimport (\n\t\"fmt\"\n\t\"net/url\"\n)\n\nvar _ url.URL\n\n" + decl + `
type X struct{ v ` + field + ` }

func (x *X) Error() string { return fmt.Sprintf("` + verb + `", x.v) }

type T struct{ Err error }

//gosree:frozen
func New() *T { return &T{&X{` + value + `}} }
`
		pairs := []frozenPair{{`s := lib.New()`, `_ = s.Err.Error()`, `_ = s.Err.Error()`}}
		if racy {
			runGiven(t, lib, frozenPairs("main", "\t\"lib\"\n", "", pairs, nil))
		} else {
			runGiven(t, lib, frozenPairs("main", "\t\"lib\"\n", "", nil, pairs))
		}
	}
	const count = "type count struct{ m map[string]int }\n\nfunc (c count) String() string { c.m[\"a\"]++; return \"\" }\n\n"
	run(true, count, "count", `count{map[string]int{}}`, "%v")
	run(true, count, "[]count", `[]count{{map[string]int{}}}`, "%v")
	run(true, count+"type outer struct{ C count; n int }\n", "outer", `outer{C: count{map[string]int{}}}`, "%+v")
	run(true, "type p struct{ n int }\n\nfunc (p *p) GoString() string { p.n++; return \"\" }\n", "*p", "&p{}", "%#v")
	run(true, count, "any", `count{map[string]int{}}`, "%v")
	run(false, "", "[]string", `[]string{"a"}`, "%v")
	run(false, "", "map[string][]int", `map[string][]int{"a": {1}}`, "%v")
	run(false, "type pos struct{ line, col int }\n\nfunc (p *pos) String() string { return fmt.Sprint(p.line, p.col) }\n", "*pos", "&pos{1, 2}", "%v")
	run(false, "", "*url.URL", "&url.URL{}", "%v")
}

// runGiven runs the analyzer on package main, which may use package lib.
func runGiven(t *testing.T, lib, main string) {
	t.Helper()
	// It has to be this report, and not one of the error that was given to the constructor.
	main = strings.ReplaceAll(main, `want "SAFE003"`, `want "SAFE003: variable s is used"`)
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{"lib/lib.go": lib, "main/main.go": main + "func main() {}\n"})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(onlyReads{noFacts{t}}, dir, ownership.Analyzer, "main")
}

// onlyReads leaves out what is reported with the directive and without it: a helper that stores what it is given, and a use
// of that after it was stored.
type onlyReads struct{ noFacts }

func (t onlyReads) Errorf(format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	if !strings.Contains(s, "unexpected diagnostic: SAFE00") || strings.Contains(s, "variable s is used") {
		t.T.Helper()
		t.noFacts.Errorf("%s", s)
	}
}
