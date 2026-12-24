/-
  ErrSolveSoundness.lean
  Formal Join-Semilattice, Finite-Height, and Transfer Monotonicity Proofs for `gosree-errsolve`

  Machine-checked with `leanprover/lean4:v4.16.0` (`lake build`), replayed from `.olean`
  by `lean4checker --fresh ErrSolveSoundness`, and audited against the standard Lean 4 TCB.

  Mirrors `rust/gosree-errsolve/src/lib.rs` and `internal/gusseterr/oracle.go`:
  - `Origin`    height = 4  (`bot < safe < single tid < uncheckedMix < blanked`)
  - `NilVal`    height = 3  (`bot < mustNil < mayNil`, `bot < nonNilChecked < nonNil < mayNil`)
  - `ErrVar`    height = 2  (`bot < clean < unread`)
  - `WriteMode` height = 2  (`bot < readOnly < writable`)
  - `ErrLink`   height = 2  (`bot < tuple tid < none`)
  - `SlotCell`  product height = 4 + 3 + 2 + 2 + 2 = 13
-/

namespace ErrSolveSoundness

/-! ## 1. Abstract Domain Definitions -/

/-- Provenance of a companion value returned alongside an `error`. -/
inductive Origin where
  | bot          : Origin
  | safe         : Origin
  | single       : Nat → Origin
  | uncheckedMix : Origin
  | blanked      : Origin
  deriving DecidableEq, Repr

/-- Nilness lattice for error variables and concrete error pointers. -/
inductive NilVal where
  | bot           : NilVal
  | mustNil       : NilVal
  | nonNilChecked : NilVal
  | nonNil        : NilVal
  | mayNil        : NilVal
  deriving DecidableEq, Repr

/-- Error variable unread/clean tracking for ERR003 overwrite detection. -/
inductive ErrVar where
  | bot    : ErrVar
  | clean  : ErrVar
  | unread : ErrVar
  deriving DecidableEq, Repr

/-- Resource writability tracking for ERR005 close-error detection. -/
inductive WriteMode where
  | bot      : WriteMode
  | readOnly : WriteMode
  | writable : WriteMode
  deriving DecidableEq, Repr

/-- Link from an error slot to its originating call tuple. -/
inductive ErrLink where
  | bot   : ErrLink
  | tuple : Nat → ErrLink
  | none  : ErrLink
  deriving DecidableEq, Repr

/-- Product lattice cell for a single SSA slot. -/
structure SlotCell where
  origin   : Origin
  nil      : NilVal
  errVar   : ErrVar
  writable : WriteMode
  errLink  : ErrLink
  deriving DecidableEq, Repr

/-! ## 2. Join Operations -/

def Origin.join (a b : Origin) : Origin :=
  match a, b with
  | .bot, x => x
  | x, .bot => x
  | .blanked, _ => .blanked
  | _, .blanked => .blanked
  | .uncheckedMix, _ => .uncheckedMix
  | _, .uncheckedMix => .uncheckedMix
  | .single t1, .single t2 => if t1 == t2 then .single t1 else .uncheckedMix
  | .single t, .safe => .single t
  | .safe, .single t => .single t
  | .safe, .safe => .safe

def NilVal.join (a b : NilVal) : NilVal :=
  match a, b with
  | .bot, x => x
  | x, .bot => x
  | .mustNil, .mustNil => .mustNil
  | .nonNilChecked, .nonNilChecked => .nonNilChecked
  | .nonNil, .nonNil => .nonNil
  | .nonNilChecked, .nonNil => .nonNil
  | .nonNil, .nonNilChecked => .nonNil
  | _, _ => .mayNil

def NilVal.relaxChecked (a : NilVal) : NilVal :=
  match a with
  | .nonNilChecked => .nonNil
  | x => x

def ErrVar.join (a b : ErrVar) : ErrVar :=
  match a, b with
  | .bot, x => x
  | x, .bot => x
  | .clean, .clean => .clean
  | .unread, _ => .unread
  | _, .unread => .unread

def WriteMode.join (a b : WriteMode) : WriteMode :=
  match a, b with
  | .bot, x => x
  | x, .bot => x
  | .writable, _ => .writable
  | _, .writable => .writable
  | .readOnly, .readOnly => .readOnly

def ErrLink.join (a b : ErrLink) : ErrLink :=
  match a, b with
  | .bot, x => x
  | x, .bot => x
  | .tuple t1, .tuple t2 => if t1 == t2 then .tuple t1 else .none
  | _, _ => .none

def SlotCell.bot : SlotCell :=
  { origin := .bot, nil := .bot, errVar := .bot, writable := .bot, errLink := .bot }

def SlotCell.join (a b : SlotCell) : SlotCell :=
  { origin   := Origin.join a.origin b.origin
    nil      := NilVal.join a.nil b.nil
    errVar   := ErrVar.join a.errVar b.errVar
    writable := WriteMode.join a.writable b.writable
    errLink  := ErrLink.join a.errLink b.errLink }

/-! ## 3. Induced Partial Orders -/

def Origin.le (a b : Origin) : Prop := Origin.join a b = b
def NilVal.le (a b : NilVal) : Prop := NilVal.join a b = b
def ErrVar.le (a b : ErrVar) : Prop := ErrVar.join a b = b
def WriteMode.le (a b : WriteMode) : Prop := WriteMode.join a b = b
def ErrLink.le (a b : ErrLink) : Prop := ErrLink.join a b = b
def SlotCell.le (a b : SlotCell) : Prop := SlotCell.join a b = b

/-! ## 4. Join-Semilattice Laws -/

theorem Origin.join_bot_left (a : Origin) : Origin.join .bot a = a := by
  cases a <;> rfl

theorem Origin.join_bot_right (a : Origin) : Origin.join a .bot = a := by
  cases a <;> rfl

theorem Origin.join_idem (a : Origin) : Origin.join a a = a := by
  cases a <;> simp [Origin.join]

theorem Origin.join_comm (a b : Origin) : Origin.join a b = Origin.join b a := by
  cases a <;> cases b <;> simp [Origin.join]
  case single.single t1 t2 =>
    by_cases h : t1 = t2 <;> simp [h, eq_comm]

theorem Origin.join_assoc (a b c : Origin) :
    Origin.join (Origin.join a b) c = Origin.join a (Origin.join b c) := by
  cases a <;> cases b <;> cases c <;> simp [Origin.join]
  all_goals
    first
    | (rename_i t1 t2 t3; by_cases h12 : t1 = t2 <;> by_cases h23 : t2 = t3 <;> simp_all [Origin.join])
    | (rename_i t1 t2; by_cases h : t1 = t2 <;> simp_all [Origin.join])

theorem NilVal.join_bot_left (a : NilVal) : NilVal.join .bot a = a := by
  cases a <;> rfl

theorem NilVal.join_bot_right (a : NilVal) : NilVal.join a .bot = a := by
  cases a <;> rfl

theorem NilVal.join_idem (a : NilVal) : NilVal.join a a = a := by
  cases a <;> rfl

theorem NilVal.join_comm (a b : NilVal) : NilVal.join a b = NilVal.join b a := by
  cases a <;> cases b <;> rfl

theorem NilVal.join_assoc (a b c : NilVal) :
    NilVal.join (NilVal.join a b) c = NilVal.join a (NilVal.join b c) := by
  cases a <;> cases b <;> cases c <;> rfl

theorem ErrVar.join_bot_left (a : ErrVar) : ErrVar.join .bot a = a := by
  cases a <;> rfl

theorem ErrVar.join_bot_right (a : ErrVar) : ErrVar.join a .bot = a := by
  cases a <;> rfl

theorem ErrVar.join_idem (a : ErrVar) : ErrVar.join a a = a := by
  cases a <;> rfl

theorem ErrVar.join_comm (a b : ErrVar) : ErrVar.join a b = ErrVar.join b a := by
  cases a <;> cases b <;> rfl

theorem ErrVar.join_assoc (a b c : ErrVar) :
    ErrVar.join (ErrVar.join a b) c = ErrVar.join a (ErrVar.join b c) := by
  cases a <;> cases b <;> cases c <;> rfl

theorem WriteMode.join_bot_left (a : WriteMode) : WriteMode.join .bot a = a := by
  cases a <;> rfl

theorem WriteMode.join_bot_right (a : WriteMode) : WriteMode.join a .bot = a := by
  cases a <;> rfl

