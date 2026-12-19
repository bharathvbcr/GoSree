package ownership

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"
	"golang.org/x/tools/go/analysis/passes/buildssa"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"

	"github.com/bharathvbcr/gosree/internal/annot"
)

func TestFuncFactV2GobRoundTripAndDeterminism(t *testing.T) {
	orig := &FuncFact{
		Leaks:       []bool{true, false, true},
		Iso:         []bool{false, true, false},
		InferredIso: []bool{false, false, true},
		Spawns:      []bool{false, true, false},
		Fresh:       true,
		FreshResult: []bool{true, false},
		FreshProv: []FreshProvenance{
			{Kind: FreshAlloc, ParamIdx: -1},
			{Kind: FreshParamAlias, ParamIdx: 0, FieldPath: ".cfg.inner", Widened: false},
			{Kind: FreshGlobalAlias, ParamIdx: -1, Widened: true},
		},
		Writes: []bool{true, false, false},
		Links:  []Link{{A: 0, DepthA: 1, B: 3, DepthB: 0}},
		CapEdges: []CapEdge{
			{Kind: CapFlowStore, SrcPos: 1, SrcDepth: 0, SrcPath: ".val", DstPos: 0, DstDepth: 1, DstPath: ".items"},
			{Kind: CapFlowReturn, SrcPos: 0, SrcDepth: 0, SrcPath: ".cfg", DstPos: 3, DstDepth: 0, Widened: true},
		},
		SpawnEffects: []SpawnEffect{
			{CallbackParam: 1, Repeated: false, Handler: false, SyncParam: 0, SyncFieldPath: ".routinesGroup", WaitMethod: "(*sync.WaitGroup).Wait"},
			{CallbackParam: 2, Repeated: true, Handler: false, SyncParam: -1},
		},
		WaitEffects: []WaitEffect{
			{SyncParam: 0, SyncFieldPath: ".routinesGroup", WaitMethod: "(*sync.WaitGroup).Wait"},
		},
		Acquires: []acquire{{Param: 0, Free: -1, Steps: ".mu", Mode: lockWrite}},
	}

	raw1, err := orig.GobEncode()
	if err != nil {
		t.Fatalf("GobEncode 1: %v", err)
	}
	raw2, err := orig.GobEncode()
	if err != nil {
		t.Fatalf("GobEncode 2: %v", err)
	}
	if !bytes.Equal(raw1, raw2) {
		t.Fatalf("GobEncode is non-deterministic: %x vs %x", raw1, raw2)
	}

	var dec FuncFact
	if err := dec.GobDecode(raw1); err != nil {
		t.Fatalf("GobDecode: %v", err)
	}
	if !reflect.DeepEqual(orig, &dec) {
		t.Fatalf("round-trip mismatch:\nwant %+v\ngot  %+v", orig, &dec)
	}
}

func TestFuncFactV2DecodeRejectsCorruptPayloads(t *testing.T) {
	// Prefix with flagExtV2 set, 5 empty bool slices, 0 links, 0 acquires.
	v2Head := []byte{flagExtV2, 0, 0, 0, 0, 0, 0, 0}
	cat := func(parts ...[]byte) []byte {
		var out []byte
		for _, p := range parts {
			out = append(out, p...)
		}
		return out
	}
	uvar := func(v uint64) []byte { return binary.AppendUvarint(nil, v) }
	svar := func(v int64) []byte { return binary.AppendVarint(nil, v) }

	cases := map[string][]byte{
		"truncated after v2 flag":        v2Head,
		"huge freshProv count":           cat(v2Head, uvar(0), uvar(1<<20)),
		"truncated freshProv kind":       cat(v2Head, uvar(0), uvar(1), []byte{1, 0}),
		"huge capEdges count":            cat(v2Head, uvar(0), uvar(0), uvar(1<<20)),
		"huge capEdge string len":        cat(v2Head, uvar(0), uvar(0), uvar(1), []byte{0}, svar(0), svar(0), uvar(1<<30), svar(0), svar(0), uvar(0)),
		"huge spawnEffects count":        cat(v2Head, uvar(0), uvar(0), uvar(0), uvar(1<<20)),
		"truncated spawnEffect":          cat(v2Head, uvar(0), uvar(0), uvar(0), uvar(1), []byte{1, 0, 0, 0}),
		"huge waitEffects count":         cat(v2Head, uvar(0), uvar(0), uvar(0), uvar(0), uvar(1<<20)),
		"truncated waitEffect string":    cat(v2Head, uvar(0), uvar(0), uvar(0), uvar(0), uvar(1), svar(0), uvar(10), []byte("abc")),
	}
	for name, payload := range cases {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("GobDecode panicked on %q: %v", name, r)
				}
			}()
			var f FuncFact
			if err := f.GobDecode(payload); err == nil {
				t.Fatalf("GobDecode accepted corrupt v2 payload %q", name)
			}
		})
	}
}

