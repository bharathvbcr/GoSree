package ownership

import (
	"cmp"
	"encoding/binary"
	"errors"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

const (
	// maxCapFieldDepth caps field-path depth in directional capability edges and provenance so
	// recursive types and deep structs converge in bounded rounds and keep FuncFact compact.
	maxCapFieldDepth = 4
	// maxCapEdgesPerFunc caps directional capability edges per FuncFact; excess edges are widened
	// conservatively.
	maxCapEdgesPerFunc = 64
	// maxEffectsPerFunc caps SpawnEffects / WaitEffects per FuncFact.
	maxEffectsPerFunc = 32
	// maxSCCRounds caps fixpoint iterations within a cyclic SCC; if exceeded, members widen to
	// pessimistic summaries.
	maxSCCRounds = 16
	// flagExtV2 in FuncFact's flags byte indicates the v2 extended payload follows Acquires (and hasV2 / ChanReleases / FutureInit / FutureWait).
	flagExtV2 byte = 1 << 7
)

// CapEdgeKind classifies a directional capability flow edge between two summary endpoints.
type CapEdgeKind uint8

const (
	CapFlowAlias  CapEdgeKind = iota // Src aliases or flows into Dst
	CapFlowStore                     // Src is stored into Dst
	CapFlowReturn                    // Src (or its field path) flows into return Dst
	CapFlowEscape                    // Src flows into an escape/global sink
)

// CapEdge represents a directional capability flow from Src to Dst with bounded field paths.
// SrcPos / DstPos index SSA parameters (0..np-1; receiver is 0), followed by results
// (np..np+nr-1), or -1 for package globals / unknown sinks.
type CapEdge struct {
	Kind     CapEdgeKind
	SrcPos   int
	SrcDepth int
	SrcPath  string
	DstPos   int
	DstDepth int
	DstPath  string
	Widened  bool
}

// FreshKind classifies the provenance of a single return value.
type FreshKind uint8

const (
	FreshUnknown     FreshKind = iota // unknown / pessimistic provenance (not fresh)
	FreshAlloc                        // freshly allocated in callee with no external aliases
	FreshParamAlias                   // aliases a specific input parameter (and optional field path)
	FreshGlobalAlias                  // aliases a package global variable
)

// FreshProvenance describes the provenance of a single return value k.
type FreshProvenance struct {
	Kind      FreshKind
	ParamIdx  int    // valid when Kind == FreshParamAlias (-1 otherwise)
	FieldPath string // bounded dot-separated field path on ParamIdx
	Widened   bool
}

// SpawnEffect describes a polymorphic callback spawn effect exported by a wrapper function such as
// SafeGoWG, goFunc, errgroup.Group.Go, or WatchFileForUpdates.
type SpawnEffect struct {
	CallbackParam int    // SSA parameter index of the spawned callback
	Repeated      bool   // callback may run multiple times / concurrently with itself
	Handler       bool   // callback is an http.Handler value
	SyncParam     int    // SSA parameter index of the sync receiver (-1 if none)
	SyncFieldPath string // bounded field path on SyncParam ("" if SyncParam itself)
	WaitMethod    string // FullName of the wait method on the sync object (e.g. "(*sync.WaitGroup).Wait")
}

// WaitEffect records that a function unconditionally waits on a sync object reachable from SyncParam.
type WaitEffect struct {
	SyncParam     int    // SSA parameter index of the receiver/parameter holding the sync object
	SyncFieldPath string // bounded field path on SyncParam ("" if SyncParam itself)
	WaitMethod    string // FullName of the underlying wait method
}

func normalizeFieldPath(path string) (string, bool) {
	if path == "" {
		return "", false
	}
	parts := strings.Split(strings.TrimPrefix(path, "."), ".")
	if len(parts) <= maxCapFieldDepth {
		return "." + strings.Join(parts, "."), false
	}
	return "." + strings.Join(parts[:maxCapFieldDepth], "."), true
}

func joinCapFieldPath(outer, inner string) (string, bool) {
	if outer == "" {
		return normalizeFieldPath(inner)
	}
	if inner == "" {
		return normalizeFieldPath(outer)
	}
	return normalizeFieldPath(outer + "." + strings.TrimPrefix(inner, "."))
}

func commonFieldPathPrefix(a, b string) string {
	if a == "" || b == "" {
		return ""
	}
	pa := strings.Split(strings.TrimPrefix(a, "."), ".")
	pb := strings.Split(strings.TrimPrefix(b, "."), ".")
	n := min(len(pa), len(pb))
	k := 0
	for k < n && pa[k] == pb[k] {
		k++
	}
	if k == 0 {
		return ""
	}
	return "." + strings.Join(pa[:k], ".")
}

// joinFreshProv is the monotone lattice join on FreshProvenance (bottom = FreshAlloc, top = FreshUnknown).
func joinFreshProv(a, b FreshProvenance) FreshProvenance {
	if a == b {
		return a
	}
	if a.Kind == FreshAlloc {
		return b
	}
	if b.Kind == FreshAlloc {
		return a
	}
	if a.Kind == FreshUnknown || b.Kind == FreshUnknown {
		return FreshProvenance{Kind: FreshUnknown, ParamIdx: -1, Widened: a.Widened || b.Widened}
	}
	if a.Kind == FreshGlobalAlias && b.Kind == FreshGlobalAlias {
		return FreshProvenance{Kind: FreshGlobalAlias, ParamIdx: -1, Widened: a.Widened || b.Widened}
	}
	if a.Kind == FreshParamAlias && b.Kind == FreshParamAlias && a.ParamIdx == b.ParamIdx {
		if a.FieldPath == b.FieldPath {
			return FreshProvenance{Kind: FreshParamAlias, ParamIdx: a.ParamIdx, FieldPath: a.FieldPath, Widened: a.Widened || b.Widened}
		}
		return FreshProvenance{
			Kind:      FreshParamAlias,
			ParamIdx:  a.ParamIdx,
			FieldPath: commonFieldPathPrefix(a.FieldPath, b.FieldPath),
			Widened:   true,
		}
	}
	return FreshProvenance{Kind: FreshUnknown, ParamIdx: -1, Widened: true}
}

func mergeFreshProv(prev, next []FreshProvenance) []FreshProvenance {
	n := max(len(prev), len(next))
	if n == 0 {
		return nil
	}
	out := make([]FreshProvenance, n)
	for i := range n {
		switch {
		case i >= len(prev):
			out[i] = next[i]
		case i >= len(next):
			out[i] = prev[i]
		default:
			out[i] = joinFreshProv(prev[i], next[i])
		}
	}
	return out
}

func compareCapEdge(x, y CapEdge) int {
	return cmp.Or(
		cmp.Compare(x.Kind, y.Kind),
		cmp.Compare(x.SrcPos, y.SrcPos),
		cmp.Compare(x.SrcDepth, y.SrcDepth),
		strings.Compare(x.SrcPath, y.SrcPath),
		cmp.Compare(x.DstPos, y.DstPos),
		cmp.Compare(x.DstDepth, y.DstDepth),
		strings.Compare(x.DstPath, y.DstPath),
		boolCompare(x.Widened, y.Widened),
	)
}

func boolCompare(a, b bool) int {
	if a == b {
		return 0
	}
	if !a && b {
		return -1
	}
	return 1
}

// mergeCapEdges returns the sorted, deduplicated union of a and b, capped at maxCapEdgesPerFunc
// with conservative path widening when the cap is exceeded.
func mergeCapEdges(a, b []CapEdge) []CapEdge {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	out := slices.Concat(a, b)
	for i := range out {
		if out[i].SrcPath != "" {
			p, w := normalizeFieldPath(out[i].SrcPath)
			out[i].SrcPath = p
			out[i].Widened = out[i].Widened || w
		}
		if out[i].DstPath != "" {
			p, w := normalizeFieldPath(out[i].DstPath)
			out[i].DstPath = p
			out[i].Widened = out[i].Widened || w
		}
	}
	slices.SortFunc(out, compareCapEdge)
	out = slices.Compact(out)
	if len(out) > maxCapEdgesPerFunc {
		// Widen field paths conservatively to collapse per-field edges before truncating.
		for i := range out {
			if out[i].SrcPath != "" || out[i].DstPath != "" {
				out[i].SrcPath = ""
				out[i].DstPath = ""
				out[i].Widened = true
			}
		}
		slices.SortFunc(out, compareCapEdge)
		out = slices.Compact(out)
		if len(out) > maxCapEdgesPerFunc {
			out = out[:maxCapEdgesPerFunc]
		}
	}
	return out
}

func compareSpawnEffect(x, y SpawnEffect) int {
	return cmp.Or(
		cmp.Compare(x.CallbackParam, y.CallbackParam),
		boolCompare(x.Repeated, y.Repeated),
		boolCompare(x.Handler, y.Handler),
		cmp.Compare(x.SyncParam, y.SyncParam),
		strings.Compare(x.SyncFieldPath, y.SyncFieldPath),
		strings.Compare(x.WaitMethod, y.WaitMethod),
	)
}

// mergeSpawnEffects merges two slices of SpawnEffect monotonically by CallbackParam:
// Repeated and Handler are OR-ed; SyncParam/SyncFieldPath/WaitMethod are kept only when consistent
// and !Repeated (monotone safe widening).
func mergeSpawnEffects(a, b []SpawnEffect) []SpawnEffect {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	byParam := map[int]SpawnEffect{}
	add := func(se SpawnEffect) {
		if se.SyncFieldPath != "" {
			p, _ := normalizeFieldPath(se.SyncFieldPath)
			se.SyncFieldPath = p
		}
		if se.Repeated {
			se.SyncParam = -1
			se.SyncFieldPath = ""
			se.WaitMethod = ""
		}
		prev, ok := byParam[se.CallbackParam]
		if !ok {
			byParam[se.CallbackParam] = se
			return
		}
		merged := SpawnEffect{
			CallbackParam: se.CallbackParam,
			Repeated:      prev.Repeated || se.Repeated,
			Handler:       prev.Handler || se.Handler,
			SyncParam:     -1,
		}
		if !merged.Repeated && prev.SyncParam == se.SyncParam && prev.SyncFieldPath == se.SyncFieldPath && prev.WaitMethod == se.WaitMethod {
			merged.SyncParam = prev.SyncParam
			merged.SyncFieldPath = prev.SyncFieldPath
			merged.WaitMethod = prev.WaitMethod
		}
		byParam[se.CallbackParam] = merged
	}
	for _, se := range a {
		add(se)
	}
	for _, se := range b {
		add(se)
	}
	out := make([]SpawnEffect, 0, len(byParam))
	for _, se := range byParam {
		out = append(out, se)
	}
	slices.SortFunc(out, compareSpawnEffect)
	if len(out) > maxEffectsPerFunc {
		out = out[:maxEffectsPerFunc]
	}
	return out
}

func compareWaitEffect(x, y WaitEffect) int {
	return cmp.Or(
		cmp.Compare(x.SyncParam, y.SyncParam),
		strings.Compare(x.SyncFieldPath, y.SyncFieldPath),
		strings.Compare(x.WaitMethod, y.WaitMethod),
	)
}

func sortWaitEffects(ws []WaitEffect) []WaitEffect {
	if len(ws) == 0 {
		return nil
	}
	out := slices.Clone(ws)
	slices.SortFunc(out, compareWaitEffect)
	out = slices.Compact(out)
	if len(out) > maxEffectsPerFunc {
		out = out[:maxEffectsPerFunc]
	}
	return out
}

// intersectWaitEffects keeps only WaitEffects present in both a and b (WaitEffect is a must-wait fact).
func intersectWaitEffects(a, b []WaitEffect) []WaitEffect {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	var out []WaitEffect
	for _, x := range a {
		if slices.Contains(b, x) {
			out = append(out, x)
		}
	}
	return sortWaitEffects(out)
}

// traceParamFieldPath traces an SSA value v back to a parameter of fn (or through a single-store
// local cell or field/deref chain) and returns (paramIdx, derefDepth, fieldPath, ok).
func traceParamFieldPath(v ssa.Value, fn *ssa.Function) (int, int, string, bool) {
	return traceParamFieldPathSeen(v, fn, map[ssa.Value]bool{})
}

func traceParamFieldPathSeen(v ssa.Value, fn *ssa.Function, seen map[ssa.Value]bool) (int, int, string, bool) {
	var steps []string
	depth := 0
	for v != nil && !seen[v] {
		seen[v] = true
		switch x := v.(type) {
		case *ssa.Parameter:
			idx := slices.Index(fn.Params, x)
			if idx < 0 {
				return -1, 0, "", false
			}
			slices.Reverse(steps)
			path := ""
			if len(steps) > 0 {
				path = "." + strings.Join(steps, ".")
				path, _ = normalizeFieldPath(path)
			}
			return idx, depth, path, true
		case *ssa.FieldAddr:
			if name := fieldNameOf(x.X.Type(), x.Field); name != "" {
				steps = append(steps, name)
			}
			v = x.X
		case *ssa.Field:
			if name := fieldNameOf(x.X.Type(), x.Field); name != "" {
				steps = append(steps, name)
			}
			v = x.X
		case *ssa.UnOp:
			if x.Op != token.MUL {
				return -1, 0, "", false
			}
			// Check if this is a load from a single-store local cell holding a parameter
			// (including cells captured read-only by a closure, such as wg in SafeGoWG or r in goFunc).
			if alloc, ok := x.X.(*ssa.Alloc); ok {
				if sv := singleStoreCell(alloc); sv != nil {
					v = sv
					continue
				}
			}
			depth++
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		case *ssa.Convert:
			v = x.X
		case *ssa.Slice:
			v = x.X
		case *ssa.IndexAddr:
			v = x.X
		case *ssa.Index:
			v = x.X
		case *ssa.MakeInterface:
			v = x.X
		case *ssa.FreeVar:
			return -1, 0, "", false
		default:
			return -1, 0, "", false
		}
	}
	return -1, 0, "", false
}

func fieldNameOf(t types.Type, idx int) string {
	if p, ok := t.Underlying().(*types.Pointer); ok {
		t = p.Elem()
	}
	st, ok := t.Underlying().(*types.Struct)
	if !ok || idx < 0 || idx >= st.NumFields() {
		return ""
	}
	return st.Field(idx).Name()
}

// singleStoreCell returns the unique value stored into alloc if alloc is written exactly once
// (and never written through any closure free variable that captures it).
func singleStoreCell(alloc *ssa.Alloc) ssa.Value {
	if alloc == nil || alloc.Referrers() == nil {
		return nil
	}
	var stored ssa.Value
	stores := 0
	for _, r := range *alloc.Referrers() {
		switch r := r.(type) {
		case *ssa.Store:
			if r.Addr == alloc {
				stored = r.Val
				stores++
			}
		case *ssa.MakeClosure:
			if cf, ok := r.Fn.(*ssa.Function); ok {
				for j, b := range r.Bindings {
					if b == alloc && j < len(cf.FreeVars) && cf.FreeVars[j].Referrers() != nil {
						for _, fr := range *cf.FreeVars[j].Referrers() {
							if st, ok := fr.(*ssa.Store); ok && st.Addr == cf.FreeVars[j] {
								return nil
							}
						}
					}
				}
			}
		}
	}
	if stores == 1 {
		return stored
	}
	return nil
}

// traceClosureValToOuterParam traces a value inside a closure body back through mc.Bindings to an
// outer function's parameter and field path.
func traceClosureValToOuterParam(v ssa.Value, closureFn *ssa.Function, mc *ssa.MakeClosure, outerFn *ssa.Function) (int, int, string, bool) {
	var steps []string
	depth := 0
	seen := map[ssa.Value]bool{}
	for v != nil && !seen[v] {
		seen[v] = true
		switch x := v.(type) {
		case *ssa.FreeVar:
			j := slices.Index(closureFn.FreeVars, x)
			if j < 0 || j >= len(mc.Bindings) {
				return -1, 0, "", false
			}
			binding := mc.Bindings[j]
			// A captured variable in SSA is often an *ssa.Alloc cell with a single store of the outer param.
			if alloc, ok := binding.(*ssa.Alloc); ok && alloc.Referrers() != nil {
				var stored ssa.Value
				stores := 0
				for _, r := range *alloc.Referrers() {
					if st, ok := r.(*ssa.Store); ok && st.Addr == alloc {
						stored = st.Val
						stores++
					}
				}
				if stores == 1 && stored != nil {
					binding = stored
					if depth > 0 {
						depth-- // undo the deref of the capture cell
					}
				}
			}
			pIdx, pDepth, pPath, ok := traceParamFieldPath(binding, outerFn)
			if !ok {
				return -1, 0, "", false
			}
			slices.Reverse(steps)
			innerPath := ""
			if len(steps) > 0 {
				innerPath = "." + strings.Join(steps, ".")
			}
			combined, _ := joinCapFieldPath(pPath, innerPath)
			return pIdx, pDepth + depth, combined, true
		case *ssa.FieldAddr:
			if name := fieldNameOf(x.X.Type(), x.Field); name != "" {
				steps = append(steps, name)
			}
			v = x.X
		case *ssa.Field:
			if name := fieldNameOf(x.X.Type(), x.Field); name != "" {
				steps = append(steps, name)
			}
			v = x.X
		case *ssa.UnOp:
			if x.Op != token.MUL {
				return -1, 0, "", false
			}
			depth++
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		default:
			return -1, 0, "", false
		}
	}
	return -1, 0, "", false
}

// extractCapEdgesAndFreshProv computes directional CapEdges and per-result FreshProvenance for fn.
func extractCapEdgesAndFreshProv(fn *ssa.Function, g *graph, s *summary, st *state) {
	np := len(fn.Params)
	nRes := len(s.freshResult)
	var edges []CapEdge

	// 1. Directional store edges between parameters (e.g. dst.field = src).
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			store, ok := ins.(*ssa.Store)
			if !ok {
				continue
			}
			srcP, srcD, srcPath, srcOK := traceParamFieldPath(store.Val, fn)
			dstP, dstD, dstPath, dstOK := traceParamFieldPath(store.Addr, fn)
			if srcOK && dstOK && srcP != dstP {
				sp, sw := normalizeFieldPath(srcPath)
				dp, dw := normalizeFieldPath(dstPath)
				edges = append(edges, CapEdge{
					Kind:     CapFlowStore,
					SrcPos:   srcP,
					SrcDepth: srcD,
					SrcPath:  sp,
					DstPos:   dstP,
					DstDepth: dstD,
					DstPath:  dp,
					Widened:  sw || dw,
				})
			}
		}
	}

	// 2. Per-result freshness provenance and return capability edges.
	prov := make([]FreshProvenance, nRes)
	for k := range prov {
		prov[k] = FreshProvenance{Kind: FreshAlloc, ParamIdx: -1}
	}
	for _, b := range fn.Blocks {
		if len(b.Instrs) == 0 {
			continue
		}
		ret, ok := b.Instrs[len(b.Instrs)-1].(*ssa.Return)
		if !ok {
			continue
		}
		for k, r := range ret.Results {
			if k >= nRes {
				break
			}
			n := g.val(r)
			if n == nil {
				// Shareable return value: always safe/fresh.
				continue
			}
			// Check direct parameter/field-path origin first.
			if pIdx, pDepth, pPath, pOK := traceParamFieldPath(r, fn); pOK {
				normP, widened := normalizeFieldPath(pPath)
				edges = append(edges, CapEdge{
					Kind:     CapFlowReturn,
					SrcPos:   pIdx,
					SrcDepth: pDepth,
					SrcPath:  normP,
					DstPos:   np + k,
					DstDepth: 0,
					Widened:  widened,
				})
				if s.freshResult[k] {
					prov[k] = joinFreshProv(prov[k], FreshProvenance{
						Kind:      FreshParamAlias,
						ParamIdx:  pIdx,
						FieldPath: normP,
						Widened:   widened,
					})
					continue
				}
			}
			if s.freshResult[k] {
				// Check if linked to a parameter via Links.
				linkedParam := -1
				multiParam := false
				for _, l := range s.links {
					if l.B == np+k && l.A < np {
						if linkedParam == -1 {
							linkedParam = l.A
						} else if linkedParam != l.A {
							multiParam = true
						}
					}
				}
				if linkedParam >= 0 && !multiParam {
					prov[k] = joinFreshProv(prov[k], FreshProvenance{
						Kind:     FreshParamAlias,
						ParamIdx: linkedParam,
					})
				} else if multiParam {
					prov[k] = joinFreshProv(prov[k], FreshProvenance{
						Kind:     FreshUnknown,
						ParamIdx: -1,
					})
				}
				continue
			}
			// Not fresh: distinguish global alias from unknown foreign provenance.
			hasGlobal := false
			hasOther := false
			for c := range g.region(n) {
				for _, e := range c.events {
					if e.kind == evReturn || e.kind == evWrite || e.kind == evRead || e.kind == evReflectStruct || e.kind == evRelease {
						continue
					}
					if e.global != nil {
						hasGlobal = true
					} else if !(e.kind == evForeign && e.param >= 0) {
						hasOther = true
					}
				}
			}
			if hasGlobal && !hasOther {
				prov[k] = joinFreshProv(prov[k], FreshProvenance{Kind: FreshGlobalAlias, ParamIdx: -1})
				edges = append(edges, CapEdge{
					Kind:   CapFlowReturn,
					SrcPos: -1,
					DstPos: np + k,
				})
			} else {
				prov[k] = joinFreshProv(prov[k], FreshProvenance{Kind: FreshUnknown, ParamIdx: -1})
			}
		}
	}

	// 3. Escape edges for parameters that leak to non-linked sinks.
	for i := range fn.Params {
		if s.leakParam[i] {
			edges = append(edges, CapEdge{
				Kind:   CapFlowEscape,
				SrcPos: i,
				DstPos: -1,
			})
		}
	}

	s.freshProv = prov
	s.capEdges = mergeCapEdges(nil, edges)
}