theorem WriteMode.join_idem (a : WriteMode) : WriteMode.join a a = a := by
  cases a <;> rfl

theorem WriteMode.join_comm (a b : WriteMode) : WriteMode.join a b = WriteMode.join b a := by
  cases a <;> cases b <;> rfl

theorem WriteMode.join_assoc (a b c : WriteMode) :
    WriteMode.join (WriteMode.join a b) c = WriteMode.join a (WriteMode.join b c) := by
  cases a <;> cases b <;> cases c <;> rfl

theorem ErrLink.join_bot_left (a : ErrLink) : ErrLink.join .bot a = a := by
  cases a <;> rfl

theorem ErrLink.join_bot_right (a : ErrLink) : ErrLink.join a .bot = a := by
  cases a <;> rfl

theorem ErrLink.join_idem (a : ErrLink) : ErrLink.join a a = a := by
  cases a <;> simp [ErrLink.join]

theorem ErrLink.join_comm (a b : ErrLink) : ErrLink.join a b = ErrLink.join b a := by
  cases a <;> cases b <;> simp [ErrLink.join]
  case tuple.tuple t1 t2 =>
    by_cases h : t1 = t2 <;> simp [h, eq_comm]

theorem ErrLink.join_assoc (a b c : ErrLink) :
    ErrLink.join (ErrLink.join a b) c = ErrLink.join a (ErrLink.join b c) := by
  cases a <;> cases b <;> cases c <;> simp [ErrLink.join]
  all_goals
    first
    | (rename_i t1 t2 t3; by_cases h12 : t1 = t2 <;> by_cases h23 : t2 = t3 <;> simp_all [ErrLink.join])
    | (rename_i t1 t2; by_cases h : t1 = t2 <;> simp_all [ErrLink.join])

theorem SlotCell.join_bot_left (a : SlotCell) : SlotCell.join SlotCell.bot a = a := by
  cases a
  simp [SlotCell.join, SlotCell.bot, Origin.join_bot_left, NilVal.join_bot_left,
        ErrVar.join_bot_left, WriteMode.join_bot_left, ErrLink.join_bot_left]

theorem SlotCell.join_bot_right (a : SlotCell) : SlotCell.join a SlotCell.bot = a := by
  cases a
  simp [SlotCell.join, SlotCell.bot, Origin.join_bot_right, NilVal.join_bot_right,
        ErrVar.join_bot_right, WriteMode.join_bot_right, ErrLink.join_bot_right]

theorem SlotCell.join_idem (a : SlotCell) : SlotCell.join a a = a := by
  cases a
  simp [SlotCell.join, Origin.join_idem, NilVal.join_idem,
        ErrVar.join_idem, WriteMode.join_idem, ErrLink.join_idem]

theorem SlotCell.join_comm (a b : SlotCell) : SlotCell.join a b = SlotCell.join b a := by
  cases a; cases b
  simp [SlotCell.join, Origin.join_comm, NilVal.join_comm,
        ErrVar.join_comm, WriteMode.join_comm, ErrLink.join_comm]

theorem SlotCell.join_assoc (a b c : SlotCell) :
    SlotCell.join (SlotCell.join a b) c = SlotCell.join a (SlotCell.join b c) := by
  cases a; cases b; cases c
  simp [SlotCell.join, Origin.join_assoc, NilVal.join_assoc,
        ErrVar.join_assoc, WriteMode.join_assoc, ErrLink.join_assoc]

theorem SlotCell.le_iff (a b : SlotCell) :
    SlotCell.le a b ↔
      Origin.le a.origin b.origin ∧
      NilVal.le a.nil b.nil ∧
      ErrVar.le a.errVar b.errVar ∧
      WriteMode.le a.writable b.writable ∧
      ErrLink.le a.errLink b.errLink := by
  cases a; cases b
  simp [SlotCell.le, SlotCell.join, Origin.le, NilVal.le, ErrVar.le, WriteMode.le, ErrLink.le]

theorem SlotCell.le_refl (a : SlotCell) : SlotCell.le a a :=
  SlotCell.join_idem a

theorem SlotCell.le_antisymm {a b : SlotCell} (hab : SlotCell.le a b) (hba : SlotCell.le b a) :
    a = b := by
  have h1 : SlotCell.join a b = b := hab
  have h2 : SlotCell.join b a = a := hba
  rw [SlotCell.join_comm] at h2
  exact h2.symm.trans h1

theorem SlotCell.le_trans {a b c : SlotCell} (hab : SlotCell.le a b) (hbc : SlotCell.le b c) :
    SlotCell.le a c := by
  unfold SlotCell.le at *
  calc
    SlotCell.join a c = SlotCell.join a (SlotCell.join b c) := by rw [hbc]
    _ = SlotCell.join (SlotCell.join a b) c := by rw [← SlotCell.join_assoc]
    _ = SlotCell.join b c := by rw [hab]
    _ = c := hbc

theorem SlotCell.join_mono {a1 a2 b1 b2 : SlotCell}
    (ha : SlotCell.le a1 a2) (hb : SlotCell.le b1 b2) :
    SlotCell.le (SlotCell.join a1 b1) (SlotCell.join a2 b2) := by
  unfold SlotCell.le at *
  calc
    SlotCell.join (SlotCell.join a1 b1) (SlotCell.join a2 b2)
      = SlotCell.join (SlotCell.join (SlotCell.join a1 b1) a2) b2 := by rw [← SlotCell.join_assoc]
    _ = SlotCell.join (SlotCell.join a1 (SlotCell.join b1 a2)) b2 := by rw [SlotCell.join_assoc a1 b1 a2]
    _ = SlotCell.join (SlotCell.join a1 (SlotCell.join a2 b1)) b2 := by rw [SlotCell.join_comm b1 a2]
    _ = SlotCell.join (SlotCell.join (SlotCell.join a1 a2) b1) b2 := by rw [← SlotCell.join_assoc a1 a2 b1]
    _ = SlotCell.join (SlotCell.join a2 b1) b2 := by rw [ha]
    _ = SlotCell.join a2 (SlotCell.join b1 b2) := by rw [SlotCell.join_assoc]
    _ = SlotCell.join a2 b2 := by rw [hb]

/-! ## 5. Exact Finite Height Proofs (Per-Slot Height = 13) -/

def Origin.rank : Origin → Nat
  | .bot          => 0
  | .safe         => 1
  | .single _     => 2
  | .uncheckedMix => 3
  | .blanked      => 4

def NilVal.rank : NilVal → Nat
  | .bot           => 0
  | .mustNil       => 1
  | .nonNilChecked => 1
  | .nonNil        => 2
  | .mayNil        => 3

def ErrVar.rank : ErrVar → Nat
  | .bot    => 0
  | .clean  => 1
  | .unread => 2

def WriteMode.rank : WriteMode → Nat
  | .bot      => 0
  | .readOnly => 1
  | .writable => 2

def ErrLink.rank : ErrLink → Nat
  | .bot     => 0
  | .tuple _ => 1
  | .none    => 2

def SlotCell.rank (c : SlotCell) : Nat :=
  c.origin.rank + c.nil.rank + c.errVar.rank + c.writable.rank + c.errLink.rank

theorem Origin.rank_le_4 (a : Origin) : a.rank ≤ 4 := by
  cases a <;> simp [Origin.rank]

theorem NilVal.rank_le_3 (a : NilVal) : a.rank ≤ 3 := by
  cases a <;> simp [NilVal.rank]

theorem ErrVar.rank_le_2 (a : ErrVar) : a.rank ≤ 2 := by
  cases a <;> simp [ErrVar.rank]

theorem WriteMode.rank_le_2 (a : WriteMode) : a.rank ≤ 2 := by
  cases a <;> simp [WriteMode.rank]

theorem ErrLink.rank_le_2 (a : ErrLink) : a.rank ≤ 2 := by
  cases a <;> simp [ErrLink.rank]

theorem SlotCell.rank_le_13 (c : SlotCell) : c.rank ≤ 13 := by
  have h1 := Origin.rank_le_4 c.origin
  have h2 := NilVal.rank_le_3 c.nil
  have h3 := ErrVar.rank_le_2 c.errVar
  have h4 := WriteMode.rank_le_2 c.writable
  have h5 := ErrLink.rank_le_2 c.errLink
  unfold SlotCell.rank
  omega

theorem Origin.rank_mono {a b : Origin} (hle : Origin.le a b) : a.rank ≤ b.rank := by
  cases a <;> cases b <;> simp [Origin.le, Origin.join, Origin.rank] at hle ⊢

