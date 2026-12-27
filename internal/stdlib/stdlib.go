// Package stdlib resolves the active Go toolchain GOROOT and classifies
// standard library packages without calling deprecated runtime.GOROOT().
package stdlib

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

var (
	goEnvGOROOTOnce sync.Once
	goEnvGOROOTVal  string
)

// ResolveGOROOT returns the cleaned GOROOT path for the active Go toolchain,
// or "" if it cannot be determined.
//
// Resolution order:
//  1. GOROOT environment variable, if set and non-empty.
//  2. Derived from a -toolexec tool path (<goroot>/pkg/tool/<os>_<arch>/<tool>)
//     when <goroot>/src is an existing directory.
//  3. `go env GOROOT` output, cached once per process via sync.Once.
//
// An empty GOROOT is returned as "" and never passed to filepath.Clean (which
// would turn "" into ".").
func ResolveGOROOT(toolPath string) string {
	if root := strings.TrimSpace(os.Getenv("GOROOT")); root != "" {
		return filepath.Clean(root)
	}
	if root := GOROOTFromToolPath(toolPath); root != "" {
		return root
	}
	return goEnvGOROOT()
}

// GOROOTFromToolPath derives GOROOT from a Go toolchain binary path of the form
// <goroot>/pkg/tool/<os>_<arch>/<tool>. It returns "" unless the path matches
// that layout and <goroot>/src is an existing directory.
func GOROOTFromToolPath(toolPath string) string {
	toolPath = strings.TrimSpace(toolPath)
	if toolPath == "" {
		return ""
	}
	absTool, err := filepath.Abs(toolPath)
	if err != nil {
		return ""
	}
	archDir := filepath.Dir(absTool)
	toolDir := filepath.Dir(archDir)
	pkgDir := filepath.Dir(toolDir)
	candidate := filepath.Dir(pkgDir)

	if filepath.Base(toolDir) != "tool" || filepath.Base(pkgDir) != "pkg" {
		return ""
	}
	osArch := filepath.Base(archDir)
	if osArch == "" || osArch == "." || osArch == ".." || !strings.Contains(osArch, "_") {
		return ""
	}
	if candidate == "" || candidate == pkgDir {
		return ""
	}
	fi, err := os.Stat(filepath.Join(candidate, "src"))
	if err != nil || !fi.IsDir() {
		return ""
	}
	return filepath.Clean(candidate)
}

func goEnvGOROOT() string {
	goEnvGOROOTOnce.Do(func() {
		out, err := exec.Command("go", "env", "GOROOT").Output()
		if err != nil {
			return
		}
		if root := strings.TrimSpace(string(out)); root != "" {
			goEnvGOROOTVal = filepath.Clean(root)
		}
	})
	return goEnvGOROOTVal
}

// IsStandardImportPath reports whether pkgPath has standard-library import path
// syntax (non-empty and its first path element contains no dot).
func IsStandardImportPath(pkgPath string) bool {
	if pkgPath == "" {
		return false
	}
	i := strings.Index(pkgPath, "/")
	if i < 0 {
		i = len(pkgPath)
	}
	elem := pkgPath[:i]
	return !strings.Contains(elem, ".")
}

// IsPackage reports whether pkgPath names a genuine Go standard library package
// under <goroot>/src containing at least one non-test .go source file.
//
// It fails closed on empty inputs, dotted first segments, leading/trailing
// slashes, path traversal segments ("." / ".."), paths escaping <goroot>/src,
// and directories without non-test .go files.
func IsPackage(pkgPath, goroot string) bool {
	goroot = strings.TrimSpace(goroot)
	if pkgPath == "" || goroot == "" || !IsStandardImportPath(pkgPath) {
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
	cleanRoot := filepath.Clean(goroot)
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

func isUnderDir(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
