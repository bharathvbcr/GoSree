// Package docgen extracts canonical repository facts from live GoSree code and
// synchronizes delimited markdown fact blocks across repository documentation.
package docgen

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/bharathvbcr/gosree/internal/kinds"
	"github.com/bharathvbcr/gosree/internal/pipeline"
)

// InternalPkg describes a Go package directory under internal/.
type InternalPkg struct {
	Name        string
	Description string
}

// LeanCI describes Lean 4 verification steps extracted from .github/workflows/ci.yml.
type LeanCI struct {
	Toolchain      string
	WarningAsError bool
	CheckedModules []string
}

// Facts holds canonical repository facts derived directly from live code.
type Facts struct {
	Analyzers        []string
	Overrides        []kinds.Override
	CapContracts     []string
	InternalPackages []InternalPkg
	OpenScaleBugs    []string
	Lean             LeanCI
}

// TargetFile specifies a documentation file and the generated block IDs it must contain.
type TargetFile struct {
	RelPath  string
	BlockIDs []string
}

// TargetFiles lists the five documentation files managed by docgen in deterministic order.
var TargetFiles = []TargetFile{
	{
		RelPath:  "README.md",
		BlockIDs: []string{"readme-shareable-overrides", "readme-cap-contracts"},
	},
	{
		RelPath:  "PROJECT.md",
		BlockIDs: []string{"project-code-layout"},
	},
	{
		RelPath:  filepath.ToSlash(filepath.Join("docs", "ROADMAP.md")),
		BlockIDs: []string{"roadmap-lean-status"},
	},
	{
		RelPath:  filepath.ToSlash(filepath.Join("tests", "stress", "README.md")),
		BlockIDs: []string{"stress-analyzers"},
	},
	{
		RelPath:  filepath.ToSlash(filepath.Join("tests", "stress", "FINDINGS.md")),
		BlockIDs: []string{"findings-scale-ledger", "findings-scale-status"},
	},
}

// Diff describes a mismatch between a file's generated block on disk and its canonical rendering.
type Diff struct {
	RelPath  string
	BlockID  string
	Expected string
	Actual   string
	Missing  bool
}

func (d Diff) String() string {
	if d.Missing {
		return fmt.Sprintf("%s: missing generated block markers for %q", d.RelPath, d.BlockID)
	}
	return fmt.Sprintf("%s: generated block %q is out of sync\n--- actual ---\n%s\n--- expected ---\n%s",
		d.RelPath, d.BlockID, d.Actual, d.Expected)
}

var (
	leanToolchainRE    = regexp.MustCompile(`--default-toolchain\s+(\S+)`)
	lean4CheckerModRE  = regexp.MustCompile(`(?m)^[ \t]*lake[ \t]+env[ \t]+lean4checker[ \t]+--fresh[ \t]+([A-Za-z0-9_]+)`)
	leanWarningAsErrRE = regexp.MustCompile(`lake\s+build\s+--\s+-DwarningAsError=true`)
)

// internalPkgDescriptions provides concise tree descriptions for known internal/ packages.
// Any newly added internal/ package automatically falls back to its package doc comment.
var internalPkgDescriptions = map[string]string{
	"alias":         "Per-function Steensgaard unification alias graph",
	"annot":         "Directive parser (//gosree: prefix); stale/ reports unused escape hatches",
	"compilebridge": "Erased generic type-alias compiler bridge prototype",
	"formal":        "Go reference model of the container hook rules (not used by the analyzers)",
	"goload":        "go/packages loads with the go command that a directory selects",
	"gusseterr":     "Error-solver wire format, Gusset engine (unix and cgo), pure-Go oracle",
	"kinds":         "Type classification, shareable overrides & immutability helpers",
	"pipeline":      "Canonical analyzer pipeline and CLI exit-code contract",
	"scope":         "Target-package scope filter for summary-only dependency gating",
	"sharedstd":     "Shared standard-library test loader and analysis harness",
	"spawners":      "Shared catalog of callback-spawning standard-library functions",
	"ssautil":       "Shared SSA traversal and root-resolution helpers",
	"stdlib":        "Toolchain GOROOT lookup and standard-library classification",
}

