package stress_test

// Scale, complexity and determinism of the analyzers themselves. Programs are generated at test time
// into a temporary module (nothing generated is committed), loaded once, and analysed with the CLI's
// analyzer set through the same go/analysis checker the multichecker uses. Only checker.Analyze is
// timed, never loading; each size is the minimum of several runs, and each shape is measured at
// three sizes so its growth exponent can be read. Other programs on the machine must not count, so the
// time is the CPU time of this process where the system reports it (cputime_unix_test.go). The
// assertions are on the RATIO between sizes, with a wide margin, and every timing test is skipped in
// -short mode.
//
//	go test ./tests/stress -run TestScale -v                       committed sizes
//	GOSREE_SCALE_EXPLORE=4 go test ./tests/stress -run TestScaleExplore -v -timeout 60m
//	                                                               sizes x4, logs the table only

import (
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/analysis/passes/buildssa"
	"golang.org/x/tools/go/packages"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/passes/errcheck"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

// scaleKnownBug records a measured blowup that is present today; once it is gone the test fails and
// asks for the assertion to be flipped.
func scaleKnownBug(t *testing.T, id, what string, present bool) {
	t.Helper()
	if present {
		t.Logf("KNOWN BUG %s (still present): %s", id, what)
		return
	}
	t.Errorf("%s appears fixed: flip this assertion (%s)", id, what)
}

// scaleModule writes a module named scaletest holding files and returns its directory.
func scaleModule(t *testing.T, files map[string]string) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	files["go.mod"] = "module scaletest\n\ngo 1.27\n"
	vetWrite(t, dir, files)
	return dir
}

// scaleLoad loads every package of the module at dir, failing on any load or type error.
func scaleLoad(t *testing.T, dir string) []*packages.Package {
	t.Helper()
	cfg := &packages.Config{
		Mode: stressLoadMode,
		Dir:  dir,
		Env: append(os.Environ(),
			"GO111MODULE=on", "GOFLAGS=-mod=mod", "GOPROXY=off", "GOWORK=off", "GOTOOLCHAIN=local"),
	}
	pkgs, err := packages.Load(cfg, "./...")
	if err != nil {
		t.Fatalf("loading: %v", err)
	}
	bad := false
	packages.Visit(pkgs, nil, func(p *packages.Package) {
		for _, e := range p.Errors {
			t.Errorf("%s: %v", p.PkgPath, e)
			bad = true
		}
	})
	if bad || len(pkgs) == 0 {
		t.FailNow()
	}
	return pkgs
}

// scaleRun is one analysis run.
type scaleRun struct {
	dur        time.Duration // processTime
	alloc      uint64        // bytes allocated during the run (MemStats.TotalAlloc delta): volume, not peak
	diags      int
	budgetCuts int
	errors     []string
	graph      *checker.Graph
}

func scaleAnalyze(t *testing.T, as []*analysis.Analyzer, pkgs []*packages.Package, opts *checker.Options) scaleRun {
	t.Helper()
	var budgetCuts atomic.Int64
	stop := ownership.ObserveBudgets(func(_ string, m ownership.BudgetMetrics) {
		budgetCuts.Add(int64(m.TotalCuts()))
	})
	defer stop()
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := processTime()
	g, err := checker.Analyze(as, pkgs, opts)
	d := processTime() - start
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatalf("checker.Analyze: %v", err)
	}
	r := scaleRun{dur: d, alloc: after.TotalAlloc - before.TotalAlloc, budgetCuts: int(budgetCuts.Load()), graph: g}
	for act := range g.All() {
		if act.Err != nil {
			r.errors = append(r.errors, fmt.Sprintf("%s: %v", act, act.Err))
		}
	}
	for _, act := range g.Roots {
		if act.Err == nil {
			r.diags += len(act.Diagnostics)
		}
	}
	slices.Sort(r.errors)
	return r
}

// scaleMin runs the analysis reps times and keeps the fastest run (allocation volume of that run).
func scaleMin(t *testing.T, as []*analysis.Analyzer, pkgs []*packages.Package, reps int) scaleRun {
	t.Helper()
	var best scaleRun
	for i := range reps {
		r := scaleAnalyze(t, as, pkgs, nil)
		if len(r.errors) > 0 {
			t.Fatalf("analysis failed:\n%s", strings.Join(r.errors, "\n"))
		}
		if i == 0 || r.dur < best.dur {
			best = r
		}
	}
	return best
}

// scaleShape is a program family of size n.
type scaleShape struct {
	name  string
	sizes []int // committed sizes, increasing; the last two are compared
	gen   func(n int) map[string]string
	// maxRatio bounds t(last)/t(previous) (time above the empty-program baseline). Linear growth over a
	// doubling gives about 2; the margin absorbs noise.
	maxRatio float64
	// knownBug, when set, records that this shape grows super-linearly today: the test asserts the
	// exponent is at least knownExp instead of bounding the ratio.
	knownBug string
	knownExp float64
}

const scalePrelude = "package p\n\ntype Job struct {\n\tID   int\n\tNext *Job\n}\n\nvar sink *Job\n\n"

func scaleOne(body string) map[string]string {
	return map[string]string{"p/p.go": scalePrelude + body}
}

// scaleHandovers returns a program that hands jobs over to a pool of a third package, whose goroutine uses another field
// of them than the program, and one that does race.
// The two other packages take most of the time, and that does not grow: hence the low maxRatio of these shapes.
func scaleHandovers(params string, n int, before string, turn func(i int) string, after string) map[string]string {
	var b strings.Builder
	b.WriteString("package p\n\nimport (\n\t\"scaletest/lib\"\n\t\"scaletest/own\"\n)\n\n")
	b.WriteString("func G() {\n\tj, p := &lib.J{}, &own.Pool{}\n\tlib.Put(p, j)\n\tj.N++\n}\n\n")
	fmt.Fprintf(&b, "func F(%s) {\n\tj, p := &lib.J{}, &own.Pool{}\n%s", params, before)
	for i := range n {
		b.WriteString(turn(i))
	}
	b.WriteString(after + "}\n")
	return map[string]string{
		"p/p.go":     b.String(),
		"lib/lib.go": "package lib\n\ntype J struct{ N, M int }\n\ntype Putter interface{ Put(j *J) }\n\nfunc Put(p Putter, j *J) { p.Put(j) }\n",
		"own/own.go": "package own\n\nimport (\n\t\"sync\"\n\n\t\"scaletest/lib\"\n)\n\ntype Pool struct{ WG sync.WaitGroup }\n\nfunc (p *Pool) Put(j *lib.J) {\n\tp.WG.Add(1)\n\tgo func() {\n\t\tdefer p.WG.Done()\n\t\tj.N++\n\t}()\n}\n",
	}
}

