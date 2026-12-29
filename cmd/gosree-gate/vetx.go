package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis/unitchecker"
	"golang.org/x/tools/go/gcexportdata"

	"github.com/bharathvbcr/gosree/internal/stdlib"
)

const (
	gateCacheEnvVar      = "GOSREE_GATE_CACHE"
	unitcheckerChildEnv  = "GOSREE_GATE_UNITCHECKER"
	vetxMagic            = "vetx"
	vetxHeaderSize       = len(vetxMagic) + 8 // the magic and the sizes of the types and the facts
	arArchiveMagic       = "!<arch>\n"
	arHeaderSize         = 60
	maxPkgDefHeaderBytes = 8192
)

type compileArgs struct {
	pkgPath      string
	lang         string
	outFile      string
	importCfg    string
	buildID      string
	std          bool
	versionQuery bool
	race         bool
	msan         bool
	asan         bool
	goFiles      []string
	// notSource holds positional arguments that do not name a .go file, as well as @ response files
	// found in flag-value positions. The compiler reads positional arguments as Go source and expands
	// standalone @ arguments before flag parsing, so the gate refuses these.
	notSource []string
}

// compileValueFlags lists cmd/compile flags that consume the following argument
// when not written in -flag=value form.
var compileValueFlags = map[string]bool{
	"-D":              true,
	"-I":              true,
	"-asmhdr":         true,
	"-bench":          true,
	"-blockprofile":   true,
	"-buildid":        true,
	"-c":              true,
	"-coveragecfg":    true,
	"-cpuprofile":     true,
	"-d":              true,
	"-embedcfg":       true,
	"-env":            true,
	"-exportpipe":     true,
	"-gendwarfinl":    true,
	"-goversion":      true,
	"-importcfg":      true,
	"-importmap":      true,
	"-installsuffix":  true,
	"-json":           true,
	"-lang":           true,
	"-linkobj":        true,
	"-memprofile":     true,
	"-memprofilerate": true,
	"-mutexprofile":   true,
	"-o":              true,
	"-p":              true,
	"-pgoprofile":     true,
	"-spectre":        true,
	"-symabis":        true,
	"-traceprofile":   true,
	"-trimpath":       true,
}

func normalizeFlag(a string) string {
	if strings.HasPrefix(a, "--") && len(a) > 2 {
		return a[1:]
	}
	return a
}

// parseCompileArgs splits a compile command line as the compiler's flag package does: flags end at
// "--" or at the first positional argument, and everything after that is a source file.
func parseCompileArgs(args []string) compileArgs {
	var ca compileArgs
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			ca.addSources(args[i+1:])
			break
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			norm := normalizeFlag(a)
			if eq := strings.IndexByte(norm, '='); eq >= 0 {
				flagName := norm[:eq]
				val := norm[eq+1:]
				switch flagName {
				case "-V":
					ca.versionQuery = true
				case "-std", "-race", "-msan", "-asan":
					if b, err := strconv.ParseBool(val); err == nil {
						ca.setBool(flagName, b)
					}
				case "-p":
					ca.pkgPath = val
				case "-lang":
					ca.lang = val
				case "-o":
					ca.outFile = val
				case "-importcfg":
					ca.importCfg = val
				case "-buildid":
					ca.buildID = val
				}
				continue
			}
			if ca.setBool(norm, true) {
				continue
			}
			if norm == "-V" {
				ca.versionQuery = true
				continue
			}
			if compileValueFlags[norm] && i+1 < len(args) {
				val := args[i+1]
				i++
				if strings.HasPrefix(val, "@") {
					ca.notSource = append(ca.notSource, val)
					continue
				}
				switch norm {
				case "-p":
					ca.pkgPath = val
				case "-lang":
					ca.lang = val
				case "-o":
					ca.outFile = val
				case "-importcfg":
					ca.importCfg = val
				case "-buildid":
					ca.buildID = val
				}
			}
			continue
		}
		ca.addSources(args[i:])
		break
	}
	return ca
}

// setBool sets the boolean flag name to v and reports whether the gate uses that flag.
func (ca *compileArgs) setBool(name string, v bool) bool {
	switch name {
	case "-std":
		ca.std = v
	case "-race":
		ca.race = v
	case "-msan":
		ca.msan = v
	case "-asan":
		ca.asan = v
	default:
		return false
	}
	return true
}

