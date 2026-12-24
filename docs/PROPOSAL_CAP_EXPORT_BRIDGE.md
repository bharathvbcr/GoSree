# Proposal: `cmd/compile` Export-Data Bridge for Verified Capability Summaries

- **Status**: Draft Proposal (grounded in `internal/compilebridge` prototype on `go1.27.0`)
- **Related Issues**: `golang/go#20443`, `#22876`, `#27975`, `#31464`, `#32245`, `#37303`, `#45189`
- **Prototype**: [`internal/compilebridge`](../internal/compilebridge/), [`cap/cap.go`](../cap/cap.go), [`docs/COMPILE_BRIDGE.md`](COMPILE_BRIDGE.md)

---

## Abstract

We propose an opt-in, **zero-syntax** compiler metadata bridge in `cmd/compile`—gated behind `GOEXPERIMENT=capbridge`—that preserves recognized generic pointer type-alias origins (`cap.Ref[T]`, `cap.Mut[T]`, `cap.Imm[T]`, `cap.Iso[T]`, all expanding to `*T`) from `cmd/compile/internal/types2` through `cmd/compile/internal/noder`, verifies their function-body contracts in a fail-closed pre-escape IR pass, serializes **verified-only** parameter capability summaries into unified IR export data (`internal/pkgbits`), and allows `cmd/compile/internal/escape` and `cmd/compile/internal/ssa` to consume verified `FlagNoEscape` and `FlagReadOnly` bits across package boundaries.

No new Go keywords, grammar rules, or type-system distinctions are introduced. Every capability alias remains bit-for-bit identical to `*T` (`types.Identical(alias, *T) == true`), preserving caller, interface, and `reflect.TypeOf` compatibility while unlocking cross-package stack retention and redundant load elimination / loop hoisting.

---

## Background

### Why syntax-level proposals have stalled

Over the past decade, at least seven upstream Go language proposals have sought read-only views, immutable pointers, or `const`-like parameter guarantees:

- `golang/go#20443` (immutable types)
- `golang/go#22876` (read-only slices / views)
- `golang/go#27975` (`const` / immutable parameters)
- `golang/go#31464` (immutability qualifiers)
- `golang/go#32245` (read-only pointer/slice views)
- `golang/go#37303` (constness / immutability in the type system)
- `golang/go#45189` (read-only references / views)

Each stalled or was declined for consistent reasons: adding qualifier syntax (`const *T`, `readonly []T`, `&T`) bifurcates Go's type system, breaks interface satisfaction between qualified and unqualified `*T`, creates viral annotation coloring across callers, and complicates the language specification.

### What Go 1.24+ generic type aliases enable

Go 1.24 introduced full support for generic type aliases (`type Ref[T any] = *T`), and `go/types` / `cmd/compile/internal/types2` now preserve `*types2.Alias` nodes with origin tracking (`(*types2.Alias).Origin()` in `cmd/compile/internal/types2/alias.go`). As demonstrated in [`cap/cap.go`](../cap/cap.go):

```go
type Ref[T any] = *T // read-only, non-escaping borrow
type Mut[T any] = *T // exclusive mutable, non-escaping borrow
type Imm[T any] = *T // deeply immutable, shareable read-only pointer
type Iso[T any] = *T // uniquely owned isolated pointer
```

Because these are pure type aliases:
1. `types.Identical(cap.Ref[T], *T)` is `true`.
2. Callers pass plain `*T` with zero conversions and zero wrapper allocations (`0 allocs/op`).
3. Interfaces declared with `*T` and interfaces declared with `cap.Ref[T]` are mutually assignable without adapters.
4. `reflect.TypeOf((cap.Ref[T])(nil)) == reflect.TypeOf((*T)(nil))`.

### The missing link in `cmd/compile`

Today, `cmd/compile/internal/noder` erases `*types2.Alias` metadata when lowering function signatures into `ir.Name` and unified export data. Consequently:
- `cmd/compile/internal/escape` cannot see verified non-escaping intent on functions whose bodies are unavailable or complex, nor enforce an author's non-escape contract at compile time.
- `cmd/compile/internal/ssa` cannot leverage verified read-only contracts to eliminate redundant loads across intervening calls/writes or hoist loop-invariant loads out of loops.
- Cross-package callers receive no verified capability metadata from imported packages without running external source-erasure tools.