// extractSpawnAndWaitEffects infers polymorphic SpawnEffects and WaitEffects for wrapper functions.
func extractSpawnAndWaitEffects(fn *ssa.Function, g *graph, s *summary, st *state) {
	var waitEffects []WaitEffect
	var spawnEffects []SpawnEffect

	// Collect all normal return blocks to verify must-wait dominance.
	var retBlocks []*ssa.BasicBlock
	for _, b := range fn.Blocks {
		if len(b.Instrs) > 0 {
			if _, ok := b.Instrs[len(b.Instrs)-1].(*ssa.Return); ok {
				retBlocks = append(retBlocks, b)
			}
		}
	}
	dominatesAllReturns := func(ins ssa.Instruction) bool {
		if len(retBlocks) == 0 {
			return false
		}
		for _, rb := range retBlocks {
			if !ins.Block().Dominates(rb) {
				return false
			}
		}
		return true
	}

	// 1. Detect WaitEffects (unconditional Wait calls on a parameter or receiver field).
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			call, ok := ins.(*ssa.Call)
			if !ok || call.Call.IsInvoke() || !dominatesAllReturns(call) {
				continue
			}
			callee := call.Call.StaticCallee()
			if callee == nil {
				continue
			}
			if obj, ok := callee.Object().(*types.Func); ok {
				name := obj.FullName()
				if (name == "(*sync.WaitGroup).Wait" || name == "(*golang.org/x/sync/errgroup.Group).Wait") && len(call.Call.Args) > 0 {
					if pIdx, _, pPath, ok := traceParamFieldPath(call.Call.Args[0], fn); ok {
						normP, _ := normalizeFieldPath(pPath)
						waitEffects = append(waitEffects, WaitEffect{
							SyncParam:     pIdx,
							SyncFieldPath: normP,
							WaitMethod:    name,
						})
					}
					continue
				}
			}
			if callee != fn {
				cs := st.summary(callee)
				for _, we := range cs.waitEffects {
					if we.SyncParam >= 0 && we.SyncParam < len(call.Call.Args) {
						if pIdx, _, outerPath, ok := traceParamFieldPath(call.Call.Args[we.SyncParam], fn); ok {
							combined, _ := joinCapFieldPath(outerPath, we.SyncFieldPath)
							waitEffects = append(waitEffects, WaitEffect{
								SyncParam:     pIdx,
								SyncFieldPath: combined,
								WaitMethod:    we.WaitMethod,
							})
						}
					}
				}
			}
		}
	}

	// Collect wg.Add(1) calls in fn for pairing with direct `go` statements.
	type wgAddSite struct {
		ins       *ssa.Call
		syncParam int
		syncPath  string
	}
	var wgAdds []wgAddSite
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			call, ok := ins.(*ssa.Call)
			if !ok || call.Call.IsInvoke() || len(call.Call.Args) < 2 {
				continue
			}
			callee := call.Call.StaticCallee()
			if callee == nil {
				continue
			}
			obj, ok := callee.Object().(*types.Func)
			if !ok || obj.FullName() != "(*sync.WaitGroup).Add" {
				continue
			}
			c, ok := call.Call.Args[1].(*ssa.Const)
			if !ok || c.Value == nil || c.Int64() != 1 || ssautil.ReachableAfter(call)(call) {
				continue
			}
			if pIdx, _, pPath, ok := traceParamFieldPath(call.Call.Args[0], fn); ok {
				normP, _ := normalizeFieldPath(pPath)
				wgAdds = append(wgAdds, wgAddSite{ins: call, syncParam: pIdx, syncPath: normP})
			}
		}
	}

	// Helper: find callback parameters invoked inside a spawned closure body, and whether any
	// invocation is repeated (in a loop or called multiple times).
	findInvokedCallbacks := func(body *ssa.Function, mc *ssa.MakeClosure, goArgs []ssa.Value) map[int]struct {
		repeated bool
		calls    []ssa.Instruction
	} {
		out := map[int]struct {
			repeated bool
			calls    []ssa.Instruction
		}{}
		for _, bb := range body.Blocks {
			for _, bins := range bb.Instrs {
				ci, ok := bins.(ssa.CallInstruction)
				if !ok || ci.Common().IsInvoke() {
					continue
				}
				// Direct call of a callback parameter captured by mc or passed as a go arg.
				cbIdx := -1
				if pIdx, _, pPath, ok := traceClosureValToOuterParam(ci.Common().Value, body, mc, fn); ok && pPath == "" {
					if _, isSig := fn.Params[pIdx].Type().Underlying().(*types.Signature); isSig {
						cbIdx = pIdx
					}
				} else if p, ok := ci.Common().Value.(*ssa.Parameter); ok {
					if ai := slices.Index(body.Params, p); ai >= 0 && ai < len(goArgs) {
						if pIdx, _, pPath, ok := traceParamFieldPath(goArgs[ai], fn); ok && pPath == "" {
							if _, isSig := fn.Params[pIdx].Type().Underlying().(*types.Signature); isSig {
								cbIdx = pIdx
							}
						}
					}
				}
				if cbIdx < 0 {
					continue
				}
				entry := out[cbIdx]
				entry.calls = append(entry.calls, bins)
				if len(entry.calls) > 1 || ssautil.ReachableAfter(bins)(bins) {
					entry.repeated = true
				}
				out[cbIdx] = entry
			}
		}
		return out
	}

	// Helper: check if body calls wg.Done() on (syncParam, syncPath) cleanly after every cbCall.
	bodyReleasesWGAfter := func(body *ssa.Function, mc *ssa.MakeClosure, syncParam int, syncPath string, cbCalls []ssa.Instruction) bool {
		var doneDefer *ssa.Defer
		var doneCalls []ssa.Instruction
		for _, bb := range body.Blocks {
			for _, bins := range bb.Instrs {
				ci, ok := bins.(ssa.CallInstruction)
				if !ok || ci.Common().IsInvoke() || len(ci.Common().Args) == 0 {
					continue
				}
				callee := ci.Common().StaticCallee()
				if callee == nil {
					continue
				}
				obj, ok := callee.Object().(*types.Func)
				if !ok || obj.FullName() != "(*sync.WaitGroup).Done" {
					continue
				}
				pIdx, _, pPath, ok := traceClosureValToOuterParam(ci.Common().Args[0], body, mc, fn)
				if !ok || pIdx != syncParam || pPath != syncPath {
					continue
				}
				if d, isDef := bins.(*ssa.Defer); isDef {
					doneDefer = d
				} else {
					doneCalls = append(doneCalls, bins)
				}
			}
		}
		if doneDefer != nil {
			// A deferred wg.Done() runs after all non-deferred cbCalls, and after any deferred
			// cbCall registered after doneDefer. Reject only if a deferred cbCall was registered
			// before doneDefer (LIFO would run it after wg.Done()).
			for _, c := range cbCalls {
				if d2, isDef := c.(*ssa.Defer); isDef {
					if d2 == doneDefer || ssautil.ReachableAfter(d2)(doneDefer) {
						return false
					}
				}
			}
			// doneDefer must dominate every cbCall (registered before cb runs).
			for _, c := range cbCalls {
				if !ssautil.Dominates(doneDefer, c) {
					return false
				}
			}
			return true
		}
		if len(doneCalls) > 0 {
			for _, dc := range doneCalls {
				after := ssautil.ReachableAfter(dc)
				for _, c := range cbCalls {
					if _, isDef := c.(*ssa.Defer); isDef || after(c) {
						return false
					}
				}
			}
			return true
		}
		return false
	}

	// 2. Detect SpawnEffects from direct `go` statements and transitive spawner calls.
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			switch ins := ins.(type) {
			case *ssa.Go:
				inLoop := ssautil.ReachableAfter(ins)(ins)
				// Case 2a: direct `go cb(...)`
				if pIdx, _, pPath, ok := traceParamFieldPath(ins.Call.Value, fn); ok && pPath == "" {
					if _, isSig := fn.Params[pIdx].Type().Underlying().(*types.Signature); isSig {
						spawnEffects = append(spawnEffects, SpawnEffect{
							CallbackParam: pIdx,
							Repeated:      inLoop,
							SyncParam:     -1,
						})
					}
					continue
				}
				// Case 2b: `go func() { ... cb() ... }()`
				mc, ok := ins.Call.Value.(*ssa.MakeClosure)
				if !ok {
					continue
				}
				body, ok := mc.Fn.(*ssa.Function)
				if !ok || len(body.Blocks) == 0 {
					continue
				}
				invoked := findInvokedCallbacks(body, mc, ins.Call.Args)
				for cbIdx, info := range invoked {
					rep := inLoop || info.repeated
					se := SpawnEffect{
						CallbackParam: cbIdx,
						Repeated:      rep,
						SyncParam:     -1,
					}
					if !rep {
						for _, wa := range wgAdds {
							if ssautil.Dominates(wa.ins, ins) && bodyReleasesWGAfter(body, mc, wa.syncParam, wa.syncPath, info.calls) {
								se.SyncParam = wa.syncParam
								se.SyncFieldPath = wa.syncPath
								se.WaitMethod = "(*sync.WaitGroup).Wait"
								break
							}
						}
					}
					spawnEffects = append(spawnEffects, se)
				}
			case *ssa.Call:
				if ins.Call.IsInvoke() {
					continue
				}
				callee := ins.Call.StaticCallee()
				if callee == nil || callee == fn {
					continue
				}
				sp, ok := st.spawnOf(fn, ins)
				if !ok || sp.arg < 0 || sp.arg >= len(ins.Call.Args) {
					continue
				}
				inLoop := ssautil.ReachableAfter(ins)(ins)
				resolveSync := func() (int, string, string) {
					if sp.syncParam >= 0 && sp.syncParam < len(ins.Call.Args) && sp.Wait != "" {
						if pIdx, _, outerPath, ok := traceParamFieldPath(ins.Call.Args[sp.syncParam], fn); ok {
							combined, _ := joinCapFieldPath(outerPath, sp.syncFieldPath)
							return pIdx, combined, sp.Wait
						}
					}
					return -1, "", ""
				}
				// Direct forwarding of callback param: e.g. `SafeGoWG(wg, cb)` -> `wg.Go(cb)`
				if pIdx, _, pPath, ok := traceParamFieldPath(sp.fn, fn); ok && pPath == "" {
					if _, isSig := fn.Params[pIdx].Type().Underlying().(*types.Signature); isSig {
						rep := sp.Repeated || inLoop
						syncP, syncPath, waitM := -1, "", ""
						if !rep {
							syncP, syncPath, waitM = resolveSync()
						}
						spawnEffects = append(spawnEffects, SpawnEffect{
							CallbackParam: pIdx,
							Repeated:      rep,
							Handler:       sp.HandlerMethod != "",
							SyncParam:     syncP,
							SyncFieldPath: syncPath,
							WaitMethod:    waitM,
						})
					}
					continue
				}
				// Closure wrapping callback param: e.g. `wg.Go(func() { defer recover(); cb() })`
				if mc, ok := sp.fn.(*ssa.MakeClosure); ok {
					if body, ok := mc.Fn.(*ssa.Function); ok && len(body.Blocks) > 0 {
						invoked := findInvokedCallbacks(body, mc, nil)
						for cbIdx, info := range invoked {
							rep := sp.Repeated || inLoop || info.repeated
							syncP, syncPath, waitM := -1, "", ""
							if !rep {
								syncP, syncPath, waitM = resolveSync()
							}
							spawnEffects = append(spawnEffects, SpawnEffect{
								CallbackParam: cbIdx,
								Repeated:      rep,
								Handler:       sp.HandlerMethod != "",
								SyncParam:     syncP,
								SyncFieldPath: syncPath,
								WaitMethod:    waitM,
							})
						}
					}
				}
			}
		}
	}

	s.spawnEffects = mergeSpawnEffects(nil, spawnEffects)
	for _, se := range s.spawnEffects {
		if se.CallbackParam >= 0 && se.CallbackParam < len(s.spawnParam) && !s.isoParam[se.CallbackParam] {
			s.spawnParam[se.CallbackParam] = true
		}
	}
	s.waitEffects = sortWaitEffects(waitEffects)
}

