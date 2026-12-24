package compilebridge

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"go/types"
	"sort"
)

// Compact binary export-data format ("GSVD" = GoSree Verified Directives):
//
//	[4 bytes]  Magic: "GSVD"
//	[1 byte]   Version: 1
//	[uvarint]  Package path length + UTF-8 bytes
//	[uvarint]  Function summary count N
//	For each function (sorted by Symbol for deterministic output):
//	  [uvarint] Symbol name length + UTF-8 bytes (types.Func.FullName or pkg.Name)
//	  [1 byte]  Header flags:
//	              bit 0: IsAssemblyStub
//	              bit 1: HasRecv
//	              bit 2: RecvNoEscape (if HasRecv)
//	              bit 3: RecvReadOnly (if HasRecv)
//	  [uvarint] Parameter count P
//	  [ceil(P/4) bytes] Packed 2-bit per-parameter verified flags:
//	              bit 0 (0x1): FlagNoEscape (verified or assembly stub)
//	              bit 1 (0x2): FlagReadOnly (verified only; never set on stubs)
//
// Unannotated functions with zero verified parameters and non-stub bodies are
// omitted, yielding zero export-data overhead for ordinary Go packages.
const (
	ExportMagic   = "GSVD"
	ExportVersion = 1

	exportHdrAssemblyStub byte = 1 << 0
	exportHdrHasRecv      byte = 1 << 1
	exportHdrRecvNoEscape byte = 1 << 2
	exportHdrRecvReadOnly byte = 1 << 3

	exportBitNoEscape byte = 1 << 0
	exportBitReadOnly byte = 1 << 1
)

// ExportedFuncSummary is the deserialized cross-package verified contract for
// a single function or method.
type ExportedFuncSummary struct {
	PkgPath        string
	Symbol         string
	IsAssemblyStub bool
	HasRecv        bool
	RecvFlags      CapFlags
	ParamFlags     []CapFlags
}

// ExportTable stores verified cross-package function summaries decoded from
// compact compiler export data.
type ExportTable struct {
	BySymbol map[string]ExportedFuncSummary
}

// NewExportTable creates an empty ExportTable.
func NewExportTable() *ExportTable {
	return &ExportTable{
		BySymbol: make(map[string]ExportedFuncSummary),
	}
}

// Merge copies all summaries from other into t.
func (t *ExportTable) Merge(other *ExportTable) {
	if t == nil || other == nil {
		return
	}
	for k, v := range other.BySymbol {
		t.BySymbol[k] = v
	}
}

// LookupFunc finds the exported verified summary for a resolved *types.Func.
func (t *ExportTable) LookupFunc(fn *types.Func) (ExportedFuncSummary, bool) {
	if t == nil || fn == nil {
		return ExportedFuncSummary{}, false
	}
	if sum, ok := t.BySymbol[fn.FullName()]; ok {
		return sum, true
	}
	if fn.Pkg() != nil {
		key := fn.Pkg().Path() + "." + fn.Name()
		if sum, ok := t.BySymbol[key]; ok {
			return sum, true
		}
	}
	return ExportedFuncSummary{}, false
}

// canonicalFuncSymbol returns a stable, unique symbol key for export data.
func canonicalFuncSymbol(pkgPath string, fn *IRFunc) string {
	if fn.Obj != nil {
		return fn.Obj.FullName()
	}
	if pkgPath != "" {
		return pkgPath + "." + fn.Name
	}
	return fn.Name
}

// EncodeDirectiveExportData serializes all verified parameter bits (and legacy assembly
// //go:noescape stubs) in irPkg into the compact binary GSVD format.
//
// Only parameters with Verified==true (or legacy assembly stub FlagNoEscape)
// are serialized, preserving the fail-closed invariant across package boundaries.
func EncodeDirectiveExportData(irPkg *IRPackage, pkgPath string) ([]byte, error) {
	if irPkg == nil {
		return nil, fmt.Errorf("encode export data: nil IRPackage")
	}

	var summaries []ExportedFuncSummary
	for _, fn := range irPkg.Funcs {
		var recvFlags CapFlags
		hasAny := false
		if fn.Recv != nil {
			recvFlags = exportableParamFlags(fn.Recv, fn.ExternStub)
			if recvFlags != 0 {
				hasAny = true
			}
		}
		paramFlags := make([]CapFlags, len(fn.Params))
		for i, p := range fn.Params {
			f := exportableParamFlags(p, fn.ExternStub)
			paramFlags[i] = f
			if f != 0 {
				hasAny = true
			}
		}
		if !hasAny && !fn.ExternStub {
			continue
		}
		summaries = append(summaries, ExportedFuncSummary{
			PkgPath:        pkgPath,
			Symbol:         canonicalFuncSymbol(pkgPath, fn),
			IsAssemblyStub: fn.ExternStub,
			HasRecv:        fn.Recv != nil,
			RecvFlags:      recvFlags,
			ParamFlags:     paramFlags,
		})
	}

	sort.Slice(summaries, func(i, j int) bool {
		return summaries[i].Symbol < summaries[j].Symbol
	})

	var buf bytes.Buffer
	buf.WriteString(ExportMagic)
	buf.WriteByte(ExportVersion)
	writeUvarintString(&buf, pkgPath)
	writeUvarint(&buf, uint64(len(summaries)))

	for _, s := range summaries {
		writeUvarintString(&buf, s.Symbol)
		var hdr byte
		if s.IsAssemblyStub {
			hdr |= exportHdrAssemblyStub
		}
		if s.HasRecv {
			hdr |= exportHdrHasRecv
			if s.RecvFlags.Has(FlagNoEscape) {
				hdr |= exportHdrRecvNoEscape
			}
			if s.RecvFlags.Has(FlagReadOnly) {
				hdr |= exportHdrRecvReadOnly
			}
		}
		buf.WriteByte(hdr)
		writeUvarint(&buf, uint64(len(s.ParamFlags)))

		packedLen := (len(s.ParamFlags) + 3) / 4
		packed := make([]byte, packedLen)
		for i, f := range s.ParamFlags {
			var bits byte
			if f.Has(FlagNoEscape) {
				bits |= exportBitNoEscape
			}
			if f.Has(FlagReadOnly) {
				bits |= exportBitReadOnly
			}
			packed[i/4] |= bits << uint((i%4)*2)
		}
		buf.Write(packed)
	}

	return buf.Bytes(), nil
}

