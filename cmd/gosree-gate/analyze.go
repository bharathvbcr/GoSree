package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/gcexportdata"
	"golang.org/x/tools/go/packages"

	"github.com/bharathvbcr/gosree/internal/annot"
	"github.com/bharathvbcr/gosree/passes/borrow"
	"github.com/bharathvbcr/gosree/passes/errcheck"
	"github.com/bharathvbcr/gosree/passes/ownership"
	"github.com/bharathvbcr/gosree/passes/unsafeban"
)

// importCfgData holds parsed mappings from a Go compiler -importcfg file.
type importCfgData struct {
	importMap map[string]string
	pkgFiles  map[string]string
}

func parseImportCfg(path string) (importCfgData, error) {
	out := importCfgData{
		importMap: make(map[string]string),
		pkgFiles:  make(map[string]string),
	}
	f, err := os.Open(path)
	if err != nil {
		return out, err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	// Allow long lines for deep paths.
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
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
			continue
		}
		switch verb {
		case "importmap":
			out.importMap[k] = v
		case "packagefile":
			out.pkgFiles[k] = v
		}
	}
	return out, sc.Err()
}

// extractActionID extracts the leading action ID segment from a Go build ID ("actionID/.../contentID").
func extractActionID(buildID string) string {
	buildID = strings.TrimSpace(buildID)
	if buildID == "" {
		return ""
	}
	if i := strings.IndexByte(buildID, '/'); i >= 0 {
		return buildID[:i]
	}
	return buildID
}

// readArchiveBuildID reads the Go build ID from a compiled .a archive header without spawning
// subprocesses, falling back to a SHA-256 content digest if no build ID header is present.
func readArchiveBuildID(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	var hdr [4096]byte
	n, err := f.Read(hdr[:])
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	chunk := hdr[:n]
	const marker = "\nbuild id \""
	if idx := bytes.Index(chunk, []byte(marker)); idx >= 0 {
		rest := chunk[idx+len(marker):]
		if end := bytes.IndexByte(rest, '"'); end > 0 {
			return string(rest[:end]), nil
		}
	}

	// Fallback: hash file contents deterministically.
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))[:24], nil
}

type archiveIDEntry struct {
	size    int64
	modNano int64
	buildID string
}

// daemonEngine holds shared in-memory caches, fact store, and synchronization primitives
// across all concurrent compile requests handled by one local analysis daemon.
type daemonEngine struct {
	facts *FactStore

	archiveMu  sync.RWMutex
	archiveIDs map[string]archiveIDEntry // archive path -> cached buildID

	// typeMu protects fset, imports, and pkgBuildIDs.
	// Write lock is taken briefly when loading new .a export data via gcexportdata.Read or
	// invalidating stale build IDs; Read lock is held during concurrent type-checking & analysis.
	typeMu      sync.RWMutex
	fset        *token.FileSet
	imports     map[string]*types.Package
	pkgBuildIDs map[string]string // pkgPath -> full buildID loaded into imports

	// gussetMu serializes errcheck / native Gusset FFI calls for strict thread-safety.
	gussetMu sync.Mutex
}

func newDaemonEngine(factCacheDir string) *daemonEngine {
	return &daemonEngine{
		facts:       NewFactStore(factCacheDir),
		archiveIDs:  make(map[string]archiveIDEntry),
		fset:        token.NewFileSet(),
		imports:     make(map[string]*types.Package),
		pkgBuildIDs: make(map[string]string),
	}
}

func (e *daemonEngine) getArchiveBuildID(path string) (string, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	size := fi.Size()
	modNano := fi.ModTime().UnixNano()

	e.archiveMu.RLock()
	if entry, ok := e.archiveIDs[path]; ok && entry.size == size && entry.modNano == modNano {
		e.archiveMu.RUnlock()
		return entry.buildID, nil
	}
	e.archiveMu.RUnlock()

	bid, err := readArchiveBuildID(path)
	if err != nil {
		return "", err
	}

	e.archiveMu.Lock()
	e.archiveIDs[path] = archiveIDEntry{size: size, modNano: modNano, buildID: bid}
	e.archiveMu.Unlock()
	return bid, nil
}