// addSources records positional arguments. "@name" is a response file the compiler expands into more
// arguments, so it is never a source file, even when it ends in .go.
func (ca *compileArgs) addSources(args []string) {
	for _, a := range args {
		if strings.HasSuffix(a, ".go") && !strings.HasPrefix(a, "@") {
			ca.goFiles = append(ca.goFiles, a)
		} else {
			ca.notSource = append(ca.notSource, a)
		}
	}
}

func parseImportCfg(path string) (importMap map[string]string, pkgFiles map[string]string, err error) {
	importMap = make(map[string]string)
	pkgFiles = make(map[string]string)

	f, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to open importcfg %q: %w", path, err)
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	// Allow long paths in importcfg.
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		verb, rest, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		rest = strings.TrimSpace(rest)
		k, v, ok := strings.Cut(rest, "=")
		if !ok {
			return nil, nil, fmt.Errorf("invalid importcfg line %d in %q: %q", lineNo, path, line)
		}
		switch verb {
		case "importmap":
			importMap[k] = v
		case "packagefile":
			pkgFiles[k] = v
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, nil, fmt.Errorf("failed reading importcfg %q: %w", path, err)
	}
	return importMap, pkgFiles, nil
}

func resolveCacheDir() string {
	if dir := strings.TrimSpace(os.Getenv(gateCacheEnvVar)); dir != "" {
		return dir
	}
	return defaultCacheDir()
}

// resolveAttestDir returns the directory for cgo attestations. A relative GOSREE_GATE_CACHE is not
// used for them: the cgo step would resolve it inside GOROOT, where compile never looks.
func resolveAttestDir() string {
	if dir := resolveCacheDir(); filepath.IsAbs(dir) {
		return dir
	}
	return defaultCacheDir()
}

func defaultCacheDir() string {
	if gocache := strings.TrimSpace(os.Getenv("GOCACHE")); gocache != "" && gocache != "off" {
		return filepath.Join(gocache, "gosree-vetx")
	}
	if userCache, err := os.UserCacheDir(); err == nil && userCache != "" {
		return filepath.Join(userCache, "gosree-gate", "vetx")
	}
	return filepath.Join(os.TempDir(), "gosree-gate-vetx")
}

// actionIDPrefix returns the leading actionID segment of a Go buildID
// ("actionID/contentID" -> "actionID").
func actionIDPrefix(buildID string) string {
	buildID = strings.TrimSpace(buildID)
	if buildID == "" {
		return ""
	}
	if i := strings.IndexByte(buildID, '/'); i >= 0 {
		return buildID[:i]
	}
	return buildID
}

