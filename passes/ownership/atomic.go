package ownership

import (
	"fmt"
	"go/token"
	"go/types"
	"slices"
	"sort"
	"strings"

	"github.com/bharathvbcr/gosree/internal/ssautil"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/ssa"
)

// Atomic-location discipline (SAFE010) and guarded atomic writes (SAFE009).
//
// Pure sync/atomic accesses are synchronised with each other, so atomicSummary clears writeParam
// and contracts.go sets suppressWrite for sync/atomic calls, keeping pure-atomic counters clean
// under SAFE006 and SAFE008. However, mixing sync/atomic writes with plain reads or plain writes
// on the same memory location is a data race, and performing an unguarded sync/atomic write on a
// //gosree:guarded_by variable or field races with mutex-guarded plain accesses.
//
// checkAtomicDiscipline runs a linear pass over the package's SSA instructions:
//  1. Resolves each target of a sync/atomic pointer call to a canonical location key (package
//     variable, struct field, or local cell).
//  2. Flags //gosree:guarded_by variables or fields that receive sync/atomic writes without
//     holding their declared mutex (SAFE009).
//  3. Records non-init-only plain reads, plain writes, and non-atomic address escapes for each
//     atomically written location, exempting initFuncs and pre-escape local/constructor writes.
//  4. Reports SAFE010 on every non-guarded plain read or plain write to a location that also has
//     a non-init-only sync/atomic write, attaching the conflicting atomic call as a related
//     position.

type atomicLocKind uint8

const (
	locGlobal atomicLocKind = 1 + iota
	locField
	locLocal
)

// atomicLoc is the canonical key for a memory location targeted by sync/atomic pointer calls.
type atomicLoc struct {
	kind   atomicLocKind
	global *ssa.Global
	field  *types.Var
	local  *ssa.Alloc
}

func (l atomicLoc) name() string {
	switch l.kind {
	case locGlobal:
		return "package variable " + l.global.Name()
	case locField:
		return "field " + l.field.Name()
	case locLocal:
		if l.local.Comment != "" {
			return "local variable " + l.local.Comment
		}
		return "local variable"
	}
	return "variable"
}

func (l atomicLoc) pos() token.Pos {
	switch l.kind {
	case locGlobal:
		return l.global.Pos()
	case locField:
		return l.field.Pos()
	case locLocal:
		return l.local.Pos()
	}
	return token.NoPos
}

type atomicOpKind uint8

const (
	atomicOpNone atomicOpKind = iota
	atomicOpRead
	atomicOpWrite
)

type atomicAccess struct {
	pos    token.Pos
	callee string
	write  bool
	fn     *ssa.Function
	ins    ssa.Instruction
	addr   ssa.Value
}

type atomicLocInfo struct {
	atomicWrites []atomicAccess
	atomicReads  []atomicAccess
	plainReads   []atomicAccess
	plainWrites  []atomicAccess
	addrEscapes  []atomicAccess
	guarded      bool
}

// atomicPtrOp classifies a static sync/atomic pointer function (e.g., atomic.AddInt64,
// atomic.StoreUint32, atomic.LoadInt64) as a read, write, or neither. Methods on typed wrappers
// (atomic.Int64, atomic.Pointer, etc.) are not pointer functions and return atomicOpNone.
func atomicPtrOp(fn *ssa.Function) (atomicOpKind, string) {
	if fn == nil {
		return atomicOpNone, ""
	}
	obj, ok := fn.Object().(*types.Func)
	if !ok {
		return atomicOpNone, ""
	}
	obj = obj.Origin()
	if obj.Pkg() == nil || obj.Pkg().Path() != atomicPkg || obj.Signature().Recv() != nil {
		return atomicOpNone, ""
	}
	name := obj.Name()
	switch {
	case strings.HasPrefix(name, "Add"),
		strings.HasPrefix(name, "And"),
		strings.HasPrefix(name, "Or"),
		strings.HasPrefix(name, "Store"),
		strings.HasPrefix(name, "Swap"),
		strings.HasPrefix(name, "CompareAndSwap"):
		return atomicOpWrite, "sync/atomic." + name
	case strings.HasPrefix(name, "Load"):
		return atomicOpRead, "sync/atomic." + name
	}
	return atomicOpNone, ""
}

// isAtomicPtrWriteCall reports whether callee is a sync/atomic pointer-write function.
func isAtomicPtrWriteCall(fn *ssa.Function) bool {
	op, _ := atomicPtrOp(fn)
	return op == atomicOpWrite
}

