package ownership

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"

	"github.com/bharathvbcr/gosree/internal/formal"
)

// TestCapContractsMatchLeanExport verifies 100% field-by-field parity between
// passes/ownership's generated capContracts table and internal/formal's exported
// Lean 4 container contract list.
func TestCapContractsMatchLeanExport(t *testing.T) {
	if len(capContracts) != len(formal.ExportedContainerContracts) {
		t.Fatalf("capContracts has %d entries, Lean export has %d", len(capContracts), len(formal.ExportedContainerContracts))
	}
	for _, want := range formal.ExportedContainerContracts {
		got, ok := capContracts[want.FullName]
		if !ok {
			t.Fatalf("capContracts missing exported Lean 4 entry %q", want.FullName)
		}
		if !slices.Equal(got.publishArgs, want.PublishArgs) {
			t.Errorf("%s: publishArgs = %v, want %v", want.FullName, got.publishArgs, want.PublishArgs)
		}
		if got.what != want.What {
			t.Errorf("%s: what = %q, want %q", want.FullName, got.what, want.What)
		}
		if got.freshResult != want.FreshResult {
			t.Errorf("%s: freshResult = %v, want %v", want.FullName, got.freshResult, want.FreshResult)
		}
		if got.sharedReadOnlyLoad != want.SharedReadOnlyLoad {
			t.Errorf("%s: sharedReadOnlyLoad = %v, want %v", want.FullName, got.sharedReadOnlyLoad, want.SharedReadOnlyLoad)
		}
		if got.freezesToImm != want.FreezesToImm {
			t.Errorf("%s: freezesToImm = %v, want %v", want.FullName, got.freezesToImm, want.FreezesToImm)
		}
		if got.displayName != want.DisplayName {
			t.Errorf("%s: displayName = %q, want %q", want.FullName, got.displayName, want.DisplayName)
		}
	}
}

func loadOwnershipConformancePkg(t *testing.T, src string) []*packages.Package {
	t.Helper()
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	gomod := fmt.Sprintf("module conformance\n\ngo 1.27\n\nrequire github.com/bharathvbcr/gosree v0.0.0\nreplace github.com/bharathvbcr/gosree => %s\n", repoRoot)
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(gomod), 0o644); err != nil {
		t.Fatal(err)
	}
	pkgDir := filepath.Join(dir, "p")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "p.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &packages.Config{
		Mode: packages.LoadAllSyntax,
		Dir:  dir,
		Env: append(os.Environ(),
			"GO111MODULE=on", "GOFLAGS=-mod=mod", "GOPROXY=off", "GOWORK=off", "GOTOOLCHAIN=local"),
	}
	pkgs, err := packages.Load(cfg, "./p")
	if err != nil {
		t.Fatalf("packages.Load: %v", err)
	}
	for _, p := range pkgs {
		for _, e := range p.Errors {
			t.Fatalf("%s: %v", p.PkgPath, e)
		}
	}
	return pkgs
}

