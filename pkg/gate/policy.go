package gate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	// PolicyEnvVar is the environment variable naming an explicit policy JSON file.
	PolicyEnvVar = "GOSREE_GATE_POLICY"
	// PolicyFileName is the workspace policy filename discovered upward to go.mod/go.work.
	PolicyFileName = ".gosree-gate.json"
)

// PolicyMode controls how the gate handles a compiled package.
type PolicyMode string

const (
	ModeEnforce   PolicyMode = "enforce"
	ModeFactsOnly PolicyMode = "facts-only"
	ModeSkip      PolicyMode = "skip"
)

// PolicyRule maps a module or package import path prefix to a PolicyMode.
type PolicyRule struct {
	Prefix string     `json:"prefix"`
	Mode   PolicyMode `json:"mode"`
}

// Policy defines the active package enforcement policy for the gate.
type Policy struct {
	Default PolicyMode   `json:"default"`
	Rules   []PolicyRule `json:"rules"`
}

// DefaultPolicy returns the strict default policy (ModeEnforce).
func DefaultPolicy() *Policy {
	return &Policy{
		Default: ModeEnforce,
	}
}

func validPolicyMode(m PolicyMode) bool {
	switch m {
	case ModeEnforce, ModeFactsOnly, ModeSkip:
		return true
	default:
		return false
	}
}

// LoadPolicy resolves and validates the active policy configuration.
// If GOSREE_GATE_POLICY is set, that file must exist and be valid (fail closed).
// Otherwise, it searches upward from workDir for .gosree-gate.json up to the
// enclosing go.mod/go.work root (or filesystem root if none). If no policy file
// is configured, it returns the strict default policy (ModeEnforce).
func LoadPolicy(workDir string) (*Policy, error) {
	if envPath, ok := os.LookupEnv(PolicyEnvVar); ok && strings.TrimSpace(envPath) != "" {
		return loadPolicyFile(envPath)
	}

	if path := findWorkspacePolicyFile(workDir); path != "" {
		return loadPolicyFile(path)
	}

	return DefaultPolicy(), nil
}

func findWorkspacePolicyFile(workDir string) string {
	dir := workDir
	if dir == "" {
		var err error
		dir, err = os.Getwd()
		if err != nil {
			return ""
		}
	}
	dir = filepath.Clean(dir)
	for {
		candidate := filepath.Join(dir, PolicyFileName)
		if fi, err := os.Stat(candidate); err == nil && !fi.IsDir() {
			return candidate
		}
		// Stop searching after checking the module or workspace root.
		if hasWorkspaceMarker(dir) {
			return ""
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func hasWorkspaceMarker(dir string) bool {
	for _, name := range []string{"go.work", "go.mod"} {
		if fi, err := os.Stat(filepath.Join(dir, name)); err == nil && !fi.IsDir() {
			return true
		}
	}
	return false
}

func loadPolicyFile(path string) (*Policy, error) {
	data, truncated, err := readBounded(path, maxPolicyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read policy file %q: %w", path, err)
	}
	if truncated {
		return nil, fmt.Errorf("policy file %q exceeds %d byte limit", path, maxPolicyBytes)
	}
	return ParsePolicy(data, path)
}

const maxPolicyBytes = 1 * 1024 * 1024

// ParsePolicy parses and strictly validates a JSON policy document.
func ParsePolicy(data []byte, source string) (*Policy, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()

	var pol Policy
	if err := dec.Decode(&pol); err != nil {
		return nil, fmt.Errorf("invalid policy JSON in %q: %w", source, err)
	}
	// Reject trailing garbage after the JSON object.
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("invalid policy JSON in %q: unexpected trailing content", source)
	}

	if pol.Default == "" {
		pol.Default = ModeEnforce
	}
	if !validPolicyMode(pol.Default) {
		return nil, fmt.Errorf("invalid default policy mode %q in %q (must be enforce, facts-only, or skip)", pol.Default, source)
	}

	seen := make(map[string]bool, len(pol.Rules))
	normalized := make([]PolicyRule, 0, len(pol.Rules))
	for i, r := range pol.Rules {
		prefix := strings.TrimSpace(r.Prefix)
		prefix = strings.TrimSuffix(prefix, "/")
		if prefix == "" {
			return nil, fmt.Errorf("policy rule %d in %q has empty prefix", i, source)
		}
		if !validPolicyMode(r.Mode) {
			return nil, fmt.Errorf("policy rule %d (%q) in %q has invalid mode %q (must be enforce, facts-only, or skip)", i, prefix, source, r.Mode)
		}
		if seen[prefix] {
			return nil, fmt.Errorf("duplicate policy rule prefix %q in %q", prefix, source)
		}
		seen[prefix] = true
		normalized = append(normalized, PolicyRule{
			Prefix: prefix,
			Mode:   r.Mode,
		})
	}
	sort.Slice(normalized, func(i, j int) bool {
		return normalized[i].Prefix < normalized[j].Prefix
	})
	pol.Rules = normalized
	return &pol, nil
}

// ModeFor returns the effective PolicyMode for pkgPath using longest
// segment-boundary prefix matching, falling back to p.Default.
func (p *Policy) ModeFor(pkgPath string) PolicyMode {
	if p == nil {
		return ModeEnforce
	}
	bestLen := -1
	bestMode := p.Default
	if bestMode == "" {
		bestMode = ModeEnforce
	}
	for _, r := range p.Rules {
		if matchesPrefix(pkgPath, r.Prefix) && len(r.Prefix) > bestLen {
			bestLen = len(r.Prefix)
			bestMode = r.Mode
		}
	}
	return bestMode
}

func matchesPrefix(pkgPath, prefix string) bool {
	if pkgPath == prefix {
		return true
	}
	return strings.HasPrefix(pkgPath, prefix+"/")
}

// CanonicalString returns a deterministic representation of the active policy
// suitable for hashing into the gate fingerprint.
func (p *Policy) CanonicalString() string {
	if p == nil {
		return "default=enforce"
	}
	def := p.Default
	if def == "" {
		def = ModeEnforce
	}
	var b strings.Builder
	b.WriteString("default=")
	b.WriteString(string(def))
	rules := make([]PolicyRule, len(p.Rules))
	copy(rules, p.Rules)
	sort.Slice(rules, func(i, j int) bool {
		return rules[i].Prefix < rules[j].Prefix
	})
	for _, r := range rules {
		b.WriteByte('\n')
		b.WriteString(r.Prefix)
		b.WriteByte('=')
		b.WriteString(string(r.Mode))
	}
	return b.String()
}