// atomicCallOp classifies a CallInstruction as a sync/atomic pointer read or write, checking both
// direct static callees and known function-value targets.
func (st *state) atomicCallOp(fn *ssa.Function, cc *ssa.CallCommon) (atomicOpKind, string) {
	if cc.IsInvoke() || len(cc.Args) == 0 {
		return atomicOpNone, ""
	}
	if callee := cc.StaticCallee(); callee != nil {
		return atomicPtrOp(callee)
	}
	targets, _ := st.calledFunctions(fn, cc.Value)
	var kind atomicOpKind
	var name string
	for _, t := range targets {
		op, n := atomicPtrOp(t.fn)
		if op == atomicOpWrite {
			return atomicOpWrite, n
		}
		if op == atomicOpRead && kind == atomicOpNone {
			kind, name = op, n
		}
	}
	return kind, name
}

// buildFreeOrigins maps each closure FreeVar to the SSA value bound to it by MakeClosure.
func buildFreeOrigins(fns []*ssa.Function) map[*ssa.FreeVar]ssa.Value {
	origins := map[*ssa.FreeVar]ssa.Value{}
	for _, fn := range fns {
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			mc, ok := ins.(*ssa.MakeClosure)
			if !ok {
				return
			}
			child, ok := mc.Fn.(*ssa.Function)
			if !ok {
				return
			}
			for j, b := range mc.Bindings {
				if j < len(child.FreeVars) {
					origins[child.FreeVars[j]] = b
				}
			}
		})
	}
	return origins
}

// resolveAtomicLoc maps an SSA address value to its canonical atomicLoc key, if it names a
// package variable, struct field, or local cell (including captured FreeVars).
func resolveAtomicLoc(v ssa.Value, freeOrigins map[*ssa.FreeVar]ssa.Value) (atomicLoc, bool) {
	var seen map[ssa.Value]bool
	for v != nil {
		var next ssa.Value
		switch x := v.(type) {
		case *ssa.Global:
			return atomicLoc{kind: locGlobal, global: x}, true
		case *ssa.FieldAddr:
			s, ok := derefStruct(x.X.Type())
			if !ok || x.Field < 0 || x.Field >= s.NumFields() {
				return atomicLoc{}, false
			}
			return atomicLoc{kind: locField, field: s.Field(x.Field).Origin()}, true
		case *ssa.Alloc:
			return atomicLoc{kind: locLocal, local: x}, true
		case *ssa.FreeVar:
			var ok bool
			next, ok = freeOrigins[x]
			if !ok {
				return atomicLoc{}, false
			}
		case *ssa.ChangeType:
			next = x.X
		case *ssa.Convert:
			next = x.X
		case *ssa.UnOp:
			if x.Op != token.MUL {
				return atomicLoc{}, false
			}
			next = uncapturedSingleStore(x)
			if next == nil {
				return atomicLoc{}, false
			}
		default:
			return atomicLoc{}, false
		}
		if next == v {
			return atomicLoc{}, false
		}
		if seen == nil {
			seen = map[ssa.Value]bool{v: true}
		} else if seen[next] {
			return atomicLoc{}, false
		}
		seen[next] = true
		v = next
	}
	return atomicLoc{}, false
}

// isPreEscapePlainAccess reports whether a plain read or write at ins in fn touches memory that
// cannot yet be seen by any other goroutine: a local cell before its first escape/capture, or a
// field of a freshly allocated local struct before it escapes or inside its composite literal.
func (st *state) isPreEscapePlainAccess(fn *ssa.Function, ins ssa.Instruction, addr ssa.Value, loc atomicLoc) bool {
	switch loc.kind {
	case locLocal:
		if loc.local.Parent() == fn && !sharedBefore(loc.local, ins) {
			return true
		}
	case locField:
		fa := unwrapFieldAddr(addr)
		if fa == nil {
			return false
		}
		alloc, ok := fa.X.(*ssa.Alloc)
		if !ok || alloc.Parent() != fn {
			return false
		}
		if alloc.Comment == "complit" {
			pos := ins.Pos()
			if store, ok := ins.(*ssa.Store); ok && !pos.IsValid() {
				pos = store.Addr.Pos()
			}
			if pos.IsValid() && st.inComplit(alloc, pos) {
				return true
			}
		}
		if !sharedBefore(alloc, ins) {
			return true
		}
	}
	return false
}

func unwrapFieldAddr(v ssa.Value) *ssa.FieldAddr {
	for {
		switch x := v.(type) {
		case *ssa.FieldAddr:
			return x
		case *ssa.ChangeType:
			v = x.X
		case *ssa.Convert:
			v = x.X
		default:
			return nil
		}
	}
}

