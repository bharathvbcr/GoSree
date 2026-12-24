package ownership

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"go/version"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"

	"github.com/bharathvbcr/gosree/internal/kinds"
	"github.com/bharathvbcr/gosree/internal/spawners"
)

// TestOverrideBudget turns the curated registry ceilings into a failing build and verifies
// registry hygiene (non-empty rationale and matching flag lengths).
func TestOverrideBudget(t *testing.T) {
	n := assumptions()
	tp := len(kinds.ThirdPartyFuncOverrides())
	t.Logf("assumptions: %d of %d (types %d, functions %d [third-party %d of %d], spawners %d, iterators %d, registry v%s)",
		n, overrideBudget, len(kinds.Overrides()), len(kinds.FuncOverrides()), tp, thirdPartyOverrideBudget, spawners.Count(), len(kinds.SyncIterators()), kinds.FuncRegistryVersion)
	if n > overrideBudget {
		t.Fatalf("%d assumptions exceed the budget of %d", n, overrideBudget)
	}
	if tp > thirdPartyOverrideBudget {
		t.Fatalf("%d third-party function overrides exceed the budget of %d", tp, thirdPartyOverrideBudget)
	}
	for _, o := range kinds.FuncOverrides() {
		if o.Why == "" {
			t.Errorf("function override %s is missing a Why rationale", o.Name)
		}
		if len(o.Leaks) != len(o.Writes) {
			t.Errorf("function override %s: %d Leaks flags vs %d Writes flags", o.Name, len(o.Leaks), len(o.Writes))
		}
	}
}

// notInModule names packages call tables refer to that this module does not depend on: their entries
// are checked only when gosree analyses a program that imports them.
var notInModule = map[string]bool{
	"golang.org/x/sync/errgroup":  true,
	"github.com/gin-gonic/gin":    true,
	"github.com/gorilla/websocket": true,
}

// TestCallTablesResolve loads every package a call table names on the current toolchain and checks
// its entries the way run does, so a function renamed upstream fails here. It also verifies that
// every minGo value is valid go/version syntax, no stdlib entry is marked optional, and every
// stdlib entry is actively resolved (not skipped) on GoSree's CI toolchain.
func TestCallTablesResolve(t *testing.T) {
	entries := callTableEntries()
	overrides := kinds.FuncOverrides()

	paths := map[string]bool{}
	for _, e := range entries {
		pkgPath := kinds.PackageOf(e.name)
		paths[pkgPath] = true
		if e.minGo != "" && !version.IsValid(e.minGo) {
			t.Errorf("%s: invalid minGo %q", e.name, e.minGo)
		}
		if e.optional && !strings.Contains(pkgPath, ".") {
			t.Errorf("%s: standard-library entry must not be marked optional", e.name)
		}
	}
	for _, o := range overrides {
		paths[kinds.PackageOf(o.Name)] = true
		if o.MinGo != "" && !version.IsValid(o.MinGo) {
			t.Errorf("%s: invalid MinGo %q", o.Name, o.MinGo)
		}
	}
	var load []string
	for p := range paths {
		if !notInModule[p] {
			load = append(load, p)
		}
	}
	pkgs, err := packages.Load(&packages.Config{Mode: packages.NeedName | packages.NeedTypes}, load...)
	if err != nil {
		t.Fatal(err)
	}
	if len(pkgs) != len(load) {
		t.Fatalf("loaded %d packages, want %d", len(pkgs), len(load))
	}
	for _, p := range pkgs {
		if len(p.Errors) > 0 || p.Types == nil {
			t.Fatalf("%s: %v", p.PkgPath, p.Errors)
		}
		// Ensure no stdlib entry is silently skipped on the CI toolchain.
		ciVer := runtime.Version()
		for _, e := range entries {
			if kinds.PackageOf(e.name) != p.PkgPath {
				continue
			}
			skip, err := kinds.SkipForGoVersion(ciVer, e.minGo)
			if err != nil {
				t.Errorf("%s: %v", e.name, err)
			} else if skip {
				t.Errorf("%s (minGo %q) was skipped on CI toolchain version %q", e.name, e.minGo, ciVer)
			}
		}
		for _, o := range overrides {
			if kinds.PackageOf(o.Name) != p.PkgPath {
				continue
			}
			skip, err := kinds.SkipForGoVersion(ciVer, o.MinGo)
			if err != nil {
				t.Errorf("%s: %v", o.Name, err)
			} else if skip {
				t.Errorf("%s (MinGo %q) was skipped on CI toolchain version %q", o.Name, o.MinGo, ciVer)
			}
		}
		if err := checkCallTables(p.Types); err != nil {
			t.Error(err)
		}
	}
}

