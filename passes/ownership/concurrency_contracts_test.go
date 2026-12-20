package ownership

import (
	"go/types"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

// TestConcurrencyContracts exercises all four declarative contract categories (call spawners with
// lifecycle metadata, struct-field callback sinks, interface entry points, and value-container
// resolvers) alongside synchronous controls that must stay clean.
func TestConcurrencyContracts(t *testing.T) {
	src := `package contracts

import (
	"bytes"
	"context"
	"expvar"
	"iter"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

type Job struct{ ID int }

// 1. WaitGroup.Go balanced vs stray Done / Add(-1).
func wgGoValid() {
	var wg sync.WaitGroup
	j := &Job{}
	wg.Go(func() { j.ID = 2 })
	wg.Wait()
	j.ID = 1
}

func wgGoStrayDone() {
	var wg sync.WaitGroup
	j := &Job{}
	wg.Go(func() { j.ID = 2 })
	wg.Done()
	wg.Wait()
	j.ID = 1 // want "SAFE003"
}

func wgGoNegativeAdd() {
	var wg sync.WaitGroup
	j := &Job{}
	wg.Go(func() { j.ID = 2 })
	wg.Add(-1)
	wg.Wait()
	j.ID = 1 // want "SAFE003"
}

// 2. time.AfterFunc valid Stop join vs Timer.Reset invalidation vs plain NewTimer.
func afterFuncStopValid() {
	j := &Job{}
	t := time.AfterFunc(time.Hour, func() { j.ID = 2 })
	if t.Stop() {
		j.ID = 1
	}
}

func afterFuncReset() {
	j := &Job{}
	t := time.AfterFunc(time.Hour, func() { j.ID++ }) // want "SAFE008"
	t.Reset(0) // want "SAFE003"
}

func afterFuncResetNoCapture() {
	t := time.AfterFunc(time.Hour, func() {})
	t.Reset(0)
}

func newTimerReset() {
	t := time.NewTimer(time.Hour)
	t.Reset(time.Second)
}

// 3. runtime.AddCleanup.
func addCleanup() {
	j := &Job{}
	k := new(int)
	runtime.AddCleanup(k, func(int) { j.ID = 2 }, 0)
	j.ID = 1 // want "SAFE003"
}

// 4. os/exec.Cmd.Start field-sink activation (Stdout, Stderr, Stdin) + Wait join + *os.File control.
func execStdoutRace() error {
	var buf bytes.Buffer
	cmd := exec.Command("true")
	cmd.Stdout = &buf
	if err := cmd.Start(); err != nil {
		return err
	}
	buf.WriteString("x") // want "SAFE003"
	return cmd.Wait()
}

func execStderrRace() error {
	var buf bytes.Buffer
	cmd := exec.Command("true")
	cmd.Stderr = &buf
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = buf.Len() // want "SAFE003"
	return cmd.Wait()
}

func execStdinRace() error {
	in := strings.NewReader("hi")
	cmd := exec.Command("cat")
	cmd.Stdin = in
	if err := cmd.Start(); err != nil {
		return err
	}
	_, _ = in.ReadByte() // want "SAFE003"
	return cmd.Wait()
}

func execAfterWaitClean() (string, error) {
	var buf bytes.Buffer
	cmd := exec.Command("true")
	cmd.Stdout = &buf
	if err := cmd.Start(); err != nil {
		return "", err
	}
	if err := cmd.Wait(); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func execOSFileClean() error {
	cmd := exec.Command("true")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Wait()
}

// 5. Struct-field callback sinks: sync.Pool.New, http.Server.Handler, http.Server.ConnState, httptrace.ClientTrace.
func poolNewSink() *sync.Pool {
	n := 0
	p := &sync.Pool{New: func() any { n++; return new(int) }} // want "SAFE008"
	n = 5
	return p
}

type servedHandler struct{ n int }

func (h *servedHandler) ServeHTTP(http.ResponseWriter, *http.Request) { // want ServeHTTP:"ownership summary"
	h.n++ // want "SAFE008"
}

func httpServerHandlerSink() *http.Server {
	return &http.Server{Handler: &servedHandler{}}
}

func httpServerConnStateSink() *http.Server {
	n := 0
	srv := &http.Server{ConnState: func(_ net.Conn, _ http.ConnState) { n++ }} // want "SAFE008"
	n = 5
	return srv
}

func httpTraceSink(ctx context.Context) context.Context {
	n := 0
	tr := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { n++ }} // want "SAFE008"
	n = 2
	return httptrace.WithClientTrace(ctx, tr)
}

// 6. testing.B.RunParallel and conditional testing.T.Run.
func benchRunParallel(b *testing.B) {
	n := 0
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			n++ // want "SAFE008"
		}
	})
}

func subtestParallel(t *testing.T) {
	n := 0
	t.Run("p", func(t *testing.T) {
		t.Parallel()
		n++ // want "SAFE008"
	})
}

func subtestSync(t *testing.T) {
	n := 0
	t.Run("s", func(t *testing.T) {
		n++
	})
	_ = n // want "SAFE003"
}

// 7. Interface entry points: log/slog.New and expvar.Publish.
type countingSlogHandler struct {
	slog.Handler
	n int
}

func (h *countingSlogHandler) Handle(ctx context.Context, r slog.Record) error { // want Handle:"ownership summary"
	h.n++ // want "SAFE008"
	return h.Handler.Handle(ctx, r)
}

func slogNewHandler(base slog.Handler) *slog.Logger {
	return slog.New(&countingSlogHandler{Handler: base}) // want "SAFE002"
}

func expvarPublishHandler() {
	n := 0
	expvar.Publish("cc_test", expvar.Func(func() any { n++; return n })) // want "SAFE008"
	n = 5                                                                 // want "SAFE003"
}

// 8. Value-container resolvers: map-driven routes, slice-driven routes, and factories.
func mapRoutes(mux *http.ServeMux) {
	seen := 0
	routes := map[string]http.HandlerFunc{
		"/a": func(http.ResponseWriter, *http.Request) {
			seen++ // want "SAFE008"
		},
	}
	for p, h := range routes {
		mux.HandleFunc(p, h) // want "SAFE003"
	}
}

func sliceRoutes(mux *http.ServeMux) {
	seen := 0
	hs := []http.HandlerFunc{
		func(http.ResponseWriter, *http.Request) {
			seen++ // want "SAFE008"
		},
	}
	for _, h := range hs { // want "SAFE003"
		mux.HandleFunc("/s", h)
	}
}

func makeFactoryHandler() http.HandlerFunc {
	hits := 0
	return func(http.ResponseWriter, *http.Request) {
		hits++ // want "SAFE008"
	}
}

func factoryRoute(mux *http.ServeMux) {
	mux.HandleFunc("/f", makeFactoryHandler())
}

// 9. Synchronous controls must stay completely clean.
func syncControls(xs []int, m *sync.Map, o *sync.Once) {
	n := 0
	sort.Slice(xs, func(i, j int) bool { n++; return xs[i] < xs[j] })
	slices.SortFunc(xs, func(a, b int) int { n++; return a - b })
	m.Range(func(k, v any) bool { n++; return true })
	o.Do(func() { n++ })
	j := &Job{}
	seq := func(yield func(int) bool) {
		j.ID++
		yield(j.ID)
	}
	next, stop := iter.Pull(iter.Seq[int](seq))
	defer stop()
	j.ID = 1
	_, _ = next()
	j.ID = 3
	_ = n
}
`
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{"contracts/contracts.go": src})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "contracts")
}