// isPureAtomicLocal reports whether alloc is a local cell whose address never escapes beyond
// direct closures, has at least one sync/atomic pointer call, and every post-escape access in the
// parent and every access in direct closures uses sync/atomic pointer calls.
func (st *state) isPureAtomicLocal(alloc *ssa.Alloc) bool {
	if alloc == nil || alloc.Parent() == nil {
		return false
	}
	if st.pureAtomicLocals != nil {
		if res, ok := st.pureAtomicLocals[alloc]; ok {
			return res
		}
	}
	res := st.computePureAtomicLocal(alloc)
	if st.pureAtomicLocals == nil {
		st.pureAtomicLocals = map[*ssa.Alloc]bool{}
	}
	st.pureAtomicLocals[alloc] = res
	return res
}

func (st *state) computePureAtomicLocal(alloc *ssa.Alloc) bool {
	refs := alloc.Referrers()
	if refs == nil {
		return false
	}
	if _, guarded := st.slotOf(alloc); guarded {
		return false
	}
	parent := alloc.Parent()
	hasAtomicOp := false

	checkAtomicCall := func(fn *ssa.Function, cc *ssa.CallCommon, v ssa.Value) bool {
		if cc.Value == v || len(cc.Args) == 0 || cc.Args[0] != v || slices.Contains(cc.Args[1:], v) {
			return false
		}
		op, _ := st.atomicCallOp(fn, cc)
		if op == atomicOpNone {
			return false
		}
		hasAtomicOp = true
		return true
	}

	for _, r := range *refs {
		switch r := r.(type) {
		case *ssa.DebugRef:
		case *ssa.Store:
			if r.Addr != alloc || r.Val == alloc || sharedBefore(alloc, r) {
				return false
			}
		case *ssa.UnOp:
			if r.Op != token.MUL || sharedBefore(alloc, r) {
				return false
			}
		case *ssa.MakeClosure:
			cf, ok := r.Fn.(*ssa.Function)
			if !ok {
				return false
			}
			for j, b := range r.Bindings {
				if b != alloc {
					continue
				}
				if j >= len(cf.FreeVars) {
					return false
				}
				fv := cf.FreeVars[j]
				fvRefs := fv.Referrers()
				if fvRefs == nil {
					continue
				}
				for _, fr := range *fvRefs {
					switch fr := fr.(type) {
					case *ssa.DebugRef:
					case ssa.CallInstruction:
						if !checkAtomicCall(cf, fr.Common(), fv) {
							return false
						}
					default:
						return false
					}
				}
			}
		case ssa.CallInstruction:
			if !checkAtomicCall(parent, r.Common(), alloc) {
				return false
			}
		default:
			return false
		}
	}
	return hasAtomicOp
}