// computeInferredIsoEligible returns the set of unexported package functions whose every reference
// in the package is a direct static call (with at least one caller), so inferring implicit
// ownership transfer on an unannotated parameter is sound because every possible caller checks
// ownership at the call site.
func computeInferredIsoEligible(fns []*ssa.Function, inPkg map[*ssa.Function]bool) map[*ssa.Function]bool {
	hasStaticCall := make(map[*ssa.Function]bool, len(fns))
	disqualified := make(map[*ssa.Function]bool, len(fns))
	var opBuf [8]*ssa.Value
	for _, fn := range fns {
		if len(fn.Blocks) == 0 {
			continue
		}
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				if mi, ok := ins.(*ssa.MakeInterface); ok && fn.Prog != nil {
					ms := fn.Prog.MethodSets.MethodSet(mi.X.Type())
					for k := range ms.Len() {
						if mv := fn.Prog.MethodValue(ms.At(k)); mv != nil {
							if m := methodBehind(mv); m != nil {
								mv = m
							}
							if o := mv.Origin(); o != nil {
								mv = o
							}
							disqualified[mv] = true
						}
					}
				}
				if ci, ok := ins.(ssa.CallInstruction); ok && !ci.Common().IsInvoke() {
					if target := ci.Common().StaticCallee(); target != nil {
						if o := target.Origin(); o != nil {
							target = o
						}
						if inPkg[target] {
							hasStaticCall[target] = true
						}
					}
					// Any function passed as an argument (not callee) escapes as a function value.
					for _, a := range ci.Common().Args {
						if f, ok := a.(*ssa.Function); ok {
							if m := methodBehind(f); m != nil {
								f = m
							}
							if o := f.Origin(); o != nil {
								f = o
							}
							disqualified[f] = true
						}
					}
					continue
				}
				for _, op := range ins.Operands(opBuf[:0]) {
					if op == nil || *op == nil {
						continue
					}
					if f, ok := (*op).(*ssa.Function); ok {
						if m := methodBehind(f); m != nil {
							f = m
						}
						if o := f.Origin(); o != nil {
							f = o
						}
						disqualified[f] = true
					}
				}
			}
		}
	}
	eligible := make(map[*ssa.Function]bool, len(fns))
	for _, fn := range fns {
		if len(fn.Blocks) == 0 || fn.Parent() != nil || fn.Synthetic != "" {
			continue
		}
		obj, ok := fn.Object().(*types.Func)
		if !ok || obj.Exported() {
			continue
		}
		if hasStaticCall[fn] && !disqualified[fn] {
			eligible[fn] = true
		}
	}
	return eligible
}

