package ownership

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/bharathvbcr/gosree/internal/kinds"
)

// CallForwardRule says a function forwards argument ArgParam to slot Slot of the callable
// (or method MethodName on the receiver) passed in TargetParam.
type CallForwardRule struct {
	TargetParam int
	MethodName  string
	Slot        int
	ArgParam    int
	// Path, if not empty, says that it is not the argument but the address of what is at Path from it (pathFrom) that is
	// forwarded, as in p.Put(&w.J). Only a fact says it, it is Sure then, and only handover.go looks at such a rule.
	Path string
	// Sure: whenever the function returns no error it has made this call, which has returned none either, and
	// nothing on the way may have waited (handover.go). Only a fact says it.
	Sure bool
	// Fails: the function returns an error only if this call has returned one, and it has made no other such call that
	// returned none (forwarded.go). Only a fact says it.
	Fails bool
	// Else: the target is a method, and the function may wait for what that starts: it does something else with the value
	// that it calls the method of, calls another one that it is given, or waits itself (doesElse in forwarded.go). Only a
	// fact says it.
	Else bool
}

// transferKind classifies how a callee parameter transfers ownership across a boundary.
type transferKind uint8

const (
	transferNone transferKind = iota
	transferIso
	transferSpawn
	transferMove
	transferCrosses
)

// transferRank orders transfer kinds from weakest (0) to strongest (4) for monotone merging:
// transferNone < transferCrosses < transferMove < transferSpawn < transferIso.
func transferRank(k transferKind) int {
	switch k {
	case transferIso:
		return 4
	case transferSpawn:
		return 3
	case transferMove:
		return 2
	case transferCrosses:
		return 1
	default:
		return 0
	}
}

func (k transferKind) emitsTransfer() bool {
	return k == transferIso || k == transferSpawn || k == transferMove
}

func mergeTransferKind(a, b transferKind) transferKind {
	if transferRank(b) > transferRank(a) {
		return b
	}
	return a
}

func transferKindsFromFact(f FuncFact) []transferKind {
	n := max(len(f.Iso), len(f.Spawns), len(f.Moves), len(f.Crosses))
	if n == 0 {
		return nil
	}
	out := make([]transferKind, n)
	for i := range out {
		switch {
		case i < len(f.Iso) && f.Iso[i]:
			out[i] = transferIso
		case i < len(f.Spawns) && f.Spawns[i]:
			out[i] = transferSpawn
		case i < len(f.Moves) && f.Moves[i]:
			out[i] = transferMove
		case i < len(f.Crosses) && f.Crosses[i]:
			out[i] = transferCrosses
		}
	}
	return out
}

// FuncFact summarises how a function treats its arguments, so callers in other packages can check
// moves across the call. Index i follows SSA parameter order: the receiver, when there is one, is 0.
type FuncFact struct {
	// Leaks[i]: the function may retain, share or move argument i, or mix it with memory the caller
	// does not own, other than by linking it to another argument or a result (Links).
	Leaks []bool
	// Iso[i]: parameter i is //gosree:iso, so passing an argument to it moves the argument.
	Iso []bool
	// Spawns[i]: parameter i is a function value that the callee starts on another goroutine or sends
	// on a channel, so passing a callback to it is a goroutine boundary.
	Spawns []bool
	// SyncCall[i]: parameter i is a function value that the callee only invokes synchronously before
	// returning (or forwards to another SyncCall parameter) and never stores, returns, sends, or
	// spawns.
	SyncCall []bool
	// Fresh: every pointer-bearing result is a fresh allocation that nothing else references, or
	// memory of the arguments it is linked to (Links).
	Fresh bool
	// FreshResult[k]: result k is a fresh allocation that nothing else references, or memory of the
	// arguments it is linked to (Links).
	FreshResult []bool
	// Writes[i]: the function may write memory reachable from argument i (through its pointers, map
	// or slice), itself or through functions it calls.
	Writes []bool
	// Reads[i]: the function may read memory reachable from argument i (through its pointers, map
	// or slice), itself or through functions it calls.
	Reads []bool
	// ReflectsStruct[i]: the function may inspect fields of argument i via reflection (e.g.
	// reflect.ValueOf, fmt.Println, fmt.Fprintf, encoding/json.Marshal).
	ReflectsStruct []bool
	// Releases[i]: the function may unlock a mutex reachable from argument i (directly, through a
	// field or container element, or through a callee).
	Releases []bool
	// ReleasesGlobal: the function may unlock a package-level mutex directly or through a callee.
	ReleasesGlobal bool
	// Crosses[i]: parameter i (of any type) reaches a goroutine boundary (evTransfer) in the callee.
	Crosses []bool
	// Moves[i]: the function starts a goroutine with parameter i itself, by argument or capture, and
	// may return before that goroutine is done with it (movesParams). Narrower than Crosses, which
	// also holds for memory that merely shares a region with the parameter, and for a helper that
	// waits: only Moves makes the argument the goroutine's at the call.
	Moves []bool
	// Links are the parameters and results whose memory the function joins, as root.Add(child) or
	// root.First() do (see Link).
	Links []Link
	// Acquires are the parameter mutexes the function returns holding (lockset.go). One whose Free is not
	// negative says instead that the function holds the mutex whenever it calls its argument Free, which
	// is a SyncCall one.
	Acquires []acquire
	// CallForwards are higher-order forwarding rules so callers in other packages can specialize
	// calls to helpers without inspecting their bodies.
	CallForwards []CallForwardRule
	// ChanReleases[i]: parameter i is a channel that this function cleanly releases (sends or
	// closes after all accesses to other parameters, without receiving from or leaking it).
	ChanReleases []bool
	// FutureInit names the struct field path (e.g. "errCh") on receiver 0 that this method
	// initializes with a fresh MakeChan, or "".
	FutureInit string
	// FutureWait names the struct field path (e.g. "errCh") on receiver 0 that this method waits
	// on via channel receive, or "".
	FutureWait string
	// Unknown: gosree could not analyse the function (it has no body, or depends on one that could
	// not be), so Leaks and Writes are all set by assumption, not because it was seen to do either.
	Unknown bool
	// Starts and Waits are the callbacks the function starts on a goroutine, once in a call, that a caller
	// can wait for, and what it waits for (wrapper.go).
	Starts []startEffect
	Waits  []waitEffect
	// Strict says, for each argument, where strictSummary differs from what is above (strictSame and so on).
	Strict []byte
	// Started is what goroutines that the function has started for certain do with its arguments (handover.go).
	Started []startedUse
	// GlobalResult[k]: result k may be memory of a package variable that nothing guards and no
	// //gosree:unsafe accepts, so a write through it in another package is a write to that variable
	// (globals.go).
	GlobalResult []bool
	// OwnFields are the fields of results that were given a new map, slice or pointer although GlobalResult holds for the
	// result: A is the result, a struct, and B the field. What the new memory leads to may be the variable's.
	OwnFields []ParamPair
	// GlobalIfNil are the results that are a parameter itself wherever that is not nil: A is the result, and B the
	// parameter, which the function puts nowhere else. What it leads to may be the variable's.
	GlobalIfNil []ParamPair
	// Stores[i]: a store in the function, or in one it calls, goes to argument i or to memory reached
	// from it step by step (storesTo). Where Writes says the function may write what argument i leads to,
	// this says that it was seen to.
	Stores []bool
	// Proven[i] is what the function is proved not to do with argument i (provenNoWrite and so on, readproof.go).
	// Writes and Leaks say what was seen, and miss some; this has no bit where that may be so. As many bytes
	// again say it of each argument in another way (provenOpaque), and one more behind them is about package variables
	// (writesGlobal).
	Proven []byte
	// Held is where the results hold memory of the arguments (heldPlaces). It is only there with Proven, for a function
	// that has argFills in it.
	Held []HeldPlace
	// Together are the pairs of parameters, functions that Spawns starts among them, that one call runs at the
	// same time (sharedstart.go). A parameter paired with itself may be started, or given to a goroutine, more than
	// once.
	Together []ParamPair
	// Apart says of a function that Together pairs with itself that each goroutine calls it once, and with a number
	// that no other of them has: A is the function, and B is which argument of it that is.
	Apart []ParamPair
	// AtOnce are the pairs of Together of a parameter with itself where nothing in the function is seen that may order
	// the goroutines, such as a lock around the call or a Wait in the loop that starts them.
	AtOnce []ParamPair
	// Varies says of a function that has Held that something else in its results may be another at each call, though it is
	// given the same (mayVary).
	Varies bool
	// Runs[i] is what the function does for certain with parameter i, a function (runsIt and so on, sharedstart.go). It is
	// there only if that is not 0 for all.
	Runs []byte
}

// The bits of FuncFact's second flags byte, which is there only when one is set, or factRuns. What each stands for
// follows in this order.
const (
	factForwards     = 1 << 0 // CallForwards and Started
	factStarts       = 1 << 1
	factWaits        = 1 << 2
	factTogether     = 1 << 3 // Together, Apart and AtOnce
	factStrict       = 1 << 4
	factGlobalResult = 1 << 5
	factStores       = 1 << 6
	factProven       = 1 << 7
)

// The bits of a third flags byte, after all that the second stands for, which is there only when one is set.
const (
	factOwnFields   = 1 << 0
	factHeld        = 1 << 1
	factGlobalIfNil = 1 << 2
	factRuns        = 1 << 3
	factVaries      = 1 << 4
)

// AFact marks FuncFact as an analysis fact.
func (*FuncFact) AFact() {}

func (f *FuncFact) String() string { return "ownership summary" }

func appendBoolBits(buf []byte, xs []bool) []byte {
	buf = binary.AppendUvarint(buf, uint64(len(xs)))
	if len(xs) == 0 {
		return buf
	}
	nBytes := (len(xs) + 7) / 8
	start := len(buf)
	buf = append(buf, make([]byte, nBytes)...)
	for i, v := range xs {
		if v {
			buf[start+i/8] |= 1 << (uint(i) & 7)
		}
	}
	return buf
}

func readBoolBits(data []byte) ([]bool, []byte, error) {
	n, read := binary.Uvarint(data)
	if read <= 0 || n > 1<<20 {
		return nil, nil, errors.New("corrupt FuncFact bool slice length")
	}
	data = data[read:]
	if n == 0 {
		return nil, data, nil
	}
	nBytes := int((n + 7) / 8)
	if len(data) < nBytes {
		return nil, nil, errors.New("truncated FuncFact bool slice")
	}
	out := make([]bool, int(n))
	for i := range out {
		out[i] = (data[i/8] & (1 << (uint(i) & 7))) != 0
	}
	return out, data[nBytes:], nil
}