// Collect derives canonical facts from the repository at repoRoot.
func Collect(repoRoot string) (*Facts, error) {
	analyzers := make([]string, 0, len(pipeline.Analyzers()))
	for _, a := range pipeline.Analyzers() {
		analyzers = append(analyzers, a.Name)
	}
	if len(analyzers) == 0 {
		return nil, errors.New("pipeline.Analyzers() returned no analyzers")
	}

	overrides := kinds.Overrides()
	if len(overrides) == 0 {
		return nil, errors.New("kinds.Overrides() returned no overrides")
	}

	capContracts, err := parseCapContracts(filepath.Join(repoRoot, "passes", "ownership", "contracts.go"))
	if err != nil {
		return nil, err
	}

	internalPkgs, err := scanInternalPackages(filepath.Join(repoRoot, "internal"))
	if err != nil {
		return nil, err
	}

	openScaleBugs, err := parseOpenScaleBugs(filepath.Join(repoRoot, "tests", "stress", "scale_test.go"))
	if err != nil {
		return nil, err
	}

	leanCI, err := parseLeanCI(filepath.Join(repoRoot, ".github", "workflows", "ci.yml"))
	if err != nil {
		return nil, err
	}

	return &Facts{
		Analyzers:        analyzers,
		Overrides:        overrides,
		CapContracts:     capContracts,
		InternalPackages: internalPkgs,
		OpenScaleBugs:    openScaleBugs,
		Lean:             leanCI,
	}, nil
}

func parseCapContracts(path string) ([]string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	var keys []string
	found := false
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.VAR {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if name.Name != "capContracts" {
					continue
				}
				found = true
				if i >= len(vs.Values) {
					return nil, fmt.Errorf("%s: capContracts has no initializer", path)
				}
				comp, ok := vs.Values[i].(*ast.CompositeLit)
				if !ok {
					return nil, fmt.Errorf("%s: capContracts initializer is %T, want *ast.CompositeLit", path, vs.Values[i])
				}
				for _, elt := range comp.Elts {
					kv, ok := elt.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					lit, ok := kv.Key.(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						continue
					}
					unq, err := strconv.Unquote(lit.Value)
					if err != nil {
						return nil, fmt.Errorf("%s: unquoting capContracts key %s: %w", path, lit.Value, err)
					}
					keys = append(keys, unq)
				}
			}
		}
	}
	if !found {
		return nil, fmt.Errorf("%s: var capContracts not found", path)
	}
	slices.Sort(keys)
	return keys, nil
}

func scanInternalPackages(internalDir string) ([]InternalPkg, error) {
	entries, err := os.ReadDir(internalDir)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", internalDir, err)
	}
	var pkgs []InternalPkg
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") || e.Name() == "testdata" {
			continue
		}
		pkgDir := filepath.Join(internalDir, e.Name())
		subEntries, err := os.ReadDir(pkgDir)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", pkgDir, err)
		}
		var goFiles []string
		for _, se := range subEntries {
			if !se.IsDir() && strings.HasSuffix(se.Name(), ".go") {
				goFiles = append(goFiles, filepath.Join(pkgDir, se.Name()))
			}
		}
		if len(goFiles) == 0 {
			continue
		}
		desc := internalPkgDescriptions[e.Name()]
		if desc == "" {
			desc = extractPackageDoc(goFiles)
		}
		if desc == "" {
			desc = "Internal package"
		}
		pkgs = append(pkgs, InternalPkg{
			Name:        e.Name(),
			Description: desc,
		})
	}
	slices.SortFunc(pkgs, func(a, b InternalPkg) int {
		return strings.Compare(a.Name, b.Name)
	})
	return pkgs, nil
}

