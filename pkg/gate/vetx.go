package gate

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis/unitchecker"
	"golang.org/x/tools/go/gcexportdata"
)

const (
	// GateCacheEnvVar overrides the sidecar .vetx cache directory.
	GateCacheEnvVar = "GOSREE_GATE_CACHE"
	// UnitcheckerChildEnv marks the internal built-in unitchecker child process.
	UnitcheckerChildEnv = "GOSREE_GATE_UNITCHECKER"

	vetxMagic            = "vetx"
	arArchiveMagic       = "!<arch>\n"
	arHeaderSize         = 60
	maxPkgDefHeaderBytes = 8192
)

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
	if dir := strings.TrimSpace(os.Getenv(GateCacheEnvVar)); dir != "" {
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
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()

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

	if _, err := io.Copy(tmp, src); err != nil {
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

// synthesizeTypesOnlyVetx reads Go compiler export data from archivePath (.a)
// and writes a valid unitchecker .vetx file containing those types and empty
// facts atomically to dstPath. Used for exempt standard library packages and
// explicitly skipped third-party modules.
func synthesizeTypesOnlyVetx(archivePath, pkgPath, dstPath string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("failed to open archive %q for %q: %w", archivePath, pkgPath, err)
	}
	defer f.Close()

	r, err := gcexportdata.NewReader(f)
	if err != nil {
		return fmt.Errorf("failed to locate export data in %q for %q: %w", archivePath, pkgPath, err)
	}

	fset := token.NewFileSet()
	imports := make(map[string]*types.Package)
	pkg, err := gcexportdata.Read(r, fset, imports, pkgPath)
	if err != nil {
		return fmt.Errorf("failed to read export data from %q for %q: %w", archivePath, pkgPath, err)
	}

	var encoded bytes.Buffer
	if err := gcexportdata.Write(&encoded, fset, pkg); err != nil {
		return fmt.Errorf("failed to encode export data for %q: %w", pkgPath, err)
	}
	raw := encoded.Bytes()
	if len(raw) == 0 || raw[0] != 'i' {
		return fmt.Errorf("unexpected gcexportdata.Write output for %q", pkgPath)
	}
	typesData := raw[1:]

	var out bytes.Buffer
	out.Grow(12 + len(typesData))
	out.WriteString(vetxMagic)
	var hdr [8]byte
	binary.LittleEndian.PutUint32(hdr[0:4], uint32(len(typesData)))
	binary.LittleEndian.PutUint32(hdr[4:8], 0)
	out.Write(hdr[:])
	out.Write(typesData)

	return writeFileAtomic(dstPath, out.Bytes())
}

// resolveImportsWithoutImportCfg handles direct `compile` invocations that do
// not pass -importcfg (such as standalone unit tests) by parsing imports from
// goFiles and resolving standard library export archives via `go list -export`.
func resolveImportsWithoutImportCfg(goFiles []string, goroot string, environ []string) (map[string]string, map[string]string, error) {
	importMap := make(map[string]string)
	pkgFiles := make(map[string]string)
	fset := token.NewFileSet()

	needSet := make(map[string]bool)
	for _, f := range goFiles {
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
		if IsStdlibPackage(p, goroot) {
			stdNeed = append(stdNeed, p)
		}
	}
	if len(stdNeed) == 0 {
		return importMap, pkgFiles, nil
	}

	args := append([]string{"list", "-export", "-f", "{{.ImportPath}}={{.Export}}"}, stdNeed...)
	cmd := exec.Command("go", args...)
	cmd.Env = CleanEnv(environ)
	out, err := cmd.Output()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to resolve standard library exports without -importcfg: %w", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		p, exp, ok := strings.Cut(line, "=")
		if ok && p != "" && exp != "" {
			importMap[p] = p
			pkgFiles[p] = exp
		}
	}
	return importMap, pkgFiles, nil
}

func buildUnitcheckerConfig(
	inv CompileInvocation,
	pol *Policy,
	goroot string,
	environ []string,
	fingerprint string,
	cacheDir string,
	vetxOut string,
	vetxOnly bool,
) (*unitchecker.Config, error) {
	var (
		importMap map[string]string
		pkgFiles  map[string]string
		err       error
	)
	if inv.ImportCfg != "" {
		importMap, pkgFiles, err = parseImportCfg(inv.ImportCfg)
		if err != nil {
			return nil, err
		}
	} else {
		importMap, pkgFiles, err = resolveImportsWithoutImportCfg(inv.GoFiles, goroot, environ)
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

	for _, dep := range pkgPaths {
		archivePath := pkgFiles[dep]
		if _, exists := importMap[dep]; !exists {
			importMap[dep] = dep
		}
		isStd := IsStdlibPackage(dep, goroot)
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
		// analyzer facts by design, so synthesize a types-only .vetx from their .a.
		if isStd || pol.ModeFor(dep) == ModeSkip {
			if err := synthesizeTypesOnlyVetx(archivePath, dep, cachedPath); err != nil {
				return nil, fmt.Errorf("failed to prepare export data for %q: %w", dep, err)
			}
			packageVetx[dep] = cachedPath
			continue
		}

		// Fail closed on missing sidecar facts for analyzed packages (e.g., evicted
		// sidecar cache while GOCACHE still retained the compiled .a file).
		return nil, fmt.Errorf(
			"missing cached facts (.vetx) for imported package %q (archive %s, cache path %s); rebuild with 'go build -a' or clear GOCACHE to regenerate facts",
			dep, archivePath, cachedPath,
		)
	}

	pkgPath := inv.PkgPath
	if pkgPath == "" {
		pkgPath = "main"
	}

	goVersion := inv.Lang
	if goVersion != "" && !strings.HasPrefix(goVersion, "go") {
		goVersion = "go" + goVersion
	}

	absFiles := make([]string, len(inv.GoFiles))
	for i, f := range inv.GoFiles {
		abs, err := filepath.Abs(f)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve path %q: %w", f, err)
		}
		absFiles[i] = abs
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

func runUnitchecker(cfg Config, toolBin, cfgPath string) error {
	var cmd *exec.Cmd
	if toolBin != "" {
		cmd = exec.Command(toolBin, cfgPath)
		cmd.Env = CleanEnv(cfg.environ())
	} else {
		self, err := os.Executable()
		if err != nil {
			return fmt.Errorf("cannot locate %s executable for built-in unitchecker: %w", cfg.name(), err)
		}
		cmd = exec.Command(self, cfgPath)
		cmd.Env = append(CleanEnv(cfg.environ()), UnitcheckerChildEnv+"=1")
	}
	cmd.Stdout = cfg.stdout()
	cmd.Stderr = cfg.stderr()
	return cmd.Run()
}