// GobEncode serialises FuncFact into a compact reflection-free binary payload.
func (f *FuncFact) GobEncode() ([]byte, error) {
	var flags byte
	if f.Fresh {
		flags |= 1 << 0
	}
	if f.Unknown {
		flags |= 1 << 1
	}
	if f.ReleasesGlobal {
		flags |= 1 << 2
	}
	hasV2 := len(f.Reads) > 0 || len(f.ReflectsStruct) > 0 || len(f.Releases) > 0 || len(f.Crosses) > 0 || len(f.SyncCall) > 0
	if hasV2 {
		flags |= 1 << 3
	}
	if len(f.ChanReleases) > 0 {
		flags |= 1 << 4
	}
	if f.FutureInit != "" {
		flags |= 1 << 5
	}
	if f.FutureWait != "" {
		flags |= 1 << 6
	}
	if len(f.Moves) > 0 {
		flags |= 1 << 7
	}
	buf := make([]byte, 0, 20+len(f.Links)*8+len(f.Acquires)*12)
	buf = append(buf, flags)
	buf = appendBoolBits(buf, f.Leaks)
	buf = appendBoolBits(buf, f.Iso)
	buf = appendBoolBits(buf, f.Spawns)
	buf = appendBoolBits(buf, f.FreshResult)
	buf = appendBoolBits(buf, f.Writes)
	buf = binary.AppendUvarint(buf, uint64(len(f.Links)))
	for _, l := range f.Links {
		buf = binary.AppendVarint(buf, int64(l.A))
		buf = binary.AppendVarint(buf, int64(l.DepthA))
		buf = binary.AppendVarint(buf, int64(l.B))
		buf = binary.AppendVarint(buf, int64(l.DepthB))
	}
	buf = binary.AppendUvarint(buf, uint64(len(f.Acquires)))
	for _, a := range f.Acquires {
		buf = binary.AppendVarint(buf, int64(a.Param))
		buf = binary.AppendVarint(buf, int64(a.Free))
		buf = binary.AppendUvarint(buf, uint64(len(a.Steps)))
		buf = append(buf, a.Steps...)
		buf = append(buf, byte(a.Mode))
	}
	if hasV2 {
		buf = appendBoolBits(buf, f.Reads)
		buf = appendBoolBits(buf, f.ReflectsStruct)
		buf = appendBoolBits(buf, f.Releases)
		buf = appendBoolBits(buf, f.Crosses)
		buf = appendBoolBits(buf, f.SyncCall)
	}
	if flags&(1<<4) != 0 {
		buf = appendBoolBits(buf, f.ChanReleases)
	}
	if flags&(1<<5) != 0 {
		buf = binary.AppendUvarint(buf, uint64(len(f.FutureInit)))
		buf = append(buf, f.FutureInit...)
	}
	if flags&(1<<6) != 0 {
		buf = binary.AppendUvarint(buf, uint64(len(f.FutureWait)))
		buf = append(buf, f.FutureWait...)
	}
	if flags&(1<<7) != 0 {
		buf = appendBoolBits(buf, f.Moves)
	}
	more := byte(0)
	if len(f.CallForwards)+len(f.Started) > 0 {
		more |= factForwards
	}
	if len(f.Starts) > 0 {
		more |= factStarts
	}
	if len(f.Waits) > 0 {
		more |= factWaits
	}
	if len(f.Strict) > 0 {
		more |= factStrict
	}
	if len(f.GlobalResult) > 0 {
		more |= factGlobalResult
	}
	if len(f.Stores) > 0 {
		more |= factStores
	}
	if len(f.Proven) > 0 {
		more |= factProven
	}
	if len(f.Together) > 0 {
		more |= factTogether
	}
	if more != 0 || len(f.Runs) > 0 {
		buf = append(buf, more)
	}
	if len(f.CallForwards)+len(f.Started) > 0 {
		buf = appendStarted(appendForwards(buf, f.CallForwards), f.Started)
	}
	if len(f.Starts) > 0 {
		buf = appendStarts(buf, f.Starts)
	}
	if len(f.Waits) > 0 {
		buf = appendWaits(buf, f.Waits)
	}
	if len(f.Together) > 0 {
		buf = appendPairs(appendPairs(appendPairs(buf, f.Together), f.Apart), f.AtOnce)
	}
	if len(f.Strict) > 0 {
		buf = append(binary.AppendUvarint(buf, uint64(len(f.Strict))), f.Strict...)
	}
	if len(f.GlobalResult) > 0 {
		buf = appendBoolBits(buf, f.GlobalResult)
	}
	if len(f.Stores) > 0 {
		buf = appendBoolBits(buf, f.Stores)
	}
	if len(f.Proven) > 0 {
		buf = append(binary.AppendUvarint(buf, uint64(len(f.Proven))), f.Proven...)
	}
	last := byte(0)
	// OwnFields and GlobalIfNil say more about GlobalResult, and Held about Proven, and are nothing without it.
	if len(f.OwnFields) > 0 && len(f.GlobalResult) > 0 {
		last |= factOwnFields
	}
	if len(f.GlobalIfNil) > 0 && len(f.GlobalResult) > 0 {
		last |= factGlobalIfNil
	}
	if len(f.Held) > 0 && len(f.Proven) > 0 {
		last |= factHeld
		if f.Varies {
			last |= factVaries
		}
	}
	if len(f.Runs) > 0 {
		last |= factRuns
	}
	if last != 0 {
		buf = append(buf, last)
	}
	if last&factOwnFields != 0 {
		buf = appendPairs(buf, f.OwnFields)
	}
	if last&factGlobalIfNil != 0 {
		buf = appendPairs(buf, f.GlobalIfNil)
	}
	if last&factHeld != 0 {
		buf = appendHeld(buf, f.Held)
	}
	if last&factRuns != 0 {
		buf = append(binary.AppendUvarint(buf, uint64(len(f.Runs))), f.Runs...)
	}
	return buf, nil
}

// GobDecode deserialises a compact binary FuncFact payload.
func (f *FuncFact) GobDecode(data []byte) error {
	if len(data) < 1 {
		return errors.New("empty FuncFact payload")
	}
	flags := data[0]
	f.Fresh = (flags & (1 << 0)) != 0
	f.Unknown = (flags & (1 << 1)) != 0
	f.ReleasesGlobal = (flags & (1 << 2)) != 0
	hasV2 := (flags & (1 << 3)) != 0
	rest := data[1:]
	var err error
	if f.Leaks, rest, err = readBoolBits(rest); err != nil {
		return err
	}
	if f.Iso, rest, err = readBoolBits(rest); err != nil {
		return err
	}
	if f.Spawns, rest, err = readBoolBits(rest); err != nil {
		return err
	}
	if f.FreshResult, rest, err = readBoolBits(rest); err != nil {
		return err
	}
	if f.Writes, rest, err = readBoolBits(rest); err != nil {
		return err
	}
	// Every link takes at least four bytes and every acquire four, so a count larger than the
	// remaining bytes allow is corrupt, and no allocation is sized from an unchecked count.
	nLinks, r := binary.Uvarint(rest)
	if r <= 0 || nLinks > 1<<20 || nLinks > uint64(len(rest)-r)/4 {
		return errors.New("corrupt FuncFact links length")
	}
	rest = rest[r:]
	if nLinks > 0 {
		f.Links = make([]Link, int(nLinks))
		for i := range f.Links {
			var vals [4]int64
			for k := range 4 {
				v, nr := binary.Varint(rest)
				if nr <= 0 {
					return errors.New("truncated FuncFact link")
				}
				vals[k] = v
				rest = rest[nr:]
			}
			f.Links[i] = Link{A: int(vals[0]), DepthA: int(vals[1]), B: int(vals[2]), DepthB: int(vals[3])}
		}
	} else {
		f.Links = nil
	}
	nAcq, r := binary.Uvarint(rest)
	if r <= 0 || nAcq > 1<<20 || nAcq > uint64(len(rest)-r)/4 {
		return errors.New("corrupt FuncFact acquires length")
	}
	rest = rest[r:]
	if nAcq > 0 {
		f.Acquires = make([]acquire, int(nAcq))
		for i := range f.Acquires {
			param, nr := binary.Varint(rest)
			if nr <= 0 {
				return errors.New("truncated FuncFact acquire param")
			}
			rest = rest[nr:]
			free, nr := binary.Varint(rest)
			if nr <= 0 {
				return errors.New("truncated FuncFact acquire free")
			}
			rest = rest[nr:]
			sLen, nr := binary.Uvarint(rest)
			// The steps and the mode byte after them must both fit in what is left.
			if nr <= 0 || len(rest)-nr < 1 || sLen > uint64(len(rest)-nr-1) {
				return errors.New("truncated FuncFact acquire steps")
			}
			rest = rest[nr:]
			steps := string(rest[:sLen])
			rest = rest[sLen:]
			mode := lockMode(rest[0])
			rest = rest[1:]
			f.Acquires[i] = acquire{Param: int(param), Free: int(free), Steps: steps, Mode: mode}
		}
	} else {
		f.Acquires = nil
	}
	if hasV2 {
		if f.Reads, rest, err = readBoolBits(rest); err != nil {
			return err
		}
		if f.ReflectsStruct, rest, err = readBoolBits(rest); err != nil {
			return err
		}
		if f.Releases, rest, err = readBoolBits(rest); err != nil {
			return err
		}
		if f.Crosses, rest, err = readBoolBits(rest); err != nil {
			return err
		}
		if f.SyncCall, rest, err = readBoolBits(rest); err != nil {
			return err
		}
	} else {
		f.Reads = nil
		f.ReflectsStruct = nil
		f.Releases = nil
		f.Crosses = nil
		f.SyncCall = nil
	}
	if flags&(1<<4) != 0 {
		if f.ChanReleases, rest, err = readBoolBits(rest); err != nil {
			return err
		}
	} else {
		f.ChanReleases = nil
	}
	if flags&(1<<5) != 0 {
		sLen, nr := binary.Uvarint(rest)
		if nr <= 0 || sLen > uint64(len(rest)-nr) {
			return errors.New("truncated FuncFact futureInit")
		}
		rest = rest[nr:]
		f.FutureInit = string(rest[:sLen])
		rest = rest[sLen:]
	} else {
		f.FutureInit = ""
	}
	if flags&(1<<6) != 0 {
		sLen, nr := binary.Uvarint(rest)
		if nr <= 0 || sLen > uint64(len(rest)-nr) {
			return errors.New("truncated FuncFact futureWait")
		}
		rest = rest[nr:]
		f.FutureWait = string(rest[:sLen])
		rest = rest[sLen:]
	} else {
		f.FutureWait = ""
	}
	if flags&(1<<7) != 0 {
		if f.Moves, rest, err = readBoolBits(rest); err != nil {
			return err
		}
	} else {
		f.Moves = nil
	}
	f.CallForwards, f.Started, f.Starts, f.Waits, f.Strict = nil, nil, nil, nil, nil
	f.GlobalResult, f.Stores, f.Proven, f.Together, f.Apart = nil, nil, nil, nil, nil
	f.OwnFields, f.GlobalIfNil = nil, nil
	f.AtOnce, f.Held, f.Runs, f.Varies = nil, nil, nil, false
	if len(rest) == 0 {
		return nil
	}
	more := rest[0]
	rest = rest[1:]
	if more == 0 && len(rest) == 0 || more&^(factForwards|factStarts|factWaits|factStrict|factGlobalResult|factStores|factProven|factTogether) != 0 {
		return errors.New("unknown FuncFact fields")
	}
	if more&factForwards != 0 {
		if f.CallForwards, rest, err = readForwards(rest); err != nil {
			return err
		}
		if f.Started, rest, err = readStarted(rest); err != nil {
			return err
		}
		if len(f.CallForwards)+len(f.Started) == 0 {
			return errors.New("empty FuncFact call forwards")
		}
	}
	if more&factStarts != 0 {
		if f.Starts, rest, err = readStarts(rest); err != nil {
			return err
		}
	}
	if more&factWaits != 0 {
		if f.Waits, rest, err = readWaits(rest); err != nil {
			return err
		}
	}
	if more&factTogether != 0 {
		if f.Together, rest, err = readPairs(rest); err != nil {
			return err
		}
		if len(f.Together) == 0 {
			return errors.New("corrupt FuncFact Together length")
		}
		if f.Apart, rest, err = readPairs(rest); err != nil {
			return err
		}
		if f.AtOnce, rest, err = readPairs(rest); err != nil {
			return err
		}
	}
	if more&factStrict != 0 {
		n, used := binary.Uvarint(rest)
		if used <= 0 || n == 0 || n > uint64(len(rest)-used) {
			return errors.New("corrupt FuncFact Strict length")
		}
		f.Strict = slices.Clone(rest[used : used+int(n)])
		rest = rest[used+int(n):]
		if slices.ContainsFunc(f.Strict, func(b byte) bool { return b > strictLinks }) {
			return errors.New("corrupt FuncFact Strict")
		}
	}
	if more&factGlobalResult != 0 {
		if f.GlobalResult, rest, err = readBoolBits(rest); err != nil {
			return err
		}
		if len(f.GlobalResult) == 0 {
			return errors.New("corrupt FuncFact GlobalResult length")
		}
	}
	if more&factStores != 0 {
		if f.Stores, rest, err = readBoolBits(rest); err != nil {
			return err
		}
		if len(f.Stores) == 0 {
			return errors.New("corrupt FuncFact Stores length")
		}
	}
	if more&factProven != 0 {
		n, used := binary.Uvarint(rest)
		if used <= 0 || n == 0 || n > uint64(len(rest)-used) {
			return errors.New("corrupt FuncFact Proven length")
		}
		f.Proven = slices.Clone(rest[used : used+int(n)])
		rest = rest[used+int(n):]
		if slices.ContainsFunc(f.Proven, func(b byte) bool { return b > provenBits }) {
			return errors.New("corrupt FuncFact Proven")
		}
	}
	if len(rest) != 0 {
		last := rest[0]
		rest = rest[1:]
		if last == 0 || last&^(factOwnFields|factGlobalIfNil|factHeld|factRuns|factVaries) != 0 || last&factVaries != 0 && last&factHeld == 0 ||
			last&(factOwnFields|factGlobalIfNil) != 0 && more&factGlobalResult == 0 || last&factHeld != 0 && more&factProven == 0 {
			return errors.New("unknown FuncFact fields")
		}
		if last&factOwnFields != 0 {
			if f.OwnFields, rest, err = readPairs(rest); err != nil {
				return err
			}
			if len(f.OwnFields) == 0 {
				return errors.New("corrupt FuncFact OwnFields length")
			}
		}
		if last&factGlobalIfNil != 0 {
			if f.GlobalIfNil, rest, err = readPairs(rest); err != nil {
				return err
			}
			if len(f.GlobalIfNil) == 0 {
				return errors.New("corrupt FuncFact GlobalIfNil length")
			}
		}
		if last&factHeld != 0 {
			if f.Held, rest, err = readHeld(rest); err != nil {
				return err
			}
			f.Varies = last&factVaries != 0
		}
		if last&factRuns != 0 {
			n, read := binary.Uvarint(rest)
			if read <= 0 || n == 0 || n > uint64(len(rest)-read) {
				return errors.New("corrupt FuncFact Runs length")
			}
			rest = rest[read:]
			f.Runs, rest = slices.Clone(rest[:n]), rest[n:]
		}
	}
	if len(rest) != 0 {
		return errors.New("bytes left over in FuncFact payload")
	}
	return nil
}

