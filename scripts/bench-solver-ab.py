#!/usr/bin/env python3
"""Interleaved cross-toolchain benchmark harness for GoSree's gusseterr solver.

Runs interleaved rounds of Go benchmarks (BenchmarkSolvePackageAB and/or
BenchmarkSolveEndToEnd) across tiny, small, crossover, medium, and large GSE1
frames, computing:
  - Median ns/op, B/op, allocs/op, and frame byte size
  - Interquartile range (IQR = Q3 - Q1) and relative IQR noise floor (IQR / median)
  - Signal-to-noise ratio (SNR = |median_B - median_A| / max(IQR_A, IQR_B))
  - Exact two-sided Mann-Whitney U p-value (DP for n1*n2 <= 400, normal approx otherwise)
  - Empirical frame-byte crossover threshold where RustGusset decisively beats GoOracle

Modes:
  1. Engine A/B (default): compares GoOracle vs RustGusset (and optionally SolveOracle
     vs Solve) on the active Go + Rust toolchain using alternating arm order per round.
  2. Cross-toolchain A/B (--go-bins GO_A,GO_B or --rust-toolchains RUST_A,RUST_B):
     compares two Go binaries and/or two Rust toolchains interleaved round-by-round.
"""

from __future__ import annotations

import argparse
import datetime
import math
import os
import platform
import re
import statistics
import subprocess
import sys
from collections import defaultdict
from pathlib import Path
from typing import Dict, List, Optional, Sequence, Tuple

ROOT = Path(__file__).resolve().parent.parent

BENCH_LINE_RE = re.compile(
    r"^(Benchmark\S+?)(?:-\d+)?\s+(\d+)\s+([0-9.]+)\s+ns/op"
)
FRAME_B_RE = re.compile(r"([0-9.]+)\s+frame-B")
B_OP_RE = re.compile(r"([0-9.]+)\s+B/op")
ALLOCS_OP_RE = re.compile(r"([0-9.]+)\s+allocs/op")


def run_cmd(
    cmd: Sequence[str],
    *,
    cwd: Path = ROOT,
    env: Optional[Dict[str, str]] = None,
) -> str:
    merged_env = os.environ.copy()
    if env:
        merged_env.update(env)
    proc = subprocess.run(
        list(cmd),
        cwd=str(cwd),
        env=merged_env,
        capture_output=True,
        text=True,
        check=False,
    )
    if proc.returncode != 0:
        sys.stderr.write(f"command failed ({proc.returncode}): {' '.join(cmd)}\n")
        if proc.stdout:
            sys.stderr.write(proc.stdout + "\n")
        if proc.stderr:
            sys.stderr.write(proc.stderr + "\n")
        sys.exit(proc.returncode)
    return proc.stdout


def parse_bench_output(text: str) -> Dict[str, List[Dict[str, float]]]:
    results: Dict[str, List[Dict[str, float]]] = defaultdict(list)
    for line in text.splitlines():
        m = BENCH_LINE_RE.match(line.strip())
        if not m:
            continue
        name = m.group(1)
        ns_op = float(m.group(3))
        frame_m = FRAME_B_RE.search(line)
        b_m = B_OP_RE.search(line)
        a_m = ALLOCS_OP_RE.search(line)
        results[name].append(
            {
                "ns_op": ns_op,
                "frame_b": float(frame_m.group(1)) if frame_m else 0.0,
                "b_op": float(b_m.group(1)) if b_m else 0.0,
                "allocs_op": float(a_m.group(1)) if a_m else 0.0,
            }
        )
    return results


def quartiles(values: Sequence[float]) -> Tuple[float, float, float]:
    s = sorted(values)
    n = len(s)
    if n == 0:
        return 0.0, 0.0, 0.0
    if n == 1:
        return s[0], s[0], s[0]

    def percentile(p: float) -> float:
        idx = p * (n - 1)
        lo = math.floor(idx)
        hi = math.ceil(idx)
        if lo == hi:
            return s[lo]
        return s[lo] + (s[hi] - s[lo]) * (idx - lo)

    return percentile(0.25), percentile(0.50), percentile(0.75)