// readArchiveKey extracts a stable cache key for a compiled .a archive.
// It prefers the actionID prefix from the embedded `build id "..."` line inside
// __.PKGDEF (which is invariant across cmd/go's internal `buildid -w` step),
// falling back to the SHA-256 of the archive bytes if no build ID is present.
func readArchiveKey(archivePath string) (string, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	buf := make([]byte, maxPkgDefHeaderBytes)
	n, err := io.ReadFull(f, buf)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return "", err
	}
	head := buf[:n]

	if bytes.HasPrefix(head, []byte(arArchiveMagic)) && len(head) > len(arArchiveMagic)+arHeaderSize {
		body := head[len(arArchiveMagic)+arHeaderSize:]
		for _, rawLine := range bytes.Split(body, []byte("\n")) {
			line := string(bytes.TrimSpace(rawLine))
			if strings.HasPrefix(line, "$$") {
				break
			}
			if strings.HasPrefix(line, "build id ") {
				if q, err := strconv.Unquote(strings.TrimSpace(strings.TrimPrefix(line, "build id "))); err == nil {
					if aid := actionIDPrefix(q); aid != "" {
						return "bid:" + aid, nil
					}
				}
			}
		}
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

func vetxCachePath(cacheDir, fingerprint, pkgPath, archiveKey string) string {
	sum := sha256.Sum256([]byte(fingerprint + "\x00" + pkgPath + "\x00" + archiveKey))
	key := hex.EncodeToString(sum[:])
	return filepath.Join(cacheDir, key[:2], key+".vetx")
}

func writeFileAtomic(dstPath string, data []byte) error {
	dir := filepath.Dir(dstPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".vetx-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dstPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func commitFileAtomic(srcPath, dstPath string) error {
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return err
	}
	return writeFileAtomic(dstPath, data)
}

// errPrivateExportData reports that an archive holds export data only the compiler can read. From Go
// 1.28 that is every archive the compiler writes: the go command has a separate file of type
// information for other tools, the one "go list -export" names.
var errPrivateExportData = errors.New("the compiler's archive has no type information for other tools")

// synthesizeTypesOnlyVetx reads the export data in path, an archive of the Go compiler (.a) or a file
// named by "go list -export", and writes a valid unitchecker .vetx file containing those types and
// empty facts atomically to dstPath. Used for exempt standard library packages and explicitly
// skipped third-party modules. The error is errPrivateExportData when path is an archive without
// type information for other tools.
func synthesizeTypesOnlyVetx(path, pkgPath, dstPath string) error {
	r, close, err := openExportData(path)
	if err != nil {
		return fmt.Errorf("failed to locate export data in %q for %q: %w", path, pkgPath, err)
	}
	defer close()

	fset := token.NewFileSet()
	pkg, err := gcexportdata.Read(r, fset, make(map[string]*types.Package), pkgPath)
	if err != nil {
		return fmt.Errorf("failed to read export data from %q for %q: %w", path, pkgPath, err)
	}
	return writeTypesOnlyVetx(fset, pkg, dstPath)
}

// openExportData positions a reader at the export data of the file path.
func openExportData(path string) (r io.Reader, close func(), err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
		}
	}()
	//lint:ignore SA1019 path can be a compiler-produced .a archive, which requires NewReader until Go 1.29
	data, err := gcexportdata.NewReader(f)
	if err != nil {
		return nil, nil, err
	}
	// 'i' is the indexed format, which gcexportdata.Write and "go list -export" write, and 'u' the
	// unified format of the compilers before Go 1.28.
	var kind [1]byte
	if _, err := io.ReadFull(data, kind[:]); err != nil {
		return nil, nil, err
	}
	if kind[0] != 'i' && kind[0] != 'u' {
		return nil, nil, errPrivateExportData
	}
	return io.MultiReader(bytes.NewReader(kind[:]), data), func() { _ = f.Close() }, nil
}

// writeTypesOnlyVetx writes a unitchecker .vetx file with the types of pkg and no facts. The types
// are what gcexportdata.Write writes, the encoding unitchecker of the same x/tools version reads.
func writeTypesOnlyVetx(fset *token.FileSet, pkg *types.Package, dstPath string) error {
	var encoded bytes.Buffer
	if err := gcexportdata.Write(&encoded, fset, pkg); err != nil {
		return fmt.Errorf("failed to encode export data for %q: %w", pkg.Path(), err)
	}
	data := make([]byte, 0, vetxHeaderSize+encoded.Len())
	data = append(data, vetxMagic...)
	data = binary.LittleEndian.AppendUint32(data, uint32(encoded.Len()))
	data = binary.LittleEndian.AppendUint32(data, 0)
	data = append(data, encoded.Bytes()...)
	return writeFileAtomic(dstPath, data)
}

// readVetxTypes reads the types of a .vetx file, written by unitchecker or by writeTypesOnlyVetx.
func readVetxTypes(path string, fset *token.FileSet, imports map[string]*types.Package, pkgPath string) (*types.Package, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(data) < vetxHeaderSize || string(data[:len(vetxMagic)]) != vetxMagic {
		return nil, fmt.Errorf("%s is not a .vetx file", path)
	}
	size := binary.LittleEndian.Uint32(data[len(vetxMagic):])
	data = data[vetxHeaderSize:]
	if uint64(size) > uint64(len(data)) {
		return nil, fmt.Errorf("%s is truncated", path)
	}
	return gcexportdata.Read(bytes.NewReader(data[:size]), fset, imports, pkgPath)
}

// goCommand returns the go command of the toolchain at goroot, or "go" when it has none.
func goCommand(goroot string) string {
	if goroot == "" {
		return "go"
	}
	name := filepath.Join(goroot, "bin", "go")
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if fi, err := os.Stat(name); err == nil && fi.Mode().IsRegular() {
		return name
	}
	return "go"
}

