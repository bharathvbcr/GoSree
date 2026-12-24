package ownership

import (
	"fmt"
	"go/token"
	"go/types"
	"slices"
	"sort"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/ssautil"
)

// capContract specifies the ownership/capability transfer contract of a standard-library
// concurrent container or context boundary (Featherweight GoSree §3.3 Function Hooks).
// Like lockOps for SAFE009, capContracts define ownership/immutability rules at stdlib
// concurrent container boundaries rather than assuming unchecked callees are safe.
type capContract struct {
	// publishArgs lists SSA argument indices (receiver is 0) whose non-shareable payload is
	// published or moved into a shared concurrent container (`Iso` consumed -> SAFE002/SAFE003/SAFE004/CAP003).
	publishArgs []int
	// what describes the capability transfer in diagnostics.
	what string
	// freshResult says result 0 transfers unique `Iso` ownership out of the container to the
	// caller (e.g. (*sync.Pool).Get), analogous to receiving from a channel (`<-ch`).
	freshResult bool
	// sharedReadOnlyLoad says result 0 yields shared published memory (`\imm` read-only capability,
	// e.g. (*sync/atomic.Pointer[T]).Load, (*sync/atomic.Value).Load, (*sync.Map).Load): reading is
	// safe, while unguarded writes through non-shareable memory rooted at the loaded value violate SAFE005.
	sharedReadOnlyLoad bool
	// freezesToImm says every read path out of this container enforces read-only `\imm` capability
	// (SAFE005), so referencing a proven init-only immutable package variable inside the published
	// value cannot race with readers or other goroutines.
	freezesToImm bool
	// shareableResults lists result indices whose returned values are proven safe to share across
	// goroutines by the standard-library constructor's contract (e.g. context.Background,
	// context.WithCancel, net.Listen), replacing blanket type-name overrides.
	shareableResults []int
	// displayName is the human-readable function/method name in diagnostics.
	displayName string
}

func (c capContract) isShareableResult(idx int) bool {
	return slices.Contains(c.shareableResults, idx)
}

var capContracts = map[string]capContract{
	"(*sync/atomic.Pointer[T]).Store": {
		publishArgs:  []int{1},
		what:         "published via (*sync/atomic.Pointer).Store",
		freezesToImm: true,
		displayName:  "(*sync/atomic.Pointer).Store",
	},
	"(*sync/atomic.Pointer[T]).Swap": {
		publishArgs:        []int{1},
		what:               "published via (*sync/atomic.Pointer).Swap",
		sharedReadOnlyLoad: true,
		freezesToImm:       true,
		displayName:        "(*sync/atomic.Pointer).Swap",
	},
	"(*sync/atomic.Pointer[T]).CompareAndSwap": {
		publishArgs:  []int{2},
		what:         "published via (*sync/atomic.Pointer).CompareAndSwap",
		freezesToImm: true,
		displayName:  "(*sync/atomic.Pointer).CompareAndSwap",
	},
	"(*sync/atomic.Pointer[T]).Load": {
		sharedReadOnlyLoad: true,
		displayName:        "(*sync/atomic.Pointer).Load",
	},
	"(*sync/atomic.Value).Store": {
		publishArgs:  []int{1},
		what:         "published via (*sync/atomic.Value).Store",
		freezesToImm: true,
		displayName:  "(*sync/atomic.Value).Store",
	},
	"(*sync/atomic.Value).Swap": {
		publishArgs:        []int{1},
		what:               "published via (*sync/atomic.Value).Swap",
		sharedReadOnlyLoad: true,
		freezesToImm:       true,
		displayName:        "(*sync/atomic.Value).Swap",
	},
	"(*sync/atomic.Value).CompareAndSwap": {
		publishArgs:  []int{2},
		what:         "published via (*sync/atomic.Value).CompareAndSwap",
		freezesToImm: true,
		displayName:  "(*sync/atomic.Value).CompareAndSwap",
	},
	"(*sync/atomic.Value).Load": {
		sharedReadOnlyLoad: true,
		displayName:        "(*sync/atomic.Value).Load",
	},
	"(*sync.Map).Store": {
		publishArgs: []int{1, 2},
		what:        "published via (*sync.Map).Store",
		displayName: "(*sync.Map).Store",
	},
	"(*sync.Map).Load": {
		sharedReadOnlyLoad: true,
		displayName:        "(*sync.Map).Load",
	},
	"(*sync.Map).LoadAndDelete": {
		sharedReadOnlyLoad: true,
		displayName:        "(*sync.Map).LoadAndDelete",
	},
	"(*sync.Map).LoadOrStore": {
		publishArgs:        []int{1, 2},
		what:               "published via (*sync.Map).LoadOrStore",
		sharedReadOnlyLoad: true,
		displayName:        "(*sync.Map).LoadOrStore",
	},
	"(*sync.Map).Swap": {
		publishArgs:        []int{1, 2},
		what:               "published via (*sync.Map).Swap",
		sharedReadOnlyLoad: true,
		displayName:        "(*sync.Map).Swap",
	},
	"(*sync.Map).CompareAndSwap": {
		publishArgs: []int{3},
		what:        "published via (*sync.Map).CompareAndSwap",
		displayName: "(*sync.Map).CompareAndSwap",
	},
	"(*sync.Pool).Put": {
		publishArgs: []int{1},
		what:        "returned to (*sync.Pool).Put",
		displayName: "(*sync.Pool).Put",
	},
	"(*sync.Pool).Get": {
		freshResult: true,
		displayName: "(*sync.Pool).Get",
	},
	"context.Background": {
		shareableResults: []int{0},
		displayName:      "context.Background",
	},
	"context.TODO": {
		shareableResults: []int{0},
		displayName:      "context.TODO",
	},
	"context.WithCancel": {
		shareableResults: []int{0, 1},
		displayName:      "context.WithCancel",
	},
	"context.WithCancelCause": {
		shareableResults: []int{0, 1},
		displayName:      "context.WithCancelCause",
	},
	"context.WithTimeout": {
		shareableResults: []int{0, 1},
		displayName:      "context.WithTimeout",
	},
	"context.WithTimeoutCause": {
		shareableResults: []int{0, 1},
		displayName:      "context.WithTimeoutCause",
	},
	"context.WithDeadline": {
		shareableResults: []int{0, 1},
		displayName:      "context.WithDeadline",
	},
	"context.WithDeadlineCause": {
		shareableResults: []int{0, 1},
		displayName:      "context.WithDeadlineCause",
	},
	"context.WithoutCancel": {
		shareableResults: []int{0},
		displayName:      "context.WithoutCancel",
	},
	"context.WithValue": {
		publishArgs:      []int{1, 2},
		what:             "stored in shared context.Context via context.WithValue",
		shareableResults: []int{0},
		displayName:      "context.WithValue",
	},
	"net.Listen": {
		shareableResults: []int{0},
		displayName:      "net.Listen",
	},
	"(*net.ListenConfig).Listen": {
		shareableResults: []int{0},
		displayName:      "(*net.ListenConfig).Listen",
	},
	"net.FileListener": {
		shareableResults: []int{0},
		displayName:      "net.FileListener",
	},
}

// isProvenShareable reports whether v is safe to share across goroutines either by its static
// type (Classifier.Shareable) or by explicit provenance: a constant/nil value, a result of a
// standard-library constructor with a shareableResults contract (such as context.Background,
// context.WithCancel, or net.Listen), a conversion/boxing of a proven-shareable value (such as a
// //gosree:imm concrete type boxed into context.Context or net.Listener), or a Phi whose edges
// are all proven shareable.
func isProvenShareable(st *state, v ssa.Value) bool {
	return isProvenShareableSeen(st, v, nil)
}

func isProvenShareableSeen(st *state, v ssa.Value, seen map[ssa.Value]bool) bool {
	if v == nil {
		return false
	}
	switch x := v.(type) {
	case *ssa.Const:
		return true
	case *ssa.MakeInterface:
		// Boxing a value into an interface (even a shareable interface like error) is only
		// shareable if the boxed concrete value itself is proven shareable.
		return isProvenShareableSeen(st, x.X, seen)
	case *ssa.ChangeInterface:
		if isProvenShareableSeen(st, x.X, seen) {
			return true
		}
	case *ssa.ChangeType:
		if isProvenShareableSeen(st, x.X, seen) {
			return true
		}
	case *ssa.Call:
		cc := x.Common()
		if !cc.IsInvoke() && cc.Signature().Results().Len() == 1 {
			if callee := cc.StaticCallee(); callee != nil {
				if c, ok := capContractFor(callee); ok && c.isShareableResult(0) {
					return true
				}
			}
		}
	case *ssa.Extract:
		if call, ok := x.Tuple.(*ssa.Call); ok {
			cc := call.Common()
			if !cc.IsInvoke() {
				if callee := cc.StaticCallee(); callee != nil {
					if c, ok := capContractFor(callee); ok && c.isShareableResult(x.Index) {
						return true
					}
				}
			}
		}
	case *ssa.Phi:
		if len(x.Edges) > 0 {
			if seen == nil {
				seen = map[ssa.Value]bool{}
			}
			if seen[x] {
				return true
			}
			seen[x] = true
			allShareable := true
			for _, e := range x.Edges {
				if !isProvenShareableSeen(st, e, seen) {
					allShareable = false
					break
				}
			}
			if allShareable {
				return true
			}
		}
	}
	return st != nil && st.cls != nil && st.cls.Shareable(v.Type())
}

// bodylessContract specifies the verified ownership/mutation capability contract of a bodyless
// runtime, assembly, syscall, or //go:linkname function whose body SSA cannot inspect.
// Unlike internal/kinds/funcs.go (manual overrides for Go-bodied functions), this table is
// strictly restricted to runtime/assembly/linkname stubs and is verified against the toolchain
// via kinds.Resolve and kinds.Params.
type bodylessContract struct {
	Leaks  []bool
	Writes []bool
	Fresh  bool
	Why    string
}

