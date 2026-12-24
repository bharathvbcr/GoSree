package ownership

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

func runDevirtSnippet(t *testing.T, src string) {
	t.Helper()
	dir := t.TempDir()
	pkgDir := filepath.Join(dir, "src", "devirtpkg")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "p.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	analysistest.Run(t, dir, Analyzer, "devirtpkg")
}

// TestDevirtClosedWorldInterfaceReadOnly verifies that a closed-world interface call whose
// concrete implementation neither leaks nor mutates its argument does not trigger spurious SAFE004.
func TestDevirtClosedWorldInterfaceReadOnly(t *testing.T) {
	runDevirtSnippet(t, `package devirtpkg

type Msg struct{ val int }

type Logger interface {
	Info(m *Msg)
}

type nopLogger struct{}

func (*nopLogger) Info(m *Msg) { _ = m.val } // want Info:"ownership summary"

func useReadOnly() {
	var l Logger = &nopLogger{}
	m := &Msg{val: 42}
	l.Info(m)
	go func() { _ = m.val }()
}
`)
}

// TestDevirtMultiTargetMergePessimistic verifies that when an interface value may hold multiple
// concrete implementations, graph.call joins their summaries via mergePessimistic: if all are
// read-only/non-escaping the call is clean, and if any one leaks the call reports SAFE004.
func TestDevirtMultiTargetMergePessimistic(t *testing.T) {
	runDevirtSnippet(t, `package devirtpkg

type Msg struct{ val int }

type Transport interface {
	Send(m *Msg)
}

type roA struct{}
func (*roA) Send(m *Msg) { _ = m.val } // want Send:"ownership summary"

type roB struct{}
func (*roB) Send(m *Msg) { _ = m.val + 1 } // want Send:"ownership summary"

var sink *Msg // want "SAFE006"

type leakT struct{}
func (*leakT) Send(m *Msg) { sink = m } // want Send:"ownership summary"

func bothClean(cond bool) {
	var tr Transport
	if cond {
		tr = &roA{}
	} else {
		tr = &roB{}
	}
	m := &Msg{val: 1}
	tr.Send(m)
	go func() { _ = m.val }()
}

func oneLeaks(cond bool) {
	var tr Transport
	if cond {
		tr = &roA{}
	} else {
		tr = &leakT{}
	}
	m := &Msg{val: 2}
	tr.Send(m)
	go func() { m.val = 99 }() // want "SAFE004:.*one of 2 concrete methods for Send"
}
`)
}

// TestDevirtSealedInterfaceRTA verifies that a package-local sealed interface (with an unexported
// method and no exported concrete implementor) resolves via RTA even when read from a slice.
func TestDevirtSealedInterfaceRTA(t *testing.T) {
	runDevirtSnippet(t, `package devirtpkg

type Msg struct{ val int }

type sealedWorker interface {
	process(m *Msg)
}

type quietWorker struct{}
func (*quietWorker) process(m *Msg) { _ = m.val }

func runFromSlice(idx int) {
	ws := []sealedWorker{&quietWorker{}}
	m := &Msg{val: 7}
	ws[idx].process(m)
	go func() { _ = m.val }()
}
`)
}

// TestDevirtOpenWorldFallbackReason verifies that an open-world interface parameter on an exported
// function falls back soundly to pessimistic with the structured "open-world interface dispatch" reason.
func TestDevirtOpenWorldFallbackReason(t *testing.T) {
	runDevirtSnippet(t, `package devirtpkg

type Msg struct{ val int }

type ExportedLogger interface {
	Info(m *Msg)
}

func UseOpenWorld(l ExportedLogger) { // want UseOpenWorld:"ownership summary"
	m := &Msg{val: 9}
	l.Info(m)
	go func() { m.val = 99 }() // want "SAFE004:.*open-world interface dispatch"
}
`)
}

// TestDevirtReflectionFallbackReason verifies that reflection-created dynamic functions and
// reflection-derived interface values fall back soundly with the structured reflection reason.
func TestDevirtReflectionFallbackReason(t *testing.T) {
	runDevirtSnippet(t, `package devirtpkg

import "reflect"

type Msg struct{ val int }

func useReflectMakeFunc() {
	var fn func(*Msg)
	v := reflect.MakeFunc(reflect.TypeOf(fn), func(args []reflect.Value) []reflect.Value { return nil })
	f := v.Interface().(func(*Msg))
	m := &Msg{val: 1}
	f(m)
	go func() { m.val = 99 }() // want "SAFE004:.*reflection-created type or dynamic dispatch"
}
`)
}