// tarjanSCCs partitions fns into strongly connected components using Tarjan's algorithm.
// Returned SCCs are in deterministic bottom-up topological order (callees before callers), with
// each SCC's members sorted by fnIdx.
func tarjanSCCs(fns []*ssa.Function, callees map[*ssa.Function][]*ssa.Function, fnIdx map[*ssa.Function]int) [][]*ssa.Function {
	n := len(fns)
	index := make([]int, n)
	lowlink := make([]int, n)
	onStack := make([]bool, n)
	for i := range index {
		index[i] = -1
	}
	curIdx := 0
	var stack []int
	var sccs [][]*ssa.Function

	var strongConnect func(v int)
	strongConnect = func(v int) {
		index[v] = curIdx
		lowlink[v] = curIdx
		curIdx++
		stack = append(stack, v)
		onStack[v] = true

		for _, wFn := range callees[fns[v]] {
			w, ok := fnIdx[wFn]
			if !ok {
				continue
			}
			if index[w] == -1 {
				strongConnect(w)
				if lowlink[w] < lowlink[v] {
					lowlink[v] = lowlink[w]
				}
			} else if onStack[w] {
				if index[w] < lowlink[v] {
					lowlink[v] = index[w]
				}
			}
		}

		if lowlink[v] == index[v] {
			var comp []int
			for {
				w := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				onStack[w] = false
				comp = append(comp, w)
				if w == v {
					break
				}
			}
			slices.Sort(comp)
			scc := make([]*ssa.Function, len(comp))
			for i, idx := range comp {
				scc[i] = fns[idx]
			}
			sccs = append(sccs, scc)
		}
	}

	for i := range n {
		if index[i] == -1 {
			strongConnect(i)
		}
	}
	return sccs
}

