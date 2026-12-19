package ownership

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

func TestSparseBitsetOps(t *testing.T) {
	var a, b, prev, delta sparseBitset
	if !a.isEmpty() {
		t.Fatal("fresh bitset should be empty")
	}
	if !a.add(3) || a.add(3) {
		t.Fatal("add(3) should return true once")
	}
	a.add(130)
	a.add(64)
	if !a.has(3) || !a.has(64) || !a.has(130) || a.has(65) {
		t.Fatal("has() mismatch")
	}

	b.add(64)
	b.add(200)
	if !a.intersects(&b) {
		t.Fatal("expected a and b to intersect at 64")
	}
	if !a.unionWith(&b) {
		t.Fatal("unionWith should report change for 200")
	}
	if a.unionWith(&b) {
		t.Fatal("second unionWith should report no change")
	}
	if !a.has(200) {
		t.Fatal("missing 200 after unionWith")
	}

	if !a.diffAndUpdate(&prev, &delta) {
		t.Fatal("expected initial diffAndUpdate to be non-empty")
	}
	if !delta.equal(&a) || !prev.equal(&a) {
		t.Fatal("initial diffAndUpdate should populate both prev and delta with a")
	}
	if a.diffAndUpdate(&prev, &delta) {
		t.Fatal("second diffAndUpdate without new bits should be empty")
	}
	a.add(300)
	if !a.diffAndUpdate(&prev, &delta) {
		t.Fatal("diffAndUpdate after add(300) should be non-empty")
	}
	if !delta.has(300) || delta.has(3) {
		t.Fatal("delta should contain only 300")
	}
}

func TestAndersenTarjanSCCCollapse(t *testing.T) {
	g := &graph{}
	a := g.newNode()
	b := g.newNode()
	c := g.newNode()
	o1 := g.newObj(false)
	o2 := g.newObj(false)
	a.pts.add(o1.id)
	b.pts.add(o2.id)

	// Create a 3-node copy cycle: a -> b -> c -> a.
	g.addCopy(a, b)
	g.addCopy(b, c)
	g.addCopy(c, a)

	g.solve()
	if g.fallback {
		t.Fatal("small SCC test should not trigger Steensgaard fallback")
	}
	// Run collapse explicitly as well if the cycle solved in < sccCheckInterval steps.
	for _, n := range []*node{a, b, c} {
		rep := n.find()
		if !rep.pts.has(o1.id) || !rep.pts.has(o2.id) {
			t.Fatalf("node %d missing cycle pointees: has(o1)=%v has(o2)=%v", n.id, rep.pts.has(o1.id), rep.pts.has(o2.id))
		}
	}

	// Build a large enough copy-cycle graph that triggers online Tarjan SCC collapsing inside solve().
	g2 := &graph{}
	const chainLen = 260
	nodes := make([]*node, chainLen)
	objs := make([]*node, 4)
	for i := range objs {
		objs[i] = g2.newObj(false)
	}
	for i := range nodes {
		nodes[i] = g2.newNode()
	}
	nodes[0].pts.add(objs[0].id)
	nodes[chainLen/2].pts.add(objs[1].id)
	for i := 0; i < chainLen; i++ {
		g2.addCopy(nodes[i], nodes[(i+1)%chainLen])
	}
	g2.solve()
	if g2.fallback {
		t.Fatal("260-node cycle should collapse via Tarjan SCC without fallback")
	}
	rep0 := nodes[0].find()
	collapsedCount := 0
	for _, n := range nodes {
		if n.find() == rep0 {
			collapsedCount++
		}
		if !n.find().pts.has(objs[0].id) || !n.find().pts.has(objs[1].id) {
			t.Fatalf("node %d missing cycle pointees after SCC collapse", n.id)
		}
	}
	if collapsedCount != chainLen {
		t.Fatalf("expected all %d cycle nodes to collapse into one SCC representative, got %d", chainLen, collapsedCount)
	}
}

func TestAndersenBudgetFallbackToSteensgaard(t *testing.T) {
	g := &graph{}
	// Exceed maxAndersenNodes so solve() must fall back conservatively to Steensgaard.
	nodes := make([]*node, maxAndersenNodes+10)
	for i := range nodes {
		nodes[i] = g.newNode()
	}
	src := nodes[0]
	mid := nodes[1]
	dst := nodes[2]
	g.addCopy(src, mid)
	g.addCopy(mid, dst)
	g.addRawEvent(src, event{kind: evForeign, desc: "foreign source"})
	g.addRawEvent(dst, event{kind: evEscape, desc: "escaped sink"})

	g.solve()
	if !g.fallback {
		t.Fatal("expected oversized graph to trigger Steensgaard fallback")
	}
	// Verify no constraint or event was dropped during fallback.
	if src.find() != dst.find() {
		t.Fatalf("expected src and dst to be unified in Steensgaard fallback")
	}
	hasForeign, hasEscape := false, false
	for _, e := range src.find().events {
		if e.kind == evForeign {
			hasForeign = true
		}
		if e.kind == evEscape {
			hasEscape = true
		}
	}
	if !hasForeign || !hasEscape {
		t.Fatalf("expected both evForeign and evEscape preserved after fallback: foreign=%v escape=%v", hasForeign, hasEscape)
	}
}

