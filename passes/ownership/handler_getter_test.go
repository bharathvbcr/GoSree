package ownership_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

// TestHandlerWriteThroughGetterOfAnotherPackage: a handler reaches the memory every request shares
// through a method of another package and passes it to a method that writes it. The walk back to
// the handler's shared memory stopped at a call result unless the callee's body was in this package
// and had one result, so every getter below hid the write. The callee's summary links its result to
// its receiver; the walk reads it now, at the result's own index.
func TestHandlerWriteThroughGetterOfAnotherPackage(t *testing.T) {
	t.Parallel()
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"getter/dep/dep.go": `package dep

type Loop struct{ runs int }

func (l *Loop) Run() { l.runs++ }

func NewLoop() *Loop { return &Loop{} }

type Gateway struct {
	Loop  *Loop
	plain *Loop
}

func New() *Gateway { return &Gateway{Loop: &Loop{}, plain: &Loop{}} }

func (g *Gateway) Plain() *Loop { return g.plain }

func (g *Gateway) Lookup() (*Loop, bool) { return g.plain, g.plain != nil }

// Pair returns a loop nothing else holds and the shared one, in that order.
func (g *Gateway) Pair() (*Loop, *Loop) { return &Loop{}, g.plain }

func (g *Gateway) Self() *Gateway { return g }
`,
		"getter/getter.go": `package getter

import (
	"net/http"

	"getter/dep"
)

type handler struct{ gw *dep.Gateway }

func (h *handler) viaField(http.ResponseWriter, *http.Request) {
	l := h.gw.Loop
	l.Run() // want "is passed to .*Loop..Run, which may write it"
}

func (h *handler) viaGetter(http.ResponseWriter, *http.Request) {
	l := h.gw.Plain()
	l.Run() // want "is passed to .*Loop..Run, which may write it"
}

func (h *handler) viaTuple(http.ResponseWriter, *http.Request) {
	l, ok := h.gw.Lookup()
	if !ok {
		return
	}
	l.Run() // want "is passed to .*Loop..Run, which may write it"
}

func (h *handler) viaPairFresh(http.ResponseWriter, *http.Request) {
	fresh, _ := h.gw.Pair()
	fresh.Run() // the first result is a new loop: not a finding
}

func (h *handler) viaPairShared(http.ResponseWriter, *http.Request) {
	_, shared := h.gw.Pair()
	shared.Run() // want "is passed to .*Loop..Run, which may write it"
}

func (h *handler) viaChain(http.ResponseWriter, *http.Request) {
	l := h.gw.Self().Plain()
	l.Run() // want "is passed to .*Loop..Run, which may write it"
}

func (h *handler) viaFresh(http.ResponseWriter, *http.Request) {
	l := dep.NewLoop()
	l.Run() // made for this request: not a finding
}

func register(mux *http.ServeMux) {
	mux.HandleFunc("/field", (&handler{gw: dep.New()}).viaField)
	mux.HandleFunc("/getter", (&handler{gw: dep.New()}).viaGetter)
	mux.HandleFunc("/tuple", (&handler{gw: dep.New()}).viaTuple)
	mux.HandleFunc("/pair-fresh", (&handler{gw: dep.New()}).viaPairFresh)
	mux.HandleFunc("/pair-shared", (&handler{gw: dep.New()}).viaPairShared)
	mux.HandleFunc("/chain", (&handler{gw: dep.New()}).viaChain)
	mux.HandleFunc("/fresh", (&handler{gw: dep.New()}).viaFresh)
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "getter")
}

// TestHandlerWriteThroughRecursiveGetter: getters of the handler's own package that recurse. A
// (value, ok) getter was not followed at all; a function's results are now solved as a fixpoint, so
// direct recursion, mutual recursion and a recursion that swaps its arguments all lead back to the
// shared loop. A new wrapper around the loop is not the loop: writing the wrapper's own field is
// clean, while writing through the wrapper to the shared loop is reported.
func TestHandlerWriteThroughRecursiveGetter(t *testing.T) {
	t.Parallel()
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{"getterrec/getterrec.go": `package getterrec

import "net/http"

type loop struct{ runs int }

type box struct {
	l *loop
	n int
}

type handler struct{ l *loop }

func (h *handler) rec(n int) (*loop, bool) {
	if n == 0 {
		return h.l, true
	}
	return h.rec(n - 1)
}

func (h *handler) a(n int) (*loop, bool) {
	if n == 0 {
		return h.l, true
	}
	return h.b(n - 1)
}

func (h *handler) b(n int) (*loop, bool) {
	if n == 0 {
		return nil, false
	}
	return h.a(n - 1)
}

func swap(x, y *loop, n int) *loop {
	if n == 0 {
		return x
	}
	return swap(y, x, n-1)
}

func (h *handler) boxed() *box { return &box{l: h.l} }

func (h *handler) serveRec(http.ResponseWriter, *http.Request) {
	l, _ := h.rec(3)
	l.runs++ // want "is written here by a handler"
}

func (h *handler) serveA(http.ResponseWriter, *http.Request) {
	l, _ := h.a(3)
	l.runs++ // want "is written here by a handler"
}

func (h *handler) serveB(http.ResponseWriter, *http.Request) {
	l, ok := h.b(3)
	if ok {
		l.runs++ // want "is written here by a handler"
	}
}

func (h *handler) serveSwap(http.ResponseWriter, *http.Request) {
	l := swap(&loop{}, h.l, 1)
	l.runs++ // want "is written here by a handler"
}

func (h *handler) serveBoxOwn(http.ResponseWriter, *http.Request) {
	b := h.boxed()
	b.n++ // the box is new: not a finding
}

func (h *handler) serveBoxContents(http.ResponseWriter, *http.Request) {
	b := h.boxed()
	b.l.runs++ // want "is written here by a handler"
}

func register(mux *http.ServeMux) {
	mux.HandleFunc("/rec", (&handler{l: &loop{}}).serveRec)
	mux.HandleFunc("/a", (&handler{l: &loop{}}).serveA)
	mux.HandleFunc("/b", (&handler{l: &loop{}}).serveB)
	mux.HandleFunc("/swap", (&handler{l: &loop{}}).serveSwap)
	mux.HandleFunc("/box", (&handler{l: &loop{}}).serveBoxOwn)
	mux.HandleFunc("/boxc", (&handler{l: &loop{}}).serveBoxContents)
}
`})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "getterrec")
}

// getterChain is a package whose handler calls the last of depth getters, each with two results and
// two returns that both call the one before. leaf is what the first getter returns; want is the
// expectation comment on the handler's write.
func getterChain(depth int, leaf, want string) string {
	var b strings.Builder
	b.WriteString(`package getterchain

import (
	"errors"
	"net/http"
)

var errX = errors.New("x")

type loop struct{ runs int }

type handler struct {
	l    *loop
	fail bool
}

func (h *handler) g0() (*loop, error) {
	if h.fail {
		return nil, errX
	}
	return `)
	b.WriteString(leaf)
	b.WriteString(", nil\n}\n\n")
	for i := 1; i <= depth; i++ {
		fmt.Fprintf(&b, "func (h *handler) g%d() (*loop, error) {\n\tif h.fail {\n\t\treturn h.g%d()\n\t}\n\tl, err := h.g%d()\n\treturn l, err\n}\n\n", i, i-1, i-1)
	}
	fmt.Fprintf(&b, "func (h *handler) serve(http.ResponseWriter, *http.Request) {\n\tl, err := h.g%d()\n\tif err != nil {\n\t\treturn\n\t}\n\tl.runs++%s\n}\n\n", depth, want)
	b.WriteString("func register(mux *http.ServeMux) {\n\tmux.HandleFunc(\"/\", (&handler{l: &loop{}}).serve)\n}\n")
	return b.String()
}

// TestHandlerWriteGetterChainTerminates: a handler calls the last of 24 getters, each with two
// results and two returns that both call the one before. Following each return once per path walks
// the chain 2^24 times when it leads nowhere, which took 66 s; each function's results are now
// computed once. The chain that ends in the handler's loop is still reported, and the one that ends
// in a new loop is still clean.
//
// The bound is against a chain of one getter analysed just before, not a number of seconds: most of
// either run is loading net/http, which takes as long as the machine is busy. The deep chain may
// take three times the shallow one plus ten seconds; walked once per path it takes a minute more
// than the shallow one on an idle machine.
func TestHandlerWriteGetterChainTerminates(t *testing.T) {
	const depth = 24
	analyse := func(t *testing.T, depth int, leaf, want string) time.Duration {
		t.Helper()
		dir, cleanup, err := analysistest.WriteFiles(map[string]string{"getterchain/getterchain.go": getterChain(depth, leaf, want)})
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		start := time.Now()
		analysistest.Run(t, dir, ownership.Analyzer, "getterchain")
		return time.Since(start)
	}
	for name, c := range map[string]struct{ leaf, want string }{
		"leads to the shared loop": {"h.l", ` // want "is written here by a handler"`},
		"leads to a new loop":      {"&loop{}", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			shallow := analyse(t, 1, c.leaf, c.want)
			deep := analyse(t, depth, c.leaf, c.want)
			if limit := 3*shallow + 10*time.Second; deep > limit {
				t.Fatalf("analysing a chain of %d two-return getters took %s; a chain of one took %s (want under %s)", depth, deep, shallow, limit)
			}
		})
	}
}