func scaleShapes() []scaleShape {
	return []scaleShape{
		// N layers of 4 pointer variables, each holding the address of every variable one layer
		// down, over a called function variable. The walk of a pointer variable an address is kept
		// in started afresh for each, so the work grew about threefold per layer (28 s at 10 layers,
		// 92 s at 11, on a loaded machine) until the walks shared one budget (cellWalkBudget).
		{name: "N layers of pointer variables over a called function variable", sizes: []int{6, 9, 12}, maxRatio: 6, gen: func(n int) map[string]string {
			var b strings.Builder
			b.WriteString("import \"sync\"\n\ntype S struct {\n\tmu sync.Mutex\n\t//gosree:guarded_by mu\n\tn int\n}\n\nfunc nop(*S) {}\n\nfunc (s *S) m() {\n\tf := nop\n")
			prev := []string{"f"}
			typ := "func(*S)"
			for layer := range n {
				typ = "*" + typ
				var cur []string
				for i := range 4 {
					name := fmt.Sprintf("v%d_%d", layer, i)
					cur = append(cur, name)
					fmt.Fprintf(&b, "\tvar %s %s\n", name, typ)
					for _, p := range prev {
						fmt.Fprintf(&b, "\t%s = &%s\n", name, p)
					}
				}
				prev = cur
			}
			b.WriteString("\tfunc() {\n")
			for _, p := range prev {
				fmt.Fprintf(&b, "\t\t_ = %s\n", p)
			}
			b.WriteString("\t}()\n\ts.mu.Lock()\n\tf(s)\n\ts.n++\n\ts.mu.Unlock()\n}\n")
			return map[string]string{"p/p.go": "package p\n\n" + b.String()}
		}},
		{name: "send/use pairs in one function", sizes: []int{100, 200, 400}, maxRatio: 10, gen: func(n int) map[string]string {
			var b strings.Builder
			b.WriteString("func F(ch chan *Job) {\n")
			for i := range n {
				fmt.Fprintf(&b, "\tj%d := &Job{}\n\tch <- j%d\n\tj%d.ID = 1\n", i, i, i)
			}
			b.WriteString("}\n")
			return scaleOne(b.String())
		}},
		{name: "one value sent and used N times", sizes: []int{100, 200, 400}, maxRatio: 10, gen: func(n int) map[string]string {
			var b strings.Builder
			b.WriteString("func F(ch chan *Job) {\n\tj := &Job{}\n")
			for i := range n {
				fmt.Fprintf(&b, "\tch <- j\n\tj.ID = %d\n", i)
			}
			b.WriteString("}\n")
			return scaleOne(b.String())
		}},
		{name: "alias chain a1->a0 ... aN->aN-1", sizes: []int{100, 200, 400}, maxRatio: 10, gen: func(n int) map[string]string {
			var b strings.Builder
			b.WriteString("func F(ch chan *Job) {\n\ta0 := &Job{}\n")
			for i := 1; i <= n; i++ {
				fmt.Fprintf(&b, "\ta%d := &Job{Next: a%d}\n", i, i-1)
			}
			fmt.Fprintf(&b, "\tch <- a%d\n\ta0.ID = 1\n}\n", n)
			return scaleOne(b.String())
		}},
		{name: "closures nested N deep", sizes: []int{50, 100, 200}, maxRatio: 10, gen: func(n int) map[string]string {
			var b strings.Builder
			b.WriteString("func F(ch chan *Job) {\n\tj := &Job{}\n")
			for range n {
				b.WriteString("\tfunc() {\n")
			}
			b.WriteString("\tch <- j\n")
			for range n {
				b.WriteString("\t}()\n")
			}
			b.WriteString("\tj.ID = 1\n}\n")
			return scaleOne(b.String())
		}},
		{name: "N goroutines each capturing 10 variables", sizes: []int{50, 100, 200}, maxRatio: 10, gen: func(n int) map[string]string {
			var b strings.Builder
			b.WriteString("func F() {\n")
			for i := range n {
				for k := range 10 {
					fmt.Fprintf(&b, "\tv%d_%d := &Job{}\n", i, k)
				}
				b.WriteString("\tgo func() {\n")
				for k := range 10 {
					fmt.Fprintf(&b, "\t\tv%d_%d.ID++\n", i, k)
				}
				b.WriteString("\t}()\n")
				fmt.Fprintf(&b, "\tv%d_0.ID = 1\n", i)
			}
			b.WriteString("}\n")
			return scaleOne(b.String())
		}},
		{name: "call chain, caller declared first", sizes: []int{100, 200, 400}, maxRatio: 10, gen: func(n int) map[string]string {
			return scaleOne(scaleChain(n, false))
		}},
		{name: "call chain, callee declared first", sizes: []int{100, 200, 400}, maxRatio: 10, gen: func(n int) map[string]string {
			return scaleOne(scaleChain(n, true))
		}},
		{name: "SCC of N mutually recursive functions", sizes: []int{100, 200, 400}, maxRatio: 10, gen: func(n int) map[string]string {
			var b strings.Builder
			for i := range n {
				fmt.Fprintf(&b, "func F%d(j *Job, k int) {\n\tif k > 0 {\n\t\tF%d(j, k-1)\n\t}\n", i, (i+1)%n)
				if i == n-1 {
					b.WriteString("\tsink = j\n")
				}
				b.WriteString("}\n")
			}
			b.WriteString("func Use(ch chan *Job) {\n\tj := &Job{}\n\tF0(j, 3)\n\tch <- j\n}\n")
			return scaleOne(b.String())
		}},
		{name: "N live //gosree:mut borrows", sizes: []int{100, 200, 400}, maxRatio: 10, gen: func(n int) map[string]string {
			var b strings.Builder
			b.WriteString("func F() int {\n")
			for i := range n {
				fmt.Fprintf(&b, "\tx%d := %d\n\t//gosree:mut\n\tp%d := &x%d\n", i, i, i, i)
			}
			b.WriteString("\ts := 0\n")
			for i := range n {
				fmt.Fprintf(&b, "\ts += *p%d\n", i)
			}
			b.WriteString("\treturn s\n}\n")
			return scaleOne(b.String())
		}},
		{name: "struct with N pointer fields", sizes: []int{100, 200, 400}, maxRatio: 10, gen: func(n int) map[string]string {
			var b strings.Builder
			b.WriteString("type Big struct {\n")
			for i := range n {
				fmt.Fprintf(&b, "\tF%d *Job\n", i)
			}
			b.WriteString("}\n\nfunc F(ch chan *Big) {\n\tb := &Big{}\n")
			for i := range n {
				fmt.Fprintf(&b, "\tb.F%d = &Job{}\n", i)
			}
			b.WriteString("\tch <- b\n")
			for i := range n {
				fmt.Fprintf(&b, "\tb.F%d.ID = 1\n", i)
			}
			b.WriteString("}\n")
			return scaleOne(b.String())
		}},
		{name: "N sequential if/else diamonds", sizes: []int{25, 50, 100}, maxRatio: 10, gen: func(n int) map[string]string {
			var b strings.Builder
			b.WriteString("func F(ch chan *Job, c []bool) {\n\tj := &Job{}\n\tk := &Job{}\n")
			for i := range n {
				fmt.Fprintf(&b, "\tif c[%d] {\n\t\tch <- j\n\t} else {\n\t\tk.ID++\n\t\tk = &Job{Next: j}\n\t}\n", i)
			}
			b.WriteString("\tj.ID = 1\n\tk.ID = 2\n}\n")
			return scaleOne(b.String())
		}},
		{name: "N guarded fields with N lock/unlock pairs", sizes: []int{100, 200, 400}, maxRatio: 10, gen: func(n int) map[string]string {
			var b strings.Builder
			b.WriteString("import \"sync\"\n\ntype G struct {\n\tmu sync.Mutex\n")
			for i := range n {
				fmt.Fprintf(&b, "\t//gosree:guarded_by mu\n\tf%d int\n", i)
			}
			b.WriteString("}\n\nfunc (g *G) F() {\n")
			for i := range n {
				fmt.Fprintf(&b, "\tg.mu.Lock()\n\tg.f%d++\n\tg.mu.Unlock()\n", i)
			}
			b.WriteString("\tg.f0 = 1\n}\n")
			return map[string]string{"p/p.go": strings.Replace(scalePrelude, "\n\ntype Job", "\n\n"+b.String()+"\ntype Job", 1)}
		}},
		{name: "expression tree N deep", sizes: []int{100, 200, 400}, maxRatio: 10, gen: func(n int) map[string]string {
			var b strings.Builder
			b.WriteString("func id(j *Job) *Job { return j }\n\nfunc F(ch chan *Job) {\n\tj := &Job{}\n\tk := ")
			b.WriteString(strings.Repeat("id(", n) + "j" + strings.Repeat(")", n))
			b.WriteString("\n\tch <- k\n\tj.ID = 1\n}\n")
			return scaleOne(b.String())
		}},
		{name: "N hand-overs, each under a condition of its own", sizes: []int{100, 200, 400}, maxRatio: 3, gen: func(n int) map[string]string {
			return scaleHandovers("a []bool", n, "", func(i int) string {
				return fmt.Sprintf("\tif a[%d] {\n\t\tlib.Put(p, j)\n\t}\n\tif a[%d] {\n\t\tj.M++\n\t}\n", i, i+n)
			}, "")
		}},
		{name: "N hand-overs in the cases of a switch in a loop", sizes: []int{100, 200, 400}, maxRatio: 3, gen: func(n int) map[string]string {
			return scaleHandovers("k int", n, "\tfor {\n\tswitch k {\n", func(i int) string {
				return fmt.Sprintf("\tcase %d:\n\t\tlib.Put(p, j)\n\tcase %d:\n\t\tj.M++\n", i, i+n)
			}, "\t}\n\t}\n")
		}},
		{name: "N hand-overs of what one field holds", sizes: []int{100, 200, 400}, maxRatio: 3, gen: func(n int) map[string]string {
			return scaleHandovers("s *struct{ j *lib.J }", n, "\t_ = j\n", func(int) string {
				return "\tlib.Put(p, s.j)\n\ts.j.M++\n"
			}, "")
		}},
		{name: "N packages in an import chain", sizes: []int{20, 40, 80}, maxRatio: 10, gen: func(n int) map[string]string {
			files := map[string]string{}
			for i := range n {
				var b strings.Builder
				fmt.Fprintf(&b, "package p%d\n\n", i)
				if i > 0 {
					fmt.Fprintf(&b, "import \"scaletest/p%d\"\n\n", i-1)
					fmt.Fprintf(&b, "type Job = p%d.Job\n\nfunc Keep(j *Job) { p%d.Keep(j) }\n\n", i-1, i-1)
					b.WriteString("func Use(ch chan *Job) {\n\tj := &Job{}\n\tKeep(j)\n\tch <- j\n}\n")
				} else {
					b.WriteString("type Job struct{ ID int }\n\nvar kept *Job\n\nfunc Keep(j *Job) { kept = j }\n")
				}
				files[fmt.Sprintf("p%d/p.go", i)] = b.String()
			}
			return files
		}},
		{name: "N //gosree:unsafe scopes each muting a finding", sizes: []int{100, 200, 400}, maxRatio: 10, gen: func(n int) map[string]string {
			var b strings.Builder
			for i := range n {
				fmt.Fprintf(&b, "func F%d(ch chan *Job) {\n\tj := &Job{}\n\tch <- j\n\t//gosree:unsafe(SAFE003) scale test\n\tj.ID = 1\n}\n\n", i)
			}
			return scaleOne(b.String())
		}},
		{name: "slice literal of N pointer elements", sizes: []int{500, 1000, 2000}, maxRatio: 10, gen: func(n int) map[string]string {
			return scaleOne("func Lit(ch chan []*Job) {\n\tjs := []*Job{" + strings.Repeat("{}, ", n) + "}\n\tch <- js\n\tjs[0].ID = 1\n}\n")
		}},
		// The next five shapes each stretch one walk that used to stop at a fixed size (64 values, 32
		// steps, five assignments) and now runs to its end: what it costs to finish must not blow up.
		{name: "imm field sliced into one variable N times", sizes: []int{100, 200, 400}, maxRatio: 10, gen: func(n int) map[string]string {
			var b strings.Builder
			b.WriteString("//gosree:imm\ntype Cfg struct{ a [4]int }\n\nfunc fill(s []int) { s[0] = 1 }\n\nfunc F(c *Cfg, k int) {\n\tvar s []int\n\tp := &s\n")
			for i := range n {
				fmt.Fprintf(&b, "\tif k == %d {\n\t\ts = c.a[:]\n\t}\n", i)
			}
			b.WriteString("\tfill(*p)\n}\n")
			return scaleOne(b.String())
		}},
		{name: "borrow copied through N variables, then sent", sizes: []int{100, 200, 400}, maxRatio: 10, gen: func(n int) map[string]string {
			var b strings.Builder
			b.WriteString("func F(ch chan *int) {\n\tval := 1\n\t//gosree:mut\n\tb0 := &val\n")
			for i := 1; i <= n; i++ {
				fmt.Fprintf(&b, "\tb%d := b%d\n", i, i-1)
			}
			fmt.Fprintf(&b, "\tch <- b%d\n}\n", n)
			return scaleOne(b.String())
		}},
		{name: "function variable assigned N times and called N times", sizes: []int{100, 200, 400}, maxRatio: 10, gen: func(n int) map[string]string {
			var b strings.Builder
			for i := range n {
				fmt.Fprintf(&b, "func g%d() {}\n\n", i)
			}
			b.WriteString("func F() int {\n\tj := &Job{}\n\tvar f func()\n\tp := &f\n")
			for i := range n {
				fmt.Fprintf(&b, "\tf = g%d\n\tf()\n", i)
			}
			b.WriteString("\tf = func() { j.ID++ }\n\t_ = p\n\tgo f()\n\treturn j.ID\n}\n")
			return scaleOne(b.String())
		}},
		// The next three stretch what stands in for memory whose address is out of sight: the struct
		// values the package stores whole, which may be copies of other such structs, and the
		// functions it stores through a pointer.
		{name: "N structs kept in a package variable, N copied over through it", sizes: []int{100, 200, 400}, maxRatio: 6, gen: func(n int) map[string]string {
			var b strings.Builder
			b.WriteString("type S struct{ fn func(*Job) }\n\nvar keep *S\n\nfunc noop(*Job) {}\n\n")
			for i := range n {
				fmt.Fprintf(&b, "func w%d() {\n\tu := S{fn: noop}\n\t*keep = u\n}\n\n", i)
			}
			b.WriteString("func F() int {\n\tj := &Job{}\n")
			for i := range n {
				fmt.Fprintf(&b, "\ts%[1]d := &S{fn: noop}\n\tkeep = s%[1]d\n\ts%[1]d.fn(j)\n", i)
			}
			b.WriteString("\tgo func() { j.ID++ }()\n\treturn j.ID\n}\n")
			return scaleOne(b.String())
		}},
		{name: "two structs out of sight copied over each other by N functions", sizes: []int{100, 200, 400}, maxRatio: 10, gen: func(n int) map[string]string {
			var b strings.Builder
			b.WriteString("type S struct{ fn func(*Job) }\n\nvar keepA, keepB *S\n\nfunc noop(*Job) {}\n\n")
			for i := range n {
				fmt.Fprintf(&b, "func c%d() {\n\t*keepA = *keepB\n\t*keepB = *keepA\n}\n\n", i)
			}
			b.WriteString("func F() int {\n\tj := &Job{}\n\ta := &S{fn: noop}\n\tkeepA = a\n\tb := &S{fn: noop}\n\tkeepB = b\n\ta.fn(j)\n\tb.fn(j)\n\tgo func() { j.ID++ }()\n\treturn j.ID\n}\n")
			return scaleOne(b.String())
		}},
		{name: "N function variables with their address out of sight, N stores through a pointer", sizes: []int{100, 200, 400}, maxRatio: 10, gen: func(n int) map[string]string {
			var b strings.Builder
			b.WriteString("type setter interface{ set(*func(*Job)) }\n\nfunc noop(*Job) {}\n\n")
			for i := range n {
				fmt.Fprintf(&b, "func p%d(pf *func(*Job)) { *pf = noop }\n\n", i)
			}
			b.WriteString("func F(o setter) int {\n\tj := &Job{}\n")
			for i := range n {
				fmt.Fprintf(&b, "\tf%[1]d := noop\n\to.set(&f%[1]d)\n\tf%[1]d(j)\n", i)
			}
			b.WriteString("\tgo func() { j.ID++ }()\n\treturn j.ID\n}\n")
			return scaleOne(b.String())
		}},
		// The origins of the pointer were looked for once a write and once a variable, and the writes that were found
		// were all sorted for each variable, though every variable has the directive.
		{name: "one of N variables with //gosree:unsafe written N times through a pointer", sizes: []int{100, 200, 400}, maxRatio: 6, gen: func(n int) map[string]string {
			var b strings.Builder
			for i := range n {
				fmt.Fprintf(&b, "var g%d = &Job{} //gosree:unsafe(SAFE006) test\n", i)
			}
			b.WriteString("\nfunc F(k int) {\n\tp := g0\n\tswitch k {\n")
			for i := 1; i < n; i++ {
				fmt.Fprintf(&b, "\tcase %d:\n\t\tp = g%d\n", i, i)
			}
			b.WriteString("\t}\n" + strings.Repeat("\tp.ID++\n", n) + "}\n")
			return scaleOne(b.String())
		}},
		{name: "package variable written through N pointers", sizes: []int{100, 200, 400}, maxRatio: 10, gen: func(n int) map[string]string {
			return scaleOne("func F() {\n\tsink" + strings.Repeat(".Next", n) + ".ID = 1\n}\n")
		}},
		{name: "guarded field written N structs deep", sizes: []int{100, 200, 400}, maxRatio: 10, gen: func(n int) map[string]string {
			var b strings.Builder
			for i := range n - 1 {
				fmt.Fprintf(&b, "type d%d struct{ in d%d }\n\n", i, i+1)
			}
			fmt.Fprintf(&b, "type d%d struct{ x int }\n\ntype G struct {\n\tmu sync.Mutex\n\t//gosree:guarded_by mu\n\tdata d0\n}\n\n", n-1)
			path := "g.data" + strings.Repeat(".in", n-1) + ".x"
			fmt.Fprintf(&b, "func (g *G) F() {\n\tg.mu.Lock()\n\t%s = 1\n\tg.mu.Unlock()\n\t%s = 2\n}\n", path, path)
			return map[string]string{"p/p.go": strings.Replace(scalePrelude, "\n\ntype Job", "\n\nimport \"sync\"\n\n"+b.String()+"type Job", 1)}
		}},
		// The held-locks analysis repeats until nothing changes (it stopped after 64 passes). Blocks
		// laid out so that each pass gets one block further need N passes over N blocks.
		{name: "guarded write reached through N goto blocks", sizes: []int{100, 200, 400}, maxRatio: 10, gen: func(n int) map[string]string {
			var b strings.Builder
			b.WriteString("type G struct {\n\tmu sync.Mutex\n\t//gosree:guarded_by mu\n\tn    int\n\tstop bool\n}\n\n")
			fmt.Fprintf(&b, "func (g *G) F() {\n\tgoto L%d\nL1:\n\tg.n++\n\treturn\n", n)
			for i := 2; i <= n; i++ {
				fmt.Fprintf(&b, "L%d:\n\tif g.stop {\n\t\treturn\n\t}\n\tgoto L%d\n", i, i-1)
			}
			b.WriteString("}\n")
			return map[string]string{"p/p.go": strings.Replace(scalePrelude, "\n\ntype Job", "\n\nimport \"sync\"\n\n"+b.String()+"\ntype Job", 1)}
		}},
		// A parser that a getter filled, run on several goroutines: each method that writes it was looked at
		// again on every way there, so 18 of them took over 90 s.
		{name: "N methods that call each other on what a getter returns", sizes: []int{20, 40, 80}, maxRatio: 10, gen: func(n int) map[string]string {
			var b strings.Builder
			b.WriteString("package p\n\nimport \"sync\"\n\ntype Env struct {\n\tmu    sync.Mutex\n\tnames map[string]int\n}\n\n")
			b.WriteString("type P struct {\n\tnames map[string]int\n\ttoks  []int\n\tpos   int\n}\n\n")
			b.WriteString("func (e *Env) Parser(t []int) *P {\n\tp := &P{toks: t}\n\tfunc() { e.mu.Lock(); defer e.mu.Unlock(); p.names = e.names }()\n\treturn p\n}\n\n")
			b.WriteString("func run(n int, f func()) { var wg sync.WaitGroup; for range n { wg.Go(f) }; wg.Wait() }\n\n")
			for i := range n {
				fmt.Fprintf(&b, "func (p *P) x%d() int {\n\tp.pos++\n\tswitch p.toks[p.pos] {\n", i)
				for k := range 5 {
					fmt.Fprintf(&b, "\tcase %d:\n\t\treturn p.x%d() + 1\n", k, (i*3+k*k+1)%n)
				}
				fmt.Fprintf(&b, "\t}\n\treturn p.x%d()\n}\n\n", (i+1)%n)
			}
			b.WriteString("func Use() {\n\te := &Env{names: map[string]int{}}\n\trun(4, func() { p := e.Parser(nil); p.x0() })\n}\n")
			return map[string]string{"p/p.go": b.String()}
		}},
		// Functions that pass both halves of a []byte on: each was looked at once for every way there.
		{name: "N functions that each pass a []byte on twice", sizes: []int{25, 50, 100}, maxRatio: 10, gen: func(n int) map[string]string {
			var b strings.Builder
			b.WriteString("type B struct{ b []byte }\n\ntype putter interface{ put(p []byte) }\n\n")
			b.WriteString("func (b *B) h0(p []byte) { b.b = append(b.b, p...) }\n\n")
			for i := 1; i < n; i++ {
				fmt.Fprintf(&b, "func (b *B) h%d(p []byte) {\n\tb.h%d(p[:1])\n\tb.h%d(p[1:])\n}\n\n", i, i-1, i-1)
			}
			fmt.Fprintf(&b, "func (b *B) put(p []byte) { b.h%d(p) }\n\n", n-1)
			b.WriteString("func Use(p []byte, ch chan *Job) {\n\tvar w putter = &B{}\n\tw.put(p)\n\tj := &Job{}\n\tch <- j\n\tj.ID = 1\n}\n")
			return scaleOne(b.String())
		}},
		// A function on several goroutines gives its parameter N times to a chain of functions, each of which replaces
		// one of them or not: each was looked at for every set of those that differ, so 20 took 58 s.
		{name: "N functions that replace one of N parameters or none", sizes: []int{10, 20, 40}, maxRatio: 14, gen: func(n int) map[string]string {
			var b strings.Builder
			b.WriteString("package p\n\nimport \"sync\"\n\ntype Env struct {\n\tmu    sync.Mutex\n\tnames map[string]int\n}\n\ntype View struct{ names map[string]int }\n\n")
			b.WriteString("func (e *Env) View() *View {\n\tv := &View{}\n\tfunc() { e.mu.Lock(); defer e.mu.Unlock(); v.names = e.names }()\n\treturn v\n}\n\n")
			b.WriteString("func each(n int, f func(int)) { var wg sync.WaitGroup; for i := range n { wg.Go(func() { f(i) }) }; wg.Wait() }\n\n")
			args := make([]string, n)
			for i := range args {
				args[i] = fmt.Sprintf("a%d", i)
			}
			all := strings.Join(args, ", ")
			for i := range n {
				one := slices.Clone(args)
				one[i] = "0"
				fmt.Fprintf(&b, "func p%d(v *View, %s int) {\n\tp%d(v, %s)\n\tp%d(v, %s)\n}\n\n", i, all, i+1, strings.Join(one, ", "), i+1, all)
			}
			fmt.Fprintf(&b, "func p%d(v *View, %s int) {\n\tif a0 > 0 {\n\t\tv.names[\"a\"]++\n\t}\n}\n\n", n, all)
			fmt.Fprintf(&b, "func Use(e *Env) {\n\teach(4, func(i int) { p0(e.View()%s) })\n\teach(4, func(i int) { e.View().names[\"a\"] = i })\n}\n", strings.Repeat(", i", n))
			return map[string]string{"p/p.go": b.String()}
		}},
		// A function on several goroutines moves a pointer behind what a getter returns by N tests in a row: where it may
		// point to was looked for on every way through them, so 24 took 24 s.
		{name: "N tests that move a pointer", sizes: []int{50, 100, 200}, maxRatio: 10, gen: func(n int) map[string]string {
			var b strings.Builder
			b.WriteString("package p\n\nimport \"sync\"\n\ntype Node struct {\n\tL *Node\n\tN int\n}\n\ntype Env struct {\n\tmu    sync.Mutex\n\troot  *Node\n\tnames map[string]int\n}\n\ntype View struct {\n\troot  *Node\n\tnames map[string]int\n}\n\n")
			b.WriteString("func (e *Env) View() *View {\n\tv := &View{}\n\tfunc() { e.mu.Lock(); defer e.mu.Unlock(); v.root, v.names = e.root, e.names }()\n\treturn v\n}\n\n")
			b.WriteString("func each(n int, f func(int)) { var wg sync.WaitGroup; for i := range n { wg.Go(func() { f(i) }) }; wg.Wait() }\n\n")
			b.WriteString("func Use(e *Env) {\n\teach(4, func(i int) {\n\t\tv := e.View()\n\t\tit := v.root\n")
			for k := range n {
				fmt.Fprintf(&b, "\t\tif i > %d {\n\t\t\tit = it.L\n\t\t}\n", k)
			}
			b.WriteString("\t\tit.N++\n\t\tv.names[\"a\"] = i\n\t})\n}\n\n")
			b.WriteString("func New(e *Env) {\n\teach(4, func(i int) {\n\t\tv, t := e.View(), &Node{N: i}\n")
			for k := range n {
				fmt.Fprintf(&b, "\t\tif t.N > %d {\n\t\t\tt = t.L\n\t\t\tt.N = %d\n\t\t}\n\t\tv.names[\"a%d\"] = t.N\n", k, k, k)
			}
			b.WriteString("\t})\n}\n")
			return map[string]string{"p/p.go": b.String()}
		}},
		{name: "a loop of N tests that move a pointer or cut a list", sizes: []int{50, 100, 200}, maxRatio: 14, gen: func(n int) map[string]string {
			var b strings.Builder
			b.WriteString("package p\n\nimport \"sync\"\n\ntype Node struct {\n\tL *Node\n\tN int\n}\n\ntype Env struct {\n\tmu    sync.Mutex\n\troot  *Node\n\tnames map[string]int\n}\n\ntype View struct {\n\troot  *Node\n\tnames map[string]int\n}\n\n")
			b.WriteString("func (e *Env) View() *View {\n\tv := &View{}\n\tfunc() { e.mu.Lock(); defer e.mu.Unlock(); v.root, v.names = e.root, e.names }()\n\treturn v\n}\n\n")
			b.WriteString("func each(n int, f func(int)) { var wg sync.WaitGroup; for i := range n { wg.Go(func() { f(i) }) }; wg.Wait() }\n\n")
			for _, move := range []string{"it = it.L", "xs = xs[1:]"} {
				fmt.Fprintf(&b, "func Use%d(e *Env, xs []int) {\n\teach(4, func(i int) {\n\t\tv := e.View()\n\t\tit, xs := v.root, xs\n\t\tfor range 3 {\n", len(move))
				for k := range n {
					fmt.Fprintf(&b, "\t\t\tif i > %d {\n\t\t\t\t%s\n\t\t\t}\n", k, move)
				}
				b.WriteString("\t\t}\n\t\tit.N += len(xs)\n\t\tv.names[\"a\"] = i\n\t})\n}\n\n")
			}
			return map[string]string{"p/p.go": b.String()}
		}},
		// N loops in each other that cut a list and exchange it with others: where it is from was looked for on every way
		// through them, so 24 took 15 s.
		{name: "N nested loops that cut and exchange lists", sizes: []int{15, 30, 60}, maxRatio: 14, gen: func(n int) map[string]string {
			var b strings.Builder
			b.WriteString("package p\n\nimport \"sync\"\n\ntype Env struct {\n\tmu   sync.Mutex\n\tlist []int\n}\n\ntype View struct{ list []int }\n\n")
			b.WriteString("func (e *Env) View() *View {\n\tv := &View{}\n\tfunc() { e.mu.Lock(); defer e.mu.Unlock(); v.list = e.list }()\n\treturn v\n}\n\n")
			b.WriteString("func run(n int, f func()) { var wg sync.WaitGroup; for range n { wg.Go(f) }; wg.Wait() }\n\n")
			b.WriteString("func Use(e *Env, i int) {\n\trun(4, func() {\n\t\tv := e.View()\n\t\txs, ys, zs := v.list, v.list, v.list[1:]\n")
			for k := range n {
				fmt.Fprintf(&b, "for len(xs) > %d {\nif i > %[1]d { xs = xs[1:] } else { xs, ys, zs = ys, zs, xs }\n", k)
			}
			b.WriteString("ys = xs\n" + strings.Repeat("if i > 3 { i-- }\n}\n", n) + "\t\txs[1:][0] = i\n\t})\n}\n")
			return map[string]string{"p/p.go": b.String()}
		}},
		// Structs that hold a package variable and are sorted by swaps: what a field has was looked for once for every
		// way there, so 20 of them, with 190 swaps, took 12 s.
		{name: "N swaps that sort structs", sizes: []int{45, 91, 190}, maxRatio: 14, gen: func(swaps int) map[string]string {
			n := 2
			for n*(n-1)/2 < swaps {
				n++
			}
			var b strings.Builder
			b.WriteString("var def = &Job{}\n\ntype S struct {\n\ta, b *Job\n\tk    int\n}\n\nfunc Sort(ch chan *Job) {\n")
			for i := range n {
				fmt.Fprintf(&b, "\ts%d := S{a: def, k: %d}\n", i, i)
			}
			for i := range n {
				for j := i + 1; j < n; j++ {
					fmt.Fprintf(&b, "\tif s%d.k < s%d.k {\n\t\ts%d, s%d = s%d, s%d\n\t}\n", i, j, i, j, j, i)
				}
			}
			for i := range n {
				fmt.Fprintf(&b, "\ts%d.a.ID = 1\n", i)
			}
			b.WriteString("\tj := &Job{}\n\tch <- j\n\tj.ID = 1\n}\n")
			return scaleOne(b.String())
		}},
		{name: "N small functions (baseline)", sizes: []int{100, 200, 400}, maxRatio: 10, gen: func(n int) map[string]string {
			var b strings.Builder
			for i := range n {
				fmt.Fprintf(&b, "func F%d(ch chan *Job) {\n\tj := &Job{}\n\tch <- j\n\tj.ID = 1\n}\n\n", i)
			}
			return scaleOne(b.String())
		}},
		{name: "error-discipline ERR001-ERR003 and ERR005 in N functions", sizes: []int{50, 100, 200}, maxRatio: 10, gen: func(n int) map[string]string {
			var b strings.Builder
			b.WriteString("import \"io\"\n\n")
			b.WriteString("type scaleWriter struct{ n int }\n\n")
			b.WriteString("func (w *scaleWriter) Write(p []byte) (int, error) { w.n += len(p); return len(p), nil }\n")
			b.WriteString("func (w *scaleWriter) Close() error { return nil }\n")
			b.WriteString("var _ io.Closer = (*scaleWriter)(nil)\n\n")
			b.WriteString("func mayFail(k int) (int, error) { return k, nil }\n")
			b.WriteString("func doErr() error { return nil }\n\n")
			for i := range n {
				fmt.Fprintf(&b, "func E%d(cond bool) error {\n", i)
				// ERR001: discarded error return.
				b.WriteString("\tdoErr()\n")
				// ERR002: companion value used after blanking error.
				fmt.Fprintf(&b, "\tv, _ := mayFail(%d)\n\t_ = v + 1\n", i)
				// ERR003: shadowed err and overwritten unchecked err.
				b.WriteString("\terr := doErr()\n\tif cond {\n\t\terr := doErr()\n\t\t_ = err\n\t}\n\terr = doErr()\n")
				// ERR005: writable io.Closer with dropped Close().
				b.WriteString("\tw := &scaleWriter{}\n\t_, werr := w.Write([]byte(\"x\"))\n\tif werr != nil {\n\t\treturn werr\n\t}\n\tdefer w.Close()\n")
				// ERR003 nilerr: return nil after checking err != nil.
				b.WriteString("\tif err != nil {\n\t\treturn nil\n\t}\n\treturn err\n}\n\n")
			}
			return map[string]string{"p/p.go": "package p\n\n" + b.String()}
		}},
		{name: "concrete error pointer call chain (ERR004)", sizes: []int{100, 200, 400}, maxRatio: 10, gen: func(n int) map[string]string {
			var b strings.Builder
			b.WriteString("type myErr struct{ code int }\n\nfunc (e *myErr) Error() string { return \"err\" }\n\n")
			for i := range n {
				if i == n-1 {
					fmt.Fprintf(&b, "func C%d(flag bool) *myErr {\n\tif flag {\n\t\treturn nil\n\t}\n\treturn &myErr{code: %d}\n}\n", i, i)
				} else {
					fmt.Fprintf(&b, "func C%d(flag bool) *myErr { return C%d(flag) }\n", i, i+1)
				}
			}
			b.WriteString("\nfunc BoxTop(flag bool) error {\n\tvar err error = C0(flag)\n\treturn err\n}\n")
			return scaleOne(b.String())
		}},
		{name: "concrete error pointer SCC cycle (ERR004)", sizes: []int{100, 200, 400}, maxRatio: 10, gen: func(n int) map[string]string {
			var b strings.Builder
			b.WriteString("type cycErr struct{ code int }\n\nfunc (e *cycErr) Error() string { return \"cyc\" }\n\n")
			for i := range n {
				if i == n-1 {
					fmt.Fprintf(&b, "func S%d(k int) *cycErr {\n\tif k <= 0 {\n\t\treturn nil\n\t}\n\treturn S0(k - 1)\n}\n", i)
				} else {
					fmt.Fprintf(&b, "func S%d(k int) *cycErr {\n\tif k <= 0 {\n\t\treturn &cycErr{code: %d}\n\t}\n\treturn S%d(k - 1)\n}\n", i, i, i+1)
				}
			}
			b.WriteString("\nfunc BoxCycle(k int) error {\n\tvar err error = S0(k)\n\treturn err\n}\n")
			return scaleOne(b.String())
		}},
	}
}