var bodylessContracts = map[string]bodylessContract{
	// sync/atomic assembly stubs: synchronized atomic operations do not retain addr and are not
	// unsynchronized writes; pointer-storing variants publish the stored pointer argument.
	"sync/atomic.LoadInt32":             {Leaks: []bool{false}, Writes: []bool{false}, Fresh: true, Why: "atomic load reads scalar without retaining addr"},
	"sync/atomic.LoadInt64":             {Leaks: []bool{false}, Writes: []bool{false}, Fresh: true, Why: "atomic load reads scalar without retaining addr"},
	"sync/atomic.LoadUint32":            {Leaks: []bool{false}, Writes: []bool{false}, Fresh: true, Why: "atomic load reads scalar without retaining addr"},
	"sync/atomic.LoadUint64":            {Leaks: []bool{false}, Writes: []bool{false}, Fresh: true, Why: "atomic load reads scalar without retaining addr"},
	"sync/atomic.LoadUintptr":           {Leaks: []bool{false}, Writes: []bool{false}, Fresh: true, Why: "atomic load reads scalar without retaining addr"},
	"sync/atomic.LoadPointer":           {Leaks: []bool{false}, Writes: []bool{false}, Fresh: false, Why: "atomic pointer load does not retain addr; loaded pointer may be shared"},
	"sync/atomic.StoreInt32":            {Leaks: []bool{false, false}, Writes: []bool{false, false}, Why: "synchronized atomic scalar store"},
	"sync/atomic.StoreInt64":            {Leaks: []bool{false, false}, Writes: []bool{false, false}, Why: "synchronized atomic scalar store"},
	"sync/atomic.StoreUint32":           {Leaks: []bool{false, false}, Writes: []bool{false, false}, Why: "synchronized atomic scalar store"},
	"sync/atomic.StoreUint64":           {Leaks: []bool{false, false}, Writes: []bool{false, false}, Why: "synchronized atomic scalar store"},
	"sync/atomic.StoreUintptr":          {Leaks: []bool{false, false}, Writes: []bool{false, false}, Why: "synchronized atomic scalar store"},
	"sync/atomic.StorePointer":          {Leaks: []bool{false, true}, Writes: []bool{false, false}, Why: "synchronized atomic pointer store publishes val"},
	"sync/atomic.AddInt32":              {Leaks: []bool{false, false}, Writes: []bool{false, false}, Fresh: true, Why: "synchronized atomic scalar add"},
	"sync/atomic.AddInt64":              {Leaks: []bool{false, false}, Writes: []bool{false, false}, Fresh: true, Why: "synchronized atomic scalar add"},
	"sync/atomic.AddUint32":             {Leaks: []bool{false, false}, Writes: []bool{false, false}, Fresh: true, Why: "synchronized atomic scalar add"},
	"sync/atomic.AddUint64":             {Leaks: []bool{false, false}, Writes: []bool{false, false}, Fresh: true, Why: "synchronized atomic scalar add"},
	"sync/atomic.AddUintptr":            {Leaks: []bool{false, false}, Writes: []bool{false, false}, Fresh: true, Why: "synchronized atomic scalar add"},
	"sync/atomic.AndInt32":              {Leaks: []bool{false, false}, Writes: []bool{false, false}, Fresh: true, Why: "synchronized atomic scalar and"},
	"sync/atomic.AndInt64":              {Leaks: []bool{false, false}, Writes: []bool{false, false}, Fresh: true, Why: "synchronized atomic scalar and"},
	"sync/atomic.AndUint32":             {Leaks: []bool{false, false}, Writes: []bool{false, false}, Fresh: true, Why: "synchronized atomic scalar and"},
	"sync/atomic.AndUint64":             {Leaks: []bool{false, false}, Writes: []bool{false, false}, Fresh: true, Why: "synchronized atomic scalar and"},
	"sync/atomic.AndUintptr":            {Leaks: []bool{false, false}, Writes: []bool{false, false}, Fresh: true, Why: "synchronized atomic scalar and"},
	"sync/atomic.OrInt32":               {Leaks: []bool{false, false}, Writes: []bool{false, false}, Fresh: true, Why: "synchronized atomic scalar or"},
	"sync/atomic.OrInt64":               {Leaks: []bool{false, false}, Writes: []bool{false, false}, Fresh: true, Why: "synchronized atomic scalar or"},
	"sync/atomic.OrUint32":              {Leaks: []bool{false, false}, Writes: []bool{false, false}, Fresh: true, Why: "synchronized atomic scalar or"},
	"sync/atomic.OrUint64":              {Leaks: []bool{false, false}, Writes: []bool{false, false}, Fresh: true, Why: "synchronized atomic scalar or"},
	"sync/atomic.OrUintptr":             {Leaks: []bool{false, false}, Writes: []bool{false, false}, Fresh: true, Why: "synchronized atomic scalar or"},
	"sync/atomic.SwapInt32":             {Leaks: []bool{false, false}, Writes: []bool{false, false}, Fresh: true, Why: "synchronized atomic scalar swap"},
	"sync/atomic.SwapInt64":             {Leaks: []bool{false, false}, Writes: []bool{false, false}, Fresh: true, Why: "synchronized atomic scalar swap"},
	"sync/atomic.SwapUint32":            {Leaks: []bool{false, false}, Writes: []bool{false, false}, Fresh: true, Why: "synchronized atomic scalar swap"},
	"sync/atomic.SwapUint64":            {Leaks: []bool{false, false}, Writes: []bool{false, false}, Fresh: true, Why: "synchronized atomic scalar swap"},
	"sync/atomic.SwapUintptr":           {Leaks: []bool{false, false}, Writes: []bool{false, false}, Fresh: true, Why: "synchronized atomic scalar swap"},
	"sync/atomic.SwapPointer":           {Leaks: []bool{false, true}, Writes: []bool{false, false}, Fresh: false, Why: "synchronized atomic pointer swap publishes new; old may be shared"},
	"sync/atomic.CompareAndSwapInt32":   {Leaks: []bool{false, false, false}, Writes: []bool{false, false, false}, Fresh: true, Why: "synchronized atomic scalar CAS"},
	"sync/atomic.CompareAndSwapInt64":   {Leaks: []bool{false, false, false}, Writes: []bool{false, false, false}, Fresh: true, Why: "synchronized atomic scalar CAS"},
	"sync/atomic.CompareAndSwapUint32":  {Leaks: []bool{false, false, false}, Writes: []bool{false, false, false}, Fresh: true, Why: "synchronized atomic scalar CAS"},
	"sync/atomic.CompareAndSwapUint64":  {Leaks: []bool{false, false, false}, Writes: []bool{false, false, false}, Fresh: true, Why: "synchronized atomic scalar CAS"},
	"sync/atomic.CompareAndSwapUintptr": {Leaks: []bool{false, false, false}, Writes: []bool{false, false, false}, Fresh: true, Why: "synchronized atomic scalar CAS"},
	"sync/atomic.CompareAndSwapPointer": {Leaks: []bool{false, false, true}, Writes: []bool{false, false, false}, Fresh: true, Why: "synchronized atomic pointer CAS publishes new"},

	// internal/bytealg assembly stubs: pure read-only byte/string scans and fresh buffer allocation.
	"internal/bytealg.IndexByte":       {Leaks: []bool{false, false}, Writes: []bool{false, false}, Fresh: true, Why: "assembly read-only byte scan"},
	"internal/bytealg.IndexByteString": {Leaks: []bool{false, false}, Writes: []bool{false, false}, Fresh: true, Why: "assembly read-only string scan"},
	"internal/bytealg.Compare":         {Leaks: []bool{false, false}, Writes: []bool{false, false}, Fresh: true, Why: "assembly read-only byte slice compare"},
	"internal/bytealg.Count":           {Leaks: []bool{false, false}, Writes: []bool{false, false}, Fresh: true, Why: "assembly read-only byte count"},
	"internal/bytealg.CountString":     {Leaks: []bool{false, false}, Writes: []bool{false, false}, Fresh: true, Why: "assembly read-only string count"},
	"internal/bytealg.Index":           {Leaks: []bool{false, false}, Writes: []bool{false, false}, Fresh: true, Why: "assembly read-only byte slice search"},
	"internal/bytealg.IndexString":     {Leaks: []bool{false, false}, Writes: []bool{false, false}, Fresh: true, Why: "assembly read-only string search"},
	"internal/bytealg.MakeNoZero":      {Leaks: []bool{false}, Writes: []bool{false}, Fresh: true, Why: "runtime allocates fresh unzeroed byte slice"},

	// time //go:linkname runtime stubs.
	"time.Sleep":            {Leaks: []bool{false}, Writes: []bool{false}, Fresh: true, Why: "runtime timer sleep takes scalar duration"},
	"time.newTimer":         {Leaks: []bool{false, false, true, true, true}, Writes: []bool{false, false, false, false, false}, Fresh: true, Why: "runtime allocates fresh Timer; retains callback, arg, and channel pointer"},
	"time.stopTimer":        {Leaks: []bool{false}, Writes: []bool{true}, Fresh: true, Why: "runtime stops Timer without retaining caller pointer"},
	"time.resetTimer":       {Leaks: []bool{false, false, false}, Writes: []bool{true, false, false}, Fresh: true, Why: "runtime resets Timer without retaining caller pointer"},
	"time.now":              {Fresh: true, Why: "runtime clock read returns scalars"},
	"time.runtimeNow":       {Fresh: true, Why: "runtime clock read returns scalars"},
	"time.runtimeNano":      {Fresh: true, Why: "runtime monotonic clock read returns scalar"},
	"time.runtimeIsBubbled": {Fresh: true, Why: "runtime synctest bubble check returns scalar"},

	// sync //go:linkname runtime synchronization primitives.
	"sync.runtime_Semacquire":          {Leaks: []bool{false}, Writes: []bool{false}, Why: "runtime semaphore acquire is a synchronization primitive"},
	"sync.runtime_SemacquireWaitGroup": {Leaks: []bool{false, false}, Writes: []bool{false, false}, Why: "runtime waitgroup semaphore acquire is a synchronization primitive"},
	"sync.runtime_SemacquireRWMutexR":  {Leaks: []bool{false, false, false}, Writes: []bool{false, false, false}, Why: "runtime rwmutex reader semaphore acquire"},
	"sync.runtime_SemacquireRWMutex":   {Leaks: []bool{false, false, false}, Writes: []bool{false, false, false}, Why: "runtime rwmutex writer semaphore acquire"},
	"sync.runtime_Semrelease":          {Leaks: []bool{false, false, false}, Writes: []bool{false, false, false}, Why: "runtime semaphore release is a synchronization primitive"},
	"sync.runtime_notifyListAdd":       {Leaks: []bool{false}, Writes: []bool{false}, Fresh: true, Why: "runtime cond notifyList add"},
	"sync.runtime_notifyListWait":      {Leaks: []bool{false, false}, Writes: []bool{false, false}, Why: "runtime cond notifyList wait"},
	"sync.runtime_notifyListNotifyAll": {Leaks: []bool{false}, Writes: []bool{false}, Why: "runtime cond notifyList notifyAll"},
	"sync.runtime_notifyListNotifyOne": {Leaks: []bool{false}, Writes: []bool{false}, Why: "runtime cond notifyList notifyOne"},
	"sync.runtime_notifyListCheck":     {Leaks: []bool{false}, Writes: []bool{false}, Why: "runtime cond notifyList size check"},
	"sync.runtime_procPin":             {Fresh: true, Why: "runtime P pin returns scalar P id"},
	"sync.runtime_procUnpin":           {Why: "runtime P unpin takes no arguments"},
	"sync.runtime_randn":               {Leaks: []bool{false}, Writes: []bool{false}, Fresh: true, Why: "runtime pseudo-random scalar"},

	// runtime stubs.
	"runtime.Gosched":   {Fresh: true, Why: "yields processor without memory effects"},
	"runtime.GC":        {Fresh: true, Why: "triggers garbage collection without retaining caller pointers"},
	"runtime.KeepAlive": {Leaks: []bool{false}, Writes: []bool{false}, Fresh: true, Why: "compiler liveness marker neither retains nor writes argument"},
}

func bodylessContractFor(fullName string) (*summary, bool) {
	c, ok := bodylessContracts[fullName]
	if !ok {
		return nil, false
	}
	return &summary{
		leakParam:  c.Leaks,
		writeParam: c.Writes,
		fresh:      c.Fresh,
	}, true
}

