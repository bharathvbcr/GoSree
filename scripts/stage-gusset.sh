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

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SRC="${1:-$ROOT/rust/target/release/libgusset.a}"
DST_DIR="$ROOT/rust/target/gusset"
DST="$DST_DIR/libgusset.a"

if [[ ! -f "$SRC" ]]; then
  echo "stage-gusset.sh: missing $SRC (run: cargo build --manifest-path rust/Cargo.toml --locked --release)" >&2
  exit 1
fi

find_objcopy() {
  if [[ -n "${OBJCOPY:-}" ]]; then
    "$OBJCOPY" --version >/dev/null 2>&1 || { echo "stage-gusset.sh: \$OBJCOPY=$OBJCOPY does not run" >&2; exit 1; }
    printf '%s\n' "$OBJCOPY"
    return 0
  fi
  if command -v llvm-objcopy >/dev/null 2>&1 && llvm-objcopy --version >/dev/null 2>&1; then
    command -v llvm-objcopy
    return 0
  fi
  local sysroot host rust_objcopy
  sysroot="$(rustc --print sysroot 2>/dev/null || true)"
  host="$(rustc -vV 2>/dev/null | sed -n 's/^host: //p')"
  rust_objcopy="$sysroot/lib/rustlib/$host/bin/rust-objcopy"
  if [[ -n "$sysroot" && -n "$host" && -x "$rust_objcopy" ]] && "$rust_objcopy" --version >/dev/null 2>&1; then
    printf '%s\n' "$rust_objcopy"
    return 0
  fi
  if [[ "$(uname -s)" != "Darwin" ]] && command -v objcopy >/dev/null 2>&1 && objcopy --version >/dev/null 2>&1; then
    command -v objcopy
    return 0
  fi
  echo "stage-gusset.sh: no objcopy found (install llvm-tools via 'rustup component add llvm-tools' or set OBJCOPY)" >&2
  exit 1
}

TOOL="$(find_objcopy)"
mkdir -p "$DST_DIR"
TMP="$(mktemp "$DST_DIR/.libgusset.a.XXXXXX")"
trap 'rm -f "$TMP"' EXIT
cp "$SRC" "$TMP"

if [[ "$(uname -s)" == "Darwin" ]]; then
  "$TOOL" \
    --remove-section=__LLVM,__bitcode \
    --remove-section=__LLVM,__cmdline \
    --remove-section=__LLVM,__asm \
    "$TMP"
else
  "$TOOL" \
    --remove-section=.llvmbc \
    --remove-section=.llvmcmd \
    --remove-section=.gnu.lto_* \
    --remove-section=.gnu.debuglto_* \
    --remove-section=.llvm.lto* \
    "$TMP"
fi

chmod 0644 "$TMP"
mv -f "$TMP" "$DST"
trap - EXIT
echo "staged stripped archive: $DST (using $(basename "$TOOL"))"
