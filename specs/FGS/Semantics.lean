/-
  FeatherweightGoSree/Semantics.lean
  Small-step concurrent operational semantics for Featherweight GoSree.

  Models:
  - Heap locations with multi-word headers (2-word slice `(cap, len)` and
    2-word interface `(itab, dataTag)`) and two-step read/write accesses
    (`readHeader`/`readW1Continue`, `writeHeader`/`writeW1Continue`).
  - Goroutines with local environments, held mutex locksets, and active
    second-class borrow sets.
  - Channels (`chanSend`, `chanRecv`), mutex locksets (`lock`, `unlock`),
    and all five concurrent container families (`atomic.Pointer`,
    `atomic.Value`, `sync.Map`, `sync.Pool`, `context.WithValue`).
  - Formal `DataRace`, `TornHeader`, `HeaderSafe`, `Terminal`, and
    `BlockedOnSync` predicates.
-/

import FGS.Syntax

namespace FeatherweightGoSree

/-- Two-word machine header representation for modeling torn slice/interface headers.
    - For `.slice2Word`: `w0 = cap`, `w1 = len` (well-formed iff `w1 ≤ w0`).
    - For `.iface2Word`: `w0 = itab`, `w1 = dataTag` (well-formed iff `w0 = w1`).
    - For other types: arbitrary scalar/opaque words. -/
structure HeaderVal where
  w0 : Nat
  w1 : Nat
  deriving DecidableEq, Repr

/-- Multi-word header integrity predicate (no torn slice OOB or torn interface confusion). -/
def HeaderWellFormed : Ty → HeaderVal → Prop
  | .slice2Word, v => v.w1 ≤ v.w0
  | .iface2Word, v => v.w0 = v.w1
  | _,           _ => True

/-- A heap header is torn when its two machine words violate its type invariant. -/
def TornHeader (ty : Ty) (v : HeaderVal) : Prop :=
  ¬ HeaderWellFormed ty v

/-- Which word of a multi-word header is accessed in a small step. -/
inductive WordIdx where
  | word0
  | word1
  deriving DecidableEq, Repr

/-- Kind of memory access for data-race detection. -/
inductive AccessKind where
  | read
  | write
  deriving DecidableEq, Repr

/-- Observable memory access emitted by a small-step transition. -/
structure MemAccess where
  gid  : Gid
  loc  : Loc
  word : WordIdx
  kind : AccessKind
  deriving DecidableEq, Repr

/-- Ghost ownership state of a heap cell, maintained by the operational semantics
    to state and prove Capability-to-Heap Agreement and Data-Race-Freedom. -/
inductive OwnershipState where
  | uniqueOwner (g : Gid)
  | sharedImm
  | lockedBy (mu : MutexId)
  | inChannel (ch : ChanId)
  | inPool (cid : ContId)
  deriving DecidableEq, Repr

/-- A heap cell storing its type, current 2-word value, optional mid-write state,
    and ghost ownership state. -/
structure HeapCell where
  ty      : Ty
  val     : HeaderVal
  pending : Option (Gid × HeaderVal)
  owner   : OwnershipState
  deriving Repr

/-- Active local second-class borrow entry in a goroutine. -/
structure BorrowEntry where
  var : Var
  loc : Loc
  cap : Cap   -- `.mub` or `.rob`
  deriving DecidableEq, Repr

/-- Small-step instructions in Featherweight GoSree. -/
inductive Instr where
  | alloc            (dst : Var) (ty : Ty) (cap : Cap) (v : HeaderVal)
  | readHeader       (x : Var)
  | readW1Continue   (x : Var)
  | writeHeader      (x : Var) (v : HeaderVal)
  | writeW1Continue  (x : Var) (v : HeaderVal)
  | borrowMut        (dst : Var) (src : Var)
  | borrowImm        (dst : Var) (src : Var)
  | endBorrow        (b : Var)
  | lock             (mu : MutexId)
  | unlock           (mu : MutexId)
  | chanSend         (ch : ChanId) (x : Var)
  | chanRecv         (dst : Var) (ch : ChanId)
  | spawn            (arg : Option (Var × Var)) (body : List Instr)
  | containerPublish (family : ContainerFamily) (cid : ContId) (x : Var)
  | containerLoad    (family : ContainerFamily) (dst : Var) (cid : ContId)
  | containerPoolGet (dst : Var) (cid : ContId)
  deriving Repr

