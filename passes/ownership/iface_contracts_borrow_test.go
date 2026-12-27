package ownership_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/internal/sharedstd/checker"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

func runTempModuleDiags(t *testing.T, files map[string]string, pkgPatterns ...string) map[string][]string {
	t.Helper()
	pkgs := loadTempModule(t, "1.24", files)
	res, err := checker.Analyze([]*analysis.Analyzer{annot.Analyzer, ownership.Analyzer}, pkgs, nil)
	if err != nil {
		t.Fatalf("checker.Analyze: %v", err)
	}
	wantPkg := map[string]bool{}
	for _, p := range pkgPatterns {
		wantPkg[p] = true
	}
	out := map[string][]string{}
	for act := range res.All() {
		if len(wantPkg) > 0 && !wantPkg[act.Package.PkgPath] {
			continue
		}
		if act.Err != nil {
			t.Fatalf("analyzer %s on %s: %v", act.Analyzer.Name, act.Package.PkgPath, act.Err)
		}
		for _, d := range act.Diagnostics {
			pos := act.Package.Fset.Position(d.Pos)
			key := act.Package.PkgPath
			out[key] = append(out[key], filepath.Base(pos.Filename)+":"+itoa(pos.Line)+": "+d.Message)
		}
	}
	return out
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func TestInterfaceDirectivesIsoAndHolds(t *testing.T) {
	files := map[string]string{
		"a/a.go": `package a

type Job struct{ ID int }

type Sink interface {
	//gosree:iso j
	Take(j *Job)
}

type InlineSink interface {
	Take(j *Job /*gosree:iso*/)
}

type Locker interface {
	//gosree:holds mu
	BumpLocked()
}
`,
		"b/b.go": `package b

import "testmod/a"

func useSink(s a.Sink) {
	j := &a.Job{}
	s.Take(j)
	j.ID = 1
}

func useInlineSink(s a.InlineSink) {
	j := &a.Job{}
	s.Take(j)
	j.ID = 2
}

func useLocker(l a.Locker) {
	l.BumpLocked()
}
`,
	}
	diags := runTempModuleDiags(t, files, "testmod/a", "testmod/b")
	if len(diags["testmod/a"]) != 0 {
		t.Fatalf("unexpected diagnostics in testmod/a: %v", diags["testmod/a"])
	}
	bJoined := strings.Join(diags["testmod/b"], "\n")
	for _, want := range []string{
		"b.go:8: SAFE003:",
		"b.go:14: SAFE003:",
		"b.go:18: SAFE009:",
	} {
		if !strings.Contains(bJoined, want) {
			t.Errorf("missing %q in testmod/b diagnostics:\n%s", want, bJoined)
		}
	}
}

func TestInterfaceConformanceMismatch(t *testing.T) {
	files := map[string]string{
		"iface/iface.go": `package iface

type Job struct{ ID int }

type PlainSink interface {
	Take(j *Job)
}

type PlainLocker interface {
	Bump()
}
`,
		"impl/impl.go": `package impl

import (
	"sync"
	"testmod/iface"
)

type Worker struct{}

//gosree:iso j
func (Worker) Take(j *iface.Job) {
	go func() { j.ID++ }()
}

type Counter struct {
	mu sync.Mutex
	n  int //gosree:guarded_by mu
}

//gosree:holds mu
func (c *Counter) Bump() { c.n++ }

func boxBoth() (iface.PlainSink, iface.PlainLocker) {
	var s iface.PlainSink = Worker{}
	var l iface.PlainLocker = &Counter{}
	return s, l
}
`,
	}
	diags := runTempModuleDiags(t, files, "testmod/impl")
	joined := strings.Join(diags["testmod/impl"], "\n")
	if !strings.Contains(joined, "SAFE007:") || !strings.Contains(joined, "//gosree:iso") {
		t.Errorf("expected SAFE007 iso conformance mismatch, got:\n%s", joined)
	}
	if !strings.Contains(joined, "SAFE007:") || !strings.Contains(joined, "//gosree:holds mu") {
		t.Errorf("expected SAFE007 holds conformance mismatch, got:\n%s", joined)
	}
}

func TestInterfaceWaitGroupAndHoldsTraced(t *testing.T) {
	src := `package p

import "sync"

type goer interface{ Go(func()) }

func wgInterfaceRace() {
	var wg sync.WaitGroup
	var g goer = &wg
	x := 0
	g.Go(func() { x = 1 })
	x = 2
	wg.Wait()
	_ = x
}

func wgInterfaceBorrow() {
	x := 0
	b := &x //gosree:mut
	var wg sync.WaitGroup
	var g goer = &wg
	g.Go(func() { *b = 1 })
	wg.Wait()
}

type S struct {
	mu sync.Mutex
	n  int //gosree:guarded_by mu
}

//gosree:holds mu
func (s *S) bumpLocked() { s.n++ }

type bumper interface{ bumpLocked() }

func holdsTracedOK(s *S) {
	var b bumper = s
	s.mu.Lock()
	b.bumpLocked()
	s.mu.Unlock()
}

func holdsTracedBad(s *S) {
	var b bumper = s
	b.bumpLocked()
}
`
	diags := advAllDiags(t, src)
	joined := strings.Join(diags, "\n")
	if !strings.Contains(joined, "12: SAFE003:") {
		t.Errorf("expected SAFE003 on line 12, got:\n%s", joined)
	}
	if !strings.Contains(joined, "22: CAP003:") {
		t.Errorf("expected CAP003 on line 22, got:\n%s", joined)
	}
	if strings.Contains(joined, "39: SAFE009:") {
		t.Errorf("unexpected SAFE009 on locked traced interface call (line 39):\n%s", joined)
	}
	if !strings.Contains(joined, "45: SAFE009:") {
		t.Errorf("expected SAFE009 on unlocked traced interface call (line 45), got:\n%s", joined)
	}
}

func TestInterfaceTransferCutOnDepthLimit(t *testing.T) {
	// Build a chain of wrapper functions deeper than originDepth (12) passing a Sink receiver.
	var sb strings.Builder
	sb.WriteString(`package p

type Job struct{ ID int }
type Sink interface{ Take(j *Job) }
type W struct{}

//gosree:iso j
func (W) Take(j *Job) { go func() { j.ID++ }() }

func f0(s Sink) {
	j := &Job{}
	s.Take(j)
}
`)
	for i := 1; i <= 16; i++ {
		sb.WriteString("func f" + itoa(i) + "(s Sink) { f" + itoa(i-1) + "(s) }\n")
	}
	sb.WriteString("func entry() { f16(W{}) }\n")

	diags := advAllDiags(t, sb.String())
	joined := strings.Join(diags, "\n")
	if !strings.Contains(joined, "SAFE002:") || !strings.Contains(joined, "could not be followed to the end") {
		t.Errorf("expected TransferCut (SAFE002-incomplete) when receiver trace exceeds originDepth, got:\n%s", joined)
	}
}

func TestInitOnlyGlobalFuncVarCrossPackage(t *testing.T) {
	files := map[string]string{
		"sub/sub.go": `package sub

import "time"

type Job struct{ ID int }

//gosree:iso j
func Submit(j *Job) { go func() { j.ID++ }() }

var SubmitFn = Submit
var AfterFn = time.AfterFunc
var MutatedFn = Submit

func Mutate() { MutatedFn = func(*Job) {} }
`,
		"caller/caller.go": `package caller

import (
	"time"
	"testmod/sub"
)

func viaIsoGlobal() {
	j := &sub.Job{}
	sub.SubmitFn(j)
	j.ID = 1
}

func viaSpawnerGlobal() {
	j := &sub.Job{}
	sub.AfterFn(time.Millisecond, func() { j.ID = 2 })
	j.ID = 1
}

func viaMutatedGlobal() {
	j := &sub.Job{}
	sub.MutatedFn(j)
	j.ID = 1
}
`,
	}
	diags := runTempModuleDiags(t, files, "testmod/caller")
	joined := strings.Join(diags["testmod/caller"], "\n")
	if !strings.Contains(joined, "caller.go:11: SAFE003:") {
		t.Errorf("expected SAFE003 for init-only iso GlobalFact (line 11), got:\n%s", joined)
	}
	if !strings.Contains(joined, "caller.go:17: SAFE003:") {
		t.Errorf("expected SAFE003 for init-only spawner GlobalFact (line 17), got:\n%s", joined)
	}
	if strings.Contains(joined, "caller.go:23: SAFE003:") {
		t.Errorf("mutated global should not export init-only GlobalFact (line 23):\n%s", joined)
	}
}

func TestAllSixCap003IndirectEscapeShapes(t *testing.T) {
	files := map[string]string{
		"helper/helper.go": `package helper

func SpawnRemote(p *int) { go func() { *p = 1 }() }
`,
		"p/p.go": `package p

import (
	"sync"
	"testmod/helper"
)

type Tuple struct{ p *int }
func (t Tuple) bump() { *t.p++ }

type goer interface{ Go(func()) }

func spawnLocal(p *int) { go func() { *p = 1 }() }
func goWith[T any](v T, f func(T)) { go f(v) }

//gosree:mub b
func shape1TupleClosure(b *int) {
	t := Tuple{p: b}
	go func() { *t.p = 1 }()
}

//gosree:mub b
func shape2BoundMethod(b *int) {
	t := Tuple{p: b}
	f := t.bump
	go f()
}

//gosree:mub b
func shape3SpawningHelper(b *int) {
	spawnLocal(b)
}

//gosree:mub b
func shape4GenericHelper(b *int) {
	goWith(b, func(p *int) { *p = 1 })
}

//gosree:mub b
func shape5ChannelClosure(ch chan func(), b *int) {
	ch <- func() { *b = 1 }
}

func shape6InterfaceWaitGroup() {
	x := 0
	b := &x //gosree:mut
	var wg sync.WaitGroup
	var g goer = &wg
	g.Go(func() { *b = 1 })
	wg.Wait()
}

//gosree:mub b
func shapeCrossPkgHelper(b *int) {
	helper.SpawnRemote(b)
}
`,
	}
	diags := runTempModuleDiags(t, files, "testmod/p")
	joined := strings.Join(diags["testmod/p"], "\n")
	for _, want := range []string{
		"p.go:19: CAP003:",
		"p.go:26: CAP003:",
		"p.go:31: CAP003:",
		"p.go:36: CAP003:",
		"p.go:41: CAP003:",
		"p.go:49: CAP003:",
		"p.go:55: CAP003:",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in CAP003 diagnostics:\n%s", want, joined)
		}
	}
}

