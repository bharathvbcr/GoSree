#!/usr/bin/env bash
# Stage rust/target/release/libgusset.a into rust/target/gusset/libgusset.a with
# LTO bitcode sections removed and update internal/gusseterr/zz_archive_hash.go.
#
# Go 1.26.11+ / 1.27.4+ (GO-2026-6853) recursively scan every local -L directory
# named in #cgo LDFLAGS and reject any archive member carrying LTO IR sections
# (ELF .llvmbc/.llvmcmd/.gnu.lto_*, Mach-O __LLVM,__bitcode). This script wraps
# `go generate ./internal/gusseterr`, which delegates LTO stripping and
# post-strip ELF/Mach-O verification to `gussetseal -strip-lto` from the pinned
# gusset module (honoring $OBJCOPY and ${RUSTC:-rustc}).
set -euo pipefail

ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
command -v go >/dev/null 2>&1 || { echo "stage-gusset.sh: go is not on PATH (needed to run internal/gusseterr/gen.go)" >&2; exit 1; }
# gen.go and gussetseal run on this machine whatever GOOS/GOARCH the caller is building for.
export GOOS= GOARCH= CGO_ENABLED=0 GOWORK="${GOWORK:-off}"

if [[ $# -eq 0 ]]; then
  cd -- "$ROOT"
  exec go generate ./internal/gusseterr
fi

SRC="$1"
if [[ "$SRC" != /* ]]; then
  SRC="$(pwd)/$SRC"
fi
cd -- "$ROOT/internal/gusseterr"
exec go run -buildvcs=false gen.go "$SRC"
