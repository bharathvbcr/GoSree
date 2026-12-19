#!/usr/bin/env python3
"""Statistical analyzer for interleaved GoSree toolchain benchmarks.

Uses Python 3 standard library only. Parses raw Go benchmark output and build
metadata JSON emitted by scripts/bench-toolchain.sh, computes per-configuration
distribution statistics (median, IQR, IQR%, min, max, MB/s, B/op, allocs/op),
and performs pairwise comparisons with IQR noise-floor, SNR, two-sided
Mann-Whitney U p-value, and SIGNAL / LIKELY / WITHIN NOISE verdicts.
"""

from __future__ import annotations

import argparse
import json
import math
import re
import sys
from collections import defaultdict
from dataclasses import dataclass
from pathlib import Path
from typing import Dict, Iterable, List, Optional, Sequence, Tuple

BENCH_RE = re.compile(
    r"^(Benchmark\S+)\s+(\d+)\s+([0-9.eE+-]+)\s+ns/op"
    r"(?:\s+([0-9.eE+-]+)\s+MB/s)?"
    r"(?:\s+([0-9.eE+-]+)\s+B/op)?"
    r"(?:\s+([0-9.eE+-]+)\s+allocs/op)?"
)
GOMAXPROCS_SUFFIX_RE = re.compile(r"-\d+$")


@dataclass
class Sample:
    ns_per_op: float
    mb_per_sec: Optional[float]
    bytes_per_op: Optional[float]
    allocs_per_op: Optional[float]


@dataclass
class DistStats:
    n: int
    median: float
    q1: float
    q3: float
    iqr: float
    iqr_pct: float
    min_val: float
    max_val: float
    mb_per_sec: Optional[float]
    bytes_per_op: Optional[float]
    allocs_per_op: Optional[float]


@dataclass
class PairwiseComparison:
    delta_pct: float
    ratio: float
    noise_floor_pct: float
    snr: float
    u_stat: float
    p_value: float
    verdict: str


def quantile(sorted_vals: Sequence[float], q: float) -> float:
    """Linear-interpolation quantile (R-7 / NumPy default) on sorted values."""
    n = len(sorted_vals)
    if n == 0:
        return 0.0
    if n == 1:
        return float(sorted_vals[0])
    pos = (n - 1) * q
    lo = math.floor(pos)
    hi = math.ceil(pos)
    if lo == hi:
        return float(sorted_vals[lo])
    frac = pos - lo
    return float(sorted_vals[lo] * (1.0 - frac) + sorted_vals[hi] * frac)


def compute_dist_stats(samples: Sequence[Sample]) -> DistStats:
    ns = sorted(s.ns_per_op for s in samples)
    med = quantile(ns, 0.5)
    q1 = quantile(ns, 0.25)
    q3 = quantile(ns, 0.75)
    iqr = q3 - q1
    iqr_pct = (iqr / med * 100.0) if med > 0.0 else 0.0

    mbs = sorted(s.mb_per_sec for s in samples if s.mb_per_sec is not None)
    bops = sorted(s.bytes_per_op for s in samples if s.bytes_per_op is not None)
    aops = sorted(s.allocs_per_op for s in samples if s.allocs_per_op is not None)

    return DistStats(
        n=len(ns),
        median=med,
        q1=q1,
        q3=q3,
        iqr=iqr,
        iqr_pct=iqr_pct,
        min_val=ns[0] if ns else 0.0,
        max_val=ns[-1] if ns else 0.0,
        mb_per_sec=quantile(mbs, 0.5) if mbs else None,
        bytes_per_op=quantile(bops, 0.5) if bops else None,
        allocs_per_op=quantile(aops, 0.5) if aops else None,
    )


