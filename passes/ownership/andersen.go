package ownership

import (
	"go/types"
	"math/bits"

	"github.com/bharathvbcr/gosree/internal/ssautil"
	"golang.org/x/tools/go/ssa"
)

// Field-sensitive Andersen inclusion points-to solver with sparse bitsets,
// differential (delta) worklist propagation, online Tarjan SCC cycle collapsing,
// and a conservative per-function budget fallback to Steensgaard unification.

const (
	// fieldElem is the collapsed abstract field index for dynamic slice/array indexing.
	fieldElem = -1
	// maxFieldDepth caps recursive field partitioning to guarantee termination on recursive types.
	maxFieldDepth = 8
	// maxDerefDepth caps lazy dereference expansion for pre-populated/external locations.
	maxDerefDepth = 8
	// sccCheckInterval triggers periodic online Tarjan SCC collapsing during solving.
	sccCheckInterval = 512
)

// Per-function Andersen solver budgets. Configurable as vars so tests can lower them
// to verify conservative Steensgaard fallback behavior.
var (
	maxAndersenNodes = 4096
	maxAndersenSteps = 50000
)

// bitsetChunk holds 64 bits starting at base*64.
type bitsetChunk struct {
	base uint32
	bits uint64
}

// sparseBitset is a compact sorted-chunk sparse bitset of node IDs.
type sparseBitset struct {
	chunks []bitsetChunk
}

func (b *sparseBitset) isEmpty() bool {
	return len(b.chunks) == 0
}

func (b *sparseBitset) count() int {
	n := 0
	for _, c := range b.chunks {
		n += bits.OnesCount64(c.bits)
	}
	return n
}