func (st *state) checkAtomicDiscipline(fns []*ssa.Function) {
	initOnly := st.initFuncs(fns)
	freeOrigins := buildFreeOrigins(fns)
	locs := map[atomicLoc]*atomicLocInfo{}
	getLoc := func(l atomicLoc) *atomicLocInfo {
		info := locs[l]
		if info == nil {
			info = &atomicLocInfo{}
			locs[l] = info
		}
		return info
	}

	// Pass 1: collect all non-init-only sync/atomic pointer reads and writes.
	hasAtomicOp := false
	for _, fn := range fns {
		if len(fn.Blocks) == 0 || initOnly[fn] {
			continue
		}
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			ci, ok := ins.(ssa.CallInstruction)
			if !ok {
				return
			}
			cc := ci.Common()
			op, name := st.atomicCallOp(fn, cc)
			if op == atomicOpNone {
				return
			}
			addr := cc.Args[0]
			loc, ok := resolveAtomicLoc(addr, freeOrigins)
			if !ok {
				return
			}
			info := getLoc(loc)
			acc := atomicAccess{
				pos:    posOf(ins, ins),
				callee: name,
				write:  op == atomicOpWrite,
				fn:     fn,
				ins:    ins,
				addr:   addr,
			}
			hasAtomicOp = true
			if op == atomicOpWrite {
				info.atomicWrites = append(info.atomicWrites, acc)
			} else {
				info.atomicReads = append(info.atomicReads, acc)
			}
			if _, guarded := st.slotOf(addr); guarded {
				info.guarded = true
			}
		})
	}
	if !hasAtomicOp {
		return
	}

	// Requirement 7: flag //gosree:guarded_by variables or fields that receive sync/atomic writes
	// without holding their declared mutex.
	var gs *guardState
	for _, info := range locs {
		if !info.guarded || len(info.atomicWrites) == 0 {
			continue
		}
		if gs == nil {
			gs = st.ensureGuardSummaries(fns)
		}
		for _, aw := range info.atomicWrites {
			s, ok := st.slotOf(aw.addr)
			if !ok {
				continue
			}
			if st.guardExempt(gs, aw.fn, aw.ins, s) {
				continue
			}
			before := st.locksOf(gs, aw.fn)
			if _, reach := before[aw.ins]; !reach {
				continue
			}
			if s.known && before[aw.ins][s.muPath] >= lockWrite && !st.runsLate(gs, aw.fn, aw.ins, s.muPath) {
				continue
			}
			where := "the function"
			if aw.fn.Parent() == nil {
				where = aw.fn.Name()
			}
			st.report(aw.pos, GuardViolation, fmt.Sprintf(
				"%s is guarded by %s but is written atomically via %s here without holding it (lock %s, or mark %s //gosree:holds %s)",
				s.name(), s.guardName(), aw.callee, s.guardName(), where, s.guardName()))
		}
	}

	// Pass 2: for non-guarded locations with at least one non-init atomic op, collect all
	// non-init-only plain reads, plain writes, and non-atomic address escapes.
	for _, fn := range fns {
		if len(fn.Blocks) == 0 || initOnly[fn] {
			continue
		}
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			// Plain writes (Store, MapUpdate, delete/clear/copy/append).
			if w, ok := writeOf(ins); ok {
				if loc, ok := resolveAtomicLoc(w.addr, freeOrigins); ok {
					if info := locs[loc]; info != nil && (len(info.atomicWrites) > 0 || len(info.atomicReads) > 0) && !info.guarded {
						if !st.isPreEscapePlainAccess(fn, ins, w.addr, loc) {
							info.plainWrites = append(info.plainWrites, atomicAccess{
								pos:   posOf(ins, ins),
								write: true,
								fn:    fn,
								ins:   ins,
								addr:  w.addr,
							})
						}
					}
				}
				// Check if a store writes the address of an atomically written location elsewhere
				// (non-atomic address escape).
				if store, ok := ins.(*ssa.Store); ok {
					if loc, ok := resolveAtomicLoc(store.Val, freeOrigins); ok {
						if info := locs[loc]; info != nil && len(info.atomicWrites) > 0 && !info.guarded {
							info.addrEscapes = append(info.addrEscapes, atomicAccess{
								pos:  posOf(ins, ins),
								fn:   fn,
								ins:  ins,
								addr: store.Val,
							})
						}
					}
				}
				return
			}

			// Plain reads (*ssa.UnOp with token.MUL).
			if u, ok := ins.(*ssa.UnOp); ok && u.Op == token.MUL {
				if loc, ok := resolveAtomicLoc(u.X, freeOrigins); ok {
					if info := locs[loc]; info != nil && len(info.atomicWrites) > 0 && !info.guarded {
						if !st.isPreEscapePlainAccess(fn, ins, u.X, loc) {
							info.plainReads = append(info.plainReads, atomicAccess{
								pos:   posOf(ins, ins),
								write: false,
								fn:    fn,
								ins:   ins,
								addr:  u.X,
							})
						}
					}
				}
				return
			}

			// Non-atomic calls passing the address of an atomically accessed location.
			if ci, ok := ins.(ssa.CallInstruction); ok {
				cc := ci.Common()
				if op, _ := st.atomicCallOp(fn, cc); op != atomicOpNone {
					return
				}
				if _, isBuiltin := cc.Value.(*ssa.Builtin); isBuiltin {
					return
				}
				callee := cc.StaticCallee()
				for i, a := range cc.Args {
					loc, ok := resolveAtomicLoc(a, freeOrigins)
					if !ok {
						continue
					}
					info := locs[loc]
					if info == nil || (len(info.atomicWrites) == 0 && len(info.atomicReads) == 0) || info.guarded {
						continue
					}
					if st.isPreEscapePlainAccess(fn, ins, a, loc) {
						continue
					}
					if len(info.atomicWrites) > 0 {
						info.addrEscapes = append(info.addrEscapes, atomicAccess{
							pos:  posOf(ins, ins),
							fn:   fn,
							ins:  ins,
							addr: a,
						})
					}
					if callee != nil && st.summary(callee).writes(i) {
						info.plainWrites = append(info.plainWrites, atomicAccess{
							pos:   posOf(ins, ins),
							write: true,
							fn:    fn,
							ins:   ins,
							addr:  a,
						})
					}
				}
				return
			}

			// Non-atomic address escapes via Return or Send.
			switch x := ins.(type) {
			case *ssa.Return:
				for _, r := range x.Results {
					if loc, ok := resolveAtomicLoc(r, freeOrigins); ok {
						if info := locs[loc]; info != nil && len(info.atomicWrites) > 0 && !info.guarded {
							info.addrEscapes = append(info.addrEscapes, atomicAccess{
								pos:  posOf(ins, ins),
								fn:   fn,
								ins:  ins,
								addr: r,
							})
						}
					}
				}
			case *ssa.Send:
				if loc, ok := resolveAtomicLoc(x.X, freeOrigins); ok {
					if info := locs[loc]; info != nil && len(info.atomicWrites) > 0 && !info.guarded {
						info.addrEscapes = append(info.addrEscapes, atomicAccess{
							pos:  posOf(ins, ins),
							fn:   fn,
							ins:  ins,
							addr: x.X,
						})
					}
				}
			}
		})
	}

	// Pass 3: deterministically report mixed atomic/plain accesses.
	ordered := make([]atomicLoc, 0, len(locs))
	for l, info := range locs {
		if info.guarded {
			continue
		}
		if len(info.atomicWrites) > 0 {
			if len(info.plainReads) == 0 && len(info.plainWrites) == 0 {
				continue
			}
			ordered = append(ordered, l)
		} else if len(info.atomicReads) > 0 && len(info.plainWrites) > 0 {
			ordered = append(ordered, l)
		}
	}
	sort.Slice(ordered, func(i, j int) bool {
		if c := st.comparePos(ordered[i].pos(), ordered[j].pos()); c != 0 {
			return c < 0
		}
		if ordered[i].kind != ordered[j].kind {
			return ordered[i].kind < ordered[j].kind
		}
		return ordered[i].name() < ordered[j].name()
	})

	var cg *atomicCallGraph
	for _, loc := range ordered {
		info := locs[loc]
		hasWrites := len(info.atomicWrites) > 0

		// Filter plain reads that are proven safe under DCL mutex discipline or single-writer
		// serialization. Plain writes are never exempted because they race with atomic.Load*.
		plainReads := info.plainReads
		if hasWrites && len(plainReads) > 0 && len(info.addrEscapes) == 0 {
			if st.isUnexportedAtomicTarget(loc) {
				if gs == nil {
					gs = st.ensureGuardSummaries(fns)
				}
				plainReads = st.filterDCLPlainReads(gs, loc, info, plainReads)
			}
			if len(plainReads) > 0 && loc.kind == locField && !loc.field.Exported() && len(info.plainWrites) == 0 {
				if cg == nil {
					cg = st.buildAtomicCallGraph(fns)
				}
				plainReads = st.filterSingleWriterPlainReads(cg, info, plainReads)
			}
		}
		if len(plainReads) == 0 && len(info.plainWrites) == 0 {
			continue
		}

		var atomics []atomicAccess
		var relFmt, conflictVerb string
		if hasWrites {
			atomics = info.atomicWrites
			relFmt = "atomic write via %s here"
			conflictVerb = "written"
		} else {
			atomics = info.atomicReads
			relFmt = "atomic read via %s here"
			conflictVerb = "read"
		}
		sort.Slice(atomics, func(i, j int) bool {
			return st.comparePos(atomics[i].pos, atomics[j].pos) < 0
		})
		related := make([]analysis.RelatedInformation, 0, len(atomics))
		seenRel := map[token.Pos]bool{}
		for _, a := range atomics {
			if seenRel[a.pos] {
				continue
			}
			seenRel[a.pos] = true
			related = append(related, analysis.RelatedInformation{
				Pos:     a.pos,
				Message: fmt.Sprintf(relFmt, a.callee),
			})
		}

		// Deduplicate plain accesses per (file, line) for this location, upgrading read to write
		// when both occur on the same line (e.g. x++).
		type lineKey struct {
			file string
			line int
		}
		type lineFinding struct {
			pos   token.Pos
			write bool
		}
		byLine := map[lineKey]*lineFinding{}
		var lineOrder []lineKey
		addPlain := func(acc atomicAccess) {
			p := st.pass.Fset.Position(acc.pos)
			k := lineKey{p.Filename, p.Line}
			if f, ok := byLine[k]; ok {
				f.write = f.write || acc.write
				if st.comparePos(acc.pos, f.pos) < 0 {
					f.pos = acc.pos
				}
				return
			}
			byLine[k] = &lineFinding{pos: acc.pos, write: acc.write}
			lineOrder = append(lineOrder, k)
		}
		if hasWrites {
			for _, pr := range plainReads {
				addPlain(pr)
			}
		}
		for _, pw := range info.plainWrites {
			addPlain(pw)
		}
		sort.Slice(lineOrder, func(i, j int) bool {
			return st.comparePos(byLine[lineOrder[i]].pos, byLine[lineOrder[j]].pos) < 0
		})

		firstAtomic := atomics[0]
		for _, k := range lineOrder {
			f := byLine[k]
			verb := "read"
			if f.write {
				verb = "written"
			}
			st.reportRelated(f.pos, AtomicDiscipline, fmt.Sprintf(
				"%s is %s plainly here while also %s atomically via %s%s; use sync/atomic for all accesses",
				loc.name(), verb, conflictVerb, firstAtomic.callee, st.at(firstAtomic.pos)), related)
		}
	}
}

