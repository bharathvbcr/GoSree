#!/usr/bin/env bash
# Stage rust/target/release/libgusset.a into rust/target/gusset/libgusset.a with
# LTO bitcode sections removed and verified.
#
# Go 1.26.11+ / 1.27.4+ (GO-2026-6853) recursively scan every local -L directory
# named in #cgo LDFLAGS and reject any archive member carrying LTO IR sections
# (ELF .llvmbc/.llvmcmd/.gnu.lto_*, Mach-O __LLVM,__bitcode). Rust staticlibs
# embed bitcode from the prebuilt std rlibs regardless of rustc flags, so we
# stage the archive into a dedicated directory, strip LTO sections, and verify
# that zero disallowed LTO sections remain and all defined global symbols are
# preserved before moving the archive into place.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SRC="${1:-$ROOT/rust/target/release/libgusset.a}"
DST="${2:-$ROOT/rust/target/gusset/libgusset.a}"
DST_DIR="$(dirname -- "$DST")"

if [[ ! -f "$SRC" ]]; then
  echo "stage-gusset.sh: missing $SRC (run: cargo build --manifest-path rust/Cargo.toml --locked --release)" >&2
  exit 1
fi

rust_llvm_bin() {
  local tool="$1" sysroot host candidate
  sysroot="$(rustc --print sysroot 2>/dev/null || true)"
  host="$(rustc -vV 2>/dev/null | sed -n 's/^host: //p')"
  candidate="$sysroot/lib/rustlib/$host/bin/$tool"
  if [[ -n "$sysroot" && -n "$host" && -x "$candidate" ]]; then
    printf '%s\n' "$candidate"
    return 0
  fi
  return 1
}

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
  local rust_objcopy
  if rust_objcopy="$(rust_llvm_bin rust-objcopy)" && "$rust_objcopy" --version >/dev/null 2>&1; then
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

find_section_inspector() {
  if [[ -n "${LLVM_READOBJ:-}" ]]; then
    "$LLVM_READOBJ" --version >/dev/null 2>&1 || { echo "stage-gusset.sh: \$LLVM_READOBJ=$LLVM_READOBJ does not run" >&2; exit 1; }
    printf 'llvm-readobj:%s\n' "$LLVM_READOBJ"
    return 0
  fi
  if [[ "$(uname -s)" == "Darwin" ]]; then
    if [[ -n "${OTOOL:-}" ]]; then
      command -v "$OTOOL" >/dev/null 2>&1 || [[ -x "$OTOOL" ]] || { echo "stage-gusset.sh: \$OTOOL=$OTOOL does not run" >&2; exit 1; }
      printf 'otool:%s\n' "$OTOOL"
      return 0
    fi
    if command -v llvm-readobj >/dev/null 2>&1 && llvm-readobj --version >/dev/null 2>&1; then
      printf 'llvm-readobj:%s\n' "$(command -v llvm-readobj)"
      return 0
    fi
    local rust_readobj
    if rust_readobj="$(rust_llvm_bin llvm-readobj)" && "$rust_readobj" --version >/dev/null 2>&1; then
      printf 'llvm-readobj:%s\n' "$rust_readobj"
      return 0
    fi
    if command -v otool >/dev/null 2>&1; then
      printf 'otool:%s\n' "$(command -v otool)"
      return 0
    fi
    echo "stage-gusset.sh: no section verification tool found (need llvm-readobj or otool)" >&2
    exit 1
  fi

  if [[ -n "${READELF:-}" ]]; then
    "$READELF" --version >/dev/null 2>&1 || { echo "stage-gusset.sh: \$READELF=$READELF does not run" >&2; exit 1; }
    printf 'readelf:%s\n' "$READELF"
    return 0
  fi
  if command -v llvm-readobj >/dev/null 2>&1 && llvm-readobj --version >/dev/null 2>&1; then
    printf 'llvm-readobj:%s\n' "$(command -v llvm-readobj)"
    return 0
  fi
  local rust_readobj
  if rust_readobj="$(rust_llvm_bin llvm-readobj)" && "$rust_readobj" --version >/dev/null 2>&1; then
    printf 'llvm-readobj:%s\n' "$rust_readobj"
    return 0
  fi
  if command -v readelf >/dev/null 2>&1 && readelf --version >/dev/null 2>&1; then
    printf 'readelf:%s\n' "$(command -v readelf)"
    return 0
  fi
  echo "stage-gusset.sh: no section verification tool found (need llvm-readobj or readelf)" >&2
  exit 1
}

