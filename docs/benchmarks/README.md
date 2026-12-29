# GoSree Solver & Toolchain Benchmarks

This directory holds benchmark methodology and recorded results.

## Index

### Committed reports

- [`solver-ab-2026-12-27.txt`](solver-ab-2026-12-27.txt) — `BenchmarkSolvePackageAB` 6-run idle sweep across all 10 package sizes and all 4 execution modes (`/SolveFrame/`, `/EndToEndSolve/`, `/ParallelSolveFrame/`, `/ParallelEndToEndSolve/`), with `benchstat` median/spread summary, `frame-B`, and `rust-live-B` telemetry. Recorded with gusset `58c8f30`, before every frame went through `Handle.CallBytes`, so its native figures are for the old transport.

### Benchmark suites

- [`internal/gusseterr/bench_test.go`](../../internal/gusseterr/bench_test.go) — `BenchmarkSolvePackageAB` frame-size crossover and execution-mode A/B suite comparing `GoOracle` and `RustGusset`.
- [`rust/gosree-errsolve/benches/solver.rs`](../../rust/gosree-errsolve/benches/solver.rs) — Pure-Rust `benchstat`-compatible microbenchmarks on adversarial call graphs and synthetic multi-function CFGs.
- [`passes/errcheck/bench_test.go`](../../passes/errcheck/bench_test.go) — End-to-end `passes/errcheck` SSA lowering and solving benchmarks on generated Go packages.
- [`passes/errcheck/real_corpus_bench_test.go`](../../passes/errcheck/real_corpus_bench_test.go) — `BenchmarkSafeErrRealCorpusAB`, the same comparison on a fixed set of GoSree's own packages.

## 1. Frame-Size Crossover Sweep (`BenchmarkSolvePackageAB`)

`BenchmarkSolvePackageAB` in [`internal/gusseterr/bench_test.go`](../../internal/gusseterr/bench_test.go) benchmarks both the pure-Go reference oracle (`GoOracle`) and the Rust-over-Gusset native engine (`RustGusset`) on deterministic synthetic packages seeded per test case with `rand.NewPCG(42, 99)`.

The sweep covers both sides of `gusset.MaxInlineBytes` (4096 bytes). Every frame goes through `Handle.CallBytes` (`internal/gusseterr/engine_unix.go`), and gusset picks the path by size:

| Sub-benchmark | `(nFuncs, blocks)` | Encoded Frame Size | Gusset Transport Path |
| --- | --- | ---: | --- |
| `TinyPkg_1Func` | `(1, 4)` | 271 B | Inline (`<= 4096 B`) |
| `SmallPkg_5Funcs` | `(5, 8)` | 2,045 B (~2.0 KB) | Inline (`<= 4096 B`) |
| `InlinePkg_12Funcs` | `(12, 10)` | 3,701 B (~3.7 KB) | Inline (`<= 4096 B`) |
| `SmallPkg_4Funcs` | `(4, 12)` | 2,461 B (~2.5 KB) | Inline (`<= 4096 B`) |
| `SmallPkg_8Funcs` | `(8, 12)` | 3,868 B (~3.9 KB) | Inline (`<= 4096 B`) |
| `SmallPkg_10Funcs` | `(10, 12)` | 4,812 B (~4.8 KB) | Temporary Rust buffer (`> 4096 B`) |
| `Crossover8K_18Funcs` | `(18, 12)` | 8,460 B (~8.5 KB) | Temporary Rust buffer (`> 4096 B`) |
| `Crossover16K_28Funcs` | `(28, 16)` | 16,207 B (~16.2 KB) | Temporary Rust buffer (`> 4096 B`) |
| `MediumPkg_50Funcs` | `(50, 16)` | 28,904 B (~28.9 KB) | Temporary Rust buffer (`> 4096 B`) |
| `LargePkg_200Funcs` | `(200, 20)` | 132,063 B (~132 KB) | Temporary Rust buffer (`> 4096 B`) |

To run the sweep directly (after building and staging `libgusset.a` with `cargo build --manifest-path rust/Cargo.toml --locked --release && bash scripts/stage-gusset.sh`):

```bash
go test -run '^$' -bench BenchmarkSolvePackageAB -benchmem ./internal/gusseterr
```

## 2. Changing `[profile.release]`

In [`rust/Cargo.toml`](../../rust/Cargo.toml), `[profile.release]` sets `panic = "unwind"` and `overflow-checks = true`, and leaves LTO at its default (no `lto = "fat"`, default `codegen-units`).

While the solver A/B report above records default-profile measurements, no `[profile.release]` tuning report is committed yet, so this directory makes no claim about LTO or `codegen-units` build cost versus runtime tradeoffs. Any proposal to enable `lto = "fat"` or `codegen-units = 1` should first commit a paired, interleaved A/B report under `docs/benchmarks/`: build one `go test -c` binary per profile, alternate them for at least 10 rounds on a quiet host, measure the same-binary noise floor, and show a runtime improvement outside that floor that justifies the build-time cost.