def mann_whitney_u(xs: Sequence[float], ys: Sequence[float]) -> Tuple[float, float]:
    """Two-sided Mann-Whitney U test (normal approx with tie & continuity correction).

    Returns (U, p_value). Uses only Python's standard library math.erfc.
    """
    n1 = len(xs)
    n2 = len(ys)
    if n1 == 0 or n2 == 0:
        return 0.0, 1.0

    combined: List[Tuple[float, int]] = [(float(v), 0) for v in xs] + [
        (float(v), 1) for v in ys
    ]
    combined.sort(key=lambda pair: pair[0])

    total_n = n1 + n2
    rank_sum_x = 0.0
    tie_term = 0.0
    i = 0
    while i < total_n:
        j = i + 1
        while j < total_n and combined[j][0] == combined[i][0]:
            j += 1
        count = j - i
        avg_rank = (i + 1 + j) / 2.0
        for k in range(i, j):
            if combined[k][1] == 0:
                rank_sum_x += avg_rank
        if count > 1:
            tie_term += count**3 - count
        i = j

    u1 = rank_sum_x - n1 * (n1 + 1) / 2.0
    u2 = n1 * n2 - u1
    u = min(u1, u2)

    mu = n1 * n2 / 2.0
    if total_n <= 1:
        return u, 1.0

    var_factor = (total_n + 1) - (tie_term / (total_n * (total_n - 1)))
    sigma_sq = (n1 * n2 / 12.0) * var_factor
    if sigma_sq <= 0.0:
        return u, 1.0

    sigma = math.sqrt(sigma_sq)
    diff = abs(u - mu)
    # Apply 0.5 continuity correction when |U - mu| > 0.5.
    z = max(0.0, diff - 0.5) / sigma
    p_value = math.erfc(z / math.sqrt(2.0))
    p_value = min(1.0, max(0.0, p_value))
    return u, p_value


def compare_distributions(
    samples_a: Sequence[Sample], samples_b: Sequence[Sample]
) -> PairwiseComparison:
    """Compare B against baseline A using IQR noise floor, SNR, and Mann-Whitney U."""
    stats_a = compute_dist_stats(samples_a)
    stats_b = compute_dist_stats(samples_b)

    if stats_a.median > 0.0:
        delta_pct = (stats_b.median - stats_a.median) / stats_a.median * 100.0
        ratio = stats_b.median / stats_a.median
    else:
        delta_pct = 0.0
        ratio = 1.0

    noise_floor_pct = max(stats_a.iqr_pct, stats_b.iqr_pct)
    if noise_floor_pct > 0.0:
        snr = abs(delta_pct) / noise_floor_pct
    else:
        snr = float("inf") if abs(delta_pct) > 0.0 else 0.0

    u_stat, p_val = mann_whitney_u(
        [s.ns_per_op for s in samples_a], [s.ns_per_op for s in samples_b]
    )

    if snr <= 1.0 or p_val >= 0.05:
        verdict = "WITHIN NOISE"
    elif p_val < 0.01 and snr >= 2.0:
        verdict = "SIGNAL"
    else:
        verdict = "LIKELY"

    return PairwiseComparison(
        delta_pct=delta_pct,
        ratio=ratio,
        noise_floor_pct=noise_floor_pct,
        snr=snr,
        u_stat=u_stat,
        p_value=p_val,
        verdict=verdict,
    )


def strip_gomaxprocs(name: str) -> str:
    return GOMAXPROCS_SUFFIX_RE.sub("", name)


def parse_bench_lines(lines: Iterable[str]) -> Dict[str, List[Sample]]:
    parsed: Dict[str, List[Sample]] = defaultdict(list)
    for raw in lines:
        line = raw.strip()
        m = BENCH_RE.match(line)
        if not m:
            continue
        bench_name = strip_gomaxprocs(m.group(1))
        ns_val = float(m.group(3))
        mb_val = float(m.group(4)) if m.group(4) is not None else None
        b_val = float(m.group(5)) if m.group(5) is not None else None
        a_val = float(m.group(6)) if m.group(6) is not None else None
        parsed[bench_name].append(
            Sample(
                ns_per_op=ns_val,
                mb_per_sec=mb_val,
                bytes_per_op=b_val,
                allocs_per_op=a_val,
            )
        )
    return parsed


