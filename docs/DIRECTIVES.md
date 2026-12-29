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
- The verbs are `unsafe`, `iso`, `imm`, `guarded_by`, `holds`, `mub`, `rob`, `mut` and `ref` (`internal/annot/nearmiss.go`, `verbs`).
- An unknown verb is reported as `SAFE007`: `unknown directive //gosree:frobnicate (known: unsafe, iso, imm, guarded_by, holds, mub, rob, mut, ref, noescape, frozen, ro)`.
- A **near miss** is reported as `SAFE007` too. It is a comment whose text, after the comment marker and optional white space, starts with `gosree:` in any letter case but that is not a valid directive: `// gosree:iso p`, `//Gosree:holds mu`, `/* gosree:mut */`. `gofmt` rewrites a bare `//gosree:` to `// gosree:`, which is why the no-space spelling is the one that works. The rule (`internal/annot/nearmiss.go`) is that when a space follows the colon the word must be a verb exactly, so prose such as `// gosree: this lock is held` is left alone. When the word follows the colon directly (`//Gosree:guardedby`) it is a near miss if it is within edit distance 2 of `guarded_by`, 1 of `unsafe` or `holds`, or 0 of the three-letter verbs, ignoring case.

```mermaid
flowchart TD
    Comment["Comment: //gosree:mub dst, src\nor //gosree:guarded_by mu"] --> Scanner{"Lexical Scanner\n(internal/annot)"}
    Scanner --> MatchPrefix{"Prefix Match?\n(//gosree: or /*gosree:)"}
    MatchPrefix -- Matched --> StripLead["Extract Verb & Arguments"]
    MatchPrefix -- "Starts with gosree: in any case, not valid" --> NearMiss["SAFE007 near miss"]
    StripLead --> ParseVerb["Parse Verb:\nunsafe, iso, imm, guarded_by, holds,\nmub, rob, mut, ref,\nnoescape, frozen, ro"]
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
- `context.WithValue(ctx, k, v)`: Storing non-shareable pointers into a `Context` moves them into the shared context, unless this function owns the value and every use of the context is known to stay with this goroutine: in the same function, in functions of the same package that neither store it, return it nor start a goroutine with it, or in an `http.Handler` that is not known, which is trusted (see [SAFE003](RULES.md#safe003-use-after-move)).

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

- **Scope:** Unexported struct fields, package variables, local variables. The accesses of an exported package variable are checked in the packages that import it too; they can hold its mutex only if that is exported as well. The mutex must be a sibling field, a package variable, or a local in scope, of type `sync.Mutex`/`sync.RWMutex`. Guarding an exported field, guarding the mutex itself, an embedded field, or a second guard on one variable is `SAFE007`.
- **Several names on one declaration:** extra names after the mutex (`//gosree:guarded_by mu a`) restrict the guard to those names. Filter matching is **fail-closed**: every listed identifier must match a declared field or variable on that declaration, and at least one variable must be guarded; otherwise `SAFE007` is reported and no partial guard is recorded.
- **Access Discipline (`SAFE009`):**
  - Read access requires `mu.Lock()` or `mu.RLock()`.
  - Write access requires `mu.Lock()`.
  - Global variable writes protected by `guarded_by` are exempt from `SAFE006`.
  - A package mutex is taken to be released by a call of something unknown, and also by a builtin (`append`, `len`, `println`) unless no unlock through another name can exist: see "Package mutexes at a builtin" in the [README](../README.md). So `mu.Lock(); xs = append(xs, x); mu.Unlock()` is reported, although it is correct, if the package for example also takes the address of `mu`, or if the mutex is exported and guards an unexported variable.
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

### 2.7 `//gosree:unsafe(RULE1,RULE2) <reason>` (Rule-Scoped Escape Hatch)

Selectively suppresses diagnostics of the listed rule(s) for the attached statement, spec, or function declaration.

```go
//gosree:unsafe(SAFE001) legacy interop with external library
externalLibrary.UnsafeCall(ptr)
```

