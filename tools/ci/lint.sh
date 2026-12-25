#!/bin/sh
# lint.sh — the unified fail-closed lint, supply-chain, and pin-parity pipeline.
# Local runs and GitHub Actions execute this exact script, so passing locally
# means passing in CI.
#
# usage: tools/ci/lint.sh [step ...]     run the named steps (default: all)
#        tools/ci/lint.sh install        install the pinned Go and Cargo tools
#        tools/ci/lint.sh list           print the step names
#
# Every step runs even when an earlier one failed so a broken tool never
# silently skips later security or policy checks. The summary names each step
# as PASS, FAIL or SKIPPED (explicit), and the exit status is non-zero for
# anything other than all PASS.
#
# A tool that is missing, or not the pinned version, is a FAIL with the command
# that fixes it, never a quiet pass. LINT_SKIP skips named steps explicitly and
# still exits non-zero so an incomplete run cannot be mistaken for a clean one.
# CI never sets LINT_SKIP.
#
# Set LINT_INSTALL_DIR to isolate `install` into a directory (e.g.
# $RUNNER_TEMP/lint-tools on self-hosted runners).

set -u

here=$(cd -- "$(dirname -- "$0")" && pwd)
cd -- "${LINT_ROOT:-$here/../..}" || exit 1
# shellcheck source=tools/ci/versions.env
. "$here/versions.env"

export GOWORK=off

STEPS="gofmt go-vet staticcheck govulncheck forbidden-patterns pin-parity cargo-fmt cargo-clippy cargo-deny"

gobin=$(go env GOBIN 2>/dev/null)
[ -n "$gobin" ] || gobin="$(go env GOPATH 2>/dev/null)/bin"
if [ -n "${LINT_INSTALL_DIR:-}" ]; then
	PATH="$LINT_INSTALL_DIR/bin:$PATH:$gobin"
else
	PATH="$PATH:$gobin"
fi
export PATH

# need <tool> <wanted version substring> <version flag>
need() {
	if ! command -v "$1" >/dev/null 2>&1; then
		echo "$1 is not installed; run: tools/ci/lint.sh install" >&2
		return 1
	fi
	have=$("$1" "$3" 2>&1 | head -3 | tr '\n' ' ')
	case $have in
	*"$2"*) return 0 ;;
	esac
	echo "$1 is not the pinned $2 (found: $have); run: tools/ci/lint.sh install" >&2
	return 1
}

