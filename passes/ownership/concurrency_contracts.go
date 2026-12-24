package ownership

import (
	"fmt"
	"go/types"
	"go/version"
	"sort"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/kinds"
)

// multiplicity describes how many times a concurrency boundary may invoke its callback.
type multiplicity int

const (
	// multOneShot: the callback runs at most once unless invalidated (e.g. Timer.Reset).
	multOneShot multiplicity = iota
	// multRepeated: the callback may run many times concurrently with itself (HTTP handlers,
	// Pool.New, slog.Handler.Handle, etc.). It never owns captures and never hands anything back.
	multRepeated
	// multConditional: the callback runs concurrently (repeatedly) only when its body invokes
	// triggerMethod (e.g. (*testing.T).Run when the subtest calls (*testing.T).Parallel).
	multConditional
)

// joinPolicy describes how a one-shot call spawner can hand ownership back to its parent.
type joinPolicy int

const (
	joinNone joinPolicy = iota
	// joinReceiverWait: calling waitMethod on the same receiver joins every callback or
	// field-sink goroutine started on it (errgroup.Group.Go/TryGo, os/exec.Cmd.Start).
	joinReceiverWait
	// joinBalancedWaitGroup: waitMethod on the same receiver joins only when the WaitGroup has no
	// unbalancing operations (no stray Done, no non-positive Add, no escaping uses).
	joinBalancedWaitGroup
	// joinStopIf: checking the boolean result of stopMethod (or the returned stop func) in an if
	// joins on the true branch, provided no invalidator (such as Timer.Reset) was called on it.
	joinStopIf
)

// callSpawnContract declares a function or method that starts a callback or activates struct-field
// sinks on another goroutine.
type callSpawnContract struct {
	// arg indexes the call's SSA arguments (a static method's receiver is 0), or -1 when the call
	// activates struct-field sinks on its receiver instead of taking a callback argument.
	arg int
	// payloadArgs indexes additional SSA arguments handed to the callback on the other goroutine.
	payloadArgs []int
	// mult is the callback's concurrency multiplicity.
	mult multiplicity
	// boxed says the callback argument has an interface type (such as any in runtime.SetFinalizer)
	// and should be unwrapped through *ssa.MakeInterface / *ssa.ChangeType.
	boxed bool
	// skipNil says a nil callback argument (such as runtime.SetFinalizer(obj, nil)) clears rather
	// than spawns a callback and is therefore not a spawn site.
	skipNil bool
	// ifaceEntry names the interface entry point (key in ifaceEntryContracts) when arg is an
	// interface value rather than a plain function.
	ifaceEntry string
	// triggerMethod is the FullName of the method whose invocation inside the callback activates a
	// multConditional spawner (e.g. "(*testing.T).Parallel").
	triggerMethod string
	// invalidators are FullNames of methods on the call's returned handle that invalidate one-shot
	// and stop-if assumptions (e.g. "(*time.Timer).Reset").
	invalidators []string
	// join is the fork-join policy for this spawner.
	join joinPolicy
	// waitMethod is the receiver method FullName that joins callbacks started on the same receiver.
	waitMethod string
	// stopMethod is the handle method FullName whose true return joins via joinStopIf, or "" when
	// the call's return value itself is a stop function (context.AfterFunc).
	stopMethod string
	// activatesFields is the qualified struct type ("pkg/path.Type") whose stored field sinks are
	// moved to a goroutine when this call executes on the receiver (e.g. "os/exec.Cmd").
	activatesFields string
	// handlerOnly marks constructor-style handler registrations (such as log/slog.New) that wire a
	// concurrent handler without immediately starting a goroutine or demanding exclusive ownership
	// of the handler's embedded dependencies: checked for SAFE008, not SAFE002/SAFE004.
	handlerOnly bool
	// minGo is the Go release that introduced this standard-library symbol (e.g. "go1.25"), or ""
	// for symbols present in all supported Go versions or third-party packages.
	minGo string
	// optional marks a third-party symbol added in a newer module version (such as
	// (*golang.org/x/sync/errgroup.Group).TryGo) that may legitimately be absent when analyzing an
	// older version of that module. Standard-library entries must never set optional.
	optional bool
}

