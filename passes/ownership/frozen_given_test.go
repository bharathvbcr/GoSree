package ownership_test

import (
	"fmt"
	"os"
	"slices"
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
	if e := errors.Unwrap(t.err); e != nil { n += num(e) }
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
	runGiven(t, "package lib\n", frozenPairs("main", "\t\"errors\"\n\t\"io\"\n\t\"sync/atomic\"\n", givenLib, here, nil))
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

// runCtors runs the analyzer on constructors of a T with the bodies racy and clean, which may use e, an error that was
// given. The race detector convicts each program of the first list. Those of the last do not race and are reported all the
// same.
func runCtors(t *testing.T, decls string, racy, clean, reported []string) {
	t.Helper()
	lib := givenLib + "var _, _, _, _, _, _, _, _, _, _ = maps.Copy[map[int]int, map[int]int], slices.Clone[[]int], errors.New, fmt.Sprint, io.EOF, fs.ErrExist, os.Open, filepath.Walk, sort.Slice, strconv.Atoi\n\n" + decls
	var pairs [3][]frozenPair
	for i, list := range [][]string{racy, clean, reported} {
		for j, body := range list {
			lib += fmt.Sprintf("//gosree:frozen\nfunc New%d_%d(n int, e error) *T { t := made(); %s; return t }\n\n", i, j, body)
			pairs[i] = append(pairs[i], frozenPair{fmt.Sprintf(`e := &lib.E{}; s := lib.New%d_%d(2, e)`, i, j), `_ = s.Read()`, `_ = s.Name`})
		}
	}
	for i := range pairs[0] {
		pairs[0][i].body = `lib.Inc(e); if lib.Last != nil { lib.Inc(lib.Last) }; _ = s.Name`
	}
	lib = "package lib\n\nimport (\n\t\"errors\"\n\t\"fmt\"\n\t\"io\"\n\t\"io/fs\"\n\t\"maps\"\n\t\"os\"\n\t\"path/filepath\"\n\t\"slices\"\n\t\"sort\"\n\t\"strconv\"\n\t\"sync\"\n\t\"sync/atomic\"\n\t\"unsafe\"\n)\n\nvar _ unsafe.Pointer\n\n" + lib
	main := frozenPairs("main", "\t\"lib\"\n", "", slices.Concat(pairs[0], pairs[2]), pairs[1])
	runGiven(t, lib, main)
	// The answers are the same where the constructor is used in its own package.
	_, uses, _ := strings.Cut(main, ")\n\n")
	runGiven(t, "package lib\n", strings.Replace(lib, "package lib", "package main", 1)+strings.ReplaceAll(uses, "lib.", ""))
}

// TestFrozenRecursion: a constructor may use functions that call themselves, as parsers and deep copies do.
func TestFrozenRecursion(t *testing.T) {
	runCtors(t, `type Node interface{ Kids() []Node }
type Bin struct { L, R Node; Err error }

func (b *Bin) Kids() []Node { return []Node{b.L, b.R} }

type parser struct{ n int; last error }

var lastParser *parser

func (p *parser) expr() Node {
	if p.n--; p.n < 0 { return &Bin{Err: io.EOF} }
	l := p.expr()
	return &Bin{l, p.expr(), &E{p.n}}
}
func first(n Node) error { return n.(*Bin).Err }
func keeps(n int) error {
	if n == 0 { return &E{} }
	e := keeps(n-1)
	Last = e
	return e
}
func twice(n int) (a, b error) { if n == 0 { return &E{}, nil }; e, _ := twice(n-1); return e, e }
func inner(n int) error { e := &E{}; if n == 0 { Last = e; return e }; return inner(n-1) }
func swap(n int, a, b error) error { if n == 0 { return a }; return swap(n-1, b, a) }
func same(n int, e error) error { if n == 0 { return e }; return same(n-1, e) }
func even(n int, e error) error { if n == 0 { return e }; return odd(n-1, e) }
func odd(n int, e error) error { if n == 0 { return &E{} }; return even(n-1, e) }
func (t *T) cross(n int, u *T, a error) { if n == 0 { t.m.Store("a", a); return }; u.cross(n-1, t, a) }
func turn(n int, a, b, c, d, f, g, h, i, j, k, l, m error) error { if n == 0 { return a }; return turn(n-1, b, c, d, f, g, h, i, j, k, l, m, a) }

`, []string{
		`t.err = keeps(n)`,
		`t.err = inner(n)`,
		`t.err = even(n, e)`,
		`t.down(n, e)`,
		`t.cross(2, made(), e)`,
		`u := made(); t.cross(2, u, &E{}); u.cross(1, t, e)`,
		// The caller gets the error twice, or the parameters change places where the function calls itself.
		`t.err, Last = twice(n)`,
		`t.err = swap(1, &E{}, e)`,
		`t.err = turn(11, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, e)`,
	}, []string{
		`p := &parser{n: n}; t.err = first(p.expr())`,
		`t.err = same(n, &E{})`,
		`t.down(n, &E{})`,
	}, nil)
}

// TestFrozenManySets: each function here could be asked about for every set of its parameters, which takes far too long. It is
// given up instead. The second question has no such sets, but does not take io.EOF for new: so New is reported although nobody
// else has the error, and Own is not.
func TestFrozenManySets(t *testing.T) {
	const maps = 18
	params := make([]string, maps)
	for i := range params {
		params[i] = fmt.Sprintf("p%d", i)
	}
	var lib strings.Builder
	lib.WriteString("package lib\n\nimport (\n\t\"io\"\n\t\"sync\"\n)\n\ntype E struct{ N int }\n\nfunc (*E) Error() string { return \"\" }\n\ntype T struct { Name string; m sync.Map }\n\n")
	for i := range maps {
		fmt.Fprintf(&lib, "func h%d(%s *sync.Map) {\n\tp0.Store(1, &E{})\n", i, strings.Join(params, ", "))
		for j := 1; j < maps; j++ {
			args := slices.Clone(params)
			args[j] = "p0"
			fmt.Fprintf(&lib, "\th%d(%s)\n", i+1, strings.Join(args, ", "))
		}
		fmt.Fprintf(&lib, "\th%d(%s)\n}\n\n", i+1, strings.Join(params, ", "))
	}
	fmt.Fprintf(&lib, "func h%d(%s *sync.Map) {}\n\n", maps, strings.Join(params, ", "))
	for name, first := range map[string]string{"New": "t.m.Store(0, io.EOF); ", "Own": ""} {
		fmt.Fprintf(&lib, "//gosree:frozen\nfunc %s() *T { t := &T{}; %svar a sync.Map; h0(&t.m%s); return t }\n\n", name, first, strings.Repeat(", &a", maps-1))
	}
	runGiven(t, lib.String(), frozenPairs("main", "\t\"lib\"\n", "", []frozenPair{{`s := lib.New()`, `_ = s.Name`, `_ = s.Name`}}, []frozenPair{{`s := lib.Own()`, `_ = s.Name`, `_ = s.Name`}}))
}

// TestFrozenErrorf: a constructor may make its errors by a function like errorf, as long as what that is given to print is
// new too, and no method of it keeps it.
func TestFrozenErrorf(t *testing.T) {
	const decls = `func errorf(f string, xs ...any) error { if len(xs) == 0 { return errors.New(f) }; return fmt.Errorf(f, xs...) }
func fresh() error { return &E{} }
func (t *T) errorf(f string, xs ...any) { t.c <- fmt.Errorf(f, xs...) }
func (t *T) both(f string, xs ...any) error { t.err = fmt.Errorf(f, xs...); return t.err }
func (t *T) store(f string, xs ...any) { t.m.Store("a", xs[0]); t.err = fmt.Errorf(f, xs...) }
func (t *T) scan(xs ...any) { _, t.err = fmt.Sscan("1", xs...) }
func keepf(e error, f string, xs ...any) error { Last = e; return fmt.Errorf(f, xs...) }

type own struct{ e *E }

func (o own) String() string { Last = o.e; return "" }

type sc struct{ t *T; e error }

func (s *sc) Scan(fmt.ScanState, rune) error { s.t.m.Store("a", s.e); return nil }

`
	runCtors(t, decls, []string{
		`t.err = errors.Unwrap(errorf("a: %w", e))`,
		`t.errorf("a: %w", e); t.err = errors.Unwrap(<-t.c)`,
		`t.store("a: %v", e)`,
		`f := t.errorf; f("a: %w", e); t.err = errors.Unwrap(<-t.c)`,
		`t.scan(&sc{t, e})`,
		`x := &E{}; t.x = x; t.errorf("a: %v", own{x})`,
		`x := &E{}; t.x = x; if errorf("a: %v", own{x}) == nil { t.Name = "a" }`,
		`x := &E{}; t.err = errors.Unwrap(keepf(x, "a: %w", x))`,
		`var x error = &E{}; t.errorf("a: %w", x); Last = x; t.err = x`,
	}, []string{
		`t.err = errorf("a: %s %d", t.Name, n)`,
		`t.errorf("a: %s %d", t.Name, n); t.errorf("b")`,
		`x := fresh(); t.errorf("a: %w", x); t.err = errorf("b: %w", x)`,
		`if t.both("a: %d", n) != nil { t.Name = "a" }`,
	}, nil)
}

// TestFrozenLocalComposite: what a constructor puts in its value may come out of a composite literal of its own.
func TestFrozenLocalComposite(t *testing.T) {
	const loop = `; for i, x := range l { if i == 0 { t.err = x } }`
	runCtors(t, `func set(l []error, e error) { l[0] = e }
func setAt(p *error, e error)   { *p = e }

type ent struct{ k string; e error }

`, []string{
		`l := []error{e}` + loop,
		`x := &E{}; Last = x; l := []error{x}` + loop,
		`l := []error{io.EOF}; l[0] = e` + loop,
		`l := []error{io.EOF}; u := l[:1]; u[0] = e` + loop,
		`l := []error{io.EOF}; func() { l[0] = e }()` + loop,
		`l := [][]error{{io.EOF}}; l[0][0] = e; for _, x := range l { t.err = x[0] }`,
		`for _, x := range []ent{{"a", e}} { t.m.Store(x.k, x.e) }`,
		`p := &atomic.Pointer[E]{}; p.Store(e.(*E)); t.p = *p`,
		`l := []error{io.EOF}; set(l, e)` + loop,
		`l := []error{io.EOF}; setAt(&l[0], e)` + loop,
		`l := []error{io.EOF}; copy(l, []error{e})` + loop,
		`l := []error{io.EOF}; _ = append(l[:0], e)` + loop,
		`l := []*ent{{"a", io.EOF}}; l[0].e = e; for _, x := range l { t.err = x.e }`,
		`t.pool = sync.Pool{New: func() any { return e }}; t.err, _ = t.pool.Get().(error)`,
	}, []string{
		`t.pool = sync.Pool{New: func() any { return new([64]byte) }}`,
		`t.err = nil; for _, x := range []error{io.EOF, errors.New("a")} { t.c <- x }`,
		`for _, x := range []ent{{"a", io.EOF}, {"b", &E{}}} { t.m.Store(x.k, x.e) }`,
		`l := []ent{{"a", io.EOF}, {"b", &E{}}}; for i := range l { t.c <- l[i].e }`,
	}, nil)
}

// notProvenNew are the constructors of testdata/frozen_plausible.txt that are reported although nobody shares anything with
// them: the proof that what they put in the value is new gives up (docs/DIRECTIVES.md, 2.9).
var notProvenNew = strings.Fields(`a_errw d_as d_unmarshal p_min parse_panic r_close tbl_sorted`)

// TestFrozenPlausible: race-free constructors that keep errors as parsers, validators and options do.
func TestFrozenPlausible(t *testing.T) {
	data, err := os.ReadFile("testdata/frozen_plausible.txt")
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(string(data), "\n-- ")[1:]
	_, prelude, _ := strings.Cut(parts[0], "\n")
	files, pkgs := map[string]string{}, []string{}
	for _, part := range parts[1:] {
		head, src, _ := strings.Cut(part, "\n")
		name := strings.TrimSuffix(head, " --")
		imports, src, _ := strings.Cut(strings.TrimPrefix(src, "// "), "\n")
		files["a_"+name+"/a.go"] = "package a\n\nimport (\n\t\"" + strings.ReplaceAll(imports, " ", "\"\n\t\"") + "\"\n)\n\n" + prelude + "\n" + src
		var lists [2][]frozenPair
		list := &lists[1]
		if slices.Contains(notProvenNew, name) {
			list = &lists[0]
		}
		*list = []frozenPair{{`s := a.New(2)`, `_ = s.Read()`, `a.Poke(); a.PokeX(); a.Hook(); _ = s.Read()`}}
		files[name+"/u.go"] = strings.NewReplacer("F0_0", "f", "F1_0", "f").Replace(frozenPairs("u", "\ta \"a_"+name+"\"\n", "", lists[0], lists[1]))
		// The answer is the same where the constructor is used in its own package.
		_, uses, _ := strings.Cut(files[name+"/u.go"], ")\n\n")
		files["in_"+name+"/a.go"] = files["a_"+name+"/a.go"] + "\n" + strings.ReplaceAll(uses, "a.", "")
		pkgs = append(pkgs, name, "in_"+name)
	}
	if len(pkgs) < 160 {
		t.Fatalf("found %d constructors", len(pkgs)/2)
	}
	dir, cleanup, err := analysistest.WriteFiles(files)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(onlyReads{noFacts{t}}, dir, ownership.Analyzer, pkgs...)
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
	other := strings.Contains(s, "unexpected diagnostic: SAFE00") && !strings.Contains(s, "variable s is used") ||
		strings.Contains(s, `diagnostic "SAFE003: composite literal is used`) // on the same line as one of s, which has to be there too
	if !other {
		t.T.Helper()
		t.noFacts.Errorf("%s", s)
	}
}

// TestFrozenPackageErrors: an error that a package variable has from errors.New ends nothing. One out of a list, a map or a
// struct of errors does, though nobody writes that, and so does what a goroutine of the constructor made or a registry has:
// it is not proved to be new.
func TestFrozenPackageErrors(t *testing.T) {
	runCtors(t, `var errA = errors.New("a")
var codes = []error{errA, errors.New("b"), io.EOF}
var byCode = map[int]error{1: errA}
var both = struct{ a, b error }{errA, errA}

type parser struct{ n int; e error }

func (p *parser) run() { p.n++; p.e = &E{p.n} }

type registry struct { mu sync.Mutex; all map[string]*parser }

var reg = &registry{all: map[string]*parser{}}

func (r *registry) get(k string) *parser { r.mu.Lock(); defer r.mu.Unlock(); return r.all[k] }
`, nil, []string{
		`t.err = errA`,
	}, []string{
		`t.err = codes[n%3]`,
		`t.err = byCode[n]`,
		`t.err = both.b`,
		`p := &parser{}; done := make(chan bool); go func() { p.run(); close(done) }(); <-done; t.err = p.e`,
		`if p := reg.get("a"); p != nil { t.err = p.e }`,
	})
	runCtors(t, `var current error = &E{}

func set() { current = io.EOF }
`, []string{`current = e; t.err = current`, `Last = e; t.err = Last`}, nil, nil)
}

// TestFrozenText: what is copied out of a parameter, and the text of an error, is new. Other and stored are reported
// all the same: where an error is wrapped all that fmt.Errorf is given has to be new, and a slice that a sync.Map holds is not
// proved to be.
func TestFrozenText(t *testing.T) {
	const lib = `package lib

import (
	"errors"
	"fmt"
	"sync"
)

type T struct {
	Err error
	m   sync.Map
}

func (t *T) Read() { if t.Err != nil { println(t.Err.Error()) }; v, _ := t.m.Load("a"); println(v != nil) }

type E struct{ N int; Body []byte; Names []string; Es []error }

func (e *E) Error() string { return "e" }

var Def error = &E{}

var ErrInit, ErrShared error

func init() { ErrInit, ErrShared = errors.New("a"), &E{} }

//gosree:frozen
func ByInit() *T { return &T{Err: ErrInit} }

//gosree:frozen
func Shared() *T { return &T{Err: ErrShared} }

func Poke() { if e, ok := Def.(*E); ok { e.N++ } }

func describe(name string, err error) error { return fmt.Errorf("%-8s 100%%: %v", name, err) }

//gosree:frozen
func Text(err error) *T { return &T{Err: fmt.Errorf("a: %v", err)} }

//gosree:frozen
func Said(err error) *T { return &T{Err: describe("a", err)} }

//gosree:frozen
func Global() *T { return &T{Err: fmt.Errorf("a: %s", Def)} }

//gosree:frozen
func Other(err error) *T { return &T{Err: fmt.Errorf("%w: %v", errors.New("a"), err)} }

//gosree:frozen
func Body(b []byte) *T { return &T{Err: &E{Body: append([]byte(nil), b...)}} }

//gosree:frozen
func Copied(names []string) *T {
	e := &E{Names: make([]string, len(names))}
	copy(e.Names, names)
	return &T{Err: e}
}

//gosree:frozen
func Stored(names []string) *T { t := &T{}; t.m.Store("a", append([]string{}, names...)); return t }

//gosree:frozen
func Wrapped(err error) *T { return &T{Err: fmt.Errorf("%v: %w", 1, err)} }

//gosree:frozen
func Indexed(err error) *T { return &T{Err: fmt.Errorf("%[2]d: %[1]w", err, 1)} }

//gosree:frozen
func Errors(es []error) *T { return &T{Err: &E{Es: append([]error(nil), es...)}} }
`
	const main = `package main

import (
	"errors"
	"sync"

	"lib"
)

func text()   { var wg sync.WaitGroup; s := lib.Text(errors.New("a")); wg.Go(func() { s.Read() }); s.Read(); wg.Wait() }
func said()   { var wg sync.WaitGroup; s := lib.Said(errors.New("a")); wg.Go(func() { s.Read() }); s.Read(); wg.Wait() }
func global() { var wg sync.WaitGroup; s := lib.Global(); wg.Go(func() { s.Read() }); s.Read(); wg.Wait() }
func other()  { var wg sync.WaitGroup; s := lib.Other(errors.New("a")); wg.Go(func() { s.Read() }); s.Read(); wg.Wait() } // want "SAFE003"
func byInit() { var wg sync.WaitGroup; s := lib.ByInit(); wg.Go(func() { s.Read() }); s.Read(); wg.Wait() }
func shared() { var wg sync.WaitGroup; s := lib.Shared(); wg.Go(func() { s.Read() }); s.Read(); wg.Wait() } // want "SAFE003"
func body()   { var wg sync.WaitGroup; s := lib.Body([]byte("a")); wg.Go(func() { s.Read() }); s.Read(); wg.Wait() }
func copied() { var wg sync.WaitGroup; s := lib.Copied([]string{"a"}); wg.Go(func() { s.Read() }); s.Read(); wg.Wait() }
func stored() { var wg sync.WaitGroup; s := lib.Stored([]string{"a"}); wg.Go(func() { s.Read() }); s.Read(); wg.Wait() } // want "SAFE003"

func wrapped(e error) { var wg sync.WaitGroup; s := lib.Wrapped(e); wg.Go(func() { s.Read() }); s.Read(); wg.Wait() } // want "SAFE003"
func indexed(e error) { var wg sync.WaitGroup; s := lib.Indexed(e); wg.Go(func() { s.Read() }); s.Read(); wg.Wait() } // want "SAFE003"
func list(e error)    { var wg sync.WaitGroup; s := lib.Errors([]error{e}); wg.Go(func() { s.Read() }); s.Read(); wg.Wait() } // want "SAFE003"
`
	runGiven(t, lib, main)
}

// Printing a slice of a frozen value reads it. A method that package fmt calls may do more.
func TestPrintedPartOfFrozen(t *testing.T) {
	checkPackages(t, map[string]string{
		"lib/lib.go": `package lib

type Mark struct{ N int }

func (m *Mark) String() string { m.N++; return "" }

type Rules struct {
	By    map[string][]int
	Marks []*Mark
}

//gosree:frozen
func Parse(lines []string) *Rules {
	r := &Rules{By: map[string][]int{}, Marks: []*Mark{{}}}
	for i, l := range lines {
		r.By[l] = append(r.By[l], i)
	}
	return r
}
`,
		"use/use.go": `package use

import (
	"fmt"
	"io"
	"lib"
)

func show(r *lib.Rules, w io.Writer) { fmt.Fprintln(w, len(r.By), r.By["1"]) }

func reads() {
	r := lib.Parse([]string{"1"})
	go func() { show(r, io.Discard) }()
	go func() { show(r, io.Discard) }()
}

func marks(r *lib.Rules, w io.Writer) { fmt.Fprintln(w, r.Marks) }

func writes() {
	r := lib.Parse([]string{"1"})
	go func() { marks(r, io.Discard) }()
	go func() { marks(r, io.Discard) }() // want "SAFE003"
}
`,
	}, "use")
}