func (st *state) isUnexportedAtomicTarget(loc atomicLoc) bool {
	switch loc.kind {
	case locField:
		return loc.field != nil && !loc.field.Exported()
	case locGlobal:
		return loc.global != nil && loc.global.Object() != nil && !loc.global.Object().Exported()
	}
	return false
}

// canonicalMutexKey identifies a mutex across functions: either a struct-relative field path
// (global == nil, steps == ".0" etc. relative to the struct owning locField) or a package global
// mutex path (global != nil).
type canonicalMutexKey struct {
	global *ssa.Global
	steps  string
}

// heldCanonicalMutexes returns the set of canonical mutex keys held at >= needMode for acc,
// checking !runsLate (and !unlockedAfter for deferred calls, and rejecting *ssa.Go).
func (st *state) heldCanonicalMutexes(gs *guardState, loc atomicLoc, acc atomicAccess, needMode lockMode) (map[canonicalMutexKey]bool, bool) {
	if _, isGo := acc.ins.(*ssa.Go); isGo {
		return nil, false
	}
	before := st.locksOf(gs, acc.fn)
	ls, reach := before[acc.ins]
	if !reach {
		return nil, true // unreachable code: does not constrain intersection
	}
	var basePath guardPath
	var hasBase bool
	if loc.kind == locField {
		if fa := unwrapFieldAddr(acc.addr); fa != nil {
			basePath, hasBase = pathOf(fa.X)
		}
	}
	out := map[canonicalMutexKey]bool{}
	for p, mode := range ls {
		if mode < needMode {
			continue
		}
		if st.runsLate(gs, acc.fn, acc.ins, p) {
			continue
		}
		if d, isDefer := acc.ins.(*ssa.Defer); isDefer && st.unlockedAfter(gs, d, p) {
			continue
		}
		if g, ok := p.root.(*ssa.Global); ok {
			out[canonicalMutexKey{global: g, steps: p.steps}] = true
			continue
		}
		if loc.kind == locField && hasBase && p.root == basePath.root {
			if basePath.steps == "" && strings.HasPrefix(p.steps, ".") {
				out[canonicalMutexKey{steps: p.steps}] = true
			} else if basePath.steps != "" && strings.HasPrefix(p.steps, basePath.steps+".") {
				out[canonicalMutexKey{steps: strings.TrimPrefix(p.steps, basePath.steps)}] = true
			}
		}
	}
	return out, false
}

