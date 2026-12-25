# Proposal: Compiler-Verified `//go:noescape` and Read-Only Directives for Pure-Go Functions

**Status**: Draft Proposal & Working Prototype (`internal/compilebridge`)  
**Target Toolchain**: `cmd/compile` (Go 1.27+)  
**Language Spec Impact**: None (zero new keywords, pointer syntax, or type qualifiers)

---

## 1. Abstract

This proposal introduces compiler-verified, zero-syntax-change parameter contracts for pure-Go functions in `cmd/compile`:

1. **Checked `//go:noescape`** on pure-Go functions (functions with Go bodies), verifying during `cmd/compile/internal/escape` that no pointer-bearing parameter escapes the callee activation, while preserving Go's existing unchecked `//go:noescape` semantics on bodyless assembly stubs.
2. **Checked `//go:readonly`** (and `//go:readonly p1, p2`) on pure-Go functions, plus optional zero-cost `internal/abi` generic marker aliases (`internal/abi.ReadOnly[T] = *T`, `internal/abi.NoEscape[T] = *T`, `internal/abi.ReadOnlyNoEscape[T] = *T`) for internal standard library packages, verifying that annotated parameters are never mutated through the parameter or any derived alias.
3. **Compact export-data serialization** (2 bits per parameter in unified IR `pkgbits` export data) so downstream packages consume verified non-escaping and read-only bits across package boundaries without changing call-site syntax, type identity, or reflection behavior.
4. **Backend consumption** in `cmd/compile/internal/escape`, `cmd/compile/internal/ssa` (`cse` and `prove`), and `cmd/compile/internal/walk` (`-race` instrumentation).

---

## 2. Background and Motivation

### 2.1 Why Syntax-Level Proposals Stalled

Seven upstream Go proposals have attempted to introduce read-only views, immutable types, or `const` pointers into the Go language specification:

- `#20443`, `#22876`, `#27975`, `#31464`, `#32245`, `#37303`, and `#45189`

All seven stalled or were declined because new type qualifiers introduce type-system complexity (covariance/contravariance, `const` coloring across interfaces, duplicate standard library APIs, and reflection incompatibilities).

### 2.2 Empirical Evidence from Standard Library Audits

Two empirical audits conducted in GoSree motivate a **scoped, opt-in, compiler-verified directive contract** rather than language syntax or whole-program ownership checking:

1. **GoSree Transferability Audit (`go1.27.0`, 8 oracle standard library packages)**: Across `bytes`, `strings`, `strconv`, `sort`, `bufio`, `io`, `encoding/json`, and `net/http`, **43.2% of pointer-bearing parameters (230 of 532)** are read-only and **61.1% (325 of 532)** are non-retaining.
2. **GoSree ScholarLM Audit (`bb60b53`)**: Whole-program ownership checking on a production `net/http` service required escape hatches on **59.3% of transfers (343 of 578)**, and opaque interface or dynamic calls blocked **65 of 118 shared-read claims**. Attempting to verify contracts across opaque interface dispatch or whole-program ownership is therefore explicitly excluded from this proposal.
3. **Zero-Cost Generic Alias Precedent (`cap/cap.go`)**: Generic type aliases (`type Ref[T any] = *T`) compile with exact `*T` type identity and `0 allocs/op` on `go1.27.0`, demonstrating that compiler-consumable markers require zero runtime overhead.

---

## 3. Syntax and Semantics

This proposal adds **no new Go keywords, pointer syntax, or type qualifiers** to the Go language specification.

### 3.1 Compiler Directives on Pure-Go Functions

Directives attach to the function declaration's doc comment group using standard `//go:` pragma syntax:

```go
//go:noescape
//go:readonly
func Checksum(buf []byte, hdr *Header) uint64 { ... }

//go:noescape
//go:readonly src
func CopyHeader(dst, src *Header) { ... }
```

