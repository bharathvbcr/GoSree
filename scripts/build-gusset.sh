#!/usr/bin/env bash
# Build rust/target/release/libgusset.a and stage the LTO-stripped archive into
# rust/target/gusset/libgusset.a for cgo linking.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cargo build --manifest-path "$ROOT/rust/Cargo.toml" --locked --release
bash "$ROOT/scripts/stage-gusset.sh"