func bodylessContractNames() []string {
	out := make([]string, 0, len(bodylessContracts))
	for name := range bodylessContracts {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// capMethod says what a call of an interface method could do: under capContracts, or by what a
// method of this package does in its own body.
type capMethod struct {
	known     bool // some entry or method with a contract could stand behind the call
	publishes bool // one that could publishes an argument
	loads     bool // one that could returns memory loaded from a container
}

// capMethodKeys lists the keys of capContracts' method entries by method name.
var capMethodKeys = func() map[string][]string {
	out := map[string][]string{}
	for full := range capContracts {
		if strings.HasPrefix(full, "(") {
			name := full[strings.LastIndex(full, ".")+1:]
			out[name] = append(out[name], full)
		}
	}
	return out
}()

// capMethodFor says what a call of method name on a value of the interface type recv could do. Such
// a call gets its contract through the method of that name on each type the receiver may be
// (evalInterfaceMethodContract): from capContracts, or for a method of this package from what the
// index recorded of its body. A type's method stands behind the interface's only with the same
// signature. So a capContracts entry or a method of this package counts if it has that name and,
// where the two signatures can be compared, that signature; a call nothing counts for has no
// contract whatever its receiver is.
func (st *state) capMethodFor(recv types.Type, name string) capMethod {
	var m capMethod
	var want *types.Signature
	if recv != nil {
		if iface, ok := recv.Underlying().(*types.Interface); ok {
			for i := range iface.NumMethods() {
				if im := iface.Method(i); im.Name() == name {
					want, _ = im.Type().(*types.Signature)
				}
			}
		}
	}
	for _, full := range capMethodKeys[name] {
		if want != nil && !st.capMethodMayHave(full, name, want) {
			continue
		}
		c := capContracts[full]
		m.known = true
		m.publishes = m.publishes || len(c.publishArgs) > 0
		m.loads = m.loads || c.sharedReadOnlyLoad
	}
	if ci := st.contracts; ci != nil {
		for _, fn := range ci.methodsNamed[name] {
			if want != nil && !sameSignature(fn.Signature, want, fn.TypeParams().Len() > 0 || fn.Signature.RecvTypeParams().Len() > 0) {
				continue
			}
			// What the method hands on to a function or method it is given counts as what that
			// one may do: it is not known here.
			if len(ci.directPublish[fn]) > 0 || len(ci.callForwards[fn]) > 0 {
				m.known, m.publishes = true, true
			}
			if ci.directSharedRet[fn] != "" || len(ci.retForwards[fn]) > 0 {
				m.known, m.loads = true, true
			}
		}
	}
	return m
}

// sameSignature reports whether a method with signature have can stand behind an interface method
// with signature want. For a method of a type with a type parameter, whose types depend on the
// instance, only the number of parameters and results is compared.
func sameSignature(have, want *types.Signature, generic bool) bool {
	if generic {
		return have.Params().Len() == want.Params().Len() && have.Results().Len() == want.Results().Len()
	}
	return have.Variadic() == want.Variadic() && types.Identical(have.Params(), want.Params()) && types.Identical(have.Results(), want.Results())
}

// capMethodMayHave reports whether the method that the capContracts key full names may have the
// signature want. It answers no only where it found the method, in a package this one imports,
// and the signatures differ: in the types of parameters and results, or for a method of a type
// with a type parameter, whose types depend on the instance, in their number.
func (st *state) capMethodMayHave(full, name string, want *types.Signature) bool {
	recv := strings.TrimPrefix(full[:strings.LastIndex(full, ")")], "(*")
	generic := strings.Contains(recv, "[")
	if generic {
		recv = recv[:strings.Index(recv, "[")]
	}
	dot := strings.LastIndex(recv, ".")
	if dot < 0 {
		return true
	}
	// Only what this package imports itself is looked at: that list is the same under every
	// driver, where the imports of imported packages are not.
	if st.contracts == nil {
		return true
	}
	pkg := st.contracts.directImports[recv[:dot]]
	if pkg == nil {
		return true
	}
	tn, ok := pkg.Scope().Lookup(recv[dot+1:]).(*types.TypeName)
	if !ok {
		return true
	}
	named, ok := tn.Type().(*types.Named)
	if !ok {
		return true
	}
	for i := range named.NumMethods() {
		meth := named.Method(i)
		if meth.Name() != name {
			continue
		}
		have, ok := meth.Type().(*types.Signature)
		if !ok {
			return true
		}
		return sameSignature(have, want, generic)
	}
	return true
}

func capContractNames() []string {
	out := make([]string, 0, len(capContracts))
	for name := range capContracts {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func isBoundMethodWrapper(fn *ssa.Function) bool {
	return fn != nil && strings.HasPrefix(fn.Synthetic, "bound method wrapper")
}

func isMethodThunk(fn *ssa.Function) bool {
	return fn != nil && (strings.HasPrefix(fn.Synthetic, "thunk") || strings.HasSuffix(fn.Name(), "$thunk"))
}

// methodBehind returns the method a method value's wrapper (g := r.m) or a method expression's
// thunk (g := (*R).m) stands for: the method as declared, for a generic type the one all its
// instances share. It is nil for anything else, and for a method of an interface, which has no
// one function behind it.
//
// What is known of a method is recorded for the method: its summary, what it publishes, the
// calls it is called by. A wrapper has its own parameters (the method's without the receiver,
// which it captures) and a thunk has the method's, so whoever reads the method's facts for one of
// them goes through here and then lines the parameters up.
func methodBehind(fn *ssa.Function) *ssa.Function {
	if !isBoundMethodWrapper(fn) && !isMethodThunk(fn) {
		return nil
	}
	obj, ok := fn.Object().(*types.Func)
	if !ok {
		return nil
	}
	recv := obj.Signature().Recv()
	if recv == nil || types.IsInterface(recv.Type()) {
		return nil
	}
	return fn.Prog.FuncValue(obj.Origin())
}

func canonicalBodyFn(fn *ssa.Function) *ssa.Function {
	if fn != nil && fn.Origin() != nil {
		return fn.Origin()
	}
	return fn
}

func shiftContractPublishArgs(c capContract, shift int) capContract {
	if shift == 0 || len(c.publishArgs) == 0 {
		return c
	}
	shifted := make([]int, 0, len(c.publishArgs))
	for _, idx := range c.publishArgs {
		if idx >= shift {
			shifted = append(shifted, idx-shift)
		}
	}
	c.publishArgs = shifted
	return c
}

func capContractFor(fn *ssa.Function) (capContract, bool) {
	if fn == nil {
		return capContract{}, false
	}
	bound := isBoundMethodWrapper(fn)
	thunk := isMethodThunk(fn)
	if o := fn.Origin(); o != nil {
		fn = o
	}
	obj, ok := fn.Object().(*types.Func)
	if !ok {
		return capContract{}, false
	}
	if (bound || thunk) && obj.Signature().Recv() != nil && types.IsInterface(obj.Signature().Recv().Type()) {
		return capContract{}, false
	}
	c, ok := capContracts[obj.Origin().FullName()]
	if !ok {
		return capContract{}, false
	}
	if bound {
		c = shiftContractPublishArgs(c, 1)
	}
	return c, true
}

func isCapContractTransferWhat(what string) bool {
	return strings.HasPrefix(what, "published via ") ||
		strings.HasPrefix(what, "returned to ") ||
		strings.HasPrefix(what, "stored in shared ")
}

// unwrapPublishedArg strips interface/type wrappers (`any(x)`) so publishing a shareable value
// (e.g. `sync.Map.Store("k", 1)` or `context.WithValue(ctx, key{}, "id")`) sees the concrete
// shareable payload type rather than the outer `any` interface type. Every wrapper is stripped
// (each step goes to an operand, defined strictly earlier); stopping after 16 left a shareable
// value behind more conversions than that looking like an interface value that is published.
func unwrapPublishedArg(v ssa.Value) ssa.Value {
	for {
		switch x := v.(type) {
		case *ssa.MakeInterface:
			v = x.X
		case *ssa.ChangeInterface:
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		default:
			return v
		}
	}
}

type pubArgSpec struct {
	argIdx             int
	what               string
	freezesToImm       bool
	delegatedToCallers bool
}

type resolvedCallContract struct {
	publishArgs        []pubArgSpec
	freshResult        bool
	sharedReadOnlyLoad bool
	suppressWrite      bool
	displayName        string
	// escapeArgs are the arguments some callee may let escape by something its publish does not
	// account for: a callable or receiver it hands the argument to that has no publishing answer
	// at this call, or something else its body does with it. It is a fact about any one callee,
	// like a publish, and matters for an argument the contract publishes: the publish then does
	// not stand for all that is done with it.
	escapeArgs []int
}

func (rc resolvedCallContract) alsoEscapes(i int) bool { return slices.Contains(rc.escapeArgs, i) }

type indexedCallSite struct {
	caller *ssa.Function
	ins    ssa.CallInstruction
}

type callForwardRule struct {
	targetParam int
	methodName  string
	slot        int
	argParam    int
}

type retForwardRule struct {
	targetParam int
	methodName  string
}

type structFieldKey struct {
	typ   string
	field int
}

// indexedValue is a value stored somewhere, with the function that stores it, and what is known
// of the address the store was made through (for a store to a field, the pointer to the struct):
// the allocations it is, when the address itself says so (addressedAllocs).
type indexedValue struct {
	fn   *ssa.Function
	v    ssa.Value
	addr ssa.Value
}

type allocsCacheEntry struct {
	at      []*ssa.Alloc
	atKnown bool
}

// storedAt is the value v, stored in fn through the address addr.
func storedAt(fn *ssa.Function, v, addr ssa.Value) indexedValue {
	return indexedValue{fn: fn, v: v, addr: addr}
}

// addressedAllocs gives the allocations an address is, where the value itself says so: an
// allocation, a captured variable, a package variable (which is none), and a choice between or a
// conversion of such. ok is false for an address that came from anywhere else, which may be any
// memory of its type.
func addressedAllocs(v ssa.Value, seen map[ssa.Value]bool) (allocs []*ssa.Alloc, ok bool) {
	switch x := v.(type) {
	case *ssa.Alloc:
		return []*ssa.Alloc{x}, true
	case *ssa.Global:
		return nil, true
	case *ssa.FreeVar:
		if cell := cellOfFreeVar(x); cell != nil {
			return []*ssa.Alloc{cell}, true
		}
	case *ssa.ChangeType:
		return addressedAllocs(x.X, seen)
	case *ssa.Phi:
		if seen[x] {
			return nil, true
		}
		seen[x] = true
		for _, e := range x.Edges {
			sub, ok := addressedAllocs(e, seen)
			if !ok {
				return nil, false
			}
			allocs = append(allocs, sub...)
		}
		return allocs, true
	}
	return nil, false
}

// allocsOf resolves and caches addressedAllocs(addr) on contractIndex.
func (ci *contractIndex) allocsOf(addr ssa.Value) allocsCacheEntry {
	if ci != nil && ci.allocsCache != nil {
		if e, ok := ci.allocsCache[addr]; ok {
			return e
		}
	}
	if ci != nil {
		if ci.allocsSeen == nil {
			ci.allocsSeen = map[ssa.Value]bool{}
		} else {
			clear(ci.allocsSeen)
		}
		allocs, ok := addressedAllocs(addr, ci.allocsSeen)
		e := allocsCacheEntry{at: allocs, atKnown: ok}
		if ci.allocsCache == nil {
			ci.allocsCache = map[ssa.Value]allocsCacheEntry{}
		}
		ci.allocsCache[addr] = e
		return e
	}
	allocs, ok := addressedAllocs(addr, map[ssa.Value]bool{})
	return allocsCacheEntry{at: allocs, atKnown: ok}
}

// otherMemory reports whether the store is known to be made to memory other than the allocation
// base. Two allocations are never the same memory, whatever their type.
func (ci *contractIndex) otherMemory(iv indexedValue, base *ssa.Alloc) bool {
	e := ci.allocsOf(iv.addr)
	return e.atKnown && !slices.Contains(e.at, base)
}

func derefStructTypeKey(ptrType types.Type) (string, bool) {
	if ptrType == nil {
		return "", false
	}
	p, ok := ptrType.Underlying().(*types.Pointer)
	if !ok {
		return "", false
	}
	elem := types.Unalias(p.Elem())
	if _, ok := elem.Underlying().(*types.Struct); !ok {
		return "", false
	}
	return types.TypeString(elem, nil), true
}

func structValueTypeKey(valType types.Type) (string, bool) {
	if valType == nil {
		return "", false
	}
	elem := types.Unalias(valType)
	if _, ok := elem.Underlying().(*types.Struct); !ok {
		return "", false
	}
	return types.TypeString(elem, nil), true
}

type contractIndex struct {
	closuresOf        map[*ssa.Function][]*ssa.MakeClosure
	callSitesOf       map[*ssa.Function][]indexedCallSite
	openCallers       map[*ssa.Function]bool
	globalStores      map[*ssa.Global][]ssa.Value
	globalFieldStores map[*ssa.Global]map[int][]ssa.Value
	// globalAddrTaken holds the package variables whose address this package uses for something
	// other than reading or writing the variable through it: stored, passed on, returned
	// (takesAddress). Such a variable can be written where the stores listed for it do not
	// show: var LstatP = &lstat lets another package assign lstat.
	globalAddrTaken   map[*ssa.Global]bool
	structFieldStores map[structFieldKey][]indexedValue
	// structWholeStores holds, by struct type, every struct value stored whole (*p = v): a store
	// to all of its fields at once.
	structWholeStores map[string][]indexedValue
	// funcPointerStores holds every function stored through a pointer that is not itself the
	// variable, field or element it writes (*p = f): the stores that may be to a function
	// variable whose address has gone where it is not read (writtenThroughPointer).
	funcPointerStores []indexedValue
	allocsCache       map[ssa.Value]allocsCacheEntry
	allocsSeen        map[ssa.Value]bool
	callForwards      map[*ssa.Function][]callForwardRule
	retForwards       map[*ssa.Function][]retForwardRule
	directPublish     map[*ssa.Function][]pubArgSpec
	// freePublish holds, for a closure, the captured variables whose value it publishes when it
	// is called, by itself or through a closure it makes and calls. argIdx is the index of the
	// free variable. A call of the closure is a publish of the variable, in the function that
	// made the closure (graph.call).
	freePublish     map[*ssa.Function][]pubArgSpec
	directSharedRet map[*ssa.Function]string
	directFreshRet  map[*ssa.Function]bool
	// retFreshButForwards holds the functions whose every returned value is fresh or the result
	// of one of their retForwards (retFreshness). A function in directFreshRet needs no entry.
	retFreshButForwards map[*ssa.Function]bool
	directImports       map[string]*types.Package
	localNamedTypes     []*types.Named
	boxedTypes          []types.Type

	// structConv links the struct types this package converts between, values or pointers, by
	// type key and in both directions (fieldStores).
	structConv map[string][]string

	// methodsNamed lists this package's methods that have a body, by name: the methods an
	// interface call may reach whose facts this index holds (capMethodFor).
	methodsNamed map[string][]*ssa.Function
}

// fieldStores returns every value stored into the given field of the struct type with key typ, and
// of every struct type this package converts to or from it, directly or through others. A
// conversion between two struct types keeps the fields, so what was stored through the one is read
// through the other, and a pointer converted the same way reaches the same memory from both sides.
func (ci *contractIndex) fieldStores(typ string, field int) []indexedValue {
	if len(ci.structConv[typ]) == 0 {
		return ci.structFieldStores[structFieldKey{typ: typ, field: field}]
	}
	var out []indexedValue
	for _, key := range ci.convertedWith(typ) {
		out = append(out, ci.structFieldStores[structFieldKey{typ: key, field: field}]...)
	}
	return out
}

// wholeStores returns every struct value stored whole as the struct type with key typ or as a
// type this package converts to or from it.
func (ci *contractIndex) wholeStores(typ string) []indexedValue {
	if len(ci.structConv[typ]) == 0 {
		return ci.structWholeStores[typ]
	}
	var out []indexedValue
	for _, key := range ci.convertedWith(typ) {
		out = append(out, ci.structWholeStores[key]...)
	}
	return out
}

// convertedWith returns the struct type with key typ and every struct type this package converts
// to or from it, directly or through others.
func (ci *contractIndex) convertedWith(typ string) []string {
	out := []string{typ}
	seen := map[string]bool{typ: true}
	for i := 0; i < len(out); i++ {
		for _, other := range ci.structConv[out[i]] {
			if !seen[other] {
				seen[other] = true
				out = append(out, other)
			}
		}
	}
	return out
}

func (st *state) buildContractIndex(fns []*ssa.Function) *contractIndex {
	ci := &contractIndex{
		closuresOf:        map[*ssa.Function][]*ssa.MakeClosure{},
		callSitesOf:       map[*ssa.Function][]indexedCallSite{},
		openCallers:       map[*ssa.Function]bool{},
		globalStores:      map[*ssa.Global][]ssa.Value{},
		globalFieldStores: map[*ssa.Global]map[int][]ssa.Value{},
		globalAddrTaken:   map[*ssa.Global]bool{},
		structWholeStores: map[string][]indexedValue{},
		structFieldStores: map[structFieldKey][]indexedValue{},
		structConv:        map[string][]string{},
		callForwards:      map[*ssa.Function][]callForwardRule{},
		retForwards:       map[*ssa.Function][]retForwardRule{},
		directPublish:     map[*ssa.Function][]pubArgSpec{},
		freePublish:       map[*ssa.Function][]pubArgSpec{},
		directSharedRet:   map[*ssa.Function]string{},
		directFreshRet:    map[*ssa.Function]bool{},

		retFreshButForwards: map[*ssa.Function]bool{},
		directImports:       map[string]*types.Package{},
		methodsNamed:        map[string][]*ssa.Function{},
	}
	st.contracts = ci
	if st.pass != nil && st.pass.Pkg != nil {
		for _, imp := range st.pass.Pkg.Imports() {
			ci.directImports[imp.Path()] = imp
		}
		scope := st.pass.Pkg.Scope()
		for _, name := range scope.Names() {
			if tn, ok := scope.Lookup(name).(*types.TypeName); ok {
				if named, ok := types.Unalias(tn.Type()).(*types.Named); ok && named.TypeParams() == nil && !types.IsInterface(named) {
					ci.localNamedTypes = append(ci.localNamedTypes, named)
				}
			}
		}
	}

	addBoxedType := func(t types.Type) {
		if t == nil || types.IsInterface(t) {
			return
		}
		for _, ex := range ci.boxedTypes {
			if types.Identical(ex, t) {
				return
			}
		}
		ci.boxedTypes = append(ci.boxedTypes, t)
	}

	scanFns := fns
	if st.ssa != nil && st.ssa.Pkg != nil {
		if pkgInit := st.ssa.Pkg.Func("init"); pkgInit != nil {
			scanFns = append(append([]*ssa.Function(nil), fns...), pkgInit)
		}
	}

	// wrappers are the method values' wrappers and method expressions' thunks the functions name.
	// Each calls its method, and that call is read below as one of the method's calls.
	var wrappers []*ssa.Function
	// invoked are the names of the methods this package calls through an interface.
	var invoked []string
	var opBuf [8]*ssa.Value
	for _, fn := range scanFns {
		bodyFn := canonicalBodyFn(fn)
		if bodyFn.Parent() == nil && token.IsExported(bodyFn.Name()) && (st.pass == nil || st.pass.Pkg == nil || st.pass.Pkg.Name() != "main") {
			ci.openCallers[bodyFn] = true
		}
		if name := bodyFn.Name(); bodyFn.Signature.Recv() != nil && len(bodyFn.Blocks) > 0 && !slices.Contains(ci.methodsNamed[name], bodyFn) {
			ci.methodsNamed[name] = append(ci.methodsNamed[name], bodyFn)
		}
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			switch x := ins.(type) {
			case *ssa.ChangeType:
				from, okFrom := structValueTypeKey(x.X.Type())
				to, okTo := structValueTypeKey(x.Type())
				if !okFrom || !okTo {
					from, okFrom = derefStructTypeKey(x.X.Type())
					to, okTo = derefStructTypeKey(x.Type())
				}
				if okFrom && okTo && from != to {
					if !slices.Contains(ci.structConv[from], to) {
						ci.structConv[from] = append(ci.structConv[from], to)
						ci.structConv[to] = append(ci.structConv[to], from)
					}
				}
			case *ssa.MakeClosure:
				if mcFn, ok := x.Fn.(*ssa.Function); ok {
					ci.closuresOf[canonicalBodyFn(mcFn)] = append(ci.closuresOf[canonicalBodyFn(mcFn)], x)
				}
			case *ssa.MakeInterface:
				if x.X != nil {
					addBoxedType(x.X.Type())
				}
			case *ssa.Store:
				if g, ok := x.Addr.(*ssa.Global); ok {
					ci.globalStores[g] = append(ci.globalStores[g], x.Val)
				} else if fa, ok := x.Addr.(*ssa.FieldAddr); ok {
					if g, ok := fa.X.(*ssa.Global); ok {
						if ci.globalFieldStores[g] == nil {
							ci.globalFieldStores[g] = map[int][]ssa.Value{}
						}
						ci.globalFieldStores[g][fa.Field] = append(ci.globalFieldStores[g][fa.Field], x.Val)
					}
					if keyStr, ok := derefStructTypeKey(fa.X.Type()); ok {
						fk := structFieldKey{typ: keyStr, field: fa.Field}
						ci.structFieldStores[fk] = append(ci.structFieldStores[fk], storedAt(bodyFn, x.Val, fa.X))
					}
				}
				if keyStr, ok := structValueTypeKey(x.Val.Type()); ok {
					ci.structWholeStores[keyStr] = append(ci.structWholeStores[keyStr], storedAt(bodyFn, x.Val, x.Addr))
				}
				if _, isFunc := x.Val.Type().Underlying().(*types.Signature); isFunc {
					switch x.Addr.(type) {
					case *ssa.Alloc, *ssa.Global, *ssa.FieldAddr, *ssa.IndexAddr:
						// the variable, field or element itself
					default:
						ci.funcPointerStores = append(ci.funcPointerStores, storedAt(bodyFn, x.Val, x.Addr))
					}
				}
			case ssa.CallInstruction:
				cc := x.Common()
				if cc.IsInvoke() && !slices.Contains(invoked, cc.Method.Name()) {
					invoked = append(invoked, cc.Method.Name())
				}
				if !cc.IsInvoke() {
					if callee, _ := directCallee(cc.Value); callee != nil {
						target := canonicalBodyFn(callee)
						ci.callSitesOf[target] = append(ci.callSitesOf[target], indexedCallSite{
							caller: bodyFn,
							ins:    x,
						})
					}
				}
			}
			var directFn *ssa.Function
			if c, ok := ins.(ssa.CallInstruction); ok && !c.Common().IsInvoke() {
				if f, ok := c.Common().Value.(*ssa.Function); ok {
					directFn = canonicalBodyFn(f)
				}
			}
			for _, op := range ins.Operands(opBuf[:0]) {
				if op == nil {
					continue
				}
				if g, ok := (*op).(*ssa.Global); ok && !ci.globalAddrTaken[g] && takesAddress(ins, g) {
					ci.globalAddrTaken[g] = true
				}
				if f, ok := (*op).(*ssa.Function); ok {
					bf := canonicalBodyFn(f)
					if bf != directFn {
						ci.openCallers[bf] = true
					}
					if methodBehind(f) != nil && len(f.Blocks) > 0 && !slices.Contains(wrappers, f) {
						wrappers = append(wrappers, f)
					}
					// The wrapper of an interface's method value, and of a method promoted from an
					// embedded interface, makes the interface call in its own body.
					invoked = invokedThrough(f, invoked)
				}
			}
		})
	}
	// A method this package calls through an interface has callers that are not in the list of
	// its calls: the interface call names no function. An exported method is open already; an
	// unexported one can be called through an interface only from this package, by a call of its
	// name, written out or made by a wrapper the package names (invokedThrough). Without this a
	// method with one direct call was read as if that call were its only one, and what a parameter
	// of it may be was answered as complete.
	for _, name := range invoked {
		for _, m := range ci.methodsNamed[name] {
			ci.openCallers[m] = true
		}
	}
	// A method called through a method value or a method expression is called by the wrapper made
	// for the value, which passes its own parameters on (and for a method value the receiver it
	// captured). That call is one of the method's calls: what a parameter of the method may be is
	// asked at it, goes to the wrapper's parameter, and from there to the calls of the value,
	// which are listed under the wrapper. Without it a method reached only through a value had no
	// call in sight, and one that also had direct calls was read as if those were all.
	for _, w := range wrappers {
		ssautil.ForEachInstr(w, func(ins ssa.Instruction) {
			c, ok := ins.(ssa.CallInstruction)
			if !ok || c.Common().IsInvoke() {
				return
			}
			if callee := c.Common().StaticCallee(); callee != nil {
				target := canonicalBodyFn(callee)
				ci.callSitesOf[target] = append(ci.callSitesOf[target], indexedCallSite{caller: canonicalBodyFn(w), ins: c})
			}
		})
	}

	addCallForward := func(fn *ssa.Function, r callForwardRule) bool {
		for _, ex := range ci.callForwards[fn] {
			if ex == r {
				return false
			}
		}
		ci.callForwards[fn] = append(ci.callForwards[fn], r)
		return true
	}
	addRetForward := func(fn *ssa.Function, r retForwardRule) bool {
		for _, ex := range ci.retForwards[fn] {
			if ex == r {
				return false
			}
		}
		ci.retForwards[fn] = append(ci.retForwards[fn], r)
		return true
	}
	addPublish := func(into map[*ssa.Function][]pubArgSpec, fn *ssa.Function, spec pubArgSpec) bool {
		specs := into[fn]
		for i := range specs {
			if specs[i].argIdx == spec.argIdx {
				if specs[i].freezesToImm && !spec.freezesToImm {
					specs[i].freezesToImm = false
					return true
				}
				return false
			}
		}
		into[fn] = append(specs, pubArgSpec{
			argIdx:       spec.argIdx,
			what:         spec.what,
			freezesToImm: spec.freezesToImm,
		})
		return true
	}
	addDirectPublish := func(fn *ssa.Function, spec pubArgSpec) bool {
		return addPublish(ci.directPublish, fn, spec)
	}

	// Base forwarding rules inside each function body.
	for _, fn := range fns {
		bodyFn := canonicalBodyFn(fn)
		if len(bodyFn.Blocks) == 0 {
			continue
		}
		retCalls := returnedCallsOf(bodyFn)
		ssautil.ForEachInstr(bodyFn, func(ins ssa.Instruction) {
			cIns, ok := ins.(ssa.CallInstruction)
			if !ok {
				return
			}
			cc := cIns.Common()
			_, isRetCall := retCalls[cIns]
			if isRetCall {
				if rule, ok := retForwardOf(cc, bodyFn); ok {
					addRetForward(bodyFn, rule)
				}
			}
			if cc.IsInvoke() {
				pRecv := paramFlowIndex(cc.Value, bodyFn)
				if pRecv >= 0 {
					mName := cc.Method.Name()
					for slot, a := range cc.Args {
						if pArg := paramFlowIndex(a, bodyFn); pArg >= 0 {
							addCallForward(bodyFn, callForwardRule{
								targetParam: pRecv,
								methodName:  mName,
								slot:        slot,
								argParam:    pArg,
							})
						}
					}
				}
				return
			}
			if mc, ok := cc.Value.(*ssa.MakeClosure); ok {
				if mcFn, ok := mc.Fn.(*ssa.Function); ok && isBoundMethodWrapper(mcFn) && len(mc.Bindings) == 1 {
					if mObj, ok := mcFn.Object().(*types.Func); ok && mObj.Signature().Recv() != nil && types.IsInterface(mObj.Signature().Recv().Type()) {
						if pRecv := paramFlowIndex(mc.Bindings[0], bodyFn); pRecv >= 0 {
							mName := mObj.Name()
							for slot, a := range cc.Args {
								if pArg := paramFlowIndex(a, bodyFn); pArg >= 0 {
									addCallForward(bodyFn, callForwardRule{
										targetParam: pRecv,
										methodName:  mName,
										slot:        slot,
										argParam:    pArg,
									})
								}
							}
						}
						return
					}
				}
			}
			if pFn := paramFlowIndex(cc.Value, bodyFn); pFn >= 0 {
				for slot, a := range cc.Args {
					if pArg := paramFlowIndex(a, bodyFn); pArg >= 0 {
						addCallForward(bodyFn, callForwardRule{
							targetParam: pFn,
							methodName:  "",
							slot:        slot,
							argParam:    pArg,
						})
					}
				}
			}
			if isRetCall {
				if callee := cc.StaticCallee(); callee != nil {
					if contract, has := capContractFor(callee); has && contract.sharedReadOnlyLoad {
						ci.directSharedRet[bodyFn] = contract.displayName
					}
				}
			}
		})
	}

	// Fixpoint propagation across multi-hop higher-order helpers, closures, method values, and interfaces.
	// The rounds repeat until one adds nothing, with no limit on their number: every change adds a
	// rule to a list that holds each rule once, sets a flag that is never cleared, or clears
	// freezesToImm, which is never set again, so there are finitely many. With a limit (four rounds
	// per function plus 16) a helper that needs one round per parameter was left half described.
	for changed := true; changed; {
		changed = false
		for _, fn := range fns {
			bodyFn := canonicalBodyFn(fn)
			if len(bodyFn.Blocks) == 0 {
				continue
			}
			retCalls := returnedCallsOf(bodyFn)
			ssautil.ForEachInstr(bodyFn, func(ins ssa.Instruction) {
				cIns, ok := ins.(ssa.CallInstruction)
				if !ok {
					return
				}
				cc := cIns.Common()
				_, isRetCall := retCalls[cIns]
				targetIsParam := paramFlowIndex(cc.Value, bodyFn) >= 0
				if !targetIsParam {
					if mc, ok := cc.Value.(*ssa.MakeClosure); ok {
						if mcFn, ok := mc.Fn.(*ssa.Function); ok && isBoundMethodWrapper(mcFn) && len(mc.Bindings) == 1 {
							targetIsParam = paramFlowIndex(mc.Bindings[0], bodyFn) >= 0
						}
					}
				}
				if rc, hasContract := st.ask().resolveCallContract(bodyFn, cc); hasContract {
					for _, spec := range rc.publishArgs {
						if spec.delegatedToCallers || spec.argIdx < 0 || spec.argIdx >= len(cc.Args) {
							continue
						}
						if pArg := paramFlowIndex(unwrapPublishedArg(cc.Args[spec.argIdx]), bodyFn); pArg >= 0 {
							if addDirectPublish(bodyFn, pubArgSpec{
								argIdx:       pArg,
								what:         spec.what,
								freezesToImm: spec.freezesToImm,
							}) {
								changed = true
							}
						} else if free := capturedVariableRead(unwrapPublishedArg(cc.Args[spec.argIdx]), bodyFn); free >= 0 {
							if addPublish(ci.freePublish, bodyFn, pubArgSpec{argIdx: free, what: spec.what, freezesToImm: spec.freezesToImm}) {
								changed = true
							}
						}
					}
					if isRetCall && !targetIsParam && rc.sharedReadOnlyLoad && ci.directSharedRet[bodyFn] == "" {
						ci.directSharedRet[bodyFn] = rc.displayName
						changed = true
					}
				}
				if cc.IsInvoke() {
					return
				}
				callee, _ := directCallee(cc.Value)
				if callee == nil {
					return
				}
				calleeBody := canonicalBodyFn(callee)
				// A closure called here, or deferred, that publishes a variable it captures
				// publishes what this function gave it, before this function returns: a
				// variable this function captures itself, or one that may hold a parameter of
				// this function.
				if mc, ok := cc.Value.(*ssa.MakeClosure); ok {
					for _, fp := range ci.freePublish[calleeBody] {
						if fp.argIdx >= len(mc.Bindings) {
							continue
						}
						switch b := mc.Bindings[fp.argIdx].(type) {
						case *ssa.FreeVar:
							if free := slices.Index(bodyFn.FreeVars, b); free >= 0 && addPublish(ci.freePublish, bodyFn, pubArgSpec{argIdx: free, what: fp.what, freezesToImm: fp.freezesToImm}) {
								changed = true
							}
						case *ssa.Alloc:
							for _, p := range parametersHeld(b, bodyFn) {
								if addDirectPublish(bodyFn, pubArgSpec{argIdx: p, what: fp.what, freezesToImm: fp.freezesToImm}) {
									changed = true
								}
							}
						}
					}
				}
				for _, cf := range ci.callForwards[calleeBody] {
					if cf.targetParam >= len(cc.Args) || cf.argParam >= len(cc.Args) {
						continue
					}
					outerTP := paramFlowIndex(cc.Args[cf.targetParam], bodyFn)
					outerAP := paramFlowIndex(cc.Args[cf.argParam], bodyFn)
					if outerTP >= 0 && outerAP >= 0 {
						if addCallForward(bodyFn, callForwardRule{
							targetParam: outerTP,
							methodName:  cf.methodName,
							slot:        cf.slot,
							argParam:    outerAP,
						}) {
							changed = true
						}
					}
				}
				if isRetCall {
					for _, rf := range ci.retForwards[calleeBody] {
						if rf.targetParam >= len(cc.Args) {
							continue
						}
						if outerTP := paramFlowIndex(cc.Args[rf.targetParam], bodyFn); outerTP >= 0 {
							if addRetForward(bodyFn, retForwardRule{
								targetParam: outerTP,
								methodName:  rf.methodName,
							}) {
								changed = true
							}
						}
					}
					if desc := ci.directSharedRet[calleeBody]; desc != "" && ci.directSharedRet[bodyFn] == "" {
						ci.directSharedRet[bodyFn] = desc
						changed = true
					}
				}
			})
			if !ci.directFreshRet[bodyFn] {
				// Both sets only grow. A function is put in retFreshButForwards after its own
				// forwards are recorded (above, in this round), and a caller leans on that entry
				// only once it is there, so no caller is judged against a list still growing.
				switch fnReturnFreshness(st, bodyFn) {
				case retFresh:
					ci.directFreshRet[bodyFn] = true
					changed = true
				case retFreshButForwards:
					if !ci.retFreshButForwards[bodyFn] {
						ci.retFreshButForwards[bodyFn] = true
						changed = true
					}
				}
			}
		}
	}

	return ci
}

// retFreshness is how far a function is known to return a fresh value.
type retFreshness uint8

const (
	retNotFresh retFreshness = iota
	// retFreshButForwards: every value the function may return is fresh, provided the calls of, or
	// on, its parameters that produce some of them return fresh values. Those calls are the
	// function's retForwards, and whether they do is known only at a call of the function.
	retFreshButForwards
	retFresh
)

// retForwardOf is the rule for a call whose target is one of bodyFn's parameters: a method called
// on it, a method value bound to it, or the parameter called as a function.
func retForwardOf(cc *ssa.CallCommon, bodyFn *ssa.Function) (retForwardRule, bool) {
	if cc.IsInvoke() {
		if pRecv := paramFlowIndex(cc.Value, bodyFn); pRecv >= 0 {
			return retForwardRule{targetParam: pRecv, methodName: cc.Method.Name()}, true
		}
		return retForwardRule{}, false
	}
	if mc, ok := cc.Value.(*ssa.MakeClosure); ok {
		if mcFn, ok := mc.Fn.(*ssa.Function); ok && isBoundMethodWrapper(mcFn) && len(mc.Bindings) == 1 {
			if mObj, ok := mcFn.Object().(*types.Func); ok && mObj.Signature().Recv() != nil && types.IsInterface(mObj.Signature().Recv().Type()) {
				if pRecv := paramFlowIndex(mc.Bindings[0], bodyFn); pRecv >= 0 {
					return retForwardRule{targetParam: pRecv, methodName: mObj.Name()}, true
				}
				return retForwardRule{}, false
			}
		}
	}
	if pFn := paramFlowIndex(cc.Value, bodyFn); pFn >= 0 {
		return retForwardRule{targetParam: pFn, methodName: ""}, true
	}
	return retForwardRule{}, false
}

// forwardsLandOnParams reports whether cc, in bodyFn, calls a function whose result is fresh but
// for its forwards, with each forwarded target one of bodyFn's own parameters. The question of
// whether the result is fresh then moves to the callers of bodyFn, whose retForwards hold the
// same rules against its parameters (the index adds them where it sees this call returned).
func (ci *contractIndex) forwardsLandOnParams(cc *ssa.CallCommon, bodyFn *ssa.Function) bool {
	if cc.IsInvoke() {
		return false
	}
	callee, _ := directCallee(cc.Value)
	if callee == nil {
		return false
	}
	calleeBody := canonicalBodyFn(callee)
	rules := ci.retForwards[calleeBody]
	if !ci.retFreshButForwards[calleeBody] || len(rules) == 0 {
		return false
	}
	for _, rf := range rules {
		if rf.targetParam >= len(cc.Args) {
			return false
		}
		outer := paramFlowIndex(cc.Args[rf.targetParam], bodyFn)
		if outer < 0 || !slices.Contains(ci.retForwards[bodyFn], retForwardRule{targetParam: outer, methodName: rf.methodName}) {
			return false
		}
	}
	return true
}

// fnReturnFreshness is the least fresh of the values bodyFn returns.
func fnReturnFreshness(st *state, bodyFn *ssa.Function) retFreshness {
	if bodyFn == nil || len(bodyFn.Blocks) == 0 {
		return retNotFresh
	}
	sawRet := false
	least := retFresh
	ssautil.ForEachInstr(bodyFn, func(ins ssa.Instruction) {
		ret, ok := ins.(*ssa.Return)
		if !ok {
			return
		}
		sawRet = true
		if len(ret.Results) == 0 {
			least = retNotFresh
			return
		}
		least = min(least, returnedValueFreshness(st, bodyFn, ret.Results[0], map[ssa.Value]bool{}))
	})
	if !sawRet {
		return retNotFresh
	}
	return least
}

// returnedValueFreshness visits each value once (seen), which is what ends it; it used to give up
// 13 steps in as well, and a fresh value returned through more conversions was not fresh.
func returnedValueFreshness(st *state, bodyFn *ssa.Function, v ssa.Value, seen map[ssa.Value]bool) retFreshness {
	if v == nil || seen[v] {
		return retNotFresh
	}
	seen[v] = true
	switch x := v.(type) {
	case *ssa.Call:
		cc := x.Common()
		if rule, ok := retForwardOf(cc, bodyFn); ok {
			if slices.Contains(st.contracts.retForwards[bodyFn], rule) {
				return retFreshButForwards
			}
			return retNotFresh
		}
		if mc, ok := cc.Value.(*ssa.MakeClosure); ok {
			if mcFn, ok := mc.Fn.(*ssa.Function); ok && isBoundMethodWrapper(mcFn) && len(mc.Bindings) == 1 && paramFlowIndex(mc.Bindings[0], bodyFn) >= 0 {
				return retNotFresh
			}
		}
		if rc, ok := st.ask().resolveCallContract(bodyFn, cc); ok && rc.freshResult {
			return retFresh
		}
		if st.contracts.forwardsLandOnParams(cc, bodyFn) {
			return retFreshButForwards
		}
		return retNotFresh
	case *ssa.Extract:
		if x.Index == 0 {
			return returnedValueFreshness(st, bodyFn, x.Tuple, seen)
		}
		return retNotFresh
	case *ssa.MakeInterface:
		return returnedValueFreshness(st, bodyFn, x.X, seen)
	case *ssa.ChangeInterface:
		return returnedValueFreshness(st, bodyFn, x.X, seen)
	case *ssa.ChangeType:
		return returnedValueFreshness(st, bodyFn, x.X, seen)
	case *ssa.TypeAssert:
		return returnedValueFreshness(st, bodyFn, x.X, seen)
	case *ssa.Phi:
		if len(x.Edges) == 0 {
			return retNotFresh
		}
		least := retFresh
		for _, e := range x.Edges {
			least = min(least, returnedValueFreshness(st, bodyFn, e, seen))
		}
		return least
	default:
		return retNotFresh
	}
}

func returnedCallsOf(fn *ssa.Function) map[ssa.CallInstruction]bool {
	out := map[ssa.CallInstruction]bool{}
	ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
		ret, ok := ins.(*ssa.Return)
		if !ok || len(ret.Results) == 0 {
			return
		}
		collectReturnedCalls(ret.Results[0], out, 0, map[ssa.Value]bool{})
	})
	return out
}