| Directive | Allowed Declarations | Target Parameters | Verification Contract |
|---|---|---|---|
| `//go:noescape` | Pure-Go function or method (with body) | All pointer-bearing parameters (and receiver) | Fail-closed verification: no target parameter or derived alias may escape the callee activation. |
| `//go:noescape` | Bodyless assembly stub (`Body == nil`) | All pointer-bearing parameters | **Unchanged legacy behavior**: trusted for caller escape analysis; never sets `Verified` or `FlagReadOnly`. |
| `//go:readonly` | Pure-Go function or method (with body) | All pointer-bearing parameters (and receiver) | Fail-closed verification: no indirect mutation through any target parameter or derived alias. **Rejected on bodyless declarations.** |
| `//go:readonly p1, p2` | Pure-Go function or method (with body) | Named pointer-bearing parameters (comma/space-separated) | Fail-closed verification on listed parameters. Rejects unknown names or non-pointer-bearing types. **Rejected on bodyless declarations.** |

A **pointer-bearing type** is any type whose underlying structure contains a pointer, slice, map, channel, function, interface, or `unsafe.Pointer` (including structs and non-empty arrays containing such fields). Scalar value parameters (`int`, `bool`, `float64`, `string`, pure-value structs) are unaffected by bare directives and rejected if explicitly named in `//go:readonly p`.

### 3.2 Optional `internal/abi` Zero-Cost Parameter Markers

For internal standard library and runtime packages that prefer per-parameter inline annotations in function signatures without affecting exported Go types:

```go
package abi

type ReadOnly[T any] = *T
type NoEscape[T any] = *T
type ReadOnlyNoEscape[T any] = *T
```

Because these are Go 1.24+ generic type aliases:
- `types.Identical(abi.ReadOnly[T], *T)` is `true`.
- `reflect.TypeOf` returns the exact `*T` type.
- Call-site syntax and interface satisfaction are 100% unchanged for all Go callers.
- **Isolation guardrail**: Only aliases originating from recognized compiler packages (`internal/abi`, or prototype `github.com/bharathvbcr/gosree/cap`) carry compiler flags. Third-party aliases (`type MyRO[T any] = *T`) are treated as plain `*T` and never trigger compiler verification or optimization.

---

## 4. Verification Rules (`cmd/compile/internal/escape`)

Verification runs in `cmd/compile` on pure-Go function bodies **before** escape, SSA, or `-race` passes consume any directive bits.

### 4.1 Fail-Closed Invariant

Every annotated parameter starts with `Verified = false` and `Escapes = true`. Only when the verifier proves that the entire function body satisfies the declared contract does `Verified` transition to `true`. Any violation:
1. Emits a compile-time error diagnostic naming the source position, function, parameter, directive, and violation reason.
2. Keeps `Verified = false` and `Escapes = true` so no downstream optimization pass can act on an unverified bit.

### 4.2 Local Alias and Taint Tracking

The verifier computes a bounded intra-procedural fixpoint (multi-parameter taint map) over local bindings (`:=`, `=`, `var`, `for k, v := range s`, type conversions, address-of-field `&p.X`, subslices `s[lo:hi]`, `append` results, composite literals such as `B{P: p}` / `[]*T{p}` / `map[K]*T{k: p}`, local field/element stores `b.P = p`, and closure literals assigned to local variables `fn := func() { _ = *p }`). Only pointer-bearing expressions propagate taint, so scalar reads (`x := p.Key`) do not falsely taint unrelated variables, while transitive alias chains (`b := B{P: p}; *b.P = 1`, `fn := func() { _ = *p }; go fn()`) are always attributed back to the annotated parameter(s).

Package verification also iterates to a fixed point over intra-package callees: if a callee parameter fails verification, any intra-package caller relying on that parameter is invalidated and re-verified fail-closed.

### 4.3 `//go:readonly` Verification Rules

