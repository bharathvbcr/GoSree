# Project: GoSree (`gosree`) — Rust-Style Safety, Reference Capabilities & Second-Class Borrows

## Architecture & Overview
`gosree` (Go + श्री *Śrī* · **S**tatic **R**ace & **E**scape **E**nforcer) is a static analysis suite for Go built on `golang.org/x/tools/go/analysis` and `golang.org/x/tools/go/ssa`. It enforces Rust-style memory safety, reference capabilities, borrow checking and `Result<T, E>`-style error discipline (`ERR001`–`ERR005`) with zero-cost erasure to standard Go code. The error-discipline solver is a Rust engine linked in-process through Gusset (`rust/gosree-errsolve`, `internal/gusseterr`), with a pure-Go oracle used when cgo is off. The Go module is `github.com/bharathvbcr/gosree`; the commands are `cmd/gosree` (the checker), `cmd/gosree-gate` (the `go build -toolexec` gate that stops a build on findings), `cmd/gosree-erase` (the eraser) and `cmd/gosree-corpus` (the measurement tool).

Detailed documentation is available in the [`docs/`](docs/) directory:
- [Architecture & Subsystem Design](docs/ARCHITECTURE.md)
- [Diagnostic Rules & Violations Reference](docs/RULES.md)
- [Directives & Capability Markers Reference](docs/DIRECTIVES.md)
- [Second-Class Borrows & Non-Lexical Lifetimes (NLL)](docs/BORROW_CHECKING_AND_NLL.md)
- [Concurrency Model & Goroutine Boundaries](docs/CONCURRENCY_MODEL.md)
- [Tooling, Erasure & Verification Guide](docs/TOOLING_AND_ERASURE.md)
- [Error Discipline: `safeerr`, `ERR001`–`ERR005`, wire format, Rust engine and oracle](docs/ERROR_DISCIPLINE.md)
- [Roadmap & Abandon Criterion](docs/ROADMAP.md)

---

## Architectural Subsystems & Data Flow

```mermaid
flowchart TD
    subgraph Directives ["1. Directive & Annotation Engine (internal/annot/)"]
        D1["Parse //gosree: line comments and /*gosree:*/ blocks"]
        D2["Extract capabilities: \\iso, \\imm, \\mub, \\rob, guarded_by, holds"]
        D3["Construct *annot.Index"]
        D1 --> D2 --> D3
    end

    subgraph Borrows ["2. Second-Class Borrow Checker (passes/borrow/)"]
        B1["Storage constraints: struct fields & globals (BORROW001)"]
        B2["SSA flow-sensitive Non-Lexical Lifetime (NLL) analysis"]
        B3["Conflict detection: concurrent &mut or &mut / & (BORROW002)"]
        B4["Owner invalidation during borrow (BORROW003)"]
        B5["Dangling local stack return prevention (BORROW004)"]
        B1 --> B2 --> B3 & B4 & B5
    end

    subgraph Ownership ["3. Reference Capabilities & Concurrency (passes/ownership/, safeownership)"]
        O1["\\iso (unique owned): affine move on channel send / go spawn (SAFE003)"]
        O2["Fork-join synchronization recovery (sync.WaitGroup, channel join)"]
        O3["\\imm (deeply immutable): transitive verification & lock-free sharing (SAFE005)"]
        O4["\\mub / \\rob: thread-confinement & escape ban (CAP003)"]
        O5["Mutex lockset must-analysis (SAFE009), handler writes (SAFE008), atomic discipline (SAFE010) & interface promises (SAFE011)"]
        O1 --> O2
        O3 --> O4 --> O5
    end

    subgraph Toolchain ["4. Zero-Cost Erasure & Tooling (cmd/gosree, cmd/gosree-gate, cmd/gosree-erase, cap/)"]
        T1["cap/ generic zero-cost type aliases (type Mut[T] = *T)"]
        T2["gosree-erase: AST rewriting tool stripping markers & imports"]
        T3["cmd/gosree standalone & unitchecker driver (go vet -vettool)"]
        T4["cmd/gosree preflight: exit codes 0/1/2/3, refuses -fix and -diff"]
        T5["cmd/gosree-gate: go build -toolexec gate, stops the compile on findings"]
    end

    subgraph Errors ["5. Error Discipline (passes/errcheck/, internal/gusseterr/, rust/)"]
        E1["safeerr: lower SSA CFGs and AST facts into a binary wire frame"]
        E2["Solve: Rust engine via Gusset ((linux || darwin) && cgo) or pure-Go oracle"]
        E3["ERR001 discarded error, ERR002 unchecked unwrap, ERR003 lost or shadowed error"]
        E4["ERR004 typed-nil error, ERR005 writable Close error dropped"]
        E1 --> E2 --> E3 & E4
    end

    subgraph SyncProto ["6. Sync Primitive Protocols (passes/syncproto/, syncproto)"]
        S1["SYNC001 concurrent channel send/close, SYNC002 non-copyable sync/atomic overwrite or copy"]
        S2["SYNC003 WaitGroup.Add racing with Wait without a synchronization barrier, SYNC004 mutex locked twice or unlocked when not locked"]
        S1 --> S2
    end

    subgraph Stale ["7. Stale Escape-Hatch Check (internal/annot/stale/, safestale)"]
        ST1["Runs after all six muting passes; reports unused //gosree:unsafe hatches (SAFE007)"]
    end

    D3 --> B1
    D3 --> O1
    D3 --> E1
    D3 --> S1
    B5 --> ST1
    O5 --> ST1
    E4 --> ST1
    S2 --> ST1
    B5 --> T3
    O5 --> T3
    E4 --> T3
    S2 --> T3
    ST1 --> T3
```

