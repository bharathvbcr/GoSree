package ownership_test

import (
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd/analysistest"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

// TestHandlerWriteWrapperMatrix verifies that SAFE008 detects concurrent writes through shared
// memory returned inside every container wrapper shape (both cross-package and same-package), while
// keeping mutations to fresh outer wrappers clean.
func TestHandlerWriteWrapperMatrix(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"matrix/dep/dep.go": `package dep

type Loop struct{ runs int }

func (l *Loop) Run() { l.runs++ }

func NewLoop() *Loop { return &Loop{} }

type Box struct {
	L *Loop
	n int
}

func (b *Box) Touch() { b.n++ }

type Outer struct {
	B *Box
	m int
}

func (o *Outer) Touch() { o.m++ }

type Gateway struct {
	plain *Loop
}

func New() *Gateway { return &Gateway{plain: &Loop{}} }

func (g *Gateway) Plain() *Loop                   { return g.plain }
func (g *Gateway) Boxed() *Box                    { return &Box{L: g.plain} }
func (g *Gateway) BoxedOK() (*Box, bool)          { return &Box{L: g.plain}, true }
func (g *Gateway) BoxedErr() (*Box, error)        { return &Box{L: g.plain}, nil }
func (g *Gateway) BoxVal() Box                    { return Box{L: g.plain} }
func (g *Gateway) Slice() []*Loop                 { return []*Loop{g.plain} }
func (g *Gateway) Map() map[string]*Loop          { return map[string]*Loop{"k": g.plain} }
func (g *Gateway) Nested() *Outer                 { return &Outer{B: &Box{L: g.plain}} }
func (g *Gateway) AnyBox() any                    { return &Box{L: g.plain} }
func (g *Gateway) Pair() (*Loop, *Loop)           { return &Loop{}, g.plain }
func WrapBox(l *Loop) *Box                        { return &Box{L: l} }
`,
		"matrix/matrix.go": `package matrix

import (
	"net/http"

	"matrix/dep"
)

type localLoop struct {
	runs  int
	inner *localLoop
}

type localBox struct {
	l *localLoop
	n int
}

type localOuter struct {
	b *localBox
	m int
}

type pairBox struct {
	shared *localLoop
	fresh  *localLoop
}

type handler struct {
	gw   *dep.Gateway
	loop *localLoop
	cond bool
}

// Same-package wrapper getters.
func (h *handler) localBoxed() *localBox            { return &localBox{l: h.loop} }
func (h *handler) localBoxedOK() (*localBox, bool)  { return &localBox{l: h.loop}, true }
func (h *handler) localBoxedErr() (*localBox, error) { return &localBox{l: h.loop}, nil }
func (h *handler) localBoxVal() localBox            { return localBox{l: h.loop} }
func (h *handler) localSlice() []*localLoop         { return []*localLoop{h.loop} }
func (h *handler) localMap() map[string]*localLoop  { return map[string]*localLoop{"k": h.loop} }
func (h *handler) localNested() *localOuter         { return &localOuter{b: &localBox{l: h.loop}} }
func (h *handler) localAnyBox() any                 { return &localBox{l: h.loop} }

// --- Cross-package wrapped return shapes (all must report SAFE008) ---

func (h *handler) viaBoxContents(http.ResponseWriter, *http.Request) {
	b := h.gw.Boxed()
	b.L.Run() // want "is passed to .*Loop..Run, which may write it"
}

func (h *handler) viaBoxOK(http.ResponseWriter, *http.Request) {
	b, ok := h.gw.BoxedOK()
	if !ok {
		return
	}
	b.L.Run() // want "is passed to .*Loop..Run, which may write it"
}

func (h *handler) viaBoxErr(http.ResponseWriter, *http.Request) {
	b, err := h.gw.BoxedErr()
	if err != nil {
		return
	}
	b.L.Run() // want "is passed to .*Loop..Run, which may write it"
}

func (h *handler) viaBoxVal(http.ResponseWriter, *http.Request) {
	b := h.gw.BoxVal()
	b.L.Run() // want "is passed to .*Loop..Run, which may write it"
}

func (h *handler) viaSlice(http.ResponseWriter, *http.Request) {
	s := h.gw.Slice()
	s[0].Run() // want "is passed to .*Loop..Run, which may write it"
}

func (h *handler) viaMapLookup(http.ResponseWriter, *http.Request) {
	m := h.gw.Map()
	m["k"].Run() // want "is passed to .*Loop..Run, which may write it"
}

func (h *handler) viaMapRange(http.ResponseWriter, *http.Request) {
	m := h.gw.Map()
	for _, l := range m {
		l.Run() // want "is passed to .*Loop..Run, which may write it"
	}
}

func (h *handler) viaNested(http.ResponseWriter, *http.Request) {
	o := h.gw.Nested()
	o.B.L.Run() // want "is passed to .*Loop..Run, which may write it"
}

func (h *handler) viaAnyBox(http.ResponseWriter, *http.Request) {
	b := h.gw.AnyBox().(*dep.Box)
	b.L.Run() // want "is passed to .*Loop..Run, which may write it"
}

func (h *handler) viaAppendRoundTrip(http.ResponseWriter, *http.Request) {
	var xs []*dep.Loop
	xs = append(xs, h.gw.Plain())
	xs[0].Run() // want "is passed to .*Loop..Run, which may write it"
}

func (h *handler) viaCopyRoundTrip(http.ResponseWriter, *http.Request) {
	dst := make([]*dep.Loop, 1)
	copy(dst, h.gw.Slice())
	dst[0].Run() // want "is passed to .*Loop..Run, which may write it"
}

func (h *handler) viaPhiBox(http.ResponseWriter, *http.Request) {
	var b *dep.Box
	if h.cond {
		b = h.gw.Boxed()
	} else {
		b = &dep.Box{L: dep.NewLoop()}
	}
	b.L.Run() // want "is passed to .*Loop..Run, which may write it"
}

func (h *handler) viaClosureBox(http.ResponseWriter, *http.Request) {
	b := h.gw.Boxed()
	func() {
		b.L.Run() // want "is passed to .*Loop..Run, which may write it"
	}()
}

func helperRunInner(b *dep.Box) {
	b.L.Run() // want "is passed to .*Loop..Run, which may write it"
}

func helperTouchOuter(b *dep.Box) {
	b.Touch() // clean: b itself is fresh
}

func (h *handler) viaHelperBox(http.ResponseWriter, *http.Request) {
	b := h.gw.Boxed()
	helperRunInner(b)
	helperTouchOuter(b)
}

// --- Same-package wrapped return shapes (all must report SAFE008) ---

func (h *handler) viaLocalBox(http.ResponseWriter, *http.Request) {
	b := h.localBoxed()
	b.l.runs++ // want "is written here by a handler"
}

func (h *handler) viaLocalBoxOK(http.ResponseWriter, *http.Request) {
	b, ok := h.localBoxedOK()
	if !ok {
		return
	}
	b.l.runs++ // want "is written here by a handler"
}

func (h *handler) viaLocalBoxErr(http.ResponseWriter, *http.Request) {
	b, err := h.localBoxedErr()
	if err != nil {
		return
	}
	b.l.runs++ // want "is written here by a handler"
}

func (h *handler) viaLocalBoxVal(http.ResponseWriter, *http.Request) {
	b := h.localBoxVal()
	b.l.runs++ // want "is written here by a handler"
}

func (h *handler) viaLocalSlice(http.ResponseWriter, *http.Request) {
	s := h.localSlice()
	s[0].runs++ // want "is written here by a handler"
}

func (h *handler) viaLocalMap(http.ResponseWriter, *http.Request) {
	m := h.localMap()
	m["k"].runs++ // want "is written here by a handler"
}

func (h *handler) viaLocalNested(http.ResponseWriter, *http.Request) {
	o := h.localNested()
	o.b.l.runs++ // want "is written here by a handler"
}

func (h *handler) viaLocalAnyBox(http.ResponseWriter, *http.Request) {
	b := h.localAnyBox().(*localBox)
	b.l.runs++ // want "is written here by a handler"
}

// --- Fresh-wrapper negative controls (all must stay clean) ---

func (h *handler) viaFreshOuterTouch(http.ResponseWriter, *http.Request) {
	b := h.gw.Boxed()
	b.Touch()
}

func (h *handler) viaFreshOuterFieldNil(http.ResponseWriter, *http.Request) {
	b := h.gw.Boxed()
	b.L = nil
}

func (h *handler) viaFreshNestedOuter(http.ResponseWriter, *http.Request) {
	o := h.gw.Nested()
	o.Touch()
}

func (h *handler) viaFreshLocalOuter(http.ResponseWriter, *http.Request) {
	b := h.localBoxed()
	b.n++
}

func (h *handler) viaFreshClosureOuter(http.ResponseWriter, *http.Request) {
	b := h.gw.Boxed()
	func() {
		b.Touch()
	}()
}

// --- Field-insensitivity precision test on local wrapper literal ---

func (h *handler) viaLocalPairBox(http.ResponseWriter, *http.Request) {
	b := &pairBox{shared: h.loop, fresh: &localLoop{}}
	b.fresh.runs++  // clean: fresh is a new allocation on a non-escaping local wrapper
	b.shared.runs++ // want "is written here by a handler"
}

func newLoopWithInner(l *localLoop) *localLoop { return &localLoop{inner: l} }

func (h *handler) viaLocalPairBoxNestedShared(http.ResponseWriter, *http.Request) {
	b := &pairBox{shared: h.loop, fresh: newLoopWithInner(h.loop)}
	b.fresh.inner.runs++ // want "is written here by a handler"
}

func register(mux *http.ServeMux) {
	mk := func() *handler { return &handler{gw: dep.New(), loop: &localLoop{}} }
	mux.HandleFunc("/box", mk().viaBoxContents)
	mux.HandleFunc("/box-ok", mk().viaBoxOK)
	mux.HandleFunc("/box-err", mk().viaBoxErr)
	mux.HandleFunc("/box-val", mk().viaBoxVal)
	mux.HandleFunc("/slice", mk().viaSlice)
	mux.HandleFunc("/map", mk().viaMapLookup)
	mux.HandleFunc("/map-range", mk().viaMapRange)
	mux.HandleFunc("/nested", mk().viaNested)
	mux.HandleFunc("/any", mk().viaAnyBox)
	mux.HandleFunc("/append", mk().viaAppendRoundTrip)
	mux.HandleFunc("/copy", mk().viaCopyRoundTrip)
	mux.HandleFunc("/phi", mk().viaPhiBox)
	mux.HandleFunc("/closure", mk().viaClosureBox)
	mux.HandleFunc("/helper", mk().viaHelperBox)
	mux.HandleFunc("/lbox", mk().viaLocalBox)
	mux.HandleFunc("/lbox-ok", mk().viaLocalBoxOK)
	mux.HandleFunc("/lbox-err", mk().viaLocalBoxErr)
	mux.HandleFunc("/lbox-val", mk().viaLocalBoxVal)
	mux.HandleFunc("/lslice", mk().viaLocalSlice)
	mux.HandleFunc("/lmap", mk().viaLocalMap)
	mux.HandleFunc("/lnested", mk().viaLocalNested)
	mux.HandleFunc("/lany", mk().viaLocalAnyBox)
	mux.HandleFunc("/fresh-touch", mk().viaFreshOuterTouch)
	mux.HandleFunc("/fresh-nil", mk().viaFreshOuterFieldNil)
	mux.HandleFunc("/fresh-nested", mk().viaFreshNestedOuter)
	mux.HandleFunc("/fresh-local", mk().viaFreshLocalOuter)
	mux.HandleFunc("/fresh-closure", mk().viaFreshClosureOuter)
	mux.HandleFunc("/pair-box", mk().viaLocalPairBox)
	mux.HandleFunc("/pair-box-nested", mk().viaLocalPairBoxNestedShared)
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "matrix")
}

// TestGuardedSlotReturnedInContainers verifies that SAFE009 tracks guarded slots returned inside
// containers (cross-package and same-package wrappers, local maps, slices, appends, and structs)
// while keeping unguarded outer wrapper fields and unguarded sibling fields clean.
func TestGuardedSlotReturnedInContainers(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"gwrap/dep/dep.go": `package dep

type Loop struct{ runs int }

func (l *Loop) Run() { l.runs++ }

type Box struct {
	L *Loop
	n int
}

func (b *Box) Touch() { b.n++ }

func Wrap(l *Loop) *Box               { return &Box{L: l} }
func WrapOK(l *Loop) (*Box, bool)     { return &Box{L: l}, true }
func WrapSlice(l *Loop) []*Loop       { return []*Loop{l} }
func WrapMap(l *Loop) map[string]*Loop { return map[string]*Loop{"k": l} }
`,
		"gwrap/gwrap.go": `package gwrap

import (
	"sync"

	"gwrap/dep"
)

type localBox struct {
	l *dep.Loop
	n int
}

type pairBox struct {
	guarded *dep.Loop
	fresh   *dep.Loop
}

func wrapLocal(l *dep.Loop) *localBox { return &localBox{l: l} }

type state struct {
	mu sync.Mutex
	//gosree:guarded_by mu
	data  *dep.Loop
	other *dep.Loop // unguarded sibling field
}

func (s *state) viaRemoteWrap() {
	s.mu.Lock()
	b := dep.Wrap(s.data)
	s.mu.Unlock()
	b.Touch() // clean: outer box is fresh
	b.L.Run() // want "SAFE009: field data is guarded by mu"
}

func (s *state) viaRemoteWrapOK() {
	s.mu.Lock()
	b, ok := dep.WrapOK(s.data)
	s.mu.Unlock()
	if ok {
		b.L.Run() // want "SAFE009: field data is guarded by mu"
	}
}

func (s *state) viaRemoteSlice() {
	s.mu.Lock()
	xs := dep.WrapSlice(s.data)
	s.mu.Unlock()
	xs[0].Run() // want "SAFE009: field data is guarded by mu"
}

func (s *state) viaRemoteMap() {
	s.mu.Lock()
	m := dep.WrapMap(s.data)
	s.mu.Unlock()
	m["k"].Run() // want "SAFE009: field data is guarded by mu"
}

func (s *state) viaLocalWrap() {
	s.mu.Lock()
	b := wrapLocal(s.data)
	s.mu.Unlock()
	b.n++     // clean: outer box is fresh
	b.l.Run() // want "SAFE009: field data is guarded by mu"
}

func (s *state) viaLocalContainers() {
	s.mu.Lock()
	m := map[string]*dep.Loop{"k": s.data}
	var xs []*dep.Loop
	xs = append(xs, s.data)                              // want "leaves its lock here"
	pb := &pairBox{guarded: s.data, fresh: &dep.Loop{}} // want "leaves its lock here"
	s.mu.Unlock()

	m["k"].Run()       // want "SAFE009: field data is guarded by mu"
	xs[0].Run()        // want "SAFE009: field data is guarded by mu"
	pb.fresh.Run()     // clean: sibling field holds a fresh loop
	pb.guarded.Run()   // want "SAFE009: field data is guarded by mu"
}

func (s *state) unguardedSiblingClean() {
	s.mu.Lock()
	_ = s.data
	s.mu.Unlock()

	s.other.Run() // clean: other is not guarded
	b := dep.Wrap(s.other)
	b.L.Run() // clean: wrapped unguarded sibling
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, ownership.Analyzer, "gwrap")
}