- **Requirement:** Every escape hatch must list one or more comma-separated, valid suppressible rule identifiers in parentheses (`SAFE001`-`SAFE006`, `SAFE008`-`SAFE011`, `BORROW001`-`BORROW004`, `CAP003`, `ERR001`-`ERR005`, `SYNC001`-`SYNC004`) followed by whitespace and a reason containing at least one letter or digit.
  - Bare `//gosree:unsafe <reason>` (without a rule list), unknown rule names, duplicate rules within one hatch, and `SAFE007` (which cannot be suppressed) are rejected with `SAFE007` and mute nothing.
  - A missing or invisible-only reason, an unattached hatch, a hatch on the line of a multi-line block's opening brace, or a duplicate hatch covering an overlapping rule on the exact same AST span is `SAFE007`.
  - Multiple hatches on the same AST span are permitted when their rule sets are disjoint (for example, `//gosree:unsafe(SAFE001)` and `//gosree:unsafe(SAFE003)` on the same statement).
- **Coverage & Local-Only Muting:** On its own line above a statement, or in a declaration's doc comment, a hatch covers the whole statement or declaration. At the end of a code line it covers that line's statement except the bodies of multi-line blocks in it.
  - Muting is **strictly local** to the diagnostic's reported source position. A hatch on a channel send, goroutine launch, `iso` call, `atomic.Pointer.Load`/`atomic.Value.Load`, or first borrow does **not** propagate to silence downstream findings reported at later statements (such as post-move `SAFE003`, downstream shared-load `SAFE005`, or a `BORROW002` conflict reported at the second borrow).
  - For `BORROW002`, which is reported at the second conflicting borrow, only a hatch covering that second borrow's position mutes the conflict.
- **Which passes honor it:** `unsafeban`, `ownership`, `borrow` (`passes/borrow/check.go`, `passes/borrow/storage.go`), `errcheck` (mutes `ERR001`-`ERR005`, `passes/errcheck/errcheck.go`) and `syncproto` (mutes `SYNC001`-`SYNC004`, `passes/syncproto/syncproto.go`). Each pass queries `Index.Mute(pos, rule)` with the diagnostic's rule code, which marks that `(hatch, rule)` entry as used.
- **Auditability:** `cmd/gosree-corpus` reports a hatch ratio (suppressed transfers over all transfers, `hatch_ratio` in its JSON). A transfer counts once, when at least one finding it caused was muted, wherever that finding is reported.
- **Stale Detection:** The `safestale` analyzer (`internal/annot/stale`) is registered in both `cmd/gosree` and `cmd/gosree-gate`. It reports `SAFE007` for every hatch that mutes no finding (`stale escape hatch: ...`) and for every unused rule entry inside a multi-rule hatch (`stale escape hatch rule ...`). `cmd/gosree-corpus` reports their number as `unsafe_stale`.

**Migrating from bare hatches.** A bare `//gosree:unsafe <reason>` is now `SAFE007` and mutes nothing, so each one must be rewritten with the rules it is meant to mute, from the list above: `//gosree:unsafe(SAFE003) <reason>`. A hatch on a `go` statement, a channel send or a handler registration no longer mutes what that transfer causes outside the hatched statement: the `SAFE003` at a later use, the `SAFE008` at a write in a handler declared elsewhere and the `SAFE005` at a write through a shared load are each reported at their own position and each needs its own hatch there. Findings reported inside the hatched statement, such as a write in a function literal passed to the registration, are still covered when the hatch names their rule. After migrating, `safestale` reports every hatch, and every rule entry, that no longer mutes anything.

---

### 2.8 `//gosree:noescape [p, q]` (Promise of an Interface Method)

Says that no method behind an interface method keeps the argument. Without it, an argument of an interface call is taken to be kept. It is taken to be written either way.

```go
type Logger interface {
    //gosree:noescape e
    Info(e *Event)
}

func handle(l Logger) {
    e := &Event{}
    l.Info(e)
    go send(e) // e is still owned here
}
```