// collectReturnedCalls visits each value once (seen), which is what ends it; it used to give up 13
// steps in as well, and a call whose result is returned through more conversions was not found.
func collectReturnedCalls(v ssa.Value, out map[ssa.CallInstruction]bool, depth int, seen map[ssa.Value]bool) {
	if v == nil || seen[v] {
		return
	}
	seen[v] = true
	switch x := v.(type) {
	case *ssa.Call:
		out[x] = true
	case *ssa.Extract:
		if x.Index == 0 {
			collectReturnedCalls(x.Tuple, out, depth+1, seen)
		}
	case *ssa.MakeInterface:
		collectReturnedCalls(x.X, out, depth+1, seen)
	case *ssa.ChangeInterface:
		collectReturnedCalls(x.X, out, depth+1, seen)
	case *ssa.ChangeType:
		collectReturnedCalls(x.X, out, depth+1, seen)
	case *ssa.TypeAssert:
		collectReturnedCalls(x.X, out, depth+1, seen)
	case *ssa.Phi:
		for _, e := range x.Edges {
			collectReturnedCalls(e, out, depth+1, seen)
		}
	}
}

func paramFlowIndex(v ssa.Value, fn *ssa.Function) int {
	if fn == nil || v == nil {
		return -1
	}
	return paramFlowIndexSeen(v, fn, 0, map[ssa.Value]bool{})
}