// TestDevirtPluginFallbackReason verifies that plugin.Lookup boundaries fall back soundly to
// pessimistic with the structured "plugin boundary" reason.
func TestDevirtPluginFallbackReason(t *testing.T) {
	runDevirtSnippet(t, `package devirtpkg

import "plugin"

type Msg struct{ val int }

type Runner interface {
	Run(m *Msg)
}

func usePlugin(p *plugin.Plugin) {
	sym, err := p.Lookup("Runner")
	if err != nil {
		return
	}
	r := sym.(Runner)
	m := &Msg{val: 3}
	r.Run(m)
	go func() { m.val = 99 }() // want "SAFE004:.*plugin boundary"
}
`)
}

// TestDevirtBudgetOverflowFallback verifies that exceeding devirtNodeBudget or devirtEdgeBudget
// causes devirtualization to fall back soundly to pessimistic with "devirtualization budget exceeded".
func TestDevirtBudgetOverflowFallback(t *testing.T) {
	prevNodes, prevEdges := devirtNodeBudget, devirtEdgeBudget
	devirtNodeBudget = 1
	devirtEdgeBudget = 0
	t.Cleanup(func() {
		devirtNodeBudget = prevNodes
		devirtEdgeBudget = prevEdges
	})

	runDevirtSnippet(t, `package devirtpkg

type Msg struct{ val int }

type Logger interface {
	Info(m *Msg)
}

type nopLogger struct{}
func (*nopLogger) Info(m *Msg) { _ = m.val } // want Info:"ownership summary"

func overflow() {
	var l Logger = &nopLogger{}
	m := &Msg{val: 42}
	l.Info(m)
	go func() { m.val = 99 }() // want "SAFE004:.*devirtualization budget exceeded"
}
`)
}

// TestDevirtStdlibFuncFactAndFreshness verifies that automated ObjectFact propagation + verified
// bodyless contracts allow stdlib constructors like time.NewTimer to prove freshness without manual
// overrides in internal/kinds/funcs.go.
func TestDevirtStdlibFuncFactAndFreshness(t *testing.T) {
	runDevirtSnippet(t, `package devirtpkg

import (
	"bytes"
	"time"
)

func freshTimerAndByteIndex() {
	tm := time.NewTimer(time.Millisecond)
	b := []byte("hello\nworld")
	_ = bytes.IndexByte(b, '\n')
	go func() {
		<-tm.C
		_ = len(b)
	}()
}
`)
}

// TestFuncFactEffectAccessorsAndGobRoundTrip verifies FuncFact.ReadOnly, NoEscape, IsFreshResult,
// and compact binary GobEncode/GobDecode round-tripping.
func TestFuncFactEffectAccessorsAndGobRoundTrip(t *testing.T) {
	orig := &FuncFact{
		Leaks:       []bool{false, true},
		Iso:         []bool{false, false},
		Spawns:      []bool{false, false},
		Writes:      []bool{false, true},
		Fresh:       true,
		FreshResult: []bool{true, false},
	}
	if !orig.ReadOnly(0) || orig.ReadOnly(1) {
		t.Fatalf("unexpected ReadOnly results: 0=%v 1=%v", orig.ReadOnly(0), orig.ReadOnly(1))
	}
	if !orig.NoEscape(0) || orig.NoEscape(1) {
		t.Fatalf("unexpected NoEscape results: 0=%v 1=%v", orig.NoEscape(0), orig.NoEscape(1))
	}
	if !orig.IsFreshResult(0) || orig.IsFreshResult(1) {
		t.Fatalf("unexpected IsFreshResult: 0=%v 1=%v", orig.IsFreshResult(0), orig.IsFreshResult(1))
	}
	data, err := orig.GobEncode()
	if err != nil {
		t.Fatalf("GobEncode: %v", err)
	}
	var dec FuncFact
	if err := dec.GobDecode(data); err != nil {
		t.Fatalf("GobDecode: %v", err)
	}
	if !dec.ReadOnly(0) || dec.ReadOnly(1) || !dec.NoEscape(0) || dec.NoEscape(1) || !dec.IsFreshResult(0) || dec.IsFreshResult(1) {
		t.Fatalf("decoded FuncFact mismatch: %+v", dec)
	}
	unk := &FuncFact{Unknown: true, Leaks: []bool{false}, Writes: []bool{false}, Fresh: true}
	if unk.ReadOnly(0) || unk.NoEscape(0) || unk.IsFreshResult(0) {
		t.Fatalf("unknown FuncFact must never report ReadOnly/NoEscape/IsFreshResult")
	}
	if got := pessimisticWith(reasonMissingFact).unavailable(); !strings.Contains(got, "(summary unavailable)") || !strings.Contains(got, "missing dependency fact") {
		t.Fatalf("unexpected unavailable string: %q", got)
	}
}
