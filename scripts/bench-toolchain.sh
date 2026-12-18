#!/usr/bin/env bash
# Interleaved cross-toolchain & Cargo release profile benchmark runner for GoSree.
#
# Builds each (Go toolchain, Rust toolchain, Cargo release profile) configuration
# cleanly (measuring clean Rust build time, raw libgusset.a size, staged
# libgusset.a size after scripts/stage-gusset.sh, and Go test binary size), runs
# all configurations in interleaved rounds while recording host load averages
# before and after each round, and emits a statistical summary report with
# median, IQR noise floor, SNR, Mann-Whitney U p-value, and SIGNAL / LIKELY /
# WITHIN NOISE verdicts.
#
# Requirements: bash, python3 (standard library only), cargo, go, objcopy.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
ANALYZER="$ROOT/scripts/bench-toolchain-analyze.py"
STAGE_SCRIPT="$ROOT/scripts/stage-gusset.sh"
STAGED_ARCHIVE="$ROOT/rust/target/gusset/libgusset.a"

ROUNDS=10
BENCH_REGEX='^BenchmarkSolvePackageAB$'
BENCHTIME='1s'
OUT_FILE=""
WRITE_REPORT=1

GO_SPECS=()
RUST_SPECS=()
PROFILE_SPECS=()

usage() {
  cat <<'EOF'
Usage: scripts/bench-toolchain.sh [OPTIONS]

Run interleaved GoSree solver benchmarks across Go toolchains, Rust toolchains,
and Cargo release profile overrides, with IQR noise-floor and Mann-Whitney U
statistical analysis.

Options:
  --go SPEC         Go toolchain binary (repeatable). Format: PATH or LABEL=PATH.
                    Default: go (resolved from PATH).
  --rust SPEC       Rust toolchain (repeatable). Format: default, TOOLCHAIN (e.g.
                    stable, nightly, 1.100.1), /path/to/cargo, or LABEL=VALUE.
                    Default: default (active cargo on PATH).
  --profile SPEC    Cargo [profile.release] override (repeatable). Built-ins:
                      default   (no overrides; matches rust/Cargo.toml)
                      lto-fat   (lto=fat,codegen-units=1)
                      lto-thin  (lto=thin)
                      cgu1      (codegen-units=1)
                    Custom format: LABEL=key=val[,key2=val2...]
                    (mapped to CARGO_PROFILE_RELEASE_<KEY>=<VAL>).
                    Default: default.
  --rounds N        Number of interleaved rounds (default: 10).
  --bench REGEX     Go benchmark regex (default: ^BenchmarkSolvePackageAB$).
  --benchtime DUR   Go -benchtime value (default: 1s).
  --out PATH        Report output path (default: docs/benchmarks/toolchain-bench-<UTC>.txt).
  --no-write-report Print report to stdout only without writing a file.
  -h, --help        Show this help message.

Examples:
  # Compare two Go toolchains (10 interleaved rounds):
  scripts/bench-toolchain.sh --go go1.27=/usr/local/go1.27/bin/go --go go1.28=/usr/local/go1.28/bin/go

  # Compare default Cargo release profile vs fat LTO:
  scripts/bench-toolchain.sh --profile default --profile lto-fat

  # Compare two Rust toolchains:
  scripts/bench-toolchain.sh --rust stable --rust nightly
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --go)
      [[ $# -ge 2 ]] || { echo "error: --go requires an argument" >&2; exit 2; }
      GO_SPECS+=("$2")
      shift 2
      ;;
    --rust)
      [[ $# -ge 2 ]] || { echo "error: --rust requires an argument" >&2; exit 2; }
      RUST_SPECS+=("$2")
      shift 2
      ;;
    --profile)
      [[ $# -ge 2 ]] || { echo "error: --profile requires an argument" >&2; exit 2; }
      PROFILE_SPECS+=("$2")
      shift 2
      ;;
    --rounds)
      [[ $# -ge 2 ]] || { echo "error: --rounds requires an argument" >&2; exit 2; }
      ROUNDS="$2"
      shift 2
      ;;
    --bench)
      [[ $# -ge 2 ]] || { echo "error: --bench requires an argument" >&2; exit 2; }
      BENCH_REGEX="$2"
      shift 2
      ;;
    --benchtime)
      [[ $# -ge 2 ]] || { echo "error: --benchtime requires an argument" >&2; exit 2; }
      BENCHTIME="$2"
      shift 2
      ;;
    --out)
      [[ $# -ge 2 ]] || { echo "error: --out requires an argument" >&2; exit 2; }
      OUT_FILE="$2"
      shift 2
      ;;
    --no-write-report)
      WRITE_REPORT=0
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "error: unknown option: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

if ! [[ "$ROUNDS" =~ ^[1-9][0-9]*$ ]]; then
  echo "error: --rounds must be a positive integer (got: $ROUNDS)" >&2
  exit 2
fi

if [[ ${#GO_SPECS[@]} -eq 0 ]]; then
  GO_SPECS=("go")
fi
if [[ ${#RUST_SPECS[@]} -eq 0 ]]; then
  RUST_SPECS=("default")
fi
if [[ ${#PROFILE_SPECS[@]} -eq 0 ]]; then
  PROFILE_SPECS=("default")
fi

command -v python3 >/dev/null 2>&1 || { echo "error: python3 is required" >&2; exit 1; }
[[ -f "$ANALYZER" ]] || { echo "error: missing analyzer script at $ANALYZER" >&2; exit 1; }
[[ -f "$STAGE_SCRIPT" ]] || { echo "error: missing stage script at $STAGE_SCRIPT" >&2; exit 1; }

TIMESTAMP_UTC="$(python3 -c 'import datetime; print(datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"))')"
TIMESTAMP_FILE="$(python3 -c 'import datetime; print(datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%d-%H%M%SZ"))')"

if [[ $WRITE_REPORT -eq 1 && -z "$OUT_FILE" ]]; then
  OUT_FILE="$ROOT/docs/benchmarks/toolchain-bench-${TIMESTAMP_FILE}.txt"
fi

WORKDIR="$(mktemp -d "${TMPDIR:-/tmp}/gosree-bench.XXXXXX")"
STAGED_BACKUP=""
if [[ -f "$STAGED_ARCHIVE" ]]; then
  STAGED_BACKUP="$WORKDIR/libgusset.a.orig"
  cp "$STAGED_ARCHIVE" "$STAGED_BACKUP"
fi

cleanup() {
  if [[ -n "$STAGED_BACKUP" && -f "$STAGED_BACKUP" ]]; then
    mkdir -p "$(dirname "$STAGED_ARCHIVE")"
    mv -f "$STAGED_BACKUP" "$STAGED_ARCHIVE"
  fi
  rm -rf "$WORKDIR"
}
trap cleanup EXIT

now_monotonic() {
  python3 -c 'import time; print(f"{time.monotonic():.6f}")'
}

file_size_bytes() {
  python3 -c 'import os, sys; print(os.path.getsize(sys.argv[1]))' "$1"
}

get_loadavg() {
  python3 -c 'import os; print(" ".join(f"{x:.2f}" for x in os.getloadavg()))'
}

get_cpu_model() {
  if [[ "$(uname -s)" == "Darwin" ]]; then
    sysctl -n machdep.cpu.brand_string 2>/dev/null || echo "unknown"
  elif [[ -r /proc/cpuinfo ]]; then
    awk -F: '/^model name/ {gsub(/^[ \t]+/, "", $2); print $2; exit}' /proc/cpuinfo || echo "unknown"
  else
    echo "unknown"
  fi
}

parse_label_val() {
  local spec="$1"
  if [[ "$spec" == *=* ]]; then
    printf '%s\t%s\n' "${spec%%=*}" "${spec#*=}"
  else
    printf '%s\t%s\n' "$(basename "$spec")" "$spec"
  fi
}

resolve_profile_env() {
  # Prints KEY=VAL lines for CARGO_PROFILE_RELEASE_* overrides.
  local expr="$1"
  case "$expr" in
    default|"")
      return 0
      ;;
    lto-fat)
      echo "CARGO_PROFILE_RELEASE_LTO=fat"
      echo "CARGO_PROFILE_RELEASE_CODEGEN_UNITS=1"
      return 0
      ;;
    lto-thin)
      echo "CARGO_PROFILE_RELEASE_LTO=thin"
      return 0
      ;;
    cgu1)
      echo "CARGO_PROFILE_RELEASE_CODEGEN_UNITS=1"
      return 0
      ;;
  esac
  local IFS=','
  local pair key val env_key
  for pair in $expr; do
    if [[ "$pair" != *=* ]]; then
      echo "error: invalid profile override '$pair' in '$expr' (expected key=val)" >&2
      exit 2
    fi
    key="${pair%%=*}"
    val="${pair#*=}"
    env_key="$(printf '%s' "$key" | tr '[:lower:]-' '[:upper:]_')"
    echo "CARGO_PROFILE_RELEASE_${env_key}=${val}"
  done
}

# Build matrix of configurations: (rust_spec x profile_spec) x go_spec
CFG_IDS=()
CFG_BINS=()
CFG_META_JSONL="$WORKDIR/configs.jsonl"
: > "$CFG_META_JSONL"

echo "=== GoSree Interleaved Toolchain Benchmark Harness ===" >&2
echo "Workspace: $ROOT" >&2
echo "Rounds:    $ROUNDS | Bench: $BENCH_REGEX | Benchtime: $BENCHTIME" >&2

cfg_index=0
for rspec in "${RUST_SPECS[@]}"; do
  IFS=$'\t' read -r rlabel rval < <(parse_label_val "$rspec")
  # Determine cargo invocation and rustc version
  CARGO_CMD=()
  RUSTC_CMD=()
  if [[ "$rval" == "default" ]]; then
    CARGO_CMD=("cargo")
    RUSTC_CMD=("rustc")
  elif [[ -x "$rval" || "$rval" == */* ]]; then
    [[ -x "$rval" ]] || { echo "error: cargo binary not executable: $rval" >&2; exit 1; }
    CARGO_CMD=("$rval")
    RUSTC_CMD=("$(dirname "$rval")/rustc")
  else
    tc="${rval#+}"
    CARGO_CMD=("cargo" "+$tc")
    RUSTC_CMD=("rustc" "+$tc")
  fi
  RUST_VERSION="$("${RUSTC_CMD[@]}" --version | awk '{print $1 " " $2}')"

  for pspec in "${PROFILE_SPECS[@]}"; do
    if [[ "$pspec" == *=* && "$pspec" != lto=* && "$pspec" != codegen-units=* && "$pspec" != opt-level=* && "$pspec" != strip=* && "$pspec" != debug=* ]]; then
      plabel="${pspec%%=*}"
      pexpr="${pspec#*=}"
    else
      plabel="$pspec"
      pexpr="$pspec"
    fi

    ENV_OVERRIDES=()
    while IFS= read -r kv; do
      [[ -n "$kv" ]] && ENV_OVERRIDES+=("$kv")
    done < <(resolve_profile_env "$pexpr")

    VARIANT_TARGET="$WORKDIR/rust-target-${rlabel}-${plabel}-${cfg_index}"
    mkdir -p "$VARIANT_TARGET"

    echo "[build] Rust=$rlabel ($RUST_VERSION) Profile=$plabel -> clean cargo build --release" >&2
    t_start="$(now_monotonic)"
    (
      # Clear any inherited CARGO_PROFILE_RELEASE_* so each profile is isolated.
      for v in $(compgen -v CARGO_PROFILE_RELEASE_ || true); do
        unset "$v"
      done
      export CARGO_TARGET_DIR="$VARIANT_TARGET"
      for kv in "${ENV_OVERRIDES[@]}"; do
        export "$kv"
      done
      cd "$ROOT"
      "${CARGO_CMD[@]}" build --manifest-path rust/Cargo.toml --locked --release >&2
    )
    t_end="$(now_monotonic)"
    RUST_BUILD_SEC="$(python3 -c 'import sys; print(f"{float(sys.argv[2]) - float(sys.argv[1]):.4f}")' "$t_start" "$t_end")"

    RAW_ARCHIVE="$VARIANT_TARGET/release/libgusset.a"
    [[ -f "$RAW_ARCHIVE" ]] || { echo "error: missing built archive $RAW_ARCHIVE" >&2; exit 1; }
    RAW_ARCHIVE_BYTES="$(file_size_bytes "$RAW_ARCHIVE")"

    echo "[stage] Stripping LTO bitcode via scripts/stage-gusset.sh" >&2
    bash "$STAGE_SCRIPT" "$RAW_ARCHIVE" >&2
    STAGED_ARCHIVE_BYTES="$(file_size_bytes "$STAGED_ARCHIVE")"

    for gspec in "${GO_SPECS[@]}"; do
      IFS=$'\t' read -r glabel gval < <(parse_label_val "$gspec")
      GO_BIN="$(command -v "$gval" 2>/dev/null || true)"
      [[ -n "$GO_BIN" && -x "$GO_BIN" ]] || { echo "error: go binary not found or not executable: $gval" >&2; exit 1; }
      GO_VERSION="$(cd "$ROOT" && "$GO_BIN" version | awk '{print $3}')"

      # Build concise configuration label including only axes that vary (or all if single)
      parts=()
      if [[ ${#GO_SPECS[@]} -gt 1 || ( ${#RUST_SPECS[@]} -eq 1 && ${#PROFILE_SPECS[@]} -eq 1 ) ]]; then
        parts+=("go:${glabel}")
      fi
      if [[ ${#RUST_SPECS[@]} -gt 1 ]]; then
        parts+=("rust:${rlabel}")
      fi
      if [[ ${#PROFILE_SPECS[@]} -gt 1 ]]; then
        parts+=("prof:${plabel}")
      fi
      CFG_ID="$(IFS='/'; echo "${parts[*]}")"

      TEST_BIN="$WORKDIR/gusseterr.test.${cfg_index}"
      echo "[link]  Config=$CFG_ID ($GO_VERSION) -> go test -c" >&2
      (
        cd "$ROOT"
        GOWORK=off "$GO_BIN" test -c -o "$TEST_BIN" ./internal/gusseterr >&2
      )
      TEST_BIN_BYTES="$(file_size_bytes "$TEST_BIN")"

      CFG_IDS+=("$CFG_ID")
      CFG_BINS+=("$TEST_BIN")

      python3 -c '
import json, sys
obj = {
    "id": sys.argv[1],
    "go_label": sys.argv[2],
    "go_version": sys.argv[3],
    "rust_label": sys.argv[4],
    "rust_version": sys.argv[5],
    "profile_label": sys.argv[6],
    "rust_build_sec": float(sys.argv[7]),
    "raw_archive_bytes": int(sys.argv[8]),
    "staged_archive_bytes": int(sys.argv[9]),
    "test_binary_bytes": int(sys.argv[10]),
    "raw_files": [],
}
print(json.dumps(obj))
' "$CFG_ID" "$glabel" "$GO_VERSION" "$rlabel" "$RUST_VERSION" "$plabel" \
  "$RUST_BUILD_SEC" "$RAW_ARCHIVE_BYTES" "$STAGED_ARCHIVE_BYTES" "$TEST_BIN_BYTES" >> "$CFG_META_JSONL"

      cfg_index=$((cfg_index + 1))
    done
  done
done

NUM_CFGS=${#CFG_IDS[@]}
ROUNDS_LOG_JSONL="$WORKDIR/rounds.jsonl"
: > "$ROUNDS_LOG_JSONL"

echo "=== Running $ROUNDS interleaved rounds across $NUM_CFGS configuration(s) ===" >&2

for ((r = 1; r <= ROUNDS; r++)); do
  LOAD_BEFORE="$(get_loadavg)"
  ORDER_IDS=()
  # Rotate start offset each round to cancel both drift and within-round position bias.
  start_idx=$(( (r - 1) % NUM_CFGS ))
  for ((step = 0; step < NUM_CFGS; step++)); do
    idx=$(( (start_idx + step) % NUM_CFGS ))
    cid="${CFG_IDS[$idx]}"
    bin="${CFG_BINS[$idx]}"
    ORDER_IDS+=("$cid")
    raw_out="$WORKDIR/raw_c${idx}_r${r}.txt"
    echo "[round $r/$ROUNDS] Running $cid (load before: $LOAD_BEFORE)" >&2
    (
      cd "$ROOT/internal/gusseterr"
      "$bin" -test.run '^$' -test.bench "$BENCH_REGEX" -test.benchmem -test.benchtime "$BENCHTIME" -test.count 1
    ) > "$raw_out"
  done
  LOAD_AFTER="$(get_loadavg)"
  echo "[round $r/$ROUNDS] Complete (load after: $LOAD_AFTER)" >&2

  python3 -c '
import json, sys
print(json.dumps({
    "round": int(sys.argv[1]),
    "load_before": sys.argv[2],
    "load_after": sys.argv[3],
    "order": sys.argv[4:],
}))
' "$r" "$LOAD_BEFORE" "$LOAD_AFTER" "${ORDER_IDS[@]}" >> "$ROUNDS_LOG_JSONL"
done

# Assemble final metadata JSON for the Python analyzer
META_JSON="$WORKDIR/meta.json"
GIT_COMMIT="$(git -C "$ROOT" rev-parse --short HEAD 2>/dev/null || echo "unknown")"
HOST_OS="$(uname -s)"
HOST_ARCH="$(uname -m)"
HOST_KERNEL="$(uname -r)"
HOST_CPU="$(get_cpu_model)"

python3 -c '
import json, sys
from pathlib import Path

workdir = Path(sys.argv[1])
rounds = int(sys.argv[2])
configs = [json.loads(line) for line in (workdir / "configs.jsonl").read_text().splitlines() if line.strip()]
for idx, cfg in enumerate(configs):
    cfg["raw_files"] = [str(workdir / f"raw_c{idx}_r{r}.txt") for r in range(1, rounds + 1)]
rounds_log = [json.loads(line) for line in (workdir / "rounds.jsonl").read_text().splitlines() if line.strip()]

meta = {
    "timestamp_utc": sys.argv[3],
    "git_commit": sys.argv[4],
    "rounds": rounds,
    "bench_regex": sys.argv[5],
    "benchtime": sys.argv[6],
    "host": {
        "os": sys.argv[7],
        "arch": sys.argv[8],
        "kernel": sys.argv[9],
        "cpu": sys.argv[10],
    },
    "configs": configs,
    "rounds_log": rounds_log,
}
(workdir / "meta.json").write_text(json.dumps(meta, indent=2), encoding="utf-8")
' "$WORKDIR" "$ROUNDS" "$TIMESTAMP_UTC" "$GIT_COMMIT" "$BENCH_REGEX" "$BENCHTIME" \
  "$HOST_OS" "$HOST_ARCH" "$HOST_KERNEL" "$HOST_CPU"

if [[ $WRITE_REPORT -eq 1 ]]; then
  python3 "$ANALYZER" --meta "$META_JSON" --out "$OUT_FILE"
  echo "Wrote benchmark report: $OUT_FILE" >&2
else
  python3 "$ANALYZER" --meta "$META_JSON"
fi