// scaleChain is a call chain F0 -> F1 -> ... -> F(n-1); the last one retains its argument, so the
// fact "retains" must travel n-1 calls back to F0. With calleeFirst the functions are declared from
// F(n-1) down.
func scaleChain(n int, calleeFirst bool) string {
	decl := make([]string, n)
	for i := range n {
		if i == n-1 {
			decl[i] = fmt.Sprintf("func F%d(j *Job) { sink = j }\n", i)
		} else {
			decl[i] = fmt.Sprintf("func F%d(j *Job) { F%d(j) }\n", i, i+1)
		}
	}
	if calleeFirst {
		slices.Reverse(decl)
	}
	return strings.Join(decl, "") + "\nfunc Use(ch chan *Job) {\n\tj := &Job{}\n\tF0(j)\n\tch <- j\n}\n"
}

// scaleRow is the measurement of one shape at one size.
type scaleRow struct {
	n           int
	gosree, ssa time.Duration // gosree's analyzers; buildssa alone (its prerequisite) on the same packages
	alloc       uint64
	diags, cuts int
}

// scaleMeasureShape measures a shape at the given sizes, min of reps runs each.
func scaleMeasureShape(t *testing.T, sh scaleShape, sizes []int, reps int) []scaleRow {
	t.Helper()
	var rows []scaleRow
	for _, n := range sizes {
		pkgs := scaleLoad(t, scaleModule(t, sh.gen(n)))
		g := scaleMin(t, cliAnalyzers(), pkgs, reps)
		s := scaleMin(t, []*analysis.Analyzer{buildssa.Analyzer}, pkgs, reps)
		rows = append(rows, scaleRow{n: n, gosree: g.dur, ssa: s.dur, alloc: g.alloc, diags: g.diags, cuts: g.budgetCuts})
	}
	return rows
}

