package ownership

import (
	"go/token"
	"go/types"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/kinds"
	"github.com/bharathvbcr/gosree/internal/ssautil"
)

const (
	// closurePlaceMaxDepth bounds the field/deref chain depth when projecting a closure FreeVar
	// or parent cell access. Exceeding it falls back conservatively to whole-object capture.
	closurePlaceMaxDepth = 8
	// closurePlaceStepLimit bounds the total referrer edges visited per FreeVar or cell group.
	// Exceeding it falls back conservatively to whole-object capture / non-final cell.
	closurePlaceStepLimit = 64
)

// placeStep is one step in an access path from a captured root value.
type placeStep struct {
	deref bool // true for pointer dereference (*ssa.UnOp MUL); false for struct field
	field int  // struct field index when !deref
}

// placeAccess describes one access to a place path rooted at a captured variable or cell.
type placeAccess struct {
	steps     []placeStep
	written   bool
	shareable bool
	leafVal   ssa.Value
	anchor    ssa.Instruction // instruction where the access occurs (used for CFG reachability)
}

// freeVarProjection is the result of projecting a closure's FreeVar to its accessed places.
type freeVarProjection struct {
	escaped bool
	places  []placeAccess
}

// extractFreeVarPlaces walks fv's referrers to collect the minimal accessed (root, field-path)
// places. Any escaping, dynamic, or unrecognized use sets escaped=true so callers fall back
// conservatively to whole-object capture.
func extractFreeVarPlaces(cls *kinds.Classifier, fv *ssa.FreeVar) freeVarProjection {
	if fv == nil || cls == nil {
		return freeVarProjection{escaped: true}
	}
	w := placeWalker{cls: cls}
	w.walk(fv, nil, 0, false)
	if w.escaped {
		return freeVarProjection{escaped: true}
	}
	return freeVarProjection{places: w.places}
}

type placeWalker struct {
	cls     *kinds.Classifier
	steps   int
	escaped bool
	places  []placeAccess
}

func cloneSteps(steps []placeStep, extra ...placeStep) []placeStep {
	out := make([]placeStep, len(steps)+len(extra))
	copy(out, steps)
	copy(out[len(steps):], extra)
	return out
}

func (w *placeWalker) record(steps []placeStep, written, shareable bool, leaf ssa.Value, anchor ssa.Instruction) {
	w.places = append(w.places, placeAccess{
		steps:     cloneSteps(steps),
		written:   written,
		shareable: shareable,
		leafVal:   leaf,
		anchor:    anchor,
	})
}

func (w *placeWalker) walk(cur ssa.Value, path []placeStep, depth int, afterPtrLoad bool) {
	if w.escaped {
		return
	}
	if depth > closurePlaceMaxDepth {
		w.escaped = true
		return
	}
	refs := cur.Referrers()
	if refs == nil {
		w.escaped = true
		return
	}
	for _, r := range *refs {
		if w.escaped {
			return
		}
		if _, dbg := r.(*ssa.DebugRef); dbg {
			continue
		}
		w.steps++
		if w.steps > closurePlaceStepLimit {
			w.escaped = true
			return
		}
		switch r := r.(type) {
		case *ssa.FieldAddr:
			if r.X != cur {
				w.escaped = true
				return
			}
			nextPath := path
			if afterPtrLoad {
				nextPath = cloneSteps(path, placeStep{deref: true}, placeStep{field: r.Field})
			} else {
				nextPath = cloneSteps(path, placeStep{field: r.Field})
			}
			if w.cls.Shareable(r.Type()) && shareableFieldAddrReadOnly(r) {
				w.record(nextPath, false, true, r, r)
				continue
			}
			w.walk(r, nextPath, depth+1, false)

		case *ssa.Field:
			if r.X != cur {
				w.escaped = true
				return
			}
			nextPath := cloneSteps(path, placeStep{field: r.Field})
			if w.cls.Shareable(r.Type()) {
				w.record(nextPath, false, true, r, r)
				continue
			}
			w.walk(r, nextPath, depth+1, false)

		case *ssa.UnOp:
			if r.Op != token.MUL || r.X != cur {
				w.escaped = true
				return
			}
			loadPath := path
			if afterPtrLoad {
				loadPath = cloneSteps(path, placeStep{deref: true})
			}
			if w.cls.Shareable(r.Type()) {
				w.record(loadPath, false, true, r, r)
				continue
			}
			switch r.Type().Underlying().(type) {
			case *types.Pointer:
				w.walk(r, loadPath, depth+1, true)
			case *types.Slice:
				if len(loadPath) == 0 {
					w.escaped = true
					return
				}
				written, ok := sliceReadOnlyOrWritten(r)
				if !ok {
					w.escaped = true
					return
				}
				w.record(loadPath, written, false, r, r)
			case *types.Struct:
				w.walk(r, loadPath, depth+1, false)
			default:
				w.escaped = true
				return
			}

		case *ssa.Store:
			if r.Addr != cur || r.Val == cur {
				w.escaped = true
				return
			}
			storePath := path
			if afterPtrLoad {
				storePath = cloneSteps(path, placeStep{deref: true})
			}
			if len(storePath) == 0 {
				w.escaped = true
				return
			}
			w.record(storePath, true, false, cur, r)

		case *ssa.BinOp:
			if (r.Op == token.EQL || r.Op == token.NEQ) && isNilComparison(r, cur) && len(path) >= 1 {
				w.record(path, false, true, cur, r)
				continue
			}
			w.escaped = true
			return

		case *ssa.MakeClosure:
			fn, ok := r.Fn.(*ssa.Function)
			if !ok {
				w.escaped = true
				return
			}
			matched := false
			for j, bnd := range r.Bindings {
				if bnd == cur {
					matched = true
					if j >= len(fn.FreeVars) {
						w.escaped = true
						return
					}
					w.walk(fn.FreeVars[j], path, depth+1, afterPtrLoad)
				}
			}
			if !matched {
				w.escaped = true
				return
			}

		default:
			w.escaped = true
			return
		}
	}
}

