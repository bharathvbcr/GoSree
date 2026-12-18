/-
  FeatherweightGoSree/Soundness.lean
  Machine-checked Progress, Preservation, Header Safety, and Data-Race-Freedom
  theorems for Featherweight GoSree.

  Verified under `leanprover/lean4:v4.16.0` with `-DwarningAsError=true`,
  replayed by `lean4checker --fresh`, and audited for zero non-standard axioms.
-/

import FGS.Typing

namespace FeatherweightGoSree

/-! ### Helper lemmas for ownership exclusivity and environments -/

theorem capMatchesOwner_write_excludes_read {g1 g2 : Gid} {c1 c2 : Cap} {L1 L2 : List MutexId}
    {owner : OwnershipState} {mutexes : MutexId → Option Gid}
    (h1 : CapMatchesOwner g1 c1 owner)
    (h2 : CapMatchesOwner g2 c2 owner)
    (hw : CapCanWrite c1 L1)
    (hr : CapCanRead c2 L2)
    (hl1 : ∀ mu ∈ L1, mutexes mu = some g1)
    (hl2 : ∀ mu ∈ L2, mutexes mu = some g2) :
    g1 = g2 := by
  cases c1 with
  | iso =>
    simp [CapMatchesOwner] at h1
    cases c2 with
    | iso | mub | rob =>
      simp [CapMatchesOwner] at h2
      rw [h1] at h2; injection h2
    | imm => simp [CapMatchesOwner] at h2; rw [h1] at h2; cases h2
    | mutexGuarded mu2 => simp [CapMatchesOwner] at h2; rw [h1] at h2; cases h2
  | mub =>
    simp [CapMatchesOwner] at h1
    cases c2 with
    | iso | mub | rob =>
      simp [CapMatchesOwner] at h2
      rw [h1] at h2; injection h2
    | imm => simp [CapMatchesOwner] at h2; rw [h1] at h2; cases h2
    | mutexGuarded mu2 => simp [CapMatchesOwner] at h2; rw [h1] at h2; cases h2
  | rob =>
    simp [CapCanWrite] at hw
  | imm =>
    simp [CapCanWrite] at hw
  | mutexGuarded mu1 =>
    simp [CapMatchesOwner] at h1
    simp [CapCanWrite] at hw
    cases c2 with
    | iso | mub | rob =>
      simp [CapMatchesOwner] at h2; rw [h1] at h2; cases h2
    | imm =>
      simp [CapMatchesOwner] at h2; rw [h1] at h2; cases h2
    | mutexGuarded mu2 =>
      simp [CapMatchesOwner] at h2
      simp [CapCanRead] at hr
      rw [h1] at h2
      injection h2 with hmu
      subst hmu
      have hm1 := hl1 mu1 hw
      have hm2 := hl2 mu1 hr
      rw [hm1] at hm2
      injection hm2

theorem capCanWrite_imp_read {c : Cap} {L : List MutexId} (h : CapCanWrite c L) :
    CapCanRead c L := by
  cases c <;> simp [CapCanWrite, CapCanRead] at h ⊢
  exact h

/-- If `WFConfig cfg`, no two distinct goroutines can simultaneously hold a write
    capability and any read/write capability to the same heap location. -/
theorem write_excludes_other_goroutine {cfg : Config} (hwf : WFConfig cfg)
    {g1 g2 : Gid} {t1 t2 : Goroutine} {x1 x2 : Var} {loc : Loc} {c1 c2 : Cap}
    (hg1 : cfg.goroutines g1 = some t1)
    (hg2 : cfg.goroutines g2 = some t2)
    (he1 : t1.env x1 = some (loc, c1))
    (he2 : t2.env x2 = some (loc, c2))
    (hw1 : CapCanWrite c1 t1.locks)
    (hr2 : CapCanRead c2 t2.locks) :
    g1 = g2 := by
  obtain ⟨cell1, hcell1, hm1⟩ := hwf.envSound g1 t1 x1 loc c1 hg1 he1
  obtain ⟨cell2, hcell2, hm2⟩ := hwf.envSound g2 t2 x2 loc c2 hg2 he2
  rw [hcell1] at hcell2
  injection hcell2 with hceq
  subst hceq
  exact capMatchesOwner_write_excludes_read hm1 hm2 hw1 hr2
    (fun mu hmu => hwf.lockSound g1 t1 mu hg1 hmu)
    (fun mu hmu => hwf.lockSound g2 t2 mu hg2 hmu)

/-- Any enabled memory access in a well-formed configuration comes from a goroutine
    holding a matching read/write capability in its current lockset. -/
theorem enabledAccess_cap {cfg : Config} (hwf : WFConfig cfg) {a : MemAccess}
    (hen : EnabledAccess cfg a) :
    ∃ t x cap,
      cfg.goroutines a.gid = some t ∧
      t.env x = some (a.loc, cap) ∧
      (a.kind = .read → CapCanRead cap t.locks) ∧
      (a.kind = .write → CapCanWrite cap t.locks) := by
  obtain ⟨cfg', hstep⟩ := hen
  cases hstep with
  | stepReadW0 hg _ hcode henv hcell =>
    obtain ⟨B, _, hct⟩ := hwf.codeTyped _ _ hg
    rw [hcode] at hct
    cases hct with
    | readHeader hgx hcr _ =>
      simp only [goroutineTyEnv, henv, hcell, Option.map] at hgx
      injection hgx with hpair
      have hc : _ = _ := congrArg Prod.fst hpair
      subst hc
      exact ⟨_, _, _, hg, henv, fun _ => hcr, fun h => by cases h⟩
  | stepReadW1 hg _ hcode henv hcell =>
    obtain ⟨B, _, hct⟩ := hwf.codeTyped _ _ hg
    rw [hcode] at hct
    cases hct with
    | readW1Continue hgx hcr _ =>
      simp only [goroutineTyEnv, henv, hcell, Option.map] at hgx
      injection hgx with hpair
      have hc : _ = _ := congrArg Prod.fst hpair
      subst hc
      exact ⟨_, _, _, hg, henv, fun _ => hcr, fun h => by cases h⟩
  | stepWriteW0 hg _ hcode henv hcell =>
    obtain ⟨B, _, hct⟩ := hwf.codeTyped _ _ hg
    rw [hcode] at hct
    cases hct with
    | writeHeader hgx hcw _ _ _ =>
      simp only [goroutineTyEnv, henv, hcell, Option.map] at hgx
      injection hgx with hpair
      have hc : _ = _ := congrArg Prod.fst hpair
      subst hc
      exact ⟨_, _, _, hg, henv, (fun h => by cases h), fun _ => hcw⟩
  | stepWriteW1 hg _ hcode henv hcell =>
    obtain ⟨B, _, hct⟩ := hwf.codeTyped _ _ hg
    rw [hcode] at hct
    cases hct with
    | writeW1Continue hgx hcw _ _ _ =>
      simp only [goroutineTyEnv, henv, hcell, Option.map] at hgx
      injection hgx with hpair
      have hc : _ = _ := congrArg Prod.fst hpair
      subst hc
      exact ⟨_, _, _, hg, henv, (fun h => by cases h), fun _ => hcw⟩

/-! ### Theorem 1: Data-Race-Freedom -/

/-- Well-formed configurations are free of data races: no two distinct goroutines
    can simultaneously perform conflicting memory accesses to the same heap location. -/
theorem data_race_freedom {cfg : Config} (hwf : WFConfig cfg) :
    ¬ DataRace cfg := by
  intro ⟨a1, a2, hen1, hen2, hne, hloc, hwr⟩
  obtain ⟨t1, x1, c1, hg1, he1, hr1, hw1⟩ := enabledAccess_cap hwf hen1
  obtain ⟨t2, x2, c2, hg2, he2, hr2, hw2⟩ := enabledAccess_cap hwf hen2
  rw [← hloc] at he2
  cases hwr with
  | inl h1w =>
    have hcw1 := hw1 h1w
    have hcr2 : CapCanRead c2 t2.locks := by
      cases hk2 : a2.kind with
      | read  => exact hr2 hk2
      | write => exact capCanWrite_imp_read (hw2 hk2)
    exact hne (write_excludes_other_goroutine hwf hg1 hg2 he1 he2 hcw1 hcr2)
  | inr h2w =>
    have hcw2 := hw2 h2w
    have hcr1 : CapCanRead c1 t1.locks := by
      cases hk1 : a1.kind with
      | read  => exact hr1 hk1
      | write => exact capCanWrite_imp_read (hw1 hk1)
    exact hne (write_excludes_other_goroutine hwf hg2 hg1 he2 he1 hcw2 hcr1).symm

/-! ### Theorem 2: Multi-Word Header Safety -/

