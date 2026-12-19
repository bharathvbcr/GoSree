// Command verifygusset inspects and verifies ar archives for LTO IR sections
// and defined global symbol preservation using only the Go standard library.
//
// Usage:
//
//	verifygusset -sections ARCHIVE
//	verifygusset -verify -in RAW.a -out STRIPPED.a
package main

import (
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"debug/macho"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// shtLLVMLTO is SHT_LLVM_LTO, which debug/elf does not name.
const shtLLVMLTO = elf.SectionType(0x6fff4c0c)

func main() {
	sectionsPath := flag.String("sections", "", "inspect archive by file magic and print distinct disallowed section names")
	verifyMode := flag.Bool("verify", false, "verify -out is a clean stripped copy of -in and print its SHA-256 digest")
	inPath := flag.String("in", "", "input (unstripped) archive path for -verify")
	outPath := flag.String("out", "", "stripped archive path for -verify")
	flag.Parse()

	if (*sectionsPath != "") == *verifyMode {
		fmt.Fprintln(os.Stderr, "usage: verifygusset -sections ARCHIVE")
		fmt.Fprintln(os.Stderr, "       verifygusset -verify -in RAW.a -out STRIPPED.a")
		os.Exit(2)
	}

	if *sectionsPath != "" {
		secs, err := scanArchiveSections(*sectionsPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "verifygusset: %v\n", err)
			os.Exit(1)
		}
		for _, s := range secs {
			fmt.Println(s)
		}
		return
	}

	if *inPath == "" || *outPath == "" {
		fmt.Fprintln(os.Stderr, "verifygusset: -verify requires both -in and -out")
		os.Exit(2)
	}
	digest, err := verifyStripped(*inPath, *outPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "verifygusset: %v\n", err)
		os.Exit(1)
	}
	fmt.Println(digest)
}

// disallowedName matches cmd/go/internal/work/security.go's isDisallowedLTOSection.
func disallowedName(name string) bool {
	return strings.HasPrefix(name, ".gnu.lto_") ||
		strings.HasPrefix(name, ".gnu.debuglto_") ||
		strings.HasPrefix(name, ".llvm.lto") ||
		name == ".llvmbc" ||
		name == ".llvmcmd"
}

func disallowedSegment(name string) bool {
	return name == "__LLVM" || name == "__GNU_LTO"
}

// isMachO reports whether data begins with a thin 32-bit or 64-bit Mach-O magic.
// Universal (fat) binaries are intentionally excluded so no slice is skipped.
func isMachO(data []byte) bool {
	if len(data) < 4 {
		return false
	}
	switch [4]byte(data[:4]) {
	case [4]byte{0xcf, 0xfa, 0xed, 0xfe}, [4]byte{0xce, 0xfa, 0xed, 0xfe},
		[4]byte{0xfe, 0xed, 0xfa, 0xcf}, [4]byte{0xfe, 0xed, 0xfa, 0xce}:
		return true
	}
	return false
}

// objectSections inspects one archive member by file magic and returns any
// disallowed LTO sections in objcopy --remove-section form. Unreadable objects,
// raw LLVM bitcode, empty Mach-O LTO segments, and unknown formats return an error.
func objectSections(data []byte) ([]string, error) {
	switch {
	case bytes.HasPrefix(data, []byte("\x7fELF")):
		f, err := elf.NewFile(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("unreadable ELF object: %w", err)
		}
		defer f.Close()
		var out []string
		for _, s := range f.Sections {
			if disallowedName(s.Name) || s.Type == shtLLVMLTO {
				name := s.Name
				if name == "" {
					name = "SHT_LLVM_LTO"
				}
				out = append(out, name)
			}
		}
		return out, nil
	case isMachO(data):
		f, err := macho.NewFile(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("unreadable Mach-O object: %w", err)
		}
		defer f.Close()
		for _, l := range f.Loads {
			if seg, ok := l.(*macho.Segment); ok && disallowedSegment(seg.Name) && seg.Nsect == 0 {
				return nil, fmt.Errorf("empty LTO segment %s", seg.Name)
			}
		}
		var out []string
		for _, s := range f.Sections {
			if disallowedSegment(s.Seg) || disallowedName(s.Name) {
				out = append(out, s.Seg+","+s.Name)
			}
		}
		return out, nil
	case bytes.HasPrefix(data, []byte("BC\xc0\xde")), bytes.HasPrefix(data, []byte{0xde, 0xc0, 0x17, 0x0b}):
		return nil, errors.New("raw LLVM bitcode member; it has no sections to remove (built with -C linker-plugin-lto?)")
	default:
		return nil, errors.New("member is neither ELF nor Mach-O, so it cannot be inspected")
	}
}

// definedGlobals returns the sorted defined global symbols (including commons)
// of an ELF or thin Mach-O object.
func definedGlobals(data []byte) ([]string, error) {
	var names []string
	switch {
	case bytes.HasPrefix(data, []byte("\x7fELF")):
		f, err := elf.NewFile(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("unreadable ELF object: %w", err)
		}
		defer f.Close()
		syms, err := f.Symbols()
		if err != nil && !errors.Is(err, elf.ErrNoSymbols) {
			return nil, err
		}
		for _, s := range syms {
			if s.Section != elf.SHN_UNDEF && elf.ST_BIND(s.Info) != elf.STB_LOCAL {
				names = append(names, s.Name)
			}
		}
	case isMachO(data):
		f, err := macho.NewFile(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("unreadable Mach-O object: %w", err)
		}
		defer f.Close()
		if f.Symtab != nil {
			const nStab, nType, nExt = 0xe0, 0x0e, 0x01
			for _, s := range f.Symtab.Syms {
				if s.Type&nStab != 0 || s.Type&nExt == 0 {
					continue
				}
				if s.Type&nType != 0 || s.Value != 0 {
					names = append(names, s.Name)
				}
			}
		}
	default:
		return nil, errors.New("member is neither ELF nor Mach-O")
	}
	sort.Strings(names)
	return names, nil
}

