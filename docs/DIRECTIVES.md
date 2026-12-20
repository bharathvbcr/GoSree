# GoSree (`gosree`) Directives & Capability Markers Reference

[← README](../README.md) | [Architecture](ARCHITECTURE.md) | [Rules](RULES.md) | [Directives](DIRECTIVES.md) | [Borrow & NLL](BORROW_CHECKING_AND_NLL.md) | [Concurrency](CONCURRENCY_MODEL.md) | [Error Discipline](ERROR_DISCIPLINE.md) | [Tooling](TOOLING_AND_ERASURE.md) | [Roadmap](ROADMAP.md)

---

**GoSree** (`gosree`) offers two syntactic mechanisms for expressing safety capabilities and second-class borrows in Go code:
1. **Comment Directives (`//gosree:...`)**: Native zero-cost annotations embedded directly in comments. Recognized by GoSree analyzers, invisible to the Go compiler.
2. **Generic Marker Types (`cap.Mut[T]`, `cap.Ref[T]`, `cap.Iso[T]`, `cap.Imm[T]`)**: Type-level expressions provided by package `github.com/bharathvbcr/gosree/cap` (source: `cap/cap.go`). The marker scanner (`internal/annot`, functions `isCapPkg` and `capSymbol`) recognizes the path `github.com/bharathvbcr/gosree/cap` and also any package named `cap` or whose path ends in `/cap`.

---

## 1. Syntax & Lexing Rules

All GoSree comment directives adhere to standard Go comment conventions:
- **`//gosree:` is the only directive prefix** (`const Prefix` in `internal/annot/annot.go`). A comment that begins with any other prefix (`//safe:iso p`, `//sree:iso p`) is a plain comment: it is not a directive and is not reported.
- **No whitespace** between the leading slashes and `gosree:`.
- Directives may appear as line comments (`//gosree:...`) or inline block comments (`/*gosree:...*/`).
- A trailing `// note` after a directive is commentary, not arguments. The verb ends at any whitespace.
- The verbs are `unsafe`, `trust`, `iso`, `imm`, `guarded_by`, `holds`, `mub`, `rob`, `mut` and `ref` (`internal/annot/nearmiss.go`, `verbs`).
- An unknown verb is reported as `SAFE007`: `unknown directive //gosree:frobnicate (known: unsafe, trust, iso, imm, guarded_by, holds, mub, rob, mut, ref)`.
- A **near miss** is reported as `SAFE007` too. It is a comment whose text, after the comment marker and optional white space, starts with `gosree:` in any letter case but that is not a valid directive: `// gosree:iso p`, `//Gosree:holds mu`, `/* gosree:mut */`. `gofmt` rewrites a bare `//gosree:` to `// gosree:`, which is why the no-space spelling is the one that works. The rule (`internal/annot/nearmiss.go`) is that when a space follows the colon the word must be a verb exactly, so prose such as `// gosree: this lock is held` is left alone. When the word follows the colon directly (`//Gosree:guardedby`) it is a near miss if it is within edit distance 2 of `guarded_by`, 1 of `unsafe` or `holds`, or 0 of the three-letter verbs, ignoring case.

```mermaid
flowchart TD
    Comment["Comment: //gosree:mub dst, src\nor //gosree:guarded_by mu"] --> Scanner{"Lexical Scanner\n(internal/annot)"}
    Scanner --> MatchPrefix{"Prefix Match?\n(//gosree: or /*gosree:)"}
    MatchPrefix -- Matched --> StripLead["Extract Verb & Arguments"]
    MatchPrefix -- "Starts with gosree: in any case, not valid" --> NearMiss["SAFE007 near miss"]
    StripLead --> ParseVerb["Parse Verb:\nunsafe, iso, imm, guarded_by, holds,\nmub, rob, mut, ref"]
    ParseVerb --> Attach["Resolve AST Attachment\n(Doc, Preceding Line, Trailing Line,\nParameter List)"]
    Attach --> Index["Populate annot.Index"]
```

