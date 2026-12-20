package main

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/bharathvbcr/gosree/passes/unsafeban"
)

type excludedPkgFindings struct {
	pkgPath  string
	findings []unsafeban.ExcludedFinding
}

// scanExcludedPackages discovers build-excluded .go files (behind //go:build constraints,
// GOOS/GOARCH suffixes, or ignore tags) in the package directories matched by pkgArgs and scans
// them with unsafeban.ScanExcludedFile.
func scanExcludedPackages(pkgArgs, tags []string, testsOff bool) []excludedPkgFindings {
	if len(pkgArgs) == 0 {
		return nil
	}

	// Check whether positional arguments are explicit .go file paths (e.g. from gosree-gate).
	var explicitFiles []string
	var patterns []string
	for _, a := range pkgArgs {
		if strings.HasSuffix(a, ".go") {
			explicitFiles = append(explicitFiles, a)
		} else {
			patterns = append(patterns, a)
		}
	}

	var results []excludedPkgFindings
	seenFiles := map[string]bool{}

	if len(explicitFiles) > 0 {
		byDir := map[string]map[string]bool{}
		hasTest := map[string]bool{}
		for _, f := range explicitFiles {
			abs, err := filepath.Abs(f)
			if err != nil {
				abs = f
			}
			dir := filepath.Dir(abs)
			if byDir[dir] == nil {
				byDir[dir] = map[string]bool{}
			}
			byDir[dir][filepath.Base(abs)] = true
			if strings.HasSuffix(abs, "_test.go") {
				hasTest[dir] = true
			}
		}
		var dirs []string
		for d := range byDir {
			dirs = append(dirs, d)
		}
		sort.Strings(dirs)
		for _, dir := range dirs {
			includeTests := !testsOff && hasTest[dir]
			excluded, err := unsafeban.DiscoverExcludedFiles(dir, byDir[dir], includeTests)
			if err != nil {
				continue
			}
			var findings []unsafeban.ExcludedFinding
			for _, f := range excluded {
				if seenFiles[f] {
					continue
				}
				seenFiles[f] = true
				fs, err := unsafeban.ScanExcludedFile(f)
				if err != nil {
					continue
				}
				findings = append(findings, fs...)
			}
			if len(findings) > 0 {
				results = append(results, excludedPkgFindings{
					pkgPath:  "command-line-arguments",
					findings: findings,
				})
			}
		}
	}

	if len(patterns) > 0 {
		pkgs, err := goListExcluded(tags, patterns)
		if err == nil {
			for _, pkg := range pkgs {
				if pkg.Dir == "" || len(pkg.IgnoredGoFiles) == 0 {
					continue
				}
				pkgPath := pkg.ImportPath
				if pkgPath == "" {
					pkgPath = pkg.Dir
				}
				var findings []unsafeban.ExcludedFinding
				for _, name := range pkg.IgnoredGoFiles {
					if !strings.HasSuffix(name, ".go") {
						continue
					}
					if testsOff && strings.HasSuffix(name, "_test.go") {
						continue
					}
					full := filepath.Join(pkg.Dir, name)
					if abs, err := filepath.Abs(full); err == nil {
						full = abs
					}
					if seenFiles[full] {
						continue
					}
					seenFiles[full] = true
					fs, err := unsafeban.ScanExcludedFile(full)
					if err != nil {
						continue
					}
					findings = append(findings, fs...)
				}
				if len(findings) > 0 {
					results = append(results, excludedPkgFindings{
						pkgPath:  pkgPath,
						findings: findings,
					})
				}
			}
		}
	}

	return results
}

type goListPkg struct {
	Dir            string   `json:"Dir"`
	ImportPath     string   `json:"ImportPath"`
	IgnoredGoFiles []string `json:"IgnoredGoFiles"`
}

// goListExcluded runs `go list -e -json` with explicit -tags (never mutating GOFLAGS) to retrieve
// package directories and IgnoredGoFiles for the given patterns.
func goListExcluded(tags, patterns []string) ([]goListPkg, error) {
	ctx, cancel := context.WithTimeout(context.Background(), goListTimeout)
	defer cancel()
	args := []string{"list", "-e"}
	if len(tags) > 0 {
		args = append(args, "-tags="+strings.Join(tags, ","))
	}
	args = append(args, "-json", "--")
	args = append(args, patterns...)
	out, err := exec.CommandContext(ctx, "go", args...).Output()
	if err != nil && len(bytes.TrimSpace(out)) == 0 {
		return nil, fmt.Errorf("go list -json: %w", err)
	}
	dec := jsontext.NewDecoder(bytes.NewReader(out))
	var pkgs []goListPkg
	for {
		var p goListPkg
		err := json.UnmarshalDecode(dec, &p)
		if err == io.EOF {
			break
		}
		if err != nil {
			break
		}
		pkgs = append(pkgs, p)
	}
	return pkgs, nil
}

func writeExcludedText(w io.Writer, groups []excludedPkgFindings) {
	for _, g := range groups {
		for _, f := range g.findings {
			fmt.Fprintf(w, "%s:%d:%d: %s\n", f.Filename, f.Line, f.Column, f.Message)
		}
	}
}

func mergeExcludedJSON(data []byte, groups []excludedPkgFindings) []byte {
	if len(groups) == 0 {
		return data
	}
	tree := map[string]map[string]jsontext.Value{}
	if len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, &tree); err != nil {
			return data
		}
	}
	for _, g := range groups {
		if len(g.findings) == 0 {
			continue
		}
		if tree[g.pkgPath] == nil {
			tree[g.pkgPath] = map[string]jsontext.Value{}
		}
		var existing []jsonDiagKey
		if raw, ok := tree[g.pkgPath][unsafeban.Analyzer.Name]; ok {
			_ = json.Unmarshal(raw, &existing)
		}
		seen := make(map[jsonDiagKey]bool, len(existing))
		for _, d := range existing {
			seen[d] = true
		}
		for _, f := range g.findings {
			d := jsonDiagKey{
				Posn:    fmt.Sprintf("%s:%d:%d", f.Filename, f.Line, f.Column),
				Message: f.Message,
			}
			if !seen[d] {
				seen[d] = true
				existing = append(existing, d)
			}
		}
		if encoded, err := json.Marshal(existing); err == nil {
			tree[g.pkgPath][unsafeban.Analyzer.Name] = jsontext.Value(encoded)
		}
	}
	rewritten, err := json.Marshal(tree, json.Deterministic(true), jsontext.WithIndent("\t"))
	if err != nil {
		return data
	}
	return append(rewritten, '\n')
}