// listExports asks the go command for the files with the export data of the packages pkgPaths, by
// package path, in the build that ca is a step of. The sanitizer flags of that build decide whether
// runtime/asan and runtime/msan exist. The compiler is told of them, but not of -tags.
//
// All of pkgPaths are in the standard library, so the module of the build has no say: the build may
// have been told to use another one, or none, on a command line that the gate does not see. With
// GO111MODULE=off the go command reads no go.mod, go.work or vendor directory and does not switch to
// another toolchain. It still runs in the directory of the build, for relative paths in GOFLAGS.
func listExports(goroot string, ca compileArgs, pkgPaths []string) (map[string]string, error) {
	args := []string{
		"list", "-export", "-f", "{{.ImportPath}}={{.Export}}",
		fmt.Sprintf("-race=%t", ca.race), fmt.Sprintf("-msan=%t", ca.msan), fmt.Sprintf("-asan=%t", ca.asan),
		// GOFLAGS can hold flags meant for other commands. Undo those that change what this one prints.
		"-json=false", "-n=false", "-m=false", "-find=false", "-test=false", "-u=false", "-versions=false", "-retracted=false", "-reuse=",
		"-mod=", "-modfile=",
		"--",
	}
	cmd := exec.Command(goCommand(goroot), append(args, pkgPaths...)...)
	cmd.Env = append(cleanEnv(), "GO111MODULE=off")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list -export: %w\n%s", err, bytes.TrimSpace(stderr.Bytes()))
	}
	exports := make(map[string]string, len(pkgPaths))
	for line := range strings.Lines(string(out)) {
		if p, file, ok := strings.Cut(strings.TrimSpace(line), "="); ok && p != "" && file != "" {
			exports[p] = file
		}
	}
	return exports, nil
}

// synthesizeStdVetx writes the .vetx files of standard library packages whose archives have no type
// information for other tools: dst has the path of the file to write for each package path.
func synthesizeStdVetx(goroot string, ca compileArgs, dst map[string]string) error {
	if len(dst) == 0 {
		return nil
	}
	pkgPaths := slices.Sorted(maps.Keys(dst))
	exports, err := listExports(goroot, ca, pkgPaths)
	if err != nil {
		return fmt.Errorf("failed to prepare export data for %q: %w", pkgPaths, err)
	}
	for _, p := range pkgPaths {
		file := exports[p]
		if file == "" {
			return fmt.Errorf("failed to prepare export data for %q: go list -export names no file", p)
		}
		if err := synthesizeTypesOnlyVetx(file, p, dst[p]); err != nil {
			return fmt.Errorf("failed to prepare export data for %q: %w", p, err)
		}
	}
	return nil
}

// hasTestFiles reports whether ca compiles a package together with the tests in it. The go command
// lists only the types of the package without them.
func (ca compileArgs) hasTestFiles() bool {
	return slices.ContainsFunc(ca.goFiles, func(f string) bool { return strings.HasSuffix(f, "_test.go") })
}

// recordTypes records the types of a package that ca has compiled without analysis, where its
// importers need that.
func recordTypes(ca compileArgs, goroot string, pol *Policy, fingerprint, cacheDir string) {
	if !skippedNeedsVetx(ca) {
		return
	}
	if err := writeSkippedVetx(ca, goroot, pol, fingerprint, cacheDir); err != nil {
		// Only an analyzed package that imports this one needs its types. The gate stops at that
		// package, so say here why it will.
		fmt.Fprintf(os.Stderr, "gosree-gate: no type information for package %s: %v\n", ca.pkgPath, err)
	}
}

// skippedNeedsVetx reports whether the types of the package that ca has compiled unanalyzed must be
// recorded now, because its importers cannot read them from its archive.
func skippedNeedsVetx(ca compileArgs) bool {
	if ca.outFile == "" || ca.pkgPath == "" || ca.pkgPath == "main" {
		return false
	}
	_, close, err := openExportData(ca.outFile)
	if err == nil {
		close()
	}
	return errors.Is(err, errPrivateExportData)
}

