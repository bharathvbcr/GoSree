#!/usr/bin/env bash
# Stage rust/target/release/libgusset.a into rust/target/gusset/libgusset.a with
# LTO bitcode sections removed via gusset's `gussetseal -strip-lto`.
#
# Go 1.26.11+ / 1.27.4+ (GO-2026-6853) recursively scan every local -L directory
# named in #cgo LDFLAGS and reject any archive member carrying LTO IR sections
# (ELF .llvmbc/.llvmcmd/.gnu.lto_*, Mach-O __LLVM,__bitcode). Rust staticlibs
# embed bitcode from the prebuilt std rlibs regardless of rustc flags, so we
# stage the archive into a dedicated directory and delegate stripping and
# post-strip ELF/Mach-O verification to `gussetseal -strip-lto` (backed by
# gusset/internal/ltostrip), which only moves the archive into place after
# confirming zero disallowed LTO sections remain and every defined global symbol
# is preserved.
set -euo pipefail

ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"

if [[ "${1:-}" == "--" ]]; then
  shift
fi

SRC="${1:-$ROOT/rust/target/release/libgusset.a}"
DST="${2:-$ROOT/rust/target/gusset/libgusset.a}"
DST_DIR="$(dirname -- "$DST")"

if [[ ! -f "$SRC" ]]; then
  echo "stage-gusset.sh: missing $SRC (run: cargo build --manifest-path rust/Cargo.toml --locked --release)" >&2
  exit 1
fi

find_gusset_dir() {
  if [[ -n "${GUSSET_DIR:-}" ]]; then
    if [[ -d "$GUSSET_DIR/tools/gussetseal" ]]; then
      printf '%s\n' "$GUSSET_DIR"
      return 0
    fi
    echo "stage-gusset.sh: GUSSET_DIR=$GUSSET_DIR does not contain tools/gussetseal" >&2
    exit 1
  fi
  if [[ -d "$ROOT/third_party/gusset/tools/gussetseal" ]]; then
    printf '%s\n' "$ROOT/third_party/gusset"
    return 0
  fi
  if [[ -d "$ROOT/../gusset/tools/gussetseal" ]]; then
    printf '%s\n' "$ROOT/../gusset"
    return 0
  fi
  echo "stage-gusset.sh: missing gusset checkout with tools/gussetseal (checked third_party/gusset and ../gusset)" >&2
  exit 1
}

mkdir -p -- "$DST_DIR"

GUSSETSEAL="${GUSSETSEAL_BIN:-}"
TMP_BIN=""
if [[ -z "$GUSSETSEAL" ]]; then
  GUSSET_CHECKOUT="$(find_gusset_dir)"
  TMP_BIN="$(mktemp "${TMPDIR:-/tmp}/gussetseal.XXXXXX")"
  trap 'rm -f -- "$TMP_BIN"' EXIT
  (
    cd -- "$GUSSET_CHECKOUT"
    GOWORK=off go build -o "$TMP_BIN" ./tools/gussetseal
  )
  GUSSETSEAL="$TMP_BIN"
fi

"$GUSSETSEAL" -strip-lto -o "$DST" -- "$SRC"
chmod 0644 -- "$DST"