func TestCapEdgeAndFieldPathWideningCaps(t *testing.T) {
	p, widened := normalizeFieldPath(".a.b.c.d.e.f")
	if !widened || p != ".a.b.c.d" {
		t.Fatalf("normalizeFieldPath = (%q, %v), want (\".a.b.c.d\", true)", p, widened)
	}
	var edges []CapEdge
	for i := range maxCapEdgesPerFunc + 20 {
		edges = append(edges, CapEdge{
			Kind:    CapFlowStore,
			SrcPos:  0,
			SrcPath: fmt.Sprintf(".f%d", i),
			DstPos:  1,
			DstPath: fmt.Sprintf(".g%d", i),
		})
	}
	merged := mergeCapEdges(nil, edges)
	if len(merged) > maxCapEdgesPerFunc {
		t.Fatalf("mergeCapEdges returned %d edges, exceeds cap %d", len(merged), maxCapEdgesPerFunc)
	}
	if len(merged) == 0 || !merged[0].Widened {
		t.Fatalf("expected widened edge after exceeding cap, got %+v", merged)
	}
}

func TestFreshProvenanceMonotoneLattice(t *testing.T) {
	alloc := FreshProvenance{Kind: FreshAlloc, ParamIdx: -1}
	p0a := FreshProvenance{Kind: FreshParamAlias, ParamIdx: 0, FieldPath: ".cfg.a"}
	p0b := FreshProvenance{Kind: FreshParamAlias, ParamIdx: 0, FieldPath: ".cfg.b"}
	p1 := FreshProvenance{Kind: FreshParamAlias, ParamIdx: 1, FieldPath: ".x"}
	glob := FreshProvenance{Kind: FreshGlobalAlias, ParamIdx: -1}

	if got := joinFreshProv(alloc, p0a); got != p0a {
		t.Fatalf("join(alloc, p0a) = %+v, want %+v", got, p0a)
	}
	if got := joinFreshProv(p0a, p0b); got.Kind != FreshParamAlias || got.ParamIdx != 0 || got.FieldPath != ".cfg" || !got.Widened {
		t.Fatalf("join(p0a, p0b) = %+v, want widened .cfg", got)
	}
	if got := joinFreshProv(p0a, p1); got.Kind != FreshUnknown {
		t.Fatalf("join(p0a, p1) = %+v, want FreshUnknown", got)
	}
	if got := joinFreshProv(p0a, glob); got.Kind != FreshUnknown {
		t.Fatalf("join(p0a, glob) = %+v, want FreshUnknown", got)
	}
}

