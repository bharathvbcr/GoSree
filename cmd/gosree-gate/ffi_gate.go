package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"debug/macho"
	"encoding/hex"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

// shtLLVMLTO is SHT_LLVM_LTO, which debug/elf has no named constant for.
const shtLLVMLTO = elf.SectionType(0x6fff4c0c)

// preambleFree matches a call to free( in C code, not gusset_buf_free( or
// gusset_status_free(.
var preambleFree = regexp.MustCompile(`(^|[^A-Za-z0-9_])free\s*\(`)

// replaceTarget matches the local-directory right-hand side of a go.mod replace
// directive, in single-line and block form.
var replaceTarget = regexp.MustCompile(`=>\s*"?(\.{1,2}/[^\s"]*|\.)"?\s*(//.*)?$`)

// gussetCrossFreeAllowed mirrors gusset/tools/gussetvet's exemption for
// gusset's own cgoprobe test package when cgo compiles gusset/internal/ffi.
var gussetCrossFreeAllowed = map[string]bool{
	filepath.Join("tests", "cgoprobe", "probe.go"):     true,
	filepath.Join("tests", "cgoprobe", "crossfree.go"): true,
}

// checkCgoInvocation inspects non-stdlib cgo invocations whose package
// directory declares exports.txt and enforces Gusset R1, R4, and R5.
func checkCgoInvocation(args []string) error {
	if isCgoDynimport(args) {
		return nil
	}
	goFiles := extractCgoGoFiles(args)
	if len(goFiles) == 0 {
		return nil
	}

	srcDir := getFlagValue(args, "-srcdir")
	absFiles := make([]string, 0, len(goFiles))
	for _, f := range goFiles {
		p := f
		if !filepath.IsAbs(p) && srcDir != "" {
			p = filepath.Join(srcDir, p)
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			abs = p
		}
		absFiles = append(absFiles, abs)
	}

	if isStandardLibraryFiles(absFiles) {
		return nil
	}

	pkgDir := filepath.Dir(absFiles[0])
	exportsPath := filepath.Join(pkgDir, "exports.txt")
	fi, err := os.Stat(exportsPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		fmt.Fprintf(os.Stderr, "gosree-gate: cgo: cannot stat %s: %v\n", exportsPath, err)
		return err
	}
	if fi.IsDir() {
		return nil
	}

	violations, err := verifyFFIPackage(pkgDir, exportsPath, absFiles)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gosree-gate: cgo: %v\n", err)
		return err
	}
	if len(violations) > 0 {
		fmt.Fprintln(os.Stderr, "gosree-gate: cgo FFI violations found:")
		for _, v := range violations {
			fmt.Fprintf(os.Stderr, "  - %s\n", v)
		}
		return errors.New("cgo FFI violations detected")
	}
	return nil
}

func isCgoDynimport(args []string) bool {
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "-dynimport" || strings.HasPrefix(a, "-dynimport=") ||
			a == "-dynout" || strings.HasPrefix(a, "-dynout=") {
			return true
		}
	}
	return false
}

func getFlagValue(args []string, flagName string) string {
	prefix := flagName + "="
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			break
		}
		if args[i] == flagName && i+1 < len(args) {
			return args[i+1]
		}
		if strings.HasPrefix(args[i], prefix) {
			return strings.TrimPrefix(args[i], prefix)
		}
	}
	return ""
}