---

## Proposal

We propose adding a 5-stage metadata-only bridge to `cmd/compile`, guarded behind `GOEXPERIMENT=capbridge`:

```text
cmd/compile/internal/types2  (*types2.Alias origin preserved; types2.Identical(alias, *T) == true)
  -> cmd/compile/internal/noder  (CapFlags threaded onto ir.Name params; Verified = false)
    -> pre-escape IR verify pass (fail-closed body check; sets Verified = true iff clean)
      -> unified export data     (internal/pkgbits serializes Verified summaries only)
        -> cmd/compile/internal/escape (Verified && FlagNoEscape -> caller stack retention)
        -> cmd/compile/internal/ssa    (Verified && FlagReadOnly -> load CSE & loop hoisting)
```

### Capability Flags

| Standard Alias | `CapKind` | Implied `CapFlags` | Contract Checked by Verifier | Optimization Unlocked (when `Verified`) |
|---|---|---|---|---|
| `Ref[T]` (`Rob[T]`) | `CapRef` | `FlagReadOnly \| FlagNoEscape` | No direct/derived mutation; no return, global store, heap store, channel send, or goroutine escape; callees must be verified `FlagReadOnly \| FlagNoEscape` | `escape`: stack retention; `ssa`: redundant load CSE & loop hoisting |
| `Mut[T]` (`Mub[T]`) | `CapMut` | `FlagExclusive \| FlagNoEscape` | No return, global store, heap store, channel send, or goroutine escape; callees must be verified `FlagNoEscape` | `escape`: stack retention |
| `Imm[T]` | `CapImm` | `FlagReadOnly \| FlagDeepImm` | No direct/derived mutation; callees must be verified `FlagReadOnly` (sharing/returning permitted) | `ssa`: redundant load CSE & loop hoisting |
| `Iso[T]` | `CapIso` | `FlagExclusive` | Reserved for isolated ownership transfer metadata | None in initial proposal (conservatively escaping/mutable) |

### Canonical Package Allowlist

Only aliases whose `*types2.Alias.Origin().Obj().Pkg().Path()` matches a canonical standard-library capability package (e.g., `cap` or `runtime/cap`; prototyped as `github.com/bharathvbcr/gosree/cap` in `internal/compilebridge/bridge.go`) are recognized.

Any user-defined or third-party generic pointer alias (e.g., `type MyRef[T any] = *T`) is assigned `CapNone` (`CapFlags(0)`), produces zero diagnostics, exports zero capability summaries, and compiles identically to plain `*T`.

---

## Compiler Architecture and Go 1.27 Touchpoints

### 1. `cmd/compile/internal/types2` (Alias Origin Preservation)

- **Touchpoint**: `cmd/compile/internal/types2/alias.go` (`*types2.Alias`, `(*Alias).Origin()`).
- **Behavior**: Keep `types2.Identical(alias, types2.Unalias(alias)) == true` unchanged. Do not alter assignability, interface satisfaction, or type inference.
- When `GOEXPERIMENT=capbridge` is enabled, `noder` inspects each parameter's `*types2.Var.Type()` *before* calling `types2.Unalias`:
  - Check `alias, ok := param.Type().(*types2.Alias)`.
  - Verify `alias.Obj().Pkg().Path()` is in the canonical allowlist.
  - Verify `types2.Unalias(alias)` is `*types2.Pointer` and `types2.Identical(alias, ptr)`.
  - Map alias name (`Ref`/`Mut`/`Imm`/`Iso`) to `CapKind` and `CapFlags`.
- **Prototype**: `internal/compilebridge/types_alias.go` (`ParamAliasInfo`, `extractParamAliasInfo`).

### 2. `cmd/compile/internal/noder` and `cmd/compile/internal/ir` (IR Lowering)