func TestAndersenFieldSensitivityAndSoundness(t *testing.T) {
	files := map[string]string{
		"andersen/andersen.go": `package andersen

import "net/http"

type Data struct {
	Val int
}

// --- 1. Disjoint struct fields (rendezvous pattern) ---

type Request struct {
	Payload *Data
	RespCh  chan int
}

// Sending s.Payload does not move disjoint sibling field s.RespCh.
func rendezvousDisjointFields(reqCh chan *Data) {
	r := &Request{
		Payload: &Data{Val: 1},
		RespCh:  make(chan int, 1),
	}
	reqCh <- r.Payload
	_ = <-r.RespCh
}

// Writing to the same field that was sent is still reported as SAFE003.
func sameFieldUseAfterSend(reqCh chan *Data) {
	r := &Request{
		Payload: &Data{Val: 1},
		RespCh:  make(chan int, 1),
	}
	reqCh <- r.Payload
	r.Payload.Val = 2 // want ` + "`SAFE003`" + `
}

// Escaping the whole struct still taints all reachable fields (SAFE004).
var leakedReq *Request // want ` + "`SAFE006`" + `

func wholeStructEscapeTaintsField(reqCh chan *Data) {
	r := &Request{
		Payload: &Data{Val: 1},
	}
	leakedReq = r
	reqCh <- r.Payload // want ` + "`SAFE002` `SAFE004`" + `
}

// --- 2. Asymmetric directional copy (no backward taint from foreign) ---

func asymmetricCopyFreshNotTainted(cond bool, foreign *Data, ch chan *Data) {
	fresh := &Data{Val: 42}
	var x *Data
	if cond {
		x = foreign
	} else {
		x = fresh
	}
	_ = x
	ch <- fresh
}

func asymmetricCopyMergedIsTainted(cond bool, foreign *Data, ch chan *Data) {
	fresh := &Data{Val: 42}
	var x *Data
	if cond {
		x = foreign
	} else {
		x = fresh
	}
	ch <- x // want ` + "`SAFE002`" + `
}

// --- 3. Dynamic slice/array indexing collapses to one element location ---

func sliceIndexCollapseSound(ch chan *Data, i, j int) {
	s := make([]*Data, 4)
	s[0] = &Data{Val: 1}
	ch <- s[i]
	_ = s[j].Val // want ` + "`SAFE003`" + `
}

type TwoSlices struct {
	a []int
	b []int
}

func structDisjointSlicesClean(i, j int) {
	done := make(chan struct{})
	s := TwoSlices{
		a: make([]int, 10),
		b: make([]int, 10),
	}
	go func() {
		s.a[i] = 1
		done <- struct{}{}
	}()
	s.b[j] = 2
	<-done
}

// --- 4. Handler SAFE008: unshared sibling field vs shared field ---

type HandlerState struct {
	shared  int
	private int
}

func registerHandlers() {
	st := &HandlerState{}
	// Only st.shared is captured and mutated across invocations; st.private is disjoint.
	http.HandleFunc("/shared", func(w http.ResponseWriter, r *http.Request) {
		st.shared = 1 // want ` + "`SAFE008`" + `
	})
	// Local per-invocation struct has no shared state.
	http.HandleFunc("/local", func(w http.ResponseWriter, r *http.Request) {
		local := &HandlerState{}
		local.private = 2
	})
	// Local struct holding both a shared pointer field and a private fresh pointer field:
	// writing through the shared field reports SAFE008, while writing through the disjoint
	// private field does not suffer sibling-field collapse.
	type mixedHolder struct {
		shared  *Data
		private *Data
	}
	sharedData := &Data{Val: 0}
	http.HandleFunc("/mixed", func(w http.ResponseWriter, r *http.Request) {
		h := mixedHolder{
			shared:  sharedData,
			private: &Data{Val: 1},
		}
		h.private.Val = 2
		h.shared.Val = 3 // want ` + "`SAFE008`" + `
	})
}

func siblingFieldPrivateWriteClean() {
	var st HandlerState
	done := make(chan struct{})
	go func() {
		st.shared = 1
		done <- struct{}{}
	}()
	st.private = 2
	<-done
}

// --- 5. C1 regression: loop-spawned goroutine must still be flagged ---

func loopSpawnSoundC1() {
	d := &Data{Val: 1}
	done := make(chan struct{}, 2)
	for i := 0; i < 2; i++ {
		go func() { // want ` + "`SAFE002|SAFE003`" + `
			d.Val = 2
			done <- struct{}{}
		}()
	}
	<-done
	<-done
}

// --- 6. C2 regression: channel hand-off inside fork-join closure ---

func forkJoinChannelHandoffC2(ch chan *Data) {
	d := &Data{Val: 1}
	done := make(chan struct{})
	go func() {
		ch <- d
		done <- struct{}{}
	}()
	<-done
	_ = d.Val // want ` + "`SAFE003`" + `
}
`,
	}
	dir, cleanup, err := analysistest.WriteFiles(files)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "andersen")
}