// paramFlowIndexSeen visits each value once (seen), which is what ends it. It used to give up after
// 16 steps along one chain and 13 variables deep as well, and a parameter handed on through more
// than that was not seen to be the parameter.
func paramFlowIndexSeen(v ssa.Value, fn *ssa.Function, depth int, seen map[ssa.Value]bool) int {
	for {
		if v == nil || seen[v] {
			return -1
		}
		seen[v] = true
		for i, p := range fn.Params {
			if v == p {
				return i
			}
		}
		switch x := v.(type) {
		case *ssa.MakeInterface:
			v = x.X
		case *ssa.ChangeInterface:
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		case *ssa.TypeAssert:
			v = x.X
		case *ssa.Convert:
			v = x.X
		case *ssa.Phi:
			idx := -1
			for _, e := range x.Edges {
				ei := paramFlowIndexSeen(e, fn, depth+1, seen)
				if ei < 0 || (idx >= 0 && ei != idx) {
					return -1
				}
				idx = ei
			}
			return idx
		case *ssa.UnOp:
			if x.Op != token.MUL {
				return -1
			}
			alloc, ok := x.X.(*ssa.Alloc)
			if !ok || alloc.Referrers() == nil {
				return -1
			}
			idx := -1
			for _, ref := range *alloc.Referrers() {
				stIns, ok := ref.(*ssa.Store)
				if !ok || stIns.Addr != alloc {
					continue
				}
				si := paramFlowIndexSeen(stIns.Val, fn, depth+1, seen)
				if si < 0 || (idx >= 0 && si != idx) {
					return -1
				}
				idx = si
			}
			return idx
		default:
			return -1
		}
	}
}