// scaleExponent is the growth exponent between two rows, on time above the SSA baseline.
func scaleExponent(a, b scaleRow) float64 {
	ta, tb := float64(a.gosree-a.ssa), float64(b.gosree-b.ssa)
	if ta <= 0 || tb <= 0 {
		return math.NaN()
	}
	return math.Log(tb/ta) / math.Log(float64(b.n)/float64(a.n))
}

func scaleTable(name string, rows []scaleRow) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n  %8s %12s %12s %12s %8s %8s %8s\n", name, "N", "gosree", "buildssa", "alloc MB", "diags", "cuts", "exp")
	for i, r := range rows {
		exp := "-"
		if i > 0 {
			exp = strconv.FormatFloat(scaleExponent(rows[i-1], r), 'f', 2, 64)
		}
		fmt.Fprintf(&b, "  %8d %12s %12s %12.1f %8d %8d %8s\n", r.n, r.gosree.Round(time.Millisecond), r.ssa.Round(time.Millisecond),
			float64(r.alloc)/(1<<20), r.diags, r.cuts, exp)
	}
	return b.String()
}

// TestScale measures every shape at its committed sizes and bounds the growth between the last two.
func TestScale(t *testing.T) {
	if testing.Short() {
		t.Skip("timing test: skipped in -short mode")
	}
	for _, sh := range scaleShapes() {
		t.Run(sh.name, func(t *testing.T) {
			rows := scaleMeasureShape(t, sh, sh.sizes, 3)
			t.Log(scaleTable(sh.name+" (min of 3)", rows))
			if rows[0].diags == 0 && !strings.Contains(sh.name, "unsafe") && !strings.Contains(sh.name, "borrows") {
				t.Errorf("the generated program produced no findings: the shape does not exercise the checker")
			}
			a, b := rows[len(rows)-2], rows[len(rows)-1]
			// Allocation volume is deterministic, so the blowup assertions use its exponent; time is
			// reported alongside.
			allocExp := math.Log(float64(b.alloc)/float64(a.alloc)) / math.Log(float64(b.n)/float64(a.n))
			if sh.knownBug != "" {
				scaleKnownBug(t, sh.knownBug, fmt.Sprintf("%s: allocation grows with exponent %.2f, time above SSA with exponent %.2f (N %d -> %d)",
					sh.name, allocExp, scaleExponent(a, b), a.n, b.n), allocExp >= sh.knownExp)
				return
			}
			if allocExp > 2.6 {
				t.Errorf("%s: allocation grows with exponent %.2f from N=%d to N=%d (bound 2.6)", sh.name, allocExp, a.n, b.n)
			}
			// Bound the ratio of time above the SSA baseline; tiny absolute times are noise.
			above := func(r scaleRow) time.Duration { return max(r.gosree-r.ssa, 20*time.Millisecond) }
			ratio := float64(above(b)) / float64(above(a))
			if ratio > sh.maxRatio {
				// Noise overshoots once; a real blowup overshoots again. Measure the
				// two sizes once more, with more repetitions, before calling it one.
				again := scaleMeasureShape(t, sh, []int{a.n, b.n}, 7)
				t.Log(scaleTable(sh.name+" (re-measured, min of 7)", again))
				ratio = float64(above(again[1])) / float64(above(again[0]))
			}
			if ratio > sh.maxRatio {
				t.Errorf("%s: time above SSA grew %.1fx from N=%d to N=%d in two measurements (bound %.0fx)", sh.name, ratio, a.n, b.n, sh.maxRatio)
			}
		})
	}
}

