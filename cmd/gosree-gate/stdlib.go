package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/token"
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

func resolveGOROOT() string {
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

func isUnderDir(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func fileOriginatesInDir(filePath, dir string) bool {
	abs, err := filepath.Abs(filePath)
	if err != nil {
		return false
	}
	cleanDir := filepath.Clean(dir)
	evalDir, errDir := filepath.EvalSymlinks(cleanDir)

	// The literal path abs (prior to symlink evaluation) must reside within dir
	// (cleanDir or its canonical symlink-evaluated path evalDir).
	// If abs is outside dir (e.g. in /tmp or user workspace), it is a user file or
	// user symlink pointing into dir and does NOT originate in dir.
	literalUnderDir := isUnderDir(abs, cleanDir) || (errDir == nil && isUnderDir(abs, evalDir))
	if !literalUnderDir {
		return false
	}

	// Furthermore, the resolved target of the file must also remain within dir.
	evalAbs, errAbs := filepath.EvalSymlinks(abs)
	if errAbs != nil {
		return false
	}
	return isUnderDir(evalAbs, cleanDir) || (errDir == nil && isUnderDir(evalAbs, evalDir))
}

type cgoArgs struct {
	objDir       string
	importPath   string
	srcDir       string
	dynPackage   string
	dynImport    string
	dynOut       string
	versionQuery bool
	godefs       bool
	goFiles      []string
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

func parseCgoArgs(args []string) cgoArgs {
	var ca cgoArgs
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
				ca.versionQuery = true
			case "-godefs":
				ca.godefs = val != "false" && val != "0"
			case "-objdir":
				ca.objDir = val
			case "-importpath":
				ca.importPath = val
			case "-srcdir":
				ca.srcDir = val
			case "-dynpackage":
				ca.dynPackage = val
			case "-dynimport":
				ca.dynImport = val
			case "-dynout":
				ca.dynOut = val
			}
			continue
		}
		if norm == "-V" {
			ca.versionQuery = true
			continue
		}
		if norm == "-godefs" {
			ca.godefs = true
			continue
		}
		if cgoValueFlags[norm] && i+1 < len(args) {
			val := args[i+1]
			i++
			switch norm {
			case "-objdir":
				ca.objDir = val
			case "-importpath":
				ca.importPath = val
			case "-srcdir":
				ca.srcDir = val
			case "-dynpackage":
				ca.dynPackage = val
			case "-dynimport":
				ca.dynImport = val
			case "-dynout":
				ca.dynOut = val
			}
		}
	}

	// Match cmd/cgo: trailing arguments ending in ".go" after C compiler options are input Go files.
	k := len(rem)
	for k > 0 && strings.HasSuffix(rem[k-1], ".go") {
		k--
	}
	if k < len(rem) {
		ca.goFiles = append(ca.goFiles, rem[k:]...)
	}
	return ca
}