// capturedVariableRead is the index of the free variable of fn that v is a read of, or -1. A
// closure captures a variable by its address, so the variable's value is a load of the free
// variable.
func capturedVariableRead(v ssa.Value, fn *ssa.Function) int {
	load, ok := v.(*ssa.UnOp)
	if !ok || load.Op != token.MUL {
		return -1
	}
	fv, ok := load.X.(*ssa.FreeVar)
	if !ok {
		return -1
	}
	return slices.Index(fn.FreeVars, fv)
}

// parametersHeld lists the parameters of fn that a local variable of fn may hold: each one that
// some store to the variable, made by fn itself, stores. What else the variable may hold does
// not matter to who asks: publishing the variable may publish each of them.
func parametersHeld(cell *ssa.Alloc, fn *ssa.Function) []int {
	var held []int
	for _, st := range usesOfCell(cell).stores {
		if st.Parent() != fn {
			continue
		}
		if p := paramFlowIndex(st.Val, fn); p >= 0 && !slices.Contains(held, p) {
			held = append(held, p)
		}
	}
	return held
}

type valVisitKey struct {
	fn *ssa.Function
	v  ssa.Value
}

// question is one thing a check asks about where a value comes from or what a call does. Answering
// it may take many traces (trace.go), nested and each with its own visited set; every one of them
// marks the question when it stops at a limit (originBudget, originDepth) and not at the end of
// what there is. The check that asked reads cut once, afterwards.
//
// A trace starts from a question (origins) and the contract resolvers that start them are methods
// of question, so none can run without one. cut used to be a field of state that a check cleared before tracing and read
// after: a check that forgot to clear it read another check's cut, and one that did not read it
// had nothing to show that it had decided not to.
type question struct {
	*state
	cut bool
}

// ask starts a question.
func (st *state) ask() *question { return &question{state: st} }

// originBudget is the number of values one trace of where a value comes from (trace.follow) may
// visit on one visited set. A trace that spends it answers "incomplete" and marks its question as
// cut, so that a check that cannot act on "incomplete" can still say it was cut.
const originBudget = 96

// originDepth is how many steps deep a trace goes. It is what ends one cycle that the visited set
// does not (a field of a struct value, read through a pointer whose trace starts a new visited
// set, read from a stored struct value again), so it stays. A trace that reaches it answers
// "incomplete" and marks its question as cut, like one out of budget.
const originDepth = 14

type leafValue struct {
	fn *ssa.Function
	v  ssa.Value
}

// openStdlibInterfaceCandidates returns stdlib concurrent container pointer types that implement
// ifaceType when an interface value has open provenance (e.g. an uncalled function taking an
// interface parameter). When a local type in the package also implements ifaceType, stdlib
// container candidates are retained if and only if they are actually boxed into an interface in
// this package (avoiding false positives on pure local user interfaces while catching coexisting
// mock + real stdlib container boxing).
func (st *state) openStdlibInterfaceCandidates(t types.Type) []types.Type {
	if st.contracts == nil || t == nil {
		return nil
	}
	iface, ok := t.Underlying().(*types.Interface)
	if !ok || iface.NumMethods() == 0 {
		return nil
	}
	hasLocalImpl := false
	for _, localNamed := range st.contracts.localNamedTypes {
		if types.Implements(localNamed, iface) || types.Implements(types.NewPointer(localNamed), iface) {
			hasLocalImpl = true
			break
		}
	}
	var stdlibCands []types.Type
	if syncPkg := st.contracts.directImports["sync"]; syncPkg != nil {
		for _, name := range []string{"Map", "Pool"} {
			if obj, ok := syncPkg.Scope().Lookup(name).(*types.TypeName); ok {
				pt := types.NewPointer(obj.Type())
				if types.Implements(pt, iface) {
					stdlibCands = append(stdlibCands, pt)
				}
			}
		}
	}
	if atomicPkgObj := st.contracts.directImports["sync/atomic"]; atomicPkgObj != nil {
		if valObj, ok := atomicPkgObj.Scope().Lookup("Value").(*types.TypeName); ok {
			pt := types.NewPointer(valObj.Type())
			if types.Implements(pt, iface) {
				stdlibCands = append(stdlibCands, pt)
			}
		}
		if ptrObj, ok := atomicPkgObj.Scope().Lookup("Pointer").(*types.TypeName); ok {
			if ptrNamed, ok := types.Unalias(ptrObj.Type()).(*types.Named); ok && ptrNamed.TypeParams() != nil && ptrNamed.TypeParams().Len() == 1 {
				if elem := inferAtomicPointerElem(iface); elem != nil {
					if inst, err := types.Instantiate(nil, ptrNamed, []types.Type{elem}, false); err == nil {
						pt := types.NewPointer(inst)
						if types.Implements(pt, iface) {
							stdlibCands = append(stdlibCands, pt)
						}
					}
				}
			}
		}
	}
	if !hasLocalImpl {
		return stdlibCands
	}
	var out []types.Type
	for _, pt := range stdlibCands {
		for _, bt := range st.contracts.boxedTypes {
			if types.Identical(bt, pt) {
				out = append(out, pt)
				break
			}
		}
	}
	return out
}

func inferAtomicPointerElem(iface *types.Interface) types.Type {
	for i := 0; i < iface.NumMethods(); i++ {
		m := iface.Method(i)
		sig := m.Type().(*types.Signature)
		switch m.Name() {
		case "Store":
			if sig.Params().Len() == 1 {
				if p, ok := sig.Params().At(0).Type().Underlying().(*types.Pointer); ok {
					return p.Elem()
				}
			}
		case "Load":
			if sig.Results().Len() == 1 {
				if p, ok := sig.Results().At(0).Type().Underlying().(*types.Pointer); ok {
					return p.Elem()
				}
			}
		case "Swap":
			if sig.Params().Len() == 1 {
				if p, ok := sig.Params().At(0).Type().Underlying().(*types.Pointer); ok {
					return p.Elem()
				}
			}
		case "CompareAndSwap":
			if sig.Params().Len() == 2 {
				if p, ok := sig.Params().At(0).Type().Underlying().(*types.Pointer); ok {
					return p.Elem()
				}
			}
		}
	}
	return nil
}

type candOutcome struct {
	escapeArgs         []int
	publishArgs        []pubArgSpec
	freshResult        bool
	sharedReadOnlyLoad bool
	isAtomic           bool
	displayName        string
	matched            bool
}

func mergeCandidateOutcomes(cands []candOutcome, incomplete bool) (resolvedCallContract, bool) {
	if len(cands) == 0 {
		return resolvedCallContract{}, false
	}
	anyMatched := false
	allFresh := !incomplete
	allAtomic := !incomplete
	sharedLoad := false
	var displayName string
	var escapes []int

	type pubAcc struct {
		what         string
		freezesToImm bool
	}
	pubByIdx := map[int]pubAcc{}
	var pubOrder []int

	for _, c := range cands {
		if c.matched {
			anyMatched = true
		}
		for _, idx := range c.escapeArgs {
			if !slices.Contains(escapes, idx) {
				escapes = append(escapes, idx)
			}
		}
		if !c.freshResult {
			allFresh = false
		}
		if !c.isAtomic {
			allAtomic = false
		}
		if c.sharedReadOnlyLoad {
			sharedLoad = true
			if displayName == "" {
				displayName = c.displayName
			}
		}
		if displayName == "" && c.displayName != "" {
			displayName = c.displayName
		}
		for _, p := range c.publishArgs {
			if prev, exists := pubByIdx[p.argIdx]; exists {
				prev.freezesToImm = prev.freezesToImm && p.freezesToImm
				pubByIdx[p.argIdx] = prev
			} else {
				pubByIdx[p.argIdx] = pubAcc{what: p.what, freezesToImm: p.freezesToImm}
				pubOrder = append(pubOrder, p.argIdx)
			}
		}
	}
	if !anyMatched {
		return resolvedCallContract{}, false
	}
	sort.Ints(pubOrder)
	specs := make([]pubArgSpec, 0, len(pubOrder))
	for _, idx := range pubOrder {
		acc := pubByIdx[idx]
		specs = append(specs, pubArgSpec{
			argIdx: idx,
			what:   acc.what,
			// Frozen only if every callee freezes it, and not every callee is known.
			freezesToImm: acc.freezesToImm && !incomplete,
		})
	}
	return resolvedCallContract{
		publishArgs:        specs,
		freshResult:        allFresh,
		sharedReadOnlyLoad: sharedLoad,
		suppressWrite:      allAtomic,
		displayName:        displayName,
		escapeArgs:         escapes,
	}, true
}

func outcomeFromCapContract(c capContract, pkgPath string) candOutcome {
	specs := make([]pubArgSpec, 0, len(c.publishArgs))
	for _, idx := range c.publishArgs {
		specs = append(specs, pubArgSpec{
			argIdx:       idx,
			what:         c.what,
			freezesToImm: c.freezesToImm,
		})
	}
	return candOutcome{
		publishArgs:        specs,
		freshResult:        c.freshResult,
		sharedReadOnlyLoad: c.sharedReadOnlyLoad,
		isAtomic:           pkgPath == atomicPkg,
		displayName:        c.displayName,
		matched:            true,
	}
}

// evalInterfaceMethodContract resolves a call of method methodName on the interface value recvVal:
// each type the receiver may be answers through its method of that name, by its capContracts entry
// or, for a method of this package, by what a direct call of it would get (evalFunctionOutcome).
// callArgs are the call's arguments, in caller, or nil where they are not at hand; with shift 1
// they leave the receiver out, with shift 0 it is the first of them.
func (st *question) evalInterfaceMethodContract(caller *ssa.Function, recvVal ssa.Value, methodName string, callArgs []ssa.Value, shift int) (candOutcome, bool) {
	if st.ssa == nil || st.ssa.Pkg == nil || st.ssa.Pkg.Prog == nil {
		return candOutcome{}, false
	}
	var recvType types.Type
	if recvVal != nil {
		recvType = recvVal.Type()
	}
	if !st.capMethodFor(recvType, methodName).known {
		// Nothing has a contract for a method of this name and signature, so there is none to
		// find and the receiver need not be traced. (A trace that is cut is reported at the call;
		// one that cannot change the answer must not be run for that reason alone.)
		return candOutcome{}, false
	}
	concretes, incomplete := st.resolveInterfaceTypes(caller, recvVal)
	if len(concretes) == 0 && recvVal != nil {
		concretes = st.openStdlibInterfaceCandidates(recvVal.Type())
		incomplete = true
	}
	if len(concretes) == 0 {
		return candOutcome{}, false
	}
	var sub []candOutcome
	for _, ct := range concretes {
		sel := st.ssa.Pkg.Prog.MethodSets.MethodSet(ct).Lookup(st.pass.Pkg, methodName)
		if sel == nil {
			sub = append(sub, candOutcome{})
			continue
		}
		mObj, ok := sel.Obj().(*types.Func)
		if !ok {
			sub = append(sub, candOutcome{})
			continue
		}
		origObj := mObj.Origin()
		if c, has := capContracts[origObj.FullName()]; has {
			c = shiftContractPublishArgs(c, shift)
			pkgPath := ""
			if origObj.Pkg() != nil {
				pkgPath = origObj.Pkg().Path()
			}
			sub = append(sub, outcomeFromCapContract(c, pkgPath))
		} else if fn := st.ssa.Pkg.Prog.FuncValue(origObj); fn != nil {
			// The method as declared, which for one promoted from an embedded field is not the
			// wrapper the outer type's method set holds: the index has the declared one's facts.
			sub = append(sub, st.evalFunctionOutcome(caller, fn, callArgs, shift == 1, 0))
		} else {
			sub = append(sub, candOutcome{})
		}
	}
	rc, ok := mergeCandidateOutcomes(sub, incomplete)
	if !ok {
		return candOutcome{}, false
	}
	return candOutcome{
		escapeArgs:         rc.escapeArgs,
		publishArgs:        rc.publishArgs,
		freshResult:        rc.freshResult,
		sharedReadOnlyLoad: rc.sharedReadOnlyLoad,
		isAtomic:           rc.suppressWrite,
		displayName:        rc.displayName,
		matched:            true,
	}, true
}