// TestScaleExplore runs the shapes at larger sizes (multiplied by GOSREE_SCALE_EXPLORE) and only logs
// the table. It is the instrument for finding the size at which a shape blows up.
func TestScaleExplore(t *testing.T) {
	mult, _ := strconv.Atoi(os.Getenv("GOSREE_SCALE_EXPLORE"))
	if mult <= 0 {
		t.Skip("set GOSREE_SCALE_EXPLORE to a size multiplier")
	}
	only := os.Getenv("GOSREE_SCALE_ONLY")
	for _, sh := range scaleShapes() {
		if only != "" && !strings.Contains(sh.name, only) {
			continue
		}
		maxN, _ := strconv.Atoi(os.Getenv("GOSREE_SCALE_MAXN"))
		var sizes []int
		for _, n := range sh.sizes {
			if maxN > 0 && n*mult > maxN {
				continue
			}
			sizes = append(sizes, n*mult)
		}
		if len(sizes) == 0 {
			continue
		}
		rows := scaleMeasureShape(t, sh, sizes, 1)
		t.Log(scaleTable(fmt.Sprintf("%s (x%d, 1 run)", sh.name, mult), rows))
	}
}

// TestScaleOddShapes analyses programs that are legal but extreme in one dimension and requires every
// analyzer to finish without an error: 255 parameters and 255 results, a package of 500 tiny files, a
// composite literal of 20000 elements on one 200 KB line, identifiers 5000 bytes long, and a function
// of 3000 statements. Each must still report its planted finding.
func TestScaleOddShapes(t *testing.T) {
	if testing.Short() {
		t.Skip("large generated programs: skipped in -short mode")
	}
	shapes := map[string]func() map[string]string{
		"255 params and results": func() map[string]string {
			var ps, rs, rets []string
			for i := range 255 {
				ps = append(ps, fmt.Sprintf("p%d *Job", i))
				rs = append(rs, "*Job")
				rets = append(rets, fmt.Sprintf("p%d", i))
			}
			body := fmt.Sprintf("func Wide(ch chan *Job, %s) (%s) {\n\tch <- p254\n\treturn %s\n}\n\nfunc Use(ch chan *Job) {\n\tj := &Job{}\n\tch <- j\n\tj.ID = 1\n}\n",
				strings.Join(ps, ", "), strings.Join(rs, ", "), strings.Join(rets, ", "))
			return scaleOne(body)
		},
		"500 files": func() map[string]string {
			files := scaleOne("")
			for i := range 500 {
				files[fmt.Sprintf("p/f%03d.go", i)] = fmt.Sprintf("package p\n\nfunc F%d(ch chan *Job) {\n\tj := &Job{}\n\tch <- j\n\tj.ID = %d\n}\n", i, i)
			}
			return files
		},
		"20000-element literal on one line": func() map[string]string {
			elems := make([]string, 20000)
			for i := range elems {
				elems[i] = "{}"
			}
			return scaleOne("func Lit(ch chan []*Job) {\n\tjs := []*Job{" + strings.Join(elems, ", ") + "}\n\tch <- js\n\tjs[0].ID = 1\n}\n")
		},
		"5000-byte identifiers": func() map[string]string {
			id := "x" + strings.Repeat("ä", 2500)
			return scaleOne(fmt.Sprintf("func Long(ch chan *Job) {\n\t%[1]s := &Job{}\n\tch <- %[1]s\n\t%[1]s.ID = 1\n}\n", id))
		},
		"3000-statement function": func() map[string]string {
			var b strings.Builder
			b.WriteString("func Big(ch chan *Job) {\n\tj := &Job{}\n\tn := 0\n")
			for i := range 3000 {
				fmt.Fprintf(&b, "\tn += %d\n", i)
			}
			b.WriteString("\tch <- j\n\tj.ID = n\n}\n")
			return scaleOne(b.String())
		},
		"deep concrete error chain and wide error returns": func() map[string]string {
			var b strings.Builder
			b.WriteString("import \"io\"\n\n")
			b.WriteString("type oddErr struct{ code int }\n\nfunc (e *oddErr) Error() string { return \"odd\" }\n\n")
			b.WriteString("type oddCloser struct{ n int }\n\n")
			b.WriteString("func (c *oddCloser) Write(p []byte) (int, error) { c.n += len(p); return len(p), nil }\n")
			b.WriteString("func (c *oddCloser) Close() error { return nil }\n")
			b.WriteString("var _ io.Closer = (*oddCloser)(nil)\n\n")
			const depth = 400
			for i := range depth {
				if i == depth-1 {
					fmt.Fprintf(&b, "func E%d(flag bool) *oddErr {\n\tif flag {\n\t\treturn nil\n\t}\n\treturn &oddErr{code: %d}\n}\n", i, i)
				} else {
					fmt.Fprintf(&b, "func E%d(flag bool) *oddErr { return E%d(flag) }\n", i, i+1)
				}
			}
			var ps, rs, rets []string
			for i := range 64 {
				ps = append(ps, fmt.Sprintf("e%d *oddErr", i))
				rs = append(rs, "*oddErr")
				rets = append(rets, fmt.Sprintf("e%d", i))
			}
			fmt.Fprintf(&b, "\nfunc WideErr(%s) (%s) {\n\treturn %s\n}\n",
				strings.Join(ps, ", "), strings.Join(rs, ", "), strings.Join(rets, ", "))
			b.WriteString("\nfunc UseOddErr(flag bool) error {\n")
			b.WriteString("\tw := &oddCloser{}\n\t_, err := w.Write([]byte(\"odd\"))\n\tif err != nil {\n\t\treturn err\n\t}\n\tw.Close()\n")
			b.WriteString("\tvar out error = E0(flag)\n\treturn out\n}\n")
			return map[string]string{"p/p.go": "package p\n\n" + b.String()}
		},
	}
	for _, name := range slices.Sorted(maps.Keys(shapes)) {
		t.Run(name, func(t *testing.T) {
			pkgs := scaleLoad(t, scaleModule(t, shapes[name]()))
			r := scaleAnalyze(t, cliAnalyzers(), pkgs, nil)
			t.Logf("%s: %s, %.1f MB allocated, %d findings", name, r.dur.Round(time.Millisecond), float64(r.alloc)/(1<<20), r.diags)
			if len(r.errors) > 0 {
				t.Fatalf("analyzer failed:\n%s", strings.Join(r.errors, "\n"))
			}
			if r.diags == 0 {
				t.Errorf("the planted finding was not reported")
			}
		})
	}
}