// ImmFact marks a named type whose //gosree:imm annotation passed validation.
type ImmFact struct{ Imm bool }

// AFact marks ImmFact as an analysis fact.
func (*ImmFact) AFact() {}

func (f *ImmFact) String() string { return "imm" }

func (f *ImmFact) GobEncode() ([]byte, error) {
	if f.Imm {
		return []byte{1}, nil
	}
	return []byte{0}, nil
}

func (f *ImmFact) GobDecode(data []byte) error {
	if len(data) != 1 {
		return errors.New("invalid ImmFact payload")
	}
	f.Imm = data[0] != 0
	return nil
}

// GlobalVarFact carries the directives on an exported package variable to the packages that import
// it: //gosree:guarded_by, so that SAFE009 checks their accesses, and //gosree:unsafe(SAFE006), so
// that their writes are accepted as the owner's are.
type GlobalVarFact struct {
	Guarded bool
	Unsafe  bool
	// Reset says of an interface variable that its package assigns it outside initialisation, or never, so that
	// it may hold a value of a type that only an importer knows.
	Reset bool
	// Loose says of a mutex that its package may unlock it in a way that an importer cannot tell from the call: in a
	// method called by an interface, or by another name (mutexUses.hidesUnlock).
	Loose bool
	// GuardName is the package variable of the same package that guards it, or "".
	GuardName string
}

// AFact marks GlobalVarFact as an analysis fact.
func (*GlobalVarFact) AFact() {}

func (f *GlobalVarFact) String() string { return "global var" }

func (f *GlobalVarFact) GobEncode() ([]byte, error) {
	var flags byte
	if f.Guarded {
		flags |= 1 << 0
	}
	if f.Unsafe {
		flags |= 1 << 1
	}
	if f.Reset {
		flags |= 1 << 2
	}
	if f.Loose {
		flags |= 1 << 3
	}
	return appendStringBytes([]byte{flags}, f.GuardName), nil
}

func (f *GlobalVarFact) GobDecode(data []byte) error {
	if len(data) < 2 {
		return errors.New("empty GlobalVarFact payload")
	}
	flags := data[0]
	if flags&^15 != 0 {
		return errors.New("unknown GlobalVarFact flags")
	}
	n, r := binary.Uvarint(data[1:])
	if r <= 0 || n != uint64(len(data)-1-r) {
		return errors.New("corrupt GlobalVarFact guard name length")
	}
	f.Guarded, f.Unsafe, f.Reset, f.Loose = flags&1 != 0, flags&2 != 0, flags&4 != 0, flags&8 != 0
	f.GuardName = string(data[1+r:])
	return nil
}

// FrozenFact marks a function (constructor) or package variable whose //gosree:frozen
// annotation passed verification, or an exported //gosree:ro field. Importing packages use it to
// report writes; it never makes a value shareable.
type FrozenFact struct {
	Frozen bool
	// Alone: nothing else can write or find what the constructor returns, by the proof of readproof.go. Only
	// then may the caller read it while goroutines do (shareFrozenResults).
	Alone bool
}

// AFact marks FrozenFact as an analysis fact.
func (*FrozenFact) AFact() {}

func (f *FrozenFact) String() string { return "frozen" }

func (f *FrozenFact) GobEncode() ([]byte, error) {
	var b byte
	if f.Frozen {
		b |= 1 << 0
	}
	if f.Alone {
		b |= 1 << 1
	}
	return []byte{b}, nil
}

func (f *FrozenFact) GobDecode(data []byte) error {
	if len(data) != 1 || data[0] > 3 {
		return errors.New("invalid FrozenFact payload")
	}
	f.Frozen, f.Alone = data[0]&(1<<0) != 0, data[0]&(1<<1) != 0
	return nil
}

// InterfaceMethodFact summarizes ownership and lock contracts on one interface method.
// Parameter indices are 0-based (excluding the receiver).
type InterfaceMethodFact struct {
	Name   string
	Iso    []bool
	Spawns []bool
	Holds  []string
}

// InterfaceFact summarizes ownership and lock contracts on a named interface's methods,
// from explicit //gosree:iso and //gosree:holds directives on the interface and from
// concrete implementations in the interface's package.
type InterfaceFact struct {
	Methods []InterfaceMethodFact
}

// AFact marks InterfaceFact as an analysis fact.
func (*InterfaceFact) AFact() {}

func (f *InterfaceFact) String() string { return "interface contract" }

func appendStringBytes(buf []byte, s string) []byte {
	buf = binary.AppendUvarint(buf, uint64(len(s)))
	return append(buf, s...)
}

func appendForwards(buf []byte, rules []CallForwardRule) []byte {
	buf = binary.AppendUvarint(buf, uint64(len(rules)))
	for _, r := range rules {
		buf = binary.AppendUvarint(buf, uint64(r.TargetParam))
		buf = appendStringBytes(buf, r.MethodName)
		slot := uint64(r.Slot) << 4
		if r.Sure {
			slot |= 1
		}
		if r.Fails {
			slot |= 2
		}
		if r.Path != "" {
			slot |= 4
		}
		if r.Else {
			slot |= 8
		}
		buf = binary.AppendUvarint(buf, slot)
		buf = binary.AppendUvarint(buf, uint64(r.ArgParam))
		if r.Path != "" {
			buf = appendStringBytes(buf, r.Path)
		}
	}
	return buf
}

// wholeForwards returns the rules that forward an argument itself, not a part of it.
func wholeForwards(rules []CallForwardRule) []CallForwardRule {
	return slices.DeleteFunc(slices.Clone(rules), func(r CallForwardRule) bool { return r.Path != "" })
}

func readForwards(data []byte) ([]CallForwardRule, []byte, error) {
	r := &effectReader{data: data}
	var out []CallForwardRule
	for range r.number(uint64(len(data) / 4)) {
		rule := CallForwardRule{TargetParam: r.number(1 << 20), MethodName: r.text()}
		slot := r.number(1<<24 | 15)
		rule.Slot, rule.Sure, rule.Fails, rule.Else = slot>>4, slot&1 != 0, slot&2 != 0, slot&8 != 0
		rule.ArgParam = r.number(1 << 20)
		if slot&4 != 0 {
			rule.Path = r.text()
			r.bad = r.bad || rule.Path == ""
		}
		out = append(out, rule)
	}
	if r.bad {
		return nil, nil, errors.New("corrupt FuncFact call forwards")
	}
	return out, r.data, nil
}

func appendPairs(buf []byte, pairs []ParamPair) []byte {
	buf = binary.AppendUvarint(buf, uint64(len(pairs)))
	for _, p := range pairs {
		buf = binary.AppendUvarint(buf, uint64(p.A))
		buf = binary.AppendUvarint(buf, uint64(p.B))
	}
	return buf
}

func readPairs(data []byte) ([]ParamPair, []byte, error) {
	r := &effectReader{data: data}
	var out []ParamPair
	for range r.number(uint64(len(data) / 2)) {
		out = append(out, ParamPair{A: r.number(1 << 20), B: r.number(1 << 20)})
	}
	if r.bad {
		return nil, nil, errors.New("corrupt FuncFact pairs")
	}
	return out, r.data, nil
}

func appendHeld(buf []byte, held []HeldPlace) []byte {
	buf = binary.AppendUvarint(buf, uint64(len(held)))
	for _, h := range held {
		buf = binary.AppendUvarint(buf, uint64(h.Result))
		buf = binary.AppendUvarint(buf, h.From)
		buf = appendStringBytes(buf, h.Path)
	}
	return buf
}

func readHeld(data []byte) ([]HeldPlace, []byte, error) {
	bad := errors.New("corrupt FuncFact Held")
	n, used := binary.Uvarint(data)
	if used <= 0 || n == 0 || n > uint64(len(data)-used)/3 {
		return nil, nil, bad
	}
	data = data[used:]
	out := make([]HeldPlace, n)
	for i := range out {
		result, used := binary.Uvarint(data)
		if used <= 0 || result > 1<<20 {
			return nil, nil, bad
		}
		data = data[used:]
		from, used := binary.Uvarint(data)
		if used <= 0 {
			return nil, nil, bad
		}
		path, rest, err := readStringBytes(data[used:])
		if err != nil {
			return nil, nil, err
		}
		out[i], data = HeldPlace{int(result), path, from}, rest
	}
	return out, data, nil
}

func readStringBytes(data []byte) (string, []byte, error) {
	n, r := binary.Uvarint(data)
	if r <= 0 || n > 1<<20 || n > uint64(len(data)-r) {
		return "", nil, errors.New("corrupt string length")
	}
	data = data[r:]
	return string(data[:n]), data[n:], nil
}

func (f *InterfaceFact) GobEncode() ([]byte, error) {
	buf := make([]byte, 0, 32)
	buf = binary.AppendUvarint(buf, uint64(len(f.Methods)))
	for _, m := range f.Methods {
		buf = appendStringBytes(buf, m.Name)
		buf = appendBoolBits(buf, m.Iso)
		buf = appendBoolBits(buf, m.Spawns)
		buf = binary.AppendUvarint(buf, uint64(len(m.Holds)))
		for _, h := range m.Holds {
			buf = appendStringBytes(buf, h)
		}
	}
	return buf, nil
}

