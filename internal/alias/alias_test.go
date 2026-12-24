package alias

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"testing"

	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

func buildSSAPkg(t *testing.T, src string) *ssa.Package {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, 0)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	conf := &types.Config{Importer: importer.Default()}
	pkg, _, err := ssautil.BuildPackage(conf, fset, types.NewPackage("p", "p"), []*ast.File{f}, ssa.InstantiateGenerics)
	if err != nil {
		t.Fatalf("BuildPackage: %v", err)
	}
	return pkg
}

func TestUnionBySizeAndPathHalving(t *testing.T) {
	g := New[struct{}](Hooks[struct{}]{})

	// Build a class of size 3 (root rBig) and a class of size 1 (rSmall).
	a := g.NewNode()
	b := g.NewNode()
	c := g.NewNode()
	g.Union(a, b)
	g.Union(a, c)
	rBig := a.Find()
	if rBig.Size() != 3 {
		t.Fatalf("rBig.Size() = %d, want 3", rBig.Size())
	}

	small := g.NewNode()
	// Pass small first so Union must swap to attach small under rBig.
	g.Union(small, rBig)
	if small.Find() != rBig {
		t.Fatalf("union-by-size failed: expected rBig to remain root")
	}
	if small.parent != rBig {
		t.Fatalf("expected small.parent == rBig")
	}
	if rBig.Size() != 4 {
		t.Fatalf("rBig.Size() = %d, want 4", rBig.Size())
	}

	// Verify path halving shortens a chain of depth 3.
	n0 := g.NewNode()
	n1 := g.NewNode()
	n2 := g.NewNode()
	n3 := g.NewNode()
	n3.parent = n2
	n2.parent = n1
	n1.parent = n0
	if got := n3.Find(); got != n0 {
		t.Fatalf("n3.Find() = %p, want %p", got, n0)
	}
	if n3.parent != n1 {
		t.Fatalf("path halving did not compress n3.parent to n1")
	}
}

func TestPersistedPointeeCompression(t *testing.T) {
	g := New[struct{}](Hooks[struct{}]{})

	owner := g.NewNode()
	p1 := g.Pointee(owner) // size 1

	// Make a larger class so p1 becomes a non-root child after union.
	big1 := g.NewNode()
	big2 := g.NewNode()
	g.Union(big1, big2)
	bigRoot := big1.Find()

	g.Union(p1, bigRoot)
	if owner.pointee == bigRoot {
		t.Fatalf("precondition failed: owner.pointee should still point to stale child p1 before Pointee()")
	}

	// Pointee() must compress and persist owner.pointee = bigRoot.
	got := g.Pointee(owner)
	if got != bigRoot {
		t.Fatalf("Pointee(owner) = %p, want %p", got, bigRoot)
	}
	if owner.pointee != bigRoot {
		t.Fatalf("Pointee did not persist compressed pointee root: owner.pointee = %p, want %p", owner.pointee, bigRoot)
	}

	// PointeeRoot() must also compress and persist without allocating.
	owner2 := g.NewNode()
	if owner2.PointeeRoot() != nil {
		t.Fatalf("expected nil PointeeRoot on fresh node")
	}
	if owner2.pointee != nil {
		t.Fatalf("PointeeRoot must not allocate pointee")
	}
	p2 := g.Pointee(owner2)
	g.Union(p2, bigRoot)
	if got2 := owner2.PointeeRoot(); got2 != bigRoot {
		t.Fatalf("PointeeRoot(owner2) = %p, want %p", got2, bigRoot)
	}
	if owner2.pointee != bigRoot {
		t.Fatalf("PointeeRoot did not persist compressed pointee root")
	}
}