// writeSkippedVetx type-checks the declarations of a package that is not analyzed, from the source
// files the compiler was given, and writes its types, without facts, to the sidecar cache.
func writeSkippedVetx(ca compileArgs, goroot string, pol *Policy, fingerprint, cacheDir string) error {
	dst := sidecarPath(ca, fingerprint, cacheDir)
	if dst == "" {
		return errors.New("its archive has no key")
	}
	cfg, err := buildUnitcheckerConfig(ca, goroot, pol, fingerprint, cacheDir, dst, true)
	if err != nil {
		return err
	}
	fset := token.NewFileSet()
	files := make([]*ast.File, len(cfg.GoFiles))
	for i, name := range cfg.GoFiles {
		if files[i], err = parser.ParseFile(fset, name, nil, parser.SkipObjectResolution); err != nil {
			return err
		}
	}
	imports := make(map[string]*types.Package)
	conf := types.Config{
		GoVersion:        cfg.GoVersion,
		Sizes:            types.SizesFor("gc", build.Default.GOARCH),
		IgnoreFuncBodies: true, // export data has none
		Importer: importerFunc(func(path string) (*types.Package, error) {
			if path == "unsafe" {
				return types.Unsafe, nil
			}
			pkgPath, ok := cfg.ImportMap[path]
			if !ok {
				return nil, fmt.Errorf("cannot resolve import %q", path)
			}
			if pkg := imports[pkgPath]; pkg != nil && pkg.Complete() {
				return pkg, nil
			}
			return readVetxTypes(cfg.PackageVetx[pkgPath], fset, imports, pkgPath)
		}),
	}
	pkg, err := conf.Check(cfg.ImportPath, fset, files, nil)
	if err != nil {
		return err
	}
	return writeTypesOnlyVetx(fset, pkg, dst)
}

type importerFunc func(path string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) { return f(path) }

// sidecarPath returns the sidecar cache file of the package that ca has compiled, or "" when
// neither its build ID nor its archive gives a key.
func sidecarPath(ca compileArgs, fingerprint, cacheDir string) string {
	pkgPath := ca.pkgPath
	if pkgPath == "" {
		pkgPath = "main"
	}
	if aid := actionIDPrefix(ca.buildID); aid != "" {
		return vetxCachePath(cacheDir, fingerprint, pkgPath, "bid:"+aid)
	}
	if ca.outFile != "" {
		if k, err := readArchiveKey(ca.outFile); err == nil {
			return vetxCachePath(cacheDir, fingerprint, pkgPath, k)
		}
	}
	return ""
}

// resolveImportsWithoutImportCfg handles direct `compile` invocations that do
// not pass -importcfg (such as standalone unit tests) by parsing imports from
// ca.goFiles and resolving standard library export archives via `go list -export`.
func resolveImportsWithoutImportCfg(ca compileArgs, goroot string) (map[string]string, map[string]string, error) {
	importMap := make(map[string]string)
	pkgFiles := make(map[string]string)
	fset := token.NewFileSet()

	needSet := make(map[string]bool)
	for _, f := range ca.goFiles {
		astFile, err := parser.ParseFile(fset, f, nil, parser.ImportsOnly)
		if err != nil {
			// Let unitchecker report the syntax error cleanly.
			return importMap, pkgFiles, nil
		}
		for _, imp := range astFile.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err != nil || p == "" || p == "unsafe" || p == "C" {
				continue
			}
			needSet[p] = true
		}
	}
	if len(needSet) == 0 {
		return importMap, pkgFiles, nil
	}

	need := make([]string, 0, len(needSet))
	for p := range needSet {
		need = append(need, p)
	}
	sort.Strings(need)

	// Only resolve standard library packages automatically when -importcfg is absent.
	var stdNeed []string
	for _, p := range need {
		if isStdlibPackage(p, goroot) {
			stdNeed = append(stdNeed, p)
		}
	}
	if len(stdNeed) == 0 {
		return importMap, pkgFiles, nil
	}

	exports, err := listExports(goroot, ca, stdNeed)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to resolve standard library exports without -importcfg: %w", err)
	}
	for p, file := range exports {
		importMap[p] = p
		pkgFiles[p] = file
	}
	return importMap, pkgFiles, nil
}