func extractPackageDoc(goFiles []string) string {
	slices.Sort(goFiles)
	fset := token.NewFileSet()
	for _, f := range goFiles {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(fset, f, nil, parser.ParseComments|parser.PackageClauseOnly)
		if err != nil || parsed.Doc == nil {
			continue
		}
		text := strings.TrimSpace(parsed.Doc.Text())
		if text == "" {
			continue
		}
		line, _, _ := strings.Cut(text, "\n")
		return strings.TrimSpace(line)
	}
	return ""
}

func parseOpenScaleBugs(path string) ([]string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	seen := make(map[string]bool)
	var bugs []string
	addBug := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			bugs = append(bugs, id)
		}
	}

	ast.Inspect(file, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.KeyValueExpr:
			if ident, ok := x.Key.(*ast.Ident); ok && ident.Name == "knownBug" {
				if lit, ok := x.Value.(*ast.BasicLit); ok && lit.Kind == token.STRING {
					if id, err := strconv.Unquote(lit.Value); err == nil {
						addBug(id)
					}
				}
			}
		case *ast.CallExpr:
			if ident, ok := x.Fun.(*ast.Ident); ok && ident.Name == "scaleKnownBug" && len(x.Args) >= 2 {
				if lit, ok := x.Args[1].(*ast.BasicLit); ok && lit.Kind == token.STRING {
					if id, err := strconv.Unquote(lit.Value); err == nil {
						addBug(id)
					}
				}
			}
		}
		return true
	})
	slices.Sort(bugs)
	return bugs, nil
}

func parseLeanCI(path string) (LeanCI, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return LeanCI{}, fmt.Errorf("reading %s: %w", path, err)
	}
	content := string(b)
	var out LeanCI
	if m := leanToolchainRE.FindStringSubmatch(content); m != nil {
		out.Toolchain = m[1]
	}
	out.WarningAsError = leanWarningAsErrRE.MatchString(content)
	seen := make(map[string]bool)
	for _, m := range lean4CheckerModRE.FindAllStringSubmatch(content, -1) {
		mod := m[1]
		if !seen[mod] {
			seen[mod] = true
			out.CheckedModules = append(out.CheckedModules, mod)
		}
	}
	if out.Toolchain == "" || len(out.CheckedModules) == 0 {
		return LeanCI{}, fmt.Errorf("%s: failed to extract Lean CI toolchain or lean4checker modules", path)
	}
	return out, nil
}

// RenderBlock renders the deterministic markdown body for the given block ID.
func RenderBlock(id string, facts *Facts) (string, error) {
	switch id {
	case "readme-shareable-overrides":
		return renderReadmeShareableOverrides(facts), nil
	case "readme-cap-contracts":
		return renderReadmeCapContracts(facts), nil
	case "project-code-layout":
		return renderProjectCodeLayout(facts), nil
	case "roadmap-lean-status":
		return renderRoadmapLeanStatus(facts), nil
	case "stress-analyzers":
		return renderStressAnalyzers(facts), nil
	case "findings-scale-ledger":
		return renderFindingsScaleLedger(facts), nil
	case "findings-scale-status":
		return renderFindingsScaleStatus(facts), nil
	default:
		return "", fmt.Errorf("unknown generated block id %q", id)
	}
}

func formatOverride(o kinds.Override) string {
	if o.Pointer {
		return "`*" + o.Name + "`"
	}
	return "`" + o.Name + "`"
}

func renderReadmeShareableOverrides(facts *Facts) string {
	items := make([]string, 0, len(facts.Overrides))
	for _, o := range facts.Overrides {
		items = append(items, formatOverride(o))
	}
	return fmt.Sprintf(
		"Shareable without ownership: pointer-free values, strings, channels, verified imm types and pointers to them, and the %d active entries in the curated override table ([`internal/kinds/kinds.go`](internal/kinds/kinds.go)): %s. Each override is an **assumption, not a proof**. The `error` entry is the weakest one: it rests on the convention that errors are not mutated after creation.",
		len(facts.Overrides),
		strings.Join(items, ", "),
	)
}

