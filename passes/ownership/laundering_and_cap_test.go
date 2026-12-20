package ownership_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/bharathvbcr/gosree/passes/ownership"
)

const canonicalCapSrc = `package cap

type Mut[T any] = *T
type Ref[T any] = *T
type Mub[T any] = *T
type Rob[T any] = *T
type Iso[T any] = *T
type Imm[T any] = *T

func Move[T any](x T) T           { return x }
func BorrowMut[T any](x *T) Mut[T] { return x }
func Borrow[T any](x *T) Ref[T]    { return x }
func BorrowRef[T any](x *T) Ref[T] { return x }
func BorrowMub[T any](x *T) Mub[T] { return x }
func BorrowRob[T any](x *T) Rob[T] { return x }
`

const decoyCapSrc = `package cap

type Iso[T any] = *T
func Move[T any](x T) T { return x }
`

func TestLaunderingAndStrictCap(t *testing.T) {
	files := map[string]string{
		"github.com/bharathvbcr/gosree/cap/cap.go": canonicalCapSrc,
		"example.com/fake/cap/cap.go":              decoyCapSrc,
		"p/p.go": `package p

import (
	"context"
	"net"

	"github.com/bharathvbcr/gosree/cap"
	fakecap "example.com/fake/cap"
)

type Job struct{ ID int }

func runCancel(f context.CancelFunc) { f() }

// 1. context.CancelFunc laundering via goroutine argument.
func cancelFuncGo() {
	n := 0
	go runCancel(context.CancelFunc(func() { n++ }))
	n = 5 // want "SAFE003:"
}

// 2. context.CancelFunc laundering via channel send.
func cancelFuncSend(ch chan context.CancelFunc) {
	j := &Job{}
	ch <- func() { j.ID++ }
	j.ID = 1 // want "SAFE003:"
}

// 3. context.CancelFunc laundering via captured local cell.
func cancelFuncLocalCell() {
	n := 0
	f := context.CancelFunc(func() { n++ })
	go func() { f() }()
	n = 5 // want "SAFE003:"
}

// 4. Custom context.Context local-cell laundering.
type jobCtx struct {
	context.Context
	j *Job
}

func customContextLocalCell() {
	j := &Job{}
	var c context.Context = jobCtx{Context: context.Background(), j: j}
	go func() { c.(jobCtx).j.ID = 2 }()
	j.ID = 1 // want "SAFE003:"
}

// 5. Custom net.Listener local-cell laundering.
type fakeListener struct{ n int }

func (l *fakeListener) Accept() (net.Conn, error) { l.n++; return nil, nil } // want Accept:"ownership summary"
func (l *fakeListener) Close() error              { return nil }             // want Close:"ownership summary"
func (l *fakeListener) Addr() net.Addr            { return nil }             // want Addr:"ownership summary"

func customListenerLocalCell() {
	fl := &fakeListener{}
	var l net.Listener = fl
	go func() { _, _ = l.Accept() }()
	fl.n = 5 // want "SAFE003:"
}

// 6. Idiomatic stdlib context.Context, context.CancelFunc, net.Listener, and non-capturing funcs stay clean.
func noop() {}

func idiomaticStdlib() {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		_ = ctx.Err()
		cancel()
	}()
	_ = ctx.Err()
	cancel()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return
	}
	go func() { _, _ = ln.Accept() }()
	_ = ln.Addr()

	f := context.CancelFunc(noop)
	go runCancel(f)
	f()
}

// 7. User alias of cap.Iso[T] is recognized.
type Owned[T any] = cap.Iso[T]

func takeOwned(j Owned[Job]) {
	go func() { j.ID++ }()
}

// 8. Decoy fake/cap.Move is NOT treated as cap.Move.
func decoyFakeMove() int {
	j := &Job{}
	k := fakecap.Move(j)
	j.ID = 1
	return k.ID
}
`,
	}

	dir, cleanup, err := analysistest.WriteFiles(files)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	analysistest.Run(t, dir, ownership.Analyzer, "p")
}
