package ownership

import (
	"fmt"
	"go/types"
	"go/version"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"golang.org/x/tools/go/analysis"

	"github.com/bharathvbcr/gosree/internal/kinds"
	"github.com/bharathvbcr/gosree/internal/spawners"
)

// The call tables name functions of other packages by types.Func.FullName: spawners (spawn.go), the
// mutex vocabulary (lockOps, lockset.go) and the function overrides (internal/kinds/funcs.go). They
// answer different questions and stay separate, but they are checked in one place, with one
// resolver: when gosree analyses the package a table entry belongs to, the entry must resolve to a
// function of it, or the analysis fails. A renamed function is an error, never an entry that
// silently stops matching.

// callTableEntry pairs a call-table symbol FullName with its version-gating and optionality metadata.
type callTableEntry struct {
	name     string
	minGo    string
	optional bool
}

// callTableEntries returns every FullName the spawner, lock, iterator, and container-contract
// tables refer to, sorted, along with its version-gating metadata.
func callTableEntries() []callTableEntry {
	var out []callTableEntry
	for _, e := range spawners.Entries() {
		out = append(out, callTableEntry{name: e.Name, minGo: e.Spec.MinGo, optional: e.Spec.Optional})
		if e.Spec.Wait != "" {
			out = append(out, callTableEntry{name: e.Spec.Wait, minGo: e.Spec.MinGo, optional: e.Spec.Optional})
		}
	}
	for name, op := range lockOps {
		out = append(out, callTableEntry{name: name, minGo: op.minGo})
	}
	for _, it := range kinds.SyncIteratorEntries() {
		out = append(out, callTableEntry{name: it.Name, minGo: it.MinGo})
	}
	for name, c := range capContracts {
		out = append(out, callTableEntry{name: name, minGo: c.minGo})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].name != out[j].name {
			return out[i].name < out[j].name
		}
		if out[i].minGo != out[j].minGo {
			return out[i].minGo < out[j].minGo
		}
		return !out[i].optional && out[j].optional
	})
	return out
}

// checkCallTables checks the entries of every call table that belong to pkg, skipping
// standard-library symbols whose minGo is newer than pkg.GoVersion() and allowing optional
// third-party symbols to be absent on older module versions.
func checkCallTables(pkg *types.Package) error {
	return checkCallTablesAt(pkg, pkg.GoVersion())
}

// checkCallTablesAt is like checkCallTables but uses goVer as the package's Go version.
func checkCallTablesAt(pkg *types.Package, goVer string) error {
	for _, e := range callTableEntries() {
		if kinds.PackageOf(e.name) != pkg.Path() {
			continue
		}
		skip, err := kinds.SkipForGoVersion(goVer, e.minGo)
		if err != nil {
			return fmt.Errorf("call table %s: %w", e.name, err)
		}
		if skip {
			continue
		}
		if _, err := kinds.Resolve(pkg, e.name); err != nil {
			if e.optional {
				continue
			}
			return fmt.Errorf("call table: %w", err)
		}
	}
	return kinds.CheckFuncOverridesAt(pkg, goVer, kinds.FuncOverrides())
}

var gorootVersionCache sync.Map // map[string]string

// passGoVersion returns the Go version for pass.Pkg. It prefers pass.Pkg.GoVersion(); when
// go/packages leaves GoVersion empty for a standard-library package (because `go list` omits
// Module for stdlib), it resolves the loaded GOROOT's version from VERSION or src/go.mod.
func passGoVersion(pass *analysis.Pass) string {
	if pass == nil || pass.Pkg == nil {
		return ""
	}
	if v := pass.Pkg.GoVersion(); v != "" {
		return v
	}
	pkgPath := pass.Pkg.Path()
	if strings.Contains(pkgPath, ".") || pass.Fset == nil {
		return ""
	}
	for _, f := range pass.Files {
		if f == nil || !f.Pos().IsValid() {
			continue
		}
		if filename := pass.Fset.Position(f.Pos()).Filename; filename != "" {
			if v := stdlibGoVersionFromFile(pkgPath, filename); v != "" {
				return v
			}
			break
		}
	}
	return ""
}