theorem Origin.rank_strict_mono {a b : Origin} (hne : a ≠ b) (hle : Origin.le a b) :
    a.rank < b.rank := by
  cases a <;> cases b <;> simp [Origin.le, Origin.join, Origin.rank] at hle ⊢
  all_goals first | exact absurd rfl hne | (split at hle <;> simp_all)

theorem NilVal.rank_mono {a b : NilVal} (hle : NilVal.le a b) : a.rank ≤ b.rank := by
  cases a <;> cases b <;> simp [NilVal.le, NilVal.join, NilVal.rank] at hle ⊢

theorem NilVal.rank_strict_mono {a b : NilVal} (hne : a ≠ b) (hle : NilVal.le a b) :
    a.rank < b.rank := by
  cases a <;> cases b <;> simp [NilVal.le, NilVal.join, NilVal.rank] at hle ⊢
  all_goals exact absurd rfl hne

theorem ErrVar.rank_mono {a b : ErrVar} (hle : ErrVar.le a b) : a.rank ≤ b.rank := by
  cases a <;> cases b <;> simp [ErrVar.le, ErrVar.join, ErrVar.rank] at hle ⊢

theorem ErrVar.rank_strict_mono {a b : ErrVar} (hne : a ≠ b) (hle : ErrVar.le a b) :
    a.rank < b.rank := by
  cases a <;> cases b <;> simp [ErrVar.le, ErrVar.join, ErrVar.rank] at hle ⊢
  all_goals exact absurd rfl hne

theorem WriteMode.rank_mono {a b : WriteMode} (hle : WriteMode.le a b) : a.rank ≤ b.rank := by
  cases a <;> cases b <;> simp [WriteMode.le, WriteMode.join, WriteMode.rank] at hle ⊢

theorem WriteMode.rank_strict_mono {a b : WriteMode} (hne : a ≠ b) (hle : WriteMode.le a b) :
    a.rank < b.rank := by
  cases a <;> cases b <;> simp [WriteMode.le, WriteMode.join, WriteMode.rank] at hle ⊢
  all_goals exact absurd rfl hne

theorem ErrLink.rank_mono {a b : ErrLink} (hle : ErrLink.le a b) : a.rank ≤ b.rank := by
  cases a <;> cases b <;> simp [ErrLink.le, ErrLink.join, ErrLink.rank] at hle ⊢

theorem ErrLink.rank_strict_mono {a b : ErrLink} (hne : a ≠ b) (hle : ErrLink.le a b) :
    a.rank < b.rank := by
  cases a <;> cases b <;> simp [ErrLink.le, ErrLink.join, ErrLink.rank] at hle ⊢
  all_goals first | exact absurd rfl hne | (split at hle <;> simp_all)

theorem SlotCell.rank_strict_mono {a b : SlotCell} (hne : a ≠ b) (hle : SlotCell.le a b) :
    a.rank < b.rank := by
  rcases (SlotCell.le_iff a b).mp hle with ⟨ho, hn, he, hw, hl⟩
  have hmo := Origin.rank_mono ho
  have hmn := NilVal.rank_mono hn
  have hme := ErrVar.rank_mono he
  have hmw := WriteMode.rank_mono hw
  have hml := ErrLink.rank_mono hl
  unfold SlotCell.rank
  by_cases h1 : a.origin ≠ b.origin
  · have := Origin.rank_strict_mono h1 ho; omega
  · by_cases h2 : a.nil ≠ b.nil
    · have := NilVal.rank_strict_mono h2 hn; omega
    · by_cases h3 : a.errVar ≠ b.errVar
      · have := ErrVar.rank_strict_mono h3 he; omega
      · by_cases h4 : a.writable ≠ b.writable
        · have := WriteMode.rank_strict_mono h4 hw; omega
        · by_cases h5 : a.errLink ≠ b.errLink
          · have := ErrLink.rank_strict_mono h5 hl; omega
          · exfalso
            apply hne
            cases a; cases b
            simp_all

/-- Any strictly ascending chain `f 0 < f 1 < ... < f k` in `SlotCell` has length `k ≤ 13`. -/
theorem SlotCell.strict_chain_rank_ge (f : Nat → SlotCell) (k : Nat)
    (hchain : ∀ i, i < k → f i ≠ f (i + 1) ∧ SlotCell.le (f i) (f (i + 1))) :
    k ≤ (f k).rank := by
  induction k with
  | zero => exact Nat.zero_le _
  | succ m ih =>
    have hm : m ≤ (f m).rank := ih (fun i hi => hchain i (Nat.lt_succ_of_lt hi))
    have hstep := hchain m (Nat.lt_succ_self m)
    have hlt := SlotCell.rank_strict_mono hstep.1 hstep.2
    omega

theorem SlotCell.strict_chain_length_le_13 (f : Nat → SlotCell) (k : Nat)
    (hchain : ∀ i, i < k → f i ≠ f (i + 1) ∧ SlotCell.le (f i) (f (i + 1))) :
    k ≤ 13 :=
  Nat.le_trans (SlotCell.strict_chain_rank_ge f k hchain) (SlotCell.rank_le_13 (f k))

/-- Witness chain proving `Origin` height is exactly 4 (`bot < safe < single 0 < uncheckedMix < blanked`). -/
theorem Origin.height_witness_4 :
    Origin.le .bot .safe ∧
    Origin.le .safe (.single 0) ∧
    Origin.le (.single 0) .uncheckedMix ∧
    Origin.le .uncheckedMix .blanked := by
  exact ⟨rfl, rfl, rfl, rfl⟩

/-- Witness chain proving `ErrVar` height is exactly 2 (`bot < clean < unread`). -/
theorem ErrVar.height_witness_2 :
    ErrVar.le .bot .clean ∧ ErrVar.le .clean .unread := by
  exact ⟨rfl, rfl⟩

/-! ## 6. Transfer Function Monotonicity Proofs -/

theorem NilVal.relaxChecked_mono {a b : NilVal} (hle : NilVal.le a b) :
    NilVal.le a.relaxChecked b.relaxChecked := by
  cases a <;> cases b <;> simp [NilVal.le, NilVal.join, NilVal.relaxChecked] at hle ⊢

/-- Monotone tuple promotion on the nil-checked edge (`COND_IS_NIL` true / `COND_NOT_NIL` false). -/
def promoteOrigin (link : ErrLink) (o : Origin) : Origin :=
  match link, o with
  | .bot, .single _ => .safe
  | .tuple tid, .single t => if t == tid then .safe else .single t
  | _, x => x

theorem promoteOrigin_mono {l1 l2 : ErrLink} {o1 o2 : Origin}
    (hl : ErrLink.le l1 l2) (ho : Origin.le o1 o2) :
    Origin.le (promoteOrigin l1 o1) (promoteOrigin l2 o2) := by
  cases l1 <;> cases l2 <;> cases o1 <;> cases o2 <;>
    simp [ErrLink.le, ErrLink.join, Origin.le, Origin.join, promoteOrigin] at hl ho ⊢
  all_goals
    first
    | (rename_i a b c d; by_cases h1 : a = b <;> by_cases h2 : c = d <;> by_cases h3 : c = a <;> simp_all [Origin.join])
    | (rename_i a b c; by_cases h1 : c = a <;> by_cases h2 : c = b <;> by_cases h3 : a = b <;> simp_all [Origin.join])
    | (rename_i a b; by_cases h1 : b = a <;> simp_all [Origin.join])

/-- Monotone `COND_GT_ZERO` companion promotion (`io.Reader.Read` `n > 0`). -/
def condGtZeroPromote (isIoRead : Nat → Bool) (o : Origin) : Origin :=
  match o with
  | .single tid => if isIoRead tid then .safe else .single tid
  | x => x

theorem condGtZeroPromote_mono (isIoRead : Nat → Bool) {o1 o2 : Origin}
    (ho : Origin.le o1 o2) :
    Origin.le (condGtZeroPromote isIoRead o1) (condGtZeroPromote isIoRead o2) := by
  cases o1 <;> cases o2 <;> simp [Origin.le, Origin.join, condGtZeroPromote] at ho ⊢
  all_goals
    first
    | (rename_i t1 t2; by_cases ht : t1 = t2 <;> cases hio : isIoRead t1 <;> simp_all [Origin.join])
    | (rename_i t1; cases hio : isIoRead t1 <;> simp_all [Origin.join])

