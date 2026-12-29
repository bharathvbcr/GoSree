# GoSree Tooling, Erasure & Verification Guide

[← README](../README.md) | [Architecture](ARCHITECTURE.md) | [Rules](RULES.md) | [Directives](DIRECTIVES.md) | [Borrow & NLL](BORROW_CHECKING_AND_NLL.md) | [Concurrency](CONCURRENCY_MODEL.md) | [Error Discipline](ERROR_DISCIPLINE.md) | [Tooling](TOOLING_AND_ERASURE.md)

---

**GoSree** (`gosree`) ships with a static analysis driver (`cmd/gosree`), a `go build` gate (`cmd/gosree-gate`), an AST erasure tool (`cmd/gosree-erase`), a corpus evaluation tool (`cmd/gosree-corpus`), and a 4-tier E2E acceptance test suite.

---

## 1. CLI Analysis Tool (`cmd/gosree`)

[`cmd/gosree`](../cmd/gosree/main.go) is a composite analyzer combining `golang.org/x/tools/go/analysis/unitchecker` (for `go vet -vettool`) with a standalone driver built on `golang.org/x/tools/go/analysis/checker` and `internal/goload` ([`driver.go`](../cmd/gosree/driver.go)), with a command-line preflight ([`preflight.go`](../cmd/gosree/preflight.go)) in front of both. It registers seven analyzers, in this order (`Analyzers()` in [`internal/pipeline`](../internal/pipeline/pipeline.go), which `gosree-gate` uses too):
- [`internal/annot`](../internal/annot/annot.go): directive parsing & index construction, and `SAFE007` for malformed directives (`safeannot`)
- [`passes/unsafeban`](../passes/unsafeban/unsafeban.go): `SAFE001` unsafe operations ban (`safeunsafe`)
- [`passes/ownership`](../passes/ownership/ownership.go): `SAFE002`-`SAFE006`, `SAFE008`-`SAFE011` and `CAP003` capability and concurrency checks (`safeownership`)
- [`passes/borrow`](../passes/borrow/borrow.go): `BORROW001`-`BORROW004` second-class borrow & NLL checks (`borrow`)
- [`passes/errcheck`](../passes/errcheck/errcheck.go): `ERR001`-`ERR005` error-discipline checks (`safeerr`), solved by the Rust engine described in 1.5
- [`passes/syncproto`](../passes/syncproto/syncproto.go): `SYNC001`-`SYNC004` sync-primitive protocol checks (`syncproto`)
- [`internal/annot/stale`](../internal/annot/stale/stale.go): `SAFE007` for escape hatches that mute nothing (`safestale`); it requires the six passes above

`cmd/gosree-gate` (1.6) runs this driver once per compiled package from inside `go build`.

```mermaid
flowchart TD
    Build["go build -o build/gosree ./cmd/gosree"] --> Bin["build/gosree"]

    Bin --> Vet["go vet -vettool=build/gosree ./..."]
    Bin --> Direct["./build/gosree ./..."]

    Vet --> CI["CI/CD Pipeline Integration"]
    Direct --> IDE["IDE / Pre-commit Hooks"]
```

### 1.1 Installation & Building
```bash
# Build the binary
go build -o build/gosree ./cmd/gosree
```
This is a local build from a checkout. A cgo build needs the Rust archive and the `../gusset` sibling checkout described in 1.5; `CGO_ENABLED=0 go build -o build/gosree ./cmd/gosree` needs neither.

Without a checkout, install the pure-Go build. It uses the reference oracle (1.5), so its findings are the same and only speed and heap use differ:
```bash
CGO_ENABLED=0 go install github.com/bharathvbcr/gosree/cmd/gosree@latest
```
`go install` cannot build the Rust archive. With cgo on, the same command fails at link time with `ld: library 'gusset' not found`, so a checkout build is the only route to the Rust solver.

### 1.2 Usage with `go vet`
```bash
go vet -vettool=$(pwd)/build/gosree ./...
```
This works for the pass/fail result: `go vet` exits 0 when nothing is reported and 1 for findings and for a package that fails to type-check alike.

### 1.3 Standalone Usage
```bash
./build/gosree ./...
```
The standalone binary has the exit-code contract of 1.3.1 and the flag preflight of 1.3.2. Use it as the gate.

### 1.3.1 Exit Codes
Defined in the `Exit*` constants (`ExitClean`, `ExitFailed`, `ExitUsage`, `ExitFindings`) of [`internal/pipeline/pipeline.go`](../internal/pipeline/pipeline.go). Each code below was produced by a real run on a scratch module:

| Code | Meaning | Produced by |
|---|---|---|
| 0 | every package loaded, type-checked and analysed, nothing reported | `gosree ./clean` |
| 1 | a package failed to load or type-check, or an analyzer failed: no verdict. This outranks 3; findings from packages that did load are still printed | `gosree ./bad` (a package with `return "x"` in an `int` function); `gosree ./find ./bad` also exits 1 and prints the findings of `./find` |
| 2 | a flag `gosree` refuses or cannot parse (usage) | `gosree -fix ./find`; `gosree -diff ./clean`; `gosree -tags 'foo bar' ./tagged`; `gosree -nosuchflag ./clean` |
| 3 | every package analysed and at least one finding reported | `gosree ./find` (a function returning the address of a local, `BORROW004`) |

Under `go vet -vettool`, the status is `go vet`'s own: non-zero for findings and for failures alike (see the package comment of `cmd/gosree/main.go`), so the 1/3 distinction exists only in standalone mode. Observed: `go vet -vettool=gosree ./clean` exits 0, `./find` exits 1, `./bad` exits 1.

### 1.3.2 Flag Preflight
`gosree` reads its command line before the driver does (`parseCommandLine` in `cmd/gosree/preflight.go`, tests in `preflight_test.go`):
- **`-fix` and `-diff` are refused with exit 2**: `gosree` offers no suggested fixes, and the stock driver given `-fix` (or `-fix -diff`) exits 0 and prints nothing, so a gate would pass code with findings. A bare `-diff` is refused too. `-fix=false` is accepted.
- **`-tags a,b`** must be comma-separated (a space-separated list is refused with exit 2). The standalone driver passes the validated tags explicitly through `packages.Config.BuildFlags` via `goload.Load` (`cmd/gosree/driver.go`), without mutating `GOFLAGS`. Observed: a file guarded by `//go:build foo` is analysed with `gosree -tags foo ./tagged` (exit 3) and skipped without it (exit 0). With `go vet -vettool`, pass `-tags` to `go vet` itself.
- **`-test=false`** prints a stderr warning that test files are not analysed:
  `gosree: WARNING: -test=false: test files are not analysed, so findings in them are not reported`
- **`-NAME=false`, or `-NAME` for one pass** (which then runs only the named passes), prints a stderr warning listing the passes switched off, and that exit 0 no longer means those rules were checked. For example `-borrow=false` prints `gosree: WARNING: analysis passes are switched off by the command line: -borrow (the borrow rules). Exit status 0 then does not mean those rules were checked`, and `gosree -borrow=false ./find` exits 0 although `./find` has a `BORROW004` finding.
- **`-json`**: the standalone driver (`runStandalone` in `cmd/gosree/driver.go`) formats the analysis graph as JSON, deduplicates in-package test findings (`dedupJSON`), writes the JSON to stdout, and derives the exit code in-process via `jsonExit` (`cmd/gosree/main.go`): a non-empty findings list gives 3, an `{"error": ...}` entry or load error gives 1 (failure outranks findings), unreadable output gives 1. Observed: `-json ./clean` exits 0, `-json ./find` exits 3, `-json ./bad` exits 1, `-json ./find ./bad` exits 1. The unreadable-output case is covered by `TestJSONExit` rather than a command-line run.
- `-V=full`, `-flags` and `-help` (or `-h`) pass straight through to the driver, which prints and exits 0 without analysing anything. A bare `-V` or `-V=false` is passed through too, and the driver rejects it with exit 1 (`use -V=full`).
- **`-flags=false`, `-help=false` and `-h=false` do not stop the analysis.** The driver would treat `-help=false` as a request for usage and exit 0 without analysing, so `gosree` drops `-help=false` and `-h=false`. It passes `-flags=false` to the driver, which ignores it. The driver reads `-flags` only after parsing the whole command line, so its last value decides. `-flags -flags=false -fix` is therefore refused (exit 2), as `-fix` alone is, and `-flags -flags=false -json` exits 3 on findings. Either way the rest of the command line is checked as usual. Observed on this repository's `./cmd/gosree-erase`, which has findings: with `-h=false` or `-flags=false` it exits 3, the same as with neither flag, and `-h=false` prints the same 67 lines.
- **A wildcard pattern that matches no package** gets a stderr warning; the exit status stays the driver's (`unmatchedWildcards` in `cmd/gosree/unmatched.go`, one `go list -e` call for all patterns, bounded at 30 s, run after `-tags` is applied so build tags count). Observed: in a module whose `./e` holds no Go files, `gosree ./... ./e/...` exits 0 and prints `gosree: WARNING: ./e/... matched no packages, so nothing was checked for it`.
- Under `go vet -vettool`, `gosree` is in unit-checker mode only when its sole positional argument is a `.cfg` that is a regular file; a directory named `x.cfg` is analysed as a package pattern.

### 1.4 CI/CD Integration (GitHub Actions Example)
Gate on the standalone binary to get the exit-code contract. `go vet -vettool` also works but reports only pass/fail. For the native solver build the Rust library first (1.5); otherwise the pure-Go oracle runs.

