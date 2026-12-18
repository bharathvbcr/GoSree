/-
  FeatherweightGoSree/Syntax.lean
  Core capabilities, types, container contracts, and conformance fixtures for GoSree.

  This module defines the single source of truth for:
  1. Reference capabilities (`Cap`): `iso`, `mub`, `rob`, `imm`, `mutexGuarded`.
  2. Abstract value/header types (`Ty`), distinguishing tearable 2-word headers.
  3. All five active stdlib concurrent container families (`atomic.Pointer`,
     `atomic.Value`, `sync.Map`, `sync.Pool`, `context.WithValue`) and the 17
     operation contracts exported to `passes/ownership/contracts_generated.go`.
  4. Shared positive and negative conformance test cases exported to
     `internal/formal/contracts_generated.go`.
-/

namespace FeatherweightGoSree

abbrev Var := Nat
abbrev Loc := Nat
abbrev Gid := Nat
abbrev MutexId := Nat
abbrev ChanId := Nat
abbrev ContId := Nat

/-- Reference capabilities in GoSree's permission lattice. -/
inductive Cap where
  | iso          : Cap              -- `\iso *T`: unique affine ownership (linearly consumed on move/publish)
  | mub          : Cap              -- `\mub *T`: second-class exclusive mutable borrow
  | rob          : Cap              -- `\rob *T`: second-class read-only borrow
  | imm          : Cap              -- `\imm *T`: transitively immutable, freely duplicable across goroutines
  | mutexGuarded : MutexId → Cap    -- guarded by static mutex identifier `mu`
  deriving DecidableEq, Repr

/-- Abstract heap/value layouts, distinguishing multi-word Go headers that can tear. -/
inductive Ty where
  | scalar     : Ty               -- single-word scalar value
  | slice2Word : Ty               -- `(cap, len)` 2-word slice header
  | iface2Word : Ty               -- `(itab, data)` 2-word interface header
  | rawMap     : Ty               -- unsynchronized runtime `hmap`
  | structImm  : List Ty → Ty     -- `//gosree:imm` struct whose fields are never mutated post-init
  | structMut  : List Ty → Ty     -- mutable struct
  | atomicPtr  : Ty → Ty          -- `sync/atomic.Pointer[T]`
  | atomicVal  : Ty               -- `sync/atomic.Value`
  | syncMap    : Ty               -- `sync.Map`
  | syncPool   : Ty               -- `sync.Pool`
  | ctxVal     : Ty               -- `context.Context` value store (`context.WithValue`)
  deriving Repr

mutual
  /-- Deep immutability / safe concurrent pointee predicate required by contracted hooks. -/
  def DeeplyShareablePointee : Ty → Bool
    | .scalar          => true
    | .slice2Word      => false
    | .iface2Word      => false
    | .rawMap          => false
    | .structImm fs    => DeeplyShareableFields fs
    | .structMut _     => false
    | .atomicPtr inner => DeeplyShareablePointee inner
    | .atomicVal       => true
    | .syncMap         => true
    | .syncPool        => true
    | .ctxVal          => true

  def DeeplyShareableFields : List Ty → Bool
    | []      => true
    | t :: ts => DeeplyShareablePointee t && DeeplyShareableFields ts
end

/-- Shareable capability predicate across goroutine spawn (`go f(...)`) and channel send. -/
def CanCrossGoroutine : Cap → Bool
  | .iso            => true   -- affine move: removed from parent Γ
  | .imm            => true   -- duplicable immutable capability
  | .mutexGuarded _ => true   -- synchronized by lock acquisition
  | .mub            => false  -- second-class borrow cannot escape to `go`
  | .rob            => false  -- second-class borrow cannot escape to `go`

/-- Whether a capability is a second-class stack-confined borrow (`mub` or `rob`). -/
def Cap.isBorrow : Cap → Bool
  | .mub => true
  | .rob => true
  | _    => false

