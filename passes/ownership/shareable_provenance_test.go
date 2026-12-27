package ownership_test

import (
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

const canonicalCapForOwnership = `package cap

type Mut[T any] = *T
type Ref[T any] = *T
type Mub[T any] = *T
type Rob[T any] = *T
type Iso[T any] = *T
type Imm[T any] = *T

func Move[T any](x T) T { return x }
func BorrowMut[T any](x *T) Mut[T] { return x }
func Borrow[T any](x *T) Ref[T] { return x }
`

const fakeCapForOwnership = `package cap

type Iso[T any] = *T

func Move[T any](x T) T { return x }
`

func TestShareableProvenanceAndCrossHelperLaundering(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"github.com/bharathvbcr/gosree/cap/cap.go": canonicalCapForOwnership,
		"example.com/fake/cap/cap.go":              fakeCapForOwnership,
		"prov/prov.go": `package prov

import (
	"context"
	"net"
	"time"

	"github.com/bharathvbcr/gosree/cap"
	fakecap "example.com/fake/cap"
)

type Job struct{ ID int }

// --- Cross-helper context.CancelFunc laundering ---

func makeCancel(j *Job) context.CancelFunc {
	return func() { j.ID++ }
}

func launderCancelViaHelperGo() {
	j := &Job{}
	f := makeCancel(j)
	go func() { f() }()
	j.ID = 1 // want "SAFE003"
}

func launderCancelViaHelperChan(ch chan context.CancelFunc) {
	j := &Job{}
	ch <- makeCancel(j)
	j.ID = 1 // want "SAFE003"
}

// --- Cross-helper context.Context laundering ---

type mutableCtx struct {
	context.Context
	j *Job
}

func makeCustomCtx(j *Job) context.Context {
	return mutableCtx{Context: context.Background(), j: j}
}

func launderCtxViaHelper() {
	j := &Job{}
	c := makeCustomCtx(j)
	go func() { c.(mutableCtx).j.ID = 2 }()
	j.ID = 1 // want "SAFE003"
}

// --- Cross-helper net.Listener laundering ---

type mutableListener struct {
	n int
}

func (l *mutableListener) Accept() (net.Conn, error) { l.n++; return nil, nil } // want Accept:"ownership summary"
func (l *mutableListener) Close() error              { return nil }             // want Close:"ownership summary"
func (l *mutableListener) Addr() net.Addr            { return nil }             // want Addr:"ownership summary"

func makeCustomListener(l *mutableListener) net.Listener {
	return l
}

func launderListenerViaHelper() {
	fl := &mutableListener{}
	ln := makeCustomListener(fl)
	go func() { _, _ = ln.Accept() }()
	fl.n = 5 // want "SAFE003"
}

// --- //gosree:imm concrete implementations remain shareable ---

//gosree:imm
type ImmCtx struct { // want ImmCtx:"imm"
	id int
}

func (ImmCtx) Deadline() (time.Time, bool) { return time.Time{}, false } // want Deadline:"ownership summary"
func (ImmCtx) Done() <-chan struct{}       { return nil }                // want Done:"ownership summary"
func (ImmCtx) Err() error                  { return nil }                // want Err:"ownership summary"
func (c ImmCtx) Value(any) any             { return c.id }               // want Value:"ownership summary"

//gosree:imm
type ImmListener struct { // want ImmListener:"imm"
	port int
}

func (ImmListener) Accept() (net.Conn, error) { return nil, nil } // want Accept:"ownership summary"
func (ImmListener) Close() error              { return nil }      // want Close:"ownership summary"
func (ImmListener) Addr() net.Addr            { return nil }      // want Addr:"ownership summary"

func shareImmContextAndListener() {
	var ctx context.Context = ImmCtx{id: 7}
	var ln net.Listener = ImmListener{port: 8080}
	go func() {
		_ = ctx.Value("k")
		_, _ = ln.Accept()
	}()
	go func() {
		_ = ctx.Value("k")
		_, _ = ln.Accept()
	}()
	_ = ctx.Err()
	_ = ln.Close()
}

// --- Standard-library provenance contracts remain shareable ---

func shareStdlibContextAndListener() {
	bg := context.Background()
	todo := context.TODO()
	ctx1, cancel1 := context.WithCancel(bg)
	defer cancel1()
	ctx2, cancel2 := context.WithTimeout(todo, time.Second)
	defer cancel2()
	ctx3, cancel3 := context.WithDeadline(ctx1, time.Now().Add(time.Second))
	defer cancel3()

	go func() {
		<-ctx1.Done()
		cancel1()
	}()
	go func() {
		<-ctx2.Done()
		cancel2()
	}()
	go func() {
		<-ctx3.Done()
		cancel3()
	}()
	cancel1()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return
	}
	go func() { _, _ = ln.Accept() }()
	_ = ln.Close()
}

// --- Nested cap.Iso alias works without SAFE002, while fake .../cap.Move is ignored ---

type OwnedL1[T any] = cap.Iso[T]
type OwnedJob = OwnedL1[Job]

func takeNestedIso(j OwnedJob) {
	go func() { j.ID++ }()
}

func fakeCapMoveDoesNotMove() {
	j := &Job{}
	_ = fakecap.Move(j)
	j.ID = 1
}

func realCapMoveMoves() {
	j := &Job{}
	_ = cap.Move(j)
	j.ID = 1 // want "SAFE003"
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	analysistest.Run(t, dir, ownership.Analyzer, "prov")
}