step_gofmt() {
	# Check tracked and untracked non-ignored .go files, skipping testdata/
	# fixtures (which intentionally include malformed or unformatted Go files).
	list=$(mktemp) || {
		echo "gofmt: cannot create a temp file; the step did not run" >&2
		return 1
	}
	log=$(mktemp) || {
		rm -f -- "$list"
		echo "gofmt: cannot create a temp file; the step did not run" >&2
		return 1
	}
	if ! git ls-files -z --cached --others --exclude-standard -- '*.go' >"$list"; then
		rm -f -- "$list" "$log"
		echo "git ls-files failed; gofmt did not run" >&2
		return 1
	fi
	if [ ! -s "$list" ]; then
		rm -f -- "$list" "$log"
		return 0
	fi
	xargs -0 -n 1 sh -c '
		log=$1
		path=$2
		case "$path" in
		testdata/*|*/testdata/*) exit 0 ;;
		esac
		err=$(mktemp) || {
			echo "gofmt: cannot create a temp file; the step did not run" >>"$log"
			exit 1
		}
		# "--" so a tracked file named -ok.go is a path, not a flag.
		out=$(gofmt -l -- "$path" 2>"$err")
		status=$?
		if [ -s "$err" ] || [ "$status" -ne 0 ]; then
			echo "gofmt: $path" >>"$log"
			cat -- "$err" >>"$log"
			rm -f -- "$err"
			exit 1
		fi
		rm -f -- "$err"
		if [ -n "$out" ]; then
			printf "%s\n" "$path" >>"$log"
			exit 1
		fi
	' _ "$log" <"$list"
	xstatus=$?
	rm -f -- "$list"
	if [ -s "$log" ]; then
		echo "gofmt needed for:"
		cat -- "$log"
		rm -f -- "$log"
		return 1
	fi
	rm -f -- "$log"
	if [ "$xstatus" -ne 0 ]; then
		echo "gofmt did not run (xargs exit $xstatus)" >&2
		return 1
	fi
}

step_go_vet() { GOWORK=off go vet ./...; }

step_staticcheck() {
	need staticcheck "(${STATICCHECK_VERSION#v})" -version || return 1
	staticcheck -version
	GOWORK=off staticcheck ./...
}

step_govulncheck() {
	need govulncheck "govulncheck@$GOVULNCHECK_VERSION" -version || return 1
	GOWORK=off govulncheck ./...
}

step_forbidden_patterns() {
	fail=0
	# check_regex <ere> <message>: matches an extended regex across tracked Go
	# and Rust sources outside testdata/.
	check_regex() {
		rc=0
		hits=$(git grep -nE -e "$1" -- '*.go' '*.rs' ':!testdata/**' ':!**/testdata/**') || rc=$?
		if [ "$rc" -gt 1 ]; then
			echo "::error::the forbidden-pattern audit could not search for '$1' (git grep exit $rc); it did not run"
			fail=1
			return
		fi
		if [ -n "$hits" ]; then
			echo "::error::$2"
			echo "$hits"
			fail=1
		fi
	}
	# check <fixed-string> <message> [code-only]
	check() {
		rc=0
		hits=$(git grep -nF -e "$1" -- '*.go' '*.rs' ':!testdata/**' ':!**/testdata/**') || rc=$?
		if [ "$rc" -gt 1 ]; then
			echo "::error::the forbidden-pattern audit could not search for '$1' (git grep exit $rc); it did not run"
			fail=1
			return
		fi
		if [ -n "$hits" ] && [ "${3:-}" = code-only ]; then
			hits=$(printf '%s\n' "$hits" | grep -vE '^[^:]+:[0-9]+:[[:space:]]*//')
		fi
		if [ -n "$hits" ]; then
			echo "::error::$2"
			echo "$hits"
			fail=1
		fi
	}
	# Match actual //go:linkname directives without false-positiving on GoSree's
	# own unsafeban analyzer string literals and prose comments.
	check_regex '^[[:space:]]*//go:linkname' 'linkname directive forbidden'
	check 'asmcgocall' 'asmcgocall forbidden' code-only
	check 'cgocheck=0' 'GODEBUG cgocheck=0 forbidden'
	check 'invalidptr=0' 'GODEBUG invalidptr=0 forbidden'
	check '//nolint' '//nolint is not honored by staticcheck; use //lint:ignore <CHECK> <reason>'
	return $fail
}

