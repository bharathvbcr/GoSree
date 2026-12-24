package ownership

import (
	"cmp"
	"encoding/binary"
	"errors"
	"go/token"
	"go/types"
	"slices"
	"strconv"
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
	// Links are the parameters and results whose memory the function joins, as root.Add(child) or
	// root.First() do (see Link).
	Links []Link
	// Acquires are the parameter mutexes the function returns holding (lockset.go).
	Acquires []acquire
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

	// Extension trailer fields (encoded only when flags & (1 << 2) != 0):
	// WaitParamPlusOne is i+1 when parameter i (*sync.WaitGroup or *errgroup.Group) joins all
	// goroutines spawned by this wrapper on non-nil paths; 0 means none.
	WaitParamPlusOne int
	// WaitKind: 1 = *sync.WaitGroup, 2 = *errgroup.Group.
	WaitKind uint8
	// ParamAutoSync[i] / ResAutoSync[k]: parameter i / result k has a proven AutoSync struct type
	// declared in the callee's package (nil when none are AutoSync).
	ParamAutoSync []bool
	ResAutoSync   []bool
	// SharedRead[i]: the function shares parameter i across concurrent readers (such as registered
	// HTTP route handlers or proven read-only projections) and mutates nothing reachable from i
	// after registration, so callers must own/shareRead i and never mutate it after the call.
	SharedRead []bool
	// RecvFirewall / RecvFrozen: per-field Firewall and Frozen Sync properties of an exported
	// method's struct receiver, allowing cross-package disjoint field-projection checks without a
	// separate type fact.
	RecvFirewall []bool
	RecvFrozen   []bool
	// ProjSync[i]: parameter i is a struct pointer/value whose uses inside this function (and its
	// callees) touch only proven Firewall or Frozen fields, so cross-package callers can project i
	// across concurrent closures/handlers safely.
	ProjSync []bool
}

func (f *FuncFact) hasExt() bool {
	return f.WaitParamPlusOne > 0 || f.WaitKind != 0 || anyTrue(f.ParamAutoSync) || anyTrue(f.ResAutoSync)
}