// shareableFieldAddrReadOnly reports whether a *ssa.FieldAddr of a Shareable pointer type
// (such as *sync.WaitGroup or *sync.Mutex) is only used in ways that do not overwrite the field
// itself or leak its address into arbitrary storage.
func shareableFieldAddrReadOnly(fa *ssa.FieldAddr) bool {
	refs := fa.Referrers()
	if refs == nil {
		return false
	}
	for _, r := range *refs {
		switch r := r.(type) {
		case *ssa.DebugRef:
		case *ssa.Call, *ssa.Defer:
		case *ssa.UnOp:
			if r.Op != token.MUL {
				return false
			}
		case *ssa.BinOp:
			if (r.Op != token.EQL && r.Op != token.NEQ) || !isNilComparison(r, fa) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func isNilComparison(b *ssa.BinOp, v ssa.Value) bool {
	if b.X == v {
		c, ok := b.Y.(*ssa.Const)
		return ok && c.IsNil()
	}
	if b.Y == v {
		c, ok := b.X.(*ssa.Const)
		return ok && c.IsNil()
	}
	return false
}

// sliceReadOnlyOrWritten classifies uses of a loaded slice value. It returns (written, ok);
// ok=false means the slice escapes or is used in an unrecognized way.
func sliceReadOnlyOrWritten(sl ssa.Value) (written bool, ok bool) {
	refs := sl.Referrers()
	if refs == nil {
		return true, false
	}
	for _, r := range *refs {
		switch r := r.(type) {
		case *ssa.DebugRef:
		case *ssa.Call:
			if bi, isBI := r.Call.Value.(*ssa.Builtin); isBI && (bi.Name() == "len" || bi.Name() == "cap") {
				continue
			}
			return true, false
		case *ssa.BinOp:
			if (r.Op == token.EQL || r.Op == token.NEQ) && isNilComparison(r, sl) {
				continue
			}
			return true, false
		case *ssa.IndexAddr:
			if r.X != sl {
				return true, false
			}
			irefs := r.Referrers()
			if irefs == nil {
				return true, false
			}
			for _, ir := range *irefs {
				switch ir := ir.(type) {
				case *ssa.DebugRef:
				case *ssa.UnOp:
					if ir.Op != token.MUL {
						return true, false
					}
				case *ssa.Store:
					if ir.Addr != r {
						return true, false
					}
					written = true
				default:
					return true, false
				}
			}
		default:
			return true, false
		}
	}
	return written, true
}

// placesConflict reports whether two place accesses on the same root can race.
func placesConflict(a, b placeAccess) bool {
	if !a.written && !b.written {
		return false
	}
	n := len(a.steps)
	if len(b.steps) < n {
		n = len(b.steps)
	}
	for i := 0; i < n; i++ {
		if a.steps[i] != b.steps[i] {
			if !a.steps[i].deref && !b.steps[i].deref {
				return false
			}
			return true
		}
	}
	if len(a.steps) == len(b.steps) {
		return a.written || b.written
	}
	// One path is a proper prefix of the other.
	prefix, longer := a, b
	if len(b.steps) < len(a.steps) {
		prefix, longer = b, a
	}
	if prefix.written {
		return true
	}
	// prefix is read-only; if longer writes AFTER a pointer dereference past prefix,
	// longer does not mutate the memory read by prefix (e.g. reading Ptr{s1, s2} while writing p.s1.x).
	if longer.written {
		for _, st := range longer.steps[len(prefix.steps):] {
			if st.deref {
				return false
			}
		}
		return true
	}
	return false
}

// placePathsOverlap reports whether two place paths refer to overlapping memory locations
// (neither diverges at a struct field step).
func placePathsOverlap(a, b []placeStep) bool {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			if !a[i].deref && !b[i].deref {
				return false
			}
			return true
		}
	}
	return true
}

// isAllReadOnlyShareableFields reports whether every accessed place in proj is a read-only
// Shareable field (depth >= 1).
func (p freeVarProjection) isAllReadOnlyShareableFields() bool {
	if p.escaped || len(p.places) == 0 {
		return false
	}
	for _, pl := range p.places {
		if len(pl.steps) == 0 || pl.written || !pl.shareable {
			return false
		}
	}
	return true
}

// isFieldProjected reports whether every accessed place in proj is a field path (depth >= 1).
func (p freeVarProjection) isFieldProjected() bool {
	if p.escaped || len(p.places) == 0 {
		return false
	}
	for _, pl := range p.places {
		if len(pl.steps) == 0 {
			return false
		}
	}
	return true
}

// isSyncOrChanType reports whether t is a channel or a synchronization/override Shareable type
// whose pointer/handle field is not mutated by ordinary methods on its enclosing struct.
func isSyncOrChanType(t types.Type) bool {
	t = types.Unalias(t)
	if _, ok := t.Underlying().(*types.Chan); ok {
		return true
	}
	if name := kinds.QualifiedName(t); name != "" {
		switch name {
		case "net.Listener", "context.Context", "context.CancelFunc", "testing.TB":
			return true
		}
	}
	if ptr, ok := t.Underlying().(*types.Pointer); ok {
		switch kinds.QualifiedName(ptr.Elem()) {
		case "sync.Mutex", "sync.RWMutex", "sync.WaitGroup", "sync.Once", "sync.Cond",
			"sync.Map", "sync.Pool",
			"sync/atomic.Bool", "sync/atomic.Int32", "sync/atomic.Int64",
			"sync/atomic.Uint32", "sync/atomic.Uint64", "sync/atomic.Uintptr",
			"sync/atomic.Pointer", "sync/atomic.Value",
			"testing.T", "testing.B", "testing.F",
			"log.Logger", "log/slog.Logger", "regexp.Regexp":
			return true
		}
	}
	return false
}

// canSkipShareableCapture reports whether binding b captured by mc accesses only read-only
// Shareable fields and has no conflicting parent write reachable after mc.
func (g *graph) canSkipShareableCapture(mc *ssa.MakeClosure, b ssa.Value, proj freeVarProjection) bool {
	if !proj.isAllReadOnlyShareableFields() {
		return false
	}
	allSyncOrChan := true
	for _, pl := range proj.places {
		if pl.leafVal == nil || !isSyncOrChanType(pl.leafVal.Type()) {
			allSyncOrChan = false
			break
		}
	}
	// parentMayWriteProjected sees only this function's writes. Memory this function did not
	// allocate (reached through a parameter, a global, a call result, or a phi of them) can also be
	// written by its caller or another goroutine, so only channel and synchronization fields are
	// skipped there.
	if !allSyncOrChan && (captureMayReachForeignMemory(b) || proj.reachesPastHeldPointer()) {
		return false
	}
	alloc, isAlloc := b.(*ssa.Alloc)
	after := ssautil.ReachableAfter(mc)
	reachable := func(ins ssa.Instruction) bool {
		if isAlloc {
			return reachableWithoutKill(mc, ins, alloc)
		}
		return after(ins)
	}
	return !g.parentMayWriteProjected(b, proj.places, allSyncOrChan, reachable)
}

// captureMayReachForeignMemory reports whether the memory a closure reaches through binding b may
// not have been allocated by the enclosing function. A binding that is not a cell is such a value
// itself. A cell (go/ssa spills every captured variable, parameters included, to an *ssa.Alloc)
// whose value may hold a pointer (a pointer itself, or a struct, array, slice, map, interface, chan
// or func value that carries one, such as a by-value struct parameter with a pointer field) reaches
// foreign memory unless every value stored into it is an *ssa.Alloc made in the cell's own block;
// a cell whose value holds no pointer is the closure's own copy.
func captureMayReachForeignMemory(b ssa.Value) bool {
	alloc, ok := b.(*ssa.Alloc)
	if !ok {
		return true
	}
	ptr, ok := alloc.Type().Underlying().(*types.Pointer)
	if !ok {
		return true
	}
	if !typeMayHoldPointer(ptr.Elem(), nil) {
		return false
	}
	refs := alloc.Referrers()
	if refs == nil {
		return true
	}
	for _, r := range *refs {
		if s, ok := r.(*ssa.Store); ok && s.Addr == alloc {
			// An Alloc in another block may be shared: one made before a loop is reached
			// from the cell of every iteration.
			if a, fresh := s.Val.(*ssa.Alloc); !fresh || a.Block() != alloc.Block() {
				return true
			}
		}
	}
	return false
}

// reachesPastHeldPointer reports whether some place is reached through more than the pointer the
// capture cell holds directly: a dereference after the first step (a pointer loaded out of the
// cell's value or out of what it points to, as in s.q.n or w.q.n), or a slice, whose backing array
// is shared with whoever made it. captureMayReachForeignMemory vouches only for the cell's own
// value and the pointer stored in it; anything past that may be memory the caller or another
// goroutine writes, however the cell was filled.
func (p freeVarProjection) reachesPastHeldPointer() bool {
	for _, pl := range p.places {
		for i, st := range pl.steps {
			if st.deref && i > 0 {
				return true
			}
		}
		if pl.leafVal != nil {
			if _, isSlice := pl.leafVal.Type().Underlying().(*types.Slice); isSlice {
				return true
			}
		}
	}
	return false
}

// typeMayHoldPointer reports whether a value of type t can carry a reference to memory outside
// itself. Strings are immutable and count as none.
func typeMayHoldPointer(t types.Type, seen map[types.Type]bool) bool {
	switch u := t.Underlying().(type) {
	case *types.Basic:
		return u.Kind() == types.UnsafePointer
	case *types.Array:
		return typeMayHoldPointer(u.Elem(), seen)
	case *types.Struct:
		if seen[t] {
			return false
		}
		if seen == nil {
			seen = map[types.Type]bool{}
		}
		seen[t] = true
		for i := 0; i < u.NumFields(); i++ {
			if typeMayHoldPointer(u.Field(i).Type(), seen) {
				return true
			}
		}
		return false
	default:
		// Pointers, slices, maps, channels, functions, interfaces and type parameters.
		return true
	}
}

// parentMayWriteProjected checks whether any referrer of b in g.fn reachable after mc may write
// to a place overlapping places.
func (g *graph) parentMayWriteProjected(b ssa.Value, places []placeAccess, allSyncOrChan bool, reachable func(ssa.Instruction) bool) bool {
	steps := 0
	var walk func(cur ssa.Value, path []placeStep, depth int, afterPtrLoad bool) bool
	walk = func(cur ssa.Value, path []placeStep, depth int, afterPtrLoad bool) bool {
		if depth > closurePlaceMaxDepth {
			return true
		}
		refs := cur.Referrers()
		if refs == nil {
			return true
		}
		for _, r := range *refs {
			if _, dbg := r.(*ssa.DebugRef); dbg {
				continue
			}
			steps++
			if steps > closurePlaceStepLimit {
				return true
			}
			switch r := r.(type) {
			case *ssa.FieldAddr:
				if r.X != cur {
					continue
				}
				nextPath := path
				if afterPtrLoad {
					nextPath = cloneSteps(path, placeStep{deref: true}, placeStep{field: r.Field})
				} else {
					nextPath = cloneSteps(path, placeStep{field: r.Field})
				}
				if walk(r, nextPath, depth+1, false) {
					return true
				}
			case *ssa.Store:
				if r.Val == cur && !allSyncOrChan {
					if a, isAlloc := r.Addr.(*ssa.Alloc); !isAlloc || a.Heap {
						return true
					}
				}
				if r.Addr == cur && reachable(r) {
					storePath := path
					if afterPtrLoad {
						storePath = cloneSteps(path, placeStep{deref: true})
					}
					wAcc := placeAccess{steps: storePath, written: true}
					for _, pl := range places {
						if placesConflict(pl, wAcc) {
							return true
						}
					}
				}
			case *ssa.Send:
				if r.X == cur && !allSyncOrChan {
					return true
				}
			case *ssa.UnOp:
				if r.Op == token.MUL && r.X == cur {
					if _, isPtr := r.Type().Underlying().(*types.Pointer); isPtr {
						loadPath := path
						if afterPtrLoad {
							loadPath = cloneSteps(path, placeStep{deref: true})
						}
						if walk(r, loadPath, depth+1, true) {
							return true
						}
					}
				}
			case *ssa.MakeClosure:
				// Another closure capturing b: check if it writes an overlapping place.
				if !reachable(r) {
					continue
				}
				fn, ok := r.Fn.(*ssa.Function)
				if !ok {
					return true
				}
				for j, bnd := range r.Bindings {
					if bnd != cur {
						continue
					}
					if j >= len(fn.FreeVars) {
						return true
					}
					other := extractFreeVarPlaces(g.st.cls, fn.FreeVars[j])
					if other.escaped {
						if !allSyncOrChan {
							return true
						}
						continue
					}
					for _, opl := range other.places {
						for _, pl := range places {
							if placesConflict(pl, opl) || (!allSyncOrChan && placePathsOverlap(pl.steps, opl.steps)) {
								return true
							}
						}
					}
				}
			case ssa.CallInstruction:
				if !reachable(r) {
					continue
				}
				// If cur is passed directly to a call on a non-sync/non-chan scalar field
				// (like p.x int), conservatively treat an unknown or writing callee as conflicting.
				if len(path) == 0 {
					if !allSyncOrChan {
						cc := r.Common()
						callee := cc.StaticCallee()
						if callee == nil {
							return true
						}
						sum := g.st.summary(callee)
						for i, a := range cc.Args {
							if a == cur && sum.writes(i) {
								return true
							}
						}
					}
				} else {
					// Passing an accessed field or loaded field pointer to a call may write through it
					// unless the field itself is a sync/chan Shareable type.
					if !isSyncOrChanType(cur.Type()) {
						return true
					}
				}
			case *ssa.BinOp:
				if (r.Op == token.EQL || r.Op == token.NEQ) && isNilComparison(r, cur) {
					continue
				}
				if len(path) > 0 || afterPtrLoad {
					return true
				}
			default:
				if len(path) > 0 || afterPtrLoad {
					return true
				}
			}
		}
		return false
	}
	return walk(b, nil, 0, false)
}

// parentCellUses holds the classified uses of a local cell group for generalized finalCells.
type parentCellUses struct {
	captures     []cellCapture
	accesses     []placeAccess
	fieldStores  map[int][]ssa.Value // field index -> values stored into that field (for alias checks)
	wholeStores  []*ssa.Store
	pointeeAlloc map[int]*ssa.Alloc // field index -> exclusive fresh Alloc stored there (if any)
}

type cellCapture struct {
	mc      *ssa.MakeClosure
	binding ssa.Value
	fv      *ssa.FreeVar
	proj    freeVarProjection
}

// collectParentCellUses walks all referrers of a local struct/pointer cell group (comp) to classify
// every parent access into placeAccesses and every closure capture into cellCaptures.
// Returns (uses, ok); ok=false means the cell address escapes or cannot be analyzed safely.
func collectParentCellUses(cls *kinds.Classifier, comp []ssa.Value, inComp map[ssa.Value]bool) (parentCellUses, bool) {
	u := parentCellUses{
		fieldStores:  map[int][]ssa.Value{},
		pointeeAlloc: map[int]*ssa.Alloc{},
	}
	steps := 0
	var walk func(cur ssa.Value, path []placeStep, depth int, afterPtrLoad bool, isRoot bool) bool
	walk = func(cur ssa.Value, path []placeStep, depth int, afterPtrLoad bool, isRoot bool) bool {
		if depth > closurePlaceMaxDepth {
			return false
		}
		refs := cur.Referrers()
		if refs == nil {
			return false
		}
		for _, r := range *refs {
			if _, dbg := r.(*ssa.DebugRef); dbg {
				continue
			}
			steps++
			if steps > closurePlaceStepLimit {
				return false
			}
			switch r := r.(type) {
			case *ssa.Phi:
				if !isRoot || !inComp[r] {
					return false
				}
			case *ssa.MakeClosure:
				if !isRoot {
					return false
				}
				fn, ok := r.Fn.(*ssa.Function)
				if !ok {
					return false
				}
				for j, bnd := range r.Bindings {
					if bnd == cur {
						if j >= len(fn.FreeVars) {
							return false
						}
						fv := fn.FreeVars[j]
						proj := extractFreeVarPlaces(cls, fv)
						if proj.escaped {
							return false
						}
						u.captures = append(u.captures, cellCapture{
							mc:      r,
							binding: cur,
							fv:      fv,
							proj:    proj,
						})
					}
				}
			case *ssa.FieldAddr:
				if r.X != cur {
					return false
				}
				nextPath := path
				if afterPtrLoad {
					nextPath = cloneSteps(path, placeStep{deref: true}, placeStep{field: r.Field})
				} else {
					nextPath = cloneSteps(path, placeStep{field: r.Field})
				}
				if cls.Shareable(r.Type()) && shareableFieldAddrReadOnly(r) {
					u.accesses = append(u.accesses, placeAccess{
						steps:     nextPath,
						written:   false,
						shareable: true,
						leafVal:   r,
						anchor:    r,
					})
					continue
				}
				if !walk(r, nextPath, depth+1, false, false) {
					return false
				}
			case *ssa.Field:
				if r.X != cur {
					return false
				}
				nextPath := cloneSteps(path, placeStep{field: r.Field})
				if cls.Shareable(r.Type()) {
					u.accesses = append(u.accesses, placeAccess{
						steps:     nextPath,
						written:   false,
						shareable: true,
						leafVal:   r,
						anchor:    r,
					})
					continue
				}
				if !walk(r, nextPath, depth+1, false, false) {
					return false
				}
			case *ssa.UnOp:
				if r.Op != token.MUL || r.X != cur {
					return false
				}
				loadPath := path
				if afterPtrLoad {
					loadPath = cloneSteps(path, placeStep{deref: true})
				}
				if cls.Shareable(r.Type()) {
					u.accesses = append(u.accesses, placeAccess{
						steps:     loadPath,
						written:   false,
						shareable: true,
						leafVal:   r,
						anchor:    r,
					})
					continue
				}
				switch r.Type().Underlying().(type) {
				case *types.Pointer:
					// Loading a pointer reads the pointer field itself even if the result is only
					// used for an address expression like `_ = &a.p.x` (TestRaceAddrExpr).
					u.accesses = append(u.accesses, placeAccess{
						steps:     cloneSteps(loadPath),
						written:   false,
						shareable: false,
						leafVal:   r,
						anchor:    r,
					})
					if !walk(r, loadPath, depth+1, true, false) {
						return false
					}
				case *types.Slice:
					if len(loadPath) == 0 {
						return false
					}
					written, ok := sliceReadOnlyOrWritten(r)
					if !ok {
						return false
					}
					u.accesses = append(u.accesses, placeAccess{
						steps:     loadPath,
						written:   written,
						shareable: false,
						leafVal:   r,
						anchor:    r,
					})
				case *types.Struct:
					// If the struct load has no non-DebugRef uses (e.g. `_ = p` in TestNoRaceCompPtr2),
					// record it as a read of loadPath (before any deref).
					if hasOnlyDebugRefs(r) {
						u.accesses = append(u.accesses, placeAccess{
							steps:     loadPath,
							written:   false,
							shareable: false,
							leafVal:   r,
							anchor:    r,
						})
						continue
					}
					if !walk(r, loadPath, depth+1, false, false) {
						return false
					}
				default:
					return false
				}
			case *ssa.Store:
				if r.Addr != cur || r.Val == cur {
					return false
				}
				storePath := path
				if afterPtrLoad {
					storePath = cloneSteps(path, placeStep{deref: true})
				}
				u.accesses = append(u.accesses, placeAccess{
					steps:     storePath,
					written:   true,
					shareable: false,
					leafVal:   cur,
					anchor:    r,
				})
				if len(storePath) == 0 {
					u.wholeStores = append(u.wholeStores, r)
				} else if len(storePath) == 1 && !storePath[0].deref {
					u.fieldStores[storePath[0].field] = append(u.fieldStores[storePath[0].field], r.Val)
				}
			case *ssa.BinOp:
				if (r.Op == token.EQL || r.Op == token.NEQ) && isNilComparison(r, cur) && len(path) >= 1 {
					u.accesses = append(u.accesses, placeAccess{
						steps:     cloneSteps(path),
						written:   false,
						shareable: true,
						leafVal:   cur,
						anchor:    r,
					})
					continue
				}
				return false
			default:
				return false
			}
		}
		return true
	}
	for _, v := range comp {
		if !walk(v, nil, 0, false, true) {
			return u, false
		}
	}
	return u, true
}

func hasOnlyDebugRefs(v ssa.Value) bool {
	refs := v.Referrers()
	if refs == nil {
		return false
	}
	for _, r := range *refs {
		if _, dbg := r.(*ssa.DebugRef); !dbg {
			return false
		}
	}
	return true
}

// storedValueKeepsOwnership reports whether storing v (by storeIns) into a field of memory the
// function owns keeps everything reachable from that memory the function's own. A value that can
// carry no pointer, or is a channel or synchronization handle (shared by design, see
// isSyncOrChanType), always does; a constant (nil) or a static function carries no memory; any
// other value must itself be exclusive and fresh, or the field would let a goroutine reach memory
// a parameter, a package variable, a call result or an allocation outside the cell also reaches.
func storedValueKeepsOwnership(v ssa.Value, storeIns ssa.Instruction, mc *ssa.MakeClosure, depth int) bool {
	if !typeMayHoldPointer(v.Type(), nil) || isSyncOrChanType(v.Type()) {
		return true
	}
	switch v.(type) {
	case *ssa.Const, *ssa.Function:
		return true
	}
	_, ok := exclusiveFreshFieldValueAt(v, storeIns, mc, depth+1)
	return ok
}

// exclusiveFreshFieldValue reports whether v is a freshly allocated pointer (*ssa.Alloc) or slice
// (*ssa.MakeSlice or *ssa.Slice of a fresh *ssa.Alloc) whose only non-init, non-debug use is being
// stored into one struct field, so it cannot alias any other field or outer variable. A fresh
// struct's own field-initialising stores must keep it the function's own memory
// (storedValueKeepsOwnership): &wrapper{q: p} is fresh, but w.q.n is p's memory.
func exclusiveFreshFieldValue(v ssa.Value, storeIns ssa.Instruction, mc *ssa.MakeClosure) (*ssa.Alloc, bool) {
	return exclusiveFreshFieldValueAt(v, storeIns, mc, 0)
}

func exclusiveFreshFieldValueAt(v ssa.Value, storeIns ssa.Instruction, mc *ssa.MakeClosure, depth int) (*ssa.Alloc, bool) {
	if depth > closurePlaceMaxDepth {
		return nil, false
	}
	switch x := v.(type) {
	case *ssa.MakeSlice:
		refs := x.Referrers()
		if refs == nil {
			return nil, false
		}
		for _, r := range *refs {
			if _, dbg := r.(*ssa.DebugRef); dbg {
				continue
			}
			if r != storeIns {
				return nil, false
			}
		}
		return nil, true
	case *ssa.Slice:
		// Constant-size make([]T, N) lowers to new([N]T) followed by slice[:].
		refs := x.Referrers()
		if refs == nil {
			return nil, false
		}
		for _, r := range *refs {
			if _, dbg := r.(*ssa.DebugRef); dbg {
				continue
			}
			if r != storeIns {
				return nil, false
			}
		}
		arrAlloc, ok := x.X.(*ssa.Alloc)
		if !ok {
			return nil, false
		}
		arefs := arrAlloc.Referrers()
		if arefs == nil {
			return nil, false
		}
		for _, r := range *arefs {
			if _, dbg := r.(*ssa.DebugRef); dbg {
				continue
			}
			if r != x {
				return nil, false
			}
		}
		return arrAlloc, true
	case *ssa.Alloc:
		refs := x.Referrers()
		if refs == nil {
			return nil, false
		}
		for _, r := range *refs {
			if _, dbg := r.(*ssa.DebugRef); dbg {
				continue
			}
			if r == storeIns {
				continue
			}
			// Allow pre-capture field initialization stores on a freshly allocated struct literal.
			fa, ok := r.(*ssa.FieldAddr)
			if !ok || fa.X != x {
				return nil, false
			}
			farefs := fa.Referrers()
			if farefs == nil {
				return nil, false
			}
			for _, fr := range *farefs {
				if _, dbg := fr.(*ssa.DebugRef); dbg {
					continue
				}
				st, ok := fr.(*ssa.Store)
				if !ok || st.Addr != fa {
					return nil, false
				}
				if mc != nil && reachableWithoutKill(mc, st, x) {
					return nil, false
				}
				if !storedValueKeepsOwnership(st.Val, st, mc, depth) {
					return nil, false
				}
			}
		}
		return x, true
	}
	return nil, false
}

// exclusiveFreshStructStore verifies that a whole-struct store (*s = *complit) copies from a
// freshly allocated composite literal whose every non-Shareable field holds an exclusive fresh
// value, recording any pointee *ssa.Alloc per field index in pointeeAllocs.
func exclusiveFreshStructStore(cls *kinds.Classifier, ws *ssa.Store, stType *types.Struct, mc *ssa.MakeClosure, pointeeAllocs map[int]*ssa.Alloc) bool {
	load, ok := ws.Val.(*ssa.UnOp)
	if !ok || load.Op != token.MUL {
		return false
	}
	// Verify the loaded struct value is only stored into ws.
	if lrefs := load.Referrers(); lrefs != nil {
		for _, r := range *lrefs {
			if _, dbg := r.(*ssa.DebugRef); dbg {
				continue
			}
			if r != ws {
				return false
			}
		}
	}
	complit, ok := load.X.(*ssa.Alloc)
	if !ok {
		return false
	}
	crefs := complit.Referrers()
	if crefs == nil {
		return false
	}
	for _, r := range *crefs {
		if _, dbg := r.(*ssa.DebugRef); dbg {
			continue
		}
		if r == load {
			continue
		}
		fa, ok := r.(*ssa.FieldAddr)
		if !ok || fa.X != complit {
			return false
		}
		fIdx := fa.Field
		isShareable := fIdx >= 0 && fIdx < stType.NumFields() && cls.Shareable(stType.Field(fIdx).Type())
		farefs := fa.Referrers()
		if farefs == nil {
			return false
		}
		for _, fr := range *farefs {
			if _, dbg := fr.(*ssa.DebugRef); dbg {
				continue
			}
			fst, ok := fr.(*ssa.Store)
			if !ok || fst.Addr != fa {
				return false
			}
			if mc != nil && reachableWithoutKill(mc, fst, complit) {
				return false
			}
			if !isShareable {
				pa, ok := exclusiveFreshFieldValue(fst.Val, fst, mc)
				if !ok {
					return false
				}
				if pa != nil {
					pointeeAllocs[fIdx] = pa
				}
			}
		}
	}
	return true
}

// disjointProjectedInstrs returns parent instructions that only access field paths on a local
// struct binding of mc that are provably disjoint from all places mc accesses on that binding.
func (g *graph) disjointProjectedInstrs(mc *ssa.MakeClosure) map[ssa.Instruction]bool {
	projs := g.closureProj[mc]
	if len(projs) == 0 {
		return nil
	}
	var out map[ssa.Instruction]bool
	for j, proj := range projs {
		if j >= len(mc.Bindings) {
			continue
		}
		b := mc.Bindings[j]
		alloc, ok := b.(*ssa.Alloc)
		if !ok || !alloc.Heap {
			continue
		}
		ptr, ok := alloc.Type().Underlying().(*types.Pointer)
		if !ok {
			continue
		}
		if _, isStruct := ptr.Elem().Underlying().(*types.Struct); !isStruct {
			continue
		}
		if !g.st.cls.Shareable(ptr.Elem()) {
			// For non-Shareable structs, only project if finalCells would have verified exclusivity;
			// skip here to avoid missing cross-field aliasing.
			continue
		}
		// Walk direct FieldAddr referrers of alloc and collect subtrees whose every leaf access
		// is disjoint from proj.places.
		refs := alloc.Referrers()
		if refs == nil {
			continue
		}
		for _, r := range *refs {
			fa, ok := r.(*ssa.FieldAddr)
			if !ok || fa.X != alloc {
				continue
			}
			var instrs []ssa.Instruction
			if subtreeDisjoint(g.st.cls, fa, []placeStep{{field: fa.Field}}, proj.places, &instrs) {
				if out == nil {
					out = map[ssa.Instruction]bool{}
				}
				out[fa] = true
				for _, ins := range instrs {
					out[ins] = true
				}
			}
		}
	}
	return out
}

func subtreeDisjoint(cls *kinds.Classifier, root ssa.Value, basePath []placeStep, closurePlaces []placeAccess, instrs *[]ssa.Instruction) bool {
	steps := 0
	var walk func(cur ssa.Value, path []placeStep, depth int) bool
	walk = func(cur ssa.Value, path []placeStep, depth int) bool {
		if depth > closurePlaceMaxDepth {
			return false
		}
		refs := cur.Referrers()
		if refs == nil {
			return false
		}
		for _, r := range *refs {
			if _, dbg := r.(*ssa.DebugRef); dbg {
				continue
			}
			steps++
			if steps > closurePlaceStepLimit {
				return false
			}
			switch r := r.(type) {
			case *ssa.FieldAddr:
				if r.X != cur {
					return false
				}
				*instrs = append(*instrs, r)
				if !walk(r, cloneSteps(path, placeStep{field: r.Field}), depth+1) {
					return false
				}
			case *ssa.Store:
				if r.Addr != cur || r.Val == cur {
					return false
				}
				acc := placeAccess{steps: path, written: true}
				for _, cp := range closurePlaces {
					if placesConflict(cp, acc) {
						return false
					}
				}
				*instrs = append(*instrs, r)
			case *ssa.UnOp:
				if r.Op != token.MUL || r.X != cur || !cls.Shareable(r.Type()) {
					return false
				}
				acc := placeAccess{steps: path, written: false}
				for _, cp := range closurePlaces {
					if placesConflict(cp, acc) {
						return false
					}
				}
				*instrs = append(*instrs, r)
			default:
				return false
			}
		}
		return true
	}
	return walk(root, basePath, 1)
}