// filterDCLPlainReads exempts plain reads that hold at >= lockRead a mutex held at lockWrite by
// every atomic and plain write to loc (double-checked locking / sync.Once pattern).
func (st *state) filterDCLPlainReads(gs *guardState, loc atomicLoc, info *atomicLocInfo, reads []atomicAccess) []atomicAccess {
	var common map[canonicalMutexKey]bool
	first := true
	intersectWrite := func(w atomicAccess) bool {
		held, unreachable := st.heldCanonicalMutexes(gs, loc, w, lockWrite)
		if unreachable {
			return true
		}
		if len(held) == 0 {
			return false
		}
		if first {
			common = held
			first = false
			return true
		}
		for k := range common {
			if !held[k] {
				delete(common, k)
			}
		}
		return len(common) > 0
	}
	for _, aw := range info.atomicWrites {
		if !intersectWrite(aw) {
			return reads
		}
	}
	for _, pw := range info.plainWrites {
		if !intersectWrite(pw) {
			return reads
		}
	}
	if len(common) == 0 {
		return reads
	}
	out := make([]atomicAccess, 0, len(reads))
	for _, pr := range reads {
		held, unreachable := st.heldCanonicalMutexes(gs, loc, pr, lockRead)
		if unreachable {
			continue
		}
		exempt := false
		for k := range held {
			if common[k] {
				exempt = true
				break
			}
		}
		if !exempt {
			out = append(out, pr)
		}
	}
	return out
}

