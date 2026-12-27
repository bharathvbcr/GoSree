#!/usr/bin/env bash
# Shared CI helper for linking and isolating the sibling Gusset checkout.
#
# Subcommands:
#   link-workspace [workspace]
#     Atomically links $(dirname "$workspace")/gusset -> "$workspace/third_party/gusset"
#     using `ln -sfn`, failing fast if the destination is an existing non-symlink.
#
#   prepare-base [base_dir] [runner_temp] [workspace]
#     Reads GUSSET_PIN from "$base_dir/tools/ci/versions.env" and "$workspace/tools/ci/versions.env".
#     If both pins match, links "$runner_temp/gusset" -> "$workspace/third_party/gusset" without
#     fetching over the network. Otherwise, fetches $BASE_SHA's pinned Gusset commit into
#     "$runner_temp/base-gusset" (without persisting credentials), verifies HEAD and go.mod pin
#     parity, and links "$runner_temp/gusset" -> "$runner_temp/base-gusset".
set -euo pipefail

usage() {
  echo "usage: $0 <link-workspace [workspace] | prepare-base [base_dir] [runner_temp] [workspace]>" >&2
  exit 2
}

link_gusset_dir() {
  local src="${1%/}"
  local dest="${2%/}"
  if [ ! -f "$src/go.mod" ] || [ ! -f "$src/crates/gusset/Cargo.toml" ]; then
    echo "setup-gusset.sh: invalid gusset source directory: $src" >&2
    return 1
  fi
  if [ ! -L "$dest" ] && [ -e "$dest" ]; then
    echo "setup-gusset.sh: refusing to overwrite non-symlink path: $dest" >&2
    return 1
  fi
  ln -sfn "$src" "$dest"
  test -f "$dest/go.mod"
  test -f "$dest/crates/gusset/Cargo.toml"
}

read_gusset_pin() {
  local env_file="$1"
  if [ ! -f "$env_file" ]; then
    echo "setup-gusset.sh: missing versions manifest: $env_file" >&2
    return 1
  fi
  local pin
  pin="$(awk '/^[[:space:]]*GUSSET_PIN=/{sub(/^[[:space:]]*GUSSET_PIN=/, ""); sub(/[[:space:]]*(#.*)?$/, ""); gsub(/^["'\'']|["'\'']$/, ""); print; exit}' "$env_file")"
  if [[ ! "$pin" =~ ^[0-9a-f]{40}$ ]]; then
    echo "setup-gusset.sh: invalid GUSSET_PIN '$pin' in $env_file (expected 40-hex commit SHA)" >&2
    return 1
  fi
  printf '%s\n' "$pin"
}

read_gomod_gusset_short() {
  local gomod_file="$1"
  if [ ! -f "$gomod_file" ]; then
    echo "setup-gusset.sh: missing go.mod: $gomod_file" >&2
    return 1
  fi
  local vers
  vers="$(awk '
    $1 == "github.com/bharathvbcr/gusset" { print $2 }
    $1 == "require" && $2 == "github.com/bharathvbcr/gusset" { print $3 }
  ' "$gomod_file")"
  local count
  count="$(printf '%s\n' "$vers" | awk 'NF { n++ } END { print n + 0 }')"
  if [ "$count" -ne 1 ]; then
    echo "setup-gusset.sh: expected 1 gusset require line in $gomod_file, found $count" >&2
    return 1
  fi
  local short="${vers##*-}"
  if [[ ! "$short" =~ ^[0-9a-f]{12}$ ]]; then
    echo "setup-gusset.sh: gusset version '$vers' in $gomod_file is not a 12-hex pseudo-version" >&2
    return 1
  fi
  printf '%s\n' "$short"
}

cmd_link_workspace() {
  local workspace="${1:-${GITHUB_WORKSPACE:-}}"
  workspace="${workspace%/}"
  if [ -z "$workspace" ]; then
    echo "setup-gusset.sh: link-workspace requires workspace argument or GITHUB_WORKSPACE" >&2
    return 1
  fi
  link_gusset_dir "$workspace/third_party/gusset" "$(dirname "$workspace")/gusset"
}

cmd_prepare_base() {
  local base_dir="${1:-${RUNNER_TEMP:-}/base}"
  local runner_temp="${2:-${RUNNER_TEMP:-}}"
  local workspace="${3:-${GITHUB_WORKSPACE:-$PWD}}"
  base_dir="${base_dir%/}"
  runner_temp="${runner_temp%/}"
  workspace="${workspace%/}"

  if [ -z "$base_dir" ] || [ -z "$runner_temp" ] || [ -z "$workspace" ]; then
    echo "setup-gusset.sh: prepare-base requires base_dir, RUNNER_TEMP, and GITHUB_WORKSPACE" >&2
    return 1
  fi

  local head_pin base_pin
  head_pin="$(read_gusset_pin "$workspace/tools/ci/versions.env")"
  base_pin="$(read_gusset_pin "$base_dir/tools/ci/versions.env")"

  if [ "$base_pin" = "$head_pin" ]; then
    link_gusset_dir "$workspace/third_party/gusset" "$runner_temp/gusset"
    return 0
  fi

  local gomod_short
  gomod_short="$(read_gomod_gusset_short "$base_dir/go.mod")"
  if [ "${base_pin:0:12}" != "$gomod_short" ]; then
    echo "setup-gusset.sh: base GUSSET_PIN $base_pin does not match base go.mod suffix $gomod_short" >&2
    return 1
  fi

  local repo_url="${GUSSET_REPO_URL:-https://github.com/bharathvbcr/gusset.git}"
  local base_gusset="$runner_temp/base-gusset"
  rm -rf -- "$base_gusset"
  mkdir -p -- "$base_gusset"

  git -c init.defaultBranch=main -C "$base_gusset" init -q
  git -c credential.helper= -C "$base_gusset" fetch --no-tags --depth 1 "$repo_url" "$base_pin"
  git -C "$base_gusset" checkout -q --detach FETCH_HEAD

  local got_sha got_short12
  got_sha="$(git -C "$base_gusset" rev-parse HEAD)"
  if [ "$got_sha" != "$base_pin" ]; then
    echo "setup-gusset.sh: fetched commit $got_sha, want $base_pin" >&2
    return 1
  fi
  got_short12="$(git -C "$base_gusset" rev-parse --short=12 HEAD)"
  if [ "$got_short12" != "$gomod_short" ]; then
    echo "setup-gusset.sh: fetched short commit $got_short12 does not match base go.mod suffix $gomod_short" >&2
    return 1
  fi

  link_gusset_dir "$base_gusset" "$runner_temp/gusset"
}

subcmd="${1:-}"
if [ -z "$subcmd" ]; then
  usage
fi
shift

case "$subcmd" in
  link-workspace)
    cmd_link_workspace "$@"
    ;;
  prepare-base)
    cmd_prepare_base "$@"
    ;;
  *)
    usage
    ;;
esac