// Analyze executes the five GoSree analyzers on the target package described by req.
func (e *daemonEngine) Analyze(req AnalyzeRequest) AnalyzeResponse {
	pid := os.Getpid()
	if req.PolicyMode == PolicySkip {
		return AnalyzeResponse{OK: true, ExitCode: exitClean, Analyzed: false, DaemonPID: pid}
	}
	if len(req.GoFiles) == 0 {
		return AnalyzeResponse{OK: true, ExitCode: exitClean, Analyzed: false, DaemonPID: pid}
	}

	// Merge importcfg file (if provided and maps weren't pre-populated).
	importMap := req.ImportMap
	pkgFiles := req.PkgFiles
	if req.ImportCfg != "" && len(pkgFiles) == 0 {
		cfg, err := parseImportCfg(req.ImportCfg)
		if err != nil {
			return AnalyzeResponse{
				OK:        false,
				ExitCode:  exitFindings,
				Error:     fmt.Sprintf("gosree-gate: failed to parse importcfg %s: %v", req.ImportCfg, err),
				DaemonPID: pid,
			}
		}
		importMap = cfg.importMap
		pkgFiles = cfg.pkgFiles
	}

	// Parse target package source files into a local FileSet first to discover direct imports
	// and verify syntax before taking the shared type cache lock.
	// Note: we parse into the shared fset under read-safe token.FileSet (FileSet has its own mutex)
	// so positions match imported types consistently.
	e.typeMu.RLock()
	fset := e.fset
	e.typeMu.RUnlock()

	astFiles := make([]*ast.File, 0, len(req.GoFiles))
	directImports := make(map[string]bool)
	for _, file := range req.GoFiles {
		af, err := parser.ParseFile(fset, file, nil, parser.ParseComments)
		if err != nil {
			return AnalyzeResponse{
				OK:        false,
				ExitCode:  exitFindings,
				Error:     fmt.Sprintf("gosree-gate: parse error: %v", err),
				DaemonPID: pid,
			}
		}
		astFiles = append(astFiles, af)
		for _, imp := range af.Imports {
			p := strings.Trim(imp.Path.Value, `"`)
			if p != "" && p != "unsafe" && p != "C" {
				directImports[p] = true
			}
		}
	}

	// Direct manual `compile` invocations (e.g. unit tests) may omit -importcfg.
	// If the package imports non-unsafe packages and no packagefile mappings were provided,
	// fall back to packages.Load for that invocation.
	if len(pkgFiles) == 0 && len(directImports) > 0 {
		return e.analyzeViaPackagesLoad(req)
	}

	// Resolve build IDs and action IDs for all packages in packagefile.
	depBuildIDs := make(map[string]string, len(pkgFiles))
	depActionIDs := make(map[string]string, len(pkgFiles))
	for p, archive := range pkgFiles {
		bid, err := e.getArchiveBuildID(archive)
		if err != nil {
			return AnalyzeResponse{
				OK:        false,
				ExitCode:  exitFindings,
				Error:     fmt.Sprintf("gosree-gate: read archive %s for %s: %v", archive, p, err),
				DaemonPID: pid,
			}
		}
		depBuildIDs[p] = bid
		depActionIDs[p] = extractActionID(bid)
	}

	// Ensure all direct imports (and their transitive imports in packagefile) are loaded into
	// the canonical gcexportdata type cache with matching build IDs.
	if err := e.ensureImportsLoaded(directImports, importMap, pkgFiles, depBuildIDs); err != nil {
		return AnalyzeResponse{
			OK:        false,
			ExitCode:  exitFindings,
			Error:     fmt.Sprintf("gosree-gate: load imported types: %v", err),
			DaemonPID: pid,
		}
	}

	// Hold RLock on type cache while type-checking and analyzing so concurrent gcexportdata.Read
	// calls cannot mutate incomplete packages or reset the cache mid-analysis.
	e.typeMu.RLock()
	defer e.typeMu.RUnlock()

	pkgPath := req.PkgPath
	if pkgPath == "" && len(astFiles) > 0 {
		pkgPath = astFiles[0].Name.Name
	}

	info := &types.Info{
		Types:        make(map[ast.Expr]types.TypeAndValue),
		Instances:    make(map[*ast.Ident]types.Instance),
		Defs:         make(map[*ast.Ident]types.Object),
		Uses:         make(map[*ast.Ident]types.Object),
		Implicits:    make(map[ast.Node]types.Object),
		Selections:   make(map[*ast.SelectorExpr]*types.Selection),
		Scopes:       make(map[ast.Node]*types.Scope),
		FileVersions: make(map[*ast.File]string),
	}

	typesSizes := types.SizesFor(runtime.Compiler, runtime.GOARCH)
	if typesSizes == nil {
		typesSizes = types.SizesFor("gc", runtime.GOARCH)
	}

	var typeErrs []error
	conf := types.Config{
		GoVersion: req.Lang,
		Sizes:     typesSizes,
		Importer:  &cachedImporter{imports: e.imports, importMap: importMap},
		Error: func(err error) {
			typeErrs = append(typeErrs, err)
		},
	}

	pkg, err := conf.Check(pkgPath, e.fset, astFiles, info)
	if err != nil {
		var msg strings.Builder
		fmt.Fprintf(&msg, "gosree-gate: type check failed for %s: %v", pkgPath, err)
		for _, te := range typeErrs {
			if te.Error() != err.Error() {
				fmt.Fprintf(&msg, "\n%v", te)
			}
		}
		return AnalyzeResponse{
			OK:        false,
			ExitCode:  exitFindings,
			Error:     msg.String(),
			DaemonPID: pid,
		}
	}

	// Run the five analyzers in topological order on the target package only.
	diags, runErr := e.runAnalyzers(pkg, e.fset, astFiles, info, typesSizes, depActionIDs, req.ActionID, req.PolicyMode)
	if runErr != nil {
		return AnalyzeResponse{
			OK:        false,
			ExitCode:  exitFindings,
			Error:     fmt.Sprintf("gosree-gate: analysis error on %s: %v", pkgPath, runErr),
			Analyzed:  true,
			DaemonPID: pid,
		}
	}

	if req.PolicyMode == PolicyFactsOnly {
		return AnalyzeResponse{
			OK:        true,
			ExitCode:  exitClean,
			Analyzed:  true,
			DaemonPID: pid,
		}
	}

	if len(diags) > 0 {
		return AnalyzeResponse{
			OK:          false,
			ExitCode:    exitFindings,
			Diagnostics: diags,
			Analyzed:    true,
			DaemonPID:   pid,
		}
	}
	return AnalyzeResponse{
		OK:        true,
		ExitCode:  exitClean,
		Analyzed:  true,
		DaemonPID: pid,
	}
}

