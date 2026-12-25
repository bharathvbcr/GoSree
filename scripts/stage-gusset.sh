#!/usr/bin/env bash
# Stage rust/target/release/libgusset.a into rust/target/gusset/libgusset.a with
# LTO bitcode sections removed.
#
# Go 1.26.11+ / 1.27.4+ (GO-2026-6853) recursively scan every local -L directory
# named in #cgo LDFLAGS and reject any archive member carrying LTO IR sections
# (ELF .llvmbc/.llvmcmd/.gnu.lto_*, Mach-O __LLVM,__bitcode). Rust staticlibs
# embed bitcode from the prebuilt std rlibs regardless of rustc flags, so we
# stage the archive into a dedicated directory and strip LTO sections before Go
# links it (matching gusset's internal/ltostrip staging pattern).
set -euo pipefail

ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
SRC="${1:-$ROOT/rust/target/release/libgusset.a}"
DST_DIR="$ROOT/rust/target/gusset"
DST="$DST_DIR/libgusset.a"

if [[ ! -f "$SRC" ]]; then
  echo "stage-gusset.sh: missing $SRC (run: cargo build --manifest-path rust/Cargo.toml --locked --release)" >&2
  exit 1
fi

SRC_ABS="$(cd -- "$(dirname -- "$SRC")" && pwd)/$(basename -- "$SRC")"

find_gusset_dir() {
  local cand
  for cand in "${GUSSET_DIR:-}" "$ROOT/third_party/gusset" "$ROOT/../gusset"; do
    if [[ -n "$cand" && -f "$cand/tools/gussetseal/main.go" ]]; then
      (cd -- "$cand" && pwd)
      return 0
    fi
  done
  echo "stage-gusset.sh: cannot find gusset checkout with tools/gussetseal (checked GUSSET_DIR, third_party/gusset, ../gusset)" >&2
  exit 1
}

command -v go >/dev/null 2>&1 || { echo "stage-gusset.sh: go is not on PATH (needed to run gusset's tools/gussetseal)" >&2; exit 1; }
GUSSET_ROOT="$(find_gusset_dir)"
mkdir -p -- "$DST_DIR"
# gussetseal runs on this machine whatever GOOS/GOARCH the caller is building for.
(cd -- "$GUSSET_ROOT" && GOOS= GOARCH= GOWORK=off CGO_ENABLED=0 go run -buildvcs=false ./tools/gussetseal -strip-lto -o "$DST" -- "$SRC_ABS")
echo "staged stripped archive: $DST (verified via gussetseal -strip-lto)"