func (f *InterfaceFact) GobDecode(data []byte) error {
	nMethods, r := binary.Uvarint(data)
	if r <= 0 || nMethods > 1<<20 || nMethods > uint64(len(data)-r)/4 {
		return errors.New("corrupt InterfaceFact methods length")
	}
	rest := data[r:]
	if nMethods == 0 {
		f.Methods = nil
		return nil
	}
	f.Methods = make([]InterfaceMethodFact, int(nMethods))
	var err error
	for i := range f.Methods {
		var m InterfaceMethodFact
		if m.Name, rest, err = readStringBytes(rest); err != nil {
			return err
		}
		if m.Iso, rest, err = readBoolBits(rest); err != nil {
			return err
		}
		if m.Spawns, rest, err = readBoolBits(rest); err != nil {
			return err
		}
		nHolds, nr := binary.Uvarint(rest)
		if nr <= 0 || nHolds > 1<<20 || nHolds > uint64(len(rest)-nr) {
			return errors.New("corrupt InterfaceFact holds length")
		}
		rest = rest[nr:]
		if nHolds > 0 {
			m.Holds = make([]string, int(nHolds))
			for j := range m.Holds {
				if m.Holds[j], rest, err = readStringBytes(rest); err != nil {
					return err
				}
			}
		}
		f.Methods[i] = m
	}
	return nil
}

// GlobalFact summarizes an init-only package-level function variable whose address is not
// taken and which has no post-init writes in its declaring package.
type GlobalFact struct {
	InitOnly     bool
	Summary      FuncFact
	SpawnerNames []string
}

// AFact marks GlobalFact as an analysis fact.
func (*GlobalFact) AFact() {}

func (f *GlobalFact) String() string { return "init-only global func" }

func (f *GlobalFact) GobEncode() ([]byte, error) {
	sumBytes, err := f.Summary.GobEncode()
	if err != nil {
		return nil, err
	}
	buf := make([]byte, 0, 16+len(sumBytes))
	if f.InitOnly {
		buf = append(buf, 1)
	} else {
		buf = append(buf, 0)
	}
	buf = binary.AppendUvarint(buf, uint64(len(sumBytes)))
	buf = append(buf, sumBytes...)
	buf = binary.AppendUvarint(buf, uint64(len(f.SpawnerNames)))
	for _, s := range f.SpawnerNames {
		buf = appendStringBytes(buf, s)
	}
	return buf, nil
}

func (f *GlobalFact) GobDecode(data []byte) error {
	if len(data) < 1 {
		return errors.New("empty GlobalFact payload")
	}
	f.InitOnly = data[0] != 0
	rest := data[1:]
	sLen, r := binary.Uvarint(rest)
	if r <= 0 || sLen > 1<<20 || sLen > uint64(len(rest)-r) {
		return errors.New("corrupt GlobalFact summary length")
	}
	rest = rest[r:]
	if err := f.Summary.GobDecode(rest[:sLen]); err != nil {
		return err
	}
	rest = rest[sLen:]
	nSp, r := binary.Uvarint(rest)
	if r <= 0 || nSp > 1<<20 || nSp > uint64(len(rest)-r) {
		return errors.New("corrupt GlobalFact spawner length")
	}
	rest = rest[r:]
	if nSp > 0 {
		f.SpawnerNames = make([]string, int(nSp))
		var err error
		for i := range f.SpawnerNames {
			if f.SpawnerNames[i], rest, err = readStringBytes(rest); err != nil {
				return err
			}
		}
	} else {
		f.SpawnerNames = nil
	}
	return nil
}

type summary struct {
	leakParam []bool
	// leakBesides[i]: the function does something with argument i that leaks it and that its
	// contract at a call does not account for (event.byContract). Only a function of this package
	// has it: no other function has a contract worked out from its body.
	leakBesides   []bool
	transferParam []transferKind
	syncCallParam []bool
	leakFree      []bool
	// transferFree[j]: the closure moves memory of free variable j, and is not seen to get it back (handsBack).
	transferFree []bool
	// writeParam[i] / writeFree[j]: the function may write memory reachable from parameter i or free
	// variable j.
	writeParam []bool
	writeFree  []bool
	// severalParam[i]: the function may give memory of argument i to more than one goroutine. What a call does with a
	// function it is given is asked of runsTogether, which sees more; this is for while the summaries are worked out.
	severalParam []bool
	// writeHeld[j] / readHeld[j]: free variable j is a pointer to a variable of the function around the closure, and
	// the closure may write or read the memory that variable points to, not only the variable itself.
	writeHeld []bool
	readHeld  []bool
	// strict is FuncFact.Strict, for a function of another package.
	strict         []byte
	readParam      []bool
	readFree       []bool
	reflectParam   []bool
	reflectFree    []bool
	releaseParam   []bool
	releaseFree    []bool
	releasesGlobal bool
	fresh          bool
	freshResult    []bool
	// links are the parameters and results the function joins (FuncFact.Links).
	links []Link
	// leftOut are those that it joins by calls of interface methods, all of which are known. They are not in links
	// (graph.leaveOut).
	leftOut      []Link
	acquires     []acquire
	callForwards []CallForwardRule
	// chanReleaseParam[i]: parameter i is cleanly released by this function (FuncFact.ChanReleases).
	chanReleaseParam  []bool
	chanMayCloseParam []bool
	futureInit        string
	futureWait        string
	// pessimistic marks a summary for a function gosree could not analyse.
	pessimistic bool
}

func (s *summary) leaks(i int) bool {
	if s.pessimistic || i >= len(s.leakParam) {
		return true
	}
	return s.leakParam[i]
}

// leaksBesidesContract reports whether the function leaks argument i by something other than
// what its contract at a call accounts for: the publish, and the forwards a caller resolves. A
// summary that was not worked out from a body of this package answers no, also the pessimistic
// one: such a callee has a contract only from the table, and the table speaks for all it does.
func (s *summary) leaksBesidesContract(i int) bool {
	return i < len(s.leakBesides) && s.leakBesides[i]
}

// transferKind is what the function does with parameter i. It holds for a function that could not be
// analysed too: //gosree:iso on a function with no body is still a promise its callers rely on.
func (s *summary) transferKind(i int) transferKind {
	if i < 0 || i >= len(s.transferParam) {
		return transferNone
	}
	return s.transferParam[i]
}

func (s *summary) hasAnyTransfer() bool {
	for _, tk := range s.transferParam {
		if tk.emitsTransfer() {
			return true
		}
	}
	return false
}

func (s *summary) hasAnySpawn() bool {
	return slices.Contains(s.transferParam, transferSpawn)
}

func (s *summary) isIso(i int) bool { return s.transferKind(i) == transferIso }

func (s *summary) spawns(i int) bool { return s.transferKind(i) == transferSpawn }

func (s *summary) moves(i int) bool { return s.transferKind(i) == transferMove }

func (s *summary) handsToSeveral(i int) bool {
	return s.pessimistic || i < len(s.severalParam) && s.severalParam[i]
}

func (s *summary) syncCalls(i int) bool {
	if s.pessimistic || i >= len(s.syncCallParam) {
		return false
	}
	return s.syncCallParam[i]
}

func (s *summary) chanReleases(i int) bool {
	return !s.pessimistic && i >= 0 && i < len(s.chanReleaseParam) && s.chanReleaseParam[i]
}

func (s *summary) chanMayClose(i int) bool {
	return i >= 0 && i < len(s.chanMayCloseParam) && s.chanMayCloseParam[i]
}

func (s *summary) crosses(i int) bool { return s.transferKind(i) != transferNone }

func (s *summary) freeLeaks(j int) bool {
	if s.pessimistic || j >= len(s.leakFree) {
		return true
	}
	return s.leakFree[j]
}

// transfersFree reports whether a call of the closure is a move of what captured variable j holds. It says less
// than freeLeaks, and only adds to it: the closure is still checked as one that does not own what it captured.
func (s *summary) transfersFree(j int) bool {
	return !s.pessimistic && j < len(s.transferFree) && s.transferFree[j]
}

// writes reports whether calling the function may write memory reachable from argument i.
func (s *summary) writes(i int) bool {
	if s.pessimistic || i >= len(s.writeParam) {
		return true
	}
	return s.writeParam[i]
}

func (s *summary) writesFree(j int) bool {
	if s.pessimistic || j >= len(s.writeFree) {
		return true
	}
	return s.writeFree[j]
}

// reads reports whether calling the function may read memory reachable from argument i.
func (s *summary) reads(i int) bool {
	if s.pessimistic || i >= len(s.readParam) {
		return true
	}
	return s.readParam[i]
}

func (s *summary) readsFree(j int) bool {
	if s.pessimistic || j >= len(s.readFree) {
		return true
	}
	return s.readFree[j]
}

// reflectsStruct reports whether calling the function may inspect struct fields of argument i via reflection.
func (s *summary) reflectsStruct(i int) bool {
	return !s.pessimistic && i < len(s.reflectParam) && s.reflectParam[i]
}

func (s *summary) reflectsStructFree(j int) bool {
	return !s.pessimistic && j < len(s.reflectFree) && s.reflectFree[j]
}

// releases reports whether calling the function may unlock a mutex reachable from argument i.
func (s *summary) releases(i int) bool {
	if s.pessimistic {
		return true
	}
	return i < len(s.releaseParam) && s.releaseParam[i]
}

func (s *summary) releasesFree(j int) bool {
	if s.pessimistic {
		return true
	}
	return j < len(s.releaseFree) && s.releaseFree[j]
}

func (s *summary) isFreshResult(k int) bool {
	if s.pessimistic {
		return false
	}
	if k >= 0 && k < len(s.freshResult) {
		return s.freshResult[k]
	}
	return s.fresh
}

// unavailable is the note diagnostics add when a callee's behaviour is assumed rather than known, so
// a reader can tell a callee gosree could not analyse from one it saw retain or write.
func (s *summary) unavailable() string {
	if s.pessimistic {
		return " (summary unavailable)"
	}
	return ""
}

var pessimistic = &summary{pessimistic: true}

func optimistic(fn *ssa.Function, st *state) *summary {
	nRes := 0
	if fn.Signature != nil && fn.Signature.Results() != nil {
		nRes = fn.Signature.Results().Len()
	}
	fr := make([]bool, nRes)
	for k := range fr {
		fr[k] = true
	}
	s := &summary{
		leakParam:     make([]bool, len(fn.Params)),
		leakBesides:   make([]bool, len(fn.Params)),
		transferParam: make([]transferKind, len(fn.Params)),
		syncCallParam: make([]bool, len(fn.Params)),
		leakFree:      make([]bool, len(fn.FreeVars)),
		transferFree:  make([]bool, len(fn.FreeVars)),

		severalParam: make([]bool, len(fn.Params)),
		writeParam:   make([]bool, len(fn.Params)),
		writeFree:    make([]bool, len(fn.FreeVars)),
		writeHeld:    make([]bool, len(fn.FreeVars)),
		readHeld:     make([]bool, len(fn.FreeVars)),
		readParam:    make([]bool, len(fn.Params)),
		readFree:     make([]bool, len(fn.FreeVars)),
		reflectParam: make([]bool, len(fn.Params)),
		reflectFree:  make([]bool, len(fn.FreeVars)),
		releaseParam: make([]bool, len(fn.Params)),
		releaseFree:  make([]bool, len(fn.FreeVars)),
		fresh:        true,
		freshResult:  fr,
	}
	for i, p := range fn.Params {
		if st.isIsoParam(p) {
			s.transferParam[i] = transferIso
		} else if _, isSig := p.Type().Underlying().(*types.Signature); isSig {
			s.syncCallParam[i] = true
		}
	}
	return s
}

