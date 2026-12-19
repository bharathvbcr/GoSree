package concurrentcontracts

import "go/types"

// pointerShareable lists standard-library named types whose pointer (*T) is
// documented safe for concurrent use by multiple goroutines.
var pointerShareable = map[string]bool{
	"sync.Mutex":          true,
	"sync.RWMutex":        true,
	"sync.WaitGroup":      true,
	"sync.Once":           true,
	"sync.Cond":           true,
	"sync.Map":            true,
	"sync.Pool":           true,
	"sync/atomic.Bool":    true,
	"sync/atomic.Int32":   true,
	"sync/atomic.Int64":   true,
	"sync/atomic.Uint32":  true,
	"sync/atomic.Uint64":  true,
	"sync/atomic.Uintptr": true,
	"sync/atomic.Pointer": true,
	"sync/atomic.Value":   true,
	"testing.T":           true,
	"testing.B":           true,
	"testing.F":           true,
	"time.Location":       true,
	"regexp.Regexp":       true,
	"log.Logger":          true,
	"log/slog.Logger":     true,
}

// valueShareable lists standard-library named types whose value (T) is
// documented safe for concurrent use by multiple goroutines.
var valueShareable = map[string]bool{
	"testing.TB":         true,
	"context.Context":    true,
	"context.CancelFunc": true,
	"error":              true,
	"time.Time":          true,
	"reflect.Type":       true,
	"net.Listener":       true,
}

func qualifiedTypeName(t types.Type) string {
	n, ok := types.Unalias(t).(*types.Named)
	if !ok {
		return ""
	}
	obj := n.Origin().Obj()
	if obj.Pkg() == nil {
		return obj.Name()
	}
	return obj.Pkg().Path() + "." + obj.Name()
}

// shareableClassifier caches whether a Go type is safe to share across
// goroutines without external synchronization.
type shareableClassifier struct {
	memo map[types.Type]bool
}

func newShareableClassifier() *shareableClassifier {
	return &shareableClassifier{memo: make(map[types.Type]bool)}
}

func (c *shareableClassifier) shareable(t types.Type) bool {
	if t == nil {
		return true
	}
	if v, ok := c.memo[t]; ok {
		return v
	}
	// Guard against recursive types.
	c.memo[t] = false
	v := c.compute(t)
	c.memo[t] = v
	return v
}

func (c *shareableClassifier) compute(t types.Type) bool {
	t = types.Unalias(t)
	if name := qualifiedTypeName(t); name != "" && valueShareable[name] {
		return true
	}
	switch u := t.Underlying().(type) {
	case *types.Basic:
		return u.Kind() != types.UnsafePointer
	case *types.Pointer:
		elem := types.Unalias(u.Elem())
		return pointerShareable[qualifiedTypeName(elem)]
	case *types.Chan:
		return true
	case *types.Struct:
		for i := range u.NumFields() {
			if !c.shareable(u.Field(i).Type()) {
				return false
			}
		}
		return true
	case *types.Array:
		return c.shareable(u.Elem())
	case *types.Tuple:
		for i := range u.Len() {
			if !c.shareable(u.At(i).Type()) {
				return false
			}
		}
		return true
	}
	return false
}

// isReferenceType reports whether a value of type t directly references
// mutable heap state (pointer, map, slice, or non-shareable interface).
func (c *shareableClassifier) isReferenceType(t types.Type) bool {
	if t == nil || c.shareable(t) {
		return false
	}
	switch types.Unalias(t).Underlying().(type) {
	case *types.Pointer, *types.Map, *types.Slice, *types.Interface:
		return true
	}
	return false
}

// isSelfSynchronizing reports whether t is a pointer to a struct (or a struct)
// that directly contains a sync or sync/atomic synchronization primitive (such
// as sync.Mutex, sync.RWMutex, or sync/atomic.Uint64), indicating a
// self-synchronizing or long-lived service struct rather than a plain data
// snapshot.
func isSelfSynchronizing(t types.Type) bool {
	if t == nil {
		return false
	}
	t = types.Unalias(t)
	if p, ok := t.Underlying().(*types.Pointer); ok {
		t = types.Unalias(p.Elem())
	}
	st, ok := t.Underlying().(*types.Struct)
	if !ok {
		return false
	}
	for i := range st.NumFields() {
		ft := types.Unalias(st.Field(i).Type())
		if p, ok := ft.Underlying().(*types.Pointer); ok {
			ft = types.Unalias(p.Elem())
		}
		if name := qualifiedTypeName(ft); pointerShareable[name] {
			switch name {
			case "sync.Mutex", "sync.RWMutex", "sync.Once", "sync.Cond", "sync.Map",
				"sync/atomic.Bool", "sync/atomic.Int32", "sync/atomic.Int64",
				"sync/atomic.Uint32", "sync/atomic.Uint64", "sync/atomic.Uintptr",
				"sync/atomic.Pointer", "sync/atomic.Value":
				return true
			}
		}
	}
	return false
}