type member struct {
	name string
	data []byte
	bsd  bool
}

func readArchive(path string) ([]member, []byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	members, err := parseArchive(path, data)
	if err != nil {
		return nil, nil, err
	}
	return members, data, nil
}

// parseArchive parses GNU/SysV and BSD ar archives, skipping symbol tables and
// resolving GNU long-name references from the "//" table.
func parseArchive(path string, data []byte) ([]member, error) {
	const magic, header = "!<arch>\n", 60
	if !bytes.HasPrefix(data, []byte(magic)) {
		return nil, fmt.Errorf("%s is not an ar archive", path)
	}
	var members []member
	var longNames []byte
	for off := len(magic); off < len(data); {
		if off+header > len(data) || string(data[off+58:off+60]) != "`\n" {
			return nil, fmt.Errorf("%s: malformed member header at offset %d", path, off)
		}
		name := strings.TrimSpace(string(data[off : off+16]))
		size, err := strconv.Atoi(strings.TrimSpace(string(data[off+48 : off+58])))
		if err != nil || size < 0 || off+header+size > len(data) {
			return nil, fmt.Errorf("%s: bad member size at offset %d", path, off)
		}
		body := data[off+header : off+header+size]
		n, bsd := strings.CutPrefix(name, "#1/")
		if bsd {
			nlen, err := strconv.Atoi(n)
			if err != nil || nlen < 0 || nlen > len(body) {
				return nil, fmt.Errorf("%s: bad BSD name length at offset %d", path, off)
			}
			name, body = strings.TrimRight(string(body[:nlen]), "\x00"), body[nlen:]
		}
		switch name {
		case "//":
			longNames = body
		case "/", "/SYM64/", "__.SYMDEF", "__.SYMDEF SORTED", "__.SYMDEF_64", "__.SYMDEF_64 SORTED":
		default:
			if !bsd {
				if name, err = gnuName(name, longNames); err != nil {
					return nil, fmt.Errorf("%s: member at offset %d: %w", path, off, err)
				}
			}
			members = append(members, member{name: name, data: body, bsd: bsd})
		}
		off += header + size + size%2
	}
	return members, nil
}

func gnuName(field string, table []byte) (string, error) {
	if ref, ok := strings.CutPrefix(field, "/"); ok && ref != "" {
		off, err := strconv.Atoi(ref)
		if err != nil || off < 0 || off >= len(table) {
			return "", fmt.Errorf("long name reference %q is outside the %d-byte name table", field, len(table))
		}
		end := bytes.Index(table[off:], []byte("/\n"))
		if end < 0 {
			return "", fmt.Errorf("long name at %d in the name table is unterminated", off)
		}
		return string(table[off : off+end]), nil
	}
	return strings.TrimSuffix(field, "/"), nil
}

func scanArchiveSections(path string) ([]string, error) {
	members, _, err := readArchive(path)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	for _, m := range members {
		secs, err := objectSections(m.data)
		if err != nil {
			return nil, fmt.Errorf("%s(%s): %w", path, m.name, err)
		}
		for _, s := range secs {
			seen[s] = true
		}
	}
	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	sort.Strings(out)
	return out, nil
}

// verifyStripped checks that outPath is a valid ar archive with the exact same
// members in the same order as inPath, zero disallowed LTO sections, and
// identical defined global symbol sets for every member. On success it returns
// the hex-encoded SHA-256 digest of outPath.
func verifyStripped(inPath, outPath string) (string, error) {
	was, _, err := readArchive(inPath)
	if err != nil {
		return "", err
	}
	now, outBytes, err := readArchive(outPath)
	if err != nil {
		return "", err
	}
	if len(now) != len(was) {
		return "", fmt.Errorf("%s has %d members, want %d", outPath, len(now), len(was))
	}
	for i := range now {
		if now[i].name != was[i].name {
			return "", fmt.Errorf("member %d is %q, want %q", i, now[i].name, was[i].name)
		}
		if _, err := objectSections(was[i].data); err != nil {
			return "", fmt.Errorf("%s(%s): %w", inPath, was[i].name, err)
		}
		wantGlobals, err := definedGlobals(was[i].data)
		if err != nil {
			return "", fmt.Errorf("%s(%s): %w", inPath, was[i].name, err)
		}
		secs, err := objectSections(now[i].data)
		if err != nil {
			return "", fmt.Errorf("%s(%s): %w", outPath, now[i].name, err)
		}
		if len(secs) > 0 {
			return "", fmt.Errorf("%s(%s) still has disallowed LTO section(s): %s", outPath, now[i].name, strings.Join(secs, ", "))
		}
		gotGlobals, err := definedGlobals(now[i].data)
		if err != nil {
			return "", fmt.Errorf("%s(%s): %w", outPath, now[i].name, err)
		}
		if !slices.Equal(gotGlobals, wantGlobals) {
			return "", fmt.Errorf("%s(%s) changed defined globals (%d before, %d after)", outPath, now[i].name, len(wantGlobals), len(gotGlobals))
		}
	}
	sum := sha256.Sum256(outBytes)
	return hex.EncodeToString(sum[:]), nil
}
