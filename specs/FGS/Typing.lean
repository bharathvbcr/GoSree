/-
  FeatherweightGoSree/Typing.lean
  Static capability, lockset, borrow, and container typing judgments plus
  the global well-formed configuration invariant (`WFConfig`).

  Formalizes typing rules for:
  - `iso` unique affine ownership and move invalidation
  - `mub` and `rob` second-class borrows (exclusivity, non-escape, owner write ban)
  - `imm` deep immutability
  - `mutexGuarded` locksets
  - All 5 concurrent container families (`atomic.Pointer`, `atomic.Value`,
    `sync.Map`, `sync.Pool`, `context.WithValue`)
-/

import FGS.Semantics

namespace FeatherweightGoSree

/-- Static environment maps variables to their `(Cap × Ty)`. -/
abbrev TyEnv := Var → Option (Cap × Ty)

/-- Static channel environment maps channel IDs to `(Cap × Ty)`. -/
abbrev ChanEnv := ChanId → Option (Cap × Ty)

/-- Static container environment maps container IDs to `(ContainerFamily × Ty)`. -/
abbrev ContEnv := ContId → Option (ContainerFamily × Ty)

/-- Static active borrow record: `(borrowVar, ownerVar, borrowCap)`. -/
structure StaticBorrow where
  bvar : Var
  ovar : Var
  bcap : Cap
  deriving DecidableEq, Repr

/-- Whether `v` is currently borrowed by any active borrow in `B`. -/
def NoStaticBorrows (B : List StaticBorrow) (v : Var) : Prop :=
  ∀ e ∈ B, e.ovar ≠ v

/-- Whether `v` has no active mutable borrow in `B`. -/
def NoStaticMutBorrow (B : List StaticBorrow) (v : Var) : Prop :=
  ∀ e ∈ B, e.ovar = v → e.bcap ≠ .mub

/-- Capability allows reading the pointed-to memory under lockset `L`. -/
def CapCanRead (c : Cap) (L : List MutexId) : Prop :=
  match c with
  | .iso             => True
  | .mub             => True
  | .rob             => True
  | .imm             => True
  | .mutexGuarded mu => mu ∈ L

/-- Capability allows writing the pointed-to memory under lockset `L`. -/
def CapCanWrite (c : Cap) (L : List MutexId) : Prop :=
  match c with
  | .iso             => True
  | .mub             => True
  | .rob             => False
  | .imm             => False
  | .mutexGuarded mu => mu ∈ L

/-- Static typing judgment for a sequence of instructions under `(Sc, Sk, Γ, L, B)`.
    - `Sc` : channel types
    - `Sk` : container types
    - `Γ`  : variable capability & type environment
    - `L`  : statically held mutex lockset
    - `B`  : statically active second-class borrows -/