/-- Whether an instruction is a runtime-only second-half continuation of a 2-word access. -/
def Instr.isContinuation : Instr → Bool
  | .readW1Continue _    => true
  | .writeW1Continue _ _ => true
  | _                    => false

/-- Predicate: an instruction list contains no runtime-only continuation instructions. -/
def NoContinuations (code : List Instr) : Prop :=
  ∀ i ∈ code, i.isContinuation = false

/-- Runtime state of a single goroutine. -/
structure Goroutine where
  gid     : Gid
  code    : List Instr
  env     : Var → Option (Loc × Cap)
  locks   : List MutexId
  borrows : List BorrowEntry
  latched : Option (Loc × Nat)   -- latched word0 during two-step `readHeader`

/-- Runtime state of a typed Go channel. -/
structure ChanState where
  elemCap : Cap
  elemTy  : Ty
  queue   : List Loc

/-- Runtime state of a stdlib concurrent container (`atomic.Pointer`, `atomic.Value`,
    `sync.Map`, `sync.Pool`, `context.WithValue`). -/
structure ContainerState where
  family   : ContainerFamily
  elemTy   : Ty
  contents : List Loc

/-- Global concurrent machine configuration. -/
structure Config where
  nextLoc    : Nat
  nextGid    : Nat
  heap       : Loc → Option HeapCell
  goroutines : Gid → Option Goroutine
  channels   : ChanId → Option ChanState
  containers : ContId → Option ContainerState
  mutexes    : MutexId → Option Gid

/-- Helper to update a total function at one key. -/
def fnUpdate {α β : Type} [DecidableEq α] (f : α → β) (k : α) (v : β) : α → β :=
  fun x => if x = k then v else f x

@[simp] theorem fnUpdate_same {α β : Type} [DecidableEq α] (f : α → β) (k : α) (v : β) :
    fnUpdate f k v k = v := by
  simp [fnUpdate]

@[simp] theorem fnUpdate_ne {α β : Type} [DecidableEq α] (f : α → β) (k x : α) (v : β)
    (h : x ≠ k) : fnUpdate f k v x = f x := by
  simp [fnUpdate, h]

/-- Predicate: goroutine `g` has no active borrows targeting `loc`. -/
def NoActiveBorrowsFor (borrows : List BorrowEntry) (loc : Loc) : Prop :=
  ∀ b ∈ borrows, b.loc ≠ loc

/-- Predicate: goroutine `g` has no active mutable borrow targeting `loc`. -/
def NoActiveMutBorrowFor (borrows : List BorrowEntry) (loc : Loc) : Prop :=
  ∀ b ∈ borrows, b.loc = loc → b.cap ≠ .mub

/-- Initial ghost ownership state for a newly allocated heap cell. -/
def initOwnerForCap (g : Gid) : Cap → OwnershipState
  | .iso             => .uniqueOwner g
  | .imm             => .sharedImm
  | .mutexGuarded mu => .lockedBy mu
  | .mub             => .uniqueOwner g
  | .rob             => .uniqueOwner g