// fieldSink declares one struct field whose stored closure, interface, or value crosses to a
// concurrent goroutine.
type fieldSink struct {
	field      string
	mult       multiplicity
	ifaceEntry string
}

// fieldSinkContract groups cohesive concurrent struct-field sinks for a single struct type so
// checking and assumption budgeting operate per type rather than per hook field.
type fieldSinkContract struct {
	pkg         string
	typeName    string
	activatedBy string // "" for immediate callback sinks; method FullName for deferred activation
	minGo       string
	fields      []fieldSink
}

func (c fieldSinkContract) qualifiedType() string {
	return c.pkg + "." + c.typeName
}

// ifaceEntryContract declares the method on an interface type that runs concurrently when a
// concrete value implementing that interface is registered at a concurrency boundary.
type ifaceEntryContract struct {
	pkg        string
	ifaceName  string
	methodName string
	minGo      string
}

// callSpawnContracts is the single source of truth for functions and methods that start callbacks
// or goroutines across a concurrency boundary, keyed by types.Func.Origin().FullName().
// Synchronous callbacks (sort.Slice, slices.SortFunc, sync.Map.Range, sync.Once.Do, iter.Pull) are
// intentionally excluded so they remain ordinary calls.
var callSpawnContracts = map[string]callSpawnContract{
	"time.AfterFunc": {
		arg:          1,
		mult:         multOneShot,
		invalidators: []string{"(*time.Timer).Reset"},
		join:         joinStopIf,
		stopMethod:   "(*time.Timer).Stop",
	},
	"context.AfterFunc": {
		arg:   1,
		mult:  multOneShot,
		join:  joinStopIf,
		minGo: "go1.21",
	},
	"(*sync.WaitGroup).Go": {
		arg:        1,
		mult:       multOneShot,
		join:       joinBalancedWaitGroup,
		waitMethod: "(*sync.WaitGroup).Wait",
		minGo:      "go1.25",
	},
	"(*golang.org/x/sync/errgroup.Group).Go": {
		arg:        1,
		mult:       multOneShot,
		join:       joinReceiverWait,
		waitMethod: "(*golang.org/x/sync/errgroup.Group).Wait",
	},
	"(*golang.org/x/sync/errgroup.Group).TryGo": {
		arg:        1,
		mult:       multOneShot,
		join:       joinReceiverWait,
		waitMethod: "(*golang.org/x/sync/errgroup.Group).Wait",
		optional:   true,
	},
	"net/http.HandleFunc": {
		arg:  1,
		mult: multRepeated,
	},
	"(*net/http.ServeMux).HandleFunc": {
		arg:  2,
		mult: multRepeated,
	},
	"net/http.Handle": {
		arg:        1,
		mult:       multRepeated,
		ifaceEntry: "net/http.Handler",
	},
	"(*net/http.ServeMux).Handle": {
		arg:        2,
		mult:       multRepeated,
		ifaceEntry: "net/http.Handler",
	},
	"runtime.AddCleanup": {
		arg:         1,
		payloadArgs: []int{2},
		mult:        multOneShot,
		minGo:       "go1.24",
	},
	"runtime.SetFinalizer": {
		arg:     1,
		mult:    multOneShot,
		boxed:   true,
		skipNil: true,
	},
	"(*testing.B).RunParallel": {
		arg:  1,
		mult: multRepeated,
	},
	"(*testing.T).Run": {
		arg:           2,
		mult:          multConditional,
		triggerMethod: "(*testing.T).Parallel",
	},
	"log/slog.New": {
		arg:        0,
		mult:       multRepeated,
		ifaceEntry: "log/slog.Handler",
		minGo:      "go1.21",
	},
	"expvar.Publish": {
		arg:        1,
		mult:       multRepeated,
		ifaceEntry: "expvar.Var",
	},
	"(*os/exec.Cmd).Start": {
		arg:             -1,
		mult:            multOneShot,
		join:            joinReceiverWait,
		waitMethod:      "(*os/exec.Cmd).Wait",
		activatesFields: "os/exec.Cmd",
	},
}