func TestInterfaceAndGlobalFactsUnitcheckerParity(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping gosree binary build in -short mode")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "gosree")
	build := exec.Command("go", "build", "-o", bin, "./cmd/gosree")
	build.Dir = repoRoot
	build.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build ./cmd/gosree: %v\n%s", err, out)
	}

	dir := t.TempDir()
	files := map[string]string{
		"go.mod": "module paritymod\n\ngo 1.24\n",
		"sub/sub.go": `package sub

import "time"

type Job struct{ ID int }

type Sink interface {
	//gosree:iso j
	Take(j *Job)
}

type Locker interface {
	//gosree:holds mu
	BumpLocked()
}

//gosree:iso j
func Submit(j *Job) { go func() { j.ID++ }() }

var SubmitFn = Submit
var AfterFn = time.AfterFunc

func SpawnRemote(p *int) { go func() { *p = 1 }() }
`,
		"app/app.go": `package app

import (
	"time"
	"paritymod/sub"
)

func useAll(s sub.Sink, l sub.Locker) {
	j := &sub.Job{}
	s.Take(j)
	j.ID = 1

	l.BumpLocked()

	j2 := &sub.Job{}
	sub.SubmitFn(j2)
	j2.ID = 2

	j3 := &sub.Job{}
	sub.AfterFn(time.Millisecond, func() { j3.ID = 3 })
	j3.ID = 4
}

//gosree:mub b
func borrowRemote(b *int) {
	sub.SpawnRemote(b)
}
`,
	}
	for rel, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	runDriver := func(name string, args ...string) string {
		cmd := exec.Command(name, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=")
		out, _ := cmd.CombinedOutput()
		return string(out)
	}

	multiOut := runDriver(bin, "./app")
	unitOut := runDriver("go", "vet", "-vettool="+bin, "./app")

	for _, want := range []string{
		"app.go:11:", "SAFE003:",
		"app.go:13:", "SAFE009:",
		"app.go:17:",
		"app.go:21:",
		"app.go:26:", "CAP003:",
	} {
		if !strings.Contains(multiOut, want) {
			t.Errorf("multichecker missing %q:\n%s", want, multiOut)
		}
		if !strings.Contains(unitOut, want) {
			t.Errorf("unitchecker missing %q:\n%s", want, unitOut)
		}
	}
}