/-- Small-step concurrent operational semantics `Step cfg acc cfg'`. -/
inductive Step : Config → Option MemAccess → Config → Prop where
  | stepAlloc {cfg : Config} {g : Gid} {t : Goroutine} {dst : Var} {ty : Ty}
      {cap : Cap} {v : HeaderVal} {rest : List Instr} :
      cfg.goroutines g = some t →
      t.gid = g →
      t.code = .alloc dst ty cap v :: rest →
      Step cfg none { cfg with
        nextLoc := cfg.nextLoc + 1
        heap := fnUpdate cfg.heap cfg.nextLoc
          (some { ty := ty, val := v, pending := none, owner := initOwnerForCap g cap })
        goroutines := fnUpdate cfg.goroutines g
          (some { t with
            code := rest
            env := fnUpdate t.env dst (some (cfg.nextLoc, cap)) }) }

  | stepReadW0 {cfg : Config} {g : Gid} {t : Goroutine} {x : Var} {loc : Loc}
      {cap : Cap} {cell : HeapCell} {rest : List Instr} :
      cfg.goroutines g = some t →
      t.gid = g →
      t.code = .readHeader x :: rest →
      t.env x = some (loc, cap) →
      cfg.heap loc = some cell →
      Step cfg (some { gid := g, loc := loc, word := .word0, kind := .read }) { cfg with
        goroutines := fnUpdate cfg.goroutines g
          (some { t with
            code := .readW1Continue x :: rest
            latched := some (loc, cell.val.w0) }) }

  | stepReadW1 {cfg : Config} {g : Gid} {t : Goroutine} {x : Var} {loc : Loc}
      {cap : Cap} {cell : HeapCell} {rest : List Instr} :
      cfg.goroutines g = some t →
      t.gid = g →
      t.code = .readW1Continue x :: rest →
      t.env x = some (loc, cap) →
      cfg.heap loc = some cell →
      Step cfg (some { gid := g, loc := loc, word := .word1, kind := .read }) { cfg with
        goroutines := fnUpdate cfg.goroutines g
          (some { t with
            code := rest
            latched := none }) }

  | stepWriteW0 {cfg : Config} {g : Gid} {t : Goroutine} {x : Var} {loc : Loc}
      {cap : Cap} {cell : HeapCell} {v : HeaderVal} {rest : List Instr} :
      cfg.goroutines g = some t →
      t.gid = g →
      t.code = .writeHeader x v :: rest →
      t.env x = some (loc, cap) →
      cfg.heap loc = some cell →
      Step cfg (some { gid := g, loc := loc, word := .word0, kind := .write }) { cfg with
        heap := fnUpdate cfg.heap loc
          (some { cell with
            val := { cell.val with w0 := v.w0 }
            pending := some (g, v) })
        goroutines := fnUpdate cfg.goroutines g
          (some { t with code := .writeW1Continue x v :: rest }) }

  | stepWriteW1 {cfg : Config} {g : Gid} {t : Goroutine} {x : Var} {loc : Loc}
      {cap : Cap} {cell : HeapCell} {v : HeaderVal} {rest : List Instr} :
      cfg.goroutines g = some t →
      t.gid = g →
      t.code = .writeW1Continue x v :: rest →
      t.env x = some (loc, cap) →
      cfg.heap loc = some cell →
      Step cfg (some { gid := g, loc := loc, word := .word1, kind := .write }) { cfg with
        heap := fnUpdate cfg.heap loc
          (some { cell with
            val := { cell.val with w1 := v.w1 }
            pending := none })
        goroutines := fnUpdate cfg.goroutines g
          (some { t with code := rest }) }

  | stepBorrowMut {cfg : Config} {g : Gid} {t : Goroutine} {dst src : Var}
      {loc : Loc} {cap : Cap} {rest : List Instr} :
      cfg.goroutines g = some t →
      t.gid = g →
      t.code = .borrowMut dst src :: rest →
      t.env src = some (loc, cap) →
      Step cfg none { cfg with
        goroutines := fnUpdate cfg.goroutines g
          (some { t with
            code := rest
            env := fnUpdate t.env dst (some (loc, .mub))
            borrows := { var := dst, loc := loc, cap := .mub } :: t.borrows }) }

  | stepBorrowImm {cfg : Config} {g : Gid} {t : Goroutine} {dst src : Var}
      {loc : Loc} {cap : Cap} {rest : List Instr} :
      cfg.goroutines g = some t →
      t.gid = g →
      t.code = .borrowImm dst src :: rest →
      t.env src = some (loc, cap) →
      Step cfg none { cfg with
        goroutines := fnUpdate cfg.goroutines g
          (some { t with
            code := rest
            env := fnUpdate t.env dst (some (loc, .rob))
            borrows := { var := dst, loc := loc, cap := .rob } :: t.borrows }) }

  | stepEndBorrow {cfg : Config} {g : Gid} {t : Goroutine} {b : Var} {rest : List Instr} :
      cfg.goroutines g = some t →
      t.gid = g →
      t.code = .endBorrow b :: rest →
      Step cfg none { cfg with
        goroutines := fnUpdate cfg.goroutines g
          (some { t with
            code := rest
            env := fnUpdate t.env b none
            borrows := t.borrows.filter (fun e => e.var != b) }) }

  | stepLock {cfg : Config} {g : Gid} {t : Goroutine} {mu : MutexId} {rest : List Instr} :
      cfg.goroutines g = some t →
      t.gid = g →
      t.code = .lock mu :: rest →
      cfg.mutexes mu = none →
      Step cfg none { cfg with
        mutexes := fnUpdate cfg.mutexes mu (some g)
        goroutines := fnUpdate cfg.goroutines g
          (some { t with
            code := rest
            locks := mu :: t.locks }) }

  | stepUnlock {cfg : Config} {g : Gid} {t : Goroutine} {mu : MutexId} {rest : List Instr} :
      cfg.goroutines g = some t →
      t.gid = g →
      t.code = .unlock mu :: rest →
      cfg.mutexes mu = some g →
      Step cfg none { cfg with
        mutexes := fnUpdate cfg.mutexes mu none
        goroutines := fnUpdate cfg.goroutines g
          (some { t with
            code := rest
            locks := t.locks.filter (fun m => m != mu) }) }

  | stepChanSendIso {cfg : Config} {g : Gid} {t : Goroutine} {ch : ChanId} {x : Var}
      {loc : Loc} {cell : HeapCell} {cs : ChanState} {rest : List Instr} :
      cfg.goroutines g = some t →
      t.gid = g →
      t.code = .chanSend ch x :: rest →
      t.env x = some (loc, .iso) →
      cfg.heap loc = some cell →
      cfg.channels ch = some cs →
      Step cfg none { cfg with
        heap := fnUpdate cfg.heap loc (some { cell with owner := .inChannel ch })
        channels := fnUpdate cfg.channels ch (some { cs with queue := cs.queue ++ [loc] })
        goroutines := fnUpdate cfg.goroutines g
          (some { t with
            code := rest
            env := fnUpdate t.env x none }) }

  | stepChanSendShared {cfg : Config} {g : Gid} {t : Goroutine} {ch : ChanId} {x : Var}
      {loc : Loc} {cap : Cap} {cs : ChanState} {rest : List Instr} :
      cfg.goroutines g = some t →
      t.gid = g →
      t.code = .chanSend ch x :: rest →
      t.env x = some (loc, cap) →
      (cap = .imm ∨ ∃ mu, cap = .mutexGuarded mu) →
      cfg.channels ch = some cs →
      Step cfg none { cfg with
        channels := fnUpdate cfg.channels ch (some { cs with queue := cs.queue ++ [loc] })
        goroutines := fnUpdate cfg.goroutines g (some { t with code := rest }) }

  | stepChanRecvIso {cfg : Config} {g : Gid} {t : Goroutine} {dst : Var} {ch : ChanId}
      {loc : Loc} {cell : HeapCell} {cs : ChanState} {qrest : List Loc} {rest : List Instr} :
      cfg.goroutines g = some t →
      t.gid = g →
      t.code = .chanRecv dst ch :: rest →
      cfg.channels ch = some cs →
      cs.elemCap = .iso →
      cs.queue = loc :: qrest →
      cfg.heap loc = some cell →
      Step cfg none { cfg with
        heap := fnUpdate cfg.heap loc (some { cell with owner := .uniqueOwner g })
        channels := fnUpdate cfg.channels ch (some { cs with queue := qrest })
        goroutines := fnUpdate cfg.goroutines g
          (some { t with
            code := rest
            env := fnUpdate t.env dst (some (loc, .iso)) }) }

  | stepChanRecvShared {cfg : Config} {g : Gid} {t : Goroutine} {dst : Var} {ch : ChanId}
      {loc : Loc} {cs : ChanState} {qrest : List Loc} {rest : List Instr} :
      cfg.goroutines g = some t →
      t.gid = g →
      t.code = .chanRecv dst ch :: rest →
      cfg.channels ch = some cs →
      (cs.elemCap = .imm ∨ ∃ mu, cs.elemCap = .mutexGuarded mu) →
      cs.queue = loc :: qrest →
      Step cfg none { cfg with
        channels := fnUpdate cfg.channels ch (some { cs with queue := qrest })
        goroutines := fnUpdate cfg.goroutines g
          (some { t with
            code := rest
            env := fnUpdate t.env dst (some (loc, cs.elemCap)) }) }

  | stepSpawnNone {cfg : Config} {g : Gid} {t : Goroutine} {body rest : List Instr} :
      cfg.goroutines g = some t →
      t.gid = g →
      t.code = .spawn none body :: rest →
      Step cfg none { cfg with
        nextGid := cfg.nextGid + 1
        goroutines :=
          fnUpdate
            (fnUpdate cfg.goroutines g (some { t with code := rest }))
            cfg.nextGid
            (some { gid := cfg.nextGid, code := body, env := fun _ => none,
                    locks := [], borrows := [], latched := none }) }

  | stepSpawnIso {cfg : Config} {g : Gid} {t : Goroutine} {cVar pVar : Var}
      {loc : Loc} {cell : HeapCell} {body rest : List Instr} :
      cfg.goroutines g = some t →
      t.gid = g →
      t.code = .spawn (some (cVar, pVar)) body :: rest →
      t.env pVar = some (loc, .iso) →
      cfg.heap loc = some cell →
      Step cfg none { cfg with
        nextGid := cfg.nextGid + 1
        heap := fnUpdate cfg.heap loc (some { cell with owner := .uniqueOwner cfg.nextGid })
        goroutines :=
          fnUpdate
            (fnUpdate cfg.goroutines g
              (some { t with code := rest, env := fnUpdate t.env pVar none }))
            cfg.nextGid
            (some { gid := cfg.nextGid, code := body,
                    env := fnUpdate (fun _ => none) cVar (some (loc, .iso)),
                    locks := [], borrows := [], latched := none }) }

  | stepSpawnShared {cfg : Config} {g : Gid} {t : Goroutine} {cVar pVar : Var}
      {loc : Loc} {cap : Cap} {body rest : List Instr} :
      cfg.goroutines g = some t →
      t.gid = g →
      t.code = .spawn (some (cVar, pVar)) body :: rest →
      t.env pVar = some (loc, cap) →
      (cap = .imm ∨ ∃ mu, cap = .mutexGuarded mu) →
      Step cfg none { cfg with
        nextGid := cfg.nextGid + 1
        goroutines :=
          fnUpdate
            (fnUpdate cfg.goroutines g (some { t with code := rest }))
            cfg.nextGid
            (some { gid := cfg.nextGid, code := body,
                    env := fnUpdate (fun _ => none) cVar (some (loc, cap)),
                    locks := [], borrows := [], latched := none }) }

  | stepContainerPublishIso {cfg : Config} {g : Gid} {t : Goroutine}
      {family : ContainerFamily} {cid : ContId} {x : Var}
      {loc : Loc} {cell : HeapCell} {ct : ContainerState} {rest : List Instr} :
      cfg.goroutines g = some t →
      t.gid = g →
      t.code = .containerPublish family cid x :: rest →
      t.env x = some (loc, .iso) →
      cfg.heap loc = some cell →
      cfg.containers cid = some ct →
      ct.family = family →
      Step cfg none { cfg with
        heap := fnUpdate cfg.heap loc
          (some { cell with
            owner := if family == .syncPool then .inPool cid else .sharedImm })
        containers := fnUpdate cfg.containers cid
          (some { ct with contents := loc :: ct.contents })
        goroutines := fnUpdate cfg.goroutines g
          (some { t with
            code := rest
            env := fnUpdate t.env x none }) }

  | stepContainerPublishImm {cfg : Config} {g : Gid} {t : Goroutine}
      {family : ContainerFamily} {cid : ContId} {x : Var}
      {loc : Loc} {ct : ContainerState} {rest : List Instr} :
      cfg.goroutines g = some t →
      t.gid = g →
      t.code = .containerPublish family cid x :: rest →
      t.env x = some (loc, .imm) →
      cfg.containers cid = some ct →
      ct.family = family →
      family ≠ .syncPool →
      Step cfg none { cfg with
        containers := fnUpdate cfg.containers cid
          (some { ct with contents := loc :: ct.contents })
        goroutines := fnUpdate cfg.goroutines g (some { t with code := rest }) }

  | stepContainerLoad {cfg : Config} {g : Gid} {t : Goroutine}
      {family : ContainerFamily} {dst : Var} {cid : ContId}
      {loc : Loc} {ct : ContainerState} {crest : List Loc} {rest : List Instr} :
      cfg.goroutines g = some t →
      t.gid = g →
      t.code = .containerLoad family dst cid :: rest →
      cfg.containers cid = some ct →
      ct.family = family →
      family ≠ .syncPool →
      ct.contents = loc :: crest →
      Step cfg none { cfg with
        goroutines := fnUpdate cfg.goroutines g
          (some { t with
            code := rest
            env := fnUpdate t.env dst (some (loc, HookContainerLoadCap family ct.elemTy)) }) }

  | stepContainerPoolGet {cfg : Config} {g : Gid} {t : Goroutine}
      {dst : Var} {cid : ContId} {loc : Loc} {cell : HeapCell}
      {ct : ContainerState} {crest : List Loc} {rest : List Instr} :
      cfg.goroutines g = some t →
      t.gid = g →
      t.code = .containerPoolGet dst cid :: rest →
      cfg.containers cid = some ct →
      ct.family = .syncPool →
      ct.contents = loc :: crest →
      cfg.heap loc = some cell →
      Step cfg none { cfg with
        heap := fnUpdate cfg.heap loc (some { cell with owner := .uniqueOwner g })
        containers := fnUpdate cfg.containers cid (some { ct with contents := crest })
        goroutines := fnUpdate cfg.goroutines g
          (some { t with
            code := rest
            env := fnUpdate t.env dst (some (loc, HookPoolGetCap ct.elemTy)) }) }