// scaleRichLib is a dependency whose facts the rich program uses: links, leaks, fresh results,
// exported concrete error-pointer functions (errcheck.FuncFact), and an io.Closer resource.
const scaleRichLib = `package lib

import "io"

type Node struct {
	Next, Prev *Node
	Kids       []*Node
	Tag        map[string]*Node
	ID         int
}

var Kept *Node

func Keep(n *Node)          { Kept = n }
func Join(a, b *Node)       { a.Next = b; b.Prev = a }
func Adopt(p *Node, k ...*Node) { p.Kids = append(p.Kids, k...) }
func First(n *Node) *Node   { return n.Next }
func Fresh() *Node          { return &Node{} }
func Pair() (*Node, *Node)  { return &Node{}, &Node{} }
func Tagged(n *Node, k string, v *Node) { if n.Tag == nil { n.Tag = map[string]*Node{} }; n.Tag[k] = v }

type CustomErr struct {
	Code int
}

func (e *CustomErr) Error() string { return "custom error" }

func MayNilErr(b bool) *CustomErr {
	if b {
		return nil
	}
	return &CustomErr{Code: 1}
}

func NonNilErr() *CustomErr {
	return &CustomErr{Code: 2}
}

func Fallible(n int) (*Node, error) {
	if n == 0 {
		return nil, NonNilErr()
	}
	return &Node{ID: n}, nil
}

type BufCloser struct {
	N int
}

func NewBufCloser() *BufCloser { return &BufCloser{} }

func (b *BufCloser) Write(p []byte) (int, error) {
	b.N += len(p)
	return len(p), nil
}

func (b *BufCloser) Close() error { return nil }

var _ io.Closer = (*BufCloser)(nil)
`

