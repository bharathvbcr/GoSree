#!/usr/bin/env bash
# usage: scripts/stage-gusset.sh [SOURCE_ARCHIVE]
#
# Stage rust/target/release/libgusset.a (or SOURCE_ARCHIVE) into
# rust/target/gusset/libgusset.a with its LTO sections removed, and write the
# staged archive's hash to internal/gusseterr/zz_archive_hash.go so Go relinks
# when it changes. internal/gusseterr/gen.go does all of it and says why. It
# deletes the old archive first, so a stage that fails after that leaves nothing
# to link. If go cannot run gen.go at all, the old archive stays.
set -euo pipefail

ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
if [[ "${1:-}" == "--" ]]; then
  shift
fi
SRC="${1:-$ROOT/rust/target/release/libgusset.a}"
[[ "$SRC" == /* ]] || SRC="$PWD/$SRC"

command -v go >/dev/null 2>&1 || { echo "stage-gusset.sh: go is not on PATH" >&2; exit 1; }
cd -- "$ROOT/internal/gusseterr"
# gen.go runs on this machine whatever GOOS/GOARCH the caller is building for.
# Empty values would not do: go then falls back to those set by `go env -w`.
GOOS="$(go env GOHOSTOS)" GOARCH="$(go env GOHOSTARCH)"
export GOOS GOARCH
GOWORK=off CGO_ENABLED=0 exec go run gen.go "$SRC"