func TestWrapperPolymorphismInferredIsoFreshnessAndC1C2(t *testing.T) {
	files := map[string]string{
		"sccdemo/demo.go": `package sccdemo

import "sync"

type Item struct {
	ID   int
	Data []byte
}

// --- 1. Polymorphic wrapper: SafeGoWG ---
func SafeGoWG(wg *sync.WaitGroup, fn func()) { // want SafeGoWG:"ownership summary"
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer func() { _ = recover() }()
		fn()
	}()
}

func safeGoWGClean() {
	var wg sync.WaitGroup
	it := &Item{}
	SafeGoWG(&wg, func() { it.ID = 1 })
	wg.Wait()
	it.ID = 2
}

func safeGoWGBeforeWait() {
	var wg sync.WaitGroup
	it := &Item{}
	SafeGoWG(&wg, func() { it.ID = 1 })
	it.ID = 2 // want "SAFE003:"
	wg.Wait()
}

func safeGoWGWrongWaitGroup() {
	var wg, other sync.WaitGroup
	it := &Item{}
	SafeGoWG(&wg, func() { it.ID = 1 })
	other.Wait()
	it.ID = 2 // want "SAFE003:"
	wg.Wait()
}

// --- 2. Polymorphic wrapper with struct WaitGroup field: Raft.goFunc + waitShutdown ---
type Raft struct {
	routinesGroup sync.WaitGroup
}

func (r *Raft) goFunc(fn func()) {
	r.routinesGroup.Add(1)
	go func() {
		defer r.routinesGroup.Done()
		fn()
	}()
}

func (r *Raft) waitShutdown() {
	r.routinesGroup.Wait()
}

func raftGoFuncDirectWait() {
	r := &Raft{}
	it := &Item{}
	r.goFunc(func() { it.ID = 1 })
	r.routinesGroup.Wait()
	it.ID = 2
}

func raftGoFuncHelperWait() {
	r := &Raft{}
	it := &Item{}
	r.goFunc(func() { it.ID = 1 })
	r.waitShutdown()
	it.ID = 2
}

func raftGoFuncBeforeWait() {
	r := &Raft{}
	it := &Item{}
	r.goFunc(func() { it.ID = 1 })
	it.ID = 2 // want "SAFE003:"
	r.waitShutdown()
}

// --- 3. Repeated callback wrapper: WatchFileForUpdates ---
func WatchFileForUpdates(done <-chan struct{}, action func()) { // want WatchFileForUpdates:"ownership summary"
	go func() {
		for {
			select {
			case <-done:
				return
			default:
				action()
			}
		}
	}()
}

func watchFileRepeatedWrite(done <-chan struct{}) {
	it := &Item{}
	WatchFileForUpdates(done, func() { it.ID++ }) // want "SAFE008:"
	it.ID = 2                                     // want "SAFE003:"
}

// --- 4. Implicit ownership transfer (InferredIso) ---
func enqueueInternal(ch chan *Item, it *Item) {
	ch <- it
}

func callEnqueueClean(ch chan *Item) {
	it := &Item{ID: 1}
	enqueueInternal(ch, it)
}

func callEnqueueUseAfter(ch chan *Item) {
	it := &Item{ID: 1}
	enqueueInternal(ch, it)
	it.ID = 2 // want "SAFE003:"
}

func uncalledSendParam(ch chan *Item, it *Item) {
	ch <- it // want "SAFE002:"
}

// --- 5. Freshness provenance through Clone with shareable-element append ---
func cloneItem(src *Item) *Item {
	return &Item{
		ID:   src.ID,
		Data: append([]byte(nil), src.Data...),
	}
}

func sendClonedItem(ch chan *Item, src *Item) {
	cp := cloneItem(src)
	ch <- cp
}

// --- 6. Mutually recursive cyclic SCC ---
func ping(n int, it *Item) int {
	if n <= 0 {
		return it.ID
	}
	return pong(n-1, it)
}

func pong(n int, it *Item) int {
	if n <= 0 {
		return it.ID
	}
	return ping(n-1, it)
}

func sendAfterCyclicRead(ch chan *Item) {
	it := &Item{ID: 7}
	_ = ping(3, it)
	ch <- it
}

// --- 7. Reverted v5 soundness regression C1: loop-spawned goroutine via per-iteration alias ---
func regressionC1LoopAlias() {
	var wg sync.WaitGroup
	items := make([]Item, 4)
	for range 3 {
		it := &items[0] // want "SAFE003:"
		SafeGoWG(&wg, func() { it.ID++ })
	}
	wg.Wait()
}

// --- 8. Reverted v5 soundness regression C2: channel hand-off to writer goroutine + join ---
func regressionC2ChannelHandoff() {
	ch := make(chan *Item, 1)
	done := make(chan struct{})
	go func() {
		v := <-ch
		v.ID = 1
		close(done)
	}()
	it := &Item{}
	ch <- it
	<-done
	it.ID = 2 // want "SAFE003:"
}
`,
	}
	dir, cleanup, err := analysistest.WriteFiles(files)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "sccdemo")
}