// atomicCallGraph is a lazily-built lightweight call/spawn graph over the package's functions
// used by filterSingleWriterPlainReads.
type atomicCallGraph struct {
	syncCallees     map[*ssa.Function][]*ssa.Function
	syncCallers     map[*ssa.Function][]*ssa.Function
	goTargets       map[*ssa.Function][]*ssa.Function // caller -> functions started by go/non-repeated spawn
	goSites         map[*ssa.Function][]ssa.Instruction
	repeatedTargets map[*ssa.Function]bool
	escaped         map[*ssa.Function]bool
}

func (st *state) buildAtomicCallGraph(fns []*ssa.Function) *atomicCallGraph {
	inPkg := make(map[*ssa.Function]bool, len(fns))
	for _, fn := range fns {
		inPkg[fn] = true
	}
	cg := &atomicCallGraph{
		syncCallees:     make(map[*ssa.Function][]*ssa.Function, len(fns)),
		syncCallers:     make(map[*ssa.Function][]*ssa.Function, len(fns)),
		goTargets:       make(map[*ssa.Function][]*ssa.Function),
		goSites:         make(map[*ssa.Function][]ssa.Instruction),
		repeatedTargets: make(map[*ssa.Function]bool),
		escaped:         make(map[*ssa.Function]bool),
	}
	addSync := func(caller, callee *ssa.Function) {
		if !inPkg[callee] {
			return
		}
		if !slices.Contains(cg.syncCallees[caller], callee) {
			cg.syncCallees[caller] = append(cg.syncCallees[caller], callee)
		}
		if !slices.Contains(cg.syncCallers[callee], caller) {
			cg.syncCallers[callee] = append(cg.syncCallers[callee], caller)
		}
	}
	addGo := func(caller, callee *ssa.Function, ins ssa.Instruction) {
		if !inPkg[callee] {
			return
		}
		if !slices.Contains(cg.goTargets[caller], callee) {
			cg.goTargets[caller] = append(cg.goTargets[caller], callee)
		}
		cg.goSites[callee] = append(cg.goSites[callee], ins)
	}
	for _, fn := range fns {
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			if sp, ok := st.spawnOf(fn, ins); ok {
				targets, _ := st.calledFunctions(fn, sp.fn)
				for _, t := range targets {
					if !inPkg[t.fn] {
						continue
					}
					if sp.Repeated {
						cg.repeatedTargets[t.fn] = true
					} else {
						addGo(fn, t.fn, ins)
					}
				}
				return
			}
			switch x := ins.(type) {
			case *ssa.Call:
				cc := x.Common()
				if cc.IsInvoke() {
					return
				}
				if callee := cc.StaticCallee(); callee != nil {
					addSync(fn, callee)
					return
				}
				targets, _ := st.calledFunctions(fn, cc.Value)
				for _, t := range targets {
					addSync(fn, t.fn)
				}
			case *ssa.Defer:
				cc := x.Common()
				if cc.IsInvoke() {
					return
				}
				if callee := cc.StaticCallee(); callee != nil {
					addSync(fn, callee)
					return
				}
				targets, _ := st.calledFunctions(fn, cc.Value)
				for _, t := range targets {
					addSync(fn, t.fn)
				}
			case *ssa.Store:
				if f, ok := x.Val.(*ssa.Function); ok && inPkg[f] {
					cg.escaped[f] = true
				}
			case *ssa.Return:
				for _, r := range x.Results {
					if f, ok := r.(*ssa.Function); ok && inPkg[f] {
						cg.escaped[f] = true
					}
				}
			}
		})
	}
	return cg
}

// syncReachableFrom returns all functions reachable from start via synchronous calls.
func (cg *atomicCallGraph) syncReachableFrom(start *ssa.Function) map[*ssa.Function]bool {
	seen := map[*ssa.Function]bool{start: true}
	queue := []*ssa.Function{start}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, nxt := range cg.syncCallees[cur] {
			if !seen[nxt] {
				seen[nxt] = true
				queue = append(queue, nxt)
			}
		}
	}
	return seen
}