- **The promise:** the call does not keep, share or return memory of the parameter, and starts no goroutine with it.
- **Without names**, the directive is about the receiver and every parameter. A logger that hands itself to another object keeps its receiver, so name the parameters unless the receiver is meant.
- **Where it attaches:** a method of a declared interface type (`type I interface{ ... }`), generic or not. An embedded interface, an interface type written out in place, a function and anything else are `SAFE007`, and so are a repeated promise and a name that is no parameter.
- One directive to a line: a second one after it on the same line would be a remark, and is `SAFE007`.
- A promise about a parameter that is safe to share anyway (a string, a number, a channel, a mutex) says nothing, and is not checked. What is sent on a channel is a move of its own.
- **What will need a hatch:** a method that hands the argument to code GoSree cannot see through, though it may well keep the promise. A logger that encodes the event with `encoding/json`, or hands the whole event to `fmt`, is one (`fmt.Fprintln(w, e.N)` is seen to be fine), and one that appends a copy of it to a list it keeps is another, if the copy still holds pointers. A function handed both the argument and a callback that gets a part of it (`slices.ContainsFunc(e.Items, func(x *Item) bool { ... })`) is taken to let the callback keep it. So is one that hands a callback memory of its own, which the callback puts the argument in (`load(func(p **Event) { *p = e })`), if it returns, keeps or passes on that memory in any way. A function literal that is only run in the method (`defer func() { l.n += e.N }()`, `once.Do`, or a local `walk` that calls itself) is no reason for one, unless it has another literal in it that uses both the argument and the receiver, or is passed on by the name of a variable (`slices.All(e.Items)(walk)`). Nor is a function value that takes and returns no memory: `slices.Sorted(maps.Keys(e.M))` keeps strings.
- **Function values:** what an iterator or another function value returns, or passes to a callback, is taken to be memory of whatever it was made from: `for x := range e.All() { l.last = x }` breaks the promise, and `l.n += x.N` in the same loop does not. An error that holds the argument (`l.err = &failed{e}`) is taken to be kept.
- **Checked by `SAFE011`** where a value gets into the interface type.

---

### 2.9 `//gosree:frozen` (Frozen Value)

Declares that a value is not written after a point in the program.

```go
//gosree:frozen
func NewConfig() *Config {   // what it returns is new, and frozen when it returns
    c := &Config{}
    c.Routes = map[string]string{"/": "home"}
    return c
}

//gosree:frozen
var table = map[string]int{"a": 1}   // written only in init

func serve() {
    c := &Config{Host: "a"}
    c.Host = "b"
    //gosree:frozen
    f := c                   // neither f nor c is written from here on
    go func() { use(f.Host) }()
    use(f.Host)              // not a use after a move: both only read
}
```

- **Scope:** A function with a result, a package variable, or a local assignment or `var` statement (`//gosree:frozen a, b` names some of its variables). Anywhere else is `SAFE007`, and so is a variable that is also `//gosree:guarded_by`.
- **Verification (`SAFE005`, and `SAFE006` for a package variable):**
  - A constructor must return new memory: not a parameter's, not kept anywhere else, not written by a deferred call or handed to a goroutine that writes it.
  - A direct write to a constructor's result is reported in every package that calls it, and so is passing the result to a function of the calling package that may write it.
  - A frozen local must not alias memory from elsewhere, escape, or be written after the freeze point through any name in the function, by a deferred call, or by a goroutine.
  - A local that is only another name for a value made earlier, and is never captured by a closure, has no place in the compiled form where it is frozen. That is reported (`cannot be checked`), not passed.
  - Aliasing is tracked per value and not per field, as everywhere in GoSree: a write to a struct copied out of a frozen value (`d := *f; d.Host = "x"`) is reported.