// summary returns what gosree knows about calling fn.
func (st *state) summary(fn *ssa.Function) *summary {
	if o := fn.Origin(); o != nil {
		fn = o
	}
	if s := st.summaryRead(fn); s != nil {
		return s
	}
	obj, ok := fn.Object().(*types.Func)
	if ok && (isBoundMethodWrapper(fn) || isMethodThunk(fn)) && obj.Signature().Recv() != nil && !types.IsInterface(obj.Signature().Recv().Type()) {
		origObj := obj.Origin()
		nParams := len(fn.Params)
		nFree := len(fn.FreeVars)
		if c, has := capContracts[origObj.FullName()]; has && c.freshResult {
			leaks := make([]bool, nParams)
			writes := make([]bool, nParams)
			for i := range leaks {
				leaks[i] = true
				writes[i] = true
			}
			freeLeaks := make([]bool, nFree)
			freeWrites := make([]bool, nFree)
			for j := range freeLeaks {
				freeLeaks[j] = true
				freeWrites[j] = true
			}
			return &summary{leakParam: leaks, writeParam: writes, leakFree: freeLeaks, writeFree: freeWrites, fresh: true}
		}
		if origObj.Pkg() != nil && origObj.Pkg().Path() == atomicPkg {
			scalar := isScalarAtomic(origObj)
			leaks := make([]bool, nParams)
			freeLeaks := make([]bool, nFree)
			if !scalar {
				for i := range leaks {
					leaks[i] = true
				}
				for j := range freeLeaks {
					freeLeaks[j] = true
				}
			}
			return &summary{leakParam: leaks, writeParam: make([]bool, nParams), leakFree: freeLeaks, writeFree: make([]bool, nFree)}
		}
	}
	if m := methodBehind(fn); m != nil {
		return wrapperSummary(fn, m, st.summary(m))
	}
	// Functions of other packages are built from type information; other synthetic functions
	// have their own parameter layout and get no summary.
	if !ok || (fn.Synthetic != "" && !strings.HasPrefix(fn.Synthetic, "from type information")) {
		return pessimistic
	}
	obj = obj.Origin()
	if obj.Pkg() == st.pass.Pkg {
		return pessimistic
	}
	if o, ok := kinds.FuncOverrideFor(obj.FullName()); ok {
		// An assumption replaces the computed summary (internal/kinds/funcs.go).
		reads := make([]bool, len(o.Leaks))
		for i := range reads {
			reads[i] = true
		}
		var reflects []bool
		if obj.FullName() == "encoding/json.Marshal" {
			reflects = []bool{true}
		}
		return &summary{leakParam: o.Leaks, writeParam: o.Writes, readParam: reads, reflectParam: reflects, fresh: o.Fresh}
	}
	var f FuncFact
	if !st.pass.ImportObjectFact(obj, &f) || f.Unknown {
		if obj.FullName() == "reflect.ValueOf" {
			return &summary{
				leakParam:    []bool{true},
				writeParam:   []bool{false},
				readParam:    []bool{true},
				reflectParam: []bool{true},
			}
		}
		if c, ok := capContracts[obj.FullName()]; ok && c.freshResult {
			leaks := make([]bool, kinds.Params(obj))
			writes := make([]bool, len(leaks))
			reads := make([]bool, len(leaks))
			for i := range leaks {
				leaks[i] = true
				writes[i] = true
				reads[i] = true
			}
			return &summary{leakParam: leaks, writeParam: writes, readParam: reads, fresh: true}
		}
		if obj.Pkg().Path() == atomicPkg {
			return atomicSummary(obj)
		}
		return pessimistic
	}
	s := &summary{
		leakParam:        f.Leaks,
		transferParam:    transferKindsFromFact(f),
		syncCallParam:    f.SyncCall,
		writeParam:       f.Writes,
		strict:           f.Strict,
		readParam:        f.Reads,
		reflectParam:     f.ReflectsStruct,
		releaseParam:     f.Releases,
		releasesGlobal:   f.ReleasesGlobal,
		fresh:            f.Fresh,
		freshResult:      f.FreshResult,
		links:            f.Links,
		acquires:         f.Acquires,
		callForwards:     wholeForwards(f.CallForwards),
		chanReleaseParam: f.ChanReleases,
		futureInit:       f.FutureInit,
		futureWait:       f.FutureWait,
	}
	for _, p := range f.Together {
		if p.A == p.B && p.A < len(f.Leaks) {
			if s.severalParam == nil {
				s.severalParam = make([]bool, len(f.Leaks))
			}
			s.severalParam[p.A] = true
		}
	}
	if len(f.ChanReleases) > 0 {
		// Cross-package facts do not distinguish send vs close; assume a released channel may close
		// so sequential turn-taking stays conservative across package boundaries.
		s.chanMayCloseParam = slices.Clone(f.ChanReleases)
	}
	if obj.FullName() == "reflect.ValueOf" {
		// The slices of a fact are shared with the other packages analysed at the same time.
		s.reflectParam, s.readParam = slices.Clone(s.reflectParam), slices.Clone(s.readParam)
		if len(s.reflectParam) == 0 {
			s.reflectParam = []bool{true}
		} else {
			s.reflectParam[0] = true
		}
		if len(s.readParam) == 0 {
			s.readParam = []bool{true}
		} else {
			s.readParam[0] = true
		}
	}
	if obj.FullName() == "(*sync.Cond).Wait" {
		s.releaseParam = make([]bool, len(f.Releases))
	}
	if c, ok := capContracts[obj.FullName()]; ok && c.freshResult {
		s.fresh = true
		freshResult := make([]bool, len(f.FreshResult))
		for i := range freshResult {
			freshResult[i] = true
		}
		s.freshResult = freshResult
	}
	if obj.Pkg().Path() == atomicPkg {
		s.writeParam = make([]bool, len(f.Writes))
		if isScalarAtomic(obj) {
			s.leakParam = make([]bool, len(f.Leaks))
		}
	}
	return s
}

// wrapperSummary is the summary of a method value's wrapper or a method expression's thunk w, from
// the summary ms of its method: the same facts, with the parameters lined up. A thunk has the
// method's parameters. A wrapper has them without the receiver, which is its one free variable.
//
// A link that involves the receiver is kept only for a thunk whose first parameter is the
// method's receiver as it stands. A wrapper has no position for its receiver, and a wrapper or
// thunk of a promoted method, or of a value method reached through a pointer, gets to the
// method's receiver from its own by a field or a load, so the depths would not be the method's.
// What such a link joined is then taken the safe way: a parameter joined to the receiver leaks, a
// result joined to it is not fresh, and the receiver itself is retained.
func wrapperSummary(w, method *ssa.Function, ms *summary) *summary {
	if ms.pessimistic {
		return pessimistic
	}
	shift := 0
	if isBoundMethodWrapper(w) {
		shift = 1
	}
	n := len(w.Params)
	s := &summary{
		leakParam:      make([]bool, n),
		leakBesides:    make([]bool, n),
		transferParam:  make([]transferKind, n),
		syncCallParam:  make([]bool, n),
		severalParam:   make([]bool, n),
		writeParam:     make([]bool, n),
		readParam:      make([]bool, n),
		reflectParam:   make([]bool, n),
		releaseParam:   make([]bool, n),
		leakFree:       make([]bool, len(w.FreeVars)),
		writeFree:      make([]bool, len(w.FreeVars)),
		readFree:       make([]bool, len(w.FreeVars)),
		reflectFree:    make([]bool, len(w.FreeVars)),
		releaseFree:    make([]bool, len(w.FreeVars)),
		releasesGlobal: ms.releasesGlobal,
		fresh:          ms.fresh,
		freshResult:    slices.Clone(ms.freshResult),
	}
	for i := range n {
		s.leakParam[i] = ms.leaks(i + shift)
		s.leakBesides[i] = ms.leaksBesidesContract(i + shift)
		s.transferParam[i] = ms.transferKind(i + shift)
		s.syncCallParam[i] = ms.syncCalls(i + shift)
		s.severalParam[i] = ms.handsToSeveral(i + shift)
		s.writeParam[i] = ms.writes(i + shift)
		s.readParam[i] = ms.reads(i + shift)
		s.reflectParam[i] = ms.reflectsStruct(i + shift)
		s.releaseParam[i] = ms.releases(i + shift)
		if ms.chanReleases(i + shift) {
			if s.chanReleaseParam == nil {
				s.chanReleaseParam = make([]bool, n)
				s.chanMayCloseParam = make([]bool, n)
			}
			s.chanReleaseParam[i] = true
			s.chanMayCloseParam[i] = ms.chanMayClose(i + shift)
		}
	}
	for _, cf := range ms.callForwards {
		tp := cf.TargetParam - shift
		ap := cf.ArgParam - shift
		if tp >= 0 && tp < n && ap >= 0 && ap < n {
			s.callForwards = append(s.callForwards, CallForwardRule{
				TargetParam: tp,
				MethodName:  cf.MethodName,
				Slot:        cf.Slot,
				ArgParam:    ap,
			})
		}
	}
	keepReceiver := func() {
		switch {
		case shift == 1 && len(s.leakFree) > 0:
			s.leakFree[0] = true
		case shift == 0 && n > 0:
			s.leakParam[0] = true
		}
	}
	if shift == 1 && len(s.leakFree) > 0 {
		// A receiver the method owns or starts a goroutine with is handed over when the value is
		// called; a captured variable has no such fact, so it is retained.
		s.leakFree[0] = ms.leaks(0) || ms.transferKind(0) != transferNone
		s.writeFree[0] = ms.writes(0)
		s.readFree[0] = ms.reads(0)
		s.reflectFree[0] = ms.reflectsStruct(0)
		s.releaseFree[0] = ms.releases(0)
	}
	sameReceiver := shift == 0 && n > 0 && len(method.Params) > 0 && types.Identical(w.Params[0].Type(), method.Params[0].Type())
	var links []Link
	for _, l := range ms.links {
		if l.A != 0 || sameReceiver {
			links = append(links, newLink(l.A-shift, l.DepthA, l.B-shift, l.DepthB))
			continue
		}
		// l.A is the receiver, and A is the smaller position: l.B is another parameter or a result.
		keepReceiver()
		if other := l.B - shift; other < n {
			if other >= 0 {
				s.leakParam[other] = true
				s.syncCallParam[other] = false
			}
		} else {
			s.fresh = false
			if k := other - n; k < len(s.freshResult) {
				s.freshResult[k] = false
			}
		}
	}
	s.links = mergeLinks(nil, links)
	for _, l := range ms.leftOut {
		if l.A >= shift {
			s.leftOut = append(s.leftOut, Link{l.A - shift, l.DepthA, l.B - shift, l.DepthB})
		}
	}
	if shift == 0 && len(w.Params) > 0 && (ms.futureInit != "" || ms.futureWait != "") {
		if prefix, ok := promotedRecvPrefix(w, method); ok {
			if ms.futureInit != "" {
				s.futureInit = joinFieldPath(prefix, ms.futureInit)
			}
			if ms.futureWait != "" {
				parts := strings.Split(ms.futureWait, ",")
				for i, p := range parts {
					parts[i] = joinFieldPath(prefix, p)
				}
				s.futureWait = strings.Join(parts, ",")
			}
		}
	}
	return s
}