### 1.1 Attachment Resolution
A directive attaches to AST nodes based on its position (`attach` in `internal/annot/annot.go`):
1. **Doc Comments:** Comments in a `FuncDecl` or `TypeDecl` doc comment attach to that declaration. `iso`, `holds` and the parameter form of `mub`/`rob`/`mut`/`ref` need a function's doc comment; `imm` needs a type declaration's doc comment. A blank line between the comment and the declaration breaks the attachment, and the directive is then reported as `SAFE007` (`//gosree:iso must be in a function's doc comment`).
2. **Preceding Line:** A comment placed on the line immediately preceding a statement, variable specification, or struct field attaches to it.
3. **Trailing Same Line:** A comment placed at the end of the line attaches to the statement, field, or specification on that same line.
4. **Parameter List:** Inside a function's parameter or receiver list, a borrow or `iso` directive goes directly after a parameter's type, `func f(p *T /*gosree:mub*/)`, and applies to every name declared with that type (`internal/annot/params.go`).

---

## 2. Capability Directives Reference

### 2.1 `//gosree:iso` (Isolated Ownership)

Declares that a function parameter receives **isolated, unique ownership** (`\iso`).

```go
//gosree:iso job
func Worker(job *Job) {
    // Worker now holds exclusive ownership of job.
    // Caller cannot access job after this call.
}
```

- **Scope:** Function and method declarations (receiver included); parameters may also be typed `cap.Iso[T]`, or carry the inline form `p *T /*gosree:iso*/`.
- **Multiple Arguments:** `//gosree:iso p, q` marks multiple parameters. Naming something that is not a parameter, or a parameter that already has a different capability, is `SAFE007`.
- **Caller Effect:** The caller's argument binding is moved; subsequent caller access triggers `SAFE003`.
- **Callee Effect:** The callee can move the value onto a channel or into a spawned goroutine without triggering `SAFE002`.

#### 2.1.1 Standard-Library Concurrent Container Contracts (`capContracts`)
In addition to function parameter directives, GoSree automatically treats publication into standard-library concurrent containers ([`passes/ownership/contracts.go`](../passes/ownership/contracts.go)) as capability boundaries:
- `(*sync/atomic.Pointer[T]).Store(p)`, `Swap`, `CompareAndSwap`: Storing into an atomic pointer moves affine `\iso` ownership from the publisher. Post-store reuse triggers `SAFE003`.
- `(*sync/atomic.Pointer[T]).Load()`: Loading yields shared read-only `\imm` memory; subsequent in-place field or slice mutation without a mutex triggers `SAFE005`.
- `(*sync/atomic.Value).Store(x)`, `Swap`, `CompareAndSwap` / `Load()`: Follows the same affine-store and immutable-load capability contract as `atomic.Pointer`.
- `(*sync.Map).Store(k, v)`, `LoadOrStore`, `Swap`, `CompareAndSwap`: Storing non-shareable keys or values moves ownership into the map (`SAFE003`).
- `(*sync.Pool).Put(x)` / `Get()`: `Put` moves ownership into the pool (`SAFE003`); `Get` yields fresh, uniquely-owned `\iso` memory.
- `context.WithValue(ctx, k, v)`: Storing non-shareable pointers into a `Context` moves them into the shared context.

---

### 2.2 `//gosree:imm` (Deep Immutability)

Declares that a struct type is **deeply immutable** (`\imm`).

```go
//gosree:imm
type ServerConfig struct {
    host string
    port int
}
```

- **Scope:** A defined struct `type` declaration, with no arguments (`//gosree:imm` takes none; repeating it is `SAFE007`). `type X cap.Imm[...]` is also recorded as an imm candidate, but it is not a struct, so it is reported as `SAFE005` (`it must be a struct type`).
- **Verification (`SAFE005`):**
  - Every field must be unexported.
  - Fields must be pointer-free types, strings, channels of shareable types, or pointers to other verified `//gosree:imm` types.
  - Slices, maps, and interfaces are forbidden unless the field is `//gosree:guarded_by`.