func extractCgoGoFiles(args []string) []string {
	// If "--" is present, cgo passes C flags and Go source files after "--".
	sep := -1
	for i, a := range args {
		if a == "--" {
			sep = i
			break
		}
	}
	var goFiles []string
	if sep >= 0 {
		for _, a := range args[sep+1:] {
			if strings.HasSuffix(a, ".go") && !strings.HasPrefix(a, "-") {
				goFiles = append(goFiles, a)
			}
		}
		return goFiles
	}

	// Fallback for direct cgo invocations without "--": skip value-bearing flags.
	valueFlags := map[string]bool{
		"-objdir":       true,
		"-srcdir":       true,
		"-importpath":   true,
		"-dynpackage":   true,
		"-dynout":       true,
		"-dynimport":    true,
		"-exportheader": true,
		"-trimpath":     true,
		"-ldflags":      true,
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if valueFlags[a] {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		if strings.HasSuffix(a, ".go") {
			goFiles = append(goFiles, a)
		}
	}
	return goFiles
}

func isStandardLibraryFiles(absFiles []string) bool {
	goroot := runtime.GOROOT()
	if goroot == "" || len(absFiles) == 0 {
		return false
	}
	cleanRoot := filepath.Clean(goroot)
	for _, f := range absFiles {
		if !fileOriginatesInDir(f, cleanRoot) {
			return false
		}
	}
	return true
}

// verifyFFIPackage enforces Gusset R1, R4, and R5 on pkgDir against exportsPath.
func verifyFFIPackage(pkgDir, exportsPath string, extraFiles []string) ([]string, error) {
	exports, err := readExports(exportsPath)
	if err != nil {
		return nil, err
	}

	ctx := build.Default
	ctx.CgoEnabled = true
	pkgFiles, err := packageFiles(&ctx, pkgDir)
	if err != nil {
		return nil, err
	}
	seenFiles := make(map[string]bool, len(pkgFiles)+len(extraFiles))
	var files []string
	for _, f := range pkgFiles {
		abs, err := filepath.Abs(f)
		if err == nil {
			f = abs
		}
		if !seenFiles[f] {
			seenFiles[f] = true
			files = append(files, f)
		}
	}
	for _, f := range extraFiles {
		if !strings.HasSuffix(f, "_test.go") && !seenFiles[f] {
			seenFiles[f] = true
			files = append(files, f)
		}
	}
	sort.Strings(files)

	var violations []string
	dirViolations, err := checkDirectives(files, pkgDir, exports)
	if err != nil {
		return nil, fmt.Errorf("%v; R5 was not checked", err)
	}
	violations = append(violations, dirViolations...)

	wrapperViolations, err := checkWrappers(files, pkgDir, exports)
	if err != nil {
		return nil, fmt.Errorf("R1 wrapper scan failed: %w", err)
	}
	violations = append(violations, wrapperViolations...)

	root, err := moduleRoot(pkgDir)
	if err != nil {
		return nil, fmt.Errorf("%v; R4 and R5 callback scan were not run", err)
	}

	isGussetMod := isGussetModule(root)
	crossFree, err := checkAllocatorSymmetry(root, isGussetMod)
	if err != nil {
		return nil, fmt.Errorf("R4 scan failed: %w", err)
	}
	violations = append(violations, crossFree...)

	callbacks, err := checkNoCallbacks(root)
	if err != nil {
		return nil, fmt.Errorf("R5 callback scan failed: %w", err)
	}
	violations = append(violations, callbacks...)

	return violations, nil
}

func checkDirectives(filenames []string, dir string, exports []string) ([]string, error) {
	exportSet := make(map[string]bool, len(exports))
	for _, fn := range exports {
		exportSet[fn] = true
	}

	fset := token.NewFileSet()
	type cgoFile struct {
		filename string
		refs     []string
	}
	packageDirectives := make(map[string]bool)
	var parsed []cgoFile
	sawCgo := false

	for _, filename := range filenames {
		file, err := parser.ParseFile(fset, filename, nil, parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("parse error in %s: %w", filename, err)
		}
		for _, line := range preambleLines(file) {
			text := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line.text), "//"))
			if strings.HasPrefix(text, "#cgo ") {
				packageDirectives[text] = true
				sawCgo = true
			}
		}
		var refs []string
		seen := make(map[string]bool)
		ast.Inspect(file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok || pkg.Name != "C" || !exportSet[sel.Sel.Name] || seen[sel.Sel.Name] {
				return true
			}
			seen[sel.Sel.Name] = true
			refs = append(refs, sel.Sel.Name)
			return true
		})
		parsed = append(parsed, cgoFile{filename: filename, refs: refs})
	}
	if !sawCgo {
		return nil, fmt.Errorf("no cgo preamble with #cgo lines in %s", dir)
	}

	var violations []string
	for _, f := range parsed {
		for _, fn := range f.refs {
			for _, kind := range []string{"noescape", "nocallback"} {
				want := fmt.Sprintf("#cgo %s %s", kind, fn)
				if !packageDirectives[want] {
					violations = append(violations, fmt.Sprintf("%s: R5: missing '%s'", f.filename, want))
				}
			}
		}
	}
	return violations, nil
}

