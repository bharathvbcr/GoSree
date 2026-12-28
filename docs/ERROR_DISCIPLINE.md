# GoSree Error Discipline: `Result<T, E>` and `#[must_use]` for Go

[← README](../README.md) | [Architecture](ARCHITECTURE.md) | [Rules](RULES.md) | [Directives](DIRECTIVES.md) | [Borrow & NLL](BORROW_CHECKING_AND_NLL.md) | [Concurrency](CONCURRENCY_MODEL.md) | [Error Discipline](ERROR_DISCIPLINE.md) | [Tooling](TOOLING_AND_ERASURE.md)

---

In Rust, a fallible function returns `Result<T, E>`, the type is `#[must_use]`, and the only way to reach the `T` is to go through a match or `?` that handles the `E`. Go has the same shape by convention (`(T, error)`) but enforces none of it: a call statement can drop the error, the companion `T` can be read when `err` was never checked, and an inner `err :=` can silently shadow the one that matters.

The **error-discipline subsystem** (analyzer name `safeerr`, package [`passes/errcheck`](../passes/errcheck/errcheck.go)) models a Go `(T, error)` return as a virtual `Result` and checks five rules, `ERR001`–`ERR005`, over SSA control-flow graphs. The dataflow runs in a Rust solver ([`rust/gosree-errsolve`](../rust/gosree-errsolve/src/lib.rs)) hosted in-process through [Gusset](https://github.com/bharathvbcr/gusset), with a pure-Go reference oracle ([`internal/gusseterr/oracle.go`](../internal/gusseterr/oracle.go)) that must agree with it byte for byte.

This document covers the pipeline end to end. For the user-facing rule text and examples, see [RULES.md](RULES.md).

---

## 1. Motivation: One Rust Idea per Rule

The rule codes are constants in [`passes/errcheck/errcheck.go`](../passes/errcheck/errcheck.go) (the `Rule identifiers` constants), with matching wire codes in `internal/gusseterr/wire.go` and `rust/gosree-errsolve/src/lib.rs`.

| Rule | Rust analogue | Go hazard |
|------|---------------|-----------|
| ERR001 | `#[must_use]` on `Result` | error result dropped by a bare call, `go`, or `defer` |
| ERR002 | `.unwrap()` without a match | companion `T` used before `err == nil` is proven, or after `err` was assigned to `_` |
| ERR003 | an `Err` that is overwritten or never matched | error lost to shadowing, overwriting, or `if err != nil { return nil }` |
| ERR004 | no analogue (Go's typed-nil trap) | a possibly-nil `*T` that implements `error` boxed into `error` |
| ERR005 | `Drop` that ignores a flush failure | `Close()` error dropped on a writable or written resource |

**[ERR001](RULES.md#err001-must-use-error-return-discarded).** A call whose last result is `error` is the analogue of a `#[must_use]` value. If it appears as an expression statement, a `go` statement, or a `defer`, it is reported. The AST scan skips a small allowlist of calls documented as infallible (`fmt.Print*`, writes into `bytes.Buffer`/`strings.Builder`, `hash.Hash.Write`, `fmt.Fprint*` to such writers, `io.Discard`, `os.Stdout` or `os.Stderr`), see `isBenignErrCall` in `passes/errcheck/astscan.go`. An expression-statement or `defer` call to a `Close()` method that returns `error` is classified for ERR005 instead of ERR001 (`classifyDiscardedCall`); a `go x.Close()` statement stays an ERR001 candidate.

**[ERR002](RULES.md#err002-unchecked-companion-result-unwrap).** The `T` of `(T, error)` is the "Ok" payload. The solver reports it when it is used while the paired `err` has not been proven nil on every path (`SubERR002Unchecked`) or when `err` was bound to `_` (`SubERR002Blanked`). Calls shaped like `io.Reader.Read` (`isIOReaderRead` in `lower.go`) are tagged separately (`TupleIORead`): on the true edge of an `n > 0` branch (`CondGtZero`) the solver treats the companion as safe even though the error is unchecked.

**[ERR003](RULES.md#err003-shadowed-overwritten-or-inverted-error).** Three sub-kinds share one rule code: an inner `err :=` that shadows an outer error which is then still live (`SubERR003Shadowed`), an assignment that overwrites an earlier error nobody read (`SubERR003Overwritten`), and the `nilerr` pattern, returning a literal nil error on a path where an error was just checked non-nil (`SubERR003Nilerr`).

**[ERR004](RULES.md#err004-typed-nil-concrete-error-interface-boxing).** A function returning a concrete `*T` that implements `error`, once boxed into `error`, yields a non-nil interface even when the pointer is nil. The solver tracks may-nil versus must-nil pointers (`SubERR004MayNil`, `SubERR004MustNil`) and follows returns across functions and, through exported facts, across packages (Section 5.2).

**[ERR005](RULES.md#err005-writable-resource-close-error-discarded).** A `Close()` that discards its error loses flush failures on a resource that was opened for writing or written to. The lowering marks resources from known writable producers (`os.Create`, `os.CreateTemp`, `os.OpenFile` with a non-zero flag, `bufio.NewWriter*`, `compress/gzip`, `compress/zlib` and `compress/flate` writers, `archive/zip`, `archive/tar`, `encoding/csv` and `mime/multipart` `NewWriter`; `isWritableResourceProducer` in `lower.go`) and by calls to `Write`, `WriteString`, `WriteByte`, `WriteRune`, `WriteAt`, `ReadFrom`, `Flush` or `Sync` on a receiver that has a `Close` method (`isWriteMutatingMethod`); the solver reports a synchronous close (`SubERR005SyncClose`) or a deferred one (`SubERR005DeferClose`).

All five rules honour the standard suppression directives; see [DIRECTIVES.md](DIRECTIVES.md). Suppressed findings are counted as `FindingsMuted` in the analyzer's `Summary` (the suppression check in `run`).

---

## 2. Pipeline

The analyzer requires `annot.Analyzer` and `buildssa.Analyzer` (`Analyzer.Requires`). Its `run` function does five things in order: collect functions, lower them, solve, export facts, format diagnostics.

```mermaid
flowchart LR
    SRC["Package SSA<br/>(buildssa SrcFuncs + AnonFuncs)"] --> LOW["lowerAll<br/>lower.go"]
    AST["Per-function AST scan<br/>astscan.go"] --> LOW
    LOW --> IR["FuncIR slice<br/>slots, tuples, blocks"]
    IR --> ENC["EncodePackage<br/>GSE1 frame"]
    ENC --> ENG{"engine"}
    ENG -->|"unix and cgo"| RUST["gosree-errsolve<br/>via Gusset"]
    ENG -->|"otherwise"| ORA["Go oracle<br/>oracle.go"]
    RUST --> RES["GSR1 frame<br/>findings + may-return-nil"]
    ORA --> RES
    RES --> DIAG["dedup, suppress, sort<br/>errcheck.go"]
    RES --> FACT["export FuncFact"]
```

### 2.1 What the AST scan finds

SSA erases source structure that these rules need: whether a result was *explicitly* assigned to `_`, whether a statement was a `defer` or `go`, which `err :=` shadows which outer variable. [`astscan.go`](../passes/errcheck/astscan.go) walks each function body (not descending into nested function literals, which are separate SSA functions and are scanned on their own; `walkNoNestedClosures`) and produces a `funcASTInfo` with four tables:

- `unhandled`: discarded error-returning calls from expression, `go`, and `defer` statements (ERR001 candidates);
- `closes`: discarded `Close() error` calls, with a flag for `defer` (ERR005 candidates);
- `blanked`: `(T, error)` assignments whose error was bound to `_` (ERR002 blanked candidates);
- `shadows`: inner `err :=` declarations that shadow an outer error variable still read afterwards (ERR003 candidates).

Each entry is keyed by the call's `Lparen` position, which is the join key back to the SSA call instruction.

### 2.2 What the SSA lowering produces

[`lower.go`](../passes/errcheck/lower.go) turns each `*ssa.Function` into one `gusseterr.FuncIR` (`lowerFunc` in `lower.go`). Functions with no blocks (external or bodyless) are emitted with only their flags, so the solver can still seed their summaries.

The IR is deliberately small and slot-based:

- **Slots.** Every SSA value that matters gets a numeric slot with flags `SlotIsError`, `SlotInitMayNilParam`, `SlotInitWritable`.
- **Tuples.** Each `(T, error)` call gets a `TupleMeta` (error slot, call-site id, flags `TupleErrBlanked`, `TupleIORead`).
- **Blocks.** Each SSA basic block becomes a `BlockIR`: slot-level phis, a list of ops, and one terminator (`Jump`, `Cond`, `Return`, `Stop`). Conditions are classified to `CondIsNil`, `CondNotNil`, `CondGtZero` or `CondOpaque` so the solver can refine on branch edges.
- **Ops.** The eleven operation kinds (`OpUnhandledErr`, `OpBindTuple`, `OpBindErr`, `OpAssignSlot`, `OpCallConcretePtr`, `OpObserveErr`, `OpUseCompanion`, `OpShadowErr`, `OpBoxConcreteErr`, `OpMarkWritable`, `OpUnhandledClose`; the `Operation kinds` constants in `wire.go`) are the transfer instructions. The AST facts become ops here: a matched `unhandled` call becomes `OpUnhandledErr`, a matched close becomes `OpUnhandledClose` with `IsDefer`, a matched shadow becomes `OpShadowErr`.
- **Sites.** Each finding-capable op carries a `SiteID` indexing `packageBuilder.sites` (position plus a human description). Site 0 is reserved (`newPackageBuilder` seeds `sites` with an empty entry). The solver never sees source positions; it returns `(function index, site id, rule, sub-kind)` and the Go side maps back.

The solver sees an abstract program, not Go. Everything that needs `go/types` knowledge (what counts as an error type, which callees are writable producers, which calls never return) is decided during lowering.

### 2.3 What the solver tracks

The solver is a two-phase monotone fixpoint (`solve_package` in `rust/gosree-errsolve/src/lib.rs`; mirrored by `SolveOracle` in `oracle.go`):

1. **Interprocedural summary phase.** For every function whose result is a concrete error pointer, iterate until the per-function `may_return_nil` bit stabilises. The bits only flip `false` to `true`, so this needs at most one changing sweep per function plus one unchanged sweep to confirm; the sweep cap is therefore derived from the function count (`funcs.len() + 1`, a proven bound, in both engines), a function is re-solved only after one of its callees flipped, and a chain of any valid length (up to `MaxFuncs`) converges. Missing the cap is an invariant violation that fails the package with `call-graph summary fixpoint did not converge` instead of exporting unconverged (optimistic) summaries; it is unreachable on a valid frame and is exercised through the internal capped entry (`solve_package_capped`, `solveOracle`). A sweep visits the dirty functions in index order from two min-heaps (those ahead of the sweep's position, and those behind it, which wait for the next sweep), not by scanning every index: the scan made a caller-before-callee chain cost one pass over the whole package per function, which is quadratic (in the Rust solver 0.3 s at 16,384 functions and 44 s at 262,144, measured with `public_entry_converges_on_chains_up_to_max_funcs` on the scan with only the limit raised). The heaps visit the same functions in the same order in the same sweeps (`TestHeapSweepsMatchScanSweeps` pins the summaries and the exact sweep count against the scan on random call graphs), and phase 1 costs O((solves + call edges) x log functions). The number of solves is not linear in the function count. A function is solved again in every sweep in which one of its callees flipped, and there can be up to one sweep per function. So a function that calls every member of a caller-before-callee chain is solved about once per chain member, each time over all of its ops. Measured through the native engine (`NativeActive`), that hub-and-chain shape took 186 s at 262,144 functions (15 MB frame, 217 MB peak RSS). No whole-package work budget bounds this, and the analyzer passes no deadline to the solve. A 262,144-function caller-before-callee chain takes about 0.16 to 0.19 s in the Rust solver (`public_entry_converges_on_chains_up_to_max_funcs`) and about 0.3 s end to end through gusset including encoding (`TestNativeCallgraphChainsConverge`). Bodyless concrete-error-pointer functions and functions flagged `FuncExternalMayNil` are seeded `true`.

   **Update 2026-11-12 (ft-5e61): phase 1 runs callee-first and has a work budget.** The paragraph above describes the index-order phase 1 of `f0dea98`; the history in it stands, and `TestHeapSweepsMatchScanSweeps`, which it cites, was replaced by `TestSCCPhase1MatchesScanSummaries` (the summaries are still pinned against the scan; the exact sweep count is not, because the order that produced it is gone). Phase 1 now computes the strongly connected components of the call graph (an iterative Tarjan search over the `CallConcretePtr` edges, restricted to functions that can still flip; recursion would overflow the stack on a 262,144-function chain) and solves them in reverse topological order, callees first. A function outside a cycle is solved exactly once, because every callee outside its component is final before it is first solved: the hub-and-chain shape that took 186 s now costs exactly one solve per function (`TestPhase1WorkIsLinearOnHubAndChain`: 3.0 work units per function at 4,096, 16,384 and 65,536 functions; on `f0dea98` the same counter read 4,101.0 and 16,389.0 per function at 4,096 and 16,384, a 16.0x growth for 4x the package). Inside a component the dirty-worklist sweeps of the old order are kept, restricted to its members, and (since the adversarial pass of the same day) visited in the callee-first order of the search itself, not in function-index order: see the second update below. The least fixpoint is unchanged: summaries are monotone and each function's result depends only on its callees' summaries, so any order that finishes with every function stable reaches it (`TestDirtyFlagSummariesMatchNaiveSweeps`, `TestSCCPhase1MatchesScanSummaries`, `TestPhase1ShapesMatchNaiveAndEngine` and the Rust `phase1_matches_the_naive_solver_on_random_call_graphs` compare it with the naive solver). `max_callgraph_iters` (`CallgraphBudgetExceeded`, `ErrCallgraphBudgetExceeded`) is kept as an invariant check and now applies to each component on its own; the public entry point passes `funcs.len() + 1`, which bounds every component, and the check is reachable only through a cycle (`callCycle`, `call_cycle`, `hubLadder`), because an acyclic chain is one component per function and needs two sweeps each at any length.

   A component that is itself a cycle can still be quadratic, and a whole-package **phase-1 work budget** bounds it. The unit is deterministic and machine-independent: a function's ops plus its state cells, `blocks x max(slots, 1)` (the product `MaxStateCells` bounds, because that is what a solve of it costs), charged once per phase-1 solve of it. The budget is `Phase1WorkFactor` (64) times the package's total of that, and at least `Phase1WorkFloor` (1,048,576). It is checked after every solve, in both engines, in the same order, so both refuse exactly the same packages at the same solve. There is no wall-clock deadline: it would make findings depend on the load. A package over it fails with `phase-1 work budget exceeded: <work> work units against a budget of <budget> (ops plus blocks x max(slots, 1) of every function solved; the budget is 64 times the package's total of that, at least 1048576)` (`SolveError::WorkBudgetExceeded`, `ErrWorkBudgetExceeded`; the Go oracle prints the same text).

   **Update 2026-11-12, second (ft-5e61, after the adversarial pass).** Four things changed.

   *The order inside a cycle.* The first version of this change ordered the members of a component by function index. A hub calling every member of a caller-first chain that closes back on the hub (`hubChain(n, ..., closed)`) is one cycle, and in index order it was re-solved once per member: it was refused by the budget from n = 1,024, a package `f0dea98` solved. The cause was not the factor but the same caller-first pathology inside the component that the component order had fixed between components. Members of a component are now ordered by the reverse finish order of the depth-first search over callers (`call_sccs`, `callSCCs`), the sweep heaps hold the rank in that order, and a flipped function's callers are queued in the current sweep when they rank after it. The closed hub and chain is now linear (`TestClosedHubChainIsLinear`, `closed_hub_and_chain_is_linear`): 1,025 solves and 4,098 work units at n = 1,024, 4,097 and 16,386 at 4,096, 16,385 and 65,538 at 16,384, work/size 1.33 each time, in both index orders of the hub. The ordering is a heuristic inside a cycle: a back edge of the search against the order costs one more sweep. `hubLadder` (a hub calling every member of a chain whose members call both neighbours and the hub) puts a back edge at every step, needs one sweep per member and re-solves the hub in every sweep. It is quadratic in `f0dea98` too (1,062,891 work units at 1,024 functions, 4,027,979 at 2,000), has work/size 38.7 at 256, 75.3 at 512, 148.4 at 1,024 and 294.7 at 2,048, and the budget refuses it from about 1,000 functions, where its work passes the floor (`TestHubLadderFailsClosed`, `hub_ladder_fails_closed_after_bounded_work`): that is the shape the budget legitimately refuses, and a package like it that `f0dea98` solved is now refused with the message above. Over the 1,500 random call graphs of the adversarial test the new order does 362,736 work units against the index-order scan's 450,613, though 6 graphs do up to 1.3 times the scan's work.

   *The unit.* It counted blocks plus ops, so a 2,048-block function with 4,096 slots (8.4 M state cells, 2.3 GB allocated by the oracle, 250 to 700 ms) counted the same as one with 1 slot (3 MB, 2 ms). The unit is now ops plus blocks x max(slots, 1), and the factor was re-measured with it (work over package size, phase 1 only): this repository's 269 packages with tests 0.004 at most, the standard-library sample (319 packages) 0.004, the 922 packages ScholarLM `bb60b53` `backend/go_orchestrator` analysis visits (`internal/wisdev` and its dependencies, with tests) 0.437 at most, and the synthetic random call graph in which every function returns a concrete error pointer (giant cycles, 1,000 to 200,000 functions) 1.000. A factor of 64 leaves 146 times the worst real ratio and 64 times the worst synthetic one. The floor stays 1,048,576.

   *Errors a caller can classify.* `gusseterr` exports `ErrWorkBudgetExceeded`, `ErrDecodedBytesExceeded`, `ErrCallgraphBudgetExceeded`, `ErrIterationBudgetExceeded`, `ErrResponseTooLarge` and `ErrLimitExceeded` (every count, size and frame bound of Section 3.3). Both engines return errors that wrap them with identical text. The oracle builds them directly. The native path maps the solver's error back: the Rust engine hands gusset `<code>: <text>` (`SolveError::wire_message`, with `code` one of `work_budget_exceeded`, `decoded_bytes_exceeded`, `callgraph_budget_exceeded`, `iteration_budget_exceeded`, `response_too_large`, `limit_exceeded` and the malformed-frame codes), and `engineRefusal` in `engine_unix.go` maps a known code to the sentinel and returns the text without gusset's `gusset error [1]:` prefix, wrapping the transport error too. The code is a protocol field the engine writes and the Go side reads by an exact lookup; gusset's FFI reports one engine-error status for all of these, so the code is the structured key available. Every limit message now names its bound (`GSE1 limit exceeded: num_ops over the bound of 262144`; `CFG worklist iteration budget exceeded in func 7 (bound 250000 steps)`). `passes/errcheck` wraps the failure with the package: `safeerr solver failed on package <path>: <error>`.

   *Cancellation.* `check_cancel` is polled before every phase-1 solve as well as per component and per sweep, so a sweep of many functions cannot run unpolled between two sweeps. A context check costs 4 to 11 ns in Go; a phase-1 solve of the 20,000-function cycle costs about 1.3 to 3 microseconds, and two runs of that solve differed by 2x (26 ms and 60 ms, under load), so the poll is under the noise.

   *Verification (2026-11-12, after the adversarial pass).* `cargo fmt --check`, clippy `-D warnings`, `cargo test --workspace` (25 unit tests, 6 + 3 + 9 + 2 integration tests, 0 failures) and the release build; `go vet ./...`; `go test -count=1 ./internal/gusseterr/... ./passes/errcheck/...` with cgo (against the rebuilt library) and with `CGO_ENABLED=0`, adversary tests included. Historical `f0dea98` comparison data (`BenchmarkSolvePackageAB` on 2026-11-12, six interleaved runs of `f0dea98` vs this change; allocations are deterministic while timing was under machine load): the Rust engine was unchanged at 8 allocs/op and 16,704 B/op (200 functions) and 7 allocs/op and 8,472 B/op (50 functions); the Go oracle went from 87,126 to 85,413 allocs/op and 5,700,726 to 5,600,274 B/op (200 functions), and from 18,977 to 17,954 allocs/op and 1,242,729 to 1,183,612 B/op (50 functions). For current `BenchmarkSolvePackageAB` numbers (all 10 sweep sizes and 4 execution modes with `benchstat` medians and spreads), see [`docs/benchmarks/solver-ab-2026-12-27.txt`](benchmarks/solver-ab-2026-12-27.txt).

2. **Diagnostic phase.** With summaries converged, solve each function's CFG once more with finding collection on, then sort and deduplicate findings.

Within a function, each slot carries a **product of five small lattices** (`SlotCell` in `lib.rs`; the oracle mirrors them under `// Abstract lattice types` in `oracle.go`). Every lattice has a `Bot` element for "not yet reached" and a `join` that is monotone:

| Domain | Elements | Answers |
|--------|----------|---------|
| `Origin` | `Bot`, `Safe`, `Single(tuple)`, `UncheckedMix(tuple)`, `Blanked(tuple)` | Is this companion value backed by a proven-nil error? Which tuple does it come from? |
| `NilVal` | `Bot`, `MustNil`, `NonNilChecked`, `NonNil`, `MayNil` | Nil-ness of an error or concrete error pointer, with a transient `NonNilChecked` state for "just compared `!= nil`" |
| `ErrVar` | `Bot`, `Clean`, `Unread(site)` | Does this error variable hold an assigned-but-unread error? |
| `Writable` | `Bot`, `ReadOnly`, `Writable` | Has this resource been opened for or written to? |
| `ErrLink` | `Bot`, `Tuple(id)`, `None` | Which tuple's error does this slot alias, if exactly one? |

A function's abstract state is a vector of `SlotCell`s plus a `reachable` flag. The function entry state sets every slot to `Origin::Safe`, `NilVal::MayNil`, `ErrVar::Clean`, `ErrLink::None`, with `Writable` from `SlotInitWritable`. Branch edges refine by `CondIsNil` / `CondNotNil` / `CondGtZero`; block entry applies phi joins; `promote_tuple` turns `Single(t)` into `Safe` once the paired error is proven nil.

Two deliberate details are worth knowing:

- The join of two disagreeing origins is conservative: `Single(a) ⊔ Single(b)` becomes `UncheckedMix(min(a, b))`, and any `Blanked` dominates. Taking the minimum keeps the join commutative and makes the reported tuple deterministic.
- Tuples bound on mutually exclusive paths whose error slots are merged by a phi share one identity. Lowering gives each call site its own tuple id and each SSA call its own error slot, so `if c { v, err = f() } else { v, err = g() }; if err != nil { return }; use(v)` reaches the check with `ErrLink::Tuple(a) ⊔ Tuple(b) = None` and `Origin::Single(a) ⊔ Single(b) = UncheckedMix`, and the check could no longer promote the companion (a false ERR002, contrary to the rule that a use is rejected only on a path where `err == nil` has not been established). Before solving, both engines map each tuple to the smallest id in its class (`canonical_tuples` in `lib.rs`, `canonicalTuples` in `oracle.go`): slots joined by phis are one class, and tuples with the same flags in one class merge only when their bind blocks are pairwise unreachable from one another (so `a, err := f(); if retry { _, err = g() }; if err != nil { return }; use(a)` is still reported, since `f`'s error is not proven nil on the retry path). Binds inside a loop reach each other through the back edge and are not merged, and a class of more than 64 tuples is left unmerged (`MAX_CANON_CLASS`); both remain as before. A use after only one branch bound the tuple (`if c { v, err = f() }; if err != nil { return }; use(v)`) is also unchanged by this rule and still reported.
- Deferred closes are recorded with whether the resource was writable *at registration* and resolved after the CFG converges (`deferCloseRec` in `oracle.go`, `deferred_closes` in `lib.rs`), so a `Write` after `defer f.Close()` still counts. The `er_close` stress family covers this case ("post-defer mutation", `tests/stress/testdata/src/er_close/close.go:1-2`).

The nilerr check (ERR003, `SubERR003Nilerr`) is performed at `Return` terminators flagged `RetLiteralNilErr`, in a function that returns an error, when some error slot is still in the `NonNilChecked` state (the oracle's post-fixpoint pass in `oracle.go`).

### 2.4 Back on the Go side

`run` maps each finding to its `siteMeta`, applies three filters, and reports in deterministic order (`run` in `errcheck.go`):

1. a finding whose site has no valid position is dropped;
2. one finding per `(file, line, rule, sub-kind)` is kept;
3. a finding on a suppressed position is counted as muted instead of reported.

Blanked-companion findings are re-attributed to the assignment that discarded the error (`blankedCallSite`) rather than to the use. Diagnostics are sorted by file, line, column, message. If the solver returns an error, `run` returns `safeerr solver failed: ...` and the analysis fails (`run` in `errcheck.go`); there is no silent fallback to "no findings".

---

## 3. Wire Format

The Go lowering and the Rust solver exchange two little-endian binary frames. Both sides carry the same limits and decode strictly; the Go side is [`wire.go`](../internal/gusseterr/wire.go) (encoder, response decoder) plus `DecodePackage` in `oracle.go` (request decoder used by the oracle); the Rust side is `decode_package` / `encode_result` in `lib.rs`.

`NoneU32` is `0xFFFFFFFF`, used as the "no slot" sentinel (for example `RetSlot` of a return that carries no slot).

### 3.1 Request frame (`GSE1`)

```
"GSE1"                       4 bytes magic
num_funcs                    u32
per function:
  flags                      u8     FuncReturnsError | FuncReturnsConcreteErrPtr | FuncExternalMayNil
  num_slots                  u32
  num_tuples                 u32
  num_blocks                 u32
  slot_flags[num_slots]      u8 each
  tuples[num_tuples]         { err_slot u32, call_site_id u32, flags u8 }
  blocks[num_blocks]:
    terminator               tag u8, then by tag:
                               0 Jump    target u32
                               1 Cond    true_bb u32, false_bb u32, cond_kind u8, cond_slot u32
                               2 Return  site_id u32, ret_slot u32, ret_flags u8
                               3 Stop    (no payload)
    num_phis                 u32
    phis[]                   { dst_slot u32, arity u16, incoming[arity] { pred_bb u32, src_slot u32 } }
    num_ops                  u32
    ops[]                    { kind u8, site_id u32, payload by kind }
```

Note the order inside a block: the terminator comes **before** the phis and ops.

Fixed sizes, checked against the encoder's output: the request header is 8 bytes; a function header is 13 bytes (`flags` plus three `u32` counts); a tuple is 9 bytes; terminators are 5 (`Jump`), 14 (`Cond`), 10 (`Return`) and 1 (`Stop`) bytes; a phi is 6 bytes plus 8 per incoming edge; every op starts with a 5-byte header (`kind`, `site_id`) before its payload.

Op payloads (`EncodePackage` in `wire.go`):

| Op (kind) | Payload |
|-----------|---------|
| `OpUnhandledErr` (1) | none |
| `OpBindTuple` (2) | `tuple_id u32`, `err_slot u32`, `n u16`, `companions[n] u32` |
| `OpBindErr` (3), `OpObserveErr` (6), `OpUseCompanion` (7), `OpBoxConcreteErr` (9), `OpMarkWritable` (10) | `slot u32` |
| `OpAssignSlot` (4) | `dst u32`, `src u32`, `nil_hint u8`, `writable_hint u8` |
| `OpCallConcretePtr` (5), `OpShadowErr` (8) | `slot_a u32`, `slot_b u32` (for `OpCallConcretePtr`, `slot_b` is the callee function index) |
| `OpUnhandledClose` (11) | `res_slot u32`, `is_defer u8` |

`nil_hint` takes `AssignNilCopy`, `AssignNilNonNil`, `AssignNilMayNil`, `AssignNilMustNil`.

### 3.2 Response frame (`GSR1`)

```
"GSR1"                       4 bytes magic
num_funcs                    u32
may_return_nil[num_funcs]    u8 each, must be 0 or 1
num_findings                 u32
findings[num_findings]       { func_idx u32, site_id u32, rule u8, sub u8, 0 u8, 0 u8 }   12 bytes
```

`DecodeResult` requires the frame length to equal the header plus exactly `num_findings * 12` bytes, and rejects any `may_return_nil` byte other than 0 or 1 (`DecodeResult` in `wire.go`). Findings come back already sorted and deduplicated, so the byte output of two correct engines is identical; that is what the parity test compares.

### 3.3 Limits

The same constants appear in the `const` block at the top of `wire.go` and the `MAX_*` constants at the top of `lib.rs`:

| Limit | Value |
|-------|-------|
| `MaxFuncs` (per package frame) | 262,144 |
| `MaxFrameBytes` (per request frame) | 1,073,741,824 (1 GiB, `gusset.MaxBufferBytes`) |
| `MaxSlots` (per function) | 262,144 |
| `MaxTuples` (per function) | 16,384 |
| `MaxBlocks` (per function) | 32,768 |
| `MaxPhisPerBlock` | 16,384 |
| `MaxPhiArity` | 4,096 |
| `MaxOpsPerBlock` | 262,144 |
| `MaxCompanions` (per `OpBindTuple`) | 256 |
| `MaxIterationsPerFunc` (worklist steps) | 250,000 |
| `MaxStateCells` (per function, blocks x slots) | 8,388,608 (2^23) |
| `MaxDecodedBytes` (decoded size of one frame, by the cost model below) | 2,147,483,648 (2 GiB, 2 x `MaxFrameBytes`) |
| `MaxResponseBytes` (per `GSR1` response) | 1,073,741,824 (1 GiB, `gusset.MaxBufferBytes`) |
| `Phase1WorkFactor` x package size, at least `Phase1WorkFloor` | 64 x (blocks + ops), at least 1,048,576 |

`MaxStateCells` exists because the worklist keeps four full abstract states per block (entry, exit and up to two outgoing edges). Each state is `num_slots` cells; a cell is 28 bytes in Rust (`size_of::<SlotCell>()`, asserted by a unit test), so one (block, slot) cell costs at most `4 x 28 = 112` bytes: 2^23 cells is at most 896 MiB (0.875 GiB) of Rust solver state for the largest function. The Go oracle costs more per cell (it clones a state per step): peak RSS at the budget was measured by the review at 1.3 to 1.6 GiB for the shapes 2048 x 4096, 32768 x 256 and 8192 x 1024 blocks x slots, against about 0.9 GiB for the Rust engine. So the roughly 1 GiB target holds for the Rust engine only; the oracle (the no-cgo engine) overshoots it by up to 0.6 GiB. The budget was not lowered, and reducing the oracle's bytes per cell was not attempted. The two per-function limits alone allowed 32,768 x 262,144 = 2^33 cells. Measured with `gosree -safeerr` on one function of N sequential `if err := step(i); err != nil { return err }` (2N+1 blocks and 2N+1 slots): at N=1000 (4.0M cells) peak RSS was 416 MB in the Rust engine and 603 MB in the oracle, at N=2000 (16M cells) 1.43 GB and 1.93 GB. Solver state is allocated per function and dropped before the next function is solved, so the budget is a bound on the largest function, not a sum over `MaxFuncs`. In Rust the state vectors are allocated with `try_reserve_exact`, so a refused allocation is `SolveError::AllocationFailed` rather than an abort; Go cannot recover from an allocation failure, so the oracle relies on the budget alone.

`MaxFuncs` was 16,384 until ScholarLM's `internal/wisdev` with its tests (18,973 functions) failed every `-tests` run on it. It is the one limit that grows with the package rather than with one function. Every per-package structure is linear in it: summary bits, caller lists and the heaps are per function, the wire counts are `u32`, and the only `u16` fields on the wire are a phi's arity and a tuple's companion count, both bounded far below 65,536 (`MaxPhiArity`, `MaxCompanions`). Phase-1 time is not linear in it (item 1 of Section 2): the worst shape measured took 186 s at the new limit. ScholarLM `bb60b53` with tests, `internal/wisdev` included, is analysed in 52 s at 8.7 GB peak RSS for the whole module (`gosree-corpus -tests`, 2026-11-12). The value is set from real packages with headroom (about 14 times the largest seen), and a package over it still fails closed. `MaxFrameBytes` bounds the request frame, not everything the frame costs. The decoded program is larger than its frame: a 100 MiB frame of minimal ops decoded to 1,139 MiB of live heap in the Go decoder (11.4 times), and the Rust decoder's expansion is not measured. So a frame near the limit can cost several GiB beyond its own bytes. 1 GiB is the largest payload gusset hands the linked engine (`gusset.MaxBufferBytes`; `CallBytes` refuses more), and the encoder (checked after each function, so it stops within one function of the bound) and both decoders (before reading a byte) refuse a larger frame, so the build without cgo refuses what the native build could not be sent instead of solving it. The response frame has no limit of its own in either engine: gusset refuses a result over 1 GiB, so the native build fails closed on one, while the oracle would return it. A response is 12 bytes per deduplicated finding plus one byte per function, so reaching 1 GiB takes tens of millions of findings from a frame of hundreds of megabytes; no real package comes near it, and this difference between the builds is left open.

**Update 2026-11-12 (ft-5e61): decoded size, encoder and response bounds.** The paragraph above says a frame near `MaxFrameBytes` can cost several GiB beyond its own bytes; that is now bounded. Both decoders charge the bytes of each structure they are about to build against `MaxDecodedBytes` (2 GiB) *before* allocating it, with the same cost model and in the same order, and refuse with `GSE1 limit exceeded: decoded_bytes`. The model charges `DecodedFuncBytes` 96 per function plus one byte per slot and `DecodedTupleBytes` 12 per tuple, `DecodedBlockBytes` 96 per block, `DecodedPhiBytes` 32 per phi and `DecodedPhiEdgeBytes` 8 per phi edge, `DecodedOpBytes` 56 per op and `DecodedCompanionBytes` 4 per companion slot. Each figure is at least the in-memory size of the record in both engines (`TestDecodedSizeModelCoversRecords`, `decoded_size_model_covers_the_rust_records`); the Go records are the larger, so the model is Go's. The worst expansion is therefore 11.2 decoded bytes per frame byte (a 5-byte op charges 56; a 9-byte empty block charges 96, 10.7), so a densely packed frame over about 190 MiB is refused while a 1 GiB frame of mostly slot flags or phi edges is accepted. Measured on `f0dea98` with 40 functions of 262,144 minimal ops (a 50 MiB frame), the Go decoder allocated 3.2 GB in total (`TotalAlloc`, which counts the garbage of slice growth; the earlier measurement of live heap was 11.4x), against a charge of about 0.6 GB for the same frame. `TestDecodedBoundExactAndOneOver` and `decoded_bound_exact_and_one_over` decode a frame at a bound equal to its cost and refuse it one byte under; Since the adversarial pass both decoders allocate every slice and `Vec` at exactly its claimed count (no append growth), after checking that the bytes left in the frame can hold that many records (`need`, at least 13 bytes per function, 9 per tuple or block, 6 per phi, 8 per phi edge, 5 per op and 4 per companion), so a count the frame cannot back is a truncation error before anything is allocated, and the charge is what the decoder holds: the live decoded heap after a decode is 1.04 times the charge in Go and 0.71 times it in Rust (a block of 129 ops, the worst case for the old growth, `TestAdv5e61DecodedHeapAgainstCharge`, `decoded_heap_against_charge`; it was 2.16 and 1.41 times). Both engines charge identically: the same model, the same order, and the cost, frame length and package size of one package are pinned to the same numbers in both (`TestDecodedModelGoldenMatchesRust`, `model_matches_the_go_golden`). `TestHostileCountsAreRefusedBeforeTheyAllocate` shows a frame that claims 262,144 ops and carries none is refused at the charge (and decodes nothing under the real bound). The encoder no longer overshoots: `encodePackage` sizes each function (`funcWireSize`, no allocation) before appending it, refuses if the frame would pass the bound, and grows its buffer to no more than the bound. On `f0dea98` a package whose last function crossed a 4,096-byte bound allocated 6.6 MB before refusing; now it allocates less than 2 x the bound (`TestEncoderRefusesBeforeOvershooting`). Peak memory of one solve is the decoded program plus the largest function's solver state: at most `MaxDecodedBytes` (2 GiB by the model; about 2.1 GiB live in Go, at most about 1.4 GiB in Rust) plus `MaxStateCells` x 112 bytes in Rust (896 MiB) or 1.3 to 1.6 GiB in the Go oracle, so about 3.7 GiB for the oracle and 2.3 GiB for the Rust engine at the extreme, against the roughly 1 GiB solver-state target, which holds for the state alone. The extremes need a frame over 190 MiB of densely packed ops; the largest real frame measured is far below them. ScholarLM `bb60b53` `backend/go_orchestrator`, `internal/wisdev` with its tests (18,973 functions), measured with a throwaway frame dump (2026-11-13): a 5,761,732-byte (5.5 MiB) frame whose modelled decoded size is 24,511,516 bytes (0.023 GiB, 1.1 percent of the bound, 4.3 times the frame), with a phase-1 package size of 4,197,087 work units. The response frame now has the cap the native path has: gusset refuses an engine output over 1 GiB with `output N bytes exceeds maximum M bytes`, and `SolveFrameOracle` and the Rust `solve_frame` refuse before encoding with the same text (`TestOracleResponseCap`, `response_cap_is_refused_before_encoding_with_the_native_text`; the text is the same in both engines and wraps `ErrResponseTooLarge`); the cap itself is not reachable in a test through the native engine, which would need a 1 GiB response.

`EncodePackage` refuses to emit a frame that violates a limit. The Rust decoder and the Go oracle's `DecodePackage` independently reject bad magic, truncation, trailing bytes, out-of-range enum tags, out-of-bounds slot or block indices, and over-limit counts, including the `MaxStateCells` product (`SolveError` in `lib.rs`). Exhausting the worklist budget for a function (`IterationBudgetExceeded`) or the call-graph sweep cap (`CallgraphBudgetExceeded`) is an error, not a quiet truncation.

---

## 4. Engine Selection and Safety

Both engines expose the same surface (`Solve`, `SolveFrame`, `Check`, `SelfTest`, `Close`, `Shutdown`, `NativeActive`, `Opens`, `Crossings`, `DrainLogs`, `RustAllocatedBytes`) and are selected purely by build tags:

| Build | File | Engine |
|-------|------|--------|
| `(linux \|\| darwin) && cgo` | [`engine_unix.go`](../internal/gusseterr/engine_unix.go) | in-process Rust solver through Gusset; `NativeActive()` is true |
| `!(linux \|\| darwin) \|\| !cgo` | [`engine_other.go`](../internal/gusseterr/engine_other.go) | `SolveFrame` runs the Go oracle; `Solve` runs `EncodePackage`, then `SolveFrame`, then `DecodeResult`, exactly as the native build does; `NativeActive()` is false; `Opens`, `DrainLogs`, `RustAllocatedBytes`, `Close`, `Shutdown` are no-ops or zero |

There is no runtime flag to switch between them: a binary has the native engine if and only if it was built on Linux or macOS with `CGO_ENABLED=1` (`cgo` tag enabled).

### 4.1 The native engine

**Registration.** The first call that needs a handle runs `register()` once (`sync.Once`), which calls the Rust export `gosree_gusset_init` (`register` in `engine_unix.go`). The cgo directives `#cgo noescape` and `#cgo nocallback` apply to it, and it is the only symbol in `internal/gusseterr/exports.txt`. On the Rust side (`gosree_gusset_init` in `rust/gusset-engine/src/lib.rs`) it installs the solver as Gusset's global engine handler (opcode 0) and registers one more opcode, `OPCODE_SELF_TEST_PANIC` (`0x7fff_0001`), whose handler intentionally panics. It is idempotent via a `OnceLock` and returns the number of failed registrations.

**Pooling.** `sharedHandle()` lazily opens one process-wide `gusset.Handle` with `gusset.WithPoolSize(poolSize)`, where `poolSize = 4`, and `gusset.WithAllowedOpcodes(opcodeSolve)` (`defaultOpenHandle` in `engine_unix.go`). All callers share it. Opens are counted (`Opens()`), and each `SolveFrame` attempt counts one FFI crossing (`Crossings()`). One package is solved in one batched frame, so a package costs one crossing in the normal case.

**Inline versus buffer transport.** Every frame goes through `Handle.CallBytes`. Gusset copies a frame of up to `gusset.MaxInlineBytes` (4096) bytes inline; it copies a larger one into a temporary Rust-owned buffer, which it frees before the call returns. The response is Go memory in both cases. Gusset holds the handle's lock during the copy, so a concurrent `Close` cannot free the buffer under it.

**Opcode pinning.** The shared handle accepts only opcode 0 (`gusset.WithAllowedOpcodes(opcodeSolve)`), so a caller-supplied context cannot route a solve to the panic opcode. `SolveFrame` does not override the opcode of the caller's context: a context that carries another one gets an error matching `gusset.ErrOpcodeNotAllowed`, and the handle stays usable.

**Panic containment.** The workspace builds with `panic = "unwind"` in both profiles (`rust/Cargo.toml`), so a Rust panic is caught by Gusset's firewall and surfaces in Go as `gusset.ErrPanic`; the handle is then poisoned (`gusset.ErrPoisoned`). `SolveFrame` treats either as fatal for that handle: it calls `retire(h)`, which atomically clears the shared pointer and closes the handle on a background goroutine, and returns the error. It does **not** retry a poisoned call. The next `SolveFrame` opens a fresh handle. `SelfTest` proves this end to end on a throwaway one-slot handle bound to the panic opcode: the first call must return `ErrPanic`, the second `ErrPoisoned`, and the shared handle must still pass `Check` afterwards (`SelfTest` in `engine_unix.go`).

**Reopen and retry.** If a call fails with `gusset.ErrClosed` while the package-level `closed` flag is still false (the shared handle was closed under it), `SolveFrame` retries exactly once with a freshly resolved handle (`SolveFrame` in `engine_unix.go`). After `Close` or `Shutdown`, `sharedHandle()` returns `ErrClosed` and no new handle is opened. `Shutdown(drain)` marks the engine closed, calls `gusset.Shutdown(drain)`, then `Close`.

**Context and cancellation.** A nil context is rejected up front. The context passes through to Gusset, and inside Rust the registered handler checks `ctx.check()` before solving and hands the solver a cancellation probe (the handler installed by `gosree_gusset_init`). The solver polls it once per call-graph iteration, once per function in the diagnostic phase, and every 64 worklist steps inside a function (`solve_package` and `solve_function` in `lib.rs`); a cancelled solve returns `SolveError::Cancelled`. The oracle polls `ctx.Err()` at the same three points (`SolveOracle` and its per-function solver in `oracle.go`). The analyzer itself solves with `context.Background()` (`run` in `errcheck.go`): an `analysis.Pass` carries no context or deadline, so there is nothing to pass, and cancellation matters to library callers and tests (`TestCancelledContextPropagates`), not to a normal `gosree` run. The per-function iteration cap, the call-graph cap and `MaxStateCells` are the bounds on a normal run.

**Fail-closed decoding.** A malformed frame produces an error from the engine, and it must not poison the shared handle. `TestMalformedFramesFailClosedWithoutPoisoning` sends empty, bad-magic, over-limit and trailing-byte frames, then confirms `Check` still passes.

**Observability.** `DrainLogs` empties Gusset's Rust log ring into an `io.Writer`; `RustAllocatedBytes` reports live Rust heap bytes tracked by the `Counting<System>` global allocator that the `libgusset.a` umbrella installs (`ALLOCATOR` in `rust/gusset-engine/src/lib.rs`).

### 4.2 The pure-Go oracle

[`oracle.go`](../internal/gusseterr/oracle.go) is a Go port of the solver: its own frame decoder (`DecodePackage`), the same five lattices, the same two phases, the same limits, and `SolveFrameOracle` as the byte-in, byte-out entry point. It has two jobs: it is the engine on non-unix or non-cgo builds, and it is the reference the native engine is tested against. Its package comment calls it "bit-exact" (the `gusseterr` package comment in `wire.go`); the evidence for that claim is the parity test in Section 5.1, not the comment.

---

## 5. Verification

### 5.1 Oracle parity and engine tests

[`parity_test.go`](../internal/gusseterr/parity_test.go) is the contract between the two engines.

| Test | What it establishes |
|------|---------------------|
| `TestDifferentialParityRandomizedCFGs` | 250 seeded random packages are encoded once, solved by both engines, and the response **bytes** must be equal. Every 25th trial uses a larger package (40 functions of 18 blocks) so that frames above 4 KiB go through a temporary Rust buffer; the test fails if it never saw both a small and a large frame. |
| `TestConcurrentGoroutineStress` | 32 goroutines hammer the shared handle with 15 iterations each; every response must equal the oracle's. |
| `TestSelfTestAndPanicFirewall` | `SelfTest` (including the induced Rust panic), log draining, `Opens() >= 1`, and a non-zero Rust allocation count. |
| `TestMalformedFramesFailClosedWithoutPoisoning` | Bad frames fail on both engines and leave the handle usable. |
| `TestCancelledContextPropagates` | A pre-cancelled context fails both `Solve` and `SolveOracle`. |
| `TestStateCellBudgetHoldsInBothEngines` | A function over `MaxStateCells` is refused by the encoder, both decoders and `Solve`, even though each factor is within its own limit; exactly on the budget is accepted. |
| `TestSolveEnforcesLimitsOnEveryBuild` | `Solve` rejects an over-limit package and an out-of-range slot with an error on the no-cgo build too. |
| `TestOracleCallgraphCapFailsClosed`, `TestPublicCallgraphCapScalesWithFuncCount`, `TestNativeCallgraphChainsConverge`, `TestCallgraphCapBoundary` | The non-convergence error is reachable through the internal capped entry, while chains of 4,097 and `MaxFuncs` functions converge in both engines through the public entry. |
| `TestHeapSweepsMatchScanSweeps` | On 400 random call graphs (cycles, self-calls, callees on both sides of their callers) the heap-driven phase 1 gives the summaries of the index scan it replaced, converges within the scan's sweep count and reports non-convergence with one sweep fewer. |
| `TestPackageOverOldFunctionLimitSolves`, `TestFunctionCountLimitIsExact`, `TestFrameByteLimitFailsClosed` | A 20,480-function package with errors propagated across functions in both index directions solves with the exact expected summaries and ERR004 findings, and this build's engine returns the oracle's response bytes; `MaxFuncs` functions are accepted and one more is refused by the encoder and both decoders; the encoder stops at the frame bound and both decoders refuse a frame over `MaxFrameBytes`. Rust mirrors: `package_over_the_old_function_limit_solves_with_cross_function_errors`, `function_count_limit_is_exact`, `frame_over_max_frame_bytes_is_refused`. `TestPackageOverOldFunctionLimit` in `passes/errcheck` runs the analyzer itself on a 20,107-function package (two 10,050-function chains declared callers first) and checks its ERR004 and ERR001. |
| `TestCanonicalTuplesHonoursCancellation` | The oracle's tuple-merge step stops on a cancelled context (the Rust side polls its cancellation probe in the same loop). |
| `TestLoopPhiOverErrorValueReachesBox`, `TestTuplesMergedByPhiPromoteAfterOneCheck` | Loop-header phi re-queueing (a typed nil reaching the header only through the back edge) and phi-merged tuple identity, each against both engines. |
| `FuzzDecoders`, `TestDecodersRejectRandomFramesWithoutPanicking` | Arbitrary bytes never panic or retire the shared handle in any decoder or engine, both engines agree on whether a frame is valid, and accepted frames give identical bytes. |

The random package generator also produces bodyless (zero-block) functions, `FuncExternalMayNil`, `NoneU32` return and condition slots, and a loop-header phi over an error-typed slot with a back edge (`stampErrPhiLoop`). On the Rust side `rust/gosree-errsolve/tests/solver_limits_and_joins.rs` covers the same budget, cap, join and loop-phi cases plus random-byte decoding.

`TestSelfTestAndPanicFirewall` skips when `NativeActive()` is false. The differential and concurrency tests still run on a non-native build, but there both sides are the oracle, so they do not compare anything; treat a pass there as exercising the encoder and oracle only. On the Rust side, `gosree-errsolve` and `gusset-engine` carry their own `#[cfg(test)]` unit tests (for example an empty-package round trip and init idempotence in `rust/gusset-engine/src/lib.rs`), as well as formal integration tests ([`rust/gosree-errsolve/tests/formal_lattice.rs`](../rust/gosree-errsolve/tests/formal_lattice.rs)) proving monotonic fixpoint convergence without oscillation on cyclic CFGs, exact framing verification, and diamond phi predecessor propagation.

[`bench_test.go`](../internal/gusseterr/bench_test.go) defines `BenchmarkSolvePackageAB`: across a deterministic sweep from 1-function (~271 B) through 200-function (~132 KB) random packages spanning both sides of `gusset.MaxInlineBytes` (`4096` bytes), it measures the oracle (`GoOracle`) and the native engine (`RustGusset`) on the same encoded frame, reporting allocations and bytes processed. It is a measurement harness; this document makes no claim about its results.

### 5.2 Cross-package facts

ERR004 depends on whether a callee in *another package* can return a nil concrete pointer, which the current package's SSA cannot see. The analyzer declares `FactTypes: []analysis.Fact{new(FuncFact)}` (`Analyzer.FactTypes`). After solving, `run` exports a `FuncFact{MayReturnNilConcrete}` for each exported, non-synthetic function in the package whose single result is a concrete error pointer, using the converged `may_return_nil` summary (`run` in `errcheck.go`). When lowering a call to a callee in another package, `lower.go` imports that fact and emits an `OpAssignSlot` with `AssignNilNonNil` or `AssignNilMayNil` accordingly (the `sigReturnsConcreteErrPtr` branch of the call lowering). The analysistest fixtures for this are `passes/errcheck/testdata/src/errxpkg/{a,b}`, driven by `TestSafeErrCrossPackageFacts` in `passes/errcheck/errcheck_test.go`. The stress family `er_xpkg` covers the same path through a `sub` package.

### 5.3 `Summary.UsedRustGusset`

The analyzer's result is a `*Summary` with `FunctionsAnalyzed`, `FindingsReported`, `FindingsMuted`, `FindingsUnsited` (findings the solver raised on an operation that is no place in the source, which are counted and not reported), and `UsedRustGusset`, which is set from `gusseterr.NativeActive()` (`Summary` and `run` in `errcheck.go`). Harnesses use it to tell which engine produced a verdict. `TestSafeErrBasic` asserts `FunctionsAnalyzed > 0` and that `UsedRustGusset` equals `gusseterr.NativeActive()`: true on a unix cgo build, false on the oracle build (`errcheck_test.go`).

### 5.4 Stress families

The stress harness (`tests/stress`) runs all seven analyzers, including `errcheck.Analyzer` (`cliAnalyzers` in `harness_test.go`), over `tests/stress/testdata/src`. Its marker convention is `HIT(CODE)` (must fire; a regression lock), `MISS(CODE): reason` (a known hole; the suite goes red if it starts firing so it can be promoted), and `FP(CODE)`. The error-discipline fixtures are:

| Package | Targets |
|---------|---------|
| `er_mustuse` | ERR001 across direct calls, goroutines, defers, generics, closures, method values, interfaces, plus false-positive probes |
| `er_unwrap` | ERR002 across diamond CFGs, loops, `switch`, slice/map/channel operations, and valid recovery patterns |
| `er_shadow` | ERR003: shadowing, overwrites across sequential/branching/loop flow, named-return wipes, `nilerr` |
| `er_typednil` | ERR004 boxing of may-nil `*T` errors |
| `er_close` | ERR005 including post-`defer` writes |
| `er_xpkg` | cross-package `FuncFact` propagation for ERR004 |
| `er_w_typednil`, `er_w_unchecked` | **witnesses**: programs that the runtime convicts with a panic (a `.(error)` on a typed-nil pointer; a nil companion dereferenced after a logged-but-not-returned error) |

`TestWitnesses` builds and runs each `WITNESS` fixture and requires the runtime to panic or fatal, which proves the bug the rule targets is real rather than hypothetical (`TestWitnesses` in `tests/stress/stress_test.go`). It is skipped under `-short`.

### 5.5 Running the checks

```bash
go test ./internal/gusseterr ./passes/errcheck
```

With the Rust library built (Section 6), both packages pass (`go test -count=1`, 2026-11-10: `ok internal/gusseterr 0.959s`, `ok passes/errcheck 5.601s`). With `CGO_ENABLED=0`, `internal/gusseterr` passes (both sides of its differential tests are the oracle) and so does `passes/errcheck` (2026-11-10: `ok` with and without `CGO_ENABLED=0`). The Rust unit tests run with `cargo test --release` from `rust/`.

---

## 6. Building

The native engine needs three things to be true at link time.

1. **A sibling Gusset checkout at the pinned commit.** The umbrella crate has a Cargo path dependency on `../../../gusset/crates/gusset` (`rust/gusset-engine/Cargo.toml`), which resolves to a checkout next to this repository's root. The Go half of Gusset comes from the module version in `go.mod` (commit `0e28a86`), so the sibling must be at that commit. CI asserts that the two match.
2. **The Rust static library (built and staged).** From the repository root, run:

   ```bash
   bash scripts/build-gusset.sh
   ```

   This runs `cargo build --manifest-path rust/Cargo.toml --locked --release` and then `bash scripts/stage-gusset.sh`. The workspace (`rust/Cargo.toml`) has two members: `gosree-errsolve` (the solver, an ordinary library) and `gusset-engine`. The latter's `[lib]` is named `gusset` with `crate-type = ["staticlib", "rlib"]`, so Cargo produces `rust/target/release/libgusset.a`. That name is required because the Go package `gusset` links with `-lgusset`; Gusset's own `AGENTS.md` records that the umbrella crate's `[lib] name`, not its package name, controls the archive name. The package name is `gosree-gusset-engine`. `scripts/stage-gusset.sh` (which can also be run on its own against an already-built release archive) strips LTO bitcode sections and writes the staged archive to `rust/target/gusset/libgusset.a` (`rust/target/` is git-ignored). Its generator deletes the previously staged archive first, so a stage that fails after that leaves nothing to link, and it writes the new archive's SHA-256 to the git-ignored `internal/gusseterr/zz_archive_hash.go`, because Go does not notice when a `-lgusset` archive changes.
3. **The linker path.** `engine_unix.go` adds `-L${SRCDIR}/../../rust/target/gusset` to `LDFLAGS`. Gusset's own cgo file, `internal/ffi/ffi.go` in the Gusset module, links `-lgusset` and adds its own `target/release` and `target/debug` to the search path. In the module cache those directories do not exist, so the linker warns `search path ... not found` and finds the staged archive through `engine_unix.go`'s path. The comment in `gusset-engine/Cargo.toml` says the umbrella archive is meant to replace Gusset's placeholder archive on the linker search path.

The umbrella is the single Rust staticlib in the Go binary. It owns the `Counting<System>` global allocator, installs the solver on opcode 0, and registers the self-test panic opcode (the crate comment of `rust/gusset-engine/src/lib.rs`).

**Without cgo, or off Linux and macOS.** `engine_unix.go` is excluded and `engine_other.go` is used: no Rust toolchain is needed and no Gusset code is linked into this package, the build needs no `rust/target`, and `Summary.UsedRustGusset` is false. The analyzer's results are the oracle's, which parity testing holds equal to the native engine's on the tested inputs. With cgo enabled on Linux or macOS but no `rust/target/gusset/libgusset.a` staged, a build of `./cmd/gosree` fails at link time with `ld: library 'gusset' not found` (observed 2026-11-11 in a clean clone, with Gusset coming from the module cache). Under the old `replace => ../gusset` the error was an undefined `_gosree_gusset_init` instead, because the linker fell back to the placeholder archive in the sibling's `target/release`. There is no fallback at link time, since the choice is made by build tags, not by probing for the library. `CGO_ENABLED=0` builds and uses the pure-Go oracle.

---

## 7. Known Limits

These come from code comments, fixtures, and the structure of the pipeline.

- **Typed-nil laundered through `any` across a call.** `tests/stress/testdata/src/er_typednil/typednil.go` carries `MISS(ERR004)`: `hideInAny` erases `*MyErr` to `any` across a function boundary before `.(error)`, and ERR004 does not see it. The other witness (`er_w_typednil`) shows a same-function boxing of this shape that *is* convicted.
- **Cross-package fallbacks are heuristics.** When a callee in another package has no imported `FuncFact` (for example it was not analyzed in this run), the call lowering in `lower.go` assumes may-nil, except for a callee whose name starts with `New` and for `errors.New` (`isStdlibInfallibleConstructor`, a one-entry list). This keeps ERR004 quiet on conventional constructors at the cost of missing a nil-returning `New*` in an unanalyzed package.
- **Allowlists are finite.** The set of calls treated as infallible for ERR001 (`isBenignErrCall`) and the set of constructors treated as writable for ERR005 (`isWritableResourceProducer`) are fixed lists in the lowering. A writer type outside them is not flagged by ERR005 until a write-mutating method marks it writable.
- **Hard solver limits fail the package.** A package over `MaxFuncs` (262,144), `MaxFrameBytes`, `MaxDecodedBytes` or the phase-1 work budget, or any function over the slot, block, tuple, op, phi, companion, `MaxStateCells`, worklist-iteration or call-graph-iteration limits of Section 3.3, is an error that fails the `safeerr` analysis for that package (`run` in `errcheck.go`); it is not partially analyzed. This holds with and without cgo: `Solve` on both builds encodes the package (which applies every limit), decodes the frame with the engine's own validating decoder, and solves it, so the limits, the out-of-range index checks and the iteration caps do not depend on the build. Without cgo the only difference is the engine (the Go oracle, which cannot recover from an allocation failure and so relies on `MaxStateCells` alone) and that `Opens`, `RustAllocatedBytes` and the Rust panic firewall do not exist. `SolveOracle` called directly with an in-memory `FuncIR` skips encoding and validation and trusts its indices; use `Solve` or `SolveFrameOracle`.
- **Rust allocations not covered by `try_reserve`.** Only the per-block state vectors, the worklist and the entry state are allocated fallibly. The per-package IR clones in `with_canonical_tuples`, the `in_queue`, `seen` and reachability vectors, the growth of `findings` and `deferred_closes`, and the pushes made while decoding are bounded by the frame limits but would still abort the process on a true out-of-memory.
- **Remaining false positives of the phi-merged tuple rule (H3).** A third arm that assigns only `err` (not the companion), binds inside a loop (they reach each other through the back edge), and classes of more than 64 tuples are not merged, so a check after such a join can still leave a companion use reported (ERR002) although `err == nil` was established.
- **Captured resources (ERR005).** Inside a closure, every load through the same captured variable shares one written flag (`resourceSlot` in `lower.go`), so `return func() { defer w.Close(); _, _ = w.Write(nil) }` is reported; a direct reassignment of the captured variable in the closure resets the flag to read-only. Known gaps:
  - A reassignment made by another closure (`swap := func() { w = open() }; w.Write(b); swap(); w.Close()`) is not seen, so that close is still reported (`FP(ERR005)` in `tests/stress/testdata/src/er_w_rangecapture`, fixture `passes/errcheck/testdata/src/errfvswap`).
  - A captured variable assigned from a writable producer (`f, err = os.Create(p)`) and closed without a write is not marked writable, so it is missed. The same is true when the write and the close are split between a closure and its enclosing function, or go through a field of a captured pointer (the shapes are pinned as current behaviour in `passes/errcheck/testdata/src/advfv3b3c`).
- **Deferred close in a range-over-func body.** A `defer` in the loop body runs when the enclosing function returns (Go spec, "Defer statements"), but the close is resolved at the yield function's synthetic return. A write after the loop is therefore missed (`MISS(ERR005)` in `er_w_rangecapture`, fixture `passes/errcheck/testdata/src/errrangecapture`). Writes inside the body are seen.
- **Per-package scope.** Summaries are computed per package. Cross-package knowledge exists only as `FuncFact` for exported concrete-error-pointer functions; no other error property is exported.
- **Parity tests are only meaningful with the native engine.** Without cgo, the differential test compares the oracle with itself (Section 5.1). Run the suite with cgo on a unix target to compare the Rust engine with the oracle.
