package kinds

import (
	"fmt"
	"go/types"
	"sort"
	"strings"
)

// FuncRegistryVersion is the schema and curation version of the built-in function summary registry.
// Bump this when adding, removing, or changing curated summary semantics.
const FuncRegistryVersion = "1.0.0"

// RegistryTier classifies whether a curated function override belongs to the Go standard library
// or to a curated third-party module. Third-party entries carry an ongoing curation cost as upstream
// APIs evolve and are capped separately in TestOverrideBudget.
type RegistryTier string

const (
	// TierStdlib marks a Go standard-library entry checked against the pinned Go toolchain in CI.
	TierStdlib RegistryTier = "stdlib"
	// TierThirdParty marks a curated third-party entry checked via kinds.Resolve whenever GoSree
	// analyses a program that imports that package.
	TierThirdParty RegistryTier = "third_party"
)

// FuncOverride replaces gosree's summary of a function of another package with an assumption, the
// way Override does for a type. An entry replaces the whole summary, so it states every flag, and
// it asserts only what Why rests on: an entry added to make a result fresh keeps its arguments
// leaked and written unless its contract guarantees otherwise.
//
// Review checklist for adding or modifying a registry entry:
//  1. Verify exact types.Func.FullName and SSA parameter count (receiver is index 0) via kinds.Resolve.
//  2. Set Leaks[i]=false only when the callee cannot retain argument i beyond the call or alias it
//     into another argument or returned value.
//  3. Set Writes[i]=false only when the callee cannot mutate non-shareable memory reachable from
//     argument i (or when the receiver is documented safe for concurrent use).
//  4. Set Fresh=true only when every pointer-bearing result is a newly allocated value not aliased
//     with any caller-owned argument or shared state.
//  5. Record a concise Why citing the documented contract or invariant, and set Tier appropriately.
//  6. Confirm TestCallTablesResolve, TestOverrideBudget, TestEscapeOracleNoFreshOrWritesOracle, and
//     the Go race corpus (cmd/gosree-corpus) pass with zero soundness regressions.
type FuncOverride struct {
	// Name is the function's types.Func.FullName: "encoding/json.Marshal",
	// "(*bytes.Buffer).Write", "(net.Listener).Accept". It is the key the spawner and lock tables use too.
	Name string
	// Leaks[i] and Writes[i] say the function may retain argument i, or write memory reachable from
	// it. Both follow SSA parameter order (a method's receiver is 0) and have one entry per parameter.
	Leaks, Writes []bool
	// Fresh says every pointer-bearing result is a new allocation nothing else references.
	Fresh bool
	// Why records the documentation or convention the assumption rests on. Required for every entry.
	Why string
	// Tier classifies the entry as stdlib (default when empty) or third_party.
	Tier RegistryTier
}

// EffectiveTier returns o.Tier, defaulting to TierStdlib when omitted.
func (o FuncOverride) EffectiveTier() RegistryTier {
	if o.Tier == "" {
		return TierStdlib
	}
	return o.Tier
}