def mann_whitney_u_pvalue(xs: Sequence[float], ys: Sequence[float]) -> float:
    """Two-sided Mann-Whitney U p-value.

    Uses exact DP when there are no ties and n1 * n2 <= 400; falls back to
    tie-corrected normal approximation with continuity correction otherwise.
    """
    n1, n2 = len(xs), len(ys)
    if n1 == 0 or n2 == 0:
        return 1.0

    combined: List[Tuple[float, int]] = [(v, 0) for v in xs] + [(v, 1) for v in ys]
    combined.sort(key=lambda t: t[0])

    # Assign average ranks for ties.
    ranks = [0.0] * (n1 + n2)
    tie_groups: List[int] = []
    i = 0
    while i < len(combined):
        j = i + 1
        while j < len(combined) and combined[j][0] == combined[i][0]:
            j += 1
        avg_rank = 0.5 * (i + 1 + j)
        for k in range(i, j):
            ranks[k] = avg_rank
        if j - i > 1:
            tie_groups.append(j - i)
        i = j

    r1 = sum(ranks[idx] for idx, (_, grp) in enumerate(combined) if grp == 0)
    u1 = r1 - n1 * (n1 + 1) / 2.0
    u2 = n1 * n2 - u1
    u = min(u1, u2)

    if not tie_groups and n1 * n2 <= 400:
        max_u = int(round(u))
        # Exact count of subsets of size n1 from {1..n1+n2} with U <= max_u.
        # dp[k][s] = number of ways to pick k elements summing to rank-excess s.
        dp = [[0] * (max_u + 1) for _ in range(n1 + 1)]
        dp[0][0] = 1
        for elem in range(n1 + n2):
            for k in range(min(n1, elem + 1), 0, -1):
                gain = elem - (k - 1)
                if gain > max_u:
                    continue
                row = dp[k]
                prev = dp[k - 1]
                for s in range(max_u, gain - 1, -1):
                    row[s] += prev[s - gain]
        cdf = sum(dp[n1]) / math.comb(n1 + n2, n1)
        return min(1.0, 2.0 * cdf)

    mean_u = n1 * n2 / 2.0
    n_tot = n1 + n2
    tie_term = sum(t * (t * t - 1) for t in tie_groups)
    var_u = (
        n1
        * n2
        / 12.0
        * ((n_tot + 1.0) - tie_term / (n_tot * (n_tot - 1.0)))
    )
    if var_u <= 0.0:
        return 1.0
    z = (abs(u - mean_u) - 0.5) / math.sqrt(var_u)
    return math.erfc(max(0.0, z) / math.sqrt(2.0))


def fmt_ns(ns: float) -> str:
    if ns >= 1_000_000:
        return f"{ns / 1_000_000:.2f} ms"
    if ns >= 1_000:
        return f"{ns / 1_000:.2f} us"
    return f"{ns:.1f} ns"


def fmt_bytes(b: float) -> str:
    if b >= 1024 * 1024:
        return f"{b / (1024 * 1024):.2f} MiB"
    if b >= 1024:
        return f"{b / 1024:.1f} KiB"
    return f"{int(round(b))} B"


def rebuild_rust(toolchain: Optional[str] = None) -> None:
    cmd = ["cargo"]
    if toolchain:
        cmd.append(f"+{toolchain}")
    cmd.extend(["build", "--manifest-path", "rust/Cargo.toml", "--locked", "--release"])
    run_cmd(cmd)
    run_cmd(["bash", "scripts/stage-gusset.sh"])


def run_engine_ab(
    go_bin: str,
    suite: str,
    arm_a: str,
    arm_b: str,
    rounds: int,
    benchtime: str,
    *,
    subpath: str = "",
) -> Tuple[List[str], Dict[str, Dict[str, List[Dict[str, float]]]]]:
    """Run interleaved rounds of suite/Case/[subpath/]arm_a vs arm_b."""
    collected: Dict[str, Dict[str, List[Dict[str, float]]]] = defaultdict(
        lambda: {arm_a: [], arm_b: []}
    )
    case_order: List[str] = []
    seen_cases = set()

    for r in range(rounds):
        order = (arm_a, arm_b) if r % 2 == 0 else (arm_b, arm_a)
        for arm in order:
            if subpath:
                pattern = f"^{suite}/[^/]+/^{subpath}$/^{arm}$"
            else:
                pattern = f"^{suite}/[^/]+/^{arm}$"
            out = run_cmd(
                [
                    go_bin,
                    "test",
                    "-run",
                    "^$",
                    "-bench",
                    pattern,
                    "-benchmem",
                    "-benchtime",
                    benchtime,
                    "-count=1",
                    "./internal/gusseterr",
                ],
                env={"GOWORK": "off"},
            )
            parsed = parse_bench_output(out)
            for full_name, samples in parsed.items():
                parts = full_name.split("/")
                if len(parts) < 3:
                    continue
                case_name = parts[1]
                if case_name not in seen_cases:
                    seen_cases.add(case_name)
                    case_order.append(case_name)
                collected[case_name][arm].extend(samples)

    return case_order, collected


