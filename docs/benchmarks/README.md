# GoSree Solver & Toolchain Benchmarks

This directory holds benchmark methodology, recorded results, and reports produced by the interleaved cross-toolchain benchmark harness (`scripts/bench-toolchain.sh`).

## 1. Frame-Size Crossover Sweep (`BenchmarkSolvePackageAB`)

`BenchmarkSolvePackageAB` in [`internal/gusseterr/bench_test.go`](../../internal/gusseterr/bench_test.go) benchmarks both the pure-Go reference oracle (`GoOracle`) and the Rust-over-Gusset native engine (`RustGusset`) on deterministic synthetic packages seeded per test case with `rand.NewPCG(42, 99)`.

The sweep covers both sides of `maxInlineFrame = 4096` bytes (`internal/gusseterr/engine_unix.go`):

| Sub-benchmark | `(nFuncs, blocks)` | Encoded Frame Size | Gusset Transport Path |
| --- | --- | ---: | --- |
| `TinyPkg_1Func` | `(1, 4)` | 271 B | Inline (`h.Call`, `<= 4096 B`) |
| `SmallPkg_5Funcs` | `(5, 8)` | 2,045 B (~2.0 KB) | Inline (`h.Call`, `<= 4096 B`) |
| `InlinePkg_12Funcs` | `(12, 10)` | 3,701 B (~3.7 KB) | Inline (`h.Call`, `<= 4096 B`) |
| `SmallPkg_4Funcs` | `(4, 12)` | 2,461 B (~2.5 KB) | Inline (`h.Call`, `<= 4096 B`) |
| `SmallPkg_8Funcs` | `(8, 12)` | 3,868 B (~3.9 KB) | Inline (`h.Call`, `<= 4096 B`) |
| `SmallPkg_10Funcs` | `(10, 12)` | 4,812 B (~4.8 KB) | Buffer (`h.CallBuffer`, `> 4096 B`) |
| `Crossover8K_18Funcs` | `(18, 12)` | 8,460 B (~8.5 KB) | Buffer (`h.CallBuffer`, `> 4096 B`) |
| `Crossover16K_28Funcs` | `(28, 16)` | 16,207 B (~16.2 KB) | Buffer (`h.CallBuffer`, `> 4096 B`) |
| `MediumPkg_50Funcs` | `(50, 16)` | 28,904 B (~28.9 KB) | Buffer (`h.CallBuffer`, `> 4096 B`) |
| `LargePkg_200Funcs` | `(200, 20)` | 132,063 B (~132 KB) | Buffer (`h.CallBuffer`, `> 4096 B`) |

To run the sweep directly (after building and staging `libgusset.a` with `cargo build --manifest-path rust/Cargo.toml --locked --release && bash scripts/stage-gusset.sh`):

```bash
go test -run '^$' -bench BenchmarkSolvePackageAB -benchmem ./internal/gusseterr
```

## 2. Interleaved Cross-Toolchain Harness (`scripts/bench-toolchain.sh`)

Non-interleaved `-count=N` runs (such as `solver-ab-2026-11-10.txt`) are vulnerable to host load drift between back-to-back runs. `scripts/bench-toolchain.sh` solves this by:

1. **Cleanly building each Rust/Cargo profile variant** in an isolated temporary `CARGO_TARGET_DIR`, recording clean build wall time and raw `libgusset.a` size.
2. **Staging each archive via `scripts/stage-gusset.sh`** (preserving LLVM bitcode stripping required by Go 1.26.11+ / 1.27.4+), recording staged `libgusset.a` size.
3. **Pre-building a standalone Go test binary** (`go test -c`) per configuration, recording binary size.
4. **Running 10 interleaved rounds** (configurable via `--rounds`) with rotating execution order, recording host CPU/OS/arch and system load averages before and after every round.
5. **Computing non-parametric statistics** via `scripts/bench-toolchain-analyze.py` (Python 3 standard library only):
   - Per configuration: `median`, `IQR`, `IQR%`, `min`, `max`, `MB/s`, `B/op`, `allocs/op`.
   - Pairwise comparisons: `% delta`, `noise floor % = max(IQR%_A, IQR%_B)`, `SNR = |delta%| / noise_floor%`, two-sided Mann-Whitney U `p`-value, and verdict:
     - **`SIGNAL`**: `p < 0.01` and `SNR >= 2.0`
     - **`LIKELY`**: `p < 0.05` and `SNR > 1.0`
     - **`WITHIN NOISE`**: `SNR <= 1.0` or `p >= 0.05`

Reports are written to timestamped files under `docs/benchmarks/toolchain-bench-<UTC>.txt` by default.

### Usage Examples

```bash
# Compare two Go toolchains (10 interleaved rounds):
bash scripts/bench-toolchain.sh \
  --go go1.27=/usr/local/go1.27/bin/go \
  --go go1.28=/usr/local/go1.28/bin/go

# Audit a Cargo [profile.release] change (default vs fat LTO + codegen-units=1):
bash scripts/bench-toolchain.sh \
  --profile default \
  --profile lto-fat

# Compare two Rust toolchains:
bash scripts/bench-toolchain.sh \
  --rust stable \
  --rust nightly
```

> Note: Full 10-round cross-toolchain sweeps are intentionally opt-in for manual or scheduled runs and are not run in PR CI jobs, where shared runner load noise inflates variance and slows feedback loops.

## 3. Why `[profile.release]` Keeps Default LTO Off

In [`rust/Cargo.toml`](../../rust/Cargo.toml), `[profile.release]` intentionally sets only `panic = "unwind"` and leaves default LTO off (`codegen-units = 16`, no `lto = "fat"`).

10-round interleaved Linux amd64 benchmarks comparing default release builds against `lto = "fat"` (`codegen-units = 1`) across Go 1.27.5 / Go 1.28rc1 and Rust 1.100.1 / Rust 1.102.0-nightly showed:

- **Build cost:** Fat LTO adds **+54.9% to +138.1%** clean Rust build time.
- **Runtime FFI latency:** Zero measurable gain above the IQR noise floor (**SNR 0.03–0.50**, Mann-Whitney U **`p = 0.10–0.85`**, all `WITHIN NOISE`).
- **Inline vs. buffer crossover:** On frames up to 3.7 KiB (inline `h.Call`), Rust-over-Gusset is **2.06x to 95.39x slower** than `GoOracle` (`p <= 0.0022`) due to FFI round-trip overhead, while on 28.9 KiB to 132 KiB frames (`h.CallBuffer`), Rust-over-Gusset is **2.0x to 3.0x faster** (`p = 0.0002`) with ~266x fewer Go heap bytes allocated.

Any future proposal to enable `lto = "fat"` or `codegen-units = 1` in `rust/Cargo.toml` should first run `bash scripts/bench-toolchain.sh --profile default --profile lto-fat` and demonstrate a `SIGNAL` runtime improvement that justifies the build-time regression.
