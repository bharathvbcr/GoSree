package ci_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

type discoveredFuzzTarget struct {
	Target      string
	Package     string
	CrasherPath string
	File        string
}

type nightlyMatrixEntry struct {
	Target      string
	Package     string
	CrasherPath string
	NeedsRust   string
}

type nightlyGoFuzzConfig struct {
	FailFast string
	Entries  []nightlyMatrixEntry
}

// TestNightlyFuzzMatrixDrift scans all *_test.go files in the repository, discovers every Go
// Fuzz* function, and verifies that .github/workflows/nightly-fuzz.yml configures a go-fuzz
// strategy.matrix with fail-fast: false covering every target with its expected package and
// crasher_path.
func TestNightlyFuzzMatrixDrift(t *testing.T) {
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("resolving repo root: %v", err)
	}

	targets, err := discoverGoFuzzTargets(repo)
	if err != nil {
		t.Fatalf("discovering Go fuzz targets: %v", err)
	}
	if len(targets) == 0 {
		t.Fatal("discovered 0 Go fuzz targets; expected at least one")
	}

	workflowPath := filepath.Join(repo, ".github", "workflows", "nightly-fuzz.yml")
	workflowBytes, err := os.ReadFile(workflowPath)
	if err != nil {
		t.Fatalf("reading %s: %v", workflowPath, err)
	}

	cfg, err := parseNightlyGoFuzzMatrix(string(workflowBytes))
	if err != nil {
		t.Fatalf("parsing %s: %v", workflowPath, err)
	}

	errs := validateNightlyFuzzMatrix(targets, cfg)
	for _, msg := range errs {
		t.Error(msg)
	}
}

// TestValidateNightlyFuzzMatrixCatchesDrift verifies that the drift validator fails when a
// target, crasher path, package path, or fail-fast setting drifts from the repository.
func TestValidateNightlyFuzzMatrixCatchesDrift(t *testing.T) {
	discovered := []discoveredFuzzTarget{
		{
			Target:      "FuzzAlpha",
			Package:     "./pkg/alpha",
			CrasherPath: "pkg/alpha/testdata/fuzz/",
			File:        "pkg/alpha/alpha_test.go",
		},
		{
			Target:      "FuzzBeta",
			Package:     "./pkg/beta",
			CrasherPath: "pkg/beta/testdata/fuzz/",
			File:        "pkg/beta/beta_test.go",
		},
	}

	validYAML := `name: Nightly Fuzz
jobs:
  go-fuzz:
    name: Go fuzz (${{ matrix.target }})
    runs-on: ubuntu-latest
    strategy:
      fail-fast: false
      matrix:
        include:
          - target: FuzzAlpha
            package: ./pkg/alpha
            crasher_path: pkg/alpha/testdata/fuzz/
            needs_rust: true
          - target: FuzzBeta
            package: ./pkg/beta
            crasher_path: pkg/beta/testdata/fuzz/
            needs_rust: false
    steps:
      - name: Run
        run: echo ok
  cargo-fuzz:
    runs-on: ubuntu-latest
    steps:
      - name: Rust
        run: echo ok
`
	cfg, err := parseNightlyGoFuzzMatrix(validYAML)
	if err != nil {
		t.Fatalf("parsing valid YAML: %v", err)
	}
	if errs := validateNightlyFuzzMatrix(discovered, cfg); len(errs) != 0 {
		t.Fatalf("expected valid matrix to pass, got: %v", errs)
	}

	cases := []struct {
		name    string
		mutate  func(nightlyGoFuzzConfig) nightlyGoFuzzConfig
		wantSub string
	}{
		{
			name: "missing target",
			mutate: func(c nightlyGoFuzzConfig) nightlyGoFuzzConfig {
				c.Entries = c.Entries[:1]
				return c
			},
			wantSub: "FuzzBeta",
		},
		{
			name: "wrong crasher path",
			mutate: func(c nightlyGoFuzzConfig) nightlyGoFuzzConfig {
				c.Entries = slices.Clone(c.Entries)
				c.Entries[1].CrasherPath = "testdata/fuzz/"
				return c
			},
			wantSub: "crasher_path",
		},
		{
			name: "wrong package path",
			mutate: func(c nightlyGoFuzzConfig) nightlyGoFuzzConfig {
				c.Entries = slices.Clone(c.Entries)
				c.Entries[0].Package = "./pkg/other"
				return c
			},
			wantSub: "package",
		},
		{
			name: "missing fail-fast false",
			mutate: func(c nightlyGoFuzzConfig) nightlyGoFuzzConfig {
				c.FailFast = "true"
				return c
			},
			wantSub: "fail-fast: false",
		},
		{
			name: "stale matrix entry",
			mutate: func(c nightlyGoFuzzConfig) nightlyGoFuzzConfig {
				c.Entries = append(slices.Clone(c.Entries), nightlyMatrixEntry{
					Target:      "FuzzDeleted",
					Package:     "./pkg/deleted",
					CrasherPath: "pkg/deleted/testdata/fuzz/",
					NeedsRust:   "false",
				})
				return c
			},
			wantSub: "FuzzDeleted",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			errs := validateNightlyFuzzMatrix(discovered, tc.mutate(cfg))
			if len(errs) == 0 {
				t.Fatalf("expected drift error containing %q, got none", tc.wantSub)
			}
			joined := strings.Join(errs, "\n")
			if !strings.Contains(joined, tc.wantSub) {
				t.Fatalf("expected error containing %q, got:\n%s", tc.wantSub, joined)
			}
		})
	}
}