type cachedImporter struct {
	imports   map[string]*types.Package
	importMap map[string]string
}

func (ci *cachedImporter) Import(path string) (*types.Package, error) {
	if path == "unsafe" {
		return types.Unsafe, nil
	}
	actual := path
	if mapped, ok := ci.importMap[path]; ok {
		actual = mapped
	}
	if pkg, ok := ci.imports[actual]; ok && pkg.Complete() {
		return pkg, nil
	}
	return nil, fmt.Errorf("package %q (mapped %q) not found in importcfg cache", path, actual)
}

func (ci *cachedImporter) ImportFrom(path, _ string, _ types.ImportMode) (*types.Package, error) {
	return ci.Import(path)
}

// ensureImportsLoaded loads any missing or changed .a archives needed by directImports
// into e.imports via gcexportdata.Read.
func (e *daemonEngine) ensureImportsLoaded(directImports map[string]bool, importMap, pkgFiles, depBuildIDs map[string]string) error {
	// Resolve actual package paths for direct imports.
	needed := make([]string, 0, len(directImports))
	for imp := range directImports {
		actual := imp
		if mapped, ok := importMap[imp]; ok {
			actual = mapped
		}
		needed = append(needed, actual)
	}

	// Fast check under RLock: are all direct imports already loaded with matching build IDs,
	// and do none of pkgFiles conflict with cached build IDs?
	e.typeMu.RLock()
	allReady := true
	for p, bid := range depBuildIDs {
		if existing, ok := e.pkgBuildIDs[p]; ok && existing != bid {
			allReady = false
			break
		}
	}
	if allReady {
		for _, p := range needed {
			pkg, ok := e.imports[p]
			if !ok || !pkg.Complete() || e.pkgBuildIDs[p] != depBuildIDs[p] {
				allReady = false
				break
			}
		}
	}
	e.typeMu.RUnlock()
	if allReady {
		return nil
	}

	// Acquire write lock to load missing packages or refresh stale build IDs.
	e.typeMu.Lock()
	defer e.typeMu.Unlock()

	// If any dependency's build ID changed (incremental rebuild after edit), reset the canonical
	// imports map so stale *types.Package objects are never mixed with newly compiled ones.
	stale := false
	for p, bid := range depBuildIDs {
		if existing, ok := e.pkgBuildIDs[p]; ok && existing != bid {
			stale = true
			break
		}
	}
	if stale {
		e.imports = make(map[string]*types.Package)
		e.pkgBuildIDs = make(map[string]string)
	}

	// BFS over needed packages and their transitive imports present in pkgFiles.
	queue := append([]string(nil), needed...)
	visited := make(map[string]bool, len(needed))
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		if p == "" || p == "unsafe" || visited[p] {
			continue
		}
		visited[p] = true

		if pkg, ok := e.imports[p]; ok && pkg.Complete() {
			if bid, hasBID := depBuildIDs[p]; !hasBID || e.pkgBuildIDs[p] == bid {
				continue
			}
		}

		archivePath, ok := pkgFiles[p]
		if !ok {
			return fmt.Errorf("missing packagefile entry for %q", p)
		}
		pkg, err := readPackageFromArchive(archivePath, p, e.fset, e.imports)
		if err != nil {
			return fmt.Errorf("read export data for %q (%s): %w", p, archivePath, err)
		}
		e.pkgBuildIDs[p] = depBuildIDs[p]
		for _, sub := range pkg.Imports() {
			sp := sub.Path()
			if !visited[sp] && pkgFiles[sp] != "" {
				queue = append(queue, sp)
			}
		}
	}
	return nil
}