func checkWrappers(filenames []string, dir string, exports []string) ([]string, error) {
	fset := token.NewFileSet()
	used := make(map[string]bool)
	for _, filename := range filenames {
		file, err := parser.ParseFile(fset, filename, nil, 0)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", filename, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "C" {
					used[sel.Sel.Name] = true
				}
			}
			return true
		})
	}
	var violations []string
	for _, fn := range exports {
		if !used[fn] {
			violations = append(violations, fmt.Sprintf("%s: R1: export %s has no Go wrapper (no C.%s reference)", dir, fn, fn))
		}
	}
	return violations, nil
}

func checkAllocatorSymmetry(root string, isGussetMod bool) ([]string, error) {
	var violations []string
	err := walkGo(root, func(rel string, fset *token.FileSet, file *ast.File) {
		if isGussetMod && gussetCrossFreeAllowed[rel] {
			return
		}
		ast.Inspect(file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "C" && sel.Sel.Name == "free" {
				violations = append(violations, fmt.Sprintf(
					"%s:%d: R4: C.free on Rust-owned memory; use Rust-owned free export",
					rel, fset.Position(sel.Pos()).Line))
			}
			return true
		})
		for _, line := range preambleLines(file) {
			if preambleFree.MatchString(line.text) {
				violations = append(violations, fmt.Sprintf(
					"%s:%d: R4: free() in a cgo preamble; Rust memory is released only by its own *_free export",
					rel, fset.Position(line.pos).Line))
			}
		}
	})
	return violations, err
}

func checkNoCallbacks(root string) ([]string, error) {
	var violations []string
	err := walkGo(root, func(rel string, fset *token.FileSet, file *ast.File) {
		for _, cg := range file.Comments {
			for _, c := range cg.List {
				if strings.HasPrefix(c.Text, "//export ") {
					violations = append(violations, fmt.Sprintf(
						"%s:%d: R5: //export makes Go callable from C; exports must never call back into Go",
						rel, fset.Position(c.Pos()).Line))
				}
			}
		}
	})
	return violations, err
}

type preambleLine struct {
	text string
	pos  token.Pos
}

func preambleLines(file *ast.File) []preambleLine {
	var out []preambleLine
	for _, imp := range file.Imports {
		if imp.Path.Value != `"C"` {
			continue
		}
		doc := imp.Doc
		if doc == nil {
			for _, d := range file.Decls {
				if g, ok := d.(*ast.GenDecl); ok && g.Tok == token.IMPORT {
					for _, sp := range g.Specs {
						if sp == imp {
							doc = g.Doc
						}
					}
				}
			}
		}
		if doc == nil {
			continue
		}
		for _, c := range doc.List {
			pos := c.Pos()
			lines := strings.Split(c.Text, "\n")
			for i, l := range lines {
				out = append(out, preambleLine{text: l, pos: pos})
				if i+1 < len(lines) {
					pos += token.Pos(len(l) + 1)
				}
			}
		}
	}
	return out
}

func packageFiles(ctx *build.Context, dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", dir, err)
	}
	var files []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		match, err := ctx.MatchFile(dir, name)
		if err != nil {
			return nil, fmt.Errorf("build constraints for %s: %w", filepath.Join(dir, name), err)
		}
		if match {
			files = append(files, filepath.Join(dir, name))
		}
	}
	return files, nil
}

func moduleRoot(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("cannot resolve %s: %w", dir, err)
	}
	for d := abs; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
			return d, nil
		} else if !os.IsNotExist(err) {
			return "", fmt.Errorf("cannot stat %s: %w", filepath.Join(d, "go.mod"), err)
		}
		if filepath.Dir(d) == d {
			return "", fmt.Errorf("no go.mod at or above %s", abs)
		}
	}
}

func isGussetModule(root string) bool {
	lines, err := readLines(filepath.Join(root, "go.mod"))
	if err != nil {
		return false
	}
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "module" {
			return fields[1] == "github.com/bharathvbcr/gusset"
		}
	}
	return false
}