// TestCheckConcurrencyContractsRejectsMissingFieldAndMethod verifies that checkConcurrencyContracts
// fails when a registered struct field or interface method is missing from its package.
func TestCheckConcurrencyContractsRejectsMissingFieldAndMethod(t *testing.T) {
	t.Run("missing struct field", func(t *testing.T) {
		pkg := types.NewPackage("sync", "sync")
		emptyStruct := types.NewStruct(nil, nil)
		tn := types.NewTypeName(0, pkg, "Pool", nil)
		types.NewNamed(tn, emptyStruct, nil)
		pkg.Scope().Insert(tn)

		err := checkConcurrencyContracts(pkg)
		if err == nil || !strings.Contains(err.Error(), "has no field New") {
			t.Fatalf("expected missing field New error, got %v", err)
		}
	})

	t.Run("missing interface method", func(t *testing.T) {
		pkg := types.NewPackage("expvar", "expvar")
		emptyIface := types.NewInterfaceType(nil, nil).Complete()
		tn := types.NewTypeName(0, pkg, "Var", nil)
		types.NewNamed(tn, emptyIface, nil)
		pkg.Scope().Insert(tn)

		err := checkConcurrencyContracts(pkg)
		if err == nil || !strings.Contains(err.Error(), "has no method String") {
			t.Fatalf("expected missing method String error, got %v", err)
		}
	})
}
