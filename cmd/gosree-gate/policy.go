package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// PolicyMode controls how the gate handles a package.
type PolicyMode string

const (
	PolicyEnforce   PolicyMode = "enforce"
	PolicyFactsOnly PolicyMode = "facts-only"
	PolicySkip      PolicyMode = "skip"
)

const (
	envPolicy     = "GOSREE_GATE_POLICY"
	envPolicyFile = "GOSREE_GATE_POLICY_FILE"
	policyFile    = ".gosree-gate.json"
)

// PolicyRule assigns a PolicyMode to packages matching a module or package prefix.
type PolicyRule struct {
	Prefix string     `json:"prefix"`
	Mode   PolicyMode `json:"mode"`
}

// Policy defines default and prefix-based analysis enforcement modes.
type Policy struct {
	Default PolicyMode   `json:"default,omitempty"`
	Rules   []PolicyRule `json:"rules,omitempty"`
}

func validPolicyMode(m PolicyMode) bool {
	switch m {
	case PolicyEnforce, PolicyFactsOnly, PolicySkip:
		return true
	default:
		return false
	}
}

// DefaultPolicy returns the fail-closed default policy (enforce everything).
func DefaultPolicy() *Policy {
	return &Policy{Default: PolicyEnforce}
}

// LoadPolicy loads the active gate policy from workspace config file (or GOSREE_GATE_POLICY_FILE)
// and overlays any rules specified in GOSREE_GATE_POLICY. Invalid configuration fails closed.
func LoadPolicy(workDir string) (*Policy, error) {
	p := DefaultPolicy()

	// 1. Load config file if explicitly specified or discovered in workspace.
	cfgPath := strings.TrimSpace(os.Getenv(envPolicyFile))
	explicitFile := cfgPath != ""
	if !explicitFile && workDir != "" {
		cfgPath = findWorkspacePolicyFile(workDir)
	}
	if cfgPath != "" {
		filePolicy, err := loadPolicyFile(cfgPath)
		if err != nil {
			return nil, fmt.Errorf("policy file %s: %w", cfgPath, err)
		}
		p = filePolicy
	}

	// 2. Overlay GOSREE_GATE_POLICY environment variable (comma-separated prefix=mode entries).
	if raw := strings.TrimSpace(os.Getenv(envPolicy)); raw != "" {
		if err := applyPolicyEnv(p, raw); err != nil {
			return nil, fmt.Errorf("%s: %w", envPolicy, err)
		}
	}

	if err := p.Validate(); err != nil {
		return nil, err
	}
	return p, nil
}

func findWorkspacePolicyFile(startDir string) string {
	dir, err := filepath.Abs(startDir)
	if err != nil {
		return ""
	}
	for {
		candidate := filepath.Join(dir, policyFile)
		if fi, err := os.Stat(candidate); err == nil && !fi.IsDir() {
			return candidate
		}
		// Stop searching past module root if go.mod is present in this directory.
		if fi, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil && !fi.IsDir() {
			return ""
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func loadPolicyFile(path string) (*Policy, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var p Policy
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return nil, err
	}
	if p.Default == "" {
		p.Default = PolicyEnforce
	}
	for i := range p.Rules {
		p.Rules[i].Prefix = strings.TrimSuffix(strings.TrimSpace(p.Rules[i].Prefix), "/")
		p.Rules[i].Mode = PolicyMode(strings.TrimSpace(string(p.Rules[i].Mode)))
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	return &p, nil
}

func applyPolicyEnv(p *Policy, raw string) error {
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			return fmt.Errorf("invalid entry %q (expected prefix=mode)", entry)
		}
		prefix := strings.TrimSuffix(strings.TrimSpace(k), "/")
		mode := PolicyMode(strings.TrimSpace(v))
		if !validPolicyMode(mode) {
			return fmt.Errorf("invalid policy mode %q for %q (allowed: enforce, facts-only, skip)", mode, prefix)
		}
		if prefix == "" {
			return errors.New("empty prefix in policy entry")
		}
		if prefix == "*" || prefix == "default" {
			p.Default = mode
			continue
		}
		// Replace existing rule for the same prefix if present, otherwise append.
		replaced := false
		for i := range p.Rules {
			if p.Rules[i].Prefix == prefix {
				p.Rules[i].Mode = mode
				replaced = true
				break
			}
		}
		if !replaced {
			p.Rules = append(p.Rules, PolicyRule{Prefix: prefix, Mode: mode})
		}
	}
	return nil
}

// Validate checks that all modes and prefixes in p are valid.
func (p *Policy) Validate() error {
	if p == nil {
		return errors.New("nil policy")
	}
	if p.Default == "" {
		p.Default = PolicyEnforce
	}
	if !validPolicyMode(p.Default) {
		return fmt.Errorf("invalid default policy mode %q", p.Default)
	}
	for _, r := range p.Rules {
		if r.Prefix == "" {
			return errors.New("policy rule has empty prefix")
		}
		if !validPolicyMode(r.Mode) {
			return fmt.Errorf("invalid policy mode %q for prefix %q", r.Mode, r.Prefix)
		}
	}
	return nil
}

// ModeFor returns the effective PolicyMode for pkgPath using longest prefix match.
func (p *Policy) ModeFor(pkgPath string) PolicyMode {
	if p == nil {
		return PolicyEnforce
	}
	bestLen := -1
	bestMode := p.Default
	if bestMode == "" {
		bestMode = PolicyEnforce
	}
	for _, r := range p.Rules {
		if matchPkgPrefix(pkgPath, r.Prefix) && len(r.Prefix) > bestLen {
			bestLen = len(r.Prefix)
			bestMode = r.Mode
		}
	}
	return bestMode
}

func matchPkgPrefix(pkgPath, prefix string) bool {
	if pkgPath == prefix {
		return true
	}
	return strings.HasPrefix(pkgPath, prefix+"/")
}

// Hash returns a deterministic SHA-256 hex digest of the canonical policy configuration.
func (p *Policy) Hash() string {
	if p == nil {
		p = DefaultPolicy()
	}
	def := p.Default
	if def == "" {
		def = PolicyEnforce
	}
	rules := slices.Clone(p.Rules)
	slices.SortFunc(rules, func(a, b PolicyRule) int {
		if c := strings.Compare(a.Prefix, b.Prefix); c != 0 {
			return c
		}
		return strings.Compare(string(a.Mode), string(b.Mode))
	})

	h := sha256.New()
	fmt.Fprintf(h, "default=%s\n", def)
	for _, r := range rules {
		fmt.Fprintf(h, "rule=%s:%s\n", r.Prefix, r.Mode)
	}
	return hex.EncodeToString(h.Sum(nil))
}
