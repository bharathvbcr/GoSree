package sharedstd

import (
	"fmt"
	"go/ast"
	"go/types"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"
	"golang.org/x/tools/go/packages"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

func writeModule(t *testing.T, files map[string]string) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range files {
		name = filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func config(dir string, env ...string) *packages.Config {
	return &packages.Config{Mode: needAll, Dir: dir, Tests: true,
		Env: append(os.Environ(), append([]string{"GO111MODULE=on", "GOFLAGS=-mod=mod", "GOPROXY=off", "GOWORK=off"}, env...)...)}
}

const handler = `package p

import "net/http"

type h struct{ n int }

func (h *h) ServeHTTP(http.ResponseWriter, *http.Request) { h.n++ }

func Register(m *http.ServeMux) { m.Handle("/", &h{}) }
`

const racy = `package p

import "sync"

type h struct{ n int }

func Send(wg *sync.WaitGroup, c chan *h) {
	x := &h{}
	c <- x
	x.n++
}
`

// TestSameAsPackageChecker compares with packages.Load and checker.Analyze for programs that differ
// in what decides how they are built.
func TestSameAsPackageChecker(t *testing.T) {
	type testCase struct {
		name  string
		files map[string]string
		env   []string
		bad   bool // the program has errors
	}
	// There is no darwin/386.
	sizes := testCase{
		name: "sizes", env: []string{"GOOS=linux", "GOARCH=386", "CGO_ENABLED=0"}, files: map[string]string{
			"go.mod": "module m\n\ngo 1.27\n", "p/p.go": racy,
			"p/s.go": "package p\n\nimport \"unsafe\"\n\nvar _ [unsafe.Sizeof(uintptr(0)) - 4]int = [0]int{}\n",
		},
	}
	for _, c := range []testCase{
		{name: "module", files: map[string]string{
			"go.mod": "module m\n\ngo 1.27\n", "p/p.go": handler,
			"q/q.go": "package q\n\nimport (\n\t\"net/http\"\n\n\t\"m/p\"\n)\n\nfunc F(m *http.ServeMux) { p.Register(m) }\n",
		}},
		{name: "tests", files: map[string]string{
			"go.mod": "module m\n\ngo 1.27\n", "p/p.go": racy,
			"p/p_test.go": "package p\n\nimport \"testing\"\n\nfunc TestIt(t *testing.T) { Send(nil, make(chan *h, 1)) }\n",
			"p/x_test.go": "package p_test\n\nimport (\n\t\"testing\"\n\n\t\"m/p\"\n)\n\nfunc TestOut(t *testing.T) { p.Send(nil, nil) }\n",
		}},
		{name: "build tag", env: []string{"GOFLAGS=-mod=mod -tags=other"}, files: map[string]string{
			"go.mod": "module m\n\ngo 1.27\n",
			"p/a.go": "//go:build !other\n\npackage p\n\nfunc F() {}\n", "p/b.go": "//go:build other\n\n" + racy,
		}},
		{name: "other system", env: []string{"GOOS=windows", "GOARCH=386", "CGO_ENABLED=0"}, files: map[string]string{
			"go.mod": "module m\n\ngo 1.27\n", "p/p.go": racy,
			"p/p_windows.go": "package p\n\nimport \"syscall\"\n\nvar _ syscall.Handle\n",
		}},
		sizes,
		{name: "old language", files: map[string]string{
			"go.mod": "module m\n\ngo 1.17\n", "p/p.go": "package p\n\nfunc F[T any](T) {}\n",
		}, bad: true},
		{name: "type error", files: map[string]string{
			"go.mod": "module m\n\ngo 1.27\n", "p/p.go": racy + "\nvar x int = \"\"\n",
		}, bad: true},
		{name: "missing import", files: map[string]string{
			"go.mod": "module m\n\ngo 1.27\n", "p/p.go": "package p\n\nimport _ \"m/none\"\n",
		}, bad: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := config(writeModule(t, c.files), c.env...)
			pkgs, err := Load(cfg, "./...")
			if err != nil {
				t.Fatal(err)
			}
			want, err := packages.Load(cfg, "./...")
			if err != nil {
				t.Fatal(err)
			}
			if n := packages.PrintErrors(pkgs); (n > 0) != c.bad {
				t.Fatalf("%d errors, want some: %v", n, c.bad)
			}
			as := []*analysis.Analyzer{annot.Analyzer, ownership.Analyzer}
			g, err := Analyze(as, pkgs, nil)
			if err != nil {
				t.Fatal(err)
			}
			same, err := compare(as, want, g)
			if err != nil {
				t.Fatal(err)
			}
			t.Log(same)
		})
	}
	t.Run("sizes_darwin_host", func(t *testing.T) {
		t.Setenv("GOOS", "darwin")
		cfg := config(writeModule(t, sizes.files), sizes.env...)
		pkgs, err := Load(cfg, "./...")
		if err != nil {
			t.Fatal(err)
		}
		if n := packages.PrintErrors(pkgs); n != 0 {
			t.Fatalf("%d errors, want 0", n)
		}
	})
}

type complaints []string

func (c *complaints) Errorf(format string, args ...any) {
	*c = append(*c, fmt.Sprintf(format, args...))
}

// TestRunComplainsAsAnalysistest: a finding without a want comment, a want comment without a finding,
// one that does not match and a program that does not compile are all reported, in the same words.
func TestRunComplainsAsAnalysistest(t *testing.T) {
	const send = "package p\n\ntype box struct{ n int }\n\nfunc F(c chan *box) {\n\tx := &box{}\n\tc <- x\n\tx.n++ %s\n}\n%s"
	for name, src := range map[string]string{
		"unexpected": fmt.Sprintf(send, "", ""),
		"mismatched": fmt.Sprintf(send, "// want `SAFE999`", ""),
		"surplus":    fmt.Sprintf(send, "", "\nvar v int // want `SAFE003`\n"),
		"malformed":  fmt.Sprintf(send, "// want (", ""),
		"type error": fmt.Sprintf(send, "", "\nvar v int = \"\"\n"),
	} {
		t.Run(name, func(t *testing.T) {
			dir, cleanup, err := analysistest.WriteFiles(map[string]string{"p/p.go": src})
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			var got, want complaints
			Run(&got, dir, ownership.Analyzer, "p", "q")
			analysistest.Run(&want, dir, ownership.Analyzer, "p", "q")
			if len(want) == 0 || !slices.Equal(got, want) {
				t.Errorf("with a package that is not there\ngot  %q\nwant %q", got, want)
			}
			got, want = nil, nil
			Run(&got, dir, ownership.Analyzer, "p")
			analysistest.Run(&want, dir, ownership.Analyzer, "p")
			if len(want) == 0 || !slices.Equal(got, want) {
				t.Errorf("got  %q\nwant %q", got, want)
			}
		})
	}
}

// calls counts the runs of the analyzer that counter returns, by package.
type calls struct {
	mu sync.Mutex
	n  map[string]int
}

type nameFact struct{ Names []string }

func (*nameFact) AFact() {}

func counter(c *calls) *analysis.Analyzer {
	return &analysis.Analyzer{Name: "counter", Doc: "counter", FactTypes: []analysis.Fact{new(nameFact)},
		Run: func(pass *analysis.Pass) (any, error) {
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.n == nil {
				c.n = map[string]int{}
			}
			c.n[pass.Pkg.Path()]++
			pass.ExportPackageFact(&nameFact{Names: []string{pass.Pkg.Name()}})
			return nil, nil
		}}
}

func loadUser(t *testing.T) []*packages.Package {
	t.Helper()
	pkgs, err := Load(config(writeModule(t, map[string]string{
		"go.mod": "module m\n\ngo 1.27\n", "p/p.go": "package p\n\nimport \"strings\"\n\nvar _ = strings.ToUpper\n",
	})), "./...")
	if err != nil || packages.PrintErrors(pkgs) > 0 {
		t.Fatal(err)
	}
	return pkgs
}

// withState runs f with the analyzers' state given by get.
func withState(get func() (string, bool), f func()) {
	was := state
	state = get
	defer func() { state = was }()
	f()
}

// TestStandardLibraryRunsOncePerState: results are kept for programs analysed under the same limits,
// and for no others.
func TestStandardLibraryRunsOncePerState(t *testing.T) {
	var c calls
	a := counter(&c)
	analyze := func(key string, share bool) {
		t.Helper()
		withState(func() (string, bool) { return key, share }, func() {
			if _, err := Analyze([]*analysis.Analyzer{a}, loadUser(t), nil); err != nil {
				t.Fatal(err)
			}
		})
	}
	for i, step := range []struct {
		key   string
		share bool
		want  int
	}{
		{"", true, 1}, {"", true, 1}, {"limit 8", true, 2}, {"limit 8", true, 2}, {"limit 9", true, 3},
		{"", true, 3}, {"limit 8", true, 4}, {"", false, 5}, {"", false, 6}, {"", true, 6},
	} {
		analyze(step.key, step.share)
		if got := c.n["strings"]; got != step.want {
			t.Fatalf("step %d: strings was analysed %d times, want %d", i, got, step.want)
		}
		if got := c.n["m/p"]; got != i+1 {
			t.Fatalf("step %d: the program was analysed %d times", i, got)
		}
	}
}

type halfFact struct{ Kept, Lost string }

func (*halfFact) AFact() {}

func (f *halfFact) GobEncode() ([]byte, error) { return []byte(f.Kept), nil }

func (f *halfFact) GobDecode(b []byte) error { f.Kept = string(b); return nil }

type unsteadyFact struct{ N int }

var unsteady byte

func (*unsteadyFact) AFact() {}

func (*unsteadyFact) GobEncode() ([]byte, error) { unsteady++; return []byte{unsteady}, nil }

func (*unsteadyFact) GobDecode([]byte) error { return nil }

// onceFact is lost when it is encoded after it was decoded.
type onceFact struct{ decoded bool }

func (*onceFact) AFact() {}
func (f *onceFact) GobEncode() ([]byte, error) {
	if f.decoded {
		return nil, nil
	}
	return []byte{1}, nil
}
func (f *onceFact) GobDecode([]byte) error { f.decoded = true; return nil }

// TestFactsAreEncoded: an importer gets what gob gives back, and an encoding that differs from one
// time to the next is refused.
func TestFactsAreEncoded(t *testing.T) {
	var got halfFact
	half := &analysis.Analyzer{Name: "half", Doc: "half", FactTypes: []analysis.Fact{new(halfFact)},
		Run: func(pass *analysis.Pass) (any, error) {
			if pass.Pkg.Path() == "m/p" {
				pass.ImportObjectFact(pass.Pkg.Imports()[0].Scope().Lookup("ToUpper"), &got)
			}
			if o := pass.Pkg.Scope().Lookup("ToUpper"); o != nil {
				pass.ExportObjectFact(o, &halfFact{Kept: "kept", Lost: "lost"})
			}
			return nil, nil
		}}
	if _, err := Analyze([]*analysis.Analyzer{half}, loadUser(t), nil); err != nil {
		t.Fatal(err)
	}
	if want := (halfFact{Kept: "kept"}); got != want {
		t.Errorf("imported %+v, want %+v", got, want)
	}
	if _, err := roundTrip(new(unsteadyFact)); err == nil || !strings.Contains(err.Error(), "nondeterministic") {
		t.Errorf("a fact encoded differently each time: %v", err)
	}
	if _, err := roundTrip(new(onceFact)); err == nil || !strings.Contains(err.Error(), "once decoded") {
		t.Errorf("a fact lost when it is encoded again: got error %v", err)
	}
}

// TestFactsReach: as in package checker, a function's fact reaches direct importers only, and a
// method's goes further.
func TestFactsReach(t *testing.T) {
	a := &analysis.Analyzer{Name: "reach", Doc: "reach", FactTypes: []analysis.Fact{new(nameFact)},
		Run: func(pass *analysis.Pass) (any, error) {
			for id, obj := range pass.TypesInfo.Defs {
				switch obj := obj.(type) {
				case *types.Func, *types.TypeName:
					pass.ExportObjectFact(obj, &nameFact{Names: []string{id.Name}})
				case *types.Var:
					if !obj.IsField() && obj.Parent() == pass.Pkg.Scope() && ast.IsExported(id.Name) {
						pass.ExportObjectFact(obj, &nameFact{Names: []string{id.Name}})
					}
				}
			}
			return nil, nil
		}}
	cfg := config(writeModule(t, map[string]string{
		"go.mod": "module m\n\ngo 1.27\n",
		"a/a.go": "package a\n\nimport \"bytes\"\n\ntype T struct{ bytes.Buffer }\n\nvar V int\n\nfunc F() {}\n\nfunc f() {}\n\nfunc (T) M() { f() }\n",
		"b/b.go": "package b\n\nimport \"m/a\"\n\nvar W a.T\n",
		"c/c.go": "package c\n\nimport \"m/b\"\n\nfunc G() { b.W.M() }\n",
	}))
	pkgs, err := Load(cfg, "./...")
	if err != nil {
		t.Fatal(err)
	}
	want, err := packages.Load(cfg, "./...")
	if err != nil {
		t.Fatal(err)
	}
	g, err := Analyze([]*analysis.Analyzer{a}, pkgs, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := compare([]*analysis.Analyzer{a}, want, g); err != nil {
		t.Error(err)
	}
	// ObjectFact must agree with AllObjectFacts, which compare looked at.
	for _, act := range g.Roots {
		all := map[types.Object]bool{}
		for _, f := range act.AllObjectFacts() {
			all[f.Object] = true
		}
		for _, other := range g.Roots {
			for _, obj := range other.Package.TypesInfo.Defs {
				if obj != nil && obj.Pkg() != nil && act.ObjectFact(obj, new(nameFact)) != all[obj] {
					t.Errorf("%v: ObjectFact(%v) is %v", act, obj, !all[obj])
				}
			}
		}
	}
}

// TestCheckKept: a kept fact that an importer writes to is noticed.
func TestCheckKept(t *testing.T) {
	var c calls
	a := counter(&c)
	run := a.Run
	write := false
	a.Run = func(pass *analysis.Pass) (any, error) {
		if write {
			var f nameFact
			if !pass.ImportPackageFact(pass.Pkg.Imports()[0], &f) || !reflect.DeepEqual(f.Names, []string{"strings"}) {
				return nil, fmt.Errorf("imported %+v", f)
			}
			f.Names[0] = "changed"
			defer func() { f.Names[0] = "strings" }()
			if err := CheckKept(); err == nil || !strings.Contains(err.Error(), "nameFact") {
				t.Errorf("CheckKept after a write: %v", err)
			}
		}
		return run(pass)
	}
	for range 2 {
		if g, err := Analyze([]*analysis.Analyzer{a}, loadUser(t), nil); err != nil || g.Roots[0].Err != nil {
			t.Fatal(err, g.Roots[0].Err)
		}
		if err := CheckKept(); err != nil {
			t.Error(err)
		}
		write = true
	}
}