/-- Reflexive-transitive closure of small-step execution. -/
inductive StepStar : Config → Config → Prop where
  | refl (cfg : Config) : StepStar cfg cfg
  | step {cfg1 cfg2 cfg3 : Config} {acc : Option MemAccess} :
      Step cfg1 acc cfg2 → StepStar cfg2 cfg3 → StepStar cfg1 cfg3

/-- An access `a` is enabled in `cfg` iff `cfg` can take a step emitting `some a`. -/
def EnabledAccess (cfg : Config) (a : MemAccess) : Prop :=
  ∃ cfg', Step cfg (some a) cfg'

/-- Formal Data Race definition: two distinct goroutines are simultaneously ready
    to access the same heap location, and at least one access is a write. -/
def DataRace (cfg : Config) : Prop :=
  ∃ a1 a2 : MemAccess,
    EnabledAccess cfg a1 ∧
    EnabledAccess cfg a2 ∧
    a1.gid ≠ a2.gid ∧
    a1.loc = a2.loc ∧
    (a1.kind = .write ∨ a2.kind = .write)

/-- Header safety: every quiescent heap cell has a well-formed 2-word header,
    and every goroutine completing a 2-word read observes a consistent latched `w0`. -/
def HeaderSafe (cfg : Config) : Prop :=
  (∀ loc cell, cfg.heap loc = some cell → cell.pending = none → HeaderWellFormed cell.ty cell.val) ∧
  (∀ g t x rest loc cap cell w0,
    cfg.goroutines g = some t →
    t.code = .readW1Continue x :: rest →
    t.env x = some (loc, cap) →
    t.latched = some (loc, w0) →
    cfg.heap loc = some cell →
    w0 = cell.val.w0 ∧ HeaderWellFormed cell.ty { w0 := w0, w1 := cell.val.w1 })

/-- All goroutines have completed execution. -/
def Terminal (cfg : Config) : Prop :=
  ∀ g t, cfg.goroutines g = some t → t.code = []

/-- At least one non-terminated goroutine is waiting on a synchronization primitive
    (a held mutex, an empty channel, or an empty container). -/
def BlockedOnSync (cfg : Config) : Prop :=
  ∃ g t, cfg.goroutines g = some t ∧
    ((∃ mu rest, t.code = .lock mu :: rest ∧ cfg.mutexes mu ≠ none) ∨
     (∃ dst ch rest cs, t.code = .chanRecv dst ch :: rest ∧ cfg.channels ch = some cs ∧ cs.queue = []) ∨
     (∃ fam dst cid rest ct, t.code = .containerLoad fam dst cid :: rest ∧ cfg.containers cid = some ct ∧ ct.contents = []) ∨
     (∃ dst cid rest ct, t.code = .containerPoolGet dst cid :: rest ∧ cfg.containers cid = some ct ∧ ct.contents = []))

end FeatherweightGoSree
