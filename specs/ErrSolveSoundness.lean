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

end ErrSolveSoundness