func readPackageFromArchive(archivePath, pkgPath string, fset *token.FileSet, imports map[string]*types.Package) (*types.Package, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	r, err := gcexportdata.NewReader(f)
	if err != nil {
		return nil, err
	}
	return gcexportdata.Read(r, fset, imports, pkgPath)
}

func topoSortAnalyzers(roots []*analysis.Analyzer) []*analysis.Analyzer {
	seen := make(map[*analysis.Analyzer]bool)
	var order []*analysis.Analyzer
	var visit func(*analysis.Analyzer)
	visit = func(a *analysis.Analyzer) {
		if seen[a] {
			return
		}
		seen[a] = true
		for _, req := range a.Requires {
			visit(req)
		}
		order = append(order, a)
	}
	for _, r := range roots {
		visit(r)
	}
	return order
}

func (e *daemonEngine) runAnalyzers(
	pkg *types.Package,
	fset *token.FileSet,
	files []*ast.File,
	info *types.Info,
	sizes types.Sizes,
	depActionIDs map[string]string,
	actionID string,
	mode PolicyMode,
) ([]string, error) {
	// Topological execution order expanding all transitive Requires (e.g. inspect -> ctrlflow -> buildssa).
	var roots []*analysis.Analyzer
	if mode == PolicyFactsOnly {
		// In facts-only mode, run only analyzers needed to compute & export cross-package facts.
		roots = []*analysis.Analyzer{
			annot.Analyzer,
			ownership.Analyzer,
			errcheck.Analyzer,
		}
	} else {
		roots = []*analysis.Analyzer{
			annot.Analyzer,
			unsafeban.Analyzer,
			ownership.Analyzer,
			borrow.Analyzer,
			errcheck.Analyzer,
		}
	}
	pipeline := topoSortAnalyzers(roots)

	facts := newPkgFactSession(pkg, e.facts, depActionIDs)
	results := make(map[*analysis.Analyzer]any, len(pipeline))
	var diags []string

	for _, a := range pipeline {
		reqResults := make(map[*analysis.Analyzer]any, len(a.Requires))
		for _, req := range a.Requires {
			reqResults[req] = results[req]
		}
		analyzerName := a.Name
		pass := &analysis.Pass{
			Analyzer:   a,
			Fset:       fset,
			Files:      files,
			Pkg:        pkg,
			TypesInfo:  info,
			TypesSizes: sizes,
			ResultOf:   reqResults,
			Report: func(d analysis.Diagnostic) {
				if mode == PolicyFactsOnly {
					return
				}
				pos := fset.Position(d.Pos)
				diags = append(diags, fmt.Sprintf("%s: %s", pos, d.Message))
			},
			ImportObjectFact: func(obj types.Object, ptr analysis.Fact) bool {
				return facts.importObjectFact(analyzerName, obj, ptr)
			},
			ExportObjectFact: func(obj types.Object, fact analysis.Fact) {
				facts.exportObjectFact(analyzerName, obj, fact)
			},
			ImportPackageFact: func(p *types.Package, ptr analysis.Fact) bool {
				return facts.importPackageFact(analyzerName, p, ptr)
			},
			ExportPackageFact: func(fact analysis.Fact) {
				facts.exportPackageFact(analyzerName, fact)
			},
			AllObjectFacts: func() []analysis.ObjectFact {
				return facts.allObjectFacts(analyzerName)
			},
			AllPackageFacts: func() []analysis.PackageFact {
				return facts.allPackageFacts(analyzerName)
			},
			ReadFile: os.ReadFile,
		}

		var (
			res any
			err error
		)
		if a == errcheck.Analyzer {
			e.gussetMu.Lock()
			res, err = a.Run(pass)
			e.gussetMu.Unlock()
		} else {
			res, err = a.Run(pass)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", a.Name, err)
		}
		results[a] = res
	}

	// Store computed facts in memory and persist to disk for incremental builds.
	// Store facts when the package passes or is in facts-only mode (failed packages are not compiled).
	if len(diags) == 0 || mode == PolicyFactsOnly {
		_ = e.facts.Put(facts.bundle(actionID))
	}

	return diags, nil
}