// TestSummaryScalingLinearPerSCC verifies that computeSummaries scales linearly with package size
// (Tarjan SCC bottom-up + indexed reader lists, without O(N^2) reader scans).
func TestSummaryScalingLinearPerSCC(t *testing.T) {
	buildAndTime := func(n int) time.Duration {
		var sb strings.Builder
		sb.WriteString("package scale\n\ntype Box struct{ V int }\n\n")
		sb.WriteString("func f0(b *Box) int { return b.V }\n")
		for i := 1; i < n; i++ {
			fmt.Fprintf(&sb, "func f%d(b *Box) int { return f%d(b) + 1 }\n", i, i-1)
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "scale.go", sb.String(), 0)
		if err != nil {
			t.Fatal(err)
		}
		pkg := types.NewPackage("scale", "scale")
		ssaPkg, info, err := ssautil.BuildPackage(&types.Config{}, fset, pkg, []*ast.File{file}, ssa.SanityCheckFunctions)
		if err != nil {
			t.Fatal(err)
		}
		var fns []*ssa.Function
		for i := range n {
			if fn := ssaPkg.Func(fmt.Sprintf("f%d", i)); fn != nil {
				fns = append(fns, fn)
			}
		}
		pass := &analysis.Pass{
			Pkg:       pkg,
			Fset:      fset,
			Files:     []*ast.File{file},
			TypesInfo: info,
		}
		st := &state{
			pass:         pass,
			ix:           &annot.Index{},
			ssa:          &buildssa.SSA{Pkg: ssaPkg, SrcFuncs: fns},
			sums:         map[*ssa.Function]*summary{},
			sumReaders:   map[*ssa.Function]map[*ssa.Function]bool{},
			sumReaderIdx: map[*ssa.Function][]int{},
			fnIdx:        map[*ssa.Function]int{},
			stats:        &Stats{},
			reports:      map[reportKey]bool{},
			suppressed:   map[reportKey]bool{},
			graphs:       map[*ssa.Function]*graph{},
			joinCache:    map[ssa.Instruction]map[ssa.Instruction]bool{},
		}
		st.cls = st.newClassifier()
		start := time.Now()
		st.computeSummaries(fns)
		return time.Since(start)
	}

	medianTime := func(n int) time.Duration {
		const samples = 5
		durs := make([]time.Duration, samples)
		for i := range samples {
			durs[i] = buildAndTime(n)
		}
		slices.Sort(durs)
		return durs[samples/2]
	}

	// Warm up
	_ = buildAndTime(50)
	t1 := medianTime(150)
	t2 := medianTime(600)
	ratio := float64(t2) / float64(max(t1, time.Microsecond))
	exp := math.Log(ratio) / math.Log(4.0)
	t.Logf("computeSummaries scaling: N=150 median=%v, N=600 median=%v (4x ratio=%.2f, exp=%.2f)", t1, t2, ratio, exp)
	// Allow slight scheduling jitter in CI while catching any O(N^2) blowup (exp ~ 2.0).
	if exp > 1.5 {
		t.Fatalf("computeSummaries scaling exponent %.2f exceeds linear bound (t1=%v, t2=%v)", exp, t1, t2)
	}
}