def run_toolchain_ab(
    go_a: str,
    go_b: str,
    rust_a: Optional[str],
    rust_b: Optional[str],
    suite: str,
    rounds: int,
    benchtime: str,
) -> Tuple[List[str], Dict[str, Dict[str, List[Dict[str, float]]]]]:
    """Run interleaved rounds comparing Toolchain A vs Toolchain B."""
    label_a = "ToolchainA"
    label_b = "ToolchainB"
    collected: Dict[str, Dict[str, List[Dict[str, float]]]] = defaultdict(
        lambda: {label_a: [], label_b: []}
    )
    bench_order: List[str] = []
    seen = set()

    for r in range(rounds):
        arms = (
            [(label_a, go_a, rust_a), (label_b, go_b, rust_b)]
            if r % 2 == 0
            else [(label_b, go_b, rust_b), (label_a, go_a, rust_a)]
        )
        for label, go_bin, rust_tc in arms:
            if rust_tc is not None:
                rebuild_rust(rust_tc)
            out = run_cmd(
                [
                    go_bin,
                    "test",
                    "-run",
                    "^$",
                    "-bench",
                    f"^{suite}$",
                    "-benchmem",
                    "-benchtime",
                    benchtime,
                    "-count=1",
                    "./internal/gusseterr",
                ],
                env={"GOWORK": "off"},
            )
            parsed = parse_bench_output(out)
            for full_name, samples in parsed.items():
                if full_name not in seen:
                    seen.add(full_name)
                    bench_order.append(full_name)
                collected[full_name][label].extend(samples)

    return bench_order, collected