- **Touchpoints**:
  - `cmd/compile/internal/ir/name.go` (`type Name struct`): add compact `capFlags uint8` and `capVerified bool` (or bitset flags) on `ir.Name`.
  - `cmd/compile/internal/noder/writer.go` (`(*writer).param`, `(*writer).funcExt`) and `cmd/compile/internal/noder/reader.go` (`(*reader).param`, `(*reader).funcExt`).
- **Behavior**:
  - During local IR construction, attach `CapFlags` to each parameter's `*ir.Name` with **`Verified = false`** (fail-closed initialization).
  - Unrecognized or third-party aliases leave `CapFlags = 0` and `Verified = false`.
- **Prototype**: `internal/compilebridge/noder.go` (`IRParam`, `LowerToIR`).

### 3. Pre-Escape IR Verification Pass (Fail-Closed)

- **Touchpoint**: `cmd/compile/internal/gc/main.go`, invoked immediately before `escape.Funcs(typecheck.Target.Funcs)` when `buildcfg.Experiment.CapBridge` is enabled.
- **Behavior**:
  - **Bodyless / assembly / `//go:linkname` functions**: `len(fn.Body) == 0` cannot be verified locally; leave `Verified = false` without error (fail-closed).
  - **Intra-procedural derived alias tracking**: track local bindings derived from capability parameters (`q := p`, `q := &p.X`, type conversions `(*T)(p)`, and identity helpers) so indirect mutations or escapes through derived pointers are caught.
  - **Read-only checks (`FlagReadOnly`)**: reject indirect writes (`*p = ...`, `p.X = ...`, `p.X++`, `*q = ...`) and calls passing `p` to any callee whose corresponding parameter is not verified `FlagReadOnly` (intra-package or via imported export data).
  - **Non-escape checks (`FlagNoEscape`)**: reject returning `p`, storing `p` into a package global or heap/pointer field, sending `p` on a channel, passing `p` to a `go` statement or goroutine closure capture, and calling any callee whose corresponding parameter is not verified `FlagNoEscape`.
  - **Fail-closed invariant**: if any violation is found for parameter `p`, emit a compile-time diagnostic and keep `p.Verified = false`. Only violation-free recognized parameters with a verified body transition to `p.Verified = true`.
- **Prototype**: `internal/compilebridge/verify.go` (`VerifyContractsWithExports`).

### 4. Unified Export Data (`internal/pkgbits` & `noder`)

- **Touchpoints**:
  - `internal/pkgbits/version.go`: bump `pkgbits.Version` (e.g., `V3` gated behind `GOEXPERIMENT=capbridge`) to carry optional verified capability summaries in `SyncFuncExt` (or per-parameter `types.Field` metadata alongside escape tags).
  - `cmd/compile/internal/noder/writer.go` (`(*writer).funcExt`) and `cmd/compile/internal/noder/reader.go` (`(*reader).funcExt`).
- **Behavior**:
  - **Write (exporter)**: serialize capability summaries **only** for parameters where `p.Verified == true && p.CapFlags != 0`. Bodyless, violated, unverified, and third-party alias parameters are never serialized as verified. Encoding is deterministic (sorted by symbol and parameter index) to preserve reproducible `GOCACHE` keys.
  - **Read (importer)**: decode verified summaries into imported `ir.Name` / `types.Field` metadata. Any version mismatch, unknown flag bit, or truncated payload fails closed (returns an error / discards capability metadata).
  - Because export data is part of the compiled package object, cross-package callers using plain `*T` receive verified `FlagNoEscape` and `FlagReadOnly` summaries automatically—with zero source-level erasure required on toolchains supporting the experiment.
- **Prototype**: `internal/compilebridge/exportdata.go` (`EncodeExportData`, `DecodeExportData`, `ExportIndex`).

### 5. `cmd/compile/internal/escape` and `cmd/compile/internal/ssa`

- **Escape touchpoints**: `cmd/compile/internal/escape/escape.go` (`(*batch).paramTag`) and `cmd/compile/internal/escape/leaks.go`.
  - Consume `FlagNoEscape` **only when `Verified == true`**.
  - Mark verified `FlagNoEscape` parameters as non-escaping in the escape graph and propagate that fact across intra-package and cross-package call sites (from decoded export data), retaining caller `&local` allocations on the stack even when the caller passes plain `*T`.
