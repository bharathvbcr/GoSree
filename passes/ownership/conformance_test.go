package ownership_test

import (
	"strings"
	"testing"
)

// TestOwnershipConformance runs the analyzer on one small program per rule: a program that obeys
// the rule must be clean, and one that breaks it must be reported with that rule's code. The
// expectations are hand-written and describe the analyzer, not the Lean specification.
func TestOwnershipConformance(t *testing.T) {
	t.Parallel()
	cases := []struct {
		id   string
		code string // "" means no diagnostics at all
		src  string
	}{
		// Fresh iso value sent on channel and not used afterward.
		{id: "iso_chan_send_valid", code: "", src: `package p
type Buf struct{ X int }
func f(ch chan *Buf) {
	b := &Buf{X: 1}
	ch <- b
}
`},
		// Iso value used after channel send violates SAFE003.
		{id: "iso_chan_send_use_after_move", code: "SAFE003", src: `package p
type Buf struct{ X int }
func f(ch chan *Buf) int {
	b := &Buf{X: 1}
	ch <- b
	return b.X
}
`},
		// Iso value used after goroutine spawn violates SAFE003.
		{id: "iso_spawn_use_after_move", code: "SAFE003", src: `package p
type Buf struct{ X int }
func f() {
	b := &Buf{X: 1}
	go func(x *Buf) { x.X = 2 }(b)
	b.X = 3
}
`},
		// Verified //gosree:imm struct shared across goroutines.
		{id: "imm_struct_share_valid", code: "", src: `package p
//gosree:imm
type Snap struct{ v int }
func f() int {
	s := &Snap{v: 42}
	go func(x *Snap) { _ = x.v }(s)
	return s.v
}
`},
		// Mutating a //gosree:imm struct field violates SAFE005.
		{id: "imm_struct_mutate_rejected", code: "SAFE005", src: `package p
//gosree:imm
type Snap struct{ v int }
func f(s *Snap) {
	s.v = 99
}
`},
		// Accessing //gosree:guarded_by field while holding mutex.
		{id: "mutex_guarded_locked_valid", code: "", src: `package p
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
`},
		// Accessing //gosree:guarded_by field without holding mutex violates SAFE009.
		{id: "mutex_guarded_unlocked_rejected", code: "SAFE009", src: `package p
import "sync"
type Counter struct {
	mu sync.Mutex
	//gosree:guarded_by mu
	n int
}
func (c *Counter) BadInc() {
	c.n++
}
`},
		// Passing second-class borrow to goroutine violates CAP003.
		{id: "borrow_goroutine_escape_rejected", code: "CAP003", src: `package p
import "github.com/bharathvbcr/gosree/cap"
func f(b cap.Mut[int]) {
	go func() {
		*b = 1
	}()
}
`},
		// Publishing fresh value via atomic.Pointer.Store and reading via Load.
		{id: "atomic_pointer_store_load_valid", code: "", src: `package p
import "sync/atomic"
type Cfg struct{ Limit int }
func f(ap *atomic.Pointer[Cfg]) int {
	c := &Cfg{Limit: 10}
	ap.Store(c)
	cur := ap.Load()
	return cur.Limit
}
`},
		// Mutating value after atomic.Pointer.Store violates SAFE003.
		{id: "atomic_pointer_use_after_store_rejected", code: "SAFE003", src: `package p
import "sync/atomic"
type Cfg struct{ Limit int }
func f(ap *atomic.Pointer[Cfg]) {
	c := &Cfg{Limit: 10}
	ap.Store(c)
	c.Limit = 20
}
`},
		// Mutating value returned by atomic.Pointer.Load violates SAFE005.
		{id: "atomic_pointer_mutate_loaded_rejected", code: "SAFE005", src: `package p
import "sync/atomic"
type Cfg struct{ Limit int }
func f(ap *atomic.Pointer[Cfg]) {
	cur := ap.Load()
	cur.Limit = 20
}
`},
		// Publishing fresh value via atomic.Value.Store and reading via Load.
		{id: "atomic_value_store_load_valid", code: "", src: `package p
import "sync/atomic"
type Cfg struct{ Limit int }
func f(av *atomic.Value) int {
	c := &Cfg{Limit: 10}
	av.Store(c)
	cur := av.Load().(*Cfg)
	return cur.Limit
}
`},
		// Using value after atomic.Value.Store violates SAFE003.
		{id: "atomic_value_use_after_store_rejected", code: "SAFE003", src: `package p
import "sync/atomic"
type Cfg struct{ Limit int }
func f(av *atomic.Value) {
	c := &Cfg{Limit: 10}
	av.Store(c)
	c.Limit = 20
}
`},
		// Mutating value returned by atomic.Value.Load violates SAFE005.
		{id: "atomic_value_mutate_loaded_rejected", code: "SAFE005", src: `package p
import "sync/atomic"
type Cfg struct{ Limit int }
func f(av *atomic.Value) {
	cur := av.Load().(*Cfg)
	cur.Limit = 20
}
`},
		// Publishing fresh value via sync.Map.Store and reading via Load.
		{id: "sync_map_store_load_valid", code: "", src: `package p
import "sync"
type Entry struct{ Val int }
func f(m *sync.Map) int {
	e := &Entry{Val: 7}
	m.Store("k", e)
	v, _ := m.Load("k")
	return v.(*Entry).Val
}
`},
		// Using value after sync.Map.Store violates SAFE003.
		{id: "sync_map_use_after_store_rejected", code: "SAFE003", src: `package p
import "sync"
type Entry struct{ Val int }
func f(m *sync.Map) {
	e := &Entry{Val: 7}
	m.Store("k", e)
	e.Val = 8
}
`},
		// Mutating value returned by sync.Map.Load violates SAFE005.
		{id: "sync_map_mutate_loaded_rejected", code: "SAFE005", src: `package p
import "sync"
type Entry struct{ Val int }
func f(m *sync.Map) {
	v, _ := m.Load("k")
	v.(*Entry).Val = 9
}
`},
		// Returning value via sync.Pool.Put and checking out fresh value via Get.
		{id: "sync_pool_put_get_valid", code: "", src: `package p
import "sync"
type Buf struct{ N int }
func f(pool *sync.Pool) *Buf {
	b := &Buf{N: 1}
	pool.Put(b)
	out := pool.Get().(*Buf)
	out.N = 2
	return out
}
`},
		// Using value after sync.Pool.Put violates SAFE003.
		{id: "sync_pool_use_after_put_rejected", code: "SAFE003", src: `package p
import "sync"
type Buf struct{ N int }
func f(pool *sync.Pool) {
	b := &Buf{N: 1}
	pool.Put(b)
	b.N = 2
}
`},
		// Storing fresh value via context.WithValue without subsequent mutation.
		{id: "context_with_value_valid", code: "", src: `package p
import "context"
type ctxKey struct{}
type Meta struct{ Trace int }
func f(ctx context.Context) context.Context {
	m := &Meta{Trace: 1}
	return context.WithValue(ctx, ctxKey{}, m)
}
`},
		// Using value after context.WithValue violates SAFE003.
		{id: "context_with_value_use_after_store_rejected", code: "SAFE003", src: `package p
import "context"
type ctxKey struct{}
type Meta struct{ Trace int }
func f(ctx context.Context) context.Context {
	m := &Meta{Trace: 1}
	out := context.WithValue(ctx, ctxKey{}, m)
	m.Trace = 2
	return out
}
`},
	}
	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			msgs := runOwnershipTempModule(t, tc.src)
			if tc.code == "" {
				if len(msgs) != 0 {
					t.Fatalf("want no diagnostics, got %q", msgs)
				}
				return
			}
			for _, m := range msgs {
				if strings.Contains(m, tc.code) {
					return
				}
			}
			t.Fatalf("want a diagnostic with %s, got %q", tc.code, msgs)
		})
	}
}