- **Effect:** Pointers to `\imm` types can be shared across arbitrary goroutines and channels without triggering ownership moves (`SAFE003`) or invalidations.

---

### 2.3 `//gosree:mub` / `//gosree:mut` (Mutable Second-Class Borrow)

Declares a **mutable second-class borrow** (`\mub` / `&mut T`). The two verbs are the same.

#### On Function Parameters:
```go
//gosree:mub val
func Increment(val *int) {
    *val++
}
```
*Inline form:*
```go
func Increment(val *int /*gosree:mub*/) {
    *val++
}
```

#### On Local Variable Bindings:
```go
x := 10
b := &x //gosree:mut
*b = 20
```

- **Invariants:**
  - Cannot be stored in struct fields or globals (`BORROW001`). Storage checks also inspect package-level anonymous function literals (`allPackageFuncs`), preventing borrows from escaping into globals.
  - Cannot coexist with active mutable or read-only borrows of the same memory (`BORROW002`). Non-Lexical Lifetime (NLL) flow-sensitive reachability tracking resolves borrow active ranges across sequential statements, same-line statements, loop back-edges, and backward-`goto` jumps.
  - Cannot escape across channels or goroutines (`CAP003`).
- **Where it attaches:** A function declaration (named parameters), a parameter's type in the parameter list, or an assignment or `var` statement in a function body. Anywhere else, including a struct field or a package variable, is `SAFE007`. A binding takes one borrow directive: two on one statement, or a conflicting `//gosree:rob`, are `SAFE007`.

---

### 2.4 `//gosree:rob` / `//gosree:ref` (Read-Only Second-Class Borrow)

Declares a **read-only second-class borrow** (`\rob` / `&T`). The two verbs are the same.

#### On Function Parameters:
```go
//gosree:rob val
func Read(val *int) int {
    return *val
}
```
*Inline form:*
```go
func Read(val *int /*gosree:rob*/) int {
    return *val
}
```

#### On Local Variable Bindings:
```go
x := 10
r := &x //gosree:rob
println(*r)
```

- **Invariants:**
  - Multiple simultaneous `\rob` borrows are permitted.
  - No `\mub` borrow can be active simultaneously (`BORROW002`).
  - Cannot escape across goroutines or channels (`CAP003`).

---

### 2.5 `//gosree:guarded_by <mu>` (Mutex-Protected Memory)

Declares that a field, package global, or local variable is protected by a named mutex (`sync.Mutex` or `sync.RWMutex`).

```go
type SafeCounter struct {
    mu    sync.Mutex
    count int //gosree:guarded_by mu
}
```

- **Scope:** Unexported struct fields, unexported package variables, local variables. The mutex must be a sibling field, a package variable, or a local in scope, of type `sync.Mutex`/`sync.RWMutex`. Guarding an exported name, guarding the mutex itself, an embedded field, or a second guard on one variable is `SAFE007`.
- **Several names on one declaration:** extra names after the mutex (`//gosree:guarded_by mu a`) restrict the guard to those names. Filter matching is **fail-closed**: every listed identifier must match a declared field or variable on that declaration, and at least one variable must be guarded; otherwise `SAFE007` is reported and no partial guard is recorded.
- **Access Discipline (`SAFE009`):**
  - Read access requires `mu.Lock()` or `mu.RLock()`.
  - Write access requires `mu.Lock()`.
  - Global variable writes protected by `guarded_by` are exempt from `SAFE006`.
  - A guarded local is checked where a closure captures it (`passes/ownership/localguard.go`); a local that no closure captures is not checked.

---

### 2.6 `//gosree:holds <mu>` (Callee Mutex Precondition)

Declares that callers of a method or function must already hold the specified mutex upon invocation. The argument must be a single identifier naming a field of the receiver's struct (or a package-level mutex), not a selector path (`//gosree:holds in.mu` is `SAFE007`: `needs one mutex name`).

```go
//gosree:holds mu
func (s *SafeCounter) incrementLocked() {
    s.count++ // OK: s.mu verified held by caller
}
```

