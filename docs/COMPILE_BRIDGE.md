# Erased Generic Alias & Verified Directive Bridge for `cmd/compile`

> **Formal Go Proposal**: See [`docs/PROPOSAL_VERIFIED_DIRECTIVES.md`](PROPOSAL_VERIFIED_DIRECTIVES.md) for the complete upstream Go proposal specifying compiler-verified `//go:noescape`, `//go:readonly`, `internal/abi` markers, compact export-data encoding, backend consumption, and 8-package standard library oracle benchmarks.

## Overview

Generic type aliases in [`cap/cap.go`](../cap/cap.go) (`cap.Ref[T] = *T`, `cap.Mut[T] = *T`, `cap.Imm[T] = *T`, `cap.Iso[T] = *T`), `internal/abi` markers (`internal/abi.ReadOnly[T] = *T`, `internal/abi.NoEscape[T] = *T`), and pure-Go compiler directives (`//go:noescape`, `//go:readonly`) preserve exact Go type identity (`*T`), incur 0 allocs/op, and require zero Go language syntax changes.

Because standard `cmd/compile` erases `*types.Alias` metadata when lowering from `go/types` (`types2`) into `cmd/compile/internal/noder` and restricts `//go:noescape` to bodyless assembly stubs, downstream `escape`, `ssa`, and `-race` passes lose the verified contracts written on pure-Go functions.

`internal/compilebridge` implements an end-to-end prototype of the compiler bridge (see the formal Go proposals in [`docs/PROPOSAL_VERIFIED_DIRECTIVES.md`](PROPOSAL_VERIFIED_DIRECTIVES.md) and [`docs/PROPOSAL_CAP_EXPORT_BRIDGE.md`](PROPOSAL_CAP_EXPORT_BRIDGE.md)):

```
go/types (*types.Alias preserved for cap.* and internal/abi.*, gated by GOEXPERIMENT=capbridge)
  -> noder (IRParam capability & //go:noescape / //go:readonly flags, Verified=false)
    -> verify (fail-closed pure-Go body check, incl. imported summaries; preserves legacy assembly //go:noescape stubs)
      -> export data (versioned binary serialization of Verified summaries only: GCAP & compact 2-bit/param GSVD)
        -> escape    (FlagNoEscape -> intra- & cross-package stack retention)
        -> ssa/cse   (FlagReadOnly -> dominated same-epoch load elimination & pre-loop-safe hoisting)
        -> ssa/prove (FlagReadOnly -> dominated invariant bounds-check & nil-check elimination)
        -> -race     (FlagReadOnly -> dominated same-epoch redundant read-check elision)
```

## Stages and Upstream `cmd/compile` Mapping

| Prototype File | Stage | Upstream `cmd/compile` Touchpoint | Responsibility |
|---|---|---|---|
| `internal/compilebridge/types_alias.go` | `go/types` | `cmd/compile/internal/types2` | Preserve `*types.Alias` origin (`Pkg().Path()`, `Name()`) for recognized packages (`cap`, `internal/abi`, gated by `GOEXPERIMENT=capbridge`) while maintaining `types.Identical(alias, *T) == true`. |
| `internal/compilebridge/directives.go` | `directives` | `cmd/compile/internal/noder` pragmas | Parse and validate `//go:noescape` and `//go:readonly [params...]` on pure-Go functions; preserve legacy `//go:noescape` on bodyless assembly stubs and reject `//go:readonly` on stubs. |
| `internal/compilebridge/noder.go` | `noder` | `cmd/compile/internal/noder` + `ir.Name` | Propagate `CapFlags` (`FlagReadOnly`, `FlagNoEscape`, `FlagExclusive`, `FlagDeepImm`) onto IR parameter & receiver nodes with `Verified: false` initially; record loads, prove checks, race ops, and call sites. |
| `internal/compilebridge/verify.go` | `verify` | `cmd/compile/internal/escape` (pre-opt) | Enforce pure-Go function-body contracts (pointers, slices, maps, builtins, multi-hop derived aliases, cross-package verified exports, fail-closed bodyless/opaque interface/dynamic call handling). Any violation emits a compile-time error and keeps `Verified = false`. |
| `internal/compilebridge/exportdata.go` | `export data` | `internal/pkgbits` + `noder/writer.go` & `reader.go` | Deterministically serialize **only** `Verified` capability summaries (`GCAP`) for cross-package callers without source erasure; fail closed on unknown versions, invalid flags, or malformed payloads. |
| `internal/compilebridge/export.go` | `export` | `internal/pkgbits` (unified IR) | Serialize verified directive parameter bits (2 bits/param) into compact binary `GSVD` export data for zero-syntax-change cross-package consumption. |
| `internal/compilebridge/escape_ssa.go` | `escape`, `ssa`, `prove`, `-race` | `cmd/compile/internal/{escape,ssa,walk}` | Consume verified bits in `escape` (intra- & cross-package stack retention), `ssa/cse` (redundant load elimination & hoisting), `ssa/prove` (bounds/nil check elimination), and `-race` (write/read check elision). |

## Soundness Guardrails

1. **Exact Go type identity**: `cap.Ref[T]`, `cap.Mut[T]`, `cap.Imm[T]`, `cap.Iso[T]`, and `*T` remain identical types for callers, interfaces, and `reflect.TypeOf`. No new language syntax is introduced.
2. **Third-party / unverified alias isolation**: Only aliases originating from explicitly recognized capability packages (`github.com/bharathvbcr/gosree/cap` by default) carry capability flags. User-defined or third-party aliases (`type MyRef[T any] = *T`) are treated as plain `*T` (`CapNone`) and never trigger compiler optimizations.
3. **Fail-closed verification**: `escape` and `ssa` only consume capability bits when `IRParam.Verified == true`. Violating a `Ref[T]`, `Imm[T]`, or `Mut[T]` contract emits a compile-time error and disables all capability-based optimizations for that parameter.
4. **Source-level erasure parity**: Projects can strip `cap` markers with `cmd/gosree-erase` to compile identically on older Go toolchains. `cmd/gosree-erase/verify_equiv.go` enforces strict `.text` instruction and relocation parity (normalizing shifted x86-64 hex branch/call targets to PC-relative offsets and `..stmp` symbol counters), while whole-binary `__gopclntab` differences remain documented non-semantic inlining metadata (`ER-23`).
