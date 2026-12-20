package ownership

import (
	"fmt"
	"go/token"
	"go/types"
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

// isAtomicPtrReadCall reports whether callee is a sync/atomic pointer-read function.
func isAtomicPtrReadCall(fn *ssa.Function) bool {
	op, _ := atomicPtrOp(fn)
	return op == atomicOpRead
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
	hasAtomicWrite := false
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
			if op != atomicOpNone {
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
				if op == atomicOpWrite {
					info.atomicWrites = append(info.atomicWrites, acc)
					hasAtomicWrite = true
				} else {
					info.atomicReads = append(info.atomicReads, acc)
				}
				if _, guarded := st.slotOf(addr); guarded {
					info.guarded = true
				}
				return
			}
			// Propagate atomic writes through intra-package and cross-package helper summaries
			// (FuncFact.AtomicWrites).
			args := st.atomicWriteCallArgs(fn, cc)
			if len(args) == 0 {
				return
			}
			calleeStr := "atomic helper"
			if callee := cc.StaticCallee(); callee != nil {
				calleeStr = calleeName(callee)
			}
			for _, addr := range args {
				loc, ok := resolveAtomicLoc(addr, freeOrigins)
				if !ok {
					continue
				}
				info := getLoc(loc)
				info.atomicWrites = append(info.atomicWrites, atomicAccess{
					pos:    posOf(ins, ins),
					callee: calleeStr,
					write:  true,
					fn:     fn,
					ins:    ins,
					addr:   addr,
				})
				hasAtomicWrite = true
				if _, guarded := st.slotOf(addr); guarded {
					info.guarded = true
				}
			}
		})
	}
	if !hasAtomicWrite {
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
			if s.known && before[aw.ins][s.muPath] >= lockWrite {
				continue
			}
			where := "the function"
			if aw.fn.Parent() == nil {
				where = aw.fn.Name()
			}
			st.report(aw.pos, GuardViolation, fmt.Sprintf(
				"%s is guarded by %s but is written atomically via %s here without holding it (lock %s, or mark %s //gosree:holds %s)",
				s.name(), s.mu.Name(), aw.callee, s.mu.Name(), where, s.mu.Name()))
		}
	}

	// Pass 2: for non-guarded locations with at least one non-init atomic write, collect all
	// non-init-only plain reads, plain writes, and non-atomic address escapes.
	for _, fn := range fns {
		if len(fn.Blocks) == 0 || initOnly[fn] {
			continue
		}
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			// Plain writes (Store, MapUpdate, delete/clear/copy/append).
			if w, ok := writeOf(ins); ok {
				if loc, ok := resolveAtomicLoc(w.addr, freeOrigins); ok {
					if info := locs[loc]; info != nil && len(info.atomicWrites) > 0 && !info.guarded {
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

			// Non-atomic calls passing the address of an atomically written location.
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
					if info == nil || len(info.atomicWrites) == 0 || info.guarded {
						continue
					}
					if st.isPreEscapePlainAccess(fn, ins, a, loc) {
						continue
					}
					info.addrEscapes = append(info.addrEscapes, atomicAccess{
						pos:  posOf(ins, ins),
						fn:   fn,
						ins:  ins,
						addr: a,
					})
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
		if info.guarded || len(info.atomicWrites) == 0 {
			continue
		}
		if len(info.plainReads) == 0 && len(info.plainWrites) == 0 {
			continue
		}
		ordered = append(ordered, l)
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

	var cells map[ssa.Value]*ssa.Alloc
	for _, loc := range ordered {
		info := locs[loc]
		if gs == nil {
			gs = st.ensureGuardSummaries(fns)
		}
		if cells == nil {
			cells = localCellOrigins(fns)
		}
		commonWriteLocks := st.commonAtomicWriteLocks(gs, cells, info.atomicWrites, info.plainWrites)
		sort.Slice(info.atomicWrites, func(i, j int) bool {
			return st.comparePos(info.atomicWrites[i].pos, info.atomicWrites[j].pos) < 0
		})
		related := make([]analysis.RelatedInformation, 0, len(info.atomicWrites))
		seenRel := map[token.Pos]bool{}
		for _, aw := range info.atomicWrites {
			if seenRel[aw.pos] {
				continue
			}
			seenRel[aw.pos] = true
			related = append(related, analysis.RelatedInformation{
				Pos:     aw.pos,
				Message: fmt.Sprintf("atomic write via %s here", aw.callee),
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
		for _, pr := range info.plainReads {
			if len(commonWriteLocks) > 0 && st.holdsCommonSyncLock(gs, cells, pr, lockRead, commonWriteLocks) {
				continue
			}
			addPlain(pr)
		}
		for _, pw := range info.plainWrites {
			if len(commonWriteLocks) > 0 && st.holdsCommonSyncLock(gs, cells, pw, lockWrite, commonWriteLocks) {
				continue
			}
			addPlain(pw)
		}
		if len(lineOrder) == 0 {
			continue
		}
		sort.Slice(lineOrder, func(i, j int) bool {
			return st.comparePos(byLine[lineOrder[i]].pos, byLine[lineOrder[j]].pos) < 0
		})

		firstAtomic := info.atomicWrites[0]
		for _, k := range lineOrder {
			f := byLine[k]
			verb := "read"
			if f.write {
				verb = "written"
			}
			st.reportRelated(f.pos, AtomicDiscipline, fmt.Sprintf(
				"%s is %s plainly here while also written atomically via %s%s; use sync/atomic for all accesses",
				loc.name(), verb, firstAtomic.callee, st.at(firstAtomic.pos)), related)
		}
	}
}

func atomicAccessBase(addr ssa.Value) ssa.Value {
	if fa := unwrapFieldAddr(addr); fa != nil {
		return fa.X
	}
	return nil
}

// commonAtomicWriteLocks computes the intersection of mutexes held in lockWrite mode across all
// non-exempt writes (atomic and plain) to a location. When non-empty, plain accesses holding one
// of these mutexes participate in a valid hybrid mutex-plus-atomic pattern.
func (st *state) commonAtomicWriteLocks(gs *guardState, cells map[ssa.Value]*ssa.Alloc, atomicWrites, plainWrites []atomicAccess) map[syncLockKey]bool {
	var common map[syncLockKey]bool
	visit := func(accs []atomicAccess) bool {
		for _, w := range accs {
			before := st.locksOf(gs, w.fn)
			held := heldSyncLocks(before[w.ins], atomicAccessBase(w.addr), cells)
			if common == nil {
				common = map[syncLockKey]bool{}
				for lk, m := range held {
					if m >= lockWrite {
						common[lk] = true
					}
				}
			} else {
				for lk := range common {
					if held[lk] < lockWrite {
						delete(common, lk)
					}
				}
			}
			if len(common) == 0 {
				return false
			}
		}
		return true
	}
	if !visit(atomicWrites) || !visit(plainWrites) {
		return nil
	}
	return common
}

func (st *state) holdsCommonSyncLock(gs *guardState, cells map[ssa.Value]*ssa.Alloc, acc atomicAccess, need lockMode, common map[syncLockKey]bool) bool {
	before := st.locksOf(gs, acc.fn)
	held := heldSyncLocks(before[acc.ins], atomicAccessBase(acc.addr), cells)
	for lk := range common {
		if held[lk] >= need {
			return true
		}
	}
	return false
}