func renderReadmeCapContracts(facts *Facts) string {
	return fmt.Sprintf(
		"- **Publication without spawning is a transfer only for a fixed list of standard-library containers and constructors.** Since `87e48f5`, storing into `atomic.Pointer[T]`, `atomic.Value`, `sync.Map`, `sync.Pool` or `context.WithValue` is a transfer, and a value loaded from an `atomic.Pointer` or `atomic.Value` is read-only. The full table holds %d `capContracts` entries in [`passes/ownership/contracts.go`](passes/ownership/contracts.go) (covering concurrent containers plus provenance-checked `context` and `net.Listener` constructors), described in [`docs/DIRECTIVES.md`](docs/DIRECTIVES.md). Memory shared by any other route, without a goroutine spawn or channel send, is not checked. That includes a user-defined lock-free structure and `atomic.StorePointer` on an `unsafe.Pointer`. See [`tests/stress/FINDINGS.md`](tests/stress/FINDINGS.md).",
		len(facts.CapContracts),
	)
}

func renderProjectCodeLayout(facts *Facts) string {
	var b strings.Builder
	b.WriteString("```text\n")
	b.WriteString(".\n")
	b.WriteString("├── cmd/\n")
	b.WriteString("│   ├── gosree/             # Multichecker CLI (go vet -vettool) with exit-code and flag preflight\n")
	b.WriteString("│   ├── gosree-gate/        # go build -toolexec gate: stops the compile on findings\n")
	b.WriteString("│   ├── gosree-erase/       # AST zero-cost erasure tool\n")
	b.WriteString("│   ├── gosree-corpus/      # Race corpus & real-world module evaluation engine\n")
	b.WriteString("│   └── gosree-docgen/      # Deterministic documentation fact-block sync tool (-check / -write)\n")
	b.WriteString("├── cap/                    # Zero-cost generic type aliases (type Mut[T] = *T)\n")
	fmt.Fprintf(&b, "├── internal/               # %d internal packages\n", len(facts.InternalPackages))
	for i, pkg := range facts.InternalPackages {
		branch := "├──"
		if i == len(facts.InternalPackages)-1 {
			branch = "└──"
		}
		fmt.Fprintf(&b, "│   %s %-18s  # %s\n", branch, pkg.Name+"/", pkg.Description)
	}
	b.WriteString("├── passes/\n")
	b.WriteString("│   ├── unsafeban/          # SAFE001 ban on unsafe operations\n")
	b.WriteString("│   ├── borrow/             # Second-class borrow checker pass (BORROW001-004)\n")
	b.WriteString("│   ├── ownership/          # Reference capabilities & concurrency pass (SAFE002-SAFE011, CAP003)\n")
	b.WriteString("│   ├── errcheck/           # Error-discipline pass safeerr (ERR001-005)\n")
	b.WriteString("│   └── syncproto/          # Sync primitive protocol pass (SYNC001-004)\n")
	b.WriteString("├── rust/                   # Cargo workspace: gosree-errsolve (solver), gusset-engine (libgusset.a for Gusset)\n")
	fmt.Fprintf(&b, "├── specs/                  # Machine-checked Lean 4 proofs (%s, verified in CI with lean4checker --fresh for %s)\n",
		facts.Lean.Toolchain, strings.Join(facts.Lean.CheckedModules, ", "))
	b.WriteString("├── tests/\n")
	b.WriteString("│   ├── e2e/                # Dual-track 4-tier acceptance test suite (12 top-level Go tests)\n")
	b.WriteString("│   ├── gates/              # Real go build -toolexec and go vet runs of the gate and the driver\n")
	b.WriteString("│   ├── stress/             # Adversarial stress & runtime witness suite\n")
	b.WriteString("│   └── run_acceptance_tests.sh  # Master acceptance test runner\n")
	b.WriteString("└── docs/                   # Architectural & user documentation\n")
	b.WriteString("    ├── ARCHITECTURE.md\n")
	b.WriteString("    ├── RULES.md\n")
	b.WriteString("    ├── DIRECTIVES.md\n")
	b.WriteString("    ├── BORROW_CHECKING_AND_NLL.md\n")
	b.WriteString("    ├── CONCURRENCY_MODEL.md\n")
	b.WriteString("    ├── ROADMAP.md\n")
	b.WriteString("    ├── ERROR_DISCIPLINE.md\n")
	b.WriteString("    └── TOOLING_AND_ERASURE.md\n")
	b.WriteString("```")
	return b.String()
}