func discoverGoFuzzTargets(repoRoot string) ([]discoveredFuzzTarget, error) {
	fset := token.NewFileSet()
	var targets []discoveredFuzzTarget

	err := filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if path != repoRoot {
				name := d.Name()
				if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
					return filepath.SkipDir
				}
				switch name {
				case "testdata", "third_party", "vendor", "rust", "specs":
					return filepath.SkipDir
				}
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}

		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return fmt.Errorf("parsing %s: %w", path, err)
		}

		testingAliases := testingImportAliases(file)
		if len(testingAliases) == 0 {
			return nil
		}

		relFile, err := filepath.Rel(repoRoot, path)
		if err != nil {
			return err
		}
		relDir := filepath.ToSlash(filepath.Dir(relFile))
		pkgPath := "./" + relDir
		crasherPath := relDir + "/testdata/fuzz/"
		if relDir == "." {
			pkgPath = "."
			crasherPath = "testdata/fuzz/"
		}

		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil {
				continue
			}
			if !isGoFuzzFunc(fn, testingAliases) {
				continue
			}
			targets = append(targets, discoveredFuzzTarget{
				Target:      fn.Name.Name,
				Package:     pkgPath,
				CrasherPath: crasherPath,
				File:        filepath.ToSlash(relFile),
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	slices.SortFunc(targets, func(a, b discoveredFuzzTarget) int {
		if c := strings.Compare(a.Package, b.Package); c != 0 {
			return c
		}
		return strings.Compare(a.Target, b.Target)
	})
	return targets, nil
}

func testingImportAliases(file *ast.File) map[string]bool {
	aliases := make(map[string]bool)
	for _, imp := range file.Imports {
		importPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil || importPath != "testing" {
			continue
		}
		if imp.Name != nil {
			if imp.Name.Name != "_" && imp.Name.Name != "." {
				aliases[imp.Name.Name] = true
			}
		} else {
			aliases["testing"] = true
		}
	}
	return aliases
}

func isGoFuzzFunc(fn *ast.FuncDecl, testingAliases map[string]bool) bool {
	name := fn.Name.Name
	if !strings.HasPrefix(name, "Fuzz") || len(name) == len("Fuzz") {
		return false
	}
	r, _ := utf8.DecodeRuneInString(name[len("Fuzz"):])
	if unicode.IsLower(r) {
		return false
	}
	if fn.Type.Results != nil && len(fn.Type.Results.List) > 0 {
		return false
	}
	if fn.Type.Params == nil || len(fn.Type.Params.List) != 1 {
		return false
	}
	param := fn.Type.Params.List[0]
	if len(param.Names) > 1 {
		return false
	}
	star, ok := param.Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	sel, ok := star.X.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "F" {
		return false
	}
	pkgIdent, ok := sel.X.(*ast.Ident)
	return ok && testingAliases[pkgIdent.Name]
}

// parseNightlyGoFuzzMatrix extracts strategy.fail-fast and strategy.matrix.include entries from
// the go-fuzz job in .github/workflows/nightly-fuzz.yml.
func parseNightlyGoFuzzMatrix(content string) (nightlyGoFuzzConfig, error) {
	var cfg nightlyGoFuzzConfig
	lines := strings.Split(content, "\n")

	inJobs := false
	inGoFuzz := false
	goFuzzIndent := -1
	inStrategy := false
	strategyIndent := -1
	inMatrix := false
	matrixIndent := -1
	inInclude := false
	includeIndent := -1

	currentIdx := -1

	for _, rawLine := range lines {
		line := strings.TrimRight(rawLine, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))

		if indent == 0 {
			inJobs = trimmed == "jobs:"
			inGoFuzz = false
			inStrategy = false
			inMatrix = false
			inInclude = false
			continue
		}
		if !inJobs {
			continue
		}

		if !inGoFuzz {
			if trimmed == "go-fuzz:" {
				inGoFuzz = true
				goFuzzIndent = indent
			}
			continue
		}
		if indent <= goFuzzIndent {
			break
		}

		if inInclude && indent <= includeIndent {
			inInclude = false
			currentIdx = -1
		}
		if inMatrix && indent <= matrixIndent {
			inMatrix = false
		}
		if inStrategy && indent <= strategyIndent {
			inStrategy = false
		}

		if !inStrategy {
			if trimmed == "strategy:" {
				inStrategy = true
				strategyIndent = indent
			}
			continue
		}

		if !inMatrix {
			if k, v, ok := splitYAMLKV(trimmed); ok && k == "fail-fast" {
				cfg.FailFast = v
				continue
			}
			if trimmed == "matrix:" {
				inMatrix = true
				matrixIndent = indent
			}
			continue
		}

		if !inInclude {
			if trimmed == "include:" {
				inInclude = true
				includeIndent = indent
			}
			continue
		}

		if rest, ok := strings.CutPrefix(trimmed, "- "); ok {
			cfg.Entries = append(cfg.Entries, nightlyMatrixEntry{})
			currentIdx = len(cfg.Entries) - 1
			if k, v, ok := splitYAMLKV(strings.TrimSpace(rest)); ok {
				setMatrixField(&cfg.Entries[currentIdx], k, v)
			}
			continue
		}

		if currentIdx >= 0 {
			if k, v, ok := splitYAMLKV(trimmed); ok {
				setMatrixField(&cfg.Entries[currentIdx], k, v)
			}
		}
	}

	if !inGoFuzz && len(cfg.Entries) == 0 && cfg.FailFast == "" {
		return cfg, fmt.Errorf("go-fuzz job not found in workflow")
	}
	return cfg, nil
}

