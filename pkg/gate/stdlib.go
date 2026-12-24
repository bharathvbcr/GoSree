package gate

import (
	"crypto/sha256"
	"encoding/hex"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"
)

var (
	gorootOnce sync.Once
	gorootVal  string
)

// ResolveGOROOT returns the active Go toolchain GOROOT without relying on the
// deprecated runtime.GOROOT().
func ResolveGOROOT() string {
	gorootOnce.Do(func() {
		if root := strings.TrimSpace(os.Getenv("GOROOT")); root != "" {
			gorootVal = root
			return
		}
		out, err := exec.Command("go", "env", "GOROOT").Output()
		if err != nil {
			return
		}
		gorootVal = strings.TrimSpace(string(out))
	})
	return gorootVal
}

// IsStandardImportPath validates that p is a well-formed Go standard library
// import path: non-empty, no leading or trailing slashes, no backslashes, no empty
// or "." / ".." traversal segments, no NUL bytes, and no dot in its first segment.
func IsStandardImportPath(p string) bool {
	if p == "" ||
		strings.HasPrefix(p, "/") ||
		strings.HasSuffix(p, "/") ||
		strings.ContainsAny(p, "\\\x00") {
		return false
	}
	segs := strings.Split(p, "/")
	if strings.Contains(segs[0], ".") {
		return false
	}
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// IsStdlibPackage reports whether pkgPath is a valid standard library import
// path whose directory exists strictly inside $GOROOT/src and contains at least
// one non-test .go source file.
func IsStdlibPackage(pkgPath, goroot string) bool {
	if pkgPath == "" || goroot == "" || !IsStandardImportPath(pkgPath) {
		return false
	}
	gorootSrc := filepath.Join(filepath.Clean(goroot), "src")
	stdDir := filepath.Join(gorootSrc, filepath.FromSlash(pkgPath))
	if !dirStrictlyUnder(stdDir, gorootSrc) {
		return false
	}
	entries, err := os.ReadDir(stdDir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") {
			return true
		}
	}
	return false
}

// CgoInvocation holds the parsed fields from a go tool cgo command line.
type CgoInvocation struct {
	ObjDir       string
	ImportPath   string
	SrcDir       string
	DynPackage   string
	DynImport    string
	DynOut       string
	VersionQuery bool
	Godefs       bool
	GoFiles      []string
}

var cgoValueFlags = map[string]bool{
	"-dynimport":    true,
	"-dynout":       true,
	"-dynpackage":   true,
	"-exportheader": true,
	"-gccgopkgpath": true,
	"-gccgoprefix":  true,
	"-importpath":   true,
	"-ldflags":      true,
	"-objdir":       true,
	"-srcdir":       true,
	"-trimpath":     true,
}

func normalizeFlag(a string) string {
	if strings.HasPrefix(a, "--") && len(a) > 2 {
		return a[1:]
	}
	return a
}

// ParseCgoArgs parses cmd/cgo command-line arguments to extract objdir, importpath,
// srcdir, dynimport/dynout/dynpackage, and trailing input .go files.
func ParseCgoArgs(args []string) CgoInvocation {
	var ca CgoInvocation
	var rem []string

	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			rem = args[i+1:]
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			rem = args[i:]
			break
		}
		norm := normalizeFlag(a)
		if eq := strings.IndexByte(norm, '='); eq >= 0 {
			flagName := norm[:eq]
			val := norm[eq+1:]
			switch flagName {
			case "-V":
				ca.VersionQuery = true
			case "-godefs":
				ca.Godefs = val != "false" && val != "0"
			case "-objdir":
				ca.ObjDir = val
			case "-importpath":
				ca.ImportPath = val
			case "-srcdir":
				ca.SrcDir = val
			case "-dynpackage":
				ca.DynPackage = val
			case "-dynimport":
				ca.DynImport = val
			case "-dynout":
				ca.DynOut = val
			}
			continue
		}
		if norm == "-V" {
			ca.VersionQuery = true
			continue
		}
		if norm == "-godefs" {
			ca.Godefs = true
			continue
		}
		if cgoValueFlags[norm] && i+1 < len(args) {
			val := args[i+1]
			i++
			switch norm {
			case "-objdir":
				ca.ObjDir = val
			case "-importpath":
				ca.ImportPath = val
			case "-srcdir":
				ca.SrcDir = val
			case "-dynpackage":
				ca.DynPackage = val
			case "-dynimport":
				ca.DynImport = val
			case "-dynout":
				ca.DynOut = val
			}
		}
	}

	// Match cmd/cgo: trailing arguments ending in ".go" after C compiler options are input Go files.
	k := len(rem)
	for k > 0 && strings.HasSuffix(rem[k-1], ".go") {
		k--
	}
	if k < len(rem) {
		ca.GoFiles = append(ca.GoFiles, rem[k:]...)
	}
	return ca
}