# Verify go.mod, all three workflows and the build docs name the exact GUSSET_PIN declared in
# tools/ci/versions.env.
step_pin_parity() {
	if ! printf '%s\n' "${GUSSET_PIN:-}" | grep -Eq '^[0-9a-f]{40}$'; then
		echo "::error::pin-parity: GUSSET_PIN in tools/ci/versions.env is '${GUSSET_PIN:-}', want 40-hex commit SHA"
		return 1
	fi
	want_short12=$(printf '%s' "$GUSSET_PIN" | cut -c1-12)
	echo "  tools/ci/versions.env GUSSET_PIN: $GUSSET_PIN"
	fail=0

	if [ ! -f go.mod ]; then
		echo "::error::pin-parity: go.mod is missing"
		return 1
	fi
	gomod_vers=$(awk '$1 == "github.com/bharathvbcr/gusset" { print $2 }' go.mod)
	gomod_n=$(printf '%s' "$gomod_vers" | grep -c '')
	if [ "$gomod_n" -ne 1 ]; then
		echo "::error::pin-parity: go.mod: found $gomod_n gusset require lines, want 1"
		fail=1
	else
		gomod_short="${gomod_vers##*-}"
		if ! printf '%s\n' "$gomod_short" | grep -Eq '^[0-9a-f]{12}$'; then
			echo "::error::pin-parity: go.mod gusset version '$gomod_vers' is not a pseudo-version"
			fail=1
		elif [ "$gomod_short" != "$want_short12" ]; then
			echo "::error::pin-parity: go.mod pins gusset $gomod_short ($gomod_vers), want $want_short12 ($GUSSET_PIN)"
			fail=1
		else
			echo "  go.mod: $gomod_vers (matches $want_short12)"
		fi
	fi

	for wf in .github/workflows/ci.yml .github/workflows/leading-edge.yml .github/workflows/nightly-fuzz.yml; do
		if [ ! -f "$wf" ]; then
			echo "::error::pin-parity: $wf is missing"
			fail=1
			continue
		fi
		if ! awk -v want="$GUSSET_PIN" -v wf="$wf" '
			BEGIN {
				env_pin = ""
				env_pin_count = 0
				in_gusset = 0
				checkouts = 0
				err = 0
			}
			/^[[:space:]]*GUSSET_PIN:[[:space:]]*/ {
				val = $0
				sub(/^[[:space:]]*GUSSET_PIN:[[:space:]]*/, "", val)
				sub(/[[:space:]]*(#.*)?$/, "", val)
				gsub(/^["'\'']|["'\'']$/, "", val)
				env_pin = val
				env_pin_count++
				if (val != want) {
					printf "::error::pin-parity: %s:%d GUSSET_PIN is %s, want %s\n", wf, NR, val, want
					err = 1
				}
			}
			/^[[:space:]]*repository:[[:space:]]*bharathvbcr\/gusset([[:space:]]|$|#)/ {
				in_gusset = 1
				checkouts++
				next
			}
			in_gusset && /^[[:space:]]*ref:[[:space:]]*/ {
				val = $0
				sub(/^[[:space:]]*ref:[[:space:]]*/, "", val)
				sub(/[[:space:]]*(#.*)?$/, "", val)
				gsub(/^["'\'']|["'\'']$/, "", val)
				if (val == "${{ env.GUSSET_PIN }}") {
					if (env_pin_count == 0) {
						printf "::error::pin-parity: %s:%d references env.GUSSET_PIN but GUSSET_PIN is not defined\n", wf, NR
						err = 1
					} else if (env_pin != want) {
						printf "::error::pin-parity: %s:%d env.GUSSET_PIN is %s, want %s\n", wf, NR, env_pin, want
						err = 1
					}
				} else if (val != want) {
					printf "::error::pin-parity: %s:%d gusset checkout ref is %s, want %s\n", wf, NR, val, want
					err = 1
				}
				in_gusset = 0
				next
			}
			in_gusset && /^[[:space:]]*-[[:space:]]/ {
				printf "::error::pin-parity: %s:%d gusset checkout missing ref:\n", wf, NR
				err = 1
				in_gusset = 0
			}
			END {
				if (in_gusset) {
					printf "::error::pin-parity: %s: gusset checkout missing ref:\n", wf
					err = 1
				}
				if (checkouts == 0) {
					printf "::error::pin-parity: %s: found 0 bharathvbcr/gusset checkouts\n", wf
					err = 1
				}
				if (err == 0) {
					printf "  %s: %d checkout(s) match %s\n", wf, checkouts, want
				}
				exit err
			}
		' "$wf"; then
			fail=1
		fi
	done

	# The build docs name the commit to check the sibling out at.
	want_short7=$(printf '%s' "$GUSSET_PIN" | cut -c1-7)
	for doc in README.md docs/ERROR_DISCIPLINE.md docs/TOOLING_AND_ERASURE.md; do
		if grep -qF "\`$want_short7\`" "$doc"; then
			echo "  $doc: names $want_short7"
		else
			echo "::error::pin-parity: $doc does not name the pinned gusset commit \`$want_short7\`"
			fail=1
		fi
	done

	return $fail
}

step_cargo_fmt() { cargo fmt --manifest-path rust/Cargo.toml --all -- --check; }

# --all-targets: without it clippy skips test targets, and the R3
# disallowed-method rules go unenforced in test code.
step_cargo_clippy() { cargo clippy --manifest-path rust/Cargo.toml --locked --workspace --all-targets -- -D warnings; }

# rust/fuzz/ is its own isolated workspace, so checking rust/Cargo.toml never
# sees its dependencies. Both workspaces always run so a failure in the first
# never hides the second's verdict.
step_cargo_deny() {
	need cargo-deny "cargo-deny $CARGO_DENY_VERSION" --version || return 1
	deny_rc=0
	cargo deny --config deny.toml --manifest-path rust/Cargo.toml check || deny_rc=1
	cargo deny --config deny.toml --manifest-path rust/fuzz/Cargo.toml check || deny_rc=1
	return $deny_rc
}

# install_go_tool <package path under module> <module> <version> <h1 sum>
# `go install` alone would trust whatever the proxy and checksum database agree
# on; comparing with the sum in versions.env pins the source to this repository.
install_go_tool() {
	got=$(GOWORK=off go mod download -json "$2@$3" | sed -n 's/^[[:space:]]*"Sum": "\([^"]*\)".*/\1/p')
	if [ -z "$4" ] || [ "$got" != "$4" ]; then
		echo "lint.sh: $2@$3 has checksum '$got', want '$4' (tools/ci/versions.env); not installed" >&2
		return 1
	fi
	if [ -n "${LINT_INSTALL_DIR:-}" ]; then
		GOWORK=off GOBIN="$LINT_INSTALL_DIR/bin" go install "$2/$1@$3"
	else
		GOWORK=off go install "$2/$1@$3"
	fi
}

sha256_of() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum <"$1" | cut -d' ' -f1
	else
		shasum -a 256 <"$1" | cut -d' ' -f1
	fi
}

# The crate is checked against versions.env before anything in it is built; its
# own Cargo.lock (--locked) then fixes every dependency by checksum.
install_cargo_deny() {
	(
		tmp=$(mktemp -d) || exit 1
		trap 'rm -rf -- "$tmp"' EXIT
		name="cargo-deny-$CARGO_DENY_VERSION"
		curl -fsSL --retry 3 -o "$tmp/$name.crate" "https://static.crates.io/crates/cargo-deny/$name.crate" || exit 1
		got=$(sha256_of "$tmp/$name.crate")
		if [ -z "$CARGO_DENY_SHA256" ] || [ "$got" != "$CARGO_DENY_SHA256" ]; then
			echo "lint.sh: $name.crate has sha256 '$got', want '$CARGO_DENY_SHA256' (tools/ci/versions.env); not installed" >&2
			exit 1
		fi
		tar -xzf "$tmp/$name.crate" -C "$tmp" || exit 1
		if [ -n "${LINT_INSTALL_DIR:-}" ]; then
			cargo install --locked --force --root "$LINT_INSTALL_DIR" --path "$tmp/$name"
		else
			cargo install --locked --force --path "$tmp/$name"
		fi
	)
}

install_tools() {
	if [ -n "${LINT_INSTALL_DIR:-}" ]; then
		mkdir -p -- "$LINT_INSTALL_DIR/bin" || return 1
	fi
	# Independent: a failed Go install must not leave cargo-deny uninstalled.
	failed=0
	install_go_tool cmd/staticcheck honnef.co/go/tools "$STATICCHECK_VERSION" "$STATICCHECK_SUM" || failed=1
	install_go_tool cmd/govulncheck golang.org/x/vuln "$GOVULNCHECK_VERSION" "$GOVULNCHECK_SUM" || failed=1
	install_cargo_deny || failed=1
	return $failed
}

run_step() {
	fn="step_$(printf '%s' "$1" | tr '-' '_')"
	case " $STEPS " in
	*" $1 "*) ;;
	*)
		echo "lint.sh: unknown step '$1' (steps: $STEPS)" >&2
		return 2
		;;
	esac
	$fn
}

case ${1:-} in
install)
	install_tools
	exit $?
	;;
list)
	echo "$STEPS"
	exit 0
	;;
esac

[ $# -gt 0 ] || set -- $STEPS

echo "toolchain: $(go version)"

summary=""
status=0
for s in "$@"; do
	case " ${LINT_SKIP:-} " in
	*" $s "*)
		echo "== $s: SKIPPED (explicit, LINT_SKIP)"
		summary="$summary$s SKIPPED (explicit)\n"
		status=1
		continue
		;;
	esac
	echo "== $s"
	if run_step "$s"; then
		summary="$summary$s PASS\n"
	else
		summary="$summary$s FAIL\n"
		status=1
	fi
done

printf '\nlint summary\n'
printf '%b' "$summary"
if [ $status -ne 0 ]; then
	echo "lint: NOT clean; at least one step failed or was skipped" >&2
else
	echo "lint: every step passed"
fi
exit $status