/-- The five active standard-library concurrent container families verified by GoSree. -/
inductive ContainerFamily where
  | atomicPointer
  | atomicValue
  | syncMap
  | syncPool
  | contextWithValue
  deriving DecidableEq, Repr

def ContainerFamily.name : ContainerFamily → String
  | .atomicPointer    => "atomic.Pointer"
  | .atomicValue      => "atomic.Value"
  | .syncMap          => "sync.Map"
  | .syncPool         => "sync.Pool"
  | .contextWithValue => "context.WithValue"

/-- Formal container contract specification exported directly to Go (`passes/ownership`). -/
structure ContainerContractSpec where
  fullName           : String
  family             : ContainerFamily
  publishArgs        : List Nat
  what               : String
  freshResult        : Bool
  sharedReadOnlyLoad : Bool
  freezesToImm       : Bool
  displayName        : String
  deriving DecidableEq, Repr

/-- The 17 verified standard-library concurrent container contracts.
    This list is the canonical source of truth exported to
    `passes/ownership/contracts_generated.go` and `internal/formal/contracts_generated.go`. -/
def activeContracts : List ContainerContractSpec := [
  { fullName           := "(*sync/atomic.Pointer[T]).CompareAndSwap"
    family             := .atomicPointer
    publishArgs        := [2]
    what               := "published via (*sync/atomic.Pointer).CompareAndSwap"
    freshResult        := false
    sharedReadOnlyLoad := false
    freezesToImm       := true
    displayName        := "(*sync/atomic.Pointer).CompareAndSwap" },
  { fullName           := "(*sync/atomic.Pointer[T]).Load"
    family             := .atomicPointer
    publishArgs        := []
    what               := ""
    freshResult        := false
    sharedReadOnlyLoad := true
    freezesToImm       := false
    displayName        := "(*sync/atomic.Pointer).Load" },
  { fullName           := "(*sync/atomic.Pointer[T]).Store"
    family             := .atomicPointer
    publishArgs        := [1]
    what               := "published via (*sync/atomic.Pointer).Store"
    freshResult        := false
    sharedReadOnlyLoad := false
    freezesToImm       := true
    displayName        := "(*sync/atomic.Pointer).Store" },
  { fullName           := "(*sync/atomic.Pointer[T]).Swap"
    family             := .atomicPointer
    publishArgs        := [1]
    what               := "published via (*sync/atomic.Pointer).Swap"
    freshResult        := false
    sharedReadOnlyLoad := true
    freezesToImm       := true
    displayName        := "(*sync/atomic.Pointer).Swap" },
  { fullName           := "(*sync/atomic.Value).CompareAndSwap"
    family             := .atomicValue
    publishArgs        := [2]
    what               := "published via (*sync/atomic.Value).CompareAndSwap"
    freshResult        := false
    sharedReadOnlyLoad := false
    freezesToImm       := true
    displayName        := "(*sync/atomic.Value).CompareAndSwap" },
  { fullName           := "(*sync/atomic.Value).Load"
    family             := .atomicValue
    publishArgs        := []
    what               := ""
    freshResult        := false
    sharedReadOnlyLoad := true
    freezesToImm       := false
    displayName        := "(*sync/atomic.Value).Load" },
  { fullName           := "(*sync/atomic.Value).Store"
    family             := .atomicValue
    publishArgs        := [1]
    what               := "published via (*sync/atomic.Value).Store"
    freshResult        := false
    sharedReadOnlyLoad := false
    freezesToImm       := true
    displayName        := "(*sync/atomic.Value).Store" },
  { fullName           := "(*sync/atomic.Value).Swap"
    family             := .atomicValue
    publishArgs        := [1]
    what               := "published via (*sync/atomic.Value).Swap"
    freshResult        := false
    sharedReadOnlyLoad := true
    freezesToImm       := true
    displayName        := "(*sync/atomic.Value).Swap" },
  { fullName           := "(*sync.Map).CompareAndSwap"
    family             := .syncMap
    publishArgs        := [3]
    what               := "published via (*sync.Map).CompareAndSwap"
    freshResult        := false
    sharedReadOnlyLoad := false
    freezesToImm       := false
    displayName        := "(*sync.Map).CompareAndSwap" },
  { fullName           := "(*sync.Map).Load"
    family             := .syncMap
    publishArgs        := []
    what               := ""
    freshResult        := false
    sharedReadOnlyLoad := true
    freezesToImm       := false
    displayName        := "(*sync.Map).Load" },
  { fullName           := "(*sync.Map).LoadAndDelete"
    family             := .syncMap
    publishArgs        := []
    what               := ""
    freshResult        := false
    sharedReadOnlyLoad := true
    freezesToImm       := false
    displayName        := "(*sync.Map).LoadAndDelete" },
  { fullName           := "(*sync.Map).LoadOrStore"
    family             := .syncMap
    publishArgs        := [1, 2]
    what               := "published via (*sync.Map).LoadOrStore"
    freshResult        := false
    sharedReadOnlyLoad := true
    freezesToImm       := false
    displayName        := "(*sync.Map).LoadOrStore" },
  { fullName           := "(*sync.Map).Store"
    family             := .syncMap
    publishArgs        := [1, 2]
    what               := "published via (*sync.Map).Store"
    freshResult        := false
    sharedReadOnlyLoad := false
    freezesToImm       := false
    displayName        := "(*sync.Map).Store" },
  { fullName           := "(*sync.Map).Swap"
    family             := .syncMap
    publishArgs        := [1, 2]
    what               := "published via (*sync.Map).Swap"
    freshResult        := false
    sharedReadOnlyLoad := true
    freezesToImm       := false
    displayName        := "(*sync.Map).Swap" },
  { fullName           := "(*sync.Pool).Get"
    family             := .syncPool
    publishArgs        := []
    what               := ""
    freshResult        := true
    sharedReadOnlyLoad := false
    freezesToImm       := false
    displayName        := "(*sync.Pool).Get" },
  { fullName           := "(*sync.Pool).Put"
    family             := .syncPool
    publishArgs        := [1]
    what               := "returned to (*sync.Pool).Put"
    freshResult        := false
    sharedReadOnlyLoad := false
    freezesToImm       := false
    displayName        := "(*sync.Pool).Put" },
  { fullName           := "context.WithValue"
    family             := .contextWithValue
    publishArgs        := [1, 2]
    what               := "stored in shared context.Context via context.WithValue"
    freshResult        := false
    sharedReadOnlyLoad := false
    freezesToImm       := false
    displayName        := "context.WithValue" }
]