- **SSA touchpoints**: `cmd/compile/internal/ssa/cse.go` and loop-invariant load hoisting.
  - Consume `FlagReadOnly` **only when `Verified == true`**.
  - Treat loads rooted at a verified `FlagReadOnly` parameter (`*p`, `p.Field`) as invariant across intervening calls or writes to unrelated memory, enabling redundant load elimination (CSE) and loop-invariant load hoisting.
- **Prototype**: `internal/compilebridge/escape_ssa.go` (`RunEscapePassWithExports`, `RunSSAPass`).

### 6. `GOEXPERIMENT` Gate

- **Touchpoint**: `internal/goexperiment/flags.go` (`type Flags struct`, adding `CapBridge bool`).
- When `GOEXPERIMENT=capbridge` is off (the initial default), `types2`/`noder` ignore capability aliases, no pre-escape verification errors are emitted, no capability export records are written, and `escape`/`ssa` perform zero capability-driven optimizations.

---

## Soundness Guardrails

1. **Exact Go Type Identity**: `cap.Ref[T]`, `cap.Mut[T]`, `cap.Imm[T]`, `cap.Iso[T]`, and `*T` remain identical types for callers, interfaces, generics, and `reflect.TypeOf`.
2. **Fail-Closed Verification**: Every parameter starts with `Verified = false`. Bodyless functions, assembly stubs, `//go:linkname` declarations, violated contracts, and corrupt/unknown-version export data all keep `Verified = false` and apply zero capability optimizations.
3. **Strict Allowlist Isolation**: Only the canonical standard capability package is recognized. Third-party `type MyRef[T any] = *T` aliases never trigger diagnostics or optimizations.
4. **No Unsound Optimization on Aliasing**: `FlagReadOnly` load elimination and hoisting are gated strictly on `Verified == true`. Full interprocedural borrow checking and mutable-aliasing proofs across arbitrary callers remain out of scope for v1; in v1, `FlagReadOnly` optimizations apply only when the compiler can verify no write aliases the parameter within the verified scope (or under the documented `Imm[T]` deep-immutability contract).
5. **Toolchain Portability**: Projects targeting older Go toolchains can continue stripping markers with `cmd/gosree-erase`, which verifies 100% `.text` opcode and relocation equivalence (`cmd/gosree-erase/verify_equiv.go`).

---

## Prototype Evidence (`go1.27.0`, `linux/amd64`)

The standalone prototype in [`internal/compilebridge`](../internal/compilebridge/) and [`cap`](../cap/) demonstrates all five stages end-to-end on `go1.27.0`:

- **Exact type identity & zero runtime cost (`cap/cap_test.go`, 5/5 passing)**:
  - `TestTypeEquivalence`, `TestMethodAndFieldAccess`, `TestDummyExpressions`, `TestExactTypeIdentityAndInterfaceEquivalence`, `TestZeroAllocs` (`0 B/op`, `0 allocs/op` on `BenchmarkBorrowMut` and `BenchmarkMove`).
- **Core 4-stage pipeline (`internal/compilebridge/bridge_test.go`, 5/5 passing)**:
  - `TestAliasPreservationAndExactTypeIdentity`: confirms `*types.Alias` preservation with `types.Identical(alias, *T) == true`.
  - `TestThirdPartyAliasesTreatedAsPlainPointer`: confirms local `type MyRef[T any] = *T` produces `CapNone`, 0 errors, and 0 optimizations.
  - `TestVerifiedEscapeAndSSAOptimizations`: confirms `Escape.NoEscapeParams == 2`, `Escape.StackAllocsRetained == 2`, `SSA.ReadOnlyParams == 1`, `SSA.LoadsEliminated >= 1`, `SSA.LoadsHoisted >= 1`.
  - `TestContractViolationsProduceCompileErrorAndDisableOptimization`: all **8 negative contract-violation cases** (`ref_direct_deref_write`, `ref_field_inc_write`, `ref_derived_alias_write`, `ref_escapes_via_return`, `ref_passed_to_mutable_callee`, `imm_field_write`, `imm_passed_to_unverified_callee`, `mut_escapes_to_global`) emit compile-time errors and leave `Verified == false`, `Optimized == false`, `Escapes == true`, with 0 escape/SSA optimizations.
  - `TestImmAllowsSharingWhileEnforcingReadOnly`: confirms `Imm[T]` permits returning/sharing while enforcing read-only load CSE.
