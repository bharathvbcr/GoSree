# Erased Generic Alias Bridge for `cmd/compile`

## Overview

Generic type aliases in [`cap/cap.go`](../cap/cap.go) (`cap.Ref[T] = *T`, `cap.Mut[T] = *T`, `cap.Imm[T] = *T`, `cap.Iso[T] = *T`) preserve exact Go type identity (`*T`), incur 0 allocs/op, and compile to 100% identical `.text` machine instructions after source-level erasure (`cmd/gosree-erase`).

Because standard `cmd/compile` erases `*types.Alias` metadata when lowering from `go/types` (`types2`) into `cmd/compile/internal/noder`, downstream `escape` and `ssa` passes lose the capability contracts written in function signatures.

`internal/compilebridge` implements an end-to-end prototype of the compiler bridge (see the formal Go proposal in [`docs/PROPOSAL_CAP_EXPORT_BRIDGE.md`](PROPOSAL_CAP_EXPORT_BRIDGE.md)):

```
go/types (*types.Alias preserved, gated by GOEXPERIMENT=capbridge)
  -> noder (IRParam capability flags, Verified=false)
    -> verify (fail-closed function-body contract check, incl. imported summaries)
      -> export data (versioned binary serialization of Verified summaries only)
        -> escape (FlagNoEscape -> intra- & cross-package stack retention)
        -> ssa    (FlagReadOnly -> redundant load elimination & loop hoisting)
```

## Stages and Upstream `cmd/compile` Mapping

| Prototype File | Stage | Upstream `cmd/compile` Touchpoint | Responsibility |
|---|---|---|---|
| `internal/compilebridge/types_alias.go` | `go/types` | `cmd/compile/internal/types2` | Preserve `*types.Alias` origin (`Pkg().Path()`, `Name()`) for recognized standard capability packages while maintaining `types.Identical(alias, *T) == true`. |
| `internal/compilebridge/noder.go` | `noder` | `cmd/compile/internal/noder` + `ir.Name` | Propagate `CapFlags` (`FlagReadOnly`, `FlagNoEscape`, `FlagExclusive`, `FlagDeepImm`) onto IR parameter nodes with `Verified: false` initially. |
| `internal/compilebridge/verify.go` | `verify` | Pre-escape IR verification pass (`gc/main.go`) | Enforce function-body contracts (`Ref` read-only + non-escaping, `Imm` deeply read-only, `Mut` non-escaping) including intra-procedural derived aliases (`q := &p.X`), bodyless/assembly fail-closed handling, and cross-package callee checks. Any violation emits a compile-time error and keeps `Verified = false`. |
| `internal/compilebridge/exportdata.go` | `export data` | `internal/pkgbits` + `noder/writer.go` & `reader.go` | Deterministically serialize **only** `Verified` capability summaries for cross-package callers without source erasure; fail closed on unknown versions, invalid flags, or malformed payloads. |
| `internal/compilebridge/escape_ssa.go` | `escape` & `ssa` | `cmd/compile/internal/escape` & `cmd/compile/internal/ssa` | Consume `Verified && FlagNoEscape` (local and imported via export data) to retain caller stack allocations, and `Verified && FlagReadOnly` to eliminate redundant loads and hoist loop-invariant loads. |

## Soundness Guardrails

1. **Exact Go type identity**: `cap.Ref[T]`, `cap.Mut[T]`, `cap.Imm[T]`, `cap.Iso[T]`, and `*T` remain identical types for callers, interfaces, and `reflect.TypeOf`. No new language syntax is introduced.
2. **Third-party / unverified alias isolation**: Only aliases originating from explicitly recognized capability packages (`github.com/bharathvbcr/gosree/cap` by default) carry capability flags. User-defined or third-party aliases (`type MyRef[T any] = *T`) are treated as plain `*T` (`CapNone`) and never trigger compiler optimizations.
3. **Fail-closed verification**: `escape` and `ssa` only consume capability bits when `IRParam.Verified == true`. Violating a `Ref[T]`, `Imm[T]`, or `Mut[T]` contract emits a compile-time error and disables all capability-based optimizations for that parameter.
4. **Source-level erasure parity**: Projects can strip `cap` markers with `cmd/gosree-erase` to compile identically on older Go toolchains. `cmd/gosree-erase/verify_equiv.go` enforces strict `.text` instruction and relocation parity (normalizing shifted x86-64 hex branch/call targets to PC-relative offsets and `..stmp` symbol counters), while whole-binary `__gopclntab` differences remain documented non-semantic inlining metadata (`ER-23`).