// promotedRecvPrefix returns the struct field path from w.Params[0] to the receiver passed to
// method inside a synthesised promoted-method wrapper w.
func promotedRecvPrefix(w, method *ssa.Function) (string, bool) {
	if len(w.Params) == 0 {
		return "", false
	}
	for _, b := range w.Blocks {
		for _, ins := range b.Instrs {
			c, ok := ins.(*ssa.Call)
			if !ok || c.Call.IsInvoke() || len(c.Call.Args) == 0 {
				continue
			}
			callee := c.Call.StaticCallee()
			if callee == nil {
				continue
			}
			if o := callee.Origin(); o != nil {
				callee = o
			}
			if callee == method {
				return fieldPathFrom(c.Call.Args[0], w.Params[0])
			}
		}
	}
	return "", false
}

// summaryRead returns the summary worked out for a function of this package, or nil, and records
// who read it. While the summaries are worked out a function's summary depends on every summary
// its graph read, and that is not only those of the functions its body names: a call of a
// variable is answered by the functions the variable may hold, which may be named in another
// function or in a package variable's initialiser. Whoever read a summary is worked out again
// when it changes.
func (st *state) summaryRead(fn *ssa.Function) *summary {
	s, ok := st.sums[fn]
	if !ok {
		return nil
	}
	if st.sumFor != nil {
		if idx, hasIdx := st.sumFnIdx[st.sumFor]; hasIdx {
			if st.sumReaders == nil {
				st.sumReaders = map[*ssa.Function]*readerList{}
			}
			rl := st.sumReaders[fn]
			if rl == nil {
				rl = &readerList{seen: map[*ssa.Function]bool{}, sorted: true}
				st.sumReaders[fn] = rl
			}
			if !rl.seen[st.sumFor] {
				rl.seen[st.sumFor] = true
				if len(rl.entries) > 0 && rl.entries[len(rl.entries)-1].idx > idx {
					rl.sorted = false
				}
				rl.entries = append(rl.entries, readerEntry{idx: idx, fn: st.sumFor})
			}
		}
	}
	return s
}

// isAtomicScalarBasic reports whether t is a non-pointer scalar basic type used by sync/atomic
// scalar operations (never unsafe.Pointer).
func isAtomicScalarBasic(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	if !ok {
		return false
	}
	switch b.Kind() {
	case types.Bool, types.Int32, types.Int64, types.Uint32, types.Uint64, types.Uintptr:
		return true
	default:
		return false
	}
}

// isScalarAtomic reports whether obj is a scalar sync/atomic function or method (Load*, Add*,
// And*, Or*, Store*, Swap*, CompareAndSwap* on non-pointer scalar types). Pointer operations
// (LoadPointer, StorePointer, SwapPointer, CompareAndSwapPointer, atomic.Pointer, atomic.Value)
// return false so their summaries remain conservative.
func isScalarAtomic(obj *types.Func) bool {
	if obj == nil || obj.Pkg() == nil || obj.Pkg().Path() != atomicPkg {
		return false
	}
	name := obj.Name()
	if strings.HasSuffix(name, "Pointer") {
		return false
	}
	matchedOp := false
	for _, prefix := range []string{"Load", "Add", "And", "Or", "Store", "Swap", "CompareAndSwap"} {
		if strings.HasPrefix(name, prefix) {
			matchedOp = true
			break
		}
	}
	if !matchedOp {
		return false
	}
	sig := obj.Signature()
	if sig == nil {
		return false
	}
	if recv := sig.Recv(); recv != nil {
		rt := recv.Type()
		if p, ok := rt.Underlying().(*types.Pointer); ok {
			rt = p.Elem()
		}
		named, ok := types.Unalias(rt).(*types.Named)
		if !ok || named.Obj() == nil || named.Obj().Pkg() == nil || named.Obj().Pkg().Path() != atomicPkg {
			return false
		}
		switch named.Obj().Name() {
		case "Bool", "Int32", "Int64", "Uint32", "Uint64", "Uintptr":
		default:
			return false
		}
		for p := range sig.Params().Variables() {
			if !isAtomicScalarBasic(p.Type()) {
				return false
			}
		}
	} else {
		if sig.Params().Len() == 0 {
			return false
		}
		p0, ok := sig.Params().At(0).Type().Underlying().(*types.Pointer)
		if !ok || !isAtomicScalarBasic(p0.Elem()) {
			return false
		}
		for i := 1; i < sig.Params().Len(); i++ {
			if !isAtomicScalarBasic(sig.Params().At(i).Type()) {
				return false
			}
		}
	}
	for r := range sig.Results().Variables() {
		if !isAtomicScalarBasic(r.Type()) {
			return false
		}
	}
	return true
}

// atomicSummary is the summary of a sync/atomic function with no summary (a function without a Go
// body has none; see tables.go): scalar operations do not retain any pointer passed to them, while
// pointer operations (LoadPointer, StorePointer, SwapPointer, CompareAndSwapPointer) remain
// conservative. Atomic operations write nothing a race check counts.
func atomicSummary(obj *types.Func) *summary {
	n := kinds.Params(obj)
	leaks := make([]bool, n)
	reads := make([]bool, n)
	scalar := isScalarAtomic(obj)
	for i := range n {
		leaks[i] = !scalar
		reads[i] = true
	}
	return &summary{leakParam: leaks, writeParam: make([]bool, n), readParam: reads}
}

func (st *state) isIsoParam(p *ssa.Parameter) bool {
	v, ok := p.Object().(*types.Var)
	return ok && st.ix.IsIso(v)
}

// summarise computes a function's summary from its graph.
//
// A parameter whose region holds another parameter's foreign event is linked to it, not leaked: the
// function joined their memory (root.Add(child) stores child into root). A result whose region holds
// a parameter's foreign event is linked to that parameter (root.First() returns memory of root). A
// link records the depth at which the two values' pointee chains meet in the callee's graph, so the
// caller joins the same memory and no more (graph.link): a copy `cp := *c; return &cp` shares *c's
// pointees, not c itself. Two owned arguments then stay owned, as one region, and a foreign one makes
// the other foreign. Anything else in a parameter's region is a leak, and anything else in a result's
// region makes it not fresh.
//
// A write is a write event on the forward pointee chain (fwdHas), not the region: storing a pointer
// to a parameter somewhere does not write it.
func summarise(fn *ssa.Function, g *graph, st *state) *summary {
	s := optimistic(fn, st)
	np := len(fn.Params)
	var links []Link
	// linkTo records that the value at pos (with class n) holds memory of a parameter, and reports
	// whether that is explained: a parameter's own memory, or a link at the depth where the two meet.
	// Chains that do not meet cannot be linked exactly, so that stays a leak (or a result that is not
	// fresh), never a dropped fact.
	linkTo := func(pos int, n *node, param int) bool {
		if pos == param {
			return true
		}
		pn := g.val(fn.Params[param])
		if pn == nil {
			return false
		}
		d, e, ok := g.meetDepth(n, pn)
		if ok {
			links = append(links, newLink(pos, d, param, e))
		}
		return ok
	}
	isWrite := func(e event) bool { return e.kind == evWrite }
	isRead := func(e event) bool { return e.kind == evRead }
	isReflect := func(e event) bool { return e.kind == evReflectStruct }
	isRelease := func(e event) bool { return e.kind == evRelease }
	isNonLeakEvent := func(k eventKind) bool {
		return k == evWrite || k == evRead || k == evReflectStruct || k == evRelease
	}
	s.releasesGlobal = g.releasesGlobal
	moves := make([]bool, len(fn.Params))
	st.movesParams(fn, g, moves)
	for i, p := range fn.Params {
		s.releaseParam[i] = i < len(g.releaseParams) && g.releaseParams[i]
		if n := g.val(p); n != nil {
			leak := func(e event) bool {
				switch {
				case isNonLeakEvent(e.kind):
					return false
				case e.kind == evForeign && e.param >= 0:
					return !linkTo(i, n, e.param)
				case e.kind == evReturn:
					// Returned memory of the parameter links it to the result (the result's region
					// holds the parameter's foreign event). An owned parameter has no foreign event to
					// link by, so returning it stays a leak.
					return s.isIso(i)
				}
				return true
			}
			// What a publishing call hands back (a container returns what it holds) joins the
			// memory of what was published. That is the publish too, not something else done
			// with the parameter.
			//
			// Nor is what a forward does with another of its arguments: the call that hands this
			// parameter to a function this function was given hands the others to it too, each
			// accounted to its own parameter and decided at each call of this function. Where the
			// called function joins them (a key and the value stored under it), the other
			// argument's event is in this parameter's region.
			publishedAt := map[ssa.Instruction]bool{}
			forwardedAt := map[ssa.Instruction]bool{}
			hasCrosses := false
			hasTransfer := false
			for c := range g.region(n) {
				for _, e := range c.Data {
					if e.kind == evTransfer {
						if !e.accountedTo(i) && !isCapContractTransferWhat(e.desc) {
							hasCrosses = true
						}
						hasTransfer = true
					}
					if e.accountedTo(i) && e.instr != nil {
						switch e.kind {
						case evTransfer:
							publishedAt[e.instr] = true
						case evEscape:
							forwardedAt[e.instr] = true
						}
					}
				}
			}
			// One scan: leak records links as it goes, so it must see each event once.
			s.leakParam[i] = regionScan(g, n, func(e event) bool {
				if !leak(e) {
					return false
				}
				if !e.accountedTo(i) && !(e.kind == evForeign && publishedAt[e.instr]) && !(e.kind == evEscape && e.byContract != 0 && forwardedAt[e.instr]) {
					s.leakBesides[i] = true
				}
				return true
			})
			s.writeParam[i] = fwdHas(g, n, isWrite)
			s.readParam[i] = fwdHas(g, n, isRead)
			s.reflectParam[i] = fwdHas(g, n, isReflect)
			s.releaseParam[i] = s.releaseParam[i] || fwdHas(g, n, isRelease)
			_, isSig := p.Type().Underlying().(*types.Signature)
			if s.transferParam[i] == transferNone {
				switch {
				case isSig && hasTransfer:
					s.transferParam[i] = transferSpawn
				case moves[i]:
					s.transferParam[i] = transferMove
				case hasCrosses:
					s.transferParam[i] = transferCrosses
				}
			}
			s.severalParam[i] = hasTransfer && g.handsToSeveral(n)
			if isSig && !s.isIso(i) {
				s.syncCallParam[i] = !s.spawns(i) && !s.leakParam[i] && isSyncCallParam(fn, p, st)
			}
		} else {
			s.syncCallParam[i] = false
			// A parameter of a type that is safe to share, such as error, has no node. The argument may still be a
			// pointer to memory that the caller writes.
			if moves[i] && s.transferParam[i] == transferNone {
				s.transferParam[i] = transferMove
			}
		}
	}
	for j, fv := range fn.FreeVars {
		s.releaseFree[j] = j < len(g.releaseFree) && g.releaseFree[j]
		if n := g.val(fv); n != nil {
			s.leakFree[j] = regionHas(g, n, func(e event) bool {
				switch {
				case isNonLeakEvent(e.kind):
					return false
				case e.kind == evForeign:
					return e.free != j
				}
				return true
			})
			s.writeFree[j] = fwdHas(g, n, isWrite)
			s.readFree[j] = fwdHas(g, n, isRead)
			if held := g.valAt(fv, 1); held != nil {
				s.writeHeld[j] = fwdHas(g, held, isWrite)
				s.readHeld[j] = fwdHas(g, held, isRead)
			}
			s.reflectFree[j] = fwdHas(g, n, isReflect)
			s.releaseFree[j] = s.releaseFree[j] || fwdHas(g, n, isRelease)
			s.transferFree[j] = regionHas(g, n, func(e event) bool { return e.kind == evTransfer && !st.handsBack(g, e.instr) })
		}
	}
	if obj, ok := fn.Object().(*types.Func); ok {
		switch obj.FullName() {
		case "reflect.ValueOf":
			if len(s.reflectParam) > 0 {
				s.reflectParam[0] = true
				s.readParam[0] = true
			}
		case "(*sync.Cond).Wait":
			for i := range s.releaseParam {
				s.releaseParam[i] = false
			}
		}
	}
	for _, b := range fn.Blocks {
		ret, ok := b.Instrs[len(b.Instrs)-1].(*ssa.Return)
		if !ok {
			continue
		}
		for k, r := range ret.Results {
			n := g.val(r)
			if n == nil {
				continue
			}
			for k2 := k + 1; k2 < len(ret.Results); k2++ {
				if n2 := g.val(ret.Results[k2]); n2 != nil {
					if d, e, ok := g.meetDepth(n, n2); ok {
						links = append(links, newLink(np+k, d, np+k2, e))
					}
				}
			}
			if regionScan(g, n, func(e event) bool {
				switch {
				case e.kind == evReturn || isNonLeakEvent(e.kind):
					return false
				case e.kind == evForeign && e.param >= 0:
					return !linkTo(np+k, n, e.param)
				}
				return true
			}) {
				s.fresh = false
				if k < len(s.freshResult) {
					s.freshResult[k] = false
				}
			}
		}
	}
	s.links = mergeLinks(nil, links)
	s.leftOut = g.leftOutLinks()
	s.chanReleaseParam, s.chanMayCloseParam = computeChanReleases(fn, g, st)
	s.futureInit, s.futureWait = computeFutureProtocol(fn, s, st)
	return s
}

