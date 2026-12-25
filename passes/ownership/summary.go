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
	"github.com/bharathvbcr/gosree/internal/ssautil"
)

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
	// Acquires are the parameter mutexes the function returns holding (lockset.go).
	Acquires []acquire
	// InferredIso[i]: parameter i is an unannotated parameter inferred to take exclusive ownership
	// because it only flows into exclusive sinks and every caller checks ownership.
	InferredIso []bool
	// FreshProv[k]: per-result freshness provenance (FreshAlloc, FreshParamAlias, FreshGlobalAlias,
	// FreshUnknown) distinguishing newly allocated returns from parameter/global aliases.
	FreshProv []FreshProvenance
	// CapEdges are directional capability edges between parameter field paths, receiver fields,
	// and return values (capped at maxCapFieldDepth and maxCapEdgesPerFunc).
	CapEdges []CapEdge
	// SpawnEffects describe polymorphic callback spawn effects (e.g. SafeGoWG, goFunc,
	// WatchFileForUpdates) including callback index, repetition flag, and paired sync/wait info.
	SpawnEffects []SpawnEffect
	// WaitEffects describe unconditional wait operations on a parameter or receiver field.
	WaitEffects []WaitEffect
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
}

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
	if f.hasExtV2() {
		buf = appendExtV2(buf, f)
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
	if len(rest) > 0 {
		if err := decodeExtV2(f, rest); err != nil {
			return err
		}
	} else {
		f.InferredIso = nil
		f.FreshProv = nil
		f.CapEdges = nil
		f.SpawnEffects = nil
		f.WaitEffects = nil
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
	isoParam      []bool
	inferredIso   []bool
	spawnParam    []bool
	syncCallParam []bool
	crossesParam  []bool
	movesParam    []bool
	leakFree      []bool
	// writeParam[i] / writeFree[j]: the function may write memory reachable from parameter i or free
	// variable j.
	writeParam     []bool
	writeFree      []bool
	readParam      []bool
	readFree       []bool
	reflectParam   []bool
	reflectFree    []bool
	releaseParam   []bool
	releaseFree    []bool
	releasesGlobal bool
	fresh          bool
	freshResult    []bool
	freshProv      []FreshProvenance
	// links are the parameters and results the function joins (FuncFact.Links).
	links        []Link
	capEdges     []CapEdge
	spawnEffects []SpawnEffect
	waitEffects  []WaitEffect
	acquires     []acquire
	// chanReleaseParam[i]: parameter i is cleanly released by this function (FuncFact.ChanReleases).
	chanReleaseParam  []bool
	chanMayCloseParam []bool
	futureInit        string
	futureWait        string
	// evaluated tracks whether summarise has run at least once on this function (for monotone
	// first-evaluation initialization of inferredIso and waitEffects).
	evaluated bool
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

func (s *summary) isIso(i int) bool { return i < len(s.isoParam) && s.isoParam[i] }

func (s *summary) isInferredIso(i int) bool {
	return !s.pessimistic && i < len(s.inferredIso) && s.inferredIso[i]
}

func (s *summary) isOwnedParam(i int) bool { return s.isIso(i) || s.isInferredIso(i) }

func (s *summary) spawns(i int) bool { return i < len(s.spawnParam) && s.spawnParam[i] }

func (s *summary) resultFreshProv(k int) FreshProvenance {
	if s.pessimistic {
		return FreshProvenance{Kind: FreshUnknown, ParamIdx: -1}
	}
	if k >= 0 && k < len(s.freshProv) {
		return s.freshProv[k]
	}
	if s.isFreshResult(k) {
		return FreshProvenance{Kind: FreshAlloc, ParamIdx: -1}
	}
	return FreshProvenance{Kind: FreshUnknown, ParamIdx: -1}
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

func (s *summary) crosses(i int) bool { return i < len(s.crossesParam) && s.crossesParam[i] }
func (s *summary) moves(i int) bool   { return i < len(s.movesParam) && s.movesParam[i] }

func (s *summary) freeLeaks(j int) bool {
	if s.pessimistic || j >= len(s.leakFree) {
		return true
	}
	return s.leakFree[j]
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
	fp := make([]FreshProvenance, nRes)
	for k := range fr {
		fr[k] = true
		fp[k] = FreshProvenance{Kind: FreshAlloc, ParamIdx: -1}
	}
	s := &summary{
		leakParam:   make([]bool, len(fn.Params)),
		isoParam:    make([]bool, len(fn.Params)),
		inferredIso: make([]bool, len(fn.Params)),

		leakBesides:   make([]bool, len(fn.Params)),
		spawnParam:    make([]bool, len(fn.Params)),
		syncCallParam: make([]bool, len(fn.Params)),
		crossesParam:  make([]bool, len(fn.Params)),
		movesParam:    make([]bool, len(fn.Params)),
		leakFree:      make([]bool, len(fn.FreeVars)),

		writeParam:   make([]bool, len(fn.Params)),
		writeFree:    make([]bool, len(fn.FreeVars)),
		readParam:    make([]bool, len(fn.Params)),
		readFree:     make([]bool, len(fn.FreeVars)),
		reflectParam: make([]bool, len(fn.Params)),
		reflectFree:  make([]bool, len(fn.FreeVars)),
		releaseParam: make([]bool, len(fn.Params)),
		releaseFree:  make([]bool, len(fn.FreeVars)),
		fresh:        true,
		freshResult:  fr,
		freshProv:    fp,
	}
	for i, p := range fn.Params {
		s.isoParam[i] = st.isIsoParam(p)
		if _, isSig := p.Type().Underlying().(*types.Signature); isSig && !s.isoParam[i] {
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
			leaks := make([]bool, nParams)
			for i := range leaks {
				leaks[i] = true
			}
			freeLeaks := make([]bool, nFree)
			for j := range freeLeaks {
				freeLeaks[j] = true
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
			return atomicSummary(kinds.Params(obj))
		}
		return pessimistic
	}
	s := &summary{
		leakParam:        f.Leaks,
		isoParam:         f.Iso,
		inferredIso:      f.InferredIso,
		spawnParam:       f.Spawns,
		syncCallParam:    f.SyncCall,
		crossesParam:     f.Crosses,
		movesParam:       f.Moves,
		writeParam:       f.Writes,
		readParam:        f.Reads,
		reflectParam:     f.ReflectsStruct,
		releaseParam:     f.Releases,
		releasesGlobal:   f.ReleasesGlobal,
		fresh:            f.Fresh,
		freshResult:      f.FreshResult,
		freshProv:        f.FreshProv,
		links:            f.Links,
		capEdges:         f.CapEdges,
		spawnEffects:     f.SpawnEffects,
		waitEffects:      f.WaitEffects,
		acquires:         f.Acquires,
		chanReleaseParam: f.ChanReleases,
		futureInit:       f.FutureInit,
		futureWait:       f.FutureWait,
	}
	if len(f.ChanReleases) > 0 {
		// Cross-package facts do not distinguish send vs close; assume a released channel may close
		// so sequential turn-taking stays conservative across package boundaries.
		s.chanMayCloseParam = slices.Clone(f.ChanReleases)
	}
	if obj.FullName() == "reflect.ValueOf" {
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
		isoParam:       make([]bool, n),
		inferredIso:    make([]bool, n),
		spawnParam:     make([]bool, n),
		syncCallParam:  make([]bool, n),
		crossesParam:   make([]bool, n),
		movesParam:     make([]bool, n),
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
		s.isoParam[i] = ms.isIso(i + shift)
		s.inferredIso[i] = ms.isInferredIso(i + shift)
		s.spawnParam[i] = ms.spawns(i + shift)
		s.syncCallParam[i] = ms.syncCalls(i + shift)
		s.crossesParam[i] = ms.crosses(i + shift)
		s.movesParam[i] = ms.moves(i + shift)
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
	for _, se := range ms.spawnEffects {
		cb := se.CallbackParam - shift
		if cb < 0 || cb >= n {
			continue
		}
		nse := SpawnEffect{
			CallbackParam: cb,
			Repeated:      se.Repeated,
			Handler:       se.Handler,
			SyncParam:     -1,
		}
		if se.SyncParam >= shift && (se.SyncParam != 0 || (shift == 0 && len(method.Params) > 0 && n > 0 && types.Identical(w.Params[0].Type(), method.Params[0].Type()))) {
			nse.SyncParam = se.SyncParam - shift
			nse.SyncFieldPath = se.SyncFieldPath
			nse.WaitMethod = se.WaitMethod
		}
		s.spawnEffects = append(s.spawnEffects, nse)
	}
	s.spawnEffects = mergeSpawnEffects(nil, s.spawnEffects)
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
		s.leakFree[0] = ms.leaks(0) || ms.isIso(0) || ms.spawns(0)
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
	if st.sumFor != nil && st.sumFor != fn {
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

// atomicSummary is the summary of a sync/atomic function with n parameters and no summary (a
// function without a Go body has none; see tables.go): it may keep
// what it is given and its result is not fresh, as for any function gosree cannot see, but it writes
// nothing a race check counts. A sync/atomic function with a summary keeps it, with its writes
// cleared.
func atomicSummary(n int) *summary {
	leaks := make([]bool, n)
	reads := make([]bool, n)
	for i := range leaks {
		leaks[i] = true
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
	st.movesParams(fn, g, s.movesParam)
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
					return s.isoParam[i]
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
			for c := range g.region(n) {
				for _, e := range c.Data {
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
			hasTransfer := regionHas(g, n, func(e event) bool { return e.kind == evTransfer })
			s.crossesParam[i] = regionHas(g, n, func(e event) bool {
				return e.kind == evTransfer && !e.accountedTo(i) && !isCapContractTransferWhat(e.desc)
			})
			if _, isSig := p.Type().Underlying().(*types.Signature); isSig && !s.isoParam[i] {
				s.spawnParam[i] = hasTransfer
				s.syncCallParam[i] = !s.spawnParam[i] && !s.leakParam[i] && isSyncCallParam(fn, p, st)
			}
		} else {
			s.syncCallParam[i] = false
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
			s.reflectFree[j] = fwdHas(g, n, isReflect)
			s.releaseFree[j] = s.releaseFree[j] || fwdHas(g, n, isRelease)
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
	// Infer implicit ownership transfer for unannotated non-receiver parameters of eligible
	// unexported helpers that only flow into exclusive sinks (evTransfer) with no escape,
	// return, other foreign alias, or link.
	if st.inferredIsoEligible[fn] {
		hasRecv := fn.Signature != nil && fn.Signature.Recv() != nil
		for i, p := range fn.Params {
			if (hasRecv && i == 0) || s.isoParam[i] || s.spawnParam[i] {
				continue
			}
			n := g.val(p)
			if n == nil {
				continue
			}
			hasTransfer := false
			hasDisqualifier := false
			for c := range g.region(n) {
				for _, e := range c.Data {
					switch e.kind {
					case evWrite, evRead, evReflectStruct, evRelease:
					case evTransfer:
						if e.byContract != 0 {
							hasDisqualifier = true
						} else {
							hasTransfer = true
						}
					case evForeign:
						if e.param != i {
							hasDisqualifier = true
						}
					default:
						hasDisqualifier = true
					}
				}
			}
			if !hasTransfer || hasDisqualifier {
				continue
			}
			linked := false
			for _, l := range s.links {
				if l.A == i || l.B == i {
					linked = true
					break
				}
			}
			if !linked {
				s.inferredIso[i] = true
			}
		}
	}

	extractCapEdgesAndFreshProv(fn, g, s, st)
	extractSpawnAndWaitEffects(fn, g, s, st)
	s.chanReleaseParam, s.chanMayCloseParam = computeChanReleases(fn, g, st)
	s.futureInit, s.futureWait = computeFutureProtocol(fn, s, st)
	s.evaluated = true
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
	return a.pessimistic == b.pessimistic &&
		a.fresh == b.fresh && a.releasesGlobal == b.releasesGlobal &&
		slices.Equal(a.freshResult, b.freshResult) &&
		slices.Equal(a.freshProv, b.freshProv) &&
		slices.Equal(a.leakParam, b.leakParam) && slices.Equal(a.inferredIso, b.inferredIso) &&
		slices.Equal(a.spawnParam, b.spawnParam) &&
		slices.Equal(a.syncCallParam, b.syncCallParam) &&
		slices.Equal(a.crossesParam, b.crossesParam) && slices.Equal(a.movesParam, b.movesParam) &&
		slices.Equal(a.leakBesides, b.leakBesides) &&
		slices.Equal(a.leakFree, b.leakFree) &&
		slices.Equal(a.writeParam, b.writeParam) && slices.Equal(a.writeFree, b.writeFree) &&
		slices.Equal(a.readParam, b.readParam) && slices.Equal(a.readFree, b.readFree) &&
		slices.Equal(a.reflectParam, b.reflectParam) && slices.Equal(a.reflectFree, b.reflectFree) &&
		slices.Equal(a.releaseParam, b.releaseParam) && slices.Equal(a.releaseFree, b.releaseFree) &&
		slices.Equal(a.links, b.links) && slices.Equal(a.capEdges, b.capEdges) &&
		slices.Equal(a.spawnEffects, b.spawnEffects) && slices.Equal(a.waitEffects, b.waitEffects) &&
		slices.Equal(a.chanReleaseParam, b.chanReleaseParam) && slices.Equal(a.chanMayCloseParam, b.chanMayCloseParam) &&
		a.futureInit == b.futureInit && a.futureWait == b.futureWait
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

// computeSummaries partitions the intra-package call graph into Tarjan SCCs, processes each SCC in
// bottom-up topological order (callees before callers), and runs a monotone local fixpoint within
// cyclic SCCs. Indirect cross-SCC readers recorded by summaryRead are re-queued using deterministic
// indexed reader lists (sumReaderIdx) instead of scanning all package functions.
func (st *state) computeSummaries(fns []*ssa.Function) {
	st.computingSummaries = true
	defer func() { st.computingSummaries = false }()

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
	st.inferredIsoEligible = computeInferredIsoEligible(fns, inPkg)

	callees := make(map[*ssa.Function][]*ssa.Function, len(fns))
	callers := make(map[*ssa.Function][]*ssa.Function, len(fns))
	selfLoop := make(map[*ssa.Function]bool, len(fns))
	var opBuf [8]*ssa.Value
	for _, fn := range fns {
		if len(fn.Blocks) == 0 {
			continue
		}
		seen := map[*ssa.Function]bool{}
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
					if target == nil || !inPkg[target] {
						continue
					}
					if target == fn {
						selfLoop[fn] = true
						continue
					}
					if !seen[target] {
						seen[target] = true
						callees[fn] = append(callees[fn], target)
						callers[target] = append(callers[target], fn)
					}
				}
			}
		}
	}

	sccs := tarjanSCCs(fns, callees, st.sumFnIdx)
	evaluatedSCC := make(map[*ssa.Function]bool, len(fns))
	var crossRequeue []*ssa.Function
	inCross := make(map[*ssa.Function]bool)

	enqueueCross := func(fn *ssa.Function) {
		if !inCross[fn] && evaluatedSCC[fn] && len(fn.Blocks) > 0 {
			inCross[fn] = true
			crossRequeue = append(crossRequeue, fn)
		}
	}

	iters := make(map[*ssa.Function]int, len(fns))

	evalOne := func(fn *ssa.Function) bool {
		if st.sums[fn].pessimistic {
			return false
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
		prev := st.sums[fn]
		if !prev.evaluated {
			st.sums[fn] = next
			return !sameSummary(prev, next)
		}
		if sameSummary(prev, next) {
			return false
		}
		merged := mergePessimistic(prev, next)
		changed := !sameSummary(prev, merged)
		st.sums[fn] = merged
		return changed
	}

	forEachReader := func(fn *ssa.Function, visit func(*ssa.Function)) {
		if rl := st.sumReaders[fn]; rl != nil {
			if !rl.sorted {
				slices.SortFunc(rl.entries, func(a, b readerEntry) int {
					return a.idx - b.idx
				})
				rl.sorted = true
			}
			for _, e := range rl.entries {
				visit(e.fn)
			}
		}
	}

	notifyCrossReaders := func(fn *ssa.Function, inSCC map[*ssa.Function]bool) {
		for _, caller := range callers[fn] {
			if !inSCC[caller] {
				enqueueCross(caller)
			}
		}
		forEachReader(fn, func(reader *ssa.Function) {
			if !inSCC[reader] {
				enqueueCross(reader)
			}
		})
	}

	for _, scc := range sccs {
		if len(scc) == 1 && !selfLoop[scc[0]] {
			fn := scc[0]
			if len(fn.Blocks) > 0 {
				changed := evalOne(fn)
				evaluatedSCC[fn] = true
				if changed {
					notifyCrossReaders(fn, nil)
				}
			}
			continue
		}

		// Cyclic SCC: run a bounded local monotone fixpoint restricted to SCC members.
		inSCC := make(map[*ssa.Function]bool, len(scc))
		queue := make([]*ssa.Function, 0, len(scc))
		inQueue := make(map[*ssa.Function]bool, len(scc))
		for _, fn := range scc {
			if len(fn.Blocks) == 0 {
				continue
			}
			inSCC[fn] = true
			queue = append(queue, fn)
			inQueue[fn] = true
		}
		rounds := 0
		maxSteps := maxSCCRounds * max(len(queue), 1)
		for len(queue) > 0 && rounds < maxSteps {
			rounds++
			fn := queue[0]
			queue = queue[1:]
			delete(inQueue, fn)
			changed := evalOne(fn)
			if changed {
				for _, caller := range callers[fn] {
					if inSCC[caller] && !inQueue[caller] {
						inQueue[caller] = true
						queue = append(queue, caller)
					}
				}
				forEachReader(fn, func(reader *ssa.Function) {
					if inSCC[reader] && !inQueue[reader] {
						inQueue[reader] = true
						queue = append(queue, reader)
					}
				})
			}
		}
		// Safety widening if a pathological cyclic SCC did not converge within maxSCCRounds.
		if len(queue) > 0 {
			for _, fn := range scc {
				if len(fn.Blocks) > 0 && !st.sums[fn].pessimistic {
					st.sums[fn] = pessimistic
					st.budgets.SummaryIterCuts++
					st.report(fn.Pos(), TransferCut, fmt.Sprintf(
						"what %s does with its arguments did not settle in %d rounds, so its callers are checked as if it could do anything with them, and an argument it gives to another goroutine is not reported at the call",
						calleeName(fn), maxSCCRounds))
				}
			}
		}
		for _, fn := range scc {
			if len(fn.Blocks) > 0 {
				evaluatedSCC[fn] = true
				notifyCrossReaders(fn, inSCC)
			}
		}
	}

	// Drain any indirect cross-SCC readers (e.g. calls through package-level function variables)
	// in deterministic order using indexed reader lists (never scanning fns).
	for len(crossRequeue) > 0 {
		fn := crossRequeue[0]
		crossRequeue = crossRequeue[1:]
		delete(inCross, fn)
		if evalOne(fn) {
			for _, caller := range callers[fn] {
				enqueueCross(caller)
			}
			forEachReader(fn, enqueueCross)
		}
	}
}

// mergePessimistic keeps the iteration monotone: a fact once lost is never regained.
func mergePessimistic(prev, next *summary) *summary {
	if prev.pessimistic || next.pessimistic {
		return pessimistic
	}
	out := *next
	out.evaluated = true
	out.fresh = prev.fresh && next.fresh
	out.freshResult = andInto(prev.freshResult, next.freshResult)
	out.freshProv = mergeFreshProv(prev.freshProv, next.freshProv)
	out.leakParam = orInto(prev.leakParam, next.leakParam)
	out.inferredIso = andInto(prev.inferredIso, next.inferredIso)
	out.leakBesides = orInto(prev.leakBesides, next.leakBesides)
	out.spawnParam = orInto(prev.spawnParam, next.spawnParam)
	out.syncCallParam = andInto(prev.syncCallParam, next.syncCallParam)
	out.crossesParam = orInto(prev.crossesParam, next.crossesParam)
	out.movesParam = orInto(prev.movesParam, next.movesParam)
	out.leakFree = orInto(prev.leakFree, next.leakFree)
	out.writeParam = orInto(prev.writeParam, next.writeParam)
	out.writeFree = orInto(prev.writeFree, next.writeFree)
	out.readParam = orInto(prev.readParam, next.readParam)
	out.readFree = orInto(prev.readFree, next.readFree)
	out.reflectParam = orInto(prev.reflectParam, next.reflectParam)
	out.reflectFree = orInto(prev.reflectFree, next.reflectFree)
	out.releaseParam = orInto(prev.releaseParam, next.releaseParam)
	out.releaseFree = orInto(prev.releaseFree, next.releaseFree)
	out.releasesGlobal = prev.releasesGlobal || next.releasesGlobal
	out.links = mergeLinks(prev.links, next.links)
	out.capEdges = mergeCapEdges(prev.capEdges, next.capEdges)
	out.spawnEffects = mergeSpawnEffects(prev.spawnEffects, next.spawnEffects)
	out.waitEffects = intersectWaitEffects(prev.waitEffects, next.waitEffects)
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
		var accesses []ssa.Instruction
		var defers []*ssa.Defer
		if len(otherRegion) > 0 {
			ssautil.ForEachInstr(fn, func(ins ssa.Instruction) {
				if _, dbg := ins.(*ssa.DebugRef); dbg {
					return
				}
				var opBuf [8]*ssa.Value
				for _, op := range ins.Operands(opBuf[:0]) {
					if op == nil || *op == nil {
						continue
					}
					if n := g.alias.Lookup(*op); n != nil && otherRegion[n] {
						accesses = append(accesses, ins)
						if d, ok := ins.(*ssa.Defer); ok {
							defers = append(defers, d)
						}
						return
					}
				}
			})
		}
		if !releasedClean(rels, accesses, defers) {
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
