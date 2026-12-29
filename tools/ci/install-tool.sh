#!/bin/sh
# install-tool.sh — verify and install pinned CI tools declared in versions.env.
#
# usage: tools/ci/install-tool.sh <tool> [tool ...]
#
# Supported tools:
#   staticcheck    Go module honnef.co/go/tools/cmd/staticcheck
#   govulncheck    Go module golang.org/x/vuln/cmd/govulncheck
#   benchstat      Go module golang.org/x/perf/cmd/benchstat
#   cargo-deny     crates.io crate cargo-deny
#   cargo-fuzz     crates.io crate cargo-fuzz
#   kani-verifier  crates.io crate kani-verifier
#   kani-bundle    Linux x86_64 Kani release tarball (verified against versions.env)
#
# Set TOOL_INSTALL_DIR to isolate installation into a directory (e.g.
# $RUNNER_TEMP/bench-tools on self-hosted runners). Go binaries land in
# $TOOL_INSTALL_DIR/bin and Cargo crates install with --root $TOOL_INSTALL_DIR.
# For kani-bundle, set KANI_BUNDLE_OUT to control the output tarball path
# (defaults to $TOOL_INSTALL_DIR/kani-$KANI_VERSION-x86_64-unknown-linux-gnu.tar.gz).

set -u

here=$(cd -- "$(dirname -- "$0")" && pwd)
# shellcheck source=tools/ci/versions.env
. "$here/versions.env"

if [ $# -eq 0 ]; then
	echo "usage: tools/ci/install-tool.sh <tool> [tool ...]" >&2
	exit 2
fi

sha256_of() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum <"$1" | cut -d' ' -f1
	else
		shasum -a 256 <"$1" | cut -d' ' -f1
	fi
}

# install_go_tool <package path under module> <module> <version> <h1 sum>
# `go install` alone would trust whatever the proxy and checksum database agree
# on; comparing with the sum in versions.env pins the source to this repository.
install_go_tool() {
	got=$(GOWORK=off go mod download -json "$2@$3" | sed -n 's/^[[:space:]]*"Sum": "\([^"]*\)".*/\1/p')
	if [ -z "$4" ] || [ "$got" != "$4" ]; then
		echo "install-tool.sh: $2@$3 has checksum '$got', want '$4' (tools/ci/versions.env); not installed" >&2
		return 1
	fi
	if [ -n "${TOOL_INSTALL_DIR:-}" ]; then
		GOWORK=off GOBIN="$TOOL_INSTALL_DIR/bin" go install "$2/$1@$3"
	else
		GOWORK=off go install "$2/$1@$3"
	fi
}

# install_cargo_crate <crate> <version> <sha256>
# The crate is checked against versions.env before anything in it is built; its
# own Cargo.lock (--locked) then fixes every dependency by checksum.
install_cargo_crate() {
	(
		tmp=$(mktemp -d) || exit 1
		trap 'rm -rf -- "$tmp"' EXIT
		name="$1-$2"
		curl -fsSL --retry 3 -o "$tmp/$name.crate" "https://static.crates.io/crates/$1/$name.crate" || exit 1
		got=$(sha256_of "$tmp/$name.crate")
		if [ -z "$3" ] || [ "$got" != "$3" ]; then
			echo "install-tool.sh: $name.crate has sha256 '$got', want '$3' (tools/ci/versions.env); not installed" >&2
			exit 1
		fi
		tar -xzf "$tmp/$name.crate" -C "$tmp" || exit 1
		if [ -n "${TOOL_INSTALL_DIR:-}" ]; then
			cargo install --locked --force --root "$TOOL_INSTALL_DIR" --path "$tmp/$name"
		else
			cargo install --locked --force --path "$tmp/$name"
		fi
	)
}

# install_kani_bundle downloads Kani's pinned Linux x86_64 release tarball,
# verifies its SHA-256 against versions.env, and moves it to KANI_BUNDLE_OUT
# (or $TOOL_INSTALL_DIR/kani-$KANI_VERSION-x86_64-unknown-linux-gnu.tar.gz).
install_kani_bundle() {
	os=$(uname -s)
	arch=$(uname -m)
	if [ "$os" != "Linux" ] || [ "$arch" != "x86_64" ]; then
		echo "install-tool.sh: kani-bundle is only pinned for Linux x86_64 (found: $os $arch); not installed" >&2
		return 1
	fi
	dest=${KANI_BUNDLE_OUT:-}
	if [ -z "$dest" ]; then
		if [ -z "${TOOL_INSTALL_DIR:-}" ]; then
			echo "install-tool.sh: kani-bundle requires TOOL_INSTALL_DIR or KANI_BUNDLE_OUT; not installed" >&2
			return 1
		fi
		dest="$TOOL_INSTALL_DIR/kani-$KANI_VERSION-x86_64-unknown-linux-gnu.tar.gz"
	fi
	(
		tmp=$(mktemp -d) || exit 1
		trap 'rm -rf -- "$tmp"' EXIT
		name="kani-$KANI_VERSION-x86_64-unknown-linux-gnu.tar.gz"
		if [ -z "${KANI_BUNDLE_URL_LINUX_X86_64:-}" ]; then
			echo "install-tool.sh: KANI_BUNDLE_URL_LINUX_X86_64 is empty (tools/ci/versions.env); not installed" >&2
			exit 1
		fi
		curl -fsSL --retry 3 -o "$tmp/$name" "$KANI_BUNDLE_URL_LINUX_X86_64" || exit 1
		got=$(sha256_of "$tmp/$name")
		if [ -z "${KANI_BUNDLE_SHA256_LINUX_X86_64:-}" ] || [ "$got" != "$KANI_BUNDLE_SHA256_LINUX_X86_64" ]; then
			echo "install-tool.sh: $name has sha256 '$got', want '${KANI_BUNDLE_SHA256_LINUX_X86_64:-}' (tools/ci/versions.env); not installed" >&2
			exit 1
		fi
		mkdir -p -- "$(dirname -- "$dest")" || exit 1
		mv -f -- "$tmp/$name" "$dest"
	)
}

if [ -n "${TOOL_INSTALL_DIR:-}" ]; then
	mkdir -p -- "$TOOL_INSTALL_DIR/bin" || exit 1
fi

# Independent: a failed install must not hide or skip other requested tools.
failed=0
for tool in "$@"; do
	case "$tool" in
	staticcheck)
		install_go_tool cmd/staticcheck honnef.co/go/tools "$STATICCHECK_VERSION" "$STATICCHECK_SUM" || failed=1
		;;
	govulncheck)
		install_go_tool cmd/govulncheck golang.org/x/vuln "$GOVULNCHECK_VERSION" "$GOVULNCHECK_SUM" || failed=1
		;;
	benchstat)
		install_go_tool cmd/benchstat golang.org/x/perf "$BENCHSTAT_VERSION" "$BENCHSTAT_SUM" || failed=1
		;;
	cargo-deny)
		install_cargo_crate cargo-deny "$CARGO_DENY_VERSION" "$CARGO_DENY_SHA256" || failed=1
		;;
	cargo-fuzz)
		install_cargo_crate cargo-fuzz "$CARGO_FUZZ_VERSION" "$CARGO_FUZZ_SHA256" || failed=1
		;;
	kani-verifier)
		install_cargo_crate kani-verifier "$KANI_VERSION" "$KANI_SHA256" || failed=1
		;;
	kani-bundle)
		install_kani_bundle || failed=1
		;;
	*)
		echo "install-tool.sh: unknown tool '$tool'" >&2
		failed=1
		;;
	esac
done

exit $failed