// fieldSinkContracts declares struct-field callback and I/O sinks grouped per struct type.
var fieldSinkContracts = []fieldSinkContract{
	{
		pkg:      "net/http",
		typeName: "Server",
		fields: []fieldSink{
			{field: "Handler", mult: multRepeated, ifaceEntry: "net/http.Handler"},
			{field: "ConnState", mult: multRepeated},
		},
	},
	{
		pkg:      "sync",
		typeName: "Pool",
		fields: []fieldSink{
			{field: "New", mult: multRepeated},
		},
	},
	{
		pkg:      "net/http/httptrace",
		typeName: "ClientTrace",
		fields: []fieldSink{
			{field: "GetConn", mult: multRepeated},
			{field: "GotConn", mult: multRepeated},
			{field: "PutIdleConn", mult: multRepeated},
			{field: "GotFirstResponseByte", mult: multRepeated},
			{field: "Got100Continue", mult: multRepeated},
			{field: "Got1xxResponse", mult: multRepeated},
			{field: "DNSStart", mult: multRepeated},
			{field: "DNSDone", mult: multRepeated},
			{field: "ConnectStart", mult: multRepeated},
			{field: "ConnectDone", mult: multRepeated},
			{field: "TLSHandshakeStart", mult: multRepeated},
			{field: "TLSHandshakeDone", mult: multRepeated},
			{field: "WroteHeaderField", mult: multRepeated},
			{field: "WroteHeaders", mult: multRepeated},
			{field: "Wait100Continue", mult: multRepeated},
			{field: "WroteRequest", mult: multRepeated},
		},
	},
	{
		pkg:         "os/exec",
		typeName:    "Cmd",
		activatedBy: "(*os/exec.Cmd).Start",
		fields: []fieldSink{
			{field: "Stdin", mult: multOneShot},
			{field: "Stdout", mult: multOneShot},
			{field: "Stderr", mult: multOneShot},
		},
	},
}

// ifaceEntryContracts declares the concurrent entry-point method for each registered interface.
var ifaceEntryContracts = map[string]ifaceEntryContract{
	"net/http.Handler": {pkg: "net/http", ifaceName: "Handler", methodName: "ServeHTTP"},
	"log/slog.Handler": {pkg: "log/slog", ifaceName: "Handler", methodName: "Handle", minGo: "go1.21"},
	"expvar.Var":       {pkg: "expvar", ifaceName: "Var", methodName: "String"},
}

// fieldSinkIndex indexes fieldSinkContracts by qualified struct type name and field name.
var fieldSinkIndex = func() map[string]map[string]struct {
	contract fieldSinkContract
	sink     fieldSink
} {
	m := map[string]map[string]struct {
		contract fieldSinkContract
		sink     fieldSink
	}{}
	for _, c := range fieldSinkContracts {
		qt := c.qualifiedType()
		if m[qt] == nil {
			m[qt] = map[string]struct {
				contract fieldSinkContract
				sink     fieldSink
			}{}
		}
		for _, f := range c.fields {
			m[qt][f.field] = struct {
				contract fieldSinkContract
				sink     fieldSink
			}{contract: c, sink: f}
		}
	}
	return m
}()

// fieldSinkByType indexes fieldSinkContracts by qualified struct type name.
var fieldSinkByType = func() map[string]fieldSinkContract {
	m := make(map[string]fieldSinkContract, len(fieldSinkContracts))
	for _, c := range fieldSinkContracts {
		m[c.qualifiedType()] = c
	}
	return m
}()

// invalidatorContracts maps an invalidating method FullName (e.g. "(*time.Timer).Reset") to the
// call spawner FullNames it invalidates.
var invalidatorContracts = func() map[string]map[string]bool {
	m := map[string]map[string]bool{}
	for name, c := range callSpawnContracts {
		for _, inv := range c.invalidators {
			if m[inv] == nil {
				m[inv] = map[string]bool{}
			}
			m[inv][name] = true
		}
	}
	return m
}()

// funcFullName returns the canonical (uninstantiated) FullName for fn so generic functions such as
// runtime.AddCleanup[T, S] match their registry entry "runtime.AddCleanup".
func funcFullName(fn *types.Func) string {
	if fn == nil {
		return ""
	}
	return fn.Origin().FullName()
}