// TestHandlerWriteThroughWrappedGetters exercises cross-package and same-package getters returning
// shared memory inside freshly allocated containers (*Box, (*Box, bool), []*Loop, map[string]*Loop,
// nested *Outer, any(&Box), value Box, value [1]*Loop) along with fresh-wrapper negative controls,
// sibling-field discrimination, and cyclic linked-list termination.
func TestHandlerWriteThroughWrappedGetters(t *testing.T) {
	t.Run("cross-package", func(t *testing.T) {
		dir, cleanup, err := analysistest.WriteFiles(map[string]string{
			"wrap/dep/dep.go": `package dep

type Loop struct{ runs int }

func (l *Loop) Run() { l.runs++ }

func NewLoop() *Loop { return &Loop{} }

type Box struct {
	L *Loop
	N int
}

func (b *Box) Touch() { b.N++ }

type Outer struct {
	Box *Box
	N   int
}

func (o *Outer) Touch() { o.N++ }

type Gateway struct {
	plain *Loop
}

func New() *Gateway { return &Gateway{plain: &Loop{}} }

func (g *Gateway) Plain() *Loop                   { return g.plain }
func (g *Gateway) BoxVal() Box                    { return Box{L: g.plain} }
func (g *Gateway) ArrVal() [1]*Loop               { return [1]*Loop{g.plain} }
func (g *Gateway) Boxed() *Box                    { return &Box{L: g.plain} }
func (g *Gateway) BoxedOK() (*Box, bool)          { return &Box{L: g.plain}, true }
func (g *Gateway) Slice() []*Loop                 { return []*Loop{g.plain} }
func (g *Gateway) AppendSlice() []*Loop           { return append([]*Loop(nil), g.plain) }
func (g *Gateway) Map() map[string]*Loop          { return map[string]*Loop{"k": g.plain} }
func (g *Gateway) Nested() *Outer                 { return &Outer{Box: &Box{L: g.plain}} }
func (g *Gateway) AnyBoxed() any                  { return &Box{L: g.plain} }
`,
			"wrap/wrap.go": `package wrap

import (
	"net/http"

	"wrap/dep"
)

type handler struct{ gw *dep.Gateway }

func (h *handler) viaPlain(http.ResponseWriter, *http.Request) {
	l := h.gw.Plain()
	l.Run() // want "is passed to .*Loop..Run, which may write it"
}

func (h *handler) viaBoxVal(http.ResponseWriter, *http.Request) {
	b := h.gw.BoxVal()
	b.L.Run() // want "is passed to .*Loop..Run, which may write it"
}

func (h *handler) viaArrVal(http.ResponseWriter, *http.Request) {
	a := h.gw.ArrVal()
	a[0].Run() // want "is passed to .*Loop..Run, which may write it"
}

func (h *handler) viaBoxed(http.ResponseWriter, *http.Request) {
	b := h.gw.Boxed()
	b.L.Run() // want "is passed to .*Loop..Run, which may write it"
}

func (h *handler) viaBoxedOK(http.ResponseWriter, *http.Request) {
	b, ok := h.gw.BoxedOK()
	if !ok {
		return
	}
	b.L.Run() // want "is passed to .*Loop..Run, which may write it"
}

func (h *handler) viaSlice(http.ResponseWriter, *http.Request) {
	s := h.gw.Slice()
	s[0].Run() // want "is passed to .*Loop..Run, which may write it"
}

func (h *handler) viaAppendSlice(http.ResponseWriter, *http.Request) {
	s := h.gw.AppendSlice()
	s[0].Run() // want "is passed to .*Loop..Run, which may write it"
}

func (h *handler) viaMap(http.ResponseWriter, *http.Request) {
	m := h.gw.Map()
	m["k"].Run() // want "is passed to .*Loop..Run, which may write it"
}

func (h *handler) viaMapOK(http.ResponseWriter, *http.Request) {
	m := h.gw.Map()
	if l, ok := m["k"]; ok {
		l.Run() // want "is passed to .*Loop..Run, which may write it"
	}
}

func (h *handler) viaMapRange(http.ResponseWriter, *http.Request) {
	for _, l := range h.gw.Map() {
		l.Run() // want "is passed to .*Loop..Run, which may write it"
	}
}

func (h *handler) viaNested(http.ResponseWriter, *http.Request) {
	o := h.gw.Nested()
	o.Box.L.Run() // want "is passed to .*Loop..Run, which may write it"
}

func (h *handler) viaAnyBoxed(http.ResponseWriter, *http.Request) {
	b := h.gw.AnyBoxed().(*dep.Box)
	b.L.Run() // want "is passed to .*Loop..Run, which may write it"
}

// Negative controls: mutating only fresh containers must not be flagged.
func (h *handler) freshBoxTouch(http.ResponseWriter, *http.Request) {
	b := h.gw.Boxed()
	b.Touch()
}

func (h *handler) freshBoxField(http.ResponseWriter, *http.Request) {
	b := h.gw.Boxed()
	b.N++
}

func (h *handler) freshOuterTouch(http.ResponseWriter, *http.Request) {
	o := h.gw.Nested()
	o.Touch()
}

func (h *handler) freshInnerTouch(http.ResponseWriter, *http.Request) {
	o := h.gw.Nested()
	o.Box.Touch()
}

func (h *handler) freshAnyBoxTouch(http.ResponseWriter, *http.Request) {
	b := h.gw.AnyBoxed().(*dep.Box)
	b.Touch()
}

func (h *handler) freshMapWrite(http.ResponseWriter, *http.Request) {
	m := h.gw.Map()
	m["x"] = dep.NewLoop()
}

func register(mux *http.ServeMux) {
	mux.HandleFunc("/plain", (&handler{gw: dep.New()}).viaPlain)
	mux.HandleFunc("/boxval", (&handler{gw: dep.New()}).viaBoxVal)
	mux.HandleFunc("/arrval", (&handler{gw: dep.New()}).viaArrVal)
	mux.HandleFunc("/boxed", (&handler{gw: dep.New()}).viaBoxed)
	mux.HandleFunc("/boxedok", (&handler{gw: dep.New()}).viaBoxedOK)
	mux.HandleFunc("/slice", (&handler{gw: dep.New()}).viaSlice)
	mux.HandleFunc("/append", (&handler{gw: dep.New()}).viaAppendSlice)
	mux.HandleFunc("/map", (&handler{gw: dep.New()}).viaMap)
	mux.HandleFunc("/mapok", (&handler{gw: dep.New()}).viaMapOK)
	mux.HandleFunc("/maprange", (&handler{gw: dep.New()}).viaMapRange)
	mux.HandleFunc("/nested", (&handler{gw: dep.New()}).viaNested)
	mux.HandleFunc("/any", (&handler{gw: dep.New()}).viaAnyBoxed)
	mux.HandleFunc("/f1", (&handler{gw: dep.New()}).freshBoxTouch)
	mux.HandleFunc("/f2", (&handler{gw: dep.New()}).freshBoxField)
	mux.HandleFunc("/f3", (&handler{gw: dep.New()}).freshOuterTouch)
	mux.HandleFunc("/f4", (&handler{gw: dep.New()}).freshInnerTouch)
	mux.HandleFunc("/f5", (&handler{gw: dep.New()}).freshAnyBoxTouch)
	mux.HandleFunc("/f6", (&handler{gw: dep.New()}).freshMapWrite)
}
`,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		analysistest.Run(t, dir, ownership.Analyzer, "wrap")
	})

	t.Run("same-package", func(t *testing.T) {
		dir, cleanup, err := analysistest.WriteFiles(map[string]string{
			"wraplocal/wraplocal.go": `package wraplocal

import "net/http"

type loop struct{ runs int }

type box struct {
	l *loop
	n int
}

type outer struct {
	b *box
	n int
}

type pairBox struct {
	fresh  *loop
	shared *loop
}

type node struct {
	next *node
	val  int
}

type handler struct{ l *loop }

func (h *handler) plain() *loop            { return h.l }
func (h *handler) boxVal() box             { return box{l: h.l} }
func (h *handler) arrVal() [1]*loop        { return [1]*loop{h.l} }
func (h *handler) boxed() *box             { return &box{l: h.l} }
func (h *handler) boxedOK() (*box, bool)   { return &box{l: h.l}, true }
func (h *handler) slice() []*loop          { return []*loop{h.l} }
func (h *handler) appendSlice() []*loop    { return append([]*loop(nil), h.l) }
func (h *handler) mp() map[string]*loop    { return map[string]*loop{"k": h.l} }
func (h *handler) nested() *outer          { return &outer{b: &box{l: h.l}} }
func (h *handler) anyBoxed() any           { return &box{l: h.l} }

func (h *handler) viaPlain(http.ResponseWriter, *http.Request) {
	l := h.plain()
	l.runs++ // want "is written here by a handler"
}

func (h *handler) viaBoxVal(http.ResponseWriter, *http.Request) {
	b := h.boxVal()
	b.l.runs++ // want "is written here by a handler"
}

func (h *handler) viaArrVal(http.ResponseWriter, *http.Request) {
	a := h.arrVal()
	a[0].runs++ // want "is written here by a handler"
}

func (h *handler) viaBoxed(http.ResponseWriter, *http.Request) {
	b := h.boxed()
	b.l.runs++ // want "is written here by a handler"
}

func (h *handler) viaBoxedOK(http.ResponseWriter, *http.Request) {
	b, ok := h.boxedOK()
	if !ok {
		return
	}
	b.l.runs++ // want "is written here by a handler"
}

func (h *handler) viaSlice(http.ResponseWriter, *http.Request) {
	s := h.slice()
	s[0].runs++ // want "is written here by a handler"
}

func (h *handler) viaAppendSlice(http.ResponseWriter, *http.Request) {
	s := h.appendSlice()
	s[0].runs++ // want "is written here by a handler"
}

func (h *handler) viaMap(http.ResponseWriter, *http.Request) {
	m := h.mp()
	m["k"].runs++ // want "is written here by a handler"
}

func (h *handler) viaNested(http.ResponseWriter, *http.Request) {
	o := h.nested()
	o.b.l.runs++ // want "is written here by a handler"
}

func (h *handler) viaAnyBoxed(http.ResponseWriter, *http.Request) {
	b := h.anyBoxed().(*box)
	b.l.runs++ // want "is written here by a handler"
}

func (h *handler) viaSiblingShared(http.ResponseWriter, *http.Request) {
	p := &pairBox{fresh: &loop{}, shared: h.l}
	p.shared.runs++ // want "is written here by a handler"
}

// Negative controls: fresh containers, fresh sibling fields, and cyclic fresh linked lists.
func (h *handler) freshSibling(http.ResponseWriter, *http.Request) {
	p := &pairBox{fresh: &loop{}, shared: h.l}
	p.fresh.runs++
}

func (h *handler) freshBoxOwn(http.ResponseWriter, *http.Request) {
	b := h.boxed()
	b.n++
}

func (h *handler) freshNestedOwn(http.ResponseWriter, *http.Request) {
	o := h.nested()
	o.n++
	o.b.n++
}

func (h *handler) freshMapWrite(http.ResponseWriter, *http.Request) {
	m := h.mp()
	m["x"] = &loop{}
}

func (h *handler) freshSliceWrite(http.ResponseWriter, *http.Request) {
	s := h.slice()
	s[0] = &loop{}
}

func (h *handler) freshLinkedList(http.ResponseWriter, *http.Request) {
	head := &node{val: 1}
	for p := head; p != nil; p = p.next {
		p.val++
	}
}

func register(mux *http.ServeMux) {
	mux.HandleFunc("/plain", (&handler{l: &loop{}}).viaPlain)
	mux.HandleFunc("/boxval", (&handler{l: &loop{}}).viaBoxVal)
	mux.HandleFunc("/arrval", (&handler{l: &loop{}}).viaArrVal)
	mux.HandleFunc("/boxed", (&handler{l: &loop{}}).viaBoxed)
	mux.HandleFunc("/boxedok", (&handler{l: &loop{}}).viaBoxedOK)
	mux.HandleFunc("/slice", (&handler{l: &loop{}}).viaSlice)
	mux.HandleFunc("/append", (&handler{l: &loop{}}).viaAppendSlice)
	mux.HandleFunc("/map", (&handler{l: &loop{}}).viaMap)
	mux.HandleFunc("/nested", (&handler{l: &loop{}}).viaNested)
	mux.HandleFunc("/any", (&handler{l: &loop{}}).viaAnyBoxed)
	mux.HandleFunc("/sibs", (&handler{l: &loop{}}).viaSiblingShared)
	mux.HandleFunc("/sibf", (&handler{l: &loop{}}).freshSibling)
	mux.HandleFunc("/fbox", (&handler{l: &loop{}}).freshBoxOwn)
	mux.HandleFunc("/fnest", (&handler{l: &loop{}}).freshNestedOwn)
	mux.HandleFunc("/fmap", (&handler{l: &loop{}}).freshMapWrite)
	mux.HandleFunc("/fslice", (&handler{l: &loop{}}).freshSliceWrite)
	mux.HandleFunc("/flist", (&handler{l: &loop{}}).freshLinkedList)
}
`,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		analysistest.Run(t, dir, ownership.Analyzer, "wraplocal")
	})
}

// TestLocksetGuardedPointerInContainer verifies that SAFE009 (slotsOf) tracks dereference depth
// across container wrappers (*Box, []*Loop, map[string]*Loop) while leaving fresh wrapper fields clean.
func TestLocksetGuardedPointerInContainer(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"lockwrap/dep/dep.go": `package dep

type Loop struct{ runs int }

func (l *Loop) Run() { l.runs++ }

type Box struct {
	L *Loop
	N int
}

func (b *Box) Touch() { b.N++ }

func WrapBox(l *Loop) *Box              { return &Box{L: l} }
func WrapSlice(l *Loop) []*Loop         { return []*Loop{l} }
func WrapMap(l *Loop) map[string]*Loop  { return map[string]*Loop{"k": l} }
`,
		"lockwrap/lockwrap.go": `package lockwrap

import (
	"sync"

	"lockwrap/dep"
)

type store struct {
	mu sync.Mutex
	//gosree:guarded_by mu
	l *dep.Loop
}

func badBox(s *store) {
	s.mu.Lock()
	b := dep.WrapBox(s.l)
	s.mu.Unlock()
	b.L.Run() // want "is guarded by mu but is written here without holding it"
}

func badSlice(s *store) {
	s.mu.Lock()
	sl := dep.WrapSlice(s.l)
	s.mu.Unlock()
	sl[0].Run() // want "is guarded by mu but is written here without holding it"
}

func badMap(s *store) {
	s.mu.Lock()
	m := dep.WrapMap(s.l)
	s.mu.Unlock()
	m["k"].Run() // want "is guarded by mu but is written here without holding it"
}

func goodBoxOwn(s *store) {
	s.mu.Lock()
	b := dep.WrapBox(s.l)
	s.mu.Unlock()
	b.Touch()
	b.N++
}

func goodHeld(s *store) {
	s.mu.Lock()
	b := dep.WrapBox(s.l)
	b.L.Run()
	s.mu.Unlock()
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "lockwrap")
}