// syncAncestorsOf returns all functions that can reach target via synchronous calls.
func (cg *atomicCallGraph) syncAncestorsOf(target *ssa.Function) map[*ssa.Function]bool {
	seen := map[*ssa.Function]bool{target: true}
	queue := []*ssa.Function{target}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, prev := range cg.syncCallers[cur] {
			if !seen[prev] {
				seen[prev] = true
				queue = append(queue, prev)
			}
		}
	}
	return seen
}

// filterSingleWriterPlainReads exempts plain reads on an unexported struct field (with zero plain
// writes and zero address escapes) when every atomic write to the field runs synchronously on the
// same single-writer goroutine path as the plain read with no concurrent go/handler spawn reaching
// any write.
func (st *state) filterSingleWriterPlainReads(cg *atomicCallGraph, info *atomicLocInfo, reads []atomicAccess) []atomicAccess {
	writeFns := map[*ssa.Function]bool{}
	for _, aw := range info.atomicWrites {
		if _, isGo := aw.ins.(*ssa.Go); isGo {
			return reads
		}
		writeFns[aw.fn] = true
	}

	// Collect all functions that can synchronously reach at least one writeFn.
	canReachWrite := map[*ssa.Function]bool{}
	for wf := range writeFns {
		for anc := range cg.syncAncestorsOf(wf) {
			canReachWrite[anc] = true
		}
	}
	// If any repeated handler can reach a write, no single-writer guarantee exists.
	for fn := range canReachWrite {
		if cg.repeatedTargets[fn] || cg.escaped[fn] {
			return reads
		}
	}

	isExportedFunc := func(fn *ssa.Function) bool {
		if fn.Parent() != nil {
			return false
		}
		obj, ok := fn.Object().(*types.Func)
		return ok && obj.Exported()
	}

	// Check whether a single-writer synchronous root covers pr.fn and all writeFns.
	isSingleWriterFor := func(pr atomicAccess) bool {
		fa := unwrapFieldAddr(pr.addr)
		if fa == nil {
			return false
		}
		prPath, ok := pathOf(fa.X)
		if !ok {
			return false
		}
		// Any atomic write in pr.fn itself must target the same receiver path.
		for _, aw := range info.atomicWrites {
			if aw.fn == pr.fn {
				awFA := unwrapFieldAddr(aw.addr)
				if awFA == nil {
					return false
				}
				awPath, ok := pathOf(awFA.X)
				if !ok || awPath != prPath {
					return false
				}
			}
		}

		// Find candidate synchronous ancestors of pr.fn that synchronously reach every writeFn.
		ancs := cg.syncAncestorsOf(pr.fn)
		for root := range ancs {
			if isExportedFunc(root) {
				continue
			}
			sub := cg.syncReachableFrom(root)
			coversAll := true
			for wf := range writeFns {
				if !sub[wf] {
					coversAll = false
					break
				}
			}
			if !coversAll {
				continue
			}
			// No go statement inside root's synchronous subtree may reach any writeFn.
			hasConcurrentSpawn := false
			for fn := range sub {
				for _, tgt := range cg.goTargets[fn] {
					if canReachWrite[tgt] {
						hasConcurrentSpawn = true
						break
					}
				}
				if hasConcurrentSpawn {
					break
				}
			}
			if hasConcurrentSpawn {
				continue
			}
			// No function outside root's synchronous subtree (except a single non-repeated spawn
			// of root itself) may reach writeFns.
			externalOK := true
			for wf := range writeFns {
				for anc := range cg.syncAncestorsOf(wf) {
					if sub[anc] {
						continue
					}
					// anc is outside sub: only allowed if anc reaches wf solely through root,
					// and is not exported/repeated.
					if !ancs[anc] {
						externalOK = false
						break
					}
				}
				if !externalOK {
					break
				}
			}
			if !externalOK {
				continue
			}
			// Count go sites targeting any function in sub that can reach a write.
			goCount := 0
			for fn := range sub {
				if !canReachWrite[fn] {
					continue
				}
				for _, site := range cg.goSites[fn] {
					// A go site targeting a non-root function inside sub means concurrent entry!
					if fn != root {
						externalOK = false
						break
					}
					goCount++
					_ = site
				}
				if !externalOK {
					break
				}
			}
			if !externalOK || goCount > 1 {
				continue
			}
			// If root is started by a go statement, it must not also have other callers.
			if goCount == 1 && len(cg.syncCallers[root]) > 0 {
				continue
			}
			return true
		}
		return false
	}

	out := make([]atomicAccess, 0, len(reads))
	for _, pr := range reads {
		if !isSingleWriterFor(pr) {
			out = append(out, pr)
		}
	}
	return out
}