func (b *sparseBitset) has(id uint32) bool {
	base := id >> 6
	mask := uint64(1) << (id & 63)
	n := len(b.chunks)
	if n <= 8 {
		for i := 0; i < n; i++ {
			if b.chunks[i].base == base {
				return (b.chunks[i].bits & mask) != 0
			}
			if b.chunks[i].base > base {
				return false
			}
		}
		return false
	}
	lo, hi := 0, n
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if b.chunks[mid].base < base {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo < n && b.chunks[lo].base == base && (b.chunks[lo].bits&mask) != 0
}

func (b *sparseBitset) add(id uint32) bool {
	base := id >> 6
	mask := uint64(1) << (id & 63)
	n := len(b.chunks)
	idx := n
	if n <= 8 {
		for i := 0; i < n; i++ {
			if b.chunks[i].base == base {
				if (b.chunks[i].bits & mask) != 0 {
					return false
				}
				b.chunks[i].bits |= mask
				return true
			}
			if b.chunks[i].base > base {
				idx = i
				break
			}
		}
	} else {
		lo, hi := 0, n
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			if b.chunks[mid].base < base {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		if lo < n && b.chunks[lo].base == base {
			if (b.chunks[lo].bits & mask) != 0 {
				return false
			}
			b.chunks[lo].bits |= mask
			return true
		}
		idx = lo
	}
	b.chunks = append(b.chunks, bitsetChunk{})
	copy(b.chunks[idx+1:], b.chunks[idx:])
	b.chunks[idx] = bitsetChunk{base: base, bits: mask}
	return true
}

func (b *sparseBitset) unionWith(other *sparseBitset) bool {
	if len(other.chunks) == 0 {
		return false
	}
	if len(b.chunks) == 0 {
		b.chunks = make([]bitsetChunk, len(other.chunks))
		copy(b.chunks, other.chunks)
		return true
	}
	changed := false
	i, j := 0, 0
	na, nb := len(b.chunks), len(other.chunks)
	for i < na && j < nb {
		ca, cb := b.chunks[i], other.chunks[j]
		if ca.base == cb.base {
			if (ca.bits | cb.bits) != ca.bits {
				b.chunks[i].bits = ca.bits | cb.bits
				changed = true
			}
			i++
			j++
		} else if ca.base < cb.base {
			i++
		} else {
			changed = true
			break
		}
	}
	if j >= nb {
		return changed
	}
	out := make([]bitsetChunk, 0, na+nb)
	i, j = 0, 0
	for i < na && j < nb {
		ca, cb := b.chunks[i], other.chunks[j]
		if ca.base == cb.base {
			merged := ca.bits | cb.bits
			if merged != ca.bits {
				changed = true
			}
			out = append(out, bitsetChunk{base: ca.base, bits: merged})
			i++
			j++
		} else if ca.base < cb.base {
			out = append(out, ca)
			i++
		} else {
			out = append(out, cb)
			changed = true
			j++
		}
	}
	for i < na {
		out = append(out, b.chunks[i])
		i++
	}
	for j < nb {
		out = append(out, other.chunks[j])
		changed = true
		j++
	}
	b.chunks = out
	return changed
}

// diffInto computes (b \ prev) into dst (reusing dst's backing slice) and updates prev |= b.
// Returns true if dst is non-empty.
func (b *sparseBitset) diffAndUpdate(prev, dst *sparseBitset) bool {
	dst.chunks = dst.chunks[:0]
	if len(b.chunks) == 0 {
		return false
	}
	if len(prev.chunks) == 0 {
		dst.chunks = append(dst.chunks, b.chunks...)
		prev.chunks = make([]bitsetChunk, len(b.chunks))
		copy(prev.chunks, b.chunks)
		return true
	}
	i, j := 0, 0
	na, nb := len(b.chunks), len(prev.chunks)
	needInsert := false
	for i < na && j < nb {
		ca, cb := b.chunks[i], prev.chunks[j]
		if ca.base == cb.base {
			diff := ca.bits &^ cb.bits
			if diff != 0 {
				dst.chunks = append(dst.chunks, bitsetChunk{base: ca.base, bits: diff})
				prev.chunks[j].bits = cb.bits | ca.bits
			}
			i++
			j++
		} else if ca.base < cb.base {
			dst.chunks = append(dst.chunks, ca)
			needInsert = true
			i++
		} else {
			j++
		}
	}
	for i < na {
		dst.chunks = append(dst.chunks, b.chunks[i])
		needInsert = true
		i++
	}
	if needInsert {
		prev.unionWith(b)
	}
	return len(dst.chunks) > 0
}

func (b *sparseBitset) intersects(other *sparseBitset) bool {
	i, j := 0, 0
	na, nb := len(b.chunks), len(other.chunks)
	for i < na && j < nb {
		ca, cb := b.chunks[i], other.chunks[j]
		if ca.base == cb.base {
			if (ca.bits & cb.bits) != 0 {
				return true
			}
			i++
			j++
		} else if ca.base < cb.base {
			i++
		} else {
			j++
		}
	}
	return false
}

func (b *sparseBitset) equal(other *sparseBitset) bool {
	if len(b.chunks) != len(other.chunks) {
		return false
	}
	for i := range b.chunks {
		if b.chunks[i] != other.chunks[i] {
			return false
		}
	}
	return true
}

func (b *sparseBitset) forEach(fn func(id uint32)) {
	for _, c := range b.chunks {
		base := c.base << 6
		w := c.bits
		for w != 0 {
			tz := uint32(bits.TrailingZeros64(w))
			fn(base + tz)
			w &= w - 1
		}
	}
}

// fieldSlot stores one accessed field/element sub-location on a node without map overhead.
type fieldSlot struct {
	idx  int
	node *node
}

// fieldEdge represents a field/element projection constraint from a base node:
//   - isVal == false (FieldAddr, IndexAddr, or Field returning a struct/array value):
//     for each o in pts(base), pts(dst) >= { fieldLoc(o, fieldIdx) }
//   - isVal == true (Field, Index returning a non-aggregate value):
//     for each o in pts(base), pts(dst) >= pts(fieldLoc(o, fieldIdx))
type fieldEdge struct {
	fieldIdx int
	dst      uint32
	isVal    bool
}

// structCopyEdge represents a whole-struct or whole-array value load/store:
//   - isStore == false (v = *p where v has struct/array type t):
//     for each o in pts(p), copy fields of o into fields of v
//   - isStore == true (*p = v where v has struct/array type t):
//     for each o in pts(p) and s in pts(v), copy fields of s into fields of o
type structCopyEdge struct {
	other   uint32
	typ     types.Type
	isStore bool
}

// solverConstraints holds ephemeral per-node Andersen constraints during buildGraph+solve.
// Dropped as soon as solve() finishes so cached *graph instances stay small in memory.
type solverConstraints struct {
	copyEdges       []sparseBitset
	loadEdges       map[uint32][]uint32
	storeEdges      map[uint32][]uint32
	fieldEdges      map[uint32][]fieldEdge
	structCopies    map[uint32][]structCopyEdge
	structStoreSrcs map[uint32][]structCopyEdge
	collapseNodes   map[uint32]bool
	rawEvents       map[uint32][]event
	derefEvents     map[uint32][]event
	hasEdges        bool
	hasCopy         bool
	copyDirty       bool
}

func (g *graph) ensureSolver() *solverConstraints {
	if g.cs == nil {
		g.cs = &solverConstraints{}
	}
	return g.cs
}

func (cs *solverConstraints) ensureCopyCap(id uint32) {
	if int(id) >= len(cs.copyEdges) {
		newLen := int(id) + 1
		if newLen < len(cs.copyEdges)*2 {
			newLen = len(cs.copyEdges) * 2
		}
		if newLen < 16 {
			newLen = 16
		}
		grown := make([]sparseBitset, newLen)
		copy(grown, cs.copyEdges)
		cs.copyEdges = grown
	}
}

func (cs *solverConstraints) addCopyEdge(src, dst uint32) bool {
	cs.ensureCopyCap(src)
	cs.hasEdges = true
	cs.hasCopy = true
	if cs.copyEdges[src].add(dst) {
		cs.copyDirty = true
		return true
	}
	return false
}

func (cs *solverConstraints) copyEdgeOf(id uint32) *sparseBitset {
	if int(id) < len(cs.copyEdges) {
		return &cs.copyEdges[id]
	}
	return nil
}

// isAggregateType reports whether t's underlying type is a struct or array.
func isAggregateType(t types.Type) bool {
	if t == nil {
		return false
	}
	switch t.Underlying().(type) {
	case *types.Struct, *types.Array:
		return true
	}
	return false
}

// newObj allocates a fresh abstract memory location node.
func (g *graph) newObj(prepopulated bool) *node {
	o := g.newNode()
	o.prepopulated = prepopulated
	o.isObj = true
	return o
}

// isUnsafePointerType reports whether t's underlying type is unsafe.Pointer.
func isUnsafePointerType(t types.Type) bool {
	if t == nil {
		return false
	}
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Kind() == types.UnsafePointer
}

// addFieldCollapse marks all abstract locations pointed to by n as field-collapsed
// (used for unsafe.Pointer type-punning conversions that reinterpret memory layouts).
func (g *graph) addFieldCollapse(n *node) {
	if n == nil || g.fallback {
		return
	}
	n = n.find()
	cs := g.ensureSolver()
	if cs.collapseNodes == nil {
		cs.collapseNodes = map[uint32]bool{}
	}
	cs.collapseNodes[n.id] = true
	cs.hasEdges = true
}

// fieldLoc returns the abstract sub-location for field fieldIdx (or fieldElem for dynamic indexing)
// of base location o. Capped at maxFieldDepth to guarantee termination on recursive types.
func (g *graph) fieldLoc(o *node, fieldIdx int) *node {
	o = o.find()
	if g.fallback || o.fieldCollapsed {
		return o
	}
	if o.fieldDepth >= maxFieldDepth {
		return o
	}
	for i := range o.fields {
		if o.fields[i].idx == fieldIdx {
			return o.fields[i].node.find()
		}
	}
	f := g.newObj(o.prepopulated)
	f.fieldParent = o
	f.fieldDepth = o.fieldDepth + 1
	o.fields = append(o.fields, fieldSlot{idx: fieldIdx, node: f})
	return f
}

// derefLoc lazily creates or returns the abstract pointee location of a pre-populated location o.
func (g *graph) derefLoc(o *node) *node {
	o = o.find()
	if g.fallback {
		return g.steensgaardPointee(o)
	}
	if o.deref != nil {
		return o.deref.find()
	}
	if o.derefDepth >= maxDerefDepth {
		return o
	}
	d := g.newObj(o.prepopulated)
	d.derefParent = o
	d.derefDepth = o.derefDepth + 1
	o.deref = d
	o.pts.add(d.id)
	return d
}

// addCopy adds the directional inclusion constraint pts(dst) >= pts(src).
func (g *graph) addCopy(src, dst *node) {
	if src == nil || dst == nil {
		return
	}
	src, dst = src.find(), dst.find()
	if src == dst {
		return
	}
	if g.fallback {
		g.unionSteensgaard(src, dst)
		return
	}
	g.ensureSolver().addCopyEdge(src.id, dst.id)
}

// addLoad adds the load constraint dst >= *ptr.
func (g *graph) addLoad(ptr, dst *node) {
	if ptr == nil || dst == nil {
		return
	}
	ptr, dst = ptr.find(), dst.find()
	if g.fallback {
		g.unionSteensgaard(dst, g.steensgaardPointee(ptr))
		return
	}
	cs := g.ensureSolver()
	if cs.loadEdges == nil {
		cs.loadEdges = map[uint32][]uint32{}
	}
	cs.loadEdges[ptr.id] = append(cs.loadEdges[ptr.id], dst.id)
	cs.hasEdges = true
}

// addStore adds the store constraint *ptr >= src.
func (g *graph) addStore(ptr, src *node) {
	if ptr == nil || src == nil {
		return
	}
	ptr, src = ptr.find(), src.find()
	if g.fallback {
		g.unionSteensgaard(g.steensgaardPointee(ptr), src)
		return
	}
	cs := g.ensureSolver()
	if cs.storeEdges == nil {
		cs.storeEdges = map[uint32][]uint32{}
	}
	cs.storeEdges[ptr.id] = append(cs.storeEdges[ptr.id], src.id)
	cs.hasEdges = true
}

// addFieldAddr adds the field-address projection constraint dst >= &base.fieldIdx.
func (g *graph) addFieldAddr(base *node, fieldIdx int, dst *node) {
	if base == nil || dst == nil {
		return
	}
	base, dst = base.find(), dst.find()
	if g.fallback {
		g.unionSteensgaard(base, dst)
		return
	}
	cs := g.ensureSolver()
	if cs.fieldEdges == nil {
		cs.fieldEdges = map[uint32][]fieldEdge{}
	}
	cs.fieldEdges[base.id] = append(cs.fieldEdges[base.id], fieldEdge{fieldIdx: fieldIdx, dst: dst.id, isVal: false})
	cs.hasEdges = true
}

// addFieldVal adds the value field extraction constraint dst >= base.fieldIdx.
func (g *graph) addFieldVal(base *node, fieldIdx int, dst *node, resType types.Type) {
	if base == nil || dst == nil {
		return
	}
	base, dst = base.find(), dst.find()
	if g.fallback {
		g.unionSteensgaard(base, dst)
		return
	}
	isVal := !isAggregateType(resType)
	cs := g.ensureSolver()
	if cs.fieldEdges == nil {
		cs.fieldEdges = map[uint32][]fieldEdge{}
	}
	cs.fieldEdges[base.id] = append(cs.fieldEdges[base.id], fieldEdge{fieldIdx: fieldIdx, dst: dst.id, isVal: isVal})
	cs.hasEdges = true
}

// addStructLoad adds a whole-struct/array value load constraint dst = *ptr.
func (g *graph) addStructLoad(ptr, dst *node, typ types.Type) {
	if ptr == nil || dst == nil {
		return
	}
	ptr, dst = ptr.find(), dst.find()
	if g.fallback {
		g.unionSteensgaard(dst, g.steensgaardPointee(ptr))
		return
	}
	obj := g.newObj(false)
	dst.pts.add(obj.id)
	cs := g.ensureSolver()
	if cs.structCopies == nil {
		cs.structCopies = map[uint32][]structCopyEdge{}
	}
	cs.structCopies[ptr.id] = append(cs.structCopies[ptr.id], structCopyEdge{other: obj.id, typ: typ, isStore: false})
	cs.hasEdges = true
}

// addStructStore adds a whole-struct/array value store constraint *ptr = src.
func (g *graph) addStructStore(ptr, src *node, typ types.Type) {
	if ptr == nil || src == nil {
		return
	}
	ptr, src = ptr.find(), src.find()
	if g.fallback {
		g.unionSteensgaard(g.steensgaardPointee(ptr), src)
		return
	}
	cs := g.ensureSolver()
	if cs.structCopies == nil {
		cs.structCopies = map[uint32][]structCopyEdge{}
	}
	cs.structCopies[ptr.id] = append(cs.structCopies[ptr.id], structCopyEdge{other: src.id, typ: typ, isStore: true})
	if cs.structStoreSrcs == nil {
		cs.structStoreSrcs = map[uint32][]structCopyEdge{}
	}
	cs.structStoreSrcs[src.id] = append(cs.structStoreSrcs[src.id], structCopyEdge{other: ptr.id, typ: typ, isStore: true})
	cs.hasEdges = true
}

// addRawEvent queues an event on n to be propagated to pts(n) after solving.
func (g *graph) addRawEvent(n *node, e event) {
	cs := g.ensureSolver()
	if cs.rawEvents == nil {
		cs.rawEvents = map[uint32][]event{}
	}
	cs.rawEvents[n.id] = append(cs.rawEvents[n.id], e)
}

// addDerefEvent queues an event on *n to be propagated to pts(o) for o in pts(n) after solving.
func (g *graph) addDerefEvent(n *node, e event) {
	cs := g.ensureSolver()
	if cs.derefEvents == nil {
		cs.derefEvents = map[uint32][]event{}
	}
	cs.derefEvents[n.id] = append(cs.derefEvents[n.id], e)
}

// mayCarryPointer reports whether a value of type t can contain a pointer or reference
// (pointer, slice, map, chan, interface, func, unsafe.Pointer, or aggregate containing one).
func mayCarryPointer(t types.Type, depth int) bool {
	if t == nil {
		return false
	}
	if depth > maxFieldDepth {
		return true
	}
	switch u := t.Underlying().(type) {
	case *types.Pointer, *types.Slice, *types.Map, *types.Chan, *types.Interface, *types.Signature:
		return true
	case *types.Basic:
		return u.Kind() == types.UnsafePointer
	case *types.Struct:
		for i := 0; i < u.NumFields(); i++ {
			if mayCarryPointer(u.Field(i).Type(), depth+1) {
				return true
			}
		}
		return false
	case *types.Array:
		return u.Len() > 0 && mayCarryPointer(u.Elem(), depth+1)
	}
	return false
}

// copyAggregateFields copies field sub-locations and direct pointees from srcLoc to dstLoc.
// Pointer-carrying struct/array fields from typ are linked eagerly so worklist order cannot
// drop fields written after a struct copy; non-pointer fields remain lazy.
func (g *graph) copyAggregateFields(srcLoc, dstLoc *node, typ types.Type, depth int, enqueue func(*node)) {
	srcLoc, dstLoc = srcLoc.find(), dstLoc.find()
	if srcLoc == dstLoc {
		return
	}
	cs := g.cs
	if srcLoc.prepopulated {
		g.derefLoc(srcLoc)
	}
	if !srcLoc.pts.isEmpty() || srcLoc.prepopulated || mayCarryPointer(typ, 0) {
		if cs.addCopyEdge(srcLoc.id, dstLoc.id) {
			if dstLoc.pts.unionWith(&srcLoc.pts) {
				enqueue(dstLoc)
			}
		}
	}
	if depth >= maxFieldDepth {
		return
	}
	if typ != nil {
		switch u := typ.Underlying().(type) {
		case *types.Struct:
			for i := 0; i < u.NumFields(); i++ {
				if len(g.allNodes) > maxAndersenNodes {
					return
				}
				ft := u.Field(i).Type()
				if !mayCarryPointer(ft, 0) {
					continue
				}
				sf := g.fieldLoc(srcLoc, i)
				df := g.fieldLoc(dstLoc, i)
				g.copyAggregateFields(sf, df, ft, depth+1, enqueue)
			}
		case *types.Array:
			if u.Len() > 0 && mayCarryPointer(u.Elem(), 0) && len(g.allNodes) <= maxAndersenNodes {
				sf := g.fieldLoc(srcLoc, fieldElem)
				df := g.fieldLoc(dstLoc, fieldElem)
				g.copyAggregateFields(sf, df, u.Elem(), depth+1, enqueue)
			}
		}
	}
	for i := range srcLoc.fields {
		if len(g.allNodes) > maxAndersenNodes {
			return
		}
		sf := srcLoc.fields[i]
		df := g.fieldLoc(dstLoc, sf.idx)
		g.copyAggregateFields(sf.node, df, nil, depth+1, enqueue)
	}
	if srcLoc.prepopulated && len(dstLoc.fields) > 0 {
		for i := range dstLoc.fields {
			if len(g.allNodes) > maxAndersenNodes {
				return
			}
			df := dstLoc.fields[i]
			hasSrc := false
			for j := range srcLoc.fields {
				if srcLoc.fields[j].idx == df.idx {
					hasSrc = true
					break
				}
			}
			if !hasSrc {
				sf := g.fieldLoc(srcLoc, df.idx)
				g.copyAggregateFields(sf, df.node, nil, depth+1, enqueue)
			}
		}
	}
}

// solve computes the fixed point of all Andersen inclusion constraints in g,
// using differential (delta) propagation, online Tarjan SCC collapsing on cycles,
// and conservative Steensgaard fallback if node or step budgets are exceeded.
func (g *graph) solve() {
	if g.solved {
		return
	}
	g.solved = true

	cs := g.cs
	if cs == nil {
		return
	}
	if !cs.hasEdges {
		g.propagateEvents()
		g.cs = nil
		return
	}
	if g.fallback || len(g.allNodes) > maxAndersenNodes {
		g.fallbackToSteensgaard()
		g.propagateEvents()
		g.cs = nil
		return
	}

	inQueue := make([]bool, len(g.allNodes))
	processedPts := make([]sparseBitset, len(g.allNodes))
	var queue []uint32
	enqueue := func(n *node) {
		n = n.find()
		id := int(n.id)
		if id >= len(inQueue) {
			grow := make([]bool, len(g.allNodes)+16)
			copy(grow, inQueue)
			inQueue = grow
		}
		if !inQueue[id] {
			inQueue[id] = true
			queue = append(queue, n.id)
		}
	}

	for _, n := range g.allNodes {
		if n.parent != nil || n.pts.isEmpty() {
			continue
		}
		id := n.id
		if (int(id) < len(cs.copyEdges) && !cs.copyEdges[id].isEmpty()) ||
			len(cs.fieldEdges[id]) > 0 || len(cs.loadEdges[id]) > 0 ||
			len(cs.storeEdges[id]) > 0 || len(cs.structCopies[id]) > 0 ||
			len(cs.structStoreSrcs[id]) > 0 || cs.collapseNodes[id] {
			enqueue(n)
		}
	}

	type pairKey struct{ a, b uint32 }
	var seenStructCopy map[pairKey]bool
	var delta sparseBitset

	stepsSinceSCC := 0
	lcdTriggered := false
	for len(queue) > 0 {
		if len(g.allNodes) > maxAndersenNodes || g.solverSteps > maxAndersenSteps {
			g.fallbackToSteensgaard()
			g.propagateEvents()
			g.cs = nil
			return
		}

		uid := queue[0]
		queue = queue[1:]
		if int(uid) < len(inQueue) {
			inQueue[uid] = false
		}
		u := g.allNodes[uid].find()
		if u.id != uid {
			continue
		}
		g.solverSteps++
		stepsSinceSCC++

		if int(uid) >= len(processedPts) {
			grown := make([]sparseBitset, len(g.allNodes)+16)
			copy(grown, processedPts)
			processedPts = grown
		}

		hasDelta := u.pts.diffAndUpdate(&processedPts[uid], &delta)
		if !hasDelta {
			continue
		}

		// 0. Collapse fields on locations punned via unsafe.Pointer or linked via field-insensitive summaries.
		if cs.collapseNodes[uid] {
			delta.forEach(func(oid uint32) {
				root := g.allNodes[oid].find()
				if root.fieldCollapsed {
					return
				}
				root.fieldCollapsed = true
				stack := []*node{root}
				for len(stack) > 0 {
					cur := stack[len(stack)-1]
					stack = stack[:len(stack)-1]
					for i := range cur.fields {
						f := cur.fields[i].node.find()
						if f != root {
							if cs.addCopyEdge(root.id, f.id) && f.pts.unionWith(&root.pts) {
								enqueue(f)
							}
							if cs.addCopyEdge(f.id, root.id) && root.pts.unionWith(&f.pts) {
								enqueue(root)
							}
						}
						if !f.fieldCollapsed {
							f.fieldCollapsed = true
							stack = append(stack, f)
						}
					}
				}
			})
		}

		// 1. Process field projection edges on newly-added delta locations only.
		if fes := cs.fieldEdges[uid]; len(fes) > 0 {
			for i := 0; i < len(fes); i++ {
				fe := fes[i]
				dst := g.allNodes[fe.dst].find()
				for _, c := range delta.chunks {
					base := c.base << 6
					w := c.bits
					for w != 0 {
						oid := base + uint32(bits.TrailingZeros64(w))
						w &= w - 1
						if len(g.allNodes) > maxAndersenNodes {
							break
						}
						o := g.allNodes[oid].find()
						fl := g.fieldLoc(o, fe.fieldIdx)
						if fe.isVal {
							if fl.prepopulated {
								g.derefLoc(fl)
							}
							if cs.addCopyEdge(fl.id, dst.id) {
								g.solverSteps++
								if dst.pts.unionWith(&fl.pts) {
									enqueue(dst)
								}
							}
						} else {
							if dst.pts.add(fl.id) {
								g.solverSteps++
								enqueue(dst)
							}
						}
					}
				}
			}
		}

		// 2. Process whole-struct/array value loads and stores on delta.
		if scs := cs.structCopies[uid]; len(scs) > 0 {
			if seenStructCopy == nil {
				seenStructCopy = map[pairKey]bool{}
			}
			for i := 0; i < len(scs); i++ {
				sc := scs[i]
				other := g.allNodes[sc.other].find()
				if !sc.isStore {
					delta.forEach(func(oid uint32) {
						if len(g.allNodes) > maxAndersenNodes {
							return
						}
						o := g.allNodes[oid].find()
						pk := pairKey{o.id, other.id}
						if !seenStructCopy[pk] {
							seenStructCopy[pk] = true
							g.copyAggregateFields(o, other, sc.typ, 0, enqueue)
						}
					})
				} else {
					delta.forEach(func(oid uint32) {
						if len(g.allNodes) > maxAndersenNodes {
							return
						}
						o := g.allNodes[oid].find()
						other.pts.forEach(func(sid uint32) {
							if len(g.allNodes) > maxAndersenNodes {
								return
							}
							s := g.allNodes[sid].find()
							pk := pairKey{s.id, o.id}
							if !seenStructCopy[pk] {
								seenStructCopy[pk] = true
								g.copyAggregateFields(s, o, sc.typ, 0, enqueue)
							}
						})
					})
				}
			}
		}
		if sss := cs.structStoreSrcs[uid]; len(sss) > 0 {
			if seenStructCopy == nil {
				seenStructCopy = map[pairKey]bool{}
			}
			for i := 0; i < len(sss); i++ {
				sc := sss[i]
				ptr := g.allNodes[sc.other].find()
				delta.forEach(func(sid uint32) {
					if len(g.allNodes) > maxAndersenNodes {
						return
					}
					s := g.allNodes[sid].find()
					ptr.pts.forEach(func(oid uint32) {
						if len(g.allNodes) > maxAndersenNodes {
							return
						}
						o := g.allNodes[oid].find()
						pk := pairKey{s.id, o.id}
						if !seenStructCopy[pk] {
							seenStructCopy[pk] = true
							g.copyAggregateFields(s, o, sc.typ, 0, enqueue)
						}
					})
				})
			}
		}

		// 3. Process load edges on delta: dst >= *u.
		if les := cs.loadEdges[uid]; len(les) > 0 {
			for i := 0; i < len(les); i++ {
				dst := g.allNodes[les[i]].find()
				for _, c := range delta.chunks {
					base := c.base << 6
					w := c.bits
					for w != 0 {
						oid := base + uint32(bits.TrailingZeros64(w))
						w &= w - 1
						if len(g.allNodes) > maxAndersenNodes {
							break
						}
						o := g.allNodes[oid].find()
						if o.prepopulated {
							g.derefLoc(o)
						}
						if cs.addCopyEdge(o.id, dst.id) {
							g.solverSteps++
							if dst.pts.unionWith(&o.pts) {
								enqueue(dst)
							}
						}
					}
				}
			}
		}

		// 4. Process store edges on delta: *u >= src.
		if ses := cs.storeEdges[uid]; len(ses) > 0 {
			for i := 0; i < len(ses); i++ {
				src := g.allNodes[ses[i]].find()
				for _, c := range delta.chunks {
					base := c.base << 6
					w := c.bits
					for w != 0 {
						oid := base + uint32(bits.TrailingZeros64(w))
						w &= w - 1
						if len(g.allNodes) > maxAndersenNodes {
							break
						}
						o := g.allNodes[oid].find()
						if cs.addCopyEdge(src.id, o.id) {
							g.solverSteps++
							if o.pts.unionWith(&src.pts) {
								enqueue(o)
							}
						}
					}
				}
			}
		}

		// 5. Propagate delta along copy edges u -> v.
		if ce := cs.copyEdgeOf(uid); ce != nil && !ce.isEmpty() {
			for _, c := range ce.chunks {
				base := c.base << 6
				w := c.bits
				for w != 0 {
					vid := base + uint32(bits.TrailingZeros64(w))
					w &= w - 1
					v := g.allNodes[vid].find()
					if v == u {
						continue
					}
					if v.pts.unionWith(&delta) {
						g.solverSteps++
						enqueue(v)
					} else if !u.pts.isEmpty() && u.pts.equal(&v.pts) {
						lcdTriggered = true
					}
				}
			}
		}

		// 6. Online Tarjan SCC collapsing when new copy edges exist and LCD or periodic interval triggers.
		if cs.copyDirty && ((lcdTriggered && stepsSinceSCC >= 256) || stepsSinceSCC >= sccCheckInterval) {
			stepsSinceSCC = 0
			lcdTriggered = false
			cs.copyDirty = false
			g.solverSteps += len(g.allNodes) / 4
			if g.collapseCopySCCs(enqueue, &processedPts) {
				if len(g.allNodes) > maxAndersenNodes || g.solverSteps > maxAndersenSteps {
					g.fallbackToSteensgaard()
					g.propagateEvents()
					g.cs = nil
					return
				}
			}
		}
	}

	g.propagateEvents()
	g.cs = nil
}

// collapseCopySCCs runs iterative Tarjan's strongly connected components algorithm
// over the copy-edge graph and collapses every SCC of size > 1 into a single representative.
func (g *graph) collapseCopySCCs(enqueue func(*node), processedPts *[]sparseBitset) bool {
	cs := g.cs
	n := len(g.allNodes)
	index := make([]int32, n)
	lowlink := make([]int32, n)
	onStack := make([]bool, n)
	var stack []uint32
	var curIndex int32 = 1
	collapsedAny := false

	type frame struct {
		u     uint32
		edges []uint32
		pos   int
	}
	var dfs []frame

	for i := 0; i < n; i++ {
		root := g.allNodes[i]
		if root.parent != nil || index[i] != 0 {
			continue
		}
		ce := cs.copyEdgeOf(root.id)
		if ce == nil || ce.isEmpty() {
			continue
		}
		var out []uint32
		ce.forEach(func(vid uint32) {
			r := g.allNodes[vid].find().id
			if r != root.id {
				out = append(out, r)
			}
		})
		index[root.id] = curIndex
		lowlink[root.id] = curIndex
		curIndex++
		stack = append(stack, root.id)
		onStack[root.id] = true
		dfs = append(dfs, frame{u: root.id, edges: out})

		for len(dfs) > 0 {
			top := &dfs[len(dfs)-1]
			if top.pos < len(top.edges) {
				v := top.edges[top.pos]
				top.pos++
				if index[v] == 0 {
					var vout []uint32
					if vce := cs.copyEdgeOf(v); vce != nil && !vce.isEmpty() {
						vce.forEach(func(wid uint32) {
							r := g.allNodes[wid].find().id
							if r != v {
								vout = append(vout, r)
							}
						})
					}
					index[v] = curIndex
					lowlink[v] = curIndex
					curIndex++
					stack = append(stack, v)
					onStack[v] = true
					dfs = append(dfs, frame{u: v, edges: vout})
				} else if onStack[v] && index[v] < lowlink[top.u] {
					lowlink[top.u] = index[v]
				}
				continue
			}
			u := top.u
			dfs = dfs[:len(dfs)-1]
			if len(dfs) > 0 {
				parentU := dfs[len(dfs)-1].u
				if lowlink[u] < lowlink[parentU] {
					lowlink[parentU] = lowlink[u]
				}
			}
			if lowlink[u] == index[u] {
				var scc []uint32
				for {
					w := stack[len(stack)-1]
					stack = stack[:len(stack)-1]
					onStack[w] = false
					scc = append(scc, w)
					if w == u {
						break
					}
				}
				if len(scc) > 1 {
					rep := g.collapseSCC(scc)
					// Reset processedPts for rep so newly merged constraints/pts are processed.
					if int(rep.id) < len(*processedPts) {
						(*processedPts)[rep.id].chunks = nil
					}
					collapsedAny = true
					enqueue(rep)
				}
			}
		}
	}
	return collapsedAny
}

// collapseSCC merges all nodes in scc into a single representative node.
func (g *graph) collapseSCC(scc []uint32) *node {
	cs := g.cs
	rep := g.allNodes[scc[0]].find()
	for _, id := range scc[1:] {
		other := g.allNodes[id].find()
		if other == rep {
			continue
		}
		if rep.size < other.size {
			rep, other = other, rep
		}
		other.parent = rep
		rep.size += other.size
		rep.isObj = rep.isObj || other.isObj
		rep.prepopulated = rep.prepopulated || other.prepopulated
		rep.fieldCollapsed = rep.fieldCollapsed || other.fieldCollapsed
		rep.pts.unionWith(&other.pts)
		rep.events = append(rep.events, other.events...)
		other.events = nil

		if int(other.id) < len(cs.copyEdges) && !cs.copyEdges[other.id].isEmpty() {
			cs.ensureCopyCap(rep.id)
			cs.copyEdges[rep.id].unionWith(&cs.copyEdges[other.id])
			cs.copyEdges[other.id] = sparseBitset{}
		}
		if ole := cs.loadEdges[other.id]; len(ole) > 0 {
			cs.loadEdges[rep.id] = append(cs.loadEdges[rep.id], ole...)
			delete(cs.loadEdges, other.id)
		}
		if ose := cs.storeEdges[other.id]; len(ose) > 0 {
			cs.storeEdges[rep.id] = append(cs.storeEdges[rep.id], ose...)
			delete(cs.storeEdges, other.id)
		}
		if ofe := cs.fieldEdges[other.id]; len(ofe) > 0 {
			cs.fieldEdges[rep.id] = append(cs.fieldEdges[rep.id], ofe...)
			delete(cs.fieldEdges, other.id)
		}
		if osc := cs.structCopies[other.id]; len(osc) > 0 {
			cs.structCopies[rep.id] = append(cs.structCopies[rep.id], osc...)
			delete(cs.structCopies, other.id)
		}
		if oss := cs.structStoreSrcs[other.id]; len(oss) > 0 {
			cs.structStoreSrcs[rep.id] = append(cs.structStoreSrcs[rep.id], oss...)
			delete(cs.structStoreSrcs, other.id)
		}
		if cs.collapseNodes[other.id] {
			cs.collapseNodes[rep.id] = true
			delete(cs.collapseNodes, other.id)
		}
		if ore := cs.rawEvents[other.id]; len(ore) > 0 {
			cs.rawEvents[rep.id] = append(cs.rawEvents[rep.id], ore...)
			delete(cs.rawEvents, other.id)
		}
		if ode := cs.derefEvents[other.id]; len(ode) > 0 {
			cs.derefEvents[rep.id] = append(cs.derefEvents[rep.id], ode...)
			delete(cs.derefEvents, other.id)
		}
		for _, slot := range other.fields {
			var existing *node
			for i := range rep.fields {
				if rep.fields[i].idx == slot.idx {
					existing = rep.fields[i].node
					break
				}
			}
			if existing != nil {
				existing = existing.find()
				fnode := slot.node.find()
				if existing != fnode {
					cs.addCopyEdge(existing.id, fnode.id)
					cs.addCopyEdge(fnode.id, existing.id)
				}
			} else {
				rep.fields = append(rep.fields, slot)
			}
		}
		other.fields = nil
		if other.deref != nil {
			if rep.deref == nil {
				rep.deref = other.deref
			} else {
				rd, od := rep.deref.find(), other.deref.find()
				if rd != od {
					cs.addCopyEdge(rd.id, od.id)
					cs.addCopyEdge(od.id, rd.id)
				}
			}
			other.deref = nil
		}
	}
	return rep
}

// steensgaardPointee returns the single collapsed pointee class of n in Steensgaard fallback mode.
func (g *graph) steensgaardPointee(n *node) *node {
	n = n.find()
	if n.pointee == nil {
		n.pointee = g.newNode()
	}
	n.pointee = n.pointee.find()
	return n.pointee
}

// unionSteensgaard performs classic symmetric Steensgaard unification for conservative fallback.
func (g *graph) unionSteensgaard(a, b *node) {
	a, b = a.find(), b.find()
	if a == b {
		return
	}
	if a.size < b.size {
		a, b = b, a
	}
	b.parent = a
	a.size += b.size
	a.events = append(a.events, b.events...)
	b.events = nil
	pa, pb := a.pointee, b.pointee
	b.pointee = nil
	switch {
	case pa == nil:
		a.pointee = pb
	case pb != nil:
		g.unionSteensgaard(pa, pb)
		a.pointee = pa.find()
	}
}

// fallbackToSteensgaard degrades an oversized Andersen graph cleanly into a sound
// Steensgaard union-find graph without dropping any constraint.
func (g *graph) fallbackToSteensgaard() {
	g.fallback = true
	cs := g.cs
	origLen := len(g.allNodes)
	for i := 0; i < origLen; i++ {
		u := g.allNodes[i]
		rep := u.find()
		for _, f := range u.fields {
			g.unionSteensgaard(rep, f.node)
		}
		u.fields = nil
		if u.deref != nil {
			g.unionSteensgaard(g.steensgaardPointee(rep), u.deref)
			u.deref = nil
		}
		u.pts.forEach(func(oid uint32) {
			if u.isObj {
				g.unionSteensgaard(g.steensgaardPointee(rep), g.allNodes[oid])
			} else {
				g.unionSteensgaard(rep, g.allNodes[oid])
			}
		})
		u.pts = sparseBitset{}
	}
	if cs == nil {
		return
	}
	for uid := range cs.copyEdges {
		if cs.copyEdges[uid].isEmpty() {
			continue
		}
		u := g.allNodes[uid]
		cs.copyEdges[uid].forEach(func(vid uint32) {
			v := g.allNodes[vid]
			lhs := u.find()
			rhs := v.find()
			if u.isObj && !v.isObj {
				lhs = g.steensgaardPointee(lhs)
			} else if !u.isObj && v.isObj {
				rhs = g.steensgaardPointee(rhs)
			}
			g.unionSteensgaard(lhs, rhs)
		})
	}
	for uid, fes := range cs.fieldEdges {
		rep := g.allNodes[uid].find()
		for _, fe := range fes {
			g.unionSteensgaard(rep, g.allNodes[fe.dst])
		}
	}
	for uid, les := range cs.loadEdges {
		rep := g.allNodes[uid].find()
		for _, dstID := range les {
			g.unionSteensgaard(g.allNodes[dstID], g.steensgaardPointee(rep))
		}
	}
	for uid, ses := range cs.storeEdges {
		rep := g.allNodes[uid].find()
		for _, srcID := range ses {
			g.unionSteensgaard(g.steensgaardPointee(rep), g.allNodes[srcID])
		}
	}
	for uid, scs := range cs.structCopies {
		rep := g.allNodes[uid].find()
		for _, sc := range scs {
			g.unionSteensgaard(g.steensgaardPointee(rep), g.allNodes[sc.other])
		}
	}
}

// propagateEvents attaches rawEvents recorded on SSA value nodes onto their resolved
// abstract locations in pts (or onto the collapsed class in Steensgaard fallback mode).
func (g *graph) propagateEvents() {
	cs := g.cs
	if cs == nil {
		return
	}
	if g.fallback {
		for uid, evs := range cs.rawEvents {
			rep := g.allNodes[uid].find()
			rep.events = append(rep.events, evs...)
		}
		for uid, evs := range cs.derefEvents {
			p := g.steensgaardPointee(g.allNodes[uid].find())
			p.events = append(p.events, evs...)
		}
		return
	}
	for uid, evs := range cs.rawEvents {
		rep := g.allNodes[uid].find()
		var direct, transitive []event
		for _, e := range evs {
			if e.kind == evWrite || e.kind == evRead || e.kind == evReflectStruct || e.kind == evRelease {
				direct = append(direct, e)
			} else {
				transitive = append(transitive, e)
			}
		}
		if len(direct) > 0 {
			if rep.pts.isEmpty() {
				rep.events = append(rep.events, direct...)
			} else {
				rep.pts.forEach(func(oid uint32) {
					o := g.allNodes[oid].find()
					o.events = append(o.events, direct...)
				})
			}
		}
		if len(transitive) > 0 {
			for o := range g.fwdSet(rep) {
				o.events = append(o.events, transitive...)
			}
		}
	}
	for uid, evs := range cs.derefEvents {
		rep := g.allNodes[uid].find()
		if rep.pts.isEmpty() {
			for o := range g.fwdSet(rep) {
				o.events = append(o.events, evs...)
			}
		} else {
			seen := map[*node]bool{}
			rep.pts.forEach(func(oid uint32) {
				o := g.allNodes[oid].find()
				if o.prepopulated && o.pts.isEmpty() {
					g.derefLoc(o)
				}
				if o.pts.isEmpty() {
					for loc := range g.fwdSet(o) {
						if !seen[loc] {
							seen[loc] = true
							loc.events = append(loc.events, evs...)
						}
					}
				} else {
					o.pts.forEach(func(tid uint32) {
						t := g.allNodes[tid].find()
						for loc := range g.fwdSet(t) {
							if !seen[loc] {
								seen[loc] = true
								loc.events = append(loc.events, evs...)
							}
						}
					})
				}
			})
		}
	}
}

// fwdSet returns the set of all abstract locations forward-reachable from n
// through pts, fields, and deref edges.
func (g *graph) fwdSet(n *node) map[*node]bool {
	n = n.find()
	if g.fallback {
		out := map[*node]bool{}
		for c := n; c != nil && !out[c]; {
			out[c] = true
			if c.pointee == nil {
				break
			}
			c = c.pointee.find()
		}
		return out
	}
	if g.fwds != nil {
		if cached, ok := g.fwds[n]; ok {
			return cached
		}
	}
	out := map[*node]bool{}
	var stackBuf [16]*node
	stack := stackBuf[:0]
	push := func(x *node) {
		if x == nil {
			return
		}
		x = x.find()
		if !out[x] {
			out[x] = true
			stack = append(stack, x)
		}
	}
	if n.pts.isEmpty() {
		push(n)
	} else {
		n.pts.forEach(func(oid uint32) {
			push(g.allNodes[oid])
		})
	}
	for len(stack) > 0 {
		c := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		c.pts.forEach(func(tid uint32) {
			push(g.allNodes[tid])
		})
		for _, f := range c.fields {
			push(f.node)
		}
		if c.deref != nil {
			push(c.deref)
		}
	}
	if g.fwds == nil {
		g.fwds = map[*node]map[*node]bool{}
	}
	g.fwds[n] = out
	return out
}

// inRegion reports whether SSA value v's node or any location in its points-to set is in reg.
func (g *graph) inRegion(v ssa.Value, reg map[*node]bool) bool {
	if v == nil || len(reg) == 0 {
		return false
	}
	n := g.nodes[v]
	if n == nil {
		return false
	}
	n = n.find()
	if reg[n] {
		return true
	}
	if g.fallback || n.pts.isEmpty() {
		return false
	}
	found := false
	n.pts.forEach(func(oid uint32) {
		if !found && reg[g.allNodes[oid].find()] {
			found = true
		}
	})
	return found
}

// fieldProjReachesFwd reports whether a FieldAddr/Field projection ins out of an ancestor-only
// container can reach transferred memory fwd (either directly or through further uses/projections).
func (g *graph) fieldProjReachesFwd(ins ssa.Instruction, reg, fwd map[*node]bool) bool {
	v, ok := ins.(ssa.Value)
	if !ok {
		return true
	}
	if g.inRegion(v, fwd) {
		return true
	}
	if !g.inRegion(v, reg) {
		return false
	}
	seen := map[ssa.Value]bool{}
	var check func(cur ssa.Value) bool
	check = func(cur ssa.Value) bool {
		if seen[cur] {
			return false
		}
		seen[cur] = true
		refs := cur.Referrers()
		if refs == nil {
			return true
		}
		for _, r := range *refs {
			if _, dbg := r.(*ssa.DebugRef); dbg {
				continue
			}
			if isFieldProjectionOf(r, cur) {
				rv, _ := r.(ssa.Value)
				if rv == nil || g.inRegion(rv, fwd) {
					return true
				}
				if g.inRegion(rv, reg) && check(rv) {
					return true
				}
				continue
			}
			return true
		}
		return false
	}
	return check(v)
}

// isLocalInitClean checks lockset.go's local-init exemption: walks `derefs` pointer
// steps from root, ensuring no evForeign along the deref chain and no evEscape,
// evTransfer, or evReturn reachable before ins in the resulting region.
func (g *graph) isLocalInitClean(root ssa.Value, derefs int, ins ssa.Instruction) bool {
	n := g.val(root)
	if n == nil {
		return false
	}
	if g.fallback {
		cur := n.find()
		for i := 0; i < derefs; i++ {
			if cur.pointee == nil {
				return false
			}
			cur = cur.pointee.find()
			for _, e := range cur.events {
				if e.kind == evForeign {
					return false
				}
			}
		}
		for c := range g.region(cur) {
			for _, e := range c.events {
				switch e.kind {
				case evEscape, evTransfer, evReturn:
					if e.instr == nil || e.instr == ins || ssautil.ReachableAfter(e.instr)(ins) {
						return false
					}
				}
			}
		}
		return true
	}
	cur := map[*node]bool{}
	if n.pts.isEmpty() {
		cur[n.find()] = true
	} else {
		n.pts.forEach(func(oid uint32) {
			cur[g.allNodes[oid].find()] = true
		})
	}
	for i := 0; i < derefs; i++ {
		next := map[*node]bool{}
		for c := range cur {
			if c.prepopulated && c.pts.isEmpty() {
				g.derefLoc(c)
			}
			c.pts.forEach(func(tid uint32) {
				next[g.allNodes[tid].find()] = true
			})
			if c.deref != nil {
				next[c.deref.find()] = true
			}
		}
		if len(next) == 0 {
			return false
		}
		for c := range next {
			for _, e := range c.events {
				if e.kind == evForeign {
					return false
				}
			}
		}
		cur = next
	}
	for c := range cur {
		for r := range g.region(c) {
			for _, e := range r.events {
				switch e.kind {
				case evEscape, evTransfer, evReturn:
					if e.instr == nil || e.instr == ins || ssautil.ReachableAfter(e.instr)(ins) {
						return false
					}
				}
			}
		}
	}
	return true
}

// closureFieldPaths checks if closure body fn ONLY accesses captured free variable fv
// through FieldAddr chains (never using fv as a whole). If so, it returns the list of
// field-index paths accessed; otherwise it returns nil.
func closureFieldPaths(fn *ssa.Function, fv *ssa.FreeVar) [][]int {
	if fn == nil || len(fn.Blocks) == 0 || fv == nil || fv.Referrers() == nil {
		return nil
	}
	var paths [][]int
	var walk func(v ssa.Value, prefix []int, depth int) bool
	walk = func(v ssa.Value, prefix []int, depth int) bool {
		refs := v.Referrers()
		if refs == nil {
			return false
		}
		hasNonFieldUse := false
		for _, r := range *refs {
			if _, dbg := r.(*ssa.DebugRef); dbg {
				continue
			}
			if fa, ok := r.(*ssa.FieldAddr); ok && fa.X == v && depth < maxFieldDepth {
				next := make([]int, len(prefix)+1)
				copy(next, prefix)
				next[len(prefix)] = fa.Field
				if !walk(fa, next, depth+1) {
					return false
				}
			} else {
				hasNonFieldUse = true
			}
		}
		if hasNonFieldUse {
			if len(prefix) == 0 {
				return false
			}
			paths = append(paths, prefix)
		}
		return true
	}
	if !walk(fv, nil, 0) || len(paths) == 0 {
		return nil
	}
	return paths
}