func appendFactString(buf []byte, s string) []byte {
	buf = binary.AppendUvarint(buf, uint64(len(s)))
	return append(buf, s...)
}

func readFactString(data []byte, maxLen uint64) (string, []byte, error) {
	n, r := binary.Uvarint(data)
	if r <= 0 || n > maxLen || n > uint64(len(data)-r) {
		return "", nil, errors.New("corrupt FuncFact string length")
	}
	data = data[r:]
	return string(data[:n]), data[n:], nil
}

func (f *FuncFact) hasExtV2() bool {
	return len(f.InferredIso) > 0 || len(f.FreshProv) > 0 || len(f.CapEdges) > 0 || len(f.SpawnEffects) > 0 || len(f.WaitEffects) > 0
}

func appendExtV2(buf []byte, f *FuncFact) []byte {
	buf = appendBoolBits(buf, f.InferredIso)

	buf = binary.AppendUvarint(buf, uint64(len(f.FreshProv)))
	for _, fp := range f.FreshProv {
		var kb byte = byte(fp.Kind) & 0x7f
		if fp.Widened {
			kb |= 0x80
		}
		buf = append(buf, kb)
		buf = binary.AppendVarint(buf, int64(fp.ParamIdx))
		buf = appendFactString(buf, fp.FieldPath)
	}

	buf = binary.AppendUvarint(buf, uint64(len(f.CapEdges)))
	for _, ce := range f.CapEdges {
		var kb byte = byte(ce.Kind) & 0x7f
		if ce.Widened {
			kb |= 0x80
		}
		buf = append(buf, kb)
		buf = binary.AppendVarint(buf, int64(ce.SrcPos))
		buf = binary.AppendVarint(buf, int64(ce.SrcDepth))
		buf = appendFactString(buf, ce.SrcPath)
		buf = binary.AppendVarint(buf, int64(ce.DstPos))
		buf = binary.AppendVarint(buf, int64(ce.DstDepth))
		buf = appendFactString(buf, ce.DstPath)
	}

	buf = binary.AppendUvarint(buf, uint64(len(f.SpawnEffects)))
	for _, se := range f.SpawnEffects {
		var sb byte
		if se.Repeated {
			sb |= 1 << 0
		}
		if se.Handler {
			sb |= 1 << 1
		}
		buf = append(buf, sb)
		buf = binary.AppendVarint(buf, int64(se.CallbackParam))
		buf = binary.AppendVarint(buf, int64(se.SyncParam))
		buf = appendFactString(buf, se.SyncFieldPath)
		buf = appendFactString(buf, se.WaitMethod)
	}

	buf = binary.AppendUvarint(buf, uint64(len(f.WaitEffects)))
	for _, we := range f.WaitEffects {
		buf = binary.AppendVarint(buf, int64(we.SyncParam))
		buf = appendFactString(buf, we.SyncFieldPath)
		buf = appendFactString(buf, we.WaitMethod)
	}
	return buf
}