// isSyncCallParam reports whether function-typed parameter p is only ever invoked synchronously
// before fn returns (directly, via defer, or forwarded to another SyncCall parameter), and never
// stored, returned, sent on a channel, spawned, or passed to an unknown or non-SyncCall callee.
func isSyncCallParam(fn *ssa.Function, p *ssa.Parameter, st *state) bool {
	seen := map[ssa.Value]bool{}
	var check func(v ssa.Value) bool
	check = func(v ssa.Value) bool {
		if seen[v] {
			return true
		}
		seen[v] = true
		refs := v.Referrers()
		if refs == nil {
			return true
		}
		for _, r := range *refs {
			switch ins := r.(type) {
			case *ssa.DebugRef:
				continue
			case *ssa.ChangeType:
				if !check(ins) {
					return false
				}
			case *ssa.Phi:
				if !check(ins) {
					return false
				}
			case *ssa.BinOp:
				if !isNilCheck(ins, v) {
					return false
				}
			case *ssa.Call, *ssa.Defer:
				cc := ins.(ssa.CallInstruction).Common()
				if cc.IsInvoke() {
					return false
				}
				if _, isSpawn := st.spawnOf(fn, ins); isSpawn {
					return false
				}
				asVal := cc.Value == v
				asArg := false
				for _, a := range cc.Args {
					if a == v {
						asArg = true
						break
					}
				}
				if asVal && !asArg {
					continue
				}
				if !asArg {
					return false
				}
				if callee := cc.StaticCallee(); callee != nil {
					sum := st.summary(callee)
					for k, a := range cc.Args {
						if a == v && !sum.syncCalls(k) {
							return false
						}
					}
					continue
				}
				targets, all := st.calledFunctions(fn, cc.Value)
				if !all || len(targets) == 0 {
					return false
				}
				for _, t := range targets {
					sum := st.summary(t.fn)
					for k, a := range cc.Args {
						if a == v && !sum.syncCalls(k) {
							return false
						}
					}
				}
			default:
				return false
			}
		}
		return true
	}
	return check(p)
}

func isNilCheck(b *ssa.BinOp, v ssa.Value) bool {
	if b.Op != token.EQL && b.Op != token.NEQ {
		return false
	}
	other := b.Y
	if b.Y == v {
		other = b.X
	}
	c, ok := other.(*ssa.Const)
	return ok && c.IsNil()
}

// Link says a function joins the memory of two of its parameters or results: positions index the
// parameters followed by the results, and the memory DepthA pointers below A is the memory DepthB
// pointers below B. A is the smaller position.
type Link struct {
	A, DepthA, B, DepthB int
}

func newLink(a, da, b, db int) Link {
	if a > b {
		a, da, b, db = b, db, a, da
	}
	return Link{a, da, b, db}
}

// mergeLinks returns the links of a and b, sorted and without duplicates.
func mergeLinks(a, b []Link) []Link {
	out := slices.Concat(a, b)
	slices.SortFunc(out, func(x, y Link) int {
		return cmp.Or(cmp.Compare(x.A, y.A), cmp.Compare(x.B, y.B), cmp.Compare(x.DepthA, y.DepthA), cmp.Compare(x.DepthB, y.DepthB))
	})
	return slices.Compact(out)
}

// regionScan applies f to every event in n's region and reports whether f returned true for any.
// Unlike regionHas it never stops early: f records links as it goes, and the region is a map, so
// stopping at the first bad event would record a different subset of links on every run.
func regionScan(g *graph, n *node, f func(event) bool) bool {
	found := false
	for c := range g.region(n) {
		for _, e := range c.Data {
			if f(e) {
				found = true
			}
		}
	}
	return found
}

func regionHas(g *graph, n *node, bad func(event) bool) bool {
	for c := range g.region(n) {
		for _, e := range c.Data {
			if bad(e) {
				return true
			}
		}
	}
	return false
}

// fwdHas reports whether an event bad lies on n's forward pointee chain (pointsTo).
func fwdHas(g *graph, n *node, bad func(event) bool) bool {
	for _, c := range g.pointsTo(n) {
		for _, e := range c.Data {
			if bad(e) {
				return true
			}
		}
	}
	return false
}

func sameSummary(a, b *summary) bool {
	return a.fresh == b.fresh && a.releasesGlobal == b.releasesGlobal &&
		slices.Equal(a.freshResult, b.freshResult) &&
		slices.Equal(a.leakParam, b.leakParam) && slices.Equal(a.transferParam, b.transferParam) &&
		slices.Equal(a.syncCallParam, b.syncCallParam) &&
		slices.Equal(a.leakBesides, b.leakBesides) &&
		slices.Equal(a.leakFree, b.leakFree) &&
		slices.Equal(a.transferFree, b.transferFree) &&
		slices.Equal(a.writeParam, b.writeParam) && slices.Equal(a.writeFree, b.writeFree) &&
		slices.Equal(a.severalParam, b.severalParam) &&
		slices.Equal(a.writeHeld, b.writeHeld) && slices.Equal(a.readHeld, b.readHeld) &&
		slices.Equal(a.readParam, b.readParam) && slices.Equal(a.readFree, b.readFree) &&
		slices.Equal(a.reflectParam, b.reflectParam) && slices.Equal(a.reflectFree, b.reflectFree) &&
		slices.Equal(a.releaseParam, b.releaseParam) && slices.Equal(a.releaseFree, b.releaseFree) &&
		slices.Equal(a.links, b.links) && slices.Equal(a.leftOut, b.leftOut) &&
		slices.Equal(a.callForwards, b.callForwards) &&
		slices.Equal(a.chanReleaseParam, b.chanReleaseParam) && slices.Equal(a.chanMayCloseParam, b.chanMayCloseParam) &&
		a.futureInit == b.futureInit && a.futureWait == b.futureWait
}

func mergeTransferKinds(prev, next []transferKind) []transferKind {
	out := append([]transferKind(nil), next...)
	for i := range out {
		if i < len(prev) {
			out[i] = mergeTransferKind(prev[i], out[i])
		}
	}
	return out
}

// orInto returns next with every flag prev set also set.
func orInto(prev, next []bool) []bool {
	out := append([]bool(nil), next...)
	for i := range out {
		out[i] = out[i] || prev[i]
	}
	return out
}

func andInto(prev, next []bool) []bool {
	out := append([]bool(nil), next...)
	for i := range out {
		if i < len(prev) {
			out[i] = out[i] && prev[i]
		}
	}
	return out
}

// computeSummaries iterates to the greatest fixpoint: every function starts optimistic and only
// ever becomes more pessimistic, so the loop terminates. Functions are evaluated in bottom-up
// post-order and re-queued when a summary changes: along intra-package caller edges, and to every
// function that read the summary while its own was worked out (summaryRead).
func (st *state) computeSummaries(fns []*ssa.Function) {
	inPkg := make(map[*ssa.Function]bool, len(fns))
	st.sumFnIdx = make(map[*ssa.Function]int, len(fns))
	for i, fn := range fns {
		inPkg[fn] = true
		st.sumFnIdx[fn] = i
		if len(fn.Blocks) == 0 {
			st.sums[fn] = pessimistic
		} else {
			st.sums[fn] = optimistic(fn, st)
		}
	}
	callees := make(map[*ssa.Function][]*ssa.Function, len(fns))
	callers := make(map[*ssa.Function][]*ssa.Function, len(fns))
	var opBuf [8]*ssa.Value
	for _, fn := range fns {
		if len(fn.Blocks) == 0 {
			continue
		}
		seen := map[*ssa.Function]bool{fn: true}
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				for _, op := range ins.Operands(opBuf[:0]) {
					if op == nil {
						continue
					}
					var target *ssa.Function
					switch x := (*op).(type) {
					case *ssa.Function:
						target = x
					case *ssa.MakeClosure:
						target, _ = x.Fn.(*ssa.Function)
					}
					if m := methodBehind(target); m != nil {
						target = m
					}
					if target != nil && target.Origin() != nil {
						target = target.Origin()
					}
					if target != nil && inPkg[target] && !seen[target] {
						seen[target] = true
						callees[fn] = append(callees[fn], target)
						callers[target] = append(callers[target], fn)
					}
				}
			}
		}
	}

	order := make([]*ssa.Function, 0, len(fns))
	visited := make(map[*ssa.Function]bool, len(fns))
	var postOrder func(fn *ssa.Function)
	postOrder = func(fn *ssa.Function) {
		if visited[fn] {
			return
		}
		visited[fn] = true
		for _, callee := range callees[fn] {
			postOrder(callee)
		}
		if len(fn.Blocks) > 0 {
			order = append(order, fn)
		}
	}
	for _, fn := range fns {
		postOrder(fn)
	}

	inQueue := make(map[*ssa.Function]bool, len(order))
	iters := make(map[*ssa.Function]int, len(order))
	queue := make([]*ssa.Function, len(order))
	copy(queue, order)
	for _, fn := range queue {
		inQueue[fn] = true
	}
	for len(queue) > 0 {
		fn := queue[0]
		queue = queue[1:]
		delete(inQueue, fn)
		if st.sums[fn].pessimistic {
			continue
		}
		iters[fn]++
		st.recordSummaryIters(iters[fn])
		var next *summary
		if iters[fn] > summaryIterBudget {
			next = pessimistic
			st.budgets.SummaryIterCuts++
			st.report(fn.Pos(), TransferCut, fmt.Sprintf(
				"what %s does with its arguments did not settle in %d rounds, so its callers are checked as if it could do anything with them, and an argument it gives to another goroutine is not reported at the call",
				calleeName(fn), summaryIterBudget))
		} else {
			st.sumFor = fn
			next = summarise(fn, st.buildGraph(fn), st)
			st.sumFor = nil
		}
		if !sameSummary(st.sums[fn], next) {
			merged := mergePessimistic(st.sums[fn], next)
			if !sameSummary(st.sums[fn], merged) {
				st.sums[fn] = merged
				again := func(reader *ssa.Function) {
					if !inQueue[reader] && len(reader.Blocks) > 0 {
						inQueue[reader] = true
						if reader == fn {
							queue = slices.Insert(queue, 0, reader)
						} else {
							queue = append(queue, reader)
						}
					}
				}
				for _, caller := range callers[fn] {
					again(caller)
				}
				// In the order they come in fns: the order of a map differs from run to run, and
				// so would the order the summaries are worked out in.
				if rl := st.sumReaders[fn]; rl != nil {
					if !rl.sorted {
						slices.SortFunc(rl.entries, func(a, b readerEntry) int {
							return a.idx - b.idx
						})
						rl.sorted = true
					}
					for _, e := range rl.entries {
						again(e.fn)
					}
				}
			} else {
				st.sums[fn] = merged
			}
		}
	}
}