// scaleRichFunc is one function of the rich program, instantiated n times: many transfers per
// function, several links and aliases per value, error-discipline hazards (ERR001-ERR005 +
// cross-package FuncFact concrete error pointers + io.Closer), and several findings sharing positions.
const scaleRichFunc = `
func R%[1]d(ch chan *lib.Node, cs chan []*lib.Node, a, b *lib.Node, f func() *lib.Node, g func() *lib.Node) error {
	x, y := lib.Pair()
	z := lib.Fresh()
	lib.Join(x, y)
	lib.Adopt(z, x, y, a)
	lib.Tagged(z, "k", b)
	w := &lib.Node{Next: x, Prev: y, Kids: []*lib.Node{z, f(), g()}}
	u := f()
	v := g()
	pair := &lib.Node{Next: u, Prev: v}
	ch <- pair
	ch <- w
	cs <- []*lib.Node{x, y, z, a, b}
	select {
	case ch <- z:
	case ch <- lib.First(a):
	case cs <- w.Kids:
	}
	go func() { x.ID++; y.ID++; a.ID++; b.ID++ }()
	func() { ch <- &lib.Node{Next: a, Prev: b, Kids: []*lib.Node{u, v}} }()
	for k := range seq%[1]d {
		ch <- &lib.Node{Next: x, Prev: k}
	}
	x.ID, y.ID, z.ID, w.ID, u.ID, v.ID, pair.ID = 1, 2, 3, 4, 5, 6, 7
	lib.Keep(w)
	defer lib.Keep(z)
	// Error-discipline hazards exercising ERR001-ERR005 and cross-package FuncFact.
	lib.Fallible(%[1]d)
	fnNode, _ := lib.Fallible(%[1]d + 1)
	_ = fnNode.ID
	var err error = lib.NonNilErr()
	if err != nil {
		err := lib.Fallible
		_ = err
	}
	bc := lib.NewBufCloser()
	if _, werr := bc.Write([]byte("r")); werr != nil {
		return werr
	}
	defer bc.Close()
	return lib.MayNilErr(%[1]d%%2 == 0)
}

func seq%[1]d(yield func(*lib.Node) bool) {
	_ = yield(lib.Fresh()) && yield(lib.Fresh())
}

type Imm%[1]d struct {
	a int
	b *Imm%[1]dB
}

//gosree:imm
type Imm%[1]dB struct {
	c *Imm%[1]d
	d []int
}
`

func scaleRich(n int) map[string]string {
	var b strings.Builder
	b.WriteString("package rich\n\nimport \"scaletest/lib\"\n")
	for i := range n {
		fmt.Fprintf(&b, scaleRichFunc, i)
	}
	return map[string]string{"lib/lib.go": scaleRichLib, "rich/rich.go": b.String()}
}

// scaleRender renders a run: the sorted finding set, and, per root action, the diagnostics in
// emission order, plus the ownership pass's Stats.
func scaleRender(g *checker.Graph) (set, order string) {
	var all []string
	var ord strings.Builder
	for _, act := range g.Roots {
		if act.Err != nil {
			all = append(all, fmt.Sprintf("ERROR %s: %v", act, act.Err))
			continue
		}
		fmt.Fprintf(&ord, "== %s\n", act)
		for _, d := range act.Diagnostics {
			p := act.Package.Fset.Position(d.Pos)
			line := fmt.Sprintf("%s:%d:%d: [%s] %s", filepath.Base(p.Filename), p.Line, p.Column, act.Analyzer.Name, d.Message)
			for _, r := range d.Related {
				rp := act.Package.Fset.Position(r.Pos)
				line += fmt.Sprintf(" {related %d:%d %s}", rp.Line, rp.Column, r.Message)
			}
			all = append(all, line)
			ord.WriteString(line + "\n")
		}
		if st, ok := act.Result.(*ownership.Stats); ok {
			s := fmt.Sprintf("STATS %s %+v", act.Package.PkgPath, *st)
			all = append(all, s)
			ord.WriteString(s + "\n")
		}
	}
	slices.Sort(all)
	return strings.Join(all, "\n"), ord.String()
}