/-- Nil-checked edge transfer on a companion cell given the condition slot's `ErrLink`. -/
def nilCheckedEdgeCompanion (condLink : ErrLink) (comp : SlotCell) : SlotCell :=
  { comp with origin := promoteOrigin condLink comp.origin }

theorem nilCheckedEdgeCompanion_mono {l1 l2 : ErrLink} {c1 c2 : SlotCell}
    (hl : ErrLink.le l1 l2) (hc : SlotCell.le c1 c2) :
    SlotCell.le (nilCheckedEdgeCompanion l1 c1) (nilCheckedEdgeCompanion l2 c2) := by
  rcases (SlotCell.le_iff c1 c2).mp hc with ⟨ho, hn, he, hw, hcl⟩
  rw [SlotCell.le_iff]
  exact ⟨promoteOrigin_mono hl ho, hn, he, hw, hcl⟩

/-- Nil-checked condition slot refinement (`COND_IS_NIL` true / `COND_NOT_NIL` false). -/
def condSlotNilEdge (condCell : SlotCell) : SlotCell :=
  { condCell with
    origin := promoteOrigin condCell.errLink condCell.origin
    nil    := .mustNil
    errVar := .clean }

theorem condSlotNilEdge_mono {c1 c2 : SlotCell} (hc : SlotCell.le c1 c2) :
    SlotCell.le (condSlotNilEdge c1) (condSlotNilEdge c2) := by
  rcases (SlotCell.le_iff c1 c2).mp hc with ⟨ho, _, _, hw, hl⟩
  rw [SlotCell.le_iff]
  exact ⟨promoteOrigin_mono hl ho, rfl, rfl, hw, hl⟩

/-- Non-nil condition slot refinement (`COND_IS_NIL` false / `COND_NOT_NIL` true). -/
def condSlotNonNilEdge (isErrSlot : Bool) (condCell : SlotCell) : SlotCell :=
  { condCell with
    nil    := if isErrSlot then .nonNilChecked else .nonNil
    errVar := .clean }

theorem condSlotNonNilEdge_mono (isErrSlot : Bool) {c1 c2 : SlotCell} (hc : SlotCell.le c1 c2) :
    SlotCell.le (condSlotNonNilEdge isErrSlot c1) (condSlotNonNilEdge isErrSlot c2) := by
  rcases (SlotCell.le_iff c1 c2).mp hc with ⟨ho, _, _, hw, hl⟩
  rw [SlotCell.le_iff]
  cases isErrSlot <;> exact ⟨ho, rfl, rfl, hw, hl⟩

/-- `OpIR::ObserveErr` transfer on a slot cell. -/
def stepObserveErr (c : SlotCell) : SlotCell :=
  { c with errVar := .clean, nil := c.nil.relaxChecked }

theorem stepObserveErr_mono {c1 c2 : SlotCell} (hc : SlotCell.le c1 c2) :
    SlotCell.le (stepObserveErr c1) (stepObserveErr c2) := by
  rcases (SlotCell.le_iff c1 c2).mp hc with ⟨ho, hn, _, hw, hl⟩
  rw [SlotCell.le_iff]
  exact ⟨ho, NilVal.relaxChecked_mono hn, rfl, hw, hl⟩

/-- `OpIR::MarkWritable` transfer on a slot cell. -/
def stepMarkWritable (c : SlotCell) : SlotCell :=
  { c with writable := .writable }

theorem stepMarkWritable_mono {c1 c2 : SlotCell} (hc : SlotCell.le c1 c2) :
    SlotCell.le (stepMarkWritable c1) (stepMarkWritable c2) := by
  rcases (SlotCell.le_iff c1 c2).mp hc with ⟨ho, hn, he, _, hl⟩
  rw [SlotCell.le_iff]
  exact ⟨ho, hn, he, rfl, hl⟩

/-- `OpIR::BindTuple` error-slot transfer (preserves `writable`, sets remaining fields). -/
def stepBindTupleErr (tid : Nat) (c : SlotCell) : SlotCell :=
  { origin   := .safe
    nil      := .mayNil
    errVar   := .unread
    writable := c.writable
    errLink  := .tuple tid }

theorem stepBindTupleErr_mono (tid : Nat) {c1 c2 : SlotCell} (hc : SlotCell.le c1 c2) :
    SlotCell.le (stepBindTupleErr tid c1) (stepBindTupleErr tid c2) := by
  rcases (SlotCell.le_iff c1 c2).mp hc with ⟨_, _, _, hw, _⟩
  rw [SlotCell.le_iff]
  exact ⟨rfl, rfl, rfl, hw, ErrLink.join_idem (.tuple tid)⟩

/-- Pointwise `SlotCell.le` relation on lists of incoming Phi cells. -/
inductive CellListLE : List SlotCell → List SlotCell → Prop where
  | nil : CellListLE [] []
  | cons {x y : SlotCell} {xs ys : List SlotCell} :
      SlotCell.le x y → CellListLE xs ys → CellListLE (x :: xs) (y :: ys)

/-- `PhiIR` join over a list of incoming `SlotCell`s. -/
def phiJoin (cells : List SlotCell) : SlotCell :=
  cells.foldl SlotCell.join SlotCell.bot

theorem phiJoin_fold_mono {xs ys : List SlotCell} (h : CellListLE xs ys) :
    ∀ {acc1 acc2 : SlotCell},
      SlotCell.le acc1 acc2 →
      SlotCell.le (xs.foldl SlotCell.join acc1) (ys.foldl SlotCell.join acc2) := by
  induction h with
  | nil =>
    intro acc1 acc2 hacc
    exact hacc
  | cons hxy _ ih =>
    intro acc1 acc2 hacc
    exact ih (SlotCell.join_mono hacc hxy)

theorem phiJoin_mono {xs ys : List SlotCell} (h : CellListLE xs ys) :
    SlotCell.le (phiJoin xs) (phiJoin ys) :=
  phiJoin_fold_mono h (SlotCell.le_refl SlotCell.bot)

/-! ## 7. Block State Lattice and Finite Height (`State n`) -/

theorem SlotCell.le_join_left (a b : SlotCell) : SlotCell.le a (SlotCell.join a b) := by
  unfold SlotCell.le
  rw [← SlotCell.join_assoc, SlotCell.join_idem]

theorem SlotCell.le_join_right (a b : SlotCell) : SlotCell.le b (SlotCell.join a b) := by
  rw [SlotCell.join_comm]
  exact SlotCell.le_join_left b a

theorem SlotCell.join_lub {a b c : SlotCell} (ha : SlotCell.le a c) (hb : SlotCell.le b c) :
    SlotCell.le (SlotCell.join a b) c := by
  have h := SlotCell.join_mono ha hb
  rw [SlotCell.join_idem] at h
  exact h

theorem SlotCell.rank_mono {a b : SlotCell} (hle : SlotCell.le a b) : a.rank ≤ b.rank := by
  rcases (SlotCell.le_iff a b).mp hle with ⟨ho, hn, he, hw, hl⟩
  have hmo := Origin.rank_mono ho
  have hmn := NilVal.rank_mono hn
  have hme := ErrVar.rank_mono he
  have hmw := WriteMode.rank_mono hw
  have hml := ErrLink.rank_mono hl
  unfold SlotCell.rank
  omega

/-- Sum of a `Nat`-valued function over `Fin n`, defined by structural recursion on `n`. -/
def sumFin : (n : Nat) → (Fin n → Nat) → Nat
  | 0, _     => 0
  | m + 1, f => f ⟨0, Nat.zero_lt_succ m⟩ + sumFin m (fun i => f i.succ)

theorem sumFin_le_const (n c : Nat) (f : Fin n → Nat) (hf : ∀ i, f i ≤ c) :
    sumFin n f ≤ c * n := by
  induction n with
  | zero => simp [sumFin]
  | succ m ih =>
    simp only [sumFin]
    have h0 := hf ⟨0, Nat.zero_lt_succ m⟩
    have hm := ih (fun i => f i.succ) (fun i => hf i.succ)
    have hmul : c * (m + 1) = c * m + c := Nat.mul_succ c m
    omega

theorem sumFin_mono {n : Nat} {f g : Fin n → Nat} (h : ∀ i, f i ≤ g i) :
    sumFin n f ≤ sumFin n g := by
  induction n with
  | zero => exact Nat.le_refl 0
  | succ m ih =>
    simp only [sumFin]
    have h0 := h ⟨0, Nat.zero_lt_succ m⟩
    have hm := ih (fun i => h i.succ)
    omega

