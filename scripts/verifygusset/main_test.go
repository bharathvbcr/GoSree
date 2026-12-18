package main

import (
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"debug/macho"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type elfSecSpec struct {
	name string
	typ  elf.SectionType
}

// makeELF64 builds a minimal valid 64-bit little-endian ELF relocatable object
// with the requested extra sections and defined global symbols.
func makeELF64(extra []elfSecSpec, globals []string) []byte {
	var shstrtab bytes.Buffer
	shstrtab.WriteByte(0)
	addSHStr := func(s string) uint32 {
		if s == "" {
			return 0
		}
		off := uint32(shstrtab.Len())
		shstrtab.WriteString(s)
		shstrtab.WriteByte(0)
		return off
	}

	var strtab bytes.Buffer
	strtab.WriteByte(0)
	addStr := func(s string) uint32 {
		off := uint32(strtab.Len())
		strtab.WriteString(s)
		strtab.WriteByte(0)
		return off
	}

	// Sections:
	// 0: SHT_NULL
	// 1: .text
	// 2: .shstrtab
	// 3: .strtab
	// 4: .symtab
	// 5..: extra sections
	textName := addSHStr(".text")
	shstrtabName := addSHStr(".shstrtab")
	strtabName := addSHStr(".strtab")
	symtabName := addSHStr(".symtab")

	extraNames := make([]uint32, len(extra))
	for i, s := range extra {
		extraNames[i] = addSHStr(s.name)
	}

	var symtab bytes.Buffer
	// Symbol 0: STN_UNDEF
	_ = binary.Write(&symtab, binary.LittleEndian, elf.Sym64{})
	for _, g := range globals {
		_ = binary.Write(&symtab, binary.LittleEndian, elf.Sym64{
			Name:  addStr(g),
			Info:  elf.ST_INFO(elf.STB_GLOBAL, elf.STT_FUNC),
			Shndx: 1, // .text
		})
	}

	const ehdrSize = 64
	const shdrSize = 64
	numSections := 5 + len(extra)

	var body bytes.Buffer
	writePad := func(b []byte) (uint64, uint64) {
		for body.Len()%8 != 0 {
			body.WriteByte(0)
		}
		off := uint64(ehdrSize + body.Len())
		body.Write(b)
		return off, uint64(len(b))
	}

	textOff, textSize := writePad([]byte{0xc3}) // ret
	shstrOff, shstrSize := writePad(shstrtab.Bytes())
	strOff, strSize := writePad(strtab.Bytes())
	symOff, symSize := writePad(symtab.Bytes())

	extraOffs := make([]uint64, len(extra))
	extraSizes := make([]uint64, len(extra))
	for i := range extra {
		extraOffs[i], extraSizes[i] = writePad([]byte{1, 2, 3, 4})
	}

	for body.Len()%8 != 0 {
		body.WriteByte(0)
	}
	shoff := uint64(ehdrSize + body.Len())

	var out bytes.Buffer
	ehdr := elf.Header64{
		Ident: [elf.EI_NIDENT]byte{
			0x7f, 'E', 'L', 'F',
			byte(elf.ELFCLASS64),
			byte(elf.ELFDATA2LSB),
			byte(elf.EV_CURRENT),
		},
		Type:      uint16(elf.ET_REL),
		Machine:   uint16(elf.EM_X86_64),
		Version:   uint32(elf.EV_CURRENT),
		Shoff:     shoff,
		Ehsize:    ehdrSize,
		Shentsize: shdrSize,
		Shnum:     uint16(numSections),
		Shstrndx:  2,
	}
	_ = binary.Write(&out, binary.LittleEndian, ehdr)
	out.Write(body.Bytes())

	shdrs := []elf.Section64{
		{}, // 0: SHT_NULL
		{Name: textName, Type: uint32(elf.SHT_PROGBITS), Flags: uint64(elf.SHF_ALLOC | elf.SHF_EXECINSTR), Off: textOff, Size: textSize, Addralign: 1},
		{Name: shstrtabName, Type: uint32(elf.SHT_STRTAB), Off: shstrOff, Size: shstrSize, Addralign: 1},
		{Name: strtabName, Type: uint32(elf.SHT_STRTAB), Off: strOff, Size: strSize, Addralign: 1},
		{Name: symtabName, Type: uint32(elf.SHT_SYMTAB), Link: 3, Info: 1, Off: symOff, Size: symSize, Addralign: 8, Entsize: 24},
	}
	for i, s := range extra {
		typ := s.typ
		if typ == 0 {
			typ = elf.SHT_PROGBITS
		}
		shdrs = append(shdrs, elf.Section64{
			Name:      extraNames[i],
			Type:      uint32(typ),
			Off:       extraOffs[i],
			Size:      extraSizes[i],
			Addralign: 1,
		})
	}
	for _, sh := range shdrs {
		_ = binary.Write(&out, binary.LittleEndian, sh)
	}
	return out.Bytes()
}

type machoSecSpec struct {
	seg  string
	name string
}

// makeMachO64 builds a minimal valid 64-bit little-endian thin Mach-O object
// with __TEXT,__text, optional extra sections, optional empty segments, and
// external defined symbols.
func makeMachO64(extra []machoSecSpec, emptySegments []string, globals []string) []byte {
	fixed16 := func(s string) [16]byte {
		var b [16]byte
		copy(b[:], s)
		return b
	}

	type segGroup struct {
		name string
		secs []string
	}
	groups := []segGroup{{name: "__TEXT", secs: []string{"__text"}}}
	idxBySeg := map[string]int{"__TEXT": 0}
	for _, s := range extra {
		idx, ok := idxBySeg[s.seg]
		if !ok {
			idx = len(groups)
			idxBySeg[s.seg] = idx
			groups = append(groups, segGroup{name: s.seg})
		}
		groups[idx].secs = append(groups[idx].secs, s.name)
	}
	for _, segName := range emptySegments {
		if _, ok := idxBySeg[segName]; !ok {
			idxBySeg[segName] = len(groups)
			groups = append(groups, segGroup{name: segName})
		}
	}

	const (
		machoHdrSize  = 32
		segCmdSize    = 72
		sec64Size     = 80
		symtabCmdSize = 24
		nlist64Size   = 16
	)

	sizeofCmds := uint32(symtabCmdSize)
	for _, g := range groups {
		sizeofCmds += uint32(segCmdSize + len(g.secs)*sec64Size)
	}
	ncmds := uint32(len(groups) + 1)

	var strtab bytes.Buffer
	strtab.WriteByte(0)
	var nlists bytes.Buffer
	for _, sym := range globals {
		off := uint32(strtab.Len())
		strtab.WriteString(sym)
		strtab.WriteByte(0)
		// N_SECT (0x0e) | N_EXT (0x01) = 0x0f, sect=1 (__TEXT,__text)
		_ = binary.Write(&nlists, binary.LittleEndian, macho.Nlist64{
			Name: off,
			Type: 0x0f,
			Sect: 1,
		})
	}

	dataStart := uint32(machoHdrSize) + sizeofCmds
	var secData bytes.Buffer
	type placedSec struct {
		seg  string
		name string
		off  uint32
		size uint64
	}
	placed := make([][]placedSec, len(groups))
	for gi, g := range groups {
		for _, secName := range g.secs {
			off := dataStart + uint32(secData.Len())
			secData.Write([]byte{0x90, 0x90, 0x90, 0x90})
			placed[gi] = append(placed[gi], placedSec{seg: g.name, name: secName, off: off, size: 4})
		}
	}

	symOff := dataStart + uint32(secData.Len())
	strOff := symOff + uint32(nlists.Len())

	var out bytes.Buffer
	hdr := macho.FileHeader{
		Magic:  macho.Magic64,
		Cpu:    macho.CpuAmd64,
		SubCpu: 3,
		Type:   macho.TypeObj,
		Ncmd:   ncmds,
		Cmdsz:  sizeofCmds,
	}
	_ = binary.Write(&out, binary.LittleEndian, hdr)
	_ = binary.Write(&out, binary.LittleEndian, uint32(0)) // reserved field of mach_header_64

	for gi, g := range groups {
		cmdLen := uint32(segCmdSize + len(placed[gi])*sec64Size)
		var fileOff, fileSize uint64
		if len(placed[gi]) > 0 {
			fileOff = uint64(placed[gi][0].off)
			last := placed[gi][len(placed[gi])-1]
			fileSize = uint64(last.off) + last.size - fileOff
		}
		seg := macho.Segment64{
			Cmd:     macho.LoadCmdSegment64,
			Len:     cmdLen,
			Name:    fixed16(g.name),
			Memsz:   fileSize,
			Offset:  fileOff,
			Filesz:  fileSize,
			Maxprot: 7,
			Prot:    7,
			Nsect:   uint32(len(placed[gi])),
		}
		_ = binary.Write(&out, binary.LittleEndian, seg)
		for _, ps := range placed[gi] {
			sec := macho.Section64{
				Name:   fixed16(ps.name),
				Seg:    fixed16(ps.seg),
				Size:   ps.size,
				Offset: ps.off,
			}
			_ = binary.Write(&out, binary.LittleEndian, sec)
		}
	}

	symCmd := macho.SymtabCmd{
		Cmd:     macho.LoadCmdSymtab,
		Len:     symtabCmdSize,
		Symoff:  symOff,
		Nsyms:   uint32(len(globals)),
		Stroff:  strOff,
		Strsize: uint32(strtab.Len()),
	}
	_ = binary.Write(&out, binary.LittleEndian, symCmd)
	out.Write(secData.Bytes())
	out.Write(nlists.Bytes())
	out.Write(strtab.Bytes())
	return out.Bytes()
}

func buildGNUArchive(members ...member) []byte {
	var longTable bytes.Buffer
	fields := make([]string, len(members))
	for i, m := range members {
		if len(m.name)+1 <= 16 {
			fields[i] = m.name + "/"
		} else {
			off := longTable.Len()
			longTable.WriteString(m.name)
			longTable.WriteString("/\n")
			fields[i] = fmt.Sprintf("/%d", off)
		}
	}
	var b bytes.Buffer
	b.WriteString("!<arch>\n")
	writeEntry := func(field string, body []byte) {
		fmt.Fprintf(&b, "%-16s%-12d%-6d%-6d%-8s%-10d`\n", field, 0, 0, 0, "644", len(body))
		b.Write(body)
		if len(body)%2 == 1 {
			b.WriteByte('\n')
		}
	}
	if longTable.Len() > 0 {
		writeEntry("//", longTable.Bytes())
	}
	for i, m := range members {
		writeEntry(fields[i], m.data)
	}
	return b.Bytes()
}

func buildBSDArchive(members ...member) []byte {
	var b bytes.Buffer
	b.WriteString("!<arch>\n")
	for _, m := range members {
		nameBytes := append([]byte(m.name), 0)
		for len(nameBytes)%4 != 0 {
			nameBytes = append(nameBytes, 0)
		}
		field := fmt.Sprintf("#1/%d", len(nameBytes))
		totalLen := len(nameBytes) + len(m.data)
		fmt.Fprintf(&b, "%-16s%-12d%-6d%-6d%-8s%-10d`\n", field, 0, 0, 0, "644", totalLen)
		b.Write(nameBytes)
		b.Write(m.data)
		if totalLen%2 == 1 {
			b.WriteByte('\n')
		}
	}
	return b.Bytes()
}

func TestObjectSections_ELF(t *testing.T) {
	clean := makeELF64(nil, []string{"gusset_init"})
	secs, err := objectSections(clean)
	if err != nil || len(secs) != 0 {
		t.Fatalf("clean ELF: got %v, %v; want empty, nil", secs, err)
	}

	dirty := makeELF64([]elfSecSpec{
		{name: ".llvmbc"},
		{name: ".llvmcmd"},
		{name: ".gnu.lto_inline.123"},
		{name: ".gnu.debuglto_info"},
		{name: ".llvm.lto.foo"},
		{name: ".custom_lto", typ: shtLLVMLTO},
		{name: "", typ: shtLLVMLTO},
	}, []string{"gusset_init"})
	secs, err = objectSections(dirty)
	if err != nil {
		t.Fatalf("dirty ELF: unexpected err: %v", err)
	}
	want := []string{
		".llvmbc",
		".llvmcmd",
		".gnu.lto_inline.123",
		".gnu.debuglto_info",
		".llvm.lto.foo",
		".custom_lto",
		"SHT_LLVM_LTO",
	}
	if !slices.Equal(secs, want) {
		t.Fatalf("dirty ELF sections = %v, want %v", secs, want)
	}
}

func TestObjectSections_MachO(t *testing.T) {
	clean := makeMachO64(nil, nil, []string{"_gusset_init"})
	secs, err := objectSections(clean)
	if err != nil || len(secs) != 0 {
		t.Fatalf("clean Mach-O: got %v, %v; want empty, nil", secs, err)
	}

	dirty := makeMachO64([]machoSecSpec{
		{seg: "__LLVM", name: "__bitcode"},
		{seg: "__LLVM", name: "__cmdline"},
		{seg: "__GNU_LTO", name: "__lto"},
	}, nil, []string{"_gusset_init"})
	secs, err = objectSections(dirty)
	if err != nil {
		t.Fatalf("dirty Mach-O: unexpected err: %v", err)
	}
	want := []string{"__LLVM,__bitcode", "__LLVM,__cmdline", "__GNU_LTO,__lto"}
	if !slices.Equal(secs, want) {
		t.Fatalf("dirty Mach-O sections = %v, want %v", secs, want)
	}

	emptySeg := makeMachO64(nil, []string{"__LLVM"}, []string{"_gusset_init"})
	if _, err := objectSections(emptySeg); err == nil || !strings.Contains(err.Error(), "empty LTO segment") {
		t.Fatalf("empty __LLVM segment: err = %v; want empty LTO segment error", err)
	}
}

func TestObjectSections_RejectsRawBitcodeAndUnreadable(t *testing.T) {
	cases := map[string][]byte{
		"raw bitcode":     []byte("BC\xc0\xde bitcode payload"),
		"wrapped bitcode": {0xde, 0xc0, 0x17, 0x0b, 0, 0, 0, 0},
		"fat mach-o":      {0xca, 0xfe, 0xba, 0xbe, 0, 0, 0, 0},
		"truncated elf":   []byte("\x7fELF\x02\x01"),
		"truncated macho": {0xcf, 0xfa, 0xed, 0xfe, 0, 0},
		"plain text":      []byte("INPUT(-lgusset)\n"),
		"empty":           nil,
	}
	for name, data := range cases {
		if _, err := objectSections(data); err == nil {
			t.Errorf("%s: expected error, got nil", name)
		}
	}
}

func TestParseArchive_GNUAndBSDAndMalformed(t *testing.T) {
	obj := makeELF64(nil, []string{"sym_a"})
	longName := "very_long_rust_std_member_name_1234567890.o"

	gnu := buildGNUArchive(member{name: longName, data: obj}, member{name: "short.o", data: obj})
	got, err := parseArchive("gnu.a", gnu)
	if err != nil {
		t.Fatalf("parseArchive GNU: %v", err)
	}
	if len(got) != 2 || got[0].name != longName || got[1].name != "short.o" {
		t.Fatalf("GNU members = %+v", got)
	}

	bsd := buildBSDArchive(member{name: longName, data: obj})
	got, err = parseArchive("bsd.a", bsd)
	if err != nil {
		t.Fatalf("parseArchive BSD: %v", err)
	}
	if len(got) != 1 || got[0].name != longName || !got[0].bsd {
		t.Fatalf("BSD members = %+v", got)
	}

	for name, bad := range map[string]string{
		"no magic":       "not an archive",
		"short header":   "!<arch>\nabc",
		"bad size":       "!<arch>\n" + strings.Repeat("x", 48) + "zzzzzzzzzz" + "`\n",
		"bad long ref":   "!<arch>\n" + fmt.Sprintf("%-16s%-12d%-6d%-6d%-8s%-10d`\n", "/999", 0, 0, 0, "644", 0),
		"bad bsd length": "!<arch>\n" + fmt.Sprintf("%-16s%-12d%-6d%-6d%-8s%-10d`\n", "#1/999", 0, 0, 0, "644", 4) + "abcd",
	} {
		if _, err := parseArchive(name, []byte(bad)); err == nil {
			t.Errorf("%s: expected error, got nil", name)
		}
	}
}

func TestVerifyStripped_ELFAndMachO(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, data []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// ELF: dirty -> clean with identical globals passes and returns exact SHA-256.
	elfDirty := makeELF64([]elfSecSpec{{name: ".llvmbc"}, {name: ".sht", typ: shtLLVMLTO}}, []string{"fn_a", "fn_b"})
	elfClean := makeELF64(nil, []string{"fn_a", "fn_b"})
	elfMissingSym := makeELF64(nil, []string{"fn_a"})

	inELF := write("in_elf.a", buildGNUArchive(member{name: "m1.o", data: elfDirty}))
	outELFCleanBytes := buildGNUArchive(member{name: "m1.o", data: elfClean})
	outELFClean := write("out_elf_clean.a", outELFCleanBytes)
	outELFUnstripped := write("out_elf_unstripped.a", buildGNUArchive(member{name: "m1.o", data: elfDirty}))
	outELFMissingSym := write("out_elf_missing.a", buildGNUArchive(member{name: "m1.o", data: elfMissingSym}))

	digest, err := verifyStripped(inELF, outELFClean)
	if err != nil {
		t.Fatalf("verifyStripped clean ELF: %v", err)
	}
	wantSum := sha256.Sum256(outELFCleanBytes)
	if want := hex.EncodeToString(wantSum[:]); digest != want {
		t.Fatalf("digest = %s, want %s", digest, want)
	}

	if _, err := verifyStripped(inELF, outELFUnstripped); err == nil || !strings.Contains(err.Error(), "still has disallowed LTO") {
		t.Fatalf("unstripped ELF: err = %v; want disallowed LTO error", err)
	}
	if _, err := verifyStripped(inELF, outELFMissingSym); err == nil || !strings.Contains(err.Error(), "changed defined globals") {
		t.Fatalf("missing global ELF: err = %v; want changed defined globals error", err)
	}

	// Mach-O: dirty -> clean passes; unstripped or missing global fails.
	machoDirty := makeMachO64([]machoSecSpec{{seg: "__LLVM", name: "__bitcode"}}, nil, []string{"_fn_a", "_fn_b"})
	machoClean := makeMachO64(nil, nil, []string{"_fn_a", "_fn_b"})
	machoMissingSym := makeMachO64(nil, nil, []string{"_fn_a"})

	inMachO := write("in_macho.a", buildBSDArchive(member{name: "m1.o", data: machoDirty}))
	outMachOCleanBytes := buildBSDArchive(member{name: "m1.o", data: machoClean})
	outMachOClean := write("out_macho_clean.a", outMachOCleanBytes)
	outMachOUnstripped := write("out_macho_unstripped.a", buildBSDArchive(member{name: "m1.o", data: machoDirty}))
	outMachOMissingSym := write("out_macho_missing.a", buildBSDArchive(member{name: "m1.o", data: machoMissingSym}))

	digest, err = verifyStripped(inMachO, outMachOClean)
	if err != nil {
		t.Fatalf("verifyStripped clean Mach-O: %v", err)
	}
	wantMachOSum := sha256.Sum256(outMachOCleanBytes)
	if want := hex.EncodeToString(wantMachOSum[:]); digest != want {
		t.Fatalf("mach-o digest = %s, want %s", digest, want)
	}

	if _, err := verifyStripped(inMachO, outMachOUnstripped); err == nil || !strings.Contains(err.Error(), "still has disallowed LTO") {
		t.Fatalf("unstripped Mach-O: err = %v; want disallowed LTO error", err)
	}
	if _, err := verifyStripped(inMachO, outMachOMissingSym); err == nil || !strings.Contains(err.Error(), "changed defined globals") {
		t.Fatalf("missing global Mach-O: err = %v; want changed defined globals error", err)
	}

	// Raw bitcode member in archive fails closed.
	inBitcode := write("in_bitcode.a", buildGNUArchive(member{name: "bc.o", data: []byte("BC\xc0\xde raw bitcode")}))
	if _, err := scanArchiveSections(inBitcode); err == nil || !strings.Contains(err.Error(), "raw LLVM bitcode") {
		t.Fatalf("scanArchiveSections raw bitcode: err = %v; want raw LLVM bitcode error", err)
	}
	if _, err := verifyStripped(inBitcode, inBitcode); err == nil || !strings.Contains(err.Error(), "raw LLVM bitcode") {
		t.Fatalf("verifyStripped raw bitcode: err = %v; want raw LLVM bitcode error", err)
	}
}