/-- Well-formed configurations never expose torn 2-word slice or interface headers. -/
theorem header_safety {cfg : Config} (hwf : WFConfig cfg) :
    HeaderSafe cfg := by
  constructor
  · intro loc cell hcell hpend
    have hh := hwf.heapHeaderWF loc cell hcell
    rw [hpend] at hh
    exact hh
  · intro g t x rest loc cap cell w0 hg hcode henv hlatch hcell
    obtain ⟨loc', cap', cell', w0', henv', hlatch', hcell', hpend', hw0'⟩ :=
      hwf.readLatchWF g t x rest hg hcode
    rw [henv] at henv'; injection henv' with hpair; cases hpair
    rw [hlatch] at hlatch'; injection hlatch' with hlpair; cases hlpair
    rw [hcell] at hcell'; injection hcell' with hceq; subst hceq
    have hh := hwf.heapHeaderWF loc cell hcell
    rw [hpend'] at hh
    refine ⟨hw0', ?_⟩
    rw [hw0']
    exact hh

/-! ### Helpers for extracting runtime bindings and continuation discipline -/

private theorem env_of_tyEnv {cfg : Config} (hwf : WFConfig cfg)
    {g : Gid} {t : Goroutine} {x : Var} {cap : Cap} {ty : Ty}
    (hg : cfg.goroutines g = some t)
    (htx : goroutineTyEnv cfg t x = some (cap, ty)) :
    ∃ loc cell, t.env x = some (loc, cap) ∧ cfg.heap loc = some cell ∧ cell.ty = ty := by
  unfold goroutineTyEnv at htx
  cases henv : t.env x with
  | none => rw [henv] at htx; cases htx
  | some p =>
    obtain ⟨loc, c⟩ := p
    obtain ⟨cell, hcell, _⟩ := hwf.envSound g t x loc c hg henv
    simp [henv, hcell] at htx
    obtain ⟨hc, hty⟩ := htx
    subst hc; subst hty
    exact ⟨loc, cell, rfl, hcell, rfl⟩

private theorem env_none_of_tyEnv_none {cfg : Config} (hwf : WFConfig cfg)
    {g : Gid} {t : Goroutine} {x : Var}
    (hg : cfg.goroutines g = some t)
    (htx : goroutineTyEnv cfg t x = none) :
    t.env x = none := by
  unfold goroutineTyEnv at htx
  cases henv : t.env x with
  | none => rfl
  | some p =>
    obtain ⟨loc, c⟩ := p
    obtain ⟨cell, hcell, _⟩ := hwf.envSound g t x loc c hg henv
    simp [henv, hcell] at htx

private theorem noCont_not_readW1 {code : List Instr} {x : Var} {rest : List Instr}
    (hnc : NoContinuations code) (heq : code = .readW1Continue x :: rest) : False := by
  have := hnc (.readW1Continue x) (by rw [heq]; simp)
  simp [Instr.isContinuation] at this

private theorem noCont_not_writeW1 {code : List Instr} {x : Var} {v : HeaderVal} {rest : List Instr}
    (hnc : NoContinuations code) (heq : code = .writeW1Continue x v :: rest) : False := by
  have := hnc (.writeW1Continue x v) (by rw [heq]; simp)
  simp [Instr.isContinuation] at this

private theorem noCont_tail {i : Instr} {rest : List Instr}
    (hnc : NoContinuations (i :: rest)) : NoContinuations rest :=
  fun j hj => hnc j (by simp [hj])

/-! ### Theorem 3: Progress -/

/-- Every well-formed configuration is either terminal (all goroutines finished),
    blocked on a synchronization primitive (held mutex, empty channel, or empty container),
    or able to take a valid small-step transition. -/
theorem progress {cfg : Config} (hwf : WFConfig cfg) :
    Terminal cfg ∨ BlockedOnSync cfg ∨ ∃ acc cfg', Step cfg acc cfg' := by
  by_cases hterm : Terminal cfg
  · exact Or.inl hterm
  · unfold Terminal at hterm
    have hex : ∃ g t, cfg.goroutines g = some t ∧ t.code ≠ [] := by
      apply Classical.byContradiction
      intro hno
      apply hterm
      intro g t hg
      apply Classical.byContradiction
      intro hne
      exact hno ⟨g, t, hg, hne⟩
    obtain ⟨g, t, hg, hne⟩ := hex
    have hgid : t.gid = g := (hwf.gidBound g t hg).2
    obtain ⟨B, _, hct⟩ := hwf.codeTyped g t hg
    cases hcode : t.code with
    | nil => exact absurd hcode hne
    | cons instr rest =>
      rw [hcode] at hct
      cases hct with
      | alloc _ _ _ _ =>
        exact Or.inr (Or.inr ⟨none, _, Step.stepAlloc hg hgid hcode⟩)
      | readHeader hgx _ _ =>
        obtain ⟨loc, cell, henv, hcell, _⟩ := env_of_tyEnv hwf hg hgx
        exact Or.inr (Or.inr ⟨_, _, Step.stepReadW0 hg hgid hcode henv hcell⟩)
      | readW1Continue hgx _ _ =>
        obtain ⟨loc, cell, henv, hcell, _⟩ := env_of_tyEnv hwf hg hgx
        exact Or.inr (Or.inr ⟨_, _, Step.stepReadW1 hg hgid hcode henv hcell⟩)
      | writeHeader hgx _ _ _ _ =>
        obtain ⟨loc, cell, henv, hcell, _⟩ := env_of_tyEnv hwf hg hgx
        exact Or.inr (Or.inr ⟨_, _, Step.stepWriteW0 hg hgid hcode henv hcell⟩)
      | writeW1Continue hgx _ _ _ _ =>
        obtain ⟨loc, cell, henv, hcell, _⟩ := env_of_tyEnv hwf hg hgx
        exact Or.inr (Or.inr ⟨_, _, Step.stepWriteW1 hg hgid hcode henv hcell⟩)
      | borrowMut _ hsrc _ _ =>
        obtain ⟨loc, _, henv, _, _⟩ := env_of_tyEnv hwf hg hsrc
        exact Or.inr (Or.inr ⟨none, _, Step.stepBorrowMut hg hgid hcode henv⟩)
      | borrowImm _ hsrc _ _ =>
        obtain ⟨loc, _, henv, _, _⟩ := env_of_tyEnv hwf hg hsrc
        exact Or.inr (Or.inr ⟨none, _, Step.stepBorrowImm hg hgid hcode henv⟩)
      | endBorrow _ _ _ =>
        exact Or.inr (Or.inr ⟨none, _, Step.stepEndBorrow hg hgid hcode⟩)
      | @lock _ _ _ mu _ _ _ =>
        cases hmu : cfg.mutexes mu with
        | none =>
          exact Or.inr (Or.inr ⟨none, _, Step.stepLock hg hgid hcode hmu⟩)
        | some _ =>
          exact Or.inr (Or.inl ⟨g, t, hg, Or.inl ⟨mu, rest, hcode, by rw [hmu]; simp⟩⟩)
      | unlock hmem _ =>
        have hmu := hwf.lockSound g t _ hg hmem
        exact Or.inr (Or.inr ⟨none, _, Step.stepUnlock hg hgid hcode hmu⟩)
      | @chanSendIso _ _ _ ch _ _ _ hgx hch _ _ =>
        obtain ⟨loc, cell, henv, hcell, _⟩ := env_of_tyEnv hwf hg hgx
        cases hcs : cfg.channels ch with
        | none => simp [cfgChanEnv, hcs] at hch
        | some cs =>
          exact Or.inr (Or.inr ⟨none, _, Step.stepChanSendIso hg hgid hcode henv hcell hcs⟩)
      | @chanSendShared _ _ _ ch _ _ _ _ hgx hch hsh _ =>
        obtain ⟨loc, _, henv, _, _⟩ := env_of_tyEnv hwf hg hgx
        cases hcs : cfg.channels ch with
        | none => simp [cfgChanEnv, hcs] at hch
        | some cs =>
          exact Or.inr (Or.inr ⟨none, _, Step.stepChanSendShared hg hgid hcode henv hsh hcs⟩)
      | @chanRecv _ _ _ dst ch _ _ _ _ hch hcap _ =>
        cases hcs : cfg.channels ch with
        | none => simp [cfgChanEnv, hcs] at hch
        | some cs =>
          simp [cfgChanEnv, hcs] at hch
          obtain ⟨hcapEq, _⟩ := hch
          cases hq : cs.queue with
          | nil =>
            exact Or.inr (Or.inl ⟨g, t, hg, Or.inr (Or.inl ⟨dst, ch, rest, cs, hcode, hcs, hq⟩)⟩)
          | cons loc qrest =>
            have hmem : loc ∈ cs.queue := by rw [hq]; simp
            obtain ⟨cell, hcell, _⟩ := (hwf.chanSound ch cs hcs).2.2 loc hmem
            rw [← hcapEq] at hcap
            cases hcap with
            | inl hiso =>
              exact Or.inr (Or.inr ⟨none, _, Step.stepChanRecvIso hg hgid hcode hcs hiso hq hcell⟩)
            | inr hsh =>
              exact Or.inr (Or.inr ⟨none, _, Step.stepChanRecvShared hg hgid hcode hcs hsh hq⟩)
      | spawnNone _ _ _ =>
        exact Or.inr (Or.inr ⟨none, _, Step.stepSpawnNone hg hgid hcode⟩)
      | spawnIso hgx _ _ _ _ =>
        obtain ⟨loc, cell, henv, hcell, _⟩ := env_of_tyEnv hwf hg hgx
        exact Or.inr (Or.inr ⟨none, _, Step.stepSpawnIso hg hgid hcode henv hcell⟩)
      | spawnShared hgx hsh _ _ _ =>
        obtain ⟨loc, _, henv, _, _⟩ := env_of_tyEnv hwf hg hgx
        exact Or.inr (Or.inr ⟨none, _, Step.stepSpawnShared hg hgid hcode henv hsh⟩)
      | @containerPublishIso _ _ _ fam cid _ _ _ hgx hct _ _ _ =>
        obtain ⟨loc, cell, henv, hcell, _⟩ := env_of_tyEnv hwf hg hgx
        cases hcts : cfg.containers cid with
        | none => simp [cfgContEnv, hcts] at hct
        | some ct =>
          simp [cfgContEnv, hcts] at hct
          exact Or.inr (Or.inr ⟨none, _, Step.stepContainerPublishIso hg hgid hcode henv hcell hcts hct.1⟩)
      | @containerPublishImm _ _ _ fam cid _ _ _ hgx hct hne _ _ =>
        obtain ⟨loc, _, henv, _, _⟩ := env_of_tyEnv hwf hg hgx
        cases hcts : cfg.containers cid with
        | none => simp [cfgContEnv, hcts] at hct
        | some ct =>
          simp [cfgContEnv, hcts] at hct
          exact Or.inr (Or.inr ⟨none, _, Step.stepContainerPublishImm hg hgid hcode henv hcts hct.1 hne⟩)
      | @containerLoad _ _ _ fam dst cid _ _ _ hct hne _ =>
        cases hcts : cfg.containers cid with
        | none => simp [cfgContEnv, hcts] at hct
        | some ct =>
          simp [cfgContEnv, hcts] at hct
          cases hc : ct.contents with
          | nil =>
            exact Or.inr (Or.inl ⟨g, t, hg, Or.inr (Or.inr (Or.inl ⟨fam, dst, cid, rest, ct, hcode, hcts, hc⟩))⟩)
          | cons loc crest =>
            exact Or.inr (Or.inr ⟨none, _, Step.stepContainerLoad hg hgid hcode hcts hct.1 hne hc⟩)
      | @containerPoolGet _ _ _ dst cid _ _ _ hct _ =>
        cases hcts : cfg.containers cid with
        | none => simp [cfgContEnv, hcts] at hct
        | some ct =>
          simp [cfgContEnv, hcts] at hct
          cases hc : ct.contents with
          | nil =>
            exact Or.inr (Or.inl ⟨g, t, hg, Or.inr (Or.inr (Or.inr ⟨dst, cid, rest, ct, hcode, hcts, hc⟩))⟩)
          | cons loc crest =>
            have hmem : loc ∈ ct.contents := by rw [hc]; simp
            obtain ⟨cell, hcell, _⟩ := (hwf.contSound cid ct hcts).2 loc hmem
            exact Or.inr (Or.inr ⟨none, _, Step.stepContainerPoolGet hg hgid hcode hcts hct.1 hc hcell⟩)

/-! ### Helper lemmas for Preservation -/

private theorem no_other_var_when_iso_unborrowed {cfg : Config} (hwf : WFConfig cfg)
    {g : Gid} {t : Goroutine} {B : List StaticBorrow} {x : Var} {loc : Loc}
    (hg : cfg.goroutines g = some t)
    (hbt : ∀ b ∈ t.borrows, ∃ e ∈ B, e.bvar = b.var ∧ t.env e.ovar = some (b.loc, .iso))
    (hx : t.env x = some (loc, .iso))
    (hnb : NoStaticBorrows B x) :
    ∀ y cap, y ≠ x → t.env y ≠ some (loc, cap) := by
  intro y cap hne hy
  obtain ⟨_, b, hbmem, _, hbloc⟩ := hwf.isoUniqueInEnv g t x y loc cap hg hx hy hne
  obtain ⟨e, hem, _, heovar⟩ := hbt b hbmem
  rw [hbloc] at heovar
  by_cases heq : e.ovar = x
  · exact hnb e hem heq
  · obtain ⟨hcap, _⟩ := hwf.isoUniqueInEnv g t x e.ovar loc .iso hg hx heovar heq
    cases hcap with
    | inl h => cases h
    | inr h => cases h

private theorem no_other_goroutine_binds_unique {cfg : Config} (hwf : WFConfig cfg)
    {g g' : Gid} {t' : Goroutine} {loc : Loc} {cell : HeapCell} {y : Var} {cap : Cap}
    (hcell : cfg.heap loc = some cell)
    (hown : cell.owner = .uniqueOwner g)
    (hg' : cfg.goroutines g' = some t')
    (hne : g' ≠ g)
    (hy : t'.env y = some (loc, cap)) : False := by
  obtain ⟨cell', hcell', hmatch⟩ := hwf.envSound g' t' y loc cap hg' hy
  rw [hcell] at hcell'; injection hcell' with hceq; subst hceq
  cases cap <;> simp [CapMatchesOwner, hown] at hmatch
  all_goals exact hne hmatch.symm

private theorem no_goroutine_binds_inChannel {cfg : Config} (hwf : WFConfig cfg)
    {g' : Gid} {t' : Goroutine} {loc : Loc} {cell : HeapCell} {ch : ChanId} {y : Var} {cap : Cap}
    (hcell : cfg.heap loc = some cell)
    (hown : cell.owner = .inChannel ch)
    (hg' : cfg.goroutines g' = some t')
    (hy : t'.env y = some (loc, cap)) : False := by
  obtain ⟨cell', hcell', hmatch⟩ := hwf.envSound g' t' y loc cap hg' hy
  rw [hcell] at hcell'; injection hcell' with hceq; subst hceq
  cases cap <;> simp [CapMatchesOwner, hown] at hmatch

private theorem no_goroutine_binds_inPool {cfg : Config} (hwf : WFConfig cfg)
    {g' : Gid} {t' : Goroutine} {loc : Loc} {cell : HeapCell} {cid : ContId} {y : Var} {cap : Cap}
    (hcell : cfg.heap loc = some cell)
    (hown : cell.owner = .inPool cid)
    (hg' : cfg.goroutines g' = some t')
    (hy : t'.env y = some (loc, cap)) : False := by
  obtain ⟨cell', hcell', hmatch⟩ := hwf.envSound g' t' y loc cap hg' hy
  rw [hcell] at hcell'; injection hcell' with hceq; subst hceq
  cases cap <;> simp [CapMatchesOwner, hown] at hmatch

private theorem unique_not_in_channel {cfg : Config} (hwf : WFConfig cfg)
    {g : Gid} {loc : Loc} {cell : HeapCell} {ch : ChanId} {cs : ChanState}
    (hcell : cfg.heap loc = some cell)
    (hown : cell.owner = .uniqueOwner g)
    (hcs : cfg.channels ch = some cs)
    (hmem : loc ∈ cs.queue) : False := by
  obtain ⟨hcross, _, hq⟩ := hwf.chanSound ch cs hcs
  obtain ⟨cell', hcell', _, hiso, himm, hmu⟩ := hq loc hmem
  rw [hcell] at hcell'; injection hcell' with hceq; subst hceq
  cases hcap : cs.elemCap with
  | iso => have := (hiso hcap).1; rw [hown] at this; cases this
  | imm => have := (himm hcap).1; rw [hown] at this; cases this
  | mutexGuarded mu => have := hmu mu hcap; rw [hown] at this; cases this
  | mub => simp [CanCrossGoroutine, hcap] at hcross
  | rob => simp [CanCrossGoroutine, hcap] at hcross

private theorem unique_not_in_container {cfg : Config} (hwf : WFConfig cfg)
    {g : Gid} {loc : Loc} {cell : HeapCell} {cid : ContId} {ct : ContainerState}
    (hcell : cfg.heap loc = some cell)
    (hown : cell.owner = .uniqueOwner g)
    (hct : cfg.containers cid = some ct)
    (hmem : loc ∈ ct.contents) : False := by
  obtain ⟨cell', hcell', _, _, hpool, hshared⟩ := (hwf.contSound cid ct hct).2 loc hmem
  rw [hcell] at hcell'; injection hcell' with hceq; subst hceq
  by_cases hp : ct.family = .syncPool
  · have := hpool hp; rw [hown] at this; cases this
  · have := hshared hp; rw [hown] at this; cases this

private theorem inChannel_not_in_other_channel {cfg : Config} (hwf : WFConfig cfg)
    {ch ch' : ChanId} {cs' : ChanState} {loc : Loc} {cell : HeapCell}
    (hcell : cfg.heap loc = some cell)
    (hown : cell.owner = .inChannel ch)
    (hcs' : cfg.channels ch' = some cs')
    (hne : ch' ≠ ch)
    (hmem : loc ∈ cs'.queue) : False := by
  obtain ⟨hcross, _, hq⟩ := hwf.chanSound ch' cs' hcs'
  obtain ⟨cell', hcell', _, hiso, himm, hmu⟩ := hq loc hmem
  rw [hcell] at hcell'; injection hcell' with hceq; subst hceq
  cases hcap : cs'.elemCap with
  | iso => have := (hiso hcap).1; rw [hown] at this; injection this with heq; exact hne heq.symm
  | imm => have := (himm hcap).1; rw [hown] at this; cases this
  | mutexGuarded mu => have := hmu mu hcap; rw [hown] at this; cases this
  | mub => simp [CanCrossGoroutine, hcap] at hcross
  | rob => simp [CanCrossGoroutine, hcap] at hcross

private theorem inChannel_not_in_container {cfg : Config} (hwf : WFConfig cfg)
    {ch : ChanId} {cid : ContId} {ct : ContainerState} {loc : Loc} {cell : HeapCell}
    (hcell : cfg.heap loc = some cell)
    (hown : cell.owner = .inChannel ch)
    (hct : cfg.containers cid = some ct)
    (hmem : loc ∈ ct.contents) : False := by
  obtain ⟨cell', hcell', _, _, hpool, hshared⟩ := (hwf.contSound cid ct hct).2 loc hmem
  rw [hcell] at hcell'; injection hcell' with hceq; subst hceq
  by_cases hp : ct.family = .syncPool
  · have := hpool hp; rw [hown] at this; cases this
  · have := hshared hp; rw [hown] at this; cases this

private theorem inPool_not_in_channel {cfg : Config} (hwf : WFConfig cfg)
    {cid : ContId} {ch : ChanId} {cs : ChanState} {loc : Loc} {cell : HeapCell}
    (hcell : cfg.heap loc = some cell)
    (hown : cell.owner = .inPool cid)
    (hcs : cfg.channels ch = some cs)
    (hmem : loc ∈ cs.queue) : False := by
  obtain ⟨hcross, _, hq⟩ := hwf.chanSound ch cs hcs
  obtain ⟨cell', hcell', _, hiso, himm, hmu⟩ := hq loc hmem
  rw [hcell] at hcell'; injection hcell' with hceq; subst hceq
  cases hcap : cs.elemCap with
  | iso => have := (hiso hcap).1; rw [hown] at this; cases this
  | imm => have := (himm hcap).1; rw [hown] at this; cases this
  | mutexGuarded mu => have := hmu mu hcap; rw [hown] at this; cases this
  | mub => simp [CanCrossGoroutine, hcap] at hcross
  | rob => simp [CanCrossGoroutine, hcap] at hcross

private theorem inPool_not_in_other_container {cfg : Config} (hwf : WFConfig cfg)
    {cid cid' : ContId} {ct' : ContainerState} {loc : Loc} {cell : HeapCell}
    (hcell : cfg.heap loc = some cell)
    (hown : cell.owner = .inPool cid)
    (hct' : cfg.containers cid' = some ct')
    (hne : cid' ≠ cid)
    (hmem : loc ∈ ct'.contents) : False := by
  obtain ⟨cell', hcell', _, _, hpool, hshared⟩ := (hwf.contSound cid' ct' hct').2 loc hmem
  rw [hcell] at hcell'; injection hcell' with hceq; subst hceq
  by_cases hp : ct'.family = .syncPool
  · have := hpool hp; rw [hown] at this; injection this with heq; exact hne heq.symm
  · have := hshared hp; rw [hown] at this; cases this

private theorem unique_cell_quiescent {cfg : Config} (hwf : WFConfig cfg)
    {g : Gid} {t : Goroutine} {loc : Loc} {cell : HeapCell}
    (hg : cfg.goroutines g = some t)
    (hcell : cfg.heap loc = some cell)
    (hown : cell.owner = .uniqueOwner g)
    (hnotw1 : ∀ x v rest, t.code ≠ .writeW1Continue x v :: rest) :
    cell.pending = none := by
  cases hp : cell.pending with
  | none => rfl
  | some p =>
    obtain ⟨g', target⟩ := p
    have hh := hwf.heapHeaderWF loc cell hcell
    rw [hp] at hh
    obtain ⟨_, _, t', x', cap', rest', hg', hcode', henv', _⟩ := hh
    by_cases hgg : g' = g
    · subst hgg
      rw [hg] at hg'; injection hg' with hteq; subst hteq
      exact absurd hcode' (hnotw1 x' target rest')
    · exact False.elim (no_other_goroutine_binds_unique hwf hcell hown hg' hgg henv')

private theorem readable_cell_quiescent {cfg : Config} (hwf : WFConfig cfg)
    {g : Gid} {t : Goroutine} {x : Var} {loc : Loc} {cap : Cap} {cell : HeapCell}
    (hg : cfg.goroutines g = some t)
    (henv : t.env x = some (loc, cap))
    (hcr : CapCanRead cap t.locks)
    (hcell : cfg.heap loc = some cell)
    (hnotw1 : ∀ x' v rest, t.code ≠ .writeW1Continue x' v :: rest) :
    cell.pending = none := by
  cases hp : cell.pending with
  | none => rfl
  | some p =>
    obtain ⟨g', target⟩ := p
    have hh := hwf.heapHeaderWF loc cell hcell
    rw [hp] at hh
    obtain ⟨_, _, t', x', cap', rest', hg', hcode', henv', hcw'⟩ := hh
    have hgg : g' = g := write_excludes_other_goroutine hwf hg' hg henv' henv hcw' hcr
    subst hgg
    rw [hg] at hg'; injection hg' with hteq; subst hteq
    exact absurd hcode' (hnotw1 x' target rest')

private theorem goroutineTyEnv_heap_same_ty {cfg cfg' : Config} {t : Goroutine}
    (hheq : ∀ loc cell, cfg.heap loc = some cell → ∃ cell', cfg'.heap loc = some cell' ∧ cell'.ty = cell.ty)
    (hsound : ∀ v loc cap, t.env v = some (loc, cap) → ∃ cell, cfg.heap loc = some cell) :
    goroutineTyEnv cfg' t = goroutineTyEnv cfg t := by
  funext v
  simp only [goroutineTyEnv]
  cases hv : t.env v with
  | none => rfl
  | some p =>
    obtain ⟨loc, cap⟩ := p
    obtain ⟨cell, hcell⟩ := hsound v loc cap hv
    obtain ⟨cell', hcell', hty⟩ := hheq loc cell hcell
    simp [hcell, hcell', hty]

private theorem goroutineTyEnv_env_update {cfg : Config} {t : Goroutine} {x : Var}
    {loc : Loc} {cap : Cap} {cell : HeapCell}
    (hcell : cfg.heap loc = some cell) :
    goroutineTyEnv cfg { t with env := fnUpdate t.env x (some (loc, cap)) } =
    fnUpdate (goroutineTyEnv cfg t) x (some (cap, cell.ty)) := by
  funext v
  by_cases h : v = x
  · subst h; simp [goroutineTyEnv, hcell]
  · simp [goroutineTyEnv, h]

private theorem goroutineTyEnv_env_clear {cfg : Config} {t : Goroutine} {x : Var} :
    goroutineTyEnv cfg { t with env := fnUpdate t.env x none } =
    fnUpdate (goroutineTyEnv cfg t) x none := by
  funext v
  by_cases h : v = x
  · subst h; simp [goroutineTyEnv]
  · simp [goroutineTyEnv, h]

private theorem cfgChanEnv_update_same {cfg : Config} {ch : ChanId} {cs cs' : ChanState}
    (hcs : cfg.channels ch = some cs) (hcap : cs'.elemCap = cs.elemCap) (hty : cs'.elemTy = cs.elemTy) :
    cfgChanEnv { cfg with channels := fnUpdate cfg.channels ch (some cs') } = cfgChanEnv cfg := by
  funext c
  by_cases h : c = ch
  · subst h; simp [cfgChanEnv, hcs, hcap, hty]
  · simp [cfgChanEnv, h]

private theorem cfgContEnv_update_same {cfg : Config} {cid : ContId} {ct ct' : ContainerState}
    (hct : cfg.containers cid = some ct) (hfam : ct'.family = ct.family) (hty : ct'.elemTy = ct.elemTy) :
    cfgContEnv { cfg with containers := fnUpdate cfg.containers cid (some ct') } = cfgContEnv cfg := by
  funext c
  by_cases h : c = cid
  · subst h; simp [cfgContEnv, hct, hfam, hty]
  · simp [cfgContEnv, h]

private theorem nodup_append_singleton {α : Type} :
    ∀ {l : List α} {a : α}, l.Nodup → a ∉ l → (l ++ [a]).Nodup
  | [], a, _, _ => (by simp [List.Nodup])
  | x :: xs, a, hnd, hnot => by
    rw [List.cons_append, List.nodup_cons]
    have hxnot : x ∉ xs := (List.nodup_cons.mp hnd).1
    have hxsnd : xs.Nodup := (List.nodup_cons.mp hnd).2
    have hxa : x ≠ a := fun h => hnot (by simp [h])
    have hanot : a ∉ xs := fun h => hnot (by simp [h])
    refine ⟨?_, nodup_append_singleton hxsnd hanot⟩
    simp [hxnot, hxa]

/-! ### Theorem 4: Preservation -/

/-- Every small-step transition preserves the global well-formedness invariant `WFConfig`. -/
theorem preservation {cfg cfg' : Config} {acc : Option MemAccess}
    (hwf : WFConfig cfg) (hstep : Step cfg acc cfg') :
    WFConfig cfg' := by
  cases hstep with
  | @stepAlloc g t dst ty cap v rest hg hgid hcode =>
    obtain ⟨B, hbt, hct⟩ := hwf.codeTyped g t hg
    have hnc := hwf.tailNoCont g t _ rest hg hcode
    rw [hcode] at hct
    cases hct with
    | alloc hdstNone hhwf hcapOk hrest =>
      have hdstEnv : t.env dst = none := env_none_of_tyEnv_none hwf hg hdstNone
      have hheq : ∀ loc cell, cfg.heap loc = some cell →
          ∃ cell', fnUpdate cfg.heap cfg.nextLoc
            (some { ty := ty, val := v, pending := none, owner := initOwnerForCap g cap }) loc = some cell' ∧
            cell'.ty = cell.ty := by
        intro loc cell hcell
        have hne : loc ≠ cfg.nextLoc := Nat.ne_of_lt (hwf.heapBound loc cell hcell)
        exact ⟨cell, by simp [hne, hcell], rfl⟩
      refine {
        heapBound := fun loc cell h => by
          by_cases heq : loc = cfg.nextLoc
          · subst heq; exact Nat.lt_succ_self _
          · simp [heq] at h; exact Nat.lt_succ_of_lt (hwf.heapBound loc cell h)
        gidBound := fun g' t' hg' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.gidBound g t hg
          · simp [heq] at hg'; exact hwf.gidBound g' t' hg'
        envSound := fun g' t' x loc c hg' hx => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            by_cases hxd : x = dst
            · subst hxd; simp at hx; obtain ⟨rfl, rfl⟩ := hx
              refine ⟨{ ty := ty, val := v, pending := none, owner := initOwnerForCap g cap }, by simp, ?_⟩
              rcases hcapOk with rfl | ⟨rfl, _⟩ | ⟨mu, rfl⟩ <;> simp [CapMatchesOwner, initOwnerForCap]
            · simp [hxd] at hx
              obtain ⟨cell, hcell, hm⟩ := hwf.envSound g t x loc c hg hx
              have hne : loc ≠ cfg.nextLoc := Nat.ne_of_lt (hwf.heapBound loc cell hcell)
              exact ⟨cell, by simp [hne, hcell], hm⟩
          · simp [heq] at hg'
            obtain ⟨cell, hcell, hm⟩ := hwf.envSound g' t' x loc c hg' hx
            have hne : loc ≠ cfg.nextLoc := Nat.ne_of_lt (hwf.heapBound loc cell hcell)
            exact ⟨cell, by simp [hne, hcell], hm⟩
        isoUniqueInEnv := fun g' t' x y loc c hg' hx hy hne => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            by_cases hxd : x = dst
            · subst hxd; simp at hx; obtain ⟨rfl, _⟩ := hx
              simp [hne] at hy
              obtain ⟨cell, hcell, _⟩ := hwf.envSound g t y cfg.nextLoc c hg hy
              exact absurd (hwf.heapBound _ _ hcell) (Nat.lt_irrefl _)
            · simp [hxd] at hx
              by_cases hyd : y = dst
              · subst hyd; simp at hy; obtain ⟨rfl, _⟩ := hy
                obtain ⟨cell, hcell, _⟩ := hwf.envSound g t x cfg.nextLoc .iso hg hx
                exact absurd (hwf.heapBound _ _ hcell) (Nat.lt_irrefl _)
              · simp [hyd] at hy
                exact hwf.isoUniqueInEnv g t x y loc c hg hx hy hne
          · simp [heq] at hg'
            exact hwf.isoUniqueInEnv g' t' x y loc c hg' hx hy hne
        lockSound := fun g' t' mu hg' hmu => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.lockSound g t mu hg hmu
          · simp [heq] at hg'; exact hwf.lockSound g' t' mu hg' hmu
        chanSound := fun ch cs hcs => by
          obtain ⟨hc0, hc1, hq⟩ := hwf.chanSound ch cs hcs
          refine ⟨hc0, hc1, fun loc hmem => ?_⟩
          obtain ⟨cell, hcell, h1, h2, h3, h4⟩ := hq loc hmem
          have hne : loc ≠ cfg.nextLoc := Nat.ne_of_lt (hwf.heapBound loc cell hcell)
          exact ⟨cell, by simp [hne, hcell], h1, h2, h3, h4⟩
        contSound := fun cid ct hct => by
          obtain ⟨hc1, hq⟩ := hwf.contSound cid ct hct
          refine ⟨hc1, fun loc hmem => ?_⟩
          obtain ⟨cell, hcell, h1, h2, h3, h4⟩ := hq loc hmem
          have hne : loc ≠ cfg.nextLoc := Nat.ne_of_lt (hwf.heapBound loc cell hcell)
          exact ⟨cell, by simp [hne, hcell], h1, h2, h3, h4⟩
        heapHeaderWF := fun loc cell hcell => by
          by_cases heq : loc = cfg.nextLoc
          · subst heq; simp at hcell; subst hcell; exact hhwf
          · simp [heq] at hcell
            have hh := hwf.heapHeaderWF loc cell hcell
            cases hp : cell.pending with
            | none => rw [hp] at hh; exact hh
            | some p =>
              rw [hp] at hh
              obtain ⟨h1, h2, t', x', c', rest', hg', hcode', henv', hcw'⟩ := hh
              have hneG : p.1 ≠ g := by
                intro heqg; subst heqg
                rw [hg] at hg'; injection hg' with hteq; subst hteq
                rw [hcode] at hcode'; cases hcode'
              exact ⟨h1, h2, t', x', c', rest', by simp [hneG, hg'], hcode', henv', hcw'⟩
        readLatchWF := fun g' t' x' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_readW1 hnc hcode')
          · simp [heq] at hg'
            obtain ⟨loc, c, cell, w0, h1, h2, h3, h4, h5⟩ := hwf.readLatchWF g' t' x' rest' hg' hcode'
            have hne : loc ≠ cfg.nextLoc := Nat.ne_of_lt (hwf.heapBound loc cell h3)
            exact ⟨loc, c, cell, w0, h1, h2, by simp [hne, h3], h4, h5⟩
        tailNoCont := fun g' t' i' r' hg' hc' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; simp at hc'; rw [hc'] at hnc; exact noCont_tail hnc
          · simp [heq] at hg'; exact hwf.tailNoCont g' t' i' r' hg' hc'
        writePendingWF := fun g' t' x' v' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_writeW1 hnc hcode')
          · simp [heq] at hg'
            obtain ⟨loc, c, cell, h1, h2, h3⟩ := hwf.writePendingWF g' t' x' v' rest' hg' hcode'
            have hne : loc ≠ cfg.nextLoc := Nat.ne_of_lt (hwf.heapBound loc cell h2)
            exact ⟨loc, c, cell, h1, by simp [hne, h2], h3⟩
        codeTyped := fun g' t' hg' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            refine ⟨B, ?_, ?_⟩
            · intro b hb
              obtain ⟨e, heB, hebvar, heovar⟩ := hbt b hb
              have hne : e.ovar ≠ dst := fun h => by rw [h, hdstEnv] at heovar; cases heovar
              exact ⟨e, heB, hebvar, by simp [hne, heovar]⟩
            · have htyEq : goroutineTyEnv { cfg with
                  nextLoc := cfg.nextLoc + 1
                  heap := fnUpdate cfg.heap cfg.nextLoc
                    (some { ty := ty, val := v, pending := none, owner := initOwnerForCap g cap })
                  goroutines := fnUpdate cfg.goroutines g
                    (some { t with code := rest, env := fnUpdate t.env dst (some (cfg.nextLoc, cap)) }) }
                  { t with code := rest, env := fnUpdate t.env dst (some (cfg.nextLoc, cap)) } =
                  fnUpdate (goroutineTyEnv cfg t) dst (some (cap, ty)) := by
                funext x
                by_cases hxd : x = dst
                · subst hxd; simp [goroutineTyEnv]
                · simp only [goroutineTyEnv, fnUpdate_ne _ _ _ _ hxd]
                  cases hx : t.env x with
                  | none => rfl
                  | some p =>
                    obtain ⟨loc, c⟩ := p
                    obtain ⟨cell, hcell, _⟩ := hwf.envSound g t x loc c hg hx
                    have hne : loc ≠ cfg.nextLoc := Nat.ne_of_lt (hwf.heapBound loc cell hcell)
                    simp [hne, hcell]
              rw [htyEq]
              exact hrest
          · simp [heq] at hg'
            obtain ⟨B', hbt', hct'⟩ := hwf.codeTyped g' t' hg'
            refine ⟨B', hbt', ?_⟩
            have htyEq : goroutineTyEnv { cfg with
                nextLoc := cfg.nextLoc + 1
                heap := fnUpdate cfg.heap cfg.nextLoc
                  (some { ty := ty, val := v, pending := none, owner := initOwnerForCap g cap })
                goroutines := fnUpdate cfg.goroutines g
                  (some { t with code := rest, env := fnUpdate t.env dst (some (cfg.nextLoc, cap)) }) } t' =
                goroutineTyEnv cfg t' :=
              goroutineTyEnv_heap_same_ty hheq
                (fun v loc c hv => let ⟨cell, hc, _⟩ := hwf.envSound g' t' v loc c hg' hv; ⟨cell, hc⟩)
            rw [htyEq]
            exact hct'
      }

  | @stepReadW0 g t x loc cap cell rest hg hgid hcode henv hcell =>
    obtain ⟨B, hbt, hct⟩ := hwf.codeTyped g t hg
    have hnc := hwf.tailNoCont g t _ rest hg hcode
    rw [hcode] at hct
    cases hct with
    | readHeader hgx hcr hrest =>
      have hcr' : CapCanRead cap t.locks := by
        simp only [goroutineTyEnv, henv, hcell, Option.map] at hgx
        injection hgx with hp
        cases hp
        exact hcr
      have hpend : cell.pending = none :=
        readable_cell_quiescent hwf hg henv hcr' hcell (fun x' v' r' hc => by rw [hcode] at hc; cases hc)
      refine {
        heapBound := hwf.heapBound
        gidBound := fun g' t' hg' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.gidBound g t hg
          · simp [heq] at hg'; exact hwf.gidBound g' t' hg'
        envSound := fun g' t' y l c hg' hy => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.envSound g t y l c hg hy
          · simp [heq] at hg'; exact hwf.envSound g' t' y l c hg' hy
        isoUniqueInEnv := fun g' t' x1 y1 l c hg' hx1 hy1 hne => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.isoUniqueInEnv g t x1 y1 l c hg hx1 hy1 hne
          · simp [heq] at hg'; exact hwf.isoUniqueInEnv g' t' x1 y1 l c hg' hx1 hy1 hne
        lockSound := fun g' t' mu hg' hmu => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.lockSound g t mu hg hmu
          · simp [heq] at hg'; exact hwf.lockSound g' t' mu hg' hmu
        chanSound := hwf.chanSound
        contSound := hwf.contSound
        heapHeaderWF := fun l c hc => by
          have hh := hwf.heapHeaderWF l c hc
          cases hp : c.pending with
          | none => rw [hp] at hh; exact hh
          | some p =>
            rw [hp] at hh
            obtain ⟨h1, h2, t', x', c', rest', hg', hcode', henv', hcw'⟩ := hh
            have hneG : p.1 ≠ g := by
              intro heqg; subst heqg
              rw [hg] at hg'; injection hg' with hteq; subst hteq
              rw [hcode] at hcode'; cases hcode'
            exact ⟨h1, h2, t', x', c', rest', by simp [hneG, hg'], hcode', henv', hcw'⟩
        readLatchWF := fun g' t' x' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            simp at hcode'; obtain ⟨rfl, rfl⟩ := hcode'
            exact ⟨loc, cap, cell, cell.val.w0, henv, rfl, hcell, hpend, rfl⟩
          · simp [heq] at hg'; exact hwf.readLatchWF g' t' x' rest' hg' hcode'
        tailNoCont := fun g' t' i' r' hg' hc' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            simp at hc'; obtain ⟨_, rfl⟩ := hc'; exact hnc
          · simp [heq] at hg'; exact hwf.tailNoCont g' t' i' r' hg' hc'
        writePendingWF := fun g' t' x' v' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; simp at hcode'
          · simp [heq] at hg'; exact hwf.writePendingWF g' t' x' v' rest' hg' hcode'
        codeTyped := fun g' t' hg' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            exact ⟨B, hbt, CodeTyped.readW1Continue hgx hcr hrest⟩
          · simp [heq] at hg'; exact hwf.codeTyped g' t' hg'
      }

  | @stepReadW1 g t x loc cap cell rest hg hgid hcode henv hcell =>
    obtain ⟨B, hbt, hct⟩ := hwf.codeTyped g t hg
    have hnc := hwf.tailNoCont g t _ rest hg hcode
    rw [hcode] at hct
    cases hct with
    | readW1Continue _ _ hrest =>
      refine {
        heapBound := hwf.heapBound
        gidBound := fun g' t' hg' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.gidBound g t hg
          · simp [heq] at hg'; exact hwf.gidBound g' t' hg'
        envSound := fun g' t' y l c hg' hy => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.envSound g t y l c hg hy
          · simp [heq] at hg'; exact hwf.envSound g' t' y l c hg' hy
        isoUniqueInEnv := fun g' t' x1 y1 l c hg' hx1 hy1 hne => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.isoUniqueInEnv g t x1 y1 l c hg hx1 hy1 hne
          · simp [heq] at hg'; exact hwf.isoUniqueInEnv g' t' x1 y1 l c hg' hx1 hy1 hne
        lockSound := fun g' t' mu hg' hmu => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.lockSound g t mu hg hmu
          · simp [heq] at hg'; exact hwf.lockSound g' t' mu hg' hmu
        chanSound := hwf.chanSound
        contSound := hwf.contSound
        heapHeaderWF := fun l c hc => by
          have hh := hwf.heapHeaderWF l c hc
          cases hp : c.pending with
          | none => rw [hp] at hh; exact hh
          | some p =>
            rw [hp] at hh
            obtain ⟨h1, h2, t', x', c', rest', hg', hcode', henv', hcw'⟩ := hh
            have hneG : p.1 ≠ g := by
              intro heqg; subst heqg
              rw [hg] at hg'; injection hg' with hteq; subst hteq
              rw [hcode] at hcode'; cases hcode'
            exact ⟨h1, h2, t', x', c', rest', by simp [hneG, hg'], hcode', henv', hcw'⟩
        readLatchWF := fun g' t' x' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_readW1 hnc hcode')
          · simp [heq] at hg'; exact hwf.readLatchWF g' t' x' rest' hg' hcode'
        tailNoCont := fun g' t' i' r' hg' hc' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; simp at hc'; rw [hc'] at hnc; exact noCont_tail hnc
          · simp [heq] at hg'; exact hwf.tailNoCont g' t' i' r' hg' hc'
        writePendingWF := fun g' t' x' v' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_writeW1 hnc hcode')
          · simp [heq] at hg'; exact hwf.writePendingWF g' t' x' v' rest' hg' hcode'
        codeTyped := fun g' t' hg' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact ⟨B, hbt, hrest⟩
          · simp [heq] at hg'; exact hwf.codeTyped g' t' hg'
      }

  | @stepWriteW0 g t x loc cap cell v rest hg hgid hcode henv hcell =>
    obtain ⟨B, hbt, hct⟩ := hwf.codeTyped g t hg
    have hnc := hwf.tailNoCont g t _ rest hg hcode
    rw [hcode] at hct
    cases hct with
    | writeHeader hgx hcw hnb hhwf hrest =>
      have hpair := hgx
      simp only [goroutineTyEnv, henv, hcell, Option.map] at hpair
      injection hpair with hp
      cases hp
      have hheq : ∀ l c, cfg.heap l = some c →
          ∃ c', fnUpdate cfg.heap loc
            (some { cell with val := { cell.val with w0 := v.w0 }, pending := some (g, v) }) l = some c' ∧
            c'.ty = c.ty := by
        intro l c hc
        by_cases hll : l = loc
        · subst l; rw [hcell] at hc; injection hc with hceq; subst hceq
          exact ⟨{ cell with val := { cell.val with w0 := v.w0 }, pending := some (g, v) }, by simp, rfl⟩
        · exact ⟨c, by simp [hll, hc], rfl⟩
      have hownW : cell.owner = .uniqueOwner g ∨ ∃ mu, cell.owner = .lockedBy mu := by
        obtain ⟨c2, hc2, hm⟩ := hwf.envSound g t x loc cap hg henv
        rw [hcell] at hc2; injection hc2 with hceq; subst hceq
        cases cap with
        | iso | mub => exact Or.inl hm
        | rob | imm => simp [CapCanWrite] at hcw
        | mutexGuarded mu => exact Or.inr ⟨mu, hm⟩
      refine {
        heapBound := fun l c hc => by
          by_cases hll : l = loc
          · subst l; exact hwf.heapBound loc cell hcell
          · simp [hll] at hc; exact hwf.heapBound l c hc
        gidBound := fun g' t' hg' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.gidBound g t hg
          · simp [heq] at hg'; exact hwf.gidBound g' t' hg'
        envSound := fun g' t' y l c hg' hy => by
          have hsound' : ∃ cell', cfg.heap l = some cell' ∧ CapMatchesOwner g' c cell'.owner := by
            by_cases heq : g' = g
            · subst g'; simp at hg'; subst hg'; exact hwf.envSound g t y l c hg hy
            · simp [heq] at hg'; exact hwf.envSound g' t' y l c hg' hy
          obtain ⟨cell', hc', hm'⟩ := hsound'
          by_cases hll : l = loc
          · subst l; rw [hcell] at hc'; injection hc' with hceq; subst hceq
            exact ⟨{ cell with val := { cell.val with w0 := v.w0 }, pending := some (g, v) }, by simp, hm'⟩
          · exact ⟨cell', by simp [hll, hc'], hm'⟩
        isoUniqueInEnv := fun g' t' x1 y1 l c hg' hx1 hy1 hne => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.isoUniqueInEnv g t x1 y1 l c hg hx1 hy1 hne
          · simp [heq] at hg'; exact hwf.isoUniqueInEnv g' t' x1 y1 l c hg' hx1 hy1 hne
        lockSound := fun g' t' mu hg' hmu => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.lockSound g t mu hg hmu
          · simp [heq] at hg'; exact hwf.lockSound g' t' mu hg' hmu
        chanSound := fun ch cs hcs => by
          obtain ⟨hc0, hc1, hq⟩ := hwf.chanSound ch cs hcs
          refine ⟨hc0, hc1, fun l hmem => ?_⟩
          obtain ⟨c, hc, h1, h2, h3, h4⟩ := hq l hmem
          by_cases hll : l = loc
          · subst l; rw [hcell] at hc; injection hc with hceq; subst hceq
            refine ⟨{ cell with val := { cell.val with w0 := v.w0 }, pending := some (g, v) }, by simp, h1, ?_, ?_, h4⟩
            · intro hiso; have hown := (h2 hiso).1; rcases hownW with h | ⟨_, h⟩ <;> (rw [h] at hown; cases hown)
            · intro himm; have hown := (h3 himm).1; rcases hownW with h | ⟨_, h⟩ <;> (rw [h] at hown; cases hown)
          · exact ⟨c, by simp [hll, hc], h1, h2, h3, h4⟩
        contSound := fun cid ct hct => by
          obtain ⟨hc1, hq⟩ := hwf.contSound cid ct hct
          refine ⟨hc1, fun l hmem => ?_⟩
          obtain ⟨c, hc, h1, h2, h3, h4⟩ := hq l hmem
          by_cases hll : l = loc
          · subst l; rw [hcell] at hc; injection hc with hceq; subst hceq
            by_cases hp : ct.family = .syncPool
            · have hown := h3 hp; rcases hownW with h | ⟨_, h⟩ <;> (rw [h] at hown; cases hown)
            · have hown := h4 hp; rcases hownW with h | ⟨_, h⟩ <;> (rw [h] at hown; cases hown)
          · exact ⟨c, by simp [hll, hc], h1, h2, h3, h4⟩
        heapHeaderWF := fun l c hc => by
          by_cases hll : l = loc
          · subst l; simp at hc; subst hc
            exact ⟨hhwf, rfl, { t with code := .writeW1Continue x v :: rest }, x, cap, rest,
              by simp, rfl, henv, hcw⟩
          · simp [hll] at hc
            have hh := hwf.heapHeaderWF l c hc
            cases hp : c.pending with
            | none => rw [hp] at hh; exact hh
            | some p =>
              rw [hp] at hh
              obtain ⟨h1, h2, t', x', c', rest', hg', hcode', henv', hcw'⟩ := hh
              have hneG : p.1 ≠ g := by
                intro heqg; subst heqg
                rw [hg] at hg'; injection hg' with hteq; subst hteq
                rw [hcode] at hcode'; cases hcode'
              exact ⟨h1, h2, t', x', c', rest', by simp [hneG, hg'], hcode', henv', hcw'⟩
        readLatchWF := fun g' t' x' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; simp at hcode'
          · simp [heq] at hg'
            obtain ⟨l', c', cell', w0, h1, h2, h3, h4, h5⟩ := hwf.readLatchWF g' t' x' rest' hg' hcode'
            have hneL : l' ≠ loc := by
              intro hll; subst l'
              obtain ⟨B', _, hct'⟩ := hwf.codeTyped g' t' hg'
              rw [hcode'] at hct'
              cases hct' with
              | readW1Continue hgx' hcr' _ =>
                have hcrCap : CapCanRead c' t'.locks := by
                  simp only [goroutineTyEnv, h1, h3, Option.map] at hgx'
                  injection hgx' with hp
                  cases hp
                  exact hcr'
                exact heq (write_excludes_other_goroutine hwf hg hg' henv h1 hcw hcrCap).symm
            exact ⟨l', c', cell', w0, h1, h2, by simp [hneL, h3], h4, h5⟩
        tailNoCont := fun g' t' i' r' hg' hc' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; simp at hc'; obtain ⟨_, rfl⟩ := hc'; exact hnc
          · simp [heq] at hg'; exact hwf.tailNoCont g' t' i' r' hg' hc'
        writePendingWF := fun g' t' x' v' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            simp at hcode'; obtain ⟨⟨rfl, rfl⟩, rfl⟩ := hcode'
            exact ⟨loc, cap, { cell with val := { cell.val with w0 := v.w0 }, pending := some (g, v) }, henv, by simp, rfl⟩
          · simp [heq] at hg'
            obtain ⟨l', c', cell', h1, h2, h3⟩ := hwf.writePendingWF g' t' x' v' rest' hg' hcode'
            have hneL : l' ≠ loc := by
              intro hll; subst l'
              have hh := hwf.heapHeaderWF loc cell' h2
              rw [h3] at hh
              obtain ⟨_, _, t2, x2, c2, r2, hg2, _, henv2, hcw2⟩ := hh
              exact heq (write_excludes_other_goroutine hwf hg hg2 henv henv2 hcw (capCanWrite_imp_read hcw2)).symm
            exact ⟨l', c', cell', h1, by simp [hneL, h2], h3⟩
        codeTyped := fun g' t' hg' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            refine ⟨B, hbt, ?_⟩
            have htyEq : goroutineTyEnv
                { cfg with
                  heap := fnUpdate cfg.heap loc (some { cell with val := { cell.val with w0 := v.w0 }, pending := some (g, v) })
                  goroutines := fnUpdate cfg.goroutines g (some { t with code := .writeW1Continue x v :: rest }) }
                { t with code := .writeW1Continue x v :: rest } = goroutineTyEnv cfg t := by
              funext y; simp only [goroutineTyEnv]
              cases hy : t.env y with
              | none => rfl
              | some p =>
                obtain ⟨l, c⟩ := p
                obtain ⟨c', hc', _⟩ := hwf.envSound g t y l c hg hy
                obtain ⟨c'', hc'', hty⟩ := hheq l c' hc'
                simp [hc', hc'', hty]
            rw [htyEq]
            exact CodeTyped.writeW1Continue hgx hcw hnb hhwf hrest
          · simp [heq] at hg'
            obtain ⟨B', hbt', hct'⟩ := hwf.codeTyped g' t' hg'
            refine ⟨B', hbt', ?_⟩
            rw [goroutineTyEnv_heap_same_ty (cfg' := _) hheq
              (fun y l c hy => let ⟨c', hc', _⟩ := hwf.envSound g' t' y l c hg' hy; ⟨c', hc'⟩)]
            exact hct'
      }

  | @stepWriteW1 g t x loc cap cell v rest hg hgid hcode henv hcell =>
    obtain ⟨B, hbt, hct⟩ := hwf.codeTyped g t hg
    have hnc := hwf.tailNoCont g t _ rest hg hcode
    obtain ⟨loc', cap', cell', henv', hcell', hpend'⟩ := hwf.writePendingWF g t x v rest hg hcode
    rw [henv] at henv'; injection henv' with hp; cases hp
    rw [hcell] at hcell'; injection hcell' with hceq; subst hceq
    have hcellWF := hwf.heapHeaderWF loc cell hcell
    rw [hpend'] at hcellWF
    obtain ⟨hhwfV, hw0Eq, _⟩ := hcellWF
    rw [hcode] at hct
    cases hct with
    | writeW1Continue hgx hcw _ hhwf hrest =>
      have hpair := hgx
      simp only [goroutineTyEnv, henv, hcell, Option.map] at hpair
      injection hpair with hp2
      cases hp2
      have hvalEq : ({ cell.val with w1 := v.w1 } : HeaderVal) = v := by
        cases v; simp at hw0Eq ⊢; exact hw0Eq
      have hheq : ∀ l c, cfg.heap l = some c →
          ∃ c', fnUpdate cfg.heap loc
            (some { cell with val := { cell.val with w1 := v.w1 }, pending := none }) l = some c' ∧
            c'.ty = c.ty := by
        intro l c hc
        by_cases hll : l = loc
        · subst l; rw [hcell] at hc; injection hc with hceq2; subst hceq2
          exact ⟨{ cell with val := { cell.val with w1 := v.w1 }, pending := none }, by simp, rfl⟩
        · exact ⟨c, by simp [hll, hc], rfl⟩
      refine {
        heapBound := fun l c hc => by
          by_cases hll : l = loc
          · subst l; exact hwf.heapBound loc cell hcell
          · simp [hll] at hc; exact hwf.heapBound l c hc
        gidBound := fun g' t' hg' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.gidBound g t hg
          · simp [heq] at hg'; exact hwf.gidBound g' t' hg'
        envSound := fun g' t' y l c hg' hy => by
          have hsound' : ∃ cell', cfg.heap l = some cell' ∧ CapMatchesOwner g' c cell'.owner := by
            by_cases heq : g' = g
            · subst g'; simp at hg'; subst hg'; exact hwf.envSound g t y l c hg hy
            · simp [heq] at hg'; exact hwf.envSound g' t' y l c hg' hy
          obtain ⟨cell', hc', hm'⟩ := hsound'
          by_cases hll : l = loc
          · subst l; rw [hcell] at hc'; injection hc' with hceq2; subst hceq2
            exact ⟨{ cell with val := { cell.val with w1 := v.w1 }, pending := none }, by simp, hm'⟩
          · exact ⟨cell', by simp [hll, hc'], hm'⟩
        isoUniqueInEnv := fun g' t' x1 y1 l c hg' hx1 hy1 hne => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.isoUniqueInEnv g t x1 y1 l c hg hx1 hy1 hne
          · simp [heq] at hg'; exact hwf.isoUniqueInEnv g' t' x1 y1 l c hg' hx1 hy1 hne
        lockSound := fun g' t' mu hg' hmu => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.lockSound g t mu hg hmu
          · simp [heq] at hg'; exact hwf.lockSound g' t' mu hg' hmu
        chanSound := fun ch cs hcs => by
          obtain ⟨hc0, hc1, hq⟩ := hwf.chanSound ch cs hcs
          refine ⟨hc0, hc1, fun l hmem => ?_⟩
          obtain ⟨c, hc, h1, h2, h3, h4⟩ := hq l hmem
          by_cases hll : l = loc
          · subst l; rw [hcell] at hc; injection hc with hceq2; subst hceq2
            exact ⟨{ cell with val := { cell.val with w1 := v.w1 }, pending := none }, by simp, h1, fun hi => ⟨(h2 hi).1, rfl⟩, fun hi => ⟨(h3 hi).1, rfl⟩, h4⟩
          · exact ⟨c, by simp [hll, hc], h1, h2, h3, h4⟩
        contSound := fun cid ct hct => by
          obtain ⟨hc1, hq⟩ := hwf.contSound cid ct hct
          refine ⟨hc1, fun l hmem => ?_⟩
          obtain ⟨c, hc, h1, h2, h3, h4⟩ := hq l hmem
          by_cases hll : l = loc
          · subst l; rw [hcell] at hc; injection hc with hceq2; subst hceq2
            exact ⟨{ cell with val := { cell.val with w1 := v.w1 }, pending := none }, by simp, h1, rfl, h3, h4⟩
          · exact ⟨c, by simp [hll, hc], h1, h2, h3, h4⟩
        heapHeaderWF := fun l c hc => by
          by_cases hll : l = loc
          · subst l; simp at hc; subst hc; rw [hvalEq]; exact hhwfV
          · simp [hll] at hc
            have hh := hwf.heapHeaderWF l c hc
            cases hp : c.pending with
            | none => rw [hp] at hh; exact hh
            | some p =>
              rw [hp] at hh
              obtain ⟨h1, h2, t', x', c', rest', hg', hcode', henv2, hcw'⟩ := hh
              have hneG : p.1 ≠ g := by
                intro heqg; subst heqg
                rw [hg] at hg'; injection hg' with hteq; subst hteq
                rw [hcode] at hcode'; injection hcode' with hi _
                injection hi with hxEq _
                subst hxEq
                rw [henv] at henv2; injection henv2 with hp3
                exact hll (congrArg Prod.fst hp3).symm
              exact ⟨h1, h2, t', x', c', rest', by simp [hneG, hg'], hcode', henv2, hcw'⟩
        readLatchWF := fun g' t' x' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_readW1 hnc hcode')
          · simp [heq] at hg'
            obtain ⟨l', c', cell', w0, h1, h2, h3, h4, h5⟩ := hwf.readLatchWF g' t' x' rest' hg' hcode'
            have hneL : l' ≠ loc := by
              intro hll; subst l'; rw [hcell] at h3; injection h3 with hceq2; subst hceq2
              rw [hpend'] at h4; cases h4
            exact ⟨l', c', cell', w0, h1, h2, by simp [hneL, h3], h4, h5⟩
        tailNoCont := fun g' t' i' r' hg' hc' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; simp at hc'; rw [hc'] at hnc; exact noCont_tail hnc
          · simp [heq] at hg'; exact hwf.tailNoCont g' t' i' r' hg' hc'
        writePendingWF := fun g' t' x' v' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_writeW1 hnc hcode')
          · simp [heq] at hg'
            obtain ⟨l', c', cell', h1, h2, h3⟩ := hwf.writePendingWF g' t' x' v' rest' hg' hcode'
            have hneL : l' ≠ loc := by
              intro hll; subst l'; rw [hcell] at h2; injection h2 with hceq2; subst hceq2
              rw [hpend'] at h3; injection h3 with hp3
              exact heq (congrArg Prod.fst hp3).symm
            exact ⟨l', c', cell', h1, by simp [hneL, h2], h3⟩
        codeTyped := fun g' t' hg' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            refine ⟨B, hbt, ?_⟩
            have htyEq : goroutineTyEnv
                { cfg with
                  heap := fnUpdate cfg.heap loc (some { cell with val := { cell.val with w1 := v.w1 }, pending := none })
                  goroutines := fnUpdate cfg.goroutines g (some { t with code := rest }) }
                { t with code := rest } = goroutineTyEnv cfg t := by
              funext y; simp only [goroutineTyEnv]
              cases hy : t.env y with
              | none => rfl
              | some p =>
                obtain ⟨l, c⟩ := p
                obtain ⟨c', hc', _⟩ := hwf.envSound g t y l c hg hy
                obtain ⟨c'', hc'', hty⟩ := hheq l c' hc'
                simp [hc', hc'', hty]
            rw [htyEq]; exact hrest
          · simp [heq] at hg'
            obtain ⟨B', hbt', hct'⟩ := hwf.codeTyped g' t' hg'
            refine ⟨B', hbt', ?_⟩
            rw [goroutineTyEnv_heap_same_ty (cfg' := _) hheq
              (fun y l c hy => let ⟨c', hc', _⟩ := hwf.envSound g' t' y l c hg' hy; ⟨c', hc'⟩)]
            exact hct'
      }

  | @stepBorrowMut g t dst src loc cap rest hg hgid hcode henv =>
    obtain ⟨B, hbt, hct⟩ := hwf.codeTyped g t hg
    have hnc := hwf.tailNoCont g t _ rest hg hcode
    rw [hcode] at hct
    cases hct with
    | borrowMut hdstNone hsrcTy _ hrest =>
      have hdstEnv : t.env dst = none := env_none_of_tyEnv_none hwf hg hdstNone
      obtain ⟨loc2, cell, henv2, hcell, htyEq⟩ := env_of_tyEnv hwf hg hsrcTy
      rw [henv] at henv2; injection henv2 with hp; obtain ⟨rfl, rfl⟩ := hp
      obtain ⟨_, hcell2, hm⟩ := hwf.envSound g t src loc .iso hg henv
      rw [hcell] at hcell2; injection hcell2 with hceq; subst hceq
      have hsrcNeDst : src ≠ dst := fun h => by rw [h, hdstEnv] at henv; cases henv
      refine {
        heapBound := hwf.heapBound
        gidBound := fun g' t' hg' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.gidBound g t hg
          · simp [heq] at hg'; exact hwf.gidBound g' t' hg'
        envSound := fun g' t' y l c hg' hy => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            by_cases hyd : y = dst
            · subst hyd; simp at hy; obtain ⟨rfl, rfl⟩ := hy
              exact ⟨cell, hcell, hm⟩
            · simp [hyd] at hy; exact hwf.envSound g t y l c hg hy
          · simp [heq] at hg'; exact hwf.envSound g' t' y l c hg' hy
        isoUniqueInEnv := fun g' t' x1 y1 l c hg' hx1 hy1 hne => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            by_cases hx1d : x1 = dst
            · subst hx1d; simp at hx1
            · simp [hx1d] at hx1
              by_cases hy1d : y1 = dst
              · subst y1; simp at hy1; obtain ⟨rfl, rfl⟩ := hy1
                exact ⟨Or.inl rfl, { var := dst, loc := loc, cap := .mub }, by simp, rfl, rfl⟩
              · simp [hy1d] at hy1
                obtain ⟨hc, b, hbm, hbv, hbl⟩ := hwf.isoUniqueInEnv g t x1 y1 l c hg hx1 hy1 hne
                exact ⟨hc, b, by simp [hbm], hbv, hbl⟩
          · simp [heq] at hg'; exact hwf.isoUniqueInEnv g' t' x1 y1 l c hg' hx1 hy1 hne
        lockSound := fun g' t' mu hg' hmu => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.lockSound g t mu hg hmu
          · simp [heq] at hg'; exact hwf.lockSound g' t' mu hg' hmu
        chanSound := hwf.chanSound
        contSound := hwf.contSound
        heapHeaderWF := fun l c hc => by
          have hh := hwf.heapHeaderWF l c hc
          cases hp : c.pending with
          | none => rw [hp] at hh; exact hh
          | some p =>
            rw [hp] at hh
            obtain ⟨h1, h2, t', x', c', rest', hg', hcode', henv', hcw'⟩ := hh
            have hneG : p.1 ≠ g := by
              intro heqg; subst heqg
              rw [hg] at hg'; injection hg' with hteq; subst hteq
              rw [hcode] at hcode'; cases hcode'
            exact ⟨h1, h2, t', x', c', rest', by simp [hneG, hg'], hcode', henv', hcw'⟩
        readLatchWF := fun g' t' x' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_readW1 hnc hcode')
          · simp [heq] at hg'; exact hwf.readLatchWF g' t' x' rest' hg' hcode'
        tailNoCont := fun g' t' i' r' hg' hc' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; simp at hc'; rw [hc'] at hnc; exact noCont_tail hnc
          · simp [heq] at hg'; exact hwf.tailNoCont g' t' i' r' hg' hc'
        writePendingWF := fun g' t' x' v' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_writeW1 hnc hcode')
          · simp [heq] at hg'; exact hwf.writePendingWF g' t' x' v' rest' hg' hcode'
        codeTyped := fun g' t' hg' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            refine ⟨{ bvar := dst, ovar := src, bcap := .mub } :: B, ?_, ?_⟩
            · intro b hb
              simp at hb
              cases hb with
              | inl heqb =>
                subst heqb
                exact ⟨{ bvar := dst, ovar := src, bcap := .mub }, by simp, rfl, by simp [hsrcNeDst, henv]⟩
              | inr hbm =>
                obtain ⟨e, heB, hbv, heov⟩ := hbt b hbm
                have hne : e.ovar ≠ dst := fun h => by rw [h, hdstEnv] at heov; cases heov
                exact ⟨e, by simp [heB], hbv, by simp [hne, heov]⟩
            · have hty : goroutineTyEnv cfg { t with code := rest, env := fnUpdate t.env dst (some (loc, .mub)), borrows := { var := dst, loc := loc, cap := .mub } :: t.borrows } =
                  fnUpdate (goroutineTyEnv cfg t) dst (some (.mub, cell.ty)) := by
                funext v; by_cases hvd : v = dst
                · subst hvd; simp [goroutineTyEnv, hcell]
                · simp [goroutineTyEnv, hvd]
              change CodeTyped _ _ (goroutineTyEnv cfg _) _ _ _; rw [hty, htyEq]; exact hrest
          · simp [heq] at hg'; exact hwf.codeTyped g' t' hg'
      }

  | @stepBorrowImm g t dst src loc cap rest hg hgid hcode henv =>
    obtain ⟨B, hbt, hct⟩ := hwf.codeTyped g t hg
    have hnc := hwf.tailNoCont g t _ rest hg hcode
    rw [hcode] at hct
    cases hct with
    | borrowImm hdstNone hsrcTy _ hrest =>
      have hdstEnv : t.env dst = none := env_none_of_tyEnv_none hwf hg hdstNone
      obtain ⟨loc2, cell, henv2, hcell, htyEq⟩ := env_of_tyEnv hwf hg hsrcTy
      rw [henv] at henv2; injection henv2 with hp; obtain ⟨rfl, rfl⟩ := hp
      obtain ⟨_, hcell2, hm⟩ := hwf.envSound g t src loc .iso hg henv
      rw [hcell] at hcell2; injection hcell2 with hceq; subst hceq
      have hsrcNeDst : src ≠ dst := fun h => by rw [h, hdstEnv] at henv; cases henv
      refine {
        heapBound := hwf.heapBound
        gidBound := fun g' t' hg' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.gidBound g t hg
          · simp [heq] at hg'; exact hwf.gidBound g' t' hg'
        envSound := fun g' t' y l c hg' hy => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            by_cases hyd : y = dst
            · subst hyd; simp at hy; obtain ⟨rfl, rfl⟩ := hy
              exact ⟨cell, hcell, hm⟩
            · simp [hyd] at hy; exact hwf.envSound g t y l c hg hy
          · simp [heq] at hg'; exact hwf.envSound g' t' y l c hg' hy
        isoUniqueInEnv := fun g' t' x1 y1 l c hg' hx1 hy1 hne => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            by_cases hx1d : x1 = dst
            · subst hx1d; simp at hx1
            · simp [hx1d] at hx1
              by_cases hy1d : y1 = dst
              · subst y1; simp at hy1; obtain ⟨rfl, rfl⟩ := hy1
                exact ⟨Or.inr rfl, { var := dst, loc := loc, cap := .rob }, by simp, rfl, rfl⟩
              · simp [hy1d] at hy1
                obtain ⟨hc, b, hbm, hbv, hbl⟩ := hwf.isoUniqueInEnv g t x1 y1 l c hg hx1 hy1 hne
                exact ⟨hc, b, by simp [hbm], hbv, hbl⟩
          · simp [heq] at hg'; exact hwf.isoUniqueInEnv g' t' x1 y1 l c hg' hx1 hy1 hne
        lockSound := fun g' t' mu hg' hmu => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.lockSound g t mu hg hmu
          · simp [heq] at hg'; exact hwf.lockSound g' t' mu hg' hmu
        chanSound := hwf.chanSound
        contSound := hwf.contSound
        heapHeaderWF := fun l c hc => by
          have hh := hwf.heapHeaderWF l c hc
          cases hp : c.pending with
          | none => rw [hp] at hh; exact hh
          | some p =>
            rw [hp] at hh
            obtain ⟨h1, h2, t', x', c', rest', hg', hcode', henv', hcw'⟩ := hh
            have hneG : p.1 ≠ g := by
              intro heqg; subst heqg
              rw [hg] at hg'; injection hg' with hteq; subst hteq
              rw [hcode] at hcode'; cases hcode'
            exact ⟨h1, h2, t', x', c', rest', by simp [hneG, hg'], hcode', henv', hcw'⟩
        readLatchWF := fun g' t' x' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_readW1 hnc hcode')
          · simp [heq] at hg'; exact hwf.readLatchWF g' t' x' rest' hg' hcode'
        tailNoCont := fun g' t' i' r' hg' hc' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; simp at hc'; rw [hc'] at hnc; exact noCont_tail hnc
          · simp [heq] at hg'; exact hwf.tailNoCont g' t' i' r' hg' hc'
        writePendingWF := fun g' t' x' v' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_writeW1 hnc hcode')
          · simp [heq] at hg'; exact hwf.writePendingWF g' t' x' v' rest' hg' hcode'
        codeTyped := fun g' t' hg' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            refine ⟨{ bvar := dst, ovar := src, bcap := .rob } :: B, ?_, ?_⟩
            · intro b hb
              simp at hb
              cases hb with
              | inl heqb =>
                subst heqb
                exact ⟨{ bvar := dst, ovar := src, bcap := .rob }, by simp, rfl, by simp [hsrcNeDst, henv]⟩
              | inr hbm =>
                obtain ⟨e, heB, hbv, heov⟩ := hbt b hbm
                have hne : e.ovar ≠ dst := fun h => by rw [h, hdstEnv] at heov; cases heov
                exact ⟨e, by simp [heB], hbv, by simp [hne, heov]⟩
            · have hty : goroutineTyEnv cfg { t with code := rest, env := fnUpdate t.env dst (some (loc, .rob)), borrows := { var := dst, loc := loc, cap := .rob } :: t.borrows } =
                  fnUpdate (goroutineTyEnv cfg t) dst (some (.rob, cell.ty)) := by
                funext v; by_cases hvd : v = dst
                · subst hvd; simp [goroutineTyEnv, hcell]
                · simp [goroutineTyEnv, hvd]
              change CodeTyped _ _ (goroutineTyEnv cfg _) _ _ _; rw [hty, htyEq]; exact hrest
          · simp [heq] at hg'; exact hwf.codeTyped g' t' hg'
      }

  | @stepEndBorrow g t b rest hg hgid hcode =>
    obtain ⟨B, hbt, hct⟩ := hwf.codeTyped g t hg
    have hnc := hwf.tailNoCont g t _ rest hg hcode
    rw [hcode] at hct
    cases hct with
    | endBorrow hbTy hbCap hrest =>
      obtain ⟨locB, _, henvB, _, _⟩ := env_of_tyEnv hwf hg hbTy
      refine {
        heapBound := hwf.heapBound
        gidBound := fun g' t' hg' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.gidBound g t hg
          · simp [heq] at hg'; exact hwf.gidBound g' t' hg'
        envSound := fun g' t' y l c hg' hy => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            by_cases hyb : y = b
            · subst hyb; simp at hy
            · simp [hyb] at hy; exact hwf.envSound g t y l c hg hy
          · simp [heq] at hg'; exact hwf.envSound g' t' y l c hg' hy
        isoUniqueInEnv := fun g' t' x1 y1 l c hg' hx1 hy1 hne => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            by_cases hx1b : x1 = b
            · subst hx1b; simp at hx1
            · simp [hx1b] at hx1
              by_cases hy1b : y1 = b
              · subst hy1b; simp at hy1
              · simp [hy1b] at hy1
                obtain ⟨hc, be, hbm, hbv, hbl⟩ := hwf.isoUniqueInEnv g t x1 y1 l c hg hx1 hy1 hne
                refine ⟨hc, be, List.mem_filter.mpr ⟨hbm, ?_⟩, hbv, hbl⟩
                simp [hbv, hy1b]
          · simp [heq] at hg'; exact hwf.isoUniqueInEnv g' t' x1 y1 l c hg' hx1 hy1 hne
        lockSound := fun g' t' mu hg' hmu => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.lockSound g t mu hg hmu
          · simp [heq] at hg'; exact hwf.lockSound g' t' mu hg' hmu
        chanSound := hwf.chanSound
        contSound := hwf.contSound
        heapHeaderWF := fun l c hc => by
          have hh := hwf.heapHeaderWF l c hc
          cases hp : c.pending with
          | none => rw [hp] at hh; exact hh
          | some p =>
            rw [hp] at hh
            obtain ⟨h1, h2, t', x', c', rest', hg', hcode', henv', hcw'⟩ := hh
            have hneG : p.1 ≠ g := by
              intro heqg; subst heqg
              rw [hg] at hg'; injection hg' with hteq; subst hteq
              rw [hcode] at hcode'; cases hcode'
            exact ⟨h1, h2, t', x', c', rest', by simp [hneG, hg'], hcode', henv', hcw'⟩
        readLatchWF := fun g' t' x' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_readW1 hnc hcode')
          · simp [heq] at hg'; exact hwf.readLatchWF g' t' x' rest' hg' hcode'
        tailNoCont := fun g' t' i' r' hg' hc' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; simp at hc'; rw [hc'] at hnc; exact noCont_tail hnc
          · simp [heq] at hg'; exact hwf.tailNoCont g' t' i' r' hg' hc'
        writePendingWF := fun g' t' x' v' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_writeW1 hnc hcode')
          · simp [heq] at hg'; exact hwf.writePendingWF g' t' x' v' rest' hg' hcode'
        codeTyped := fun g' t' hg' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            refine ⟨B.filter (fun e => e.bvar != b), ?_, ?_⟩
            · intro be hbe
              obtain ⟨hbm, hbf⟩ := List.mem_filter.mp hbe
              obtain ⟨e, heB, hbv, heov⟩ := hbt be hbm
              have hne : e.ovar ≠ b := by
                intro heqb; rw [heqb, henvB] at heov
                injection heov with hp
                have hce := congrArg Prod.snd hp
                cases hbCap with
                | inl h => rw [h] at hce; cases hce
                | inr h => rw [h] at hce; cases hce
              refine ⟨e, List.mem_filter.mpr ⟨heB, ?_⟩, hbv, by simp [hne, heov]⟩
              rw [hbv]; exact hbf
            · have hty : goroutineTyEnv cfg { t with code := rest, env := fnUpdate t.env b none, borrows := t.borrows.filter (fun e => e.var != b) } =
                  fnUpdate (goroutineTyEnv cfg t) b none := by
                funext v; by_cases hvb : v = b
                · subst hvb; simp [goroutineTyEnv]
                · simp [goroutineTyEnv, hvb]
              change CodeTyped _ _ (goroutineTyEnv cfg _) _ _ _; rw [hty]; exact hrest
          · simp [heq] at hg'; exact hwf.codeTyped g' t' hg'
      }

  | @stepLock g t mu rest hg hgid hcode hmuNone =>
    obtain ⟨B, hbt, hct⟩ := hwf.codeTyped g t hg
    have hnc := hwf.tailNoCont g t _ rest hg hcode
    rw [hcode] at hct
    cases hct with
    | lock _ hrest =>
      refine {
        heapBound := hwf.heapBound
        gidBound := fun g' t' hg' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.gidBound g t hg
          · simp [heq] at hg'; exact hwf.gidBound g' t' hg'
        envSound := fun g' t' y l c hg' hy => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.envSound g t y l c hg hy
          · simp [heq] at hg'; exact hwf.envSound g' t' y l c hg' hy
        isoUniqueInEnv := fun g' t' x1 y1 l c hg' hx1 hy1 hne => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.isoUniqueInEnv g t x1 y1 l c hg hx1 hy1 hne
          · simp [heq] at hg'; exact hwf.isoUniqueInEnv g' t' x1 y1 l c hg' hx1 hy1 hne
        lockSound := fun g' t' m hg' hm => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            simp at hm
            cases hm with
            | inl hmeq => subst hmeq; simp
            | inr hmin =>
              have hne : m ≠ mu := fun h => by
                have := hwf.lockSound g t m hg hmin; rw [h, hmuNone] at this; cases this
              simp [hne, hwf.lockSound g t m hg hmin]
          · simp [heq] at hg'
            have hne : m ≠ mu := fun h => by
              have := hwf.lockSound g' t' m hg' hm; rw [h, hmuNone] at this; cases this
            simp [hne, hwf.lockSound g' t' m hg' hm]
        chanSound := hwf.chanSound
        contSound := hwf.contSound
        heapHeaderWF := fun l c hc => by
          have hh := hwf.heapHeaderWF l c hc
          cases hp : c.pending with
          | none => rw [hp] at hh; exact hh
          | some p =>
            rw [hp] at hh
            obtain ⟨h1, h2, t', x', c', rest', hg', hcode', henv', hcw'⟩ := hh
            have hneG : p.1 ≠ g := by
              intro heqg; subst heqg
              rw [hg] at hg'; injection hg' with hteq; subst hteq
              rw [hcode] at hcode'; cases hcode'
            exact ⟨h1, h2, t', x', c', rest', by simp [hneG, hg'], hcode', henv', hcw'⟩
        readLatchWF := fun g' t' x' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_readW1 hnc hcode')
          · simp [heq] at hg'; exact hwf.readLatchWF g' t' x' rest' hg' hcode'
        tailNoCont := fun g' t' i' r' hg' hc' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; simp at hc'; rw [hc'] at hnc; exact noCont_tail hnc
          · simp [heq] at hg'; exact hwf.tailNoCont g' t' i' r' hg' hc'
        writePendingWF := fun g' t' x' v' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_writeW1 hnc hcode')
          · simp [heq] at hg'; exact hwf.writePendingWF g' t' x' v' rest' hg' hcode'
        codeTyped := fun g' t' hg' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact ⟨B, hbt, hrest⟩
          · simp [heq] at hg'; exact hwf.codeTyped g' t' hg'
      }

  | @stepUnlock g t mu rest hg hgid hcode hmuSome =>
    obtain ⟨B, hbt, hct⟩ := hwf.codeTyped g t hg
    have hnc := hwf.tailNoCont g t _ rest hg hcode
    rw [hcode] at hct
    cases hct with
    | unlock _ hrest =>
      refine {
        heapBound := hwf.heapBound
        gidBound := fun g' t' hg' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.gidBound g t hg
          · simp [heq] at hg'; exact hwf.gidBound g' t' hg'
        envSound := fun g' t' y l c hg' hy => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.envSound g t y l c hg hy
          · simp [heq] at hg'; exact hwf.envSound g' t' y l c hg' hy
        isoUniqueInEnv := fun g' t' x1 y1 l c hg' hx1 hy1 hne => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.isoUniqueInEnv g t x1 y1 l c hg hx1 hy1 hne
          · simp [heq] at hg'; exact hwf.isoUniqueInEnv g' t' x1 y1 l c hg' hx1 hy1 hne
        lockSound := fun g' t' m hg' hm => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            obtain ⟨hmin, hne⟩ := List.mem_filter.mp hm
            have hne' : m ≠ mu := by simpa using hne
            simp [hne', hwf.lockSound g t m hg hmin]
          · simp [heq] at hg'
            have hne : m ≠ mu := fun h => by
              have h1 := hwf.lockSound g' t' m hg' hm
              rw [h, hmuSome] at h1; injection h1 with hgg; exact heq hgg.symm
            simp [hne, hwf.lockSound g' t' m hg' hm]
        chanSound := hwf.chanSound
        contSound := hwf.contSound
        heapHeaderWF := fun l c hc => by
          have hh := hwf.heapHeaderWF l c hc
          cases hp : c.pending with
          | none => rw [hp] at hh; exact hh
          | some p =>
            rw [hp] at hh
            obtain ⟨h1, h2, t', x', c', rest', hg', hcode', henv', hcw'⟩ := hh
            have hneG : p.1 ≠ g := by
              intro heqg; subst heqg
              rw [hg] at hg'; injection hg' with hteq; subst hteq
              rw [hcode] at hcode'; cases hcode'
            exact ⟨h1, h2, t', x', c', rest', by simp [hneG, hg'], hcode', henv', hcw'⟩
        readLatchWF := fun g' t' x' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_readW1 hnc hcode')
          · simp [heq] at hg'; exact hwf.readLatchWF g' t' x' rest' hg' hcode'
        tailNoCont := fun g' t' i' r' hg' hc' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; simp at hc'; rw [hc'] at hnc; exact noCont_tail hnc
          · simp [heq] at hg'; exact hwf.tailNoCont g' t' i' r' hg' hc'
        writePendingWF := fun g' t' x' v' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_writeW1 hnc hcode')
          · simp [heq] at hg'; exact hwf.writePendingWF g' t' x' v' rest' hg' hcode'
        codeTyped := fun g' t' hg' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact ⟨B, hbt, hrest⟩
          · simp [heq] at hg'; exact hwf.codeTyped g' t' hg'
      }

  | @stepChanSendIso g t ch x loc cell cs rest hg hgid hcode henv hcell hcs =>
    obtain ⟨B, hbt, hct⟩ := hwf.codeTyped g t hg
    have hnc := hwf.tailNoCont g t _ rest hg hcode
    rw [hcode] at hct
    cases hct with
    | chanSendIso hgx hch hnb hrest =>
      have htyCell : cell.ty = cs.elemTy := by
        simp [goroutineTyEnv, henv, hcell] at hgx
        simp [cfgChanEnv, hcs] at hch
        exact hgx.trans hch.2.symm
      have hcapCh : cs.elemCap = .iso := by simp [cfgChanEnv, hcs] at hch; exact hch.1
      obtain ⟨c2, hc2, hown⟩ := hwf.envSound g t x loc .iso hg henv
      rw [hcell] at hc2; injection hc2 with hceq; subst hceq
      have hpend : cell.pending = none :=
        unique_cell_quiescent hwf hg hcell hown (fun x' v' r' hc => by rw [hcode] at hc; cases hc)
      have hnoOtherVar := no_other_var_when_iso_unborrowed hwf hg hbt henv hnb
      have hheq : ∀ l c, cfg.heap l = some c →
          ∃ c', fnUpdate cfg.heap loc (some { cell with owner := .inChannel ch }) l = some c' ∧ c'.ty = c.ty := by
        intro l c hc
        by_cases hll : l = loc
        · subst l; rw [hcell] at hc; injection hc with hceq2; subst hceq2; exact ⟨{ cell with owner := .inChannel ch }, by simp, rfl⟩
        · exact ⟨c, by simp [hll, hc], rfl⟩
      have hchEq : cfgChanEnv { cfg with
          heap := fnUpdate cfg.heap loc (some { cell with owner := .inChannel ch })
          channels := fnUpdate cfg.channels ch (some { cs with queue := cs.queue ++ [loc] })
          goroutines := fnUpdate cfg.goroutines g (some { t with code := rest, env := fnUpdate t.env x none }) } =
          cfgChanEnv cfg := by
        funext c; by_cases h : c = ch
        · subst h; simp [cfgChanEnv, hcs]
        · simp [cfgChanEnv, h]
      refine {
        heapBound := fun l c hc => by
          by_cases hll : l = loc
          · subst l; exact hwf.heapBound loc cell hcell
          · simp [hll] at hc; exact hwf.heapBound l c hc
        gidBound := fun g' t' hg' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.gidBound g t hg
          · simp [heq] at hg'; exact hwf.gidBound g' t' hg'
        envSound := fun g' t' y l c hg' hy => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            by_cases hyx : y = x
            · subst hyx; simp at hy
            · simp [hyx] at hy
              have hneL : l ≠ loc := fun h => hnoOtherVar y c hyx (h ▸ hy)
              obtain ⟨c', hc', hm'⟩ := hwf.envSound g t y l c hg hy
              exact ⟨c', by simp [hneL, hc'], hm'⟩
          · simp [heq] at hg'
            have hneL : l ≠ loc := fun h => no_other_goroutine_binds_unique hwf hcell hown hg' heq (h ▸ hy)
            obtain ⟨c', hc', hm'⟩ := hwf.envSound g' t' y l c hg' hy
            exact ⟨c', by simp [hneL, hc'], hm'⟩
        isoUniqueInEnv := fun g' t' x1 y1 l c hg' hx1 hy1 hne => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            by_cases hx1x : x1 = x
            · subst hx1x; simp at hx1
            · simp [hx1x] at hx1
              by_cases hy1x : y1 = x
              · subst hy1x; simp at hy1
              · simp [hy1x] at hy1
                exact hwf.isoUniqueInEnv g t x1 y1 l c hg hx1 hy1 hne
          · simp [heq] at hg'; exact hwf.isoUniqueInEnv g' t' x1 y1 l c hg' hx1 hy1 hne
        lockSound := fun g' t' mu hg' hmu => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.lockSound g t mu hg hmu
          · simp [heq] at hg'; exact hwf.lockSound g' t' mu hg' hmu
        chanSound := fun ch' cs' hcs' => by
          by_cases hcc : ch' = ch
          · subst ch'; simp at hcs'; subst hcs'
            obtain ⟨hc0, hc1, hq⟩ := hwf.chanSound ch cs hcs
            have hnotIn : loc ∉ cs.queue := fun hmem => unique_not_in_channel hwf hcell hown hcs hmem
            refine ⟨hc0, fun hi => nodup_append_singleton (hc1 hi) hnotIn, fun l hmem => ?_⟩
            simp at hmem
            cases hmem with
            | inl hin =>
              have hneL : l ≠ loc := fun h => hnotIn (h ▸ hin)
              obtain ⟨c, hc, h1, h2, h3, h4⟩ := hq l hin
              exact ⟨c, by simp [hneL, hc], h1, h2, h3, h4⟩
            | inr heql =>
              subst heql
              refine ⟨{ cell with owner := .inChannel ch }, by simp, htyCell, fun _ => ⟨rfl, hpend⟩,
                (fun h => by dsimp at h; rw [hcapCh] at h; cases h),
                (fun mu h => by dsimp at h; rw [hcapCh] at h; cases h)⟩
          · simp [hcc] at hcs'
            obtain ⟨hc0, hc1, hq⟩ := hwf.chanSound ch' cs' hcs'
            refine ⟨hc0, hc1, fun l hmem => ?_⟩
            have hneL : l ≠ loc := fun h => unique_not_in_channel hwf hcell hown hcs' (h ▸ hmem)
            obtain ⟨c, hc, h1, h2, h3, h4⟩ := hq l hmem
            exact ⟨c, by simp [hneL, hc], h1, h2, h3, h4⟩
        contSound := fun cid ct hct => by
          obtain ⟨hc1, hq⟩ := hwf.contSound cid ct hct
          refine ⟨hc1, fun l hmem => ?_⟩
          have hneL : l ≠ loc := fun h => unique_not_in_container hwf hcell hown hct (h ▸ hmem)
          obtain ⟨c, hc, h1, h2, h3, h4⟩ := hq l hmem
          exact ⟨c, by simp [hneL, hc], h1, h2, h3, h4⟩
        heapHeaderWF := fun l c hc => by
          by_cases hll : l = loc
          · subst l; simp at hc; subst hc
            have hh := hwf.heapHeaderWF loc cell hcell; rw [hpend] at hh ⊢; exact hh
          · simp [hll] at hc
            have hh := hwf.heapHeaderWF l c hc
            cases hp : c.pending with
            | none => rw [hp] at hh; exact hh
            | some p =>
              rw [hp] at hh
              obtain ⟨h1, h2, t', x', c', rest', hg', hcode', henv', hcw'⟩ := hh
              have hneG : p.1 ≠ g := by
                intro heqg; subst heqg
                rw [hg] at hg'; injection hg' with hteq; subst hteq
                rw [hcode] at hcode'; cases hcode'
              exact ⟨h1, h2, t', x', c', rest', by simp [hneG, hg'], hcode', henv', hcw'⟩
        readLatchWF := fun g' t' x' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_readW1 hnc hcode')
          · simp [heq] at hg'
            obtain ⟨l', c', cell', w0, h1, h2, h3, h4, h5⟩ := hwf.readLatchWF g' t' x' rest' hg' hcode'
            have hneL : l' ≠ loc := fun h => no_other_goroutine_binds_unique hwf hcell hown hg' heq (h ▸ h1)
            exact ⟨l', c', cell', w0, h1, h2, by simp [hneL, h3], h4, h5⟩
        tailNoCont := fun g' t' i' r' hg' hc' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; simp at hc'; rw [hc'] at hnc; exact noCont_tail hnc
          · simp [heq] at hg'; exact hwf.tailNoCont g' t' i' r' hg' hc'
        writePendingWF := fun g' t' x' v' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_writeW1 hnc hcode')
          · simp [heq] at hg'
            obtain ⟨l', c', cell', h1, h2, h3⟩ := hwf.writePendingWF g' t' x' v' rest' hg' hcode'
            have hneL : l' ≠ loc := fun h => no_other_goroutine_binds_unique hwf hcell hown hg' heq (h ▸ h1)
            exact ⟨l', c', cell', h1, by simp [hneL, h2], h3⟩
        codeTyped := fun g' t' hg' => by
          rw [hchEq]
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            refine ⟨B, ?_, ?_⟩
            · intro b hb
              obtain ⟨e, heB, hbv, heov⟩ := hbt b hb
              have hne : e.ovar ≠ x := hnb e heB
              exact ⟨e, heB, hbv, by simp [hne, heov]⟩
            · have htyEq : goroutineTyEnv { cfg with
                  heap := fnUpdate cfg.heap loc (some { cell with owner := .inChannel ch })
                  channels := fnUpdate cfg.channels ch (some { cs with queue := cs.queue ++ [loc] })
                  goroutines := fnUpdate cfg.goroutines g (some { t with code := rest, env := fnUpdate t.env x none }) }
                  { t with code := rest, env := fnUpdate t.env x none } =
                  fnUpdate (goroutineTyEnv cfg t) x none := by
                funext v; by_cases hvx : v = x
                · subst hvx; simp [goroutineTyEnv]
                · simp only [goroutineTyEnv, fnUpdate_ne _ _ _ _ hvx]
                  cases hv : t.env v with
                  | none => rfl
                  | some p =>
                    obtain ⟨l, c⟩ := p
                    obtain ⟨c', hc', _⟩ := hwf.envSound g t v l c hg hv
                    obtain ⟨c'', hc'', hty⟩ := hheq l c' hc'
                    simp [hc', hc'', hty]
              rw [htyEq]; exact hrest
          · simp [heq] at hg'
            obtain ⟨B', hbt', hct'⟩ := hwf.codeTyped g' t' hg'
            refine ⟨B', hbt', ?_⟩
            rw [goroutineTyEnv_heap_same_ty (cfg' := _) hheq
              (fun y l c hy => let ⟨c', hc', _⟩ := hwf.envSound g' t' y l c hg' hy; ⟨c', hc'⟩)]
            exact hct'
      }
    | chanSendShared hgx _ hsh _ =>
      simp [goroutineTyEnv, henv, hcell] at hgx
      rcases hsh with h | ⟨_, h⟩ <;> (rw [← hgx.1] at h; cases h)

  | @stepChanSendShared g t ch x loc cap cs rest hg hgid hcode henv hsh hcs =>
    obtain ⟨B, hbt, hct⟩ := hwf.codeTyped g t hg
    have hnc := hwf.tailNoCont g t _ rest hg hcode
    rw [hcode] at hct
    cases hct with
    | chanSendIso hgx _ _ _ =>
      obtain ⟨cell, hcell, _⟩ := hwf.envSound g t x loc cap hg henv
      simp [goroutineTyEnv, henv, hcell] at hgx
      rcases hsh with h | ⟨_, h⟩ <;> (rw [h] at hgx; cases hgx.1)
    | chanSendShared hgx hch _ hrest =>
      obtain ⟨cell, hcell, hown⟩ := hwf.envSound g t x loc cap hg henv
      simp [goroutineTyEnv, henv, hcell] at hgx
      simp [cfgChanEnv, hcs] at hch
      have hcapEq : cs.elemCap = cap := by rw [hch.1, hgx.1]
      have htyEq : cell.ty = cs.elemTy := hgx.2.trans hch.2.symm
      have hchEq := cfgChanEnv_update_same (cs' := { cs with queue := cs.queue ++ [loc] }) hcs rfl rfl
      refine {
        heapBound := hwf.heapBound
        gidBound := fun g' t' hg' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.gidBound g t hg
          · simp [heq] at hg'; exact hwf.gidBound g' t' hg'
        envSound := fun g' t' y l c hg' hy => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.envSound g t y l c hg hy
          · simp [heq] at hg'; exact hwf.envSound g' t' y l c hg' hy
        isoUniqueInEnv := fun g' t' x1 y1 l c hg' hx1 hy1 hne => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.isoUniqueInEnv g t x1 y1 l c hg hx1 hy1 hne
          · simp [heq] at hg'; exact hwf.isoUniqueInEnv g' t' x1 y1 l c hg' hx1 hy1 hne
        lockSound := fun g' t' mu hg' hmu => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.lockSound g t mu hg hmu
          · simp [heq] at hg'; exact hwf.lockSound g' t' mu hg' hmu
        chanSound := fun ch' cs' hcs' => by
          by_cases hcc : ch' = ch
          · subst ch'; simp at hcs'; subst hcs'
            obtain ⟨hc0, _, hq⟩ := hwf.chanSound ch cs hcs
            refine ⟨hc0, fun hiso => by rw [hcapEq] at hiso; rcases hsh with h | ⟨_, h⟩ <;> (rw [h] at hiso; cases hiso),
              fun l hmem => ?_⟩
            simp at hmem
            cases hmem with
            | inl hin => exact hq l hin
            | inr heql =>
              subst heql
              refine ⟨cell, hcell, htyEq,
                fun hiso => by rw [hcapEq] at hiso; rcases hsh with h | ⟨_, h⟩ <;> (rw [h] at hiso; cases hiso),
                fun himm => ?_,
                fun mu hmu => ?_⟩
              · rw [hcapEq] at himm; subst himm
                have hpend : cell.pending = none :=
                  readable_cell_quiescent hwf hg henv trivial hcell (fun x' v' r' hc => by rw [hcode] at hc; cases hc)
                exact ⟨hown, hpend⟩
              · rw [hcapEq] at hmu; subst hmu; exact hown
          · simp [hcc] at hcs'; exact hwf.chanSound ch' cs' hcs'
        contSound := hwf.contSound
        heapHeaderWF := fun l c hc => by
          have hh := hwf.heapHeaderWF l c hc
          cases hp : c.pending with
          | none => rw [hp] at hh; exact hh
          | some p =>
            rw [hp] at hh
            obtain ⟨h1, h2, t', x', c', rest', hg', hcode', henv', hcw'⟩ := hh
            have hneG : p.1 ≠ g := by
              intro heqg; subst heqg
              rw [hg] at hg'; injection hg' with hteq; subst hteq
              rw [hcode] at hcode'; cases hcode'
            exact ⟨h1, h2, t', x', c', rest', by simp [hneG, hg'], hcode', henv', hcw'⟩
        readLatchWF := fun g' t' x' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_readW1 hnc hcode')
          · simp [heq] at hg'; exact hwf.readLatchWF g' t' x' rest' hg' hcode'
        tailNoCont := fun g' t' i' r' hg' hc' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; simp at hc'; rw [hc'] at hnc; exact noCont_tail hnc
          · simp [heq] at hg'; exact hwf.tailNoCont g' t' i' r' hg' hc'
        writePendingWF := fun g' t' x' v' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_writeW1 hnc hcode')
          · simp [heq] at hg'; exact hwf.writePendingWF g' t' x' v' rest' hg' hcode'
        codeTyped := fun g' t' hg' => by
          have hchEq2 : cfgChanEnv { cfg with
              channels := fnUpdate cfg.channels ch (some { cs with queue := cs.queue ++ [loc] })
              goroutines := fnUpdate cfg.goroutines g (some { t with code := rest }) } = cfgChanEnv cfg := hchEq
          rw [hchEq2]
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact ⟨B, hbt, hrest⟩
          · simp [heq] at hg'; exact hwf.codeTyped g' t' hg'
      }

  | @stepChanRecvIso g t dst ch loc cell cs qrest rest hg hgid hcode hcs hiso hq hcell =>
    obtain ⟨B, hbt, hct⟩ := hwf.codeTyped g t hg
    have hnc := hwf.tailNoCont g t _ rest hg hcode
    rw [hcode] at hct
    cases hct with
    | chanRecv hdstNone hch _ hrest =>
      have hdstEnv : t.env dst = none := env_none_of_tyEnv_none hwf hg hdstNone
      obtain ⟨hc0, hc1, hqs⟩ := hwf.chanSound ch cs hcs
      have hnd := hc1 hiso
      rw [hq] at hnd
      have hnotInRest : loc ∉ qrest := (List.nodup_cons.mp hnd).1
      have hrestNd : qrest.Nodup := (List.nodup_cons.mp hnd).2
      have hmemLoc : loc ∈ cs.queue := by rw [hq]; simp
      obtain ⟨c2, hc2, htyCell, hci, _, _⟩ := hqs loc hmemLoc
      rw [hcell] at hc2; injection hc2 with hceq; subst hceq
      obtain ⟨hown, hpend⟩ := hci hiso
      simp [cfgChanEnv, hcs, hiso] at hch
      obtain ⟨hcapEq, htyEq⟩ := hch
      subst hcapEq; subst htyEq
      have hheq : ∀ l c, cfg.heap l = some c →
          ∃ c', fnUpdate cfg.heap loc (some { cell with owner := .uniqueOwner g }) l = some c' ∧ c'.ty = c.ty := by
        intro l c hc
        by_cases hll : l = loc
        · subst l; rw [hcell] at hc; injection hc with hceq2; subst hceq2; exact ⟨{ cell with owner := .uniqueOwner g }, by simp, rfl⟩
        · exact ⟨c, by simp [hll, hc], rfl⟩
      have hchEq : cfgChanEnv { cfg with
          heap := fnUpdate cfg.heap loc (some { cell with owner := .uniqueOwner g })
          channels := fnUpdate cfg.channels ch (some { cs with queue := qrest })
          goroutines := fnUpdate cfg.goroutines g (some { t with code := rest, env := fnUpdate t.env dst (some (loc, .iso)) }) } =
          cfgChanEnv cfg := by
        funext c; by_cases h : c = ch
        · subst h; simp [cfgChanEnv, hcs]
        · simp [cfgChanEnv, h]
      refine {
        heapBound := fun l c hc => by
          by_cases hll : l = loc
          · subst l; exact hwf.heapBound loc cell hcell
          · simp [hll] at hc; exact hwf.heapBound l c hc
        gidBound := fun g' t' hg' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.gidBound g t hg
          · simp [heq] at hg'; exact hwf.gidBound g' t' hg'
        envSound := fun g' t' y l c hg' hy => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            by_cases hyd : y = dst
            · subst y; simp at hy; obtain ⟨rfl, rfl⟩ := hy
              exact ⟨{ cell with owner := .uniqueOwner g }, by simp, rfl⟩
            · simp [hyd] at hy
              have hneL : l ≠ loc := fun h => no_goroutine_binds_inChannel hwf hcell hown hg (h ▸ hy)
              obtain ⟨c', hc', hm'⟩ := hwf.envSound g t y l c hg hy
              exact ⟨c', by simp [hneL, hc'], hm'⟩
          · simp [heq] at hg'
            have hneL : l ≠ loc := fun h => no_goroutine_binds_inChannel hwf hcell hown hg' (h ▸ hy)
            obtain ⟨c', hc', hm'⟩ := hwf.envSound g' t' y l c hg' hy
            exact ⟨c', by simp [hneL, hc'], hm'⟩
        isoUniqueInEnv := fun g' t' x1 y1 l c hg' hx1 hy1 hne => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            by_cases hx1d : x1 = dst
            · subst hx1d; simp at hx1; obtain ⟨rfl, _⟩ := hx1
              simp [hne] at hy1
              exact False.elim (no_goroutine_binds_inChannel hwf hcell hown hg hy1)
            · simp [hx1d] at hx1
              by_cases hy1d : y1 = dst
              · subst hy1d; simp at hy1; obtain ⟨rfl, _⟩ := hy1
                exact False.elim (no_goroutine_binds_inChannel hwf hcell hown hg hx1)
              · simp [hy1d] at hy1
                exact hwf.isoUniqueInEnv g t x1 y1 l c hg hx1 hy1 hne
          · simp [heq] at hg'; exact hwf.isoUniqueInEnv g' t' x1 y1 l c hg' hx1 hy1 hne
        lockSound := fun g' t' mu hg' hmu => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.lockSound g t mu hg hmu
          · simp [heq] at hg'; exact hwf.lockSound g' t' mu hg' hmu
        chanSound := fun ch' cs' hcs' => by
          by_cases hcc : ch' = ch
          · subst ch'; simp at hcs'; subst hcs'
            refine ⟨hc0, fun _ => hrestNd, fun l hmem => ?_⟩
            have hneL : l ≠ loc := fun h => hnotInRest (h ▸ hmem)
            have hmem' : l ∈ cs.queue := by rw [hq]; simp [hmem]
            obtain ⟨c, hc, h1, h2, h3, h4⟩ := hqs l hmem'
            exact ⟨c, by simp [hneL, hc], h1, h2, h3, h4⟩
          · simp [hcc] at hcs'
            obtain ⟨hc0', hc1', hq'⟩ := hwf.chanSound ch' cs' hcs'
            refine ⟨hc0', hc1', fun l hmem => ?_⟩
            have hneL : l ≠ loc := fun h => inChannel_not_in_other_channel hwf hcell hown hcs' hcc (h ▸ hmem)
            obtain ⟨c, hc, h1, h2, h3, h4⟩ := hq' l hmem
            exact ⟨c, by simp [hneL, hc], h1, h2, h3, h4⟩
        contSound := fun cid ct hct => by
          obtain ⟨hc1', hq'⟩ := hwf.contSound cid ct hct
          refine ⟨hc1', fun l hmem => ?_⟩
          have hneL : l ≠ loc := fun h => inChannel_not_in_container hwf hcell hown hct (h ▸ hmem)
          obtain ⟨c, hc, h1, h2, h3, h4⟩ := hq' l hmem
          exact ⟨c, by simp [hneL, hc], h1, h2, h3, h4⟩
        heapHeaderWF := fun l c hc => by
          by_cases hll : l = loc
          · subst l; simp at hc; subst hc
            have hh := hwf.heapHeaderWF loc cell hcell; rw [hpend] at hh ⊢; exact hh
          · simp [hll] at hc
            have hh := hwf.heapHeaderWF l c hc
            cases hp : c.pending with
            | none => rw [hp] at hh; exact hh
            | some p =>
              rw [hp] at hh
              obtain ⟨h1, h2, t', x', c', rest', hg', hcode', henv', hcw'⟩ := hh
              have hneG : p.1 ≠ g := by
                intro heqg; subst heqg
                rw [hg] at hg'; injection hg' with hteq; subst hteq
                rw [hcode] at hcode'; cases hcode'
              exact ⟨h1, h2, t', x', c', rest', by simp [hneG, hg'], hcode', henv', hcw'⟩
        readLatchWF := fun g' t' x' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_readW1 hnc hcode')
          · simp [heq] at hg'
            obtain ⟨l', c', cell', w0, h1, h2, h3, h4, h5⟩ := hwf.readLatchWF g' t' x' rest' hg' hcode'
            have hneL : l' ≠ loc := fun h => no_goroutine_binds_inChannel hwf hcell hown hg' (h ▸ h1)
            exact ⟨l', c', cell', w0, h1, h2, by simp [hneL, h3], h4, h5⟩
        tailNoCont := fun g' t' i' r' hg' hc' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; simp at hc'; rw [hc'] at hnc; exact noCont_tail hnc
          · simp [heq] at hg'; exact hwf.tailNoCont g' t' i' r' hg' hc'
        writePendingWF := fun g' t' x' v' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_writeW1 hnc hcode')
          · simp [heq] at hg'
            obtain ⟨l', c', cell', h1, h2, h3⟩ := hwf.writePendingWF g' t' x' v' rest' hg' hcode'
            have hneL : l' ≠ loc := fun h => no_goroutine_binds_inChannel hwf hcell hown hg' (h ▸ h1)
            exact ⟨l', c', cell', h1, by simp [hneL, h2], h3⟩
        codeTyped := fun g' t' hg' => by
          rw [hchEq]
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            refine ⟨B, ?_, ?_⟩
            · intro b hb
              obtain ⟨e, heB, hbv, heov⟩ := hbt b hb
              have hne : e.ovar ≠ dst := fun h => by rw [h, hdstEnv] at heov; cases heov
              exact ⟨e, heB, hbv, by simp [hne, heov]⟩
            · have htyEq2 : goroutineTyEnv { cfg with
                  heap := fnUpdate cfg.heap loc (some { cell with owner := .uniqueOwner g })
                  channels := fnUpdate cfg.channels ch (some { cs with queue := qrest })
                  goroutines := fnUpdate cfg.goroutines g (some { t with code := rest, env := fnUpdate t.env dst (some (loc, .iso)) }) }
                  { t with code := rest, env := fnUpdate t.env dst (some (loc, .iso)) } =
                  fnUpdate (goroutineTyEnv cfg t) dst (some (.iso, cs.elemTy)) := by
                funext v; by_cases hvd : v = dst
                · subst hvd; simp [goroutineTyEnv, htyCell]
                · simp only [goroutineTyEnv, fnUpdate_ne _ _ _ _ hvd]
                  cases hv : t.env v with
                  | none => rfl
                  | some p =>
                    obtain ⟨l, c⟩ := p
                    obtain ⟨c', hc', _⟩ := hwf.envSound g t v l c hg hv
                    obtain ⟨c'', hc'', hty⟩ := hheq l c' hc'
                    simp [hc', hc'', hty]
              rw [htyEq2]; exact hrest
          · simp [heq] at hg'
            obtain ⟨B', hbt', hct'⟩ := hwf.codeTyped g' t' hg'
            refine ⟨B', hbt', ?_⟩
            rw [goroutineTyEnv_heap_same_ty (cfg' := _) hheq
              (fun y l c hy => let ⟨c', hc', _⟩ := hwf.envSound g' t' y l c hg' hy; ⟨c', hc'⟩)]
            exact hct'
      }

  | @stepChanRecvShared g t dst ch loc cs qrest rest hg hgid hcode hcs hsh hq =>
    obtain ⟨B, hbt, hct⟩ := hwf.codeTyped g t hg
    have hnc := hwf.tailNoCont g t _ rest hg hcode
    rw [hcode] at hct
    cases hct with
    | chanRecv hdstNone hch _ hrest =>
      have hdstEnv : t.env dst = none := env_none_of_tyEnv_none hwf hg hdstNone
      obtain ⟨hc0, hc1, hqs⟩ := hwf.chanSound ch cs hcs
      have hmemLoc : loc ∈ cs.queue := by rw [hq]; simp
      obtain ⟨cell, hcell, htyCell, _, himm, hmu⟩ := hqs loc hmemLoc
      simp [cfgChanEnv, hcs] at hch
      obtain ⟨hcapEq, htyEq⟩ := hch
      subst hcapEq; subst htyEq
      have hmatch : CapMatchesOwner g cs.elemCap cell.owner := by
        rcases hsh with h | ⟨mu, h⟩
        · rw [h]; exact (himm h).1
        · rw [h]; exact hmu mu h
      have hchEq := cfgChanEnv_update_same (cs' := { cs with queue := qrest }) hcs rfl rfl
      refine {
        heapBound := hwf.heapBound
        gidBound := fun g' t' hg' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.gidBound g t hg
          · simp [heq] at hg'; exact hwf.gidBound g' t' hg'
        envSound := fun g' t' y l c hg' hy => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            by_cases hyd : y = dst
            · subst hyd; simp at hy; obtain ⟨rfl, rfl⟩ := hy
              exact ⟨cell, hcell, hmatch⟩
            · simp [hyd] at hy; exact hwf.envSound g t y l c hg hy
          · simp [heq] at hg'; exact hwf.envSound g' t' y l c hg' hy
        isoUniqueInEnv := fun g' t' x1 y1 l c hg' hx1 hy1 hne => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            by_cases hx1d : x1 = dst
            · subst hx1d; simp at hx1
              obtain ⟨_, hci⟩ := hx1
              rcases hsh with h | ⟨_, h⟩ <;> (rw [h] at hci; cases hci)
            · simp [hx1d] at hx1
              by_cases hy1d : y1 = dst
              · subst y1; simp at hy1; obtain ⟨rfl, rfl⟩ := hy1
                obtain ⟨c1, hc1', hm1⟩ := hwf.envSound g t x1 loc .iso hg hx1
                rw [hcell] at hc1'; injection hc1' with hceq; subst hceq
                rcases hsh with h | ⟨mu, h⟩
                · have h1 := (himm h).1; simp [CapMatchesOwner] at hm1; rw [hm1] at h1; cases h1
                · have h1 := hmu mu h; simp [CapMatchesOwner] at hm1; rw [hm1] at h1; cases h1
              · simp [hy1d] at hy1
                exact hwf.isoUniqueInEnv g t x1 y1 l c hg hx1 hy1 hne
          · simp [heq] at hg'; exact hwf.isoUniqueInEnv g' t' x1 y1 l c hg' hx1 hy1 hne
        lockSound := fun g' t' mu hg' hmu => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.lockSound g t mu hg hmu
          · simp [heq] at hg'; exact hwf.lockSound g' t' mu hg' hmu
        chanSound := fun ch' cs' hcs' => by
          by_cases hcc : ch' = ch
          · subst ch'; simp at hcs'; subst hcs'
            refine ⟨hc0, fun hiso => by rcases hsh with h | ⟨_, h⟩ <;> (rw [h] at hiso; cases hiso),
              fun l hmem => hqs l (by rw [hq]; simp [hmem])⟩
          · simp [hcc] at hcs'; exact hwf.chanSound ch' cs' hcs'
        contSound := hwf.contSound
        heapHeaderWF := fun l c hc => by
          have hh := hwf.heapHeaderWF l c hc
          cases hp : c.pending with
          | none => rw [hp] at hh; exact hh
          | some p =>
            rw [hp] at hh
            obtain ⟨h1, h2, t', x', c', rest', hg', hcode', henv', hcw'⟩ := hh
            have hneG : p.1 ≠ g := by
              intro heqg; subst heqg
              rw [hg] at hg'; injection hg' with hteq; subst hteq
              rw [hcode] at hcode'; cases hcode'
            exact ⟨h1, h2, t', x', c', rest', by simp [hneG, hg'], hcode', henv', hcw'⟩
        readLatchWF := fun g' t' x' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_readW1 hnc hcode')
          · simp [heq] at hg'; exact hwf.readLatchWF g' t' x' rest' hg' hcode'
        tailNoCont := fun g' t' i' r' hg' hc' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; simp at hc'; rw [hc'] at hnc; exact noCont_tail hnc
          · simp [heq] at hg'; exact hwf.tailNoCont g' t' i' r' hg' hc'
        writePendingWF := fun g' t' x' v' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_writeW1 hnc hcode')
          · simp [heq] at hg'; exact hwf.writePendingWF g' t' x' v' rest' hg' hcode'
        codeTyped := fun g' t' hg' => by
          have hchEq2 : cfgChanEnv { cfg with
              channels := fnUpdate cfg.channels ch (some { cs with queue := qrest })
              goroutines := fnUpdate cfg.goroutines g (some { t with code := rest, env := fnUpdate t.env dst (some (loc, cs.elemCap)) }) } =
              cfgChanEnv cfg := hchEq
          rw [hchEq2]
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            refine ⟨B, ?_, ?_⟩
            · intro b hb
              obtain ⟨e, heB, hbv, heov⟩ := hbt b hb
              have hne : e.ovar ≠ dst := fun h => by rw [h, hdstEnv] at heov; cases heov
              exact ⟨e, heB, hbv, by simp [hne, heov]⟩
            · have htyEq2 : goroutineTyEnv cfg { t with code := rest, env := fnUpdate t.env dst (some (loc, cs.elemCap)) } =
                  fnUpdate (goroutineTyEnv cfg t) dst (some (cs.elemCap, cs.elemTy)) := by
                funext v; by_cases hvd : v = dst
                · subst hvd; simp [goroutineTyEnv, hcell, htyCell]
                · simp [goroutineTyEnv, hvd]
              change CodeTyped _ _ (goroutineTyEnv cfg _) _ _ _; rw [htyEq2]; exact hrest
          · simp [heq] at hg'; exact hwf.codeTyped g' t' hg'
      }

  | @stepSpawnNone g t body rest hg hgid hcode =>
    obtain ⟨B, hbt, hct⟩ := hwf.codeTyped g t hg
    have hnc := hwf.tailNoCont g t _ rest hg hcode
    have hgLt : g < cfg.nextGid := (hwf.gidBound g t hg).1
    have hgNeNew : g ≠ cfg.nextGid := Nat.ne_of_lt hgLt
    rw [hcode] at hct
    cases hct with
    | spawnNone hncBody hbody hrest =>
      refine {
        heapBound := hwf.heapBound
        gidBound := fun g' t' hg' => by
          by_cases hnew : g' = cfg.nextGid
          · subst hnew; simp at hg'; subst hg'; exact ⟨Nat.lt_succ_self _, rfl⟩
          · simp [hnew] at hg'
            by_cases heq : g' = g
            · subst g'; simp at hg'; subst hg'
              exact ⟨Nat.lt_succ_of_lt hgLt, hgid⟩
            · simp [heq] at hg'
              have hb := hwf.gidBound g' t' hg'
              exact ⟨Nat.lt_succ_of_lt hb.1, hb.2⟩
        envSound := fun g' t' y l c hg' hy => by
          by_cases hnew : g' = cfg.nextGid
          · subst hnew; simp at hg'; subst hg'; simp at hy
          · simp [hnew] at hg'
            by_cases heq : g' = g
            · subst g'; simp at hg'; subst hg'; exact hwf.envSound g t y l c hg hy
            · simp [heq] at hg'; exact hwf.envSound g' t' y l c hg' hy
        isoUniqueInEnv := fun g' t' x1 y1 l c hg' hx1 hy1 hne => by
          by_cases hnew : g' = cfg.nextGid
          · subst hnew; simp at hg'; subst hg'; simp at hx1
          · simp [hnew] at hg'
            by_cases heq : g' = g
            · subst g'; simp at hg'; subst hg'; exact hwf.isoUniqueInEnv g t x1 y1 l c hg hx1 hy1 hne
            · simp [heq] at hg'; exact hwf.isoUniqueInEnv g' t' x1 y1 l c hg' hx1 hy1 hne
        lockSound := fun g' t' mu hg' hmu => by
          by_cases hnew : g' = cfg.nextGid
          · subst hnew; simp at hg'; subst hg'; simp at hmu
          · simp [hnew] at hg'
            by_cases heq : g' = g
            · subst g'; simp at hg'; subst hg'; exact hwf.lockSound g t mu hg hmu
            · simp [heq] at hg'; exact hwf.lockSound g' t' mu hg' hmu
        chanSound := hwf.chanSound
        contSound := hwf.contSound
        heapHeaderWF := fun l c hc => by
          have hh := hwf.heapHeaderWF l c hc
          cases hp : c.pending with
          | none => rw [hp] at hh; exact hh
          | some p =>
            rw [hp] at hh
            obtain ⟨h1, h2, t', x', c', rest', hg', hcode', henv', hcw'⟩ := hh
            have hneNew : p.1 ≠ cfg.nextGid := Nat.ne_of_lt (hwf.gidBound p.1 t' hg').1
            have hneG : p.1 ≠ g := by
              intro heqg; subst heqg
              rw [hg] at hg'; injection hg' with hteq; subst hteq
              rw [hcode] at hcode'; cases hcode'
            exact ⟨h1, h2, t', x', c', rest', by simp [hneNew, hneG, hg'], hcode', henv', hcw'⟩
        readLatchWF := fun g' t' x' rest' hg' hcode' => by
          by_cases hnew : g' = cfg.nextGid
          · subst hnew; simp at hg'; subst hg'; exact False.elim (noCont_not_readW1 hncBody hcode')
          · simp [hnew] at hg'
            by_cases heq : g' = g
            · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_readW1 hnc hcode')
            · simp [heq] at hg'; exact hwf.readLatchWF g' t' x' rest' hg' hcode'
        tailNoCont := fun g' t' i' r' hg' hc' => by
          by_cases hnew : g' = cfg.nextGid
          · subst hnew; simp at hg'; subst hg'; simp at hc'; rw [hc'] at hncBody; exact noCont_tail hncBody
          · simp [hnew] at hg'
            by_cases heq : g' = g
            · subst g'; simp at hg'; subst hg'; simp at hc'; rw [hc'] at hnc; exact noCont_tail hnc
            · simp [heq] at hg'; exact hwf.tailNoCont g' t' i' r' hg' hc'
        writePendingWF := fun g' t' x' v' rest' hg' hcode' => by
          by_cases hnew : g' = cfg.nextGid
          · subst hnew; simp at hg'; subst hg'; exact False.elim (noCont_not_writeW1 hncBody hcode')
          · simp [hnew] at hg'
            by_cases heq : g' = g
            · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_writeW1 hnc hcode')
            · simp [heq] at hg'; exact hwf.writePendingWF g' t' x' v' rest' hg' hcode'
        codeTyped := fun g' t' hg' => by
          by_cases hnew : g' = cfg.nextGid
          · subst hnew; simp at hg'; subst hg'
            refine ⟨[], fun _ h => by simp at h, ?_⟩
            have htyEmpty : goroutineTyEnv
                { cfg with
                  nextGid := cfg.nextGid + 1
                  goroutines := fnUpdate (fnUpdate cfg.goroutines g (some { t with code := rest }))
                    cfg.nextGid (some { gid := cfg.nextGid, code := body, env := (fun _ => none), locks := [], borrows := [], latched := none }) }
                { gid := cfg.nextGid, code := body, env := (fun _ => none), locks := [], borrows := [], latched := none } = fun _ => none := by
              funext v; simp [goroutineTyEnv]
            rw [htyEmpty]; exact hbody
          · simp [hnew] at hg'
            by_cases heq : g' = g
            · subst g'; simp at hg'; subst hg'; exact ⟨B, hbt, hrest⟩
            · simp [heq] at hg'; exact hwf.codeTyped g' t' hg'
      }

  | @stepSpawnIso g t cVar pVar loc cell body rest hg hgid hcode henv hcell =>
    obtain ⟨B, hbt, hct⟩ := hwf.codeTyped g t hg
    have hnc := hwf.tailNoCont g t _ rest hg hcode
    have hgLt : g < cfg.nextGid := (hwf.gidBound g t hg).1
    rw [hcode] at hct
    cases hct with
    | spawnIso hgx hnb hncBody hbody hrest =>
      have htyCell := hgx
      simp only [goroutineTyEnv, henv, hcell, Option.map] at htyCell
      injection htyCell with hp
      cases hp
      obtain ⟨c2, hc2, hown⟩ := hwf.envSound g t pVar loc .iso hg henv
      rw [hcell] at hc2; injection hc2 with hceq; subst hceq
      have hpend : cell.pending = none :=
        unique_cell_quiescent hwf hg hcell hown (fun x' v' r' hc => by rw [hcode] at hc; cases hc)
      have hnoOtherVar := no_other_var_when_iso_unborrowed hwf hg hbt henv hnb
      have hheq : ∀ l c, cfg.heap l = some c →
          ∃ c', fnUpdate cfg.heap loc (some { cell with owner := .uniqueOwner cfg.nextGid }) l = some c' ∧
            c'.ty = c.ty := by
        intro l c hc
        by_cases hll : l = loc
        · subst l; rw [hcell] at hc; injection hc with hceq2; subst hceq2
          exact ⟨{ cell with owner := .uniqueOwner cfg.nextGid }, by simp, rfl⟩
        · exact ⟨c, by simp [hll, hc], rfl⟩
      refine {
        heapBound := fun l c hc => by
          by_cases hll : l = loc
          · subst l; exact hwf.heapBound loc cell hcell
          · simp [hll] at hc; exact hwf.heapBound l c hc
        gidBound := fun g' t' hg' => by
          by_cases hnew : g' = cfg.nextGid
          · subst hnew; simp at hg'; subst hg'; exact ⟨Nat.lt_succ_self _, rfl⟩
          · simp [hnew] at hg'
            by_cases heq : g' = g
            · subst g'; simp at hg'; subst hg'; exact ⟨Nat.lt_succ_of_lt hgLt, hgid⟩
            · simp [heq] at hg'
              have hb := hwf.gidBound g' t' hg'
              exact ⟨Nat.lt_succ_of_lt hb.1, hb.2⟩
        envSound := fun g' t' y l c hg' hy => by
          by_cases hnew : g' = cfg.nextGid
          · subst hnew; simp at hg'; subst hg'
            by_cases hyc : y = cVar
            · subst y; simp at hy; obtain ⟨rfl, rfl⟩ := hy
              exact ⟨{ cell with owner := .uniqueOwner cfg.nextGid }, by simp, rfl⟩
            · simp [hyc] at hy
          · simp [hnew] at hg'
            by_cases heq : g' = g
            · subst g'; simp at hg'; subst hg'
              by_cases hyp : y = pVar
              · subst hyp; simp at hy
              · simp [hyp] at hy
                have hneL : l ≠ loc := fun h => hnoOtherVar y c hyp (h ▸ hy)
                obtain ⟨c', hc', hm'⟩ := hwf.envSound g t y l c hg hy
                exact ⟨c', by simp [hneL, hc'], hm'⟩
            · simp [heq] at hg'
              have hneL : l ≠ loc := fun h => no_other_goroutine_binds_unique hwf hcell hown hg' heq (h ▸ hy)
              obtain ⟨c', hc', hm'⟩ := hwf.envSound g' t' y l c hg' hy
              exact ⟨c', by simp [hneL, hc'], hm'⟩
        isoUniqueInEnv := fun g' t' x1 y1 l c hg' hx1 hy1 hne => by
          by_cases hnew : g' = cfg.nextGid
          · subst hnew; simp at hg'; subst hg'
            by_cases hx1c : x1 = cVar
            · subst hx1c; simp [hne] at hy1
            · simp [hx1c] at hx1
          · simp [hnew] at hg'
            by_cases heq : g' = g
            · subst g'; simp at hg'; subst hg'
              by_cases hx1p : x1 = pVar
              · subst hx1p; simp at hx1
              · simp [hx1p] at hx1
                by_cases hy1p : y1 = pVar
                · subst hy1p; simp at hy1
                · simp [hy1p] at hy1
                  exact hwf.isoUniqueInEnv g t x1 y1 l c hg hx1 hy1 hne
            · simp [heq] at hg'; exact hwf.isoUniqueInEnv g' t' x1 y1 l c hg' hx1 hy1 hne
        lockSound := fun g' t' mu hg' hmu => by
          by_cases hnew : g' = cfg.nextGid
          · subst hnew; simp at hg'; subst hg'; simp at hmu
          · simp [hnew] at hg'
            by_cases heq : g' = g
            · subst g'; simp at hg'; subst hg'; exact hwf.lockSound g t mu hg hmu
            · simp [heq] at hg'; exact hwf.lockSound g' t' mu hg' hmu
        chanSound := fun ch cs hcs => by
          obtain ⟨hc0, hc1, hq⟩ := hwf.chanSound ch cs hcs
          refine ⟨hc0, hc1, fun l hmem => ?_⟩
          have hneL : l ≠ loc := fun h => unique_not_in_channel hwf hcell hown hcs (h ▸ hmem)
          obtain ⟨c, hc, h1, h2, h3, h4⟩ := hq l hmem
          exact ⟨c, by simp [hneL, hc], h1, h2, h3, h4⟩
        contSound := fun cid ct hct => by
          obtain ⟨hc1, hq⟩ := hwf.contSound cid ct hct
          refine ⟨hc1, fun l hmem => ?_⟩
          have hneL : l ≠ loc := fun h => unique_not_in_container hwf hcell hown hct (h ▸ hmem)
          obtain ⟨c, hc, h1, h2, h3, h4⟩ := hq l hmem
          exact ⟨c, by simp [hneL, hc], h1, h2, h3, h4⟩
        heapHeaderWF := fun l c hc => by
          by_cases hll : l = loc
          · subst l; simp at hc; subst hc
            have hh := hwf.heapHeaderWF loc cell hcell; rw [hpend] at hh ⊢; exact hh
          · simp [hll] at hc
            have hh := hwf.heapHeaderWF l c hc
            cases hp : c.pending with
            | none => rw [hp] at hh; exact hh
            | some p =>
              rw [hp] at hh
              obtain ⟨h1, h2, t', x', c', rest', hg', hcode', henv', hcw'⟩ := hh
              have hneNew : p.1 ≠ cfg.nextGid := Nat.ne_of_lt (hwf.gidBound p.1 t' hg').1
              have hneG : p.1 ≠ g := by
                intro heqg; subst heqg
                rw [hg] at hg'; injection hg' with hteq; subst hteq
                rw [hcode] at hcode'; cases hcode'
              exact ⟨h1, h2, t', x', c', rest', by simp [hneNew, hneG, hg'], hcode', henv', hcw'⟩
        readLatchWF := fun g' t' x' rest' hg' hcode' => by
          by_cases hnew : g' = cfg.nextGid
          · subst hnew; simp at hg'; subst hg'; exact False.elim (noCont_not_readW1 hncBody hcode')
          · simp [hnew] at hg'
            by_cases heq : g' = g
            · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_readW1 hnc hcode')
            · simp [heq] at hg'
              obtain ⟨l', c', cell', w0, h1, h2, h3, h4, h5⟩ := hwf.readLatchWF g' t' x' rest' hg' hcode'
              have hneL : l' ≠ loc := fun h => no_other_goroutine_binds_unique hwf hcell hown hg' heq (h ▸ h1)
              exact ⟨l', c', cell', w0, h1, h2, by simp [hneL, h3], h4, h5⟩
        tailNoCont := fun g' t' i' r' hg' hc' => by
          by_cases hnew : g' = cfg.nextGid
          · subst hnew; simp at hg'; subst hg'; simp at hc'; rw [hc'] at hncBody; exact noCont_tail hncBody
          · simp [hnew] at hg'
            by_cases heq : g' = g
            · subst g'; simp at hg'; subst hg'; simp at hc'; rw [hc'] at hnc; exact noCont_tail hnc
            · simp [heq] at hg'; exact hwf.tailNoCont g' t' i' r' hg' hc'
        writePendingWF := fun g' t' x' v' rest' hg' hcode' => by
          by_cases hnew : g' = cfg.nextGid
          · subst hnew; simp at hg'; subst hg'; exact False.elim (noCont_not_writeW1 hncBody hcode')
          · simp [hnew] at hg'
            by_cases heq : g' = g
            · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_writeW1 hnc hcode')
            · simp [heq] at hg'
              obtain ⟨l', c', cell', h1, h2, h3⟩ := hwf.writePendingWF g' t' x' v' rest' hg' hcode'
              have hneL : l' ≠ loc := fun h => no_other_goroutine_binds_unique hwf hcell hown hg' heq (h ▸ h1)
              exact ⟨l', c', cell', h1, by simp [hneL, h2], h3⟩
        codeTyped := fun g' t' hg' => by
          by_cases hnew : g' = cfg.nextGid
          · subst hnew; simp at hg'; subst hg'
            refine ⟨[], fun _ h => by simp at h, ?_⟩
            have htyChild : goroutineTyEnv { cfg with
                nextGid := cfg.nextGid + 1
                heap := fnUpdate cfg.heap loc (some { cell with owner := .uniqueOwner cfg.nextGid })
                goroutines := fnUpdate
                  (fnUpdate cfg.goroutines g (some { t with code := rest, env := fnUpdate t.env pVar none }))
                  cfg.nextGid
                  (some { gid := cfg.nextGid, code := body,
                          env := fnUpdate (fun _ => none) cVar (some (loc, .iso)),
                          locks := [], borrows := [], latched := none }) }
                { gid := cfg.nextGid, code := body,
                  env := fnUpdate (fun _ => none) cVar (some (loc, .iso)),
                  locks := [], borrows := [], latched := none } =
                fnUpdate (fun _ => none) cVar (some (.iso, cell.ty)) := by
              funext v; by_cases hvc : v = cVar
              · subst hvc; simp [goroutineTyEnv]
              · simp [goroutineTyEnv, hvc]
            rw [htyChild]; exact hbody
          · simp [hnew] at hg'
            by_cases heq : g' = g
            · subst g'; simp at hg'; subst hg'
              refine ⟨B, ?_, ?_⟩
              · intro b hb
                obtain ⟨e, heB, hbv, heov⟩ := hbt b hb
                have hne : e.ovar ≠ pVar := hnb e heB
                exact ⟨e, heB, hbv, by simp [hne, heov]⟩
              · have htyPar : goroutineTyEnv { cfg with
                    nextGid := cfg.nextGid + 1
                    heap := fnUpdate cfg.heap loc (some { cell with owner := .uniqueOwner cfg.nextGid })
                    goroutines := fnUpdate
                      (fnUpdate cfg.goroutines g (some { t with code := rest, env := fnUpdate t.env pVar none }))
                      cfg.nextGid
                      (some { gid := cfg.nextGid, code := body,
                              env := fnUpdate (fun _ => none) cVar (some (loc, .iso)),
                              locks := [], borrows := [], latched := none }) }
                    { t with code := rest, env := fnUpdate t.env pVar none } =
                    fnUpdate (goroutineTyEnv cfg t) pVar none := by
                  funext v; by_cases hvp : v = pVar
                  · subst hvp; simp [goroutineTyEnv]
                  · simp only [goroutineTyEnv, fnUpdate_ne _ _ _ _ hvp]
                    cases hv : t.env v with
                    | none => rfl
                    | some p =>
                      obtain ⟨l, c⟩ := p
                      obtain ⟨c', hc', _⟩ := hwf.envSound g t v l c hg hv
                      obtain ⟨c'', hc'', hty⟩ := hheq l c' hc'
                      simp [hc', hc'', hty]
                rw [htyPar]; exact hrest
            · simp [heq] at hg'
              obtain ⟨B', hbt', hct'⟩ := hwf.codeTyped g' t' hg'
              refine ⟨B', hbt', ?_⟩
              rw [goroutineTyEnv_heap_same_ty (cfg' := _) hheq
                (fun y l c hy => let ⟨c', hc', _⟩ := hwf.envSound g' t' y l c hg' hy; ⟨c', hc'⟩)]
              exact hct'
      }
    | spawnShared hgx hsh _ _ _ =>
      simp [goroutineTyEnv, henv, hcell] at hgx
      rcases hsh with h | ⟨_, h⟩ <;> (rw [← hgx.1] at h; cases h)

  | @stepSpawnShared g t cVar pVar loc cap body rest hg hgid hcode henv hsh =>
    obtain ⟨B, hbt, hct⟩ := hwf.codeTyped g t hg
    have hnc := hwf.tailNoCont g t _ rest hg hcode
    have hgLt : g < cfg.nextGid := (hwf.gidBound g t hg).1
    obtain ⟨cell, hcell, hown⟩ := hwf.envSound g t pVar loc cap hg henv
    rw [hcode] at hct
    cases hct with
    | spawnIso hgx _ _ _ _ =>
      simp [goroutineTyEnv, henv, hcell] at hgx
      rcases hsh with h | ⟨_, h⟩ <;> (rw [h] at hgx; cases hgx.1)
    | spawnShared hgx _ hncBody hbody hrest =>
      simp [goroutineTyEnv, henv, hcell] at hgx
      obtain ⟨hcapEq, htyEq⟩ := hgx
      subst hcapEq; subst htyEq
      have hmatchChild : CapMatchesOwner cfg.nextGid cap cell.owner := by
        rcases hsh with rfl | ⟨mu, rfl⟩ <;> exact hown
      refine {
        heapBound := hwf.heapBound
        gidBound := fun g' t' hg' => by
          by_cases hnew : g' = cfg.nextGid
          · subst hnew; simp at hg'; subst hg'; exact ⟨Nat.lt_succ_self _, rfl⟩
          · simp [hnew] at hg'
            by_cases heq : g' = g
            · subst g'; simp at hg'; subst hg'; exact ⟨Nat.lt_succ_of_lt hgLt, hgid⟩
            · simp [heq] at hg'
              have hb := hwf.gidBound g' t' hg'
              exact ⟨Nat.lt_succ_of_lt hb.1, hb.2⟩
        envSound := fun g' t' y l c hg' hy => by
          by_cases hnew : g' = cfg.nextGid
          · subst hnew; simp at hg'; subst hg'
            by_cases hyc : y = cVar
            · subst hyc; simp at hy; obtain ⟨rfl, rfl⟩ := hy
              exact ⟨cell, hcell, hmatchChild⟩
            · simp [hyc] at hy
          · simp [hnew] at hg'
            by_cases heq : g' = g
            · subst g'; simp at hg'; subst hg'; exact hwf.envSound g t y l c hg hy
            · simp [heq] at hg'; exact hwf.envSound g' t' y l c hg' hy
        isoUniqueInEnv := fun g' t' x1 y1 l c hg' hx1 hy1 hne => by
          by_cases hnew : g' = cfg.nextGid
          · subst hnew; simp at hg'; subst hg'
            by_cases hx1c : x1 = cVar
            · subst hx1c; simp [hne] at hy1
            · simp [hx1c] at hx1
          · simp [hnew] at hg'
            by_cases heq : g' = g
            · subst g'; simp at hg'; subst hg'; exact hwf.isoUniqueInEnv g t x1 y1 l c hg hx1 hy1 hne
            · simp [heq] at hg'; exact hwf.isoUniqueInEnv g' t' x1 y1 l c hg' hx1 hy1 hne
        lockSound := fun g' t' mu hg' hmu => by
          by_cases hnew : g' = cfg.nextGid
          · subst hnew; simp at hg'; subst hg'; simp at hmu
          · simp [hnew] at hg'
            by_cases heq : g' = g
            · subst g'; simp at hg'; subst hg'; exact hwf.lockSound g t mu hg hmu
            · simp [heq] at hg'; exact hwf.lockSound g' t' mu hg' hmu
        chanSound := hwf.chanSound
        contSound := hwf.contSound
        heapHeaderWF := fun l c hc => by
          have hh := hwf.heapHeaderWF l c hc
          cases hp : c.pending with
          | none => rw [hp] at hh; exact hh
          | some p =>
            rw [hp] at hh
            obtain ⟨h1, h2, t', x', c', rest', hg', hcode', henv', hcw'⟩ := hh
            have hneNew : p.1 ≠ cfg.nextGid := Nat.ne_of_lt (hwf.gidBound p.1 t' hg').1
            have hneG : p.1 ≠ g := by
              intro heqg; subst heqg
              rw [hg] at hg'; injection hg' with hteq; subst hteq
              rw [hcode] at hcode'; cases hcode'
            exact ⟨h1, h2, t', x', c', rest', by simp [hneNew, hneG, hg'], hcode', henv', hcw'⟩
        readLatchWF := fun g' t' x' rest' hg' hcode' => by
          by_cases hnew : g' = cfg.nextGid
          · subst hnew; simp at hg'; subst hg'; exact False.elim (noCont_not_readW1 hncBody hcode')
          · simp [hnew] at hg'
            by_cases heq : g' = g
            · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_readW1 hnc hcode')
            · simp [heq] at hg'; exact hwf.readLatchWF g' t' x' rest' hg' hcode'
        tailNoCont := fun g' t' i' r' hg' hc' => by
          by_cases hnew : g' = cfg.nextGid
          · subst hnew; simp at hg'; subst hg'; simp at hc'; rw [hc'] at hncBody; exact noCont_tail hncBody
          · simp [hnew] at hg'
            by_cases heq : g' = g
            · subst g'; simp at hg'; subst hg'; simp at hc'; rw [hc'] at hnc; exact noCont_tail hnc
            · simp [heq] at hg'; exact hwf.tailNoCont g' t' i' r' hg' hc'
        writePendingWF := fun g' t' x' v' rest' hg' hcode' => by
          by_cases hnew : g' = cfg.nextGid
          · subst hnew; simp at hg'; subst hg'; exact False.elim (noCont_not_writeW1 hncBody hcode')
          · simp [hnew] at hg'
            by_cases heq : g' = g
            · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_writeW1 hnc hcode')
            · simp [heq] at hg'; exact hwf.writePendingWF g' t' x' v' rest' hg' hcode'
        codeTyped := fun g' t' hg' => by
          by_cases hnew : g' = cfg.nextGid
          · subst hnew; simp at hg'; subst hg'
            refine ⟨[], fun _ h => by simp at h, ?_⟩
            have htyChild : goroutineTyEnv
                { cfg with
                  nextGid := cfg.nextGid + 1
                  goroutines := fnUpdate (fnUpdate cfg.goroutines g (some { t with code := rest }))
                    cfg.nextGid (some { gid := cfg.nextGid, code := body, env := fnUpdate (fun _ => none) cVar (some (loc, cap)), locks := [], borrows := [], latched := none }) }
                { gid := cfg.nextGid, code := body, env := fnUpdate (fun _ => none) cVar (some (loc, cap)), locks := [], borrows := [], latched := none } =
                fnUpdate (fun _ => none) cVar (some (cap, cell.ty)) := by
              funext v; by_cases hvc : v = cVar
              · subst hvc; simp [goroutineTyEnv, hcell]
              · simp [goroutineTyEnv, hvc]
            rw [htyChild]; exact hbody
          · simp [hnew] at hg'
            by_cases heq : g' = g
            · subst g'; simp at hg'; subst hg'; exact ⟨B, hbt, hrest⟩
            · simp [heq] at hg'; exact hwf.codeTyped g' t' hg'
      }

  | @stepContainerPublishIso g t family cid x loc cell ct rest hg hgid hcode henv hcell hct hfam =>
    obtain ⟨B, hbt, hcty⟩ := hwf.codeTyped g t hg
    have hnc := hwf.tailNoCont g t _ rest hg hcode
    rw [hcode] at hcty
    cases hcty with
    | containerPublishImm hgx _ _ _ _ =>
      simp [goroutineTyEnv, henv, hcell] at hgx
    | containerPublishIso hgx hck _ hnb hrest =>
      have htyCell : cell.ty = ct.elemTy := by
        simp [goroutineTyEnv, henv, hcell] at hgx
        simp [cfgContEnv, hct] at hck
        exact hgx.trans hck.2.symm
      obtain ⟨c2, hc2, hown⟩ := hwf.envSound g t x loc .iso hg henv
      rw [hcell] at hc2; injection hc2 with hceq; subst hceq
      have hpend : cell.pending = none :=
        unique_cell_quiescent hwf hg hcell hown (fun x' v' r' hc => by rw [hcode] at hc; cases hc)
      have hnoOtherVar := no_other_var_when_iso_unborrowed hwf hg hbt henv hnb
      let newOwner := if family == .syncPool then OwnershipState.inPool cid else OwnershipState.sharedImm
      have hheq : ∀ l c, cfg.heap l = some c →
          ∃ c', fnUpdate cfg.heap loc (some { cell with owner := newOwner }) l = some c' ∧ c'.ty = c.ty := by
        intro l c hc
        by_cases hll : l = loc
        · subst l; rw [hcell] at hc; injection hc with hceq2; subst hceq2; exact ⟨{ cell with owner := newOwner }, by simp, rfl⟩
        · exact ⟨c, by simp [hll, hc], rfl⟩
      have hctEq : cfgContEnv { cfg with
          heap := fnUpdate cfg.heap loc (some { cell with owner := newOwner })
          containers := fnUpdate cfg.containers cid (some { ct with contents := loc :: ct.contents })
          goroutines := fnUpdate cfg.goroutines g (some { t with code := rest, env := fnUpdate t.env x none }) } =
          cfgContEnv cfg := by
        funext c; by_cases h : c = cid
        · subst h; simp [cfgContEnv, hct]
        · simp [cfgContEnv, h]
      refine {
        heapBound := fun l c hc => by
          by_cases hll : l = loc
          · subst l; exact hwf.heapBound loc cell hcell
          · simp [hll] at hc; exact hwf.heapBound l c hc
        gidBound := fun g' t' hg' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.gidBound g t hg
          · simp [heq] at hg'; exact hwf.gidBound g' t' hg'
        envSound := fun g' t' y l c hg' hy => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            by_cases hyx : y = x
            · subst hyx; simp at hy
            · simp [hyx] at hy
              have hneL : l ≠ loc := fun h => hnoOtherVar y c hyx (h ▸ hy)
              obtain ⟨c', hc', hm'⟩ := hwf.envSound g t y l c hg hy
              exact ⟨c', by simp [hneL, hc'], hm'⟩
          · simp [heq] at hg'
            have hneL : l ≠ loc := fun h => no_other_goroutine_binds_unique hwf hcell hown hg' heq (h ▸ hy)
            obtain ⟨c', hc', hm'⟩ := hwf.envSound g' t' y l c hg' hy
            exact ⟨c', by simp [hneL, hc'], hm'⟩
        isoUniqueInEnv := fun g' t' x1 y1 l c hg' hx1 hy1 hne => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            by_cases hx1x : x1 = x
            · subst hx1x; simp at hx1
            · simp [hx1x] at hx1
              by_cases hy1x : y1 = x
              · subst hy1x; simp at hy1
              · simp [hy1x] at hy1
                exact hwf.isoUniqueInEnv g t x1 y1 l c hg hx1 hy1 hne
          · simp [heq] at hg'; exact hwf.isoUniqueInEnv g' t' x1 y1 l c hg' hx1 hy1 hne
        lockSound := fun g' t' mu hg' hmu => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.lockSound g t mu hg hmu
          · simp [heq] at hg'; exact hwf.lockSound g' t' mu hg' hmu
        chanSound := fun ch cs hcs => by
          obtain ⟨hc0, hc1, hq⟩ := hwf.chanSound ch cs hcs
          refine ⟨hc0, hc1, fun l hmem => ?_⟩
          have hneL : l ≠ loc := fun h => unique_not_in_channel hwf hcell hown hcs (h ▸ hmem)
          obtain ⟨c, hc, h1, h2, h3, h4⟩ := hq l hmem
          exact ⟨c, by simp [hneL, hc], h1, h2, h3, h4⟩
        contSound := fun cid' ct' hct' => by
          by_cases hcc : cid' = cid
          · subst cid'; simp at hct'; subst hct'
            obtain ⟨hc1, hq⟩ := hwf.contSound cid ct hct
            have hnotIn : loc ∉ ct.contents := fun hmem => unique_not_in_container hwf hcell hown hct hmem
            refine ⟨fun hp => List.nodup_cons.mpr ⟨hnotIn, hc1 hp⟩, fun l hmem => ?_⟩
            simp at hmem
            cases hmem with
            | inl heql =>
              subst heql
              refine ⟨{ cell with owner := newOwner }, by simp [newOwner], htyCell, hpend, ?_, ?_⟩
              · intro hp; dsimp at hp; simp [newOwner, ← hfam, hp]
              · intro hnp; dsimp at hnp; simp [newOwner, ← hfam, hnp]
            | inr hin =>
              have hneL : l ≠ loc := fun h => hnotIn (h ▸ hin)
              obtain ⟨c, hc, h1, h2, h3, h4⟩ := hq l hin
              exact ⟨c, by simp [hneL, hc], h1, h2, h3, h4⟩
          · simp [hcc] at hct'
            obtain ⟨hc1, hq⟩ := hwf.contSound cid' ct' hct'
            refine ⟨hc1, fun l hmem => ?_⟩
            have hneL : l ≠ loc := fun h => unique_not_in_container hwf hcell hown hct' (h ▸ hmem)
            obtain ⟨c, hc, h1, h2, h3, h4⟩ := hq l hmem
            exact ⟨c, by simp [hneL, hc], h1, h2, h3, h4⟩
        heapHeaderWF := fun l c hc => by
          by_cases hll : l = loc
          · subst l; simp at hc; subst hc
            have hh := hwf.heapHeaderWF loc cell hcell; rw [hpend] at hh ⊢; exact hh
          · simp [hll] at hc
            have hh := hwf.heapHeaderWF l c hc
            cases hp : c.pending with
            | none => rw [hp] at hh; exact hh
            | some p =>
              rw [hp] at hh
              obtain ⟨h1, h2, t', x', c', rest', hg', hcode', henv', hcw'⟩ := hh
              have hneG : p.1 ≠ g := by
                intro heqg; subst heqg
                rw [hg] at hg'; injection hg' with hteq; subst hteq
                rw [hcode] at hcode'; cases hcode'
              exact ⟨h1, h2, t', x', c', rest', by simp [hneG, hg'], hcode', henv', hcw'⟩
        readLatchWF := fun g' t' x' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_readW1 hnc hcode')
          · simp [heq] at hg'
            obtain ⟨l', c', cell', w0, h1, h2, h3, h4, h5⟩ := hwf.readLatchWF g' t' x' rest' hg' hcode'
            have hneL : l' ≠ loc := fun h => no_other_goroutine_binds_unique hwf hcell hown hg' heq (h ▸ h1)
            exact ⟨l', c', cell', w0, h1, h2, by simp [hneL, h3], h4, h5⟩
        tailNoCont := fun g' t' i' r' hg' hc' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; simp at hc'; rw [hc'] at hnc; exact noCont_tail hnc
          · simp [heq] at hg'; exact hwf.tailNoCont g' t' i' r' hg' hc'
        writePendingWF := fun g' t' x' v' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_writeW1 hnc hcode')
          · simp [heq] at hg'
            obtain ⟨l', c', cell', h1, h2, h3⟩ := hwf.writePendingWF g' t' x' v' rest' hg' hcode'
            have hneL : l' ≠ loc := fun h => no_other_goroutine_binds_unique hwf hcell hown hg' heq (h ▸ h1)
            exact ⟨l', c', cell', h1, by simp [hneL, h2], h3⟩
        codeTyped := fun g' t' hg' => by
          rw [hctEq]
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            refine ⟨B, ?_, ?_⟩
            · intro b hb
              obtain ⟨e, heB, hbv, heov⟩ := hbt b hb
              have hne : e.ovar ≠ x := hnb e heB
              exact ⟨e, heB, hbv, by simp [hne, heov]⟩
            · have htyEq : goroutineTyEnv { cfg with
                  heap := fnUpdate cfg.heap loc (some { cell with owner := newOwner })
                  containers := fnUpdate cfg.containers cid (some { ct with contents := loc :: ct.contents })
                  goroutines := fnUpdate cfg.goroutines g (some { t with code := rest, env := fnUpdate t.env x none }) }
                  { t with code := rest, env := fnUpdate t.env x none } =
                  fnUpdate (goroutineTyEnv cfg t) x none := by
                funext v; by_cases hvx : v = x
                · subst hvx; simp [goroutineTyEnv]
                · simp only [goroutineTyEnv, fnUpdate_ne _ _ _ _ hvx]
                  cases hv : t.env v with
                  | none => rfl
                  | some p =>
                    obtain ⟨l, c⟩ := p
                    obtain ⟨c', hc', _⟩ := hwf.envSound g t v l c hg hv
                    obtain ⟨c'', hc'', hty⟩ := hheq l c' hc'
                    simp [hc', hc'', hty]
              rw [htyEq]; exact hrest
          · simp [heq] at hg'
            obtain ⟨B', hbt', hct'⟩ := hwf.codeTyped g' t' hg'
            refine ⟨B', hbt', ?_⟩
            rw [goroutineTyEnv_heap_same_ty (cfg' := _) hheq
              (fun y l c hy => let ⟨c', hc', _⟩ := hwf.envSound g' t' y l c hg' hy; ⟨c', hc'⟩)]
            exact hct'
      }

  | @stepContainerPublishImm g t family cid x loc ct rest hg hgid hcode henv hct hfam hnePool =>
    obtain ⟨B, hbt, hcty⟩ := hwf.codeTyped g t hg
    have hnc := hwf.tailNoCont g t _ rest hg hcode
    obtain ⟨cell, hcell, hown⟩ := hwf.envSound g t x loc .imm hg henv
    rw [hcode] at hcty
    cases hcty with
    | containerPublishIso hgx _ _ _ _ =>
      simp [goroutineTyEnv, henv, hcell] at hgx
    | containerPublishImm hgx hck _ _ hrest =>
      have htyCell : cell.ty = ct.elemTy := by
        simp [goroutineTyEnv, henv, hcell] at hgx
        simp [cfgContEnv, hct] at hck
        exact hgx.trans hck.2.symm
      have hpend : cell.pending = none :=
        readable_cell_quiescent hwf hg henv trivial hcell (fun x' v' r' hc => by rw [hcode] at hc; cases hc)
      have hctEq := cfgContEnv_update_same (ct' := { ct with contents := loc :: ct.contents }) hct rfl rfl
      refine {
        heapBound := hwf.heapBound
        gidBound := fun g' t' hg' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.gidBound g t hg
          · simp [heq] at hg'; exact hwf.gidBound g' t' hg'
        envSound := fun g' t' y l c hg' hy => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.envSound g t y l c hg hy
          · simp [heq] at hg'; exact hwf.envSound g' t' y l c hg' hy
        isoUniqueInEnv := fun g' t' x1 y1 l c hg' hx1 hy1 hne => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.isoUniqueInEnv g t x1 y1 l c hg hx1 hy1 hne
          · simp [heq] at hg'; exact hwf.isoUniqueInEnv g' t' x1 y1 l c hg' hx1 hy1 hne
        lockSound := fun g' t' mu hg' hmu => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.lockSound g t mu hg hmu
          · simp [heq] at hg'; exact hwf.lockSound g' t' mu hg' hmu
        chanSound := hwf.chanSound
        contSound := fun cid' ct' hct' => by
          by_cases hcc : cid' = cid
          · subst cid'; simp at hct'; subst hct'
            obtain ⟨_, hq⟩ := hwf.contSound cid ct hct
            refine ⟨fun hp => absurd (hfam.symm.trans hp) hnePool, fun l hmem => ?_⟩
            simp at hmem
            cases hmem with
            | inl heql =>
              subst heql
              exact ⟨cell, hcell, htyCell, hpend,
                fun hp => absurd (hfam.symm.trans hp) hnePool,
                fun _ => hown⟩
            | inr hin => exact hq l hin
          · simp [hcc] at hct'; exact hwf.contSound cid' ct' hct'
        heapHeaderWF := fun l c hc => by
          have hh := hwf.heapHeaderWF l c hc
          cases hp : c.pending with
          | none => rw [hp] at hh; exact hh
          | some p =>
            rw [hp] at hh
            obtain ⟨h1, h2, t', x', c', rest', hg', hcode', henv', hcw'⟩ := hh
            have hneG : p.1 ≠ g := by
              intro heqg; subst heqg
              rw [hg] at hg'; injection hg' with hteq; subst hteq
              rw [hcode] at hcode'; cases hcode'
            exact ⟨h1, h2, t', x', c', rest', by simp [hneG, hg'], hcode', henv', hcw'⟩
        readLatchWF := fun g' t' x' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_readW1 hnc hcode')
          · simp [heq] at hg'; exact hwf.readLatchWF g' t' x' rest' hg' hcode'
        tailNoCont := fun g' t' i' r' hg' hc' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; simp at hc'; rw [hc'] at hnc; exact noCont_tail hnc
          · simp [heq] at hg'; exact hwf.tailNoCont g' t' i' r' hg' hc'
        writePendingWF := fun g' t' x' v' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_writeW1 hnc hcode')
          · simp [heq] at hg'; exact hwf.writePendingWF g' t' x' v' rest' hg' hcode'
        codeTyped := fun g' t' hg' => by
          have hctEq2 : cfgContEnv { cfg with
              containers := fnUpdate cfg.containers cid (some { ct with contents := loc :: ct.contents })
              goroutines := fnUpdate cfg.goroutines g (some { t with code := rest }) } = cfgContEnv cfg := hctEq
          rw [hctEq2]
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact ⟨B, hbt, hrest⟩
          · simp [heq] at hg'; exact hwf.codeTyped g' t' hg'
      }

  | @stepContainerLoad g t family dst cid loc ct crest rest hg hgid hcode hct hfam hnePool hcons =>
    obtain ⟨B, hbt, hcty⟩ := hwf.codeTyped g t hg
    have hnc := hwf.tailNoCont g t _ rest hg hcode
    rw [hcode] at hcty
    cases hcty with
    | containerLoad hdstNone hck _ hrest =>
      have hdstEnv : t.env dst = none := env_none_of_tyEnv_none hwf hg hdstNone
      have hmemLoc : loc ∈ ct.contents := by rw [hcons]; simp
      obtain ⟨cell, hcell, htyCell, _, _, hshared⟩ := (hwf.contSound cid ct hct).2 loc hmemLoc
      have hownImm : cell.owner = .sharedImm := hshared (by rw [hfam]; exact hnePool)
      simp [cfgContEnv, hct] at hck
      obtain ⟨_, htyEq⟩ := hck
      subst htyEq
      refine {
        heapBound := hwf.heapBound
        gidBound := fun g' t' hg' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.gidBound g t hg
          · simp [heq] at hg'; exact hwf.gidBound g' t' hg'
        envSound := fun g' t' y l c hg' hy => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            by_cases hyd : y = dst
            · subst hyd; simp at hy; obtain ⟨rfl, rfl⟩ := hy
              exact ⟨cell, hcell, hownImm⟩
            · simp [hyd] at hy; exact hwf.envSound g t y l c hg hy
          · simp [heq] at hg'; exact hwf.envSound g' t' y l c hg' hy
        isoUniqueInEnv := fun g' t' x1 y1 l c hg' hx1 hy1 hne => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            by_cases hx1d : x1 = dst
            · subst hx1d; simp [HookContainerLoadCap] at hx1
            · simp [hx1d] at hx1
              by_cases hy1d : y1 = dst
              · subst y1; simp at hy1; obtain ⟨rfl, rfl⟩ := hy1
                obtain ⟨c1, hc1', hm1⟩ := hwf.envSound g t x1 loc .iso hg hx1
                rw [hcell] at hc1'; injection hc1' with hceq; subst hceq
                simp [CapMatchesOwner, hownImm] at hm1
              · simp [hy1d] at hy1
                exact hwf.isoUniqueInEnv g t x1 y1 l c hg hx1 hy1 hne
          · simp [heq] at hg'; exact hwf.isoUniqueInEnv g' t' x1 y1 l c hg' hx1 hy1 hne
        lockSound := fun g' t' mu hg' hmu => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.lockSound g t mu hg hmu
          · simp [heq] at hg'; exact hwf.lockSound g' t' mu hg' hmu
        chanSound := hwf.chanSound
        contSound := hwf.contSound
        heapHeaderWF := fun l c hc => by
          have hh := hwf.heapHeaderWF l c hc
          cases hp : c.pending with
          | none => rw [hp] at hh; exact hh
          | some p =>
            rw [hp] at hh
            obtain ⟨h1, h2, t', x', c', rest', hg', hcode', henv', hcw'⟩ := hh
            have hneG : p.1 ≠ g := by
              intro heqg; subst heqg
              rw [hg] at hg'; injection hg' with hteq; subst hteq
              rw [hcode] at hcode'; cases hcode'
            exact ⟨h1, h2, t', x', c', rest', by simp [hneG, hg'], hcode', henv', hcw'⟩
        readLatchWF := fun g' t' x' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_readW1 hnc hcode')
          · simp [heq] at hg'; exact hwf.readLatchWF g' t' x' rest' hg' hcode'
        tailNoCont := fun g' t' i' r' hg' hc' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; simp at hc'; rw [hc'] at hnc; exact noCont_tail hnc
          · simp [heq] at hg'; exact hwf.tailNoCont g' t' i' r' hg' hc'
        writePendingWF := fun g' t' x' v' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_writeW1 hnc hcode')
          · simp [heq] at hg'; exact hwf.writePendingWF g' t' x' v' rest' hg' hcode'
        codeTyped := fun g' t' hg' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            refine ⟨B, ?_, ?_⟩
            · intro b hb
              obtain ⟨e, heB, hbv, heov⟩ := hbt b hb
              have hne : e.ovar ≠ dst := fun h => by rw [h, hdstEnv] at heov; cases heov
              exact ⟨e, heB, hbv, by simp [hne, heov]⟩
            · have htyEq2 : goroutineTyEnv cfg
                  { t with code := rest, env := fnUpdate t.env dst (some (loc, HookContainerLoadCap family ct.elemTy)) } =
                  fnUpdate (goroutineTyEnv cfg t) dst (some (HookContainerLoadCap family ct.elemTy, ct.elemTy)) := by
                funext v; by_cases hvd : v = dst
                · subst hvd; simp [goroutineTyEnv, hcell, htyCell]
                · simp [goroutineTyEnv, hvd]
              change CodeTyped _ _ (goroutineTyEnv cfg _) _ _ _; rw [htyEq2]; exact hrest
          · simp [heq] at hg'; exact hwf.codeTyped g' t' hg'
      }

  | @stepContainerPoolGet g t dst cid loc cell ct crest rest hg hgid hcode hct hfam hcons hcell =>
    obtain ⟨B, hbt, hcty⟩ := hwf.codeTyped g t hg
    have hnc := hwf.tailNoCont g t _ rest hg hcode
    rw [hcode] at hcty
    cases hcty with
    | containerPoolGet hdstNone hck hrest =>
      have hdstEnv : t.env dst = none := env_none_of_tyEnv_none hwf hg hdstNone
      obtain ⟨hc1, hqs⟩ := hwf.contSound cid ct hct
      have hnd := hc1 hfam
      rw [hcons] at hnd
      have hnotInRest : loc ∉ crest := (List.nodup_cons.mp hnd).1
      have hrestNd : crest.Nodup := (List.nodup_cons.mp hnd).2
      have hmemLoc : loc ∈ ct.contents := by rw [hcons]; simp
      obtain ⟨c2, hc2, htyCell, hpend, hpool, _⟩ := hqs loc hmemLoc
      rw [hcell] at hc2; injection hc2 with hceq; subst hceq
      have hown : cell.owner = .inPool cid := hpool hfam
      simp [cfgContEnv, hct, hfam] at hck
      subst hck
      have hheq : ∀ l c, cfg.heap l = some c →
          ∃ c', fnUpdate cfg.heap loc (some { cell with owner := .uniqueOwner g }) l = some c' ∧ c'.ty = c.ty := by
        intro l c hc
        by_cases hll : l = loc
        · subst l; rw [hcell] at hc; injection hc with hceq2; subst hceq2; exact ⟨{ cell with owner := .uniqueOwner g }, by simp, rfl⟩
        · exact ⟨c, by simp [hll, hc], rfl⟩
      have hctEq : cfgContEnv { cfg with
          heap := fnUpdate cfg.heap loc (some { cell with owner := .uniqueOwner g })
          containers := fnUpdate cfg.containers cid (some { ct with contents := crest })
          goroutines := fnUpdate cfg.goroutines g
            (some { t with code := rest, env := fnUpdate t.env dst (some (loc, HookPoolGetCap ct.elemTy)) }) } =
          cfgContEnv cfg := by
        funext c; by_cases h : c = cid
        · subst h; simp [cfgContEnv, hct]
        · simp [cfgContEnv, h]
      refine {
        heapBound := fun l c hc => by
          by_cases hll : l = loc
          · subst l; exact hwf.heapBound loc cell hcell
          · simp [hll] at hc; exact hwf.heapBound l c hc
        gidBound := fun g' t' hg' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.gidBound g t hg
          · simp [heq] at hg'; exact hwf.gidBound g' t' hg'
        envSound := fun g' t' y l c hg' hy => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            by_cases hyd : y = dst
            · subst y; simp at hy; obtain ⟨rfl, rfl⟩ := hy
              exact ⟨{ cell with owner := .uniqueOwner g }, by simp, rfl⟩
            · simp [hyd] at hy
              have hneL : l ≠ loc := fun h => no_goroutine_binds_inPool hwf hcell hown hg (h ▸ hy)
              obtain ⟨c', hc', hm'⟩ := hwf.envSound g t y l c hg hy
              exact ⟨c', by simp [hneL, hc'], hm'⟩
          · simp [heq] at hg'
            have hneL : l ≠ loc := fun h => no_goroutine_binds_inPool hwf hcell hown hg' (h ▸ hy)
            obtain ⟨c', hc', hm'⟩ := hwf.envSound g' t' y l c hg' hy
            exact ⟨c', by simp [hneL, hc'], hm'⟩
        isoUniqueInEnv := fun g' t' x1 y1 l c hg' hx1 hy1 hne => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            by_cases hx1d : x1 = dst
            · subst hx1d; simp at hx1; obtain ⟨rfl, _⟩ := hx1
              simp [hne] at hy1
              exact False.elim (no_goroutine_binds_inPool hwf hcell hown hg hy1)
            · simp [hx1d] at hx1
              by_cases hy1d : y1 = dst
              · subst hy1d; simp at hy1; obtain ⟨rfl, _⟩ := hy1
                exact False.elim (no_goroutine_binds_inPool hwf hcell hown hg hx1)
              · simp [hy1d] at hy1
                exact hwf.isoUniqueInEnv g t x1 y1 l c hg hx1 hy1 hne
          · simp [heq] at hg'; exact hwf.isoUniqueInEnv g' t' x1 y1 l c hg' hx1 hy1 hne
        lockSound := fun g' t' mu hg' hmu => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact hwf.lockSound g t mu hg hmu
          · simp [heq] at hg'; exact hwf.lockSound g' t' mu hg' hmu
        chanSound := fun ch cs hcs => by
          obtain ⟨hc0, hc1', hq'⟩ := hwf.chanSound ch cs hcs
          refine ⟨hc0, hc1', fun l hmem => ?_⟩
          have hneL : l ≠ loc := fun h => inPool_not_in_channel hwf hcell hown hcs (h ▸ hmem)
          obtain ⟨c, hc, h1, h2, h3, h4⟩ := hq' l hmem
          exact ⟨c, by simp [hneL, hc], h1, h2, h3, h4⟩
        contSound := fun cid' ct' hct' => by
          by_cases hcc : cid' = cid
          · subst cid'; simp at hct'; subst hct'
            refine ⟨fun _ => hrestNd, fun l hmem => ?_⟩
            have hneL : l ≠ loc := fun h => hnotInRest (h ▸ hmem)
            have hmem' : l ∈ ct.contents := by rw [hcons]; simp [hmem]
            obtain ⟨c, hc, h1, h2, h3, h4⟩ := hqs l hmem'
            exact ⟨c, by simp [hneL, hc], h1, h2, h3, h4⟩
          · simp [hcc] at hct'
            obtain ⟨hc1', hq'⟩ := hwf.contSound cid' ct' hct'
            refine ⟨hc1', fun l hmem => ?_⟩
            have hneL : l ≠ loc := fun h => inPool_not_in_other_container hwf hcell hown hct' hcc (h ▸ hmem)
            obtain ⟨c, hc, h1, h2, h3, h4⟩ := hq' l hmem
            exact ⟨c, by simp [hneL, hc], h1, h2, h3, h4⟩
        heapHeaderWF := fun l c hc => by
          by_cases hll : l = loc
          · subst l; simp at hc; subst hc
            have hh := hwf.heapHeaderWF loc cell hcell; rw [hpend] at hh ⊢; exact hh
          · simp [hll] at hc
            have hh := hwf.heapHeaderWF l c hc
            cases hp : c.pending with
            | none => rw [hp] at hh; exact hh
            | some p =>
              rw [hp] at hh
              obtain ⟨h1, h2, t', x', c', rest', hg', hcode', henv', hcw'⟩ := hh
              have hneG : p.1 ≠ g := by
                intro heqg; subst heqg
                rw [hg] at hg'; injection hg' with hteq; subst hteq
                rw [hcode] at hcode'; cases hcode'
              exact ⟨h1, h2, t', x', c', rest', by simp [hneG, hg'], hcode', henv', hcw'⟩
        readLatchWF := fun g' t' x' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_readW1 hnc hcode')
          · simp [heq] at hg'
            obtain ⟨l', c', cell', w0, h1, h2, h3, h4, h5⟩ := hwf.readLatchWF g' t' x' rest' hg' hcode'
            have hneL : l' ≠ loc := fun h => no_goroutine_binds_inPool hwf hcell hown hg' (h ▸ h1)
            exact ⟨l', c', cell', w0, h1, h2, by simp [hneL, h3], h4, h5⟩
        tailNoCont := fun g' t' i' r' hg' hc' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; simp at hc'; rw [hc'] at hnc; exact noCont_tail hnc
          · simp [heq] at hg'; exact hwf.tailNoCont g' t' i' r' hg' hc'
        writePendingWF := fun g' t' x' v' rest' hg' hcode' => by
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'; exact False.elim (noCont_not_writeW1 hnc hcode')
          · simp [heq] at hg'
            obtain ⟨l', c', cell', h1, h2, h3⟩ := hwf.writePendingWF g' t' x' v' rest' hg' hcode'
            have hneL : l' ≠ loc := fun h => no_goroutine_binds_inPool hwf hcell hown hg' (h ▸ h1)
            exact ⟨l', c', cell', h1, by simp [hneL, h2], h3⟩
        codeTyped := fun g' t' hg' => by
          rw [hctEq]
          by_cases heq : g' = g
          · subst g'; simp at hg'; subst hg'
            refine ⟨B, ?_, ?_⟩
            · intro b hb
              obtain ⟨e, heB, hbv, heov⟩ := hbt b hb
              have hne : e.ovar ≠ dst := fun h => by rw [h, hdstEnv] at heov; cases heov
              exact ⟨e, heB, hbv, by simp [hne, heov]⟩
            · have htyEq2 : goroutineTyEnv { cfg with
                  heap := fnUpdate cfg.heap loc (some { cell with owner := .uniqueOwner g })
                  containers := fnUpdate cfg.containers cid (some { ct with contents := crest })
                  goroutines := fnUpdate cfg.goroutines g
                    (some { t with code := rest, env := fnUpdate t.env dst (some (loc, HookPoolGetCap ct.elemTy)) }) }
                  { t with code := rest, env := fnUpdate t.env dst (some (loc, HookPoolGetCap ct.elemTy)) } =
                  fnUpdate (goroutineTyEnv cfg t) dst (some (HookPoolGetCap ct.elemTy, ct.elemTy)) := by
                funext v; by_cases hvd : v = dst
                · subst hvd; simp [goroutineTyEnv, htyCell]
                · simp only [goroutineTyEnv, fnUpdate_ne _ _ _ _ hvd]
                  cases hv : t.env v with
                  | none => rfl
                  | some p =>
                    obtain ⟨l, c⟩ := p
                    obtain ⟨c', hc', _⟩ := hwf.envSound g t v l c hg hv
                    obtain ⟨c'', hc'', hty⟩ := hheq l c' hc'
                    simp [hc', hc'', hty]
              rw [htyEq2]; exact hrest
          · simp [heq] at hg'
            obtain ⟨B', hbt', hct'⟩ := hwf.codeTyped g' t' hg'
            refine ⟨B', hbt', ?_⟩
            rw [goroutineTyEnv_heap_same_ty (cfg' := _) hheq
              (fun y l c hy => let ⟨c', hc', _⟩ := hwf.envSound g' t' y l c hg' hy; ⟨c', hc'⟩)]
            exact hct'
      }

/-! ### Multi-step Preservation and End-to-End Soundness -/

/-- Multi-step preservation: any configuration reachable from a well-formed initial
    configuration remains well-formed. -/
theorem preservation_star {cfg0 cfg : Config}
    (hwf : WFConfig cfg0) (hsteps : StepStar cfg0 cfg) :
    WFConfig cfg := by
  induction hsteps with
  | refl _ => exact hwf
  | step hstep _ ih => exact ih (preservation hwf hstep)

/-- End-to-end Soundness (Type Safety + Data-Race-Freedom + Multi-Word Header Safety):
    every configuration reachable from a well-formed initial program is data-race-free
    and preserves 2-word slice and interface header invariants. -/
theorem soundness_drf {cfg0 cfg : Config}
    (hwf0 : WFConfig cfg0) (hsteps : StepStar cfg0 cfg) :
    ¬ DataRace cfg ∧ HeaderSafe cfg :=
  let hwf := preservation_star hwf0 hsteps
  ⟨data_race_freedom hwf, header_safety hwf⟩

/-! ### Non-vacuity and Active Contract Sanity Theorems -/

theorem active_contracts_count : activeContracts.length = 17 := rfl

theorem rs_torn_slice_load_forbids_write :
    HookAtomicLoadCap (.structMut [.slice2Word]) ≠ .mub := by
  decide

theorem rs_w_mapwrites_store_rejected :
    HookAtomicStoreOK .iso .rawMap = false := rfl

theorem cow_immutable_router_publication_accepted :
    HookAtomicStoreOK .iso (.structImm [.scalar]) = true ∧
    HookAtomicLoadCap (.structImm [.scalar]) = .imm := ⟨rfl, rfl⟩

theorem all_five_container_families_covered :
    (activeContracts.any (fun c => c.family == .atomicPointer)) = true ∧
    (activeContracts.any (fun c => c.family == .atomicValue)) = true ∧
    (activeContracts.any (fun c => c.family == .syncMap)) = true ∧
    (activeContracts.any (fun c => c.family == .syncPool)) = true ∧
    (activeContracts.any (fun c => c.family == .contextWithValue)) = true :=
  ⟨rfl, rfl, rfl, rfl, rfl⟩

theorem pool_get_yields_iso : HookPoolGetCap .scalar = .iso := rfl

/-- Non-vacuity witness: a concrete initial configuration with one goroutine
    allocating and writing a 2-word slice header satisfies `WFConfig`. -/
def sampleInitConfig : Config where
  nextLoc := 0
  nextGid := 1
  heap := fun _ => none
  goroutines := fnUpdate (fun _ => none) 0 (some {
    gid := 0
    code := [
      .alloc 0 .slice2Word .iso { w0 := 4096, w1 := 4096 },
      .writeHeader 0 { w0 := 1024, w1 := 512 },
      .readHeader 0
    ]
    env := fun _ => none
    locks := []
    borrows := []
    latched := none
  })
  channels := fun _ => none
  containers := fun _ => none
  mutexes := fun _ => none

theorem sampleInitConfig_wf : WFConfig sampleInitConfig := by
  refine {
    heapBound := fun _ _ h => by simp [sampleInitConfig] at h
    gidBound := fun g t hg => by
      by_cases h0 : g = 0
      · subst h0; simp [sampleInitConfig] at hg; subst hg; exact ⟨Nat.zero_lt_one, rfl⟩
      · simp [sampleInitConfig, h0] at hg
    envSound := fun g t x _ _ hg hx => by
      by_cases h0 : g = 0
      · subst h0; simp [sampleInitConfig] at hg; subst hg; simp at hx
      · simp [sampleInitConfig, h0] at hg
    isoUniqueInEnv := fun g t x _ _ _ hg hx _ _ => by
      by_cases h0 : g = 0
      · subst h0; simp [sampleInitConfig] at hg; subst hg; simp at hx
      · simp [sampleInitConfig, h0] at hg
    lockSound := fun g t mu hg hmu => by
      by_cases h0 : g = 0
      · subst h0; simp [sampleInitConfig] at hg; subst hg; simp at hmu
      · simp [sampleInitConfig, h0] at hg
    chanSound := fun _ _ h => by simp [sampleInitConfig] at h
    contSound := fun _ _ h => by simp [sampleInitConfig] at h
    heapHeaderWF := fun _ _ h => by simp [sampleInitConfig] at h
    readLatchWF := fun g t _ _ hg hc => by
      by_cases h0 : g = 0
      · subst h0; simp [sampleInitConfig] at hg; subst hg; simp at hc
      · simp [sampleInitConfig, h0] at hg
    tailNoCont := fun g t _ _ hg hc => by
      by_cases h0 : g = 0
      · subst h0; simp [sampleInitConfig] at hg; subst hg
        simp at hc; obtain ⟨_, rfl⟩ := hc
        intro i hi; simp at hi; rcases hi with rfl | rfl <;> rfl
      · simp [sampleInitConfig, h0] at hg
    writePendingWF := fun g t _ _ _ hg hc => by
      by_cases h0 : g = 0
      · subst h0; simp [sampleInitConfig] at hg; subst hg; simp at hc
      · simp [sampleInitConfig, h0] at hg
    codeTyped := fun g t hg => by
      by_cases h0 : g = 0
      · subst h0; simp [sampleInitConfig] at hg; subst hg
        refine ⟨[], fun _ h => by simp at h, ?_⟩
        apply CodeTyped.alloc
        · simp [goroutineTyEnv]
        · exact Nat.le_refl 4096
        · exact Or.inl rfl
        · apply CodeTyped.writeHeader (cap := .iso) (ty := .slice2Word)
          · simp
          · trivial
          · intro _ h; cases h
          · exact show 512 ≤ 1024 by decide
          · apply CodeTyped.readHeader (cap := .iso) (ty := .slice2Word)
            · simp
            · trivial
            · exact CodeTyped.nil
      · simp [sampleInitConfig, h0] at hg
  }

end FeatherweightGoSree