func walkGo(root string, visit func(rel string, fset *token.FileSet, file *ast.File)) error {
	fset := token.NewFileSet()
	replaced, err := replacedDirs(root)
	if err != nil {
		return err
	}
	return filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path == root {
				return nil
			}
			name := d.Name()
			if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" {
				return filepath.SkipDir
			}
			if filepath.Dir(path) == root && (name == "target" || name == "vendor") {
				return filepath.SkipDir
			}
			if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil && !replaced[path] {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			rel = path
		}
		visit(rel, fset, file)
		return nil
	})
}

func replacedDirs(root string) (map[string]bool, error) {
	lines, err := readLines(filepath.Join(root, "go.mod"))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read go.mod in %s: %w", root, err)
	}
	dirs := map[string]bool{}
	for _, line := range lines {
		if m := replaceTarget.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			dirs[filepath.Join(root, filepath.FromSlash(m[1]))] = true
		}
	}
	return dirs, nil
}

func readLines(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var lines []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	return lines, scanner.Err()
}

func readExports(path string) ([]string, error) {
	lines, err := readLines(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", path, err)
	}
	var out []string
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		out = append(out, l)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no exports listed in %s; nothing was checked", path)
	}
	return out, nil
}

// isLinkVersionQuery reports whether a link invocation is a pure version query
// (-V / -V=full) with no other flags or arguments.
func isLinkVersionQuery(args []string) bool {
	if len(args) == 0 {
		return false
	}
	var sawVersion bool
	for _, a := range args {
		if a == "--" {
			return false
		}
		norm := normalizeFlag(a)
		if norm == "-V" || strings.HasPrefix(norm, "-V=") {
			sawVersion = true
			continue
		}
		return false
	}
	return sawVersion
}

// checkLinkInvocation inspects non-stdlib link invocations that reference
// rust/target/gusset and verifies libgusset.a SHA-256 parity with
// zz_archive_hash.go, zero LTO sections, and exported symbol presence.
func checkLinkInvocation(args []string) error {
	dirs, err := findGussetLinkDirs(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gosree-gate: link: %v\n", err)
		return err
	}
	if len(dirs) == 0 {
		return nil
	}

	var violations []string
	for _, dir := range dirs {
		v, err := verifyStagedArchive(dir)
		if err != nil {
			violations = append(violations, err.Error())
		}
		violations = append(violations, v...)
	}
	if len(violations) > 0 {
		fmt.Fprintln(os.Stderr, "gosree-gate: link archive verification failed:")
		for _, v := range violations {
			fmt.Fprintf(os.Stderr, "  - %s\n", v)
		}
		return errors.New("link archive verification failed")
	}
	return nil
}

func isGussetTargetDir(dir string) bool {
	s := filepath.ToSlash(filepath.Clean(dir))
	return s == "rust/target/gusset" || strings.HasSuffix(s, "/rust/target/gusset")
}

func addGussetDir(seen map[string]bool, out *[]string, raw string) {
	cleaned := filepath.Clean(raw)
	if !isGussetTargetDir(cleaned) {
		return
	}
	if abs, err := filepath.Abs(cleaned); err == nil {
		cleaned = abs
	}
	if !seen[cleaned] {
		seen[cleaned] = true
		*out = append(*out, cleaned)
	}
}

func scanTokensForGussetDirs(tokens []string, seen map[string]bool, out *[]string) {
	for i := 0; i < len(tokens); i++ {
		tok := strings.Trim(tokens[i], `"'`)
		switch {
		case tok == "-L" && i+1 < len(tokens):
			i++
			addGussetDir(seen, out, strings.Trim(tokens[i], `"'`))
		case strings.HasPrefix(tok, "-L="):
			addGussetDir(seen, out, strings.TrimPrefix(tok, "-L="))
		case strings.HasPrefix(tok, "-L") && len(tok) > 2:
			addGussetDir(seen, out, strings.TrimPrefix(tok, "-L"))
		default:
			if strings.Contains(tok, "rust/target/gusset") && strings.HasSuffix(tok, "libgusset.a") {
				addGussetDir(seen, out, filepath.Dir(tok))
			}
		}
	}
}

var cgoLDFlagPattern = regexp.MustCompile(`"cgo_ldflag"\s*,\s*"(-L[^"]+)"`)