// funcOverrides is the curated, versioned table of function summaries gosree assumes rather than
// computes. Every entry counts toward the override budget (TestOverrideBudget) and must pass
// kinds.Resolve signature checks when its package is analysed.
var funcOverrides = []FuncOverride{
	// --- bufio ---
	{
		Name:   "bufio.NewReader",
		Leaks:  []bool{true},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "allocates a fresh *bufio.Reader that retains the underlying io.Reader",
		Tier:   TierStdlib,
	},
	{
		Name:   "bufio.NewReaderSize",
		Leaks:  []bool{true, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "allocates a fresh *bufio.Reader (or returns an existing one) retaining the underlying io.Reader",
		Tier:   TierStdlib,
	},
	{
		Name:   "bufio.NewWriter",
		Leaks:  []bool{true},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "allocates a fresh *bufio.Writer that retains the underlying io.Writer",
		Tier:   TierStdlib,
	},
	{
		Name:   "bufio.NewWriterSize",
		Leaks:  []bool{true, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "allocates a fresh *bufio.Writer retaining the underlying io.Writer",
		Tier:   TierStdlib,
	},
	{
		Name:   "bufio.NewReadWriter",
		Leaks:  []bool{true, true},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "allocates a fresh *bufio.ReadWriter retaining its Reader and Writer",
		Tier:   TierStdlib,
	},
	{
		Name:   "bufio.NewScanner",
		Leaks:  []bool{true},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "allocates a fresh *bufio.Scanner that retains the underlying io.Reader",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bufio.Reader).ReadByte",
		Leaks:  []bool{false},
		Writes: []bool{true},
		Fresh:  true,
		Why:    "reads and returns a single byte value without retaining the Reader",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bufio.Reader).Read",
		Leaks:  []bool{false, false},
		Writes: []bool{true, true},
		Fresh:  true,
		Why:    "fills p from the buffer without retaining Reader or p",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bufio.Reader).ReadBytes",
		Leaks:  []bool{false, false},
		Writes: []bool{true, false},
		Fresh:  true,
		Why:    "allocates and returns a fresh byte slice without retaining Reader",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bufio.Reader).ReadString",
		Leaks:  []bool{false, false},
		Writes: []bool{true, false},
		Fresh:  true,
		Why:    "returns an immutable string without retaining Reader",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bufio.Reader).ReadSlice",
		Leaks:  []bool{false, false},
		Writes: []bool{true, false},
		Fresh:  false,
		Why:    "returned slice aliases the Reader's internal buffer; Reader itself is not leaked",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bufio.Reader).ReadLine",
		Leaks:  []bool{false},
		Writes: []bool{true},
		Fresh:  false,
		Why:    "returned slice aliases the Reader's internal buffer; Reader itself is not leaked",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bufio.Reader).Peek",
		Leaks:  []bool{false, false},
		Writes: []bool{true, false},
		Fresh:  false,
		Why:    "returned slice aliases the Reader's internal buffer; Reader itself is not leaked",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bufio.Reader).Discard",
		Leaks:  []bool{false, false},
		Writes: []bool{true, false},
		Fresh:  true,
		Why:    "advances internal read cursor without retaining Reader",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bufio.Reader).Buffered",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "reads internal buffer offsets without mutating or retaining Reader",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bufio.Reader).UnreadByte",
		Leaks:  []bool{false},
		Writes: []bool{true},
		Fresh:  true,
		Why:    "mutates internal read cursor without retaining Reader",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bufio.Reader).Reset",
		Leaks:  []bool{false, true},
		Writes: []bool{true, false},
		Fresh:  false,
		Why:    "resets Reader state and retains the new underlying io.Reader",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bufio.Writer).Write",
		Leaks:  []bool{true, true},
		Writes: []bool{true, false},
		Fresh:  true,
		Why:    "may pass p directly to underlying io.Writer.Write when len(p) > Available; does not modify p",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bufio.Writer).WriteString",
		Leaks:  []bool{true, false},
		Writes: []bool{true, false},
		Fresh:  true,
		Why:    "may flush to underlying io.Writer; string s is immutable",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bufio.Writer).WriteByte",
		Leaks:  []bool{false, false},
		Writes: []bool{true, false},
		Fresh:  true,
		Why:    "appends one byte into internal buffer without retaining Writer",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bufio.Writer).Flush",
		Leaks:  []bool{false},
		Writes: []bool{true},
		Fresh:  true,
		Why:    "flushes buffered data to underlying io.Writer without retaining Writer",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bufio.Writer).Buffered",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "reads buffered byte count without mutating or retaining Writer",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bufio.Writer).Available",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "reads available buffer capacity without mutating or retaining Writer",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bufio.Writer).Reset",
		Leaks:  []bool{false, true},
		Writes: []bool{true, false},
		Fresh:  false,
		Why:    "resets Writer state and retains the new underlying io.Writer",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bufio.Scanner).Scan",
		Leaks:  []bool{false},
		Writes: []bool{true},
		Fresh:  true,
		Why:    "advances scanner token without retaining Scanner",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bufio.Scanner).Text",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "allocates a new string copy of the current token without mutating or retaining Scanner",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bufio.Scanner).Bytes",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  false,
		Why:    "returned slice aliases Scanner's internal buffer; does not mutate or leak Scanner",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bufio.Scanner).Err",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "returns the first non-EOF error without mutating or retaining Scanner",
		Tier:   TierStdlib,
	},

	// --- bytes ---
	{
		Name:   "bytes.NewBuffer",
		Leaks:  []bool{true},
		Writes: []bool{false},
		Fresh:  false,
		Why:    "wraps buf directly so the returned Buffer aliases buf",
		Tier:   TierStdlib,
	},
	{
		Name:   "bytes.NewBufferString",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "copies string s into a freshly allocated *bytes.Buffer",
		Tier:   TierStdlib,
	},
	{
		Name:   "bytes.NewReader",
		Leaks:  []bool{true},
		Writes: []bool{false},
		Fresh:  false,
		Why:    "wraps b directly so the returned Reader aliases b",
		Tier:   TierStdlib,
	},
	{
		Name:   "bytes.Clone",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "returns a freshly allocated copy of b without mutating or retaining b",
		Tier:   TierStdlib,
	},
	{
		Name:   "bytes.Equal",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "pure read-only comparison of two byte slices",
		Tier:   TierStdlib,
	},
	{
		Name:   "bytes.Compare",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "pure read-only lexicographical comparison of two byte slices",
		Tier:   TierStdlib,
	},
	{
		Name:   "bytes.Contains",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "pure read-only substring search over byte slices",
		Tier:   TierStdlib,
	},
	{
		Name:   "bytes.HasPrefix",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "pure read-only prefix check over byte slices",
		Tier:   TierStdlib,
	},
	{
		Name:   "bytes.HasSuffix",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "pure read-only suffix check over byte slices",
		Tier:   TierStdlib,
	},
	{
		Name:   "bytes.Index",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "pure read-only index search over byte slices",
		Tier:   TierStdlib,
	},
	{
		Name:   "bytes.IndexByte",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "pure read-only byte search over a byte slice",
		Tier:   TierStdlib,
	},
	{
		Name:   "bytes.Join",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "allocates a fresh byte slice concatenating s with sep without mutating or retaining inputs",
		Tier:   TierStdlib,
	},
	{
		Name:   "bytes.ToLower",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "returns a freshly allocated lower-case copy of s without mutating or retaining s",
		Tier:   TierStdlib,
	},
	{
		Name:   "bytes.ToUpper",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "returns a freshly allocated upper-case copy of s without mutating or retaining s",
		Tier:   TierStdlib,
	},
	{
		Name:   "bytes.Repeat",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "returns a freshly allocated slice repeating b count times without mutating or retaining b",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bytes.Buffer).Write",
		Leaks:  []bool{false, false},
		Writes: []bool{true, false},
		Fresh:  true,
		Why:    "appends a copy of p to Buffer without mutating or retaining p",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bytes.Buffer).WriteString",
		Leaks:  []bool{false, false},
		Writes: []bool{true, false},
		Fresh:  true,
		Why:    "appends string s to Buffer without retaining Buffer",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bytes.Buffer).WriteByte",
		Leaks:  []bool{false, false},
		Writes: []bool{true, false},
		Fresh:  true,
		Why:    "appends byte c to Buffer without retaining Buffer",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bytes.Buffer).Read",
		Leaks:  []bool{false, false},
		Writes: []bool{true, true},
		Fresh:  true,
		Why:    "copies bytes from Buffer into p without retaining Buffer or p",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bytes.Buffer).ReadByte",
		Leaks:  []bool{false},
		Writes: []bool{true},
		Fresh:  true,
		Why:    "reads one byte from Buffer without retaining Buffer",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bytes.Buffer).Bytes",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  false,
		Why:    "returned slice aliases Buffer's internal backing array",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bytes.Buffer).String",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "returns an immutable string copy of unread buffer bytes",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bytes.Buffer).Len",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "reads unread byte count without mutating or retaining Buffer",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bytes.Buffer).Reset",
		Leaks:  []bool{false},
		Writes: []bool{true},
		Fresh:  false,
		Why:    "resets Buffer offsets without retaining Buffer",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bytes.Buffer).Grow",
		Leaks:  []bool{false, false},
		Writes: []bool{true, false},
		Fresh:  false,
		Why:    "grows Buffer capacity without retaining Buffer",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bytes.Reader).Read",
		Leaks:  []bool{false, false},
		Writes: []bool{true, true},
		Fresh:  true,
		Why:    "copies bytes into p without retaining Reader or p",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bytes.Reader).ReadByte",
		Leaks:  []bool{false},
		Writes: []bool{true},
		Fresh:  true,
		Why:    "reads one byte without retaining Reader",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bytes.Reader).Len",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "reads unread byte count without mutating or retaining Reader",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bytes.Reader).Size",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "reads original slice length without mutating or retaining Reader",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*bytes.Reader).Reset",
		Leaks:  []bool{false, true},
		Writes: []bool{true, false},
		Fresh:  false,
		Why:    "resets Reader to read from b, retaining b",
		Tier:   TierStdlib,
	},

	// --- context ---
	{
		Name:   "context.Background",
		Leaks:  []bool{},
		Writes: []bool{},
		Fresh:  true,
		Why:    "returns the immutable singleton background Context",
		Tier:   TierStdlib,
	},
	{
		Name:   "context.TODO",
		Leaks:  []bool{},
		Writes: []bool{},
		Fresh:  true,
		Why:    "returns the immutable singleton TODO Context",
		Tier:   TierStdlib,
	},
	{
		Name:   "context.WithCancel",
		Leaks:  []bool{true},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "the returned Context is new; its CancelFunc is documented safe to call from multiple goroutines",
		Tier:   TierStdlib,
	},
	{
		Name:   "context.WithCancelCause",
		Leaks:  []bool{true},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "the returned Context is new; its CancelCauseFunc is documented safe to call from multiple goroutines",
		Tier:   TierStdlib,
	},
	{
		Name:   "context.WithTimeout",
		Leaks:  []bool{true, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "the returned Context is new; its CancelFunc is documented safe to call from multiple goroutines",
		Tier:   TierStdlib,
	},
	{
		Name:   "context.WithDeadline",
		Leaks:  []bool{true, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "the returned Context is new; its CancelFunc is documented safe to call from multiple goroutines",
		Tier:   TierStdlib,
	},
	{
		Name:   "context.WithoutCancel",
		Leaks:  []bool{true},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "returns a new derived Context that is safe for concurrent use",
		Tier:   TierStdlib,
	},
	{
		Name:   "context.Cause",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "reads the cancellation error from a concurrent-safe Context without retaining or mutating it",
		Tier:   TierStdlib,
	},
	{
		Name:   "(context.Context).Done",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "Context is documented safe for simultaneous use by multiple goroutines; returns a receive-only channel",
		Tier:   TierStdlib,
	},
	{
		Name:   "(context.Context).Err",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "Context is documented safe for simultaneous use by multiple goroutines; returns an error",
		Tier:   TierStdlib,
	},
	{
		Name:   "(context.Context).Deadline",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "Context is documented safe for simultaneous use by multiple goroutines; returns value types",
		Tier:   TierStdlib,
	},
	{
		Name:   "(context.Context).Value",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  false,
		Why:    "reads a stored value from Context without retaining key or mutating Context; result may alias shared state",
		Tier:   TierStdlib,
	},

	// --- encoding/json ---
	{
		Name:   "encoding/json.Marshal",
		Leaks:  []bool{true},
		Writes: []bool{true},
		Fresh:  true,
		Why:    "returns a copy of its encoder's buffer; the value may run MarshalJSON, so it stays leaked and written",
		Tier:   TierStdlib,
	},
	{
		Name:   "encoding/json.MarshalIndent",
		Leaks:  []bool{true, false, false},
		Writes: []bool{true, false, false},
		Fresh:  true,
		Why:    "returns a fresh indented JSON byte slice; v may run MarshalJSON, so it stays leaked and written",
		Tier:   TierStdlib,
	},
	{
		Name:   "encoding/json.Unmarshal",
		Leaks:  []bool{false, true},
		Writes: []bool{false, true},
		Fresh:  true,
		Why:    "reads data without mutating or retaining it; populates v (which may run UnmarshalJSON)",
		Tier:   TierStdlib,
	},
	{
		Name:   "encoding/json.Valid",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "pure read-only JSON syntax check over data",
		Tier:   TierStdlib,
	},
	{
		Name:   "encoding/json.Compact",
		Leaks:  []bool{false, false},
		Writes: []bool{true, false},
		Fresh:  true,
		Why:    "appends compacted JSON from src into dst without mutating or retaining src",
		Tier:   TierStdlib,
	},
	{
		Name:   "encoding/json.Indent",
		Leaks:  []bool{false, false, false, false},
		Writes: []bool{true, false, false, false},
		Fresh:  true,
		Why:    "appends indented JSON from src into dst without mutating or retaining src",
		Tier:   TierStdlib,
	},
	{
		Name:   "encoding/json.NewEncoder",
		Leaks:  []bool{true},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "allocates a fresh *json.Encoder that retains w",
		Tier:   TierStdlib,
	},
	{
		Name:   "encoding/json.NewDecoder",
		Leaks:  []bool{true},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "allocates a fresh *json.Decoder that retains r",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*encoding/json.Encoder).Encode",
		Leaks:  []bool{false, true},
		Writes: []bool{true, true},
		Fresh:  true,
		Why:    "writes encoded JSON to Encoder's writer; v may run MarshalJSON, so v stays leaked and written",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*encoding/json.Decoder).Decode",
		Leaks:  []bool{false, true},
		Writes: []bool{true, true},
		Fresh:  true,
		Why:    "reads JSON from Decoder's reader into v without retaining Decoder",
		Tier:   TierStdlib,
	},

	// --- fmt ---
	{
		Name:   "fmt.Sprintf",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "formats arguments into a fresh string without retaining arguments",
		Tier:   TierStdlib,
	},
	{
		Name:   "fmt.Sprint",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "formats arguments into a fresh string without retaining arguments",
		Tier:   TierStdlib,
	},
	{
		Name:   "fmt.Sprintln",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "formats arguments into a fresh string without retaining arguments",
		Tier:   TierStdlib,
	},
	{
		Name:   "fmt.Errorf",
		Leaks:  []bool{false, true},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "may wrap %w error arguments in the returned error value",
		Tier:   TierStdlib,
	},
	{
		Name:   "fmt.Fprintf",
		Leaks:  []bool{false, false, false},
		Writes: []bool{true, false, false},
		Fresh:  true,
		Why:    "formats arguments into w without retaining w or arguments",
		Tier:   TierStdlib,
	},
	{
		Name:   "fmt.Fprint",
		Leaks:  []bool{false, false},
		Writes: []bool{true, false},
		Fresh:  true,
		Why:    "formats arguments into w without retaining w or arguments",
		Tier:   TierStdlib,
	},
	{
		Name:   "fmt.Fprintln",
		Leaks:  []bool{false, false},
		Writes: []bool{true, false},
		Fresh:  true,
		Why:    "formats arguments into w without retaining w or arguments",
		Tier:   TierStdlib,
	},
	{
		Name:   "fmt.Printf",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "formats arguments to stdout without retaining arguments",
		Tier:   TierStdlib,
	},
	{
		Name:   "fmt.Print",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "formats arguments to stdout without retaining arguments",
		Tier:   TierStdlib,
	},
	{
		Name:   "fmt.Println",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "formats arguments to stdout without retaining arguments",
		Tier:   TierStdlib,
	},
	{
		Name:   "fmt.Appendf",
		Leaks:  []bool{false, false, false},
		Writes: []bool{true, false, false},
		Fresh:  false,
		Why:    "appends formatted bytes to b without retaining arguments; returned slice may alias b",
		Tier:   TierStdlib,
	},
	{
		Name:   "fmt.Append",
		Leaks:  []bool{false, false},
		Writes: []bool{true, false},
		Fresh:  false,
		Why:    "appends formatted bytes to b without retaining arguments; returned slice may alias b",
		Tier:   TierStdlib,
	},

	// --- io ---
	{
		Name:   "io.ReadAll",
		Leaks:  []bool{true},
		Writes: []bool{true},
		Fresh:  true,
		Why:    "returns the data it read in a slice it allocates; the reader is read, so it is written",
		Tier:   TierStdlib,
	},
	{
		Name:   "io.Copy",
		Leaks:  []bool{true, true},
		Writes: []bool{true, true},
		Fresh:  true,
		Why:    "delegates to dst/src interfaces (including ReaderFrom/WriterTo) which may retain each other",
		Tier:   TierStdlib,
	},
	{
		Name:   "io.CopyN",
		Leaks:  []bool{true, true, false},
		Writes: []bool{true, true, false},
		Fresh:  true,
		Why:    "delegates to dst/src interfaces which may retain each other",
		Tier:   TierStdlib,
	},
	{
		Name:   "io.CopyBuffer",
		Leaks:  []bool{true, true, false},
		Writes: []bool{true, true, true},
		Fresh:  true,
		Why:    "delegates to dst/src interfaces using scratch buf without retaining buf",
		Tier:   TierStdlib,
	},
	{
		Name:   "io.ReadFull",
		Leaks:  []bool{false, false},
		Writes: []bool{true, true},
		Fresh:  true,
		Why:    "reads len(buf) bytes from r into buf without retaining r or buf",
		Tier:   TierStdlib,
	},
	{
		Name:   "io.ReadAtLeast",
		Leaks:  []bool{false, false, false},
		Writes: []bool{true, true, false},
		Fresh:  true,
		Why:    "reads at least min bytes from r into buf without retaining r or buf",
		Tier:   TierStdlib,
	},
	{
		Name:   "io.WriteString",
		Leaks:  []bool{true, false},
		Writes: []bool{true, false},
		Fresh:  true,
		Why:    "delegates to w's WriteString or Write interface method; string s is immutable",
		Tier:   TierStdlib,
	},
	{
		Name:   "io.LimitReader",
		Leaks:  []bool{true, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "returns a fresh Reader wrapper that retains r",
		Tier:   TierStdlib,
	},
	{
		Name:   "io.NopCloser",
		Leaks:  []bool{true},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "returns a fresh ReadCloser wrapper that retains r",
		Tier:   TierStdlib,
	},
	{
		Name:   "(io.Reader).Read",
		Leaks:  []bool{true, true},
		Writes: []bool{true, true},
		Fresh:  true,
		Why:    "Read writes into p and mutates reader state; arbitrary Reader implementations may retain r or p",
		Tier:   TierStdlib,
	},
	{
		Name:   "(io.Writer).Write",
		Leaks:  []bool{true, true},
		Writes: []bool{true, false},
		Fresh:  true,
		Why:    "io.Writer contract states implementations must not modify p; arbitrary implementations may still retain w or p",
		Tier:   TierStdlib,
	},
	{
		Name:   "(io.Closer).Close",
		Leaks:  []bool{true},
		Writes: []bool{true},
		Fresh:  true,
		Why:    "closes the receiver; arbitrary Closer implementations may retain the receiver",
		Tier:   TierStdlib,
	},

	// --- log/slog ---
	{
		Name:   "log/slog.Default",
		Leaks:  []bool{},
		Writes: []bool{},
		Fresh:  true,
		Why:    "returns the global *slog.Logger, which is documented safe for concurrent use",
		Tier:   TierStdlib,
	},
	{
		Name:   "log/slog.New",
		Leaks:  []bool{true},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "allocates a fresh *slog.Logger retaining h",
		Tier:   TierStdlib,
	},
	{
		Name:   "log/slog.Info",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  false,
		Why:    "logs to the concurrent-safe default logger without retaining or mutating arguments",
		Tier:   TierStdlib,
	},
	{
		Name:   "log/slog.Debug",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  false,
		Why:    "logs to the concurrent-safe default logger without retaining or mutating arguments",
		Tier:   TierStdlib,
	},
	{
		Name:   "log/slog.Warn",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  false,
		Why:    "logs to the concurrent-safe default logger without retaining or mutating arguments",
		Tier:   TierStdlib,
	},
	{
		Name:   "log/slog.Error",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  false,
		Why:    "logs to the concurrent-safe default logger without retaining or mutating arguments",
		Tier:   TierStdlib,
	},
	{
		Name:   "log/slog.InfoContext",
		Leaks:  []bool{false, false, false},
		Writes: []bool{false, false, false},
		Fresh:  false,
		Why:    "logs to the concurrent-safe default logger without retaining or mutating arguments",
		Tier:   TierStdlib,
	},
	{
		Name:   "log/slog.DebugContext",
		Leaks:  []bool{false, false, false},
		Writes: []bool{false, false, false},
		Fresh:  false,
		Why:    "logs to the concurrent-safe default logger without retaining or mutating arguments",
		Tier:   TierStdlib,
	},
	{
		Name:   "log/slog.WarnContext",
		Leaks:  []bool{false, false, false},
		Writes: []bool{false, false, false},
		Fresh:  false,
		Why:    "logs to the concurrent-safe default logger without retaining or mutating arguments",
		Tier:   TierStdlib,
	},
	{
		Name:   "log/slog.ErrorContext",
		Leaks:  []bool{false, false, false},
		Writes: []bool{false, false, false},
		Fresh:  false,
		Why:    "logs to the concurrent-safe default logger without retaining or mutating arguments",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*log/slog.Logger).Info",
		Leaks:  []bool{false, false, false},
		Writes: []bool{false, false, false},
		Fresh:  false,
		Why:    "*slog.Logger is documented safe for concurrent use; emits record without retaining or mutating args",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*log/slog.Logger).Debug",
		Leaks:  []bool{false, false, false},
		Writes: []bool{false, false, false},
		Fresh:  false,
		Why:    "*slog.Logger is documented safe for concurrent use; emits record without retaining or mutating args",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*log/slog.Logger).Warn",
		Leaks:  []bool{false, false, false},
		Writes: []bool{false, false, false},
		Fresh:  false,
		Why:    "*slog.Logger is documented safe for concurrent use; emits record without retaining or mutating args",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*log/slog.Logger).Error",
		Leaks:  []bool{false, false, false},
		Writes: []bool{false, false, false},
		Fresh:  false,
		Why:    "*slog.Logger is documented safe for concurrent use; emits record without retaining or mutating args",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*log/slog.Logger).InfoContext",
		Leaks:  []bool{false, false, false, false},
		Writes: []bool{false, false, false, false},
		Fresh:  false,
		Why:    "*slog.Logger is documented safe for concurrent use; emits record without retaining or mutating args",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*log/slog.Logger).DebugContext",
		Leaks:  []bool{false, false, false, false},
		Writes: []bool{false, false, false, false},
		Fresh:  false,
		Why:    "*slog.Logger is documented safe for concurrent use; emits record without retaining or mutating args",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*log/slog.Logger).WarnContext",
		Leaks:  []bool{false, false, false, false},
		Writes: []bool{false, false, false, false},
		Fresh:  false,
		Why:    "*slog.Logger is documented safe for concurrent use; emits record without retaining or mutating args",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*log/slog.Logger).ErrorContext",
		Leaks:  []bool{false, false, false, false},
		Writes: []bool{false, false, false, false},
		Fresh:  false,
		Why:    "*slog.Logger is documented safe for concurrent use; emits record without retaining or mutating args",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*log/slog.Logger).With",
		Leaks:  []bool{false, true},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "returns a fresh child *slog.Logger retaining the supplied attribute arguments",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*log/slog.Logger).WithGroup",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "returns a fresh child *slog.Logger with the given group name",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*log/slog.Logger).Enabled",
		Leaks:  []bool{false, false, false},
		Writes: []bool{false, false, false},
		Fresh:  true,
		Why:    "checks whether logging is enabled at level without retaining or mutating arguments",
		Tier:   TierStdlib,
	},
	{
		Name:   "log/slog.String",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "constructs a value-typed Attr from immutable strings",
		Tier:   TierStdlib,
	},
	{
		Name:   "log/slog.Int",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "constructs a value-typed Attr from immutable primitives",
		Tier:   TierStdlib,
	},
	{
		Name:   "log/slog.Int64",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "constructs a value-typed Attr from immutable primitives",
		Tier:   TierStdlib,
	},
	{
		Name:   "log/slog.Uint64",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "constructs a value-typed Attr from immutable primitives",
		Tier:   TierStdlib,
	},
	{
		Name:   "log/slog.Float64",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "constructs a value-typed Attr from immutable primitives",
		Tier:   TierStdlib,
	},
	{
		Name:   "log/slog.Bool",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "constructs a value-typed Attr from immutable primitives",
		Tier:   TierStdlib,
	},
	{
		Name:   "log/slog.Duration",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "constructs a value-typed Attr from immutable primitives",
		Tier:   TierStdlib,
	},
	{
		Name:   "log/slog.Time",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "constructs a value-typed Attr from immutable time.Time",
		Tier:   TierStdlib,
	},
	{
		Name:   "log/slog.Any",
		Leaks:  []bool{false, true},
		Writes: []bool{false, false},
		Fresh:  false,
		Why:    "stores value inside the returned Attr without mutating it",
		Tier:   TierStdlib,
	},
	{
		Name:   "log/slog.Group",
		Leaks:  []bool{false, true},
		Writes: []bool{false, false},
		Fresh:  false,
		Why:    "stores group args inside the returned Attr without mutating them",
		Tier:   TierStdlib,
	},

	// --- net ---
	{
		Name:   "net.Dial",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "returns a newly established net.Conn",
		Tier:   TierStdlib,
	},
	{
		Name:   "net.DialTimeout",
		Leaks:  []bool{false, false, false},
		Writes: []bool{false, false, false},
		Fresh:  true,
		Why:    "returns a newly established net.Conn",
		Tier:   TierStdlib,
	},
	{
		Name:   "net.Listen",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "returns a newly allocated net.Listener",
		Tier:   TierStdlib,
	},
	{
		Name:   "net.SplitHostPort",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "pure string parsing returning host, port, and error",
		Tier:   TierStdlib,
	},
	{
		Name:   "net.JoinHostPort",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "pure string formatting returning an address string",
		Tier:   TierStdlib,
	},
	{
		Name:   "net.ParseIP",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "parses string s into a freshly allocated net.IP slice",
		Tier:   TierStdlib,
	},
	{
		Name:   "(net.Listener).Accept",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "net.Listener is documented safe for concurrent use; Accept returns a fresh net.Conn",
		Tier:   TierStdlib,
	},
	{
		Name:   "(net.Listener).Close",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "net.Listener is documented safe for concurrent use; Close does not retain the listener",
		Tier:   TierStdlib,
	},
	{
		Name:   "(net.Listener).Addr",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  false,
		Why:    "net.Listener is documented safe for concurrent use; returns the listener's network address",
		Tier:   TierStdlib,
	},
	{
		Name:   "(net.Conn).Read",
		Leaks:  []bool{true, true},
		Writes: []bool{false, true},
		Fresh:  true,
		Why:    "net.Conn is documented safe for simultaneous use by multiple goroutines; Read writes into b",
		Tier:   TierStdlib,
	},
	{
		Name:   "(net.Conn).Write",
		Leaks:  []bool{true, true},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "net.Conn is documented safe for simultaneous use by multiple goroutines; Write does not modify b",
		Tier:   TierStdlib,
	},
	{
		Name:   "(net.Conn).Close",
		Leaks:  []bool{true},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "net.Conn is documented safe for simultaneous use by multiple goroutines",
		Tier:   TierStdlib,
	},
	{
		Name:   "(net.Conn).LocalAddr",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  false,
		Why:    "net.Conn is documented safe for simultaneous use by multiple goroutines; returns local address",
		Tier:   TierStdlib,
	},
	{
		Name:   "(net.Conn).RemoteAddr",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  false,
		Why:    "net.Conn is documented safe for simultaneous use by multiple goroutines; returns remote address",
		Tier:   TierStdlib,
	},
	{
		Name:   "(net.Conn).SetDeadline",
		Leaks:  []bool{true, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "net.Conn is documented safe for simultaneous use by multiple goroutines; t is value-typed time.Time",
		Tier:   TierStdlib,
	},
	{
		Name:   "(net.Conn).SetReadDeadline",
		Leaks:  []bool{true, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "net.Conn is documented safe for simultaneous use by multiple goroutines; t is value-typed time.Time",
		Tier:   TierStdlib,
	},
	{
		Name:   "(net.Conn).SetWriteDeadline",
		Leaks:  []bool{true, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "net.Conn is documented safe for simultaneous use by multiple goroutines; t is value-typed time.Time",
		Tier:   TierStdlib,
	},

	// --- net/http ---
	{
		Name:   "net/http.NewRequest",
		Leaks:  []bool{false, false, true},
		Writes: []bool{false, false, false},
		Fresh:  true,
		Why:    "allocates a fresh *http.Request retaining the body io.Reader",
		Tier:   TierStdlib,
	},
	{
		Name:   "net/http.NewRequestWithContext",
		Leaks:  []bool{true, false, false, true},
		Writes: []bool{false, false, false, false},
		Fresh:  true,
		Why:    "allocates a fresh *http.Request retaining ctx and body",
		Tier:   TierStdlib,
	},
	{
		Name:   "net/http.Error",
		Leaks:  []bool{false, false, false},
		Writes: []bool{true, false, false},
		Fresh:  false,
		Why:    "writes an error response to w without retaining w",
		Tier:   TierStdlib,
	},
	{
		Name:   "net/http.Redirect",
		Leaks:  []bool{false, false, false, false},
		Writes: []bool{true, false, false, false},
		Fresh:  false,
		Why:    "writes redirect headers to w while reading r without retaining w or r",
		Tier:   TierStdlib,
	},
	{
		Name:   "net/http.NotFound",
		Leaks:  []bool{false, false},
		Writes: []bool{true, false},
		Fresh:  false,
		Why:    "writes a 404 response to w without retaining w or r",
		Tier:   TierStdlib,
	},
	{
		Name:   "net/http.StatusText",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "pure lookup returning an immutable status string",
		Tier:   TierStdlib,
	},
	{
		Name:   "net/http.CanonicalHeaderKey",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "pure string canonicalization",
		Tier:   TierStdlib,
	},
	{
		Name:   "(net/http.ResponseWriter).Header",
		Leaks:  []bool{true},
		Writes: []bool{false},
		Fresh:  false,
		Why:    "returns the ResponseWriter's header map without mutating it",
		Tier:   TierStdlib,
	},
	{
		Name:   "(net/http.ResponseWriter).Write",
		Leaks:  []bool{true, true},
		Writes: []bool{true, false},
		Fresh:  true,
		Why:    "io.Writer contract: writes response body without modifying b",
		Tier:   TierStdlib,
	},
	{
		Name:   "(net/http.ResponseWriter).WriteHeader",
		Leaks:  []bool{true, false},
		Writes: []bool{true, false},
		Fresh:  false,
		Why:    "sends HTTP response status code",
		Tier:   TierStdlib,
	},
	{
		Name:   "(net/http.Header).Get",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "reads header map value without mutating or retaining Header",
		Tier:   TierStdlib,
	},
	{
		Name:   "(net/http.Header).Set",
		Leaks:  []bool{false, false, false},
		Writes: []bool{true, false, false},
		Fresh:  false,
		Why:    "mutates Header map entry without retaining Header",
		Tier:   TierStdlib,
	},
	{
		Name:   "(net/http.Header).Add",
		Leaks:  []bool{false, false, false},
		Writes: []bool{true, false, false},
		Fresh:  false,
		Why:    "appends to Header map entry without retaining Header",
		Tier:   TierStdlib,
	},
	{
		Name:   "(net/http.Header).Del",
		Leaks:  []bool{false, false},
		Writes: []bool{true, false},
		Fresh:  false,
		Why:    "deletes Header map entry without retaining Header",
		Tier:   TierStdlib,
	},
	{
		Name:   "(net/http.Header).Clone",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "returns a freshly allocated deep copy of Header",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*net/http.Request).Context",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "returns the request's concurrent-safe context.Context without mutating or retaining Request",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*net/http.Request).WithContext",
		Leaks:  []bool{true, true},
		Writes: []bool{false, false},
		Fresh:  false,
		Why:    "returns a shallow copy of Request sharing fields with r and retaining ctx",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*net/http.Request).Clone",
		Leaks:  []bool{false, true},
		Writes: []bool{false, false},
		Fresh:  false,
		Why:    "deep-copies Request metadata while sharing Body and retaining ctx",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*net/http.Request).Cookie",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "parses Cookie header into a freshly allocated *http.Cookie without mutating or retaining Request",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*net/http.Request).FormValue",
		Leaks:  []bool{false, false},
		Writes: []bool{true, false},
		Fresh:  true,
		Why:    "lazily parses form fields on Request and returns an immutable string",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*net/http.Request).PathValue",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "reads wildcard path value from Request without mutating or retaining Request",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*net/http.Client).Do",
		Leaks:  []bool{false, true},
		Writes: []bool{false, true},
		Fresh:  true,
		Why:    "*http.Client is documented safe for concurrent use; returns a freshly allocated *http.Response",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*net/http.Client).Get",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "*http.Client is documented safe for concurrent use; returns a freshly allocated *http.Response",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*net/http.Client).Post",
		Leaks:  []bool{false, false, false, true},
		Writes: []bool{false, false, false, true},
		Fresh:  true,
		Why:    "*http.Client is documented safe for concurrent use; reads body and returns a fresh *http.Response",
		Tier:   TierStdlib,
	},

	// --- strings ---
	{
		Name:   "strings.Clone",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "pure string copy",
		Tier:   TierStdlib,
	},
	{
		Name:   "strings.Contains",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "pure read-only substring check",
		Tier:   TierStdlib,
	},
	{
		Name:   "strings.HasPrefix",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "pure read-only prefix check",
		Tier:   TierStdlib,
	},
	{
		Name:   "strings.HasSuffix",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "pure read-only suffix check",
		Tier:   TierStdlib,
	},
	{
		Name:   "strings.Index",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "pure read-only index search",
		Tier:   TierStdlib,
	},
	{
		Name:   "strings.Split",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "returns a freshly allocated []string of immutable substrings",
		Tier:   TierStdlib,
	},
	{
		Name:   "strings.Join",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "reads elems without mutating or retaining the slice and returns an immutable string",
		Tier:   TierStdlib,
	},
	{
		Name:   "strings.TrimSpace",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "pure string transformation",
		Tier:   TierStdlib,
	},
	{
		Name:   "strings.TrimPrefix",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "pure string transformation",
		Tier:   TierStdlib,
	},
	{
		Name:   "strings.TrimSuffix",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "pure string transformation",
		Tier:   TierStdlib,
	},
	{
		Name:   "strings.ToLower",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "pure string transformation",
		Tier:   TierStdlib,
	},
	{
		Name:   "strings.ToUpper",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "pure string transformation",
		Tier:   TierStdlib,
	},
	{
		Name:   "strings.ReplaceAll",
		Leaks:  []bool{false, false, false},
		Writes: []bool{false, false, false},
		Fresh:  true,
		Why:    "pure string transformation",
		Tier:   TierStdlib,
	},
	{
		Name:   "strings.EqualFold",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "pure case-insensitive string comparison",
		Tier:   TierStdlib,
	},
	{
		Name:   "strings.Cut",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "pure string split",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*strings.Builder).Write",
		Leaks:  []bool{false, false},
		Writes: []bool{true, false},
		Fresh:  true,
		Why:    "appends a copy of p to Builder without mutating or retaining p",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*strings.Builder).WriteString",
		Leaks:  []bool{false, false},
		Writes: []bool{true, false},
		Fresh:  true,
		Why:    "appends string s to Builder without retaining Builder",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*strings.Builder).WriteByte",
		Leaks:  []bool{false, false},
		Writes: []bool{true, false},
		Fresh:  true,
		Why:    "appends byte c to Builder without retaining Builder",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*strings.Builder).String",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "returns an immutable string without mutating or retaining Builder",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*strings.Builder).Len",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "reads accumulated byte count without mutating or retaining Builder",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*strings.Builder).Reset",
		Leaks:  []bool{false},
		Writes: []bool{true},
		Fresh:  false,
		Why:    "resets Builder without retaining it",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*strings.Builder).Grow",
		Leaks:  []bool{false, false},
		Writes: []bool{true, false},
		Fresh:  false,
		Why:    "grows Builder capacity without retaining it",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*strings.Reader).Read",
		Leaks:  []bool{false, false},
		Writes: []bool{true, true},
		Fresh:  true,
		Why:    "copies bytes into b without retaining Reader or b",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*strings.Reader).ReadByte",
		Leaks:  []bool{false},
		Writes: []bool{true},
		Fresh:  true,
		Why:    "reads one byte without retaining Reader",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*strings.Reader).Len",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "reads unread byte count without mutating or retaining Reader",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*strings.Reader).Size",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "reads original string length without mutating or retaining Reader",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*strings.Reader).Reset",
		Leaks:  []bool{false, false},
		Writes: []bool{true, false},
		Fresh:  false,
		Why:    "resets Reader to read from immutable string s",
		Tier:   TierStdlib,
	},

	// --- time ---
	{
		Name:   "time.Now",
		Leaks:  []bool{},
		Writes: []bool{},
		Fresh:  true,
		Why:    "returns a value-typed time.Time",
		Tier:   TierStdlib,
	},
	{
		Name:   "time.Since",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "returns value-typed time.Duration from value-typed time.Time",
		Tier:   TierStdlib,
	},
	{
		Name:   "time.Until",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "returns value-typed time.Duration from value-typed time.Time",
		Tier:   TierStdlib,
	},
	{
		Name:   "time.Sleep",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  false,
		Why:    "pauses the current goroutine for a value-typed duration",
		Tier:   TierStdlib,
	},
	{
		Name:   "time.NewTimer",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "allocates a fresh *time.Timer whose C channel is synchronized by the runtime",
		Tier:   TierStdlib,
	},
	{
		Name:   "time.NewTicker",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "allocates a fresh *time.Ticker whose C channel is synchronized by the runtime",
		Tier:   TierStdlib,
	},
	{
		Name:   "time.After",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "returns a receive-only channel from a freshly created runtime timer",
		Tier:   TierStdlib,
	},
	{
		Name:   "time.Parse",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "parses immutable strings into value-typed time.Time",
		Tier:   TierStdlib,
	},
	{
		Name:   "time.ParseDuration",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "parses immutable string into value-typed time.Duration",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*time.Timer).Reset",
		Leaks:  []bool{false, false},
		Writes: []bool{true, false},
		Fresh:  true,
		Why:    "resets the runtime timer without retaining the Timer pointer",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*time.Timer).Stop",
		Leaks:  []bool{false},
		Writes: []bool{true},
		Fresh:  true,
		Why:    "stops the runtime timer without retaining the Timer pointer",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*time.Ticker).Reset",
		Leaks:  []bool{false, false},
		Writes: []bool{true, false},
		Fresh:  false,
		Why:    "resets the runtime ticker without retaining the Ticker pointer",
		Tier:   TierStdlib,
	},
	{
		Name:   "(*time.Ticker).Stop",
		Leaks:  []bool{false},
		Writes: []bool{true},
		Fresh:  false,
		Why:    "stops the runtime ticker without retaining the Ticker pointer",
		Tier:   TierStdlib,
	},
	{
		Name:   "(time.Time).Add",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "pure value-type time arithmetic",
		Tier:   TierStdlib,
	},
	{
		Name:   "(time.Time).Sub",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "pure value-type time arithmetic",
		Tier:   TierStdlib,
	},
	{
		Name:   "(time.Time).Before",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "pure value-type time comparison",
		Tier:   TierStdlib,
	},
	{
		Name:   "(time.Time).After",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "pure value-type time comparison",
		Tier:   TierStdlib,
	},
	{
		Name:   "(time.Time).Equal",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "pure value-type time comparison",
		Tier:   TierStdlib,
	},
	{
		Name:   "(time.Time).Format",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "pure value-type formatting returning an immutable string",
		Tier:   TierStdlib,
	},
	{
		Name:   "(time.Time).IsZero",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "pure value-type predicate",
		Tier:   TierStdlib,
	},
	{
		Name:   "(time.Time).Unix",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "pure value-type accessor",
		Tier:   TierStdlib,
	},
	{
		Name:   "(time.Time).UTC",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "pure value-type location conversion",
		Tier:   TierStdlib,
	},
	{
		Name:   "(time.Duration).String",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "pure primitive formatting",
		Tier:   TierStdlib,
	},
	{
		Name:   "(time.Duration).Milliseconds",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "pure primitive conversion",
		Tier:   TierStdlib,
	},
	{
		Name:   "(time.Duration).Seconds",
		Leaks:  []bool{false},
		Writes: []bool{false},
		Fresh:  true,
		Why:    "pure primitive conversion",
		Tier:   TierStdlib,
	},

	// --- Third-party: github.com/gin-gonic/gin ---
	// Curation note: checked via kinds.Resolve whenever GoSree analyses a module importing gin.
	{
		Name:   "(*github.com/gin-gonic/gin.Context).AbortWithError",
		Leaks:  []bool{false, false, true},
		Writes: []bool{true, false, false},
		Fresh:  false,
		Why:    "sets HTTP status and records err on Context.Errors without retaining Context",
		Tier:   TierThirdParty,
	},
	{
		Name:   "(*github.com/gin-gonic/gin.Context).AbortWithStatus",
		Leaks:  []bool{false, false},
		Writes: []bool{true, false},
		Fresh:  false,
		Why:    "aborts handler chain and writes HTTP status without retaining Context",
		Tier:   TierThirdParty,
	},
	{
		Name:   "(*github.com/gin-gonic/gin.Context).AbortWithStatusJSON",
		Leaks:  []bool{false, false, true},
		Writes: []bool{true, false, true},
		Fresh:  false,
		Why:    "aborts handler chain and serializes jsonObj (which may run MarshalJSON) without retaining Context",
		Tier:   TierThirdParty,
	},
	{
		Name:   "(*github.com/gin-gonic/gin.Context).JSON",
		Leaks:  []bool{false, false, true},
		Writes: []bool{true, false, true},
		Fresh:  false,
		Why:    "serializes obj (which may run MarshalJSON) to response writer without retaining Context",
		Tier:   TierThirdParty,
	},
	{
		Name:   "(*github.com/gin-gonic/gin.Context).String",
		Leaks:  []bool{false, false, false, false},
		Writes: []bool{true, false, false, false},
		Fresh:  false,
		Why:    "formats string response to writer without retaining Context or format values",
		Tier:   TierThirdParty,
	},
	{
		Name:   "(*github.com/gin-gonic/gin.Context).Status",
		Leaks:  []bool{false, false},
		Writes: []bool{true, false},
		Fresh:  false,
		Why:    "sets HTTP response status code without retaining Context",
		Tier:   TierThirdParty,
	},
	{
		Name:   "(*github.com/gin-gonic/gin.Context).Param",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "reads URL path parameter string without mutating or retaining Context",
		Tier:   TierThirdParty,
	},
	{
		Name:   "(*github.com/gin-gonic/gin.Context).Query",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "reads URL query parameter string without mutating or retaining Context",
		Tier:   TierThirdParty,
	},
	{
		Name:   "(*github.com/gin-gonic/gin.Context).Header",
		Leaks:  []bool{false, false, false},
		Writes: []bool{true, false, false},
		Fresh:  false,
		Why:    "sets response header without retaining Context",
		Tier:   TierThirdParty,
	},
	{
		Name:   "(*github.com/gin-gonic/gin.Context).GetHeader",
		Leaks:  []bool{false, false},
		Writes: []bool{false, false},
		Fresh:  true,
		Why:    "reads request header string without mutating or retaining Context",
		Tier:   TierThirdParty,
	},
	{
		Name:   "(*github.com/gin-gonic/gin.Context).ShouldBindJSON",
		Leaks:  []bool{false, true},
		Writes: []bool{true, true},
		Fresh:  true,
		Why:    "decodes JSON request body into obj without retaining Context",
		Tier:   TierThirdParty,
	},
	{
		Name:   "(*github.com/gin-gonic/gin.Context).Error",
		Leaks:  []bool{false, true},
		Writes: []bool{true, false},
		Fresh:  false,
		Why:    "appends err to Context.Errors without retaining Context",
		Tier:   TierThirdParty,
	},

	// --- Third-party: github.com/gorilla/websocket ---
	// Curation note: checked via kinds.Resolve whenever GoSree analyses a module importing gorilla/websocket.
	{
		Name:   "(*github.com/gorilla/websocket.Upgrader).Upgrade",
		Leaks:  []bool{false, false, false, false},
		Writes: []bool{false, true, true, false},
		Fresh:  true,
		Why:    "upgrades HTTP connection and returns a freshly allocated *websocket.Conn without retaining Upgrader, w, r, or responseHeader",
		Tier:   TierThirdParty,
	},
	{
		Name:   "(*github.com/gorilla/websocket.Conn).ReadMessage",
		Leaks:  []bool{false},
		Writes: []bool{true},
		Fresh:  true,
		Why:    "reads the next message into a freshly allocated byte slice without retaining Conn",
		Tier:   TierThirdParty,
	},
	{
		Name:   "(*github.com/gorilla/websocket.Conn).WriteMessage",
		Leaks:  []bool{false, false, false},
		Writes: []bool{true, false, false},
		Fresh:  true,
		Why:    "writes data frame to connection without mutating or retaining data",
		Tier:   TierThirdParty,
	},
	{
		Name:   "(*github.com/gorilla/websocket.Conn).WriteJSON",
		Leaks:  []bool{false, true},
		Writes: []bool{true, true},
		Fresh:  true,
		Why:    "encodes v as JSON (v may run MarshalJSON) without retaining Conn",
		Tier:   TierThirdParty,
	},
	{
		Name:   "(*github.com/gorilla/websocket.Conn).ReadJSON",
		Leaks:  []bool{false, true},
		Writes: []bool{true, true},
		Fresh:  true,
		Why:    "decodes JSON message into v without retaining Conn",
		Tier:   TierThirdParty,
	},
	{
		Name:   "(*github.com/gorilla/websocket.Conn).Close",
		Leaks:  []bool{false},
		Writes: []bool{true},
		Fresh:  true,
		Why:    "closes the underlying network connection without retaining Conn",
		Tier:   TierThirdParty,
	},
	{
		Name:   "(*github.com/gorilla/websocket.Conn).SetReadDeadline",
		Leaks:  []bool{false, false},
		Writes: []bool{true, false},
		Fresh:  true,
		Why:    "sets read deadline using value-typed time.Time without retaining Conn",
		Tier:   TierThirdParty,
	},
	{
		Name:   "(*github.com/gorilla/websocket.Conn).SetWriteDeadline",
		Leaks:  []bool{false, false},
		Writes: []bool{true, false},
		Fresh:  true,
		Why:    "sets write deadline using value-typed time.Time without retaining Conn",
		Tier:   TierThirdParty,
	},
	{
		Name:   "(*github.com/gorilla/websocket.Conn).WriteControl",
		Leaks:  []bool{false, false, false, false},
		Writes: []bool{false, false, false, false},
		Fresh:  true,
		Why:    "documented safe to call concurrently with other writes; does not mutate or retain data",
		Tier:   TierThirdParty,
	},
}