inductive CodeTyped (Sc : ChanEnv) (Sk : ContEnv) :
    TyEnv → List MutexId → List StaticBorrow → List Instr → Prop where
  | nil {Γ L B} :
      CodeTyped Sc Sk Γ L B []

  | alloc {Γ L B dst ty cap v rest} :
      Γ dst = none →
      HeaderWellFormed ty v →
      (cap = .iso ∨ (cap = .imm ∧ DeeplyShareablePointee ty = true) ∨ ∃ mu, cap = .mutexGuarded mu) →
      CodeTyped Sc Sk (fnUpdate Γ dst (some (cap, ty))) L B rest →
      CodeTyped Sc Sk Γ L B (.alloc dst ty cap v :: rest)

  | readHeader {Γ L B x cap ty rest} :
      Γ x = some (cap, ty) →
      CapCanRead cap L →
      CodeTyped Sc Sk Γ L B rest →
      CodeTyped Sc Sk Γ L B (.readHeader x :: rest)

  | readW1Continue {Γ L B x cap ty rest} :
      Γ x = some (cap, ty) →
      CapCanRead cap L →
      CodeTyped Sc Sk Γ L B rest →
      CodeTyped Sc Sk Γ L B (.readW1Continue x :: rest)

  | writeHeader {Γ L B x cap ty v rest} :
      Γ x = some (cap, ty) →
      CapCanWrite cap L →
      NoStaticBorrows B x →
      HeaderWellFormed ty v →
      CodeTyped Sc Sk Γ L B rest →
      CodeTyped Sc Sk Γ L B (.writeHeader x v :: rest)

  | writeW1Continue {Γ L B x cap ty v rest} :
      Γ x = some (cap, ty) →
      CapCanWrite cap L →
      NoStaticBorrows B x →
      HeaderWellFormed ty v →
      CodeTyped Sc Sk Γ L B rest →
      CodeTyped Sc Sk Γ L B (.writeW1Continue x v :: rest)

  | borrowMut {Γ L B dst src ty rest} :
      Γ dst = none →
      Γ src = some (.iso, ty) →
      NoStaticBorrows B src →
      CodeTyped Sc Sk
        (fnUpdate Γ dst (some (.mub, ty))) L
        ({ bvar := dst, ovar := src, bcap := .mub } :: B)
        rest →
      CodeTyped Sc Sk Γ L B (.borrowMut dst src :: rest)

  | borrowImm {Γ L B dst src ty rest} :
      Γ dst = none →
      Γ src = some (.iso, ty) →
      NoStaticMutBorrow B src →
      CodeTyped Sc Sk
        (fnUpdate Γ dst (some (.rob, ty))) L
        ({ bvar := dst, ovar := src, bcap := .rob } :: B)
        rest →
      CodeTyped Sc Sk Γ L B (.borrowImm dst src :: rest)

  | endBorrow {Γ L B b cap ty rest} :
      Γ b = some (cap, ty) →
      (cap = .mub ∨ cap = .rob) →
      CodeTyped Sc Sk
        (fnUpdate Γ b none) L
        (B.filter (fun e => e.bvar != b))
        rest →
      CodeTyped Sc Sk Γ L B (.endBorrow b :: rest)

  | lock {Γ L B mu rest} :
      mu ∉ L →
      CodeTyped Sc Sk Γ (mu :: L) B rest →
      CodeTyped Sc Sk Γ L B (.lock mu :: rest)

  | unlock {Γ L B mu rest} :
      mu ∈ L →
      CodeTyped Sc Sk Γ (L.filter (fun m => m != mu)) B rest →
      CodeTyped Sc Sk Γ L B (.unlock mu :: rest)

  | chanSendIso {Γ L B ch x ty rest} :
      Γ x = some (.iso, ty) →
      Sc ch = some (.iso, ty) →
      NoStaticBorrows B x →
      CodeTyped Sc Sk (fnUpdate Γ x none) L B rest →
      CodeTyped Sc Sk Γ L B (.chanSend ch x :: rest)

  | chanSendShared {Γ L B ch x cap ty rest} :
      Γ x = some (cap, ty) →
      Sc ch = some (cap, ty) →
      (cap = .imm ∨ ∃ mu, cap = .mutexGuarded mu) →
      CodeTyped Sc Sk Γ L B rest →
      CodeTyped Sc Sk Γ L B (.chanSend ch x :: rest)

  | chanRecv {Γ L B dst ch cap ty rest} :
      Γ dst = none →
      Sc ch = some (cap, ty) →
      (cap = .iso ∨ cap = .imm ∨ ∃ mu, cap = .mutexGuarded mu) →
      CodeTyped Sc Sk (fnUpdate Γ dst (some (cap, ty))) L B rest →
      CodeTyped Sc Sk Γ L B (.chanRecv dst ch :: rest)

  | spawnNone {Γ L B body rest} :
      NoContinuations body →
      CodeTyped Sc Sk (fun _ => none) [] [] body →
      CodeTyped Sc Sk Γ L B rest →
      CodeTyped Sc Sk Γ L B (.spawn none body :: rest)

  | spawnIso {Γ L B cVar pVar ty body rest} :
      Γ pVar = some (.iso, ty) →
      NoStaticBorrows B pVar →
      NoContinuations body →
      CodeTyped Sc Sk (fnUpdate (fun _ => none) cVar (some (.iso, ty))) [] [] body →
      CodeTyped Sc Sk (fnUpdate Γ pVar none) L B rest →
      CodeTyped Sc Sk Γ L B (.spawn (some (cVar, pVar)) body :: rest)

  | spawnShared {Γ L B cVar pVar cap ty body rest} :
      Γ pVar = some (cap, ty) →
      (cap = .imm ∨ ∃ mu, cap = .mutexGuarded mu) →
      NoContinuations body →
      CodeTyped Sc Sk (fnUpdate (fun _ => none) cVar (some (cap, ty))) [] [] body →
      CodeTyped Sc Sk Γ L B rest →
      CodeTyped Sc Sk Γ L B (.spawn (some (cVar, pVar)) body :: rest)

  | containerPublishIso {Γ L B fam cid x ty rest} :
      Γ x = some (.iso, ty) →
      Sk cid = some (fam, ty) →
      HookContainerPublishOK fam .iso ty = true →
      NoStaticBorrows B x →
      CodeTyped Sc Sk (fnUpdate Γ x none) L B rest →
      CodeTyped Sc Sk Γ L B (.containerPublish fam cid x :: rest)

  | containerPublishImm {Γ L B fam cid x ty rest} :
      Γ x = some (.imm, ty) →
      Sk cid = some (fam, ty) →
      fam ≠ .syncPool →
      HookContainerPublishOK fam .imm ty = true →
      CodeTyped Sc Sk Γ L B rest →
      CodeTyped Sc Sk Γ L B (.containerPublish fam cid x :: rest)

  | containerLoad {Γ L B fam dst cid ty rest} :
      Γ dst = none →
      Sk cid = some (fam, ty) →
      fam ≠ .syncPool →
      CodeTyped Sc Sk (fnUpdate Γ dst (some (HookContainerLoadCap fam ty, ty))) L B rest →
      CodeTyped Sc Sk Γ L B (.containerLoad fam dst cid :: rest)

  | containerPoolGet {Γ L B dst cid ty rest} :
      Γ dst = none →
      Sk cid = some (.syncPool, ty) →
      CodeTyped Sc Sk (fnUpdate Γ dst (some (HookPoolGetCap ty, ty))) L B rest →
      CodeTyped Sc Sk Γ L B (.containerPoolGet dst cid :: rest)