func (ca cgoArgs) isAttestationCandidate() bool {
	if ca.versionQuery || ca.godefs {
		return false
	}
	if ca.objDir != "" && ca.importPath != "" && len(ca.goFiles) > 0 {
		return true
	}
	if ca.objDir == "" && ca.dynOut != "" && ca.dynImport != "" {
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

// dynImportKey stands in for the import path in the attestation of a _cgo_import.go whose object
// directory names no package. It contains a NUL, so it is never an import path.
func dynImportKey(pkgName string) string {
	return "dynimport\x00" + pkgName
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

func attestCgoGeneratedFile(filePath, pkgPath, cacheDir string, fingerprints ...string) error {
	if fi, err := os.Stat(filePath); err != nil {
		return err
	} else if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", filePath)
	}
	digest, err := hashFileSHA256(filePath)
	if err != nil {
		return err
	}
	for _, fp := range fingerprints {
		if fp == "" {
			continue
		}
		if err := writeFileAtomic(cgoAttestFilePath(cacheDir, fp, pkgPath, digest), []byte("ok\n")); err != nil {
			return err
		}
	}
	return nil
}

// attestCgoOutputs records cryptographic SHA-256 attestations for generated Go
// files emitted by cmd/cgo for genuine standard library packages. The error is one that left a
// file of the primary invocation, which the go command would cache, without its attestation.
func attestCgoOutputs(ca cgoArgs, cacheDir string, fingerprints ...string) error {
	if !ca.isAttestationCandidate() || cacheDir == "" || len(fingerprints) == 0 {
		return nil
	}
	goroot := resolveGOROOT()
	if goroot == "" {
		return nil
	}
	cleanRoot := filepath.Clean(goroot)

	// Pass 1: primary cgo invocation with -objdir, -importpath, and input .go files.
	if ca.objDir != "" && ca.importPath != "" && len(ca.goFiles) > 0 {
		if !isStdlibPackage(ca.importPath, cleanRoot) {
			return nil
		}
		pkgDir := filepath.Join(cleanRoot, "src", filepath.FromSlash(ca.importPath))
		for _, input := range ca.goFiles {
			if ca.srcDir != "" {
				input = filepath.Join(ca.srcDir, input)
			}
			if !fileOriginatesInDir(input, pkgDir) {
				return nil
			}
		}

		canonObjDir, ok := canonicalDir(ca.objDir)
		if !ok {
			return nil
		}
		for _, fp := range fingerprints {
			if fp == "" {
				continue
			}
			if err := writeFileAtomic(cgoAttestObjDirPath(cacheDir, fp, canonObjDir), []byte(ca.importPath)); err != nil {
				return err
			}
		}

		entries, err := os.ReadDir(canonObjDir)
		if err != nil {
			return err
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
			if err := attestCgoGeneratedFile(fullPath, ca.importPath, cacheDir, fingerprints...); err != nil {
				return err
			}
		}
		return nil
	}

	// Pass 2: secondary cgo -dynimport invocation emitting _cgo_import.go. Before Go 1.28 it goes
	// into the already-attested stdlib objdir of pass 1. From Go 1.28 it goes into the directory of
	// the compile step, which nothing ties to a package yet, so the attestation says only that cgo
	// wrote the file for a package of this name; isStandardLibrary ties it to one.
	if ca.objDir == "" && ca.dynOut != "" && ca.dynImport != "" {
		if filepath.Base(ca.dynOut) != "_cgo_import.go" {
			return nil
		}
		if ca.dynPackage == "" || !token.IsIdentifier(ca.dynPackage) {
			return nil
		}
		canonObjDir, ok := canonicalDir(filepath.Dir(ca.dynOut))
		if !ok {
			return nil
		}
		var importPath string
		for _, fp := range fingerprints {
			if fp == "" {
				continue
			}
			data, err := os.ReadFile(cgoAttestObjDirPath(cacheDir, fp, canonObjDir))
			if err == nil {
				importPath = strings.TrimSpace(string(data))
				if importPath != "" {
					break
				}
			}
		}
		// The directory as cgo was given it: the path may go through a symlink, as macOS's $TMPDIR does.
		if !fileOriginatesInDir(ca.dynOut, filepath.Dir(ca.dynOut)) {
			return nil
		}
		if importPath == "" {
			_ = attestCgoGeneratedFile(ca.dynOut, dynImportKey(ca.dynPackage), cacheDir, fingerprints...)
			return nil
		}
		if !isStdlibPackage(importPath, cleanRoot) || ca.dynPackage != path.Base(importPath) {
			return nil
		}
		_ = attestCgoGeneratedFile(ca.dynOut, importPath, cacheDir, fingerprints...)
	}
	return nil
}

func isAttestedCgoFile(filePath, pkgPath, cacheDir string, fingerprints ...string) bool {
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

// isStandardLibrary reports whether the compile invocation is building a genuine
// standard library package. Every file in ca.goFiles is verified:
//   - ca.std must be set and ca.pkgPath must name a real stdlib package directory
//     under $GOROOT/src containing at least one non-test .go source file.
//   - Every file in ca.goFiles must either originate inside $GOROOT/src/<ca.pkgPath>
//     or be a generated cgo output whose SHA-256 digest was attested by an
//     intercepted cmd/cgo invocation for (fingerprint, ca.pkgPath). A _cgo_import.go attested
//     for the package's name only counts next to a cgo output attested for ca.pkgPath. It holds
//     no Go code, only the //go:cgo_ directives cgo derives from the package's object files.
func isStandardLibrary(ca compileArgs, cacheDir string, fingerprints ...string) bool {
	if !ca.std || len(ca.goFiles) == 0 {
		return false
	}

	goroot := resolveGOROOT()
	if goroot == "" {
		return false
	}
	cleanRoot := filepath.Clean(goroot)
	if ca.pkgPath == "main" {
		return isToolchainCommand(ca.goFiles, cleanRoot)
	}
	if !isStdlibPackage(ca.pkgPath, cleanRoot) {
		return false
	}

	pkgDir := filepath.Join(cleanRoot, "src", filepath.FromSlash(ca.pkgPath))
	attested, byName := false, false
	for _, f := range ca.goFiles {
		switch {
		case fileOriginatesInDir(f, pkgDir):
		case isAttestedCgoFile(f, ca.pkgPath, cacheDir, fingerprints...):
			attested = true
		case filepath.Base(f) == "_cgo_import.go" &&
			isAttestedCgoFile(f, dynImportKey(path.Base(ca.pkgPath)), cacheDir, fingerprints...):
			byName = true
		default:
			return false
		}
	}
	return attested || !byName
}

// isToolchainCommand reports whether goFiles are all in one directory under $GOROOT/src/cmd.
// cmd/go compiles those commands with -std -p main, so the package path does not name them.
func isToolchainCommand(goFiles []string, cleanRoot string) bool {
	dir := filepath.Dir(goFiles[0])
	for _, f := range goFiles {
		if filepath.Dir(f) != dir || !fileOriginatesInDir(f, filepath.Join(cleanRoot, "src", "cmd")) {
			return false
		}
	}
	return true
}

func isStandardImportPath(path string) bool {
	if path == "" {
		return false
	}
	i := strings.Index(path, "/")
	if i < 0 {
		i = len(path)
	}
	elem := path[:i]
	return !strings.Contains(elem, ".")
}

func isStdlibPackage(pkgPath, cleanRoot string) bool {
	if pkgPath == "" || cleanRoot == "" || !isStandardImportPath(pkgPath) {
		return false
	}
	if strings.HasPrefix(pkgPath, "/") || strings.HasSuffix(pkgPath, "/") {
		return false
	}
	for _, seg := range strings.Split(pkgPath, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	srcRoot := filepath.Join(cleanRoot, "src")
	stdDir := filepath.Join(srcRoot, filepath.FromSlash(pkgPath))
	if stdDir == srcRoot || !isUnderDir(stdDir, srcRoot) {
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
