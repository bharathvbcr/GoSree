#!/usr/bin/env bash
# Measures the benchmarks of this revision and its base, and fails if one of them got more than 10% worse.
#
# The runners are shared machines, and one slow spell can push one of about a hundred benchmarks over the
# limit. So a failed comparison is measured once more from the start, and only a second failure counts.
# A real regression is there both times. The limit is the same for both.
#
# Usage: bench-compare.sh <base checkout> <directory with the built benchmarks> <directory for the results>
# Run it at the root of this revision. The results are in first/ and, after a failed comparison, second/.
set -euo pipefail

if [[ $# -ne 3 ]]; then
  echo "usage: $0 <base checkout> <built benchmarks> <results>" >&2
  exit 2
fi
base=$1
built=$2
results=$3
rounds=8

bench_side() {
  local tag=$1 dir=$2 out=$3
  # Both sides benchmark the packages of this revision, or a pull request that only
  # adds code would look like a slower solver.
  local corpus=$PWD
  local common=(-test.run '^$' -test.benchtime=250ms -test.count=1 -test.benchmem)
  {
    (cd "$dir/internal/gusseterr" && GUSSETERR_BENCH_FRAME="$built/bench.frame" "$built/$tag-gusseterr.test" "${common[@]}" -test.bench '^(BenchmarkSolvePackageAB|BenchmarkSolveFrameFile)$')
    (cd "$dir/passes/errcheck" && GOSREE_BENCH_CORPUS="$corpus" "$built/$tag-errcheck.test" "${common[@]}" -test.bench '^(BenchmarkShadowScan|BenchmarkSafeErrAnalyzer|BenchmarkSafeErrRealCorpusAB)$')
    (cd "$dir/cap" && "$built/$tag-cap.test" "${common[@]}" -test.bench '^(BenchmarkBorrowMut|BenchmarkMove)$')
  } >> "$out/$tag.txt"
  "$built/$tag-solver.bench" --rounds 6 >> "$out/$tag-rust.txt"
}

measure() {
  local out=$1 i
  mkdir -p "$out"
  rm -f "$out"/{old,new,old-rust,new-rust}.txt
  for ((i = 0; i < rounds; i++)); do
    # Each side goes first in half of the rounds, so that a machine that gets slower or
    # faster does not favour one.
    if ((i % 2 == 0)); then
      bench_side old "$base" "$out"
      bench_side new "$PWD" "$out"
    else
      bench_side new "$PWD" "$out"
      bench_side old "$base" "$out"
    fi
  done
}

# compare exits with 1 if a benchmark is over the limit. Both comparisons are always made.
compare() {
  local out=$1 bad=0
  benchstat "$out/old.txt" "$out/new.txt" | tee "$out/delta.txt"
  benchstat -format csv "$out/old.txt" "$out/new.txt" > "$out/delta.csv"
  benchstat "$out/old-rust.txt" "$out/new-rust.txt" | tee "$out/delta-rust.txt"
  benchstat -format csv "$out/old-rust.txt" "$out/new-rust.txt" > "$out/delta-rust.csv"
  go run ./tools/ci/benchgate regress \
    -min-samples "$rounds" \
    -metric sec/op=10 \
    -metric B/op=10 \
    -metric allocs/op=10 \
    -metric rust-live-B=10 \
    "$out/delta.csv" || bad=1
  go run ./tools/ci/benchgate regress \
    -min-samples "$rounds" \
    -metric sec/op=10 \
    "$out/delta-rust.csv" || bad=1
  if ((bad)); then echo failed > "$out/verdict"; else echo passed > "$out/verdict"; fi
}

measure "$results/first"
compare "$results/first"
if [[ $(cat "$results/first/verdict") == passed ]]; then
  exit 0
fi

echo "::warning title=Benchmarks measured again::The first comparison was over the limit. Measuring again to tell a regression from a slow spell of the runner."
measure "$results/second"
compare "$results/second"
if [[ $(cat "$results/second/verdict") == passed ]]; then
  echo "The second comparison is within the limit, so the first one was noise."
  exit 0
fi
echo "::error title=Benchmark regression::Both comparisons were over the limit."
exit 1