- **Export-data bridge, cross-package propagation, bodyless functions & `GOEXPERIMENT` (`internal/compilebridge/exportdata_test.go`, 7/7 passing)**:
  - `TestCrossPackageExportDataRoundTrip`: deterministic binary serialization (`EncodeExportData` -> `DecodeExportData`), caller passing plain `&c` to imported `caplib.UpdateMut` and `caplib.SumWithRef` retains 2 stack allocations across package boundaries while `caplib.PlainMutate` and `caplib.ReadImm` retain 0.
  - `TestCrossPackageTransitiveVerification`: forwarding `cap.Ref[Config]` to verified imported `caplib.SumWithRef` succeeds; forwarding to unverified `caplib.PlainMutate` fails closed with 0 optimizations.
  - `TestBodylessAndAssemblyFunctionsFailClosed`: bodyless `ExternalAsm(p cap.Ref[int]) int` stays `Verified == false`, exports 0 summaries, and retains 0 caller stack allocations.
  - `TestViolatedContractNeverExported`: violated `lib` functions export 0 verified summaries and unlock 0 caller optimizations.
  - `TestThirdPartyAliasCrossPackageIsolation`: third-party aliases in imported packages export 0 summaries and trigger 0 diagnostics/optimizations.
  - `TestGOEXPERIMENTDisabledTreatsAliasesAsPlainPointers`: disabled gate compiles all aliases as plain `*T` with 0 errors, nil export data, and 0 optimizations.
  - `TestDecodeExportDataFailsClosed`: all 6 malformed payload cases (truncated header, bad magic, unsupported version, unverified byte, unknown flag bit, trailing garbage) fail closed.
- **Source-level erasure parity**: `cmd/gosree-erase` passes 100% of formal `.text` opcode and relocation equivalence tests on `go1.27.0` (GoSree PR #110, commit `28f910e`).

---

## Compatibility

This proposal is **100% Go 1 compatible**:
- Zero syntax or grammar changes.
- Zero changes to `types.Identical`, method sets, interface satisfaction, or reflection.
- Guarded behind `GOEXPERIMENT=capbridge` until proven on the full Go standard library test suite and benchmark corpus.
- Code using the standard capability aliases compiles identically on older toolchains (where they are plain `*T` aliases) and on toolchains with `GOEXPERIMENT=capbridge` disabled.

---

## Non-Goals

- Full interprocedural borrow checking or Rust-style lifetime annotations (`'a`).
- Making `Ref[T]` and `*T` distinct types in the Go type system.
- Requiring external source-erasure tools (`cmd/gosree-erase`) during normal builds on toolchains that support `GOEXPERIMENT=capbridge`.
- Optimizing unverified assembly or `//go:linkname` functions without an explicit, separately audited mechanism.

---

## Rollout Plan

1. **Design Review**: Submit this proposal to the Go proposal committee for metadata-only capability summaries without language syntax changes.
2. **Prototype Fork behind `GOEXPERIMENT=capbridge`**:
   - Implement `types2` origin inspection, `ir.Name` capability bits, pre-escape IR verifier, `pkgbits` export-data version bump, and `escape`/`ssa` consumers in a `cmd/compile` fork.
   - Port all 12 `internal/compilebridge` test suites (including the 8 negative contract-violation cases, bodyless functions, and third-party isolation) and all 5 `cap` tests into `test/` and `cmd/compile/internal/*` tests.
   - Verify zero regressions across `go test std cmd`.
3. **Benchmarks & Soundness Audit**:
   - Measure cross-package stack retention, redundant load elimination, and `0 allocs/op` overhead on standard-library and real-world workloads (`encoding/json`, `net/http`, `bytes`).
   - Complete soundness review of aliasing edge cases (`unsafe.Pointer`, cgo, reflection writes) before considering promotion beyond `GOEXPERIMENT`.