func findGussetLinkDirs(args []string) ([]string, error) {
	seen := make(map[string]bool)
	var dirs []string

	// 1. Scan direct link flags (-L, -extldflags, or direct archive paths).
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-L" && i+1 < len(args):
			i++
			addGussetDir(seen, &dirs, args[i])
		case strings.HasPrefix(a, "-L="):
			addGussetDir(seen, &dirs, strings.TrimPrefix(a, "-L="))
		case strings.HasPrefix(a, "-L") && len(a) > 2:
			addGussetDir(seen, &dirs, strings.TrimPrefix(a, "-L"))
		case a == "-extldflags" && i+1 < len(args):
			i++
			scanTokensForGussetDirs(strings.Fields(args[i]), seen, &dirs)
		case strings.HasPrefix(a, "-extldflags="):
			scanTokensForGussetDirs(strings.Fields(strings.TrimPrefix(a, "-extldflags=")), seen, &dirs)
		case strings.Contains(a, "rust/target/gusset") && strings.HasSuffix(a, "libgusset.a"):
			addGussetDir(seen, &dirs, filepath.Dir(a))
		}
	}

	// 2. Inspect -importcfg package archives for cgo_ldflag entries referencing rust/target/gusset.
	importCfg := getFlagValue(args, "-importcfg")
	if importCfg != "" {
		lines, err := readLines(importCfg)
		if err != nil {
			return nil, fmt.Errorf("cannot read -importcfg %s: %w", importCfg, err)
		}
		marker := []byte("rust/target/gusset")
		for _, line := range lines {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "packagefile ") {
				continue
			}
			rest := strings.TrimPrefix(line, "packagefile ")
			importPath, pkgArchive, ok := strings.Cut(rest, "=")
			if !ok || isStandardImportPath(importPath) {
				continue
			}
			data, err := os.ReadFile(pkgArchive)
			if err != nil || !bytes.Contains(data, marker) {
				continue
			}
			for _, m := range cgoLDFlagPattern.FindAllSubmatch(data, -1) {
				flagVal := string(m[1])
				if strings.HasPrefix(flagVal, "-L") {
					addGussetDir(seen, &dirs, strings.TrimPrefix(flagVal, "-L"))
				}
			}
		}
	}

	sort.Strings(dirs)
	return dirs, nil
}

func verifyStagedArchive(gussetDir string) ([]string, error) {
	archivePath := filepath.Join(gussetDir, "libgusset.a")
	repoRoot := filepath.Dir(filepath.Dir(filepath.Dir(gussetDir)))
	hashFile := filepath.Join(repoRoot, "internal", "gusseterr", "zz_archive_hash.go")
	exportsFile := filepath.Join(repoRoot, "internal", "gusseterr", "exports.txt")

	data, err := os.ReadFile(archivePath)
	if err != nil {
		return nil, fmt.Errorf("cannot read staged archive %s: %w", archivePath, err)
	}

	var violations []string

	// 1. Verify SHA-256 parity with internal/gusseterr/zz_archive_hash.go.
	sum := sha256.Sum256(data)
	gotHash := hex.EncodeToString(sum[:])
	wantHash, err := readArchiveHash(hashFile)
	if err != nil {
		violations = append(violations, fmt.Sprintf("archive hash check failed (%s): %v", hashFile, err))
	} else if gotHash != wantHash {
		violations = append(violations, fmt.Sprintf(
			"%s SHA-256 mismatch: archive is %s, %s expects %s (re-run scripts/stage-gusset.sh)",
			archivePath, gotHash, hashFile, wantHash))
	}

	// 2. Parse ar archive and verify zero LTO sections + collect defined global symbols.
	members, err := parseArchive(archivePath, data)
	if err != nil {
		violations = append(violations, fmt.Sprintf("invalid archive %s: %v", archivePath, err))
		return violations, nil
	}
	if len(members) == 0 {
		violations = append(violations, fmt.Sprintf("archive %s contains no object members", archivePath))
		return violations, nil
	}

	defined := make(map[string]bool)
	for _, m := range members {
		secs, err := objectLTOSections(m.data)
		if err != nil {
			violations = append(violations, fmt.Sprintf("%s(%s): %v", archivePath, m.name, err))
			continue
		}
		if len(secs) > 0 {
			violations = append(violations, fmt.Sprintf(
				"%s(%s): contains disallowed LTO section(s): %s",
				archivePath, m.name, strings.Join(secs, ", ")))
		}
		syms, err := objectDefinedGlobals(m.data)
		if err != nil {
			violations = append(violations, fmt.Sprintf("%s(%s): cannot read symbols: %v", archivePath, m.name, err))
			continue
		}
		for _, s := range syms {
			defined[s] = true
		}
	}

	// 3. Verify all symbols listed in exports.txt are present in libgusset.a.
	exports, err := readExports(exportsFile)
	if err != nil {
		violations = append(violations, fmt.Sprintf("cannot verify exports (%s): %v", exportsFile, err))
	} else {
		for _, sym := range exports {
			if !defined[sym] {
				violations = append(violations, fmt.Sprintf(
					"%s: missing exported symbol %q declared in %s",
					archivePath, sym, exportsFile))
			}
		}
	}

	return violations, nil
}