// stdlibGoVersionFromFile resolves the Go toolchain version for a stdlib package file at
// <goroot>/src/<pkgPath>/file.go by reading <goroot>/VERSION or <goroot>/src/go.mod.
func stdlibGoVersionFromFile(pkgPath, filename string) string {
	dir := filepath.Dir(filepath.Clean(filename))
	suffix := string(filepath.Separator) + filepath.Join("src", filepath.FromSlash(pkgPath))
	if !strings.HasSuffix(dir, suffix) {
		return ""
	}
	goroot := strings.TrimSuffix(dir, suffix)
	if goroot == "" {
		return ""
	}
	if cached, ok := gorootVersionCache.Load(goroot); ok {
		return cached.(string)
	}
	ver := readGorootVersion(goroot)
	gorootVersionCache.Store(goroot, ver)
	return ver
}

func readGorootVersion(goroot string) string {
	if data, err := os.ReadFile(filepath.Join(goroot, "VERSION")); err == nil {
		line, _, _ := strings.Cut(string(data), "\n")
		line = strings.TrimSpace(line)
		if version.IsValid(line) {
			return line
		}
	}
	if data, err := os.ReadFile(filepath.Join(goroot, "src", "go.mod")); err == nil {
		var isStd bool
		var goVer string
		for _, raw := range strings.Split(string(data), "\n") {
			fields := strings.Fields(raw)
			if len(fields) >= 2 && fields[0] == "module" && fields[1] == "std" {
				isStd = true
			}
			if len(fields) >= 2 && fields[0] == "go" {
				cand := "go" + fields[1]
				if version.IsValid(cand) {
					goVer = cand
				}
			}
		}
		if isStd && goVer != "" {
			return goVer
		}
	}
	return ""
}

// atomicPkg's functions are synchronised accesses: an atomic add or store through a pointer is not
// a write that races with another atomic access. Like lockOps for SAFE009, this defines vocabulary
// (what a synchronised write is) rather than vouching for a callee, so it is not counted toward the
// budget. The functions have no Go body, so without it their summaries would say they write every
// argument, and `atomic.AddInt64(&h.hits, 1)` in a handler would be SAFE008.
const atomicPkg = "sync/atomic"

// overrideBudget is the explicit ceiling on curated assumptions about code gosree does not check
// (type overrides, function summary registry entries, and spawners).
//
// Curation policy & ongoing maintenance cost:
//   - Standard-library entries (kinds.TierStdlib) are verified on every CI run against the pinned
//     Go toolchain by TestCallTablesResolve via kinds.Resolve.
//   - Third-party entries (kinds.TierThirdParty, e.g. gin and gorilla/websocket) carry ongoing
//     maintenance cost as upstream modules evolve and are verified by checkCallTables whenever GoSree
//     analyses a module that imports them. Keep third-party entries strictly bounded by
//     thirdPartyOverrideBudget and prefer user interface effect annotations (//gosree:readonly,
//     //gosree:noescape) for project-specific abstractions.
//   - Every new entry must follow the review checklist on kinds.FuncOverride (non-empty Why, exact
//     parameter arity, conservative Leaks/Writes/Fresh flags, zero race-corpus or escape-oracle
//     regressions).
const (
	overrideBudget           = 300
	thirdPartyOverrideBudget = 30
)

// assumptions counts the entries that assert something about a type or function instead of
// checking it: type overrides, function overrides, spawners, and synchronous stdlib iterators.
// lockOps are not counted: they define what SAFE009 understands as locking, rather than vouch
// that a callee is safe.
func assumptions() int {
	return len(kinds.Overrides()) + len(kinds.FuncOverrides()) + spawners.Count() + len(kinds.SyncIterators())
}