// ThirdPartyFuncOverrides returns the subset of funcOverrides belonging to curated third-party
// packages, sorted by name.
func ThirdPartyFuncOverrides() []FuncOverride {
	var out []FuncOverride
	for _, o := range funcOverrides {
		if o.EffectiveTier() == TierThirdParty {
			out = append(out, o)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// FuncOverrides returns the function override table, sorted by name.
func FuncOverrides() []FuncOverride {
	out := append([]FuncOverride(nil), funcOverrides...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

var funcOverrideByName = func() map[string]FuncOverride {
	m := map[string]FuncOverride{}
	for _, o := range funcOverrides {
		m[o.Name] = o
	}
	return m
}()

// FuncOverrideFor returns the override for the function with this FullName.
func FuncOverrideFor(fullName string) (FuncOverride, bool) {
	o, ok := funcOverrideByName[fullName]
	return o, ok
}

// PackageOf returns the import path of the package a FullName ("pkg/path.F", "(*pkg/path.T).M",
// "(pkg/path.T).M", "(*pkg/path.T[P]).M") belongs to.
func PackageOf(fullName string) string {
	_, typeName, _ := splitFullName(fullName)
	if typeName != "" {
		if br := strings.IndexByte(typeName, '['); br >= 0 {
			typeName = typeName[:br]
		}
		return typeName[:strings.LastIndex(typeName, ".")]
	}
	if br := strings.IndexByte(fullName, '['); br >= 0 {
		fullName = fullName[:br]
	}
	// A function name has no dots; a package path's last element may ("gopkg.in/yaml.v3").
	return fullName[:strings.LastIndex(fullName, ".")]
}

// splitFullName splits a method's FullName into its receiver (pointer or not), its qualified type
// name and its method name. For a function it returns an empty type name.
func splitFullName(name string) (pointer bool, typeName, method string) {
	if !strings.HasPrefix(name, "(") {
		return false, "", ""
	}
	end := strings.Index(name, ").")
	if end < 0 {
		return false, "", ""
	}
	recv := name[1:end]
	if strings.HasPrefix(recv, "*") {
		pointer, recv = true, recv[1:]
	}
	return pointer, recv, name[end+2:]
}

// Resolve finds the function of pkg whose FullName is name. It is the one resolver the call tables
// (spawners, lock operations, function overrides) are checked with, so a renamed function fails the
// check instead of silently dropping out of a table.
func Resolve(pkg *types.Package, name string) (*types.Func, error) {
	if PackageOf(name) != pkg.Path() {
		return nil, fmt.Errorf("%s is not in package %s", name, pkg.Path())
	}
	var obj types.Object
	if pointer, typeName, method := splitFullName(name); typeName != "" {
		bareType := typeName
		if br := strings.IndexByte(bareType, '['); br >= 0 {
			bareType = bareType[:br]
		}
		tn, ok := pkg.Scope().Lookup(bareType[strings.LastIndex(bareType, ".")+1:]).(*types.TypeName)
		if !ok {
			return nil, fmt.Errorf("%s: package %s has no type %s", name, pkg.Path(), bareType)
		}
		t := tn.Type()
		if pointer {
			t = types.NewPointer(t)
		}
		obj, _, _ = types.LookupFieldOrMethod(t, false, pkg, method)
	} else {
		bareFn := name
		if br := strings.IndexByte(bareFn, '['); br >= 0 {
			bareFn = bareFn[:br]
		}
		obj = pkg.Scope().Lookup(bareFn[strings.LastIndex(bareFn, ".")+1:])
	}
	fn, ok := obj.(*types.Func)
	if !ok || fn.FullName() != name {
		return nil, fmt.Errorf("%s does not match any function of %s", name, pkg.Path())
	}
	return fn, nil
}

// Params returns the number of SSA parameters of fn: its receiver, if any, then its parameters.
func Params(fn *types.Func) int {
	sig := fn.Signature()
	n := sig.Params().Len()
	if sig.Recv() != nil {
		n++
	}
	return n
}

// CheckFuncOverrides checks every entry of overrides that belongs to pkg: its name resolves to a
// function of pkg and its Leaks and Writes have one flag per parameter. An entry that does not match
// is an error, never a skipped entry.
func CheckFuncOverrides(pkg *types.Package, overrides []FuncOverride) error {
	for _, o := range overrides {
		if PackageOf(o.Name) != pkg.Path() {
			continue
		}
		fn, err := Resolve(pkg, o.Name)
		if err != nil {
			return fmt.Errorf("function override: %w", err)
		}
		if n := Params(fn); len(o.Leaks) != n || len(o.Writes) != n {
			return fmt.Errorf("function override %s: %d parameters, but %d Leaks and %d Writes flags", o.Name, n, len(o.Leaks), len(o.Writes))
		}
	}
	return nil
}