// analyzeViaPackagesLoad handles direct manual `compile` invocations that omit -importcfg.
func (e *daemonEngine) analyzeViaPackagesLoad(req AnalyzeRequest) AnalyzeResponse {
	pid := os.Getpid()
	dir := req.WorkDir
	if dir == "" && len(req.GoFiles) > 0 {
		dir = filepath.Dir(req.GoFiles[0])
	}
	cfg := &packages.Config{
		Mode: packages.LoadAllSyntax,
		Dir:  dir,
		Env:  cleanEnv(),
	}
	pkgs, err := packages.Load(cfg, req.GoFiles...)
	if err != nil {
		return AnalyzeResponse{
			OK:        false,
			ExitCode:  exitFindings,
			Error:     fmt.Sprintf("gosree-gate: failed to load package: %v", err),
			DaemonPID: pid,
		}
	}
	analyzers := []*analysis.Analyzer{
		annot.Analyzer,
		unsafeban.Analyzer,
		ownership.Analyzer,
		borrow.Analyzer,
		errcheck.Analyzer,
	}
	e.gussetMu.Lock()
	graph, err := checker.Analyze(analyzers, pkgs, nil)
	e.gussetMu.Unlock()
	if err != nil {
		return AnalyzeResponse{
			OK:        false,
			ExitCode:  exitFindings,
			Error:     fmt.Sprintf("gosree-gate: analysis failed: %v", err),
			DaemonPID: pid,
		}
	}
	var diags []string
	for _, act := range graph.Roots {
		if act.Err != nil {
			return AnalyzeResponse{
				OK:        false,
				ExitCode:  exitFindings,
				Error:     fmt.Sprintf("gosree-gate: %s error: %v", act.Analyzer.Name, act.Err),
				Analyzed:  true,
				DaemonPID: pid,
			}
		}
		if req.PolicyMode != PolicyFactsOnly {
			for _, d := range act.Diagnostics {
				pos := act.Package.Fset.Position(d.Pos)
				diags = append(diags, fmt.Sprintf("%s: %s", pos, d.Message))
			}
		}
	}
	if len(diags) > 0 {
		return AnalyzeResponse{
			OK:          false,
			ExitCode:    exitFindings,
			Diagnostics: diags,
			Analyzed:    true,
			DaemonPID:   pid,
		}
	}
	return AnalyzeResponse{
		OK:        true,
		ExitCode:  exitClean,
		Analyzed:  true,
		DaemonPID: pid,
	}
}