func renderRoadmapLeanStatus(facts *Facts) string {
	mods := make([]string, 0, len(facts.Lean.CheckedModules))
	for _, m := range facts.Lean.CheckedModules {
		mods = append(mods, "`"+m+"`")
	}
	warnFlag := ""
	if facts.Lean.WarningAsError {
		warnFlag = " (`lake build -- -DwarningAsError=true`)"
	}
	return fmt.Sprintf(
		"- translation validation via `cmd/gosree-erase -verify`, a Go reference model of the container hook rules (`internal/formal`), and machine-checked Lean 4 proofs in `specs/` verified in CI (`.github/workflows/ci.yml`) under `%s`%s and `lean4checker --fresh` for %s;",
		facts.Lean.Toolchain,
		warnFlag,
		strings.Join(mods, " and "),
	)
}

func renderStressAnalyzers(facts *Facts) string {
	names := make([]string, 0, len(facts.Analyzers))
	for _, a := range facts.Analyzers {
		names = append(names, "`"+a+"`")
	}
	return fmt.Sprintf(
		"The %d analyzers run in the canonical order of `pipeline.Analyzers()` (used by `cmd/gosree/main.go` and `cliAnalyzers` in `harness_test.go`): %s.",
		len(facts.Analyzers),
		strings.Join(names, ", "),
	)
}

func renderFindingsScaleLedger(facts *Facts) string {
	if len(facts.OpenScaleBugs) == 0 {
		return "- `tests/stress/scale_test.go` and `vetparity_test.go`: 0 open `RB-*` scale assertions (`RB-DIAMOND`, `RB-RESEND`, `RB-CHAIN`, `RB-LITERAL` are fixed and bounded with `maxRatio: 10` in `TestScale`, alongside the 7 locked regression assertions `RB-FIX`, `RB-TAGS`, `RB-STALE`, `RB-ORDER`, `RB-NOPOS`, `RB-JSONDUP`, `RB-LOOPCOPY`); see section 5."
	}
	quoted := make([]string, 0, len(facts.OpenScaleBugs))
	for _, id := range facts.OpenScaleBugs {
		quoted = append(quoted, "`"+id+"`")
	}
	return fmt.Sprintf(
		"- `tests/stress/scale_test.go` and `vetparity_test.go`: %d open `RB-*` scale assertions (%s); see section 5.",
		len(facts.OpenScaleBugs),
		strings.Join(quoted, ", "),
	)
}

func renderFindingsScaleStatus(facts *Facts) string {
	if len(facts.OpenScaleBugs) == 0 {
		return "Open: 0 `RB-*` scale assertions in `tests/stress/scale_test.go`. All scale shapes (including `RB-DIAMOND`, `RB-RESEND`, `RB-CHAIN`, and `RB-LITERAL`) now enforce a time bound of `maxRatio: 10` or lower and `<= 2.6` allocation growth exponents in `TestScale`."
	}
	quoted := make([]string, 0, len(facts.OpenScaleBugs))
	for _, id := range facts.OpenScaleBugs {
		quoted = append(quoted, "`"+id+"`")
	}
	return fmt.Sprintf(
		"Open: %d `RB-*` scale assertions in `tests/stress/scale_test.go` (%s).",
		len(facts.OpenScaleBugs),
		strings.Join(quoted, ", "),
	)
}