/-- Contracted publish hook for any container family:
    publishing a value requires unique `.iso` ownership (linearly consumed)
    or `.imm` deep immutability, never a second-class borrow (`.mub`/`.rob`).
    For `atomic.Pointer` and `atomic.Value` (`freezesToImm`), the pointee is
    frozen to `.imm` on load; for `sync.Pool`, unique `.iso` ownership is
    transferred in and checked out on `Get`. -/
def HookContainerPublishOK (family : ContainerFamily) (valCap : Cap) (pointeeTy : Ty) : Bool :=
  match family with
  | .syncPool =>
      valCap == .iso || valCap == .imm
  | .atomicPointer | .atomicValue | .syncMap | .contextWithValue =>
      (valCap == .iso || valCap == .imm) && DeeplyShareablePointee pointeeTy

/-- Contracted load hook for shared containers (`atomic.Pointer`, `atomic.Value`, `sync.Map`).
    Always yields `.imm` (read-only shared capability), NEVER `.mub`. -/
def HookContainerLoadCap (_family : ContainerFamily) (_pointeeTy : Ty) : Cap :=
  .imm

/-- Contracted checkout hook for `(*sync.Pool).Get`: yields fresh unique `.iso` ownership. -/
def HookPoolGetCap (_pointeeTy : Ty) : Cap :=
  .iso

