package main

import (
	"os"
	"os/exec"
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

func hasStdFlag(args []string) bool {
	for _, a := range args {
		if a == "-std" {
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

// isStandardLibrary reports whether the compile invocation is building a genuine
// standard library package. Every file in goFiles is verified:
//   - Pure-Go stdlib: every file must originate in GOROOT.
//   - cgo stdlib: -p must name a stdlib package under $GOROOT/src, every regular
//     file must originate in GOROOT, every .cgo1.go file must have at least one
//     non-synthetic //line directive and every non-synthetic //line directive must
//     resolve inside GOROOT, and generated cgo glue files (_cgo_gotypes.go,
//     _cgo_imports.go, _cgo_export.go) are allowed only in the same temporary
//     build directory alongside at least one verified .cgo1.go file.
func isStandardLibrary(args []string, goFiles []string) bool {
	if !hasStdFlag(args) || len(goFiles) == 0 {
		return false
	}

	goroot := resolveGOROOT()
	if goroot == "" {
		return false
	}
	cleanRoot := filepath.Clean(goroot)

	// 1. Pure Go standard library: ALL source files in goFiles must reside in GOROOT.
	allInGoroot := true
	for _, f := range goFiles {
		if !fileOriginatesInDir(f, cleanRoot) {
			allInGoroot = false
			break
		}
	}
	if allInGoroot {
		return true
	}

	// 2. cgo standard library: verify package path is a real stdlib package in GOROOT/src,
	// then verify EVERY file in goFiles.
	pkgPath := getPkgPath(args)
	if !isStdlibPackage(pkgPath, cleanRoot) {
		return false
	}

	var cgoBuildDir string
	var cgo1Count int
	var glueFiles []string

	for _, f := range goFiles {
		base := filepath.Base(f)
		switch {
		case strings.HasSuffix(base, ".cgo1.go"):
			if !cgoFileOriginatesFromGoroot(f, cleanRoot) {
				return false
			}
			dir, ok := canonicalFileDir(f)
			if !ok {
				return false
			}
			if cgoBuildDir == "" {
				cgoBuildDir = dir
			} else if dir != cgoBuildDir {
				return false
			}
			cgo1Count++

		case isCgoGlueFile(base):
			glueFiles = append(glueFiles, f)

		default:
			if !fileOriginatesInDir(f, cleanRoot) {
				return false
			}
		}
	}

	if cgo1Count == 0 {
		return false
	}

	for _, gf := range glueFiles {
		dir, ok := canonicalFileDir(gf)
		if !ok || dir != cgoBuildDir {
			return false
		}
	}

	return true
}

func isCgoGlueFile(base string) bool {
	switch base {
	case "_cgo_gotypes.go", "_cgo_imports.go", "_cgo_export.go":
		return true
	default:
		return false
	}
}

// canonicalFileDir returns the canonical directory of file f, ensuring f is a
// regular file (not a symlink escaping to another directory).
func canonicalFileDir(f string) (string, bool) {
	abs, err := filepath.Abs(f)
	if err != nil {
		return "", false
	}
	evalFile, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", false
	}
	fi, err := os.Stat(evalFile)
	if err != nil || !fi.Mode().IsRegular() {
		return "", false
	}
	litDir := filepath.Dir(abs)
	evalLitDir, err := filepath.EvalSymlinks(litDir)
	if err != nil {
		return "", false
	}
	evalDir := filepath.Dir(evalFile)
	if evalDir != evalLitDir {
		return "", false
	}
	return evalDir, true
}

func getPkgPath(args []string) string {
	for i := 0; i < len(args); i++ {
		if args[i] == "-p" && i+1 < len(args) {
			return args[i+1]
		}
		if strings.HasPrefix(args[i], "-p=") {
			return strings.TrimPrefix(args[i], "-p=")
		}
	}
	return ""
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
	stdDir := filepath.Join(cleanRoot, "src", filepath.FromSlash(pkgPath))
	fi, err := os.Stat(stdDir)
	return err == nil && fi.IsDir()
}

// cgoFileOriginatesFromGoroot verifies that a .cgo1.go file contains at least
// one non-synthetic //line directive and that EVERY non-synthetic //line
// directive in the file resolves inside cleanRoot (GOROOT).
func cgoFileOriginatesFromGoroot(file, cleanRoot string) bool {
	data, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	gorootDirectives := 0
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "//line ") {
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "//line "))
		target, ok := parseLineDirectiveTarget(rest)
		if !ok {
			return false
		}
		if isSyntheticLineTarget(target) {
			continue
		}
		if !fileOriginatesInDir(target, cleanRoot) {
			return false
		}
		gorootDirectives++
	}
	return gorootDirectives > 0
}

// parseLineDirectiveTarget extracts the filename from a //line directive body
// such as "/path/to/file.go:12:1", "/path/to/file.go:12", or ":1".
func parseLineDirectiveTarget(rest string) (string, bool) {
	if rest == "" {
		return "", false
	}
	// Strip up to two trailing :digits segments (:line or :line:col).
	s := rest
	stripped := 0
	for stripped < 2 {
		colon := strings.LastIndexByte(s, ':')
		if colon < 0 {
			break
		}
		suffix := s[colon+1:]
		if !isAllDigits(suffix) {
			break
		}
		s = s[:colon]
		stripped++
	}
	if stripped == 0 {
		return "", false
	}
	return strings.TrimSpace(s), true
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isSyntheticLineTarget(target string) bool {
	return target == "" || target == "cgo-generated-wrappers"
}
