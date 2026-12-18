package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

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

func isStandardLibrary(args []string, goFiles []string) bool {
	// All genuine standard library compiles have -std set by cmd/go.
	// If -std is missing, it is definitely not standard library.
	if !hasStdFlag(args) || len(goFiles) == 0 {
		return false
	}

	goroot := runtime.GOROOT()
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

	// 2. Cgo standard library packages where generated files reside in $WORK/bXXX/:
	// Verify:
	//   - package path (-p) is a standard import path whose directory exists in $GOROOT/src,
	//   - EVERY file in goFiles is either:
	//       (a) a genuine GOROOT source file,
	//       (b) a .cgo1.go file whose non-synthetic //line directives ALL point into GOROOT
	//           (with at least one such directive), or
	//       (c) a cgo-generated helper (_cgo_gotypes.go or _cgo_import.go) in the same directory
	//           as a verified .cgo1.go file and with no non-synthetic //line directive outside GOROOT,
	//   - at least one verified .cgo1.go file is present.
	pkgPath := getPkgPath(args)
	if pkgPath == "" || !isStandardImportPath(pkgPath) {
		return false
	}
	stdDir := filepath.Join(cleanRoot, "src", filepath.FromSlash(pkgPath))
	if fi, err := os.Stat(stdDir); err != nil || !fi.IsDir() {
		return false
	}

	cgoDirs := make(map[string]bool)
	var cgoHelperFiles []string
	for _, f := range goFiles {
		if fileOriginatesInDir(f, cleanRoot) {
			continue
		}
		base := filepath.Base(f)
		if strings.HasSuffix(base, ".cgo1.go") {
			if !cgoFileOriginatesFromGoroot(f, cleanRoot) {
				return false
			}
			abs, err := filepath.Abs(f)
			if err != nil {
				return false
			}
			cgoDirs[filepath.Dir(abs)] = true
			continue
		}
		if base == "_cgo_gotypes.go" || base == "_cgo_import.go" {
			cgoHelperFiles = append(cgoHelperFiles, f)
			continue
		}
		// Any other non-GOROOT .go file disqualifies the compilation unit.
		return false
	}

	if len(cgoDirs) == 0 {
		return false
	}
	for _, f := range cgoHelperFiles {
		abs, err := filepath.Abs(f)
		if err != nil || !cgoDirs[filepath.Dir(abs)] {
			return false
		}
		if !cgoHelperLinesInGoroot(f, cleanRoot) {
			return false
		}
	}
	return true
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
	i := strings.Index(path, "/")
	if i < 0 {
		i = len(path)
	}
	elem := path[:i]
	return !strings.Contains(elem, ".")
}

// parseLineDirective extracts the target file path from a Go //line directive.
// Returns (target, isLineDirective, isSynthetic).
// Synthetic cgo directives have empty filenames (e.g. `//line :1`) or known synthetic
// markers (`cgo-generated-wrappers`, `_cgo_gotypes.go`, `cgo-builtin-prolog`).
func parseLineDirective(line string) (string, bool, bool) {
	if !strings.HasPrefix(line, "//line ") {
		return "", false, false
	}
	rest := strings.TrimPrefix(line, "//line ")
	// Strip trailing :line or :line:col (handling Windows drive letters by finding the last
	// numeric colon suffixes, or first colon after a path).
	target := stripLineColSuffix(rest)
	target = strings.TrimSpace(target)
	if target == "" {
		return "", true, true
	}
	switch target {
	case "cgo-generated-wrappers", "cgo-builtin-prolog", "_cgo_gotypes.go", "_cgo_import.go":
		return target, true, true
	}
	return target, true, false
}

func stripLineColSuffix(s string) string {
	s = strings.TrimSpace(s)
	// Strip up to two trailing :digits segments (line and optional col).
	for range 2 {
		idx := strings.LastIndexByte(s, ':')
		if idx < 0 {
			break
		}
		suffix := s[idx+1:]
		if suffix == "" {
			break
		}
		allDigits := true
		for i := 0; i < len(suffix); i++ {
			if suffix[i] < '0' || suffix[i] > '9' {
				allDigits = false
				break
			}
		}
		if !allDigits {
			break
		}
		s = s[:idx]
	}
	return s
}

// cgoFileOriginatesFromGoroot verifies that a .cgo1.go file has at least one non-synthetic
// //line directive and that EVERY non-synthetic //line directive points into GOROOT.
func cgoFileOriginatesFromGoroot(file, cleanRoot string) bool {
	data, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	sawNonSynthetic := false
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		target, isDir, isSynth := parseLineDirective(line)
		if !isDir || isSynth {
			continue
		}
		sawNonSynthetic = true
		if !fileOriginatesInDir(target, cleanRoot) {
			return false
		}
	}
	return sawNonSynthetic
}

// cgoHelperLinesInGoroot verifies that a cgo helper file (_cgo_gotypes.go / _cgo_import.go)
// contains no non-synthetic //line directive pointing outside GOROOT.
func cgoHelperLinesInGoroot(file, cleanRoot string) bool {
	data, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		target, isDir, isSynth := parseLineDirective(line)
		if !isDir || isSynth {
			continue
		}
		if !fileOriginatesInDir(target, cleanRoot) {
			return false
		}
	}
	return true
}
