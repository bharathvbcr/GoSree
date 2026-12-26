package ownership_test

import "testing"

func TestWaitGroupGoCounterValidation(t *testing.T) {
	t.Run("strayDone", func(t *testing.T) {
		const src = `package p

import "sync"

type Job struct{ ID int }

func f() {
	var wg sync.WaitGroup
	j := &Job{}
	wg.Go(func() { j.ID = 2 })
	wg.Done()
	wg.Wait()
	j.ID = 1
}
`
		if got := advDiagLines(t, src, "SAFE003"); len(got) == 0 {
			t.Fatal("expected SAFE003 for post-Wait write after stray WaitGroup.Done, got none")
		}
	})

	t.Run("negativeAdd", func(t *testing.T) {
		const src = `package p

import "sync"

type Job struct{ ID int }

func f() {
	var wg sync.WaitGroup
	j := &Job{}
	wg.Go(func() { j.ID = 2 })
	wg.Add(-1)
	wg.Wait()
	j.ID = 1
}
`
		if got := advDiagLines(t, src, "SAFE003"); len(got) == 0 {
			t.Fatal("expected SAFE003 for post-Wait write after WaitGroup.Add(-1), got none")
		}
	})

	t.Run("leakedWaitGroup", func(t *testing.T) {
		const src = `package p

import "sync"

type Job struct{ ID int }

func leak(w *sync.WaitGroup) { w.Done() }

func f() {
	var wg sync.WaitGroup
	j := &Job{}
	wg.Go(func() { j.ID = 2 })
	leak(&wg)
	wg.Wait()
	j.ID = 1
}
`
		if got := advDiagLines(t, src, "SAFE003"); len(got) == 0 {
			t.Fatal("expected SAFE003 when WaitGroup leaks to unmodeled call, got none")
		}
	})

	t.Run("balancedWaitGroupGoClean", func(t *testing.T) {
		const src = `package p

import "sync"

type Job struct{ ID int }

func f() {
	var wg sync.WaitGroup
	j := &Job{}
	wg.Go(func() { j.ID = 2 })
	wg.Wait()
	j.ID = 1
}
`
		if got := advDiagLines(t, src, "SAFE003"); len(got) != 0 {
			t.Fatalf("expected balanced WaitGroup.Go join to be clean, got %v", got)
		}
	})
}

func TestAfterFuncTimerReset(t *testing.T) {
	t.Run("timerResetReportsSAFE003AndSAFE008", func(t *testing.T) {
		const src = `package p

import "time"

type Job struct{ Runs int }

func f() {
	j := &Job{}
	t := time.AfterFunc(time.Hour, func() { j.Runs++ })
	t.Reset(0)
}
`
		if got := advDiagLines(t, src, "SAFE003"); len(got) == 0 {
			t.Fatal("expected SAFE003 on Timer.Reset re-running AfterFunc closure, got none")
		}
		if got := advDiagLines(t, src, "SAFE008"); len(got) == 0 {
			t.Fatal("expected SAFE008 on concurrent write in resettable AfterFunc closure, got none")
		}
	})

	t.Run("timerResetSuppressesStopJoin", func(t *testing.T) {
		const src = `package p

import "time"

type Job struct{ ID int }

func f(cond bool) {
	j := &Job{}
	t := time.AfterFunc(time.Hour, func() { j.ID = 2 })
	if cond {
		t.Reset(0)
	}
	if t.Stop() {
		j.ID = 1
	}
}
`
		if got := advDiagLines(t, src, "SAFE003"); len(got) == 0 {
			t.Fatal("expected SAFE003 when Timer.Reset suppresses Stop() join, got none")
		}
	})

	t.Run("nonResetAfterFuncStopJoinClean", func(t *testing.T) {
		const src = `package p

import "time"

type Job struct{ ID int }

func f() {
	j := &Job{}
	t := time.AfterFunc(time.Hour, func() { j.ID = 2 })
	if t.Stop() {
		j.ID = 1
	}
}
`
		if got := advDiagLines(t, src, "SAFE003"); len(got) != 0 {
			t.Fatalf("expected non-reset AfterFunc with Stop() join to be clean, got %v", got)
		}
		if got := advDiagLines(t, src, "SAFE008"); len(got) != 0 {
			t.Fatalf("expected non-reset AfterFunc to have no SAFE008, got %v", got)
		}
	})

	t.Run("escapingTimerDisablesOwnedCapture", func(t *testing.T) {
		const src = `package p

import "time"

type Job struct{ ID int }

func keep(t *time.Timer) *time.Timer { return t }

func f(out chan *Job) {
	j := &Job{}
	t := time.AfterFunc(time.Hour, func() { out <- j })
	_ = keep(t)
}
`
		if got := advDiagLines(t, src, "SAFE002"); len(got) == 0 {
			t.Fatal("expected SAFE002 when escaping Timer disables closureIsGoroutineBody, got none")
		}
	})
}