func syntheticPackage(t *testing.T, pkgPath, goVer, src string) *types.Package {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", src, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", pkgPath, err)
	}
	conf := types.Config{GoVersion: goVer}
	pkg, err := conf.Check(pkgPath, fset, []*ast.File{file}, nil)
	if err != nil {
		t.Fatalf("typecheck %s (%s): %v", pkgPath, goVer, err)
	}
	return pkg
}

func TestCheckCallTablesGoVersion(t *testing.T) {
	// Simulated Go 1.24 sync package: has Lock/Unlock/TryLock/Map/Pool/WaitGroup.Wait,
	// but lacks Go 1.25's (*sync.WaitGroup).Go.
	syncGo124Src := `package sync
type Mutex struct{}
func (*Mutex) Lock() {}
func (*Mutex) Unlock() {}
func (*Mutex) TryLock() bool { return false }

type RWMutex struct{}
func (*RWMutex) Lock() {}
func (*RWMutex) Unlock() {}
func (*RWMutex) TryLock() bool { return false }
func (*RWMutex) RLock() {}
func (*RWMutex) RUnlock() {}
func (*RWMutex) TryRLock() bool { return false }

type WaitGroup struct{}
func (*WaitGroup) Wait() {}

type Map struct{}
func (*Map) Store(any, any) {}
func (*Map) Load(any) (any, bool) { return nil, false }
func (*Map) LoadAndDelete(any) (any, bool) { return nil, false }
func (*Map) LoadOrStore(any, any) (any, bool) { return nil, false }
func (*Map) Swap(any, any) (any, bool) { return nil, false }
func (*Map) CompareAndSwap(any, any, any) bool { return false }

type Pool struct{}
func (*Pool) Put(any) {}
func (*Pool) Get() any { return nil }
`
	t.Run("go1.24_skips_go1.25_WaitGroup_Go", func(t *testing.T) {
		pkg := syntheticPackage(t, "sync", "go1.24", syncGo124Src)
		if err := checkCallTables(pkg); err != nil {
			t.Fatalf("go1.24 sync should skip (*sync.WaitGroup).Go: %v", err)
		}
	})

	t.Run("go1.24.3_patch_version_skips_go1.25_WaitGroup_Go", func(t *testing.T) {
		pkg := syntheticPackage(t, "sync", "go1.24.3", syncGo124Src)
		if err := checkCallTables(pkg); err != nil {
			t.Fatalf("go1.24.3 sync should skip (*sync.WaitGroup).Go: %v", err)
		}
	})

	t.Run("go1.25_requires_WaitGroup_Go", func(t *testing.T) {
		pkg := syntheticPackage(t, "sync", "go1.25", syncGo124Src)
		err := checkCallTables(pkg)
		if err == nil || !strings.Contains(err.Error(), "(*sync.WaitGroup).Go") {
			t.Fatalf("go1.25 sync missing WaitGroup.Go: got %v, want error mentioning (*sync.WaitGroup).Go", err)
		}
	})

	t.Run("empty_GoVersion_fails_closed", func(t *testing.T) {
		pkg := syntheticPackage(t, "sync", "", syncGo124Src)
		err := checkCallTables(pkg)
		if err == nil || !strings.Contains(err.Error(), "(*sync.WaitGroup).Go") {
			t.Fatalf("empty GoVersion sync missing WaitGroup.Go: got %v, want fail-closed error", err)
		}
	})

	t.Run("go1.24_still_requires_go1.18_TryLock", func(t *testing.T) {
		missingTryLock := strings.Replace(syncGo124Src, "func (*Mutex) TryLock() bool { return false }", "", 1)
		pkg := syntheticPackage(t, "sync", "go1.24", missingTryLock)
		err := checkCallTables(pkg)
		if err == nil || !strings.Contains(err.Error(), "(*sync.Mutex).TryLock") {
			t.Fatalf("go1.24 sync missing TryLock: got %v, want error mentioning (*sync.Mutex).TryLock", err)
		}
	})

	t.Run("go1.17_skips_TryLock_and_newer_Map_methods", func(t *testing.T) {
		syncGo117Src := `package sync
type Mutex struct{}
func (*Mutex) Lock() {}
func (*Mutex) Unlock() {}

type RWMutex struct{}
func (*RWMutex) Lock() {}
func (*RWMutex) Unlock() {}
func (*RWMutex) RLock() {}
func (*RWMutex) RUnlock() {}

type Map struct{}
func (*Map) Store(interface{}, interface{}) {}
func (*Map) Load(interface{}) (interface{}, bool) { return nil, false }
func (*Map) LoadAndDelete(interface{}) (interface{}, bool) { return nil, false }
func (*Map) LoadOrStore(interface{}, interface{}) (interface{}, bool) { return nil, false }

type Pool struct{}
func (*Pool) Put(interface{}) {}
func (*Pool) Get() interface{} { return nil }
`
		pkg := syntheticPackage(t, "sync", "go1.17", syncGo117Src)
		if err := checkCallTables(pkg); err != nil {
			t.Fatalf("go1.17 sync should skip TryLock/TryRLock/Map.Swap/Map.CompareAndSwap/WaitGroup.Go: %v", err)
		}
	})

	t.Run("go1.23_runtime_skips_AddCleanup", func(t *testing.T) {
		runtimeGo123Src := "package runtime\nfunc SetFinalizer(any, any) {}\n"
		pkg := syntheticPackage(t, "runtime", "go1.23", runtimeGo123Src)
		if err := checkCallTables(pkg); err != nil {
			t.Fatalf("go1.23 runtime should skip runtime.AddCleanup: %v", err)
		}
		pkg124 := syntheticPackage(t, "runtime", "go1.24", runtimeGo123Src)
		if err := checkCallTables(pkg124); err == nil || !strings.Contains(err.Error(), "runtime.AddCleanup") {
			t.Fatalf("go1.24 runtime missing AddCleanup: got %v, want error", err)
		}
	})

	t.Run("syncIterators_version_gating", func(t *testing.T) {
		stringsGo123Src := `package strings
func Clone(string) string { return "" }
func Contains(string, string) bool { return false }
func HasPrefix(string, string) bool { return false }
func HasSuffix(string, string) bool { return false }
func Index(string, string) int { return 0 }
func Split(string, string) []string { return nil }
func Join([]string, string) string { return "" }
func TrimSpace(string) string { return "" }
func TrimPrefix(string, string) string { return "" }
func TrimSuffix(string, string) string { return "" }
func ToLower(string) string { return "" }
func ToUpper(string) string { return "" }
func ReplaceAll(string, string, string) string { return "" }
func EqualFold(string, string) bool { return false }
func Cut(string, string) (string, string, bool) { return "", "", false }
type Builder struct{}
func (*Builder) Write([]byte) (int, error) { return 0, nil }
func (*Builder) WriteString(string) (int, error) { return 0, nil }
func (*Builder) WriteByte(byte) error { return nil }
func (*Builder) String() string { return "" }
func (*Builder) Len() int { return 0 }
func (*Builder) Reset() {}
func (*Builder) Grow(int) {}
type Reader struct{}
func (*Reader) Read([]byte) (int, error) { return 0, nil }
func (*Reader) ReadByte() (byte, error) { return 0, nil }
func (*Reader) Len() int { return 0 }
func (*Reader) Size() int64 { return 0 }
func (*Reader) Reset(string) {}
`
		pkgStrings123 := syntheticPackage(t, "strings", "go1.23", stringsGo123Src)
		if err := checkCallTables(pkgStrings123); err != nil {
			t.Fatalf("go1.23 strings should skip go1.24 iterator constructors: %v", err)
		}
		pkgStrings124 := syntheticPackage(t, "strings", "go1.24", stringsGo123Src)
		if err := checkCallTables(pkgStrings124); err == nil || !strings.Contains(err.Error(), "strings.") {
			t.Fatalf("go1.24 strings missing iterator constructors: got %v, want error", err)
		}
		pkgSlices122 := syntheticPackage(t, "slices", "go1.22", "package slices\n")
		if err := checkCallTables(pkgSlices122); err != nil {
			t.Fatalf("go1.22 slices should skip go1.23 iterator constructors: %v", err)
		}
		pkgSlices123 := syntheticPackage(t, "slices", "go1.23", "package slices\n")
		if err := checkCallTables(pkgSlices123); err == nil || !strings.Contains(err.Error(), "slices.") {
			t.Fatalf("go1.23 slices missing iterator constructors: got %v, want error", err)
		}
	})

	t.Run("go1.20_context_skips_go1.21_entries", func(t *testing.T) {
		ctxGo120Src := `package context
type Context interface {
	Deadline() (int64, bool)
	Done() <-chan struct{}
	Err() error
	Value(any) any
}
type CancelFunc func()
type CancelCauseFunc func(error)
func Background() Context { return nil }
func TODO() Context { return nil }
func Cause(Context) error { return nil }
func WithCancel(Context) (Context, CancelFunc) { return nil, nil }
func WithCancelCause(Context) (Context, CancelCauseFunc) { return nil, nil }
func WithTimeout(Context, int64) (Context, CancelFunc) { return nil, nil }
func WithDeadline(Context, int64) (Context, CancelFunc) { return nil, nil }
func WithValue(Context, any, any) Context { return nil }
`
		pkg := syntheticPackage(t, "context", "go1.20", ctxGo120Src)
		if err := checkCallTables(pkg); err != nil {
			t.Fatalf("go1.20 context should skip go1.21 entries: %v", err)
		}
	})

	t.Run("third_party_optional_errgroup_TryGo", func(t *testing.T) {
		oldErrgroupSrc := `package errgroup
type Group struct{}
func (*Group) Go(func() error) {}
func (*Group) Wait() error { return nil }
`
		pkg := syntheticPackage(t, "golang.org/x/sync/errgroup", "go1.24", oldErrgroupSrc)
		if err := checkCallTables(pkg); err != nil {
			t.Fatalf("older errgroup without TryGo should succeed: %v", err)
		}

		missingGoSrc := `package errgroup
type Group struct{}
func (*Group) Wait() error { return nil }
`
		pkgBad := syntheticPackage(t, "golang.org/x/sync/errgroup", "go1.24", missingGoSrc)
		if err := checkCallTables(pkgBad); err == nil || !strings.Contains(err.Error(), "(*golang.org/x/sync/errgroup.Group).Go") {
			t.Fatalf("errgroup missing Go should fail: got %v", err)
		}
	})
}

func TestStdlibGoVersionFromFile(t *testing.T) {
	t.Run("reads_VERSION_file", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "VERSION"), []byte("go1.24.3\ntime 2025-04-30T18:13:34Z\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		got := stdlibGoVersionFromFile("sync", filepath.Join(root, "src", "sync", "waitgroup.go"))
		if got != "go1.24.3" {
			t.Fatalf("got %q, want %q", got, "go1.24.3")
		}
	})

	t.Run("falls_back_to_std_go_mod", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "src", "sync", "atomic"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "src", "go.mod"), []byte("module std\n\ngo 1.24\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		got := stdlibGoVersionFromFile("sync/atomic", filepath.Join(root, "src", "sync", "atomic", "type.go"))
		if got != "go1.24" {
			t.Fatalf("got %q, want %q", got, "go1.24")
		}
	})

	t.Run("ignores_non_std_go_mod", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "src", "sync"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "src", "go.mod"), []byte("module example.com/fake\n\ngo 1.20\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		got := stdlibGoVersionFromFile("sync", filepath.Join(root, "src", "sync", "waitgroup.go"))
		if got != "" {
			t.Fatalf("got %q, want empty string for non-std module", got)
		}
	})
}
