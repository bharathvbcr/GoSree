// Package spawners holds the shared catalog of functions known to run a callback (and optional
// payload arguments) on another goroutine, together with the SSA call matcher used by both
// passes/ownership and passes/borrow.
package spawners

import (
	"go/types"
	"sort"

	"golang.org/x/tools/go/ssa"
)

// Spec describes a function that runs one of its arguments on another goroutine.
type Spec struct {
	// CallbackArg indexes the call's SSA arguments; a static method call's receiver is argument 0.
	CallbackArg int
	// PayloadArgs indexes additional SSA arguments handed to the callback on the other goroutine.
	PayloadArgs []int
	// Repeated says the callback may run many times, concurrently with itself (an HTTP handler).
	// It never owns what it captured and never hands anything back.
	Repeated bool
	// HandlerMethod, when non-empty, says the callback argument is a handler interface value
	// (e.g. http.Handler, slog.Handler, expvar.Var) whose named method runs on other goroutines.
	HandlerMethod string
	// Boxed says the callback argument has an interface type (such as any in runtime.SetFinalizer)
	// and should be unwrapped through *ssa.MakeInterface / *ssa.ChangeType.
	Boxed bool
	// SkipNil says a nil callback argument (such as runtime.SetFinalizer(obj, nil)) clears rather
	// than spawns a callback and is therefore not a spawn site.
	SkipNil bool
	// Wait is the receiver method that returns only after every callback started on the same
	// receiver has returned, or "".
	Wait string
	// MinGo is the Go release that introduced this standard-library symbol (e.g. "go1.25"), or ""
	// for symbols present in all supported Go versions or third-party packages. Future
	// standard-library additions must set MinGo so analysis on older local Go toolchains skips
	// unavailable symbols cleanly.
	MinGo string
	// Optional marks a third-party symbol added in a newer module version (such as
	// (*golang.org/x/sync/errgroup.Group).TryGo) that may legitimately be absent when analyzing an
	// older version of that module. Standard-library entries must never set Optional.
	Optional bool
}

// Entry pairs a spawner's types.Func FullName with its Spec.
type Entry struct {
	Name string
	Spec Spec
}

// Match is a matched SSA spawner call with its callback and payload values extracted.
type Match struct {
	Name           string
	Spec           Spec
	Callback       ssa.Value   // unwrapped when Spec.Boxed is true
	RawCallback    ssa.Value   // the raw argument at Spec.CallbackArg
	Payloads       []ssa.Value // values at Spec.PayloadArgs
	PayloadIndices []int       // SSA argument indices corresponding to Payloads
}

// HasArg reports whether SSA argument index idx is the callback or a payload of this match.
func (m Match) HasArg(idx int) bool {
	if idx == m.Spec.CallbackArg {
		return true
	}
	for _, p := range m.PayloadIndices {
		if p == idx {
			return true
		}
	}
	return false
}

// table lists the functions known to run a callback on another goroutine, by types.Func.Origin()
// FullName. A function that runs its callback before returning (sync.Once.Do, testing.T.Run without
// Parallel, slices.SortFunc) is not listed: it is an ordinary call. Listing is an assumption about
// the callee, like the type overrides in internal/kinds.
var table = map[string]Spec{
	"time.AfterFunc":                            {CallbackArg: 1},
	"context.AfterFunc":                         {CallbackArg: 1, MinGo: "go1.21"},
	"(*sync.WaitGroup).Go":                      {CallbackArg: 1, Wait: "(*sync.WaitGroup).Wait", MinGo: "go1.25"},
	"(*golang.org/x/sync/errgroup.Group).Go":    {CallbackArg: 1, Wait: "(*golang.org/x/sync/errgroup.Group).Wait"},
	"(*golang.org/x/sync/errgroup.Group).TryGo": {CallbackArg: 1, Wait: "(*golang.org/x/sync/errgroup.Group).Wait", Optional: true},
	"(*testing.B).RunParallel":                  {CallbackArg: 1, Repeated: true},
	"net/http.HandleFunc":                       {CallbackArg: 1, Repeated: true},
	"(*net/http.ServeMux).HandleFunc":           {CallbackArg: 2, Repeated: true},
	"net/http.Handle":                           {CallbackArg: 1, Repeated: true, HandlerMethod: "ServeHTTP"},
	"(*net/http.ServeMux).Handle":               {CallbackArg: 2, Repeated: true, HandlerMethod: "ServeHTTP"},
	"expvar.Publish":                            {CallbackArg: 1, Repeated: true, HandlerMethod: "String"},
	"log/slog.New":                              {CallbackArg: 0, Repeated: true, HandlerMethod: "Handle", MinGo: "go1.21"},
	"runtime.AddCleanup":                        {CallbackArg: 1, PayloadArgs: []int{2}, MinGo: "go1.24"},
	"runtime.SetFinalizer":                      {CallbackArg: 1, Boxed: true, SkipNil: true},
}