def format_ab_table(
    title: str,
    case_order: Sequence[str],
    collected: Dict[str, Dict[str, List[Dict[str, float]]]],
    arm_a: str,
    arm_b: str,
    *,
    compute_crossover: bool = False,
) -> Tuple[str, Optional[int]]:
    lines: List[str] = []
    lines.append(f"## {title}")
    lines.append("")
    header = (
        f"| {'Case':<22} | {'Frame':>8} | {arm_a + ' med':>11} | {arm_a + ' IQR':>8} "
        f"| {arm_b + ' med':>11} | {arm_b + ' IQR':>8} | {'Ratio B/A':>9} "
        f"| {'Noise':>7} | {'SNR':>6} | {'p-value':>8} | {'B/op (A -> B)':>21} | {'Verdict':<18} |"
    )
    sep = (
        f"|{'-' * 24}|{'-' * 10}:|{'-' * 13}:|{'-' * 10}:|"
        f"{'-' * 13}:|{'-' * 10}:|{'-' * 11}:|"
        f"{'-' * 9}:|{'-' * 8}:|{'-' * 10}:|{'-' * 23}:|{'-' * 20}|"
    )
    lines.append(header)
    lines.append(sep)

    last_non_rust_win_bytes: Optional[int] = None
    first_rust_win_bytes: Optional[int] = None

    for case in case_order:
        a_samples = collected[case].get(arm_a, [])
        b_samples = collected[case].get(arm_b, [])
        if not a_samples or not b_samples:
            continue

        a_ns = [s["ns_op"] for s in a_samples]
        b_ns = [s["ns_op"] for s in b_samples]
        frame_b = int(round(a_samples[0]["frame_b"] or b_samples[0]["frame_b"]))

        q1_a, med_a, q3_a = quartiles(a_ns)
        q1_b, med_b, q3_b = quartiles(b_ns)
        iqr_a = q3_a - q1_a
        iqr_b = q3_b - q1_b
        rel_iqr_a = (iqr_a / med_a * 100.0) if med_a > 0 else 0.0
        rel_iqr_b = (iqr_b / med_b * 100.0) if med_b > 0 else 0.0
        noise_pct = max(rel_iqr_a, rel_iqr_b)
        noise_ns = max(iqr_a, iqr_b)
        snr = abs(med_b - med_a) / noise_ns if noise_ns > 0 else float("inf")
        pval = mann_whitney_u_pvalue(a_ns, b_ns)
        ratio = med_b / med_a if med_a > 0 else 0.0

        b_op_a = statistics.median(s["b_op"] for s in a_samples)
        b_op_b = statistics.median(s["b_op"] for s in b_samples)
        b_op_str = f"{fmt_bytes(b_op_a)} -> {fmt_bytes(b_op_b)}"

        if pval < 0.05 and snr > 1.0:
            if med_b < med_a:
                verdict = f"{arm_b} faster"
                if first_rust_win_bytes is None:
                    first_rust_win_bytes = frame_b
            else:
                verdict = f"{arm_a} faster"
                last_non_rust_win_bytes = frame_b
        else:
            verdict = "within noise"
            if first_rust_win_bytes is None:
                last_non_rust_win_bytes = frame_b

        snr_str = "inf" if math.isinf(snr) else f"{snr:.2f}"
        lines.append(
            f"| {case:<22} | {fmt_bytes(frame_b):>8} | {fmt_ns(med_a):>11} | {rel_iqr_a:>7.1f}% "
            f"| {fmt_ns(med_b):>11} | {rel_iqr_b:>7.1f}% | {ratio:>8.2f}x "
            f"| {noise_pct:>6.1f}% | {snr_str:>6} | {pval:>8.4f} | {b_op_str:>21} | {verdict:<18} |"
        )

    crossover: Optional[int] = None
    if compute_crossover:
        lines.append("")
        if last_non_rust_win_bytes is not None and first_rust_win_bytes is not None:
            crossover = last_non_rust_win_bytes
            lines.append(
                f"Empirical crossover: {arm_a} is faster or within noise up to "
                f"{last_non_rust_win_bytes} B ({fmt_bytes(last_non_rust_win_bytes)}); "
                f"{arm_b} decisively wins starting at {first_rust_win_bytes} B "
                f"({fmt_bytes(first_rust_win_bytes)}) (p < 0.05, SNR > 1.0)."
            )
        elif first_rust_win_bytes is not None:
            crossover = 0
            lines.append(
                f"Empirical crossover: {arm_b} decisively wins across all measured frame sizes "
                f"(starting at {first_rust_win_bytes} B)."
            )
        else:
            lines.append(
                f"Empirical crossover: {arm_b} did not decisively beat {arm_a} within the tested sweep."
            )

    return "\n".join(lines), crossover


