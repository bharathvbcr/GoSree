<div align="center">

<img src="docs/assets/logo-3d.jpg" alt="GoSree 3D Logo" width="200" />

# GoSree (`gosree`)

**Go + श्री (*Śrī*) · Static Race & Escape Enforcer**  
*Ownership checking, reference capabilities, and second-class borrows for ordinary Go.*

[![Go 1.27.5+](https://img.shields.io/badge/Go-1.27.5+-00ADD8?style=flat-square&logo=go&logoColor=white)](go.mod)
[![Static Analysis](https://img.shields.io/badge/golang.org%2Fx%2Ftools-go%2Fanalysis%20%2B%20go%2Fssa-007D9C?style=flat-square)](docs/ARCHITECTURE.md)
[![Runtime Overhead](https://img.shields.io/badge/runtime%20overhead-0%20bytes%20%2F%200%20instrs-2ea44f?style=flat-square)](docs/TOOLING_AND_ERASURE.md)
[![Go Race Corpus](https://img.shields.io/badge/race%20corpus%20recall-229%2F234%20(97.9%25)-00ADD8?style=flat-square)](#measured-on-the-go-race-detectors-corpus)

[Quick Start](#quick-start) · [Capabilities](#capability--directive-overview) · [Rules (`SAFE` / `BORROW` / `CAP` / `ERR` / `SYNC`)](#rules--diagnostics) · [How It Works](#how-it-works) · [Fork-Join](#fork-join) · [Race Corpus](#measured-on-the-go-race-detectors-corpus) · [Docs](docs/)

</div>

> [!NOTE]
> **Status: in active development again since December 2026.** GoSree was archived on 2026-11-25 because it missed its own target: at most 20% of ownership transfers in a reference service should need `//gosree:unsafe`, and 59.3% did. That has not been measured again since; see [`docs/ROADMAP.md`](docs/ROADMAP.md).

---

**GoSree** (`gosree`) is a suite of static analysis passes built on `golang.org/x/tools/go/analysis` and `golang.org/x/tools/go/ssa`—paired with an in-process **Rust CFG/SSA monotone fixpoint engine** (`rust/gosree-errsolve`) hosted via **Gusset** (`internal/gusseterr`)—that brings Rust-style memory safety, reference capabilities (`\iso`, `\imm`, `\mub`, `\rob`), mutex lockset verification (`guarded_by`, `holds`), second-class borrow checking with Non-Lexical Lifetimes (NLL), and `Result<T, E>` error-handling discipline (`ERR001`–`ERR005`) to ordinary Go.

> **Why *GoSree*?**  
> In Sanskrit, **श्री (*śrī*)**—from the verbal root **श्रि (*śri*)**—means *"that on which something safely rests, a foundation or refuge, order and harmony."* In English, **SREE** stands for **S**tatic **R**ace & **E**scape **E**nforcer (and **S**econd-class **R**eferences & **E**xclusive **E**rasure).

The code stays plain, idiomatic Go: annotations are comments (`//gosree:`) or zero-cost generic marker type aliases (`cap.Mut[T] = *T`), so `gofmt`, `gopls`, `go vet`, and `go test` compile and test normal Go with **zero runtime overhead**.

---

## Capability & Directive Overview

| Capability / Claim | Comment Directive (`//gosree:`) | Generic Marker Type | Semantics & Guarantee | Enforced By |
|---|---|---|---|---|
| **Isolated (`\iso`)** | `//gosree:iso p` | `cap.Iso[T]` + `cap.Move(x)` | Unique ownership root; affine move across goroutines/channels invalidates sender binding until a verified fork-join point | `SAFE002`, `SAFE003`, `SAFE004` |
| **Immutable (`\imm`)** | `//gosree:imm` | `cap.Imm[T]` | Transitively immutable struct (or guarded fields only); freely shareable across goroutines without locks or moves | `SAFE005` |
| **Mutable Borrow (`\mub`)** | `//gosree:mub p` · `//gosree:mut` | `cap.Mut[T]` / `cap.Mub[T]` | Stack-confined exclusive mutable borrow (`&mut T`); no aliasing borrows, no owner mutation while live, no heap/goroutine escape | `BORROW001`–`004`, `CAP003` |
| **Read-Only Borrow (`\rob`)** | `//gosree:rob p` · `//gosree:ref p` · `//gosree:rob` on a local binding | `cap.Ref[T]` / `cap.Rob[T]` | Stack-confined shared read-only borrow (`&T`); multiple readers allowed, no concurrent `\mub`, no heap/goroutine escape | `BORROW001`–`004`, `CAP003` |
| **Guarded Memory** | `//gosree:guarded_by mu [x, y]` | — | Unexported struct field, package global, or local variable accessed only while mutex `mu` is held (`RLock` for reads, `Lock` for writes) | `SAFE009`; `SAFE007` for a malformed declaration |
| **Lock Precondition** | `//gosree:holds mu` | — | Function or method requires caller to hold `mu` on every incoming CFG path and must not unlock it | `SAFE007` (unlocks `mu`), `SAFE009` (called without `mu`) |
| **Frozen Value** | `//gosree:frozen` on a constructor, a local assignment or a package variable | — | Nothing writes the value after that point. The function that froze it may read it while goroutines read it | `SAFE005`, `SAFE006` |
| **Read-Only Field** | `//gosree:ro` on a struct field | — | Written only while the struct is constructed | `SAFE005` |
| **Interface Promise** | `//gosree:noescape [p]` on an interface method | — | No method behind it keeps the parameters named (or the receiver and every parameter), so a caller still owns what it passed | `SAFE011` where a value gets into the interface |
| **Escape Hatch** | `//gosree:unsafe(RULE[,RULE]) <reason>` | — | Audited, reason-mandatory suppression of the named rules for a declaration, transfer, or statement; mutes only findings at its own position; counted in the module hatch ratio | `SAFE007` (missing rule list, unknown rule or missing reason), `ownership.Stats` |

Those are all the verbs: `unsafe`, `iso`, `imm`, `guarded_by`, `holds`, `mub`, `rob`, `mut`, `ref`, `noescape`, `frozen`, `ro`. The block form `/*gosree:mut*/` reads the same way. A comment that looks like a directive but is not one (`// gosree:iso p`, `//Gosree:holds mu`) is reported as `SAFE007` so it cannot silently do nothing; a comment with any other prefix is plain prose.

---

## Architecture & Static Analysis Pipeline

```mermaid
flowchart TD
    subgraph Input ["Go Source (.go)"]
        Src["Go Source Code\n(//gosree: directives or cap.Mut[T] marker types)"]
    end

    subgraph FrontEnd ["Front-End & IR Construction"]
        Parser["go/parser & go/types"]
        Annot["Directive Parser\n(internal/annot)\nIndex construction"]
        SSA["SSA IR Builder\n(golang.org/x/tools/go/ssa)"]
    end

    subgraph Passes ["GoSree Static Analysis Passes"]
        UnsafeBan["Unsafe Ban Pass (safeunsafe)\n(passes/unsafeban)\nSAFE001"]
        Borrow["Second-Class Borrow Checker (borrow)\n(passes/borrow)\nBORROW001 - BORROW004"]
        Ownership["Ownership & Capabilities Pass (safeownership)\n(passes/ownership)\nSAFE002 - SAFE011, CAP003"]
        Errcheck["Error-Discipline Pass (safeerr)\n(passes/errcheck)\nERR001 - ERR005"]
        SyncProto["Sync Primitive Protocol Pass (syncproto)\n(passes/syncproto)\nSYNC001 - SYNC004"]
        Stale["Stale Escape-Hatch Pass (safestale)\n(internal/annot/stale)\nSAFE007 (stale //gosree:unsafe)"]
    end

    subgraph Engines ["Core Analysis Engines"]
        Steensgaard["Steensgaard Alias Graph\n(passes/ownership/graph.go)"]
        NLL["Non-Lexical Lifetimes (NLL)\n(passes/borrow/check.go)"]
        Locksets["Forward Must-Lockset\n(passes/ownership/lockset.go)"]
        ForkJoin["Fork-Join Synchronization\n(passes/ownership/forkjoin.go)"]
        ImmValidator["Deep Immutability Validator\n(passes/ownership/imm.go)"]
        Wire["Wire frame\n(internal/gusseterr/wire.go)"]
        Solver["Rust solver via Gusset (cgo)\nor pure-Go oracle (no cgo)\n(rust/gosree-errsolve, internal/gusseterr)"]
    end

    subgraph Output ["Drivers & Toolchain Integration"]
        Driver["cmd/gosree (standalone & unitchecker)\nwith a flag/exit-code preflight"]
        Vet["go vet -vettool=build/gosree ./..."]
        Gate["cmd/gosree-gate\n(go build -toolexec)"]
        Eraser["cmd/gosree-erase (AST Rewriter)"]
    end

    Src --> Parser
    Parser --> Annot
    Parser --> SSA
    Annot --> Borrow
    Annot --> Ownership
    SSA --> Borrow
    SSA --> Ownership
    Parser --> UnsafeBan
    Annot --> Errcheck
    SSA --> Errcheck
    Annot --> SyncProto
    SSA --> SyncProto
    Errcheck --> Wire
    Wire --> Solver

    Borrow --> NLL
    Ownership --> Steensgaard
    Ownership --> Locksets
    Ownership --> ForkJoin
    Ownership --> ImmValidator

    UnsafeBan --> Stale
    Borrow --> Stale
    Ownership --> Stale
    Errcheck --> Stale
    SyncProto --> Stale

    UnsafeBan --> Driver
    Borrow --> Driver
    Ownership --> Driver
    Errcheck --> Driver
    SyncProto --> Driver
    Stale --> Driver
    Driver --> Vet
    Driver --> Gate
    Src --> Eraser
```

### Analyzers

`cmd/gosree` and `gosree-gate` register seven analyzers, in this order (`Analyzers()` in [`internal/pipeline`](internal/pipeline/pipeline.go)):

| Analyzer (`-NAME` flag) | Package | Rules |
|---|---|---|
| `safeannot` | [`internal/annot`](internal/annot/annot.go) | Directive parsing; `SAFE007` (malformed directives, near misses, bad `guarded_by` declarations, missing hatch reasons) |
| `safeunsafe` | [`passes/unsafeban`](passes/unsafeban/unsafeban.go) | `SAFE001` |
| `safeownership` | [`passes/ownership`](passes/ownership/ownership.go) | `SAFE002`–`SAFE006`, `SAFE007` (a `holds` function that unlocks its mutex), `SAFE008`, `SAFE009`, `SAFE010`, `SAFE011`, `CAP003` |
| `borrow` | [`passes/borrow`](passes/borrow/borrow.go) | `BORROW001`–`BORROW004` |
| `safeerr` | [`passes/errcheck`](passes/errcheck/errcheck.go) | `ERR001`–`ERR005` |
| `syncproto` | [`passes/syncproto`](passes/syncproto/syncproto.go) | `SYNC001`–`SYNC004` |
| `safestale` | [`internal/annot/stale`](internal/annot/stale/stale.go) | `SAFE007` for escape hatches that mute nothing; it requires the six above, so it runs after every pass that mutes. `cmd/gosree-corpus` also runs it to count stale hatches (`unsafe_stale`) |

---

## Quick Start

### 1. Build the Analyzer

The error-discipline pass (`safeerr`) solves its dataflow lattice in a Rust engine linked in-process through [Gusset](https://github.com/bharathvbcr/gusset). With cgo on Linux or macOS (`(linux || darwin) && cgo`), build and stage the Rust archive first:

```bash
# Prerequisites: Rust and Go toolchains, the gusset checkout as a sibling directory
# (../gusset), and an objcopy (on macOS: rustup component add llvm-tools)
bash scripts/build-gusset.sh           # builds rust/target/release/libgusset.a and stages rust/target/gusset/libgusset.a (gitignored)
go build -o build/gosree ./cmd/gosree
```

- **Sibling checkout:** `rust/gusset-engine` depends on `../../../gusset/crates/gusset` by path, so gusset must sit next to this repository. Check it out at the commit `go.mod` pins (`0e28a86`). The Go half of gusset comes from that module version, and the two halves must match ([Tooling §1.5](docs/TOOLING_AND_ERASURE.md#15-build-prerequisites-rust-engine-and-the-pure-go-fallback)).
- **Staging step (`scripts/stage-gusset.sh`):** `scripts/build-gusset.sh` runs `cargo build --manifest-path rust/Cargo.toml --locked --release` and then `bash scripts/stage-gusset.sh`, which deletes the previously staged archive, strips LTO bitcode sections with `tools/gussetseal` from the gusset version `go.mod` pins, and writes `rust/target/gusset/libgusset.a`. It also writes that archive's hash to `internal/gusseterr/zz_archive_hash.go` (gitignored), so the next `go build` relinks when the archive changed. A stage that fails after that leaves nothing to link. If `go` cannot run the generator at all (for example under `GOFLAGS=-race` with cgo off), the script fails and the old archive stays. Skipping this step fails at link time: the cgo directive in [`internal/gusseterr/engine_unix.go`](internal/gusseterr/engine_unix.go) adds `-L rust/target/gusset`, and without that staged archive `go build ./cmd/gosree` ends with `ld: library 'gusset' not found`. If you already built `rust/target/release/libgusset.a`, you can run `bash scripts/stage-gusset.sh` directly.
- **No checkout:** `CGO_ENABLED=0 go install github.com/bharathvbcr/gosree/cmd/gosree@latest` installs the pure-Go build. `go install` cannot build the Rust archive, so the Rust solver needs a checkout.
- **Without cgo (`CGO_ENABLED=0`) or off Linux and macOS (`!(linux || darwin) || !cgo`)** no Rust is needed: [`engine_other.go`](internal/gusseterr/engine_other.go) solves with the pure-Go reference oracle ([`oracle.go`](internal/gusseterr/oracle.go)), whose output is byte-identical to the Rust engine's (`TestDifferentialParityRandomizedCFGs` compares them on 250 randomized frames when the native engine is active). Findings are the same; only speed and heap use differ. `errcheck.Summary.UsedRustGusset` reports which engine ran.

### 2. Run Verification via `go vet` (or Standalone)
```bash
# Via go vet (recommended)
go vet -vettool=$(pwd)/build/gosree ./...

# Or standalone driver
./build/gosree ./...
```

### 3. Run the Verification Suites
```bash
# Run all unit and analysis pass tests (needs the Rust archive from step 1 when cgo is on).
# tests/stress alone takes minutes and can pass go test's default 10m timeout on a busy machine.
go test -timeout 30m ./...

# Run the dual-track 4-tier E2E acceptance test suite (12 top-level Go tests in tests/e2e)
bash tests/run_acceptance_tests.sh

# Run the adversarial stress & runtime witness suite
go test -timeout 30m ./tests/stress
```

### 4. `cmd/gosree`: exit codes and refused flags

`cmd/gosree` reads the command line before it runs the analyzers ([`cmd/gosree/preflight.go`](cmd/gosree/preflight.go)) so that a CI gate cannot pass by accident.

| Exit | Meaning |
|---|---|
| `0` | Every package loaded, type-checked and analysed, and nothing was reported |
| `1` | A package could not be loaded or type-checked, or an analyzer failed: no verdict |
| `2` | Usage error: an unsupported flag, or one refused because it would change the verdict |
| `3` | Every package was analysed and at least one finding was reported |

- **`-fix` and `-diff` are refused (exit 2).** GoSree offers no suggested fixes, and `-fix` / `-diff` would hide findings or exit 0 without reporting them.
- **`-tags a,b` is validated and passed via `packages.Config.BuildFlags`** in the standalone driver (`cmd/gosree/driver.go`, using `goload.Load` without mutating `GOFLAGS`). The list must be comma-separated.
- **`-json`**: the standalone driver writes deduplicated JSON (`dedupJSON`) and derives the exit code in-process via `jsonExit` (`cmd/gosree/main.go`, `cmd/gosree/driver.go`): findings exit 3, and any load or analyzer failure exits 1 (outranking findings).
- **Warnings on stderr** when a flag makes a run cover less: `-test=false` (test files are not analysed), and `-NAME=false` or `-NAME` for an analyzer, which switches other passes off (exit 0 then does not mean those rules were checked).
- **Under `go vet -vettool=...`** the exit status is `go vet`'s own: 1 for findings and for failures, 0 when clean.

### 5. Optional: Gate `go build` itself (`cmd/gosree-gate`)

`cmd/gosree-gate` is a `-toolexec` wrapper. It runs GoSree via `go/analysis/unitchecker` on each package before the compiler writes that package's object file, and stops the build when anything is reported:

```bash
go build -o build/gosree ./cmd/gosree
go build -o build/gosree-gate ./cmd/gosree-gate
go build -toolexec=$(pwd)/build/gosree-gate ./...
```

- **Salted `GOCACHE` keys (no `-a` required).** `gosree-gate` salts `compile -V=full` with a deterministic fingerprint of `gosree-gate`, `gosree`, and the active policy, and from Go 1.28 also `cgo -V=full`, because the `go` command then caches what `cgo` generates. So gated builds never reuse packages compiled, or cgo files generated, without this gate, while unchanged gated builds remain incremental.
- **Single-pass `unitchecker` with sidecar `.vetx` fact reuse.** Each compiled package is analysed once using `-importcfg` and cached `.vetx` facts (`$GOSREE_GATE_CACHE` or `$GOCACHE/gosree-vetx`), avoiding transitive re-analysis. Missing sidecar `.vetx` entries fail closed with a rebuild diagnostic.
- **Finds the checker** at `$GOSREE_BIN`, next to `gosree-gate`, or on `PATH` (invoked in `unitchecker` mode). With none, it runs its built-in `unitchecker` driver with the same seven analyzers.
- **Fails closed.** A finding, policy error, missing sidecar `.vetx` entry, or analysis failure makes the compile step exit 3 before any object file is written, and `go build` then exits 1.
- **Exempts only the real standard library.** `-gcflags=-std`, symlinks into `GOROOT`, and mixed user/cgo files do not exempt your own code.
- **Configurable third-party policy.** Defaults to strict `enforce` for all non-stdlib packages. Configure per-prefix `enforce`, `facts-only` (`VetxOnly: true`, preserving cross-package `ownership` and `errcheck` facts), or `skip` rules via `$GOSREE_GATE_POLICY` or `.gosree-gate.json`.
- `go test`, `go run` and `go install` take the same `-toolexec` flag.

Details, exit statuses and limits: [Tooling §1.6](docs/TOOLING_AND_ERASURE.md#16-build-gate-cmdgosree-gate).

### 6. Optional: AST Erasure Tool (`cmd/gosree-erase`)
Strip generic marker types (`cap.Mut[T]` → `*T`), helper intrinsics (`cap.BorrowMut(x)` → `x`), directive comments (`//gosree:`), and `cap` imports into dependency-free Go source:
```bash
go build -o build/gosree-erase ./cmd/gosree-erase
build/gosree-erase -d ./...        # preview unified diff
build/gosree-erase -verify ./...   # verify exported API type and compiled .text instruction equivalence
build/gosree-erase -w ./...        # rewrite files in place atomically
```

---

## Documentation Index

Comprehensive guides, specifications, and reference manuals are located in [`docs/`](docs/) and [`specs/`](specs/):

- 📘 **[Architecture & Subsystem Design](docs/ARCHITECTURE.md)**: Deep dive into the static analysis pipeline, Steensgaard alias graph with pointer depths, SSA CFG traversal, and module interactions.
- 📋 **[Rules & Diagnostics Reference](docs/RULES.md)**: Complete catalog of all diagnostic codes (`SAFE001`–`SAFE011`, `BORROW001`–`BORROW004`, `CAP003`, `ERR001`–`ERR005`, `SYNC001`–`SYNC004`) with failing/passing examples and remediation patterns.
- 🏷️ **[Directives & Capability Markers](docs/DIRECTIVES.md)**: Specification for comment directives (`//gosree:...`), attachment rules, and `cap.*` marker types.
- ⏳ **[Second-Class Borrows & Non-Lexical Lifetimes (NLL)](docs/BORROW_CHECKING_AND_NLL.md)**: How second-class borrows avoid Rust's explicit lifetime parameters (`'a`), storage constraints, and flow-sensitive SSA conflict resolution.
- 🔀 **[Concurrency Model & Goroutine Boundaries](docs/CONCURRENCY_MODEL.md)**: Goroutine boundary invariants, spawner taxonomy, fork-join join points, HTTP handler self-races, and mutex locksets.
- 🛠️ **[Tooling, Erasure & Verification Guide](docs/TOOLING_AND_ERASURE.md)**: User guide for `cmd/gosree`, the `go build` gate `cmd/gosree-gate`, `cmd/gosree-erase`, `cmd/gosree-corpus`, and the 4-tier acceptance test suite.
- 🦀 **[Error Discipline (`safeerr`, `ERR001`–`ERR005`)](docs/ERROR_DISCIPLINE.md)**: The `passes/errcheck` pass, its binary wire format, the Rust solver hosted through Gusset, and the pure-Go reference oracle.
- 📐 **[Featherweight GoSree](specs/FeatherweightGoSree.lean)**: a machine-checked Lean 4 specification of the container hook rules (`leanprover/lean4:v4.16.0` + `lean4checker --fresh`) and a Go reference model of them in [`internal/formal`](internal/formal/featherweight_gosree.go); neither is used by the analyzers ([details](docs/ARCHITECTURE.md#8-formal-foundations--featherweight-gosree)).
- 🗺️ **[Roadmap & Abandon Criterion](docs/ROADMAP.md)**: Build order with each item's prediction and measured result, and the hatch-ratio criterion for abandoning the project.
- 🧪 **[Adversarial Stress Suite & Findings](tests/stress/FINDINGS.md)**: Locked regression hits, runtime race/panic witnesses, scale bounds, and distance-to-Rust ledger.

---

## Rules & Diagnostics

| Code | Subsystem | Description |
|---|---|---|
| [**SAFE001**](docs/RULES.md#safe001-unsafe-operations-ban) | `passes/unsafeban` | `unsafe.Pointer`/`Add`/`Slice`/`String*` (however `unsafe` is imported, dot imports included), cross-package `unsafe.Pointer` exposure (via aliases, functions, maps, or interfaces), cgo, `//go:linkname`, assembly functions without Go body, `reflect.Value.Set*`/`UnsafeAddr`/`UnsafePointer`, `reflect.NewAt`, calls through reflection (`reflect.Value.Call`/`CallSlice`/`MethodByName`), raw `syscall.Syscall*`/`RawSyscall*`; also in the files build constraints exclude from the package |
| [**SAFE002**](docs/RULES.md#safe002-unowned-value-crossing-boundary) | `passes/ownership` | A value crossing to another goroutine is not owned: it may alias a parameter, a package variable, or a result the callee may still reference |
| [**SAFE003**](docs/RULES.md#safe003-use-after-move) | `passes/ownership` | A value is used after it was moved via channel send, goroutine spawn, `//gosree:iso` call, or publication into a concurrent container (`atomic.Pointer[T].Store`, `atomic.Value.Store`, `sync.Map.Store`, `sync.Pool.Put`, `context.WithValue`); `SAFE003-forkjoin` category marks uses reached only after a channel receive, `select`, `WaitGroup.Wait` or `Lock` that is not a [join](docs/CONCURRENCY_MODEL.md#3-fork-join-synchronization-recovery) for that move |
| [**SAFE004**](docs/RULES.md#safe004-moved-value-escapes-elsewhere) | `passes/ownership` | A moved value also escapes elsewhere (stored in a package variable, kept by a callee, returned) |
| [**SAFE005**](docs/RULES.md#safe005-deep-immutability-violation) | `passes/ownership` | A `//gosree:imm` type is malformed, written after its composite literal, or modified after loading from a concurrent container (`atomic.Pointer[T].Load`, `sync.Map.Load`) |
| [**SAFE006**](docs/RULES.md#safe006-package-global-mutation) | `passes/ownership` | A package variable is written outside initialisation and is not `//gosree:guarded_by`; reported once at the declaration, with each write as a related position. A write to another package's variable is reported where it is written |
| [**SAFE007**](docs/RULES.md#safe007-malformed-directive) | `internal/annot` + `internal/annot/stale` | A malformed `//gosree:` directive, a comment that reads as one but is not (`// gosree:iso p`), a `//gosree:holds` function that unlocks its mutex, an invalid `guarded_by` declaration, or a stale `//gosree:unsafe` escape hatch (reported by `safestale` by default) |
| [**SAFE008**](docs/RULES.md#safe008-self-racing-handler-writes) | `passes/ownership` | A handler (a callback that runs concurrently with itself) writes memory it shares with its other invocations: what it captured, or its receiver |
| [**SAFE009**](docs/RULES.md#safe009-guarded-memory-access-violation) | `passes/ownership` | `//gosree:guarded_by` memory is accessed without its mutex held, a `//gosree:holds` function is called without it, or a value read from guarded memory leaves the lock |
| [**SAFE010**](docs/RULES.md#safe010-atomic-discipline-violation) | `passes/ownership` | Plain read or write of memory that is also written through `sync/atomic` outside initialisation |
| [**SAFE011**](docs/RULES.md#safe011-broken-interface-promise) | `passes/ownership` | A value gets into an interface type with a `//gosree:noescape` method, and its own method is not seen to keep that promise |
| [**BORROW001**](docs/RULES.md#borrow001-second-class-borrow-storage-violation) | `passes/borrow` | Second-class borrow stored in a struct field, package global variable (including package-level function literals), or sent on a channel (transient stack structs excepted) |
| [**BORROW002**](docs/RULES.md#borrow002-conflicting-borrows) | `passes/borrow` | Conflicting simultaneous mutable borrows or mutable-immutable aliasing (NLL flow-sensitive across same-line statements, loop back-edges, and backward-goto loops) |
| [**BORROW003**](docs/RULES.md#borrow003-owner-mutation-during-active-borrow) | `passes/borrow` | Owner variable mutated or moved while an active second-class borrow exists |
| [**BORROW004**](docs/RULES.md#borrow004-dangling-stack-reference-return) | `passes/borrow` | Function returns reference or pointer to local stack-allocated variable |
| [**CAP003**](docs/RULES.md#cap003-stack-scoped-borrow-concurrency-escape) | `passes/ownership` | Stack-scoped borrow (`\mub` or `\rob`) crosses goroutine boundary via channel send, `go` closure capture, or `go` argument |
| [**ERR001**](docs/RULES.md#err001-must-use-error-return-discarded) | `passes/errcheck` + `rust/gosree-errsolve` | Error return silently discarded as statement, `go`, or `defer` (`#[must_use]` discipline) |
| [**ERR002**](docs/RULES.md#err002-unchecked-companion-result-unwrap) | `passes/errcheck` + `rust/gosree-errsolve` | `(T, error)` companion value used after `_` discard or before proving `err == nil` |
| [**ERR003**](docs/RULES.md#err003-shadowed-overwritten-or-inverted-error) | `passes/errcheck` + `rust/gosree-errsolve` | Error lost via inner `err :=` shadow, unread overwrite, or `if err != nil { return nil }` |
| [**ERR004**](docs/RULES.md#err004-typed-nil-concrete-error-interface-boxing) | `passes/errcheck` + `rust/gosree-errsolve` | Concrete `*T` error pointer that may be `nil` boxed into an `error` interface |
| [**ERR005**](docs/RULES.md#err005-writable-resource-close-error-discarded) | `passes/errcheck` + `rust/gosree-errsolve` | `Close()` / `defer f.Close()` on writable or written resource discards flush error |
| [**SYNC001**](docs/RULES.md#sync001-concurrent-channel-send-or-close-violation) | `passes/syncproto` | Concurrent channel send-vs-close or double-close across goroutines or helper callees |
| [**SYNC002**](docs/RULES.md#sync002-non-copyable-sync-primitive-overwrite-or-copy) | `passes/syncproto` | Overwrite or by-value copy of a shared non-copyable `sync` or `sync/atomic` primitive, or a receiver or parameter that is one by value |
| [**SYNC003**](docs/RULES.md#sync003-waitgroup-add-racing-with-wait) | `passes/syncproto` | `sync.WaitGroup.Add` called in a child goroutine concurrently with `Wait` without a synchronization barrier, or `Done` on a local `WaitGroup` that nothing calls `Add` on |
| [**SYNC004**](docs/RULES.md#sync004-mutex-locked-twice-or-unlocked-when-not-locked) | `passes/syncproto` | `Lock` of a `sync.Mutex` or `sync.RWMutex` that the function already holds, or `Unlock` of one that is certainly not locked |

---

## Second-Class Borrows & Non-Lexical Lifetimes (NLL)

Unlike Rust, where references are first-class and require explicit lifetime annotations on types and functions (`struct View<'a>`, `fn foo<'a>(x: &'a T)`), GoSree models references as **second-class values**:
- They can be passed to functions and used locally.
- They **cannot be stored into heap structs or package globals** (`BORROW001`), with an exception for transient stack structs that never escape the local activation frame.
- Because borrows never escape the stack frame, **all lifetimes are local and inferred automatically** using Non-Lexical Lifetimes (NLL) on the SSA CFG:
  - **Same-line precision:** Distinguishes sequential loans on the same source line.
  - **Loop-carried tracking:** Accurately detects active borrow conflicts carried across loop iterations and back-edges.
  - **Backward `goto` jumps:** Flow-sensitive reachability correctly propagates active loan sets across backward jumps.
  - **Package-level function literals:** Borrow storage rules cover anonymous functions declared at package level.

```mermaid
flowchart TD
    Alloc["x := 42 (Owner Allocation)"] --> Borrow1["b1 := &x //gosree:mut (Borrow 1 Starts)"]
    Borrow1 --> Use1["*b1 = 100 (Last Use of b1)"]
    Use1 --> KillPoint["=== NLL Kill Point: b1 Lifetime Expires ==="]
    KillPoint --> Borrow2["b2 := &x //gosree:mut (Borrow 2 Permitted - No Conflict!)"]
    Borrow2 --> Use2["*b2 = 200 (Last Use of b2)"]
```

```go
func SequentialBorrows() {
    x := 10
    b1 := &x //gosree:mut
    *b1 = 20 // Last use of b1 (lifetime expires here)

    b2 := &x //gosree:mut // OK: b1 is dead under NLL
    *b2 = 30
}
```

| Existing Active Borrow | Attempted New Borrow | Allowed? | Diagnostic |
|---|---|---|---|
| None | `&T` (`\rob`) or `&mut T` (`\mub`) | **Yes** | — |
| `&T` (`\rob`) | `&T` (`\rob`) | **Yes** (Multiple readers) | — |
| `&T` (`\rob`) | `&mut T` (`\mub`) | **No** (Mutable-immutable aliasing) | `BORROW002` |
| `&mut T` (`\mub`) | `&T` (`\rob`) or `&mut T` (`\mub`) | **No** (Exclusive mutable access required) | `BORROW002` |
| `&T` (`\rob`) or `&mut T` (`\mub`) | Direct write or move of owner `x` | **No** (Owner invalidation while borrowed) | `BORROW003` |

---

## Concurrency Boundaries & Capabilities

### Why only goroutine boundaries

In a garbage-collected Go program, use-after-free and out-of-bounds access cannot happen unless memory is corrupted by a **data race**: a torn write to a two-word interface or slice header can pair a type with the wrong pointer. So GoSree checks ownership where a value crosses to another goroutine: a `go` statement (its arguments and the closure it starts), a callback handed to a function that runs it on another goroutine (`time.AfterFunc`, `context.AfterFunc`, `sync.WaitGroup.Go`, `errgroup.Group.Go`/`TryGo`, `net/http` handler registration, or any function whose `FuncFact.Spawns` summary marks a callback parameter as spawned), a channel send, an argument for a `//gosree:iso` parameter, and **standard-library concurrent container publication** (`sync/atomic.Pointer[T]`, `sync/atomic.Value`, `sync.Map`, `sync.Pool`, and `context.WithValue` via `capContracts` in [`passes/ownership/contracts.go`](passes/ownership/contracts.go)). A closure's captured variables cross only when the closure itself does. Inside one goroutine, ordinary Go aliasing is left alone (unless opted into second-class borrows).

For concurrent containers, storing or publishing non-shareable values consumes ownership (move semantics, `SAFE003`), while loading memory out of them returns read-only immutable capabilities (`\imm`, `SAFE005` on mutation), eliminating publication races and torn-header memory corruption without runtime overhead.

The standard-library callback functions are a curated table in [`internal/spawners`](internal/spawners/spawners.go) (consumed by [`passes/ownership/spawn.go`](passes/ownership/spawn.go)), an assumption about each callee like the type overrides. A function that runs its callback before returning (`sync.Once.Do`, `testing.T.Run` without `Parallel`, `slices.SortFunc`) is an ordinary call. An HTTP handler runs on every request's goroutine, concurrently with itself, so it never owns what it captured (moving a capture on is `SAFE002`), never hands anything back, and must not write memory it shares with its other invocations (`SAFE008`).

```mermaid
stateDiagram-v2
    [*] --> Unowned: Parameter / Callee / Package Var
    [*] --> Owned_Iso: Fresh Allocation / Channel Recv / //gosree:iso Param

    state Owned_Iso {
        [*] --> Active: Single Owner
        Active --> Moved: Channel Send (ch <- x) / go worker(x)
        Moved --> Active: Fork-Join Sync (wg.Wait / channel join)
    }

    state Deeply_Immutable_Imm {
        [*] --> Frozen: Verified transitive pointer-free or //gosree:imm
        Frozen --> Shared: Free goroutine & channel sharing without lock
    }

    state Stack_Scoped_Borrow {
        [*] --> StackConfined: Local activation frame
        StackConfined --> Rejected: Crosses goroutine (go / chan) [CAP003]
    }
```

---

### SAFE008: handlers racing with themselves

Two requests can run the same handler at once, and the code that registered it cannot see that race, so the transfer rules do not catch it. `SAFE008` starts from what every invocation shares (a closure's captured variables, a method value's receiver, a `Handler` value's `ServeHTTP` receiver) and follows it through field, index, slice, conversion and load steps to any store, map update, or `delete`/`clear`/`copy`/`append` into it. A builtin that only reads (`len`, `cap`) is not a finding. It follows the shared memory into functions of this package the handler calls and into closures it calls directly. At a static call into another package it reads the callee's summary instead: passing shared memory to a parameter the callee may write (`h.cache.Set(k, v)`, `sort.Ints(s)`) is a finding, worded "passed to `F`, which may write it". When GoSree has no summary for the callee (no Go body), the finding says "(summary unavailable)". Passing shared non-shareable unguarded memory to an interface method (`h.store.Put(...)`) is also reported as `SAFE008`, and so is passing it to a function value unless every function the value may be is in sight; those are then followed like functions called by name. It stops at:
- goroutines the handler starts, which the transfer rules check;
- handler values it cannot resolve to a body.

There is no exemption by type for a direct write: `s.count++` on an `int` races. An argument of a shareable type (a mutex, an atomic, an imm value) is exempt at a call, so `h.mu.Lock()` and `h.count.Add(1)` are never reported, and neither are the functions of `sync/atomic`: atomic accesses are synchronised, not writes. A write under a lock is reported unless the memory is `//gosree:guarded_by`; then `SAFE009` checks it instead. Two narrow kinds of writes need no directive: what the `Do` of a `sync.Once` runs, when the Once is held by value and everything else that uses the memory comes after its `Do`, and what a function literal writes to a field under a mutex, when every use of the field in the package holds that mutex and is direct, so that no map, slice or pointer read from it is passed on, stored or returned ([`docs/RULES.md`](docs/RULES.md#safe008-self-racing-handler-writes)). A `//gosree:unsafe(SAFE008) <reason>` mutes only findings at its own position (#109): on a write it mutes that write, and on a handler registration it covers only writes inside a function literal written directly in that registration statement (not writes in a handler declared elsewhere). Any muted finding of a handler counts that registration as a suppressed transfer. One finding is reported per source line.

---

### SAFE009: guarded memory

A field, package variable or local variable annotated `//gosree:guarded_by mu` may be read only while `mu` is held (`RLock` is enough for a `sync.RWMutex`), and written only while it is locked. A function marked `//gosree:holds mu` may be called only with `mu` held, and must not unlock it (`SAFE007`). Nothing non-shareable read from guarded memory may leave the lock. That covers being returned, sent, stored outside memory the same mutex guards, handed to a goroutine or callback, or passed to a function whose summary says it may keep it.

"Held" is a forward must-analysis over each function's control-flow graph:
- **Identity:** a mutex is identified by its path, a root SSA value plus field steps. A load is a step only from a variable assigned once before the load.
- **Lock operations:** `Lock`/`RLock` add a path and `Unlock`/`RUnlock` remove it. A `TryLock`/`TryRLock` adds it on the branch where it succeeded (including across boolean negations, single-store local boolean variables `ok := mu.TryLock(); if ok`, and boolean constant comparisons). It does so at every test of the result, also at one after the `Unlock`, so an access there (`if ok { mu.Unlock() }; if ok { n++ }`) is not reported unless a call between that test and the access makes GoSree forget the lock. A deferred `Unlock` changes nothing until return.
- **Calls:** a function of this package releases the parameter mutexes it unlocks, and acquires the parameter and captured mutexes it holds at every return after its deferred calls have run (both summarised via `FuncFact.Acquires`). A helper that locks for its caller, `func lock(mu *sync.Mutex) { mu.Lock() }`, leaves `mu` held after the call; one that locks on some paths only acquires nothing. Any call into another package, interface method or dynamic call releases every mutex in what it receives (unless re-established by `FuncFact.Acquires`), including through `fmt.Println(c)`'s variadic slice. A builtin (`append`, `len`, `copy`) counts as such a call too, except for the package mutexes of the next item.
- **Package mutexes at a builtin:** a builtin unlocks nothing, but forgetting the locks there is what reports some accesses after an unlock that GoSree does not see, such as `gmp.Unlock()` with `var gmp = &mu`. So a package mutex stays held across a builtin only when no such unlock can exist. It must be unexported, or a field of an unexported struct variable, or an exported mutex that guards nothing but exported package variables (their importers can hold no other); for the last, in its own package or an importer, that package may also unlock no mutex that it does not name (`p.Unlock()` with a `p *sync.Mutex`, `l.Unlock()` with a `sync.Locker`), and an unlock through another name in a third package is not seen. In an importer the package that declares the mutex may also not unlock it in a method or a function value that has not locked it there, nor return its address or keep it in anything but a package variable, since the importer could not tell that a call unlocks it. The package may only call the mutex's own methods on it by name: it never takes its address, or that of the struct it is in, for anything else (a pointer method of the struct does), never uses `mu.Unlock` as a value and never assigns over it. Every `Unlock` must follow a `Lock` in the same function (a closure is its own function) on every path, none may follow a deferred one, and a deferred one must be registered on every path to a return that still holds the mutex. No result of a `TryLock` may be tested where an `Unlock` of the same mutex can come between the two, even if the conditions rule that out. The package must not import `unsafe` or `C` and must have no function without a Go body. For any other package mutex, `nums = append(nums, x)` between its `Lock` and `Unlock` is still reported, although it is correct: for example when an `unlock()` helper, `defer func() { mu.Unlock() }()` or `t.Cleanup(mu.Unlock)` is used on it anywhere in the package. An unlock through another name with no builtin or unknown call after it is not seen. Neither is one made by another package that reaches an unexported variable with `//go:linkname`. A mutex that stays held can also make a new report: a return that leaves it locked while another path unlocks it, where the builtin used to hide that. The paths are read without relating their conditions, so such a return may be one that never runs.
- **Uses that run later:** an access is checked against the locks held where it is written, and so is the read that gives a deferred call its arguments. In `mu.Lock(); println(); defer delete(m, k); mu.Unlock()` the read of `m` is locked, but the `delete` runs after the `Unlock`. This is reported only where forgetting the lock at a builtin (or another unknown call) between the `Lock` and the read shows it, also for a package mutex that the previous item keeps held: at the read of guarded memory that a deferred call, a `go` statement or a closure uses when it may run without the mutex. A deferred call may if it is registered where the mutex is not held, or if an `Unlock` of the mutex in the same function can come after it is registered, even if a later `Lock` follows. The memory is followed through assignments and calls inside one function, where a closure is its own, without regard to their order. For a mutex that is kept held, other uses written after the `Unlock` are not part of this: `x := nums; mu.Unlock(); x[0] = 1` is reported at `x[0]`, but a plain read there (`for range x {}`) is not reported. Nor is a write through a local copy of the container: after `for k, v := range users { snap[k] = v }` under the lock, `snap[k]["x"]++` after the `Unlock` writes a map that `users` still holds, and is not reported. With no such call before the read nothing is reported (`mu.Lock(); defer delete(m, k); mu.Unlock()`), nor after a builtin for a mutex in a field of a local or a parameter, which is not forgotten there. Put such a use in a closure that locks the mutex, `defer func() { mu.Lock(); defer mu.Unlock(); delete(m, k) }()`.
- **Closures:** a closure called in place starts with its caller's locks. Any other function starts with none, plus its `//gosree:holds`.
- **Locals:** a guarded local is a cell: its `Alloc` in the declaring function and, in each closure that captures it, the free variable bound to it. Its mutex is found the same way, so a goroutine that locks its captured `mu` holds the guard of its captured `x`. A closure that does not capture `mu` cannot hold it. A guarded local is not moved by the goroutines that capture it (no `SAFE003`), because `SAFE009` checks every access to it instead.

Exempt: package variables during initialisation; a guarded local in its own function until a closure captures it or its address goes anywhere but a direct load or store; and an object this function allocated that nothing else can see yet (a constructor filling it in before it is returned, stored or moved).

---

## Annotations & Marker Types

### Comment Directives (`//gosree:`)
```go
//gosree:iso j          // on a func: j is owned; passing an argument to it moves the argument
func forward(ch chan *Job, j *Job) { ch <- j }

//gosree:imm            // on a struct: deeply immutable, so it may be shared freely
type Config struct{ name string; port int }

//gosree:mub p          // on a func: parameter p is a mutable second-class borrow (&mut T)
func update(p *int) { *p++ }

//gosree:rob p          // on a func: parameter p is a read-only second-class borrow (&T)
func read(p *int) int { return *p }

//gosree:frozen         // on a func: what it returns is new, and nothing may write it afterwards
func NewConfig() *Config { return &Config{name: "a"} }

//gosree:unsafe(SAFE003) <reason> // mutes the named rules in the next statement, or the whole function from its doc comment

type Server struct {
	mu   sync.Mutex
	hits map[string]int //gosree:guarded_by mu   // every access must hold mu
}

//gosree:holds mu         // on a func: its callers must hold mu (a receiver field or package variable)
func (s *Server) evictLocked() { clear(s.hits) }
```

### Generic Marker Types (`cap`)
```go
import "github.com/bharathvbcr/gosree/cap"

type Item struct{ Val int }

func Increment(item cap.Mut[Item]) {
    item.Val++
}

func Read(item cap.Ref[Item]) int {
    return item.Val
}

func main() {
    x := Item{Val: 10}
    b := cap.BorrowMut(&x)
    Increment(b)
}
```

`//gosree:guarded_by mu` goes on an unexported struct field (`mu` is a field of the same struct; an embedded mutex is named `Mutex`), on a package variable (`mu` is a package variable), or on a local variable declared with `var` or `:=` (`mu` is a variable in scope there: a local of this or an enclosing function, or a package variable). By default it guards every name the declaration introduces, or selective names when listed (`//gosree:guarded_by mu x, y`); a `:=` that redeclares an existing name is rejected. The mutex is a `sync.Mutex` or `sync.RWMutex` held by value. Pointers to mutexes, `sync.Locker` values and exported fields are rejected as `SAFE007`. These are checked claims, like `imm` and `iso`, so they count toward neither the hatch ratio nor the override budget. `SAFE009` enforces them, and a write to a guarded package variable, or to a guarded field of one, is exempt from `SAFE006`.

```go
var mu sync.Mutex
x := 0 //gosree:guarded_by mu
go func() { mu.Lock(); x++; mu.Unlock() }()
mu.Lock(); x++; mu.Unlock()
```

To share a struct between goroutines, make it `//gosree:imm` and guard its mutable fields. An imm type's guarded fields may have any type, and `SAFE005` leaves them to `SAFE009`. Every other field still never changes after the composite literal, so a `*Server` holding a guarded map can be captured by every handler:

```go
//gosree:imm
type Server struct {
	name string
	mu   sync.Mutex
	hits map[string]int //gosree:guarded_by mu
}
```

Guarding a field of a type that is not imm does not make it shareable: moving it to another goroutine is still `SAFE002`/`003`.

A `//gosree:unsafe(<RULE>) <reason>` is strictly local to its own position (#109): a hatch on a transfer (a `go` statement, a send, a call to a `//gosree:iso` parameter) mutes only the named rules reported at that transfer (`SAFE002` or `SAFE004`), not downstream `SAFE003` uses after it. Each later use requires its own hatch at the use site, and any muted finding caused by a transfer counts that transfer once in `SuppressedTransfers`.

An owned value is one that starts as a fresh allocation (`&T{}`, `new`, `make`), a value received from a channel, a `//gosree:iso` parameter, or the result of a function whose summary says it returns fresh memory. It stays owned while nothing outside its own object graph points into it.

<!-- gosree:begin readme-shareable-overrides -->
Shareable without ownership: pointer-free values, strings, channels, verified imm types and pointers to them, and the 30 active entries in the curated override table ([`internal/kinds/kinds.go`](internal/kinds/kinds.go)): `error`, `*log.Logger`, `*log/slog.JSONHandler`, `*log/slog.Logger`, `*log/slog.TextHandler`, `reflect.Type`, `*regexp.Regexp`, `*sync.Cond`, `*sync.Counter`, `*sync.Map`, `*sync.Mutex`, `*sync.Once`, `*sync.Pool`, `*sync.RWMutex`, `*sync.WaitGroup`, `*sync/atomic.Bool`, `*sync/atomic.Int32`, `*sync/atomic.Int64`, `*sync/atomic.Pointer`, `*sync/atomic.Uint32`, `*sync/atomic.Uint64`, `*sync/atomic.Uintptr`, `*sync/atomic.Value`, `*testing.B`, `*testing.F`, `*testing.T`, `testing.TB`, `*time.Location`, `time.Time`, `unique.Handle`. Each override is an **assumption, not a proof**. The `error` entry is the weakest one: it rests on the convention that errors are not mutated after creation.
<!-- gosree:end readme-shareable-overrides -->

A second table, [`internal/kinds/funcs.go`](internal/kinds/funcs.go), replaces the summary of a function of another package with an assumption, keyed by `types.Func.FullName`. Five entries say that a result is fresh: `context.WithCancel` and `context.WithTimeout` (a `CancelFunc` is documented safe to call from any goroutine), `io.ReadAll`, `encoding/json.Marshal` and `os/exec.Command`. Fourteen are for functions that end in code without a Go body, which would otherwise count as keeping what it gets: `Compare`, `Contains`, `Index`, `IndexByte`, `Join`, `LastIndex`, `LastIndexByte` (these two from Go 1.28) and `Repeat` of `bytes`, `time.NewTimer` and `time.NewTicker`, and `Stop` and `Reset` of what those return. An entry states every flag and asserts only what its reason supports, so the first four keep their arguments leaked and written. The call tables (spawners, lock operations, function overrides) are checked by one resolver: when GoSree analyses the package an entry belongs to, the entry must name a function of it with matching arity, or the analysis fails. `TestCallTablesResolve` runs the same check on the current toolchain for every package but `golang.org/x/sync/errgroup`, which this module does not depend on; its entries are checked only when GoSree analyses a program that imports it. `TestOverrideBudget` fails once type overrides, function overrides, spawners and iterators together exceed 100 entries; today they hold 80 (30 + 19 + 14 + 17). Lock operations and `sync/atomic` define what a lock or a synchronised write is, rather than vouching for a callee, so they are not counted.

---

## How it works

- **Alias analysis:** per-function Steensgaard unification over SSA (`golang.org/x/tools/go/ssa`). It is flow-insensitive and field-insensitive on purpose: it reports too much and never too little. Only the move-kill (a use after a move unless the value is redefined first) is flow-sensitive.
- **Summaries:** each function gets a summary saying which arguments it may retain or share, which it may write, which arguments and results it links, whether it returns fresh memory, which locks it acquires, and which callback parameters it spawns. Summaries are computed to a greatest fixpoint within a package and exported as analysis facts (`FuncFact`) for exported functions, so they cross package boundaries. A fact also says which arguments the function hands to a function, or to a method of an interface, that it is given, and what goroutines it starts do with its arguments ([`forwarded.go`](passes/ownership/forwarded.go), [`handover.go`](passes/ownership/handover.go)), so that a use of `j` after `lib.Apply(start, j)` is seen to race with the goroutine that `start` runs. Such a use is left out only where it is seen not to race; in doubt it is reported. That includes the standard library: `(*bytes.Buffer).WriteString` is shown not to retain its receiver. Functions without bodies, interface calls and wrappers are treated as retaining and writing everything. A call through a function value is the call of its targets when every function the value may be is in sight (it is followed back through variables, fields, parameters whose callers are all in the package, unexported package variables whose address is not handed on, and results): an argument is moved, kept or written if one of the targets does that with it. Where the targets are not all in sight the call retains and writes everything.
  - **Writes:** an argument is written when a write lies on its forward pointee chain: the memory it points to, and what that points to. Containers that point into it do not count, so `fmt.Println(p)`, which puts `p` in a variadic slice, does not write `p`. A write to guarded memory is left to `SAFE009`.
  - **Links:** a function that joins two arguments' memory (`root.Add(child)`) or returns memory of one (`root.First()`) links them instead of leaking them. The caller joins the same memory, at the pointer depth where the callee joined it, so two owned arguments stay owned as one region, and a foreign one makes the other foreign. A copy (`cp := *c; return &cp`) is linked one pointer down, so writing the copy is not writing `c`.
- **Error-discipline lattice (`passes/errcheck` + `rust/gosree-errsolve` via Gusset):** `safeerr` lowers package SSA CFGs into a compact binary wire frame and solves a product of five monotone lattices (`Origin`, `NilVal`, `ErrVar`, `Writable`, `ErrLink`; see [docs/ERROR_DISCIPLINE.md](docs/ERROR_DISCIPLINE.md#23-what-the-solver-tracks)) + intra-package concrete-error callgraph fixpoint in Rust (`#![forbid(unsafe_code)]` inside `rust/gosree-errsolve`, linked into Go via `rust/gusset-engine` and `github.com/bharathvbcr/gusset` with panic-firewall isolation, `Counting<System>` Rust heap telemetry, and a bit-exact pure-Go reference oracle in `internal/gusseterr`). `BenchmarkSolvePackageAB` ([recorded output](docs/benchmarks/solver-ab-2026-12-27.txt), median of 6 runs with `benchstat`) measures both engines on generated packages. The report was recorded with gusset `58c8f30`, before the move to `Handle.CallBytes`, so it does not describe the current transport. `EndToEndSolve` is the path `safeerr` uses. There, on the 200-function package, the Rust engine takes 5.61 ms (± 1%) against 8.43 ms (± 7%) for the oracle (1.50× faster) and allocates 433,300 B on the Go heap in 14 allocations against 4,150,868 B in 80,600 (9.6× fewer bytes). On 50 functions it takes 1.42 ms (± 8%) against 1.58 ms (± 3%). At all eight sizes up to 28 functions the oracle is faster, for example 165 µs against 225 µs on 10 functions.
- **Escape information comes from summaries, not from the compiler.** Standard-library functions get the same summary facts as every other package, which gives one mechanism and no parsing of compiler output. An escape oracle test in [`passes/ownership/escape_oracle_test.go`](passes/ownership/escape_oracle_test.go) checks the summaries against `go build -gcflags=-m=2`.

External dependencies are `golang.org/x/tools` and `github.com/bharathvbcr/gusset` (in-process Go↔Rust bridge).

---

## Fork-join

A goroutine can hand back what it was given. A move made by `go F(...)` ends at a **join**: a parent instruction after which `F` provably no longer touches the moved memory. A use the parent reaches only through joins is not a use after the move ([`passes/ownership/forkjoin.go`](passes/ownership/forkjoin.go)).

```mermaid
sequenceDiagram
    participant Parent as Parent Goroutine
    participant Child as Spawned Goroutine (go func)

    Parent->>Parent: x := 0
    Parent->>Parent: wg.Add(1)
    Parent->>Child: spawn go func() capturing x
    Note over Parent: x is MOVED (Access here is SAFE003)
    Child->>Child: x = 1
    Child-->>Parent: wg.Done()
    Parent->>Parent: wg.Wait() (JOIN POINT)
    Note over Parent: x OWNERSHIP RESTORED
    Parent->>Parent: use(x) (ACCEPTED - Valid access)
```

```go
x := 0
var wg sync.WaitGroup
wg.Add(1)
go func() { x = 1; wg.Done() }()
wg.Wait()
use(x) // accepted: the goroutine joined at Wait
```

A join needs all of these:

- **The goroutine is started once.** `F` is a function literal whose closure value only that `go` statement uses, and the `go` statement is not inside a loop.
- **The release follows the last use.** No instruction of `F` that touches the moved memory can run after any of `F`'s releases. Deferred calls count as running at exit: after every plain release, and after a deferred release when they were registered before it (defers run last-in, first-out). "Touches" uses `F`'s own alias graph, so a closure over the memory built before the release and called after it counts.
- **Nothing else keeps it.** `F` does not move the memory on (no `go`, send or `//gosree:iso` argument) and does not let it escape. Escape comes from the callee summaries, so this is only as precise as they are. A callback over the memory handed to `time.AfterFunc` is itself a move, and one handed to `runtime.SetFinalizer` is caught because its summary marks it as retained (a case covers `AfterFunc`; `TestRaceFin` in the corpus covers `SetFinalizer`).
- **The sync object is local and fully visible.** It is one of:
  - **A channel the parent makes**, captured by `F`, whose only sends and closes anywhere are in `F` (a send, a `select` send case, `close`, `defer close`). Everything else may only receive from it or take `len`/`cap`. The join is a plain receive in the parent: `<-c`, `v, ok := <-c` or the exit of `for range c`. By the Go memory model, a send or close is synchronised before the receive that observes it, and `F` is the only sender.
  - **A `sync.WaitGroup` local to the parent**, used only through `Add`, `Done` and `Wait`. Every `Add` is in the parent, adds a positive constant, is not in a loop, and dominates every `go` statement whose goroutine calls `Done`. Each such goroutine is started once and calls `Done` at most once on any path. The `Add`s sum to the number of those goroutines. The join is `Wait` in the parent. Under those conditions `Wait` returns only after every `Done`, `F`'s included.
  - **The receiver of `WaitGroup.Go` or `errgroup.Group.Go`/`TryGo`** that started `F`. The join is `Wait` on that same value in the parent, since `Wait` returns only after every function started on it has returned. No release check is needed (`F` returns after its last touch), and the join holds in a loop too, since one `Wait` covers every function started before it.

A function that starts its callback, and one that waits, count like `WaitGroup.Go` and `Wait` ([`passes/ownership/wrapper.go`](passes/ownership/wrapper.go), carried across packages by `FuncFact`):

```go
func (s *Server) Go(f func())     { s.wg.Go(f) }
func (s *Server) Shutdown() error { s.wg.Wait(); return nil }

s.Go(func() { n++ })
_ = s.Shutdown()
n++ // accepted
```

- **The starter** does nothing with the callback but run it on one goroutine, once in a call: it hands it to `WaitGroup.Go`, `errgroup.Group.Go` or another such function, or calls it in a goroutine before that calls `Done`, after an `Add` in the function itself.
- **The waiter** calls `Wait` before every return. One that waits only on some paths, in a goroutine, or with a deferred call that may recover does not count.
- **The WaitGroup's count can be relied on.** It is a local of the caller and the rules above hold for it, with the call of a starter as a balanced use; or it is an unexported field, each function of the package that declares it calls `Done` only for its own `Add`, and neither that package nor the caller's overwrites or copies the whole struct (`*s = Server{}`, `clear(servers)`, or a generic function given `Server` as a type argument). Both calls are on the same value.
- **Neither does anything else that could use the moved memory** ([`plain.go`](passes/ownership/plain.go)). With what it is given it only uses the group and locks, values that are safe to share, and unexported fields that hold such a value (a counter, a flag, an `error`, a `chan struct{}`). It calls no other function value and no interface method, so none of a `context.Context`. One that runs a hook it is given, starts a second callback or reads data of its caller counts as neither, and a use after the wait is reported, also where that extra work is harmless. Not looked at is what it reaches otherwise, so a race there is missed: through a package variable, a `sync.Map`, the handler of a logger, an `atomic.Pointer`, or a channel of pointers in a struct; and that a third package overwrites the group, or any package an `errgroup.Group`.

`F` is started by a `go` statement or by a one-shot callback function (`time.AfterFunc`, `WaitGroup.Go` and the others in `internal/spawners`). An HTTP handler never joins.

Accepted shapes (each has an `analysistest` case in `testdata/src/moves/forkjoin.go`): `Done` after the last write, `defer wg.Done()`, one `Add(2)` covering two goroutines, send handshake, `close` with a comma-ok receive, `for range c`, `x = <-c` with the goroutine doing `c <- x`, a `select` send as the release, and a pointer passed as a `go` argument rather than captured. In `testdata/src/callbacks/callbacks.go`: `Wait` after `WaitGroup.Go` and after `errgroup.Group.Go`, and a `time.AfterFunc` callback that closes a channel the parent receives from. Rejected there: `Wait` on a different WaitGroup, and a callback that keeps the memory in a package variable.

Still reported as `SAFE003-forkjoin`. Every item has a case, except `sync.Cond`, channels held in struct fields and WaitGroups in exported ones:

- `Done` before the goroutine's last write, or a write in a defer registered before `defer wg.Done()`
- `Wait` on a different WaitGroup, `Add` inside the goroutine, `Add` totals that do not match the number of `Done` goroutines, and WaitGroup reuse across several `Add`/`Wait` rounds
- several goroutines sending on one channel, or a parent that also sends on it
- a channel that is a parameter or is passed to a function. Fields, conversions and any other use of the channel or WaitGroup are rejected the same way: the rule accepts only the operations listed above.
- a goroutine that moves the memory on, calls a closure over it after its release, or hands such a closure to a callback API (`time.AfterFunc`)
- `go` statements and callbacks in a loop, except for the `Wait` join above, and closure values started twice (these are also plain `SAFE003`)
- `select` receive cases as joins, mutex and `sync.Cond` hand-offs, and `go f(x)` with a named function

Two assumptions remain. The memory-model facts above are taken from the Go specification, not re-derived. And a deferred use registered *before* a move is still reported even when every path joins, because a panic between the move and the join would run it early.

---

## Measured on the Go race detector's corpus

<!-- gosree:begin readme-corpus-analyzers -->
`go run ./cmd/gosree-corpus -out build` copies `$GOROOT/src/runtime/race/testdata` into `build/` (never committed), runs the 5 corpus analyzers (`annot`, `unsafeban`, `ownership`, `syncproto`, and `stale`) over it unannotated, and writes `build/corpus-report.json`. It then scores a second copy carrying the `//gosree:guarded_by` directives listed in [`annotations.go`](cmd/gosree-corpus/annotations.go) and writes `build/corpus-report-annotated.json` ([below](#the-annotated-copy)). A test function counts as flagged if the analyzer reports anything in it or in a same-package function it calls. A finding also counts where its related positions are, so a declaration-site `SAFE006` counts for the functions whose writes make the variable mutable.
<!-- gosree:end readme-corpus-analyzers -->

go1.27.3, 22 of 24 files. Skipped: `cgo_test.go` imports `internal/testenv` and `synctest_test.go` imports `internal/synctest`; neither can build outside GOROOT.

| | With container contracts (`87e48f5`) | Predicted before that run | Writes, overrides, links | Predicted before that run | SAFE006 at the declaration | Predicted before that run | With callbacks | Predicted before that run | With fork-join | Predicted before that run | MVP (`b42b26c`) | Predicted before the MVP run |
|---|---|---|---|---|---|---|---|---|---|---|---|---|
| `TestRace*` flagged | 229 / 234 (97.9%) | not predicted | 229 / 234 (97.9%) | 229, unchanged | 229 / 234 (97.9%) | 229 (needs related positions) | 229 / 234 (97.9%) | 229 | 228 / 234 (97.4%) | 228, unchanged | 228 / 234 (97.4%) | at least 85% |
| `TestNoRace*` clean | 37 / 129 (28.7%) | not predicted | 36 / 129 (27.9%) | 36, unchanged | 36 / 129 (27.9%) | at most 38; the design review said 38 | 38 / 129 (29.5%) | 38 | 40 / 129 (31.0%) | 40 | 30 / 129 (23.3%) | 15 to 40% |
| `TestNoRace*` flagged only for fork-join | 7 | not predicted | 7 | 7 | 7 | 7 | 7 | 7 | 7 | 7 | 17 | expected to dominate the misses; **it did not** |

The container-contracts column was measured at `6b12630`, the commit that ends that work. One test moved: `TestNoRacePool` lost its `SAFE003` and is clean, because the `sync.Pool` contract (`passes/ownership/contracts.go`) treats `Get`'s result as freshly owned by the caller, like a channel receive: `x = p.Get().([]byte)` after `p.Put(x)` is a new value, not a use of the one put back. No `TestRace*` test changed, in either copy.

The writes bit, the function overrides and argument linking left the counts where they were, as predicted, but six tests changed categories, which the prediction (unchanged) did not foresee:
- `net.Listener` became a type override, so `TestNoRaceIOHttp` lost its `SAFE002`, `SAFE003` and `SAFE004`. It stays flagged by `SAFE006`.
- Linking ties `reflect.ValueOf`'s result to its argument, so `TestRaceReflectRW`, `ReflectWW` and `ReflectCopyWW` lost a `SAFE002`.
- `TestRaceIssue5567` and `TestRaceIssue51618` gained `SAFE002` and `SAFE004` through a link Steensgaard unification makes inside the race build of `internal/poll` (see [Known limits](#known-limits)).

All five race tests were already flagged by `SAFE003`.

Moving `SAFE006` to the declaration would have dropped five races caught only by it (`TestRaceIssue12664`…`_4`, `TestRaceIntRWGlobalFuncs`): the finding left the test functions. Scoring related positions keeps them. Two race-free tests became flagged because they write a package variable outside init: `TestNoRaceFinGlobal` (its mutex-guarded counter needs `//gosree:guarded_by Mutex`) and `TestNoRaceRpcChan` (a counter reset on one goroutine).

The callbacks run moved exactly the three predicted tests. `TestRaceAfterFunc3` is now flagged: two `time.AfterFunc` callbacks capture one variable. Two `TestNoRace*` tests became flagged. `TestNoRaceAfterFuncReset` writes after `Timer.Stop`, which that run did not model: in general `Stop` returning false means the callback already started. `TestNoRaceAfterFunc1` is a closure stored in a variable that respawns itself, so it does not own its own captured variable (`SAFE002`). It is not a goroutine body by the rule above, since its closure value reaches the spawn through a variable. `TestNoRaceAfterFunc` stayed clean: its callback hands the memory back through a channel it alone sends on, which is the [fork-join](#fork-join) rule applied to a callback.

The fork-join run cleared exactly the ten predicted tests: `TestNoRaceChanSync`, `ChanAsync`, `ChanAsyncCloseRecv2`/`3`, `ChanSyncCloseRecv2`/`3`, `ChanReadWriteAsync`, `Select3`, `WaitGroup2` and `WaitGroupTransitive`. No `TestRace*` test became unflagged. The nine `TestRace*` tests flagged only for fork-join stay flagged, each for the reason the rule gives. For example, `TestRaceChanWrongSend` has two senders on one channel, and `TestRaceChanReadWriteAsync` receives from a channel the parent itself sent on. `SAFE003-forkjoin` inside `TestRace*` fell from 17 to 11 because of `TestRaceBlockCall1`–`6`. There the reads after `<-done` are race-free and are no longer reported, while the racing read before `<-done` is still plain `SAFE003`. The seven remaining fork-join-only `TestNoRace*` tests use `select` receives, mutexes, `sync.Cond`, or two goroutines taking turns on one channel (`TestNoRaceIntRWClosures`).

Read these numbers with care:

- **Weak discrimination.** GoSree flags nearly every test that shares a mutable captured variable, whether or not the sharing is synchronised. Rust's borrow checker would reject most of these `TestNoRace*` programs too, until they were rewritten with `Mutex` or `Arc`. That makes the 97% catch rate partly a consequence of how strict the rule is, not of precision.
- **"Flagged" means a diagnostic in the test or its callees**, not a check that the diagnostic points at the racing access.
- **What makes `TestNoRace*` tests fail, by sampling** (not an exhaustive classification):
  - atomics on plain variables (`TestNoRaceAtomic*`)
  - mutex-guarded sharing (`TestNoRaceMutex`, `TestNoRaceRWMutex*`)
  - different elements or fields of one object, which a field- and index-insensitive analysis cannot tell apart (`TestNoRaceSlice*`, `TestNoRaceStructField*`)
  - branches that never run (`TestNoRaceAnd`)
  - fork-join shapes outside the [join rule](#fork-join) (`select` receives, mutex and cond hand-offs)

**Five missed races**, each an unmodelled class:
- send-or-close races on a channel: `TestRaceChanCloseSend`, `TestRaceChanSendClose`, `TestRaceChanSendSelectClose`
- reassigning a mutex variable: `TestRaceMutexOverwrite`
- WaitGroup misuse: `TestRaceWaitGroupWrongAdd`

---

### The annotated copy

The unannotated numbers measure GoSree with no claims, and lock discipline is a claim the programmer makes. The annotated copy adds the comment a programmer would write who believes each test's locking protects a variable. That is 11 `//gosree:guarded_by` directives: comments only, no code changes. Every corpus test whose sharing is a lock discipline is annotated, together with the race tests of the same shape, so the run also shows whether an annotation hides a race. Each directive anchors on one exact line inside one function or declaration, and the run fails if any anchor does not match.

| | With container contracts (`87e48f5`) | Predicted before that run | With lock-acquire summaries | Predicted before that run | Annotated (11 directives) | Predicted before that run | Unannotated, same run |
|---|---|---|---|---|---|---|---|
| `TestRace*` flagged | 229 / 234 (97.9%) | not predicted | 229 / 234 (97.9%) | 229 | 229 / 234 (97.9%) | 229 | 229 / 234 (97.9%) |
| `TestNoRace*` clean | 43 / 129 (33.3%) | not predicted | 42 / 129 (32.6%) | 42 (`FuncUnlock` and `AsFunc4` clear, `AsFunc3` stays flagged) | 40 / 129 (31.0%) | 40 (the design review said 42: its base of 38 plus Mutex, RWMutex, RWMutexMultipleReaders and RWMutexTransitive) | 36 / 129 (27.9%) |
| `TestNoRace*` flagged only for fork-join | 6 | not predicted | 6 | not predicted | 6 | not predicted | 7 |

Per annotated test, the categories without the directives and with them, as predicted:

| Test | Without | With | With lock-acquire summaries |
|---|---|---|---|
| `TestNoRaceMutex` | SAFE003 | clean | clean |
| `TestNoRaceRWMutexMultipleReaders` | SAFE003 | clean | clean |
| `TestNoRaceRWMutexTransitive` | SAFE003, SAFE003-forkjoin | clean | clean |
| `TestNoRaceFinGlobal` | SAFE006 | clean | clean |
| `TestNoRaceFuncUnlock` | SAFE003 | SAFE009 | clean |
| `TestNoRaceAsFunc4` | SAFE003-forkjoin | SAFE009 | clean |
| `TestRaceMutex`, `TestRaceMutex2`, `TestRaceMutexRWMutex`, `TestRaceAsFunc3` | SAFE003 or SAFE003-forkjoin | SAFE009 | SAFE009 |
| `TestRaceRWMutexMultipleReaders` | SAFE003, SAFE003-forkjoin | SAFE009 | SAFE009 |

- **No race was hidden.** Every annotated race test is still flagged, now by `SAFE009`, not by a move. The scorer records categories only, so the lines were checked separately (`gosree ./...` with `GOFLAGS=-race`, run inside `build/racecorpus-annotated`). Each `SAFE009` sits on an unlocked or wrongly locked access.
- **Locks taken in a callee.** `TestNoRaceFuncUnlock` and `TestNoRaceAsFunc4` take the lock inside a function they call and release it in the caller. Before lock-acquire summaries they stayed flagged by `SAFE009`; with them both are clean. `TestRaceAsFunc3` is still flagged: its argument is read before the call that locks.
- **`TestNoRaceRWMutex` is not annotated.** It declares `var x, y int64 = 0, 1` and writes `y` under `RLock`. A directive on that line without a variable filter guards both names.
- **`TestNoRaceCond` is not annotated.** Its `x` is handed over through a `sync.Cond` signal, not accessed under the mutex.

---

## Measuring the escape hatch on a module

```bash
go run ./cmd/gosree-corpus -module ~/src/service [-tests] [packages]
```

This analyses any module (patterns default to `./...`) and prints, per package and in total, the transfers GoSree checked, how many needed `//gosree:unsafe` (a transfer counts once, when at least one finding it caused was muted, at the transfer, at a use after it or at a write in a handler it registered), the findings the ownership pass muted, and the findings that remain. The JSON goes to `build/module-report.json`. With `-tests`, each package is counted once through its test variant, so no file is counted twice. It reads `ownership.Stats`, which the analyzer returns for every package, and the stale analyzer's result, so a driver never parses diagnostic text.

The hatch ratio, suppressed transfers over transfers, is the measurand of the [abandon criterion](docs/ROADMAP.md). Callbacks count as transfers, so a `net/http` service's handlers are in the denominator. Goroutines started by a library function missing from the spawner table are not. The numerator changed on the analysis stack (2026-12-19): a transfer now counts when any finding it caused was muted, wherever the hatch sits, where before only a mute at the transfer itself counted, so ratios measured earlier, the reference service figures in the ROADMAP among them, are not comparable with ratios measured now. Beside the ratio the report counts:
- flagged transfers (any finding, muted or not) and clean ones;
- `//gosree:unsafe` directives that muted nothing (`unsafe_stale`), taken from `safestale` after every pass that mutes (borrow and errcheck run as its dependencies);
- the checked claims: `guarded_by`, `holds`, valid imm types and iso parameters.

A reference service is measured on an archived commit, not on a checkout:

```bash
go run ./cmd/gosree-corpus -git ~/src/repo -rev <sha> -subdir backend/svc \
    -annotate cmd/gosree-corpus/refservice/<table>.tsv -list -out build/ref/<run> [-tests]
```

`-git` extracts the subdirectory at that commit with `git archive`, reading only the repository's object store, and records the full SHA. `-annotate` adds the `//gosree:` directives of a ledger table (one row per directive, with the finding it answers and its verdict) to the archived copy. A row that does not anchor, a directive that does not parse, or a count of parsed directives that differs from the table stops the run. `-list` writes every finding to `module-findings.json`, each with the transfer that caused it: `SAFE003` and `SAFE008` findings carry the transfer as a related position.

---

## Known limits

- **Fork-join covers channel, `sync.WaitGroup`, `errgroup.Group`, and `Timer.Stop`/`context.AfterFunc` stop-branch joins.** Shapes outside these recognised join patterns keep what they were given for good.
<!-- gosree:begin readme-cap-contracts -->
- **Publication without spawning is a transfer only for a fixed list of standard-library containers and constructors.** Since `87e48f5`, storing into `atomic.Pointer[T]`, `atomic.Value`, `sync.Map`, `sync.Pool` or `context.WithValue` is a transfer, and a value loaded from an `atomic.Pointer` or `atomic.Value` is read-only. The full table holds 29 `capContracts` entries in [`passes/ownership/contracts.go`](passes/ownership/contracts.go) (covering concurrent containers plus provenance-checked `context` and `net.Listener` constructors), described in [`docs/DIRECTIVES.md`](docs/DIRECTIVES.md). Memory shared by any other route, without a goroutine spawn or channel send, is not checked. That includes a user-defined lock-free structure and `atomic.StorePointer` on an `unsafe.Pointer`. See [`tests/stress/FINDINGS.md`](tests/stress/FINDINGS.md).
<!-- gosree:end readme-cap-contracts -->
- **Lock discipline is declared, not inferred**, except for a field that a function literal in a handler writes under a lock and that is only used directly under it (`SAFE008`), and for the elements of a map in a package variable (`SAFE006`, [`docs/RULES.md`](docs/RULES.md#safe006-package-global-mutation)). `SAFE009` checks memory annotated `//gosree:guarded_by` (either guarding all names on a declaration, or selective names via `//gosree:guarded_by mu x, y`). A struct with guarded fields crosses goroutines only if it is also `//gosree:imm`.
- **SAFE009 tracks lock acquisitions across packages and in-place closures.** Callee lock-acquisition summaries are exported via `FuncFact.Acquires`, and in-place closures inherit locks held by enclosing scopes even without capturing the mutex directly.
- **Callback goroutine boundaries combine listed standard-library spawners and summary-inferred spawners.** Functions that spawn or transfer a callback parameter (`FuncFact.Spawns`) are treated as goroutine boundaries alongside `internal/spawners` entries. External functions whose source is unavailable without `FuncFact` summaries fall back to `internal/spawners`.
- **A callback that a function of the program starts more than once is not checked for SAFE008** (`Workers(n, f)` with `wg.Go(f)` in a loop), and a use after the wait is still reported, also where each run works on a part of its own (`out[i] = i`) or takes a lock. A function that starts its callback and also calls it itself is not recognised as a starter.
- **SAFE008 reports interface and dynamic calls on shared handler state.** Passing shared non-shareable memory to an interface method (`h.store.Put(...)`) inside a concurrent handler is reported as `SAFE008`, and so is passing it to a function value whose targets are not all in sight. Static calls into other packages are checked through the callee's `writes` summary bit. Shared memory held in a field of a struct the handler makes is followed through that field; when the struct itself is passed to another package or to an interface method, a write the callee makes through the field is not reported.
- **Tuple results track per-element links and freshness.** Static multi-return calls create per-index `*ssa.Extract` nodes and per-result freshness bits (`FreshResult`), though Steensgaard unification inside a single equivalence class remains flow-insensitive.
- **SAFE009 resolves single-store local pointer aliases and stable struct pointer fields to their canonical mutex path.** `TryLock`/`TryRLock` conditions are recognised across boolean negations, single-store local boolean variables (`ok := mu.TryLock(); if ok`), and boolean constant comparisons. Dynamic pointer chains mutated after initialization remain distinct paths.
- **SAFE009 treats unknown cross-package calls as a possible unlock** of mutexes they receive unless the callee's `FuncFact.Acquires` summary re-establishes the lock. Its "leaves the lock" check uses callee summaries, so passing guarded memory to a function that retains it (`fmt` included) is a finding.
- **`Timer.Stop` and `context.AfterFunc`'s stop function restore ownership only on the `true` branch.** Ignoring the boolean return value of `Stop()` does not restore ownership, since `false` means the callback may already be running.
- **SAFE006 checks direct writes and helper/method mutations of package variables.** Private copies and locked elements of maps are left out as [`docs/RULES.md`](docs/RULES.md#safe006-package-global-mutation) says. Stores, map updates, `copy`/`delete`/`clear`, and passing a package variable (or its address) to a mutating function, method, or interface call outside `init` are reported. For a variable of another package, a call counts only where the callee is known and seen to write it, and never for one of the standard library; and a write at the start of `main`, or in a test, before the package starts a goroutine is not reported ([`quiet.go`](passes/ownership/quiet.go)).
- **Imm types require deep transitively immutable or guarded fields.** Struct types marked `//gosree:imm` (or wrapped in `cap.Imm[T]`) must have unexported fields that are transitively shareable, `//gosree:imm`, or `//gosree:guarded_by`, and cannot be mutated through method calls on value fields.
- **Trailing directives on the closing line of a multi-line statement attach to that statement.** A `//gosree:unsafe` on the closing `}` or `)` line of a multi-line call, assignment, or `go func() { ... }()` statement attaches to the statement ending on that line.
- **Range-over-func iterators preserve ownership for both static and dynamic iterator values.** Loop body closures passed to a `for ... range iter` call propagate only the loop body's own leaks and writes without treating the `yield` closure as escaping into `iter`.

---

## Tests & Verification

### 1. Acceptance Test Suite (Dual-Track 4-Tier Suite)
```bash
# Run the acceptance suite (12 top-level Go tests, tiers 1-4)
bash tests/run_acceptance_tests.sh

# Or run tier-filtered
bash tests/run_acceptance_tests.sh --tier 1
bash tests/run_acceptance_tests.sh --tier 2
bash tests/run_acceptance_tests.sh --tier 3
bash tests/run_acceptance_tests.sh --tier 4
```

### 2. Unit & Analysis Pass Tests
```bash
go test -timeout 30m ./...
```

The full run takes several minutes: `tests/stress` takes about 4 to 6 minutes alone, and `passes/ownership` is slow too (`TestEscapeOracleNoFreshOrWritesOracle` took about 105 s on a loaded machine). go test's default timeout is 10 minutes and a busy machine can exceed it, so pass `-timeout 30m`.

### 3. Adversarial Stress & Runtime Witness Suite
```bash
go test -timeout 30m ./tests/stress         # markers, determinism, runtime witnesses, scale, vet parity
go test ./tests/stress -short               # markers and harness self-tests only
go test ./tests/stress -run TestStress -v   # print the per-rule HIT / MISS / FP ledger
```

The stress ledger records **809 hits locked**, 61 known misses, 39 known false positives, and 0 crashes across 149 fixture packages in 138 roots ([`FINDINGS.md`](tests/stress/FINDINGS.md), re-counted 2026-12-26). Of its 58 runtime witnesses, 51 are convicted statically (`HIT` only).

Each rule has `analysistest` cases with `// want` expectations, so a disabled rule fails its test:
- [`cmd/gosree/`](cmd/gosree/main.go): the `unitchecker` (`go vet -vettool`) and standalone (`checker.Analyze`) driver, with exit codes in [`internal/pipeline`](internal/pipeline/pipeline.go) and flag preflight ([`preflight.go`](cmd/gosree/preflight.go), tested in `cmd/gosree/preflight_test.go` and `cmd/gosree/main_test.go`).
- [`cmd/gosree-gate/`](cmd/gosree-gate/main.go): the `go build -toolexec` gate (`gate_test.go`: pass-through of other tools and version queries, standard-library detection, `-std` and symlink evasion, halt on findings), with real `go build -toolexec` runs in [`tests/gates/`](tests/gates/): clean packages, rule violations, concurrency witnesses, evasion attempts, the in-process fallback, exit codes and `go vet -vettool` on the same packages.
- [`passes/errcheck/`](passes/errcheck/errcheck.go) & [`internal/gusseterr/`](internal/gusseterr/wire.go): Error-discipline pass (`safeerr`), the wire frame, the cgo engine, and the pure-Go oracle (`parity_test.go` checks them against each other when the native engine is active; `bench_test.go`).
- [`tests/e2e/`](tests/e2e/): Dual-track 4-tier E2E acceptance suite: 12 top-level Go tests over 12 `analysistest` packages (64 lines carrying `// want`). Tier 1 is organised by acceptance criteria AC1–AC7 (see the comments in `tier1_feature_test.go`); no total case count is asserted here.
- [`tests/stress/`](tests/stress/README.md): Adversarial fixtures (`HIT`, `MISS`, `FP`, `WITNESS: race`, `WITNESS: panic`), scaling bounds, and standalone vs. `go vet -vettool` parity checks.
- [`passes/borrow/`](passes/borrow/borrow.go): Second-class borrow storage checks (`storage.go`), SSA NLL conflict detection, owner invalidation, and dangling returns (`check.go`).
- [`passes/ownership/`](passes/ownership/ownership.go): Reference capabilities (`imm.go`, `check.go`), alias graph unification with union-by-size (`graph.go`), mutex locksets with post-order DAG worklist (`lockset.go`), HTTP handler writes (`handlerwrite.go`), standard-library container capability contracts (`contracts.go`), and fork-join recovery (`forkjoin.go`).
- [`cmd/gosree-erase/`](cmd/gosree-erase/main.go): AST rewriting verification with `-verify` ensuring exported API type and machine-instruction parity against unannotated Go (`verify_equiv.go`).
- [`cmd/gosree-corpus/`](cmd/gosree-corpus/main.go): Race detector test corpus validation and reference microservice triage tracking.