---

## Feature Inventory

Every feature is listed with the milestone it belongs to and the command that checks it. A row describes what the code does; the Check column is the command to run to see it. The test packages are named by the commands, so a feature with no test would have no command here.

| # | Feature | Description | Milestone | Check |
|---|---------|-------------|-----------|-------|
| 1 | `//gosree:iso` Parameter Directive | Marks function parameter as uniquely owned; caller transfers ownership | M2 | `go test ./passes/ownership` |
| 2 | `//gosree:imm` Type Directive | Marks struct type as deeply immutable | M2 | `go test ./passes/ownership` |
| 3 | `//gosree:mub` / `//gosree:mut` Param Directive | Marks parameter as second-class mutable borrow (`&mut T` / `\mub`) | M1 | `go test ./internal/annot ./passes/borrow` |
| 4 | `//gosree:rob` / `//gosree:ref` Param Directive | Marks parameter as second-class read-only borrow (`&T` / `\rob`) | M1 | `go test ./internal/annot ./passes/borrow` |
| 5 | `//gosree:mut` Local Binding Directive | Marks local pointer binding as active second-class mutable borrow | M1 | `go test ./passes/borrow` |
| 6 | `//gosree:rob` Local Binding Directive | Marks local pointer binding as active second-class read-only borrow | M1 | `go test ./passes/borrow` |
| 7 | `//gosree:unsafe(RULE) <reason>` Escape Hatch | Suppresses the named rules' diagnostics for attached declaration or statement; a missing rule list or reason is `SAFE007` | M1 | `go test ./internal/annot ./passes/ownership` |
| 8 | Near-Miss Directive Reporting | A comment that reads as a directive but is not one (`// gosree:iso p`, `//Gosree:holds mu`) is reported as `SAFE007` instead of silently doing nothing | M1 | `go test ./internal/annot` |
| 9 | Generic Marker Type `cap.Mut[T]` / `Mub[T]` | Type expression representing `&mut T` / `\mub` | M3 | `go test ./cap` |
| 10 | Generic Marker Type `cap.Ref[T]` / `Rob[T]` | Type expression representing `&T` / `\rob` | M3 | `go test ./cap` |
| 11 | Generic Marker Type `cap.Iso[T]` | Type expression representing `\iso` unique ownership | M3 | `go test ./cap` |
| 12 | Generic Marker Type `cap.Imm[T]` | Type expression representing `\imm` deep immutability | M3 | `go test ./cap` |
| 13 | Dummy Expressions `BorrowMut` / `Borrow` / `BorrowRef` / `BorrowMub` / `BorrowRob` | Helper expressions for explicit borrowing | M3 | `go test ./cap` |
| 14 | Dummy Expression `Move(x)` | Helper expression for explicit ownership transfer | M3 | `go test ./cap ./passes/ownership` |
| 15 | Struct Field Borrow Prohibition | Rejects borrow types/annotations in struct fields (`BORROW001`) | M1 | `go test ./passes/borrow` |
| 16 | Package Global Borrow Prohibition | Rejects borrow types/annotations in package globals (`BORROW001`) | M1 | `go test ./passes/borrow` |
| 17 | Transient Stack Struct Exception | Permits non-escaping stack tuples to hold stack borrows | M1 | `go test ./passes/borrow` |
| 18 | Simultaneous Mutable Borrow Detection | Rejects multiple concurrent mutable borrows of same allocation (`BORROW002`) | M1 | `go test ./passes/borrow` |
| 19 | Mutable-Immutable Aliasing Detection | Rejects mutable borrow when read-only borrow is active, or vice-versa (`BORROW002`) | M1 | `go test ./passes/borrow` |
| 20 | Owner Invalidation During Borrow | Rejects mutation or move of owner allocation while borrowed (`BORROW003`) | M1 | `go test ./passes/borrow` |
| 21 | Local Stack Return Prohibition | Rejects returning reference to local stack allocation (`BORROW004`) | M1 | `go test ./passes/borrow` |
| 22 | Non-Lexical Lifetime (NLL) Analysis | Resolves borrow expiry at last SSA use, permitting sequential reuse without lifetimes | M1 | `go test ./passes/borrow` |
| 23 | `\iso` Channel Send Move Invalidation | Invalidates sender binding upon channel send; reports use-after-move (`SAFE003`) | M2 | `go test ./passes/ownership` |
| 24 | `\iso` Goroutine Move Invalidation | Invalidates sender binding upon `go` spawn; reports use-after-move (`SAFE003`) | M2 | `go test ./passes/ownership` |
| 25 | Fork-Join Synchronization Join Point | Restores ownership to the parent if the goroutine is joined through a channel, a `sync.WaitGroup` (including `WaitGroup.Go`) or an `errgroup.Group`; a use after any other synchronisation is reported as `SAFE003-forkjoin` | M2 | `go test ./passes/ownership` |
| 26 | Deep Immutability Transitive Check | Verifies every field of an imm struct is pointer-free, a string, a pointer to an imm type, a shared-by-design type or a `guarded_by` field (`SAFE005`) | M2 | `go test ./passes/ownership` |
| 27 | `\imm` Goroutine Sharing | Permits verified `\imm` pointers to be shared across goroutines without move invalidation | M2 | `go test ./passes/ownership` |
| 28 | `\mub` / `\rob` Channel Escape Ban | Rejects sending stack-scoped borrow over a channel (`CAP003`) | M2 | `go test ./passes/ownership` |
| 29 | `\mub` / `\rob` Goroutine Escape Ban | Rejects capturing stack-scoped borrow in a `go` closure or argument (`CAP003`) | M2 | `go test ./passes/ownership` |
| 30 | Zero-Cost Directives | Directives are comments, and marker types are aliases of `*T`: the compiled assembly is identical with and without the directives (`TestTier1_DirectivesErasure`) | M3 | `bash tests/run_acceptance_tests.sh --tier 1` |
| 31 | AST Stripping Erasure Tool (`gosree-erase`) | Rewrites marker types to standard Go types, strips `//gosree:` directives and the `cap` import | M3 | `go test ./cmd/gosree-erase` |
| 32 | Comprehensive Acceptance Test Suite | Dual-track 4-tier E2E acceptance suite (`tests/e2e`: 12 top-level Go tests over 12 `analysistest` packages; tier 1 follows AC1–AC7) | M4 | `bash tests/run_acceptance_tests.sh` |
| 33 | Error-Discipline Pass `safeerr` | `passes/errcheck` reports discarded errors, unchecked `(T, error)` unwraps, lost or shadowed errors, typed-nil errors and dropped writable `Close` errors (`ERR001`–`ERR005`) | M5 | `go test ./passes/errcheck` |
| 34 | Rust Error Solver over Gusset | `rust/gosree-errsolve` solves the lowered wire frame in-process (`(linux \|\| darwin) && cgo`); `internal/gusseterr` holds the wire format and a pure-Go oracle used otherwise | M5 | `go test ./internal/gusseterr`; `(cd rust && cargo test --release)` |
| 35 | `cmd/gosree` Preflight | Exit codes 0 clean, 1 failed, 2 usage, 3 findings; refuses `-fix` and `-diff`; forwards `-tags`; warns when a flag switches passes off | M5 | `go test ./cmd/gosree` |
| 36 | Stdlib Concurrent Container Contracts (`capContracts`) | `passes/ownership/contracts.go` models `atomic.Pointer`, `atomic.Value`, `sync.Map`, `sync.Pool`, and `context.WithValue` across direct, method-value, method-expression, closure, `ssa.Phi`, higher-order, and interface (`IsInvoke`) dispatch (`Store`/`Swap`/`CompareAndSwap`/`LoadOrStore`/`Put` consume ownership, `Load`/`LoadAndDelete` yield `\imm`, `Pool.Get` yields `\iso`) | M2 | `go test ./passes/ownership` |
| 37 | AST Erasure Equivalence Verification (`-verify`) | `cmd/gosree-erase -verify` validates exported API type equivalence and disassembled `.text` instruction equivalence against unannotated Go (`verify_equiv.go`) | M3 | `go test ./cmd/gosree-erase` |
| 38 | Featherweight GoSree Formal Calculus | Go reference model of the container hook rules (`internal/formal`) and machine-checked Lean 4 specification (`specs/FeatherweightGoSree.lean`, verified under `leanprover/lean4:v4.16.0` + `lean4checker --fresh`); not used by the analyzers | M2 | `go test ./internal/formal` |
| 39 | Cross-Package Unsafe Ban Detection | `passes/unsafeban` detects cross-package `unsafe.Pointer` exposure via type aliases, function signatures, variables, maps, and interface methods (`SAFE001`) | M1 | `go test ./passes/unsafeban` |
| 40 | Lockset Fixpoint Convergence & Alias Union-by-Size | `passes/ownership` implements path-prefix widening, DAG post-order worklist, and union-by-size in alias graphs, preventing self-hosting CPU hangs and nondeterminism | M2 | `go test ./passes/ownership` |
| 41 | Build Gate (`cmd/gosree-gate`) | `go build -toolexec` wrapper: analyses every non-standard-library package before it is compiled and stops the build on findings or a failed analysis (the compile step exits 3, `go build` exits 1); `-std` and symlinks cannot exempt user code; salts `compile -V=full` so gated builds never reuse ungated `GOCACHE` entries without requiring `-a` or a separate `GOCACHE` ([Tooling §1.6](docs/TOOLING_AND_ERASURE.md#16-build-gate-cmdgosree-gate)) | M5 | `go test ./cmd/gosree-gate ./tests/gates` |
| 42 | Sync Primitive Protocol Pass (`passes/syncproto`) | Static protocol safety for channels (`SYNC001`: concurrent send-vs-close and double-close), non-copyable `sync`/`sync/atomic` primitives (`SYNC002`: shared overwrite and by-value copy), and `sync.WaitGroup` (`SYNC003`: child `Add` racing with `Wait` without a barrier), and `sync.Mutex`/`sync.RWMutex` (`SYNC004`: a second `Lock`, or an `Unlock` of what is not locked), with bounded interprocedural `FuncFact` summaries and `//gosree:unsafe` support | M5 | `go test ./passes/syncproto` |

---

## Milestones Summary

| # | Name | Scope | Check |
|---|------|-------|-------|
| **M1** | Second-Class Borrows & Local Borrow Checker | Directive parsing for `mub`/`rob`/`mut`/`ref` in `internal/annot/`; storage checks (`BORROW001`); SSA flow-sensitive borrow checking (`BORROW002`, `BORROW003`, `BORROW004`); NLL analysis across same-line statements, loop back-edges, and backward-goto loops; cross-package `unsafe.Pointer` detection (`SAFE001`) | `go test ./internal/annot ./passes/borrow ./passes/unsafeban` |
| **M2** | Reference Capabilities Across Concurrency Boundaries | `\iso` move invalidation across channel sends, `go` closures, and stdlib concurrent containers (`atomic.Pointer`, `atomic.Value`, `sync.Map`, `sync.Pool`, `context.WithValue`) (`SAFE003`); fork-join recovery; `\imm` transitive deep immutability (`SAFE005`); stack-scoped borrow escape ban (`CAP003`); lockset fixpoint convergence with path-prefix widening; Featherweight GoSree formal semantics | `go test ./passes/ownership ./internal/formal` |
| **M3** | Toolchain Compatibility & Zero-Cost Erasure | Directives as comments; `cap/` generic marker types and aliases; `cmd/gosree-erase` AST tool with `-verify` translation validation; CLI multi-checker wiring | `go test ./cap ./cmd/gosree-erase`; `bash tests/run_acceptance_tests.sh --tier 1` (assembly parity) |
| **M4** | Dual-Track E2E Acceptance & Hardening | Dual-track 4-tier E2E acceptance test suite (`tests/e2e`, 12 top-level Go tests across Tiers 1-4); adversarial hardening (`tests/stress`) | `bash tests/run_acceptance_tests.sh`; `go test -timeout 30m ./tests/stress` |
| **M5** | Error Discipline, Driver Preflight & Build Gate | `passes/errcheck` (`ERR001`–`ERR005`), the Rust solver and pure-Go oracle, `cmd/gosree` preflight, the `cmd/gosree-gate` `go build -toolexec` gate | `go test ./passes/errcheck ./internal/gusseterr ./cmd/gosree ./cmd/gosree-gate ./tests/gates`; `(cd rust && cargo test --release)` |

A milestone is complete when its check command exits 0. The stress suite takes minutes and can pass go test's default 10 minute timeout on a busy machine, hence `-timeout 30m`.

---

## Code Layout

<!-- gosree:begin project-code-layout -->
```text
.
├── cmd/
│   ├── gosree/             # Standalone & unitchecker (go vet -vettool) driver with exit-code and flag preflight
│   ├── gosree-gate/        # go build -toolexec gate: stops the compile on findings
│   ├── gosree-erase/       # AST zero-cost erasure tool
│   ├── gosree-corpus/      # Race corpus & real-world module evaluation engine
│   └── gosree-docgen/      # Deterministic documentation fact-block sync tool (-check / -write)
├── cap/                    # Zero-cost generic type aliases (type Mut[T] = *T)
├── internal/               # 12 internal packages
│   ├── alias/              # Per-function Steensgaard unification alias graph
│   ├── annot/              # Directive parser (//gosree: prefix); stale/ reports unused escape hatches
│   ├── compilebridge/      # Erased generic type-alias compiler bridge prototype
│   ├── formal/             # Go reference model of the container hook rules (not used by the analyzers)
│   ├── goload/             # go/packages loads with the go command that a directory selects
│   ├── gusseterr/          # Error-solver wire format, Gusset engine ((linux || darwin) && cgo), pure-Go oracle
│   ├── kinds/              # Type classification, shareable overrides & immutability helpers
│   ├── pipeline/           # Canonical analyzer pipeline and CLI exit-code contract
│   ├── sharedstd/          # Shared standard-library test loader and analysis harness
│   ├── spawners/           # Shared catalog of callback-spawning standard-library functions
│   ├── ssautil/            # Shared SSA traversal and root-resolution helpers
│   └── stdlib/             # Toolchain GOROOT lookup and standard-library classification
├── passes/
│   ├── unsafeban/          # SAFE001 ban on unsafe operations
│   ├── borrow/             # Second-class borrow checker pass (BORROW001-004)
│   ├── ownership/          # Reference capabilities & concurrency pass (SAFE002-SAFE011, CAP003)
│   ├── errcheck/           # Error-discipline pass safeerr (ERR001-005)
│   └── syncproto/          # Sync primitive protocol pass (SYNC001-004)
├── rust/                   # Cargo workspace: gosree-errsolve (solver), gusset-engine (libgusset.a for Gusset)
├── specs/                  # Machine-checked Lean 4 proofs (leanprover/lean4:v4.16.0, verified in CI with lean4checker --fresh for FeatherweightGoSree, ErrSolveSoundness)
├── tests/
│   ├── e2e/                # Dual-track 4-tier acceptance test suite (12 top-level Go tests)
│   ├── gates/              # Real go build -toolexec and go vet runs of the gate and the driver
│   ├── stress/             # Adversarial stress & runtime witness suite
│   └── run_acceptance_tests.sh  # Master acceptance test runner
└── docs/                   # Architectural & user documentation
    ├── ARCHITECTURE.md
    ├── BORROW_CHECKING_AND_NLL.md
    ├── COMPILE_BRIDGE.md
    ├── CONCURRENCY_MODEL.md
    ├── DIRECTIVES.md
    ├── ERROR_DISCIPLINE.md
    ├── PROPOSAL_CAP_EXPORT_BRIDGE.md
    ├── ROADMAP.md
    ├── RULES.md
    ├── TOOLING_AND_ERASURE.md
    ├── assets/
    └── benchmarks/
```
<!-- gosree:end project-code-layout -->

## Build Prerequisites

With cgo on Linux or macOS (`(linux || darwin) && cgo`), build and stage the Rust archive before the Go binary, with the gusset checkout as a sibling directory (`../gusset`, which `rust/gusset-engine` depends on by path), at the commit `go.mod` pins. `scripts/stage-gusset.sh` strips LTO bitcode with `tools/gussetseal` from the gusset module `go.mod` pins, not from that checkout. `gussetseal` needs an `objcopy`: `$OBJCOPY`, `llvm-objcopy`, rustup's `llvm-tools` component or, on Linux, the system's:

```bash
(cd rust && cargo build --release)   # produces rust/target/release/libgusset.a
bash scripts/stage-gusset.sh         # strips LTO bitcode -> rust/target/gusset/libgusset.a
go build -o build/gosree ./cmd/gosree
```

Skipping the build or staging step fails at link time (`ld: library 'gusset' not found`, because `internal/gusseterr/engine_unix.go` links `-L rust/target/gusset`). With `CGO_ENABLED=0`, or off Linux and macOS (`!(linux || darwin) || !cgo`), no Rust is needed and the pure-Go oracle runs instead. That build can also be installed without a checkout: `CGO_ENABLED=0 go install github.com/bharathvbcr/gosree/cmd/gosree@latest`.
