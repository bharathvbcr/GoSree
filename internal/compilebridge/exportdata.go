package compilebridge

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"go/types"
	"sort"
)

// ExportDataMagic identifies a compilebridge capability export-data payload.
// In upstream cmd/compile this metadata is carried inside unified IR export
// data (internal/pkgbits SyncFuncExt / types.Field) gated by a pkgbits.Version.
var ExportDataMagic = [4]byte{'G', 'C', 'A', 'P'}

// ExportDataVersion is the current binary encoding version for verified
// capability summaries. Unknown versions fail closed on decode.
const ExportDataVersion uint8 = 1

const allKnownCapFlags = FlagReadOnly | FlagNoEscape | FlagExclusive | FlagDeepImm

// ParamCapSummary is the exported capability summary for a single function
// parameter. Only verified parameters from recognized capability packages are
// ever serialized with Verified=true.
type ParamCapSummary struct {
	ParamIndex uint16
	Kind       CapKind
	Flags      CapFlags
	Verified   bool
}

// FuncCapSummary is the exported capability summary for a single function in a
// compiled package.
type FuncCapSummary struct {
	Name   string
	Params []ParamCapSummary
}

// PackageExportData is the decoded cross-package capability export payload for
// one Go package.
type PackageExportData struct {
	Version uint8
	PkgPath string
	Funcs   []FuncCapSummary
}

// ExportIndex indexes decoded PackageExportData blobs by import path and
// function symbol name so cross-package verification and escape analysis can
// query imported callees in O(1) time.
type ExportIndex struct {
	pkgs map[string]map[string]map[int]ParamCapSummary
}

// NewExportIndex builds an ExportIndex from raw encoded export-data blobs keyed
// by import path. Decoding fails closed on any corrupt or unsupported payload.
func NewExportIndex(raw map[string][]byte) (*ExportIndex, error) {
	idx := &ExportIndex{
		pkgs: make(map[string]map[string]map[int]ParamCapSummary, len(raw)),
	}
	for pkgPath, blob := range raw {
		if len(blob) == 0 {
			continue
		}
		decoded, err := DecodeExportData(blob)
		if err != nil {
			return nil, fmt.Errorf("decode export data for %q: %w", pkgPath, err)
		}
		if decoded.PkgPath != pkgPath {
			return nil, fmt.Errorf("export data package path mismatch: key %q != payload %q", pkgPath, decoded.PkgPath)
		}
		idx.Add(decoded)
	}
	return idx, nil
}

// Add inserts a decoded PackageExportData into the index.
func (idx *ExportIndex) Add(data *PackageExportData) {
	if idx == nil || data == nil {
		return
	}
	if idx.pkgs == nil {
		idx.pkgs = make(map[string]map[string]map[int]ParamCapSummary)
	}
	fnMap := make(map[string]map[int]ParamCapSummary, len(data.Funcs))
	for _, fn := range data.Funcs {
		paramMap := make(map[int]ParamCapSummary, len(fn.Params))
		for _, p := range fn.Params {
			// Defense-in-depth fail-closed check: never index unverified entries.
			if !p.Verified || p.Kind == CapNone || p.Flags == 0 {
				continue
			}
			paramMap[int(p.ParamIndex)] = p
		}
		if len(paramMap) > 0 {
			fnMap[fn.Name] = paramMap
		}
	}
	idx.pkgs[data.PkgPath] = fnMap
}

// LookupParam returns the verified capability summary for (pkgPath, funcName, argIndex).
func (idx *ExportIndex) LookupParam(pkgPath, funcName string, argIndex int) (ParamCapSummary, bool) {
	if idx == nil || argIndex < 0 {
		return ParamCapSummary{}, false
	}
	fnMap, ok := idx.pkgs[pkgPath]
	if !ok {
		return ParamCapSummary{}, false
	}
	paramMap, ok := fnMap[funcName]
	if !ok {
		return ParamCapSummary{}, false
	}
	summary, ok := paramMap[argIndex]
	if !ok || !summary.Verified {
		return ParamCapSummary{}, false
	}
	return summary, true
}

// LookupFuncParam resolves an imported *types.Func parameter summary from the index.
func (idx *ExportIndex) LookupFuncParam(fn *types.Func, argIndex int) (ParamCapSummary, bool) {
	if idx == nil || fn == nil || fn.Pkg() == nil {
		return ParamCapSummary{}, false
	}
	return idx.LookupParam(fn.Pkg().Path(), fn.Name(), argIndex)
}

// BuildPackageExportData constructs a deterministic PackageExportData from a
// verified IRPackage. Unverified, violated, bodyless, and third-party alias
// parameters are strictly excluded (fail-closed).
func BuildPackageExportData(pkgPath string, irPkg *IRPackage) *PackageExportData {
	out := &PackageExportData{
		Version: ExportDataVersion,
		PkgPath: pkgPath,
	}
	if irPkg == nil {
		return out
	}

	funcs := make([]*IRFunc, len(irPkg.Funcs))
	copy(funcs, irPkg.Funcs)
	sort.Slice(funcs, func(i, j int) bool {
		return funcs[i].Name < funcs[j].Name
	})

	for _, fn := range funcs {
		var verifiedParams []ParamCapSummary
		for i, p := range fn.Params {
			// Fail-closed invariant: only verified recognized capabilities are exported.
			if !p.Verified || p.Kind == CapNone || p.Flags == 0 {
				continue
			}
			verifiedParams = append(verifiedParams, ParamCapSummary{
				ParamIndex: uint16(i),
				Kind:       p.Kind,
				Flags:      p.Flags,
				Verified:   true,
			})
		}
		if len(verifiedParams) > 0 {
			out.Funcs = append(out.Funcs, FuncCapSummary{
				Name:   fn.Name,
				Params: verifiedParams,
			})
		}
	}
	return out
}