- **Effect:** The claim is checked and not trusted. It makes no type, result or package variable shareable, so a value that leaves the function is checked as if the directive were not there. The one thing it allows is in the function that froze the value (a frozen local, or the result of a frozen constructor): reading it while goroutines read it, which is otherwise `SAFE003`. That needs every goroutine that gets the value to start after the freeze and only read it, and the value not to be sent on a channel, stored, returned, or handed to reflection.
  - This is proved, and not only not seen to be broken. What a goroutine, a function literal or a called function does with the value is followed as deep as it goes, in other packages by a fact on each function. A constructor's result qualifies only if the constructor is proved to leave nobody else with it.
  - Errors, channels, `sync.Map`s and atomic pointers in the value are part of it. What comes out of them is followed, and they must be new: made by the constructor or by a function of its package that keeps none, also one that calls itself or that makes an error of `(format string, args ...any)` with `fmt.Errorf`, or returned by the standard library. The same holds for all that is put in them, by a send, by `Store`, `Swap`, `CompareAndSwap` or `LoadOrStore`, or by a helper, a method or a literal that gets one of them together with something else: `t.add(err)` in `func New(err error) *T` ends the exemption, `t.add(&MyErr{})` does not. An error may be called, printed, compared and wrapped as long as no error type of the package or of one it imports, directly or not, has such a method (`Error`, `Unwrap`, `Is`, `Format` and so on) that is not proved only to read the error. An `Error` that caches its text is one.
  - A constructor may also put in the value an error that it takes out of another variable of its own, which others fill: `p := &parser{}; p.run(); return &T{Err: p.err}`, or the named result of a function that a `defer` sets. All that anybody puts there must be new, and nobody may keep any of it: `x := &MyErr{}; p.err = x; Last = x` ends the exemption. This is proved for constructors only, and not for a frozen local.
  - It holds in a function literal called in place, and in the body of a range over a function, as in the function around it. Such a literal or body that can run again is treated like the body of a loop: all it does may come after the freeze of an earlier round. A value that is made and frozen in one go in each round (`c := newConfig()`) and stays in it may be read while goroutines read it.