- **Scope:** Method and function declarations.
- **Enforcement (`SAFE009`):** Forward must-analysis ensures all call sites hold `mu` along all incoming CFG paths.

---

### 2.7 `//gosree:unsafe(RULE,...) <reason>` and `//gosree:trust(<binding>, iso|imm) <reason>` (Scoped Escape Hatches & Witnesses)

Selectively suppresses specific diagnostics or attaches a scoped transfer / shared-load witness to the attached statement, spec, or function declaration.

```go
// Local per-rule suppression (requires explicit rule ID(s)):
//gosree:unsafe(SAFE001) legacy C interop pointer cast
_ = unsafe.Pointer(ptr)

// Transfer-scoped witness (suppresses SAFE002, SAFE003, SAFE003-forkjoin, SAFE004
// derived from this exact transfer root, without silencing SAFE001/006/008/009/010/CAP003):
//gosree:unsafe(TRANSFER) worker only reads immutable header fields
go worker(req)

// Binding-scoped transfer or shared-load witness:
//gosree:trust(req, iso) exclusive handoff of req only
go workerTwo(req, other)

//gosree:unsafe(SHARED_LOAD) exclusive writer owns loaded snapshot
cfg := liveConfig.Load()
cfg.Port = 8080
```

- **Explicit Rule or Witness Required:** Bare `//gosree:unsafe <reason>` is rejected as `SAFE007`. Every `//gosree:unsafe(...)` directive must list one or more valid rule IDs (`SAFE001`–`SAFE006`, `SAFE008`–`SAFE010`, `BORROW001`–`BORROW004`, `CAP003`, `ERR001`–`ERR005`, `SYNC001`–`SYNC003`) or witness tags (`TRANSFER`, `SHARED_LOAD`), followed by whitespace and a reason with at least one letter or digit. `SAFE007` cannot be suppressed. Duplicate rules within one directive or overlapping rules on the exact same AST span are `SAFE007`; multiple hatches on the same AST span are permitted when their rule sets are disjoint.
- **Local-Only Muting for Rule Hatches:** For rule-scoped hatches (`//gosree:unsafe(RULE)`), muting is strictly local to the diagnostic's reported source position. A rule hatch on a channel send, goroutine launch, `iso` call, `atomic.Pointer.Load`/`atomic.Value.Load`, or first borrow does not propagate to downstream findings reported at later statements.
- **Transfer Witnesses (`TRANSFER`, `//gosree:trust(<binding>, iso)`):** Bound to the exact transfer root (channel send, `go` statement, or move call). Suppresses only derived ownership findings (`SAFE002`, `SAFE003`, `SAFE003-forkjoin`, `SAFE004`) originating from that transfer root (and matching `<binding>` for `//gosree:trust`). Fails closed for `SAFE001`, `SAFE006`, `SAFE008`, `SAFE009`, `SAFE010`, `CAP003`, nested transfers inside closures, and other unhatched transfers.
- **Shared-Load Witnesses (`SHARED_LOAD`, `//gosree:trust(<binding>, imm)`):** Suppresses only `SAFE005` writes whose sole unhatched origin is that `atomic.Pointer.Load` / `atomic.Value.Load` call. If an unhatched `Load` also reaches the same write, the write is reported and the witness mutes nothing for it.
- **Coverage:** On its own line above a statement, or in a declaration's doc comment, a hatch covers the whole statement or declaration. At the end of a code line it covers that line's statement except the bodies of multi-line blocks in it. Transfer witnesses also exclude nested `func` literal bodies so an outer `go func() { ... }()` witness never masks an unhatched transfer inside the closure.
- **Borrow-conflict span:** `BORROW002` is reported at the second borrow of a pair and is muted only by a hatch covering that second borrow's position.
- **Which passes honor it:** `unsafeban`, `ownership`, `borrow` (`passes/borrow/check.go`, `passes/borrow/storage.go`), `errcheck` (`passes/errcheck/errcheck.go`), and `syncproto` (`passes/syncproto/syncproto.go`). Each pass records muted findings through `Index.Mute` / `Index.MarkWitnessUsed` per `(directive, rule/tag)`.
- **Auditability:** `cmd/gosree-corpus` reports a hatch ratio (suppressed transfers over all transfers, `hatch_ratio` in its JSON) and stale hatch count (`unsafe_stale`).
- **Stale Detection & Pruning:** Both `gosree` and `gosree-gate` run `safestale` (`internal/annot/stale`) and report unused directives or unused rule tags within a multi-rule directive as `SAFE007` (exit code 3). `safestale` attaches `analysis.SuggestedFix` edits that remove whole stale directives or prune unused rule tags. To apply only `SAFE007` stale-pruning edits, run:
  ```bash
  gosree fix --prune-stale ./...
  ```
  Normal `gosree` runs continue to refuse `-fix` (exit code 2), and `gosree-gate` remains strictly read-only.