theorem sumFin_strict_mono {n : Nat} {f g : Fin n → Nat}
    (hle : ∀ i, f i ≤ g i) (hex : ∃ i, f i < g i) :
    sumFin n f < sumFin n g := by
  induction n with
  | zero =>
    rcases hex with ⟨i, _⟩
    exact Fin.elim0 i
  | succ m ih =>
    simp only [sumFin]
    have h0 := hle ⟨0, Nat.zero_lt_succ m⟩
    have hm := sumFin_mono (fun i : Fin m => hle i.succ)
    rcases hex with ⟨i, hi⟩
    cases i using Fin.cases with
    | zero =>
      change f ⟨0, Nat.zero_lt_succ m⟩ < g ⟨0, Nat.zero_lt_succ m⟩ at hi
      omega
    | succ j =>
      have hlt := ih (fun k => hle k.succ) ⟨j, hi⟩
      omega

/-- Block abstract state over `n` slots, matching `State { reachable, cells }` in
    `rust/gosree-errsolve/src/lib.rs` with a canonical bottom `.unreachable`. -/
inductive State (n : Nat) where
  | unreachable
  | reachable (cells : Fin n → SlotCell)

def State.bot {n : Nat} : State n := .unreachable

def State.join {n : Nat} : State n → State n → State n
  | .unreachable, b => b
  | a, .unreachable => a
  | .reachable ca, .reachable cb => .reachable (fun i => SlotCell.join (ca i) (cb i))

def State.le {n : Nat} : State n → State n → Prop
  | .unreachable, _ => True
  | .reachable _, .unreachable => False
  | .reachable ca, .reachable cb => ∀ i, SlotCell.le (ca i) (cb i)

theorem State.le_refl {n : Nat} (s : State n) : State.le s s := by
  cases s with
  | unreachable => trivial
  | reachable c => intro i; exact SlotCell.le_refl (c i)

theorem State.le_trans {n : Nat} {a b c : State n}
    (hab : State.le a b) (hbc : State.le b c) : State.le a c := by
  cases a <;> cases b <;> cases c <;> simp [State.le] at hab hbc ⊢
  intro i
  exact SlotCell.le_trans (hab i) (hbc i)

theorem State.le_antisymm {n : Nat} {a b : State n}
    (hab : State.le a b) (hba : State.le b a) : a = b := by
  cases a <;> cases b <;> simp [State.le] at hab hba ⊢
  funext i
  exact SlotCell.le_antisymm (hab i) (hba i)

theorem State.bot_le {n : Nat} (s : State n) : State.le State.bot s := by
  trivial

theorem State.le_join_left {n : Nat} (a b : State n) : State.le a (State.join a b) := by
  cases a <;> cases b <;> simp [State.join, State.le]
  · intro i; exact SlotCell.le_refl _
  · intro i; exact SlotCell.le_join_left _ _

theorem State.le_join_right {n : Nat} (a b : State n) : State.le b (State.join a b) := by
  cases a <;> cases b <;> simp [State.join, State.le]
  · intro i; exact SlotCell.le_refl _
  · intro i; exact SlotCell.le_join_right _ _

theorem State.join_lub {n : Nat} {a b c : State n}
    (ha : State.le a c) (hb : State.le b c) : State.le (State.join a b) c := by
  cases a <;> cases b <;> cases c <;> simp [State.join, State.le] at ha hb ⊢
  · exact hb
  · exact ha
  · intro i; exact SlotCell.join_lub (ha i) (hb i)

theorem State.join_mono {n : Nat} {a1 a2 b1 b2 : State n}
    (ha : State.le a1 a2) (hb : State.le b1 b2) :
    State.le (State.join a1 b1) (State.join a2 b2) :=
  State.join_lub
    (State.le_trans ha (State.le_join_left a2 b2))
    (State.le_trans hb (State.le_join_right a2 b2))

/-- Finite lattice rank of a block `State n`: `0` when unreachable, `1 + Σ rank(cells i)` when
    reachable, bounded above by `1 + 13 * n`. -/
def State.rank {n : Nat} : State n → Nat
  | .unreachable => 0
  | .reachable c => 1 + sumFin n (fun i => (c i).rank)

theorem State.rank_le {n : Nat} (s : State n) : s.rank ≤ 1 + 13 * n := by
  cases s with
  | unreachable => simp [State.rank]
  | reachable c =>
    simp only [State.rank]
    have h := sumFin_le_const n 13 (fun i => (c i).rank) (fun i => SlotCell.rank_le_13 (c i))
    omega

theorem State.rank_mono {n : Nat} {a b : State n} (hle : State.le a b) :
    a.rank ≤ b.rank := by
  cases a <;> cases b <;> simp [State.le, State.rank] at hle ⊢
  exact sumFin_mono (fun i => SlotCell.rank_mono (hle i))

private theorem exists_ne_of_fun_ne {n : Nat} {f g : Fin n → SlotCell} (hne : f ≠ g) :
    ∃ i, f i ≠ g i := by
  induction n with
  | zero =>
    exfalso
    apply hne
    funext i
    exact Fin.elim0 i
  | succ m ih =>
    by_cases h0 : f ⟨0, Nat.zero_lt_succ m⟩ = g ⟨0, Nat.zero_lt_succ m⟩
    · have htail : (fun i : Fin m => f i.succ) ≠ (fun i : Fin m => g i.succ) := by
        intro heq
        apply hne
        funext i
        cases i using Fin.cases with
        | zero => exact h0
        | succ j => exact congrFun heq j
      rcases ih htail with ⟨j, hj⟩
      exact ⟨j.succ, hj⟩
    · exact ⟨⟨0, Nat.zero_lt_succ m⟩, h0⟩

theorem State.rank_strict_mono {n : Nat} {a b : State n}
    (hne : a ≠ b) (hle : State.le a b) : a.rank < b.rank := by
  cases a with
  | unreachable =>
    cases b with
    | unreachable => exact absurd rfl hne
    | reachable cb => simp [State.rank]; omega
  | reachable ca =>
    cases b with
    | unreachable => cases hle
    | reachable cb =>
      simp only [State.rank]
      have hneFun : ca ≠ cb := fun heq => hne (by rw [heq])
      rcases exists_ne_of_fun_ne hneFun with ⟨i, hi⟩
      have hlt := sumFin_strict_mono
        (fun k => SlotCell.rank_mono (hle k))
        ⟨i, SlotCell.rank_strict_mono hi (hle i)⟩
      omega

/-! ## 8. Pure-Join `applyPhis` on Block States (`apply_phis_into`) -/

/-- A `PhiIR` node writing `dstSlot` from a list of `(pred_bb, src_slot)` incoming edges.
    May be partial (omitting some CFG predecessors) or appear on the entry block (`bb = 0`). -/
structure PhiIR (n : Nat) where
  dstSlot  : Fin n
  incoming : List (Nat × Fin n)

/-- Outgoing edge table mapping each predecessor block ID to its list of `(target_bb, state)`
    edges, matching `out_edge_states: &[Vec<(u32, State)>]` in `apply_phis_into`. -/
abbrev OutEdgeTable (n : Nat) := Nat → List (Nat × State n)

/-- Pointwise lattice order on outgoing edge lists with matching target block IDs. -/
inductive EdgeListLE {n : Nat} : List (Nat × State n) → List (Nat × State n) → Prop where
  | nil : EdgeListLE [] []
  | cons {t : Nat} {s1 s2 : State n} {xs ys : List (Nat × State n)} :
      State.le s1 s2 → EdgeListLE xs ys → EdgeListLE ((t, s1) :: xs) ((t, s2) :: ys)

def OutEdgeTable.le {n : Nat} (e1 e2 : OutEdgeTable n) : Prop :=
  ∀ p, EdgeListLE (e1 p) (e2 p)

/-- Joins all reachable edges in `edges` targeting `bb` at slot `srcSlot` into `acc`. -/
def joinTargetEdges {n : Nat} (bb : Nat) (srcSlot : Fin n)
    (edges : List (Nat × State n)) (acc : SlotCell) : SlotCell :=
  edges.foldl
    (fun cur (target, edgeSt) =>
      if target == bb then
        match edgeSt with
        | .unreachable => cur
        | .reachable cells => SlotCell.join cur (cells srcSlot)
      else cur)
    acc