func readArchiveHash(path string) (string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return "", err
	}
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if name.Name == "ArchiveHash" && i < len(vs.Values) {
					if bl, ok := vs.Values[i].(*ast.BasicLit); ok && bl.Kind == token.STRING {
						return strconv.Unquote(bl.Value)
					}
				}
			}
		}
	}
	return "", fmt.Errorf("const ArchiveHash not found in %s", path)
}

type arMember struct {
	name string
	data []byte
}

func parseArchive(path string, data []byte) ([]arMember, error) {
	const magic, header = "!<arch>\n", 60
	if !bytes.HasPrefix(data, []byte(magic)) {
		return nil, fmt.Errorf("%s is not an ar archive", path)
	}
	var members []arMember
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
				if name, err = gnuArName(name, longNames); err != nil {
					return nil, fmt.Errorf("%s: member at offset %d: %w", path, off, err)
				}
			}
			members = append(members, arMember{name: name, data: body})
		}
		off += header + size + size%2
	}
	return members, nil
}

func gnuArName(field string, table []byte) (string, error) {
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

func disallowedLTOSectionName(name string) bool {
	return strings.HasPrefix(name, ".gnu.lto_") ||
		strings.HasPrefix(name, ".gnu.debuglto_") ||
		strings.HasPrefix(name, ".llvm.lto") ||
		name == ".llvmbc" ||
		name == ".llvmcmd"
}

func disallowedLTOSegment(name string) bool {
	return name == "__LLVM" || name == "__GNU_LTO"
}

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

func objectLTOSections(data []byte) ([]string, error) {
	switch {
	case bytes.HasPrefix(data, []byte("\x7fELF")):
		f, err := elf.NewFile(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("unreadable ELF object: %w", err)
		}
		defer f.Close()
		var out []string
		for _, s := range f.Sections {
			if disallowedLTOSectionName(s.Name) || s.Type == shtLLVMLTO {
				out = append(out, s.Name)
			}
		}
		return out, nil
	case isMachO(data):
		f, err := macho.NewFile(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("unreadable Mach-O object: %w", err)
		}
		defer f.Close()
		var out []string
		for _, l := range f.Loads {
			if seg, ok := l.(*macho.Segment); ok && disallowedLTOSegment(seg.Name) && seg.Nsect == 0 {
				return nil, fmt.Errorf("empty LTO segment %s", seg.Name)
			}
		}
		for _, s := range f.Sections {
			if disallowedLTOSegment(s.Seg) || disallowedLTOSectionName(s.Name) {
				out = append(out, s.Seg+","+s.Name)
			}
		}
		return out, nil
	case bytes.HasPrefix(data, []byte("BC\xc0\xde")), bytes.HasPrefix(data, []byte{0xde, 0xc0, 0x17, 0x0b}):
		return nil, errors.New("raw LLVM bitcode member")
	default:
		return nil, errors.New("member is neither ELF nor Mach-O")
	}
}

func objectDefinedGlobals(data []byte) ([]string, error) {
	var names []string
	switch {
	case bytes.HasPrefix(data, []byte("\x7fELF")):
		f, err := elf.NewFile(bytes.NewReader(data))
		if err != nil {
			return nil, err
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
			return nil, err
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
					if trimmed, ok := strings.CutPrefix(s.Name, "_"); ok {
						names = append(names, trimmed)
					}
				}
			}
		}
	default:
		return nil, errors.New("member is neither ELF nor Mach-O")
	}
	return names, nil
}