func splitYAMLKV(s string) (key, val string, ok bool) {
	idx := strings.IndexByte(s, ':')
	if idx <= 0 {
		return "", "", false
	}
	key = strings.TrimSpace(s[:idx])
	val = strings.TrimSpace(s[idx+1:])
	val = stripYAMLCommentAndQuotes(val)
	return key, val, true
}

func stripYAMLCommentAndQuotes(s string) string {
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	if idx := strings.Index(s, " #"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}

func setMatrixField(e *nightlyMatrixEntry, key, val string) {
	switch key {
	case "target":
		e.Target = val
	case "package":
		e.Package = val
	case "crasher_path":
		e.CrasherPath = val
	case "needs_rust":
		e.NeedsRust = val
	}
}

func validateNightlyFuzzMatrix(discovered []discoveredFuzzTarget, cfg nightlyGoFuzzConfig) []string {
	var errs []string
	if cfg.FailFast != "false" {
		errs = append(errs, fmt.Sprintf(".github/workflows/nightly-fuzz.yml go-fuzz strategy must set fail-fast: false (got %q)", cfg.FailFast))
	}

	byTarget := make(map[string]nightlyMatrixEntry, len(cfg.Entries))
	for _, entry := range cfg.Entries {
		if entry.Target == "" {
			errs = append(errs, ".github/workflows/nightly-fuzz.yml go-fuzz matrix entry missing target")
			continue
		}
		if _, dup := byTarget[entry.Target]; dup {
			errs = append(errs, fmt.Sprintf(".github/workflows/nightly-fuzz.yml go-fuzz matrix has duplicate target %q", entry.Target))
			continue
		}
		if entry.NeedsRust != "true" && entry.NeedsRust != "false" {
			errs = append(errs, fmt.Sprintf(".github/workflows/nightly-fuzz.yml target %q must set needs_rust to true or false (got %q)", entry.Target, entry.NeedsRust))
		}
		byTarget[entry.Target] = entry
	}

	seen := make(map[string]bool, len(discovered))
	for _, want := range discovered {
		seen[want.Target] = true
		got, ok := byTarget[want.Target]
		if !ok {
			errs = append(errs, fmt.Sprintf("fuzz target %s (%s) is missing from .github/workflows/nightly-fuzz.yml go-fuzz matrix (expected package %q, crasher_path %q)", want.Target, want.File, want.Package, want.CrasherPath))
			continue
		}
		if got.Package != want.Package {
			errs = append(errs, fmt.Sprintf("fuzz target %s in .github/workflows/nightly-fuzz.yml has package %q, want %q", want.Target, got.Package, want.Package))
		}
		if got.CrasherPath != want.CrasherPath {
			errs = append(errs, fmt.Sprintf("fuzz target %s in .github/workflows/nightly-fuzz.yml has crasher_path %q, want %q", want.Target, got.CrasherPath, want.CrasherPath))
		}
	}

	for _, entry := range cfg.Entries {
		if entry.Target != "" && !seen[entry.Target] {
			errs = append(errs, fmt.Sprintf("stale matrix entry %q in .github/workflows/nightly-fuzz.yml does not match any Fuzz* function in the repository", entry.Target))
		}
	}

	return errs
}
