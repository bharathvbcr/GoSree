#!/bin/sh
# lint.sh — the unified fail-closed lint and supply-chain pipeline for GoSree.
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
# that fixes it, never a quiet pass. The only way to skip a step is to say so:
#
#     LINT_SKIP="govulncheck cargo-deny" tools/ci/lint.sh
#
# which is reported as SKIPPED (explicit) and still exits non-zero, so an
# incomplete run cannot be mistaken for a clean one. CI never sets LINT_SKIP.

set -u

here=$(cd "$(dirname "$0")" && pwd)
cd "${LINT_ROOT:-$here/../..}" || exit 1
# shellcheck source=tools/ci/versions.env
. "$here/versions.env"

export GOWORK=off

STEPS="gofmt go-vet staticcheck govulncheck forbidden-patterns cargo-fmt cargo-clippy cargo-deny"

gobin=$(go env GOBIN 2>/dev/null)
[ -n "$gobin" ] || gobin="$(go env GOPATH 2>/dev/null)/bin"
PATH="$PATH:$gobin"

# need <tool> <wanted version substring> <install command> <version flag>
need() {
	if ! command -v "$1" >/dev/null 2>&1; then
		echo "$1 is not installed; run: $3 (or tools/ci/lint.sh install)" >&2
		return 1
	fi
	have=$("$1" "$4" 2>&1 | head -3 | tr '\n' ' ')
	case $have in
	*"$2"*) return 0 ;;
	esac
	echo "$1 is not the pinned $2 (found: $have); run: $3 (or tools/ci/lint.sh install)" >&2
	return 1
}

step_gofmt() {
	list=$(mktemp) || {
		echo "gofmt: cannot create a temp file; the step did not run" >&2
		return 1
	}
	log=$(mktemp) || {
		rm -f "$list"
		echo "gofmt: cannot create a temp file; the step did not run" >&2
		return 1
	}
	if ! git ls-files -z --cached --others --exclude-standard -- '*.go' >"$list"; then
		rm -f "$list" "$log"
		echo "git ls-files failed; gofmt did not run" >&2
		return 1
	fi
	if [ ! -s "$list" ]; then
		rm -f "$list" "$log"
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
			cat "$err" >>"$log"
			rm -f "$err"
			exit 1
		fi
		rm -f "$err"
		if [ -n "$out" ]; then
			printf "%s\n" "$path" >>"$log"
			exit 1
		fi
	' _ "$log" <"$list"
	xstatus=$?
	rm -f "$list"
	if [ -s "$log" ]; then
		echo "gofmt needed for:"
		cat "$log"
		rm -f "$log"
		return 1
	fi
	rm -f "$log"
	if [ "$xstatus" -ne 0 ]; then
		echo "gofmt did not run (xargs exit $xstatus)" >&2
		return 1
	fi
}

step_go_vet() { go vet ./...; }

step_staticcheck() {
	need staticcheck "(${STATICCHECK_VERSION#v})" "go install honnef.co/go/tools/cmd/staticcheck@$STATICCHECK_VERSION" -version || return 1
	staticcheck -version
	staticcheck ./...
}

step_govulncheck() {
	need govulncheck "govulncheck@$GOVULNCHECK_VERSION" "go install golang.org/x/vuln/cmd/govulncheck@$GOVULNCHECK_VERSION" -version || return 1
	govulncheck ./...
}

# Forbidden-pattern audit across tracked Go and Rust sources (excluding analyzer
# testdata fixtures that intentionally embed negative test cases).
step_forbidden_patterns() {
	fail=0
	check_fixed() {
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
	# Match actual //go:linkname directives without false-positiving on GoSree's
	# own unsafeban analyzer string literals and prose comments.
	check_regex '^[[:space:]]*//go:linkname' 'linkname forbidden (R13)'
	check_fixed 'asmcgocall' 'asmcgocall forbidden (R13)' code-only
	check_fixed 'cgocheck=0' 'GODEBUG cgocheck=0 forbidden'
	check_fixed 'invalidptr=0' 'GODEBUG invalidptr=0 forbidden'
	# //nolint is golangci-lint syntax; staticcheck ignores it, so the
	# suppression silently does nothing. Use `//lint:ignore <CHECK> <reason>`.
	check_fixed '//nolint' '//nolint is not honored by staticcheck; use //lint:ignore <CHECK> <reason>'
	return $fail
}

step_cargo_fmt() { cargo fmt --manifest-path rust/Cargo.toml --all -- --check; }

# --all-targets: without it clippy skips test targets, and the R3
# disallowed-method rules go unenforced in test code.
step_cargo_clippy() { cargo clippy --manifest-path rust/Cargo.toml --locked --workspace --all-targets -- -D warnings; }

step_cargo_deny() {
	need cargo-deny "cargo-deny $CARGO_DENY_VERSION" "cargo install cargo-deny --locked --version $CARGO_DENY_VERSION" --version || return 1
	cargo deny --manifest-path rust/Cargo.toml check
}

install_tools() {
	# Independent: a failed staticcheck install must not leave cargo-deny
	# uninstalled, or its step would fail for a reason that is not its own.
	# Build Go tools with the active module's Go toolchain so staticcheck and
	# govulncheck match its Go version and export data format.
	go_tc=$(go env GOVERSION 2>/dev/null || true)
	failed=0
	GOTOOLCHAIN="${go_tc:-auto}" go install "honnef.co/go/tools/cmd/staticcheck@$STATICCHECK_VERSION" || failed=1
	GOTOOLCHAIN="${go_tc:-auto}" go install "golang.org/x/vuln/cmd/govulncheck@$GOVULNCHECK_VERSION" || failed=1
	cargo install cargo-deny --locked --version "$CARGO_DENY_VERSION" || failed=1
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