/-- Backward-compatible alias for `(*atomic.Pointer[T]).Store` hook. -/
def HookAtomicStoreOK (valCap : Cap) (pointeeTy : Ty) : Bool :=
  HookContainerPublishOK .atomicPointer valCap pointeeTy

/-- Backward-compatible alias for `(*atomic.Pointer[T]).Load` hook. -/
def HookAtomicLoadCap (pointeeTy : Ty) : Cap :=
  HookContainerLoadCap .atomicPointer pointeeTy

/-- Analyzer target for conformance fixtures. -/
inductive AnalyzerPass where
  | ownership
  | borrow
  deriving DecidableEq, Repr

def AnalyzerPass.name : AnalyzerPass → String
  | .ownership => "ownership"
  | .borrow    => "borrow"

/-- A conformance test fixture exported from Lean 4 to verify Go analyzer alignment. -/
structure ConformanceCase where
  id           : String
  pass         : AnalyzerPass
  category     : String
  description  : String
  expectClean  : Bool
  expectedCode : String   -- empty when expectClean = true; e.g. "SAFE003", "SAFE005", "SAFE009", "CAP003", "BORROW002"
  deriving DecidableEq, Repr

/-- Canonical positive and negative conformance fixtures exported from Lean 4.
    `passes/ownership/conformance_test.go` and `passes/borrow/conformance_test.go`
    execute the real Go analyzers on each case and assert exact agreement. -/