func buildUnitcheckerConfig(
	ca compileArgs,
	goroot string,
	pol *Policy,
	fingerprint string,
	cacheDir string,
	vetxOut string,
	vetxOnly bool,
) (*unitchecker.Config, error) {
	if goroot == "" {
		goroot = stdlib.ResolveGOROOT("")
	}

	var (
		importMap map[string]string
		pkgFiles  map[string]string
		err       error
	)
	if ca.importCfg != "" {
		importMap, pkgFiles, err = parseImportCfg(ca.importCfg)
		if err != nil {
			return nil, err
		}
	} else {
		importMap, pkgFiles, err = resolveImportsWithoutImportCfg(ca, goroot)
		if err != nil {
			return nil, err
		}
	}

	if importMap == nil {
		importMap = make(map[string]string)
	}
	importMap["unsafe"] = "unsafe"

	standard := make(map[string]bool)
	packageVetx := make(map[string]string, len(pkgFiles))

	pkgPaths := make([]string, 0, len(pkgFiles))
	for p := range pkgFiles {
		pkgPaths = append(pkgPaths, p)
	}
	sort.Strings(pkgPaths)

	stdVetx := make(map[string]string) // standard library packages to ask the go command for
	for _, dep := range pkgPaths {
		archivePath := pkgFiles[dep]
		if _, exists := importMap[dep]; !exists {
			importMap[dep] = dep
		}
		isStd := isStdlibPackage(dep, goroot)
		if isStd {
			standard[dep] = true
		}

		archiveKey, err := readArchiveKey(archivePath)
		if err != nil {
			return nil, fmt.Errorf("failed to read archive key for imported package %q (%s): %w", dep, archivePath, err)
		}

		cachedPath := vetxCachePath(cacheDir, fingerprint, dep, archiveKey)
		if fi, statErr := os.Stat(cachedPath); statErr == nil && fi.Mode().IsRegular() {
			packageVetx[dep] = cachedPath
			continue
		}

		// Cache miss: standard library and explicitly skipped packages have no
		// analyzer facts by design, so synthesize a types-only .vetx from their .a. If only the
		// compiler can read that archive, the go command has the types of a standard library
		// package; those of a skipped package depend on the flags of this build, which the gate
		// does not know, and were recorded when it was compiled (writeSkippedVetx).
		if isStd || pol.ModeFor(dep) == ModeSkip {
			err := synthesizeTypesOnlyVetx(archivePath, dep, cachedPath)
			if isStd && errors.Is(err, errPrivateExportData) {
				stdVetx[dep] = cachedPath
				err = nil
			}
			if err != nil && !errors.Is(err, errPrivateExportData) {
				return nil, fmt.Errorf("failed to prepare export data for %q: %w", dep, err)
			}
			if err == nil {
				packageVetx[dep] = cachedPath
				continue
			}
		}

		// Fail closed on missing sidecar facts for analyzed packages (e.g., evicted
		// sidecar cache while GOCACHE still retained the compiled .a file), and on missing
		// types of skipped ones.
		return nil, fmt.Errorf(
			"missing cached facts (.vetx) for imported package %q (archive %s, cache path %s); rebuild with 'go build -a' or clear GOCACHE to regenerate facts",
			dep, archivePath, cachedPath,
		)
	}
	if err := synthesizeStdVetx(goroot, ca, stdVetx); err != nil {
		return nil, err
	}

	pkgPath := ca.pkgPath
	if pkgPath == "" {
		pkgPath = "main"
	}

	goVersion := ca.lang
	if goVersion != "" && !strings.HasPrefix(goVersion, "go") {
		goVersion = "go" + goVersion
	}

	absFiles := make([]string, len(ca.goFiles))
	for i, f := range ca.goFiles {
		if abs, err := filepath.Abs(f); err == nil {
			absFiles[i] = abs
		} else {
			absFiles[i] = f
		}
	}

	return &unitchecker.Config{
		ID:          pkgPath,
		ImportPath:  pkgPath,
		GoVersion:   goVersion,
		GoFiles:     absFiles,
		ImportMap:   importMap,
		PackageFile: pkgFiles,
		Standard:    standard,
		PackageVetx: packageVetx,
		VetxOnly:    vetxOnly,
		VetxOutput:  vetxOut,
	}, nil
}

func writeUnitcheckerConfig(cfg *unitchecker.Config, path string) error {
	data, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

func withGOROOT(env []string, goroot string) []string {
	if goroot == "" {
		return env
	}
	out := make([]string, 0, len(env)+1)
	for _, e := range env {
		if strings.HasPrefix(e, "GOROOT=") {
			continue
		}
		out = append(out, e)
	}
	return append(out, "GOROOT="+goroot)
}

func runUnitchecker(gosreeBin, cfgPath, goroot string) error {
	env := withGOROOT(cleanEnv(), goroot)
	var cmd *exec.Cmd
	if gosreeBin != "" {
		cmd = exec.Command(gosreeBin, cfgPath)
		cmd.Env = env
	} else {
		self, err := os.Executable()
		if err != nil {
			return fmt.Errorf("cannot locate gosree-gate executable for in-process unitchecker: %w", err)
		}
		cmd = exec.Command(self, cfgPath)
		cmd.Env = append(env, unitcheckerChildEnv+"=1")
	}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}