// TestLeanConformanceOwnership executes the real ownership.Analyzer on every
// "ownership" conformance case exported from specs/FGS/Syntax.lean and verifies
// exact agreement between the Lean 4 specification and Go analyzer diagnostics.
func TestLeanConformanceOwnership(t *testing.T) {
	fixtures := map[string]string{
		"iso_chan_send_valid": `package p
type Buf struct{ X int }
func f(ch chan *Buf) {
	b := &Buf{X: 1}
	ch <- b
}
`,
		"iso_chan_send_use_after_move": `package p
type Buf struct{ X int }
func f(ch chan *Buf) int {
	b := &Buf{X: 1}
	ch <- b
	return b.X
}
`,
		"iso_spawn_use_after_move": `package p
type Buf struct{ X int }
func f() {
	b := &Buf{X: 1}
	go func(x *Buf) { x.X = 2 }(b)
	b.X = 3
}
`,
		"imm_struct_share_valid": `package p
//gosree:imm
type Snap struct{ v int }
func f() int {
	s := &Snap{v: 42}
	go func(x *Snap) { _ = x.v }(s)
	return s.v
}
`,
		"imm_struct_mutate_rejected": `package p
//gosree:imm
type Snap struct{ v int }
func f(s *Snap) {
	s.v = 99
}
`,
		"mutex_guarded_locked_valid": `package p
import "sync"
type Counter struct {
	mu sync.Mutex
	//gosree:guarded_by mu
	n int
}
func (c *Counter) Inc() {
	c.mu.Lock()
	c.n++
	c.mu.Unlock()
}
`,
		"mutex_guarded_unlocked_rejected": `package p
import "sync"
type Counter struct {
	mu sync.Mutex
	//gosree:guarded_by mu
	n int
}
func (c *Counter) BadInc() {
	c.n++
}
`,
		"borrow_goroutine_escape_rejected": `package p
import "github.com/bharathvbcr/gosree/cap"
func f(b cap.Mut[int]) {
	go func() {
		*b = 1
	}()
}
`,
		"atomic_pointer_store_load_valid": `package p
import "sync/atomic"
type Cfg struct{ Limit int }
func f(ap *atomic.Pointer[Cfg]) int {
	c := &Cfg{Limit: 10}
	ap.Store(c)
	cur := ap.Load()
	return cur.Limit
}
`,
		"atomic_pointer_use_after_store_rejected": `package p
import "sync/atomic"
type Cfg struct{ Limit int }
func f(ap *atomic.Pointer[Cfg]) {
	c := &Cfg{Limit: 10}
	ap.Store(c)
	c.Limit = 20
}
`,
		"atomic_pointer_mutate_loaded_rejected": `package p
import "sync/atomic"
type Cfg struct{ Limit int }
func f(ap *atomic.Pointer[Cfg]) {
	cur := ap.Load()
	cur.Limit = 20
}
`,
		"atomic_value_store_load_valid": `package p
import "sync/atomic"
type Cfg struct{ Limit int }
func f(av *atomic.Value) int {
	c := &Cfg{Limit: 10}
	av.Store(c)
	cur := av.Load().(*Cfg)
	return cur.Limit
}
`,
		"atomic_value_use_after_store_rejected": `package p
import "sync/atomic"
type Cfg struct{ Limit int }
func f(av *atomic.Value) {
	c := &Cfg{Limit: 10}
	av.Store(c)
	c.Limit = 20
}
`,
		"atomic_value_mutate_loaded_rejected": `package p
import "sync/atomic"
type Cfg struct{ Limit int }
func f(av *atomic.Value) {
	cur := av.Load().(*Cfg)
	cur.Limit = 20
}
`,
		"sync_map_store_load_valid": `package p
import "sync"
type Entry struct{ Val int }
func f(m *sync.Map) int {
	e := &Entry{Val: 7}
	m.Store("k", e)
	v, _ := m.Load("k")
	return v.(*Entry).Val
}
`,
		"sync_map_use_after_store_rejected": `package p
import "sync"
type Entry struct{ Val int }
func f(m *sync.Map) {
	e := &Entry{Val: 7}
	m.Store("k", e)
	e.Val = 8
}
`,
		"sync_map_mutate_loaded_rejected": `package p
import "sync"
type Entry struct{ Val int }
func f(m *sync.Map) {
	v, _ := m.Load("k")
	v.(*Entry).Val = 9
}
`,
		"sync_pool_put_get_valid": `package p
import "sync"
type Buf struct{ N int }
func f(pool *sync.Pool) *Buf {
	b := &Buf{N: 1}
	pool.Put(b)
	out := pool.Get().(*Buf)
	out.N = 2
	return out
}
`,
		"sync_pool_use_after_put_rejected": `package p
import "sync"
type Buf struct{ N int }
func f(pool *sync.Pool) {
	b := &Buf{N: 1}
	pool.Put(b)
	b.N = 2
}
`,
		"context_with_value_valid": `package p
import "context"
type ctxKey struct{}
type Meta struct{ Trace int }
func f(ctx context.Context) context.Context {
	m := &Meta{Trace: 1}
	return context.WithValue(ctx, ctxKey{}, m)
}
`,
		"context_with_value_use_after_store_rejected": `package p
import "context"
type ctxKey struct{}
type Meta struct{ Trace int }
func f(ctx context.Context) context.Context {
	m := &Meta{Trace: 1}
	out := context.WithValue(ctx, ctxKey{}, m)
	m.Trace = 2
	return out
}
`,
	}

	var ran int
	for _, tc := range formal.ExportedConformanceCases {
		if tc.Pass != "ownership" {
			continue
		}
		ran++
		tc := tc
		t.Run(tc.ID, func(t *testing.T) {
			src, ok := fixtures[tc.ID]
			if !ok {
				t.Fatalf("missing Go conformance fixture for Lean 4 case %q (%s)", tc.ID, tc.Description)
			}
			pkgs := loadOwnershipConformancePkg(t, src)
			g, err := checker.Analyze([]*analysis.Analyzer{Analyzer}, pkgs, nil)
			if err != nil {
				t.Fatalf("Analyze(%s): %v", tc.ID, err)
			}
			var msgs []string
			for _, act := range g.Roots {
				for _, d := range act.Diagnostics {
					msgs = append(msgs, d.Message)
				}
			}
			if tc.ExpectClean {
				if len(msgs) != 0 {
					t.Fatalf("case %q expected clean analysis, got diagnostics: %v", tc.ID, msgs)
				}
			} else {
				found := false
				for _, m := range msgs {
					if strings.Contains(m, tc.ExpectedCode) {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("case %q expected diagnostic containing %q, got: %v", tc.ID, tc.ExpectedCode, msgs)
				}
			}
		})
	}
	if ran != len(fixtures) {
		t.Fatalf("conformance fixture mismatch: ran %d Lean cases, have %d local fixtures", ran, len(fixtures))
	}
}