This YAML is an example. It was not executed on GitHub Actions; each `run` command was executed locally (the `cargo` step is subject to the note in 1.5), and whether a workflow can check out the `gusset` repository (access, name) is for you to confirm.

```yaml
name: gosree static analysis
on: [push, pull_request]

jobs:
  verify:
    runs-on: ubuntu-latest
    steps:
      # rust/gusset-engine depends on ../../../gusset/crates/gusset by path, so the
      # two repositories are checked out side by side. Check out the gusset commit
      # that go.mod pins (see 1.5).
      - uses: actions/checkout@v4
        with:
          path: gosree
      - uses: actions/checkout@v4
        with:
          repository: bharathvbcr/gusset
          path: gusset
      - uses: actions/setup-go@v5
        with:
          go-version: '1.27'
      # Without the Rust archive a cgo build fails at link time (library 'gusset' not found);
      # drop this step and build with CGO_ENABLED=0 to use the pure-Go oracle instead.
      - name: Build Rust engine
        working-directory: gosree
        run: bash scripts/build-gusset.sh
      - name: Build gosree
        working-directory: gosree
        run: go build -o build/gosree ./cmd/gosree
      - name: Gate
        working-directory: gosree
        run: |
          ./build/gosree ./...
          # 0 clean, 1 no verdict (load/type/analyzer failure), 2 bad flags, 3 findings
```

Rules for a trustworthy gate, all derived from the behaviour above:
- Treat every non-zero status as a failed job; 1 means the code was not fully analysed, not that it is clean.
- Do not pass `-fix`/`-diff` (refused), and avoid `-test=false` and `-NAME=false`: each only prints a warning, and the job still exits 0 for a narrower check than you intended.
- With `-json`, read the exit status of `gosree`, not of the pipeline's last stage, or the findings status is lost.
- Build tags go through `gosree -tags a,b` (comma-separated), not a space-separated list.
- To make the compile itself the gate, so that `go build` fails on a finding, use `cmd/gosree-gate` (1.6).