func TestHooksAndNilSafety(t *testing.T) {
	// Nil safety on zero-hook graph.
	g0 := NewBasic(nil)
	if g0.Val(nil) != nil || g0.Lookup(nil) != nil || g0.Pointee(nil) != nil {
		t.Fatalf("expected nil returns for nil inputs")
	}
	var nilNode *Node[struct{}]
	if nilNode.Find() != nil || nilNode.PointeeRoot() != nil || nilNode.Size() != 0 {
		t.Fatalf("expected zero/nil returns on nil Node")
	}
	g0.Union(nil, g0.NewNode())
	g0.Union(g0.NewNode(), nil)

	// Test Filter, OnNewNode, OnUnion, OnNilSource, OnNilDest.
	src := `package p

type Box struct {
	P *int
}

func f(b *Box, m map[int]*int, x *int) *int {
	q := b.P
	b.P = x
	m[0] = x
	return q
}
`
	pkg := buildSSAPkg(t, src)
	fn := pkg.Func("f")
	if fn == nil {
		t.Fatal("missing func f")
	}

	// Filter out b (*Box) and m (map[int]*int) so FieldAddr, Store, and MapUpdate trigger hooks.
	bParam := fn.Params[0]
	mParam := fn.Params[1]
	xParam := fn.Params[2]

	var newCount, unionCount, nilSrcCount, nilDstCount int
	g := New[[]string](Hooks[[]string]{
		Filter: func(v ssa.Value) bool {
			return v != bParam && v != mParam
		},
		OnNewNode: func(v ssa.Value, n *Node[[]string]) {
			newCount++
			n.Data = append(n.Data, v.Name())
		},
		OnUnion: func(dst, src *Node[[]string]) {
			unionCount++
			dst.Data = append(dst.Data, src.Data...)
			src.Data = nil
		},
		OnNilSource: func(ins ssa.Instruction, dst *Node[[]string], src ssa.Value) {
			nilSrcCount++
			dst.Data = append(dst.Data, "nil-src")
		},
		OnNilDest: func(ins ssa.Instruction, val *Node[[]string], dst ssa.Value) {
			nilDstCount++
			val.Data = append(val.Data, "nil-dst")
		},
	})
	g.AddFunction(fn)

	if g.Lookup(bParam) != nil || g.Lookup(mParam) != nil {
		t.Fatalf("filtered params should remain nil in Lookup")
	}
	xn := g.Lookup(xParam)
	if xn == nil {
		t.Fatalf("expected xParam to be tracked")
	}
	if newCount == 0 {
		t.Fatalf("expected OnNewNode to be invoked")
	}
	if nilSrcCount == 0 {
		t.Fatalf("expected OnNilSource to be invoked for FieldAddr on filtered b")
	}
	if nilDstCount == 0 {
		t.Fatalf("expected OnNilDest to be invoked for MapUpdate on filtered m")
	}
	// Verify union payload merge works directly.
	n1 := g.NewNode()
	n1.Data = []string{"a"}
	n2 := g.NewNode()
	n2.Data = []string{"b"}
	g.Union(n1, n2)
	if unionCount == 0 {
		t.Fatalf("expected OnUnion to be invoked")
	}
	root := n1.Find()
	if len(root.Data) != 2 {
		t.Fatalf("merged payload = %v, want 2 elements", root.Data)
	}
}