def fmt_ns(ns: float) -> str:
    if ns >= 1_000_000.0:
        return f"{ns / 1_000_000.0:,.3f} ms"
    if ns >= 1_000.0:
        return f"{ns / 1_000.0:,.2f} us"
    return f"{ns:,.1f} ns"


def fmt_bytes(n: Optional[float]) -> str:
    if n is None:
        return "-"
    if n >= 1024 * 1024:
        return f"{n / (1024 * 1024):.2f} MiB"
    if n >= 1024:
        return f"{n / 1024:.1f} KiB"
    return f"{int(round(n))} B"


def fmt_int(n: Optional[float]) -> str:
    if n is None:
        return "-"
    return f"{int(round(n)):,}"


def fmt_mb_s(v: Optional[float]) -> str:
    if v is None:
        return "-"
    return f"{v:,.2f}"


def fmt_snr(v: float) -> str:
    if math.isinf(v):
        return "inf"
    return f"{v:.2f}"


def fmt_p(p: float) -> str:
    if p < 0.0001:
        return "<0.0001"
    return f"{p:.4f}"


def format_table(headers: Sequence[str], rows: Sequence[Sequence[str]], right_align: Sequence[bool]) -> str:
    widths = [len(h) for h in headers]
    for row in rows:
        for idx, cell in enumerate(row):
            widths[idx] = max(widths[idx], len(cell))

    def render_row(cells: Sequence[str]) -> str:
        parts = []
        for idx, cell in enumerate(cells):
            if right_align[idx]:
                parts.append(cell.rjust(widths[idx]))
            else:
                parts.append(cell.ljust(widths[idx]))
        return "  ".join(parts)

    sep = "  ".join("-" * w for w in widths)
    out = [render_row(headers), sep]
    out.extend(render_row(r) for r in rows)
    return "\n".join(out)