// IsAttestationCandidate reports whether the cgo invocation can produce stdlib
// generated Go files eligible for cryptographic attestation.
func (ca CgoInvocation) IsAttestationCandidate() bool {
	if ca.VersionQuery || ca.Godefs {
		return false
	}
	if ca.ObjDir != "" && ca.ImportPath != "" && len(ca.GoFiles) > 0 {
		return true
	}
	if ca.ObjDir == "" && ca.DynOut != "" && ca.DynImport != "" {
		return true
	}
	return false
}

func canonicalDir(dir string) (string, bool) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", false
	}
	if eval, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(eval), true
	}
	return filepath.Clean(abs), true
}

func cgoAttestFilePath(cacheDir, fingerprint, pkgPath, fileDigest string) string {
	sum := sha256.Sum256([]byte("cgo-file\x00" + fingerprint + "\x00" + pkgPath + "\x00" + fileDigest))
	key := hex.EncodeToString(sum[:])
	return filepath.Join(cacheDir, "cgo-attest", key[:2], key+".ok")
}

func cgoAttestObjDirPath(cacheDir, fingerprint, objDir string) string {
	sum := sha256.Sum256([]byte("cgo-objdir\x00" + fingerprint + "\x00" + objDir))
	key := hex.EncodeToString(sum[:])
	return filepath.Join(cacheDir, "cgo-objdir", key[:2], key+".pkg")
}

func isGeneratedCgoFile(base string) bool {
	return strings.HasSuffix(base, ".cgo1.go") || isCgoGlueFile(base)
}

func isCgoGlueFile(base string) bool {
	switch base {
	case "_cgo_gotypes.go", "_cgo_import.go", "_cgo_export.go":
		return true
	default:
		return false
	}
}

func attestCgoGeneratedFile(filePath, pkgPath, cacheDir string, fingerprints ...string) {
	fi, err := os.Stat(filePath)
	if err != nil || !fi.Mode().IsRegular() {
		return
	}
	digest, err := hashFileSHA256(filePath)
	if err != nil {
		return
	}
	for _, fp := range fingerprints {
		if fp == "" {
			continue
		}
		_ = writeFileAtomic(cgoAttestFilePath(cacheDir, fp, pkgPath, digest), []byte("ok\n"))
	}
}

// AttestCgoOutputs records cryptographic SHA-256 attestations for generated Go
// files emitted by cmd/cgo for genuine standard library packages.
func AttestCgoOutputs(ca CgoInvocation, goroot, cacheDir string, fingerprints ...string) {
	if !ca.IsAttestationCandidate() || goroot == "" || cacheDir == "" || len(fingerprints) == 0 {
		return
	}
	cleanRoot := filepath.Clean(goroot)

	// Pass 1: primary cgo invocation with -objdir, -importpath, and input .go files.
	if ca.ObjDir != "" && ca.ImportPath != "" && len(ca.GoFiles) > 0 {
		if !IsStdlibPackage(ca.ImportPath, cleanRoot) {
			return
		}
		pkgDir := filepath.Join(cleanRoot, "src", filepath.FromSlash(ca.ImportPath))
		for _, input := range ca.GoFiles {
			if ca.SrcDir != "" {
				input = filepath.Join(ca.SrcDir, input)
			}
			if !fileOriginatesInDir(input, pkgDir) {
				return
			}
		}

		canonObjDir, ok := canonicalDir(ca.ObjDir)
		if !ok {
			return
		}
		for _, fp := range fingerprints {
			if fp == "" {
				continue
			}
			_ = writeFileAtomic(cgoAttestObjDirPath(cacheDir, fp, canonObjDir), []byte(ca.ImportPath))
		}

		entries, err := os.ReadDir(canonObjDir)
		if err != nil {
			return
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			if !isGeneratedCgoFile(name) {
				continue
			}
			fullPath := filepath.Join(canonObjDir, name)
			if !fileOriginatesInDir(fullPath, canonObjDir) {
				continue
			}
			attestCgoGeneratedFile(fullPath, ca.ImportPath, cacheDir, fingerprints...)
		}
		return
	}

	// Pass 2: secondary cgo -dynimport invocation emitting _cgo_import.go into an
	// already-attested stdlib objdir.
	if ca.ObjDir == "" && ca.DynOut != "" && ca.DynImport != "" {
		if filepath.Base(ca.DynOut) != "_cgo_import.go" {
			return
		}
		if ca.DynPackage == "" || !token.IsIdentifier(ca.DynPackage) {
			return
		}
		canonObjDir, ok := canonicalDir(filepath.Dir(ca.DynOut))
		if !ok {
			return
		}
		var importPath string
		for _, fp := range fingerprints {
			if fp == "" {
				continue
			}
			data, truncated, err := readBounded(cgoAttestObjDirPath(cacheDir, fp, canonObjDir), 4096)
			if err == nil && !truncated {
				importPath = strings.TrimSpace(string(data))
				if importPath != "" {
					break
				}
			}
		}
		if importPath == "" || !IsStdlibPackage(importPath, cleanRoot) {
			return
		}
		if ca.DynPackage != path.Base(importPath) {
			return
		}
		if !fileOriginatesInDir(ca.DynOut, canonObjDir) {
			return
		}
		attestCgoGeneratedFile(ca.DynOut, importPath, cacheDir, fingerprints...)
	}
}