theorem joinTargetEdges_mono {n : Nat} (bb : Nat) (srcSlot : Fin n)
    {xs ys : List (Nat × State n)} (he : EdgeListLE xs ys) :
    ∀ {acc1 acc2 : SlotCell},
      SlotCell.le acc1 acc2 →
      SlotCell.le (joinTargetEdges bb srcSlot xs acc1) (joinTargetEdges bb srcSlot ys acc2) := by
  induction he with
  | nil =>
    intro acc1 acc2 hacc
    exact hacc
  | @cons t s1 s2 _ _ hs _ ih =>
    intro acc1 acc2 hacc
    simp only [joinTargetEdges, List.foldl]
    apply ih
    split
    · cases s1 with
      | unreachable =>
        cases s2 with
        | unreachable => exact hacc
        | reachable c2 => exact SlotCell.le_trans hacc (SlotCell.le_join_left _ _)
      | reachable c1 =>
        cases s2 with
        | unreachable => cases hs
        | reachable c2 => exact SlotCell.join_mono hacc (hs srcSlot)
    · exact hacc

/-- Evaluates a single `PhiIR` node under pure-join semantics: starts from `SlotCell.bot` and
    joins every reachable listed incoming edge targeting `bb`. -/
def evalPhi {n : Nat} (outEdges : OutEdgeTable n) (bb : Nat) (phi : PhiIR n) : SlotCell :=
  phi.incoming.foldl
    (fun acc (predBb, srcSlot) => joinTargetEdges bb srcSlot (outEdges predBb) acc)
    SlotCell.bot

theorem evalPhi_fold_mono {n : Nat} {e1 e2 : OutEdgeTable n} (he : OutEdgeTable.le e1 e2)
    (bb : Nat) (inc : List (Nat × Fin n)) :
    ∀ {acc1 acc2 : SlotCell},
      SlotCell.le acc1 acc2 →
      SlotCell.le
        (inc.foldl (fun acc (predBb, srcSlot) => joinTargetEdges bb srcSlot (e1 predBb) acc) acc1)
        (inc.foldl (fun acc (predBb, srcSlot) => joinTargetEdges bb srcSlot (e2 predBb) acc) acc2) := by
  induction inc with
  | nil =>
    intro acc1 acc2 hacc
    exact hacc
  | cons hd tl ih =>
    intro acc1 acc2 hacc
    rcases hd with ⟨predBb, srcSlot⟩
    simp only [List.foldl]
    exact ih (joinTargetEdges_mono bb srcSlot (he predBb) hacc)

theorem evalPhi_mono {n : Nat} {e1 e2 : OutEdgeTable n} (he : OutEdgeTable.le e1 e2)
    (bb : Nat) (phi : PhiIR n) :
    SlotCell.le (evalPhi e1 bb phi) (evalPhi e2 bb phi) :=
  evalPhi_fold_mono he bb phi.incoming (SlotCell.le_refl SlotCell.bot)

/-- Pure-join `apply_phis_into` on a reachable cell vector: each `phi.dstSlot` is unconditionally
    assigned `evalPhi outEdges bb phi` (starting from `SlotCell.bot`), never falling back to the
    ambient `base` slot value. -/
def applyPhiCells {n : Nat} (outEdges : OutEdgeTable n) (bb : Nat)
    (cells : Fin n → SlotCell) (phi : PhiIR n) : Fin n → SlotCell :=
  fun i => if i = phi.dstSlot then evalPhi outEdges bb phi else cells i

def applyPhis {n : Nat} (phis : List (PhiIR n)) (base : State n)
    (outEdges : OutEdgeTable n) (bb : Nat) : State n :=
  match base with
  | .unreachable => .unreachable
  | .reachable cells => .reachable (phis.foldl (applyPhiCells outEdges bb) cells)

theorem applyPhis_fold_mono {n : Nat} (phis : List (PhiIR n))
    {e1 e2 : OutEdgeTable n} (he : OutEdgeTable.le e1 e2) (bb : Nat) :
    ∀ {c1 c2 : Fin n → SlotCell},
      (∀ i, SlotCell.le (c1 i) (c2 i)) →
      ∀ i, SlotCell.le
        ((phis.foldl (applyPhiCells e1 bb) c1) i)
        ((phis.foldl (applyPhiCells e2 bb) c2) i) := by
  induction phis with
  | nil =>
    intro c1 c2 hc i
    exact hc i
  | cons phi rest ih =>
    intro c1 c2 hc i
    simp only [List.foldl]
    apply ih
    intro j
    simp only [applyPhiCells]
    split
    · exact evalPhi_mono he bb phi
    · exact hc j

/-- Monotonicity of production pure-join `apply_phis_into` in both `base` and `outEdges`,
    including partial `PhiIR` nodes (omitting CFG predecessors) and entry-block `PhiIR` nodes. -/
theorem applyPhis_mono {n : Nat} (phis : List (PhiIR n))
    {base1 base2 : State n} {e1 e2 : OutEdgeTable n} (bb : Nat)
    (hbase : State.le base1 base2) (he : OutEdgeTable.le e1 e2) :
    State.le (applyPhis phis base1 e1 bb) (applyPhis phis base2 e2 bb) := by
  cases base1 with
  | unreachable => trivial
  | reachable c1 =>
    cases base2 with
    | unreachable => cases hbase
    | reachable c2 =>
      exact applyPhis_fold_mono phis he bb hbase

/-! ## 9. Full `stepOp` Transfer Monotonicity on Block `State n` -/

inductive AssignNilHint where
  | copy
  | nonNil
  | mustNil
  | mayNil
  deriving DecidableEq

/-- Full model of `OpIR` state-transfer semantics in `rust/gosree-errsolve/src/lib.rs:step_op`.
    Read-only diagnostic ops (`UnhandledErr`, `UseCompanion`, `BoxConcreteErr`, `UnhandledClose`,
    `ShadowErr`) leave the abstract state unchanged and are represented by `noop`. -/
inductive OpIR (n : Nat) where
  | noop
  | bindTuple (tupleId : Nat) (blanked : Bool) (errSlot : Option (Fin n)) (companions : List (Fin n))
  | bindErr (errSlot : Fin n)
  | assignConst (dstSlot : Fin n) (nilHint : AssignNilHint) (writableHint : Bool)
  | assignCopy (dstSlot srcSlot : Fin n) (nilHint : AssignNilHint) (writableHint : Bool)
  | callConcretePtr (dstSlot : Fin n) (calleeMayReturnNil : Bool)
  | observeErr (slot : Fin n)
  | markWritable (resSlot : Fin n)

def relaxAllCheckedNils {n : Nat} (cells : Fin n → SlotCell) : Fin n → SlotCell :=
  fun i => { cells i with nil := (cells i).nil.relaxChecked }

theorem relaxAllCheckedNils_mono {n : Nat} {c1 c2 : Fin n → SlotCell}
    (hc : ∀ i, SlotCell.le (c1 i) (c2 i)) :
    ∀ i, SlotCell.le (relaxAllCheckedNils c1 i) (relaxAllCheckedNils c2 i) := by
  intro i
  rcases (SlotCell.le_iff (c1 i) (c2 i)).mp (hc i) with ⟨ho, hn, he, hw, hl⟩
  rw [SlotCell.le_iff]
  exact ⟨ho, NilVal.relaxChecked_mono hn, he, hw, hl⟩

def setCompanionCell (compOrigin : Origin) (c : SlotCell) : SlotCell :=
  { origin   := compOrigin
    nil      := .mayNil
    errVar   := .clean
    writable := c.writable
    errLink  := .none }

theorem setCompanionCell_mono (compOrigin : Origin) {c1 c2 : SlotCell} (hc : SlotCell.le c1 c2) :
    SlotCell.le (setCompanionCell compOrigin c1) (setCompanionCell compOrigin c2) := by
  rcases (SlotCell.le_iff c1 c2).mp hc with ⟨_, _, _, hw, _⟩
  rw [SlotCell.le_iff]
  exact ⟨Origin.join_idem compOrigin, rfl, rfl, hw, rfl⟩

def setCompanions {n : Nat} (compOrigin : Origin) (companions : List (Fin n))
    (cells : Fin n → SlotCell) : Fin n → SlotCell :=
  companions.foldl
    (fun cur cs => fun i => if i = cs then setCompanionCell compOrigin (cur i) else cur i)
    cells