// EncodeExportData deterministically serializes verified capability summaries
// for a compiled package into a compact binary payload.
//
// Wire layout (little-endian):
//
//	[4]byte  magic ("GCAP")
//	uint8    version (1)
//	uint16   len(pkgPath)
//	[]byte   pkgPath
//	uint32   len(funcs)
//	for each func (sorted by Name):
//	  uint16  len(funcName)
//	  []byte  funcName
//	  uint16  len(params)
//	  for each verified param (sorted by ParamIndex):
//	    uint16 paramIndex
//	    uint8  capKind
//	    uint8  capFlags
//	    uint8  verified (must be 1)
func EncodeExportData(pkgPath string, irPkg *IRPackage) []byte {
	summary := BuildPackageExportData(pkgPath, irPkg)
	return encodePackageExportData(summary)
}

func encodePackageExportData(summary *PackageExportData) []byte {
	var buf bytes.Buffer
	buf.Write(ExportDataMagic[:])
	buf.WriteByte(ExportDataVersion)
	writeU16String(&buf, summary.PkgPath)
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(summary.Funcs)))
	for _, fn := range summary.Funcs {
		writeU16String(&buf, fn.Name)
		_ = binary.Write(&buf, binary.LittleEndian, uint16(len(fn.Params)))
		for _, p := range fn.Params {
			_ = binary.Write(&buf, binary.LittleEndian, p.ParamIndex)
			buf.WriteByte(uint8(p.Kind))
			buf.WriteByte(uint8(p.Flags))
			if p.Verified {
				buf.WriteByte(1)
			} else {
				buf.WriteByte(0)
			}
		}
	}
	return buf.Bytes()
}

// DecodeExportData parses a binary capability export payload and fails closed
// on any magic mismatch, unsupported version, unknown capability/flag bits,
// unverified entry, or trailing/truncated bytes.
func DecodeExportData(data []byte) (*PackageExportData, error) {
	if len(data) < 5 {
		return nil, errors.New("truncated export data header")
	}
	if !bytes.Equal(data[:4], ExportDataMagic[:]) {
		return nil, fmt.Errorf("invalid export data magic: %q", data[:4])
	}
	ver := data[4]
	if ver != ExportDataVersion {
		return nil, fmt.Errorf("unsupported export data version: %d (want %d)", ver, ExportDataVersion)
	}

	r := bytes.NewReader(data[5:])
	pkgPath, err := readU16String(r)
	if err != nil {
		return nil, fmt.Errorf("read pkgPath: %w", err)
	}

	var funcCount uint32
	if err := binary.Read(r, binary.LittleEndian, &funcCount); err != nil {
		return nil, fmt.Errorf("read func count: %w", err)
	}
	if int(funcCount) > r.Len() {
		return nil, fmt.Errorf("func count %d exceeds remaining payload size %d", funcCount, r.Len())
	}

	out := &PackageExportData{
		Version: ver,
		PkgPath: pkgPath,
		Funcs:   make([]FuncCapSummary, 0, funcCount),
	}

	for i := uint32(0); i < funcCount; i++ {
		fnName, err := readU16String(r)
		if err != nil {
			return nil, fmt.Errorf("read func[%d] name: %w", i, err)
		}
		var paramCount uint16
		if err := binary.Read(r, binary.LittleEndian, &paramCount); err != nil {
			return nil, fmt.Errorf("read func %q param count: %w", fnName, err)
		}
		params := make([]ParamCapSummary, 0, paramCount)
		for j := uint16(0); j < paramCount; j++ {
			var pIdx uint16
			if err := binary.Read(r, binary.LittleEndian, &pIdx); err != nil {
				return nil, fmt.Errorf("read func %q param[%d] index: %w", fnName, j, err)
			}
			var raw [3]byte
			if _, err := r.Read(raw[:]); err != nil {
				return nil, fmt.Errorf("read func %q param[%d] body: %w", fnName, j, err)
			}
			kind := CapKind(raw[0])
			flags := CapFlags(raw[1])
			verifiedByte := raw[2]

			if kind < CapRef || kind > CapIso {
				return nil, fmt.Errorf("invalid cap kind %d in func %q param %d", kind, fnName, pIdx)
			}
			if flags == 0 || flags&^allKnownCapFlags != 0 {
				return nil, fmt.Errorf("invalid cap flags 0x%x in func %q param %d", flags, fnName, pIdx)
			}
			if verifiedByte != 1 {
				return nil, fmt.Errorf("non-verified summary byte %d in func %q param %d", verifiedByte, fnName, pIdx)
			}
			params = append(params, ParamCapSummary{
				ParamIndex: pIdx,
				Kind:       kind,
				Flags:      flags,
				Verified:   true,
			})
		}
		out.Funcs = append(out.Funcs, FuncCapSummary{
			Name:   fnName,
			Params: params,
		})
	}

	if r.Len() != 0 {
		return nil, fmt.Errorf("trailing %d byte(s) in export data", r.Len())
	}
	return out, nil
}

func writeU16String(buf *bytes.Buffer, s string) {
	_ = binary.Write(buf, binary.LittleEndian, uint16(len(s)))
	buf.WriteString(s)
}

func readU16String(r *bytes.Reader) (string, error) {
	var n uint16
	if err := binary.Read(r, binary.LittleEndian, &n); err != nil {
		return "", err
	}
	if int(n) > r.Len() {
		return "", fmt.Errorf("string length %d exceeds remaining %d bytes", n, r.Len())
	}
	b := make([]byte, n)
	if _, err := r.Read(b); err != nil {
		return "", err
	}
	return string(b), nil
}