func (st *question) evalValueAsCallable(caller *ssa.Function, fnVal ssa.Value, callArgs []ssa.Value, depth int) (resolvedCallContract, bool) {
	if fnVal == nil {
		return resolvedCallContract{}, false
	}
	if depth > 6 {
		// A callable handed on through this many callables is not worked out. That is a cut like
		// a trace out of budget, and is said the same way; it used to read as "has no contract".
		st.cut = true
		return resolvedCallContract{}, false
	}
	leaves, incomplete := st.origins(caller, fnVal)
	if len(leaves) == 0 {
		return resolvedCallContract{}, false
	}
	var cands []candOutcome
	seenFn := map[*ssa.Function]bool{}
	seenLeaf := map[leafValue]bool{}
	for _, lf := range leaves {
		if fn, ok := lf.v.(*ssa.Function); ok {
			if seenFn[fn] {
				continue
			}
			seenFn[fn] = true
		} else {
			if seenLeaf[lf] {
				continue
			}
			seenLeaf[lf] = true
		}
		switch x := lf.v.(type) {
		case *ssa.Function:
			cands = append(cands, st.evalFunctionOutcome(caller, x, callArgs, false, depth))
		case *ssa.MakeClosure:
			mcFn, ok := x.Fn.(*ssa.Function)
			if !ok || mcFn == nil {
				cands = append(cands, candOutcome{})
				continue
			}
			if isBoundMethodWrapper(mcFn) && len(x.Bindings) == 1 {
				if mObj, ok := mcFn.Object().(*types.Func); ok && mObj.Signature().Recv() != nil && types.IsInterface(mObj.Signature().Recv().Type()) {
					// The arguments are values of caller; the receiver was bound where the leaf is.
					var args []ssa.Value
					if lf.fn == caller {
						args = callArgs
					}
					if out, ok := st.evalInterfaceMethodContract(lf.fn, x.Bindings[0], mObj.Name(), args, 1); ok {
						cands = append(cands, out)
					} else {
						cands = append(cands, candOutcome{})
					}
					continue
				}
			}
			cands = append(cands, st.evalFunctionOutcome(caller, mcFn, callArgs, isBoundMethodWrapper(mcFn), depth))
		default:
			incomplete = true
		}
	}
	return mergeCandidateOutcomes(cands, incomplete)
}

// forwardKeeps reports whether the callable target, handed an argument in slot, may keep it. It
// answers no only when every function target may be is known, each has a summary of its own body,
// and none of them leaks, takes ownership of or starts a goroutine with that parameter. A target
// that could not be followed to the end, a bound method or anything else answers yes.
func (st *question) forwardKeeps(caller *ssa.Function, target ssa.Value, slot int) bool {
	leaves, incomplete := st.origins(caller, target)
	if incomplete || len(leaves) == 0 {
		return true
	}
	for _, lf := range leaves {
		var fn *ssa.Function
		switch x := lf.v.(type) {
		case *ssa.Function:
			fn = x
		case *ssa.MakeClosure:
			fn, _ = x.Fn.(*ssa.Function)
		}
		if fn == nil || isBoundMethodWrapper(fn) || isMethodThunk(fn) {
			return true
		}
		s := st.summary(fn)
		if s.leaks(slot) || s.isIso(slot) || s.spawns(slot) {
			return true
		}
	}
	return false
}

func (st *question) evalFunctionOutcome(caller *ssa.Function, fn *ssa.Function, callArgs []ssa.Value, bound bool, depth int) candOutcome {
	if fn == nil {
		return candOutcome{}
	}
	if isMethodThunk(fn) {
		if mObj, ok := fn.Object().(*types.Func); ok && mObj.Signature().Recv() != nil && types.IsInterface(mObj.Signature().Recv().Type()) {
			if len(callArgs) > 0 {
				if out, ok := st.evalInterfaceMethodContract(caller, callArgs[0], mObj.Name(), callArgs, 0); ok {
					return out
				}
			}
			return candOutcome{}
		}
	}
	if c, has := capContractFor(fn); has {
		pkgPath := ""
		if orig := fn.Origin(); orig != nil {
			if obj, ok := orig.Object().(*types.Func); ok && obj.Origin().Pkg() != nil {
				pkgPath = obj.Origin().Pkg().Path()
			}
		} else if obj, ok := fn.Object().(*types.Func); ok && obj.Origin().Pkg() != nil {
			pkgPath = obj.Origin().Pkg().Path()
		}
		return outcomeFromCapContract(c, pkgPath)
	}

	// The facts are the method's, also for a method value's wrapper (bound, and the method's
	// parameters are one further on than the call's arguments) and a method expression's thunk
	// (the same parameters as the method).
	bodyFn := canonicalBodyFn(fn)
	if m := methodBehind(fn); m != nil {
		bodyFn = canonicalBodyFn(m)
	}
	if st.contracts == nil || bodyFn == nil {
		return candOutcome{}
	}

	var out candOutcome
	// A result that comes from the function's forwards is fresh only if every value the function
	// may return is fresh or a forward's result (retFreshButForwards), and every forward returns
	// a fresh value at this call. A forward that has no answer here counts against it.
	forwardsFresh := false
	// Forwarded higher-order/interface parameter contracts evaluated against caller's actual arguments.
	if len(callArgs) > 0 {
		for _, cf := range st.contracts.callForwards[bodyFn] {
			tIdx := cf.targetParam
			aIdx := cf.argParam
			if bound {
				tIdx--
				aIdx--
			}
			if tIdx < 0 || tIdx >= len(callArgs) || aIdx < 0 || aIdx >= len(callArgs) {
				if aIdx >= 0 && aIdx < len(callArgs) {
					out.escapeArgs = append(out.escapeArgs, aIdx)
				}
				continue
			}
			var inner resolvedCallContract
			var hasInner bool
			if cf.methodName != "" {
				if io, ok := st.evalInterfaceMethodContract(caller, callArgs[tIdx], cf.methodName, nil, 1); ok {
					inner, hasInner = mergeCandidateOutcomes([]candOutcome{io}, false)
				}
			} else {
				inner, hasInner = st.evalValueAsCallable(caller, callArgs[tIdx], nil, depth+1)
			}
			// keeps: the target has no publishing answer here, and may keep the argument. A
			// receiver's method is not looked into; a callable is, through its summary. When
			// the target and the argument are both parameters of caller, and the index holds
			// the rule that follows for caller, the question is not caller's to answer: each
			// call of caller answers it for its own target, by that rule.
			keeps := func() bool {
				cb := canonicalBodyFn(caller)
				if outerT, outerA := paramFlowIndex(callArgs[tIdx], cb), paramFlowIndex(callArgs[aIdx], cb); outerT >= 0 && outerA >= 0 &&
					slices.Contains(st.contracts.callForwards[cb], callForwardRule{targetParam: outerT, methodName: cf.methodName, slot: cf.slot, argParam: outerA}) {
					return false
				}
				return cf.methodName != "" || st.forwardKeeps(caller, callArgs[tIdx], cf.slot)
			}
			if !hasInner {
				if keeps() {
					out.escapeArgs = append(out.escapeArgs, aIdx)
				}
				continue
			}
			publishes := false
			for _, p := range inner.publishArgs {
				if p.argIdx == cf.slot {
					out.publishArgs = append(out.publishArgs, pubArgSpec{
						argIdx:       aIdx,
						what:         p.what,
						freezesToImm: p.freezesToImm,
					})
					out.matched = true
					publishes = true
				}
			}
			if inner.alsoEscapes(cf.slot) || (!publishes && keeps()) {
				out.escapeArgs = append(out.escapeArgs, aIdx)
			}
		}
		forwardsFresh = st.contracts.retFreshButForwards[bodyFn] && len(st.contracts.retForwards[bodyFn]) > 0
		for _, rf := range st.contracts.retForwards[bodyFn] {
			tIdx := rf.targetParam
			if bound {
				tIdx--
			}
			if tIdx < 0 || tIdx >= len(callArgs) {
				forwardsFresh = false
				continue
			}
			var inner resolvedCallContract
			var hasInner bool
			if rf.methodName != "" {
				if io, ok := st.evalInterfaceMethodContract(caller, callArgs[tIdx], rf.methodName, nil, 1); ok {
					inner, hasInner = mergeCandidateOutcomes([]candOutcome{io}, false)
				}
			} else {
				inner, hasInner = st.evalValueAsCallable(caller, callArgs[tIdx], nil, depth+1)
			}
			if !hasInner {
				forwardsFresh = false
				continue
			}
			if inner.sharedReadOnlyLoad {
				out.sharedReadOnlyLoad = true
				if out.displayName == "" {
					out.displayName = inner.displayName
				}
				out.matched = true
			}
			if !inner.freshResult {
				forwardsFresh = false
			}
		}
	}
	if forwardsFresh {
		out.freshResult = true
		out.matched = true
	}
	for _, dp := range st.contracts.directPublish[bodyFn] {
		idx := dp.argIdx
		if bound {
			idx--
		}
		if idx < 0 {
			continue
		}
		out.publishArgs = append(out.publishArgs, pubArgSpec{
			argIdx:       idx,
			what:         dp.what,
			freezesToImm: dp.freezesToImm,
		})
		out.matched = true
	}
	// What the body does with a published argument besides, for a callee reached as a value: a
	// direct call reads the same from the summary. There are no summaries while the index is built.
	if s := st.summaryRead(bodyFn); s != nil {
		for _, p := range out.publishArgs {
			param := p.argIdx
			if bound {
				param++
			}
			if s.leaksBesidesContract(param) && !slices.Contains(out.escapeArgs, p.argIdx) {
				out.escapeArgs = append(out.escapeArgs, p.argIdx)
			}
		}
	}
	if desc := st.contracts.directSharedRet[bodyFn]; desc != "" {
		out.sharedReadOnlyLoad = true
		if out.displayName == "" {
			out.displayName = desc
		}
		out.matched = true
	}
	if st.contracts.directFreshRet[bodyFn] {
		out.freshResult = true
		out.matched = true
	} else if bodyFn.Signature != nil && bodyFn.Signature.Results() != nil && bodyFn.Signature.Results().Len() > 0 {
		// Fresh by what the body does, which its summary says. This is not taken as an answer about
		// the call (out.matched stays false). When that was decided the trace's "every target" was
		// not honest for a package variable set through its address, a field set through a
		// receiver, a parameter of a method reached through an interface, or a channel handed on
		// (TestCallOfAVariableWithHiddenTargetsIsNotFresh). Each has its rule in the trace now,
		// and the result of a call whose targets are all known is read from their summaries in
		// graph.callOfKnown, not here.
		if s := st.summaryRead(bodyFn); s != nil && !s.pessimistic && s.fresh && len(s.links) == 0 {
			out.freshResult = true
		}
	}
	return out
}

// originCutNote is how a report says which bounds cut a trace.
func originCutNote() string {
	return fmt.Sprintf("a function or interface value comes through more than %d steps or from more than %d values", originDepth, originBudget)
}

// resolveCallContractCut is resolveCallContract, and whether a trace it ran was cut by its depth or
// its budget (originDepth, originBudget). The contract then speaks for the callees the trace
// reached only. What needs every callee (a fresh result, an atomic call, a value frozen when
// published) is withheld by mergeCandidateOutcomes; what any one callee may do (publish an
// argument, return loaded memory) is missing for the ones not reached, and whoever acts on the
// contract has to say so at the call.
func (st *state) resolveCallContractCut(caller *ssa.Function, cc *ssa.CallCommon) (rc resolvedCallContract, ok, cut bool) {
	q := st.ask()
	rc, ok = q.resolveCallContract(caller, cc)
	return rc, ok, q.cut
}

func (st *question) resolveCallContract(caller *ssa.Function, cc *ssa.CallCommon) (resolvedCallContract, bool) {
	if cc == nil {
		return resolvedCallContract{}, false
	}
	callerBody := canonicalBodyFn(caller)
	var rc resolvedCallContract
	var ok bool
	var targetFromParam bool

	if cc.IsInvoke() {
		targetFromParam = paramFlowIndex(cc.Value, callerBody) >= 0
		out, has := st.evalInterfaceMethodContract(callerBody, cc.Value, cc.Method.Name(), cc.Args, 1)
		if !has {
			return resolvedCallContract{}, false
		}
		rc, ok = mergeCandidateOutcomes([]candOutcome{out}, false)
	} else {
		targetFromParam = paramFlowIndex(cc.Value, callerBody) >= 0
		rc, ok = st.evalValueAsCallable(callerBody, cc.Value, cc.Args, 0)
	}
	if !ok {
		return resolvedCallContract{}, false
	}

	if targetFromParam && st.contracts != nil && callerBody != nil && len(st.contracts.callSitesOf[callerBody]) > 0 {
		for i := range rc.publishArgs {
			argIdx := rc.publishArgs[i].argIdx
			if argIdx >= 0 && argIdx < len(cc.Args) && paramFlowIndex(cc.Args[argIdx], callerBody) >= 0 {
				rc.publishArgs[i].delegatedToCallers = true
			}
		}
	}
	return rc, true
}