// callSpawnContractForObj returns the callSpawnContract for obj, if any.
func callSpawnContractForObj(obj *types.Func) (callSpawnContract, string, bool) {
	if obj == nil {
		return callSpawnContract{}, "", false
	}
	name := funcFullName(obj)
	c, ok := callSpawnContracts[name]
	if !ok {
		return callSpawnContract{}, "", false
	}
	return c, name, true
}

// ifaceMethodFor returns the concurrent entry-point method name for an interface entry key, or "".
func ifaceMethodFor(entry string) string {
	if entry == "" {
		return ""
	}
	return ifaceEntryContracts[entry].methodName
}

// isConcurrentIfaceInvoke reports whether invoking method on a receiver of interface type t is a
// registered concurrent interface entry point (such as slog.Handler.Handle or
// net/http.Handler.ServeHTTP). Delegating to such an embedded interface is safe by contract.
func isConcurrentIfaceInvoke(t types.Type, method string) bool {
	qn := kinds.QualifiedName(t)
	if qn == "" {
		return false
	}
	ic, ok := ifaceEntryContracts[qn]
	return ok && ic.methodName == method
}

// fieldSinkMatch describes a matched store into a registered struct-field sink.
type fieldSinkMatch struct {
	contract fieldSinkContract
	sink     fieldSink
	via      string // e.g. "net/http.Server.Handler"
}

// lookupFieldSink reports whether addr is a *ssa.FieldAddr pointing to a registered struct-field
// sink.
func lookupFieldSink(addr ssa.Value) (fieldSinkMatch, bool) {
	fa, ok := addr.(*ssa.FieldAddr)
	if !ok {
		return fieldSinkMatch{}, false
	}
	ptr, ok := fa.X.Type().Underlying().(*types.Pointer)
	if !ok {
		return fieldSinkMatch{}, false
	}
	qt := kinds.QualifiedName(ptr.Elem())
	if qt == "" {
		return fieldSinkMatch{}, false
	}
	fields := fieldSinkIndex[qt]
	if fields == nil {
		return fieldSinkMatch{}, false
	}
	st, ok := ptr.Elem().Underlying().(*types.Struct)
	if !ok || fa.Field < 0 || fa.Field >= st.NumFields() {
		return fieldSinkMatch{}, false
	}
	fname := st.Field(fa.Field).Name()
	entry, ok := fields[fname]
	if !ok {
		return fieldSinkMatch{}, false
	}
	return fieldSinkMatch{
		contract: entry.contract,
		sink:     entry.sink,
		via:      qt + "." + fname,
	}, true
}

