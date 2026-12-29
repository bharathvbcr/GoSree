package kinds

import (
	"fmt"
	"go/types"
	"go/version"
	"sort"
	"strings"
)

// FuncOverride replaces gosree's summary of a function of another package with an assumption, the
// way Override does for a type. An entry replaces the whole summary, so it states every flag, and
// it asserts only what Why rests on: an entry added to make a result fresh keeps its arguments
// leaked and written.
type FuncOverride struct {
	// Name is the function's types.Func.FullName: "encoding/json.Marshal",
	// "(*bytes.Buffer).Write". It is the key the spawner and lock tables use too.
	Name string
	// Leaks[i] and Writes[i] say the function may retain argument i, or write memory reachable from
	// it. Both follow SSA parameter order (a method's receiver is 0) and have one entry per parameter.
	Leaks, Writes []bool
	// Fresh says every pointer-bearing result is a new allocation nothing else references.
	Fresh bool
	// Why records the documentation or convention the assumption rests on.
	Why string
	// MinGo is the Go release that introduced this standard-library symbol (e.g. "go1.16"), or ""
	// for symbols present in all supported Go versions. Future standard-library additions must set
	// MinGo so analysis on older local Go toolchains skips unavailable symbols cleanly.
	MinGo string
}

// funcOverrides is the curated table of function summaries gosree assumes rather than computes. Every
// entry counts toward the override budget (TestOverrideBudget).
var funcOverrides = []FuncOverride{
	{
		Name:   "context.WithCancel",
		Leaks:  []bool{true},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "the returned Context is new; its CancelFunc is documented safe to call from multiple goroutines",
	},
	{
		Name:   "context.WithTimeout",
		Leaks:  []bool{true, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "the returned Context is new; its CancelFunc is documented safe to call from multiple goroutines",
	},
	{
		Name:   "io.ReadAll",
		Leaks:  []bool{true},
		Writes: []bool{true},
		Fresh:  true,
		Why:    "returns the data it read in a slice it allocates; the reader is read, so it is written",
		MinGo:  "go1.16",
	},
	{
		Name:   "encoding/json.Marshal",
		Leaks:  []bool{true},
		Writes: []bool{true},
		Fresh:  true,
		Why:    "returns a copy of its encoder's buffer; the value may run MarshalJSON, so it stays leaked and written",
	},
	{
		Name:   "os/exec.Command",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "allocates and returns a fresh *exec.Cmd; its arguments are strings",
	},
	{
		Name:   "bytes.Compare",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "only reads its arguments and returns no memory; what it calls is assembly, which has no summary",
	},
	{
		Name:   "bytes.Contains",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "only reads its arguments and returns no memory; what it calls is assembly, which has no summary",
	},
	{
		Name:   "bytes.Index",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "only reads its arguments and returns no memory; what it calls is assembly, which has no summary",
	},
	{
		Name:   "bytes.IndexByte",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "only reads its arguments and returns no memory; what it calls is assembly, which has no summary",
	},
	{
		Name:   "bytes.Join",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "returns a slice it allocates and copies into, with a function that has no Go body",
	},
	{
		Name:   "bytes.LastIndex",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "only reads its arguments and returns no memory; what it calls is assembly from Go 1.28, which has no summary",
	},
	{
		Name:   "bytes.LastIndexByte",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "only reads its arguments and returns no memory; what it calls is assembly from Go 1.28, which has no summary",
	},
	{
		Name:   "bytes.Repeat",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "returns a slice it allocates and copies into, with a function that has no Go body",
	},
	{
		Name:   "time.NewTicker",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "returns a value the runtime allocates; until it is handed on, only its channel is used by others",
	},
	{
		Name:   "time.NewTimer",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "returns a value the runtime allocates; until it is handed on, only its channel is used by others",
	},
	{
		Name:   "(*time.Ticker).Reset",
		Leaks:  []bool{false, false},
		Writes: []bool{true, false},
		Fresh:  true,
		Why:    "the runtime changes it under its own lock and keeps nothing it did not have",
	},
	{
		Name:   "(*time.Ticker).Stop",
		Leaks:  []bool{false},
		Writes: []bool{true},
		Fresh:  true,
		Why:    "the runtime changes it under its own lock and keeps nothing it did not have",
	},
	{
		Name:   "(*time.Timer).Reset",
		Leaks:  []bool{false, false},
		Writes: []bool{true, false},
		Fresh:  true,
		Why:    "the runtime changes it under its own lock and keeps nothing it did not have",
	},
	{
		Name:   "(*time.Timer).Stop",
		Leaks:  []bool{false},
		Writes: []bool{true},
		Fresh:  true,
		Why:    "the runtime changes it under its own lock and keeps nothing it did not have",
	},
	{
		Name:   "crypto/rand.Int",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "returns a freshly allocated *big.Int; only reads max and reads random bytes from rand without retaining either",
	},
}

// FuncOverrides returns the function override table, sorted by name.
func FuncOverrides() []FuncOverride {
	out := append([]FuncOverride(nil), funcOverrides...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

var funcOverrideByName = func() map[string]FuncOverride {
	m := map[string]FuncOverride{}
	for _, o := range funcOverrides {
		m[o.Name] = o
	}
	return m
}()

// FuncOverrideFor returns the override for the function with this FullName.
func FuncOverrideFor(fullName string) (FuncOverride, bool) {
	o, ok := funcOverrideByName[fullName]
	return o, ok
}

// PackageOf returns the import path of the package a FullName ("pkg/path.F", "(*pkg/path.T).M",
// "(pkg/path.T).M", "(*pkg/path.T[P]).M") belongs to.
func PackageOf(fullName string) string {
	_, typeName, _ := splitFullName(fullName)
	if typeName != "" {
		if br := strings.IndexByte(typeName, '['); br >= 0 {
			typeName = typeName[:br]
		}
		return typeName[:strings.LastIndex(typeName, ".")]
	}
	if br := strings.IndexByte(fullName, '['); br >= 0 {
		fullName = fullName[:br]
	}
	// A function name has no dots; a package path's last element may ("gopkg.in/yaml.v3").
	return fullName[:strings.LastIndex(fullName, ".")]
}

// splitFullName splits a method's FullName into its receiver (pointer or not), its qualified type
// name and its method name. For a function it returns an empty type name.
func splitFullName(name string) (pointer bool, typeName, method string) {
	if !strings.HasPrefix(name, "(") {
		return false, "", ""
	}
	end := strings.Index(name, ").")
	if end < 0 {
		return false, "", ""
	}
	recv := name[1:end]
	if strings.HasPrefix(recv, "*") {
		pointer, recv = true, recv[1:]
	}
	return pointer, recv, name[end+2:]
}

// Resolve finds the function of pkg whose FullName is name. It is the one resolver the call tables
// (spawners, lock operations, function overrides) are checked with, so a renamed function fails the
// check instead of silently dropping out of a table.
func Resolve(pkg *types.Package, name string) (*types.Func, error) {
	if PackageOf(name) != pkg.Path() {
		return nil, fmt.Errorf("%s is not in package %s", name, pkg.Path())
	}
	var obj types.Object
	if pointer, typeName, method := splitFullName(name); typeName != "" {
		bareType := typeName
		if br := strings.IndexByte(bareType, '['); br >= 0 {
			bareType = bareType[:br]
		}
		tn, ok := pkg.Scope().Lookup(bareType[strings.LastIndex(bareType, ".")+1:]).(*types.TypeName)
		if !ok {
			return nil, fmt.Errorf("%s: package %s has no type %s", name, pkg.Path(), bareType)
		}
		t := tn.Type()
		if pointer {
			t = types.NewPointer(t)
		}
		obj, _, _ = types.LookupFieldOrMethod(t, false, pkg, method)
	} else {
		bareFn := name
		if br := strings.IndexByte(bareFn, '['); br >= 0 {
			bareFn = bareFn[:br]
		}
		obj = pkg.Scope().Lookup(bareFn[strings.LastIndex(bareFn, ".")+1:])
	}
	fn, ok := obj.(*types.Func)
	if !ok || fn.FullName() != name {
		return nil, fmt.Errorf("%s does not match any function of %s", name, pkg.Path())
	}
	return fn, nil
}

// Params returns the number of SSA parameters of fn: its receiver, if any, then its parameters.
func Params(fn *types.Func) int {
	sig := fn.Signature()
	n := sig.Params().Len()
	if sig.Recv() != nil {
		n++
	}
	return n
}

// SkipForGoVersion reports whether a call-table entry gated by minGo should be skipped when
// checking a package with Go version goVer. If minGo is empty, goVer is empty or invalid, or
// goVer's language version is at least minGo, it returns false so the entry is validated strictly.
// An invalid minGo returns an error rather than silently skipping.
func SkipForGoVersion(goVer, minGo string) (bool, error) {
	if minGo == "" {
		return false, nil
	}
	if !version.IsValid(minGo) {
		return false, fmt.Errorf("invalid minGo version %q", minGo)
	}
	if goVer == "" || !version.IsValid(goVer) {
		return false, nil
	}
	return version.Compare(version.Lang(goVer), version.Lang(minGo)) < 0, nil
}

// CheckFuncOverrides checks every entry of overrides that belongs to pkg: its name resolves to a
// function of pkg and its Leaks and Writes have one flag per parameter. Entries whose MinGo is
// newer than pkg.GoVersion() are skipped; when pkg.GoVersion() is empty or at least MinGo, any
// mismatch is an error, never a skipped entry.
func CheckFuncOverrides(pkg *types.Package, overrides []FuncOverride) error {
	return CheckFuncOverridesAt(pkg, pkg.GoVersion(), overrides)
}

// CheckFuncOverridesAt is like CheckFuncOverrides but uses goVer as the package's Go version
// (for callers that resolve the stdlib toolchain version when go/packages leaves pkg.GoVersion()
// empty).
func CheckFuncOverridesAt(pkg *types.Package, goVer string, overrides []FuncOverride) error {
	for _, o := range overrides {
		if PackageOf(o.Name) != pkg.Path() {
			continue
		}
		skip, err := SkipForGoVersion(goVer, o.MinGo)
		if err != nil {
			return fmt.Errorf("function override %s: %w", o.Name, err)
		}
		if skip {
			continue
		}
		fn, err := Resolve(pkg, o.Name)
		if err != nil {
			return fmt.Errorf("function override: %w", err)
		}
		if n := Params(fn); len(o.Leaks) != n || len(o.Writes) != n {
			return fmt.Errorf("function override %s: %d parameters, but %d Leaks and %d Writes flags", o.Name, n, len(o.Leaks), len(o.Writes))
		}
	}
	return nil
}