// mergePessimistic keeps the iteration monotone: a fact once lost is never regained.
func mergePessimistic(prev, next *summary) *summary {
	if prev.pessimistic || next.pessimistic {
		return pessimistic
	}
	out := *next
	out.fresh = prev.fresh && next.fresh
	out.freshResult = andInto(prev.freshResult, next.freshResult)
	out.leakParam = orInto(prev.leakParam, next.leakParam)
	out.leakBesides = orInto(prev.leakBesides, next.leakBesides)
	out.transferParam = mergeTransferKinds(prev.transferParam, next.transferParam)
	out.syncCallParam = andInto(prev.syncCallParam, next.syncCallParam)
	out.leakFree = orInto(prev.leakFree, next.leakFree)
	out.transferFree = orInto(prev.transferFree, next.transferFree)
	out.writeParam = orInto(prev.writeParam, next.writeParam)
	out.writeFree = orInto(prev.writeFree, next.writeFree)
	out.severalParam = orInto(prev.severalParam, next.severalParam)
	out.writeHeld = orInto(prev.writeHeld, next.writeHeld)
	out.readHeld = orInto(prev.readHeld, next.readHeld)
	out.readParam = orInto(prev.readParam, next.readParam)
	out.readFree = orInto(prev.readFree, next.readFree)
	out.reflectParam = orInto(prev.reflectParam, next.reflectParam)
	out.reflectFree = orInto(prev.reflectFree, next.reflectFree)
	out.releaseParam = orInto(prev.releaseParam, next.releaseParam)
	out.releaseFree = orInto(prev.releaseFree, next.releaseFree)
	out.releasesGlobal = prev.releasesGlobal || next.releasesGlobal
	out.links = mergeLinks(prev.links, next.links)
	out.leftOut = mergeLinks(prev.leftOut, next.leftOut)
	// chanReleaseParam, futureInit, and futureWait are only credited when proven in next;
	// keep them monotone by clearing if prev had already stabilized differently (or retaining next
	// when prev is the initial empty optimistic state).
	if len(prev.chanReleaseParam) > 0 && len(next.chanReleaseParam) > 0 {
		out.chanReleaseParam = andInto(prev.chanReleaseParam, next.chanReleaseParam)
		out.chanMayCloseParam = orInto(prev.chanMayCloseParam, next.chanMayCloseParam)
	}
	if prev.futureInit != "" && next.futureInit != prev.futureInit {
		out.futureInit = ""
	}
	if prev.futureWait != "" && next.futureWait != prev.futureWait {
		out.futureWait = ""
	}
	return &out
}

// computeChanReleases finds channel parameters of fn that fn cleanly releases (sends or closes
// after all accesses to other pointer-bearing parameters/freevars, without receiving from or
// leaking the channel).
func computeChanReleases(fn *ssa.Function, g *graph, st *state) ([]bool, []bool) {
	if len(fn.Blocks) == 0 || len(fn.Params) == 0 {
		return nil, nil
	}
	var chanParams []int
	for i, p := range fn.Params {
		if _, ok := p.Type().Underlying().(*types.Chan); ok {
			chanParams = append(chanParams, i)
		}
	}
	if len(chanParams) == 0 {
		return nil, nil
	}
	var releases, mayClose []bool
	for _, i := range chanParams {
		p := fn.Params[i]
		var rels []ssa.Instruction
		closed := false
		var walkChan func(v ssa.Value) bool
		walkChan = func(v ssa.Value) bool {
			refs := v.Referrers()
			if refs == nil {
				return false
			}
			for _, r := range *refs {
				switch r := r.(type) {
				case *ssa.DebugRef:
				case *ssa.ChangeType:
					if _, ok := r.Type().Underlying().(*types.Chan); !ok || !walkChan(r) {
						return false
					}
				case *ssa.Send:
					if r.X == v {
						return false
					}
					rels = append(rels, r)
				case *ssa.Select:
					for _, s := range r.States {
						if s.Send == v {
							return false
						}
						if s.Chan == v {
							if s.Dir != types.SendOnly {
								return false
							}
							rels = append(rels, r)
						}
					}
				case *ssa.Call:
					if !walkChanCall(r, r.Common(), v, &rels, &closed, fn, st) {
						return false
					}
				case *ssa.Defer:
					if !walkChanCall(r, r.Common(), v, &rels, &closed, fn, st) {
						return false
					}
				default:
					return false
				}
			}
			return true
		}
		if !walkChan(p) || len(rels) == 0 {
			continue
		}
		// Check that every release in rels runs after all accesses to other parameters/freevars.
		otherRegion := map[*node]bool{}
		for j, op := range fn.Params {
			if j == i {
				continue
			}
			if n := g.val(op); n != nil {
				for c := range g.region(n) {
					otherRegion[c] = true
				}
			}
		}
		for _, fv := range fn.FreeVars {
			if n := g.val(fv); n != nil {
				for c := range g.region(n) {
					otherRegion[c] = true
				}
			}
		}
		accesses, defers, ok := g.accessesTo(otherRegion)
		if !ok || !releasedClean(rels, accesses, defers) {
			continue
		}
		if releases == nil {
			releases = make([]bool, len(fn.Params))
			mayClose = make([]bool, len(fn.Params))
		}
		releases[i] = true
		mayClose[i] = closed
	}
	return releases, mayClose
}

func walkChanCall(ins ssa.Instruction, cc *ssa.CallCommon, v ssa.Value, rels *[]ssa.Instruction, closed *bool, fn *ssa.Function, st *state) bool {
	if cc.IsInvoke() || cc.Value == v {
		return false
	}
	if b, ok := cc.Value.(*ssa.Builtin); ok {
		switch b.Name() {
		case "len", "cap":
			return true
		case "close":
			*rels = append(*rels, ins)
			*closed = true
			return true
		}
		return false
	}
	callee := cc.StaticCallee()
	if callee == nil || callee == fn {
		return false
	}
	argIdx := -1
	for i, a := range cc.Args {
		if a == v {
			if argIdx >= 0 {
				return false
			}
			argIdx = i
		}
	}
	if argIdx < 0 {
		return false
	}
	cs := st.summary(callee)
	if !cs.chanReleases(argIdx) {
		return false
	}
	*rels = append(*rels, ins)
	if cs.chanMayClose(argIdx) {
		*closed = true
	}
	return true
}

// fieldPathFrom returns the dot-separated struct field path from root to v if v is a chain of
// *ssa.FieldAddr instructions rooted at root, or ("", false) otherwise.
func fieldPathFrom(v, root ssa.Value) (string, bool) {
	if v == root {
		return "", true
	}
	var parts []string
	cur := v
	for cur != root {
		fa, ok := cur.(*ssa.FieldAddr)
		if !ok {
			return "", false
		}
		ptr, ok := fa.X.Type().Underlying().(*types.Pointer)
		if !ok {
			return "", false
		}
		st, ok := ptr.Elem().Underlying().(*types.Struct)
		if !ok || fa.Field < 0 || fa.Field >= st.NumFields() {
			return "", false
		}
		parts = append(parts, st.Field(fa.Field).Name())
		cur = fa.X
	}
	slices.Reverse(parts)
	return strings.Join(parts, "."), true
}

// computeFutureProtocol detects single-use request-reply struct methods on receiver 0:
//   - initField: method stores a fresh MakeChan into a channel field of receiver 0 without leaking it.
//   - waitField: method receives from a channel field of receiver 0 without sending/closing/leaking it.
func computeFutureProtocol(fn *ssa.Function, s *summary, st *state) (initField, waitField string) {
	if len(fn.Blocks) == 0 || len(fn.Params) == 0 || s.leaks(0) {
		return "", ""
	}
	recv := fn.Params[0]
	ptr, ok := recv.Type().Underlying().(*types.Pointer)
	if !ok {
		return "", ""
	}
	if _, ok := ptr.Elem().Underlying().(*types.Struct); !ok {
		return "", ""
	}

	var initCandidates []string
	var waitCandidates []string
	sentOrClosedFields := map[string]bool{}

	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			switch x := ins.(type) {
			case *ssa.Store:
				if _, isMk := x.Val.(*ssa.MakeChan); isMk {
					if path, ok := fieldPathFrom(x.Addr, recv); ok && path != "" {
						initCandidates = append(initCandidates, path)
					}
				}
			case *ssa.UnOp:
				if x.Op == token.ARROW {
					if ld, ok := x.X.(*ssa.UnOp); ok && ld.Op == token.MUL {
						if path, ok := fieldPathFrom(ld.X, recv); ok && path != "" {
							waitCandidates = append(waitCandidates, path)
						}
					}
				}
			case *ssa.Select:
				for _, state := range x.States {
					ld, ok := state.Chan.(*ssa.UnOp)
					if !ok || ld.Op != token.MUL {
						continue
					}
					path, ok := fieldPathFrom(ld.X, recv)
					if !ok || path == "" {
						continue
					}
					if state.Dir == types.RecvOnly {
						waitCandidates = append(waitCandidates, path)
					} else if state.Dir == types.SendOnly {
						sentOrClosedFields[path] = true
					}
				}
			case *ssa.Send:
				if ld, ok := x.Chan.(*ssa.UnOp); ok && ld.Op == token.MUL {
					if path, ok := fieldPathFrom(ld.X, recv); ok && path != "" {
						sentOrClosedFields[path] = true
					}
				}
			case *ssa.Call:
				cc := x.Common()
				if cc.IsInvoke() {
					continue
				}
				if bi, ok := cc.Value.(*ssa.Builtin); ok && bi.Name() == "close" && len(cc.Args) == 1 {
					if ld, ok := cc.Args[0].(*ssa.UnOp); ok && ld.Op == token.MUL {
						if path, ok := fieldPathFrom(ld.X, recv); ok && path != "" {
							sentOrClosedFields[path] = true
						}
					}
					continue
				}
				callee := cc.StaticCallee()
				if callee == nil || callee == fn || len(cc.Args) == 0 {
					continue
				}
				prefix, ok := fieldPathFrom(cc.Args[0], recv)
				if !ok {
					continue
				}
				cs := st.summary(callee)
				if cs.futureInit != "" {
					p := cs.futureInit
					if prefix != "" {
						p = prefix + "." + p
					}
					initCandidates = append(initCandidates, p)
				}
				if cs.futureWait != "" {
					for _, wp := range strings.Split(cs.futureWait, ",") {
						if wp != "" {
							waitCandidates = append(waitCandidates, joinFieldPath(prefix, wp))
						}
					}
				}
			}
		}
	}

	slices.Sort(initCandidates)
	initCandidates = slices.Compact(initCandidates)
	if len(initCandidates) == 1 && !sentOrClosedFields[initCandidates[0]] {
		initField = initCandidates[0]
	}

	slices.Sort(waitCandidates)
	waitCandidates = slices.Compact(waitCandidates)
	var cleanWait []string
	for _, w := range waitCandidates {
		if !sentOrClosedFields[w] {
			cleanWait = append(cleanWait, w)
		}
	}
	if len(cleanWait) > 0 {
		waitField = strings.Join(cleanWait, ",")
	}
	return initField, waitField
}