def conformanceCases : List ConformanceCase := [
  -- iso moves
  { id := "iso_chan_send_valid", pass := .ownership, category := "iso",
    description := "Fresh iso value sent on channel and not used afterward",
    expectClean := true, expectedCode := "" },
  { id := "iso_chan_send_use_after_move", pass := .ownership, category := "iso",
    description := "Iso value used after channel send violates SAFE003",
    expectClean := false, expectedCode := "SAFE003" },
  { id := "iso_spawn_use_after_move", pass := .ownership, category := "iso",
    description := "Iso value used after goroutine spawn violates SAFE003",
    expectClean := false, expectedCode := "SAFE003" },
  -- imm deep immutability
  { id := "imm_struct_share_valid", pass := .ownership, category := "imm",
    description := "Verified //gosree:imm struct shared across goroutines",
    expectClean := true, expectedCode := "" },
  { id := "imm_struct_mutate_rejected", pass := .ownership, category := "imm",
    description := "Mutating a //gosree:imm struct field violates SAFE005",
    expectClean := false, expectedCode := "SAFE005" },
  -- mutexGuarded locksets
  { id := "mutex_guarded_locked_valid", pass := .ownership, category := "mutexGuarded",
    description := "Accessing //gosree:guarded_by field while holding mutex",
    expectClean := true, expectedCode := "" },
  { id := "mutex_guarded_unlocked_rejected", pass := .ownership, category := "mutexGuarded",
    description := "Accessing //gosree:guarded_by field without holding mutex violates SAFE009",
    expectClean := false, expectedCode := "SAFE009" },
  -- mub / rob second-class borrows (ownership CAP003 + borrow BORROW001-003)
  { id := "borrow_mub_sequential_valid", pass := .borrow, category := "mub",
    description := "Sequential mutable borrows separated by NLL last use",
    expectClean := true, expectedCode := "" },
  { id := "borrow_rob_shared_valid", pass := .borrow, category := "rob",
    description := "Multiple concurrent read-only borrows of the same owner",
    expectClean := true, expectedCode := "" },
  { id := "borrow_mub_conflict_rejected", pass := .borrow, category := "mub",
    description := "Simultaneous mutable borrows violate BORROW002",
    expectClean := false, expectedCode := "BORROW002" },
  { id := "borrow_mub_rob_conflict_rejected", pass := .borrow, category := "rob",
    description := "Mutable borrow while read-only borrow is live violates BORROW002",
    expectClean := false, expectedCode := "BORROW002" },
  { id := "borrow_owner_write_while_borrowed_rejected", pass := .borrow, category := "mub",
    description := "Mutating owner while borrow is active violates BORROW003",
    expectClean := false, expectedCode := "BORROW003" },
  { id := "borrow_struct_escape_rejected", pass := .borrow, category := "mub",
    description := "Storing second-class borrow in global/heap struct violates BORROW001",
    expectClean := false, expectedCode := "BORROW001" },
  { id := "borrow_goroutine_escape_rejected", pass := .ownership, category := "mub",
    description := "Passing second-class borrow to goroutine violates CAP003",
    expectClean := false, expectedCode := "CAP003" },
  -- Container family 1: atomic.Pointer
  { id := "atomic_pointer_store_load_valid", pass := .ownership, category := "atomic.Pointer",
    description := "Publishing fresh value via atomic.Pointer.Store and reading via Load",
    expectClean := true, expectedCode := "" },
  { id := "atomic_pointer_use_after_store_rejected", pass := .ownership, category := "atomic.Pointer",
    description := "Mutating value after atomic.Pointer.Store violates SAFE003",
    expectClean := false, expectedCode := "SAFE003" },
  { id := "atomic_pointer_mutate_loaded_rejected", pass := .ownership, category := "atomic.Pointer",
    description := "Mutating value returned by atomic.Pointer.Load violates SAFE005",
    expectClean := false, expectedCode := "SAFE005" },
  -- Container family 2: atomic.Value
  { id := "atomic_value_store_load_valid", pass := .ownership, category := "atomic.Value",
    description := "Publishing fresh value via atomic.Value.Store and reading via Load",
    expectClean := true, expectedCode := "" },
  { id := "atomic_value_use_after_store_rejected", pass := .ownership, category := "atomic.Value",
    description := "Using value after atomic.Value.Store violates SAFE003",
    expectClean := false, expectedCode := "SAFE003" },
  { id := "atomic_value_mutate_loaded_rejected", pass := .ownership, category := "atomic.Value",
    description := "Mutating value returned by atomic.Value.Load violates SAFE005",
    expectClean := false, expectedCode := "SAFE005" },
  -- Container family 3: sync.Map
  { id := "sync_map_store_load_valid", pass := .ownership, category := "sync.Map",
    description := "Publishing fresh value via sync.Map.Store and reading via Load",
    expectClean := true, expectedCode := "" },
  { id := "sync_map_use_after_store_rejected", pass := .ownership, category := "sync.Map",
    description := "Using value after sync.Map.Store violates SAFE003",
    expectClean := false, expectedCode := "SAFE003" },
  { id := "sync_map_mutate_loaded_rejected", pass := .ownership, category := "sync.Map",
    description := "Mutating value returned by sync.Map.Load violates SAFE005",
    expectClean := false, expectedCode := "SAFE005" },
  -- Container family 4: sync.Pool
  { id := "sync_pool_put_get_valid", pass := .ownership, category := "sync.Pool",
    description := "Returning value via sync.Pool.Put and checking out fresh value via Get",
    expectClean := true, expectedCode := "" },
  { id := "sync_pool_use_after_put_rejected", pass := .ownership, category := "sync.Pool",
    description := "Using value after sync.Pool.Put violates SAFE003",
    expectClean := false, expectedCode := "SAFE003" },
  -- Container family 5: context.WithValue
  { id := "context_with_value_valid", pass := .ownership, category := "context.WithValue",
    description := "Storing fresh value via context.WithValue without subsequent mutation",
    expectClean := true, expectedCode := "" },
  { id := "context_with_value_use_after_store_rejected", pass := .ownership, category := "context.WithValue",
    description := "Using value after context.WithValue violates SAFE003",
    expectClean := false, expectedCode := "SAFE003" }
]

end FeatherweightGoSree