find_nm() {
  if [[ -n "${NM:-}" ]]; then
    if [[ "$(uname -s)" == "Darwin" ]]; then
      command -v "$NM" >/dev/null 2>&1 || [[ -x "$NM" ]] || { echo "stage-gusset.sh: \$NM=$NM does not run" >&2; exit 1; }
    else
      "$NM" --version >/dev/null 2>&1 || { echo "stage-gusset.sh: \$NM=$NM does not run" >&2; exit 1; }
    fi
    printf '%s\n' "$NM"
    return 0
  fi
  if command -v llvm-nm >/dev/null 2>&1 && llvm-nm --version >/dev/null 2>&1; then
    command -v llvm-nm
    return 0
  fi
  local rust_nm
  if rust_nm="$(rust_llvm_bin llvm-nm)" && "$rust_nm" --version >/dev/null 2>&1; then
    printf '%s\n' "$rust_nm"
    return 0
  fi
  if command -v nm >/dev/null 2>&1; then
    command -v nm
    return 0
  fi
  echo "stage-gusset.sh: no nm tool found (need llvm-nm or nm for symbol verification)" >&2
  exit 1
}

safe_path() {
  case "$1" in
    -*) printf './%s\n' "$1" ;;
    *)  printf '%s\n' "$1" ;;
  esac
}

extract_defined_globals() {
  local nm_tool="$1" archive="$2" out_file="$3" raw_file="$4" safe_archive
  safe_archive="$(safe_path "$archive")"
  if ! "$nm_tool" -g -P "$safe_archive" >"$raw_file"; then
    echo "stage-gusset.sh: $nm_tool failed inspecting $archive" >&2
    return 1
  fi
  awk '
    /\[.*\]:$/ {
      m = $0
      sub(/^.*\[/, "", m)
      sub(/\]:$/, "", m)
      member = m
      next
    }
    /:$/ && NF == 1 {
      m = $0
      sub(/:$/, "", m)
      member = m
      next
    }
    NF >= 2 && $2 != "U" && $2 != "u" {
      printf "%s\t%s\n", member, $1
    }
  ' "$raw_file" | LC_ALL=C sort >"$out_file"
}