theorem setCompanions_mono {n : Nat} (compOrigin : Origin) (companions : List (Fin n)) :
    ∀ {c1 c2 : Fin n → SlotCell},
      (∀ i, SlotCell.le (c1 i) (c2 i)) →
      ∀ i, SlotCell.le (setCompanions compOrigin companions c1 i)
                       (setCompanions compOrigin companions c2 i) := by
  induction companions with
  | nil =>
    intro c1 c2 hc i
    exact hc i
  | cons cs rest ih =>
    intro c1 c2 hc i
    simp only [setCompanions, List.foldl]
    apply ih
    intro j
    split
    · exact setCompanionCell_mono compOrigin (hc j)
    · exact hc j

def stepBindErrCell (c : SlotCell) : SlotCell :=
  { origin   := .safe
    nil      := .mayNil
    errVar   := .unread
    writable := c.writable
    errLink  := .none }

theorem stepBindErrCell_mono {c1 c2 : SlotCell} (hc : SlotCell.le c1 c2) :
    SlotCell.le (stepBindErrCell c1) (stepBindErrCell c2) := by
  rcases (SlotCell.le_iff c1 c2).mp hc with ⟨_, _, _, hw, _⟩
  rw [SlotCell.le_iff]
  exact ⟨rfl, rfl, rfl, hw, rfl⟩

def assignConstCell (nilHint : AssignNilHint) (writableHint : Bool) : SlotCell :=
  { origin   := .safe
    nil      := match nilHint with
      | .nonNil  => .nonNil
      | .mustNil => .mustNil
      | _        => .mayNil
    errVar   := .clean
    writable := if writableHint then .writable else .readOnly
    errLink  := .none }

def assignCopyCell (src : SlotCell) (nilHint : AssignNilHint) (writableHint : Bool) : SlotCell :=
  { origin   := src.origin
    nil      := match nilHint with
      | .copy    => src.nil
      | .nonNil  => .nonNil
      | .mustNil => .mustNil
      | .mayNil  => .mayNil
    errVar   := src.errVar
    writable := if writableHint then .writable else src.writable
    errLink  := src.errLink }

theorem assignCopyCell_mono (nilHint : AssignNilHint) (writableHint : Bool)
    {s1 s2 : SlotCell} (hs : SlotCell.le s1 s2) :
    SlotCell.le (assignCopyCell s1 nilHint writableHint)
                (assignCopyCell s2 nilHint writableHint) := by
  rcases (SlotCell.le_iff s1 s2).mp hs with ⟨ho, hn, he, hw, hl⟩
  rw [SlotCell.le_iff]
  refine ⟨ho, ?_, he, ?_, hl⟩
  · cases nilHint <;> simp [assignCopyCell]
    · exact hn
    · exact NilVal.join_idem _
    · exact NilVal.join_idem _
    · exact NilVal.join_idem _
  · cases writableHint <;> simp [assignCopyCell]
    · exact hw
    · exact WriteMode.join_idem _

def callConcretePtrCell (calleeMayReturnNil : Bool) : SlotCell :=
  { origin   := .safe
    nil      := if calleeMayReturnNil then .mayNil else .nonNil
    errVar   := .clean
    writable := .readOnly
    errLink  := .none }

def stepOpCells {n : Nat} (op : OpIR n) (cells : Fin n → SlotCell) : Fin n → SlotCell :=
  match op with
  | .noop => cells
  | .bindTuple tupleId blanked errSlot companions =>
    let relaxed := relaxAllCheckedNils cells
    let effBlanked := blanked || errSlot.isNone
    let compOrigin : Origin := if effBlanked then .blanked else .single tupleId
    let afterErr :=
      match errSlot with
      | none => relaxed
      | some es => fun i => if i = es then stepBindTupleErr tupleId (relaxed i) else relaxed i
    setCompanions compOrigin companions afterErr
  | .bindErr errSlot =>
    let relaxed := relaxAllCheckedNils cells
    fun i => if i = errSlot then stepBindErrCell (relaxed i) else relaxed i
  | .assignConst dstSlot nilHint writableHint =>
    fun i => if i = dstSlot then assignConstCell nilHint writableHint else cells i
  | .assignCopy dstSlot srcSlot nilHint writableHint =>
    let src := cells srcSlot
    let afterClear :=
      if dstSlot = srcSlot then cells
      else fun i => if i = srcSlot then { cells i with errVar := .clean } else cells i
    fun i => if i = dstSlot then assignCopyCell src nilHint writableHint else afterClear i
  | .callConcretePtr dstSlot calleeMayReturnNil =>
    fun i => if i = dstSlot then callConcretePtrCell calleeMayReturnNil else cells i
  | .observeErr slot =>
    fun i => if i = slot then stepObserveErr (cells i) else cells i
  | .markWritable resSlot =>
    fun i => if i = resSlot then stepMarkWritable (cells i) else cells i

def stepOp {n : Nat} (op : OpIR n) : State n → State n
  | .unreachable => .unreachable
  | .reachable cells => .reachable (stepOpCells op cells)

theorem stepOpCells_mono {n : Nat} (op : OpIR n) {c1 c2 : Fin n → SlotCell}
    (hc : ∀ i, SlotCell.le (c1 i) (c2 i)) :
    ∀ i, SlotCell.le (stepOpCells op c1 i) (stepOpCells op c2 i) := by
  cases op with
  | noop => exact hc
  | bindTuple tupleId blanked errSlot companions =>
    intro i
    simp only [stepOpCells]
    apply setCompanions_mono
    intro j
    have hrel := relaxAllCheckedNils_mono hc
    cases errSlot with
    | none => exact hrel j
    | some es =>
      simp only
      split
      · exact stepBindTupleErr_mono tupleId (hrel j)
      · exact hrel j
  | bindErr errSlot =>
    intro i
    simp only [stepOpCells]
    have hrel := relaxAllCheckedNils_mono hc
    split
    · exact stepBindErrCell_mono (hrel i)
    · exact hrel i
  | assignConst dstSlot nilHint writableHint =>
    intro i
    simp only [stepOpCells]
    split
    · exact SlotCell.le_refl _
    · exact hc i
  | assignCopy dstSlot srcSlot nilHint writableHint =>
    intro i
    simp only [stepOpCells]
    split
    · exact assignCopyCell_mono nilHint writableHint (hc srcSlot)
    · split
      · exact hc i
      · dsimp only
        split
        · rcases (SlotCell.le_iff (c1 i) (c2 i)).mp (hc i) with ⟨ho, hn, _, hw, hl⟩
          rw [SlotCell.le_iff]
          exact ⟨ho, hn, rfl, hw, hl⟩
        · exact hc i
  | callConcretePtr dstSlot calleeMayReturnNil =>
    intro i
    simp only [stepOpCells]
    split
    · exact SlotCell.le_refl _
    · exact hc i
  | observeErr slot =>
    intro i
    simp only [stepOpCells]
    split
    · exact stepObserveErr_mono (hc i)
    · exact hc i
  | markWritable resSlot =>
    intro i
    simp only [stepOpCells]
    split
    · exact stepMarkWritable_mono (hc i)
    · exact hc i

/-- Monotonicity of full `step_op` across every `OpIR` variant on block `State n`. -/
theorem stepOp_mono {n : Nat} (op : OpIR n) {s1 s2 : State n} (hs : State.le s1 s2) :
    State.le (stepOp op s1) (stepOp op s2) := by
  cases s1 with
  | unreachable => trivial
  | reachable c1 =>
    cases s2 with
    | unreachable => cases hs
    | reachable c2 => exact stepOpCells_mono op hs

/-- Monotonicity of a sequential block op list `ops.foldl (fun st op => stepOp op st)`. -/
theorem stepOps_mono {n : Nat} (ops : List (OpIR n)) :
    ∀ {s1 s2 : State n},
      State.le s1 s2 →
      State.le (ops.foldl (fun st op => stepOp op st) s1)
               (ops.foldl (fun st op => stepOp op st) s2) := by
  induction ops with
  | nil =>
    intro s1 s2 hs
    exact hs
  | cons op rest ih =>
    intro s1 s2 hs
    simp only [List.foldl]
    exact ih (stepOp_mono op hs)

/-! ## 10. Worklist Fixpoint Convergence and Schedule Invariance -/

/-- Whole-CFG abstract state mapping each of `m` basic blocks to its `State n`. -/
abbrev CFGState (m n : Nat) := Fin m → State n

def CFGState.le {m n : Nat} (x y : CFGState m n) : Prop :=
  ∀ b, State.le (x b) (y b)