func TestExpandedSpawnersAndHandlers(t *testing.T) {
	t.Run("runtimeAddCleanup", func(t *testing.T) {
		t.Parallel()
		const src = `package p

import "runtime"

type Job struct{ ID int }

func f() {
	j := &Job{}
	k := new(int)
	runtime.AddCleanup(k, func(int) { j.ID = 2 }, 0)
	j.ID = 1
}
`
		if got := advDiagLines(t, src, "SAFE003"); len(got) == 0 {
			t.Fatal("expected SAFE003 for use after runtime.AddCleanup capture, got none")
		}
	})

	t.Run("httpServerHandler", func(t *testing.T) {
		const src = `package p

import "net/http"

type Served struct{ n int }

func (c *Served) ServeHTTP(http.ResponseWriter, *http.Request) { c.n++ }

func server() *http.Server {
	return &http.Server{Handler: &Served{}}
}
`
		if got := advDiagLines(t, src, "SAFE008"); len(got) == 0 {
			t.Fatal("expected SAFE008 for http.Server.Handler shared write, got none")
		}
	})

	t.Run("httpServerConnState", func(t *testing.T) {
		const src = `package p

import (
	"net"
	"net/http"
)

func server() *http.Server {
	n := 0
	return &http.Server{ConnState: func(net.Conn, http.ConnState) { n++ }}
}
`
		if got := advDiagLines(t, src, "SAFE008"); len(got) == 0 {
			t.Fatal("expected SAFE008 for http.Server.ConnState shared write, got none")
		}
	})

	t.Run("syncPoolNew", func(t *testing.T) {
		const src = `package p

import "sync"

func makePool() *sync.Pool {
	n := 0
	return &sync.Pool{New: func() any { n++; return new(int) }}
}
`
		if got := advDiagLines(t, src, "SAFE008"); len(got) == 0 {
			t.Fatal("expected SAFE008 for sync.Pool.New shared write, got none")
		}
	})

	t.Run("httptraceClientTrace", func(t *testing.T) {
		const src = `package p

import (
	"context"
	"net/http/httptrace"
)

func withTrace(ctx context.Context) context.Context {
	n := 0
	tr := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { n++ }}
	return httptrace.WithClientTrace(ctx, tr)
}
`
		if got := advDiagLines(t, src, "SAFE008"); len(got) == 0 {
			t.Fatal("expected SAFE008 for httptrace.ClientTrace hook shared write, got none")
		}
	})

	t.Run("testingBRunParallel", func(t *testing.T) {
		const src = `package p

import "testing"

func bench(b *testing.B) {
	n := 0
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			n++
		}
	})
}
`
		if got := advDiagLines(t, src, "SAFE008"); len(got) == 0 {
			t.Fatal("expected SAFE008 for testing.B.RunParallel shared write, got none")
		}
	})

	t.Run("expvarPublish", func(t *testing.T) {
		const src = `package p

import "expvar"

func pub() {
	n := 0
	expvar.Publish("p_n", expvar.Func(func() any { n++; return n }))
	n = 5
}
`
		if got := advDiagLines(t, src, "SAFE003"); len(got) == 0 {
			t.Fatal("expected SAFE003 for write after expvar.Publish, got none")
		}
		if got := advDiagLines(t, src, "SAFE008"); len(got) == 0 {
			t.Fatal("expected SAFE008 for concurrent write in expvar.Func, got none")
		}
	})

	t.Run("slogNew", func(t *testing.T) {
		const src = `package p

import (
	"context"
	"log/slog"
)

type countHandler struct {
	slog.Handler
	n int
}

func (h *countHandler) Handle(ctx context.Context, r slog.Record) error {
	h.n++
	return h.Handler.Handle(ctx, r)
}

func mk(base slog.Handler) *slog.Logger {
	return slog.New(&countHandler{Handler: base})
}
`
		if got := advDiagLines(t, src, "SAFE008"); len(got) == 0 {
			t.Fatal("expected SAFE008 for slog.New handler shared write, got none")
		}
		// slog.Handler is an interface, so there is no shareable override for it (#98's policy:
		// an interface override trusts every implementation). The unverified parameter base
		// registered inside the handler must therefore be reported, as an embedded
		// context.Context parameter is in sp_launder.
		if got := advDiagLines(t, src, "SAFE002"); len(got) == 0 {
			t.Fatal("expected SAFE002 for unverified slog.Handler parameter registered by slog.New, got none")
		}
	})

	t.Run("execCmdStartNonFile", func(t *testing.T) {
		const src = `package p

import (
	"bytes"
	"os/exec"
)

func run() error {
	var buf bytes.Buffer
	cmd := exec.Command("true")
	cmd.Stdout = &buf
	if err := cmd.Start(); err != nil {
		return err
	}
	buf.WriteString("x")
	return cmd.Wait()
}
`
		if got := advDiagLines(t, src, "SAFE003"); len(got) == 0 {
			t.Fatal("expected SAFE003 for buffer write between exec.Cmd.Start and Wait, got none")
		}
	})

	t.Run("execCmdStartAfterWaitClean", func(t *testing.T) {
		const src = `package p

import (
	"bytes"
	"os/exec"
)

func run() (string, error) {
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
`
		if got := advDiagLines(t, src, "SAFE003"); len(got) != 0 {
			t.Fatalf("expected buffer read after exec.Cmd.Wait to be clean, got %v", got)
		}
	})

	t.Run("execCmdStartOSFileClean", func(t *testing.T) {
		const src = `package p

import (
	"os"
	"os/exec"
)

func run(f *os.File) error {
	cmd := exec.Command("true")
	cmd.Stdout = f
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = f.Name()
	return cmd.Wait()
}
`
		if got := advDiagLines(t, src, "SAFE003"); len(got) != 0 {
			t.Fatalf("expected *os.File Stdout to not be treated as copying goroutine transfer, got %v", got)
		}
	})

	t.Run("mapTableRoutes", func(t *testing.T) {
		const src = `package p

import "net/http"

func routes(mux *http.ServeMux) {
	seen := 0
	table := map[string]http.HandlerFunc{
		"/a": func(http.ResponseWriter, *http.Request) {
			seen++
		},
	}
	for path, h := range table {
		mux.HandleFunc(path, h)
	}
}
`
		if got := advDiagLines(t, src, "SAFE008"); len(got) == 0 {
			t.Fatal("expected SAFE008 for handler registered from local map iteration, got none")
		}
	})

	t.Run("synchronousCallbacksClean", func(t *testing.T) {
		const src = `package p

import (
	"iter"
	"slices"
	"sort"
	"sync"
)

type Job struct{ ID int }

func controls(xs []int, m *sync.Map, o *sync.Once) {
	n := 0
	sort.Slice(xs, func(i, j int) bool { n++; return xs[i] < xs[j] })
	slices.SortFunc(xs, func(a, b int) int { n++; return a - b })
	m.Range(func(k, v any) bool { n++; return true })
	n = 5
	_ = n

	j := &Job{}
	o.Do(func() { j.ID = 2 })
	j.ID = 1

	seq := func(yield func(int) bool) {
		j.ID++
		yield(j.ID)
	}
	next, stop := iter.Pull(iter.Seq[int](seq))
	defer stop()
	j.ID = 2
	_, _ = next()
	j.ID = 3

	for x := range slices.Values([]int{1, 2}) {
		j.ID += x
	}
	j.ID = 4
}
`
		if got := advDiagLines(t, src, "SAFE003"); len(got) != 0 {
			t.Fatalf("unexpected SAFE003 on synchronous callbacks: %v", got)
		}
		if got := advDiagLines(t, src, "SAFE008"); len(got) != 0 {
			t.Fatalf("unexpected SAFE008 on synchronous callbacks: %v", got)
		}
	})
}
