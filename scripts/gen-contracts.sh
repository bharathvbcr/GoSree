#!/usr/bin/env bash
# Deterministic Lean 4 -> Go contract & conformance fixture generator.
#
# Usage:
#   scripts/gen-contracts.sh          # Regenerate Go contract files in place
#   scripts/gen-contracts.sh --check  # Fail if committed Go files drift from Lean 4 spec
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SPECS_DIR="$REPO_ROOT/specs"
OWNERSHIP_OUT="$REPO_ROOT/passes/ownership/contracts_generated.go"
FORMAL_OUT="$REPO_ROOT/internal/formal/contracts_generated.go"

CHECK_MODE=0
if [[ "${1:-}" == "--check" ]]; then
  CHECK_MODE=1
elif [[ $# -gt 0 ]]; then
  echo "usage: $0 [--check]" >&2
  exit 2
fi

(cd "$SPECS_DIR" && lake build export-contracts -- -DwarningAsError=true >/dev/null)
EXPORTER="$SPECS_DIR/.lake/build/bin/export-contracts"

TMPDIR_GEN="$(mktemp -d)"
trap 'rm -rf "$TMPDIR_GEN"' EXIT

OWNERSHIP_TMP="$TMPDIR_GEN/ownership_contracts_generated.go"
FORMAL_TMP="$TMPDIR_GEN/formal_contracts_generated.go"

"$EXPORTER" ownership | gofmt > "$OWNERSHIP_TMP"
"$EXPORTER" formal    | gofmt > "$FORMAL_TMP"

if [[ "$CHECK_MODE" -eq 1 ]]; then
  DRIFT=0
  if ! diff -u "$OWNERSHIP_OUT" "$OWNERSHIP_TMP"; then
    echo "ERROR: $OWNERSHIP_OUT is out of sync with specs/FGS/Syntax.lean; run scripts/gen-contracts.sh" >&2
    DRIFT=1
  fi
  if ! diff -u "$FORMAL_OUT" "$FORMAL_TMP"; then
    echo "ERROR: $FORMAL_OUT is out of sync with specs/FGS/Syntax.lean; run scripts/gen-contracts.sh" >&2
    DRIFT=1
  fi
  if [[ "$DRIFT" -ne 0 ]]; then
    exit 1
  fi
  echo "gen-contracts.sh --check: zero drift between Lean 4 spec and generated Go contracts."
else
  cp "$OWNERSHIP_TMP" "$OWNERSHIP_OUT"
  cp "$FORMAL_TMP" "$FORMAL_OUT"
  echo "Generated:"
  echo "  - $OWNERSHIP_OUT"
  echo "  - $FORMAL_OUT"
fi