// BeginMarker returns the opening HTML comment delimiter for block id.
func BeginMarker(id string) string {
	return "<!-- gosree:begin " + id + " -->"
}

// EndMarker returns the closing HTML comment delimiter for block id.
func EndMarker(id string) string {
	return "<!-- gosree:end " + id + " -->"
}

// SyncContent updates all expected delimited blocks in content and returns the updated
// text plus any diffs found against the input.
func SyncContent(relPath, content string, expectedIDs []string, facts *Facts) (string, []Diff, error) {
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	updated := normalized
	var diffs []Diff

	for _, id := range expectedIDs {
		wantBody, err := RenderBlock(id, facts)
		if err != nil {
			return "", nil, err
		}
		begin := BeginMarker(id)
		end := EndMarker(id)

		beginIdx := strings.Index(updated, begin)
		if beginIdx < 0 {
			diffs = append(diffs, Diff{
				RelPath:  relPath,
				BlockID:  id,
				Expected: wantBody,
				Missing:  true,
			})
			continue
		}
		if strings.Contains(updated[beginIdx+len(begin):], begin) {
			return "", nil, fmt.Errorf("%s: duplicate begin marker for %q", relPath, id)
		}

		afterBegin := beginIdx + len(begin)
		endRel := strings.Index(updated[afterBegin:], end)
		if endRel < 0 {
			return "", nil, fmt.Errorf("%s: missing end marker for %q", relPath, id)
		}
		endIdx := afterBegin + endRel

		actualSection := updated[afterBegin:endIdx]
		actualBody := strings.TrimPrefix(actualSection, "\n")
		actualBody = strings.TrimSuffix(actualBody, "\n")

		wantSection := "\n" + wantBody + "\n"
		if actualSection != wantSection {
			diffs = append(diffs, Diff{
				RelPath:  relPath,
				BlockID:  id,
				Expected: wantBody,
				Actual:   actualBody,
			})
			updated = updated[:afterBegin] + wantSection + updated[endIdx:]
		}
	}

	return updated, diffs, nil
}

// Check verifies all TargetFiles under repoRoot without modifying disk.
func Check(repoRoot string) ([]Diff, error) {
	return Sync(repoRoot, false)
}

// Sync checks or writes all TargetFiles under repoRoot.
func Sync(repoRoot string, write bool) ([]Diff, error) {
	facts, err := Collect(repoRoot)
	if err != nil {
		return nil, err
	}

	var allDiffs []Diff
	for _, tf := range TargetFiles {
		absPath := filepath.Join(repoRoot, filepath.FromSlash(tf.RelPath))
		raw, err := os.ReadFile(absPath)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", tf.RelPath, err)
		}
		updated, diffs, err := SyncContent(tf.RelPath, string(raw), tf.BlockIDs, facts)
		if err != nil {
			return nil, err
		}
		allDiffs = append(allDiffs, diffs...)
		if write && len(diffs) > 0 {
			for _, d := range diffs {
				if d.Missing {
					return nil, fmt.Errorf("%s: cannot write missing markers for block %q", tf.RelPath, d.BlockID)
				}
			}
			if !bytes.Equal(raw, []byte(updated)) {
				info, statErr := os.Stat(absPath)
				mode := os.FileMode(0o644)
				if statErr == nil {
					mode = info.Mode().Perm()
				}
				if err := os.WriteFile(absPath, []byte(updated), mode); err != nil {
					return nil, fmt.Errorf("writing %s: %w", tf.RelPath, err)
				}
			}
		}
	}
	return allDiffs, nil
}