// Entries returns all registered spawners, sorted by FullName.
func Entries() []Entry {
	out := make([]Entry, 0, len(table))
	for name, spec := range table {
		out = append(out, Entry{Name: name, Spec: spec})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Count returns the number of registered spawners.
func Count() int {
	return len(table)
}

// Lookup returns the Spec registered under fullName, if any.
func Lookup(fullName string) (Spec, bool) {
	spec, ok := table[fullName]
	return spec, ok
}

// LookupFunc resolves fn via fn.Origin().FullName() and returns its registered Spec, if any.
func LookupFunc(fn *types.Func) (string, Spec, bool) {
	if fn == nil {
		return "", Spec{}, false
	}
	name := fn.Origin().FullName()
	spec, ok := table[name]
	return name, spec, ok
}

// UnwrapBoxed strips wrapping *ssa.MakeInterface and *ssa.ChangeType conversions from v.
// Every iteration moves to an operand defined strictly earlier in SSA, so the loop terminates.
func UnwrapBoxed(v ssa.Value) ssa.Value {
	for v != nil {
		switch x := v.(type) {
		case *ssa.MakeInterface:
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		default:
			return v
		}
	}
	return nil
}

// IsNil reports whether v is a nil constant (possibly boxed in an interface or converted).
func IsNil(v ssa.Value) bool {
	if c, ok := v.(*ssa.Const); ok && c.IsNil() {
		return true
	}
	if u := UnwrapBoxed(v); u != v {
		if c, ok := u.(*ssa.Const); ok && c.IsNil() {
			return true
		}
	}
	return false
}

// MatchCall matches an SSA static call against the spawner registry.
func MatchCall(cc *ssa.CallCommon) (Match, bool) {
	if cc == nil || cc.IsInvoke() {
		return Match{}, false
	}
	callee := cc.StaticCallee()
	if callee == nil {
		return Match{}, false
	}
	if orig := callee.Origin(); orig != nil {
		callee = orig
	}
	obj, ok := callee.Object().(*types.Func)
	if !ok {
		return Match{}, false
	}
	name, spec, ok := LookupFunc(obj)
	if !ok || spec.CallbackArg < 0 || spec.CallbackArg >= len(cc.Args) {
		return Match{}, false
	}
	rawCB := cc.Args[spec.CallbackArg]
	if spec.SkipNil && IsNil(rawCB) {
		return Match{}, false
	}
	cb := rawCB
	if spec.Boxed {
		cb = UnwrapBoxed(rawCB)
	}
	var payloads []ssa.Value
	var payloadIndices []int
	for _, idx := range spec.PayloadArgs {
		if idx >= 0 && idx < len(cc.Args) {
			payloads = append(payloads, cc.Args[idx])
			payloadIndices = append(payloadIndices, idx)
		}
	}
	return Match{
		Name:           name,
		Spec:           spec,
		Callback:       cb,
		RawCallback:    rawCB,
		Payloads:       payloads,
		PayloadIndices: payloadIndices,
	}, true
}
