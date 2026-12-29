# GoSree (`gosree`) Rules & Diagnostics Reference

[← README](../README.md) | [Architecture](ARCHITECTURE.md) | [Rules](RULES.md) | [Directives](DIRECTIVES.md) | [Borrow & NLL](BORROW_CHECKING_AND_NLL.md) | [Concurrency](CONCURRENCY_MODEL.md) | [Error Discipline](ERROR_DISCIPLINE.md) | [Tooling](TOOLING_AND_ERASURE.md)

---

This document provides a comprehensive reference for all diagnostic codes emitted by **GoSree** (`gosree`). Each rule includes its formal semantics, concurrency rationale, failing code examples, and idiomatic remediation patterns.

---

## Diagnostic Code Summary

`cmd/gosree` and `cmd/gosree-gate` register all seven analyzers from `internal/pipeline.Analyzers()` by default: `safeannot`, `safeunsafe`, `safeownership`, `borrow`, `safeerr`, `syncproto`, and `safestale`.

| Code | Subsystem | Description |
|---|---|---|
| **[SAFE001](#safe001-unsafe-operations-ban)** | `passes/unsafeban` | Use of `unsafe`, assembly, cgo, or unsafe reflection |
| **[SAFE002](#safe002-unowned-value-crossing-boundary)** | `passes/ownership` | Unowned memory crossing to another goroutine |
| **[SAFE003](#safe003-use-after-move)** | `passes/ownership` | Value used after ownership was moved |
| **[SAFE004](#safe004-moved-value-escapes-elsewhere)** | `passes/ownership` | Moved value also escapes into globals, returns, or callees |
| **[SAFE005](#safe005-deep-immutability-violation)** | `passes/ownership` | Immutability invariant violated on `//gosree:imm` type |
| **[SAFE006](#safe006-package-global-mutation)** | `passes/ownership` | Package variable mutated outside `init()` without mutex guard |
| **[SAFE007](#safe007-malformed-directive)** | `internal/annot` + `internal/annot/stale` | Malformed, mispositioned, unknown, or unresolvable directive, or a stale `//gosree:unsafe` escape hatch (reported by `safestale`, which `cmd/gosree` and `cmd/gosree-gate` run by default) |
| **[SAFE008](#safe008-self-racing-handler-writes)** | `passes/ownership` | HTTP handler writes shared receiver or captured memory |
| **[SAFE009](#safe009-guarded-memory-access-violation)** | `passes/ownership` | Guarded memory accessed without holding required mutex |
| **[SAFE010](#safe010-atomic-discipline-violation)** | `passes/ownership` | Plain read or write of memory that is also written through `sync/atomic` |
| **[SAFE011](#safe011-broken-interface-promise)** | `passes/ownership` | A value gets into an interface type with a `//gosree:noescape` method, and its own method is not seen to keep that promise |
| **[BORROW001](#borrow001-second-class-borrow-storage-violation)** | `passes/borrow` | Second-class borrow stored in struct field or package global |
| **[BORROW002](#borrow002-conflicting-borrows)** | `passes/borrow` | Conflicting simultaneous mutable or aliased borrows (NLL) |
| **[BORROW003](#borrow003-owner-mutation-during-active-borrow)** | `passes/borrow` | Owner mutated or moved while active borrow exists |
| **[BORROW004](#borrow004-dangling-stack-reference-return)** | `passes/borrow` | Function returns reference to local stack allocation |
| **[CAP003](#cap003-stack-scoped-borrow-concurrency-escape)** | `passes/ownership` | Stack-scoped borrow crosses goroutine or channel boundary |
| **[ERR001](#err001-must-use-error-return-discarded)** | `passes/errcheck` + `rust/gosree-errsolve` | Error return silently discarded as statement, `go`, or `defer` (`#[must_use]`) |
| **[ERR002](#err002-unchecked-companion-result-unwrap)** | `passes/errcheck` + `rust/gosree-errsolve` | Companion value of `(T, error)` used after `_` discard or before proving `err == nil` |
| **[ERR003](#err003-shadowed-overwritten-or-inverted-error)** | `passes/errcheck` + `rust/gosree-errsolve` | Error lost via inner `err :=` shadow, unread overwrite, or `if err != nil { return nil }` |
| **[ERR004](#err004-typed-nil-concrete-error-interface-boxing)** | `passes/errcheck` + `rust/gosree-errsolve` | Concrete `*T` error pointer that may be `nil` boxed into an `error` interface |
| **[ERR005](#err005-writable-resource-close-error-discarded)** | `passes/errcheck` + `rust/gosree-errsolve` | `Close()` / `defer f.Close()` on writable or written resource discards flush error |
| **[SYNC001](#sync001-concurrent-channel-send-or-close-violation)** | `passes/syncproto` | Concurrent channel send-vs-close or double-close across goroutines or helper callees |
| **[SYNC002](#sync002-non-copyable-sync-primitive-overwrite-or-copy)** | `passes/syncproto` | Overwrite or by-value copy of a shared non-copyable `sync` or `sync/atomic` primitive, or a receiver or parameter that is one by value |
| **[SYNC003](#sync003-waitgroup-add-racing-with-wait)** | `passes/syncproto` | `sync.WaitGroup.Add` called in a child goroutine concurrently with `Wait` without a synchronization barrier, or `Done` on a local `WaitGroup` that nothing calls `Add` on |
| **[SYNC004](#sync004-mutex-locked-twice-or-unlocked-when-not-locked)** | `passes/syncproto` | `Lock` of a `sync.Mutex` or `sync.RWMutex` that the function already holds, or `Unlock` of one that is certainly not locked |

Every finding makes the `gosree` driver exit with status 3 (`cmd/gosree/preflight.go`: 0 clean, 1 failed, 2 usage, 3 findings); diagnostics carry no separate severity levels.

---

## SAFE001: Unsafe Operations Ban

### Semantics
`SAFE001` flags any operation that bypasses Go's type or memory safety:
- `unsafe.Pointer`, `unsafe.Add`, `unsafe.Slice`, `unsafe.SliceData`, `unsafe.String`, `unsafe.StringData`, including via dot-import (`. "unsafe"`). `unsafe.Sizeof`, `Alignof` and `Offsetof` are compile-time constants and stay allowed.
- Cross-package `unsafe.Pointer` exposure: exported type aliases of `unsafe.Pointer`, defined types whose underlying type is `unsafe.Pointer`, function parameters or return values carrying `unsafe.Pointer`, package variables exposing `unsafe.Pointer`, and map keys/values or interface method signatures that embed `unsafe.Pointer`.
- Cgo invocations (`import "C"`). When the package is loaded, cgo has already replaced the import with generated files, so in a run against a cgo package the findings (`//go:linkname`, `//go:noescape`, functions without a body, `unsafe.Pointer`) are reported at positions inside cgo's generated files in the Go build cache, not at the `import "C"` line. The `cgo (import "C") bypasses Go's memory safety` message exists in `passes/unsafeban` but was not observed in this run.
- Compiler directives that alter linkage or escape analysis (`//go:linkname`, `//go:noescape`).
- Go 1.28 cgo bindings (`GOEXPERIMENT=cgobindings`): the pragmas `//cgo:dynload`, `//cgo:func` and `//cgo:var`, and uses of `runtime/cgo.Open` and `runtime/cgo.Library`. `runtime/cgo.Handle` stays allowed. As with other cgo code, the go command replaces the file before analysis and drops the pragmas, so a loaded package is reported at `cgo.Open`, `cgo.Library` and the generated files; the pragmas are reported where the source itself is analysed.
- Assembly functions declared without a Go body (`func asmFunc()`).
- Raw system calls: `syscall.Syscall*` and `syscall.RawSyscall*`, whose arguments are untyped addresses. The functions of the same names in `golang.org/x/sys` are not recognized.
- Calls through reflection, which the other rules cannot follow: the `reflect.Value` methods `Call`, `CallSlice` and `MethodByName`.
- Reflection that writes or exposes raw memory: `reflect.NewAt`, `Copy`, `Swapper`, `SliceAt`, `Select`, `SliceHeader`/`StringHeader`, and the `reflect.Value` methods `Set*`, `UnsafeAddr`, `UnsafePointer`, `Pointer`, `Addr`, `Clear`, `Grow`, `Send`, `TrySend`.

The `reflect.Value` methods count on an interface receiver too, when `reflect.Value` implements the interface and the package imports `reflect`, or when another package visibly puts a `reflect.Value` there: it declares the interface and converts one to it (by assigning, returning, passing or sending it, or in a composite literal), or it returns one from a function this package uses.

**Files the build leaves out.** Go files that a `//go:build` line, a `GOOS`/`GOARCH` suffix or a missing cgo keeps out of the package are checked for `SAFE001` as well, by syntax alone, in the standalone driver, `go vet` and `gosree-gate`. No other rule runs on them. A `reflect.Value` is recognized there only when the file itself declares the variable as one or assigns it from a `reflect` constructor. A file that does not parse is itself a finding, because it was not checked. A directory whose files are all left out is not covered: run with the `GOOS` or `-tags` that includes them.

Unsafe memory operations bypass static capability guarantees and permit arbitrary memory corruption and type confusion.

### Failing Example
```go
package example

import "unsafe"

func Cast(p *int) *float64 {
    // SAFE001: unsafe.Pointer bypasses Go's memory safety; wrap it in //gosree:unsafe(SAFE001) <reason>
    return (*float64)(unsafe.Pointer(p))
}
```

### Passing Remediation
```go
package example

import "math"

func Cast(p *int) uint64 {
    // Standard type-safe conversions or explicit bit conversions
    return math.Float64bits(float64(*p))
}
```

---

## SAFE002: Unowned Value Crossing Boundary

### Semantics
A value crossing to another goroutine (via `go f(x)`, channel send `ch <- x`, or call to a parameter marked `//gosree:iso`) must be **uniquely owned**. A value is not owned if it:
- Aliases an incoming parameter of the caller.
- Aliases a package-level global variable.
- Aliases a return value that the callee may still reference.

A function literal does not own what it captured, unless it is itself the body of a goroutine. But a literal that is called in one place and otherwise unused (`func() { ch <- j }()`, or `send := func() { ch <- j }; send()`), and the body of a `range` over a function that is known to run it there and then, are checked as part of the function around them: what they move is moved in that function, and a later use is reported there as [`SAFE003`](#safe003-use-after-move). A receive ends such a move only if the goroutine was started in the same function or literal, and so does a `Wait` for goroutines that a `go` statement or a helper started. For those that `Go` of a `sync.WaitGroup`, or `Go` or `TryGo` of an `errgroup.Group`, started, a `Wait` in the function around the literal or the loop ends it too, if the group is a local variable of that function or, for an `errgroup.Group`, a pointer in one that is set once, and if the function that was started makes no function literal that uses captured variables other than one it defers or calls in place: a further goroutine may run that later. A literal that is called in several places, deferred, or called through a variable that another literal captured is checked alone. So is what lies deeper than 16 literals, or beyond 512 blocks of them in one function (`maxInlineDepth`, `maxInlineBlocks`).

The function around such a literal owns what the literal captured for one goroutine only. A call in the literal that starts a function literal which may write that memory, or uses it while the call also runs something that writes it, is still `SAFE002` unless the call is seen to start it once and to hand the memory to nothing else (`func() { each(8, func(int) { x.N++ }) }()`). The same holds for a value the call is given and hands to a goroutine (`func() { two(x, x) }()`), for what the literal was passed instead of capturing it, and for a function that is itself started with `go` and starts more (`func() { go par(f, g) }()`). So is the registration of a handler that may write it where `SAFE008` finds no write to report.

What such a call shares is ruled out in two ways. Two callbacks that use different fields of one captured variable share nothing, but only while no other pointer is followed: `x.P.N` and `x.Q.N` may be the same variable, unless their types say that they cannot be. And a callback that is started many times may use the element of a captured slice whose index is its own parameter (`each(n, func(i int) { out[i] = f(i) })`), if the helper is seen to call it once in each goroutine, with the count of a loop that takes no value twice; if the element, where it leads to other memory, is only stored to (`ps[i].N++` may write one `T` for two values of `i`); and if the callback uses nothing else that may lead to the same slice.

A `range` over a function also does what the iterator does to what it captured, which for `range t.each` is `t`: what the iterator writes, reads, keeps, unlocks or moves counts as done by the loop. If the body moves `t` and leaves the loop, the iterator may still use `t` before it returns, and that is `SAFE003` at the `range`.

Known miss: a goroutine that only uses a channel, `sync` or `sync/atomic` pointer, `testing.TB`, `*log.Logger`, `*slog.Logger` or `*regexp.Regexp` field of memory the function does not own (`go func() { <-p.ch }()`) is not reported, so a caller reassigning that field while the goroutine reads it is missed (pinned in `TestSyncOrChanFieldOfAParameterIsAKnownMiss`).

> [!NOTE]
> **Diagnostic Category: `SAFE002-incomplete`**
> Emitted with `Diagnostic.Category = "SAFE002-incomplete"` (message prefix `SAFE002: `) at a call whose callees could not all be found: it calls a function value, or hands one to a function that calls it, or calls an interface method, and the trace of what that value may be was cut (it comes through more than 14 steps or from more than 96 values). Whether the call publishes an argument (stores it in a `sync.Map`, an `atomic.Pointer`, a `sync.Pool`) is then known only for the callees the trace reached, so `SAFE002`, `SAFE003` and `SAFE004` were not checked for the others, and the call says so instead of passing. It is reported only where the call passes an argument a callee could publish (not a constant, not a value that is safe to share, not one the callees found already publish), and for an interface method only where something of that name and signature could publish: a container's method (the signature is compared where the package itself imports `sync` or `sync/atomic`; elsewhere the name decides), or a method of the package under analysis that publishes an argument or hands one to a function it is given. A call of an interface method is checked through the method of each type its receiver may be: the container's, or the package's own method as a direct call of it would be; of a method declared in another package, other than the containers', the call knows nothing that it publishes or loads (read from the code; no test). A value counts as frozen when published only if the method of every such type freezes it and the types are all known; the result of an interface method is never taken as the caller's own. Call the function directly, narrow the set of functions the variable can hold, or mark the line `//gosree:unsafe` with the reason.

### Failing Example
```go
package example

type Job struct{ ID int }

func Forward(ch chan *Job, j *Job) {
    // SAFE002: parameter j is sent on a channel but is not owned here: the caller
    // still holds it (mark the parameter //gosree:iso to take ownership)
    ch <- j
}
```

### Passing Remediation
```go
package example

type Job struct{ ID int }

//gosree:iso j
func Forward(ch chan *Job, j *Job) {
    // Parameter j is uniquely owned by Forward; caller transfers ownership
    ch <- j
}
```

---

## SAFE003: Use After Move

### Semantics
An owned value transferred to another goroutine (via `go`, channel send, or `//gosree:iso` call) or published into a concurrent standard-library container (`(*sync/atomic.Pointer[T]).Store`, `Swap`, `CompareAndSwap`, `(*sync/atomic.Value).Store`, `(*sync.Map).Store`, `LoadOrStore`, `Swap`, `(*sync.Pool).Put`, or `context.WithValue`) has moved. Any subsequent read, write, or call on that value in the sender/publisher is rejected as use-after-move.

A value put into memory marked `//gosree:guarded_by` has moved as well, by a store into a variable, field or map or by `list = append(list, v)`: it may be used while the lock is held, and not after the unlock. Before that it may itself be stored in, or appended to, other memory guarded by the same lock, but not inside a literal (`[]*T{v}`, `Event{V: v}`) or through a function such as `slices.Insert`: that is reported. All it leads to has moved with it, also the object that holds the list, if `v` points back to that. Not seen are: the elements of another slice (`append(list, more...)`); structs and arrays, which are copied, though a pointer in them is not (`append(vals, v)` with `v.p`); an append to a local that is stored later only on some paths (`l := list; if ok { l = append(l, v) }; list = l`); `slices.Insert` and the like; and an append in a function that returns the slice.

A value stored with `context.WithValue` has not moved if every use of the context is known to stay with this goroutine: it is in the function that makes the context, or in functions of the same package that the context is passed to, and none of them stores the context, returns it, starts a goroutine with it or passes it to other code. Contexts and requests made from it (`context.WithCancel`, `(*http.Request).WithContext`) are followed too. The function that made the value may then go on using it, but handing the value itself to another goroutine, or to code that may keep it, is still a use after the move. In a loop this holds only for a value that no variable takes from one round to the next. Ownership is checked as for any store: a value that others may hold already, such as one captured by a handler, loaded from a field or a map, or a parameter, is reported at `context.WithValue` (`SAFE002`).

A function of another package may hand its argument to a function it is given (`lib.Apply(start, j)`), or to a method of an interface it is given (`lib.Put(pool, j)`). The call then does with `j` what `start(j)` or `pool.Put(j)` does, and if that moves `j` to a goroutine, a use of `j` after the call is reported. Where `start`, or the method, is one of this package, its body is looked at, and these uses are not reported, because they are seen not to race:

- one where the call returned an error, if both functions return an error only when no goroutine was started: `if err := lib.Try(start, j); err != nil { j.N++ }`. In a loop the error is that of the last call: a use there of what an earlier turn started is reported (`js[0].N++`), unless there is a `Wait` before it
- one under a condition that excludes the call, if the condition is the same variable and does not change: `if async { lib.Apply(start, j) }; if !async { j.N++ }`
- one after `Wait` on the `WaitGroup` that the goroutine calls `Done` on last, directly, deferred or in a function of this package
- one of the memory of a field that the goroutine does not use, or that both only read: `j.M++`, `j.Next = nil`, `len(j.Buf)`. What a pointer, slice, map, interface or function in such a field leads to is reported (`j.Next.N = 3`, `j.Buf[0] = 3`), since it may lead back to `j`; so is any field if the goroutine itself follows a pointer that it loads, receives or gets from a function that is not seen
- the next element of a loop, `for _, j := range jobs { lib.Apply(start, j) }`, if the index only goes up or down by one, the loop is not run again over the same slice before a `Wait` (no loop around it, no `goto`), and neither the loop nor the goroutine follows a pointer in an element
- `append(started, j)` to a local slice that is not looked at before the `Wait`

The error, the condition and the next element are judged within one call of the function around `lib.Apply`. If that did not make `j` or the slice itself, but was given it, captured it or found it in a field, another call may meet the goroutine that is still running, and the use is reported, unless there is a `Wait` on every way out.

One thing is taken on trust: the elements of a slice or a map are taken to be different, unless a slice literal is seen to hold one value twice. A pointer that `append` put into a slice twice races with itself unreported.

Other reasons why a use does not race are not known here, so it is reported: two conditions that depend on each other, a semaphore, an atomic counter, a wait inside of `lib.Apply`, a slice that is made anew in every round, or the other half of a struct handed on as a whole (`lib.Apply(start, &t.a); lib.Apply(start, &t.b)`).

A value that is thrown away is read, and the race detector says so: `_ = j.N` is a use like any other. `_ = &j.N` and `for i := range j.Arr` over an array read nothing.

The body of a function or a method of a third package is not seen. When the goroutine is through with `j` is then not known, and only a race that is certain is reported, as described next. The same goes for a method of an embedded field, and for any method if `lib.Put` may wait for what it starts: if it does something else with `pool` than to call that method, such as `pool.Wait()`, calls another function or method it is given (not one of a `context.Context`), or a function value that it finds anywhere else (a callback in a field, an option, a clock; not the `cancel` of a context), receives from a channel, calls a `Wait`, or gives a channel or a `WaitGroup` to another package. For a method of this package, a lock, a log line, a counter or a test for `nil` in `lib.Put` changes nothing. For one of a third package a lock, a counter and a test for `nil` there do: then no race is reported.

If `start`, or the method, is such a one, or does not count as moving `j`, because `j` has a mutex or a channel in it, because the goroutine is given a `WaitGroup` that the caller could wait on, or because it only reads, a use is reported where the race is certain: a load or a store of the same field, where one of the two stores. It may also be the address of a field, taken by the caller (`lib.Put(pool, &w.J)`) or by the helper (`p.Put(&w.J)` in it): then a use of `w.J`, or of all of `w`, is reported, but none of its other fields. If the argument is a closure that is called on the goroutine (`lib.Run(start, func() { n++ })`), this goes for the variables it captures. There may be no branch on the way, in the two functions or on the goroutine, but one whose other side panics or returns an error. What the function that is given does before it starts the goroutine may wait, such as to take a lock. From the call to the use there may be the test of the error of the call, to where there is none, and one other branch or loop, which is taken to go there, or to run again (`if b { j.N++ }`): of two, one may exclude the other. A loop on the way in which something may wait is taken to do so,
and so is what is only done if the pool has a method, is in the map it came from, is in a slice that is not empty, or if anything but an error is not `nil` (`if s.pool != nil { s.pool.Wait() }`, or a channel that the call returned), also if the pool was taken out of there in the meantime. If the side where the call returned an error does not end, but goes on to the same place, there may be no other branch. If the call is itself made under a condition, there may be no other, unless the condition only returns or continues a loop before the call (`if j == nil { continue }`). But if the call is made under a condition, or after one that continues or ends the loop, a use in a later turn of that loop is not reported. Nor is one after the loop if a turn may go on without the call, and something else in the loop may wait: `for _, x := range xs { if x == 0 { continue }; j.N += x; lib.Put(pool, j) }`; a branch that is only taken where that one did not is dead code, and a use in it is reported. If `j` is loaded from a field or an element with a constant index (`lib.Put(pool, s.j); s.j.N++`), it is known again as long as nothing between the two may set that, for which a call of a function of any other package than a few of the standard library is enough. And there may be nothing that may wait (a channel operation, a lock, an atomic operation, `Wait`, a call through a value or an interface, a call that is given one, or the end of a function with a deferred call; but not the `Print` functions of `fmt` and `log` and `Debug`, `Info`, `Warn` and `Error` of `log/slog`). So for such a `j` a race is missed where the use depends on two conditions or the start of the goroutine on one, where it is in a later turn of a loop that may skip the call, or after such a loop if something in that may wait, where the helper also calls another function or method it is given (`lib.Run(start, stop, j)`), where the function returns an error that the caller does not test or may fail for another reason after it started the goroutine, where the function or the type behind the interface may be one of several, where one helper hands over more than 256 things, where what is passed is the `Go` of a `sync.WaitGroup` or an `errgroup.Group` itself (`lib.Run(wg.Go, f)`), where `j` is loaded a second time from an element with a variable index, from a map or by way of a second pointer (`s.in.j`), where a call of another package is between, where a function that returns an error hands `j` over twice, where the use is in a deferred call or in a function of another package that gets `j`, also `fmt.Println(j)`, where the race is on what a pointer, a slice or a map in `j` leads to (`j.P.N`), or on the elements of a `j` that is a slice, such as a buffer that is used again, unless both use the same constant index, where `j` is known by another name (`w.cur = j; lib.Put(p, j); w.cur.N++`), where `j` is returned to a caller that uses it, where a closure captures the variable `j` and it is set again later, where one loop hands over the elements of a slice and another uses them, where the goroutine gets `j` over a channel, and where a lock is taken that does not help.

One thing is taken on trust, so that ordinary middleware is clean: an `http.Handler` or `http.HandlerFunc` that is not known, as in `next.ServeHTTP(w, r.WithContext(ctx))`, is done with the request when it returns. A race with a goroutine that such a handler leaves running with the request's context is not reported. A handler from a package variable, a map or a slice, or from `http.TimeoutHandler`, which does leave one running, is not trusted. One that is wrapped in another handler, by a struct that embeds it or by `http.StripPrefix`, is trusted, whatever it does. Nor is it seen when the value reaches another goroutine inside an error, as in `go show(errors.Join(&myErr{v}))`.

> [!NOTE]
> **Diagnostic Category: `SAFE003-forkjoin`**
> Emitted with `Diagnostic.Category = "SAFE003-forkjoin"` when a use occurs after a synchronization operation (`sync.WaitGroup.Wait`, channel receive, or mutex unlock) that fails to meet all formal requirements of a [join point](CONCURRENCY_MODEL.md#3-fork-join-synchronization-recovery). The emitted diagnostic message retains the canonical `SAFE003: ` prefix and ends with a note, e.g. `SAFE003: variable j is used after it was captured by a goroutine started by (*sync.WaitGroup).Go (line N) (after a synchronisation point, but not one that joins the goroutine it was moved to)` (`passes/ownership/check.go`, `passes/ownership/testdata/src/callbacks/callbacks.go`).

### Failing Example
```go
package example

type Config struct{ Port int }

func RunWorker(ch chan *Config) {
    cfg := &Config{Port: 8080}
    ch <- cfg       // cfg moved to receiver
    println(cfg.Port) // SAFE003: composite literal is used after it was sent on a channel (line N)
}
```

### Passing Remediation
```go
package example

type Config struct{ Port int }

func RunWorker(ch chan *Config) {
    cfg := &Config{Port: 8080}
    port := cfg.Port // Read before moving
    ch <- cfg        // cfg moved
    println(port)    // OK: primitive value copied
}
```

---

## SAFE004: Moved Value Escapes Elsewhere

### Semantics
A value moved to another goroutine must not simultaneously escape through other paths in the current function:
- Stored into a package global variable.
- Retained by a callee function.
- Returned to the caller.
- Used by another function literal that the same call runs at the same time, where one of the two writes it: `par(func() { x.N++ }, func() { x.N++ })`, with a `par` that starts both. It is reported only if it is seen to race: both reach the same field, constant element or variable by the same path from the same captured variable, and nothing in either literal, nor in `par` between the two, may order them. A lock, a channel, a call of a function value or an interface method, and a call of a function of another package (its body is not in sight; `fmt`, `strings`, `time` and a few like them are known to order nothing) all may. A helper that starts one literal several times is reported in the helper, or under `SAFE002` where the call is in a literal, and not at a call written directly. The exception is a literal that writes memory it has from a getter, where a literal in the getter put memory that all calls share in the result (`twice(func() { v := c.View(); v.Labels["a"] = 1 })`): that is reported at the call. Only the memory that was put there counts: `v.N = 1` and `v.Labels = maps.Clone(v.Labels)` write the new struct that each call has for itself, and `v.Labels["a"] = 1` after the second writes the copy. It is not reported if something in the literal may order the writes, if a parameter of the literal may tell the goroutines apart (below), if the helper gives the literal to a function that is not seen to run it each time (`once.Do(f)`), if the getter writes what it is called on or uses an atomic operation, or if it is not seen what the getter stores in that field on every way.

  Where the literal uses a parameter, or the helper starts it by way of another function, that is reported only if at least two goroutines are certain to come to the write, of the same memory. A parameter that is stored, logged or used as the key of a map write is fine: `each(4, func(i int) { v.Labels["a"] = i })` is reported. A helper is followed, also into another package, if on every way through it, or in each round of one loop that only its count or range ends, it starts or calls the literal, with nothing before that but a `WaitGroup`, a `recover` or logging: `wg.Add(1); go func() { defer wg.Done(); f() }()`, `wg.Go(func() { recovered(f) })`.

  No guess is made about which way a test goes, so these race and are not reported:
  - The write comes after a test of a parameter, of anything read or computed from one, of the error or other result of a call that is given one, of a package variable, of what a call returns that may read one or is not known (`if dryRun() { return }`, `time.Since(t) > d`), or of something that a goroutine writes: `if err := j.work(); err != nil { return }; v.Labels["done"]++`, `if j == nil { return }`, `if i < 0 { panic(i) }`. The same goes for a call that is given a parameter and has a `panic` in it, for a loop that such a test may leave early, for a `range` over a function, and for a getter that is given a parameter.
  - The write is a `copy` or a `clear` whose length may differ: `copy(v.Tags, j.payload)`.
  - Something before or after the write may panic for some of the parameters (an index, a nil pointer or map, a type assertion, a division, a function that is given one and does that), and the literal or the helper has a `recover`: `defer func() { recover() }(); x := xs[i]; v.Labels["a"] = x`.
  - The helper asks anything before it starts the literal (`if ctx.Err() != nil`, `if f == nil`, `if p.closed`, `when(true, f)`), changes a field, a map or a package variable first, calls something else that is not known to be harmless, or starts it under a condition, in a loop in a loop, in a loop that waits, or by a method value (`g := wg.Go; g(f)`). Neither is one followed that wraps the literal in another for a second helper: `wg.Go(func() { safe(func() { f(i) }) })`.
  - There may be only one goroutine. The count is known to be two or more only if it is a constant of 2 or more, `len` or `cap` of something that counts as several (below), `runtime.NumCPU()` or `runtime.GOMAXPROCS(n)`, a `min`, `max`, sum or product of only those (one of these plus 1 is fine too), or a local variable that is set to nothing else. Every other count may be one, whatever it is: a field, a package variable, a parameter of the function that makes the literal, what any other call returns (`each(cfg.workers(), f)`), `n/2`, `n-1`. That is asked of each number that the helper is given and of the count of its loop, which must go from 0 by one, in a type of whole numbers that is not a type parameter.
  - There may be only one element: a list (a slice, array, map, string or channel) that is ranged over, whose length is asked or that the helper is given is plainly small (below).

  A list is taken to have more than one element unless it is plainly small at the call. A function that writes the same memory for each element of a list is a race that only waits for a second element, so it is reported also if the list happens to have one: `eachOf(load(), f)`, `each(len(cfg.Hosts), f)`, `eachOf(xs[1:], f)`. Plainly small is only what is written there, or what a local variable is set to by every store, also where a literal captures it:
  - `nil`, or a literal or variadic list with fewer than two elements;
  - an array type of length 0 or 1;
  - `make` with a constant length or capacity below 2, if nothing is seen to be added to it;
  - a part that can have only one element: `xs[:1]`, `xs[k:k+1]`, `xs[len(xs)-1:]`.

  Fields, package variables, elements of other lists, parameters, results of functions (`slices.Clone` too) and `append` all count as more than one. `each(runtime.NumCPU(), f)` is reported also if that is one. A literal that uses no parameter and that the helper itself starts in a loop is reported without a question about the count.

### Failing Example
```go
package example

type Item struct{ Data string }

var cache *Item

func Process(ch chan *Item) *Item {
    item := &Item{Data: "fresh"}
    ch <- item      // Moved to goroutine
    cache = item    // SAFE004: composite literal is sent on a channel but also escapes: stored in package variable cache
    return item
}
```

> [!NOTE]
> The same function also reports `SAFE002` (the literal may alias `cache`), `SAFE003` on the later use, and `SAFE006` at `cache`'s declaration, because those rules each see the same defect. The `return item` line produced no separate diagnostic when run.

### Passing Remediation
```go
package example

type Item struct{ Data string }

func Process(ch chan *Item) {
    item := &Item{Data: "fresh"}
    ch <- item // Moved cleanly; no secondary escape
}
```

---

## SAFE005: Deep Immutability Violation

### Semantics
Types declared `//gosree:imm` must be deeply immutable:
- Every field must be unexported (otherwise `field Host is exported, so other packages could write it`).
- Field types must be pointer-free primitives, strings, channels of shareable types, or pointers to other verified `//gosree:imm` types.
- Slices, maps, and interface fields are disallowed unless guarded by `//gosree:guarded_by`.
- Values of an `imm` type are only written by their composite literal; any other field write is reported as `SAFE005`.
- A value frozen by [`//gosree:frozen`](DIRECTIVES.md#29-gosreefrozen-frozen-value), or a field marked [`//gosree:ro`](DIRECTIVES.md#210-gosreero-read-only-field), is not written afterwards. Neither makes a type or a value shareable. Reading a frozen value beside goroutines that read it is not `SAFE003` in the function that froze it, where it is proved that none of them, and nothing they call, can write or keep it, and that nobody else has the errors and containers in it, or what was put in those. What the proof takes for granted is in the first link, under Limits.
- Memory loaded from concurrent containers (`(*sync/atomic.Pointer[T]).Load`, `(*sync/atomic.Value).Load`, `(*sync.Map).Load`) carries an `\imm` read-only capability: attempting to modify loaded fields, slice elements, or map entries without synchronization is reported as `SAFE005`. This also holds in a function that is given the loaded value inside a struct or an array passed by value.

> [!NOTE]
> **Diagnostic Category: `SAFE005-incomplete`**
> Emitted with `Diagnostic.Category = "SAFE005-incomplete"` (message prefix `SAFE005: `) where the check gave up before it had an answer: the walk back from a written value to the `Load` it may have come from visited 4096 values, or took 16,777,216 steps through the functions it met, or met more than 256 structs held in interfaces, without reaching an end. The check found no write through loaded memory there and did not rule one out, and says so at that line instead of passing it. Split the expression, or mark the line `//gosree:unsafe` with the reason it is safe.
> The same category is reported at a function whose returns the check could not settle: a function that calls itself with two pointer parameters swapped gives a different answer for "what does it return" on every pass, and after 8 passes the last answer is used. A write to `imm` memory through that function's result may then be missed or reported against the wrong value.
> And it is reported at a call through a function value that passes shared loaded memory, where the trace of which functions the value may be was cut (it comes through more than 14 steps or from more than 96 values): the ones found are checked for writes, the others are not. A callee the trace cannot find for any other reason is not reported. The same holds for a call of an interface method that passes shared loaded memory, as an argument or as its receiver: the check follows it into the method of each type the receiver may be, reports a trace of the receiver that was cut, and says nothing about types it cannot see (a receiver that comes in from outside the package).
> The same cut is reported at a call whose result one of the callees not reached may have loaded from a shared container: writes through that result are then not checked. It is reported only where the result is of a type that is not safe to share, and for an interface method only where a loading method of that name and signature exists: a container's, or one of the package under analysis that returns loaded memory (compared under the same condition as for `SAFE002-incomplete`). A method of the package that returns what a container holds makes its result loaded memory when it is called through an interface as when it is called directly.

### Failing Example
```go
package example

//gosree:imm
type ServerConfig struct {
    host string
    tags []string // SAFE005: //gosree:imm type ServerConfig is not immutable: field tags has type []string, which can hold shared mutable memory (...)
}
```

### Passing Remediation
```go
package example

//gosree:imm
type ServerConfig struct {
    host string
    port int
    // Unexported, pointer-free and string fields only
}
```

---

## SAFE006: Package Global Mutation

### Semantics
Package-level global variables must not be mutated outside package `init()` functions unless protected by a declared mutex guard (`//gosree:guarded_by <mu>`). The diagnostic is reported once at the global variable's declaration, with all mutation sites listed as related positions.

A write to a variable of **another package** (`http.DefaultClient.Timeout = d`, `lib.Table[k] = v`, `lib.Shared().Name = s` where `Shared` returns a package variable) is reported where it is written, because the package that declares the variable is analysed without the ones that import it:

- `//gosree:guarded_by` on an exported variable is checked in importers by `SAFE009`, and `//gosree:unsafe(SAFE006)` at the declaration accepts their writes.
- A call that is handed the variable counts as a write only if the callee is known and was seen to write it. Interface methods, unknown functions, variables of the standard library, and types that hold a `sync` or `sync/atomic` value are left out.
- A write that runs before the package has started a goroutine is not reported: `flag.Usage = usage` or `http.DefaultClient.Timeout = t` at the start of `main` or in a function only called from there. In a test file this goes for all code that is not started on another goroutine, up to the first `go` statement or `t.Parallel()`, and a write in a `defer` or `t.Cleanup` counts as made where that is registered. A subtest given to a helper of the same package that only passes it on to `t.Run` counts as given to `t.Run`. A goroutine that a function of another package starts for itself is not seen, so a write after such a call is not reported either.

Three kinds of writes that lead back to a package variable are not reported:

- **Elements of a map under a lock.** Writes to elements (`counters[k].n++`) in the package of the map, when one mutex is held for writing at all of them, and is held wherever the package uses the same fields. It is a package variable or a field of the element. This is for fields of the element only, since a map, slice or other object that a field holds may be held elsewhere as well: after `c := counters[k]; c.mu.Lock()`, `c.n++` is covered, and `c.parent.total++` and `c.byName[s] = 1` are not. An element that is given to another package or to an interface without the lock (`fmt.Println(c)`) is a use without it. Uses in tests, and those that other packages make of an exported variable or field, are not looked at. A write to the map itself, or to a variable that is no element, still needs `//gosree:guarded_by`.
- **Private copies.** After `cfg := lib.Default; cfg.Env = maps.Clone(cfg.Env)`, the map in `cfg.Env` is the function's own, and the fields that were not replaced are still shared. What the field is given has to be seen to be new: `make`, a literal, the address of a local copy, `append` to one of these or to `nil`, `Clone` of the standard library, or a function of the package that returns one. Only the memory itself is new, not what it leads to: after `cfg.Peers = maps.Clone(cfg.Peers)`, `cfg.Peers[k] = p` is not reported and `cfg.Peers[k].Weight++` is. This also holds for the result of a function that does so, in another package too.
- **An argument given back.** A function that returns its argument, and a package variable only when that is `nil`, returns the caller's own value when it is called with a new one: `lib.OrDefault(&lib.Config{}).Name = "n"`. A write to what a field of the result leads to is still reported, since the function may have filled the field in from the variable.

A package variable written only during initialisation can be published in a composite literal through a concurrent container (`liveCfg.Store(&Config{Table: routes})`) without `SAFE002`/`SAFE004`. This holds only while the variable stays init-only: if its memory escapes anywhere outside `init` (returned, stored in another package variable, or passed to a callee that may keep it), it is treated as mutable and the publish is reported (`markEscapedGlobals` in `passes/ownership/globals.go`). Passing it to a `fmt` or `log` printing call does not count as an escape, unless a type the call would reach has a `String`, `Error`, `Format`, `GoString` or `Write` method, or is an interface. Fmt could run such a method, and the method could keep the value.

> [!NOTE]
> **Diagnostic Category: `SAFE006-incomplete`**
> Emitted with `Diagnostic.Category = "SAFE006-incomplete"` (message prefix `SAFE006: `) where the walk from a written or handed-over value back to the package variable it may come from visited 4096 values without reaching an end. That walk goes into the functions whose results it meets, which is why it has a budget. The check did not find a package variable there and did not rule one out, and says so at that line instead of passing it. Split the expression, or mark the line `//gosree:unsafe` with the reason it is safe.

### Failing Example
```go
package example

// SAFE006: package variable counter is written outside init
var counter int

func Increment() {
    counter++
}
```

### Passing Remediation
```go
package example

import "sync"

var mu sync.Mutex
var counter int //gosree:guarded_by mu

func Increment() {
    mu.Lock()
    counter++
    mu.Unlock()
}
```

---

## SAFE007: Malformed Directive

### Semantics
Emitted when a `//gosree:` directive (see [DIRECTIVES.md](DIRECTIVES.md)) is syntactically invalid, misplaced, or refers to nonexistent symbols. A malformed directive has no effect at all:
- Unknown verb (`unknown directive //gosree:isoo (known: unsafe, iso, imm, guarded_by, holds, mub, rob, mut, ref, noescape, frozen, ro)`).
- Near-miss spelling: a comment whose text after the marker starts with `gosree:` in any letter case but is not a valid directive (`// gosree:iso p`, `//Gosree:holds mu`, `/* gosree:mut */`). The message is `"// gosree:iso p" is not a gosree directive, so it has no effect: write it as //gosree:iso p (no space after the slashes, lower case)`. Prose such as `// gosree: this lock is held` is left alone (`internal/annot/nearmiss.go`).
- `unsafe` without a reason, or with a reason that has no letter or digit.
- `iso`/`mub`/`rob` naming a name that is not a parameter, or two conflicting capabilities on one variable.
- A borrow directive attached to something other than a function or assignment (for example a struct field).
- Stale `//gosree:unsafe` (it mutes no finding): produced by the `safestale` analyzer (`internal/annot/stale`), which requires the six preceding analyzers and is registered and run by default by `cmd/gosree` and `cmd/gosree-gate`.
- Guarded-by referencing a nonexistent mutex, a non-mutex, or guarding an exported field.
- Guarded-by target variable is not in scope.
- Directive attached to a node it does not support (`//gosree:iso` above a `var`: `must be in a function's doc comment`; `//gosree:imm` outside a type declaration; `//gosree:unsafe` with nothing to attach to: `is not attached to a statement or declaration`).
- `//gosree:holds` naming a selector path (`in.mu`): `//gosree:holds needs one mutex name`.

### Failing Example
```go
package example

import "sync"

type Store struct {
    mu sync.Mutex
    // SAFE007: //gosree:guarded_by names "mu_nonexistent", which is not a field of this struct
    data map[string]int //gosree:guarded_by mu_nonexistent
}
```

### Passing Remediation
```go
package example

import "sync"

type Store struct {
    mu   sync.Mutex
    data map[string]int //gosree:guarded_by mu
}
```

---

## SAFE008: Self-Racing Handler Writes

### Semantics
HTTP request handlers run concurrently across incoming requests. The check fires at the handler's **registration** (`http.Handle`, `http.HandleFunc`, `(*ServeMux).Handle/HandleFunc`, ...), not at a `ServeHTTP` declaration with no registration. It also finds a handler that is registered from a map, a slice, an array or a local variable, or that a function returned together with an error, and one that a function literal registers which captured it or is called with it (`reg := func(p string, h http.HandlerFunc) { mux.HandleFunc(p, h) }`). A write to memory shared across invocations (the receiver, or variables the handler closure captured) is flagged as `SAFE008` unless the field is `//gosree:guarded_by` (then `SAFE009` governs). Passing shared memory to an interface method or a dynamic call is reported too (`captured variable count is passed to a dynamic function call, which may write it, by a handler registered with ...`). A write to a package variable is `SAFE006`, not `SAFE008`; an atomic update through a captured `atomic.Int64` is not flagged.

Shared memory is followed by the fields it goes through. A struct the handler makes for the request is its own, and so are its other fields; what one of its fields points to is still shared:

```go
st := &state{cfg: h.cfg, seen: map[string]bool{}}
st.seen["a"] = true // the request's own map
st.cfg.limit++      // SAFE008
```

The same holds for a slice, map or struct that a getter, constructor or closure of the package filled in. Behind a call into another package only its summary is known, which does not name fields: a wrapper that holds the shared pointer in one of two fields of the same type is not followed. More than three containers inside each other are not followed either. A conversion between a string and a `[]byte` or `[]rune` makes new memory, so `w.Write([]byte(h.name))` hands over nothing shared.

Two kinds of writes need no directive ([`handleronce.go`](../passes/ownership/handleronce.go)). Both are about an unexported field, the first also about a local variable, and both look at every use of it in the package. A write to what a field points to counts when the package only ever stores new memory in the field, which nothing else holds. Nothing may copy, overwrite or convert the whole struct, or pass it to a function that prints or reflects on it. A copy of a slice or array with such structs in it (`slices.Clone(s.shards)`) is not seen as one. In every other case the write is reported.

- **`sync.Once`:** what the function given to `(*sync.Once).Do` writes, when every other use of the field or variable comes after a `Do` of that Once. The Once is held by value: an unexported field of the same struct, an unexported package variable, or a local variable next to the one that is written. Nothing but `Do` is called on it, and the struct is not copied or overwritten as a whole. A `*sync.Once` does not count, since replacing it makes the function run again. Functions that are only called from the `Do` are part of it, and none of them may give the memory to something that keeps it. A function that `sync.OnceFunc` returned is called like any other function value: the call is reported.
  - What is done with the memory after the `Do` is not looked at here. If a handler writes it (`s.once.Do(s.load); s.table[k] = v`), that write is reported at its own line, and the one in the `Do` is not. If a goroutine or a setter writes it while handlers read it, or a handler writes it under a lock that a reader does not take, the write in the `Do` is not reported either: a race that this rule misses.
  - A method that passes a part of its receiver to a function that uses reflection (`fmt.Fprintln(w, s.conf)`, `json.Marshal(s.conf)` in the handler) counts as one that uses the whole struct. The write in the `Do` is then reported, although nothing races. Passing a string or a number is fine.
- **Under a mutex, in a function literal:** what a literal writes while it holds a mutex of the same struct, when every use of the field in the package holds that mutex and is direct. Direct are a load or store of the field, index, map update, `delete`, `len`, `range`, and field access of an element. A map, slice or pointer that is loaded from the field and passed to a call (`append` and `maps.Clone` too), stored, returned, captured, sliced, compared or converted keeps the report, and so does a struct with one in it that is loaded as a whole. That holds under the lock as well: it may be used after the unlock. The struct is not yet shared in the function that makes it, so the lock is not needed there. The literal may take the lock itself or be handed to a helper, also of another package, that calls it only while it holds the lock (`c.locked(func() { c.hits[k]++ })`); a literal that the helper hands a pointer, function or interface value to is not left out, since it could unlock with it, nor is a field that is used in a function that calls a function value the checker cannot name (`unlock := c.lock(); unlock()`). The same write outside a literal, or in a literal that is the handler itself, is reported: declare the guard.

Where the handler is registered through a function literal (`handle := func(p string, h http.HandlerFunc) { mux.HandleFunc(p, h) }`), such a write to a captured variable can still be reported at the registration, as [`SAFE002`](#safe002-unowned-value-crossing-boundary): that check does not have these two exemptions.

> [!NOTE]
> **Diagnostic Category: `SAFE008-incomplete`**
> Emitted with `Diagnostic.Category = "SAFE008-incomplete"` (message prefix `SAFE008: `) where the handler check reached one of its bounds before it finished, so a write may be unreported:
> - at a line of the handler or of a function it calls, when the walk back from a value used there visited 4096 values, or took 16,777,216 steps through the functions it met, without reaching an end (`where a value used here comes from could not be followed to the end`);
> - at the registration, when the check scanned 10000 function bodies with shared memory still to follow (`the write check of the handler registered with ... stopped after scanning ...`).
>
> A check that stopped early is reported, never passed as clean. It is a separate category so it is counted apart from the writes the check did find, and never merged with one of them at the same position.

A finding is always reported at a source position. Where the write sits in a function the compiler front end synthesises (the wrapper behind a method value such as `put := h.cache.Put`, a promoted method, an instantiated generic), which has no position of its own, the finding is at the call in your source that leads into it, once per such call, and a `//gosree:unsafe` on that call covers it. The same holds for `SAFE005`.

### Failing Example
```go
package example

import "net/http"

type MetricsHandler struct {
    requestCount int
}

func (h *MetricsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
    // SAFE008: receiver h is written here by a handler registered with
    // (*net/http.ServeMux).Handle (line N), which shares it with every concurrent request
    h.requestCount++
    _, _ = w.Write([]byte("OK"))
}

func Register(mux *http.ServeMux) {
    mux.Handle("/m", &MetricsHandler{}) // registration site: the finding's related position
}
```

### Passing Remediation
```go
package example

import (
    "net/http"
    "sync"
)

type MetricsHandler struct {
    mu           sync.Mutex
    requestCount int //gosree:guarded_by mu
}

func (h *MetricsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
    h.mu.Lock()
    h.requestCount++
    h.mu.Unlock()
    _, _ = w.Write([]byte("OK"))
}
// (register it with mux.Handle as above)
```

---

## SAFE009: Guarded Memory Access Violation

### Semantics
Memory marked with `//gosree:guarded_by <mu>` may only be accessed while `<mu>` is held:
- Reads require at least `mu.RLock()` (or `mu.Lock()`).
- Writes require `mu.Lock()`.
- Functions marked `//gosree:holds <mu>` must be invoked with `<mu>` held.
- Unlocked references to non-shareable guarded memory must not escape the critical section.
- A call of something unknown releases every package mutex, and so does a builtin (`append`, `len`) for a package mutex that may be unlocked through another name (README, "Package mutexes at a builtin"). An access after it is reported even where the mutex is in fact still held.
- A write counts also where the memory was found in a new container, such as a copy of the guarded map made under the lock: `snap[k].n++` after the `Unlock` is reported. A read there is not, and neither is a write to an object with a `sync.Mutex` or `sync.RWMutex` field of its own, which is taken to guard it.
- Forward dataflow lockset analysis implements path-prefix widening (`maxReleaseSteps = 8`, `maxReleasesPerFn = 32`) and post-order DAG worklist iteration (`maxAcquireRounds = 16`), preventing exponential path blowups or infinite loops during self-hosting.

> [!NOTE]
> **Diagnostic Category: `SAFE009-incomplete`**
> Emitted with `Diagnostic.Category = "SAFE009-incomplete"` (message prefix `SAFE009: `) at a write where the walk back to the memory written visited 4096 values, or took 16,777,216 steps through the functions it met, without reaching an end, so a write to guarded memory without its mutex may be unreported there.

### Failing Example
```go
package example

import "sync"

type SafeMap struct {
    mu   sync.RWMutex
    data map[string]int //gosree:guarded_by mu
}

func (s *SafeMap) Get(key string) int {
    // SAFE009: field data is guarded by mu but is read here without holding it (lock mu, or mark Get //gosree:holds mu)
    return s.data[key]
}
```

### Passing Remediation
```go
package example

import "sync"

type SafeMap struct {
    mu   sync.RWMutex
    data map[string]int //gosree:guarded_by mu
}

func (s *SafeMap) Get(key string) int {
    s.mu.RLock()
    defer s.mu.RUnlock()
    return s.data[key] // OK: s.mu held via RLock
}
```

---

## SAFE010: Atomic Discipline Violation

### Semantics
`checkAtomicDiscipline` (`passes/ownership/atomic.go`) finds every memory location (a package variable, a struct field, or a local cell) that a `sync/atomic` pointer call writes outside initialisation, then reports each plain read or plain write of that location:
- Accesses that are all `sync/atomic` are synchronised with each other and are not reported (and pure-atomic counters stay clean under `SAFE006` and `SAFE008`).
- A plain read or write of a location that also has a non-init `sync/atomic` write is a data race and is `SAFE010`; the conflicting atomic call is attached as a related position.
- Initialisation (`init` functions and writes before the location escapes) is exempt.
- A `//gosree:guarded_by` location that receives a `sync/atomic` write without its mutex held is reported as `SAFE009` (`... is written atomically via sync/atomic.<Op> here without holding it`), not `SAFE010`.
- Hatch a reviewed access with `//gosree:unsafe(SAFE010) <reason>`.

### Failing Example
```go
package example

import "sync/atomic"

var hits int64

func hit() { atomic.AddInt64(&hits, 1) }

func report() int64 {
    // SAFE010: package variable hits is read plainly here while also written atomically via sync/atomic.AddInt64 (line 7); use sync/atomic for all accesses
    return hits
}
```

### Passing Remediation
```go
package example

import "sync/atomic"

var hits int64

func hit() { atomic.AddInt64(&hits, 1) }

func report() int64 {
    return atomic.LoadInt64(&hits) // OK: every access goes through sync/atomic
}
```

---

## SAFE011: Broken Interface Promise

### Semantics
A call of an interface method may run code gosree does not see, so an argument is taken to be kept and written by it. `//gosree:noescape` on a method of a declared interface type (see [DIRECTIVES.md](DIRECTIVES.md)) promises that no method behind it keeps it, and every call through the type relies on it. `checkPromises` (`passes/ownership/iface.go`) therefore looks at each place where a value gets into the type:
- A concrete value: its method must be seen not to keep, share, return or start a goroutine with each argument the promise is about. A method that is not known well enough breaks the promise.
- A value of another interface type, a type assertion (`x.(Logger)`, `case Logger:`) and a value of type parameter type: the source type must make the same promise, because the method behind it is not known. Embedding the interface that promises (`interface{ Logger; Close() error }`) keeps its promises; `type J Logger` does not.
- A concrete value that is only compared with the interface (`l == k`) is not put into it.
- Not seen: a value put into the interface by reflection or package `unsafe`, and `x.(T)` in generic code where `T` is the interface.
- Hatch a reviewed conversion with `//gosree:unsafe(SAFE011) <reason>`. Calls still rely on the promise.

### Failing Example
```go
package example

type Event struct{ Name string }

type Logger interface {
    //gosree:noescape e
    Info(e *Event)
}

type history struct{ last *Event }

func (h *history) Info(e *Event) { h.last = e }

func newLogger() Logger {
    // SAFE011: a value of type *history becomes Logger here, whose method Info is //gosree:noescape, but in (*example.history).Info parameter e may be kept in another argument or returned
    return &history{}
}
```

### Passing Remediation
```go
package example

type Event struct{ Name string }

type Logger interface {
    //gosree:noescape e
    Info(e *Event)
}

type history struct{ last Event }

func (h *history) Info(e *Event) { h.last = *e } // OK: keeps a copy

func newLogger() Logger { return &history{} }
```

---

## BORROW001: Second-Class Borrow Storage Violation

### Semantics
Second-class borrows (`cap.Mut[T]`, `cap.Ref[T]` and their `Mub`/`Rob` aliases, `//gosree:mub`, `//gosree:rob`) are strictly activation-frame scoped. Verified to be rejected:
- Struct fields declared with a `cap.Mut`/`cap.Ref` type.
- Package-level global variables (including assignments inside package-level anonymous function literals).
- Channel sends (`channel send cannot store second-class borrow`, reported together with `CAP003`).
- Map stores (`map cannot store second-class borrow`).
- A borrow placed in a composite literal such as `[]*int{p}` or `H{p: p}` (`borrow stored in struct field 'p' escapes stack frame`: the wording says "struct field" even for a slice literal).
- `go` statements that capture a borrow (`goroutine cannot capture second-class borrow`, reported together with `CAP003`).

Other sinks are not covered by this section's examples; see `passes/borrow/storage.go`.

### Failing Example
```go
package example

import "github.com/bharathvbcr/gosree/cap"

type Holder struct {
    // BORROW001: struct field 'ptr' cannot have second-class borrow type: borrows are second-class and cannot be stored in struct fields
    ptr cap.Ref[int]
}

// BORROW001: package variable 'globalRef' cannot store second-class borrow
var globalRef cap.Mut[int]
```

A `//gosree:rob` or `//gosree:mub` written on a struct field or package variable instead of a `cap` type is itself reported as `SAFE007` (`//gosree:rob must be attached to a function declaration or an assignment statement`), because the directive only attaches to functions and assignments. The field or variable is nevertheless also reported as `BORROW001`: `var globalRef *int //gosree:mub` and `ptr *int //gosree:rob` each printed both `SAFE007` and `BORROW001` in this run.

### Passing Remediation
```go
package example

// Borrows passed directly as function arguments instead of stored in structs
func Process(val *int /*gosree:rob*/) int {
    return *val
}
```

---

## BORROW002: Conflicting Borrows

### Semantics
Enforces the fundamental Rust borrowing rule using Non-Lexical Lifetimes (NLL):
- Multiple simultaneous mutable borrows of the same allocation are rejected.
- A mutable borrow cannot coexist with an active read-only borrow of the same allocation.
- Flow-sensitive reachability tracking resolves borrow active ranges across sequential statements, same-line statements, loop back-edges, and backward `goto` jumps.

### Failing Example
```go
package example

func Conflict() {
    x := 10
    b1 := &x //gosree:mut
    b2 := &x //gosree:mut // BORROW002: cannot borrow 'x' as mutable more than once at a time: already borrowed as mutable at line N
    *b1 = 20
    *b2 = 30
}
```

### Passing Remediation
```go
package example

func Sequential() {
    x := 10
    b1 := &x //gosree:mut
    *b1 = 20 // Last use of b1 (NLL lifetime expires here)
    
    b2 := &x //gosree:mut // OK: b1 is no longer live
    *b2 = 30
}
```

---

## BORROW003: Owner Mutation During Active Borrow

### Semantics
While a second-class borrow is active, the underlying owner variable cannot be directly mutated or moved.

### Failing Example
```go
package example

func Invalidation() {
    x := 100
    b := &x //gosree:mut
    x = 200 // BORROW003: cannot assign to 'x' because it is borrowed at line N (the borrow's line)
    *b = 300
}
```

### Passing Remediation
```go
package example

func ValidOrder() {
    x := 100
    b := &x //gosree:mut
    *b = 300 // Last use of b
    
    x = 200 // OK: borrow b has expired
}
```

---

## BORROW004: Dangling Stack Reference Return

### Semantics
A function cannot return a pointer or reference to a local stack-allocated variable, as the memory ceases to exist when the stack frame unwinds.

### Failing Example
```go
package example

func Dangling() *int {
    x := 42
    return &x // BORROW004: cannot return reference to local stack variable 'x'
}
```

### Passing Remediation
```go
package example

func SafeAlloc() *int {
    // Heap allocation or return by value
    p := new(int)
    *p = 42
    return p
}
```

---

## CAP003: Stack-Scoped Borrow Concurrency Escape

### Semantics
A second-class stack-scoped borrow (`\mub` or `\rob`) cannot cross a concurrency boundary:
- Cannot be sent across a channel (`ch <- b`).
- Cannot be captured inside a goroutine closure (`go func() { ... b ... }()`).
- Cannot be passed as an argument to a `go` statement (`go worker(b)`).

The three messages end in `cannot be sent on a channel`, `cannot be captured by a goroutine` and `cannot be passed as argument to go statement`.

### Failing Example
```go
package example

func Escape(ch chan *int, b *int /*gosree:mub*/) {
    // CAP003: stack-scoped borrow 'b' (\mub) cannot cross goroutine boundary:
    // cannot be sent on a channel
    // (BORROW001 also reports the send: channel send cannot store second-class borrow)
    ch <- b
}
```

### Passing Remediation
```go
package example

// Transfer owned isolated value instead of a stack borrow
//gosree:iso val
func Transfer(ch chan *int, val *int) {
    ch <- val // OK: val is uniquely owned (\iso)
}
```

---

## ERR001: Must-Use Error Return Discarded

### Semantics
Models Go `error` returns with Rust `#[must_use] Result<T, E>` discipline (`passes/errcheck`, analyzer `safeerr`, backed in-process by the Rust `gosree-errsolve` CFG/SSA monotone fixpoint solver via Gusset). Any call whose return signature ends in `error` must bind its error or explicitly discard it with `_ = ...`:
- Bare expression statements (`os.WriteFile(...)`), `go fallible()`, and `defer fallible()` are flagged.
- Curated infallible/stdout writers (`fmt.Print*`, `fmt.Fprint*` on `os.Stdout`/`os.Stderr`/`io.Discard`/`bytes.Buffer`/`strings.Builder`, `bytes.Buffer.Write*`, `strings.Builder.Write*`, and `hash.Hash.Write`) are exempt.
- A `Close() error` method call as a statement or `defer` is never `ERR001`: it is `ERR005` when the resource is writable, and silent otherwise. `go f.Close()` is still `ERR001`.
- `bufio.Writer.Flush()` or any other error-returning method dropped as a statement is `ERR001` (the message names the callee as `pkg.Method()`, without the receiver).
- Limit: the check is per call statement; `_ = f()` is the explicit-discard escape and is accepted. Closure bodies are analyzed as their own functions.

### Failing Example
```go
package example

import "os"

func Save(path string, data []byte) {
    // ERR001: error return from os.WriteFile() is discarded without handling (bind and check err, or assign to _ to discard explicitly)
    os.WriteFile(path, data, 0o600)
}
```

### Passing Remediation
```go
package example

import "os"

func Save(path string, data []byte) error {
    if err := os.WriteFile(path, data, 0o600); err != nil {
        return err
    }
    return nil
}
```

---

## ERR002: Unchecked Companion Result Unwrap

### Semantics
Treats Go `(T, error)` multi-returns as a coupled sum type `Result<T, E>` rather than independent product values:
- Blanking the error while using the companion value (`n, _ := strconv.Atoi(s); use(n)`) is rejected, reported at the call as `ERR002: companion value from strconv.Atoi() is used after discarding its error with '_'`. A fully blanked or companion-blank assignment with no bound companion is not flagged.
- Reading, dereferencing, ranging over (covered by `tests/stress/testdata/src/er_unwrap`), sending, using as a `make` length, or returning `T` alongside a `nil` error on any CFG path where `err == nil` has not been established (e.g., logging `if err != nil { log.Println(err) }` without returning or assigning a fallback value to `T`) is rejected.
- Idiomatic `io.Reader.Read` partial reads (`if n > 0 { ... }` and `if err != nil && err != io.EOF { return err }`) refine the companion byte count cleanly.
- Assigning the pair on mutually exclusive branches and checking once after the join (`if c { v, err = f() } else { v, err = g() }; if err != nil { return err }; use(v)`) is accepted: tuples with the same flags whose error slots meet in one phi, bound in blocks that cannot reach one another, share one identity in the solver. Binds inside a loop (they reach each other through the back edge) and classes of more than 64 tuples (`MAX_CANON_CLASS`) are not merged and can still be reported; see [ERROR_DISCIPLINE.md](ERROR_DISCIPLINE.md), section on the abstract state.

### Failing Example
```go
package example

import "os"

func FileSize(path string) int64 {
    fi, err := os.Stat(path)
    if err != nil {
        println("stat failed") // Missing return!
    }
    // ERR002: result of os.Stat() from fallible call is used before proving its companion error is nil
    return fi.Size()
}
```

### Passing Remediation
```go
package example

import "os"

func FileSize(path string) (int64, error) {
    fi, err := os.Stat(path)
    if err != nil {
        return 0, err
    }
    return fi.Size(), nil
}
```

---

## ERR003: Shadowed, Overwritten, or Inverted Error

### Semantics
Prevents silent loss of captured `error` values across intra-procedural control flow:
- **Shadowing (`err :=`)**: An inner block short-variable declaration `x, err := ...` shadows an outer `err` (or named error result) without terminating on `err != nil`, causing the outer scope to observe stale `nil`.
- **Unread Overwrite (`err = ...`)**: Assigning a new value (or `return nil` over a named result) to an `error` variable that holds an uninspected error from an earlier call on some incoming CFG path.
- **Inverted Nil Return (`nilerr`)**: Returning literal `nil` in a block guarded by `if err != nil` without inspecting or translating `err`.

Messages: shadow `ERR003: inner 'err' declaration shadows outer 'err', losing the inner error on fallthrough`; overwrite `ERR003: assignment to 'err' overwrites an earlier unchecked error`; nilerr `ERR003: returning nil error on a path where an active error was just checked non-nil (nilerr)`. Not flagged: an inner `err :=` whose block is followed by an `if err != nil { return/panic/Fatal/os.Exit }` guard, accumulator patterns, and `errors.Is` sentinel checks (all in `passes/errcheck/testdata/src/errbasic`). The shadow scan is syntactic and checks the outer variable's reads in the same function only.

### Failing Example
```go
package example

import "os"

func Load(path string) (n int, err error) {
    if path != "" {
        // ERR003: inner 'err' declaration shadows outer 'err', losing the inner error on fallthrough
        data, err := os.ReadFile(path)
        if err == nil {
            n = len(data)
        }
    }
    return n, err
}
```

### Passing Remediation
```go
package example

import "os"

func Load(path string) (int, error) {
    if path == "" {
        return 0, nil
    }
    data, err := os.ReadFile(path)
    if err != nil {
        return 0, err
    }
    return len(data), nil
}
```

---

## ERR004: Typed-Nil Concrete Error Interface Boxing

### Semantics
In Go, boxing a `nil` concrete pointer (`var e *MyErr = nil`) into an `error` interface (or any sub-interface implementing `error`, or via `any` + `.(error)`) produces a **non-nil** interface header `(tab=*MyErr, data=nil)` for which `err != nil` evaluates to `true` and `err.Error()` panics. `ERR004` tracks concrete `*T` nilability in the solver (`gosree-errsolve`, or its pure-Go oracle) across the functions of a package, and across packages through `errcheck.FuncFact`, exported only for exported functions whose single result is a concrete pointer type implementing `error`. It rejects boxing where `*T` is not proven non-nil, including laundering through `any` followed by `.(error)` (`tests/stress/testdata/src/er_typednil`).

Two messages: `ERR004: concrete pointer *T may be nil when boxed into error interface; guard with '!= nil' and return untyped nil`, and, when the pointer is definitely nil, `ERR004: nil concrete pointer *T is boxed into a non-nil error interface (typed-nil hazard)`.

### Failing Example
```go
package example

type ValidationError struct{ Field string }

func (e *ValidationError) Error() string { return "invalid " + e.Field }

func validate(name string) *ValidationError {
    if name == "" {
        return &ValidationError{Field: "name"}
    }
    return nil
}

func Register(name string) error {
    // ERR004: concrete pointer *ValidationError may be nil when boxed into error interface
    return validate(name)
}
```

### Passing Remediation
```go
package example

func Register(name string) error {
    if err := validate(name); err != nil {
        return err
    }
    return nil
}
```

---

## ERR005: Writable Resource Close Error Discarded

### Semantics
A resource is writable when it comes from `os.Create`, `os.CreateTemp`, `os.OpenFile` (any non-zero constant flag, or a non-constant flag), `gzip`/`zlib`/`flate` `NewWriter*`, `zip`/`tar` `NewWriter`, or when any value with a `Close` method has `Write`, `WriteString`, `WriteByte`, `WriteRune`, `WriteAt`, `ReadFrom`, `Flush` or `Sync` called on it. Dropping `f.Close()` or `defer f.Close()` on such a resource is `ERR005` (`ERR005: Close() on writable resource f discards flush error`, or `deferred Close()` for the defer form). Read-only handles (`os.Open`, `os.OpenFile(..., os.O_RDONLY, ...)`) stay clean. `bufio.NewWriter` is marked writable but `bufio.Writer` has no `Close`, so a dropped `Flush()` is reported as `ERR001`. `_ = f.Close()` and a handled `f.Close()` are accepted. A resource captured by a closure is tracked across the closure's loads of it, so `defer w.Close()` then `w.Write(b)` in a returned closure is reported. A direct reassignment of the captured variable in the closure starts the new value as not written. Known gaps are in [ERROR_DISCIPLINE.md](ERROR_DISCIPLINE.md#7-known-limits): a reassignment made in another closure, a deferred close in a range-over-func body with the write after the loop, and writes split across a closure boundary.

### Failing Example
```go
package example

import "os"

func WriteReport(path string, body []byte) error {
    f, err := os.Create(path)
    if err != nil {
        return err
    }
    defer f.Close() // ERR005: deferred Close() on writable resource f discards flush error
    _, err = f.Write(body)
    return err
}
```

### Passing Remediation
```go
package example

import "os"

func WriteReport(path string, body []byte) (err error) {
    f, err := os.Create(path)
    if err != nil {
        return err
    }
    defer func() {
        if cerr := f.Close(); err == nil {
            err = cerr
        }
    }()
    _, err = f.Write(body)
    return err
}
```

---

## Suppressing ERR findings

`safeerr` honors the same escape hatch as every other pass: a `//gosree:unsafe(ERR00n) <reason>` naming the finding's rule and covering its position mutes it (`passes/errcheck/errcheck.go`, `ix.Suppressed` then `ix.Mute`), counted in `Summary.FindingsMuted`. Findings are deduplicated per line, rule and sub-kind. Fixture: `suppressedUnsafe` in `passes/errcheck/testdata/src/errbasic/basic.go`.

---

## SYNC001: Concurrent Channel Send or Close Violation

### Semantics
`SYNC001` (`passes/syncproto`) tracks channel send (`c <- v`, `SendOnly` `select` cases) and `close(c)` operations across goroutines and helper callees (using exported `FuncFact` summaries across package boundaries). It flags:
- Concurrent `close(c)` and send on `c` across goroutines (possible panic: send on closed channel).
- Concurrent `close(c)` from multiple goroutines, including loop-spawned goroutines sharing an outer channel (possible panic: close of closed channel).

Concurrent `close(c)` with receive (`<-c`, `for range c`), `len(c)`, and `cap(c)` is permitted, as are operations provably ordered by goroutine spawn or a channel join handshake.

### Failing Example
```go
func BadCloseSend() {
    c := make(chan int, 1)
    go func() {
        close(c) // SYNC001: concurrent channel close and send across goroutines
    }()
    c <- 1
}
```

### Passing Remediation
```go
func GoodCloseAfterSend() {
    c := make(chan int, 1)
    c <- 1
    go func() {
        close(c)
    }()
}
```

---

## SYNC002: Non-Copyable Sync Primitive Overwrite or Copy

### Semantics
`SYNC002` (`passes/syncproto`) checks every non-copyable pointer-override `sync` and `sync/atomic` type from `internal/kinds/kinds.go` (`sync.Mutex`, `sync.RWMutex`, `sync.WaitGroup`, `sync.Once`, `sync.Cond`, `sync.Map`, `sync.Pool`, `sync.Counter`, `sync/atomic.Bool`, `Int32`, `Int64`, `Uint32`, `Uint64`, `Uintptr`, `Pointer`, `Value`). It flags:
- Overwriting (`*ssa.Store`) an instance that is shared across goroutines (directly or through a helper callee).
- Copying an instance by value (`*ssa.UnOp` dereference, passing by value to `go f(mu)`, or sending by value over a channel).
- A receiver or parameter that is, or has in it, such a primitive by value: each call copies it.

Initial setup in the parent goroutine strictly before spawning any goroutine that shares the primitive (such as `&sync.Pool{New: ...}` or `cond := sync.Cond{L: &mu}`) is permitted.

### Failing Example
```go
func BadMutexOverwrite() {
    var mu sync.Mutex
    go func() {
        mu = sync.Mutex{} // SYNC002: overwrite of shared non-copyable sync.Mutex
    }()
    mu.Lock()
}
```

### Passing Remediation
```go
func GoodMutexSetup() {
    var mu sync.Mutex
    mu = sync.Mutex{} // Initial setup before goroutine spawn is allowed
    go func() {
        mu.Lock()
        mu.Unlock()
    }()
}
```

---

## SYNC003: WaitGroup Add Racing with Wait

### Semantics
`SYNC003` (`passes/syncproto`) tracks `(*sync.WaitGroup).Add` (non-negative or unknown delta), `Done`, and `Wait` across goroutines and helper callees. Calling `wg.Add` inside a child goroutine when another goroutine calls `wg.Wait()` can race if the counter is zero. `SYNC003` reports the racy `Add` with a related position pointing to `Wait`, while recognizing channel handshakes that order `Add` before `Wait` (such as signaling a `waiting` channel after `wg.Add(1)` and draining `<-waiting` before `wg.Wait()`).

It also reports `Done`, or `Add` of a negative constant, on a local `WaitGroup` that nothing calls `Add` on: the counter goes negative, which panics. Every use of the `WaitGroup` has to be in the function, its function literals or functions of the same package that it is passed to; otherwise nothing is reported. A `Done` in a function that is passed the `WaitGroup` counts only if every call reaches it.

### Failing Example
```go
func BadWaitGroupAdd() {
    var wg sync.WaitGroup
    go func() {
        wg.Add(1) // SYNC003: sync.WaitGroup.Add called in child goroutine concurrently with Wait
        wg.Done()
    }()
    wg.Wait()
}
```

### Passing Remediation
```go
func GoodWaitGroupAdd() {
    var wg sync.WaitGroup
    wg.Add(1)
    go func() {
        wg.Done()
    }()
    wg.Wait()
}
```

---

## SYNC004: Mutex Locked Twice or Unlocked When Not Locked

### Semantics
`SYNC004` (`passes/syncproto/mutex.go`) reports calls on a `sync.Mutex` or `sync.RWMutex` whose outcome is certain:
- `Lock` of a mutex that the same function has locked on every path and not unlocked, or `RLock` of one it has locked for writing: it blocks forever. Nested `RLock` calls are not reported. This needs a mutex that only the locking function ever unlocks: an unexported field or variable, or a local, that no other function, goroutine or function value of the package may unlock. Otherwise it is reported only where the function goes on to unlock the mutex twice as well.
- `Unlock` of a mutex that the function has already unlocked, or has made and never locked; and an unlock in the wrong mode, `RUnlock` for `Lock` or `Unlock` for `RLock`. Each is a fatal error at run time.
- `Unlock` of an unexported field or package variable that is never locked when the function is called: every `Lock` of it in the package is unlocked before its function returns, and no caller holds it. This needs a mutex that no function leaves locked if it panics, since whoever recovers may be there to unlock it: code between the two calls that may panic (an index, a call) needs a deferred `Unlock`. Going through a nil pointer counts as such a panic only in a package that calls `recover` itself.

It does not report an `Unlock` whose `Lock` may be elsewhere, such as an exported `Unlock` method, a returned release function or a `//gosree:holds` function. Waiting (a channel operation, a read of an atomic flag, a call into code that is not known, which is any call out of the package but a few such as `strconv.Itoa`) ends what is known of a mutex, since another goroutine may lock or unlock it meanwhile. It misses a deadlock through a callee that locks the same mutex, a `Lock` in a loop that only the next round finds locked, two mutexes locked in opposite orders, and two elements of a slice or two loads of a field that are the same mutex.

### Failing Example
```go
func (a *Account) Deposit(n int) {
    a.mu.Lock()
    a.mu.Lock() // SYNC004: Lock of a mutex that this function has already locked and not unlocked
    a.balance += n
    a.mu.Unlock()
}
```

### Passing Remediation
```go
func (a *Account) Deposit(n int) {
    a.mu.Lock()
    defer a.mu.Unlock()
    a.balance += n
}
```

---

## Suppressing SYNC findings

`syncproto` honors `//gosree:unsafe(SYNC001) <reason>` (or `SYNC002`, `SYNC003`, `SYNC004`) via `annot.Index.Mute`, which mutes only findings of a listed rule inside the code the hatch covers, and `internal/annot/stale` (`safestale`) requires `syncproto.Analyzer` so active suppressions are never reported as stale.