// concurrencyContractCallEntries returns every function/method FullName referenced by the
// concurrency contract registry along with its version-gating metadata, sorted and deduplicated.
func concurrencyContractCallEntries() []callTableEntry {
	seen := map[string]callTableEntry{}
	add := func(name, minGo string, optional bool) {
		if name == "" {
			return
		}
		cur, ok := seen[name]
		if !ok {
			seen[name] = callTableEntry{name: name, minGo: minGo, optional: optional}
			return
		}
		// Keep the stricter requirement when a symbol is referenced by multiple contracts
		// (e.g. errgroup.Group.Wait referenced by both required Go and optional TryGo).
		if cur.optional && !optional {
			cur.optional = false
		}
		if cur.minGo != "" {
			if minGo == "" || (version.IsValid(cur.minGo) && version.IsValid(minGo) && version.Compare(minGo, cur.minGo) < 0) {
				cur.minGo = minGo
			}
		}
		seen[name] = cur
	}
	for name, c := range callSpawnContracts {
		add(name, c.minGo, c.optional)
		add(c.waitMethod, c.minGo, c.optional)
		add(c.stopMethod, c.minGo, c.optional)
		add(c.triggerMethod, c.minGo, c.optional)
		for _, inv := range c.invalidators {
			add(inv, c.minGo, c.optional)
		}
	}
	for _, c := range fieldSinkContracts {
		add(c.activatedBy, c.minGo, false)
	}
	out := make([]callTableEntry, 0, len(seen))
	for _, e := range seen {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

// concurrencyContractPackages returns every package path referenced by struct-field sinks and
// interface entry points in the registry (in addition to call names).
func concurrencyContractPackages() []string {
	seen := map[string]bool{}
	for _, c := range fieldSinkContracts {
		seen[c.pkg] = true
	}
	for _, ic := range ifaceEntryContracts {
		seen[ic.pkg] = true
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// checkConcurrencyContracts validates all struct-field sinks and interface entry points belonging
// to pkg against go/types so upstream field or method renames fail TestCallTablesResolve.
func checkConcurrencyContracts(pkg *types.Package) error {
	return checkConcurrencyContractsAt(pkg, pkg.GoVersion())
}

// checkConcurrencyContractsAt is like checkConcurrencyContracts but uses goVer as the package's
// Go version when deciding whether to skip entries introduced in newer Go releases.
func checkConcurrencyContractsAt(pkg *types.Package, goVer string) error {
	for _, c := range fieldSinkContracts {
		if c.pkg != pkg.Path() {
			continue
		}
		skip, err := kinds.SkipForGoVersion(goVer, c.minGo)
		if err != nil {
			return fmt.Errorf("concurrency contract %s.%s: %w", c.pkg, c.typeName, err)
		}
		if skip {
			continue
		}
		tn, ok := pkg.Scope().Lookup(c.typeName).(*types.TypeName)
		if !ok {
			return fmt.Errorf("concurrency contract: package %s has no type %s", pkg.Path(), c.typeName)
		}
		st, ok := tn.Type().Underlying().(*types.Struct)
		if !ok {
			return fmt.Errorf("concurrency contract: %s.%s is not a struct", pkg.Path(), c.typeName)
		}
		fieldNames := make(map[string]bool, st.NumFields())
		for i := range st.NumFields() {
			fieldNames[st.Field(i).Name()] = true
		}
		for _, f := range c.fields {
			if !fieldNames[f.field] {
				return fmt.Errorf("concurrency contract: %s.%s has no field %s", pkg.Path(), c.typeName, f.field)
			}
			if f.ifaceEntry != "" {
				if _, ok := ifaceEntryContracts[f.ifaceEntry]; !ok {
					return fmt.Errorf("concurrency contract: %s.%s.%s references unknown interface entry %s", pkg.Path(), c.typeName, f.field, f.ifaceEntry)
				}
			}
		}
	}
	for key, ic := range ifaceEntryContracts {
		if ic.pkg != pkg.Path() {
			continue
		}
		skip, err := kinds.SkipForGoVersion(goVer, ic.minGo)
		if err != nil {
			return fmt.Errorf("concurrency contract %s: %w", key, err)
		}
		if skip {
			continue
		}
		tn, ok := pkg.Scope().Lookup(ic.ifaceName).(*types.TypeName)
		if !ok {
			return fmt.Errorf("concurrency contract: package %s has no interface %s (entry %s)", pkg.Path(), ic.ifaceName, key)
		}
		iface, ok := tn.Type().Underlying().(*types.Interface)
		if !ok {
			return fmt.Errorf("concurrency contract: %s.%s is not an interface", pkg.Path(), ic.ifaceName)
		}
		found := false
		for i := range iface.NumMethods() {
			if iface.Method(i).Name() == ic.methodName {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("concurrency contract: interface %s.%s has no method %s", pkg.Path(), ic.ifaceName, ic.methodName)
		}
	}
	for name, c := range callSpawnContracts {
		if c.ifaceEntry != "" {
			if _, ok := ifaceEntryContracts[c.ifaceEntry]; !ok {
				return fmt.Errorf("concurrency contract: %s references unknown interface entry %s", name, c.ifaceEntry)
			}
		}
		if c.activatesFields != "" {
			if _, ok := fieldSinkByType[c.activatesFields]; !ok {
				return fmt.Errorf("concurrency contract: %s references unknown field sink type %s", name, c.activatesFields)
			}
		}
	}
	return nil
}

// concurrencyContractAssumptions returns the number of concurrency boundary assumptions counted
// toward overrideBudget: each call spawner plus each grouped struct-field sink type.
func concurrencyContractAssumptions() int {
	return len(callSpawnContracts) + len(fieldSinkContracts)
}