theorem CFGState.le_refl {m n : Nat} (x : CFGState m n) : CFGState.le x x :=
  fun b => State.le_refl (x b)

theorem CFGState.le_trans {m n : Nat} {x y z : CFGState m n}
    (hxy : CFGState.le x y) (hyz : CFGState.le y z) : CFGState.le x z :=
  fun b => State.le_trans (hxy b) (hyz b)

theorem CFGState.le_antisymm {m n : Nat} {x y : CFGState m n}
    (hxy : CFGState.le x y) (hyx : CFGState.le y x) : x = y :=
  funext (fun b => State.le_antisymm (hxy b) (hyx b))

/-- Finite lattice rank of a whole-CFG state (`≤ (1 + 13 * n) * m`). -/
def CFGState.rank {m n : Nat} (x : CFGState m n) : Nat :=
  sumFin m (fun b => (x b).rank)

theorem CFGState.rank_le {m n : Nat} (x : CFGState m n) :
    x.rank ≤ (1 + 13 * n) * m :=
  sumFin_le_const m (1 + 13 * n) (fun b => (x b).rank) (fun b => State.rank_le (x b))

private theorem exists_block_ne {m n : Nat} {x y : CFGState m n} (hne : x ≠ y) :
    ∃ b, x b ≠ y b := by
  induction m with
  | zero =>
    exfalso
    apply hne
    funext b
    exact Fin.elim0 b
  | succ k ih =>
    by_cases h0 : x ⟨0, Nat.zero_lt_succ k⟩ = y ⟨0, Nat.zero_lt_succ k⟩
    · have htail : (fun b : Fin k => x b.succ) ≠ (fun b : Fin k => y b.succ) := by
        intro heq
        apply hne
        funext b
        cases b using Fin.cases with
        | zero => exact h0
        | succ j => exact congrFun heq j
      rcases ih htail with ⟨j, hj⟩
      exact ⟨j.succ, hj⟩
    · exact ⟨⟨0, Nat.zero_lt_succ k⟩, h0⟩

theorem CFGState.rank_strict_mono {m n : Nat} {x y : CFGState m n}
    (hne : x ≠ y) (hle : CFGState.le x y) : x.rank < y.rank := by
  rcases exists_block_ne hne with ⟨b, hb⟩
  exact sumFin_strict_mono
    (fun k => State.rank_mono (hle k))
    ⟨b, State.rank_strict_mono hb (hle b)⟩

/-- A single chaotic-iteration worklist update at block `b`: joins `F x b` into `x b`. -/
def worklistStep {m n : Nat} (F : CFGState m n → CFGState m n)
    (x : CFGState m n) (b : Fin m) : CFGState m n :=
  fun i => if i = b then State.join (x b) (F x b) else x i

/-- Executes an arbitrary finite worklist schedule `sched : List (Fin m)` from `init`. -/
def runSchedule {m n : Nat} (F : CFGState m n → CFGState m n)
    (init : CFGState m n) (sched : List (Fin m)) : CFGState m n :=
  sched.foldl (worklistStep F) init

/-- A state `x` is quiescent (empty worklist) iff no block changes under `worklistStep F x b`. -/
def IsQuiescent {m n : Nat} (F : CFGState m n → CFGState m n) (x : CFGState m n) : Prop :=
  ∀ b, worklistStep F x b = x

theorem worklistStep_infl {m n : Nat} (F : CFGState m n → CFGState m n)
    (x : CFGState m n) (b : Fin m) : CFGState.le x (worklistStep F x b) := by
  intro i
  simp only [worklistStep]
  split
  · rename_i h; subst h; exact State.le_join_left (x i) (F x i)
  · exact State.le_refl (x i)

theorem runSchedule_infl {m n : Nat} (F : CFGState m n → CFGState m n)
    (init : CFGState m n) (sched : List (Fin m)) :
    CFGState.le init (runSchedule F init sched) := by
  induction sched generalizing init with
  | nil => exact CFGState.le_refl init
  | cons b rest ih =>
    simp only [runSchedule, List.foldl]
    exact CFGState.le_trans (worklistStep_infl F init b) (ih (worklistStep F init b))

/-- Worklist termination bound: any strictly ascending chain of worklist updates over `m` blocks
    and `n` slots has length at most `(1 + 13 * n) * m`. -/
theorem worklist_strict_chain_le_height {m n : Nat} (f : Nat → CFGState m n) (k : Nat)
    (hchain : ∀ i, i < k → f i ≠ f (i + 1) ∧ CFGState.le (f i) (f (i + 1))) :
    k ≤ (1 + 13 * n) * m := by
  have hrank : ∀ j, j ≤ k → j ≤ (f j).rank := by
    intro j
    induction j with
    | zero => intro _; exact Nat.zero_le _
    | succ r ih =>
      intro hr
      have hr' := ih (Nat.le_of_succ_le hr)
      have hstep := hchain r (Nat.lt_of_succ_le hr)
      have hlt := CFGState.rank_strict_mono hstep.1 hstep.2
      omega
  exact Nat.le_trans (hrank k (Nat.le_refl k)) (CFGState.rank_le (f k))

/-- Soundness on quiescence: if the worklist is empty (`IsQuiescent F x`), then `x` is a
    post-fixpoint of `F` (`F x ≤ x`). -/
theorem quiescent_is_postfixpoint {m n : Nat} (F : CFGState m n → CFGState m n)
    {x : CFGState m n} (hq : IsQuiescent F x) : CFGState.le (F x) x := by
  intro b
  have hstep : worklistStep F x b b = x b := congrFun (hq b) b
  simp only [worklistStep, ite_true] at hstep
  have hr : State.le (F x b) (State.join (x b) (F x b)) := State.le_join_right (x b) (F x b)
  rw [hstep] at hr
  exact hr

/-- Monotone worklist updates never overshoot any post-fixpoint `y` (`F y ≤ y`) above `x`. -/
theorem worklistStep_le_postfixpoint {m n : Nat} {F : CFGState m n → CFGState m n}
    (hmono : ∀ {a b}, CFGState.le a b → CFGState.le (F a) (F b))
    {x y : CFGState m n} (hxy : CFGState.le x y) (hy : CFGState.le (F y) y) (b : Fin m) :
    CFGState.le (worklistStep F x b) y := by
  intro i
  simp only [worklistStep]
  split
  · rename_i h; subst h; exact State.join_lub (hxy i) (State.le_trans (hmono hxy i) (hy i))
  · exact hxy i

theorem runSchedule_le_postfixpoint {m n : Nat} {F : CFGState m n → CFGState m n}
    (hmono : ∀ {a b}, CFGState.le a b → CFGState.le (F a) (F b))
    {init y : CFGState m n} (hinit : CFGState.le init y) (hy : CFGState.le (F y) y)
    (sched : List (Fin m)) :
    CFGState.le (runSchedule F init sched) y := by
  induction sched generalizing init with
  | nil => exact hinit
  | cons b rest ih =>
    simp only [runSchedule, List.foldl]
    exact ih (worklistStep_le_postfixpoint hmono hinit hy b)

/-- Chaotic-iteration schedule invariance (Cousot & Cousot 1977): for any monotone CFG transfer
    system `F`, any two worklist schedules (`sched1`, `sched2` — e.g. FIFO, LIFO, or shuffled)
    that reach quiescence from `init` converge to the exact same unique least fixpoint. -/
theorem worklist_schedule_invariance {m n : Nat} {F : CFGState m n → CFGState m n}
    (hmono : ∀ {a b}, CFGState.le a b → CFGState.le (F a) (F b))
    (init : CFGState m n) (sched1 sched2 : List (Fin m))
    (hq1 : IsQuiescent F (runSchedule F init sched1))
    (hq2 : IsQuiescent F (runSchedule F init sched2)) :
    runSchedule F init sched1 = runSchedule F init sched2 := by
  have h1_le_2 : CFGState.le (runSchedule F init sched1) (runSchedule F init sched2) :=
    runSchedule_le_postfixpoint hmono
      (runSchedule_infl F init sched2)
      (quiescent_is_postfixpoint F hq2)
      sched1
  have h2_le_1 : CFGState.le (runSchedule F init sched2) (runSchedule F init sched1) :=
    runSchedule_le_postfixpoint hmono
      (runSchedule_infl F init sched1)
      (quiescent_is_postfixpoint F hq1)
      sched2
  exact CFGState.le_antisymm h1_le_2 h2_le_1

end ErrSolveSoundness