// IsAttestedCgoFile reports whether filePath is a generated cgo file whose SHA-256
// digest was attested by an intercepted cmd/cgo invocation for (fingerprint, pkgPath).
func IsAttestedCgoFile(filePath, pkgPath, cacheDir string, fingerprints ...string) bool {
	if cacheDir == "" || !isGeneratedCgoFile(filepath.Base(filePath)) {
		return false
	}
	fi, err := os.Stat(filePath)
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	digest, err := hashFileSHA256(filePath)
	if err != nil {
		return false
	}
	for _, fp := range fingerprints {
		if fp == "" {
			continue
		}
		marker := cgoAttestFilePath(cacheDir, fp, pkgPath, digest)
		if mfi, err := os.Stat(marker); err == nil && mfi.Mode().IsRegular() {
			return true
		}
	}
	return false
}

// IsStandardLibrary reports whether inv represents a genuine Go standard library
// compilation unit under goroot.
//
// A compilation unit is exempted only when:
//   - -std is set, at least one .go file is present, and goroot is non-empty;
//   - either -p is "main" and every file shares a single directory under $GOROOT/src/cmd
//     (Go toolchain commands), OR -p names a real stdlib package directory strictly inside
//     $GOROOT/src containing at least one non-test .go source file;
//   - EVERY file in inv.GoFiles either originates inside $GOROOT/src/<pkgPath> (with
//     symlink checks) or is a generated cgo output whose SHA-256 digest was attested by
//     an intercepted cmd/cgo invocation for (fingerprint, pkgPath).
//
// User-authored //line directives are never trusted.
func IsStandardLibrary(inv CompileInvocation, goroot, cacheDir string, fingerprints ...string) bool {
	if !inv.HasStd || len(inv.GoFiles) == 0 || goroot == "" {
		return false
	}

	cleanRoot := filepath.Clean(goroot)
	if inv.PkgPath == "main" {
		return isToolchainCommand(inv.GoFiles, cleanRoot)
	}
	if !IsStdlibPackage(inv.PkgPath, cleanRoot) {
		return false
	}

	stdDir := filepath.Join(cleanRoot, "src", filepath.FromSlash(inv.PkgPath))
	for _, f := range inv.GoFiles {
		if fileOriginatesInDir(f, stdDir) {
			continue
		}
		if IsAttestedCgoFile(f, inv.PkgPath, cacheDir, fingerprints...) {
			continue
		}
		return false
	}

	return true
}

// isToolchainCommand reports whether goFiles are all in one directory under $GOROOT/src/cmd.
// cmd/go compiles those commands with -std -p main, so the package path does not name them.
func isToolchainCommand(goFiles []string, cleanRoot string) bool {
	if len(goFiles) == 0 {
		return false
	}
	dir := filepath.Dir(goFiles[0])
	cmdDir := filepath.Join(cleanRoot, "src", "cmd")
	for _, f := range goFiles {
		if filepath.Dir(f) != dir || !fileOriginatesInDir(f, cmdDir) {
			return false
		}
	}
	return true
}

func isUnderDir(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func isStrictlyUnderDir(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func dirStrictlyUnder(p, parent string) bool {
	absPath, err := filepath.Abs(p)
	if err != nil {
		return false
	}
	absParent, err := filepath.Abs(parent)
	if err != nil {
		return false
	}
	cleanParent := filepath.Clean(absParent)
	evalParent, errParent := filepath.EvalSymlinks(cleanParent)

	literalUnder := isStrictlyUnderDir(absPath, cleanParent) ||
		(errParent == nil && isStrictlyUnderDir(absPath, evalParent))
	if !literalUnder {
		return false
	}

	evalPath, errPath := filepath.EvalSymlinks(absPath)
	if errPath != nil {
		return false
	}
	return isStrictlyUnderDir(evalPath, cleanParent) ||
		(errParent == nil && isStrictlyUnderDir(evalPath, evalParent))
}

func fileOriginatesInDir(filePath, dir string) bool {
	abs, err := filepath.Abs(filePath)
	if err != nil {
		return false
	}
	cleanDir := filepath.Clean(dir)
	evalDir, errDir := filepath.EvalSymlinks(cleanDir)

	// The literal path (prior to symlink evaluation) must reside within dir so
	// symlinks placed in a user workspace pointing into GOROOT are rejected.
	literalUnderDir := isUnderDir(abs, cleanDir) || (errDir == nil && isUnderDir(abs, evalDir))
	if !literalUnderDir {
		return false
	}

	// The resolved symlink target must also remain within dir.
	evalAbs, errAbs := filepath.EvalSymlinks(abs)
	if errAbs != nil {
		return false
	}
	return isUnderDir(evalAbs, cleanDir) || (errDir == nil && isUnderDir(evalAbs, evalDir))
}

func readBounded(filePath string, limit int64) ([]byte, bool, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(data)) > limit {
		return data[:limit], true, nil
	}
	return data, false, nil
}
