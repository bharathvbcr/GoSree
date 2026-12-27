# GoSree Solver & Toolchain Benchmarks

This directory holds benchmark methodology and recorded results.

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

In [`rust/Cargo.toml`](../../rust/Cargo.toml), `[profile.release]` sets only `panic = "unwind"` and leaves LTO at its default (no `lto = "fat"`, default `codegen-units`).

No toolchain or profile report is committed under `docs/benchmarks/`, so this directory makes no claim about build cost, FFI latency, or the inline/buffer crossover. Any proposal to enable `lto = "fat"` or `codegen-units = 1` should first commit a paired, interleaved A/B report under `docs/benchmarks/`: build one `go test -c` binary per profile, alternate them for at least 10 rounds on a quiet host, measure the same-binary noise floor, and show a runtime improvement outside that floor that justifies the build-time cost.