def render_report(meta: dict) -> str:
    lines: List[str] = []
    host = meta["host"]
    lines.append("# GoSree Interleaved Toolchain Benchmark Report")
    lines.append("")
    lines.append(f"Timestamp (UTC): {meta['timestamp_utc']}")
    lines.append(f"Git commit:      {meta['git_commit']}")
    lines.append(f"Host OS/Arch:    {host['os']}/{host['arch']} (kernel {host['kernel']})")
    lines.append(f"Host CPU:        {host['cpu']}")
    lines.append(f"Rounds:          {meta['rounds']} (interleaved)")
    lines.append(f"Benchmark regex: {meta['bench_regex']}")
    lines.append(f"Benchtime:       {meta['benchtime']}")
    lines.append("")

    # Section 1: Configurations & Build Artifacts
    lines.append("## 1. Configurations, Clean Build Times & Artifact Sizes")
    lines.append("")
    configs: List[dict] = meta["configs"]
    base_build = configs[0]["rust_build_sec"] if configs else 0.0
    build_rows: List[List[str]] = []
    for cfg in configs:
        bsec = cfg["rust_build_sec"]
        if base_build > 0.0 and cfg["id"] != configs[0]["id"]:
            bdelta = f"{(bsec - base_build) / base_build * 100.0:+.1f}%"
        else:
            bdelta = "baseline"
        build_rows.append(
            [
                cfg["id"],
                cfg["go_version"],
                cfg["rust_version"],
                cfg["profile_label"],
                f"{bsec:.2f}s ({bdelta})",
                fmt_bytes(cfg["raw_archive_bytes"]),
                fmt_bytes(cfg["staged_archive_bytes"]),
                fmt_bytes(cfg["test_binary_bytes"]),
            ]
        )
    lines.append(
        format_table(
            [
                "Config",
                "Go Version",
                "Rust Version",
                "Cargo Profile",
                "Clean Rust Build",
                "Raw libgusset.a",
                "Staged libgusset.a",
                "Go Test Binary",
            ],
            build_rows,
            [False, False, False, False, True, True, True, True],
        )
    )
    lines.append("")

    # Section 2: Round-by-round system load averages
    lines.append("## 2. Interleaved Round Load Averages (1m / 5m / 15m)")
    lines.append("")
    round_rows: List[List[str]] = []
    for rnd in meta["rounds_log"]:
        round_rows.append(
            [
                str(rnd["round"]),
                rnd["load_before"],
                rnd["load_after"],
                " -> ".join(rnd["order"]),
            ]
        )
    lines.append(
        format_table(
            ["Round", "Load Before", "Load After", "Execution Order"],
            round_rows,
            [True, False, False, False],
        )
    )
    lines.append("")

    # Parse all raw benchmark outputs per config
    # Preserve insertion order of benchmark names as discovered.
    bench_order: List[str] = []
    bench_seen = set()
    data: Dict[str, Dict[str, List[Sample]]] = {}
    for cfg in configs:
        cid = cfg["id"]
        data[cid] = defaultdict(list)
        for raw_path in cfg["raw_files"]:
            content = Path(raw_path).read_text(encoding="utf-8", errors="replace").splitlines()
            parsed = parse_bench_lines(content)
            for bname, samples in parsed.items():
                if bname not in bench_seen:
                    bench_seen.add(bname)
                    bench_order.append(bname)
                data[cid][bname].extend(samples)

    # Section 3: Per-configuration distribution statistics
    lines.append("## 3. Per-Configuration Distribution Summary")
    lines.append("")
    dist_rows: List[List[str]] = []
    for bname in bench_order:
        short_name = bname.removeprefix("BenchmarkSolvePackageAB/")
        for cfg in configs:
            cid = cfg["id"]
            samples = data[cid].get(bname, [])
            if not samples:
                continue
            st = compute_dist_stats(samples)
            dist_rows.append(
                [
                    short_name,
                    cid,
                    str(st.n),
                    fmt_ns(st.median),
                    fmt_ns(st.iqr),
                    f"{st.iqr_pct:.2f}%",
                    fmt_ns(st.min_val),
                    fmt_ns(st.max_val),
                    fmt_mb_s(st.mb_per_sec),
                    fmt_int(st.bytes_per_op),
                    fmt_int(st.allocs_per_op),
                ]
            )
    lines.append(
        format_table(
            [
                "Benchmark",
                "Config",
                "N",
                "Median",
                "IQR",
                "IQR%",
                "Min",
                "Max",
                "MB/s",
                "B/op",
                "allocs/op",
            ],
            dist_rows,
            [False, False, True, True, True, True, True, True, True, True, True],
        )
    )
    lines.append("")

    # Section 4: Pairwise comparisons across configurations
    if len(configs) >= 2:
        lines.append("## 4. Pairwise Configuration Comparisons (B vs A)")
        lines.append("")
        lines.append(
            "Verdict rules: SIGNAL (p < 0.01 and SNR >= 2.0), "
            "LIKELY (p < 0.05 and SNR > 1.0), "
            "WITHIN NOISE (SNR <= 1.0 or p >= 0.05)."
        )
        lines.append("Noise floor = max(IQR%_A, IQR%_B); SNR = |Delta%| / NoiseFloor%.")
        lines.append("")
        pair_rows: List[List[str]] = []
        for idx_a in range(len(configs)):
            for idx_b in range(idx_a + 1, len(configs)):
                cid_a = configs[idx_a]["id"]
                cid_b = configs[idx_b]["id"]
                pair_label = f"{cid_b} vs {cid_a}"
                for bname in bench_order:
                    sa = data[cid_a].get(bname, [])
                    sb = data[cid_b].get(bname, [])
                    if not sa or not sb:
                        continue
                    cmp_res = compare_distributions(sa, sb)
                    short_name = bname.removeprefix("BenchmarkSolvePackageAB/")
                    pair_rows.append(
                        [
                            pair_label,
                            short_name,
                            fmt_ns(compute_dist_stats(sa).median),
                            fmt_ns(compute_dist_stats(sb).median),
                            f"{cmp_res.delta_pct:+.2f}%",
                            f"{cmp_res.noise_floor_pct:.2f}%",
                            fmt_snr(cmp_res.snr),
                            fmt_p(cmp_res.p_value),
                            cmp_res.verdict,
                        ]
                    )
        lines.append(
            format_table(
                [
                    "Comparison",
                    "Benchmark",
                    "Med A",
                    "Med B",
                    "Delta%",
                    "NoiseFloor%",
                    "SNR",
                    "MWU p",
                    "Verdict",
                ],
                pair_rows,
                [False, False, True, True, True, True, True, True, False],
            )
        )
        lines.append("")

    # Section 5: GoOracle vs RustGusset crossover table per configuration
    # Group benchmarks ending in /GoOracle and /RustGusset
    frame_bases: List[str] = []
    frame_seen = set()
    for bname in bench_order:
        if bname.endswith("/GoOracle"):
            base = bname[: -len("/GoOracle")]
            if base not in frame_seen and f"{base}/RustGusset" in bench_seen:
                frame_seen.add(base)
                frame_bases.append(base)

    if frame_bases:
        sec_num = 5 if len(configs) >= 2 else 4
        lines.append(f"## {sec_num}. Inline vs Buffer Crossover (RustGusset vs GoOracle)")
        lines.append("")
        cross_rows: List[List[str]] = []
        for cfg in configs:
            cid = cfg["id"]
            for base in frame_bases:
                s_go = data[cid].get(f"{base}/GoOracle", [])
                s_rs = data[cid].get(f"{base}/RustGusset", [])
                if not s_go or not s_rs:
                    continue
                st_go = compute_dist_stats(s_go)
                st_rs = compute_dist_stats(s_rs)
                cmp_res = compare_distributions(s_go, s_rs)
                if cmp_res.ratio >= 1.0:
                    factor = f"{cmp_res.ratio:.2f}x slower"
                else:
                    factor = f"{1.0 / cmp_res.ratio:.2f}x faster"
                short_base = base.removeprefix("BenchmarkSolvePackageAB/")
                cross_rows.append(
                    [
                        cid,
                        short_base,
                        fmt_ns(st_go.median),
                        fmt_ns(st_rs.median),
                        f"{cmp_res.delta_pct:+.2f}%",
                        factor,
                        f"{cmp_res.noise_floor_pct:.2f}%",
                        fmt_snr(cmp_res.snr),
                        fmt_p(cmp_res.p_value),
                        cmp_res.verdict,
                    ]
                )
        lines.append(
            format_table(
                [
                    "Config",
                    "Frame Case",
                    "GoOracle Med",
                    "RustGusset Med",
                    "Delta%",
                    "Rust vs Go",
                    "NoiseFloor%",
                    "SNR",
                    "MWU p",
                    "Verdict",
                ],
                cross_rows,
                [False, False, True, True, True, True, True, True, True, False],
            )
        )
        lines.append("")

    return "\n".join(lines) + "\n"


def main(argv: Optional[Sequence[str]] = None) -> int:
    parser = argparse.ArgumentParser(
        description="Analyze interleaved GoSree toolchain benchmark results."
    )
    parser.add_argument(
        "--meta", required=True, help="Path to run metadata JSON from bench-toolchain.sh"
    )
    parser.add_argument(
        "--out", default="", help="Optional output report path (also printed to stdout)"
    )
    args = parser.parse_args(argv)

    meta = json.loads(Path(args.meta).read_text(encoding="utf-8"))
    report = render_report(meta)

    if args.out:
        out_path = Path(args.out)
        out_path.parent.mkdir(parents=True, exist_ok=True)
        out_path.write_text(report, encoding="utf-8")

    sys.stdout.write(report)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