verify_stripped() {
  local src="$1" stripped="$2" work_dir="$3"
  local inspector kind tool nm_tool sec_out bad_secs src_raw tmp_raw src_syms tmp_syms safe_stripped

  inspector="$(find_section_inspector)"
  kind="${inspector%%:*}"
  tool="${inspector#*:}"
  nm_tool="$(find_nm)"
  safe_stripped="$(safe_path "$stripped")"

  sec_out="$work_dir/sections.txt"
  case "$kind" in
    readelf)
      if ! "$tool" -S -W "$safe_stripped" >"$sec_out"; then
        echo "stage-gusset.sh: $tool failed inspecting $stripped" >&2
        return 1
      fi
      bad_secs="$(awk '
        /^[[:space:]]*\[[[:space:]]*[0-9]+\][[:space:]]+/ {
          line = $0
          sub(/^[[:space:]]*\[[[:space:]]*[0-9]+\][[:space:]]+/, "", line)
          split(line, fields, /[[:space:]]+/)
          name = fields[1]
          if (name ~ /^(\.llvmbc|\.llvmcmd|\.gnu\.lto_.*|\.gnu\.debuglto_.*|\.llvm\.lto.*)$/) {
            print name
          }
        }
      ' "$sec_out")"
      ;;
    llvm-readobj)
      if ! "$tool" --sections "$safe_stripped" >"$sec_out"; then
        echo "stage-gusset.sh: $tool failed inspecting $stripped" >&2
        return 1
      fi
      bad_secs="$(awk '
        /^[[:space:]]*Name:[[:space:]]+/ {
          name = $2
          if (name ~ /^(\.llvmbc|\.llvmcmd|\.gnu\.lto_.*|\.gnu\.debuglto_.*|\.llvm\.lto.*)$/) {
            print name
          }
        }
        /^[[:space:]]*Segment:[[:space:]]+/ {
          seg = $2
          if (seg == "__LLVM" && (name == "__bitcode" || name == "__cmdline" || name == "__asm")) {
            print seg "," name
          }
        }
      ' "$sec_out")"
      ;;
    otool)
      if ! "$tool" -l "$safe_stripped" >"$sec_out"; then
        echo "stage-gusset.sh: $tool failed inspecting $stripped" >&2
        return 1
      fi
      bad_secs="$(awk '
        $1 == "sectname" { sect = $2 }
        $1 == "segname" {
          if ($2 == "__LLVM" && (sect == "__bitcode" || sect == "__cmdline" || sect == "__asm")) {
            print $2 "," sect
          }
        }
      ' "$sec_out")"
      ;;
    *)
      echo "stage-gusset.sh: unsupported section inspector: $kind" >&2
      return 1
      ;;
  esac

  if [[ -n "$bad_secs" ]]; then
    echo "stage-gusset.sh: post-strip verification failed: disallowed LTO section(s) remain in $stripped:" >&2
    printf '%s\n' "$bad_secs" | LC_ALL=C sort -u >&2
    return 1
  fi

  src_raw="$work_dir/src.nm"
  tmp_raw="$work_dir/tmp.nm"
  src_syms="$work_dir/src.syms"
  tmp_syms="$work_dir/tmp.syms"

  extract_defined_globals "$nm_tool" "$src" "$src_syms" "$src_raw" || return 1
  extract_defined_globals "$nm_tool" "$stripped" "$tmp_syms" "$tmp_raw" || return 1

  if ! cmp -s -- "$src_syms" "$tmp_syms"; then
    echo "stage-gusset.sh: post-strip verification failed: defined global symbols changed between $src and $stripped" >&2
    diff -u -- "$src_syms" "$tmp_syms" | head -n 40 >&2 || true
    return 1
  fi
}

TOOL="$(find_objcopy)"
mkdir -p -- "$DST_DIR"

MKTEMP_DIR="$(safe_path "$DST_DIR")"
TMP="$(mktemp "$MKTEMP_DIR/.libgusset.a.XXXXXX")"
VERIFY_DIR="$(mktemp -d "${TMPDIR:-/tmp}/stage-gusset-verify.XXXXXX")"
cleanup() {
  rm -f -- "$TMP"
  rm -rf -- "$VERIFY_DIR"
}
trap cleanup EXIT

cp -- "$SRC" "$TMP"

if [[ "$(uname -s)" == "Darwin" ]]; then
  "$TOOL" \
    --remove-section=__LLVM,__bitcode \
    --remove-section=__LLVM,__cmdline \
    --remove-section=__LLVM,__asm \
    -- "$TMP"
else
  "$TOOL" \
    --remove-section=.llvmbc \
    --remove-section=.llvmcmd \
    --remove-section=.gnu.lto_* \
    --remove-section=.gnu.debuglto_* \
    --remove-section=.llvm.lto* \
    -- "$TMP"
fi

verify_stripped "$SRC" "$TMP" "$VERIFY_DIR"

chmod 0644 -- "$TMP"
mv -f -- "$TMP" "$DST"
rm -rf -- "$VERIFY_DIR"
trap - EXIT
echo "staged stripped archive: $DST (using $(basename -- "$TOOL"))"
