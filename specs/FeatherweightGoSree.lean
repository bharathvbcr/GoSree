/-
  FeatherweightGoSree.lean
  Mechanized Lean 4 Core Calculus & Soundness Proof for GoSree

  Machine-checked with `leanprover/lean4:v4.16.0` (`lake build -- -DwarningAsError=true`),
  replayed from `.olean` by `lean4checker --fresh FeatherweightGoSree`, and audited
  in CI for zero non-standard axioms, zero `sorry` terms, and zero opaque constants.

  Module structure:
  - `FGS.Syntax`    : Capabilities (`iso`, `mub`, `rob`, `imm`, `mutexGuarded`),
                      types, all 5 active stdlib container families (17 contracts),
                      and exported conformance fixtures.
  - `FGS.Semantics` : Small-step concurrent operational semantics with heap
                      locations, goroutines, channels, mutex locksets, concurrent
                      containers, and 2-word header accesses.
  - `FGS.Typing`    : Static capability, lockset, borrow, and container typing
                      judgments plus the `WFConfig` invariant.
  - `FGS.Soundness` : Machine-checked `progress`, `preservation`,
                      `preservation_star`, `data_race_freedom`, `header_safety`,
                      and `soundness_drf` theorems.

  Unimplemented speculative hooks (`error` boxing, `context.CancelFunc`) are isolated
  in `FGS/FutureWork.lean` and are NOT imported here.
-/

import FGS.Syntax
import FGS.Semantics
import FGS.Typing
import FGS.Soundness