func TestAll24SSAInstructionCases(t *testing.T) {
	src := `package p

type I1 interface{ M() }
type I2 interface{ M(); N() }

type S struct {
	P *int
}

func (S) M() {}
func (S) N() {}

type MyPtr *int

func staticPair(x *int) (*int, *int) { return x, nil }
func getS(p *int) S                  { return S{P: p} }
func getArr(p *int) [2]*int          { return [2]*int{p} }

func all24[T ~*int | ~[]int](
	cond bool,
	n int,
	q *int,
	m map[int]*int,
	i2 I2,
	genericVal T,
) *int {
	// 1. Alloc
	x := 1
	px := &x

	// 2. MakeSlice (non-constant length so SSA emits MakeSlice instead of Alloc+Slice)
	ms := make([]*int, n)
	// 3. MakeMap
	mm := make(map[int]*int)

	// 4. MakeClosure
	cl := func() *int { return px }
	_ = cl

	// 5. Phi (merged live value across branches)
	var phi *int
	if cond {
		phi = px
	} else {
		phi = q
	}

	// 6. FieldAddr & 23. Store & 20. UnOp(MUL)
	var st S
	st.P = px
	_ = st.P

	// 7. Field (non-addressable struct value)
	_ = getS(px).P

	// 8. IndexAddr & 9. Index (non-addressable array value)
	var a2 [2]*int
	a2[0] = px
	_ = getArr(px)[0]

	// 10. Slice & 12. SliceToArrayPointer
	sub := ms[0:1]
	ap := (*[1]*int)(sub)
	_ = ap

	// 11. ChangeType
	var mp MyPtr = px
	_ = mp

	// 13. Range & 22. Next & 14. Extract (non-call tuple)
	for k, v := range m {
		_, _ = k, v
	}

	// 14. Extract (static call tuple)
	r1, r2 := staticPair(px)
	_, _ = r1, r2

	// 15. MakeInterface & 19. TypeAssert
	var anyV any = px
	ta := anyV.(*int)
	_ = ta

	// 16. Convert
	_ = []byte("abc")

	// 17. MultiConvert (generic type conversion)
	_ = any(genericVal)

	// 18. ChangeInterface
	var i1 I1 = i2
	_ = i1

	// 21. Lookup & 24. MapUpdate
	mm[0] = px
	lv := mm[0]
	_ = lv

	return phi
}

type ByteLike interface{ ~[]byte | ~string }

func multiConvert[T ByteLike](v T) []byte {
	return []byte(v)
}

func useAll() {
	var s S
	_ = all24[*int](true, 2, nil, nil, s, nil)
	_ = multiConvert([]byte("hi"))
	_ = multiConvert("hi")
}
`
	pkg := buildSSAPkg(t, src)

	seen := map[string]bool{}
	checkFn := func(fn *ssa.Function) {
		if fn == nil || len(fn.Blocks) == 0 {
			return
		}
		g := NewBasic(fn)
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				switch ins := ins.(type) {
				case *ssa.Alloc:
					seen["Alloc"] = true
					if g.Lookup(ins) == nil {
						t.Errorf("Alloc not tracked")
					}
				case *ssa.MakeSlice:
					seen["MakeSlice"] = true
					if g.Lookup(ins) == nil {
						t.Errorf("MakeSlice not tracked")
					}
				case *ssa.MakeMap:
					seen["MakeMap"] = true
					if g.Lookup(ins) == nil {
						t.Errorf("MakeMap not tracked")
					}
				case *ssa.MakeClosure:
					seen["MakeClosure"] = true
					c := g.Val(ins)
					for _, bind := range ins.Bindings {
						if g.Pointee(c) != g.Val(bind) {
							t.Errorf("MakeClosure pointee not unified with binding")
						}
					}
				case *ssa.Phi:
					seen["Phi"] = true
					for _, e := range ins.Edges {
						if g.Val(ins) != g.Val(e) {
							t.Errorf("Phi not unified with edge")
						}
					}
				case *ssa.FieldAddr:
					seen["FieldAddr"] = true
					if g.Val(ins) != g.Val(ins.X) {
						t.Errorf("FieldAddr not unified with X")
					}
				case *ssa.Field:
					seen["Field"] = true
					if g.Val(ins) != g.Val(ins.X) {
						t.Errorf("Field not unified with X")
					}
				case *ssa.IndexAddr:
					seen["IndexAddr"] = true
					if g.Val(ins) != g.Val(ins.X) {
						t.Errorf("IndexAddr not unified with X")
					}
				case *ssa.Index:
					seen["Index"] = true
					if g.Val(ins) != g.Val(ins.X) {
						t.Errorf("Index not unified with X")
					}
				case *ssa.Slice:
					seen["Slice"] = true
					if g.Val(ins) != g.Val(ins.X) {
						t.Errorf("Slice not unified with X")
					}
				case *ssa.ChangeType:
					seen["ChangeType"] = true
					if g.Val(ins) != g.Val(ins.X) {
						t.Errorf("ChangeType not unified with X")
					}
				case *ssa.SliceToArrayPointer:
					seen["SliceToArrayPointer"] = true
					if g.Val(ins) != g.Val(ins.X) {
						t.Errorf("SliceToArrayPointer not unified with X")
					}
				case *ssa.Range:
					seen["Range"] = true
					if g.Val(ins) != g.Val(ins.X) {
						t.Errorf("Range not unified with X")
					}
				case *ssa.Extract:
					seen["Extract"] = true
					if c, ok := ins.Tuple.(*ssa.Call); ok && !c.Common().IsInvoke() && c.Common().StaticCallee() != nil {
						if g.Lookup(ins) == nil {
							t.Errorf("Extract from static call not tracked")
						}
					} else if g.Val(ins) != g.Val(ins.Tuple) {
						t.Errorf("Extract from non-call tuple not unified with Tuple")
					}
				case *ssa.MakeInterface:
					seen["MakeInterface"] = true
					if g.Val(ins) != g.Val(ins.X) {
						t.Errorf("MakeInterface not unified with X")
					}
				case *ssa.Convert:
					seen["Convert"] = true
					if g.Val(ins) != g.Val(ins.X) {
						t.Errorf("Convert not unified with X")
					}
				case *ssa.MultiConvert:
					seen["MultiConvert"] = true
					if g.Val(ins) != g.Val(ins.X) {
						t.Errorf("MultiConvert not unified with X")
					}
				case *ssa.ChangeInterface:
					seen["ChangeInterface"] = true
					if g.Val(ins) != g.Val(ins.X) {
						t.Errorf("ChangeInterface not unified with X")
					}
				case *ssa.TypeAssert:
					seen["TypeAssert"] = true
					if g.Val(ins) != g.Val(ins.X) {
						t.Errorf("TypeAssert not unified with X")
					}
				case *ssa.UnOp:
					if ins.Op == token.MUL {
						seen["UnOp(MUL)"] = true
						if g.Val(ins) != g.Pointee(g.Val(ins.X)) {
							t.Errorf("UnOp(MUL) not unified with Pointee(X)")
						}
					}
				case *ssa.Lookup:
					seen["Lookup"] = true
					if g.Val(ins) != g.Pointee(g.Val(ins.X)) {
						t.Errorf("Lookup not unified with Pointee(X)")
					}
				case *ssa.Next:
					seen["Next"] = true
					if g.Val(ins) != g.Pointee(g.Val(ins.Iter)) {
						t.Errorf("Next not unified with Pointee(Iter)")
					}
				case *ssa.Store:
					seen["Store"] = true
					if g.Pointee(g.Val(ins.Addr)) != g.Val(ins.Val) {
						t.Errorf("Store Pointee(Addr) not unified with Val")
					}
				case *ssa.MapUpdate:
					seen["MapUpdate"] = true
					if g.Pointee(g.Val(ins.Map)) != g.Val(ins.Value) {
						t.Errorf("MapUpdate Pointee(Map) not unified with Value")
					}
				}
			}
		}
	}

	for fn := range ssautil.AllFunctions(pkg.Prog) {
		if fn.Pkg == pkg {
			checkFn(fn)
		}
	}

	// Also verify MultiConvert directly on the uninstantiated generic multiConvert function.
	if mc := pkg.Func("multiConvert"); mc != nil {
		checkFn(mc)
	}

	wantCases := []string{
		"Alloc", "MakeSlice", "MakeMap", "MakeClosure", "Phi",
		"FieldAddr", "Field", "IndexAddr", "Index", "Slice",
		"ChangeType", "SliceToArrayPointer", "Range", "Extract",
		"MakeInterface", "Convert", "MultiConvert", "ChangeInterface",
		"TypeAssert", "UnOp(MUL)", "Lookup", "Next", "Store", "MapUpdate",
	}
	for _, name := range wantCases {
		if !seen[name] {
			t.Errorf("SSA instruction case %q was not exercised in test", name)
		}
	}
}