def main() -> None:
    parser = argparse.ArgumentParser(
        description="Interleaved cross-toolchain benchmark harness for internal/gusseterr."
    )
    parser.add_argument(
        "--rounds",
        type=int,
        default=10,
        help="Number of interleaved rounds (default: 10).",
    )
    parser.add_argument(
        "--benchtime",
        default="200ms",
        help="Go -benchtime per sub-benchmark sample (default: 200ms).",
    )
    parser.add_argument(
        "--go-bin",
        default="go",
        help="Go binary for single-toolchain engine A/B mode (default: go).",
    )
    parser.add_argument(
        "--go-bins",
        default="",
        help="Comma-separated pair GO_A,GO_B for cross-toolchain comparison.",
    )
    parser.add_argument(
        "--rust-toolchains",
        default="",
        help="Optional comma-separated pair RUST_A,RUST_B for cross-toolchain comparison.",
    )
    parser.add_argument(
        "--include-e2e",
        action="store_true",
        help="Also run interleaved BenchmarkSolveEndToEnd (SolveOracle vs Solve).",
    )
    parser.add_argument(
        "--output",
        default="",
        help="Optional path to write the formatted report.",
    )
    args = parser.parse_args()

    now = datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    go_ver = run_cmd([args.go_bin, "version"]).strip()
    rustc_ver = run_cmd(["rustc", "--version"]).strip()

    report_sections: List[str] = [
        "# GoSree gusseterr Interleaved Benchmark Report",
        "",
        f"- Timestamp (UTC): {now}",
        f"- Host: {platform.system()} {platform.machine()} ({os.cpu_count()} logical CPUs)",
        f"- Go: {go_ver}",
        f"- Rust: {rustc_ver}",
        f"- Rounds: {args.rounds} interleaved (alternating arm order per round), benchtime={args.benchtime}",
        "- Statistics: median, IQR (Q3-Q1), relative IQR noise floor (IQR/median), SNR (|med_B - med_A| / max(IQR_A, IQR_B)), two-sided Mann-Whitney U p-value",
        "",
    ]

    if args.go_bins or args.rust_toolchains:
        go_pair = [s.strip() for s in args.go_bins.split(",") if s.strip()]
        rust_pair = [s.strip() for s in args.rust_toolchains.split(",") if s.strip()]
        go_a = go_pair[0] if len(go_pair) >= 1 else args.go_bin
        go_b = go_pair[1] if len(go_pair) >= 2 else go_a
        rust_a = rust_pair[0] if len(rust_pair) >= 1 else None
        rust_b = rust_pair[1] if len(rust_pair) >= 2 else rust_a
        report_sections.append(
            f"- Cross-toolchain A: go={go_a}, rust={rust_a or 'default'}"
        )
        report_sections.append(
            f"- Cross-toolchain B: go={go_b}, rust={rust_b or 'default'}"
        )
        report_sections.append("")
        order, data = run_toolchain_ab(
            go_a,
            go_b,
            rust_a,
            rust_b,
            "BenchmarkSolvePackageAB",
            args.rounds,
            args.benchtime,
        )
        table, _ = format_ab_table(
            "Cross-Toolchain Comparison (BenchmarkSolvePackageAB)",
            order,
            data,
            "ToolchainA",
            "ToolchainB",
        )
        report_sections.append(table)
    else:
        case_order, data = run_engine_ab(
            args.go_bin,
            "BenchmarkSolvePackageAB",
            "GoOracle",
            "RustGusset",
            args.rounds,
            args.benchtime,
            subpath="SolveFrame",
        )
        table, _ = format_ab_table(
            "Raw-Frame Engine A/B: GoOracle (SolveFrameOracle) vs RustGusset (SolveFrame)",
            case_order,
            data,
            "GoOracle",
            "RustGusset",
            compute_crossover=True,
        )
        report_sections.append(table)
        report_sections.append(
            "Note: Raw-frame A/B compares pre-encoded GSE1 -> GSR1 frames where both arms pay wire decode/encode. "
            "It isolates FFI round-trip cost, but does NOT govern `gusseterr.Solve` routing because `SolveOracle` "
            "operates directly on `[]FuncIR` without GSE1 encode or GSR1 decode."
        )

        if args.include_e2e:
            report_sections.append("")
            unrouted_order, unrouted_data = run_engine_ab(
                args.go_bin,
                "BenchmarkSolveEndToEnd",
                "SolveOracle",
                "SolveNative",
                args.rounds,
                args.benchtime,
            )
            unrouted_table, _ = format_ab_table(
                "End-to-End Unrouted A/B: SolveOracle vs SolveNative (governing crossover for Solve)",
                unrouted_order,
                unrouted_data,
                "SolveOracle",
                "SolveNative",
                compute_crossover=True,
            )
            report_sections.append(unrouted_table)
            report_sections.append(
                "Note: End-to-end unrouted A/B compares `SolveOracle([]FuncIR)` directly against "
                "`EncodePackage + SolveFrame + DecodeResult`. Because `SolveOracle` skips GSE1 encode "
                "and GSR1 decode, this crossover governs `minNativeFrameBytes` in `internal/gusseterr/engine_unix.go`."
            )

            report_sections.append("")
            e2e_order, e2e_data = run_engine_ab(
                args.go_bin,
                "BenchmarkSolveEndToEnd",
                "SolveOracle",
                "Solve",
                args.rounds,
                args.benchtime,
            )
            e2e_table, _ = format_ab_table(
                "End-to-End Routed Verification: SolveOracle vs Solve (routed)",
                e2e_order,
                e2e_data,
                "SolveOracle",
                "Solve",
            )
            report_sections.append(e2e_table)

    report = "\n".join(report_sections) + "\n"
    sys.stdout.write(report)
    if args.output:
        out_path = Path(args.output)
        out_path.parent.mkdir(parents=True, exist_ok=True)
        out_path.write_text(report, encoding="utf-8")


if __name__ == "__main__":
    main()
