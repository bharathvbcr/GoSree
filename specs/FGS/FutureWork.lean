/-
  FeatherweightGoSree/FutureWork.lean
  UNIMPLEMENTED FUTURE WORK — NOT PART OF THE ACTIVE VERIFIED CONTRACT SET.

  This module isolates speculative hook predicates for `error` interface boxing
  and `context.CancelFunc` closure capture checking. The production GoSree
  analyzers (`passes/ownership`, `passes/borrow`) do NOT currently enforce these
  hooks, so this module is intentionally NOT imported by `FeatherweightGoSree.lean`
  and is excluded from code generation (`ExportContracts.lean`).
-/

import FGS.Syntax

namespace FeatherweightGoSree.FutureWork

/-- UNIMPLEMENTED: Proposed hook for boxing a concrete value `(c, t)` into `error`.
    Requires `c == .imm` and `DeeplyShareablePointee t`. -/
def HookBoxErrorOK (valCap : Cap) (concreteTy : Ty) : Bool :=
  valCap == .imm && DeeplyShareablePointee concreteTy

/-- UNIMPLEMENTED: Proposed hook for constructing a `context.CancelFunc` closure
    over captured variables `capturedCaps`. -/
def HookCancelFuncCapturesOK (capturedCaps : List Cap) : Bool :=
  capturedCaps.all (fun c =>
    c == .imm || match c with | .mutexGuarded _ => true | _ => false)

theorem unimplemented_box_error_rejects_mub :
    HookBoxErrorOK .mub (.structMut [.scalar]) = false := rfl

theorem unimplemented_cancelfunc_rejects_mub :
    HookCancelFuncCapturesOK [.mub] = false := rfl

end FeatherweightGoSree.FutureWork