func exportableParamFlags(p *IRParam, isStub bool) CapFlags {
	if p == nil {
		return 0
	}
	if isStub {
		// Assembly stubs may only export FlagNoEscape, never FlagReadOnly.
		if p.Flags.Has(FlagNoEscape) {
			return FlagNoEscape
		}
		return 0
	}
	if !p.Verified {
		return 0
	}
	return p.Flags & (FlagNoEscape | FlagReadOnly)
}

// DecodeDirectiveExportData parses compact GSVD binary export data into an ExportTable.
// Fails closed on invalid magic, unsupported version, truncated payload, or
// trailing garbage.
func DecodeDirectiveExportData(data []byte) (*ExportTable, error) {
	if len(data) < len(ExportMagic)+1 {
		return nil, fmt.Errorf("decode export data: truncated header (%d bytes)", len(data))
	}
	if string(data[:len(ExportMagic)]) != ExportMagic {
		return nil, fmt.Errorf("decode export data: invalid magic %q", string(data[:len(ExportMagic)]))
	}
	ver := data[len(ExportMagic)]
	if ver != ExportVersion {
		return nil, fmt.Errorf("decode export data: unsupported version %d (want %d)", ver, ExportVersion)
	}

	r := bytes.NewReader(data[len(ExportMagic)+1:])
	pkgPath, err := readUvarintString(r)
	if err != nil {
		return nil, fmt.Errorf("decode export data: pkgPath: %w", err)
	}
	fnCount, err := binary.ReadUvarint(r)
	if err != nil {
		return nil, fmt.Errorf("decode export data: func count: %w", err)
	}
	if fnCount > 1<<20 {
		return nil, fmt.Errorf("decode export data: unreasonable func count %d", fnCount)
	}

	tbl := NewExportTable()
	for i := uint64(0); i < fnCount; i++ {
		sym, err := readUvarintString(r)
		if err != nil {
			return nil, fmt.Errorf("decode export data: func[%d] symbol: %w", i, err)
		}
		hdr, err := r.ReadByte()
		if err != nil {
			return nil, fmt.Errorf("decode export data: func[%d] header: %w", i, err)
		}
		paramCount, err := binary.ReadUvarint(r)
		if err != nil {
			return nil, fmt.Errorf("decode export data: func[%d] param count: %w", i, err)
		}
		if paramCount > 4096 {
			return nil, fmt.Errorf("decode export data: func[%d] unreasonable param count %d", i, paramCount)
		}

		packedLen := int((paramCount + 3) / 4)
		packed := make([]byte, packedLen)
		if packedLen > 0 {
			if n, err := r.Read(packed); err != nil || n != packedLen {
				return nil, fmt.Errorf("decode export data: func[%d] truncated param flags", i)
			}
		}

		var recvFlags CapFlags
		if hdr&exportHdrHasRecv != 0 {
			if hdr&exportHdrRecvNoEscape != 0 {
				recvFlags |= FlagNoEscape
			}
			if hdr&exportHdrRecvReadOnly != 0 {
				recvFlags |= FlagReadOnly
			}
		}

		pFlags := make([]CapFlags, int(paramCount))
		for j := 0; j < int(paramCount); j++ {
			bits := (packed[j/4] >> uint((j%4)*2)) & 0x3
			var f CapFlags
			if bits&exportBitNoEscape != 0 {
				f |= FlagNoEscape
			}
			if bits&exportBitReadOnly != 0 {
				f |= FlagReadOnly
			}
			pFlags[j] = f
		}

		tbl.BySymbol[sym] = ExportedFuncSummary{
			PkgPath:        pkgPath,
			Symbol:         sym,
			IsAssemblyStub: hdr&exportHdrAssemblyStub != 0,
			HasRecv:        hdr&exportHdrHasRecv != 0,
			RecvFlags:      recvFlags,
			ParamFlags:     pFlags,
		}
	}

	if r.Len() != 0 {
		return nil, fmt.Errorf("decode export data: %d unexpected trailing bytes", r.Len())
	}

	return tbl, nil
}

func writeUvarint(buf *bytes.Buffer, v uint64) {
	var tmp [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(tmp[:], v)
	buf.Write(tmp[:n])
}

func writeUvarintString(buf *bytes.Buffer, s string) {
	writeUvarint(buf, uint64(len(s)))
	buf.WriteString(s)
}

func readUvarintString(r *bytes.Reader) (string, error) {
	n, err := binary.ReadUvarint(r)
	if err != nil {
		return "", err
	}
	if n > uint64(r.Len()) {
		return "", fmt.Errorf("string length %d exceeds remaining %d bytes", n, r.Len())
	}
	b := make([]byte, int(n))
	if n > 0 {
		if _, err := r.Read(b); err != nil {
			return "", err
		}
	}
	return string(b), nil
}