func decodeExtV2(f *FuncFact, rest []byte) error {
	var err error
	if f.InferredIso, rest, err = readBoolBits(rest); err != nil {
		return err
	}

	// Each FreshProvenance needs at least 3 bytes (kind + paramIdx + pathLen).
	nProv, r := binary.Uvarint(rest)
	if r <= 0 || nProv > 1<<16 || nProv > uint64(len(rest)-r)/3 {
		return errors.New("corrupt FuncFact fresh provenance length")
	}
	rest = rest[r:]
	if nProv > 0 {
		f.FreshProv = make([]FreshProvenance, int(nProv))
		for i := range f.FreshProv {
			if len(rest) < 1 {
				return errors.New("truncated FuncFact fresh provenance kind")
			}
			kb := rest[0]
			rest = rest[1:]
			pIdx, nr := binary.Varint(rest)
			if nr <= 0 {
				return errors.New("truncated FuncFact fresh provenance param")
			}
			rest = rest[nr:]
			fp, next, err := readFactString(rest, 4096)
			if err != nil {
				return err
			}
			rest = next
			f.FreshProv[i] = FreshProvenance{
				Kind:      FreshKind(kb & 0x7f),
				ParamIdx:  int(pIdx),
				FieldPath: fp,
				Widened:   (kb & 0x80) != 0,
			}
		}
	} else {
		f.FreshProv = nil
	}

	// Each CapEdge needs at least 7 bytes (kind + 4 varints + 2 string lengths).
	nEdges, r := binary.Uvarint(rest)
	if r <= 0 || nEdges > 1<<16 || nEdges > uint64(len(rest)-r)/7 {
		return errors.New("corrupt FuncFact cap edges length")
	}
	rest = rest[r:]
	if nEdges > 0 {
		f.CapEdges = make([]CapEdge, int(nEdges))
		for i := range f.CapEdges {
			if len(rest) < 1 {
				return errors.New("truncated FuncFact cap edge kind")
			}
			kb := rest[0]
			rest = rest[1:]
			srcP, nr := binary.Varint(rest)
			if nr <= 0 {
				return errors.New("truncated FuncFact cap edge srcPos")
			}
			rest = rest[nr:]
			srcD, nr := binary.Varint(rest)
			if nr <= 0 {
				return errors.New("truncated FuncFact cap edge srcDepth")
			}
			rest = rest[nr:]
			srcPath, next, err := readFactString(rest, 4096)
			if err != nil {
				return err
			}
			rest = next
			dstP, nr := binary.Varint(rest)
			if nr <= 0 {
				return errors.New("truncated FuncFact cap edge dstPos")
			}
			rest = rest[nr:]
			dstD, nr := binary.Varint(rest)
			if nr <= 0 {
				return errors.New("truncated FuncFact cap edge dstDepth")
			}
			rest = rest[nr:]
			dstPath, next, err := readFactString(rest, 4096)
			if err != nil {
				return err
			}
			rest = next
			f.CapEdges[i] = CapEdge{
				Kind:     CapEdgeKind(kb & 0x7f),
				SrcPos:   int(srcP),
				SrcDepth: int(srcD),
				SrcPath:  srcPath,
				DstPos:   int(dstP),
				DstDepth: int(dstD),
				DstPath:  dstPath,
				Widened:  (kb & 0x80) != 0,
			}
		}
	} else {
		f.CapEdges = nil
	}

	// Each SpawnEffect needs at least 5 bytes (flags + 2 varints + 2 string lengths).
	nSpawn, r := binary.Uvarint(rest)
	if r <= 0 || nSpawn > 1<<16 || nSpawn > uint64(len(rest)-r)/5 {
		return errors.New("corrupt FuncFact spawn effects length")
	}
	rest = rest[r:]
	if nSpawn > 0 {
		f.SpawnEffects = make([]SpawnEffect, int(nSpawn))
		for i := range f.SpawnEffects {
			if len(rest) < 1 {
				return errors.New("truncated FuncFact spawn effect flags")
			}
			sb := rest[0]
			rest = rest[1:]
			cbP, nr := binary.Varint(rest)
			if nr <= 0 {
				return errors.New("truncated FuncFact spawn effect callback param")
			}
			rest = rest[nr:]
			syncP, nr := binary.Varint(rest)
			if nr <= 0 {
				return errors.New("truncated FuncFact spawn effect sync param")
			}
			rest = rest[nr:]
			syncPath, next, err := readFactString(rest, 4096)
			if err != nil {
				return err
			}
			rest = next
			waitM, next, err := readFactString(rest, 4096)
			if err != nil {
				return err
			}
			rest = next
			f.SpawnEffects[i] = SpawnEffect{
				CallbackParam: int(cbP),
				Repeated:      (sb & (1 << 0)) != 0,
				Handler:       (sb & (1 << 1)) != 0,
				SyncParam:     int(syncP),
				SyncFieldPath: syncPath,
				WaitMethod:    waitM,
			}
		}
	} else {
		f.SpawnEffects = nil
	}

	// Each WaitEffect needs at least 3 bytes (varint + 2 string lengths).
	nWait, r := binary.Uvarint(rest)
	if r <= 0 || nWait > 1<<16 || nWait > uint64(len(rest)-r)/3 {
		return errors.New("corrupt FuncFact wait effects length")
	}
	rest = rest[r:]
	if nWait > 0 {
		f.WaitEffects = make([]WaitEffect, int(nWait))
		for i := range f.WaitEffects {
			syncP, nr := binary.Varint(rest)
			if nr <= 0 {
				return errors.New("truncated FuncFact wait effect sync param")
			}
			rest = rest[nr:]
			syncPath, next, err := readFactString(rest, 4096)
			if err != nil {
				return err
			}
			rest = next
			waitM, next, err := readFactString(rest, 4096)
			if err != nil {
				return err
			}
			rest = next
			f.WaitEffects[i] = WaitEffect{
				SyncParam:     int(syncP),
				SyncFieldPath: syncPath,
				WaitMethod:    waitM,
			}
		}
	} else {
		f.WaitEffects = nil
	}
	return nil
}