A parameter with `FlagReadOnly` fails compilation if the function body performs any of:
- Direct or indirect writes through the parameter or any derived alias (including fields/elements of composite literals containing `p`, such as `b := B{P: p}; *b.P = 1` or `b.P.X = 1`): `*p = ...`, `p.F = ...`, `s[i] = ...`, `m[k] = ...`, or `IncDecStmt` (`*p++`, `p.F++`, `s[i]++`).
- Mutating Go builtins targeting the parameter or a derived alias: `copy(dst, ...)` (when `dst` derives from `p`; `src` is permitted), `clear(x)`, `delete(m, k)`, or `append(s, ...)` (which may mutate `s`'s backing array). Pure read builtins (`len`, `cap`, `min`, `max`, `real`, `imag`, `complex`) are permitted.
- Converting the parameter or a derived alias to `unsafe.Pointer`.
- Passing the parameter or a derived pointer-bearing alias to any callee (intra-package or cross-package) whose corresponding parameter (or receiver) does not carry a verified `FlagReadOnly` bit.
- Passing the parameter to any **opaque call** (interface method dispatch or dynamic function value call).

### 4.4 `//go:noescape` Verification Rules (Pure-Go Bodies)

A parameter with `FlagNoEscape` fails compilation if the function body performs any of:
- Assigning the parameter or a derived pointer-bearing alias (including composite literals like `B{P: p}` and closure variables capturing `p`) to a package global variable.
- Storing a derived pointer-bearing value through a pointer, struct field, slice element, or map value (`*out = p`, `dst.Ptr = p`).
- Returning a derived pointer-bearing value (`return p`, `return s[1:]`, `return &B{P: p}`, `return B{P: p}`, `return fn`, or naked `return` with a tainted named result).
- Sending a derived pointer-bearing value on a channel (`ch <- p`, `ch <- &B{P: p}`, `ch <- fn`).
- Passing a derived pointer-bearing value to `go f(p)` or capturing it in a `go func() { ... }()` closure, closure variable (`fn := func() { _ = *p }; go fn()`), struct-field closure (`go r.Fn()`), method value (`go p.Method()`), returned closure, channel-sent closure, or closure passed to an escaping callee.
- Passing a derived pointer-bearing value as an appended element (`append(dst, p)`), as `src` to `copy(dst, src)` when `src` has pointer-bearing elements, to `panic(p)`, or converting it to `unsafe.Pointer`.
- Passing a derived pointer-bearing value to any callee whose corresponding parameter (or receiver) does not carry a verified `FlagNoEscape` bit (or legacy assembly stub `//go:noescape`), or to any **opaque call** (interface method or dynamic function value).

---

## 5. Compact Export-Data Encoding (`pkgbits` / Unified IR)

To propagate verified bits across package boundaries without re-analyzing imported source code, `cmd/compile` serializes verified parameter summaries in unified IR export data (`cmd/compile/internal/noder` + `internal/pkgbits`).

### 5.1 Wire Format (`GSVD` v1 in Prototype `internal/compilebridge/export.go`)

```text
[4 bytes]          Magic: "GSVD"
[1 byte]           Version: 1
[uvarint + bytes]  Package import path (UTF-8)
[uvarint]          Annotated function count N (unannotated functions omitted)
For each function (sorted by canonical symbol name):
  [uvarint + bytes] Canonical symbol (types.Func.FullName)
  [1 byte]          Header bits:
                      bit 0: IsAssemblyStub
                      bit 1: HasRecv
                      bit 2: RecvNoEscape (if HasRecv)
                      bit 3: RecvReadOnly (if HasRecv)
  [uvarint]         Parameter count P
  [ceil(P/4) bytes] Packed 2-bit per-parameter flags:
                      bit 0 (0x1): FlagNoEscape (verified or assembly stub)
                      bit 1 (0x2): FlagReadOnly (verified only; never set on stubs)
```

In upstream `cmd/compile`'s unified IR (`pkgbits`), the same 2-bit per-parameter tag fits directly alongside existing escape summary notes (`escape.ParseLeaks`), adding **0 bytes** for unannotated functions and **2 bits per parameter** for annotated functions. Decoders fail closed on unknown versions, invalid headers, truncated payloads, or trailing bytes.

---

## 6. Backend Consumption and Soundness Preconditions

Only parameters with `Verified == true` (plus legacy assembly `//go:noescape` stubs for `escape` only) are consumed by backend passes, and every optimization enforces strict soundness preconditions:

1. **`cmd/compile/internal/escape`**: Marks verified `FlagNoEscape` parameters non-escaping and propagates cross-package `FlagNoEscape` export bits to call sites, keeping caller-allocated buffers and structs on the stack even when the callee is not inlined.
2. **`cmd/compile/internal/ssa/cse` (and LICM)**:
   - Plain `//go:readonly` proves only that *the callee* does not write through `p`; another parameter, global, or callee may still alias `*p`. Redundant load elimination for plain `//go:readonly` therefore requires **strict dominance**, **non-reassigned / non-address-taken parameter**, **constant or unmodified local index** (never complex `"?"` or loop-variant `s[i]`), **no `goto`/labels**, and **no intervening memory write or non-pure call** (same effect epoch). Crossing intervening calls requires an immutability/exclusivity guarantee (`cap.Imm` / `cap.Ref`).
   - Loop hoisting additionally requires a **loop-invariant index** (defined outside the loop), **no aliasing write/call inside the loop**, and a **dominating pre-loop nil check or bounds check** so hoisting cannot introduce a spurious panic on a 0-iteration loop.
3. **`cmd/compile/internal/ssa/prove`**: Eliminates redundant nil checks and slice bounds checks only when **strictly dominated**, the parameter is **never reassigned or address-taken**, the index is **constant or an unmodified local variable**, and the function has no `goto`/labels. Because pointer values and slice headers `(ptr, len, cap)` are passed by value in Go, dominated nil and bounds facts remain sound across intervening calls/writes.
4. **`cmd/compile/internal/walk` (`-race` instrumentation)**: Elides redundant repeated `runtime.raceread` checks only under the same dominance, invariance, and effect-epoch preconditions as CSE.

---

## 7. Compatibility and Guardrails

- **Go 1 Compatibility**: Zero changes to language grammar, type identity, interface satisfaction, `reflect`, or call-site syntax.
- **Assembly Stub Preservation**: Existing bodyless `//go:noescape` declarations in `runtime`, `bytes`, `strings`, and `crypto` continue to compile unchanged.
- **No Opaque Interface Contracts**: Opaque interface dispatch and dynamic function-value calls are rejected fail-closed for annotated parameters; no whole-program ownership or alias analysis is required.
- **Bounded Compile-Time Overhead**: Verification is a single linear pass over annotated pure-Go function bodies plus a bounded (max 8 iterations) local alias fixpoint.

---

## 8. Prototype Evaluation on the 8 Oracle Standard Library Packages

Measured with `internal/compilebridge` on `go1.27.0` (`linux/amd64`, `Intel(R) Xeon(R) CPU @ 2.30GHz`):

### 8.1 Verification Coverage & Compact Export Size (`TestOracleStdlibEightPackagesVerification`)

| Package | Pure-Go Funcs | Ptr-Bearing Params | Verified `noescape` | Verified `readonly` | Verified Both | Export Size | Sound CSE Loads Elim | Sound Loads Hoisted | Sound `prove` Checks Elim | Sound `-race` Reads Elided |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| `bytes` | 117 | 165 | 45 (27.3%) | 49 (29.7%) | 34 | 1,089 B | 5 | 0 | 10 | 5 |
| `strings` | 118 | 72 | 35 (48.6%) | 28 (38.9%) | 23 | 1,050 B | 9 | 3 | 21 | 9 |
| `strconv` | 52 | 18 | 2 (11.1%) | 4 (22.2%) | 2 | 82 B | 0 | 0 | 0 | 0 |
| `sort` | 71 | 78 | 38 (48.7%) | 29 (37.2%) | 28 | 856 B | 1 | 0 | 2 | 1 |
| `bufio` | 51 | 63 | 13 (20.6%) | 16 (25.4%) | 6 | 554 B | 1 | 0 | 4 | 1 |
| `io` | 52 | 77 | 6 (7.8%) | 12 (15.6%) | 2 | 344 B | 0 | 0 | 3 | 0 |
| `encoding/json` | 56 | 48 | 6 (12.5%) | 6 (12.5%) | 4 | 354 B | 0 | 0 | 0 | 0 |
| `net/http` | 674 | 855 | 191 (22.3%) | 219 (25.6%) | 166 | 7,969 B | 33 | 0 | 81 | 33 |
| **Total (8 pkgs)** | **1,191** | **1,376** | **336 (24.4%)** | **363 (26.4%)** | **265** | **12,298 B** | **49** | **3** | **121** | **49** |

- **Zero false negatives**: `TestOracleStdlibZeroFalseNegatives` (14 adversarial cases across all 8 oracle domains) and `TestReviewerProbesRejectedFailClosed` (16 contract-breaking probes including composite literals assigned to globals, returning `&B{P: p}`, writing through `b.P` after `b := B{P: p}`, goroutines from closure variables, `copy` of pointer slices, and intra-package callee invalidation) are all rejected at compile time with 0 false negatives.
- **Pass soundness**: `TestSoundnessOfLoadProveAndRacePasses` (9 cases) verifies that aliasing writes/calls, loop-variant indices (`s[i]`), modified indices, complex index expressions, reassigned parameters, non-dominating branches, unguarded 0-iteration loops, and `goto` never trigger unsound eliminations or hoists.
- **Compile-time overhead**: `BenchmarkOracleVerifyCompileOverhead` verifies, runs all sound IR passes, and encodes export data for all 8 packages (1,191 functions / 1,376 pointer-bearing parameters) in **85.1 ms total** (~71 µs/function).
- **Compact export data**: **12.0 KiB total** (`12,298 B`) across all 8 standard library packages combined.

### 8.2 Runtime Speedup Scope

`internal/compilebridge` is a `go/types` + IR verification, export-data, and optimization-opportunity prototype rather than a patched `cmd/compile` machine-code generator. End-to-end runtime speedup figures require wiring these verified bits into upstream `cmd/compile/internal/{escape,ssa,walk}` and benchmarking actual compiler output; no hand-written runtime speedup claims are included here. `BenchmarkOracleEightStdlibHotPaths` in `internal/compilebridge/bench_oracle_test.go` provides unpatched toolchain baselines for future upstream `cmd/compile` comparison.

---

## 9. Implementation Roadmap for Upstream `cmd/compile`

1. **Phase 1 — Directive Parsing & Verification**: Add `//go:readonly` pragma parsing in `cmd/compile/internal/noder`, enable pure-Go verification for `//go:noescape` and `//go:readonly` in `cmd/compile/internal/escape`, and keep legacy bodyless `//go:noescape` intact.
2. **Phase 2 — Unified IR Export Data**: Encode the 2-bit verified parameter summary in `internal/pkgbits` and load it in `cmd/compile/internal/noder` for imported functions.
3. **Phase 3 — Backend Consumption**: Wire verified bits into `escape` (cross-package stack retention), `ssa/cse` + `ssa/prove` (load hoisting & bounds/nil check elimination), and `walk` (`-race` check elision).
4. **Phase 4 — Standard Library Adoption**: Annotate high-traffic pure-Go helpers in `bytes`, `strings`, `strconv`, `sort`, `bufio`, `io`, `encoding/json`, and `net/http` with zero API or call-site changes.