// TestScaleDeterminism analyses a diagnostics-rich generated program in ten fresh driver invocations
// and requires the same finding set, the same emission order per analyzer, and the same Stats. One
// extra run has the checker's SanityCheck on, which gob-encodes every fact twice and requires the
// same bytes and a lossless round-trip (the path facts take under go vet).
func TestScaleDeterminism(t *testing.T) {
	if testing.Short() {
		t.Skip("ten analysis runs: skipped in -short mode")
	}
	pkgs := scaleLoad(t, scaleModule(t, scaleRich(40)))
	const runs = 10
	var sets, orders []string
	for range runs {
		r := scaleAnalyze(t, cliAnalyzers(), pkgs, nil)
		s, o := scaleRender(r.graph)
		sets, orders = append(sets, s), append(orders, o)
	}
	n := strings.Count(sets[0], "\n") + 1
	if n < 200 {
		t.Fatalf("only %d findings: the program is not rich enough to test determinism", n)
	}
	t.Logf("%d findings per run, %d runs", n, runs)
	reordered := 0
	for i := 1; i < runs; i++ {
		if sets[i] != sets[0] {
			t.Errorf("run %d reports a different finding SET from run 0 (a build gate would flake):\n%s", i, scaleLineDiff(sets[0], sets[i]))
		}
		if orders[i] != orders[0] {
			reordered++
			if reordered == 1 {
				t.Logf("run %d emits the same findings in a different order from run 0:\n%s", i, scaleLineDiff(orders[0], orders[i]))
			}
		}
	}
	// Regression lock for RB-ORDER: every pass emits diagnostics in deterministic order across runs.
	if reordered > 0 {
		t.Errorf("RB-ORDER regression: %d of %d runs emitted the findings in a different order from run 0", reordered, runs-1)
	}
	sane := scaleAnalyze(t, cliAnalyzers(), pkgs, &checker.Options{SanityCheck: true})
	if s, _ := scaleRender(sane.graph); s != sets[0] {
		t.Errorf("with SanityCheck (facts gob round-tripped) the finding set differs:\n%s", scaleLineDiff(sets[0], s))
	}
	var errcheckDiags, errcheckFuncFacts int
	for act := range sane.graph.All() {
		if act.Analyzer != errcheck.Analyzer {
			continue
		}
		errcheckDiags += len(act.Diagnostics)
		for _, of := range act.AllObjectFacts() {
			if _, ok := of.Fact.(*errcheck.FuncFact); ok {
				errcheckFuncFacts++
			}
		}
	}
	t.Logf("errcheck SanityCheck: %d findings, %d exported FuncFacts", errcheckDiags, errcheckFuncFacts)
	if errcheckDiags == 0 {
		t.Errorf("expected non-zero errcheck findings in TestScaleDeterminism, got 0")
	}
	if errcheckFuncFacts == 0 {
		t.Errorf("expected non-zero exported errcheck FuncFact entries in TestScaleDeterminism, got 0")
	}
}

// TestScaleDeterminismProcesses runs the built gosree binary ten times, each a fresh process, over the
// rich program and requires byte-identical output and exit codes.
func TestScaleDeterminismProcesses(t *testing.T) {
	bin := vetBuildGosree(t)
	dir := scaleModule(t, scaleRich(40))
	env := []string{"GO111MODULE=on", "GOFLAGS=-mod=mod", "GOPROXY=off", "GOWORK=off", "GOTOOLCHAIN=local"}
	var first vetResult
	reordered := 0
	for i := range 10 {
		r := vetRun(t, dir, env, bin, "./...")
		if i == 0 {
			first = r
			if r.code != 3 || strings.Count(r.stderr, "\n") < 200 {
				t.Fatalf("expected exit 3 and many findings, got exit %d, %d lines", r.code, strings.Count(r.stderr, "\n"))
			}
			continue
		}
		if r.code != first.code {
			t.Errorf("process %d: exit %d, first run %d", i, r.code, first.code)
		}
		if scaleSortedLines(r.stderr) != scaleSortedLines(first.stderr) {
			t.Errorf("process %d reports a different finding SET from the first:\n%s", i, scaleLineDiff(scaleSortedLines(first.stderr), scaleSortedLines(r.stderr)))
		}
		if r.stderr != first.stderr {
			reordered++
		}
	}
	// Regression lock for RB-ORDER: CLI stderr must be byte-identical across fresh processes.
	if reordered > 0 {
		t.Errorf("RB-ORDER regression: %d of 9 fresh processes printed the same findings in a different order from the first", reordered)
	}
}

// scaleStaleBody declares three //gosree:unsafe scopes, each hiding one finding of a different pass
// (borrow, ownership, errcheck), and unmuted twins of the borrow and errcheck shapes.
const scaleStaleBody = `func Dangling() *int {
	x := 1
	//gosree:unsafe(BORROW004) hides a BORROW004
	return &x
}

func Moved(ch chan *Job) {
	j := &Job{}
	ch <- j
	//gosree:unsafe(SAFE003) hides a SAFE003
	j.ID = 1
}

func Dangling2() *int {
	y := 2
	return &y
}

func fail() error { return nil }

func Dropped() {
	//gosree:unsafe(ERR001) hides an ERR001
	fail()
}

func Dropped2() {
	fail()
}
`

// TestScaleUnsafeStaleBorrow checks the stale-hatch count when a //gosree:unsafe scope mutes only a
// borrow-pass or an errcheck finding: both passes record the mute (annot.Index.Mute), and the stale
// analyzer, which requires every pass that mutes, counts after all of them. A scope that hides a
// BORROW004 or an ERR001 is not stale. Regression lock for RB-STALE. A count taken before every muting
// pass has run depends on scheduling, so this runs the analysis several times.
func TestScaleUnsafeStaleBorrow(t *testing.T) {
	if testing.Short() {
		t.Skip("skipped in -short mode with the other generated-program tests")
	}
	for run := range 10 {
		// Each run loads fresh packages: Mute records into the annot.Index of one analysis.
		pkgs := scaleLoad(t, scaleModule(t, scaleOne(scaleStaleBody)))
		r := scaleAnalyze(t, cliAnalyzers(), pkgs, nil)
		if len(r.errors) > 0 {
			t.Fatalf("analyzer failed:\n%s", strings.Join(r.errors, "\n"))
		}
		var stats *ownership.Stats
		var hatches []annot.Hatch
		borrowDiags, errDiags := 0, 0
		for _, act := range r.graph.Roots {
			switch res := act.Result.(type) {
			case *ownership.Stats:
				stats = res
			case []annot.Hatch:
				hatches = res
			}
			for _, d := range act.Diagnostics {
				switch {
				case strings.HasPrefix(d.Message, "BORROW004"):
					borrowDiags++
				case strings.HasPrefix(d.Message, "ERR001"):
					errDiags++
				}
			}
		}
		if stats == nil {
			t.Fatal("no ownership Stats")
		}
		// The unmuted twins prove each pass reports its shape, so each first scope hid one finding.
		if borrowDiags != 1 || errDiags != 1 {
			t.Fatalf("run %d: expected exactly the unmuted BORROW004 of Dangling2 and ERR001 of Dropped2, got %d and %d", run, borrowDiags, errDiags)
		}
		if stats.UnsafeScope != 3 {
			t.Fatalf("run %d: UnsafeScope = %d, want 3", run, stats.UnsafeScope)
		}
		if len(hatches) != 0 {
			t.Fatalf("run %d: RB-STALE: //gosree:unsafe scopes that mute a BORROW004 or an ERR001 are counted stale (%d of %d scopes), want 0", run, len(hatches), stats.UnsafeScope)
		}
	}
}

// scaleSortedLines sorts the lines of s, so two outputs can be compared as sets of lines.
func scaleSortedLines(s string) string {
	lines := strings.Split(s, "\n")
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

// scaleLineDiff shows the lines of b missing from a and of a missing from b (at most 20 each).
func scaleLineDiff(a, b string) string {
	as, bs := strings.Split(a, "\n"), strings.Split(b, "\n")
	inA, inB := map[string]int{}, map[string]int{}
	for _, l := range as {
		inA[l]++
	}
	for _, l := range bs {
		inB[l]++
	}
	var out []string
	for _, l := range as {
		if inB[l] < inA[l] {
			out = append(out, "- "+l)
			inA[l]--
		}
	}
	for _, l := range bs {
		if inA[l] < inB[l] {
			out = append(out, "+ "+l)
			inB[l]--
		}
	}
	if len(out) == 0 {
		// Same lines, different order: show the first differing line.
		for i := range min(len(as), len(bs)) {
			if as[i] != bs[i] {
				return fmt.Sprintf("same lines, order differs from line %d:\n  %s\n  %s", i, as[i], bs[i])
			}
		}
	}
	if len(out) > 40 {
		out = append(out[:40], fmt.Sprintf("... %d more", len(out)-40))
	}
	return strings.Join(out, "\n")
}