/-- Capability-to-heap-ownership agreement for a single binding `(loc, cap)` held by goroutine `g`. -/
def CapMatchesOwner (g : Gid) (cap : Cap) (owner : OwnershipState) : Prop :=
  match cap with
  | .iso             => owner = .uniqueOwner g
  | .mub             => owner = .uniqueOwner g
  | .rob             => owner = .uniqueOwner g
  | .imm             => owner = .sharedImm
  | .mutexGuarded mu => owner = .lockedBy mu

/-- Extract static channel environment from a runtime configuration. -/
def cfgChanEnv (cfg : Config) : ChanEnv :=
  fun ch => (cfg.channels ch).map (fun cs => (cs.elemCap, cs.elemTy))

/-- Extract static container environment from a runtime configuration. -/
def cfgContEnv (cfg : Config) : ContEnv :=
  fun cid => (cfg.containers cid).map (fun ct => (ct.family, ct.elemTy))

/-- Extract static variable environment from a goroutine's runtime env and heap. -/
def goroutineTyEnv (cfg : Config) (t : Goroutine) : TyEnv :=
  fun v =>
    match t.env v with
    | none => none
    | some (loc, cap) => (cfg.heap loc).map (fun cell => (cap, cell.ty))

/-- Well-formedness invariant `WFConfig cfg` for Progress, Preservation, and Data-Race-Freedom. -/
structure WFConfig (cfg : Config) : Prop where
  /-- All allocated heap locations are strictly below `nextLoc`. -/
  heapBound :
    ∀ loc cell, cfg.heap loc = some cell → loc < cfg.nextLoc

  /-- All existing goroutine IDs are strictly below `nextGid`, and `t.gid = g`. -/
  gidBound :
    ∀ g t, cfg.goroutines g = some t → g < cfg.nextGid ∧ t.gid = g

  /-- Every variable binding in every goroutine points to an existing heap cell
      whose ownership state agrees with the binding's capability. -/
  envSound :
    ∀ g t x loc cap,
      cfg.goroutines g = some t →
      t.env x = some (loc, cap) →
      ∃ cell, cfg.heap loc = some cell ∧ CapMatchesOwner g cap cell.owner

  /-- Within a goroutine, an `.iso` binding is unique: any other variable pointing
      to the same location must be a tracked second-class borrow (`.mub` or `.rob`). -/
  isoUniqueInEnv :
    ∀ g t x y loc cap,
      cfg.goroutines g = some t →
      t.env x = some (loc, .iso) →
      t.env y = some (loc, cap) →
      y ≠ x →
      (cap = .mub ∨ cap = .rob) ∧ ∃ b ∈ t.borrows, b.var = y ∧ b.loc = loc

  /-- Lockset mutual exclusion agreement: every lock in `t.locks` is owned by `g` in `cfg.mutexes`. -/
  lockSound :
    ∀ g t mu,
      cfg.goroutines g = some t →
      mu ∈ t.locks →
      cfg.mutexes mu = some g

  /-- Channel queue soundness: every queued location exists in the heap and has
      ownership state matching the channel's element capability and type. -/
  chanSound :
    ∀ ch cs,
      cfg.channels ch = some cs →
      CanCrossGoroutine cs.elemCap = true ∧
      (cs.elemCap = .iso → cs.queue.Nodup) ∧
      ∀ loc ∈ cs.queue,
        ∃ cell, cfg.heap loc = some cell ∧
          cell.ty = cs.elemTy ∧
          (cs.elemCap = .iso → cell.owner = .inChannel ch ∧ cell.pending = none) ∧
          (cs.elemCap = .imm → cell.owner = .sharedImm ∧ cell.pending = none) ∧
          (∀ mu, cs.elemCap = .mutexGuarded mu → cell.owner = .lockedBy mu)

  /-- Container contents soundness: every stored location exists in the heap,
      is quiescent (`pending = none`), and has `.inPool cid` (for `sync.Pool`)
      or `.sharedImm` (for the other 4 container families). -/
  contSound :
    ∀ cid ct,
      cfg.containers cid = some ct →
      (ct.family = .syncPool → ct.contents.Nodup) ∧
      ∀ loc ∈ ct.contents,
        ∃ cell, cfg.heap loc = some cell ∧
          cell.ty = ct.elemTy ∧
          cell.pending = none ∧
          (ct.family = .syncPool → cell.owner = .inPool cid) ∧
          (ct.family ≠ .syncPool → cell.owner = .sharedImm)

  /-- Quiescent heap cells have well-formed 2-word headers; mid-write cells are
      exclusively owned or locked by the writing goroutine `g`, which is at `writeW1Continue`. -/
  heapHeaderWF :
    ∀ loc cell,
      cfg.heap loc = some cell →
      match cell.pending with
      | none => HeaderWellFormed cell.ty cell.val
      | some (g, target) =>
          HeaderWellFormed cell.ty target ∧
          cell.val.w0 = target.w0 ∧
          ∃ t x cap rest,
            cfg.goroutines g = some t ∧
            t.code = .writeW1Continue x target :: rest ∧
            t.env x = some (loc, cap) ∧
            CapCanWrite cap t.locks

  /-- Latched 2-word read consistency: if a goroutine is at `readW1Continue x`,
      its latched `w0` matches the heap cell's `w0` and the cell is quiescent. -/
  readLatchWF :
    ∀ g t x rest,
      cfg.goroutines g = some t →
      t.code = .readW1Continue x :: rest →
      ∃ loc cap cell w0,
        t.env x = some (loc, cap) ∧
        t.latched = some (loc, w0) ∧
        cfg.heap loc = some cell ∧
        cell.pending = none ∧
        w0 = cell.val.w0

  /-- Continuation instructions (`readW1Continue`, `writeW1Continue`) never appear
      in the tail of any goroutine's instruction stream. -/
  tailNoCont :
    ∀ g t instr rest,
      cfg.goroutines g = some t →
      t.code = instr :: rest →
      NoContinuations rest

  /-- Pending 2-word write consistency: if a goroutine is at `writeW1Continue x v`,
      the target heap cell has `pending = some (g, v)`. -/
  writePendingWF :
    ∀ g t x v rest,
      cfg.goroutines g = some t →
      t.code = .writeW1Continue x v :: rest →
      ∃ loc cap cell,
        t.env x = some (loc, cap) ∧
        cfg.heap loc = some cell ∧
        cell.pending = some (g, v)

  /-- Every goroutine's remaining instruction list is well-typed under its current
      environment, lockset, and a static borrow list `B` that tracks every active
      runtime borrow in `t.borrows`. -/
  codeTyped :
    ∀ g t,
      cfg.goroutines g = some t →
      ∃ B : List StaticBorrow,
        (∀ b ∈ t.borrows, ∃ e ∈ B, e.bvar = b.var ∧ t.env e.ovar = some (b.loc, .iso)) ∧
        CodeTyped (cfgChanEnv cfg) (cfgContEnv cfg) (goroutineTyEnv cfg t) t.locks B t.code

end FeatherweightGoSree