func anyTrue(xs []bool) bool {
	for _, v := range xs {
		if v {
			return true
		}
	}
	return false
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
	ext := f.hasExt()
	sr := anyTrue(f.SharedRead)
	rf := anyTrue(f.RecvFirewall) || anyTrue(f.RecvFrozen) || anyTrue(f.ProjSync)
	var flags2 byte
	if ext {
		flags2 |= 1 << 0
	}
	if sr {
		flags2 |= 1 << 1
	}
	if rf {
		flags2 |= 1 << 2
	}
	if flags2 != 0 {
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
	if flags2 != 0 {
		buf = append(buf, flags2)
	}
	if ext {
		buf = binary.AppendUvarint(buf, uint64(f.WaitParamPlusOne))
		buf = append(buf, f.WaitKind)
		if anyTrue(f.ParamAutoSync) {
			buf = appendBoolBits(buf, f.ParamAutoSync)
		} else {
			buf = appendBoolBits(buf, nil)
		}
		if anyTrue(f.ResAutoSync) {
			buf = appendBoolBits(buf, f.ResAutoSync)
		} else {
			buf = appendBoolBits(buf, nil)
		}
	}
	if sr {
		buf = appendBoolBits(buf, f.SharedRead)
	}
	if rf {
		if anyTrue(f.RecvFirewall) {
			buf = appendBoolBits(buf, f.RecvFirewall)
		} else {
			buf = appendBoolBits(buf, nil)
		}
		if anyTrue(f.RecvFrozen) {
			buf = appendBoolBits(buf, f.RecvFrozen)
		} else {
			buf = appendBoolBits(buf, nil)
		}
		if anyTrue(f.ProjSync) {
			buf = appendBoolBits(buf, f.ProjSync)
		} else {
			buf = appendBoolBits(buf, nil)
		}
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
	var flags2 byte
	if (flags & (1 << 7)) != 0 {
		if len(rest) < 1 {
			return errors.New("truncated FuncFact ext flags")
		}
		flags2 = rest[0]
		rest = rest[1:]
		if (flags2&^0x07) != 0 || flags2 == 0 {
			return errors.New("unknown FuncFact ext flags")
		}
	}
	if (flags2 & (1 << 0)) != 0 {
		wp, nr := binary.Uvarint(rest)
		if nr <= 0 || wp > 1<<20 || len(rest)-nr < 1 {
			return errors.New("corrupt FuncFact wait param")
		}
		rest = rest[nr:]
		wk := rest[0]
		if (wk&3) > 2 || (wk&^uint8(7)) != 0 {
			return errors.New("corrupt FuncFact wait kind")
		}
		rest = rest[1:]
		if f.ParamAutoSync, rest, err = readBoolBits(rest); err != nil {
			return err
		}
		if len(f.ParamAutoSync) > 0 && !anyTrue(f.ParamAutoSync) {
			return errors.New("non-canonical FuncFact ParamAutoSync")
		}
		if f.ResAutoSync, rest, err = readBoolBits(rest); err != nil {
			return err
		}
		if len(f.ResAutoSync) > 0 && !anyTrue(f.ResAutoSync) {
			return errors.New("non-canonical FuncFact ResAutoSync")
		}
		f.WaitParamPlusOne = int(wp)
		f.WaitKind = wk
		if !f.hasExt() {
			return errors.New("empty FuncFact extension")
		}
	} else {
		f.WaitParamPlusOne = 0
		f.WaitKind = 0
		f.ParamAutoSync = nil
		f.ResAutoSync = nil
	}
	if (flags2 & (1 << 1)) != 0 {
		if f.SharedRead, rest, err = readBoolBits(rest); err != nil {
			return err
		}
		if len(f.SharedRead) == 0 || !anyTrue(f.SharedRead) {
			return errors.New("non-canonical FuncFact SharedRead")
		}
	} else {
		f.SharedRead = nil
	}
	if (flags2 & (1 << 2)) != 0 {
		if f.RecvFirewall, rest, err = readBoolBits(rest); err != nil {
			return err
		}
		if len(f.RecvFirewall) > 0 && !anyTrue(f.RecvFirewall) {
			return errors.New("non-canonical FuncFact RecvFirewall")
		}
		if f.RecvFrozen, rest, err = readBoolBits(rest); err != nil {
			return err
		}
		if len(f.RecvFrozen) > 0 && !anyTrue(f.RecvFrozen) {
			return errors.New("non-canonical FuncFact RecvFrozen")
		}
		if f.ProjSync, rest, err = readBoolBits(rest); err != nil {
			return err
		}
		if len(f.ProjSync) > 0 && !anyTrue(f.ProjSync) {
			return errors.New("non-canonical FuncFact ProjSync")
		}
		if f.RecvFirewall == nil && f.RecvFrozen == nil && f.ProjSync == nil {
			return errors.New("empty FuncFact RecvSync")
		}
	} else {
		f.RecvFirewall = nil
		f.RecvFrozen = nil
		f.ProjSync = nil
	}
	if len(rest) != 0 {
		return errors.New("trailing FuncFact bytes")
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
	spawnParam    []bool
	syncCallParam []bool
	crossesParam  []bool
	leakFree      []bool
	// writeParam[i] / writeFree[j]: the function may write memory reachable from parameter i or free
	// variable j. nonRegWriteParam[i] omits writes charged solely by net/http handler registration
	// calls so route-registrar helpers do not masquerade as post-registration mutators in Mode H.
	writeParam       []bool
	nonRegWriteParam []bool
	writeFree        []bool
	readParam        []bool
	readFree         []bool
	reflectParam     []bool
	reflectFree      []bool
	releaseParam     []bool
	releaseFree      []bool
	releasesGlobal   bool
	fresh            bool
	freshResult      []bool
	// links are the parameters and results the function joins (FuncFact.Links).
	links         []Link
	acquires      []acquire
	waitParam     int
	waitKind      uint8
	paramAutoSync []bool
	resAutoSync   []bool
	sharedRead    []bool
	// chanReleaseParam[i]: parameter i is cleanly released by this function (FuncFact.ChanReleases).
	chanReleaseParam  []bool
	chanMayCloseParam []bool
	futureInit        string
	futureWait        string
	// pessimistic marks a summary for a function gosree could not analyse.
	pessimistic bool
	projSync    []bool
}

func (s *summary) isSharedRead(i int) bool {
	return !s.pessimistic && i >= 0 && i < len(s.sharedRead) && s.sharedRead[i]
}

func (s *summary) isProjSync(i int) bool {
	return !s.pessimistic && i >= 0 && i < len(s.projSync) && s.projSync[i]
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

const waitSingleSpawn uint8 = 1 << 2

func (s *summary) isIso(i int) bool { return i < len(s.isoParam) && s.isoParam[i] }

func (s *summary) spawns(i int) bool { return i < len(s.spawnParam) && s.spawnParam[i] }

func (s *summary) waitGroupKind() uint8 { return s.waitKind & 3 }

func (s *summary) singleSpawn() bool { return !s.pessimistic && (s.waitKind&waitSingleSpawn) != 0 }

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

func (s *summary) writesNonReg(i int) bool {
	if s.pessimistic {
		return true
	}
	if s.nonRegWriteParam != nil {
		return i >= len(s.nonRegWriteParam) || s.nonRegWriteParam[i]
	}
	return s.writes(i)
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

var pessimistic = &summary{pessimistic: true, waitParam: -1}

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
		leakParam: make([]bool, len(fn.Params)),
		isoParam:  make([]bool, len(fn.Params)),

		leakBesides:   make([]bool, len(fn.Params)),
		spawnParam:    make([]bool, len(fn.Params)),
		syncCallParam: make([]bool, len(fn.Params)),
		crossesParam:  make([]bool, len(fn.Params)),
		leakFree:      make([]bool, len(fn.FreeVars)),

		writeParam:       make([]bool, len(fn.Params)),
		nonRegWriteParam: make([]bool, len(fn.Params)),
		writeFree:        make([]bool, len(fn.FreeVars)),
		readParam:        make([]bool, len(fn.Params)),
		readFree:         make([]bool, len(fn.FreeVars)),
		reflectParam:     make([]bool, len(fn.Params)),
		reflectFree:      make([]bool, len(fn.FreeVars)),
		releaseParam:     make([]bool, len(fn.Params)),
		releaseFree:      make([]bool, len(fn.FreeVars)),
		fresh:            true,
		freshResult:      fr,
		waitParam:        -1,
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
	if fn == nil {
		return pessimistic
	}
	if o := fn.Origin(); o != nil {
		fn = o
	}
	if s := st.summaryRead(fn); s != nil {
		return s
	}
	if m := methodBehind(fn); m != nil {
		return wrapperSummary(fn, m, st.summary(m))
	}
	obj, ok := fn.Object().(*types.Func)
	if ok && (isBoundMethodWrapper(fn) || isMethodThunk(fn)) && obj.Signature().Recv() != nil && !types.IsInterface(obj.Signature().Recv().Type()) {
		if ms := st.summaryOfFuncObj(obj.Origin()); !ms.pessimistic {
			return wrapperSummary(fn, nil, ms)
		}
	}
	// Functions of other packages are built from type information; other synthetic functions
	// have their own parameter layout and get no summary.
	if !ok || (fn.Synthetic != "" && !strings.HasPrefix(fn.Synthetic, "from type information")) {
		return pessimistic
	}
	return st.summaryOfFuncObj(obj)
}

func (st *state) summaryOfFuncObj(obj *types.Func) *summary {
	if obj == nil {
		return pessimistic
	}
	obj = obj.Origin()
	if st.ssa != nil && st.ssa.Pkg != nil && st.ssa.Pkg.Prog != nil {
		if fn := st.ssa.Pkg.Prog.FuncValue(obj); fn != nil {
			if s := st.summaryRead(fn); s != nil {
				return s
			}
		}
	}
	if st.pass == nil || obj.Pkg() == nil || obj.Pkg() == st.pass.Pkg {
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
		return &summary{leakParam: o.Leaks, writeParam: o.Writes, readParam: reads, reflectParam: reflects, fresh: o.Fresh, waitParam: -1}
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
			return &summary{leakParam: leaks, writeParam: writes, readParam: reads, fresh: true, waitParam: -1}
		}
		if obj.Pkg().Path() == atomicPkg {
			return atomicSummary(kinds.Params(obj))
		}
		return pessimistic
	}
	s := &summary{
		leakParam:        f.Leaks,
		isoParam:         f.Iso,
		spawnParam:       f.Spawns,
		syncCallParam:    f.SyncCall,
		crossesParam:     f.Crosses,
		writeParam:       f.Writes,
		readParam:        f.Reads,
		reflectParam:     f.ReflectsStruct,
		releaseParam:     f.Releases,
		releasesGlobal:   f.ReleasesGlobal,
		fresh:            f.Fresh,
		freshResult:      f.FreshResult,
		links:            f.Links,
		acquires:         f.Acquires,
		waitParam:        f.WaitParamPlusOne - 1,
		waitKind:         f.WaitKind,
		paramAutoSync:    f.ParamAutoSync,
		resAutoSync:      f.ResAutoSync,
		sharedRead:       f.SharedRead,
		projSync:         f.ProjSync,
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
		leakParam:        make([]bool, n),
		leakBesides:      make([]bool, n),
		isoParam:         make([]bool, n),
		spawnParam:       make([]bool, n),
		syncCallParam:    make([]bool, n),
		crossesParam:     make([]bool, n),
		writeParam:       make([]bool, n),
		nonRegWriteParam: make([]bool, n),
		readParam:        make([]bool, n),
		reflectParam:     make([]bool, n),
		releaseParam:     make([]bool, n),
		leakFree:         make([]bool, len(w.FreeVars)),
		writeFree:        make([]bool, len(w.FreeVars)),
		readFree:         make([]bool, len(w.FreeVars)),
		reflectFree:      make([]bool, len(w.FreeVars)),
		releaseFree:      make([]bool, len(w.FreeVars)),
		releasesGlobal:   ms.releasesGlobal,
		fresh:            ms.fresh,
		freshResult:      slices.Clone(ms.freshResult),
		waitParam:        -1,
	}
	for i := range n {
		s.leakParam[i] = ms.leaks(i + shift)
		s.leakBesides[i] = ms.leaksBesidesContract(i + shift)
		s.isoParam[i] = ms.isIso(i + shift)
		s.spawnParam[i] = ms.spawns(i + shift)
		s.syncCallParam[i] = ms.syncCalls(i + shift)
		s.crossesParam[i] = ms.crosses(i + shift)
		s.writeParam[i] = ms.writes(i + shift)
		s.nonRegWriteParam[i] = ms.writesNonReg(i + shift)
		s.readParam[i] = ms.reads(i + shift)
		s.reflectParam[i] = ms.reflectsStruct(i + shift)
		s.releaseParam[i] = ms.releases(i + shift)
		if ms.isSharedRead(i + shift) {
			if s.sharedRead == nil {
				s.sharedRead = make([]bool, n)
			}
			s.sharedRead[i] = true
		}
		if ms.isProjSync(i + shift) {
			if s.projSync == nil {
				s.projSync = make([]bool, n)
			}
			s.projSync[i] = true
		}
		if ms.chanReleases(i + shift) {
			if s.chanReleaseParam == nil {
				s.chanReleaseParam = make([]bool, n)
				s.chanMayCloseParam = make([]bool, n)
			}
			s.chanReleaseParam[i] = true
			s.chanMayCloseParam[i] = ms.chanMayClose(i + shift)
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
		s.leakFree[0] = ms.leaks(0) || ms.isIso(0) || ms.spawns(0)
		s.writeFree[0] = ms.writes(0)
		s.readFree[0] = ms.reads(0)
		s.reflectFree[0] = ms.reflectsStruct(0)
		s.releaseFree[0] = ms.releases(0)
	}
	if ms.waitParam >= shift {
		s.waitParam = ms.waitParam - shift
		s.waitKind = ms.waitKind
	}
	sameReceiver := false
	if shift == 0 && n > 0 {
		if method != nil && len(method.Params) > 0 {
			sameReceiver = types.Identical(w.Params[0].Type(), method.Params[0].Type())
		} else if obj, ok := w.Object().(*types.Func); ok && obj.Origin().Signature().Recv() != nil {
			sameReceiver = types.Identical(w.Params[0].Type(), obj.Origin().Signature().Recv().Type())
		}
	}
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
	for _, a := range ms.acquires {
		if a.Param == 0 {
			if shift == 1 && len(w.FreeVars) > 0 {
				s.acquires = append(s.acquires, acquire{Param: -1, Free: 0, Steps: a.Steps, Mode: a.Mode})
			} else if sameReceiver {
				s.acquires = append(s.acquires, a)
			}
		} else if a.Param >= shift {
			s.acquires = append(s.acquires, acquire{Param: a.Param - shift, Free: -1, Steps: a.Steps, Mode: a.Mode})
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
	return &summary{leakParam: leaks, writeParam: make([]bool, n), readParam: reads, waitParam: -1}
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
	dirParam, dirNonRegParam, dirFree := computeDirectWrites(fn, st)
	isRead := func(e event) bool { return e.kind == evRead }
	isReflect := func(e event) bool { return e.kind == evReflectStruct }
	isRelease := func(e event) bool { return e.kind == evRelease }
	isNonLeakEvent := func(k eventKind) bool {
		return k == evWrite || k == evRead || k == evReflectStruct || k == evRelease
	}
	s.releasesGlobal = g.releasesGlobal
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
				for _, e := range c.events {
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
			s.writeParam[i] = dirParam[i]
			s.nonRegWriteParam[i] = dirNonRegParam[i]
			s.readParam[i] = fwdHas(g, n, isRead)
			s.reflectParam[i] = fwdHas(g, n, isReflect)
			s.releaseParam[i] = s.releaseParam[i] || fwdHas(g, n, isRelease)
			hasTransfer := regionHas(g, n, func(e event) bool { return e.kind == evTransfer })
			s.crossesParam[i] = hasTransfer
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
			s.writeFree[j] = dirFree[j]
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
	s.waitParam, s.waitKind = inferSpawnerWait(fn, s, st)
	if inferSingleSpawn(fn, s, st) {
		s.waitKind |= waitSingleSpawn
	}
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
		for _, e := range c.events {
			if f(e) {
				found = true
			}
		}
	}
	return found
}

func regionHas(g *graph, n *node, bad func(event) bool) bool {
	for c := range g.region(n) {
		for _, e := range c.events {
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
		for _, e := range c.events {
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
		slices.Equal(a.leakParam, b.leakParam) && slices.Equal(a.spawnParam, b.spawnParam) &&
		slices.Equal(a.syncCallParam, b.syncCallParam) &&
		slices.Equal(a.crossesParam, b.crossesParam) &&
		slices.Equal(a.leakBesides, b.leakBesides) &&
		slices.Equal(a.leakFree, b.leakFree) &&
		slices.Equal(a.writeParam, b.writeParam) && slices.Equal(a.nonRegWriteParam, b.nonRegWriteParam) &&
		slices.Equal(a.writeFree, b.writeFree) &&
		slices.Equal(a.readParam, b.readParam) && slices.Equal(a.readFree, b.readFree) &&
		slices.Equal(a.reflectParam, b.reflectParam) && slices.Equal(a.reflectFree, b.reflectFree) &&
		slices.Equal(a.releaseParam, b.releaseParam) && slices.Equal(a.releaseFree, b.releaseFree) &&
		slices.Equal(a.links, b.links) &&
		a.waitParam == b.waitParam && a.waitKind == b.waitKind &&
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

// computeSummaries iterates to the greatest fixpoint: every function starts optimistic and only
// ever becomes more pessimistic, so the loop terminates. Functions are evaluated in bottom-up
// post-order and re-queued when a summary changes: along intra-package caller edges, and to every
// function that read the summary while its own was worked out (summaryRead).
func (st *state) computeSummaries(fns []*ssa.Function) {
	clear(st.sumReaders)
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
	queue := make([]*ssa.Function, len(order))
	copy(queue, order)
	for _, fn := range queue {
		inQueue[fn] = true
	}
	for len(queue) > 0 {
		fn := queue[0]
		queue = queue[1:]
		delete(inQueue, fn)
		st.sumFor = fn
		next := summarise(fn, st.buildGraph(fn), st)
		st.sumFor = nil
		if !sameSummary(st.sums[fn], next) {
			merged := mergePessimistic(st.sums[fn], next)
			if !sameSummary(st.sums[fn], merged) {
				st.sums[fn] = merged
				again := func(reader *ssa.Function) {
					if !inQueue[reader] && len(reader.Blocks) > 0 {
						inQueue[reader] = true
						queue = append(queue, reader)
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
	st.refreshGuardLocksets(fns)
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
	out.spawnParam = orInto(prev.spawnParam, next.spawnParam)
	out.syncCallParam = andInto(prev.syncCallParam, next.syncCallParam)
	out.crossesParam = orInto(prev.crossesParam, next.crossesParam)
	out.leakFree = orInto(prev.leakFree, next.leakFree)
	out.writeParam = orInto(prev.writeParam, next.writeParam)
	if prev.nonRegWriteParam != nil || next.nonRegWriteParam != nil {
		out.nonRegWriteParam = orInto(prev.nonRegWriteParam, next.nonRegWriteParam)
	}
	out.writeFree = orInto(prev.writeFree, next.writeFree)
	out.readParam = orInto(prev.readParam, next.readParam)
	out.readFree = orInto(prev.readFree, next.readFree)
	out.reflectParam = orInto(prev.reflectParam, next.reflectParam)
	out.reflectFree = orInto(prev.reflectFree, next.reflectFree)
	out.releaseParam = orInto(prev.releaseParam, next.releaseParam)
	out.releaseFree = orInto(prev.releaseFree, next.releaseFree)
	out.releasesGlobal = prev.releasesGlobal || next.releasesGlobal
	out.links = mergeLinks(prev.links, next.links)
	if anyTrue(prev.spawnParam) {
		if prev.waitParam == -1 {
			out.waitParam = -1
			out.waitKind &^= 3
		}
		if !prev.singleSpawn() {
			out.waitKind &^= waitSingleSpawn
		}
	}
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

type originSet struct {
	lo    uint64
	extra []uint64
}

func (o *originSet) set(idx int) bool {
	if idx < 0 {
		return false
	}
	if idx < 64 {
		bit := uint64(1) << uint(idx)
		if (o.lo & bit) != 0 {
			return false
		}
		o.lo |= bit
		return true
	}
	word := (idx - 64) / 64
	bit := uint64(1) << uint((idx-64)%64)
	for len(o.extra) <= word {
		o.extra = append(o.extra, 0)
	}
	if (o.extra[word] & bit) != 0 {
		return false
	}
	o.extra[word] |= bit
	return true
}

func (o originSet) has(idx int) bool {
	if idx < 0 {
		return false
	}
	if idx < 64 {
		return (o.lo & (uint64(1) << uint(idx))) != 0
	}
	word := (idx - 64) / 64
	if word >= len(o.extra) {
		return false
	}
	return (o.extra[word] & (uint64(1) << uint((idx-64)%64))) != 0
}

func (o originSet) isEmpty() bool {
	if o.lo != 0 {
		return false
	}
	for _, w := range o.extra {
		if w != 0 {
			return false
		}
	}
	return true
}

func (o originSet) unionWith(other originSet) (originSet, bool) {
	changed := (other.lo &^ o.lo) != 0
	o.lo |= other.lo
	if len(other.extra) > 0 {
		if len(o.extra) < len(other.extra) {
			cp := make([]uint64, len(other.extra))
			copy(cp, o.extra)
			o.extra = cp
		} else {
			o.extra = slices.Clone(o.extra)
		}
		for i, w := range other.extra {
			if (w &^ o.extra[i]) != 0 {
				changed = true
			}
			o.extra[i] |= w
		}
	}
	return o, changed
}

func isValueStructOrArray(t types.Type) bool {
	if t == nil {
		return false
	}
	switch t.Underlying().(type) {
	case *types.Struct, *types.Array:
		return true
	}
	return false
}

func isStringByteRuneCopy(dst, src types.Type) bool {
	if dst == nil || src == nil {
		return false
	}
	isStr := func(t types.Type) bool {
		b, ok := t.Underlying().(*types.Basic)
		return ok && b.Info()&types.IsString != 0
	}
	isByteOrRuneSlice := func(t types.Type) bool {
		sl, ok := t.Underlying().(*types.Slice)
		if !ok {
			return false
		}
		b, ok := sl.Elem().Underlying().(*types.Basic)
		return ok && (b.Kind() == types.Byte || b.Kind() == types.Rune)
	}
	return (isStr(dst) && isByteOrRuneSlice(src)) || (isByteOrRuneSlice(dst) && isStr(src))
}

// computeDirectWrites computes directional 2-level (d1, dPlus) write summaries for fn's
// parameters and free variables, eliminating symmetric Steensgaard pollution across unrelated
// closure captures, slice/struct containers, and value-copied structs.
func fieldVarOfFieldAddr(fa *ssa.FieldAddr) *types.Var {
	if fa == nil || fa.X == nil {
		return nil
	}
	_, s := derefNamedStruct(fa.X.Type())
	if s == nil || fa.Field < 0 || fa.Field >= s.NumFields() {
		return nil
	}
	return s.Field(fa.Field)
}

func calleeOriginPkgPath(fn *ssa.Function) string {
	if fn == nil {
		return ""
	}
	if fn.Pkg != nil && fn.Pkg.Pkg != nil {
		return fn.Pkg.Pkg.Path()
	}
	if orig := fn.Origin(); orig != nil {
		if orig.Pkg != nil && orig.Pkg.Pkg != nil {
			return orig.Pkg.Pkg.Path()
		}
		if orig.Object() != nil && orig.Object().Pkg() != nil {
			return orig.Object().Pkg().Path()
		}
	}
	if fn.Object() != nil && fn.Object().Pkg() != nil {
		return fn.Object().Pkg().Path()
	}
	return ""
}

func computeDirectWrites(fn *ssa.Function, st *state) ([]bool, []bool, []bool) {
	np := len(fn.Params)
	nf := len(fn.FreeVars)
	writeParam := make([]bool, np)
	nonRegWriteParam := make([]bool, np)
	writeFree := make([]bool, nf)
	if np+nf == 0 || len(fn.Blocks) == 0 {
		return writeParam, nonRegWriteParam, writeFree
	}

	trackable := func(v ssa.Value) bool {
		if v == nil {
			return false
		}
		if _, guarded := st.localGuards[v]; guarded {
			return false
		}
		switch x := v.(type) {
		case *ssa.Const, *ssa.Function, *ssa.Builtin, *ssa.Global:
			return false
		case *ssa.Parameter, *ssa.FreeVar, *ssa.Alloc:
			return !st.cls.Shareable(v.Type())
		case *ssa.MakeInterface:
			return (!st.cls.Shareable(x.Type()) && !st.isAutoSyncType(x.Type())) ||
				(!st.cls.Shareable(x.X.Type()) && !st.isAutoSyncType(x.X.Type()))
		default:
			return !st.cls.Shareable(v.Type()) && !st.isAutoSyncType(v.Type())
		}
	}

	d1 := map[ssa.Value]originSet{}
	dPlus := map[ssa.Value]originSet{}

	for i, p := range fn.Params {
		if !trackable(p) {
			continue
		}
		var o originSet
		o.set(i)
		if isValueStructOrArray(p.Type()) {
			dPlus[p] = o
		} else {
			d1[p] = o
			dPlus[p] = o
		}
	}
	for j, fv := range fn.FreeVars {
		if !trackable(fv) {
			continue
		}
		var o originSet
		o.set(np + j)
		if isValueStructOrArray(fv.Type()) {
			dPlus[fv] = o
		} else {
			d1[fv] = o
			dPlus[fv] = o
		}
	}

	addD1 := func(dst ssa.Value, bits originSet) bool {
		if bits.isEmpty() || !trackable(dst) {
			return false
		}
		next, ch := d1[dst].unionWith(bits)
		if ch {
			d1[dst] = next
		}
		return ch
	}
	addDPlus := func(dst ssa.Value, bits originSet) bool {
		if bits.isEmpty() || !trackable(dst) {
			return false
		}
		next, ch := dPlus[dst].unionWith(bits)
		if ch {
			dPlus[dst] = next
		}
		return ch
	}
	bothOf := func(v ssa.Value) originSet {
		res, _ := d1[v].unionWith(dPlus[v])
		return res
	}
	propSame := func(dst, src ssa.Value) bool {
		c1 := addD1(dst, d1[src])
		c2 := addDPlus(dst, dPlus[src])
		return c1 || c2
	}
	propBaseDPlus := func(addr ssa.Value, bits originSet) bool {
		if bits.isEmpty() {
			return false
		}
		changed := false
		cur := addr
		for cur != nil {
			if addDPlus(cur, bits) {
				changed = true
			}
			switch x := cur.(type) {
			case *ssa.FieldAddr:
				cur = x.X
			case *ssa.IndexAddr:
				cur = x.X
			case *ssa.Slice:
				cur = x.X
			case *ssa.ChangeType:
				cur = x.X
			default:
				cur = nil
			}
		}
		return changed
	}

	for changed := true; changed; {
		changed = false
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				switch x := ins.(type) {
				case *ssa.Phi:
					for _, e := range x.Edges {
						if propSame(x, e) {
							changed = true
						}
					}
				case *ssa.FieldAddr:
					if st.autoGuardsVerified {
						if sf := fieldVarOfFieldAddr(x); sf != nil && st.autoGuarded[sf.Origin()] != nil {
							continue
						}
					}
					if propSame(x, x.X) {
						changed = true
					}
				case *ssa.IndexAddr:
					if propSame(x, x.X) {
						changed = true
					}
				case *ssa.Field:
					if isValueStructOrArray(x.Type()) {
						if addDPlus(x, bothOf(x.X)) {
							changed = true
						}
					} else {
						if addD1(x, bothOf(x.X)) {
							changed = true
						}
						if addDPlus(x, dPlus[x.X]) {
							changed = true
						}
					}
				case *ssa.Index:
					if isValueStructOrArray(x.Type()) {
						if addDPlus(x, bothOf(x.X)) {
							changed = true
						}
					} else {
						if addD1(x, bothOf(x.X)) {
							changed = true
						}
						if addDPlus(x, dPlus[x.X]) {
							changed = true
						}
					}
				case *ssa.Slice:
					if propSame(x, x.X) {
						changed = true
					}
				case *ssa.ChangeType:
					if propSame(x, x.X) {
						changed = true
					}
				case *ssa.SliceToArrayPointer:
					if propSame(x, x.X) {
						changed = true
					}
				case *ssa.Range:
					if propSame(x, x.X) {
						changed = true
					}
				case *ssa.MakeInterface:
					if propSame(x, x.X) {
						changed = true
					}
				case *ssa.ChangeInterface:
					if propSame(x, x.X) {
						changed = true
					}
				case *ssa.TypeAssert:
					if x.CommaOk {
						if addD1(x, d1[x.X]) {
							changed = true
						}
						if addDPlus(x, dPlus[x.X]) {
							changed = true
						}
					} else if isValueStructOrArray(x.Type()) {
						if addDPlus(x, bothOf(x.X)) {
							changed = true
						}
					} else if propSame(x, x.X) {
						changed = true
					}
				case *ssa.Convert:
					if !isStringByteRuneCopy(x.Type(), x.X.Type()) {
						if propSame(x, x.X) {
							changed = true
						}
					}
				case *ssa.MultiConvert:
					if !isStringByteRuneCopy(x.Type(), x.X.Type()) {
						if propSame(x, x.X) {
							changed = true
						}
					}
				case *ssa.Extract:
					if c, ok := x.Tuple.(*ssa.Call); ok && !c.Common().IsInvoke() && c.Common().StaticCallee() != nil {
						continue
					}
					switch tup := x.Tuple.(type) {
					case *ssa.Lookup, *ssa.Next:
						if isValueStructOrArray(x.Type()) {
							if addDPlus(x, bothOf(tup)) {
								changed = true
							}
						} else {
							if addD1(x, bothOf(tup)) {
								changed = true
							}
							if addDPlus(x, dPlus[tup]) {
								changed = true
							}
						}
					case *ssa.TypeAssert:
						if isValueStructOrArray(x.Type()) {
							if addDPlus(x, bothOf(tup)) {
								changed = true
							}
						} else if propSame(x, tup) {
							changed = true
						}
					default:
						if propSame(x, x.Tuple) {
							changed = true
						}
					}
				case *ssa.UnOp:
					if x.Op == token.MUL {
						if _, guarded := st.slotOf(x.X); !guarded {
							if isValueStructOrArray(x.Type()) {
								if addDPlus(x, bothOf(x.X)) {
									changed = true
								}
							} else {
								if addD1(x, bothOf(x.X)) {
									changed = true
								}
								if addDPlus(x, dPlus[x.X]) {
									changed = true
								}
							}
						}
					}
				case *ssa.Lookup:
					if _, guarded := st.slotOf(x.X); !guarded {
						if x.CommaOk {
							if propSame(x, x.X) {
								changed = true
							}
						} else if isValueStructOrArray(x.Type()) {
							if addDPlus(x, bothOf(x.X)) {
								changed = true
							}
						} else {
							if addD1(x, bothOf(x.X)) {
								changed = true
							}
							if addDPlus(x, dPlus[x.X]) {
								changed = true
							}
						}
					}
				case *ssa.Next:
					if propSame(x, x.Iter) {
						changed = true
					}
				case *ssa.Store:
					if trackable(x.Val) {
						if propBaseDPlus(x.Addr, bothOf(x.Val)) {
							changed = true
						}
					}
				case *ssa.MapUpdate:
					for _, mv := range []ssa.Value{x.Key, x.Value} {
						if trackable(mv) {
							if propBaseDPlus(x.Map, bothOf(mv)) {
								changed = true
							}
						}
					}
				case *ssa.MakeClosure:
					mcFn, _ := x.Fn.(*ssa.Function)
					if mcFn == nil {
						for _, bind := range x.Bindings {
							if addDPlus(x, bothOf(bind)) {
								changed = true
							}
						}
					} else {
						cs := st.summary(mcFn)
						for j, bind := range x.Bindings {
							if cs.writesFree(j) {
								if addDPlus(x, bothOf(bind)) {
									changed = true
								}
							}
						}
					}
				case *ssa.Call:
					if propCallDirectFlow(x, &x.Call, x, st, dPlus, addD1, addDPlus, bothOf, propSame, propBaseDPlus) {
						changed = true
					}
				case *ssa.Defer:
					if propCallDirectFlow(x, &x.Call, nil, st, dPlus, addD1, addDPlus, bothOf, propSame, propBaseDPlus) {
						changed = true
					}
				}
			}
		}
	}

	var written originSet
	var writtenNonReg originSet
	markVal := func(v ssa.Value, deep bool) {
		if v == nil {
			return
		}
		if _, guarded := st.slotOf(v); guarded {
			return
		}
		if deep {
			written, _ = written.unionWith(bothOf(v))
			writtenNonReg, _ = writtenNonReg.unionWith(bothOf(v))
			return
		}
		bits := d1[v]
		if bits.isEmpty() {
			cur := v
			for cur != nil && bits.isEmpty() {
				if _, guarded := st.slotOf(cur); guarded {
					return
				}
				switch x := cur.(type) {
				case *ssa.FieldAddr:
					cur = x.X
				case *ssa.IndexAddr:
					cur = x.X
				default:
					cur = nil
				}
				if cur != nil {
					bits = d1[cur]
				}
			}
		}
		written, _ = written.unionWith(bits)
		writtenNonReg, _ = writtenNonReg.unionWith(bits)
	}
	markCallArg := func(v ssa.Value, deep bool) {
		if v == nil || st.cls.Shareable(v.Type()) || st.isAutoSyncType(v.Type()) {
			return
		}
		markVal(v, deep)
	}
	markCallArgRegOnly := func(v ssa.Value) {
		if v == nil || st.cls.Shareable(v.Type()) || st.isAutoSyncType(v.Type()) {
			return
		}
		if _, guarded := st.slotOf(v); guarded {
			return
		}
		written, _ = written.unionWith(bothOf(v))
	}

	markInteriorBases := func(v ssa.Value, nonReg bool) {
		if v == nil {
			return
		}
		seen := map[ssa.Value]bool{}
		var walk func(cur ssa.Value, sawUntrackedInterior bool)
		walk = func(cur ssa.Value, sawUntrackedInterior bool) {
			if cur == nil || seen[cur] {
				return
			}
			seen[cur] = true
			if _, guarded := st.slotOf(cur); guarded {
				return
			}
			if sawUntrackedInterior {
				if bits := d1[cur]; !bits.isEmpty() {
					written, _ = written.unionWith(bits)
					if nonReg {
						writtenNonReg, _ = writtenNonReg.unionWith(bits)
					}
					return
				}
			}
			switch x := cur.(type) {
			case *ssa.FieldAddr:
				untracked := st.cls.Shareable(x.Type()) || st.isAutoSyncType(x.Type())
				walk(x.X, sawUntrackedInterior || untracked)
			case *ssa.IndexAddr:
				untracked := st.cls.Shareable(x.Type()) || st.isAutoSyncType(x.Type())
				walk(x.X, sawUntrackedInterior || untracked)
			case *ssa.ChangeType:
				walk(x.X, sawUntrackedInterior)
			case *ssa.MakeInterface:
				walk(x.X, sawUntrackedInterior)
			case *ssa.ChangeInterface:
				walk(x.X, sawUntrackedInterior)
			case *ssa.Phi:
				for _, edge := range x.Edges {
					walk(edge, sawUntrackedInterior)
				}
			case *ssa.UnOp:
				if x.Op == token.MUL {
					if a, ok := x.X.(*ssa.Alloc); ok && a.Referrers() != nil {
						for _, r := range *a.Referrers() {
							if stIns, isStore := r.(*ssa.Store); isStore && stIns.Addr == a {
								walk(stIns.Val, sawUntrackedInterior)
							}
						}
					}
				}
			}
		}
		walk(v, false)
	}
	markInterior := func(v ssa.Value) {
		markInteriorBases(v, true)
	}
	markInteriorRegOnly := func(v ssa.Value) {
		markInteriorBases(v, false)
	}

	recvWriteOnceInit := st.isMutexWriteOnceInitMethod(fn)

	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			if w, ok := writeOf(ins); ok {
				if recvWriteOnceInit {
					if fa, isFA := w.addr.(*ssa.FieldAddr); isFA && len(fn.Params) > 0 && fa.X == fn.Params[0] {
						continue
					}
				}
				markVal(w.addr, false)
			}
			switch x := ins.(type) {
			case *ssa.Go:
				cc := x.Common()
				callee := cc.StaticCallee()
				var gSum *summary
				if callee != nil && !cc.IsInvoke() {
					gSum = st.summary(callee)
				}
				for i, a := range cc.Args {
					if gSum == nil || gSum.writes(i) {
						markCallArg(a, true)
						if callee == nil || !isEncapsulatedMethodRecvCall(st, callee, i, a) {
							markInterior(a)
						}
					}
				}
				markCallArg(cc.Value, true)
			case *ssa.Call:
				collectCallWrites(fn, x, &x.Call, st, markCallArg, markCallArgRegOnly, markInterior, markInteriorRegOnly)
			case *ssa.Defer:
				collectCallWrites(fn, x, &x.Call, st, markCallArg, markCallArgRegOnly, markInterior, markInteriorRegOnly)
			}
		}
	}

	for i := range np {
		writeParam[i] = written.has(i)
		nonRegWriteParam[i] = writtenNonReg.has(i)
	}
	for j := range nf {
		writeFree[j] = written.has(np + j)
	}
	return writeParam, nonRegWriteParam, writeFree
}

// isMutexWriteOnceInitMethod reports whether fn is an unexported mutex-serialized write-once lazy
// initializer on *T (such as (*Client).ensureClient):
//  1. T is a struct declared in this package with a value sync.Mutex/sync.RWMutex field mu and no
//     struct-type conversions.
//  2. Every write in fn is a Store to an unexported non-embedded field &recv.f dominated by
//     recv.mu.Lock() (in lockWrite mode) AND reachable only along the nil/false branch of an
//     early-return check on one of the written fields (`if recv.g != nil { return ... }`) also
//     evaluated while holding recv.mu in lockWrite mode.
//  3. Across the entire package, every store to any field written by fn is either pre-publication
//     on a fresh struct allocation or holds that receiver's mu in lockWrite mode.
func (st *state) isMutexWriteOnceInitMethod(fn *ssa.Function) bool {
	if fn == nil || fn.Synthetic != "" || fn.Parent() != nil || len(fn.Blocks) == 0 || len(fn.Params) == 0 {
		return false
	}
	if cached, ok := st.writeOnceInit[fn]; ok {
		return cached
	}
	if st.writeOnceInit == nil {
		st.writeOnceInit = map[*ssa.Function]bool{}
	}
	res := st.computeMutexWriteOnceInitMethod(fn)
	st.writeOnceInit[fn] = res
	return res
}

func (st *state) computeMutexWriteOnceInitMethod(fn *ssa.Function) bool {
	if token.IsExported(fn.Name()) || fn.Signature == nil || fn.Signature.Recv() == nil {
		return false
	}
	if st.pass == nil || st.pass.Pkg == nil || st.contracts == nil || len(st.allFns) == 0 {
		return false
	}
	recv := fn.Params[0]
	named, s := derefNamedStruct(recv.Type())
	if named == nil || s == nil || named.Origin().Obj() == nil || named.Origin().Obj().Pkg() != st.pass.Pkg {
		return false
	}
	if len(st.contracts.structConv[types.TypeString(named.Origin(), nil)]) > 0 {
		return false
	}
	var muIdxs []int
	for i := range s.NumFields() {
		sf := s.Field(i)
		if !sf.Exported() && !sf.Embedded() && isSyncMutexType(sf.Type()) {
			muIdxs = append(muIdxs, i)
		}
	}
	if len(muIdxs) == 0 {
		return false
	}

	writtenFields := map[*types.Var]bool{}
	var storeInstrs []*ssa.Store
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			if _, isGo := ins.(*ssa.Go); isGo {
				return false
			}
			w, ok := writeOf(ins)
			if !ok {
				continue
			}
			stIns, isStore := ins.(*ssa.Store)
			if !isStore {
				return false
			}
			fa, isFA := w.addr.(*ssa.FieldAddr)
			if !isFA || fa.X != recv || fa.Field < 0 || fa.Field >= s.NumFields() {
				return false
			}
			sf := s.Field(fa.Field)
			if sf.Exported() || sf.Embedded() || isSyncMutexType(sf.Type()) {
				return false
			}
			writtenFields[sf.Origin()] = true
			storeInstrs = append(storeInstrs, stIns)
		}
	}
	if len(storeInstrs) == 0 {
		return false
	}

	gs := st.ensureGuardSummaries(st.allFns)
	fnBefore := st.locksOf(gs, fn)
	if fnBefore == nil {
		return false
	}
	recvPath, ok := pathOf(recv)
	if !ok {
		return false
	}

	scanFns := st.allFns
	if st.ssa != nil && st.ssa.Pkg != nil {
		if pkgInit := st.ssa.Pkg.Func("init"); pkgInit != nil && !slices.Contains(scanFns, pkgInit) {
			scanFns = append(append([]*ssa.Function(nil), scanFns...), pkgInit)
		}
	}

	for _, muIdx := range muIdxs {
		wantLock := guardPath{root: recvPath.root, steps: recvPath.steps + "." + strconv.Itoa(muIdx)}
		allStoresLocked := true
		for _, stIns := range storeInstrs {
			at, reach := fnBefore[stIns]
			if !reach {
				continue
			}
			if at[wantLock] < lockWrite {
				allStoresLocked = false
				break
			}
		}
		if !allStoresLocked {
			continue
		}
		if !hasLockedMonotonicFieldGuard(fn, recv, s, writtenFields, wantLock, fnBefore, storeInstrs) {
			continue
		}
		if !st.allPackageFieldStoresHoldMutex(scanFns, writtenFields, muIdx, gs) {
			continue
		}
		return true
	}
	return false
}

func hasLockedMonotonicFieldGuard(
	fn *ssa.Function,
	recv ssa.Value,
	s *types.Struct,
	writtenFields map[*types.Var]bool,
	wantLock guardPath,
	fnBefore map[ssa.Instruction]lockset,
	storeInstrs []*ssa.Store,
) bool {
	for _, b := range fn.Blocks {
		if len(b.Instrs) == 0 || len(b.Succs) != 2 {
			continue
		}
		br, ok := b.Instrs[len(b.Instrs)-1].(*ssa.If)
		if !ok {
			continue
		}
		at, reach := fnBefore[br]
		if !reach || at[wantLock] < lockWrite {
			continue
		}
		uninitSucc := lockedFieldUninitSuccIdx(br.Cond, recv, s, writtenFields)
		if uninitSucc < 0 {
			continue
		}
		initSucc := b.Succs[1-uninitSucc]
		if !blockAlwaysReturnsWithoutStore(initSucc, storeInstrs, map[*ssa.BasicBlock]bool{}) {
			continue
		}
		// Every store in fn must be unreachable from entry without passing through b -> b.Succs[uninitSucc].
		allGuarded := true
		for _, stIns := range storeInstrs {
			if blockReachableAvoidingEdge(fn.Blocks[0], stIns.Block(), b, b.Succs[uninitSucc]) {
				allGuarded = false
				break
			}
		}
		if allGuarded {
			return true
		}
	}
	return false
}

func lockedFieldUninitSuccIdx(cond ssa.Value, recv ssa.Value, s *types.Struct, writtenFields map[*types.Var]bool) int {
	base, neg := unwrapBoolCond(cond)
	isWrittenRecvFieldLoad := func(v ssa.Value) bool {
		load, ok := v.(*ssa.UnOp)
		if !ok || load.Op != token.MUL {
			return false
		}
		fa, ok := load.X.(*ssa.FieldAddr)
		if !ok || fa.X != recv || fa.Field < 0 || fa.Field >= s.NumFields() {
			return false
		}
		return writtenFields[s.Field(fa.Field).Origin()]
	}
	if isWrittenRecvFieldLoad(base) {
		// `if recv.inited { return }` -> true (0) is initialized, false (1) is uninitialized.
		if neg {
			return 0
		}
		return 1
	}
	bin, ok := base.(*ssa.BinOp)
	if !ok || (bin.Op != token.EQL && bin.Op != token.NEQ) {
		return -1
	}
	var other ssa.Value
	if isWrittenRecvFieldLoad(bin.X) {
		other = bin.Y
	} else if isWrittenRecvFieldLoad(bin.Y) {
		other = bin.X
	} else {
		return -1
	}
	c, ok := other.(*ssa.Const)
	if !ok || !c.IsNil() {
		return -1
	}
	// `bin` compares recv.f with nil.
	uninitWhenTrue := bin.Op == token.EQL
	if neg {
		uninitWhenTrue = !uninitWhenTrue
	}
	if uninitWhenTrue {
		return 0
	}
	return 1
}

func blockAlwaysReturnsWithoutStore(b *ssa.BasicBlock, storeInstrs []*ssa.Store, seen map[*ssa.BasicBlock]bool) bool {
	if b == nil {
		return false
	}
	if seen[b] {
		return false
	}
	seen[b] = true
	for _, stIns := range storeInstrs {
		if stIns.Block() == b {
			return false
		}
	}
	if len(b.Instrs) == 0 {
		return false
	}
	switch b.Instrs[len(b.Instrs)-1].(type) {
	case *ssa.Return:
		return true
	case *ssa.Jump, *ssa.If:
		if len(b.Succs) == 0 {
			return false
		}
		for _, succ := range b.Succs {
			if !blockAlwaysReturnsWithoutStore(succ, storeInstrs, seen) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func blockReachableAvoidingEdge(entry, target, guardBlk, requiredSucc *ssa.BasicBlock) bool {
	visited := map[*ssa.BasicBlock]bool{}
	var dfs func(cur *ssa.BasicBlock) bool
	dfs = func(cur *ssa.BasicBlock) bool {
		if cur == target {
			return true
		}
		if visited[cur] {
			return false
		}
		visited[cur] = true
		for _, succ := range cur.Succs {
			if cur == guardBlk && succ == requiredSucc {
				continue
			}
			if dfs(succ) {
				return true
			}
		}
		return false
	}
	return dfs(entry)
}

func (st *state) allPackageFieldStoresHoldMutex(scanFns []*ssa.Function, fields map[*types.Var]bool, muIdx int, gs *guardState) bool {
	muStep := "." + strconv.Itoa(muIdx)
	for _, fn := range scanFns {
		if len(fn.Blocks) == 0 {
			continue
		}
		var fnBefore map[ssa.Instruction]lockset
		for _, b := range fn.Blocks {
			for _, ins := range b.Instrs {
				stIns, ok := ins.(*ssa.Store)
				if !ok {
					continue
				}
				fa, ok := stIns.Addr.(*ssa.FieldAddr)
				if !ok {
					continue
				}
				_, s := derefNamedStruct(fa.X.Type())
				if s == nil || fa.Field < 0 || fa.Field >= s.NumFields() {
					continue
				}
				if !fields[s.Field(fa.Field).Origin()] {
					continue
				}
				if st.autoPrePub(fn, stIns, fa.X) {
					continue
				}
				bp, ok := pathOf(fa.X)
				if !ok {
					return false
				}
				if fnBefore == nil {
					fnBefore = st.locksOf(gs, fn)
				}
				at, reach := fnBefore[stIns]
				if !reach {
					continue
				}
				if at[guardPath{root: bp.root, steps: bp.steps + muStep}] < lockWrite {
					return false
				}
			}
		}
	}
	return true
}

func propCallDirectFlow(
	ins ssa.Instruction,
	cc *ssa.CallCommon,
	result ssa.Value,
	st *state,
	dPlus map[ssa.Value]originSet,
	addD1 func(ssa.Value, originSet) bool,
	addDPlus func(ssa.Value, originSet) bool,
	bothOf func(ssa.Value) originSet,
	propSame func(ssa.Value, ssa.Value) bool,
	propBaseDPlus func(ssa.Value, originSet) bool,
) bool {
	if cc.IsInvoke() {
		return false
	}
	if b, ok := cc.Value.(*ssa.Builtin); ok {
		changed := false
		switch b.Name() {
		case "append":
			if result != nil && len(cc.Args) >= 1 {
				if propSame(result, cc.Args[0]) {
					changed = true
				}
				if len(cc.Args) == 2 && !st.cls.Shareable(elemType(cc.Args[0].Type())) && !st.isAutoSyncType(elemType(cc.Args[0].Type())) {
					if addDPlus(result, bothOf(cc.Args[1])) {
						changed = true
					}
				}
			}
		case "copy":
			if len(cc.Args) == 2 && !st.cls.Shareable(elemType(cc.Args[0].Type())) && !st.isAutoSyncType(elemType(cc.Args[0].Type())) {
				if propBaseDPlus(cc.Args[0], bothOf(cc.Args[1])) {
					changed = true
				}
			}
		case "ssa:wrapnilchk":
			if result != nil && len(cc.Args) > 0 {
				if propSame(result, cc.Args[0]) {
					changed = true
				}
			}
		}
		return changed
	}
	callee := cc.StaticCallee()
	if callee == nil {
		return false
	}
	if isCapBorrowHelper(callee) && result != nil && len(cc.Args) > 0 {
		return propSame(result, cc.Args[0])
	}
	if isStdlibCloneCall(callee, cc) {
		if result != nil && !isShareableStdlibCloneCall(st, callee, cc) {
			return addDPlus(result, bothOf(cc.Args[0]))
		}
		return false
	}
	sum := st.summary(callee)
	if len(sum.links) == 0 {
		return false
	}
	spawned := -1
	if sp, ok := spawnOf(ins); ok && sp.via != "" {
		spawned = sp.arg
	}
	nArgs := len(cc.Args)
	nTotal := nArgs + cc.Signature().Results().Len()
	valAt := func(pos int) ssa.Value {
		if pos == spawned || pos < 0 || pos >= nTotal || (pos < nArgs && sum.spawns(pos)) {
			return nil
		}
		if pos < nArgs {
			return cc.Args[pos]
		}
		if result == nil {
			return nil
		}
		if cc.Signature().Results().Len() > 1 {
			return extractOfResult(result, pos-nArgs)
		}
		return result
	}
	changed := false
	for _, l := range sum.links {
		va, vb := valAt(l.A), valAt(l.B)
		if va == nil || vb == nil {
			continue
		}
		switch {
		case l.A < nArgs && l.B >= nArgs:
			// Argument linked into result (e.g. s.clone(), s.First(), append-like wrapper).
			srcA := bothOf(va)
			if l.DepthA >= 1 {
				srcA = dPlus[va]
			}
			if l.DepthB >= 1 || isValueStructOrArray(vb.Type()) {
				if addDPlus(vb, srcA) {
					changed = true
				}
			} else {
				if addD1(vb, srcA) {
					changed = true
				}
				if addDPlus(vb, srcA) {
					changed = true
				}
			}
		case l.A < nArgs && l.B < nArgs:
			if l.DepthA == 0 && l.DepthB == 0 {
				if propSame(va, vb) {
					changed = true
				}
				if propSame(vb, va) {
					changed = true
				}
			} else {
				srcB := bothOf(vb)
				if l.DepthB >= 1 {
					srcB = dPlus[vb]
				}
				srcA := bothOf(va)
				if l.DepthA >= 1 {
					srcA = dPlus[va]
				}
				if l.DepthA >= 1 {
					if propBaseDPlus(va, srcB) {
						changed = true
					}
				} else {
					if addD1(va, srcB) {
						changed = true
					}
					if addDPlus(va, srcB) {
						changed = true
					}
				}
				if l.DepthB >= 1 {
					if propBaseDPlus(vb, srcA) {
						changed = true
					}
				} else {
					if addD1(vb, srcA) {
						changed = true
					}
					if addDPlus(vb, srcA) {
						changed = true
					}
				}
			}
		case l.A >= nArgs && l.B >= nArgs:
			if propSame(va, vb) {
				changed = true
			}
			if propSame(vb, va) {
				changed = true
			}
		}
	}
	return changed
}

func collectCallWrites(
	caller *ssa.Function,
	ins ssa.Instruction,
	cc *ssa.CallCommon,
	st *state,
	markVal func(ssa.Value, bool),
	markValRegOnly func(ssa.Value),
	markInterior func(ssa.Value),
	markInteriorRegOnly func(ssa.Value),
) {
	if _, isBuiltin := cc.Value.(*ssa.Builtin); isBuiltin {
		return
	}
	if cc.IsInvoke() {
		// Try resolving concrete receiver types first (either in-function or closed struct field).
		if methodSums, resolved := st.resolveInvokeMethodSummaries(caller, cc); resolved {
			for _, ms := range methodSums {
				if ms.writes(0) {
					markVal(cc.Value, true)
				}
				for i, a := range cc.Args {
					if ms.writes(i + 1) {
						markVal(a, true)
						markInterior(a)
					}
				}
			}
			return
		}
		rc, hasContract, cut := st.resolveCallContractCut(caller, cc)
		_ = cut
		markVal(cc.Value, true)
		if !hasContract || !rc.suppressWrite {
			for _, a := range cc.Args {
				markVal(a, true)
				markInterior(a)
			}
		}
		return
	}
	callee := cc.StaticCallee()
	if callee == nil {
		if mc := rangeOverFuncClosure(cc); mc != nil {
			if mcFn, ok := mc.Fn.(*ssa.Function); ok && mcFn != nil {
				ys := st.summary(mcFn)
				for j, b := range mc.Bindings {
					if ys.writesFree(j) {
						markVal(b, true)
					}
				}
			}
			markVal(cc.Value, true)
			return
		}
		targets, rest := callTargets(cc.Value)
		if len(targets) == 0 && len(rest) == 1 && rest[0] == cc.Value {
			if fvTargets, ok := st.resolveFreeVarCallables(cc.Value); ok {
				targets = fvTargets
				rest = nil
			}
		}
		if len(rest) > 0 || len(targets) == 0 {
			if known, all := st.calledFunctions(caller, cc.Value); all {
				targets = make([]callTarget, len(known))
				for k, kf := range known {
					targets[k] = callTarget{fn: kf.fn, mc: kf.mc}
				}
				rest = nil
			}
		}
		if len(rest) == 0 && len(targets) > 0 {
			writesCalledVal := false
			for _, t := range targets {
				ts := st.summary(t.fn)
				if mfn, recv := methodValue(t); mfn != nil {
					ms := st.summary(mfn)
					if ms.writes(0) {
						writesCalledVal = true
						if t.mc != nil && t.mc.Parent() == caller {
							markVal(recv, true)
							if !isEncapsulatedMethodRecvCall(st, mfn, 0, recv) {
								markInterior(recv)
							}
						}
					}
					for i, a := range cc.Args {
						if ms.writes(i + 1) {
							markVal(a, true)
							markInterior(a)
						}
					}
					continue
				}
				if t.mc != nil {
					for j, b := range t.mc.Bindings {
						if ts.writesFree(j) {
							writesCalledVal = true
							if t.mc.Parent() == caller {
								markVal(b, true)
							}
						}
					}
				}
				for i, a := range cc.Args {
					if ts.writes(i) {
						markVal(a, true)
						if !isEncapsulatedMethodRecvCall(st, t.fn, i, a) {
							markInterior(a)
						}
					}
				}
			}
			if writesCalledVal {
				markVal(cc.Value, true)
			}
			return
		}
		if fTargets, ok := st.resolveLoadedFieldCallables(cc.Value); ok {
			for _, tfn := range fTargets {
				ts := st.summary(tfn)
				for i, a := range cc.Args {
					if ts.writes(i) {
						markVal(a, true)
						if !isEncapsulatedMethodRecvCall(st, tfn, i, a) {
							markInterior(a)
						}
					}
				}
			}
			return
		}
		rc, hasContract, cut := st.resolveCallContractCut(caller, cc)
		_ = cut
		if !hasContract || !rc.suppressWrite {
			for _, a := range cc.Args {
				markVal(a, true)
				markInterior(a)
			}
		}
		markVal(cc.Value, true)
		return
	}
	if isCapMove(callee) || isCapBorrowHelper(callee) || isStdlibCloneCall(callee, cc) {
		return
	}
	rc, hasContract, cut := st.resolveCallContractCut(caller, cc)
	_ = cut
	if hasContract && rc.suppressWrite {
		return
	}
	spawned := -1
	isHTTPReg := false
	if sp, ok := spawnOf(ins); ok && sp.via != "" {
		spawned = sp.arg
		isHTTPReg = sp.Repeated && strings.Contains(sp.via, "net/http.")
	}
	sum := st.summary(callee)
	if fname := calleeFullName(callee); formatCallees[fname] {
		for i, a := range cc.Args {
			if i == spawned || sum.spawns(i) {
				markVal(a, true)
				continue
			}
			if !sum.writes(i) {
				continue
			}
			if i == 0 && strings.HasPrefix(fname, "fmt.Append") {
				markVal(a, true)
				markInterior(a)
				continue
			}
			for _, op := range formatOperands(a, ins) {
				if typeCallsFormatMethod(op.Type(), map[types.Type]bool{}) {
					markVal(op, true)
				}
			}
		}
		return
	}
	for i, a := range cc.Args {
		if i == spawned {
			if isHTTPReg {
				markValRegOnly(a)
			} else {
				markVal(a, true)
			}
			continue
		}
		encapRecv := isEncapsulatedMethodRecvCall(st, callee, i, a)
		if sum.spawns(i) || sum.writesNonReg(i) {
			markVal(a, true)
			if !encapRecv {
				markInterior(a)
			}
		} else if sum.writes(i) {
			markValRegOnly(a)
			if !encapRecv {
				markInteriorRegOnly(a)
			}
		}
	}
}

// inferSpawnerWait detects wrapper spawners such as SafeGoWG(ctx, wg, name, fn) that take a
// *sync.WaitGroup (waitKind=1) or *errgroup.Group (waitKind=2) parameter w and run every spawned
// goroutine on w!=nil paths under w's Wait() join contract.
func inferSpawnerWait(fn *ssa.Function, s *summary, st *state) (int, uint8) {
	if !anyTrue(s.spawnParam) || len(fn.Blocks) == 0 {
		return -1, 0
	}
	for wIdx, wp := range fn.Params {
		wk := waitGroupParamKind(wp.Type())
		if wk == 0 {
			continue
		}
		nilBlocks := nilGuardedBlocks(fn, wp)
		joinedSpawns := 0
		allJoined := true
		for _, b := range fn.Blocks {
			if nilBlocks[b.Index] {
				continue
			}
			for _, ins := range b.Instrs {
				switch x := ins.(type) {
				case *ssa.Go:
					allJoined = false
				case *ssa.Call:
					if sp, ok := spawnOf(x); ok && sp.via != "" {
						if isDirectGroupSpawnOn(x, wp, wk) {
							joinedSpawns++
						} else {
							allJoined = false
						}
						continue
					}
					if callee := x.Call.StaticCallee(); callee != nil && !x.Call.IsInvoke() {
						cs := st.summary(callee)
						if anyTrue(cs.spawnParam) {
							if cs.waitParam >= 0 && cs.waitParam < len(x.Call.Args) && cs.waitGroupKind() == wk && x.Call.Args[cs.waitParam] == wp {
								joinedSpawns++
							} else {
								allJoined = false
							}
						}
					}
				}
			}
			if !allJoined {
				break
			}
		}
		if allJoined && joinedSpawns > 0 {
			return wIdx, wk
		}
	}
	return -1, 0
}

// inferSingleSpawn reports whether fn starts each of its spawned callback parameters at most once
// per call to fn (never in a loop, never twice on one path, and never via a repeated spawner).
func inferSingleSpawn(fn *ssa.Function, s *summary, st *state) bool {
	if len(fn.Blocks) == 0 || !anyTrue(s.spawnParam) {
		return false
	}
	var sites []ssa.Instruction
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			switch x := ins.(type) {
			case *ssa.Go:
				sites = append(sites, x)
			case *ssa.Call:
				if sp, ok := spawnOf(x); ok && sp.via != "" {
					if sp.Repeated {
						return false
					}
					sites = append(sites, x)
					continue
				}
				if callee := x.Call.StaticCallee(); callee != nil && !x.Call.IsInvoke() {
					cs := st.summary(callee)
					if anyTrue(cs.spawnParam) {
						if !cs.singleSpawn() {
							return false
						}
						sites = append(sites, x)
					}
				}
			}
		}
	}
	if len(sites) == 0 {
		return false
	}
	for _, a := range sites {
		after := ssautil.ReachableAfter(a)
		for _, b := range sites {
			if after(b) {
				return false
			}
		}
	}
	isSite := func(ins ssa.Instruction) bool {
		return slices.Contains(sites, ins)
	}
	for cbIdx, isSp := range s.spawnParam {
		if !isSp {
			continue
		}
		if cbIdx >= len(fn.Params) || !paramSpawnedAtMostOnce(fn.Params[cbIdx], isSite, st) {
			return false
		}
	}
	return true
}

func paramSpawnedAtMostOnce(param *ssa.Parameter, isSite func(ssa.Instruction) bool, st *state) bool {
	if param.Referrers() == nil {
		return false
	}
	if cell := singleStoreValueCell(param.Parent(), param); cell != nil {
		return cellSpawnedAtMostOnce(cell, param, isSite, st)
	}
	return valSpawnedAtMostOnce(param, isSite, st)
}

func singleStoreValueCell(fn *ssa.Function, v ssa.Value) *ssa.Alloc {
	if fn == nil || v == nil || v.Referrers() == nil {
		return nil
	}
	var store *ssa.Store
	for _, r := range *v.Referrers() {
		switch x := r.(type) {
		case *ssa.DebugRef:
		case *ssa.Store:
			if store != nil || x.Val != v {
				return nil
			}
			store = x
		default:
			return nil
		}
	}
	if store == nil {
		return nil
	}
	alloc, ok := store.Addr.(*ssa.Alloc)
	if !ok || alloc.Parent() != fn || alloc.Referrers() == nil {
		return nil
	}
	for _, r := range *alloc.Referrers() {
		if r == store {
			continue
		}
		switch x := r.(type) {
		case *ssa.DebugRef:
		case *ssa.UnOp:
			if x.Op != token.MUL || x.X != alloc {
				return nil
			}
		case *ssa.MakeClosure:
			found := false
			for _, b := range x.Bindings {
				if b == alloc {
					found = true
					break
				}
			}
			if !found {
				return nil
			}
		default:
			return nil
		}
	}
	return alloc
}

func cellSpawnedAtMostOnce(cell *ssa.Alloc, initVal ssa.Value, isSite func(ssa.Instruction) bool, st *state) bool {
	sawUse := false
	for _, r := range *cell.Referrers() {
		switch x := r.(type) {
		case *ssa.DebugRef:
		case *ssa.Store:
			if x.Addr != cell || x.Val != initVal {
				return false
			}
		case *ssa.UnOp:
			if x.Op != token.MUL || x.X != cell || !valSpawnedAtMostOnce(x, isSite, st) {
				return false
			}
			sawUse = true
		case *ssa.MakeClosure:
			if !singleSpawnClosureOK(x, cell, true, isSite, st) {
				return false
			}
			sawUse = true
		default:
			return false
		}
	}
	return sawUse
}

func valSpawnedAtMostOnce(val ssa.Value, isSite func(ssa.Instruction) bool, st *state) bool {
	if val.Referrers() == nil {
		return false
	}
	for _, r := range *val.Referrers() {
		switch x := r.(type) {
		case *ssa.DebugRef:
		case *ssa.BinOp:
			if x.Op != token.EQL && x.Op != token.NEQ {
				return false
			}
		case *ssa.Go:
			if !isSite(x) {
				return false
			}
			if x.Call.Value == val {
				if usedAsArg(x, val, -1) {
					return false
				}
				continue
			}
			callee := x.Call.StaticCallee()
			if callee == nil || x.Call.IsInvoke() {
				return false
			}
			nPassed := 0
			for k, a := range x.Call.Args {
				if a == val {
					if !synchronousCallsAtMostOnce(callee, k, st, map[*ssa.Function]bool{}) {
						return false
					}
					nPassed++
				}
			}
			if nPassed != 1 {
				return false
			}
		case *ssa.Call:
			if !isSite(x) {
				return false
			}
			if sp, ok := spawnOf(x); ok && sp.via != "" {
				if sp.fn != val || usedAsArg(x, val, sp.arg) {
					return false
				}
				continue
			}
			callee := x.Call.StaticCallee()
			if callee == nil {
				return false
			}
			cs := st.summary(callee)
			nPassed := 0
			for k, a := range x.Call.Args {
				if a == val {
					if !cs.spawns(k) {
						return false
					}
					nPassed++
				}
			}
			if nPassed != 1 || x.Call.Value == val {
				return false
			}
		case *ssa.MakeClosure:
			if !singleSpawnClosureOK(x, val, false, isSite, st) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func singleSpawnClosureOK(mc *ssa.MakeClosure, target ssa.Value, targetIsCell bool, isSite func(ssa.Instruction) bool, st *state) bool {
	if mc.Referrers() == nil {
		return false
	}
	var start ssa.Instruction
	for _, r := range *mc.Referrers() {
		if _, dbg := r.(*ssa.DebugRef); dbg {
			continue
		}
		if start != nil || !isSite(r) {
			return false
		}
		switch x := r.(type) {
		case *ssa.Go:
			if x.Call.Value != mc || usedAsArg(x, mc, -1) {
				return false
			}
		case *ssa.Call:
			if sp, ok := spawnOf(x); ok && sp.via != "" {
				if sp.fn != mc || usedAsArg(x, mc, sp.arg) {
					return false
				}
			} else {
				callee := x.Call.StaticCallee()
				if callee == nil {
					return false
				}
				cs := st.summary(callee)
				nPassed := 0
				for k, a := range x.Call.Args {
					if a == mc {
						if !cs.spawns(k) {
							return false
						}
						nPassed++
					}
				}
				if nPassed != 1 || x.Call.Value == mc {
					return false
				}
			}
		default:
			return false
		}
		start = r
	}
	if start == nil {
		return false
	}
	subFn, ok := mc.Fn.(*ssa.Function)
	if !ok || len(subFn.Blocks) == 0 {
		return false
	}
	for j, bind := range mc.Bindings {
		if bind != target {
			continue
		}
		if j >= len(subFn.FreeVars) {
			return false
		}
		fv := subFn.FreeVars[j]
		if targetIsCell {
			if !freeVarCellCalledSyncAtMostOnce(subFn, fv, st, map[*ssa.Function]bool{}) {
				return false
			}
		} else if !valCalledSyncAtMostOnce(subFn, fv, st, map[*ssa.Function]bool{}) {
			return false
		}
	}
	return true
}

func freeVarCellCalledSyncAtMostOnce(fn *ssa.Function, fv *ssa.FreeVar, st *state, seen map[*ssa.Function]bool) bool {
	if fv == nil || fv.Referrers() == nil {
		return false
	}
	var loads []ssa.Value
	for _, r := range *fv.Referrers() {
		switch x := r.(type) {
		case *ssa.DebugRef:
		case *ssa.UnOp:
			if x.Op != token.MUL || x.X != fv {
				return false
			}
			loads = append(loads, x)
		default:
			return false
		}
	}
	return valsCalledSyncAtMostOnce(fn, loads, st, seen)
}

func synchronousCallsAtMostOnce(fn *ssa.Function, paramIdx int, st *state, seen map[*ssa.Function]bool) bool {
	if fn == nil || len(fn.Blocks) == 0 || paramIdx < 0 || paramIdx >= len(fn.Params) || seen[fn] {
		return false
	}
	seen[fn] = true
	defer delete(seen, fn)
	return valCalledSyncAtMostOnce(fn, fn.Params[paramIdx], st, seen)
}

func valCalledSyncAtMostOnce(fn *ssa.Function, v ssa.Value, st *state, seen map[*ssa.Function]bool) bool {
	if v == nil || v.Referrers() == nil {
		return false
	}
	if cell := singleStoreValueCell(fn, v); cell != nil {
		return allocCellCalledSyncAtMostOnce(fn, cell, v, st, seen)
	}
	return valsCalledSyncAtMostOnce(fn, []ssa.Value{v}, st, seen)
}

func allocCellCalledSyncAtMostOnce(fn *ssa.Function, cell *ssa.Alloc, initVal ssa.Value, st *state, seen map[*ssa.Function]bool) bool {
	var vals []ssa.Value
	for _, r := range *cell.Referrers() {
		switch x := r.(type) {
		case *ssa.DebugRef:
		case *ssa.Store:
			if x.Addr != cell || x.Val != initVal {
				return false
			}
		case *ssa.UnOp:
			if x.Op != token.MUL || x.X != cell {
				return false
			}
			vals = append(vals, x)
		case *ssa.MakeClosure:
			vals = append(vals, cell)
		default:
			return false
		}
	}
	return valsCalledSyncAtMostOnce(fn, vals, st, seen)
}

func valsCalledSyncAtMostOnce(fn *ssa.Function, vals []ssa.Value, st *state, seen map[*ssa.Function]bool) bool {
	if len(vals) == 0 {
		return false
	}
	for _, b := range fn.Blocks {
		for _, ins := range b.Instrs {
			switch x := ins.(type) {
			case *ssa.Go:
				return false
			case *ssa.Call:
				if _, ok := spawnOf(x); ok {
					return false
				}
				if callee := x.Call.StaticCallee(); callee != nil && !x.Call.IsInvoke() && anyTrue(st.summary(callee).spawnParam) {
					return false
				}
			}
		}
	}
	var actionSites []ssa.Instruction
	seenMC := map[*ssa.MakeClosure]bool{}
	for _, v := range vals {
		_, vIsCell := v.(*ssa.Alloc)
		if v.Referrers() == nil {
			continue
		}
		for _, r := range *v.Referrers() {
			switch x := r.(type) {
			case *ssa.DebugRef:
			case *ssa.Store:
				if !vIsCell || x.Addr != v {
					return false
				}
			case *ssa.UnOp:
				if !vIsCell || x.Op != token.MUL || x.X != v {
					return false
				}
			case *ssa.BinOp:
				if vIsCell || (x.Op != token.EQL && x.Op != token.NEQ) {
					return false
				}
			case *ssa.Call:
				if vIsCell {
					return false
				}
				if x.Call.Value == v {
					if usedAsArg(x, v, -1) {
						return false
					}
					actionSites = append(actionSites, x)
					continue
				}
				callee := x.Call.StaticCallee()
				if callee == nil || x.Call.IsInvoke() {
					return false
				}
				nPassed := 0
				for k, a := range x.Call.Args {
					if a == v {
						if !synchronousCallsAtMostOnce(callee, k, st, seen) {
							return false
						}
						nPassed++
					}
				}
				if nPassed != 1 {
					return false
				}
				actionSites = append(actionSites, x)
			case *ssa.Defer:
				if vIsCell {
					return false
				}
				if x.Call.Value == v {
					if usedAsArg(x, v, -1) {
						return false
					}
					actionSites = append(actionSites, x)
					continue
				}
				callee := x.Call.StaticCallee()
				if callee == nil || x.Call.IsInvoke() {
					return false
				}
				nPassed := 0
				for k, a := range x.Call.Args {
					if a == v {
						if !synchronousCallsAtMostOnce(callee, k, st, seen) {
							return false
						}
						nPassed++
					}
				}
				if nPassed != 1 {
					return false
				}
				actionSites = append(actionSites, x)
			case *ssa.MakeClosure:
				if seenMC[x] {
					continue
				}
				seenMC[x] = true
				if x.Referrers() == nil {
					return false
				}
				var callSite ssa.Instruction
				for _, cr := range *x.Referrers() {
					if _, dbg := cr.(*ssa.DebugRef); dbg {
						continue
					}
					if callSite != nil {
						return false
					}
					switch cx := cr.(type) {
					case *ssa.Call:
						if cx.Call.Value != x || usedAsArg(cx, x, -1) {
							return false
						}
						callSite = cx
					case *ssa.Defer:
						if cx.Call.Value != x || usedAsArg(cx, x, -1) {
							return false
						}
						callSite = cx
					default:
						return false
					}
				}
				subFn, ok := x.Fn.(*ssa.Function)
				if callSite == nil || !ok || len(subFn.Blocks) == 0 || seen[subFn] {
					return false
				}
				seen[subFn] = true
				for j, bind := range x.Bindings {
					if bind == v {
						if j >= len(subFn.FreeVars) {
							delete(seen, subFn)
							return false
						}
						var okSub bool
						if vIsCell {
							okSub = freeVarCellCalledSyncAtMostOnce(subFn, subFn.FreeVars[j], st, seen)
						} else {
							okSub = valCalledSyncAtMostOnce(subFn, subFn.FreeVars[j], st, seen)
						}
						if !okSub {
							delete(seen, subFn)
							return false
						}
					}
				}
				delete(seen, subFn)
				actionSites = append(actionSites, callSite)
			default:
				return false
			}
		}
	}
	if len(actionSites) == 0 {
		return false
	}
	for _, a := range actionSites {
		after := ssautil.ReachableAfter(a)
		for _, b := range actionSites {
			if after(b) {
				return false
			}
		}
	}
	return true
}

func waitGroupParamKind(t types.Type) uint8 {
	ptr, ok := t.Underlying().(*types.Pointer)
	if !ok {
		return 0
	}
	named, ok := types.Unalias(ptr.Elem()).(*types.Named)
	if !ok || named.Obj() == nil || named.Obj().Pkg() == nil {
		return 0
	}
	pkgPath := named.Obj().Pkg().Path()
	name := named.Obj().Name()
	if pkgPath == "sync" && name == "WaitGroup" {
		return 1
	}
	if pkgPath == "golang.org/x/sync/errgroup" && name == "Group" {
		return 2
	}
	return 0
}

func isDirectGroupSpawnOn(call *ssa.Call, wp *ssa.Parameter, wk uint8) bool {
	callee := call.Call.StaticCallee()
	if callee == nil || call.Call.IsInvoke() || len(call.Call.Args) < 2 || call.Call.Args[0] != wp {
		return false
	}
	obj, ok := callee.Object().(*types.Func)
	if !ok {
		return false
	}
	switch obj.Origin().FullName() {
	case "(*sync.WaitGroup).Go":
		return wk == 1
	case "(*golang.org/x/sync/errgroup.Group).Go", "(*golang.org/x/sync/errgroup.Group).TryGo":
		return wk == 2
	}
	return false
}

// nilGuardedBlocks marks blocks reachable ONLY when param == nil (`if wg == nil { ...; return }`).
func nilGuardedBlocks(fn *ssa.Function, param *ssa.Parameter) []bool {
	nonNilReach := make([]bool, len(fn.Blocks))
	var walk func(b *ssa.BasicBlock)
	walk = func(b *ssa.BasicBlock) {
		if nonNilReach[b.Index] {
			return
		}
		nonNilReach[b.Index] = true
		if len(b.Instrs) > 0 && len(b.Succs) == 2 {
			if br, ok := b.Instrs[len(b.Instrs)-1].(*ssa.If); ok {
				if nilSucc := nilBranchSuccIdx(br.Cond, param); nilSucc >= 0 {
					walk(b.Succs[1-nilSucc])
					return
				}
			}
		}
		for _, succ := range b.Succs {
			walk(succ)
		}
	}
	walk(fn.Blocks[0])
	onlyNil := make([]bool, len(fn.Blocks))
	for i := range onlyNil {
		onlyNil[i] = !nonNilReach[i]
	}
	return onlyNil
}

func nilBranchSuccIdx(cond ssa.Value, param *ssa.Parameter) int {
	base, neg := unwrapBoolCond(cond)
	bin, ok := base.(*ssa.BinOp)
	if !ok || (bin.Op != token.EQL && bin.Op != token.NEQ) {
		return -1
	}
	isNilConst := func(v ssa.Value) bool {
		c, ok := v.(*ssa.Const)
		return ok && c.IsNil()
	}
	matched := (bin.X == param && isNilConst(bin.Y)) || (bin.Y == param && isNilConst(bin.X))
	if !matched {
		return -1
	}
	isEq := bin.Op == token.EQL
	if neg {
		isEq = !isEq
	}
	if isEq {
		return 0 // Succs[0] is true branch (`param == nil`)
	}
	return 1 // Succs[1] is false branch (`param == nil`)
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
					if n := g.nodes[*op]; n != nil && otherRegion[n.find()] {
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