type sharedLoadOrigin struct {
	desc string
	pos  token.Pos
}

// checkSharedLoadWrites enforces the read-only `\imm` capability on values loaded from shared
// concurrent containers (`(*sync/atomic.Pointer[T]).Load`/`Swap`, `(*sync/atomic.Value).Load`/`Swap`,
// `(*sync.Map).Load`/`LoadAndDelete`/`LoadOrStore`/`Swap`) across static, closure, higher-order,
// and interface dispatch.
func (st *state) checkSharedLoadWrites(fns []*ssa.Function) {
	shared := map[*ssa.Function]map[ssa.Value]sharedLoadOrigin{}
	var order []*ssa.Function // the functions that hold shared values, as they first did
	var queue []*ssa.Function
	enqueued := map[*ssa.Function]bool{}

	add := func(fn *ssa.Function, v ssa.Value, orig sharedLoadOrigin) {
		if fn == nil || v == nil || st.cls.Shareable(v.Type()) {
			return
		}
		if shared[fn] == nil {
			shared[fn] = map[ssa.Value]sharedLoadOrigin{}
			order = append(order, fn)
		}
		if _, exists := shared[fn][v]; exists {
			return
		}
		shared[fn][v] = orig
		if !enqueued[fn] {
			enqueued[fn] = true
			queue = append(queue, fn)
		}
	}

	seedCallResult := func(fn *ssa.Function, callIns *ssa.Call, orig sharedLoadOrigin) {
		if _, isTuple := callIns.Type().(*types.Tuple); isTuple {
			if callIns.Referrers() == nil {
				return
			}
			for _, ref := range *callIns.Referrers() {
				if ext, ok := ref.(*ssa.Extract); ok && ext.Tuple == callIns && ext.Index == 0 {
					add(fn, ext, orig)
				}
			}
			return
		}
		add(fn, callIns, orig)
	}

	for _, fn := range fns {
		if len(fn.Blocks) == 0 {
			continue
		}
		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			callIns, ok := ins.(*ssa.Call)
			if !ok {
				return
			}
			rc, has, cut := st.resolveCallContractCut(fn, &callIns.Call)
			if !has || !rc.sharedReadOnlyLoad {
				// None of the callees found returns loaded memory; one the trace did not reach
				// may, and a write through the result is then not seen.
				res := callIns.Call.Signature().Results()
				if cc := &callIns.Call; cc.IsInvoke() && !st.capMethodFor(cc.Value.Type(), cc.Method.Name()).loads {
					cut = false // no method that could stand behind it returns loaded memory
				}
				if cut && res.Len() > 0 && !st.cls.Shareable(res.At(0).Type()) {
					st.report(posOf(callIns, callIns), ImmCut, fmt.Sprintf(
						"what this call may run could not be followed to the end (%s), so whether its result is memory loaded from a shared container is not known, and writes through the result are not checked",
						originCutNote()))
				}
				return
			}
			desc := rc.displayName
			if desc == "" {
				desc = "shared atomic load"
			}
			seedCallResult(fn, callIns, sharedLoadOrigin{
				desc: desc,
				pos:  callIns.Pos(),
			})
		})
	}
	if len(queue) == 0 {
		return
	}

	type lineKey struct {
		file string
		line int
	}
	reported := map[lineKey]bool{}
	once := func(pos token.Pos) bool {
		p := st.pass.Fset.Position(pos)
		k := lineKey{p.Filename, p.Line}
		if reported[k] {
			return false
		}
		reported[k] = true
		return true
	}

	emit := func(ins ssa.Instruction, orig sharedLoadOrigin, detail string) {
		// Where ins has no position (sharedLoadPos), the finding is reported at the Load, and that
		// line does not tell two findings apart: their messages do (reportRelated).
		pos, located, ok := st.sharedLoadPos(ins, orig)
		if !ok || (located && !once(pos)) {
			return
		}
		prevAt := st.transferAt
		st.transferAt = orig.pos
		st.report(pos, Imm, detail)
		st.transferAt = prevAt
	}

	// Findings are emitted only after the origins reach their fixpoint: a hatch is recorded as used
	// by a muted finding, and a muted finding made while an unhatched origin was still on its way
	// (it arrives later through a longer call chain) would count the hatch as used for a write
	// that is then reported anyway. So a function is processed in two passes, and each does one
	// thing: the first hands shared values on (add) and reports nothing, the second reports (emit)
	// and hands nothing on. Everything process calls takes the two as arguments, so the helpers in
	// forward.go follow the pass they are called in.
	process := func(fn *ssa.Function, emitting bool) {
		add, emit, seedCallResult := add, emit, seedCallResult
		if emitting {
			add = func(*ssa.Function, ssa.Value, sharedLoadOrigin) {}
			seedCallResult = func(*ssa.Function, *ssa.Call, sharedLoadOrigin) {}
		} else {
			emit = func(ssa.Instruction, sharedLoadOrigin, string) {}
		}
		origins := shared[fn]
		roots := make(map[ssa.Value]string, len(origins))
		for v, o := range origins {
			roots[v] = o.desc
		}
		rootOf := func(v ssa.Value) (ssa.Value, bool) {
			return st.sharedLoadRoot(v, roots)
		}

		bodyFn := canonicalBodyFn(fn)
		hasRetForward := st.contracts != nil && len(st.contracts.retForwards[bodyFn]) > 0

		ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
			defer st.sharedLoadCut(ins)()
			if _, ok := spawnOf(ins); ok {
				return
			}
			if w, ok := writeOf(ins); ok {
				if _, guarded := st.slotOf(w.addr); guarded {
					return
				}
				if root, ok := rootOf(w.addr); ok {
					orig := origins[root]
					emit(ins, orig, fmt.Sprintf(
						"write through shared value loaded from %s%s; published atomic values are read-only once shared",
						orig.desc, st.at(orig.pos)))
				}
				return
			}
			if ret, ok := ins.(*ssa.Return); ok && len(ret.Results) > 0 && !hasRetForward && st.contracts != nil {
				if root, ok := rootOf(ret.Results[0]); ok {
					orig := origins[root]
					for _, site := range st.contracts.callSitesOf[bodyFn] {
						if callIns, ok := site.ins.(*ssa.Call); ok {
							seedCallResult(site.caller, callIns, orig)
						}
					}
				}
				return
			}
			c, ok := ins.(ssa.CallInstruction)
			if !ok {
				return
			}
			cc := c.Common()
			for _, a := range cc.Args {
				// Every closure the argument may be: the callee may call any of them.
				for _, mc := range closureCandidates(a) {
					if argFn, ok := mc.Fn.(*ssa.Function); ok && len(argFn.Blocks) > 0 && st.followable(argFn) {
						st.forwardShared(ins, argFn, nil, mc.Bindings, origins, rootOf, add, emit)
						for j, b := range mc.Bindings {
							if root, ok := rootOf(b); ok && j < len(argFn.FreeVars) {
								add(argFn, argFn.FreeVars[j], origins[root])
							}
						}
					}
				}
			}
			if cc.IsInvoke() {
				st.propagateSharedToMethods(ins, fn, cc, origins, rootOf, add, emit)
				return
			}
			callee, bindings := directCallee(cc.Value)
			if callee != nil {
				st.propagateSharedToCallee(ins, cc, callee, bindings, origins, rootOf, add, emit)
				return
			}
			q := st.ask()
			leaves, _ := q.origins(fn, cc.Value)
			if q.cut && slices.ContainsFunc(cc.Args, func(a ssa.Value) bool { _, shared := rootOf(a); return shared }) {
				// The callees found are checked below; the ones the trace did not get to are not.
				st.report(posOf(ins, ins), ImmCut, fmt.Sprintf(
					"which functions the value called here may be could not be followed to the end (it comes through more than %d steps or from more than %d values), so what the ones not reached write through the shared value passed to them is not checked",
					originDepth, originBudget))
			}
			for _, lf := range leaves {
				switch x := lf.v.(type) {
				case *ssa.Function:
					st.propagateSharedToCallee(ins, cc, x, nil, origins, rootOf, add, emit)
				case *ssa.MakeClosure:
					if mcFn, ok := x.Fn.(*ssa.Function); ok {
						st.propagateSharedToCallee(ins, cc, mcFn, x.Bindings, origins, rootOf, add, emit)
					}
				}
			}
		})
	}

	for len(queue) > 0 {
		fn := queue[0]
		queue = queue[1:]
		enqueued[fn] = false
		process(fn, false)
	}
	// Every function that holds shared values is reported on, in the order they first held one:
	// that includes closures and the like that are not in fns.
	for _, fn := range order {
		process(fn, true)
	}
}

func (st *state) propagateSharedToCallee(
	ins ssa.Instruction,
	cc *ssa.CallCommon,
	callee *ssa.Function,
	bindings []ssa.Value,
	origins map[ssa.Value]sharedLoadOrigin,
	rootOf func(ssa.Value) (ssa.Value, bool),
	add func(*ssa.Function, ssa.Value, sharedLoadOrigin),
	emit func(ssa.Instruction, sharedLoadOrigin, string),
) {
	callee = canonicalBodyFn(callee)
	if callee == nil {
		return
	}
	// What a synthesised wrapper forwards to is checked here, at the call that enters it.
	st.forwardShared(ins, callee, cc.Args, bindings, origins, rootOf, add, emit)
	if len(callee.Blocks) == 0 || !st.followable(callee) {
		sum := st.summary(callee)
		if sum.pessimistic {
			return
		}
		for i, a := range cc.Args {
			if !sum.writes(i) || st.cls.Shareable(a.Type()) {
				continue
			}
			if _, guarded := st.slotOf(a); guarded {
				continue
			}
			if root, ok := rootOf(a); ok {
				orig := origins[root]
				emit(ins, orig, fmt.Sprintf(
					"shared value loaded from %s%s is passed to %s, which writes it; published atomic values are read-only once shared",
					orig.desc, st.at(orig.pos), calleeName(callee)))
				return
			}
		}
		return
	}
	for i, a := range cc.Args {
		if i >= len(callee.Params) {
			break
		}
		if root, ok := rootOf(a); ok {
			add(callee, callee.Params[i], origins[root])
		}
	}
	for j, b := range bindings {
		if root, ok := rootOf(b); ok && j < len(callee.FreeVars) {
			add(callee, callee.FreeVars[j], origins[root])
		}
	}
}

func (st *state) sharedLoadRoot(v ssa.Value, roots map[ssa.Value]string) (ssa.Value, bool) {
	// If v passes through an interface assertion/extraction to a shareable or //gosree:imm type,
	// stop here: shareable payloads are safe to use concurrently and checkImmStores already owns
	// //gosree:imm field checks.
	cur := v
	for range 16 {
		if cur == nil {
			break
		}
		switch cur.(type) {
		case *ssa.TypeAssert, *ssa.ChangeInterface, *ssa.Extract:
			if st.cls.Shareable(cur.Type()) {
				return nil, false
			}
		}
		switch x := cur.(type) {
		case *ssa.FieldAddr:
			if _, guarded := st.guardedAt(x); guarded {
				return nil, false
			}
			cur = x.X
		case *ssa.IndexAddr:
			cur = x.X
		case *ssa.Slice:
			cur = x.X
		case *ssa.TypeAssert:
			cur = x.X
		case *ssa.ChangeInterface:
			cur = x.X
		case *ssa.Extract:
			cur = x.Tuple
		default:
			cur = nil
		}
	}
	return st.sharedLoadWalk().root(v, roots)
}

// takesAddress reports whether ins uses addr, the address of a variable or of a part of one, for
// something other than reading or writing through it: stores it, hands it to a call, returns it,
// slices it. The address of a field or an element is followed to its own uses.
func takesAddress(ins ssa.Instruction, addr ssa.Value) bool {
	switch x := ins.(type) {
	case *ssa.UnOp:
		return x.Op != token.MUL
	case *ssa.Store:
		return x.Val == addr
	case *ssa.DebugRef:
		return false
	case *ssa.FieldAddr, *ssa.IndexAddr:
		part := ins.(ssa.Value)
		if refs := part.Referrers(); refs != nil {
			for _, r := range *refs {
				if takesAddress(r, part) {
					return true
				}
			}
		}
		return false
	}
	return true
}

// invokedThrough adds to names the methods that f, a function the compiler synthesised (the wrapper
// of a method value, the thunk of a method expression, the wrapper of a promoted method), calls
// through an interface. A function written in the source is read where it is scanned and adds
// nothing here.
func invokedThrough(f *ssa.Function, names []string) []string {
	if f.Synthetic == "" {
		return names
	}
	ssautil.ForEachInstr(f, func(ins ssa.Instruction) {
		if c, ok := ins.(ssa.CallInstruction); ok && c.Common().IsInvoke() && !slices.Contains(names, c.Common().Method.Name()) {
			names = append(names, c.Common().Method.Name())
		}
	})
	return names
}