- **Limits:** A write the checks do not follow (through an interface value, after the result came back out of another function, or by `clear`, `copy` or `delete` in a `go` or `defer` statement on a constructor's result) is not reported as `SAFE005`. If it races, `SAFE003` reports it as it does without the directive, but for what the proof takes for granted: the methods of the standard library's own errors, and `Lock` and `Unlock` of a `sync.Locker`, write nothing that others read; an error that a function or method of the standard library returns is held by nobody else, whatever it was given, unless that was an error (`cmp.Or(err, io.EOF)`), also where it comes from a reader, a driver or a callback of the program (`io.ReadAll(r)`), or out of an `io.Pipe`; a function of another package that puts something in the value puts only something new there; nobody sets the error variables of the standard library, or one of the package that it sets only by `errors.New` and the like; an error of the package does not wrap, or return by another method, what a package variable has (`func (*MyErr) Unwrap() error { return Default }`); and an error of a type that no imported package has does not write to itself when it is called or printed.
- **Reads that are still `SAFE003`:** The proof gives up, and the report is the one without the directive, where
  - the value, or a literal that captured it, gets to an interface method, a function value that is not a literal called there, reflection, `unsafe`, or a function with no Go body, even if that only reads. A range over a function such as `slices.Values(f.Items)` is one of these: the iterator hands the elements to a function value.
  - a goroutine gets the value together with other memory that it writes, as in `results[i] = f.Host` with `results` captured too.
  - the constructor puts an error, a channel of pointers, a `*sync.Map` or an atomic pointer in the value that it was given (`func New(err error) *T`), that comes from a package variable other than one that its package sets only by `errors.New`, or by `fmt.Errorf` of strings, numbers and other such errors, or that a function of another package or a callback returned, unless that is a `//gosree:frozen` constructor. A call of an interface method counts as that. The same holds for a local.
  - the constructor takes an error out of such a variable, and it is not proved that all that is put there is new and that nobody else has it. The proof gives up early; among other things it does so for
    - an error that a function of the standard library returned (`p.n, p.err = strconv.Atoi(s)` in a method of `p`), but for `errors.New`, `errors.Join`, `errors.Unwrap` and `fmt.Errorf`; what a function of another package or `recover` returned; an exported error variable, and one of another package, such as `io.EOF`; and an error of a type of another package that wraps one (`&fs.PathError{Err: err}`).
    - an error, or a variable that has one, that gets to a `go` statement, to a callback that the constructor was given, to a function value out of a package variable, such as a table of steps, or to a function of the standard library that takes an interface value, such as `errors.As`, `slog.Info` and `json.Unmarshal`. That an error is printed by package `fmt` or `log`, or is given to `errors.Is`, is no such thing, but the writer of `fmt.Fprint` is.
    - an error that is in a field and in a `sync.Map` of the value.
    - an error that a generic function converts from its type parameter to an interface type or back (`any(v)`, `v.(T)`), also to print it (`fmt.Sprint(v)`), an error in a variable whose address it converts so (`any(&v)`, as in `any(&v).(interface{ Validate() error })`), or one that it takes out of, or puts in, a value of a type parameter that may be a slice as well as an array (`S ~[]error | ~[2]error`).
    - an error that is given to a hook or a logger that is always nil in what the constructor runs (`if p.log != nil { p.log.Log(p.err) }`), or that is asked for an interface that none of the errors it may be has (`p.err.(interface{ Timeout() bool })`): that no method is found does not show that there is none.
    - what one call of a function made, if what another call of it made is kept: `Last = p.fail(); q.fail()`.
    - constructors that run too much code for the proof.
  - the constructor hands a channel, a `sync.Map` or the like of its own to a function of another package together with something else that has errors or containers, or that this function may keep, also if it is new.
  - the constructor puts a context in the value that it was given or derived from one (`context.WithTimeout(ctx, d)`): what `ctx.Value` leads to may be shared.
  - a frozen local gets an error that `fmt.Errorf` or a function like it made of something that holds memory and is no error by its type, such as a `[]string` or a `*MyErr`, whatever the format is; or that a function made which hands its `args ...any` to another one of the program, or puts something before them (`append([]any{line}, args...)`); or that a method puts there which is called as a method value (`f := t.add; f(&MyErr{})`).
  - a frozen local gets an error or a container by functions that call each other in turn and hand it on as a parameter, by one that calls itself with its parameters in another order, by a literal that calls itself by its variable, or by a function that is called with so many different sets of parameters (32), or calls itself in such a way (10 rounds), that the proof is given up.
  - an error is called or printed, and a package that is imported has an error type with such a method that is not proved to read, also if the value never holds an error of that type. `json.Marshal`, `reflect.TypeOf`, a range over an iterator, and `fmt.Sprint` of an interface value in an `Error` method are not proved to read.
  - in a loop, or in a literal or body that can run again, the value is written before its `//gosree:frozen` assignment (`c := &Config{}; c.Host = "b"`, then `f := c`). Move that into a `//gosree:frozen` constructor.
- **Constructors that are `SAFE005`:** Some race-free constructors are reported themselves, since what they do is not told from what breaks the claim, and then nothing they return is exempt: a `defer` that sets a field of a named result (`func New() (s *T) { s = &T{}; defer func() { s.Err = err }(); … }`); a function out of a list that is called on the value (`for _, o := range opts { o(s) }`), or that fills a slice, such as `p.errs`, which is then put in the value; a method that a `defer` calls to fill such a slice; a list of errors of the value that `sort.Slice` gets; and a map of errors that `maps.Clone` made.

---

### 2.10 `//gosree:ro` (Read-Only Field)

Declares that a struct field, and what a map or slice in it holds, is written only while the struct is constructed.

```go
type Config struct {
    Host   string            //gosree:ro
    Routes map[string]string //gosree:ro
}
```

- **Scope:** A named struct field, with no arguments. An embedded field, or one that is also `//gosree:guarded_by`, is `SAFE007`.
- **Verification (`SAFE005`):** A field is written by a composite literal, in a `//gosree:frozen` constructor, or before the `//gosree:frozen` assignment of a local. Any other direct write is reported, for an exported field also in importing packages.
- **Effect:** None on other rules. In particular an exported field, or a map or slice, still cannot be in a `//gosree:imm` type: whoever passed the map to a constructor may still hold it, and a decoder such as `encoding/json` writes exported fields without a write the checker can see.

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