---

## 3. Generic Marker Types (`github.com/bharathvbcr/gosree/cap`)

For developers who prefer explicit type annotations over comment directives, GoSree provides the `cap` package:

```mermaid
flowchart TD
    Raw["*T (Standard Go Pointer)"]
    
    Raw --- Mut["cap.Mut[T] = *T\n(Mutable borrow &mut T / \\mub)"]
    Raw --- Ref["cap.Ref[T] = *T\n(Read-only borrow &T / \\rob)"]
    Raw --- Iso["cap.Iso[T] = *T\n(Isolated unique owner \\iso)"]
    Raw --- Imm["cap.Imm[T] = *T\n(Deeply immutable \\imm)"]
```

### 3.1 Type Definitions
```go
package cap

// Mut represents a second-class mutable borrow (&mut T / \mub)
type Mut[T any] = *T

// Ref represents a second-class read-only borrow (&T / \rob)
type Ref[T any] = *T

// Mub is an alias for Mut, matching the \mub capability notation.
type Mub[T any] = *T

// Rob is an alias for Ref, matching the \rob capability notation.
type Rob[T any] = *T

// Iso represents an isolated, uniquely-owned pointer reference (\iso *T)
type Iso[T any] = *T

// Imm represents a deeply immutable pointer reference (\imm *T)
type Imm[T any] = *T
```

### 3.2 Intrinsics & Helper Expressions
```go
// Explicitly transfers ownership of an isolated value
func Move[T any](x T) T { return x }

// Explicitly constructs a mutable borrow (BorrowMub is an alias)
func BorrowMut[T any](x *T) Mut[T] { return x }
func BorrowMub[T any](x *T) Mub[T] { return x }

// Explicitly constructs a read-only borrow (BorrowRef and BorrowRob are aliases)
func Borrow[T any](x *T) Ref[T]    { return x }
func BorrowRef[T any](x *T) Ref[T] { return x }
func BorrowRob[T any](x *T) Rob[T] { return x }
```

### 3.3 Usage Example
```go
package main

import "github.com/bharathvbcr/gosree/cap"

type Item struct{ Count int }

func Update(item cap.Mut[Item]) {
    item.Count++
}

func main() {
    x := Item{Count: 1}
    b := cap.BorrowMut(&x)
    Update(b)
}
```

### 3.4 Automatic Erasure & Translation Validation
To produce plain Go with no marker types and no directives, `cmd/gosree-erase` rewrites `cap.Mut[Item]` to `*Item`, replaces `cap.BorrowMut(&x)` with `&x`, strips the `github.com/bharathvbcr/gosree/cap` import, and removes `//gosree:` and `/*gosree:` comments. Without flags it prints the result to stdout; `-d` previews diffs; `-w` writes the files in place, all or nothing; and `-verify` performs formal translation validation against unannotated Go:

```bash
# Preview diffs before rewriting
gosree-erase -d ./...

# Formally verify exported API type signatures and compiled .text instructions
gosree-erase -verify ./...

# Rewrite files in-place atomically
gosree-erase -w ./...
```