### 1.5 Build Prerequisites (Rust Engine and the Pure-Go Fallback)
The `safeerr` pass solves its dataflow in an in-process Rust engine hosted through [gusset](https://github.com/bharathvbcr/gusset). To link it you need:
- a **sibling `../gusset` checkout, at the commit `go.mod` pins**: `rust/gusset-engine` has a Cargo path dependency on `../../../gusset/crates/gusset`. The Go half of gusset comes from the module version in `go.mod` (`v0.0.4-0.20261227154525-0e28a863bee0`, commit `0e28a86`), not from the sibling. So the sibling's commit must match it, or the Rust and Go halves can disagree. CI checks the match, but nothing checks it locally. To build against uncommitted Go changes in the sibling, add a temporary `go mod edit -replace github.com/bharathvbcr/gusset=../gusset` and do not commit it. A `replace` in `go.mod` breaks `go install`, and a root `go.work` breaks `cmd/gosree-corpus` on its nested test modules (`.gitignore` excludes it);
- the Rust library built and staged first: `bash scripts/build-gusset.sh`. This runs `cargo build --manifest-path rust/Cargo.toml --locked --release` to produce `rust/target/release/libgusset.a` (the `gusset-engine` staticlib is named `gusset`) and then runs `bash scripts/stage-gusset.sh` to strip LTO bitcode sections and write `rust/target/gusset/libgusset.a`, which the cgo directive finds with `-L${SRCDIR}/../../rust/target/gusset` (`internal/gusseterr/engine_unix.go`). The script runs `tools/gussetseal` from the gusset module `go.mod` pins, which needs an `objcopy`: `$OBJCOPY`, `llvm-objcopy`, rustup's `llvm-tools` component or, on Linux, the system's. Its generator deletes the previously staged archive first, so a stage that fails after that leaves nothing to link, and it writes the new archive's SHA-256 to the git-ignored `internal/gusseterr/zz_archive_hash.go`, because Go does not notice when a `-lgusset` archive changes. Callers with a prebuilt release archive can run `bash scripts/stage-gusset.sh` on its own; `go generate ./internal/gusseterr` does the same. Gusset's own `-lgusset` link line (`internal/ffi/ffi.go` in the gusset module) then resolves to this staged archive. That file also adds two search paths inside the module cache, which has no `target/` directory, so every cgo link prints `ld: warning: search path '.../target/release' not found` and the same for `target/debug`. Both warnings are harmless. `rust/target/` is gitignored;
- cgo enabled (`CGO_ENABLED=1`), on Linux or macOS (`(linux || darwin) && cgo`).

```bash
bash scripts/build-gusset.sh
go build -o build/gosree ./cmd/gosree
```

Observed failures when a prerequisite is missing, in a scratch copy of the checkout:
- no `../gusset`: `cargo build --release` stops with ``failed to read `.../gusset/crates/gusset/Cargo.toml` `` (`No such file or directory`). `go build` itself no longer needs the sibling, so with an archive already staged the cgo build still links.
- cgo build, no `rust/target/gusset/libgusset.a`: the link fails with `ld: library 'gusset' not found`.

On `!(linux || darwin) || !cgo` — including Windows, FreeBSD, OpenBSD, NetBSD, illumos, Solaris, AIX (even with `CGO_ENABLED=1`), `CGO_ENABLED=0`, and Go 1.28 `CGO_ENABLED=bindings` (where `GOEXPERIMENT=cgobindings` sets the `cgo` build tag to false) — the build selects `internal/gusseterr/engine_other.go` instead (`//go:build !(linux || darwin) || !cgo`): `NativeActive()` is false and `SolveFrame` runs the pure-Go reference oracle, documented in that file as bit-exact. No Rust toolchain or `../gusset` checkout is needed for that path: `CGO_ENABLED=0 go build ./cmd/gosree` (or `GOOS=freebsd GOARCH=amd64 CGO_ENABLED=1 go build ./cmd/gosree`) exits 0 without linking `-lgusset`. The error-discipline summary reports which engine ran (`UsedRustGusset` in the `Summary` of `passes/errcheck`), and `TestDifferentialParityRandomizedCFGs` in `internal/gusseterr/parity_test.go` compares the native engine with the oracle on randomized control-flow graphs when the native engine is active. The same diagnostics come out of the native build and the `CGO_ENABLED=0` build for every example in [Borrow & NLL](BORROW_CHECKING_AND_NLL.md).

### 1.6 Build Gate (`cmd/gosree-gate`)
[`cmd/gosree-gate`](../cmd/gosree-gate/main.go) makes `go build` itself fail on a GoSree finding. It is a `-toolexec` wrapper: the `go` command runs every toolchain step through it, and it runs GoSree via `go/analysis/unitchecker` on each package before the compiler writes that package's object file.

```bash
go build -o build/gosree ./cmd/gosree
go build -o build/gosree-gate ./cmd/gosree-gate
go build -toolexec=$(pwd)/build/gosree-gate ./...
```
`-toolexec` needs a program the `go` command can run: an absolute path, or a name on `PATH`. `go test`, `go run` and `go install` take the same flag; under `go test` each package's test files are compiled, and so analysed, too. `-a` is no longer required after a plain `go build`.

What the gate does with each step (`main` in `cmd/gosree-gate/main.go`):
1. Every tool other than `compile` and `cgo` (`asm`, `link`, `buildid`, ...) and its version queries run unchanged. `cgo` runs unchanged too, and the gate records what it generates for the standard library (step 4); if it cannot, the step fails.
2. For `compile -V` / `compile -V=full`, the gate salts the compiler version line with a deterministic gate fingerprint hashing the `gosree-gate` binary, the resolved `gosree` binary (or `"in-process"`), and the active policy configuration. On release toolchains the salt is appended (`gosree-gate=<fingerprint>`); on `devel` toolchains it is folded into the trailing `buildID=` content ID. Because `cmd/go` derives `GOCACHE` `ActionID` keys from `compile -V=full`, gated builds never reuse packages compiled without the gate, unchanged gated builds hit `GOCACHE` incrementally, and rebuilding `gosree` or changing the policy invalidates stale gated cache entries automatically. From Go 1.28 the `go` command also caches the files `cgo` generates, under a key derived from `cgo -V=full`, and then does not run `cgo` again. The gate salts that line with a hash of the `gosree-gate` binary and a random ID kept in its cache directory next to the records of step 4, so it is not given cgo files of a build without the gate, of another gate, or from before that directory was changed or lost (`TestGoBuildGateCgoAfterOtherBuilds`). One case is left: a gated build whose `-overlay` replaces a cgo file of the standard library by an identical copy leaves files without a record, since that copy is not under `GOROOT`. The gate analyzes them as user code and stops the next build that is given them; `go build -a` repairs that. `cmd/go` puts the key of a cgo package into its build ID, so with Go 1.28 a gated command whose own package uses cgo is byte-identical on two machines only with `-ldflags=-buildid=`.
3. A `compile` step with no source files runs unchanged. The compiler reads every argument after its flags as Go source, so a step with one that is not named `*.go` is refused with exit 3 instead of being compiled unanalysed (`TestGatePositionalWithoutGoSuffixHalt`). A `go build -overlay` file must therefore keep a `.go` name.
4. A standard-library package is compiled without analysis. It counts as standard library only when `-std` is on its command line **and** every source file lies under `GOROOT` with symlinks resolved; or, for a cgo package of the standard library, its import path (`-p`) resolves to a directory under `$GOROOT/src`, every regular `.go` file originates in `GOROOT`, and every other file is one the gate saw `cgo` generate for that package from `GOROOT` sources, by SHA-256. Go 1.28 has `cgo` write `_cgo_import.go`, which holds only linker directives, where nothing names the package, so the gate records the package name for it and accepts it only next to another file generated for that import path. `-gcflags=-std`, symlinks into `GOROOT`, and mixed user/cgo files do not exempt user code (`TestGateEvasionStdFlagRejectedOnUserCode`, `TestGateSymlinkMixedFileStdlibEvasionHalt`, `TestGateCgoMixedFileStdlibEvasionHalt`, `TestGoBuildGateEvasionResistance`).
5. Every other package is matched against the active policy (default: `enforce`). `skip` compiles without analysis. `enforce` and `facts-only` build a `unitchecker.Config` from `-p`, `-lang`, `-o`, and `-importcfg`, populate `PackageVetx` from the sidecar `.vetx` cache, and run GoSree once for that package without re-analyzing transitive dependencies. In `enforce` mode, any finding or analysis error exits 3 before the compiler runs so no object file is written. In `facts-only` mode (`VetxOnly: true`), diagnostics are suppressed while exported facts (`ownership.FuncFact`, `ownership.ImmFact`, `errcheck.FuncFact`) are still produced for downstream callers.
6. A clean package (or a `facts-only` package whose analysis succeeded) is compiled as usual, and its exported `.vetx` facts are written atomically (temp file + rename) to the sidecar cache.

**Sidecar `.vetx` cache.** Exported facts and type data are stored in a content-addressed sidecar directory keyed by the gate fingerprint, package import path, and each compiled archive's build ID (`actionID`) or content hash. By default the cache lives at `$GOSREE_GATE_CACHE`, else `$GOCACHE/gosree-vetx` (when `GOCACHE` is set and not `off`), else `<UserCacheDir>/gosree-gate/vetx`. If `GOCACHE` holds a compiled non-stdlib, non-`skip` `.a` file whose sidecar `.vetx` entry was evicted, the gate fails closed with a diagnostic instructing a rebuild (`go build -a` or clearing `GOCACHE`) rather than silently analyzing with missing facts. The types of a standard library or `skip` package are read from its archive. From Go 1.28 only the compiler can read an archive, so the gate asks `go list -export` for the types of a standard library package, with the `-race`, `-msan` and `-asan` of the build, without the flags in `GOFLAGS` that change what `go list` prints, and with `GO111MODULE=off`, so that the module of the build plays no part (`TestGoBuildGateModuleFlags`). It records the types of a `skip` package, and of a standard library package compiled together with its tests, when it is compiled, by type-checking its declarations; an evicted entry of one of these then needs a rebuild too.

**Third-party module policy.** By default every non-stdlib package runs in strict `enforce` mode. Teams can configure per-prefix rules via `$GOSREE_GATE_POLICY` (path to a JSON file) or a workspace `.gosree-gate.json` file (searched upward to the enclosing `go.mod` / `go.work` root):

```json
{
  "default": "enforce",
  "rules": [
    { "prefix": "github.com/example/thirdparty", "mode": "facts-only" },
    { "prefix": "golang.org/x/sys", "mode": "skip" }
  ]
}
```

Rules match on package-path segment boundaries with longest-prefix precedence, and accept three modes: `enforce` (full diagnostics and facts), `facts-only` (`VetxOnly: true` so third-party findings do not halt the build while first-party callers keep cross-package `ownership` and `errcheck` facts), and `skip` (bypass analysis for explicitly trusted modules). Missing explicit policy files, unknown fields, duplicate prefixes, or invalid modes fail closed before any object file is emitted.

**Which analyzer runs.** The gate looks for a `gosree` binary in this order: `$GOSREE_BIN` (when it names a file), `gosree` in the same directory as `gosree-gate`, then `gosree` on `PATH`. It runs that binary in `unitchecker` mode (`gosree <unit.cfg>`). With no binary found, `gosree-gate` runs its built-in `unitchecker` driver with the seven analyzers of `pipeline.Analyzers()` (`annot`, `unsafeban`, `ownership`, `borrow`, `errcheck`, `syncproto`, `stale`) (`TestChallengerInProcessFallback`). Each compiled package is analyzed once, linearly, reusing cached `.vetx` facts from its imports.

**Exit status.** The gate's own statuses are 2 when it is given no tool to wrap, 3 when a package has findings, a policy error, a missing sidecar `.vetx` cache entry, *or its analysis failed*, and 1 when the wrapped tool cannot be started; otherwise it exits with the wrapped tool's status. Any non-zero status from `unitchecker` becomes 3: the gate fails closed. The `go` command reports a failed compile step as a failed build, so `go build` itself exits 1 and prints the findings under the package's `# import/path` header. The exit codes are covered by `TestChallengerExitCodes_Comprehensive`.

**Limits:**
- **Build-excluded files are checked only when the package compiles.** In `enforce` mode the gate also checks, for `SAFE001`, the constrained files next to the ones it compiles. The `go` command does not hash those files, so an edit to one alone reuses the cached package and is not seen until something else recompiles it; `gosree ./...` sees it every time.
- **`-tags` that add a standard library package (Go 1.28).** The compiler is not told the build tags, so with `go build -tags=goexperiment.arenas` the gate cannot find the types of `arena` and stops the build. Put the flag in `GOFLAGS`, or set `GOEXPERIMENT=arenas`, which the gate does see.
- **Tests of the standard library whose own types change (Go 1.28).** When the tests inside a standard library package add a method to one of its types, as in `net/netip`, and an external test imports it together with a package that uses it, the gate can miss that method and stop the build with a type error.
- **Local cache only.** The salted `GOCACHE` keys and sidecar `.vetx` cache apply to local builds; remote distributed build caches across machines are not coordinated by `gosree-gate`.
- **Its strictness is the checker's.** In `enforce` mode the gate stops on whatever `gosree` reports. On code with unannotated goroutine transfers the ownership rules flag a large share of them ([the hatch ratio](ROADMAP.md) measured on the reference service), so expect to add `//gosree:` claims or `//gosree:unsafe(RULE) <reason>` hatches (each naming its rules and covering the line where its finding is reported) for first-party code and configure `facts-only` or `skip` rules for third-party modules as needed.

Tests: [`cmd/gosree-gate/gate_test.go`](../cmd/gosree-gate/gate_test.go) covers pass-through of non-compile tools, salted `compile -V=full` (release and `devel`), policy loading and validation, standard-library and mixed-file cgo evasion detection, sidecar `.vetx` cache miss fail-closed behavior, a halt on findings, and a clean package. [`tests/gates`](../tests/gates/) builds `gosree` and `gosree-gate` and runs real `go build -toolexec=...` builds (without `-a`) over clean packages, rule violations, concurrency witnesses, ungated-cache-bypass regression, cgo builds in a cache that other builds filled, builds that need `-mod` or `-modfile`, tests of standard library packages, incremental cache reuse and invalidation, linear multi-package analysis, sidecar `.vetx` eviction, third-party policy modes (`enforce`, `facts-only`, `skip`), evasion attempts, in-process fallback, exit codes, and `go vet -vettool`.

---

## 2. AST Erasure Tool (`cmd/gosree-erase`)

[`cmd/gosree-erase`](../cmd/gosree-erase/main.go) transforms Go source files that use `cap.*` marker types into standard Go code with **zero dependencies**:
- Rewrites the marker types `cap.Mut`, `cap.Mub`, `cap.Ref`, `cap.Rob`, `cap.Iso` and `cap.Imm` of `T` to `*T` (`markerTypes` in `cmd/gosree-erase/erase.go`).
- Rewrites the identity helpers `cap.BorrowMut`, `cap.Borrow`, `cap.BorrowRef`, `cap.BorrowMub`, `cap.BorrowRob` and `cap.Move` to the raw argument (`helperFuncs` in `erase.go`).
- Strips every `//gosree:` and `/*gosree:` directive comment (`isDirective` in `main.go`). Nothing else is a directive, so any other comment, such as `//nolint:unused`, is left in place like any ordinary comment.
- Removes the `cap` import (`github.com/bharathvbcr/gosree/cap`) and an import of the module root path (`github.com/bharathvbcr/gosree`) (`collectImports` in `erase.go`).
- Refuses, with an explanation, a file where erasing would change program meaning, rather than guessing: an embedded marker field (`struct{ cap.Mut[int] }`, since erasure would rename the field) or a helper used as a value without type arguments (`var f = cap.Move`) (`reportResidue` and the `problem` calls in `erase.go`).
- Formats rewritten output with standard `go/format`.

```mermaid
flowchart LR
    Annotated["Go Source with cap.Mut[T]\nand cap.BorrowMut(&x)"]

    Annotated --> Eraser["gosree-erase -w ./..."]

    Eraser --> Standard["Plain Go Source with *T\nand &x (No gosree imports)"]

    Standard --> Parity["Same compiled instructions as\nthe hand-written plain Go"]
```

The compiled-instructions claim is checked for one function by `TestStressBinaryParity` in `cmd/gosree-erase/stress_erase_test.go`: it builds the annotated and the erased program, compares the disassembly of `main.work` (8 instructions, identical after address normalisation) and checks that neither binary contains a `gosree/cap` symbol. It is a spot check on that function, not a proof for all code.

### 2.1 CLI Flags
```text
Usage: gosree-erase [flags] [path ...]

Flags:
  -d	display diffs instead of rewriting files
  -l	list files whose formatting differs from gosree-erase
  -o string
    	write result to named file (single input only)
  -verify
    	verify exported API type equivalence and compiled .text instruction equivalence without executing target code
  -w	write result to (source) file instead of stdout
```

`-l` lists the files that erasure would change; a file that needs no erasure is neither listed nor written. `-d` prints, per file, `--- path`, `+++ path (erased)` and the removed and added lines. `-verify` performs translation validation without rewriting: it type-checks original and erased packages with `go/types` to ensure exported API signatures match, and compiles them to machine code comparing `.text` disassembly instructions via `go tool objdump` (`VerifyCompiledTextEquivalence` in `cmd/gosree-erase/verify_equiv.go`). The archives come from `go build -o`; a command, which `go build` would link, is compiled as a library with its package clauses renamed and without the `_test.go` files next to it. NOPs, and instructions that `go tool objdump` cannot decode, are not compared; on amd64, 386 and arm64 a jump is compared by the instruction it goes to. On other architectures its encoding is compared, and on arm and riscv64 the NOPs that Go 1.28 leaves where calls were inlined are compared too (`go tool objdump` prints them as `AND.EQ R0, R0, R0` and `MOV X0, X0`), so with Go 1.28 a correct erasure may be refused there. A path is a Go file, a directory (walked recursively) or `dir/...` (the same walk).

Exit status, each observed with a real run: 0 everything requested was done (a file needing no erasure counts; `-d` exits 0 even when it prints a diff; `-verify` exits 0 when equivalence is proven); 1 a file could not be erased, equivalence verification failed, a path was unusable (`gosree-erase nosuchfile.go`), or options conflict (`-w -o x`, `-o x a.go b.go`, `-w -`); 2 invalid flags (`gosree-erase -zzz a.go`), including `-w` or `-o` together with `-l` or `-d`, which would report and write nothing (`gosree-erase -w -l a.go` prints `error: cannot use -w with -l: -l only reports and writes nothing`). A panic while erasing standard input is recovered and exits 1. `-verify` on standard input prints `gosree-erase: <stdin>: equivalence verified` on stderr when it succeeds. With `-verify`, each directory gets its own 30 s deadline (`defaultEquivVerifyTimeout`) for its loads, builds and disassemblies, and an interrupt cancels the run; files built out by constraints, and `_test.go` files, are erased and parsed but not compiled, and are named on stderr as `not compile-verified`; a sibling file that cannot be read fails the run. With `-w` the run is all-or-nothing: nothing is written unless every file erased, and a refused file leaves the others unchanged (`cmd/gosree-erase/main.go`). Walks skip hidden directories, `vendor`, `testdata` and symbolic links (a skipped link is reported on stderr; a link named directly on the command line is followed if it resolves inside the current directory, and is an error, exit 1, if it resolves outside it).

**Error-discipline constructs are not handled by erasure, and do not need to be.** `safeerr` (`ERR001`-`ERR005`) checks ordinary Go error handling and has no marker types or helper calls of its own. `gosree-erase` contains no errcheck-specific logic (verified: no `ERR00*` or errcheck references in `cmd/gosree-erase`), so an unhandled error, a lost `err`, or a typed-nil error survives erasure unchanged. Erasure only removes the capability markers and directives; run the analyzers before erasing.

### 2.2 Usage Examples
```bash
# Preview diffs before applying
gosree-erase -d ./...

# Formally verify type and compiled instruction equivalence without executing target code
gosree-erase -verify ./...

# Rewrite files in-place
gosree-erase -w ./...

# Process from stdin to stdout
cat input.go | gosree-erase -
```
With no path argument the tool also reads standard input.

---

## 3. Corpus Evaluation & Benchmarking (`cmd/gosree-corpus`)

<!-- gosree:begin tooling-corpus-analyzers -->
[`cmd/gosree-corpus`](../cmd/gosree-corpus/main.go) measures GoSree on large real-world Go codebases and on the Go runtime race detector's own test corpus. It registers 5 root analyzers (`annot`, `unsafeban`, `ownership`, `syncproto`, and `stale`); `borrow` and `safeerr` run only as transitive dependencies of `stale` rather than as scored roots.
<!-- gosree:end tooling-corpus-analyzers -->

```mermaid
flowchart TD
    Corpus["cmd/gosree-corpus"]

    Corpus --> RaceTest["$GOROOT/src/runtime/race/testdata\n(Standard Go Race Detector Corpus)"]
    Corpus --> RefService["-module dir\n(any Go module)"]

    RaceTest --> Report1["build/corpus-report.json\n(TestRace* flagged, TestNoRace* clean)"]
    RefService --> Report2["build/module-report.json\n(Escape Hatch Ratio: Suppressed / Total Transfers)"]
```

### 3.1 Running on the Official Race Detector Corpus
```bash
go run ./cmd/gosree-corpus -out build
```
This copies `$GOROOT/src/runtime/race/testdata` into `build/racecorpus` (skipping files that cannot build outside GOROOT, and counting them), tests GoSree against it and against an annotated copy in `build/racecorpus-annotated`, and writes `build/corpus-report.json` and `build/corpus-report-annotated.json`. It prints how many `TestRace*` functions were flagged and how many `TestNoRace*` functions came out clean, per diagnostic category, with the missed races listed. The counts depend on the installed Go release, so they are not quoted here.

### 3.2 Evaluating an Arbitrary Go Module
```bash
go run ./cmd/gosree-corpus -module /path/to/service -tests -out build
```
This analyses the module's packages (all of `./...` unless package patterns follow) and prints, per package and in total, the transfers (`go` statements, callbacks on another goroutine, channel sends and `//gosree:iso` arguments), how many needed `//gosree:unsafe`, and the resulting escape-hatch ratio, with the findings that remain. The report goes to `build/module-report.json`. A module that does not type-check is refused with exit 1.

`-annotate <table>` (with `-git`) writes the table's `//gosree:` directives into the extracted copy before analysis. Every table file is opened through an `os.Root` on the archive tree (`archiveFile` in `cmd/gosree-corpus/annotations.go`). A row is refused, and the run fails, when its file is empty, absolute, uses a backslash, has a `.`, `..` or empty element, is not a local path, passes through a symbolic link at any element, or is not a regular file. Archive extraction (`extractTar` in `refservice.go`) also writes through the same root. With `-census`, every type in a reference cycle gets the cycle's joined class, so the class of a type does not depend on table row order.

---

## 4. 4-Tier E2E Acceptance Test Suite

GoSree includes a 4-tier verification suite in [`tests/e2e/`](../tests/e2e/) driven by [`tests/run_acceptance_tests.sh`](../tests/run_acceptance_tests.sh). The script runs `go test -v` over the tier tests and prints what it measured on that run: top-level tests passed, failed and skipped per tier (counted from the `go test -v` output) and the `// want` expectation lines in each tier's testdata.

```mermaid
flowchart TD
    Runner["tests/run_acceptance_tests.sh"]

    Runner --> Tier1["Tier 1: Feature Coverage\nAC1-AC7: storage, conflicts, owner and dangling,\nvalid NLL, iso, fork-join, imm, stack escape, erasure"]
    Runner --> Tier2["Tier 2: Boundary & Corner Cases\nempty structs, loops, defers, multiple returns,\ninterface boxing, receivers, slice-index borrows"]
    Runner --> Tier3["Tier 3: Pairwise Cross-Feature Interactions\niso + borrows, imm + methods, fork-join + channels, ..."]
    Runner --> Tier4["Tier 4: Real-World Scenarios\nworker pool, bounded pipeline, event processor,\nkey-value cache, adversarial multi-goroutine suite"]

    Tier1 --> Pass["Every tier must pass"]
    Tier2 --> Pass
    Tier3 --> Pass
    Tier4 --> Pass
```

### 4.1 Acceptance Test Execution
```bash
# Run all acceptance tests across all 4 tiers
bash tests/run_acceptance_tests.sh

# Run a specific tier
bash tests/run_acceptance_tests.sh --tier 1
bash tests/run_acceptance_tests.sh --tier 2
bash tests/run_acceptance_tests.sh --tier 3
bash tests/run_acceptance_tests.sh --tier 4

# Emit JSON report for automation
bash tests/run_acceptance_tests.sh --json
```
Other options: `-v`/`--verbose` streams the `go test -v` output; `-h`/`--help` prints the usage. A bad option or tier exits 2.

The summary is a table of passed, failed and skipped tests and `want` lines per tier, with a total row, the duration and a final `PASSED` or `FAILED (go test exit code N)`:

```text
Tier       Passed   Failed  Skipped   want lines
1               9        0        0           40
2               1        0        0            8
3               1        0        0            5
4               1        0        0           11
Total          12        0        0           64
PASSED
```
These counts (12 top-level tests, 64 `want` lines) are a measurement of the current testdata, not a fixed property; the script exits 0 only when `go test` exits 0, no test failed and every requested tier ran at least one test, and otherwise prints the `go test` output and exits 1 (a tier that ran nothing prints `FAILED (tier(s) N ran no tests; ...)`). `GOSREE_ACCEPTANCE_FILTER` overrides the `go test -run` filter, for testing the script itself; observed: `GOSREE_ACCEPTANCE_FILTER=NoSuchTest bash tests/run_acceptance_tests.sh --tier 1` exits 1. With `--json -v`, the streamed `go test` output goes to stderr so stdout holds only the JSON. With `--json` it prints the same figures as JSON (`status`, `tier`, `go_test_exit_code`, `duration_s`, per-tier and total counts) and uses the same exit status.

### 4.2 Running Unit & Analysis Tests
```bash
# Run all package tests
go test -timeout 30m ./...
```
The `tests/stress` package alone takes several minutes and can exceed `go test`'s default 10 minute timeout on a loaded machine, hence the explicit timeout. (Unverified in this guide: the full `go test ./...` run is a maintainer measurement; only targeted packages and the acceptance tiers were run here.)
